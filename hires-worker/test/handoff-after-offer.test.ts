import assert from "node:assert/strict";
import { once } from "node:events";
import type { AddressInfo } from "node:net";
import { test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { WebSocket } from "ws";
import { scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-handoff-after-offer";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");

interface Frame {
	type: string;
	id: string;
	status?: number;
	result?: { failed: string; steered: string[] };
}

test("offer before cross-scope handoff gets the next model opportunity", { timeout: 10000 }, async (t) => {
	const org = await scopedOrg();
	const model = await scriptedModel([
		{ calls: [["held_tool", {}], ["held_tool", {}]] },
		{ say: "same scope answer" },
		{ say: "other scope answer" },
	]);
	await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
	const socket = new WebSocket(`ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`, {
		headers: { "X-Agents-Token": "synthetic-handoff-after-offer" },
	});
	const agent = "handoff-after-offer";
	t.after(() => {
		org.releaseTool();
		socket.terminate();
		server.close();
		org.server.closeAllConnections();
		org.server.close();
		model.server.closeAllConnections();
		model.server.close();
		forget("scope-test", agent);
	});
	const frames: Frame[] = [];
	socket.on("message", (raw) => frames.push(JSON.parse(raw.toString()) as Frame));
	await once(socket, "open", { signal: AbortSignal.timeout(3000) });
	const send = (frame: object) => new Promise<void>((resolve, reject) => socket.send(JSON.stringify(frame), (err) => err ? reject(err) : resolve()));
	const next = async () => {
		if (!frames.length) await once(socket, "message", { signal: AbortSignal.timeout(3000) });
		return frames.shift();
	};
	async function run(id: string, scope: string, text: string) {
		org.authorized.set(id, scope);
		await send({ type: "available", id });
		assert.deepEqual(await next(), { type: "claim", id });
		await send({ type: "run", input: {
			org: "scope-test", agent, id, scope, text, key: `fake-${scope}`, api: org.url, token: "cdh_test",
			model: { provider: "custom", model: "fake", base_url: model.url },
			tools: [{ name: "held_tool", description: "synthetic", safe: true }], steer_until: Date.now() + 8000,
		} });
	}
	await run("primary", "alpha", "alpha primary");
	await org.toolOpen;
	// The route sends this compatible offer, then sees beta at the first
	// unoffered position and asks for handoff while alpha's tools are held.
	await send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offer", text: "durably offered alpha input" } });
	await send({ type: "handoff", id: "primary" });
	const pong = once(socket, "pong", { signal: AbortSignal.timeout(3000) });
	socket.ping("after-handoff");
	await pong; // Both application frames passed the worker's message handlers.
	const until = Date.now() + 3000;
	while (!org.logs.get("alpha")?.some((e) => e.data.includes("durably offered alpha input"))) {
		assert.ok(Date.now() < until, "worker never durably admitted the offer");
		await sleep(5);
	}
	assert.equal(model.seen.length, 1, "the primary tool round is still blocked");
	org.releaseTool();

	const alpha = await next();
	assert.equal(alpha?.status, 200, JSON.stringify(alpha));
	assert.equal(alpha?.id, "primary");
	assert.deepEqual(alpha?.result?.steered, ["offer"]);
	assert.equal(model.seen.length, 2, "the adopted offer was settled without a model opportunity");
	assert.equal(org.calls.length, 2, "handoff interrupted the active parallel tool round");
	const afterTools = model.seen[1].messages.slice(-3) as Array<{ role: string; content: unknown }>;
	assert.deepEqual(afterTools.map((m) => m.role), ["tool", "tool", "user"]);
	assert.match(JSON.stringify(afterTools.at(-1)?.content), /durably offered alpha input/);

	await run("beta", "beta", "unrelated beta input");
	const beta = await next();
	assert.deepEqual([beta?.id, beta?.status], ["beta", 200]);
	assert.equal(model.seen.length, 3);
	assert.match(JSON.stringify(model.seen[2].messages), /unrelated beta input/);
	assert.doesNotMatch(JSON.stringify(model.seen[2].messages), /alpha primary|durably offered alpha input|synthetic tool result/);
	assert.deepEqual(model.headers.map((h) => h.authorization), ["Bearer fake-alpha", "Bearer fake-alpha", "Bearer fake-beta"]);
});
