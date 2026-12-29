// An agent's row on the Agents page. Clicking a row opens its direct message with its raw trace.

import { copyText } from "../../shared/copy.js";
import { el, icon } from "../../shared/dom.js";
import { kindMark, kindName, status, statusOf } from "../components/agent-mark.js";
import { personAvatar } from "../components/avatar.js";
import { messageButton } from "../components/controls.js";
import { age, millis, shortPath } from "../format.js";
import { agentDMHref, canMessageAgent } from "../messages/chat.js";
import { newMessage } from "../messages/compose.js";
import { agentPerson, personNamed, startedFrom } from "./roster.js";

export const agentToggle = (id) => document.querySelector(`#agents-panel [data-agent="${CSS.escape(id)}"]`);

function openAgentDM(agent) {
  const href = agentDMHref(agent);
  if (href) {
    location.hash = href;
    return;
  }
  if (canMessageAgent(agent)) newMessage(agent.id);
}

// agentRow is an agent's row. Clicking it opens the agent's DM directly with its raw trace.
export function agentRow(agent, depth) {
  const href = agentDMHref(agent);
  const harness = el("span", { class: "agent-harness", "aria-hidden": "true" }, kindMark(agent.kind));
  const name = agent.agent_type || agent.name || "";
  const lead = depth ? el("span", { class: "agent-harness", "aria-hidden": "true" }, icon("elbow")) : null;
  const openLink = href
    ? el("a", { class: "sr-only", href, "data-agent": agent.id }, "Open " + (name || agent.id))
    : el("span", { "data-agent": agent.id });
  return el("tr", {
    class: "agent" + (depth ? " sub" : ""),
    onclick: (e) => {
      const sel = getSelection();
      if (sel.isCollapsed || !e.currentTarget.contains(sel.anchorNode)) openAgentDM(agent);
    },
  },
    el("td", { title: kindName(agent.kind) + " · " + agent.id }, el("div", { class: "agent-id" }, openLink, lead, harness, el("span", { class: "sr-only" }, kindName(agent.kind)), copyCell(agent.id + " id", agent.id, shownID(agent), "id"), fromMark(agent),
      canMessageAgent(agent) && messageButton(name || agent.id, () => openAgentDM(agent)))),
    el("td", {}, status(statusOf(agent))),
    el("td", { class: "muted agent-active" }, age(millis(agent.last_active))),
    ownerCell(agent),
    el("td", { class: "path", title: agent.cwd }, agent.cwd && copyCell(agent.id + " folder", agent.cwd, shortPath(agent.cwd))),
    el("td", { class: "agent-name", title: agent.name || "" }, name && copyCell(agent.id + " name", name)),
  );
}

// shownID is an agent's ID with its machine apart, which a phone leaves out: the group's heading names it.
function shownID(agent) {
  const prefix = agent.machine + "/";
  if (!agent.machine || !agent.id.startsWith(prefix)) return agent.id;
  return [el("span", { class: "id-machine" }, prefix), agent.id.slice(prefix.length)];
}

// fromMark marks an agent started from another machine; its details say from where.
function fromMark(agent) {
  const from = startedFrom(agent);
  if (!from) return null;
  const text = "Started from " + from;
  return el("span", { class: "agent-from", title: text }, icon("to"), el("span", { class: "sr-only" }, text));
}

// ownerCell shows who started the agent (agentPerson): their photo, or their initials, named on hover.
function ownerCell(agent) {
  const id = agentPerson(agent);
  if (!id) return el("td", { class: "agent-owner muted" }, "–");
  const p = personNamed(id);
  const from = startedFrom(agent);
  const title = p.name + (from ? " · started from " + from : "");
  return el("td", { class: "agent-owner", title }, personAvatar(p, "sm"), el("span", { class: "sr-only" }, title));
}

// ———— Copying from a row ————

const copied = { key: "", timer: 0 };

const paintCopied = () => {
  for (const c of document.querySelectorAll(".copy-cell")) c.classList.toggle("copied", !!copied.key && c.dataset.copy === copied.key);
};

// copyCell is a piece of a row's text that a press copies; a border on hover says so. Dragging to
// select part of it is not a press.
function copyCell(key, text, shown = text, cls = "") {
  const cell = el("span", { class: ("copy-cell " + cls).trim() + (copied.key === key ? " copied" : ""), "data-copy": key, title: "Copy", onclick: (e) => {
    e.stopPropagation();
    if (!getSelection().isCollapsed) return;
    copyText(text, cell, (on) => {
      if (!on) return;
      copied.key = key;
      paintCopied();
      clearTimeout(copied.timer);
      copied.timer = setTimeout(() => { copied.key = ""; paintCopied(); }, 2000);
      const now = [...document.querySelectorAll(".copy-cell")].find((c) => c.dataset.copy === key);
      if (now) showCopied(now);
    });
  } }, shown);
  return cell;
}

let copiedTip = null;

function showCopied(node) {
  if (!copiedTip) {
    copiedTip = el("div", { class: "copied-tip", "aria-hidden": "true" }, "Copied");
    document.body.append(copiedTip);
    addEventListener("scroll", () => copiedTip.classList.remove("show"), { passive: true, capture: true });
  }
  const r = node.getBoundingClientRect();
  copiedTip.style.left = r.left + r.width / 2 + "px";
  copiedTip.style.top = r.top + "px";
  copiedTip.classList.add("show");
  clearTimeout(copiedTip.timer);
  copiedTip.timer = setTimeout(() => copiedTip.classList.remove("show"), 1200);
}
