// How one message, one question's answer, and what became of them are drawn.

import { copyText } from "../../shared/copy.js";
import { el, icon } from "../../shared/dom.js";
import { iconButton } from "../components/controls.js";
import { copyIcon } from "../components/copy-row.js";
import { closeDialog, openDialog } from "../components/dialog.js";
import { clock, joined, plural } from "../format.js";
import { agentLabel, chat, chatFail, chatHref, isAgent, isMine, kindAndID, memberPicture, nameOf, plainName, readChat, threadChanged, whatIs } from "./chat.js";
import { highlight, prose } from "./markdown.js";
import { duration, exactTime, isoTime, minute } from "./time.js";

// speaker labels a run of messages.
const speaker = (agent) => [agentLabel(agent), el("span", { class: "sr-only" }, " (" + whatIs(agent) + ")")];
const sentTime = (t) => el("time", { datetime: isoTime(t), title: exactTime(t) }, clock(t));
const otherMembers = (m) => plural(m.batch_size - 1, "other member");

// messageRow draws one message: under its sender's name when it starts a run, with what became of it.
export function messageRow({ m, side, first, all, others }, query, newest) {
  const ask = m.kind === "ask", sent = [m, ...others], failed = !ask && sent.every((x) => x.error);
  const bubble = el("div", { class: "bubble" },
    ask && el("div", { class: "bubble-tag" }, icon("help"), "Asked of a copy of " + plainName(m.to)),
    messageBody(m, textOf(m), query), (m.files || []).map((file, i) => m.local ? el("span", { class: "file-card" }, icon("file"), file.name) : fileCard(m.id, file, i)));
  const head = first && el("div", { class: "msg-head" },
    !all && !isMine(m.from) && memberPicture(m.from),
    all
      ? el("a", { class: "msg-who", href: chatHref(m.conv, m.id), title: "Open this conversation" }, speaker(m.from), icon("to", "icon between"),
        others.length ? el("span", { class: "clip" }, sent.length + " members") : agentLabel(m.to))
      : el("span", { class: "msg-who", title: kindAndID(m.from) }, speaker(m.from)),
    sentTime(m.at));
  // A message under another from the same member has no heading; its time shows beside it on hover.
  const beside = !first && el("time", { class: "msg-at", datetime: isoTime(m.at), title: exactTime(m.at) }, minute(m.at));
  const foot = [
    others.length ? recipients(sent)
      : m.batch_size > 1 && el("button", { type: "button", class: "msg-chip", onclick: () => batchInfo(m) }, icon("group"), "Also sent to " + otherMembers(m)),
    failed ? failure(m.error, ["timeout", "unconfirmed"].includes(m.error.code) ? "Delivery unconfirmed" : "") : !ask && !all && (isMine(m.from) ? receipt(m) : newest && arrival(m)),
    m.retry && el("button", { type: "button", class: "msg-chip", onclick: m.retry }, "Retry"),
  ].filter(Boolean);
  const slidesIn = chat.arrived.delete(m.id);
  return el("div", { class: "msg " + side + (first ? " first" : "") + (failed ? " failed" : "") + (slidesIn ? " in" : ""), tabindex: "-1" },
    head, el("div", { class: "bubble-wrap" }, bubble, !m.local && messageTools(m, textOf), beside), foot.length > 0 && el("div", { class: "msg-foot" }, foot));
}

// answerRow draws what a question came back with. A copy of the other agent answers, so the answer
// is drawn apart from what that agent said itself.
export function answerRow({ m, side }, query) {
  const text = answerOf(m);
  let inner;
  if (m.pending) inner = el("div", { class: "bubble typing", role: "status" }, dots(), el("span", {}, "A copy of " + plainName(m.to) + " is answering"));
  else if (m.error) inner = failure(m.error, "Not Answered");
  else if (!text) inner = el("span", { class: "msg-state" }, icon("alert"), "No answer came back");
  else inner = el("div", { class: "bubble-wrap" }, el("div", { class: "bubble" }, messageBody(m, text, query)), messageTools(m, answerOf));
  const spent = m.answer_at && !m.error ? m.answer_at - m.at : 0;
  return el("div", { class: "msg answer first " + side, tabindex: "-1" },
    el("div", { class: "msg-head" },
      el("span", { class: "msg-who", title: kindAndID(m.to) }, speaker(m.to)),
      el("span", { class: "msg-role" }, "From Its Transcript"),
      m.answer_at ? sentTime(m.answer_at) : null,
      spent > 1500 ? el("span", { class: "msg-took" }, "in " + duration(spent)) : null),
    inner);
}

