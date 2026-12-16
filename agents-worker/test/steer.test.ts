import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, test } from "node:test";
import type { AddressInfo } from "node:net";
import { orgServer, scriptedModel } from "./fakes.ts";

// A request or response body: whatever JSON the worker sent.
// biome-ignore lint: untyped JSON
type Body = Record<string, any>;
type Url = { url: string };

const dir = mkdtempSync(join(tmpdir(), "agents-worker-steer-"));
process.env.AGENTS_WORKER_DIR = dir;
process.env.AGENTS_WORKER_TOKEN = "shared";
process.env.AGENTS_WORKER_STEER_MS = "10";
const { server: worker } = await import("../src/server.ts");
const { forget } = await import("../src/session.ts");

let url = "";
before(async () => {
	await new Promise((resolve) => worker.listen(0, "127.0.0.1", () => resolve(undefined)));
	url = `http://127.0.0.1:${(worker.address() as AddressInfo).port}`;
});
after(() => {
	worker.close();
	rmSync(dir, { recursive: true, force: true });
});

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
			// It comes while the tool runs, and the tool ends only once the conversation took it and the worker, asking
			// again, says it has it.
			org.steers.push({ id: "job-2", text: "also check the build" });
			await until(() => org.holds("also check the build") && org.steerCalls.some((c) => c.have.includes("job-2")));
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
	assert.ok(org.steerCalls.every((c) => c.turn === "job-1"));
	forget("steer-mid", "ops");
});

test("a message steered in, then given a turn of its own by a server that did not hear, reaches the model once", async (t) => {
	const org = await orgServer({});
	org.steers.push({ id: "job-2", text: "one more thing" });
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
	org.steers.push({ id: "job-2", text: "and the deploy?" });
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
	org.steers.push({ id: "job-2", text: "not for this turn" });
	const model = await scriptedModel([{ say: "done" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post(request("steer-closed", org, model, { steer_until: undefined }));
	assert.deepEqual(res.body, { failed: "", steered: [] });
	assert.equal(org.steerCalls.length, 0);
	assert.ok(!org.holds("not for this turn"));
	forget("steer-closed", "ops");
});
