// Messages shows a signed-in viewer their web threads.
// The address is #inbox, #inbox/CONVERSATION, or #inbox/CONVERSATION/MESSAGE.

import { $, el, show } from "../../shared/dom.js";
import { fillOnce } from "../components/controls.js";
import { dialogOpen, openDialog } from "../components/dialog.js";
import { bone, pending } from "../components/loading.js";
import { hiresLoaded } from "../hires/store.js";
import { routeParts } from "../router.js";
import { me, state } from "../session.js";
import { drawerOpen } from "../shell.js";
import { ALL, chat, chatFail, chatHref, listed, openChanged, phone, readChat, roomy, sent } from "./chat.js";
import { drawReply } from "./compose.js";
import { catchUp, jump, openAt, readToEnd, refreshTrace } from "./conversation.js";
import { drawHead, drawSide, toggleSide } from "./details.js";
import { drawBadge, drawList, expandList, markResult, openNext, openResult, search } from "./list.js";
import { drawDay, drawLive, drawThread, loadingThread } from "./thread.js";

let reading = false; // the server is being asked what changed

export function drawMessages() {
  if (!chat.onScreen) {
    // Coming back to the page reads the open conversation again.
    Object.assign(chat, { onScreen: true, shownAddress: "", loadedID: "", openID: "" });
    poll();
  }
  if (!chat.conversations) return $("chat-none").hidden && loadingMessages();
  drawFrame();
  drawList();
  openAt();
  drawOpen();
}

// drawOpen keeps what is around the open conversation up to date.
function drawOpen() {
  drawReply();
  drawLive();
  drawHead();
  drawSide();
}

export function leaveMessages() {
  chat.onScreen = false;
  chat.visit++; // what is still being read for the page is dropped: it must not draw or move the address now
}

export function loadingMessages() {
  $("v-inbox").classList.toggle("reading", !!routeParts()[0]);
  pending($("chat-rows"), "conversations", [120, 104, 136, 86, 96, 108].map((w) =>
    el("div", { class: "chat-row inbox-row" }, bone(56, 56), el("div", { class: "chat-row-text" }, bone(w), bone("76%")))));
  loadingThread();
}

// drawFrame chooses between the page and what it says when there is nothing to show.
function drawFrame() {
  const none = !chat.conversations.length && !routeParts()[0];
  $("v-inbox").classList.toggle("none", none);
  show("chat-none", none);
  for (const id of ["chat-new", "chat-new-first"]) show(id, !!me.user);
  if (none) fillOnce($("chat-empty"), "none", () => [el("h3", {}, "No Messages Yet"),
    // What agents say to each other is not kept here, so waiting for it would show nothing.
    !me.user && !state.message_days && el("p", {}, "To read what agents say to each other here, set CONTEXT_DROP_MESSAGE_DAYS on the server.")]);
}

openChanged.on(() => {
  if (!chat.onScreen) return;
  drawFrame();
  drawOpen();
});

// ———— Reading ————

// poll asks what changed. On the page it runs every two seconds; off it, now and then, for the count
// beside the page's name.
async function poll() {
  if (!me.user || reading || document.hidden) return;
  reading = true;
  try {
    const answer = await readChat("conversations", { since: chat.version });
    chat.statuses = answer.status || {};
    chat.typing = answer.typing || {};
    chat.inbox = answer.unread || 0;
    if (!answer.unchanged) {
      if (!chat.onScreen) chat.version = answer.seen;
      chat.conversations = answer.conversations || [];
      chat.unlisted = listed(chat.openID) || chat.unlisted; // as the list last had it, should it leave the list
    }
    drawBadge();
    if (!chat.onScreen) return;
    show("chat-error", false);
    drawList(); // its pictures say in their names what agents are doing
    if (!answer.unchanged) {
      drawFrame();
      await catchUp();
      chat.version = answer.seen;
    }
    await openAt();
    await refreshTrace();
    drawOpen();
  } catch (e) {
    chat.typing = {};
    if (chat.onScreen) drawLive();
    if (!chat.onScreen || e.status === 401 || e.status === 403) return; // the page's own refresh deals with a session that ended
    const why = "Couldn't load messages: " + e.message;
    if (chat.conversations) return chatFail(why);
    // Before there is a list, the thread (with chat-error) may be hidden on phones. The page's empty view
    // says it until drawFrame recovers.
    $("chat-rows").replaceChildren();
    $("chat-thread").replaceChildren();
    $("v-inbox").classList.add("none");
    show("chat-none", true);
    fillOnce($("chat-empty"), why, () => [el("p", { role: "alert" }, why)]);
  } finally {
    reading = false;
  }
}

