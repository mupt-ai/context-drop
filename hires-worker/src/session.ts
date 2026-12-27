// Session adapters: scoped tools, models, attachments and access to persisted sessions.
import { checkSavedKey } from "./credential-keys.ts";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { createBashTool, createEditTool, createReadTool, createWriteTool, type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import { randomUUID } from "node:crypto";
import { createAssistantMessageEventStream, createModels } from "@earendil-works/pi-ai";
import type { AssistantMessage, ImageContent, Models, TextContent } from "@earendil-works/pi-ai";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import type { CheckRequest, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { FORMAT, drop, JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { logClient, serverUrl } from "./store.ts";

type Settled = durable.SettledSubmissionRecord;

// failure says why a run ended without an answer.
export async function failure(harness: durable.Harness | undefined, settled: Exclude<Settled, { status: "done" }>): Promise<string> {
	const live = await harness?.snapshot(durable.LiveDoc, durable.ROOT_CONVERSATION_ID, ctx).catch(() => undefined);
	const detail = live?.runFailure?.detail ?? settled.detail;
	const why = typeof detail === "string" ? detail : detail === undefined ? "" : JSON.stringify(detail);
	return why ? `${settled.reason}: ${why}` : settled.reason;
}

// The tools that run on the agent's own computer are pi-durable's own, by the names the server lets them by.
const COMPUTER_TOOLS = { bash: createBashTool(), read: createReadTool(), write: createWriteTool(), edit: createEditTool() };
const onComputer = (name: string): name is keyof typeof COMPUTER_TOOLS => name in COMPUTER_TOOLS;

// callTool is one call of one of the org's tools, made to the org server as this agent, which checks it against what
// the agent was given and runs it. It names the message it is made for, so a call that outlives that message's turn
// (one still in flight when the server gave up on it) is refused rather than taken for the next message's.
async function callTool(req: TurnRequest, tool: string, args: Record<string, unknown>, signal: AbortSignal) {
	const res = await fetch(`${serverUrl(req)}/tool`, {
		method: "POST",
		headers: { Authorization: `Bearer ${req.token}`, "Content-Type": "application/json" },
		body: JSON.stringify({ tool, args: args ?? {}, turn: req.id, scope: req.scope }),
		signal,
	});
	const raw = await res.text();
	let data: { text?: string; error?: { message?: string } } = {};
	try {
		data = JSON.parse(raw);
	} catch {}
	if (!res.ok) throw new Error(data.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text" as const, text: data.text ?? "" }] };
}

// pi-durable owns this decision and commits it at the end of the current
// round. In particular, no new model request is started with the old payer.
export const FinishAtBoundary = durable.defineTask<null, { phase: "finish" }, { terminate: true }>({
	name: "context-drop/handoff",
	version: 1,
	initial: () => ({ phase: "finish" }),
	phases: {
		finish: async (_task, runtime, context) => {
			await runtime.commit(() => ({ status: "terminal", outcome: { status: "completed", result: { terminate: true } } }), context);
		},
	},
	abort: async (_task, runtime, context) => {
		await runtime.commit(() => ({ status: "terminal", outcome: { status: "aborted" } }), context);
	},
});

export function registryFor(req: TurnRequest, signal: AbortSignal, afterTools: () => Promise<{ tasks: readonly durable.HookTask[] } | undefined>) {
	const tools = req.tools ?? [];
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
			tasks: [FinishAtBoundary],
			hooks: [durable.hook(durable.GenerationTask, { afterTools })],
			// Its own text, not a coding agent's: it replaces any default preamble.
			sections: [durable.section("preamble", () => req.system ?? "", { tag: false })],
			tools: tools
				.filter((t) => !onComputer(t.name))
				.map((t) =>
					durable.defineTool({
						name: t.name,
						description: t.description,
						parameters: t.schema ?? { type: "object" },
						// Reading changes nothing, so a read cut off by a restart runs again. Anything else is never run
						// twice: one cut off comes back to the model as interrupted, and the model decides.
						...(t.safe ? { replay: "safe" } : {}),
						execute: (params) => callTool(req, t.name, params as Record<string, unknown>, signal),
					}),
				),
		}),
	);
	if (req.computer) {
		const names = tools.map((t) => t.name).filter(onComputer);
		registry.install(durable.defineExtension({ name: "computer", tools: names.map((n) => COMPUTER_TOOLS[n]) }));
	}
	return registry;
}

// computerOf is the agent's computer as pi-durable's tools reach it, for an agent that has one.
export function computerOf(req: TurnRequest) {
	const c = req.computer;
	return c && { ...c, org: req.org, agent: `${req.agent}/scope/${req.scope}` };
}

export const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

// Both built-in pi model tasks enter here, including compaction. SDK-internal
// network retries remain inside one invocation; Context Drop never re-enters
// it from an unresolved checkpoint. No model text enters the intent record.
export function fencedModels(models: Models, storage: JournalStorage, input: string, stopped: AbortSignal): Models {
	const begin = (kind: string, phase: string, signal?: AbortSignal) => storage.beginInvocation(
		input, kind, phase, signal ? AbortSignal.any([stopped, signal]) : stopped, ctx,
	);
	// The response hook can also see SDK-internal retries. Require a matching
	// terminal error, not a status from an earlier attempt or text alone.
	let status = 0;
	const observe = (response: { status: number }) => { status = response.status; };
	const outcome = (message: AssistantMessage) => {
		// Keep transport losses and ambiguous upstream errors parked. An
		// explicit rejection (including context overflow before compaction) is
		// a known outcome; SDK-internal retries have already happened here.
		const error = message.errorMessage ?? "";
		const refusal = [400, 401, 402, 403, 404, 413, 422, 429].includes(status) && !message.content.length &&
			(error.startsWith(`${status}:`) || error.startsWith(`${status} `) || /^[\w.-]+ API error \((\d+)\):/.exec(error)?.[1] === String(status));
		if (message.stopReason === "deferred" || message.stopReason === "aborted" || (message.stopReason === "error" && !refusal)) throw new UncertainInvocation();
		storage.confirmInvocation();
		return message;
	};
	const guarded: Pick<Models, "streamSimple" | "completeSimple"> = {
		streamSimple(model, context, options) {
			status = 0;
			const started = begin("pi.generation", "request", options?.signal).then(() => models.streamSimple(model, context, { ...options, onResponse: observe }));
			return Object.assign(createAssistantMessageEventStream(), {
				async *[Symbol.asyncIterator]() { yield* await started; },
				async result() { return outcome(await (await started).result()); },
			});
		},
		async completeSimple(model, context, options) {
			status = 0;
			await begin("pi.compaction", "summarize", options?.signal);
			return outcome(await models.completeSimple(model, context, { ...options, onResponse: observe }));
		},
	};
	return new Proxy(models, {
		get(target, method) {
			if (method === "streamSimple" || method === "completeSimple") return guarded[method];
			const original: unknown = Reflect.get(target, method, target);
			return typeof original === "function" ? original.bind(target) : original;
		},
	});
}

// IMAGE_CAP bounds each image a message gives the model, whatever more the model would take: it is kept in the
// conversation, and its log, and is sent again with later requests as the rest of the conversation is.
const IMAGE_CAP = { maxWidth: 2000, maxHeight: 2000, maxBytes: 1.5 * 1024 * 1024 };

let processor: Promise<ImageProcessor> | undefined;

// inputOf is a message as the model is given it: its text, and the images it came with, each decoded and fitted to
// the model's limits and IMAGE_CAP. One that can't be is left out, and the model is told. A model without image input
// is shown a placeholder for each, by pi-durable, so a vision model the agent changes to sees them.
export async function inputOf(req: Pick<TurnRequest, "text" | "images">, use: TurnRequest["model"], models: Models): Promise<string | (TextContent | ImageContent)[]> {
	if (!req.images?.length) return req.text;
	const model = models.getModel(use.provider, use.model);
	const limits = imageLimits(model);
	const capped = {
		maxWidth: Math.min(limits.maxWidth, IMAGE_CAP.maxWidth),
		maxHeight: Math.min(limits.maxHeight, IMAGE_CAP.maxHeight),
		maxBytes: Math.min(limits.maxBytes, IMAGE_CAP.maxBytes),
	};
	const given: (TextContent | ImageContent)[] = [
		{ type: "text", text: req.text },
		...req.images.map((i): ImageContent => ({ type: "image", data: i.data, mimeType: i.mime_type })),
	];
	let images: ImageProcessor;
	try {
		images = await (processor ??= createNodePhotonImages());
	} catch (err) {
		processor = undefined;
		return `${req.text}\n\n[The images it came with could not be prepared: ${messageOf(err)}]`;
	}
	const fitted = await fitImages(given, capped, images);
	if (fitted.kind === "unchanged") return given;
	return fitted.notes.length ? [...fitted.content, { type: "text", text: fitted.notes.join("\n") }] : fitted.content;
}

type Part = { type: string; text?: string; id?: string; name?: string; arguments?: unknown };
const partText = (content: string | Part[] | undefined) =>
	typeof content === "string"
		? content
		: (content ?? [])
				.filter((p) => p.type === "text")
				.map((p) => p.text ?? "")
				.join("\n");

// transcript turns a conversation's entries into what `context-drop read` shows.
// What a message of an entry looks like, as far as a transcript reads it.
interface Message {
	role: string;
	timestamp?: number;
	content?: string | Part[];
	stopReason?: string;
	errorMessage?: string;
	toolCallId?: string;
	isError?: boolean;
}

async function transcript(storage: durable.Storage, limit?: number): Promise<Line[]> {
	const conversationId = durable.ROOT_CONVERSATION_ID;
	if (!(await storage.conversation(conversationId, ctx))) return [];
	const page = await storage.scanEntries({ conversationId }, Math.min(limit ?? 400, 2000), undefined, ctx);
	const out: Line[] = [];
	const calls = new Map<string | undefined, Line>();
	for (const e of [...page.items].reverse()) {
		if (e.kind === "pi.reset" || e.kind === "pi.compaction") out.push({ role: "compacted", text: "" });
		for (const m of (e.model ?? []) as Message[]) {
			const time = m.timestamp ? new Date(m.timestamp).toISOString() : undefined;
			if (m.role === "user") out.push({ role: "user", text: partText(m.content), time });
			if (m.role === "assistant") {
				const said = partText(m.content);
				if (said) out.push({ role: "assistant", text: said, time });
				else if (m.stopReason === "error" && m.errorMessage) out.push({ role: "error", text: m.errorMessage, time });
				for (const part of Array.isArray(m.content) ? m.content : []) {
					if (part.type !== "toolCall") continue;
					const tool: Line = { role: "tool", name: part.name, input: JSON.stringify(part.arguments ?? {}), time };
					calls.set(part.id, tool);
					out.push(tool);
				}
			}
			if (m.role === "toolResult") {
				const tool = calls.get(m.toolCallId);
				if (tool) Object.assign(tool, { result: partText(m.content).slice(0, 400), failed: m.isError === true });
			}
		}
	}
	return out;
}

// read returns an agent's latest entries, in the middle of a message too. It reads a copy of the log kept apart from
// the one messages run on, and changes neither the copy nor the log.
export function read(req: ReadRequest): Promise<Line[]> {
	const key = `read\0${keyOf(req.org, req.agent)}\0${req.reader ?? ""}\0${req.reader_since ?? ""}\0${req.reader_source ?? ""}\0${req.scope ?? ""}`;
	return exclusive(key, async () => {
		const copy = await openCopy(logClient(req), take(key));
		const lines = await transcript(copy.memory, req.limit);
		keep(key, copy);
		return lines;
	});
}

// Once the server has abandoned a previous request, fence its last possible
// in-flight write at the next log sequence. A competing write wins with 409;
// the server must retry from a fresh copy. Never open a payer or install tools.
export async function retireTurn(req: ReadRequest & { id: string; next: string }) {
	if (req.next === req.id) throw new Error("cannot retire the current request");
	const log = logClient(req, req.next, req.id);
	const copy = await openCopy(log);
	const fence = { seq: copy.at.seq + 1, id: randomUUID() };
	await log.commit({ ...fence, data: JSON.stringify({ format: FORMAT, batches: [] }) });
	copy.at = fence;
	const storage = new JournalStorage(copy, log);
	const harness = await durable.Harness.open(storage, { models: createModels(), registry: durable.createRegistry() }, ctx);
	try {
		const live = await harness.inspect(ctx);
		if (live.submissions.some((s) => s.requestId !== req.id)) throw new Error("unexpected pending input");
		for (const item of live.submissions) {
			if (item.status === "queued") await harness.abortSubmission(item.id, ctx);
		}
		if (live.tasks.length || live.submissions.some((s) => s.status === "placed")) {
			await (await harness.root(ctx)).abort(ctx, { background: true });
		}
		const after = await harness.inspect(ctx);
		if (after.tasks.length || after.submissions.length) throw new Error("previous request still active");
	} finally {
		await harness.close(ctx);
	}
	if (storage.broken) throw new Error("unconfirmed retirement");
	return { status: "retired" };
}

// Recover a lost acknowledgement without resuming work or opening a payer's account.
export async function turnStatus(req: ReadRequest & { id: string }) {
	const copy = await openCopy(logClient(req, req.scope ? req.id : ""));
	if (copy.invocation) return { status: "uncertain" };
	const item = await copy.memory.submissionByRequest(durable.ROOT_CONVERSATION_ID, req.id, ctx);
	return { status: item?.type === "input" ? item.status : "unknown" };
}

// check tries a model with one prompt, before an agent is made with it.
export async function check(req: CheckRequest): Promise<string> {
	if (!req.model.model && req.model.provider === "vercel-ai-gateway") {
		const result = await checkSavedKey(req);
		return result.failed ?? (result.checked ? "" : "Could not verify the Vercel AI Gateway key. Try again.");
	}
	// These providers have no default model. Validate a reusable key without
	// picking an arbitrary model or following a redirect with its credentials.
	if (!req.model.model && (req.model.provider === "custom" || req.model.provider === "openrouter")) {
		const custom = req.model.provider === "custom";
		const url = custom ? `${req.model.base_url}/models` : "https://openrouter.ai/api/v1/key";
		try {
			const res = await fetch(url, { headers: { Authorization: `Bearer ${req.key}` }, redirect: "error", signal: AbortSignal.timeout(15000) });
			if (!res.ok) {
				await res.body?.cancel();
				return `Key check failed (${res.status})`;
			}
			const { data } = (await res.json()) as { data?: unknown };
			if (custom ? Array.isArray(data) : data && typeof data === "object" && !Array.isArray(data)) return "";
		} catch {
			// Refused redirects, network failures and malformed responses are failed
			// checks. Never return upstream bodies or exception details with a key.
		}
		return "Could not verify the key. Check the endpoint and try again.";
	}
	const models = openModels(req.model, req.key);
	const harness = await durable.Harness.open(new durable.MemoryStorage(), { models, registry: durable.createRegistry() }, ctx);
	try {
		const root = await harness.root(ctx, { agent: { model: selection(req.model), instructions: "Reply with the single word OK." } });
		const settled = await (await root.submit({ type: "input", content: "Say OK" }, ctx)).wait(ctx);
		return settled.status === "done" ? "" : await failure(harness, settled);
	} finally {
		await harness.close(ctx).catch(() => {});
	}
}

// forget drops what this instance holds of an agent, once it is removed.
export function forget(org: string, agent: string) {
	drop(`turn\0${keyOf(org, agent)}`);
	drop(`read\0${keyOf(org, agent)}`);
}
