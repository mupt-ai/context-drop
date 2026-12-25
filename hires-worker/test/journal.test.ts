import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { describe, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { type ConversationId, MemoryStorage, SessionFailed, type Storage } from "@earendil-works/pi-durable";
import { createStorageConformance, STORAGE_READ_BENCHMARKS, seedStorageBenchmark } from "@earendil-works/pi-durable/testing";
import { Held } from "../src/held.ts";
import { type Batch, checkpoint, type Copy, FORMAT, JournalStorage, keep, openCopy, take } from "../src/journal.ts";
import { type Entry, Written, writtenIn } from "../src/store.ts";
import { CheckpointFake, dump, LogFake } from "./testlog.ts";

const copyOf = (log: LogFake, copy?: Copy) => openCopy(log, copy);

const lastSeqOf = (log: LogFake) => {
	let last = 0;
	for (const e of log.entries) for (const b of JSON.parse(e.data).batches) last = b.seq;
	return last;
};

// assertSame says a copy made from log afresh holds what copy holds.
async function assertSame(log: LogFake, copy: Copy, message?: string) {
	const again = await copyOf(new LogFake(log.entries));
	assert.deepEqual(again.at, copy.at, message);
	const last = lastSeqOf(log);
	assert.deepEqual(await dump(new JournalStorage(again), last), await dump(new JournalStorage(copy), last), message);
}

// assertCheckpoint says a copy made from a checkpoint of copy holds what copy holds, sent none of the log before it.
async function assertCheckpoint(log: LogFake, copy: Copy) {
	const from = new LogFake(log.entries);
	from.checkpoint = new CheckpointFake();
	await checkpoint(from, copy, 0);
	const again = await copyOf(from);
	assert.deepEqual(from.opens, [copy.at], "the log was not read from the checkpoint on");
	assert.deepEqual(again.at, copy.at);
	const last = lastSeqOf(log);
	assert.deepEqual(await dump(new JournalStorage(again), last), await dump(new JournalStorage(copy), last), "a copy made from a checkpoint is not the storage it was made of");
	assert.deepEqual([...again.held.batches()].map(plain), [...copy.held.batches()].map(plain), "the next checkpoint would not hold the same");
	return from;
}

// node:assert as the conformance suite's assertions: toEqual and toMatchObject ignore what is undefined.
const plain = (v: unknown) => (v === undefined ? v : JSON.parse(JSON.stringify(v, (_, x) => (typeof x === "bigint" ? String(x) : x))));
function partial(actual: unknown, expected: unknown, path = "$") {
	if (expected === null || typeof expected !== "object") return assert.deepEqual(actual, expected, path);
	assert.ok(actual !== null && typeof actual === "object", `${path} is not an object`);
	if (Array.isArray(expected)) {
		assert.ok(Array.isArray(actual) && actual.length === expected.length, `${path} is not an array of ${expected.length}`);
		expected.forEach((e, i) => partial((actual as unknown[])[i], e, `${path}[${i}]`));
		return;
	}
	for (const [k, e] of Object.entries(expected)) partial((actual as Record<string, unknown>)[k], e, `${path}.${k}`);
}
const assertions = {
	ok: (value: unknown, message?: string) => assert.ok(value, message),
	strictEqual: (actual: unknown, expected: unknown) => assert.equal(actual, expected),
	deepEqual: (actual: unknown, expected: unknown) => assert.deepEqual(plain(actual), plain(expected)),
	partialDeepEqual: (actual: unknown, expected: unknown) => partial(plain(actual), plain(expected)),
	greaterThan: (actual: number, expected: number) => assert.ok(actual > expected, `${actual} is not greater than ${expected}`),
	rejects: async (operation: Promise<unknown>, includes: string) => {
		await assert.rejects(operation, (e: Error) => String(e?.message).includes(includes) || assert.fail(`"${e?.message}" does not include "${includes}"`));
	},
};

describe("pi-durable's storage conformance, on a copy and the log", () => {
	// Each case runs on a storage of its own log; after it, a copy made from that log afresh must hold the same.
	const cases = createStorageConformance({
		assertions,
		withStorage: async (use) => {
			const log = new LogFake([], 3);
			const copy = await copyOf(log);
			await use(new JournalStorage(copy, log));
			await assertSame(log, copy, "a copy made from the log is not the storage that wrote it");
			await assertCheckpoint(log, copy);
		},
	});
	for (const c of cases) test(c.name, () => c.run());
});

// A conversation with many commits: pi-durable's storage benchmark's records (entries, tasks, documents with history).
const SCALE = { name: "worker", entryCount: 300, taskCount: 40, documentCount: 40 };
async function seeded() {
	const log = new LogFake();
	const copy = await copyOf(log);
	const storage = new JournalStorage(copy, log);
	const dataset = await seedStorageBenchmark(storage, SCALE);
	await storage.close(ctx);
	return { log, copy, dataset };
}

test("a cold copy is made from a log longer than a page, a page at a time, and is the storage that wrote it", async () => {
	const { log, copy, dataset } = await seeded();
	const n = log.entries.length;
	assert.ok(n > 20, `only ${n} commits`);
	assert.ok(log.entries.every((e) => JSON.parse(e.data).format === FORMAT));
	for (const pageSize of [1, 7, n - 1, n, n + 1]) {
		const paged = new LogFake(structuredClone(log.entries), pageSize);
		const cold = await copyOf(paged);
		assert.deepEqual(cold.at, copy.at, `${pageSize} a page`);
		// Each page was asked for from the last commit of the one before, and no page twice.
		const want = [{ seq: 0, id: "" }, ...log.entries.filter((_, i) => (i + 1) % pageSize === 0 && i + 1 < n).map((e) => ({ seq: e.seq, id: e.id }))];
		assert.deepEqual(paged.opens, want, `${pageSize} a page`);
		// What the benchmark's reads find is what it wrote.
		const storage = new JournalStorage(cold);
		for (const read of STORAGE_READ_BENCHMARKS) assert.equal(await read.run(storage, dataset), read.expected(dataset), `${read.name}, ${pageSize} a page`);
	}
	await assertSame(log, copy);
});

test("a kept copy is sent only the entries after it, and is then the same as a cold one", async () => {
	const { log, copy } = await seeded();
	const reader = new LogFake(log.entries, 4);
	const kept = await copyOf(reader);
	const upTo = kept.at;
	// The conversation goes on on another instance.
	const writer = new JournalStorage(copy, log);
	const conversationId = (await writer.scanConversations({}, 1, undefined, ctx)).items[0].id;
	for (let index = 0; index < 30; index++) {
		const value = { id: await writer.mintId(), conversationId, kind: "later", data: { index } };
		await writer.commit([[{ type: "entry", value: value as never }]], () => {}, ctx);
	}
	assert.ok(log.entries.length > upTo.seq);
	reader.opens.length = 0;
	const later = await copyOf(reader, kept);
	assert.deepEqual(reader.opens[0], upTo, "the copy was not read from where it ended");
	assert.equal(reader.opens.length, Math.max(1, Math.ceil((log.entries.length - upTo.seq) / 4)));
	assert.deepEqual(later.at, copy.at);
	await assertSame(log, later);
});

test("a copy the log does not go on from is made again from the log's beginning", async () => {
	const { log, copy } = await seeded();
	const other = await seeded();
	// Another conversation's copy, as an instance that kept it under a name the log was made again for.
	const made = await copyOf(new LogFake(other.log.entries), copy);
	assert.deepEqual(made.at, other.copy.at);
	await assertSame(other.log, made);
	// A log made again while it is read.
	const replaced = new LogFake(log.entries, 5);
	replaced.replace = { after: 2, by: other.log.entries };
	const again = await copyOf(replaced);
	assert.deepEqual(again.at, other.copy.at);
	await assertSame(other.log, again);
});

// snapshotOf is the conversation entries hold, as a snapshot in parts of at most size writes each, from seq on, as
// logs from before pi-durable's writes were the log were moved into: a batch longer than a part goes on in the next.
function snapshotOf(entries: readonly Entry[], size: number, seq: number, id = "snap"): Entry[] {
	const parts: Batch[][] = [[]];
	let n = 0;
	for (const e of entries) {
		for (const b of JSON.parse(e.data).batches as Batch[]) {
			for (const w of b.writes) {
				if (n === size) parts.push([]), (n = 0);
				const part = parts.at(-1)!;
				const last = part.at(-1);
				if (last && last.seq === b.seq) last.writes.push(w);
				else part.push({ seq: b.seq, writes: [w] });
				n++;
			}
		}
	}
	return parts.map((batches, i) => ({ seq: seq + i, id: `${id}-${i + 1}`, data: JSON.stringify({ format: FORMAT, batches, snapshot: { id, part: i + 1, parts: parts.length } }) }));
}

test("a log that begins with a snapshot in parts is the conversation it holds, and goes on in pi-durable's writes", async () => {
	const { log, copy } = await seeded();
	const parts = snapshotOf(log.entries, 50, 1);
	assert.ok(parts.length > 3, `${parts.length} parts`);
	assert.ok(parts.some((p, i) => i > 0 && JSON.parse(p.data).batches[0].seq === JSON.parse(parts[i - 1].data).batches.at(-1).seq), "no batch goes on in the next part");
	const moved = new LogFake([...parts], 3);
	const read = await copyOf(moved);
	const last = lastSeqOf(log);
	assert.deepEqual(await dump(new JournalStorage(read), last), await dump(new JournalStorage(copy), last));
	// The next commit follows the snapshot, and a cold copy and the one kept read the same.
	const storage = new JournalStorage(read, moved);
	const conversationId = (await storage.scanConversations({}, 1, undefined, ctx)).items[0].id;
	await storage.commit([[{ type: "entry", value: { id: await storage.mintId(), conversationId, kind: "after", data: {} } as never }]], () => {}, ctx);
	assert.equal(moved.entries.at(-1)!.seq, parts.at(-1)!.seq + 1);
	await assertSame(moved, read);
});

test("a snapshot cut short is read past, and the whole one after it takes the place of everything before", async () => {
	const { log, copy } = await seeded();
	const other = await seeded();
	const short = snapshotOf(other.log.entries, 50, 1, "short").slice(0, 2);
	const whole = snapshotOf(log.entries, 50, short.length + 1, "whole");
	const read = await copyOf(new LogFake([...short, ...whole], 4));
	const last = lastSeqOf(log);
	assert.deepEqual(await dump(new JournalStorage(read), last), await dump(new JournalStorage(copy), last));
	// Writes after a snapshot cut short, with no whole one between, are an error.
	const after = { seq: short.length + 1, id: "w", data: JSON.stringify({ format: FORMAT, batches: [] }) };
	await assert.rejects(copyOf(new LogFake([...short, after])), /after a snapshot cut short/);
});

test("an entry that is not pi-durable's writes is an error", async () => {
	const sql = { seq: 1, id: "sql", data: JSON.stringify([["CREATE TABLE t (x)"]]) };
	await assert.rejects(copyOf(new LogFake([sql])), /is not pi-durable's writes/);
});

test("a page that is empty but says more is an error, not a copy cut short", async () => {
	const log = { open: async () => ({ entries: [], more: true }), commit: async () => {} };
	await assert.rejects(openCopy(log), /empty page/);
});

test("reads cannot see a prepared batch before the log acknowledges it", async () => {
	const log = new LogFake();
	let begin!: () => void;
	const started = new Promise<void>((resolve) => { begin = resolve; });
	let release!: () => void;
	const ack = new Promise<void>((resolve) => { release = resolve; });
	const commit = log.commit.bind(log);
	log.commit = async (entry) => {
		begin();
		await ack;
		await commit(entry);
	};
	const storage = new JournalStorage(await copyOf(log), log);
	const id = await storage.mintId<ConversationId>();
	const write = storage.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx);
	await started;
	const read = storage.conversation(id, ctx);
	assert.equal(await Promise.race([read, new Promise((resolve) => setImmediate(resolve, "pending"))]), "pending");
	release();
	await write;
	assert.equal((await read)?.id, id);
});

test("a log another instance wrote the next place of refuses the commit: the storage is broken, and the caller is told", async () => {
	const log = new LogFake();
	const copy = await copyOf(log);
	const storage = new JournalStorage(copy, log);
	// The other instance commits first.
	log.entries.push({ seq: 1, id: "other", data: JSON.stringify({ format: FORMAT, batches: [] }) });
	const id = await storage.mintId<ConversationId>();
	await assert.rejects(storage.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx), Written);
	assert.ok(storage.broken);
	await assert.rejects(storage.conversation(id, ctx), /failed to write to the log/);
	await assert.rejects(storage.mintId(), /failed to write to the log/);
	// pi-durable ends the session, and the calls after it reject with why: the Written is its cause.
	assert.ok(writtenIn(new SessionFailed(new Written())));
	assert.ok(!writtenIn(new Error("down")));
	// Opened again, the copy is the log's.
	const again = await copyOf(log, copy);
	assert.deepEqual(again.at, { seq: 1, id: "other" });
});

