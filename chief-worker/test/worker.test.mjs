import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, test } from "node:test";
import { listen, orgServer, scriptedModel } from "./fakes.mjs";

const dir = mkdtempSync(join(tmpdir(), "chief-worker-"));
process.env.CHIEF_WORKER_DIR = dir;
process.env.CHIEF_WORKER_TOKEN = "shared";
const { server: worker } = await import("../src/server.mjs");
const { forget } = await import("../src/session.mjs");

let url;
before(async () => {
	await new Promise((resolve) => worker.listen(0, "127.0.0.1", resolve));
	url = `http://127.0.0.1:${worker.address().port}`;
});
after(() => {
	worker.close();
	rmSync(dir, { recursive: true, force: true });
});

const post = async (path, body, token = "shared") => {
	const res = await fetch(url + path, { method: "POST", headers: { "X-Chief-Token": token, "Content-Type": "application/json" }, body: JSON.stringify(body) });
	return { status: res.status, body: await res.json() };
};

const tools = [
	{
		name: "list_agents",
		description: "List the agents.",
		schema: { type: "object", properties: { machine: { type: "string", description: "Only this machine" } } },
		safe: true,
	},
	{ name: "message_agent", description: "Message an agent.", schema: { type: "object", required: ["id", "text"], properties: { id: { type: "string" }, text: { type: "string" } } } },
];

const request = (org, model, extra = {}) => ({
	org,
	chief: "ops",
	id: "job-1",
	text: "who is working?",
	api: org.url,
	token: "cdh_test",
	model: { provider: "custom", model: "fake", base_url: model.url },
	key: "k",
	system: "You are a chief of staff.",
	tools,
	...extra,
});

test("a message runs the model, its tool calls reach the org server, and the conversation is in the log", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", { machine: "laptop" }] }, { say: "cc-1 is working" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post("/v1/turn", { ...request({ url: org.url }, model), org: "acme", api: org.url });
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.equal(res.body.failed, "");
	assert.deepEqual(org.calls.map((c) => [c.tool, c.args]), [["list_agents", { machine: "laptop" }]]);
	assert.ok(org.log.length > 0, "nothing was committed to the log");
	const sent = JSON.stringify(model.seen[0]);
	assert.match(sent, /You are a chief of staff/);
	assert.match(sent, /who is working\?/);
	assert.match(sent, /list_agents/);
	forget("acme", "ops");
});

test("a fresh instance carries on from the log alone, and read shows the conversation", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "first answer" }, { say: "second answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const base = { org: "acme2", api: org.url };
	assert.equal((await post("/v1/turn", { ...request({ url: org.url }, model), ...base })).body.failed, "");
	// This instance's files are lost.
	forget("acme2", "ops");
	const second = await post("/v1/turn", { ...request({ url: org.url }, model), ...base, id: "job-2", text: "and now?" });
	assert.equal(second.body.failed, "", JSON.stringify(second.body));
	const sentLast = JSON.stringify(model.seen.at(-1));
	assert.match(sentLast, /who is working\?/, "the second message did not see the first");
	assert.match(sentLast, /first answer/);
	forget("acme2", "ops");
	const read = await post("/v1/read", { org: "acme2", chief: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } });
	assert.equal(read.status, 200, JSON.stringify(read.body));
	assert.ok(read.body.entries.some((e) => e.role === "user" && e.text.includes("who is working?")), JSON.stringify(read.body.entries));
	assert.ok(read.body.entries.some((e) => e.role === "tool" && e.name === "list_agents" && e.result?.includes("laptop/cc-1")), JSON.stringify(read.body.entries));
	assert.ok(read.body.entries.some((e) => e.role === "assistant" && e.text === "second answer"));
	forget("acme2", "ops");
});

test("sending the same message twice runs it once", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "once" }, { say: "twice" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const req = { ...request({ url: org.url }, model), org: "acme3", api: org.url };
	await post("/v1/turn", req);
	const again = await post("/v1/turn", req);
	assert.equal(again.body.failed, "");
	assert.equal(model.seen.length, 1, "the model was asked twice for one message");
	forget("acme3", "ops");
});

test("a model that fails is reported as why the message got no answer", async (t) => {
	const org = await orgServer({});
	const { server, url: bad } = await listen((req, res) => {
		res.writeHead(401, { "Content-Type": "application/json" });
		res.end(JSON.stringify({ error: { message: "invalid x-api-key" } }));
	});
	t.after(() => (org.server.close(), server.close()));
	const res = await post("/v1/turn", { ...request({ url: org.url }, { url: bad }), org: "acme4", api: org.url });
	assert.equal(res.status, 200);
	assert.match(res.body.failed, /invalid x-api-key|401/);
	forget("acme4", "ops");
});

test("check tries a model with one prompt", async (t) => {
	const model = await scriptedModel([{ say: "OK" }]);
	t.after(() => model.server.close());
	const ok = await post("/v1/check", { model: { provider: "custom", model: "fake", base_url: model.url }, key: "k" });
	assert.deepEqual(ok.body, { failed: "" });
});

test("a call without the shared secret is refused, and a tool the server refuses is the model's to see", async (t) => {
	assert.equal((await post("/v1/check", {}, "wrong")).status, 401);
	const org = await orgServer({});
	const model = await scriptedModel([{ call: ["message_agent", { id: "x/y", text: "hi" }] }, (body) => ({ say: `told: ${JSON.stringify(body.messages.at(-1)).slice(0, 200)}` })]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post("/v1/turn", { ...request({ url: org.url }, model), org: "acme5", api: org.url });
	assert.equal(res.body.failed, "");
	assert.match(JSON.stringify(model.seen.at(-1)), /you were not given message_agent/);
	forget("acme5", "ops");
});

test("a log another worker has written to stops the message, and the caller is told", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "never" }]);
	t.after(() => (org.server.close(), model.server.close()));
	// Another instance has already written the log's first place.
	org.log.push({ seq: 1, id: "other", data: "[]" });
	org.hideFromOpen();
	const res = await post("/v1/turn", { ...request({ url: org.url }, model), org: "acme6", api: org.url });
	assert.equal(res.status, 409, JSON.stringify(res.body));
	assert.equal(res.body.written, true);
	forget("acme6", "ops");
});
