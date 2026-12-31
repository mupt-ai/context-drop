// Shared in-memory test fakes for the worker's org server, OpenAI-style model, and /v1/agent bridge.
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer, type IncomingHttpHeaders, type IncomingMessage, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { after, before, type TestContext } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { WebSocket } from "ws";

// biome-ignore lint: test fakes read untyped JSON
export type Body = Record<string, any>;
type AgentFrame = { type: string; id?: string; status?: number; result?: { failed: string; accepted: string[]; computer_seconds?: number } };

export const PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";
export const LIST_TOOL = { name: "list_agents", description: "List the agents.", schema: { type: "object", properties: { machine: { type: "string" } } }, safe: true };

export async function waitFor(ok: () => boolean, label = "condition", ms = 5000) {
	const deadline = Date.now() + ms;
	while (!ok()) { assert.ok(Date.now() < deadline, `timed out waiting for ${label}`); await sleep(5); }
}

export const userTexts = (body: Body) =>
	(body.messages as Body[]).filter((m) => m.role === "user").map((m) => (typeof m.content === "string" ? m.content : JSON.stringify(m.content)));

async function readJson(req: IncomingMessage): Promise<Body> {
	const parts: Buffer[] = [];
	for await (const chunk of req) parts.push(chunk);
	return JSON.parse(Buffer.concat(parts).toString() || "{}");
}

export function listen(handler: (req: IncomingMessage, res: ServerResponse) => unknown, t?: TestContext) {
	return new Promise<{ url: string }>((resolve) => {
		const server = createServer((req, res) => void handler(req, res));
		server.listen(0, "127.0.0.1", () => {
			t?.after(() => { server.closeAllConnections(); server.close(); });
			resolve({ url: `http://127.0.0.1:${(server.address() as AddressInfo).port}` });
		});
	});
}

export async function connectAgent(endpoint: string, token: string, t: TestContext) {
	const socket = new WebSocket(endpoint, { headers: { "X-Agents-Token": token } });
	t.after(() => socket.terminate());
	const frames: AgentFrame[] = [];
	socket.on("message", (raw) => frames.push(JSON.parse(raw.toString()) as AgentFrame));
	await once(socket, "open", { signal: AbortSignal.timeout(5000) });
	const send = (frame: object) => new Promise<void>((res, rej) => socket.send(JSON.stringify(frame), (err) => (err ? rej(err) : res())));
	const next = async (ms = 5000) => (frames.length || (await once(socket, "message", { signal: AbortSignal.timeout(ms) })), frames.shift());
	return { socket, send, next, run: (input: Body) => send({ type: "input", input }) };
}

export async function workerFixture(token = "shared") {
	process.env.AGENTS_WORKER_TOKEN = token;
	const [{ server }, { forget }] = await Promise.all([import("../src/server.ts"), import("../src/session.ts")]);
	let port = 0;
	before(async () => { await new Promise<void>((r) => server.listen(0, "127.0.0.1", r)); port = (server.address() as AddressInfo).port; });
	after(() => server.close());
	const connect = (t: TestContext, tok = token) => connectAgent(`ws://127.0.0.1:${port}/v1/agent`, tok, t);
	return {
		forget, connect,
		post: async (path: string, body: Body, tok = token) => {
			const res = await fetch(`http://127.0.0.1:${port}${path}`, { method: "POST", headers: { "X-Agents-Token": tok, "Content-Type": "application/json" }, body: JSON.stringify(body) });
			return { status: res.status, body: (await res.json()) as Body };
		},
		turn: async (input: Body, t: TestContext, ms = 15000) => {
			const conn = await connect(t);
			try {
				await conn.run({ scope: "default", ...input });
				const receipt = await conn.next(ms);
				assert.equal(receipt?.type, "receipt", JSON.stringify(receipt));
				return { status: receipt.status ?? 0, body: (receipt.result ?? {}) as Body };
			} finally { conn.socket.terminate(); }
		},
		req: (org: { url: string }, model: { url: string }, extra: Body = {}) => ({
			org: "acme", agent: "ops", scope: "default", id: "job-1", text: "who is working?",
			api: org.url, token: "cdh_test", key: "k", system: "You are the ops agent.", tools: [LIST_TOOL],
			model: { provider: "custom", model: "fake", base_url: model.url }, ...extra,
		}),
		async checkCompaction(t: TestContext, prompt: number, compacts: boolean, makeExtra: (url: string) => Body) {
			const org = await orgServer(t), summary = (b: Body) => /context summarization assistant/.test(JSON.stringify(b.messages[0]));
			const m = await scriptedModel(t, [{ say: "noted", prompt }, (b) => ({ say: summary(b) ? "the summary" : "done" })]);
			const req = this.req(org, m, { text: "a".repeat(100_000), tools: [], ...makeExtra(m.url) });
			t.after(() => forget(req.org, req.agent));
			assert.deepEqual([(await this.turn(req, t)).body.failed, (await this.turn({ ...req, id: "job-2", text: "b".repeat(100_000) }, t)).body.failed, m.seen.some(summary)], ["", "", compacts]);
		},
	};
}

