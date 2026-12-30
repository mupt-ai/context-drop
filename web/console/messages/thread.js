// The open conversation: its messages by day, and where the reader is in it.

import { $, calm, el, show, sync } from "../../shared/dom.js";
import { bone, pending } from "../components/loading.js";
import { plural } from "../format.js";
import { answerRow, dots, messageRow } from "./bubbles.js";
import { ALL, chat, conversation, face, isAgent, isLiveCodingAgent, isMine, kept, lastMessage, nameOf, otherThanMe, plainName, threadChanged } from "./chat.js";
import { withOutbox } from "./outbox.js";
import { dayName, sameDay } from "./time.js";

// Messages one agent sends another within a few minutes are drawn under one name.
const RUN = 5 * 60e3;

// sideOf is where a member's messages go: the person looking on the right, or between others, whoever spoke first on
// the left. In the feed of every conversation, everyone is on the left.
function sideOf(member) {
  const opened = conversation();
  if (!opened) return "left";
  return member.id === (isMine(opened.a) ? opened.a : opened.b).id ? "right" : "left";
}

// threadItems lays the open conversation out: a line for each day, the line above what is new, each
// message, and each question's answer after it. An item says its kind, and has a key of its own.
function threadItems() {
  const items = [];
  const all = chat.openID === ALL;
  const batches = new Map(); // a message sent to several agents → its item
  let before = null;
  for (const m of withOutbox(chat.messages, conversation())) {
    // One message to several agents is one row in the feed of every conversation.
    if (all && batches.has(m.batch)) {
      batches.get(m.batch).others.push(m);
      continue;
    }
    const newDay = !before || !sameDay(before.at, m.at), isNew = m.id === chat.firstNew;
    if (newDay) items.push({ kind: "day", key: "day:" + new Date(m.at).toDateString(), at: m.at });
    if (isNew) items.push({ kind: "new", key: "new" });
    const sameSender = !newDay && before.from.id === m.from.id;
    const continues = sameSender && !isNew && before.kind !== "ask" && before.to.id === m.to.id
      && m.at - before.at <= RUN && !(all && (m.batch || before.batch));
    const item = { kind: "message", key: m.id, m, side: sideOf(m.from), first: !continues, all, others: [] };
    items.push(item);
    if (all && m.batch) batches.set(m.batch, item);
    if (m.kind === "ask") items.push({ kind: "answer", key: m.id + ":answer", m, side: sideOf(m.to) });
    before = m;
  }
  return items;
}

threadChanged.on(drawThread);

// searchedFor is what the reader is looking for, in this conversation or in every one.
export const searchedFor = () => $("chat-side-search").value.trim() || chat.query.trim();

export const loadingThread = () => pending($("chat-thread"), "conversation", [58, 76, 42, 64].map((w) =>
  el("div", { class: "chat-row" }, bone(30, 30), el("div", { class: "chat-row-text" }, bone(92), bone(w + "%")))));

const DRAW = {
  day: ({ at }) => el("div", { class: "day", role: "separator" }, el("span", {}, dayName(at))),
  new: () => el("div", { class: "new-line", role: "separator" }, el("span", {}, "New")),
  message: messageRow,
  answer: answerRow,
};

// itemRow draws an item, or keeps the row it has while that would show the same.
function itemRow(item, query) {
  const { m } = item, newest = !!m && m === lastMessage() && !chat.hasNewer;
  const sig = JSON.stringify([item, query, newest, item.kind === "day" && dayName(item.at),
    m && [chat.expanded.has(m.id), chat.wholeTexts.has(m.id), nameOf(m.from), nameOf(m.to), !isMine(m.from) && face(m.from)]]);
  const was = chat.nodes.get(item.key);
  if (was?.sig === sig) return was;
  const row = Object.assign(DRAW[item.kind](item, query, newest), { sig });
  if (was?.classList.contains("flash")) row.classList.add("flash");
  chat.nodes.set(item.key, row);
  return row;
}

