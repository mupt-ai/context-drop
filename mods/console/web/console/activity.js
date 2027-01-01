import { el, icon } from "../shared/dom.js";

const button = (label) => el("button", { type: "button", class: "btn outline sm" }, label);
const id = (name) => el("span", { class: "id" }, name);
const chip = (text) => el("span", { class: "chip" }, text);
const status = (text) => text.charAt(0).toUpperCase() + text.slice(1);

function eventRow(when, description, detail) {
  return el("tr", {}, when,
    el("td", {}, el("div", { class: "event" }, description)),
    el("td", { class: "wide" }, detail));
}

// Use list, never inbox or read: looking at activity shouldn't acknowledge messages.
function messageRow(message) {
  const date = new Date(message.created_at);
  const when = el("td", { title: date.toLocaleString() }, date.toLocaleString([], {
    month: "short", day: "numeric", hour: "numeric", minute: "2-digit",
  }));
  const kind = { send: "Message", ask: "Question", reply: "Reply" }[message.kind];
  const state = message.read_at ? "Read" : message.delivered_at ? "Delivered" : "Sent";
  return eventRow(when, [id(message.from), " → ", id(message.to), chip(kind || message.kind)], state);
}

function turnRow(hire, turn, canInspect) {
  const tools = canInspect && button("Tool activity");
  if (tools) {
    tools.dataset.sequence = turn.sequence;
    tools.setAttribute("aria-expanded", "false");
  }
  return eventRow(el("td", {}, `#${turn.sequence}`), [
    id(turn.sender), " → ", hire.name, tools && " ", tools,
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
  const more = el("div", { class: "more", id: "activity-more-wrap", hidden: true }, previous, next);
  const headings = el("tr");
  const rows = el("tbody", { id: "activity-rows" });
  const panel = el("div", { class: "panel", id: "activity-panel", hidden: true },
    el("table", { class: "activity" }, el("thead", {}, headings), rows));
  const empty = el("div", { class: "empty", id: "activity-empty", role: "status" });
  root.replaceChildren(el("div", { class: "page-head" },
    el("div", { class: "heading page-title" }, el("h1", {}, "Activity"), sub),
    el("div", { class: "select" }, source, icon("down")), refresh), panel, empty, more);

  sub.textContent = "Only histories you can access appear here.";
  if (!messages && !hires) {
    source.parentElement.hidden = refresh.hidden = true;
    empty.replaceChildren(el("h3", {}, "No History Available"),
      el("p", {}, "This session has no access to message or hire history."));
    return;
  }

  // Both histories page forward. Hire turns have sequence numbers, not timestamps,
  // so keep them separate from messages and from other hires.
  const profiles = new Map();
  let lastHire;
  async function loadHires() {
    const page = await ctx.invoke("hires.list", lastHire ? { after: lastHire } : {});
    if (signal.aborted) return;
    for (const hire of page || []) profiles.set(hire.id, hire);
    lastHire = page?.length === 50 ? page.at(-1).id : undefined;
    source.replaceChildren();
    if (messages) source.append(el("option", { value: "" }, "My messages"));
    for (const hire of profiles.values()) {
      source.append(el("option", { value: hire.id }, `Hire: ${hire.name} · ${hire.id.slice(0, 8)}`));
    }
    if (lastHire) source.append(el("option", { value: "more" }, "Load more hires…"));
  }

  let selected = "";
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
    selected = key;
    cursors = stack;
    source.value = key;
    source.parentElement.hidden = !profiles.size;
    sub.textContent = hire ? "Turns you can see for this hire, oldest first."
      : messages ? "Messages you sent or received, oldest first. Message text is hidden."
      : "Only histories you can access appear here.";
    headings.replaceChildren(el("th", {}, hire ? "Turn" : "When"), el("th", {}, "Event"),
      el("th", { class: "wide" }, "Status"));
    rows.replaceChildren(...items.map(item => hire ? turnRow(hire, item, inspect) : messageRow(item)));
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
    const details = el("div", {}, result.steps?.length
      ? result.steps.map(step => el("div", {}, step.method, " → ", id(step.target), chip(status(step.status))))
      : "No tool calls for this turn.");
    control.after(details);
    control.textContent = "Hide tools";
    control.setAttribute("aria-expanded", "true");
  }

  async function working(action) {
    source.disabled = refresh.disabled = previous.disabled = next.disabled = true;
    try {
      await action();
    } finally {
      source.disabled = refresh.disabled = previous.disabled = next.disabled = false;
      source.value = selected;
    }
  }

  async function start() {
    if (hires) await loadHires();
    else source.replaceChildren(el("option", { value: "" }, "My messages"));
    if (!signal.aborted) await showPage(source.value, [undefined]);
  }

  empty.textContent = "Loading activity…";
  await working(start);
  if (signal.aborted) return;
  const report = err => { if (!signal.aborted) ctx.error(err); };
  source.addEventListener("change", () => working(async () => {
    if (source.value === "more") await loadHires();
    else await showPage(source.value, [undefined]);
  }).catch(report), { signal });
  refresh.addEventListener("click", () => working(!profiles.size && hires ? start
    : () => showPage(selected, cursors)).catch(report), { signal });
  previous.addEventListener("click", () => working(() => showPage(selected, cursors.slice(0, -1))).catch(report), { signal });
  next.addEventListener("click", () => working(() => showPage(selected, [...cursors, after])).catch(report), { signal });
  rows.addEventListener("click", async event => {
    const control = event.target.closest("button[data-sequence]");
    if (!control) return;
    control.disabled = true;
    try {
      if (!control.nextElementSibling) await inspectTurn(control);
      else {
        const hidden = control.nextElementSibling.hidden = !control.nextElementSibling.hidden;
        control.textContent = hidden ? "Tool activity" : "Hide tools";
        control.setAttribute("aria-expanded", String(!hidden));
      }
    } catch (err) {
      report(err);
    } finally {
      control.disabled = false;
    }
  }, { signal });
}
