// The journal is the trace. Recover terminal receipts without opening pi or a provider.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { logClient } from "./store.ts";
import { exclusive } from "./util.ts";
import type { TurnRequest } from "./types.ts";
import { keyOf, failure } from "./session.ts";

const rootId = durable.ROOT_CONVERSATION_ID;

export interface Receipt {
	failed: string;
	accepted: string[];
	computer_seconds?: number;
}

export function withTrace(req: TurnRequest, run: (storage: JournalStorage) => Promise<Receipt>) {
	const key = `turn\0${keyOf(req.org, req.agent)}`;
	return exclusive(key, async () => {
		const log = logClient(req, req.id);
		const cache = `${key}\0${req.scope}`;
		const copy = await openCopy(log, take(cache));
		if (copy.invocation) throw new UncertainInvocation();
		if (req.sender_plan && req.replay?.length) throw new Error("unexpected subscription replay");
		const storage = new JournalStorage(copy, log);
		let result: Receipt;
		try {
			result = await recoverReceipt(copy.memory, req.id, req.replay ?? []) ?? await run(storage);
		} finally {
			if (storage.unresolvedInvocation) throw new UncertainInvocation();
		}
		if (storage.broken) throw new Error("input was not durably committed");
		keep(cache, copy);
		return result;
	});
}

// Recover only a terminal receipt, using committed data and without opening
// a harness, initializing provider models, or installing tools.
async function recoverReceipt(storage: durable.Storage, id: string, offers: string[]): Promise<Receipt | undefined> {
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

// A lost receipt must describe the same settled submissions as the live run.
export async function receipt(storage: durable.Storage, primary: durable.SettledSubmissionRecord, offers: Iterable<string>, harness?: durable.Harness): Promise<Receipt> {
	const accepted: string[] = [];
	let last = primary;
	for (const offer of offers) {
		const { record } = await admission(storage, offer);
		if (!record) continue; // Not admitted, or withdrawn before the model saw it.
		if (record.status === "placed" || record.status === "queued") throw new Error("unsettled submission");
		if (record.type !== "input" || !record.entry) continue;
		accepted.push(offer);
		last = record;
	}
	const result = primary.status === "done" ? last : primary;
	return { failed: result.status === "done" ? "" : (await failure(harness, result)).slice(0, 300), accepted };
}

// pi retains withdrawn IDs. Find the first unused or admitted suffix in
// logarithmic reads; retries must reuse any input the model already saw.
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
export async function authorize(req: TurnRequest, harness: durable.Harness, storage: JournalStorage) {
	const { submissions } = await harness.inspect(ctx);
	const joined = new Map<durable.SubmissionId, string>();
	if (req.sender_plan) {
		// No suffixes, withdrawals or replay across payer boundaries.
		if (submissions.some((s) => s.requestId !== req.id)) throw new Error("unresolved subscription input");
		return { requestId: req.id, joined: new Set<string>() };
	}
	const { requestId } = await admission(storage, req.id);
	for (const id of req.replay ?? []) {
		const { record } = await admission(storage, id);
		if (record) joined.set(record.id, id);
	}
	if (submissions.some((s) => s.requestId !== requestId && !joined.has(s.id))) throw new Error("unexpected pending input");
	return { requestId, joined: new Set(joined.values()) };
}
