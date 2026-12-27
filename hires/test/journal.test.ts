import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { type ConversationId, MemoryStorage, SessionFailed, type Storage } from "@earendil-works/pi-durable";
import { createStorageConformance, STORAGE_READ_BENCHMARKS, seedStorageBenchmark } from "@earendil-works/pi-durable/testing";
import { type Batch, type Copy, FORMAT, JournalStorage, keep, openCopy, take } from "../src/journal.ts";
import { type Entry, Written, writtenIn } from "../src/store.ts";

function fakeLog(initial: Entry[] = [], pageSize = 1000) {
	const log = {
		entries: initial, opens: [] as { seq: number; id: string }[],
		fail: 0, lose: 0, commits: 0, replace: undefined as { after: number; by: Entry[] } | undefined,
		open: async (seq: number, id: string) => {
			log.opens.push({ seq, id });
			if (log.replace && log.opens.length > log.replace.after) { log.entries = log.replace.by; log.replace = undefined; }
			const at = seq === 0 ? -1 : log.entries.findIndex((e) => e.seq === seq);
			if (seq !== 0 && (at < 0 || log.entries[at].id !== id)) return { reset: true, entries: [] };
			const rest = log.entries.slice(at + 1);
			return { entries: rest.slice(0, pageSize), more: rest.length > pageSize };
		},
		commit: async (entry: Entry) => {
			log.commits++;
			if (log.fail > 0) { log.fail--; throw new Error("the server answered 500 to the log: database down"); }
			if (entry.seq !== (log.entries.at(-1)?.seq ?? 0) + 1) throw new Written();
			log.entries.push({ ...entry });
			if (log.lose > 0) { log.lose--; throw new Error("fetch failed"); }
		},
	};
	return log;
}
type FakeLog = ReturnType<typeof fakeLog>;

async function all<T>(scan: (cursor: any) => Promise<{ items: readonly T[]; next?: unknown }>): Promise<T[]> {
	const out: T[] = [];
	for (let c: unknown; ; ) { const p = await scan(c); out.push(...p.items); if (p.next === undefined) return out; c = p.next; }
}

async function dump(s: Storage, lastSeq: number) {
	const [convs, tasks, subs] = await Promise.all([all((c) => s.scanConversations({}, 50, c, ctx)), all((c) => s.scanTasks({}, 50, c, ctx)), all((c) => s.scanSubmissions({}, 50, c, ctx))]);
	const entries = (await Promise.all(convs.map(async (cv) =>
		Promise.all((await all((c) => s.scanEntries({ conversationId: cv.id, order: "ascending" }, 50, c, ctx))).map(async (e) => [cv.id, e, await s.entry(e.id, ctx)]))))).flat();
	const scopes = [{ kind: "session" as const }, ...convs.map((x) => ({ kind: "conversation" as const, conversationId: x.id })), ...tasks.map((t) => ({ kind: "task" as const, taskId: t.id }))];
	const docs: unknown[] = [];
	for (const at of ["current", ...Array.from({ length: Math.min(lastSeq, 120) }, (_, i) => i + 1)] as any[]) {
		for (const scope of scopes) {
			const recs = await all((c) => s.scanDocuments({ scope, at }, 50, c, ctx)).catch((e: Error) => e.message);
			docs.push([at, scope, recs, typeof recs === "string" ? [] : await Promise.all(recs.map((r) => s.document(r.id, at, ctx).catch((e: Error) => e.message)))]);
		}
	}
	return JSON.parse(JSON.stringify({ convs, tasks, subs, entries, docs }));
}

const lastSeqOf = (log: FakeLog) => log.entries.flatMap((e) => JSON.parse(e.data).batches as Batch[]).at(-1)?.seq ?? 0;
async function assertSame(log: FakeLog, copy: Copy, msg?: string) {
	const again = await openCopy(fakeLog(log.entries));
	assert.deepEqual(again.at, copy.at, msg);
	assert.deepEqual(await dump(new JournalStorage(again), lastSeqOf(log)), await dump(new JournalStorage(copy), lastSeqOf(log)), msg);
}

const plain = (v: unknown) => (v === undefined ? v : JSON.parse(JSON.stringify(v, (_, x) => (typeof x === "bigint" ? String(x) : x))));
function partial(actual: unknown, expected: unknown, path = "$") {
	if (expected === null || typeof expected !== "object") return assert.deepEqual(actual, expected, path);
	assert.ok(actual !== null && typeof actual === "object", path);
	if (Array.isArray(expected)) { assert.ok(Array.isArray(actual) && actual.length === expected.length, path); return expected.forEach((e, i) => partial((actual as unknown[])[i], e, `${path}[${i}]`)); }
	for (const [k, e] of Object.entries(expected)) partial((actual as Record<string, unknown>)[k], e, `${path}.${k}`);
}

