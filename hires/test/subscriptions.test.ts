import assert from "node:assert/strict";
import { after, before, test, type TestContext } from "node:test";
import type { AddressInfo } from "node:net";
import { orgServer, runAgentTurn, scriptedModel } from "./fakes.ts";
import type { Credentials, Sdk } from "../src/subscriptions.ts";

// biome-ignore lint: untyped JSON
type Body = Record<string, any>;

process.env.AGENTS_WORKER_TOKEN = "shared";
const { server: worker } = await import("../src/server.ts");
const { forget } = await import("../src/session.ts");
const { served, useSdk } = await import("../src/subscriptions.ts");

let url = "";
let ws = "";
before(async () => {
	await new Promise((resolve) => worker.listen(0, "127.0.0.1", () => resolve(undefined)));
	const { port } = worker.address() as AddressInfo;
	url = `http://127.0.0.1:${port}`;
	ws = `ws://127.0.0.1:${port}/v1/agent`;
});
after(() => worker.close());

const post = async (path: string, body: Body) => {
	const res = await fetch(url + path, { method: "POST", headers: { "X-Agents-Token": "shared", "Content-Type": "application/json" }, body: JSON.stringify(body) });
	return { status: res.status, body: (await res.json()) as Body };
};
const runTurn = (body: Body, t: TestContext) => runAgentTurn(ws, "shared", body, t);

const soon = () => new Date(Date.now() + 3600_000).toISOString();
const ada = (): Credentials => ({ provider: "openai_codex", accessToken: "at-1", refreshToken: "rt-1", expiresAt: soon(), accountId: "acct-ada", accountEmail: "ada@example.com" });

class DariError extends Error {
	code: string;
	constructor(code: string) {
		super(code);
		this.name = "DariError";
		this.code = code;
	}
}

// fakeSdk is the SDK as the worker uses it, with a provider that approves on the second ask, and a model at upstream.
function fakeSdk(upstream = "") {
	const asked: { routes: Body[]; path: string; body: Body }[] = [];
	let polls = 0;
	const sdk: Sdk = {
		providers: [
			{ id: "openai_codex", name: "ChatGPT", authorization: "device_code" },
			{ id: "vercel_token_pass", name: "Vercel Token Pass", authorization: "api_key" },
		],
		async authorize(provider) {
			if (provider !== "openai_codex") throw new DariError("unsupported_provider");
			return { authorization: { type: "device_code", url: "https://auth.example/device", code: "ABCD-1234", interval: 5, expiresAt: soon() }, state: "private-state" };
		},
		async complete(state, input) {
			if (state !== "private-state" && state !== "slower-state") throw new DariError("invalid_authorization");
			if (input) throw new DariError("invalid_authorization");
			polls++;
			if (polls === 1) return { status: "pending", retryAfter: 5 };
			if (polls === 2) return { status: "pending", retryAfter: 10, state: "slower-state" };
			return { status: "connected", credentials: ada() };
		},
		async refresh(credentials) {
			if (credentials.refreshToken !== "rt-1") throw new DariError("reauthorization_required");
			return { ...credentials, accessToken: "at-2", refreshToken: "rt-2" };
		},
		async listModels(credentials) {
			return credentials.provider === "openai_codex" ? ["openai/gpt-sol", "openai/gpt-luna"] : [];
		},
		async handle(request, options) {
			const body = await request.json();
			asked.push({ routes: [...options.routes], path: new URL(request.url).pathname, body });
			return fetch(`${upstream}/chat/completions`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), signal: request.signal });
		},
	};
	return { sdk, asked };
}