// startNote is what the thread says above its first message.
function startNote(empty) {
  if (chat.hasOlder) return "Loading earlier messages…";
  if (empty) {
    const other = conversation() && otherThanMe(conversation());
    return other ? "Start a conversation with " + plainName(other) + "." : "No messages here.";
  }
  return (chat.openID === ALL ? "The first message" : "The start of this conversation")
    + (kept() && ". Messages are " + kept()) + ".";
}

const traceBox = el("div", { class: "entries chat-trace" });
let traceSig = "";

// Terminal paste joins lines and removes controls. Website attachments
// follow the message as named sections, with their contents inline.
const pasted = (text) => (text || "").replace(/\r\n?|\n/g, " ").replace(/\p{Cc}/gu, (c) => c === "\t" ? c : "").trim();

function matchesPrompt(body, text, files, cut) {
  if (cut) return body.startsWith(text);
  if (!files?.length) return body === text;
  if (!body.startsWith(text) || !body.slice(text.length).trimStart().startsWith("[Attachment ")) return false;
  let start = text.length;
  for (const file of files) {
    const marker = "[Attachment " + pasted(file.name) + "]";
    const index = body.indexOf(marker, start);
    if (index < 0) return false;
    start = index + marker.length;
  }
  return true;
}

// Receipts can lag the trace. Consume each timestamped prompt once, including
// those already read, so sending the same words twice keeps the second row.
function tracePending(opened, other) {
  const prompts = chat.trace.entries.filter((e) => e.type === "user" && e.time)
    .map((e) => ({ at: Date.parse(e.time), body: pasted(e.text) }));
  return withOutbox(chat.messages, opened).filter((m) => {
    if (!isMine(m.from) || m.to.id !== other.id || m.kind === "ask") return false;
    if (m.error || m.receipt === "ended") return true;
    const text = pasted(m.text);
    const match = text ? prompts.findIndex(({ at, body }) => {
      if (!Number.isFinite(at) || at < m.at - 2000) return false;
      if (matchesPrompt(body, text, m.files, m.cut)) return true;
      // A non-owner DM can carry the sender line from agents.SenderLine.
      if (!body.startsWith("[context-drop] From a person in your org: ")) return false;
      // Names may contain periods. Check the whole message at each possible
      // boundary, including the end of an optional reply instruction.
      for (const end of ['"..." ', ". "]) {
        const boundary = end + text;
        for (let i = body.indexOf(boundary); i >= 0; i = body.indexOf(boundary, i + 1)) {
          if (matchesPrompt(body.slice(i + end.length), text, m.files, m.cut)) return true;
        }
      }
      return false;
    }) : -1;
    if (match >= 0) {
      prompts.splice(match, 1);
      return false;
    }
    return m.local || ["sending", "waiting", "unconfirmed"].includes(m.receipt);
  });
}

export function drawThread() {
  if (!chat.onScreen) return;
  if (chat.openID && chat.loadedID !== chat.openID) return; // loadingThread stands in for it
  if (chat.openID) {
    const opened = conversation(), other = opened && otherThanMe(opened);
    if (other && isLiveCodingAgent(other) && chat.trace?.agentID === other.id) {
      if (traceSig !== chat.trace.agentID + "\n" + chat.trace.key) {
        traceSig = chat.trace.agentID + "\n" + chat.trace.key;
        traceBox.replaceChildren(...chat.trace.draw());
      }
      const pending = tracePending(opened, other)
        .map((m) => messageRow({ m, side: "right", first: true, all: false, others: [] }, "", false));
      chat.nodes.clear();
      const prompt = chat.trace.prompt;
      const permission = prompt && el("div", { class: "notice warning", role: "status" },
        el("strong", {}, "Permission requested"),
        el("div", { class: "chat-permission" }, prompt));
      sync($("chat-thread"), [traceBox, ...pending, permission, live].filter(Boolean));
      drawLive();
      drawDay();
      return;
    }
    const query = searchedFor();
    const rows = threadItems().map((item) => itemRow(item, query));
    const drawn = new Set(rows);
    for (const [key, row] of chat.nodes) if (!drawn.has(row)) chat.nodes.delete(key);
    note.textContent = startNote(!rows.length);
    sync($("chat-thread"), [note, ...rows, live]);
    drawLive();
  } else {
    chat.nodes.clear();
    $("chat-thread").replaceChildren();
  }
  drawDay();
}

