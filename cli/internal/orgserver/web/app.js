"use strict";

// Every call carries the header the server requires, so another site can't act with this session.
async function api(method, path, body) {
  const res = await fetch("/web/api/" + path, {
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
function icon(name) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS(ns, "use");
  use.setAttribute("href", "#i-" + name);
  svg.append(use);
  return svg;
}

const $ = (id) => document.getElementById(id);
const show = (id, on) => { $(id).hidden = !on; };
const sentence = (s) => s.charAt(0).toUpperCase() + s.slice(1);
const plural = (n, word) => n + " " + word + (n === 1 ? "" : "s");
const day = (t) => new Date(t).toLocaleDateString([], { month: "short", day: "numeric" });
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

function fail(message) {
  $("error").textContent = message;
  show("error", true);
}

const KINDS = { claude: "Claude Code", codex: "Codex", pi: "Pi", opencode: "OpenCode" };
const STATUSES = { working: "Working", idle: "Idle", blocked: "Blocked", unknown: "Unknown", offline: "Offline", online: "Online" };

function status(kind, label) {
  const k = STATUSES[kind] ? kind : "unknown";
  return el("span", { class: "status st-" + k }, el("span", { class: "dot" }), label || STATUSES[k]);
}

const open = new Map(); // open agent ID → its messages row, kept across refreshes
let state = null;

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

function renderAgents() {
  // A subagent shows while it is recent; finished ones would bury the sessions people care about.
  const recent = (a) => a.role === "main" || open.has(a.id) || Date.now() - when(a.last_active) < 3600e3;
  const shown = state.agents.filter(recent);
  for (const id of open.keys()) if (!shown.some((a) => a.id === id)) open.delete(id);
  show("agents-table", shown.length > 0);
  show("no-agents", shown.length === 0);

  const focused = document.activeElement && document.activeElement.getAttribute("data-agent");
  const rows = [];
  for (const a of shown) {
    const isOpen = open.has(a.id);
    const toggle = el("button", { type: "button", class: "icon-btn sm", "data-agent": a.id, "aria-expanded": String(isOpen), "aria-label": "Messages from " + a.id }, icon("chevron"));
    rows.push(el("tr", {
      class: "agent" + (a.role === "main" ? "" : " sub") + (isOpen ? " open" : ""),
      // Dragging to select an ID is not a click on the row.
      onclick: (e) => {
        const sel = getSelection();
        if (sel.isCollapsed || !e.currentTarget.contains(sel.anchorNode)) toggleAgent(a.id);
      },
    },
      el("td", { title: a.id }, el("div", { class: "agent-id" }, toggle, el("span", { class: "chip" }, KINDS[a.kind] || a.kind), el("span", { class: "id" }, a.id))),
      el("td", {}, status(a.status)),
      el("td", { class: "muted" }, ago(when(a.last_active))),
      el("td", { class: "path", title: a.cwd }, shortPath(a.cwd)),
      el("td", { title: a.name || "" }, a.agent_type || a.name || ""),
    ));
    if (isOpen) rows.push(open.get(a.id));
  }
  sync($("agents"), rows);
  if (focused) {
    const again = [...$("agents").querySelectorAll("[data-agent]")].find((b) => b.getAttribute("data-agent") === focused);
    // Without scrolling: the reader may have moved on down the page.
    if (again) again.focus({ preventScroll: true });
  }
  for (const id of open.keys()) loadMessages(id);
}

function toggleAgent(id) {
  if (open.has(id)) open.delete(id);
  else open.set(id, el("tr", { class: "transcript" }, el("td", { colspan: "5" }, el("div", { class: "entries" }, el("p", { class: "muted" }, "Loading…")))));
  renderAgents();
}

async function loadMessages(id) {
  const row = open.get(id);
  let entries = [];
  let note = "";
  try {
    entries = (await api("POST", "read", { id, last: 20 })).entries || [];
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
  box.replaceChildren(...(note ? [el("p", { class: "muted" }, note)] : entries.map(entry)));
  if (follow) box.scrollTop = box.scrollHeight;
}

function entry(e) {
  const label = { user: "Prompt", assistant: "Agent", tool: "Tool", compacted: "Compacted", recap: "Recap", error: "Error" }[e.type] || e.type;
  const text = e.type === "tool" ? (e.name || "") + " " + (e.input || "") : e.text || e.summary || "";
  const time = e.time ? new Date(e.time).toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }) : "";
  const kind = ["tool", "error"].includes(e.type) ? " " + e.type : "";
  return el("div", { class: "entry" + kind }, el("div", { class: "entry-meta" }, [label, e.from, time].filter(Boolean).join(" · ")), el("div", { class: "entry-body" }, text));
}

function renderTiles() {
  const mains = state.agents.filter((a) => a.role === "main");
  const count = (s) => mains.filter((a) => a.status === s).length;
  const blocked = count("blocked");
  const connected = state.integrations.filter((i) => i.connected).length;
  const tile = (id, value, detail, warn) => {
    $(id).textContent = String(value);
    $(id + "-d").textContent = detail;
    $(id + "-d").classList.toggle("warn", !!warn);
  };
  tile("t-agents", mains.length, count("idle") + " idle");
  tile("t-working", count("working"), blocked + " blocked", blocked > 0);
  tile("t-machines", state.machines.filter((m) => m.online).length, "of " + state.machines.length);
  tile("t-conn", connected, state.integrations.length ? "of " + state.integrations.length : "Off on this server");
}

function renderMachines() {
  $("machines").replaceChildren(...state.machines.map((m) =>
    el("tr", {},
      el("td", {}, m.name, m.name === state.machine ? el("span", { class: "chip" }, "You") : null),
      el("td", {}, status(m.online ? "online" : "offline")),
      el("td", { class: "num" }, String(m.agents)),
      el("td", { class: "muted" }, day(m.joined_at)),
    )));
}

function renderIntegrations() {
  const list = state.integrations;
  show("no-integrations", list.length === 0);
  $("integrations").replaceChildren(...list.map((i) =>
    el("div", { class: "conn" },
      el("div", { class: "conn-head" }, el("span", { class: "conn-title" }, i.title), i.connected ? status("online", "Connected") : status("offline", "Not Connected")),
      i.detail ? el("div", { class: "conn-detail" }, i.detail) : null,
      i.setup ? el("pre", { class: "code" }, el("code", {}, i.setup)) : null,
      i.link ? el("a", { href: i.link, target: "_blank", rel: "noopener noreferrer" }, i.link_text || i.link) : null,
    )));
}

function render() {
  $("org").textContent = state.org;
  $("me").textContent = state.machine;
  document.title = state.org + " · Context Drop";
  show("who", true);
  show("signin", false);
  show("dash", true);
  renderTiles();
  renderAgents();
  renderMachines();
  renderIntegrations();
}

function signedOut(title, why) {
  state = null;
  open.clear();
  if ($("dialog").open) $("dialog").close();
  show("dash", false);
  show("who", false);
  document.title = "Context Drop";
  $("signin-title").textContent = title || "Sign In";
  $("signin-why").textContent = why ? sentence(why) : "";
  show("signin-why", !!why);
  show("signin", true);
}

// refresh shows the org, or the sign-in card (with why, if a sign-in just failed) when no session is live.
async function refresh(why) {
  try {
    state = await api("GET", "state");
    show("error", false);
    render();
  } catch (e) {
    if (e.status === 401) return signedOut("Sign In", why);
    fail("Couldn't reach the server: " + e.message);
  }
}

// signIn trades the sign-in token in the address for a session, taking it out of the address first.
// A spent link is no reason to drop a session that is still live.
async function signIn() {
  const m = /^#login=(.+)$/.exec(location.hash);
  let why;
  if (m) {
    history.replaceState(null, "", "/web/");
    try {
      await api("POST", "session", { token: m[1] });
    } catch (e) {
      why = e.status === 401 ? "This sign-in link was used or has expired." : e.message;
    }
  }
  await refresh(why);
}

async function start() {
  await signIn();
  setInterval(() => { if (!document.hidden && state) refresh(); }, 5000);
  // A sign-in link opened in a tab already on this page changes only the address.
  addEventListener("hashchange", () => signIn());
}

// The invite dialog is a native <dialog>: it traps focus and Esc closes it.
$("invite").addEventListener("click", async () => {
  const button = $("invite");
  button.disabled = true;
  try {
    const inv = await api("POST", "invite");
    $("invite-cmd").textContent = inv.command;
    $("invite-note").textContent = "Works for any number of machines until " + day(inv.expires) + ". Send it privately.";
    copied(false);
    $("dialog").showModal();
    $("dialog").focus();
  } catch (e) {
    fail("Couldn't make an invite: " + e.message);
  } finally {
    button.disabled = false;
  }
});
$("dialog-close").addEventListener("click", () => $("dialog").close());
// A click on the backdrop lands on the dialog itself; one inside lands on its content. A drag that
// starts inside (selecting the command) and ends on the backdrop is not a click on it.
let pressedBackdrop = false;
$("dialog").addEventListener("mousedown", (e) => { pressedBackdrop = e.target === $("dialog"); });
$("dialog").addEventListener("click", (e) => { if (pressedBackdrop && e.target === $("dialog")) $("dialog").close(); });
$("dialog").addEventListener("close", () => $("invite").focus());

let copyTimer;
function copied(on) {
  clearTimeout(copyTimer);
  $("copy").classList.toggle("copied", on);
  $("copy-icon").setAttribute("href", on ? "#i-check" : "#i-copy");
  $("copy-label").textContent = on ? "Copied" : "Copy";
  $("copy-status").textContent = on ? "Copied to clipboard" : "";
  if (on) copyTimer = setTimeout(() => copied(false), 2000);
}

$("copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText($("invite-cmd").textContent);
    copied(true);
  } catch {
    // No clipboard over plain HTTP: select the command so the person can copy it.
    getSelection().selectAllChildren($("invite-cmd"));
  }
});

$("signout").addEventListener("click", async () => {
  await api("DELETE", "session").catch(() => {});
  signedOut("Signed Out");
});

start();
