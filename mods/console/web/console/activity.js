import { el, icon } from "../shared/dom.js";

const button = (label) => el("button", { type: "button", class: "btn outline sm" }, label);
const id = (name) => el("span", { class: "id" }, name);
const chip = (text) => el("span", { class: "chip" }, text);
const status = (text) => text.charAt(0).toUpperCase() + text.slice(1);

function identity(principal, labels) {
  if (!principal) return id("Unknown identity");
  const name = labels.get(principal);
  const raw = el("bdi", { class: "id", dir: "ltr" }, principal);
  return el("span", { "data-activity-principal": principal }, name
    ? [el("bdi", { class: "activity-identity-name" }, name), " ", el("span", { class: "activity-identity-id" }, "(", raw, ")")]
    : raw);
}

function eventRow(when, description, detail) {
  return el("tr", {}, when,
    el("td", {}, el("div", { class: "event" }, description,
      el("span", { class: "activity-compact-status" }, detail))),
    el("td", { class: "wide activity-status" }, detail));
}

// Use list, never inbox or read: looking at activity shouldn't acknowledge messages.
function messageRow(message, labels) {
  const date = new Date(message.created_at);
  const when = el("td", { title: date.toLocaleString() }, date.toLocaleString([], {
    month: "short", day: "numeric", hour: "numeric", minute: "2-digit",
  }));
  const kind = { send: "Message", ask: "Question", reply: "Reply" }[message.kind];
  const state = message.read_at ? "Read" : message.delivered_at ? "Delivered" : "Sent";
  return eventRow(when, [identity(message.from, labels), " → ", identity(message.to, labels), chip(kind || message.kind)], state);
}

function turnRow(hire, turn, canInspect, labels) {
  const tools = canInspect && button("Tool activity");
  if (tools) {
    tools.dataset.sequence = turn.sequence;
    tools.setAttribute("aria-expanded", "false");
  }
  return eventRow(el("td", {}, `#${turn.sequence}`), [
    identity(turn.sender, labels), " → ", identity(hire.agent, labels), tools && el("div", { class: "activity-tools" }, tools),
  ], status(turn.status));
}

