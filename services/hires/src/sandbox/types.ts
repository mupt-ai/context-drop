// Sandbox provider contract for per-agent computers.
import { createHash } from "node:crypto";
import type { Agent, Computer } from "../types.ts";

export type Who = Agent & Computer;

export const keyOf = (who: Who) => createHash("sha256").update(`${who.key}\0${who.org}\0${who.agent}`).digest("hex");

/** A script to run on the computer before it is used, with any secrets it needs. */
export interface Setup {
	script: string;
	env?: Record<string, string>;
}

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
	timeoutMs: number;
	onOutput?: (text: string, stream: "stdout" | "stderr") => void;
	signal?: AbortSignal;
}

export interface Sandbox {
	read(path: string, signal?: AbortSignal): Promise<Uint8Array>;
	write(path: string, data: string | Uint8Array, signal?: AbortSignal): Promise<void>;
	exists(path: string, signal?: AbortSignal): Promise<boolean>;
	info(path: string, signal?: AbortSignal): Promise<FileInfo>;
	run(command: string, options: RunOptions): Promise<number>;
}

export interface Provider {
	readonly home: string;
	open(who: Who, aliveMs: number): Promise<Sandbox>;
	pause(who: Who): Promise<void>;
	kill(who: Who, unless?: string): Promise<void>;
	check(key: string): Promise<void>;
}

export class NotFound extends Error {
	constructor(path: string) { super(`there is no file at ${path}`); }
}

export class TimedOut extends Error {}
