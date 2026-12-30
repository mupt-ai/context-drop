// Reading the open conversation: opening the one the address names, following it, and reading back in it.

import { $, el, flash } from "../../shared/dom.js";
import { readTranscript } from "../components/transcript.js";
import { loadRoster, roster, rosterError } from "../hires/store.js";
import { page, replaceAddress, routeParts } from "../router.js";
import { me, state } from "../session.js";
import { openWhole } from "./bubbles.js";
import { ALL, chat, chatHref, conversation, isLiveCodingAgent, isMine, lastMessage, listChanged, listed, openChanged, otherThanMe, phone, readChat } from "./chat.js";
import { drawHead, drawSide, resetSideSearch } from "./details.js";
import { drawList } from "./list.js";
import { atBottom, drawDay, drawJump, drawThread, fromBottom, loadingThread, searchedFor, toBottom } from "./thread.js";

const PAGES_BEHIND = 8; // how many pages to read to reach the newest message before giving up on following
const CLOCKS_DIFFER = 5000000000n; // by how many nanoseconds servers' clocks may

const readMessages = (where) => readChat("messages", { conv: chat.openID === ALL ? "" : chat.openID, ...where });

// openAt shows the conversation the address names. With none named, a wide window opens the newest
// one and a phone shows the list.
export async function openAt() {
  if (!chat.onScreen || !chat.conversations || page() !== "inbox") return;
  let [at = "", target = ""] = routeParts();
  if (!at && !phone.matches && chat.conversations.length) {
    at = chat.conversations[0].id;
    replaceAddress(chatHref(at));
  }
  $("v-inbox").classList.toggle("reading", !!at);
  const key = at + "/" + target;
  if (key === chat.shownAddress) return;
  const loaded = at === chat.openID && chat.loadedID === at;
  if (at !== chat.openID) {
    chat.detailsOver = false;
    resetSideSearch();
  }
  Object.assign(chat, { shownAddress: key, openID: at, target });
  drawList();
  // A message already on screen is only scrolled to.
  if (loaded && (!target || chat.messages.some((m) => m.id === target))) {
    drawThread();
    return showTarget();
  }
  const gen = ++chat.visit;
  Object.assign(chat, { loadedID: "", messages: [], trace: null, unseen: 0, firstNew: "" });
  drawHead();
  drawSide();
  if (!at) return drawThread();
  chat.nodes.clear();
  loadingThread();
  drawDay();
  drawJump();
  let read;
  try {
    read = await readMessages({ around: target });
  } catch (e) {
    if (gen !== chat.visit) return;
    chat.shownAddress = ""; // the next look tries again
    return $("chat-thread").replaceChildren(el("p", { class: "chat-note" }, "Couldn't load this conversation: " + e.message));
  }
  if (gen !== chat.visit) return;
  if (at !== ALL) {
    let conv = read.conversation;
    if (!conv && me.user && state?.keeps_agents) {
      if (!roster && !rosterError) {
        await loadRoster();
        if (gen !== chat.visit) return;
      }
      const hire = roster?.agents.find((h) => h.dm === at && h.can_message && h.console !== false);
      if (hire) {
        conv = {
          id: at,
          a: { id: me.user.id, name: me.user.name, kind: "person" },
          b: { id: hire.agent, name: hire.name, kind: "hire" },
          count: 0,
          unread: 0,
          started: null,
          last: null,
        };
      }
    }
    if (!conv && me.user && state?.agent_dms) {
      const agentID = Object.entries(state.agent_dms).find(([, dm]) => dm === at)?.[0];
      const agent = agentID && state.agents.find((a) => a.id === agentID && a.status !== "offline");
      if (agent) {
        conv = {
          id: at,
          a: { id: me.user.id, name: me.user.name, kind: "person" },
          b: { id: agent.id, name: agent.name || agent.agent_type || "", kind: agent.kind },
          count: 0,
          unread: 0,
          started: null,
          last: null,
        };
      }
    }
    // Nothing is kept of this conversation: show the newest one, or the list, in its place.
    if (!conv) {
      replaceAddress("#inbox");
      openChanged.send();
      return openAt();
    }
    // The list holds only the newest conversations, so this one is kept for when it is not among them.
    chat.unlisted = conv;
    openChanged.send();
  }
  const other = at !== ALL ? otherThanMe(chat.unlisted) : null;
  let trace = null;
  if (other && isLiveCodingAgent(other)) {
    const got = await readTranscript(other.id, 100, "No activity yet.", { prompt: true });
    if (gen !== chat.visit) return;
    trace = { agentID: other.id, ...got };
  }
  Object.assign(chat, { loadedID: at, messages: read.messages, trace, hasOlder: read.older, hasNewer: read.newer });
  const unseen = at === ALL || target ? null : chat.messages.find((m) => isMine(m.to) && !m.read_at);
  // Reading up to the newest is what marked them read.
  const row = listed(at);
  if (row?.unread && !read.newer) {
    chat.inbox -= row.unread;
    row.unread = 0;
    listChanged.send();
  }
  // The line goes above the first unread message, unless every message here is unread.
  chat.firstNew = unseen && unseen !== chat.messages[0] ? unseen.id : "";
  const searched = target && searchedFor();
  if (searched) chat.expanded.add(target);
  drawThread();
  if (trace) openChanged.send();
  if (trace) toBottom(false);
  else if (target) showTarget();
  else if (chat.firstNew) chat.nodes.get("new").scrollIntoView({ block: "start", behavior: "instant" });
  else toBottom(false);
  if (searched && !trace) openWhole(target).then(showTarget);
  readToEnd();
  drawJump();
}

