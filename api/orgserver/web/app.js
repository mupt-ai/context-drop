"use strict";

// Every call carries the header the server requires, so another site can't act with this session.
async function api(method, path, body) {
  const res = await fetch("/api/" + path, {
    method,
    headers: { "X-Context-Drop": "web", "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: "same-origin",
  });
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error((data.error && data.error.message) || res.statusText);
    err.status = res.status;
    err.code = data.error && data.error.code;
    throw err;
  }
  return data;
}

// el builds DOM from text only, never HTML: transcripts are shown exactly as written.
function el(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k === "class") node.className = v;
    else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return node;
}

// icon draws one of the symbols in index.html.
function icon(name, cls) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", cls || "icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS(ns, "use");
  use.setAttribute("href", "#i-" + name);
  svg.append(use);
  return svg;
}

const $ = (id) => document.getElementById(id);
const show = (id, on) => { $(id).hidden = !on; };
const sentence = (s) => s.charAt(0).toUpperCase() + s.slice(1);
const day = (t) => new Date(t).toLocaleDateString([], { month: "short", day: "numeric" });
const dayTime = (t) => new Date(t).toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });

// since says how long ago something happened, in words.
function since(ms) {
  const m = Math.floor(Math.max(0, Date.now() - ms) / 60000);
  if (m < 1) return "Just now";
  if (m < 60) return m + (m === 1 ? " minute ago" : " minutes ago");
  return dayTime(ms);
}
const when = (iso) => (iso ? Date.parse(iso) : 0);

function ago(ms) {
  if (!ms) return "–";
  const s = Math.max(0, (Date.now() - ms) / 1000);
  if (s < 60) return "now";
  if (s < 3600) return Math.floor(s / 60) + "m";
  if (s < 172800) return Math.floor(s / 3600) + "h";
  return Math.floor(s / 86400) + "d";
}

function shortPath(p) {
  const m = /^\/(Users|home)\/[^/]+/.exec(p || "");
  return m ? "~" + p.slice(m[0].length) : p || "";
}

function initials(name) {
  return name.split(/\s+/).filter(Boolean).slice(0, 2).map((w) => w[0].toUpperCase()).join("") || "?";
}

const KINDS = { claude: "Claude Code", codex: "Codex", pi: "Pi", opencode: "OpenCode", agy: "Antigravity" };
const STATUSES = { working: "Working", idle: "Idle", blocked: "Blocked", unknown: "Unknown", offline: "Offline", online: "Online" };

function status(kind, label) {
  const k = STATUSES[kind] ? kind : "unknown";
  return el("span", { class: "status st-" + k }, el("span", { class: "dot" }), label || STATUSES[k]);
}

// agentLogo is an agent's own mark, named for screen readers. A kind this page does not know shows
// the generic bot.
function agentLogo(kind) {
  const marked = Object.hasOwn(KINDS, kind);
  const svg = icon(marked ? kind : "bot", marked ? "agent-logo" : "icon agent-logo");
  svg.removeAttribute("aria-hidden");
  svg.setAttribute("role", "img");
  svg.setAttribute("aria-label", KINDS[kind] || kind);
  return svg;
}

// agentChips names the agents Context Drop works with, each with its mark.
const agentChips = () => el("ul", { class: "agent-chips" }, Object.keys(KINDS).map((k) =>
  el("li", { class: "chip" }, icon(k, "agent-logo"), KINDS[k])));

const DOCS = "https://docs.cdrop.dev/";
const NEW_ORG = "+"; // the approval page's "New Org" choice; no org name starts with it

const PAGES = { agents: "Agents", hires: "Hires", messages: "Messages", machines: "Machines", people: "People", connections: "Connections", credentials: "Credentials", activity: "Activity", mods: "Mods", "org-settings": "Settings", billing: "Billing", "api-keys": "API Keys", settings: "Personal Settings" };

// The Messages page lives in chat.js, which fills these in: render runs when the org is redrawn, page
// when the page on screen changes, and reset when the session ends.
const chatHooks = { render() {}, page() {}, reset() {} };

// The Hires page lives in hires.js, which fills these in the same way.
const hireHooks = { preload() {}, render() {}, reset() {} };

// The Billing page lives in billing.js: page runs when the page on screen changes, and reset when the
// session ends.
const billingHooks = { page() {}, reset() {} };

// The API Keys page lives in keys.js, which fills these in the same way.
const apiKeyHooks = { page() {}, reset() {} };

// Whose messages a machine's agents take, as its daemon chose.
const ACCEPTS = { org: "Anyone in the Org", mine: "Its Owner's Machines", none: "Nobody" };

const open = new Map(); // open agent ID → its messages row, kept across refreshes
let me = null; // who is looking: a person or a machine's session, their orgs, and how people sign in
let org = ""; // the org on screen
let state = null;

// ———— Telemetry: on a server that turned it on, the screen in view and the page's own script errors
// go to this server alone, which keeps only what it allows. No other site is reached. ————

const telemetry = (kind) => !!(me && me.telemetry && me.telemetry[kind]);
const sendTelemetry = (body) => fetch("/api/telemetry", {
  method: "POST",
  headers: { "X-Context-Drop": "web", "Content-Type": "application/json" },
  body: JSON.stringify(body),
  credentials: "same-origin",
  keepalive: true,
}).catch(() => {});

let viewSent = "";
function trackView(view) {
  const on = org + "/" + view;
  if (!telemetry("views") || !(me.user || me.machine) || on === viewSent) return;
  if (navigator.globalPrivacyControl || navigator.doNotTrack === "1") return;
  viewSent = on;
  sendTelemetry({ view, org });
}

// errorFrames are the calls of a stack in this page's own scripts: a function, a file, and a line.
function errorFrames(stack) {
  const out = [];
  for (const line of String(stack || "").split("\n")) {
    const m = /^\s*at (?:(.+?) \()?(.+?):(\d+):(\d+)\)?$/.exec(line) || /^(.*?)@(.+?):(\d+):(\d+)$/.exec(line);
    if (!m) continue;
    let url;
    try { url = new URL(m[2]); } catch { continue; }
    if (url.origin !== location.origin) continue;
    out.push({ function: (m[1] || "").replace(/^async /, ""), file: url.pathname.slice(1), line: +m[3], col: +m[4] });
    if (out.length === 30) break;
  }
  return out;
}

let errorsSent = 0;
function reportError(err) {
  // An error the server answered with, or a dropped connection, is not a fault in the page.
  if (!(err instanceof Error) || err.status || /fetch|network|load failed/i.test(err.message)) return;
  if (!telemetry("errors") || !(me.user || me.machine) || errorsSent >= 5) return;
  errorsSent++;
  sendTelemetry({ error: { type: err.name, message: String(err.message).slice(0, 300), frames: errorFrames(err.stack) } });
}
addEventListener("error", (e) => reportError(e.error));
addEventListener("unhandledrejection", (e) => reportError(e.reason));

// On a tailnet the connection is the sign-in: there is no session, and machines join by their device.
// With grants_only, the tailnet's policy alone says who is in which org.
const onTailnet = () => !!(me && me.tailnet);
const grantsOnly = () => !!(me && me.grants_only);
const POLICY = "the tailnet policy";

// inOrg names the org on a person's calls; a machine's session is for one org already.
const inOrg = (path) => (me.user ? path + (path.includes("?") ? "&" : "?") + "org=" + encodeURIComponent(org) : path);
const dashboard = (id) => "/?org=" + encodeURIComponent(id);

// ———— Screens ————

// solo shows one of the one-off screens: sign in, create, join, approve, or a message.
function solo(id) {
  endLoading();
  show("app", false);
  show("solo", true);
  for (const v of ["signin", "create", "join", "device", "approve", "machine-access-review", "message"]) show(v, v === id);
  show("solo-error", false);
  trackView(id);
  show("solo-who", !!(me && me.user) && id !== "signin");
  if (me && me.user) $("solo-name").textContent = me.user.email + (onTailnet() ? " through Tailscale" : "");
  show("solo-signout", !onTailnet());
  $("solo-signout").previousElementSibling.hidden = onTailnet();
}

// page is the app's page the address names. What follows a slash is the page's own: a conversation.
function page() {
  const p = location.hash.slice(1).split("/")[0];
  if (!Object.hasOwn(PAGES, p)) return "agents";
  if (!state) return p;
  if ((p === "people" || p === "settings" || p === "api-keys") && !me.user) return "agents";
  // Org settings change what only owners may; everyone else has no such page.
  if (p === "org-settings" && state.role !== "owner") return "agents";
  if (p === "billing" && !state.billing) return "agents";
  if (p === "mods" && !me.user) return "agents";
  if ((p === "hires" || p === "credentials") && !state.keeps_agents) return "agents";
  return p;
}

function showPage() {
  const p = page();
  if (state) trackView(p);
  for (const id of Object.keys(PAGES)) show("v-" + id, id === p);
  for (const a of document.querySelectorAll(".nav-item[data-view]")) {
    if (a.getAttribute("data-view") === p) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  if (state) document.title = PAGES[p] + " · " + state.org + " · context-drop";
  if (p === "activity" && state) loadActivity();
  if (p === "mods" && state) loadMods();
  // Messages fills the window and scrolls inside itself.
  $("content").classList.toggle("fill", p === "messages");
  if (state) chatHooks.page(p === "messages");
  if (state) billingHooks.page(p === "billing");
  if (state) apiKeyHooks.page(p === "api-keys");
}

function fail(message) {
  const id = $("app").hidden ? "solo-error" : "error";
  $(id).textContent = message;
  show(id, true);
}

// sync makes nodes the children of parent without detaching the ones already in place: an open
// agent's messages keep their scroll position and any selected text across a refresh.
function sync(parent, nodes) {
  const keep = new Set(nodes);
  let cur = parent.firstChild;
  const drop = () => {
    const gone = cur;
    cur = cur.nextSibling;
    gone.remove();
  };
  for (const n of nodes) {
    while (cur && !keep.has(cur)) drop();
    if (n === cur) cur = cur.nextSibling;
    else parent.insertBefore(n, cur);
  }
  while (cur) drop();
}

// ———— Copying ————

// copyText copies text, then marks node's control copied for two seconds; each control keeps its own timer.
const copyTimers = new WeakMap();
async function copyText(text, node, done, fallback) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    // No clipboard over plain HTTP: select the text so the person can copy it.
    if (fallback) fallback();
    return getSelection().selectAllChildren(node);
  }
  clearTimeout(copyTimers.get(node));
  done(true);
  $("copy-status").textContent = "Copied to clipboard";
  copyTimers.set(node, setTimeout(() => {
    done(false);
    $("copy-status").textContent = "";
  }, 2000));
}

// copyRow is a command or link in a box that copies it when clicked, under a label if it has one. A
// long one wraps at a space or after a slash, never inside a word or a host name, unless one piece
// is wider than the box; a command starts with a $ prompt.
function copyRow(text, label) {
  const pieces = text.split(/( )/).flatMap((w) => (w === " " ? [w] : w.split(/(?<=\/)(?!\/)/).map((p) => el("span", { class: "piece" }, p))));
  const body = el("span", { class: "text" }, pieces);
  const mark = icon("copy");
  const command = /^(cdrop|curl) /.test(text);
  const box = el("button", { type: "button", class: "command", title: "Copy", "aria-label": "Copy " + (command ? "the command " : "") + text, onclick: () => copyText(text, body, (on) => {
    box.classList.toggle("copied", on);
    mark.firstChild.setAttribute("href", on ? "#i-check" : "#i-copy");
  }) }, command ? el("span", { class: "prompt", "aria-hidden": "true" }, "$") : null, body, mark);
  return el("div", { class: "copy" }, label ? el("div", { class: "label" }, label) : null, box);
}

// step is a numbered instruction over the command it needs.
const step = (n, text, command) => el("div", { class: "step" },
  el("div", { class: "step-head" }, el("span", { class: "step-n", "aria-hidden": "true" }, String(n)), el("span", {}, text)),
  copyRow(command));

const note = (text) => el("p", { class: "note" }, text);

// ———— The org ————

const agentMachine = (a) => a.machine || a.id.split("/")[0];
// A hire runs on a machine of the server's own, agent-NAME. It has a page of its own under
// Hires, so the Agents page, which is the machines people added, leaves it out. hireOf
// is that agent's name, or "" for an agent on someone's machine.
const hireOf = (id) => (id.startsWith("agent-") ? id.split("/")[0].slice("agent-".length) : "");
const machineAgents = () => state.agents.filter((a) => !hireOf(a.id));
const agentHarness = (kind) => KINDS[kind] || kind;
const agentStatus = (a) => STATUSES[a.status] ? a.status : "unknown";
// An agent's person is whoever started it: the server knows who, for an agent started from another
// machine (with its subagents); any other was started on its machine, by the machine's owner.
const machineOwner = (name) => {
  const m = state.machines.find((m) => m.name === name);
  return m && m.added_by_id ? { id: m.added_by_id, name: m.added_by } : null;
};
const startedBy = (id) => (state.started_by || {})[id];
// An agent started with `cdrop start` is its starter's, or nobody's when the start names nobody, as the
// server has it (owners in people.go); any other is its machine's owner's.
const agentPerson = (a) => {
  const start = startedBy(a.id) || (a.root && startedBy(a.root));
  return start ? start.person || "" : (machineOwner(agentMachine(a)) || {}).id;
};
// startedFrom is the agent (an org ID) or the machine (a bare name) that started this one with
// `cdrop start`, and startedHere the agents this one started on other machines.
const startedFrom = (a) => (startedBy(a.id) || {}).from || "";
const startedHere = (a) => Object.keys(state.started_by || {}).filter((id) => state.started_by[id].from === a.id);
const personNamed = (id) => {
  const p = state.people.find((p) => p.id === id);
  if (p) return p;
  const m = state.machines.find((m) => m.added_by_id === id);
  return { id, name: m ? m.added_by : id };
};
const agentFilters = {
  "agents-machine": [agentMachine, (name) => name],
  "agents-person": [agentPerson, (id) => personNamed(id).name],
  "agents-harness": [(a) => a.kind, agentHarness],
  "agents-status": [agentStatus, (key) => STATUSES[key]],
};
// Each person in the people filter's list shows their photo; "All people" a blank of the same size.
const filterLeads = {
  "agents-person": (option) => option.value ? personAvatar(personNamed(option.value), "sm") : el("span", { class: "avatar sm blank", "aria-hidden": "true" }, icon("users")),
};

function agentMatches() {
  const query = $("agents-search").value.trim().toLowerCase();
  const words = query ? query.split(/\s+/) : [];
  const filters = Object.entries(agentFilters).map(([id, [key]]) => [$(id).value, key]);
  return (a) => {
    if (!filters.every(([value, key]) => !value || key(a) === value)) return false;
    if (!words.length) return true;
    const text = [a.id, agentMachine(a), agentPerson(a) && personNamed(agentPerson(a)).name, a.kind, agentHarness(a.kind), STATUSES[agentStatus(a)],
      a.cwd, shortPath(a.cwd), a.name, a.agent_type].join(" ").toLowerCase();
    return words.every((word) => text.includes(word));
  };
}

function updateAgentFilters(agents) {
  for (const [id, [key, label]] of Object.entries(agentFilters)) {
    const select = $(id);
    const value = select.value;
    const values = new Set(agents.map(key).filter(Boolean));
    // A disappearing result shouldn't silently clear the person's filter.
    if (value) values.add(value);
    const options = new Map([...select.options].map((option) => [option.value, option]));
    const sorted = [...values].sort((a, b) => label(a).localeCompare(label(b)));
    sync(select, [options.get(""), ...sorted.map((key) => options.get(key) || el("option", { value: key }, label(key)))]);
    if (select.value !== value) select.value = value;
    // With nobody to choose, the people filter stays out of the way.
    if (id === "agents-person") select.closest(".agent-filter").hidden = !values.size;
  }
}

function clearAgentFilters() {
  for (const id of ["agents-search", ...Object.keys(agentFilters)]) $(id).value = "";
}

function bindAgentFilters() {
  for (const id of Object.keys(agentFilters)) pageSelect($(id), { search: true, lead: filterLeads[id] });
  $("agents-search").addEventListener("input", () => renderAgents(false));
  for (const id of Object.keys(agentFilters)) $(id).addEventListener("change", () => renderAgents(false));
  $("agents-clear").addEventListener("click", () => {
    clearAgentFilters();
    renderAgents(false);
    if (!$("agents-filters").hidden) $("agents-search").focus();
    else $("v-agents").querySelector(".add-machine").focus();
  });
}

const agentToggle = (id) => [...$("agents-panel").querySelectorAll("[data-agent]")].find((b) => b.dataset.agent === id);

