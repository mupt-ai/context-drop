// Synthetic provider transport, installed only by the tests via NODE_OPTIONS.
// The production SDK still owns OAuth parsing, model selection and inference.
import { writeFileSync, writeSync } from "node:fs";

if (process.argv[1]?.endsWith("/request.mjs")) {
  const scenario = process.env.GATEWAY_TEST_SCENARIO;
  const secret = "synthetic-private-token";
  if (scenario === "crash") throw new Error(secret);
  if (scenario === "noisy") {
    // Cover console, stream and raw-fd diagnostics, including import-time ones.
    console.log(secret);
    console.error(secret);
    process.stdout.write(secret);
    process.stderr.write(secret);
    writeSync(1, secret);
    writeSync(2, secret);
  }
  globalThis.fetch = async (input, init) => {
    const request = new Request(input, init);
    const url = new URL(request.url);
    const body = await request.text();
    if (process.env.GATEWAY_TEST_TRACE) {
      writeFileSync(process.env.GATEWAY_TEST_TRACE, JSON.stringify({
        pid: process.pid, url: request.url, headers: Object.fromEntries(request.headers), body,
      }));
    }
    if (scenario === "hanging") return new Promise(() => setInterval(() => {}, 1000));
    if (scenario === "network_error") throw new Error(secret);
    if (url.href === "https://auth.x.ai/oauth2/device/code") {
      return Response.json({ device_code: secret, user_code: "ABCD-EFGH", verification_uri: "https://auth.x.ai/activate",
        expires_in: 600, interval: scenario === "bad_interval" ? 61 : 5 });
    }
    if (url.href === "https://auth.x.ai/oauth2/token") {
      if (["authorization_pending", "slow_down", "access_denied"].includes(scenario)) {
        return Response.json({ error: scenario, error_description: secret }, { status: 400 });
      }
      if (scenario === "refresh_denied") {
        return Response.json({ error: "invalid_grant", error_description: secret }, { status: 401 });
      }
      return Response.json({ access_token: "synthetic-new-access", refresh_token: "synthetic-new-refresh", expires_in: 3600 });
    }
    if (url.href === "https://api.x.ai/v1/responses") {
      if (scenario === "inference_denied") return Response.json({ error: { message: secret } }, { status: 403 });
      const content = scenario === "prose" ? "not JSON"
        : scenario === "large" ? JSON.stringify({ reply: "Hello", memory: "m".repeat(300000) })
        : '{"reply":"Hello","memory":"Remember"}';
      const item = { id: "synthetic-message", type: "message", role: "assistant", status: "completed",
        content: [{ type: "output_text", text: content, annotations: [] }] };
      const response = { id: "synthetic-response", status: scenario === "truncated" ? "incomplete" : "completed",
        output: [item], usage: { input_tokens: 5, output_tokens: 5, total_tokens: 10 },
        ...(scenario === "truncated" ? { incomplete_details: { reason: "max_output_tokens" } } : {}) };
      const events = [
        { type: "response.created", response: { id: response.id, status: "in_progress" } },
        { type: "response.output_item.added", output_index: 0, item: { ...item, content: [] } },
        { type: "response.output_text.delta", output_index: 0, content_index: 0, delta: content },
        { type: "response.output_item.done", output_index: 0, item },
        { type: scenario === "truncated" ? "response.incomplete" : "response.completed", response },
      ];
      return new Response(events.map((event) => `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`).join(""), {
        headers: { "content-type": "text/event-stream" },
      });
    }
    // Never allow tests to make real provider calls.
    throw new Error("Unexpected synthetic provider endpoint");
  };
}
