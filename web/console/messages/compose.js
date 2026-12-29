// Writing a message: a new one to any member, and an answer in a conversation of the person's own.

import { $, el, show } from "../../shared/dom.js";
import { showAgent } from "../agents/agents.js";
import { api } from "../api.js";
import { explicitSlot, plans, savedPlan, signedIn } from "../hires/catalog.js";
import { freshCredentials, roster } from "../hires/store.js";
import { composer } from "./composer.js";
import { closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { dropdown } from "../components/select.js";
import { members } from "../members.js";
import { inOrg, me } from "../session.js";
import { canAnswer, chat, chatHref, conversation, otherThanMe, plainName, readChat, sent } from "./chat.js";
import { jump } from "./conversation.js";

async function send(message) {
  const hire = roster?.agents.find((h) => h.agent === message.to);
  if (hire?.sender_plan) {
    await freshCredentials();
    const plan = plans().find(signedIn);
    if (!plan) throw new Error("Connect a personal subscription under Credentials first.");
    const saved = savedPlan(plan.id), model = plan.models[0];
    if (!confirm("Use your " + plan.name + " subscription with " + model.name + " for this message to " + hire.name + " and its retries?"))
      throw new Error("Message not sent. Your draft is here.");
    message.plan = { agent: hire.agent, provider: plan.kind || plan.id, credential: explicitSlot(saved), at: saved?.at, model: model.id };
  }
  const { results } = await api("POST", inOrg("messages"), message);
  sent.send();
  return results;
}

// newMessage asks what to write to one of the members, to when it is known.
export function newMessage(to = "") {
  const hire = to && roster?.agents.find((h) => h.agent === to);
  const existing = to && chat.conversations?.find((c) => otherThanMe(c)?.id === to);
  const conv = existing?.id || (hire?.can_message && hire.dm);
  if (conv) {
    location.hash = chatHref(conv);
    requestAnimationFrame(() => $("chat-reply-text")?.focus());
    return;
  }
  const everyone = members().filter(({ id, offline }) => id !== me.user.id && (!offline || id === to));
  const pick = el("select", { "aria-label": "To" }, el("option", { value: "", hidden: "" }, "Name"), everyone.map(({ id, name }) => el("option", { value: id }, name)));
  pick.value = to;
  const form = composer("Write a message", async (body, to) => {
    const results = await send({ to, ...body });
    if (dialogOpen() && form.isConnected) await showSent(results, everyone);
  }, { recipient: pick });
  openDialog("New Message", "", el("div", { class: "form" },
    el("div", { class: "field left" }, el("span", {}, "To"),
      dropdown(pick, "", { search: true, lead: (option) => everyone.find(({ id }) => id === option.value)?.picture() })), form));
  if (to) form.querySelector("textarea").focus();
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
  else if (results[0].id.includes("/")) showAgent(results[0].id);
}

// ———— Answering ————

const drafts = new Map();
export function drawReply() {
  const opened = conversation(), other = opened && otherThanMe(opened);
  const open = !!other && canAnswer(other);
  show("chat-reply", open);
  if (!open) { $("chat-reply").replaceChildren(); return; }
  const id = opened.id, key = id + "\n" + other.id, placeholder = "Message " + plainName(other);
  if (!drafts.has(key)) {
    const form = composer(placeholder, async (body) => {
      const current = conversation(), recipient = current?.id === id ? otherThanMe(current) : null;
      await send({ to: recipient?.id || other.id, ...body });
      if (chat.openID === id && chat.onScreen) jump();
    }, { reply: true });
    drafts.set(key, form);
  }
  const form = drafts.get(key);
  const box = form.querySelector("textarea");
  if (box && box.placeholder !== placeholder) {
    box.placeholder = placeholder;
    box.setAttribute("aria-label", placeholder);
  }
  if (!form.isConnected) $("chat-reply").replaceChildren(form);
}

for (const id of ["chat-new", "chat-new-first"]) $(id).addEventListener("click", () => newMessage());
