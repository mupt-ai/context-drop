// pi-durable's storage for one agent, kept in the org server's log as pi-durable's own writes. Each commit pi-durable
// makes is one entry of the log: the StorageWrite records of its batches (conversations, entries, tasks, submissions,
// documents), as MemoryStorage checked and detached them. The conversation is the log. An instance holds it in memory
// (a MemoryStorage) only as a copy: it opens it by applying the log's entries, a page at a time, and keeps the copy for
// the agent's next message, when it is sent only the entries it lacks.
//
// The log holds what pi-durable stores and not how it stores it, so a newer pi-durable reads an older log: its records
// are the interface every pi-durable storage keeps (`Storage`), not one backend's tables.
//
// A snapshot is a conversation's whole state, as the commits that make it, in entries of the log marked as its parts:
// a copy that reads one to its last part is that state, whatever came before it. A log from before this, of the
// SQLite statements of each transaction (legacy.ts), is moved once, by the first message to its agent: a snapshot of
// what the statements make is put after them, and the log before the snapshot is cut. Until it is cut, the statements
// are read past; a snapshot cut short (an instance that stopped in the middle) is read past too, and made again.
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
import { type Batch, isLegacy, Replay } from "./legacy.ts";
import { type At, type Entry, type Log, Written, writtenIn } from "./store.ts";
import { messageOf } from "./util.ts";

/** What an entry of this log holds: the batches of one commit, each with the seq pi-durable gave it; or a part of a
 * snapshot, whose batches go on in its next part when its last one does not end there (a batch longer than a part). */
export const FORMAT = "pi-durable-writes/1";
interface Data {
	format: typeof FORMAT;
	batches: Batch[];
	snapshot?: { id: string; part: number; parts: number };
}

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
	/** The first part of a snapshot the log is still to be cut before, the cut having failed. */
	cut?: At;
}

const fresh = (): Copy => ({ memory: new MemoryStorage(), at: { seq: 0, id: "" }, bytes: 0 });

const memoryOf = (batches: readonly Batch[]) => {
	const memory = new MemoryStorage();
	for (const b of batches) memory.prepareCommit(b.writes, b.seq as Seq).apply();
	return memory;
};

// openCopy brings a copy of the log up to date, or makes one from nothing: it is sent the log a page at a time, each
// asked for from the last commit of the one before. A copy the log does not continue (another conversation's, or one
// the log was made again from) is made again from the log's beginning, once. A log in SQLite statements is moved: by a
// message (move), into the log, as a snapshot after them, and the log cut before it; by a read, into the copy alone.
export async function openCopy(log: Log, copy?: Copy, move = false): Promise<Copy> {
	for (let again = true; ; again = false) {
		const reading = new Reading(copy ?? fresh());
		copy = undefined;
		try {
			await reading.follow(log);
			const made = reading.copy;
			if (reading.replay) {
				const { batches, memory } = await reading.replay.writes();
				made.memory = memory;
				if (move) reading.cut = await sendSnapshot(log, made, batches);
				process.stderr.write(`${JSON.stringify({ severity: "NOTICE", message: move ? "an agent's log was moved from SQLite statements to pi-durable's writes" : "an agent's log in SQLite statements was read as pi-durable's writes", seq: made.at.seq })}\n`);
			}
			// Cutting the statements off only saves the next cold read from reading past them: a cut that fails is kept with
			// the copy, and made by the next message, on this instance or (reading past the statements) any other.
			const cut = reading.cut ?? made.cut;
			if (move && cut) {
				made.cut = await log.trim(cut.seq, cut.id).then(
					() => undefined,
					(error) => {
						process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `an agent's log was not cut before its snapshot: ${messageOf(error)}`, seq: cut.seq })}\n`);
						return cut;
					},
				);
			}
			return made;
		} catch (error) {
			if (!again || writtenIn(error)) throw error;
			process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `an agent's copy is made again from the log: ${messageOf(error)}`, seq: reading.copy.at.seq })}\n`);
		} finally {
			await reading.replay?.discard();
		}
	}
}