test("a person signs in to their subscription through the SDK, and what the provider gave comes back once they approve", async () => {
	useSdk(fakeSdk().sdk);
	const offered = await post("/v1/subscriptions/providers", {});
	assert.deepEqual(offered.body.providers.map((p: Body) => [p.id, p.name, p.authorization]), [
		["openai_codex", "ChatGPT", "device_code"],
		["vercel_token_pass", "Vercel Token Pass", "api_key"],
	]);

	const started = await post("/v1/subscriptions/authorize", { provider: "openai_codex" });
	assert.equal(started.status, 200, JSON.stringify(started.body));
	assert.deepEqual([started.body.authorization.url, started.body.authorization.code, started.body.state], ["https://auth.example/device", "ABCD-1234", "private-state"]);

	// Not approved yet, then asked to slow down, with the state to ask with next.
	assert.deepEqual((await post("/v1/subscriptions/complete", { state: "private-state" })).body, { status: "pending", retry_after: 5 });
	assert.deepEqual((await post("/v1/subscriptions/complete", { state: "private-state" })).body, { status: "pending", retry_after: 10, state: "slower-state" });
	const done = await post("/v1/subscriptions/complete", { state: "slower-state" });
	assert.equal(done.body.status, "connected");
	assert.equal(done.body.credentials.accountEmail, "ada@example.com");
	assert.deepEqual(done.body.models, ["openai/gpt-sol", "openai/gpt-luna"]);

	// Renewed, the whole of what the provider gave comes back, to be kept in place of what was sent.
	const renewed = await post("/v1/subscriptions/refresh", { credentials: done.body.credentials });
	assert.deepEqual([renewed.body.credentials.accessToken, renewed.body.credentials.refreshToken, renewed.body.credentials.accountId], ["at-2", "rt-2", "acct-ada"]);
	assert.deepEqual(renewed.body.models, ["openai/gpt-sol", "openai/gpt-luna"]);
});

test("what the SDK refuses comes back with its code, and what is not credentials is not sent to it", async () => {
	useSdk(fakeSdk().sdk);
	const other = await post("/v1/subscriptions/authorize", { provider: "nobody" });
	assert.deepEqual([other.status, other.body.code], [400, "unsupported_provider"]);
	const stale = await post("/v1/subscriptions/complete", { state: "someone-else's" });
	assert.deepEqual([stale.status, stale.body.code], [400, "invalid_authorization"]);
	const ended = await post("/v1/subscriptions/refresh", { credentials: { ...ada(), refreshToken: "rt-old" } });
	assert.deepEqual([ended.status, ended.body.code], [401, "reauthorization_required"]);
	for (const credentials of [null, "at-1", {}, { provider: "openai_codex" }, { accessToken: "at-1", expiresAt: soon() }]) {
		const bad = await post("/v1/subscriptions/refresh", { credentials });
		assert.deepEqual([bad.status, bad.body.code], [400, "invalid_credentials"], JSON.stringify(credentials));
	}
});

test("a worker built without the SDK offers no subscriptions, and says so when asked for one", async () => {
	useSdk(undefined);
	assert.deepEqual((await post("/v1/subscriptions/providers", {})).body, { providers: [] });
	const asked = await post("/v1/subscriptions/authorize", { provider: "openai_codex" });
	assert.deepEqual([asked.status, asked.body.code], [501, "unavailable"]);
});

