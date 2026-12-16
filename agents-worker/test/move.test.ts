// A log of SQLite statements, from before pi-durable's writes were the log, moved to them.
import assert from "node:assert/strict";
import { after, describe, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import type { Storage } from "@earendil-works/pi-durable";
import { SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { createStorageConformance, seedStorageBenchmark } from "@earendil-works/pi-durable/testing";
import { type Copy, FORMAT, JournalStorage, openCopy, snapshotLimits } from "../src/journal.ts";
import { isLegacy } from "../src/legacy.ts";
import { type Entry, Written } from "../src/store.ts";
import { replayed, sqliteLog } from "./sqlite-log.ts";
import { dump, LogFake } from "./testlog.ts";

// Small parts, so a snapshot of even a short conversation is several.
const part = snapshotLimits.part;
snapshotLimits.part = 4096;
after(() => (snapshotLimits.part = part));

// oldLog is the log an old worker wrote of what write did on pi-durable's SQLite storage.
async function oldLog(write: (storage: Storage) => Promise<void>): Promise<Entry[]> {
	const entries: Entry[] = [];
	const storage = await SqliteStorage.open(await sqliteLog(entries));
	try {
		await write(storage);
	} finally {
		await storage.close(ctx).catch(() => {});
	}
	return entries;
}

// was is the conversation an old worker read from entries, and the last commit it holds.
async function was(entries: readonly Entry[]) {
	const db = await replayed(entries);
	const last = (await db.get<{ next_seq: number }>("SELECT next_seq FROM durable_metadata"))!.next_seq - 1;
	return { storage: await SqliteStorage.open(db), last };
}

// assertMoved says the log is pi-durable's writes alone, beginning with a whole snapshot, and that copy, and a copy
// made from the log afresh, hold the conversation entries held.
async function assertMoved(log: LogFake, copy: Copy, entries: readonly Entry[], message?: string) {
	assert.ok(log.entries.length > 0, message);
	assert.ok(!log.entries.some((e) => isLegacy(e.data)), `the log still has SQLite statements: ${message}`);
	const first = JSON.parse(log.entries[0].data);
	assert.equal(first.format, FORMAT);
	assert.equal(first.snapshot?.part, 1, `the log does not begin with a snapshot: ${message}`);
	assert.deepEqual(copy.at, { seq: log.entries.at(-1)!.seq, id: log.entries.at(-1)!.id }, message);
	const old = await was(entries);
	try {
		const want = await dump(old.storage, old.last);
		assert.deepEqual(await dump(new JournalStorage(copy), old.last), want, message);
		const cold = await openCopy(new LogFake(log.entries, 2));
		assert.deepEqual(await dump(new JournalStorage(cold), old.last), want, `a cold copy: ${message}`);
	} finally {
		await old.storage.close(ctx);
	}
}

describe("every case of pi-durable's storage conformance, on SQLite statements, moved", () => {
	// Each case writes an old log; moving it must give the conversation an old worker read from it.
	const cases = createStorageConformance({
		assertions: {
			ok: () => {},
			strictEqual: () => {},
			deepEqual: () => {},
			partialDeepEqual: () => {},
			greaterThan: () => {},
			rejects: async (operation) => void (await operation.catch(() => {})),
		},
		withStorage: async (use) => {
			const entries = await oldLog(use);
			const log = new LogFake(structuredClone(entries), 3);
			const copy = await openCopy(log, undefined, true);
			await assertMoved(log, copy, entries);
		},
	});
	for (const c of cases) test(c.name, () => c.run());
});

const SCALE = { name: "move", entryCount: 120, taskCount: 20, documentCount: 20 };

test("a conversation of many commits is moved into a snapshot of many parts, and goes on in pi-durable's writes", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries), 5);
	const copy = await openCopy(log, undefined, true);
	const parts = log.entries.filter((e) => JSON.parse(e.data).snapshot);
	assert.ok(parts.length > 3, `${parts.length} parts`);
	assert.deepEqual(log.trims, [parts[0].seq]);
	await assertMoved(log, copy, entries);
	// The next commit follows the snapshot, in pi-durable's writes.
	const storage = new JournalStorage(copy, log);
	const conversationId = (await storage.scanConversations({}, 1, undefined, ctx)).items[0].id;
	await storage.commit([[{ type: "entry", value: { id: await storage.mintId(), conversationId, kind: "after", data: {} } as never }]], () => {}, ctx);
	assert.equal(log.entries.at(-1)!.seq, parts.at(-1)!.seq + 1);
	assert.ok(!log.entries.some((e) => isLegacy(e.data)));
	const cold = await openCopy(new LogFake(log.entries));
	assert.deepEqual(await dump(new JournalStorage(cold), 10_000), await dump(new JournalStorage(copy), 10_000));
});