// copyCell is a piece of a row's text that a press copies; a border on hover says so. Dragging to
// select part of it is not a press.
// copied is the cell whose text is on the clipboard, by its key (which agent, which column), so the row
// being drawn again keeps its mark. Each copy that succeeds takes the mark, as its text is the clipboard's
// now, and one timer takes it off two seconds after the last; a failed copy changes nothing.
const copied = { key: "", timer: 0 };
const paintCopied = () => {
  for (const c of document.querySelectorAll(".copy-cell")) c.classList.toggle("copied", !!copied.key && c.dataset.copy === copied.key);
};
function copyCell(key, text, shown, cls) {
  const cell = el("span", { class: "copy-cell" + (cls ? " " + cls : "") + (copied.key === key ? " copied" : ""), "data-copy": key, title: "Copy", onclick: (e) => {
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
  } }, shown === undefined ? text : shown);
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

// agentRow is an agent's row. A subagent's has an elbow where a main agent's has the chevron: it hangs from
// the agent that started it, above.
function agentRow(a, depth) {
  const isOpen = open.has(a.id);
  const toggle = el("button", { type: "button", class: "icon-btn sm agent-toggle", "data-agent": a.id, "aria-expanded": String(isOpen), "aria-label": "Messages from " + a.id + (depth ? ", a subagent" : ""),
    onclick: (e) => { e.stopPropagation(); toggleAgent(a.id); } }, icon(depth ? "elbow" : "chevron"));
  if (isOpen) toggle.setAttribute("aria-controls", open.get(a.id).id);
  // The machine is named once, in its group's heading; a row shows only what the agent is.
  const harness = el("span", { class: "agent-harness", "aria-hidden": "true" }, agentLogo(a.kind));
  const name = a.agent_type || a.name || "";
  const cells = {
    id: copyCell(a.id + " id", a.id, shownID(a), "id"),
    folder: a.cwd ? copyCell(a.id + " folder", a.cwd, shortPath(a.cwd)) : null,
    name: name ? copyCell(a.id + " name", name) : null,
  };
  return el("tr", {
    class: "agent" + (depth ? " sub" : "") + (isOpen ? " open" : ""),
    // Dragging to select an ID is not a click on the row.
    onclick: (e) => {
      const sel = getSelection();
      if (sel.isCollapsed || !e.currentTarget.contains(sel.anchorNode)) toggleAgent(a.id);
    },
  },
    el("td", { title: agentHarness(a.kind) + " · " + a.id }, el("div", { class: "agent-id" }, toggle, harness, el("span", { class: "sr-only" }, agentHarness(a.kind)), cells.id, fromMark(a))),
    el("td", {}, status(a.status)),
    el("td", { class: "muted agent-active" }, ago(when(a.last_active))),
    ownerCell(a),
    el("td", { class: "path", title: a.cwd }, cells.folder || shortPath(a.cwd)),
    el("td", { class: "agent-name", title: a.name || "" }, cells.name),
  );
}

// shownID is an agent's ID with its machine apart, which a phone leaves out: the group's heading names it.
function shownID(a) {
  const prefix = a.machine + "/";
  if (!a.machine || !a.id.startsWith(prefix)) return a.id;
  return [el("span", { class: "id-machine" }, prefix), a.id.slice(prefix.length)];
}

// agentBrief heads an open agent's messages on a phone, where the row has room for little: its whole ID
// with a button to copy it, and its folder.
function agentBrief(id) {
  const a = state.agents.find((x) => x.id === id);
  const shown = el("span", { class: "id" }, id);
  const copy = el("button", { type: "button", class: "btn outline sm", onclick: (e) => {
    e.stopPropagation();
    copyText(id, shown, (on) => { copy.textContent = on ? "Copied" : "Copy ID"; });
  } }, "Copy ID");
  return el("div", { class: "agent-brief" },
    el("div", { class: "agent-brief-text" }, shown, a?.cwd ? el("span", { class: "path" }, shortPath(a.cwd)) : null), copy);
}

// fromMark marks an agent started from another machine; its details say from where.
function fromMark(a) {
  const from = startedFrom(a);
  if (!from) return null;
  const text = "Started from " + from;
  return el("span", { class: "agent-from", title: text }, icon("to"), el("span", { class: "sr-only" }, text));
}

// ownerCell shows who started the agent (agentPerson): their photo, or their initials, named on hover.
function ownerCell(a) {
  const id = agentPerson(a);
  if (!id) return el("td", { class: "agent-owner muted" }, "–");
  const p = personNamed(id);
  const from = startedFrom(a);
  const title = p.name + (from ? " · started from " + from : "");
  return el("td", { class: "agent-owner", title }, personAvatar(p, "sm"), el("span", { class: "sr-only" }, title));
}

// lineage says, above an open agent's messages, what started it from another machine and what it
// started on others, each agent a link to its row.
function lineage(a) {
  const lines = [];
  const from = startedFrom(a);
  if (from) {
    const who = personNamed(agentPerson(a)).name;
    lines.push(from.includes("/")
      ? ["Started from ", agentLink(from), " for " + who]
      : ["Started by " + who + " from ", el("span", { class: "id" }, from)]);
  }
  for (const id of startedHere(a)) lines.push(["Started ", agentLink(id)]);
  if (!lines.length) return null;
  return el("div", { class: "agent-lineage" }, ...lines.map((parts) => el("div", { class: "lineage-line" }, icon("to"), el("span", {}, ...parts))));
}

// withLineage keeps an open agent's lineage up to date as it is drawn: what it started, which of those
// agents still run, and who started it can all change while it stays open. It is replaced only when what
// it shows differs, so a link being focused or hovered is not swapped out on every refresh.
function withLineage(row, a) {
  const now = lineage(a);
  const html = now ? now.outerHTML : "";
  if (row.lineage === html) return row;
  row.lineage = html;
  const details = row.querySelector(".agent-details");
  details.querySelector(".agent-lineage")?.remove();
  if (now) details.querySelector(".entries").before(now);
  return row;
}

// agentLink names an agent and, while it runs, opens it (showAgent).
function agentLink(id) {
  if (!state.agents.some((a) => a.id === id)) return el("span", { class: "id muted", title: "No longer running" }, id);
  return el("button", { type: "button", class: "id lineage-link", onclick: (e) => { e.stopPropagation(); showAgent(id); } }, id);
}

// withParents adds the agents that started any of these, so a subagent never shows without its parent.
function withParents(list) {
  const byId = new Map(machineAgents().map((a) => [a.id, a]));
  const ids = new Set(list.map((a) => a.id));
  const out = [...list];
  for (let a of list) {
    while (a.role !== "main" && a.parent && byId.has(a.parent) && !ids.has(a.parent)) {
      a = byId.get(a.parent);
      ids.add(a.id);
      out.push(a);
    }
  }
  return out;
}

// listedAgents are the agents the Agents page has rows for. A subagent shows while it is recent; finished
// ones would bury the sessions people care about.
function listedAgents() {
  const now = Date.now();
  return withParents(machineAgents().filter((a) => a.role === "main" || open.has(a.id) || now - when(a.last_active) < 3600e3));
}

const plural = (n, noun) => n + " " + noun + (n === 1 ? "" : "s");

// tally says how many agents rows hold and how many of them are working. Subagents count, as they do in
// the tiles and the server's trend, so the machines' headings add up to the tiles above them.
function tally(rows) {
  const working = rows.filter((a) => a.status === "working").length;
  return plural(rows.length, "agent") + (working ? " · " + working + " working" : "");
}

// agentTree orders one machine's agents with each subagent right under the agent that started it, as
// [agent, depth] pairs. Siblings go working first, then by when they last did something; an agent counts
// as working, and as recent, while anything under it is.
function agentTree(rows) {
  const ids = new Set(rows.map((a) => a.id));
  const kids = new Map();
  const roots = [];
  for (const a of rows) {
    if (a.role === "main" || !a.parent || a.parent === a.id || !ids.has(a.parent)) roots.push(a);
    else kids.set(a.parent, [...(kids.get(a.parent) || []), a]);
  }
  const busy = new Map();
  const latest = new Map();
  const measure = (a) => {
    if (busy.has(a.id)) return;
    busy.set(a.id, a.status === "working");
    latest.set(a.id, when(a.last_active) || 0);
    for (const k of kids.get(a.id) || []) {
      measure(k);
      if (busy.get(k.id)) busy.set(a.id, true);
      latest.set(a.id, Math.max(latest.get(a.id), latest.get(k.id)));
    }
  };
  rows.forEach(measure);
  const order = (list) => list.sort((a, b) => busy.get(b.id) - busy.get(a.id) || latest.get(b.id) - latest.get(a.id) || a.id.localeCompare(b.id));
  const out = [];
  const placed = new Set();
  const walk = (a, depth) => {
    if (placed.has(a.id)) return;
    placed.add(a.id);
    out.push([a, depth]);
    for (const k of order(kids.get(a.id) || [])) walk(k, depth + 1);
  };
  for (const a of order(roots)) walk(a, 0);
  for (const a of rows) walk(a, 0); // only agents whose parents start each other, which can't happen
  return out;
}

// ———— The Agents page's layout ————

// Each person arranges the Agents page for themselves, kept in this browser for each org: the order of
// machines and of the groups of machines they make, which ones are pinned to the top, and which are
// folded to their heading. A machine the layout doesn't place yet keeps the order the page first showed
// it in, so nothing moves while the page is open; one that appears later joins at the end.
// An item is "m:<machine>" or "g:<group ID>".
const layout = { org: null, order: [], pinned: [], folded: [], groups: {} };
let firstSeen = []; // machines in the order this page first showed them
let drawn = { top: [], groups: {} }; // what the page shows now, in order: for moving with the keyboard
const drawnNodes = new Map(); // each item's card or group on the page, kept while it is shown, folded or not

function loadLayout() {
  if (layout.org === org) return;
  let saved = null;
  try { saved = JSON.parse(localStorage.getItem("cd-agents:" + org)); } catch {}
  const strings = (v) => (Array.isArray(v) ? v.filter((s) => typeof s === "string") : []);
  const groups = {};
  for (const [id, g] of Object.entries((saved && saved.groups) || {})) {
    if (g && typeof g.name === "string") groups[id] = { name: g.name, machines: strings(g.machines) };
  }
  Object.assign(layout, { org, order: strings(saved && saved.order), pinned: strings(saved && saved.pinned), folded: strings(saved && saved.folded), groups });
  firstSeen = [];
}

function saveLayout() {
  const { order, pinned, folded, groups } = layout;
  try { localStorage.setItem("cd-agents:" + org, JSON.stringify({ order, pinned, folded, groups })); } catch {}
  renderAgents(false);
}

const groupOf = (name) => Object.keys(layout.groups).find((id) => layout.groups[id].machines.includes(name)) || "";
const isPinned = (key) => layout.pinned.includes(key);
const isFolded = (key) => layout.folded.includes(key);
const itemName = (key) => (key.startsWith("g:") ? layout.groups[key.slice(2)].name : key.slice(2));

// topLevel is every item at the top of the page, in order: pinned ones first, each part in the order
// the person left it, then machines the layout doesn't place yet in the order the page first showed them.
function topLevel() {
  const keys = new Set();
  for (const k of layout.order) if (k.startsWith("g:") ? layout.groups[k.slice(2)] : !groupOf(k.slice(2))) keys.add(k);
  for (const id of Object.keys(layout.groups)) keys.add("g:" + id);
  for (const name of firstSeen) if (!groupOf(name)) keys.add("m:" + name);
  return [...keys].filter(isPinned).concat([...keys].filter((k) => !isPinned(k)));
}

// tidy writes the order down as the page shows it and drops what no longer exists: a group left empty.
function tidy() {
  for (const [id, g] of Object.entries(layout.groups)) if (!g.machines.length) delete layout.groups[id];
  const gone = (k) => k.startsWith("g:") && !layout.groups[k.slice(2)];
  layout.pinned = layout.pinned.filter((k) => !gone(k));
  layout.folded = layout.folded.filter((k) => !gone(k));
  layout.order = topLevel();
}

// place moves an item to the top level, before another item or last, or a machine into a group, before
// one of its machines or last. Pinned items stay first, so one dropped among the others joins their end.
function place(key, to) {
  layout.order = topLevel().filter((k) => k !== key);
  const name = key.slice(2);
  if (key.startsWith("m:")) for (const g of Object.values(layout.groups)) g.machines = g.machines.filter((m) => m !== name);
  if (to.group) {
    // A machine in a group goes where its group goes.
    layout.pinned = layout.pinned.filter((k) => k !== key);
    const list = layout.groups[to.group].machines;
    const at = to.before ? list.indexOf(to.before) : -1;
    list.splice(at < 0 ? list.length : at, 0, name);
  } else {
    const at = to.before ? layout.order.indexOf(to.before) : -1;
    layout.order.splice(at < 0 ? layout.order.length : at, 0, key);
  }
  tidy();
  saveLayout();
}

function setPinned(key, on) {
  layout.order = topLevel();
  layout.pinned = layout.pinned.filter((k) => k !== key).concat(on ? [key] : []);
  tidy();
  saveLayout();
}

// toggleFolded folds an item to its heading or opens it again, the rest of the page gliding with it:
// folding, what is under the heading slides away before it goes; opening, it slides into view. Only
// the part on screen glides: an item running past the bottom of the window starts closing where it
// is seen, so its labels fade as its edge moves, and opens only as far as the window shows.
const folding = new WeakSet(); // items sliding shut
function toggleFolded(key) {
  const node = drawnNodes.get(key);
  const shut = !isFolded(key);
  const apply = () => {
    layout.folded = shut ? layout.folded.concat(key) : layout.folded.filter((k) => k !== key);
    saveLayout();
  };
  if (!node || !node.isConnected || calm.matches) return apply();
  if (folding.has(node)) return;
  const glide = (from, to) => node.animate([{ height: from + "px", overflow: "hidden" }, { height: to + "px", overflow: "hidden" }], { duration: 200, easing: "ease-out" });
  const was = node.offsetHeight;
  const seen = Math.max(0, innerHeight - node.getBoundingClientRect().top);
  // The heading stays where it was clicked: the browser neither shifts the page to keep an element
  // below in place, nor pulls it down when the page gets shorter than where it is scrolled to.
  const root = document.documentElement;
  root.style.overflowAnchor = "none";
  const settle = () => { root.style.overflowAnchor = ""; };
  if (!shut) {
    apply();
    glide(was, Math.max(was, Math.min(node.offsetHeight, seen))).finished.catch(() => {}).then(() => { fitScroll(); settle(); });
    return;
  }
  const head = node.querySelector("thead, .machine-group-head");
  const closed = head.offsetHeight + node.offsetHeight - node.clientHeight;
  folding.add(node);
  node.classList.add("closing");
  holdScroll(was - closed);
  glide(Math.max(closed, Math.min(was, seen)), closed).finished.catch(() => {}).then(() => {
    folding.delete(node);
    node.classList.remove("closing");
    apply();
    fitScroll();
    settle();
  });
}

// newGroup puts a machine in a group of its own, where the machine was. It is pinned if the machine was.
// newGroup asks for a name and makes a group of the machine key, where it is. With partner, another
// machine at the top level, the group goes where the partner is and holds the two of them.
function newGroup(key, partner) {
  askGroupName("New Group", "", (name) => {
    const id = Date.now().toString(36) + Math.random().toString(36).slice(2, 6);
    const was = key.startsWith("m:") && groupOf(key.slice(2));
    const spot = partner || (was ? "g:" + was : key);
    layout.order = topLevel();
    layout.groups[id] = { name, machines: [] };
    layout.order.splice(layout.order.indexOf(spot), 0, "g:" + id);
    if (isPinned(spot)) layout.pinned.push("g:" + id);
    if (partner) place(partner, { group: id });
    place(key, { group: id });
  });
}

function renameGroup(id) {
  askGroupName("Rename Group", layout.groups[id].name, (name) => {
    layout.groups[id].name = name;
    saveLayout();
  });
}

// ungroup puts a group's machines back at the top level, where the group was.
function ungroup(id) {
  const key = "g:" + id;
  layout.order = topLevel();
  const machines = layout.groups[id].machines.map((m) => "m:" + m);
  layout.order.splice(layout.order.indexOf(key), 1, ...machines);
  if (isPinned(key)) layout.pinned.push(...machines);
  delete layout.groups[id];
  tidy();
  saveLayout();
}

function askGroupName(title, value, done) {
  const input = el("input", { class: "input", id: "group-name", maxlength: "48", autocomplete: "off", spellcheck: "false", required: "" });
  input.value = value;
  const form = el("form", { class: "form dialog-form", onsubmit: (e) => {
    e.preventDefault();
    const name = input.value.trim();
    if (!name) return;
    $("dialog").close();
    done(name);
  } },
  el("label", { class: "field left" }, el("span", {}, "Name"), input),
  el("div", { class: "actions" },
    el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"),
    el("button", { type: "submit", class: "btn primary" }, value ? "Save" : "Create Group")));
  openDialog(title, "", form);
  input.focus();
  input.select();
}

// itemActions are what a top-level item's menu offers: pinning, and for a group its name and breaking
// it up, for a machine the group to put it in. A machine inside a group has no menu: it is dragged.
function itemActions(key) {
  const pin = isPinned(key) ? { icon: "pin-off", label: "Unpin", run: () => setPinned(key, false) } : { icon: "pin", label: "Pin to Top", run: () => setPinned(key, true) };
  if (key.startsWith("g:")) {
    const group = key.slice(2);
    return [pin, { icon: "pencil", label: "Rename Group", run: () => renameGroup(group) }, null, { icon: "folder-out", label: "Ungroup", run: () => ungroup(group) }];
  }
  // With groups to choose from, one item opens the list of them; with none, there is only a new one to make.
  const groups = Object.entries(layout.groups);
  const fresh = { icon: "folder-plus", label: "New Group…", run: () => newGroup(key) };
  if (!groups.length) return [pin, fresh];
  return [pin, { icon: "folder", label: "Move to", run: (button) => itemMenu(button, key,
    [...groups.map(([id, g]) => ({ icon: "folder", label: g.name, run: () => place(key, { group: id }) })), null, fresh],
    "Move " + itemName(key) + " to", "Move to") }];
}

// itemMenu opens an item's actions from its button, in the top layer so the card's edges don't clip it.
let itemMenuOpen = null;
function itemMenu(button, key, actions, label, heading) {
  const was = itemMenuOpen && itemMenuOpen.button;
  if (itemMenuOpen) itemMenuOpen.close();
  if (was === button) return;
  const list = el("div", { class: "float-list item-menu", popover: "manual", role: "menu", "aria-label": label || "Arrange " + itemName(key) });
  const close = () => {
    float.hide();
    list.remove();
    button.setAttribute("aria-expanded", "false");
    itemMenuOpen = null;
  };
  if (heading) list.append(el("div", { class: "menu-label" }, heading));
  for (const item of actions || itemActions(key)) {
    if (!item) {
      if (list.lastChild && list.lastChild.className !== "menu-sep") list.append(el("div", { class: "menu-sep", role: "separator" }));
      continue;
    }
    list.append(el("button", { type: "button", class: "menu-item", role: "menuitem", tabindex: "-1", onclick: () => {
      close();
      button.focus();
      item.run(button);
    } }, icon(item.icon), el("span", {}, item.label)));
  }
  if (list.lastChild && list.lastChild.className === "menu-sep") list.lastChild.remove();
  const items = () => [...list.querySelectorAll(".menu-item")];
  list.addEventListener("keydown", (e) => {
    const all = items();
    const at = all.indexOf(document.activeElement);
    if (e.key === "Escape" || e.key === "Tab") {
      e.preventDefault();
      close();
      button.focus();
    } else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      all[(at + (e.key === "ArrowDown" ? 1 : -1) + all.length) % all.length].focus();
    } else if (e.key === "Home" || e.key === "End") {
      e.preventDefault();
      all[e.key === "Home" ? 0 : all.length - 1].focus();
    }
  });
  document.body.append(list);
  const float = floating(list, button, close, true);
  button.setAttribute("aria-expanded", "true");
  float.show();
  items()[0]?.focus();
  itemMenuOpen = { button, close };
}

// ———— Dragging machines and groups into place ————

// An item is picked up by its heading and follows the pointer, up and down only. Only what is under its
// own heading folds away, so the heading stays under the pointer. The others slide out of its way as it passes; a machine can go
// into a group too, or onto a folded group's heading. Esc puts it back where it was.
let dragging = null;
let dropped = false; // a press that ended a drag is not a click on the heading
const calm = matchMedia("(prefers-reduced-motion: reduce)");

// slide makes a change to the page's items, then lets each glide from where it was to where it is now.
function slide(change, held) {
  const panel = $("agents-panel");
  const items = [...panel.querySelectorAll(".agent-card, .machine-group")].filter((n) => !held || !held.contains(n));
  const was = new Map(items.map((n) => [n, n.getBoundingClientRect()]));
  for (const n of items) for (const a of n.getAnimations()) a.cancel();
  change();
  if (calm.matches) return;
  const moved = new Map(items.map((n) => [n, was.get(n).top - n.getBoundingClientRect().top]));
  for (const n of items) {
    // A card inside a group moves with it; only what it moves besides that is its own.
    const outer = n.parentElement.closest(".machine-group");
    const dy = moved.get(n) - (moved.get(outer) || 0);
    if (Math.abs(dy) > 0.5) n.animate([{ transform: `translateY(${dy}px)` }, { transform: "none" }], { duration: 150, easing: "ease-out" });
    // A group making room for a machine, or closing up after one, grows or shrinks to its new size.
    const from = was.get(n).height, to = n.offsetHeight;
    if (n.classList.contains("machine-group") && Math.abs(from - to) > 0.5) {
      n.animate([{ height: from + "px" }, { height: to + "px" }], { duration: 150, easing: "ease-out" });
    }
  }
}

// Holding a machine hides its agents, and dropping one into a folded group hides it, so the page
// can get shorter than where it is scrolled to, and the browser would pull everything down to fit.
// holdScroll keeps room under the list first; fitScroll trims that room to what the scroll
// position still needs, and lets it go as the page scrolls back up.
let reserve = 0;
function holdScroll(extra) {
  reserve += extra;
  $("agents-panel").style.paddingBottom = reserve + "px";
}
function fitScroll() {
  const natural = document.documentElement.scrollHeight - reserve;
  reserve = scrollY > 0 ? Math.max(0, Math.ceil(scrollY + innerHeight - natural)) : 0;
  $("agents-panel").style.paddingBottom = reserve ? reserve + "px" : "";
  if (reserve) addEventListener("scroll", fitScroll, { passive: true });
  else removeEventListener("scroll", fitScroll);
}

function draggable(node, handle) {
  handle.addEventListener("pointerdown", (e) => {
    if (e.button !== 0 || e.pointerType === "touch" || e.target.closest("button") || dragging) return;
    const start = e.clientY;
    const wait = (m) => {
      if (Math.abs(m.clientY - start) < 4) return;
      stop();
      lift(node, m);
    };
    const stop = () => {
      removeEventListener("pointermove", wait);
      removeEventListener("pointerup", stop);
    };
    addEventListener("pointermove", wait);
    addEventListener("pointerup", stop);
  });
}

function lift(node, e) {
  if (itemMenuOpen) itemMenuOpen.close();
  getSelection().removeAllRanges();
  const top = node.getBoundingClientRect().top;
  dragging = { key: node.dataset.key, node, grab: e.clientY - top, y: e.clientY, home: [node.parentNode, node.nextSibling], into: null, over: null, pair: null, frame: 0 };
  holdScroll(node.offsetHeight);
  slide(() => node.classList.add("held"), node);
  fitScroll();
  // While a group grows to take the item, the place it left is already gone: keep that much spare.
  holdScroll(node.offsetHeight + 16);
  document.documentElement.classList.add("holding");
  addEventListener("pointermove", dragMove);
  addEventListener("pointerup", dragEnd);
  addEventListener("pointercancel", dragCancel);
  addEventListener("keydown", dragKey, true);
  dragging.frame = requestAnimationFrame(follow);
}

