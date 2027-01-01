import { el, icon, sync } from "../shared/dom.js";

const kinds = { claude: "Claude Code", codex: "Codex", pi: "Pi", opencode: "OpenCode", antigravity: "Antigravity" };
const kindName = kind => kinds[kind] || kind;
const short = id => id.split(":").pop().slice(0, 8);
const live = a => !["stopped", "failed"].includes(a.state);
const running = a => a.state === "running";
const plural = (n, noun) => `${n} ${noun}${n === 1 ? "" : "s"}`;
const note = text => el("p", { class: "note" }, text);
const field = (label, input) => el("label", { class: "field" }, el("span", {}, label), input);
const option = (value, text) => el("option", { value }, text);
const input = (attrs = {}) => el("input", { class: "input", ...attrs });
const area = placeholder => el("textarea", { class: "input", rows: 4, required: "", placeholder });
const when = date => new Date(date).toLocaleString();
const machineID = m => "machine:" + m.id;

function status(state) {
  const color = { running: "working", failed: "blocked", queued: "idle", starting: "idle", stopping: "idle", stopped: "offline", revoked: "offline" };
  return el("span", { class: "status st-" + (color[state] || state) }, el("span", { class: "dot" }), state[0].toUpperCase() + state.slice(1));
}

function age(date) {
  const seconds = Math.max(0, (Date.now() - Date.parse(date)) / 1000);
  if (seconds < 60) return "now";
  if (seconds < 3600) return Math.floor(seconds / 60) + "m";
  if (seconds < 86400) return Math.floor(seconds / 3600) + "h";
  return Math.floor(seconds / 86400) + "d";
}

// Agent cursors are principals, while directory and machine cursors are raw UUIDs.
async function list(ctx, method) {
  if (!ctx.has(method)) return [];
  const rows = [], input = method === "agents.list" ? {} : { limit: 100 };
  while (!ctx.signal.aborted) {
    const page = await ctx.invoke(method, input);
    if (!page?.length) break;
    rows.push(...page);
    if (page.length < 100) break;
    input.after = page.at(-1).id;
  }
  return rows;
}

