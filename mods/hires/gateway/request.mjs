// Internal child of index.mjs. fd 3 is a private reply pipe to the launcher;
// stdout and stderr are discarded before any SDK code is loaded.
import { Socket } from "node:net";

// The vault can SIGKILL a timed-out launcher. Its closed IPC channel must also
// stop this child, rather than leave a credential-bearing provider call alive.
process.on("disconnect", () => process.exit(1));
process.channel?.unref();

const supported = new Set(["openai_codex", "opencode_go", "xai_grok"]);
const safeCodes = new Set([
  "invalid_request", "unsupported_provider", "invalid_authorization",
  "authorization_expired", "authorization_denied", "reauthorization_required",
  "rate_limited", "network_error", "provider_error",
]);
const record = (value) => value !== null && typeof value === "object" && !Array.isArray(value);
const nonempty = (value) => typeof value === "string" && value.trim().length > 0;
function fail(code) {
  throw Object.assign(new Error(code), { code });
}
function requireThat(condition, code = "invalid_request") {
  if (!condition) fail(code);
}
function provider(id) {
  requireThat(supported.has(id), "unsupported_provider");
  return id;
}
function interval(value) {
  requireThat(Number.isSafeInteger(value) && value >= 1 && value <= 60, "provider_error");
  return value;
}
function credentials(value) {
  requireThat(record(value) && nonempty(value.accessToken) && typeof value.refreshToken === "string"
    && nonempty(value.expiresAt) && Number.isFinite(Date.parse(value.expiresAt)));
  provider(value.provider);
  // Do not let stored metadata redirect a credential to another endpoint or
  // change a subscription into an API-key/local route. Preserve provider fields.
  const { baseUrl, apiKey, ...plan } = value;
  return plan;
}
function modelOK(value) {
  // 42 bytes are reserved for "plan:<uuid>:" in the native hire model label.
  return typeof value === "string" && value.trim() === value
    && /^[A-Za-z0-9][A-Za-z0-9._:/-]{0,85}$/.test(value);
}
async function models(sdk, plan) {
  // A refresh may consume the old token. Never discard its replacement just
  // because discovery failed; the vault persists these credentials first.
  try {
    const listed = await sdk.listModels(plan);
    if (!Array.isArray(listed)) return [];
    return [...new Set(listed.filter(modelOK))];
  } catch { return []; }
}
async function input() {
  const chunks = [];
  let bytes = 0;
  for await (const chunk of process.stdin) {
    bytes += chunk.length;
    requireThat(bytes <= 2 * 1024 * 1024);
    chunks.push(chunk);
  }
  let value;
  try { value = JSON.parse(Buffer.concat(chunks).toString("utf8")); }
  catch { fail("invalid_request"); }
  requireThat(record(value));
  return value;
}
async function run() {
  const request = await input();
  requireThat(["providers", "start", "finish", "refresh", "complete"].includes(request.op));
  const sdk = await import("@mupt-ai/dari-gateway/sdk");
  switch (request.op) {
    case "providers":
      return { providers: sdk.providers.filter((p) => supported.has(p.id) && p.authorization === "device_code")
        .map(({ id, name }) => ({ id, name })) };
    case "start": {
      const result = await sdk.authorize(provider(request.provider));
      const auth = result.authorization;
      requireThat(nonempty(result.state) && auth?.type === "device_code" && nonempty(auth.code), "provider_error");
      const url = new URL(auth.url);
      requireThat(url.protocol === "https:" && !url.username && !url.password, "provider_error");
      return { state: result.state, url: url.href, code: auth.code, interval: interval(auth.interval) };
    }
    case "finish": {
      requireThat(nonempty(request.state));
      // State is opaque to the vault, but only supported device flows may be
      // resumed here; no pasted keys, callbacks, or browser-supplied state.
      let state;
      try { state = JSON.parse(request.state); } catch { fail("invalid_authorization"); }
      provider(state?.provider);
      const result = await sdk.complete(request.state);
      if (result.status === "pending") {
        requireThat(result.state === undefined || nonempty(result.state), "provider_error");
        return { status: "pending", state: result.state ?? request.state, interval: interval(result.retryAfter) };
      }
      requireThat(result.status === "connected", "provider_error");
      const plan = credentials(result.credentials);
      return { status: "connected", credentials: plan, models: await models(sdk, plan) };
    }
    case "refresh": {
      const plan = credentials(await sdk.refresh(credentials(request.credentials)));
      return { credentials: plan, models: await models(sdk, plan) };
    }
    case "complete": {
      const plan = credentials(request.credentials);
      requireThat(modelOK(request.model) && Array.isArray(request.messages) && request.messages.length > 0);
      const messages = request.messages.map((message) => {
        requireThat(record(message) && ["system", "user", "assistant"].includes(message.role)
          && typeof message.content === "string");
        return { role: message.role, content: message.content };
      });
      // This URL is only a protocol selector for the in-process SDK, never a
      // network destination. The SDK owns all provider endpoints.
      const response = await sdk.handle(new Request("https://subscription.invalid/v1/chat/completions", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ model: request.model, messages, stream: false, response_format: { type: "json_object" } }),
      }), { routes: [{ model: request.model, credentials: plan }] });
      if (!response.ok) {
        await response.body?.cancel();
        fail(response.status === 429 ? "rate_limited" : "provider_error");
      }
      const body = await response.json();
      const choice = body?.choices?.[0];
      requireThat(choice?.finish_reason === "stop" && nonempty(choice?.message?.content), "provider_error");
      // A truncated/refused answer or prose must not become a successful turn.
      let answer;
      try { answer = JSON.parse(choice.message.content); } catch { fail("provider_error"); }
      requireThat(record(answer), "provider_error");
      return { text: choice.message.content };
    }
  }
}

let result;
try {
  result = await run();
} catch (error) {
  // Only fixed codes cross the boundary, never messages, stacks or bodies.
  result = { error: { code: safeCodes.has(error?.code) ? error.code : "gateway_error" } };
  process.exitCode = 1;
}
try {
  const reply = new Socket({ fd: 3, readable: false, writable: true });
  await new Promise((resolve, reject) => {
    reply.on("error", reject);
    reply.end(`${JSON.stringify(result)}\n`, resolve);
  });
} catch {
  process.exitCode = 1;
}
