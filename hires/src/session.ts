// Session adapters: tools, model invocation fencing, attachments, reads, and key checks.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { createBashTool, createEditTool, createReadTool, createWriteTool, type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import { createAssistantMessageEventStream, type AssistantMessage, type ImageContent, type Models, type TextContent } from "@earendil-works/pi-ai";
import { verifyKey } from "@mupt-ai/dari-gateway/keys";
import { DARI_ROUTER, openModels, selection } from "./models.ts";
import { drop, JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { logClient, postServer } from "./store.ts";
import type { CheckRequest, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";

type Settled = durable.SettledSubmissionRecord;

export async function failure(harness: durable.Harness | undefined, settled: Exclude<Settled, { status: "done" }>): Promise<string> {
	const live = await harness?.snapshot(durable.LiveDoc, durable.ROOT_CONVERSATION_ID, ctx).catch(() => undefined);
	const detail = live?.runFailure?.detail ?? settled.detail;
	const why = typeof detail === "string" ? detail : detail === undefined ? "" : JSON.stringify(detail);
	return why ? `${settled.reason}: ${why}` : settled.reason;
}

const COMPUTER_TOOLS = { bash: createBashTool(), read: createReadTool(), write: createWriteTool(), edit: createEditTool() };
const onComputer = (name: string): name is keyof typeof COMPUTER_TOOLS => name in COMPUTER_TOOLS;

async function callTool(req: TurnRequest, tool: string, args: Record<string, unknown>, signal: AbortSignal) {
	const { res, raw } = await postServer(req, "tool", { tool, args: args ?? {}, turn: req.id, scope: req.scope }, signal);
	let data: { text?: string; error?: { message?: string } } = {};
	try { data = JSON.parse(raw); } catch {}
	if (!res.ok) throw new Error(data.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text" as const, text: data.text ?? "" }] };
}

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
	registry.install(durable.defineExtension({
		name: "agent",
		tasks: [FinishAtBoundary],
		hooks: [durable.hook(durable.GenerationTask, { afterTools })],
		sections: [durable.section("preamble", () => req.system ?? "", { tag: false })],
		tools: tools.filter((t) => !onComputer(t.name)).map((t) => durable.defineTool({
			name: t.name,
			description: t.description,
			parameters: t.schema ?? { type: "object" },
			...(t.safe ? { replay: "safe" } : {}),
			execute: (params) => callTool(req, t.name, params as Record<string, unknown>, signal),
		})),
	}));
	if (req.computer) {
		registry.install(durable.defineExtension({ name: "computer", tools: tools.map((t) => t.name).filter(onComputer).map((n) => COMPUTER_TOOLS[n]) }));
	}
	return registry;
}

export const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

const REFUSALS = new Set([400, 401, 402, 403, 404, 413, 422, 429]);

// Fence generation and compaction model calls with journal intents so crashes never double-spend.
export function fencedModels(models: Models, storage: JournalStorage, input: string, stopped: AbortSignal): Models {
	const begin = (kind: string, phase: string, signal?: AbortSignal) => storage.beginInvocation(
		input, kind, phase, signal ? AbortSignal.any([stopped, signal]) : stopped, ctx,
	);
	let status = 0;
	const observe = (response: { status: number }) => { status = response.status; };
	const outcome = (message: AssistantMessage) => {
		const error = message.errorMessage ?? "";
		const refusal = REFUSALS.has(status) && !message.content.length &&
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

const IMAGE_CAP = { maxWidth: 2000, maxHeight: 2000, maxBytes: 1.5 * 1024 * 1024 };
let processor: Promise<ImageProcessor> | undefined;

export async function inputOf(req: Pick<TurnRequest, "text" | "images">, use: TurnRequest["model"], models: Models): Promise<string | (TextContent | ImageContent)[]> {
	if (!req.images?.length) return req.text;
	const limits = imageLimits(models.getModel(use.provider, use.model));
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
type Message = { role: string; timestamp?: number; content?: string | Part[]; stopReason?: string; errorMessage?: string; toolCallId?: string; isError?: boolean };
const partText = (content?: string | Part[]) =>
	typeof content === "string" ? content : (content ?? []).filter((p) => p.type === "text").map((p) => p.text ?? "").join("\n");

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

export function read(req: ReadRequest): Promise<Line[]> {
	const key = `read\0${keyOf(req.org, req.agent)}\0${req.reader ?? ""}\0${req.reader_since ?? ""}\0${req.reader_source ?? ""}\0${req.scope ?? ""}`;
	return exclusive(key, async () => {
		const copy = await openCopy(logClient(req), take(key));
		const lines = await transcript(copy.memory, req.limit);
		keep(key, copy);
		return lines;
	});
}

export async function turnStatus(req: ReadRequest & { id: string }) {
	const copy = await openCopy(logClient(req, req.scope ? req.id : ""));
	if (copy.invocation) return { status: "uncertain" };
	const item = await copy.memory.submissionByRequest(durable.ROOT_CONVERSATION_ID, req.id, ctx);
	return { status: item?.type === "input" ? item.status : "unknown" };
}

/** Catalog/auth probe for the vault; never follow redirects with a saved key. */
export async function checkSavedKey({ model, key }: CheckRequest, request: typeof fetch = fetch) {
	const baseUrl = model.base_url || (model.provider === "dari" ? DARI_ROUTER : "");
	const result = await verifyKey(model.provider, key, {
		...(baseUrl ? { endpoint: { baseUrl } } : {}),
		fetch: (input, init) => request(input, { ...init, redirect: "error" }),
	});
	return result.ok ? { checked: result.checked } : { failed: "The provider did not accept that API key.", checked: false };
}

export async function check(req: CheckRequest): Promise<string> {
	if (!req.model.model && req.model.provider === "vercel-ai-gateway") {
		const result = await checkSavedKey(req);
		return result.failed ?? (result.checked ? "" : "Could not verify the Vercel AI Gateway key. Try again.");
	}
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
		} catch {}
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

export function forget(org: string, agent: string) {
	drop(`turn\0${keyOf(org, agent)}`);
	drop(`read\0${keyOf(org, agent)}`);
}