export async function mount(ctx) {
  const { root, signal } = ctx;
  const messages = ctx.has("messages.list");
  const hires = ctx.has("hires.list") && ctx.has("hires.history");
  const inspect = ctx.has("hires.activity");
  const sub = el("p", { class: "page-sub" });
  const source = el("select", { "aria-label": "Activity history" });
  const refresh = button("Refresh");
  const previous = button("Previous");
  const next = button("Show Newer");
  next.id = "activity-more";
  const more = el("div", { class: "more activity-pages", id: "activity-more-wrap", hidden: true }, previous, next);
  const headings = el("tr");
  const rows = el("tbody", { id: "activity-rows" });
  const panel = el("div", { class: "panel", id: "activity-panel", hidden: true },
    el("table", { class: "activity" }, el("thead", {}, headings), rows));
  const empty = el("div", { class: "empty", id: "activity-empty", role: "status" });
  const picker = el("div", { class: "select", hidden: true }, source, icon("down"));
  const alert = el("div", { class: "notice error activity-error", role: "alert", hidden: true });
  root.replaceChildren(el("div", { class: "page-head activity-head" },
    el("div", { class: "heading page-title" }, el("h1", {}, "Activity"), sub),
    el("div", { class: "activity-actions" }, picker, refresh)), alert, panel, empty, more);

  sub.textContent = "Only histories you can access appear here.";
  if (!messages && !hires) {
    refresh.parentElement.hidden = true;
    empty.replaceChildren(el("h3", {}, "No History Available"),
      el("p", {}, "This session has no access to message or hire history."));
    return;
  }

  // Both histories page forward. Hire turns have sequence numbers, not timestamps,
  // so keep them separate from messages and from other hires.
  const profiles = new Map();
  // Use exact principals from this session and the history picker, not a directory or a suffix match.
  const labels = new Map();
  const person = ctx.session?.person;
  const caller = ctx.session?.credential?.identity_id;
  if (person?.id && caller === `person:${person.id}`) labels.set(caller, person.name);
  let lastHire;
  async function loadHires() {
    const page = await ctx.invoke("hires.list", lastHire ? { after: lastHire } : {});
    if (signal.aborted) return;
    for (const hire of page || []) {
      profiles.set(hire.id, hire);
      if (hire.agent) labels.set(hire.agent, hire.name);
    }
    // An explicit roster page can name existing rows without re-reading their histories.
    for (const node of rows.querySelectorAll("[data-activity-principal]")) {
      node.replaceWith(identity(node.dataset.activityPrincipal, labels));
    }
    lastHire = page?.length === 50 ? page.at(-1).id : undefined;
    source.replaceChildren();
    if (messages) source.append(el("option", { value: "" }, "My messages"));
    for (const hire of profiles.values()) {
      source.append(el("option", { value: hire.id }, `Hire: ${hire.name} · ${hire.id.slice(0, 8)}`));
    }
    if (lastHire) source.append(el("option", { value: "more" }, "Load more hires…"));
  }

  let selected = "";
  let ready = false;
  let cursors = [undefined];
  let after;
  async function showPage(key, stack) {
    const hire = profiles.get(key);
    const cursor = stack.at(-1);
    const page = hire
      ? await ctx.invoke("hires.history", { id: key, after: cursor ?? 0 })
      : messages ? await ctx.invoke("messages.list", { after: cursor, limit: 16 }) : [];
    if (signal.aborted) return;
    const items = page || [];
    if (!items.length && stack.length > cursors.length) {
      next.hidden = true;
      more.hidden = previous.hidden;
      return;
    }
    ready = true;
    selected = key;
    cursors = stack;
    source.value = key;
    picker.hidden = !profiles.size;
    sub.textContent = hire ? "Turns you can see for this hire, oldest first."
      : messages ? "Messages you sent or received, oldest first. Message text is hidden."
      : "Only histories you can access appear here.";
    headings.replaceChildren(el("th", {}, hire ? "Turn" : "When"), el("th", {}, "Event"),
      el("th", { class: "wide" }, "Status"));
    rows.replaceChildren(...items.map(item => hire ? turnRow(hire, item, inspect, labels) : messageRow(item, labels)));
    panel.hidden = !items.length;
    empty.hidden = !!items.length;
    empty.replaceChildren(el("h3", {}, "Nothing Yet"), el("p", {}, hire
      ? "No turns are visible for this hire." : messages ? "No sent or received messages yet." : "No hires are visible to you."));
    after = hire ? items.at(-1)?.sequence : items.at(-1)?.id;
    previous.hidden = stack.length === 1;
    next.hidden = items.length < (hire ? 8 : 16);
    more.hidden = previous.hidden && next.hidden;
  }

  async function inspectTurn(control) {
    const sequence = Number(control.dataset.sequence);
    const result = await ctx.invoke("hires.activity", { id: selected, sequence });
    if (signal.aborted || !rows.contains(control)) return;
    const details = el("div", { class: "activity-tool-details" }, result.steps?.length
      ? result.steps.map(step => el("div", {}, step.method, " → ", id(step.target), chip(status(step.status))))
      : "No tool calls for this turn.");
    control.after(details);
    control.textContent = "Hide tools";
    control.setAttribute("aria-expanded", "true");
  }

  let busy = false;
  const pagingControls = [refresh, previous, next];
  async function working(action) {
    if (busy) return;
    const focused = document.activeElement;
    busy = source.disabled = true;
    alert.hidden = true;
    for (const control of pagingControls) control.setAttribute("aria-disabled", "true");
    try {
      await action();
    } catch (err) {
      if (!signal.aborted) {
        if (!ready) empty.hidden = true;
        alert.hidden = false;
        alert.textContent = err.message;
      }
    } finally {
      busy = source.disabled = false;
      for (const control of pagingControls) control.removeAttribute("aria-disabled");
      source.value = selected;
      if (!signal.aborted && document.activeElement === document.body) {
        if (focused === source && !picker.hidden) source.focus();
        if (focused === next && next.hidden) (previous.hidden ? refresh : previous).focus();
        if (focused === previous && previous.hidden) (next.hidden ? refresh : next).focus();
      }
    }
  }

  async function start() {
    if (hires && !profiles.size) await loadHires();
    else if (!hires) source.replaceChildren(el("option", { value: "" }, "My messages"));
    // Pick the default from the loaded sources, not from the select's value:
    // a failed first load rolls the select back before Refresh can retry it.
    const first = messages ? "" : profiles.keys().next().value ?? "";
    if (!signal.aborted) await showPage(first, [undefined]);
  }

  source.addEventListener("change", () => working(async () => {
    if (source.value === "more") await loadHires();
    else await showPage(source.value, [undefined]);
  }), { signal });
  refresh.addEventListener("click", () => working(!ready || (!profiles.size && hires) ? start
    : () => showPage(selected, cursors)), { signal });
  previous.addEventListener("click", () => working(() => showPage(selected, cursors.slice(0, -1))), { signal });
  next.addEventListener("click", () => working(() => showPage(selected, [...cursors, after])), { signal });
  rows.addEventListener("click", async event => {
    const control = event.target.closest("button[data-sequence]");
    if (!control || control.getAttribute("aria-disabled") === "true") return;
    const box = control.parentElement;
    box.querySelector("[role=alert]")?.remove();
    control.setAttribute("aria-disabled", "true");
    try {
      if (!control.nextElementSibling) await inspectTurn(control);
      else {
        const hidden = control.nextElementSibling.hidden = !control.nextElementSibling.hidden;
        control.textContent = hidden ? "Tool activity" : "Hide tools";
        control.setAttribute("aria-expanded", String(!hidden));
      }
    } catch (err) {
      if (!signal.aborted && rows.contains(control)) box.append(el("div", { role: "alert", class: "notice error" }, err.message));
    } finally {
      control.removeAttribute("aria-disabled");
    }
  }, { signal });
  empty.textContent = "Loading activity…";
  await working(start);
}
