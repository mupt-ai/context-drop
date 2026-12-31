// An agent's conversation as people read it back.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { By, Line, ReadRequest } from "./types.ts";

type Part = { type: string; text?: string; id?: string; name?: string; arguments?: unknown };
const partText = (content: string | Part[] | undefined) =>
	typeof content === "string"
		? content
		: (content ?? [])
				.filter((p) => p.type === "text")
				.map((p) => p.text ?? "")
				.join("\n");

// What a message of an entry looks like, as far as a transcript reads it.
interface Message {
	role: string;
	timestamp?: number;
	content?: string | Part[];
	stopReason?: string;
	errorMessage?: string;
	toolCallId?: string;
	isError?: boolean;
}

/** A message in the log, with whose it is and the turn it is in. */
type Sent = By & { id: string; turn: string };
export const MessageEntry = durable.defineEntry<Sent>("context-drop/message");
/** What the provider refused, or was too long, is left out of what the model is given from here on. */
export const LeftOutEntry = durable.defineEntry<{ why: string; earlier?: boolean }>("context-drop/left-out");
/** What was said in the org's old chats. It is everyone's, so no reader is shown it, and it says how far it got. */
export const OlderEntry = durable.defineEntry<{ until: string }>("context-drop/older-chats");

// How far back a reader's own part of a log that holds everyone's is looked for.
const OWN_ENTRIES = 4000;

function isBy(sent: Sent, reader: By): boolean {
	// To a person, a report belongs with who asked for it, and to a machine, with the agent on it that wrote it.
	const whose = (!reader.sender && sent.for) || sent;
	if (whose.person !== reader.person || whose.since !== reader.since) return false;
	if (reader.sender) return sent.sender === reader.sender;
	return !!reader.person && (reader.to ? sent.to === reader.to : !!sent.to);
}

// What the hire does in a turn. Whatever else is in the log says nothing of whose it is: a summary, what was brought in
// from older chats, or a message from a worker that does not store it.
const WORK = [durable.AssistantEntry, durable.ToolResultEntry, LeftOutEntry];

// ownEntries is reader's part of a log that holds everyone's: their messages, and what was done in a turn for as long
// as it had no one else's.
function ownEntries(entries: readonly durable.EntryRecord[], reader: By): durable.EntryRecord[] {
	let alone = false;
	return entries.filter((e) => {
		if (!MessageEntry.is(e)) {
			if (durable.UserEntry.is(e)) alone = false;
			return alone && WORK.some((kind) => kind.is(e));
		}
		const mine = isBy(e.data, reader);
		alone = mine && (alone || e.data.id === e.data.turn);
		return mine;
	});
}

function toolInput(name: string | undefined, args: unknown): string {
	if (name === "send" && args && typeof args === "object" && Array.isArray((args as { files?: unknown }).files)) {
		const a = args as Record<string, unknown> & { files: unknown[] };
		const files = a.files.map((f) =>
			f && typeof f === "object" ? { name: (f as { name?: unknown }).name } : f,
		);
		return JSON.stringify({ ...a, files });
	}
	return JSON.stringify(args ?? {});
}

// A provider can echo any part of the shared context, regardless of its status code.
export const privateFailure = "The AI provider could not complete the turn.";

function renderEntries(entries: readonly durable.EntryRecord[], shared = false): Line[] {
	const out: Line[] = [];
	const calls = new Map<string | undefined, Line>();
	for (const e of entries) {
		if (e.kind === "pi.reset" || e.kind === "pi.compaction") out.push({ role: "compacted", text: "" });
		// The provider's words can quote what it refused, which from before the turn may be someone else's.
		if (LeftOutEntry.is(e)) out.push({ role: "error", text: e.data.earlier ? "The AI provider did not take something from earlier, so it was left out." : shared ? "The AI provider did not take something new, so it was left out." : `The AI provider did not take something new, so it was left out: ${e.data.why}` });
		for (const m of (e.model ?? []) as Message[]) {
			const time = m.timestamp ? new Date(m.timestamp).toISOString() : undefined;
			if (m.role === "user") out.push({ role: "user", text: partText(m.content), time });
			if (m.role === "assistant") {
				if (shared && m.stopReason === "error") {
					out.push({ role: "error", text: privateFailure, time });
					continue;
				}
				const said = partText(m.content);
				if (said) out.push({ role: "assistant", text: said, time });
				else if (m.stopReason === "error" && m.errorMessage) out.push({ role: "error", text: m.errorMessage, time });
				for (const part of Array.isArray(m.content) ? m.content : []) {
					if (part.type !== "toolCall") continue;
					const tool: Line = { role: "tool", name: part.name, input: toolInput(part.name, part.arguments), time };
					calls.set(part.id, tool);
					out.push(tool);
				}
			}
			if (m.role === "toolResult") {
				const tool = calls.get(m.toolCallId);
				if (tool) Object.assign(tool, { result: partText(m.content).slice(0, 400), failed: m.isError === true });
			}
		}
	}
	return out;
}

// The hire speaks through its send tool. What it writes besides is for itself.
const isSaid = (l: Line) => l.role === "user" || l.role === "assistant" || (l.role === "tool" && l.name === "send" && !l.failed);

// transcript turns a conversation's latest entries, or own's part of them, into what `cdrop read` shows.
export async function transcript(storage: durable.Storage, { limit, own, said, scope }: Pick<ReadRequest, "limit" | "own" | "said" | "scope">): Promise<Line[]> {
	const conversationId = durable.ROOT_CONVERSATION_ID;
	if (!(await storage.conversation(conversationId, ctx))) return [];
	if (said) {
		const { items } = await storage.scanEntries({ conversationId }, Number.MAX_SAFE_INTEGER, undefined, ctx);
		const lines = renderEntries(items.toReversed(), !!own || scope === "org").filter(isSaid);
		let left = said;
		return lines.slice(lines.findLastIndex((l) => (left -= (l.text ?? l.input ?? "").length) < 0) + 1);
	}
	const cap = Math.min(limit ?? 400, 2000);
	const page = await storage.scanEntries({ conversationId }, own ? OWN_ENTRIES : cap, undefined, ctx);
	const entries = [...page.items].reverse();
	if (!own) return renderEntries(entries, scope === "org");
	return renderEntries(ownEntries(entries, own).slice(-cap), true).map((line) => ({ ...line, own: true }));
}
