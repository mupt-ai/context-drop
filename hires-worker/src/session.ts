// One agent's conversation on pi-durable: a message is run to its end, and the transcript is read.
//
// The worker keeps nothing an agent needs. What it holds of an agent is a copy, in memory, of the log the org server
// keeps of pi-durable's writes (journal.ts), so a message may land on any instance, and an instance that dies in the
// middle of one leaves the log as far as it got: whoever takes the agent next carries on from there.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { randomUUID } from "node:crypto";
import { createModels } from "@earendil-works/pi-ai";
import { SUBSCRIPTION } from "./subscriptions.ts";
import { openModels, selection } from "./models.ts";
import { authorize, poll } from "./steer.ts";
import * as sandbox from "./sandbox/index.ts";
import type { CheckRequest, Line, ReadRequest, TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { FORMAT, drop, JournalStorage, keep, openCopy, take } from "./journal.ts";
import { inputOf } from "./input.ts";
import { logClient } from "./store.ts";
import { computerOf, registryFor } from "./tools.ts";
import { transcript } from "./transcript.ts";

// What a Harness is opened with, beyond its storage and models. Retries, restarts and turns are bounded so a model that
// keeps failing, a call that keeps crashing the process, or an agent that keeps calling tools ends the run with a
// reason the sender is told, rather than going on.
const MAX_TURNS = 50;
const options = {
	identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
	settings: { retry: { maxRetries: 3 }, restartLimit: 5, afterFailedRun: "withdraw" as const },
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
	const models = openModels(req.model, req.key);
	const harness = await durable.Harness.open(storage, { ...options, models, registry: registryFor(req, signal), env: () => computerOf(req, use) }, ctx);
	try {
		const agent = { model: selection(req.model), maxTurns: MAX_TURNS };
		const admitted = await authorize(req, harness, storage);
		const root = await harness.root(ctx, { agent });
		await root.configure(agent, ctx);
		const input = (s: Pick<TurnRequest, "text" | "images">) => inputOf(s, req.model, models);
		const content = await input(req);
		signal?.throwIfAborted();
		const controller = new AbortController();
		signal?.addEventListener("abort", () => root.abort(ctx).catch(() => {}), { once: true, signal: controller.signal });
		// submit resumes scheduling. A replayed primary may already be done
		// while a follow-up is still active, so wait for the whole conversation.
		let primary: durable.Submission;
		let polling: Promise<void> | undefined;
		try {
			primary = await root.submit({ type: "input", content, requestId: admitted.requestId, onAbort: "keep" }, ctx);
			polling = poll(req, root, storage, admitted, input, controller.signal);
			await root.waitForIdle(ctx);
		} finally {
			controller.abort();
			await polling;
		}
		signal?.throwIfAborted();
		const steered: string[] = [];
		const settled = await primary.wait(ctx);
		let last = settled;
		for (const [id, job] of admitted.joined) {
			const record = await storage.submission(id, ctx);
			if (!record || record.status === "queued" || record.status === "placed") throw new Error("unsettled submission");
			if (record.entry === undefined) continue;
			steered.push(job);
			last = record;
		}
		const result = settled.status === "done" ? last : settled;
		return { failed: result.status === "done" ? "" : await failure(harness, root, result), steered };
	} finally {
		await harness.close(ctx);
	}
}

// read returns an agent's latest entries, in the middle of a message too. It reads a copy of the log kept apart from
// the one messages run on, and changes neither the copy nor the log.
export function read(req: ReadRequest): Promise<Line[]> {
	const key = `read\0${keyOf(req.org, req.agent)}`;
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
	const { memory } = await openCopy(logClient(req));
	const item = await memory.submissionByRequest(durable.ROOT_CONVERSATION_ID, req.id, ctx);
	return { status: item?.type === "input" ? item.status : "unknown" };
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

// forget drops what this instance holds of an agent, once it is removed.
export function forget(org: string, agent: string) {
	drop(`turn\0${keyOf(org, agent)}`);
	drop(`read\0${keyOf(org, agent)}`);
}
