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

const $ = (id) => document.getElementById(id);
const show = (id, on) => { $(id).hidden = !on; };

function ago(ms) {
  if (!ms) return "–";
  const s = Math.max(0, (Date.now() - ms) / 1000);
  if (s < 60) return "now";
  if (s < 3600) return Math.floor(s / 60) + "m";
  if (s < 172800) return Math.floor(s / 3600) + "h";
  return Math.floor(s / 86400) + "d";
}
const when = (iso) => (iso ? Date.parse(iso) : 0);

function shortPath(p) {
  const m = /^\/(Users|home)\/[^/]+/.exec(p || "");
  return m ? "~" + p.slice(m[0].length) : p || "";
}

const open = new Set(); // agents whose messages are shown
let state = null;

function status(kind, label) {
  return el("span", { class: "s-" + kind }, el("span", { class: "dot" }), label || kind);
}

function renderAgents() {
  const body = $("agents");
  body.replaceChildren();
  const mains = state.agents.filter((a) => a.role === "main");
  $("agent-count").textContent = mains.length ? String(mains.length) : "";
  show("no-agents", state.agents.length === 0);
  // A subagent shows while it is recent; finished ones would bury the sessions people care about.
  const recent = (a) => a.role === "main" || open.has(a.id) || Date.now() - when(a.last_active) < 3600e3;
  for (const a of state.agents.filter(recent)) {
    const row = el("tr", { class: "agent" + (a.role === "main" ? "" : " sub"), title: a.id, onclick: () => toggle(a.id) },
      el("td", {}, el("span", { class: "kind" }, a.kind), el("span", { class: "id" }, a.id)),
      el("td", {}, status(a.status)),
      el("td", {}, ago(when(a.last_active))),
      el("td", { title: a.cwd }, shortPath(a.cwd)),
      el("td", { title: a.name || "" }, a.agent_type || a.name || ""),
    );
    body.append(row);
    if (open.has(a.id)) body.append(el("tr", { class: "transcript", id: "t-" + a.id }, el("td", { colspan: "5" }, "Loading…")));
  }
  for (const id of open) loadTranscript(id);
}

function toggle(id) {
  if (open.has(id)) open.delete(id);
  else open.add(id);
  renderAgents();
}

async function loadTranscript(id) {
  let content;
  try {
    const res = await api("POST", "read", { id, last: 20 });
    const entries = res.entries || [];
    content = entries.length ? entries.map(entry) : [el("p", { class: "muted" }, "No messages yet.")];
  } catch (e) {
    content = [el("p", { class: "muted" }, "Can't read it right now: " + e.message)];
  }
  const row = document.getElementById("t-" + id);
  if (row) row.firstChild.replaceChildren(...content);
}

function entry(e) {
  const label = { user: "Prompt", assistant: "Agent", tool: "Tool", compacted: "Compacted", recap: "Recap", error: "Error" }[e.type] || e.type;
  const text = e.type === "tool" ? (e.name || "") + " " + (e.input || "") : e.text || e.summary || "";
  const meta = [label, e.from, e.time ? new Date(e.time).toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }) : ""].filter(Boolean).join(" · ");
  return el("div", { class: "entry " + e.type }, el("div", { class: "meta" }, meta), el("div", { class: "body" }, text));
}

function renderMachines() {
  $("machines").replaceChildren(...state.machines.map((m) =>
    el("tr", {},
      el("td", {}, m.name, m.name === state.machine ? el("span", { class: "muted" }, " (you)") : null),
      el("td", {}, status(m.online ? "online" : "offline")),
      el("td", {}, String(m.agents)),
      el("td", {}, new Date(m.joined_at).toLocaleDateString([], { month: "short", day: "numeric" })),
    )));
}

function renderIntegrations() {
  const list = state.integrations;
  show("no-integrations", list.length === 0);
  $("integrations").replaceChildren(...list.map((i) =>
    el("li", {},
      el("div", { class: "row" }, el("span", { class: "title" }, i.title), i.connected ? status("online", "connected") : status("offline", "not connected")),
      i.detail ? el("div", { class: "muted small" }, i.detail) : null,
      i.setup ? el("pre", { class: "cmd" }, el("code", {}, i.setup)) : null,
      i.link ? el("a", { href: i.link, target: "_blank", rel: "noopener noreferrer", class: "small" }, i.link_text || i.link) : null,
    )));
}

function render() {
  $("org").textContent = state.org;
  $("me").textContent = "as " + state.machine;
  show("signout", true);
  show("signin", false);
  show("dash", true);
  renderAgents();
  renderMachines();
  renderIntegrations();
  $("updated").textContent = "Updated " + new Date().toLocaleTimeString([], { hour: "numeric", minute: "2-digit", second: "2-digit" });
}

function signedOut(why) {
  state = null;
  show("dash", false);
  show("signout", false);
  $("org").textContent = "";
  $("me").textContent = "";
  if (why) $("signin-why").textContent = why;
  show("signin", true);
}

async function refresh() {
  try {
    state = await api("GET", "state");
    show("error", false);
    render();
  } catch (e) {
    if (e.status === 401) return signedOut();
    $("error").textContent = "Couldn't reach the server: " + e.message;
    show("error", true);
  }
}

async function start() {
  const m = /^#login=(.+)$/.exec(location.hash);
  if (m) {
    history.replaceState(null, "", "/web/");
    try {
      await api("POST", "session", { token: m[1] });
    } catch (e) {
      return signedOut(e.message);
    }
  }
  await refresh();
  setInterval(() => { if (!document.hidden && state) refresh(); }, 5000);
}

$("invite").addEventListener("click", async () => {
  const button = $("invite");
  button.disabled = true;
  try {
    const inv = await api("POST", "invite");
    $("invite-cmd").textContent = inv.command;
    $("invite-note").textContent = "Works for any number of machines until " + new Date(inv.expires).toLocaleDateString([], { month: "short", day: "numeric" }) + ". Send it privately.";
    show("invite-out", true);
  } catch (e) {
    $("error").textContent = "Couldn't make an invite: " + e.message;
    show("error", true);
  } finally {
    button.disabled = false;
  }
});

$("copy").addEventListener("click", async () => {
  await navigator.clipboard.writeText($("invite-cmd").textContent);
  $("copy").textContent = "Copied";
  setTimeout(() => { $("copy").textContent = "Copy"; }, 1500);
});

$("signout").addEventListener("click", async () => {
  await api("DELETE", "session").catch(() => {});
  signedOut("Signed out.");
});

start();
