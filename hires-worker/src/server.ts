// The agents' worker: pi-durable behind a small HTTP/WebSocket API, for the org server to call. It serves every org's
// agents and keeps nothing they need (see agent.ts), so any number of instances can run, and it can stop at any time.
//
//   GET  /v1/agent  authenticated WebSocket: run, offer, handoff, receipt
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
// and computer_seconds is how long it ran for it, which the server bills the org for.
import { checkSavedKey } from "./credential-keys.ts";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { WebSocketServer, type WebSocket } from "ws";
import { timingSafeEqual } from "node:crypto";
import { check as checkComputer, kill } from "./sandbox/index.ts";
import { check, forget, read, retireTurn, turnStatus } from "./session.ts";
import { turn, PushInputs } from "./agent.ts";
import { UncertainInvocation } from "./journal.ts";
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

/** Drive one authenticated worker connection. Only pi-durable runs jobs; the
 * server supplies saved inputs, credentials, and durable ownership checks. */
function runConnection(socket: WebSocket) {
	const stopped = new AbortController();
	let active: { request: TurnRequest; pushes: PushInputs } | undefined;
	let identity: Pick<TurnRequest, "org" | "agent" | "token"> | undefined;
	const reject = () => socket.close(1008, "invalid input lifecycle frame");
	const send = (frame: object) => {
		active = undefined;
		if (socket.readyState === socket.OPEN) socket.send(JSON.stringify(frame));
		if (draining) socket.close(1012);
	};
	socket.on("close", () => stopped.abort());
	socket.on("error", () => socket.terminate());
	socket.on("message", (raw, binary) => {
		if (binary) return reject();
		try {
			const frame = JSON.parse(raw.toString());
			switch (frame.type) {
				case "run": {
					if (draining) return socket.close(1012);
					const request = need<TurnRequest>(frame.input, "id", "scope", "org", "agent", "api", "token", "key", "model", "text");
					if (active) return reject();
					if (identity && (identity.org !== request.org || identity.agent !== request.agent || identity.token !== request.token)) return reject();
					identity ??= { org: request.org, agent: request.agent, token: request.token };
					const pushes = new PushInputs();
					active = { request, pushes };
					void turn(request, stopped.signal, pushes).then(
						(result) => send({ type: "receipt", id: request.id, status: 200, result }),
						(error) => send({ type: "receipt", id: request.id, status: error instanceof UncertainInvocation ? 423 : writtenIn(error) ? 409 : 500 }),
					);
					return;
				}
				case "offer":
					// A late frame raced a receipt. Leave it durable in the
					// inbox; the next run will see it without duplication.
					if (!active || active.request.id !== frame.turn) return;
					if (active.request.sender_plan || active.request.scope !== frame.scope) return reject();
					active.pushes.offer(need<TurnRequest>(frame.input, "id", "text"));
					return;
				case "handoff":
					if (active && active.request.id === frame.id) active.pushes.handoff = true;
					return;
				default: return reject();
			}
		} catch {
			reject();
		}
	});
}

// The server authenticates the bridge; agent.ts owns the input lifecycle.
let draining = false;
const sockets = new WebSocketServer({ noServer: true, maxPayload: maxBody });
server.on("upgrade", (req, socket, head) => {
	if (draining || req.url !== "/v1/agent" || !allowed(req.headers["x-agents-token"])) {
		socket.end("HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n");
		return;
	}
	sockets.handleUpgrade(req, socket, head, runConnection);
});

if (import.meta.url === `file://${process.argv[1]}`) {
	const port = Number(process.env.PORT ?? 8080);
	server.listen(port, () => process.stderr.write(`agents worker listening on :${port}\n`));
	process.once("SIGTERM", () => {
		// HTTP close does not drain upgraded sockets. Finish the current
		// receipt but never start a new provider call for another input.
		draining = true;
		server.close();
		sockets.close();
	});
}
