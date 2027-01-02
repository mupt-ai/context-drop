import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { setTimeout as delay } from "node:timers/promises";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const entry = fileURLToPath(new URL("../index.mjs", import.meta.url));
const fixture = new URL("./provider.mjs", import.meta.url).href;
const plan = { provider: "xai_grok", accessToken: "synthetic-private-token", refreshToken: "synthetic-refresh",
  expiresAt: "2099-01-01T00:00:00Z", accountId: null };
const state = JSON.stringify({ provider: "xai_grok", flow: { device_code: "synthetic-private-token" },
  expiresAt: "2099-01-01T00:00:00Z", interval: 5 });
const completion = { op: "complete", credentials: plan, model: "xai/grok-4.7",
  messages: [{ role: "system", content: "Return a JSON object with reply and memory." }, { role: "user", content: "Hello" }] };

async function invoke(request, scenario = "", trace) {
  const child = spawn(entry, [], {
    env: { PATH: process.env.PATH, NODE_OPTIONS: `--import=${fixture}`,
      GATEWAY_TEST_SCENARIO: scenario, ...(trace ? { GATEWAY_TEST_TRACE: trace } : {}) },
    stdio: ["pipe", "pipe", "pipe"],
  });
  const stdout = [];
  const stderr = [];
  child.stdout.on("data", (chunk) => stdout.push(chunk));
  child.stderr.on("data", (chunk) => stderr.push(chunk));
  // Oversized input can be rejected before all bytes are written.
  child.stdin.on("error", () => {});
  const closed = new Promise((resolve, reject) => {
    child.on("error", reject);
    child.on("close", (code, signal) => resolve({ code, signal }));
  });
  const timer = setTimeout(() => child.kill("SIGTERM"), 15000);
  child.stdin.end(typeof request === "string" ? request : JSON.stringify(request));
  try {
    const status = await closed;
    assert.equal(status.signal, null);
    assert.equal(Buffer.concat(stderr).toString(), "", "no diagnostics may reach stderr");
    const output = Buffer.concat(stdout).toString();
    assert.equal(output.trim().split("\n").length, 1, "exactly one JSON reply");
    return { code: status.code, result: JSON.parse(output) };
  } finally { clearTimeout(timer); }
}

function success(result) {
  assert.equal(result.code, 0);
  return result.result;
}

test("providers are usable without pasted input, with no SDK metadata or diagnostic leakage", async () => {
  const normal = success(await invoke({ op: "providers" }));
  assert.ok(normal.providers.some((p) => p.id === "openai_codex"));
  assert.ok(normal.providers.some((p) => p.id === "xai_grok"));
  for (const item of normal.providers) {
    assert.deepEqual(Object.keys(item).sort(), ["id", "name"]);
    assert.ok(!["anthropic_claude_code", "vercel_token_pass", "meta_muse"].includes(item.id));
  }
  assert.deepEqual(success(await invoke({ op: "providers" }, "noisy")), normal);
});

test("device sign-in preserves private state and polls in seconds, including slow-down rotation", async () => {
  const started = success(await invoke({ op: "start", provider: "xai_grok" }));
  assert.deepEqual({ ...started, state: undefined }, {
    state: undefined, url: "https://auth.x.ai/activate", code: "ABCD-EFGH", interval: 5,
  });
  assert.equal(JSON.parse(started.state).flow.device_code, "synthetic-private-token");
  const pending = success(await invoke({ op: "finish", state: started.state }, "authorization_pending"));
  assert.deepEqual(pending, { status: "pending", state: started.state, interval: 5 });
  const slower = success(await invoke({ op: "finish", state: pending.state }, "slow_down"));
  assert.equal(slower.status, "pending");
  assert.equal(slower.interval, 10);
  assert.equal(JSON.parse(slower.state).interval, 10);
  const connected = success(await invoke({ op: "finish", state: slower.state }));
  assert.equal(connected.status, "connected");
  assert.equal(connected.credentials.accessToken, "synthetic-new-access");
  assert.equal(connected.credentials.refreshToken, "synthetic-new-refresh");
  assert.ok(Number.isFinite(Date.parse(connected.credentials.expiresAt)));
  assert.ok(connected.models.includes("xai/grok-4.7"));
  assert.ok(connected.models.every((model) => Buffer.byteLength(`plan:00000000-0000-0000-0000-000000000001:${model}`) <= 128));
});

test("refresh returns rotated credentials and models without a separate provider", async () => {
  const refreshed = success(await invoke({ op: "refresh", credentials: plan }));
  assert.equal(refreshed.credentials.provider, "xai_grok");
  assert.equal(refreshed.credentials.accessToken, "synthetic-new-access");
  assert.equal(refreshed.credentials.refreshToken, "synthetic-new-refresh");
  assert.ok(refreshed.models.includes("xai/grok-4.7"));
});