export const dots = () => el("span", { class: "dots", "aria-hidden": "true" }, el("i"), el("i"), el("i"));

function receipt(m) {
  if (chat.trace?.agentID === m.to.id) {
    if (m.receipt === "waiting") return el("span", { class: "msg-state", role: "status" }, "Queued");
    if (m.receipt) return arrival(m);
  }
  if (m.local && !m.accepted) return el("span", { class: "msg-state", role: "status" }, "Sending…");
  const read = m.receipt === "read" && m.read_at > 0;
  const accepted = m.receipt === "sending" || m.receipt === "unconfirmed";
  let label = "Delivered";
  if (read) label = "Read at " + exactTime(m.read_at);
  else if (accepted) label = "Accepted by server";
  else if (m.to.kind === "person") label = "Delivered to inbox";
  else if (m.receipt === "waiting") label = "Delivered to recipient queue";
  const warning = m.receipt === "unconfirmed" || m.receipt === "ended" || (m.to.kind === "person" && !m.via && !read && !m.local);
  return [el("span", { class: "msg-state checks" + (read ? " read" : ""), role: "status", title: label },
    icon(accepted ? "check" : "delivered"), el("span", { class: "sr-only" }, label)), warning && arrival(m)];
}

// arrival says what became of a delivered message. Delivered is only handed to the other agent, which
// reads it at its next tool call or when its turn ends; read is when it was in its context. A person has it to
// read here even when nothing told them of it.
function arrival(m) {
  const by = m.via ? " by " + m.via : "", person = m.to.kind === "person";
  if (m.receipt === "unconfirmed") return el("span", { class: "msg-state warn", role: "status" }, "Delivery unconfirmed");
  if (m.receipt === "sending") return el("span", { class: "msg-state", role: "status" }, "Sending…");
  if (person && isMine(m.to)) return null;
  if (m.receipt === "read") {
    const after = m.read_at - m.at;
    return el("span", { class: "msg-state", title: person ? exactTime(m.read_at) : "Delivered" + by + ". In " + plainName(m.to) + "'s context since " + exactTime(m.read_at) },
      icon("eye"), "Read " + clock(m.read_at) + (after >= 60e3 ? ", " + duration(after) + " after it was sent" : ""));
  }
  if (person && !m.via) return el("span", { class: "msg-state warn" }, icon("alert"), "Saved, but " + plainName(m.to) + " was not notified");
  if (m.receipt === "ended") return el("span", { class: "msg-state warn" }, icon("alert"), "Delivered" + by + ", but " + plainName(m.to) + " ended before reading it");
  if (m.receipt === "waiting") {
    return el("span", { class: "msg-state", title: plainName(m.to) + " reads it at its next tool call, or when its turn ends" },
      icon("delivered"), "Delivered" + by + ", not read yet");
  }
  return el("span", { class: "msg-state" }, icon("delivered"), "Delivered" + by);
}

// failure says why a message did not arrive. A machine that takes no messages from the sender
// refused it; anything else went wrong on the way.
function failure(err, what) {
  const refused = err.code === "forbidden";
  return el("span", { class: "msg-state " + (refused ? "warn" : "bad") }, icon("alert"),
    el("span", {}, el("strong", {}, what || (refused ? "Refused" : "Not Delivered")), err.message ? ": " + err.message : ""));
}

// recipients names who one message went to, in the feed of every conversation.
function recipients(group) {
  const failed = group.filter((x) => x.error).length;
  return el("button", { type: "button", class: "msg-chip", onclick: () => batchInfo(group[0]) }, icon("group"),
    "Sent to " + joined(group.slice(0, 3).map((x) => plainName(x.to)).concat(group.length > 3 ? [group.length - 3 + " more"] : []), "and"),
    failed ? el("span", { class: "warn" }, failed + " not delivered") : null);
}

