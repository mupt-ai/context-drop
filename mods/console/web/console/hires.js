import { el, icon } from "../shared/dom.js";

const div = (cls, ...children) => el("div", { class: cls }, children);
const note = (...text) => el("p", { class: "hire-none" }, text);
const chip = text => el("span", { class: "chip" }, text);
const transcript = text => el("pre", { class: "hire-prompt" }, text);
const avatar = () => el("span", { class: "avatar agent-avatar lg" }, icon("bot"));
const card = (title, ...body) => el("section", { class: "hire-card" },
  div("hire-card-head", div("heading", el("h2", {}, title))), body);
const row = (label, value) => div("hire-row", el("span", { class: "hire-label" }, label),
  div(value?.classList?.contains("input") ? "hire-value wide" : "hire-value", value));
const input = (label, placeholder, maxlength = 256) => el("input", {
  class: "input", required: "", "aria-label": label, placeholder, maxlength, autocomplete: "off",
});
const area = (label, maxlength) => el("textarea", { class: "input new-hire-prompt hire-access-paths", rows: 4,
  "aria-label": label, placeholder: label, maxlength, required: "" });
const select = (label, choices) => el("select", { class: "input", "aria-label": label },
  choices.map(([value, text]) => el("option", { value }, text)));
const submit = text => el("button", { class: "btn primary sm", type: "submit" }, text);
const titleCase = word => word[0].toUpperCase() + word.slice(1);
const rosterHref = "#hires";
const detailHref = (hire, tab) => `${rosterHref}/id/${hire.id}/${tab.toLowerCase()}`;
const missingHire = "That hire link is unavailable.";

function hireRoute(fragment) {
  // Decode after splitting so a legacy name may contain an encoded slash.
  const parts = fragment.slice(rosterHref.length + 1).split("/");
  try {
    if (parts.length === 3 && parts[0] === "id") {
      const id = parts[1];
      if (/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(id)) return { id, tab: decodeURIComponent(parts[2]) };
    } else if (parts.length <= 2 && parts[0]) {
      return { name: decodeURIComponent(parts[0]), tab: decodeURIComponent(parts[1] || "") };
    }
  } catch (err) {
    if (!(err instanceof URIError)) throw err;
  }
}

// Delegate clicks and submissions so paged-out turns can be collected.
function controls(ctx) {
  const { signal, root } = ctx;
  const actions = new WeakMap();
  let busy = false;
  function bind(node, run) {
    actions.set(node, run);
    return node;
  }
  async function handle(event) {
    const node = event.type === "submit" ? event.target : event.target.closest("[data-action]");
    if (!actions.has(node)) return;
    event.preventDefault();
    if (busy) return;
    busy = true;
    root.setAttribute("aria-busy", "true");
    try {
      await actions.get(node)();
    } catch (err) {
      if (!signal.aborted) ctx.error(err);
    } finally {
      busy = false;
      if (!signal.aborted) root.removeAttribute("aria-busy");
    }
  }
  root.addEventListener("click", handle, { signal });
  root.addEventListener("submit", handle, { signal });
  signal.addEventListener("abort", () => root.removeAttribute("aria-busy"), { once: true });
  return {
    button: (text, run, style = "outline") => bind(el("button", {
      type: "button", class: `btn sm ${style}`, "data-action": "",
    }, text), run),
    link: (cls, text, run, attrs) => bind(el("a", { class: cls, href: "#", "data-action": "", ...attrs }, text), run),
    routeLink: (attrs, ...children) => el("a", { ...attrs, onclick: event => {
      // A same-window navigation would abort the current page's pending action.
      if (busy && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) event.preventDefault();
    } }, children),
    form: (run, ...children) => bind(el("form", { class: "hire-card" }, children), run),
    bind,
  };
}

async function all(ctx, method, size) {
  const items = [];
  let after;
  do {
    ctx.signal.throwIfAborted();
    const page = await ctx.invoke(method, after ? { after } : {}) || [];
    items.push(...page);
    after = page.length === size ? page.at(-1).id : null;
  } while (after);
  return items;
}

