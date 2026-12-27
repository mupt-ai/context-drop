import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { after, before, test, type TestContext } from "node:test";
import { MemoryStorage, type SubmissionId } from "@earendil-works/pi-durable";
import { admission } from "../src/agent.ts";
import { forget } from "../src/session.ts";
import { connectAgent, orgServer, runAgentTurn, scriptedModel } from "./fakes.ts";

// A request or response body: whatever JSON the worker sent.
// biome-ignore lint: untyped JSON
type Body = Record<string, any>;
type Url = { url: string };

process.env.AGENTS_WORKER_TOKEN = "shared";
const { server: worker } = await import("../src/server.ts");

let endpoint = "";
before(async () => {
	await new Promise<void>((resolve) => worker.listen(0, "127.0.0.1", resolve));
	endpoint = `ws://127.0.0.1:${(worker.address() as AddressInfo).port}/v1/agent`;
});
after(() => worker.close());

const connect = (t: TestContext) => connectAgent(endpoint, "shared", t);
const tools = [{ name: "list_agents", description: "List the agents.", schema: { type: "object", properties: {} }, safe: true }];

const request = (org: string, server: Url, model: Url, extra: Body = {}) => ({
	org,
	agent: "ops",
	scope: "alpha",
	id: "job-1",
	text: "who is working?",
	api: server.url,
	token: "cdh_test",
	model: { provider: "custom", model: "fake", base_url: model.url },
	key: "k",
	system: "You are the ops agent.",
	tools,
	...extra,
});

async function until(ok: () => boolean) {
	const deadline = Date.now() + 10_000;
	while (!ok()) {
		if (Date.now() > deadline) throw new Error("timed out");
		await new Promise((r) => setTimeout(r, 5));
	}
}

const holds = (org: Awaited<ReturnType<typeof orgServer>>, text: string) => org.log.some((e) => e.data.includes(text));

// The user messages of a request to the model, in order.
const userTexts = (body: Body) =>
	(body.messages as Body[]).filter((m) => m.role === "user").map((m) => (typeof m.content === "string" ? m.content : JSON.stringify(m.content)));

test("a message steered in, then given a turn of its own by a server that did not hear, reaches the model once", async (t) => {
	const org = await orgServer({});
	let conn!: Awaited<ReturnType<typeof connect>>;
	// Offer while the model is running the primary input, and answer only once pi-durable has admitted it.
	const model = await scriptedModel([
		async () => {
			await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-2", text: "one more thing" } });
			await until(() => holds(org, "one more thing"));
			return { say: "first" };
		},
		{ say: "second" },
	]);
	t.after(() => (org.server.close(), model.server.close(), forget("steer-race", "ops")));
	conn = await connect(t);
	await conn.run(request("steer-race", org, model));
	const res = await conn.next();
	assert.equal(res?.status, 200, JSON.stringify(res));
	assert.deepEqual(res?.result, { failed: "", steered: ["job-2"] });
	assert.equal(model.seen.length, 2);
	const again = await runAgentTurn(endpoint, "shared", request("steer-race", org, model, { id: "job-2", text: "one more thing" }), t);
	assert.deepEqual(again.body, { failed: "", steered: [] });
	assert.equal(model.seen.length, 2, "the model was given the message twice");
	assert.equal(userTexts(model.seen[1]).filter((u) => u.includes("one more thing")).length, 1);
});

test("a message left queued behind a run that fails is taken back unseen, and its own turn gives it to the model", async (t) => {
	const org = await orgServer({});
	let conn!: Awaited<ReturnType<typeof connect>>;
	let failing = true;
	const model = await scriptedModel([
		async () => {
			if (!failing) return { say: "the deploy is done" };
			await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-2", text: "and the deploy?" } });
			await until(() => holds(org, "and the deploy?"));
			return { refuse: [401, { error: { message: "invalid x-api-key" } }] };
		},
	]);
	t.after(() => (org.server.close(), model.server.close(), forget("steer-failed", "ops")));
	conn = await connect(t);
	await conn.run(request("steer-failed", org, model));
	const res = await conn.next();
	assert.equal(res?.status, 200, JSON.stringify(res));
	assert.match(res?.result?.failed ?? "", /invalid x-api-key|401/);
	assert.deepEqual(res?.result?.steered, [], "a message the model never saw was said to have joined the turn");
	failing = false;
	const own = await runAgentTurn(endpoint, "shared", request("steer-failed", org, model, { id: "job-2", text: "and the deploy?" }), t);
	assert.deepEqual(own.body, { failed: "", steered: [] });
	const sent = userTexts(model.seen.at(-1) as Body);
	assert.equal(sent.filter((u) => u.includes("and the deploy?")).length, 1, JSON.stringify(sent));
});