const dragMove = (e) => { dragging.y = e.clientY; };
const dragEnd = () => drop(false);
const dragCancel = () => drop(true);
function dragKey(e) {
  if (e.key !== "Escape") return;
  e.preventDefault();
  e.stopPropagation();
  drop(true);
}

// follow runs every frame while an item is held: it scrolls near the window's edges, moves the item
// to the place under the pointer, and keeps it under the pointer.
function follow() {
  const d = dragging;
  const edge = 56;
  let by = d.y < edge ? d.y - edge : d.y > innerHeight - edge ? d.y - innerHeight + edge : 0;
  // Scrolling down stops at the end of the list, not in the room kept under it.
  if (by > 0) by = Math.min(by / 3, document.documentElement.scrollHeight - reserve - innerHeight - scrollY);
  else by /= 3;
  if (by > 0 || by < 0) scrollBy(0, by);
  retarget(d);
  d.node.style.transform = "";
  d.node.style.transform = `translateY(${d.y - d.grab - d.node.getBoundingClientRect().top}px)`;
  d.frame = requestAnimationFrame(follow);
}

const nextItem = (node) => {
  let n = node.nextElementSibling;
  while (n && !n.dataset.key) n = n.nextElementSibling;
  return n;
};

// settled is where a node will sit once what is sliding has stopped: its box less the slide it, or the
// group it is in, is part-way through. Measured mid-slide, a neighbour moving out of the way would come
// back under the held item, and the two would trade places every frame.
function settled(n) {
  const panel = $("agents-panel");
  const r = n.getBoundingClientRect();
  let dy = 0;
  for (let p = n; p && p !== panel; p = p.parentElement) {
    const t = getComputedStyle(p).transform;
    if (t && t !== "none") dy += new DOMMatrixReadOnly(t).m42;
  }
  return { top: r.top - dy, bottom: r.bottom - dy, height: r.height };
}

// A machine held this long over the middle of another pairs up with it: let go, and the two make a
// group. The middle is PAIR_BAND either side of the other machine's centre, open or folded.
const PAIR_DWELL = 500;
const PAIR_BAND = 16;

// groupBottom is where a group's box will end: under the last machine in it. Its own edge can be
// sliding as it grows to take the held machine, and measured from that, a machine near the bottom
// would fall out of the group and back in every frame.
function groupBottom(g) {
  const body = g.querySelector(".machine-group-body");
  const kids = g.classList.contains("folded") ? [] : [...body.children].filter((n) => n.dataset.key);
  if (!kids.length) return settled(g).bottom;
  return Math.max(...kids.map((n) => settled(n).bottom)) + parseFloat(getComputedStyle(body).paddingBottom) + 1;
}

// retarget moves the held item to the place it is over: past each item once its centre passes that
// item's middle. Its heading says which group, if any, a machine goes in.
function retarget(d) {
  const panel = $("agents-panel");
  const top = d.y - d.grab;
  const head = top + 20;
  const center = top + d.node.offsetHeight / 2;
  const mid = (n) => {
    const r = settled(n);
    return r.top + r.height / 2;
  };
  let parent = panel;
  let into = null;
  // A machine whose heading is over a group goes inside it, with some room to spare: anywhere on a
  // folded group, or a little past its edges, takes it.
  let over = null;
  if (d.key.startsWith("m:")) {
    const slack = 14;
    for (const g of panel.querySelectorAll(".machine-group")) {
      const r = settled(g);
      const shut = g.classList.contains("folded");
      if (head < r.top + (shut ? -slack : slack) || head > groupBottom(g) + slack) continue;
      over = g;
      if (shut) into = g;
      else parent = g.querySelector(".machine-group-body");
      break;
    }
  }
  if (d.over !== over) {
    if (d.over) d.over.classList.remove("drop-into");
    if (over) over.classList.add("drop-into");
    d.over = over;
  }
  d.into = into;
  // Over the middle of another top-level machine, nothing moves; held there a moment, the machine
  // under it lights up, and letting go makes a group of the two.
  let partner = null;
  if (!into && parent === panel && d.key.startsWith("m:")) {
    partner = [...panel.children].find((n) => {
      if (n === d.node || !(n.dataset.key || "").startsWith("m:")) return false;
      const r = settled(n);
      return Math.abs(center - (r.top + r.height / 2)) <= Math.min(PAIR_BAND, r.height / 4);
    }) || null;
  }
  if ((d.pair && d.pair.node) !== partner) {
    if (d.pair) {
      clearTimeout(d.pair.timer);
      d.pair.node.classList.remove("drop-into");
      d.node.classList.remove("drop-into");
    }
    d.pair = null;
    if (partner) {
      const pair = { node: partner, ready: false };
      pair.timer = setTimeout(() => {
        pair.ready = true;
        partner.classList.add("drop-into");
        d.node.classList.add("drop-into");
      }, PAIR_DWELL);
      d.pair = pair;
    }
  }
  // A machine brought out of a group over another goes beside it, after it, so the one it is over stays
  // put; let go before they pair, it stays there. Beside a pinned one, that is after the last pinned.
  if (partner && d.node.parentNode !== panel) {
    let next = partner.nextSibling;
    if (isPinned(partner.dataset.key) && !isPinned(d.key)) {
      next = [...panel.children].find((n) => n !== d.node && n.dataset.key && !isPinned(n.dataset.key)) || null;
    }
    moveHeld(d, panel, next);
  }
  if (into || partner) return;
  // The held item goes before the first one whose middle is below its own. Next to a machine it could
  // pair with, that is only once it is past the middle band.
  const kids = [...parent.children].filter((n) => n.dataset.key && n !== d.node);
  let at = kids.findIndex((n) => center < mid(n));
  if (at < 0) at = kids.length;
  // Pinned items stay first: a pinned one moves among the pinned, any other after them.
  if (parent === panel) {
    const pinned = kids.filter((n) => isPinned(n.dataset.key)).length;
    at = isPinned(d.key) ? Math.min(at, pinned) : Math.max(at, pinned);
  }
  const next = kids[at] || null;
  if (d.node.parentNode === parent && nextItem(d.node) === next) return;
  moveHeld(d, parent, next);
}

// moveHeld puts the held item in parent before next, the rest sliding round it. Going into a group or out
// of one, it takes its new width and inset gradually.
function moveHeld(d, parent, next) {
  const was = d.node.getBoundingClientRect();
  slide(() => parent.insertBefore(d.node, next), d.node);
  const now = d.node.getBoundingClientRect();
  if (!calm.matches && Math.abs(was.width - now.width) > 0.5) {
    d.node.animate([{ marginLeft: was.left - now.left + "px", width: was.width + "px" }, { marginLeft: "0px", width: now.width + "px" }], { duration: 150, easing: "ease-out" });
  }
}

// drop lets go of the held item where it is, or with cancel back where it came from.
function drop(cancel) {
  const d = dragging;
  cancelAnimationFrame(d.frame);
  removeEventListener("pointermove", dragMove);
  removeEventListener("pointerup", dragEnd);
  removeEventListener("pointercancel", dragCancel);
  removeEventListener("keydown", dragKey, true);
  if (cancel) {
    const [parent, next] = d.home;
    slide(() => parent.insertBefore(d.node, next && next.parentNode === parent ? next : null), d.node);
  }
  const seen = d.node.getBoundingClientRect().top;
  d.node.style.transform = "";
  d.node.classList.remove("held");
  if (d.over) d.over.classList.remove("drop-into");
  const pair = d.pair && d.pair.ready && !cancel ? d.pair.node.dataset.key : null;
  if (d.pair) {
    clearTimeout(d.pair.timer);
    d.pair.node.classList.remove("drop-into");
    d.node.classList.remove("drop-into");
  }
  document.documentElement.classList.remove("holding");
  dragging = null;
  dropped = true;
  setTimeout(() => { dropped = false; });
  const parent = d.node.parentNode;
  const next = nextItem(d.node);
  holdScroll(d.node.offsetHeight + 16);
  if (cancel) renderAgents(false);
  else if (pair) {
    // It goes back while the group is named; the group takes both once it has a name.
    renderAgents(false);
    newGroup(d.key, pair);
  } else if (d.into) place(d.key, { group: d.into.dataset.key.slice(2) });
  else if (parent.classList.contains("machine-group-body")) place(d.key, { group: parent.parentNode.dataset.key.slice(2), before: next ? next.dataset.key.slice(2) : null });
  else place(d.key, { before: next ? next.dataset.key : null });
  fitScroll();
  // The item glides from where it was let go into its place.
  if (!d.node.isConnected) return;
  const left = d.node.getBoundingClientRect().top - seen;
  if (Math.abs(left) > 0.5 && !calm.matches) d.node.animate([{ transform: `translateY(${-left}px)` }, { transform: "none" }], { duration: 150, easing: "ease-out" });
}

// ———— Drawing the Agents page ————

// headingFold sets an item's fold button: folding hides its agents, or its machines, under the heading.
// While a search or filter is on, nothing is folded: what it found shows.
function headingFold(button, key, folded, filtered) {
  button.hidden = filtered;
  button.setAttribute("aria-expanded", String(!folded));
  button.setAttribute("aria-label", (folded ? "Expand " : "Collapse ") + itemName(key));
}

// itemTools are the buttons at the end of an item's heading: the pin, shown while it is pinned, which
// unpins it, and the menu to pin, move, and group it. A press anywhere on the heading folds the item;
// the fold button shows nothing and is the keyboard's way to do the same.
function itemTools(key) {
  return el("span", { class: "item-tools" },
    el("button", { type: "button", class: "icon-btn sm pin-btn", hidden: "", onclick: () => setPinned(key, false) }, icon("pin")),
    el("button", { type: "button", class: "sr-only fold", onclick: () => toggleFolded(key) }),
    el("button", { type: "button", class: "icon-btn sm item-more", "aria-haspopup": "menu", "aria-expanded": "false",
      onclick: (e) => itemMenu(e.currentTarget, key) }, icon("more")));
}

function setTools(node, key) {
  const pin = node.querySelector(".pin-btn");
  pin.hidden = !isPinned(key);
  pin.setAttribute("aria-label", "Unpin " + itemName(key));
  pin.title = "Unpin";
  node.querySelector(".item-more").setAttribute("aria-label", "Arrange " + itemName(key));
}

// foldOnClick folds an item from a click anywhere on its heading, but not from one that ended a drag
// or selected text, or while a search shows everything.
function foldOnClick(head, fold, key) {
  head.addEventListener("click", (e) => {
    if (!e.target.closest("button") && !fold.hidden && !dropped && getSelection().isCollapsed) toggleFolded(key);
  });
}

function machineCard(card, name, rows, machine, filtered) {
  const key = "m:" + name;
  if (!card) {
    card = el("div", { class: "agent-card", "data-machine": name, "data-key": key }, $("agents-table-template").content.cloneNode(true));
    const head = card.querySelector("thead");
    card.querySelector(".agent-group-head").append(itemTools(key));
    foldOnClick(head, card.querySelector(".fold"), key);
    draggable(card, head);
  }
  const face = card.querySelector(".agent-group-avatar");
  const faceKey = JSON.stringify([machine && machine.photo, machine && machine.photo_source]);
  if (face.dataset.key !== faceKey) {
    face.dataset.key = faceKey;
    face.replaceChildren((machine && window.machineAvatar?.(machine, "agent-group-photo")) || icon("monitor", "icon agent-group-photo"));
  }
  const folded = !filtered && isFolded(key);
  card.classList.toggle("folded", folded);
  headingFold(card.querySelector(".fold"), key, folded, filtered);
  setTools(card, key);
  card.querySelector(".agent-group-name").textContent = name;
  card.querySelector(".agent-group-detail").textContent = tally(rows);
  card.querySelector("table").setAttribute("aria-label", "Agents on " + name);
  const body = card.querySelector("tbody");
  body.hidden = folded;
  sync(body, folded ? [] : agentTree(rows).flatMap(([a, depth]) => [agentRow(a, depth), ...(open.has(a.id) ? [withLineage(open.get(a.id), a)] : [])]));
  return card;
}

function groupSection(section, id, n, cards, rows, folded, filtered) {
  const key = "g:" + id;
  if (!section) {
    const head = el("div", { class: "machine-group-head" }, el("span", { class: "machine-group-icon" }, icon("layers")),
      el("span", { class: "machine-group-name" }), el("span", { class: "machine-group-detail" }), itemTools(key));
    foldOnClick(head, head.querySelector(".fold"), key);
    section = el("section", { class: "machine-group", "data-key": key }, head, el("div", { class: "machine-group-body" }));
    draggable(section, head);
  }
  const g = layout.groups[id];
  section.classList.toggle("folded", folded);
  section.setAttribute("aria-label", g.name);
  headingFold(section.querySelector(".fold"), key, folded, filtered);
  setTools(section, key);
  section.querySelector(".machine-group-name").textContent = g.name;
  section.querySelector(".machine-group-detail").textContent = plural(n, "machine") + " · " + tally(rows);
  const body = section.querySelector(".machine-group-body");
  body.hidden = folded;
  sync(body, folded ? [] : cards);
  return section;
}

function renderAgents(loadTranscripts = true) {
  if (dragging) return; // the page is drawn again when the item is let go
  const focused = document.activeElement?.dataset.agent;
  const eligible = listedAgents();
  const ids = new Set(eligible.map((a) => a.id));
  for (const id of open.keys()) if (!ids.has(id)) open.delete(id);
  updateAgentFilters(eligible);
  const matched = eligible.filter(agentMatches());
  const shown = withParents(matched);
  const filtered = !!$("agents-search").value.trim() || Object.keys(agentFilters).some((id) => $(id).value);
  show("agents-filters", eligible.length > 0 || filtered);
  // The count shows only while a search or filter hides some agents; each group names its own.
  show("agents-summary", filtered);
  show("agents-clear", filtered);
  const count = matched.length + " of " + plural(eligible.length, "agent");
  if ($("agents-count").textContent !== count) $("agents-count").textContent = count;
  show("agents-panel", shown.length > 0);
  show("agents-empty", shown.length === 0);
  if (!shown.length) {
    if (filtered) fillEmpty("agents-empty", "filtered", el("h3", {}, "No matching agents"), el("p", {}, "Try a different search or clear the filters."));
    else renderAgentsEmpty();
  }

  const byMachine = new Map();
  const working = (a) => Number(a.status === "working");
  for (const a of eligible) {
    const name = agentMachine(a);
    if (!byMachine.has(name)) byMachine.set(name, { name, rows: [], working: 0, latest: 0 });
    const m = byMachine.get(name);
    m.working += working(a);
    m.latest = Math.max(m.latest, when(a.last_active) || 0);
  }
  for (const a of shown) byMachine.get(agentMachine(a)).rows.push(a);
  // Machines first seen now go after the rest, the busiest and most recent first; after that they stay put.
  loadLayout();
  const fresh = [...byMachine.values()].filter((m) => !firstSeen.includes(m.name));
  fresh.sort((a, b) => Number(b.working > 0) - Number(a.working > 0) || b.latest - a.latest || a.name.localeCompare(b.name));
  firstSeen.push(...fresh.map((m) => m.name));

  const panel = $("agents-panel");
  const machines = new Map(state.machines.map((machine) => [machine.name, machine]));
  const card = (name) => {
    const node = machineCard(drawnNodes.get("m:" + name), name, byMachine.get(name).rows, machines.get(name), filtered);
    drawnNodes.set("m:" + name, node);
    return node;
  };
  const has = (name) => byMachine.get(name)?.rows.length > 0;
  drawn = { top: [], groups: {} };
  const nodes = [];
  for (const key of topLevel()) {
    if (key.startsWith("m:")) {
      if (!has(key.slice(2))) continue;
      drawn.top.push(key);
      nodes.push(card(key.slice(2)));
      continue;
    }
    const id = key.slice(2);
    const inside = layout.groups[id].machines.filter(has);
    if (!inside.length) continue;
    drawn.top.push(key);
    drawn.groups[id] = inside;
    const rows = inside.flatMap((name) => byMachine.get(name).rows);
    const folded = !filtered && isFolded(key);
    const node = groupSection(drawnNodes.get(key), id, inside.length, folded ? [] : inside.map(card), rows, folded, filtered);
    drawnNodes.set(key, node);
    nodes.push(node);
  }
  // Cards and groups that left the page are made again if they come back.
  const kept = new Set([...drawn.top, ...Object.values(drawn.groups).flat().map((name) => "m:" + name)]);
  for (const key of drawnNodes.keys()) if (!kept.has(key)) drawnNodes.delete(key);
  sync(panel, nodes);
  if (focused) {
    const again = agentToggle(focused) || ($("agents-filters").hidden ? $("v-agents").querySelector(".add-machine") : $("agents-search"));
    // Without scrolling: the reader may have moved on down the page.
    again.focus({ preventScroll: true });
  }
  if (loadTranscripts) for (const a of shown) if (open.has(a.id)) loadMessages(a.id);
}

// fillEmpty keeps an empty state in place across refreshes while it says the same thing, so a copy
// button's "Copied" and a selection in its command survive.
function fillEmpty(id, key, ...nodes) {
  const box = $(id);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  box.replaceChildren(...nodes);
}

// askAgentRow is what to paste into a coding agent on the new machine, which then does the rest.
const askAgentRow = () => el("div", { class: "copies" }, copyRow(state.agent_prompt, "Ask your agent, or run the steps below"));

// joinSteps are what a new machine runs. A person's machines ask for approval; a machine's session
// hands out an invite instead.
function joinSteps() {
  if (me.user) {
    return [askAgentRow(), el("ol", { class: "steps-list copies" },
      el("li", {}, step(1, "Install cdrop", state.install_command)),
      el("li", {}, step(2, onTailnet() ? "Join from a device on your tailnet" : "Join, then approve it in your browser", state.join_command)))];
  }
  return [addMachineButton()];
}

function noMachines(id) {
  fillEmpty(id, "none",
    el("h3", {}, "No Machines Yet"),
    el("p", {}, me.user
      ? "Run these on a machine to add it."
      : "Invite a machine to start."),
    ...joinSteps());
}

function renderAgentsEmpty() {
  if (!state.machines.length) return noMachines("agents-empty");
  if (!state.machines.some((m) => m.online)) {
    return fillEmpty("agents-empty", "offline",
      el("h3", {}, "No Machines Online"),
      el("p", {}, "Check the daemon on the machine:"),
      el("div", { class: "copies" }, copyRow("cdrop daemon status")));
  }
  fillEmpty("agents-empty", "idle",
    el("h3", {}, "No Agents Running"),
    el("p", {}, "Start one in a shared folder."),
    agentChips());
}

// showAgent opens the Agents page on one agent's transcript: it unfolds the agent's machine and group if
// they are folded, brings its row into view, and flashes the row once so the eye finds it.
function showAgent(id) {
  const agent = state.agents.find((a) => a.id === id);
  if (!agent) return;
  // A hire's transcript is on its own page.
  if (hireOf(id)) return void (location.hash = "#hires/" + encodeURIComponent(hireOf(id)));
  if (!agentMatches()(agent)) clearAgentFilters();
  const name = agentMachine(agent);
  const shut = ["m:" + name, groupOf(name) && "g:" + groupOf(name)].filter((k) => k && isFolded(k));
  if (shut.length) layout.folded = layout.folded.filter((k) => !shut.includes(k));
  if (!open.has(id)) toggleAgent(id);
  if (shut.length) saveLayout();
  else renderAgents();
  location.hash = "#agents";
  requestAnimationFrame(() => {
    const toggle = agentToggle(id);
    const line = toggle?.closest("tr");
    if (!line) return;
    line.scrollIntoView({ block: "center", behavior: calm.matches ? "auto" : "smooth" });
    line.classList.remove("flash");
    void line.offsetWidth; // so the flash runs again on a second click
    line.classList.add("flash");
    toggle.focus({ preventScroll: true });
  });
}