test("a move cut short is made again by the next, which reads past the parts left", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries), 4);
	// The instance moving it stops at its third part, every time it tries.
	log.refuse = (e) => JSON.parse(e.data).snapshot?.part === 3;
	await assert.rejects(openCopy(log, undefined, true), /refused/);
	const left = log.entries.filter((e) => !isLegacy(e.data));
	assert.ok(left.length >= 2, "no parts were left");
	assert.ok(isLegacy(log.entries[0].data), "the log was cut before a whole snapshot");
	assert.deepEqual(log.trims, []);
	// A read meanwhile reads the statements, past the parts.
	const read = await openCopy(new LogFake(log.entries, 3));
	const old = await was(entries);
	assert.deepEqual(await dump(new JournalStorage(read), old.last), await dump(old.storage, old.last));
	await old.storage.close(ctx);
	// The next message moves it.
	log.refuse = undefined;
	const copy = await openCopy(log, undefined, true);
	await assertMoved(log, copy, entries);
	// Moved twice is moved once: a message after it reads the snapshot, and sends nothing.
	const commits = log.commits;
	const again = await openCopy(log, undefined, true);
	assert.equal(log.commits, commits);
	assert.deepEqual(again.at, copy.at);
});

test("a log not cut after its snapshot is cut by the next message, and read the same before it is", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries), 6);
	log.failTrims = 1;
	const copy = await openCopy(log, undefined, true);
	assert.ok(isLegacy(log.entries[0].data), "the cut that failed cut the log");
	const read = await openCopy(new LogFake(log.entries, 6));
	assert.deepEqual(read.at, copy.at);
	assert.deepEqual(await dump(new JournalStorage(read), 10_000), await dump(new JournalStorage(copy), 10_000));
	const commits = log.commits;
	const next = await openCopy(log, undefined, true);
	assert.equal(log.commits, commits, "the snapshot was sent again");
	await assertMoved(log, next, entries);
});

test("a cut that failed is made by the next message on the instance that kept the copy", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries), 6);
	log.failTrims = 1;
	const kept = await openCopy(log, undefined, true);
	assert.ok(isLegacy(log.entries[0].data));
	// Reading only past the kept copy, the next message finds no snapshot in what it reads; the copy says to cut.
	const next = await openCopy(log, kept, true);
	assert.equal(log.trims.length, 2);
	assert.equal(next.cut, undefined);
	await assertMoved(log, next, entries);
});

test("a log another instance writes to while it is moved is not moved here, and not cut", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries));
	log.refuse = (e) => {
		if (JSON.parse(e.data).snapshot?.part !== 2) return false;
		// The other instance takes the place first.
		log.entries.push({ seq: e.seq, id: "other", data: JSON.stringify({ format: FORMAT, batches: [] }) });
		log.refuse = undefined;
		return false;
	};
	await assert.rejects(openCopy(log, undefined, true), Written);
	assert.deepEqual(log.trims, []);
	assert.ok(isLegacy(log.entries[0].data));
});

test("a read of a log in SQLite statements reads it as pi-durable's writes, and writes nothing", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, SCALE)));
	const log = new LogFake(structuredClone(entries), 7);
	const copy = await openCopy(log);
	assert.equal(log.commits, 0);
	assert.deepEqual(log.trims, []);
	assert.deepEqual(log.entries, entries);
	const old = await was(entries);
	assert.deepEqual(await dump(new JournalStorage(copy), old.last), await dump(old.storage, old.last));
	await old.storage.close(ctx);
});

test("a log that turns from one form into the other without a snapshot between is an error", async () => {
	const entries = await oldLog(async (s) => void (await seedStorageBenchmark(s, { name: "small", entryCount: 4, taskCount: 1, documentCount: 1 })));
	const writes = (seq: number) => ({ seq, id: `w${seq}`, data: JSON.stringify({ format: FORMAT, batches: [] }) });
	const n = entries.length;
	await assert.rejects(openCopy(new LogFake([...entries, writes(n + 1)])), /after SQLite statements, with no snapshot/);
	const sql = entries.map((e, i) => ({ ...e, seq: i + 2 }));
	await assert.rejects(openCopy(new LogFake([writes(1), ...sql])), /SQLite statements after pi-durable's writes/);
});
