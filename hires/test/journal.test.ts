import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { type ConversationId, MemoryStorage, SessionFailed, type Storage } from "@earendil-works/pi-durable";
import { createStorageConformance, STORAGE_READ_BENCHMARKS, seedStorageBenchmark } from "@earendil-works/pi-durable/testing";
import { type Batch, type Copy, FORMAT, JournalStorage, keep, openCopy, take } from "../src/journal.ts";
import { type Entry, Written, writtenIn } from "../src/store.ts";
import { dump, LogFake } from "./testlog.ts";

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
	const winner = new JournalStorage(await copyOf(log), log);
	const winnerId = await winner.mintId<ConversationId>();
	await winner.commit([[{ type: "conversation", value: { id: winnerId } as never }]], () => {}, ctx);
	const id = await storage.mintId<ConversationId>();
	await assert.rejects(storage.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx), Written);
	assert.ok(storage.broken);
	await assert.rejects(storage.conversation(id, ctx), /failed to write to the log/);
	await assert.rejects(storage.mintId(), /failed to write to the log/);
	// pi-durable ends the session, and the calls after it reject with why: the Written is its cause.
	assert.ok(writtenIn(new SessionFailed(new Written())));
	assert.ok(!writtenIn(new Error("down")));
	// Opened again, the copy recovers the winner's durable state and nothing from the stale writer.
	const again = await copyOf(log, copy);
	assert.deepEqual(again.at, { seq: 1, id: log.entries[0].id });
	const recovered = new JournalStorage(again);
	assert.equal((await recovered.conversation(winnerId, ctx))?.id, winnerId);
	assert.equal((await recovered.scanConversations({}, 10, undefined, ctx)).items.length, 1);
	assert.equal(log.entries.length, 1);
});

test("a commit the server failed is sent again, and one it kept without answering is found kept", async () => {
	const log = new LogFake();
	const storage = new JournalStorage(await copyOf(log), log);
	const conversation = async () => ({ type: "conversation" as const, value: { id: await storage.mintId<ConversationId>() } as never });
	log.fail = 2;
	await storage.commit([[await conversation()]], () => {}, ctx);
	assert.equal(log.entries.length, 1);
	assert.equal(log.commits, 3);
	log.lose = 1;
	const lostId = await storage.mintId<ConversationId>();
	const receipts: number[] = [];
	await storage.commit([[{ type: "conversation", value: { id: lostId } as never }]], (_, seq) => receipts.push(seq), ctx);
	assert.equal(log.entries.length, 2, "the commit was kept twice");
	assert.deepEqual(receipts, [2]);
	assert.ok(!storage.broken);
	const fresh = new JournalStorage(await copyOf(log));
	assert.equal((await fresh.conversation(lostId, ctx))?.id, lostId);
	assert.equal((await fresh.scanConversations({}, 10, undefined, ctx)).items.length, 2);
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

test("copies are kept until they hold more than the cap, the least recently used dropped first", () => {
	const copy = (bytes: number): Copy => ({ memory: new MemoryStorage(), at: { seq: 1, id: "x" }, bytes });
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