test("a commit the server failed is sent again, and one it kept without answering is found kept", async () => {
	const log = new LogFake();
	const storage = new JournalStorage(await copyOf(log), log);
	const conversation = async () => ({ type: "conversation" as const, value: { id: await storage.mintId() } as never });
	log.fail = 2;
	await storage.commit([[await conversation()]], () => {}, ctx);
	assert.equal(log.entries.length, 1);
	assert.equal(log.commits, 3);
	log.lose = 1;
	const receipts: number[] = [];
	await storage.commit([[await conversation()]], (_, seq) => receipts.push(seq), ctx);
	assert.equal(log.entries.length, 2, "the commit was kept twice");
	assert.deepEqual(receipts, [2]);
	assert.ok(!storage.broken);
	// One that fails every try breaks the storage.
	log.fail = 3;
	await assert.rejects(storage.commit([[await conversation()]], () => {}, ctx), /database down/);
	assert.ok(storage.broken);
});

test("a commit refused by pi-durable's own checks keeps the batches before it, in one entry of the log", async () => {
	const log = new LogFake();
	const storage = new JournalStorage(await copyOf(log), log);
	const id = await storage.mintId();
	const result = await storage.commit(
		[[{ type: "conversation", value: { id } as never }], [{ type: "conversation", value: { id } as never }]],
		() => {},
		ctx,
	);
	assert.equal(result.kind, "refused");
	assert.equal(result.stored, 1);
	assert.equal(log.entries.length, 1);
	assert.equal(JSON.parse(log.entries[0].data).batches.length, 1);
	assert.ok(!storage.broken);
});

