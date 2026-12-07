// An agent's computer: an E2B sandbox that is its alone, with bash and files, kept between messages.
//
// The worker keeps no record of which sandbox is whose. Each is made with the org and the agent in its
// metadata and found by them again, so any instance reaches it, and E2B pauses it when it sits idle (its
// files and memory kept) and resumes it when it is connected to.
import { createHash } from "node:crypto";
import { CommandExitError, NotFoundError, Sandbox, type SandboxInfo, TimeoutError } from "e2b";
import type { Agent, Computer } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";

/** Which computer a call is for: the agent, and the E2B account and template it is in. */
export type Who = Agent & Computer;

// IDLE is how long a computer runs with nothing to do before E2B pauses it.
const IDLE = 10 * 60_000;
// BASH_DEFAULT and BASH_MAX bound one command; OUT is how much of each of its outputs is kept, and FILE_MAX
// how much of a file read_file returns.
const BASH_DEFAULT = 120;
const BASH_MAX = 600;
const OUT = 30_000;
const FILE_MAX = 100_000;
const HOME = "/home/user";

// The tools that run here, not on the org server.
export const TOOLS = ["bash", "read_file", "write_file"];

const tagsOf = ({ org, agent }: Agent) => ({ "context-drop-org": org, "context-drop-agent": agent });

// known remembers the sandbox this instance last used for an agent, which a listing may not show yet just
// after it is made.
const known = new Map<string, string>();
const keyOf = (who: Who) => createHash("sha256").update(`${who.key}\0${who.org}\0${who.agent}`).digest("hex");

async function find(who: Who): Promise<string[]> {
	const pages = Sandbox.list({ apiKey: who.key, query: { metadata: tagsOf(who), state: ["running", "paused"] } });
	const found: SandboxInfo[] = [];
	while (pages.hasNext) found.push(...(await pages.nextItems()));
	// The oldest is the one its files are on, should two ever have been made.
	return found.sort((a, b) => a.startedAt.getTime() - b.startedAt.getTime()).map((s) => s.sandboxId);
}

// open returns an agent's computer, running: resumed when E2B paused it, and made when it has none. alive
// is how long it must stay up for what is about to run on it. Every instance takes the oldest E2B lists
// that is still there, so all of them use the same one; the one this instance made comes after those, for
// while E2B does not list it yet. E2B goes on listing a killed sandbox for a few seconds, which connecting
// finds gone.
// The server gives an agent one message at a time, and an instance opens an agent's computer for one call
// at a time, so two are not made at once.
function open(who: Who, alive: number): Promise<Sandbox> {
	return exclusive(keyOf(who), () => opening(who, alive));
}

async function opening(who: Who, alive: number): Promise<Sandbox> {
	const opts = { apiKey: who.key, timeoutMs: IDLE + alive };
	const key = keyOf(who);
	const ids = await find(who);
	const mine = known.get(key);
	if (mine && !ids.includes(mine)) ids.push(mine);
	for (const id of ids) {
		try {
			const box = await Sandbox.connect(id, opts);
			known.set(key, id);
			return box;
		} catch (error) {
			if (!(error instanceof NotFoundError)) throw new Error(`your computer did not start: ${messageOf(error)}`);
			if (id === known.get(key)) known.delete(key);
		}
	}
	try {
		const make = { ...opts, metadata: tagsOf(who), lifecycle: { onTimeout: "pause" as const } };
		const box = await (who.template ? Sandbox.create(who.template, make) : Sandbox.create(make));
		known.set(key, box.sandboxId);
		return box;
	} catch (error) {
		throw new Error(`you have no computer: ${messageOf(error)}`);
	}
}

// kill throws an agent's computer away, files and all: every sandbox made for it in this account, and the
// one this instance made, which E2B may not list yet.
// It waits for a call opening the computer to finish, so one made meanwhile is killed too.
export function kill(who: Who): Promise<void> {
	const key = keyOf(who);
	return exclusive(key, async () => {
		const ids = new Set([known.get(key), ...(await find(who))].filter((id): id is string => Boolean(id)));
		const failed: string[] = [];
		for (const id of ids) {
			// Killing one that is already gone is not an error.
			await Sandbox.kill(id, { apiKey: who.key }).catch((error) => failed.push(`${id}: ${messageOf(error)}`));
		}
		known.delete(key);
		if (failed.length) throw new Error(`not thrown away: ${failed.join("; ")}`);
	});
}

