// pi-durable Storage backed by an in-memory copy synchronized with the org server's CAS log.
import { createHash, randomUUID } from "node:crypto";
import type { Context } from "@earendil-works/chord/context";
import { MemoryStorage, ROOT_CONVERSATION_ID, type CommitResult, type Seq, type Storage, type StorageWrite, type TaskId } from "@earendil-works/pi-durable";
import { type At, type Entry, type Log, Written, writtenIn } from "./store.ts";
import { messageOf } from "./util.ts";

export interface Batch { seq: number; writes: StorageWrite[] }

export const FORMAT = "pi-durable-writes/1";
interface Data {
	format: typeof FORMAT;
	batches: Batch[];
	snapshot?: { id: string; part: number; parts: number };
	invocation?: Invocation | null;
}

// An invocation stays unresolved until a known outcome and pi's checkpoint advance commit together.
interface Invocation { input: string; task: TaskId; checkpoint: string }

export class UncertainInvocation extends Error {
	constructor() { super("A model request may have been sent without a known outcome."); }
}

const checkpointKey = (checkpoint: unknown) => createHash("sha256").update(JSON.stringify(checkpoint) ?? "").digest("hex");

export interface Copy {
	memory: MemoryStorage;
	at: At;
	invocation?: Invocation;
	bytes: number;
}

