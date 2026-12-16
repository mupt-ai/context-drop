import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, test } from "node:test";
import { Sandbox } from "e2b";
import type { AddressInfo } from "node:net";
import { listen, orgServer, scriptedModel } from "./fakes.ts";

// A request or response body: whatever JSON the worker sent.
// biome-ignore lint: untyped JSON
type Body = Record<string, any>;
type Url = { url: string };

const dir = mkdtempSync(join(tmpdir(), "agents-worker-"));
process.env.AGENTS_WORKER_DIR = dir;
process.env.AGENTS_WORKER_TOKEN = "shared";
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

const post = async (path: string, body: Body, token = "shared") => {
	const res = await fetch(url + path, { method: "POST", headers: { "X-Agents-Token": token, "Content-Type": "application/json" }, body: JSON.stringify(body) });
	return { status: res.status, body: (await res.json()) as Body };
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

const request = (server: Url, model: Url, extra: Body = {}) => ({
	org: "acme",
	agent: "ops",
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

test("a message runs the model, its tool calls reach the org server, and the conversation is in the log", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", { machine: "laptop" }] }, { say: "cc-1 is working" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post("/v1/turn", request(org, model));
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.equal(res.body.failed, "");
	assert.deepEqual(org.calls.map((c) => [c.tool, c.args, c.turn]), [["list_agents", { machine: "laptop" }, "job-1"]]);
	assert.ok(org.log.length > 0, "nothing was committed to the log");
	const sent = JSON.stringify(model.seen[0]);
	assert.match(sent, /You are the ops agent/);
	assert.match(sent, /who is working\?/);
	assert.match(sent, /list_agents/);
	forget("acme", "ops");
});

test("a fresh instance carries on from the log alone, and read shows the conversation", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "first answer" }, { say: "second answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const base = { org: "acme2" };
	assert.equal((await post("/v1/turn", request(org, model, base))).body.failed, "");
	// This instance's files are lost.
	forget("acme2", "ops");
	const second = await post("/v1/turn", request(org, model, { ...base, id: "job-2", text: "and now?" }));
	assert.equal(second.body.failed, "", JSON.stringify(second.body));
	const sentLast = JSON.stringify(model.seen.at(-1));
	assert.match(sentLast, /who is working\?/, "the second message did not see the first");
	assert.match(sentLast, /first answer/);
	forget("acme2", "ops");
	const read = await post("/v1/read", { org: "acme2", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } });
	assert.equal(read.status, 200, JSON.stringify(read.body));
	assert.ok(read.body.entries.some((e: Body) => e.role === "user" && e.text.includes("who is working?")), JSON.stringify(read.body.entries));
	assert.ok(read.body.entries.some((e: Body) => e.role === "tool" && e.name === "list_agents" && e.result?.includes("laptop/cc-1")), JSON.stringify(read.body.entries));
	assert.ok(read.body.entries.some((e: Body) => e.role === "assistant" && e.text === "second answer"));
	forget("acme2", "ops");
});

test("a fresh instance reads a conversation longer than a page a page at a time, each from where the last ended", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "first answer" }, { say: "second answer" }, { say: "third answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const base = { org: "paged" };
	for (const [id, text] of [["job-1", "who is working?"], ["job-2", "and now?"], ["job-3", "and later?"]]) {
		assert.equal((await post("/v1/turn", request(org, model, { ...base, id, text }))).body.failed, "");
		forget("paged", "ops");
	}
	assert.ok(org.log.length > 6, `only ${org.log.length} commits`);
	org.opens.length = 0;
	const read = await post("/v1/read", { org: "paged", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } });
	assert.equal(read.status, 200, JSON.stringify(read.body));
	// Two entries a page: each page was asked for, as a page, from the last commit of the page before.
	const want = [{ seq: 0, id: "" }, ...org.log.filter((_, i) => i % 2 === 1 && i + 1 < org.log.length).map((e) => ({ seq: e.seq, id: e.id }))];
	assert.deepEqual(
		org.opens.map((o) => ({ seq: o.seq, id: o.id })),
		want,
	);
	assert.ok(org.opens.every((o) => o.page === true));
	const said = read.body.entries.filter((e: Body) => e.role === "assistant" && e.text).map((e: Body) => e.text);
	assert.deepEqual(said, ["first answer", "second answer", "third answer"]);
	forget("paged", "ops");
});

