// One scoped conversation. pi-durable owns execution, tools, and scheduling.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as pi from "@earendil-works/pi-durable";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import { inputOf } from "./input.ts";
import { fencedModels } from "./session.ts";
import { FinishAtBoundary, registryFor } from "./tools.ts";
import { admission, authorize, receipt, type Receipt, withTrace } from "./trace.ts";
import type { TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

type Input = Pick<TurnRequest, "id" | "text" | "images">;

export class Conversation {
	private ready = Promise.withResolvers<((input: Input) => Promise<void>) | undefined>();
	private pending = Promise.resolve();
	private closed = false;
	handoff = false;

	input(message: Input) {
		if (this.closed) return;
		this.pending = this.pending.then(async () => {
			const submit = await this.ready.promise;
			if (!this.closed) await submit?.(message);
		}).catch((error) => {
			this.closed = true;
			if (!(error instanceof pi.ConversationIdle)) console.warn(messageOf(error));
		});
	}

	private stopInputs() {
		this.closed = true;
		this.ready.resolve(undefined);
		return this.pending;
	}

	private async afterTools() {
		let batch;
		do {
			batch = this.pending;
			await batch;
		} while (batch !== this.pending);
		if (this.handoff) return { tasks: [pi.hookTask(FinishAtBoundary, null)] };
	}

	async open(req: TurnRequest, signal: AbortSignal) {
		const computer = req.computer && { ...req.computer, org: req.org, agent: `${req.agent}/scope/${req.scope}` };
		const use: sandbox.Use = {};
		let result: Receipt | undefined;
		try {
			result = await withTrace(req, async (storage) => {
				const models = fencedModels(openModels(req.model, req.key), storage, req.id, signal);
				const harness = await pi.Harness.open(storage, {
					models, registry: registryFor(req, signal, () => this.afterTools()),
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
					const { requestId, joined } = await authorize(req, harness, storage);
					const agent = { model: selection(req.model), maxTurns: 50 };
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
					const first = await submit(req, requestId);
					this.ready.resolve(async (input) => {
						if (joined.has(input.id)) return;
						await submit(input, (await admission(storage, input.id)).requestId);
						joined.add(input.id);
					});
					await root.waitForIdle(ctx);
					await this.stopInputs();
					signal.throwIfAborted();
					return await receipt(storage, await first.wait(ctx), joined, harness);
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