export async function mount(ctx) {
  const { root, signal, page } = ctx;
  const agentsPage = page === "agents";
  const me = "person:" + ctx.session.person.id;
  const $ = selector => root.querySelector(selector);
  const original = root.cloneNode(true);
  const panel = $(agentsPage ? "#agents-panel" : "#machines-panel");
  const empty = $(agentsPage ? "#agents-empty" : "#machines-empty");
  const add = $(".add-machine");
  const search = $("#agents-search");
  const filters = new Map(), cards = new Map(), folded = new Set(), pinned = new Set();
  const people = new Map();
  const layoutKey = "console:agent-layout:" + me;
  if (agentsPage) {
    try {
      const saved = JSON.parse(localStorage.getItem(layoutKey));
      for (const id of saved?.folded || []) folded.add(id);
      for (const id of saved?.pinned || []) pinned.add(id);
    } catch { /* Layout still works when browser storage is disabled. */ }
  }
  let machines = [], agents = [], byMachine = new Map(), dialog, watch, timer, revision = 0;
  const activeMachines = () => machines.filter(m => !m.revoked_at);
  const duplicateNames = new Set();
  const machineName = id => {
    const name = byMachine.get(id)?.name;
    if (!name) return "Machine " + short(id);
    return duplicateNames.has(name) ? `${name} · ${short(id)}` : name;
  };
  const owner = id => people.get(id) || (id === me ? ctx.session.person.name : short(id));
  const report = err => { if (!signal.aborted) ctx.error(err); };
  const handle = fn => async event => {
    try { if (!signal.aborted) await fn(event); } catch (err) { report(err); }
  };
  const button = (label, fn, cls = "outline sm") => el("button", { type: "button", class: "btn " + cls, onclick: handle(fn) }, label);
  const start = button([icon("plus"), "Start Agent"], () => launch(), "primary sm");

  function close() {
    watch = null;
    dialog?.close();
    dialog?.remove();
    dialog = null;
  }

  signal.addEventListener("abort", () => {
    clearTimeout(timer);
    close();
    root.replaceChildren(...original.childNodes);
  }, { once: true });

  function open(title, ...body) {
    close();
    const box = el("dialog", { "aria-label": title }, el("div", { class: "dialog-in" },
      el("div", { class: "dialog-head" }, el("h2", {}, title),
        el("button", { type: "button", class: "icon-btn", "aria-label": "Close", onclick: close }, icon("x"))),
      el("div", { class: "form" }, body)));
    dialog = box;
    box.addEventListener("close", () => { if (dialog === box) close(); });
    root.append(box);
    box.showModal();
    return box;
  }

  // Keep drafts on failure. A late response must never close a newer dialog.
  function form(label, fields, submit) {
    const save = el("button", { type: "submit", class: "btn primary sm" }, label);
    const error = el("p", { class: "note", role: "alert", hidden: "" });
    return el("form", { class: "form dialog-form", onsubmit: handle(async event => {
      event.preventDefault();
      if (save.disabled) return;
      const box = dialog;
      save.disabled = true;
      error.hidden = true;
      try {
        const next = await submit();
        if (signal.aborted) return;
        if (dialog === box) {
          close();
          next?.();
        }
        await refresh();
      } catch (err) {
        error.hidden = false;
        error.textContent = err.message;
        throw err;
      } finally { save.disabled = false; }
    }) }, fields, error, el("div", { class: "actions" }, button("Cancel", close), save));
  }

  function copy(text, command = false) {
    const box = el("button", { type: "button", class: "command", title: "Copy", onclick: handle(async () => {
      await navigator.clipboard.writeText(text);
      box.title = "Copied";
      box.lastChild.replaceWith(icon("check"));
    }) }, command && el("span", { class: "prompt", "aria-hidden": "true" }, "$"), el("span", { class: "text" }, text), icon("copy"));
    return el("div", { class: "copy" }, box);
  }

  function setup() {
    const code = input({ placeholder: "ABCD-EFGH", maxlength: 16, autocomplete: "off", required: "" });
    const step = (n, text, body) => el("li", { class: "step" }, el("div", { class: "step-head" }, el("span", { class: "step-n" }, n), text), body);
    open("Add a Machine", form("Approve Device", [el("ol", { class: "steps-list" },
      step(1, "Run this on the new machine with cdrop installed", copy(`cdrop login ${location.origin}`, true)),
      step(2, "Enter the code from your terminal", field("Device code", code))),
      note("Only approve a login you started on your own machine. The code expires in 10 minutes.")], async () => {
      const response = await fetch("/auth/device/approve", { method: "POST", signal, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ code: code.value.trim() }) });
      if (!response.ok) throw new Error(response.status === 400 ? "Invalid or expired code. Check the code in your terminal." : "Couldn’t approve the device. Check your session and try again.");
      const { machine } = await response.json();
      return () => open("Device Approved", note(`Return to cdrop on ${machine}. It will appear here after the daemon connects.`), button("Done", close));
    }));
  }

  function rename(m) {
    const name = input({ value: m.name, required: "", maxlength: 256, autofocus: "" });
    open("Rename Machine", form("Save", [field("Machine name", name)], async () => {
      await ctx.invoke("machines.rename", { id: m.id, name: name.value.trim() });
    }));
  }

  function revoke(m) {
    open(m.revoked_at ? "Retry Revocation?" : `Remove ${m.name}?`, form(m.revoked_at ? "Retry" : "Remove", [
      copy(machineID(m)), note("Revocation permanently disconnects this machine and ends its agents. To reconnect, sign in again with cdrop login.")], async () => {
      await ctx.invoke("machines.revoke", { id: m.id });
    }));
  }

  function drawMachines() {
    panel.hidden = !machines.length;
    empty.hidden = !panel.hidden;
    if (panel.hidden) {
      empty.replaceChildren(el("h3", {}, "No Machines Yet"), el("p", {}, "Sign in with cdrop on your computer, then approve its device code here."), button("Add a Machine", setup, "primary sm"));
      return;
    }
    const counts = new Map();
    for (const a of agents.filter(live)) counts.set(a.machine_id, (counts.get(a.machine_id) || 0) + 1);
    const rows = machines.map(m => {
      const id = machineID(m);
      const state = m.revoked_at ? "revoked" : m.online ? "online" : "offline";
      const key = JSON.stringify([m, counts.get(id)]);
      const old = cards.get(id);
      if (old?.key === key) return old.node;
      const node = el("tr", {},
        el("td", { class: "name-cell" }, el("span", { class: "machine-cell", title: id }, icon("monitor"), m.name),
          duplicateNames.has(m.name) && el("span", { class: "chip" }, short(id))),
        el("td", { title: m.revoked_at && when(m.revoked_at) }, status(state)),
        el("td", { class: "num wide" }, ctx.has("agents.list") ? counts.get(id) || 0 : "–"),
        el("td", { class: "muted" }, m.last_seen_at ? when(m.last_seen_at) : "Never"),
        el("td", { class: "muted wide" }, new Date(m.created_at).toLocaleDateString()),
        el("td", { class: "num" }, el("div", { class: "hire-acts" },
          !m.revoked_at && ctx.has("machines.rename") && button("Rename", () => rename(m)),
          ctx.has("machines.revoke") && button(m.revoked_at ? "Retry Revocation" : "Remove", () => revoke(m)))));
      cards.set(id, { key, node });
      return node;
    });
    sync($("#machines-rows"), rows);
  }

  function launch() {
    const machine = el("select", { class: "input" }, activeMachines().sort((a, b) => Number(b.online) - Number(a.online)).map(m =>
      option(machineID(m), `${m.name} · ${short(m.id)} · ${m.online ? "Online" : "Offline"}`)));
    const kind = el("select", { class: "input" }, harnesses.map(h => option(h.kind, kindName(h.kind))));
    const name = input({ maxlength: 256, placeholder: "Optional" });
    const dir = input({ placeholder: "Absolute path on the machine (optional)" });
    const prompt = area("What should this agent do?");
    open("Start Agent", form("Start Agent", [field("Machine", machine),
      note("Work waits in the queue until the daemon runs with CDROP_ALLOW_START=1. The selected harness must be installed on that machine."),
      field("Harness", kind), field("Name", name), field("Folder", dir), field("Prompt", prompt)], async () => {
      if (!prompt.value.trim()) throw new Error("Enter a prompt.");
      const agent = await ctx.invoke("agents.start", { machine_id: machine.value,
        launch: { kind: kind.value, name: name.value.trim(), dir: dir.value.trim(), prompt: prompt.value } });
      return () => details(agent);
    }));
  }

  function stop(a) {
    const label = a.state === "queued" ? "Cancel Launch" : "Stop Agent";
    open(label + "?", form(label, [note(`${a.name} on ${machineName(a.machine_id)} will lose access immediately.`), copy(a.id)], async () => {
      const updated = await ctx.invoke("agents.stop", { id: a.id });
      return () => details(updated);
    }));
  }

  function compose(a) {
    const body = area("Write a message…");
    const method = el("select", { class: "input" }, ctx.has("messages.send") && option("messages.send", "Message"), ctx.has("messages.ask") && option("messages.ask", "Ask for a reply"));
    open(`Message ${a.name}`, form("Send", [note(`${machineName(a.machine_id)} · ${a.id}`), field("Type", method), field("Message", body)], async () => {
      if (!body.value.trim()) throw new Error("Enter a message.");
      await ctx.invoke(method.value, { to: a.id, body: body.value });
      return () => open("Message Sent", note(`Sent to ${a.name}.`), button("View Messages", () => ctx.go("messages")));
    }));
  }

  function details(a) {
    const mine = a.person_id === me;
    const read = mine && ctx.has("agents.read");
    const info = el("div", { class: "hire-row" });
    const output = el("pre", { class: "panel scroll", tabindex: 0, style: "max-height:36vh;white-space:pre-wrap;overflow-wrap:anywhere;padding:12px" }, "Loading output…");
    const actions = el("div", { class: "hire-acts" });
    let previousState;
    function paint(agent) {
      info.replaceChildren(status(agent.state), note("Updated " + when(agent.updated_at)));
      if (previousState === agent.state) return;
      previousState = agent.state;
      actions.replaceChildren();
      if (running(agent) && (ctx.has("messages.send") || ctx.has("messages.ask"))) actions.append(button([icon("message"), "Message"], () => compose(agent), "primary sm"));
      if (mine && live(agent) && ctx.has("agents.stop")) actions.append(button(agent.state === "queued" ? "Cancel Launch" : agent.state === "stopping" ? "Retry Stop" : "Stop Agent", () => stop(agent)));
    }
    paint(a);
    const box = open(a.name, note(`${kindName(a.kind)} · ${machineName(a.machine_id)} · ${owner(a.person_id)}`), copy(a.id), info,
      read ? el("div", { class: "field" }, el("span", {}, "Latest output"), output) : note(mine ? "Output is unavailable." : "Only the owner can inspect agent output here."), actions);
    if (!read) {
      watch = () => {
        const current = agents.find(agent => agent.id === a.id);
        if (current) paint(current);
      };
      return;
    }
    let busy = false;
    watch = async () => {
      if (busy) return;
      busy = true;
      try {
        const snapshot = await ctx.invoke("agents.read", { id: a.id });
        if (dialog !== box) return;
        paint(snapshot.agent);
        const text = snapshot.output || (snapshot.agent.state === "queued" ? "Waiting for the machine to pick up the launch." : "No output reported.");
        if (output.textContent !== text) {
          const tail = output.scrollHeight <= output.scrollTop + output.clientHeight + 4;
          output.textContent = text;
          if (tail) output.scrollTop = output.scrollHeight;
        }
        if (!live(snapshot.agent)) watch = null;
      } catch (err) {
        if (dialog === box) {
          output.textContent = "Couldn’t load output. Retrying…";
          report(err);
        }
      } finally { busy = false; }
    };
    void watch();
  }

  function row(a) {
    const name = owner(a.person_id);
    const logo = ["claude", "codex", "pi", "opencode"].includes(a.kind) ? icon(a.kind, "agent-logo") : icon("bot", "icon agent-logo");
    return el("tr", { class: "agent", onclick: handle(() => { if (getSelection().isCollapsed) details(a); }) },
      el("td", { title: a.id }, el("div", { class: "agent-id" },
        el("button", { class: "sr-only", type: "button", "data-agent": a.id }, "Open " + a.name),
        el("span", { class: "agent-harness" }, logo),
        el("span", { class: "copy-cell id", title: "Copy " + a.id, onclick: handle(async event => {
          event.stopPropagation();
          const cell = event.currentTarget;
          await navigator.clipboard.writeText(a.id);
          cell.classList.add("copied");
        }) }, short(a.id)),
        running(a) && (ctx.has("messages.send") || ctx.has("messages.ask")) && el("button", { class: "icon-btn sm", type: "button", "aria-label": "Message " + a.name, onclick: handle(e => { e.stopPropagation(); compose(a); }) }, icon("message")))),
      el("td", {}, status(a.state)), el("td", { class: "muted agent-active", title: when(a.updated_at), "data-updated": a.updated_at }, age(a.updated_at)),
      el("td", { class: "agent-owner", title: name }, el("span", { class: "avatar sm" }, name.slice(0, 2).toUpperCase())),
      el("td", { class: "path" }, kindName(a.kind)), el("td", { class: "agent-name", title: a.name }, a.name));
  }

  function card(id, rows, filtered) {
    const name = machineName(id), machine = byMachine.get(id);
    const shut = !filtered && folded.has(id);
    const key = JSON.stringify([name, machine?.online, machine?.revoked_at, shut, filtered, pinned.has(id), rows]);
    if (cards.get(id)?.key === key) return cards.get(id).node;
    const table = $("#agents-table-template").content.firstElementChild.cloneNode(true);
    const node = el("div", { class: "agent-card" + (shut ? " folded" : ""), "data-machine": id }, table);
    table.setAttribute("aria-label", "Agents on " + name);
    table.tHead.rows[0].cells[2].textContent = "Updated";
    table.tHead.rows[0].cells[4].textContent = "Harness";
    table.querySelector(".agent-group-avatar").append(icon("monitor", "icon agent-group-photo"));
    table.querySelector(".agent-group-name").textContent = name;
    const presence = machine ? machine.revoked_at ? "Revoked" : machine.online ? "Online" : "Offline" : "";
    table.querySelector(".agent-group-detail").textContent = [plural(rows.length, "agent"), presence].filter(Boolean).join(" · ");
    const head = table.querySelector(".agent-group-head");
    head.title = id;
    const pin = pinned.has(id);
    head.append(el("span", { class: "item-tools" },
      el("button", { class: "sr-only fold", type: "button", hidden: filtered ? "" : undefined, "aria-expanded": !shut }, (shut ? "Expand " : "Collapse ") + name),
      el("button", { class: "icon-btn sm item-more", type: "button", title: (pin ? "Unpin " : "Pin ") + name, "aria-pressed": pin,
        onclick: handle(e => { e.stopPropagation(); toggle(pinned, id, ".item-more"); }) }, icon(pin ? "pin-off" : "pin"))));
    function toggle(set, id, focus) {
      set.has(id) ? set.delete(id) : set.add(id);
      try {
        localStorage.setItem(layoutKey, JSON.stringify({ folded: [...folded], pinned: [...pinned] }));
      } catch { /* Keep the in-memory layout. */ }
      drawAgents();
      cards.get(id).node.querySelector(focus).focus({ preventScroll: true });
    }
    table.tHead.onclick = handle(() => { if (!filtered) toggle(folded, id, ".fold"); });
    table.tBodies[0].hidden = shut;
    if (!shut) table.tBodies[0].append(...rows.map(row));
    cards.set(id, { key, node });
    return node;
  }

  function drawAgents() {
    const online = activeMachines().filter(m => m.online).length;
    const tile = (id, value, detail) => {
      $("#t-" + id).textContent = value;
      $("#t-" + id + "-d").textContent = detail;
    };
    tile("agents", agents.length, plural(new Set(agents.map(a => a.machine_id)).size, "machine"));
    tile("working", agents.filter(running).length, agents.filter(a => a.state === "queued").length + " queued");
    tile("machines", online, "Of " + plural(activeMachines().length, "machine") + " you own");
    start.hidden = !activeMachines().length || !harnesses.length || !ctx.has("agents.start");
    add.classList.toggle("primary", start.hidden);
    add.classList.toggle("outline", !start.hidden);
    const query = search.value.trim().toLowerCase();
    const groups = new Map();
    let filtered = !!query, count = 0;
    for (const [key, filter] of filters) {
      const { select, label, display } = filter;
      const values = [...new Set(agents.map(a => a[key]))].sort((a, b) => display(a).localeCompare(display(b)));
      const options = [option("", label), ...values.map(value => option(value, display(value)))];
      const current = select.value;
      const signature = JSON.stringify(options.map(o => [o.value, o.textContent]));
      if (signature !== filter.signature) {
        select.replaceChildren(...options);
        select.value = values.includes(current) ? current : "";
        filter.signature = signature;
      }
      filtered ||= !!select.value;
    }
    for (const a of agents) {
      if (query && ![a.name, a.id, a.state, a.machine_id, machineName(a.machine_id), owner(a.person_id), kindName(a.kind)].join(" ").toLowerCase().includes(query)) continue;
      if ([...filters].some(([key, f]) => f.select.value && f.select.value !== a[key])) continue;
      if (!groups.has(a.machine_id)) groups.set(a.machine_id, []);
      groups.get(a.machine_id).push(a);
      count++;
    }
    $("#agents-filters").hidden = !agents.length && !filtered;
    $("#agents-summary").hidden = $("#agents-clear").hidden = !filtered;
    $("#agents-count").textContent = `${count} of ${plural(agents.length, "agent")}`;
    panel.hidden = !count;
    empty.hidden = !!count;
    if (!count && !ctx.has("agents.list")) {
      empty.replaceChildren(el("h3", {}, "Agent listing unavailable"));
    } else if (!count) {
      const [title, text] = filtered ? ["No Matching Agents", "Try a different search or clear the filters."]
        : !activeMachines().length ? ["No Machines Yet", "Add a machine to run your first agent."]
        : !online ? ["No Machines Online", "Check the daemon on your machine or queue an agent for later."]
        : ["No Agents Running", "Start one on your machine."];
      empty.replaceChildren(el("h3", {}, title), el("p", {}, text), ...(!filtered && !start.hidden ? [button("Start Agent", launch, "primary sm")] : []));
    }
    const focused = document.activeElement?.dataset.agent;
    const ids = [...groups.keys()].sort((a, b) => Number(pinned.has(b)) - Number(pinned.has(a)));
    sync(panel, ids.map(id => card(id, groups.get(id), filtered)));
    for (const id of cards.keys()) if (!groups.has(id)) cards.delete(id);
    if (focused) panel.querySelector(`[data-agent="${CSS.escape(focused)}"]`)?.focus({ preventScroll: true });
    for (const cell of panel.querySelectorAll("[data-updated]")) cell.textContent = age(cell.dataset.updated);
  }

  async function refresh() {
    const version = ++revision;
    const [devices, roster] = await Promise.all([list(ctx, "machines.list"), list(ctx, "agents.list")]);
    if (signal.aborted || version !== revision) return;
    machines = devices;
    duplicateNames.clear();
    const names = new Set();
    for (const m of devices) {
      if (names.has(m.name)) duplicateNames.add(m.name);
      names.add(m.name);
    }
    byMachine = new Map(devices.map(m => [machineID(m), m]));
    agents = roster.sort((a, b) => Number(running(b)) - Number(running(a)) || Date.parse(b.updated_at) - Date.parse(a.updated_at));
    if (ctx.has("machines.list")) ctx.count("machines", activeMachines().length);
    if (ctx.has("agents.list")) ctx.count("agents", agents.length);
    if (agentsPage) drawAgents();
    else drawMachines();
  }

  const [directory, harnesses] = await Promise.all([
    agentsPage ? list(ctx, "people.list") : [],
    agentsPage && ctx.has("harnesses.list") ? ctx.invoke("harnesses.list") : [],
  ]);
  if (signal.aborted) return;
  add.addEventListener("click", handle(setup), { signal });
  if (agentsPage) {
    for (const p of directory) people.set("person:" + p.id, p.name);
    $(".page-sub").textContent = "Coding agents on the org’s machines. Open an agent to see its status and latest output.";
    $("#t-working").previousElementSibling.textContent = "Running Now";
    $(".page-actions").append(start);
    const filter = (key, label, display) => {
      const select = el("select", { class: "input", "aria-label": label, onchange: handle(drawAgents) });
      filters.set(key, { select, label, display });
      $("#agents-filters").append(el("div", { class: "agent-filter" }, select));
    };
    filter("state", "All Statuses", state => state[0].toUpperCase() + state.slice(1));
    filter("kind", "All Harnesses", kindName);
    filter("machine_id", "All Machines", machineName);
    filter("person_id", "All Owners", owner);
    search.addEventListener("input", handle(drawAgents), { signal });
    $("#agents-clear").addEventListener("click", handle(() => {
      search.value = "";
      for (const { select } of filters.values()) select.value = "";
      drawAgents();
      search.focus();
    }), { signal });
  } else {
    $(".page-sub").textContent = "Your computers running cdrop, their presence and active agents.";
    $("#machines-panel thead tr").cells[3].textContent = "Last Seen";
    $("#th-machine-actions").hidden = false;
  }
  await refresh();
  async function poll() {
    try {
      if (!document.hidden) {
        await refresh();
        await watch?.();
      }
    } catch (err) { report(err); }
    schedule();
  }
  function schedule() {
    if (!signal.aborted) timer = setTimeout(poll, watch ? 3000 : 10000);
  }
  schedule();
}
