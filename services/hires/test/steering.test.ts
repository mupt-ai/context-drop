import assert from "node:assert/strict";
import { once } from "node:events";
import { test, type TestContext } from "node:test";
import { MemoryStorage, type SubmissionId } from "@earendil-works/pi-durable";
import { admission } from "../src/trace.ts";
import { type Body, orgServer, scopedOrg, scriptedModel, userTexts, waitFor, workerFixture } from "./fakes.ts";

const w = await workerFixture("shared");
const heldTools = [{ name: "held_tool", description: "Synthetic tool", safe: true }];
const offer = (c: Awaited<ReturnType<typeof w.connect>>, id: string, text: string, turn = "job-1", scope = "alpha") =>
	c.send({ type: "input", turn, scope, input: { id, text } });

test("bridge requires auth and sender-funded turns reject steering offers", { timeout: 8000 }, async (t) => {
	await assert.rejects(w.connect(t, "wrong"), /401/);
	const org = await scopedOrg(t), model = await scriptedModel(t, [{ call: ["held_tool", {}] }]), c = await w.connect(t);
	t.after(() => w.forget("scope-test", "sender-rejects-offers"));
	org.authorized.set("paid", "private");
	await c.run(w.req(org, model, { org: "scope-test", agent: "sender-rejects-offers", id: "paid", scope: "private", key: "fake-key", sender_plan: true, tools: heldTools }));
	await org.toolOpen;
	const closed = once(c.socket, "close", { signal: AbortSignal.timeout(3000) });
	await offer(c, "not-allowed", "another payer", "paid", "private");
	assert.deepEqual([(await closed)[0], model.seen.length], [1008, 1]);
});

for (const scenario of ["offer", "handoff", "both"] as const) {
	test(`parallel tools finish before ${scenario}`, { timeout: 8000 }, async (t) => {
		const org = await scopedOrg(t), model = await scriptedModel(t, [{ calls: [["held_tool", {}], ["held_tool", {}]] }, { say: "done" }, { say: "beta" }]), c = await w.connect(t);
		t.after(() => w.forget("scope-test", scenario));
		const run = async (scope: string) => { org.authorized.set(scope, scope); await c.run(w.req(org, model, { org: "scope-test", agent: scenario, id: scope, scope, key: `fake-${scope}`, text: `${scope} input`, tools: heldTools })); };
		await run("alpha");
		await org.toolOpen;
		const withOffer = scenario !== "handoff", withHandoff = scenario !== "offer";
		if (withOffer) await offer(c, "b", "same authority push", "alpha", "alpha");
		if (withHandoff) await c.send({ type: "handoff", id: "alpha" });
		const pong = once(c.socket, "pong", { signal: AbortSignal.timeout(3000) });
		c.socket.ping(); await pong;
		assert.equal(model.seen.length, 1);
		org.releaseTool();
		const first = await c.next();
		assert.deepEqual([first?.status, first?.result, org.calls.length, model.seen.length], [200, { failed: "", accepted: withOffer ? ["b"] : [] }, 2, withOffer ? 2 : 1]);
		if (withOffer) assert.ok(model.seen[1].messages.slice(-3).map((m: Body) => m.role).join(",") === "tool,tool,user" && /same authority push/.test(JSON.stringify(model.seen[1].messages.at(-1))));
		if (withHandoff) {
			await run("beta");
			assert.equal((await c.next())?.status, 200);
			const beta = JSON.stringify(model.seen.at(-1)!.messages);
			assert.ok(/beta input/.test(beta) && !/alpha input|synthetic tool result|same authority push/.test(beta) && model.headers.at(-1)!.authorization === "Bearer fake-beta");
		}
		assert.ok(org.requests.every((r) => r.path.endsWith("/open") || r.path.endsWith("/commit")));
	});
}

async function runSteered(t: TestContext, orgName: string, org: Awaited<ReturnType<typeof orgServer>>, model: Awaited<ReturnType<typeof scriptedModel>>, c: Awaited<ReturnType<typeof w.connect>>) {
	t.after(() => w.forget(orgName, "ops"));
	const req = w.req(org, model, { org: orgName, scope: "alpha" });
	await c.run(req);
	return { req, res: await c.next() };
}