test("a message on a subscription is served by the SDK with that subscription, for the one model", async (t) => {
	const org = await orgServer({ list_agents: () => "laptop/cc-1 working" });
	const model = await scriptedModel([{ call: ["list_agents", {}] }, { say: "cc-1 is working" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const { sdk, asked } = fakeSdk(model.url);
	useSdk(sdk);
	const credentials = ada();
	const res = await runTurn({
		org: "acme",
		agent: "sub",
		id: "job-1",
		text: "who is working?",
		api: org.url,
		token: "cdh_test",
		model: { provider: "subscription", model: "openai/gpt-sol" },
		key: JSON.stringify(credentials),
		system: "You are the ops agent.",
		tools: [{ name: "list_agents", description: "List the agents.", schema: { type: "object" }, safe: true }],
	}, t);
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.equal(res.body.failed, "");
	assert.equal(asked.length, 2);
	for (const call of asked) {
		assert.equal(call.path, "/v1/chat/completions");
		assert.deepEqual(call.routes, [{ model: "openai/gpt-sol", credentials }]);
		assert.equal(call.body.model, "openai/gpt-sol");
	}
	assert.match(JSON.stringify(model.seen[0]), /who is working\?/);
	assert.deepEqual(org.calls.map((c) => c.tool), ["list_agents"]);

	// Its transcript is read with no credentials at all.
	const read = await post("/v1/read", { org: "acme", agent: "sub", api: org.url, token: "cdh_test", model: { provider: "subscription", model: "openai/gpt-sol" } });
	assert.equal(read.status, 200, JSON.stringify(read.body));
	assert.equal(read.body.entries.at(-1).text, "cc-1 is working");
	forget("acme", "sub");
});

// A subscription's model takes an attached image only where pi-ai lists image input for it.
const PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";
for (const [name, vision] of [
	["openai/gpt-5.5", true],
	["openai/unknown", false],
	["openrouter/~deepseek/deepseek-pro-latest", false],
] as const) {
	test(`a subscription's ${name} ${vision ? "receives" : "omits"} the attached PNG`, async (t) => {
		const org = await orgServer({});
		const model = await scriptedModel([{ say: "OK" }]);
		t.after(() => (org.server.close(), model.server.close(), forget("acme-sub-vision", "ops")));
		useSdk(fakeSdk(model.url).sdk);
		const res = await runTurn({
			org: "acme-sub-vision", agent: "ops", id: "job-1", text: "what is this?", api: org.url, token: "cdh_test", system: "You are the ops agent.", tools: [],
			model: { provider: "subscription", model: name }, key: JSON.stringify(ada()),
			images: [{ data: PNG, mime_type: "image/png", name: "shot.png" }],
		}, t);
		assert.equal(res.body.failed, "", JSON.stringify(res.body));
		const sent = JSON.stringify(model.seen[0].messages);
		assert.equal(sent.includes(`data:image/png;base64,${PNG}`), vision);
		assert.equal(sent.includes("image omitted"), !vision);
	});
}

// A plan's provider refuses a prompt past its standard-price range, short of the model's window: Grok's is 200k.
test("an agent on a Grok subscription compacts before 200k", async (t) => {
	const org = await orgServer({});
	const summary = (body: Body) => /context summarization assistant/.test(JSON.stringify(body.messages[0]));
	const model = await scriptedModel([{ say: "noted", prompt: 180_000 }, (body) => ({ say: summary(body) ? "the summary" : "done" })]);
	t.after(() => (org.server.close(), model.server.close(), forget("acme-sub-window", "ops")));
	useSdk(fakeSdk(model.url).sdk);
	const req = {
		org: "acme-sub-window", agent: "ops", id: "job-1", text: "a".repeat(100_000), api: org.url, token: "cdh_test", system: "You are the ops agent.", tools: [],
		model: { provider: "subscription", model: "xai/grok-4.7" }, key: JSON.stringify({ ...ada(), provider: "xai_grok" }),
	};
	assert.equal((await runTurn(req, t)).body.failed, "");
	assert.equal((await runTurn({ ...req, id: "job-2", text: "b".repeat(100_000) }, t)).body.failed, "");
	assert.ok(model.seen.some(summary), "it sent the provider a prompt past its range");
});

test("a message whose key is not a subscription's credentials gets no answer, and nothing is sent anywhere", async (t) => {
	const org = await orgServer();
	const model = await scriptedModel([{ say: "never" }]);
	t.after(() => (org.server.close(), model.server.close()));
	const { sdk, asked } = fakeSdk(model.url);
	useSdk(sdk);
	const res = await runTurn({
		org: "acme",
		agent: "nokey",
		id: "job-1",
		text: "hello",
		api: org.url,
		token: "cdh_test",
		model: { provider: "subscription", model: "openai/gpt-sol" },
		key: JSON.stringify({ provider: "openai_codex" }),
	}, t);
	assert.equal(res.status, 200, JSON.stringify(res.body));
	assert.match(res.body.failed, /not a subscription's credentials/);
	assert.deepEqual([asked.length, model.seen.length], [0, 0]);
	forget("acme", "nokey");
});

test("what the provider gave is answered even when what the subscription serves can't be listed", async () => {
	const { sdk } = fakeSdk();
	sdk.listModels = async () => {
		throw new Error("no list");
	};
	useSdk(sdk);
	const renewed = await post("/v1/subscriptions/refresh", { credentials: ada() });
	assert.equal(renewed.status, 200, JSON.stringify(renewed.body));
	assert.equal(renewed.body.credentials.refreshToken, "rt-2");
	assert.equal("models" in renewed.body, false);
	let done = await post("/v1/subscriptions/complete", { state: "private-state" });
	done = await post("/v1/subscriptions/complete", { state: "private-state" });
	done = await post("/v1/subscriptions/complete", { state: "slower-state" });
	assert.deepEqual([done.body.status, done.body.credentials.accessToken, "models" in done.body], ["connected", "at-1", false]);
});

test("a request the SDK could not get to the provider fails as the provider failing, not as a key that is no sign-in", async () => {
	const { sdk } = fakeSdk();
	sdk.handle = async () => {
		throw new Error("private provider detail: at-1");
	};
	useSdk(sdk);
	// The API under it is only asked for the fetch it was given.
	const through = (key: string) => {
		let given: typeof fetch | undefined;
		const api = { stream: (_m: unknown, _c: unknown, options: { fetch: typeof fetch }) => ((given = options.fetch), undefined) } as never;
		(served(api, "openai/gpt-sol", key).stream as (...args: unknown[]) => void)({}, {}, {});
		return given!("https://subscription.invalid/v1/chat/completions", { method: "POST", body: "{}" });
	};
	const failed = await through(JSON.stringify(ada()));
	assert.deepEqual([failed.status, (await failed.json()).error], [502, { message: "Could not reach the subscription provider.", type: "api_error" }]);
	sdk.handle = async () => new Response("private provider detail: at-1", { status: 403 });
	const denied = await through(JSON.stringify(ada()));
	assert.equal(denied.status, 403);
	assert.doesNotMatch(await denied.text(), /private|at-1/);
	for (const key of ["sk-not-json", JSON.stringify({ provider: "openai_codex" })]) {
		const refused = await through(key);
		assert.deepEqual([refused.status, (await refused.json()).error.code], [400, "invalid_credentials"]);
	}
});

test("two senders share one durable hire without carrying credentials across turns", async (t) => {
	const org = await orgServer({ list_agents: () => "none" });
	const model = await scriptedModel([{ say: "first answer" }, { call: ["list_agents", {}] }, { say: "second answer" }]);
	t.after(() => (org.server.close(), model.server.close(), forget("team", "shared")));
	const { sdk, asked } = fakeSdk(model.url);
	useSdk(sdk);
	const first = { ...ada(), accessToken: "private-first", refreshToken: "refresh-first" };
	const second = { ...ada(), provider: "xai_grok", accountId: "acct-bob", accountEmail: "bob@example.com", accessToken: "private-second", refreshToken: "refresh-second" };
	const base = { org: "team", agent: "shared", api: org.url, token: "cdh_test" };
	for (const [id, credentials, model] of [["one", first, "openai/gpt-sol"], ["two", second, "xai/grok-demo"]] as const) {
		const res = await runTurn({
			...base, id, model: { provider: "subscription", model }, text: `hello ${id}`, key: JSON.stringify(credentials),
			tools: [{ name: "list_agents", description: "List the agents.", schema: { type: "object" }, safe: true }],
		}, t);
		assert.equal(res.status, 200);
		assert.equal(res.body.failed, "");
	}
	assert.deepEqual(asked.map((call) => call.routes.map((r) => r.model)), [["openai/gpt-sol"], ["xai/grok-demo"], ["xai/grok-demo"]]);
	assert.deepEqual(asked.map((call) => call.routes.map((r) => r.credentials)), [[first], [second], [second]]);
	const read = await post("/v1/read", { ...base, model: { provider: "subscription", model: "@sender" } });
	assert.equal(read.status, 200);
	assert.match(JSON.stringify(read.body), /first answer/);
	assert.match(JSON.stringify(read.body), /second answer/);
	assert.doesNotMatch(JSON.stringify([org.log, org.calls, model.seen, read.body]), /(?:private|refresh)-(?:first|second)/);
});