test("reading an agent that was never messaged shows nothing", async (t) => {
	const org = await orgServer({});
	t.after(() => org.server.close());
	const res = await post("/v1/read", { org: "acme-new", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: "http://127.0.0.1:1" } });
	assert.deepEqual(res.body, { entries: [] }, JSON.stringify(res.body));
	forget("acme-new", "ops");
});

test("an agent read before its first message can be read after it", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "first answer" }, { say: "second answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const readReq = { org: "acme-early", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } };
	const readAgent = async () => {
		const res = await post("/v1/read", readReq);
		assert.equal(res.status, 200, JSON.stringify(res.body));
		return res.body.entries as Body[];
	};
	// Read twice: the second time is on this instance's copy, as the first left it.
	assert.deepEqual(await readAgent(), []);
	assert.deepEqual(await readAgent(), []);
	assert.equal(org.log.length, 0, "reading wrote to the log");
	assert.equal((await post("/v1/turn", request(org, model, { org: "acme-early" }))).body.failed, "");
	assert.ok((await readAgent()).some((e) => e.role === "assistant" && e.text === "first answer"));
	assert.equal((await post("/v1/turn", request(org, model, { org: "acme-early", id: "job-2", text: "and now?" }))).body.failed, "");
	const entries = await readAgent();
	assert.ok(entries.some((e) => e.role === "user" && e.text === "who is working?"), JSON.stringify(entries));
	assert.ok(entries.some((e) => e.role === "assistant" && e.text === "second answer"), JSON.stringify(entries));
	forget("acme-early", "ops");
});

test("an agent that keeps calling tools is stopped at its turn limit", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post("/v1/turn", request(org, model, { org: "acme-loop" }));
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.match(res.body.failed, /turn_limit/);
	assert.ok(org.calls.length < 60, `${org.calls.length} tool calls`);
	forget("acme-loop", "ops");
});

