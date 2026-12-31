// What the worker does beside running a turn: fencing model calls, reads, a turn's status, and trying keys and models.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { createAssistantMessageEventStream, type AssistantMessage, type Models } from "@earendil-works/pi-ai";
import { isContextOverflow } from "@earendil-works/pi-ai/utils/overflow";
import { verifyKey } from "@mupt-ai/dari-gateway/keys";
import { DARI_ROUTER, openModels, selection } from "./models.ts";
import { drop, type JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { askWithout, type Swap } from "./refused.ts";
import { logClient } from "./store.ts";
import { transcript } from "./transcript.ts";
import type { CheckRequest, Line, ReadRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";

type Settled = durable.SettledSubmissionRecord;

export async function failure(harness: durable.Harness | undefined, settled: Exclude<Settled, { status: "done" }>): Promise<string> {
	const live = await harness?.snapshot(durable.LiveDoc, durable.ROOT_CONVERSATION_ID, ctx).catch(() => undefined);
	const detail = live?.runFailure?.detail ?? settled.detail;
	const why = typeof detail === "string" ? detail : detail === undefined ? "" : JSON.stringify(detail);
	return why ? `${settled.reason}: ${why}` : settled.reason;
}

export const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

const REFUSALS = new Set([400, 401, 402, 403, 404, 413, 422, 429]);

// The reasons providers give for ending an answer over its content.
const STOPPED = /content_filter|refusal|sensitive|safety|blocklist|prohibited_content|spii|recitation|model_armor/i;

// Fence generation and compaction model calls with journal intents so crashes never double-spend. A request whose content
// the provider refuses is made again without what it refuses, which leaveOut keeps out of later ones.
export function fencedModels(models: Models, storage: JournalStorage, input: string, stopped: AbortSignal, leaveOut?: (left: Swap[], why: string) => Promise<void>): Models {
	const begin = (kind: string, phase: string, signal?: AbortSignal) => storage.beginInvocation(
		input, kind, phase, signal ? AbortSignal.any([stopped, signal]) : stopped, ctx,
	);
	let status = 0;
	const observe = (response: { status: number }) => { status = response.status; };
	const read = (message: AssistantMessage) => {
		const error = message.errorMessage ?? "";
		const refusal = REFUSALS.has(status) && !message.content.length &&
			(error.startsWith(`${status}:`) || error.startsWith(`${status} `) || /^[\w.-]+ API error \((\d+)\):/.exec(error)?.[1] === String(status));
		const why = message.stopReason === "error" ? STOPPED.exec(message.rawStopReason ?? "")?.[0] : undefined;
		return {
			message: why ? { ...message, errorMessage: `The provider stopped this answer: ${why.replaceAll("_", " ").toLowerCase()}` } : message,
			known: message.stopReason !== "deferred" && message.stopReason !== "aborted" && (message.stopReason !== "error" || refusal || !!why),
			refused: !!why || (refusal && (status === 400 || status === 422) && !isContextOverflow(message)),
		};
	};
	const outcome = ({ message, known }: ReturnType<typeof read>) => {
		if (!known) throw new UncertainInvocation();
		storage.confirmInvocation();
		return message;
	};
	const guarded: Pick<Models, "streamSimple" | "completeSimple"> = {
		streamSimple(model, context, options) {
			status = 0;
			const started = begin("pi.generation", "request", options?.signal).then(() => models.streamSimple(model, context, { ...options, onResponse: observe }));
			return Object.assign(createAssistantMessageEventStream(), {
				async *[Symbol.asyncIterator]() { yield* await started; },
				async result() {
					const first = read(await (await started).result());
					if (!first.refused || !leaveOut) return outcome(first);
					const why = (first.message.errorMessage ?? "").slice(0, 200);
					const without = await askWithout(context.messages, why, async (messages) => {
						stopped.throwIfAborted();
						options?.signal?.throwIfAborted();
						status = 0;
						return read(await models.streamSimple(model, { ...context, messages }, { ...options, onResponse: observe }).result());
					});
					if (!without) return outcome(first);
					const message = outcome(without.answer);
					// An error of another kind, such as a rate limit, says nothing about what was left out.
					if (message.stopReason === "error") return message;
					// One that is not kept out is refused again by the next request, and left out again.
					await leaveOut(without.left, why).catch((error) => console.error("left out", messageOf(error)));
					return message;
				},
			});
		},
		async completeSimple(model, context, options) {
			status = 0;
			await begin("pi.compaction", "summarize", options?.signal);
			return outcome(read(await models.completeSimple(model, context, { ...options, onResponse: observe })));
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

export function read(req: ReadRequest): Promise<Line[]> {
	// Every read asks the server for the log as its own reader, so readers of one everyone is in share the copy.
	const reader = req.own ? "" : `${req.reader ?? ""}\0${req.reader_since ?? ""}\0${req.reader_source ?? ""}`;
	const key = `read\0${keyOf(req.org, req.agent)}\0${reader}\0${req.scope ?? ""}`;
	return exclusive(key, async () => {
		const copy = await openCopy(logClient(req), take(key));
		const lines = await transcript(copy.memory, req.limit, req.own);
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

/** Asks the model one short question, to find a wrong key, model or endpoint. */
export async function check(req: CheckRequest): Promise<string> {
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
