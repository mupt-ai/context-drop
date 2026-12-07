// One persistent agent's conversation on pi-durable: a message is run to its end, and the transcript is read.
//
// The worker keeps nothing a persistent agent needs. Its files are copies of the log the org server keeps (store.mjs),
// so a message may land on any instance, and an instance that dies in the middle of one leaves the log as
// far as it got: whoever takes the persistent agent next carries on from there.
import { createHash } from "node:crypto";
import { copyFileSync, mkdirSync, rmSync } from "node:fs";
import { backup, DatabaseSync } from "node:sqlite";
import { join } from "node:path";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import * as durable from "@earendil-works/pi-durable";
import { SqliteStorage } from "@earendil-works/pi-durable/storage/sqlite";
import { openNodeSqliteDatabase } from "@earendil-works/pi-durable/storage/sqlite/node";
import * as computer from "./computer.mjs";
import { openModels } from "./models.mjs";
import { toSchema } from "./schema.mjs";
import { logClient, logged, openStore, removeFiles } from "./store.mjs";

const message = (error) => String(error?.message ?? error);

export const DATA_DIR = process.env.AGENTS_WORKER_DIR ?? "/tmp/agents-worker";

const dirOf = (org, persistent) => {
	const dir = join(DATA_DIR, createHash("sha256").update(`${org}\0${persistent}`).digest("hex").slice(0, 32));
	mkdirSync(dir, { recursive: true, mode: 0o700 });
	return dir;
};

// Messages for one persistent agent run one at a time on an instance; the server sends one at a time, and another
// instance writing the log at once is caught by the log.
const chains = new Map();
function exclusive(key, work) {
	const run = (chains.get(key) ?? Promise.resolve()).catch(() => {}).then(work);
	const tail = run.catch(() => {});
	chains.set(key, tail);
	tail.then(() => chains.get(key) === tail && chains.delete(key));
	return run;
}

// failed says why a run ended without an answer.
async function failure(harness, root, settled) {
	const live = await harness.snapshot(durable.LiveDoc, root.id, ctx).catch(() => undefined);
	const detail = live?.runFailure?.detail ?? settled.detail;
	const why = typeof detail === "string" ? detail : detail === undefined ? "" : JSON.stringify(detail);
	return why ? `${settled.reason}: ${why}` : settled.reason;
}

// callTool is one call of a tool. Those on the persistent agent's own computer run from here, with the E2B key the
// server sent for this message. Every other is made to the org server as this persistent agent, which checks it
// against what the persistent agent was given and runs it.
async function callTool(req, tool, args, signal) {
	if (req.computer && computer.TOOLS.includes(tool)) {
		const who = { org: req.org, persistent: req.persistent, key: req.computer.key, template: req.computer.template, error: req.computer.error };
		return { output: [{ type: "text", text: await computer.run(who, tool, args, signal) }] };
	}
	const { api, org, token } = req;
	const res = await fetch(`${api.replace(/\/+$/, "")}/v1/${encodeURIComponent(org)}/agents/tool`, {
		method: "POST",
		headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
		body: JSON.stringify({ tool, args: args ?? {} }),
		signal,
	});
	const raw = await res.text();
	let data = raw;
	try {
		data = JSON.parse(raw);
	} catch {}
	if (!res.ok) throw new Error(data?.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text", text: data.text ?? "" }] };
}

function registryFor(req, signal) {
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "persistent",
			// Its own text, not a coding agent's: it replaces any default preamble.
			sections: [durable.section("preamble", () => req.system ?? "", { tag: false })],
			tools: (req.tools ?? []).map((t) =>
				durable.defineTool({
					name: t.name,
					description: t.description,
					parameters: toSchema(t.schema ?? { type: "object", properties: {} }),
					// Reading changes nothing, so a read cut off by a restart runs again. Anything else is never run
					// twice: one cut off comes back to the model as interrupted, and the model decides.
					...(t.safe ? { replay: "safe" } : {}),
					execute: (params) => callTool(req, t.name, params, signal),
				}),
			),
		}),
	);
	return registry;
}

