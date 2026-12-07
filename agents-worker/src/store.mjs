// pi-durable's storage is a SQLite file. Here it is only this instance's copy: the conversation is kept
// in the org server's database, as a log of the statements every writing transaction ran. A transaction
// is sent to the log before it is committed to the file, and pi-durable shows nothing before its commit
// is stored, so nothing is shown that the log does not have. Any instance can take a persistent agent's next
// message: it opens its file (or none), is sent the commits it lacks, and runs them.
import { randomUUID } from "node:crypto";
import { rmSync } from "node:fs";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";

const LOG = "context_drop_log";

// Written means another server or instance wrote the log's next place first: it has the persistent agent now.
export class Written extends Error {
	constructor() {
		super("another server is writing this persistent's conversation");
		this.name = "Written";
	}
}

// logClient reaches one persistent agent's log on the org server, as the persistent agent.
export function logClient({ api, org, token }) {
	const base = `${api.replace(/\/+$/, "")}/v1/${encodeURIComponent(org)}/agents/log`;
	async function call(path, body) {
		const res = await fetch(`${base}/${path}`, {
			method: "POST",
			headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
			body: JSON.stringify(body),
		});
		const raw = await res.text();
		if (res.status === 409) throw new Written();
		if (!res.ok) throw new Error(`the server answered ${res.status} to the log: ${raw.slice(0, 300)}`);
		return raw ? JSON.parse(raw) : {};
	}
	return {
		open: (seq, id) => call("open", { seq, id }),
		commit: (entry) => call("commit", entry),
	};
}

const encode = (value) =>
	typeof value === "bigint" ? { n: String(value) } : value instanceof Uint8Array ? { b: Buffer.from(value).toString("base64") } : value;
const decode = (value) =>
	value === null || typeof value !== "object" ? value : value.n !== undefined ? BigInt(value.n) : new Uint8Array(Buffer.from(value.b, "base64"));

const mark = (tx, at) => tx.run(`UPDATE ${LOG} SET seq = ?, id = ?`, at.seq, at.id);

export function removeFiles(path) {
	for (const file of [path, `${path}-wal`, `${path}-shm`]) rmSync(file, { force: true });
}

// openStore opens the file as the log's, brought up to date, and returns it with the commit it holds.
export async function openStore(path, log) {
	for (let again = true; ; again = false) {
		const db = await openNodeSqliteDatabase(path);
		try {
			await db.exec(`CREATE TABLE IF NOT EXISTS ${LOG} (one INTEGER PRIMARY KEY CHECK (one = 1), seq INTEGER NOT NULL, id TEXT NOT NULL)`);
			await db.run(`INSERT OR IGNORE INTO ${LOG} VALUES (1, 0, '')`);
			const at = await db.get(`SELECT seq, id FROM ${LOG}`);
			const opened = await log.open(at.seq, at.id);
			if (opened.reset) {
				// The file is not a beginning of this log (another conversation's, or one the log was cut from).
				await db.close();
				removeFiles(path);
				if (!again) throw new Error("the log did not start from the beginning");
				continue;
			}
			for (const entry of opened.entries ?? []) {
				await db.transaction(async (tx) => {
					for (const [sql, params] of JSON.parse(entry.data)) {
						if (params === undefined) await tx.exec(sql);
						else await tx.run(sql, ...params.map(decode));
					}
					await mark(tx, entry);
				});
				at.seq = entry.seq;
				at.id = entry.id;
			}
			return { db, at };
		} catch (error) {
			// Not a file left open: it would stay locked, and the next message cannot use it.
			await db.close().catch(() => {});
			throw error;
		}
	}
}

// logged is the database as pi-durable's storage gets it: one whose every writing transaction is in the
// log before it is committed to the file. If a commit that reached the log fails after it, the file is
// behind the log, and broken says so: the file is dropped and the next message opens it afresh.
export function logged(db, at, log) {
	const state = { broken: false };
	const recording = (tx, writes) => ({
		exec: (sql) => (writes.push([sql]), tx.exec(sql)),
		run: (sql, ...params) => (writes.push([sql, params.map(encode)]), tx.run(sql, ...params)),
		runCounted: (sql, ...params) => (writes.push([sql, params.map(encode)]), tx.runCounted(sql, ...params)),
		get: (sql, ...params) => tx.get(sql, ...params),
		all: (sql, ...params) => tx.all(sql, ...params),
	});
	const transaction = (callback) => {
		let sent = false;
		return db
			.transaction(async (tx) => {
				const writes = [];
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
	return {
		state,
		storage: {
			transaction,
			exec: (sql) => transaction((tx) => tx.exec(sql)),
			run: (sql, ...params) => transaction((tx) => tx.run(sql, ...params)),
			runCounted: (sql, ...params) => transaction((tx) => tx.runCounted(sql, ...params)),
			get: (sql, ...params) => db.get(sql, ...params),
			all: (sql, ...params) => db.all(sql, ...params),
			close: () => db.close(),
		},
	};
}
