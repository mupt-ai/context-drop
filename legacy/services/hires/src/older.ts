// What was said in the org's old chats, from before its hire had one memory for them all, written into that memory.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { JournalStorage } from "./journal.ts";
import { OlderEntry } from "./transcript.ts";
import type { OlderLine } from "./types.ts";

// How many characters go in one entry. pi sums up whole entries, so it can sum up the older ones and keep the latest.
const PART = 30_000;

const HEAD = "What was said in your chats with people in the org before you had one memory for all of them, oldest first, one message a line. " +
	"`in` is the chat it was said in, `you` marks what you wrote, and `to` whom you sent it to. It is a record for you to know of, not something to answer.";
export const OLDER = "<older_chats>";

// parts splits lines into entries. Lines of one moment stay together, so that a time tells how far an entry got.
function* parts(lines: readonly OlderLine[]) {
	let text = "", until = "";
	for (const line of lines) {
		if (text.length >= PART && line.at !== until) {
			yield { text, until };
			text = "";
		}
		text += `${JSON.stringify(line)}\n`;
		until = line.at;
	}
	if (text) yield { text, until };
}

/**
 * Write lines down as entries of their own. pi takes a request ID once, and each entry says how far it got, so a turn that
 * starts over after it wrote some, or all, goes on from there, also when what it is given now differs.
 */
export async function bringIn(root: durable.Conversation, storage: JournalStorage, lines: readonly OlderLine[]) {
	let n = 1, done = Number.NEGATIVE_INFINITY;
	const id = () => `older-chats/${n}`;
	for (;; n++) {
		const before = await storage.submissionByRequest(durable.ROOT_CONVERSATION_ID, id(), ctx);
		const entry = before?.entry === undefined ? undefined : (await storage.entry(before.entry, ctx))?.entry;
		if (!OlderEntry.is(entry)) break;
		done = Date.parse(entry.data.until);
	}
	for (const { text, until } of parts(lines.filter((l) => Date.parse(l.at) > done))) {
		const model = [{ role: "user" as const, content: [{ type: "text" as const, text: `${OLDER}\n${HEAD}\n${text}</older_chats>` }], timestamp: Date.parse(until) }];
		await root.submit({ type: "write", requestId: id(), entry: { kind: OlderEntry.kind, data: { until }, model } }, ctx);
		n++;
	}
}
