// One scoped conversation. pi-durable owns execution, tools, and scheduling.
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as pi from "@earendil-works/pi-durable";
import { openModels, selection } from "./models.ts";
import * as sandbox from "./sandbox/index.ts";
import { computerOf, fencedModels, FinishAtBoundary, inputOf, registryFor } from "./session.ts";
import { admission, authorize, receipt, withTrace } from "./trace.ts";
import type { TurnRequest } from "./types.ts";
import { messageOf } from "./util.ts";

type Input = Pick<TurnRequest, "id" | "text" | "images">;

export class Conversation {
	// Serialize only admission, not execution. Inputs can arrive while opening the log.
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
			// The server retains every input not included in the receipt.
			this.closed = true;
			if (!(error instanceof pi.ConversationIdle)) console.warn(messageOf(error));
		});
	}

	private stopInputs() {
		this.closed = true;
		this.ready.resolve(undefined); // Setup failed or recovery needed no harness.
		return this.pending;
	}

	private async afterTools() {
		// A parallel batch is one boundary. Drain frames received during the wait too.
		let batch;
		do {
			batch = this.pending;
			await batch;
		} while (batch !== this.pending);
		if (this.handoff) return { tasks: [pi.hookTask(FinishAtBoundary, null)] };
	}

	async open(req: TurnRequest, signal: AbortSignal) {
		const computer = computerOf(req);
		const use: sandbox.Use = {};
		const result = await withTrace(req, async (storage) => {
			const models = fencedModels(openModels(req.model, req.key), storage, req.id, signal);
			const harness = await pi.Harness.open(storage, {
				models, registry: registryFor(req, signal, () => this.afterTools()),
				env: () => computer ? sandbox.env(computer, use) : undefined,
				identity: { attribution: { name: "Context Drop", url: "https://contextdrop.dev" } },
				settings: {
					steeringMode: "all", afterFailedRun: "withdraw", restartLimit: 5, retry: { maxRetries: 3 },
					compaction: { backgroundTokens: 0 }, // Never overlap two paid calls in one journal.
				},
				onReport: ({ kind, error }) => console.error(kind, messageOf(error)),
			}, ctx);
			// Losing the socket pauses pi; it is not a user cancellation.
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
		}).finally(() => this.stopInputs()).catch(async (error) => {
			if (computer?.metered) await sandbox.done(computer, use);
			throw error;
		});
		if (computer?.metered) result.computer_seconds = await sandbox.done(computer, use);
		return result;
	}
}
