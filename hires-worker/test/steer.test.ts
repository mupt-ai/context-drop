import assert from "node:assert/strict";
import { type SubmissionId, MemoryStorage } from "@earendil-works/pi-durable";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import { createModels } from "@earendil-works/pi-ai";
import { Harness, createRegistry } from "@earendil-works/pi-durable";
import { JournalStorage, openCopy } from "../src/journal.ts";
import { LogFake } from "./testlog.ts";
import { admission, receive } from "../src/steer.ts";
import { after, before, test } from "node:test";
import type { AddressInfo } from "node:net";
import { orgServer, scriptedModel } from "./fakes.ts";

// A request or response body: whatever JSON the worker sent.
// biome-ignore lint: untyped JSON
type Body = Record<string, any>;
type Url = { url: string };

process.env.AGENTS_WORKER_TOKEN = "shared";
process.env.AGENTS_WORKER_STEER_MS = "60000"; // the old poll cadence cannot satisfy these tests
const { server: worker } = await import("../src/server.ts");
const { forget } = await import("../src/session.ts");

let url = "";
before(async () => {
	await new Promise((resolve) => worker.listen(0, "127.0.0.1", () => resolve(undefined)));
	url = `http://127.0.0.1:${(worker.address() as AddressInfo).port}`;
});
after(() => worker.close());

const post = async (body: Body) => {
	const res = await fetch(`${url}/v1/turn`, { method: "POST", headers: { "X-Agents-Token": "shared", "Content-Type": "application/json" }, body: JSON.stringify(body) });
	return { status: res.status, body: (await res.json()) as Body };
};

const tools = [{ name: "list_agents", description: "List the agents.", schema: { type: "object", properties: {} }, safe: true }];

const request = (org: string, server: Url, model: Url, extra: Body = {}) => ({
	org,
	agent: "ops",
	id: "job-1",
	text: "who is working?",
	api: server.url,
	token: "cdh_test",
	model: { provider: "custom", model: "fake", base_url: model.url },
	key: "k",
	system: "You are the ops agent.",
	tools,
	steer_until: Date.now() + 60_000,
	...extra,
});

async function until(ok: () => boolean) {
	const deadline = Date.now() + 10_000;
	while (!ok()) {
		if (Date.now() > deadline) throw new Error("timed out");
		await new Promise((r) => setTimeout(r, 5));
	}
}

// The user messages of a request to the model, in order.
const userTexts = (body: Body) =>
	(body.messages as Body[]).filter((m) => m.role === "user").map((m) => (typeof m.content === "string" ? m.content : JSON.stringify(m.content)));

test("a message that comes mid-turn joins the running work after its tool round, and the turn names it", async (t) => {
	const org = await orgServer({
		list_agents: async () => {
			// It comes while the tool runs, and the tool ends only once the journal shows that pi-durable admitted it.
			org.offer({ id: "job-2", text: "also check the build" });
			await until(() => org.holds("also check the build"));
			return "laptop/cc-1 working";
		},
	});
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "cc-1 is working, and the build is green" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-mid", org, model));
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.deepEqual(res.body, { failed: "", steered: ["job-2"] });
	assert.equal(model.seen.length, 2, "the message that joined started a run of its own");
	const last = model.seen[1].messages as Body[];
	assert.equal(last.at(-1)?.role, "user", JSON.stringify(last));
	assert.match(JSON.stringify(last.at(-1)), /also check the build/);
	assert.equal(last.at(-2)?.role, "tool", "the message was not placed after the tool round");
	assert.deepEqual(org.steerCalls, [{ turn: "job-1", have: [] }]);
	forget("steer-mid", "ops");
});

