// Worker protocol types shared with services/server/hires/worker.go.
import type { Schema } from "@earendil-works/pi-schema";

import type { Setup } from "./sandbox/types.ts";

export interface Model {
	provider: string;
	model: string;
	base_url?: string;
}

export interface ToolSpec {
	name: string;
	description: string;
	schema?: Schema;
	safe?: boolean;
}

export interface Computer {
	key?: string;
	template?: string;
	error?: string;
	metered?: boolean;
	setup?: Setup[];
}

export interface Agent {
	org: string;
	agent: string;
}

export interface Server {
	api: string;
	org: string;
	token: string;
}

export interface Image {
	data: string;
	mime_type: string;
	name?: string;
}

export interface TurnRequest extends Agent, Server {
	scope: string;
	sender_plan?: boolean;
	id: string;
	text: string;
	images?: Image[];
	model: Model;
	key: string;
	system?: string;
	tools?: ToolSpec[];
	computer?: Computer;
	replay?: string[];
}

export interface ReadRequest extends Agent, Server {
	scope?: string;
	reader?: string;
	reader_source?: string;
	reader_since?: string;
	console_only?: boolean;
	model: Model;
	limit?: number;
}

export interface CheckRequest {
	model: Model;
	key: string;
}

/** A line of a transcript, as `cdrop read` shows it. */
export interface Line {
	role: "user" | "assistant" | "tool" | "error" | "compacted";
	text?: string;
	time?: string;
	name?: string;
	input?: string;
	result?: string;
	failed?: boolean;
}
