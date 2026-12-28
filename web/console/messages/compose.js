// Writing a message: a new one to any member, and an answer in a conversation of the person's own.

import { $, el, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, errorBox, field, showError, submitButton, working } from "../components/controls.js";
import { cancelButton, closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { dropdown } from "../components/select.js";
import { members } from "../members.js";
import { inOrg, me } from "../session.js";
import { canAnswer, chatFail, chatHref, conversation, otherThanMe, plainName, readChat, sent } from "./chat.js";
import { jump } from "./conversation.js";

async function send(message) {
  const { results } = await api("POST", inOrg("messages"), message);
  sent.send();
  return results;
}

// newMessage asks what to write to one of the members, to when it is known.
export function newMessage(to = "") {
  const everyone = members().filter(({ id, offline }) => id !== me.user.id && (!offline || id === to));
  const pick = el("select", { "aria-label": "To" }, el("option", { value: "", hidden: "" }, "Name"), everyone.map(({ id, name }) => el("option", { value: id }, name)));
  pick.value = to;
  const text = el("textarea", { class: "input style-input", rows: "5", required: "", "aria-label": "Message" });
  const go = submitButton("primary", "Send"), error = errorBox();
  openDialog("New Message", "", el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    if (!pick.value) return showError(error, "Choose who it is for");
    working(go, async () => {
      try {
        const results = await send({ to: pick.value, text: text.value });
        if (dialogOpen() && text.isConnected) await showSent(results, everyone); // else they went on to something else
      } catch (err) {
        showError(error, err.message);
      }
    });
  } },
    el("div", { class: "field left" }, el("span", {}, "To"),
      dropdown(pick, "", { search: true, lead: (option) => everyone.find(({ id }) => id === option.value)?.picture() })),
    field("Message", text), error, actions(cancelButton(), go)));
  if (to) text.focus();
}

// showSent says how it went for each member of a group, or opens the conversation with one.
async function showSent(results, everyone) {
  if (results.length > 1) return openDialog("Sent to " + results.length + " Members", "", el("div", { class: "batch" }, results.map(({ id, error, reason }) => {
    const member = everyone.find((one) => one.id === id);
    return el("div", { class: "batch-row" }, member?.picture(), el("span", { class: "who-text" }, member?.name || id),
      el("span", { class: "msg-state" + (error ? " bad" : reason ? " warn" : "") }, error?.message || reason || "Delivered"));
  })));
  closeDialog();
  // A server that keeps no messages to agents has no conversation to open.
  const kept = results[0].message && await readChat("messages/" + results[0].message).catch(() => null);
  if (kept) location.hash = chatHref(kept.conv);
}

// ———— Answering ————

const box = $("chat-reply-text"), go = $("chat-reply-send"), error = $("chat-reply-error");
const drafts = new Map(); // conversation ID → what is typed there and not sent
let shownFor = "", sending = false;

// drawReply shows the box under a conversation the person is in, with what they had typed there.
export function drawReply() {
  const opened = conversation(), other = opened && otherThanMe(opened);
  const open = !!other && canAnswer(other);
  show("chat-reply", open);
  if (!open || shownFor === opened.id) return;
  if (shownFor) drafts.set(shownFor, box.value);
  shownFor = opened.id;
  box.value = drafts.get(shownFor) || "";
  box.placeholder = "Message " + plainName(other);
  error.hidden = true;
  fit();
}

function fit() {
  box.style.height = "auto";
  box.style.height = Math.min(box.scrollHeight + 2, 200) + "px";
  box.readOnly = sending;
  go.disabled = sending || !box.value.trim();
}

async function reply() {
  if (go.disabled) return;
  const conv = shownFor, here = () => conv === shownFor;
  error.hidden = true;
  sending = true;
  fit();
  try {
    await send({ to: otherThanMe(conversation()).id, text: box.value });
    if (!here()) return drafts.delete(conv);
    box.value = "";
    jump();
  } catch (e) {
    if (here()) showError(error, e.message);
    else chatFail("Your message was not sent: " + e.message);
  } finally {
    sending = false;
    fit();
  }
}

box.addEventListener("input", fit);
box.addEventListener("keydown", (e) => {
  if (e.key !== "Enter" || e.shiftKey || e.isComposing) return;
  e.preventDefault();
  reply();
});
$("chat-reply").addEventListener("submit", (e) => {
  e.preventDefault();
  reply();
});
for (const id of ["chat-new", "chat-new-first"]) $(id).addEventListener("click", () => newMessage());
