// What each provider says when it refuses what it was given, and a summary in parts from a provider that takes only so much.
import assert from "node:assert/strict";
import { setImmediate as turn } from "node:timers/promises";
import { test, type TestContext } from "node:test";
import type { AssistantMessage, Context, Model, Models } from "@earendil-works/pi-ai";
import type { JournalStorage } from "../src/journal.ts";
import { openModels } from "../src/models.ts";
import { fencedModels } from "../src/session.ts";
import { listen } from "./fakes.ts";

const storage = { beginInvocation: async () => ({ compacted: false }), confirmInvocation() {} } as unknown as JournalStorage;
const user = (content: string) => ({ role: "user" as const, content, timestamp: 1 });
const stream = (event: object) => ({ status: 200, type: "text/event-stream", body: `data: ${JSON.stringify(event)}\n\n` });
const json = (status: number, body: object) => ({ status, type: "application/json", body: JSON.stringify(body) });
const FLAGGED = "Invalid prompt: your prompt was flagged as potentially violating our usage policy.";

/** Sends BROKEN and a fine message to a provider that refuses anything with BROKEN in it, and the rest over the key. */
async function send(t: TestContext, provider: string, refusal: ReturnType<typeof json>) {
	const asked: string[] = [];
	const { url } = await listen(async (req, res) => {
		let body = "";
		for await (const chunk of req) body += chunk;
		asked.push(body);
		const answer = body.includes("BROKEN") ? refusal : json(401, { error: { code: 401, message: "taken" } });
		res.writeHead(answer.status, { "Content-Type": answer.type });
		res.end(answer.body);
	}, t);
	const models = openModels({ provider, model: "m", base_url: url }, "k"), model = { ...models.getModels(provider)[0]!, baseUrl: url } as Model<never>;
	const fenced = fencedModels(models, storage, "turn", new AbortController().signal, async () => {});
	const answer = await fenced.streamSimple(model, { messages: [user("BROKEN"), user("fine")] }, {}).result();
	return { asked, error: answer.errorMessage ?? "" };
}

for (const [name, provider, refusal] of [
	["a prompt Google blocks", "google", stream({ promptFeedback: { blockReason: "PROHIBITED_CONTENT" } })],
	["Google's 400", "google", json(400, { error: { code: 400, message: "Unable to process input image", status: "INVALID_ARGUMENT" } })],
	["OpenRouter's 403", "openrouter", json(403, { error: { code: 403, message: 'openai/gpt requires moderation on OpenAI. Your input was flagged for "violence".' } })],
	["xAI's 403", "xai", json(403, { code: "denied", error: "Content violates usage guidelines. Team: t, API key ID: k, Failed check: SAFETY_CHECK_TYPE_BIO" })],
	["OpenAI's invalid_prompt in an answer that began", "openai", stream({ type: "response.failed", response: { id: "r", status: "failed", error: { code: "invalid_prompt", message: FLAGGED } } })],
	["a ChatGPT plan's, without its code", "custom", stream({ error: { message: FLAGGED, code: "provider_execution_failed" } })],
] as const) test(`${name} is about a message, which is left out`, async (t) => {
	const { asked, error } = await send(t, provider, refusal);
	assert.equal(asked.length, 2);
	assert.ok(!asked[1]!.includes("BROKEN") && asked[1]!.includes("fine"), asked[1]);
	assert.match(error, /taken/);
});

test("a 403 over the key is asked once", async (t) => {
	for (const [provider, error] of [["xai", "The API key is disabled"], ["openrouter", { code: 403, message: "Key limit exceeded" }]] as const) {
		const got = await send(t, provider, json(403, { error }));
		assert.equal(got.asked.length, 1);
		assert.match(got.error, /disabled|limit exceeded/);
	}
});

