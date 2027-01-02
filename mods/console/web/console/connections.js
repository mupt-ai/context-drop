import { el, icon } from "../shared/dom.js";

// Only the native provider bundles implement the shared authorization and message contract.
const providers = [
  { name: "github", title: "GitHub", target: "Issue or pull request (owner/repo#number)" },
  { name: "slack", title: "Slack", target: "Channel ID" },
  { name: "linear", title: "Linear", target: "Issue ID" },
];

const providerHash = name => "#connections/" + name;
const isConnections = hash => /^#connections(?:[/?]|$)/.test(hash);
const hasProvider = (methods, name) => methods.some(m => !m.event && m.name.startsWith(name + "."));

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
  if (ctx.page === "mods") return mods(ctx, button);
  await connections(ctx, button);
}

async function connections(ctx, button) {
  const panel = ctx.root.querySelector("#integrations");
  const empty = ctx.root.querySelector("#conn-empty");
  const visible = providers.filter(p => hasProvider(ctx.methods, p.name));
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
    const hash = providerHash(provider.name);
    const pick = button("conn-pick", [mark(), el("span", { class: "clip" }, provider.title), el("span", { class: "dot" }), state], () => {
      if (window.navigation) window.location.hash = hash;
      else {
        // Without interception, changing the fragment normally would remount
        // the shell. Keep the panel and make its address reloadable instead.
        window.history.replaceState(window.history.state, "", hash);
        selectRoute();
      }
    });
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
    return { hash, pick, body };
  });
  function selectRoute() {
    // Unknown, hidden and malformed suffixes use the normal first visible panel.
    const index = Math.max(0, views.findIndex(view => view.hash === window.location.hash));
    views.forEach(({ pick, body }, i) => {
      body.hidden = i !== index;
      if (i === index) pick.setAttribute("aria-current", "true");
      else pick.removeAttribute("aria-current");
    });
  }
  selectRoute();
  // Handle same-page fragment navigation before it can dispatch hashchange
  // and make the shell discard drafts or abort requests. Leave page exits alone.
  window.navigation?.addEventListener("navigate", event => {
    if (!event.canIntercept || !event.hashChange || !event.destination.sameDocument ||
        !isConnections(new URL(event.destination.url).hash)) return;
    event.intercept({ focusReset: "manual", scroll: "manual", handler: selectRoute });
  }, { signal: ctx.signal });
}

