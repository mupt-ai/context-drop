// One agent's conversation on pi-durable: a message is run to its end, and the transcript is read.
//
// The worker keeps nothing an agent needs. What it holds of an agent is a copy, in memory, of the log the org server
// keeps of pi-durable's writes (journal.ts), so a message may land on any instance, and an instance that dies in the
// middle of one leaves the log as far as it got: whoever takes the agent next carries on from there.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { createBashTool, createEditTool, createReadTool, createWriteTool, type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import { randomUUID } from "node:crypto";
import { createModels } from "@earendil-works/pi-ai";
import type { ImageContent, Models, TextContent } from "@earendil-works/pi-ai";
import { SUBSCRIPTION } from "./subscriptions.ts";
import { openModels, selection } from "./models.ts";
import { Steering, admission, withdrawStale, type Steer } from "./steer.ts";
import * as sandbox from "./sandbox/index.ts";
import type { CheckRequest, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { type Copy, FORMAT, drop, JournalStorage, keep, openCopy, take } from "./journal.ts";
import { logClient, serverUrl } from "./store.ts";

// What a Harness is opened with, beyond its storage and models. Retries, restarts and turns are bounded so a model that
// keeps failing, a call that keeps crashing the process, or an agent that keeps calling tools ends the run with a
// reason the sender is told, rather than going on.
const MAX_TURNS = 50;
const options = {
	identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
	settings: { retry: { maxRetries: 3 }, restartLimit: 5 },
	// One line of JSON a log reader takes as an error: pi-durable reports what it could not recover from here.
	onReport: (report: durable.Report) => {
		const { error, ...info } = report;
		process.stderr.write(`${JSON.stringify({ severity: "ERROR", message: `${report.kind}: ${messageOf(error)}`, ...info })}\n`);
	},
};

type Root = Awaited<ReturnType<durable.Harness["root"]>>;
type Settled = Awaited<ReturnType<Awaited<ReturnType<Root["submit"]>>["wait"]>>;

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
		body: JSON.stringify({ tool, args: args ?? {}, turn: req.id }),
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

function registryFor(req: TurnRequest, signal?: AbortSignal) {
	const tools = req.tools ?? [];
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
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
const computerOf = ({ computer: c, org, agent }: TurnRequest, use: sandbox.Use) => (c ? sandbox.env({ org, agent, ...c }, use) : undefined);

/** Ran is how a message ended: why the model could not answer, when it could not, the messages that joined its turn
 * (steer.ts), and for a computer the org is billed for, the seconds it ran. */
export interface Ran {
	failed: string;
	steered: string[];
	computer_seconds?: number;
}

// turn gives an agent one message and waits for the end of it.
export async function turn(req: TurnRequest, signal?: AbortSignal): Promise<Ran> {
	const use: sandbox.Use = {};
	const c = req.computer;
	try {
		const ran = await run(req, use, signal);
		return c?.metered ? { ...ran, computer_seconds: await sandbox.done({ org: req.org, agent: req.agent, ...c }, use) } : ran;
	} catch (error) {
		// Paused all the same: the server, told nothing of its time, counts the most it allowed.
		if (c?.metered) await sandbox.done({ org: req.org, agent: req.agent, ...c }, use);
		throw error;
	}
}

const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

// run gives an agent one message and waits for the end of it. It returns why the model could not answer, when it
// could not.
function run(req: TurnRequest, use: sandbox.Use, signal?: AbortSignal): Promise<Ran> {
	const key = `turn\0${keyOf(req.org, req.agent)}`;
	return exclusive(key, async () => {
		const log = logClient(req, req.sender_plan ? req.id : "");
		const copy = await openCopy(log, take(key));
		const storage = new JournalStorage(copy, log);
		const ran = await converse(req, use, signal, storage);
		// A copy whose last commit the log may not have is not used again: the next message reads the log.
		if (storage.broken && req.model.provider === SUBSCRIPTION) throw new Error("Subscription turn was not durably committed");
		if (!storage.broken) keep(key, copy);
		return ran;
	});
}

// converse runs one message on the agent's storage to its end.
async function converse(req: TurnRequest, use: sandbox.Use, signal: AbortSignal | undefined, storage: JournalStorage): Promise<Ran> {
	let steering: Steering | undefined;
	let harness: durable.Harness | undefined;
	try {
		const models = openModels(req.model, req.key);
		harness = await durable.Harness.open(storage, { ...options, models, registry: registryFor(req, signal), env: () => computerOf(req, use) }, ctx);
		if (req.sender_plan) {
			const live = await harness.inspect(ctx);
			if (live.submissions.some((item) => item.requestId !== req.id)) throw new Error("unresolved subscription input");
		}
		const model = selection(req.model);
		const root = await harness.root(ctx, { agent: { model, maxTurns: MAX_TURNS } });
		// The org may have changed its model since the conversation began.
		await root.configure({ model, maxTurns: MAX_TURNS }, ctx);
		// A may already be settled while a steer B owns the running task. Restore
		// those submissions before resume: waiting for the next poll can lose B.
		const enabled = !req.sender_plan && !!req.steer_until;
		if (!req.sender_plan) await withdrawStale(harness, root);
		const primary = req.sender_plan ? { requestId: req.id } : await admission(storage, root, req.id);
		if (!req.sender_plan) {
			const recovered = new Map<string, durable.Submission>();
			const allowed = new Set([primary.requestId]);
			for (const id of enabled ? req.steer_replay ?? [] : []) {
				const { record, requestId } = await admission(storage, root, id);
				if (!record) continue;
				const submission = await harness.submission(record.id, ctx);
				if (!submission) throw new Error("missing durable input");
				recovered.set(id, submission);
				allowed.add(requestId);
			}
			const live = await harness.inspect(ctx);
			if (live.submissions.some((item) => !item.requestId || !allowed.has(item.requestId))) throw new Error("unexpected pending input");
			if (enabled) steering = new Steering(harness, root, storage, req, recovered, (s: Steer) => inputOf(s, req.model, models));
		}
		harness.resume();
		const stop = () => root.abort(ctx).catch(() => {});
		signal?.addEventListener("abort", stop, { once: true });
		// A message from an agent or a person cannot be taken back, so a stopped run keeps it queued.
		const content = await inputOf(req, req.model, models);
		const submission = await root.submit({ type: "input", content, requestId: primary.requestId, onAbort: "keep" }, ctx);
		const settled = await submission.wait(ctx);
		if (signal?.aborted) throw new Error("stopped");
		const joined = (await steering?.finish()) ?? [];
		if (signal?.aborted) throw new Error("stopped");
		const steered = joined.map((j) => j.id);
		if (settled.status !== "done") return { failed: await failure(harness, root, settled), steered };
		const last = joined.at(-1)?.record;
		return { failed: last && last.status !== "done" ? await failure(harness, root, last) : "", steered };
	} finally {
		await steering?.stop();
		// Closing commits what pi-durable had yet to. It is not a crash: what was running is carried on with
		// by whoever takes the agent next.
		if (harness) await harness.close(ctx).catch(() => {});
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

async function transcript(root: Root, limit?: number): Promise<Line[]> {
	const page = await root.entries({}, Math.min(limit ?? 400, 2000), undefined, ctx);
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
	const key = `read\0${keyOf(req.org, req.agent)}`;
	return exclusive(key, async () => {
		const copy = await openCopy(logClient(req), take(key));
		const lines = await readOn(req, copy);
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
	const storage = new JournalStorage(await openCopy(logClient(req)));
	const models = openModels(req.model, "unused");
	const harness = await durable.Harness.open(storage, { models, registry: durable.createRegistry(), readOnly: true }, ctx);
	try {
		const root = await harness.root(ctx, { agent: { model: selection(req.model) } });
		const item = await storage.submissionByRequest(root.id, req.id, ctx);
		return { status: item?.type === "input" ? item.status : "unknown" };
	} catch (error) {
		if (error instanceof durable.ReadOnlySession) return { status: "unknown" };
		throw error;
	} finally {
		await harness.close(ctx);
	}
}

// readOn reads an agent's transcript from its copy, read-only.
async function readOn(req: ReadRequest, copy: Copy): Promise<Line[]> {
	let harness: durable.Harness | undefined;
	try {
		const models = openModels(req.model, "unused");
		harness = await durable.Harness.open(new JournalStorage(copy), { models, registry: durable.createRegistry(), readOnly: true }, ctx);
		return await transcript(await harness.root(ctx, { agent: { model: selection(req.model) } }), req.limit);
	} catch (error) {
		// An agent that has never been messaged has no conversation to show, and a read-only harness cannot start one.
		if (error instanceof durable.ReadOnlySession) return [];
		throw error;
	} finally {
		if (harness) await harness.close(ctx).catch(() => {});
	}
}

// check tries a model with one prompt, before an agent is made with it.
export async function check(req: CheckRequest): Promise<string> {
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