// ———— Text, short until the reader asks for all of it ————

const SHOWN = 12000; // the most of a message a page carries; the server's chatShown
// A long message shows its opening until the reader asks for all of it.
const LONG = { chars: 2400, lines: 36, shown: 1300, shownLines: 18 };
// cutShort reports whether a page carried only the start of this text.
const cutShort = (m, text) => !!m.cut && !chat.wholeTexts.has(m.id) && text.length >= SHOWN;
const isLong = (m, text) => cutShort(m, text) || text.length > LONG.chars || text.split("\n").length > LONG.lines;

function opening(text) {
  const kept = [];
  let n = 0;
  for (const line of text.split("\n")) {
    if (kept.length >= LONG.shownLines || n + line.length > LONG.shown) break;
    kept.push(line);
    n += line.length + 1;
  }
  let out = kept.length ? kept.join("\n") : text.slice(0, LONG.shown);
  // A code block cut in half is closed, so what follows it is not drawn as code.
  if ((out.match(/^\s*(```|~~~)/gm) || []).length % 2) out += "\n```";
  return out;
}

// messageBody draws a message's text or a question's answer, with the way to open a long one.
function messageBody(m, text, q) {
  const long = isLong(m, text);
  const open = chat.expanded.has(m.id);
  const md = el("div", { class: "md" }, prose(long && !open ? opening(text) : text));
  highlight(md, q);
  if (!long) return [md];
  return [md, el("button", { type: "button", class: "bubble-more", "aria-expanded": String(open), onclick: () => {
    if (!open) return openWhole(m.id);
    chat.expanded.delete(m.id);
    threadChanged.send();
  } }, open ? "Show Less" : "Show All")];
}

// readWhole asks for the rest of a message a page cut short, once.
async function readWhole(m) {
  if (!m.cut || chat.wholeTexts.has(m.id)) return;
  const { text, answer = "" } = await readChat("messages/" + m.id);
  chat.wholeTexts.set(m.id, { text, answer });
}

const textOf = (m) => (chat.wholeTexts.get(m.id) || m).text;
const answerOf = (m) => (chat.wholeTexts.get(m.id) || m).answer || "";

export async function openWhole(id) {
  chat.expanded.add(id);
  try {
    await readWhole(chat.messages.find((m) => m.id === id) || {});
  } catch (e) {
    chat.expanded.delete(id);
    return chatFail("Couldn't load the whole message: " + e.message);
  }
  threadChanged.send();
}

// ———— What a reader can do with a message ————

// messageTools copy a message (textIs, its text or its answer), copy a link to it, and say how it was sent.
function messageTools(m, textIs) {
  const bar = el("div", { class: "msg-tools", role: "toolbar", "aria-label": "Message" });
  const copier = (label, name, what) => {
    const { svg, mark } = copyIcon(name);
    const tool = el("button", { type: "button", class: "icon-btn sm", "aria-label": label, title: label, onclick: async () => copyText(await what(), bar.previousSibling, (on) => {
      tool.classList.toggle("copied", on);
      mark(on);
    }) }, svg);
    return tool;
  };
  bar.append(copier("Copy Text", "copy", async () => {
    await readWhole(m).catch(() => {}); // the part on screen is still worth copying
    return textIs(m);
  }), copier("Copy Link", "link", () => location.origin + location.pathname + location.search + chatHref(m.conv, m.id)),
  iconButton("info", "Message Info", () => messageInfo(m), { class: "icon-btn sm", title: "Message Info" }));
  return bar;
}

function messageInfo(m) {
  const row = (name, value) => el("div", { class: "row" }, el("span", { class: "faint" }, name), el("strong", {}, value));
  const member = (it) => el("span", { class: "info-agent" }, nameOf(it) && el("span", {}, nameOf(it)), isAgent(it) && el("span", { class: "id" }, it.id));
  const ask = m.kind === "ask";
  openDialog(ask ? "Question" : "Message", ask
    ? "A copy of the other agent answers a question. The agent itself is not interrupted and never sees the question."
    : isAgent(m.to) ? "It arrives as the agent's next prompt, naming who sent it." : "",
    el("div", { class: "rows info" },
      row("From", member(m.from)),
      row("To", member(m.to)),
      row(ask ? "Asked" : "Sent", exactTime(m.at)),
      ask && m.answer_at && !m.error ? row("Answered", exactTime(m.answer_at)) : null,
      m.error ? row(m.error.code === "forbidden" ? "Refused" : ask ? "Not Answered" : "Not Delivered", m.error.message) : null,
      !m.error && !ask ? row("Delivered By", m.via || "–") : null,
      !m.error && !ask && m.receipt ? row("Read", m.receipt === "read" ? exactTime(m.read_at) : m.receipt === "ended" ? "Never: it ended first" : "Not yet") : null,
      m.batch_size > 1 ? row("Also Sent To", el("button", { type: "button", class: "text-btn", onclick: () => batchInfo(m) }, otherMembers(m))) : null));
}

async function batchInfo(m) {
  let sent;
  try {
    sent = (await readChat("messages/batches/" + m.batch)).messages;
  } catch (e) {
    return chatFail("Couldn't load who it went to: " + e.message);
  }
  openDialog("Sent to " + sent.length + " Members", "",
    el("div", { class: "batch" }, sent.map((x) =>
      el("a", { class: "batch-row", href: chatHref(x.conv, x.id), onclick: closeDialog },
        memberPicture(x.to, true),
        el("span", { class: "who-text" }, el("span", { class: "who-name" }, agentLabel(x.to)), isAgent(x.to) && el("span", { class: "who-sub faint id" }, x.to.id)),
        x.error
          ? el("span", { class: "msg-state " + (x.error.code === "forbidden" ? "warn" : "bad"), title: x.error.message }, icon("alert"), x.error.code === "forbidden" ? "Refused" : "Not Delivered")
          : arrival({ ...x, via: "" })))));
}

const MAX_TEXT_PREVIEW_BYTES = 512 * 1024;

function fileSize(bytes) {
  if (bytes >= 1024 * 1024) return (bytes / (1024 * 1024)).toFixed(1) + " MB";
  return Math.max(1, Math.ceil(bytes / 1024)) + " KB";
}

function decodeBase64(data) {
  const raw = atob(data);
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i);
  return bytes;
}

// Fetch bytes only on demand. Preview small plain text as text and only raster images as images.
function fileCard(id, file, index) {
  const image = ["image/png", "image/jpeg"].includes(file.type);
  const preview = image || (file.type === "text/plain" && file.size <= MAX_TEXT_PREVIEW_BYTES);
  async function open(download) {
    try {
      const files = await readChat("messages/files/" + id);
      const bytes = decodeBase64(files[index].data);
      if (!download && !image) return openDialog(file.name, "", el("pre", { class: "file-preview" }, new TextDecoder().decode(bytes)));
      const url = URL.createObjectURL(new Blob([bytes], { type: download ? "application/octet-stream" : file.type }));
      if (download) {
        el("a", { href: url, download: file.name }).click();
        setTimeout(() => URL.revokeObjectURL(url), 30000);
      } else {
        const release = () => URL.revokeObjectURL(url);
        openDialog(file.name, "", el("img", { class: "file-preview", alt: file.name, src: url, onload: release, onerror: release }));
      }
    } catch (e) {
      chatFail("Couldn’t open " + file.name + ". " + e.message);
    }
  }
  return el("div", { class: "file-card" }, icon(image ? "image" : "file"),
    el(preview ? "button" : "span", { class: "file-name", ...(preview ? { type: "button", onclick: () => open(false) } : {}) },
      file.name, el("small", {}, fileSize(file.size) + (preview ? " · Preview" : ""))),
    el("button", { class: "icon-btn", type: "button", "aria-label": "Download " + file.name, onclick: () => open(true) }, icon("download")));
}