test("a reader's storage writes nothing", async () => {
	const log = new LogFake();
	const storage = new JournalStorage(await copyOf(log));
	await assert.rejects(storage.commit([[{ type: "conversation", value: { id: await storage.mintId() } as never }]], () => {}, ctx), /reader/);
	assert.equal(log.entries.length, 0);
});

// write commits n entries of about size characters each to the conversation storage has.
async function write(copy: Copy, log: LogFake, n: number, size = 10) {
	const storage = new JournalStorage(copy, log);
	const conversationId = (await storage.scanConversations({}, 1, undefined, ctx)).items[0].id;
	for (let index = 0; index < n; index++) {
		const value = { id: await storage.mintId(), conversationId, kind: "more", data: { text: String(index).padEnd(size, "x") } };
		await storage.commit([[{ type: "entry", value: value as never }]], () => {}, ctx);
	}
}

test("a cold copy is made from the checkpoint and the log after it, and another instance's commits follow", async () => {
	const { log, copy } = await seeded();
	const from = await assertCheckpoint(log, copy);
	const at = copy.at;
	await write(copy, log, 5);
	from.opens.length = 0;
	from.pageSize = 2;
	const cold = await copyOf(from);
	assert.deepEqual(from.opens[0], at);
	assert.equal(from.opens.length, 3);
	await assertSame(log, cold);
	// It writes the log's next place, as any copy does.
	await write(cold, log, 1);
	assert.equal(log.entries.at(-1)!.seq, copy.at.seq + 1);
	await assertSame(log, cold);
});

