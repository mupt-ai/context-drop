import { el, icon } from "../shared/dom.js";
import { prose, snippet, unmarked } from "./messages/markdown.js";

const span = (cls, ...children) => el("span", { class: cls }, children);
const div = (cls, ...children) => el("div", { class: cls }, children);
const note = text => el("p", { class: "chat-note" }, text);
const chip = (action, text) => el("button", { type: "button", class: "msg-chip", ...action }, text);
const button = (glyph, label, action) => el("button", {
  type: "button", class: "icon-btn", title: label, "aria-label": label, ...action,
}, icon(glyph));
const fileSize = size => size < 1024 ? size + " B" : Math.ceil(size / 1024) + " KiB";
async function upload(file) {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let binary = "";
  for (let i = 0; i < bytes.length; i += 8192) binary += String.fromCharCode(...bytes.subarray(i, i + 8192));
  return { name: file.name, data: btoa(binary) };
}
const day = date => date.toLocaleDateString([], { month: "short", day: "numeric", year: "numeric" });
const time = (iso, brief = false) => {
  if (!iso) return null;
  const date = new Date(iso);
  return el("time", { datetime: iso, title: date.toLocaleString() },
    brief && day(date) !== day(new Date()) ? day(date) : date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }));
};

// The native mailbox is private to the caller. Agent Messages is a filtered
// view, not an organization-wide transcript. Hire turns have separate ACLs.
export async function mount(ctx) {
  const { root, page, session, signal, has, invoke } = ctx;
  const agents = page === "messages";
  const me = session.credential.identity_id;
  const prefix = agents ? "agent-chat-" : "chat-";
  const get = id => root.querySelector("#" + prefix + id);
  const original = Array.from(root.childNodes, n => n.cloneNode(true));
  const contacts = new Map(), mail = new Map(), hires = new Map(), drafts = new Map();
  const peer = m => m.from === me ? m.to : m.from;
  const unread = m => m.to === me && !m.read_at;
  const isAgent = id => id.startsWith("agent:");
  const name = id => id === me ? "You" : contacts.get(id)?.name || id;
  const report = err => { if (!signal.aborted) ctx.error(err); };
  const on = (node, type, fn) => node.addEventListener(type, event => {
    try { Promise.resolve(fn(event)).catch(report); } catch (err) { report(err); }
  }, { signal });
  let current = "", picking = false, timer, polling = false, reading = false;
  let visible = [], turns = [], generation = 0;
  signal.addEventListener("abort", () => {
    clearInterval(timer);
    root.classList.remove("reading", "none", "list-closed", "with-side");
    root.replaceChildren(...original);
  }, { once: true });

  async function pages(method, size, input = {}, cursor = "id") {
    const rows = [];
    let after = input.after;
    while (!signal.aborted) {
      const part = await invoke(method, { ...input, after });
      if (!part?.length) break;
      rows.push(...part);
      if (part.length < size) break;
      const next = part.at(-1)[cursor];
      if (!next || next === after) throw new Error("Could not advance conversation history.");
      after = next;
    }
    return rows;
  }

  async function directory(method, size, input) {
    if (!has(method)) return;
    for (const item of await pages(method, size, input)) {
      if (method === "hires.list") {
        const key = "hire:" + item.id;
        hires.set(key, item);
        contacts.set(key, item);
      } else contacts.set(method === "people.list" ? "person:" + item.id : item.id, item);
    }
  }

  // Poll new mail and rotate through one older page per tick. Receipts and
  // reply counts can change anywhere, but reloading the whole mailbox every
  // six seconds would make polling cost proportional to mailbox size.
  let tail, refreshAfter;
  async function fetchMail() {
    const rows = await pages("messages.list", 16, { limit: 16, after: tail });
    const nextTail = rows.length > 16 ? rows.at(-17).id : tail;
    if (tail) {
      const older = await invoke("messages.list", { limit: 16, after: refreshAfter }) || [];
      refreshAfter = older.length < 16 || older.some(m => m.id === tail) ? undefined : older.at(-1).id;
      rows.push(...older);
    }
    tail = nextTail;
    let changed = false;
    for (const m of rows) {
      const old = mail.get(m.id);
      if (old) {
        m.read_at ||= old.read_at;
        m.delivered_at ||= old.delivered_at;
        m.reply_count = Math.max(old.reply_count, m.reply_count);
        if (m.read_at === old.read_at && m.delivered_at === old.delivered_at && m.reply_count === old.reply_count) continue;
      }
      mail.set(m.id, m);
      changed = true;
    }
    return changed;
  }

  await Promise.all([fetchMail(), directory("people.list", 100, { limit: 100 }), directory("agents.list", 100),
    !agents && has("hires.history") && directory("hires.list", 50)]);
  if (signal.aborted) return;

  const scroll = get("scroll"), thread = get("thread"), search = get("search"), sideSearch = get("side-search");
  const toggle = button("down", "Collapse chats", { "aria-expanded": "true" });
  const all = el("a", { href: "#" + page, "data-open": "" }, "Chats");
  get("all-band").replaceChildren(el("h2", {}, all), toggle);
  const canSend = has("messages.send");
  let start = get("new"), first = get("new-first"), reply = get("reply");
  if (agents) {
    start = button("pencil", "New Message", {});
    first = el("button", { class: "btn primary sm", type: "button" }, icon("plus"), "New Message");
    get("none").querySelector(".page-head").append(div("page-actions", first));
    root.querySelector("#messages-sub").textContent = "Your private conversations with agents.";
    const label = search.closest("label");
    const find = div("chat-find");
    label.replaceWith(find);
    label.style.margin = "0";
    label.style.flex = "1";
    find.append(label, start);
    reply = el("div", { hidden: "" });
    reply.style.padding = "0 16px 16px";
    root.querySelector(".chat-main").append(div("chat-foot", reply));
  }
  first.hidden = start.hidden = !canSend;
  get("empty").replaceChildren(el("h2", {}, "No messages yet"), canSend && el("p", {}, "Start a conversation with a new message."));
  const box = el("textarea", { class: "input growing", rows: 1, "aria-label": "Message" });
  const submit = button("send-up", "Send (Enter)", { type: "submit", class: "btn primary" });
  const tray = div("draft-files"), status = el("span", { class: "send-status", role: "status" });
  const attach = button("plus", "Attach files (4 files, 512 KiB total)", {});
  const picker = el("input", { type: "file", multiple: "", hidden: "" });
  const form = el("form", { class: "chat-composer" }, tray, picker, attach, box, status, submit);
  reply.append(form);
  get("jump-text").textContent = "Latest";
  get("day").removeAttribute("aria-hidden");

  function avatar(id) {
    const face = id.startsWith("person:") ? name(id).slice(0, 1).toUpperCase() : icon(id.startsWith("machine:") ? "monitor" : "terminal");
    return el("span", { class: "ava", title: id }, span("ava-face", face));
  }
  const matches = (text, q) => text.toLowerCase().includes(q);
  // Local sends may be visible before earlier incoming mail arrives on poll.
  const history = () => [...mail.values()].filter(m => !agents || isAgent(peer(m)))
    .sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
  function row(id, last, count, q) {
    const profile = contacts.get(id);
    const sub = hires.has(id) ? "Hire · " + profile.state : [id, profile?.email, profile?.state].filter(Boolean).join(" · ");
    const link = el("a", { class: "chat-row " + (agents ? "chat-conversation" : "inbox-row") + (count ? " unread" : ""),
      href: "#" + page, "data-open": id, title: sub, "aria-current": current === id ? "true" : undefined });
    if (agents && last && !picking && !q) {
      const participant = who => span("chat-participant", avatar(who), span("chat-participant-name", name(who)));
      link.append(span("chat-participants", participant(me), participant(id)),
        span("chat-conversation-meta", time(last.created_at, true), !!count && span("unread-dot")));
    } else {
      const preview = last && !picking ? (last.from === me ? "You: " : "") + unmarked(last.body) : sub;
      link.append(avatar(id), span("chat-row-text",
        span("chat-row-top", span("clip inbox-name", name(id)), time(last?.created_at, true)),
        span("chat-row-top", span("clip inbox-preview", preview), !!count && span("unread-count", count))));
    }
    return link;
  }

  function list() {
    const messages = history();
    const chats = new Map(), counts = new Map();
    for (const m of messages) {
      const id = peer(m);
      chats.delete(id);
      chats.set(id, m);
      if (unread(m)) counts.set(id, (counts.get(id) || 0) + 1);
    }
    ctx.count(page, messages.filter(unread).length);
    const empty = !chats.size && !hires.size && !current && !picking;
    root.classList.toggle("none", empty);
    get("none").hidden = !empty;
    all.textContent = picking ? "New Message" : "Chats";
    search.placeholder = picking ? (agents ? "Agent name or ID" : "Name, email or identity") : "Search";
    start.replaceChildren(icon(picking ? "x" : "pencil"));
    start.setAttribute("aria-label", start.title = picking ? "Cancel" : "New Message");
    const q = search.value.trim().toLowerCase(), nodes = [];
    const ids = new Set([...chats.keys()].reverse());
    if (current) ids.add(current);
    for (const id of picking ? contacts.keys() : hires.keys()) if (id !== me) ids.add(id);
    const address = search.value.trim();
    if (picking && /^(person|machine|agent|key):[\w][\w.-]{0,127}$/.test(address)) ids.add(address);
    for (const id of ids) {
      if (agents && !isAgent(id)) continue;
      if (!matches([name(id), id, contacts.get(id)?.email].join(" "), q)) continue;
      nodes.push(row(id, chats.get(id), counts.get(id), q));
    }
    if (q && !picking) {
      const hits = messages.filter(m => matches(unmarked(m.body), q)).reverse();
      if (hits.length) nodes.push(div("chat-label", "Messages"));
      for (const m of hits) nodes.push(el("a", { class: "chat-row hit", href: "#" + page, "data-open": peer(m), "data-hit": m.id },
        avatar(peer(m)), span("chat-row-text", span("chat-row-top", name(peer(m)), time(m.created_at, true)), snippet(unmarked(m.body), q))));
    }
    get("rows").replaceChildren(...(nodes.length ? nodes : [note(q ? "No matches." : "Enter a recipient’s identity to start a chat.")]));
  }

  function side(open) {
    root.classList.toggle("with-side", open);
    get("side").hidden = !open;
    get("details-toggle").setAttribute("aria-expanded", String(open));
    get("details-toggle").setAttribute("aria-label", open ? "Hide Details" : "Show Details");
    if (open) sideSearch.focus();
  }
  function details() {
    const person = contacts.get(current);
    const facts = [["Identity", current], ["Email", person?.email], ["Machine", person?.machine_id],
      ["State", person?.state], ["Owner", person?.owner], ["Messages", String(visible.length)]];
    get("side-agents").replaceChildren(div("side-agent side-agent-summary", avatar(current),
      span("side-agent-text", span("side-agent-name", name(current)))), div("side-part", el("dl", { class: "facts" },
      facts.filter(([, value]) => value).map(([label, value]) => div("fact", el("dt", {}, label), el("dd", {}, value))))));
    const results = get("side-results"), q = sideSearch.value.trim().toLowerCase();
    results.hidden = !q;
    const hits = q ? visible.filter(m => matches(unmarked(m.body), q)).reverse() : [];
    results.replaceChildren(...(hits.length ? hits.map(m => el("a", { class: "side-search-hit", href: "#" + page, "data-hit": m.id },
      span("side-label", name(m.from), " · ", time(m.created_at, true)), snippet(unmarked(m.body), q))) : [note("No matching messages.")]));
  }

  const canReply = m => m && !m.turn && m.to === me && m.depth < 16
    && (m.reply_bounded === false || m.reply_count < m.max_replies) && has("messages.reply");
  function bubble(m, first) {
    const mine = m.from === me, parent = mail.get(m.parent_id);
    const who = current ? span("msg-who", name(m.from)) : el("a", { class: "msg-who", href: "#" + page, "data-open": peer(m), "data-hit": m.id },
      span("clip", name(m.from)), icon("to", "icon between"), span("clip", name(m.to)));
    const content = div("bubble", m.kind === "ask" && div("bubble-tag", icon("help"), "Question"),
      parent && chip({ "data-hit": parent.id }, span("clip", "↩ " + unmarked(parent.body).slice(0, 72))), div("md", prose(m.body)));
    m.attachments?.forEach((file, index) => {
      const action = has("messages.download");
      const attrs = action ? { type: "button", "data-download": m.id, "data-index": index } : {};
      content.append(div("file-card", el(action ? "button" : "div", { class: "file-name", ...attrs },
        el("bdi", {}, file.name), el("small", {}, action && "Download · ", fileSize(file.size)))));
    });
    const foot = [];
    if (canReply(m)) foot.push(chip({ "data-reply": m.id }, "Reply"));
    if (m.status) foot.push(span("msg-state", m.status));
    if (mine && !m.turn) {
      const state = m.read_at ? "Read" : m.delivered_at ? "Delivered" : "Sent";
      foot.push(el("span", { class: "msg-state checks" + (m.read_at ? " read" : ""), title: state },
        icon(m.delivered_at || m.read_at ? "delivered" : "check"), span("sr-only", state)));
    }
    return el("div", { class: "msg " + (mine ? "right" : "left") + (first ? " first" : ""), tabindex: "-1", "data-message": m.id },
      first && div("msg-head", avatar(m.from), who, time(m.created_at)),
      div("bubble-wrap", content, div("msg-tools", button("copy", "Copy Message", { "data-copy": m.body })),
        !first && m.created_at && span("msg-at", time(m.created_at))), !!foot.length && div("msg-foot", foot));
  }

  function nearEnd() { return scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 64; }
  function latest() { scroll.scrollTop = scroll.scrollHeight; get("jump").hidden = true; }
  function jump(id) {
    const node = [...thread.querySelectorAll("[data-message]")].find(n => n.dataset.message === id);
    if (!node) return;
    side(false);
    node.scrollIntoView({ block: "center" });
    node.focus({ preventScroll: true });
    node.classList.add("flash");
  }
  function render(bottom = false) {
    const follow = bottom || nearEnd(), top = scroll.scrollTop;
    list();
    const hire = hires.get(current);
    visible = hire ? turns : history().filter(m => !current || peer(m) === current);
    get("day").hidden = false;
    get("day").replaceChildren(span("chat-day-name", current ? name(current) : "All Messages"));
    get("details-toggle").hidden = !current;
    const nodes = [];
    if (hire) nodes.push(note("Hire history · The owner can read these turns."));
    let prev, date;
    for (const m of visible) {
      const next = m.created_at && day(new Date(m.created_at));
      if (next && date !== next) nodes.push(el("div", { class: "day", role: "separator" }, span("", next)));
      nodes.push(bubble(m, !prev || prev.from !== m.from || prev.to !== m.to || date !== next ||
        Date.parse(m.created_at) - Date.parse(prev.created_at) > 300000));
      prev = m;
      date = next;
    }
    if (!visible.length) nodes.push(note(current ? "No messages yet." : "Choose a conversation."));
    thread.replaceChildren(...nodes);
    details();
    if (follow) latest(); else scroll.scrollTop = top;
    get("jump").hidden = nearEnd();
  }

  function fit() {
    const draft = drafts.get(current);
    if (!draft) return;
    const busy = draft.busy, bytes = new TextEncoder().encode(box.value).length;
    attach.disabled = !!busy;
    box.readOnly = !!busy;
    box.style.height = "auto";
    box.style.height = Math.min(box.scrollHeight, 180) + "px";
    status.textContent = busy ? "Sending…" : bytes > 8192 ? `${bytes} / 8192 bytes` : "";
    submit.disabled = !!busy || !box.value.trim() || bytes > 8192;
  }
  function composer() {
    const hire = hires.get(current);
    if (!drafts.has(current)) drafts.set(current, { text: "" });
    const draft = drafts.get(current);
    reply.hidden = !current || !(hire ? has("hires.send") && hire.state === "active" : canSend || draft.parent);
    box.placeholder = (draft.parent ? "Reply to " : "Message ") + name(current);
    box.value = draft.text;
    attach.hidden = !!hire || !has("messages.download");
    tray.replaceChildren();
    if (draft.parent) tray.append(chip({ "data-cancel": "" }, [span("clip", "↩ " + draft.parent.body.slice(0, 80)), icon("x")]));
    draft.files?.forEach((file, index) => tray.append(chip({ "data-remove": index, title: "Remove " + file.name },
      [span("clip", file.name, " · ", fileSize(file.size)), icon("x")])));
    fit();
  }

  let turnRequest = 0, completed = 0;
  async function loadTurns(initial) {
    const key = current, token = generation, hire = hires.get(key), request = ++turnRequest;
    const after = initial ? 0 : completed;
    const rows = await pages("hires.history", 8, { id: hire.id, after }, "sequence");
    if (signal.aborted || token !== generation || request !== turnRequest) return;
    if (initial) completed = 0;
    for (const t of rows) {
      if (!["completed", "failed"].includes(t.status)) break;
      completed = t.sequence;
    }
    const next = turns.filter(t => t.sequence <= after).concat(rows.flatMap(t => {
      const id = String(t.sequence);
      const turn = { turn: true, sequence: t.sequence };
      const sent = { ...turn, id, from: t.sender, to: key, body: t.text, status: t.status };
      return t.reply ? [sent, { ...turn, id: id + ":reply", from: key, to: t.sender, body: t.reply }] : [sent];
    }));
    if (initial || JSON.stringify(next) !== JSON.stringify(turns)) {
      turns = next;
      render(initial);
    }
  }

  async function markRead() {
    if (reading || !has("messages.read") || !current || hires.has(current)) return;
    reading = true;
    const token = generation;
    try {
      for (const m of visible.filter(m => unread(mail.get(m.id)))) {
        if (signal.aborted || token !== generation || document.hidden || !scroll.clientHeight) break;
        const updated = await invoke("messages.read", { id: m.id });
        if (!signal.aborted) {
          updated.reply_count = Math.max(updated.reply_count, mail.get(m.id).reply_count);
          mail.set(m.id, updated);
          m.read_at = updated.read_at;
        }
      }
    } finally {
      reading = false;
      if (!signal.aborted) list();
    }
  }
  async function open(id, hit, parent) {
    generation++;
    current = id;
    picking = false;
    turns = [];
    completed = 0;
    search.value = sideSearch.value = "";
    side(false);
    root.classList.toggle("reading", !!id);
    if (parent) drafts.set(id, { ...drafts.get(id), text: drafts.get(id)?.text || "", parent });
    composer();
    render(true);
    if (hit) jump(hit);
    if (parent) box.focus();
    if (hires.has(id)) await loadTurns(true);
    else await markRead();
  }
  function pick() {
    picking = !picking;
    search.value = "";
    root.classList.remove("reading");
    if (root.classList.contains("list-closed")) toggle.click();
    list();
    if (picking) search.focus();
  }
  async function send(event) {
    event.preventDefault();
    const id = current, draft = drafts.get(id), hire = hires.get(id);
    if (!id || submit.disabled || draft.busy || reply.hidden) return;
    const body = draft.text;
    draft.busy = true;
    fit();
    try {
      if (hire) await invoke("hires.send", { id: hire.id, text: body });
      else {
        const input = { body };
        if (draft.files?.length) input.attachments = await Promise.all(draft.files.map(upload));
        if (signal.aborted) return;
        const sent = draft.parent ? [await invoke("messages.reply", { id: draft.parent.id, ...input })]
          : await invoke("messages.send", { to: id, ...input });
        for (const m of sent) mail.set(m.id, m);
        if (draft.parent) {
          const parent = mail.get(draft.parent.id);
          parent.reply_count = Math.max(parent.reply_count, draft.parent.reply_count + 1);
        }
      }
      if (signal.aborted) return;
      drafts.delete(id);
      if (current === id) {
        composer();
        box.focus();
        if (hire) await loadTurns(true); else render(true);
      } else list();
    } finally {
      draft.busy = false;
      if (!signal.aborted && current === id) fit();
    }
  }

  let pickingFor;
  on(attach, "click", () => {
    pickingFor = current;
    picker.click();
  });
  on(picker, "change", () => {
    const draft = drafts.get(current), selected = Array.from(picker.files);
    picker.value = "";
    if (current !== pickingFor || draft.busy || attach.hidden) return;
    const files = [...(draft.files || []), ...selected];
    if (files.length > 4 || files.some(f => !f.size) || files.reduce((n, f) => n + f.size, 0) > 512 * 1024) {
      throw new Error("Choose up to 4 nonempty files totaling at most 512 KiB.");
    }
    draft.files = files;
    composer();
    box.focus();
  });
  on(form, "submit", send);
  on(box, "input", () => { drafts.get(current).text = box.value; fit(); });
  on(box, "keydown", e => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); form.requestSubmit(); }
  });
  on(start, "click", pick);
  on(first, "click", pick);
  on(search, "input", list);
  on(sideSearch, "input", details);
  on(get("details-toggle"), "click", () => side(get("side").hidden));
  on(get("jump"), "click", latest);
  on(scroll, "scroll", () => { get("jump").hidden = nearEnd(); });
  on(toggle, "click", () => {
    const closed = root.classList.toggle("list-closed");
    toggle.setAttribute("aria-expanded", String(!closed));
    toggle.setAttribute("aria-label", toggle.title = closed ? "Expand chats" : "Collapse chats");
  });
  on(root, "click", async event => {
    const target = event.target.closest("button,a");
    if (!target) return;
    const data = target.dataset;
    if (target.matches(".chat-back,[data-open],[data-hit]")) {
      event.preventDefault();
      if (data.open !== undefined || target.matches(".chat-back")) return open(data.open || "", data.hit);
      jump(data.hit);
    } else if (data.reply) {
      const m = mail.get(data.reply);
      if (canReply(m) && !drafts.get(peer(m))?.busy) return open(peer(m), m.id, m);
    } else if (data.cancel !== undefined && !drafts.get(current).busy) {
      delete drafts.get(current).parent;
      composer();
      box.focus();
    } else if (data.remove !== undefined && !drafts.get(current).busy) {
      drafts.get(current).files.splice(Number(data.remove), 1);
      composer();
      box.focus();
    } else if (data.download) {
      target.disabled = true;
      try {
        const file = await invoke("messages.download", { id: data.download, index: Number(data.index) });
        if (signal.aborted) return;
        const bytes = Uint8Array.from(atob(file.data), c => c.charCodeAt(0));
        const href = URL.createObjectURL(new Blob([bytes], { type: "application/octet-stream" }));
        setTimeout(() => URL.revokeObjectURL(href), 30000);
        el("a", { href, download: file.name }).click();
      } finally { target.disabled = false; }
    } else if (data.copy !== undefined) {
      await navigator.clipboard.writeText(data.copy);
      if (!signal.aborted) target.replaceChildren(icon("check"));
    }
  });
  on(document, "keydown", e => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || root.hidden || document.querySelector("dialog[open]")) return;
    if (e.key === "Escape") {
      if (!get("side").hidden) side(false);
      else if (picking) pick();
      else if (search.value) { search.value = ""; list(); }
      else if (current) return open("");
    } else if (e.key === "/" && !e.target.closest("input,textarea,[contenteditable]")) {
      e.preventDefault();
      if (root.classList.contains("list-closed")) toggle.click();
      root.classList.remove("reading");
      search.focus();
    }
  });

  composer();
  render(true);
  async function poll() {
    if (polling || document.hidden || signal.aborted) return;
    polling = true;
    try {
      const changed = await fetchMail();
      if (signal.aborted) return;
      if (changed) render();
      if (hires.has(current)) await loadTurns(false);
      else if (current && visible.some(m => unread(mail.get(m.id)))) await markRead();
    } finally { polling = false; }
  }
  timer = setInterval(() => poll().catch(report), 6000);
  on(document, "visibilitychange", poll);
}