test("sending the same message twice runs it once", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "once" }, { say: "twice" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const req = request(org, model, { org: "acme3" });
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
	const res = await post("/v1/turn", request(org, { url: bad }, { org: "acme4" }));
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

test("a Dari router is asked for its own model with the key, and to keep a conversation on one provider", async (t) => {
	const router = await scriptedModel([{ say: "OK" }]);
	t.after(() => router.server.close());
	const ok = await post("/v1/check", { model: { provider: "dari", model: "dari/routing", base_url: router.url }, key: "dari_k" });
	assert.deepEqual(ok.body, { failed: "" });
	assert.equal(router.seen[0].model, "dari/routing");
	assert.equal(router.headers[0].authorization, "Bearer dari_k");
	assert.ok(router.headers[0]["x-session-affinity"], "no session affinity header");
});

// Dari refuses a prompt over a model's standard-price context range (272k tokens for GPT-5.6 and later, 200k for
// Grok), far short of the models' windows, and an overflow's own compaction then sends Dari almost as much. So an agent
// on Dari compacts against that range, or the one the server says Dari gave, before Dari refuses.
for (const { name, model, context_window, prompt, compacts } of [
	{ name: "Dari's router, past 272k", model: "dari/routing", prompt: 260_000, compacts: true },
	{ name: "Dari's router, under 272k", model: "dari/routing", prompt: 190_000, compacts: false },
	{ name: "Grok, past 200k", model: "dari/model/xai/grok-4.7", prompt: 180_000, compacts: true },
	{ name: "the range Dari gave", model: "dari/model/openai/gpt-6.3-astra", context_window: 100_000, prompt: 80_000, compacts: true },
]) {
	test(`an agent on Dari Link compacts before Dari's context range: ${name}`, async (t) => {
		const org = await orgServer({});
		const summary = (body: Body) => /context summarization assistant/.test(JSON.stringify(body.messages[0]));
		const dari = await scriptedModel([{ say: "noted", prompt }, (body) => ({ say: summary(body) ? "the summary" : "done" })]);
		t.after(() => (org.server.close(), dari.server.close()));
		const agent = `window-${model.replaceAll("/", "-")}-${prompt}`;
		const req = request(org, dari, { org: "acme-window", agent, text: "a".repeat(100_000), model: { provider: "dari-link", model, base_url: dari.url, context_window }, key: "dlk_at_x" });
		assert.equal((await post("/v1/turn", req)).body.failed, "");
		assert.equal((await post("/v1/turn", { ...req, id: "job-2", text: "b".repeat(100_000) })).body.failed, "");
		assert.equal(dari.seen.some(summary), compacts, compacts ? "it sent Dari a prompt past its range" : "it compacted well within Dari's range");
		forget("acme-window", agent);
	});
}

test("on Dari Link a message is served with the token it came with, and Dari's word that the computer is offline is why it got no answer", async (t) => {
	const org = await orgServer({});
	const offline = "Mac mini is offline; open Dari on it to serve this Dari Link grant's plans.";
	const dari = await scriptedModel([{ refuse: [424, { error: { message: offline, type: "invalid_request_error", code: "link_device_offline" } }] }]);
	t.after(() => (org.server.close(), dari.server.close()));
	const res = await post("/v1/turn", request(org, dari, { org: "acme-link", model: { provider: "dari-link", model: "dari/routing", base_url: dari.url }, key: "dlk_at_x" }));
	assert.equal(dari.seen[0].model, "dari/routing");
	assert.equal(dari.headers[0].authorization, "Bearer dlk_at_x");
	assert.match(res.body.failed, /Mac mini is offline; open Dari on it/);
	forget("acme-link", "ops");
});

test("on Dari Link a message names the model Dari serves the grant, and a sign-in Dari kept that the provider ended is why it got no answer", async (t) => {
	const org = await orgServer({});
	const moved = "The ChatGPT plan's sign-in was revoked at the provider; reconnect it.";
	const dari = await scriptedModel([
		{ say: "OK" },
		{ refuse: [424, { error: { message: moved, type: "invalid_request_error", code: "credentials_missing", plans: ["p1"] } }] },
	]);
	t.after(() => (org.server.close(), dari.server.close()));
	const model = { provider: "dari-link", model: "dari/model/openai/gpt-5.5", base_url: dari.url };
	const ok = await post("/v1/turn", request(org, dari, { org: "acme-link-kept", model, key: "dlk_at_1" }));
	assert.equal(ok.body.failed, "");
	assert.equal(dari.seen[0].model, "dari/model/openai/gpt-5.5");
	assert.equal(dari.headers[0].authorization, "Bearer dlk_at_1");
	const res = await post("/v1/turn", request(org, dari, { org: "acme-link-kept", id: "m2", model, key: "dlk_at_2" }));
	assert.equal(dari.headers[1].authorization, "Bearer dlk_at_2");
	assert.match(res.body.failed, /sign-in was revoked at the provider/);
	forget("acme-link-kept", "ops");
	// The transcript is read with the model the agent is set to, Dari's router, whatever model the turns asked for.
	const read = await post("/v1/read", { org: "acme-link-kept", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "dari-link", model: "dari/routing", base_url: dari.url } });
	assert.equal(read.status, 200, JSON.stringify(read.body));
	assert.ok(read.body.entries.some((e: Body) => e.role === "assistant" && e.text === "OK"), JSON.stringify(read.body.entries));
	forget("acme-link-kept", "ops");
});

test("a call without the shared secret is refused, and a tool the server refuses is the model's to see", async (t) => {
	assert.equal((await post("/v1/check", {}, "wrong")).status, 401);
	const org = await orgServer({});
	const model = await scriptedModel([{ call: ["message_agent", { id: "x/y", text: "hi" }] }, (body: Body) => ({ say: `told: ${JSON.stringify(body.messages.at(-1)).slice(0, 200)}` })]);
	t.after(() => (org.server.close(), model.server.close()));
	const res = await post("/v1/turn", request(org, model, { org: "acme5" }));
	assert.equal(res.body.failed, "");
	assert.match(JSON.stringify(model.seen.at(-1)), /you were not given message_agent/);
	forget("acme5", "ops");
});

