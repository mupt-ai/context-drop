// One agent's conversation on pi-durable: a message is run to its end, and the transcript is read.
//
// The worker keeps nothing an agent needs. What it holds of an agent is a copy of the log the org server keeps, so a
// message may land on any instance, and an instance that dies in the middle of one leaves the log as far as it
// got: whoever takes the agent next carries on from there. The log is pi-durable's own writes, the copy in memory
// (journal.ts); an agent whose log began in SQLite statements keeps those, and a SQLite file as its copy (store.ts).
import { createHash } from "node:crypto";
import { mkdirSync, rmSync } from "node:fs";
import { join } from "node:path";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { Storage } from "@earendil-works/pi-durable";
import { SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { fitImages } from "@earendil-works/pi-durable/images/fit";
import { createNodePhotonImages } from "@earendil-works/pi-durable/images/node";
import { createBashTool, createEditTool, createReadTool, createWriteTool, type ImageProcessor, imageLimits } from "@earendil-works/pi-durable/tools";
import type { ImageContent, Models, TextContent } from "@earendil-works/pi-ai";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import type { CheckRequest, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { drop, JournalStorage, keep, LEGACY, openCopy, take } from "./journal.ts";
import { logClient, logged, openStore, removeFiles, serverUrl, unlogged } from "./store.ts";

export const DATA_DIR = process.env.AGENTS_WORKER_DIR ?? "/tmp/agents-worker";

const dirOf = (org: string, agent: string) => {
	const dir = join(DATA_DIR, createHash("sha256").update(`${org}\0${agent}`).digest("hex").slice(0, 32));
	mkdirSync(dir, { recursive: true, mode: 0o700 });
	return dir;
};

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

/** Ran is how a message ended: why the model could not answer, when it could not, and for a computer the org is
 * billed for, the seconds it ran. */
export interface Ran {
	failed: string;
	computer_seconds?: number;
}

// turn gives an agent one message and waits for the end of it.
export async function turn(req: TurnRequest, signal?: AbortSignal): Promise<Ran> {
	const use: sandbox.Use = {};
	const c = req.computer;
	try {
		const failed = await run(req, use, signal);
		return c?.metered ? { failed, computer_seconds: await sandbox.done({ org: req.org, agent: req.agent, ...c }, use) } : { failed };
	} catch (error) {
		// Paused all the same: the server, told nothing of its time, counts the most it allowed.
		if (c?.metered) await sandbox.done({ org: req.org, agent: req.agent, ...c }, use);
		throw error;
	}
}

// Agents whose log is SQLite statements, as this instance found: their next message, or read, goes straight to the
// SQLite copy, without asking for the log's first page to see.
const legacy = new Set<string>();
const keyOf = (org: string, agent: string) => `${org}\0${agent}`;

// run gives an agent one message and waits for the end of it. It returns why the model could not answer, when it
// could not.
function run(req: TurnRequest, use: sandbox.Use, signal?: AbortSignal): Promise<string> {
	const key = keyOf(req.org, req.agent);
	return exclusive(key, async () => {
		const log = logClient(req);
		if (!legacy.has(key)) {
			const copy = await openCopy(log, take(`turn\0${key}`));
			if (copy !== LEGACY) {
				const storage = new JournalStorage(copy, log);
				const failed = await converse(req, use, signal, async () => storage);
				// A copy whose last commit the log may not have is not used again: the next message reads the log.
				if (!storage.broken) keep(`turn\0${key}`, copy);
				return failed;
			}
			legacy.add(key);
		}
		const file = join(dirOf(req.org, req.agent), "turn.sqlite");
		const store = await openStore(file, log);
		const wrapped = logged(store.db, store.at, log);
		try {
			return await converse(req, use, signal, () => SqliteStorage.open(wrapped.storage), () => wrapped.storage.close());
		} finally {
			if (wrapped.state.broken) removeFiles(file);
		}
	});
}

// converse runs one message on the agent's storage, which storage opens, to its end. unopened closes what storage
// was to open, when no harness was opened on it.
async function converse(req: TurnRequest, use: sandbox.Use, signal: AbortSignal | undefined, storage: () => Promise<Storage>, unopened?: () => Promise<void>): Promise<string> {
	let harness: durable.Harness | undefined;
	try {
		const models = openModels(req.model, req.key);
		harness = await durable.Harness.open(await storage(), { ...options, models, registry: registryFor(req, signal), env: () => computerOf(req, use) }, ctx);
		const model = selection(req.model);
		const root = await harness.root(ctx, { agent: { model, maxTurns: MAX_TURNS } });
		// The org may have changed its model since the conversation began.
		await root.configure({ model, maxTurns: MAX_TURNS }, ctx);
		// Carry on with whatever the last instance left unfinished.
		harness.resume();
		const stop = () => root.abort(ctx).catch(() => {});
		signal?.addEventListener("abort", stop, { once: true });
		// A message from an agent or a person cannot be taken back, so a stopped run keeps it queued.
		const content = await inputOf(req, models);
		const submission = await root.submit({ type: "input", content, requestId: req.id, onAbort: "keep" }, ctx);
		const settled = await submission.wait(ctx);
		if (signal?.aborted) throw new Error("stopped");
		return settled.status === "done" ? "" : await failure(harness, root, settled);
	} finally {
		// Closing commits what pi-durable had yet to. It is not a crash: what was running is carried on with
		// by whoever takes the agent next.
		if (harness) await harness.close(ctx).catch(() => {});
		else await unopened?.().catch(() => {});
	}
}

// IMAGE_CAP bounds each image a message gives the model, whatever more the model would take: it is kept in the
// conversation, and its log, and is sent again with later requests as the rest of the conversation is.
const IMAGE_CAP = { maxWidth: 2000, maxHeight: 2000, maxBytes: 1.5 * 1024 * 1024 };

let processor: Promise<ImageProcessor> | undefined;

// inputOf is a message as the model is given it: its text, and the images it came with, each decoded and fitted to
// the model's limits and IMAGE_CAP. One that can't be is left out, and the model is told. A model without image input
// is shown a placeholder for each, by pi-durable, so a vision model the agent changes to sees them.
async function inputOf(req: TurnRequest, models: Models): Promise<string | (TextContent | ImageContent)[]> {
	if (!req.images?.length) return req.text;
	const model = models.getModel(req.model.provider, req.model.model);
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
	const key = keyOf(req.org, req.agent);
	return exclusive(`read\0${key}`, async () => {
		const log = logClient(req);
		if (!legacy.has(key)) {
			const copy = await openCopy(log, take(`read\0${key}`));
			if (copy !== LEGACY) {
				const lines = await readOn(req, async () => new JournalStorage(copy));
				keep(`read\0${key}`, copy);
				return lines;
			}
			legacy.add(key);
		}
		// A SQLite copy pi-durable wrote to as it opened it is no longer the log's, and is dropped.
		const file = join(dirOf(req.org, req.agent), "read.sqlite");
		const store = await openStore(file, log);
		const copy = await unlogged(store.db).catch(async (error) => {
			await store.db.close().catch(() => {});
			throw error;
		});
		try {
			return await readOn(req, () => SqliteStorage.open(copy.storage), () => copy.storage.close());
		} finally {
			if (copy.state.changed) removeFiles(file);
		}
	});
}

// readOn reads an agent's transcript from the storage storage opens, read-only. unopened closes what storage was to
// open, when no harness was opened on it.
async function readOn(req: ReadRequest, storage: () => Promise<Storage>, unopened?: () => Promise<void>): Promise<Line[]> {
	let harness: durable.Harness | undefined;
	try {
		const models = openModels(req.model, "unused");
		harness = await durable.Harness.open(await storage(), { models, registry: durable.createRegistry(), readOnly: true }, ctx);
		return await transcript(await harness.root(ctx, { agent: { model: selection(req.model) } }), req.limit);
	} catch (error) {
		// An agent that has never been messaged has no conversation to show, and a read-only harness cannot start one.
		if (error instanceof durable.ReadOnlySession) return [];
		throw error;
	} finally {
		if (harness) await harness.close(ctx).catch(() => {});
		else await unopened?.().catch(() => {});
	}
}

// check tries a model with one prompt, before an agent is made with it.
export async function check(req: CheckRequest): Promise<string> {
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

// forget deletes what this instance holds of an agent, once it is removed.
export function forget(org: string, agent: string) {
	const key = keyOf(org, agent);
	drop(`turn\0${key}`);
	drop(`read\0${key}`);
	legacy.delete(key);
	rmSync(dirOf(org, agent), { recursive: true, force: true });
}
