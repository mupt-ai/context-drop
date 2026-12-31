// Activity shows the transcript the server permits this viewer to read.
import { el } from "../../shared/dom.js";
import { atEnd, readTranscript } from "../components/transcript.js";
import { cardOnce, drawnCard } from "./cards.js";

export const activityTab = (hire) => {
  const err = hire.failed;
  const earlier = !err && hire.recent?.find(turn => turn.failed);
  return [
    err && cardOnce(hire, "failed", err, () => el("div", { class: "notice error", role: "alert" }, err)),
    earlier && cardOnce(hire, "earlier", earlier, () => el("div", { class: "notice warning", role: "status" },
      "An earlier message failed. Check for completed actions before resending.")),
    cardOnce(hire, "log", hire.agent, () => activityLog(hire)),
  ];
};

// Remember whether the reader was following before layout changes. The log
// can stay the same size while wrapping or a late font changes its contents.
function activityLog(hire) {
  const feed = el("div", { class: "hire-feed" }, loadingLog());
  const log = el("div", { class: "entries hire-log", tabindex: "0", role: "log", "aria-label": "What " + hire.name + " has been doing" }, feed);
  let following = true, pinnedTop = 0;
  function pin() {
    log.scrollTop = log.scrollHeight;
    pinnedTop = log.scrollTop;
  }
  log.update = (nodes) => {
    following = !log.dataset.key || atEnd(log);
    const top = log.scrollTop;
    feed.replaceChildren(...nodes);
    if (following) pin();
    else log.scrollTop = top;
  };
  log.addEventListener("scroll", () => {
    // The scroll event for pin() may arrive after another reflow.
    if (log.clientHeight && (!following || log.scrollTop !== pinnedTop)) following = atEnd(log);
  });
  const resize = new ResizeObserver(() => {
    if (!log.clientHeight) following = true; // Reopening a cached tab starts at the latest entry.
    else if (following) pin();
  });
  resize.observe(log);
  resize.observe(feed);
  log.dispose = () => resize.disconnect();
  return log;
}


// loadingLog stands in the log until its first read comes back: the shapes of a prompt, an answer and a run of
// tool calls, on the log's own rail, which the conversation then takes the place of.
export function loadingLog() {
  const bar = (size) => el("span", { class: "hire-sk-bar hire-sk-" + size });
  const skeletonRow = (kind, meta, ...body) => el("div", { class: "entry hire-sk" + kind, "aria-hidden": "true" },
    el("div", { class: "entry-meta" }, bar(meta)), el("div", { class: "entry-body" }, body));
  const call = (size, came) => el("div", { class: "tool-line" }, el("span", { class: "tool-time" }, bar("time")),
    el("span", { class: "tool-text" }, bar(size)), el("span", { class: "tool-text" }, bar(came)));
  return [el("span", { class: "sr-only", role: "status" }, "Loading…"),
    skeletonRow(" user", "meta", bar("ask")),
    skeletonRow("", "meta", bar("full"), bar("most"), bar("half")),
    skeletonRow(" tool", "meta-wide", call("most", "half"), call("half", "most"), call("full", "half")),
    skeletonRow("", "meta", bar("full"), bar("most"))];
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
    log.update(draw());
    log.dataset.key = key;
  } finally {
    reading.delete(log);
  }
}
