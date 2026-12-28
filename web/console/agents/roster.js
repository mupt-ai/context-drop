// The org's agents: whose each one is, what started it, and which of them the console lists.

import { millis } from "../format.js";
import { state } from "../session.js";
import { signal } from "../signal.js";

export const openRows = new Map(); // agents whose messages are open: ID → the row of them, kept across refreshes
export const agentsChanged = signal(); // the page is arranged or filtered another way, or, with true, has messages to read

export const agentMachine = (agent) => agent.machine || agent.id.split("/")[0];

// A hire runs on a machine of the server's own, agent-NAME. It has a page of its own under Hires, so the
// Agents page, which is the machines people added, leaves it out. hireOf is the name that hire has now, or "" for
// an agent on someone's machine.
export function hireOf(id) {
  if (!id.startsWith("agent-")) return "";
  const address = state.agents.find((agent) => agent.id === id)?.preferred || id.split("/")[0];
  return address.slice("agent-".length);
}
const machineAgents = () => state.agents.filter((agent) => !hireOf(agent.id));

// startedFrom is the agent (an org ID) or the machine (a bare name) that started this one with
// `cdrop start`, and startedHere the agents this one started on other machines.
const startedBy = (id) => state.started_by?.[id];
export const startedFrom = (agent) => startedBy(agent.id)?.from || "";
export const startedHere = (agent) => Object.keys(state.started_by || {}).filter((id) => startedBy(id).from === agent.id);

// agentPerson is the ID of whoever an agent belongs to. One started with `cdrop start`, and its subagents,
// are its starter's, or nobody's when the start names nobody; any other is its machine's owner's.
export function agentPerson(agent) {
  const start = startedBy(agent.id) || startedBy(agent.root);
  return start ? start.person || "" : state.machines.find((m) => m.name === agentMachine(agent))?.added_by_id;
}

// personNamed is the person with an ID. One who left the org is still named by the machines they added.
export const personNamed = (id) => state.people.find((p) => p.id === id)
  || { id, name: state.machines.find((m) => m.added_by_id === id)?.added_by || id };
export const personAgents = (person) => listedAgents().filter((agent) => agentPerson(agent) === person.id);

// withParents adds the agents that started any of these, so a subagent never shows without its parent.
export function withParents(list) {
  const byId = new Map(machineAgents().map((agent) => [agent.id, agent]));
  const ids = new Set(list.map((agent) => agent.id));
  const out = [...list];
  for (let agent of list) {
    while (agent.role !== "main" && agent.parent && byId.has(agent.parent) && !ids.has(agent.parent)) {
      agent = byId.get(agent.parent);
      ids.add(agent.id);
      out.push(agent);
    }
  }
  return out;
}

// listedAgents are the agents the Agents page has rows for. A subagent shows while it is recent; finished
// ones would bury the sessions people care about.
export function listedAgents() {
  const recent = Date.now() - 3600e3;
  return withParents(machineAgents().filter((agent) => agent.role === "main" || openRows.has(agent.id) || millis(agent.last_active) > recent));
}

// agentTree orders one machine's agents with each subagent right under the agent that started it, as
// [agent, depth] pairs. Siblings go working first, then by when they last did something; an agent counts
// as working, and as recent, while anything under it is.
export function agentTree(rows) {
  const ids = new Set(rows.map((agent) => agent.id));
  const kids = new Map();
  const roots = [];
  for (const agent of rows) {
    if (agent.role === "main" || !agent.parent || agent.parent === agent.id || !ids.has(agent.parent)) roots.push(agent);
    else kids.set(agent.parent, [...(kids.get(agent.parent) || []), agent]);
  }
  const busy = new Map();
  const latest = new Map();
  const measure = (agent) => {
    if (busy.has(agent.id)) return;
    busy.set(agent.id, agent.status === "working");
    latest.set(agent.id, millis(agent.last_active) || 0);
    for (const k of kids.get(agent.id) || []) {
      measure(k);
      if (busy.get(k.id)) busy.set(agent.id, true);
      latest.set(agent.id, Math.max(latest.get(agent.id), latest.get(k.id)));
    }
  };
  rows.forEach(measure);
  const order = (list) => list.sort((a, b) => busy.get(b.id) - busy.get(a.id) || latest.get(b.id) - latest.get(a.id) || a.id.localeCompare(b.id));
  const out = [];
  const placed = new Set();
  const walk = (agent, depth) => {
    if (placed.has(agent.id)) return;
    placed.add(agent.id);
    out.push([agent, depth]);
    for (const k of order(kids.get(agent.id) || [])) walk(k, depth + 1);
  };
  for (const agent of order(roots)) walk(agent, 0);
  for (const agent of rows) walk(agent, 0); // only agents whose parents start each other, which can't happen
  return out;
}
