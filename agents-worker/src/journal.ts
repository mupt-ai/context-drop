// pi-durable's storage for one agent, kept in the org server's log as pi-durable's own writes. Each commit pi-durable
// makes is one entry of the log: the StorageWrite records of its batches (conversations, entries, tasks, submissions,
// documents), as MemoryStorage checked and detached them. The conversation is the log. An instance holds it in memory
// (a MemoryStorage) only as a copy: it opens it by applying the log's entries, a page at a time, and keeps the copy for
// the agent's next message, when it is sent only the entries it lacks.
//
// The log holds what pi-durable stores and not how it stores it, so a newer pi-durable reads an older log: its records
// are the interface every pi-durable storage keeps (`Storage`), not one backend's tables. An agent whose log began
// before this (store.ts: the SQLite statements of each transaction) keeps that log, and that storage: a log's first
// entry says which it is.
import { randomUUID } from "node:crypto";
import type { Context } from "@earendil-works/chord/context";
import type {
	CommitResult,
	ConversationId,
	ConversationQuery,
	Cursor,
	DocumentAddress,
	DocumentId,
	DocumentPoint,
	DocumentQuery,
	EntryId,
	EntryQuery,
	Id,
	Seq,
	Storage,
	StorageWrite,
	SubmissionId,
	SubmissionQuery,
	TaskId,
	TaskQuery,
} from "@earendil-works/pi-durable";
import { MemoryStorage } from "@earendil-works/pi-durable";
import { type At, type Entry, type Log, Written } from "./store.ts";
import { messageOf } from "./util.ts";

/** What an entry of this log holds: the batches of one commit, each with the seq pi-durable gave it. */
export const FORMAT = "pi-durable-writes/1";
interface Data {
	format: typeof FORMAT;
	batches: { seq: number; writes: readonly StorageWrite[] }[];
}

/** Legacy means the log is another storage's: the SQLite statements store.ts logs. */
export const LEGACY = Symbol("legacy");

// An entry of the SQLite log is a JSON array of statements; one of this log is a JSON object.
const isLegacy = (data: string) => data.trimStart().startsWith("[");

function parse(entry: Entry): Data {
	const data = JSON.parse(entry.data) as Data;
	if (data?.format !== FORMAT || !Array.isArray(data.batches)) throw new Error(`the log's entry ${entry.seq} is not pi-durable's writes`);
	return data;
}

/** Copy is an agent's conversation in this instance's memory, as far as the log's commit at. */
export interface Copy {
	memory: MemoryStorage;
	at: At;
	/** The size of the log's entries it was made from, which is about what it holds. */
	bytes: number;
}

const fresh = (): Copy => ({ memory: new MemoryStorage(), at: { seq: 0, id: "" }, bytes: 0 });

