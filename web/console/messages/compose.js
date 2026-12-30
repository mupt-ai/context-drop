// Writing a message: a new one to any member, and an answer in a conversation of the person's own.

import { $, el, show } from "../../shared/dom.js";
import { showAgent } from "../agents/agents.js";
import { hireOf } from "../agents/roster.js";
import { roster } from "../hires/store.js";
import { messageRow } from "./bubbles.js";
import { composer } from "./composer.js";
import { closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { dropdown } from "../components/select.js";
import { members } from "../members.js";
import { api } from "../api.js";
import { showPermission } from "./permission.js";
import { inOrg, me, state } from "../session.js";
import { canAnswer, canMessageAgent, chat, chatHref, conversation, isAgent, known, otherThanMe, plainName, readChat } from "./chat.js";
import { jump } from "./conversation.js";
import { toBottom } from "./thread.js";
import { enqueue, send } from "./outbox.js";

// newMessage asks what to write to one of the members, to when it is known.
export function newMessage(to = "") {
  const hire = to && roster?.agents.find((h) => h.agent === to);
  const existing = to && chat.conversations?.find((c) => otherThanMe(c)?.id === to);
  const conv = existing?.id || (hire?.can_message && hire.console !== false && hire.dm) || (to && state?.agent_dms?.[to]);
  if (conv) {
    location.hash = chatHref(conv);
    requestAnimationFrame(() => $("chat-reply-text")?.focus());
    return;
  }
  const everyone = members().filter(({ id, offline, hire: isHire }) => {
    if (id === me.user.id) return false;
    if (id === to) return true;
    if (offline) return false;
    if (isHire) {
      const h = roster?.agents.find((x) => x.agent === id);
      return !h || (h.can_message && h.console !== false);
    }
    if (id.includes("/")) return canMessageAgent(known(id));
    return true;
  });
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
    const kept = m.serverID && await readChat("messages/" + m.serverID).catch(() => null);
    // A second draft may already be underway when the first POST returns.
    if ((m.serverID && !kept) || !dialogOpen() || !form.isConnected || form.querySelector("textarea").value ||
        form.querySelector(".draft-files button") || [...rows.values()].some((row) => !row.accepted)) return;
    closeDialog();
    if (kept) location.hash = chatHref(kept.conv);
    else showAgent(m.to.id);
  }
  const form = composer("Write a Message", async (body, to) => {
    const results = await send({ to, ...body });
    if (dialogOpen() && form.isConnected) await showSent(results, everyone);
  }, {
    recipient: pick,
    enqueue(text, files, id, encode) {
      const member = everyone.find((one) => one.id === id);
      // Groups have per-member results.
      if (!member || member.group) return false;
      pick.parentNode.inert = true;
      enqueue({ id, name: member.name, kind: id.includes("/") ? "agent" : "person" }, text, files, encode, update);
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
function replyBlocked(other) {
  if (!other || !canAnswer(other)) return "";
  if (!isAgent(other)) return "";
  if (hireOf(other.id)) {
    const hire = roster?.agents.find((h) => h.agent === other.id);
    if (hire && (hire.console === false || !hire.can_message)) return "Console messaging is turned off for " + hire.name + ".";
    return "";
  }
  const now = known(other.id);
  if (!now || now.status === "offline") return plainName(other) + " has ended. History is preserved here.";
  if (now.role !== "main") return "Subagents are read-only.";
  if (now.status === "blocked" || (chat.trace?.agentID === other.id && (chat.trace.blocked || chat.trace.prompt)))
    return "Messages paused. Answer the prompt in the agent’s terminal.";
  if (chat.trace?.agentID === other.id && chat.trace.unchecked)
    return "Can’t check the agent’s screen. Messages will resume when the screen is readable.";
  if (!canMessageAgent(now)) return "This machine does not accept messages from you.";
  return "";
}

export function drawReply() {
  const opened = conversation(), other = opened && otherThanMe(opened);
  const open = !!other && canAnswer(other);
  show("chat-reply", open);
  if (!open) { $("chat-reply").replaceChildren(); return; }
  if (chat.trace?.agentID === other.id && chat.trace.prompt && chat.trace.asking) {
    return showPermission($("chat-reply"), chat.trace, (body) => api("POST", inOrg("approvals/answer"), body));
  }
  const blocked = replyBlocked(other);
  if (blocked) {
    const note = $("chat-reply").querySelector(".chat-readonly");
    if (!note || note.textContent !== blocked) $("chat-reply").replaceChildren(el("p", { class: "chat-readonly", role: "status" }, blocked));
    return;
  }
  const id = opened.id, key = id + "\n" + other.id, placeholder = "Message " + plainName(other);
  if (!drafts.has(key)) {
    const form = composer(placeholder, null, {
      reply: true,
      enqueue(text, files, _, encode) {
        const current = conversation(), recipient = (current?.id === id && otherThanMe(current)) || other;
        enqueue(recipient, text, files, encode);
        if (chat.hasNewer) jump();
        else toBottom(false);
        return true;
      },
    });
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
