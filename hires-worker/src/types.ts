// What the org server sends the worker (internal/hires/worker.go has the other side).
import type { Schema } from "@earendil-works/pi-schema";

/** The model an agent thinks with. */
export interface Model {
	provider: string;
	model: string;
	base_url?: string;
}

/** A tool as the server describes it: JSON Schema parameters, and whether a cut-off call may run again. */
export interface ToolSpec {
	name: string;
	description: string;
	schema?: Schema;
	safe?: boolean;
}

/** The E2B account an agent's own computer is in, or why the server has no key for it. */
export interface Computer {
	github?: { repos: string[]; token: string }[];
	key?: string;
	template?: string;
	error?: string;
	/** Set when the server pays for the computer and bills the org for its time: it is paused at the end of each
	 * message, and the seconds it ran are sent back. */
	metered?: boolean;
	prepaid?: boolean;
}

/** Which agent a call is about. */
export interface Agent {
	org: string;
	agent: string;
}

/** How the worker reaches the org server as an agent. */
export interface Server {
	api: string;
	org: string;
	token: string;
}

/** An image a message came with: base64 bytes, and their type as the server read it from them. */
export interface Image {
	data: string;
	mime_type: string;
	name?: string;
}

export interface TurnRequest extends Agent, Server {
	sender_plan?: boolean;
	id: string;
	text: string;
	images?: Image[];
	model: Model;
	key: string;
	system?: string;
	tools?: ToolSpec[];
	computer?: Computer;
	/** Set when other messages may join the turn while it runs, until then (Unix milliseconds): see steer.ts. */
	steer_until?: number;
	/** Previously offered IDs still authorized to resume with this turn. */
	steer_replay?: string[];
}

export interface ReadRequest extends Agent, Server {
	model: Model;
	limit?: number;
}

export interface CheckRequest {
	model: Model;
	key: string;
}

/** A line of a transcript, as `context-drop read` shows it. */
export interface Line {
	role: "user" | "assistant" | "tool" | "error" | "compacted";
	text?: string;
	time?: string;
	name?: string;
	input?: string;
	result?: string;
	failed?: boolean;
}
