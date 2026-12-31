import assert from "node:assert/strict";
import { createServer } from "node:http";
import test from "node:test";
import { SandboxNotFoundError } from "e2b";
import { perform } from "./provider.mjs";

const request = { machine: "cloud-abc", template: "pi", key: "synthetic" };
const metadata = { "cdrop-cloud-pi": request.machine };
function list(items) {
  return { hasNext: true, async nextItems() { this.hasNext = false; return items; } };
}

test("create private sandbox, pause disk only and resume by binding", async () => {
  const Box = {
    list: () => list([]),
    create(name, opts) {
      assert.equal(name, "pi");
      assert.deepEqual(opts.metadata, metadata);
      assert.equal(opts.secure, true);
      assert.equal(opts.network.allowPublicTraffic, false);
      assert.deepEqual(opts.lifecycle, { onTimeout: { action: "pause", mode: "filesystem" }, autoResume: false });
      return { sandboxId: "one" };
    },
    pause(id, opts) {
      assert.equal(id, "one");
      assert.equal(opts.mode, "filesystem");
      return true;
    },
    getInfo: () => ({ state: "paused", metadata }),
    connect(id) { assert.equal(id, "one"); },
  };
  const result = await perform({ ...request, action: "wake" }, Box);
  assert.deepEqual(result, { id: "one", resumed: true });
  await perform({ ...request, id: "one", action: "pause" }, Box);
  delete Box.create;
  assert.deepEqual(await perform({ ...request, id: "one", action: "wake" }, Box), result);
  Box.getInfo = () => ({ metadata: {} });
  await assert.rejects(perform({ ...request, id: "one", action: "wake" }, Box), /wrong workspace/);
});

test("delete recovers partial creates and ignores unrelated machines", async () => {
  const killed = [];
  await perform({ ...request, id: "bound", action: "delete" }, {
    list: () => list([{ metadata, sandboxId: "partial" }, { metadata: {}, sandboxId: "other" }]),
    kill(id) {
      killed.push(id);
      if (id === "bound") throw new SandboxNotFoundError("already deleted");
    },
  });
  assert.deepEqual(killed, ["bound", "partial"]);
});

test("inspect never connects or wakes, bootstrap streams only over stdin", async () => {
  const req = { ...request, id: "one", input: "private" };
  assert.deepEqual(await perform({ ...req, action: "inspect" }, {}, () => null), { asleep: true });
  const calls = [];
  const commands = { run(command, opts) {
    assert.equal(command, "/usr/local/bin/cdrop-guest");
    assert.deepEqual(opts, { user: "root", stdin: true, background: true, timeoutMs: 150000 });
    return {
      sendStdin: data => calls.push(data),
      closeStdin: () => calls.push("close"),
      wait: () => calls.push("wait"),
    };
  }};
  await perform({ ...req, action: "bootstrap" }, {}, () => ({ commands }));
  assert.deepEqual(calls, ["private", "close", "wait"]);
});

test("pinned SDK sends a read-only request to inspect an auto-paused guest", async t => {
  const calls = [];
  const server = createServer((req, res) => {
    calls.push([req.method, req.url]);
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ state: "paused", sandboxID: "one" }));
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const previous = process.env.E2B_API_URL;
  process.env.E2B_API_URL = "http://127.0.0.1:" + server.address().port;
  t.after(() => {
    server.close();
    if (previous === undefined) delete process.env.E2B_API_URL;
    else process.env.E2B_API_URL = previous;
  });
  assert.deepEqual(await perform({ ...request, id: "one", action: "inspect" }), { asleep: true });
  assert.deepEqual(calls, [["GET", "/sandboxes/one"]]);
});