describe("pi-durable storage conformance on copy + log", () => {
	for (const c of createStorageConformance({
		assertions: {
			ok: (v, m) => assert.ok(v, m), strictEqual: (a, b) => assert.equal(a, b),
			deepEqual: (a, b) => assert.deepEqual(plain(a), plain(b)), partialDeepEqual: (a, b) => partial(plain(a), plain(b)),
			greaterThan: (a, b) => assert.ok(a > b, `${a} <= ${b}`),
			rejects: (op, inc) => assert.rejects(op, (e: Error) => String(e?.message).includes(inc) || assert.fail(`"${e?.message}" missing "${inc}"`)),
		},
		withStorage: async (use) => { const log = fakeLog([], 3), copy = await openCopy(log); await use(new JournalStorage(copy, log)); await assertSame(log, copy, "cold copy diverged"); },
	})) test(c.name, () => c.run());
});

async function seeded() {
	const log = fakeLog(), copy = await openCopy(log), storage = new JournalStorage(copy, log);
	const dataset = await seedStorageBenchmark(storage, { name: "worker", entryCount: 300, taskCount: 40, documentCount: 40 });
	await storage.close(ctx);
	return { log, copy, dataset };
}

function snapshotOf(entries: readonly Entry[], size: number, seq: number, id = "snap"): Entry[] {
	const parts: Batch[][] = [[]];
	let n = 0;
	for (const e of entries) for (const b of JSON.parse(e.data).batches as Batch[]) for (const w of b.writes) {
		if (n === size) { parts.push([]); n = 0; }
		const last = parts.at(-1)!.at(-1);
		if (last?.seq === b.seq) last.writes.push(w); else parts.at(-1)!.push({ seq: b.seq, writes: [w] });
		n++;
	}
	return parts.map((batches, i) => ({ seq: seq + i, id: `${id}-${i + 1}`, data: JSON.stringify({ format: FORMAT, batches, snapshot: { id, part: i + 1, parts: parts.length } }) }));
}

