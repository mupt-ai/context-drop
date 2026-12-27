// The org server's side of the worker's calls (the agent's log and tools), an OpenAI-style model that
// follows a script, and a shared WebSocket client for /v1/agent, all in memory.
import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer, type IncomingHttpHeaders, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import type { TestContext } from "node:test";
import { WebSocket } from "ws";

// A request body as the fakes read it: whatever JSON the worker sent.
// biome-ignore lint: test fakes read untyped JSON
type Body = Record<string, any>;
type Handler = (req: IncomingMessage, res: ServerResponse) => void | Promise<void>;
export interface Listening {
	server: Server;
	url: string;
}

export interface AgentFrame {
	type: string;
	id?: string;
	status?: number;
	result?: { failed: string; accepted: string[]; computer_seconds?: number };
}

export async function connectAgent(endpoint: string, token: string, t: TestContext) {
	const socket = new WebSocket(endpoint, { headers: { "X-Agents-Token": token } });
	t.after(() => socket.terminate());
	const frames: AgentFrame[] = [];
	socket.on("message", (raw) => frames.push(JSON.parse(raw.toString()) as AgentFrame));
	await once(socket, "open", { signal: AbortSignal.timeout(5000) });
	const send = (frame: object) => new Promise<void>((resolve, reject) => socket.send(JSON.stringify(frame), (err) => (err ? reject(err) : resolve())));
	const next = async (timeoutMs = 4000) => {
		if (!frames.length) await once(socket, "message", { signal: AbortSignal.timeout(timeoutMs) });
		return frames.shift();
	};
	return {
		socket,
		frames,
		send,
		next,
		async run(input: Body) {
			await send({ type: "input", input });
		},
	};
}

export async function runAgentTurn(endpoint: string, token: string, input: Body, t: TestContext, timeoutMs = 15000) {
	const conn = await connectAgent(endpoint, token, t);
	try {
		await conn.run({ scope: "default", ...input });
		const receipt = await conn.next(timeoutMs);
		assert.equal(receipt?.type, "receipt", JSON.stringify(receipt));
		return { status: receipt.status ?? 0, body: (receipt.result ?? {}) as Body };
	} finally {
		conn.socket.terminate();
	}
}

async function json(req: IncomingMessage): Promise<Body> {
	const parts: Buffer[] = [];
	for await (const chunk of req) parts.push(chunk);
	return JSON.parse(Buffer.concat(parts).toString() || "{}");
}

export function listen(handler: Handler): Promise<Listening> {
	return new Promise((resolve) => {
		const server = createServer(handler);
		server.listen(0, "127.0.0.1", () => resolve({ server, url: `http://127.0.0.1:${(server.address() as AddressInfo).port}` }));
	});
}

// orgServer keeps one log and answers tool calls with `tools[name](args)`. A worker that asks for the log a page at
// a time is given pageSize entries a page, so a short conversation takes several pages; opens are the asks.
export async function orgServer(tools: Record<string, (args: Body) => string | Promise<string>> = {}, pageSize = 2, scoped?: { authorized: Map<string, string>; onCommit?: (data: string) => Promise<void> }) {
	const shared: { seq: number; id: string; data: string }[] = [];
	const logs = new Map<string, typeof shared>();
	const requests: { path: string; turn: string; scope: string }[] = [];
	const calls: Body[] = [];
	const opens: Body[] = [];
	let failCommits = 0;
	let hidden = false;
	const { server, url } = await listen(async (req, res) => {
		const send = (status: number, value: object) => {
			res.writeHead(status, { "Content-Type": "application/json" });
			res.end(JSON.stringify(value));
		};
		if (req.headers.authorization !== "Bearer cdh_test") return send(401, { error: { message: "no" } });
		const body = await json(req);
		let log = shared;
		if (scoped) {
			if (!body.turn || !body.scope || scoped.authorized.get(body.turn) !== body.scope) return send(403, { error: "scope denied" });
			if (!req.url?.endsWith("/agents/tool")) requests.push({ path: req.url ?? "", turn: body.turn, scope: body.scope });
			log = logs.get(body.scope) ?? [];
			logs.set(body.scope, log);
		}
		if ((req.url ?? "").endsWith("/agents/log/open")) {
			// A log another instance wrote to after this one read it: it is shown as empty.
			opens.push(body);
			if (hidden) return send(200, { entries: [] });
			const at = body.seq === 0 ? -1 : log.findIndex((e) => e.seq === body.seq);
			if (body.seq !== 0 && (at < 0 || log[at].id !== body.id)) return send(200, { reset: true, entries: body.page ? [] : log });
			const rest = log.slice(at + 1);
			if (!body.page) return send(200, { entries: rest });
			return send(200, { entries: rest.slice(0, pageSize), ...(rest.length > pageSize && { more: true }) });
		}
		if ((req.url ?? "").endsWith("/agents/log/commit")) {
			if (failCommits > 0) {
				failCommits--;
				return send(500, { error: { message: "database down" } });
			}
			if (body.seq !== (log.at(-1)?.seq ?? 0) + 1) return send(409, { error: { message: "written" } });
			log.push({ seq: body.seq, id: body.id, data: body.data });
			await scoped?.onCommit?.(body.data);
			return send(200, {});
		}
		if ((req.url ?? "").endsWith("/agents/tool")) {
			calls.push(body);
			const run = tools[body.tool];
			if (!run) return send(403, { error: { message: `you were not given ${body.tool}` } });
			return send(200, { text: await run(body.args) });
		}
		send(404, {});
	});
	return {
		server,
		url,
		log: shared, logs, requests,
		calls,
		opens,
		failNextCommits: (n: number) => (failCommits = n),
		hideFromOpen: () => (hidden = true),
	};
}

