"use strict";

// Hires: the org's hires in a list, and a page for each. A page has tabs: its
// conversation, which people message it in too, then its prompt, its model and computer, each place it
// hears people (whatever messaging extensions the server loads), and what it may reach. Everything `cdrop hire`
// does is done here too: an agent is made, changed, and removed. Whoever an agent belongs to changes it
// (an owner the org's, a person their own); everyone else reads it. This loads after app.js and fills in
// hireHooks.
//
// What agents think and work with is saved once, on the Credentials page (#credentials), under Setup: a person's
// subscriptions, which they sign in to here with a code, model keys, and an E2B key, their own or (an owner's to
// change) the org's. An agent
// made with no key of its own is on what is saved, so with it saved a new agent takes only a name.
(() => {
  const DOCS_PAGE = DOCS + "hires";
  // Core tool labels grouped by domain; extension tools and their labels come dynamically from list.extension_tools.
  const TOOLS = [
    ["Agents", { list_agents: "List", read_agent: "Read", message_agent: "Message", ask_agent: "Ask", agent_messages: "Read Their Messages", start_agent: "Start", stop_agent: "Stop", list_sessions: "List Machines' Sessions" }],
    ["People", { list_people: "List" }],
    ["Mods", { list_mods: "List", call_mod: "Run" }],
    ["Its Computer", { bash: "Run Commands", read: "Read Files", write: "Write Files", edit: "Edit Files" }],
  ];
  // The tabs every agent has. One for each place it hears people comes between them, as the server lists them.
  const FIRST = [["activity", "Activity"], ["prompt", "Prompt"], ["model", "Model & Computer"]];
  const LAST = [["machines", "Machines"], ["permissions", "Permissions"]];
  // Tabs that were once their own, for a link kept from then.
  const MOVED = { overview: "activity", computer: "model", access: "permissions", tools: "permissions" };

  // CREDS is a person's own connection with Dari, where an agent's name would be: no agent can be named it.
  const CREDS = "~credentials";
  let list = null; // what the server last said: the agents, and what any of them can be given
  // creds are the saved credentials, the org's and the viewer's own (mine, null for a machine's session), and
  // dari what the viewer's connection with Dari serves now, asked when the Credentials page opens.
  let creds = null;
  let dari = null;
  let whose = "mine"; // whose credentials the Credentials page shows
  let dariAsked = false;
  let loads = 0; // only the latest load is drawn
  let tips = 0;
  const parts = new Map(); // agent and card → the card as drawn, and what it was drawn from
  // agent → the org's machines as it has them, which are asked where it starts agents: when, and what came
  const places = new Map();
  // agent → its API keys and where apps send to, asked when its API tab is open: when, and what came; and
  // the key made last from here, shown until the page is left
  const apiKeys = new Map();

  const onPage = () => page() === "hires";
  const onCreds = () => page() === "credentials";
  const at = () => location.hash.slice(1).split("/").slice(1).map(decodeURIComponent); // [agent, tab]
  const href = (name, tab) => "#hires/" + encodeURIComponent(name) + (tab && tab !== "activity" ? "/" + encodeURIComponent(tab) : "");
  const path = (a, rest) => inOrg("agents/" + encodeURIComponent(a.name) + (rest || ""));
  // An install link is made anew for every load, so it is no change to what is shown.
  const keyOf = (data) => JSON.stringify(data, (k, v) => (k === "install_url" ? undefined : v));
  const named = (name) => list.agents.find((a) => a.name === name);
  const provider = (id) => list.providers.find((p) => p.id === id) || { id, name: id, models: [] };
  // Every place people message an agent is a card on its one Messaging tab. The
  // apps that message it over the API have a tab of their own, which only whoever changes it sees.
  const tabsOf = (a) => [...FIRST, ...(a.sources.length ? [["messaging", "Messaging"]] : []), ...(a.can_edit ? [["api", "API"]] : []), ...LAST];
  const linked = (a) => a.provider === "dari-link" && a.own_key;
  const credsPath = (rest, query) => {
    const p = inOrg("agent-credentials" + (rest || ""));
    return query ? p + (p.includes("?") ? "&" : "?") + query : p;
  };
  // savedFor are the saved credentials an agent the viewer makes or changes can be put on, in the order the
  // server looks: the org's and then their own for the org's agent, and only their own for one of theirs.
  const savedFor = (personal) => (creds ? [personal ? [] : creds.org, creds.mine || []] : []);
  const savedKind = (personal, kind) => savedFor(personal).flat().find((i) => i.kind === kind);
  // savedModel is what a new agent given nothing thinks with, as the server looks: a subscription that is signed
  // in, then their connection with Dari, then the key saved last.
  const savedModel = (personal) => {
    const latest = (items) => items.sort((x, y) => (x.at < y.at ? 1 : -1))[0];
    for (const items of savedFor(personal)) {
      const sub = latest(items.filter((i) => i.subscription && !i.reconnect && (i.models || []).length));
      if (sub) return sub;
      const link = creds.dari && items.find((i) => i.kind === "dari-link");
      if (link) return link;
      const key = latest(items.filter((i) => i.kind !== "dari-link" && i.kind !== "e2b" && !i.subscription));
      if (key) return key;
    }
    return null;
  };
  const keyName = (kind) => (kind === "custom" ? "Endpoint" : provider(kind).name);
  const subName = (i) => i.name || keyName(i.kind);
  const savedName = (i) => (i.kind === "dari-link" ? "Your Subscription" : i.subscription ? "Your " + subName(i) + " Subscription" : "Saved " + keyName(i.kind) + " Key");
  // subKinds are the kinds of subscription a person signs in to on this server, which then keeps the sign-in.
  const subKinds = () => (creds && creds.subscriptions) || [];
  // from is whose saved credentials an agent is on, as the server names them: the org's, or a person's.
  const from = (id) => (id === "org" ? "The Org's" : id + "'s");

  // connectLink sends the browser to Dari to approve an agent thinking with the person's own plans, and says
  // whether it did. Dari sends it back to the agent's Model tab, #hires/NAME/model=OUTCOME.
  async function connectLink(name, error) {
    if (error) error.hidden = true;
    try {
      // The Credentials page connects the person alone; an agent's name puts that agent on the connection too.
      const res = await api("POST", inOrg("connections/agents/items/" + encodeURIComponent(name) + "/connect"));
      location.href = res.url;
      return true;
    } catch (err) {
      if (error) said(error, err.message);
      else fail((gatewayLink() ? "Couldn't connect your subscription: " : "Couldn't connect with Dari: ") + err.message);
      return false;
    }
  }
  // opening is a button's look while the browser goes to Dari: it stays that way once it has gone.
  async function opening(button, fn) {
    const label = button.textContent;
    button.disabled = true;
    button.textContent = gatewayLink() ? "Opening…" : "Opening Dari…";
    if (await fn()) return;
    button.disabled = false;
    button.textContent = label;
  }
  // DARI_MANAGE is where a person manages what they share through Dari, and disconnects it. A connection made
  // at a gateway the server's operator runs says where its own page is.
  const DARI_MANAGE = "https://link.dari.dev";
  // ownGateway is whether subscriptions connect at such a gateway, which takes one ChatGPT plan and nothing else.
  const ownGateway = () => !!creds && !!creds.gateway;
  // gatewayLink is whether people's subscriptions connect at that gateway, as the hires' list says: they are
  // then theirs, not Dari's, and the agent's pages say so.
  const gatewayLink = () => !!list && list.providers.some((p) => p.link && p.own);
  const LINK_REFUSED = {
    cancelled: "It wasn't allowed at Dari, so the agent thinks with what it had.",
    expired: "That approval expired or was used already. Connect with Dari again.",
    keys: "That connection shares API keys. A hire uses only the plans you share through Dari: connect again and share only plans.",
    device: "That connection shares a plan kept on your computer, so the agent would stop whenever it is off. Connect again and connect the plan for Dari to keep.",
    noplans: "That connection shares no plan a hire can use. Connect again and share a ChatGPT, Grok, OpenCode Go or Vercel plan.",
    oneplan: "That connection is not one ChatGPT plan kept by this server's gateway. Connect again and share one ChatGPT plan, and nothing else.",
    forbidden: "You can no longer change this agent.",
    failed: "Dari couldn't be connected. Try again; if it keeps failing, the server's log says why.",
  };
  // linkReturned takes the address Dari's approval comes back to and leaves the agent's Model tab, saying what
  // went wrong, if anything did.
  function linkReturned() {
    // Dari comes back to an agent's Model tab, or to the Credentials page.
    const back = /^#(hires\/[^/=]+\/model|credentials\/dari)=(\w+)$/.exec(location.hash);
    if (!back) return;
    const agent = back[1] !== "credentials/dari";
    history.replaceState(null, "", location.pathname + location.search + "#" + (agent ? back[1] : "credentials"));
    if (back[2] === "connected") return;
    const gw = gatewayLink() ? {
      cancelled: agent ? "It wasn't allowed, so the agent thinks with what it had." : "It wasn't allowed, so nothing changed.",
      expired: "That approval expired or was used already. Connect your subscription again.",
      failed: "Your subscription couldn't be connected. Try again; if it keeps failing, the server's log says why.",
      ...(agent ? {} : { forbidden: "You can no longer connect a subscription here." }),
    } : null;
    const why = gw ? { ...LINK_REFUSED, ...gw } : agent ? LINK_REFUSED : { ...LINK_REFUSED, cancelled: "It wasn't allowed at Dari, so nothing changed.", forbidden: "You can no longer connect with Dari here." };
    openDialog(agent && !gw ? "Not Connected With Dari" : "Subscription Not Connected", "", el("p", { class: "dialog-text" }, why[back[2]] || why.failed),
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn primary", onclick: () => $("dialog").close() }, "OK")));
  }

  let loading = false;
  async function load() {
    loading = true;
    const mine = ++loads;
    try {
      // A server from before credentials were saved has none.
      const [res, saved] = await Promise.all([api("GET", inOrg("agents")), api("GET", credsPath()).catch(() => null)]);
      if (mine !== loads) return;
      list = res;
      creds = saved;
    } catch (e) {
      if (mine !== loads) return;
      // A server with no hires has no such page.
      if (e.status === 404) {
        list = null;
        if (onPage() || onCreds()) location.hash = "#agents";
        return;
      }
      if (onPage() || onCreds()) fail("Couldn't load the hires: " + e.message);
      return;
    } finally {
      if (mine === loads) loading = false;
    }
    draw();
    hear();
  }

  // ———— Small pieces ————

  // standing is how an agent is doing, as a status and the words for it.
  const standing = (a) => (a.failed ? ["blocked", "Model Failed"] : a.running ? ["online", "Running"] : ["offline", "Not Running"]);
  const person = (a) => a.owner || "Its Person";
  // Dari Link is Dari with the person's subscriptions, as people choose it.
  const providerName = (a) => (a.provider === "dari-link" ? linkName(a) : a.provider && a.provider !== "custom" ? provider(a.provider).name : "");
  // linkName is what the agent's model is on, connected with the person's subscription: Dari's, or one at the
  // server's own gateway.
  // atGateway is whether a hire's connection is at the server's own gateway, by where it is kept (link_at): one
  // made with Dari before the server had a gateway is Dari's until it is connected again. One not made yet will
  // be at the gateway where the server has one.
  const atGateway = (linkAt) => (linkAt ? linkAt === "gateway" : gatewayLink());
  const linkName = (a) => (atGateway(a.link_at) ? "Subscription" : "Dari");
  // savedManage is where the viewer's own saved connection is managed, if they have one, and savedAtGateway
  // whether that is the server's gateway.
  const savedManage = () => ((creds && creds.mine) || []).filter((i) => i.kind === "dari-link").map((i) => i.manage)[0] || "";
  const savedAtGateway = () => (savedManage() ? savedManage() !== DARI_MANAGE : gatewayLink());
  // shownLinkID is a subscription's model as it is shown: at the server's own gateway, without Dari's prefix.
  const shownLinkID = (id, linkAt) => (atGateway(linkAt) ? id.replace(/^dari\/model\//, "") : id);
  // cents writes a price under a dollar to the cent: $0.1 as $0.10.
  const cents = (price) => (price ? price.replace(/^(\$\d*\.\d)$/, "$10") : "–");
  // linkModel is what an agent on Dari Link thinks with: Dari's router, over all the plans it shares, or one
  // of their models, without Dari's prefix (gpt-5.5 for dari/model/openai/gpt-5.5).
  const linkModel = (a) => (!a.model || a.model === "dari/routing" ? "" : a.model.slice(a.model.lastIndexOf("/") + 1));
  const modelName = (a) => (a.model ? (providerName(a) ? providerName(a) + " · " : "") + (a.provider === "dari-link" ? linkModel(a) || "Your Subscriptions" : a.model) : "None");
  // modelLabel is a model by the name people know it by, where the catalog has it.
  const modelLabel = (a) => (a.provider === "dari-link" ? linkModel(a) || linkName(a) : (provider(a.provider).models.find((m) => m.id === a.model) || { name: a.model }).name);
  // answersAs is whom people see an agent as in one of the places it hears them.
  const answersAs = (s) => (s.apps.length ? s.apps[0].name : "The Org's App");
  // pictureOf is the picture an agent shows: its own, or else the one its bot shows people somewhere.
  const pictureOf = (a) => a.photo || (a.sources.flatMap((s) => s.apps).find((app) => app.icon) || {}).icon || "";
  // agentAvatar is an agent's picture, or the initials of its name.
  const agentAvatar = (a, cls) => fillAvatar(el("span", { class: "avatar agent-avatar" + (cls ? " " + cls : ""), "aria-hidden": "true" }),
    pictureOf(a), initials(a.name.replace(/[-_.]+/g, " ")));
  // photoPath is where an agent's picture is changed. It names the agent as this page has it, by when it was
  // made: one removed and made again since is another agent, and the server refuses the change.
  const photoPath = (a, rest) => {
    const p = path(a, "/photo" + (rest || ""));
    return p + (p.includes("?") ? "&" : "?") + "at=" + encodeURIComponent(a.at || "");
  };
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
    const id = "hire-tip-" + ++tips;
    return el("span", { class: "help" },
      el("button", { type: "button", "aria-label": "About " + about, "aria-describedby": id }, icon("help")),
      el("span", { class: "tip", role: "tooltip", id }, words));
  }
  // card is one square box of a page: its title, with something on the right of it, over its rows.
  function card(title, { tip, side, form, logo } = {}, ...body) {
    const head = title ? el("div", { class: "hire-card-head" }, el("div", { class: "heading" }, logo ? icon(logo, "conn-logo") : null, el("h2", {}, title), tip ? help(title, tip) : null), side || null) : null;
    const node = el(form ? "form" : "section", { class: "hire-card", ...(title ? { "aria-label": title } : {}) }, head, ...body);
    if (form) node.addEventListener("submit", (e) => { e.preventDefault(); form(); });
    return node;
  }
  // row is a label on the left and what it has on the right: a value, or the control that changes it.
  const row = (label, value, tip) => el("div", { class: "hire-row" },
    el("span", { class: "hire-label" }, label, tip ? help(label, tip) : null),
    el("div", { class: "hire-value" + (value instanceof Node && value.matches(".input, .select") ? " wide" : "") }, value));
  // pick is a row to tick: the whole row is the tick's label.
  function pick(label, box, tip) {
    return el("label", { class: "hire-row hire-pick" }, el("span", { class: "hire-label" }, label, tip ? help(label, tip) : null), box);
  }
  const tick = (label, on, hold) => {
    const box = el("input", { type: "checkbox", class: "hire-box", "aria-label": label, ...(hold ? { "data-hold": hold } : {}) });
    box.checked = on;
    return box;
  };
  // choice is a few choices side by side, one of them pressed.
  function choice(label, options, value) {
    const listen = [];
    const node = el("div", { class: "hire-seg", role: "group", "aria-label": label });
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
  // At the server's own gateway a subscription is a provider of its own, beside Dari's API key.
  const linkProvider = () => list.providers.find((p) => p.link);
  // A kind of subscription is offered once the viewer has signed in to one, or where it is the one an agent is on.
  const shownProviders = (keysOnly, on) => list.providers.filter((p) => (p.sub ? !keysOnly && (p.models.length > 0 || p.id === on) : !p.link || (p.own && !keysOnly)));
  // dariWays is the choice between the two, where both are offered; null where only a key is.
  const dariWays = (start) => (linkProvider() && !gatewayLink()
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
    const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
    const save = el("button", { type: "submit", class: "btn primary sm" }, "Save");
    const foot = el("div", { class: "hire-foot", hidden: "" }, el("button", { type: "button", class: "btn outline sm", onclick: undo }, "Discard"), save);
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
      if (hold && !$("hire-detail").contains(document.activeElement)) $("hire-detail").querySelector('[data-hold="' + hold + '"]')?.focus();
      return true;
    });
  }
  const edit = (a, control, error, body) => change(control, error, () => api("PUT", path(a), body));

  // modelFields are what choosing a model takes: whose it is, which of theirs, and the key for it. start is
  // the model there already, which the fields open on. first, if given, is a choice before the providers
  // that names none of them: what is saved, or the server's own model. wrap puts a label to each field.
  // keysOnly leaves out what takes no key, connecting with Dari.
  function modelFields({ start, first, wrap, keysOnly }) {
    const none = el("option", { value: "" }, first || "");
    const who = el("select", { "aria-label": "Provider" }, first ? none : null,
      shownProviders(keysOnly).map((p) => el("option", { value: p.id }, p.name)));
    const ways = keysOnly ? null : dariWays(start.provider === "dari" ? "key" : "link");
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
      otherField.hidden = !p || p.router || p.link || p.sub || (p.models.length > 0 && which.value !== "");
      // Dari Link takes no key: the person approves at Dari once the agent is made. Nor does a subscription,
      // what is saved, or the server's own model.
      keyField.hidden = p ? !!p.link || !!p.sub : none.parentNode;
      baseField.hidden = !p || !p.custom;
      routerField.hidden = !p || !p.router;
      for (const fn of listen) fn();
    };
    // offer lists the models of the provider chosen, with the one asked for picked: one of the list, or
    // one typed by its ID. With none asked for, it is the provider's usual one, its first.
    const offer = (want) => {
      const p = chosen() || { models: [] };
      // A subscription serves the models it lists, and no other.
      which.replaceChildren(...p.models.map((m) => el("option", { value: m.id }, m.name)), p.sub ? null : el("option", { value: "" }, "Another Model…"));
      const listed = p.models.some((m) => m.id === want);
      which.value = want ? (listed ? want : "") : p.models.length ? p.models[0].id : "";
      other.value = want && !listed ? want : "";
      typed();
    };
    const reset = () => {
      const was = start.provider === "dari-link" && !gatewayLink() ? "dari" : start.provider;
      who.value = was && shownProviders(keysOnly).some((p) => p.id === was) ? was : none.parentNode ? "" : who.options[0].value;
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
        // What takes no key gets none: one typed before choosing it stays out.
        if (key.value.trim() && !keyField.hidden) out.key = key.value.trim();
        return out;
      },
      chosen: () => who.value,
      link: () => !!chosen() && !!chosen().link,
      // setFirst names the choice before the providers, and chooses it, or takes that choice away.
      setFirst(label) {
        const had = none.parentNode, on = had && !who.value;
        none.textContent = label;
        if (label && !had) who.prepend(none);
        if (!label && had) none.remove();
        // One there for the first time is chosen; whoever had chosen it, now gone, is on the first provider.
        if (label ? had : !on) return typed();
        who.value = label ? "" : who.options[0].value;
        offer("");
      },
    };
  }

  // modelPicker chooses an agent's model: its provider above, then that provider's models in a list with
  // what each costs, or a model's ID for a provider with none listed, and the key. start is the model it
  // has, which it opens on.
  function modelPicker(start) {
    const was = () => (start.provider === "dari-link" && !gatewayLink() ? "dari" : start.provider || "");
    const who = el("select", { "aria-label": "Provider" }, !start.provider ? el("option", { value: "" }, "The Server's Model") : null,
      shownProviders(false, start.provider).map((p) => el("option", { value: p.id }, p.custom ? "Custom" : p.own && start.provider === "dari-link" && !atGateway(start.link_at) ? "Dari Subscription" : p.name)));
    const ways = dariWays(start.provider === "dari" ? "key" : "link");
    const waysRow = ways ? row("Use", ways.node, "Your subscriptions: you connect with Dari and choose which plans to share with Context Drop. A Dari API key: you paste a key, and Dari's hosted router answers on your Dari account, with no subscription of yours.") : null;
    let picked = start.model || ""; // a model of the list; any other is typed in other
    const other = text("Model ID", "As its provider names it");
    const base = text("Endpoint", "https://…/v1");
    const key = text("API Key", "", true);
    const rows = el("div", { class: "hire-models" });
    const keyRow = row("API Key", key);
    const linkError = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
    const listen = [];
    const changed = () => { for (const fn of listen) fn(); };
    const chosen = () => pickedProvider(who.value, ways) || provider("");
    const listed = () => chosen().models.some((m) => m.id === picked);
    const model = () => (chosen().link || listed() ? picked : other.value.trim());
    const mark = () => el("span", { class: "hire-mark" }, icon("check"));
    // Connected with Dari, the agent thinks with Dari's router or a model of the plans it shares, as Dari
    // says its connection serves them now: linkChoices once Dari has said, or linkWhy why it couldn't. linkEnded is
    // why only Reconnect serves it again, as Dari says: it shares a plan kept on the person's computer ("device"), a plan's
    // sign-in ended ("sign_in") or it shares no plan ("no_plan").
    const connected = start.linked && start.provider === "dari-link";
    let linkChoices = null, linkWhy = "", linkEnded = "";
    const linkManage = start.manage || DARI_MANAGE;
    if (connected) {
      api("GET", inOrg("agents/" + encodeURIComponent(start.name) + "/link-models"))
        .then((res) => { linkChoices = res.models; linkEnded = res.reconnect || ""; }, (err) => { linkWhy = err.message; })
        .then(() => draw());
    }
    function draw() {
      const p = chosen(), out = [];
      base.placeholder = p.router ? "Your Default Router" : "https://…/v1";
      base.setAttribute("aria-label", p.router ? "Router" : "Endpoint");
      keyRow.hidden = !!p.link || !!p.sub;
      if (who.value === "dari" && waysRow) out.push(waysRow);
      if (!who.value) {
        out.push(row("Model", "The Server's"));
      } else if (p.link) {
        // Dari Link takes no key and no model: the person approves at Dari, and the router picks.
        if (start.linked && start.provider === "dari-link") {
          // The connection's state sits by the label. Reconnect is there only once Dari says nothing else serves it:
          // it signs the plans in again, and Dari ends the old connection.
          const again = linkEnded ? el("button", { type: "button", class: "btn outline sm", onclick: () => opening(again, () => connectLink(start.name, linkError)) }, "Reconnect") : null;
          const state = el("span", { class: "status hire-link-state" + (linkEnded ? " ended" : "") }, el("span", { class: "dot" }), linkEnded === "no_plan" ? "Shares No Plan" : linkEnded === "device" ? "Kept On Your Computer" : linkEnded ? "Sign-In Ended" : "Connected");
          out.push(el("div", { class: "hire-row" },
            el("span", { class: "hire-label" }, "Shared Plans",
              help("Shared Plans", linkManage === DARI_MANAGE ? "You choose at Dari which plans it shares, and disconnect it there. A plan Dari keeps answers while your computer is off."
                : "It shares one ChatGPT plan, kept by this server's gateway, which answers while your computer is off. You disconnect it there."), state),
            el("div", { class: "hire-value" }, el("a", { class: "link", href: linkManage, target: "_blank", rel: "noopener" }, "Manage", icon("out")), again)), linkError);
          // Why the last message got no answer, such as a plan at its usage limit.
          if (start.failed) out.push(el("div", { class: "notice warning hire-note", role: "status" }, start.failed));
          if (linkChoices && linkChoices.length) {
            out.push(el("div", { class: "hire-model-head" }, el("span", {}, "Model"), el("span", { class: "hire-plan" }, "Plan")));
            for (const m of linkChoices) {
              out.push(el("button", { type: "button", class: "hire-model", "aria-pressed": String(m.id === picked), onclick: () => {
                picked = m.id;
                draw();
                changed();
              } }, mark(), el("span", { class: "hire-model-name" }, el("span", {}, m.name), el("code", {}, shownLinkID(m.id, start.link_at))), el("span", { class: "hire-plan" }, m.plan || "Every Plan")));
            }
          } else if (linkWhy) {
            out.push(el("div", { class: "notice error hire-note", role: "alert" }, sentence(linkWhy)));
          }
        } else if (start.join) {
          // Their connection is saved already: the agent is put on it with no approval of its own.
          const go = el("button", { type: "button", class: "btn primary sm", onclick: () => start.join(go, linkError) }, "Use Your Connection");
          out.push(row(savedAtGateway() ? "Your Subscription" : "Your Plans, Through Dari", go), linkError);
        } else {
          const go = el("button", { type: "button", class: "btn primary sm", onclick: () => opening(go, () => connectLink(start.name, linkError)) }, gatewayLink() ? "Connect Subscription" : "Connect With Dari");
          out.push(row("Share a plan you pay for", go, ownGateway()
            ? "This server's gateway asks for one ChatGPT plan to share with Context Drop, and keeps it answering while your computer is off. A connection that shares anything else is refused."
            : "Dari asks which of your plans, such as ChatGPT or Grok, to share with Context Drop. A plan Dari keeps answers while your computer is off; a connection that shares an API key is refused."), linkError);
        }
      } else if (p.sub) {
        // A subscription takes no key, and serves the models it lists: those of the viewer's own, where they
        // have signed in to one, and else only the one the agent is on, of someone else's.
        if (start.failed && start.provider === p.id) out.push(el("div", { class: "notice warning hire-note", role: "status" }, start.failed));
        if (!p.models.length) out.push(row("Model", el("code", { class: "id" }, picked)));
        for (const m of p.models) {
          out.push(el("button", { type: "button", class: "hire-model", "aria-pressed": String(m.id === picked), onclick: () => {
            picked = m.id;
            draw();
            changed();
          } }, mark(), el("span", { class: "hire-model-name" }, el("span", {}, m.name), el("code", {}, m.id))));
        }
      } else if (p.router) {
        // A router picks the model for each request: what is chosen is which router.
        out.push(row("Router", base, "Its endpoint, from the Dari dashboard or `dari router get`. Empty is the account's default router."));
      } else if (p.models.length) {
        out.push(el("div", { class: "hire-model-head" }, el("span", {}, "Model"), el("span", {}, "In"), el("span", {}, "Out")));
        for (const m of p.models) {
          out.push(el("button", { type: "button", class: "hire-model", "aria-pressed": String(m.id === picked), onclick: () => {
            picked = m.id;
            draw();
            changed();
          } }, mark(), el("span", { class: "hire-model-name" }, el("span", {}, m.name), el("code", {}, m.id)), el("span", { class: "hire-price" }, cents(m.in)), el("span", { class: "hire-price" }, cents(m.out))));
        }
        const mine = !listed();
        out.push(el("div", { class: "hire-model other", "aria-pressed": String(mine) },
          el("button", { type: "button", class: "hire-model-pick", "aria-pressed": String(mine), onclick: () => {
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
      picked = p.link && connected ? start.model || "" : p.models.length ? p.models[0].id : "";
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
      // Dari Link is chosen by connecting it, not by saving; once connected, which of its models is saved.
      differs: () => (chosen().link ? connected && model() !== (start.model || "")
        : chosen().id !== (start.provider || "") || model() !== (start.model || "") || ((!!chosen().custom || !!chosen().router) && base.value.trim() !== (start.base || ""))),
      body() {
        const out = {}, p = chosen();
        if (who.value && !p.custom) out.provider = p.id;
        if ((p.custom || p.router) && base.value.trim()) out.base_url = base.value.trim();
        if (model()) out.model = model();
        // Dari Link and a subscription take no key: one typed before choosing it stays out.
        if (key.value.trim() && !(p && (p.link || p.sub))) out.key = key.value.trim();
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
    $("n-hires").textContent = list.agents.length || "";
    for (const where of [...parts.keys()]) if (!named(where.split("/")[0])) parts.delete(where);
    for (const name of [...places.keys()]) if (!named(name)) places.delete(name);
    for (const id of toolEdits.keys()) if (!list.agents.some(x => x.agent === id)) toolEdits.delete(id);
    // Credentials are there for whoever has some to change: a person their own, an owner the org's.
    const saves = !!creds && (!!creds.mine || creds.can_org);
    show("nav-credentials", saves);
    if (!onCreds()) dariAsked = false;
    else if (!saves) return void (location.hash = "#agents");
    else return drawCreds();
    const [name, tab] = at();
    const a = name ? named(name) : null;
    // Old bookmarks and Dari callbacks still point at the same agent.
    if (name && !a && onPage()) {
      const current = list.agents.find((x) => x.names?.includes(name));
      if (current) return location.replace(href(current.name, tab));
    }
    // An agent that is gone leaves its page for the list.
    if (name && !a && onPage()) return void (location.hash = "#hires");
    show("hire-list", !a);
    show("hire-detail", !!a);
    if (a) return drawAgent(a, MOVED[tab] || tab || "activity");
    show("hire-new", list.can_make);
    const none = list.agents.length === 0;
    show("hire-panel", !none);
    show("hire-empty", none);
    if (none) {
      const empty = $("hire-empty"), key = keyOf([list.off, list.can_make]);
      if (empty.dataset.key === key) return;
      empty.dataset.key = key;
      return empty.replaceChildren(...(list.off
        ? [el("h3", {}, "This Server Runs No Hires"), el("p", {}, "Whoever runs it sets CONTEXT_DROP_AGENTS_WORKER to a worker's address.")]
        : [el("h3", {}, "No Hires Yet"),
          el("p", {}, "An agent the server keeps running, for the org or for one person."),
          list.can_make ? el("button", { type: "button", class: "btn primary sm", onclick: newAgent }, icon("plus"), "New Hire") : null]));
    }
    const body = $("hire-rows"), key = keyOf(list.agents.map((x) => [x.name, x.running, x.failed, x.personal, x.owner, x.provider, x.model, x.link_at, x.sources, x.photo]));
    if (body.dataset.key === key) return;
    body.dataset.key = key;
    body.replaceChildren(...list.agents.map((x) => {
      const [kind, words] = standing(x);
      const reached = x.sources.map((s) => el("span", { class: "hire-source" }, icon(s.kind, "conn-logo"), answersAs(s),
        s.apps.length && !s.apps[0].installed ? el("span", { class: "chip" }, "Not Installed") : null));
      return el("tr", { class: "mod-row", onclick: () => { location.hash = href(x.name); } },
        el("td", {}, el("a", { class: "hire-name", href: href(x.name), onclick: (e) => e.stopPropagation() }, agentAvatar(x), x.name)),
        el("td", {}, status(kind, words)),
        el("td", {}, x.personal ? x.owner || "One Person" : "The Org"),
        el("td", { class: "muted" }, modelName(x)),
        el("td", {}, el("div", { class: "hire-sources" }, reached)));
    }));
  }

  // ———— An agent's page ————

  // Reveal only the clipped edge. scrollIntoView would also move the page when a
  // resize finds the reader halfway down a long settings tab.
  function revealTab(nav) {
    const link = nav.querySelector("[aria-current]");
    if (!link) return;
    const row = nav.getBoundingClientRect(), tab = link.getBoundingClientRect();
    if (tab.left < row.left) nav.scrollLeft -= Math.ceil(row.left - tab.left);
    else if (tab.right > row.right) nav.scrollLeft += Math.ceil(tab.right - row.right);
  }

  // Both the available width and the widths of earlier labels (web fonts) can change.
  const tabSizes = new ResizeObserver(() => revealTab($("hire-detail").querySelector(".hire-tabs")));

  function drawAgent(a, tab) {
    const tabs = tabsOf(a);
    if (a.sources.some((s) => s.kind === tab)) tab = "messaging"; // a link to the tab each place had
    if (!tabs.some(([id]) => id === tab)) tab = "activity";
    const box = $("hire-detail");
    let head = box.querySelector(".page-head"), nav = box.querySelector(".hire-tabs"), body = box.querySelector(".hire-stack");
    if (!body) {
      head = el("div", { class: "page-head" });
      nav = el("nav", { class: "hire-tabs", "aria-label": "Parts of This Agent" });
      body = el("div", { class: "hire-stack" });
      box.replaceChildren(head, el("div", { class: "notice hire-picture-note", role: "status", hidden: "" }), nav, body);
    }
    drawPictureNote(a.name);
    const [kind, words] = standing(a);
    const headKey = keyOf([a.name, kind, a.personal, a.owner, a.can_remove, a.provider, a.model, a.link_at, a.sources, a.waiting, a.at, a.by, a.agent, a.photo, a.can_edit]);
    if (head.dataset.key !== headKey) {
      head.dataset.key = headKey;
      const actions = [{ icon: "copy", label: "Copy Agent ID", run: (button) => copyText("agent-" + a.name, button, () => {}) },
        ...(a.can_edit ? [{ icon: "pencil", label: "Rename…", run: () => renameAgent(a) }] : []),
        { icon: "book", label: "Docs", run: () => window.open(DOCS_PAGE, "_blank", "noopener") },
        ...(a.can_remove ? [null, { icon: "remove", label: "Remove " + a.name + "…", run: () => confirmRemove(named(a.name) || a) }] : [])];
      const made = a.at ? "Made " + day(a.at) + (a.by ? " by " + a.by : "") : "";
      head.replaceChildren(el("div", { class: "heading" },
        el("a", { class: "back", href: "#hires", "aria-label": "Back to Hires" }, icon("chevron-left")),
        a.can_edit ? pictureButton(a) : agentAvatar(a, "lg"),
        el("h1", {}, a.name), status(kind, words),
        el("span", { class: "hire-facts" }, el("span", { class: "chip" }, a.personal ? "For " + person(a) : "The Org's"),
          a.model ? el("span", { class: "chip" }, modelLabel(a)) : null,
          a.sources.map((s) => el("span", { class: "chip" }, icon(s.kind, "conn-logo"), answersAs(s))),
          a.waiting ? el("span", { class: "chip" }, a.waiting + " Waiting") : null)),
      el("div", { class: "page-actions" }, el("button", { type: "button", class: "icon-btn", "aria-label": "More for " + a.name, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, "More for " + a.name, made || null) }, icon("more"))));
    }
    // A key made here is shown on its tab once: leaving the tab after it was shown is leaving it behind. One
    // still being made, or not yet drawn, waits for the tab.
    if (tab !== "api" && apiKeys.get(a.name)?.made?.shown) apiKeys.get(a.name).made = null;
    const navKey = keyOf([a.name, tabs]);
    if (nav.dataset.key !== navKey) {
      nav.dataset.key = navKey;
      tabSizes.disconnect();
      nav.replaceChildren(...tabs.map(([id, title]) => el("a", { href: href(a.name, id), "data-title": title }, title)));
      tabSizes.observe(nav);
      for (const link of nav.children) tabSizes.observe(link);
    }
    const current = nav.children[tabs.findIndex(([id]) => id === tab)];
    if (!current.hasAttribute("aria-current")) {
      nav.querySelector("[aria-current]")?.removeAttribute("aria-current");
      current.setAttribute("aria-current", "page");
      revealTab(nav);
    }
    const draws = { activity, prompt, model, messaging: (a) => a.sources.flatMap((s) => reachedOn(a, s)), api: apiTab, machines, permissions };
    const note = tab === "activity" || tab === "machines" || a.can_edit ? null : part(a, "read-only", [a.personal, a.owner, !!me.user], () => readOnly(a));
    sync(body, [note, ...draws[tab](a)].filter(Boolean));
    if (tab === "activity" && body.dataset.tab !== a.name + "/activity") hear();
    body.dataset.tab = a.name + "/" + tab;
  }

  // ———— Its picture ————

  // pictureNotes are what came of the latest change to each agent's picture, by agent, shown under its
  // page's head: a picture given to its bot, or why it wasn't, with the way to try again.
  const pictureNotes = new Map();

  function drawPictureNote(name) {
    const box = $("hire-detail").querySelector(".hire-picture-note"), n = pictureNotes.get(name);
    if (!box || at()[0] !== name) return;
    box.hidden = !n;
    if (!n) return box.replaceChildren();
    box.classList.toggle("error", !!n.error);
    box.classList.toggle("quiet", !n.error);
    box.setAttribute("role", n.error ? "alert" : "status");
    box.replaceChildren(el("span", {}, n.text), ...(n.acts || []).filter(Boolean));
  }

  function notePicture(name, n) {
    if (n) pictureNotes.set(name, n);
    else pictureNotes.delete(name);
    drawPictureNote(name);
  }

  // pictureButton is an agent's picture as whoever changes it sees it: a button to put a new one up, or take
  // it down.
  function pictureButton(a) {
    const button = el("button", { type: "button", class: "avatar-btn hire-picture", "aria-label": "Picture of " + a.name, "aria-haspopup": "menu", "aria-expanded": "false",
      onclick: () => itemMenu(button, "", [{ icon: "image", label: a.photo ? "Replace Picture" : "Upload Picture", run: () => putPicture(a, button) },
        ...(a.photo ? [{ icon: "x", label: "Remove Picture", run: () => removePicture(a, button) }] : [])], "Picture of " + a.name) },
      agentAvatar(a, "lg"));
    return button;
  }

  // putPicture puts up a picture for an agent, cropped square, and for an owner of the org gives it to the
  // agent's bots: its face is the same wherever people see it.
  function putPicture(a, button) {
    pickPhoto(button, (picture) => working(button, async () => {
      notePicture(a.name, null);
      try {
        await sendPhoto(photoPath(a), await picture());
      } catch (e) {
        return notePicture(a.name, { error: true, text: sentence(e.message).replace(/\.?$/, ".") });
      }
      await load();
      if (!ownsOrg()) return;
      for (const s of a.sources) {
        for (const app of s.apps) if (app.installed && app.id && !(await giveBot(a, s, app))) return;
      }
    }), false, ICON_SIDES);
  }

  async function removePicture(a, button) {
    await working(button, async () => {
      notePicture(a.name, null);
      try {
        await api("DELETE", photoPath(a));
      } catch (e) {
        return notePicture(a.name, { error: true, text: sentence(e.message).replace(/\.?$/, ".") });
      }
      await load();
    });
  }

  // giveBot gives an agent's picture to its bot in a place, for an owner of the org, and says what came of
  // it. a is the agent as the page had it, so a bot that is another agent's by now is refused.
  async function giveBot(a, s, app) {
    notePicture(a.name, { text: "Updating " + app.name + " in " + s.title + "…" });
    try {
      await api("POST", photoPath(a, "/" + encodeURIComponent(s.kind) + "/" + encodeURIComponent(app.id)));
    } catch (e) {
      const retry = el("button", { type: "button", class: "btn outline sm", onclick: () => working(retry, () => giveBot(a, s, app)) }, "Retry");
      const byHand = e.code === "refused" && app.settings_url
        ? el("a", { class: "btn outline sm", href: app.settings_url, target: "_blank", rel: "noopener noreferrer" }, "Change Icon in " + s.title, icon("out")) : null;
      notePicture(a.name, { error: true, text: sentence(e.message).replace(/\.?$/, "."), acts: [e.code === "changed" ? null : retry, byHand] });
      return false;
    }
    const done = { text: app.name + "'s picture in " + s.title + " is updated." };
    notePicture(a.name, done);
    setTimeout(() => { if (pictureNotes.get(a.name) === done) notePicture(a.name, null); }, 5000);
    await load();
    return true;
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
    const log = part(a, "heard", [a.agent], () => el("div", { class: "entries hire-log", tabindex: "0", role: "log", "aria-label": "What " + a.name + " has been doing" },
      loadingLog()));
    return [failed, log, a.can_message ? part(a, "say", [a.name], () => composer(a)) : null];
  }

  // loadingLog stands in the log until its first read comes back: the shapes of a prompt, an answer and a run of
  // tool calls, on the log's own rail, which the conversation then takes the place of.
  function loadingLog() {
    const bar = (size) => el("span", { class: "hire-sk-bar hire-sk-" + size });
    const row = (kind, meta, ...body) => el("div", { class: "entry hire-sk" + kind, "aria-hidden": "true" },
      el("div", { class: "entry-meta" }, bar(meta)), el("div", { class: "entry-body" }, body));
    const call = (size, came) => el("div", { class: "tool-line" }, el("span", { class: "tool-time" }, bar("time")),
      el("span", { class: "tool-text" }, bar(size)), el("span", { class: "tool-text" }, bar(came)));
    return [el("span", { class: "sr-only", role: "status" }, "Loading…"),
      row(" user", "meta", bar("ask")),
      row("", "meta", bar("full"), bar("most"), bar("half")),
      row(" tool", "meta-wide", call("most", "half"), call("half", "most"), call("full", "half")),
      row("", "meta", bar("full"), bar("most"))];
  }

  // composer is the box a person messages an agent in. Enter sends it; Shift+Enter starts a new line.
  function composer(a) {
    const box = el("textarea", { class: "input hire-say-input", rows: "1", maxlength: "20000", placeholder: "Message " + a.name, "aria-label": "Message " + a.name });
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
        await hear(true);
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
    return el("form", { class: "hire-say", onsubmit: (e) => { e.preventDefault(); send(); } }, error, el("div", { class: "hire-say-row" }, box, go));
  }

  // hear reads the conversation of the agent whose Activity is open, and shows what is new in it. A call while a
  // read for the same log is on its way waits for that one (opening the page draws it and loads it at once),
  // unless fresh: a message was just sent, which a read that started before it would not have.
  let follow = false; // a message was just sent: the log goes to its end whatever was scrolled
  let reads = 0; // only the latest read is shown: one that started before it and ends after it is older
  let hearing = null; // the read on its way, and the log it is for
  function hear(fresh) {
    const [name, tab] = at();
    const a = list && onPage() && name && (!tab || MOVED[tab] === "activity" || tab === "activity") ? named(name) : null;
    const shown = a && parts.get(a.name + "/heard");
    if (!shown) return Promise.resolve();
    if (!fresh && hearing && hearing.node === shown.node) return hearing.done;
    const read = { node: shown.node };
    read.done = heard(a, shown).finally(() => { if (hearing === read) hearing = null; });
    hearing = read;
    return read.done;
  }

  async function heard(a, shown) {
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

  function renameAgent(a) {
    const name = el("input", { class: "input", value: a.name, maxlength: "41", autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "" });
    slug(name);
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary", disabled: "" }, "Rename");
    const address = el("code", {}, "agent-" + a.name);
    name.addEventListener("input", () => {
      address.textContent = "agent-" + name.value;
      go.disabled = !name.value || name.value === a.name;
      error.hidden = true;
    });
    const form = el("form", { class: "form", onsubmit: (e) => {
      e.preventDefault();
      working(go, async () => {
        let out;
        try {
          out = await api("POST", path(a, "/rename"), { agent: a.agent, new_name: name.value });
        } catch (err) {
          return said(error, err.message);
        }
        if (form.isConnected) $("dialog").close();
        await load();
        if (out && out.apps) fail(a.name + " is now " + out.name + ", but " + out.apps + ".");
      });
    } },
      el("label", { class: "field left" }, el("span", {}, "New name"), name),
      el("p", { class: "dialog-text" }, "Message it at ", address, ". Its old address stays reserved and still works."),
      error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog("Rename " + a.name, "Its history, active tasks, API keys and permissions stay the same.", form);
    name.select();
  }

  function confirmRemove(a) {
    let left = "";
    confirmDo("Remove " + a.name + "?", "It stops, its bot is deleted, and its computer and conversation are thrown away.",
      "Remove", "destructive", async () => {
        const out = await api("DELETE", path(a));
        left = (out && out.apps) || "";
      }, async () => {
        location.hash = "#hires";
        await load();
        if (left) fail(a.name + " is removed, but its bot is still there: " + left);
      });
  }

  function prompt(a) {
    return [part(a, "prompt", [a.prompt || "", a.can_edit, list.max_prompt], () => {
      const was = a.prompt || "";
      const tip = "Added to its system prompt. It follows a change from its next message.";
      if (!a.can_edit) return card("Prompt", { tip }, was ? el("pre", { class: "hire-prompt" }, was) : el("p", { class: "hire-none" }, "None of its own."));
      const box = el("textarea", { class: "hire-prompt-input", rows: "16", maxlength: String(list.max_prompt), spellcheck: "true", "aria-label": "Prompt for " + a.name,
        placeholder: "What it does and how: what it owns, who it answers to, what to leave alone." });
      box.value = was;
      const count = el("span", { class: "hire-count" });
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
    // What is saved for it: its model may be put on it, and its computer.
    const onSaved = a.can_edit ? (savedKind(a.personal, a.provider) || savedModel(a.personal)) : null;
    const myLink = a.can_edit && !!creds && creds.dari && (creds.mine || []).some((i) => i.kind === "dari-link");
    const savedE2B = a.can_edit && !!savedKind(a.personal, "e2b");
    const kinds = a.can_edit ? savedFor(a.personal).flat().map((i) => i.kind) : [];
    return [part(a, "model", [a.provider, a.model, a.base_url, a.own_key, a.key_from, a.can_edit, list.providers, a.provider === "dari-link" || provider(a.provider).sub ? a.failed : "", a.provider === "dari-link" ? [a.manage, a.link_at] : "", kinds, myLink, myLink ? savedManage() : ""], () => {
      const onSub = !!provider(a.provider).sub;
      const whose = a.key_from ? from(a.key_from) + (onSub ? " Subscription" : " Saved Key") : a.own_key ? "The Org's Own" : "The Server's";
      if (!a.can_edit) {
        const m = provider(a.provider).models.find((x) => x.id === a.model);
        return card("Model", {}, providerName(a) ? row("Provider", providerName(a)) : null, row("Model", a.model ? [modelLabel(a), " ", el("code", { class: "id" }, a.model)] : "None"),
          m && m.in ? row("Price per Million Tokens", cents(m.in) + " in · " + cents(m.out) + " out") : null,
          provider(a.provider).router ? row("Router", a.base_url ? el("span", { class: "id" }, a.base_url) : "The Account's Default")
            : a.base_url ? row("Endpoint", el("span", { class: "id" }, a.base_url)) : null,
          a.provider === "dari-link" ? row("Shared Plans", linked(a) ? "Connected" : "Not Connected") : onSub ? row("Subscription", a.own_key ? whose : "Gone") : row("API Key", whose));
      }
      const foot = saving(() => fields.reset());
      const fields = modelPicker({ provider: a.provider, model: a.model, base: a.base_url, name: a.name, linked: linked(a), manage: a.manage, link_at: a.link_at, failed: a.failed,
        join: myLink ? (button, error) => edit(a, button, error, { provider: "dari-link" }) : null });
      // The key it has is its provider's: another provider's model takes that provider's key, saved or
      // typed, and so does any model of its own while it runs on the server's.
      const needsKey = () => fields.differs() && !(a.own_key && fields.chosen() === a.provider) && !kinds.includes(fields.chosen());
      const typed = () => {
        const out = fields.body();
        fields.key.placeholder = needsKey() ? "Your key for this model" : a.key_from ? whose : kinds.includes(fields.chosen()) && fields.differs() ? "The Saved Key" : a.own_key ? "Its Own Key" : whose;
        foot.show(fields.differs() || !!out.key, !!out.model && (!needsKey() || !!out.key));
      };
      fields.onchange(typed);
      typed();
      // One with a key of its own, or on the server's model, is put on what is saved from beside its key. The
      // server is told which, as the button names it: one on a key of its own for that provider keeps its model,
      // and any other starts on the model the key was saved with.
      // So is one whose saved key is gone, as when the person it was left the org.
      if (onSaved && (!a.key_from || !a.own_key)) {
        const body = { key_saved: true, provider: onSaved.kind };
        // A connection with Dari serves its own models: the server keeps the agent's where it serves it.
        if (a.own_key && onSaved.kind === a.provider && onSaved.kind !== "dari-link") Object.assign(body, { model: a.model }, a.base_url ? { base_url: a.base_url } : {});
        const use = el("button", { type: "button", class: "btn outline sm", onclick: () => edit(a, use, foot.error, body) }, "Use " + savedName(onSaved));
        fields.key.after(use);
      }
      return card("Model", { tip: "Prices are per million tokens in and out. A new model or key is tried before it is kept, which can take a minute. The key is sealed on the server and never shown again.",
        side: fields.side, form: () => edit(a, foot.save, foot.error, fields.body()) }, ...fields.nodes, ...foot.nodes);
    }), part(a, "computer", [a.sandbox, a.own_e2b, a.e2b_from, a.can_edit, list.server_sandbox, savedE2B], () => {
      const account = !a.sandbox ? "None" : a.e2b_from ? from(a.e2b_from) + " Saved Key" : a.own_e2b ? "The Org's Own" : "The Server's";
      const facts = [row("Sandbox", a.sandbox ? "E2B" : "None Yet"), row("E2B Account", account)];
      if (!a.can_edit) return card("Computer", {}, ...facts);
      const key = text("E2B API Key", a.e2b_from ? account : a.own_e2b ? "Its Own Key" : list.server_sandbox ? "Your own, to use your account" : "From e2b.dev", true);
      const foot = saving(() => { key.value = ""; typed(); });
      const typed = () => foot.show(!!key.value.trim());
      key.addEventListener("input", typed);
      const keyRow = row("E2B API Key", key);
      if (savedE2B && !a.e2b_from) {
        const use = el("button", { type: "button", class: "btn outline sm", onclick: () => edit(a, use, foot.error, { e2b_saved: true }) }, "Use Saved E2B Key");
        key.after(use);
      }
      return card("Computer", { tip: "Where it runs commands and keeps files. Moving it to another E2B account throws away the computer it has, with what is on it.",
        form: () => edit(a, foot.save, foot.error, { e2b_key: key.value.trim() }) }, ...facts, keyRow, ...foot.nodes);
    })];
  }

  // reachedOn is one place an agent is messaged: a card of its own on the Messaging tab.
  function reachedOn(a, s) {
    return [part(a, s.kind + "/bot", [s, a.personal, a.owner, a.can_edit, ownsOrg(), a.photo, a.at], () => bots(a, s))];
  }

  // ownsOrg is whether the person looking is a signed-in owner of the org.
  const ownsOrg = () => !!(me && me.user && state && state.role === "owner");

  // setUp is the way to the org's connection page for a place, where it is connected and set up.
  const setUp = (s, words, kind = "outline") => el("a", { class: "btn " + kind + " sm", href: "#connections/" + encodeURIComponent(s.kind) }, words);

  // bots is the card for one place: whether the agent's bot is in, in its title bar, and the bot, with its
  // picture as people see it, its name, and what can be done with it; or the way to give it one, or to
  // connect the org first. An agent is given a channel by inviting its bot there, so there are no channels
  // to set here. A bot made before bots could open files (outdated) is approved again in the place, so its
  // agent sees the images people send it.
  function bots(a, s) {
    const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
    // An owner of the org changes a bot's icon, as they do the org's app's on its connection page.
    const iconError = el("div", { class: "notice error hire-note icon-error", role: "alert", hidden: "" });
    const stateOf = (app) => (!app.installed ? status("offline", "Not Installed") : app.outdated ? status("offline", "Can't Open Images") : status("online", "Installed"));
    // An install link is good for half an hour, so a press opens the one from the latest load.
    const fresh = (app) => ((((named(a.name) || a).sources.find((x) => x.kind === s.kind) || {}).apps || []).find((x) => x.name === app.name) || {}).install_url || app.install_url;
    const glyph = () => el("span", { class: "hire-bot-icon" }, icon("bot"));
    const lines = s.apps.map((app) => {
      let picture = app.icon ? el("img", { class: "hire-bot-icon", src: app.icon, alt: "" }) : glyph();
      const actions = [];
      if (ownsOrg() && app.id) actions.push({ icon: "image", label: "Change Icon", run: (button) => changeIcon(button, s.kind, app.id, app.settings_url, s.title, iconError, (sent) => {
        // The picture just sent shows at once (as data: the page loads no other kind), until the provider's comes.
        const read = new FileReader();
        read.onload = () => {
          const shown = el("img", { class: "hire-bot-icon", src: read.result, alt: "" });
          picture.replaceWith(shown);
          picture = shown;
        };
        read.readAsDataURL(sent);
      }) });
      if (ownsOrg() && app.id && app.installed && a.photo) actions.push({ icon: "image", label: "Use " + a.name + "'s Picture", run: () => giveBot(a, s, app) });
      if (app.settings_url) actions.push({ icon: "out", label: "Edit in " + s.title, run: () => window.open(app.settings_url, "_blank", "noopener") });
      if (a.can_edit) actions.push(null, { icon: "remove", label: "Remove…", run: () => confirmDo("Remove the Bot " + app.name + "?",
        "Its app is deleted from " + s.title + "." + (s.apps.length === 1 ? " " + a.name + " goes back to answering as the org's app." : ""), "Remove Bot", "destructive",
        () => api("DELETE", path(a, "/apps/" + encodeURIComponent(s.kind) + "/" + encodeURIComponent(app.name))), load) });
      const install = (!app.installed || app.outdated) && a.can_edit ? el("button", { type: "button", class: "btn primary sm", onclick: () => {
        const url = fresh(app);
        if (url) window.open(url, "_blank", "noopener");
      } }, (app.installed ? "Approve in " : "Install in ") + s.title, icon("out")) : null;
      const more = actions.length ? el("button", { type: "button", class: "icon-btn", "aria-label": "More for the bot " + app.name, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, "More for the bot " + app.name) }, icon("more")) : null;
      return el("div", { class: "hire-row hire-bot-row" }, el("span", { class: "hire-bot" }, picture, app.name, s.apps.length > 1 ? stateOf(app) : null),
        el("span", { class: "hire-bot-acts" }, install, more));
    });
    let side = s.apps.length === 1 ? stateOf(s.apps[0]) : null;
    if (!s.apps.length) {
      // With no bot of its own, the next step is the one the org can take now: a bot, which needs only the
      // org's own app to make bots with, or setting that up, or connecting the org first.
      let next = null;
      if (a.can_edit && s.ready) {
        next = el("button", { type: "button", class: "btn primary sm", onclick: () => change(next, error, () => api("POST", path(a, "/apps/" + encodeURIComponent(s.kind)))) }, icon("plus"), "Add a Bot");
      } else if (s.connected && a.can_edit) {
        next = setUp(s, "Set Up Bots", "primary");
      } else if (!s.connected && ownsOrg()) {
        next = setUp(s, "Connect " + s.title, "primary");
      }
      side = s.connected || s.ready ? status("offline", "No Bot") : status("offline", "Not Connected");
      lines.push(el("div", { class: "hire-row hire-bot-row" }, el("span", { class: "hire-bot" }, glyph()), next));
    }
    return card(s.title, { logo: s.kind, tip: "People @mention and DM its bot, and invite the bot to channels, by its name.", side }, ...lines, iconError, error);
  }

  // machines are the org's machines as an agent has them: whether it reaches each (Permissions says), and
  // whether it starts agents there and in which folders, which only each machine's owner changes, from
  // its terminal. The machines are asked when the tab is open, and again every few seconds while it is.
  function machines(a) {
    const got = places.get(a.name);
    if (!got || (!got.asking && Date.now() - got.at > 10000)) askPlaces(a);
    const starts = a.tools.includes("start_agent");
    const off = starts ? null : part(a, "machines-off", [a.can_edit], () => el("div", { class: "notice warning hire-install" },
      el("span", {}, "Start is off in its tools, so it starts agents nowhere."),
      a.can_edit ? el("a", { class: "btn outline sm", href: href(a.name, "permissions") }, "Permissions") : null));
    return [off, part(a, "machines", [got && got.list, got && got.error, starts, a.can_edit], () => placesCard(a, got, starts))];
  }

  // api is how apps message an agent: its keys, and the two calls an app makes with one.
  function apiTab(a) {
    const got = apiKeys.get(a.name);
    // Asked when the tab opens, after a change, and again every few seconds while asking failed.
    if (!got || (!got.asking && (!got.at || (got.error && Date.now() - got.at > 5000)))) askKeys(a);
    return [part(a, "api-keys", [got && got.list, got && got.error, got && got.made && got.made.id], () => keysCard(a, got)),
      got && got.endpoint ? part(a, "api-calls", [got.endpoint], () => callsCard(got.endpoint)) : null];
  }

  async function askKeys(a) {
    const got = apiKeys.get(a.name) || { at: 0 };
    apiKeys.set(a.name, got);
    got.asking = true;
    try {
      const out = await api("GET", path(a, "/keys"));
      got.list = out.keys;
      got.endpoint = out.endpoint;
      got.error = "";
    } catch (e) {
      got.error = e.message;
    }
    got.at = Date.now();
    got.asking = false;
    if (onPage()) draw();
  }

  function keysCard(a, got) {
    const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
    const docs = el("a", { class: "link", href: DOCS + "agent-api", target: "_blank", rel: "noopener noreferrer" }, "Docs", icon("out"));
    const tip = "A key lets one app message " + a.name + " as you do on Slack: " + a.name + " works on it with the tools you gave it, and answers that app. " +
      "Whoever holds a key can have " + a.name + " do anything you gave it, and it is one memory, shared with everyone who messages it: " +
      "give a key only to an app of your own. A Reply Only key, made before keys had its tools, only gets answers: replace it to give it the tools.";
    if (!got || !got.list) {
      return card("Keys", { tip, side: docs }, got && got.error ? el("div", { class: "notice error hire-note", role: "alert" }, "Can't read its keys: " + got.error)
        : el("p", { class: "hire-none", role: "status" }, "Reading its keys…"));
    }
    const box = text("Label", "billing-app");
    box.maxLength = 40;
    const make = el("button", { type: "submit", class: "btn primary sm" }, "Make Key");
    const adding = el("form", { class: "hire-row hire-key", onsubmit: (e) => {
      e.preventDefault();
      const label = box.value.trim();
      if (!label) return box.focus();
      change(make, error, async () => {
        const k = await api("POST", path(a, "/keys"), { label });
        // The secret is in this answer alone: it is kept, and the key listed, whatever the next list says.
        got.made = { id: k.id, label: k.label, key: k.key };
        if (!got.list.some((o) => o.id === k.id)) got.list = [...got.list, { id: k.id, label: k.label, by: k.by, at: k.at, tools: k.tools }];
        got.at = 0;
      });
    } }, el("span", { class: "hire-key-name" }, icon("key"), box), el("span", { class: "hire-acts" }, make));
    const made = got.made ? el("div", { class: "hire-made" }, copyRow(got.made.key, got.made.label + " · Shown Once")) : null;
    if (got.made) got.made.shown = true;
    const rows = got.list.map((k) => el("div", { class: "hire-row hire-key" },
      el("span", { class: "hire-key-name" }, icon("key"), el("span", { class: "hire-key-label" }, k.label),
        k.tools ? null : el("span", { class: "chip" }, "Reply Only"),
        el("span", { class: "hire-faint" }, day(k.at) + (k.by ? " · " + k.by : ""))),
      el("button", { type: "button", class: "btn outline sm danger", onclick: () => confirmDo("Revoke " + k.label + "?",
        "Apps using it stop reaching " + a.name + ", and what " + a.name + " told them is deleted.", "Revoke", "destructive",
        () => api("DELETE", path(a, "/keys/" + encodeURIComponent(k.id))), () => { got.at = 0; if (got.made && got.made.id === k.id) got.made = null; load(); }) }, "Revoke")));
    return card("Keys", { tip, side: el("span", { class: "hire-acts" }, el("span", { class: "hire-count" }, got.list.length + " of 20"), docs) },
      made, ...rows, got.list.length < 20 ? adding : null, error);
  }

  // callsCard is what an app sends, and how it reads the answer, with the agent's own address.
  function callsCard(endpoint) {
    const conv = "customer-4821";
    return card("Calls", {},
      copyRow("curl -X POST " + endpoint + "/messages -H \"Authorization: Bearer $CDROP_KEY\" -d '{\"conversation\": \"" + conv + "\", \"request_id\": \"ticket-993-1\", \"text\": \"Is the invoice export fixed?\"}'", "Send"),
      copyRow("curl \"" + endpoint + "/conversations/" + conv + "/events?after=0\" -H \"Authorization: Bearer $CDROP_KEY\"", "Read the Answer"));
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
    const tip = "Permissions says which machines it reaches. Whether it starts agents on one, and in which folders, is up to that machine: its owner runs `cdrop hire start-here " + a.name + "` there.";
    if (!got || !got.list) {
      return card("Machines", { tip }, got && got.error ? el("div", { class: "notice error hire-note", role: "alert" }, "Can't ask the machines: " + got.error)
        : el("p", { class: "hire-none", role: "status" }, "Asking the machines…"));
    }
    if (!got.list.length) return card("Machines", { tip }, el("p", { class: "hire-none" }, "No machines in the org yet."));
    // The ones it starts agents on first, then the ones it reaches, then the rest.
    const rank = (m) => (m.given && m.lets ? 0 : m.given ? 1 : 2);
    const sorted = [...got.list].sort((x, y) => rank(x) - rank(y) || x.name.localeCompare(y.name));
    const command = "cdrop hire start-here " + a.name;
    // The command for a machine's owner to run there, copied when pressed; shown, so it can be selected too.
    const copyable = (m, text) => copyCell("start-here/" + a.name + "/" + m.name, text, text, "hire-command");
    const where = (m) => {
      if (!m.given) return el("span", { class: "hire-faint", "aria-label": "Nowhere: it doesn't reach " + m.name }, "—");
      if (!m.lets) return el("span", { class: "hire-place-off" }, el("span", { class: "hire-faint" }, "Not Let In"), copyable(m, command));
      if (!starts) return el("span", { class: "hire-faint" }, "Start Is Off");
      if (m.folders === null) return el("span", { class: "hire-faint" }, m.online ? "Let In, Folders Unknown" : "Let In, Offline");
      if (!m.folders.length) return el("span", { class: "hire-place-off" }, el("span", { class: "hire-warn" }, "No Folders"), copyable(m, command + " DIR"));
      return el("span", { class: "hire-folders" }, m.folders.map((f) => (f === "/" ? el("span", { class: "chip" }, "Anywhere") : el("code", { class: "chip" }, f))),
        m.named ? null : el("span", { class: "hire-faint" }, "Shared"));
    };
    return card("Machines", { tip },
      el("div", { class: "hire-place-head" }, el("span", {}, "Machine"), el("span", {}, "Added By"), el("span", {}, "Reaches"), el("span", {}, "Starts Agents In")),
      ...sorted.map((m) => el("div", { class: "hire-place" },
        el("span", { class: "hire-place-name" }, status(m.online ? "online" : "offline", m.name)),
        el("span", { class: "hire-faint" }, m.added_by || "—"),
        el("span", {}, m.given ? "Yes" : "No"),
        where(m))));
  }

  hireHooks.redraw = () => { if (list && onPage()) draw(); };

  function repoCard(a, connection, catalog) {
    const title = connection.title || connection.name;
    const heading = title + " Repositories";
    if (!catalog.connected && !catalog.key) return card(heading, {},
      row("Repositories", el("span", { class: "hire-linked" }, el("span", {}, title + " isn't connected"),
        el("a", { class: "btn outline sm", href: "#connections/" + encodeURIComponent(connection.name) }, "Connect " + title))));
    if (catalog.error) return card(heading, {}, el("div", { class: "notice error hire-note", role: "alert" }, catalog.error));
    if (!catalog.repos) return card(heading, {}, el("p", { class: "hire-none", role: "status" }, "Loading repositories…"));
    const saved = a.repos || [];
    const was = saved.includes("*") ? "*" : saved.length ? "pick" : "none";
    const options = [["none","None"], ["pick","Picked"], ["*","Every Repository"]];
    const copy = selected => !selected.length ? "None" : !a.sandbox || !a.tools.some(t => list.sandbox_tools.includes(t)) ? "Computer tools unavailable"
      : catalog.app ? selected.map(r => "~/repos/"+r).join(", ") : "Needs the " + title + " App";
    if (!a.can_edit) return card(heading, {},
      row("Repositories", was === "pick" ? saved.join(", ") : options.find(([v]) => v === was)[1]),
      row("Copy on Its Computer", copy(was === "*" ? catalog.repos : saved)));
    const which = choice("Repositories it reads", options, was);
    const ticks = [...new Set([...catalog.repos, ...saved.filter(r => r !== "*")])].sort().map(repo => {
      const box = tick(repo, saved.includes(repo));
      box.value = repo;
      return box;
    });
    const picks = ticks.map(box => pick(box.value, box));
    const paths = el("span", {});
    const chosen = () => ticks.filter(box => box.checked).map(box => box.value);
    const grant = () => which.value === "pick" ? chosen() : [which.value];
    const foot = saving(() => {
      which.set(was);
      for (const box of ticks) box.checked = saved.includes(box.value);
      update();
    });
    function update() {
      for (const node of picks) node.hidden = which.value !== "pick";
      paths.textContent = copy(which.value === "*" ? catalog.repos : which.value === "pick" ? chosen() : []);
      foot.show(was !== which.value || (was === "pick" && keyOf(chosen()) !== keyOf([...saved].sort())),
        which.value !== "pick" || chosen().length > 0);
    }
    which.onchange(update);
    for (const box of ticks) box.onchange = update;
    update();
    return card(heading, { form: () => edit(a,foot.save,foot.error,{repos:grant()}) },
      row("Repositories", which.node), ...picks, row("Copy on Its Computer", paths), ...foot.nodes);
  }

  // Only this card sees pending choices. Machines, repository grants and the
  // other tabs always read the server's confirmed tools. One PUT per hire at
  // a time; clicks during it become one delta with the last choice per tool.
  const toolEdits = new Map();
  addEventListener("beforeunload", event => {
    if ([...toolEdits.values()].some(edit => edit.saving)) event.preventDefault();
  });

  async function saveTools(id, edit) {
    while (edit.next.size && toolEdits.get(id) === edit) {
      const a = list?.agents.find(x => x.agent === id);
      if (!a?.can_edit) {
        edit.next.clear();
        edit.error = "No longer allowed to change these tools";
        draw();
        return;
      }
      edit.saving = edit.next;
      edit.next = new Map();
      const body = { allow: [], deny: [] };
      for (const [tool, on] of edit.saving) (on ? body.allow : body.deny).push(tool);
      const url = path(a), before = list;
      try {
        const saved = await api("PUT", url + (url.includes("?") ? "&" : "?") + "agent=" + encodeURIComponent(id), body);
        if (toolEdits.get(id) !== edit) return;
        if (saved?.agent !== id || !Array.isArray(saved.denied) || !Array.isArray(saved.tools)) throw new Error("Reload to check permissions");
        const current = list?.agents.find(x => x.agent === id);
        if (current) {
          current.denied = saved.denied;
          current.tools = saved.tools;
          places.delete(current.name);
        }
        // A list fetch that started before commit could overwrite the reply.
        if (loading || before !== list) load();
      } catch (e) {
        if (toolEdits.get(id) !== edit) return;
        const labels = [...edit.saving.keys()].map(t => edit.labels.get(t) || t);
        edit.error = "Couldn't confirm changes to " + labels.join(", ") + ": " + e.message;
        // A lost response need not mean the change failed. Read back, never retry a grant.
        load();
      }
      edit.saving = null;
      draw();
    }
  }

  function permissions(a) {
    const connection = (state.integrations || []).find(i => i.repos_endpoint);
    const catalog = connection ? repositories(connection) : null;
    const tools = list.tools;
    const extTools = list.extension_tools || [];
    const extByName = new Map(extTools.map(et => [et.name, et]));
    const reposReady = Boolean(connection?.connected && a.repos?.length);
    const available = t => {
      const et = extByName.get(t);
      if (et && et.requires_repos && !reposReady) return false;
      return a.sandbox || !list.sandbox_tools.includes(t);
    };
    // The machines people added: a hire's own is the server's.
    const machines = [...new Set([...state.machines.map((m) => m.name), ...a.machines.filter((m) => m !== "*" && m !== "mine")])]
      .filter((m) => !m.startsWith("agent-")).sort();
    const cards = [part(a, "reach", [a.machines, a.people, a.personal, a.owner, a.can_edit, machines], () => {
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
      const picks = ticks.map((box) => pick(el("span", { class: "hire-machine" }, icon("monitor"), box.value), box));
      const none = el("p", { class: "hire-none" }, "No machines in the org yet.");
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
    })];
    if (connection && catalog) {
      cards.push(part(a, "repos", [connection.name, catalog.key, catalog.repos, catalog.error, catalog.app, a.repos, a.tools, a.sandbox, a.can_edit], () => repoCard(a, connection, catalog)));
    }
    if (!toolEdits.has(a.agent)) toolEdits.set(a.agent, { next: new Map(), labels: new Map() });
    const changes = toolEdits.get(a.agent);
    const toolCard = part(a, "tools", [a.agent, a.sandbox, a.can_edit, reposReady, tools, extTools, list.sandbox_tools], () => {
      const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
      // An extension's tools go under its connection's title, in the order the Connections page lists them.
      const titles = new Map(connections().map((i) => [i.name, i.title]));
      const place = (et) => { const at = [...titles.keys()].indexOf(et.extension); return at < 0 ? 1e9 : at; };
      const extGroups = new Map();
      for (const et of [...extTools].sort((a, b) => place(a) - place(b))) {
        const g = titles.get(et.extension) || et.extension || "Other";
        if (!extGroups.has(g)) extGroups.set(g, {});
        extGroups.get(g)[et.name] = et.label || et.name;
      }
      const allGroups = [...TOOLS, ...extGroups.entries()];
      const known = new Set(allGroups.flatMap(([, words]) => Object.keys(words)));
      const groups = [...allGroups, ["Other", Object.fromEntries(tools.filter((t) => !known.has(t)).map((t) => [t, t]))]];
      const count = el("span", { class: "hire-count", role: "status" });
      const buttons = new Map();
      const disclosures = [];
      const grid = card("Tools", { tip: "One taken away is one " + a.name + " is never told of.", side: count },
        ...groups.flatMap(([title, words]) => {
          const has = Object.entries(words).filter(([t]) => tools.includes(t));
          if (!has.length) return [];
          const chips = el("div", { class: "hire-tools" });
          const advanced = [];
          for (const [t, label] of has) {
            const press = el("button", { type: "button", class: "hire-tool", title: title + ": " + label + " (" + t + ")",
              "aria-label": title + ": " + label }, el("span", { class: "hire-mark" }, icon("check")), label);
            press.disabled = !a.can_edit || !available(t);
            press.addEventListener("click", () => {
              if (!changes.saving) changes.error = "";
              changes.next.set(t, press.getAttribute("aria-pressed") !== "true");
              if (!changes.saving) saveTools(a.agent, changes);
              draw();
            });
            changes.labels.set(t, title + ": " + label);
            buttons.set(t, press);
            chips.append(press);
            const et = extByName.get(t);
            if (et?.requires_repos && et.default_denied) advanced.push(t);
          }
          if (advanced.length) {
            const toggle = el("button", { type: "button", class: "hire-advanced", "aria-label": title + ": Advanced",
              "aria-expanded": "false" }, "Advanced", icon("down"));
            toggle.addEventListener("click", () => {
              toggle.setAttribute("aria-expanded", String(toggle.getAttribute("aria-expanded") !== "true"));
              draw();
            });
            disclosures.push({ toggle, advanced });
            buttons.get(advanced[0]).before(toggle);
          }
          return [row(title, chips)];
        }), error);
      grid.update = denied => {
        const pending = new Map([...(changes.saving || []), ...changes.next]);
        let on = 0;
        for (const [t, press] of buttons) {
          const pressed = available(t) && (pending.get(t) ?? !denied.includes(t));
          press.setAttribute("aria-pressed", String(pressed));
          press.setAttribute("aria-busy", String(pending.has(t)));
          if (pressed) on++;
        }
        for (const { toggle, advanced } of disclosures) {
          for (const t of advanced) {
            const press = buttons.get(t);
            const hide = toggle.getAttribute("aria-expanded") === "false" && denied.includes(t) && !pending.has(t);
            if (hide && press === document.activeElement) toggle.focus();
            press.hidden = hide;
          }
        }
        const text = (pending.size ? "Saving… · " : "") + on + " of " + tools.length;
        if (count.textContent !== text) count.textContent = text;
        if (changes.error) said(error, changes.error);
        else error.hidden = true;
      };
      return grid;
    });
    toolCard.update(a.denied);
    cards.push(toolCard);
    return cards;
  }

  // ———— A new agent ————

  // newAgent asks what `cdrop hire create` asks: a name, whom it is for, its model where nothing is saved
  // and the server has none, or another is wanted, a key for its computer where neither has one, and its prompt.
  // With credentials saved it asks for a name alone, and keys typed here are saved for the agents made after.
  function newAgent() {
    const field = (label, input) => el("div", { class: "field left" }, el("span", {}, label), input);
    const name = el("input", { class: "input", placeholder: "ops", maxlength: "41", autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "", "aria-label": "Name" });
    slug(name);
    const forWhom = choice("Whom it works for", [list.can_make_orgs ? ["org", "The Org"] : null, ["me", "Only Me"]], list.can_make_orgs ? "org" : "me");
    const personal = () => forWhom.value === "me";
    // What is saved comes before the server's model, as it does on the server.
    const first = () => (savedModel(personal()) ? savedName(savedModel(personal())) : list.server_model ? "The Server's Model" : "");
    const fields = modelFields({ start: {}, first: first(), wrap: field });
    const e2b = text("E2B API key", "From e2b.dev", true);
    const e2bField = field("E2B API Key", e2b);
    const keep = tick("Save these keys", true);
    const keepWords = el("span");
    const keepField = el("label", { class: "hire-check", hidden: "" }, keep, keepWords);
    const told = el("textarea", { class: "input style-input", rows: "4", maxlength: String(list.max_prompt), placeholder: "What it does and how. It can be given later.", "aria-label": "Prompt" });
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary" }, "Make Agent");
    // A person who has connected with Dari makes an agent on that connection; one who has not goes on to Dari
    // from here, which is what the button says.
    const myLink = () => !!creds && creds.dari && (creds.mine || []).some((i) => i.kind === "dari-link");
    const toDari = () => fields.link() && !myLink();
    // An owner making the org's agent saves keys as the org's; anyone else saves them as their own.
    const asOrg = () => !personal() && !!creds && creds.can_org;
    const typed = () => {
      fields.key.placeholder = savedKind(personal(), fields.chosen()) ? "Saved" : "Your key for this model";
      e2bField.hidden = list.server_sandbox || !!savedKind(personal(), "e2b");
      const keys = !!fields.body().key || (!e2bField.hidden && !!e2b.value.trim());
      keepField.hidden = !keys || !creds || (!creds.mine && !asOrg());
      keepWords.textContent = asOrg() ? "Save These Keys for the Org's Agents" : "Save These Keys for My Agents";
      go.textContent = toDari() ? (gatewayLink() ? "Connect Subscription" : "Connect With Dari") : "Make Agent";
    };
    fields.onchange(typed);
    forWhom.onchange(() => fields.setFirst(first()));
    e2b.addEventListener("input", typed);
    typed();
    const form = el("form", { class: "form", onsubmit: (e) => {
      e.preventDefault();
      const body = { name: name.value.trim(), personal: personal(), ...fields.body() };
      const link = fields.link(), chosen = fields.chosen();
      if (!link && !chosen && !savedModel(personal()) && !list.server_model) return said(error, "This server has no model of its own for hires: choose one and give its key");
      if (!link && chosen && !body.key && !savedKind(personal(), chosen)) return said(error, "Choosing its model takes a key of your own for that model");
      if (!e2bField.hidden && e2b.value.trim()) body.e2b_key = e2b.value.trim();
      if (told.value.trim()) body.prompt = told.value;
      // Keys to save are saved first, and the agent is made on them: it names its model, and holds no key.
      let save = null;
      if (!keepField.hidden && keep.checked) {
        save = { ...(asOrg() ? { org: true } : {}), ...(body.e2b_key ? { e2b_key: body.e2b_key } : {}) };
        if (body.key) {
          body.provider = body.provider || "custom";
          Object.assign(save, { key: body.key, provider: body.provider, model: body.model, base_url: body.base_url });
        }
      }
      const make = async () => {
        if (save) {
          await api("PUT", credsPath(), save);
          delete body.key;
          delete body.e2b_key;
          save = null;
        }
        await api("POST", inOrg("agents"), body);
      };
      error.hidden = true;
      if (toDari()) {
        // On Dari Link, the person approves at Dari next, and comes back to its Model tab.
        return opening(go, async () => {
          try {
            await make();
          } catch (err) {
            said(error, err.message);
            return false;
          }
          return connectLink(body.name, error);
        });
      }
      working(go, async () => {
        try {
          await make();
        } catch (err) {
          return said(error, err.message);
        }
        $("dialog").close();
        // Its page opens once the list has it.
        await load();
        location.hash = href(body.name);
      });
    } },
      el("div", { class: "hire-two" }, field("Name", name), field("Works For", forWhom.node)),
      ...fields.nodes,
      e2bField,
      keepField,
      field("Prompt", told),
      error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog("New Hire", "The org's takes messages from anyone in it; one of your own works only for you. Its model and keys are tried before it is made.", form);
    name.focus();
  }

  // ———— Credentials ————

  // askDari asks what the viewer's connection with Dari serves now, which asks Dari: once each time the page opens.
  async function askDari() {
    dariAsked = true;
    let got = null;
    try {
      const mine = ((await api("GET", credsPath("", "models"))).mine || []).find((i) => i.kind === "dari-link");
      if (mine) got = { reconnect: mine.reconnect || "", failed: mine.failed || "" };
    } catch (e) {
      got = { reconnect: "", failed: e.message };
    }
    dari = got;
    if (onCreds()) draw();
  }

  // onIt says which agents are on a saved credential, for whoever is about to take it away.
  const namesOf = (i) => {
    const names = i.used_by || [];
    return names.length > 1 ? names.slice(0, -1).join(", ") + " and " + names[names.length - 1] : names[0] || "";
  };
  function onIt(i) {
    const many = (i.used_by || []).length > 1;
    // Taking a subscription away deletes what the server keeps, and leaves the sign-in at its provider as it is.
    const kept = i.subscription ? " It is deleted from this server. You stay signed in at " + subName(i) + ", where you can end the sign-in too." : "";
    if (!namesOf(i)) return "No agent is on it." + kept;
    // An E2B key is the only way to its account: the computers in it go while there is a key to reach them.
    const computers = i.kind === "e2b" ? (many ? " Their computers are" : " Its computer is") + " thrown away, with what is on " + (many ? "them." : "it.") : "";
    return namesOf(i) + (many ? " are on it, and stop" : " is on it, and stops") + " until given another." + computers + kept;
  }

  // saveKey asks for a model key to save, or one to take the place of was.
  function saveKey(was) {
    const field = (label, input) => el("div", { class: "field left" }, el("span", {}, label), input);
    const fields = modelFields({ start: was ? { provider: was.kind, model: was.model, base: was.base_url } : {}, wrap: field, keysOnly: true });
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary" }, "Save Key");
    const form = el("form", { class: "form", onsubmit: (e) => {
      e.preventDefault();
      const body = fields.body();
      if (!body.key) return said(error, "Give the key to save");
      error.hidden = true;
      go.textContent = "Trying It…";
      working(go, async () => {
        try {
          await api("PUT", credsPath(), { ...body, ...(whose === "org" ? { org: true } : {}) });
        } catch (err) {
          return said(error, err.message);
        } finally {
          go.textContent = "Save Key";
        }
        $("dialog").close();
        await load();
      });
    } }, ...fields.nodes, error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog(was ? "Replace the " + keyName(was.kind) + " Key" : "Save a Model Key", "The key is tried with its model before it is saved, then sealed on the server and never shown again. Every agent on it thinks with the new one from its next message.", form);
    fields.key.focus();
  }

  // signIn signs the viewer in to a kind of subscription. The server asks its provider for a code, which is
  // shown with where to type it, and is asked whether they have until they have, it runs out, or the dialog
  // is closed.
  async function signIn(kind, error) {
    if (error) error.hidden = true;
    let start;
    try {
      start = await api("POST", credsPath("/subscriptions/" + encodeURIComponent(kind.id)));
    } catch (e) {
      return error ? said(error, e.message) : fail("Couldn't start the sign-in: " + e.message);
    }
    const state = el("span", { class: "status hire-link-state" }, el("span", { class: "dot" }), "Waiting for You to Approve");
    const wrong = el("div", { class: "notice error", role: "alert", hidden: "" });
    const again = el("button", { type: "button", class: "btn outline", hidden: "", onclick: () => signIn(kind) }, "Start Again");
    openDialog("Sign In to " + start.name, "The sign-in is sealed on the server, and every hire you put on it thinks with your plan. Removing it here deletes it from the server, and does not sign you out at " + start.name + ".",
      el("div", { class: "form hire-signin" },
        copyRow(start.code, "Your Code"),
        el("a", { class: "btn primary", href: start.url, target: "_blank", rel: "noopener" }, "Open " + start.name, icon("out")),
        state, wrong,
        el("div", { class: "actions" }, again, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"))));
    // It is this sign-in's dialog only while its state is on the page: closed, or replaced, nothing more is asked.
    // The button that started it is not held while it waits.
    asking(kind, start.interval, state, wrong, again);
  }
  async function asking(kind, wait, state, wrong, again) {
    while (true) {
      await new Promise((done) => setTimeout(done, Math.max(wait, 1) * 1000));
      if (!$("dialog").open || !state.isConnected) return;
      try {
        const res = await api("POST", credsPath("/subscriptions/" + encodeURIComponent(kind.id) + "/finish"));
        if (!state.isConnected) return;
        wrong.hidden = true;
        if (res.status === "connected") {
          $("dialog").close();
          return load();
        }
        wait = res.retry_after || wait;
      } catch (e) {
        if (!state.isConnected) return;
        said(wrong, e.message);
        // Its provider not answering says nothing of the sign-in, which is asked about again. Anything else ends it.
        if (e.status !== 502) {
          state.hidden = true;
          again.hidden = false;
          return;
        }
      }
    }
  }

  // drawCreds draws the Credentials page: the viewer's own saved credentials, and for an owner the org's.
  // Each card is one kind: the connection with Dari, model keys, and the E2B key for computers.
  function drawCreds() {
    if (!creds.mine) whose = "org";
    else if (!creds.can_org) whose = "mine";
    const items = whose === "org" ? creds.org : creds.mine;
    const link = whose === "mine" && creds.dari ? items.find((i) => i.kind === "dari-link") : null;
    if (link && !dariAsked) askDari();
    const box = $("hire-saved"), key = keyOf([creds, dari, whose]);
    if (box.dataset.key === key) return;
    box.dataset.key = key;
    const gone = async () => {
      dari = null;
      dariAsked = false;
      await load();
    };
    const remove = (i, title, label) => confirmDo(title, onIt(i), label, "destructive",
      () => api("DELETE", credsPath("/" + whose + "/" + encodeURIComponent(i.kind))), gone);
    const more = (label, actions) => el("button", { type: "button", class: "icon-btn", "aria-label": label, "aria-haspopup": "menu", "aria-expanded": "false",
      onclick: (e) => itemMenu(e.currentTarget, "", actions, label) }, icon("more"));
    const cards = [];

    if (whose === "mine" && subKinds().length) {
      // Each kind the server takes is signed in to here, once. A connection made with Dari before is listed
      // with them until it is disconnected.
      const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
      const mine = items.filter((i) => i.subscription);
      const kindOf = (i) => subKinds().find((k) => k.id === i.kind) || { id: i.kind, name: subName(i) };
      const rows = mine.map((i) => {
        const again = i.reconnect ? el("button", { type: "button", class: "btn outline sm", onclick: () => working(again, () => signIn(kindOf(i), error)) }, "Sign In Again") : null;
        return el("div", { class: "hire-row hire-saved-key" },
          el("span", { class: "hire-bot" }, subName(i), i.account ? el("span", { class: "id" }, i.account) : null),
          el("span", { class: "hire-acts" },
            el("span", { class: "status hire-link-state" + (i.reconnect ? " ended" : "") }, el("span", { class: "dot" }), i.reconnect ? "Sign-In Ended" : "Connected"), again,
            more("More for your " + subName(i) + " subscription", [{ icon: "key", label: "Sign In Again", run: () => signIn(kindOf(i), error) }, null,
              { icon: "remove", label: "Disconnect…", run: () => remove(i, "Disconnect Your " + subName(i) + " Subscription?", "Disconnect") }])));
      });
      if (link) {
        const ended = dari ? dari.reconnect : "";
        rows.push(el("div", { class: "hire-row hire-saved-key" },
          el("span", { class: "hire-bot" }, "Through Dari"),
          el("span", { class: "hire-acts" },
            el("span", { class: "status hire-link-state" + (ended ? " ended" : "") }, el("span", { class: "dot" }), ended ? "Sign-In Ended" : "Connected"),
            el("a", { class: "link", href: link.manage || DARI_MANAGE, target: "_blank", rel: "noopener" }, "Manage", icon("out")),
            more("More for your connection with Dari", [{ icon: "remove", label: "Disconnect…", run: () => remove(link, "Disconnect Your Subscription?", "Disconnect") }]))));
      }
      const left = subKinds().filter((k) => !mine.some((i) => i.kind === k.id));
      const go = !left.length ? null : left.length === 1
        ? el("button", { type: "button", class: "btn primary sm", onclick: () => working(go, () => signIn(left[0], error)) }, "Connect " + left[0].name)
        : el("button", { type: "button", class: "btn primary sm", "aria-haspopup": "menu", "aria-expanded": "false",
          onclick: (e) => itemMenu(e.currentTarget, "", left.map((k) => ({ icon: "plus", label: k.name, run: () => signIn(k, error) })), "Connect a subscription") }, "Connect Subscription");
      cards.push(card("Bring Your Own Subscription", { tip: "A plan you already pay for, such as ChatGPT, in place of an API key. You sign in with a code, the server keeps the sign-in sealed, and every hire you make can think with it.", side: go },
        ...rows, error));
    } else if (whose === "mine" && creds.dari) {
      const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
      // A connection made with Dari before the server had a gateway is still Dari's until it is connected again.
      const tip = (link ? !!link.manage && link.manage !== DARI_MANAGE : ownGateway())
        ? "A ChatGPT plan you already pay for, in place of an API key. This server's gateway asks you to share it with Context Drop and keeps it answering while your computer is off. Every hire you make can think with it."
        : "A plan you already pay for, such as ChatGPT or Grok, in place of an API key. Dari asks which to share with Context Drop and keeps it answering while your computer is off. Every hire you make can think with it.";
      if (!link) {
        const go = el("button", { type: "button", class: "btn primary sm", onclick: () => opening(go, () => connectLink(CREDS, error)) }, "Connect Subscription");
        cards.push(card("Bring Your Own Subscription", { tip, side: go }, error));
      } else {
        const ended = dari ? dari.reconnect : "";
        const state = el("span", { class: "status hire-link-state" + (ended ? " ended" : "") }, el("span", { class: "dot" }),
          ended === "no_plan" ? "Shares No Plan" : ended === "device" ? "Kept On Your Computer" : ended ? "Sign-In Ended" : "Connected");
        const again = ended ? el("button", { type: "button", class: "btn outline sm", onclick: () => opening(again, () => connectLink(CREDS, error)) }, "Reconnect") : null;
        cards.push(card("Bring Your Own Subscription", { tip, side: el("span", { class: "hire-acts" }, state,
          el("a", { class: "link", href: link.manage || DARI_MANAGE, target: "_blank", rel: "noopener" }, "Manage", icon("out")), again,
          more("More for your subscription", [{ icon: "remove", label: "Disconnect…", run: () => remove(link, "Disconnect Your Subscription?", "Disconnect") }])) },
        dari && dari.failed ? el("div", { class: "notice error hire-note", role: "alert" }, sentence(dari.failed)) : null, error));
      }
    }

    const keys = items.filter((i) => i.kind !== "dari-link" && i.kind !== "e2b" && !i.subscription);
    cards.push(card("Model Keys", { side: el("button", { type: "button", class: "btn outline sm", onclick: () => saveKey() }, icon("plus"), "Add Key") },
      ...keys.map((i) => el("div", { class: "hire-row hire-saved-key" },
        el("span", { class: "hire-bot" }, keyName(i.kind), el("code", { class: "id" }, i.model)),
        more("More for the " + keyName(i.kind) + " key", [{ icon: "pencil", label: "Replace Key", run: () => saveKey(i) }, null,
          { icon: "remove", label: "Remove…", run: () => remove(i, "Remove the " + keyName(i.kind) + " Key?", "Remove Key") }])))));

    const e2b = items.find((i) => i.kind === "e2b");
    const typedKey = text("E2B API Key", e2b ? "Saved" : "From e2b.dev", true);
    const foot = saving(() => { typedKey.value = ""; typed(); });
    const typed = () => foot.show(!!typedKey.value.trim());
    typedKey.addEventListener("input", typed);
    cards.push(card("Computers", { tip: "The E2B account agents' computers run in. An agent moved to another account gets a new computer there, and the one it had is thrown away.",
      side: e2b ? more("More for the E2B key", [{ icon: "remove", label: "Remove…", run: () => remove(e2b, "Remove the E2B Key?", "Remove Key") }]) : null,
      form: () => {
        const put = () => api("PUT", credsPath(), { e2b_key: typedKey.value.trim(), ...(whose === "org" ? { org: true } : {}) });
        if (!e2b || !namesOf(e2b)) return change(foot.save, foot.error, put);
        // A key to another account moves the agents on this one: that is said before it is done.
        const many = e2b.used_by.length > 1;
        confirmDo("Replace the E2B Key?", namesOf(e2b) + (many ? " are" : " is") + " on it. With a key to another E2B account " + (many ? "they get new computers" : "it gets a new computer")
          + " there, and what " + (many ? "they have" : "it has") + " now is thrown away. Another key to the same account changes nothing.", "Replace Key", "destructive", put, load);
      } },
    row("E2B API Key", typedKey), ...foot.nodes));

    const pick = creds.mine && creds.can_org ? choice("Whose credentials", [["mine", "Mine"], ["org", "The Org's"]], whose) : null;
    if (pick) pick.onchange(() => {
      whose = pick.value;
      drawCreds();
    });
    box.replaceChildren(el("div", { class: "page-head" },
      el("div", { class: "heading page-title" },
        el("h1", {}, "Credentials"),
        el("p", { class: "page-sub" }, "Plans, model keys and an E2B key saved once, so a new hire takes only a name.")),
      el("div", { class: "page-actions" }, pick ? pick.node : null)),
    el("div", { class: "hire-stack" }, ...cards));
  }

  $("hire-new").addEventListener("click", newAgent);

  // The sidebar shows the page on a server that has hires, which the org's state says, so it is
  // there as soon as the rest of the sidebar is. The page loads once for the count beside it, and then with
  // the rest of the org while it is the page on screen.
  let asked = false;
  hireHooks.render = () => {
    show("nav-hires", !!state.keeps_agents);
    // Credentials is in the sidebar from the first load for a person, who always has their own to save.
    show("nav-credentials", !!state.keeps_agents && (creds ? !!creds.mine || creds.can_org : !!me.user));
    if (!state.keeps_agents) return void (onPage() && (location.hash = "#agents"));
    if (asked && !onPage() && !onCreds()) return;
    asked = true;
    linkReturned();
    draw();
    load();
  };
  hireHooks.reset = () => {
    list = null;
    creds = null;
    dari = null;
    dariAsked = false;
    places.clear();
    asked = false;
    loads++;
    parts.clear();
    toolEdits.clear();
    loading = false;
  };
  addEventListener("hashchange", () => {
    if (!state || !(onPage() || onCreds())) return;
    draw();
    load();
  });
})();
