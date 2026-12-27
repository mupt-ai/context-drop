import assert from "node:assert/strict";
import { once } from "node:events";
import type { AddressInfo } from "node:net";
import { after, before, test, type TestContext } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { connectAgent, runAgentTurn, scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-bridge";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");

let endpoint = "";
before(async () => {
	await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
	endpoint = `ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`;
});
after(() => server.close());

const connect = (t: TestContext) => connectAgent(endpoint, "synthetic-bridge", t);
const tools = [{ name: "held_tool", description: "Synthetic tool", safe: true }];

test("the unary turn endpoint is gone", async () => {
	const url = endpoint.replace(/^ws/, "http").replace(/\/v1\/agent$/, "/v1/turn");
	const response = await fetch(url, { method: "POST", headers: { "X-Agents-Token": "synthetic-bridge", "Content-Type": "application/json" }, body: "{}" });
	assert.equal(response.status, 404);
});

test("a sender-funded turn rejects steering offers", { timeout: 8000 }, async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([{ call: ["held_tool", {}] }]);
	const agent = "sender-rejects-offers";
	t.after(() => { org.releaseTool(); org.server.close(); model.server.close(); forget("scope-test", agent); });
	const c = await connect(t);
	org.authorized.set("paid", "private");
	await c.run({
		org: "scope-test", agent, id: "paid", scope: "private", key: "fake-key", text: "paid private input", sender_plan: true,
		api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, tools,
	});
	await org.toolOpen;
	const closed = once(c.socket, "close", { signal: AbortSignal.timeout(3000) });
	await c.send({ type: "offer", turn: "paid", scope: "private", input: { id: "not-allowed", text: "another payer's input" } });
	const [code] = await closed;
	assert.equal(code, 1008);
	assert.equal(model.seen.length, 1);
});

async function waitForLog(org: Awaited<ReturnType<typeof scopedOrg>>, scope: string, text: string) {
	const deadline = Date.now() + 3000;
	while (!org.logs.get(scope)?.some((e) => e.data.includes(text))) {
		assert.ok(Date.now() < deadline, `journal for ${scope} never committed "${text}"`);
		await sleep(5);
	}
}

for (const scenario of ["compatible", "different payer"] as const) {
	test(`worker receives push during a parallel tool round: ${scenario}`, { timeout: 8000 }, async (t) => {
		const org = await scopedOrg();
		const model = await scriptedModel([{ calls: [["held_tool", {}], ["held_tool", {}]] }, { say: "done" }]);
		const agent = `bridge-${scenario}`;
		t.after(() => { org.releaseTool(); org.server.close(); model.server.close(); forget("scope-test", agent); });
		const c = await connect(t);
		assert.deepEqual(c.frames, [], "idle worker must not poll for an input");
		const run = async (id: string, scope: string, text: string, key: string) => {
			org.authorized.set(id, scope);
			await c.run({ org: "scope-test", agent, id, scope, key, text, api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, tools });
		};
		await run("a", "alpha", "alpha input", "fake-a");
		await org.toolOpen;
		if (scenario === "compatible") {
			await c.send({ type: "offer", turn: "a", scope: "alpha", input: { id: "b", text: "same authority push" } });
		} else {
			await c.send({ type: "handoff", id: "a" });
		}
		org.releaseTool();
		const first = await c.next();
		assert.equal(first?.status, 200, JSON.stringify(first));
		assert.equal(first?.id, "a");
		assert.equal(org.calls.length, 2, "parallel batch did not finish both tools");
		if (scenario === "compatible") {
			assert.deepEqual(first.result?.steered, ["b"]);
			assert.deepEqual(model.seen[1].messages.slice(-3).map((m: { role: string }) => m.role), ["tool", "tool", "user"]);
			assert.match(JSON.stringify(model.seen[1].messages.at(-1)), /same authority push/);
		} else {
			assert.equal(first.result?.failed, "", "a completed tool-boundary handoff is not a failure");
			assert.equal(model.seen.length, 1, "old payer was billed for another model request");
			await run("b", "beta", "beta input", "fake-b");
			assert.equal((await c.next())?.status, 200);
			assert.match(JSON.stringify(model.seen[1].messages), /beta input/);
			assert.doesNotMatch(JSON.stringify(model.seen[1].messages), /alpha input|synthetic tool result/);
			assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-a", "Bearer fake-b"]);
		}
		assert.equal(model.seen.length, 2);
		assert.ok(org.requests.every((r) => r.path.endsWith("/open") || r.path.endsWith("/commit")));
	});
}

