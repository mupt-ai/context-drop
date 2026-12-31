// Org server client for agent tool calls and paged durable logs.
import type { Server } from "./types.ts";

export class Written extends Error {
	constructor() {
		super("another instance is writing this agent's conversation");
		this.name = "Written";
	}
}

export function writtenIn(error: unknown): boolean {
	for (let e = error, depth = 0; e instanceof Error && depth < 8; e = e.cause, depth++) if (e instanceof Written) return true;
	return false;
}

export async function postServer(req: Server, path: string, body: object, signal?: AbortSignal) {
	const res = await fetch(`${req.api.replace(/\/+$/, "")}/v1/${encodeURIComponent(req.org)}/agents/${path}`, {
		method: "POST",
		headers: { Authorization: `Bearer ${req.token}`, "Content-Type": "application/json" },
		body: JSON.stringify(body),
		signal,
	});
	return { res, raw: await res.text() };
}

export function logClient(req: Server & { scope?: string; reader?: string; reader_source?: string; reader_since?: string }, turn = "") {
	async function call(path: string, body: object): Promise<Opened> {
		const { res, raw } = await postServer(req, `log/${path}`, body);
		if (res.status === 409) throw new Written();
		if (!res.ok) throw new Error(`the server answered ${res.status} to the log: ${raw.slice(0, 300)}`);
		return raw ? (JSON.parse(raw) as Opened) : {};
	}
	return {
		// The server answers with a page, and says there is more while the log goes on after it.
		open: (seq: number, id: string) => call("open", { seq, id, scope: req.scope, turn: turn || undefined, reader: req.reader, reader_since: req.reader_since, reader_source: req.reader_source }),
		commit: (entry: Entry) => call("commit", turn ? { ...entry, turn, scope: req.scope } : entry).then(() => {}),
	};
}

export interface Entry { placed?: string[]; seq: number; id: string; data: string }
type Opened = { reset?: boolean; entries?: Entry[]; more?: boolean };
export type Log = Pick<ReturnType<typeof logClient>, "open" | "commit">;
export interface At { seq: number; id: string }
