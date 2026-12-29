// The conversations on the left of the Messages page, and the search over them.

import { $, el, icon, sync } from "../../shared/dom.js";
import { KINDS } from "../components/agent-mark.js";
import { updateBadge } from "./badge.js";
import { agentLabel, ALL, chat, chatHref, doingNow, face, isMine, kindAndID, listChanged, listed, memberPicture, nameOf, otherThanMe, plainName, readChat, threadChanged } from "./chat.js";
import { snippet, unmarked } from "./markdown.js";
import { isoTime, listTime } from "./time.js";

const rows = new Map(); // each row drawn, by key, kept while it says the same thing

let hits = []; // messages the search found
let searching = false; // or it is still looking
let marked = -1; // the result the arrows are on, from the search box
let timer = 0;
let searches = 0; // only the latest search is shown

// row makes a link in the list, or keeps the one it has while sig, what it was drawn from, is the same.
function row(key, href, current, sig, build) {
  let node = rows.get(key);
  if (!node || node.sig !== sig) {
    node = Object.assign(build(), { sig, key });
    node.setAttribute("href", href);
    rows.set(key, node);
  }
  if (current) node.setAttribute("aria-current", "true");
  else node.removeAttribute("aria-current");
  return node;
}

listChanged.on(() => {
  drawList();
  drawBadge();
});

const heading = (text) => rows.get(text) || rows.set(text, Object.assign(el("div", { class: "chat-label" }, text), { key: text })).get(text);

export function drawList() {
  if (!chat.onScreen || !chat.conversations) return;
  const typed = chat.query.trim(), query = typed.toLowerCase();
  const found = chat.conversations.filter((c) => [c.a, c.b].some((agent) => !isMine(agent) && (nameOf(agent) + " " + agent.id + " " + (KINDS[agent.kind] || "")).toLowerCase().includes(query)));
  // All Messages sits in its own band at the top of the list, in line with the sidebar's logo, and
  // stays there while a search narrows the rows under it.
  const band = chat.conversations.length > 1 ? [allRow()] : [];
  const nodes = [
    ...found.filter(otherThanMe).map(conversationRow),
    searching ? heading("Searching…") : hits.length && heading("Messages"),
    ...hits.map((m) => hitRow(m, query)),
  ].filter(Boolean);
  if (!nodes.length && query) nodes.push(el("p", { class: "chat-note" }, "Nothing matches “" + typed + "”."));
  sync($("chat-all-band"), band);
  sync($("chat-rows"), nodes);
  const used = new Set([...band, ...nodes].map((node) => node.key));
  for (const key of rows.keys()) if (!used.has(key)) rows.delete(key);
}

const allRow = () => row(ALL, chatHref(ALL), chat.openID === ALL, "", () =>
  el("a", { class: "chat-row chat-all" },
    el("span", { class: "ava", "aria-hidden": "true" }, el("span", { class: "ava-face" }, icon("between"))),
    el("span", { class: "chat-row-text" },
      el("span", { class: "names" }, el("span", { class: "clip" }, "All Messages")),
      el("span", { class: "chat-all-sub clip" }, "Every conversation, as it happens"))));

// The web conversation already includes its latest visible message. File-only
// sends carry the first filename as their text.
function preview(message) {
  const { text = "", files = [] } = message;
  const caption = unmarked(text).replace(/\s+/g, " ").trim();
  const prefix = isMine(message.from) ? "You: " : "";
  if (files.length && (!caption || text === files[0].name)) {
    return prefix + (files.length === 1 ? "Attachment · " + files[0].name : files.length + " attachments");
  }
  return caption ? prefix + caption : "No messages yet";
}

function conversationRow(c) {
  const unread = c.id === chat.openID ? 0 : c.unread, other = otherThanMe(c);
  const time = listTime(c.last.at), name = plainName(other);
  const sig = JSON.stringify([c, unread, doingNow(other.id), name, time, face(other)]);
  return row(c.id, chatHref(c.id), chat.openID === c.id, sig, () =>
    el("a", { class: "chat-row inbox-row" + (unread ? " unread" : ""), title: kindAndID(other) },
      memberPicture(other, true),
      el("span", { class: "chat-row-text" },
        el("span", { class: "chat-row-top" },
          el("span", { class: "clip inbox-name" }, name),
          el("time", { datetime: isoTime(c.last.at) }, time)),
        el("span", { class: "chat-row-top" },
          el("span", { class: "clip inbox-preview", dir: "auto" }, preview(c.last)),
          unread > 0 && el("span", { class: "unread-count", "aria-label": unread + " unread" }, unread)))));
}

const hitRow = (m, query) => row("hit:" + m.id, chatHref(m.conv, m.id), chat.target === m.id, JSON.stringify([m, query]), () =>
  el("a", { class: "chat-row hit" },
    el("span", { class: "chat-row-text" },
      el("span", { class: "chat-row-top" },
        el("span", { class: "names" }, agentLabel(m.from), icon("to", "icon between"), agentLabel(m.to)),
        el("time", { datetime: isoTime(m.at) }, listTime(m.at))),
      snippet(unmarked(m.text).replace(/\s*\|[\s|:-]*/g, " "), query))));

// The count beside the page's name is the messages to the person they have yet to read. The tab says so too, for
// one who is looking at something else.
export function drawBadge() {
  const reading = chat.onScreen && !document.hidden && listed(chat.openID);
  const n = chat.inbox - (reading ? reading.unread : 0);
  updateBadge($("n-inbox"), n);
}

// ———— Searching ————

export function search() {
  marked = -1;
  chat.query = $("chat-search").value;
  const query = chat.query.trim(), mine = ++searches;
  hits = [];
  searching = query.length >= 2;
  drawList();
  threadChanged.send();
  clearTimeout(timer);
  if (!searching) return;
  timer = setTimeout(async () => {
    const { messages } = await readChat("messages/search", { q: query }).catch(() => ({ messages: [] }));
    if (mine !== searches) return;
    hits = messages;
    searching = false;
    drawList();
  }, 220);
}

const drawnRows = () => [...document.querySelectorAll("#chat-all-band .chat-row, #chat-rows .chat-row")];
const clamp = (i, list) => list[Math.max(0, Math.min(list.length - 1, i))];

// markResult moves a mark down the results from the search box, and openResult opens the marked one.
export function markResult(by) {
  const all = drawnRows(), node = clamp(marked + by, all);
  marked = all.indexOf(node);
  for (const each of all) each.classList.toggle("marked", each === node);
  node?.scrollIntoView({ block: "nearest" });
}

export const openResult = () => clamp(marked, drawnRows())?.click();

// openNext goes to the conversation after or before the open one.
export function openNext(by) {
  const all = drawnRows(), node = clamp(all.findIndex((each) => each.hasAttribute("aria-current")) + by, all);
  if (!node || node.getAttribute("href") === location.hash) return;
  location.hash = node.getAttribute("href");
  node.scrollIntoView({ block: "nearest" });
}
