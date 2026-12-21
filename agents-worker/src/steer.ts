// Messages that join a running turn. While a turn runs, the org server may have messages for the agent that it lets
// join it rather than wait for the turn to end (the server's hires/steer.go says which). Only the instance
// running the turn holds the conversation open, so it asks the server for them as the turn goes, and steers each
// into the run: pi-durable places it after the current tool round. The turn's answer to the server names those the
// conversation took; any other the server handed out waits for a turn of its own.
import { setTimeout as sleep } from "node:timers/promises";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { JournalStorage } from "./journal.ts";
import { serverUrl } from "./store.ts";
import type { Image, TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

const rootId = durable.ROOT_CONVERSATION_ID;

/** How often a running turn asks the server for messages that may join it. */
const every = () => Number(process.env.AGENTS_WORKER_STEER_MS ?? 2000);

/** A message the server hands a running turn. */
export interface Steer {
	id: string;
	text: string;
	images?: Image[];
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
interface Turn {
	requestId: string;
	joined: Map<durable.SubmissionId, string>;
	until: number;
}

export async function authorize(req: TurnRequest, harness: durable.Harness, storage: JournalStorage): Promise<Turn> {
	let { submissions } = await harness.inspect(ctx);
	const joined = new Map<durable.SubmissionId, string>();
	if (req.sender_plan) {
		// No suffixes, withdrawals, replay or polling across payer boundaries.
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
	for (const id of until ? req.steer_replay ?? [] : []) {
		const { record } = await admission(storage, id);
		if (record) joined.set(record.id, id);
	}
	if (submissions.some((s) => s.requestId !== requestId && !joined.has(s.id))) throw new Error("unexpected pending input");
	return { requestId, joined, until };
}

/** steers asks the server for the messages that may join the turn, besides those the turn has. undefined means the
 * server hands out none: one from before steering, or one that no longer has this agent here. */
async function steers(req: TurnRequest, have: string[], stopped: AbortSignal): Promise<Steer[] | undefined> {
	const res = await fetch(`${serverUrl(req)}/steer`, {
		method: "POST",
		headers: { Authorization: `Bearer ${req.token}`, "Content-Type": "application/json" },
		body: JSON.stringify({ turn: req.id, have }),
		signal: AbortSignal.any([stopped, AbortSignal.timeout(60_000)]),
	});
	const raw = await res.text();
	if (res.status === 404 || res.status === 403) return undefined;
	if (!res.ok) throw new Error(`the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return (JSON.parse(raw) as { messages?: Steer[] }).messages ?? [];
}

// The poller is the only writer to joined. Stop and drain it before reading
// receipts. whenIdle: reject makes an admission racing the last answer safe:
// either it joins before idle, or it cannot start another run.
export async function poll(
	req: TurnRequest, root: durable.Conversation, storage: JournalStorage, { joined, until }: Turn,
	input: (s: Steer) => Promise<durable.UserInput>, signal: AbortSignal,
) {
	const open = () => !signal.aborted && Date.now() < until;
	try {
		while (open()) {
			await sleep(Math.min(every(), until - Date.now()), undefined, { signal });
			if (!open()) return;
			const have = [...joined.values()];
			let given: Steer[] | undefined;
			try {
				given = await steers(req, have, signal);
			} catch {
				continue; // transient server error
			}
			if (!given) return;
			for (const s of given) {
				if (!open()) return;
				if (have.includes(s.id)) continue;
				const content = await input(s);
				const { requestId } = await admission(storage, s.id);
				if (!open()) return;
				const submission = await root.submit({ type: "input", content, requestId, whenBusy: "steer", whenIdle: "reject" }, ctx);
				joined.set(submission.id, s.id);
			}
		}
	} catch (error) {
		if (signal.aborted || error instanceof durable.ConversationIdle) return;
		process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `steering stopped: ${messageOf(error)}`, org: req.org, agent: req.agent })}\n`);
	}
}
