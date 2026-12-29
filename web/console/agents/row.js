// An agent's row on the Agents page, and the messages that open under it.

import { copyText } from "../../shared/copy.js";
import { calm, el, icon } from "../../shared/dom.js";
import { kindMark, kindName, status, statusOf } from "../components/agent-mark.js";
import { personAvatar } from "../components/avatar.js";
import { button } from "../components/controls.js";
import { atEnd, readTranscript } from "../components/transcript.js";
import { age, millis, shortPath } from "../format.js";
import { api } from "../api.js";
import { composer } from "../messages/composer.js";
import { inOrg, me, state } from "../session.js";
import { agentMachine, agentPerson, agentsChanged, openRows, personNamed, startedFrom, startedHere } from "./roster.js";

export const agentToggle = (id) => document.querySelector(`#agents-panel [data-agent="${CSS.escape(id)}"]`);

function canMessage(agent) {
  const machine = state.machines.find((m) => m.name === agentMachine(agent));
  return me.user && agent.role === "main" && agent.status !== "offline" && machine?.online &&
    (!machine.accept || machine.accept === "org" || (machine.accept === "mine" && machine.added_by_id === me.user.id));
}

function messageAgent(agent) {
  const id = agent.id;
  if (!openRows.has(id)) toggleAgent(id);
  const details = openRows.get(id).querySelector(".agent-details");
  if (!details.querySelector("form")) {
    details.append(composer("Message " + (agent.name || id), async (body) => {
      await api("POST", inOrg("messages"), { to: id, ...body });
      if (openRows.has(id)) loadMessages(id);
    }));
  }
  const box = details.querySelector("textarea");
  box.focus();
  box.scrollIntoView({ block: "nearest" });
}

// agentRow is an agent's row. A subagent's has an elbow where a main agent's has the chevron: it hangs from
// the agent that started it, above.
export function agentRow(agent, depth) {
  const isOpen = openRows.has(agent.id);
  const toggle = el("button", { type: "button", class: "icon-btn sm agent-toggle", "data-agent": agent.id, "aria-expanded": String(isOpen), "aria-controls": openRows.get(agent.id)?.id, "aria-label": "Messages from " + agent.id + (depth ? ", a subagent" : ""),
    onclick: (e) => { e.stopPropagation(); toggleAgent(agent.id); } }, icon(depth ? "elbow" : "chevron"));
  // The machine is named once, in its group's heading; a row shows only what the agent is.
  const harness = el("span", { class: "agent-harness", "aria-hidden": "true" }, kindMark(agent.kind));
  const name = agent.agent_type || agent.name || "";
  return el("tr", {
    class: "agent" + (depth ? " sub" : "") + (isOpen ? " open" : ""),
    // Dragging to select an ID is not a click on the row.
    onclick: (e) => {
      const sel = getSelection();
      if (sel.isCollapsed || !e.currentTarget.contains(sel.anchorNode)) toggleAgent(agent.id);
    },
  },
    el("td", { title: kindName(agent.kind) + " · " + agent.id }, el("div", { class: "agent-id" }, toggle, harness, el("span", { class: "sr-only" }, kindName(agent.kind)), copyCell(agent.id + " id", agent.id, shownID(agent), "id"), fromMark(agent),
      canMessage(agent) && button("outline sm", "Message", (e) => { e.stopPropagation(); messageAgent(agent); }))),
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

// copied is the cell whose text is on the clipboard, by its key (which agent, which column), so the row
// being drawn again keeps its mark. Each copy that succeeds takes the mark, as its text is the clipboard's
// now, and one timer takes it off two seconds after the last; a failed copy changes nothing.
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
      if (!on) return; // the timer below takes the mark off, not copyText's own
      copied.key = key;
      paintCopied();
      clearTimeout(copied.timer);
      copied.timer = setTimeout(() => { copied.key = ""; paintCopied(); }, 2000);
      // The row may have been drawn again while the clipboard took the text: the label goes by the cell shown now.
      const now = [...document.querySelectorAll(".copy-cell")].find((c) => c.dataset.copy === key);
      if (now) showCopied(now);
    });
  } }, shown);
  return cell;
}

// showCopied says "Copied" over what was just copied, for a moment. Screen readers hear it from
// copyText's status line.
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

// ———— What opens under a row ————