test("offer before cross-scope handoff gets the next model opportunity", { timeout: 10000 }, async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([
		{ calls: [["held_tool", {}], ["held_tool", {}]] },
		{ say: "same scope answer" },
		{ say: "other scope answer" },
	]);
	const agent = "handoff-after-offer";
	t.after(() => {
		org.releaseTool();
		org.server.closeAllConnections();
		org.server.close();
		model.server.closeAllConnections();
		model.server.close();
		forget("scope-test", agent);
	});
	const c = await connect(t);
	const run = async (id: string, scope: string, text: string) => {
		org.authorized.set(id, scope);
		await c.run({
			org: "scope-test", agent, id, scope, text, key: `fake-${scope}`, api: org.url, token: "cdh_test",
			model: { provider: "custom", model: "fake", base_url: model.url }, tools,
		});
	};
	await run("primary", "alpha", "alpha primary");
	await org.toolOpen;
	// The route sends this compatible offer, then sees beta at the first
	// unoffered position and asks for handoff while alpha's tools are held.
	await c.send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offer", text: "durably offered alpha input" } });
	await c.send({ type: "handoff", id: "primary" });
	const pong = once(c.socket, "pong", { signal: AbortSignal.timeout(3000) });
	c.socket.ping("after-handoff");
	await pong; // Both application frames passed the worker's message handlers.
	await waitForLog(org, "alpha", "durably offered alpha input");
	assert.equal(model.seen.length, 1, "the primary tool round is still blocked");
	org.releaseTool();

	const alpha = await c.next();
	assert.equal(alpha?.status, 200, JSON.stringify(alpha));
	assert.equal(alpha?.id, "primary");
	assert.deepEqual(alpha?.result, { steered: ["offer"], failed: "" });
	assert.equal(model.seen.length, 2, "the adopted offer was settled without a model opportunity");
	assert.equal(org.calls.length, 2, "handoff interrupted the active parallel tool round");
	const afterTools = model.seen[1].messages.slice(-3) as Array<{ role: string; content: unknown }>;
	assert.deepEqual(afterTools.map((m) => m.role), ["tool", "tool", "user"]);
	assert.match(JSON.stringify(afterTools.at(-1)?.content), /durably offered alpha input/);

	await run("beta", "beta", "unrelated beta input");
	const beta = await c.next();
	assert.deepEqual([beta?.id, beta?.status], ["beta", 200]);
	assert.equal(model.seen.length, 3);
	assert.match(JSON.stringify(model.seen[2].messages), /unrelated beta input/);
	assert.doesNotMatch(JSON.stringify(model.seen[2].messages), /alpha primary|durably offered alpha input|synthetic tool result/);
	assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-alpha", "Bearer fake-alpha", "Bearer fake-beta"]);
});

test("lost receipt: reconnect reconciles a durably admitted offer before the next same-scope input", { timeout: 12000 }, async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([{ call: ["held_tool", {}] }, { say: "recovered" }, { say: "next done" }]);
	const agent = "synthetic-reconnect-agent";
	t.after(() => { org.releaseTool(); org.server.close(); model.server.close(); forget("scope-test", agent); });
	const base = { org: "scope-test", agent, scope: "alpha", key: "fake-key", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, tools };
	const run = async (c: Awaited<ReturnType<typeof connect>>, id: string, text: string, extra: object = {}) => {
		org.authorized.set(id, "alpha");
		await c.run({ ...base, id, text, ...extra });
	};
	const first = await connect(t);
	await run(first, "primary", "first primary");
	await org.toolOpen;
	await first.send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offered", text: "distinct offered input" } });
	// Await the actual durable log, not merely the socket write or tool start.
	await waitForLog(org, "alpha", "distinct offered input");
	// The server loses the connection/receipt after admission, while the tool is held.
	first.socket.terminate();
	org.releaseTool();
	const second = await connect(t);
	await run(second, "primary", "first primary", { steer_replay: ["offered"] });
	// The server knows the ID was offered but not whether it reached pi. Re-send
	// it on this connection too; the journal already contains its admission.
	await second.send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offered", text: "distinct offered input" } });
	const receipt = await second.next();
	assert.equal(receipt?.type, "receipt");
	assert.equal(receipt?.status, 200, JSON.stringify(receipt));
	assert.deepEqual(receipt?.result?.steered, ["offered"]);
	await run(second, "next", "same scope next");
	const next = await second.next();
	assert.equal(next?.status, 200, JSON.stringify(next));
	const last = JSON.stringify(model.seen.at(-1)!.messages);
	assert.match(last, /same scope next/);
	assert.equal((last.match(/distinct offered input/g) ?? []).length, 1, "recovered offer duplicated in history");
	assert.equal((last.match(/first primary/g) ?? []).length, 1, "primary duplicated in history");
	// A revoked context may not resume even if this process has a warm copy.
	const before = model.seen.length;
	const denied = await connect(t);
	org.authorized.delete("primary");
	await denied.run({ ...base, id: "primary", text: "first primary", steer_replay: ["offered"] });
	const rejected = await denied.next();
	assert.ok(rejected);
	assert.notEqual(rejected.status, 200, "revoked replay must fail closed");
	assert.equal(model.seen.length, before, "revoked replay reached the provider");
});

