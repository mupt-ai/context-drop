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

const INSTALL = "curl -fsSL https://raw.githubusercontent.com/mupt-ai/context-drop/main/cli/install.sh | bash";
const NEW_ORG = "+"; // the org picker's "New Org" choice; no org name starts with it

const open = new Map(); // open agent ID → its messages row, kept across refreshes
let me = null; // who is looking: a person or a machine's session, their orgs, and how people sign in
let org = ""; // the org on screen
let state = null;

// inOrg names the org on a person's calls; a machine's session is for one org already.
const inOrg = (path) => (me.user ? path + "?org=" + encodeURIComponent(org) : path);
const dashboard = (id) => "/web/?org=" + encodeURIComponent(id);

// view shows one of the page's screens.
function view(id) {
  for (const v of ["signin", "create", "join", "device", "message", "dash"]) show(v, v === id);
}

function initials(name) {
  return name.split(/\s+/).filter(Boolean).slice(0, 2).map((w) => w[0].toUpperCase()).join("");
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
  show("th-added-by", !!me.user);
  $("machines").replaceChildren(...state.machines.map((m) =>
    el("tr", {},
      el("td", {}, m.name, m.name === state.machine ? el("span", { class: "chip" }, "You") : null),
      el("td", {}, status(m.online ? "online" : "offline")),
      el("td", { class: "num" }, String(m.agents)),
      el("td", { class: "muted wide" }, day(m.joined_at)),
      me.user ? el("td", { class: "muted wide" }, m.added_by || "–") : null,
    )));
}