export async function mount(ctx) {
  const ui = controls(ctx);
  if (ctx.page === "credentials") return credentials(ctx, ui);
  const { root, signal, has, invoke } = ctx;
  const me = ctx.session.credential.identity_id;
  let fragment = window.location.hash;
  const current = () => !signal.aborted && window.location.hash === fragment;
  function address(href, push = false) {
    if (href === fragment) return;
    if (push) window.history.pushState(null, "", href);
    else window.history.replaceState(window.history.state, "", href);
    fragment = href;
  }
  const { button, link, routeLink, form, bind } = ui;
  const list = root.querySelector("#hire-list");
  const panel = list.querySelector("#hire-panel");
  const empty = list.querySelector("#hire-empty");
  const detail = root.querySelector("#hire-detail");
  const create = bind(list.querySelector("#hire-new"), newHire);
  create.dataset.action = "";
  create.hidden = true;
  list.hidden = false;
  detail.hidden = panel.hidden = true;
  empty.hidden = false;
  empty.replaceChildren(el("p", { role: "status" }, "Loading hires…"));
  list.querySelector(".page-sub").textContent = "Agents that process messages and events with a dedicated worker.";
  const refresh = button("Refresh", openRoute);
  refresh.hidden = true;
  create.before(refresh);
  signal.addEventListener("abort", () => {
    refresh.remove();
    panel.replaceChildren();
    detail.replaceChildren();
    empty.replaceChildren();
  }, { once: true });
  const back = () => {
    const attrs = { "aria-label": "Back to Hires" };
    // The unsaved New Hire editor still lives on the roster entry.
    return fragment === rosterHref ? link("back", icon("chevron-left"), roster, { ...attrs, href: rosterHref }) :
      routeLink({ ...attrs, class: "back", href: rosterHref }, icon("chevron-left"));
  };
  const showDetail = (...children) => {
    list.hidden = true;
    detail.hidden = false;
    detail.replaceChildren(...children);
  };
  const canList = has("hires.list");
  const hires = () => canList ? all(ctx, "hires.list", 50) : [];
  async function get(id) {
    try {
      return await invoke("hires.get", { id });
    } catch (err) {
      // The API intentionally gives the same response for missing and inaccessible IDs.
      if (err.code !== "unavailable") throw err;
    }
  }
  const notice = el("p", { class: "hire-none", role: "status", hidden: "" });
  panel.before(notice);
  async function roster(message) {
    renderRoster(await hires(), message);
  }
  function renderRoster(items, message) {
    if (!current()) return;
    address(rosterHref);
    ctx.count("hires", items.length);
    notice.hidden = !message;
    notice.textContent = message || "";
    create.hidden = !has("hires.create");
    refresh.hidden = !canList;
    list.hidden = false;
    detail.hidden = true;
    detail.replaceChildren();
    panel.hidden = !items.length;
    empty.hidden = !!items.length;
    empty.replaceChildren(el("h3", {}, canList ? "No Hires Yet" : "Hires Unavailable"),
      el("p", {}, canList ? "Create an agent and connect its worker to start processing messages." : "You don’t have access to the hire list."));
    panel.replaceChildren(...items.map(h => {
      const status = { active: "online", paused: "blocked", fired: "offline" }[h.state];
      const href = detailHref(h, has("hires.history") ? "Activity" : "Overview");
      const field = (name, value) => [el("dt", {}, name), el("dd", {}, value)];
      const name = routeLink({ class: "hire-name", href }, avatar(), el("span", { class: "clip", title: h.name }, h.name));
      return el("li", { class: "hire-tile", onclick: event => {
        if (!event.target.closest("a") && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) name.click();
      } }, div("hire-identity", name),
        el("span", { class: `status st-${status}` }, el("span", { class: "dot" }), titleCase(h.state)),
        el("dl", {}, field("Model", h.model), field("Created By", h.owner === me ? "You" : h.owner),
          field("Finished", `${h.finished} of ${h.submitted}`), field("Hire ID", h.id)));
    }));
  }

  function settingsForm(current, save, cancel) {
    const name = input("Name", "Name your hire");
    const model = input("Model", "Exact model label on the worker");
    const instructions = area("What should this hire do? (optional)", 16384);
    instructions.required = false;
    if (current) {
      name.value = current.name;
      model.value = current.model;
      instructions.value = current.instructions;
    }
    // Textareas normalize line endings. Preserve untouched instructions verbatim.
    const initial = instructions.value;
    return form(() => save({ name: name.value.trim(), model: model.value.trim(),
      instructions: current && instructions.value === initial ? current.instructions : instructions.value }),
    note("Instructions apply to every sender. Keep private information out."),
    current && note("Changes apply to the next claim, including queued messages. Wait for running work to finish before saving. Pause before switching models and configure the worker to match before resuming."),
    row("Name", name), row("Model", model), row("Instructions", instructions),
    div("hire-foot", button("Cancel", cancel), submit(current ? "Save Changes" : "Create Hire")));
  }

  function newHire() {
    const editor = settingsForm(null, async values => {
      const h = await invoke("hires.create", values);
      if (!signal.aborted) await show(h, "Overview");
    }, roster);
    showDetail(div("page-head", div("heading", back(), el("h1", {}, "New Hire"))), editor);
    editor.querySelector("input").focus();
  }

  async function show(h, requested = "", after = 0, replace = false) {
    const { id } = h;
    const owner = h.owner === me;
    const active = h.state === "active";
    const editable = owner && h.state !== "fired";
    const call = (method, data) => invoke(`hires.${method}`, { id, ...data });
    const reload = async (cursor = after) => {
      const latest = has("hires.get") ? await get(id) : (await hires()).find(item => item.id === id);
      if (!current()) return;
      return latest ? show(latest, tab, cursor, true) : roster(missingHire);
    };
    const lifecycle = (method, warning) => editable && has(`hires.${method}`) && button(titleCase(method), async () => {
      if (warning && !confirm(`${titleCase(method)} ${h.name}? ${warning}`)) return;
      const updated = await call(method);
      if (!signal.aborted) await show(updated, "Overview");
    }, method === "fire" ? "danger" : "outline");
    const tabs = {
      Activity: has("hires.history") && activity,
      Overview: overview,
      Settings: editable && has("hires.readSettings") && has("hires.update") && settings,
      Permissions: editable && permissions,
      Tools: editable && has("hires.tools") && (() => tools(ctx, ui, h, reload)),
      Events: editable && has("hires.subscription") && (() => events(ctx, ui, h, reload)),
      Memory: owner && has("hires.readMemory") && memory,
    };
    const available = Object.keys(tabs).filter(key => tabs[key]);
    // The old Prompt bookmark can open native Instructions, not a legacy editor.
    const section = requested.toLowerCase();
    const match = available.find(key => key.toLowerCase() === (section === "prompt" ? "settings" : section));
    const tab = match || (tabs.Activity ? "Activity" : "Overview");
    let body;
    try {
      body = await tabs[tab]();
    } catch (err) {
      if (err.code !== "unavailable") throw err;
      if (current()) await roster(missingHire);
      return;
    }
    if (!current()) return;
    // Resolving an incoming URL or refreshing replaces; finishing an action adds a distinct tab entry.
    if (canList) address(detailHref(h, tab), !replace);
    showDetail(div("page-head", div("heading", back(), avatar(), el("h1", {}, h.name),
      el("span", { class: "hire-facts" }, chip(titleCase(h.state)), chip(h.model), chip(owner ? "Owner" : "Delegate"))),
      div("page-actions", button("Refresh", reload), active ? lifecycle("pause", "This interrupts current work and blocks new messages.") : lifecycle("resume"),
        lifecycle("fire", "This permanently cancels pending work and removes worker and delegate access. History and owner memory remain."))),
    el("nav", { class: "hire-tabs", "aria-label": "Hire sections" }, available.map(key => {
      const attrs = { "data-title": key, "aria-current": key === tab ? "page" : undefined };
      return canList ? routeLink({ ...attrs, href: detailHref(h, key) }, key) : link("", key, () => show(h, key), attrs);
    })),
    div("hire-stack", requested && !match && el("p", { class: "hire-none", role: "status" }, `That hire section is unavailable. Showing ${tab} instead.`), body));
    detail.querySelector('[aria-current="page"]').scrollIntoView({ block: "nearest", inline: "nearest" });

    function overview() {
      return card("Hire", row("Hire ID", id), row("Worker identity", h.agent), row("Model", h.model), row("Owner", h.owner),
        row("Delegate", h.delegate || "None"), row("Finished", `${h.finished} of ${h.submitted}`),
        editable && note("Active hires need a separately configured worker using this hire ID and exact model. Active status does not mean a worker is connected."),
        editable && has("auth.listCredentials") && div("hire-foot", button("Manage Credentials", () => ctx.go("credentials"))));
    }
    async function settings() {
      const current = await call("readSettings");
      return settingsForm(current, async values => {
        let updated;
        try {
          updated = await call("update", { revision: current.revision, ...values });
        } catch (err) {
          if (err.code !== "unavailable") throw err;
          throw new Error("Not saved. Work may be running or the hire may have changed. Copy your edits before refreshing.");
        }
        if (!signal.aborted) await show(updated, "Overview");
      }, () => show(h, "Overview"));
    }
    async function memory() {
      const snapshot = await call("readMemory");
      return card("Owner Memory", row("Revision", snapshot.revision), snapshot.text ? transcript(snapshot.text) : note("No memory saved yet."));
    }
    function permissions() {
      const principal = input("Delegate", "Principal ID");
      const set = async value => {
        if (value === h.delegate || !confirm(`${value ? `Give ${value} access` : "Revoke access"}? Changing delegates clears delegate memory and all tool grants.`)) return;
        const updated = await call("delegate", { principal: value });
        if (!signal.aborted) await show(updated, tab);
      };
      return [card("Delegate", row("Current delegate", h.delegate || "None"),
        note("One delegate can send messages and view their own turns. Their messages can incur model costs."),
        h.delegate && has("hires.delegate") && div("hire-foot", button("Revoke Access", () => set("")))),
      has("hires.delegate") && form(() => set(principal.value.trim()), row("New delegate", principal),
        note("Enter a full person:, agent:, machine: or key: ID."), div("hire-foot", submit(h.delegate ? "Replace Delegate" : "Add Delegate")))];
    }
    async function activity() {
      const turns = await call("history", { after }) || [];
      const message = area("Message " + h.name, 8192);
      const next = turns.at(-1)?.sequence;
      const compose = active && has("hires.send") && form(async () => {
        const sent = await call("send", { text: message.value });
        message.value = "";
        if (!signal.aborted) await reload(sent.sequence - 1);
      }, row("Message", message), div("hire-foot", submit("Send")));
      return [compose, !owner && note("Only messages from your current assignment are visible."),
        div("hire-acts", after > 0 && button("First Turns", () => reload(0)),
          turns.length === 8 && next < h.submitted && button("Next Turns", () => reload(next)),
          h.submitted > 8 && after !== h.submitted - 8 && button("Latest", () => reload(h.submitted - 8))),
        turns.length ? turns.map(turnCard) : note(after ? "No more visible turns." : "No messages yet.")];
    }
    function turnCard(t) {
      const { sequence } = t;
      const receipts = el("div", { "aria-live": "polite" });
      const peek = button("View Tool Activity", async () => {
        const { steps, turn } = await call("activity", { sequence });
        receipts.replaceChildren(row("Status", turn.status), ...(steps?.length ? steps.map(step =>
          row(step.method, [step.target, chip(step.status), step.receipt])) : [note("No tools used.")]));
      });
      const correction = area("Add instructions before the first tool runs", 2048);
      const steer = active && has("hires.steer") && t.sender === me && sequence === h.finished + 1 && ["running", "queued"].includes(t.status);
      return card(`Turn ${sequence} · ${t.status}`, row("Sender", t.sender === me ? "You" : t.sender), transcript(t.text),
        t.guidance && transcript("Guidance\n" + t.guidance), t.reply && transcript("Reply\n" + t.reply),
        has("hires.activity") && [div("hire-foot", peek), receipts],
        steer && form(async () => {
          await call("steer", { sequence, text: correction.value });
          correction.value = "";
          if (!signal.aborted) await reload();
        }, row("Correction", correction), note("Steering restarts the turn. A request already in flight may still incur charges."), div("hire-foot", submit("Steer"))));
    }
  }
  async function openRoute() {
    const hasDetail = fragment.startsWith(`${rosterHref}/`) && fragment !== `${rosterHref}/`;
    const requested = hasDetail ? hireRoute(fragment) : undefined;
    let items, hire;
    try {
      if (canList && requested?.id && has("hires.get")) {
        // The single-hire read applies the same owner/delegate filter as the list.
        hire = await get(requested.id);
      } else {
        items = await hires();
        if (requested?.id) hire = items.find(h => h.id === requested.id);
        else if (requested) {
          const matches = items.filter(h => h.name === requested.name);
          if (matches.length === 1) hire = matches[0];
        }
      }
      if (!current()) return;
      if (hire) {
        if (items) ctx.count("hires", items.length);
        try {
          await show(hire, requested.tab, 0, true);
        } catch {
          if (current()) renderRoster(items ?? await hires(), "Couldn’t load that hire section. Try opening it again.");
        }
      } else {
        renderRoster(items ?? await hires(), hasDetail ? missingHire : undefined);
      }
    } catch {
      if (!current()) return;
      notice.textContent = "Couldn’t load hires. Try refreshing.";
      notice.hidden = false;
      empty.hidden = true;
      refresh.hidden = false;
    }
  }
  await openRoute();
}

