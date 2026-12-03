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

const KINDS = { claude: "Claude Code", codex: "Codex", pi: "Pi", opencode: "OpenCode", muse: "Muse Code", agy: "Antigravity" };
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

const DOCS = "https://docs.contextdrop.dev/";
const NEW_ORG = "+"; // the approval page's "New Org" choice; no org name starts with it

// What each connection does, its mark, and the commands agents run once it is on, beside what the
// server says of its state.
const CONNECTIONS = {
  Slack: {
    about: "Agents message people in channels, DMs, and threads, and the reply arrives as their next prompt.", logo: "slack", docs: DOCS + "slack",
    does: ["Agents post in a channel, a DM, or a thread.", "A reply in the thread goes back to the agent that asked.", "Other channel messages are never pushed. Agents read them when they matter."],
    runs: [["Post in a channel", "context-drop reply '#deploys' 'v2 is ready. Ship to prod?'"], ["DM a person", "context-drop reply @sam 'Which region for the bucket?'"]],
  },
  Linear: {
    about: "Agents comment on issues, and later comments on those issues arrive as their next prompt.", logo: "linear", docs: DOCS + "linear",
    does: ["Agents comment on an issue.", "A later comment goes back to every agent that commented there.", "Comments on other issues are never pushed."],
    runs: [["Comment on an issue", "context-drop reply linear:ENG-123 'Fixed in #412. OK to close?'"], ["Read an issue's comments", "context-drop linear read ENG-123"]],
  },
  "Chiefs of Staff": {
    about: "Agents on the server that are always on, for the org or for one person. People message them on Slack, and they answer with their own tools.", logo: "pi", docs: DOCS + "chief-of-staff",
    does: ["A DM to the app, or a mention, goes to a chief of staff when no agent is waiting on that person.", "Each one reads and messages only the machines, people, and channels it was given."],
    runs: [["Make one for the org", "context-drop chief create ops"], ["Make your own", "context-drop chief create mine --personal"]],
    stop: "Remove", off: "Every chief of staff in the org is removed, with its conversation and its computer.",
  },
};

const PAGES = { agents: "Agents", messages: "Messages", machines: "Machines", people: "People", connections: "Connections", activity: "Activity", "org-settings": "Settings", settings: "Personal Settings" };

// The Messages page lives in chat.js, which fills these in: render runs when the org is redrawn, page
// when the page on screen changes, and reset when the session ends.
const chatHooks = { render() {}, page() {}, reset() {} };

// Whose messages a machine's agents take, as its daemon chose.
const ACCEPTS = { org: "Anyone in the Org", mine: "Its Owner's Machines", none: "Nobody" };

const open = new Map(); // open agent ID → its messages row, kept across refreshes
let me = null; // who is looking: a person or a machine's session, their orgs, and how people sign in
let org = ""; // the org on screen
let state = null;

// On a tailnet the connection is the sign-in: there is no session, and machines join by their device.
// With grants_only, the tailnet's policy alone says who is in which org.
const onTailnet = () => !!(me && me.tailnet);
const grantsOnly = () => !!(me && me.grants_only);
const POLICY = "the tailnet policy";

// inOrg names the org on a person's calls; a machine's session is for one org already.
const inOrg = (path) => (me.user ? path + "?org=" + encodeURIComponent(org) : path);
const dashboard = (id) => "/?org=" + encodeURIComponent(id);

// ———— Screens ————

// solo shows one of the one-off screens: sign in, create, join, approve, or a message.
function solo(id) {
  show("app", false);
  show("solo", true);
  for (const v of ["signin", "create", "join", "device", "approve", "authorize", "message"]) show(v, v === id);
  show("solo-error", false);
  show("solo-who", !!(me && me.user) && id !== "signin");
  if (me && me.user) $("solo-name").textContent = me.user.email + (onTailnet() ? " through Tailscale" : "");
  show("solo-signout", !onTailnet());
  $("solo-signout").previousElementSibling.hidden = onTailnet();
}

// page is the app's page the address names. What follows a slash is the page's own: a conversation.
function page() {
  const p = location.hash.slice(1).split("/")[0];
  if ((p === "people" || p === "settings") && !me.user) return "agents";
  // Org settings change what only owners may; everyone else has no such page.
  if (p === "org-settings" && (!state || state.role !== "owner")) return "agents";
  return PAGES[p] ? p : "agents";
}

