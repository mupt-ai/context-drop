import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { type Body, orgServer, PNG, scriptedModel, workerFixture } from "./fakes.ts";
import { askWithout } from "../src/refused.ts";

const w = await workerFixture("shared");
const tag = (who: string) => `<message source="slack" sender="${who}" reply_to="slack:${who}"></message>\n`;
const RED = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC";
const image = [{ data: RED, mime_type: "image/png" }];
const refuse: { refuse: [number, object] } = { refuse: [400, { error: { message: "bad content" } }] };
const sent = (b: Body) => JSON.stringify(b.messages);
const users = (b: Body) => (b.messages as Body[]).filter((m) => m.role === "user").map((m) => JSON.stringify(m.content)).join("\n");

// Sam's job takes three steps. The others write during the first. bad says what the provider refuses.
async function job(t: TestContext, name: string, others: Body[], bad: (b: Body) => boolean, result = "result", limit = () => false) {
	t.after(() => w.forget(name, "ops"));
	const c = await w.connect(t), org = await orgServer(t, { list_agents: () => result });
	let steps = 0;
	const model = await scriptedModel(t, [async (b: Body) => {
		if (limit()) return { refuse: [429, { error: { message: "slow down" } }] as [number, object] };
		if (bad(b)) return refuse;
		if (steps++ === 0) for (const { id, ...m } of others) await c.send({ type: "input", turn: "sam", scope: "org", input: { id, text: `${tag(id)}${m.text}`, images: m.images } });
		return steps < 4 ? { call: ["list_agents", {}] as [string, object] } : { say: "done" };
	}]);
	const req = (id: string, text: string) => w.req(org, model, { org: name, id, scope: "org", text, model: { provider: "dari", model: "dari/routing", base_url: model.url } });
	await c.run(req("sam", `${tag("sam")}a long job`));
	const receipt = (await c.next(15000))?.result, asked = model.seen.length;
	c.socket.terminate();
	const later = (await w.turn(req("later", "status?"), t)).body;
	const lines = (await w.post("/v1/read", { ...req("x", ""), limit: 100 })).body.entries as Body[];
	return { org, receipt, asked, later, lines, laterAsked: model.seen.length - asked, last: model.seen.at(-1)! };
}
const good = { failed: "", accepted: [] };

for (const order of [["alex", "kim"], ["kim", "alex"]]) test(`work goes on without a refused image, ${order}`, async (t) => {
	const says: Record<string, Body> = { alex: { id: "alex", text: "what is wrong here?", images: image }, kim: { id: "kim", text: "a fine message" } };
	const r = await job(t, `image-${order[0]}`, order.map((id) => says[id]!), (b) => sent(b).includes(RED));
	assert.deepEqual([r.receipt, r.org.calls.length, r.asked, r.later, r.laterAsked], [{ failed: "", accepted: order }, 3, 5, good, 1]);
	assert.match(users(r.last), /what is wrong here\?.*An image here is not shown.*bad content.*Tell its sender/);
	assert.match(users(r.last), /a fine message/);
	assert.ok(r.org.calls.at(-1)!.seen.includes("alex"));
	assert.deepEqual(r.lines.filter((l) => l.role === "error").length, 1);
});

test("of two images, only the refused one is left out", async (t) => {
	const r = await job(t, "images", [{ id: "alex", text: "first", images: [{ data: PNG, mime_type: "image/png" }] }, { id: "kim", text: "second", images: image }], (b) => sent(b).includes(RED));
	assert.deepEqual([r.receipt?.failed, r.org.calls.length, r.asked, r.later], ["", 3, 6, good]);
	assert.ok(sent(r.last).includes(PNG) && /second.*An image here is not shown/.test(users(r.last)));
});

