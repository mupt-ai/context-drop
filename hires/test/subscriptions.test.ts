import assert from "node:assert/strict";
import { test } from "node:test";
import type { Credentials, Sdk } from "../src/subscriptions.ts";
import { type Body, LIST_TOOL, orgServer, PNG, scriptedModel, workerFixture } from "./fakes.ts";

const w = await workerFixture("shared");
const { served, useSdk } = await import("../src/subscriptions.ts");
const soon = () => new Date(Date.now() + 3600_000).toISOString();
const ada = (): Credentials => ({ provider: "openai_codex", accessToken: "at-1", refreshToken: "rt-1", expiresAt: soon(), accountId: "acct-ada", accountEmail: "ada@example.com" });
const sub = (p: string, b: Body = {}) => w.post(`/v1/subscriptions/${p}`, b);
class DariError extends Error {
	code: string;
	constructor(code: string) { super(code); this.name = "DariError"; this.code = code; }
}

function fakeSdk(upstream = "") {
	const asked: { routes: Body[]; path: string; body: Body }[] = [];
	let polls = 0;
	const sdk: Sdk = {
		providers: [{ id: "openai_codex", name: "ChatGPT", authorization: "device_code" }, { id: "vercel_token_pass", name: "Vercel Token Pass", authorization: "api_key" }],
		authorize: async (p) => { if (p !== "openai_codex") throw new DariError("unsupported_provider"); return { authorization: { type: "device_code", url: "https://auth.example/device", code: "ABCD-1234", interval: 5, expiresAt: soon() }, state: "private-state" }; },
		complete: async (state, input) => {
			if ((state !== "private-state" && state !== "slower-state") || input) throw new DariError("invalid_authorization");
			polls++;
			return polls === 1 ? { status: "pending", retryAfter: 5 } : polls === 2 ? { status: "pending", retryAfter: 10, state: "slower-state" } : { status: "connected", credentials: ada() };
		},
		refresh: async (c) => { if (c.refreshToken !== "rt-1") throw new DariError("reauthorization_required"); return { ...c, accessToken: "at-2", refreshToken: "rt-2" }; },
		listModels: async (c) => (c.provider === "openai_codex" ? ["openai/gpt-sol", "openai/gpt-luna"] : []),
		handle: async (request, options) => {
			const body = await request.json();
			asked.push({ routes: [...options.routes], path: new URL(request.url).pathname, body });
			return fetch(`${upstream}/chat/completions`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), signal: request.signal });
		},
	};
	return { sdk, asked };
}

test("installed Dari SDK contract, subscription auth routes, error mapping, and missing SDK", async () => {
	const { providers } = (await import("@mupt-ai/dari-gateway/sdk")) as { providers: readonly { id: string; authorization: string }[] };
	for (const plan of ["openai_codex", "xai_grok", "opencode_go"]) assert.equal(providers.find((p) => p.id === plan)?.authorization, "device_code", plan);

	useSdk(fakeSdk().sdk);
	assert.deepEqual((await sub("providers")).body.providers.map((p: Body) => [p.id, p.name, p.authorization]), [["openai_codex", "ChatGPT", "device_code"], ["vercel_token_pass", "Vercel Token Pass", "api_key"]]);
	const auth = await sub("authorize", { provider: "openai_codex" });
	assert.deepEqual([auth.status, auth.body.authorization.url, auth.body.authorization.code, auth.body.state], [200, "https://auth.example/device", "ABCD-1234", "private-state"]);
	assert.deepEqual((await sub("complete", { state: "private-state" })).body, { status: "pending", retry_after: 5 });
	assert.deepEqual((await sub("complete", { state: "private-state" })).body, { status: "pending", retry_after: 10, state: "slower-state" });
	const done = await sub("complete", { state: "slower-state" }), ref = await sub("refresh", { credentials: done.body.credentials });
	assert.deepEqual([done.body.status, done.body.credentials.accountEmail, done.body.models], ["connected", "ada@example.com", ["openai/gpt-sol", "openai/gpt-luna"]]);
	assert.deepEqual([ref.body.credentials.accessToken, ref.body.credentials.refreshToken, ref.body.credentials.accountId, ref.body.models], ["at-2", "rt-2", "acct-ada", ["openai/gpt-sol", "openai/gpt-luna"]]);

	for (const [p, b, s, c] of [["authorize", { provider: "nobody" }, 400, "unsupported_provider"], ["complete", { state: "stale" }, 400, "invalid_authorization"], ["refresh", { credentials: { ...ada(), refreshToken: "rt-old" } }, 401, "reauthorization_required"]] as const) {
		const r = await sub(p, b); assert.deepEqual([r.status, r.body.code], [s, c]);
	}
	for (const credentials of [null, "at-1", {}, { provider: "openai_codex" }, { accessToken: "at-1", expiresAt: soon() }]) {
		const bad = await sub("refresh", { credentials }); assert.deepEqual([bad.status, bad.body.code], [400, "invalid_credentials"]);
	}

	const noList = fakeSdk().sdk;
	noList.listModels = async () => { throw new Error("no list"); };
	useSdk(noList);
	const renewed = await sub("refresh", { credentials: ada() });
	assert.deepEqual([renewed.status, renewed.body.credentials.refreshToken, "models" in renewed.body], [200, "rt-2", false]);
	await sub("complete", { state: "private-state" }); await sub("complete", { state: "private-state" });
	const completed = await sub("complete", { state: "slower-state" });
	assert.deepEqual([completed.body.status, completed.body.credentials.accessToken, "models" in completed.body], ["connected", "at-1", false]);

	useSdk(undefined);
	assert.deepEqual([(await sub("providers")).body, (await sub("authorize", { provider: "openai_codex" })).status, (await sub("authorize", { provider: "openai_codex" })).body.code], [{ providers: [] }, 501, "unavailable"]);
});

