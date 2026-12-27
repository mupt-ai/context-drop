// The tools an agent has for one message: the org's, which the server runs, and its own computer's.
import * as durable from "@earendil-works/pi-durable";
import { createBashTool, createEditTool, createReadTool, createWriteTool } from "@earendil-works/pi-durable/tools";
import * as sandbox from "./sandbox/index.ts";
import { serverUrl } from "./store.ts";
import type { TurnRequest } from "./types.ts";

// The tools that run on the agent's own computer are pi-durable's own, by the names the server lets them by.
const COMPUTER_TOOLS = { bash: createBashTool(), read: createReadTool(), write: createWriteTool(), edit: createEditTool() };
const onComputer = (name: string): name is keyof typeof COMPUTER_TOOLS => Object.hasOwn(COMPUTER_TOOLS, name);

// callTool is one call of one of the org's tools, made to the org server as this agent, which checks it against what
// the agent was given and runs it. It names the message it is made for, so a call that outlives that message's turn
// (one still in flight when the server gave up on it) is refused rather than taken for the next message's.
async function callTool(req: TurnRequest, tool: string, args: Record<string, unknown>, signal?: AbortSignal) {
	const res = await fetch(`${serverUrl(req)}/tool`, {
		method: "POST",
		headers: { Authorization: `Bearer ${req.token}`, "Content-Type": "application/json" },
		body: JSON.stringify({ tool, args: args ?? {}, turn: req.id }),
		signal,
	});
	const raw = await res.text();
	let data: { text?: string; error?: { message?: string } } = {};
	try {
		data = JSON.parse(raw);
	} catch {}
	if (!res.ok) throw new Error(data.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text" as const, text: data.text ?? "" }] };
}

// registryFor holds what the agent is told and the tools the server lets it use for one message.
export function registryFor(req: TurnRequest, signal?: AbortSignal) {
	const tools = req.tools ?? [];
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
			// Its own text, not a coding agent's: it replaces any default preamble.
			sections: [durable.section("preamble", () => req.system ?? "", { tag: false })],
			tools: tools
				.filter((t) => !onComputer(t.name))
				.map((t) =>
					durable.defineTool({
						name: t.name,
						description: t.description,
						parameters: t.schema ?? { type: "object" },
						// Reading changes nothing, so a read cut off by a restart runs again. Anything else is never run
						// twice: one cut off comes back to the model as interrupted, and the model decides.
						...(t.safe ? { replay: "safe" } : {}),
						execute: (params) => callTool(req, t.name, params as Record<string, unknown>, signal),
					}),
				),
		}),
	);
	if (req.computer) {
		const names = tools.map((t) => t.name).filter(onComputer);
		registry.install(durable.defineExtension({ name: "computer", tools: names.map((n) => COMPUTER_TOOLS[n]) }));
	}
	return registry;
}

// computerOf is the agent's computer as pi-durable's tools reach it, for an agent that has one.
export const computerOf = ({ computer: c, org, agent }: TurnRequest, use: sandbox.Use) => (c ? sandbox.env({ org, agent, ...c }, use) : undefined);
