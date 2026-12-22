// An agent's computer: a sandbox that is its alone, kept between messages. pi-durable's own read, write, edit and
// bash tools run on it, through the environment made here.
import { posix } from "node:path";
import type { Context } from "@earendil-works/chord/context";
import { type BinaryReader, err, type ExecutionEnv, ExecutionError, FileError, type FileInfo, LineScanner, ok, type Result } from "@earendil-works/pi-durable/env";
import { exclusive, messageOf } from "../util.ts";
import { e2b } from "./e2b.ts";
import { keyOf, NotFound, type Provider, type Sandbox, TimedOut, type Who } from "./types.ts";

// E2B is the only kind of sandbox for now. Another implements Provider (types.ts) and is chosen here.
let provider: Provider = e2b;

// useProvider puts another provider in E2B's place, for the worker's tests, which reach no E2B.
export const useProvider = (p: Provider) => {
	provider = p;
};

/** Use is one message's use of an agent's computer: whether the message tried to open it, and when it first
 * did, if an open succeeded. */
export interface Use {
	tried?: boolean;
	deadline?: number;
	closed?: boolean;
	since?: number;
}

// A command runs for RUN_DEFAULT seconds when the model names no timeout, and never longer than RUN_MAX.
const RUN_DEFAULT = 120;
const RUN_MAX = 600;
// READ_MAX is the largest file read whole into the worker; the model reads a larger one in parts with bash.
const READ_MAX = 32 << 20;

// The server gives an agent one message at a time, and an instance opens or kills an agent's sandbox one call at a
// time, so two are not made at once, and one made while it is being killed is killed too.
function open(who: Who, aliveMs: number, use?: Use): Promise<Sandbox> {
	// Without the key its tools fail, and tell the model why.
	if (who.error) return Promise.reject(new Error(`your computer is not available: ${who.error}`));
	return exclusive(keyOf(who), async () => {
		// It runs from when it is asked to start or resume, once it has: an open that fails ran nothing.
		const asked = Date.now();
		if (who.prepaid && (!use?.deadline || use.closed || asked >= use.deadline)) throw new Error("prepaid computer time expired");
		if (use) use.tried = true;
		const box = await provider.open(who, aliveMs, use?.deadline);
		if (use) use.since ??= who.prepaid ? Date.now() : asked;
		return box;
	});
}

