import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { type Body, orgServer, scriptedModel, workerFixture } from "./fakes.ts";

const w = await workerFixture("shared");
const LIMIT = 200_000;
type Reply = Exclude<Parameters<typeof scriptedModel>[1][number], Function>;
const refuse = (message: string, status = 400): Reply => ({ refuse: [status, { error: { message } }] });
const TOO_LONG = refuse(`This model's maximum context length is ${LIMIT} tokens. However, your messages resulted in more.`);
const said = (b: Body) => JSON.stringify(b.messages);
const isSummary = (b: Body) => /context summarization assistant/.test(JSON.stringify(b.messages[0]));
const words = (thousands: number) => "word ".repeat(thousands * 800);

/** A provider that takes no more than its model can read, and a hire on it. */
async function hire(t: TestContext, name: string, o: { limit?: () => number; sum?: (b: Body, n: number) => Reply; answer?: (b: Body) => Reply; tool?: () => string | Promise<string>; every?: () => Reply | undefined } = {}) {
	t.after(() => w.forget(name, "ops"));
	const org = await orgServer(t, { list_agents: () => o.tool?.() ?? "none" }, { pageSize: 1000 });
	let sums = 0;
	const model = await scriptedModel(t, [(b: Body) => {
		const prompt = Math.ceil(said(b).length / 4), every = o.every?.();
		if (every) return every;
		if (prompt > (o.limit?.() ?? LIMIT)) return TOO_LONG;
		if (isSummary(b)) return o.sum?.(b, ++sums) ?? { say: "the summary" };
		return { prompt, ...(o.answer?.(b) ?? { say: "ok" }) };
	}]);
	const say = async (id: string, text: string) => {
		const from = model.seen.length, { status, body } = await w.turn(w.req(org, model, { org: name, id, scope: "org", text }), t, 40_000);
		return { failed: status === 200 ? body.failed : status, asked: model.seen.length - from };
	};
	const fill = async (n = 9) => { for (let i = 0; i < n; i++) assert.equal((await say(`fill-${i}`, `fill-${i} ${words(20)}`)).failed, ""); };
	return { org, model, say, fill, last: () => said(model.seen.at(-1)!) };
}
const fine = async (h: { say: (id: string, text: string) => Promise<{ failed: unknown }> }, ...texts: string[]) => {
	for (const [i, text] of texts.entries()) assert.equal((await h.say(`say-${i}-${text.slice(0, 9)}`, text)).failed, "", text.slice(0, 20));
};

const long = `now ${words(15)}`;
const unusable: Record<string, (b: Body, n: number) => Reply> = {
	"cut off when it is long": (b) => (said(b).length > 300_000 ? { say: "half a summ", stop: "length" } : { say: "the summary" }),
	"empty at first": (_b, n) => ({ say: n === 1 ? "" : "the summary" }),
	"stopped by a filter over one message": (b) => (/fill-2 /.test(said(b)) ? { say: "", stop: "content_filter" } : { say: "the summary" }),
	"refused over one message": (b) => (/fill-2 /.test(said(b)) ? refuse("content policy") : { say: "the summary" }),
};
for (const [name, sum] of Object.entries(unusable)) test(`a summary that is ${name} is made in parts`, async (t) => {
	const h = await hire(t, `parts-${name.length}`, { sum });
	await h.fill();
	await fine(h, long, "hello");
	assert.match(h.last(), /<summary>\\nthe summary/);
	assert.equal(/could not be summed up, and are missing here: 1 part/.test(h.last()), /one message/.test(name));
	assert.ok(h.model.seen.some((b) => /\[Summary so far\]: the summary/.test(said(b))), "each part is folded into the summary so far");
});

for (const [name, answer] of Object.entries({ "always cut off": { say: "half", stop: "length" }, "always empty": { say: "" }, "always refused": refuse("content policy"), "always stopped": { say: "", stop: "content_filter" } } as Record<string, Reply>))
	test(`with a summary ${name}, the start and the latest of the memory are kept as they were`, { timeout: 40_000 }, async (t) => {
		const h = await hire(t, `none-${name.length}-${name.at(-1)}`, { sum: () => answer });
		await h.fill();
		await fine(h, long, "hello");
		assert.match(h.last(), /could not be summed up. This is how they start and end.*fill-0.*\[\.\.\.\].*hello/);
	});

test("a memory too long for a smaller model is summed up in parts", async (t) => {
	let limit = LIMIT;
	const h = await hire(t, "smaller", { limit: () => limit });
	await h.fill();
	limit = 60_000;
	await fine(h, "hello", "and now?");
	assert.match(h.last(), /<summary>\\nthe summary/);
});