// Reading is one copy being brought up to the log.
class Reading {
	copy: Copy;
	/** The SQLite statements read since the log's beginning, run again, while no snapshot has come after them. */
	replay?: Replay;
	/** The first part of a whole snapshot after SQLite statements: the log before it is to be cut. */
	cut?: At;
	/** A snapshot whose parts are being read: its first, the part next to come, and its batches so far. */
	#snapshot?: { first: At; id: string; next: number; batches: Batch[]; afterStatements: boolean };

	constructor(copy: Copy) {
		this.copy = copy;
	}

	async follow(log: Log) {
		for (let first = true; ; first = false) {
			const opened = await log.open(this.copy.at.seq, this.copy.at.id);
			if (opened.reset) throw new Error(first ? "the copy is not a beginning of the log" : "the log changed while it was read");
			const entries = opened.entries ?? [];
			if (opened.more && entries.length === 0) throw new Error("the server sent an empty page of the log, with more to come");
			for (const entry of entries) {
				await this.#take(entry);
				this.copy.at = { seq: entry.seq, id: entry.id };
				this.copy.bytes += entry.data.length;
			}
			if (!opened.more) return;
		}
	}

	async #take(entry: Entry) {
		if (isLegacy(entry.data)) {
			// Statements come only before pi-durable's writes: at the log's beginning, or after a snapshot cut short.
			if (this.copy.bytes > 0 && !this.replay) throw new Error("the log goes on in SQLite statements after pi-durable's writes");
			this.#snapshot = undefined;
			this.replay ??= await Replay.open();
			await this.replay.apply(entry);
			return;
		}
		const data = parse(entry);
		const part = data.snapshot;
		if (part) {
			// A part out of turn is of a snapshot cut short, which the next one, from its first part, takes the place of.
			if (part.part === 1) this.#snapshot = { first: { seq: entry.seq, id: entry.id }, id: part.id, next: 1, batches: [], afterStatements: !!this.replay };
			const s = this.#snapshot;
			if (!s || s.id !== part.id || s.next !== part.part) return void (this.#snapshot = undefined);
			for (const b of data.batches) {
				const last = s.batches.at(-1);
				if (last && last.seq === b.seq) last.writes.push(...b.writes);
				else s.batches.push({ seq: b.seq, writes: [...b.writes] });
			}
			s.next++;
			if (part.part < part.parts) return;
			this.#snapshot = undefined;
			this.copy.memory = memoryOf(s.batches);
			if (s.afterStatements) this.cut = s.first;
			await this.replay?.discard();
			this.replay = undefined;
			return;
		}
		if (this.replay) throw new Error("the log goes on in pi-durable's writes after SQLite statements, with no snapshot of them");
		if (this.#snapshot) throw new Error("the log goes on after a snapshot cut short");
		for (const batch of data.batches) this.copy.memory.prepareCommit(batch.writes, batch.seq as Seq).apply();
	}
}

// How large a part of a snapshot is, at most, in characters of JSON: well inside a page of the log and an entry's cap,
// unless one write alone is larger. Tests make it smaller.
export const snapshotLimits = { part: 3 << 20 };

// sendSnapshot puts batches in the log after copy's place, as a snapshot's parts, and returns its first.
async function sendSnapshot(log: Log, copy: Copy, batches: readonly Batch[]): Promise<At> {
	const parts: Batch[][] = [[]];
	let size = 0;
	for (const b of batches) {
		for (const w of b.writes) {
			const n = JSON.stringify(w).length;
			if (size > 0 && size + n > snapshotLimits.part) {
				parts.push([]);
				size = 0;
			}
			const part = parts.at(-1)!;
			const last = part.at(-1);
			if (last && last.seq === b.seq) last.writes.push(w);
			else part.push({ seq: b.seq, writes: [w] });
			size += n;
		}
	}
	const id = randomUUID();
	let first: At | undefined;
	for (const [i, part] of parts.entries()) {
		const data = JSON.stringify({ format: FORMAT, batches: part, snapshot: { id, part: i + 1, parts: parts.length } } satisfies Data);
		const entry = { seq: copy.at.seq + 1, id: randomUUID(), data };
		await send(log, entry);
		copy.at = { seq: entry.seq, id: entry.id };
		copy.bytes += data.length;
		first ??= copy.at;
	}
	return first!;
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
		const done: Batch[] = [];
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
				done.push({ seq: prepared.apply(), writes: prepared.writes as StorageWrite[] });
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