// Copy only the commits a replacement worker would see at a clean tool-round
// boundary (no open provider invocation), first with B queued behind A, then
// after A finished and B became active. No warm copy.
for (const phase of ["queued", "active"] as const) {
	test(`cold restart with B ${phase} waits for B from the durable journal and never places it twice`, async (t) => {
		let conn!: Awaited<ReturnType<typeof connect>>;
		let toolStep = 0;
		const cold = await orgServer({ list_agents: () => "working" });
		const org = await orgServer({
			list_agents: async () => {
				toolStep++;
				if (toolStep === 1) {
					await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-2", text: "check the build" } });
					await until(() => holds(org, "check the build"));
					if (phase === "queued") cold.log.push(...org.log);
				} else if (phase === "active" && toolStep === 2) {
					cold.log.push(...org.log);
				}
				return "working";
			},
		});
		const first = await scriptedModel(
			phase === "queued"
				? [{ call: ["list_agents", {}] }, { say: "second" }]
				: [{ call: ["list_agents", {}] }, { call: ["list_agents", {}] }, { say: "second" }],
		);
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
		conn = await connect(t);
		await conn.run(request(name, org, first));
		const initial = await conn.next();
		assert.equal(initial?.status, 200, JSON.stringify(initial));
		assert.deepEqual(initial?.result, expected);
		assert.ok(cold.log.length > 0, "snapshot was not captured");

		const coldReq = (agent: string, extra: Body = {}) => request(name, cold, model, { agent, ...extra });
		assert.equal((await runAgentTurn(endpoint, "shared", coldReq("cold-unauth"), t)).status, 500, "resumed without authorization");
		assert.equal((await runAgentTurn(endpoint, "shared", coldReq("cold-paid", { sender_plan: true, steer_replay: ["job-2"] }), t)).status, 500, "resumed another input on the sender’s plan");
		assert.equal(model.seen.length, 0);

		const recovered = await runAgentTurn(endpoint, "shared", coldReq("cold-ok", { steer_replay: ["job-2"] }), t);
		assert.equal(recovered.status, 200, JSON.stringify(recovered));
		assert.deepEqual(recovered.body, expected);
		assert.ok(holds(cold, "build green"), "turn returned before B's answer committed");

		const replay = await runAgentTurn(endpoint, "shared", coldReq("cold-replay", { steer_replay: ["job-2"] }), t);
		assert.equal(replay.status, 200, JSON.stringify(replay));
		assert.deepEqual(replay.body, expected);
		assert.equal(model.seen.flatMap(userTexts).filter((s) => s.includes("check the build")).length, 1);
	});
}

test("a long chain of withdrawals finds the next ID in bounded reads and reuses it on replay", async () => {
	const storage = new MemoryStorage();
	const id = await storage.mintId<SubmissionId>();
	for (const count of [1, 49, 50, 51, 100_000]) {
		for (const replay of [false, true]) {
			let reads = 0;
			const next = await admission({
				async submissionByRequest(_conversationId, requestId) {
					assert.ok(++reads < 40);
					const i = Number(requestId.split("~")[1] ?? 0);
					const base = { id, conversationId: _conversationId, requestId, type: "input" as const };
					if (i < count) return { ...base, status: "unanswered", reason: "aborted" };
					if (i === count && replay) return { ...base, status: "queued" };
				},
			}, "job");
			assert.equal(next.requestId, `job~${count}`);
			assert.equal(!!next.record, replay);
		}
	}
});

test("two follow-ups keep their order and receipts across a cold retry", async (t) => {
	let conn!: Awaited<ReturnType<typeof connect>>;
	const org = await orgServer({
		list_agents: async () => {
			await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-2", text: "second" } });
			await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-3", text: "third" } });
			await until(() => holds(org, "third"));
			return "working";
		},
	});
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "answered second" }, { say: "answered third" }]);
	const req = request("ordered", org, model);
	t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
	const expected = { failed: "", steered: ["job-2", "job-3"] };
	conn = await connect(t);
	await conn.run(req);
	const res = await conn.next();
	assert.equal(res?.status, 200, JSON.stringify(res));
	assert.deepEqual(res?.result, expected);
	assert.deepEqual(userTexts(model.seen.at(-1)!), [req.text, "second", "third"]);
	const calls = model.seen.length;
	const replay = await runAgentTurn(endpoint, "shared", { ...req, agent: "ops-cold", steer_replay: expected.steered }, t);
	assert.equal(replay.status, 200, JSON.stringify(replay));
	assert.deepEqual(replay.body, expected);
	assert.equal(model.seen.length, calls);
});

// The next model request must include a push even when the individual tool
// finishes fast without waiting for durable admission.
test("push arrives before a fast individual tool finishes and joins at that tool boundary", async (t) => {
	let conn!: Awaited<ReturnType<typeof connect>>;
	const org = await orgServer({ list_agents: () => "fast result" });
	const model = await scriptedModel([
		async () => {
			await conn.send({ type: "offer", turn: "job-1", scope: "alpha", input: { id: "job-2", text: "during tools" } });
			return { call: ["list_agents", {}] };
		},
		{ say: "done" },
	]);
	const req = request("boundary-single", org, model);
	t.after(() => (org.server.close(), model.server.close(), forget(req.org, req.agent)));
	conn = await connect(t);
	await conn.run(req);
	const res = await conn.next();
	assert.equal(res?.status, 200, JSON.stringify(res));
	assert.deepEqual(res?.result, { failed: "", steered: ["job-2"] });
	assert.equal(model.seen.length, 2);
	const continuation = model.seen[1].messages;
	assert.match(JSON.stringify(continuation.at(-1)), /during tools/);
	assert.deepEqual(continuation.slice(-2, -1).map((m: Body) => m.role), ["tool"]);
});
