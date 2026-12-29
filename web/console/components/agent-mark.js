// What an agent is and what it is doing, as every page shows them.

import { el, icon } from "../../shared/dom.js";

export const KINDS = { claude: "Claude Code", codex: "Codex", pi: "Pi", opencode: "OpenCode", agy: "Antigravity" };
export const cloudNames = { claude: "Claude Code · hosted by Context Drop", codex: "Codex · hosted by Context Drop", devin: "Devin" };
export const isCloud = (agent) => agent.id.startsWith("cloud/cs-");
export const STATUSES = { completed: "Completed", failed: "Failed", stopped: "Stopped", working: "Working", idle: "Idle", blocked: "Blocked", unknown: "Unknown", offline: "Offline", online: "Online" };

export const kindName = (kind) => KINDS[kind] || cloudNames[kind] || kind;
export const statusOf = (agent) => (STATUSES[agent.status] ? agent.status : "unknown");
export const status = (kind, label = STATUSES[kind]) => el("span", { class: "status st-" + kind }, el("span", { class: "dot" }), label);

// kindMark is an agent's own mark; a kind this page does not know shows the generic bot.
export const kindMark = (kind) => (Object.hasOwn(KINDS, kind) ? icon(kind, "agent-logo") : icon("bot", "icon agent-logo"));

// agentChips names the agents Context Drop works with, each with its mark.
export const agentChips = () => el("ul", { class: "agent-chips" }, Object.keys(KINDS).map((kind) => el("li", { class: "chip" }, kindMark(kind), KINDS[kind])));

// agentID shows an agent's ID in mono, and anyone else's name as written.
export const agentID = (name) => (name.includes("/") ? el("span", { class: "id" }, name) : name);
