// Activity shows the transcript the server permits this viewer to read.
import { el } from "../../shared/dom.js";
import { atEnd, readTranscript } from "../components/transcript.js";
import { cardOnce, drawnCard } from "./cards.js";

export const activityTab = (hire) => [
  hire.failed && cardOnce(hire, "failed", hire.failed, () => el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + hire.failed)),
  cardOnce(hire, "log", hire.agent, () => el("div", { class: "entries hire-log", tabindex: "0", role: "log", "aria-label": "What " + hire.name + " has been doing" }, loadingLog()))];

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

// Share an in-flight read across redraws and leave a scrolled-up reader in place.
const reading = new WeakSet();

const ACTIVITY_LIMIT = 200;

export async function readActivity(hire) {
  const log = drawnCard(hire, "log");
  if (!log || reading.has(log)) return;
  reading.add(log);
  try {
    const { key, draw } = await readTranscript(hire.agent, ACTIVITY_LIMIT, "Nothing yet.", { activity: true });
    if (!log.isConnected || log.dataset.key === key) return;
    const end = !log.dataset.key || atEnd(log);
    const top = log.scrollTop;
    log.dataset.key = key;
    log.replaceChildren(...draw());
    log.scrollTop = end ? log.scrollHeight : top;
  } finally {
    reading.delete(log);
  }
}
