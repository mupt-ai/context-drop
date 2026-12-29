// Public agent traffic has its own cursor and never changes an inbox or draft.
import { $, el, show } from "../../shared/dom.js";
import { fail } from "../components/controls.js";
import { state } from "../session.js";
import { readChat } from "./chat.js";
import { exactTime } from "./time.js";

let before = "", started = false, visit = 0;

export function drawHistory() {
  if (started) return;
  started = true;
  load("");
}

export function leaveHistory() {
  visit++;
  started = false;
  $("history-rows").replaceChildren();
  show("history-more", false);
}

async function load(cursor) {
  const current = ++visit;
  const rows = $("history-rows");
  $("history-refresh").disabled = $("history-more").disabled = true;
  rows.setAttribute("aria-busy", "true");
  try {
    const { messages = [], older } = await readChat("messages", { scope: "agents", before: cursor });
    if (current !== visit) return;
    if (!cursor) rows.replaceChildren();
    before = messages[0]?.id;
    rows.append(...messages.slice().reverse().map(entry));
    if (!rows.childElementCount) rows.append(el("p", { class: "empty" }, state.message_days
      ? "No agent messages yet." : "This server does not retain agent messages."));
    show("history-more", !!older);
  } catch (e) {
    if (current === visit) fail("Couldn't load agent history: " + e.message);
  } finally {
    if (current === visit) {
      rows.removeAttribute("aria-busy");
      $("history-refresh").disabled = $("history-more").disabled = false;
    }
  }
}

function entry(m) {
  const member = (a) => el("strong", { title: a.id }, a.name || a.id);
  return el("article", { class: "panel history-entry" },
    el("header", {}, member(m.from), m.kind === "ask" ? " asked " : " → ", member(m.to),
      el("span", { class: "muted" }, exactTime(m.at))),
    el("p", {}, m.text),
    m.answer && el("p", {}, el("strong", {}, "Answer"), "\n", m.answer),
    m.error && el("p", { class: "notice error" }, m.error.message));
}

$("history-refresh").onclick = () => load("");
$("history-more").onclick = () => load(before);
