import assert from "node:assert/strict";
import { once } from "node:events";
import { test } from "node:test";
import type { AddressInfo } from "node:net";
import { WebSocket } from "ws";
import { scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-reconnect";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");

test("lost receipt: reconnect reconciles a durably admitted offer before the next same-scope input", { timeout: 12000 }, async (t) => {
 const org = await scopedOrg();
 const model = await scriptedModel([{ call: ["held_tool", {}] }, { say: "recovered" }, { say: "next done" }]);
 await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
 const endpoint = `ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`;
 const agent = "synthetic-reconnect-agent";
 t.after(() => { org.releaseTool(); server.close(); org.server.close(); model.server.close(); forget("scope-test", agent); });
 async function connect() {
  const socket = new WebSocket(endpoint, { headers: { "X-Agents-Token": "synthetic-reconnect" } });
  t.after(() => socket.terminate());
  const frames: Array<{ type: string; id?: string; status?: number; result?: { steered: string[] } }> = [];
  socket.on("message", (data) => frames.push(JSON.parse(data.toString())));
  await once(socket, "open");
  return { socket, send: (x: object) => new Promise<void>((resolve, reject) => socket.send(JSON.stringify(x), err => err ? reject(err) : resolve())),
   next: async () => { if (!frames.length) await once(socket, "message", { signal: AbortSignal.timeout(4000) }); return frames.shift(); } };
 }
 const base = { org: "scope-test", agent, scope: "alpha", key: "fake-key", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, tools: [{ name: "held_tool", description: "fake", safe: true }] };
 async function run(c: Awaited<ReturnType<typeof connect>>, id: string, text: string, extra: object = {}) {
  org.authorized.set(id, "alpha");
  await c.send({ type: "available", id });
  assert.deepEqual(await c.next(), { type: "claim", id });
  await c.send({ type: "run", input: { ...base, id, text, ...extra } });
 }
 const first = await connect();
 await run(first, "primary", "first primary");
 await org.toolOpen;
 await first.send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offered", text: "distinct offered input" } });
 // Await the actual durable log, not merely the socket write or tool start.
 const until = Date.now() + 3000;
 while (!org.logs.get("alpha")?.some(e => e.data.includes("distinct offered input"))) {
  if (Date.now() > until) assert.fail("offer was not committed to the journal");
  await new Promise(resolve => setTimeout(resolve, 5));
 }
 // The server loses the connection/receipt after admission, while the tool is held.
 first.socket.terminate();
 org.releaseTool();
 const second = await connect();
 await run(second, "primary", "first primary", { steer_replay: ["offered"] });
 // The server knows the ID was offered but not whether it reached pi. Re-send
 // it on this connection too; the journal already contains its admission.
 await second.send({ type: "offer", turn: "primary", scope: "alpha", input: { id: "offered", text: "distinct offered input" } });
 const receipt = await second.next();
 assert.ok(receipt);
 assert.ok(receipt.result);
 assert.equal(receipt.type, "receipt");
 assert.equal(receipt.status, 200, JSON.stringify(receipt));
 assert.deepEqual(receipt.result.steered, ["offered"]);
 await run(second, "next", "same scope next");
 const next = await second.next();
 assert.ok(next);
 assert.equal(next.status, 200, JSON.stringify(next));
 assert.ok(model.seen.at(-1));
 const last = JSON.stringify(model.seen.at(-1)!.messages);
 assert.match(last, /same scope next/);
 assert.equal((last.match(/distinct offered input/g) ?? []).length, 1, "recovered offer duplicated in history");
 assert.equal((last.match(/first primary/g) ?? []).length, 1, "primary duplicated in history");
 // A revoked context may not resume even if this process has a warm copy.
 const before = model.seen.length;
 const denied = await connect();
 await denied.send({ type: "available", id: "primary" });
 assert.deepEqual(await denied.next(), { type: "claim", id: "primary" });
 org.authorized.delete("primary");
 await denied.send({ type: "run", input: { ...base, id: "primary", text: "first primary", steer_replay: ["offered"] } });
 const rejected = await denied.next();
 assert.ok(rejected);
 assert.notEqual(rejected.status, 200, "revoked replay must fail closed");
 assert.equal(model.seen.length, before, "revoked replay reached the provider");
});
