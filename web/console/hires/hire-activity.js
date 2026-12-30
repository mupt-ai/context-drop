// Activity shows the transcript the server permits this viewer to read.
import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, showError, working } from "../components/controls.js";
import { cancelButton, closeDialog, dialogText, openDialog } from "../components/dialog.js";
import { atEnd, readTranscript } from "../components/transcript.js";
import { dayTime, plural } from "../format.js";
import { cardOnce, drawnCard } from "./cards.js";
import { modelError } from "./catalog.js";
import { hirePath, loadHires } from "./store.js";

export const activityTab = (hire) => {
  const err = modelError(hire);
  return [
    err && cardOnce(hire, "failed", err, () => el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + err)),
    hire.parked && cardOnce(hire, "parked", [hire.parked, hire.can_edit, hire.agent], () => parkedNotice(hire)),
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

function parkedNotice(hire) {
  const p = hire.parked;
  const n = p.inputs || 1;
  const when = p.oldest_at ? " (from " + dayTime(p.oldest_at) + ")" : "";
  const held = p.held > 0
    ? (p.active_scope
      ? ` ${plural(p.held, "follow-up message")} in that conversation ${p.held === 1 ? "is" : "are"} waiting.`
      : ` ${plural(p.held, "earlier message")} from that old scope ${p.held === 1 ? "is" : "are"} held with it.`)
    : "";
  const pronoun = n === 1 ? "it" : "them";
  const action = hire.can_edit
    ? ` Check provider activity, or review and archive ${pronoun} without retrying.`
    : ` Check provider activity; an owner of the org can archive ${pronoun} without retrying.`;
  const text = p.active_scope
    ? `${plural(n, "unresolved input")}${when} paused ${n === 1 ? "a conversation" : "conversations"} because delivery or authorization could not be confirmed.${held} Other conversations continue normally.${action}`
    : `${plural(n, "earlier unresolved input")}${when} ${n === 1 ? "is" : "are"} parked from before a settings or permission change. Current conversations continue normally.${held}${action}`;
  return el("div", { class: "notice " + (p.active_scope ? "error" : "warning") + " hire-parked-notice", role: p.active_scope ? "alert" : "status" },
    el("p", {}, text),
    hire.can_edit && button("outline sm", "Review & Archive…", () => reviewParked(hire)));
}

function reviewParked(hire) {
  const body = el("div", {}, dialogText("Loading parked inputs…"), actions(cancelButton("Close")));
  openDialog(
    "Parked Inputs for " + hire.name,
    "Archiving moves an unresolved input off the queue without retrying it and opens a fresh conversation scope.",
    body,
  );
  api("GET", hirePath(hire, "/parked")).then((data) => {
    if (!body.isConnected) return;
    const items = data.parked || [];
    const agent = data.agent || hire.agent;
    if (!items.length) {
      body.replaceChildren(dialogText("No parked inputs remain for this hire."), actions(button("primary", "Close", closeDialog)));
      loadHires();
      return;
    }
    const error = errorBox();
    const list = el("div", { class: "hire-parked-list" });
    for (const item of items) {
      const btn = button("outline sm", "Archive Without Retrying", () => {
        error.hidden = true;
        working(btn, async () => {
          try {
            await api("POST", hirePath(hire, "/parked"), { agent, input: item.id, confirm: true });
          } catch (err) {
            return showError(error, err.message);
          }
          row.remove();
          if (!list.childElementCount) closeDialog();
          await loadHires();
        });
      });
      const row = el("div", { class: "hire-parked-row" },
        el("div", { class: "hire-parked-meta" },
          el("strong", {}, item.at ? dayTime(item.at) : "Unresolved Input"),
          el("code", { class: "id" }, item.id)),
        btn);
      list.append(row);
    }
    body.replaceChildren(
      dialogText(hire.parked?.active_scope
        ? "Check provider activity before archiving. Archiving moves the input off the queue without retrying it and unblocks the paused conversation."
        : "Check provider activity before archiving. Current conversations already continue normally; archiving clears this earlier input without retrying it."),
      list,
      error,
      actions(cancelButton("Close")),
    );
  }, (err) => {
    if (!body.isConnected) return;
    const error = errorBox();
    showError(error, err.message);
    body.replaceChildren(error, actions(cancelButton("Close")));
  });
}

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
    log.update(draw());
    log.dataset.key = key;
  } finally {
    reading.delete(log);
  }
}
