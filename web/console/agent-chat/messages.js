// The Messages page: what the org's agents said to each other, as conversations between two agents.
// It only shows; nobody types here. Messages between agents and people stay in their connected extensions.
// The address is #messages, #messages/CONVERSATION, or #messages/CONVERSATION/MESSAGE.

import { $, el, show } from "../../shared/dom.js";
import { fillOnce } from "../components/controls.js";
import { copyRow, copyRows } from "../components/copy-row.js";
import { dialogOpen, openDialog } from "../components/dialog.js";
import { bone, pending } from "../components/loading.js";
import { routeParts } from "../router.js";
import { state } from "../session.js";
import { drawerOpen } from "../shell.js";
import { ALL, chat, chatFail, chatHref, kept, listed, phone, readChat, roomy, startReading } from "./chat.js";
import { catchUp, jump, openAt, readToEnd } from "./conversation.js";
import { drawHead, drawSide, peek, toggleSide } from "./details.js";
import { drawBadge, drawList, expandList, markResult, openNext, openResult, search } from "./list.js";
import { drawDay, drawLive, loadingThread } from "./thread.js";

let reading = false; // the server is being asked what changed

export function drawMessages() {
  if (!chat.onScreen) {
    // Coming back to the page reads the open conversation again.
    Object.assign(chat, { onScreen: true, shownAddress: "", loadedID: "", openID: "" });
    poll();
  }
  if (!chat.conversations) return $("agent-chat-none").hidden && loadingMessages();
  drawFrame();
  drawList();
  openAt();
  drawOpen();
}

// drawOpen keeps what the open conversation's agents are doing now up to date.
function drawOpen() {
  drawLive();
  drawHead();
  drawSide();
}

export function leaveMessages() {
  chat.onScreen = false;
  chat.visit++; // what is still being read for the page is dropped: it must not draw or move the address now
}

export function loadingMessages() {
  $("v-messages").classList.toggle("reading", !!routeParts()[0]);
  pending($("agent-chat-rows"), "conversations", [120, 104, 136, 86, 96, 108].map((w) =>
    el("div", { class: "chat-row" }, bone(32, 32), el("div", { class: "chat-row-text" }, bone(w), bone("76%")))));
  loadingThread();
}

// drawFrame chooses between the page and what it says when there is nothing to show.
function drawFrame() {
  const none = !chat.conversations.length;
  $("messages-sub").textContent = "What the org's agents said to each other" + (kept() && ", " + kept()) + ".";
  $("v-messages").classList.toggle("none", none);
  show("agent-chat-none", none);
  if (none) fillOnce($("agent-chat-empty"), "none", () => (state.message_days
    ? [el("h3", {}, "No Messages Yet"),
      el("p", {}, "When one agent messages or asks another, their conversation shows here as it happens. To see one, give an agent this prompt:"),
      copyRows(copyRow("Use cdrop to find another agent in the org and ask it what it is working on."))]
    : [el("h3", {}, "This Server Keeps No Messages"),
      el("p", {}, "Agents still message each other, and Activity lists who messaged whom. To read what they said here, set CONTEXT_DROP_MESSAGE_DAYS on the server to the number of days to keep it.")]));
}

// ———— Reading ————

// poll asks what changed. On the page it runs every two seconds; off it, now and then, for the count
// beside the page's name.
async function poll() {
  if (reading || document.hidden) return;
  reading = true;
  try {
    const answer = await readChat("conversations", { since: chat.version });
    chat.statuses = answer.status || {};
    if (!answer.unchanged) {
      chat.version = answer.seen;
      chat.conversations = answer.conversations || [];
      chat.unlisted = listed(chat.openID) || chat.unlisted; // as the list last had it, should it leave the list
      startReading(answer.latest);
    }
    drawBadge();
    if (!chat.onScreen) return;
    show("agent-chat-error", false);
    drawList(); // its pictures say in their names what agents are doing
    if (!answer.unchanged) {
      drawFrame();
      await catchUp();
    }
    await openAt();
    drawOpen();
  } catch (e) {
    if (!chat.onScreen || e.status === 401 || e.status === 403) return; // the page's own refresh deals with a session that ended
    const why = "Couldn't load messages: " + e.message;
    if (chat.conversations) return chatFail(why);
    // Before there is a list, the thread (with chat-error) may be hidden on phones. The page's empty view
    // says it until drawFrame recovers.
    $("agent-chat-rows").replaceChildren();
    $("agent-chat-thread").replaceChildren();
    $("v-messages").classList.add("none");
    show("agent-chat-none", true);
    fillOnce($("agent-chat-empty"), why, () => [el("p", { role: "alert" }, why)]);
  } finally {
    reading = false;
  }
}

// watchMessages keeps asking, on every page.
export function watchMessages() {
  let ticks = 0;
  poll();
  setInterval(() => {
    ticks++;
    if (chat.onScreen || ticks % 5 === 0) poll();
    if (chat.onScreen && ticks % 4 === 0) peek(false);
  }, 2000);
}

// ———— What the reader does ————

$("agent-chat-search").addEventListener("input", search);

addEventListener("keydown", (e) => {
  if (!chat.onScreen || dialogOpen() || e.altKey) return;
  const box = $("agent-chat-search"), command = e.metaKey || e.ctrlKey;
  const typing = e.target.closest?.("input, textarea, select, [contenteditable]");
  if ((e.key === "/" && !command && !typing) || (e.key === "k" && command)) {
    e.preventDefault();
    if (phone.matches && chat.openID) location.hash = "#messages";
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
  else if (e.key === "Escape" && phone.matches && chat.openID && !drawerOpen()) location.hash = "#messages";
});

function leaveSearch() {
  $("agent-chat-search").value = "";
  search();
  $("agent-chat-search").blur();
}

function shortcuts() {
  const keys = [["Search Agents and Messages", "/"], ["Next and Previous Conversation", "J", "K"], ["All Messages", "A"],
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
