// Logs as workers wrote them before pi-durable's writes were the log: pi-durable's SQLite storage, every writing
// transaction's statements one entry, values JSON can't keep encoded as {n} (a 64-bit integer) and {b} (bytes). The
// worker no longer writes these; the tests make them to move.
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { randomUUID } from "node:crypto";
import type { SqliteDatabase, SqliteExecutor, SqliteValue } from "@earendil-works/pi-durable/storage/sqlite";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";
import type { Entry } from "../src/store.ts";

const dir = mkdtempSync(join(tmpdir(), "agents-worker-sqlite-log-"));

const encode = (value: unknown) =>
	typeof value === "bigint" ? { n: String(value) } : value instanceof Uint8Array ? { b: Buffer.from(value).toString("base64") } : value;
type Statement = [sql: string, params?: unknown[]];

// sqliteLog is a SQLite database whose every writing transaction is put in entries, as an old worker did.
export async function sqliteLog(entries: Entry[]): Promise<SqliteDatabase> {
	const db = await openNodeSqliteDatabase(join(dir, `${randomUUID()}.sqlite`));
	const recording = (tx: SqliteExecutor, writes: Statement[]): SqliteExecutor => ({
		exec: (sql: string) => (writes.push([sql]), tx.exec(sql)),
		run: (sql: string, ...params: SqliteValue[]) => (writes.push([sql, params.map(encode)]), tx.run(sql, ...params)),
		runCounted: (sql: string, ...params: SqliteValue[]) => (writes.push([sql, params.map(encode)]), tx.runCounted(sql, ...params)),
		get: <T extends object>(sql: string, ...params: SqliteValue[]) => tx.get<T>(sql, ...params),
		all: <T extends object>(sql: string, ...params: SqliteValue[]) => tx.all<T>(sql, ...params),
	});
	const transaction = <T>(callback: (tx: SqliteExecutor) => Promise<T>): Promise<T> =>
		db.transaction(async (tx) => {
			const writes: Statement[] = [];
			const result = await callback(recording(tx, writes));
			if (writes.length > 0) {
				const seq = (entries.at(-1)?.seq ?? 0) + 1;
				entries.push({ seq, id: `sql-${seq}-${randomUUID()}`, data: JSON.stringify(writes) });
			}
			return result;
		});
	return {
		transaction,
		exec: (sql) => transaction((tx) => tx.exec(sql)),
		run: (sql, ...params) => transaction((tx) => tx.run(sql, ...params)),
		runCounted: (sql, ...params) => transaction((tx) => tx.runCounted(sql, ...params)),
		get: (sql, ...params) => db.get(sql, ...params),
		all: (sql, ...params) => db.all(sql, ...params),
		close: () => db.close(),
	};
}

// replayed is a log's statements run again into a fresh database: the conversation an old worker would have read.
export async function replayed(entries: readonly Entry[]): Promise<SqliteDatabase> {
	const db = await openNodeSqliteDatabase(join(dir, `${randomUUID()}.sqlite`));
	for (const e of entries) {
		await db.transaction(async (tx) => {
			for (const [sql, params] of JSON.parse(e.data) as Statement[]) {
				if (params === undefined) await tx.exec(sql);
				else
					await tx.run(
						sql,
						...params.map((v) =>
							v === null || typeof v !== "object" ? (v as SqliteValue) : "n" in v ? BigInt((v as { n: string }).n) : new Uint8Array(Buffer.from((v as { b: string }).b, "base64")),
						),
					);
			}
		});
	}
	return db;
}
