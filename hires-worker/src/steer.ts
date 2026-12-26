// Messages that join a running turn. While a turn runs, the org server may have messages for the agent that it lets
// join it rather than wait for the turn to end (the server's hires/steer.go says which). Only the instance
// running the turn holds the conversation open, so it subscribes to a push stream, and steers each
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
	for (const id of until ? req.steer_replay ?? [] : []) {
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
	req: TurnRequest, root: durable.Conversation, storage: JournalStorage, { joined, until }: Turn,
	input: (s: Steer) => Promise<durable.UserInput>, stopped: AbortSignal,
	started: Promise<unknown>, track: (batch: Promise<void>) => void,
) {
	const remaining = until - Date.now();
	if (remaining <= 0 || stopped.aborted) return;
	const signal = AbortSignal.any([stopped, AbortSignal.timeout(remaining)]);
	const have = new Set(joined.values());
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
						const batch = (async () => {
							await started;
							for (const s of messages) {
								if (signal.aborted || Date.now() >= until) return;
								if (have.has(s.id)) continue;
								const content = await input(s);
								const { requestId } = await admission(storage, s.id);
								if (signal.aborted || Date.now() >= until) return;
								const submission = await root.submit({ type: "input", content, requestId, whenBusy: "steer", whenIdle: "reject" }, ctx);
								joined.set(submission.id, s.id);
								have.add(s.id);
							}
						})();
						// The tool-round hook waits only for input already delivered here.
						track(batch.catch(() => {}));
						try {
							await batch;
						} catch (error) {
							if (!signal.aborted && !(error instanceof durable.ConversationIdle)) {
								process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `steering stopped: ${messageOf(error)}`, org: req.org, agent: req.agent })}\n`);
							}
							return;
						}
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
