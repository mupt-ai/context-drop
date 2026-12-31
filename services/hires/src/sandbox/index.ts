// Per-agent sandbox ExecutionEnv adapter for pi-durable's read/write/edit/bash tools.
import { posix } from "node:path";
import type { Context } from "@earendil-works/chord/context";
import { type BinaryReader, err, type ExecutionEnv, ExecutionError, FileError, type FileInfo, LineScanner, ok, type Result } from "@earendil-works/pi-durable/env";
import { exclusive, messageOf } from "../util.ts";
import { prepare } from "./setup.ts";
import { keyOf, NotFound, type Provider, type Sandbox, TimedOut, type Who } from "./types.ts";

// Only the process entrypoint may install a provider; never fall back to the host.
let provider: Provider | undefined;
export function useProvider(p?: Provider) { provider = p; }

function configured(): Provider {
	if (!provider) throw new Error("no sandbox provider configured");
	return provider;
}

export interface Use { tried?: boolean; since?: number }

const RUN_DEFAULT = 120;
const RUN_MAX = 600;
const READ_MAX = 32 << 20;

function open(who: Who, aliveMs: number, use?: Use): Promise<Sandbox> {
	if (who.error) return Promise.reject(new Error(`your computer is not available: ${who.error}`));
	return exclusive(keyOf(who), async () => {
		const asked = Date.now();
		if (use) use.tried = true;
		const box = await configured().open(who, aliveMs);
		if (use) use.since ??= asked;
		if (who.setup) await prepare(box, who.setup);
		return box;
	});
}

// Pause a metered sandbox after a turn and return billed whole seconds (0 if open never succeeded).
export async function done(who: Who, use: Use): Promise<number> {
	if (!use.tried) return 0;
	await exclusive(keyOf(who), () => configured().pause(who)).catch((error) =>
		process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `a computer was not paused: ${messageOf(error)}`, org: who.org })}\n`),
	);
	return use.since === undefined ? 0 : Math.max(1, Math.ceil((Date.now() - use.since) / 1000));
}

export const check = (key: string) => Promise.resolve().then(() => configured().check(key)).then(() => "", messageOf);
export const kill = (who: Who, unless?: string): Promise<void> => exclusive(keyOf(who), () => configured().kill(who, unless));

const quote = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;
const text = new TextDecoder("utf-8", { ignoreBOM: true });

type Used = "id" | "cwd" | "absolutePath" | "joinPath" | "canonicalPath" | "exists" | "fileInfo" | "readTextFile" | "writeFile" | "openBinaryReader" | "exec";

export function env(who: Who, use?: Use): ExecutionEnv {
	const home = provider?.home ?? "/";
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
	const whole = async (path: string, context: Context): Promise<Result<{ info: FileInfo; bytes: Uint8Array }, FileError>> => {
		const found = await info(path, context);
		if (!found.ok) return found;
		if (found.value.kind === "directory") return err(new FileError("is_directory", `${path} is a directory`, path));
		if (found.value.size > READ_MAX) return err(new FileError("invalid", `${path} is ${found.value.size} bytes; read or change part of it with bash (head, tail, sed)`, path));
		const read = await file(path, context, (box, signal) => box.read(path, signal));
		return read.ok ? ok({ info: { ...found.value, size: read.value.length }, bytes: read.value }) : read;
	};
	const used: Pick<ExecutionEnv, Used> = {
		id: `sandbox:${keyOf(who)}`,
		cwd: home,
		absolutePath: async (path) => ok(posix.resolve(home, path)),
		joinPath: async (parts) => ok(posix.join(...parts)),
		canonicalPath: async (path) => err(new FileError("not_supported", "not supported", path)),
		exists: (path, context) => file(path, context, (box, signal) => box.exists(path, signal)),
		fileInfo: info,
		readTextFile: async (path, context) => {
			const read = await whole(path, context);
			return read.ok ? ok(text.decode(read.value.bytes)) : read;
		},
		writeFile: (path, content, context) => file(path, context, (box, signal) => box.write(path, content, signal)),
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
