// Writing a message: a new one to any member, and an answer in a conversation of the person's own.

import { $, el, show } from "../../shared/dom.js";
import { showAgent } from "../agents/agents.js";
import { api } from "../api.js";
import { explicitSlot, plans, savedPlan, signedIn } from "../hires/catalog.js";
import { freshCredentials, roster } from "../hires/store.js";
import { messageRow } from "./bubbles.js";
import { composer } from "./composer.js";
import { closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { dropdown } from "../components/select.js";
import { members } from "../members.js";
import { inOrg, me } from "../session.js";
import { canAnswer, chat, chatHref, conversation, otherThanMe, plainName, readChat, sent } from "./chat.js";
import { jump } from "./conversation.js";
import { toBottom } from "./thread.js";
import { enqueue } from "./outbox.js";

async function send(message) {
  const hire = roster?.agents.find((h) => h.agent === message.to);
  if (hire?.sender_plan && !message.plan) {
    await freshCredentials();
    const plan = plans().find(signedIn);
    if (!plan) throw new Error("Connect a personal subscription under Credentials first.");
    const saved = savedPlan(plan.id), model = plan.models[0];
    if (!confirm("Use your " + plan.name + " subscription with " + model.name + " for this message to " + hire.name + " and its retries?"))
      throw new Error("Message not sent. Subscription use was cancelled.");
    message.plan = { agent: hire.agent, provider: plan.kind || plan.id, credential: explicitSlot(saved), at: saved?.at, model: model.id };
  }
  const { results } = await api("POST", inOrg("messages"), message);
  sent.send();
  return results;
}

// newMessage asks what to write to one of the members, to when it is known.
export function newMessage(to = "") {
  const existing = to && chat.conversations?.find((c) => otherThanMe(c)?.id === to);
  if (existing) {
    location.hash = chatHref(existing.id);
    requestAnimationFrame(() => $("chat-reply-text")?.focus());
    return;
  }
  const everyone = members().filter(({ id, offline }) => id !== me.user.id && (!offline || id === to));
  const pick = el("select", { "aria-label": "To" }, el("option", { value: "", hidden: "" }, "Name"), everyone.map(({ id, name }) => el("option", { value: id }, name)));
  pick.value = to;
  const pending = el("div", { class: "new-outgoing" });
  const rows = new Map();
  function update(m) {
    if (!dialogOpen() || !form.isConnected) return;
    rows.set(m.id, m);
    pending.replaceChildren(...Array.from(rows.values(), (m) =>
      messageRow({ m, side: "right", others: [] }, "", false)));
    pending.scrollTop = pending.scrollHeight;
    if (m.accepted && [...rows.values()].every((row) => row.accepted)) openSent(m);
  }
  async function openSent(m) {
    const kept = await readChat("messages/" + m.accepted).catch(() => null);
    // A second draft may already be underway when the first POST returns.
    if (!kept || !dialogOpen() || !form.isConnected || form.querySelector("textarea").value ||
        form.querySelector(".draft-files button") || [...rows.values()].some((row) => !row.accepted)) return;
    closeDialog();
    location.hash = chatHref(kept.conv);
  }
  const form = composer("Write a message", async (body, to) => {
    const results = await send({ to, ...body });
    if (dialogOpen() && form.isConnected) await showSent(results, everyone);
  }, {
    recipient: pick,
    enqueue(text, files, id, encode) {
      const member = everyone.find((one) => one.id === id);
      // Groups have per-member results. Coding sessions open their own trace.
      if (!member || member.group || (id.includes("/") && !member.hire)) return false;
      pick.parentNode.inert = true;
      enqueue(send, { id, name: member.name, kind: member.hire ? "pi" : "person" }, text, files, encode, update);
      return true;
    },
  });
  openDialog("New Message", "", el("div", { class: "form" },
    el("div", { class: "field left" }, el("span", {}, "To"),
      dropdown(pick, "", { search: true, lead: (option) => everyone.find(({ id }) => id === option.value)?.picture() })), pending, form));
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
  const id = opened.id;
  if (!drafts.has(id)) {
    const form = composer("Message " + plainName(other), null, {
      reply: true,
      enqueue(text, files, _, encode) {
        enqueue(send, other, text, files, encode);
        if (chat.hasNewer) jump();
        else toBottom(false);
        return true;
      },
    });
    drafts.set(id, form);
  }
  const form = drafts.get(id);
  if (!form.isConnected) $("chat-reply").replaceChildren(form);
}

for (const id of ["chat-new", "chat-new-first"]) $(id).addEventListener("click", () => newMessage());