// refreshTrace updates the live coding agent raw trace on screen, staying pinned at the latest entries when at bottom.
export async function refreshTrace() {
  if (!chat.onScreen || !chat.openID || chat.loadedID !== chat.openID) return;
  const opened = conversation(), other = opened && otherThanMe(opened);
  if (!other || !isLiveCodingAgent(other)) {
    if (chat.trace) {
      chat.trace = null;
      drawThread();
    }
    return;
  }
  const gen = chat.visit;
  const wasBlocked = chat.trace?.agentID === other.id && !!(chat.trace.blocked || chat.trace.prompt);
  const got = await readTranscript(other.id, 100, "No activity yet.", { prompt: true }, wasBlocked);
  if (gen !== chat.visit) return;
  if (chat.trace?.agentID === other.id && chat.trace.key === got.key) return;
  const wasAtEnd = atBottom();
  chat.trace = { agentID: other.id, ...got };
  drawThread();
  if (wasAtEnd) toBottom(false);
  drawJump();
}

// showTarget scrolls to the message the address names and marks it for a moment.
function showTarget() {
  const node = chat.nodes.get(chat.target);
  if (!node) return;
  node.scrollIntoView({ block: "center", behavior: "instant" });
  flash(node);
}

// readToEnd counts what arrived below as seen while the newest message is on screen.
export function readToEnd() {
  if (!chat.openID || chat.loadedID !== chat.openID || chat.hasNewer || !chat.messages.length || !atBottom()) return;
  chat.unseen = 0;
}

// justBefore is a place a little before a message, to read on from: servers' clocks differ by a
// moment, so a message kept by another server can sort just before the last one seen. An ID starts with
// its time in nanoseconds.
const justBefore = (id) => (BigInt("0x" + id.slice(0, 16)) - CLOCKS_DIFFER).toString(16).padStart(16, "0");

// merge adds messages to the open conversation, replacing the ones it already has, and returns the
// ones it did not have.
function merge(list) {
  const have = new Map(chat.messages.map((m) => [m.id, m]));
  const added = [];
  for (const m of list) {
    if (!have.has(m.id)) added.push(m);
    have.set(m.id, m);
  }
  chat.messages = [...have.values()].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  return added;
}