test("completion uses the real SDK and ignores endpoint overrides in private metadata", async () => {
  const dir = await mkdtemp(join(tmpdir(), "hires-gateway-test-"));
  try {
    const trace = join(dir, "request.json");
    const result = success(await invoke({ ...completion,
      credentials: { ...plan, baseUrl: "https://other.invalid", apiKey: "synthetic-other-key" } }, "", trace));
    assert.deepEqual(result, { text: '{"reply":"Hello","memory":"Remember"}' });
    const sent = JSON.parse(await readFile(trace, "utf8"));
    assert.equal(sent.url, "https://api.x.ai/v1/responses");
    assert.equal(sent.headers.authorization, "Bearer synthetic-private-token");
    const body = JSON.parse(sent.body);
    assert.equal(body.model, "grok-4.7");
    assert.ok(body.input.some((message) => message.role === "user"
      && message.content.some((part) => part.type === "input_text" && part.text === "Hello")));
    assert.deepEqual(body.text.format, { type: "json_object" });
  } finally { await rm(dir, { recursive: true, force: true }); }
});

test("a reply larger than a pipe buffer is delivered completely", async () => {
  const result = success(await invoke(completion, "large"));
  assert.deepEqual(JSON.parse(result.text), { reply: "Hello", memory: "m".repeat(300000) });
});

test("killing the launcher also stops its in-flight credential-bearing SDK child", async () => {
  const dir = await mkdtemp(join(tmpdir(), "hires-gateway-lifecycle-"));
  const trace = join(dir, "request.json");
  const child = spawn(entry, [], {
    env: { PATH: process.env.PATH, NODE_OPTIONS: `--import=${fixture}`,
      GATEWAY_TEST_SCENARIO: "hanging", GATEWAY_TEST_TRACE: trace },
    stdio: ["pipe", "ignore", "pipe"],
  });
  const closed = new Promise((resolve) => child.on("close", resolve));
  let sdkPID;
  try {
    child.stdin.end(JSON.stringify({ op: "start", provider: "xai_grok" }));
    const deadline = Date.now() + 5000;
    while (!sdkPID && Date.now() < deadline) {
      try { sdkPID = JSON.parse(await readFile(trace, "utf8")).pid; } catch { await delay(20); }
    }
    assert.ok(sdkPID, "the SDK reached the synthetic hanging provider");
    child.kill("SIGKILL");
    await closed;
    let alive = true;
    const stoppedBy = Date.now() + 5000;
    while (alive && Date.now() < stoppedBy) {
      try { process.kill(sdkPID, 0); await delay(20); } catch (error) {
        if (error.code !== "ESRCH") throw error;
        alive = false;
      }
    }
    assert.equal(alive, false, "no orphan SDK request after launcher timeout");
    sdkPID = undefined;
  } finally {
    child.kill("SIGKILL");
    if (sdkPID) { try { process.kill(sdkPID, "SIGKILL"); } catch {} }
    await rm(dir, { recursive: true, force: true });
  }
});

test("errors are fixed codes, never provider bodies, token values or partial model output", async (t) => {
  for (const [name, request, scenario, code] of [
    ["malformed JSON", '{"op":', "", "invalid_request"],
    ["multiple requests", '{}\n{}', "", "invalid_request"],
    ["oversized input", " ".repeat(2 * 1024 * 1024 + 1), "", "invalid_request"],
    ["unknown operation", { op: "synthetic-private-token" }, "", "invalid_request"],
    ["runtime crash", { op: "providers" }, "crash", "gateway_error"],
    ["unsupported flow", { op: "start", provider: "anthropic_claude_code" }, "", "unsupported_provider"],
    ["bad state", { op: "finish", state: "synthetic-private-token" }, "", "invalid_authorization"],
    ["poll interval too long", { op: "start", provider: "xai_grok" }, "bad_interval", "provider_error"],
    ["denied authorization", { op: "finish", state }, "access_denied", "authorization_denied"],
    ["revoked refresh", { op: "refresh", credentials: plan }, "refresh_denied", "reauthorization_required"],
    ["network exception", { op: "start", provider: "xai_grok" }, "network_error", "network_error"],
    ["bad credentials", { ...completion, credentials: { provider: "xai_grok" } }, "", "invalid_request"],
    ["model label too long", { ...completion, model: "a".repeat(87) }, "", "invalid_request"],
    ["model trailing newline", { ...completion, model: "xai/grok-4.7\n" }, "", "invalid_request"],
    ["non-ASCII model", { ...completion, model: "xai/grök" }, "", "invalid_request"],
    ["nontext message", { ...completion, messages: [{ role: "user", content: {} }] }, "", "invalid_request"],
    ["provider refusal", completion, "inference_denied", "provider_error"],
    ["non-JSON answer", completion, "prose", "provider_error"],
    ["truncated JSON answer", completion, "truncated", "provider_error"],
  ]) {
    await t.test(name, async () => {
      assert.deepEqual(await invoke(request, scenario), { code: 1, result: { error: { code } } });
    });
  }
});