// toggleAgent opens an agent's latest messages under its row, or closes them; they slide open and shut.
function toggleAgent(id) {
  const row = open.get(id);
  if (row) {
    if (row.closing) return;
    const box = row.querySelector(".agent-details");
    const done = () => {
      if (open.get(id) !== row) return;
      open.delete(id);
      renderAgents();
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
  open.set(id, fresh);
  renderAgents();
  if (fresh.isConnected && !calm.matches) {
    const box = fresh.querySelector(".agent-details");
    entriesGlide(box, 0, box.offsetHeight);
  }
}

// entriesGlide slides an agent's details from one height to another. A table row can't be animated
// itself; the box in it can. Lower than its padding, the padding shrinks with it, so at 0 nothing shows.
function entriesGlide(box, from, to) {
  for (const a of box.getAnimations()) a.cancel();
  const style = getComputedStyle(box);
  const top = parseFloat(style.paddingTop), bottom = parseFloat(style.paddingBottom);
  const frame = (h) => {
    const k = top + bottom ? Math.min(1, h / (top + bottom)) : 1;
    return { height: h + "px", paddingTop: top * k + "px", paddingBottom: bottom * k + "px", overflow: "hidden" };
  };
  return box.animate([frame(from), frame(to)], { duration: 180, easing: "ease-out" });
}

async function loadMessages(id) {
  const row = open.get(id);
  let entries = [];
  let note = "";
  try {
    entries = (await api("POST", inOrg("read"), { id, last: 20 })).entries || [];
    if (!entries.length) note = "No messages yet.";
  } catch (e) {
    note = "Can't read it right now: " + e.message;
  }
  const seen = JSON.stringify([entries, note]);
  if (open.get(id) !== row || row.seen === seen) return;
  const details = row.querySelector(".agent-details");
  const box = row.querySelector(".entries");
  // Stay on the newest message unless the reader scrolled up.
  const follow = row.seen === undefined || box.scrollHeight - box.scrollTop - box.clientHeight < 24;
  row.seen = seen;
  const was = details.getBoundingClientRect().height; // where it is now, opening or not
  box.replaceChildren(...(note ? [el("p", { class: "muted" }, note)] : transcript(entries)));
  // From "Loading…" to the messages, the details grow to them from wherever they are rather than jumping.
  if (!row.closing && !calm.matches && row.isConnected) {
    for (const a of details.getAnimations()) a.cancel();
    if (Math.abs(details.offsetHeight - was) > 1) entriesGlide(details, was, details.offsetHeight);
  }
  if (follow) box.scrollTop = box.scrollHeight;
}

// transcript draws an agent's entries as `cdrop read` prints them: each message in full, and each
// run of tool calls as one block of its last few calls, a line each. The server sends only those few and
// counts the rest in the first one's `earlier`.
function transcript(entries) {
  const nodes = [];
  for (let i = 0; i < entries.length; ) {
    let j = i;
    while (j < entries.length && entries[j].type === "tool") j++;
    if (j > i) {
      nodes.push(toolRun(entries.slice(i, j)));
      i = j;
    } else nodes.push(entry(entries[i++]));
  }
  return nodes;
}

function entry(e) {
  const label = { user: "Prompt", assistant: "Agent", compacted: "Compacted", recap: "Recap", error: "Error" }[e.type] || e.type;
  const text = e.type === "compacted" ? "The conversation was compacted; what came before was summarized." : e.text || "";
  const kind = e.type === "error" ? " error" : e.type === "user" ? " user" : "";
  return el("div", { class: "entry" + kind }, el("div", { class: "entry-meta" }, [label, e.from, stamp(e.time)].filter(Boolean).join(" · ")), el("div", { class: "entry-body" }, text));
}

function toolRun(tools) {
  const earlier = tools[0].earlier || 0;
  const total = tools.length + earlier;
  const lines = tools.map((t) => {
    const what = (t.name || "") + (t.input ? ": " + t.input : "");
    const result = t.failed ? "✗ " + (t.result || "failed") : t.result ? "→ " + t.result : "";
    const clock = t.time ? new Date(t.time).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) : "";
    // The result gets its own line, so a long command never hides what came back.
    return el("div", { class: "tool-line", title: [what, result].filter(Boolean).join("\n") },
      el("span", { class: "tool-time" }, clock),
      el("span", { class: "tool-text" }, what),
      result && el("span", { class: t.failed ? "tool-text tool-result failed" : "tool-text tool-result" }, result));
  });
  return el("div", { class: "entry tool" },
    el("div", { class: "entry-meta" }, [total === 1 ? "1 tool call" : total + " tool calls", stamp(tools[0].since || tools[0].time)].filter(Boolean).join(" · ")),
    el("div", { class: "entry-body" }, earlier ? el("div", { class: "tool-more" }, "… " + earlier + " earlier") : null, lines));
}

function stamp(time) {
  return time ? new Date(time).toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }) : "";
}

// ———— Trend graphs ————
// Each count on the Agents page has a small graph of its last day beside it: a point every half hour,
// the last sample in it from those the server keeps every five minutes, ending at the count now. A half
// hour with no sample leaves a gap.

const TREND_STEP = 30 * 60e3;
const TREND_POINTS = 48; // a day
const SPARK = { w: 120, h: 36, pad: 3 };

function trendHours(key, current, now) {
  const samples = state.trend || [];
  const out = [];
  let i = 0;
  // Points fall on the clock's half hours (6:00, 6:30), the last of them just before now.
  const last = Math.floor(now / TREND_STEP) * TREND_STEP;
  for (let k = TREND_POINTS - 2; k >= 0; k--) {
    const end = last - k * TREND_STEP;
    let v = null;
    while (i < samples.length && samples[i].at <= end) {
      if (samples[i].at > end - TREND_STEP) v = samples[i][key];
      i++;
    }
    out.push({ at: end, v });
  }
  out.push({ at: now, v: current, now: true });
  return out;
}

const svgEl = (tag, attrs) => {
  const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, v] of Object.entries(attrs || {})) node.setAttribute(k, v);
  return node;
};

function drawTrend(id, points, noun) {
  const tile = $(id).closest(".tile");
  let box = tile.querySelector(".spark");
  if (!box) {
    box = el("div", { class: "spark" });
    box.append(svgEl("svg", { width: SPARK.w, height: SPARK.h, viewBox: `0 0 ${SPARK.w} ${SPARK.h}`, role: "img" }), el("div", { class: "spark-tip", hidden: "" }));
    box.addEventListener("pointermove", (e) => sparkHover(box, e));
    box.addEventListener("pointerleave", () => sparkHover(box, null));
    tile.append(box);
  }
  box.points = points;
  box.noun = noun;
  const known = points.filter((p) => p.v !== null);
  box.hidden = known.length < 3; // the count now and at least two half hours before it
  if (box.hidden) return;
  const { w, h, pad } = SPARK;
  const values = known.map((p) => p.v);
  const top = Math.max(1, ...values);
  const x = (i) => pad + (i * (w - 2 * pad)) / (points.length - 1);
  const y = (v) => h - pad - (v / top) * (h - 2 * pad);
  box.place = (i) => [x(i), y(points[i].v)];
  let d = "", pen = false;
  points.forEach((p, i) => {
    if (p.v === null) { pen = false; return; }
    d += (pen ? "L" : "M") + x(i).toFixed(1) + " " + y(p.v).toFixed(1);
    pen = true;
  });
  const svg = box.querySelector("svg");
  const [nx, ny] = box.place(points.length - 1);
  svg.replaceChildren(
    svgEl("line", { class: "spark-base", x1: pad, x2: w - pad, y1: h - pad, y2: h - pad }),
    svgEl("line", { class: "spark-hair", x1: 0, x2: 0, y1: 0, y2: h, visibility: "hidden" }),
    svgEl("path", { class: "spark-gap", d }),
    svgEl("path", { class: "spark-line", d }),
    svgEl("circle", { class: "spark-now", cx: nx, cy: ny, r: 2.5 }),
    svgEl("circle", { class: "spark-at", r: 2.5, visibility: "hidden" }));
  svg.setAttribute("aria-label", `${noun[0].toUpperCase() + noun.slice(1)} over the last day: from ${Math.min(...values)} to ${Math.max(...values)}, ${points.at(-1).v} now`);
  if (box.at !== undefined) sparkShow(box, box.at);
}

function sparkHover(box, e) {
  if (!e) {
    box.at = undefined;
    box.querySelector(".spark-tip").hidden = true;
    for (const n of box.querySelectorAll(".spark-hair, .spark-at")) n.setAttribute("visibility", "hidden");
    return;
  }
  const { w, pad } = SPARK;
  const n = box.points.length;
  const px = e.clientX - box.getBoundingClientRect().left;
  // The nearest hour with a sample, so the pointer never lands on a gap.
  let best = -1;
  box.points.forEach((p, i) => {
    if (p.v === null) return;
    const dx = Math.abs(pad + (i * (w - 2 * pad)) / (n - 1) - px);
    if (best < 0 || dx < Math.abs(pad + (best * (w - 2 * pad)) / (n - 1) - px)) best = i;
  });
  if (best >= 0) sparkShow(box, best);
}

function sparkShow(box, i) {
  const p = box.points[i];
  if (!p || p.v === null) return sparkHover(box, null);
  box.at = i;
  const [x, y] = box.place(i);
  const hair = box.querySelector(".spark-hair"), dot = box.querySelector(".spark-at");
  hair.setAttribute("x1", x); hair.setAttribute("x2", x); hair.setAttribute("visibility", "visible");
  dot.setAttribute("cx", x); dot.setAttribute("cy", y); dot.setAttribute("visibility", p.now ? "hidden" : "visible");
  const tip = box.querySelector(".spark-tip");
  const when = p.now ? "Now" : new Date(p.at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  tip.textContent = when + " · " + p.v + " " + box.noun;
  tip.style.left = x + "px";
  tip.hidden = false;
}

function renderTiles() {
  const listed = listedAgents();
  const having = (s) => listed.filter((a) => a.status === s);
  const working = having("working").length;
  const blocked = having("blocked").length;
  // subagents says how many of a tile's agents are subagents, when some are.
  const subagents = (list) => {
    const n = list.filter((a) => a.role !== "main").length;
    return n ? plural(n, "subagent") + " · " : "";
  };
  const tile = (id, value, ...detail) => {
    $(id).textContent = String(value);
    $(id + "-d").replaceChildren(...detail);
  };
  const online = state.machines.filter((m) => m.online).length;
  tile("t-agents", listed.length, subagents(listed) + having("idle").length + " idle");
  tile("t-working", working, subagents(having("working")), el("span", { class: blocked ? "warn" : "" }, blocked + " blocked"));
  tile("t-machines", online, "of " + state.machines.length);
  const now = Date.now();
  drawTrend("t-agents", trendHours("agents", listed.length, now), "agents");
  drawTrend("t-working", trendHours("working", working, now), "working");
  drawTrend("t-machines", trendHours("online", online, now), "online");
  $("n-agents").textContent = listed.length || "";
  $("n-machines").textContent = state.machines.length || "";
  $("n-people").textContent = me.user ? state.people.length : "";
}

function renderMachines() {
  const none = state.machines.length === 0;
  show("machines-panel", !none);
  show("machines-empty", none);
  if (none) noMachines("machines-empty");
  // Who added a machine is a person, or else the machine whose invite it joined with.
  const addedBy = (m) => m.added_by || m.added_by_machine;
  const anyAddedBy = !!me.user || state.machines.some(addedBy);
  show("th-added-by", anyAddedBy);
  // The server says which machines this session may remove: an owner any, a member the ones they added,
  // and a machine's session the ones that take messages from the whole org or share its owner.
  const anyRemovable = state.machines.some((m) => m.removable);
  show("th-machine-actions", anyRemovable);
  // Rebuilt only when they change, so a refresh doesn't take a button out from under the pointer or
  // the keyboard, or load the machines' photos again.
  const drawn = JSON.stringify([state.org, state.machine, me.user && me.user.id, state.machines.map(({ last_seen, ...m }) => m)]);
  if ($("machines-rows").dataset.key === drawn) return renderInvites("machine-invites", "machine-invite-rows", (i) => i.kind !== "person");
  $("machines-rows").dataset.key = drawn;
  $("machines-rows").replaceChildren(...state.machines.map((m) =>
    el("tr", {},
      el("td", { class: "name-cell" }, el("span", { class: "machine-cell" }, machinePhotoButton(m), m.name), m.name === state.machine ? el("span", { class: "chip" }, "This Session") : null,
        m.node && m.node !== m.name ? el("span", { class: "chip", title: "Bound to the tailnet device " + m.node }, m.node) : null),
      el("td", {}, status(m.online ? "online" : "offline")),
      el("td", { class: "num wide" }, String(m.agents)),
      m.accept ? el("td", { class: "muted" }, ACCEPTS[m.accept] || m.accept)
        : el("td", { class: "faint", title: "Its daemon hasn't said. One from before this choice takes messages from anyone in the org." }, "–"),
      el("td", { class: "muted wide" }, day(m.joined_at)),
      anyAddedBy ? el("td", { class: "muted wide" }, addedBy(m) || "–") : null,
      anyRemovable ? el("td", { class: "num" }, m.removable
        ? el("button", { type: "button", class: "btn outline sm", onclick: () => confirmRemoveMachine(m) }, "Remove") : null) : null,
    )));
  renderInvites("machine-invites", "machine-invite-rows", (i) => i.kind !== "person");
}

// renderInvites lists, for an owner, the invites of one kind nobody has used, each with a way to revoke it.
function renderInvites(section, rows, kind) {
  const list = (state.invites || []).filter(kind);
  show(section, list.length > 0);
  $(rows).replaceChildren(...list.map((i) =>
    el("tr", {},
      el("td", {}, i.by),
      el("td", { class: "muted" }, dayTime(i.expires)),
      el("td", { class: "num" }, el("button", { type: "button", class: "btn outline sm", onclick: (e) => revokeInvite(i, e.currentTarget) }, "Revoke")),
    )));
}

async function revokeInvite(invite, button) {
  await working(button, async () => {
    try {
      await api("DELETE", inOrg("invites/" + encodeURIComponent(invite.id)));
    } catch (e) {
      fail("Couldn't revoke the invite: " + e.message);
    }
  });
  refresh();
}

let peopleDrawn = ""; // the people rows on screen, as the state they were drawn from
let factsDrawn = ""; // and the reach and agents shown in them
function renderPeople() {
  show("nav-people", !!me.user);
  show("nav-mods", !!me.user);
  show("nav-api-keys", !!me.user);
  if (!me.user) return;
  show("invite-people", !grantsOnly());
  // The rows are rebuilt only when the people change, so a refresh doesn't take a button or an open role
  // select out from under a pointer or the keyboard. Where a person is reached and their agents change
  // more often, and are filled in place.
  const drawn = JSON.stringify([state.org, state.role, me.user.id, state.people]);
  if (drawn !== peopleDrawn) {
    peopleDrawn = drawn;
    factsDrawn = "";
    $("people-rows").replaceChildren(...state.people.map((p) =>
      el("tr", {},
        el("td", {}, el("div", { class: "person-cell" },
          personAvatar(p),
          el("div", { class: "person-text" },
            el("div", { class: "person-line" }, el("span", { class: "clip", title: p.name }, p.name), p.id === me.user.id ? el("span", { class: "chip" }, "You") : null),
            el("div", { class: "person-email clip", title: p.email }, p.email)))),
        el("td", { class: "person-reach" }),
        el("td", { class: "person-agents" }),
        roleCell(p),
        el("td", { class: "num acts" }, personID(p), personAction(p)),
      )));
  }
  const facts = JSON.stringify([state.reach, state.people.map((p) => personAgents(p).length)]);
  if (facts !== factsDrawn) {
    factsDrawn = facts;
    // A single provider can label the column instead of repeating its name on every row.
    const providers = new Set(Object.values(state.reach || {}).flat().map((r) => r.title || r.via));
    const provider = providers.size === 1 ? [...providers][0] : "";
    $("people-reach").textContent = provider || "Contact";
    const rows = $("people-rows").rows;
    state.people.forEach((p, i) => {
      rows[i].querySelector(".person-reach").replaceChildren(personReach(p, provider));
      rows[i].querySelector(".person-agents").replaceChildren(personAgentLink(p));
    });
  }
  renderInvites("person-invites", "person-invite-rows", (i) => i.kind === "person");
  show("delete-org", state.role === "owner");
}

// A person's agents on the org's machines, as the Agents page lists them under its people filter.
const personAgents = (p) => listedAgents().filter((a) => agentPerson(a) === p.id);

// Keep the ID available for manual selection if clipboard access is denied.
function personID(p) {
  const text = el("code", {}, p.id);
  const mark = icon("copy");
  return el("button", { type: "button", class: "icon-btn", "data-tip": "Copy ID", "aria-label": "Copy ID for " + p.name,
    onclick: () => copyText(p.id, text, (on) => mark.firstChild.setAttribute("href", on ? "#i-check" : "#i-copy"),
      () => openDialog("Copy ID for " + p.name, "", text)),
  }, mark);
}

// Someone reached more than one way picks the way that goes first, and an owner picks it for anyone.
function personReach(p, provider) {
  const reach = (state.reach || {})[p.id] || [];
  if (!reach.length) return el("span", { class: "faint" }, "—");
  if (provider && reach.length === 1) {
    const target = reach[0].handle || reach[0].target;
    return el("div", { class: "clip", title: target }, el("span", { class: "person-provider" }, provider + " "), target);
  }
  const ways = reach.map((r) => (r.title || r.via) + " " + (r.handle || r.target));
  if (reach.length === 1 || (p.id !== me.user.id && state.role !== "owner")) {
    return el("div", { class: "clip", title: ways.join(", ") }, ways.join(", "));
  }
  const pick = el("select", { "aria-label": p.id === me.user.id ? "Reach You First By" : "Reach " + p.name + " First By", onchange: () => preferWay(p, pick) },
    reach.map((r, i) => el("option", { value: r.via }, ways[i])));
  const box = el("div", { class: "select sm person-way" }, pick, icon("down"));
  pageSelect(pick);
  return box;
}

function personAgentLink(p) {
  const n = personAgents(p).length;
  if (!n) return el("span", { class: "faint" }, "0 Agents");
  return el("button", { type: "button", class: "link-btn", onclick: () => {
    clearAgentFilters();
    location.hash = "#agents";
    $("agents-person").value = p.id;
    $("agents-person").dispatchEvent(new Event("change"));
  } }, plural(n, "Agent"));
}

// preferWay makes the way pick shows the one a message to p goes first.
async function preferWay(p, pick) {
  const via = pick.value;
  try {
    await api("POST", inOrg("people/" + encodeURIComponent(p.id) + "/prefer"), { via });
  } catch (e) {
    pick.value = ((state.reach || {})[p.id] || [])[0]?.via || "";
    return fail("Couldn't change how " + (p.id === me.user.id ? "you are" : p.name + " is") + " reached: " + e.message);
  }
  refresh();
}

// roleCell is a person's role. An owner changes it right there, after saying yes; the only owner
// stays an owner, so theirs is just text.
function roleCell(p) {
  if (p.managed) {
    return el("td", { class: "faint", title: "Their place in " + state.org + " comes from the tailnet policy. Change it there." }, "Set by Tailnet Policy");
  }
  const owners = state.people.filter((x) => x.role === "owner").length;
  if (state.role !== "owner" || (p.role === "owner" && owners === 1)) return el("td", { class: "muted" }, p.role === "owner" ? "Owner" : "Member");
  const pick = el("select", { "aria-label": p.id === me.user.id ? "Your Role" : "Role of " + p.name, onchange: () => {
    const role = pick.value;
    pick.value = p.role; // it shows the new role once the change is made
    confirmRole(p, role);
  } }, el("option", { value: "owner" }, "Owner"), el("option", { value: "member" }, "Member"));
  pick.value = p.role;
  const box = el("div", { class: "select sm" }, pick, icon("down"));
  pageSelect(pick);
  return el("td", {}, box);
}

// personAction is the way out of the org on a person's row, as an icon that says what it does on
// hover: anyone leaves, and an owner removes members.
function personAction(p) {
  if (p.managed) return null; // the tailnet policy decides
  const act = (name, tip, label, fn) => el("button", { type: "button", class: "icon-btn danger", "data-tip": tip, "aria-label": label, onclick: fn }, icon(name));
  if (p.id === me.user.id) {
    return act("logout", "Leave", "Leave " + state.org, () => confirmLeave(state.people.filter((x) => x.role === "owner").length));
  }
  if (state.role === "owner" && p.role !== "owner") return act("remove", "Remove", "Remove " + p.name, () => confirmRemove(p));
  return null;
}

// ———— Activity ————

// The log's first page reloads with the rest of the org, until the reader asks for older events.
let activity = { events: [], next: "", older: false };

async function loadActivity(before) {
  if (!before && activity.older) return;
  if (!$("activity-rows").dataset.key) loadingTable("activity");
  let page;
  try {
    const after = before ? (me.user ? "&" : "?") + "before=" + encodeURIComponent(before) : "";
    page = await api("GET", inOrg("activity") + after);
  } catch (e) {
    if (!$("activity-rows").dataset.key) show("activity-panel", false);
    if (!$("v-activity").hidden) fail("Couldn't load the activity: " + e.message);
    return;
  }
  activity = before
    ? { events: activity.events.concat(page.events), next: page.next, older: true }
    : { events: page.events, next: page.next, older: false };
  renderActivity();
}

function renderActivity() {
  const none = activity.events.length === 0;
  show("activity-panel", !none);
  show("activity-empty", none);
  show("activity-more-wrap", !!activity.next);
  const key = JSON.stringify(activity.events.map((e) => e.id));
  if ($("activity-rows").dataset.key === key) return;
  $("activity-rows").dataset.key = key;
  $("activity-rows").replaceChildren(...activity.events.map((e) =>
    el("tr", {},
      el("td", { title: new Date(e.at).toLocaleString() }, dayTime(e.at)),
      el("td", {}, el("div", { class: "event" }, ...describe(e))),
      el("td", { class: "wide" }, e.ip || "–"),
    )));
}

$("activity-more").addEventListener("click", (e) => working(e.currentTarget, () => loadActivity(activity.next)));

// ———— Mods ————

// The org's mods, for anyone in it; #mods/NAME is one mod's page, with what changed in each deploy.
let modList = null;
let modPage = null; // the mod on screen, with every source it has run

function routeParts() {
  return location.hash.slice(1).split("/").slice(1).map(part => {
    try { return decodeURIComponent(part); } catch { return part; }
  });
}
const openMod = () => routeParts()[0] || "";

let modLoads = 0; // only the latest load is drawn: an older answer must not put an old source back
let modEditing = ""; // the mod whose editor is open; a refresh leaves its page alone

async function loadMods() {
  const name = openMod(), load = ++modLoads;
  renderMods();
  try {
    const res = await api("GET", inOrg(name ? "mods/" + encodeURIComponent(name) : "mods"));
    if (load !== modLoads) return;
    if (name) modPage = res;
    else modList = res;
  } catch (e) {
    if (load !== modLoads || page() !== "mods" || !state) return;
    if (!name && !modList) show("mods-panel", false);
    if (name && e.status === 404) return void (location.hash = "#mods");
    if (name && openMod() === name && !$("mod-detail").dataset.key) {
      $("mod-detail").replaceChildren(el("a", { class: "back", href: "#mods" }, "Back to Mods"));
    }
    return fail("Couldn't load the mods: " + e.message);
  }
  renderMods();
}

// diffLines compares two sources line by line: each line is kept, added, or removed.
function diffLines(before, after) {
  const a = before === "" ? [] : before.split("\n"), b = after === "" ? [] : after.split("\n");
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length, endB = b.length;
  while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) { endA--; endB--; }
  const out = a.slice(0, start).map((t) => ({ k: " ", t }));
  const x = a.slice(start, endA), y = b.slice(start, endB);
  if (x.length * y.length > 4e6) {
    out.push(...x.map((t) => ({ k: "-", t })), ...y.map((t) => ({ k: "+", t })));
  } else {
    // The longest run of lines both have, found from the end so the walk forward is simple.
    const lcs = Array.from({ length: x.length + 1 }, () => new Uint32Array(y.length + 1));
    for (let i = x.length - 1; i >= 0; i--) for (let k = y.length - 1; k >= 0; k--) {
      lcs[i][k] = x[i] === y[k] ? lcs[i + 1][k + 1] + 1 : Math.max(lcs[i + 1][k], lcs[i][k + 1]);
    }
    let i = 0, k = 0;
    while (i < x.length || k < y.length) {
      if (i < x.length && k < y.length && x[i] === y[k]) { out.push({ k: " ", t: x[i] }); i++; k++; }
      else if (i < x.length && (k === y.length || lcs[i + 1][k] >= lcs[i][k + 1])) out.push({ k: "-", t: x[i++] });
      else out.push({ k: "+", t: y[k++] });
    }
  }
  out.push(...a.slice(endA).map((t) => ({ k: " ", t })));
  return out;
}

