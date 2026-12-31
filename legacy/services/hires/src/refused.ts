// What the AI provider refuses, or what is too long for the model, is left out of the request, so that one message does
// not end everyone's work.
import type { AssistantMessage, ImageContent, Message, TextContent } from "@earendil-works/pi-ai";
import { estimateMessageTokens } from "@earendil-works/pi-ai/utils/estimate";
import { DEFAULT_COMPACTION_POLICY } from "@earendil-works/pi-durable";
import { OLDER } from "./older.ts";

type Given = Extract<Message, { role: "user" | "toolResult" }>;
type Said = Given | AssistantMessage;
/** A message the model is given, and what it is given in its place. */
export type Swap = { from: Said; to: Said };
/** ok is false for an error, and refused and tooLong are set for one about what the model was given. */
type Answer = { ok: boolean; refused: boolean; tooLong: boolean };
type Ask<T> = (left: Swap[]) => Promise<T>;
type Found<T> = { answer: T; left: Swap[] } | undefined;

// How long to look for the one thing that is refused, before more is left out at once.
const LOOK_MS = 10_000;
// How many parts older messages are left out in, one at a time.
const OLDER_PARTS = 16;

const parts = (m: Given): (TextContent | ImageContent)[] => (typeof m.content === "string" ? [{ type: "text", text: m.content }] : m.content);
const isGiven = (m: Message): m is Given => m.role === "user" || m.role === "toolResult";
const hasImage = (m: Message): m is Given => isGiven(m) && parts(m).some((p) => p.type === "image");
const note = (text: string): TextContent => ({ type: "text", text });

// pi gives the model its summary of older messages as a user message, which opens so. It is the hire's memory, so it is
// the last thing to leave out.
const isSummary = (m: Message) => m.role === "user" && /^The conversation history before this point was compacted/.test(parts(m)[0]?.type === "text" ? (parts(m)[0] as TextContent).text : "");

// What was brought in from older chats is no message to answer, and is as old as anything the model has seen.
const isOlder = (m: Message) => m.role === "user" && parts(m).some((p) => p.type === "text" && p.text.startsWith(OLDER));

export const applied = (messages: readonly Message[], left: readonly Swap[]): Message[] => {
	const to = new Map<Message, Message>(left.map((s) => [s.from, s.to]));
	return messages.map((m) => to.get(m) ?? m);
};

// The provider's own words stay out of these notes: they can quote what it refused, and so be refused again.
const REFUSED = "the AI provider refused it", TOO_LONG = "it is too long for the AI model";

// Only the sender of a new message is told: older ones were answered.
function withoutImages(m: Given, isNew: boolean): Given {
	const tell = isNew && m.role === "user" ? " Tell its sender, and why." : "";
	return { ...m, content: [...parts(m).filter((p) => p.type !== "image"), note(`[An image here is not shown: the AI provider refused it.${tell}]`)] };
}

// The opening tag, which the server wrote, is kept: it says whose message it is, and where to answer it.
function withoutAll(m: Said, why: string, isNew: boolean): Said {
	if (m.role === "assistant") {
		// Its tool calls stay, without what they said, since their results refer to them.
		const calls = m.content.flatMap((p) => (p.type === "toolCall" ? [{ type: "toolCall" as const, id: p.id, name: p.name, arguments: {} }] : []));
		return { ...m, content: [note(`[What you said here is not shown: ${why}.]`), ...calls] };
	}
	if (m.role === "toolResult") return { ...m, isError: true, content: [note(`[This result is not shown: ${why}.]`)] };
	if (isSummary(m)) return { ...m, content: [note(`[The summary of your older messages is not shown: ${why}.]`)] };
	if (isOlder(m)) return { ...m, content: [note(`[A part of what was said in your older chats is not shown: ${why}.]`)] };
	const text = parts(m).find((p) => p.type === "text")?.text ?? "";
	const tag = /^<(message|agent_report)\b[^>]*>/.exec(text);
	const tell = isNew ? " Tell its sender you could not read it, and why." : "";
	return { ...m, content: [note(`${tag ? `${tag[0]}</${tag[1]}>\n` : ""}[This message is not shown: ${why}.${tell}]`)] };
}

const lastAnswer = (messages: readonly Message[]) => messages.findLastIndex((m) => m.role === "assistant");