// openCopy brings a copy of the log up to date, or makes one from nothing: it is sent the log a page at a time, each
// asked for from the last commit of the one before. A copy the log does not continue (another conversation's, or one
// the log was made again from) is made again from the log's beginning, once. It returns LEGACY for a log of the
// SQLite storage, which it does not read past its first entry.
export async function openCopy(log: Log, copy?: Copy): Promise<Copy | typeof LEGACY> {
	for (let again = true; ; again = false) {
		const made = copy ?? fresh();
		copy = undefined;
		try {
			if (await follow(log, made)) return made;
			if (made.at.seq === 0) return LEGACY;
			throw new Error("the log goes on in SQLite statements after pi-durable's writes");
		} catch (error) {
			if (!again || error instanceof Written) throw error;
			process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `an agent's copy is made again from the log: ${messageOf(error)}`, seq: made.at.seq })}\n`);
		}
	}
}

// follow applies the log's entries after copy's to it. It answers false for a log in SQLite statements: at its
// beginning, before anything was applied, or (an error then) after.
async function follow(log: Log, copy: Copy): Promise<boolean> {
	for (let first = true; ; first = false) {
		const opened = await log.open(copy.at.seq, copy.at.id);
		if (opened.reset) throw new Error(first ? "the copy is not a beginning of the log" : "the log changed while it was read");
		const entries = opened.entries ?? [];
		if (opened.more && entries.length === 0) throw new Error("the server sent an empty page of the log, with more to come");
		for (const entry of entries) {
			if (isLegacy(entry.data)) return false;
			for (const batch of parse(entry).batches) copy.memory.prepareCommit(batch.writes, batch.seq as Seq).apply();
			copy.at = { seq: entry.seq, id: entry.id };
			copy.bytes += entry.data.length;
		}
		if (!opened.more) return true;
	}
}

// How often a commit the server did not answer is sent again, and how long after the last try the next one waits.
const COMMIT_TRIES = 3;
const RETRY_MS = 200;

// stored says whether the log has entry, as the server says when it is asked for the log after it: a reset is a log
// whose entry there is not this one.
async function stored(log: Log, entry: Entry) {
	return !(await log.open(entry.seq, entry.id)).reset;
}

// send puts entry in the log. A try the server did not answer may have been kept, so a refusal after one (another
// entry there) is checked against the log: it may be this entry.
async function send(log: Log, entry: Entry) {
	for (let tries = 1; ; tries++) {
		try {
			return await log.commit(entry);
		} catch (error) {
			if (error instanceof Written) {
				if (tries > 1 && (await stored(log, entry))) return;
				throw error;
			}
			if (tries >= COMMIT_TRIES) throw error;
			await new Promise((resolve) => setTimeout(resolve, RETRY_MS * tries));
		}
	}
}

/**
 * JournalStorage is pi-durable's Storage on a copy and the log: a commit is checked and applied in memory, then sent
 * to the log, and only then told stored. Reads wait for a commit underway, so none returns what the log may not have.
 * A commit that may not be in the log (the server did not say) breaks the storage: every call after it fails, and the
 * copy is not used again. Closing it leaves the copy, for the agent's next message.
 */
export class JournalStorage implements Storage {
	readonly #copy: Copy;
	readonly #log: Log | undefined;
	#writing: Promise<void> | undefined;
	#broken: unknown;
	#closed = false;

	/** A storage that writes to log; without one, a reader's, whose commits are refused. */
	constructor(copy: Copy, log?: Log) {
		this.#copy = copy;
		this.#log = log;
	}

	/** broken says the copy may be ahead of the log, so it is not to be used again. */
	get broken() {
		return this.#broken !== undefined;
	}

	#usable() {
		if (this.#broken !== undefined) throw new Error("the agent's storage failed to write to the log", { cause: this.#broken });
		if (this.#closed) throw new Error("the agent's storage is closed");
	}

	async #read<T>(read: (memory: MemoryStorage) => Promise<T>): Promise<T> {
		await this.#writing;
		this.#usable();
		return read(this.#copy.memory);
	}

	async commit(batches: readonly (readonly StorageWrite[])[], receive: (index: number, seq: Seq) => void, _context: Context): Promise<CommitResult> {
		this.#usable();
		if (!this.#log) throw new Error("a reader does not write to the agent's conversation");
		const { memory, at } = this.#copy;
		const done: Data["batches"] = [];
		let refused: { error: unknown } | undefined;
		let written = () => {};
		this.#writing = new Promise<void>((resolve) => (written = resolve));
		try {
			for (const writes of batches) {
				let prepared: ReturnType<MemoryStorage["prepareCommit"]>;
				try {
					prepared = memory.prepareCommit(writes);
				} catch (error) {
					refused = { error };
					break;
				}
				done.push({ seq: prepared.apply(), writes: prepared.writes });
			}
			if (done.length > 0) {
				const data = JSON.stringify({ format: FORMAT, batches: done } satisfies Data);
				const entry = { seq: at.seq + 1, id: randomUUID(), data };
				await send(this.#log, entry);
				this.#copy.at = { seq: entry.seq, id: entry.id };
				this.#copy.bytes += data.length;
			}
		} catch (error) {
			// The copy is ahead of the log: whatever the log has, the next open finds out from it.
			this.#broken = error;
			throw error;
		} finally {
			this.#writing = undefined;
			written();
		}
		for (const [index, batch] of done.entries()) receive(index, batch.seq as Seq);
		return refused ? { kind: "refused", stored: done.length, refused: refused.error } : { kind: "stored", stored: done.length };
	}

	async mintId<I extends Id<string>>(): Promise<I> {
		this.#usable();
		return this.#copy.memory.mintId<I>();
	}

	conversation(id: ConversationId, context: Context) {
		return this.#read((m) => m.conversation(id, context));
	}
	scanConversations(query: ConversationQuery, limit: number, cursor: Cursor | undefined, context: Context) {
		return this.#read((m) => m.scanConversations(query, limit, cursor, context));
	}
	entry(id: EntryId, context: Context): ReturnType<MemoryStorage["entry"]>;
	entry(conversationId: ConversationId, id: EntryId, context: Context): ReturnType<MemoryStorage["entry"]>;
	entry(a: ConversationId | EntryId, b: EntryId | Context, c?: Context) {
		return this.#read((m) => (c === undefined ? m.entry(a as EntryId, b as Context) : m.entry(a as ConversationId, b as EntryId, c)));
	}
	findLatestHeadMarker(conversationId: ConversationId, atOrBeforeEntryId: EntryId | undefined, context: Context) {
		return this.#read((m) => m.findLatestHeadMarker(conversationId, atOrBeforeEntryId, context));
	}
	scanEntries(query: EntryQuery, limit: number, cursor: Cursor | undefined, context: Context) {
		return this.#read((m) => m.scanEntries(query, limit, cursor, context));
	}
	task(id: TaskId, context: Context) {
		return this.#read((m) => m.task(id, context));
	}
	scanTasks(query: TaskQuery, limit: number, cursor: Cursor | undefined, context: Context) {
		return this.#read((m) => m.scanTasks(query, limit, cursor, context));
	}
	submission(id: SubmissionId, context: Context) {
		return this.#read((m) => m.submission(id, context));
	}
	scanSubmissions(query: SubmissionQuery, limit: number, cursor: Cursor | undefined, context: Context) {
		return this.#read((m) => m.scanSubmissions(query, limit, cursor, context));
	}
	submissionByRequest(conversationId: ConversationId, requestId: string, context: Context) {
		return this.#read((m) => m.submissionByRequest(conversationId, requestId, context));
	}
	findDocument(address: DocumentAddress, at: DocumentPoint, context: Context) {
		return this.#read((m) => m.findDocument(address, at, context));
	}
	document(id: DocumentId, at: DocumentPoint, context: Context) {
		return this.#read((m) => m.document(id, at, context));
	}
	scanDocuments(query: DocumentQuery, limit: number, cursor: Cursor | undefined, context: Context) {
		return this.#read((m) => m.scanDocuments(query, limit, cursor, context));
	}

	async close(_context: Context) {
		await this.#writing;
		this.#closed = true;
	}
}

// Copies kept between an agent's messages, the least recently used dropped once they hold more than the cap: an
// instance that has an agent's copy is sent only the entries it lacks.
// Megabytes, multiplied rather than shifted: a shift is 32-bit, and wraps past 2047.
const megabytes = Number(process.env.AGENTS_WORKER_CACHE_MB ?? 256);
const CAP = (Number.isFinite(megabytes) && megabytes >= 0 ? megabytes : 256) * 1024 * 1024;
const kept = new Map<string, Copy>();

/** take is the copy kept under key, which is no longer kept: whoever takes it puts it back once it is done with it. */
export function take(key: string): Copy | undefined {
	const copy = kept.get(key);
	kept.delete(key);
	return copy;
}

/** keep keeps copy under key, as the most recently used, and drops the least recently used past the cap. */
export function keep(key: string, copy: Copy) {
	kept.delete(key);
	kept.set(key, copy);
	let total = 0;
	for (const c of kept.values()) total += c.bytes;
	for (const [k, c] of kept) {
		if (total <= CAP || k === key) break;
		kept.delete(k);
		total -= c.bytes;
	}
}

/** drop forgets the copy kept under key. */
export function drop(key: string) {
	kept.delete(key);
}