// diffView draws a diff with three lines around each change, and says how many it left out.
function diffView(before, after) {
  const lines = diffLines(before, after);
  const near = lines.map((l, i) => l.k !== " " || lines.slice(Math.max(0, i - 3), i + 4).some((n) => n.k !== " "));
  const added = lines.filter((l) => l.k === "+").length, removed = lines.filter((l) => l.k === "-").length;
  const rows = [];
  let hidden = 0;
  const flush = () => { if (hidden) rows.push(el("div", { class: "diff-gap" }, "… " + hidden + " unchanged line" + (hidden === 1 ? "" : "s"))); hidden = 0; };
  lines.forEach((l, i) => {
    if (!near[i]) return void hidden++;
    flush();
    rows.push(el("div", { class: "diff-line " + (l.k === "+" ? "add" : l.k === "-" ? "del" : "") }, el("span", { class: "diff-mark" }, l.k), el("span", { class: "diff-text" }, l.t || " ")));
  });
  flush();
  return { added, removed, node: el("div", { class: "diff" }, rows.length ? rows : el("div", { class: "diff-gap" }, "No changes")) };
}

// params lists a mod's input as the CLI takes it: the flag, its type, its default, and what it is for.
function params(schema) {
  const props = Object.entries((schema && schema.properties) || {});
  if (!props.length) return el("div", { class: "empty" }, el("p", {}, "Takes no input."));
  const required = new Set((schema && schema.required) || []);
  return el("div", { class: "panel" }, el("table", { class: "mod-params" },
    el("thead", {}, el("tr", {}, el("th", {}, "Flag"), el("th", {}, "Type"), el("th", {}, "Default"), el("th", {}, "What It Does"))),
    el("tbody", {}, props.map(([k, v]) =>
      el("tr", {},
        el("td", {}, el("code", {}, "--" + k), required.has(k) ? el("span", { class: "chip" }, "Required") : null),
        el("td", { class: "muted" }, v.enum ? v.enum.join(" | ") : v.type || "any"),
        el("td", {}, v.default !== undefined ? el("code", {}, JSON.stringify(v.default)) : el("span", { class: "muted" }, "–")),
        el("td", {}, v.description || ""))))));
}

// Show numbered text immediately. Only a source view loads Pierre, and a late worker
// can only color the rows it was started for, never a different deploy.
function sourceView(src) {
  const lines = src.replace(/\r?\n$/, "").split(/\r?\n/);
  const rows = lines.map((line) => el("div", { class: "source-line" }, el("span", {}, line)));
  const code = el("div", { class: "source-code", tabindex: "0", role: "region", "aria-label": "TypeScript source" }, rows);
  let worker;
  try {
    worker = new Worker("/mod-highlight.js");
  } catch {
    return code;
  }
  worker.onmessage = ({ data }) => {
    if (!code.isConnected) return;
    rows.forEach((row, i) => {
      const tokens = data[i];
      if (!tokens || tokens.map((t) => t.content).join("") !== lines[i]) return;
      const fragment = document.createDocumentFragment();
      for (const token of tokens) {
        const span = el("span", {}, token.content);
        span.style.color = token.color;
        fragment.append(span);
      }
      row.firstChild.replaceChildren(fragment);
    });
  };
  worker.postMessage(lines.join("\n"));
  return code;
}

// Deploys have a source but no filesystem path. Browse each snapshot or compare
// it with its predecessor without building a diff for every deploy on page load.
function modSource(m) {
  const versions = m.versions?.length ? m.versions : [m];
  const select = el("select", { "aria-label": "Deployment history", onchange: () => draw() }, versions.map((v, i) =>
    el("option", { value: i }, (i ? "" : "Current · ") + dayTime(v.deployed) + " · " + v.author)));
  const picker = el("div", { class: "select" }, select, icon("down"));
  pageSelect(select);
  const changes = el("button", { type: "button", class: "btn outline sm", onclick: () => draw(!comparing) });
  const body = el("div", {});
  const tools = el("div", { class: "source-tools" });
  let comparing = false;
  function draw(compare = false) {
    const i = select.selectedIndex, older = versions[i + 1];
    const src = i ? versions[i].source : m.source;
    comparing = compare && !!older;
    changes.hidden = !older;
    changes.textContent = comparing ? "Show source" : "Changes";
    changes.title = comparing ? "Show full source" : "Compare with previous deploy";
    if (comparing) {
      const diff = diffView(older.source, src);
      tools.replaceChildren(el("span", { class: "add" }, "+" + diff.added), el("span", { class: "del" }, "−" + diff.removed));
      body.replaceChildren(diff.node);
    } else if (src) {
      const code = sourceView(src);
      const copy = el("button", { type: "button", class: "btn outline sm", onclick: () => copyText(src, code, (done) => {
        copy.replaceChildren(icon(done ? "check" : "copy"), done ? "Copied" : "Copy");
      }) }, icon("copy"), "Copy");
      const n = code.childElementCount;
      tools.replaceChildren(el("span", { class: "muted" }, n + (n === 1 ? " line" : " lines")), copy);
      body.replaceChildren(code);
    } else {
      tools.replaceChildren();
      body.replaceChildren(el("p", { class: "empty" }, "No source available for this deploy."));
    }
  }
  draw();
  return el("div", { class: "section panel mod-source" },
    el("div", { class: "source-bar" }, el("h2", {}, icon("file"), "TypeScript"),
      versions.length > 1 ? el("div", { class: "source-nav" }, picker, changes) : null, tools), body);
}

const usedCell = (m) => m.calls
  ? [m.calls.toLocaleString() + (m.calls === 1 ? " call" : " calls"), m.failed ? el("span", { class: "chip refused" }, m.failed.toLocaleString() + " failed") : null]
  : el("span", { class: "muted" }, "Never");
const canChips = (m) => m.can.length ? el("div", { class: "mod-can" }, m.can.map((c) => el("span", { class: "chip" }, c))) : el("span", { class: "muted" }, "None");

function modRow(m) {
  const href = "#mods/" + encodeURIComponent(m.name);
  const go = () => { location.hash = href; };
  return el("tr", { class: "mod-row", onclick: go },
    el("td", { class: "mod-main" }, el("a", { class: "mod-title", href, onclick: (e) => e.stopPropagation() }, m.name), el("p", { class: "muted" }, m.description)),
    el("td", {}, canChips(m)),
    el("td", { class: "mod-used num", title: m.calls ? (m.failed ? m.failed.toLocaleString() + " failed. " : "") + "Last used " + new Date(m.last_called).toLocaleString() : "Never used" }, m.calls.toLocaleString()),
    el("td", { class: "mod-author", title: m.author }, who(m.author)),
    el("td", { class: "mod-when", title: new Date(m.deployed).toLocaleString() }, dayTime(m.deployed)));
}

function renderMods() {
  const name = openMod();
  show("mods-list", !name);
  show("mod-detail", !!name);
  if (name) return renderMod();
  if (!modList) return loadingTable("mods");
  const list = modList.mods;
  const off = !modList.enabled;
  show("mods-off", off);
  show("mods-empty", !off && list.length === 0);
  show("mods-panel", list.length > 0);
  $("n-mods").textContent = list.length || "";
  for (const b of document.querySelectorAll("#mods-panel .th-sort")) {
    const on = b.dataset.sort === modSort.by;
    if (on) b.parentNode.setAttribute("aria-sort", modSort.down ? "descending" : "ascending");
    else b.parentNode.removeAttribute("aria-sort");
  }
  const key = JSON.stringify([list, modSort]);
  if ($("mods-rows").dataset.key === key) return;
  $("mods-rows").dataset.key = key;
  const by = modSort.by, dir = modSort.down ? -1 : 1;
  const sorted = [...list].sort((a, b) =>
    dir * (by === "calls" ? a.calls - b.calls : String(a[by]).localeCompare(String(b[by]))) || a.name.localeCompare(b.name));
  $("mods-rows").replaceChildren(...sorted.map(modRow));
}

// A column's heading sorts by it; again turns the order around. Counts and dates start with the most.
let modSort = { by: "name", down: false };
for (const b of document.querySelectorAll("#mods-panel .th-sort")) {
  b.addEventListener("click", () => {
    const by = b.dataset.sort;
    modSort = modSort.by === by ? { by, down: !modSort.down } : { by, down: by === "calls" || by === "deployed" };
    renderMods();
  });
}

// storedText is how much of its space a mod has used.
function storedText(n, limit) {
  const mb = 1024 * 1024;
  return (n < mb ? Math.ceil(n / 1024) + " KB" : (n / mb).toFixed(1) + " MB") + " of " + limit / mb + " MB stored";
}

// renderMod draws one mod's page: its source history and current input.
function renderMod() {
  if (modEditing !== openMod()) modEditing = "";
  if (modEditing) return;
  if (!modPage || modPage.mod.name !== openMod()) {
    delete $("mod-detail").dataset.key;
    return loadingMod();
  }
  const m = modPage.mod, canEdit = modPage.can_edit;
  const key = JSON.stringify(modPage);
  if ($("mod-detail").dataset.key === key) return;
  $("mod-detail").dataset.key = key;
  const facts = [
    canChips(m),
    el("span", {}, m.calls ? m.calls.toLocaleString() + (m.calls === 1 ? " call" : " calls") : "Never used", m.failed ? ", " + m.failed.toLocaleString() + " failed" : ""),
    m.stored || m.can.includes("kv") ? el("span", {}, storedText(m.stored, modPage.store_limit)) : null,
    el("span", {}, "Deployed " + dayTime(m.deployed) + " by ", who(m.author)),
  ];
  $("mod-detail").replaceChildren(
    el("div", { class: "page-head" },
      el("div", { class: "heading" }, el("a", { class: "back", href: "#mods", "aria-label": "Back to Mods" }, icon("chevron-left")), el("h1", {}, m.name)),
      canEdit ? el("div", { class: "actions" },
        el("button", { type: "button", class: "btn outline sm", onclick: () => editMod(m) }, "Edit current"),
        el("button", { type: "button", class: "btn outline sm", onclick: () => confirmRemoveMod(m) }, "Remove")) : null),
    el("p", { class: "mod-lead" }, m.description),
    el("div", { class: "mod-facts" }, facts),
    el("div", { class: "section", id: "mod-editor", hidden: "" }),
    modSource(m),
    el("div", { class: "section" }, el("div", { class: "heading" }, el("h2", {}, "Current input")), params(m.input)));
}

// editMod opens a box with the source and the diff of what the owner changed, live. Saving redeploys
// it at once: the owner's say is the approval a deploy from a machine waits for.
function editMod(m) {
  const box = el("textarea", { class: "mod-edit", spellcheck: "false", "aria-label": "Source of " + m.name }, m.source);
  const review = el("div", {});
  const err = el("p", { class: "form-error", role: "alert", hidden: "" });
  const draw = () => review.replaceChildren(box.value === m.source ? el("p", { class: "muted" }, "No changes yet.") : diffView(m.source, box.value).node);
  box.addEventListener("input", draw);
  draw();
  const save = el("button", { type: "button", class: "btn primary sm", onclick: (e) => working(e.currentTarget, async () => {
    if (box.value === m.source) return;
    try {
      await api("PUT", inOrg("mods/" + encodeURIComponent(m.name)), { source: box.value });
    } catch (e2) {
      err.textContent = sentence(e2.message) + ".";
      err.hidden = false;
      return;
    }
    modEditing = "";
    await loadMods();
  }) }, "Save and Deploy");
  const editor = $("mod-editor");
  editor.hidden = false;
  editor.replaceChildren(el("div", { class: "heading" }, el("h2", {}, "Edit")),
    el("p", { class: "muted" }, "Saving replaces " + m.name + " for the whole org at once. The name has to stay " + m.name + "."),
    box, el("h3", { class: "diff-title" }, "Your changes"), review, err,
    el("div", { class: "actions" }, save, el("button", { type: "button", class: "btn outline sm", onclick: () => { modEditing = ""; editor.hidden = true; editor.replaceChildren(); loadMods(); } }, "Cancel")));
  modEditing = m.name;
  box.focus();
  editor.scrollIntoView({ block: "start" });
}

function confirmRemoveMod(m) {
  confirmDo("Remove " + m.name + "?", "Agents lose the command, and what the mod stored is deleted. This can't be undone.", "Remove", "destructive",
    async () => { await api("DELETE", inOrg("mods/" + encodeURIComponent(m.name))); location.hash = "#mods"; }, () => {});
}

// who shows an agent's ID in mono, and anyone else's name as written.
const who = (name) => (name.includes("/") ? el("span", { class: "id" }, name) : name);

// CHANGES are what a machine asks an owner to approve: the words for each, and how it joins the org's name.
const CHANGES = {
  "mod.deploy": ["deploy the mod ", " to "], "machine.remove": ["remove ", " from "],
  "agents.rename": ["rename a hire", " for "],
  "agents.create": ["make a hire", " for "], "agents.edit": ["change a hire", " for "],
  "agents.remove": ["remove a hire", " from "], "agents.start": ["start an agent on ", " in "],
  "extension.add": ["add extension ", " to "], "extension.remove": ["remove extension ", " from "],
  "extension.edit": ["change extension ", " in "],
};

// change says what a machine asked to do, as the parts of a sentence; with an org, where.
function change(action, subject, where) {
  let pair = CHANGES[action];
  if (!pair && action.endsWith(".connect")) {
    const ext = action.slice(0, -".connect".length);
    const title = ((state && state.integrations) || []).find((i) => i.name === ext)?.title || (ext.charAt(0).toUpperCase() + ext.slice(1));
    pair = ["connect " + title, " to "];
  } else if (!pair && action.endsWith(".disconnect")) {
    const ext = action.slice(0, -".disconnect".length);
    const title = ((state && state.integrations) || []).find((i) => i.name === ext)?.title || (ext.charAt(0).toUpperCase() + ext.slice(1));
    pair = ["disconnect " + title, " from "];
  }
  const [words, to] = pair || [action + " ", " in "];
  const what = action === "mod.deploy" ? el("code", {}, subject) : subject;
  return [words, subject ? what : null, where && to ? to + where : null];
}

// What the log calls a hire, and what it called one made while they were persistent agents.
const HIRE = /^(?:Hire|Persistent agent) /;