// oldConversation writes a conversation the way workers did before pi-durable's writes were the log: in SQLite
// statements, into org's log, each message run to its end with the model.
async function oldConversation(org: Awaited<ReturnType<typeof orgServer>>, model: Url, texts: string[]) {
	const { BACKGROUND_CONTEXT: ctx } = await import("@earendil-works/chord/context");
	const durable = await import("@earendil-works/pi-durable");
	const { SqliteStorage } = await import("@earendil-works/pi-durable/storage/sqlite");
	const { sqliteLog } = await import("./sqlite-log.ts");
	const { openModels, selection } = await import("../src/models.ts");
	const spec = { provider: "custom", model: "fake", base_url: model.url };
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
			tools: [durable.defineTool({ name: "list_agents", description: "List the agents.", parameters: { type: "object" }, execute: async () => ({ output: [{ type: "text" as const, text: "laptop/cc-1 working" }] }) })],
		}),
	);
	const harness = await durable.Harness.open(await SqliteStorage.open(await sqliteLog(org.log)), { models: openModels(spec, "k"), registry }, ctx);
	try {
		const root = await harness.root(ctx, { agent: { model: selection(spec) } });
		for (const [i, text] of texts.entries()) assert.equal((await (await root.submit({ type: "input", content: text, requestId: `old-${i}` }, ctx)).wait(ctx)).status, "done");
	} finally {
		await harness.close(ctx);
	}
}

test("an agent whose log is in SQLite statements, from before, is moved to pi-durable's writes by its next message, which sees all it said", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "old answer" }, { say: "older answer" }, { say: "new answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	await oldConversation(org, model, ["from before", "and again"]);
	assert.ok(org.log.length > 0 && org.log.every((e) => e.data.startsWith("[")), "the conversation from before is not in SQLite statements");
	const readReq = { org: "acme-legacy", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } };
	// A read before the move reads the statements, and writes nothing.
	const before = JSON.stringify(org.log);
	const read = await post("/v1/read", readReq);
	assert.equal(read.status, 200, JSON.stringify(read.body));
	assert.deepEqual(read.body.entries.filter((e: Body) => e.role === "assistant").map((e: Body) => e.text), ["old answer", "older answer"]);
	assert.ok(read.body.entries.some((e: Body) => e.role === "tool" && e.name === "list_agents" && e.result?.includes("laptop/cc-1")));
	assert.equal(JSON.stringify(org.log), before, "a read wrote to the log");
	forget("acme-legacy", "ops");

	const res = await post("/v1/turn", request(org, model, { org: "acme-legacy", text: "and now?" }));
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.equal(res.body.failed, "");
	assert.match(JSON.stringify(model.seen.at(-1)), /from before[\s\S]*old answer[\s\S]*and again[\s\S]*older answer[\s\S]*and now\?/, "the message did not see the conversation from before");
	assert.ok(!org.log.some((e) => e.data.startsWith("[")), "the log still has SQLite statements");
	assert.equal(JSON.parse(org.log[0].data).snapshot?.part, 1, "the log does not begin with the snapshot");
	// A fresh instance's read finds it all, from pi-durable's writes.
	forget("acme-legacy", "ops");
	const after = await post("/v1/read", readReq);
	assert.deepEqual(after.body.entries.filter((e: Body) => e.role === "assistant").map((e: Body) => e.text), ["old answer", "older answer", "new answer"]);
	assert.deepEqual(
		after.body.entries.filter((e: Body) => e.role === "user").map((e: Body) => e.text),
		["from before", "and again", "and now?"],
	);
	forget("acme-legacy", "ops");
});

test("a new agent's log is pi-durable's writes, and an instance that kept its copy is sent only what it lacks", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "first answer" }, { say: "second answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	assert.equal((await post("/v1/turn", request(org, model, { org: "acme-new-log" }))).body.failed, "");
	assert.ok(org.log.length > 0 && org.log.every((e) => JSON.parse(e.data).format === "pi-durable-writes/1"));
	const last = org.log.at(-1)!;
	org.opens.length = 0;
	assert.equal((await post("/v1/turn", request(org, model, { org: "acme-new-log", id: "job-2", text: "and now?" }))).body.failed, "");
	assert.deepEqual({ seq: org.opens[0].seq, id: org.opens[0].id }, { seq: last.seq, id: last.id }, "the kept copy was not read from where it ended");
	assert.match(JSON.stringify(model.seen.at(-1)), /first answer/);
	forget("acme-new-log", "ops");
});