// done ends a message's use of a computer the org is billed for: it pauses the sandbox, so it stops costing
// anything, and returns the whole seconds it ran for the message, from when the message first opened it to the end
// of the pause. A message that never tried to open it ran it for none. One whose opens all failed is paused all the
// same, as an open can start the sandbox and fail after, and is billed for none. A pause that fails is logged, and
// the sandbox pauses by itself once it sits idle; the org is billed only up to here.
export async function done(who: Who, use: Use): Promise<number | undefined> {
	use.closed = true;
	if (!use.tried) return 0;
	if (who.prepaid) {
		// The deadline limits opens, not settlement. Never fail an already
		// completed answer or retry its tools because accounting is unknown.
		try {
			const paused = await exclusive(keyOf(who), () => provider.pause(who));
			// No verifiable end time if E2B had already paused it. Absorb it.
			if (paused === false) return 0;
			if (use.since === undefined) return undefined;
		} catch {
			// The sandbox's own timeout still applies. Reconcile the hold.
			return undefined;
		}
	} else await exclusive(keyOf(who), () => provider.pause(who)).catch((error) =>
		process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `a computer was not paused: ${messageOf(error)}`, org: who.org })}\n`),
	);
	return use.since === undefined ? 0 : Math.max(1, Math.ceil((Date.now() - use.since) / 1000));
}

// check tries an E2B key before an agent is given a computer with it, and returns why it will not do.
export const check = (key: string): Promise<string> => provider.check(key).then(() => "", messageOf);

// kill throws an agent's computer away, when the agent is removed or loses it. With unless, the key its computer
// is on now, one that key reaches too is kept.
export const kill = (who: Who, unless?: string): Promise<void> => exclusive(keyOf(who), () => provider.kill(who, unless));

const quote = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;
// A file's text as it is, a byte-order mark included: the edit tool puts back the one it found.
const text = new TextDecoder("utf-8", { ignoreBOM: true });

// What pi-durable's read, write, edit and bash tools call of an environment. The rest of ExecutionEnv (watching,
// directory listings, temp files) nothing here uses.
type Used = "id" | "cwd" | "absolutePath" | "joinPath" | "canonicalPath" | "exists" | "fileInfo" | "readTextFile" | "writeFile" | "openBinaryReader" | "exec";

// env is an agent's computer as pi-durable's tools reach it. It is made at each use, and opens the sandbox only when
// a tool calls it, so a message that uses no tool wakes no computer. use, given, notes when the message first opened it.
export function env(who: Who, use?: Use): ExecutionEnv {
	const home = provider.home;
	const file = async <T>(path: string, context: Context, call: (box: Sandbox, signal?: AbortSignal) => Promise<T>): Promise<Result<T, FileError>> => {
		try {
			return ok(await call(await open(who, 0, use), context.abortSignal));
		} catch (error) {
			if (context.abortSignal?.aborted) return err(new FileError("aborted", "aborted", path));
			return err(new FileError(error instanceof NotFound ? "not_found" : "unknown", messageOf(error), path));
		}
	};
	const info = (path: string, context: Context) =>
		file(path, context, async (box, signal): Promise<FileInfo> => {
			const { modified, ...i } = await box.info(path, signal);
			return { ...i, mtimeMs: modified?.getTime() ?? 0 };
		});
	// whole is a file small enough to read into the worker, with its bytes.
	const whole = async (path: string, context: Context): Promise<Result<{ info: FileInfo; bytes: Uint8Array }, FileError>> => {
		const found = await info(path, context);
		if (!found.ok) return found;
		if (found.value.kind === "directory") return err(new FileError("is_directory", `${path} is a directory`, path));
		if (found.value.size > READ_MAX) return err(new FileError("invalid", `${path} is ${found.value.size} bytes; read or change part of it with bash (head, tail, sed)`, path));
		const read = await file(path, context, (box, signal) => box.read(path, signal));
		return read.ok ? ok({ info: { ...found.value, size: read.value.length }, bytes: read.value }) : read;
	};
	const used: Pick<ExecutionEnv, Used> = {
		// One agent's computer has the same files whichever instance reaches it.
		id: `sandbox:${keyOf(who)}`,
		cwd: home,
		absolutePath: async (path) => ok(posix.resolve(home, path)),
		joinPath: async (parts) => ok(posix.join(...parts)),
		// Paths are not resolved through links: the tools only use this to queue writes to one file.
		canonicalPath: async (path) => err(new FileError("not_supported", "not supported", path)),
		exists: (path, context) => file(path, context, (box, signal) => box.exists(path, signal)),
		fileInfo: info,
		readTextFile: async (path, context) => {
			const read = await whole(path, context);
			return read.ok ? ok(text.decode(read.value.bytes)) : read;
		},
		writeFile: (path, content, context) => file(path, context, (box, signal) => box.write(path, content, signal)),
		// The file is read whole, once: the read tool then takes the lines and bytes it wants from memory.
		openBinaryReader: async (path, _options, context) => {
			const read = await whole(path, context);
			if (!read.ok) return read;
			const { bytes } = read.value;
			const reader: BinaryReader = {
				info: async () => ok(read.value.info),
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
			const limit = Math.min(options?.timeout ?? RUN_DEFAULT, RUN_MAX);
			try {
				const box = await open(who, limit * 1000, use);
				const exitCode = await box.run(typeof command === "string" ? command : command.map(quote).join(" "), {
					cwd: options?.cwd || home,
					env: options?.env,
					timeoutMs: limit * 1000,
					onOutput: (chunk, stream) => options?.onOutput?.(chunk, context, { stream }),
					signal,
				});
				return ok({ exitCode });
			} catch (error) {
				if (signal?.aborted) return err(new ExecutionError("aborted", "aborted"));
				if (!(error instanceof TimedOut)) return err(new ExecutionError("unknown", messageOf(error)));
				if (options?.timeout === limit) return err(new ExecutionError("timeout", "timeout"));
				const why = options?.timeout === undefined ? `the limit when no timeout is given; give one of up to ${RUN_MAX}` : "the most a command may";
				return err(new ExecutionError("unknown", `Command stopped: it ran longer than ${limit} seconds, ${why}`));
			}
		},
	};
	return used as ExecutionEnv;
}
