import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { type ConversationId, MemoryStorage, SessionFailed, type Storage } from "@earendil-works/pi-durable";
import { createStorageConformance, STORAGE_READ_BENCHMARKS, seedStorageBenchmark } from "@earendil-works/pi-durable/testing";
import { type Copy, FORMAT, JournalStorage, keep, LEGACY, openCopy, take } from "../src/journal.ts";
import { type Entry, Written, writtenIn } from "../src/store.ts";

// LogFake is one agent's log as the org server keeps it: read pageSize entries a page, a commit refused with Written
// where the log already has an entry. fail fails that many commits (500) before storing them; lose stores that many
// and then fails to answer. opens are the places pages were asked for from.
class LogFake {
	entries: Entry[];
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
	commit = async (entry: Entry) => {
		this.commits++;
		if (this.fail > 0) {
			this.fail--;
			throw new Error("the server answered 500 to the log: database down");
		}
		if (entry.seq !== this.entries.length + 1) throw new Written();
		this.entries.push({ ...entry });
		if (this.lose > 0) {
			this.lose--;
			throw new Error("fetch failed");
		}
	};
}

const copyOf = async (log: LogFake, copy?: Copy) => {
	const made = await openCopy(log, copy);
	assert.notEqual(made, LEGACY);
	return made as Copy;
};

// all reads every page of a scan.
async function all<T>(scan: (cursor: unknown) => Promise<{ items: readonly T[]; next?: unknown }>): Promise<T[]> {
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
async function dump(storage: Storage, lastSeq: number) {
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

test("a page that is empty but says more is an error, not a copy cut short", async () => {
	const log = { open: async () => ({ entries: [], more: true }), commit: async () => {} };
	await assert.rejects(openCopy(log), /empty page/);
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

test("a log in SQLite statements is the SQLite storage's, found from its first page, and one that turns into them is an error", async () => {
	const sql = (seq: number) => ({ seq, id: `s${seq}`, data: JSON.stringify([["CREATE TABLE t (x)"]]) });
	const legacy = new LogFake([sql(1), sql(2), sql(3)], 1);
	assert.equal(await openCopy(legacy), LEGACY);
	assert.deepEqual(legacy.opens, [{ seq: 0, id: "" }], "more of the log was read than its first page");
	const { log } = await seeded();
	const mixed = new LogFake([...log.entries, sql(log.entries.length + 1)]);
	await assert.rejects(openCopy(mixed), /SQLite statements after/);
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
