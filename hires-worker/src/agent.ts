// One authorized session. pi-durable schedules every model call and tool round.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import type { TurnRequest } from "./types.ts";
import { exclusive, messageOf } from "./util.ts";
import { JournalStorage, keep, openCopy, take, UncertainInvocation } from "./journal.ts";
import { logClient } from "./store.ts";
import { computerOf, failure, fencedModels, FinishAtBoundary, inputOf, keyOf, registryFor } from "./session.ts";

const rootId = durable.ROOT_CONVERSATION_ID;
const MAX_TURNS = 50;
const options = {
	identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
	settings: {
		// One journal has one provider intent. Never race a summary against generation.
		compaction: { backgroundTokens: 0 },
		retry: { maxRetries: 3 }, restartLimit: 5,
		afterFailedRun: "withdraw", steeringMode: "all",
	} as const,
	// One line of JSON a log reader takes as an error: pi-durable reports what it could not recover from here.
	onReport: (report: durable.Report) => {
		const { error, ...info } = report;
		process.stderr.write(`${JSON.stringify({ severity: "ERROR", message: `${report.kind}: ${messageOf(error)}`, ...info })}\n`);
	},
};

type Input = Pick<TurnRequest, "id" | "text" | "images">;

// Socket frames can arrive while the session is opening. Serialize submissions,
// not execution: the only barrier is the end of pi's current tool round.
export class PushInputs {
	handoff = false;
	private pending = Promise.resolve();
	private buffered: Input[] = [];
	private submit?: (input: Input) => Promise<void>;

	offer(input: Input) {
		if (!this.submit) {
			this.buffered.push(input);
			return;
		}
		this.pending = this.pending.then(() => this.submit?.(input)).catch((error) => {
			// Stop at the first rejection. Unadmitted messages stay in the server inbox.
			this.submit = undefined;
			if (!(error instanceof durable.ConversationIdle)) console.warn("steering stopped:", messageOf(error));
		});
	}

	start(submit: (input: Input) => Promise<void>) {
		this.submit = submit;
		for (const input of this.buffered.splice(0)) this.offer(input);
	}

	async afterTools() {
		let batch;
		do {
			batch = this.pending;
			await batch;
		} while (batch !== this.pending);
		if (this.handoff) return { tasks: [durable.hookTask(FinishAtBoundary, null)] };
	}

	stop() {
		this.submit = undefined;
		return this.pending;
	}
}

interface Ran {
	failed: string;
	steered: string[];
	computer_seconds?: number;
}

async function converse(req: TurnRequest, use: sandbox.Use, signal: AbortSignal, storage: JournalStorage, push: PushInputs): Promise<Ran> {
	const models = fencedModels(openModels(req.model, req.key), storage, req.id, signal);
	const computer = computerOf(req);
	const harness = await durable.Harness.open(storage, {
		...options, models,
		registry: registryFor(req, signal, () => push.afterTools()),
		env: () => computer ? sandbox.env(computer, use) : undefined,
	}, ctx);
	// Losing the socket pauses this lease; it is not a user cancellation.
	const close = () => void harness.close(ctx).catch(() => {});
	signal.addEventListener("abort", close, { once: true });
	try {
		signal.throwIfAborted();
		const { requestId, joined: known } = await authorize(req, harness, storage);
		const agent = { model: selection(req.model), maxTurns: MAX_TURNS };
		const root = await harness.root(ctx, { agent });
		await root.configure(agent, ctx);
		const submit = async (input: Input, id: string) => {
			const content = await inputOf(input, req.model, models);
			signal.throwIfAborted();
			return root.submit({
				type: "input", content, requestId: id, whenBusy: "steer",
				...(input === req ? { onAbort: "keep" as const } : { whenIdle: "reject" as const }),
			}, ctx);
		};
		const primary = submit(req, requestId);
		push.start(async (input) => {
			await primary;
			if (known.has(input.id)) return;
			const { requestId } = await admission(storage, input.id);
			await submit(input, requestId);
			known.add(input.id);
		});
		const first = await primary;
		await root.waitForIdle(ctx);
		await push.stop();
		signal.throwIfAborted();
		return await receipt(storage, await first.wait(ctx), known, harness);
	} finally {
		signal.removeEventListener("abort", close);
		await push.stop();
		await harness.close(ctx);
	}
}

// turn gives an agent one message and waits for the end of it.
export async function turn(req: TurnRequest, signal: AbortSignal, push: PushInputs): Promise<Ran> {
	const use: sandbox.Use = {};
	const computer = computerOf(req);
	const key = `turn\0${keyOf(req.org, req.agent)}`;
	try {
		const ran = await exclusive(key, async () => {
			const log = logClient(req, req.id);
			const cache = `${key}\0${req.scope}`;
			const copy = await openCopy(log, take(cache));
			// Inspect before opening the harness: its scheduler can recover a task
			// without another submission. Never recover into a possibly paid call.
			if (copy.invocation) throw new UncertainInvocation();
			const recovered = await recoverReceipt(copy.memory, req.id, req.steer_replay ?? []);
			if (recovered) {
				keep(cache, copy);
				return recovered;
			}
			const storage = new JournalStorage(copy, log);
			let out: Ran;
			try {
				out = await converse(req, use, signal, storage, push);
			} catch (error) {
				if (storage.unresolvedInvocation) throw new UncertainInvocation();
				throw error;
			}
			if (storage.unresolvedInvocation) throw new UncertainInvocation();
			// A copy whose last commit the log may not have is not used again: the next message reads the log.
			if (storage.broken) throw new Error("turn was not durably committed");
			keep(cache, copy);
			return out;
		});
		return computer?.metered ? { ...ran, computer_seconds: await sandbox.done(computer, use) } : ran;
	} catch (error) {
		// Paused all the same: the server, told nothing of its time, counts the most it allowed.
		if (computer?.metered) await sandbox.done(computer, use);
		throw error;
	}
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
	return receipt(storage, primary, offers);
}

// A lost receipt must describe the same settled submissions as the live run.
async function receipt(storage: durable.Storage, primary: durable.SettledSubmissionRecord, offers: Iterable<string>, harness?: durable.Harness): Promise<Ran> {
	const steered: string[] = [];
	let last = primary;
	for (const offer of offers) {
		const { record } = await admission(storage, offer);
		if (!record) continue; // Not admitted, or withdrawn before the model saw it.
		if (record.status === "placed" || record.status === "queued") throw new Error("unsettled submission");
		if (record.type !== "input" || !record.entry) continue;
		steered.push(offer);
		last = record;
	}
	const result = primary.status === "done" ? last : primary;
	return { failed: result.status === "done" ? "" : await failure(harness, result), steered };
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
async function authorize(req: TurnRequest, harness: durable.Harness, storage: JournalStorage) {
	const { submissions } = await harness.inspect(ctx);
	const joined = new Map<durable.SubmissionId, string>();
	if (req.sender_plan) {
		// No suffixes, withdrawals or replay across payer boundaries.
		if (submissions.some((s) => s.requestId !== req.id)) throw new Error("unresolved subscription input");
		return { requestId: req.id, joined: new Set<string>() };
	}
	const { requestId } = await admission(storage, req.id);
	for (const id of req.steer_replay ?? []) {
		const { record } = await admission(storage, id);
		if (record) joined.set(record.id, id);
	}
	if (submissions.some((s) => s.requestId !== requestId && !joined.has(s.id))) throw new Error("unexpected pending input");
	return { requestId, joined: new Set(joined.values()) };
}