test("a log another worker has written to stops the message, and the caller is told", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "never" }]);
	t.after(() => (org.server.close(), model.server.close()));
	// Another instance has already written the log's first place.
	org.log.push({ seq: 1, id: "other", data: "[]" });
	org.hideFromOpen();
	const res = await post("/v1/turn", request(org, model, { org: "acme6" }));
	assert.equal(res.status, 409, JSON.stringify(res.body));
	assert.equal(res.body.written, true);
	forget("acme6", "ops");
});

test("an agent with a computer is given pi-durable's own tools, the ones the server lets, and is told when it has none", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ call: ["bash", { command: "echo hi" }] }, { say: "done" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const tools = [...request(org, model).tools, { name: "bash" }, { name: "read" }];
	const res = await post("/v1/turn", request(org, model, { org: "acme-pc", tools, computer: { error: "the org has no E2B key" } }));
	assert.equal(res.body.failed, "", JSON.stringify(res.body));
	const offered = model.seen[0].tools.map((tool: Body) => tool.function.name).sort();
	assert.deepEqual(offered, ["bash", "list_agents", "message_agent", "read"]);
	assert.match(JSON.stringify(model.seen.at(-1)), /your computer is not available: the org has no E2B key/);
	assert.deepEqual(org.calls, [], "a computer's tool went to the org server");
	forget("acme-pc", "ops");
});

