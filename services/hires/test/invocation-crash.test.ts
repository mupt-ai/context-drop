import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { test, type TestContext } from "node:test";
import { type Body, connectAgent, listen, scopedOrg, scriptedModel } from "./fakes.ts";

const token = "synthetic-intent-worker", scope = "intent-scope";
const subKey = JSON.stringify({ provider: "fake", accessToken: "fake-plan-key", expiresAt: "2099-01-01T00:00:00Z" });
type Marker = { input: string; task: string; checkpoint: string };

async function startWorker(t: TestContext, opaqueUpstream?: string) {
	const child = spawn(process.execPath, ["--input-type=module", "--eval", `
		const { useSdk } = await import(${JSON.stringify(new URL("../src/subscriptions.ts", import.meta.url).href)});
		const upstream = ${JSON.stringify(opaqueUpstream ?? "")};
		useSdk(upstream ? { async handle(req) { process.send({ sdk: true }); return fetch(upstream + "/chat/completions", { method: "POST", body: await req.text(), signal: req.signal }); } } : {});
		const { server } = await import(${JSON.stringify(new URL("../src/server.ts", import.meta.url).href)});
		server.listen(0, "127.0.0.1", () => process.send({ port: server.address().port }));
	`], { env: { HOME: process.env.HOME, PATH: process.env.PATH, TMPDIR: process.env.TMPDIR, AGENTS_WORKER_TOKEN: token }, stdio: ["ignore", "ignore", "inherit", "ipc"] });
	const messages: Array<{ port?: number; sdk?: true }> = [], exited = once(child, "exit");
	child.on("message", (m) => messages.push(m as (typeof messages)[number]));
	const stop = async () => { child.kill("SIGKILL"); await exited; };
	t.after(stop);
	await Promise.race([once(child, "message", { signal: AbortSignal.timeout(5000) }), exited.then(() => assert.fail("worker exited"))]);
	assert.ok(messages[0]?.port);
	const connect = () => connectAgent(`ws://127.0.0.1:${messages[0].port}/v1/agent`, token, t);
	return { stop, connect, sdkCalls: () => messages.filter((m) => m.sdk).length };
}

async function intentGate(t: TestContext, holdAt = Number.POSITIVE_INFINITY) {
	const held = Promise.withResolvers<Marker>(), release = Promise.withResolvers<void>(), markers: Marker[] = [];
	t.after(() => release.resolve());
	const org = await scopedOrg(t, async (data) => {
		const marker = JSON.parse(data).invocation;
		if (!marker) return;
		markers.push(marker);
		if (markers.length === holdAt) { held.resolve(marker); await release.promise; }
	});
	const base = (extra: Body): Body => ({ org: "scope-test", agent: "intent", scope, api: org.url, token: "cdh_test", text: "synthetic input", ...extra });
	return { ...org, held: held.promise, release: release.resolve, markers, base };
}

async function respawnAndRun(t: TestContext, prev: Awaited<ReturnType<typeof startWorker>>, input: Body, upstream?: string, afterStop?: () => void) {
	await prev.stop();
	afterStop?.();
	const worker = await startWorker(t, upstream), conn = await worker.connect();
	await conn.run(input);
	return { worker, conn, receipt: await conn.next() };
}

async function crashTest(t: TestContext, kind: "generation" | "compaction") {
	const compaction = kind === "compaction", org = await intentGate(t, compaction ? 3 : 2);
	const model = await scriptedModel(t, [{ say: "seed" }, { refuse: [400, { error: { message: "maximum context length exceeded", code: "context_length_exceeded" } }] }, { say: "must not send" }]);
	const upstream = compaction ? undefined : model.url, first = await startWorker(t, upstream), socket = await first.connect();
	const req = org.base({ key: compaction ? "fake-custom-key" : subKey, model: compaction ? { provider: "custom", model: "fake", base_url: model.url } : { provider: "subscription", model: "openai/fake" } });
	org.authorized.set("seed", scope);
	await socket.run({ ...req, id: "seed" });
	const seed = await socket.next();
	assert.deepEqual([seed?.status, seed?.result?.failed, model.seen.length], [200, "", 1]);

	const input = { ...req, id: kind, text: compaction ? "keep this synthetic entry ".repeat(3800) : "private input" };
	org.authorized.set(input.id, scope);
	await socket.run(input);
	const marker = await Promise.race([org.held, socket.next().then((f) => assert.fail(`returned before intent held: ${JSON.stringify(f)}`))]);
	assert.ok(marker.input === input.id && /^[a-f0-9]{64}$/.test(marker.checkpoint) && Object.keys(marker).sort().join(",") === "checkpoint,input,task");
	const journal = org.logs.get(scope) ?? [], before = model.seen.length, committed = journal.length;
	assert.ok(journal.some((e) => JSON.parse(e.data).invocation?.task === marker.task));
	assert.deepEqual([before, first.sdkCalls()], compaction ? [2, 0] : [1, 1]);
	if (compaction) {
		const writes = journal.flatMap((e) => JSON.parse(e.data).batches.flatMap((b: { writes: unknown[] }) => b.writes));
		assert.ok(writes.some((w) => w.type === "task" && w.value.id === marker.task && w.value.kind === "pi.compaction" && w.value.state.checkpoint?.phase === "summarize"));
	}

	const { worker, receipt } = await respawnAndRun(t, first, input, upstream, org.release);
	assert.deepEqual([receipt?.type, receipt?.id, receipt?.status, worker.sdkCalls(), model.seen.length, journal.length, org.markers.length], ["receipt", input.id, 423, 0, before, committed, compaction ? 3 : 2]);
}