/** Ask again without what may be refused, until the provider takes it. Undefined when that is not what is wrong. */
export async function askWithout<T extends Answer>(messages: readonly Message[], ask: Ask<T>): Promise<Found<T>> {
	const last = lastAnswer(messages);
	// This model mostly took everything up to its last answer before, so what is refused is likely newer.
	const newer = messages.slice(last + 1).filter((m) => !isSummary(m) && !isOlder(m));
	const fresh = [...newer.filter((m) => m.role === "user"), ...newer.filter((m) => m.role === "toolResult")];
	const images = fresh.filter(hasImage).map((from) => ({ from, to: withoutImages(from, true) }));
	const all = fresh.map((from) => ({ from, to: withoutAll(from, REFUSED, true) }));
	const tried = async (left: Swap[]) => ({ answer: await ask(left), left });
	let until = Date.now() + LOOK_MS;
	for (const group of [images, all]) {
		for (const left of [...(group.length > 1 ? group.map((one) => [one]) : []), group]) {
			if (!left.length || (left !== group && Date.now() >= until)) continue;
			const found = await tried(left);
			if (!found.answer.refused) return found;
		}
	}

	// It is older: the provider is another one now, or its rules are, or it is the summary. Without anything at all to
	// refuse, the provider says whether it is about a message, and its answer is kept in case nothing less will do.
	const older = messages.filter((m, i): m is Said => (i <= last || isOlder(m)) && m.role !== "system" && !isSummary(m));
	const summary = messages.filter(isSummary).map((m) => ({ from: m as Given, to: withoutAll(m as Given, REFUSED, false) }));
	const olds = older.map((from) => ({ from, to: withoutAll(from, REFUSED, false) }));
	if (!olds.length && !summary.length) return;
	const nothing = await tried([...all, ...olds, ...summary]);
	if (nothing.answer.refused) return;
	if (!nothing.answer.ok) return nothing;
	const size = Math.ceil(olds.length / OLDER_PARTS);
	const oldImages = older.filter(hasImage).map((from) => ({ from, to: withoutImages(from, false) }));
	const some: Swap[][] = [oldImages, images.length ? [...images, ...oldImages] : []];
	for (let end = olds.length; end > 0; end -= size) some.push(olds.slice(Math.max(0, end - size), end));
	until = Date.now() + LOOK_MS;
	for (const left of [...some, olds, summary, [...all, ...olds]]) {
		if (!left.length || (some.includes(left) && Date.now() >= until)) continue;
		const found = await tried(left);
		if (!found.answer.refused) return found;
	}
	return nothing;
}

/** Whether pi can make a request shorter by summing up older messages: it keeps the latest, up to a number of tokens. */
export function canCompact(messages: readonly Message[]): boolean {
	const said = messages.filter((m) => m.role !== "system" && !isSummary(m));
	let kept = 0;
	const from = said.findLastIndex((m) => (kept += estimateMessageTokens(m)) >= DEFAULT_COMPACTION_POLICY.keepRecentTokens);
	if (from < 0) return false;
	const cut = said.findIndex((m, i) => i >= from && m.role !== "toolResult");
	return (cut < 0 ? said.findLastIndex((m) => m.role !== "toolResult") : cut) > 0;
}

/** Ask again without the longest messages, until the rest fits. After ten seconds try powers of two and the last. Undefined when it never does. */
export async function askShorter<T extends Answer>(messages: readonly Message[], ask: Ask<T>): Promise<Found<T>> {
	const last = lastAnswer(messages);
	const longest = messages.map((m, i) => ({ m, isNew: i > last && !isOlder(m), size: estimateMessageTokens(m) }))
		.filter((x): x is typeof x & { m: Said } => x.m.role !== "system" && !isSummary(x.m)).sort((a, b) => b.size - a.size);
	const until = Date.now() + LOOK_MS;
	const left: Swap[] = [];
	for (const [i, { m, isNew }] of longest.entries()) {
		left.push({ from: m, to: withoutAll(m, TOO_LONG, isNew) });
		if (i < longest.length - 1 && Date.now() >= until && (i & (i + 1)) !== 0) continue;
		const answer = await ask(left);
		if (!answer.tooLong) return { answer, left };
	}
}
