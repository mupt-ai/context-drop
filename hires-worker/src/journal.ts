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
import { createHash, randomUUID } from "node:crypto";
import type { Context } from "@earendil-works/chord/context";
import { MemoryStorage, ROOT_CONVERSATION_ID, type CommitResult, type Seq, type Storage, type StorageWrite, type TaskId } from "@earendil-works/pi-durable";
import { type At, type Entry, type Log, Written, writtenIn } from "./store.ts";
import { messageOf } from "./util.ts";

/** One commit's writes, at the seq pi-durable gave it. */
export interface Batch {
	seq: number;
	writes: StorageWrite[];
}

/** What an entry of this log holds: the batches of one commit, each with the seq pi-durable gave it; or a part of a
 * snapshot, whose batches go on in its next part when its last one does not end there (a batch longer than a part). */
export const FORMAT = "pi-durable-writes/1";
interface Data {
	format: typeof FORMAT;
	batches: Batch[];
	snapshot?: { id: string; part: number; parts: number };
	invocation?: Invocation | null;
}

// An invocation remains unresolved until a known SDK outcome and pi’s
// corresponding checkpoint advance are committed together.
interface Invocation {
	input: string;
	task: TaskId;
	checkpoint: string;
}

export class UncertainInvocation extends Error {
	constructor() { super("A model request may have been sent without a known outcome."); }
}

const checkpointKey = (checkpoint: unknown) => createHash("sha256").update(JSON.stringify(checkpoint) ?? "").digest("hex");

function parse(entry: Entry): Data {
	const data = JSON.parse(entry.data) as Data;
	if (data?.format !== FORMAT || !Array.isArray(data.batches)) throw new Error(`the log's entry ${entry.seq} is not pi-durable's writes`);
	return data;
}

/** Copy is an agent's conversation in this instance's memory, as far as the log's commit at. */
export interface Copy {
	memory: MemoryStorage;
	at: At;
	invocation?: Invocation;
	/** The size of the log's entries it was made from, which is about what it holds. */
	bytes: number;
}

const fresh = (): Copy => ({ memory: new MemoryStorage(), at: { seq: 0, id: "" }, bytes: 0 });

const memoryOf = (batches: readonly Batch[]) => {
	const memory = new MemoryStorage();
	for (const b of batches) memory.prepareCommit(b.writes, b.seq as Seq).apply();
	return memory;
};

// openCopy brings a copy of the log up to date, or makes one from nothing: it is sent the log a page at a time, each
// asked for from the last commit of the one before. A copy the log does not continue (another conversation's, or one
// the log was made again from) is made again from the log's beginning, once.
export async function openCopy(log: Log, copy?: Copy): Promise<Copy> {
	for (let again = true; ; again = false) {
		const reading = new Reading(copy ?? fresh());
		copy = undefined;
		try {
			await reading.follow(log);
			return reading.copy;
		} catch (error) {
			if (!again || writtenIn(error)) throw error;
			process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `an agent's copy is made again from the log: ${messageOf(error)}`, seq: reading.copy.at.seq })}\n`);
		}
	}
}

// Reading is one copy being brought up to the log.
class Reading {
	copy: Copy;
	/** A snapshot whose parts are being read: its ID, the part next to come, and its batches so far. */
	#snapshot?: { id: string; next: number; batches: Batch[] };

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
				this.#take(entry);
				this.copy.at = { seq: entry.seq, id: entry.id };
				this.copy.bytes += entry.data.length;
			}
			if (!opened.more) return;
		}
	}

	#take(entry: Entry) {
		const data = parse(entry);
		const part = data.snapshot;
		if (part) {
			// A part out of turn is of a snapshot cut short, which the next one, from its first part, takes the place of.
			if (part.part === 1) this.#snapshot = { id: part.id, next: 1, batches: [] };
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
			this.copy.invocation = data.invocation ?? undefined;
			return;
		}
		if (this.#snapshot) throw new Error("the log goes on after a snapshot cut short");
		for (const batch of data.batches) this.copy.memory.prepareCommit(batch.writes, batch.seq as Seq).apply();
		if (data.invocation !== undefined) this.copy.invocation = data.invocation ?? undefined;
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
	#knownOutcome = false;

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

	// Called under the journal's single writer lock. Advance the local cursor
	// and intent only after the server confirms the same CAS.
	async #append(log: Log, batches: Batch[], invocation?: Invocation | null) {
		const data = JSON.stringify({ format: FORMAT, batches, invocation } satisfies Data);
		const entry = { seq: this.#copy.at.seq + 1, id: randomUUID(), data };
		await send(log, entry);
		this.#copy.at = { seq: entry.seq, id: entry.id };
		this.#copy.bytes += data.length;
		if (invocation !== undefined) this.#copy.invocation = invocation ?? undefined;
	}

	async commit(batches: readonly (readonly StorageWrite[])[], receive: (index: number, seq: Seq) => void, _context: Context): Promise<CommitResult> {
		while (this.#writing) await this.#writing;
		this.#usable();
		if (!this.#log) throw new Error("a reader does not write to the agent's conversation");
		const { memory } = this.#copy;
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
				const invocation = this.#copy.invocation;
				const task = invocation && this.#knownOutcome && await memory.task(invocation.task, _context);
				const resolved = task && checkpointKey(task.state.checkpoint) !== invocation?.checkpoint;
				await this.#append(this.#log, done, resolved ? null : undefined);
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

	/** Fence one logical SDK call with the same CAS and owner checks as pi's writes. */
	async beginInvocation(input: string, kind: string, phase: string, signal: AbortSignal | undefined, context: Context) {
		while (this.#writing) await this.#writing;
		this.#usable();
		signal?.throwIfAborted();
		if (!this.#log) throw new Error("a reader cannot invoke a model");
		let written = () => {};
		this.#writing = new Promise<void>((resolve) => (written = resolve));
		try {
			if (this.#copy.invocation) throw new UncertainInvocation();
			const { items } = await this.#copy.memory.scanTasks({ conversationId: ROOT_CONVERSATION_ID, kind, status: "running" }, 2, undefined, context);
			const [task] = items;
			const checkpoint = task?.state.checkpoint;
			if (items.length !== 1 || !task || !checkpoint || typeof checkpoint !== "object" || !("phase" in checkpoint) || checkpoint.phase !== phase) {
				throw new Error("cannot identify the model request's durable checkpoint");
			}
			const invocation = { input, task: task.id, checkpoint: checkpointKey(checkpoint) };
			await this.#append(this.#log, [], invocation);
			this.#knownOutcome = false;
			// No SDK call is possible until this method returns. A disconnect
			// during the CAS is the one case where we can retract the intent.
			if (signal?.aborted) await this.#append(this.#log, [], null);
		} catch (error) {
			// Even a failed acknowledgement can mean the intent was kept.
			this.#broken = error;
			throw error;
		} finally {
			this.#writing = undefined;
			written();
		}
		signal?.throwIfAborted();
	}

	get unresolvedInvocation() { return this.#copy.invocation !== undefined; }

	confirmInvocation() { this.#knownOutcome = true; }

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

/** drop forgets every copy kept under key or a scope beneath it. */
export function drop(key: string) {
	for (const k of kept.keys()) if (k === key || k.startsWith(`${key}\0`)) kept.delete(k);
}
