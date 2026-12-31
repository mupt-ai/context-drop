// A summary of older messages that cannot be made in one go is made in parts: without one, every later message would fail.


// A part that cannot be summed up is halved this many times before it is skipped.
const HALVINGS = 5;
const PARTS_MS = 3 * 60_000;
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

/** Sums up what was said in parts, folding each into the summary so far. ask gives an empty string for a summary that is no use. */
export async function sumUpInParts({ said, rest }: { said: string; rest: string }, contextWindow: number, ask: (prompt: string) => Promise<string>): Promise<string> {
	const until = Date.now() + PARTS_MS;
	let summary = "", skipped = 0;
	const add = async (part: string, halvings: number): Promise<void> => {
		const text = Date.now() < until && await ask(`${OPEN}${summary && `[Summary so far]: ${summary}\n\n`}${part.toWellFormed()}${rest}`);
		if (text) summary = text;
		else if (halvings > 0 && Date.now() < until) for (const half of halves(part)) await add(half, halvings - 1);
		else skipped++;
	};
	for (const half of halves(said)) await add(half, HALVINGS - 1);
	if (summary) return skipped ? `${summary}\n\n(Some older messages could not be summed up, and are missing here: ${skipped} ${skipped === 1 ? "part" : "parts"}.)` : summary;
	const kept = Math.min(KEPT_CHARS, Math.floor(contextWindow / 2));
	if (said.length <= 2 * kept) return said;
	return `(The older messages could not be summed up. This is how they start and end, as they were.)\n\n${said.slice(0, kept).toWellFormed()}\n\n[...]\n\n${said.slice(-kept).toWellFormed()}`;
}
