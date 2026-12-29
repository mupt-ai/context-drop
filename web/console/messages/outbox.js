// Optimistic rows never participate in history cursors, paging, or marking messages read.
import { me } from "../session.js";
import { isMine, otherThanMe, threadChanged } from "./chat.js";

const outgoing = new Map();
const key = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, "0")).join("");

export function enqueue(send, to, text, files, encode, changed = () => {}) {
  const id = key();
  const previous = [...outgoing.values()].findLast((m) => m.to.id === to.id && !m.error && !m.accepted);
  const body = { to: to.id, text, client_id: id, after: previous?.client_id };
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
    delete row.error;
    delete row.retry;
    draw();
    try {
      if (files.length && !body.files) body.files = await encode();
      const [result] = await send(body);
      row.accepted = result.message;
      row.receipt = result.delivered || to.kind === "person" ? "waiting" : "sending";
      if (!result.message) outgoing.delete(id);
    } catch (e) {
      row.error = { code: e.code, message: e.message };
      row.retry = dispatch;
    }
    draw();
  }
  dispatch();
}

// A refresh can see the persisted message before the POST returns. Match by
// sender and key, including repeated identical text and attachment-only sends.
export function withOutbox(messages, conversation) {
  const other = conversation && otherThanMe(conversation);
  if (!other || !outgoing.size) return messages;
  const rows = messages.map((m) => {
    const row = outgoing.get(m.client_id);
    if (!row || !isMine(m.from) || m.to.id !== row.to.id) return m;
    if (m.error) return row;
    outgoing.delete(m.client_id);
    return m;
  });
  const have = new Set(rows.filter((m) => isMine(m.from)).map((m) => m.client_id));
  return rows.concat([...outgoing.values()].filter((m) => m.to.id === other.id && !have.has(m.client_id)));
}
