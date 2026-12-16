// Logs from before pi-durable's writes were the log hold, in each entry, the SQLite statements one transaction of
// pi-durable's SQLite storage ran. Such a log is moved once (journal.ts): its statements are run again into a SQLite
// file of this instance's, what that storage holds is read out as pi-durable's writes, and those are checked to be
// the same conversation, read through pi-durable's Storage, before they go to the log. Nothing here writes a statement
// to the log, or runs an agent on SQLite.
import { randomUUID } from "node:crypto";
import { mkdirSync, rmSync } from "node:fs";
import { join } from "node:path";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { type ConversationId, type DocumentId, MemoryStorage, type Seq, type Storage, type StorageWrite } from "@earendil-works/pi-durable";
import { type SqliteDatabase, type SqliteValue, SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";
import type { Entry } from "./store.ts";

/** One commit's writes, at the seq pi-durable gave it. */
export interface Batch {
	seq: number;
	writes: StorageWrite[];
}

// An entry of the SQLite log is a JSON array of statements; one of pi-durable's writes is a JSON object.
export const isLegacy = (data: string) => data.trimStart().startsWith("[");

type Statement = [sql: string, params?: unknown[]];

// How the SQLite log kept what JSON does not: a 64-bit integer as {n}, bytes as {b} in base64.
const decode = (value: unknown): SqliteValue =>
	value === null || typeof value !== "object"
		? (value as SqliteValue)
		: "n" in value
			? BigInt(value.n as string)
			: new Uint8Array(Buffer.from((value as { b: string }).b, "base64"));

const DIR = process.env.AGENTS_WORKER_DIR ?? "/tmp/agents-worker";

/** Replay is a SQLite log run again into a file of this instance's, an entry at a time. */
export class Replay {
	readonly #path: string;
	readonly #db: SqliteDatabase;

	private constructor(path: string, db: SqliteDatabase) {
		this.#path = path;
		this.#db = db;
	}

	static async open(): Promise<Replay> {
		mkdirSync(DIR, { recursive: true, mode: 0o700 });
		const path = join(DIR, `moving-${randomUUID()}.sqlite`);
		return new Replay(path, await openNodeSqliteDatabase(path));
	}

	/** apply runs one entry's statements, in one transaction. */
	async apply(entry: Entry) {
		await this.#db.transaction(async (tx) => {
			for (const [sql, params] of JSON.parse(entry.data) as Statement[]) {
				if (params === undefined) await tx.exec(sql);
				else await tx.run(sql, ...params.map(decode));
			}
		});
	}

	/** writes is what the file holds, as pi-durable's writes, checked to be the same conversation. */
	async writes(): Promise<{ batches: Batch[]; memory: MemoryStorage }> {
		// pi-durable brings an older log's tables up to its own, in the file alone.
		const storage = await SqliteStorage.open(this.#db);
		try {
			const batches = await batchesOf(this.#db);
			const memory = new MemoryStorage();
			for (const b of batches) memory.prepareCommit(b.writes, b.seq as Seq).apply();
			await same(storage, memory, this.#db);
			return { batches, memory };
		} finally {
			await storage.close(ctx).catch(() => {});
		}
	}

	/** discard closes the file and deletes it. */
	async discard() {
		await this.#db.close().catch(() => {});
		for (const file of [this.#path, `${this.#path}-wal`, `${this.#path}-shm`]) rmSync(file, { force: true });
	}
}

type Rows<T> = Promise<T[]>;
const all = <T extends object>(db: SqliteDatabase, sql: string): Rows<T> => db.all<T>(sql);

// batchesOf reads pi-durable's records out of its SQLite tables, as the commits that would make them: each entry at
// the commit that stored it, each document made, changed and retired at the commits it was, with the revisions the
// file kept (all of them for a document that keeps its history; for one that keeps only its current state, its latest
// base and what came after it). The conversations come first. Tasks and submissions, which the file keeps as they
// are now, come at the last commit.
async function batchesOf(db: SqliteDatabase): Promise<Batch[]> {
	const meta = await db.get<{ next_seq: number }>("SELECT next_seq FROM durable_metadata WHERE singleton = 1");
	const conversations = await all<{ record: string }>(db, "SELECT record FROM conversations ORDER BY id");
	const entries = await all<{ commit_seq: number; record: string }>(db, "SELECT commit_seq, record FROM entries ORDER BY id");
	const tasks = await all<{ record: string }>(db, "SELECT record FROM tasks ORDER BY id");
	const submissions = await all<{ record: string }>(db, "SELECT record FROM submissions ORDER BY id");
	const documents = await all<{ id: number; created_at: number; retired_at: number | null; record: string }>(
		db,
		"SELECT id, created_at, retired_at, record FROM documents ORDER BY id",
	);
	const revisions = await all<{ document_id: number; seq: number; kind: "base" | "delta"; version: number; content: string }>(
		db,
		"SELECT document_id, seq, kind, version, content FROM document_revisions ORDER BY document_id, seq",
	);

	// Each commit's writes, by kind: a batch lists them in this order, so a retirement frees its address first.
	const kinds = ["conversation", "document.retire", "document.create", "document.change", "entry", "task", "submission"] as const;
	const at = new Map<number, Map<string, StorageWrite[]>>();
	const put = (seq: number, write: StorageWrite) => {
		let batch = at.get(seq);
		if (!batch) at.set(seq, (batch = new Map()));
		const list = batch.get(write.type) ?? [];
		list.push(write);
		batch.set(write.type, list);
	};

	for (const e of entries) put(e.commit_seq, { type: "entry", value: JSON.parse(e.record) });
	const byDocument = new Map<number, typeof revisions>();
	for (const r of revisions) byDocument.set(r.document_id, [...(byDocument.get(r.document_id) ?? []), r]);
	for (const d of documents) {
		// One made and retired by the same commit was never there at any commit.
		if (d.retired_at === d.created_at) continue;
		const { createdAt: _c, retiredAt: _r, ...record } = JSON.parse(d.record);
		const kept = byDocument.get(d.id) ?? [];
		const content = (r: (typeof kept)[number]) =>
			r.kind === "base" ? { kind: "base" as const, version: r.version, value: JSON.parse(r.content) } : { kind: "delta" as const, version: r.version, ops: JSON.parse(r.content) };
		// It is made with its first base. A document that keeps only its current state has kept none from before its
		// latest one, or none at all once retired: what it held then cannot be read (pi-durable refuses to read it at a
		// past commit), so it is made with the base it has, or an empty one.
		const first = kept.find((r) => r.kind === "base");
		const base = first ? content(first) : { kind: "base" as const, version: 1, value: {} };
		put(d.created_at, { type: "document.create", record, content: base as never });
		for (const r of kept) {
			if (r === first && r.seq === d.created_at) continue;
			put(r.seq, { type: "document.change", id: d.id as DocumentId, content: content(r) as never });
		}
		if (d.retired_at !== null) put(d.retired_at, { type: "document.retire", id: d.id as DocumentId });
	}

	const seqs = [...at.keys()];
	const first = seqs.length ? Math.min(...seqs) : 1;
	const last = Math.max(first, meta ? meta.next_seq - 1 : 1, ...seqs);
	for (const c of conversations) put(first, { type: "conversation", value: JSON.parse(c.record) });
	for (const t of tasks) put(last, { type: "task", value: JSON.parse(t.record) });
	for (const s of submissions) put(last, { type: "submission", value: JSON.parse(s.record) });
	return [...at.entries()]
		.sort(([a], [b]) => a - b)
		.map(([seq, batch]) => ({ seq, writes: kinds.flatMap((k) => batch.get(k) ?? []) }));
}

// same checks that two storages hold the same conversation, as pi-durable's Storage reads it: every conversation,
// entry (and the commit that stored it), head marker, task and submission, and every document, now and, for one that
// keeps its history, at each commit it changed at. It throws at the first difference.
async function same(want: Storage, got: Storage, db: SqliteDatabase) {
	const check = async (what: string, read: (s: Storage) => Promise<unknown>) => {
		const [a, b] = await Promise.all([read(want).catch((e: Error) => `refused: ${e.message}`), read(got).catch((e: Error) => `refused: ${e.message}`)]);
		if (JSON.stringify(a) !== JSON.stringify(b)) throw new Error(`the conversation moved from SQLite statements differs at ${what}`);
	};
	const pages = async <T>(scan: (cursor: unknown) => Promise<{ items: readonly T[]; next?: unknown }>) => {
		const out: T[] = [];
		for (let cursor: unknown; ; ) {
			const page = await scan(cursor);
			out.push(...page.items);
			if (page.next === undefined) return out;
			cursor = page.next;
		}
	};
	// biome-ignore lint: cursors are the storage's own
	const c = (cursor: unknown) => cursor as any;
	await check("its conversations", (s) => pages((x) => s.scanConversations({}, 200, c(x), ctx)));
	await check("its tasks", (s) => pages((x) => s.scanTasks({}, 200, c(x), ctx)));
	await check("its submissions", (s) => pages((x) => s.scanSubmissions({}, 200, c(x), ctx)));
	const conversations = await pages((x) => want.scanConversations({}, 200, c(x), ctx));
	for (const { id } of conversations) {
		await check(`conversation ${id}'s entries`, (s) => pages((x) => s.scanEntries({ conversationId: id as ConversationId, order: "ascending" }, 200, c(x), ctx)));
		await check(`conversation ${id}'s head`, (s) => s.findLatestHeadMarker(id as ConversationId, undefined, ctx));
		await check(`conversation ${id}'s documents`, (s) => pages((x) => s.scanDocuments({ scope: { kind: "conversation", conversationId: id as ConversationId }, at: "current" }, 200, c(x), ctx)));
	}
	for (const { id } of await pages((x) => want.scanTasks({}, 200, c(x), ctx))) {
		await check(`task ${id}'s documents`, (s) => pages((x) => s.scanDocuments({ scope: { kind: "task", taskId: id }, at: "current" }, 200, c(x), ctx)));
	}
	await check("the session's documents", (s) => pages((x) => s.scanDocuments({ scope: { kind: "session" }, at: "current" }, 200, c(x), ctx)));
	for (const { id } of await all<{ id: number }>(db, "SELECT id FROM entries ORDER BY id")) {
		// biome-ignore lint: an entry's ID
		await check(`entry ${id}`, (s) => s.entry(id as any, ctx));
	}
	const points = await all<{ id: number; seq: number }>(
		db,
		"SELECT d.id, r.seq FROM documents d JOIN document_revisions r ON r.document_id = d.id UNION SELECT id, created_at FROM documents UNION SELECT id, 0 FROM documents ORDER BY 1, 2",
	);
	for (const { id, seq } of points) {
		const at = seq === 0 ? ("current" as const) : (seq as Seq);
		await check(`document ${id} at ${seq || "now"}`, (s) => s.document(id as DocumentId, at, ctx));
	}
}