// describe says what an event was, as the parts of a sentence.
function describe(e) {
  const a = e.actor === POLICY ? "The tailnet policy" : who(e.actor || "");
  const t = who(e.target || "");
  const kind = e.detail === "machine" ? "a machine" : "a person";
  switch (e.event) {
    case "org.created": return [a, " created the org"];
    case "machine.joined":
      if (e.detail === "tailnet") return e.actor.startsWith("tag:") ? [t, " joined from a device tagged ", a] : [t, " joined from ", a, "'s device"];
      if (e.detail === "invite") return [t, " joined with an invite from ", a];
      if (e.detail === "approval") return [a, " approved ", t];
      if (e.detail === "init") return [t, " joined as the org's first machine"];
      return [t, " joined with the org's join token"];
    case "machine.left": return [a, " left the org"];
    case "machine.claimed": return [a, " said ", t, " is theirs"];
    case "machine.removed": return e.detail ? [a, " (", e.detail, "'s machine) removed ", t] : [a, " removed ", t];
    case "invite.created": return [a, " made an invite for " + kind];
    case "invite.revoked": return [a, " revoked an invite for " + kind + " from ", t];
    case "person.joined": return e.detail === "tailnet" ? [a, " joined through the tailnet policy"] : [a, " joined with an invite from ", t];
    case "person.removed": return [a, " removed ", t];
    case "person.left": return [a, " left the org"];
    case "person.role": return [a, " made ", t, e.detail === "owner" ? " an owner" : " a member"];
    case "change.approved":
    case "change.denied": {
      const [action, subject] = e.detail.split(" ");
      return [a, e.event === "change.approved" ? " approved " : " turned down ", t, "'s request to ", ...change(action, subject || "")];
    }
    case "console.signin": return [a, " signed in to the console"];
    case "org.renamed": return e.detail ? [a, " renamed the org to ", e.detail] : [a, " reset the org's name"];
    case "org.drop_policy": return [a, " changed file link access to ", e.detail];
    case "org.style": return e.detail === "reset" ? [a, " reset how agents write to people"] : [a, " changed how agents write to people"];
    case "mod.deployed": return [a, " changed the mod ", t];
    case "mod.removed": return [a, " removed the mod ", t];
    case "console.changed": return [a, " changed the ", t];
    // A hire is logged as it was when Connections listed them.
    case "connection.added":
      if (HIRE.test(e.target)) return [a, " made the hire ", e.target.replace(HIRE, ""), e.detail ? " (" + e.detail + ")" : ""];
      return [a, " connected ", t, e.detail ? " (" + e.detail + ")" : ""];
    case "tool.called": return [a, " used " + e.detail.split(" for ")[0] + " in ", t, e.detail.includes(" for ") ? " for " + e.detail.split(" for ").slice(1).join(" for ") : ""];
    case "connection.removed":
      if (HIRE.test(e.target)) return [a, " removed the hire ", e.target.replace(HIRE, "")];
      return [a, " disconnected ", t];
    case "message": {
      const [how, failed] = e.detail.split(": ");
      const label = { send: "Message", ask: "Question", reply: "Reply" }[how] || sentence(how);
      return [a, " → ", t, el("span", { class: "chip" }, label),
        failed === "forbidden" ? el("span", { class: "chip refused" }, "Refused") : failed ? el("span", { class: "chip" }, "Not Delivered") : null];
    }
  }
  return [a, " ", e.event, " ", t];
}

// openConnection is the connection the address names (#connections/NAME), else the first.
function openConnection(list) {
  const named = (location.hash.slice(1).split("/")[1] || "").split("=")[0];
  return list.find((i) => i.name === decodeURIComponent(named)) || list[0];
}

// Fetch the live catalog only while a screen using it is open. Bind it to the
// installation and org so switching either immediately discards the old names.
let repoCatalog;
function repositories(connection) {
  if (!connection?.connected || !connection?.repos_endpoint) {
    repoCatalog = undefined;
    return { repos: [], connected: false };
  }
  const key = JSON.stringify([state.org, org, connection.name, connection.since, connection.detail]);
  if (repoCatalog?.key !== key) repoCatalog = { key, at: 0 };
  const current = repoCatalog;
  if (!current.loading && Date.now() - current.at > 30000) {
    current.loading = true;
    api("GET", inOrg(connection.repos_endpoint)).then(out => {
      Object.assign(current, out, { error: "" });
    }).catch(err => {
      current.error = err.message;
    }).finally(() => {
      current.loading = false;
      current.at = Date.now();
      if (current !== repoCatalog || !state) return;
      if (page() === "connections") renderIntegrations();
      if (page() === "hires") hireHooks.redraw?.();
    });
  }
  return current;
}

// connections are the org's connections in the order each asks for, then the rest as the server listed them.
const connections = () => [...((state && state.integrations) || [])].sort((a, b) => (a.order || 1e9) - (b.order || 1e9));

// The Connections page: every connection on the left, the open one on the right.
function renderIntegrations() {
  const list = connections();
  show("add-server", canAddServer());
  show("integrations", list.length > 0);
  show("conn-empty", list.length === 0);
  $("n-conn").textContent = list.filter((i) => i.connected).length || "";
  if (page() !== "connections") return;
  const box = $("integrations");
  // A server with no extension built in has none until an org adds one; one that left its own off for want
  // of the key their tokens are sealed with says which setting turns them on.
  if (!list.length && state.extensions_off) return fillEmpty("conn-empty", "off", el("h3", {}, "Connections Are Off"), el("p", {}, "Set CONTEXT_DROP_TOKEN_KEY on the server to turn them on."));
  if (!list.length) return fillEmpty("conn-empty", "none", el("h3", {}, "No Connections Yet"), el("div", { class: "copies" }, copyRow("cdrop extension add URL")));
  const at = openConnection(list);
  // Redrawn only when something changed, so a copy in progress keeps its state.
  const catalog = at.repos_endpoint && page() === "connections" ? repositories(at) : null;
  const key = JSON.stringify([list, state.role, at.name, catalog?.repos, catalog?.repo_base_url, catalog?.error]);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  const owner = state.role === "owner";
  const picks = el("nav", { class: "conn-list", "aria-label": "Connections" }, list.map((i) => {
    const a = el("a", { class: "conn-pick" + (i.connected ? " on" : ""), href: "#connections/" + encodeURIComponent(i.name) },
      connMark(i), el("span", { class: "clip" }, i.title),
      el("span", { class: "dot" }), el("span", { class: "sr-only" }, connState(i)));
    if (i === at) a.setAttribute("aria-current", "true");
    return a;
  }));
  box.replaceChildren(picks, connection(at, owner, catalog));
}

// connMark is a connection's mark: the icon named by the extension's summary, or an MCP server's plug.
function connMark(i) {
  if (i.server) return icon("plug");
  return i.icon ? icon(i.icon, "conn-logo") : null;
}

const connState = (i) => (i.connected ? "Connected" : "Not Connected");

// NAMED are the facts a connection's status line names: which workspace, and as which app or user. What
// else the server lists is not a control here, so the page leaves it to `status` at a terminal and the docs.
const NAMED = ["Workspace", "App", "Comments As", "As"];

// connLine is a connection's status: connected, to what; or not, with what is in the way where the
// server says.
function connLine(i) {
  if (!i.connected) return i.detail || "Not Connected";
  const named = (i.facts || []).filter((f) => NAMED.includes(f.label)).map((f) => f.value);
  if (!named.length && i.detail) named.push(i.detail); // an older server says it in one line
  return ["Connected", ...named].join(" · ");
}

// answersPicker is where an owner picks which of the org's agents answers what people say to the org's
// messaging app, when no other agent is waiting on them: one agent, or nobody.
function answersPicker(i) {
  const app = ((i.facts || []).find((f) => f.label === "App") || {}).value || i.title;
  const select = el("select", { "aria-label": "Who answers @" + app });
  const box = el("div", { class: "select conn-answers" }, select, icon("down"));
  pageSelect(select);
  const error = el("div", { class: "notice error", role: "alert", hidden: "" });
  let now = "";
  const agentPath = (name) => inOrg("agents/" + encodeURIComponent(name));
  const fail = (e) => {
    error.textContent = sentence(e.message) + ".";
    error.hidden = false;
  };
  (async () => {
    try {
      const org = ((await api("GET", inOrg("agents?catalog=base"))).agents || []).filter((a) => !a.creator_edits && !a.sender_plan);
      now = (org.find((a) => a.front) || {}).name || "";
      select.replaceChildren(el("option", { value: "" }, "Nobody"), ...org.map((a) => el("option", { value: a.name }, a.name)));
      select.value = now;
    } catch {
      block.remove(); // a server without hires has none to pick
    }
  })();
  select.addEventListener("change", () => working(select, async () => {
    error.hidden = true;
    const want = select.value;
    try {
      if (want) await api("PUT", agentPath(want), { front: true });
      else if (now) await api("PUT", agentPath(now), { front: false });
      now = want;
    } catch (e) {
      select.value = now;
      fail(e);
    }
  }));
  const block = el("div", { class: "conn-block" }, el("h3", { class: "conn-label" }, "Who Answers @" + app), box, error);
  return block;
}

// Keep the catalog closed until requested. Search full names even when the
// whole installation shares one owner, and bound the DOM for large catalogs.
function repositoryList({ repos, repo_base_url: base, error }) {
  if (error) return el("p", { role: "alert" }, error);
  if (!repos?.length) return el("p", { role: "status" }, repos ? "No repositories" : "Loading repositories…");
  const prefix = repos[0].split("/")[0] + "/";
  const shared = repos.every(name => name.startsWith(prefix));
  const search = el("input", { class: "input", type: "search", placeholder: "Search repositories", "aria-label": "Search repositories" });
  const list = el("ul", { "aria-label": "Repositories" });
  const count = el("span", { class: "conn-line", role: "status" });
  const size = 50;
  let matches, start;
  const prev = el("button", { class: "btn outline sm", onclick: () => draw(start - size) }, "Previous");
  const next = el("button", { class: "btn outline sm", onclick: () => draw(start + size) }, "Next");
  function draw(offset) {
    start = offset;
    const page = matches.slice(start, start + size);
    list.replaceChildren(...page.map(name => {
      const label = shared ? name.slice(prefix.length) : name;
      const href = /^https:\/\//.test(base) && base + name.split("/").map(encodeURIComponent).join("/");
      return el("li", {}, href ? el("a", { href, target: "_blank", rel: "noopener noreferrer", "aria-label": name }, label, icon("out")) : label);
    }));
    list.scrollTop = 0;
    prev.hidden = next.hidden = matches.length <= size;
    prev.disabled = !start;
    next.disabled = start + size >= matches.length;
    if (!matches.length) count.textContent = "No matches";
    else if (matches.length > size) count.textContent = `${start + 1}–${start + page.length} of ${matches.length}`;
    else count.textContent = matches === repos ? "" : `${matches.length} of ${repos.length}`;
  }
  function filter() {
    const query = search.value.trim().toLowerCase();
    matches = query ? repos.filter(name => name.toLowerCase().includes(query)) : repos;
    draw(0);
  }
  search.addEventListener("input", filter);
  const details = el("details", { class: "conn-repos" },
    el("summary", {}, repos.length + (repos.length === 1 ? " repository" : " repositories"), shared ? " · " + prefix.slice(0, -1) : ""),
    search, list, el("div", { class: "conn-acts" }, count, prev, next));
  details.addEventListener("toggle", () => { if (details.open && !matches) filter(); });
  return details;
}

// connection is one connection's controls: what the person looking can change or do there, and nothing
// to read but its status.
function connection(i, owner, catalog) {
  const docsURL = i.docs ? (/^https?:\/\//.test(i.docs) ? i.docs : DOCS + i.docs) : "";
  const out = (href, text) => el("a", { class: "btn outline sm", href, target: "_blank", rel: "noopener noreferrer" }, text, icon("out"));
  const block = (label, ...nodes) => el("div", { class: "conn-block" }, label ? el("h3", { class: "conn-label" }, label) : null, ...nodes);
  // An owner signed in changes the icon of the org's own app here; the page beside it is for the rest.
  const iconError = el("div", { class: "notice error icon-error", role: "alert", hidden: "" });
  const changeIcon = owner && me && me.user && i.icon_app ? iconButton(i.name, i.icon_app, i.link, i.title, iconError) : null;
  const connect = oneClick(i) ? el("button", { type: "button", class: "btn primary sm", onclick: () => connectIntegration(i, connect) }, i.connect_label || (i.connected ? "Install App" : "Connect " + i.title)) : null;
  const top = el("div", { class: "conn-top" },
    connMark(i) ? el("span", { class: "conn-mark" }, connMark(i)) : null,
    el("div", { class: "conn-name" }, el("h2", {}, i.title), status(i.connected ? "online" : "offline", connLine(i))),
    el("div", { class: "conn-acts" },
      docsURL ? out(docsURL, "Docs") : null,
      changeIcon,
      i.link ? out(i.link, i.link_text || "Open") : null,
      i.connected ? null : connect));
  // Where setting it up takes more than a click, an owner fills the server's form in here.
  const form = canSetUp(i) ? setupForm(i) : null;
  // The command is for whoever has no button for it: it asks an owner where the person isn't one.
  const command = i.setup && !connect && !form ? copyRow(i.setup) : null;
  if (!i.connected && !i.server) {
    // The form folds away under its title only beside a button it is the other way to: alone, it is the way.
    const setup = form && i.form_title && connect ? el("details", { class: "conn-block" }, el("summary", {}, i.form_title), form) : form;
    return el("div", { class: "conn-open" }, top, iconError, setup, command ? block("Connect From a Terminal", command) : null);
  }
  // Connected, with something still to do: the server's sentence says what.
  const next = !i.setup ? null : el("div", { class: "conn-next" }, el("p", {}, i.setup_note || "One step is left."), connect, command);
  return el("div", { class: "conn-open" }, top, iconError, next,
    catalog ? block(catalog.error || !catalog.repos?.length ? "Repositories" : "", repositoryList(catalog)) : null,
    i.front_picker && owner ? answersPicker(i) : null,
    i.server && owner ? serverControls(i) : null,
    form ? block("Give " + (state.org_name || state.org) + " Its Own " + i.title + " App", form) : null,
    owner ? el("div", { class: "conn-off" },
      el("button", { type: "button", class: "btn outline sm danger", onclick: () => confirmDisconnect(i) }, (i.server ? "Remove " : "Disconnect ") + i.title)) : null);
}

// canAddServer is whether the person looking adds MCP servers here: an owner who is signed in.
const canAddServer = () => !!state && state.role === "owner" && !!(me && me.user) && !state.extensions_off;

// serverControls are an owner's for an MCP server: listing its tools again, and who else may call them.
function serverControls(i) {
  const at = "connections/" + encodeURIComponent(i.name);
  const error = el("div", { class: "notice error", role: "alert", hidden: "" });
  const change = (button, fn) => working(button, async () => {
    error.hidden = true;
    try {
      await fn();
      await refresh();
    } catch (e) {
      error.textContent = sentence(e.message) + ".";
      error.hidden = false;
      return false;
    }
    return true;
  });
  const relist = el("button", { type: "button", class: "btn outline sm" }, "Refresh Tools");
  relist.addEventListener("click", () => change(relist, () => api("POST", inOrg(at + "/refresh"))));
  const open = el("input", { type: "checkbox", class: "hire-box" });
  open.checked = i.server.machines;
  open.addEventListener("change", async () => {
    if (!await change(open, () => api("PUT", inOrg(at + "/machines"), { machines: open.checked }))) open.checked = i.server.machines;
  });
  return el("div", { class: "conn-block" },
    i.connected && el("div", { class: "conn-server" }, el("span", {}, i.server.tools + (i.server.tools === 1 ? " Tool" : " Tools")), relist),
    el("label", { class: "conn-server" }, "Let Machines Use Its Tools", open), error);
}

// addServer adds an MCP server by its URL, and goes on to its sign-in where it has one. A key or a name is
// asked for only when the server's answer says one is missing.
function addServer() {
  const input = (label, attrs) => {
    const node = el("input", { class: "input", autocomplete: "off", autocapitalize: "none", spellcheck: "false", ...attrs });
    return [node, el("label", { class: "field left" }, el("span", {}, label), node)];
  };
  const [url, urlField] = input("URL", { type: "url", required: "", placeholder: "https://mcp.linear.app/mcp" });
  const [key, keyField] = input("Key", { type: "password" });
  const [name, nameField] = input("Name", { placeholder: "linear" });
  keyField.hidden = nameField.hidden = true;
  const error = el("div", { class: "notice error", role: "alert", hidden: "" });
  const go = el("button", { type: "submit", class: "btn primary" }, "Add");
  const ask = (field, node) => {
    const first = field.hidden;
    field.hidden = false;
    node.required = true;
    node.focus();
    return first;
  };
  openDialog("Add MCP Server", "", el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    working(go, async () => {
      const body = { url: url.value.trim(), name: name.value.trim() };
      // Most servers take a key as a bearer token; one that wants another header is given it whole.
      if (key.value) body.header = /^[\w-]+:\s/.test(key.value) ? key.value : "Authorization: Bearer " + key.value.trim();
      let out;
      try {
        out = await api("POST", inOrg("connections"), body);
        if (out.connect_url) {
          location.assign((await api("POST", inOrg("connections/" + encodeURIComponent(out.id) + "/connect"))).url);
          return;
        }
      } catch (err) {
        // Asked for the first time, the key needs no words: its field is there now.
        if (err.code === "needs_key" && ask(keyField, key)) return;
        if (err.code === "needs_name") ask(nameField, name);
        error.textContent = sentence(err.message) + ".";
        error.hidden = false;
        if (out) refresh(); // added, though its sign-in could not start
        return;
      }
      $("dialog").close();
      location.hash = "#connections/" + encodeURIComponent(out.id);
      await refresh();
    });
  } }, urlField, keyField, nameField, error, el("div", { class: "actions" }, go)));
  url.focus();
}
$("add-server").addEventListener("click", addServer);

// ICON_SIDES are how large an app's icon is sent.
const ICON_SIDES = { min: 512, max: 1024 };

// iconButton is an owner's Change Icon for one of the org's apps, by its ID, at the connection named kind
// (titled where): the picture is cropped to a square here and sent on to the provider, which keeps it.
// What went wrong shows in error; where the provider won't take an icon from the server, with link, the
// app's own page there, to change it by hand.
function iconButton(kind, app, link, where, error) {
  const words = "Change Icon";
  const button = el("button", { type: "button", class: "btn outline sm" }, words);
  let changed = 0; // the timer that puts the words back after "Icon Changed"
  button.addEventListener("click", () => changeIcon(button, kind, app, link, where, error, () => {
    clearTimeout(changed);
    button.replaceChildren(icon("check"), "Icon Changed");
    changed = setTimeout(() => button.replaceChildren(words), 4000);
  }));
  return button;
}

// changeIcon has the person pick and crop a picture from button, and sends it as the app's icon; done is
// given the picture once it is. Provider refusals show in error, with a link to change it on the app's page
// instead.
function changeIcon(button, kind, app, link, where, error, done) {
  const path = inOrg("connections/" + encodeURIComponent(kind) + "/apps/" + encodeURIComponent(app) + "/icon");
  pickPhoto(button, (picture) => working(button, async () => {
    error.hidden = true;
    let sent;
    try {
      sent = await picture();
      await sendPhoto(path, sent);
    } catch (e) {
      const why = e.message.replace(/\.?$/, ".");
      const byHand = e.code === "refused" && link;
      error.replaceChildren(el("span", {}, byHand ? why + " Change it on the app's page in " + where + " instead." : why));
      if (byHand) error.append(el("a", { class: "btn outline sm", href: link, target: "_blank", rel: "noopener noreferrer" }, "Change Icon in " + where, icon("out")));
      error.hidden = false;
      return;
    }
    done(sent);
  }), false, ICON_SIDES);
}

// canSetUp is whether the person looking sets i up with the server's form: an owner who is signed in.
const canSetUp = (i) => !!(i.form && i.form.length) && !!state && state.role === "owner" && !!(me && me.user);

