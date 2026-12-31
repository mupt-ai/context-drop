// What the worker does beside running a turn: fencing model calls, reads, a turn's status, and trying keys and models.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { createAssistantMessageEventStream, type AssistantMessage, type Models } from "@earendil-works/pi-ai";
import { isContextOverflow } from "@earendil-works/pi-ai/utils/overflow";
import { verifyKey } from "@mupt-ai/dari-gateway/keys";
import { DARI_ROUTER, openModels, selection } from "./models.ts";
import { drop, type JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { applied, askShorter, askWithout, canCompact, type Swap } from "./refused.ts";
import { logClient } from "./store.ts";
import { conversationIn, rawSummary, summaryDeadline, sumUpInParts } from "./summary.ts";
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

// How providers say that they refuse what they were given, when the status does not: with a 403, or in an answer that began.
const ABOUT_CONTENT = /^Google prompt blocked:|invalid[_ ]prompt|\b(?:prompt|input|content)\b[^.]{0,40}\b(?:flagged|violat)/i;

// Some providers say with a 400 that the account cannot pay. That is about no message.
const UNPAID = /credit balance|billing[\w ]* limit|current quota|insufficient[_ ](funds|balance|credit|quota)|payment required/i;

// Fence generation and compaction model calls with journal intents so crashes never double-spend. A request whose content
// the provider refuses, or that no summary can make short enough, is made again without what it refuses or the longest
// messages, which leaveOut keeps out of later ones.
export function fencedModels(models: Models, storage: JournalStorage, input: string, stopped: AbortSignal, leaveOut?: (left: Swap[], why: string) => Promise<void>): Models {
	const begin = (kind: string, phase: string, signal?: AbortSignal) => storage.beginInvocation(
		input, kind, phase, signal ? AbortSignal.any([stopped, signal]) : stopped, ctx,
	);
	let status = 0;
	const observe = (response: { status: number }) => { status = response.status; };
	const read = (message: AssistantMessage) => {
		const error = message.errorMessage ?? "";
		const refusal = REFUSALS.has(status) && !message.content.length &&
			(error.startsWith(`${status}:`) || error.startsWith(`${status} `) || /^(?:[\w.-]+ API error \(|\{"error":\{"code":)(\d+)/.exec(error)?.[1] === String(status));
		const why = message.stopReason === "error" ? STOPPED.exec(message.rawStopReason ?? "")?.[0] : undefined;
		const aboutContent = message.stopReason === "error" && ABOUT_CONTENT.test(error);
		// A provider that limits how many tokens it takes a minute can say it in words like those for a long request.
		const tooLong = status !== 429 && !message.content.length && isContextOverflow(message);
		return {
			message: why ? { ...message, errorMessage: `The provider stopped this answer: ${why.replaceAll("_", " ").toLowerCase()}` } : message,
			known: message.stopReason !== "deferred" && message.stopReason !== "aborted" && (message.stopReason !== "error" || refusal || tooLong || aboutContent || !!why),
			ok: message.stopReason !== "error",
			refused: !!why || (!tooLong && !UNPAID.test(error) && (aboutContent || (refusal && (status === 400 || status === 422)))),
			tooLong,
			limited: refusal && status === 429 && !UNPAID.test(error),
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
			const started = begin("pi.generation", "request", options?.signal).then(({ compacted }) => ({
				compacted, stream: models.streamSimple(model, context, { ...options, onResponse: observe }),
			}));
			return Object.assign(createAssistantMessageEventStream(), {
				async *[Symbol.asyncIterator]() { yield* (await started).stream; },
				async result() {
					const { stream, compacted } = await started;
					const whys = new Set<string>();
					let answer = read(await stream.result());
					const left: Swap[] = [];
					const ask = async (more: Swap[]) => {
						stopped.throwIfAborted();
						options?.signal?.throwIfAborted();
						status = 0;
						const messages = applied(applied(context.messages, left), more);
						return read(await models.streamSimple(model, { ...context, messages }, { ...options, onResponse: observe }).result());
					};
					// What is too long can be refused too, and the other way round.
					for (let looks = 0; looks < 3 && leaveOut; looks++) {
						const messages = applied(context.messages, left);
						// pi sums up older messages once for a request, if there are any.
						const shorten = answer.tooLong && (compacted || !canCompact(messages));
						if (!answer.refused && !shorten) break;
						const without = await (shorten ? askShorter : askWithout)(messages, ask);
						if (!without) break;
						whys.add((answer.message.errorMessage ?? "").slice(0, 200));
						for (const { from, to } of without.left) {
							const before = left.find((s) => s.to === from);
							if (before) before.to = to;
							else left.push({ from, to });
						}
						answer = without.answer;
					}
					const message = outcome(answer);
					// An error of another kind, such as a rate limit, says nothing about what was left out.
					if (!left.length || !answer.ok) return message;
					// One that is not kept out is refused again by the next request, and left out again.
					await leaveOut!(left, [...whys].join("; ")).catch((error) => console.error("left out", messageOf(error)));
					return message;
				},
			});
		},
		async completeSimple(model, context, options) {
			await begin("pi.compaction", "summarize", options?.signal);
			const signal = options?.signal ? AbortSignal.any([stopped, options.signal]) : stopped;
			const ask = async (request: typeof context, requestSignal = signal) => {
				requestSignal.throwIfAborted();
				status = 0;
				const response = await models.completeSimple(model, request, { ...options, signal: requestSignal, onResponse: response => { if (!requestSignal.aborted) observe(response); } });
				requestSignal.throwIfAborted();
				return read(response);
			};
			const user = context.messages.at(-1), asked = user?.role === "user" && conversationIn(textIn(user.content));
			if (!asked) return outcome(await ask(context));
			const deadline = summaryDeadline();
			const bounded = AbortSignal.any([signal, deadline.signal]);
			// A provider may ignore cancellation. Stop waiting, and ignore any late response.
			const interrupted = Promise.withResolvers<never>();
			const stop = () => interrupted.reject(bounded.reason);
			bounded.addEventListener("abort", stop, { once: true });
			try {
				bounded.throwIfAborted();
				const first = await Promise.race([ask(context, bounded), interrupted.promise]);
				// An error that is not about what was said, such as a rate limit, is pi's to handle, as is an unknown outcome.
				const elsewhere = (answer: typeof first) => !answer.known || (!answer.ok && !answer.refused && !answer.tooLong);
				if (summaryIn(first.message) || elsewhere(first)) return outcome(first);
				let failed: typeof first | undefined, answers = false;
				// A provider can refuse everything, as some do with a wrong key. That is about no message, so nothing is cut for it.
				const checked = async (answer: typeof first, requestSignal = signal) => {
					if (!answer.refused || answers) return;
					const plain = await ask({ messages: [{ role: "user", content: "Say OK", timestamp: Date.now() }] }, requestSignal);
					answers = plain.ok;
					if (!answers) failed = elsewhere(plain) ? plain : answer;
				};
				await Promise.race([checked(first, bounded), interrupted.promise]);
				const text = failed ? "" : await sumUpInParts(asked, model.contextWindow, signal, async (prompt, waits, partSignal) => {
					if (failed) return "";
					const part = await ask({ ...context, messages: [...context.messages.slice(0, -1), { ...user, content: prompt }] }, partSignal);
					if (waits && part.limited) return undefined;
					if (elsewhere(part)) failed = part;
					else await checked(part, partSignal);
					return summaryIn(part.message);
				}, deadline.signal);
				if (failed) return outcome(failed);
				storage.confirmInvocation();
				const { errorMessage: _, ...message } = first.message;
				return { ...message, stopReason: "stop", content: [{ type: "text", text }] };
			} catch (error) {
				signal.throwIfAborted();
				if (!deadline.signal.aborted) throw error;
				storage.confirmInvocation();
				return {
					role: "assistant", api: model.api, model: model.id, provider: model.provider, timestamp: Date.now(),
					content: [{ type: "text", text: rawSummary(asked.said, model.contextWindow) }], stopReason: "stop",
					usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, totalTokens: 0,
						cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } },
				};
			} finally {
				deadline.close();
				bounded.removeEventListener("abort", stop);
			}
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

const textIn = (content: string | { type: string; text?: string }[]) =>
	typeof content === "string" ? content : content.flatMap((p) => (p.type === "text" ? [p.text ?? ""] : [])).join("\n");

// What pi takes as a summary: an answer that came to its end, with text and no tool call.
const summaryIn = (message: AssistantMessage) =>
	message.stopReason === "stop" && !message.content.some((p) => p.type === "toolCall") ? textIn(message.content).trim() : "";

export function read(req: ReadRequest): Promise<Line[]> {
	// Every read asks the server for the log as its own reader, so readers of one everyone is in share the copy.
	const reader = req.own ? "" : `${req.reader ?? ""}\0${req.reader_since ?? ""}\0${req.reader_source ?? ""}`;
	const key = `read\0${keyOf(req.org, req.agent)}\0${reader}\0${req.scope ?? ""}`;
	return exclusive(key, async () => {
		const copy = await openCopy(logClient(req), take(key));
		const lines = await transcript(copy.memory, req);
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