// Bring copy up to date from log, or rebuild once from seq 0 on reset/corruption.
export async function openCopy(log: Log, copy?: Copy): Promise<Copy> {
	for (let again = true; ; again = false) {
		const cur: Copy = copy ?? { memory: new MemoryStorage(), at: { seq: 0, id: "" }, bytes: 0 };
		copy = undefined;
		let snap: { id: string; next: number; batches: Batch[] } | undefined;
		try {
			for (let first = true; ; first = false) {
				const opened = await log.open(cur.at.seq, cur.at.id);
				if (opened.reset) throw new Error(first ? "the copy is not a beginning of the log" : "the log changed while it was read");
				const entries = opened.entries ?? [];
				if (opened.more && entries.length === 0) throw new Error("the server sent an empty page of the log, with more to come");
				for (const entry of entries) {
					const data = JSON.parse(entry.data) as Data;
					if (data?.format !== FORMAT || !Array.isArray(data.batches)) throw new Error(`the log's entry ${entry.seq} is not pi-durable's writes`);
					const part = data.snapshot;
					if (part) {
						if (part.part === 1) snap = { id: part.id, next: 1, batches: [] };
						if (!snap || snap.id !== part.id || snap.next !== part.part) {
							snap = undefined;
						} else {
							for (const b of data.batches) {
								const last = snap.batches.at(-1);
								if (last?.seq === b.seq) last.writes.push(...b.writes);
								else snap.batches.push({ seq: b.seq, writes: [...b.writes] });
							}
							if (++snap.next > part.parts) {
								const memory = new MemoryStorage();
								for (const b of snap.batches) memory.prepareCommit(b.writes, b.seq as Seq).apply();
								cur.memory = memory;
								cur.invocation = data.invocation ?? undefined;
								snap = undefined;
							}
						}
					} else {
						if (snap) throw new Error("the log goes on after a snapshot cut short");
						for (const b of data.batches) cur.memory.prepareCommit(b.writes, b.seq as Seq).apply();
						if (data.invocation !== undefined) cur.invocation = data.invocation ?? undefined;
					}
					cur.at = { seq: entry.seq, id: entry.id };
					cur.bytes += entry.data.length;
				}
				if (!opened.more) return cur;
			}
		} catch (error) {
			if (!again || writtenIn(error)) throw error;
			process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `an agent's copy is made again from the log: ${messageOf(error)}`, seq: cur.at.seq })}\n`);
		}
	}
}

const COMMIT_TRIES = 3;
const RETRY_MS = 200;

async function send(log: Log, entry: Entry) {
	for (let tries = 1; ; tries++) {
		try {
			return await log.commit(entry);
		} catch (error) {
			if (error instanceof Written) {
				if (tries > 1 && !(await log.open(entry.seq, entry.id)).reset) return;
				throw error;
			}
			if (tries >= COMMIT_TRIES) throw error;
			await new Promise((resolve) => setTimeout(resolve, RETRY_MS * tries));
		}
	}
}

export class JournalStorage implements Storage {
	readonly #copy: Copy;
	readonly #log: Log | undefined;
	#writing: Promise<void> | undefined;
	#broken: unknown;
	#closed = false;
	#knownOutcome = false;

	constructor(copy: Copy, log?: Log) {
		this.#copy = copy;
		this.#log = log;
	}

	get broken() { return this.#broken !== undefined; }
	/** The turn whose model call has no known outcome. */
	get unresolvedInvocation() { return this.#copy.invocation?.input; }
	confirmInvocation() { this.#knownOutcome = true; }

	#usable() {
		if (this.#broken !== undefined) throw new Error("the agent's storage failed to write to the log", { cause: this.#broken });
		if (this.#closed) throw new Error("the agent's storage is closed");
	}

	async #write<T>(logError: string, fn: (log: Log) => Promise<T>, signal?: AbortSignal): Promise<T> {
		while (this.#writing) await this.#writing;
		this.#usable();
		signal?.throwIfAborted();
		if (!this.#log) throw new Error(logError);
		let done!: () => void;
		this.#writing = new Promise<void>((resolve) => (done = resolve));
		try {
			return await fn(this.#log);
		} catch (error) {
			this.#broken = error;
			throw error;
		} finally {
			this.#writing = undefined;
			done();
		}
	}

	async #append(log: Log, batches: Batch[], invocation?: Invocation | null) {
		const data = JSON.stringify({ format: FORMAT, batches, invocation } satisfies Data);
		// Only a placed input is part of the running conversation. A queued
		// submission may still be withdrawn before the agent ever sees it.
		const placed = batches.flatMap(({ writes }) => writes.flatMap((write) =>
			write.type === "submission" && write.value.type === "input" && write.value.entry && write.value.requestId
				? [write.value.requestId.split("~")[0]!] : []));
		const entry = { seq: this.#copy.at.seq + 1, id: randomUUID(), data, placed: placed.length ? placed : undefined };
		await send(log, entry);
		this.#copy.at = { seq: entry.seq, id: entry.id };
		this.#copy.bytes += data.length;
		if (invocation !== undefined) this.#copy.invocation = invocation ?? undefined;
	}

	async commit(batches: readonly (readonly StorageWrite[])[], receive: (index: number, seq: Seq) => void, context: Context): Promise<CommitResult> {
		const { done, refused } = await this.#write("a reader does not write to the agent's conversation", async (log) => {
			const { memory } = this.#copy;
			const done: Batch[] = [];
			let refused: { error: unknown } | undefined;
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
				const inv = this.#copy.invocation;
				const task = inv && this.#knownOutcome && await memory.task(inv.task, context);
				const resolved = task && checkpointKey(task.state.checkpoint) !== inv?.checkpoint;
				await this.#append(log, done, resolved ? null : undefined);
			}
			return { done, refused };
		});
		for (const [index, batch] of done.entries()) receive(index, batch.seq as Seq);
		return refused ? { kind: "refused", stored: done.length, refused: refused.error } : { kind: "stored", stored: done.length };
	}

	/** Fence one logical SDK call with the same CAS and owner checks as pi's writes. Says whether pi compacted for it. */
	async beginInvocation(input: string, kind: string, phase: string, signal: AbortSignal | undefined, context: Context) {
		const compacted = await this.#write("a reader cannot invoke a model", async (log) => {
			if (this.#copy.invocation) throw new UncertainInvocation();
			const { items } = await this.#copy.memory.scanTasks({ conversationId: ROOT_CONVERSATION_ID, kind, status: "running" }, 2, undefined, context);
			const [task] = items;
			const checkpoint = task?.state.checkpoint;
			if (items.length !== 1 || !task || !checkpoint || typeof checkpoint !== "object" || !("phase" in checkpoint) || checkpoint.phase !== phase) {
				throw new Error("cannot identify the model request's durable checkpoint");
			}
			await this.#append(log, [], { input, task: task.id, checkpoint: checkpointKey(checkpoint) });
			this.#knownOutcome = false;
			if (signal?.aborted) await this.#append(log, [], null);
			return "compacted" in checkpoint && checkpoint.compacted !== undefined;
		}, signal);
		signal?.throwIfAborted();
		return { compacted };
	}

	/** Give up on a model call whose turn is over, so that the next turn may make one. */
	async clearInvocation() {
		if (this.unresolvedInvocation === undefined) return;
		await this.#write("a reader cannot settle a model call", (log) => this.#append(log, [], null));
	}

	#read<K extends keyof Omit<Storage, "commit" | "close" | "publishing">>(method: K): Storage[K] {
		return (async (...args: unknown[]) => {
			while (this.#writing) await this.#writing;
			this.#usable();
			return Reflect.apply(this.#copy.memory[method], this.#copy.memory, args);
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

const megabytes = Number(process.env.AGENTS_WORKER_CACHE_MB ?? 256);
const CAP = (Number.isFinite(megabytes) && megabytes >= 0 ? megabytes : 256) * 1024 * 1024;
const kept = new Map<string, Copy>();

export function take(key: string): Copy | undefined {
	const copy = kept.get(key);
	kept.delete(key);
	return copy;
}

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

export function drop(key: string) {
	for (const k of kept.keys()) if (k === key || k.startsWith(`${key}\0`)) kept.delete(k);
}