test("a computer the org is billed for is paused after each message, which says how long it ran", async (t) => {
	const { useProvider } = await import("../src/sandbox/index.ts");
	const { e2b } = await import("../src/sandbox/e2b.ts");
	const events: string[] = [];
	useProvider({
		home: "/home/user",
		check: async () => {},
		kill: async () => {},
		pause: async (who) => void events.push(`pause ${who.org}`),
		open: async (who) => {
			events.push(`open ${who.org}`);
			if (who.org === "acme-down") throw new Error("E2B is down");
			return {
				read: async () => new Uint8Array(),
				write: async () => {},
				exists: async () => true,
				info: async (path) => ({ name: path, path, kind: "file", size: 0 }),
				run: async (_command, o) => {
					await new Promise((resolve) => setTimeout(resolve, 20));
					o.onOutput?.("hi\n", "stdout");
					return 0;
				},
			};
		},
	});
	t.after(() => useProvider(e2b));
	const org = await orgServer({});
	const model = await scriptedModel([{ call: ["bash", { command: "echo hi" }] }, { say: "done" }, { say: "nothing to run" }, { call: ["bash", { command: "echo hi" }] }, { say: "done" }, { call: ["bash", { command: "echo hi" }] }, { say: "done" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const tools = [{ name: "bash" }];
	const metered = { key: "e2b_server", metered: true };

	const used = await post("/v1/turn", request(org, model, { org: "acme-bill", tools, computer: metered }));
	assert.equal(used.body.failed, "", JSON.stringify(used.body));
	assert.equal(used.body.computer_seconds, 1, "a message that used its computer for a moment ran it for one second");
	assert.deepEqual(events, ["open acme-bill", "pause acme-bill"]);

	// One that never opens its computer leaves it as it is, and ran it for none.
	const idle = await post("/v1/turn", request(org, model, { org: "acme-bill", id: "job-2", tools, computer: metered }));
	assert.equal(idle.body.computer_seconds, 0);
	assert.equal(events.length, 2);

	// One whose computer failed to start is billed for none, and paused all the same: it may have started.
	const down = await post("/v1/turn", request(org, model, { org: "acme-down", id: "job-4", tools, computer: metered }));
	assert.equal(down.body.failed, "", JSON.stringify(down.body));
	assert.equal(down.body.computer_seconds, 0);
	assert.deepEqual(events.slice(2), ["open acme-down", "pause acme-down"]);
	events.splice(2);

	// An org's own E2B account is neither paused nor timed.
	const own = await post("/v1/turn", request(org, model, { org: "acme-own", id: "job-3", tools, computer: { key: "e2b_theirs" } }));
	assert.equal(own.body.failed, "", JSON.stringify(own.body));
	assert.equal(own.body.computer_seconds, undefined);
	assert.deepEqual(events.slice(2), ["open acme-own"]);
	forget("acme-bill", "ops");
	forget("acme-down", "ops");
	forget("acme-own", "ops");
});

// With E2B_API_KEY set, an agent's computer is a real E2B sandbox. Run by hand: CI has no key.
test("an agent's computer runs its tools in its own sandbox, keeps its files between messages, and is thrown away", { skip: !process.env.E2B_API_KEY && "E2B_API_KEY is not set" }, async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([
		{ call: ["write", { path: "notes/plan.txt", content: "kept\n" }] },
		{ say: "wrote it" },
		{ call: ["bash", { command: "tr a-z A-Z < notes/plan.txt; exit 3" }] },
		(body: Body) => ({ say: `saw: ${JSON.stringify(body.messages.at(-1))}` }),
	]);
	t.after(() => (org.server.close(), model.server.close()));
	const computer = { key: process.env.E2B_API_KEY };
	const agent = `live-${process.pid}`;
	const req = request(org, model, { org: "acme-live", agent, tools: [], computer });
	const kill = () => post("/v1/computer/kill", { org: "acme-live", agent, key: computer.key });
	t.after(kill);
	// Its computer's tools are pi-durable's own: the server only names the ones it may use.
	const sandboxTools = [{ name: "bash" }, { name: "write" }];
	assert.equal((await post("/v1/turn", { ...req, tools: sandboxTools })).body.failed, "");
	assert.equal((await post("/v1/turn", { ...req, tools: sandboxTools, id: "job-2", text: "read it back" })).body.failed, "");
	const last = JSON.stringify(model.seen.at(-1));
	assert.match(last, /KEPT/, "the file was not on the computer the next message used");
	assert.match(last, /exited with code 3/);
	assert.deepEqual(org.calls, [], "the computer's tools went to the org server");
	assert.equal((await kill()).status, 200);
	// E2B lists a killed sandbox for a few seconds more.
	let left: unknown[] | undefined;
	for (let i = 0; i < 40 && left?.length !== 0; i++) {
		if (left) await new Promise((r) => setTimeout(r, 250));
		left = await Sandbox.list({ apiKey: computer.key, query: { metadata: { "context-drop-org": "acme-live", "context-drop-agent": agent } } }).nextItems();
	}
	assert.deepEqual(left, [], "its sandbox outlived it");
	forget("acme-live", agent);
});

// A 1x1 PNG, and bytes that only say they are one.
const PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";
const NOT_PNG = Buffer.from("<html>sign in to Slack</html>").toString("base64");

for (const [provider, model, vision] of [
	["dari", "dari/routing", true],
	["dari-link", "dari/routing", true],
	["dari-link", "dari/model/openai/gpt-5.5", true],
	["dari-link", "dari/model/openai/unknown", false],
	["dari-link", "dari/model/openrouter/~deepseek/deepseek-pro-latest", false],
] as const) {
	test(`${provider} ${model} ${vision ? "receives" : "omits"} the attached PNG`, async (t) => {
		const org = await orgServer({});
		const endpoint = await scriptedModel([{ say: "OK" }]);
		t.after(() => (org.server.close(), endpoint.server.close(), forget("acme-vision", "ops")));
		const res = await post("/v1/turn", request(org, endpoint, {
			org: "acme-vision", model: { provider, model, base_url: endpoint.url },
			images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }],
		}));
		assert.equal(res.body.failed, "");
		const sent = JSON.stringify(endpoint.seen[0].messages);
		assert.equal(sent.includes(`data:image/png;base64,${PNG}`), vision);
		assert.equal(sent.includes("image omitted"), !vision);
	});
}

