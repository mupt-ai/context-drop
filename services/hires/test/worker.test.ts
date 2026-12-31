import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { openModels } from "../src/models.ts";
import { type Body, LIST_TOOL, listen, orgServer, PNG, scriptedModel, workerFixture } from "./fakes.ts";

const w = await workerFixture("shared");
const NOT_PNG = Buffer.from("<html>sign in to Slack</html>").toString("base64");
const MSG_TOOL = { name: "message_agent", description: "Message an agent.", schema: { type: "object", required: ["id", "text"], properties: { id: { type: "string" }, text: { type: "string" } } } };

test("turn lifecycle: empty read, tools, idempotency, warm open, cold status/recovery, and paged read", async (t) => {
	const org = await orgServer(t, { list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel(t, [{ call: ["list_agents", { machine: "laptop" }] }, { say: "first answer" }, { say: "second answer" }, { say: "third answer" }]);
	t.after(() => w.forget("acme", "ops"));
	const readReq = { org: "acme", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } };

	assert.deepEqual([(await w.post("/v1/read", readReq)).body, (await w.post("/v1/read", readReq)).body, org.log.length], [{ entries: [] }, { entries: [] }, 0]);
	const t1 = await w.turn(w.req(org, model), t);
	assert.deepEqual([t1.status, t1.body.failed, org.calls.map((c) => [c.tool, c.args, c.turn])], [200, "", [["list_agents", { machine: "laptop" }, "job-1"]]]);
	assert.ok(org.log.length > 0 && org.log.every((e) => JSON.parse(e.data).format === "pi-durable-writes/1"));
	assert.match(JSON.stringify(model.seen[0]), /You are the ops agent.*who is working\?.*list_agents/);

	assert.deepEqual([(await w.turn(w.req(org, model), t)).body.failed, model.seen.length], ["", 2]);
	const last = org.log.at(-1)!;
	org.opens.length = 0;
	assert.equal((await w.turn(w.req(org, model, { id: "job-2", text: "and now?" }), t)).body.failed, "");
	assert.deepEqual([org.opens[0].seq, org.opens[0].id], [last.seq, last.id]);
	assert.match(JSON.stringify(model.seen.at(-1)), /first answer/);

	w.forget("acme", "ops");
	const before = [org.log.length, model.seen.length];
	assert.deepEqual([(await w.post("/v1/turn/status", { ...readReq, id: "job-1" })).body.status, (await w.post("/v1/turn/status", { ...readReq, id: "other" })).body.status, org.log.length, model.seen.length], ["done", "unknown", ...before]);
	assert.equal((await w.turn(w.req(org, model, { id: "job-3", text: "and later?" }), t)).body.failed, "");
	assert.match(JSON.stringify(model.seen.at(-1)), /who is working\?.*second answer/);
	w.forget("acme", "ops");
	org.opens.length = 0;
	const read = await w.post("/v1/read", readReq);
	assert.ok(read.status === 200 && org.opens.length > 2);
	assert.ok(read.body.entries.some((e: Body) => e.role === "user" && e.text.includes("who is working?")));
	assert.ok(read.body.entries.some((e: Body) => e.role === "tool" && e.name === "list_agents" && e.result?.includes("laptop/cc-1")));
	assert.deepEqual(read.body.entries.filter((e: Body) => e.role === "assistant" && e.text).map((e: Body) => e.text), ["first answer", "second answer", "third answer"]);
});

test("a turn whose log is taken away after a send, as when settings change, goes on without sending again", async (t) => {
	const sent: string[] = [];
	let changed = false;
	const org = await orgServer(t, { message_agent: (args) => { sent.push(args.text); changed = true; return "sent"; } }, { refuseCommit: () => changed });
	const model = await scriptedModel(t, [{ call: ["message_agent", { id: "x/y", text: "it is out" }] }, { say: "done" }]);
	t.after(() => w.forget("acme-changed", "ops"));
	const req = w.req(org, model, { org: "acme-changed", agent: "ops", tools: [MSG_TOOL] });
	assert.equal((await w.turn(req, t)).status, 409);
	changed = false;
	assert.equal((await w.turn(req, t)).body.failed, "");
	assert.deepEqual(sent, ["it is out"]);
	assert.match(model.seen.at(-1)?.messages.find((m: Body) => m.role === "tool").content, /interrupted and may have partially run/);
});

test("an answer the provider stops over its content fails with the reason, and one it drops stays uncertain", async (t) => {
	const org = await orgServer(t);
	const model = await scriptedModel(t, [{ say: "half", stop: "content_filter" }, { say: "half", stop: "content_filter" }, { say: "half", stop: "network_error" }, { say: "ok" }]);
	t.after(() => w.forget("acme-stopped", "ops"));
	const say = (id: string) => w.turn(w.req(org, model, { org: "acme-stopped", agent: "ops", id, tools: [] }), t);
	assert.deepEqual(await say("job-1"), { status: 200, body: { failed: "model_error: The provider stopped this answer: content filter", accepted: [] } });
	assert.equal((await say("job-2")).status, 423);
	assert.equal((await say("job-3")).body.failed, "");
	assert.equal(model.seen.length, 4);
});

test("auth refusal, denied org tool, 409 log conflict, turn limit, and model and key checks", async (t) => {
	assert.equal((await w.post("/v1/check", {}, "wrong")).status, 401);
	const org = await orgServer(t, { list_agents: () => "working" });
	const deniedModel = await scriptedModel(t, [{ call: ["message_agent", { id: "x/y", text: "hi" }] }, (b) => ({ say: `told: ${JSON.stringify(b.messages.at(-1)).slice(0, 200)}` })]);
	t.after(() => { for (const a of ["denied", "loop", "conflict"]) w.forget("acme-err", a); });
	assert.equal((await w.turn(w.req(org, deniedModel, { org: "acme-err", agent: "denied", tools: [LIST_TOOL, MSG_TOOL] }), t)).body.failed, "");
	assert.match(JSON.stringify(deniedModel.seen.at(-1)), /you were not given message_agent/);

	const loopOrg = await orgServer(t, { list_agents: () => "working" }), conflictOrg = await orgServer(t);
	const limited = await w.turn(w.req(loopOrg, await scriptedModel(t, [{ call: ["list_agents", {}] }]), { org: "acme-err", agent: "loop" }), t);
	assert.ok(/turn_limit/.test(limited.body.failed) && loopOrg.calls.length < 110);
	conflictOrg.log.push({ seq: 1, id: "other", data: "[]" });
	conflictOrg.hideFromOpen();
	assert.equal((await w.turn(w.req(conflictOrg, await scriptedModel(t, [{ say: "never" }]), { org: "acme-err", agent: "conflict" }), t)).status, 409);

	const model = await scriptedModel(t, [{ say: "OK" }, { say: "OK" }]);
	assert.deepEqual([(await w.post("/v1/check", { model: { provider: "custom", model: "fake", base_url: model.url }, key: "k" })).body, (await w.post("/v1/check", { model: { provider: "dari", model: "dari/routing", base_url: model.url }, key: "dari_k" })).body], [{ failed: "" }, { failed: "" }]);
	assert.ok(model.seen[1].model === "dari/routing" && model.headers[1].authorization === "Bearer dari_k" && !!model.headers[1]["x-session-affinity"]);
	const endpoint = await listen((req, res) => {
		if (req.url === "/unexpected") assert.fail("followed a redirect");
		if (req.url === "/redirect/models") res.writeHead(302, { Location: "/unexpected" });
		else if (req.headers.authorization !== "Bearer synthetic") res.statusCode = 401;
		res.end(JSON.stringify({ data: [{ id: "one" }] }));
	}, t);
	const keyCheck = async (path: string, key: string) =>
		(await w.post("/v1/credentials/check", { model: { provider: "custom", model: "", base_url: `${endpoint.url}/${path}` }, key })).body;
	assert.deepEqual(await keyCheck("v1", "synthetic"), { checked: true });
	assert.match((await keyCheck("v1", "wrong")).failed, /did not accept/);
	assert.deepEqual(await keyCheck("redirect", "synthetic"), { checked: false });
});

test("Dari compaction, image filtering/limits, computer billing, and models.json catalog", async (t) => {
	for (const [prompt, compacts] of [[260_000, true], [211_000, false]] as const) {
		await w.checkCompaction(t, prompt, compacts, (base_url) => ({ org: "acme-window", agent: `w-${prompt}`, key: "dari_k", model: { provider: "dari", model: "dari/routing", base_url } }));
	}

	const model = await scriptedModel(t, [{ say: "OK" }, { say: "seen" }, { say: "big" }]);
	t.after(() => { for (const a of ["vision", "novision", "big"]) w.forget("acme-img", a); });
	assert.equal((await w.turn(w.req(await orgServer(t), model, { org: "acme-img", agent: "vision", model: { provider: "dari", model: "dari/routing", base_url: model.url }, images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }] }), t)).body.failed, "");
	assert.ok(JSON.stringify(model.seen[0].messages).includes(`data:image/png;base64,${PNG}`));
	const org2 = await orgServer(t);
	assert.equal((await w.turn(w.req(org2, model, { org: "acme-img", agent: "novision", text: "this", images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }, { data: NOT_PNG, mime_type: "image/png", name: "fake.png" }] }), t)).body.failed, "");
	const kept = org2.log.map((e) => e.data).join("\n"), sent = JSON.stringify(model.seen[1]);
	assert.ok(kept.includes(PNG) && !kept.includes(NOT_PNG) && sent.includes("this") && !sent.includes(PNG) && /image omitted: model does not support images/.test(sent) && /cannot be prepared for the model and was left out/.test(sent));
	assert.ok(!JSON.stringify((await w.post("/v1/read", { org: "acme-img", agent: "novision", api: org2.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } })).body).includes(PNG));
	const sendOrg = await orgServer(t);
	const sendModel = await scriptedModel(t, [
		{ call: ["send", { to: "web:0000000000000000000000000000000000000001", text: "attached", files: [{ name: "out.bin", data: PNG }] }] as [string, object] },
		{ say: "done" },
	]);
	t.after(() => w.forget("acme-img", "reply"));
	assert.equal((await w.turn(w.req(sendOrg, sendModel, { org: "acme-img", agent: "reply", tools: [{ name: "send" }] }), t)).body.failed, "");
	const sendRead = JSON.stringify((await w.post("/v1/read", { org: "acme-img", agent: "reply", api: sendOrg.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: sendModel.url } })).body);
	assert.ok(sendRead.includes("out.bin") && !sendRead.includes(PNG), "transcript leaked send file data");
	const large = Buffer.alloc(5 << 20, 1).toString("base64");
	const big = await w.turn(w.req(await orgServer(t), model, { org: "acme-img", agent: "big", id: "big-1", text: "these", images: [0, 1].map((i) => ({ data: large, mime_type: "image/png", name: `big${i}.png` })) }), t);
	assert.ok(big.status === 200 && big.body.failed === "" && /cannot be prepared for the model and was left out/.test(JSON.stringify(model.seen[2])));

	const bash = [{ call: ["bash", { command: "echo hi" }] as [string, object] }, { say: "done" }];
	const pcOrg = await orgServer(t), pcModel = await scriptedModel(t, [...bash, ...bash, { say: "idle" }, ...bash, ...bash]);
	t.after(() => { for (const o of ["acme-pc", "acme-bill", "acme-down", "acme-own"]) w.forget(o, "ops"); });
	assert.equal((await w.turn(w.req(pcOrg, pcModel, { org: "acme-pc", tools: [LIST_TOOL, MSG_TOOL, { name: "bash" }, { name: "read" }], computer: { error: "no sandbox key" } }), t)).body.failed, "");
	assert.deepEqual([pcModel.seen[0].tools.map((x: Body) => x.function.name).sort(), pcOrg.calls], [["bash", "list_agents", "message_agent", "read"], []]);
	assert.match(JSON.stringify(pcModel.seen[1]), /your computer is not available: no sandbox key/);
	const { useProvider } = await import("../src/sandbox/index.ts"), events: string[] = [];
	useProvider({
		home: "/home/user", check: async () => {}, kill: async () => {}, pause: async (who) => void events.push(`pause ${who.org}`),
		open: async (who) => {
			events.push(`open ${who.org}`);
			if (who.org === "acme-down") throw new Error("sandbox is down");
			return { read: async () => new Uint8Array(), write: async () => {}, exists: async () => true, info: async (p) => ({ name: p, path: p, kind: "file", size: 0 }), run: async (_c, o) => { await new Promise((r) => setTimeout(r, 20)); o.onOutput?.("hi\n", "stdout"); return 0; } };
		},
	});
	t.after(() => useProvider());
	const metered = { key: "fake_server", metered: true };
	const pc = (org: string, id: string, computer: Body) => w.turn(w.req(pcOrg, pcModel, { org, id, tools: [{ name: "bash" }], computer }), t).then((r) => r.body.computer_seconds);
	assert.deepEqual([await pc("acme-bill", "b1", metered), await pc("acme-bill", "b2", metered), await pc("acme-down", "d1", metered), await pc("acme-own", "o1", { key: "fake_theirs" })], [1, 0, 0, undefined]);
	assert.deepEqual(events, ["open acme-bill", "pause acme-bill", "open acme-down", "pause acme-down", "open acme-own"]);

	const catalog: { providers: { id: string; models: { id: string }[] }[] } = JSON.parse(readFileSync(new URL("../../../core/hireapi/models.json", import.meta.url), "utf8"));
	assert.ok(catalog.providers.some((p) => p.models.length > 0));
	assert.deepEqual(catalog.providers.flatMap((p) => p.models.filter(({ id }) => !openModels({ provider: p.id, model: id }, "key").getModel(p.id, id)).map(({ id }) => `${p.id}/${id}`)), []);
});

