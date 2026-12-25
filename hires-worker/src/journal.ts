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
// a copy that reads one to its last part is that state, whatever came before it. Logs from before pi-durable's writes
// were the log were moved into one each, so such a log begins with a snapshot; one cut short (an instance that
// stopped in the middle) is read past.
//
// A checkpoint is a snapshot the server keeps apart from the log's entries, so an instance with no copy is not sent a
// long conversation's whole log: it reads the checkpoint, and then the log from the entry it was made at. It is
// smaller than the log up to there, as it holds only the writes nothing later took the place of (held.ts), and is
// compressed. It is only a shortcut: the log is kept whole, and with no checkpoint, or one that can't be used, the
// log is read from its beginning.
import { randomUUID } from "node:crypto";
import { promisify } from "node:util";
import { gunzip, gzip } from "node:zlib";
import type { Context } from "@earendil-works/chord/context";
import { MemoryStorage, type CommitResult, type Seq, type Storage, type StorageWrite } from "@earendil-works/pi-durable";
import { Held } from "./held.ts";
import { type At, type Entry, type Log, Written, writtenIn } from "./store.ts";
import { messageOf } from "./util.ts";

/** One commit's writes, at the seq pi-durable gave it. */
export interface Batch {
	seq: number;
	writes: StorageWrite[];
}

/** What an entry of this log holds: the batches of one commit, each with the seq pi-durable gave it; or a part of a
 * snapshot, whose batches go on in its next part when its last one does not end there (a batch longer than a part).
 * The last part is the one that is number parts; a checkpoint's says so only there, and each of its parts has the
 * log's entry it was made at. */
export const FORMAT = "pi-durable-writes/1";
interface Data {
	format: typeof FORMAT;
	batches: Batch[];
	snapshot?: { id: string; part: number; parts?: number; at?: At };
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
	/** The writes a checkpoint of it holds. */
	held: Held;
	/** Its last checkpoint: how many of its bytes that has, and the size it is kept at. */
	saved: { bytes: number; size: number };
}

const fresh = (): Copy => ({ memory: new MemoryStorage(), at: { seq: 0, id: "" }, bytes: 0, held: new Held(), saved: { bytes: 0, size: 0 } });

function apply(copy: Copy, { seq, writes }: Batch) {
	const prepared = copy.memory.prepareCommit(writes, seq as Seq);
	prepared.apply();
	copy.held.add({ seq, writes: prepared.writes as StorageWrite[] });
}

const warn = (message: string, info: object) => process.stderr.write(`${JSON.stringify({ severity: "WARNING", message, ...info })}\n`);

// openCopy brings a copy of the log up to date, or makes one from nothing: it is sent the log a page at a time, each
// asked for from the last commit of the one before. One made from nothing begins at the log's checkpoint, if it has one.
// A copy the log does not continue (another conversation's, or one the log was made again from) is made again from the
// log's beginning, once.
export async function openCopy(log: Log, copy?: Copy): Promise<Copy> {
	for (let again = true; ; again = false) {
		const reading = new Reading(copy ?? (again ? await fromCheckpoint(log) : undefined) ?? fresh());
		copy = undefined;
		try {
			await reading.follow(log);
			return reading.copy;
		} catch (error) {
			if (!again || writtenIn(error)) throw error;
			warn(`an agent's copy is made again from the log: ${messageOf(error)}`, { seq: reading.copy.at.seq });
		}
	}
}

// fromCheckpoint is a copy as far as the log's checkpoint, if it has one that can be read.
async function fromCheckpoint({ checkpoint }: Log): Promise<Copy | undefined> {
	if (!checkpoint) return undefined;
	let size = 0;
	const open = async (seq: number, id: string) => {
		const opened = await checkpoint.open(seq, id);
		const entries = await Promise.all((opened.entries ?? []).map(async (e) => ({ ...e, data: await unpack(e.data) })));
		for (const e of opened.entries ?? []) size += e.data.length;
		return { ...opened, entries };
	};
	const reading = new Reading(fresh());
	try {
		await reading.follow({ open });
	} catch (error) {
		warn(`an agent's checkpoint was not read: ${messageOf(error)}`, {});
		return undefined;
	}
	const { copy, whole } = reading;
	return whole?.at && { ...copy, at: whole.at, bytes: whole.bytes, saved: { bytes: whole.bytes, size } };
}

const pack = async (data: string) => (await promisify(gzip)(data)).toString("base64");
const unpack = async (data: string) => (await promisify(gunzip)(Buffer.from(data, "base64"))).toString();

// Reading is one copy being brought up to the log.
class Reading {
	copy: Copy;
	/** The last whole snapshot read: the log's entry it was made at, for a checkpoint, and its size. */
	whole?: { at?: At; bytes: number };
	/** A snapshot whose parts are being read: its ID, the part next to come, and its batches and size so far. */
	#snapshot?: { id: string; next: number; batches: Batch[]; bytes: number };

	constructor(copy: Copy) {
		this.copy = copy;
	}

	async follow(log: Pick<Log, "open">) {
		for (let first = true; ; first = false) {
			const opened = await log.open(this.copy.at.seq, this.copy.at.id);
			if (opened.reset) throw new Error(first ? "the copy is not a beginning of the log" : "the log changed while it was read");
			const entries = opened.entries ?? [];
			if (opened.more && entries.length === 0) throw new Error("the server sent an empty page of the log, with more to come");
			for (const entry of entries) {
				this.copy.bytes += entry.data.length;
				this.#take(entry);
				this.copy.at = { seq: entry.seq, id: entry.id };
			}
			if (!opened.more) return;
		}
	}

