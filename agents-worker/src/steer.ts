// Messages that join a running turn. While a turn runs, the org server may have messages for the agent that it lets
// join it rather than wait for the turn to end (the server's hires/steer.go says which). Only the instance
// running the turn holds the conversation open, so it asks the server for them as the turn goes, and steers each
// into the run: pi-durable places it after the current tool round. The turn's answer to the server names those the
// conversation took; any other the server handed out waits for a turn of its own.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import type { JournalStorage } from "./journal.ts";
import { serverUrl } from "./store.ts";
import type { Image, TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

type Root = Awaited<ReturnType<durable.Harness["root"]>>;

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
export async function admission(storage: Pick<JournalStorage, "submissionByRequest">, root: Pick<Root, "id">, id: string) {
	const key = (n: number) => (n === 0 ? id : `${id}~${n}`);
	let low = 0;
	let high: number | undefined;
	let probe = 0;
	for (;;) {
		const i: number = high === undefined ? probe : low + Math.floor((high - low) / 2);
		const record = await storage.submissionByRequest(root.id, key(i), ctx);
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

/** withdrawStale takes back input left queued in an idle conversation, which a turn whose worker stopped left there:
 * the next input would place it, in a turn that may be someone else's. Its message is given again by its own turn. */
export async function withdrawStale(harness: durable.Harness, root: Root) {
	const live = await harness.snapshot(durable.LiveDoc, root.id, ctx);
	if (live?.run !== undefined) return;
	const inbox = await harness.snapshot(durable.InboxDoc, root.id, ctx);
	for (const item of inbox?.items ?? []) {
		if (item.mode === "write") continue;
		await (await harness.submission(item.id, ctx))?.abort(ctx);
	}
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

/** Steering takes messages into one running turn, from its start until finish. */
export class Steering {
	/** The messages the conversation took, by ID. */
	readonly taken: Map<string, durable.Submission>;
	#closed = false;
	#lock: Promise<unknown> = Promise.resolve();
	#wake = () => {};
	#stopped = new AbortController();
	#loop: Promise<void>;
	#harness: durable.Harness;
	#root: Root;
	#storage: JournalStorage;
	#req: TurnRequest;
	#input: (s: Steer) => Promise<durable.UserInput>;

	constructor(harness: durable.Harness, root: Root, storage: JournalStorage, req: TurnRequest, recovered: Map<string, durable.Submission>, input: (s: Steer) => Promise<durable.UserInput>) {
		this.#harness = harness;
		this.#root = root;
		this.#storage = storage;
		this.taken = recovered;
		this.#req = req;
		this.#input = input;
		this.#loop = this.#poll().catch((error) => {
			process.stderr.write(`${JSON.stringify({ severity: "WARNING", message: `steering stopped: ${messageOf(error)}`, org: req.org, agent: req.agent })}\n`);
		});
	}

	// Admissions and finish's checks go one at a time, so finish never decides on a turn a steer is joining.
	#locked<T>(work: () => Promise<T>): Promise<T> {
		const run = this.#lock.then(work);
		this.#lock = run.catch(() => {});
		return run;
	}

	#sleep(ms: number) {
		return new Promise<void>((resolve) => {
			const timer = setTimeout(resolve, ms);
			this.#wake = () => (clearTimeout(timer), resolve());
		});
	}

	async #poll() {
		const until = this.#req.steer_until ?? 0;
		while (!this.#closed && Date.now() < until) {
			await this.#sleep(Math.min(every(), Math.max(0, until - Date.now())));
			if (this.#closed || Date.now() >= until) return;
			let given: Steer[] | undefined;
			try {
				given = await steers(this.#req, [...this.taken.keys()], this.#stopped.signal);
			} catch {
				continue; // asked again in a moment
			}
			if (given === undefined) return;
			for (const s of given) {
				if (this.taken.has(s.id)) continue;
				const joined = await this.#locked(async () => {
					if (this.#closed || Date.now() >= until) return false;
					try {
						const content = await this.#input(s);
						const { requestId } = await admission(this.#storage, this.#root, s.id);
						if (this.#closed || Date.now() >= until) return false;
						this.taken.set(s.id, await this.#root.submit({ type: "input", content, requestId, whenBusy: "steer", whenIdle: "reject" }, ctx));
						return true;
					} catch (error) {
						// The run ended first: this message, and those behind it, wait for turns of their own.
						if (error instanceof durable.ConversationIdle) return false;
						throw error;
					}
				});
				if (!joined) return;
			}
		}
	}

	/** finish waits for the runs the messages that joined started, takes back any no run is left to place, and returns
	 * each that the conversation took with how it ended, in the order they joined. */
	async finish(): Promise<{ id: string; record: durable.SettledSubmissionRecord }[]> {
		for (;;) {
			const open = await this.#locked(async () => {
				const open: durable.Submission[] = [];
				for (const s of this.taken.values()) {
					const { status } = await s.status(ctx);
					if (status === "queued" || status === "placed") open.push(s);
				}
				if (open.length === 0) {
					this.#closed = true;
					return [];
				}
				const live = await this.#harness.snapshot(durable.LiveDoc, this.#root.id, ctx);
				if (live?.run !== undefined) return open;
				// A run that failed leaves what was queued behind it for the next input, whoever's that is: taken back.
				this.#closed = true;
				for (const [id, s] of this.taken) if ((await s.abort(ctx)) === "aborted") this.taken.delete(id);
				return [];
			});
			if (open.length === 0) break;
			await Promise.race(open.map((s) => s.wait(ctx)));
		}
		await this.stop();
		return Promise.all([...this.taken].map(async ([id, s]) => ({ id, record: await s.wait(ctx) })));
	}

	/** stop asks for no more messages. */
	async stop() {
		this.#closed = true;
		this.#wake();
		this.#stopped.abort();
		await this.#loop;
	}
}
