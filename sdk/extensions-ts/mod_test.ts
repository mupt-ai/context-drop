import {
  defineExtension,
  HEADER_HOST_TOKEN,
  HEADER_HOST_URL,
  HEADER_ORG,
  HEADER_SIGNATURE,
  HEADER_TIMESTAMP,
  signRequest,
  verifyRequest,
} from "./mod.ts"

function assert(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg)
}

Deno.test("signRequest and verifyRequest validate HMAC and replay window", async () => {
  const secret = "ts-test-secret"
  const body = new TextEncoder().encode(`{"org":"acme"}`)
  const now = 1700000000
  const sig = await signRequest(secret, "POST", "/send", body, now)

  assert(await verifyRequest(secret, "POST", "/send", body, String(now), sig, now + 30), "valid signature rejected")
  assert(!(await verifyRequest(secret, "POST", "/send", new TextEncoder().encode(`{}`), String(now), sig, now)), "tampered body accepted")
  assert(!(await verifyRequest(secret, "POST", "/send", body, String(now), sig, now + 600)), "expired ts accepted")
  assert(!(await verifyRequest("wrong", "POST", "/send", body, String(now), sig, now)), "wrong secret accepted")
})

Deno.test("defineExtension serves manifest, signed send/call/command/webhook, and HostClient", async () => {
  const secret = "ext-ts-secret"
  let hostDelivered = false

  const mockFetch: typeof fetch = async (input, init) => {
    const url = typeof input === "string" ? input : input.toString()
    assert(url === "http://core.local/v1/ext-host/deliver", `unexpected host URL ${url}`)
    const headers = new Headers(init?.headers)
    assert(headers.get("authorization") === "Bearer cde_test", "missing host bearer token")
    hostDelivered = true
    return new Response(JSON.stringify({ delivered: true }), { status: 200, headers: { "content-type": "application/json" } })
  }

  const ext = defineExtension({
    name: "pagerduty",
    api_version: "v1",
    version: "1.0.0",
    title: "PagerDuty",
    targets: [{ prefix: "pd:", example: "pd:INC-1" }],
    features: ["send", "tools", "capabilities", "summary", "commands", "webhooks"],
    needs: ["deliver"],
  })
    .onSummary((_ctx, _org) => ({ title: "PagerDuty", connected: true }))
    .onSend((_ctx, req) => ({ id: req.target, via: "pagerduty" }))
    .onCall("incidents", (ctx, req) => ({ org: ctx.org, filter: req.input }))
    .onCommand("status", (ctx) => ({ done: true, steps: [{ kind: "text", text: `ok:${ctx.org}` }] }))
    .onWebhook("/events", async (ctx, _req) => {
      await ctx.host!.deliver(ctx.org, "laptop/cc-1", "alert!", "PagerDuty")
      return { status: 200, body_base64: btoa("ack") }
    })

  const handle = ext.handler({ secret, fetch: mockFetch })

  // GET /manifest
  const mResp = await handle(new Request("http://ext.local/manifest"))
  assert(mResp.status === 200, "manifest status")
  const manifest = await mResp.json()
  assert(manifest.name === "pagerduty", "manifest name")

  // Helper to send signed POST
  async function signedPost(path: string, body: unknown) {
    const raw = new TextEncoder().encode(JSON.stringify(body))
    const ts = Math.floor(Date.now() / 1000)
    const sig = await signRequest(secret, "POST", path, raw, ts)
    return handle(
      new Request(`http://ext.local${path}`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          [HEADER_ORG]: "acme",
          [HEADER_TIMESTAMP]: String(ts),
          [HEADER_SIGNATURE]: sig,
          [HEADER_HOST_URL]: "http://core.local",
          [HEADER_HOST_TOKEN]: "cde_test",
        },
        body: raw,
      }),
    )
  }

  // Unsigned request is rejected
  const unsigned = await handle(new Request("http://ext.local/send", { method: "POST", body: "{}" }))
  assert(unsigned.status === 401, "unsigned request must be 401")

  // Signed /send, /call, /command, /webhook
  const sendResp = await signedPost("/send", { org: "acme", caller: { org: "acme" }, target: "pd:INC-1", text: "hi", from: "bot" })
  assert(sendResp.status === 200 && (await sendResp.json()).via === "pagerduty", "send failed")

  const callResp = await signedPost("/call/incidents", { org: "acme", caller: { org: "acme" }, input: { open: true } })
  assert(callResp.status === 200 && (await callResp.json()).org === "acme", "call failed")

  const cmdResp = await signedPost("/command/status", { org: "acme", caller: { org: "acme" }, command: ["status"] })
  assert(cmdResp.status === 200 && (await cmdResp.json()).steps[0].text === "ok:acme", "command failed")

  const whResp = await signedPost("/webhook/events", { org: "acme", method: "POST", path: "/events" })
  assert(whResp.status === 200 && hostDelivered, "webhook + host deliver failed")
})
