import assert from "node:assert/strict";
import { once } from "node:events";
import { after, before, test } from "node:test";
import type { AddressInfo } from "node:net";
import { WebSocket } from "ws";
import { scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-bridge";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");
let endpoint: string;
before(async () => {
	await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
	endpoint = `ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`;
});
after(() => server.close());

interface Frame { type: string; id: string; status?: number; result?: { failed: string; steered: string[] } }
async function connection(t: TestContext) {
	const socket = new WebSocket(endpoint, { headers: { "X-Agents-Token": "synthetic-bridge" } });
	t.after(() => socket.terminate());
	const frames: Frame[] = [];
	socket.on("message", (raw) => { frames.push(JSON.parse(raw.toString())); });
	await once(socket, "open");
	return {
		frames,
		offer: (frame: object) => new Promise<void>((resolve, reject) => socket.send(JSON.stringify(frame), (err) => err ? reject(err) : resolve())),
		next: async () => {
			if (!frames.length) await once(socket, "message", { signal: AbortSignal.timeout(4000) });
			return frames.shift();
		},
	};
}
import type { TestContext } from "node:test";

const tools = [{ name: "held_tool", description: "Synthetic tool", safe: true }];

for (const scenario of ["compatible", "different payer"] as const) {
	test(`worker receives push during a parallel tool round: ${scenario}`, { timeout: 8000 }, async (t) => {
		const org = await scopedOrg();
		const model = await scriptedModel([{ calls: [["held_tool", {}], ["held_tool", {}]] }, { say: "done" }]);
		const agent = `bridge-${scenario}`;
		t.after(() => { org.releaseTool(); org.server.close(); model.server.close(); forget("scope-test", agent); });
		const c = await connection(t);
		assert.deepEqual(c.frames, [], "idle worker must not poll for an input");
		const run = async (id: string, scope: string, text: string, key: string) => {
			org.authorized.set(id, scope);
			await c.offer({ type: "available", id });
			assert.deepEqual(await c.next(), { type: "claim", id });
			await c.offer({ type: "run", input: { org: "scope-test", agent, id, scope, key, text, api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, tools } });
		};
		await run("a", "alpha", "alpha input", "fake-a");
		await org.toolOpen;
		if (scenario === "compatible") {
			await c.offer({ type: "offer", turn: "a", scope: "alpha", input: { id: "b", text: "same authority push" } });
		} else {
			await c.offer({ type: "handoff", id: "a" });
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