function showPage() {
  const p = page();
  for (const id of Object.keys(PAGES)) show("v-" + id, id === p);
  for (const a of document.querySelectorAll(".nav-item[data-view]")) {
    if (a.getAttribute("data-view") === p) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  if (state) document.title = PAGES[p] + " · " + state.org + " · context-drop";
  if (p === "activity" && state) loadActivity();
  // Messages fills the window and scrolls inside itself.
  $("content").classList.toggle("fill", p === "messages");
  if (state) chatHooks.page(p === "messages");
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
async function copyText(text, node, done) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    // No clipboard over plain HTTP: select the text so the person can copy it.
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
  const command = /^(context-drop|curl) /.test(text);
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
const agentHarness = (kind) => KINDS[kind] || kind;
const agentStatus = (a) => STATUSES[a.status] ? a.status : "unknown";
const agentFilters = {
  "agents-machine": [agentMachine, (name) => name],
  "agents-harness": [(a) => a.kind, agentHarness],
  "agents-status": [agentStatus, (key) => STATUSES[key]],
};

function agentMatches() {
  const query = $("agents-search").value.trim().toLowerCase();
  const words = query ? query.split(/\s+/) : [];
  const filters = Object.entries(agentFilters).map(([id, [key]]) => [$(id).value, key]);
  return (a) => {
    if (!filters.every(([value, key]) => !value || key(a) === value)) return false;
    if (!words.length) return true;
    const text = [a.id, agentMachine(a), a.kind, agentHarness(a.kind), STATUSES[agentStatus(a)],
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
  }
}

function clearAgentFilters() {
  for (const id of ["agents-search", ...Object.keys(agentFilters)]) $(id).value = "";
}

function bindAgentFilters() {
  for (const id of Object.keys(agentFilters)) pageSelect($(id));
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

function agentRow(a) {
  const isOpen = open.has(a.id);
  const toggle = el("button", { type: "button", class: "icon-btn sm", "data-agent": a.id, "aria-expanded": String(isOpen), "aria-label": "Messages from " + a.id,
    onclick: (e) => { e.stopPropagation(); toggleAgent(a.id); } }, icon("chevron"));
  if (isOpen) toggle.setAttribute("aria-controls", open.get(a.id).id);
  // The machine is named once, in its group's heading; a row shows only what the agent is.
  const harness = el("span", { class: "agent-harness", "aria-hidden": "true" }, agentLogo(a.kind));
  return el("tr", {
    class: "agent" + (a.role === "main" ? "" : " sub") + (isOpen ? " open" : ""),
    // Dragging to select an ID is not a click on the row.
    onclick: (e) => {
      const sel = getSelection();
      if (sel.isCollapsed || !e.currentTarget.contains(sel.anchorNode)) toggleAgent(a.id);
    },
  },
    el("td", { title: agentHarness(a.kind) + " · " + a.id }, el("div", { class: "agent-id" }, toggle, harness, el("span", { class: "sr-only" }, agentHarness(a.kind)), el("span", { class: "id" }, a.id))),
    el("td", {}, status(a.status)),
    el("td", { class: "muted agent-active" }, ago(when(a.last_active))),
    el("td", { class: "path", title: a.cwd }, shortPath(a.cwd)),
    el("td", { title: a.name || "" }, a.agent_type || a.name || ""),
  );
}

function renderAgents(loadTranscripts = true) {
  const focused = document.activeElement?.dataset.agent;
  // A subagent shows while it is recent; finished ones would bury the sessions people care about.
  const now = Date.now();
  const eligible = state.agents.filter((a) => a.role === "main" || open.has(a.id) || now - when(a.last_active) < 3600e3);
  const ids = new Set(eligible.map((a) => a.id));
  for (const id of open.keys()) if (!ids.has(id)) open.delete(id);
  updateAgentFilters(eligible);
  const shown = eligible.filter(agentMatches());
  const filtered = !!$("agents-search").value.trim() || Object.keys(agentFilters).some((id) => $(id).value);
  show("agents-filters", eligible.length > 0 || filtered);
  // The count shows only while a search or filter hides some agents; each group names its own.
  show("agents-summary", filtered);
  show("agents-clear", filtered);
  const count = (filtered ? shown.length + " of " + eligible.length : shown.length) + (eligible.length === 1 ? " agent" : " agents");
  if ($("agents-count").textContent !== count) $("agents-count").textContent = count;
  show("agents-panel", shown.length > 0);
  show("agents-empty", shown.length === 0);
  if (!shown.length) {
    if (filtered) fillEmpty("agents-empty", "filtered", el("h3", {}, "No matching agents"), el("p", {}, "Try a different search or clear the filters."));
    else renderAgentsEmpty();
  }

  const groups = new Map();
  const working = (a) => Number(a.status === "working");
  const active = (a) => when(a.last_active) || 0;
  for (const a of shown) {
    const name = agentMachine(a);
    if (!groups.has(name)) groups.set(name, { name, rows: [], working: 0, latest: 0 });
    const group = groups.get(name);
    group.rows.push(a);
    group.working += working(a);
    group.latest = Math.max(group.latest, active(a));
  }
  const panel = $("agents-panel");
  const cards = new Map([...panel.children].map((card) => [card.dataset.machine, card]));
  const machines = new Map(state.machines.map((machine) => [machine.name, machine]));
  const ordered = [...groups.values()].sort((a, b) => Number(b.working > 0) - Number(a.working > 0) || b.latest - a.latest || a.name.localeCompare(b.name));
  sync(panel, ordered.map(({ name, rows, working: running }) => {
    const card = cards.get(name) || el("div", { class: "agent-card", "data-machine": name }, $("agents-table-template").content.cloneNode(true));
    const machine = machines.get(name);
    const face = card.querySelector(".agent-group-avatar");
    const faceKey = JSON.stringify([machine && machine.photo, machine && machine.photo_source]);
    if (face.dataset.key !== faceKey) {
      face.dataset.key = faceKey;
      face.replaceChildren((machine && window.machineAvatar?.(machine, "agent-group-photo")) || icon("monitor", "icon agent-group-photo"));
    }
    card.querySelector(".agent-group-name").textContent = name;
    card.querySelector(".agent-group-detail").textContent = rows.length + (rows.length === 1 ? " agent" : " agents") + (running ? " · " + running + " working" : "");
    card.querySelector("table").setAttribute("aria-label", "Agents on " + name);
    rows.sort((a, b) => working(b) - working(a) || active(b) - active(a) || a.id.localeCompare(b.id));
    sync(card.querySelector("tbody"), rows.flatMap((a) => [agentRow(a), ...(open.has(a.id) ? [open.get(a.id)] : [])]));
    return card;
  }));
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

// joinSteps are what a new machine runs. A person's machines ask for approval; a machine's session
// hands out an invite instead.
function joinSteps() {
  if (me.user) {
    return [el("ol", { class: "steps-list copies" },
      el("li", {}, step(1, "Install context-drop", state.install_command)),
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
      el("div", { class: "copies" }, copyRow("context-drop daemon status")));
  }
  fillEmpty("agents-empty", "idle",
    el("h3", {}, "No Agents Running"),
    el("p", {}, "Start one in a shared folder."),
    agentChips());
}

// showAgent opens the Agents page on one agent's transcript.
function showAgent(id) {
  const agent = state.agents.find((a) => a.id === id);
  if (!agent) return;
  if (!agentMatches()(agent)) clearAgentFilters();
  if (!open.has(id)) toggleAgent(id);
  else renderAgents();
  location.hash = "#agents";
  requestAnimationFrame(() => agentToggle(id)?.closest("tr").scrollIntoView({ block: "center" }));
}

function toggleAgent(id) {
  if (open.has(id)) open.delete(id);
  else open.set(id, el("tr", { class: "transcript", id: "transcript-" + encodeURIComponent(id) }, el("td", { colspan: "5" }, el("div", { class: "entries" }, el("p", { class: "muted", role: "status" }, "Loading…")))));
  renderAgents();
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
  const box = row.firstChild.firstChild;
  // Stay on the newest message unless the reader scrolled up.
  const follow = row.seen === undefined || box.scrollHeight - box.scrollTop - box.clientHeight < 24;
  row.seen = seen;
  box.replaceChildren(...(note ? [el("p", { class: "muted" }, note)] : transcript(entries)));
  if (follow) box.scrollTop = box.scrollHeight;
}

// transcript draws an agent's entries as `context-drop read` prints them: each message in full, and each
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

function renderTiles() {
  const mains = state.agents.filter((a) => a.role === "main");
  const count = (s) => mains.filter((a) => a.status === s).length;
  const blocked = count("blocked");
  const tile = (id, value, detail, warn) => {
    $(id).textContent = String(value);
    $(id + "-d").textContent = detail;
    $(id + "-d").classList.toggle("warn", !!warn);
  };
  tile("t-agents", mains.length, count("idle") + " idle");
  tile("t-working", count("working"), blocked + " blocked", blocked > 0);
  tile("t-machines", state.machines.filter((m) => m.online).length, "of " + state.machines.length);
  $("n-agents").textContent = mains.length || "";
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
        ? el("button", { type: "button", class: "btn ghost sm", onclick: () => confirmRemoveMachine(m) }, "Remove") : null) : null,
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
      el("td", { class: "num" }, el("button", { type: "button", class: "btn ghost sm", onclick: (e) => revokeInvite(i, e.currentTarget) }, "Revoke")),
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
function renderPeople() {
  show("nav-people", !!me.user);
  if (!me.user) return;
  show("invite-people", !grantsOnly());
  // The rows are rebuilt only when they change, so a refresh doesn't take a button out from under a
  // pointer or the keyboard.
  const drawn = JSON.stringify([state.org, state.role, me.user.id, state.people]);
  if (drawn !== peopleDrawn) {
    peopleDrawn = drawn;
    $("people-rows").replaceChildren(...state.people.map((p) =>
      el("tr", {},
        el("td", { class: "person-td" }, el("div", { class: "person-cell" },
          personAvatar(p),
          el("div", { class: "person-text" },
            el("div", { class: "person-line" }, el("span", { class: "clip" }, p.name), p.id === me.user.id ? el("span", { class: "chip" }, "You") : null),
            el("div", { class: "person-email clip", title: p.email }, p.email)))),
        roleCell(p),
        el("td", { class: "num acts" }, personAction(p)),
      )));
  }
  renderInvites("person-invites", "person-invite-rows", (i) => i.kind === "person");
  show("delete-org", state.role === "owner");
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
  let page;
  try {
    const after = before ? (me.user ? "&" : "?") + "before=" + encodeURIComponent(before) : "";
    page = await api("GET", inOrg("activity") + after);
  } catch (e) {
    return fail("Couldn't load the activity: " + e.message);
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

// who shows an agent's ID in mono, and anyone else's name as written.
const who = (name) => (name.includes("/") ? el("span", { class: "id" }, name) : name);

// CHANGES are what a machine asks an owner to approve: the words for each, and how it joins the org's name.
const CHANGES = {
  "slack.connect": ["connect Slack", " to "], "slack.disconnect": ["disconnect Slack", " from "],
  "linear.connect": ["connect Linear", " to "], "linear.disconnect": ["disconnect Linear", " from "],
  "mod.deploy": ["deploy the mod ", " to "], "machine.remove": ["remove ", " from "],
  "chief.create": ["make a chief of staff", " for "], "chief.edit": ["change a chief of staff", " for "],
  "chief.remove": ["remove a chief of staff", " from "],
  "org.delete": ["delete the org ", ""], // its subject is the org already
};

// change says what a machine asked to do, as the parts of a sentence; with an org, where.
function change(action, subject, where) {
  const [words, to] = CHANGES[action] || [action + " ", " in "];
  const what = action === "mod.deploy" ? el("code", {}, subject) : subject;
  return [words, subject ? what : null, where && to ? to + where : null];
}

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
    case "connection.added": return [a, " connected ", t, e.detail ? " (" + e.detail + ")" : ""];
    case "connection.removed": return [a, " disconnected ", t];
    case "personal.added": return [a, " connected ", t, el("span", { class: "chip" }, accessName(e.detail))];
    case "personal.changed": return [a, " changed ", t, " to ", el("span", { class: "chip" }, accessName(e.detail))];
    case "personal.removed": return [a, " disconnected ", t];
    case "message": {
      const [how, failed] = e.detail.split(": ");
      const label = { send: "Message", ask: "Question", reply: "Reply" }[how] || sentence(how);
      return [a, " → ", t, el("span", { class: "chip" }, label),
        failed === "forbidden" ? el("span", { class: "chip refused" }, "Refused") : failed ? el("span", { class: "chip" }, "Not Delivered") : null];
    }
  }
  return [a, " ", e.event, " ", t];
}

// openConnection is the connection the address names (#connections/slack), else the first.
function openConnection(list) {
  const named = (location.hash.slice(1).split("/")[1] || "").split("=")[0];
  return list.find((i) => encodeURIComponent(i.name) === named) || list[0];
}

// The Connections page: every connection on the left, the open one on the right.
function renderIntegrations() {
  const list = state.integrations;
  show("integrations", list.length > 0);
  show("conn-empty", list.length === 0);
  $("n-conn").textContent = list.filter((i) => i.connected).length || "";
  const box = $("integrations");
  if (!list.length) return;
  const at = openConnection(list);
  // Redrawn only when something changed, so a copy in progress keeps its state.
  const key = JSON.stringify([list, state.role, at.name]);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  const owner = state.role === "owner";
  const mark = (i) => (CONNECTIONS[i.title] || {}).logo;
  const picks = el("nav", { class: "conn-list", "aria-label": "Connections" }, list.map((i) => {
    const a = el("a", { class: "conn-pick" + (i.connected ? " on" : ""), href: "#connections/" + encodeURIComponent(i.name) },
      mark(i) ? icon(mark(i), "conn-logo") : null, el("span", { class: "clip" }, i.title),
      el("span", { class: "dot" }), el("span", { class: "sr-only" }, i.connected ? "Connected" : "Not Connected"));
    if (i === at) a.setAttribute("aria-current", "true");
    return a;
  }));
  box.replaceChildren(picks, connection(at, owner));
}

// connection is everything about one connection: what it is, its state, and what to do next.
function connection(i, owner) {
  const known = CONNECTIONS[i.title] || {};
  const out = (href, text) => el("a", { class: "btn outline sm", href, target: "_blank", rel: "noopener noreferrer" }, text, icon("out"));
  const block = (label, ...nodes) => el("div", { class: "conn-block" }, label ? el("h3", { class: "conn-label" }, label) : null, ...nodes);
  const connect = oneClick(i) ? el("button", { type: "button", class: "btn primary sm", onclick: () => connectIntegration(i, connect) }, i.connected ? "Install App" : "Connect " + i.title) : null;
  const top = el("div", { class: "conn-top" },
    known.logo ? el("span", { class: "conn-mark" }, icon(known.logo, "conn-logo")) : null,
    el("div", { class: "conn-name" }, el("h2", {}, i.title), i.connected ? status("online", "Connected") : status("offline", "Not Connected")),
    el("div", { class: "conn-acts" },
      known.docs ? out(known.docs, "Docs") : null,
      i.link ? out(i.link, i.link_text || "Open") : null,
      i.connected ? null : connect));
  const about = known.about ? el("p", { class: "conn-about" }, known.about) : null;
  // What the server lists about it, then when it was connected and by whom; an older server says it
  // all in one line.
  const listed = (i.facts || []).map((f) => [f.label, f.value]);
  if (listed.length && i.since) listed.push(["Connected", day(i.since) + (i.by ? " by " + i.by : "")]);
  const facts = listed.length
    ? el("div", { class: "rows" }, listed.map(([label, value]) => el("div", { class: "row" }, el("span", { class: "faint" }, label), el("strong", {}, value))))
    : i.detail ? el("p", { class: "conn-line" }, i.detail) : null;
  if (!i.connected) {
    return el("div", { class: "conn-open" }, top, about,
      known.does ? el("ul", { class: "conn-does" }, known.does.map((d) => el("li", {}, icon("check"), d))) : null,
      facts,
      i.setup ? block(connect ? "Or From a Terminal" : "Connect From a Terminal", copyRow(i.setup)) : null);
  }
  // Connected, with something still to run: the server's sentence says what for.
  const next = !i.setup ? null : el("div", { class: "conn-next" },
    el("p", {}, i.setup_note || "One step is left."),
    connect, copyRow(i.setup, connect ? "Or from a terminal" : ""));
  return el("div", { class: "conn-open" }, top, about, next, facts,
    known.runs ? block("What Agents Run", ...known.runs.map(([label, command]) => copyRow(command, label))) : null,
    owner ? el("div", { class: "conn-off" },
      el("p", {}, "Disconnecting stops agents in " + state.org + " from reaching " + i.title + "."),
      el("button", { type: "button", class: "btn outline sm danger", onclick: () => confirmDisconnect(i) }, "Disconnect " + i.title)) : null);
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
  const back = /^#connections\/(\w+)=(\w+)$/.exec(location.hash);
  if (!back) return null;
  const [, name, outcome] = back;
  history.replaceState(null, "", location.pathname + location.search + "#connections/" + name);
  if (outcome === "connected") return null;
  return () => {
    const i = state.integrations.find((x) => x.name === name);
    const title = i ? i.title : "The connection";
    openDialog(title + " Not Connected", "",
      el("p", { class: "dialog-text" }, (CONNECT_REFUSED[outcome] || CONNECT_REFUSED.failed)(title)),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "OK")));
  };
}

// How much a personal agent may do in the org, least to most: what the server calls each level, its
// name, and what it lets the agent do.
const ACCESS = [
  ["read:mine", "Read My Agents", "Reads only the agents on machines you added."],
  ["read", "Read Everything", "Reads every agent in the org."],
  ["send:mine", "Message My Agents", "Reads every agent. Messages only the ones on machines you added."],
  ["send", "YOLO", "Reads every agent and messages any of them."],
];
const accessRank = (level) => ACCESS.findIndex((a) => a[0] === level);
const accessName = (level) => (ACCESS[accessRank(level)] || [0, level])[1];

// accessChoices is the four levels to choose from, with chosen picked; value() is the one picked.
function accessChoices(group, chosen) {
  const node = el("fieldset", { class: "choices" }, el("legend", { class: "sr-only" }, "What It May Do"),
    ACCESS.map(([level, name, about]) => {
      const radio = el("input", { type: "radio", name: group, value: level });
      radio.checked = level === chosen;
      return el("label", { class: "choice" }, radio, el("span", {}, el("strong", {}, name), el("span", {}, about)));
    }));
  return { node, value: () => node.querySelector("input:checked").value };
}

// renderPersonal draws the personal agents: the address an assistant connects to, a way to make a
// link for one that browses instead, and the ones connected. A person sees their own; an owner
// sees everyone's.
function renderPersonal() {
  const list = state.personal_agents || [];
  const box = $("personal");
  // Redrawn only when something changed, so a copy in progress and an open select keep their state.
  const key = JSON.stringify([state.org, state.mcp_url, list.map((p) => [p.id, p.name, p.access, p.by, Math.floor((p.used || 0) / 60e3)])]);
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  const rows = list.map((p) => {
    // Someone else's assistant can be given less by an owner; only its person gives it more.
    const levels = ACCESS.filter(([level]) => p.mine || accessRank(level) <= accessRank(p.access));
    const pick = el("select", { "aria-label": "What " + p.name + " May Do", onchange: () => setAccess(p, pick) },
      levels.map(([level, name]) => el("option", { value: level }, name)));
    pick.value = p.access;
    return el("tr", {},
      el("td", { class: "name-cell" }, p.name, p.link ? el("span", { class: "chip" }, "Link") : null),
      levels.length > 1 ? el("td", {}, el("label", { class: "select sm" }, pick, icon("down"))) : el("td", { class: "muted" }, accessName(p.access)),
      el("td", { class: "muted wide" }, p.mine ? "You" : p.by),
      el("td", { class: "muted wide" }, p.used ? "Used " + since(p.used) : "Never Used"),
      el("td", { class: "num" }, el("button", { type: "button", class: "btn ghost sm", onclick: () => confirmDisconnectPersonal(p) }, "Remove")));
  });
  box.replaceChildren(el("div", { class: "conn" },
    el("div", { class: "conn-head" },
      icon("bot", "icon conn-logo"),
      el("h2", {}, "Personal Agents"),
      el("div", { class: "conn-links" },
        el("a", { class: "docs", href: DOCS + "personal-agents", target: "_blank", rel: "noopener noreferrer" }, "Docs", icon("out")),
        el("button", { type: "button", class: "btn ghost sm", onclick: newPersonalLink }, "New Link"))),
    el("p", { class: "conn-about" }, "Muse, Claude, and other assistants, connected as you. You choose what each one reads and whether it messages agents."),
    copyRow(state.mcp_url, "Add this as a connector in your assistant, then approve it here"),
    rows.length ? el("table", { class: "personal" }, el("tbody", {}, rows)) : null));
}

function setAccess(p, pick) {
  const access = pick.value;
  pick.value = p.access; // it shows the change once it is made
  const change = () => api("POST", inOrg("personal/" + encodeURIComponent(p.id)), { access });
  // Letting it message agents, or more agents, takes a yes.
  if (access.startsWith("send") && accessRank(access) > accessRank(p.access)) {
    return confirmDo("Let " + p.name + " " + (access === "send" ? "Message Any Agent?" : "Message Your Agents?"),
      "A message becomes an agent's next prompt, and agents act on it. " + p.name + " sends them as you.", "Let It Message", "primary", change);
  }
  change().catch((e) => fail("Couldn't change " + p.name + ": " + e.message)).then(refresh);
}

function confirmDisconnectPersonal(p) {
  confirmDo("Remove " + p.name + "?", p.name + " stops seeing " + state.org + (p.link ? ". Its link stops working." : ". Connect it again from the app."),
    "Remove", "destructive", () => api("DELETE", inOrg("personal/" + encodeURIComponent(p.id))));
}

// newPersonalLink makes a link for an assistant that works a browser instead of taking connectors.
// The link is shown once.
function newPersonalLink() {
  const name = el("input", { class: "input", id: "link-name", placeholder: "Instinct", maxlength: "40", autocomplete: "off" });
  const access = accessChoices("link-access", "read");
  const make = el("button", { type: "submit", class: "btn primary" }, "Make Link");
  const form = el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    working(make, async () => {
      let link;
      try {
        link = await api("POST", inOrg("personal"), { name: name.value, access: access.value() });
      } catch (err) {
        $("dialog").close();
        return fail("Couldn't make a link: " + err.message);
      }
      openDialog("Link for " + (name.value.trim() || "Your Assistant"), "",
        copyRow(link.url),
        note("Send it to your assistant and say it shows your coding agents. It is shown once, and anyone with it can do what you chose."),
        el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "Done")));
      refresh();
    });
  } },
    el("label", { class: "field" }, el("span", {}, "Name"), name),
    access.node,
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), make));
  openDialog("New Link", "For an assistant that browses instead of taking connectors, such as Instinct. It opens a page that shows your agents.", form);
  name.focus();
}

