// The tools an agent has for one turn: the org's, which the server runs, and its own computer's.
import * as durable from "@earendil-works/pi-durable";
import { createBashTool, createEditTool, createReadTool, createWriteTool } from "@earendil-works/pi-durable/tools";
import { postServer } from "./store.ts";
import type { TurnRequest } from "./types.ts";

// The tools that run on the agent's own computer are pi-durable's own, by the names the server lets them by.
const COMPUTER_TOOLS = { bash: createBashTool(), read: createReadTool(), write: createWriteTool(), edit: createEditTool() };
const onComputer = (name: string): name is keyof typeof COMPUTER_TOOLS => Object.hasOwn(COMPUTER_TOOLS, name);

// callTool is one call of one of the org's tools, made to the org server as this agent, which checks it against what
// the agent was given and runs it. It names the turn and scope it is made for, so a call that outlives them (one still
// in flight when the server gave up on the turn) is refused rather than taken for the next turn's.
async function callTool(req: TurnRequest, tool: string, args: Record<string, unknown>, signal: AbortSignal) {
	const { res, raw } = await postServer(req, "tool", { tool, args: args ?? {}, turn: req.id, scope: req.scope }, signal);
	let data: { text?: string; error?: { message?: string } } = {};
	try {
		data = JSON.parse(raw);
	} catch {}
	if (!res.ok) throw new Error(data.error?.message ?? `the server answered ${res.status}: ${raw.slice(0, 300)}`);
	return { output: [{ type: "text" as const, text: data.text ?? "" }] };
}

// FinishAtBoundary ends the turn after its current tools, before another model request, when a message of another
// scope waits.
const FinishAtBoundary = durable.defineTask<null, { phase: "finish" }, { terminate: true }>({
	name: "context-drop/handoff",
	version: 1,
	initial: () => ({ phase: "finish" }),
	phases: {
		finish: async (_task, runtime, context) => {
			await runtime.commit(() => ({ status: "terminal", outcome: { status: "completed", result: { terminate: true } } }), context);
		},
	},
	abort: async (_task, runtime, context) => {
		await runtime.commit(() => ({ status: "terminal", outcome: { status: "aborted" } }), context);
	},
});

// Wait for received inputs to reach the durable inbox before pi selects steers at either boundary.
// Only a tool round needs an explicit handoff. A final answer already ends the run.
export function registryFor(req: TurnRequest, signal: AbortSignal, drainInputs: () => Promise<boolean>) {
	const tools = req.tools ?? [];
	const registry = durable.createRegistry();
	registry.install(
		durable.defineExtension({
			name: "agent",
			tasks: [FinishAtBoundary],
			hooks: [durable.hook(durable.GenerationTask, {
				async afterTools() {
					if (await drainInputs()) return { tasks: [durable.hookTask(FinishAtBoundary, null)] };
				},
				async onYield() {
					await drainInputs();
				},
			})],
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