function renderPeople() {
  show("people-section", !!me.user);
  $("connections").classList.toggle("full", !!me.user);
  if (!me.user) return;
  $("people").replaceChildren(...state.people.map((p) =>
    el("tr", {},
      el("td", { class: "person-td" }, el("div", { class: "person-cell" },
        el("span", { class: "avatar", "aria-hidden": "true" }, initials(p.name)),
        el("div", { class: "person-text" },
          el("div", { class: "person-line" }, el("span", { class: "clip" }, p.name), p.id === me.user.id ? el("span", { class: "chip" }, "You") : null),
          el("div", { class: "person-email clip", title: p.email }, p.email)))),
      el("td", { class: "muted" }, p.role === "owner" ? "Owner" : "Member"),
      el("td", { class: "num" }, state.role === "owner" && p.role !== "owner"
        ? el("button", { type: "button", class: "btn ghost sm", onclick: () => confirmRemove(p) }, "Remove") : null),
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
  document.title = state.org + " · Context Drop";
  show("invite-people", !!me.user);
  $("add-machine").textContent = me.user ? "Add a Machine" : "Invite a Machine";
  view("dash");
  renderTiles();
  renderAgents();
  renderMachines();
  renderPeople();
  renderIntegrations();
}

// showWho fills the top bar: a person's menu and their orgs, or the machine a session speaks for.
function showWho() {
  show("who", true);
  show("person", !!me.user);
  show("me", !me.user);
  show("signout", !me.user);
  if (!me.user) {
    $("me").textContent = me.machine;
    return;
  }
  $("avatar").textContent = initials(me.user.name);
  $("person-name").textContent = me.user.name;
  $("menu-name").textContent = me.user.name;
  $("menu-email").textContent = me.user.email;
}

// signedOut shows the sign-in card, with why when a sign-in just failed.
function signedOut(why, title) {
  state = null;
  open.clear();
  if ($("dialog").open) $("dialog").close();
  show("who", false);
  document.title = "Context Drop";
  const logins = me ? me.logins : [];
  $("signin-title").textContent = title || (logins.length ? "Sign in to Context Drop" : "Sign In");
  $("signin-why").textContent = why || "";
  show("signin-why", !!why);
  show("signin-logins", logins.length > 0);
  show("signin-machine", logins.length === 0);
  // Signing in comes back to the page the person was on: an invite, or a machine to approve.
  const next = encodeURIComponent(location.pathname + location.search);
  for (const name of ["github", "google"]) {
    show("login-" + name, logins.includes(name));
    $("login-" + name).href = "/web/auth/" + name + "/start?next=" + next;
  }
  view("signin");
}

// message shows a screen that only says what happened, with a link onward if there is somewhere to go.
function message(title, text, linkText, href) {
  $("message-title").textContent = title;
  $("message-text").textContent = text;
  show("message-actions", !!href);
  if (href) {
    $("message-link").textContent = linkText;
    $("message-link").href = href;
  }
  view("message");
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
    if (e.status === 403 && me.user) return location.replace("/web/");
    fail("Couldn't reach the server: " + e.message);
  }
}

// machineSignIn trades the sign-in token `context-drop web` put in the address for a session, taking
// it out of the address first. It returns why not, if the link did not work: a spent link is no reason
// to drop a session that is still live.
async function machineSignIn() {
  const m = /^#login=(.+)$/.exec(location.hash);
  if (!m) return "";
  history.replaceState(null, "", "/web/");
  try {
    await api("POST", "session", { token: m[1] });
    return "";
  } catch (e) {
    return e.status === 401 ? "This sign-in link was used or has expired." : sentence(e.message);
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
  document.title = "Create an Org · Context Drop";
  view("create");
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
    if (e.status !== 404) return fail("Couldn't reach the server: " + e.message);
    return message("Invite Expired", "Ask someone in the org for a new link.", "Open Dashboard", me.orgs.length ? "/web/" : "");
  }
  if (invite.member) return location.replace(dashboard(invite.org));
  $("join-title").textContent = "Join " + invite.org + "?";
  document.title = "Join " + invite.org + " · Context Drop";
  $("join-yes").addEventListener("click", () => working($("join-yes"), async () => {
    try {
      await api("POST", path);
      location.replace(dashboard(invite.org));
    } catch (e) {
      $("join-error").textContent = sentence(e.message) + ".";
      show("join-error", true);
    }
  }));
  view("join");
}

// deviceView asks the person to approve the machine a `context-drop join` code is for.
async function deviceView(code) {
  const gone = () => message("Code Expired", "This request expired or was already answered. Run context-drop join on the machine again.");
  let machine;
  try {
    machine = (await api("GET", "device?code=" + encodeURIComponent(code))).machine;
  } catch (e) {
    return e.status === 410 ? gone() : fail(sentence(e.message) + ".");
  }
  const orgs = me.orgs.map((o) => o.id);
  const pick = $("device-org");
  const drawOrgs = (chosen) => {
    pick.replaceChildren(...orgs.map((id) => el("option", { value: id }, id)), el("option", { value: NEW_ORG }, "New Org…"));
    pick.value = chosen || orgs[0] || NEW_ORG;
    show("device-pick", orgs.length > 0);
    show("device-only-new", orgs.length === 0);
    show("device-new-field", pick.value === NEW_ORG);
    $("device-new").required = pick.value === NEW_ORG;
  };
  let last = "";
  try { last = localStorage.getItem("cd-org"); } catch {}
  drawOrgs(orgs.includes(last) ? last : "");
  pick.addEventListener("change", () => {
    drawOrgs(pick.value);
    if (pick.value === NEW_ORG) $("device-new").focus();
  });
  $("device-code").textContent = code.toUpperCase();
  $("device-machine").textContent = machine;
  document.title = "Add " + machine + " · Context Drop";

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
          drawOrgs(to);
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
      message("Request Cancelled", "Nothing was added. Run context-drop join on the machine to ask again.", "Open Dashboard", orgs.length ? "/web/" : "");
    } catch (err) {
      refused(err);
    }
  }));
  view("device");
}

// pickOrg chooses the org to show: the one in the address, else the one last open here, else the first.
function pickOrg() {
  const ids = me.orgs.map((o) => o.id);
  let last = "";
  try { last = localStorage.getItem("cd-org"); } catch {}
  org = [new URLSearchParams(location.search).get("org"), last].find((id) => ids.includes(id)) || ids[0];
  if (!me.user) return;
  try { localStorage.setItem("cd-org", org); } catch {}
  history.replaceState(null, "", dashboard(org));
  $("org-select").replaceChildren(...ids.map((id) => el("option", { value: id }, id)));
  $("org-select").value = org;
  show("org-pick", ids.length > 1);
}

async function start() {
  let why = await machineSignIn();
  const refused = /^#signin=(\w+)$/.exec(location.hash);
  if (refused) {
    why = REFUSED[refused[1]] || REFUSED.failed;
    history.replaceState(null, "", location.pathname + location.search);
  }
  // A sign-in link opened in a tab already on this page changes only the address.
  addEventListener("hashchange", () => { if (location.hash.startsWith("#login=")) location.reload(); });
  try {
    me = await api("GET", "me");
  } catch (e) {
    return fail("Couldn't reach the server: " + e.message);
  }
  if (!me.user && !me.machine) return signedOut(why);
  showWho();
  const path = location.pathname;
  const invite = /^\/web\/join\/([^/]+)$/.exec(path);
  if (me.user && invite) return joinView(invite[1]);
  if (me.user && path === "/web/device") return deviceView(new URLSearchParams(location.search).get("code") || "");
  if (me.user && (path === "/web/new" || !me.orgs.length)) return createView();
  pickOrg();
  await refresh();
  setInterval(() => { if (!document.hidden && state) refresh(); }, 5000);
}