test("a message's images are kept with its text, one that can't be read is left out with a note, and a model without image input sees neither's bytes", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "seen" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const images = [
		{ data: PNG, mime_type: "image/png", name: "shot.png" },
		{ data: NOT_PNG, mime_type: "image/png", name: "fake.png" },
	];
	const res = await post("/v1/turn", request(org, model, { org: "acme-img", text: "this", images }));
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.equal(res.body.failed, "");
	const kept = org.log.map((e) => e.data).join("\n");
	assert.ok(kept.includes(PNG), "the image is not in the conversation");
	assert.ok(!kept.includes(NOT_PNG), "bytes that are no image are in the conversation");
	const sent = JSON.stringify(model.seen[0]);
	assert.match(sent, /this/);
	assert.ok(!sent.includes(PNG), "a model without image input was sent the image");
	assert.match(sent, /image omitted: model does not support images/, "the model was not told of the image");
	assert.match(sent, /cannot be prepared for the model and was left out/, "the model was not told of the image left out");
	const read = await post("/v1/read", { org: "acme-img", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } });
	assert.ok(!JSON.stringify(read.body).includes(PNG), "read shows an image's bytes");
	forget("acme-img", "ops");
});

test("a message may come with up to 10 MB of images", async (t) => {
	const org = await orgServer({});
	const model = await scriptedModel([{ say: "seen" }]);
	t.after(() => (org.server.close(), model.server.close()));
	// Two of the largest the server gives, as base64; not images at all, so each is left out with a note.
	const large = Buffer.alloc(5 << 20, 1).toString("base64");
	const images = [large, large].map((data, i) => ({ data, mime_type: "image/png", name: `big${i}.png` }));
	const res = await post("/v1/turn", request(org, model, { org: "acme-big", text: "these", images }));
	assert.equal(res.status, 200, JSON.stringify(res.body).slice(0, 300));
	assert.equal(res.body.failed, "");
	assert.match(JSON.stringify(model.seen[0]), /cannot be prepared for the model and was left out/);
	forget("acme-big", "ops");
});

test("prepaid create and resume expire at E2B without a worker or a usage report", async (t) => {
	const { e2b } = await import("../src/sandbox/e2b.ts");
	const who = { org: "isolated", agent: "expiry", key: "fake", prepaid: true, metered: true };
	const opts: Body[] = [];
	t.mock.method(Sandbox, "list", () => ({ hasNext: false }));
	t.mock.method(Sandbox, "create", async (o: Body) => {
		opts.push(o);
		return { sandboxId: "box" };
	});
	t.mock.method(Sandbox, "connect", async (id: string, o: Body) => {
		assert.equal(id, "box");
		opts.push(o);
		return { sandboxId: id };
	});
	const deadline = Date.now() + 1200000;
	await e2b.open(who, 9999999, deadline);
	await e2b.open(who, 9999999, deadline);
	await assert.rejects(e2b.open(who, 1, Date.now() - 1), /expired/);
	assert.deepEqual(opts.map((o) => o.timeoutMs), [1200000, 1200000]);
	assert.equal(opts[0].lifecycle.onTimeout, "pause");
	const { done } = await import("../src/sandbox/index.ts");
	const use = { tried: true, since: Date.now() - 2000, deadline: Date.now() - 1 };
	let running = true;
	t.mock.method(Sandbox, "pause", async () => running);
	assert.ok((await done(who, { ...use }))! >= 2);
	running = false;
	assert.equal(await done(who, { ...use }), 0);
});

test("prepaid hires use the configured relay and return zero computer seconds without a tool", async (t) => {
	const org = await orgServer({});
	const relay = await scriptedModel([{ say: "hello" }]);
	t.after(() => (org.server.close(), relay.server.close()));
	const req = request(org, relay, { org: "paid", model: { provider: "cdrop-prepaid", model: "gpt-6-luna", base_url: relay.url } });
	assert.notEqual((await post("/v1/turn", req)).status, 200);
	assert.equal(relay.seen.length, 0);
	const res = await post("/v1/turn", { ...req, computer: { key: "fake", metered: true, prepaid: true } });
	assert.equal(res.body.failed, "", JSON.stringify(res.body));
	assert.equal(res.body.computer_seconds, 0);
	assert.equal(relay.seen.length, 1);
});
