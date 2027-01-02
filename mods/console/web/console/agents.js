import { el, icon, sync } from "../shared/dom.js";
import { loadAgentsLayout } from "./agents-layout.js";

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
  let linkedOwner = agentsPage ? new URLSearchParams(window.location.hash.split("?")[1]).get("owner") : null;
  if (!linkedOwner?.startsWith("person:")) linkedOwner = null;
  function clearLinkedOwner() {
    if (!linkedOwner) return;
    window.history.replaceState(window.history.state, "", "#agents");
    linkedOwner = null;
  }
  const me = "person:" + ctx.session.person.id;
  const $ = selector => root.querySelector(selector);
  const original = root.cloneNode(true);
  const panel = $(agentsPage ? "#agents-panel" : "#machines-panel");
  const empty = $(agentsPage ? "#agents-empty" : "#machines-empty");
  const add = $(".add-machine");
  const search = agentsPage ? $("#agents-search") : input({ type: "search", placeholder: "Search Machines", "aria-label": "Search Machines" });
  const filters = new Map(), cards = new Map(), folded = new Set(), pinned = new Set();
  const people = new Map(), groups = new Map(), parent = new Map();
  // Only stable principal IDs and personal layout preferences belong in storage.
  // Retain temporarily absent machines, but never render them from storage.
  const order = [];
  const machineKey = id => typeof id === "string" && /^machine:[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(id);
  const strings = value => Array.isArray(value) ? value.filter(id => typeof id === "string") : [];
  const normalize = () => order.sort((a, b) => Number(pinned.has(b)) - Number(pinned.has(a)));
  function restoreLayout(saved) {
    for (const group of Array.isArray(saved?.groups) ? saved.groups : []) {
      if (typeof group?.id !== "string" || !/^group:[0-9]{1,10}(-[0-9]{1,10}){3}$/.test(group.id) || groups.has(group.id)) continue;
      if (typeof group.name !== "string" || !group.name.trim() || group.name.includes("\0")) continue;
      const members = [...new Set(strings(group.members))].filter(id => machineKey(id) && !parent.has(id));
      if (!members.length) continue;
      groups.set(group.id, { id: group.id, name: group.name.slice(0, 48), members });
      for (const id of members) parent.set(id, group.id);
    }
    const valid = id => machineKey(id) || groups.has(id);
    for (const id of strings(saved?.folded)) if (valid(id)) folded.add(id);
    for (const id of strings(saved?.pinned)) if (valid(id) && !parent.has(id)) pinned.add(id);
    for (const id of new Set([...strings(saved?.order), ...groups.keys()])) {
      if (valid(id) && !parent.has(id)) order.push(id);
    }
    normalize();
  }
  let layout, layoutPending = agentsPage, layoutLocked = false;
  const layoutDisabled = () => layoutPending || layoutLocked;
  let machines = [], agents = [], byMachine = new Map(), dialog, watch, timer, revision = 0, rosterReady = false;
  const activeMachines = () => machines.filter(m => !m.revoked_at);
  const duplicateNames = new Set();
  const machineName = id => {
    const name = byMachine.get(id)?.name;
    if (!name) return "Machine " + short(id);
    return duplicateNames.has(name) ? `${name} · ${short(id)}` : name;
  };
  const owner = id => people.get(id) || (id === me ? ctx.session.person.name : short(id));
  const ownerMark = id => el("span", { class: "avatar sm", "aria-hidden": "true" }, id
    ? owner(id).trim().split(/\s+/).slice(0, 2).map(word => [...word][0]).join("").toUpperCase()
    : icon("users"));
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
  function form(label, fields, submit, reload = true) {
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
        if (reload) await refresh();
      } catch (err) {
        error.hidden = false;
        error.textContent = err.message;
        throw err;
      } finally { save.disabled = false; }
    }) }, fields, error, el("div", { class: "actions" }, button("Cancel", close), save));
  }

  function copy(text) {
    const box = el("button", { type: "button", class: "command", title: "Copy", onclick: handle(async () => {
      await navigator.clipboard.writeText(text);
      box.title = "Copied";
      box.lastChild.replaceWith(icon("check"));
    }) }, el("span", { class: "text" }, text), icon("copy"));
    return el("div", { class: "copy" }, box);
  }

  function setupSteps(code) {
    let lastCommand;
    function copyLogin(text) {
      const payload = el("span", { class: "text" }, text);
      const feedback = el("div", { class: "machine-copy-feedback", role: "status" });
      let reset, pending = false;
      const clear = () => {
        feedback.textContent = "";
        if (box.classList.contains("copied")) {
          box.classList.remove("copied");
          box.title = "Copy";
          box.lastChild.replaceWith(icon("copy"));
        }
      };
      const box = el("button", { type: "button", class: "command", title: "Copy", onclick: async () => {
        lastCommand = box;
        if (pending) return;
        pending = true;
        clearTimeout(reset);
        clear();
        const focus = document.activeElement;
        let copied = false;
        try {
          await navigator.clipboard.writeText(text);
          copied = true;
        } catch { /* Select the original text instead of involving the clipboard again. */ }
        pending = false;
        if (!box.isConnected || box.closest("[hidden], details:not([open]), dialog:not([open])")) return;
        if (copied) {
          box.classList.add("copied");
          box.title = "Copied";
          box.lastChild.replaceWith(icon("check"));
          feedback.textContent = "Copied to clipboard";
          reset = setTimeout(clear, 2000);
        } else {
          // A delayed denial must not replace the selection after the user moves on.
          if (lastCommand === box && document.activeElement === focus) getSelection().selectAllChildren(payload);
          feedback.textContent = "Clipboard unavailable. Copy manually, or press the command to select it again.";
        }
      } }, el("span", { class: "prompt", "aria-hidden": "true" }, "$"), payload, icon("copy"));
      return el("div", { class: "copy machine-login-copy" }, box, feedback);
    }

    const step = (n, text, ...body) => el("li", { class: "step" }, el("div", { class: "step-head" }, el("span", { class: "step-n", "aria-hidden": "true" }, n), text), body);
    const guide = el("a", { class: "link", href: "https://github.com/mupt-ai/context-drop/blob/main/client/release/transition.md#choose-and-verify-the-package",
      target: "_blank", rel: "noopener noreferrer" }, "Install the native cdrop CLI");
    const login = `login ${location.origin}`;
    const sideBySide = el("details", { class: "machine-side-by-side" },
      el("summary", {}, "Installed using the guide in step 1?"),
      note("Run this instead in a fresh terminal on the new machine. It keeps the native login separate from your legacy profile."),
      copyLogin(`CDROP_HOME="$HOME/.cdrop-native/state" "$HOME/.cdrop-native/bin/cdrop" ${login}`));
    return el("ol", { class: "steps-list copies" },
      step(1, guide),
      step(2, "On the new machine, if cdrop is already your native CLI", copyLogin(`cdrop ${login}`), sideBySide),
      code && step(3, "Enter the code from your terminal", field("Device code", code)));
  }

  function setup() {
    const code = input({ placeholder: "ABCD-EFGH", maxlength: 16, autocomplete: "off", required: "" });
    open("Add a Machine", form("Approve Device", [setupSteps(code),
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

  function browseMachine(id) {
    const roster = agents.filter(a => a.machine_id === id);
    const choices = roster.map(a => button([
      el("span", { class: "clip" }, a.name || short(a.id)),
      el("span", { class: "muted" }, kindName(a.kind)), status(a.state),
    ], () => details(a)));
    open(machineName(id), copy(id), roster.length ? el("div", { class: "machine-roster" }, choices)
      : note(ctx.has("agents.list") ? "No agents on this machine." : "Agent listing unavailable."));
  }

  const firstMachine = agentsPage ? [] : [el("h3", {}, "No Machines Yet"),
    el("p", {}, "On the new machine, follow these steps. Then use Add a Machine to approve its device code."), setupSteps()];
  const noMatch = agentsPage ? [] : [el("h3", {}, "No Matching Machines"),
    button("Clear Search", () => { search.value = ""; drawMachines(); search.focus(); })];

  function drawMachines() {
    const query = search.value.trim().toLowerCase();
    const shown = machines.filter(m => !query || [m.name, machineID(m), m.revoked_at ? "revoked" : m.online ? "online" : "offline"].join(" ").toLowerCase().includes(query));
    search.closest(".agent-filters").hidden = !machines.length && !query;
    panel.hidden = !shown.length;
    empty.hidden = !panel.hidden;
    if (panel.hidden) {
      sync(empty, query ? noMatch : firstMachine);
      return;
    }
    const canRename = ctx.has("machines.rename"), canRevoke = ctx.has("machines.revoke");
    const actions = canRevoke || (canRename && shown.some(m => !m.revoked_at));
    $("#th-machine-actions").hidden = !actions;
    const counts = new Map();
    for (const a of agents.filter(live)) counts.set(a.machine_id, (counts.get(a.machine_id) || 0) + 1);
    const rows = shown.map(m => {
      const id = machineID(m);
      const state = m.revoked_at ? "revoked" : m.online ? "online" : "offline";
      const key = JSON.stringify([m.name, state, m.revoked_at, m.created_at, counts.get(id), duplicateNames.has(m.name), actions]);
      const seen = m.last_seen_at ? when(m.last_seen_at) : "Never";
      const old = cards.get(id);
      if (old?.key === key) {
        // A heartbeat updates Last Seen without taking a focused control out of the row.
        if (old.seen.textContent !== seen) old.seen.textContent = seen;
        return old.node;
      }
      const seenCell = el("td", { class: "muted machine-seen" }, seen);
      const node = el("tr", {},
        el("td", { class: "name-cell" }, el("button", { type: "button", class: "machine-cell machine-browse", title: id,
          "aria-label": "Browse agents on " + machineName(id), onclick: handle(() => browseMachine(id)) },
          el("span", { class: "avatar machine-avatar", "aria-hidden": "true" }, icon("monitor")), el("span", {}, m.name)),
          duplicateNames.has(m.name) && el("span", { class: "chip" }, short(id))),
        el("td", { title: m.revoked_at && when(m.revoked_at) }, status(state)),
        el("td", { class: "num wide" }, ctx.has("agents.list") ? counts.get(id) || 0 : "–"),
        seenCell,
        el("td", { class: "muted wide" }, new Date(m.created_at).toLocaleDateString(undefined, { month: "short", day: "numeric", year: "numeric" })),
        actions && el("td", { class: "num" }, el("div", { class: "machine-actions" },
          !m.revoked_at && canRename && button("Rename", () => rename(m)),
          canRevoke && button(m.revoked_at ? "Retry Revocation" : "Remove", () => revoke(m)))));
      cards.set(id, { key, node, seen: seenCell });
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

  function ask(a) {
    const question = area("What do you want to know about the output?");
    const consent = el("input", { type: "checkbox", required: "", autocomplete: "off" });
    const pending = el("p", { class: "note", role: "status", hidden: "" }, "Waiting for the model. Closing this dialog won’t recall the request.");
    const target = `${a.name} · ${machineName(a.machine_id)} · ${a.id}`;
    open("Ask About Output", form("Ask", [note(target), field("Question", question),
      note("An isolated model answers from the latest output snapshot, not a transcript. The live agent won’t be contacted."),
      note("Up to 16 KiB of unredacted output may include secrets and can change before you submit. The model provider’s retention policy applies."),
      el("label", { class: "note" }, consent, " I agree to send my question and the latest output snapshot to the configured model provider."), pending], async () => {
      const text = question.value.trim();
      if (!text) throw new Error("Enter a question.");
      if (new TextEncoder().encode(text).length > 8192) throw new Error("Shorten your question to 8 KiB or less.");
      if (!consent.checked) throw new Error("Confirm sharing the output snapshot first.");
      consent.checked = false;
      question.readOnly = true;
      consent.disabled = true;
      pending.hidden = false;
      try {
        const result = await ctx.invoke("agents.ask", { target: a.id, question: text, "send-context": true });
        if (result?.source !== "output_snapshot" || typeof result.answer !== "string" || !result.answer.trim()) throw new Error("No snapshot answer available.");
        return () => open("Isolated Answer", note(target),
          note(result.truncated ? "The model used a truncated output snapshot (latest 16 KiB)." : "The model used the latest output snapshot."),
          el("pre", { class: "panel scroll agent-output", tabindex: 0 }, result.answer), button("Done", close));
      } finally {
        question.readOnly = false;
        consent.disabled = false;
        pending.hidden = true;
      }
    }, false));
  }

  function details(a) {
    const mine = a.person_id === me;
    const read = mine && ctx.has("agents.read");
    const info = el("div", { class: "hire-row" });
    const output = el("pre", { class: "panel scroll agent-output", tabindex: 0 }, "Loading output…");
    const askOutput = read && ctx.has("agents.ask") && button("Ask About Output", () => ask(a));
    if (askOutput) askOutput.hidden = true;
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
      read ? el("div", { class: "field" }, el("span", {}, "Latest output"), output, askOutput) : note(mine ? "Output is unavailable." : "Only the owner can inspect agent output here."), actions);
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
        if (askOutput) askOutput.hidden = !snapshot.output?.trim();
        const text = snapshot.output || (snapshot.agent.state === "queued" ? "Waiting for the machine to pick up the launch." : "No output reported.");
        if (output.textContent !== text) {
          const tail = output.scrollHeight <= output.scrollTop + output.clientHeight + 4;
          output.textContent = text;
          if (tail) output.scrollTop = output.scrollHeight;
        }
        if (!live(snapshot.agent)) watch = null;
      } catch (err) {
        if (dialog === box) {
          if (askOutput) askOutput.hidden = true;
          output.textContent = "Couldn’t load output. Retrying…";
          report(err);
        }
      } finally { busy = false; }
    };
    void watch();
  }

  function copyCell(value, label, cls = "") {
    return el("button", { type: "button", class: "copy-cell " + cls, title: "Copy " + value, "aria-label": "Copy " + value,
      onclick: handle(async event => {
        event.stopPropagation();
        const cell = event.currentTarget;
        await navigator.clipboard.writeText(value);
        cell.classList.add("copied");
        cell.title = "Copied";
        setTimeout(() => { cell.classList.remove("copied"); cell.title = "Copy " + value; }, 1500);
      }) }, label);
  }

  function row(a) {
    const name = owner(a.person_id);
    const logo = ["claude", "codex", "pi", "opencode", "antigravity"].includes(a.kind)
      ? icon(a.kind === "antigravity" ? "agy" : a.kind, "agent-logo") : icon("bot", "icon agent-logo");
    return el("tr", { class: "agent", onclick: handle(() => { if (getSelection().isCollapsed) details(a); }) },
      el("td", { title: `${kindName(a.kind)} · ${a.id}` },
        el("div", { class: "agent-id" },
          el("button", { class: "sr-only", type: "button", "data-agent": a.id }, "Open " + (a.name || short(a.id))),
          el("span", { class: "agent-harness" }, logo),
          copyCell(a.id, short(a.id), "id"),
          running(a) && (ctx.has("messages.send") || ctx.has("messages.ask")) && el("button", { class: "icon-btn sm agent-message", type: "button", "aria-label": "Message " + (a.name || short(a.id)), onclick: handle(e => { e.stopPropagation(); compose(a); }) }, icon("message")),
          a.name && el("span", { class: "agent-compact-name clip", title: a.name }, a.name))),
      el("td", {}, status(a.state)), el("td", { class: "muted agent-active", title: when(a.updated_at), "data-updated": a.updated_at }, age(a.updated_at)),
      el("td", { class: "agent-owner", title: name }, ownerMark(a.person_id), el("span", { class: "sr-only" }, name)),
      el("td", { class: "muted agent-kind" }, kindName(a.kind)), el("td", { class: "agent-name" }, a.name && copyCell(a.name, a.name)));
  }

  const itemName = id => groups.get(id)?.name ?? machineName(id);
  const siblings = id => groups.get(parent.get(id))?.members ?? order;
  const toggle = (set, id) => set.has(id) ? set.delete(id) : set.add(id);

  function saveLayout(id, focus = ".item-more") {
    for (const [key, group] of groups) {
      if (group.members.length) continue;
      groups.delete(key);
      order.splice(order.indexOf(key), 1);
      pinned.delete(key);
      folded.delete(key);
    }
    normalize();
    layout.save({ order, groups: [...groups.values()], pinned: [...pinned], folded: [...folded] });
    drawAgents();
    const target = cards.get(id)?.node;
    const visible = target?.getClientRects().length ? target : cards.get(parent.get(id))?.node;
    visible?.querySelector(focus)?.focus({ preventScroll: true });
  }

  // A machine has exactly one home. Pinning belongs to top-level items only.
  function move(id, group, anchor, after = false) {
    const source = siblings(id);
    source.splice(source.indexOf(id), 1);
    parent.delete(id);
    if (group) {
      pinned.delete(id);
      parent.set(id, group);
    }
    const target = siblings(id);
    const at = target.indexOf(anchor);
    target.splice(at < 0 ? target.length : at + Number(after), 0, id);
  }

  function nameGroup(id, partner) {
    const existing = groups.get(id);
    const name = input({ value: existing?.name ?? "", maxlength: 48, required: "", autocomplete: "off" });
    open(existing ? "Rename Group" : "New Group", form(existing ? "Save" : "Create Group", [field("Name", name)], () => {
      const value = name.value.trim();
      if (!value) throw new Error("Enter a group name.");
      return () => {
        if (layoutLocked) return;
        if (existing) {
          existing.name = value;
          saveLayout(id);
          return;
        }
        const key = "group:" + crypto.getRandomValues(new Uint32Array(4)).join("-");
        const spot = partner || parent.get(id) || id;
        order.splice(order.indexOf(spot), 0, key);
        groups.set(key, { id: key, name: value, members: [] });
        if (pinned.has(spot)) pinned.add(key);
        if (partner) move(partner, key);
        move(id, key);
        saveLayout(key);
      };
    }, false));
    name.select();
  }

  function itemActions(id) {
    const group = groups.get(id), home = parent.get(id);
    const items = [];
    const action = (label, run) => items.push(button(label, () => { close(); if (!layoutLocked) run(); }));
    if (!home) action(pinned.has(id) ? "Unpin" : "Pin to Top", () => { toggle(pinned, id); saveLayout(id); });
    const adjacent = siblings(id).filter(key => pinned.has(key) === pinned.has(id) && cards.get(key)?.node.isConnected);
    const index = adjacent.indexOf(id);
    if (index > 0) action("Move Up", () => { move(id, home, adjacent[index - 1]); saveLayout(id); });
    if (index + 1 < adjacent.length) action("Move Down", () => { move(id, home, adjacent[index + 1], true); saveLayout(id); });
    if (group) {
      action("Rename Group", () => nameGroup(id));
      action("Ungroup", () => {
        const members = [...group.members];
        for (const member of members) {
          move(member, null, id);
          if (pinned.has(id)) pinned.add(member);
        }
        saveLayout(members[0]);
      });
    } else {
      if (home) action("Remove from Group", () => { move(id, null, home, true); saveLayout(id); });
      action("New Group…", () => nameGroup(id));
      for (const target of groups.values()) {
        if (target.id !== home) action("Move to “" + target.name + "”", () => { move(id, target.id); saveLayout(id); });
      }
    }
    open(itemName(id), el("div", { class: "layout-actions" }, items));
  }

  // Native dragging provides edge scrolling and Escape cancellation. No machine
  // identifiers or names are put on the system drag clipboard.
  let drag;
  function endDrag() {
    if (!drag || signal.aborted) return;
    drag.node.classList.remove("drag-source");
    drag.target?.classList.remove(drag.marker);
    drag = null;
    drawAgents();
  }

  function dropTarget(event) {
    if (!drag) return;
    const { id, node } = drag;
    drag.target?.classList.remove(drag.marker);
    drag.target = null;
    const machine = !groups.has(id);
    let target = event.target.closest(machine ? "[data-item]" : ".machine-group, .agent-card");
    if (!target || !panel.contains(target) || node.contains(target)) return;
    if (!machine) target = target.closest(".machine-group") || target;
    const key = target.dataset.item;
    const rect = target.getBoundingClientRect();
    const y = event.clientY - rect.top;
    const after = y > rect.height / 2;
    const center = Math.min(y, rect.height - y) > Math.min(14, rect.height / 4);
    const into = machine && groups.has(key) && center;
    const pair = machine && !groups.has(key) && !parent.has(key) && Math.abs(y - rect.height / 2) < Math.min(24, rect.height / 4);
    const marker = into || pair ? "drop-into" : after ? "drop-after" : "drop-before";
    target.classList.add(marker);
    Object.assign(drag, { target, marker, key, after, into, pair });
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
  }

  if (agentsPage) {
    panel.addEventListener("dragover", dropTarget, { signal });
    panel.addEventListener("dragleave", event => {
      if (drag && !panel.contains(event.relatedTarget)) drag.target?.classList.remove(drag.marker);
    }, { signal });
    panel.addEventListener("drop", handle(event => {
      dropTarget(event);
      if (!drag?.target) return;
      const { id, key, after, into, pair } = drag;
      endDrag();
      if (pair) return nameGroup(id, key);
      if (into) move(id, key);
      else move(id, parent.get(key), key, after);
      saveLayout(id);
    }), { signal });
  }

  function heading(node, head, tools, id, filtered) {
    const name = itemName(id), shut = !layoutLocked && !filtered && folded.has(id);
    node.dataset.item = id;
    head.draggable = !layoutDisabled();
    head.ondragstart = event => {
      if (layoutDisabled() || drag || event.target.closest("button")) return event.preventDefault();
      event.dataTransfer.effectAllowed = "move";
      drag = { node, id };
      node.classList.add("drag-source");
    };
    head.ondragend = endDrag;
    head.onclick = handle(event => {
      if (layoutDisabled() || filtered || drag || event.target.closest(".item-tools button:not(.fold)")) return;
      toggle(folded, id);
      saveLayout(id, ".fold");
    });
    const tool = (cls, title, symbol, run) => el("button", { type: "button", class: "icon-btn sm " + cls,
      title, "aria-label": title, disabled: layoutDisabled() ? "" : undefined, onclick: handle(() => { if (!layoutDisabled()) run(); }) }, icon(symbol));
    tools.append(el("span", { class: "item-tools" },
      el("button", { class: "sr-only fold", type: "button", hidden: filtered ? "" : undefined, disabled: layoutDisabled() ? "" : undefined, "aria-expanded": !shut }, (shut ? "Expand " : "Collapse ") + name),
      pinned.has(id) && tool("pin-btn", "Unpin " + name, "pin", () => { pinned.delete(id); saveLayout(id); }),
      tool("item-more", "Arrange " + name, "more", () => itemActions(id))));
  }

  function drawLayout(rows, filtered) {
    const known = new Set(order);
    for (const { machine_id: id } of agents) {
      if (known.has(id) || parent.has(id)) continue;
      order.push(id);
      known.add(id);
    }
    normalize();
    const nodes = [], visible = new Set(rows.keys());
    const render = id => card(id, rows.get(id), filtered);
    for (const id of order) {
      const group = groups.get(id);
      if (!group) {
        if (rows.has(id)) nodes.push(render(id));
        continue;
      }
      const members = group.members.filter(key => rows.has(key));
      if (!members.length) continue;
      visible.add(id);
      const shut = !layoutLocked && !filtered && folded.has(id);
      const count = members.reduce((sum, key) => sum + rows.get(key).length, 0);
      const key = JSON.stringify([group.name, members.length, count, shut, filtered, pinned.has(id), layoutDisabled()]);
      if (cards.get(id)?.key !== key) {
        const head = el("div", { class: "machine-group-head" }, el("span", { class: "machine-group-icon" }, icon("folder")),
          el("span", { class: "machine-group-name", title: group.name }, group.name),
          el("span", { class: "machine-group-detail" }, `${plural(members.length, "machine")} · ${plural(count, "agent")}`));
        const node = el("section", { class: "machine-group" + (shut ? " folded" : "") }, head,
          el("div", { class: "machine-group-body", hidden: shut ? "" : undefined }));
        heading(node, head, head, id, filtered);
        cards.set(id, { key, node });
      }
      const { node } = cards.get(id);
      sync(node.lastElementChild, shut ? [] : members.map(render));
      nodes.push(node);
    }
    sync(panel, nodes);
    for (const id of cards.keys()) if (!visible.has(id)) cards.delete(id);
  }

  function card(id, rows, filtered) {
    const name = machineName(id), machine = byMachine.get(id);
    const shut = !layoutLocked && !filtered && folded.has(id);
    const key = JSON.stringify([name, machine?.online, machine?.revoked_at, shut, filtered, pinned.has(id), parent.get(id), layoutDisabled(), rows]);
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
    heading(node, table.tHead, head, id, filtered);
    table.tBodies[0].hidden = shut;
    if (!shut) table.tBodies[0].append(...rows.map(row));
    cards.set(id, { key, node });
    return node;
  }

  const compactFilters = matchMedia("(max-width: 560px)");
  const firstAgentMachine = agentsPage ? [
    el("h3", {}, "No Machines Yet"),
    el("p", {}, "Connect a machine to run your first agent."),
    el("ol", { class: "steps-list agent-setup-steps", role: "list" }, [
      ["Set Up the Native CLI", "Follow the setup guide on the computer you want to connect."],
      ["Approve the Device", "Enter the code from your terminal using Add a Machine."],
    ].map(([title, text], i) => el("li", {},
      el("div", { class: "step-head" }, el("span", { class: "step-n", "aria-hidden": "true" }, i + 1), title),
      el("p", {}, text)))),
    el("a", { class: "btn outline sm agent-setup-link", href: "#machines" }, "See Setup on Machines", icon("chevron")),
  ] : [];

  function drawAgents() {
    if (drag) return; // Keep pointer targets stable across a roster refresh.
    const online = activeMachines().filter(m => m.online).length;
    const tile = (id, value, detail) => {
      $("#t-" + id).textContent = value;
      $("#t-" + id + "-d").textContent = detail;
    };
    tile("agents", agents.length, plural(new Set(agents.map(a => a.machine_id)).size, "machine"));
    const failed = agents.filter(a => a.state === "failed").length;
    const queued = agents.filter(a => a.state === "queued").length;
    tile("working", agents.filter(running).length, queued || !failed ? `${queued} queued` : "");
    if (failed) $("#t-working-d").append(queued ? " · " : "", el("span", { class: "warn" }, `${failed} failed`));
    tile("machines", online, `of ${activeMachines().length} owned`);
    start.hidden = !activeMachines().length || !harnesses.length || !ctx.has("agents.start");
    add.classList.toggle("primary", start.hidden);
    add.classList.toggle("outline", !start.hidden);
    const query = search.value.trim().toLowerCase();
    const words = query ? query.split(/\s+/) : [];
    const rows = new Map();
    let filtered = !!query, count = 0;
    for (const [key, filter] of filters) {
      const { select, label, compactLabel, display } = filter;
      const current = select.value;
      // Keep a selected value (including a linked owner) when the roster stops listing it.
      const values = [...new Set([...agents.map(a => a[key]), current].filter(Boolean))];
      values.sort((a, b) => display(a).localeCompare(display(b)));
      const options = [option("", compactFilters.matches ? compactLabel : label), ...values.map(value => option(value, display(value)))];
      const signature = JSON.stringify(options.map(o => [o.value, o.textContent]));
      if (signature !== filter.signature) {
        select.replaceChildren(...options);
        select.value = current;
        filter.signature = signature;
      }
      if (filter.leadValue !== current && key === "person_id") {
        filter.lead.replaceChildren(ownerMark(current));
        filter.leadValue = current;
      }
      select.title = current ? display(current) : label;
      filtered ||= !!current;
    }
    for (const a of agents) {
      if (words.length) {
        const text = [a.name, a.id, a.state, a.machine_id, machineName(a.machine_id), groups.get(parent.get(a.machine_id))?.name, owner(a.person_id), kindName(a.kind)].join(" ").toLowerCase();
        if (!words.every(word => text.includes(word))) continue;
      }
      if ([...filters].some(([key, f]) => f.select.value && f.select.value !== a[key])) continue;
      if (!rows.has(a.machine_id)) rows.set(a.machine_id, []);
      rows.get(a.machine_id).push(a);
      count++;
    }
    $("#agents-filters").hidden = !agents.length && !filtered;
    $("#agents-summary").hidden = $("#agents-clear").hidden = !filtered;
    $("#agents-count").textContent = `${count} of ${plural(agents.length, "agent")}`;
    panel.hidden = !count;
    empty.hidden = !!count;
    if (!count && !ctx.has("agents.list")) {
      empty.replaceChildren(el("h3", {}, "Agent listing unavailable"));
    } else if (!count && !filtered && ctx.has("machines.list") && !machines.length) {
      sync(empty, firstAgentMachine);
    } else if (!count) {
      const [title, text] = filtered ? ["No Matching Agents", "Try a different search or clear the filters."]
        : !activeMachines().length ? ["No Machines Yet", "Add a machine to run your first agent."]
        : !online ? ["No Machines Online", "Check the daemon on your machine or queue an agent for later."]
        : ["No Agents Running", "Start one on your machine."];
      empty.replaceChildren(el("h3", {}, title), el("p", {}, text), ...(!filtered && !start.hidden ? [button("Start Agent", launch, "primary sm")] : []));
    }
    const active = document.activeElement;
    const focused = active.closest("[data-item]")?.dataset.item;
    const agent = active.closest("tr.agent")?.querySelector("[data-agent]")?.dataset.agent;
    const control = [".fold", ".pin-btn", ".item-more", ".agent-name .copy-cell", ".copy-cell.id", ".icon-btn", "[data-agent]"].find(selector => active.matches(selector));
    drawLayout(rows, filtered);
    if (focused && control && active !== document.activeElement) {
      const node = agent ? panel.querySelector(`[data-agent="${CSS.escape(agent)}"]`)?.closest("tr") : cards.get(focused)?.node;
      node?.querySelector(control)?.focus({ preventScroll: true });
    }
    for (const cell of panel.querySelectorAll("[data-updated]")) cell.textContent = age(cell.dataset.updated);
  }

  // Keep the live region mounted so the failure is announced without moving focus.
  const refreshAlert = !agentsPage && el("div", { role: "alert" });
  async function refresh({ polling = false } = {}) {
    const version = ++revision;
    let devices, roster;
    try {
      [devices, roster] = await Promise.all([list(ctx, "machines.list"), list(ctx, "agents.list")]);
    } catch (err) {
      if (!polling || !refreshAlert) throw err;
      if (!signal.aborted && version === revision && !refreshAlert.hasChildNodes()) {
        refreshAlert.append(el("p", { class: "notice warning machines-refresh-warning" }, "Couldn’t refresh Machines. Retrying automatically."));
      }
      return false;
    }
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
    rosterReady = true;
    if (agentsPage) drawAgents();
    else {
      drawMachines();
      refreshAlert.replaceChildren();
    }
  }

  const layoutNotice = agentsPage && el("p", { class: "note", role: "alert", hidden: "" });
  const notifyLayout = (message, locked) => {
    layoutNotice.hidden = !message;
    layoutNotice.textContent = message;
    if (locked && !layoutLocked) {
      layoutLocked = true;
      if (drag) endDrag();
      else if (rosterReady) drawAgents();
    }
  };
  if (agentsPage) {
    panel.before(layoutNotice);
    // A healthy roster is useful even while preference storage is slow.
    void loadAgentsLayout(ctx, "console:agent-layout:" + me, notifyLayout).then(saved => {
      if (signal.aborted) return;
      layout = saved;
      layoutPending = false;
      order.length = 0;
      restoreLayout(saved.layout);
      if (rosterReady) drawAgents();
    }).catch(report);
  }
  const [directory, harnesses] = await Promise.all([
    agentsPage ? list(ctx, "people.list") : [],
    agentsPage && ctx.has("harnesses.list") ? ctx.invoke("harnesses.list") : [],
  ]);
  if (signal.aborted) return;
  add.addEventListener("click", handle(setup), { signal });
  if (agentsPage) {
    for (const p of directory) people.set("person:" + p.id, p.name);
    if (ctx.has("people.list")) ctx.count("people", directory.length);
    $("#t-working").previousElementSibling.textContent = "Running Now";
    $(".page-actions").append(start);
    const filter = (key, label, compactLabel, display, initial) => {
      const select = el("select", { class: "input", "aria-label": label, onchange: handle(() => {
        if (key === "person_id" && select.value !== linkedOwner) clearLinkedOwner();
        drawAgents();
      }) },
        option("", label), initial && option(initial, display(initial)));
      if (initial) select.value = initial;
      const lead = key === "person_id" && el("span", { class: "agent-filter-owner", "aria-hidden": "true" });
      filters.set(key, { select, label, compactLabel, display, lead });
      $("#agents-filters").append(el("div", { class: "agent-filter select" + (key === "machine_id" ? " agent-filter-machine" : "") }, select, lead, icon("down")));
    };
    filter("machine_id", "All Machines", "Machines", machineName);
    filter("person_id", "All Owners", "Owners", owner, linkedOwner);
    filter("kind", "All Harnesses", "Harness", kindName);
    filter("state", "All Statuses", "Status", state => state[0].toUpperCase() + state.slice(1));
    compactFilters.addEventListener("change", handle(drawAgents), { signal });
    search.addEventListener("input", handle(drawAgents), { signal });
    $("#agents-clear").addEventListener("click", handle(() => {
      search.value = "";
      clearLinkedOwner();
      for (const { select } of filters.values()) select.value = "";
      drawAgents();
      search.focus();
    }), { signal });
  } else {
    panel.before(refreshAlert, el("div", { class: "agent-filters" }, el("div", { class: "agent-filter agent-search" }, search)));
    search.addEventListener("input", handle(drawMachines), { signal });
  }
  await refresh();
  async function poll() {
    try {
      if (!document.hidden && await refresh({ polling: true }) !== false) await watch?.();
    } catch (err) { report(err); }
    schedule();
  }
  function schedule() {
    if (!signal.aborted) timer = setTimeout(poll, watch ? 3000 : 10000);
  }
  schedule();
}