test("fast tool push, offer dedup, withdrawal on failure, and multi-offer ordering", async (t) => {
	// 1. Fast individual tool boundary push
	const c0 = await w.connect(t), org0 = await orgServer(t, { list_agents: () => "fast result" });
	const m0 = await scriptedModel(t, [async () => { await offer(c0, "job-2", "during tools"); return { call: ["list_agents", {}] }; }, { say: "done" }]);
	const r0 = await runSteered(t, "boundary-single", org0, m0, c0);
	assert.deepEqual([r0.res?.result, m0.seen.length, m0.seen[1].messages.slice(-2).map((m: Body) => m.role)], [{ failed: "", accepted: ["job-2"] }, 2, ["tool", "user"]]);
	assert.ok(org0.placed.has("job-2"));
	assert.match(JSON.stringify(m0.seen[1].messages.at(-1)), /during tools/);

	// 2. Steered offer accepted during model run is idempotent if sent standalone later
	const c1 = await w.connect(t), org1 = await orgServer(t);
	const m1 = await scriptedModel(t, [async () => { await offer(c1, "job-2", "one more thing"); await waitFor(() => org1.holds("one more thing")); return { say: "first" }; }, { say: "second" }]);
	assert.deepEqual((await runSteered(t, "steer-race", org1, m1, c1)).res?.result, { failed: "", accepted: ["job-2"] });
	const dup = await w.turn(w.req(org1, m1, { org: "steer-race", scope: "alpha", id: "job-2", text: "one more thing" }), t);
	assert.deepEqual([dup.body, m1.seen.length, userTexts(m1.seen[1]).filter((u) => u.includes("one more thing")).length], [{ failed: "", accepted: [] }, 2, 1]);

	// 3. Offer queued behind failing run is withdrawn unseen and delivered on its own turn
	let failing = true;
	const c2 = await w.connect(t), org2 = await orgServer(t);
	const m2 = await scriptedModel(t, [async () => {
		if (!failing) return { say: "deploy done" };
		await offer(c2, "job-2", "and the deploy?");
		await waitFor(() => org2.holds("and the deploy?"));
		return { refuse: [401, { error: { message: "invalid x-api-key" } }] };
	}]);
	const r2 = await runSteered(t, "steer-failed", org2, m2, c2);
	assert.ok(/invalid x-api-key|401/.test(r2.res?.result?.failed ?? "") && r2.res?.result?.accepted.length === 0);
	assert.ok(!org2.placed.has("job-2"));
	failing = false;
	const own = await w.turn(w.req(org2, m2, { org: "steer-failed", scope: "alpha", id: "job-2", text: "and the deploy?" }), t);
	assert.ok(org2.placed.has("job-2"));
	assert.deepEqual([own.body, userTexts(m2.seen.at(-1)!).filter((u) => u.includes("and the deploy?")).length], [{ failed: "", accepted: [] }, 1]);

	// 4. Two follow-ups preserve order and receipts across a cold retry
	const c3 = await w.connect(t), org3 = await orgServer(t, { list_agents: async () => { await offer(c3, "job-2", "second"); await offer(c3, "job-3", "third"); await waitFor(() => org3.holds("third")); return "working"; } });
	const m3 = await scriptedModel(t, [{ call: ["list_agents", {}] }, { say: "answered second" }, { say: "answered third" }]);
	const r3 = await runSteered(t, "ordered", org3, m3, c3);
	assert.deepEqual([r3.res?.result, userTexts(m3.seen.at(-1)!)], [{ failed: "", accepted: ["job-2", "job-3"] }, [r3.req.text, "second", "third"]]);
	const calls = m3.seen.length, replay = await w.turn({ ...r3.req, agent: "ops-cold", replay: ["job-2", "job-3"] }, t);
	assert.deepEqual([replay.status, replay.body, m3.seen.length], [200, { failed: "", accepted: ["job-2", "job-3"] }, calls]);
});

