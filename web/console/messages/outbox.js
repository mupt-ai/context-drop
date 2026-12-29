// Optimistic rows never participate in history cursors, paging, or marking messages read.
import { api } from "../api.js";
import { explicitSlot, plans, savedPlan, signedIn } from "../hires/catalog.js";
import { freshCredentials, roster } from "../hires/store.js";
import { inOrg, me } from "../session.js";
import { chat, chatFail, isMine, otherThanMe, readChat, sent, threadChanged } from "./chat.js";

export async function send(message) {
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

const outgoing = new Map();
const key = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, "0")).join("");

export function enqueue(to, text, files, encode, changed = () => {}, id = key()) {
  const body = { to: to.id, text, client_id: id };
  const row = {
    id, client_id: id, local: true, kind: "send", at: Date.now(), to,
    from: { id: me.user.id, name: me.user.name, kind: "person" },
    text: text.trim() ? text : files[0].name, files: files.map(({ name }) => ({ name })),
  };
  outgoing.set(id, row);
  function draw() {
    threadChanged.send();
    changed(row);
  }
  async function dispatch() {
    // Rebuild the dependency on each attempt. A rejected draft has no
    // admission to wait for, and a retry must never depend on its successor.
    // A reload can leave a persisted handoff with no local POST. Its key
    // still orders the next request until admission is confirmed.
    body.after = chat.messages.findLast((m) => m.client_id && m.client_id !== id &&
      m.to.id === to.id && isMine(m.from) && m.receipt === "sending" && !outgoing.has(m.client_id))?.client_id;
    for (const earlier of outgoing.values()) {
      if (earlier === row) break;
      if (earlier.to.id === to.id && !earlier.accepted && (!earlier.error || earlier.handoff)) body.after = earlier.client_id;
    }
    delete row.handoff;
    delete row.error;
    delete row.retry;
    draw();
    try {
      if (files.length && !body.files) body.files = await encode();
      const [result] = await send(body);
      row.serverID = result.message;
      row.accepted = true;
      row.receipt = result.delivered && result.message && to.kind !== "person" ? "waiting" : "";
      if (!result.message) outgoing.delete(id);
    } catch (e) {
      if (e.status) delete row.handoff;
      if (e.code === "forbidden") delete body.plan;
      row.error = { code: e.code, message: e.message };
      if (e.code !== "timeout") row.retry = dispatch;
    }
    draw();
  }
  dispatch();
}

// A refresh can see the persisted message before the POST returns. Match by
// sender and key, including repeated identical text and attachment-only sends.
export function withOutbox(messages, conversation) {
  const other = conversation && otherThanMe(conversation);
  if (!other) return messages;
  // A refused attempt and its successful retry may both be retained. Show
  // the latest state once, without collapsing distinct identical messages.
  const latest = new Map();
  for (const m of messages) if (m.client_id && isMine(m.from)) latest.set(m.client_id, m);
  const rows = [];
  for (const m of messages) {
    if (!m.client_id || !isMine(m.from)) {
      rows.push(m);
      continue;
    }
    if (latest.get(m.client_id) !== m) continue;
    const local = outgoing.get(m.client_id);
    // The server stores the address before handing off to the queue.
    // Render the stored row but retain its ordering dependency during handoff.
    if (local && (m.receipt === "sending" || m.error)) {
      local.handoff = m.receipt === "sending";
      rows.push(local.handoff ? m : local);
    } else {
      outgoing.delete(m.client_id);
      rows.push(m.error && m.error.code !== "timeout" ? { ...m, retry: () => retrySaved(m) } : m);
    }
  }
  for (const row of outgoing.values()) {
    if (row.to.id === other.id && !latest.has(row.id)) rows.push(row);
  }
  return rows;
}

// Recover a failed, persisted send after a reload. Only fetch the sender's
// files on demand and confirm any sender-paid plan again.
async function retrySaved(m) {
  if (outgoing.has(m.client_id)) return;
  const files = m.files || [];
  const encode = () => readChat("messages/files/" + m.id);
  try {
    const full = m.cut ? await readChat("messages/" + m.id) : m;
    if (!outgoing.has(m.client_id)) enqueue(m.to, full.text, files, encode, undefined, m.client_id);
  } catch (e) {
    chatFail("Couldn’t load the full message. " + e.message);
  }
}