test("a reader of the org's log gets their own messages, and the work of turns that were theirs alone", async (t) => {
	const org = await orgServer(t, { list_agents: () => "working" }, { pageSize: 1000 }), c = await w.connect(t);
	const model = await scriptedModel(t, [
		{ say: "for ada" }, { say: "for bob" },
		async () => { await c.send({ type: "input", turn: "a2", scope: "org", input: { id: "b2", text: "bob joins", by: bob } }); await new Promise((r) => setTimeout(r, 50)); return { call: ["list_agents", {}] }; },
		{ say: "for both" }, { say: "for the machine" },
	]);
	t.after(() => w.forget("acme-readers", "ops"));
	const ada = { person: "ada", since: "1", to: "console" }, bob = { person: "bob", since: "1", sender: "website", to: "web:1" }, machine = { sender: "machine/mac/1" };
	const turn = async (id: string, text: string, by: Body) => {
		await c.run(w.req(org, model, { org: "acme-readers", scope: "org", id, text, by }));
		assert.equal((await c.next())?.result?.failed, "");
	};
	await turn("a1", "ada asks", ada);
	await turn("b1", "bob asks", bob);
	await turn("a2", "ada asks again", ada);
	await turn("m1", "a report", machine);
	const read = async (own: Body) => {
		const res = await w.post("/v1/read", { org: "acme-readers", agent: "ops", scope: "org", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, own });
		assert.ok(res.body.entries.every((e: Body) => e.own === true));
		return res.body.entries.map((e: Body) => e.text ?? e.name);
	};
	assert.deepEqual(await read({ person: "ada", since: "1" }), ["ada asks", "for ada", "ada asks again", "list_agents"]);
	assert.deepEqual(await read({ person: "ada", since: "1", to: "web:1" }), []);
	assert.deepEqual(await read({ person: "bob", since: "1" }), ["bob asks", "for bob", "bob joins"]);
	assert.deepEqual(await read({ person: "bob", since: "2" }), []);
	assert.deepEqual(await read(machine), ["a report", "for the machine"]);
	assert.deepEqual(await read({}), []);

	// An agent on Ada's machine reports on what Bob asked of it: that is Bob's to read, and the machine's, but not Ada's.
	await turn("m2", "a report for bob", { ...ada, ...machine, for: { person: "bob", since: "1" } });
	assert.equal((await read({ person: "bob", since: "1", to: "console" })).at(0), "a report for bob");
	assert.ok(!(await read({ person: "ada", since: "1" })).includes("a report for bob"));
	assert.deepEqual(await read({ person: "ada", since: "1", ...machine }), ["a report for bob", "for the machine"]);

	// A worker from before kept no sender with a message. What it did about one is not shown as the reader's before it.
	for (const e of org.log) e.data = e.data.replaceAll(/"kind":"context-drop\/message","data":\{"person":"bob"[^}]*\}/g, '"kind":"pi.user"');
	assert.ok(org.holds("pi.user"));
	w.forget("acme-readers", "ops");
	assert.deepEqual(await read({ person: "ada", since: "1" }), ["ada asks", "for ada", "ada asks again", "list_agents"]);
	assert.deepEqual(await read({ person: "bob", since: "1" }), ["a report for bob", "for the machine"]);
});
