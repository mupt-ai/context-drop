// One agent’s execution lifecycle. Submit input and deliver pushes; pi-durable owns the model/tool loop.
//
// The worker keeps nothing an agent needs. What it holds of an agent is a copy, in memory, of the log the org server
// keeps of pi-durable's writes (journal.ts), so a message may land on any instance, and an instance that dies in the
// middle of one leaves the log as far as it got: whoever takes the agent next carries on from there.
import { checkSavedKey } from "./credential-keys.ts";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { createBashTool, createEditTool, createReadTool, createWriteTool, type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import { randomUUID } from "node:crypto";
import type { WebSocket } from "ws";
import { createAssistantMessageEventStream, createModels } from "@earendil-works/pi-ai";
import type { AssistantMessage, ImageContent, Models, TextContent } from "@earendil-works/pi-ai";
import { SUBSCRIPTION } from "./subscriptions.ts";
import { openModels, selection } from "./models.ts";
import { setTimeout as sleep } from "node:timers/promises";
import * as sandbox from "./sandbox/index.ts";
import type { CheckRequest, Image, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { FORMAT, drop, JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { logClient, serverUrl, writtenIn } from "./store.ts";

// What a Harness is opened with, beyond its storage and models. Retries, restarts and turns are bounded so a model that
// keeps failing, a call that keeps crashing the process, or an agent that keeps calling tools ends the run with a
// reason the sender is told, rather than going on.
const rootId = durable.ROOT_CONVERSATION_ID;
const MAX_TURNS = 50;
const options = {
	identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
	settings: { retry: { maxRetries: 3 }, restartLimit: 5, afterFailedRun: "withdraw" as const, steeringMode: "all" as const },
	// One line of JSON a log reader takes as an error: pi-durable reports what it could not recover from here.
	onReport: (report: durable.Report) => {
		const { error, ...info } = report;
		process.stderr.write(`${JSON.stringify({ severity: "ERROR", message: `${report.kind}: ${messageOf(error)}`, ...info })}\n`);
	},
};

type Root = durable.Conversation;
type Settled = durable.SettledSubmissionRecord;

// failure says why a run ended without an answer.
async function failure(harness: durable.Harness, root: Root, settled: Exclude<Settled, { status: "done" }>): Promise<string> {
	const live = await harness.snapshot(durable.LiveDoc, root.id, ctx).catch(() => undefined);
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
async function callTool(req: TurnRequest, tool: string, args: Record<string, unknown>, signal?: AbortSignal) {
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
const FinishAtBoundary = durable.defineTask<null, { phase: "finish" }, { terminate: true }>({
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

function registryFor(req: TurnRequest, signal?: AbortSignal, afterTools?: () => Promise<{ tasks: readonly durable.HookTask[] } | undefined>) {
	const tools = req.tools ?? [];
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
			tasks: [FinishAtBoundary],
			hooks: afterTools ? [durable.hook(durable.GenerationTask, { afterTools })] : [],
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
function computerOf(req: TurnRequest) {
	const c = req.computer;
	return c && { ...c, org: req.org, agent: req.scope ? `${req.agent}/scope/${req.scope}` : req.agent };
}

/** Ran is how a message ended: why the model could not answer, when it could not, the messages that joined its turn
 *, and for a computer the org is billed for, the seconds it ran. */
export interface Ran {
	failed: string;
	steered: string[];
	computer_seconds?: number;
}

// turn gives an agent one message and waits for the end of it.
export async function turn(req: TurnRequest, signal?: AbortSignal, push?: PushInputs): Promise<Ran> {
	const use: sandbox.Use = {};
	const c = computerOf(req);
	try {
		const ran = await run(req, use, signal, push);
		return c?.metered ? { ...ran, computer_seconds: await sandbox.done(c, use) } : ran;
	} catch (error) {
		// Paused all the same: the server, told nothing of its time, counts the most it allowed.
		if (c?.metered) await sandbox.done(c, use);
		throw error;
	}
}

const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

// run gives an agent one message and waits for the end of it. It returns why the model could not answer, when it
// could not.
function run(req: TurnRequest, use: sandbox.Use, signal?: AbortSignal, push?: PushInputs): Promise<Ran> {
	const key = `turn\0${keyOf(req.org, req.agent)}`;
	return exclusive(key, async () => {
		const log = logClient(req, req.scope || req.sender_plan ? req.id : "");
		const cache = req.scope ? `${key}\0${req.scope}` : key;
		const copy = await openCopy(log, take(cache));
		// Inspect before opening the harness: its scheduler can recover a task
		// without another submission. Never recover into a possibly paid call.
		if (req.scope) {
			if (copy.invocation) throw new UncertainInvocation();
			const recovered = await recoverReceipt(copy.memory, req.id, req.steer_replay ?? []);
			if (recovered) {
				keep(cache, copy);
				return recovered;
			}
		}
		const storage = new JournalStorage(copy, log);
		let ran: Ran;
		try {
			ran = await converse(req, use, signal, storage, push);
		} catch (error) {
			if (storage.unresolvedInvocation) throw new UncertainInvocation();
			throw error;
		}
		if (storage.unresolvedInvocation) throw new UncertainInvocation();
		// A copy whose last commit the log may not have is not used again: the next message reads the log.
		if (storage.broken) throw new Error("Subscription turn was not durably committed");
		if (!storage.broken) keep(cache, copy);
		return ran;
	});
}

// Recover only a terminal receipt, using committed data and without opening
// a harness, initializing provider models, or installing tools.
async function recoverReceipt(storage: durable.Storage, id: string, offers: string[]): Promise<Ran | undefined> {
	const { record: primary } = await admission(storage, id);
	if (primary?.type !== "input" || primary.status === "queued" || primary.status === "placed") return;
	for (const status of ["queued", "placed"] as const) {
		if ((await storage.scanSubmissions({ conversationId: rootId, status }, 1, undefined, ctx)).items.length) return;
	}
	for (const status of ["pending", "running", "waiting", "sleeping", "completing"] as const) {
		if ((await storage.scanTasks({ conversationId: rootId, background: false, status }, 1, undefined, ctx)).items.length) return;
	}
	const steered: string[] = [];
	let last = primary;
	for (const offer of offers) {
		const { record } = await admission(storage, offer);
		if (record?.type !== "input" || !record.entry || record.status === "placed") continue;
		steered.push(offer);
		last = record;
	}
	const result = primary.status === "done" ? last : primary;
	return { failed: result.status === "done" ? "" : result.reason, steered };
}

// Both built-in pi model tasks enter here, including compaction. SDK-internal
// network retries remain inside one invocation; Context Drop never re-enters
// it from an unresolved checkpoint. No model text enters the intent record.
function fencedModels(models: Models, storage: JournalStorage, input: string, stopped?: AbortSignal): Models {
	const begin = (kind: string, phase: string, signal?: AbortSignal) => storage.beginInvocation(
		input, kind, phase, stopped && signal ? AbortSignal.any([stopped, signal]) : stopped ?? signal, ctx,
	);
	const outcome = (message: AssistantMessage) => {
		// Keep transport losses and ambiguous upstream errors parked. An
		// explicit rejection (including context overflow before compaction) is
		// a known outcome; SDK-internal retries have already happened here.
		const refusal = /^(400|401|402|403|404|413|422|429)\b/.test(message.errorMessage ?? "");
		if (message.stopReason === "deferred" || message.stopReason === "aborted" || (message.stopReason === "error" && !refusal)) throw new UncertainInvocation();
		storage.confirmInvocation();
		return message;
	};
	const guarded: Pick<Models, "streamSimple" | "completeSimple"> = {
		streamSimple(model, context, options) {
			const started = begin("pi.generation", "request", options?.signal).then(() => models.streamSimple(model, context, options));
			return Object.assign(createAssistantMessageEventStream(), {
				async *[Symbol.asyncIterator]() { yield* await started; },
				async result() { return outcome(await (await started).result()); },
			});
		},
		async completeSimple(model, context, options) {
			await begin("pi.compaction", "summarize", options?.signal);
			return outcome(await models.completeSimple(model, context, options));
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

// converse runs one message on the agent's storage to its end.
async function converse(req: TurnRequest, use: sandbox.Use, signal: AbortSignal | undefined, storage: JournalStorage, push?: PushInputs): Promise<Ran> {
	const providers = openModels(req.model, req.key);
	const models = req.scope ? fencedModels(providers, storage, req.id, signal) : providers;
	let receiving: Promise<void> | undefined;
	let handedOff = false;
	const afterTools = async () => {
		// Only wait for already received messages, including any next frame
		// that registered while the prior durable submit was committing.
		for (let batch = receiving; batch; batch = receiving) {
			await batch;
			if (batch === receiving) break;
		}
		if (push?.handoff) {
			handedOff = true;
			return { tasks: [durable.hookTask(FinishAtBoundary, null)] };
		}
		return undefined;
	};
	const harness = await durable.Harness.open(storage, { ...options, models, registry: registryFor(req, signal, push || (req.steer_until && !req.sender_plan) ? afterTools : undefined), env: () => { const computer = computerOf(req); return computer ? sandbox.env(computer, use) : undefined; } }, ctx);
	try {
		const agent = { model: selection(req.model), maxTurns: MAX_TURNS };
		const turn = await authorize(req, harness, storage);
		const root = await harness.root(ctx, { agent });
		await root.configure(agent, ctx);
		const input = (s: Pick<TurnRequest, "text" | "images">) => inputOf(s, req.model, models);
		const content = await input(req);
		signal?.throwIfAborted();
		const controller = new AbortController();
		signal?.addEventListener("abort", () => {
			// A transport loss is not a user cancellation. The next lease
			// reopens the journal, including any outstanding tool round.
			if (push) void harness.close(ctx).catch(() => {});
			else void root.abort(ctx).catch(() => {});
		}, { once: true, signal: controller.signal });
		// submit resumes scheduling. A replayed primary may already be done
		// while a follow-up is still active, so wait for the whole conversation.
		let primary: durable.Submission;
		let stream: Promise<void> | undefined;
		try {
			const submitted = root.submit({ type: "input", content, requestId: turn.requestId, whenBusy: "steer", onAbort: "keep" }, ctx);
			stream = receive(req, root, storage, turn, input, controller.signal, submitted, (batch) => { receiving = batch; }, push);
			primary = await submitted;
			await root.waitForIdle(ctx);
		} finally {
			controller.abort();
			await stream;
		}
		signal?.throwIfAborted();
		const steered: string[] = [];
		const settled = await primary.wait(ctx);
		let last = settled;
		for (const [id, job] of turn.joined) {
			const record = await storage.submission(id, ctx);
			if (!record || record.status === "queued" || record.status === "placed") throw new Error("unsettled submission");
			if (record.entry === undefined) continue;
			steered.push(job);
			last = record;
		}
		const result = settled.status === "done" ? last : settled;
		return { failed: handedOff ? "paused at a tool boundary to handle an input in another context" : result.status === "done" ? "" : await failure(harness, root, result), steered };
	} finally {
		await harness.close(ctx);
	}
}

/** A message the server hands a running turn. */
export interface Steer {
	id: string;
	text: string;
	images?: Image[];
}

// Buffer pushes until the journal is opened. After that, each incoming frame
// registers its durable admission synchronously with the tool-round hook.
export class PushInputs {
	handoff = false;
	private readonly buffered: Steer[] = [];
	private deliver?: (messages: Steer[]) => void;

	offer(message: Steer) {
		if (this.deliver) this.deliver([message]);
		else this.buffered.push(message);
	}

	subscribe(deliver: (messages: Steer[]) => void) {
		this.deliver = deliver;
		deliver(this.buffered.splice(0));
		return () => { this.deliver = undefined; };
	}
}

/** Drive one authenticated worker connection. Only pi-durable runs jobs; the
 * server supplies saved inputs, credentials, and durable ownership checks. */
export function runConnection(socket: WebSocket) {
	const stopped = new AbortController();
	let claim: string | undefined;
	let active: { request: TurnRequest; pushes: PushInputs } | undefined;
	let identity: Pick<TurnRequest, "org" | "agent" | "token"> | undefined;
	const reject = () => socket.close(1008, "invalid input lifecycle frame");
	const send = (frame: object) => { if (!stopped.signal.aborted) socket.send(JSON.stringify(frame)); };
	socket.on("close", () => stopped.abort());
	socket.on("error", () => socket.terminate());
	socket.on("message", (raw, binary) => {
		if (binary) return reject();
		try {
			const frame = JSON.parse(raw.toString());
			switch (frame.type) {
				case "available":
					if (active || claim || typeof frame.id !== "string" || !frame.id) return reject();
					claim = frame.id;
					send({ type: "claim", id: claim });
					return;
				case "skip":
					if (active || !claim || claim !== frame.id) return reject();
					claim = undefined;
					return;
				case "run": {
					const request = frame.input as TurnRequest;
					if (active || !claim || request.id !== claim || !request.scope || !request.org || !request.agent || !request.api || !request.token || !request.key || !request.model || !request.text) return reject();
					if (identity && (identity.org !== request.org || identity.agent !== request.agent || identity.token !== request.token)) return reject();
					identity ??= { org: request.org, agent: request.agent, token: request.token };
					const pushes = new PushInputs();
					active = { request, pushes };
					claim = undefined;
					void turn(request, stopped.signal, pushes).then(
						(result) => {
							active = undefined;
							send({ type: "receipt", id: request.id, status: 200, result });
						},
						(error) => {
							active = undefined;
							send({ type: "receipt", id: request.id, status: error instanceof UncertainInvocation ? 423 : writtenIn(error) ? 409 : 500 });
						},
					);
					return;
				}
				case "offer":
					// A late frame raced a receipt. Leave it durable in the
					// inbox; the next claim will see it without duplication.
					if (!active || active.request.id !== frame.turn) return;
					if (active.request.scope !== frame.scope || !frame.input?.id || !frame.input?.text) return reject();
					active.pushes.offer(frame.input as Steer);
					return;
				case "handoff":
					if (active && active.request.id === frame.id) active.pushes.handoff = true;
					return;
				default: return reject();
			}
		} catch {
			reject();
		}
	});
}

// A request ID names one submission for good, and a submission withdrawn before the model saw it keeps its ID. So
// one message is submitted under its ID, or, once that was withdrawn, under the next after it: a message taken in
// before a restart is found again rather than given to the model twice, and one taken back is given again.
// Withdrawals form a contiguous prefix. Exponential search followed by bisection
// finds its end in logarithmic reads, without a retry ceiling or a linear scan.
export async function admission(storage: Pick<JournalStorage, "submissionByRequest">, id: string) {
	const key = (n: number) => (n === 0 ? id : `${id}~${n}`);
	let low = 0;
	let high: number | undefined;
	let probe = 0;
	for (;;) {
		const i: number = high === undefined ? probe : low + Math.floor((high - low) / 2);
		const record = await storage.submissionByRequest(rootId, key(i), ctx);
		if (record?.status === "unanswered" && record.entry === undefined) {
			low = i + 1;
			probe = Math.min(Number.MAX_SAFE_INTEGER, low * 2 - 1);
			if (!Number.isSafeInteger(low)) throw new Error("request ID space exhausted");
		} else if (low === i) {
			return { requestId: key(i), record };
		} else {
			high = i;
		}
	}
}

// One index serves both the pre-resume fence and the ordered receipt. Only
// IDs the server still authorizes may be recovered, even if already settled.
interface Admission {
	requestId: string;
	joined: Map<durable.SubmissionId, string>;
	until: number;
}

async function authorize(req: TurnRequest, harness: durable.Harness, storage: JournalStorage): Promise<Admission> {
	let { submissions } = await harness.inspect(ctx);
	const joined = new Map<durable.SubmissionId, string>();
	if (req.sender_plan) {
		// No suffixes, withdrawals or replay across payer boundaries.
		if (submissions.some((s) => s.requestId !== req.id)) throw new Error("unresolved subscription input");
		return { requestId: req.id, joined, until: 0 };
	}

	// Older workers could leave unseen inputs behind an idle failed run.
	// New runs withdraw these atomically (afterFailedRun).
	const queued = submissions.filter((s) => s.status === "queued" && s.conversationId === rootId);
	if (queued.length && (await harness.snapshot(durable.LiveDoc, rootId, ctx))?.run === undefined) {
		for (const s of queued) await harness.abortSubmission(s.id, ctx, rootId);
		submissions = (await harness.inspect(ctx)).submissions;
	}
	const { requestId } = await admission(storage, req.id);
	const until = req.steer_until ?? 0;
	for (const id of (req.scope || until) ? req.steer_replay ?? [] : []) {
		const { record } = await admission(storage, id);
		if (record) joined.set(record.id, id);
	}
	if (submissions.some((s) => s.requestId !== requestId && !joined.has(s.id))) throw new Error("unexpected pending input");
	return { requestId, joined, until };
}

// One authenticated subscription per active turn, re-opened only after a disconnect.
// Each connection catches up from the server's durable queue. The resume cursor is
// the set of IDs already submitted to pi-durable, not merely read from the socket.
export async function receive(
	req: TurnRequest, root: durable.Conversation, storage: JournalStorage, { joined, until }: Admission,
	input: (s: Steer) => Promise<durable.UserInput>, stopped: AbortSignal,
	started: Promise<unknown>, track: (batch: Promise<void>) => void, push?: PushInputs,
) {
	const remaining = until - Date.now();
	if (stopped.aborted || (!push && remaining <= 0)) return;
	const signal = push ? stopped : AbortSignal.any([stopped, AbortSignal.timeout(remaining)]);
	const closed = () => signal.aborted || (!push && Date.now() >= until);
	const have = new Set(joined.values());
	let pending = Promise.resolve();
	let failed = false;
	const admit = (messages: Steer[]) => {
		if (!messages.length) return pending;
		pending = pending.then(async () => {
			await started;
			for (const s of messages) {
				if (failed || closed()) return;
				if (have.has(s.id)) continue;
				const content = await input(s);
				const { requestId } = await admission(storage, s.id);
				if (closed()) return;
				const submission = await root.submit({ type: "input", content, requestId, whenBusy: "steer", whenIdle: "reject" }, ctx);
				joined.set(submission.id, s.id);
				have.add(s.id);
			}
		}).catch((error) => {
			failed = true;
			if (!signal.aborted && !(error instanceof durable.ConversationIdle)) {
				process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `steering stopped: ${messageOf(error)}`, org: req.org, agent: req.agent })}\n`);
			}
		});
		track(pending);
		return pending;
	};
	if (push) {
		const stop = push.subscribe(admit);
		if (!signal.aborted) await new Promise<void>((resolve) => signal.addEventListener("abort", () => resolve(), { once: true }));
		stop();
		await pending;
		return;
	}
	// Compatibility with the old unary worker API while installations migrate.
	let retry = 100;
	try {
		while (!signal.aborted) {
			try {
				const res = await fetch(`${serverUrl(req)}/steer/stream`, {
					method: "POST",
					headers: { Authorization: `Bearer ${req.token}`, "Content-Type": "application/json" },
					body: JSON.stringify({ turn: req.id, have: [...have] }),
					signal,
				});
				if (!res.ok || !res.body) {
					await res.body?.cancel();
					if ([400, 401, 403, 404, 405].includes(res.status)) return;
				} else {
					let rest = "";
					for await (const chunk of res.body.pipeThrough(new TextDecoderStream())) {
						rest += chunk;
						const lines = rest.split("\n");
						rest = lines.pop()!;
						const messages = lines.flatMap((line) => JSON.parse(line) as Steer[]);
						if (!messages.length) continue;
						retry = 100;
						await admit(messages);
						if (failed) return;
					}
				}
			} catch {
				// A broken connection is re-opened; there is nothing to wait for on a healthy one.
			}
			await sleep(retry, undefined, { signal });
			retry = Math.min(2_000, retry * 2);
		}
	} catch (error) {
		if (!signal.aborted) throw error;
	}
}

// IMAGE_CAP bounds each image a message gives the model, whatever more the model would take: it is kept in the
// conversation, and its log, and is sent again with later requests as the rest of the conversation is.
const IMAGE_CAP = { maxWidth: 2000, maxHeight: 2000, maxBytes: 1.5 * 1024 * 1024 };

let processor: Promise<ImageProcessor> | undefined;

// inputOf is a message as the model is given it: its text, and the images it came with, each decoded and fitted to
// the model's limits and IMAGE_CAP. One that can't be is left out, and the model is told. A model without image input
// is shown a placeholder for each, by pi-durable, so a vision model the agent changes to sees them.
async function inputOf(req: Pick<TurnRequest, "text" | "images">, use: TurnRequest["model"], models: Models): Promise<string | (TextContent | ImageContent)[]> {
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
	const key = `read\0${keyOf(req.org, req.agent)}\0${req.reader ?? ""}\0${req.reader_since ?? ""}\0${req.reader_source ?? ""}`;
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
		return settled.status === "done" ? "" : await failure(harness, root, settled);
	} finally {
		await harness.close(ctx).catch(() => {});
	}
}

// forget drops what this instance holds of an agent, once it is removed.
export function forget(org: string, agent: string) {
	drop(`turn\0${keyOf(org, agent)}`);
	drop(`read\0${keyOf(org, agent)}`);
}