test("a rate limit, an unpaid bill and an unknown outcome while summing up are not taken for something said", async (t) => {
	for (const [name, answer, failed] of [
		["bill", refuse("Your credit balance is too low"), /could not complete the turn/], ["key", refuse("no such key", 401), /could not complete the turn/], ["down", refuse("internal", 500), /423/],
	] as const) {
		let up = false;
		const h = await hire(t, `sum-${name}`, { sum: () => (up ? { say: "the summary" } : answer) });
		await h.fill();
		const first = await h.say("a", long);
		assert.match(String(first.failed), failed);
		assert.equal(first.asked, 1, "it is asked once");
		up = true;
		await fine(h, "hello");
		assert.match(h.last(), /<summary>\\nthe summary/);
	}
	const h = await hire(t, "sum-limited", { sum: (b, n) => (n === 1 ? { say: "" } : n === 2 ? refuse("rate limit: too many tokens a minute", 429) : { say: `the summary of ${said(b).length > 400_000 ? "all" : "a part"}` }) });
	await h.fill();
	await fine(h, long);
	assert.match(h.last(), /the summary of all/, "pi waits and asks again");
});

test("a provider that refuses everything while older messages are summed up leaves them as they were", async (t) => {
	let wrong = false;
	const h = await hire(t, "sum-wrong-key", { every: () => (wrong ? refuse("Incorrect API key provided") : undefined) });
	await h.fill();
	wrong = true;
	const first = await h.say("a", long);
	assert.match(String(first.failed), /could not complete the turn/);
	assert.equal(first.asked, 2, "it is asked once more, for something harmless");
	wrong = false;
	await fine(h, "hello");
	assert.match(h.last(), /<summary>\\nthe summary/);
	assert.doesNotMatch(h.last(), /could not be summed up/);
});

test("a message too long for the model is left out, and its sender told", async (t) => {
	for (const [name, before] of [["first", []], ["later", ["hi"]]] as const) {
		const h = await hire(t, `giant-${name}`);
		await fine(h, ...before, `<message source="slack" reply_to="slack:sam"></message>\nbig ${words(230)}`);
		assert.match(h.last(), /reply_to=\\"slack:sam\\"><\/message>\\n\[This message is not shown: it is too long for the AI model\. Tell its sender/);
		assert.equal((await h.say("next", "hello")).asked, 1, "it stays left out");
	}
});

test("older messages are summed up before a new one is left out", async (t) => {
	const h = await hire(t, "giant-full");
	await h.fill();
	await fine(h, `big ${words(150)}`);
	assert.match(h.last(), /<summary>.*big word/);
	await fine(h, `bigger ${words(230)}`, "hello");
	assert.match(h.last(), /<summary>.*This message is not shown: it is too long.*hello/);
});

test("of two long messages and a short one, the older long one is summed up and the newer one left out", async (t) => {
	const looked = (b: Body) => (b.messages as Body[]).some((m) => m.role === "tool") || /<summary>/.test(said(b));
	let join = async () => {};
	const h = await hire(t, "giant-two", {
		tool: async () => { await join(); return "none"; }, answer: (b) => (looked(b) ? { say: "ok" } : { call: ["list_agents", {}] }),
		sum: (b) => ({ say: /alex word/.test(said(b)) ? "alex wrote a lot" : "the summary" }),
	});
	const c = await w.connect(t);
	join = async () => { for (const [id, text] of [["alex", `alex ${words(230)}`], ["kim", "kim is brief"], ["lee", `lee ${words(230)}`]] as const) await c.send({ type: "input", turn: "sam", scope: "org", input: { id, text } }); };
	await c.run(w.req(h.org, h.model, { org: "giant-two", id: "sam", scope: "org", text: "look" }));
	assert.deepEqual((await c.next(15_000))?.result, { failed: "", accepted: ["alex", "kim", "lee"] });
	assert.match(h.last(), /<summary>.*This message is not shown: it is too long/);
	assert.equal(h.last().match(/too long/g)?.length, 1);
	assert.ok(h.model.seen.some((b) => /kim is brief/.test(said(b))));
});

test("several long tool results in one round are left out until the rest fits", async (t) => {
	const looked = (b: Body) => (b.messages as Body[]).some((m) => m.role === "tool");
	const h = await hire(t, "giant-tools", { tool: () => words(90), answer: (b) => (looked(b) ? { say: "ok" } : { calls: Array.from({ length: 20 }, () => ["list_agents", {}]) }) });
	await fine(h, "look", "hello");
	const results = (h.model.seen.at(-1)!.messages as Body[]).filter((m) => m.role === "tool").map((m) => /too long/.test(m.content));
	assert.deepEqual([results.length, results.filter(Boolean).length], [20, 5]);
});

test("a long older message does not block a smaller model", async (t) => {
	let limit = LIMIT;
	const h = await hire(t, "giant-older", { limit: () => limit });
	await fine(h, "hi", `big ${words(150)}`);
	limit = 100_000;
	await fine(h, "hello", "and now?");
	assert.match(h.last(), /This message is not shown: it is too long for the AI model\.\].*hello/);
});

test("the hire's own long answer is left out when a smaller model cannot read it", async (t) => {
	let limit = LIMIT;
	const h = await hire(t, "own-answer", { limit: () => limit, answer: (b) => ({ say: /write a lot/.test(said(b)) && limit === LIMIT ? `my essay ${words(60)}` : "ok" }) });
	await fine(h, "write a lot");
	limit = 40_000;
	await fine(h, "hello", "and now?");
	assert.doesNotMatch(h.last(), /my essay/);
	assert.match(h.last(), /What you said here is not shown: it is too long.*hello.*and now/);
});
