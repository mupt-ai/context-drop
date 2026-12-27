// What the Messages page knows: the org's conversations between agents, and the one that is open.

import { $, el, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { kindMark, KINDS, STATUSES, statusOf } from "../components/agent-mark.js";
import { machineAvatar } from "../components/avatar.js";
import { plural } from "../format.js";
import { inOrg, org, state } from "../session.js";
import { signal } from "../signal.js";
import { readStored, writeStored } from "../storage.js";

export const chat = {
  onScreen: false,
  version: "", // what the server last said the org's messages were; sent back so it answers only on change
  conversations: null, // newest first; null until the first answer
  statuses: {}, // agent ID → what it is doing now

  // The open conversation.
  shownAddress: "", // the conversation and message of the address last acted on
  openID: "", // its ID, "all" for every conversation at once, or "" for none
  loadedID: "", // the conversation messages belongs to
  unlisted: null, // the conversation as last heard of, for when it is too old to be among conversations
  messages: [],
  hasOlder: false, // there are messages before the first one loaded
  hasNewer: false, // and after the last: the reader went back to an old message
  target: "", // the message the address names, shown and marked
  firstNew: "", // the first message the reader had not seen when the conversation opened
  unseen: 0, // how many messages arrived below while the reader was scrolled up
  arrived: new Set(), // messages that came in while the page was open, which slide in
  expanded: new Set(), // long messages the reader opened
  wholeTexts: new Map(), // message ID → its full text and answer, for ones a page cut short
  nodes: new Map(), // the drawn rows, by key, kept while they say the same thing
  visit: 0, // counts conversations opened and the page left, so an answer for what the reader left is dropped

  query: "", // what the search box over the list holds
  detailsOver: false, // the details are over the conversation, in a window with no room beside it
  peeks: new Map(), // agent ID → what it last did
};

export const threadChanged = signal(); // the open conversation has to be drawn again
export const listChanged = signal(); // and the list of them

export const ALL = "all";
export const phone = matchMedia("(max-width: 860px)");
export const roomy = matchMedia("(min-width: 1320px)");

export function readChat(path, params) {
  const query = new URLSearchParams(Object.entries(params).filter(([, value]) => value)).toString();
  return api("GET", inOrg("chat" + path + (query && "?" + query)));
}

export const chatHref = (at, id) => "#messages" + (at ? "/" + at : "") + (id ? "/" + id : "");

export const listed = (id) => (chat.conversations || []).find((c) => c.id === id);
// conversation is the open one: one of the list's, or an older one a link or a search led to.
export const conversation = () => listed(chat.openID) || (chat.unlisted?.id === chat.openID ? chat.unlisted : undefined);
export const lastMessage = () => chat.messages.at(-1);

// ———— What the reader has seen, kept in this browser ————

const reader = {
  read: {}, // conversation ID → the last message the reader saw there
  base: "", // the org's newest message when this browser first opened the page: older ones count as read
  side: true, // the details are open beside the conversation, where there is room for them
};

export function loadReader() {
  const saved = readStored("cd-chat:" + org);
  if (!saved) return;
  reader.read = saved.read || {};
  reader.base = saved.base || "";
  if (saved.side !== undefined) reader.side = !!saved.side;
}
const saveReader = () => writeStored("cd-chat:" + org, reader);

// startReading counts what is already there as read, the first time this browser opens the org's messages.
export function startReading(latest) {
  if (reader.base) return;
  reader.base = latest || "0";
  saveReader();
}

export const lastSeen = (id) => reader.read[id] || reader.base;
export const isUnread = (c) => c.last.id > lastSeen(c.id);

export function markRead(id, upTo) {
  if (!id || id === ALL || !upTo || upTo <= lastSeen(id)) return;
  reader.read[id] = upTo;
  saveReader();
  listChanged.send();
}

export const sideOn = () => (roomy.matches ? reader.side : chat.detailsOver);

export function flipSide() {
  if (roomy.matches) reader.side = !reader.side;
  else chat.detailsOver = !chat.detailsOver;
  saveReader();
}

// ———— Agents, as messages name them ————

const sessionOf = (id) => id.slice(id.indexOf("/") + 1);
export const machineOf = (id) => id.slice(0, id.indexOf("/"));

// known is the agent as its machine reports it now, if it still does.
export const known = (id) => state.agents.find((agent) => agent.id === id);

// nameOf is what an agent is called: its session's name now, or the one it had when it spoke.
export function nameOf(agent) {
  const now = known(agent.id);
  return now?.name || now?.agent_type || agent.name || "";
}

export const plainName = (agent) => nameOf(agent) || sessionOf(agent.id);

// agentLabel draws an agent's name, or its session ID in mono when it has none.
export const agentLabel = (agent) => (nameOf(agent) ? el("span", { class: "clip" }, nameOf(agent)) : el("span", { class: "clip id" }, sessionOf(agent.id)));

// doingNow is what an agent is doing; one its machine no longer reports has ended.
export const doingNow = (id) => (chat.statuses[id] ? statusOf({ status: chat.statuses[id] }) : "ended");
export const doingWord = (id) => STATUSES[doingNow(id)] || "Ended";

// whatIs says in words what a picture shows: what the agent is and the machine it runs on.
const chatKind = (agent) => KINDS[agent.kind] || "Agent";
export const whatIs = (agent) => chatKind(agent) + " on " + machineOf(agent.id);
export const kindAndID = (agent) => chatKind(agent) + " · " + agent.id;

// agentPicture is an agent's picture: its machine, with what the agent is in a badge at the lower right.
// It is named as one image. No mark on it shows what the agent is doing; where nothing beside it says so
// either, saysStatus adds that to its name.
export function agentPicture(agent, saysStatus) {
  const doing = doingNow(agent.id), busy = saysStatus && (doing === "working" || doing === "blocked");
  const machine = state.machines.find((m) => m.name === machineOf(agent.id)) || {};
  return el("span", { class: "ava", role: "img", "aria-label": whatIs(agent) + (busy ? ", " + doing : ""), title: kindAndID(agent) },
    el("span", { class: "ava-face" }, machineAvatar(machine, "ava-photo")),
    el("span", { class: "ava-kind" }, kindMark(agent.kind)));
}

// faces changes when any machine's picture does, so rows that show one are drawn again.
export const faces = () => state.machines.map((m) => [m.name, m.photo, m.photo_source]);

// kept says how long messages are, for the end of a sentence.
export const kept = () => (state.chat_days ? "kept for " + plural(state.chat_days, "day") : "");

export function chatFail(text) {
  $("chat-error").textContent = text;
  show("chat-error", true);
}