test("lost receipt reconciles durably admitted offer and rejects revoked replay", { timeout: 12000 }, async (t) => {
	const org = await scopedOrg(t), model = await scriptedModel(t, [{ call: ["held_tool", {}] }, { say: "recovered" }, { say: "next done" }]);
	t.after(() => w.forget("scope-test", "reconnect"));
	const base = w.req(org, model, { org: "scope-test", agent: "reconnect", scope: "alpha", key: "fake-key", tools: heldTools });
	const primary = { ...base, id: "primary", text: "first primary" };
	const first = await w.connect(t);
	org.authorized.set("primary", "alpha");
	await first.run(primary);
	await org.toolOpen;
	await offer(first, "offered", "distinct offered input", "primary");
	await waitFor(() => org.holds("distinct offered input", "alpha"));
	first.socket.terminate(); org.releaseTool();

	const second = await w.connect(t);
	await second.run({ ...primary, replay: ["offered"] });
	await offer(second, "offered", "distinct offered input", "primary");
	const receipt = await second.next();
	assert.deepEqual([receipt?.type, receipt?.status, receipt?.result?.accepted], ["receipt", 200, ["offered"]]);
	org.authorized.set("next", "alpha");
	await second.run({ ...base, id: "next", text: "same scope next" });
	assert.equal((await second.next())?.status, 200);
	const last = JSON.stringify(model.seen.at(-1)!.messages);
	assert.deepEqual([/same scope next/.test(last), (last.match(/distinct offered input/g) ?? []).length, (last.match(/first primary/g) ?? []).length], [true, 1, 1]);

	const before = model.seen.length, denied = await w.connect(t);
	org.authorized.delete("primary");
	await denied.run({ ...primary, replay: ["offered"] });
	assert.ok((await denied.next())?.status !== 200 && model.seen.length === before);
});

for (const phase of ["queued", "active"] as const) {
	test(`cold restart with B ${phase} waits for B from journal and never places it twice`, async (t) => {
		let step = 0;
		const c = await w.connect(t), cold = await orgServer(t, { list_agents: () => "working" });
		const org = await orgServer(t, { list_agents: async () => {
			if (++step === 1) { await offer(c, "job-2", "check the build"); await waitFor(() => org.holds("check the build")); if (phase === "queued") cold.log.push(...org.log); }
			else if (phase === "active" && step === 2) cold.log.push(...org.log);
			return "working";
		} });
		const first = await scriptedModel(t, phase === "queued" ? [{ call: ["list_agents", {}] }, { say: "second" }] : [{ call: ["list_agents", {}] }, { call: ["list_agents", {}] }, { say: "second" }]);
		const model = await scriptedModel(t, [async (body) => { await new Promise((r) => setTimeout(r, 30)); return { say: userTexts(body).some((s) => s.includes("check the build")) ? "build green" : "first" }; }]);
		const name = `restart-${phase}`, r = await runSteered(t, name, org, first, c);
		assert.deepEqual([r.res?.result, cold.log.length > 0], [{ failed: "", accepted: ["job-2"] }, true]);
		const coldReq = (agent: string, extra: Body = {}) => w.req(cold, model, { org: name, scope: "alpha", agent, ...extra });
		assert.deepEqual([(await w.turn(coldReq("cold-unauth"), t)).status, (await w.turn(coldReq("cold-paid", { sender_plan: true, replay: ["job-2"] }), t)).status, model.seen.length], [500, 500, 0]);
		const recovered = await w.turn(coldReq("cold-ok", { replay: ["job-2"] }), t);
		assert.deepEqual([recovered.status, recovered.body, cold.holds("build green")], [200, { failed: "", accepted: ["job-2"] }, true]);
		const replay = await w.turn(coldReq("cold-replay", { replay: ["job-2"] }), t);
		assert.deepEqual([replay.status, replay.body, model.seen.flatMap(userTexts).filter((s) => s.includes("check the build")).length], [200, { failed: "", accepted: ["job-2"] }, 1]);
	});
}

