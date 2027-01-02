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
const typedRecipient = id => /^(person|machine|agent|key):[\w][\w.-]{0,127}$/.test(id);
const groupAddress = id => id.startsWith("group:");
const groupLookupError = "Could not load groups. Try New Message again.";
const missingLink = "This link doesn’t match a conversation or message in your mailbox.";
const mailboxPage = () => location.hash.slice(1).split(/[/?]/)[0];
// The shell replaces the screen on Back/Forward. Carry drafts across that
// same-mailbox remount only, keyed by the shell’s authenticated session.
const historyDrafts = new WeakMap();
async function upload(file) {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let binary = "";
  for (let i = 0; i < bytes.length; i += 8192) binary += String.fromCharCode(...bytes.subarray(i, i + 8192));
  return { name: file.name, data: btoa(binary) };
}
const day = date => date.toLocaleDateString([], { month: "short", day: "numeric", year: "numeric" });
function dayName(iso) {
  const date = day(new Date(iso)), yesterday = new Date();
  if (date === day(yesterday)) return "Today";
  yesterday.setDate(yesterday.getDate() - 1);
  return date === day(yesterday) ? "Yesterday" : date;
}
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
  const contacts = new Map(), mail = new Map(), hires = new Map();
  const canSend = has("messages.send"), canGroup = !agents && canSend && has("groups.list");
  let groups = new Map(), groupLoad, groupLookupFailed = false;
  const saved = historyDrafts.get(session);
  const drafts = saved?.page === page ? saved.drafts : new Map();
  historyDrafts.set(session, { page, drafts });
  const peer = m => m.from === me ? m.to : m.from;
  const unread = m => m.to === me && !m.read_at;
  const isAgent = id => id.startsWith("agent:");
  const name = id => id === me ? "You" : groups.get(id) || contacts.get(id)?.name || id;
  const report = err => { if (!signal.aborted) ctx.error(err); };
  const on = (node, type, fn) => node.addEventListener(type, event => {
    try { Promise.resolve(fn(event)).catch(report); } catch (err) { report(err); }
  }, { signal });
  const phone = matchMedia("(max-width: 860px)"), roomy = matchMedia("(min-width: 1320px)");
  const href = (id, hit) => "#" + page + (id ? "/" + encodeURIComponent(id) : "") + (hit ? "/" + encodeURIComponent(hit) : "");
  let current = "", picking = false, timer, polling = false, reading = false, opened = false;
  let docked = true, routeNotice = "";
  let visible = [], turns = [], generation = 0;
  signal.addEventListener("abort", () => {
    clearInterval(timer);
    if (mailboxPage() !== page) historyDrafts.delete(session);
    else for (const [id, draft] of drafts) {
      // A keyed direct send can be retried safely. An unkeyed request may
      // already have committed, so don't restore it as an unsent draft.
      if (draft.busy) drafts.set(id, draft.submittedUnkeyed ? { text: "", interrupted: true } : { ...draft, busy: false });
    }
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

  function loadGroups() {
    if (!canGroup) return;
    groupLoad ??= pages("groups.list", 16).then(rows => {
      if (signal.aborted) return;
      groupLookupFailed = false;
      if (routeNotice === groupLookupError) routeNotice = "";
      const previous = groups.get(current);
      // Native send validates the full roster (max 16) before omitting the sender.
      // Keep only eligible names; copies belong to individual chats, not groups.
      groups = new Map(rows.filter(group => group.members.length > 1 && group.members.length <= 16)
        .map(group => ["group:" + group.id, group.name]));
      if (!picking && previous !== groups.get(current)) {
        composer();
        render();
      }
    }, () => {
      groupLookupFailed = true;
    }).finally(() => {
      groupLoad = undefined;
      if (!signal.aborted && picking) list();
    });
    return groupLoad;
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
  const toggle = button("chevron", "Collapse chats", { "aria-expanded": "true", "aria-controls": prefix + "rows" });
  const all = el("a", { "data-open": "" }, "Chats");
  get("all-band").replaceChildren(el("h2", {}, all), toggle);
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
    root.querySelector(".chat-main").append(div("chat-foot", reply));
  }
  reply.classList.add("chat-reply");
  const interrupted = el("p", { class: "chat-note", role: "status", hidden: "" });
  reply.before(interrupted);
  first.hidden = start.hidden = !canSend;
  get("empty").replaceChildren(el("h3", {}, "No Messages Yet"), canSend && el("p", {}, "Start a conversation with a new message."));
  const box = el("textarea", { class: "input growing", rows: 1, "aria-label": "Message" });
  const submit = button("send-up", "Send (Enter)", { type: "submit", class: "btn primary" });
  const tray = div("draft-files"), status = el("span", { class: "send-status", role: "status" });
  const attach = button("plus", "Attach files (4 files, 512 KiB total)", {});
  const picker = el("input", { type: "file", multiple: "", hidden: "" });
  const form = el("form", { class: "chat-composer" }, tray, picker, attach, box, status, submit);
  reply.append(form);
  get("jump-text").textContent = "Latest";
  const dayLabel = span("chat-day-name"), peerLabel = span("chat-peer-name");
  get("day").replaceChildren(peerLabel, dayLabel);
  get("day").removeAttribute("aria-hidden");
  const detailsToggle = get("details-toggle");

  function avatar(id) {
    const face = id.startsWith("person:") ? name(id).slice(0, 1).toUpperCase() : icon(groupAddress(id) ? "users" : "monitor");
    const kind = contacts.get(id)?.kind;
    const mark = isAgent(id) && span("ava-kind", icon(["claude", "codex", "pi", "opencode"].includes(kind) ? kind : "bot"));
    return el("span", { class: "ava", title: id, "aria-hidden": "true" }, span("ava-face", face), mark);
  }
  const matches = (text, q) => text.toLowerCase().includes(q);
  // Local sends may be visible before earlier incoming mail arrives on poll.
  const history = () => [...mail.values()].filter(m => !agents || isAgent(peer(m)))
    .sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
  function row(id, last, count) {
    const profile = contacts.get(id);
    const sub = groupAddress(id) ? "Group · " + id : hires.has(id) ? "Hire · " + profile.state
      : [id, profile?.email, profile?.state].filter(Boolean).join(" · ");
    const link = el("a", { class: "chat-row " + (agents ? "chat-conversation" : "inbox-row") + (count ? " unread" : ""),
      href: href(id), "data-open": id, title: sub, "aria-current": current === id ? "true" : undefined });
    if (agents && last && !picking) {
      const participant = who => span("chat-participant", avatar(who),
        span("chat-participant-name", who === me ? (session.person?.name || name(who)) : name(who)));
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
    const empty = !chats.size && !hires.size && !current && !picking && !routeNotice;
    root.classList.toggle("none", empty);
    get("none").hidden = !empty;
    all.textContent = picking ? "New Message" : "Chats";
    if (!picking && chats.size > 1) all.href = href("all");
    else all.removeAttribute("href");
    if (all.hasAttribute("href") && location.hash === href("all")) all.setAttribute("aria-current", "true");
    else all.removeAttribute("aria-current");
    search.placeholder = picking ? (agents ? "Agent name or ID" : canGroup ? "Name, group, email or identity" : "Name, email or identity") : "Search";
    start.replaceChildren(icon(picking ? "x" : "pencil"));
    start.setAttribute("aria-label", start.title = picking ? "Cancel" : "New Message");
    const q = search.value.trim().toLowerCase(), nodes = [];
    const ids = new Set([...chats.keys()].reverse());
    if (current && !groupAddress(current)) ids.add(current);
    for (const id of picking ? contacts.keys() : hires.keys()) if (id !== me) ids.add(id);
    if (picking && !groupLoad && !groupLookupFailed) for (const id of groups.keys()) ids.add(id);
    const address = search.value.trim();
    if (picking && typedRecipient(address)) ids.add(address);
    for (const id of ids) {
      if (agents && !isAgent(id)) continue;
      if (!matches([name(id), id, contacts.get(id)?.email].join(" "), q)) continue;
      nodes.push(row(id, chats.get(id), counts.get(id)));
    }
    if (q && !picking) {
      const hits = messages.filter(m => matches(unmarked(m.body), q)).reverse();
      if (hits.length) nodes.push(div("chat-label", "Messages"));
      for (const m of hits) nodes.push(el("a", { class: "chat-row hit", href: href(peer(m), m.id), "data-open": peer(m), "data-hit": m.id },
        avatar(peer(m)), span("chat-row-text", span("chat-row-top", name(peer(m)), time(m.created_at, true)), snippet(unmarked(m.body), q))));
    }
    const rows = get("rows"), focused = rows.contains(document.activeElement) && document.activeElement.getAttribute("href");
    const emptyText = picking && groupLoad ? "Loading groups…" : q ? "No matches."
      : picking ? "Enter a recipient’s identity to start a chat." : "No conversations.";
    const notice = picking ? (!groupLoad && groupLookupFailed && groupLookupError) : routeNotice;
    rows.replaceChildren(...(notice ? [el("p", { class: "chat-note", role: "status" }, notice)] : []),
      ...(nodes.length ? nodes : [note(emptyText)]));
    if (focused) nodes.find(node => node.getAttribute("href") === focused)?.focus({ preventScroll: true });
  }

  function side(open) {
    open = open && !groupAddress(current);
    root.classList.toggle("with-side", open);
    get("side").hidden = !open;
    detailsToggle.setAttribute("aria-expanded", String(open));
    detailsToggle.setAttribute("aria-label", open ? "Hide Details" : "Show Details");
  }
  function searchThread() {
    const results = get("side-results"), q = sideSearch.value.trim().toLowerCase();
    results.hidden = !q;
    const hits = q ? visible.filter(m => matches(unmarked(m.body), q)).reverse() : [];
    results.replaceChildren(...(hits.length ? hits.map(m => el("a", { class: "side-search-hit", href: href(current, m.id), "data-hit": m.id },
      span("side-label", name(m.from), " · ", time(m.created_at, true)), snippet(unmarked(m.body), q))) : [note("No matching messages.")]));
  }
  const facts = entries => el("dl", { class: "facts" }, entries.filter(([, value]) => value)
    .map(([label, value]) => div("fact", el("dt", {}, label), el("dd", {}, value))));
  let shownPeer;
  const summary = div("side-part");
  function details() {
    if (!current) return;
    if (shownPeer !== current) {
      shownPeer = current;
      get("side-agents").replaceChildren(summary, ...[me, current].map(id => {
        const person = contacts.get(id);
        return el("details", { class: "side-agent" }, el("summary", { class: "side-agent-summary" }, avatar(id),
          span("side-agent-text", span("side-agent-name", name(id)), person?.state && span("side-agent-doing", person.state)), icon("chevron")),
        div("side-part", facts([["Identity", id], ["Email", person?.email], ["Machine", person?.machine_id],
          ["State", person?.state], ["Owner", person?.owner]])));
      }));
    }
    summary.replaceChildren(facts([["Messages", String(visible.length)], ["Started", time(visible[0]?.created_at, true)],
      ["Latest", time(visible.at(-1)?.created_at, true)]]));
    searchThread();
  }

  const canReply = m => m && !m.turn && m.to === me && m.depth < 16
    && (m.reply_bounded === false || m.reply_count < m.max_replies) && has("messages.reply");
  function bubble(m, first) {
    const mine = m.from === me, parent = mail.get(m.parent_id);
    const who = current ? span("msg-who", span("clip", name(m.from))) : el("a", { class: "msg-who", href: href(peer(m), m.id), "data-open": peer(m), "data-hit": m.id },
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
      first && div("msg-head", !(agents && current) && avatar(m.from), who, time(m.created_at)),
      div("bubble-wrap", content, div("msg-tools", button("copy", "Copy Message", { "data-copy": m.body })),
        !first && m.created_at && span("msg-at", time(m.created_at))), !!foot.length && div("msg-foot", foot));
  }

  function nearEnd() { return scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 64; }
  let days = [], labelDate;
  function drawDay() {
    const today = day(new Date());
    if (today !== labelDate) {
      labelDate = today;
      for (const marker of days) marker.firstElementChild.textContent = dayName(marker.dataset.at);
    }
    const top = scroll.getBoundingClientRect().top;
    let low = 0, high = days.length;
    while (low < high) {
      const mid = Math.floor((low + high) / 2);
      if (days[mid].getBoundingClientRect().top <= top) low = mid + 1;
      else high = mid;
    }
    const active = days[Math.max(0, low - 1)];
    peerLabel.hidden = !active || !current;
    dayLabel.textContent = active?.textContent || (current ? name(current) : "All Messages");
  }
  function latest() { scroll.scrollTop = scroll.scrollHeight; get("jump").hidden = true; drawDay(); }
  function jump(id) {
    const node = [...thread.querySelectorAll("[data-message]")].find(n => n.dataset.message === id);
    if (!node) return false;
    if (!roomy.matches) side(false);
    node.scrollIntoView({ block: "center" });
    node.focus({ preventScroll: true });
    node.classList.add("flash");
    return true;
  }
  function render(bottom = false) {
    const follow = bottom || nearEnd(), top = scroll.scrollTop;
    list();
    const hire = hires.get(current);
    visible = routeNotice ? [] : hire ? turns : history().filter(m => !current || peer(m) === current);
    get("day").hidden = false;
    peerLabel.textContent = current ? name(current) : "";
    const group = groupAddress(current);
    detailsToggle.hidden = !current || picking || group;
    const nodes = [];
    days = [];
    if (hire) nodes.push(note("Hire history · The owner can read these turns."));
    else if (visible.length) nodes.push(note(current ? "The start of this conversation." : "The start of your message history."));
    let prev, date;
    for (const m of visible) {
      const next = m.created_at && day(new Date(m.created_at));
      if (next && date !== next) {
        const marker = el("div", { class: "day", role: "separator", "data-at": m.created_at }, span("", dayName(m.created_at)));
        days.push(marker);
        nodes.push(marker);
      }
      nodes.push(bubble(m, !prev || prev.from !== m.from || prev.to !== m.to || date !== next ||
        Date.parse(m.created_at) - Date.parse(prev.created_at) > 300000));
      prev = m;
      date = next;
    }
    if (group) nodes.push(note(groups.has(current) ? "Messages to this group appear in individual chats." : "This group is no longer available."));
    else if (!visible.length) nodes.push(note(current ? "No messages yet." : "Choose a conversation."));
    thread.classList.toggle("multiple-days", days.length > 1);
    thread.replaceChildren(...nodes);
    if (!group) details();
    if (follow) latest(); else scroll.scrollTop = top;
    drawDay();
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
    // Inbox mail with a file can send without text; native mail supplies the filename fallback.
    const hasFiles = !agents && !attach.hidden && draft.files?.length;
    submit.disabled = !!busy || bytes > 8192 || (!box.value.trim() && !hasFiles);
  }
  function composer() {
    const hire = hires.get(current), group = groupAddress(current);
    if (!drafts.has(current)) drafts.set(current, { text: "" });
    const draft = drafts.get(current);
    const allowed = group ? canGroup && groups.has(current) : hire ? has("hires.send") && hire.state === "active" : canSend || draft.parent;
    reply.hidden = picking || !current || !allowed;
    interrupted.hidden = picking || !current || !draft.interrupted;
    interrupted.textContent = group ? "Send outcome unknown. Check individual chats before sending again."
      : "Send outcome unknown. Check the conversation before sending again.";
    box.placeholder = (draft.parent ? "Reply to " : "Message ") + name(current);
    box.value = draft.text;
    attach.hidden = !!hire || !has("messages.download");
    tray.replaceChildren();
    if (draft.parent) tray.append(chip({ "data-cancel": "" }, [span("clip", "↩ " + draft.parent.body.slice(0, 80)), icon("x")]));
    draft.files?.forEach((file, index) => tray.append(chip({ "data-remove": index, title: "Remove " + file.name },
      [span("clip", file.name, " · ", fileSize(file.size)), icon("x")])));
    fit();
  }

  let turnRequest = 0, completed = 0, initialTurns, hireHit;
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
    if (hireHit) {
      const hit = hireHit;
      hireHit = undefined;
      if (!jump(hit)) {
        routeNotice = missingLink;
        await open("", undefined, { explicit: false });
      }
    }
  }

  async function markRead() {
    if (reading || !opened || !has("messages.read") || !current || hires.has(current)) return;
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
  function setAddress(id, hit) {
    // The link is copyable and participates in browser history without
    // remounting the mailbox for each in-page click.
    const address = href(id, hit);
    if (location.hash !== address) window.history.pushState(null, "", address);
  }
  async function open(id, hit, { explicit = true, parent, focus = false } = {}) {
    const previous = current, token = ++generation;
    current = id === "all" ? "" : id;
    opened = explicit && !!current;
    picking = false;
    turns = [];
    completed = 0;
    hireHit = undefined;
    search.value = sideSearch.value = "";
    root.classList.toggle("reading", explicit && !!id);
    side(roomy.matches && docked && !!current);
    if (parent) drafts.set(current, { ...drafts.get(current), text: drafts.get(current)?.text || "", parent });
    composer();
    render(true);
    if (focus && !parent && !groupAddress(current) && (!phone.matches || id)) scroll.focus({ preventScroll: true });
    if (focus && !id && phone.matches) {
      const row = [...get("rows").querySelectorAll("[data-open]")].find(node => node.dataset.open === previous);
      (row || search).focus();
    }
    if (hires.has(current)) {
      hireHit = hit;
      const pending = { token, done: loadTurns(true) };
      initialTurns = pending;
      try { await pending.done; }
      finally { if (initialTurns === pending) initialTurns = undefined; }
      return;
    }
    if (hit && !jump(hit)) {
      routeNotice = missingLink;
      return open("", undefined, { explicit: false });
    }
    if (parent || (focus && groupAddress(current))) box.focus();
    await markRead();
  }
  let restoreReader = false, pickerScroll;
  function pick() {
    picking = !picking;
    search.value = "";
    if (picking) {
      loadGroups();
      restoreReader = root.classList.contains("reading");
      pickerScroll = { top: scroll.scrollTop, bottom: nearEnd() };
      side(false);
      root.classList.remove("reading");
      if (root.classList.contains("list-closed")) toggle.click();
    } else {
      root.classList.toggle("reading", restoreReader);
      side(roomy.matches && docked && !!current);
    }
    composer();
    if (!picking) scroll.scrollTop = pickerScroll.top;
    render(!picking && pickerScroll.bottom);
    if (picking) search.focus();
    else if (phone.matches && root.classList.contains("reading")) scroll.focus();
    else (root.classList.contains("none") ? first : start).focus();
  }
  async function follow(id, hit, parent) {
    routeNotice = "";
    setAddress(id, hit);
    await open(id, hit, { parent, focus: true });
  }
  async function activatePreview() {
    if (opened || !current || picking || phone.matches) return;
    opened = true;
    root.classList.add("reading");
    setAddress(current);
    await markRead();
  }
  function showCopies(copies) {
    const title = el("h2", { id: "chat-copies" }, `Saved ${copies.length} ${copies.length === 1 ? "copy" : "copies"}`);
    // Each returned copy already has a concrete mailbox peer and message ID.
    const rows = copies.map(({ to, id }) => {
      const label = name(to);
      return el("li", {}, el("a", { class: "batch-row", href: href(to, id) }, avatar(to),
        span("who-text", label, label !== to && span("msg-state", to)), span("msg-state", icon("chevron"))));
    });
    const close = button("x", "Close", { autofocus: "", onclick: () => dialog.close() });
    const dialog = el("dialog", { "aria-labelledby": title.id },
      div("dialog-in", div("dialog-head", title, close), el("ul", { class: "batch group-copies", role: "list" }, rows)));
    dialog.onclose = () => dialog.remove();
    root.append(dialog);
    dialog.showModal();
  }

  async function send(event) {
    event.preventDefault();
    const id = current, draft = drafts.get(id), hire = hires.get(id), group = groupAddress(id);
    if (!id || submit.disabled || draft.busy || reply.hidden) return;
    const body = draft.text, route = generation, address = location.hash;
    const sameView = () => generation === route && !picking && location.hash === address;
    draft.busy = true;
    let copies;
    fit();
    try {
      // Submitting a restored draft may be the first action in the preview.
      // A failed receipt must not block delivery.
      activatePreview().catch(report);
      const activeAddress = location.hash;
      if (hire) {
        draft.submittedUnkeyed = true;
        await invoke("hires.send", { id: hire.id, text: body });
      } else {
        const input = { body };
        if (draft.files?.length) input.attachments = await Promise.all(draft.files.map(upload));
        if (signal.aborted) return;
        if (!draft.parent && typedRecipient(id)) {
          // Compare the actual payload, including attachment names, order and bytes.
          // Each recipient has its own draft; success discards it and its key.
          const payload = JSON.stringify(input);
          if (draft.directAttempt?.payload !== payload) {
            // Directory absence is not proof of an invalid address. Ask only
            // before a new send; retries must not depend on directory state.
            if (!agents && id.startsWith("person:") && id !== me && !contacts.has(id)) {
              if (generation !== route || picking || location.hash !== activeAddress || !window.confirm(
                `This person ID isn’t in your loaded directory:\n${id}\n\nThe message may not be delivered. Send anyway?`
              )) return;
            }
            const key = Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, "0")).join("");
            draft.directAttempt = { payload, key };
          }
          input.client_id = draft.directAttempt.key;
        } else draft.submittedUnkeyed = true;
        const sent = draft.parent ? [await invoke("messages.reply", { id: draft.parent.id, ...input })]
          : await invoke("messages.send", { to: id, ...input });
        for (const m of sent) mail.set(m.id, m);
        if (group) copies = sent;
        if (draft.parent) {
          const parent = mail.get(draft.parent.id);
          parent.reply_count = Math.max(parent.reply_count, draft.parent.reply_count + 1);
        }
      }
      if (signal.aborted) return;
      drafts.delete(id);
      if (current === id) {
        composer();
        if (!group || sameView()) box.focus();
        if (!hire) render(true);
        else {
          const token = generation;
          // Let the initial read resolve its linked turn before refreshing.
          if (initialTurns?.token === token) await initialTurns.done.catch(() => {});
          if (!signal.aborted && token === generation) await loadTurns(true);
        }
      } else list();
    } catch (err) {
      if (group && draft.submittedUnkeyed && !signal.aborted && (!err.code || err.status >= 500)) {
        draft.interrupted = true;
        if (current === id && !picking) interrupted.hidden = false;
      }
      throw err;
    } finally {
      draft.busy = draft.submittedUnkeyed = false;
      if (!signal.aborted && current === id) fit();
    }
    if (copies?.length && sameView()) showCopies(copies);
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
  on(scroll, "click", event => {
    if (event.button === 0 && !event.metaKey && !event.ctrlKey && !event.altKey && !event.shiftKey &&
        !event.target.closest("button,a")) return activatePreview();
  });
  on(box, "input", () => {
    drafts.get(current).text = box.value;
    fit();
    return activatePreview();
  });
  on(box, "keydown", e => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); form.requestSubmit(); }
  });
  on(start, "click", pick);
  on(first, "click", pick);
  on(search, "input", list);
  on(sideSearch, "input", searchThread);
  on(detailsToggle, "click", () => {
    const open = get("side").hidden;
    if (roomy.matches) docked = open;
    side(open);
    if (open) sideSearch.focus();
  });
  on(roomy, "change", () => side(roomy.matches && docked && !!current && !picking));
  on(phone, "change", () => {
    if (phone.matches && !root.classList.contains("reading") && !get("side").hidden) {
      side(false);
      search.focus({ preventScroll: true });
    }
  });
  on(get("jump"), "click", latest);
  on(scroll, "scroll", () => { get("jump").hidden = nearEnd(); drawDay(); });
  on(toggle, "click", () => {
    const closed = root.classList.toggle("list-closed");
    toggle.setAttribute("aria-expanded", String(!closed));
    toggle.setAttribute("aria-label", toggle.title = closed ? "Expand chats" : "Collapse chats");
  });
  on(root, "click", async event => {
    const target = event.target.closest("button,a");
    if (!target) return;
    const data = target.dataset;
    if (target.matches("a.chat-back,a[data-open],a[data-hit]")) {
      if (!target.hasAttribute("href") || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
      event.preventDefault();
      if (target.matches(".chat-back")) return follow("");
      if (data.open !== undefined) return follow(data.open || "all", data.hit);
      if (jump(data.hit)) {
        setAddress(current, data.hit);
        opened = true;
        root.classList.add("reading");
        await markRead();
      }
    } else if (data.hit) {
      jump(data.hit);
    } else if (data.reply) {
      const m = mail.get(data.reply);
      if (canReply(m) && !drafts.get(peer(m))?.busy) return follow(peer(m), m.id, m);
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
  on(document, "keydown", async e => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || root.hidden || document.querySelector("dialog[open]")) return;
    if (e.key === "Escape") {
      if (!get("side").hidden && (!roomy.matches || get("side").contains(e.target) || e.target === detailsToggle)) {
        if (roomy.matches) docked = false;
        side(false);
        detailsToggle.focus();
      } else if (picking) pick();
      else if (search.value) { search.value = ""; list(); }
      else if (root.classList.contains("reading")) {
        if (phone.matches) return follow("");
        if (current) return follow(history().length ? "all" : "");
      }
    } else if (e.key === "/" && !e.target.closest("input,textarea,[contenteditable]")) {
      e.preventDefault();
      if (root.classList.contains("list-closed")) toggle.click();
      if (phone.matches && root.classList.contains("reading")) await follow("");
      if (!signal.aborted && !root.classList.contains("none")) search.focus();
    }
  });

  async function openAddress() {
    // Legacy route shape, with native IDs. An unmatched opaque ID must not
    // silently open a different conversation.
    const messages = history(), parts = location.hash.slice(1).split("/");
    let id, hit;
    routeNotice = "";
    try {
      [, id, hit] = parts.map(decodeURIComponent);
      if (id && groupAddress(id) && parts.length === 2 && canGroup) {
        await loadGroups();
        if (signal.aborted || generation || picking) return;
        if (groupLookupFailed) {
          routeNotice = groupLookupError;
          return open("", undefined, { explicit: false });
        }
      }
      const known = id === "all" || (id && (!agents || isAgent(id)) &&
        (groups.has(id) || hires.has(id) || contacts.has(id) || messages.some(m => peer(m) === id) || (canSend && typedRecipient(id))));
      if (parts.length > 1 && (!known || parts.length > 3 || (parts.length === 3 &&
        !messages.some(m => m.id === hit && peer(m) === id) && !(hit && hires.has(id))))) routeNotice = missingLink;
    } catch { routeNotice = missingLink; }
    if (routeNotice) return open("", undefined, { explicit: false });
    if (id) return open(id, hit);
    const newest = messages.length ? peer(messages.at(-1)) : "";
    return open(phone.matches ? "" : newest, undefined, { explicit: false });
  }
  async function poll() {
    if (polling || document.hidden || signal.aborted) return;
    polling = true;
    try {
      const changed = await fetchMail();
      if (signal.aborted) return;
      if (changed) render();
      else drawDay();
      if (hires.has(current)) {
        if (initialTurns?.token !== generation) await loadTurns(false);
      } else if (current && visible.some(m => unread(mail.get(m.id)))) await markRead();
    } finally { polling = false; }
  }
  timer = setInterval(() => poll().catch(report), 6000);
  on(document, "visibilitychange", poll);
  await openAddress();
}
