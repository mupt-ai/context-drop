// What the worker's tests share: an agent's log as the org server keeps it, and everything a storage holds.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import type { Storage } from "@earendil-works/pi-durable";
import { type Entry, Written } from "../src/store.ts";

// LogFake is one agent's log as the org server keeps it: read pageSize entries a page, a commit refused with Written
// where the log already has an entry. fail fails that many commits (500) before storing them; lose stores that many
// and then fails to answer. opens are the places pages were asked for from.
export class LogFake {
	entries: Entry[];
	/** Where its checkpoint is kept; without one, the server is from before checkpoints. */
	checkpoint?: CheckpointFake;
	opens: { seq: number; id: string }[] = [];
	fail = 0;
	lose = 0;
	commits = 0;
	/** When set, the log is replaced by this one once that many pages have been read. */
	replace?: { after: number; by: Entry[] };
	pageSize: number;
	constructor(entries: Entry[] = [], pageSize = 1000) {
		this.entries = entries;
		this.pageSize = pageSize;
	}
	open = async (seq: number, id: string) => {
		this.opens.push({ seq, id });
		if (this.replace && this.opens.length > this.replace.after) {
			this.entries = this.replace.by;
			this.replace = undefined;
		}
		const at = seq === 0 ? -1 : this.entries.findIndex((e) => e.seq === seq);
		if (seq !== 0 && (at < 0 || this.entries[at].id !== id)) return { reset: true, entries: [] };
		const rest = this.entries.slice(at + 1);
		return { entries: rest.slice(0, this.pageSize), more: rest.length > this.pageSize };
	};
	/** When set, a commit it says yes to fails (500), and is not stored. */
	refuse?: (entry: Entry) => boolean;
	commit = async (entry: Entry) => {
		this.commits++;
		if (this.refuse?.(entry)) throw new Error("the server answered 500 to the log: refused");
		if (this.fail > 0) {
			this.fail--;
			throw new Error("the server answered 500 to the log: database down");
		}
		if (entry.seq !== (this.entries.at(-1)?.seq ?? 0) + 1) throw new Written();
		this.entries.push({ ...entry });
		if (this.lose > 0) {
			this.lose--;
			throw new Error("fetch failed");
		}
	};
}

// CheckpointFake is where the org server keeps an agent's checkpoint: parts at places that need not follow each other,
// one refused with Written where there is one, those before a part deleted by a cut there.
export class CheckpointFake {
	parts: Entry[] = [];
	pageSize: number;
	constructor(parts: Entry[] = [], pageSize = 2) {
		this.parts = parts;
		this.pageSize = pageSize;
	}
	open = async (seq: number, id: string) => {
		if (seq !== 0 && !this.parts.some((p) => p.seq === seq && p.id === id)) return { reset: true, entries: [] };
		const rest = this.parts.filter((p) => p.seq > seq);
		return { entries: rest.slice(0, this.pageSize), more: rest.length > this.pageSize };
	};
	commit = async (part: Entry) => {
		if (this.parts.some((p) => p.seq === part.seq)) throw new Written();
		this.parts = [...this.parts, { ...part }].sort((a, b) => a.seq - b.seq);
	};
	trim = async (seq: number, id: string) => {
		if (!this.parts.some((p) => p.seq === seq && p.id === id)) throw new Written();
		this.parts = this.parts.filter((p) => p.seq >= seq);
	};
}

// all reads every page of a scan.
export async function all<T>(scan: (cursor: unknown) => Promise<{ items: readonly T[]; next?: unknown }>): Promise<T[]> {
	const out: T[] = [];
	for (let cursor: unknown; ; ) {
		const page = await scan(cursor);
		out.push(...page.items);
		if (page.next === undefined) return out;
		cursor = page.next;
	}
}

// dump is everything a storage holds, through pi-durable's Storage alone: its records, and its documents at every
// commit, with what reading one there says when it keeps no history.
export async function dump(storage: Storage, lastSeq: number) {
	// biome-ignore lint: cursors are the storage's own
	const c = (cursor: unknown) => cursor as any;
	const conversations = await all((cursor) => storage.scanConversations({}, 50, c(cursor), ctx));
	const tasks = await all((cursor) => storage.scanTasks({}, 50, c(cursor), ctx));
	const submissions = await all((cursor) => storage.scanSubmissions({}, 50, c(cursor), ctx));
	const entries: unknown[] = [];
	for (const conversation of conversations) {
		const scanned = await all((cursor) => storage.scanEntries({ conversationId: conversation.id, order: "ascending" }, 50, c(cursor), ctx));
		for (const entry of scanned) entries.push({ conversation: conversation.id, entry, stored: await storage.entry(entry.id, ctx) });
	}
	const scopes = [
		{ kind: "session" as const },
		...conversations.map((x) => ({ kind: "conversation" as const, conversationId: x.id })),
		...tasks.map((t) => ({ kind: "task" as const, taskId: t.id })),
	];
	const documents: unknown[] = [];
	for (const at of ["current" as const, ...Array.from({ length: Math.min(lastSeq, 120) }, (_, i) => i + 1)]) {
		for (const scope of scopes) {
			// biome-ignore lint: a point is a Seq
			const point = at as any;
			const records = await all((cursor) => storage.scanDocuments({ scope, at: point }, 50, c(cursor), ctx)).catch((e: Error) => e.message);
			const values = typeof records === "string" ? [] : await Promise.all(records.map((r) => storage.document(r.id, point, ctx).catch((e: Error) => e.message)));
			documents.push({ at, scope, records, values });
		}
	}
	// JSON drops what a record leaves undefined, as the log does.
	return JSON.parse(JSON.stringify({ conversations, tasks, submissions, entries, documents }));
}

