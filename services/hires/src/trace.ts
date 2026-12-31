// Durable trace recovery, receipt reconstruction, and submission authorization.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { sharedFailure } from "./failure.ts";
import { failure, keyOf } from "./session.ts";
import { logClient } from "./store.ts";
import type { TurnRequest } from "./types.ts";
import { exclusive } from "./util.ts";

const rootId = durable.ROOT_CONVERSATION_ID;

export interface Receipt { failed: string; accepted: string[]; brought_in?: boolean; computer_seconds?: number }

export function withTrace(req: TurnRequest, run: (storage: JournalStorage) => Promise<Receipt>) {
	const key = `turn\0${keyOf(req.org, req.agent)}`;
	return exclusive(key, async () => {
		const log = logClient(req, req.id);
		const cache = `${key}\0${req.scope}`;
		const copy = await openCopy(log, take(cache));
		if (copy.invocation?.input === req.id) throw new UncertainInvocation();
		if (req.sender_plan && req.replay?.length) throw new Error("unexpected subscription replay");
		const storage = new JournalStorage(copy, log);
		let result: Receipt;
		try {
			result = await recoverReceipt(copy.memory, req.id, req.replay ?? []) ?? await run(storage);
		} finally {
			if (storage.unresolvedInvocation === req.id) throw new UncertainInvocation();
		}
		if (storage.broken) throw new Error("input was not durably committed");
		keep(cache, copy);
		// Apply to recovered receipts too, including errors from older workers.
		if (req.scope === "org" && result.failed) return { ...result, failed: sharedFailure(result.failed) };
		return result;
	});
}

// Recover a terminal receipt from committed state without opening pi or a provider.
export async function recoverReceipt(storage: durable.Storage, id: string, offers: string[]): Promise<Receipt | undefined> {
	const { record: primary } = await admission(storage, id);
	if (primary?.type !== "input" || primary.status === "queued" || primary.status === "placed") return;
	for (const status of ["queued", "placed"] as const) {
		if ((await storage.scanSubmissions({ conversationId: rootId, status }, 1, undefined, ctx)).items.length) return;
	}
	for (const status of ["pending", "running", "waiting", "sleeping", "completing"] as const) {
		if ((await storage.scanTasks({ conversationId: rootId, background: false, status }, 1, undefined, ctx)).items.length) return;
	}
	return receipt(storage, primary, offers);
}

export async function receipt(storage: durable.Storage, primary: durable.SettledSubmissionRecord, offers: Iterable<string>, harness?: durable.Harness): Promise<Receipt> {
	const accepted: string[] = [];
	let last = primary;
	for (const offer of offers) {
		const { record } = await admission(storage, offer);
		if (!record) continue;
		if (record.status === "placed" || record.status === "queued") throw new Error("unsettled submission");
		if (record.type !== "input" || !record.entry) continue;
		accepted.push(offer);
		last = record;
	}
	const result = primary.status === "done" ? last : primary;
	return { failed: result.status === "done" ? "" : (await failure(harness, result)).slice(0, 300), accepted };
}

// Find the first unused or non-withdrawn suffix in O(log n) reads; reuse any input the model saw.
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

// The submissions a turn is made of: its own message, under the request ID it goes by now, and those that joined it before.
async function inputsOf(req: TurnRequest, storage: JournalStorage) {
	const { requestId } = await admission(storage, req.id);
	const joined = new Map<durable.SubmissionId, string>();
	for (const id of req.replay ?? []) {
		const { record } = await admission(storage, id);
		if (record) joined.set(record.id, id);
	}
	return { requestId, joined, has: (s: durable.SubmissionRecord) => s.type === "write" || s.requestId === requestId || joined.has(s.id) };
}

// End what an earlier turn left unfinished when the server gave up on it, so that the log goes on. What the model had read
// of it settles as failed and stays in the log. A message it had not read is withdrawn, and runs on a turn of its own.
export async function endEarlierTurn(req: TurnRequest, harness: durable.Harness, root: durable.Conversation, storage: JournalStorage) {
	const inputs = await inputsOf(req, storage);
	const unsettled = async () => (await harness.inspect(ctx)).submissions;
	if (storage.unresolvedInvocation === undefined && (await unsettled()).every(inputs.has)) return;
	await root.abort(ctx);
	for (const { id } of await unsettled()) await (await harness.submission(id, ctx))?.abort(ctx);
	await storage.clearInvocation();
}

export async function authorize(req: TurnRequest, harness: durable.Harness, storage: JournalStorage) {
	const { submissions } = await harness.inspect(ctx);
	if (req.sender_plan) {
		if (submissions.some((s) => s.type !== "write" && s.requestId !== req.id)) throw new Error("unresolved subscription input");
		return { requestId: req.id, joined: new Map<durable.SubmissionId, string>() };
	}
	const { requestId, joined, has } = await inputsOf(req, storage);
	if (!submissions.every(has)) throw new Error("unexpected pending input");
	return { requestId, joined };
}
