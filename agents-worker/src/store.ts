// The org server's log of an agent's conversation, as the worker reaches it (logClient), and the storage of a log that
// began before pi-durable's writes were the log (journal.ts has those). That storage is a SQLite file, here only this
// instance's copy: the log is the statements every writing transaction ran. A transaction is sent to the log before
// it is committed to the file, and pi-durable shows nothing before its commit is stored, so nothing is shown that the
// log does not have. Any instance can take an agent's next message: it opens its file (or none), is sent the commits
// it lacks, and runs them.
import { randomUUID } from "node:crypto";
import { rmSync } from "node:fs";
import type { SqliteDatabase, SqliteExecutor, SqliteValue } from "@earendil-works/pi-durable/storage/sqlite";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";
import type { Server } from "./types.ts";
import { messageOf } from "./util.ts";

const LOG = "context_drop_log";

// Written means another instance wrote the log's next place first: it has the agent now.
export class Written extends Error {
	constructor() {
		super("another instance is writing this agent's conversation");
		this.name = "Written";
	}
}

// writtenIn says error is, or was caused by, a Written: pi-durable ends a session its storage failed in, and the calls
// after the one that failed reject with why the session ended, the storage's error as its cause.
export function writtenIn(error: unknown): boolean {
	for (let e = error, depth = 0; e instanceof Error && depth < 8; e = e.cause, depth++) if (e instanceof Written) return true;
	return false;
}

// serverUrl is where the org server answers the worker's calls for an org's agents.
export const serverUrl = ({ api, org }: Pick<Server, "api" | "org">) => `${api.replace(/\/+$/, "")}/v1/${encodeURIComponent(org)}/agents`;

// logClient reaches one agent's log on the org server, as the agent.
export function logClient(req: Server) {
	const { token } = req;
	async function call(path: string, body: object): Promise<Opened> {
		const res = await fetch(`${serverUrl(req)}/log/${path}`, {
			method: "POST",
			headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
			body: JSON.stringify(body),
		});
		const raw = await res.text();
		if (res.status === 409) throw new Written();
		if (!res.ok) throw new Error(`the server answered ${res.status} to the log: ${raw.slice(0, 300)}`);
		return raw ? (JSON.parse(raw) as Opened) : {};
	}
	return {
		// A page at a time: the server says there is more while the log goes on after the page.
		open: (seq: number, id: string) => call("open", { seq, id, page: true }),
		commit: (entry: Entry) => call("commit", entry).then(() => {}),
	};
}

/** The log's side of the worker's calls: one transaction's statements, in order. */
export interface Entry {
	seq: number;
	id: string;
	data: string;
}
type Opened = { reset?: boolean; entries?: Entry[]; more?: boolean };
export type Log = Pick<ReturnType<typeof logClient>, "open" | "commit">;
/** Where a file's copy of the log has got to. */
export interface At {
	seq: number;
	id: string;
}
type Write = [sql: string, params?: unknown[]];

const encode = (value: unknown) =>
	typeof value === "bigint" ? { n: String(value) } : value instanceof Uint8Array ? { b: Buffer.from(value).toString("base64") } : value;
const decode = (value: unknown): SqliteValue =>
	value === null || typeof value !== "object"
		? (value as SqliteValue)
		: "n" in value
			? BigInt(value.n as string)
			: new Uint8Array(Buffer.from((value as { b: string }).b, "base64"));

const mark = (tx: SqliteExecutor, at: At) => tx.run(`UPDATE ${LOG} SET seq = ?, id = ?`, at.seq, at.id);

export function removeFiles(path: string) {
	for (const file of [path, `${path}-wal`, `${path}-shm`]) rmSync(file, { force: true });
}