function render() {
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
  renderPersonal();
  renderIntegrations();
  myPhoto();
  showWho();
  chatHooks.render();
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
  if ($("dialog").open) $("dialog").close();
  document.title = (onTailnet() ? "Open From Your Tailnet" : "Sign In") + " · context-drop";
  const logins = me ? me.logins : [];
  $("signin-why").textContent = why || "";
  show("signin-why", !!why);
  show("signin-logins", logins.length > 0);
  show("signin-machine", logins.length === 0);
  show("signin-sub", logins.length === 0);
  if (!logins.length) $("signin-machine").replaceChildren(copyRow("context-drop web"));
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
    fail("Couldn't reach the server: " + e.message);
  }
}

// machineSignIn trades the sign-in token `context-drop web` put in the address for a session, taking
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
    return e.status === 401 ? "This sign-in link was used or has expired. Run context-drop web again." : sentence(e.message) + ".";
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

// joinView answers an invite link: someone already in the org goes straight to it.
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

// deviceView asks the person to approve the machine a `context-drop join` code is for.
async function deviceView(code) {
  const gone = () => message("Code Expired", "This request expired or was already answered. Run context-drop join on the machine again.");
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
      message("Request Cancelled", "Nothing was added. Run context-drop join on the machine to ask again.", "Open the Console", orgs.length ? "/" : "");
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
  const owner = req.role === "owner";
  $("approve-text").replaceChildren(req.machine, " wants to ", ...change(req.action, req.subject || "", req.org).filter(Boolean), ".");
  $("approve-code").textContent = code.toUpperCase();
  $("approve-machine").textContent = req.machine;
  $("approve-org").textContent = req.org;
  $("approve-ip").textContent = req.ip || "Unknown";
  $("approve-when").textContent = since(req.requested);
  // Someone else may have started it, hoping an owner approves without checking.
  show("approve-warning", owner && !!req.other_network);
  show("approve-delete", req.action === "org.delete");
  show("approve-owners", !owner);
  $("approve-owners").textContent = "Only an owner of " + req.org + " can approve this: " + list(req.owners, "or") + ".";
  show("approve-yes", owner);
  show("approve-no", owner);
  document.title = "Approve a Change · context-drop";

  const decide = (button, approve) => working(button, async () => {
    try {
      await api("POST", "approval", { code, approve });
      if (approve && req.action === "org.delete") message("Deletion Approved", req.machine + " deletes " + req.org + " now. Check the terminal there.");
      else if (approve) message("Change Approved", "It goes ahead on " + req.machine + " now. Check the terminal there.", "Open " + req.org, dashboard(req.org));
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

// authorizeView asks the person to connect the app that sent them here (an assistant adding
// context-drop as a connector) to one of their orgs, then sends them back to it.
async function authorizeView() {
  let req;
  try {
    req = await api("GET", "oauth" + location.search);
  } catch (e) {
    return message("Can't Connect This App", sentence(e.message) + ".", "Open the Console", "/");
  }
  const orgs = me.orgs.map((o) => o.id);
  if (!orgs.length && grantsOnly()) return message("You're in No Org Yet", "Your tailnet's policy says who is in each org. Ask whoever runs it to add you.");
  if (!orgs.length) return message("No Org Yet", "Create an org, then connect " + req.app + " again.", "Create an Org", "/new");
  const pick = $("authorize-org");
  let last = "";
  try { last = localStorage.getItem("cd-org"); } catch {}
  pick.replaceChildren(...orgs.map((id) => el("option", { value: id }, id)));
  pick.value = orgs.includes(last) ? last : orgs[0];
  show("authorize-pick", orgs.length > 1);
  show("authorize-one", orgs.length === 1);
  $("authorize-one").textContent = orgs[0];
  $("authorize-title").textContent = "Connect " + req.app;
  $("authorize-text").textContent = "Choose what " + req.app + " may do in your org.";
  $("authorize-app").textContent = req.app;
  $("authorize-back").textContent = req.returns_to;
  // It starts on what the app asked for; what the person picks is what the app gets.
  const access = accessChoices("authorize-access", req.access);
  $("authorize-access").replaceChildren(access.node);
  document.title = "Connect " + req.app + " · context-drop";

  const decide = (button, approve) => working(button, async () => {
    try {
      const params = Object.fromEntries(new URLSearchParams(location.search));
      const res = await api("POST", "oauth", { ...params, org: pick.value, access: access.value(), approve });
      // An app on this computer takes it from here without the page going anywhere.
      message(approve ? req.app + " Is Connected" : "Not Connected", "Go back to " + req.app + ".");
      location.assign(res.redirect);
    } catch (e) {
      $("authorize-error").textContent = sentence(e.message) + ".";
      show("authorize-error", true);
    }
  });
  $("authorize-form").addEventListener("submit", (e) => {
    e.preventDefault();
    decide($("authorize-yes"), true);
  });
  $("authorize-no").addEventListener("click", () => decide($("authorize-no"), false));
  solo("authorize");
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

async function start() {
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
  if (path === "/oauth/authorize") return authorizeView();
  if (me.user && !me.orgs.length && grantsOnly()) return message("You're in No Org Yet", policy);
  if (me.user && (path === "/new" || !me.orgs.length) && !grantsOnly()) return createView();
  const refused = connectReturned();
  pickOrg();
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
    return openDialog("Add a Machine", "Run these on the new machine.",
      el("ol", { class: "steps-list" },
        el("li", {}, step(1, "Install context-drop", state.install_command)),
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
      el("code", {}, "context-drop leave --force"), " and then ", el("code", {}, "context-drop join"), " on it."),
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), remove));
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
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), remove));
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
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), go));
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
  const known = CONNECTIONS[i.title] || {};
  const stop = known.stop || "Disconnect";
  confirmDo((known.stop ? stop + " the " : stop + " ") + i.title + "?", known.off || "Agents in " + state.org + " stop reaching " + i.title + ".",
    stop, "destructive", () => api("DELETE", inOrg("connections/" + encodeURIComponent(i.name))));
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
  { icon: "message", title: "Message Any Agent", command: "context-drop send TARGET \"…\"" },
  { icon: "help", title: "Ask a Question", command: "context-drop send --ask TARGET \"…\"" },
  { icon: "eye", title: "Read Any Agent", command: "context-drop read TARGET" },
  { icon: "file", title: "Send Files", command: "context-drop send TARGET \"…\" --file PATH" },
  { icon: "play", title: "Start Agents", command: "context-drop start claude --in tmux" },
  { icon: "hash", title: "Reach Your Team", command: "context-drop slack setup" },
  { icon: "terminal", title: "Add Commands", command: "context-drop deploy FILE", mods: true },
];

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
      el("div", { class: "cap-text" }, el("strong", {}, c.title), el("code", {}, c.command))));
  const go = (hash) => () => {
    $("dialog").close();
    location.hash = hash;
  };
  const add = el("button", { type: "button", class: "btn primary", onclick: () => addMachine(add) },
    me.user ? (started || !machines ? "Add a Machine" : "Add Your Machine") : "Invite a Machine");
  const other = started && !grantsOnly()
    ? el("button", { type: "button", class: "btn outline", onclick: go("#people") }, "Invite People")
    : el("button", { type: "button", class: "btn ghost", onclick: go("#agents") }, "See the Agents");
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