const grants = [
  ["hires.send", "Message a hire", "Hire UUID"],
  ["messages.send", "Send mail", "Full mailbox principal ID"],
  ["agents.hireStart", "Start an agent", "machine:UUID/harness"],
  ["agents.hireRead", "Read agent output", "machine:UUID/agent:UUID"],
  ["agents.hireStop", "Stop an agent", "machine:UUID/agent:UUID"],
  ["slack.history", "Read Slack history", "team/channel"],
  ["slack.reply_to", "Reply on Slack", "team/channel@event-id"],
  ["linear.details", "Read Linear issue", "organization/issue-uuid"],
  ["linear.reply_to", "Reply on Linear", "organization/issue-uuid@event-id"],
  ["github.read_issue", "Read GitHub issue", "installation/owner/repo#number"],
  ["github.read_pr", "Read GitHub PR", "installation/owner/repo#number"],
  ["github.watch_pr", "Check GitHub PR", "installation/owner/repo#number"],
  ["github.reply_to", "Reply on GitHub", "installation/owner/repo#number@event-id"],
];

async function tools(ctx, { button, form }, h, reload) {
  const id = h.id;
  const current = await ctx.invoke("hires.tools", { id }) || [];
  const editable = ctx.has("hires.setTools");
  const choices = grants.filter(([method]) => ctx.has(method));
  async function save(tools, change) {
    if (!confirm(`${change} Earlier submissions lose tool access. Work already dispatched may still run.`)) return;
    // setTools replaces every grant. Don't restore a stale delegation's permissions.
    const latest = await ctx.invoke("hires.tools", { id }) || [];
    if (JSON.stringify(latest) !== JSON.stringify(current)) throw new Error("Tool access changed. Refresh and try again.");
    if (ctx.signal.aborted) return;
    await ctx.invoke("hires.setTools", { id, tools });
    if (!ctx.signal.aborted) await reload();
  }
  const summary = card(`Tool Access · ${current.length} of 16`,
    current.length ? current.map((g, i) => row(grants.find(([key]) => key === g.method)?.[1] || g.method,
      [g.sender === h.owner ? "Owner" : "Delegate", g.target,
        editable && button("Remove", () => save(current.filter((_, n) => n !== i), `Remove access to ${g.target}?`))])) : note("No tools granted."),
    editable && current.length > 1 && div("hire-foot", button("Remove All", () => save([], "Remove all tool access?"))));
  if (!editable || current.length === 16 || !choices.length) return summary;
  const sender = select("Sender", [[h.owner, "Owner"], ...(h.delegate?.startsWith("person:") ? [[h.delegate, h.delegate]] : [])]);
  const method = select("Tool", choices);
  const target = input("Exact target", choices[0][2], 512);
  method.addEventListener("change", () => {
    target.value = "";
    target.placeholder = choices[method.selectedIndex][2];
    sender.disabled = method.value.startsWith("agents.");
    if (sender.disabled) sender.value = h.owner;
  }, { signal: ctx.signal });
  return [summary, form(() => {
    const grant = { sender: sender.value, method: method.value, target: target.value.trim() };
    return save([...current, grant], `Allow ${method.selectedOptions[0].textContent} for ${grant.sender} on ${grant.target}?`);
  }, note("Grant one exact destination for messages from this sender. Machine and provider tools also require worker permissions. Starting agents can run code and expose local data to the model."),
  row("Sender", sender), row("Tool", method), row("Exact target", target), div("hire-foot", submit("Grant Tool")))];
}

