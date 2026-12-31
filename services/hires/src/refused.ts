// What a provider refuses is left out of the request, so that one message does not end everyone's work.
import type { ImageContent, Message, TextContent } from "@earendil-works/pi-ai";

type Given = Extract<Message, { role: "user" | "toolResult" }>;
/** A message the model is given, and what it is given in its place. */
export type Swap = { from: Given; to: Given };

// How long to look for the one thing the provider refuses, before everything new is left out.
const LOOK_MS = 10_000;

const parts = (m: Given): (TextContent | ImageContent)[] => (typeof m.content === "string" ? [{ type: "text", text: m.content }] : m.content);
const hasImage = (m: Given) => parts(m).some((p) => p.type === "image");
const note = (text: string): TextContent => ({ type: "text", text });

function withoutImages(m: Given, why: string): Given {
	const left = m.role === "user" ? " Tell its sender, and why." : "";
	return { ...m, content: [...parts(m).filter((p) => p.type !== "image"), note(`[An image here is not shown: the AI provider refused it (${why}).${left}]`)] };
}

// The opening tag, which the server wrote, is kept: it says whose message it is, and where to answer it.
function withoutAll(m: Given, why: string): Given {
	if (m.role === "toolResult") return { ...m, isError: true, content: [note(`[This result is not shown: the AI provider refused it (${why}).]`)] };
	const text = parts(m).find((p) => p.type === "text")?.text ?? "";
	const tag = /^<(message|agent_report)\b[^>]*>/.exec(text);
	return { ...m, content: [note(`${tag ? `${tag[0]}</${tag[1]}>\n` : ""}[This message is not shown: the AI provider refused it (${why}). Tell its sender you could not read it, and why.]`)] };
}

// Everything up to the last answer was taken before, so what is refused is newer. The least is left out first.
function* ways(messages: readonly Message[], why: string): Generator<Swap[]> {
	const newer = messages.slice(messages.findLastIndex((m) => m.role === "assistant") + 1);
	const fresh = [...newer.filter((m) => m.role === "user"), ...newer.filter((m) => m.role === "toolResult")];
	const images = fresh.filter(hasImage).map((from) => ({ from, to: withoutImages(from, why) }));
	const all = fresh.map((from) => ({ from, to: withoutAll(from, why) }));
	const until = Date.now() + LOOK_MS;
	for (const group of [images, all]) {
		if (group.length > 1) for (const one of group) if (Date.now() < until) yield [one];
		if (group.length) yield group;
	}
}

/** Ask again without what may be refused, until the provider takes it. Undefined when that is not what is wrong. */
export async function askWithout<T extends { refused: boolean }>(messages: readonly Message[], why: string, ask: (messages: Message[]) => Promise<T>) {
	for (const left of ways(messages, why)) {
		const answer = await ask(messages.map((m) => left.find((s) => s.from === m)?.to ?? m));
		if (!answer.refused) return { answer, left };
	}
}
