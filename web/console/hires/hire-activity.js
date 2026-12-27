// A hire's Activity tab: its conversation, as the Agents page shows any agent's, with a box to message it
// in for whoever it hears from.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { errorBox, showError, submitButton } from "../components/controls.js";
import { dropdown } from "../components/select.js";
import { atEnd, readTranscript } from "../components/transcript.js";
import { routeParts } from "../router.js";
import { cardOnce, drawnCard, tick } from "./cards.js";
import { explicitSlot, plans, savedPlan, signedIn } from "./catalog.js";
import { hireNamed, hirePath, onHires, roster } from "./store.js";

export const activityTab = (hire) => [
  hire.failed && cardOnce(hire, "failed", hire.failed, () => el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + hire.failed)),
  cardOnce(hire, "log", hire.agent, () => el("div", { class: "entries hire-log", tabindex: "0", role: "log", "aria-label": "What " + hire.name + " has been doing" }, loadingLog())),
  hire.can_message && cardOnce(hire, "say", [hire.agent, hire.sender_plan && plans().filter(signedIn)], () => composer(hire))];

// loadingLog stands in the log until its first read comes back: the shapes of a prompt, an answer and a run of
// tool calls, on the log's own rail, which the conversation then takes the place of.
export function loadingLog() {
  const bar = (size) => el("span", { class: "hire-sk-bar hire-sk-" + size });
  const row = (kind, meta, ...body) => el("div", { class: "entry hire-sk" + kind, "aria-hidden": "true" },
    el("div", { class: "entry-meta" }, bar(meta)), el("div", { class: "entry-body" }, body));
  const call = (size, came) => el("div", { class: "tool-line" }, el("span", { class: "tool-time" }, bar("time")),
    el("span", { class: "tool-text" }, bar(size)), el("span", { class: "tool-text" }, bar(came)));
  return [el("span", { class: "sr-only", role: "status" }, "Loading…"),
    row(" user", "meta", bar("ask")),
    row("", "meta", bar("full"), bar("most"), bar("half")),
    row(" tool", "meta-wide", call("most", "half"), call("half", "most"), call("full", "half")),
    row("", "meta", bar("full"), bar("most"))];
}

// readActivity reads the conversation of the hire whose Activity is open, and shows what is new in it. A
// call while a read for the same log is on its way waits for that one (opening the page draws it and loads
// it at once), unless fresh: a message was just sent, which a read that started before it would not have.
let reading = null; // the latest read, and the log it is for: one that started before it is older
let follow = false; // a message was just sent: the log goes to its end whatever was scrolled

export async function readActivity(fresh) {
  const hire = roster && onHires() && hireNamed(routeParts()[0]), log = hire && drawnCard(hire, "log");
  if (!log?.isConnected || (!fresh && reading?.log === log)) return reading?.done;
  const mine = reading = { log, done: readTranscript(hire.agent, 50, "Nothing yet.") };
  const { key, draw } = await mine.done;
  if (reading !== mine) return;
  reading = null;
  if (log.dataset.key === key) return;
  const end = follow || !log.dataset.key || atEnd(log); // else the reader scrolled up
  follow = false;
  log.dataset.key = key;
  log.replaceChildren(...draw());
  if (end) log.scrollTop = log.scrollHeight;
}

// composer is the box a person messages a hire in. Enter sends it; Shift+Enter starts a new line. Where
// each sender pays with a subscription of their own, they say so for each message.
function composer(hire) {
  const choices = hire.sender_plan ? plans().filter(signedIn).flatMap((p) => p.models.map((m) => ({ p, m, label: p.name + " · " + m.name }))) : [];
  if (hire.sender_plan && !choices.length) return el("div", { class: "notice" },
    el("a", { href: "#credentials" }, "Connect a personal subscription"), " to message this hire.");
  const box = el("textarea", { class: "input hire-say-input", rows: "1", maxlength: "20000", placeholder: "Message " + hire.name, "aria-label": "Message " + hire.name });
  const go = submitButton("primary", "Send");
  go.disabled = true;
  const error = errorBox();
  const select = el("select", { "aria-label": "Your subscription and model" }, choices.map((c) => el("option", {}, c.label)));
  const words = "Use my subscription for this message and its retries", consent = tick(words, false);
  let sending = false;
  const fit = () => {
    box.style.height = "auto";
    box.style.height = Math.min(box.scrollHeight + 2, 200) + "px";
    box.readOnly = consent.disabled = select.disabled = sending;
    go.disabled = sending || !box.value.trim() || (hire.sender_plan && !consent.checked);
  };
  box.addEventListener("input", fit);
  consent.addEventListener("change", fit);
  select.addEventListener("change", () => { consent.checked = false; fit(); });
  const payment = () => {
    const { p, m } = choices[select.selectedIndex];
    return { provider: p.kind || p.id, credential: explicitSlot(savedPlan(p.id)), plan_at: savedPlan(p.id)?.at, model: m.id, use_plan: hire.agent };
  };
  const send = async () => {
    if (go.disabled) return;
    error.hidden = true;
    const body = { text: box.value, ...(hire.sender_plan ? payment() : {}) };
    consent.checked = false;
    sending = true;
    fit();
    try {
      await api("POST", hirePath(hire, "/messages"), body);
      box.value = "";
      follow = true;
    } catch (e) {
      return showError(error, e.message);
    } finally {
      sending = false;
      fit();
    }
    await readActivity(true);
    setTimeout(readActivity, 2500); // its answer comes in a few seconds, before the next poll
  };
  box.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    send();
  });
  return el("form", { class: "hire-say", onsubmit: (e) => { e.preventDefault(); send(); } },
    hire.sender_plan && el("div", { class: "hire-payment" },
      choices.length > 1 ? dropdown(select) : el("strong", {}, choices[0].label),
      el("label", { class: "hire-check" }, consent, words),
      el("span", { class: "muted" }, "The conversation and computer are shared.")),
    error, el("div", { class: "hire-say-row" }, box, go));
}