test("a message steered in, then given a turn of its own by a server that did not hear, reaches the model once", async (t) => {
	const org = await orgServer({});
	org.offer({ id: "job-2", text: "one more thing" });
	// The model answers the turn's message only once the steer is queued behind it: the steer then starts a run.
	const model = await scriptedModel([
		async () => {
			await until(() => org.holds("one more thing"));
			return { say: "first" };
		},
		{ say: "second" },
	]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-race", org, model));
	assert.deepEqual(res.body, { failed: "", steered: ["job-2"] });
	assert.equal(model.seen.length, 2);
	org.steers.length = 0;
	const again = await post(request("steer-race", org, model, { id: "job-2", text: "one more thing", steer_until: undefined }));
	assert.deepEqual(again.body, { failed: "", steered: [] });
	assert.equal(model.seen.length, 2, "the model was given the message twice");
	assert.equal(userTexts(model.seen[1]).filter((u) => u.includes("one more thing")).length, 1);
	forget("steer-race", "ops");
});

test("a message left queued behind a run that fails is taken back unseen, and its own turn gives it to the model", async (t) => {
	const org = await orgServer({});
	org.offer({ id: "job-2", text: "and the deploy?" });
	let failing = true;
	const model = await scriptedModel([
		async () => {
			if (!failing) return { say: "the deploy is done" };
			await until(() => org.holds("and the deploy?"));
			return { refuse: [401, { error: { message: "invalid x-api-key" } }] };
		},
	]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-failed", org, model));
	assert.match(res.body.failed, /invalid x-api-key|401/);
	assert.deepEqual(res.body.steered, [], "a message the model never saw was said to have joined the turn");
	failing = false;
	org.steers.length = 0;
	const own = await post(request("steer-failed", org, model, { id: "job-2", text: "and the deploy?", steer_until: undefined }));
	assert.deepEqual(own.body, { failed: "", steered: [] });
	const sent = userTexts(model.seen.at(-1) as Body);
	assert.equal(sent.filter((u) => u.includes("and the deploy?")).length, 1, JSON.stringify(sent));
	forget("steer-failed", "ops");
});

test("a turn on a server that hands out no messages runs as before", async (t) => {
	const org = await orgServer({ list_agents: async () => (await until(() => org.steerCalls.length > 0), "laptop/cc-1 working") });
	org.noSteering();
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "done" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-old", org, model));
	assert.deepEqual(res.body, { failed: "", steered: [] });
	assert.equal(org.steerCalls.length, 1, "the worker kept asking a server that has no messages to hand out");
	forget("steer-old", "ops");
});

test("a turn not opened to other messages asks for none", async (t) => {
	const org = await orgServer({});
	org.offer({ id: "job-2", text: "not for this turn" });
	const model = await scriptedModel([{ say: "done" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-closed", org, model, { steer_until: undefined }));
	assert.deepEqual(res.body, { failed: "", steered: [] });
	assert.equal(org.steerCalls.length, 0);
	assert.ok(!org.holds("not for this turn"));
	forget("steer-closed", "ops");
});

// Copy only the commits a replacement worker would see, first with B queued,
// then after A's answer committed and B's model call started. No warm copy.
for (const phase of ["queued", "active"] as const) {
	test(`cold restart with B ${phase} waits for B from the durable journal and never places it twice`, async (t) => {
		const org = await orgServer();
		const cold = await orgServer();
		org.offer({ id: "job-2", text: "check the build" });
		const first = await scriptedModel([
			async () => {
				await until(() => org.holds("check the build"));
				if (phase === "queued") cold.log.push(...org.log);
				return { say: "first" };
			},
			() => {
				if (phase === "active") cold.log.push(...org.log);
				return { say: "second" };
			},
		]);
		const model = await scriptedModel([async (body) => {
			await new Promise((resolve) => setTimeout(resolve, 30));
			return { say: userTexts(body).some((s) => s.includes("check the build")) ? "build green" : "first" };
		}]);
		const name = `restart-${phase}`;
		t.after(() => {
			for (const fake of [org, cold, first, model]) fake.server.close();
			forget(name, "ops");
		});
		const expected = { failed: "", steered: ["job-2"] };
		assert.deepEqual((await post(request(name, org, first))).body, expected);
		forget(name, "ops");
		assert.equal((await post(request(name, cold, model))).status, 500, "resumed without authorization");
		const paid = request(name, cold, model, { sender_plan: true, steer_replay: ["job-2"] });
		assert.equal((await post(paid)).status, 500, "resumed another input on the sender’s plan");
		assert.equal(model.seen.length, 0);
		const retry = request(name, cold, model, { steer_replay: ["job-2"] });
		assert.deepEqual((await post(retry)).body, expected);
		assert.ok(cold.holds("build green"), "turn returned before B's answer committed");
		forget(name, "ops");
		assert.deepEqual((await post(retry)).body, expected);
		assert.ok(cold.steerCalls.every((call) => call.have.includes("job-2")));
		assert.equal(model.seen.flatMap(userTexts).filter((s) => s.includes("check the build")).length, 1);
	});
}

test("sender-paid turns ignore steering even when a deadline is supplied", async (t) => {
	const org = await orgServer();
	org.offer({ id: "job-2", text: "not on this plan" });
	const model = await scriptedModel([async () => {
		await new Promise((resolve) => setTimeout(resolve, 50));
		return { say: "done" };
	}]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("sender", org, model, { sender_plan: true, steer_replay: ["job-2"] }));
	assert.deepEqual(res.body, { failed: "", steered: [] });
	assert.equal(org.steerCalls.length, 0);
	forget("sender", "ops");
});

test("a long chain of withdrawals finds the next ID in bounded reads and reuses it on replay", async () => {
	const storage = new MemoryStorage();
	const id = await storage.mintId<SubmissionId>();
	for (const count of [1, 49, 50, 51, 100_000]) {
		for (const replay of [false, true]) {
			let reads = 0;
			const next = await admission({
				async submissionByRequest(conversationId, requestId) {
					assert.ok(++reads < 40);
					const i = Number(requestId.split("~")[1] ?? 0);
					const base = { id, conversationId, requestId, type: "input" as const };
					if (i < count) return { ...base, status: "unanswered", reason: "aborted" };
					if (i === count && replay) return { ...base, status: "queued" };
				},
			}, "job");
			assert.equal(next.requestId, `job~${count}`);
			assert.equal(!!next.record, replay);
		}
	}
});

test("input conversion cannot admit a message past the deadline", async (t) => {
	const org = await orgServer();
	t.after(() => { org.server.close(); });
	org.offer({ id: "job-2", text: "too late" });
	const log = new LogFake();
	const storage = new JournalStorage(await openCopy(log), log);
	const harness = await Harness.open(storage, { models: createModels(), registry: createRegistry() }, ctx);
	t.after(() => harness.close(ctx));
	const root = await harness.root(ctx);
	const submit = t.mock.method(root, "submit");
	const req = request("cutoff", org, org);
	let converted = false;
	const controller = new AbortController();
	const stream = receive(req, root, storage, { requestId: req.id, joined: new Map(), until: req.steer_until }, async (s) => {
		t.mock.method(Date, "now", () => req.steer_until);
		converted = true;
		return s.text;
	}, controller.signal, Promise.resolve(), () => {});
	try {
		await until(() => converted);
		controller.abort();
		await stream;
		assert.equal(submit.mock.callCount(), 0);
	} finally {
		controller.abort();
	}
});

test("two follow-ups keep their order and receipts across a cold retry", async (t) => {
	const org = await orgServer({
		list_agents: async () => {
			org.offer({ id: "job-2", text: "second" }, { id: "job-3", text: "third" });
			await until(() => org.holds("third"));
			return "working";
		},
	});
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "answered second" }, { say: "answered third" }]);
	const req = request("ordered", org, model);
	t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
	const expected = { failed: "", steered: ["job-2", "job-3"] };
	assert.deepEqual((await post(req)).body, expected);
	assert.deepEqual(userTexts(model.seen.at(-1)!), [req.text, "second", "third"]);
	const calls = model.seen.length;
	forget(req.org, req.agent);
	assert.deepEqual((await post({ ...req, steer_replay: expected.steered })).body, expected);
	assert.equal(model.seen.length, calls);
});


test("a fast tool round does not wait for an in-flight stream connection or poll", async (t) => {
	const org = await orgServer({ list_agents: () => "here" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "done" }]);
	const req = request("fast-empty", org, model);
	t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
	assert.deepEqual((await post(req)).body, { failed: "", steered: [] });
	assert.equal(model.seen.length, 2);
	assert.deepEqual(org.polls, []);
	assert.equal(org.steerCalls.length, 1);
});

// The next model request must include a push even when the individual tool doesn't
// wait for its durable admission. Siblings all finish before the batch boundary.
for (const parallel of [false, true]) {
	test(`push at the next ${parallel ? "parallel batch" : "individual tool"} boundary`, async (t) => {
		const org = await orgServer({ list_agents: () => "fast result", sibling: async () => {
			await until(() => org.holds("during tools"));
			return "sibling result";
		} });
		const model = await scriptedModel([async () => {
			await until(() => org.steerCalls.length === 1);
			org.offer({ id: "job-2", text: "during tools" });
			return { calls: parallel ? [["list_agents", {}], ["sibling", {}]] : [["list_agents", {}]] };
		}, { say: "done" }]);
		const req = request(`boundary-${parallel}`, org, model, { tools: [...tools, { ...tools[0], name: "sibling" }] });
		t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
		assert.deepEqual((await post(req)).body, { failed: "", steered: ["job-2"] });
		assert.equal(model.seen.length, 2);
		const continuation = model.seen[1].messages;
		assert.match(JSON.stringify(continuation.at(-1)), /during tools/);
		assert.deepEqual(continuation.slice(parallel ? -3 : -2, -1).map((m: Body) => m.role), parallel ? ["tool", "tool"] : ["tool"]);
		assert.deepEqual(org.polls, []);
		assert.equal(org.steerCalls.length, 1);
	});
}

test("an idle stream makes no polls; after disconnect a durable cursor catches up once", async (t) => {
	const org = await orgServer({ list_agents: async () => {
		await until(() => org.steerCalls.length === 1);
		// Longer than the old default polling interval, with no new traffic.
		await new Promise((resolve) => setTimeout(resolve, 2_100));
		assert.deepEqual(org.steerCalls, [{ turn: "job-1", have: [] }]);
		assert.deepEqual(org.polls, []);
		const first = { id: "job-2", text: "before disconnect" };
		org.offer(first);
		await until(() => org.holds(first.text));
		org.disconnect();
		org.offer(first, { id: "job-3", text: "during disconnect" });
		await until(() => org.holds("during disconnect"));
		return "working";
	} });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "done" }]);
	const req = request("disconnect", org, model);
	t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
	assert.deepEqual((await post(req)).body, { failed: "", steered: ["job-2", "job-3"] });
	assert.deepEqual(org.steerCalls, [{ turn: "job-1", have: [] }, { turn: "job-1", have: ["job-2"] }]);
	assert.deepEqual(userTexts(model.seen[1]), [req.text, "before disconnect", "during disconnect"]);
	assert.deepEqual(org.polls, []);
});