const note = el("p", { class: "chat-note" });
// live is the last row of a conversation: what the agent whose turn it is is doing right now.
const live = el("div", { class: "msg live", hidden: "" });

// drawLive keeps the thread-specific typing indicator at the end of the open conversation up to date.
export function drawLive() {
  if (!chat.onScreen) return;
  const opened = conversation(), other = opened && otherThanMe(opened);
  const typing = !!(opened && other && isAgent(other) && chat.loadedID === chat.openID && !chat.hasNewer && chat.typing?.[opened.id]);
  const sig = typing ? [opened.id, other.id, plainName(other)].join("\n") : "";
  if (sig && live.sig !== sig) {
    live.className = "msg live typing-row left";
    live.replaceChildren(el("div", { class: "typing-indicator", role: "status", "aria-live": "polite" },
      dots(), el("span", {}, plainName(other) + " is typing…")));
  }
  const stuck = sig && live.hidden && atBottom();
  live.hidden = !sig;
  live.sig = sig;
  if (stuck) toBottom(true);
}

// ———— Where the reader is ————

export const fromBottom = () => {
  const box = $("chat-scroll");
  return box.scrollHeight - box.scrollTop - box.clientHeight;
};

export const atBottom = () => fromBottom() < 80;

// toBottom goes to the newest message: gliding when it is near, at once from far up the conversation.
export function toBottom(smooth) {
  const box = $("chat-scroll");
  box.scrollTo({ top: box.scrollHeight, behavior: smooth && !calm.matches && fromBottom() < 2000 ? "smooth" : "instant" });
}

export function drawJump() {
  const away = chat.hasNewer || fromBottom() > 480;
  show("chat-jump", !!chat.openID && chat.loadedID === chat.openID && (away || chat.unseen > 0));
  $("chat-jump").classList.toggle("fresh", chat.unseen > 0);
  $("chat-jump-text").textContent = chat.unseen ? plural(chat.unseen, "New Message") : "Latest";
}

// The day being read is named in the middle of the band over the conversation: the day of the
// message at the top of what shows. It is never part one day and part the next: the name changes in
// one step as the next day's first message comes up to the top, and back as it goes down again.
const dayNow = el("span", { class: "chat-day-name" });
const dayWas = el("span", { class: "chat-day-name was" });
$("chat-day").replaceChildren(dayWas, dayNow);
let dayShown = "";

export function drawDay() {
  const days = chat.loadedID === chat.openID ? [...$("chat-thread").querySelectorAll(".day")] : [];
  $("chat-day").hidden = !days.length;
  if (!days.length) return void (dayShown = "");
  const top = $("chat-scroll").getBoundingClientRect().top;
  let current = days[0];
  for (const day of days.slice(1)) {
    if (day.getBoundingClientRect().top > top) break;
    current = day;
  }
  showDay(current.textContent);
}

// showDay puts a day's name in the band: at once when there was none, when the reader wants no
// motion, or when a change comes before the last one has finished (scrolling fast through several
// days, each can then be read); else the old name fades out and the new one in after it, so the two
// are never read over each other. Only opacity changes.
function showDay(name) {
  if (name === dayShown) return;
  const was = dayShown;
  const hurried = dayNow.getAnimations().length > 0;
  for (const node of [dayNow, dayWas]) for (const a of node.getAnimations()) a.cancel();
  dayShown = name;
  dayNow.textContent = name;
  if (!was || calm.matches || hurried) return;
  dayWas.textContent = was;
  dayWas.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 90, easing: "ease-out" });
  dayNow.animate([{ opacity: 0 }, { opacity: 0, offset: 0.25 }, { opacity: 1 }], { duration: 200, easing: "ease-out" });
}
