// The persistent agents' worker: pi-durable behind a small HTTP API, for the org server to call. It serves every
// org's persistent agents and keeps nothing they need (see session.mjs), so any number of instances can run, and it
// can stop at any time.
//
//   POST /v1/turn   {org, persistent, id, text, api, token, model, key, system, tools, computer?} → {failed?}
//   POST /v1/read   {org, persistent, api, token, model, limit}                          → {entries}
//   POST /v1/check  {model, key}                                                   → {failed?}
//   POST /v1/forget {org, persistent}
//   POST /v1/computer/kill {org, persistent, key}
//   GET  /health
//
// Every call but /health carries the shared secret, as X-Agents-Token. api and token are how the worker
// reaches the org server for the persistent agent: its log, and its tools. computer is {key, template?}: the E2B
// account the persistent agent's own computer is in, for a persistent agent that has one (computer.mjs).
import { createServer } from "node:http";
import { timingSafeEqual } from "node:crypto";
import { check, discard, forget, read, turn } from "./session.mjs";

const secret = process.env.AGENTS_WORKER_TOKEN ?? "";
if (!secret) {
	process.stderr.write("AGENTS_WORKER_TOKEN is not set: the worker takes calls only from a server that has it.\n");
	process.exit(1);
}

const maxBody = 4 << 20;

function allowed(header) {
	const given = Buffer.from(String(header ?? ""));
	const want = Buffer.from(secret);
	return given.length === want.length && timingSafeEqual(given, want);
}

async function body(req) {
	let size = 0;
	const parts = [];
	for await (const chunk of req) {
		size += chunk.length;
		if (size > maxBody) throw Object.assign(new Error("too large"), { status: 413 });
		parts.push(chunk);
	}
	try {
		return JSON.parse(Buffer.concat(parts).toString("utf8") || "{}");
	} catch {
		throw Object.assign(new Error("not JSON"), { status: 400 });
	}
}

const reply = (res, status, value) => {
	const raw = JSON.stringify(value);
	res.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(raw) });
	res.end(raw);
};

const needs = (req, fields) => fields.every((f) => typeof req[f] === "string" && req[f]);

const routes = {
	"/v1/turn": async (req, signal) => {
		if (!needs(req, ["org", "persistent", "id", "text", "api", "token", "key"]) || !req.model) throw Object.assign(new Error("missing fields"), { status: 400 });
		return { failed: await turn(req, signal) };
	},
	"/v1/read": async (req) => {
		if (!needs(req, ["org", "persistent", "api", "token"]) || !req.model) throw Object.assign(new Error("missing fields"), { status: 400 });
		return { entries: await read(req) };
	},
	"/v1/check": async (req) => {
		if (!needs(req, ["key"]) || !req.model) throw Object.assign(new Error("missing fields"), { status: 400 });
		return { failed: await check(req) };
	},
	"/v1/forget": async (req) => {
		if (!needs(req, ["org", "persistent"])) throw Object.assign(new Error("missing fields"), { status: 400 });
		forget(req.org, req.persistent);
		return {};
	},
	"/v1/computer/kill": async (req) => {
		if (!needs(req, ["org", "persistent", "key"])) throw Object.assign(new Error("missing fields"), { status: 400 });
		await discard(req);
		return {};
	},
};

export const server = createServer(async (req, res) => {
	if (req.method === "GET" && req.url === "/health") return reply(res, 200, { ok: true });
	if (!allowed(req.headers["x-agents-token"])) return reply(res, 401, { error: "unauthorized" });
	const route = req.method === "POST" ? routes[req.url] : undefined;
	if (!route) return reply(res, 404, { error: "not found" });
	// A caller that hangs up stops what it asked for; the log holds how far it got.
	const stopped = new AbortController();
	res.on("close", () => !res.writableEnded && stopped.abort());
	try {
		reply(res, 200, await route(await body(req), stopped.signal));
	} catch (error) {
		if (stopped.signal.aborted) return;
		const status = error.status ?? (error.name === "Written" ? 409 : 500);
		reply(res, status, { error: String(error?.message ?? error), written: error.name === "Written" });
	}
});

if (import.meta.url === `file://${process.argv[1]}`) {
	const port = Number(process.env.PORT ?? 8080);
	server.listen(port, () => process.stderr.write(`agents worker listening on :${port}\n`));
	process.on("SIGTERM", () => server.close(() => process.exit(0)));
}