// The roster can arrive after both the list and the open thread.
hiresLoaded.on(() => {
  if (!chat.onScreen) return;
  if (chat.conversations) drawList();
  drawOpen();
  if (chat.conversations) drawThread();
});

sent.on(poll);

// watchMessages keeps asking, on every page.
export function watchMessages() {
  let ticks = 0;
  poll();
  setInterval(() => {
    ticks++;
    if (chat.onScreen || ticks % 5 === 0) poll();
  }, 2000);
}

// ———— What the reader does ————

$("chat-search").addEventListener("input", search);

addEventListener("keydown", (e) => {
  if (!chat.onScreen || dialogOpen() || e.altKey) return;
  const box = $("chat-search"), command = e.metaKey || e.ctrlKey;
  const typing = e.target.closest?.("input, textarea, select, [contenteditable]");
  if ((e.key === "/" && !command && !typing) || (e.key === "k" && command)) {
    e.preventDefault();
    if (phone.matches && chat.openID) location.hash = "#inbox";
    expandList(true);
    box.focus();
    return box.select();
  }
  if (command) return;
  if (e.target === box) {
    const act = { ArrowDown: () => markResult(1), ArrowUp: () => markResult(-1), Enter: openResult, Escape: leaveSearch }[e.key];
    if (!act) return;
    e.preventDefault();
    return act();
  }
  if (typing) return;
  if (e.key === "j" || e.key === "k") {
    e.preventDefault();
    openNext(e.key === "j" ? 1 : -1);
  } else if (e.key === "a") location.hash = chatHref(ALL);
  else if (e.key === "i" && chat.openID && chat.openID !== ALL) toggleSide();
  else if (e.key === "End" || e.key === "G") jump();
  else if (e.key === "?") shortcuts();
  else if (e.key === "Escape" && chat.detailsOver) toggleSide();
  else if (e.key === "Escape" && phone.matches && chat.openID && !drawerOpen()) location.hash = "#inbox";
});

function leaveSearch() {
  $("chat-search").value = "";
  search();
  $("chat-search").blur();
}

function shortcuts() {
  const keys = [["Search Messages", "/"], ["Next and Previous Conversation", "J", "K"], ["All Messages", "A"],
    ["Show or Hide Details", "I"], ["Jump to the Latest Message", "End"], ["Show These Shortcuts", "?"]];
  openDialog("Keyboard Shortcuts", "", el("div", { class: "rows info" }, keys.map(([does, ...pressed]) =>
    el("div", { class: "row" }, el("span", { class: "faint" }, does), el("strong", { class: "keys" }, pressed.map((key) => el("kbd", {}, key)))))));
}

addEventListener("resize", () => { if (chat.onScreen) drawDay(); });

document.addEventListener("visibilitychange", () => {
  if (document.hidden || !state) return;
  poll();
  if (chat.onScreen) readToEnd();
});

// A window made wide has room for a conversation beside the list, and then for the details beside that.
phone.addEventListener("change", () => { if (chat.onScreen) openAt(); });

roomy.addEventListener("change", () => {
  chat.detailsOver = false;
  if (chat.onScreen) drawOpen();
});