// setupForm is the form an owner fills in to set a connection up from here, where the server asks for
// more than a click. Set up, it either refreshes or goes straight on to the provider's approval.
function setupForm(i) {
  // Where what it asks for comes from is behind a "?" on the secret's label, with the page that makes it.
  const secret = i.form.find((f) => f.secret);
  const fields = i.form.map((f, n) => {
    const id = "conn-field-" + i.name + "-" + n;
    const extra = f === secret ? [
      i.form_note ? el("span", { class: "help" },
        el("button", { type: "button", "aria-label": "About " + f.label, "aria-describedby": id + "-tip" }, icon("help")),
        el("span", { class: "tip", role: "tooltip", id: id + "-tip" }, i.form_note)) : null,
      i.form_link ? el("a", { class: "conn-get", href: i.form_link, target: "_blank", rel: "noopener noreferrer" }, "Get a Token", icon("out")) : null,
    ] : [];
    return el("div", { class: "field left" }, el("span", { class: "conn-field-head" }, el("label", { for: id }, f.label), ...extra),
      el("input", { class: "input", id, name: f.name, type: f.secret ? "password" : "text", value: f.value || "", placeholder: f.hint || "",
        autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "" }));
  });
  const go = el("button", { type: "submit", class: "btn primary sm" }, "Set Up & Connect " + i.title);
  const error = el("div", { class: "notice error", role: "alert", hidden: "" });
  const form = el("form", { class: "form conn-form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    const values = Object.fromEntries(i.form.map((f) => [f.name, form.elements[f.name].value.trim()]));
    working(go, async () => {
      try {
        await api("POST", inOrg("connections/" + encodeURIComponent(i.name) + "/setup"), { values });
      } catch (err) {
        // What went wrong stays beside the form, with what was typed.
        error.textContent = "Couldn't set up " + i.title + ": " + err.message;
        error.hidden = false;
        return;
      }
      if (i.form_refreshes) { form.reset(); await refresh(); }
      else await connectIntegration(i, go);
    });
  } },
    !secret && i.form_note ? el("p", { class: "conn-line" }, i.form_note) : null,
    !secret && i.form_link ? el("a", { class: "btn outline sm conn-form-link", href: i.form_link, target: "_blank", rel: "noopener noreferrer" }, "Open the Page at " + i.title, icon("out")) : null,
    ...fields, error, el("div", { class: "conn-form-go" }, go));
  return form;
}

// oneClick is whether the person looking connects i with a click: an owner, where the server can.
// Anyone else sees the command, which asks an owner to approve it.
const oneClick = (i) => !!i.connect && !!state && state.role === "owner";

// connectIntegration sends an owner to approve the connection at its provider, which sends them back
// to this page (see connectReturned).
function connectIntegration(i, button) {
  return working(button, async () => {
    try {
      const out = await api("POST", inOrg("connections/" + encodeURIComponent(i.name) + "/connect"));
      location.assign(out.url);
    } catch (e) {
      fail("Couldn't connect " + i.title + ": " + e.message);
    }
  });
}

// CONNECT_REFUSED says why a connection an owner started didn't come back connected.
const CONNECT_REFUSED = {
  cancelled: (t) => t + " wasn't connected: the approval was cancelled.",
  expired: () => "That approval took too long, or came back to another browser. Click Connect to try again.",
  owner: (t) => "Only an owner of " + state.org + " can connect " + t + ".",
  taken: (t) => "That " + t + " workspace is already connected to another org. Disconnect it there first.",
  failed: (t) => t + " couldn't be connected. Try again; if it keeps failing, the server's log says why.",
};

// connectReturned takes the address the server sends an owner back to after approving a connection,
// #connections/NAME=OUTCOME, and leaves #connections/NAME. It returns what to tell them once the org
// is drawn, or null when it simply worked: then the page shows it connected.
function connectReturned() {
  const back = /^#connections\/([^=/]+)=(\w+)$/.exec(location.hash);
  if (!back) return null;
  const name = decodeURIComponent(back[1]), outcome = back[2];
  history.replaceState(null, "", location.pathname + location.search + "#connections/" + encodeURIComponent(name));
  if (outcome === "connected") return null;
  return () => {
    const i = state.integrations.find((x) => x.name === name);
    const title = i ? i.title : "The connection";
    openDialog(title + " Not Connected", "",
      el("p", { class: "dialog-text" }, (CONNECT_REFUSED[outcome] || CONNECT_REFUSED.failed)(title)),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "OK")));
  };
}

function render() {
  endLoading();
  show("solo", false);
  show("app", true);
  $("org-name").textContent = state.org_name || state.org;
  orgMark($("org-letter"), state.org, state.org_photo);
  $("topbar-org").textContent = state.org_name || state.org;
  for (const b of document.querySelectorAll(".add-machine-label")) b.textContent = me.user ? "Add a Machine" : "Invite a Machine";
  renderTiles();
  renderAgents();
  renderMachines();
  renderPeople();
  renderIntegrations();
  myPhoto();
  showWho();
  chatHooks.render();
  hireHooks.render();
  renderProfileSettings();
  renderOrgSettings();
  showPage();
}

// showWho fills the account corner: a person, or the machine a session speaks for.
function showWho() {
  show("account-new", !!me.user && !grantsOnly());
  show("account-signout", !onTailnet());
  show("account-tailnet", onTailnet());
  // With nothing in it to choose, the menu does not open.
  $("account-btn").disabled = onTailnet() && grantsOnly() && !me.user;
  $("account-btn").querySelector(".icon").toggleAttribute("hidden", $("account-btn").disabled);
  if (onTailnet()) $("account-btn").title = "Signed in through Tailscale";
  const avatar = $("avatar");
  show("account-settings", !!me.user);
  avatar.classList.toggle("machine-avatar", !me.user);
  if (me.user) {
    fillAvatar(avatar, me.user.photo, initials(me.user.name));
    $("account-name").textContent = me.user.name;
    $("account-sub").textContent = me.user.email;
  } else {
    const mine = state && state.machines.find((m) => m.name === me.machine);
    fillAvatar(avatar, mine && mine.photo, machineMark(mine));
    $("account-name").textContent = me.machine;
    $("account-sub").textContent = "Signed In as This Machine";
  }
}

// drawOrgs fills the org switcher. A machine's session has one org, so there is nothing to switch.
function drawOrgs() {
  const ids = me.orgs.map((o) => o.id);
  $("org-btn").disabled = !me.user;
  $("org-btn").querySelector(".icon").toggleAttribute("hidden", !me.user);
  if (!me.user) return;
  const items = ids.map((id) => el("a", { class: "menu-item", role: "menuitemradio", "aria-checked": String(id === org), href: dashboard(id) + location.hash },
    orgMark(el("span", { class: "org-letter", "aria-hidden": "true" }), id, (me.orgs.find((o) => o.id === id) || {}).photo), el("span", {}, (me.orgs.find((o) => o.id === id) || {}).name || id), id === org ? icon("check", "icon check") : null));
  $("org-menu").replaceChildren(el("div", { class: "menu-label" }, "Orgs"), ...items, ...(grantsOnly() ? [] : [el("div", { class: "menu-sep" }),
    el("a", { class: "menu-item", role: "menuitem", href: "/new" }, icon("plus"), el("span", {}, "Create an Org"))]));
}

// signedOut shows the sign-in screen, with why when a sign-in just failed.
function signedOut(why) {
  state = null;
  open.clear();
  chatHooks.reset();
  hireHooks.reset();
  billingHooks.reset();
  apiKeyHooks.reset();
  if ($("dialog").open) $("dialog").close();
  document.title = (onTailnet() ? "Open From Your Tailnet" : "Sign In") + " · context-drop";
  const logins = me ? me.logins : [];
  $("signin-why").textContent = why || "";
  show("signin-why", !!why);
  show("signin-logins", logins.length > 0);
  show("signin-machine", logins.length === 0);
  show("signin-sub", logins.length === 0);
  if (!logins.length) $("signin-machine").replaceChildren(copyRow("cdrop web"));
  if (onTailnet()) {
    // The tailnet signs people in: a request it can't name a person for has nothing to click.
    show("signin-logins", false);
    show("signin-machine", false);
    show("signin-sub", true);
    $("signin-title").textContent = "Open From Your Tailnet";
    $("signin-sub").textContent = "Open this page on a device signed in to your tailnet.";
  }
  // Signing in comes back to the page the person was on: an invite, or a machine to approve.
  const next = encodeURIComponent(location.pathname + location.search);
  for (const name of ["github", "google"]) {
    show("login-" + name, logins.includes(name));
    $("login-" + name).href = "/auth/" + name + "/start?next=" + next;
  }
  solo("signin");
}

// message shows a screen that only says what happened, with a link onward if there is somewhere to go.
function message(title, text, linkText, href) {
  $("message-title").textContent = title;
  $("message-text").textContent = text;
  document.title = title + " · context-drop";
  show("message-actions", !!href);
  if (href) {
    $("message-link").textContent = linkText;
    $("message-link").href = href;
  }
  solo("message");
}

// refresh redraws the org on screen. A session that ended goes to sign-in; an org the person is no
// longer in goes back to the front page, which picks another.
async function refresh() {
  try {
    state = await api("GET", inOrg("state"));
    show("error", false);
    render();
  } catch (e) {
    if (e.status === 401) return signedOut();
    if (e.status === 403 && me.user) return location.replace("/");
    if (!state) {
      solo("message");
      $("message-title").textContent = "Can't Reach the Server";
    }
    fail("Couldn't reach the server: " + e.message);
  }
}

// machineSignIn trades the sign-in token `cdrop web` put in the address for a session, taking
// it out of the address first. It returns why not, if the link did not work: a spent link is no reason
// to drop a session that is still live.
async function machineSignIn() {
  const m = /^#login=(.+)$/.exec(location.hash);
  if (!m) return "";
  history.replaceState(null, "", "/");
  try {
    await api("POST", "session", { token: m[1] });
    return "";
  } catch (e) {
    return e.status === 401 ? "This sign-in link was used or has expired. Run cdrop web again." : sentence(e.message) + ".";
  }
}

// Why a sign-in at GitHub or Google came back without one (#signin=WHY).
const REFUSED = {
  unverified: "That account has no verified email. Verify its email, then sign in again.",
  cancelled: "Sign-in was cancelled.",
  failed: "Sign-in didn't finish. Try again.",
};

// slug turns what a person types into an org name: lowercase letters, digits, and dashes.
function slug(input) {
  input.addEventListener("input", () => {
    input.value = input.value.toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+/, "");
  });
}
slug($("create-name"));
slug($("device-new"));

// working disables a button while its call runs.
async function working(button, fn) {
  button.disabled = true;
  try {
    return await fn();
  } finally {
    button.disabled = false;
  }
}

function createView() {
  show("create-cancel", me.orgs.length > 0);
  document.title = "Create an Org · context-drop";
  solo("create");
  $("create-name").focus();
}

$("create-form").addEventListener("submit", (e) => {
  e.preventDefault();
  working($("create-submit"), async () => {
    const name = $("create-name").value;
    try {
      await api("POST", "orgs", { name });
      location.assign(dashboard(name));
    } catch (err) {
      $("create-error").textContent = sentence(err.message) + ".";
      show("create-error", true);
    }
  });
});

// joinView answers an invite link: someone already in the org goes straight to it, unless the link
// came from a machine nobody has added (claim), which they say is theirs or not first.
async function joinView(code) {
  const path = "join/" + encodeURIComponent(code);
  let invite;
  try {
    invite = await api("GET", path);
  } catch (e) {
    if (e.status !== 404 && e.status !== 410) {
      solo("message");
      $("message-title").textContent = "Can't Reach the Server";
      return fail("Couldn't reach the server: " + e.message);
    }
    const title = { used: "Invite Already Used", expired: "Invite Expired", revoked: "Invite Revoked" }[e.code] || "Invite Not Found";
    return message(title, "Each link adds one person. Ask someone in the org for a new one.", "Open the Console", me.orgs.length ? "/" : "");
  }
  if (invite.member && invite.claim) return claimView(path, invite);
  if (invite.member) return location.replace(dashboard(invite.org));
  $("join-title").textContent = "Join " + invite.org;
  $("join-text").textContent = "You'll see every agent in " + invite.org + ", and can add machines to it.";
  $("join-yes").textContent = "Join " + invite.org;
  document.title = "Join " + invite.org + " · context-drop";
  $("join-yes").addEventListener("click", () => working($("join-yes"), async () => {
    try {
      await api("POST", path);
      location.replace(dashboard(invite.org));
    } catch (e) {
      $("join-error").textContent = sentence(e.message) + ".";
      show("join-error", true);
    }
  }));
  solo("join");
}

// claimView asks a member who opened `cdrop web` on a machine nobody has added whether it is theirs.
// A machine that is nobody's lets none of its owner's machines start agents on it or reach it as theirs.
function claimView(path, invite) {
  const answer = (button, claim) => working(button, async () => {
    try {
      await api("POST", path, { claim });
      location.replace(dashboard(invite.org));
    } catch (e) {
      $("join-error").textContent = sentence(e.message) + ".";
      show("join-error", true);
    }
  });
  $("join-title").textContent = "Is " + invite.claim + " Yours?";
  $("join-text").textContent = "Nobody has added " + invite.claim + " to " + invite.org + " as theirs. Make it yours, and your other machines can start agents on it and reach it as one of yours.";
  $("join-yes").textContent = "It's Mine";
  $("join-no").textContent = "Not Mine";
  document.title = "Is " + invite.claim + " yours? · context-drop";
  $("join-yes").addEventListener("click", () => answer($("join-yes"), true));
  $("join-no").addEventListener("click", () => answer($("join-no"), false));
  show("join-no", true);
  solo("join");
}

// deviceView asks the person to approve the machine a `cdrop join` code is for.
async function deviceView(code) {
  const gone = () => message("Code Expired", "This request expired or was already answered. Run cdrop join on the machine again.");
  let req;
  try {
    req = await api("GET", "device?code=" + encodeURIComponent(code));
  } catch (e) {
    if (e.status === 410) return gone();
    solo("message");
    $("message-title").textContent = "Can't Find That Code";
    return fail(sentence(e.message) + ".");
  }
  const orgs = me.orgs.map((o) => o.id);
  const pick = pageSelect($("device-org"));
  const drawPick = (chosen) => {
    pick.replaceChildren(...orgs.map((id) => el("option", { value: id }, id)), el("option", { value: NEW_ORG }, "New Org…"));
    pick.value = chosen || orgs[0] || NEW_ORG;
    show("device-pick", orgs.length > 0);
    show("device-only-new", orgs.length === 0);
    show("device-new-field", pick.value === NEW_ORG);
    $("device-new").required = pick.value === NEW_ORG;
  };
  let last = "";
  try { last = localStorage.getItem("cd-org"); } catch {}
  drawPick(orgs.includes(last) ? last : "");
  pick.addEventListener("change", () => {
    drawPick(pick.value);
    if (pick.value === NEW_ORG) $("device-new").focus();
  });
  const machine = req.machine;
  $("device-code").textContent = code.toUpperCase();
  $("device-machine").textContent = machine;
  $("device-ip").textContent = req.ip || "Unknown";
  const runs = [req.os, req.version].filter(Boolean).join(" · ");
  show("device-runs-row", !!runs);
  $("device-runs").textContent = runs;
  $("device-when").textContent = since(req.requested);
  // Someone else may have started it, hoping the person approves without checking.
  show("device-warning", !!req.other_network);
  document.title = "Add " + machine + " · context-drop";

  const refused = (e) => {
    if (e.status === 410) return gone();
    $("device-error").textContent = sentence(e.message) + ".";
    show("device-error", true);
  };
  $("device-form").addEventListener("submit", (e) => {
    e.preventDefault();
    working($("device-approve"), async () => {
      try {
        let to = pick.value;
        if (to === NEW_ORG) {
          to = $("device-new").value;
          await api("POST", "orgs", { name: to });
          orgs.push(to); // made: a retry must not make it again
          drawPick(to);
        }
        await api("POST", "device", { code, org: to, approve: true });
        message("Machine Approved", machine + " is joining " + to + ". Finish setting it up in your terminal.", "Open " + to, dashboard(to));
      } catch (err) {
        refused(err);
      }
    });
  });
  $("device-cancel").addEventListener("click", () => working($("device-cancel"), async () => {
    try {
      await api("POST", "device", { code, approve: false });
      message("Request Cancelled", "Nothing was added. Run cdrop join on the machine to ask again.", "Open the Console", orgs.length ? "/" : "");
    } catch (err) {
      refused(err);
    }
  }));
  solo("device");
}

// approveView asks an owner to approve what a machine wants to change in its org. A member sees the
// request, and who can approve it.
async function approveView(code) {
  const gone = () => message("Request Expired", "This request expired or was already answered. Run the command on the machine again.");
  let req;
  try {
    req = await api("GET", "approval?code=" + encodeURIComponent(code));
  } catch (e) {
    if (e.status === 410) return gone();
    solo("message");
    $("message-title").textContent = "Can't Find That Code";
    return fail(sentence(e.message) + ".");
  }
  const owner = req.can_decide;
  // A hire's start is its machine's owner's to decide, from what it would start.
  const start = req.action === "agents.start" ? req.start || {} : null;
  $("approve-text").replaceChildren(req.machine, " wants to ", ...change(req.action, req.subject || "", req.org).filter(Boolean), ".");
  show("approve-note", !start);
  show("approve-ip-row", !start);
  show("approve-prompt", !!start);
  if (start) {
    const row = (label, value) => el("div", { class: "row" }, el("span", { class: "faint" }, label), el("strong", {}, value));
    const rows = [row("For", start.requester || "Nobody known"), row("Agent", start.harness + (start.name ? " · " + start.name : ""))];
    if (start.cwd) rows.push(row("Folder", start.cwd));
    if (start.session) rows.push(row("Session", start.session));
    if (start.worktree) rows.push(row("Worktree", start.worktree.branch || start.worktree.detach || ""));
    if (start.launcher) rows.push(row("Launcher", [start.launcher, ...(start.words || [])].join(" ")));
    else if (start.words && start.words.length) rows.push(row("Arguments", start.words.join(" ")));
    $("approve-rows").append(...rows);
    $("approve-prompt").textContent = start.prompt || "";
  }
  $("approve-code").textContent = code.toUpperCase();
  $("approve-machine").textContent = req.machine;
  $("approve-org").textContent = req.org;
  $("approve-ip").textContent = req.ip || "Unknown";
  $("approve-when").textContent = since(req.requested);
  // Someone else may have started it, hoping an owner approves without checking.
  show("approve-warning", owner && !!req.other_network);
  show("approve-owners", !owner);
  $("approve-owners").textContent = "Only " + (start ? "the owner of " + req.subject : "an owner of " + req.org) + " can approve this: " + list(req.owners, "or") + ".";
  show("approve-yes", owner);
  show("approve-no", owner);
  document.title = "Approve a Change · context-drop";

  const decide = (button, approve) => working(button, async () => {
    try {
      await api("POST", "approval", { code, approve });
      if (start && approve) message("Start Approved", "Starting it on " + req.subject + " now. " + req.machine + " will be notified once it is up.", "Open " + req.org, dashboard(req.org));
      else if (approve) message("Change Approved", "It goes ahead on " + req.machine + " now. Check the terminal there.", "Open " + req.org, dashboard(req.org));
      else if (start) message("Request Turned Down", "Nothing was started. " + req.machine + " has been told.", "Open " + req.org, dashboard(req.org));
      else message("Request Turned Down", "Nothing was changed.", "Open " + req.org, dashboard(req.org));
    } catch (e) {
      if (e.status === 410) return gone();
      $("approve-error").textContent = sentence(e.message) + ".";
      show("approve-error", true);
    }
  });
  $("approve-form").addEventListener("submit", (e) => {
    e.preventDefault();
    decide($("approve-yes"), true);
  });
  $("approve-no").addEventListener("click", () => decide($("approve-no"), false));
  solo("approve");
}

// list joins names as prose: "a", "a or b", "a, b, or c".
function list(names, conj) {
  if (names.length < 3) return names.join(" " + conj + " ");
  return names.slice(0, -1).join(", ") + ", " + conj + " " + names[names.length - 1];
}

// pickOrg chooses the org to show: the one in the address, else the one last open here, else the first.
function pickOrg() {
  const ids = me.orgs.map((o) => o.id);
  let last = "";
  try { last = localStorage.getItem("cd-org"); } catch {}
  org = [new URLSearchParams(location.search).get("org"), last].find((id) => ids.includes(id)) || ids[0];
  drawOrgs();
  if (!me.user) return;
  try { localStorage.setItem("cd-org", org); } catch {}
  history.replaceState(null, "", dashboard(org) + location.hash);
}

// Use the real shell and page controls while identity and capabilities are unknown.
// Only fill empty data slots. Secondary reads keep their own placeholders until
// their first answer; a poll never clears a page that already has data.
function bone(width, height = 10) {
  const bar = el("span", { class: "bone", "aria-hidden": "true" });
  bar.style.width = typeof width === "number" ? width + "px" : width;
  bar.style.height = height + "px";
  return bar;
}

function pending(box, label, ...nodes) {
  box.replaceChildren(el("span", { class: "sr-only", role: "status" }, "Loading " + label + "…"), ...nodes.flat());
}