type Said = { status?: number; say?: string; takes?: number };
/** Sums up a conversation of 40,000 numbered words, on a clock that moves only while the summary waits or is made. */
async function summary(t: TestContext, answer: (prompt: string, n: number) => Said) {
	t.mock.timers.enable({ apis: ["Date", "setTimeout"] });
	const prompts: string[] = [];
	const models = {
		completeSimple: async (_model: unknown, { messages }: Context, options: { onResponse: (r: { status: number }) => void }) => {
			const prompt = String(messages.at(-1)!.content), { status = 200, say = "", takes = 0 } = answer(prompt, prompts.push(prompt));
			t.mock.timers.tick(takes);
			options.onResponse({ status });
			return { role: "assistant", content: say ? [{ type: "text", text: say }] : [], ...(status === 200 ? { stopReason: "stop" } : { stopReason: "error", errorMessage: `${status}: Rate limit reached` }) } as AssistantMessage;
		},
	} as unknown as Models;
	const words = Array.from({ length: 40_000 }, (_, i) => `word-${i}`).join(" ");
	const fenced = fencedModels(models, storage, "turn", new AbortController().signal);
	let done = false;
	const made = fenced.completeSimple({ contextWindow: 200_000 } as Model<never>, { messages: [user(`<conversation>\n${words}\n</conversation>\n\nSum it up.`)] }, {}).finally(() => { done = true; });
	while (!done) { await turn(); t.mock.timers.tick(1000); }
	const message = await made;
	return { prompts, message, text: message.content.map((p) => (p.type === "text" ? p.text : "")).join("") };
}
const isPart = (prompt: string) => !(prompt.includes("word-0 ") && prompt.includes("word-39999"));

test("a rate limit part-way through a summary is waited out, and what was summed up is kept", async (t) => {
	const { prompts, text } = await summary(t, (_prompt, n) => (n === 1 ? {} : n === 3 || n === 4 ? { status: 429 } : { say: `summary ${n}` }));
	assert.equal(text, "summary 5");
	assert.equal(new Set(prompts.slice(2)).size, 1, "the same part is asked for again");
	assert.match(prompts[4]!, /\[Summary so far\]: summary 2/);
});

test("a rate limit before anything is summed up is the provider's answer", async (t) => {
	const { prompts, message } = await summary(t, (_prompt, n) => (n === 1 ? {} : { status: 429 }));
	assert.equal(prompts.length, 2);
	assert.match(message.errorMessage!, /Rate limit/);
});

test("when the time for a summary runs out, the end of what was not summed up is kept as it was", async (t) => {
	for (const late of [{ say: "", takes: 180_000 }, { status: 429 }]) {
		const { text } = await summary(t, (prompt, n) => (n === 1 || !isPart(prompt) ? {} : n === 2 ? { say: "the first half" } : late));
		assert.match(text, /^the first half\n\n\(There was no time.*\[\.\.\.\]/s);
		assert.ok(text.endsWith("word-39998 word-39999") && text.length < 31_000, text.slice(-60));
		t.mock.timers.reset();
	}
});

for (const stage of ["initial", "probe"] as const) test(`the shared deadline interrupts a stalled ${stage} request`, async t => {
	t.mock.timers.enable({ apis: ["setTimeout"] });
	const pending = Promise.withResolvers<AbortSignal>();
	let calls = 0;
	const models = {
		completeSimple: async (_model: unknown, _context: Context, options: { signal: AbortSignal; onResponse: (r: { status: number }) => void }) => {
			if (++calls === 1 && stage === "probe") {
				t.mock.timers.tick(60_000);
				options.onResponse({ status: 400 });
				return { role: "assistant", content: [], stopReason: "error", errorMessage: "400: refused" };
			}
			pending.resolve(options.signal);
			return new Promise(() => {});
		},
	} as unknown as Models;
	const fenced = fencedModels(models, storage, "turn", new AbortController().signal);
	const result = fenced.completeSimple({ contextWindow: 200_000 } as Model<never>, { messages: [user("<conversation>\nraw history\n</conversation>\nSummarize.")] }, {});
	const signal = await pending.promise;
	t.mock.timers.tick(stage === "initial" ? 179_999 : 119_999);
	assert.equal(signal.aborted, false);
	t.mock.timers.tick(1);
	assert.equal(signal.aborted, true);
	assert.deepEqual((await result).content, [{ type: "text", text: "raw history" }]);
	assert.equal(calls, stage === "initial" ? 1 : 2);
});
