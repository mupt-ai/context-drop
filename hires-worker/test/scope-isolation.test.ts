import assert from "node:assert/strict";
import { after, before, test } from "node:test";
import type { AddressInfo } from "node:net";
import { scopedOrg } from "./scope-fixture.ts";
import { scriptedModel } from "./fakes.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-worker-token";
const { server: worker } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");
let url = "";
before(async () => {
 await new Promise<void>((resolve) => worker.listen(0, "127.0.0.1", resolve));
 url = `http://127.0.0.1:${(worker.address() as AddressInfo).port}`;
});
after(() => worker.close());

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
  const res = await fetch(`${url}/v1/turn`, { method: "POST", headers: { "X-Agents-Token": "synthetic-worker-token", "Content-Type": "application/json" }, body: JSON.stringify({ ...j, org: "scope-test", agent: "ops", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, system: "synthetic", tools: [] }) });
  const body = await res.json() as { failed?: string };
  assert.equal(res.status, 200, JSON.stringify(body));
  assert.equal(body.failed, "", JSON.stringify(body));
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
 const res = await fetch(`${url}/v1/turn`, { method: "POST", headers: { "X-Agents-Token": "synthetic-worker-token", "Content-Type": "application/json" }, body: JSON.stringify({ org: "scope-revoked", agent: "ops", id: "revoked", scope: "revoked-scope", text: "must not leave", api: org.url, token: "cdh_test", model: { provider: "custom", model: "fake", base_url: model.url }, key: "fake-key", tools: [] }) });
 const body = await res.json() as { failed?: string };
 assert.ok(res.status !== 200 || body.failed, JSON.stringify(body));
 assert.equal(model.seen.length, 0);
 assert.equal(org.calls.length, 0);
});