function controls(ctx, button, provider, body, status, render) {
  const { name, title } = provider;
  const has = method => ctx.has(name + "." + method);
  const invoke = (method, input) => ctx.invoke(name + "." + method, input);
  function command(cls, label, run) {
    return button("btn sm " + cls, label, async () => {
      const fields = body.querySelectorAll("button, input, textarea, select");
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
  const account = status?.account;
  const linear = name === "linear" && account;
  const canEdit = linear && has("update_issue");
  const canInspect = name === "github" && (has("read_pr") || has("watch_pr"));
  const target = el("input", { class: "input", type: "text", autocomplete: "off" });
  const needsTarget = has("read") || has("send") || canEdit || canInspect || canBrowse || canReact;
  if (linear && has("search")) body.append(linearSearch(ctx, command, invoke, account, needsTarget && target));
  if (needsTarget) {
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
    if (!slack) target.addEventListener("input", () => result.replaceChildren());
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
      canInspect && pullRequests(ctx, command, invoke, has, account, target),
      canEdit && linearEditor(ctx, command, invoke, account, target),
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

function linearSearch(ctx, command, invoke, account, target) {
  const query = el("input", { class: "input", type: "search", autocomplete: "off" });
  const results = el("div", { class: "conn-block conn-line", role: "status" });
  query.addEventListener("input", () => results.replaceChildren());
  async function search(cursor) {
    const term = query.value.trim();
    if (!term || new TextEncoder().encode(term).length > 512) throw new Error("Enter a search query of up to 512 bytes.");
    const page = await invoke("search", { account, query: term, cursor });
    if (ctx.signal.aborted) return;
    results.replaceChildren(...page.issues.map(issue => el("div", { class: "conn-acts" },
      el("strong", {}, issue.identifier), issue.title,
      target ? command("outline", "Use " + issue.identifier, () => {
        if (target.value !== issue.id) {
          target.value = issue.id;
          target.dispatchEvent(new Event("input"));
        }
      }) : el("code", {}, issue.id),
      /^https:\/\/linear\.app\//i.test(issue.url) && el("a", { href: issue.url, target: "_blank", rel: "noopener noreferrer" }, "Open in Linear"))));
    if (!page.issues.length) results.textContent = "No issues on this page.";
    if (page.cursor) results.append(command("outline", "Next Page", () => search(page.cursor)));
  }
  return el("div", { class: "conn-block conn-form" }, el("label", { class: "field left" }, "Search Linear", query),
    el("div", { class: "conn-acts" }, command("outline", "Search Issues", () => search())), results);
}

function linearEditor(ctx, command, invoke, account, target) {
  const title = el("input", { class: "input", autocomplete: "off" });
  const description = el("textarea", { class: "input", rows: 4, autocomplete: "off" });
  const clear = el("input", { type: "checkbox" });
  const notice = el("div", { class: "conn-line", role: "status" });
  function reset() {
    title.value = description.value = notice.textContent = "";
    clear.checked = false;
  }
  // Never carry a replacement or a destructive clear across issues.
  target.addEventListener("input", reset);
  const save = command("primary", "Update Issue", async () => {
    const id = target.value.trim();
    if (!/^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/.test(id)) throw new Error("Select an issue or enter its lowercase UUID.");
    const bytes = new TextEncoder();
    const patch = {};
    if (title.value) {
      if (!title.value.trim() || bytes.encode(title.value).length > 255) throw new Error("Enter a nonblank title of up to 255 bytes.");
      patch.title = title.value;
    }
    if (description.value && clear.checked) throw new Error("Choose either a new description or Clear description.");
    if (bytes.encode(description.value).length > 65536) throw new Error("Description exceeds 65536 bytes.");
    if (description.value || clear.checked) patch.description = description.value;
    if (!Object.keys(patch).length) throw new Error("Choose a change first.");
    const edits = [patch.title && "replace title", clear.checked ? "CLEAR description" : patch.description && "replace description"];
    if (!window.confirm(`Update Linear issue ${id} in ${account}: ${edits.filter(Boolean).join(" and ")}?`)) return;
    await invoke("update_issue", { account, target: id, ...patch, confirm: true });
    if (ctx.signal.aborted) return;
    reset();
    notice.textContent = "Updated " + id;
  });
  return el("details", { class: "conn-repos" }, el("summary", {}, "Edit Issue"),
    el("p", { class: "conn-line" }, "Leave fields blank to keep their current values. Changing the issue resets this draft."),
    el("label", { class: "field left" }, "New title", title),
    el("label", { class: "field left" }, "New description", description),
    el("div", { class: "conn-acts" }, el("label", {}, clear, " Clear description"), save), notice);
}

function pullRequests(ctx, command, invoke, has, account, target) {
  const controls = el("div", { class: "conn-acts" });
  const result = el("div", { class: "conn-block conn-line", role: "status" });
  const reset = () => result.replaceChildren();
  target.addEventListener("input", reset);
  function request() {
    const id = target.value.trim();
    if (!/^[A-Za-z0-9-]+\/[\w.-]+#[1-9]\d*$/.test(id)) throw new Error("Enter a pull request as owner/repo#number.");
    return { account, target: id };
  }
  if (has("read_pr")) {
    const views = { metadata: "Overview", reviews: "Reviews", review_comments: "Review comments", comments: "Conversation", commits: "Commits", diff: "Changed files", checks: "Checks" };
    const select = el("select", { class: "input", "aria-label": "Pull request view", onchange: reset },
      Object.entries(views).map(([value, label]) => el("option", { value }, label)));
    async function read(input) {
      const { data } = await invoke("read_pr", input);
      if (ctx.signal.aborted) return;
      const { item } = data;
      const { view, page = 1 } = input;
      result.replaceChildren(el("strong", {}, input.target, " · ", item.title),
        el("p", {}, [item.merged ? "merged" : item.state, item.draft && "draft", item.user?.login, item.head.sha].filter(Boolean).join(" · ")));
      if (view === "metadata") {
        result.append(el("p", {}, item.head.label, " → ", item.base?.label), el("p", {}, item.body));
        return;
      }
      const entries = data[view];
      result.append(el("strong", {}, `${views[view]} · Page ${page}`), entries.length ? "" : "No entries on this page.");
      for (const entry of entries) result.append(pullEntry(view, entry));
      const move = page => read({ ...input, page, sha: input.sha || item.head.sha });
      result.append(el("div", { class: "conn-acts" },
        page > 1 && command("outline", "Previous Page", () => move(page - 1)),
        entries.length === 20 && page < 10000 && command("outline", "Next Page", () => move(page + 1))));
    }
    controls.append(select, command("outline", "Read Pull Request", () => read({ ...request(), view: select.value })));
  }
  if (has("watch_pr")) controls.append(command("outline", "Check PR Status", async () => {
    const input = request();
    const { data } = await invoke("watch_pr", input);
    if (!ctx.signal.aborted) result.textContent = [input.target, data.state, `CI: ${data.ci}`, data.reason, data.sha].filter(Boolean).join(" · ");
  }));
  return el("div", { class: "conn-block" }, controls, result);
}

function pullEntry(view, entry) {
  if (view === "diff") return el("details", { class: "md-code" }, el("summary", {}, `${entry.filename} · ${entry.status} +${entry.additions} −${entry.deletions}`),
    el("pre", {}, entry.patch || "Patch unavailable."));
  if (view === "checks") return el("p", {}, entry.name, " · ", entry.conclusion || entry.status);
  if (view === "commits") return el("p", {}, el("code", {}, entry.sha), " ", entry.commit?.message);
  return el("p", {}, el("strong", {}, [entry.user?.login, entry.state, entry.path, entry.line, entry.submitted_at || entry.created_at].filter(Boolean).join(" · ")), " ", entry.body);
}

const inputFieldLimit = 24;
const inputTextLimit = 160;
const clipInput = text => text.length > inputTextLimit ? text.slice(0, inputTextLimit) + "…" : text;
const schemaObject = value => value !== null && typeof value === "object" && !Array.isArray(value);

function inputType(schema) {
  const type = schema?.type;
  if (typeof type === "string" && type) return clipInput(type);
  if (Array.isArray(type)) {
    const types = type.slice(0, 7).filter(t => typeof t === "string" && t).map(clipInput);
    if (types.length) return clipInput(types.join(" | ") + (type.length > 7 ? " | …" : ""));
  }
  return "Not specified";
}

function defaultPreview(value, depth = 0) {
  if (typeof value === "string") {
    return clipInput(JSON.stringify(value.slice(0, inputTextLimit)) + (value.length > inputTextLimit ? "…" : ""));
  }
  if (value === null || typeof value !== "object") return JSON.stringify(value);
  const array = Array.isArray(value);
  const keys = array ? null : Object.keys(value);
  const size = array ? value.length : keys.length;
  const limit = Math.min(size, depth < 3 ? 4 : 0);
  const items = [];
  for (let i = 0; i < limit; i++) {
    items.push(array ? defaultPreview(value[i], depth + 1)
      : defaultPreview(keys[i]) + ":" + defaultPreview(value[keys[i]], depth + 1));
  }
  if (limit < size) items.push("…");
  return clipInput((array ? "[" : "{") + items.join(",") + (array ? "]" : "}"));
}

function commandInputs(schema) {
  const properties = schemaObject(schema?.properties) ? schema.properties : {};
  const fields = Object.keys(properties);
  const documentedDefault = field => schemaObject(field) && Object.hasOwn(field, "default")
    ? el("code", {}, defaultPreview(field.default)) : "Not specified";
  if (!fields.length) return el("div", { class: "mod-input-note" },
    el("p", {}, "No named input fields declared."),
    el("p", {}, "Type: ", inputType(schema), " · Default: ", documentedDefault(schema)));
  const required = new Set(Array.isArray(schema.required) ? schema.required : []);
  return el("div", { class: "mod-input" },
    el("table", {}, el("caption", {}, "Top-level input fields"),
      el("thead", {}, el("tr", {}, ["Field", "Type", "Default"].map(label => el("th", { scope: "col" }, label)))),
      el("tbody", {}, fields.slice(0, inputFieldLimit).map(name => el("tr", {},
        el("th", { scope: "row" }, el("code", {}, name ? clipInput(name) : '\"\"'),
          required.has(name) && el("span", { class: "mod-required" }, "Required")),
        el("td", {}, inputType(properties[name])), el("td", {}, documentedDefault(properties[name])))))),
    fields.length > inputFieldLimit && el("p", { class: "mod-input-note" }, `Showing the first ${inputFieldLimit} fields.`));
}

function commandDetail(method) {
  const entry = el("details", { class: "mod-command" },
    el("summary", {}, el("code", {}, method.name), method.description && el("span", {}, method.description)));
  // Build the preview only when this disclosure is opened.
  entry.addEventListener("toggle", function render() {
    if (!entry.open) return;
    entry.removeEventListener("toggle", render);
    entry.append(commandInputs(method.input));
  });
  return entry;
}

function mods(ctx, button) {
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
  const entry = window.history.state?.modsCatalog;
  let sort = entry?.sort === "count" ? "count" : "name", descending = entry?.descending === true;
  function remember(focus) {
    window.history.replaceState({ ...window.history.state, modsCatalog: { sort, descending, focus } }, "");
  }
  function navigate(hash, focus) {
    // Let the shell handle hashchange (including sidebar selection). Attach the
    // list's presentation state to this history entry, not to other visits.
    window.location.hash = hash;
    if (window.location.hash === hash) remember(focus);
  }
  function heading(key, text) {
    const head = button("th-sort", text, () => {
      descending = sort === key ? !descending : key === "count";
      sort = key;
      remember(entry?.focus);
      draw();
    });
    head.dataset.sort = key;
    return el("th", { class: key === "count" ? "num" : "" }, head);
  }
  const byName = heading("name", "Mod"), byCount = heading("count", "Available");
  panel.querySelector("thead tr").replaceChildren(byName, el("th", {}, "Can"), byCount);
  function draw(focus) {
    let target;
    byName.removeAttribute("aria-sort");
    byCount.removeAttribute("aria-sort");
    (sort === "name" ? byName : byCount).setAttribute("aria-sort", descending ? "descending" : "ascending");
    const sorted = [...groups].sort(([a, left], [b, right]) => {
      const diff = sort === "name" ? a.localeCompare(b) : left.length - right.length;
      return (descending ? -diff : diff) || a.localeCompare(b);
    });
    rows.replaceChildren(...sorted.map(([name, methods]) => {
      const hash = "#mods/" + name;
      const title = el("a", { class: "mod-title", href: hash }, name);
      if (name === focus) target = title;
      const commands = methods.filter(m => !m.event).length;
      const chips = [commands && (commands === 1 ? "Command" : "Commands"), methods.length > commands && "Events"].filter(Boolean);
      return el("tr", { class: "mod-row", onclick: event => {
        // Retain native link behavior for modified clicks and new tabs.
        if (event.defaultPrevented || event.button !== 0 || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
        event.preventDefault();
        remember(name);
        navigate(hash);
      } },
        el("td", { class: "mod-main" }, title, el("p", { class: "muted" }, methods.slice(0, 3).map(m => m.name.slice(name.length + 1)).join(", ") + (methods.length > 3 ? "…" : ""))),
        el("td", {}, el("div", { class: "mod-can" }, chips.map(label => el("span", { class: "chip" }, label)))),
        el("td", { class: "mod-used num" }, methods.length));
    }));
    target?.focus();
  }
  function open(name, methods) {
    const back = button("back", icon("chevron-left"), () => navigate("#mods", name));
    back.setAttribute("aria-label", "Back to Mods");
    const isProvider = providers.some(p => p.name === name) && hasProvider(methods, name);
    detail.replaceChildren(el("div", { class: "page-head" },
      el("div", { class: "heading" }, back, el("h1", {}, name)),
      ctx.pins?.control(ctx, button, name),
      isProvider && button("btn outline sm", "Extensions", () => { window.location.hash = providerHash(name); })));
    for (const event of [false, true]) {
      const entries = methods.filter(m => !!m.event === event);
      if (!entries.length) continue;
      detail.append(el("div", { class: "section" }, el("div", { class: "heading" }, el("h2", {}, event ? "Events" : "Commands")),
        el("div", { class: "panel" }, event
          ? el("table", { class: "mod-params" }, el("tbody", {}, entries.map(m =>
              el("tr", {}, el("td", {}, el("code", {}, m.name)), el("td", {}, m.description)))))
          : entries.map(commandDetail))));
    }
    list.hidden = true;
    detail.hidden = false;
    back.focus();
  }
  const name = window.location.hash.slice("#mods/".length);
  if (window.location.hash.startsWith("#mods/") && groups.has(name)) open(name, groups.get(name));
  else draw(entry?.focus);
}