// catchUp reads what was said in the open conversation since it was last read, the answers to
// questions that were still being answered, and whether messages not yet read have been.
export async function catchUp() {
  if (!chat.openID || chat.loadedID !== chat.openID) return;
  const gen = chat.visit;
  // A reader back among old messages gets only the answers: scrolling down reads on from there.
  const following = !chat.hasNewer;
  let from = chat.messages.length ? justBefore(lastMessage().id) : "";
  const waiting = chat.messages.filter((m) => (m.pending || m.receipt === "sending" || m.receipt === "unconfirmed" || m.receipt === "waiting" || (m.to.kind === "person" && !isMine(m.to) && !m.read_at)) && (!following || m.id < from));
  const answers = Promise.all(waiting.map((m) => readChat("messages/" + m.id).catch(() => null)));
  // A page at a time, each on from the end of the one before: a burst can be longer than a page, and
  // so can the moment that is read again.
  const got = [];
  let behind = following;
  for (let pages = 0; behind && pages < PAGES_BEHIND; pages++) {
    const read = await readMessages({ after: from });
    if (gen !== chat.visit) return;
    got.push(...read.messages);
    if (!from) chat.hasOlder = !!read.older;
    behind = read.newer && read.messages.length > 0;
    from = read.messages.at(-1)?.id;
  }
  got.push(...(await answers).filter(Boolean));
  if (gen !== chat.visit) return;
  const wasAtEnd = atBottom();
  // Too far behind to read on: whoever was following starts again from the newest messages, and
  // whoever was reading back stays there, with the way to the latest.
  if (behind && wasAtEnd) return startOver();
  const added = merge(got);
  if (behind) chat.hasNewer = true;
  for (const m of added) if (!m.client_id || !isMine(m.from)) chat.arrived.add(m.id);
  drawThread();
  if (!added.length) return wasAtEnd && toBottom(false); // an answer made the last row taller
  if (wasAtEnd && !document.hidden) return toBottom(true);
  chat.unseen += added.length;
  drawJump();
}

// startOver has the next openAt read the conversation again from its newest messages.
function startOver() {
  replaceAddress(chatHref(chat.openID));
  Object.assign(chat, { target: "", shownAddress: "", loadedID: "" });
}

// readMore reads the messages before the first one loaded, or after the last, when the reader
// scrolls there.
let paging = false;

async function readMore(which) {
  if (paging || !chat.messages.length) return;
  paging = true;
  const gen = chat.visit, box = $("chat-scroll"), before = which === "before";
  try {
    const read = await readMessages({ [which]: before ? chat.messages[0].id : lastMessage().id });
    if (gen !== chat.visit) return;
    const { scrollHeight, scrollTop } = box;
    merge(read.messages);
    if (before) chat.hasOlder = read.older;
    else chat.hasNewer = read.newer;
    drawThread();
    // Messages added above push the ones on screen down; put them back where they were.
    if (before) box.scrollTop = scrollTop + (box.scrollHeight - scrollHeight);
    drawJump();
  } catch {
    // The next scroll tries again.
  } finally {
    paging = false;
  }
}

$("chat-scroll").addEventListener("scroll", () => {
  if (chat.loadedID !== chat.openID || !chat.openID) return;
  drawDay();
  if ($("chat-scroll").scrollTop < 240 && chat.hasOlder) readMore("before");
  if (chat.hasNewer && fromBottom() < 240) readMore("after");
  readToEnd();
  drawJump();
}, { passive: true });

// jump goes to the newest message, reading it first if the reader was back among old ones.
export function jump() {
  if (!chat.openID) return;
  if (chat.hasNewer) {
    startOver();
    return openAt();
  }
  if (chat.target) {
    replaceAddress(chatHref(chat.openID));
    Object.assign(chat, { target: "", shownAddress: chat.openID + "/" });
  }
  chat.unseen = 0;
  toBottom(true);
}

$("chat-jump").addEventListener("click", jump);