test("paged open, catch-up, diverged/mid-read reset, legacy snapshots, and malformed logs", async () => {
	const { log, copy, dataset } = await seeded(), n = log.entries.length;
	assert.ok(n > 20 && log.entries.every((e) => JSON.parse(e.data).format === FORMAT));
	for (const pageSize of [1, 7, n - 1, n, n + 1]) {
		const paged = fakeLog(structuredClone(log.entries), pageSize), cold = await openCopy(paged), s = new JournalStorage(cold);
		assert.deepEqual([cold.at, paged.opens], [copy.at, [{ seq: 0, id: "" }, ...log.entries.filter((_, i) => (i + 1) % pageSize === 0 && i + 1 < n).map((e) => ({ seq: e.seq, id: e.id }))]]);
		for (const read of STORAGE_READ_BENCHMARKS) assert.equal(await read.run(s, dataset), read.expected(dataset), read.name);
	}
	const reader = fakeLog(log.entries, 4), kept = await openCopy(reader), upTo = kept.at, writer = new JournalStorage(copy, log);
	const cid = (await writer.scanConversations({}, 1, undefined, ctx)).items[0].id;
	for (let index = 0; index < 30; index++) await writer.commit([[{ type: "entry", value: { id: await writer.mintId(), conversationId: cid, kind: "later", data: { index } } as never }]], () => {}, ctx);
	reader.opens.length = 0;
	const later = await openCopy(reader, kept);
	assert.deepEqual([reader.opens[0], reader.opens.length], [upTo, Math.max(1, Math.ceil((log.entries.length - upTo.seq) / 4))]);
	await assertSame(log, later);

	const other = await seeded(), replaced = fakeLog(log.entries, 5);
	assert.deepEqual((await openCopy(fakeLog(other.log.entries), copy)).at, other.copy.at);
	replaced.replace = { after: 2, by: other.log.entries };
	await assertSame(other.log, await openCopy(replaced));

	const parts = snapshotOf(log.entries, 50, 1), moved = fakeLog([...parts], 3), read = await openCopy(moved), last = lastSeqOf(log);
	assert.ok(parts.length > 3 && parts.some((p, i) => i > 0 && JSON.parse(p.data).batches[0].seq === JSON.parse(parts[i - 1].data).batches.at(-1).seq));
	assert.deepEqual(await dump(new JournalStorage(read), last), await dump(new JournalStorage(copy), last));
	const snapStorage = new JournalStorage(read, moved);
	await snapStorage.commit([[{ type: "entry", value: { id: await snapStorage.mintId(), conversationId: cid, kind: "after", data: {} } as never }]], () => {}, ctx);
	assert.equal(moved.entries.at(-1)!.seq, parts.at(-1)!.seq + 1);
	await assertSame(moved, read);
	const short = snapshotOf(other.log.entries, 50, 1, "short").slice(0, 2), whole = snapshotOf(log.entries, 50, short.length + 1, "whole");
	assert.deepEqual(await dump(new JournalStorage(await openCopy(fakeLog([...short, ...whole], 4))), last), await dump(new JournalStorage(copy), last));
	await assert.rejects(openCopy(fakeLog([...short, { seq: short.length + 1, id: "w", data: JSON.stringify({ format: FORMAT, batches: [] }) }])), /after a snapshot cut short/);
	await assert.rejects(openCopy(fakeLog([{ seq: 1, id: "sql", data: JSON.stringify([["CREATE TABLE t (x)"]]) }])), /is not pi-durable's writes/);
	await assert.rejects(openCopy({ open: async () => ({ entries: [], more: true }), commit: async () => {} }), /empty page/);
});

test("read-before-ack isolation, CAS conflicts, commit retries, partial refusal, readers, and LRU", async () => {
	const putConv = async (s: JournalStorage, onAck = (_: unknown, __: number) => {}) => {
		const id = await s.mintId<ConversationId>();
		return { id, p: s.commit([[{ type: "conversation", value: { id } as never }]], onAck, ctx) };
	};
	const isoLog = fakeLog(), started = Promise.withResolvers<void>(), ack = Promise.withResolvers<void>(), origCommit = isoLog.commit;
	isoLog.commit = async (entry) => { started.resolve(); await ack.promise; await origCommit(entry); };
	const iso = new JournalStorage(await openCopy(isoLog), isoLog), { id: isoId, p: write } = await putConv(iso);
	await started.promise;
	const read = iso.conversation(isoId, ctx);
	assert.equal(await Promise.race([read, new Promise((r) => setImmediate(r, "pending"))]), "pending");
	ack.resolve();
	await write;
	assert.equal((await read)?.id, isoId);

	const casLog = fakeLog(), staleCopy = await openCopy(casLog), stale = new JournalStorage(staleCopy, casLog);
	const { id: winId, p: winP } = await putConv(new JournalStorage(await openCopy(casLog), casLog));
	await winP;
	const { id: loseId, p: loseP } = await putConv(stale);
	await assert.rejects(loseP, Written);
	assert.ok(stale.broken);
	await assert.rejects(stale.conversation(loseId, ctx), /failed to write to the log/);
	await assert.rejects(stale.mintId(), /failed to write to the log/);
	assert.deepEqual([writtenIn(new SessionFailed(new Written())), writtenIn(new Error("down"))], [true, false]);
	const recovered = new JournalStorage(await openCopy(casLog, staleCopy));
	assert.deepEqual([(await recovered.conversation(winId, ctx))?.id, (await recovered.scanConversations({}, 10, undefined, ctx)).items.length], [winId, 1]);

	const retryLog = fakeLog(), retry = new JournalStorage(await openCopy(retryLog), retryLog), receipts: number[] = [];
	retryLog.fail = 2;
	await (await putConv(retry)).p;
	assert.deepEqual([retryLog.entries.length, retryLog.commits], [1, 3]);
	retryLog.lose = 1;
	const { id: lostId, p: lostP } = await putConv(retry, (_, seq) => receipts.push(seq));
	await lostP;
	assert.deepEqual([retryLog.entries.length, receipts, retry.broken, (await new JournalStorage(await openCopy(retryLog)).conversation(lostId, ctx))?.id], [2, [2], false, lostId]);
	retryLog.fail = 3;
	await assert.rejects((await putConv(retry)).p, /database down/);
	assert.ok(retry.broken);

	const partLog = fakeLog(), part = new JournalStorage(await openCopy(partLog), partLog), dupId = await part.mintId();
	const refused = await part.commit([[{ type: "conversation", value: { id: dupId } as never }], [{ type: "conversation", value: { id: dupId } as never }]], () => {}, ctx);
	assert.deepEqual([refused.kind, refused.stored, partLog.entries.length, JSON.parse(partLog.entries[0].data).batches.length, part.broken], ["refused", 1, 1, 1, false]);
	const rLog = fakeLog();
	await assert.rejects((await putConv(new JournalStorage(await openCopy(rLog)))).p, /reader/);
	assert.equal(rLog.entries.length, 0);
	const mk = (bytes: number): Copy => ({ memory: new MemoryStorage(), at: { seq: 1, id: "x" }, bytes }), big = mk(1 << 30);
	keep("test\0a", mk(1)); keep("test\0b", mk(1)); keep("test\0a", take("test\0a")!); keep("test\0big", big);
	assert.deepEqual([take("test\0b"), take("test\0a"), take("test\0big"), take("test\0big")], [undefined, undefined, big, undefined]);
});
