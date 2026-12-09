"use strict";

// Persistent Agents: the org's persistent agents in a list, and a page for each. A page has tabs: its
// conversation, which people message it in too, then its prompt, its model and computer, each place it
// hears people (Slack, and whatever the server adds), and what it may reach. Everything `cdrop agent`
// does is done here too: an agent is made, changed, and removed. Whoever an agent belongs to changes it
// (an owner the org's, a person their own); everyone else reads it. This loads after app.js and fills in
// persistentHooks.
(() => {
  const DOCS_PAGE = DOCS + "persistent-agents";
  // What each tool lets an agent do, in a word or two under what it does it to. A tool this page does not know goes last,
  // by the name its model calls it.
  const TOOLS = [
    ["Slack", { message_slack: "Post", read_slack: "Read" }],
    ["Agents", { list_agents: "List", read_agent: "Read", message_agent: "Message", ask_agent: "Ask", agent_messages: "Read Their Messages", start_agent: "Start", stop_agent: "Stop", list_sessions: "List Machines' Sessions" }],
    ["Linear", { message_linear: "Comment", read_linear: "Read" }],
    ["iMessage", { message_imessage: "Answer" }],
    ["Mods", { list_mods: "List", call_mod: "Run" }],
    ["Its Computer", { bash: "Run Commands", read: "Read Files", write: "Write Files", edit: "Edit Files" }],
  ];
  // The tabs every agent has. One for each place it hears people comes between them, as the server lists them.
  const FIRST = [["activity", "Activity"], ["prompt", "Prompt"], ["model", "Model & Computer"]];
  const LAST = [["machines", "Machines"], ["permissions", "Permissions"]];
  // Tabs that were once their own, for a link kept from then.
  const MOVED = { overview: "activity", computer: "model", access: "permissions", tools: "permissions" };

  let list = null; // what the server last said: the agents, and what any of them can be given
  let loads = 0; // only the latest load is drawn
  let tips = 0;
  const parts = new Map(); // agent and card → the card as drawn, and what it was drawn from
  // agent → its changes to its channels from here: the latest, which the next waits for, the channels it left,
  // and the last load that started before it was saved, whose list may not have it
  const channelEdits = new Map();
  let drawnFrom = 0; // the load the list is from
  // agent → the org's machines as it has them, which are asked where it starts agents: when, and what came
  const places = new Map();

  const onPage = () => page() === "persistent";
  const at = () => location.hash.slice(1).split("/").slice(1).map(decodeURIComponent); // [agent, tab]
  const href = (name, tab) => "#persistent/" + encodeURIComponent(name) + (tab && tab !== "activity" ? "/" + encodeURIComponent(tab) : "");
  const path = (a, rest) => inOrg("agents/" + encodeURIComponent(a.name) + (rest || ""));
  // An install link is made anew for every load, so it is no change to what is shown.
  const keyOf = (data) => JSON.stringify(data, (k, v) => (k === "install_url" ? undefined : v));
  const named = (name) => list.agents.find((a) => a.name === name);
  const provider = (id) => list.providers.find((p) => p.id === id) || { id, name: id, models: [] };
  // Every place people message an agent (Slack, and later others) is a card on its one Messaging tab.
  const tabsOf = (a) => [...FIRST, ...(a.sources.length ? [["messaging", "Messaging"]] : []), ...LAST];
  const linked = (a) => a.provider === "dari-link" && a.own_key;

  // connectLink sends the browser to Dari to approve an agent thinking with the person's own plans, and says
  // whether it did. Dari sends it back to the agent's Model tab, #persistent/NAME/model=OUTCOME.
  async function connectLink(name, error) {
    if (error) error.hidden = true;
    try {
      const res = await api("POST", inOrg("connections/agents/items/" + encodeURIComponent(name) + "/connect"));
      location.href = res.url;
      return true;
    } catch (err) {
      if (error) said(error, err.message);
      else fail("Couldn't connect with Dari: " + err.message);
      return false;
    }
  }
  // opening is a button's look while the browser goes to Dari: it stays that way once it has gone.
  async function opening(button, fn) {
    const label = button.textContent;
    button.disabled = true;
    button.textContent = "Opening Dari…";
    if (await fn()) return;
    button.disabled = false;
    button.textContent = label;
  }
  // DARI_MANAGE is where a person manages what they share through Dari, and disconnects it.
  const DARI_MANAGE = "https://link.dari.dev";
  const LINK_REFUSED = {
    cancelled: "It wasn't allowed at Dari, so the agent thinks with what it had.",
    expired: "That approval expired or was used already. Connect with Dari again.",
    keys: "That connection shares API keys. A persistent agent uses only the plans you share through Dari: connect again and share only plans.",
    noplans: "That connection shares no plans. Connect again and choose a plan to share.",
    forbidden: "You can no longer change this agent.",
    failed: "Dari couldn't be connected. Try again; if it keeps failing, the server's log says why.",
  };
  // linkReturned takes the address Dari's approval comes back to and leaves the agent's Model tab, saying what
  // went wrong, if anything did.
  function linkReturned() {
    const back = /^#persistent\/([^/=]+)\/model=(\w+)$/.exec(location.hash);
    if (!back) return;
    history.replaceState(null, "", location.pathname + location.search + "#persistent/" + back[1] + "/model");
    if (back[2] === "connected") return;
    openDialog("Not Connected With Dari", "", el("p", { class: "dialog-text" }, LINK_REFUSED[back[2]] || LINK_REFUSED.failed),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "OK")));
  }

  async function load() {
    const mine = ++loads;
    try {
      const res = await api("GET", inOrg("agents"));
      if (mine !== loads) return;
      list = res;
      drawnFrom = mine;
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
    hear();
  }

  // ———— Small pieces ————

  // standing is how an agent is doing, as a status and the words for it.
  const standing = (a) => (a.failed ? ["blocked", "Model Failed"] : a.running ? ["online", "Running"] : ["offline", "Not Running"]);
  const person = (a) => a.owner || "Its Person";
  // Dari Link is Dari with the person's subscriptions, as people choose it.
  const providerName = (a) => (a.provider === "dari-link" ? "Dari" : a.provider && a.provider !== "custom" ? provider(a.provider).name : "");
  // cents writes a price under a dollar to the cent: $0.1 as $0.10.
  const cents = (price) => (price ? price.replace(/^(\$\d*\.\d)$/, "$10") : "–");
  const modelName = (a) => (a.model ? (providerName(a) ? providerName(a) + " · " : "") + (a.provider === "dari-link" ? "Your Subscriptions" : a.model) : "None");
  // modelLabel is a model by the name people know it by, where the catalog has it.
  const modelLabel = (a) => (a.provider === "dari-link" ? "Dari" : (provider(a.provider).models.find((m) => m.id === a.model) || { name: a.model }).name);
  // answersAs is whom people see an agent as in one of the places it hears them.
  const answersAs = (s) => (s.apps.length ? s.apps[0].name : s.answers_as || (s.allows ? s.title : "The Org's App"));
  const text = (label, hint, secret) => el("input", { class: "input", type: secret ? "password" : "text", placeholder: hint, "aria-label": label,
    autocomplete: secret ? "new-password" : "off", autocapitalize: "none", spellcheck: "false" });
  // picker is a <select> drawn as the page draws them.
  function picker(select) {
    const box = el("div", { class: "select" }, select, icon("down"));
    pageSelect(select);
    return box;
  }
  // help is what a heading or a label has to say for itself, kept behind a "?".
  function help(about, words) {
    const id = "pa-tip-" + ++tips;
    return el("span", { class: "help" },
      el("button", { type: "button", "aria-label": "About " + about, "aria-describedby": id }, icon("help")),
      el("span", { class: "tip", role: "tooltip", id }, words));
  }
  // card is one square box of a page: its title, with something on the right of it, over its rows.
  function card(title, { tip, side, form, logo } = {}, ...body) {
    const head = title ? el("div", { class: "pa-card-head" }, el("div", { class: "heading" }, logo ? icon(logo, "conn-logo") : null, el("h2", {}, title), tip ? help(title, tip) : null), side || null) : null;
    const node = el(form ? "form" : "section", { class: "pa-card", ...(title ? { "aria-label": title } : {}) }, head, ...body);
    if (form) node.addEventListener("submit", (e) => { e.preventDefault(); form(); });
    return node;
  }
  // row is a label on the left and what it has on the right: a value, or the control that changes it.
  const row = (label, value, tip) => el("div", { class: "pa-row" },
    el("span", { class: "pa-label" }, label, tip ? help(label, tip) : null),
    el("div", { class: "pa-value" + (value instanceof Node && value.matches(".input, .select") ? " wide" : "") }, value));
  // pick is a row to tick: the whole row is the tick's label.
  function pick(label, box, tip) {
    return el("label", { class: "pa-row pa-pick" }, el("span", { class: "pa-label" }, label, tip ? help(label, tip) : null), box);
  }
  const tick = (label, on, hold) => {
    const box = el("input", { type: "checkbox", class: "pa-box", "aria-label": label, ...(hold ? { "data-hold": hold } : {}) });
    box.checked = on;
    return box;
  };
  // choice is a few choices side by side, one of them pressed.
  function choice(label, options, value) {
    const listen = [];
    const node = el("div", { class: "pa-seg", role: "group", "aria-label": label });
    const set = (v) => {
      value = v;
      for (const b of node.children) b.setAttribute("aria-pressed", String(b.value === v));
    };
    node.append(...options.filter(Boolean).map(([v, words]) => el("button", { type: "button", value: v, onclick: () => {
      if (v === value) return;
      set(v);
      for (const fn of listen) fn();
    } }, words)));
    set(value);
    return { node, set, onchange: (fn) => listen.push(fn), get value() { return value; } };
  }
  // Dari is one provider people choose, used two ways: their own subscriptions, shared by connecting
  // with Dari (Dari Link, its own provider to the server), or a Dari API key on Dari's hosted router. linkProvider is Dari Link, on a
  // server with an app there; shownProviders are the ones a person picks from.
  const linkProvider = () => list.providers.find((p) => p.link);
  const shownProviders = () => list.providers.filter((p) => !p.link);
  // dariWays is the choice between the two, where both are offered; null where only a key is.
  const dariWays = (start) => (linkProvider()
    ? choice("Use", [["link", "Your Subscriptions"], ["key", "A Dari API Key"]], start === "key" ? "key" : "link")
    : null);
  // pickedProvider is the provider the server is told of: Dari Link for the person's subscriptions.
  const pickedProvider = (id, ways) => (id === "dari" && ways && ways.value === "link" ? linkProvider() : id ? provider(id) : null);
  const said = (error, message) => {
    error.textContent = sentence(message).replace(/\.?$/, ".");
    error.hidden = false;
  };
  // saving is the foot of a card that is saved: it is there once something on the card was changed, with
  // the way back beside it. What went wrong saving shows over it.
  function saving(undo) {
    const error = el("div", { class: "notice error pa-note", role: "alert", hidden: "" });
    const save = el("button", { type: "submit", class: "btn primary sm" }, "Save");
    const foot = el("div", { class: "pa-foot", hidden: "" }, el("button", { type: "button", class: "btn ghost sm", onclick: undo }, "Discard"), save);
    return { error, save, nodes: [error, foot], show(changed, ready = true) {
      foot.hidden = !changed;
      save.disabled = !ready;
      if (!changed) error.hidden = true;
    } };
  }

  // change makes one change from a control, and loads the page again once it is made. What went wrong
  // shows in error, beside what was typed. It reports whether the change was made.
  function change(control, error, call) {
    error.hidden = true;
    const words = control.type === "submit" ? control.textContent : "";
    if (words) control.textContent = "Saving…";
    return working(control, async () => {
      try {
        await call();
      } catch (e) {
        said(error, e.message);
        return false;
      } finally {
        if (words) control.textContent = words;
      }
      // The card that was saved is drawn again from what the server has now, whether or not it reads the
      // same: a key that was typed is gone from its box. Other cards keep what is being typed in them.
      if (words) for (const [where, drawn] of [...parts]) if (drawn.node.contains(control)) parts.delete(where);
      // What the machines said may hang on what changed, such as the machines it reaches: they are asked again.
      places.clear();
      await load();
      // A tick that saved itself was drawn again: the keys stay on it.
      const hold = control.dataset.hold;
      if (hold && !$("pa-detail").contains(document.activeElement)) $("pa-detail").querySelector('[data-hold="' + hold + '"]')?.focus();
      return true;
    });
  }
  const edit = (a, control, error, body) => change(control, error, () => api("PUT", path(a), body));

  // modelFields are what choosing a model takes: whose it is, which of theirs, and the key for it. start is
  // the model there already, which the fields open on. first, if given, is a choice before the providers
  // that names none of them: the server's own model. wrap puts a label to each field.
  function modelFields({ start, first, wrap }) {
    const who = el("select", { "aria-label": "Provider" }, first ? el("option", { value: "" }, first) : null,
      shownProviders().map((p) => el("option", { value: p.id }, p.name)));
    const ways = dariWays(start.provider === "dari" ? "key" : "link");
    const which = el("select", { "aria-label": "Model" });
    const other = text("Model ID", "As its provider names it");
    const base = text("Endpoint", "https://…/v1");
    const router = text("Router", "Your Default Router");
    const key = text("API Key", "", true);
    const waysField = ways ? wrap("Use", ways.node) : el("div", { hidden: "" });
    const whoField = wrap("Provider", picker(who)), whichField = wrap("Model", picker(which)), otherField = wrap("Model ID", other),
      baseField = wrap("Endpoint", base), routerField = wrap("Router", router), keyField = wrap("API Key", key);
    const listen = [];
    const chosen = () => pickedProvider(who.value, ways);
    const model = () => (chosen() ? (chosen().models.length && which.value ? which.value : other.value.trim()) : "");
    const typed = () => {
      const p = chosen();
      waysField.hidden = who.value !== "dari" || !ways;
      // A router picks the model itself: what is chosen is which router.
      whichField.hidden = !p || !p.models.length || p.router || p.link;
      otherField.hidden = !p || p.router || p.link || (p.models.length > 0 && which.value !== "");
      // Dari Link takes no key: the person approves at Dari once the agent is made.
      keyField.hidden = !!p && !!p.link;
      baseField.hidden = !p || !p.custom;
      routerField.hidden = !p || !p.router;
      for (const fn of listen) fn();
    };
    // offer lists the models of the provider chosen, with the one asked for picked: one of the list, or
    // one typed by its ID. With none asked for, it is the provider's usual one, its first.
    const offer = (want) => {
      const p = chosen() || { models: [] };
      which.replaceChildren(...p.models.map((m) => el("option", { value: m.id }, m.name)), el("option", { value: "" }, "Another Model…"));
      const listed = p.models.some((m) => m.id === want);
      which.value = want ? (listed ? want : "") : p.models.length ? p.models[0].id : "";
      other.value = want && !listed ? want : "";
      typed();
    };
    const reset = () => {
      const was = start.provider === "dari-link" ? "dari" : start.provider;
      who.value = was && shownProviders().some((p) => p.id === was) ? was : first ? "" : who.options[0].value;
      if (ways) ways.set(start.provider === "dari" ? "key" : "link");
      base.value = start.base || "";
      router.value = start.base || "";
      key.value = "";
      offer(start.model || "");
    };
    who.addEventListener("change", () => offer(""));
    if (ways) ways.onchange(() => offer(""));
    which.addEventListener("change", typed);
    for (const input of [other, base, router, key]) input.addEventListener("input", typed);
    reset();
    const endpoint = () => (chosen() && chosen().custom ? base : router);
    return {
      nodes: [whoField, waysField, whichField, otherField, baseField, routerField, keyField],
      key,
      reset,
      onchange: (fn) => listen.push(fn),
      // differs is whether a model other than the one it opened on is chosen.
      differs: () => (chosen() ? chosen().id : "") !== (start.provider || "") || model() !== (start.model || "") || (!!chosen() && (chosen().custom || chosen().router) && endpoint().value.trim() !== (start.base || "")),
      // body is what was chosen, as the server takes it; an endpoint of one's own is named by its address alone.
      body() {
        const out = {};
        const p = chosen();
        if (p && !p.custom) out.provider = p.id;
        if (p && (p.custom || p.router) && endpoint().value.trim()) out.base_url = endpoint().value.trim();
        if (model()) out.model = model();
        // Dari Link takes no key: one typed before choosing it stays out.
        if (key.value.trim() && !(p && p.link)) out.key = key.value.trim();
        return out;
      },
      chosen: () => who.value,
      link: () => !!chosen() && !!chosen().link,
    };
  }

  // modelPicker chooses an agent's model: its provider above, then that provider's models in a list with
  // what each costs, or a model's ID for a provider with none listed, and the key. start is the model it
  // has, which it opens on.
  function modelPicker(start) {
    const was = () => (start.provider === "dari-link" ? "dari" : start.provider || "");
    const who = el("select", { "aria-label": "Provider" }, !start.provider ? el("option", { value: "" }, "The Server's Model") : null,
      shownProviders().map((p) => el("option", { value: p.id }, p.custom ? "Custom" : p.name)));
    const ways = dariWays(start.provider === "dari" ? "key" : "link");
    const waysRow = ways ? row("Use", ways.node, "Your subscriptions: you connect with Dari and choose which plans to share with Context Drop. A Dari API key: you paste a key, and Dari's hosted router answers on your Dari account, with no subscription of yours.") : null;
    let picked = start.model || ""; // a model of the list; any other is typed in other
    const other = text("Model ID", "As its provider names it");
    const base = text("Endpoint", "https://…/v1");
    const key = text("API Key", "", true);
    const rows = el("div", { class: "pa-models" });
    const keyRow = row("API Key", key);
    const linkError = el("div", { class: "notice error pa-note", role: "alert", hidden: "" });
    const listen = [];
    const changed = () => { for (const fn of listen) fn(); };
    const chosen = () => pickedProvider(who.value, ways) || provider("");
    const listed = () => chosen().models.some((m) => m.id === picked);
    const model = () => (listed() ? picked : other.value.trim());
    const mark = () => el("span", { class: "pa-mark" }, icon("check"));
    function draw() {
      const p = chosen(), out = [];
      base.placeholder = p.router ? "Your Default Router" : "https://…/v1";
      base.setAttribute("aria-label", p.router ? "Router" : "Endpoint");
      keyRow.hidden = !!p.link;
      if (who.value === "dari" && waysRow) out.push(waysRow);
      if (!who.value) {
        out.push(row("Model", "The Server's"));
      } else if (p.link) {
        // Dari Link takes no key and no model: the person approves at Dari, and the router picks.
        if (start.linked && start.provider === "dari-link") {
          out.push(row("Shared Plans", el("span", { class: "pa-linked" },
            el("span", { class: "pa-ok" }, icon("check"), "Connected"),
            el("a", { class: "btn ghost sm", href: DARI_MANAGE, target: "_blank", rel: "noopener" }, "Manage")),
          "You choose at Dari which plans it shares, and disconnect it there. A plan kept on your computer answers only while Dari runs there."));
          // Why the last message got no answer, such as the computer with the plans being offline.
          if (start.failed) out.push(el("div", { class: "notice warning pa-note", role: "status" }, start.failed));
        } else {
          const go = el("button", { type: "button", class: "btn primary sm", onclick: () => opening(go, () => connectLink(start.name, linkError)) }, "Connect With Dari");
          out.push(row("Share a plan you pay for", go,
            "Dari asks which of your plans, such as Claude or ChatGPT, to share with Context Drop. A plan kept on your computer answers only while Dari runs there; a connection that shares an API key is refused."), linkError);
        }
      } else if (p.router) {
        // A router picks the model for each request: what is chosen is which router.
        out.push(row("Router", base, "Its endpoint, from the Dari dashboard or `dari router get`. Empty is the account's default router."));
      } else if (p.models.length) {
        out.push(el("div", { class: "pa-model-head" }, el("span", {}, "Model"), el("span", {}, "In"), el("span", {}, "Out")));
        for (const m of p.models) {
          out.push(el("button", { type: "button", class: "pa-model", "aria-pressed": String(m.id === picked), onclick: () => {
            picked = m.id;
            draw();
            changed();
          } }, mark(), el("span", { class: "pa-model-name" }, el("span", {}, m.name), el("code", {}, m.id)), el("span", { class: "pa-price" }, cents(m.in)), el("span", { class: "pa-price" }, cents(m.out))));
        }
        const mine = !listed();
        out.push(el("div", { class: "pa-model other", "aria-pressed": String(mine) },
          el("button", { type: "button", class: "pa-model-pick", "aria-pressed": String(mine), onclick: () => {
            picked = "";
            draw();
            other.focus();
            changed();
          } }, mark(), el("span", {}, "Another Model")), mine ? other : null));
      } else {
        out.push(row("Model ID", other));
      }
      if (p.custom) out.push(row("Endpoint", base));
      rows.replaceChildren(...out);
    }
    const switched = () => {
      const p = chosen();
      picked = p.models.length ? p.models[0].id : "";
      other.value = "";
      draw();
      changed();
    };
    who.addEventListener("change", switched);
    if (ways) ways.onchange(switched);
    for (const input of [other, base, key]) input.addEventListener("input", changed);
    const reset = () => {
      who.value = was();
      if (ways) ways.set(start.provider === "dari" ? "key" : "link");
      picked = start.model || "";
      other.value = listed() ? "" : start.model || "";
      base.value = start.base || "";
      key.value = "";
      draw();
      changed();
    };
    reset();
    return {
      side: picker(who),
      nodes: [rows, keyRow],
      key,
      reset,
      onchange: (fn) => listen.push(fn),
      // Dari Link is chosen by connecting it, not by saving.
      differs: () => !chosen().link && (chosen().id !== (start.provider || "") || model() !== (start.model || "") || ((!!chosen().custom || !!chosen().router) && base.value.trim() !== (start.base || ""))),
      body() {
        const out = {}, p = chosen();
        if (who.value && !p.custom) out.provider = p.id;
        if ((p.custom || p.router) && base.value.trim()) out.base_url = base.value.trim();
        if (model()) out.model = model();
        // Dari Link takes no key: one typed before choosing it stays out.
        if (key.value.trim() && !(p && p.link)) out.key = key.value.trim();
        return out;
      },
      chosen: () => chosen().id,
    };
  }

  // part is one card of an agent's page, drawn again only when what it shows changed: a box someone is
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
    for (const name of [...places.keys()]) if (!named(name)) places.delete(name);
    const [name, tab] = at();
    const a = name ? named(name) : null;
    // An agent that is gone leaves its page for the list.
    if (name && !a && onPage()) return void (location.hash = "#persistent");
    show("pa-list", !a);
    show("pa-detail", !!a);
    if (a) return drawAgent(a, MOVED[tab] || tab || "activity");
    show("pa-new", list.can_make);
    const none = list.agents.length === 0;
    show("pa-panel", !none);
    show("pa-empty", none);
    if (none) {
      const empty = $("pa-empty"), key = keyOf([list.off, list.can_make]);
      if (empty.dataset.key === key) return;
      empty.dataset.key = key;
      return empty.replaceChildren(...(list.off
        ? [el("h3", {}, "This Server Runs No Persistent Agents"), el("p", {}, "Whoever runs it sets CONTEXT_DROP_AGENTS_WORKER to a worker's address.")]
        : [el("h3", {}, "No Persistent Agents Yet"),
          el("p", {}, "An agent the server keeps running, for the org or for one person."),
          list.can_make ? el("button", { type: "button", class: "btn primary sm", onclick: newAgent }, icon("plus"), "New Agent") : null]));
    }
    const body = $("pa-rows"), key = keyOf(list.agents.map((x) => [x.name, x.running, x.failed, x.personal, x.owner, x.provider, x.model, x.sources]));
    if (body.dataset.key === key) return;
    body.dataset.key = key;
    body.replaceChildren(...list.agents.map((x) => {
      const [kind, words] = standing(x);
      const reached = x.sources.map((s) => el("span", { class: "pa-source" }, icon(s.kind, "conn-logo"), answersAs(s),
        s.apps.length && !s.apps[0].installed ? el("span", { class: "chip" }, "Not Installed") : null));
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
    if (a.sources.some((s) => s.kind === tab)) tab = "messaging"; // a link to the tab each place had
    if (!tabs.some(([id]) => id === tab)) tab = "activity";
    const box = $("pa-detail");
    let head = box.querySelector(".page-head"), nav = box.querySelector(".pa-tabs"), body = box.querySelector(".pa-stack");
    if (!body) {
      head = el("div", { class: "page-head" });
      nav = el("nav", { class: "pa-tabs", "aria-label": "Parts of This Agent" });
      body = el("div", { class: "pa-stack" });
      box.replaceChildren(head, nav, body);
    }
    const [kind, words] = standing(a);
    const headKey = keyOf([a.name, kind, a.personal, a.owner, a.can_remove, a.provider, a.model, a.sources, a.waiting, a.at, a.by, a.agent]);
    if (head.dataset.key !== headKey) {
      head.dataset.key = headKey;
      const actions = [{ icon: "copy", label: "Copy Agent ID", run: (button) => copyText(a.agent, button, () => {}) },
        { icon: "book", label: "Docs", run: () => window.open(DOCS_PAGE, "_blank", "noopener") },
        ...(a.can_remove ? [null, { icon: "remove", label: "Remove " + a.name + "…", run: () => confirmRemove(named(a.name) || a) }] : [])];
      const made = a.at ? "Made " + day(a.at) + (a.by ? " by " + a.by : "") : "";
      head.replaceChildren(el("div", { class: "heading" },
        el("a", { class: "back", href: "#persistent", "aria-label": "Back to Persistent Agents" }, icon("chevron-left")),
        el("h1", {}, a.name), status(kind, words),
        el("span", { class: "pa-facts" }, el("span", { class: "chip" }, a.personal ? "For " + person(a) : "The Org's"),
          a.model ? el("span", { class: "chip" }, modelLabel(a)) : null,
          a.sources.map((s) => el("span", { class: "chip" }, icon(s.kind, "conn-logo"), answersAs(s))),
          a.waiting ? el("span", { class: "chip" }, a.waiting + " Waiting") : null)),
      el("div", { class: "page-actions" }, el("button", { type: "button", class: "icon-btn", "aria-label": "More for " + a.name, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, "More for " + a.name, made || null) }, icon("more"))));
    }
    const navKey = keyOf([a.name, tab, tabs]);
    if (nav.dataset.key !== navKey) {
      nav.dataset.key = navKey;
      nav.replaceChildren(...tabs.map(([id, title]) => {
        const link = el("a", { href: href(a.name, id), "data-title": title }, title);
        if (id === tab) link.setAttribute("aria-current", "page");
        return link;
      }));
    }
    const draws = { activity, prompt, model, messaging: (a) => a.sources.flatMap((s) => reachedOn(a, s)), machines, permissions };
    const note = tab === "activity" || tab === "machines" || a.can_edit ? null : part(a, "read-only", [a.personal, a.owner, !!me.user], () => readOnly(a));
    sync(body, [note, ...draws[tab](a)].filter(Boolean));
    if (tab === "activity" && body.dataset.tab !== a.name + "/activity") hear();
    body.dataset.tab = a.name + "/" + tab;
  }

  // readOnly says who changes an agent, to someone who doesn't.
  function readOnly(a) {
    if (a.can_edit) return null;
    return el("div", { class: "notice quiet" },
      !me.user ? "Sign in as a person to change this agent."
        : a.personal ? "Only " + person(a) + " changes this agent."
          : "Only an owner of " + (state.org_name || state.org) + " changes this agent.");
  }

  // activity is an agent's conversation, as the Agents page shows any agent's, with a box to message it
  // in for whoever it hears from.
  function activity(a) {
    const failed = a.failed ? part(a, "failed", [a.failed], () => el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + a.failed)) : null;
    const log = part(a, "heard", [a.agent], () => el("div", { class: "entries pa-log", tabindex: "0", role: "log", "aria-label": "What " + a.name + " has been doing" },
      el("p", { class: "muted", role: "status" }, "Loading…")));
    return [failed, log, a.can_message ? part(a, "say", [a.name], () => composer(a)) : null];
  }

  // composer is the box a person messages an agent in. Enter sends it; Shift+Enter starts a new line.
  function composer(a) {
    const box = el("textarea", { class: "input pa-say-input", rows: "1", maxlength: "20000", placeholder: "Message " + a.name, "aria-label": "Message " + a.name });
    const go = el("button", { type: "submit", class: "btn primary", disabled: "" }, "Send");
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const fit = () => {
      box.style.height = "auto";
      box.style.height = Math.min(box.scrollHeight + 2, 200) + "px";
      go.disabled = !box.value.trim();
    };
    box.addEventListener("input", fit);
    const send = () => {
      if (!box.value.trim() || go.disabled) return;
      error.hidden = true;
      working(go, async () => {
        try {
          await api("POST", path(a, "/messages"), { text: box.value });
        } catch (e) {
          return said(error, e.message);
        }
        box.value = "";
        fit();
        follow = true;
        await hear();
        // Its answer comes in a few seconds; the page reads it again before the next poll.
        setTimeout(hear, 2500);
      }).then(fit);
    };
    box.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        send();
      }
    });
    return el("form", { class: "pa-say", onsubmit: (e) => { e.preventDefault(); send(); } }, error, el("div", { class: "pa-say-row" }, box, go));
  }

  // hear reads the conversation of the agent whose Activity is open, and shows what is new in it.
  let follow = false; // a message was just sent: the log goes to its end whatever was scrolled
  let reads = 0; // only the latest read is shown: one that started before it and ends after it is older
  async function hear() {
    const [name, tab] = at();
    const a = list && onPage() && name && (!tab || MOVED[tab] === "activity" || tab === "activity") ? named(name) : null;
    const shown = a && parts.get(a.name + "/heard");
    if (!shown) return;
    const mine = ++reads;
    let entries = [], note = "";
    try {
      entries = (await api("POST", inOrg("read"), { id: a.agent, last: 50 })).entries || [];
      if (!entries.length) note = "Nothing yet.";
    } catch (e) {
      note = "Can't read it right now: " + e.message;
    }
    if (mine !== reads) return;
    const box = shown.node, seen = JSON.stringify([entries, note]);
    if (box.dataset.seen === seen) return;
    // Stay on the newest message unless the reader scrolled up.
    const end = follow || box.dataset.seen === undefined || box.scrollHeight - box.scrollTop - box.clientHeight < 24;
    follow = false;
    box.dataset.seen = seen;
    box.replaceChildren(...(note ? [el("p", { class: "muted" }, note)] : transcript(entries)));
    if (end) box.scrollTop = box.scrollHeight;
  }

  function confirmRemove(a) {
    const forget = tick("Forget its conversation too", false);
    let left = "";
    const go = confirmDo("Remove " + a.name + "?", "It stops, its bot is deleted, and its computer is thrown away.",
      "Remove", "destructive", async () => {
        const out = await api("DELETE", path(a) + (forget.checked ? (me.user ? "&" : "?") + "forget=1" : ""));
        left = (out && out.apps) || "";
      }, async () => {
        location.hash = "#persistent";
        await load();
        if (left) fail(a.name + " is removed, but its bot is still there: " + left);
      });
    go.closest(".actions").before(el("label", { class: "pa-check" }, forget, "Forget Its Conversation Too"));
  }

  function prompt(a) {
    return [part(a, "prompt", [a.prompt || "", a.can_edit, list.max_prompt], () => {
      const was = a.prompt || "";
      const tip = "Added to its system prompt. It follows a change from its next message.";
      if (!a.can_edit) return card("Prompt", { tip }, was ? el("pre", { class: "pa-prompt" }, was) : el("p", { class: "pa-none" }, "None of its own."));
      const box = el("textarea", { class: "pa-prompt-input", rows: "16", maxlength: String(list.max_prompt), spellcheck: "true", "aria-label": "Prompt for " + a.name,
        placeholder: "What it does and how: what it owns, who it answers to, what to leave alone." });
      box.value = was;
      const count = el("span", { class: "pa-count" });
      const foot = saving(() => { box.value = was; typed(); });
      const typed = () => {
        foot.show(box.value.trim() !== was);
        count.textContent = [...box.value].length.toLocaleString() + " / " + list.max_prompt.toLocaleString();
      };
      box.addEventListener("input", typed);
      typed();
      return card("Prompt", { tip, side: count, form: () => edit(a, foot.save, foot.error, { prompt: box.value }) }, box, ...foot.nodes);
    })];
  }

  function model(a) {
    return [part(a, "model", [a.provider, a.model, a.base_url, a.own_key, a.can_edit, list.providers, a.provider === "dari-link" ? a.failed : ""], () => {
      const whose = a.own_key ? "The Org's Own" : "The Server's";
      if (!a.can_edit) {
        const m = provider(a.provider).models.find((x) => x.id === a.model);
        return card("Model", {}, providerName(a) ? row("Provider", providerName(a)) : null, row("Model", a.model ? [modelLabel(a), " ", el("code", { class: "id" }, a.model)] : "None"),
          m && m.in ? row("Price per Million Tokens", cents(m.in) + " in · " + cents(m.out) + " out") : null,
          provider(a.provider).router ? row("Router", a.base_url ? el("span", { class: "id" }, a.base_url) : "The Account's Default")
            : a.base_url ? row("Endpoint", el("span", { class: "id" }, a.base_url)) : null,
          a.provider === "dari-link" ? row("Shared Plans", linked(a) ? "Connected" : "Not Connected") : row("API Key", whose));
      }
      const fields = modelPicker({ provider: a.provider, model: a.model, base: a.base_url, name: a.name, linked: linked(a), failed: a.failed });
      const foot = saving(() => fields.reset());
      // The key it has is its provider's: another provider's model takes that provider's key, and so
      // does any model of its own while it runs on the server's.
      const needsKey = () => fields.differs() && !(a.own_key && fields.chosen() === a.provider);
      const typed = () => {
        const out = fields.body();
        fields.key.placeholder = needsKey() ? "Your key for this model" : a.own_key ? "Saved" : whose;
        foot.show(fields.differs() || !!out.key, !!out.model && (!needsKey() || !!out.key));
      };
      fields.onchange(typed);
      typed();
      return card("Model", { tip: "Prices are per million tokens in and out. A new model or key is tried before it is kept, which can take a minute. The key is sealed on the server and never shown again.",
        side: fields.side, form: () => edit(a, foot.save, foot.error, fields.body()) }, ...fields.nodes, ...foot.nodes);
    }), part(a, "computer", [a.sandbox, a.own_e2b, a.can_edit, list.server_sandbox], () => {
      const account = !a.sandbox ? "None" : a.own_e2b ? "The Org's Own" : "The Server's";
      const facts = [row("Sandbox", a.sandbox ? "E2B" : "None Yet"), row("E2B Account", account)];
      if (!a.can_edit) return card("Computer", {}, ...facts);
      const key = text("E2B API Key", a.own_e2b ? "Saved" : list.server_sandbox ? "Your own, to use your account" : "From e2b.dev", true);
      const foot = saving(() => { key.value = ""; typed(); });
      const typed = () => foot.show(!!key.value.trim());
      key.addEventListener("input", typed);
      return card("Computer", { tip: "Where it runs commands and keeps files. Moving it to another E2B account throws away the computer it has, with what is on it.",
        form: () => edit(a, foot.save, foot.error, { e2b_key: key.value.trim() }) }, ...facts, row("E2B API Key", key), ...foot.nodes);
    })];
  }

  // reachedOn is one place an agent is messaged on its Messaging tab: a small card named for the place,
  // with its bot. What keeps it from being reached there, the org not being connected or its bot not being
  // in yet, is a notice over it, with the way to fix it. An agent with no bot of its own has the channels
  // it was given under it; one with a bot is given a channel by inviting the bot there, in Slack.
  function reachedOn(a, s) {
    if (s.allows) return [part(a, s.kind + "/install", [s, a.can_edit], () => install(a, s)),
      part(a, s.kind + "/contacts", [s, a.can_edit, ownsOrg()], () => contacts(a, s))];
    return [part(a, s.kind + "/install", [s, a.can_edit], () => install(a, s)),
      part(a, s.kind + "/bot", [s, a.personal, a.owner, a.can_edit, ownsOrg()], () => bots(a, s)),
      ownBot(s) ? null : part(a, s.kind + "/channels", [s, a.channels, !!(a.prompt || "").trim(), a.tools.includes("read_" + s.kind), a.can_edit], () => channels(a, s))];
  }

  // ownsOrg is whether the person looking is a signed-in owner of the org.
  const ownsOrg = () => !!(me && me.user && state && state.role === "owner");

  // setUp is the way to the org's connection page for a place, where it is connected and set up.
  const setUp = (s, words, kind = "outline") => el("a", { class: "btn " + kind + " sm", href: "#connections/" + encodeURIComponent(s.kind) }, words);

  // install is the notice for what keeps people from reaching an agent in a place: a bot of the agent's own
  // not in the workspace yet, or, for an agent with no bot and an org that can't make it one, the org not
  // connected there. An installed bot is reached whether or not the org's app is.
  function install(a, s) {
    const notice = (words, act) => el("div", { class: "notice warning pa-install" }, el("span", { class: "pa-install-text" }, icon(s.kind, "conn-logo"), words), act);
    const app = s.apps.find((x) => !x.installed);
    if (!app && !s.connected && !s.apps.length && !s.ready) return notice(s.title + " isn't connected to " + (state.org_name || state.org) + " yet.", setUp(s, "Connect " + s.title, "primary"));
    if (!app) return el("div", { hidden: "" });
    // The link is good for half an hour, so the press opens the one from the latest load.
    const fresh = () => ((((named(a.name) || a).sources.find((x) => x.kind === s.kind) || {}).apps || []).find((x) => x.name === app.name) || {}).install_url || app.install_url;
    return notice("Its bot, " + app.name + ", isn't in " + s.title + " yet.",
      a.can_edit ? el("button", { type: "button", class: "btn primary sm", onclick: () => {
        const url = fresh();
        if (url) window.open(url, "_blank", "noopener");
      } }, "Install in " + s.title, icon("out")) : null);
  }

  // ownBot is an agent's installed bot in a place, if it has one: it hears wherever someone invited it.
  const ownBot = (s) => s.apps.find((x) => x.installed);

  // untagged is whether an agent hears what people say in its channels without tagging anyone: as a status,
  // and the next thing to do where something is missing. It takes the server's say (a model to tell what is
  // the agent's business and, for an agent with no bot of its own, the org's app connected in auto mode), a
  // prompt to weigh messages against, and its tool to read Slack. An agent with a bot hears wherever the
  // bot was invited; one without, in the channels it was given that the org's app is in.
  function untagged(a, s, given) {
    const go = (tab, words) => (a.can_edit ? el("a", { class: "btn outline sm", href: href(a.name, tab) }, words) : null);
    if (!s.overhears) return [status("offline", s.overhear_off || "Off"), s.overhear_setup ? copyRow(s.overhear_setup) : null];
    if (!(a.prompt || "").trim()) return [status("offline", "Needs a Prompt"), go("prompt", "Prompt")];
    if (!a.tools.includes("read_" + s.kind)) return [status("offline", "Read " + s.title + " Tool Off"), go("permissions", "Permissions")];
    const bot = ownBot(s);
    if (bot) return [status("online", "Heard When Relevant"), el("span", { class: "pa-faint" }, "Where " + bot.name + " Is Invited")];
    if (!given.length) return [status("offline", "Needs a Channel")];
    return [status("online", "Heard When Relevant"), el("span", { class: "pa-faint" }, "Where the Org's App Is a Member")];
  }

  // channels are the places an agent posts in and reads beside wherever it is messaged: none, every one,
  // or the ones named. Each is added and taken out as it is pressed.
  function channels(a, s) {
    const given = (a.channels || []).filter((c) => c !== "none");
    const every = given.includes("all");
    const picked = every ? [] : given;
    const where = s.kind + "/channels";
    const error = el("div", { class: "notice error pa-note", role: "alert", hidden: "", "data-error": where });
    const tip = "Beside answering wherever it is messaged, " + a.name + " posts in and reads the channels it is given.";
    // Changes go in one at a time, each made to the channels the one before left, so two made quickly both
    // stay. Those are the card's own once it is drawn from a load that started after the last was saved.
    const save = (control, next) => {
      let q = channelEdits.get(a.name);
      if (!q || (!q.busy && q.after < drawnFrom)) channelEdits.set(a.name, q = { last: Promise.resolve(), now: given, after: 0, busy: 0 });
      q.busy++;
      q.last = q.last.then(() => {
        const list = next(q.now);
        // The card may have been drawn again since: a failure shows on the one on the page.
        const shown = $("pa-detail").querySelector('[data-error="' + where + '"]') || error;
        return change(control, shown, async () => {
          await api("PUT", path(a), { channels: list.length ? list : ["none"] });
          q.now = list;
          q.after = loads;
        });
      }).finally(() => q.busy--);
      return q.last;
    };
    const name = (c) => c.replace(/^#/, "");
    const bot = ownBot(s);
    const heard = row("Untagged Messages", untagged(a, s, given), (bot
      ? "A message that tags nobody, in a channel someone invited its bot, " + bot.name + ", to, reaches it when a model finds it is its business by its prompt. " +
        "Inviting the bot is all it takes: not auto mode, and not the channels here. It answers in the thread under the message, which doesn't give it the channel. "
      : "A message in one of its channels that tags nobody reaches it when the org's " + s.title + " app is in auto mode and a member of the channel, and a model finds it is its business by its prompt. ") +
      "Its Read tool for " + s.title + " in Permissions must be on too. Mentions and DMs don't need any of this.");
    heard.classList.add("pa-heard");
    const rows = every
      ? [el("div", { class: "pa-row pa-channel" }, el("span", { class: "pa-channel-name" }, icon("hash"), "Every Channel"))]
      : picked.map((c) => el("div", { class: "pa-row pa-channel" }, el("span", { class: "pa-channel-name" }, icon("hash"), name(c)),
        a.can_edit ? el("button", { type: "button", class: "icon-btn sm", "aria-label": "Take it out of #" + name(c), title: "Take it out",
          onclick: (e) => save(e.currentTarget, (now) => now.filter((x) => x !== c)) }, icon("x")) : null));
    if (!every && !picked.length) rows.push(el("p", { class: "pa-none" }, "None of its own."));
    // Adding one opens a row to name it in; Enter adds it.
    const box = text("Channel name", "#deploys");
    const adding = el("form", { class: "pa-row pa-channel", hidden: "", onsubmit: (e) => {
      e.preventDefault();
      const more = box.value.split(/[\s,]+/).filter(Boolean).map((c) => "#" + name(c));
      if (more.length) save(box, (now) => (now.includes("all") ? now : [...now, ...more.filter((c) => !now.includes(c))]));
    } }, el("span", { class: "pa-channel-name" }, icon("hash"), box),
      el("span", { class: "pa-acts" }, el("button", { type: "button", class: "btn ghost sm", onclick: () => { adding.hidden = true; box.value = ""; } }, "Cancel"), el("button", { type: "submit", class: "btn primary sm" }, "Add")));
    box.addEventListener("keydown", (e) => { if (e.key === "Escape") { e.stopPropagation(); adding.hidden = true; box.value = ""; } });
    // Which channels: the ones named, or every one, side by side; the ones named take more.
    let side = null;
    if (a.can_edit) {
      const which = choice("Which Channels", [["named", "Named"], ["all", "Every Channel"]], every ? "all" : "named");
      // The choices sit in a fieldset, so both are off while one is saved. The one pressed is what is
      // saved, and a change that fails goes back to what was, with why under the card.
      const set = el("fieldset", { class: "pa-seg-set" }, which.node);
      which.onchange(() => {
        const want = which.value;
        save(set, (now) => (want === "all" ? ["all"] : now.filter((c) => c !== "all")))
          .then((made) => { if (!made) which.set(every ? "all" : "named"); });
      });
      side = el("span", { class: "pa-acts" }, set,
        every ? null : el("button", { type: "button", class: "btn outline sm", onclick: () => { adding.hidden = false; box.focus(); } }, icon("plus"), "Add Channel"));
    }
    return card(s.title + " Channels", { tip, side }, heard, ...rows, adding, error);
  }

  // contacts are who reaches an agent in a place that hears only the people and groups allowed there, as
  // iMessage: each taken back by its ×, and for an owner, one more allowed from a row that opens under them.
  // Only whoever may change the agent is shown them.
  function contacts(a, s) {
    if (!a.can_edit || !s.connected) return el("div", { hidden: "" });
    const error = el("div", { class: "notice error pa-note", role: "alert", hidden: "" });
    const list = s.contacts || [];
    const at = path(a, "/contacts/" + encodeURIComponent(s.kind));
    const rows = list.map((c) => el("div", { class: "pa-row pa-channel" },
      el("span", { class: "pa-channel-name" }, icon(c.group ? "users" : "user"), el("span", { class: "clip" }, c.name), c.shown ? el("span", { class: "pa-faint" }, c.shown) : null),
      el("button", { type: "button", class: "icon-btn sm", "aria-label": "Revoke " + c.name, title: "Revoke",
        onclick: (e) => change(e.currentTarget, error, () => api("DELETE", at + "/" + encodeURIComponent(c.ref))) }, icon("x"))));
    const line = s.answers_as ? el("span", { class: "pa-faint" }, s.answers_as) : null;
    if (!ownsOrg()) return list.length ? card(s.title, { logo: s.kind, side: line }, ...rows, error) : el("div", { hidden: "" });
    // Allowing one: a person by their number or email, or a group by its chat ID, with the name the agent
    // sees. Enter allows it, Escape closes the row.
    const kind = choice("Allow", [["person", "Person"], ["group", "Group"]], "person");
    const name = text("Name", "Name");
    const address = text("Number or Email", "+15551234567");
    kind.onchange(() => {
      const group = kind.value === "group";
      address.placeholder = group ? "Chat ID" : "+15551234567";
      address.setAttribute("aria-label", group ? "Chat ID" : "Number or Email");
    });
    const close = () => { adding.hidden = true; name.value = address.value = ""; };
    const allow = el("button", { type: "submit", class: "btn primary sm" }, "Allow");
    const adding = el("form", { class: "pa-row pa-allow", hidden: "", onsubmit: (e) => {
      e.preventDefault();
      change(allow, error, () => api("POST", at, { address: address.value.trim(), name: name.value.trim(), group: kind.value === "group" }));
    } }, kind.node, name, address, el("span", { class: "pa-acts" }, el("button", { type: "button", class: "btn ghost sm", onclick: close }, "Cancel"), allow));
    adding.addEventListener("keydown", (e) => { if (e.key === "Escape") { e.stopPropagation(); close(); } });
    const side = el("span", { class: "pa-acts" }, line,
      el("button", { type: "button", class: "btn outline sm", onclick: () => { adding.hidden = false; name.focus(); } }, icon("plus"), "Allow"));
    return card(s.title, { logo: s.kind, side }, ...rows, adding, error);
  }

  // bots are how people mention and DM an agent in a place: its bots, with what each is called and whether
  // it is in, or the way to give it one, and whether the agent answers what people say to the org's app.
  function bots(a, s) {
    const error = el("div", { class: "notice error pa-note", role: "alert", hidden: "" });
    // An owner of the org changes a bot's icon, as they do the org's app's on its connection page.
    const iconError = el("div", { class: "notice error pa-note icon-error", role: "alert", hidden: "" });
    const lines = s.apps.map((app) => {
      const state = app.installed ? status("online", "Installed") : status("offline", "Not Installed");
      const name = el("span", { class: "pa-bot" }, app.name, state);
      // Its name and state on the line, and what can be done with it in one menu.
      const actions = [];
      if (ownsOrg() && app.id) actions.push({ icon: "image", label: "Change Icon", run: (button) => changeIcon(button, s.kind, app.id, app.settings_url, s.title, iconError, () => {
        // Said for a few seconds where its state is, which then comes back.
        const said = status("online", "Icon Changed");
        state.replaceWith(said);
        setTimeout(() => said.replaceWith(state), 4000);
      }) });
      if (app.settings_url) actions.push({ icon: "out", label: "Edit in " + s.title, run: () => window.open(app.settings_url, "_blank", "noopener") });
      if (a.can_edit) actions.push(null, { icon: "remove", label: "Remove…", run: () => confirmDo("Remove the Bot " + app.name + "?",
        "Its app is deleted from " + s.title + "." + (s.apps.length === 1 ? " " + a.name + " goes back to answering as the org's app." : ""), "Remove Bot", "destructive",
        () => api("DELETE", path(a, "/apps/" + encodeURIComponent(s.kind) + "/" + encodeURIComponent(app.name))), load) });
      const more = actions.length ? el("button", { type: "button", class: "icon-btn", "aria-label": "More for the bot " + app.name, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, "More for the bot " + app.name) }, icon("more")) : null;
      return row("Bot", [name, more]);
    });
    if (!s.apps.length) {
      // With no bot of its own, the next step is the one the org can take now: a bot, which needs only the
      // org's own app to make bots with, or setting that up once the org is connected.
      let next = null;
      if (a.can_edit && s.ready) {
        next = el("button", { type: "button", class: "btn outline sm", onclick: () => change(next, error, () => api("POST", path(a, "/apps/" + encodeURIComponent(s.kind)))) }, icon("plus"), "Add a Bot");
      } else if (s.connected && a.can_edit) {
        next = setUp(s, "Set Up Bots");
      }
      lines.push(row("Bot", [el("span", { class: "pa-bot" }, "None", el("span", { class: "pa-faint" }, "Answers as the Org's App")), next],
        s.ready ? "A bot of its own is one people @mention, DM, and invite to channels by its name." : "A bot of its own takes the org having its own " + s.title + " app, which an owner sets up once."));
    }
    return card(s.title, { logo: s.kind, tip: "People @mention and DM its bot, and invite the bot to channels, by its name." }, ...lines, iconError, error);
  }

  // machines are the org's machines as an agent has them: whether it reaches each (Permissions says), and
  // whether it starts agents there and in which folders, which only each machine's owner changes, from
  // its terminal. The machines are asked when the tab is open, and again every few seconds while it is.
  function machines(a) {
    const got = places.get(a.name);
    if (!got || (!got.asking && Date.now() - got.at > 10000)) askPlaces(a);
    const starts = a.tools.includes("start_agent");
    const off = starts ? null : part(a, "machines-off", [a.can_edit], () => el("div", { class: "notice warning pa-install" },
      el("span", {}, "Start is off in its tools, so it starts agents nowhere."),
      a.can_edit ? el("a", { class: "btn outline sm", href: href(a.name, "permissions") }, "Permissions") : null));
    return [off, part(a, "machines", [got && got.list, got && got.error, starts, a.can_edit], () => placesCard(a, got, starts))];
  }

  async function askPlaces(a) {
    const got = places.get(a.name) || { at: 0 };
    places.set(a.name, got);
    got.asking = true;
    try {
      got.list = await api("GET", path(a, "/machines"));
      got.error = "";
    } catch (e) {
      got.error = e.message;
    }
    got.at = Date.now();
    got.asking = false;
    if (onPage()) draw();
  }

  function placesCard(a, got, starts) {
    const tip = "Permissions says which machines it reaches. Whether it starts agents on one, and in which folders, is up to that machine: its owner runs `cdrop agent start-here " + a.name + "` there.";
    const side = a.can_edit ? el("a", { class: "btn ghost sm", href: href(a.name, "permissions") }, "Change Reach") : null;
    if (!got || !got.list) {
      return card("Machines", { tip, side }, got && got.error ? el("div", { class: "notice error pa-note", role: "alert" }, "Can't ask the machines: " + got.error)
        : el("p", { class: "pa-none", role: "status" }, "Asking the machines…"));
    }
    if (!got.list.length) return card("Machines", { tip, side }, el("p", { class: "pa-none" }, "No machines in the org yet."));
    // The ones it starts agents on first, then the ones it reaches, then the rest.
    const rank = (m) => (m.given && m.lets ? 0 : m.given ? 1 : 2);
    const sorted = [...got.list].sort((x, y) => rank(x) - rank(y) || x.name.localeCompare(y.name));
    const command = "cdrop agent start-here " + a.name;
    // The command for a machine's owner to run there, copied when pressed; shown, so it can be selected too.
    const copyable = (m, text) => copyCell("start-here/" + a.name + "/" + m.name, text, text, "pa-command");
    const where = (m) => {
      if (!m.given) return el("span", { class: "pa-faint", "aria-label": "Nowhere: it doesn't reach " + m.name }, "—");
      if (!m.lets) return el("span", { class: "pa-place-off" }, el("span", { class: "pa-faint" }, "Not Let In"), copyable(m, command));
      if (!starts) return el("span", { class: "pa-faint" }, "Start Is Off");
      if (m.folders === null) return el("span", { class: "pa-faint" }, m.online ? "Let In, Folders Unknown" : "Let In, Offline");
      if (!m.folders.length) return el("span", { class: "pa-place-off" }, el("span", { class: "pa-warn" }, "No Folders"), copyable(m, command + " DIR"));
      return el("span", { class: "pa-folders" }, m.folders.map((f) => (f === "/" ? el("span", { class: "chip" }, "Anywhere") : el("code", { class: "chip" }, f))),
        m.named ? null : el("span", { class: "pa-faint" }, "Shared"));
    };
    return card("Machines", { tip, side },
      el("div", { class: "pa-place-head" }, el("span", {}, "Machine"), el("span", {}, "Added By"), el("span", {}, "Reaches"), el("span", {}, "Starts Agents In")),
      ...sorted.map((m) => el("div", { class: "pa-place" },
        el("span", { class: "pa-place-name" }, status(m.online ? "online" : "offline", m.name)),
        el("span", { class: "pa-faint" }, m.added_by || "—"),
        el("span", {}, m.given ? "Yes" : "No"),
        where(m))));
  }

  function permissions(a) {
    // The machines people added: a persistent agent's own is the server's.
    const machines = [...new Set([...state.machines.map((m) => m.name), ...a.machines.filter((m) => m !== "*" && m !== "mine")])]
      .filter((m) => !m.startsWith("agent-")).sort();
    return [part(a, "reach", [a.machines, a.people, a.personal, a.owner, a.can_edit, machines], () => {
      const all = a.machines.includes("*"), mine = a.machines.includes("mine");
      const peopleWas = a.people === "org" ? "org" : "owner", was = all ? "*" : mine ? "mine" : "pick";
      const peopleWords = [["org", "Anyone in the Org"], ["owner", "Only " + person(a)]];
      const machineWords = [["*", "Every Machine"], a.personal ? ["mine", person(a) + "'s"] : null, ["pick", "Picked"]];
      if (!a.can_edit) {
        return card("Reach", {}, row("People", peopleWords.find(([v]) => v === peopleWas)[1]),
          row("Agents On", was === "pick" ? a.machines.join(", ") || "No Machine" : machineWords.find((w) => w && w[0] === was)[1]));
      }
      const people = choice("Who it messages and hears from", peopleWords, peopleWas);
      const which = choice("Machines whose agents it reads and messages", machineWords, was);
      const ticks = machines.map((m) => {
        const box = tick(m, was === "pick" && a.machines.includes(m));
        box.value = m;
        return box;
      });
      const picks = ticks.map((box) => pick(el("span", { class: "pa-machine" }, icon("monitor"), box.value), box));
      const none = el("p", { class: "pa-none" }, "No machines in the org yet.");
      const chosen = () => ticks.filter((c) => c.checked).map((c) => c.value);
      const foot = saving(() => {
        people.set(peopleWas);
        which.set(was);
        for (const box of ticks) box.checked = was === "pick" && a.machines.includes(box.value);
        typed();
      });
      const typed = () => {
        for (const node of picks) node.hidden = which.value !== "pick";
        none.hidden = which.value !== "pick" || ticks.length > 0;
        foot.show(people.value !== peopleWas || which.value !== was || (was === "pick" && keyOf(chosen()) !== keyOf([...a.machines].sort())),
          which.value !== "pick" || chosen().length > 0);
      };
      people.onchange(typed);
      which.onchange(typed);
      for (const box of ticks) box.addEventListener("change", typed);
      typed();
      return card("Reach", { form: () => edit(a, foot.save, foot.error, { people: people.value, machines: which.value === "pick" ? chosen() : [which.value] }) },
        row("People", people.node, "Who it messages and hears from."), row("Agents On", which.node, "The machines whose agents it reads and messages."),
        ...picks, none, ...foot.nodes);
    }), part(a, "tools", [a.denied, a.sandbox, a.can_edit, list.tools, list.sandbox_tools], () => {
      const error = el("div", { class: "notice error pa-note", role: "alert", hidden: "" });
      const known = new Set(TOOLS.flatMap(([, words]) => Object.keys(words)));
      const groups = [...TOOLS, ["Other", Object.fromEntries(list.tools.filter((t) => !known.has(t)).map((t) => [t, t]))]];
      // Each tool is pressed in or out, and saved as it is pressed.
      const one = (t, words, group) => {
        const on = !a.denied.includes(t);
        const press = el("button", { type: "button", class: "pa-tool", "aria-pressed": String(on), "data-hold": "tool:" + t,
          title: group + ": " + words + " (" + t + ")", "aria-label": group + ": " + words },
          el("span", { class: "pa-mark" }, icon("check")), words);
        // The tools of a computer are no use without one.
        press.disabled = !a.can_edit || (!a.sandbox && list.sandbox_tools.includes(t));
        press.addEventListener("click", () => edit(a, press, error, on ? { deny: [t] } : { allow: [t] }));
        return press;
      };
      const on = list.tools.filter((t) => !a.denied.includes(t)).length;
      return card("Tools", { tip: "One taken away is one " + a.name + " is never told of.", side: el("span", { class: "pa-count" }, on + " of " + list.tools.length) },
        ...groups.flatMap(([title, words]) => {
          const has = Object.entries(words).filter(([t]) => list.tools.includes(t));
          return has.length ? [row(title, el("div", { class: "pa-tools" }, has.map(([t, w]) => one(t, w, title))))] : [];
        }), error);
    })];
  }

  // ———— A new agent ————

  // newAgent asks what `cdrop agent create` asks: a name, whom it is for, its model where the server has
  // none or another is wanted, a key for its computer where the server has no account, and its prompt.
  function newAgent() {
    const field = (label, input) => el("div", { class: "field left" }, el("span", {}, label), input);
    const name = el("input", { class: "input", placeholder: "ops", maxlength: "41", autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "", "aria-label": "Name" });
    slug(name);
    const forWhom = choice("Whom it works for", [list.can_make_orgs ? ["org", "The Org"] : null, ["me", "Only Me"]], list.can_make_orgs ? "org" : "me");
    const fields = modelFields({ start: {}, first: list.server_model ? "The Server's Model" : "", wrap: field });
    const e2b = text("E2B API key", "From e2b.dev", true);
    const told = el("textarea", { class: "input style-input", rows: "4", maxlength: String(list.max_prompt), placeholder: "What it does and how. It can be given later.", "aria-label": "Prompt" });
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary" }, "Make Agent");
    // With the person's own plans, making the agent goes on to Dari: that is what the button says.
    const typed = () => {
      fields.key.placeholder = fields.chosen() ? "Your key for this model" : "The server's";
      go.textContent = fields.link() ? "Connect With Dari" : "Make Agent";
    };
    fields.onchange(typed);
    typed();
    const form = el("form", { class: "form", onsubmit: (e) => {
      e.preventDefault();
      const body = { name: name.value.trim(), personal: forWhom.value === "me", ...fields.body() };
      const link = fields.link();
      if (!link && !list.server_model && !body.key) return said(error, "This server has no model of its own for persistent agents: choose one and give its key");
      if (!link && fields.chosen() && !body.key) return said(error, "Choosing its model takes a key of your own for that model");
      if (e2b.value.trim()) body.e2b_key = e2b.value.trim();
      if (told.value.trim()) body.prompt = told.value;
      error.hidden = true;
      if (link) {
        // On Dari Link, the person approves at Dari next, and comes back to its Model tab.
        return opening(go, async () => {
          try {
            await api("POST", inOrg("agents"), body);
          } catch (err) {
            said(error, err.message);
            return false;
          }
          return connectLink(body.name, error);
        });
      }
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
      el("div", { class: "pa-two" }, field("Name", name), field("Works For", forWhom.node)),
      ...fields.nodes,
      list.server_sandbox ? null : field("E2B API Key", e2b),
      field("Prompt", told),
      error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog("New Persistent Agent", "The org's takes messages from anyone in it; one of your own works only for you. Its model and keys are tried before it is made.", form);
    name.focus();
  }
  $("pa-new").addEventListener("click", newAgent);

  // The page loads once for the sidebar, which shows it only on a server that has persistent agents, and
  // then with the rest of the org while it is the page on screen.
  let asked = false;
  persistentHooks.render = () => {
    if (asked && !onPage()) return;
    asked = true;
    linkReturned();
    draw();
    load();
  };
  persistentHooks.reset = () => {
    list = null;
    places.clear();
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
