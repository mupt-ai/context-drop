import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { type Body, orgServer, scriptedModel, workerFixture } from "./fakes.ts";

const w = await workerFixture("shared");
const at = (n: number) => new Date(Date.UTC(2026, 0, 1) + n * 1000).toISOString();
const line = (n: number, text = `old ${n}.`, more: Body = {}) => ({ at: at(n), in: "slack:D1", text, ...more });
const said = (b: Body) => JSON.stringify(b.messages);
const isSummary = (b: Body) => /context summarization assistant/.test(JSON.stringify(b.messages[0]));
const count = (text: string, what: string) => text.split(what).length - 1;

async function hire(t: TestContext, name: string, answer: (b: Body) => object = () => ({ say: "ok" }), refuseCommit?: () => boolean) {
	t.after(() => w.forget(name, "ops"));
	const org = await orgServer(t, { send: () => "sent" }, { pageSize: 1000, refuseCommit });
	const model = await scriptedModel(t, [(b: Body) => answer(b)]);
	const req = (id: string, more: Body = {}) => w.req(org, model, { org: name, id, scope: "org", text: `${id} asks`, tools: [], ...more });
	return { org, model, req, turn: (id: string, more?: Body) => w.turn(req(id, more), t, 40_000), last: () => said(model.seen.at(-1)!) };
}

test("what was said in older chats comes in ahead of the first message, once", async (t) => {
	const h = await hire(t, "older-once");
	const older = [line(1, "from Ada"), line(2, "for Ada", { you: true, to: "slack:D1" }), ...Array.from({ length: 6 }, (_, i) => line(3 + i, `old ${3 + i}. ${"word ".repeat(3000)}`))];
	assert.deepEqual((await h.turn("a", { older })).body, { failed: "", accepted: [], brought_in: true });
	const given = (h.model.seen[0]!.messages as Body[]).filter((m) => m.role === "user").map((m) => JSON.stringify(m.content));
	assert.equal(given.length, 4, "it comes in several parts, and then the message");
	assert.match(given[0]!, /from Ada.*slack:D1.*for Ada/);
	assert.match(given[3]!, /a asks/);
	// The receipt was lost, so the server sends it again, by now without one of the people.
	assert.equal((await h.turn("b", { older: older.slice(1) })).body.brought_in, true);
	assert.deepEqual((await h.turn("c")).body, { failed: "", accepted: [] });
	for (const what of ["from Ada", ...older.slice(2).map((l) => l.text.slice(0, 6))]) assert.equal(count(h.last(), what), 1, what);
});

test("a worker that stops half way goes on from there", async (t) => {
	let commits = 0, stop = Infinity;
	const h = await hire(t, "older-half", undefined, () => ++commits > stop);
	const older = Array.from({ length: 8 }, (_, i) => line(i, `old ${i}. ${"word ".repeat(7000)}`));
	await h.turn("warm");
	stop = commits + 4;
	assert.equal((await h.turn("a", { older })).status, 409);
	const half = older.filter((l) => h.org.holds(l.text.slice(0, 6))).length;
	assert.ok(half > 0 && half < 8, `wrote ${half}`);
	stop = Infinity;
	w.forget("older-half", "ops");
	assert.equal((await h.turn("a", { older })).body.brought_in, true);
	for (const l of older) assert.equal(count(h.last(), l.text.slice(0, 6)), 1, l.text.slice(0, 6));
	assert.ok(h.last().indexOf("old 7.") < h.last().indexOf("a asks"));
});

test("a turn that began without the older chats is not given them in the middle", async (t) => {
	let cut = false;
	const h: Awaited<ReturnType<typeof hire>> = await hire(t, "older-late", undefined, () => cut && h.org.holds("a asks"));
	await h.turn("warm");
	cut = true;
	assert.equal((await h.turn("a")).status, 409);
	cut = false;
	w.forget("older-late", "ops");
	assert.deepEqual((await h.turn("a", { older: [line(1)] })).body, { failed: "", accepted: [] });
	assert.equal((await h.turn("b", { older: [line(1)] })).body.brought_in, true);
	assert.match(h.last(), /a asks.*old 1\..*b asks/);
});

test("nobody is shown older chats as part of their own conversation", async (t) => {
	const h = await hire(t, "older-own"), ada = { person: "ada", since: "1", to: "console" };
	await h.turn("a1", { by: ada });
	await h.turn("a2", { by: ada, older: [line(1, "bob in private")] });
	assert.match(h.last(), /bob in private/);
	const read = async (extra: Body) => (await w.post("/v1/read", h.req("x", extra))).body.entries.map((e: Body) => e.text);
	assert.deepEqual(await read({ own: { person: "ada", since: "1" } }), ["a1 asks", "ok", "a2 asks", "ok"]);
});

test("more than the model can read is summed up, but for the latest", async (t) => {
	const tokens = (b: Body) => Math.ceil(said(b).length / 4);
	const h = await hire(t, "older-long", (b) => tokens(b) > 200_000 ? { refuse: [400, { error: { message: "This model's maximum context length is 200000 tokens." } }] } : { say: isSummary(b) ? "the summary" : "ok", prompt: tokens(b) });
	const older = Array.from({ length: 100 }, (_, i) => line(i, `old ${i}. ${"word ".repeat(2000)}`));
	assert.deepEqual((await h.turn("a", { older })).body, { failed: "", accepted: [], brought_in: true });
	assert.match(h.last(), /the summary.*old 99\..*a asks/);
	assert.doesNotMatch(h.last(), /old 1\./);
	assert.ok(h.model.seen.some((b) => isSummary(b) && /old 1\./.test(said(b))));
	assert.equal((await h.turn("b")).body.failed, "");
});

test("an older chat the provider refuses is left out, and nobody is told of it", async (t) => {
	const h = await hire(t, "older-refused", (b) => (/BROKEN/.test(said(b)) ? { refuse: [400, { error: { message: "bad content" } }] } : { say: "ok" }));
	assert.equal((await h.turn("a", { older: [line(1, "BROKEN"), line(2)] })).body.failed, "");
	assert.match(h.last(), /A part of what was said in your older chats is not shown: the AI provider refused it\.\].*a asks/);
	assert.doesNotMatch(h.last(), /Tell its sender/);
});

test("a log is read for what was said in it, up to a length", async (t) => {
	const h = await hire(t, "older-read", (b) => (/tool_call_id/.test(said(b)) ? { say: "done" } : { calls: [["send", { to: "slack:D1", text: "hello Ada" }], ["list_agents", {}]] }));
	const tools = [{ name: "send", description: "", schema: { type: "object" } }, { name: "list_agents", description: "", schema: { type: "object" } }];
	await h.turn("a", { tools });
	const read = async (extra: Body) => (await w.post("/v1/read", h.req("x", extra))).body.entries.map((e: Body) => e.text ?? e.name);
	assert.deepEqual(await read({ said: 1000 }), ["a asks", "send", "done"]);
	assert.deepEqual(await read({ said: 5 }), ["done"]);
});
