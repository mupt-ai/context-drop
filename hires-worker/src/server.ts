// The agents' worker: pi-durable behind a small HTTP API, for the org server to call. It serves every org's agents and
// keeps nothing they need (see agent.ts), so any number of instances can run, and it can stop at any time.
//
//   POST /v1/turn   {org, agent, id, text, api, token, model, key, system, tools, computer?, steer_until?} → {failed, steered, computer_seconds?}
//   POST /v1/turn/retire {org, agent, id, next, api, token, model}                            → {status}
//   POST /v1/turn/status {org, agent, id, api, token, model}                                  → {status}
//   POST /v1/read   {org, agent, api, token, model, limit}                                   → {entries}
//   POST /v1/check  {model, key}                                                             → {failed?}
//   POST /v1/forget {org, agent}
//   POST /v1/computer/check {key}                                                           → {failed?}
//   POST /v1/computer/kill {org, agent, key, unless?}
//   POST /v1/subscriptions/…  a person's own subscription: sign-in and renewal (subscriptions.ts)
//   GET  /health
//
// Every call but /health carries the shared secret, as X-Agents-Token. api and token are how the worker reaches the
// org server for the agent: its log, and its tools. computer is {key, template?, metered?}: the E2B account the agent's
// own computer is in, for an agent that has one (sandbox/). A metered computer is paused at the end of each message,
// and computer_seconds is how long it ran for it, which the server bills the org for. steer_until lets other messages
// join the turn until then, and steered names those that did (agent.ts).
import { checkSavedKey } from "./credential-keys.ts";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { WebSocketServer } from "ws";
import { timingSafeEqual } from "node:crypto";
import { check as checkComputer, kill } from "./sandbox/index.ts";
import { check, forget, read, retireTurn, runConnection, turn, turnStatus } from "./agent.ts";
import { writtenIn } from "./store.ts";
import type { Agent, CheckRequest, ReadRequest, TurnRequest } from "./types.ts";
import { subscriptionRoutes } from "./subscriptions.ts";
import { HttpError, messageOf } from "./util.ts";

const secret = process.env.AGENTS_WORKER_TOKEN ?? "";
if (!secret) {
	process.stderr.write("AGENTS_WORKER_TOKEN is not set: the worker takes calls only from a server that has it.\n");
	process.exit(1);
}

// maxBody fits a message's images: up to 10 MB of them, as base64 (see the server's hires/attachments.go).
const maxBody = 16 << 20;

function allowed(header: string | string[] | undefined) {
	const given = Buffer.from(String(header ?? ""));
	const want = Buffer.from(secret);
	return given.length === want.length && timingSafeEqual(given, want);
}

async function body(req: IncomingMessage): Promise<Record<string, unknown>> {
	let size = 0;
	const parts: Buffer[] = [];
	for await (const chunk of req as AsyncIterable<Buffer>) {
		size += chunk.length;
		if (size > maxBody) throw new HttpError(413, "too large");
		parts.push(chunk);
	}
	try {
		return JSON.parse(Buffer.concat(parts).toString("utf8") || "{}");
	} catch {
		throw new HttpError(400, "not JSON");
	}
}

const reply = (res: ServerResponse, status: number, value: object) => {
	const raw = JSON.stringify(value);
	res.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(raw) });
	res.end(raw);
};

// need is the request as T, or a 400 for one that lacks a field.
function need<T>(req: Record<string, unknown>, ...fields: (keyof T & string)[]): T {
	if (!fields.every((f) => (f === "model" ? req.model : typeof req[f] === "string" && req[f]))) throw new HttpError(400, "missing fields");
	return req as T;
}

const routes: Record<string, (req: Record<string, unknown>, signal: AbortSignal) => Promise<object>> = {
	"/v1/turn": (req, signal) => turn(need<TurnRequest>(req, "org", "agent", "id", "text", "api", "token", "key", "model"), signal),
	"/v1/turn/retire": (req) => retireTurn(need<ReadRequest & { id: string; next: string }>(req, "org", "agent", "id", "next", "api", "token", "model")),
	"/v1/turn/status": (req) => turnStatus(need<ReadRequest & { id: string }>(req, "org", "agent", "id", "api", "token", "model")),
	"/v1/read": async (req) => ({ entries: await read(need<ReadRequest>(req, "org", "agent", "api", "token", "model")) }),
	"/v1/credentials/check": (req) => checkSavedKey(need<CheckRequest>(req, "key", "model")),
	"/v1/check": async (req) => ({ failed: await check(need<CheckRequest>(req, "key", "model")) }),
	"/v1/forget": async (req) => {
		const { org, agent } = need<Agent>(req, "org", "agent");
		forget(org, agent);
		return {};
	},
	"/v1/computer/check": async (req) => ({ failed: await checkComputer(need<{ key: string }>(req, "key").key) }),
	"/v1/computer/kill": async (req) => {
		const who = need<Agent & { key: string; unless?: unknown }>(req, "org", "agent", "key");
		await kill(who, typeof who.unless === "string" && who.unless ? who.unless : undefined);
		return {};
	},
	...subscriptionRoutes,
};

export const server = createServer(async (req, res) => {
	if (req.method === "GET" && req.url === "/health") return reply(res, 200, { ok: true });
	if (!allowed(req.headers["x-agents-token"])) return reply(res, 401, { error: "unauthorized" });
	const route = req.method === "POST" && req.url ? routes[req.url] : undefined;
	if (!route) return reply(res, 404, { error: "not found" });
	// A caller that hangs up stops what it asked for; the log holds how far it got.
	const stopped = new AbortController();
	res.on("close", () => !res.writableEnded && stopped.abort());
	try {
		reply(res, 200, await route(await body(req), stopped.signal));
	} catch (error) {
		if (stopped.signal.aborted) return;
		const written = writtenIn(error);
		const refused = error instanceof HttpError ? error : undefined;
		reply(res, refused ? refused.status : written ? 409 : 500, { error: messageOf(error), written, ...(refused?.code ? { code: refused.code } : {}) });
	}
});

// The server authenticates the bridge; agent.ts owns the input lifecycle.
const sockets = new WebSocketServer({ noServer: true, maxPayload: maxBody });
server.on("upgrade", (req, socket, head) => {
	if (req.url !== "/v1/agent" || !allowed(req.headers["x-agents-token"])) {
		socket.end("HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n");
		return;
	}
	sockets.handleUpgrade(req, socket, head, runConnection);
});

if (import.meta.url === `file://${process.argv[1]}`) {
	const port = Number(process.env.PORT ?? 8080);
	server.listen(port, () => process.stderr.write(`agents worker listening on :${port}\n`));
	process.on("SIGTERM", () => server.close(() => process.exit(0)));
}