	#take(entry: Entry) {
		const data = parse(entry);
		const part = data.snapshot;
		if (part) {
			// A part out of turn is of a snapshot cut short, which the next one, from its first part, takes the place of.
			if (part.part === 1) this.#snapshot = { id: part.id, next: 1, batches: [], bytes: 0 };
			const s = this.#snapshot;
			if (!s || s.id !== part.id || s.next !== part.part) return void (this.#snapshot = undefined);
			for (const b of data.batches) {
				const last = s.batches.at(-1);
				if (last && last.seq === b.seq) last.writes.push(...b.writes);
				else s.batches.push({ seq: b.seq, writes: [...b.writes] });
			}
			s.next++;
			s.bytes += entry.data.length;
			if (part.part !== part.parts) return;
			this.#snapshot = undefined;
			Object.assign(this.copy, { memory: new MemoryStorage(), held: new Held(), bytes: s.bytes });
			for (const b of s.batches) apply(this.copy, b);
			this.whole = { at: part.at, bytes: s.bytes };
			return;
		}
		if (this.#snapshot) throw new Error("the log goes on after a snapshot cut short");
		for (const batch of data.batches) apply(this.copy, batch);
	}
}

// How much the log grows before a checkpoint is made again. It also grows by at least the size the last one is kept
// at, so a conversation of images, which hardly compress, is not written over and over.
const CHECKPOINT_BYTES = 8 * 1024 * 1024;
// About how much of a checkpoint one of its parts holds, before it is compressed.
const PART_BYTES = 3 * 1024 * 1024;
// A checkpoint's parts are kept from the place this many times that of the log's entry it was made at, so a later one
// comes after it, and of two instances making one at the same entry, one finds the place taken. No agent that fits in
// an instance's memory has as many parts.
const PLACES = 1024;

// partsOf are the batches of a checkpoint's parts, made one at a time: a long conversation is never held as text whole.
function* partsOf(held: Held): Generator<Batch[]> {
	let part: Batch[] = [];
	let size = 0;
	for (const { seq, writes } of held.batches()) {
		let batch: Batch = { seq, writes: [] };
		part.push(batch);
		for (const write of writes) {
			const n = JSON.stringify(write).length;
			if (size > 0 && size + n > PART_BYTES) {
				yield part;
				part = [(batch = { seq, writes: [] })];
				size = 0;
			}
			batch.writes.push(write);
			size += n;
		}
	}
	yield part;
}

/** checkpoint has the server keep a checkpoint of copy once the log has grown by every bytes since the last one, and
 * then deletes the ones before it. One that could not be kept is only a cold instance's longer read: it is tried again
 * once the log has grown as much again. */
export async function checkpoint({ checkpoint: kept }: Log, copy: Copy, every = CHECKPOINT_BYTES) {
	if (!kept || copy.bytes - copy.saved.bytes < Math.max(every, copy.saved.size)) return;
	const { at } = copy;
	const id = randomUUID();
	let size = 0;
	try {
		const parts = partsOf(copy.held);
		for (let n = 1, part = parts.next(); !part.done; n++) {
			const next = parts.next();
			const snapshot = { id, part: n, ...(next.done && { parts: n }), at };
			const data = await pack(JSON.stringify({ format: FORMAT, batches: part.value, snapshot } satisfies Data));
			await kept.commit({ seq: at.seq * PLACES + n, id: `${id}/${n}`, data });
			size += data.length;
			part = next;
		}
		await kept.trim(at.seq * PLACES + 1, `${id}/1`);
	} catch (error) {
		// Written is another instance making one at the same entry.
		if (!writtenIn(error)) warn(`an agent's checkpoint was not kept: ${messageOf(error)}`, { seq: at.seq });
	}
	copy.saved = { bytes: copy.bytes, size };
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
				const batch = { seq: prepared.apply(), writes: prepared.writes as StorageWrite[] };
				this.#copy.held.add(batch);
				done.push(batch);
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

	// All reads pass the same durability barrier. Keep the SDK's signatures
	// (including entry's overloads) instead of duplicating its query API.
	#read<K extends keyof Omit<Storage, "commit" | "close" | "publishing">>(method: K): Storage[K] {
		return (async (...args: unknown[]) => {
			while (this.#writing) await this.#writing;
			this.#usable();
			const { memory } = this.#copy;
			return Reflect.apply(memory[method], memory, args);
		}) as Storage[K];
	}

	mintId = this.#read("mintId");
	conversation = this.#read("conversation");
	scanConversations = this.#read("scanConversations");
	entry = this.#read("entry");
	findLatestHeadMarker = this.#read("findLatestHeadMarker");
	scanEntries = this.#read("scanEntries");
	task = this.#read("task");
	scanTasks = this.#read("scanTasks");
	submission = this.#read("submission");
	scanSubmissions = this.#read("scanSubmissions");
	submissionByRequest = this.#read("submissionByRequest");
	findDocument = this.#read("findDocument");
	document = this.#read("document");
	scanDocuments = this.#read("scanDocuments");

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