$("org-select").addEventListener("change", () => location.assign(dashboard($("org-select").value)));

// The person menu: Esc or a click anywhere else closes it.
function menu(on) {
  show("person-menu", on);
  $("person-btn").setAttribute("aria-expanded", String(on));
}
$("person-btn").addEventListener("click", () => menu($("person-menu").hidden));
addEventListener("click", (e) => { if (!$("person").contains(e.target)) menu(false); });
$("person").addEventListener("keydown", (e) => {
  if (e.key !== "Escape") return;
  menu(false);
  $("person-btn").focus();
});

// The dialog is a native <dialog>: it traps focus and Esc closes it. Focus goes back where it was.
let opener = null;
function openDialog(title, tip, ...body) {
  opener = document.activeElement;
  $("dialog-title").textContent = title;
  $("dialog-tip").textContent = tip;
  $("dialog-help-btn").setAttribute("aria-label", "About " + title);
  show("dialog-help", !!tip);
  $("dialog-body").replaceChildren(...body);
  $("copy-status").textContent = "";
  $("dialog").showModal();
  $("dialog").focus();
}
$("dialog-close").addEventListener("click", () => $("dialog").close());
// A click on the backdrop lands on the dialog itself; one inside lands on its content. A drag that
// starts inside (selecting the command) and ends on the backdrop is not a click on it.
let pressedBackdrop = false;
$("dialog").addEventListener("mousedown", (e) => { pressedBackdrop = e.target === $("dialog"); });
$("dialog").addEventListener("click", (e) => { if (pressedBackdrop && e.target === $("dialog")) $("dialog").close(); });
$("dialog").addEventListener("close", () => { if (opener && opener.isConnected) opener.focus(); });

// copyRow is a command or link with a button that copies it, under a label if it has one.
function copyRow(text, label) {
  const code = el("code", {}, text);
  const mark = icon("copy");
  const word = el("span", {}, "Copy");
  let timer;
  const button = el("button", { type: "button", class: "btn outline sm", onclick: async () => {
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      // No clipboard over plain HTTP: select the text so the person can copy it.
      return getSelection().selectAllChildren(code);
    }
    const copied = (on) => {
      button.classList.toggle("copied", on);
      mark.firstChild.setAttribute("href", on ? "#i-check" : "#i-copy");
      word.textContent = on ? "Copied" : "Copy";
      $("copy-status").textContent = on ? "Copied to clipboard" : "";
    };
    clearTimeout(timer);
    copied(true);
    timer = setTimeout(() => copied(false), 2000);
  } }, mark, word);
  return el("div", { class: "copy" }, label ? el("div", { class: "label" }, label) : null, el("div", { class: "code-row" }, el("pre", { class: "code" }, code), button));
}

const note = (text) => el("p", { class: "note" }, text);

// Add a Machine: where people sign in, the machine asks and the person approves it in the browser,
// so there is nothing secret to hand over. Elsewhere it joins with an invite.
$("add-machine").addEventListener("click", () => working($("add-machine"), async () => {
  if (me.user) {
    return openDialog("Add a Machine", "",
      copyRow(INSTALL, "Install"), copyRow(state.join_command, "Join"),
      note("Run these on the new machine. Your browser will ask you to approve it."));
  }
  try {
    const inv = await api("POST", "invite");
    openDialog("Invite a Machine", "Run this on the new machine. It joins the org and sets the machine up.",
      copyRow(inv.command), note("Works for any number of machines until " + day(inv.expires) + ". Send it privately."));
  } catch (e) {
    fail("Couldn't make an invite: " + e.message);
  }
}));

$("invite-people").addEventListener("click", () => working($("invite-people"), async () => {
  try {
    const inv = await api("POST", inOrg("people/invite"));
    openDialog("Invite People", "", copyRow(inv.url),
      note("Anyone with this link can join " + state.org + " until " + day(inv.expires) + ". Send it privately."));
  } catch (e) {
    fail("Couldn't make an invite: " + e.message);
  }
}));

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

async function signOut() {
  await api("DELETE", "session").catch(() => {});
  history.replaceState(null, "", "/web/");
  menu(false);
  signedOut("", "Signed Out");
}
$("signout").addEventListener("click", signOut);
$("person-signout").addEventListener("click", signOut);

start();
