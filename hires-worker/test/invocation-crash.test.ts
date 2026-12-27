import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { test, type TestContext } from "node:test";
import { WebSocket } from "ws";
import { listen, scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

const workerToken = "synthetic-intent-worker";
const scope = "intent-scope";
type Marker = { input: string; task: string; checkpoint: string };
type Frame = { type: string; id?: string; status?: number; result?: { failed?: string } };

async function startWorker(t: TestContext, opaqueUpstream?: string) {
	const child = spawn(process.execPath, ["--input-type=module", "--eval", `
		const { useSdk } = await import(${JSON.stringify(new URL("../src/subscriptions.ts", import.meta.url).href)});
		const upstream = ${JSON.stringify(opaqueUpstream ?? "")};
		// Never load the installed SDK or use any of its credentials/transports.
		useSdk(upstream ? { async handle(req) {
			process.send({ sdk: true });
			return fetch(upstream + "/chat/completions", {method:"POST", body:await req.text(), signal:req.signal});
		} } : undefined);
		const { server } = await import(${JSON.stringify(new URL("../src/server.ts", import.meta.url).href)});
		server.listen(0, "127.0.0.1", () => process.send({ port: server.address().port }));
	`], {
		env: { HOME: process.env.HOME, PATH: process.env.PATH, TMPDIR: process.env.TMPDIR, AGENTS_WORKER_TOKEN: workerToken },
		stdio: ["ignore", "ignore", "inherit", "ipc"],
	});
	const messages: Array<{ port?: number; sdk?: true }> = [];
	child.on("message", (m) => messages.push(m as (typeof messages)[number]));
	const exited = once(child, "exit");
	const stop = async () => {
		child.kill("SIGKILL");
		await exited;
	};
	t.after(stop);
	await Promise.race([once(child, "message", { signal: AbortSignal.timeout(5000) }), exited.then(() => assert.fail("worker exited before listening"))]);
	const port = messages[0]?.port;
	assert.ok(port);
	return { stop, messages, endpoint: `ws://127.0.0.1:${port}/v1/agent` };
}

async function connect(t: TestContext, endpoint: string) {
	const socket = new WebSocket(endpoint, { headers: { "X-Agents-Token": workerToken } });
	t.after(() => socket.terminate());
	const frames: Frame[] = [];
	socket.on("message", (raw) => frames.push(JSON.parse(raw.toString()) as Frame));
	await once(socket, "open", { signal: AbortSignal.timeout(5000) });
	const next = async () => {
		if (!frames.length) await once(socket, "message", { signal: AbortSignal.timeout(4000) });
		return frames.shift();
	};
	const send = (frame: object) => new Promise<void>((resolve, reject) => socket.send(JSON.stringify(frame), (err) => err ? reject(err) : resolve()));
	return {
		next,
		async run(input: { id: string; [field: string]: unknown }) {
			await send({ type: "available", id: input.id });
			assert.deepEqual(await next(), { type: "claim", id: input.id });
			await send({ type: "run", input });
		},
	};
}

// Forward only to a loopback fake. Once the fake CAS has appended a marker,
// hold the commit acknowledgement: the worker is still at the pre-SDK barrier.
function deferred<T>() {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>((done) => { resolve = done; });
	return { promise, resolve };
}

async function intentGate(t: TestContext, markerNumber: number) {
	const org = await scopedOrg();
	const held = deferred<Marker>();
	const release = deferred<void>();
	const markers: Marker[] = [];
	const proxy = await listen(async (req, res) => {
		try {
			const chunks: Buffer[] = [];
			for await (const chunk of req) chunks.push(chunk);
			const body = Buffer.concat(chunks).toString();
			const response = await fetch(org.url + req.url, { method: "POST", headers: { authorization: req.headers.authorization ?? "" }, body });
			const text = await response.text();
			const marker: Marker | undefined = req.url?.endsWith("/log/commit") && response.ok ? JSON.parse(JSON.parse(body).data).invocation : undefined;
			if (marker) {
				markers.push(marker);
				if (markers.length === markerNumber) {
					held.resolve(marker);
					await release.promise;
				}
			}
			res.writeHead(response.status, { "content-type": "application/json" }).end(text);
		} catch (error) {
			res.writeHead(500).end(String(error));
		}
	});
	t.after(() => {
		release.resolve();
		proxy.server.closeAllConnections();
		proxy.server.close();
		org.server.closeAllConnections();
		org.server.close();
	});
	return { ...org, url: proxy.url, held: held.promise, release: release.resolve, markers };
}

async function crashTest(t: TestContext, kind: "generation" | "compaction") {
	const compaction = kind === "compaction";
	const org = await intentGate(t, compaction ? 3 : 2);
	const model = await scriptedModel([
		{ say: "synthetic seed response" },
		{ refuse: [400, { error: { message: "maximum context length exceeded", code: "context_length_exceeded" } }] },
		{ say: "this request must not be sent" },
	]);
	t.after(() => { model.server.closeAllConnections(); model.server.close(); });
	const upstream = compaction ? undefined : model.url;
	const first = await startWorker(t, upstream);
	const socket = await connect(t, first.endpoint);
	const key = compaction ? "fake-custom-key" : JSON.stringify({ provider: "fake", accessToken: "fake-plan-key", expiresAt: "2099-01-01T00:00:00Z" });
	const req = { org: "scope-test", agent: "intent", scope, api: org.url, token: "cdh_test", key, model: compaction
		? { provider: "custom", model: "fake", base_url: model.url }
		: { provider: "subscription", model: "openai/fake" },
	};
	org.authorized.set("seed", scope);
	await socket.run({ ...req, id: "seed", text: "synthetic seed prompt" });
	const seed = await socket.next();
	assert.deepEqual([seed?.status, seed?.result?.failed], [200, ""]);
	assert.equal(model.seen.length, 1);
	const input = { ...req, id: kind, text: compaction ? "keep this synthetic entry ".repeat(3800) : "synthetic private input" };
	org.authorized.set(input.id, scope);
	await socket.run(input);
	const marker = await Promise.race([
		org.held,
		socket.next().then((frame) => assert.fail(`worker returned before ${kind} intent was held: ${JSON.stringify(frame)}`)),
	]);
	assert.equal(marker.input, input.id);
	assert.ok(marker.task);
	assert.match(marker.checkpoint, /^[a-f0-9]{64}$/);
	assert.deepEqual(Object.keys(marker).sort(), ["checkpoint", "input", "task"]);
	const journal = org.logs.get(scope) ?? [];
	assert.ok(journal.some((entry) => JSON.parse(entry.data).invocation?.task === marker.task));
	const before = model.seen.length;
	assert.equal(before, compaction ? 2 : 1);
	assert.equal(first.messages.filter((m) => m.sdk).length, compaction ? 0 : 1);
	if (compaction) {
		const tasks = journal.flatMap((e) => JSON.parse(e.data).batches.flatMap((b: { writes: unknown[] }) => b.writes));
		assert.ok(tasks.some((w) => w.type === "task" && w.value.id === marker.task && w.value.kind === "pi.compaction" && w.value.state.checkpoint?.phase === "summarize"), "held intent must belong to pi's real compaction task");
	}

	const committed = journal.length;
	await first.stop();
	org.release();
	const replacement = await startWorker(t, upstream);
	const next = await connect(t, replacement.endpoint);
	await next.run(input);
	const result = await next.next();
	assert.deepEqual([result?.type, result?.id, result?.status], ["receipt", input.id, 423]);
	assert.equal(replacement.messages.filter((m) => m.sdk).length, 0);
	assert.equal(model.seen.length, before);
	assert.equal(journal.length, committed, "parked recovery must be read-only");
	assert.equal(org.markers.length, compaction ? 3 : 2, "recovery must not write a new intent");
}

test("crash after committed intent never re-enters an opaque subscription SDK", { timeout: 10000 }, (t) => crashTest(t, "generation"));
test("compaction has its own intent and is not reissued after a pre-SDK crash", { timeout: 10000 }, (t) => crashTest(t, "compaction"));

// The worker connection stays healthy. Losing the upstream reply is not
// proof the provider did no work; a local pi retry is a *new* invocation,
// unlike an SDK-internal HTTP retry under the original intent.
test("an unterminated provider stream does not start a new logical invocation", { timeout: 10000 }, async (t) => {
	const org = await intentGate(t, Number.POSITIVE_INFINITY);
	let requests = 0;
	const upstream = await listen(async (req, res) => {
		for await (const _chunk of req) { /* consume the whole model request */ }
		requests++;
		res.writeHead(200, { "content-type": "text/event-stream" });
		const chunk = (delta: object, finish: string | null) => res.write(`data: ${JSON.stringify({ id: "cut", object: "chat.completion.chunk", model: "openai/fake", choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`);
		chunk({ role: "assistant", content: "fake partial output" }, null);
		if (requests > 1) {
			chunk({}, "stop");
			res.end("data: [DONE]\n\n");
			return;
		}
		// EOF after work is visible but before a terminal provider event.
		res.end();
	});
	t.after(() => { upstream.server.closeAllConnections(); upstream.server.close(); });
	const worker = await startWorker(t, upstream.url);
	const socket = await connect(t, worker.endpoint);
	const id = "upstream-eof";
	org.authorized.set(id, scope);
	const input = { id, org: "scope-test", agent: "intent", scope, api: org.url, token: "cdh_test", text: "synthetic input",
		key: JSON.stringify({ provider: "fake", accessToken: "fake-plan-key", expiresAt: "2099-01-01T00:00:00Z" }), model: { provider: "subscription", model: "openai/fake" },
	};
	await socket.run(input);
	const result = await socket.next();
	assert.equal(org.markers.length, 1, `unterminated stream authorized another logical invocation (SDK calls=${worker.messages.filter((m) => m.sdk).length}, requests=${requests}, result=${JSON.stringify(result)})`);
	assert.equal(requests, 1);
	assert.equal(result?.status, 423);
	const journal = org.logs.get(scope) ?? [];
	const before = journal.length;
	assert.ok(before > 0);
	await worker.stop();
	const replacement = await startWorker(t, upstream.url);
	const next = await connect(t, replacement.endpoint);
	await next.run(input);
	assert.equal((await next.next())?.status, 423);
	assert.equal(journal.length, before, "replacement must not commit to the uncertain journal");
	assert.equal(requests, 1, "replacement must not retry the partial upstream response");
});

test("a definite provider refusal settles without parking the journal", { timeout: 10000 }, async (t) => {
	const org = await intentGate(t, Number.POSITIVE_INFINITY);
	const model = await scriptedModel([{ refuse: [401, { error: { message: "synthetic authorization refusal", type: "invalid_request_error" } }] }, { say: "next input ran" }]);
	t.after(() => { model.server.closeAllConnections(); model.server.close(); });
	const worker = await startWorker(t);
	const socket = await connect(t, worker.endpoint);
	const input = { id: "known-refusal", org: "scope-test", agent: "intent", scope, api: org.url, token: "cdh_test", text: "synthetic input",
		key: "fake-custom-key", model: { provider: "custom", model: "fake", base_url: model.url },
	};
	org.authorized.set(input.id, scope);
	await socket.run(input);
	const result = await socket.next();
	assert.equal(result?.status, 200, "an explicit refusal has a known outcome");
	assert.match(result?.result?.failed ?? "", /model_error/);
	assert.equal(model.seen.length, 1);
	const journal = org.logs.get(scope) ?? [];
	const resolution = journal.map((e) => JSON.parse(e.data)).find((e) => e.invocation === null);
	assert.ok(resolution?.batches.some((b: { writes: Array<{ type: string; value: { id?: string; state?: { status: string } } }> }) => b.writes.some((w) =>
		w.type === "task" && w.value.id === org.markers[0]?.task && w.value.state?.status === "terminal",
	)), "resolution and terminal model-task transition must share a CAS commit");
	await worker.stop();
	const replacement = await startWorker(t);
	const next = await connect(t, replacement.endpoint);
	await next.run(input);
	const replay = await next.next();
	assert.equal(replay?.status, 200);
	assert.match(replay?.result?.failed ?? "", /model_error/);
	assert.equal(model.seen.length, 1, "recovering a known refusal must be read-only");
	const follow = { ...input, id: "after-refusal" };
	org.authorized.set(follow.id, scope);
	await next.run(follow);
	const after = await next.next();
	assert.deepEqual([after?.status, after?.result?.failed], [200, ""]);
	assert.equal(model.seen.length, 2, "same journal should make progress for a new input");
});
