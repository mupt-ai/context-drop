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