// toggleAgent opens an agent's latest messages under its row, or closes them; they slide open and shut.
export function toggleAgent(id) {
  const row = openRows.get(id);
  if (row) {
    if (row.closing) return;
    const box = row.querySelector(".agent-details");
    const done = () => {
      if (openRows.get(id) !== row) return;
      openRows.delete(id);
      agentsChanged.send(true);
    };
    if (!row.isConnected || calm.matches) return done();
    row.closing = true;
    const line = agentToggle(id)?.closest("tr");
    if (line) line.classList.remove("open"); // the chevron turns back as it starts to close
    entriesGlide(box, box.offsetHeight, 0).finished.catch(() => {}).then(done);
    return;
  }
  const fresh = el("tr", { class: "transcript", id: "transcript-" + encodeURIComponent(id) }, el("td", { colspan: "6" }, el("div", { class: "agent-details" }, agentBrief(id),
    el("div", { class: "entries" }, el("p", { class: "muted", role: "status" }, "Loading…")))));
  openRows.set(id, fresh);
  agentsChanged.send(true);
  if (fresh.isConnected && !calm.matches) {
    const box = fresh.querySelector(".agent-details");
    entriesGlide(box, 0, box.offsetHeight);
  }
}

// agentBrief heads an open agent's messages on a phone, where the row has room for little: its whole ID
// with a button to copy it, and its folder.
function agentBrief(id) {
  const agent = state.agents.find((x) => x.id === id);
  const shown = el("span", { class: "id" }, id);
  const copy = button("outline sm", "Copy ID", (e) => {
    e.stopPropagation();
    copyText(id, shown, (on) => { copy.textContent = on ? "Copied" : "Copy ID"; });
  });
  return el("div", { class: "agent-brief" },
    el("div", { class: "agent-brief-text" }, shown, agent?.cwd && el("span", { class: "path" }, shortPath(agent.cwd))), copy);
}

// lineage says, above an open agent's messages, what started it from another machine and what it
// started on others, each agent a link to its row.
function lineage(agent, showAgent) {
  const lines = [];
  const from = startedFrom(agent);
  if (from) {
    const who = personNamed(agentPerson(agent)).name;
    lines.push(from.includes("/")
      ? ["Started from ", agentLink(from, showAgent), " for " + who]
      : ["Started by " + who + " from ", el("span", { class: "id" }, from)]);
  }
  for (const id of startedHere(agent)) lines.push(["Started ", agentLink(id, showAgent)]);
  if (!lines.length) return null;
  return el("div", { class: "agent-lineage" }, ...lines.map((parts) => el("div", { class: "lineage-line" }, icon("to"), el("span", {}, ...parts))));
}

// withLineage keeps an open agent's lineage up to date as it is drawn: what it started, which of those
// agents still run, and who started it can all change while it stays open. It is replaced only when what
// it shows differs, so a link being focused or hovered is not swapped out on every refresh.
export function withLineage(row, agent, showAgent) {
  const now = lineage(agent, showAgent);
  const html = now ? now.outerHTML : "";
  if (row.lineage === html) return row;
  row.lineage = html;
  const details = row.querySelector(".agent-details");
  details.querySelector(".agent-lineage")?.remove();
  if (now) details.querySelector(".entries").before(now);
  return row;
}

// agentLink names an agent and, while it runs, opens it (showAgent).
function agentLink(id, showAgent) {
  if (!state.agents.some((agent) => agent.id === id)) return el("span", { class: "id muted", title: "No longer running" }, id);
  return el("button", { type: "button", class: "id lineage-link", onclick: (e) => { e.stopPropagation(); showAgent(id); } }, id);
}

// entriesGlide slides an agent's details from one height to another. A table row can't be animated
// itself; the box in it can. Lower than its padding, the padding shrinks with it, so at 0 nothing shows.
function entriesGlide(box, from, to) {
  for (const agent of box.getAnimations()) agent.cancel();
  const style = getComputedStyle(box);
  const top = parseFloat(style.paddingTop), bottom = parseFloat(style.paddingBottom);
  const frame = (h) => {
    const k = top + bottom ? Math.min(1, h / (top + bottom)) : 1;
    return { height: h + "px", paddingTop: top * k + "px", paddingBottom: bottom * k + "px", overflow: "hidden" };
  };
  return box.animate([frame(from), frame(to)], { duration: 180, easing: "ease-out" });
}

export async function loadMessages(id) {
  const row = openRows.get(id);
  const agent = state.agents.find((a) => a.id === id);
  if (!agent || !canMessage(agent)) row.querySelector(".chat-composer")?.remove();
  const request = row.reading = {};
  const { key, draw } = await readTranscript(id, 20, "No messages yet.");
  if (openRows.get(id) !== row || row.reading !== request || row.seen === key) return;
  const details = row.querySelector(".agent-details");
  const box = row.querySelector(".entries");
  const follow = row.seen === undefined || atEnd(box);
  row.seen = key;
  const was = details.getBoundingClientRect().height; // where it is now, opening or not
  box.replaceChildren(...draw());
  // From "Loading…" to the messages, the details grow to them from wherever they are rather than jumping.
  if (!row.closing && !calm.matches && row.isConnected) {
    for (const agent of details.getAnimations()) agent.cancel();
    if (Math.abs(details.offsetHeight - was) > 1) entriesGlide(details, was, details.offsetHeight);
  }
  if (follow) box.scrollTop = box.scrollHeight;
}