// turn gives a persistent agent one message and waits for the end of it. It returns why the model could not answer,
// when it could not.
export function turn(req, signal) {
	return exclusive(`${req.org}\0${req.persistent}`, async () => {
		const file = join(dirOf(req.org, req.persistent), "turn.sqlite");
		const log = logClient(req);
		const store = await openStore(file, log);
		const wrapped = logged(store.db, store.at, log);
		let harness;
		try {
			const models = await openModels(req.model, req.key);
			harness = await durable.Harness.open(
				await SqliteStorage.open(wrapped.storage),
				{ models, registry: registryFor(req, signal), onReport: (report) => process.stderr.write(`${report.kind}: ${message(report.error)}\n`) },
				ctx,
			);
			const selected = { provider: req.model.provider, modelId: req.model.model };
			const root = await harness.root(ctx, { agent: { model: selected } });
			// The org may have changed its model since the conversation began.
			await root.configure({ model: selected }, ctx);
			// Carry on with whatever the last instance left unfinished.
			harness.resume();
			const stop = () => root.abort(ctx).catch(() => {});
			signal?.addEventListener("abort", stop, { once: true });
			// A message from an agent or a person cannot be taken back, so a stopped run keeps it queued.
			const submission = await root.submit({ type: "input", content: req.text, requestId: req.id, onAbort: "keep" }, ctx);
			const settled = await submission.wait(ctx);
			if (signal?.aborted) throw new Error("stopped");
			return settled.status === "done" ? "" : await failure(harness, root, settled);
		} finally {
			// Closing commits what pi-durable had yet to. It is not a crash: what was running is carried on with
			// by whoever takes the persistent agent next.
			if (harness) await harness.close(ctx).catch(() => {});
			else await wrapped.storage.close().catch(() => {});
			if (wrapped.state.broken) removeFiles(file);
		}
	});
}

const partText = (content) =>
	typeof content === "string"
		? content
		: (content ?? [])
				.filter((p) => p.type === "text")
				.map((p) => p.text)
				.join("\n");

// transcript turns a conversation's entries into what `context-drop read` shows.
async function transcript(root, limit) {
	const page = await root.entries({}, Math.min(limit ?? 400, 2000), undefined, ctx);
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
	return out;
}

// read returns a persistent agent's latest entries, in the middle of a message too. It reads a copy of the log kept
// apart from the one messages run on, and opens each read on a copy of that, so reading writes nothing
// anywhere.
export function read(req) {
	return exclusive(`read\0${req.org}\0${req.persistent}`, async () => {
		const dir = dirOf(req.org, req.persistent);
		const base = join(dir, "read.sqlite");
		const { db } = await openStore(base, logClient(req));
		await db.close();
		const copy = join(dir, `read-${process.pid}-${Date.now()}.sqlite`);
		try {
			const from = new DatabaseSync(base, { readOnly: true });
			try {
				await backup(from, copy);
			} finally {
				from.close();
			}
			const harness = await durable.Harness.open(
				await SqliteStorage.open(await openNodeSqliteDatabase(copy)),
				{ models: await openModels(req.model, req.key ?? "unused"), registry: durable.createRegistry() },
				ctx,
			);
			try {
				const root = await harness.root(ctx, { agent: { model: { provider: req.model.provider, modelId: req.model.model } } });
				return await transcript(root, req.limit);
			} finally {
				await harness.close(ctx).catch(() => {});
			}
		} finally {
			removeFiles(copy);
		}
	});
}

// check tries a model with one prompt, before a persistent agent is made with it.
export async function check(req) {
	const models = await openModels(req.model, req.key);
	const harness = await durable.Harness.open(new durable.MemoryStorage(), { models, registry: durable.createRegistry() }, ctx);
	try {
		const selected = { provider: req.model.provider, modelId: req.model.model };
		const root = await harness.root(ctx, { agent: { model: selected, instructions: "Reply with the single word OK." } });
		const settled = await (await root.submit({ type: "input", content: "Say OK" }, ctx)).wait(ctx);
		return settled.status === "done" ? "" : await failure(harness, root, settled);
	} finally {
		await harness.close(ctx).catch(() => {});
	}
}

// forget deletes what this instance holds of a persistent agent, once it is removed.
export function forget(org, persistent) {
	rmSync(dirOf(org, persistent), { recursive: true, force: true });
}

// discard throws a persistent agent's computer away, when the persistent agent is removed or loses it.
export function discard(req) {
	return computer.kill({ org: req.org, persistent: req.persistent, key: req.key });
}
