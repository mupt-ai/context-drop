// A summary of older messages that cannot be made in one go is made in parts: without one, every later message would fail.
import timers from "node:timers/promises";

// A part that cannot be summed up is halved this many times before it is skipped.
const HALVINGS = 5;
const PARTS_MS = 3 * 60_000;
// How long to wait before a part is asked for again when the provider takes no more for now.
const LIMITED_MS = 10_000;
// How much of either end is kept as it was, in characters, when nothing can be summed up.
const KEPT_CHARS = 30_000;

const OPEN = "<conversation>\n", CLOSE = "\n</conversation>";

/** Splits pi's request for a summary into the conversation and what it asks after it. Undefined if it is not one. */
export function conversationIn(prompt: string): { said: string; rest: string } | undefined {
	const end = prompt.lastIndexOf(CLOSE);
	return prompt.startsWith(OPEN) && end >= OPEN.length ? { said: prompt.slice(OPEN.length, end), rest: prompt.slice(end) } : undefined;
}

// Halves text between two messages, if there is such a place near the middle.
function halves(text: string): [string, string] {
	const half = Math.ceil(text.length / 2), between = text.lastIndexOf("\n\n", half);
	const at = between > text.length / 4 ? between : half;
	return [text.slice(0, at), text.slice(at)];
}

/**
 * Sums up what was said in parts, folding each into the summary so far. ask gives an empty string for a summary that is no
 * use. With waits, once a part is summed up and paid for, it may give undefined to be asked again in a while.
 */
export async function sumUpInParts({ said, rest }: { said: string; rest: string }, contextWindow: number, signal: AbortSignal, ask: (prompt: string, waits: boolean, signal: AbortSignal) => Promise<string | undefined>): Promise<string> {
	const until = Date.now() + PARTS_MS;
	const kept = Math.min(KEPT_CHARS, Math.floor(contextWindow / 2));
	let summary = "", skipped = 0, late = "";
	const add = async (part: string, halvings: number): Promise<void> => {
		let text: string | undefined;
		while (text === undefined && Date.now() < until) {
			signal.throwIfAborted();
			const deadline = new AbortController();
			const partSignal = AbortSignal.any([signal, deadline.signal]);
			const timer = setTimeout(() => deadline.abort(), Math.max(0, until - Date.now()));
			const interrupted = Promise.withResolvers<undefined>();
			const stop = () => interrupted.resolve(undefined);
			partSignal.addEventListener("abort", stop, { once: true });
			try {
				text = await Promise.race([ask(`${OPEN}${summary && `[Summary so far]: ${summary}\n\n`}${part.toWellFormed()}${rest}`, !!summary, partSignal), interrupted.promise]);
			} catch (error) {
				if (!partSignal.aborted) throw error;
			} finally {
				clearTimeout(timer);
				partSignal.removeEventListener("abort", stop);
			}
			signal.throwIfAborted();
			if (deadline.signal.aborted) break;
			if (text === undefined) await timers.setTimeout(Math.min(LIMITED_MS, Math.max(0, until - Date.now())), undefined, { signal }).catch(() => signal.throwIfAborted());
		}
		if (text) summary = text;
		else if (Date.now() >= until) late += part;
		else if (halvings > 0) for (const half of halves(part)) await add(half, halvings - 1);
		else skipped++;
	};
	for (const half of halves(said)) await add(half, HALVINGS - 1);
	if (summary) return [
		summary,
		skipped && `(Some older messages could not be summed up, and are missing here: ${skipped} ${skipped === 1 ? "part" : "parts"}.)`,
		late && `(There was no time to sum up the last of the older messages. This is how they end, as they were.)\n\n${late.length > kept ? "[...]\n\n" : ""}${late.slice(-kept).toWellFormed()}`,
	].filter(Boolean).join("\n\n");
	if (said.length <= 2 * kept) return said;
	return `(The older messages could not be summed up. This is how they start and end, as they were.)\n\n${said.slice(0, kept).toWellFormed()}\n\n[...]\n\n${said.slice(-kept).toWellFormed()}`;
}
