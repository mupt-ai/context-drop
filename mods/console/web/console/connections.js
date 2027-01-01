import { el, icon } from "../shared/dom.js";

// Only the native provider bundles implement the shared authorization and message contract.
const providers = [
  { name: "github", title: "GitHub", target: "Issue or pull request (owner/repo#number)" },
  { name: "slack", title: "Slack", target: "Channel ID" },
  { name: "linear", title: "Linear", target: "Issue ID" },
];

export async function mount(ctx) {
  if (ctx.signal.aborted) return;
  const actions = new WeakMap();
  function action(node, run) {
    actions.set(node, run);
    node.setAttribute("data-action", "");
    return node;
  }
  ctx.root.addEventListener("click", async (event) => {
    const node = event.target.closest("[data-action]");
    const run = actions.get(node);
    if (!run || node.disabled) return;
    event.preventDefault();
    try {
      await run();
    } catch (error) {
      if (!ctx.signal.aborted) ctx.error(error);
    }
  }, { signal: ctx.signal });
  const button = (cls, label, run) => action(el("button", { type: "button", class: cls }, label), run);
  if (ctx.page === "mods") return mods(ctx, button, action);
  await connections(ctx, button);
}

async function connections(ctx, button) {
  const panel = ctx.root.querySelector("#integrations");
  const empty = ctx.root.querySelector("#conn-empty");
  const visible = providers.filter(p => ctx.methods.some(m => !m.event && m.name.startsWith(p.name + ".")));
  ctx.count(ctx.page, visible.length);
  panel.hidden = !visible.length;
  empty.hidden = !!visible.length;
  panel.replaceChildren();
  if (!visible.length) {
    empty.replaceChildren(el("h3", {}, "No Extensions Available"),
      el("p", {}, "Ask an owner to enable GitHub, Slack or Linear and grant you access."));
    return;
  }

  const nav = el("nav", { class: "conn-list", "aria-label": "Extensions" });
  const loading = el("div", { class: "conn-open", role: "status" }, "Checking connections…");
  panel.append(nav, loading);
  // Discard drafts and one-time authorization links when leaving the page.
  ctx.signal.addEventListener("abort", () => panel.replaceChildren(), { once: true });
  const statuses = await Promise.all(visible.map(p => ctx.has(p.name + ".status") ? ctx.invoke(p.name + ".status") : null));
  if (ctx.signal.aborted) return;
  loading.remove();
  // Keep unsent drafts and authorization links when switching between providers.
  const views = visible.map((provider, index) => {
    const mark = () => provider.name === "github" ? icon("github", "conn-logo") : icon("plug");
    const state = el("span", { class: "sr-only" });
    const pick = button("conn-pick", [mark(), el("span", { class: "clip" }, provider.title), el("span", { class: "dot" }), state], () => select(index));
    const body = el("div", { class: "conn-open" });
    nav.append(pick);
    panel.append(body);
    function render(status) {
      const connected = status?.connected;
      const label = !status ? "Status unavailable" : connected ? ["Connected", status.account].filter(Boolean).join(" · ") : "Not Connected";
      pick.classList.toggle("on", !!connected);
      state.textContent = label;
      body.replaceChildren(el("div", { class: "conn-top" },
        el("span", { class: "conn-mark" }, mark()),
        el("div", { class: "conn-name" }, el("h2", {}, provider.title),
          el("span", { class: "status st-" + (connected ? "online" : "offline"), role: "status" }, el("span", { class: "dot" }), label))));
      controls(ctx, button, provider, body, status, render);
    }
    render(statuses[index]);
    return { pick, body };
  });
  function select(index) {
    views.forEach(({ pick, body }, i) => {
      body.hidden = i !== index;
      if (i === index) pick.setAttribute("aria-current", "true");
      else pick.removeAttribute("aria-current");
    });
  }
  select(0);
}

