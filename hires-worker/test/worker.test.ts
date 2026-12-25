import assert from "node:assert/strict";
import { after, before, test } from "node:test";
import { Sandbox } from "e2b";
import { randomBytes } from "node:crypto";
import type { AddressInfo } from "node:net";
import { listen, orgServer, scriptedModel } from "./fakes.ts";

// A request or response body: whatever JSON the worker sent.
// biome-ignore lint: untyped JSON
type Body = Record<string, any>;
type Url = { url: string };

process.env.AGENTS_WORKER_TOKEN = "shared";
const { server: worker } = await import("../src/server.ts");
const { forget } = await import("../src/session.ts");

let url = "";
before(async () => {
	await new Promise((resolve) => worker.listen(0, "127.0.0.1", () => resolve(undefined)));
	url = `http://127.0.0.1:${(worker.address() as AddressInfo).port}`;
});
after(() => worker.close());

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
	const { org: tenant, agent, api, token, model: spec } = request(org, model, base);
	const probe = { org: tenant, agent, api, token, model: spec };
	const before = [org.log.length, model.seen.length];
	assert.equal((await post("/v1/turn/status", { ...probe, id: "job-1" })).body.status, "done");
	assert.equal((await post("/v1/turn/status", { ...probe, id: "other" })).body.status, "unknown");
	assert.deepEqual([org.log.length, model.seen.length], before);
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

test("a read makes a long conversation's checkpoint, and a fresh instance's next message begins there", async (t) => {
	for (const checkpoints of [true, false]) {
		const org = await orgServer({ list_agents: () => "laptop/cc-1 working" }, 50);
		const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "first answer" }, { say: "second answer" }]);
		t.after(() => (org.server.close(), model.server.close()));
		if (!checkpoints) org.noCheckpoints();
		const base = { org: `long-${checkpoints}` };
		// Random text, so the message is longer than what a checkpoint waits for.
		const text = `who is working? ${randomBytes(7 << 20).toString("base64")}`;
		assert.equal((await post("/v1/turn", request(org, model, { ...base, text }))).body.failed, "");
		assert.equal(org.checkpoint.parts.length, 0, "a message was kept waiting for a checkpoint");
		const reading = { ...base, agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } };
		const read = await post("/v1/read", reading);
		assert.equal(read.status, 200, JSON.stringify(read.body).slice(0, 500));
		assert.equal(org.checkpoint.parts.length > 0, checkpoints);
		const at = org.log.at(-1)!;
		forget(base.org, "ops");
		org.opens.length = 0;
		// The fresh instance is sent nothing the checkpoint has, and its model sees the whole conversation.
		assert.equal((await post("/v1/turn", request(org, model, { ...base, id: "job-2", text: "and now?" }))).body.failed, "");
		assert.deepEqual(org.opens[0], { seq: checkpoints ? at.seq : 0, id: checkpoints ? at.id : "", page: true });
		const sent = JSON.stringify(model.seen.at(-1));
		assert.ok(sent.includes(text) && sent.includes("first answer") && sent.includes("and now?"), "the second message did not see the first");
		forget(base.org, "ops");
		const again = await post("/v1/read", reading);
		assert.deepEqual(again.body.entries.slice(0, read.body.entries.length), read.body.entries);
		assert.equal(again.body.entries.at(-1).text, "second answer");
		forget(base.org, "ops");
	}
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

// Dari refuses a prompt over its standard-price context range (272k tokens for the router), far short of the models'
// windows, and an overflow's own compaction then sends Dari almost as much. So an agent on Dari compacts against that
// range before Dari refuses.
for (const { name, prompt, compacts } of [
	{ name: "past 272k", prompt: 260_000, compacts: true },
	{ name: "under 272k", prompt: 190_000, compacts: false },
]) {
	test(`an agent on a Dari router compacts before Dari's context range: ${name}`, async (t) => {
		const org = await orgServer({});
		const summary = (body: Body) => /context summarization assistant/.test(JSON.stringify(body.messages[0]));
		const dari = await scriptedModel([{ say: "noted", prompt }, (body) => ({ say: summary(body) ? "the summary" : "done" })]);
		t.after(() => (org.server.close(), dari.server.close()));
		const agent = `window-${prompt}`;
		const req = request(org, dari, { org: "acme-window", agent, text: "a".repeat(100_000), model: { provider: "dari", model: "dari/routing", base_url: dari.url }, key: "dari_k" });
		assert.equal((await post("/v1/turn", req)).body.failed, "");
		assert.equal((await post("/v1/turn", { ...req, id: "job-2", text: "b".repeat(100_000) })).body.failed, "");
		assert.equal(dari.seen.some(summary), compacts, compacts ? "it sent Dari a prompt past its range" : "it compacted well within Dari's range");
		forget("acme-window", agent);
	});
}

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