test("shared hire credential isolation, error redaction, vision filtering, and Grok 200k compaction", async (t) => {
	const org = await orgServer(t, { list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel(t, [{ say: "first answer" }, { call: ["list_agents", {}] }, { say: "second answer" }]);
	t.after(() => { w.forget("team", "shared"); w.forget("team", "nokey"); w.forget("acme-sub-window", "ops"); });
	const { sdk, asked } = fakeSdk(model.url);
	useSdk(sdk);
	const first = { ...ada(), accessToken: "private-first", refreshToken: "refresh-first" };
	const second = { ...ada(), provider: "xai_grok", accountId: "acct-bob", accountEmail: "bob@example.com", accessToken: "private-second", refreshToken: "refresh-second" };
	for (const [id, credentials, name] of [["one", first, "openai/gpt-sol"], ["two", second, "xai/grok-demo"]] as const) {
		assert.equal((await w.turn(w.req(org, model, { org: "team", agent: "shared", id, text: `hello ${id}`, model: { provider: "subscription", model: name }, key: JSON.stringify(credentials), tools: [LIST_TOOL] }), t)).body.failed, "");
	}
	assert.deepEqual(asked.map((c) => [c.path, c.body.model, c.routes]), [
		["/v1/chat/completions", "openai/gpt-sol", [{ model: "openai/gpt-sol", credentials: first }]],
		["/v1/chat/completions", "xai/grok-demo", [{ model: "xai/grok-demo", credentials: second }]],
		["/v1/chat/completions", "xai/grok-demo", [{ model: "xai/grok-demo", credentials: second }]],
	]);
	assert.deepEqual(org.calls.map((c) => c.tool), ["list_agents"]);
	const read = await w.post("/v1/read", { org: "team", agent: "shared", api: org.url, token: "cdh_test", model: { provider: "subscription", model: "@sender" } });
	assert.ok(read.status === 200 && /first answer.*second answer/.test(JSON.stringify(read.body)));
	assert.doesNotMatch(JSON.stringify([org.log, org.calls, model.seen, read.body]), /(?:private|refresh)-(?:first|second)/);

	const before = [asked.length, model.seen.length];
	const bad = await w.turn(w.req(org, model, { org: "team", agent: "nokey", model: { provider: "subscription", model: "openai/gpt-sol" }, key: JSON.stringify({ provider: "openai_codex" }) }), t);
	assert.ok(/not a subscription's credentials/.test(bad.body.failed) && asked.length === before[0] && model.seen.length === before[1]);

	const through = (key: string) => {
		let given: typeof fetch | undefined;
		const api = { stream: (_m: unknown, _c: unknown, options: { fetch: typeof fetch }) => ((given = options.fetch), undefined) } as never;
		(served(api, "openai/gpt-sol", key).stream as (...args: unknown[]) => void)({}, {}, {});
		return given!("https://subscription.invalid/v1/chat/completions", { method: "POST", body: "{}" });
	};
	sdk.handle = async () => { throw new Error("private provider detail: at-1"); };
	const failed = await through(JSON.stringify(ada()));
	assert.deepEqual([failed.status, (await failed.json()).error], [502, { message: "Could not reach the subscription provider.", type: "api_error" }]);
	sdk.handle = async () => new Response("private provider detail: at-1", { status: 403 });
	const denied = await through(JSON.stringify(ada()));
	assert.ok(denied.status === 403 && !/private|at-1/.test(await denied.text()));
	for (const key of ["sk-not-json", JSON.stringify({ provider: "openai_codex" })]) assert.deepEqual([(await through(key)).status, (await (await through(key)).json()).error.code], [400, "invalid_credentials"]);

	for (const [name, vision] of [["openai/gpt-5.5", true], ["openai/unknown", false], ["openrouter/~deepseek/deepseek-pro-latest", false]] as const) {
		const vOrg = await orgServer(t), vModel = await scriptedModel(t, [{ say: "OK" }]);
		t.after(() => w.forget("acme-sub-vision", name));
		useSdk(fakeSdk(vModel.url).sdk);
		assert.equal((await w.turn(w.req(vOrg, vModel, { org: "acme-sub-vision", agent: name, model: { provider: "subscription", model: name }, key: JSON.stringify(ada()), tools: [], images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }] }), t)).body.failed, "");
		const sent = JSON.stringify(vModel.seen[0].messages);
		assert.deepEqual([sent.includes(`data:image/png;base64,${PNG}`), sent.includes("image omitted")], [vision, !vision]);
	}
	const gOrg = await orgServer(t), summary = (b: Body) => /context summarization assistant/.test(JSON.stringify(b.messages[0]));
	const gModel = await scriptedModel(t, [{ say: "noted", prompt: 180_000 }, (b) => ({ say: summary(b) ? "the summary" : "done" })]);
	useSdk(fakeSdk(gModel.url).sdk);
	const gReq = w.req(gOrg, gModel, { org: "acme-sub-window", text: "a".repeat(100_000), tools: [], model: { provider: "subscription", model: "xai/grok-4.7" }, key: JSON.stringify({ ...ada(), provider: "xai_grok" }) });
	assert.deepEqual([(await w.turn(gReq, t)).body.failed, (await w.turn({ ...gReq, id: "job-2", text: "b".repeat(100_000) }, t)).body.failed, gModel.seen.some(summary)], ["", "", true]);
});