// openStore opens the file as the log's, brought up to date, and returns it with the commit it holds. The log comes a
// page at a time, each asked for from the last commit of the one before, so a long conversation is never one response.
export async function openStore(path: string, log: Log): Promise<{ db: SqliteDatabase; at: At }> {
	for (let again = true; ; again = false) {
		const db = await openNodeSqliteDatabase(path);
		try {
			await db.exec(`CREATE TABLE IF NOT EXISTS ${LOG} (one INTEGER PRIMARY KEY CHECK (one = 1), seq INTEGER NOT NULL, id TEXT NOT NULL)`);
			await db.run(`INSERT OR IGNORE INTO ${LOG} VALUES (1, 0, '')`);
			const at = (await db.get<At>(`SELECT seq, id FROM ${LOG}`))!;
			let made = false;
			for (let first = true; ; first = false) {
				const opened = await log.open(at.seq, at.id);
				if (opened.reset) {
					// The file is not a beginning of this log (another conversation's, or one the log was cut from); or,
					// past the first page, the log was made again while it was read.
					await db.close();
					removeFiles(path);
					if (!again) throw new Error(first ? "the log did not start from the beginning" : "the log changed while it was read");
					made = true;
					break;
				}
				const entries = opened.entries ?? [];
				if (opened.more && entries.length === 0) throw new Error("the server sent an empty page of the log, with more to come");
				try {
					for (const entry of entries) {
						await db.transaction(async (tx) => {
							for (const [sql, params] of JSON.parse(entry.data) as Write[]) {
								if (params === undefined) await tx.exec(sql);
								else await tx.run(sql, ...params.map(decode));
							}
							await mark(tx, entry);
						});
						at.seq = entry.seq;
						at.id = entry.id;
					}
				} catch (error) {
					// The file has something the log does not, so the log's commits do not apply to it. The log is the
					// conversation and the file only a copy of it: the copy is made again from the log's beginning, once.
					if (!again) throw error;
					process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `the log does not apply to ${path}, made again from the log: ${messageOf(error)}`, seq: at.seq })}\n`);
					await db.close();
					removeFiles(path);
					made = true;
					break;
				}
				if (!opened.more) break;
			}
			if (made) continue;
			return { db, at };
		} catch (error) {
			// Not a file left open: it would stay locked, and the next message cannot use it.
			await db.close().catch(() => {});
			throw error;
		}
	}
}

// unlogged is the database as a read gives it to pi-durable, which writes to it as it opens it: the tables of a
// conversation that has not begun, or what a newer pi-durable adds. A read sends nothing to the log, so those writes
// are in the file alone, and the log's next commits, which make the same tables, would not apply to it. changed says,
// once the database is closed, that it was written to: the file is then dropped, and the next read makes it again.
export async function unlogged(db: SqliteDatabase) {
	// Rows written, and the schema's version, which every change to a table or an index moves.
	const writes = () => db.get<{ rows: number; schema: number }>("SELECT total_changes() AS rows, schema_version AS schema FROM pragma_schema_version");
	const before = await writes();
	const state = { changed: false, closed: false };
	const storage: SqliteDatabase = {
		transaction: (callback) => db.transaction(callback),
		exec: (sql) => db.exec(sql),
		run: (sql, ...params) => db.run(sql, ...params),
		runCounted: (sql, ...params) => db.runCounted(sql, ...params),
		get: (sql, ...params) => db.get(sql, ...params),
		all: (sql, ...params) => db.all(sql, ...params),
		close: async () => {
			if (state.closed) return;
			state.closed = true;
			const after = await writes().catch(() => undefined);
			state.changed = after?.rows !== before?.rows || after?.schema !== before?.schema;
			await db.close();
		},
	};
	return { state, storage };
}

// logged is the database as pi-durable's storage gets it: one whose every writing transaction is in the
// log before it is committed to the file. If a commit that reached the log fails after it, the file is
// behind the log, and broken says so: the file is dropped and the next message opens it afresh.
export function logged(db: SqliteDatabase, at: At, log: Log) {
	const state = { broken: false };
	const recording = (tx: SqliteExecutor, writes: Write[]): SqliteExecutor => ({
		exec: (sql: string) => (writes.push([sql]), tx.exec(sql)),
		run: (sql: string, ...params: SqliteValue[]) => (writes.push([sql, params.map(encode)]), tx.run(sql, ...params)),
		runCounted: (sql: string, ...params: SqliteValue[]) => (writes.push([sql, params.map(encode)]), tx.runCounted(sql, ...params)),
		get: <T extends object>(sql: string, ...params: SqliteValue[]) => tx.get<T>(sql, ...params),
		all: <T extends object>(sql: string, ...params: SqliteValue[]) => tx.all<T>(sql, ...params),
	});
	const transaction = <T>(callback: (tx: SqliteExecutor) => Promise<T>): Promise<T> => {
		let sent = false;
		return db
			.transaction(async (tx) => {
				const writes: Write[] = [];
				const result = await callback(recording(tx, writes));
				if (writes.length === 0) return result;
				const next = { seq: at.seq + 1, id: randomUUID() };
				await mark(tx, next);
				sent = true;
				await log.commit({ ...next, data: JSON.stringify(writes) });
				at.seq = next.seq;
				at.id = next.id;
				return result;
			})
			.catch((error) => {
				// Whether the log has this commit is not known. The next open finds out, from the file's mark.
				if (sent) state.broken = true;
				throw error;
			});
	};
	const storage: SqliteDatabase = {
		transaction,
		exec: (sql) => transaction((tx) => tx.exec(sql)),
		run: (sql, ...params) => transaction((tx) => tx.run(sql, ...params)),
		runCounted: (sql, ...params) => transaction((tx) => tx.runCounted(sql, ...params)),
		get: (sql, ...params) => db.get(sql, ...params),
		all: (sql, ...params) => db.all(sql, ...params),
		close: () => db.close(),
	};
	return { state, storage };
}
