// An agent's log on the org server, as the worker reaches it: as the agent, a page of it at a time, and a commit at
// a time (journal.ts has what the log holds, and the storage made of it).
import type { Server } from "./types.ts";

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
export function logClient(req: Server, turn = "", retiring = "") {
	const { token } = req;
	async function call(path: string, body: object, missing?: Opened): Promise<Opened> {
		const res = await fetch(`${serverUrl(req)}/log/${path}`, {
			method: "POST",
			headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
			body: JSON.stringify(body),
		});
		const raw = await res.text();
		if (res.status === 409) throw new Written();
		if (res.status === 404 && missing) return missing;
		if (!res.ok) throw new Error(`the server answered ${res.status} to the log: ${raw.slice(0, 300)}`);
		return raw ? (JSON.parse(raw) as Opened) : {};
	}
	return {
		// A page at a time: the server says there is more while the log goes on after the page.
		open: (seq: number, id: string) => call("open", { seq, id, page: true }),
		commit: (entry: Entry) => call("commit", turn ? { ...entry, turn, retiring } : entry).then(() => {}),
		// Its checkpoint's parts, in places of their own (journal.ts). A server from before checkpoints has none.
		checkpoint: {
			open: (seq: number, id: string) => call("checkpoint/open", { seq, id, page: true }, {}),
			commit: (entry: Entry) => call("checkpoint/commit", entry).then(() => {}),
			trim: (seq: number, id: string) => call("checkpoint/trim", { seq, id }).then(() => {}),
		},
	};
}

/** An entry of the log: its place, its ID, and what it holds. */
export interface Entry {
	seq: number;
	id: string;
	data: string;
}
type Opened = { reset?: boolean; entries?: Entry[]; more?: boolean };
type Client = ReturnType<typeof logClient>;
export type Log = Pick<Client, "open" | "commit"> & Partial<Pick<Client, "checkpoint">>;
/** Where a copy of the log has got to. */
export interface At {
	seq: number;
	id: string;
}