test("a checkpoint holds only what nothing later took the place of, and goes on from the last commit's seq", async () => {
	const log = new LogFake();
	const copy = await copyOf(log);
	const storage = new JournalStorage(copy, log);
	const id = await storage.mintId<ConversationId>();
	const task = await storage.mintId();
	const running = (n: number) => ({ type: "task" as const, value: { id: task, conversationId: id, kind: "t", state: { status: "running", input: { n } } } as never });
	await storage.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx);
	for (let n = 0; n < 20; n++) await storage.commit([[running(n)]], () => {}, ctx);
	await storage.commit([[]], () => {}, ctx);
	assert.deepEqual([...copy.held.batches()].map((b) => [b.seq, b.writes.length]), [[1, 1], [21, 1], [22, 0]]);
	const from = await assertCheckpoint(log, copy);
	const cold = await copyOf(from);
	await write(cold, log, 1);
	assert.equal(lastSeqOf(log), 23);
});

test("a long conversation's checkpoint is in parts, a commit longer than one going on in the next", async () => {
	const { log, copy } = await seeded();
	const storage = new JournalStorage(copy, log);
	const conversationId = (await storage.scanConversations({}, 1, undefined, ctx)).items[0].id;
	const writes = [];
	for (let i = 0; i < 5; i++) writes.push({ type: "entry" as const, value: { id: await storage.mintId(), conversationId, kind: "big", data: { text: String(i).repeat(2 << 20) } } as never });
	await storage.commit([writes], () => {}, ctx);
	const from = await assertCheckpoint(log, copy);
	assert.ok(from.checkpoint!.parts.length >= 5, `${from.checkpoint!.parts.length} parts`);
});