export async function orgServer(
	t: TestContext,
	tools: Record<string, (args: Body, body: Body) => string | Body | Promise<string | Body>> = {},
	opts: { pageSize?: number; refuseCommit?: () => boolean; scoped?: { authorized: Map<string, string>; onCommit?: (data: string) => Promise<void> } } = {},
) {
	const log: { seq: number; id: string; data: string }[] = [], logs = new Map<string, typeof log>();
	const placed = new Set<string>();
	const requests: { path: string; turn: string; scope: string }[] = [], calls: Body[] = [], opens: Body[] = [];
	const pageSize = opts.pageSize ?? 2;
	let hidden = false;
	const { url } = await listen(async (req, res) => {
		const send = (s: number, v: object) => { res.writeHead(s, { "Content-Type": "application/json" }); res.end(JSON.stringify(v)); };
		if (req.headers.authorization !== "Bearer cdh_test") return send(401, { error: { message: "no" } });
		const body = await readJson(req), path = req.url ?? "";
		let active = log;
		if (opts.scoped) {
			if (!body.turn || !body.scope || opts.scoped.authorized.get(body.turn) !== body.scope) return send(403, { error: "scope denied" });
			if (!path.endsWith("/agents/tool")) requests.push({ path, turn: body.turn, scope: body.scope });
			active = logs.get(body.scope) ?? (logs.set(body.scope, []), logs.get(body.scope)!);
		}
		if (path.endsWith("/agents/log/open")) {
			opens.push(body);
			if (hidden) return send(200, { entries: [] });
			const at = body.seq === 0 ? -1 : active.findIndex((e) => e.seq === body.seq);
			if (body.seq !== 0 && (at < 0 || active[at].id !== body.id)) return send(200, { reset: true, entries: [] });
			const rest = active.slice(at + 1);
			return send(200, { entries: rest.slice(0, pageSize), ...(rest.length > pageSize && { more: true }) });
		}
		if (path.endsWith("/agents/log/commit")) {
			if (opts.refuseCommit?.() || body.seq !== (active.at(-1)?.seq ?? 0) + 1) return send(409, { error: { message: "written" } });
			for (const id of body.placed ?? []) placed.add(id);
			active.push({ seq: body.seq, id: body.id, data: body.data });
			await opts.scoped?.onCommit?.(body.data);
			return send(200, {});
		}
		if (path.endsWith("/agents/tool")) {
			calls.push(body);
			const run = tools[body.tool];
			if (!run) return send(403, { error: { message: `you were not given ${body.tool}` } });
			const out = await run(body.args, body);
			return send(200, typeof out === "string" ? { text: out } : out);
		}
		send(404, {});
	}, t);
	return { url, log, logs, placed, requests, calls, opens, hideFromOpen: () => { hidden = true; }, holds: (text: string, scope?: string) => (scope ? logs.get(scope) ?? [] : log).some((e) => e.data.includes(text)) };
}

export async function scopedOrg(t: TestContext, onCommit?: (data: string) => Promise<void>) {
	const authorized = new Map<string, string>(), opened = Promise.withResolvers<void>(), release = Promise.withResolvers<void>();
	t.after(() => release.resolve());
	const org = await orgServer(t, { held_tool: async () => { opened.resolve(); await release.promise; return "synthetic tool result"; } }, { pageSize: 1000, scoped: { authorized, onCommit } });
	return { ...org, authorized, toolOpen: opened.promise, releaseTool: release.resolve };
}

type Reply = { calls?: [string, object][]; call?: [string, object]; say?: string; stop?: string; refuse?: [number, object]; prompt?: number };
export async function scriptedModel(t: TestContext, steps: (Reply | ((body: Body) => Reply | Promise<Reply>))[]) {
	const seen: Body[] = [], headers: IncomingHttpHeaders[] = [];
	let next = 0;
	const { url } = await listen(async (req, res) => {
		const body = await readJson(req);
		seen.push(body);
		headers.push(req.headers);
		let step = steps[Math.min(next++, steps.length - 1)];
		if (typeof step === "function") step = await step(body);
		if (step.refuse) { res.writeHead(step.refuse[0], { "Content-Type": "application/json" }); return res.end(JSON.stringify(step.refuse[1])); }
		const calls = step.calls ?? (step.call ? [step.call] : []);
		const toolCalls = calls.map(([name, args], index) => ({ index, id: `call_${next}_${index}`, type: "function", function: { name, arguments: JSON.stringify(args) } }));
		const usage = { prompt_tokens: step.prompt ?? 1, completion_tokens: 1, total_tokens: (step.prompt ?? 1) + 1 };
		const send = (choices: object[], extra: object = {}) => res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: body.model, choices, ...extra })}\n\n`);
		res.writeHead(200, { "Content-Type": "text/event-stream" });
		send([{ index: 0, delta: calls.length ? { role: "assistant", content: null, tool_calls: toolCalls } : { role: "assistant", content: step.say }, finish_reason: null }]);
		send([{ index: 0, delta: {}, finish_reason: step.stop ?? (calls.length ? "tool_calls" : "stop") }]);
		send([], { usage });
		res.end("data: [DONE]\n\n");
	}, t);
	return { url, seen, headers };
}
