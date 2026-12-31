// One scoped conversation. pi-durable owns execution, tools, and scheduling.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as pi from "@earendil-works/pi-durable";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import { inputOf } from "./input.ts";
import { bringIn } from "./older.ts";
import type { Swap } from "./refused.ts";
import { fencedModels } from "./session.ts";
import { registryFor } from "./tools.ts";
import { admission, authorize, endEarlierTurn, receipt, recoverReceipt, type Receipt, withTrace } from "./trace.ts";
import { LeftOutEntry, MessageEntry } from "./transcript.ts";
import type { TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

type Input = Pick<TurnRequest, "id" | "text" | "images" | "by">;

const DEFER_OFFER_WAIT_MS = 2000;

// Keep what the provider refused, or was too long, out of later requests. The log keeps it, and says why.
export async function leaveOut(root: pi.Conversation, turn: string, left: Swap[], why: string) {
	const { entries, contributions } = await root.context(ctx);
	const to = new Map(left.map((s) => [JSON.stringify(s.from), s.to]));
	const edits = entries.flatMap((entry, i) => {
		const messages = contributions[i]!.map((m) => to.get(JSON.stringify(m)) ?? m);
		return messages.some((m, at) => m !== contributions[i]![at]) ? [{ target: entry.id, action: "replace" as const, messages }] : [];
	});
	const start = entries.findIndex((e) => MessageEntry.is(e) && e.data.id === turn);
	// Compaction can remove the turn marker along with another sender’s text.
	const earlier = start < 0 || entries.slice(0, start).some((e) => edits.some((edit) => edit.target === e.id));
	await root.submit({ type: "write", entry: { kind: LeftOutEntry.kind, data: { why, earlier }, edits } }, ctx);
}

export class Conversation {
	private ready = Promise.withResolvers<((input: Input) => Promise<void>) | undefined>();
	private pending = Promise.resolve();
	private closed = false;
	private waiters = new Set<() => void>();
	private joinedOffers = new Set<string>();
	// Offers whose server deferral timed out before reaching this socket; reported in `seen`
	// so a lost WS offer never defers retries repeatedly, while still excluded from `accepted`
	// so the server runs the follow-up on its own turn when this turn settles.
	private timedOutOffers = new Set<string>();

	private notifyWaiters() {
		for (const wake of [...this.waiters]) wake();
	}

	input(message: Input) {
		if (this.closed) return;
		this.pending = this.pending.then(async () => {
			const submit = await this.ready.promise;
			if (!this.closed) await submit?.(message);
		}).catch((error) => {
			this.closed = true;
			if (!(error instanceof pi.ConversationIdle)) console.warn(messageOf(error));
		}).finally(() => this.notifyWaiters());
	}

	private stopInputs() {
		this.closed = true;
		this.ready.resolve(undefined);
		this.notifyWaiters();
		return this.pending;
	}

	private async drainInputs() {
		let batch;
		do {
			batch = this.pending;
			await batch;
		} while (batch !== this.pending);
	}

	private async waitForOffers(ids: readonly string[], signal: AbortSignal) {
		if (!ids.length) {
			await this.drainInputs();
			return;
		}
		const done = () => this.closed || signal.aborted || ids.every((id) => this.joinedOffers.has(id));
		await this.drainInputs();
		if (done()) {
			signal.throwIfAborted();
			return;
		}
		await new Promise<void>((resolve, reject) => {
			let timedOut = false;
			const finish = () => {
				cleanup();
				if (signal.aborted) reject(signal.reason ?? new Error("aborted"));
				else {
					if (timedOut && !this.closed) {
						for (const id of ids) {
							if (!this.joinedOffers.has(id)) this.timedOutOffers.add(id);
						}
					}
					resolve();
				}
			};
			const check = () => {
				if (done()) finish();
			};
			const timer = setTimeout(() => {
				timedOut = true;
				finish();
			}, DEFER_OFFER_WAIT_MS);
			const cleanup = () => {
				clearTimeout(timer);
				this.waiters.delete(check);
				signal.removeEventListener("abort", finish);
			};
			this.waiters.add(check);
			signal.addEventListener("abort", finish, { once: true });
			check();
		});
		await this.drainInputs();
	}

	async open(req: TurnRequest, signal: AbortSignal) {
		const computer = req.computer && { ...req.computer, org: req.org, agent: req.computer.id ?? `${req.agent}/scope/${req.scope}` };
		const use: sandbox.Use = {};
		let result: Receipt | undefined;
		try {
			result = await withTrace(req, async (storage) => {
				const admitted = new Map<pi.SubmissionId, string>();
				const models = fencedModels(openModels(req.model, req.key), storage, req.id, signal, (left, why) => leaveOut(root, req.id, left, why));
				let root: pi.Conversation;
				const harness = await pi.Harness.open(storage, {
					models, registry: registryFor(req, signal, {
						drainInputs: () => this.drainInputs(),
						seenOffers: (queued) => {
							const seen: string[] = [];
							for (const [subId, offerId] of admitted) {
								if (!queued.has(subId)) seen.push(offerId);
							}
							for (const offerId of this.timedOutOffers) {
								if (!seen.includes(offerId)) seen.push(offerId);
							}
							return seen;
						},
						waitForOffers: (ids) => this.waitForOffers(ids, signal),
					}),
					env: () => (computer ? sandbox.env(computer, use) : undefined),
					identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
					settings: {
						steeringMode: "all", afterFailedRun: "withdraw", restartLimit: 5, retry: { maxRetries: 3 },
						compaction: { backgroundTokens: 0 }, // Never overlap two paid calls in one journal.
					},
					onReport: ({ kind, error }) => console.error(kind, messageOf(error)),
				}, ctx);
				// Socket loss pauses pi rather than cancelling user work.
				const close = () => this.stopInputs().then(() => harness.close(ctx));
				const pause = () => void close().catch(() => {});
				signal.addEventListener("abort", pause, { once: true });
				try {
					signal.throwIfAborted();
					// A run goes on while messages join it, so it may take more rounds than one message would.
					const agent = { model: selection(req.model), maxTurns: 100 };
					root = await harness.root(ctx, { agent });
					if (!req.sender_plan) {
						await endEarlierTurn(req, harness, root, storage);
						const settled = await recoverReceipt(storage, req.id, req.replay ?? []);
						if (settled) return settled;
					}
					const { requestId, joined: replayed } = await authorize(req, harness, storage);
					const joined = new Set(replayed.values());
					for (const [subId, offerId] of replayed) admitted.set(subId, offerId);
					for (const id of joined) this.joinedOffers.add(id);
					await root.configure(agent, ctx);
					const submit = async (input: Input, id: string) => {
						const content = await inputOf(input, req.model, models);
						signal.throwIfAborted();
						return root.submit({
							type: "input", content, requestId: id, whenBusy: "steer",
							entry: { kind: MessageEntry.kind, data: { ...input.by, id: input.id, turn: req.id } },
							...(input === req ? { onAbort: "keep" as const } : { whenIdle: "reject" as const }),
						}, ctx);
					};
					// Only ahead of the message: one that is in the log already was started without, and a later turn brings it in.
					const bring = !!req.older?.length && !(await storage.submissionByRequest(pi.ROOT_CONVERSATION_ID, requestId, ctx));
					if (bring) await bringIn(root, storage, req.older!);
					const first = await submit(req, requestId);
					this.ready.resolve(async (input) => {
						if (joined.has(input.id)) return;
						const sub = await submit(input, (await admission(storage, input.id)).requestId);
						admitted.set(sub.id, input.id);
						joined.add(input.id);
						this.joinedOffers.add(input.id);
						this.timedOutOffers.delete(input.id);
						this.notifyWaiters();
					});
					await root.waitForIdle(ctx);
					await this.stopInputs();
					signal.throwIfAborted();
					return { ...(await receipt(storage, await first.wait(ctx), joined, harness)), ...(bring && { brought_in: true }) };
				} finally {
					signal.removeEventListener("abort", pause);
					await close();
				}
			});
			return result;
		} finally {
			await this.stopInputs();
			const seconds = computer?.metered ? await sandbox.done(computer, use) : undefined;
			if (result && seconds !== undefined) result.computer_seconds = seconds;
		}
	}
}