test("a commit about as large as the log takes, of text that does not compress, is a part the server takes", async () => {
	const { log, copy } = await seeded();
	const text = Buffer.from(randomBytes(8_300_000).map((b) => 35 + (b % 57))).toString();
	const storage = new JournalStorage(copy, log);
	const conversationId = (await storage.scanConversations({}, 1, undefined, ctx)).items[0].id;
	await storage.commit([[{ type: "entry", value: { id: await storage.mintId(), conversationId, kind: "big", data: { text } } as never }]], () => {}, ctx);
	const from = await assertCheckpoint(log, copy);
	const sizes = from.checkpoint!.parts.map((p) => JSON.stringify(p).length);
	// maxLogEntry and maxCheckpointPart in cli/internal/hires/log.go.
	assert.ok(JSON.stringify(log.entries.at(-1)).length <= 8 << 20);
	assert.ok(Math.max(...sizes) <= 10 << 20, `a part of ${Math.max(...sizes)} bytes`);
});

test("a checkpoint is made again only once the log has grown enough, and the older one is then deleted", async () => {
	const { log, copy } = await seeded();
	const kept = (log.checkpoint = new CheckpointFake());
	const every = copy.bytes + 10_000;
	await checkpoint(log, copy, every);
	assert.equal(kept.parts.length, 0, "one was made of a short log");
	await write(copy, log, 1, 10_000);
	await checkpoint(log, copy, every);
	const first = kept.parts;
	assert.ok(first.length > 0);
	await write(copy, log, 1);
	await checkpoint(log, copy, every);
	assert.deepEqual(kept.parts, first, "one was made again at once");
	// A copy made from it counts from it, not from the log's beginning.
	const cold = await copyOf(log);
	assert.deepEqual(cold.saved, { bytes: cold.saved.bytes, size: first[0].data.length });
	await write(cold, log, 1, every);
	await checkpoint(log, cold, every);
	assert.ok(kept.parts.length > 0 && kept.parts.every((p) => p.seq > first[0].seq), "the older one is still there");
	await assertSame(log, await copyOf(log));
	// One that hardly compresses waits for the log to grow by its own size.
	cold.saved = { bytes: cold.bytes, size: 1 << 20 };
	const last = kept.parts;
	await write(cold, log, 1, every);
	await checkpoint(log, cold, every);
	assert.deepEqual(kept.parts, last);
});