export function gate<T>() {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>((done) => { resolve = done; });
	return { promise, resolve };
}

export async function scopedOrg(onCommit?: (data: string) => Promise<void>) {
	const authorized = new Map<string, string>();
	const opened = gate<void>();
	const release = gate<void>();
	const org = await orgServer({ held_tool: async () => {
		opened.resolve();
		await release.promise;
		return "synthetic tool result";
	} }, 1000, { authorized, onCommit });
	return { ...org, authorized, toolOpen: opened.promise, releaseTool: release.resolve };
}

// scriptedModel answers each request with the next of its steps: {call: [name, args]}, {say: text}, or
// {refuse: [status, body]} for an error, with prompt the prompt tokens it says it was sent (1 if not given). A step
// may be a function of the messages the model was sent.
type Reply = { calls?: [string, object][]; call?: [string, object]; say?: string; refuse?: [number, object]; prompt?: number };
type Step = Reply | ((body: Body) => Reply | Promise<Reply>);

export async function scriptedModel(steps: Step[]) {
	const seen: Body[] = [];
	const headers: IncomingHttpHeaders[] = [];
	let next = 0;
	const { server, url } = await listen(async (req, res) => {
		const body = await json(req);
		seen.push(body);
		headers.push(req.headers);
		let step = steps[Math.min(next++, steps.length - 1)];
		if (typeof step === "function") step = await step(body);
		if (step.refuse) {
			res.writeHead(step.refuse[0], { "Content-Type": "application/json" });
			res.end(JSON.stringify(step.refuse[1]));
			return;
		}
		const calls = step.calls ?? (step.call ? [step.call] : []);
		const message: Body = calls.length
			? { role: "assistant", content: null, tool_calls: calls.map(([name, args], index) => ({ id: `call_${next}_${index}`, type: "function", function: { name, arguments: JSON.stringify(args) } })) }
			: { role: "assistant", content: step.say };
		const finish = calls.length ? "tool_calls" : "stop";
		const prompt = step.prompt ?? 1;
		const usage = { prompt_tokens: prompt, completion_tokens: 1, total_tokens: prompt + 1 };
		if (body.stream) {
			res.writeHead(200, { "Content-Type": "text/event-stream" });
			const chunk = (delta: object, finish_reason: string | null = null) =>
				res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
			if (calls.length) chunk({ role: "assistant", content: null, tool_calls: message.tool_calls.map((call: Body, index: number) => ({ index, ...call })) });
			else chunk({ role: "assistant", content: step.say });
			chunk({}, finish);
			res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: body.model, choices: [], usage })}\n\n`);
			res.end("data: [DONE]\n\n");
			return;
		}
		res.writeHead(200, { "Content-Type": "application/json" });
		res.end(JSON.stringify({ id: "x", object: "chat.completion", model: body.model, choices: [{ index: 0, message, finish_reason: finish }], usage }));
	});
	return { server, url, seen, headers };
}
