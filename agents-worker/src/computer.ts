// An agent's computer: an E2B sandbox that is its alone, kept between messages. pi-durable's own read, write, edit and
// bash tools run on it, through the environment made here.
//
// The worker keeps no record of which sandbox is whose. Each is made with the org and the agent in its
// metadata and found by them again, so any instance reaches it, and E2B pauses it when it sits idle (its
// files and memory kept) and resumes it when it is connected to.
import { createHash } from "node:crypto";
import { posix } from "node:path";
import type { Context } from "@earendil-works/chord/context";
import { type BinaryReader, err, type ExecutionEnv, ExecutionError, FileError, type FileInfo, LineScanner, ok, type Result } from "@earendil-works/pi-durable/env";
import { CommandExitError, NotFoundError, Sandbox, type SandboxInfo, TimeoutError } from "e2b";
import type { Agent, Computer } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";

/** Which computer a call is for: the agent, and the E2B account and template it is in. */
export type Who = Agent & Computer;

// IDLE is how long a computer runs with nothing to do before E2B pauses it.
const IDLE = 10 * 60_000;
// A command runs for BASH_DEFAULT seconds when the model names no timeout, and never longer than BASH_MAX.
const BASH_DEFAULT = 120;
const BASH_MAX = 600;
// READ_MAX is the largest file read whole into the worker; the model reads a larger one in parts with bash.
const READ_MAX = 32 << 20;
const HOME = "/home/user";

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
	// Without the key its tools fail, and tell the model why.
	if (who.error) return Promise.reject(new Error(`your computer is not available: ${who.error}`));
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

const quote = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;

// What pi-durable's read, write, edit and bash tools call of an environment. The rest of ExecutionEnv (watching,
// directory listings, temp files) nothing here uses.
type Used = "id" | "cwd" | "absolutePath" | "joinPath" | "canonicalPath" | "exists" | "fileInfo" | "readTextFile" | "writeFile" | "openBinaryReader" | "exec";

// env is an agent's computer as pi-durable's tools reach it. It is made at each use, and connects to the sandbox
// only when a tool calls it, so a message that uses no tool wakes no computer.
export function env(who: Who): ExecutionEnv {
	// A failure of a file call: aborted, missing, or whatever E2B said.
	const failed = (error: unknown, path: string, context: Context) =>
		err<never, FileError>(
			context.abortSignal?.aborted
				? new FileError("aborted", "aborted", path)
				: error instanceof NotFoundError
					? new FileError("not_found", `there is no file at ${path}`, path)
					: new FileError("unknown", messageOf(error), path),
		);
	const file = async <T>(path: string, context: Context, call: (box: Sandbox, signal?: AbortSignal) => Promise<T>): Promise<Result<T, FileError>> => {
		try {
			return ok(await call(await open(who, 0), context.abortSignal));
		} catch (error) {
			return failed(error, path, context);
		}
	};
	const info = (path: string, context: Context) =>
		file(path, context, async (box, signal): Promise<FileInfo> => {
			const i = await box.files.getInfo(path, { signal });
			const kind = i.symlinkTarget ? "symlink" : i.type === "dir" ? "directory" : "file";
			return { name: i.name, path: i.path, kind, size: i.size, mtimeMs: i.modifiedTime?.getTime() ?? 0 };
		});
	// readable is a file small enough to read whole into the worker.
	const readable = async (path: string, context: Context): Promise<Result<FileInfo, FileError>> => {
		const found = await info(path, context);
		if (!found.ok) return found;
		if (found.value.kind === "directory") return err(new FileError("is_directory", `${path} is a directory`, path));
		if (found.value.size > READ_MAX) return err(new FileError("invalid", `${path} is ${found.value.size} bytes; read or change part of it with bash (head, tail, sed)`, path));
		return found;
	};
	const used: Pick<ExecutionEnv, Used> = {
		// One agent's computer has the same files whichever instance reaches it.
		id: `e2b:${keyOf(who)}`,
		cwd: HOME,
		absolutePath: async (path) => ok(posix.resolve(HOME, path)),
		joinPath: async (parts) => ok(posix.join(...parts)),
		// Paths are not resolved through links: the tools only use this to queue writes to one file.
		canonicalPath: async (path) => err(new FileError("not_supported", "not supported", path)),
		exists: (path, context) => file(path, context, (box, signal) => box.files.exists(path, { signal })),
		fileInfo: info,
		readTextFile: async (path, context) => {
			const found = await readable(path, context);
			return found.ok ? file(path, context, (box, signal) => box.files.read(path, { signal })) : found;
		},
		// E2B makes the folders a new file is in.
		writeFile: (path, content, context) =>
			file(path, context, async (box, signal) => {
				await box.files.write(path, typeof content === "string" ? content : new Blob([content as BlobPart]), { signal });
			}),
		// The file is read whole, once: the read tool then takes the lines and bytes it wants from memory.
		openBinaryReader: async (path, _options, context) => {
			const found = await readable(path, context);
			if (!found.ok) return found;
			const read = await file(path, context, (box, signal) => box.files.read(path, { format: "bytes", signal }));
			if (!read.ok) return read;
			const bytes = read.value;
			const reader: BinaryReader = {
				info: async () => ok({ ...found.value, size: bytes.length }),
				read: async (offset, length) => ok(bytes.subarray(offset, offset + length)),
				scanLines: async ({ startLine, endLine }) => {
					const scan = new LineScanner(startLine, endLine);
					scan.push(bytes);
					return ok(scan.finish());
				},
				close: async () => {},
			};
			return ok(reader);
		},
		exec: async (command, options, context) => {
			const signal = context.abortSignal;
			const limit = Math.min(options?.timeout ?? BASH_DEFAULT, BASH_MAX);
			const line = typeof command === "string" ? command : command.map(quote).join(" ");
			try {
				const box = await open(who, limit * 1000);
				const res = await box.commands.run(line, {
					cwd: options?.cwd || HOME,
					envs: options?.env,
					timeoutMs: limit * 1000,
					requestTimeoutMs: 0,
					onStdout: (text) => options?.onOutput?.(text, context, { stream: "stdout" }),
					onStderr: (text) => options?.onOutput?.(text, context, { stream: "stderr" }),
					signal,
				});
				return ok({ exitCode: res.exitCode });
			} catch (error) {
				if (error instanceof CommandExitError) return ok({ exitCode: error.exitCode });
				if (signal?.aborted) return err(new ExecutionError("aborted", "aborted"));
				// A sandbox that is gone is also a timeout to E2B; only a command that ran out of time is one here.
				if (error instanceof TimeoutError && !(error instanceof NotFoundError)) {
					if (options?.timeout === limit) return err(new ExecutionError("timeout", "timeout"));
					const why = options?.timeout === undefined ? `the limit when no timeout is given; give one of up to ${BASH_MAX}` : "the most a command may";
					return err(new ExecutionError("unknown", `Command stopped: it ran longer than ${limit} seconds, ${why}`));
				}
				return err(new ExecutionError("unknown", messageOf(error)));
			}
		},
	};
	return used as ExecutionEnv;
}