// tail keeps the end of a stream, which is where a command says what went wrong.
function tail() {
	let text = "";
	let cut = false;
	return {
		add(chunk: string) {
			text += chunk;
			if (text.length > OUT) {
				text = text.slice(-OUT);
				cut = true;
			}
		},
		get text() {
			return text;
		},
		get cut() {
			return cut;
		},
	};
}

const ended = (s: string) => (s === "" || s.endsWith("\n") ? s : `${s}\n`);
const quote = (s: unknown) => `'${String(s).replaceAll("'", `'\\''`)}'`;

export interface Args {
	command?: string;
	cwd?: string;
	timeout_seconds?: number;
	path?: string;
	content?: string;
}

async function bash(box: Sandbox, { command, cwd }: Args, limit: number, signal?: AbortSignal): Promise<string> {
	const out = tail();
	const err = tail();
	let last = "";
	try {
		const res = await box.commands.run(command ?? "", {
			cwd: cwd || HOME,
			timeoutMs: limit * 1000,
			requestTimeoutMs: 0,
			onStdout: (d: string) => out.add(d),
			onStderr: (d: string) => err.add(d),
			signal,
		});
		last = `exit code ${res.exitCode}\n`;
	} catch (error) {
		if (error instanceof CommandExitError) last = `exit code ${error.exitCode}\n`;
		else if (error instanceof TimeoutError && !(error instanceof NotFoundError)) last = `(stopped: it ran longer than ${limit} seconds)\n`;
		else throw error;
	}
	return (
		ended(out.text) +
		(err.text ? `stderr:\n${ended(err.text)}` : "") +
		(out.cut || err.cut ? `(only the last ${OUT} characters of each output are kept)\n` : "") +
		last
	);
}

async function readFile(box: Sandbox, { path = "" }: Args, signal?: AbortSignal): Promise<string> {
	const stream = await box.files.read(path, { format: "stream", signal }).catch(async (error: unknown) => {
		if (error instanceof NotFoundError) throw new Error(`there is no file at ${path}`);
		throw error;
	});
	// One byte more than is returned says whether the file goes on; the rest is not downloaded.
	const parts: Uint8Array[] = [];
	let size = 0;
	const reader = stream.getReader();
	try {
		while (size <= FILE_MAX) {
			const { done, value } = await reader.read();
			if (done) break;
			parts.push(value);
			size += value.length;
		}
	} finally {
		await reader.cancel().catch(() => {});
	}
	const data = Buffer.concat(parts);
	if (data.length <= FILE_MAX) return data.toString("utf8");
	return `${Buffer.from(data.subarray(0, FILE_MAX)).toString("utf8")}\n(the file goes on past ${FILE_MAX} bytes; read the rest with bash)`;
}

async function writeFile(box: Sandbox, { path = "", content = "" }: Args, signal?: AbortSignal): Promise<string> {
	const dir = path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "";
	if (dir) await box.commands.run(`mkdir -p ${quote(dir)}`, { cwd: HOME, signal });
	await box.files.write(path, content, { signal });
	return `wrote ${Buffer.byteLength(content)} bytes to ${path}`;
}

// run is one call of a tool on an agent's computer. who is {org, agent, key, template}, or {error} when the
// server could not give the computer's key.
export async function run(who: Who, tool: string, args: Args | undefined, signal?: AbortSignal): Promise<string> {
	if (who.error) throw new Error(`your computer is not available: ${who.error}`);
	const a = args ?? {};
	if (tool === "bash" && !String(a.command ?? "").trim()) throw new Error("the command is empty");
	if (tool !== "bash" && !String(a.path ?? "").trim()) throw new Error("the path is empty");
	if (tool === "write_file" && typeof a.content !== "string") throw new Error("the content is missing");
	const limit = Math.min(Number(a.timeout_seconds) > 0 ? Number(a.timeout_seconds) : BASH_DEFAULT, BASH_MAX);
	const box = await open(who, tool === "bash" ? limit * 1000 : 0);
	if (tool === "bash") return bash(box, a, limit, signal);
	if (tool === "read_file") return readFile(box, a, signal);
	if (tool === "write_file") return writeFile(box, a, signal);
	throw new Error(`no tool named ${tool}`);
}