test("a refused text is left out, and its sender and place are kept", async (t) => {
	const r = await job(t, "text", [{ id: "alex", text: "BROKEN" }, { id: "kim", text: "a fine message" }], (b) => /BROKEN/.test(sent(b)));
	assert.deepEqual([r.receipt?.failed, r.org.calls.length, r.asked, r.later], ["", 3, 5, good]);
	assert.match(users(r.last), /sender=\\"alex\\" reply_to=\\"slack:alex\\"><\/message>\\n\[This message is not shown/);
	assert.match(users(r.last), /a fine message/);
	assert.ok(r.lines.some((l) => l.role === "user" && /BROKEN/.test(l.text)), "the log keeps what was refused");
	assert.ok(r.lines.some((l) => l.role === "error" && /bad content/.test(l.text)));
});

test("with two refused, everything new is left out and the work goes on", async (t) => {
	const r = await job(t, "two", [{ id: "alex", text: "BROKEN" }, { id: "kim", text: "a fine message" }, { id: "lee", text: "BROKEN" }], (b) => /BROKEN/.test(sent(b)));
	assert.deepEqual([r.receipt, r.org.calls.length, r.later], [{ failed: "", accepted: ["alex", "kim", "lee"] }, 3, good]);
	for (const who of ["alex", "kim", "lee"]) assert.match(users(r.last), new RegExp(`reply_to=\\\\"slack:${who}\\\\"></message>\\\\n\\[This message is not shown`));
	assert.match(users(r.last), /a long job/);
});

test("a refused tool result is left out", async (t) => {
	const r = await job(t, "tool", [], (b) => /BROKEN/.test(sent(b)), "BROKEN");
	assert.deepEqual([r.receipt, r.org.calls.length, r.later, r.laterAsked], [{ failed: "", accepted: [] }, 3, good, 1]);
	assert.match(sent(r.last), /This result is not shown/);
});

test("what is not about a message fails as before, and the next message gets past what was refused meanwhile", async (t) => {
	t.after(() => w.forget("not-content", "ops"));
	const org = await orgServer(t);
	let bad: (b: Body) => [number, string] | undefined = () => undefined;
	const model = await scriptedModel(t, [(b) => { const why = bad(b); return why ? { refuse: [why[0], { error: { message: why[1] } }] } : { say: "ok" }; }]);
	const say = async (id: string, text: string) => { const n = model.seen.length; return [(await w.turn(w.req(org, model, { org: "not-content", id, text }), t)).body.failed, model.seen.length - n]; };
	assert.deepEqual(await say("a", "hello"), ["", 1]);
	for (const [id, status] of [["b", 401], ["c", 402], ["d", 403]] as const) {
		bad = () => [status, "no"];
		assert.deepEqual(await say(id, "hi"), [`model_error: ${status}: {"message":"no"}`, 1]);
	}
	bad = () => [400, "credit balance is too low"];
	const [failed] = await say("e", "BROKEN");
	assert.equal(failed, 'model_error: 400: {"message":"credit balance is too low"}');
	bad = (b) => (/BROKEN/.test(sent(b)) ? [400, "bad content"] : undefined);
	assert.equal((await say("f", "still there?"))[0], "");
	assert.match(users(model.seen.at(-1)!), /hello[^]*hi[^]*not shown[^]*still there\?/);
	assert.deepEqual(await say("g", "and now?"), ["", 1]);
});

test("a rate limit while looking blames nobody", async (t) => {
	let refused = 0, limited = 0;
	const r = await job(t, "limited", [{ id: "kim", text: "a fine message" }, { id: "alex", text: "BROKEN" }], (b) => /BROKEN/.test(sent(b)) && ++refused > 0, "result", () => refused === 1 && limited++ === 0);
	assert.deepEqual([limited > 0, r.receipt?.failed, r.org.calls.length, r.later], [true, "", 3, good]);
	assert.match(users(r.last), /a fine message/);
	assert.equal(users(r.last).match(/is not shown/g)?.length, 1);
});

test("a turn cut off after something was left out goes on when it is given again", { timeout: 15000 }, async (t) => {
	t.after(() => w.forget("cut", "ops"));
	const held = Promise.withResolvers<void>(), called = Promise.withResolvers<void>();
	t.after(() => held.resolve());
	const org = await orgServer(t, { list_agents: async () => { called.resolve(); await held.promise; return "result"; } });
	const model = await scriptedModel(t, [(b) => (/BROKEN/.test(sent(b)) ? refuse : (b.messages as Body[]).some((m) => m.role === "tool") ? { say: "done" } : { call: ["list_agents", {}] })]);
	const req = w.req(org, model, { org: "cut", id: "sam", scope: "org", text: "BROKEN" });
	const c = await w.connect(t);
	await c.run(req);
	await called.promise;
	c.socket.terminate();
	held.resolve();
	assert.deepEqual((await w.turn(req, t)).body, good);
	assert.deepEqual([model.seen.length, users(model.seen.at(-1)!).includes("BROKEN")], [3, false]);
});

test("a message its sender's plan pays for is told what was refused", async (t) => {
	t.after(() => w.forget("plan", "ops"));
	const org = await orgServer(t), model = await scriptedModel(t, [(b) => (/BROKEN/.test(sent(b)) ? refuse : { say: "sorry" })]);
	const say = (id: string, text: string) => w.turn(w.req(org, model, { org: "plan", id, text, scope: id, sender_plan: true, tools: [] }), t);
	assert.deepEqual([(await say("one", "BROKEN")).body, model.seen.length], [good, 2]);
});

test("looking for what is refused takes ten seconds at most, then everything new is left out", async (t) => {
	t.mock.timers.enable({ apis: ["Date"] });
	const messages = Array.from({ length: 40 }, (_, i) => ({ role: "user" as const, content: i === 39 ? "BROKEN" : "fine", timestamp: i }));
	let asked = 0;
	const found = await askWithout(messages, "bad content", async (given) => { asked++; t.mock.timers.tick(3000); return { refused: JSON.stringify(given).includes("BROKEN") }; });
	assert.deepEqual([asked, found?.left.length], [5, 40]);
});