test("crash after committed intent never re-enters an opaque subscription SDK", { timeout: 10000 }, (t) => crashTest(t, "generation"));
test("compaction has its own intent and is not reissued after a pre-SDK crash", { timeout: 10000 }, (t) => crashTest(t, "compaction"));

test("unterminated stream reports uncertainty without retrying; definite refusal settles and stays bounded", { timeout: 15000 }, async (t) => {
	const org1 = await intentGate(t);
	let requests = 0;
	const upstream = await listen(async (req, res) => {
		for await (const _ of req) {}
		requests++;
		res.writeHead(200, { "content-type": "text/event-stream" });
		const chunk = (delta: object, finish: string | null) => res.write(`data: ${JSON.stringify({ id: "cut", object: "chat.completion.chunk", model: "openai/fake", choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`);
		chunk({ role: "assistant", content: "partial" }, null);
		if (requests > 1) { chunk({}, "stop"); return res.end("data: [DONE]\n\n"); }
		res.end();
	}, t);
	const w1 = await startWorker(t, upstream.url), s1 = await w1.connect();
	const eofReq = org1.base({ id: "upstream-eof", key: subKey, model: { provider: "subscription", model: "openai/fake" } });
	org1.authorized.set(eofReq.id, scope);
	await s1.run(eofReq);
	const r1 = await s1.next(), j1 = org1.logs.get(scope) ?? [], len1 = j1.length;
	assert.deepEqual([r1?.status, org1.markers.length, requests, len1 > 0], [423, 1, 1, true]);
	const { receipt: r1Replay } = await respawnAndRun(t, w1, eofReq, upstream.url);
	assert.deepEqual([r1Replay?.status, j1.length, requests], [423, len1, 1]);

	const org2 = await intentGate(t), model = await scriptedModel(t, [{ refuse: [401, { error: { message: "synthetic refusal ".repeat(2500), type: "invalid_request_error" } }] }, { say: "next ran" }]);
	const w2 = await startWorker(t), s2 = await w2.connect(), refReq = org2.base({ id: "known-refusal", key: "fake-key", model: { provider: "custom", model: "fake", base_url: model.url } });
	const assertRefusal = (r: Awaited<ReturnType<typeof s2.next>>) => assert.ok(r?.status === 200 && /model_error/.test(r.result?.failed ?? "") && r.result!.failed.length <= 300 && model.seen.length === 1);
	org2.authorized.set(refReq.id, scope);
	await s2.run(refReq);
	assertRefusal(await s2.next());
	const resolution = (org2.logs.get(scope) ?? []).map((e) => JSON.parse(e.data)).find((e) => e.invocation === null);
	assert.ok(resolution?.batches.some((b: { writes: Array<{ type: string; value: { id?: string; state?: { status: string } } }> }) =>
		b.writes.some((w) => w.type === "task" && w.value.id === org2.markers[0]?.task && w.value.state?.status === "terminal")));
	const { conn: s2Next, receipt: replay } = await respawnAndRun(t, w2, refReq);
	assertRefusal(replay);
	org2.authorized.set("after-refusal", scope);
	await s2Next.run({ ...refReq, id: "after-refusal" });
	const after = await s2Next.next();
	assert.deepEqual([after?.status, after?.result?.failed, model.seen.length], [200, "", 2]);
});

test("a dropped model call fails only what the model had read, and the log goes on", { timeout: 15000 }, async (t) => {
	const org = await intentGate(t), model = await scriptedModel(t, [{ say: "never read" }, { say: "answered" }]);
	let requests = 0;
	const asked = Promise.withResolvers<void>();
	const silent = await listen(async (req) => { for await (const _ of req) {} requests++; asked.resolve(); }, t);
	const first = await startWorker(t), socket = await first.connect();
	const lost = org.base({ id: "lost", text: "the lost message", key: "fake-key", model: { provider: "custom", model: "fake", base_url: silent.url } });
	for (const id of ["lost", "waiting", "later"]) org.authorized.set(id, scope);
	await socket.run(lost);
	await asked.promise;
	await socket.send({ type: "input", turn: "lost", scope, input: { id: "waiting", text: "the waiting message" } });
	while (!(org.logs.get(scope) ?? []).some((e) => e.data.includes("the waiting message"))) await new Promise((r) => setTimeout(r, 5));

	const { worker, conn, receipt } = await respawnAndRun(t, first, { ...lost, replay: ["waiting"] });
	assert.deepEqual([receipt?.status, requests], [423, 1]);
	const next = { ...lost, model: { provider: "custom", model: "fake", base_url: model.url } };
	await conn.run({ ...next, id: "waiting", text: "the waiting message" });
	assert.deepEqual((await conn.next())?.result, { failed: "", accepted: [] });
	assert.match(JSON.stringify(model.seen[0].messages), /the lost message.*the waiting message/);
	// One the model had read is not run again: the server is told what became of it.
	const again = await worker.connect();
	await again.run({ ...next, id: "lost" });
	assert.match((await again.next())?.result?.failed ?? "", /aborted/);
	await again.run({ ...next, id: "later", text: "a later message" });
	assert.deepEqual([(await again.next())?.result?.failed, model.seen.length, requests], ["", 2, 1]);
	assert.equal(JSON.stringify(model.seen[1].messages).split("the waiting message").length, 2);
});