function controls(ctx, button, provider, body, status, render) {
  const { name, title } = provider;
  const has = method => ctx.has(name + "." + method);
  const invoke = (method, input) => ctx.invoke(name + "." + method, input);
  function command(cls, label, run) {
    return button("btn sm " + cls, label, async () => {
      const fields = body.querySelectorAll("button, input, textarea");
      fields.forEach(field => { field.disabled = true; });
      body.setAttribute("aria-busy", "true");
      try {
        await run();
      } finally {
        fields.forEach(field => { field.disabled = false; });
        body.removeAttribute("aria-busy");
      }
    });
  }
  if (!status?.connected) {
    const actions = el("div", { class: "conn-acts" });
    if (has("connect")) {
      // The provider callback finishes outside the console. Leave this tab open for status checks.
      const connect = command("primary", "Connect " + title, async () => {
        const { url } = await invoke("connect");
        if (ctx.signal.aborted) return;
        if (new URL(url).protocol !== "https:") throw new Error("Authorization requires HTTPS.");
        const link = el("a", { class: "btn primary sm", href: url, target: "_blank", rel: "noopener noreferrer" }, "Authorize on " + title);
        actions.querySelector("a")?.remove();
        actions.prepend(link);
        connect.textContent = "Restart";
        link.focus();
      });
      actions.append(connect);
      body.append(el("p", { class: "conn-line" }, has("status") ? "Approve access in a new tab, then return here to check the connection." : "Approve access in a new tab for the whole org."));
    } else if (status) {
      body.append(el("p", { class: "conn-line" }, "Ask an owner to connect " + title + " for this org."));
    }
    const notice = el("p", { class: "conn-line", role: "status" });
    if (has("status")) actions.append(command("outline", "Check Connection", async () => {
      const next = await invoke("status");
      if (ctx.signal.aborted) return;
      if (next.connected) render(next);
      else notice.textContent = "Not connected yet. Finish authorization and check again.";
    }));
    if (actions.childElementCount) body.append(actions, notice);
  }
  if (status && !status.connected) return;
  if (status?.by) body.append(el("p", { class: "conn-line" }, "Connected by " + status.by));
  const slack = name === "slack";
  const canBrowse = slack && (has("thread") || has("history"));
  const canReact = slack && (has("react") || has("unreact") || has("reactions"));
  if (has("read") || has("send") || canBrowse || canReact) {
    const target = el("input", { class: "input", type: "text", autocomplete: "off" });
    const thread = el("input", { class: "input", autocomplete: "off" });
    const ts = el("input", { class: "input", autocomplete: "off" });
    const emoji = el("input", { class: "input", autocomplete: "off", placeholder: "eyes" });
    const message = el("textarea", { class: "input", rows: 4 });
    const result = el("div", { class: "conn-line", role: "status" });
    const buttons = el("div", { class: "conn-acts" });
    const destination = () => {
      if (!target.value.trim()) throw new Error("Enter a destination first.");
      return target.value.trim();
    };
    if (has("read")) buttons.append(command("outline", name === "slack" ? "Read Channel" : "Read Issue", async () => {
      const item = await invoke("read", { target: destination() });
      if (ctx.signal.aborted) return;
      result.replaceChildren(el("p", {}, item.text || item.id));
      if (/^https:\/\//i.test(item.url)) result.append(el("a", { href: item.url, target: "_blank", rel: "noopener noreferrer" }, "Open in " + title));
    }));
    const account = status?.account;
    if (canBrowse) {
      async function browse(cursor) {
        const root = thread.value.trim();
        if (!root && !has("history")) throw new Error("Enter the thread root timestamp first.");
        const method = root && has("thread") ? "thread" : "history";
        const page = await invoke(method, { account, target: destination(), thread: root || undefined, cursor });
        if (ctx.signal.aborted) return;
        result.replaceChildren(...page.messages.map(m => el("p", {},
          el("strong", {}, [m.user, m.id].filter(Boolean).join(" · ")), " ", m.text)));
        if (!page.messages.length) result.textContent = "No messages on this page.";
        if (page.cursor) result.append(command("outline", "Next Page", () => browse(page.cursor)));
      }
      buttons.append(command("outline", has("history") ? "Read History" : "Read Thread", () => browse()));
      for (const field of [target, thread]) field.addEventListener("input", () => result.replaceChildren());
    }
    if (canReact) {
      const selected = () => {
        if (!ts.value.trim()) throw new Error("Enter the exact message timestamp first.");
        return { account, target: destination(), ts: ts.value.trim() };
      };
      if (has("reactions")) buttons.append(command("outline", "Read Reactions", async () => {
        const counts = await invoke("reactions", selected());
        if (!ctx.signal.aborted) result.textContent = counts.map(r => `:${r.emoji}: ${r.count}`).join(" · ") || "No reactions.";
      }));
      for (const [method, label] of [["react", "Add Reaction"], ["unreact", "Remove Reaction"]]) {
        if (!has(method)) continue;
        buttons.append(command("outline", label, async () => {
          const input = { ...selected(), emoji: emoji.value.trim() };
          if (!input.emoji) throw new Error("Enter an emoji name first.");
          if (!window.confirm(`${label} :${input.emoji}: on ${input.target} · ${input.ts} as the connected Slack bot?`)) return;
          await invoke(method, input);
          if (!ctx.signal.aborted) result.textContent = `Reaction updated on ${input.target} · ${input.ts}.`;
        }));
      }
    }
    if (has("send")) buttons.append(command("primary", name === "slack" ? "Send Message" : "Post Comment", async () => {
      const to = destination();
      if (!message.value.trim()) throw new Error("Write a message first.");
      const root = slack ? thread.value.trim() : "";
      const where = root ? `${to} · thread ${root}` : to;
      if (!window.confirm(`Post to ${where} on ${title} from the org’s connected account?`)) return;
      const receipt = await invoke("send", { target: to, text: message.value, ...(root && { thread: root }) });
      if (ctx.signal.aborted) return;
      message.value = "";
      result.textContent = "Posted to " + to + (receipt.id ? " · " + receipt.id : "");
    }));
    body.append(el("div", { class: "conn-block conn-form" },
      el("label", { class: "field left" }, provider.target, target),
      (canBrowse || (slack && has("send"))) && el("label", { class: "field left" },
        has("history") ? "Thread root timestamp (blank for channel)" : "Thread root timestamp", thread),
      canReact && el("label", { class: "field left" }, "Message timestamp for reactions", ts),
      canReact && (has("react") || has("unreact")) && el("label", { class: "field left" }, "Emoji name", emoji),
      has("send") && el("label", { class: "field left" }, name === "slack" ? "Message" : "Comment", message), buttons, result));
  }
  if (has("disconnect")) body.append(el("div", { class: "conn-off" }, command("outline danger", "Disconnect " + title, async () => {
    if (!window.confirm(`Disconnect ${title} for the whole org? Agents will lose access and the local inbox and pending authorizations will be cleared. Revoke upstream access separately.`)) return;
    const next = await invoke("disconnect");
    if (!ctx.signal.aborted) render(next);
  })));
}

function mods(ctx, button, action) {
  const find = selector => ctx.root.querySelector(selector);
  const list = find("#mods-list");
  const detail = find("#mod-detail");
  const panel = find("#mods-panel");
  const rows = find("#mods-rows");
  const empty = find("#mods-empty");
  const groups = new Map();
  for (const method of ctx.methods) {
    const name = method.name.split(".")[0];
    if (!groups.has(name)) groups.set(name, []);
    groups.get(name).push(method);
  }
  ctx.count(ctx.page, groups.size);
  list.hidden = false;
  detail.hidden = true;
  detail.replaceChildren();
  find(".page-sub").textContent = "Native mods and the commands and events available to you.";
  panel.hidden = !groups.size;
  empty.hidden = !!groups.size;
  empty.replaceChildren(el("h3", {}, "No Mods Available"), el("p", {}, "Ask an owner for access to this org’s mods."));
  let sort = "name", descending = false;
  function heading(key, text) {
    const head = button("th-sort", text, () => {
      descending = sort === key ? !descending : key === "count";
      sort = key;
      draw();
    });
    head.dataset.sort = key;
    return el("th", { class: key === "count" ? "num" : "" }, head);
  }
  const byName = heading("name", "Mod"), byCount = heading("count", "Available");
  panel.querySelector("thead tr").replaceChildren(byName, el("th", {}, "Can"), byCount);
  function draw() {
    byName.removeAttribute("aria-sort");
    byCount.removeAttribute("aria-sort");
    (sort === "name" ? byName : byCount).setAttribute("aria-sort", descending ? "descending" : "ascending");
    const sorted = [...groups].sort(([a, left], [b, right]) => {
      const diff = sort === "name" ? a.localeCompare(b) : left.length - right.length;
      return (descending ? -diff : diff) || a.localeCompare(b);
    });
    rows.replaceChildren(...sorted.map(([name, methods]) => {
      const title = el("button", { type: "button", class: "mod-title" }, name);
      const commands = methods.filter(m => !m.event).length;
      const chips = [commands && (commands === 1 ? "Command" : "Commands"), methods.length > commands && "Events"].filter(Boolean);
      return action(el("tr", { class: "mod-row" },
        el("td", { class: "mod-main" }, title, el("p", { class: "muted" }, methods.slice(0, 3).map(m => m.name.slice(name.length + 1)).join(", ") + (methods.length > 3 ? "…" : ""))),
        el("td", {}, el("div", { class: "mod-can" }, chips.map(label => el("span", { class: "chip" }, label)))),
        el("td", { class: "mod-used num" }, methods.length)), () => open(name, methods, title));
    }));
  }
  function open(name, methods, title) {
    const back = button("back", icon("chevron-left"), () => {
      detail.hidden = true;
      list.hidden = false;
      title.focus();
    });
    back.setAttribute("aria-label", "Back to Mods");
    const provider = providers.find(p => p.name === name);
    detail.replaceChildren(el("div", { class: "page-head" },
      el("div", { class: "heading" }, back, el("h1", {}, name)),
      provider && button("btn outline sm", "Extensions", () => ctx.go("connections"))));
    for (const event of [false, true]) {
      const entries = methods.filter(m => !!m.event === event);
      if (!entries.length) continue;
      detail.append(el("div", { class: "section" }, el("div", { class: "heading" }, el("h2", {}, event ? "Events" : "Commands")),
        el("div", { class: "panel" }, el("table", { class: "mod-params" }, el("tbody", {}, entries.map(m =>
          el("tr", {}, el("td", {}, el("code", {}, m.name)), el("td", {}, m.description))))))));
    }
    list.hidden = true;
    detail.hidden = false;
    back.focus();
  }
  draw();
}
