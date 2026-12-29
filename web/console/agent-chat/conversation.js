// Reading the open conversation: opening the one the address names, following it, and reading back in it.

import { $, el, flash } from "../../shared/dom.js";
import { me } from "../session.js";
import { chatHref as inboxHref, readChat as readInbox } from "../messages/chat.js";
import { page, replaceAddress, routeParts } from "../router.js";
import { openWhole } from "./bubbles.js";
import { ALL, chat, chatHref, lastMessage, lastSeen, markRead, phone, readChat } from "./chat.js";
import { drawHead, drawSide, peekSoon, resetSideSearch } from "./details.js";
import { drawList } from "./list.js";
import { atBottom, drawDay, drawJump, drawThread, fromBottom, loadingThread, searchedFor, toBottom } from "./thread.js";

const PAGES_BEHIND = 8; // how many pages to read to reach the newest message before giving up on following
const CLOCKS_DIFFER = 5000000000n; // by how many nanoseconds servers' clocks may

const readMessages = (where) => readChat("messages", { conv: chat.openID === ALL ? "" : chat.openID, ...where });

// openAt shows the conversation the address names. With none named, a wide window opens the newest
// one and a phone shows the list.
export async function openAt() {
  if (!chat.onScreen || !chat.conversations || page() !== "messages") return;
  let [at = "", target = ""] = routeParts();
  if (!at && !phone.matches && chat.conversations.length) {
    at = chat.conversations[0].id;
    replaceAddress(chatHref(at));
  }
  $("v-messages").classList.toggle("reading", !!at);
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
  Object.assign(chat, { loadedID: "", messages: [], unseen: 0, firstNew: "" });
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
    return $("agent-chat-thread").replaceChildren(el("p", { class: "chat-note" }, "Couldn't load this conversation: " + e.message));
  }
  if (gen !== chat.visit) return;
  if (at !== ALL) {
    // Nothing is kept of this conversation: show the newest one, or the list, in its place.
    if (!read.conversation) {
      // Links copied while private conversations used #messages still open
      // in the inbox. A lookup must not mark a private thread read.
      if (me.user) {
        const found = target
          ? await readInbox("messages/" + encodeURIComponent(target)).then((m) => m.conv === at).catch(() => false)
          : await readInbox("conversations").then((r) => r.conversations?.some((c) => c.id === at)).catch(() => false);
        if (gen !== chat.visit || page() !== "messages") return;
        if (found) return location.replace(inboxHref(at, target));
      }
      replaceAddress("#messages");
      return openAt();
    }
    // The list holds only the newest conversations, so this one is kept for when it is not among them.
    chat.unlisted = read.conversation;
    drawHead();
    drawSide();
  }
  Object.assign(chat, { loadedID: at, messages: read.messages, hasOlder: read.older, hasNewer: read.newer });
  const unseen = at === ALL || target ? null : chat.messages.find((m) => m.id > lastSeen(at));
  // The line goes above the first unread message, unless every message here is unread.
  chat.firstNew = unseen && unseen !== chat.messages[0] ? unseen.id : "";
  const searched = target && searchedFor();
  if (searched) chat.expanded.add(target);
  drawThread();
  if (target) showTarget();
  else if (chat.firstNew) chat.nodes.get("new").scrollIntoView({ block: "start", behavior: "instant" });
  else toBottom(false);
  if (searched) openWhole(target).then(showTarget);
  readToEnd();
  drawJump();
  peekSoon();
}

// showTarget scrolls to the message the address names and marks it for a moment.
function showTarget() {
  const node = chat.nodes.get(chat.target);
  if (!node) return;
  node.scrollIntoView({ block: "center", behavior: "instant" });
  flash(node);
}

// readToEnd counts the conversation as read while its newest message is on screen.
export function readToEnd() {
  if (!chat.openID || chat.loadedID !== chat.openID || chat.hasNewer || !chat.messages.length || !atBottom()) return;
  chat.unseen = 0;
  markRead(chat.openID, lastMessage().id);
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
  const waiting = chat.messages.filter((m) => (m.pending || m.receipt === "waiting") && (!following || m.id < from)).slice(-8);
  const answers = Promise.all(waiting.map((m) => readChat("messages/" + encodeURIComponent(m.id)).catch(() => null)));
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
  for (const m of added) chat.arrived.add(m.id);
  drawThread();
  if (!added.length) return wasAtEnd && toBottom(false); // an answer made the last row taller
  if (wasAtEnd && !document.hidden) {
    toBottom(true);
    return markRead(chat.openID, lastMessage().id);
  }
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
  const gen = chat.visit, box = $("agent-chat-scroll"), before = which === "before";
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

$("agent-chat-scroll").addEventListener("scroll", () => {
  if (chat.loadedID !== chat.openID || !chat.openID) return;
  drawDay();
  if ($("agent-chat-scroll").scrollTop < 240 && chat.hasOlder) readMore("before");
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

$("agent-chat-jump").addEventListener("click", jump);