async function events(ctx, { button, form }, h, reload) {
  const id = h.id;
  const sub = await ctx.invoke("hires.subscription", { id });
  const stop = async () => {
    if (!confirm("Stop future event delivery and discard the remaining backlog?")) return;
    await ctx.invoke("hires.unsubscribe", { id });
    if (!ctx.signal.aborted) await reload();
  };
  const summary = card("Event Subscription", sub.provider ? [row("Provider", sub.provider), row("Target", sub.target),
    row("Event", sub.kind), row("Last poll", sub.status), row("Cursor", sub.cursor), row("Revision", sub.revision),
    ctx.has("hires.unsubscribe") && div("hire-foot", button("Unsubscribe", stop))] : note("Not following any events."));
  const feeds = [["slack", "Slack", "team/channel"], ["linear", "Linear", "organization/issue-uuid"],
    ["github", "GitHub", "installation/owner/repo#number"]].filter(([name]) => ctx.has(`${name}.feed`));
  if (!ctx.has("hires.subscribe") || !feeds.length) return [summary, note("No event feeds available to subscribe to.")];
  const provider = select("Provider", feeds);
  const target = input("Target", feeds[0][2]);
  const kind = input("Event", "Exact case-sensitive event kind");
  provider.addEventListener("change", () => {
    target.value = kind.value = "";
    target.placeholder = feeds[provider.selectedIndex][2];
  }, { signal: ctx.signal });
  return [summary, form(async () => {
    if (sub.provider && !confirm("Replace the subscription and discard its backlog?")) return;
    await ctx.invoke("hires.subscribe", { id, provider: provider.value, target: target.value.trim(), kind: kind.value.trim() });
    if (!ctx.signal.aborted) await reload();
  }, note("Follow new events from one source. Each match sends event data to the model and can incur charges. Both owner and worker need feed access."),
  row("Provider", provider), row("Target", target), row("Event", kind), div("hire-foot", submit(sub.provider ? "Replace Subscription" : "Subscribe")))];
}

