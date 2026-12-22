// What a sandbox is to the worker, whoever runs it: a computer that is one agent's alone, with a shell and files,
// kept between messages. A provider (e2b.ts, the only one for now) makes, finds and throws away the sandboxes, and
// index.ts gives one to pi-durable's tools.
import { createHash } from "node:crypto";
import type { Agent, Computer } from "../types.ts";

/** Whose sandbox a call is for: the agent, and the provider's account and template it is in. */
export type Who = Agent & Computer;

/** One key per agent's sandbox in an account. */
export const keyOf = (who: Who) => createHash("sha256").update(`${who.key}\0${who.org}\0${who.agent}`).digest("hex");

export interface FileInfo {
	name: string;
	path: string;
	kind: "file" | "directory" | "symlink";
	size: number;
	modified?: Date;
}

export interface RunOptions {
	cwd?: string;
	env?: Record<string, string>;
	/** How long the command may run before it is stopped, and `run` throws TimedOut. */
	timeoutMs: number;
	onOutput?: (text: string, stream: "stdout" | "stderr") => void;
	signal?: AbortSignal;
}

/** A running sandbox. */
export interface Sandbox {
	/** A file's bytes; throws NotFound. */
	read(path: string, signal?: AbortSignal): Promise<Uint8Array>;
	/** Writes a file, making the folders it is in, and replacing what was there. */
	write(path: string, data: string | Uint8Array, signal?: AbortSignal): Promise<void>;
	exists(path: string, signal?: AbortSignal): Promise<boolean>;
	/** Throws NotFound. */
	info(path: string, signal?: AbortSignal): Promise<FileInfo>;
	/** Runs a command through the sandbox's shell to its end, and returns its exit code. */
	run(command: string, options: RunOptions): Promise<number>;
}

export interface Provider {
	/** Where an agent's files are, and where its commands run. */
	readonly home: string;
	/**
	 * An agent's sandbox, running: resumed when it was paused, and made when the agent has none. aliveMs is how long
	 * it must stay up for what is about to run on it. Any instance of the worker must get the same one.
	 */
	open(who: Who, aliveMs: number, deadline?: number): Promise<Sandbox>;
	/** Pauses an agent's sandbox, its files and memory kept, so it costs nothing until it is opened again. */
	pause(who: Who): Promise<void | boolean>;
	/**
	 * Throws an agent's sandbox away, files and all. With unless, another key the agent's computer is now on, a
	 * sandbox that key reaches too is kept: both keys are to one account, and the computer has not moved.
	 */
	kill(who: Who, unless?: string): Promise<void>;
	/** Tries a key with the account it is for; it throws when the provider will not take it. */
	check(key: string): Promise<void>;
}

export class NotFound extends Error {
	constructor(path: string) {
		super(`there is no file at ${path}`);
	}
}

export class TimedOut extends Error {}
