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
	/** What the computer is found by. */
	id?: string;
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

/** Whose message it is: kept with it in the log, and never shown to the model. */
export type By = {
	person?: string;
	since?: string;
	sender?: string;
	/** The chat it was sent in, or answers. */
	to?: string;
};

export interface TurnRequest extends Agent, Server {
	scope: string;
	sender_plan?: boolean;
	id: string;
	text: string;
	images?: Image[];
	by?: By;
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
	/** Give only this reader's part of a log that holds everyone's, and mark it so. */
	own?: By;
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
	own?: boolean;
}