function tableBones(body) {
  const cols = [...body.closest("table").tHead.rows[0].cells];
  body.replaceChildren(...Array.from({ length: 6 }, (_, i) => el("tr", { "aria-hidden": "true" },
    cols.map((th, j) => el("td", { class: th.className }, bone(["78%", "52%", "44%", "66%"][(i + j) % 4]))))));
}

function loadingTable(id) {
  show(id + "-panel", true);
  const body = $(id + "-rows");
  if (body.querySelector(".bone")) return;
  tableBones(body);
  const label = id === "hire" ? "hires" : id;
  body.firstChild.removeAttribute("aria-hidden");
  body.firstChild.firstChild.append(el("span", { class: "sr-only", role: "status" }, "Loading " + label + "…"));
}

function loadingBilling() {
  pending($("billing-body"), "billing", el("section", { class: "settings-card plan-card" },
    bone(112, 16), bone("68%"), bone("46%"), bone(104, 36)));
}

function loadingMod() {
  pending($("mod-detail"), "mod", el("div", { class: "page-head" },
    el("div", { class: "heading" }, icon("chevron-left"), bone(144, 20)), bone(96, 32)),
    el("div", { class: "mod-lead" }, bone("65%")), el("div", { class: "mod-facts" }, bone(116), bone(72)),
    el("div", { class: "section settings-card" }, [52, 72, 65, 38, 54, 30].map(w => bone(w + "%"))));
}

function loadingPage() {
  const p = page();
  show("app", true);
  $("app").inert = true;
  $("app").setAttribute("aria-busy", "true");
  $("loading").textContent = "Loading " + PAGES[p] + "…";
  for (const id of ["hires", "credentials", "mods", "billing", "org-settings", "api-keys"]) show("nav-" + id, true);
  showPage();
  const view = $("v-" + p);
  if (p === "hires" || p === "credentials") hireHooks.pending();
  if (p === "messages") chatHooks.pending();
  if (p === "billing") loadingBilling();
  if (p === "mods") renderMods();
  if (p === "activity") loadingTable("activity");
  if (p === "machines" || p === "people") tableBones($(p + "-rows"));
  if (p === "agents") {
    show("agents-filters", true);
    for (const tile of view.querySelectorAll(".tile")) {
      tile.querySelector("dd").replaceChildren(bone(32, 20));
      tile.querySelector(".detail").replaceChildren(bone(80));
    }
    const table = $("agents-table-template").content.firstElementChild.cloneNode(true);
    table.querySelector(".agent-group-name").append(bone(100));
    $("agents-panel").replaceChildren(el("div", { class: "panel scroll" }, table));
    tableBones(table.tBodies[0]);
  }
  if (p === "connections") $("integrations").replaceChildren(
    el("div", { class: "conn-list" }, [88, 64, 80].map(w => el("div", { class: "conn-pick" }, bone(w)))),
    el("div", { class: "conn-open" }, el("div", { class: "conn-top" }, bone(100, 16), bone(92, 32)),
      el("div", { class: "conn-block" }, bone("64%"), bone("42%"))));
  if (p === "settings") $("settings-profile-name").replaceChildren(bone(120));
  if (p === "org-settings") {
    $("org-name-text").replaceChildren(bone(120));
    $("org-id-text").replaceChildren(bone(80));
  }
}

function endLoading() {
  if (!$("app").inert) return;
  $("app").inert = false;
  $("app").removeAttribute("aria-busy");
  $("loading").textContent = "";
  $("agents-panel").replaceChildren();
}

async function start() {
  // The deferred page scripts install their hooks after app.js.
  await new Promise(resolve => document.addEventListener("DOMContentLoaded", resolve, { once: true }));
  if (location.pathname === "/" && !/^#(login|signin)=/.test(location.hash)) loadingPage();
  bindAgentFilters();
  let why = await machineSignIn();
  const refusedSignIn = /^#signin=(\w+)$/.exec(location.hash);
  if (refusedSignIn) {
    why = REFUSED[refusedSignIn[1]] || REFUSED.failed;
    history.replaceState(null, "", location.pathname + location.search);
  }
  // A sign-in link opened in a tab already on this page changes only the address.
  addEventListener("hashchange", () => {
    if (location.hash.startsWith("#login=")) return location.reload();
    if ($("app").inert) return loadingPage();
    if (state) {
      const was = [...document.querySelectorAll("#content > section")].find((s) => !s.hidden);
      showPage();
      renderIntegrations();
      drawOrgs();
      if (was && was.hidden) scrollTo(0, 0); // a new page starts at its top
    }
  });
  try {
    me = await api("GET", "me");
  } catch (e) {
    solo("message");
    $("message-title").textContent = "Can't Reach the Server";
    return fail("Couldn't reach the server: " + e.message);
  }
  if (!me.user && !me.machine) return signedOut(why);
  showWho();
  const path = location.pathname;
  const invite = /^\/join\/([^/]+)$/.exec(path);
  const policy = "Your tailnet's policy says who is in each org. Ask whoever runs it to add you.";
  if (me.user && invite && grantsOnly()) return message("Join Through Your Tailnet", policy, "Open the Console", me.orgs.length ? "/" : "");
  if (me.user && invite) return joinView(invite[1]);
  if (me.user && path === "/device") return deviceView(new URLSearchParams(location.search).get("code") || "");
  if (me.user && path === "/approve") return approveView(new URLSearchParams(location.search).get("code") || "");
  const params = new URLSearchParams(location.search);
  if (path === "/" && params.has("machine_access_request")) {
    org = params.get("org");
    if (!org || (me.user && !me.orgs.some(o => o.id === org))) {
      return message("Machine Access Request", "This request is unavailable, or you don’t have access to it.", "Open the Console", "/");
    }
    return hireHooks.reviewMachineAccess(params.get("machine_access_request"));
  }
  if (me.user && !me.orgs.length && grantsOnly()) return message("You're in No Org Yet", policy);
  if (me.user && (path === "/new" || !me.orgs.length) && !grantsOnly()) return createView();
  const refused = connectReturned();
  pickOrg();
  hireHooks.preload();
  await refresh();
  if (state && refused) refused();
  if (state) maybeIntro();
  setInterval(() => { if (!document.hidden && state) refresh(); }, 5000);
}

// ———— Menus: Esc or a click anywhere else closes them; the arrows move between items. ————

const menus = [];
function menu(btn, list) {
  const items = () => [...list.querySelectorAll(".menu-item")];
  const set = (on, focus) => {
    list.hidden = !on;
    btn.setAttribute("aria-expanded", String(on));
    if (on && focus) (items().find((i) => i.getAttribute("aria-checked") === "true") || items()[0])?.focus();
  };
  btn.addEventListener("click", () => {
    for (const m of menus) if (m.list !== list) m.set(false);
    set(list.hidden, true);
  });
  btn.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      set(true, true);
    }
  });
  list.addEventListener("keydown", (e) => {
    const all = items();
    const at = all.indexOf(document.activeElement);
    if (e.key === "Escape") {
      e.stopPropagation();
      set(false);
      btn.focus();
    } else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      all[(at + (e.key === "ArrowDown" ? 1 : -1) + all.length) % all.length].focus();
    } else if (e.key === "Home" || e.key === "End") {
      e.preventDefault();
      all[e.key === "Home" ? 0 : all.length - 1].focus();
    } else if (e.key === "Tab") {
      set(false);
    }
  });
  list.addEventListener("click", (e) => { if (e.target.closest(".menu-item")) set(false); });
  menus.push({ btn, list, set });
}
menu($("org-btn"), $("org-menu"));
menu($("account-btn"), $("account-menu"));
addEventListener("click", (e) => {
  for (const m of menus) if (!m.list.hidden && !m.btn.contains(e.target) && !m.list.contains(e.target)) m.set(false);
});

// ———— The drawer: the sidebar on a phone. ————

function drawer(on) {
  $("app").classList.toggle("drawer", on);
  $("drawer-open").setAttribute("aria-expanded", String(on));
  $("content").inert = on;
  document.querySelector(".topbar").inert = on;
  // The drawer is hidden until its class applies, so focus moves once it shows.
  if (on) requestAnimationFrame(() => $("sidebar").querySelector(".nav-item[aria-current]")?.focus());
  else if ($("sidebar").contains(document.activeElement) || document.activeElement === document.body) $("drawer-open").focus();
}
$("drawer-open").addEventListener("click", () => drawer(true));
$("scrim").addEventListener("click", () => drawer(false));
addEventListener("keydown", (e) => { if (e.key === "Escape" && $("app").classList.contains("drawer") && !$("dialog").open) drawer(false); });
$("sidebar").addEventListener("click", (e) => { if (e.target.closest(".nav-item")) drawer(false); });
matchMedia("(min-width: 861px)").addEventListener("change", (e) => { if (e.matches) drawer(false); });

// ———— Dialogs ————

// The dialog is a native <dialog>: it traps focus and Esc closes it. Focus goes back where it was.
let opener = null;
function openDialog(title, tip, ...body) {
  const already = $("dialog").open; // a dialog replaced by another keeps its opener
  $("dialog").classList.remove("intro-dialog"); // only the intro is wide
  if (!already) opener = document.activeElement;
  $("dialog-title").textContent = title;
  $("dialog-tip").textContent = tip;
  $("dialog-help-btn").setAttribute("aria-label", "About " + title);
  show("dialog-help", !!tip);
  $("dialog-body").replaceChildren(...body.filter(Boolean));
  getSelection().removeAllRanges(); // a double-click that opened it would otherwise select the title
  if (!already) $("dialog").showModal();
  $("dialog").focus();
}
$("dialog-close").addEventListener("click", () => $("dialog").close());
// A click on the backdrop lands on the dialog itself; one inside lands on its content. A drag that
// starts inside (selecting the command) and ends on the backdrop is not a click on it.
let pressedBackdrop = false;
$("dialog").addEventListener("mousedown", (e) => { pressedBackdrop = e.target === $("dialog"); });
$("dialog").addEventListener("click", (e) => { if (pressedBackdrop && e.target === $("dialog")) $("dialog").close(); });
$("dialog").addEventListener("close", () => { if (opener && opener.isConnected) opener.focus(); });

// Add a Machine: where people sign in, the machine asks and the person approves it in the browser,
// so there is nothing secret to hand over. Elsewhere it joins with an invite, which adds one machine.
async function addMachine(button) {
  if (me.user) {
    return openDialog("Add a Machine", "On the new machine:",
      askAgentRow(),
      el("ol", { class: "steps-list" },
        el("li", {}, step(1, "Install cdrop", state.install_command)),
        el("li", {}, step(2, onTailnet() ? "Join from a device on your tailnet" : "Join, then approve it in your browser", state.join_command))),
      onTailnet() ? note("No approval needed: the tailnet says whose device it is.") : null);
  }
  await working(button, () => inviteDialog("Invite a Machine", "Run this on the new machine.",
    "invite", (inv) => [copyRow(inv.command), note("Works once, until " + dayTime(inv.expires) + ". Send it privately.")]));
}
const addMachineButton = () => el("button", { type: "button", class: "btn primary sm", onclick: (e) => addMachine(e.currentTarget) },
  icon("plus"), me.user ? "Add a Machine" : "Invite a Machine");
for (const b of document.querySelectorAll(".add-machine")) b.addEventListener("click", () => addMachine(b));

// inviteDialog makes an invite and shows it, with a button that makes another: each one is used once.
async function inviteDialog(title, tip, path, body) {
  let inv;
  try {
    inv = await api("POST", inOrg(path));
  } catch (e) {
    return fail("Couldn't make an invite: " + e.message);
  }
  const again = el("button", { type: "button", class: "btn outline", onclick: () => working(again, () => inviteDialog(title, tip, path, body)) }, "New Invite");
  openDialog(title, tip, ...body(inv), el("div", { class: "actions" }, again));
}

$("invite-people").addEventListener("click", () => working($("invite-people"), () => inviteDialog("Invite a Person", "", "people/invite",
  (inv) => [copyRow(inv.url), note("Works once, until " + day(inv.expires) + ". Send it privately.")])));

function confirmRemoveMachine(m) {
  const remove = el("button", { type: "button", class: "btn destructive", onclick: () => working(remove, async () => {
    try {
      await api("DELETE", inOrg("machines/" + encodeURIComponent(m.name)));
    } catch (e) {
      fail("Couldn't remove " + m.name + ": " + e.message);
    }
    $("dialog").close();
    refresh();
  }) }, "Remove");
  openDialog("Remove " + m.name + "?", "",
    el("p", { class: "dialog-text" }, "Its daemon disconnects now. To add it back, run ",
      el("code", {}, "cdrop leave --force"), " and then ", el("code", {}, "cdrop join"), " on it."),
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), remove));
}

function confirmRemove(p) {
  const remove = el("button", { type: "button", class: "btn destructive", onclick: () => working(remove, async () => {
    try {
      await api("DELETE", inOrg("people/" + encodeURIComponent(p.id)));
    } catch (e) {
      fail("Couldn't remove " + p.name + ": " + e.message);
    }
    $("dialog").close();
    refresh();
  }) }, "Remove");
  openDialog("Remove " + p.name + "?", "",
    el("p", { class: "dialog-text" }, p.name + " will no longer see " + state.org + ". Machines they added stay in it."),
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), remove));
}

// confirmDo asks before a change to the org, and makes it on a yes. after runs once it is made; by
// default the page is redrawn.
function confirmDo(title, text, label, kind, does, after) {
  const go = el("button", { type: "button", class: "btn " + kind, onclick: () => working(go, async () => {
    try {
      await does();
    } catch (e) {
      $("dialog").close();
      return fail(sentence(e.message) + ".");
    }
    $("dialog").close();
    (after || refresh)();
  }) }, label);
  openDialog(title, "",
    el("p", { class: "dialog-text" }, text),
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
  return go;
}

function confirmRole(p, role) {
  const who = p.id === me.user.id ? "you" : p.name;
  const setRole = () => api("POST", inOrg("people/" + encodeURIComponent(p.id) + "/role"), { role });
  if (role === "owner") {
    return confirmDo("Make " + p.name + " an Owner?", "Owners approve changes, manage people and machines, and can delete the org.",
      "Make Owner", "primary", setRole);
  }
  confirmDo(p.id === me.user.id ? "Make Yourself a Member?" : "Make " + p.name + " a Member?",
    sentence(who) + " will no longer approve changes, choose owners, or remove people in " + state.org + ".", "Make Member", "primary", setRole);
}

function confirmLeave(owners) {
  const home = () => location.replace("/");
  const leave = () => api("POST", inOrg("leave"));
  if (state.role === "owner" && owners === 1 && state.people.length > 1) {
    return openDialog("Make Someone an Owner First", "",
      el("p", { class: "dialog-text" }, "You are the only owner of " + state.org + ". Make someone else an owner, then leave."),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "OK")));
  }
  const alone = state.people.length === 1
    ? " You are the only person in it: its machines keep running, and whoever next opens its console from one of them becomes its owner."
    : "";
  confirmDo("Leave " + state.org + "?", "You will no longer see " + state.org + ". Machines you added stay in it." + alone, "Leave", "destructive", leave, home);
}

function confirmDisconnect(i) {
  const word = i.server ? "Remove" : "Disconnect";
  confirmDo(word + " " + i.title + "?", "Agents in " + state.org + " stop reaching " + i.title + ".",
    word, "destructive", () => api("DELETE", inOrg("connections/" + encodeURIComponent(i.name))));
}

// Deleting an org takes typing its name: nothing brings it back.
$("delete-org-btn").addEventListener("click", () => {
  const name = state.org;
  const n = state.machines.length;
  const go = confirmDo("Delete " + name + "?",
    "This removes " + name + " for everyone. " + (n === 1 ? "Its machine stops working and its daemon disconnects" : "Its " + n + " machines stop working and their daemons disconnect")
      + ". Its people, invites, mods, connections, and activity are deleted. This can't be undone.",
    "Delete Org", "destructive", () => api("DELETE", inOrg("org"), { name }), () => location.replace("/"));
  const typed = el("input", { class: "input", id: "delete-org-name", autocomplete: "off", autocapitalize: "none", spellcheck: "false" });
  typed.addEventListener("input", () => { go.disabled = typed.value !== name; });
  go.disabled = true;
  go.closest(".actions").before(el("label", { class: "field" }, el("span", {}, "Type " + name + " to Confirm"), typed));
});

// ———— The intro: what the org's agents can do, shown once to someone new to the org ————

// CAPABILITIES are what agents in an org can do, each with a command that does it. mods is set for
// one that needs the server to run mods.
const CAPABILITIES = [
  { icon: "message", title: "Message Any Agent", command: "cdrop send TARGET \"…\"" },
  { icon: "help", title: "Ask a Question", command: "cdrop ask TARGET \"…\"" },
  { icon: "eye", title: "Read Any Agent", command: "cdrop read TARGET" },
  { icon: "file", title: "Send Files", command: "cdrop send TARGET \"…\" --file PATH" },
  { icon: "play", title: "Start Agents", command: "cdrop start claude --in tmux" },
  { icon: "hash", title: "Reach Your Team", command: () => teamCommand() },
  { icon: "terminal", title: "Add Commands", command: "cdrop deploy FILE", mods: true },
];

// teamCommand is how the org reaches its team through a connected extension.
function teamCommand() {
  const conn = (state.integrations || []).find((i) => i.front_picker) || (state.integrations || [])[0] || {};
  return conn.connected ? "cdrop send '#channel' \"…\"" : conn.setup || "cdrop extension list";
}

// startedOrg is whether the person looking started the org: its owner, and the first person in it.
function startedOrg() {
  if (!me.user || state.role !== "owner" || state.people.some((p) => p.id === me.user.id && p.managed)) return false;
  const first = state.people.reduce((a, p) => (!a || when(p.added_at) < when(a.added_at) ? p : a), null);
  return !!first && first.id === me.user.id;
}

// intro says what the org's agents can do, and offers what to do first: someone who started the org
// adds a machine and invites people; someone who joined one adds their machine.
function intro() {
  const started = startedOrg();
  const machines = state.machines.length;
  const lead = (started ? "You started " + state.org + ". " : me.user ? "You're in " + state.org + ". " : "") + "Its agents can:";
  const caps = CAPABILITIES.filter((c) => !c.mods || state.mods_on).map((c) =>
    el("li", { class: "cap" },
      el("span", { class: "cap-icon" }, icon(c.icon)),
      el("div", { class: "cap-text" }, el("strong", {}, c.title), el("code", {}, typeof c.command === "function" ? c.command() : c.command))));
  const go = (hash) => () => {
    $("dialog").close();
    location.hash = hash;
  };
  const add = el("button", { type: "button", class: "btn primary", onclick: () => addMachine(add) },
    me.user ? (started || !machines ? "Add a Machine" : "Add Your Machine") : "Invite a Machine");
  const other = started && !grantsOnly()
    ? el("button", { type: "button", class: "btn outline", onclick: go("#people") }, "Invite People")
    : el("button", { type: "button", class: "btn outline", onclick: go("#agents") }, "See the Agents");
  openDialog("Welcome to " + state.org, "",
    el("p", { class: "dialog-text" }, lead),
    el("ul", { class: "caps" }, caps),
    el("div", { class: "actions" }, other, add));
  $("dialog").classList.add("intro-dialog");
}
$("intro-open").addEventListener("click", () => { if (state) intro(); });

// maybeIntro shows the intro the first time someone opens an org they joined or started in the last
// week, once per browser. Anyone can open it again from the sidebar.
function maybeIntro() {
  if (!me.user || $("dialog").open) return;
  const key = "cd-intro:" + me.user.id + ":" + state.org;
  let seen = true;
  try {
    seen = localStorage.getItem(key) !== null;
    localStorage.setItem(key, "1");
  } catch {}
  const mine = state.people.find((p) => p.id === me.user.id);
  if (!seen && mine && Date.now() - when(mine.added_at) < 7 * 86400e3) intro();
}

async function signOut() {
  await api("DELETE", "session").catch(() => {});
  history.replaceState(null, "", "/");
  me.user = null;
  me.machine = "";
  signedOut("You're signed out.");
}
$("account-signout").addEventListener("click", signOut);
$("solo-signout").addEventListener("click", signOut);

start();
