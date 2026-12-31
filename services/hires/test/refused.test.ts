import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { type Body, orgServer, PNG, scriptedModel, workerFixture } from "./fakes.ts";
import { OLDER } from "../src/older.ts";
import { applied, askShorter, askWithout } from "../src/refused.ts";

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
	assert.match(users(r.last), /what is wrong here\?.*An image here is not shown.*Tell its sender/);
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
	assert.ok(r.lines.some((l) => l.role === "error" && /left out/.test(l.text)));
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
	const found = await askWithout(messages, async (left) => { asked++; t.mock.timers.tick(3000); const refused = JSON.stringify(applied(messages, left)).includes("BROKEN"); return { ok: !refused, refused, tooLong: false }; });
	assert.deepEqual([asked, found?.left.length], [5, 40]);
});

// A hire with a memory, whose provider starts to refuse some of it, as after a switch to another one.
async function switched(t: TestContext, name: string, texts: string[], bad: (b: Body) => boolean, extra: (i: number) => Body = () => ({})) {
	t.after(() => w.forget(name, "ops"));
	const org = await orgServer(t, {}, { pageSize: 1000 });
	let on = false;
	const model = await scriptedModel(t, [(b) => (on && bad(b) ? refuse : { say: `ok to ${(b.messages as Body[]).filter((m) => m.role === "user").length}` })]);
	const say = async (id: string, text: string, more: Body = {}) => {
		const from = model.seen.length;
		return [(await w.turn(w.req(org, model, { org: name, id, scope: "org", text, tools: [], model: { provider: "dari", model: "dari/routing", base_url: model.url }, ...more }), t)).body.failed, model.seen.length - from];
	};
	for (const [i, text] of texts.entries()) await say(`old-${i}`, text, extra(i));
	on = true;
	const first = await say("new", "a new message");
	return { first, next: await say("next", "and now?"), last: users(model.seen.at(-1)!), all: sent(model.seen.at(-1)!), org, model };
}

test("an older message that a new provider refuses is left out, and stays out", async (t) => {
	const r = await switched(t, "older", ["one", "BROKEN", "three"], (b) => /BROKEN/.test(sent(b)));
	assert.deepEqual([r.first[0], r.next], ["", ["", 1]]);
	assert.match(r.last, /one.*\n.*This message is not shown: the AI provider refused it\.\]".*\n.*three.*\n.*a new message.*\n.*and now/s);
});

test("an older answer that a new provider refuses is left out", async (t) => {
	const r = await switched(t, "older-said", ["one", "two"], (b) => /ok to 1/.test(sent(b)));
	assert.deepEqual([r.first[0], r.next], ["", ["", 1]]);
	assert.match(r.all, /one.*What you said here is not shown.*two.*ok to 2/);
});

test("a provider that takes no images gets the memory without them, new and old", async (t) => {
	const r = await switched(t, "older-images", ["one", "two", "three"], (b) => /image_url/.test(sent(b)), () => ({ images: image }));
	assert.deepEqual([r.first[0], r.next], ["", ["", 1]]);
	assert.match(r.last, /one.*An image here.*two.*An image here.*three.*An image here.*a new message/s);
});

test("a refusal that is about no message leaves nothing out", async (t) => {
	let on = true;
	const r = await switched(t, "all-refused", ["one", "two"], () => on);
	assert.match(String(r.first[0]), /could not complete the turn/);
	on = false;
	assert.equal(r.org.holds("not shown"), false);
});

test("a provider that quotes what it refuses does not get it back in the note", async (t) => {
	t.after(() => w.forget("echo", "ops"));
	const org = await orgServer(t), model = await scriptedModel(t, [(b) => (/BROKEN/.test(sent(b)) ? { refuse: [400, { error: { message: "invalid input: BROKEN" } }] } : { say: "ok" })]);
	const say = async (id: string, text: string) => (await w.turn(w.req(org, model, { org: "echo", id, text, scope: "org" }), t)).body.failed;
	assert.deepEqual([await say("a", "BROKEN"), await say("b", "good")], ["", ""]);
	const lines = (await w.post("/v1/read", { ...w.req(org, model, { org: "echo", scope: "org" }), limit: 100 })).body.entries as Body[];
	assert.ok(lines.some((l) => l.role === "error" && /left out/.test(l.text) && !/BROKEN/.test(l.text)), "Activity omits provider text");
});