test("a Dari router receives the attached PNG", async (t) => {
	const org = await orgServer({});
	const endpoint = await scriptedModel([{ say: "OK" }]);
	t.after(() => (org.server.close(), endpoint.server.close(), forget("acme-vision", "ops")));
	const res = await post("/v1/turn", request(org, endpoint, {
		org: "acme-vision", model: { provider: "dari", model: "dari/routing", base_url: endpoint.url },
		images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }],
	}));
	assert.equal(res.body.failed, "");
	assert.ok(JSON.stringify(endpoint.seen[0].messages).includes(`data:image/png;base64,${PNG}`));
});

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

test("a reusable endpoint key is checked without a model or a prompt", async (t) => {
	const endpoint = await listen((req, res) => {
		assert.equal(req.url, "/v1/models");
		assert.equal(req.method, "GET");
		if (req.headers.authorization !== "Bearer synthetic") res.statusCode = 401;
		res.end(JSON.stringify({ data: [{ id: "one" }, { id: "two" }] }));
	});
	t.after(() => endpoint.server.close());
	const model = { provider: "custom", model: "", base_url: `${endpoint.url}/v1` };
	assert.equal((await post("/v1/check", { model, key: "synthetic" })).body.failed, "");
	assert.match((await post("/v1/check", { model, key: "wrong" })).body.failed, /401/);
});

test("redirects and malformed replies fail key validation without a worker error", async (t) => {
	const endpoint = await listen((req, res) => {
		if (req.url === "/redirect/models") res.writeHead(302, { Location: "/unexpected" });
		if (req.url === "/unexpected") assert.fail("followed a redirect");
		res.end("not JSON");
	});
	t.after(() => endpoint.server.close());
	for (const path of ["redirect", "bad-json"]) {
		const model = { provider: "custom", model: "", base_url: `${endpoint.url}/${path}` };
		const reply = await post("/v1/check", { model, key: "synthetic" });
		assert.equal(reply.status, 200);
		assert.match(reply.body.failed, /Could not verify/);
	}
});

test("a new sender fences an abandoned request without calling a model or resuming its tools", async (t) => {
	const org = await orgServer();
	const model = await scriptedModel([{ say: "old answer" }, { say: "new answer" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const first = request(org, model, { org: "interrupted", sender_plan: true });
	assert.equal((await post("/v1/turn", first)).status, 200);
	const { org: tenant, agent, api, token, model: spec, id } = first;
	const req = { org: tenant, agent, api, token, model: spec, id, next: "job-2" };
	const saved = [...org.log];
	const states = new Set<string>();
	let recovered: typeof saved = [];
	for (let n = 0; n <= saved.length; n++) {
		forget(tenant, agent);
		org.log.splice(0, org.log.length, ...saved.slice(0, n));
		const status = (await post("/v1/turn/status", req)).body.status;
		states.add(status);
		const retired = await post("/v1/turn/retire", req);
		assert.equal(retired.body.status, "retired", `${n} ${status}: ${JSON.stringify(retired.body)}`);
		assert.equal(model.seen.length, 1);
		assert.equal(org.calls.length, 0);
		if (status === "placed") recovered = [...org.log];
	}
	assert.ok(states.has("unknown") && states.has("placed"));
	org.log.splice(0, org.log.length, ...recovered);
	assert.equal((await post("/v1/turn", { ...first, id: req.next, text: "new input" })).body.failed, "");
	assert.equal(model.seen.length, 2);
});
