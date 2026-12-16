import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { CURRENT_SQLITE_SCHEMA_VERSION, SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { logged, openStore } from "../src/store.ts";

const dir = mkdtempSync(join(tmpdir(), "agents-worker-store-"));
after(() => rmSync(dir, { recursive: true, force: true }));

type Entry = { seq: number; id: string; data: string };
// One agent's log as the org server keeps it.
const logOf = (entries: Entry[]) => ({
	open: async (seq: number) => ({ entries: entries.filter((e) => e.seq > seq) }),
	commit: async (entry: Entry) => void entries.push(entry),
});

test("a copy written to apart from the log is made again from the log", async () => {
	const entries: Entry[] = [];
	const log = logOf(entries);
	// A copy an earlier worker read before the agent's first message: pi-durable made its tables there, and not in the log.
	const copy = join(dir, "read.sqlite");
	await (await SqliteStorage.open((await openStore(copy, log)).db)).close(ctx);
	// The agent's first message makes the same tables, in the log.
	const turn = await openStore(join(dir, "turn.sqlite"), log);
	await (await SqliteStorage.open(logged(turn.db, turn.at, log).storage)).close(ctx);
	assert.ok(entries.length > 0);
	const logBefore = JSON.stringify(entries);

	const { db, at } = await openStore(copy, log);
	try {
		assert.equal(at.seq, entries.at(-1)!.seq);
		assert.deepEqual({ ...(await db.get("SELECT version FROM durable_schema")) }, { version: CURRENT_SQLITE_SCHEMA_VERSION });
	} finally {
		await db.close();
	}
	assert.equal(JSON.stringify(entries), logBefore, "opening the copy changed the log");
});

test("a log that does not apply to a fresh copy either is an error", async () => {
	const log = logOf([{ seq: 1, id: "a", data: JSON.stringify([["CREATE TABLE t (x)"], ["CREATE TABLE t (x)"]]) }]);
	await assert.rejects(openStore(join(dir, "bad.sqlite"), log), /table t already exists/);
});

// pagedLogOf is a log as the org server keeps it, read pageSize entries a page: opens are the places it was asked
// for pages from. replaceAfter, when set, makes the log another one (a conversation made again) once that many
// pages have been read.
function pagedLogOf(entries: Entry[], pageSize: number) {
	const opens: { seq: number; id: string }[] = [];
	const log = {
		entries,
		opens,
		replaceAfter: 0,
		replacement: [] as Entry[],
		open: async (seq: number, id: string) => {
			opens.push({ seq, id });
			if (log.replaceAfter > 0 && opens.length > log.replaceAfter) {
				log.entries = log.replacement;
				log.replaceAfter = 0;
			}
			const at = seq === 0 ? -1 : log.entries.findIndex((e) => e.seq === seq);
			if (seq !== 0 && (at < 0 || log.entries[at].id !== id)) return { reset: true, entries: [] };
			const rest = log.entries.slice(at + 1);
			return { entries: rest.slice(0, pageSize), more: rest.length > pageSize };
		},
		commit: async (entry: Entry) => void log.entries.push(entry),
	};
	return log;
}

// A conversation as pi-durable writes it, through the worker's own logging: every value kind the log encodes.
async function conversation(path: string, log: { open: (seq: number, id: string) => Promise<object>; commit: (e: Entry) => Promise<void> }, rows: number) {
	const turn = await openStore(path, log);
	const db = logged(turn.db, turn.at, log).storage;
	await db.exec("CREATE TABLE notes (n INTEGER PRIMARY KEY, text TEXT, big INTEGER, raw BLOB, absent TEXT)");
	for (let i = 0; i < rows; i++) {
		await db.run("INSERT INTO notes VALUES (?, ?, ?, ?, ?)", i, `note ${i} ${"é".repeat(i % 7)}`, 2n ** 62n + BigInt(i), new Uint8Array([i % 256, 0, 255]), null);
		if (i % 5 === 4) await db.run("UPDATE notes SET text = ? WHERE n = ?", `edited ${i}`, i - 2);
		if (i % 11 === 10) await db.run("DELETE FROM notes WHERE n = ?", i - 7);
	}
	await (await SqliteStorage.open(db)).close(ctx);
}

// dump is every table's rows in the file, the log's own place included, each value as SQLite quotes it: exact for
// every kind (64-bit integers, blobs, text, null).
async function dump(db: { all: <T extends object>(sql: string) => Promise<T[]> }) {
	const out: Record<string, unknown> = {};
	const tables = await db.all<{ name: string; sql: string }>("SELECT name, sql FROM sqlite_master WHERE type = 'table' ORDER BY name");
	for (const { name, sql } of tables) {
		const columns = await db.all<{ name: string }>(`SELECT name FROM pragma_table_info('${name}')`);
		const quoted = columns.map((c) => `quote("${c.name}")`).join(", ");
		const order = columns.map((_, i) => i + 1).join(", ");
		out[name] = { sql, rows: (await db.all<Record<string, string>>(`SELECT ${quoted} FROM "${name}" ORDER BY ${order}`)).map(Object.values) };
	}
	return out;
}

test("a cold copy is made from a log longer than a page, a page at a time, and is the same database", async () => {
	const entries: Entry[] = [];
	await conversation(join(dir, "writer.sqlite"), logOf(entries), 40);
	assert.ok(entries.length > 40, `only ${entries.length} commits`);
	// The copy a worker would make from the whole log at once.
	const whole = await openStore(join(dir, "whole.sqlite"), logOf(structuredClone(entries)));
	const want = await dump(whole.db);
	await whole.db.close();
	assert.equal((want.notes as { rows: unknown[] }).rows.length, 40 - 3, "the conversation's rows are not in the copy");

	for (const pageSize of [1, 3, 7, entries.length - 1, entries.length, entries.length + 1]) {
		const log = pagedLogOf(structuredClone(entries), pageSize);
		const { db, at } = await openStore(join(dir, `cold-${pageSize}.sqlite`), log);
		try {
			assert.deepEqual({ seq: at.seq, id: at.id }, { seq: entries.at(-1)!.seq, id: entries.at(-1)!.id });
			assert.deepEqual(await dump(db), want, `a copy read ${pageSize} entries a page`);
		} finally {
			await db.close();
		}
		// Each page was asked for from the last commit of the one before, and no page twice.
		const pages = Math.max(1, Math.ceil(entries.length / pageSize));
		assert.deepEqual(log.opens, [{ seq: 0, id: "" }, ...entries.filter((_, i) => (i + 1) % pageSize === 0 && i + 1 < entries.length).map((e) => ({ seq: e.seq, id: e.id }))]);
		assert.equal(log.opens.length, pages);
	}
});

test("a copy reads only the pages after it, and a copy and a cold one of the same log are the same database", async () => {
	const entries: Entry[] = [];
	const writer = logOf(entries);
	await conversation(join(dir, "inc-writer.sqlite"), writer, 10);
	const log = pagedLogOf(entries, 4);
	const copy = join(dir, "inc-copy.sqlite");
	const first = await openStore(copy, log);
	const upTo = { seq: first.at.seq, id: first.at.id };
	await first.db.close();

	// The conversation goes on elsewhere: more commits after the copy's.
	const other = await openStore(join(dir, "inc-writer.sqlite"), writer);
	const db = logged(other.db, other.at, writer).storage;
	for (let i = 100; i < 120; i++) await db.run("INSERT INTO notes VALUES (?, ?, ?, ?, ?)", i, `later ${i}`, BigInt(i), new Uint8Array([1]), null);
	await other.db.close();

	log.opens.length = 0;
	const later = await openStore(copy, log);
	const added = entries.filter((e) => e.seq > upTo.seq);
	assert.equal(added.length, 20);
	assert.deepEqual(log.opens[0], upTo, "the copy was not read from where it ended");
	assert.equal(log.opens.length, Math.ceil(added.length / 4));
	const cold = await openStore(join(dir, "inc-cold.sqlite"), pagedLogOf(entries, 4));
	try {
		assert.equal(later.at.seq, entries.at(-1)!.seq);
		assert.deepEqual(await dump(later.db), await dump(cold.db));
	} finally {
		await later.db.close();
		await cold.db.close();
	}
});

test("a log made again while it is read a page at a time is read again from its beginning", async () => {
	const before: Entry[] = [];
	await conversation(join(dir, "again-a.sqlite"), logOf(before), 8);
	const after: Entry[] = [];
	await conversation(join(dir, "again-b.sqlite"), logOf(after), 15);
	const log = pagedLogOf(before, 3);
	log.replaceAfter = 2;
	log.replacement = after;
	const { db, at } = await openStore(join(dir, "again.sqlite"), log);
	const fresh = await openStore(join(dir, "again-fresh.sqlite"), logOf(structuredClone(after)));
	try {
		assert.equal(at.seq, after.at(-1)!.seq);
		assert.equal(at.id, after.at(-1)!.id);
		assert.deepEqual(await dump(db), await dump(fresh.db));
	} finally {
		await db.close();
		await fresh.db.close();
	}
});

test("a page that is empty but says more is an error, not a copy cut short", async () => {
	const log = { open: async () => ({ entries: [], more: true }), commit: async () => {} };
	await assert.rejects(openStore(join(dir, "empty-page.sqlite"), log), /empty page/);
});

test("a server from before pages, which sends the whole log in one answer, still makes the copy", async () => {
	const entries: Entry[] = [];
	await conversation(join(dir, "old-writer.sqlite"), logOf(entries), 12);
	const opens: number[] = [];
	const old = { open: async (seq: number) => (opens.push(seq), { entries: entries.filter((e) => e.seq > seq) }), commit: async () => {} };
	const { db, at } = await openStore(join(dir, "old.sqlite"), old);
	const paged = await openStore(join(dir, "old-paged.sqlite"), pagedLogOf(entries, 5));
	try {
		assert.deepEqual(opens, [0]);
		assert.equal(at.seq, entries.at(-1)!.seq);
		assert.deepEqual(await dump(db), await dump(paged.db));
	} finally {
		await db.close();
		await paged.db.close();
	}
});