test("lost sender receipt, opaque A->B->A isolation, uncertain live disconnect, and withdrawal suffix bound", { timeout: 10000 }, async (t) => {
	const org = await scopedOrg(t), model = await scriptedModel(t, [{ say: "alpha complete" }, { say: "beta complete" }, { say: "alpha followup" }]);
	t.after(() => { w.forget("scope-test", "sender-iso"); w.forget("scope-test", "uncertain-paid"); });
	const run = async (c: Awaited<ReturnType<typeof w.connect>>, id: string, scope: string, key: string, text: string) => {
		org.authorized.set(id, scope);
		await c.run(w.req(org, model, { org: "scope-test", agent: "sender-iso", id, scope, key, text, sender_plan: true, tools: [] }));
		assert.equal((await c.next())?.status, 200);
	};
	const first = await w.connect(t), second = await w.connect(t);
	await run(first, "a1", "scope-a", "fake-payer-a", "alpha private");
	first.socket.terminate();
	await run(second, "a1", "scope-a", "fake-payer-a", "alpha private");
	assert.equal(model.seen.length, 1);
	await run(second, "b1", "scope-b", "fake-payer-b", "beta private");
	await run(second, "a2", "scope-a", "fake-payer-a", "alpha next");
	const [p0, p1, p2] = model.seen.map((m) => JSON.stringify(m.messages));
	assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-payer-a", "Bearer fake-payer-b", "Bearer fake-payer-a"]);
	assert.ok(/alpha private/.test(p0) && /beta private/.test(p1) && !/alpha private|alpha complete/.test(p1) && /alpha private/.test(p2) && /alpha next/.test(p2) && !/beta private|beta complete/.test(p2));
	assert.ok(org.requests.some((r) => r.path.endsWith("/open")) && org.requests.some((r) => r.path.endsWith("/commit")) && org.requests.every((r) => org.authorized.get(r.turn) === r.scope));

	const entered = Promise.withResolvers<void>(), blocked = Promise.withResolvers<void>();
	t.after(() => blocked.resolve());
	const slow = await scriptedModel(t, [async () => { entered.resolve(); await blocked.promise; return { say: "late" }; }, { say: "duplicate" }]);
	const paidReq = w.req(org, slow, { org: "scope-test", agent: "uncertain-paid", id: "paid-1", scope: "scope-u", key: "fake-payer", sender_plan: true, tools: [] });
	org.authorized.set("paid-1", "scope-u");
	const s1 = await w.connect(t), s2 = await w.connect(t);
	await s1.run(paidReq); await entered.promise; s1.socket.terminate();
	await s2.run(paidReq);
	assert.deepEqual([(await s2.next())?.status, slow.seen.length], [423, 1]);

	const id = await new MemoryStorage().mintId<SubmissionId>();
	for (const count of [1, 49, 50, 51, 100_000]) for (const replay of [false, true]) {
		let reads = 0;
		const next = await admission({ async submissionByRequest(conversationId, requestId) {
			assert.ok(++reads < 40);
			const i = Number(requestId.split("~")[1] ?? 0), base = { id, conversationId, requestId, type: "input" as const };
			return i < count ? { ...base, status: "unanswered", reason: "aborted" } : i === count && replay ? { ...base, status: "queued" } : undefined;
		} }, "job");
		assert.deepEqual([next.requestId, !!next.record], [`job~${count}`, replay]);
	}
});

for (const phase of ["tools", "model"] as const) {
	test(`20 messages during ${phase} reach the next model request in order`, { timeout: 12000 }, async (t) => {
		const c = await w.connect(t);
		const texts = Array.from({ length: 20 }, (_, i) => `DM number ${i + 1}`);
		const ids = texts.map((_, i) => `dm-${i + 1}`);
		const burst = async () => {
			for (const [i, text] of texts.entries()) await offer(c, ids[i], text);
			await offer(c, ids[0], texts[0]);
			// All frames reached the worker. Do not wait for journal commits before ending the round.
			const pong = once(c.socket, "pong", { signal: AbortSignal.timeout(3000) });
			c.socket.ping();
			await pong;
		};
		const org = await orgServer(t, { list_agents: async () => { await burst(); return "working"; } });
		const model = await scriptedModel(t, [
			phase === "tools" ? { call: ["list_agents", {}] } : async () => { await burst(); return { say: "first" }; },
			{ say: "done" },
		]);
		const { req, res } = await runSteered(t, `burst-${phase}`, org, model, c);
		assert.deepEqual(userTexts(model.seen[1]), [req.text, ...texts]);
		assert.equal(model.seen.length, 2);
		assert.deepEqual(res?.result, { failed: "", accepted: ids });
		const replay = await w.turn({ ...req, agent: "ops-cold", replay: ids }, t);
		assert.deepEqual([replay.status, replay.body, model.seen.length], [200, res?.result, 2]);
	});
}

