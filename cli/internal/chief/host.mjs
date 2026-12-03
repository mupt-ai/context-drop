// A chief of staff's host: one chief's agent on pi-durable (@earendil-works/pi-durable).
//
// pi-durable commits every step of a conversation (the message, each model request, each tool call) to
// storage before it shows, so a host that dies in the middle of one carries on from there when the
// storage is opened again. The storage is a SQLite file beside this one, and every commit to it is in
// the org server's database first (see "the storage" below), so the file is only this server's copy.
// The org server writes this file and runs it in Deno's sandbox, where it can read and write only its
// own directory and reach only the server and the model; they talk in JSON lines over stdin and stdout:
//
//   server → host   {type:"submit", id, text}    a message; id is its request ID, so sending it twice submits once
//                   {type:"read", id, limit}     the transcript's last entries
//                   {type:"snapshot", id, path}  write a copy of the storage to path
//                   {type:"abort"}               stop the run in progress
//                   {type:"stop"}                close the storage and exit
//   host → server   {type:"open", seq, id, restored}   the file's last commit; answered by
//                     {type:"opened", entries}           the commits the server has after it, or
//                     {type:"opened", replace}           the file is not the log's: start from this copy, or from nothing
//                   {type:"commit", seq, id, data}     a commit to keep; answered by {type:"committed", error?}
//                   {type:"ready"}
//                   {type:"settled", id, failed?}      the message is finished with
//                   {type:"entries", id, entries} · {type:"snapshot", id, seq, error?} · {type:"fatal", error}
//
// The host has no shell and no files of its own. Its tools are calls to the org server, as the chief,
// with the credential the server made for this run; the server checks each and runs it, on the chief's
// own computer (an E2B sandbox) for bash and files. The server links pi-durable's packages in beside this
// file, as node_modules.
import { randomUUID } from "node:crypto";
import { renameSync, rmSync } from "node:fs";
import { backup, DatabaseSync } from "node:sqlite";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as ai from "@earendil-works/pi-ai";
import * as durable from "@earendil-works/pi-durable";
import { SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";
import { map, num, obj, opt, str, unknown } from "@earendil-works/pi-schema";

const env = process.env;

const send = (record) => process.stdout.write(`${JSON.stringify(record)}\n`);
const message = (error) => String(error?.message ?? error);

// ── the model ──────────────────────────────────────────────────────────────

const provider = env.CHIEF_PROVIDER;
const modelId = env.CHIEF_MODEL;

async function openModels() {
	const models = ai.createModels();
	if (provider === "custom") {
		// Any OpenAI-compatible endpoint the org or the server named.
		const { openAICompletionsApi } = await import("@earendil-works/pi-ai/api/openai-completions.lazy");
		models.setProvider(
			ai.createProvider({
				id: provider,
				name: "Custom",
				baseUrl: env.CHIEF_BASE_URL,
				auth: { apiKey: ai.envApiKeyAuth("Model key", ["CONTEXT_DROP_MODEL_KEY"]) },
				models: [
					{
						id: modelId,
						name: modelId,
						api: "openai-completions",
						provider,
						baseUrl: env.CHIEF_BASE_URL,
						reasoning: false,
						input: ["text"],
						cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
						contextWindow: 200000,
						maxTokens: 16384,
					},
				],
				api: openAICompletionsApi(),
			}),
		);
		return models;
	}
	// One of pi-ai's own providers, which reads its key from the environment.
	const factory = `${provider}Provider`;
	const mod = await import(`@earendil-works/pi-ai/providers/${provider}`);
	models.setProvider(mod[factory]());
	return models;
}

// ── the tools ──────────────────────────────────────────────────────────────

const api = (env.CONTEXT_DROP_API ?? "").replace(/\/+$/, "");
const org = env.CONTEXT_DROP_ORG ?? "";

// Every tool is one call to the org server, as this chief, which checks it against what the chief was
// given and runs it. The server holds every key but the model's, the chief's computer's among them.
async function call(tool, args) {
	const res = await fetch(`${api}/v1/${encodeURIComponent(org)}/chief/tool`, {
		method: "POST",
		headers: { Authorization: `Bearer ${env.CONTEXT_DROP_TOKEN}`, "Content-Type": "application/json" },
		body: JSON.stringify({ tool, args: args ?? {} }),
	});
	const raw = await res.text();
	let data = raw;
	try {
		data = JSON.parse(raw);
	} catch {}
	if (!res.ok) throw new Error(data?.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text", text: data.text ?? "" }] };
}

const agentId = str({ description: "The agent's ID, like laptop/cc-1234abcd" });
const slackTo = str({ description: "A channel ID (C…, G…, or a DM's D…), a user ID (U…) to DM them, #channel, or @person" });
const thread = opt(str({ description: "The ts of the thread; needs a channel ID" }));

// Reading changes nothing, so a read cut off by a restart runs again. Anything else is never run twice:
// one cut off comes back to the model as interrupted, and the model decides.
const tools = [
	{
		name: "message_slack",
		description:
			"Post a message on the org's Slack, as the org's app. This is the only way anyone on Slack hears from you: " +
			"what you write outside a tool call is shown to no one. To answer a Slack message, use the channel and " +
			"thread it came with. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
			"post only where you were let: the channels you were given, conversations people messaged you in, and " +
			"DMs with the people you may message.",
		parameters: obj({ to: slackTo, text: str({ description: "The message, in Slack's mrkdwn" }), thread }),
	},
	{
		name: "read_slack",
		replay: "safe",
		description:
			"Read messages from the org's Slack, oldest first: a channel, a DM, or one thread. Messages nobody " +
			"addressed to the app are never sent to you; read them here when they matter.",
		parameters: obj({
			channel: str({ description: "A channel ID, #channel, or @person for the app's DM with them" }),
			thread,
			limit: opt(num({ description: "How many messages, newest kept (default 30)" })),
		}),
	},
	{
		name: "list_agents",
		replay: "safe",
		description:
			"List the coding agents on the machines you were given: each one's ID, harness, status (working, idle, " +
			"blocked, offline), when it was last active, its folder, and its name.",
		parameters: obj({
			machine: opt(str({ description: "Only agents on this machine" })),
			cwd: opt(str({ description: "Only agents working in this folder or below it" })),
		}),
	},
	{
		name: "read_agent",
		replay: "safe",
		description:
			"Read an agent's latest messages as written: its prompts and replies in full, and the tool calls between " +
			"them. Reading never interrupts the agent.",
		parameters: obj({
			id: agentId,
			last: opt(num({ description: "How many of its latest messages (default 10)" })),
			after: opt(str({ description: "Only what is newer than this cursor, from an earlier read" })),
		}),
	},
	{
		name: "message_agent",
		description:
			"Send a message to an agent. It arrives as the agent's next prompt (queued if it is working), naming you " +
			"as the sender, and what the agent sends back arrives as a message to you later. The agent sees nothing " +
			"of your conversations, so say what you need, why, and what done looks like.",
		parameters: obj({ id: agentId, text: str() }),
	},
	{
		name: "ask_agent",
		replay: "safe",
		description:
			"Ask a question about one agent and get the answer from its transcript: what it is working on, what it " +
			"decided, whether it is stuck. The agent is not interrupted and never sees the question. Use " +
			"message_agent for anything it must act on.",
		parameters: obj({ id: agentId, question: str() }),
	},
	{
		name: "agent_messages",
		replay: "safe",
		description: "What the org's agents said to each other: their latest messages and questions, or the ones that match a search.",
		parameters: obj({
			query: opt(str({ description: "Only messages that say this, or that this agent sent or got" })),
			limit: opt(num({ description: "At most this many (default 20, up to 50)" })),
		}),
	},
	{
		name: "message_linear",
		description: "Comment on a Linear issue, if the org connected Linear. Later comments on it come back to you.",
		parameters: obj({ issue: str({ description: "The issue, like ENG-123" }), text: str() }),
	},
	{
		name: "read_linear",
		replay: "safe",
		description: "Read a Linear issue and its latest comments, oldest first, if the org connected Linear.",
		parameters: obj({
			issue: str({ description: "The issue, like ENG-123" }),
			limit: opt(num({ description: "How many comments (default 20)" })),
		}),
	},
	{
		name: "list_mods",
		replay: "safe",
		description: "List the commands the org added to Context Drop (its mods), with what each takes.",
		parameters: obj({}),
	},
	{
		name: "call_mod",
		description: "Run one of the org's mods and return what it printed.",
		parameters: obj({ name: str(), input: opt(map(unknown(), { description: "The mod's input" })) }),
	},
	{
		name: "bash",
		description:
			"Run a command with bash on your own computer: a Linux sandbox that is yours alone, with your files in " +
			"/home/user kept from one message to the next. It has the internet, git, Python, and Node; install what " +
			"else you need. It is not any person's computer, and the org's agents are not on it. Returns the output " +
			"and the exit code.",
		parameters: obj({
			command: str(),
			cwd: opt(str({ description: "Where to run it (default /home/user)" })),
			timeout_seconds: opt(num({ description: "How long it may run (default 120, at most 600)" })),
		}),
	},
	{
		name: "read_file",
		replay: "safe",
		description: "Read a file on your own computer.",
		parameters: obj({ path: str({ description: "An absolute path, like /home/user/notes.md" }) }),
	},
	{
		name: "write_file",
		description: "Write a file on your own computer, making its folders; it replaces what was there.",
		parameters: obj({ path: str({ description: "An absolute path, like /home/user/notes.md" }), content: str() }),
	},
];

// ── one prompt, to try a model before a chief is made ──────────────────────

if (process.argv.includes("--check")) {
	try {
		const models = await openModels();
		const harness = await durable.Harness.open(new durable.MemoryStorage(), { models, registry: durable.createRegistry() }, ctx);
		const root = await harness.root(ctx, { agent: { model: { provider, modelId }, instructions: "Reply with the single word OK." } });
		const settled = await (await root.submit({ type: "input", content: "Say OK" }, ctx)).wait(ctx);
		const failure = settled.status === "done" ? undefined : await failed(harness, root, settled);
		await harness.close(ctx);
		if (failure) throw new Error(failure);
		process.exit(0);
	} catch (error) {
		process.stderr.write(`${message(error)}\n`);
		process.exit(1);
	}
}

// failed says why a run ended without an answer.
async function failed(harness, root, settled) {
	const live = await harness.snapshot(durable.LiveDoc, root.id, ctx).catch(() => undefined);
	const detail = live?.runFailure?.detail ?? settled.detail;
	const why = typeof detail === "string" ? detail : detail === undefined ? "" : JSON.stringify(detail);
	return why ? `${settled.reason}: ${why}` : settled.reason;
}

// ── the server ─────────────────────────────────────────────────────────────

// handlers are what the server asks of the session, once there is one.
let handlers = {};
// waiting are the answers this host waits on from the server, by their type.
const waiting = new Map();

function request(record, answer) {
	return new Promise((resolve, reject) => {
		waiting.set(answer, { resolve, reject });
		send(record);
	});
}

let buffer = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => {
	buffer += chunk;
	for (let at = buffer.indexOf("\n"); at >= 0; at = buffer.indexOf("\n")) {
		const line = buffer.slice(0, at);
		buffer = buffer.slice(at + 1);
		if (!line.trim()) continue;
		let cmd;
		try {
			cmd = JSON.parse(line);
		} catch {
			continue;
		}
		const answer = waiting.get(cmd.type);
		if (answer) {
			waiting.delete(cmd.type);
			if (cmd.error) answer.reject(new Error(cmd.error));
			else answer.resolve(cmd);
			continue;
		}
		Promise.resolve(handlers[cmd.type]?.(cmd)).catch((error) => send({ type: cmd.type, id: cmd.id, error: message(error) }));
	}
});
// The server is gone, so nothing more can be committed: whatever was running is carried on with by the
// next host, from the last commit the server has.
process.stdin.on("end", () => process.exit(0));

// ── the storage ────────────────────────────────────────────────────────────

// pi-durable's storage is a SQLite file on this server's disk. A server's disk may not outlast it, and
// another server may run the chief next, so the file is not where the conversation is kept: the
// server's database is. Every transaction that writes is sent to the server, as the statements it ran,
// before it is committed to the file, and the server keeps them in order, as a log. pi-durable shows
// nothing before its commit is stored, so nothing is shown that the log does not have.
//
// The file says in LOG which commit it holds. When it is opened, the server sends the commits after
// that one, which are run on the file; a file that is not a beginning of the log (another
// conversation's, or one older than the log goes back) is replaced by the copy the server keeps.

const LOG = "context_drop_log";

const encode = (value) =>
	typeof value === "bigint" ? { n: String(value) } : value instanceof Uint8Array ? { b: Buffer.from(value).toString("base64") } : value;
const decode = (value) =>
	value === null || typeof value !== "object" ? value : value.n !== undefined ? BigInt(value.n) : new Uint8Array(Buffer.from(value.b, "base64"));

async function mark(tx, at) {
	await tx.run(`UPDATE ${LOG} SET seq = ?, id = ?`, at.seq, at.id);
}

// openStore opens the file as the log's, and returns it with the commit it holds.
async function openStore(path) {
	for (let restored = false; ; restored = true) {
		const db = await openNodeSqliteDatabase(path);
		await db.exec(`CREATE TABLE IF NOT EXISTS ${LOG} (one INTEGER PRIMARY KEY CHECK (one = 1), seq INTEGER NOT NULL, id TEXT NOT NULL)`);
		await db.run(`INSERT OR IGNORE INTO ${LOG} VALUES (1, 0, '')`);
		const at = await db.get(`SELECT seq, id FROM ${LOG}`);
		const opened = await request({ type: "open", seq: at.seq, id: at.id, restored }, "opened");
		if (opened.replace !== undefined) {
			await db.close();
			for (const file of [path, `${path}-wal`, `${path}-shm`]) rmSync(file, { force: true });
			if (opened.replace) renameSync(opened.replace, path);
			continue;
		}
		for (const entry of opened.entries ?? []) {
			await db.transaction(async (tx) => {
				for (const [sql, params] of JSON.parse(entry.data)) {
					if (params === undefined) await tx.exec(sql);
					else await tx.run(sql, ...params.map(decode));
				}
				await mark(tx, entry);
			});
			at.seq = entry.seq;
		}
		return { db, at };
	}
}

// logged is the database as pi-durable's storage gets it: one whose every writing transaction is in the
// server's log before it is committed.
function logged(db, at) {
	const recording = (tx, writes) => ({
		exec: (sql) => (writes.push([sql]), tx.exec(sql)),
		run: (sql, ...params) => (writes.push([sql, params.map(encode)]), tx.run(sql, ...params)),
		runCounted: (sql, ...params) => (writes.push([sql, params.map(encode)]), tx.runCounted(sql, ...params)),
		get: (sql, ...params) => tx.get(sql, ...params),
		all: (sql, ...params) => tx.all(sql, ...params),
	});
	const transaction = (callback) => {
		let sent = false;
		return db
			.transaction(async (tx) => {
				const writes = [];
				const result = await callback(recording(tx, writes));
				if (writes.length === 0) return result;
				const next = { seq: at.seq + 1, id: randomUUID() };
				await mark(tx, next);
				sent = true;
				await request({ type: "commit", ...next, data: JSON.stringify(writes) }, "committed");
				at.seq = next.seq;
				return result;
			})
			.catch((error) => {
				// Whether the log has this commit is not known, or it does and the file does not. The next host
				// finds out when it opens the file; this one can no longer say what the file holds.
				if (sent) {
					send({ type: "fatal", error: `a commit was not stored: ${message(error)}` });
					process.exit(1);
				}
				throw error;
			});
	};
	return {
		transaction,
		exec: (sql) => transaction((tx) => tx.exec(sql)),
		run: (sql, ...params) => transaction((tx) => tx.run(sql, ...params)),
		runCounted: (sql, ...params) => transaction((tx) => tx.runCounted(sql, ...params)),
		get: (sql, ...params) => db.get(sql, ...params),
		all: (sql, ...params) => db.all(sql, ...params),
		close: () => db.close(),
	};
}

// ── the session ────────────────────────────────────────────────────────────

const given = new Set((env.CHIEF_TOOLS ?? "").split(",").filter(Boolean));
const registry = durable.createRegistry();
registry.install(
	durable.defineExtension({
		name: "chief",
		// Its own text, not a coding agent's: it replaces any default preamble.
		sections: [durable.section("preamble", () => env.CHIEF_SYSTEM ?? "", { tag: false })],
		tools: tools.filter((t) => given.has(t.name)).map((t) => durable.defineTool({ ...t, execute: (p) => call(t.name, p) })),
	}),
);

const store = env.CHIEF_STORE;
const { db, at } = await openStore(store).catch((error) => {
	send({ type: "fatal", error: message(error) });
	process.exit(1);
});
const harness = await durable.Harness.open(
	await SqliteStorage.open(logged(db, at)),
	{ models: await openModels(), registry, onReport: (report) => process.stderr.write(`${report.kind}: ${message(report.error)}\n`) },
	ctx,
);
const root = await harness.root(ctx, { agent: { model: { provider, modelId } } });
// The org may have changed its model since the conversation began.
await root.configure({ model: { provider, modelId } }, ctx);
// Carry on with whatever the last host left unfinished.
harness.resume();
harness.closed.then((end) => {
	if (end.kind === "failed") {
		send({ type: "fatal", error: message(end.error) });
		process.exit(1);
	}
});
send({ type: "ready" });

async function submit(cmd) {
	try {
		// A message from an agent or a person cannot be taken back, so a stopped run keeps it queued.
		const submission = await root.submit({ type: "input", content: cmd.text, requestId: cmd.id, onAbort: "keep" }, ctx);
		const settled = await submission.wait(ctx);
		const out = { type: "settled", id: cmd.id };
		if (settled.status !== "done") out.failed = await failed(harness, root, settled);
		send(out);
	} catch (error) {
		send({ type: "settled", id: cmd.id, failed: message(error) });
	}
}

const partText = (content) =>
	typeof content === "string"
		? content
		: (content ?? [])
				.filter((p) => p.type === "text")
				.map((p) => p.text)
				.join("\n");

// read turns the transcript's last entries into what `context-drop read` shows.
async function read(cmd) {
	const page = await root.entries({}, Math.min(cmd.limit ?? 400, 2000), undefined, ctx);
	const out = [];
	const calls = new Map();
	for (const e of [...page.items].reverse()) {
		if (e.kind === "pi.reset" || e.kind === "pi.compaction") out.push({ role: "compacted", text: "" });
		for (const m of e.model ?? []) {
			const time = m.timestamp ? new Date(m.timestamp).toISOString() : undefined;
			if (m.role === "user") out.push({ role: "user", text: partText(m.content), time });
			if (m.role === "assistant") {
				const said = partText(m.content);
				if (said) out.push({ role: "assistant", text: said, time });
				else if (m.stopReason === "error" && m.errorMessage) out.push({ role: "error", text: m.errorMessage, time });
				for (const part of Array.isArray(m.content) ? m.content : []) {
					if (part.type !== "toolCall") continue;
					const tool = { role: "tool", name: part.name, input: JSON.stringify(part.arguments ?? {}), time };
					calls.set(part.id, tool);
					out.push(tool);
				}
			}
			if (m.role === "toolResult") {
				const tool = calls.get(m.toolCallId);
				if (tool) Object.assign(tool, { result: partText(m.content).slice(0, 400), failed: m.isError === true });
			}
		}
	}
	send({ type: "entries", id: cmd.id, entries: out });
}

// snapshot writes a copy of the storage that is whole even while a run is writing to it, and says which
// commit it holds.
async function snapshot(cmd) {
	const from = new DatabaseSync(store, { readOnly: true });
	try {
		await backup(from, cmd.path);
	} finally {
		from.close();
	}
	const copy = new DatabaseSync(cmd.path);
	try {
		send({ type: "snapshot", id: cmd.id, seq: copy.prepare(`SELECT seq FROM ${LOG}`).get().seq });
	} finally {
		copy.close();
	}
}

// stop closes the storage, which commits what pi-durable had yet to. Closing is not a crash: what was
// running is carried on with by the next host.
async function stop() {
	await harness.close(ctx).catch(() => {});
	process.exit(0);
}

handlers = { submit, read, snapshot, stop, abort: () => root.abort(ctx) };