async function credentials(ctx, { button }) {
  const { has, signal, session } = ctx;
  const saved = ctx.root.querySelector("#hire-saved");
  signal.addEventListener("abort", () => saved.replaceChildren(), { once: true });
  const date = value => new Date(value).toLocaleString();
  const available = has("auth.listCredentials");
  async function draw() {
    const items = available ? await all(ctx, "auth.listCredentials", 100) : [];
    if (signal.aborted) return;
    ctx.count("credentials", items.length);
    const groups = new Map();
    for (const item of items) {
      if (!groups.has(item.kind)) groups.set(item.kind, []);
      groups.get(item.kind).push(item);
    }
    saved.replaceChildren(el("header", { class: "page-head" }, div("heading page-title", el("h1", {}, "Credentials"),
      el("p", { class: "page-sub" }, "Your active sessions and credentials. Match a hire’s worker identity to its agent credential before revoking access.")),
    div("page-actions", button("Refresh", draw))),
    ...[...groups].map(([kind, entries]) => el("section", { class: "hire-credentials" },
      el("header", { class: "hire-card-head" }, div("heading", el("h2", {}, titleCase(kind)), el("span", { class: "hire-count" }, entries.length))),
      el("ul", { class: "hire-card hire-credential-keys" }, entries.map(line)))));
    if (!items.length) saved.append(el("p", { class: "hire-card hire-credential-empty" }, available ? "No active credentials." : "Credential management unavailable."));
  }
  function line(item) {
    const current = item.id === session.credential.id;
    const label = item.label || titleCase(item.kind);
    const revoke = async () => {
      if (!confirm(`Revoke ${label} for ${item.identity_id}? Any session or worker using this credential will lose access.`)) return;
      await ctx.invoke("auth.revoke", { id: item.id });
      if (!signal.aborted) await draw();
    };
    return el("li", { class: "hire-credential-line" }, div("hire-credential-identity",
      el("p", { title: label }, label), el("p", { class: "hire-credential-meta", title: item.identity_id }, item.identity_id),
      el("p", { class: "hire-credential-meta" }, `Created ${date(item.created_at)} · Expires ${date(item.expires_at)}`)),
    current ? chip("This session") : has("auth.revoke") && button("Revoke", revoke));
  }
  await draw();
}