test("same-conversation follow-up before send steers into one consolidated send without duplicating side effects", { timeout: 10000 }, async (t) => {
	const sendTool = { name: "send", description: "Send a message.", schema: { type: "object", properties: { to: { type: "string" }, text: { type: "string" } } } };
	const startTool = { name: "start_agent", description: "Start an agent.", schema: { type: "object", properties: { name: { type: "string" } } } };
	const stopTool = { name: "stop_agent", description: "Stop an agent.", schema: { type: "object", properties: { id: { type: "string" } } } };
	const c = await w.connect(t);
	const org = await orgServer(t, {
		start_agent: () => "started agy-1",
		stop_agent: () => "stopped old-1",
		send: () => "sent",
	});
	const model = await scriptedModel(t, [
		async () => {
			await offer(c, "job-2", "and kill the old agent", "job-1", "dm");
			const pong = once(c.socket, "pong", { signal: AbortSignal.timeout(3000) });
			c.socket.ping();
			await pong;
			return { calls: [["start_agent", { name: "agy" }], ["send", { to: "slack:D0CQBDL9QB1", text: "switched agents to agy" }]] };
		},
		(body) => {
			assert.ok(userTexts(body).some((u) => u.includes("and kill the old agent")), "follow-up should surface before consolidated send");
			return { calls: [["stop_agent", { id: "old-1" }], ["send", { to: "slack:D0CQBDL9QB1", text: "switched to agy and killed old-1" }]] };
		},
		{ say: "done" },
	]);
	t.after(() => w.forget("steer-before-send", "kobe"));
	const req = w.req(org, model, { org: "steer-before-send", agent: "kobe", scope: "dm", text: "switch agents to agy", tools: [startTool, stopTool, sendTool] });
	await c.run(req);
	const res = await c.next();
	assert.deepEqual(res?.result, { failed: "", accepted: ["job-2"] });
	const byTool = (name: string) => org.calls.filter((call) => call.tool === name);
	assert.equal(byTool("start_agent").length, 1);
	assert.equal(byTool("stop_agent").length, 1);
	assert.deepEqual(byTool("send").map((call) => call.args.text), ["switched to agy and killed old-1"]);
	assert.deepEqual(byTool("send")[0].seen, ["job-2"]);
});

