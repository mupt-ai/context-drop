// What the Messages page knows: the conversations the person looking may read, and the one that is open.

import { $, el, icon, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { cloudNames, isCloud, kindMark, KINDS, STATUSES, statusOf } from "../components/agent-mark.js";
import { hirePhoto, hirePicture } from "../hires/picture.js";
import { roster } from "../hires/store.js";
import { hireOf } from "../agents/roster.js";
import { machineAvatar, personAvatar } from "../components/avatar.js";
import { plural } from "../format.js";
import { inOrg, me, org, state } from "../session.js";
import { signal } from "../signal.js";
import { readStored, writeStored } from "../storage.js";

export const chat = {
  onScreen: false,
  version: "", // what the server last said the org's messages were; sent back so it answers only on change
  conversations: null, // newest first; null until the first answer
  inbox: 0, // how many messages to the person they have yet to read
  statuses: {}, // agent ID → what it is doing now
  typing: {}, // conversation ID → true while the agent is actively working on this DM thread

  // The open conversation.
  shownAddress: "", // the conversation and message of the address last acted on
  openID: "", // its ID, "all" for every conversation at once, or "" for none
  loadedID: "", // the conversation messages belongs to
  unlisted: null, // the conversation as last heard of, for when it is too old to be among conversations
  messages: [],
  trace: null, // live coding agent raw trace: { agentID, key, draw }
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
};

export const threadChanged = signal(); // the open conversation has to be drawn again
export const listChanged = signal(); // and the list of them
export const openChanged = signal(); // the open conversation changed (including an empty hire DM)
export const sent = signal(); // a message was sent from here: the server has it now

export const ALL = "all";
export const phone = matchMedia("(max-width: 860px)");
export const roomy = matchMedia("(min-width: 1320px)");

export function readChat(path, params = {}) {
  const query = new URLSearchParams(Object.entries(params).filter(([, value]) => value)).toString();
  return api("GET", inOrg(path + (query && "?" + query)));
}

export const chatHref = (at, id) => "#inbox" + (at ? "/" + at : "") + (id ? "/" + id : "");

export const listed = (id) => (chat.conversations || []).find((c) => c.id === id);
// conversation is the open one: one of the list's, or an older one a link or a search led to.
export const conversation = () => listed(chat.openID) || (chat.unlisted?.id === chat.openID ? chat.unlisted : undefined);
export const lastMessage = () => chat.messages.at(-1);

// The person's own conversations are the ones they are at one end of. Only these have unread messages.
export const isMine = (member) => !!me.user && member.id === me.user.id;
export const otherThanMe = (c) => (isMine(c.a) ? c.b : isMine(c.b) ? c.a : null);

// hireDMHref is the direct-message address for a hire the signed-in viewer can message right now.
export function hireDMHref(hire) {
  if (!me.user || !hire?.can_message || hire.console === false || !hire.running) return "";
  const conv = hire.dm || chat.conversations?.find((c) => otherThanMe(c)?.id === hire.agent)?.id;
  return conv ? chatHref(conv) : "";
}

// agentDMHref is the direct-message address for a live coding agent (interactive if messageable, read-only trace otherwise).
export function agentDMHref(agent) {
  if (!me.user || !agent || agent.status === "offline" || hireOf(agent.id)) return "";
  const conv = state?.agent_dms?.[agent.id] || chat.conversations?.find((c) => otherThanMe(c)?.id === agent.id)?.id;
  return conv ? chatHref(conv) : "";
}

// canMessageAgent reports whether the signed-in viewer can message a live coding agent right now.
export function canMessageAgent(agent) {
  if (!me.user || !agent || agent.role !== "main" || agent.status === "offline" || hireOf(agent.id)) return false;
  if (isCloud(agent)) return !!state.agent_dms?.[agent.id] && ["working", "idle", "blocked"].includes(agent.status);
  const machine = state?.machines?.find((m) => m.name === (agent.machine || machineOf(agent.id)));
  return !!machine?.online && (!machine.accept || machine.accept === "org" || (machine.accept === "mine" && machine.added_by_id === me.user.id));
}

// isCodingAgent reports whether a conversation member is a coding agent (not a hire or person).
export const isCodingAgent = (member) => !!member && isAgent(member) && !hireOf(member.id);

// isLiveCodingAgent reports whether a conversation member is a live coding agent whose raw trace can be read.
export function isLiveCodingAgent(member) {
  if (!isCodingAgent(member)) return false;
  const now = known(member.id);
  return !!now && now.status !== "offline";
}

// What this browser keeps for the reader: whether the details are open beside the conversation, where there is room.
const reader = { side: true };

export const loadReader = () => Object.assign(reader, readStored("cd-inbox:" + org));
const saveReader = () => writeStored("cd-inbox:" + org, reader);

export const sideOn = () => (roomy.matches ? reader.side : chat.detailsOver);

export function flipSide() {
  if (roomy.matches) reader.side = !reader.side;
  else chat.detailsOver = !chat.detailsOver;
  saveReader();
}

// ———— Members, as messages name them ————

const sessionOf = (id) => id.slice(id.indexOf("/") + 1);
export const machineOf = (id) => id.slice(0, id.indexOf("/"));

// known is the agent as its machine reports it now, if it still does.
export const known = (id) => state.agents.find((agent) => agent.id === id);

// nameOf is what a member is called: a hire's name, an agent's session's now, or the one it had when it spoke.
export function nameOf(agent) {
  if (hireOf(agent.id)) return hireOf(agent.id);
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
export const isAgent = (member) => member.id.includes("/");
// canAnswer is whether a member takes messages: a machine, a mod or an app only sends them.
export const canAnswer = (member) => isAgent(member) || member.kind === "person";
const NO_AGENT = { person: "A person", machine: "A machine" };
const chatKind = (agent) => (hireOf(agent.id) ? "Hire" : isCloud(agent) ? cloudNames[agent.kind] || "Cloud agent" : KINDS[agent.kind] || "Agent");
export const whatIs = (member) => (!isAgent(member) ? NO_AGENT[member.kind] || "A program" : hireOf(member.id) ? "A hire" : isCloud(member) ? chatKind(member) : chatKind(member) + " on " + machineOf(member.id));
export const kindAndID = (member) => (isAgent(member) ? chatKind(member) + " · " + member.id : member.name);

// memberPicture is a person's photo, or an agent's picture: its machine, with what the agent is in a badge at the lower right.
// It is named as one image. No mark on it shows what the agent is doing; where nothing beside it says so
// either, saysStatus adds that to its name.
export function memberPicture(agent, saysStatus) {
  if (!isAgent(agent)) return el("span", { class: "ava", role: "img", "aria-label": whatIs(agent) }, agent.kind === "person"
    ? personAvatar(state.people.find((p) => p.id === agent.id) || agent, "ava-person")
    : el("span", { class: "ava-face" }, icon(agent.kind === "machine" ? "monitor" : "terminal")));
  const hire = roster?.agents.find((h) => h.agent === agent.id);
  if (hire) return hirePicture(hire);
  const doing = doingNow(agent.id), busy = saysStatus && (doing === "working" || doing === "blocked");
  const machine = state.machines.find((m) => m.name === machineOf(agent.id)) || {};
  return el("span", { class: "ava", role: "img", "aria-label": whatIs(agent) + (busy ? ", " + doing : ""), title: kindAndID(agent) },
    el("span", { class: "ava-face" }, isCloud(agent) ? icon("bot") : machineAvatar(machine, "ava-photo")),
    el("span", { class: "ava-kind" }, kindMark(agent.kind)));
}

// Only a change to this member's picture needs to replace its row.
export function face(member) {
  if (!isAgent(member)) return state.people?.find((p) => p.id === member.id)?.photo;
  const hire = roster?.agents.find((h) => h.agent === member.id);
  if (hire) return ["hire", hirePhoto(hire), hire.name];
  const machine = state.machines.find((m) => m.name === machineOf(member.id));
  return [machine?.photo, machine?.photo_source];
}

// kept says how long messages are, for the end of a sentence.
export const kept = () => (state.message_days ? "kept for " + plural(state.message_days, "day") : "");

export function chatFail(text) {
  $("chat-error").textContent = text;
  show("chat-error", true);
}
