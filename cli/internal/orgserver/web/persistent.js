"use strict";

// Persistent Agents: the org's persistent agents in a list, and a page for each with a tab for each part
// of it: its prompt, its model, its computer, each place it hears people (Slack, and whatever the server
// adds), who and what it reaches, and its tools. Everything `cdrop agent` does is done here too: an agent
// is made, changed, and removed. Whoever an agent belongs to changes it (an owner the org's, a person
// their own); everyone else reads it. This loads after app.js and fills in persistentHooks.
(() => {
  const DOCS_PAGE = DOCS + "persistent-agents";
  // What each tool lets an agent do, in a few words, beside the name its model calls it by.
  const TOOLS = {
    message_slack: "Post on Slack", read_slack: "Read Slack", list_agents: "List Agents", read_agent: "Read an Agent",
    message_agent: "Message an Agent", ask_agent: "Ask About an Agent", start_agent: "Start Agents", stop_agent: "Stop Agents",
    list_sessions: "List a Machine's Sessions", agent_messages: "Read Messages Between Agents", message_linear: "Comment on Linear", read_linear: "Read Linear",
    list_mods: "List Mods", call_mod: "Run Mods", bash: "Run Commands on Its Computer", read: "Read Files on Its Computer",
    write: "Write Files on Its Computer", edit: "Edit Files on Its Computer",
  };
  // The tabs every agent has. One for each place it hears people comes between them, as the server lists them.
  const FIRST = [["overview", "Overview"], ["prompt", "Prompt"], ["model", "Model"], ["computer", "Computer"]];
  const LAST = [["access", "Access"], ["tools", "Tools"]];

  let list = null; // what the server last said: the agents, and what any of them can be given
  let loads = 0; // only the latest load is drawn
  const parts = new Map(); // agent and tab → the tab as drawn, and what it was drawn from

  const onPage = () => page() === "persistent";
  const at = () => location.hash.slice(1).split("/").slice(1).map(decodeURIComponent); // [agent, tab]
  const href = (name, tab) => "#persistent/" + encodeURIComponent(name) + (tab && tab !== "overview" ? "/" + encodeURIComponent(tab) : "");
  const path = (a, rest) => inOrg("agents/" + encodeURIComponent(a.name) + (rest || ""));
  // An install link is made anew for every load, so it is no change to what is shown.
  const keyOf = (data) => JSON.stringify(data, (k, v) => (k === "install_url" ? undefined : v));
  const named = (name) => list.agents.find((a) => a.name === name);
  const provider = (id) => list.providers.find((p) => p.id === id) || { id, name: id, models: [] };
  const tabsOf = (a) => [...FIRST, ...a.sources.map((s) => [s.kind, s.title]), ...LAST];

  async function load() {
    const mine = ++loads;
    try {
      const res = await api("GET", inOrg("agents"));
      if (mine !== loads) return;
      list = res;
    } catch (e) {
      if (mine !== loads) return;
      // A server with no persistent agents has no such page.
      if (e.status === 404) {
        list = null;
        show("nav-persistent", false);
        if (onPage()) location.hash = "#agents";
        return;
      }
      if (onPage()) fail("Couldn't load the persistent agents: " + e.message);
      return;
    }
    show("nav-persistent", true);
    draw();
  }

  // ———— Small pieces ————

  // standing is how an agent is doing, as a status and the words for it.
  const standing = (a) => (a.failed ? ["blocked", "Model Failed"] : a.running ? ["online", "Running"] : ["offline", "Not Running"]);
  const whose = (a) => (a.personal ? (a.owner || "its person") + "'s" : "the org's");
  const modelName = (a) => (a.model ? (a.provider && a.provider !== "custom" ? provider(a.provider).name + " · " : "") + a.model : "None");
  const line = (text) => el("p", { class: "conn-line" }, text);
  const block = (label, ...nodes) => el("div", { class: "conn-block" }, label ? el("h3", { class: "conn-label" }, label) : null, ...nodes);
  const rows = (pairs) => el("div", { class: "rows" }, pairs.filter(Boolean).map(([label, value]) =>
    el("div", { class: "row" }, el("span", { class: "faint" }, label), el("strong", {}, value))));
  const errorBox = () => el("div", { class: "notice error", role: "alert", hidden: "" });
  const field = (label, input) => el("label", { class: "field left" }, el("span", {}, label), input);
  const text = (hint, secret) => el("input", { class: "input", type: secret ? "password" : "text", placeholder: hint, autocomplete: secret ? "new-password" : "off", autocapitalize: "none", spellcheck: "false" });
  // picker is a <select> drawn as the page draws them, under its label.
  function picker(label, select) {
    const box = el("div", { class: "select" }, select, icon("down"));
    pageSelect(select);
    return el("div", { class: "field left" }, el("span", {}, label), box);
  }
  const said = (error, message) => {
    error.textContent = sentence(message).replace(/\.?$/, ".");
    error.hidden = false;
  };

  // change makes one change from button, and loads the page again once it is made. What went wrong shows
  // in error, beside what was typed. It reports whether the change was made.
  function change(button, error, call) {
    error.hidden = true;
    return working(button, async () => {
      try {
        await call();
      } catch (e) {
        said(error, e.message);
        return false;
      }
      await load();
      return true;
    });
  }
  const edit = (a, button, error, body) => change(button, error, () => api("PUT", path(a), body));

  // modelFields are what choosing a model takes: whose it is, which of theirs, and the key for it. first is
  // the choice that changes nothing: keeping what an agent has, or using the server's.
  function modelFields(first, keyHint) {
    const who = el("select", { "aria-label": "Provider" }, first ? el("option", { value: "" }, first) : null,
      list.providers.map((p) => el("option", { value: p.id }, p.name)));
    const which = el("select", { "aria-label": "Model" });
    const other = text("The model's ID, as its provider takes it");
    const base = text("https://…/v1");
    const key = text(keyHint, true);
    const whichField = picker("Model", which), otherField = field("Model ID", other), baseField = field("Endpoint", base), keyField = field("API Key", key);
    const listen = [];
    const typed = () => {
      const p = who.value ? provider(who.value) : null;
      whichField.hidden = !p || !p.models.length;
      otherField.hidden = !p || (p.models.length > 0 && which.value !== "");
      baseField.hidden = !p || !p.custom;
      for (const fn of listen) fn();
    };
    // offer lists the models of the provider chosen, its usual one first and picked.
    const offer = () => {
      const p = provider(who.value);
      which.replaceChildren(...p.models.map((m) => el("option", { value: m.id }, m.name + (m.price ? " · " + m.price : ""))), el("option", { value: "" }, "Another Model…"));
      which.value = p.models.length ? p.models[0].id : "";
      typed();
    };
    who.addEventListener("change", offer);
    which.addEventListener("change", typed);
    for (const input of [other, base, key]) input.addEventListener("input", typed);
    const node = el("div", { class: "pa-form" }, el("div", { class: "pa-two" }, picker("Provider", who), whichField), otherField, baseField, keyField);
    offer();
    return {
      node,
      onchange: (fn) => listen.push(fn),
      // body is what was chosen, as the server takes it; an endpoint of one's own is named by its address alone.
      body() {
        const out = {};
        const p = who.value ? provider(who.value) : null;
        if (p && !p.custom) out.provider = p.id;
        if (p && p.custom && base.value.trim()) out.base_url = base.value.trim();
        const model = p ? (p.models.length && which.value ? which.value : other.value.trim()) : "";
        if (model) out.model = model;
        if (key.value.trim()) out.key = key.value.trim();
        return out;
      },
      chosen: () => who.value,
    };
  }

  // part is one tab of an agent's page, drawn again only when what it shows changed: a box someone is
  // typing in stays as it is while the page reloads around it.
  function part(a, id, data, build) {
    const where = a.name + "/" + id, key = keyOf(data);
    const had = parts.get(where);
    if (had && had.key === key) return had.node;
    const node = build();
    parts.set(where, { key, node });
    return node;
  }

  // ———— The list ————

  function draw() {
    if (!list) return;
    $("n-persistent").textContent = list.agents.length || "";
    for (const where of [...parts.keys()]) if (!named(where.split("/")[0])) parts.delete(where);
    const [name, tab] = at();
    const a = name ? named(name) : null;
    // An agent that is gone leaves its page for the list.
    if (name && !a && onPage()) return void (location.hash = "#persistent");
    show("pa-list", !a);
    show("pa-detail", !!a);
    if (a) return drawAgent(a, tab || "overview");
    show("pa-new", list.can_make);
    const none = list.agents.length === 0;
    show("pa-panel", !none);
    show("pa-empty", none);
    if (none) {
      const empty = $("pa-empty"), key = keyOf([list.off, list.can_make]);
      if (empty.dataset.key === key) return;
      empty.dataset.key = key;
      return empty.replaceChildren(...(list.off
        ? [el("h3", {}, "This Server Runs No Persistent Agents"), el("p", {}, "It has no worker for them. Whoever runs the server sets CONTEXT_DROP_AGENTS_WORKER to the address of one.")]
        : [el("h3", {}, "No Persistent Agents Yet"),
          el("p", {}, "A persistent agent is one the server keeps running, for the org or for one person. It is on nobody's machine, so it is there when every laptop is closed, and people reach it where they already talk."),
          list.can_make ? el("button", { type: "button", class: "btn primary sm", onclick: newAgent }, icon("plus"), "New Agent") : null]));
    }
    const body = $("pa-rows"), key = keyOf(list.agents.map((x) => [x.name, x.running, x.failed, x.personal, x.owner, x.provider, x.model, x.sources]));
    if (body.dataset.key === key) return;
    body.dataset.key = key;
    body.replaceChildren(...list.agents.map((x) => {
      const [kind, words] = standing(x);
      const reached = x.sources.map((s) => el("span", { class: "pa-source" }, icon(s.kind, "conn-logo"),
        s.apps.length ? (s.apps[0].installed ? "As Its Bot " + s.apps[0].name : "Bot " + s.apps[0].name + " Not Installed Yet") : "As the Org's App"));
      return el("tr", { class: "mod-row", onclick: () => { location.hash = href(x.name); } },
        el("td", {}, el("a", { class: "pa-name", href: href(x.name), onclick: (e) => e.stopPropagation() }, icon("bot"), x.name)),
        el("td", {}, status(kind, words)),
        el("td", {}, x.personal ? x.owner || "One Person" : "The Org"),
        el("td", { class: "muted" }, modelName(x)),
        el("td", {}, el("div", { class: "pa-sources" }, reached)));
    }));
  }

  // ———— An agent's page ————

  function drawAgent(a, tab) {
    const tabs = tabsOf(a);
    if (!tabs.some(([id]) => id === tab)) tab = "overview";
    const box = $("pa-detail");
    let head = box.querySelector(".page-head"), nav = box.querySelector(".pa-tabs"), body = box.querySelector(".pa-tab");
    if (!body) {
      head = el("div", { class: "page-head" });
      nav = el("nav", { class: "pa-tabs", "aria-label": "Parts of This Agent" });
      body = el("div", { class: "panel pa-tab" });
      box.replaceChildren(head, nav, body);
    }
    const [kind, words] = standing(a);
    const headKey = keyOf([a.name, kind, a.personal]);
    if (head.dataset.key !== headKey) {
      head.dataset.key = headKey;
      head.replaceChildren(el("div", { class: "heading" },
        el("a", { class: "back", href: "#persistent", "aria-label": "Back to Persistent Agents" }, icon("chevron-left")),
        el("h1", {}, a.name), a.personal ? el("span", { class: "chip" }, "Personal") : null, status(kind, words)));
    }
    const navKey = keyOf([a.name, tab, tabs]);
    if (nav.dataset.key !== navKey) {
      nav.dataset.key = navKey;
      nav.replaceChildren(...tabs.map(([id, title]) => {
        const link = el("a", { href: href(a.name, id) }, title);
        if (id === tab) link.setAttribute("aria-current", "page");
        return link;
      }));
    }
    const source = a.sources.find((s) => s.kind === tab);
    const draws = { overview, prompt, model, computer, access, tools };
    sync(body, [source ? reachedOn(a, source) : draws[tab](a)]);
  }

  // readOnly says who changes an agent, to someone who doesn't.
  function readOnly(a) {
    if (a.can_edit) return null;
    return el("div", { class: "notice quiet" },
      !me.user ? "Sign in as a person to change this agent here, or change it with cdrop agent edit " + a.name + "."
        : a.personal ? "This is " + whose(a) + " own agent: only they change it." + (a.can_remove ? " As an owner you can remove it." : "")
          : "Only an owner of " + (state.org_name || state.org) + " changes this agent.");
  }

  function overview(a) {
    return part(a, "overview", [a, !!me.user], () => el("div", { class: "pa-form" },
      a.failed ? el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + a.failed) : null,
      readOnly(a),
      rows([
        ["Works For", a.personal ? a.owner || "One Person" : "The Org"],
        ["Agent ID", el("span", { class: "id" }, a.agent)],
        ["Model", modelName(a)],
        ...a.sources.map((s) => [s.title, s.apps.length ? (s.apps[0].installed ? "Answers as Its Own Bot, " + s.apps[0].name : "Its Bot " + s.apps[0].name + " Is Not Installed Yet") : "Answers as the Org's App"]),
        a.waiting ? ["Messages Waiting", String(a.waiting)] : null,
        a.at ? ["Made", day(a.at) + (a.by ? " by " + a.by : "")] : null,
      ]),
      el("div", { class: "pa-actions" },
        el("a", { class: "btn outline sm", href: "#messages" }, icon("messages"), "Messages"),
        el("a", { class: "btn outline sm", href: DOCS_PAGE, target: "_blank", rel: "noopener noreferrer" }, "Docs", icon("out"))),
      a.can_remove ? el("div", { class: "conn-off" },
        el("p", {}, "Removing " + a.name + " stops it, deletes its bot, and throws its computer away."),
        el("button", { type: "button", class: "btn outline sm danger", onclick: () => confirmRemove(a) }, "Remove " + a.name)) : null));
  }

  function confirmRemove(a) {
    const forget = el("input", { type: "checkbox" });
    let left = "";
    const go = confirmDo("Remove " + a.name + "?", "People and agents can no longer reach " + whose(a) + " persistent agent " + a.name + ". Its bot is deleted and its computer is thrown away.",
      "Remove", "destructive", async () => {
        const out = await api("DELETE", path(a) + (forget.checked ? (me.user ? "&" : "?") + "forget=1" : ""));
        left = (out && out.apps) || "";
      }, async () => {
        location.hash = "#persistent";
        await load();
        if (left) fail(a.name + " is removed, but its bot is still there: " + left);
      });
    go.closest(".actions").before(el("label", { class: "pa-check pa-forget" }, forget,
      el("span", {}, "Forget its conversation too", el("small", {}, "Kept, an agent made again as " + a.name + " picks it up where this one left off."))));
  }

  function prompt(a) {
    return part(a, "prompt", [a.prompt || "", a.can_edit, list.max_prompt], () => {
      const was = a.prompt || "";
      const about = line("What " + a.name + " is told to do and be, added to its system prompt. It follows a change from its next message.");
      if (!a.can_edit) return el("div", { class: "pa-form" }, about, was ? el("pre", { class: "pa-prompt" }, was) : line("It was given no prompt of its own."));
      const box = el("textarea", { class: "input style-input pa-prompt-input", rows: "14", maxlength: String(list.max_prompt), spellcheck: "true", "aria-label": "Prompt for " + a.name,
        placeholder: "What it does and how: what it owns, who it answers to, what to leave alone." });
      box.value = was;
      const count = el("span", { class: "pa-count" });
      const error = errorBox();
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Prompt");
      const undo = el("button", { type: "button", class: "btn ghost sm", onclick: () => { box.value = was; typed(); } }, "Discard Changes");
      const typed = () => {
        const same = box.value.trim() === was;
        save.disabled = same;
        undo.hidden = same;
        count.textContent = [...box.value].length.toLocaleString() + " / " + list.max_prompt.toLocaleString();
      };
      box.addEventListener("input", typed);
      typed();
      return el("form", { class: "pa-form", onsubmit: (e) => { e.preventDefault(); edit(a, save, error, { prompt: box.value }); } },
        about, box, error, el("div", { class: "pa-actions" }, save, undo, count));
    });
  }

  function model(a) {
    return part(a, "model", [a.provider, a.model, a.base_url, a.own_key, a.can_edit, list.server_model, list.providers], () => {
      const facts = rows([
        ["Model", modelName(a)],
        a.base_url ? ["Endpoint", a.base_url] : null,
        ["API Key", a.own_key ? "The Org's Own, Kept Sealed" : "The Server's"],
      ]);
      if (!a.can_edit) return el("div", { class: "pa-form" }, facts);
      const fields = modelFields("Keep " + (a.provider && a.provider !== "custom" ? provider(a.provider).name : "the Model It Has"), a.own_key ? "Keep the key it has" : "A key of your own for the model");
      const error = errorBox();
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Model");
      const typed = () => { save.disabled = !Object.keys(fields.body()).length; };
      fields.onchange(typed);
      typed();
      return el("form", { class: "pa-form", onsubmit: (e) => {
        e.preventDefault();
        const out = fields.body();
        // The key it has is its provider's: another provider's model takes that provider's key.
        if (fields.chosen() && !out.key && !(a.own_key && fields.chosen() === a.provider)) return said(error, "Choosing its model takes a key of your own for that model");
        edit(a, save, error, out);
      } },
        facts, block("Change Its Model", fields.node),
        line("A new model or key is tried before it is kept, which can take a minute. The key is sealed on the server and never shown again."),
        error, el("div", { class: "pa-actions" }, save));
    });
  }

  function computer(a) {
    return part(a, "computer", [a.sandbox, a.own_e2b, a.can_edit, list.server_sandbox], () => {
      const facts = rows([
        ["Computer", a.sandbox ? "An E2B Sandbox, Made When It First Needs One" : "None Yet"],
        ["E2B Account", !a.sandbox ? "None" : a.own_e2b ? "The Org's Own, Its Key Kept Sealed" : "The Server's"],
      ]);
      const about = line("Where " + a.name + " runs commands and keeps files: a computer of its own, apart from everyone's machines.");
      if (!a.can_edit) return el("div", { class: "pa-form" }, about, facts);
      const key = text(a.own_e2b ? "Another key, to move it to that account" : list.server_sandbox ? "A key of your own, to use your account instead" : "A key from e2b.dev", true);
      const error = errorBox();
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Key");
      const typed = () => { save.disabled = !key.value.trim(); };
      key.addEventListener("input", typed);
      typed();
      return el("form", { class: "pa-form", onsubmit: (e) => { e.preventDefault(); edit(a, save, error, { e2b_key: key.value.trim() }); } },
        about, facts, field("E2B API Key", key),
        line("The key is tried before it is kept, and sealed on the server. Moving to another account throws away the computer it has, with what is on it."),
        error, el("div", { class: "pa-actions" }, save));
    });
  }

  // reachedOn is the tab for one place an agent hears people and answers them: its bot there, whether it
  // takes what people say to the org's app, and the channels it was given.
  function reachedOn(a, s) {
    return part(a, s.kind, [s, a.front, a.personal, a.owner, a.channels, a.can_edit], () => {
      const fresh = (name) => (((named(a.name) || a).sources.find((x) => x.kind === s.kind) || {}).apps || []).find((x) => x.name === name) || {};
      const botError = errorBox();
      const bots = s.apps.map((app) => el("div", { class: "pa-app" },
        el("div", { class: "pa-app-name" }, icon(s.kind, "conn-logo"), el("span", { class: "clip" }, app.name),
          status(app.installed ? "online" : "idle", app.installed ? "Installed" : "Not Installed Yet")),
        el("div", { class: "conn-acts" },
          // The link is good for half an hour, so the click opens the one from the latest load.
          !app.installed && a.can_edit ? el("button", { type: "button", class: "btn primary sm", onclick: () => {
            const url = fresh(app.name).install_url || app.install_url;
            if (url) window.open(url, "_blank", "noopener");
          } }, "Install in " + s.title, icon("out")) : null,
          app.settings_url ? el("a", { class: "btn outline sm", href: app.settings_url, target: "_blank", rel: "noopener noreferrer" }, "Edit App", icon("out")) : null,
          a.can_edit ? el("button", { type: "button", class: "btn outline sm danger", onclick: () => confirmDo("Remove the Bot " + app.name + "?",
            "Its app is deleted from " + s.title + "." + (s.apps.length === 1 ? " " + a.name + " goes back to answering as the org's app." : ""), "Remove Bot", "destructive",
            () => api("DELETE", path(a, "/apps/" + encodeURIComponent(s.kind) + "/" + encodeURIComponent(app.name))), load) }, "Remove Bot") : null)));
      const add = el("button", { type: "button", class: "btn primary sm", onclick: () => change(add, botError, () => api("POST", path(a, "/apps/" + encodeURIComponent(s.kind)))) },
        icon("plus"), "Add a Bot");
      const bot = s.apps.length
        ? [...bots, s.apps.some((app) => !app.installed) ? line("A bot is in the workspace once someone approves it in " + s.title + ". Until then " + a.name + " answers as the org's app.") : null]
        : s.ready
          ? [line(a.name + " answers as the org's app. A bot of its own is one people @mention, DM, and invite to channels by its name."), a.can_edit ? el("div", { class: "pa-actions" }, add) : null]
          : [line(a.name + " answers as the org's app. A bot of its own takes the org having its own " + s.title + " app, which an owner sets up once."),
            el("div", { class: "pa-actions" }, el("a", { class: "btn outline sm", href: "#connections/" + encodeURIComponent(s.kind) }, "Set Up " + s.title))];

      const frontError = errorBox();
      const front = el("input", { type: "checkbox", "aria-label": "Takes what people say to the org's app" });
      front.checked = !!a.front;
      front.disabled = !a.can_edit;
      front.addEventListener("change", async () => {
        if (!(await edit(a, front, frontError, { front: front.checked }))) front.checked = !!a.front;
      });
      const takes = a.personal
        ? block("The Org's App", line("A DM from " + (a.owner || "its person") + " to the org's app comes to " + a.name + "."))
        : block("The Org's App", el("label", { class: "pa-toggle" }, el("span", {}, el("strong", {}, "Front Agent"),
          el("span", { class: "conn-line" }, "It takes what people say to the org's app itself, when no other agent is waiting on them. One agent in the org does.")), front), frontError);

      return el("div", { class: "pa-form" }, block("Its Bot", ...bot, botError), takes, channels(a, s));
    });
  }

  // channels are the places an agent posts in and reads beside wherever it is messaged: none, every one,
  // or the ones named.
  function channels(a, s) {
    const given = a.channels || [];
    const was = given.includes("all") ? "all" : given.length ? "pick" : "none";
    const about = line("Beside answering wherever it is messaged, " + a.name + " posts in and reads the channels it is given.");
    if (!a.can_edit) return block("Channels", about, rows([["Channels", was === "all" ? "Every Channel" : given.join(", ") || "None of Its Own"]]));
    const which = el("select", { "aria-label": "Channels it is given" }, el("option", { value: "none" }, "None of Its Own"),
      el("option", { value: "all" }, "Every Channel"), el("option", { value: "pick" }, "Only the Ones Named"));
    which.value = was;
    const names = text("#deploys, #releases");
    names.value = was === "pick" ? given.join(", ") : "";
    const namesField = field("Channels", names);
    const error = errorBox();
    const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Channels");
    const picked = () => names.value.split(/[\s,]+/).filter(Boolean);
    const typed = () => {
      namesField.hidden = which.value !== "pick";
      save.disabled = which.value === was && (was !== "pick" || keyOf(picked()) === keyOf(given));
    };
    which.addEventListener("change", typed);
    names.addEventListener("input", typed);
    typed();
    return block("Channels", about, el("form", { class: "pa-form", onsubmit: (e) => {
      e.preventDefault();
      const out = which.value === "pick" ? picked() : [which.value];
      if (!out.length) return said(error, "Name at least one channel, like #deploys");
      edit(a, save, error, { channels: out });
    } }, picker("On " + s.title, which), namesField, error, el("div", { class: "pa-actions" }, save)));
  }

  function access(a) {
    // The machines people added: a persistent agent's own is the server's.
    const machines = [...new Set([...state.machines.map((m) => m.name), ...a.machines.filter((m) => m !== "*" && m !== "mine")])]
      .filter((m) => !m.startsWith("agent-")).sort();
    return part(a, "access", [a.machines, a.people, a.personal, a.owner, a.can_edit, a.starts_on, a.tools.includes("start_agent"), machines], () => {
      const all = a.machines.includes("*"), mine = a.machines.includes("mine");
      const person = a.owner || "Its Person";
      // Who starts agents on a machine is that machine's to say, so it is said there and shown here.
      const starts = block("Starting Agents",
        a.tools.includes("start_agent")
          ? rows([["Starts and Stops Agents On", a.starts_on.join(", ") || "No Machine Yet"]])
          : line("Its start_agent tool was taken away, so it starts none. Tools gives it back."),
        line("An agent it starts runs as that machine's person, so each machine lets it in itself. On the machine, in the folder it should work in:"),
        copyRow("cdrop agent start-here " + a.name));
      if (!a.can_edit) {
        return el("div", { class: "pa-form" }, rows([
          ["Messages and Hears From", a.people === "org" ? "Anyone in the Org" : "Only " + person],
          ["Reads and Messages Agents On", all ? "Every Machine" : mine ? person + "'s Machines" : a.machines.join(", ") || "No Machine"],
        ]), starts);
      }
      const people = el("select", { "aria-label": "Who it messages and hears from" }, el("option", { value: "org" }, "Anyone in the Org"), el("option", { value: "owner" }, "Only " + person));
      people.value = a.people === "org" ? "org" : "owner";
      const which = el("select", { "aria-label": "Machines whose agents it reads and messages" }, el("option", { value: "*" }, "Every Machine"),
        a.personal ? el("option", { value: "mine" }, person + "'s Machines") : null, el("option", { value: "pick" }, "Only the Ones Picked"));
      const was = all ? "*" : mine ? "mine" : "pick";
      which.value = was;
      const checks = machines.map((m) => {
        const box = el("input", { type: "checkbox", value: m });
        box.checked = !all && !mine && a.machines.includes(m);
        return box;
      });
      const picks = el("div", { class: "pa-checks" }, checks.map((box) => el("label", { class: "pa-check" }, box, el("span", {}, box.value))));
      const error = errorBox();
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Access");
      const chosen = () => checks.filter((c) => c.checked).map((c) => c.value);
      const typed = () => {
        picks.hidden = which.value !== "pick";
        save.disabled = people.value === (a.people === "org" ? "org" : "owner") && which.value === was
          && (was !== "pick" || keyOf(chosen()) === keyOf([...a.machines].sort()));
      };
      for (const input of [people, which, ...checks]) input.addEventListener("change", typed);
      typed();
      return el("form", { class: "pa-form", onsubmit: (e) => {
        e.preventDefault();
        const picked = which.value === "pick" ? chosen() : [which.value];
        if (!picked.length) return said(error, "Pick at least one machine");
        edit(a, save, error, { people: people.value, machines: picked });
      } },
        el("div", { class: "pa-two" }, picker("Messages and Hears From", people), picker("Reads and Messages Agents On", which)),
        picks, error, el("div", { class: "pa-actions" }, save), starts);
    });
  }

  function tools(a) {
    return part(a, "tools", [a.tools, a.denied, a.sandbox, a.can_edit, list.tools, list.sandbox_tools], () => {
      const checks = list.tools.map((t) => {
        const box = el("input", { type: "checkbox", value: t });
        box.checked = !a.denied.includes(t);
        // The tools of a computer are no use without one.
        box.disabled = !a.can_edit || (!a.sandbox && list.sandbox_tools.includes(t));
        return box;
      });
      const error = errorBox();
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save Tools");
      const body = () => ({
        allow: checks.filter((c) => c.checked && a.denied.includes(c.value)).map((c) => c.value),
        deny: checks.filter((c) => !c.checked && !a.denied.includes(c.value)).map((c) => c.value),
      });
      const typed = () => { save.disabled = !body().allow.length && !body().deny.length; };
      for (const box of checks) box.addEventListener("change", typed);
      typed();
      return el("form", { class: "pa-form", onsubmit: (e) => { e.preventDefault(); edit(a, save, error, body()); } },
        line("Each tool is one kind of reach. One taken away is one " + a.name + " is never told of."),
        el("div", { class: "pa-checks" }, checks.map((box) => el("label", { class: "pa-check" }, box, el("span", {}, TOOLS[box.value] || box.value, el("code", {}, box.value))))),
        error, a.can_edit ? el("div", { class: "pa-actions" }, save) : null);
    });
  }

  // ———— A new agent ————

  // newAgent asks what `cdrop agent create` asks: a name, whom it is for, its model where the server has
  // none or another is wanted, a key for its computer where the server has no account, and its prompt.
  function newAgent() {
    const name = el("input", { class: "input", placeholder: "ops", maxlength: "41", autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "" });
    slug(name);
    const forWhom = el("select", { "aria-label": "Whom it works for" },
      list.can_make_orgs ? el("option", { value: "org" }, "The Org") : null, el("option", { value: "me" }, "Only Me"));
    const fields = modelFields(list.server_model ? "The Server's Model" : "", "A key of your own for the model");
    const e2b = text("A key from e2b.dev", true);
    const told = el("textarea", { class: "input style-input", rows: "4", maxlength: String(list.max_prompt), placeholder: "What it does and how. It can be given later." });
    const error = errorBox();
    const go = el("button", { type: "submit", class: "btn primary" }, "Make Agent");
    const form = el("form", { class: "form", onsubmit: (e) => {
      e.preventDefault();
      const body = { name: name.value.trim(), personal: forWhom.value === "me", ...fields.body() };
      if (!list.server_model && !body.key) return said(error, "This server has no model of its own for persistent agents: choose one and give its key");
      if (fields.chosen() && !body.key) return said(error, "Choosing its model takes a key of your own for that model");
      if (e2b.value.trim()) body.e2b_key = e2b.value.trim();
      if (told.value.trim()) body.prompt = told.value;
      error.hidden = true;
      working(go, async () => {
        try {
          await api("POST", inOrg("agents"), body);
        } catch (err) {
          return said(error, err.message);
        }
        $("dialog").close();
        // Its page opens once the list has it.
        await load();
        location.hash = href(body.name);
      });
    } },
      el("div", { class: "pa-two" }, field("Name", name), picker("Works For", forWhom)),
      fields.node,
      list.server_sandbox ? null : field("E2B API Key, for Its Computer", e2b),
      field("Prompt", told),
      error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog("New Persistent Agent", "An agent the server keeps running. The org's takes messages from anyone in it; one of your own works only for you. Its model and keys are tried before it is made.", form);
    name.focus();
  }
  $("pa-new").addEventListener("click", newAgent);

  // The page loads once for the sidebar, which shows it only on a server that has persistent agents, and
  // then with the rest of the org while it is the page on screen.
  let asked = false;
  persistentHooks.render = () => {
    if (asked && !onPage()) return;
    asked = true;
    draw();
    load();
  };
  persistentHooks.reset = () => {
    list = null;
    asked = false;
    loads++;
    parts.clear();
  };
  addEventListener("hashchange", () => {
    if (!state || !onPage()) return;
    draw();
    load();
  });
})();
