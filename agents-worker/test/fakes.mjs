// The org server's side of the worker's calls (the persistent agent's log and tools), and an OpenAI-style model that
// follows a script, both in memory.
import { createServer } from "node:http";

async function json(req) {
	const parts = [];
	for await (const chunk of req) parts.push(chunk);
	return JSON.parse(Buffer.concat(parts).toString() || "{}");
}

export function listen(handler) {
	return new Promise((resolve) => {
		const server = createServer(handler);
		server.listen(0, "127.0.0.1", () => resolve({ server, url: `http://127.0.0.1:${server.address().port}` }));
	});
}

// orgServer keeps one log and answers tool calls with `tools[name](args)`.
export async function orgServer(tools = {}) {
	const log = [];
	const calls = [];
	let failCommits = 0;
	let hidden = false;
	const { server, url } = await listen(async (req, res) => {
		const send = (status, value) => {
			res.writeHead(status, { "Content-Type": "application/json" });
			res.end(JSON.stringify(value));
		};
		if (req.headers.authorization !== "Bearer cdh_test") return send(401, { error: { message: "no" } });
		const body = await json(req);
		if (req.url.endsWith("/agents/log/open")) {
			// A log another instance wrote to after this one read it: it is shown as empty.
			if (hidden) return send(200, { entries: [] });
			if (body.seq === 0) return send(200, { entries: log });
			const at = log.findIndex((e) => e.seq === body.seq);
			if (at < 0 || log[at].id !== body.id) return send(200, { reset: true, entries: log });
			return send(200, { entries: log.slice(at + 1) });
		}
		if (req.url.endsWith("/agents/log/commit")) {
			if (failCommits > 0) {
				failCommits--;
				return send(500, { error: { message: "database down" } });
			}
			if (body.seq !== log.length + 1) return send(409, { error: { message: "written" } });
			log.push({ seq: body.seq, id: body.id, data: body.data });
			return send(200, {});
		}
		if (req.url.endsWith("/agents/tool")) {
			calls.push(body);
			const run = tools[body.tool];
			if (!run) return send(403, { error: { message: `you were not given ${body.tool}` } });
			return send(200, { text: await run(body.args) });
		}
		send(404, {});
	});
	return { server, url, log, calls, failNextCommits: (n) => (failCommits = n), hideFromOpen: () => (hidden = true) };
}

// scriptedModel answers each request with the next of its steps: {call: [name, args]} or {say: text}. A
// step may be a function of the messages the model was sent.
export async function scriptedModel(steps) {
	const seen = [];
	let next = 0;
	const { server, url } = await listen(async (req, res) => {
		const body = await json(req);
		seen.push(body);
		let step = steps[Math.min(next++, steps.length - 1)];
		if (typeof step === "function") step = step(body);
		const message = step.call
			? { role: "assistant", content: null, tool_calls: [{ id: `call_${next}`, type: "function", function: { name: step.call[0], arguments: JSON.stringify(step.call[1]) } }] }
			: { role: "assistant", content: step.say };
		const finish = step.call ? "tool_calls" : "stop";
		if (body.stream) {
			res.writeHead(200, { "Content-Type": "text/event-stream" });
			const chunk = (delta, finish_reason = null) =>
				res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
			if (step.call) chunk({ role: "assistant", content: null, tool_calls: [{ index: 0, ...message.tool_calls[0] }] });
			else chunk({ role: "assistant", content: step.say });
			chunk({}, finish);
			res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", model: body.model, choices: [], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } })}\n\n`);
			res.end("data: [DONE]\n\n");
			return;
		}
		res.writeHead(200, { "Content-Type": "application/json" });
		res.end(JSON.stringify({ id: "x", object: "chat.completion", model: body.model, choices: [{ index: 0, message, finish_reason: finish }], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } }));
	});
	return { server, url, seen };
}