test("deferred send waits for delayed WS offer, bounds lost offer wait, and never replays on reconnect", { timeout: 15000 }, async (t) => {
	const sendTool = { name: "send", description: "Send a message.", schema: { type: "object", properties: { to: { type: "string" }, text: { type: "string" } } } };

	// 1. Server defers stale send while WS offer is still in flight; delayed WS delivery lands before next model round.
	const c1 = await w.connect(t);
	const delivered1: string[] = [];
	let pushed = false;
	const org1 = await orgServer(t, {
		send: (args, body) => {
			if (!Array.isArray(body.seen) || !body.seen.includes("job-2")) {
				if (!pushed) {
					pushed = true;
					setTimeout(() => void offer(c1, "job-2", "and kill the old agent", "job-1", "dm"), 30);
				}
				return { deferred: true, pending: ["job-2"], text: "deferred: newer message arrived" };
			}
			delivered1.push(args.text);
			return "sent";
		},
	});
	const model1 = await scriptedModel(t, [
		{ call: ["send", { to: "slack:D0CQBDL9QB1", text: "stale first reply" }] },
		(body) => {
			assert.ok(userTexts(body).some((u) => u.includes("and kill the old agent")));
			return { call: ["send", { to: "slack:D0CQBDL9QB1", text: "consolidated after delay" }] };
		},
		{ say: "done" },
	]);
	t.after(() => w.forget("steer-delayed-ws", "kobe"));
	await c1.run(w.req(org1, model1, { org: "steer-delayed-ws", agent: "kobe", scope: "dm", text: "switch agents to agy", tools: [sendTool] }));
	const r1 = await c1.next();
	assert.deepEqual(r1?.result, { failed: "", accepted: ["job-2"] });
	assert.deepEqual(delivered1, ["consolidated after delay"]);

	// 2. Lost WS offer (socket stays open) bounds its wait, does not re-defer a retry, and leaves the
	// un-accepted offer for eventual delivery on its own turn.
	const c2 = await w.connect(t);
	const delivered2: string[] = [];
	const org2 = await orgServer(t, {
		send: (args, body) => {
			if (body.turn === "job-1" && (!Array.isArray(body.seen) || !body.seen.includes("lost-job"))) {
				return { deferred: true, pending: ["lost-job"], text: "deferred: newer message arrived" };
			}
			delivered2.push(args.text);
			return "sent";
		},
	});
	const model2 = await scriptedModel(t, [
		{ call: ["send", { to: "slack:D0CQBDL9QB1", text: "first attempt" }] },
		{ call: ["send", { to: "slack:D0CQBDL9QB1", text: "retry after timeout" }] },
		{ say: "waited cleanly" },
		{ call: ["send", { to: "slack:D0CQBDL9QB1", text: "answered lost follow-up" }] },
		{ say: "done follow-up" },
	]);
	t.after(() => w.forget("steer-lost-ws", "kobe"));
	const req2 = w.req(org2, model2, { org: "steer-lost-ws", agent: "kobe", scope: "dm", text: "switch agents to agy", tools: [sendTool] });
	await c2.run(req2);
	const r2 = await c2.next(8000);
	assert.deepEqual(r2?.result, { failed: "", accepted: [] });
	assert.deepEqual(delivered2, ["retry after timeout"]);
	assert.equal(org2.calls.length, 2);
	assert.deepEqual(org2.calls[1].seen, ["lost-job"]);
	// Because "lost-job" was not in `accepted`, the server runs it as its own next turn and delivers it.
	const followUp = await w.turn({ ...req2, id: "lost-job", text: "and kill the old agent" }, t);
	assert.deepEqual(followUp.body, { failed: "", accepted: [] });
	assert.deepEqual(delivered2, ["retry after timeout", "answered lost follow-up"]);

	// 3. Disconnect mid-wait on deferred send; reconnect never replays stale send and delivers one consolidated reply.
	const c3a = await w.connect(t);
	const delivered3: string[] = [];
	const deferredHit = Promise.withResolvers<void>();
	const org3 = await orgServer(t, {
		send: (args, body) => {
			if (!Array.isArray(body.seen) || !body.seen.includes("job-2")) {
				deferredHit.resolve();
				return { deferred: true, pending: ["job-2"], text: "deferred: newer message arrived" };
			}
			delivered3.push(args.text);
			return "sent";
		},
	});
	const model3 = await scriptedModel(t, [
		{ call: ["send", { to: "slack:D0CQBDL9QB1", text: "stale before disconnect" }] },
		(body) => {
			assert.ok(userTexts(body).some((u) => u.includes("and kill the old agent")));
			return { call: ["send", { to: "slack:D0CQBDL9QB1", text: "consolidated after reconnect" }] };
		},
		{ say: "done" },
	]);
	t.after(() => w.forget("steer-reconnect", "kobe"));
	const req3 = w.req(org3, model3, { org: "steer-reconnect", agent: "kobe", scope: "dm", text: "switch agents to agy", tools: [sendTool] });
	await c3a.run(req3);
	await deferredHit.promise;
	c3a.socket.terminate();

	const c3b = await w.connect(t);
	await c3b.run({ ...req3, replay: ["job-2"] });
	await offer(c3b, "job-2", "and kill the old agent", "job-1", "dm");
	const r3 = await c3b.next();
	assert.deepEqual(r3?.result, { failed: "", accepted: ["job-2"] });
	assert.deepEqual(delivered3, ["consolidated after reconnect"]);
	assert.equal(org3.calls.filter((call) => call.args.text === "stale before disconnect").length, 1);
});