test("lost sender receipt is recovered without paying twice or crossing payer scope", { timeout: 10000 }, async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([{ say: "alpha complete" }, { say: "beta complete" }]);
	const agent = "sender-recovery";
	t.after(() => { org.server.close(); model.server.close(); forget("scope-test", agent); });
	const run = async (c: Awaited<ReturnType<typeof connect>>, id: string, scope: string, key: string, text: string) => {
		org.authorized.set(id, scope);
		await c.run({ org: "scope-test", agent, id, scope, key, text, sender_plan: true, api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } });
		const receipt = await c.next();
		assert.equal(receipt?.status, 200, JSON.stringify(receipt));
		return receipt;
	};
	const first = await connect(t);
	await run(first, "alpha", "alpha-scope", "fake-payer-alpha", "alpha private input");
	// The durable run is done, but its receipt is not delivered to the org.
	first.socket.terminate();
	const second = await connect(t);
	await run(second, "alpha", "alpha-scope", "fake-payer-alpha", "alpha private input");
	assert.equal(model.seen.length, 1, "replay spent on a second provider request");
	await run(second, "beta", "beta-scope", "fake-payer-beta", "beta private input");
	assert.equal(model.seen.length, 2);
	assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-payer-alpha", "Bearer fake-payer-beta"]);
	assert.match(JSON.stringify(model.seen[1].messages), /beta private input/);
	assert.doesNotMatch(JSON.stringify(model.seen[1].messages), /alpha private input|alpha complete/);
});

test("uncertain in-flight paid call is parked, not automatically sent again after disconnect", { timeout: 8000 }, async (t) => {
	const org = await scopedOrg();
	let entered!: () => void;
	const requested = new Promise<void>((resolve) => { entered = resolve; });
	let release!: () => void;
	const blocked = new Promise<void>((resolve) => { release = resolve; });
	const model = await scriptedModel([async () => { entered(); await blocked; return { say: "too late" }; }, { say: "duplicate paid call" }]);
	const agent = "uncertain-paid-call";
	t.after(() => { release(); org.server.close(); model.server.close(); forget("scope-test", agent); });
	const req = { org: "scope-test", agent, id: "input", scope: "scope-a", key: "fake-payer", text: "private input", sender_plan: true, api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url } };
	org.authorized.set("input", "scope-a");
	const first = await connect(t);
	await first.run(req);
	await requested;
	assert.equal(model.seen.length, 1, "the first fake provider request must have reached the network boundary");
	// The provider may have charged for that request even though the receipt and
	// response are lost. Reopening the same scope must not send it a second time.
	first.socket.terminate();
	const second = await connect(t);
	await second.run(req);
	const outcome = await Promise.race([
		second.next().then((frame) => ({ kind: "receipt" as const, frame })).catch(() => ({ kind: "closed" as const })),
		sleep(500).then(() => ({ kind: "parked" as const })),
	]);
	assert.equal(model.seen.length, 1, `uncertain paid call was sent again (${outcome.kind})`);
	if (outcome.kind === "receipt") assert.notEqual(outcome.frame?.status, 200, "uncertain call reported successful without reconciliation");
});

test("opaque scopes isolate the same hire's journals, model history and payer across switches", async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([{ say: "synthetic response" }]);
	t.after(() => { forget("scope-test", "ops"); org.server.close(); model.server.close(); });
	const jobs = [
		{ id: "job-a1", scope: "linked-a", text: "private alpha", key: "fake-key-a" },
		{ id: "job-b1", scope: "unlinked-b", text: "private beta", key: "fake-key-b" },
		{ id: "job-a2", scope: "linked-a", text: "alpha followup", key: "fake-key-a" },
	];
	for (const j of jobs) {
		org.authorized.set(j.id, j.scope);
		const res = await runAgentTurn(endpoint, "synthetic-bridge", { ...j, org: "scope-test", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, system: "synthetic", tools: [] }, t);
		assert.equal(res.status, 200, JSON.stringify(res.body));
		assert.equal(res.body.failed, "", JSON.stringify(res.body));
	}
	assert.equal(model.seen.length, 3);
	const prompt = (n: number) => JSON.stringify(model.seen[n].messages);
	assert.match(prompt(0), /private alpha/);
	assert.match(prompt(1), /private beta/);
	assert.doesNotMatch(prompt(1), /private alpha|alpha followup/);
	assert.match(prompt(2), /private alpha/);
	assert.match(prompt(2), /alpha followup/);
	assert.doesNotMatch(prompt(2), /private beta/);
	assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-key-a", "Bearer fake-key-b", "Bearer fake-key-a"]);
	assert.ok(org.requests.some((r) => r.path.endsWith("/open")));
	assert.ok(org.requests.some((r) => r.path.endsWith("/commit")));
	assert.ok(org.requests.every((r) => org.authorized.get(r.turn) === r.scope));
});

test("revoked scope fails closed before any model request", async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([{ say: "must not run" }]);
	t.after(() => { forget("scope-revoked", "ops"); org.server.close(); model.server.close(); });
	const res = await runAgentTurn(endpoint, "synthetic-bridge", { org: "scope-revoked", agent: "ops", id: "revoked", scope: "revoked-scope", text: "must not leave", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, key: "fake-key", tools: [] }, t);
	assert.ok(res.status !== 200 || res.body.failed, JSON.stringify(res));
	assert.equal(model.seen.length, 0);
	assert.equal(org.calls.length, 0);
});
