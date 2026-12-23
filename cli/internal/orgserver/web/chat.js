"use strict";

// The Messages page: what the org's agents said to each other, as conversations between two agents.
// It only shows; nobody types here. Messages between agents and people stay in their connected extensions.
// This file uses app.js's helpers (el, icon, api, sync, copyText, openDialog) and its state.
(() => {
  const chat = {
    on: false, // the page is on screen
    org: "", // the org the rest of this is about
    seen: "", // what the server last said the org's messages were; sent back so it answers only on change
    list: null, // the conversations, newest first; null until the first answer
    old: null, // the open conversation as last heard of, for when it is too old to be in the list
    total: 0,
    status: {}, // agent ID → what it is doing now
    shown: "", // the conversation and message of the address last acted on
    at: "", // the open conversation's ID, "all" for every conversation at once, or "" for none
    loaded: "", // the conversation chat.msgs belongs to
    msgs: [],
    older: false, // there are messages before the first one loaded
    newer: false, // and after the last: the reader went back to an old message
    target: "", // the message the address names, shown and marked
    firstNew: "", // the first message the reader had not seen when the conversation opened
    fresh: 0, // messages that arrived below while the reader was scrolled up
    query: "",
    hits: null, // messages the search found; null while it is looking
    read: {}, // conversation ID → the last message the reader saw there
    base: "", // the org's newest message when this browser first opened the page: older ones count as read
    side: false, // the details pane is open beside the conversation, in a window with room for it
    over: false, // or over it, in a narrower one, until the reader closes it or opens another conversation
    expanded: new Set(), // long messages the reader opened
    whole: new Map(), // message ID → its full text and answer, for ones a page cut short
    arrived: new Set(), // messages that came in while the page was open, which slide in
    peeks: new Map(), // agent ID → what it last did
    gen: 0, // counts conversations opened and the page left, so an answer for what the reader left is dropped
    nodes: new Map(), // the thread's drawn rows, by key, kept while they say the same thing
    rows: new Map(), // and the list's
  };

  const ALL = "all";
  const SHOWN = 12000; // the most of a message a page carries; the server's chatShown
  const still = matchMedia("(prefers-reduced-motion: reduce)");
  const phone = matchMedia("(max-width: 860px)");
  const roomy = matchMedia("(min-width: 1320px)");

  // ———— The address: #messages, #messages/CONVERSATION, or #messages/CONVERSATION/MESSAGE ————

  // onPage is whether the address is this page's. The page hears of an address change in its own time,
  // so nothing here reads or rewrites an address that has already moved to another page.
  const onPage = () => location.hash.slice(1).split("/")[0] === "messages";

  function chatRoute() {
    const [, at = "", target = ""] = location.hash.slice(1).split("/");
    return { at, target };
  }

  const chatHref = (at, id) => "#messages" + (at ? "/" + at : "") + (id ? "/" + id : "");

  function chatURL(path, params) {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(params || {})) if (v) q.set(k, v);
    if (me.user) q.set("org", org);
    const s = q.toString();
    return "chat" + (path ? "/" + path : "") + (s ? "?" + s : "");
  }

  const listed = (id) => (chat.list || []).find((c) => c.id === id);
  // The open conversation: one of the list's, or an older one a link or a search led to.
  const conversation = () => listed(chat.at) || (chat.old && chat.old.id === chat.at ? chat.old : undefined);
  const sideOn = () => (roomy.matches ? chat.side : chat.over);
  const lastMessage = () => chat.msgs[chat.msgs.length - 1];

  // ———— What the reader has seen: kept in this browser, for each org ————

  function loadRead() {
    chat.read = {};
    chat.base = "";
    chat.side = true;
    try {
      const saved = JSON.parse(localStorage.getItem("cd-chat:" + org) || "null");
      if (!saved) return;
      chat.read = saved.read || {};
      chat.base = saved.base || "";
      if (saved.side !== undefined) chat.side = !!saved.side;
    } catch {}
  }

  function saveRead() {
    try {
      localStorage.setItem("cd-chat:" + org, JSON.stringify({ read: chat.read, base: chat.base, side: chat.side }));
    } catch {}
  }

  const isUnread = (c) => c.last.id > (chat.read[c.id] || chat.base);

  function markRead(id, upTo) {
    if (!id || id === ALL || !upTo || upTo <= (chat.read[id] || chat.base)) return;
    chat.read[id] = upTo;
    saveRead();
    drawList();
    drawBadge();
  }

  // ———— Agents ————

  const sessionOf = (id) => id.slice(id.indexOf("/") + 1);
  const machineOf = (id) => id.slice(0, id.indexOf("/"));

  // known is the agent as its machine reports it now, if it still does.
  const known = (id) => (state ? state.agents.find((a) => a.id === id) : null);

  // nameOf is what an agent is called: its session's name now, or the one it had when it spoke.
  function nameOf(a) {
    const now = known(a.id);
    return (now && (now.name || now.agent_type)) || a.name || "";
  }

  // label draws an agent's name, or its session ID in mono when it has none.
  function label(a) {
    const name = nameOf(a);
    return name ? el("span", { class: "clip" }, name) : el("span", { class: "clip id" }, sessionOf(a.id));
  }

  const plainName = (a) => nameOf(a) || sessionOf(a.id);

  // statusOf is what an agent is doing now; one its machine no longer reports has ended.
  const statusOf = (id) => chat.status[id] || "ended";

  // machineFace is the picture of the machine an agent runs on: the photo the console has for it when
  // something on the page provides window.machineAvatar, else a monitor. It is handed the machine's
  // record from the org's state, or just its name when the org no longer lists it.
  function machineFace(id) {
    const name = machineOf(id);
    const record = (state && state.machines.find((m) => m.name === name)) || { name };
    let node = null;
    if (typeof window.machineAvatar === "function") {
      try {
        node = window.machineAvatar(record, "ava-photo");
      } catch {}
    }
    return node instanceof Node ? node : icon("monitor", "icon ava-photo");
  }

  // Include the current photos in row signatures so a refreshed org updates existing avatars.
  let faceSignature = "";
  const faces = () => faceSignature;

  // harness is the small mark of what an agent is: Claude Code, Codex, and so on.
  function harness(kind) {
    const marked = Object.hasOwn(KINDS, kind);
    return icon(marked ? kind : "bot", marked ? "agent-logo" : "icon agent-logo");
  }

  const kindOf = (a) => KINDS[a.kind] || "Agent";
  // whatIs says in words what a picture shows: what the agent is and the machine it runs on.
  const whatIs = (a) => kindOf(a) + " on " + machineOf(a.id);

  // ava is an agent's picture: its machine, with what the agent is in a badge at the lower right. It is
  // named as one image. No mark on it shows what the agent is doing; where nothing beside it says so
  // either, saysStatus adds that to its name.
  function ava(a, saysStatus) {
    const s = statusOf(a.id);
    const busy = saysStatus && (s === "working" || s === "blocked");
    return el("span", { class: "ava", role: "img", "aria-label": whatIs(a) + (busy ? ", " + STATUSES[s].toLowerCase() : ""), title: kindOf(a) + " · " + a.id },
      el("span", { class: "ava-face" }, machineFace(a.id)),
      el("span", { class: "ava-kind" }, harness(a.kind || "agent")));
  }

  // speaker is who a run of messages is from. The thread shows no pictures: the side and the name say
  // who is speaking, and what a picture would show is kept in words, for a screen reader and on hover.
  const speaker = (a) => [label(a), el("span", { class: "sr-only" }, " (" + whatIs(a) + ")")];
  const speakerTitle = (a) => kindOf(a) + " · " + a.id;

  const participant = (a) => el("span", { class: "chat-participant" },
    ava(a, true), el("span", { class: "chat-participant-name" }, plainName(a)));

  // What an agent is doing now is said in words, with no dot: once under its name in the details, and
  // among its facts when its card is open.
  const statusWord = (id) => (statusOf(id) === "ended" ? "Ended" : STATUSES[statusOf(id)] || STATUSES.unknown);

  function agentStatus(id) {
    const s = statusOf(id);
    return el("span", { class: "st-" + (s === "ended" ? "offline" : STATUSES[s] ? s : "unknown") }, statusWord(id));
  }

  const doing = (id) => el("span", { class: "side-agent-doing" + (statusOf(id) === "blocked" ? " warn" : "") }, statusWord(id));

  // ———— Time ————

  const DAY = 86400e3;
  const sameDay = (a, b) => new Date(a).toDateString() === new Date(b).toDateString();
  const clock = (t) => new Date(t).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  const iso = (t) => new Date(t).toISOString();
  // minute is the clock without AM or PM, for the narrow column beside a message.
  const minute = (t) => new Intl.DateTimeFormat([], { hour: "numeric", minute: "2-digit" }).formatToParts(new Date(t))
    .filter((p) => p.type !== "dayPeriod").map((p) => p.value).join("").trim();
  const exact = (t) => new Date(t).toLocaleString([], { weekday: "short", month: "short", day: "numeric", year: "numeric", hour: "numeric", minute: "2-digit", second: "2-digit" });

  function dayName(t) {
    const now = Date.now();
    if (sameDay(t, now)) return "Today";
    if (sameDay(t, now - DAY)) return "Yesterday";
    const d = new Date(t);
    const year = d.getFullYear() === new Date().getFullYear() ? {} : { year: "numeric" };
    return d.toLocaleDateString([], { weekday: "long", month: "long", day: "numeric", ...year });
  }

  // brief is a time for the list: the clock today, then the day.
  function brief(t) {
    const now = Date.now();
    if (sameDay(t, now)) return clock(t);
    if (sameDay(t, now - DAY)) return "Yesterday";
    if (now - t < 6 * DAY) return new Date(t).toLocaleDateString([], { weekday: "short" });
    return new Date(t).toLocaleDateString([], { month: "short", day: "numeric" });
  }

  // took says how long something took: 8s, 3m, 1h 5m.
  function took(ms) {
    const s = Math.max(1, Math.round(ms / 1000));
    if (s < 60) return s + "s";
    if (s < 3600) return Math.round(s / 60) + "m";
    const h = Math.floor(s / 3600);
    const m = Math.round((s % 3600) / 60);
    return m ? h + "h " + m + "m" : h + "h";
  }

  // ———— Text: agents write Markdown, so it is drawn as Markdown. Built as DOM from text, never HTML. ————

  const AGENT_ID = "[a-z0-9][a-z0-9-]{0,62}\\/[a-z]{2}-[0-9a-f]{8}";
  const INLINE = new RegExp([
    "`([^`\\n]+)`", // 1: code
    "\\[([^\\]\\n]+)\\]\\((https?:\\/\\/[^\\s)]+)\\)", // 2, 3: a link
    "\\*\\*(\\S(?:[^\\n]*?\\S)?)\\*\\*", // 4: bold
    "(?<![\\w*])\\*([^*\\s](?:[^*\\n]*?[^*\\s])?)\\*(?![\\w*])", // 5: italic
    "(?<![\\w_])_([^_\\s](?:[^_\\n]*?[^_\\s])?)_(?![\\w_])", // 6: italic
    "~~(\\S(?:[^\\n]*?\\S)?)~~", // 7: struck out
    "(https?:\\/\\/[^\\s<>\"'`]*[^\\s<>\"'`.,;:!?)\\]}])", // 8: a bare link
    "(?<![\\w/.-])(" + AGENT_ID + ")(?![\\w-])", // 9: an agent's ID
  ].join("|"), "g");

  const outLink = (href, ...children) => el("a", { class: "link", href, target: "_blank", rel: "noopener noreferrer" }, children);

  // mention is an agent's ID in a message: it opens the agent while the org can still reach it.
  function mention(id) {
    if (!known(id)) return el("code", {}, id);
    return el("button", { type: "button", class: "mention", title: "Open " + id, onclick: () => showAgent(id) }, id);
  }

  function inline(text) {
    const out = [];
    let last = 0;
    for (const m of text.matchAll(INLINE)) {
      if (m.index > last) out.push(text.slice(last, m.index));
      last = m.index + m[0].length;
      if (m[1] !== undefined) out.push(el("code", {}, m[1]));
      else if (m[2] !== undefined) out.push(outLink(m[3], inline(m[2])));
      else if (m[4] !== undefined) out.push(el("strong", {}, inline(m[4])));
      else if (m[5] !== undefined || m[6] !== undefined) out.push(el("em", {}, inline(m[5] || m[6])));
      else if (m[7] !== undefined) out.push(el("s", {}, inline(m[7])));
      else if (m[8] !== undefined) out.push(outLink(m[8], m[8]));
      else out.push(mention(m[9]));
    }
    if (last < text.length) out.push(text.slice(last));
    return out;
  }

  function codeBlock(lang, code) {
    const mark = icon("copy");
    const body = el("code", {}, code);
    const copy = el("button", { type: "button", class: "icon-btn sm code-copy", "aria-label": "Copy the code", title: "Copy", onclick: () => copyText(code, body, (on) => {
      copy.classList.toggle("copied", on);
      mark.firstChild.setAttribute("href", on ? "#i-check" : "#i-copy");
    }) }, mark);
    return el("div", { class: "md-code" }, lang ? el("span", { class: "md-lang" }, lang) : null, copy, el("pre", {}, body));
  }

  // What `send --file` puts under a message: the files to read in place.
  const FILES = "Files (on this machine; read them in place):";
  const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
  const RULE = /^\s*([-*_])(\s*\1){2,}\s*$/;
  const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;
  const cells = (line) => line.trim().replace(/^\||\|$/g, "").split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, "|"));

  function bytes(n) {
    if (n < 1024) return n + " B";
    if (n < 1024 * 1024) return (n / 1024).toFixed(n < 10240 ? 1 : 0) + " KB";
    return (n / 1024 / 1024).toFixed(1) + " MB";
  }

  // prose draws a message's text: paragraphs, code, lists, quotes, tables, and the files sent with it.
  function prose(text) {
    const out = [];
    const lines = text.replace(/\r\n?/g, "\n").split("\n");
    let para = [];
    const flush = () => {
      if (para.length) out.push(el("p", {}, inline(para.join("\n"))));
      para = [];
    };
    for (let i = 0; i < lines.length; ) {
      const line = lines[i];
      const fence = /^(\s*)(`{3,}|~{3,})\s*([^\s`]*)/.exec(line);
      if (fence) {
        flush();
        const body = [];
        for (i++; i < lines.length && !lines[i].trim().startsWith(fence[2]); i++) body.push(lines[i].startsWith(fence[1]) ? lines[i].slice(fence[1].length) : lines[i]);
        i++;
        out.push(codeBlock(fence[3], body.join("\n")));
      } else if (line.trim() === FILES) {
        flush();
        const files = [];
        for (i++; i < lines.length && lines[i].startsWith("- "); i++) {
          const [, path, about] = /^- (.*?)(?: \(([^()]*)\))?$/.exec(lines[i]);
          const name = path.replace(/\/$/, "").split("/").pop() + (path.endsWith("/") ? "/" : "");
          const size = about && about.replace(/^(\d+) bytes$/, (_, n) => bytes(Number(n)));
          files.push(el("li", { class: "file", title: path }, icon("file"), el("span", { class: "clip" }, name), size && size !== "directory" ? el("span", { class: "faint" }, size) : null));
        }
        out.push(el("ul", { class: "files", "aria-label": "Files sent with this message" }, files));
      } else if (!line.trim()) {
        flush();
        i++;
      } else if (RULE.test(line)) {
        flush();
        out.push(el("hr", {}));
        i++;
      } else if (/^\s{0,3}#{1,6}\s+\S/.test(line)) {
        flush();
        out.push(el("p", { class: "md-h" }, inline(line.replace(/^\s*#+\s+/, "").replace(/\s+#+\s*$/, ""))));
        i++;
      } else if (/^\s*>/.test(line)) {
        flush();
        const quoted = [];
        for (; i < lines.length && /^\s*>/.test(lines[i]); i++) quoted.push(lines[i].replace(/^\s*>\s?/, ""));
        out.push(el("blockquote", {}, prose(quoted.join("\n"))));
      } else if (line.includes("|") && i + 1 < lines.length && TABLE_RULE.test(lines[i + 1])) {
        flush();
        const head = cells(line);
        const rows = [];
        for (i += 2; i < lines.length && lines[i].includes("|"); i++) rows.push(cells(lines[i]));
        out.push(el("div", { class: "md-table" }, el("table", {},
          el("thead", {}, el("tr", {}, head.map((c) => el("th", {}, inline(c))))),
          el("tbody", {}, rows.map((r) => el("tr", {}, head.map((_, n) => el("td", {}, inline(r[n] || "")))))))));
      } else if (ITEM.test(line)) {
        flush();
        const base = ITEM.exec(line)[1].length;
        const items = [];
        for (; i < lines.length; i++) {
          const next = ITEM.exec(lines[i]);
          if (next) items.push({ depth: Math.min(4, Math.max(0, Math.floor((next[1].length - base) / 2))), mark: next[2], text: next[3] });
          else if (lines[i].trim() && /^\s+/.test(lines[i]) && !/^\s*(`{3,}|~{3,})/.test(lines[i])) items[items.length - 1].text += "\n" + lines[i].trim();
          else break;
        }
        out.push(el("div", { class: "md-list", role: "list" }, items.map((it) => {
          const numbered = /\d/.test(it.mark);
          return el("div", { class: "md-item d" + it.depth, role: "listitem" },
            el("span", { class: "md-mark" + (numbered ? " num" : "") }, numbered ? it.mark.replace(")", ".") : "•"),
            el("div", {}, inline(it.text)));
        })));
      } else {
        para.push(line);
        i++;
      }
    }
    flush();
    return out;
  }

  // highlight marks every place the search's words are in what was drawn.
  function highlight(root, q) {
    q = q.trim().toLowerCase();
    if (!q) return;
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    const found = [];
    while (walker.nextNode()) if (walker.currentNode.nodeValue.toLowerCase().includes(q)) found.push(walker.currentNode);
    for (const node of found) {
      const text = node.nodeValue;
      const low = text.toLowerCase();
      const parts = [];
      let last = 0;
      for (let at = low.indexOf(q); at >= 0; at = low.indexOf(q, last)) {
        if (at > last) parts.push(text.slice(last, at));
        parts.push(el("mark", {}, text.slice(at, at + q.length)));
        last = at + q.length;
      }
      if (last < text.length) parts.push(text.slice(last));
      node.replaceWith(...parts);
    }
  }

  // A long message shows its opening until the reader asks for all of it.
  const LONG = { chars: 2400, lines: 36, shown: 1300, shownLines: 18 };

  // cutShort reports whether a page carried only the start of this text.
  const cutShort = (m, text) => !!m.cut && !chat.whole.has(m.id) && text.length >= SHOWN;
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

  // body draws a message's text or a question's answer, with the way to open a long one.
  function body(m, text, q) {
    const long = isLong(m, text);
    const open = chat.expanded.has(m.id);
    const md = el("div", { class: "md" }, prose(long && !open ? opening(text) : text));
    highlight(md, q);
    if (!long) return [md];
    return [md, el("button", { type: "button", class: "bubble-more", "aria-expanded": String(open), onclick: () => {
      if (!open) return openWhole(m.id);
      chat.expanded.delete(m.id);
      drawThread();
    } }, open ? "Show Less" : "Show All")];
  }

  // ———— Loading ————

  let polling = false;

  // poll asks what changed. On the page it runs every two seconds; off it, now and then, for the count
  // beside the page's name.
  async function poll() {
    if (polling || !state || !me || document.hidden) return;
    polling = true;
    const forOrg = org;
    try {
      const res = await api("GET", chatURL("", { since: chat.seen }));
      if (forOrg !== org || !state) return;
      chat.status = res.status || {};
      const changed = !res.unchanged;
      if (changed) {
        chat.seen = res.seen;
        chat.list = res.conversations || [];
        chat.old = listed(chat.at) || chat.old; // as the list last had it, should it leave the list
        chat.total = res.total;
        // The first time this browser opens the org's messages, what is already there counts as read.
        if (!chat.base) {
          chat.base = res.latest || "0";
          saveRead();
        }
      }
      drawBadge();
      if (!chat.on) return;
      show("chat-error", false);
      if (changed) {
        drawFrame();
        drawList();
        await catchUp();
      }
      await openAt();
      drawLive();
    } catch (e) {
      if (e.status === 401 || e.status === 403) return; // the page's own refresh deals with a session that ended
      if (chat.on && !chat.list) {
        $("chat-rows").replaceChildren();
        $("chat-thread").replaceChildren();
        // Before we have a list, the thread (including chat-error) may be
        // hidden on phones. Use the page's empty view until drawFrame recovers.
        $("v-messages").classList.add("none");
        show("chat-none", true);
        return fillEmpty("chat-empty", "error:" + e.message,
          el("p", { role: "alert" }, "Couldn't load messages: " + e.message));
      }
      if (chat.on) chatFail("Couldn't load messages: " + e.message);
    } finally {
      polling = false;
    }
  }

  function chatFail(text) {
    $("chat-error").textContent = text;
    show("chat-error", true);
  }

  // justBefore is a place a little before a message, to read on from: servers' clocks differ by a
  // moment, so a message kept by another server can sort just before the last one seen.
  function justBefore(id) {
    try {
      const t = BigInt("0x" + id.slice(0, 16)) - 5000000000n;
      return (t > 0n ? t : 0n).toString(16).padStart(16, "0");
    } catch {
      return id;
    }
  }

  // merge adds messages to the open conversation, replacing the ones it already has, and returns the
  // ones it did not have.
  function merge(list) {
    const have = new Map(chat.msgs.map((m) => [m.id, m]));
    const added = [];
    for (const m of list) {
      if (!have.has(m.id)) added.push(m);
      have.set(m.id, m);
    }
    chat.msgs = [...have.values()].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
    return added;
  }

  // CATCH_UP is how many pages catchUp reads to reach the newest message before it stops following.
  const CATCH_UP = 8;

  // catchUp reads what was said in the open conversation since it was last read, the answers to
  // questions that were still being answered, and whether messages not yet read have been.
  async function catchUp() {
    if (!chat.at || chat.loaded !== chat.at) return;
    const gen = chat.gen;
    const conv = chat.at === ALL ? "" : chat.at;
    // A reader back among old messages gets only the answers: scrolling down reads on from there.
    const following = !chat.newer;
    const start = chat.msgs.length ? justBefore(lastMessage().id) : "";
    const waiting = chat.msgs.filter((m) => (m.pending || m.receipt === "waiting") && (!following || m.id < start)).slice(-8);
    const answers = Promise.all(waiting.map((m) => api("GET", chatURL("message", { id: m.id })).catch(() => null)));
    // A page at a time, each on from the end of the one before: a burst can be longer than a page, and
    // so can the moment that is read again.
    const got = [];
    let behind = false;
    for (let from = start, pages = 1; following; pages++) {
      const page = await api("GET", chatURL("messages", { conv, after: from }));
      if (gen !== chat.gen) return;
      got.push(...page.messages);
      if (!from) chat.older = !!page.older;
      if (!page.newer || !page.messages.length) break;
      behind = pages === CATCH_UP;
      if (behind) break;
      from = page.messages[page.messages.length - 1].id;
    }
    got.push(...(await answers).filter(Boolean));
    if (gen !== chat.gen) return;
    const stuck = atBottom();
    // Too far behind to read on: whoever was following starts again from the newest messages, and
    // whoever was reading back stays there, with the way to the latest.
    if (behind && stuck) {
      history.replaceState(null, "", location.pathname + location.search + chatHref(chat.at));
      chat.target = "";
      chat.shown = "";
      chat.loaded = "";
      return;
    }
    const added = merge(got);
    if (behind) chat.newer = true;
    for (const m of added) chat.arrived.add(m.id);
    drawThread();
    if (!added.length) {
      if (stuck) toBottom(false); // an answer made the last row taller
      return;
    }
    if (stuck && !document.hidden) {
      toBottom(true);
      markRead(chat.at, lastMessage().id);
    } else {
      chat.fresh += added.length;
      drawJump();
    }
  }

  // openAt shows the conversation the address names. With none named, a wide window opens the newest
  // one and a phone shows the list.
  async function openAt() {
    if (!chat.on || !chat.list || !onPage()) return;
    let { at, target } = chatRoute();
    if (!at && !phone.matches && chat.list.length) {
      at = chat.list[0].id;
      history.replaceState(null, "", location.pathname + location.search + chatHref(at));
    }
    $("v-messages").classList.toggle("reading", !!at);
    const key = at + "/" + target;
    if (key === chat.shown) return;
    const same = at === chat.at && chat.loaded === at;
    if (at !== chat.at) { chat.over = false; resetSideSearch(); }
    chat.shown = key;
    chat.at = at;
    chat.target = target;
    drawList();
    if (!at) {
      chat.loaded = "";
      chat.msgs = [];
      drawHead();
      drawSide();
      return drawThread();
    }
    // A message already on screen is only scrolled to.
    if (same && (!target || chat.msgs.some((m) => m.id === target))) {
      drawThread();
      if (target) showTarget();
      return;
    }
    const gen = ++chat.gen;
    chat.loaded = "";
    chat.msgs = [];
    chat.fresh = 0;
    chat.firstNew = "";
    chat.nodes.clear();
    loadingThread();
    drawDay();
    drawHead();
    drawSide();
    drawJump();
    let page;
    try {
      page = await api("GET", chatURL("messages", { conv: at === ALL ? "" : at, around: target }));
    } catch (e) {
      if (gen !== chat.gen) return;
      chat.shown = ""; // the next look tries again
      return $("chat-thread").replaceChildren(el("p", { class: "chat-note" }, "Couldn't load this conversation: " + e.message));
    }
    if (gen !== chat.gen) return;
    if (at !== ALL) {
      // Nothing is kept of this conversation: show the newest one, or the list, in its place.
      if (!page.conversation) {
        history.replaceState(null, "", location.pathname + location.search + chatHref(""));
        return openAt();
      }
      // The list holds only the newest conversations, so this one is kept for when it is not among them.
      chat.old = page.conversation;
      drawHead();
      drawSide();
    }
    chat.loaded = at;
    chat.msgs = page.messages;
    chat.older = page.older;
    chat.newer = page.newer;
    const seen = chat.read[at] || chat.base;
    const unseen = at === ALL || target ? null : chat.msgs.find((m) => m.id > seen);
    // The line goes above the first unread message, unless every message here is unread.
    chat.firstNew = unseen && unseen !== chat.msgs[0] ? unseen.id : "";
    if (target && (sideSearch.value.trim() || chat.query.trim())) chat.expanded.add(target);
    drawThread();
    if (target) showTarget();
    else if (chat.firstNew) chat.nodes.get("new").scrollIntoView({ block: "start", behavior: "instant" });
    else toBottom(false);
    if (target && (sideSearch.value.trim() || chat.query.trim())) openWhole(target).then(showTarget);
    if (!chat.newer && chat.msgs.length && atBottom()) markRead(at, lastMessage().id);
    drawJump();
    peekSoon();
  }

  // showTarget scrolls to the message the address names and marks it for a moment.
  function showTarget() {
    const node = chat.nodes.get(chat.target);
    if (!node) return;
    node.scrollIntoView({ block: "center", behavior: "instant" });
    node.classList.remove("flash");
    void node.offsetWidth; // so the mark plays again for the same message
    node.classList.add("flash");
  }

  let paging = false;

  // pageMore reads the messages before the first one loaded, or after the last, when the reader
  // scrolls there.
  async function pageMore(which) {
    if (paging || chat.loaded !== chat.at || !chat.msgs.length) return;
    paging = true;
    const gen = chat.gen;
    const box = $("chat-scroll");
    try {
      const conv = chat.at === ALL ? "" : chat.at;
      const edge = which === "before" ? chat.msgs[0].id : lastMessage().id;
      const page = await api("GET", chatURL("messages", { conv, [which]: edge }));
      if (gen !== chat.gen) return;
      const height = box.scrollHeight;
      const top = box.scrollTop;
      merge(page.messages);
      if (which === "before") chat.older = page.older;
      else chat.newer = page.newer;
      drawThread();
      // Messages added above push the ones on screen down; put them back where they were.
      if (which === "before") box.scrollTop = top + (box.scrollHeight - height);
      drawJump();
    } catch {
      // The next scroll tries again.
    } finally {
      paging = false;
    }
  }

  // openWhole opens a long message, asking for the rest of one a page cut short.
  async function openWhole(id) {
    chat.expanded.add(id);
    const m = chat.msgs.find((x) => x.id === id);
    if (m && m.cut && !chat.whole.has(id)) {
      try {
        const all = await api("GET", chatURL("message", { id }));
        chat.whole.set(id, { text: all.text, answer: all.answer || "" });
      } catch (e) {
        chat.expanded.delete(id);
        return chatFail("Couldn't load the whole message: " + e.message);
      }
    }
    drawThread();
  }

  // textOf is a message's text, whole once the reader has opened a cut one.
  const textOf = (m) => (chat.whole.has(m.id) ? chat.whole.get(m.id).text : m.text);
  const answerOf = (m) => (chat.whole.has(m.id) ? chat.whole.get(m.id).answer : m.answer || "");

  // ———— Scrolling ————

  const fromBottom = () => {
    const box = $("chat-scroll");
    return box.scrollHeight - box.scrollTop - box.clientHeight;
  };
  const atBottom = () => fromBottom() < 80;

  // toBottom goes to the newest message: gliding when it is near, at once from far up the conversation.
  function toBottom(smooth) {
    const box = $("chat-scroll");
    box.scrollTo({ top: box.scrollHeight, behavior: smooth && !still.matches && fromBottom() < 2000 ? "smooth" : "instant" });
  }

  function drawJump() {
    const away = chat.newer || fromBottom() > 480;
    show("chat-jump", !!chat.at && chat.loaded === chat.at && (away || chat.fresh > 0));
    $("chat-jump").classList.toggle("fresh", chat.fresh > 0);
    $("chat-jump-text").textContent = chat.fresh ? (chat.fresh === 1 ? "1 New Message" : chat.fresh + " New Messages") : "Latest";
  }

  // The day being read is named in the middle of the band over the conversation: the day of the
  // message at the top of what shows. It is never part one day and part the next: the name changes in
  // one step as the next day's first message comes up to the top, and back as it goes down again.
  const dayNow = el("span", { class: "chat-day-name" });
  const dayWas = el("span", { class: "chat-day-name was" });
  $("chat-day").replaceChildren(dayWas, dayNow);
  let dayShown = "";

  function drawDay() {
    const days = chat.loaded === chat.at ? [...$("chat-thread").querySelectorAll(".day")] : [];
    $("chat-day").hidden = !days.length;
    if (!days.length) return void (dayShown = "");
    const top = $("chat-scroll").getBoundingClientRect().top;
    let current = days[0];
    for (const day of days.slice(1)) {
      if (day.getBoundingClientRect().top > top) break;
      current = day;
    }
    showDay(current.textContent);
  }

  // showDay puts a day's name in the band: at once when there was none, when the reader wants no
  // motion, or when a change comes before the last one has finished (scrolling fast through several
  // days, each can then be read); else the old name fades out and the new one in after it, so the two
  // are never read over each other. Only opacity changes.
  function showDay(name) {
    if (name === dayShown) return;
    const was = dayShown;
    const hurried = dayNow.getAnimations().length > 0;
    for (const node of [dayNow, dayWas]) for (const a of node.getAnimations()) a.cancel();
    dayShown = name;
    dayNow.textContent = name;
    if (!was || still.matches || hurried) return;
    dayWas.textContent = was;
    dayWas.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 90, easing: "ease-out" });
    dayNow.animate([{ opacity: 0 }, { opacity: 0, offset: 0.25 }, { opacity: 1 }], { duration: 200, easing: "ease-out" });
  }

  function onScroll() {
    if (chat.loaded !== chat.at || !chat.at) return;
    drawDay();
    if ($("chat-scroll").scrollTop < 240 && chat.older) pageMore("before");
    if (chat.newer && fromBottom() < 240) pageMore("after");
    if (atBottom() && !chat.newer && chat.msgs.length) {
      chat.fresh = 0;
      markRead(chat.at, lastMessage().id);
    }
    drawJump();
  }

  // jump goes to the newest message, reading it first if the reader was back among old ones.
  function jump() {
    if (!chat.at) return;
    if (chat.newer || chat.target) {
      const reload = chat.newer;
      history.replaceState(null, "", location.pathname + location.search + chatHref(chat.at));
      chat.target = "";
      chat.shown = chat.at + "/";
      if (reload) {
        chat.shown = "";
        chat.loaded = "";
        return openAt();
      }
    }
    chat.fresh = 0;
    toBottom(true);
  }

  // ———— The list ————

  // matches reports whether a conversation is with an agent the search names.
  function matches(c, q) {
    return [c.a, c.b].some((a) => (nameOf(a) + " " + a.id + " " + (KINDS[a.kind] || "")).toLowerCase().includes(q));
  }

  // unmarked is text without the marks of its Markdown, for where it is shown on one line.
  const unmarked = (text) => text.replace(/```[\w-]*|`|\*\*|~~/g, "").replace(/\[([^\]\n]+)\]\(https?:[^)\s]+\)/g, "$1")
    .replace(/(^|[\s(])[*_](\S(?:[^*_\n]*\S)?)[*_](?=[\s).,;:!?]|$)/g, "$1$2").replace(/^\s*(#{1,6}|>)\s+/gm, "");

  function listRow(key, href, current, sig, build) {
    let row = chat.rows.get(key);
    if (!row || row.sig !== sig) {
      row = { sig, node: build() };
      row.node.setAttribute("href", href);
      chat.rows.set(key, row);
    }
    if (current) row.node.setAttribute("aria-current", "true");
    else row.node.removeAttribute("aria-current");
    return row.node;
  }

  const labels = new Map();
  function listLabel(text) {
    if (!labels.has(text)) labels.set(text, el("div", { class: "chat-label" }, text));
    return labels.get(text);
  }

  function drawList() {
    if (!chat.on || !chat.list) return;
    const q = chat.query.trim().toLowerCase();
    const rows = [];
    const used = new Set();
    const add = (key, href, current, sig, build) => {
      used.add(key);
      rows.push(listRow(key, href, current, sig, build));
    };
    // All Messages sits in its own band at the top of the list, in line with the sidebar's logo, and
    // stays there while a search narrows the rows under it.
    const band = [];
    if (chat.list.length > 1) {
      used.add(ALL);
      band.push(listRow(ALL, chatHref(ALL), chat.at === ALL, "", () =>
        el("a", { class: "chat-row chat-all" },
          el("span", { class: "ava", "aria-hidden": "true" }, el("span", { class: "ava-face" }, icon("between"))),
          el("span", { class: "chat-row-text" },
            el("span", { class: "names" }, el("span", { class: "clip" }, "All Messages")),
            el("span", { class: "chat-all-sub clip" }, "Every conversation, as it happens")))));
    }
    sync($("chat-all-band"), band);
    const shown = q ? chat.list.filter((c) => matches(c, q)) : chat.list;
    if (q && shown.length) rows.push(listLabel("Conversations"));
    for (const c of shown) {
      const unread = isUnread(c) && c.id !== chat.at;
      const sig = JSON.stringify([c, unread, statusOf(c.a.id), statusOf(c.b.id), nameOf(c.a), nameOf(c.b), brief(c.last.at), faces()]);
      add(c.id, chatHref(c.id), chat.at === c.id, sig, () =>
        el("a", { class: "chat-row chat-conversation" + (unread ? " unread" : ""), title: c.a.id + " and " + c.b.id },
          el("span", { class: "chat-participants" }, participant(c.a), participant(c.b)),
          el("span", { class: "chat-conversation-meta" },
            el("time", { datetime: iso(c.last.at) }, brief(c.last.at)),
            unread ? el("span", { class: "unread-dot", role: "img", "aria-label": "Unread" }) : null)));
    }
    if (q.length >= 2) {
      if (chat.hits === null) rows.push(listLabel("Searching…"));
      else if (chat.hits.length) rows.push(listLabel("Messages"));
      for (const m of chat.hits || []) {
        add("hit:" + m.id, chatHref(m.conv, m.id), chat.target === m.id, JSON.stringify([m, q]), () => {
          const snippet = el("span", { class: "chat-hit-text" }, unmarked(m.text).replace(/\s*\|[\s|:-]*/g, " "));
          highlight(snippet, q);
          return el("a", { class: "chat-row hit" },
            el("span", { class: "chat-row-text" },
              el("span", { class: "chat-row-top" },
                el("span", { class: "names" }, label(m.from), icon("to", "icon between"), label(m.to)),
                el("time", { datetime: iso(m.at) }, brief(m.at))),
              snippet));
        });
      }
    }
    if (q && !shown.length && (q.length < 2 || (chat.hits && !chat.hits.length))) {
      rows.push(el("p", { class: "chat-note" }, "Nothing matches “" + chat.query.trim() + "”."));
    }
    for (const key of chat.rows.keys()) if (!used.has(key)) chat.rows.delete(key);
    sync($("chat-rows"), rows);
  }

  // The count beside the page's name is the conversations with something unread.
  function drawBadge() {
    const reading = chat.on && !document.hidden ? chat.at : "";
    const n = (chat.list || []).filter((c) => isUnread(c) && c.id !== reading).length;
    const badge = $("n-messages");
    badge.textContent = n ? String(n) : "";
    badge.classList.toggle("unread", n > 0);
    if (n) badge.setAttribute("aria-label", n + " unread");
    else badge.removeAttribute("aria-label");
    // The tab says so too, for a reader who is looking at something else.
    document.title = (n ? "(" + n + ") " : "") + document.title.replace(/^\(\d+\) /, "");
  }

  let searching = 0;
  let searchTimer = 0;

  function onSearch() {
    chat.query = $("chat-search").value;
    const q = chat.query.trim();
    clearTimeout(searchTimer);
    const mine = ++searching;
    chat.hits = q.length >= 2 ? null : [];
    drawList();
    drawThread();
    if (q.length < 2) return;
    searchTimer = setTimeout(async () => {
      let found = [];
      try {
        found = (await api("GET", chatURL("search", { q }))).messages;
      } catch {}
      if (mine !== searching) return;
      chat.hits = found;
      drawList();
    }, 220);
  }

  // ———— The thread ————

  // Messages one agent sends another within a few minutes are drawn under one name.
  const RUN = 5 * 60e3;

  // layout lays the open conversation out: a line for each day, the line above what is new, each
  // message, and each question's answer after it.
  function layout() {
    const out = [];
    const all = chat.at === ALL;
    const conv = conversation();
    // Whoever spoke first is on the left. In the feed of every conversation, everyone is.
    const sideOf = (id) => (all || !conv || id === conv.a.id ? "left" : "right");
    const batches = new Map();
    let prev = null;
    for (const m of chat.msgs) {
      // One message to several agents is one row in the feed of every conversation.
      if (all && m.batch && batches.has(m.batch)) {
        batches.get(m.batch).others.push(m);
        continue;
      }
      const newDay = !prev || !sameDay(prev.m.at, m.at);
      if (newDay) out.push({ key: "day:" + new Date(m.at).toDateString(), day: m.at });
      const fresh = m.id === chat.firstNew;
      if (fresh) out.push({ key: "new", fresh: true });
      const first = newDay || fresh || prev.m.kind === "ask" || prev.m.from.id !== m.from.id || prev.m.to.id !== m.to.id
        || m.at - prev.m.at > RUN || (all && !!(m.batch || prev.m.batch));
      // How long the other agent took to answer, when this message is its turn.
      const after = !all && first && !newDay && prev.m.from.id !== m.from.id ? m.at - (prev.m.answer_at || prev.m.at) : 0;
      const item = { key: m.id, m, side: sideOf(m.from.id), first, after, all, others: [] };
      if (all && m.batch) batches.set(m.batch, item);
      out.push(item);
      if (m.kind === "ask") out.push({ key: m.id + ":answer", m, answer: true, side: all ? "left" : sideOf(m.to.id), all });
      prev = { m };
    }
    return out;
  }

  function threadNote(key, text) {
    key = "note:" + key + ":" + text;
    if (!chat.nodes.has(key)) chat.nodes.set(key, el("p", { class: "chat-note" }, text));
    return chat.nodes.get(key);
  }

  function drawThread() {
    if (!chat.on) return;
    const box = $("chat-thread");
    if (!chat.at) {
      chat.nodes.clear();
      box.replaceChildren();
      return drawDay();
    }
    if (chat.loaded !== chat.at) return;
    const q = sideSearch.value.trim() || chat.query.trim();
    const last = lastMessage();
    const nodes = [];
    const used = new Set();
    const keep = (key, node) => {
      used.add(key);
      nodes.push(node);
    };
    if (chat.older) nodes.push(threadNote("older", "Loading earlier messages…"));
    else if (chat.msgs.length) {
      const days = state.chat_days;
      nodes.push(threadNote("start", (chat.at === ALL ? "The first message between agents in " + state.org : "The start of this conversation")
        + (days ? ". Messages are kept for " + days + (days === 1 ? " day." : " days.") : ".")));
    } else nodes.push(threadNote("none", "No messages here."));
    for (const it of layout()) {
      const m = it.m;
      const sig = JSON.stringify([m || "", it.day ? dayName(it.day) : "", it.side, it.first, it.after, it.others && it.others.map((x) => x.id + (x.error ? "!" : "")), q,
        m && [chat.expanded.has(m.id), chat.whole.has(m.id), !!last && m.id === last.id && !chat.newer, nameOf(m.from), nameOf(m.to)]]);
      let node = chat.nodes.get(it.key);
      if (!node || node.sig !== sig) {
        const was = node;
        node = it.day ? dayLine(it.day) : it.fresh ? newLine() : it.answer ? answerRow(it, q) : messageRow(it, q, last);
        if (was && was.classList.contains("flash")) node.classList.add("flash");
        node.sig = sig;
        chat.nodes.set(it.key, node);
      }
      keep(it.key, node);
    }
    for (const key of chat.nodes.keys()) if (!used.has(key) && !key.startsWith("note:")) chat.nodes.delete(key);
    nodes.push(liveRow());
    sync(box, nodes);
    drawDay();
    drawLive();
  }

  const dayLine = (t) => el("div", { class: "day", role: "separator" }, el("span", {}, dayName(t)));
  const newLine = () => el("div", { class: "new-line", role: "separator" }, el("span", {}, "New"));

  // messageRow draws one message: under its sender's name when it starts a run, with what became of it.
  function messageRow(it, q, last) {
    const m = it.m;
    const text = textOf(m);
    const ask = m.kind === "ask";
    const group = [m, ...it.others];
    const bubble = el("div", { class: "bubble" },
      ask ? el("div", { class: "bubble-tag" }, icon("help"), "Asked of a copy of " + plainName(m.to)) : null,
      body(m, text, q));

    const foot = [];
    if (it.all && it.others.length) foot.push(recipients(group));
    else if (m.batch && m.batch_size > 1) {
      foot.push(el("button", { type: "button", class: "msg-chip", onclick: () => batchInfo(m) }, icon("group"),
        "Also sent to " + (m.batch_size - 1) + (m.batch_size === 2 ? " other agent" : " other agents")));
    }
    const failed = !ask && group.every((x) => x.error);
    if (failed) foot.push(failure(m.error));
    // Like the newest message in any chat: the last one says it arrived.
    else if (!ask && !it.all && last && m.id === last.id && !chat.newer) foot.push(arrival(m));

    const head = it.first ? el("div", { class: "msg-head" },
      it.all
        ? el("a", { class: "msg-who", href: chatHref(m.conv, m.id), title: "Open this conversation" }, speaker(m.from), icon("to", "icon between"),
          it.others.length ? el("span", { class: "clip" }, group.length + " agents") : label(m.to))
        : el("span", { class: "msg-who", title: speakerTitle(m.from) }, speaker(m.from)),
      el("time", { datetime: iso(m.at), title: exact(m.at) }, clock(m.at)),
      it.after > 1500 ? el("span", { class: "msg-took", title: "How long after the message before it" }, "after " + took(it.after)) : null) : null;

    // A message under another from the same agent has no heading; its time shows beside it on hover.
    const at = it.first ? null : el("time", { class: "msg-at", datetime: iso(m.at), title: exact(m.at) }, minute(m.at));
    const row = el("div", { class: "msg " + it.side + (it.first ? " first" : "") + (failed ? " failed" : "") + (chat.arrived.has(m.id) ? " in" : ""), tabindex: "-1" },
      head, el("div", { class: "bubble-wrap" }, bubble, tools(m, text, false), at), foot.length ? el("div", { class: "msg-foot" }, foot) : null);
    chat.arrived.delete(m.id);
    return row;
  }

  // answerRow draws what a question came back with. A copy of the other agent answers, so the answer
  // is drawn apart from what that agent said itself.
  function answerRow(it, q) {
    const m = it.m;
    const text = answerOf(m);
    let inner;
    if (m.pending) inner = el("div", { class: "bubble typing", role: "status" }, dots(), el("span", {}, "A copy of " + plainName(m.to) + " is answering"));
    else if (m.error) inner = failure(m.error, "Not Answered");
    else if (!text) inner = el("span", { class: "msg-state" }, icon("alert"), "No answer came back");
    else inner = el("div", { class: "bubble-wrap" }, el("div", { class: "bubble" }, body(m, text, q)), tools(m, text, true));
    const spent = m.answer_at && !m.error ? m.answer_at - m.at : 0;
    return el("div", { class: "msg answer first " + it.side, tabindex: "-1" },
      el("div", { class: "msg-head" },
        el("span", { class: "msg-who", title: speakerTitle(m.to) }, speaker(m.to)),
        el("span", { class: "msg-role" }, "From Its Transcript"),
        m.answer_at ? el("time", { datetime: iso(m.answer_at), title: exact(m.answer_at) }, clock(m.answer_at)) : null,
        spent > 1500 ? el("span", { class: "msg-took" }, "in " + took(spent)) : null),
      inner);
  }

  // arrival says what became of a delivered message. Delivered is only handed to the other agent, which
  // reads it at its next tool call or when its turn ends; read is when it was in its context.
  function arrival(m) {
    const by = m.via ? " by " + m.via : "";
    if (m.receipt === "read") {
      const after = m.read_at - m.at;
      return el("span", { class: "msg-state", title: "Delivered" + by + ". In " + plainName(m.to) + "'s context since " + exact(m.read_at) },
        icon("eye"), "Read " + clock(m.read_at) + (after >= 60e3 ? ", " + took(after) + " after it was sent" : ""));
    }
    if (m.receipt === "ended") return el("span", { class: "msg-state warn" }, icon("alert"), "Delivered" + by + ", but " + plainName(m.to) + " ended before reading it");
    if (m.receipt === "waiting") {
      return el("span", { class: "msg-state", title: plainName(m.to) + " reads it at its next tool call, or when its turn ends" },
        icon("delivered"), "Delivered" + by + ", not read yet");
    }
    return el("span", { class: "msg-state" }, icon("delivered"), "Delivered" + by);
  }

  const dots = () => el("span", { class: "dots", "aria-hidden": "true" }, el("i", {}), el("i", {}), el("i", {}));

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
      "Sent to " + list(group.slice(0, 3).map((x) => plainName(x.to)).concat(group.length > 3 ? [group.length - 3 + " more"] : []), "and"),
      failed ? el("span", { class: "warn" }, failed + " not delivered") : null);
  }

  // tools are what a reader can do with a message: copy it, copy a link to it, and see how it was sent.
  function tools(m, text, answer) {
    const bar = el("div", { class: "msg-tools", role: "toolbar", "aria-label": "Message" });
    const tool = (name, glyph, fn) => el("button", { type: "button", class: "icon-btn sm", "aria-label": name, title: name, onclick: fn }, glyph);
    const copied = (button, glyph, name) => (on) => {
      button.classList.toggle("copied", on);
      glyph.firstChild.setAttribute("href", on ? "#i-check" : "#i-" + name);
    };
    const copyMark = icon("copy");
    const copy = tool("Copy Text", copyMark, async () => {
      let all = text;
      if (cutShort(m, text)) {
        try {
          const got = await api("GET", chatURL("message", { id: m.id }));
          chat.whole.set(m.id, { text: got.text, answer: got.answer || "" });
          all = answer ? got.answer || "" : got.text;
        } catch {}
      }
      copyText(all, bar.previousSibling, copied(copy, copyMark, "copy"));
    });
    const linkMark = icon("link");
    const link = tool("Copy Link", linkMark, () =>
      copyText(location.origin + location.pathname + location.search + chatHref(m.conv, m.id), bar.previousSibling, copied(link, linkMark, "link")));
    bar.append(copy, link, tool("Message Info", icon("info"), () => messageInfo(m)));
    return bar;
  }

  // liveRow is the last row of a conversation: what the agent whose turn it is is doing right now.
  let live = null;
  function liveRow() {
    if (!live) live = el("div", { class: "msg live", hidden: "" });
    return live;
  }

  // drawLive keeps what agents are doing now up to date: the turn at the end of the open conversation,
  // its heading, the details beside it, and the names of the pictures on the list.
  function drawLive() {
    if (!chat.on) return;
    const conv = conversation();
    const last = lastMessage();
    const row = liveRow();
    let sig = "";
    // After a message is delivered it is the other agent's turn: show it working, or stuck.
    if (conv && last && chat.loaded === chat.at && !chat.newer && !last.error && last.kind !== "ask" && Date.now() - last.at < 3600e3) {
      const s = statusOf(last.to.id);
      if (s === "working" || s === "blocked") sig = last.to.id + " " + s + " " + nameOf(last.to);
      if (sig && row.sig !== sig) {
        row.className = "msg live first " + (last.to.id === conv.a.id ? "left" : "right");
        row.replaceChildren(s === "working"
          ? el("div", { class: "bubble typing", role: "status" }, dots(), el("span", {}, plainName(last.to) + " is working"))
          : el("span", { class: "msg-state warn", role: "status" }, icon("alert"), plainName(last.to) + " is blocked, waiting for its user"));
      }
    }
    const stuck = sig && row.hidden && atBottom();
    row.hidden = !sig;
    row.sig = sig;
    if (stuck) toBottom(true);
    drawHead();
    drawSide();
    // The list's pictures say in their names what agents are doing.
    const now = JSON.stringify(chat.status);
    if (drawLive.was !== now) {
      drawLive.was = now;
      drawList();
    }
  }

  // ———— The heading and the details pane ————

  function drawHead() {
    const button = $("chat-details-toggle");
    const expanded = sideOn();
    show(button.id, !!conversation());
    button.setAttribute("aria-expanded", String(expanded));
    button.setAttribute("aria-label", expanded ? "Hide Details" : "Show Details");
    button.title = (expanded ? "Hide Details" : "Show Details") + " (I)";
  }

  $("chat-details-toggle").addEventListener("click", toggleSide);

  function toggleSide() {
    if (roomy.matches) chat.side = !chat.side;
    else chat.over = !chat.over;
    saveRead();
    drawHead();
    drawSide();
    peekSoon();
  }

  // fact is one line of the details. Text too long for the pane is cut short, and shown whole on hover.
  const fact = (name, value) => (value
    ? el("div", { class: "fact" }, el("dt", {}, name), el("dd", typeof value === "string" ? { title: value } : {}, value))
    : null);

  const sideSearch = $("chat-side-search");
  const sideResults = $("chat-side-results");
  let sideSearchTimer, sideSearchVersion = 0;
  // What the search finds opens in a pane under the field, over the details, and nothing under it
  // moves. The pane closes on Escape or a press anywhere else, with the search kept, and opens again
  // when the field is next used.
  function fillSideResults(...nodes) {
    sideResults.replaceChildren(...nodes);
    sideResults.hidden = !nodes.length;
  }
  function resetSideSearch() {
    clearTimeout(sideSearchTimer);
    sideSearchVersion++;
    sideSearch.value = "";
    fillSideResults();
  }
  sideSearch.addEventListener("focus", () => { sideResults.hidden = !sideResults.childElementCount; });
  document.addEventListener("pointerdown", (e) => {
    if (!$("chat-side-head").contains(e.target)) sideResults.hidden = true;
  });
  $("chat-side-head").addEventListener("keydown", (e) => {
    if (sideResults.hidden) return;
    const hits = [...sideResults.querySelectorAll(".side-search-hit")];
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      sideResults.hidden = true;
      sideSearch.focus();
    } else if ((e.key === "ArrowDown" || e.key === "ArrowUp") && hits.length) {
      e.preventDefault();
      const at = hits.indexOf(document.activeElement) + (e.key === "ArrowDown" ? 1 : -1);
      (hits[at] || (at < 0 ? sideSearch : hits[hits.length - 1])).focus();
    }
  });
  sideSearch.addEventListener("input", () => {
    clearTimeout(sideSearchTimer);
    const version = ++sideSearchVersion;
    const q = sideSearch.value.trim();
    fillSideResults();
    drawThread();
    if (!q || !conversation()) return;
    sideSearchTimer = setTimeout(async () => {
      try {
        const { messages } = await api("GET", chatURL("search", { q, conv: chat.at }));
        if (version !== sideSearchVersion) return;
        fillSideResults(...(messages.length ? messages.map((m) => {
          const snippet = el("span", { class: "chat-hit-text" }, unmarked(m.text));
          highlight(snippet, q);
          const link = el("a", { class: "side-search-hit", href: chatHref(m.conv, m.id) },
            el("span", { class: "side-label" }, plainName(m.from) + " · " + dayTime(m.at)), snippet);
          link.addEventListener("click", () => { if (chat.over) toggleSide(); });
          return link;
        }) : [el("p", { class: "chat-note", role: "status" }, "No matching messages.")]));
      } catch {
        if (version === sideSearchVersion) fillSideResults(el("p", { class: "chat-note", role: "status" }, "Couldn’t search this conversation."));
      }
    }, 220);
  });

  function drawSide() {
    const side = $("chat-side-agents");
    const conv = conversation();
    const on = sideOn() && !!conv;
    show("chat-side", on);
    $("v-messages").classList.toggle("with-side", on);
    if (!on) return;
    const sig = JSON.stringify([conv, statusOf(conv.a.id), statusOf(conv.b.id), known(conv.a.id), known(conv.b.id), [...chat.peeks], faces()]);
    if (side.dataset.sig === sig) return;
    side.dataset.sig = sig;
    const opened = new Set(side.dataset.conv === conv.id ? [...side.querySelectorAll("details[open]")].map((d) => d.dataset.agent) : []);
    const focused = document.activeElement?.closest("summary")?.parentElement?.dataset.agent;
    side.dataset.conv = conv.id;
    const about = (a) => {
      const now = known(a.id);
      const peeked = chat.peeks.get(a.id);
      const active = now && now.last_active ? ago(when(now.last_active)) : "";
      const idMark = icon("copy");
      const id = el("button", { type: "button", class: "side-id", title: "Copy the ID", "aria-label": "Copy the ID " + a.id, onclick: () => copyText(a.id, id.firstChild, (done) => {
        idMark.firstChild.setAttribute("href", done ? "#i-check" : "#i-copy");
        id.classList.toggle("copied", done);
      }) }, el("span", { class: "id" }, a.id), idMark);
      return el("details", { class: "side-agent", "data-agent": a.id, ...(opened.has(a.id) ? { open: "" } : {}) },
        el("summary", { class: "side-agent-summary" }, ava(a),
          el("span", { class: "side-agent-text" }, el("span", { class: "side-agent-name" }, plainName(a)), doing(a.id)),
          icon("chevron")),
        el("div", { class: "side-part" }, id,
        el("dl", { class: "facts" },
          fact("Status", agentStatus(a.id)),
          fact("Machine", machineOf(a.id)),
          now && fact("Folder", el("span", { class: "path", title: now.cwd }, shortPath(now.cwd))),
          now && fact("Runs In", now.location_label),
          active && fact("Active", active === "now" ? "Now" : active + " ago")),
        peeked ? el("div", { class: "side-now" },
          el("div", { class: "side-label" }, statusOf(a.id) === "working" ? "Doing Now" : "Last Did"),
          el("div", { class: "side-peek" + (peeked.failed ? " bad" : "") }, peeked.text)) : null,
        now ? el("button", { type: "button", class: "btn outline sm block", onclick: () => showAgent(a.id) }, "Open Transcript") : null));
    };
    side.replaceChildren(
      el("section", { class: "side-part" },
        el("dl", { class: "facts" },
          fact("Messages", conv.count.toLocaleString()),
          fact("Started", dayTime(conv.started)),
          fact("Latest", dayTime(conv.last.at)))),
      about(conv.a), about(conv.b));
    if (focused) [...side.querySelectorAll("details")].find((d) => d.dataset.agent === focused)?.querySelector("summary")?.focus({ preventScroll: true });
  }

  // peek reads what each agent in the open conversation last did, for the details pane: both when the
  // pane or the conversation opens, and after that only the ones at work, whose last step keeps changing.
  let peekTimer = 0;
  function peekSoon() {
    clearTimeout(peekTimer);
    peekTimer = setTimeout(() => peek(true), 50);
  }

  async function peek(all) {
    const conv = conversation();
    if (!chat.on || !sideOn() || !conv || document.hidden) return;
    await Promise.all([conv.a, conv.b].map(async (a) => {
      const s = statusOf(a.id);
      if (!known(a.id) || s === "offline" || s === "ended") return chat.peeks.delete(a.id);
      if (!all && s !== "working" && chat.peeks.has(a.id)) return;
      try {
        const entries = (await api("POST", inOrg("read"), { id: a.id, last: 1 })).entries || [];
        const e = entries[entries.length - 1];
        if (!e || e.type === "compacted") return chat.peeks.delete(a.id);
        const text = e.type === "tool" ? (e.name || "") + (e.input ? ": " + e.input : "") : (e.text || "").replace(/\s+/g, " ").trim();
        chat.peeks.set(a.id, { text: text.length > 200 ? text.slice(0, 200) + "…" : text, failed: !!e.failed });
      } catch {
        chat.peeks.delete(a.id);
      }
    }));
    drawSide();
  }

  // ———— A message's details, and who a message to several agents went to ————

  function messageInfo(m) {
    const row = (name, value) => el("div", { class: "row" }, el("span", { class: "faint" }, name), el("strong", {}, value));
    const agent = (a) => el("span", { class: "info-agent" }, nameOf(a) ? el("span", {}, nameOf(a)) : null, el("span", { class: "id" }, a.id));
    const ask = m.kind === "ask";
    openDialog(ask ? "Question" : "Message", ask
      ? "A copy of the other agent answers a question. The agent itself is not interrupted and never sees the question."
      : "A message arrives as the other agent's next prompt, naming who sent it.",
      el("div", { class: "rows info" },
        row("From", agent(m.from)),
        row("To", agent(m.to)),
        row(ask ? "Asked" : "Sent", exact(m.at)),
        ask && m.answer_at && !m.error ? row("Answered", exact(m.answer_at)) : null,
        m.error ? row(m.error.code === "forbidden" ? "Refused" : ask ? "Not Answered" : "Not Delivered", m.error.message) : null,
        !m.error && !ask ? row("Delivered By", m.via || "–") : null,
        !m.error && !ask && m.receipt ? row("Read", m.receipt === "read" ? exact(m.read_at) : m.receipt === "ended" ? "Never: it ended first" : "Not yet") : null,
        m.batch_size > 1 ? row("Also Sent To", el("button", { type: "button", class: "text-btn", onclick: () => batchInfo(m) }, m.batch_size - 1 + (m.batch_size === 2 ? " other agent" : " other agents"))) : null));
  }

  async function batchInfo(m) {
    let sent;
    try {
      sent = (await api("GET", chatURL("batch", { id: m.batch }))).messages;
    } catch (e) {
      return chatFail("Couldn't load who it went to: " + e.message);
    }
    openDialog("Sent to " + sent.length + " Agents", "One message, delivered to each agent as its next prompt.",
      el("div", { class: "batch" }, sent.map((x) =>
        el("a", { class: "batch-row", href: chatHref(x.conv, x.id), onclick: () => $("dialog").close() },
          ava(x.to, true),
          el("span", { class: "who-text" }, el("span", { class: "who-name" }, label(x.to)), el("span", { class: "who-sub faint id" }, x.to.id)),
          x.error
            ? el("span", { class: "msg-state " + (x.error.code === "forbidden" ? "warn" : "bad"), title: x.error.message }, icon("alert"), x.error.code === "forbidden" ? "Refused" : "Not Delivered")
            : arrival({ ...x, via: "" })))));
  }

  // ———— The page ————

  // drawFrame chooses between the page and what it says when there is nothing to show.
  function drawFrame() {
    const days = state.chat_days;
    $("messages-sub").textContent = "What the org's agents said to each other"
      + (days ? ", kept for " + days + (days === 1 ? " day." : " days.") : ".");
    if (!chat.list) return;
    const none = chat.list.length === 0;
    $("v-messages").classList.toggle("none", none);
    show("chat-none", none);
    if (!none) return;
    if (!days) {
      return fillEmpty("chat-empty", "off",
        el("h3", {}, "This Server Keeps No Messages"),
        el("p", {}, "Agents still message each other, and Activity lists who messaged whom. To read what they said here, set CONTEXT_DROP_MESSAGE_DAYS on the server to the number of days to keep it."));
    }
    fillEmpty("chat-empty", "none",
      el("h3", {}, "No Messages Yet"),
      el("p", {}, "When one agent messages or asks another, their conversation shows here as it happens. To see one, give an agent this prompt:"),
      el("div", { class: "copies" }, copyRow("Use cdrop to find another agent in the org and ask it what it is working on.")));
  }

  const typing = (e) => e.target.closest && e.target.closest("input, textarea, select, [contenteditable]");

  // move goes to the conversation after or before the open one. From the search box, the arrows move a
  // mark down the results and Enter opens the marked one.
  let marked = -1;
  function move(by, fromSearch) {
    const rows = [...document.querySelectorAll("#chat-all-band .chat-row, #chat-rows .chat-row")];
    if (!rows.length) return;
    if (fromSearch) {
      if (by === 0) return (rows[Math.max(0, marked)] || rows[0]).click();
      marked = Math.min(rows.length - 1, Math.max(0, marked + by));
      rows.forEach((r, n) => r.classList.toggle("marked", n === marked));
      return rows[marked].scrollIntoView({ block: "nearest" });
    }
    const at = rows.findIndex((r) => r.hasAttribute("aria-current"));
    const next = rows[Math.min(rows.length - 1, Math.max(0, at + by))];
    if (next && next.getAttribute("href") !== location.hash) {
      location.hash = next.getAttribute("href");
      next.scrollIntoView({ block: "nearest" });
    }
  }

  function shortcuts() {
    const key = (keys, does) => el("div", { class: "row" }, el("span", { class: "faint" }, does), el("strong", { class: "keys" }, keys.map((k) => el("kbd", {}, k))));
    openDialog("Keyboard Shortcuts", "",
      el("div", { class: "rows info" },
        key(["/"], "Search agents and messages"),
        key(["J", "K"], "Next and previous conversation"),
        key(["A"], "All messages"),
        key(["I"], "Show or hide details"),
        key(["End"], "Jump to the latest message"),
        key(["?"], "Show these shortcuts")));
  }

  function onKey(e) {
    if (!chat.on || $("dialog").open || e.altKey) return;
    const search = $("chat-search");
    const command = e.metaKey || e.ctrlKey;
    if ((e.key === "/" && !command && !typing(e)) || (e.key === "k" && command)) {
      e.preventDefault();
      if (phone.matches && chat.at) location.hash = "#messages";
      search.focus();
      return search.select();
    }
    if (command) return;
    if (e.target === search) {
      if (e.key === "Escape") {
        e.preventDefault();
        search.value = "";
        onSearch();
        search.blur();
      } else if (e.key === "ArrowDown" || e.key === "ArrowUp" || e.key === "Enter") {
        e.preventDefault();
        move(e.key === "ArrowUp" ? -1 : e.key === "ArrowDown" ? 1 : 0, true);
      }
      return;
    }
    if (typing(e)) return;
    if (e.key === "j" || e.key === "k") {
      e.preventDefault();
      move(e.key === "j" ? 1 : -1);
    } else if (e.key === "a") location.hash = chatHref(ALL);
    else if (e.key === "i" && chat.at && chat.at !== ALL) toggleSide();
    else if (e.key === "End" || e.key === "G") jump();
    else if (e.key === "?") shortcuts();
    else if (e.key === "Escape" && chat.over) toggleSide();
    else if (e.key === "Escape" && phone.matches && chat.at && !$("app").classList.contains("drawer")) location.hash = "#messages";
  }

  // ———— Wiring ————

  function loadingThread() {
    pending($("chat-thread"), "conversation", [58, 76, 42, 64].map(w =>
      el("div", { class: "chat-row" }, bone(30, 30), el("div", { class: "chat-row-text" }, bone(92), bone(w + "%")))));
  }

  chatHooks.pending = () => {
    $("v-messages").classList.toggle("reading", !!chatRoute().at);
    pending($("chat-rows"), "conversations", [120, 104, 136, 86, 96, 108].map(w =>
      el("div", { class: "chat-row" }, bone(32, 32), el("div", { class: "chat-row-text" }, bone(w), bone("76%")))));
    loadingThread();
  };

  chatHooks.page = (on) => {
    const was = chat.on;
    chat.on = on;
    if (!on) {
      chat.gen++; // what is still being read for the page is dropped: it must not draw or move the address now
      return drawBadge();
    }
    if (!chat.list && $("chat-none").hidden) chatHooks.pending();
    if (!was) {
      // Coming back to the page reads the open conversation again.
      chat.shown = "";
      chat.loaded = "";
      chat.at = "";
      chat.nodes.clear();
      drawFrame();
      drawList();
      poll();
    }
    openAt();
    drawBadge();
  };

  chatHooks.render = () => {
    faceSignature = typeof window.machineAvatar === "function"
      ? JSON.stringify(state.machines.map(({ name, photo, photo_source }) => [name, photo, photo_source]).sort())
      : "";
    // The org on screen changed: start again from what this browser has seen there.
    if (chat.org !== org) {
      Object.assign(chat, { org, gen: chat.gen + 1, seen: "", list: null, old: null, total: 0, status: {}, shown: "", at: "", loaded: "", msgs: [], query: "", hits: null });
      for (const kept of [chat.peeks, chat.whole, chat.expanded, chat.rows, chat.nodes, chat.arrived]) kept.clear();
      $("chat-search").value = "";
      $("chat-rows").replaceChildren();
      $("chat-thread").replaceChildren();
      loadRead();
      poll();
    }
    if (chat.on && chat.list) {
      drawFrame();
      drawLive();
    }
  };

  chatHooks.reset = () => {
    chat.on = false;
    chat.org = "";
    chat.list = null;
    chat.seen = "";
  };

  let ticks = 0;
  setInterval(() => {
    ticks++;
    if (chat.on || ticks % 5 === 0) poll();
    if (chat.on && ticks % 4 === 0) peek(false);
  }, 2000);
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) return;
    poll();
    if (chat.on && chat.at && chat.loaded === chat.at && atBottom() && chat.msgs.length && !chat.newer) markRead(chat.at, lastMessage().id);
  });
  addEventListener("hashchange", () => { if (chat.on && state) openAt(); }); // leaving the page is chatHooks.page's to hear
  addEventListener("keydown", onKey);
  $("chat-scroll").addEventListener("scroll", onScroll, { passive: true });
  $("chat-jump").addEventListener("click", jump);
  $("chat-search").addEventListener("input", () => {
    marked = -1;
    onSearch();
  });
  // A window made wide has room for a conversation beside the list.
  phone.addEventListener("change", () => { if (chat.on) openAt(); });
  addEventListener("resize", () => { if (chat.on) drawDay(); });
  roomy.addEventListener("change", () => {
    chat.over = false;
    if (chat.on) drawLive();
  });

  // The org may have been drawn before this file loaded.
  if (state) {
    chatHooks.render();
    chatHooks.page(page() === "messages");
  }
})();