test("the hire's own summary, and its older chats, are left out only when nothing else will do", async () => {
	const user = (content: string) => ({ role: "user" as const, content, timestamp: 1 });
	const summary = user("The conversation history before this point was compacted into the following summary:\n\n<summary>\nCODEWORD\n</summary>");
	const ask = (messages: ReturnType<typeof user>[], bad: RegExp) => askWithout(messages, async (left) => {
		const refused = bad.test(JSON.stringify(applied(messages, left)));
		return { ok: !refused, refused, tooLong: false };
	});
	const kept = async (messages: ReturnType<typeof user>[], bad: RegExp) => { const found = await ask(messages, bad); return found && applied(messages, found.left).map((m) => !/not shown/.test(JSON.stringify(m))); };
	assert.deepEqual(await kept([summary, user("BROKEN"), user("fine")], /BROKEN/), [true, false, true]);
	assert.deepEqual(await kept([summary, user("BROKEN"), user("BROKEN")], /BROKEN/), [true, false, false]);
	assert.deepEqual(await kept([summary, user(`${OLDER}\nold`), user("BROKEN"), user("BROKEN")], /BROKEN/), [true, true, false, false]);
	assert.deepEqual(await kept([summary, user("fine")], /CODEWORD/), [false, true]);
	assert.deepEqual(await kept([summary, user("BROKEN")], /CODEWORD|BROKEN/), [false, false]);
	assert.deepEqual(await kept([summary, user("fine")], /./), undefined);
});

test("slow refusals of long requests still leave room for short messages", async (t) => {
	t.mock.timers.enable({ apis: ["Date"] });
	const messages = Array.from({ length: 20 }, (_, i) => ({ role: "user" as const, content: i < 6 ? "long ".repeat(100) : "short", timestamp: i }));
	const sizes: number[] = [];
	await askShorter(messages, async (left) => {
		sizes.push(left.length);
		t.mock.timers.tick(4000);
		const tooLong = left.length < 6;
		return { ok: !tooLong, refused: false, tooLong };
	});
	assert.deepEqual(sizes, [1, 2, 3, 4, 8]);
});

test("a refusal quoting Bob's earlier words keeps them out of Ada's activity", async (t) => {
	const org = await orgServer(t, {}, { pageSize: 1000 });
	const model = await scriptedModel(t, [{ say: "ok" }, (b) => /private phrase/.test(sent(b)) ? { refuse: [400, { error: { message: "refused private phrase" } }] } : { say: "done" }]);
	const base = { org: "quoted", scope: "org", model: { provider: "dari", model: "dari/routing", base_url: model.url } };
	t.after(() => w.forget(base.org, "ops"));
	for (const [person, text] of [["bob", "private phrase"], ["ada", "hello"]] as const) {
		const res = await w.turn(w.req(org, model, { ...base, id: person, text, by: { person, since: "1", to: "console" } }), t);
		assert.equal(res.body.failed, "");
	}
	const res = await w.post("/v1/read", { ...base, agent: "ops", api: org.url, token: "cdh_test", own: { person: "ada", since: "1" } });
	assert.match(JSON.stringify(res.body.entries), /something from earlier/);
	assert.doesNotMatch(JSON.stringify(res.body.entries), /private phrase/);
});

test("refusals after compaction hide text of uncertain authorship", async () => {
	const { leaveOut } = await import("../src/agent.ts");
	let earlier = false;
	const root = {
		context: async () => ({ entries: [{ kind: "pi.compaction", id: "summary" }], contributions: [[]] }),
		submit: async (write: { entry: { data: { earlier: boolean } } }) => { earlier = write.entry.data.earlier; },
	};
	await leaveOut(root as unknown as Parameters<typeof leaveOut>[0], "compacted-turn", [], "prior sender's text");
	assert.equal(earlier, true);
});

test("a provider error cannot quote another sender in Activity or Failed, including replay", async t => {
	const org = await orgServer(t, {}, { pageSize: 1000 });
	const model = await scriptedModel(t, [{ say: "ok" }, { refuse: [403, { error: { message: "Request blocked by policy: 'private phrase'" } }] }]);
	const base = { org: "error-privacy", scope: "org", model: { provider: "dari", model: "dari/routing", base_url: model.url } };
	t.after(() => w.forget(base.org, "ops"));
	for (const [person, text] of [["bob", "private phrase"], ["ada", "hello"], ["ada", "hello"]] as const) {
		const res = await w.turn(w.req(org, model, { ...base, id: person, text, by: { person, since: "1", to: "console" } }), t);
		assert.equal(res.status, 200);
		assert.equal(res.body.failed, person === "bob" ? "" : "The AI provider could not complete the turn.");
	}
	assert.equal(model.seen.length, 2);
	for (const own of [undefined, { person: "ada", since: "1" }]) {
		const res = await w.post("/v1/read", { ...base, agent: "ops", api: org.url, token: "cdh_test", own });
		const errors = res.body.entries.filter((line: Body) => line.role === "error");
		assert.deepEqual(errors.map((line: Body) => line.text), ["The AI provider could not complete the turn."]);
	}
});