test("with a checkpoint that can't be used, the log is read whole, and the next one takes its place", async () => {
	const { log, copy } = await seeded();
	await write(copy, log, 3, 2 << 20);
	const { parts } = (await assertCheckpoint(log, copy)).checkpoint!;
	assert.ok(parts.length > 1);
	const other = (await assertCheckpoint(...(Object.values(await seeded()).slice(0, 2) as [LogFake, Copy]))).checkpoint!.parts;
	const bad: Record<string, Entry[]> = {
		"cut short": parts.slice(0, -1),
		"without its first part": parts.slice(1),
		"not compressed": [{ ...parts[0], data: "{}" }, ...parts.slice(1)],
		"damaged": [{ ...parts[0], data: `${parts[0].data.slice(0, 400)}AAAA${parts[0].data.slice(404)}` }, ...parts.slice(1)],
		"another log's": other,
	};
	for (const [what, kept] of Object.entries(bad)) {
		const from = new LogFake(log.entries);
		from.checkpoint = new CheckpointFake(kept);
		const cold = await copyOf(from);
		assert.ok(from.opens.some((o) => o.seq === 0), `${what}: the log was not read from its beginning`);
		assert.deepEqual(cold.at, copy.at, what);
		assert.equal((await dump(new JournalStorage(cold), 0)).entries.length, (await dump(new JournalStorage(copy), 0)).entries.length, what);
		await write(cold, from, 1);
		await checkpoint(from, cold, 0);
		from.opens.length = 0;
		assert.deepEqual((await copyOf(from)).at, cold.at, what);
		assert.deepEqual(from.opens, [cold.at], `${what}: the next checkpoint was not used`);
		log.entries.splice(copy.at.seq);
	}
	// A whole one with the beginning of a later one after it, whose instance stopped, is used.
	const from = new LogFake(log.entries);
	const later = parts.slice(0, 1).map((p) => ({ ...p, seq: p.seq + 1024 * 5 }));
	from.checkpoint = new CheckpointFake([...parts, ...later]);
	assert.deepEqual((await copyOf(from)).at, copy.at);
	assert.deepEqual(from.opens, [copy.at]);
});

test("a checkpoint that can't be kept fails nothing, and is not tried again at once", async () => {
	const { log, copy } = await seeded();
	const kept = (log.checkpoint = new CheckpointFake());
	let tries = 0;
	kept.commit = async () => {
		tries++;
		throw new Error("the server answered 404 to the log");
	};
	await checkpoint(log, copy, 1);
	await checkpoint(log, copy, 1);
	assert.equal(tries, 1);
	await assertSame(log, copy);
	// Two instances making one at the same entry: one is kept, whole.
	log.checkpoint = new CheckpointFake();
	const [a, b] = [await copyOf(log), await copyOf(log)];
	await Promise.all([checkpoint(log, a, 1), checkpoint(log, b, 1)]);
	log.opens.length = 0;
	assert.deepEqual((await copyOf(log)).at, copy.at);
	assert.deepEqual(log.opens, [copy.at]);
});

test("copies are kept until they hold more than the cap, the least recently used dropped first", () => {
	const copy = (bytes: number): Copy => ({ memory: new MemoryStorage(), at: { seq: 1, id: "x" }, bytes, held: new Held(), saved: { bytes: 0, size: 0 } });
	const big = copy(1 << 30);
	keep("test\0a", copy(1));
	keep("test\0b", copy(1));
	keep("test\0a", take("test\0a")!);
	keep("test\0big", big);
	// The cap is past: everything older goes, the copy just kept stays however large.
	assert.equal(take("test\0b"), undefined);
	assert.equal(take("test\0a"), undefined);
	assert.equal(take("test\0big"), big);
	assert.equal(take("test\0big"), undefined, "a copy taken is no longer kept");
});
