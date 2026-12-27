"use strict";

// Hires: the org's hires in a list, and a page for each. A page has tabs: its
// conversation, which people message it in too, then its prompt, its model and computer, each place it
// hears people (whatever messaging extensions the server loads), and what it may reach. An agent is made, changed, and removed here.
// The server returns permissions separately for each viewer.
//
// Credentials: personal subscriptions and organization API keys.
(() => {
  const DOCS_PAGE = DOCS + "hires";
  // Core tool labels grouped by domain; extension tools and their labels come dynamically from list.extension_tools.
  const TOOLS = [
    ["Agents", { list_agents: "List", read_agent: "Read", message_agent: "Message", ask_agent: "Ask", agent_messages: "Read Their Messages", start_agent: "Start", stop_agent: "Stop", peek_pane: "Read Terminal", send_keys: "Send Control Keys" }],
    ["Machines", { list_machines: "List", list_sessions: "List Sessions" }],
    ["People", { list_people: "List" }],
    ["Apps", { message_app: "Reply to App" }],
    ["Mods", { list_mods: "List", call_mod: "Run" }],
    ["Its Computer", { bash: "Run Commands", read: "Read Files", write: "Write Files", edit: "Edit Files" }],
  ];
  // The tabs every agent has. One for each place it hears people comes between them, as the server lists them.
  const FIRST = [["activity", "Activity"], ["prompt", "Prompt"], ["model", "Model"], ["computer", "Computer"]];
  const LAST = [["permissions", "Permissions"], ["tools", "Tools"]];
  // Tabs that were once their own, for a link kept from then.
  const MOVED = { overview: "activity", machines: "permissions", access: "permissions", github: "tools" };

  let list = null; // what the server last said: the agents, and what any of them can be given
  // creds are the saved credentials, the org's and the viewer's own (mine, null for a machine's session).
  let creds = null;
  let credsError = null;
  let listError = null;
  let listRequest = null, credsRequest = null;
  let refreshNewHire = null;
  let tips = 0;
  const parts = new Map(); // agent and card → the card as drawn, and what it was drawn from
  // agent → the org's machines as it has them, which are asked where it starts agents: when, and what came
  const places = new Map();
  // agent → its API keys and where apps send to, asked when its API tab is open: when, and what came; and
  // the key made last from here, shown until the page is left
  const apiKeys = new Map();
  const machineAccess = new Map();

  const onPage = () => page() === "hires";
  const onCreds = () => page() === "credentials";
  const at = routeParts; // [agent, tab]
  const href = (name, tab) => "#hires/" + encodeURIComponent(name) + (tab && tab !== "activity" ? "/" + encodeURIComponent(tab) : "");
  const path = (a, rest) => inOrg("agents/" + encodeURIComponent(a.name) + (rest || ""));
  // An install link is made anew for every load, so it is no change to what is shown.
  const keyOf = (data) => JSON.stringify(data, (k, v) => (k === "install_url" ? undefined : v));
  const named = (name) => list.agents.find((a) => a.name === name);
  const baseProviders = () => list.providers.filter(p => !p.sub);
  const subProviders = () => creds?.subscriptions ? creds.subscriptions.map(({ id, name }) => ({
    id, name, sub: true, models: savedPlan(id)?.models || [],
  })) : list.providers.filter(p => p.sub);
  const provider = (id) => list.providers.find(p => p.id === id && !p.sub) || subProviders().find(p => p.id === id) || { id, name: id, models: [] };
  // Every place people message an agent is a card on its one Messaging tab. The
  // apps that message it over the API have a tab of their own, which only whoever changes it sees.
  const tabsOf = (a) => a.sender_plan ? [...FIRST, ...LAST] : [...FIRST, ...(a.sources.length ? [["messaging", "Messaging"]] : []), ...(a.can_edit ? [["api", "API"]] : []), ...LAST];
  const credsPath = (rest) => inOrg("agent-credentials" + (rest || ""));
  // Older personal keys are removable, never choices for a hire.
  const savedFor = (allowPlans, allowKeys = false) => !creds ? [] : [
    ...(allowPlans ? (creds.mine || []).filter(i => i.subscription) : []),
    ...(allowKeys ? (creds.org || []).filter(i => !i.subscription) : []),
  ];
  const slotOf = (i) => i.id || i.kind;
  const explicitSlot = (i) => i && slotOf(i) !== i.kind ? slotOf(i) : "";
  const savedKind = (allowPlans, kind, allowKeys) => savedFor(allowPlans, allowKeys).find(i => i.kind === kind && !explicitSlot(i));
  const savedModel = () => savedFor(false, creds?.can_org)
    .filter((i) => !explicitSlot(i) && !sandboxFor(i) && (!i.subscription || (!i.reconnect && (i.models || []).length)))
    .sort((x, y) => (x.at < y.at ? 1 : -1))[0];
  const keyName = (kind) => (kind === "custom" ? "Endpoint" : provider(kind).name);
  const subName = (i) => i.name || keyName(i.kind);
  const savedName = (i) => (i.subscription ? "Your " + subName(i) + " Subscription" : "Saved " + keyName(i.kind) + " Key");
  // subKinds are the kinds of subscription a person signs in to on this server, which then keeps the sign-in.
  const subKinds = () => (creds && creds.subscriptions) || [];
  // from is whose saved credentials an agent is on, as the server names them: the org's, or a person's.
  const from = (id) => (id === "org" ? "The Org's" : id + "'s");

  // resumed is the plan a person signed in to from an agent's Model card, which its card opens on when the page
  // is drawn again with what the plan serves.
  let resumed = null;
  const needsCredentials = () => onCreds() || (onPage() && (["model", "computer"].includes(at()[1]) || (!!refreshNewHire && $("dialog").open)));
  // A mutation must read back after it committed. Passive refreshes share an in-flight read.
  function loadList(force = false) {
    if (!force && listRequest) return listRequest;
    const request = api("GET", inOrg("agents?catalog=base")).then(res => {
      if (listRequest !== request) return;
      list = res;
      listError = null;
    }, e => {
      if (listRequest !== request) return;
      listError = e;
      if (e.status === 404) list = null;
    }).finally(() => {
      if (listRequest !== request) return;
      listRequest = null;
      refreshNewHire?.();
      if (state?.keeps_agents) { draw(); hear(); }
    });
    listRequest = request;
    return request;
  }
  function loadCredentials(force = false) {
    if (!force && credsRequest) return credsRequest;
    const request = api("GET", credsPath()).then(value => {
      if (credsRequest !== request) return;
      creds = value;
      credsError = null;
    }, error => {
      if (credsRequest !== request) return;
      creds = null;
      credsError = error;
    }).finally(() => {
      if (credsRequest !== request) return;
      credsRequest = null;
      refreshNewHire?.();
      if (state?.keeps_agents && (needsCredentials() || (onPage() && at()[0]))) draw();
    });
    credsRequest = request;
    return request;
  }
  function load() {
    const roster = loadList(true);
    return needsCredentials() ? Promise.all([roster, loadCredentials(true)]) : roster;
  }
  // Sign-in needs the new credential, even if it happened inside the New Hire dialog.
  async function loadDrawn() {
    loadList(true);
    for (let read = loadCredentials(true); read; read = credsRequest) await read;
  }
  function credentialWait(reload = () => { loadCredentials(true); draw(); }) {
    if (!credsError || credsRequest) return el("span", { role: "status", class: "muted" }, "Loading credentials…");
    const retry = el("button", { type: "button", class: "btn outline sm", onclick: reload }, "Reload Credentials");
    return el("div", {}, el("p", { class: "notice error", role: "alert" }, "Couldn’t load credentials: " + credsError.message), retry);
  }

  // ———— Small pieces ————

  // standing is how an agent is doing, as a status and the words for it.
  const standing = (a) => (a.failed ? ["blocked", "Model Failed"] : a.running ? ["online", "Running"] : ["offline", "Not Running"]);
  const person = (a) => a.owner || "Its Person";
  const providerName = (a) => (a.provider && a.provider !== "custom" ? a.subscription || provider(a.provider).name : "");
  // cents writes a price under a dollar to the cent: $0.1 as $0.10.
  const cents = (price) => (price ? price.replace(/^(\$\d*\.\d)$/, "$10") : "–");
  const modelName = (a) => a.sender_plan ? "Sender’s choice" : (a.model ? (providerName(a) ? providerName(a) + " · " : "") + a.model : "None");
  // modelLabel is a model by the name people know it by, where the catalog has it.
  const modelLabel = (a) => (provider(a.provider).models.find((m) => m.id === a.model) ||
    plans().filter(p => p.kind === a.provider || p.id === a.provider).flatMap(p => p.models).find(m => m.id === a.model) || { name: a.model }).name;
  // answersAs is whom people see an agent as in one of the places it hears them.
  const answersAs = (s) => (s.apps.length ? s.apps[0].name : "The Org's App");
  // pictureOf is the picture an agent shows: its own, or else the one its bot shows people somewhere.
  const pictureOf = (a) => a.photo || (a.sources.flatMap((s) => s.apps).find((app) => app.icon) || {}).icon || "";
  // agentAvatar is an agent's picture, or the initials of its name.
  const agentAvatar = (a, cls) => fillAvatar(el("span", { class: "avatar agent-avatar" + (cls ? " " + cls : ""), "aria-hidden": "true" }),
    pictureOf(a), initials(a.name.replace(/[-_.]+/g, " ")), !cls);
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
  // shownProviders are the providers a person brings a key from. A router is one only where a key is saved,
  // or where it is the one an agent is on; the kinds of subscription are one choice before them all (SUB).
  const shownProviders = (keysOnly, on) => baseProviders().filter(p => keysOnly || !p.router || p.id === on || savedFor(false, creds?.can_org).some(i => i.kind === p.id));
  // SUB is the choice of a subscription among the providers: which plan is chosen beside it.
  const SUB = "~subscription";
  const plans = () => subProviders().flatMap(p => {
    const accounts = (creds?.mine || []).filter(i => i.subscription && i.kind === p.id);
    if (!accounts.length) return [p];
    return accounts.map(i => ({ ...p, id: slotOf(i), kind: i.kind,
      name: i.label ? p.name + " · " + i.label : p.name,
      models: i.models || (explicitSlot(i) ? [] : p.models) }));
  });
  const planProvider = (id) => plans().find(p => p.id === id) || provider(id);
  const savedPlan = (id) => (creds?.mine || []).find(i => i.subscription && slotOf(i) === id);
  const signedIn = (p) => p.models.length > 0 && !savedPlan(p.id)?.reconnect;
  const planOptions = () => [el("option", { value: "" }, "Choose your plan"),
    ...plans().map(p => el("option", { value: p.id }, p.name))];
  const planSelect = () => el("select", { "aria-label": "Plan" }, ...planOptions());
  // The select doubles as the payer choice. Defaults, reconnects, and model changes don't select a payer.
  function payerChoice(plan) {
    let choice;
    plan.addEventListener("change", () => {
      const item = savedPlan(plan.value);
      choice = item?.at && signedIn(planProvider(plan.value)) ? { slot: plan.value, at: item.at } : null;
    });
    return {
      clear: () => { choice = null; },
      confirmed: () => !!choice && choice.slot === plan.value && choice.at === savedPlan(plan.value)?.at && signedIn(planProvider(plan.value)),
    };
  }
  const payerName = (out) => planProvider(out.credential || out.provider).name;
  const orgSandbox = () => creds?.can_org && (creds.org || []).find(i => i.kind === "e2b");
  const sandboxLink = (onclick) => el("a", { class: "link", href: "#credentials", ...(onclick ? { onclick } : {}) }, "Credentials");
  const usualModel = (p) => {
    const usual = savedPlan(p.id)?.model;
    return p.models.some(m => m.id === usual) ? usual : p.models[0]?.id || "";
  };

  // Additional keys are never a default. The picker carries an exact slot,
  // and its endpoint can only be used as saved for that slot.
  function keySlots(allowed, base, key) {
    const node = el("select", { "aria-label": "Saved Credential" });
    let items = [];
    const suggestions = el("datalist", { id: "saved-models-" + (++tips) });
    const selected = () => items.find(i => slotOf(i) === node.value);
    return { node, selected, suggestions, show(p, slot) {
      items = p?.sub ? [] : savedFor(false, allowed).filter(i => i.kind === p?.id);
      const empty = el("option", { value: "" }, "Use Another Key");
      node.replaceChildren(empty, ...items.map(i => el("option", { value: slotOf(i) }, i.label || keyName(i.kind))));
      node.value = slot ?? (items.some(i => !explicitSlot(i)) ? p.id : "");
    }, syncEndpoint() {
      const i = selected();
      suggestions.replaceChildren(...(i?.model_ids || []).map(model => el("option", { value: model })));
      base.readOnly = !!i && !key.value.trim();
      if (base.readOnly) base.value = i.base_url || "";
    }, visible: () => items.length > 0 };
  }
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
  const guardedPath = (a, rest) => {
    const url = path(a, rest);
    return url + (url.includes("?") ? "&" : "?") + "agent=" + encodeURIComponent(a.agent);
  };

  // modelFields are what choosing a model takes: whose it is, which of theirs, and the key for it. start is
  // the model there already, which the fields open on. first, if given, is a choice before the providers
  // that names none of them: what is saved, or the server's own model. wrap puts a label to each field.
  function modelFields({ start, first, wrap }) {
    const none = el("option", { value: "" }, first || "");
    const offered = plans().length > 0;
    const who = el("select", { "aria-label": "Provider" }, first ? none : null, offered ? el("option", { value: SUB }, "Subscription") : null,
      shownProviders(false, start.provider).map((p) => el("option", { value: p.id }, p.name)));
    const plan = planSelect();
    const payer = payerChoice(plan);
    let planVersion = keyOf(planOptions().map(o => [o.value, o.textContent, savedPlan(o.value)?.at]));
    const which = el("select", { "aria-label": "Model" });
    const other = text("Model ID", "As its provider names it");
    const base = text("Endpoint", "https://…/v1");
    const router = text("Router", "Your Default Router");
    const key = text("API Key", "", true);
    const slots = keySlots(creds?.can_org, base, key);
    const slotField = wrap("Saved Credential", picker(slots.node));
    other.setAttribute("list", slots.suggestions.id);
    const whoField = wrap("Provider", picker(who)), planField = wrap("Plan", picker(plan)), whichField = wrap("Model", picker(which)), otherField = wrap("Model ID", other),
      baseField = wrap("Endpoint", base), routerField = wrap("Router", router), keyField = wrap("API Key", key);
    const listen = [];
    const chosen = () => {
      const id = who.value === SUB ? plan.value : who.value;
      return id ? (who.value === SUB ? planProvider(id) : provider(id)) : null;
    };
    // Signed in to from here, the plan serves its models at once.
    const connect = planSignIn((id, loaded) => {
      if (!loaded || plan.value !== id) return;
      payer.clear();
      offer("");
    });
    const model = () => (chosen() ? (chosen().models.length && which.value ? which.value : other.value.trim()) : "");
    const typed = () => {
      const p = chosen();
      planField.hidden = who.value !== SUB;
      connect.show(p && p.sub && !signedIn(p) ? p : null);
      // A router picks the model itself: what is chosen is which router.
      whichField.hidden = !p || !p.models.length || p.router;
      otherField.hidden = !p || p.router || p.sub || (p.models.length > 0 && which.value !== "");
      // A subscription takes no key, nor does what is saved, or the server's own model.
      const saved = slots.selected();
      const usingSaved = saved && !p.sub;
      keyField.hidden = p ? !!p.sub || !!usingSaved : !!none.parentNode;
      slotField.hidden = !slots.visible();
      slots.syncEndpoint();
      router.readOnly = !!usingSaved;
      if (router.readOnly) router.value = saved.base_url || "";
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
      which.value = want ? (listed ? want : "") : p.sub ? usualModel(p) : p.models.length ? p.models[0].id : "";
      other.value = want && !listed ? want : "";
      typed();
    };
    const reset = () => {
      if (start.provider && shownProviders(false, start.provider).some((p) => p.id === start.provider)) who.value = start.provider;
      else if (offered) who.value = "";
      plan.value = "";
      payer.clear();
      base.value = start.base || "";
      router.value = start.base || "";
      key.value = "";
      slots.show(chosen());
      offer(start.model || "");
    };
    who.addEventListener("change", () => {
      plan.value = "";
      payer.clear();
      const saved = savedKind(false, who.value, creds?.can_org);
      base.value = router.value = saved?.base_url || "";
      key.value = "";
      slots.show(chosen());
      offer("");
    });
    plan.addEventListener("change", () => { slots.show(chosen()); offer(""); });
    slots.node.addEventListener("change", () => { base.value = router.value = key.value = ""; typed(); });
    which.addEventListener("change", typed);
    for (const input of [other, base, router, key]) input.addEventListener("input", typed);
    reset();
    const endpoint = () => (chosen() && chosen().custom ? base : router);
    return {
      nodes: [whoField, planField, connect.node, whichField, otherField, slots.suggestions, slotField, baseField, routerField, keyField],
      key,
      payerConfirmed: payer.confirmed,
      refresh() {
        const options = planOptions();
        const version = keyOf(options.map(o => [o.value, o.textContent, savedPlan(o.value)?.at]));
        if (version === planVersion) return;
        planVersion = version;
        const selected = plan.value;
        plan.replaceChildren(...options);
        plan.value = options.some(o => o.value === selected) ? selected : "";
        if (who.value !== SUB) return;
        // Don't leave the same account selected if its sign-in changed: the viewer must choose it again.
        if (payer.confirmed()) offer(model());
        else {
          plan.value = "";
          payer.clear();
          offer("");
        }
      },
      onchange: (fn) => listen.push(fn),
      // differs is whether a model other than the one it opened on is chosen.
      differs: () => (chosen() ? chosen().id : "") !== (start.provider || "") || model() !== (start.model || "") || (!!chosen() && (chosen().custom || chosen().router) && endpoint().value.trim() !== (start.base || "")),
      // body is what was chosen, as the server takes it; an endpoint of one's own is named by its address alone.
      body() {
        const out = {};
        const p = chosen();
        if (p) out.provider = p.kind || p.id;
        const slot = p?.sub ? explicitSlot(savedPlan(p.id)) : explicitSlot(slots.selected());
        if (slot) out.credential = slot;
        if (p?.sub) out.plan_at = savedPlan(p.id)?.at;
        if (!p?.sub && slots.selected()) out.key_saved = true;
        if (p && (p.custom || p.router) && endpoint().value.trim()) out.base_url = endpoint().value.trim();
        if (model()) out.model = model();
        // What takes no key gets none: one typed before choosing it stays out.
        if (key.value.trim() && !keyField.hidden) out.key = key.value.trim();
        return out;
      },
      needsPlan: () => who.value === SUB && !plan.value,
      chosen: () => (chosen() ? chosen().kind || chosen().id : ""),
      // unsigned is the plan chosen that the viewer is not signed in to, which no agent can be put on yet.
      unsigned: () => (chosen() && chosen().sub && !signedIn(chosen()) ? chosen() : null),
    };
  }

  // modelPicker chooses an agent's model: its provider above, then that provider's models in a list with
  // what each costs, or a model's ID for a provider with none listed, and the key. start is the model it
  // has, which it opens on.
  function modelPicker(start) {
    const eligible = plans();
    const was = () => (provider(start.provider).sub ? (eligible.length ? SUB : "") : start.provider || "");
    const who = el("select", { "aria-label": "Provider" }, !start.provider ? el("option", { value: "" }, "The Server's Model") : null,
      eligible.length ? el("option", { value: SUB }, "Subscription") : null,
      shownProviders(false, start.provider).map((p) => el("option", { value: p.id }, p.custom ? "Custom" : p.name)));
    const plan = planSelect();
    const payer = payerChoice(plan);
    const planRow = row("Plan", picker(plan));
    // Signed in to from here, the page is drawn again with what the plan serves, and opens on it (start.signed).
    const connect = planSignIn((id, loaded) => {
      if (start.signed) start.signed(id, loaded);
      // Still on the page once it is loaded, it was not drawn again: it shows the plan as it now is.
      if (loaded && rows.isConnected) draw();
    });
    let picked = start.model || ""; // a model of the list; any other is typed in other
    const other = text("Model ID", "As its provider names it");
    const base = text("Endpoint", "https://…/v1");
    const key = text("API Key", "", true);
    const slots = keySlots(start.allowKeys, base, key);
    const slotRow = row("Saved Credential", picker(slots.node));
    other.setAttribute("list", slots.suggestions.id);
    const rows = el("div", { class: "hire-models" });
    const keyRow = row("API Key", key);
    const listen = [];
    const changed = () => { for (const fn of listen) fn(); };
    const chosen = () => who.value === SUB ? planProvider(plan.value) : provider(who.value);
    const listed = () => chosen().models.some((m) => m.id === picked);
    const model = () => (listed() ? picked : other.value.trim());
    const mark = () => el("span", { class: "hire-mark" }, icon("check"));
    function draw() {
      const p = chosen(), out = [];
      base.placeholder = p.router ? "Your Default Router" : "https://…/v1";
      base.setAttribute("aria-label", p.router ? "Router" : "Endpoint");
      const saved = slots.selected();
      keyRow.hidden = !!p.sub || !!saved;
      slots.syncEndpoint();
      if (slots.visible()) out.push(slotRow, slots.suggestions);
      if (!who.value) {
        out.push(row("Model", "The Server's"));
      } else if (who.value === SUB && !plan.value) {
        keyRow.hidden = true;
        out.push(planRow);
      } else if (p.sub) {
        // A subscription takes no key, and serves the models it lists: those of the viewer's own, where they
        // have signed in to one, and else only the one the agent is on, of someone else's.
        out.push(planRow);
        if (!listed() && picked) out.push(row("Model", el("code", { class: "id" }, picked)));
        if (!signedIn(p)) out.push(connect.node);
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
      connect.show(p.sub && !signedIn(p) ? p : null);
      rows.replaceChildren(...out);
    }
    const switched = () => {
      const p = chosen();
      // Back on the plan it is on, it is on the model it has.
      picked = p.id === (start.credential || start.provider) ? start.model || "" : p.sub ? usualModel(p) : p.models.length ? p.models[0].id : "";
      other.value = "";
      slots.show(p, p.id === start.provider ? (start.keyFrom ? start.credential || start.provider : "") : undefined);
      base.value = p.id === start.provider ? start.base || "" : "";
      key.value = "";
      draw();
      changed();
    };
    who.addEventListener("change", () => { plan.value = ""; payer.clear(); switched(); });
    plan.addEventListener("change", switched);
    slots.node.addEventListener("change", () => { key.value = ""; base.value = ""; draw(); changed(); });
    for (const input of [other, base, key]) input.addEventListener("input", changed);
    const reset = () => {
      who.value = was();
      plan.value = "";
      payer.clear();
      slots.show(chosen(), start.keyFrom ? start.credential || start.provider : "");
      picked = start.model || "";
      other.value = listed() ? "" : start.model || "";
      base.value = start.base || "";
      key.value = "";
      draw();
      changed();
    };
    reset();
    if (start.open && eligible.some((p) => p.id === start.open)) {
      who.value = SUB;
      switched();
    }
    return {
      needsPlan: () => who.value === SUB && !plan.value,
      side: picker(who),
      nodes: [rows, keyRow],
      key,
      reset,
      onchange: (fn) => listen.push(fn),
      payerConfirmed: payer.confirmed,
      differs: () => (who.value ? chosen().kind || chosen().id : "") !== (start.provider || "") ||
        (!chosen().sub && (slots.selected() ? slotOf(slots.selected()) : "") !== (start.keyFrom ? start.credential || start.provider : "")) || model() !== (start.model || "") || ((!!chosen().custom || !!chosen().router) && base.value.trim() !== (start.base || "")),
      // unsigned is the plan chosen that the viewer is not signed in to, which no agent can be put on yet.
      unsigned: () => (chosen().sub && !signedIn(chosen()) ? chosen() : null),
      body() {
        const out = {}, p = chosen();
        if (who.value) out.provider = p.kind || p.id;
        const selected = p.sub ? savedPlan(p.id) : slots.selected();
        const slot = explicitSlot(selected);
        if (slot) out.credential = slot;
        if (p.sub) out.plan_at = selected?.at;
        if (!p.sub && selected && !key.value.trim()) out.key_saved = true;
        if ((p.custom || p.router) && base.value.trim()) out.base_url = base.value.trim();
        if (model()) out.model = model();
        // A subscription takes no key: one typed before choosing it stays out.
        if (key.value.trim() && !keyRow.hidden) { delete out.credential; out.key = key.value.trim(); }
        return out;
      },
      chosen: () => chosen().kind || chosen().id,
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

  // Before the first list arrives we know the address, not the permissions,
  // messaging sources or provider. Keep the real tab rail and card grids.
  function loadingKey() {
    return el("div", { class: "hire-row hire-key-name" }, el("span", { class: "sr-only", role: "status" }, "Loading keys…"), bone(240, 32), bone(88, 28));
  }

  function loadingCards(tab) {
    const control = width => bone(width, 36);
    const field = label => row(label, el("span", { class: "select" }, bone("100%", 32)));
    const line = width => el("div", { class: "hire-row" }, bone(width), bone(56));
    switch (tab) {
      case "prompt":
        return [card("Prompt", { side: bone(72) }, el("div", { class: "hire-prompt-input" },
          [88, 94, 60, 78, 40].map(w => bone(w + "%"))))];
      case "model":
        return [card("Model", { side: control(68) },
          row("Provider", bone(72)), row("Model", bone(96)), row("Price per Million Tokens", bone(116)), row("API Key", bone(96)))];
      case "computer":
        return [card("Computer", { side: control(188) })];
      case "messaging":
        return [card("Messaging", { side: control(100) }, line(128), line(84))];
      case "api":
        return [card("Keys", { side: bone(64) }, loadingKey())];
      case "permissions":
        return [card("Machines", {}, field("Search"), line(84), line(108))];
      case "tools":
        return [card("Base Tools", { side: bone(56) }, line(72), line(84)), card("Extension Tools", {}, line(60))];
      default:
        return [el("div", { class: "entries hire-log" }, loadingLog()),
          el("div", { class: "hire-say hire-say-row" }, control("100%"), control(68))];
    }
  }

  hireHooks.pending = () => {
    if (onCreds()) {
      delete $("hire-saved").dataset.key;
      return pending($("hire-saved"), "credentials", el("div", { class: "page-head" }, el("h1", {}, "Credentials")),
        credentialSection("My Subscriptions", null, credentialSkeleton(1)),
        credentialSection("Model API Keys", bone(112, 32), credentialSkeleton(3)),
        credentialSection("Sandboxes", bone(124, 32), credentialSkeleton(2)));
    }
    if (!onPage()) return;
    const [name, tab] = at();
    show("hire-list", !name);
    show("hire-detail", !!name);
    if (name) return drawAgent(null, MOVED[tab] || tab || "activity");
    loadingTable("hire");
    const actions = $("hire-list").querySelector(".page-actions");
    if (!actions.querySelector(".bone")) actions.append(bone(98, 32));
  };

  function draw() {
    if ((onPage() || onCreds()) && listError) {
      if (listError.status === 404) { location.hash = "#agents"; return; }
      if (!list) {
        show("hire-panel", false);
        tabSizes.disconnect();
        $("hire-detail").replaceChildren();
        $("hire-list").querySelector(".page-actions .bone")?.remove();
        $("hire-saved").replaceChildren();
      }
      fail("Couldn't load the hires: " + listError.message);
      if (!list) return;
    }
    if (!list) return hireHooks.pending();
    $("n-hires").textContent = list.agents.length || "";
    for (const where of [...parts.keys()]) if (!named(where.split("/")[0])) parts.delete(where);
    for (const name of [...places.keys()]) if (!named(name)) places.delete(name);
    for (const id of machineAccess.keys()) if (!list.agents.some(x => x.agent === id)) machineAccess.delete(id);
    for (const id of toolEdits.keys()) if (!list.agents.some(x => x.agent === id)) toolEdits.delete(id);
    // Credentials are there for whoever has some to change: a person their own, an owner the org's.
    const saves = creds ? !!creds.mine || creds.can_org : !!me.user;
    show("nav-credentials", saves);
    if (onCreds()) {
      if (!saves) { location.hash = "#agents"; return; }
      if (!creds) {
        if (!credsError || credsRequest) return hireHooks.pending();
        const box = $("hire-saved");
        delete box.dataset.key;
        box.replaceChildren(el("div", { class: "page-head" }, el("h1", {}, "Credentials")), credentialWait());
        return;
      }
      return drawCreds();
    }
    if (!onPage()) return;
    const [name, tab] = at();
    const a = name ? named(name) : null;
    // Old bookmarks still point at the same agent.
    if (name && !a && onPage()) {
      const current = list.agents.find((x) => x.names?.includes(name));
      if (current) return location.replace(href(current.name, tab));
    }
    // An agent that is gone leaves its page for the list.
    if (name && !a && onPage()) return void (location.hash = "#hires");
    show("hire-list", !a);
    show("hire-detail", !!a);
    if (a) return drawAgent(a, MOVED[tab] || tab || "activity");
    $("hire-list").querySelector(".page-actions .bone")?.remove();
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
          el("p", {}, "Create an agent, then grant access to the machines it needs."),
          list.can_make ? el("button", { type: "button", class: "btn primary sm", onclick: newAgent }, icon("plus"), "New Hire") : null]));
    }
    const body = $("hire-rows"), key = keyOf(list.agents.map((x) => [x.name, x.running, x.failed, x.owner, x.by, modelName(x), x.sources, x.photo]));
    if (body.dataset.key === key) return;
    body.dataset.key = key;
    const focused = body.contains(document.activeElement) ? document.activeElement.getAttribute("href") : null;
    body.replaceChildren(...list.agents.map((x) => {
      const [kind, words] = standing(x);
      const reached = x.sources.map((s) => el("span", { class: "hire-source" }, icon(s.kind, "conn-logo"), answersAs(s),
        s.apps.length && !s.apps[0].installed ? el("span", { class: "chip" }, "Not Installed") : null));
      return el("tr", { class: "mod-row", onclick: () => { location.hash = href(x.name); } },
        el("td", {}, el("a", { class: "hire-name", href: href(x.name), onclick: (e) => e.stopPropagation() }, agentAvatar(x), x.name)),
        el("td", {}, status(kind, words)),
        el("td", {}, x.owner || x.by || "—"),
        el("td", { class: "muted" }, modelName(x)),
        el("td", {}, el("div", { class: "hire-sources" }, reached)));
    }));
    if (focused) [...body.querySelectorAll(".hire-name")].find(a => a.getAttribute("href") === focused)?.focus({ preventScroll: true });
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
    const name = a ? a.name : at()[0];
    const tabs = a ? tabsOf(a) : [...FIRST, ["messaging", "Messaging"], ["api", "API"], ...LAST];
    if (a && a.sources.some((s) => s.kind === tab)) tab = "messaging"; // a link to the tab each place had
    if (!tabs.some(([id]) => id === tab)) tab = "activity";
    const box = $("hire-detail");
    let head = box.querySelector(".page-head"), nav = box.querySelector(".hire-tabs"), body = box.querySelector(".hire-stack");
    if (!body) {
      head = el("div", { class: "page-head" });
      nav = el("nav", { class: "hire-tabs", "aria-label": "Parts of This Agent" });
      body = el("div", { class: "hire-stack" });
      box.replaceChildren(head, el("div", { class: "notice hire-picture-note", role: "status", hidden: "" }), nav, body);
    }
    const navKey = keyOf([name, tabs]);
    if (nav.dataset.key !== navKey) {
      nav.dataset.key = navKey;
      tabSizes.disconnect();
      nav.replaceChildren(...tabs.map(([id, title]) => el("a", { href: href(name, id), "data-title": title }, title)));
      tabSizes.observe(nav);
      for (const link of nav.children) tabSizes.observe(link);
    }
    const current = nav.children[tabs.findIndex(([id]) => id === tab)];
    if (!current.hasAttribute("aria-current")) {
      nav.querySelector("[aria-current]")?.removeAttribute("aria-current");
      current.setAttribute("aria-current", "page");
      revealTab(nav);
    }
    body.inert = !a;
    if (!a) {
      delete head.dataset.key;
      head.replaceChildren(el("div", { class: "heading" },
        el("a", { class: "back", href: "#hires", "aria-label": "Back to Hires" }, icon("chevron-left")),
        el("span", { class: "avatar agent-avatar lg" }), bone(48, 18), bone(62),
        el("span", { class: "hire-facts" }, bone(64, 20), bone(84, 20), bone(76, 20))),
        el("div", { class: "page-actions" }, el("span", { class: "icon-btn" }, icon("more"))));
      const title = current.textContent;
      body.replaceChildren(...loadingCards(tab));
      return head.append(el("span", { class: "sr-only", role: "status" }, "Loading " + title + "…"));
    }
    drawPictureNote(a.name);
    const [kind, words] = standing(a);
    const headKey = keyOf([a.name, kind, a.creator_edits, a.owner, a.can_remove, a.provider, a.model, a.sources, a.waiting, a.at, a.by, a.agent, a.photo, a.can_edit]);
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
        el("span", { class: "hire-facts" }, el("span", { class: "chip" }, "Created by " + (a.owner || a.by || "—")),
          a.model ? el("span", { class: "chip hire-model-label" }, modelLabel(a)) : null,
          !a.sender_plan ? a.sources.map((s) => el("span", { class: "chip" }, icon(s.kind, "conn-logo"), answersAs(s))) : el("span", { class: "chip" }, "Sender’s choice"),
          a.waiting ? el("span", { class: "chip" }, a.waiting + " Waiting") : null)),
      el("div", { class: "page-actions" }, el("button", { type: "button", class: "icon-btn", "aria-label": "More for " + a.name, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, "More for " + a.name, made || null) }, icon("more"))));
    }
    const modelChip = head.querySelector(".hire-model-label");
    if (modelChip && modelChip.textContent !== modelLabel(a)) modelChip.textContent = modelLabel(a);
    // A key made here is shown on its tab once: leaving the tab after it was shown is leaving it behind. One
    // still being made, or not yet drawn, waits for the tab.
    if (tab !== "api" && apiKeys.get(a.name)?.made?.shown) apiKeys.get(a.name).made = null;
    const draws = { activity, prompt, model, computer, messaging: (a) => a.sources.flatMap((s) => reachedOn(a, s)), api: apiTab, permissions, tools: toolCards };
    const note = tab === "activity" || a.can_edit ? null : part(a, "read-only", [a.creator_edits, a.owner, !!me.user], () => readOnly(a));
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
        : a.creator_edits ? "Only " + person(a) + " changes this agent."
          : "Only an owner of " + (state.org_name || state.org) + " changes this agent.");
  }

  // activity is an agent's conversation, as the Agents page shows any agent's, with a box to message it
  // in for whoever it hears from.
  function activity(a) {
    const failed = a.failed ? part(a, "failed", [a.failed], () => el("div", { class: "notice error", role: "alert" }, "Its model could not answer the last message: " + a.failed)) : null;
    const log = part(a, "heard", [a.agent], () => el("div", { class: "entries hire-log", tabindex: "0", role: "log", "aria-label": "What " + a.name + " has been doing" },
      loadingLog()));
    return [failed, log, a.can_message ? part(a, "say", [a.name, a.agent, a.sender_plan, a.sender_plan ? plans().filter(signedIn) : null], () => composer(a)) : null];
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
    const choices = a.sender_plan ? plans().filter(signedIn).flatMap((p) => p.models.map((m) => ({ provider: p.kind || p.id, credential: explicitSlot(savedPlan(p.id)), plan_at: savedPlan(p.id)?.at, model: m.id, label: p.name + " · " + m.name }))) : [];
    if (a.sender_plan && !choices.length) return el("div", { class: "notice" },
      el("a", { href: "#credentials" }, "Connect a personal subscription"), " to message this hire.");
    const select = el("select", { "aria-label": "Your subscription and model" }, choices.map((c) => el("option", {}, c.label)));
    const consent = tick("Use my subscription for this message and its retries", false);
    let sending = false;
    const notice = a.sender_plan ? el("div", { class: "hire-payment" },
      choices.length > 1 ? picker(select) : el("strong", {}, choices[0].label),
      el("label", { class: "hire-check" }, consent, "Use my subscription for this message and its retries"),
      el("span", { class: "muted" }, "The conversation and computer are shared.")) : null;
    consent.addEventListener("change", () => fit());
    select.addEventListener("change", () => { consent.checked = false; fit(); });
    const fit = () => {
      box.style.height = "auto";
      box.style.height = Math.min(box.scrollHeight + 2, 200) + "px";
      go.disabled = sending || !box.value.trim() || (a.sender_plan && !consent.checked);
    };
    box.addEventListener("input", fit);
    const send = () => {
      if (!box.value.trim() || go.disabled) return;
      error.hidden = true;
      const body = { text: box.value };
      if (a.sender_plan) {
        Object.assign(body, choices[select.selectedIndex], { use_plan: a.agent });
        delete body.label;
        consent.checked = false;
      }
      sending = consent.disabled = select.disabled = box.readOnly = true;
      working(go, async () => {
        try {
          await api("POST", path(a, "/messages"), body);
        } catch (e) {
          return said(error, e.message);
        }
        box.value = "";
        fit();
        follow = true;
        await hear(true);
        // Its answer comes in a few seconds; the page reads it again before the next poll.
        setTimeout(hear, 2500);
      }).finally(() => { sending = consent.disabled = select.disabled = box.readOnly = false; fit(); });
    };
    box.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        send();
      }
    });
    return el("form", { class: "hire-say", onsubmit: (e) => { e.preventDefault(); send(); } }, notice, error, el("div", { class: "hire-say-row" }, box, go));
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
        if (form.isConnected && $("dialog").open) $("dialog").close();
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
    const onSaved = a.can_edit ? savedKind(false, a.provider, a.org_keys) : null;
    const kinds = a.can_edit ? savedFor(false, a.org_keys).map((i) => i.kind) : [];
    // Which plans the viewer must sign in to again is part of what the card shows: one signed in to again
    // serves what it did, and is drawn as signed in.
    const signIns = plans().map(p => [p, savedPlan(p.id)?.at]);
    const ended = a.can_edit ? plans().filter((p) => !signedIn(p)).map((p) => p.id) : [];
    return [part(a, "model", [a.agent, a.creator_edits, signIns, a.provider, a.model, a.base_url, a.credential, a.own_key, a.key_from, a.can_edit, list.providers, subProviders(), a.subscription, a.failed, kinds, ended, !!creds, credsError?.message, !!credsRequest && !creds], () => {
      if (a.sender_plan) return card("Model", {}, row("Model", "Chosen by each sender"), row("Subscription", "Each sender’s own"));
      const onSub = !!a.subscription || !!provider(a.provider).sub;
      const whose = a.key_from ? from(a.key_from) + (onSub ? " Subscription" : " Saved Key") : a.own_key ? "The Org's Own" : "The Server's";
      const m = provider(a.provider).models.find((x) => x.id === a.model);
      const summary = el("div", {}, providerName(a) ? row("Provider", providerName(a)) : null,
        row("Model", a.model ? el("span", {}, modelLabel(a), m && m.name !== a.model ? [" · ", el("code", { class: "id" }, a.model)] : null) : "None"),
        m?.in ? row("Price per Million Tokens", cents(m.in) + " in · " + cents(m.out) + " out") : null,
        provider(a.provider).router ? row("Router", a.base_url || "The Account's Default") : a.base_url ? row("Endpoint", a.base_url) : null,
        onSub ? row("Subscription", a.own_key ? whose : a.key_from ? whose + " (not authorized)" : "Not authorized") : row("API Key", whose),
        onSub && a.failed ? el("div", { class: "notice warning hire-note", role: "status" }, a.failed) : null);
      if (!a.can_edit) return card("Model", {}, summary);
      if (!creds) return card("Model", {}, summary, credentialWait());

      const open = resumed && resumed.agent === a.name ? resumed.plan : "";
      resumed = null;
      const fields = modelPicker({ allowKeys: a.org_keys, provider: a.provider, model: a.model,
        base: a.base_url, credential: a.credential, keyFrom: onSub ? "" : a.key_from, failed: a.failed, open,
        signed: (plan, loaded) => { resumed = loaded ? null : { agent: a.name, plan }; } });
      const payer = el("p", { class: "hire-none" }, a.creator_edits
        ? "Saving replaces the current payer with your subscription."
        : "Saving replaces the current payer with your subscription, including requests from other people and integrations.");
      const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
      const save = el("button", { type: "submit", class: "btn primary sm" }, "Save");
      const changeButton = el("button", { type: "button", class: "btn outline sm", "data-hold": "model-change", "aria-expanded": "false",
        onclick: () => toggle(true) }, "Change");
      const cancel = el("button", { type: "button", class: "btn outline sm", onclick: () => toggle(false) }, "Cancel");
      let busy = false;
      const needsKey = () => fields.differs() && !(a.own_key && !a.key_from && fields.chosen() === a.provider) && !fields.body().key_saved;
      function update() {
        const out = fields.body(), sub = !!provider(out.provider).sub;
        fields.key.placeholder = needsKey() ? "Your key for this model" : a.key_from ? whose : a.own_key ? "Its Own Key" : whose;
        payer.hidden = !sub;
        save.textContent = sub && out.plan_at ? "Save · Use " + payerName(out) + " Subscription" : "Save";
        save.disabled = busy || fields.needsPlan() || !out.model || (sub
          ? !fields.payerConfirmed() || !!fields.unsigned()
          : !(fields.differs() || out.key) || (needsKey() && !out.key));
      }
      const use = onSaved && (!a.key_from || !a.own_key) ? el("button", { type: "button", class: "btn outline sm", onclick: () => submit(use,
        { key_saved: true, provider: onSaved.kind, model: a.model }) }, "Use " + savedName(onSaved)) : null;
      if (use) fields.key.after(use);
      const editor = el("form", { "aria-label": "Change model", hidden: "", onsubmit: e => {
        e.preventDefault();
        update();
        if (editor.hidden || save.disabled) return;
        const body = fields.body();
        if (provider(body.provider).sub) body.use_plan = a.agent;
        return submit(save, body);
      } }, row("Provider", fields.side), ...fields.nodes, payer, error,
        el("div", { class: "hire-foot hire-payer-actions" }, cancel, save));
      function toggle(on, focus = true) {
        editor.hidden = !on;
        changeButton.hidden = on;
        changeButton.setAttribute("aria-expanded", String(on));
        if (!on) {
          fields.reset();
          error.hidden = true;
        }
        if (focus) (on ? fields.side.querySelector("button") : changeButton)?.focus();
      }
      async function submit(button, body) {
        if (editor.hidden || busy) return;
        busy = true;
        editor.inert = true;
        try {
          const saved = await change(button, error, () => api("PUT", guardedPath(a), body));
          if (saved && editor.isConnected) toggle(false);
          else if (editor.isConnected) { editor.inert = false; button.focus(); }
          if (saved && !document.activeElement.closest(".hire-card")) $("hire-detail").querySelector('[data-hold="model-change"]')?.focus();
        } finally {
          editor.inert = busy = false;
          update();
        }
      }
      fields.onchange(update);
      toggle(!!open, false);
      update();
      return card("Model", { tip: "A new model or key is tried before it is kept. Keys are sealed on the server and never shown again.", side: changeButton }, summary, editor);
    })];
  }

  function computer(a) {
    const saved = a.can_edit && a.org_keys ? orgSandbox() : null;
    return [part(a, "computer", [a.agent, a.sandbox, a.own_e2b, a.e2b_from, a.can_edit, a.org_keys, !!saved, saved?.at, saved?.label, !!creds, credsError?.message, !!credsRequest && !creds], () => {
      const onOrg = a.e2b_from === "org";
      const label = saved?.label || "Organization’s Saved E2B Key";
      const account = !a.sandbox ? "None Yet" : onOrg ? label :
        a.e2b_from ? from(a.e2b_from) + " Saved E2B Key" : a.own_e2b ? "Its Own E2B Key" : "The Server’s E2B Account";
      const detail = { tip: "Where it runs commands and keeps files. Moving to another E2B account replaces the computer and deletes its files." };
      const rows = [row("Sandbox", a.sandbox ? "E2B" : "None Yet")];
      const current = row("E2B Account", account);
      if (!a.can_edit || !a.org_keys) return card("Computer", detail, ...rows, current);
      if (!creds) return card("Computer", detail, ...rows, current, credentialWait());
      if (!saved) return card("Computer", detail, ...rows, current,
        creds.can_org ? el("p", { class: "hire-none" }, "No organization sandbox credential is saved. Add one in ", sandboxLink(), ".") : null);
      if (onOrg && a.sandbox) return card("Computer", detail, ...rows, current);

      const which = el("select", { "aria-label": "E2B Account" },
        el("option", { value: "current" }, account), el("option", { value: "saved" }, label));
      const foot = saving(() => { which.value = "current"; typed(); });
      foot.save.textContent = "Save · Use Saved E2B Key";
      const impact = el("p", { class: "hire-none", hidden: "" }, "Moving to another E2B account replaces this computer and deletes its files.");
      const typed = () => {
        const selected = which.value === "saved";
        impact.hidden = !a.sandbox || !selected;
        foot.show(selected);
      };
      which.addEventListener("change", typed);
      return card("Computer", { ...detail, form: async () => {
        if (foot.save.disabled || which.value !== "saved") return;
        const fresh = orgSandbox();
        if (!fresh || fresh.at !== saved.at) return said(foot.error, "The saved sandbox credential changed. Reselect it before saving");
        if (!await change(foot.save, foot.error, () => api("PUT", guardedPath(a), { e2b_saved: true }))) {
          // A key removed while this form was open is no longer an available choice.
          await loadCredentials(true);
        }
      } }, ...rows, row("E2B Account", picker(which)), impact, ...foot.nodes);
    })];
  }

  // reachedOn is one place an agent is messaged: a card of its own on the Messaging tab.
  function reachedOn(a, s) {
    return [part(a, s.kind + "/bot", [s, a.creator_edits, a.owner, a.can_edit, ownsOrg(), a.photo, a.at], () => bots(a, s))];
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
        : loadingKey());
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

  const requestLink = id => dashboard(org) + "&machine_access_request=" + encodeURIComponent(id);
  const requestPath = (id, rest = "") => inOrg("agent-machine-access/" + encodeURIComponent(id) + rest);
  const machinePath = id => "/machine-access" + (id ? "/" + encodeURIComponent(id) : "");

  function scopeDetails(scope) {
    return [row("Read and message", scope.read ? "Shared agents and sessions" : "No"),
      row("Start agents", !scope.start ? "No" : scope.all_folders ? "Any folder" :
        el("span", { class: "hire-folders" }, (scope.folders || []).map(f => el("code", {}, f)))),
      row("Custom launch arguments", scope.start && scope.args ? "Allowed" : "Not allowed")];
  }

  function reviewLink(request, mine) {
    return el("a", { class: "btn outline sm", href: requestLink(request.id) }, mine ? "Review request" : "Open approval link");
  }

  function requestMachine(a, m) {
    const current = m.grant || {};
    const read = tick("Read and Message", !!current.read);
    const start = tick("Start Agents", !!current.start);
    const args = tick("Allow Custom Launch Arguments", !!current.args);
    const folderMode = checked => {
      const radio = el("input", { type: "radio", name: "hire-start-folders" });
      radio.checked = checked;
      return radio;
    };
    const selected = folderMode(!current.all_folders);
    const anywhere = folderMode(!!current.all_folders);
    const folders = el("textarea", { id: "hire-access-folders", class: "input hire-access-paths", rows: 3,
      "aria-describedby": "hire-access-folders-hint hire-access-folders-error", spellcheck: "false", autocapitalize: "off",
      placeholder: "/path/to/project" }, (current.folders || []).join("\n"));
    const pathError = el("p", { id: "hire-access-folders-error", class: "hire-access-error", role: "status" });
    const listed = el("div", { class: "field" },
      el("label", { for: folders.id }, "Allowed Folders"),
      el("p", { id: "hire-access-folders-hint", class: "hire-access-hint" }, "One absolute path on the machine per line."), folders, pathError);
    const anyHint = el("p", { class: "hire-access-hint" }, "Start in any folder the machine permits.");
    const check = (key, box, label, hint, cls = "") => {
      const detail = el("span", { class: "hire-access-hint" + cls, id: "hire-access-" + key }, hint);
      box.setAttribute("aria-describedby", detail.id);
      return el("label", { class: "hire-access-row" }, el("span", {}, el("strong", {}, label), detail), box);
    };
    const startFields = el("div", { class: "hire-access-start" },
      el("fieldset", { class: "hire-access-location" }, el("legend", {}, "Start Location"),
        el("div", { class: "hire-access-modes" }, el("label", {}, selected, "Selected Folders"), el("label", {}, anywhere, "Any Folder")),
        listed, anyHint),
      check("args", args, "Allow Custom Launch Arguments", "Advanced: custom flags can change agent behavior, including approval prompts.", " hire-access-risk"));
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const reason = el("p", { id: "hire-access-reason", class: "hire-access-hint", role: "status" });
    const save = el("button", { type: "submit", class: "btn primary", "aria-describedby": reason.id }, "Request Access");
    const cancel = el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel");
    const owner = m.owner_name || "The machine owner";
    const encoder = new TextEncoder();
    const update = () => {
      const choosingPaths = start.checked && !anywhere.checked;
      startFields.hidden = !start.checked;
      listed.hidden = !choosingPaths;
      anyHint.hidden = choosingPaths;
      const paths = new Set();
      let invalid = "";
      if (choosingPaths) {
        // Match the server's start-folder rules without silently rewriting the requested scope.
        for (const [i, line] of folders.value.split("\n").entries()) {
          const path = line.trim();
          if (!path) continue;
          if (path === "/") invalid = "Choose Any Folder to allow starts from the root folder.";
          else if (!path.startsWith("/")) invalid = "Enter an absolute path starting with /.";
          else if (path.includes("\0") || path.includes("\r")) invalid = "Remove hidden line breaks or null characters.";
          else if (path.slice(1).split("/").some(part => !part || part === "." || part === "..")) invalid = "Remove extra slashes and . or .. segments.";
          else if (encoder.encode(path).length > 1024) invalid = "Use a path of at most 1,024 bytes.";
          if (invalid) {
            invalid = "Line " + (i + 1) + ": " + invalid;
            break;
          }
          paths.add(path);
        }
        if (!invalid && paths.size > 32) invalid = "Enter up to 32 folders.";
      }
      const why = !read.checked && !start.checked ? "Select at least one permission." :
        invalid ? "Fix the folder paths to continue." : choosingPaths && !paths.size ? "Enter at least one folder path." : "";
      if (pathError.textContent !== invalid) pathError.textContent = invalid;
      if (reason.textContent !== why) reason.textContent = why;
      folders.setAttribute("aria-invalid", String(!!invalid));
      save.disabled = !!why;
      return { read: read.checked, start: start.checked, all_folders: start.checked && anywhere.checked,
        folders: [...paths], args: start.checked && args.checked };
    };
    const form = el("form", { class: "form hire-access-form", onsubmit: async e => {
      e.preventDefault();
      if (form.inert) return;
      const scope = update();
      if (save.disabled) return;
      error.hidden = true;
      form.inert = true;
      try {
        const request = await api("POST", guardedPath(a, machinePath()), { machine: m.id, scope });
        refreshMachines(a, true);
        if (!form.isConnected || !$("dialog").open) return;
        openDialog("Machine Access Requested", "", note("No access changes until " + (m.owner_name || "the machine owner") + " approves this exact scope."),
          copyRow(new URL(requestLink(request.id), location.origin).href, "Share this link with the machine owner"),
          el("div", { class: "actions" }, reviewLink(request, m.can_manage),
            el("button", { type: "button", class: "btn outline sm", onclick: () => $("dialog").close() }, "Done")));
      } catch (e) {
        said(error, e.message);
      } finally {
        form.inert = false;
        if (form.isConnected && $("dialog").open) save.focus();
      }
    } }, el("div", { class: "hire-access-context" }, icon("monitor"), el("div", {},
      el("p", {}, el("strong", {}, a.name), " on ", el("strong", {}, m.name)),
      el("p", { class: "hire-access-hint" }, owner + " must approve. Access stays unchanged until then."))),
    el("div", { class: "hire-access-permissions" },
      check("read", read, "Read and Message", "Read and message shared agents and sessions."),
      check("start", start, "Start Agents", "Launch agents on this machine."), startFields),
    error, el("div", { class: "hire-access-footer" }, reason, el("div", { class: "hire-acts" }, cancel, save)));
    form.addEventListener("input", update);
    update();
    openDialog(m.grant || m.legacy_given ? "Change Machine Access" : "Request Machine Access", "", form);
  }

  function revokeMachine(a, m) {
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const revoke = el("button", { type: "button", class: "btn destructive", onclick: () => working(revoke, async () => {
      error.hidden = true;
      try {
        await api("DELETE", guardedPath(a, machinePath(m.id)));
      } catch (e) {
        return said(error, e.message);
      }
      if (revoke.isConnected && $("dialog").open) $("dialog").close();
      refreshMachines(a, true);
    }) }, "Revoke access");
    openDialog("Revoke Machine Access?", "", note("Remove all access for " + a.name + " on " + m.name + " and cancel pending requests for this machine."), error,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), revoke));
  }

  function refreshMachines(a, force = false) {
    const got = machineAccess.get(a.agent);
    if (got?.loading && !force) return;
    const entry = { ...got, loading: true };
    machineAccess.set(a.agent, entry);
    api("GET", guardedPath(a, machinePath())).then(out => {
      Object.assign(entry, { machines: out.machines, error: "", unavailable: false });
    }).catch(e => {
      Object.assign(entry, { machines: null, error: e.message, unavailable: e.status === 404 });
    }).finally(() => {
      Object.assign(entry, { at: Date.now(), loading: false });
      if (machineAccess.get(a.agent) === entry && onPage()) draw();
    });
  }

  function machinesCard(a) {
    const got = machineAccess.get(a.agent);
    if (!got || (!got.loading && Date.now() - got.at > 10000)) refreshMachines(a);
    const legacy = places.get(a.name);
    if ((got?.unavailable || got?.machines?.some(m => m.legacy_given && !m.grant && !m.revoked)) &&
      (!legacy || (!legacy.asking && Date.now() - legacy.at > 10000))) askPlaces(a);
    const node = part(a, "machines", [a.agent], () => machineEditor(a));
    node.update(a, got, legacy);
    return node;
  }

  function machineEditor(agent) {
    const search = text("Search by machine or owner", "Search by machine or owner");
    search.type = "search";
    const filter = choice("Show machines", [["all", "All"], ["granted", "Granted"]], "all");
    const count = el("span", { class: "hire-count", role: "status" });
    const rows = el("div", {});
    const notice = el("p", { class: "hire-none", role: "status" });
    const retry = el("button", { type: "button", class: "btn outline sm", onclick: () => {
      retry.hidden = true;
      notice.textContent = "Loading machine access…";
      refreshMachines(a);
    } }, "Retry");
    const range = el("span", { class: "hire-count", role: "status" });
    const size = 6;
    let page = 0, a = agent, source = [], last;
    const arrow = (label, symbol, step) => el("button", { type: "button", class: "icon-btn sm", "aria-label": label,
      onclick: () => { page += step; render(); } }, icon(symbol));
    const prev = arrow("Previous page", "chevron-left", -1), next = arrow("Next page", "chevron", 1);
    const pager = el("div", { class: "hire-row" }, range, el("div", { class: "hire-pages" }, prev, next));
    const searchRow = el("div", { class: "hire-row hire-machine-search" }, search, filter.node);
    const reset = () => { page = 0; render(); };
    search.addEventListener("input", reset);
    filter.onchange(reset);
    const given = m => !!m.grant || (m.legacy_given && !m.revoked);
    const action = (label, m, handler, aria) => el("button", { type: "button", class: "btn outline sm", "aria-label": aria + " " + m.name,
      "aria-haspopup": "dialog", "data-action": aria, onclick: () => handler(a, m) }, label);
    function render() {
      const query = search.value.trim().toLowerCase();
      const matches = source.filter(m => (filter.value === "all" || given(m)) &&
        (m.name + " " + (m.owner_name || "")).toLowerCase().includes(query));
      count.textContent = source.length ? source.filter(given).length + " of " + source.length + " granted" : "";
      page = Math.max(0, Math.min(page, Math.ceil(matches.length / size) - 1));
      const start = page * size;
      pager.hidden = matches.length <= size;
      prev.disabled = !page;
      next.disabled = start + size >= matches.length;
      range.textContent = (start + 1) + "–" + Math.min(start + size, matches.length) + " of " + matches.length;
      const inDialog = $("dialog").open;
      const target = inDialog ? opener : document.activeElement;
      const restore = rows.contains(target);
      rows.replaceChildren(...matches.slice(start, start + size).map(m => {
        const pending = (m.pending || []).filter(req => req.status === "pending");
        const scope = m.grant;
        const legacy = m.legacy;
        const starts = scope?.start ? (scope.all_folders ? "Start: any folder" : "Start: selected folders") : "";
        const startOff = (starts || (given(m) && legacy?.lets)) && !a.tools.includes("start_agent");
        return el("div", { class: "hire-machine-row", "data-machine": m.id || m.name },
          el("div", { class: "hire-machine-identity" }, el("strong", {}, m.name), m.owner_name ? el("span", { class: "hire-faint" }, m.owner_name) : null),
          el("div", { class: "hire-machine-scope" }, scope ? [
            scope.read ? el("span", { class: "chip" }, "Read and message") : null,
            starts ? el("span", { class: "chip" }, starts) : null,
            scope.start && scope.args ? el("span", { class: "chip" }, "Custom launch arguments") : null,
            !scope.all_folders && scope.start ? el("span", { class: "hire-folders" }, (scope.folders || []).map(f => el("code", {}, f))) : null,
          ] : given(m) ? [el("span", { class: "chip" }, "Legacy access"),
            legacy?.lets && legacy.folders?.length ? el("span", { class: "hire-folders" }, "Starts: ", legacy.folders.map(f => el("code", {}, f === "/" ? "Any folder" : f))) : null]
            : el("span", { class: "hire-faint" }, m.revoked ? "Revoked" : "No access"),
          startOff ? el("a", { class: "link", href: href(a.name, "tools") }, "Start is off in Tools") : null,
          pending.map(req => el("div", { class: "hire-machine-pending" }, el("span", { class: "hire-faint" }, "Awaiting owner approval"), reviewLink(req, m.can_manage)))),
          el("div", { class: "hire-machine-actions" }, m.can_request ? action(given(m) ? "Change" : "Request", m, requestMachine, given(m) ? "Change access on" : "Request access on") : null,
            m.can_revoke && (given(m) || pending.length) ? action("Revoke", m, revokeMachine, "Revoke access on") : null));
      }));
      if (restore) {
        const id = target.closest("[data-machine]")?.dataset.machine;
        const replacement = [...rows.querySelectorAll("button, a")].find(c => c.closest("[data-machine]").dataset.machine === id &&
          (c.dataset.action ? c.dataset.action === target.dataset.action : c.href === target.href)) || search;
        if (inDialog) opener = replacement;
        else replacement.focus({ preventScroll: true });
      }
      if (!matches.length && source.length) rows.append(el("p", { class: "hire-none" }, "No matching machines."));
    }
    const legacyRemove = el("div", { class: "hire-row", hidden: "" },
      el("span", { class: "hire-faint" }, "Legacy access can include machines not listed here."),
      el("button", { type: "button", class: "btn outline sm", "aria-haspopup": "dialog", onclick: () => {
        const hire = a;
        const error = el("div", { class: "notice error", role: "alert", hidden: "" });
        const remove = el("button", { type: "button", class: "btn destructive", onclick: async () => {
          if (await change(remove, error, () => api("PUT", guardedPath(hire), { machines: [] }))) {
            if (remove.isConnected && $("dialog").open) $("dialog").close();
            refreshMachines(hire, true);
          }
        } }, "Remove legacy access");
        openDialog("Remove All Legacy Access?", "", note("Remove this hire’s legacy machine access, including on future machines. Owner-approved grants are not removed here."),
          error, el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), remove));
      } }, "Remove legacy access"));
    const node = card("Machines", { side: count, tip: "The machine owner approves exact scope. Access here never overrides the machine’s own sharing rules or enables tools that are off." },
      searchRow, el("div", { class: "hire-machine-notice" }, notice, retry), rows, pager, legacyRemove);
    node.update = (hire, got, legacy) => {
      a = hire;
      const key = keyOf([got?.machines, got?.error, got?.unavailable, legacy?.list, a.machines, a.can_edit, a.tools.includes("start_agent")]);
      if (key === last) return;
      last = key;
      const older = new Map((legacy?.list || []).map(m => [m.name, m]));
      source = (got?.machines || (got?.unavailable ? [...older.values()].map(m => ({ name: m.name, owner_name: m.added_by, legacy_given: m.given })) : []))
        .map(m => ({ ...m, legacy: older.get(m.name) })).sort((x, y) => x.name.localeCompare(y.name));
      notice.textContent = got?.unavailable ? "Machine permission changes are not available on this server yet." : got?.error ? "Couldn’t load machine access: " + got.error
        : !got?.machines ? "Loading machine access…" : !source.length ? "No machines in the organization yet." : "";
      notice.parentElement.hidden = !notice.textContent;
      retry.hidden = !got?.error || got.unavailable;
      searchRow.hidden = !source.length;
      legacyRemove.hidden = !got?.machines || !a.can_edit || !a.machines?.length;
      render();
    };
    return node;
  }

  hireHooks.reviewMachineAccess = async id => {
    const screen = $("machine-access-review"), body = $("machine-access-body");
    document.title = "Review Machine Access · context-drop";
    solo("machine-access-review");
    const status = el("p", { class: "note", role: "status" }, "Loading request…");
    body.replaceChildren(status);
    const consoleLink = el("a", { class: "btn outline", href: dashboard(org) + "#hires" }, "Back to hires");
    if (!me.user) {
      status.textContent = "Sign in as the machine owner to review this request.";
      body.append(consoleLink);
      return;
    }
    const showRequest = request => {
      const canDecide = request.status === "pending" && request.can_confirm === true;
      const words = { pending: canDecide ? "Review the exact scope before approving." : "Only the authenticated machine owner can decide this request.",
        approved: "Access approved.", denied: "Request denied. No access changed.", expired: "This request expired. No access changed." };
      const error = el("div", { class: "notice error", role: "alert", hidden: "" });
      const decide = async approve => {
        approveButton.disabled = denyButton.disabled = true;
        error.hidden = true;
        try {
          showRequest(await api("POST", requestPath(id, "/confirm"), { approve }));
          screen.querySelector("h1").focus();
        } catch (e) {
          // Read back before retrying. A lost response can be a successful decision.
          try { showRequest(await api("GET", requestPath(id))); }
          catch { body.replaceChildren(el("p", { role: "alert" }, "Couldn’t verify the request. Reload this page to check its status."), consoleLink); return; }
          const warning = body.querySelector("[role=alert]");
          if (warning) said(warning, e.message);
        }
      };
      const approveButton = el("button", { type: "button", class: "btn primary", onclick: () => decide(true) }, "Approve access");
      const denyButton = el("button", { type: "button", class: "btn outline", onclick: () => decide(false) }, "Deny request");
      body.replaceChildren(el("p", { class: "note", role: "status" }, words[request.status] || "This request is no longer available."),
        card("Requested Scope", {}, row("Organization", me.orgs.find(o => o.id === org)?.name || org), row("Hire", request.hire),
          row("Machine", request.machine_name), ...scopeDetails(request.scope),
          request.status === "pending" && request.expires_at ? row("Expires", dayTime(request.expires_at)) : null),
        ...(canDecide ? [error] : []), el("div", { class: "actions" }, consoleLink, canDecide ? [denyButton, approveButton] : null));
    };
    try { showRequest(await api("GET", requestPath(id))); }
    catch (e) {
      if (e.status === 401) return signedOut();
      status.textContent = e.status === 404 || e.status === 403 ? "This request is unavailable, or you don’t have access to it." : "Couldn’t load this request: " + e.message;
      body.append(consoleLink);
    }
  };

  hireHooks.redraw = () => { if (list && onPage()) draw(); };

  function repoCard(a, connection, catalog) {
    const title = connection.title || connection.name;
    const heading = title + " Repositories";
    const saved = a.repos || [];
    if (!catalog.connected && !catalog.key) return card(heading, {},
      row("Saved scope", saved.includes("*") ? "Every Repository" : saved.join(", ")),
      el("p", { class: "hire-none" }, title + " is disconnected in organization Connections."));
    if (catalog.error) return card(heading, {}, el("div", { class: "notice error hire-note", role: "alert" }, catalog.error));
    if (!catalog.repos) return card(heading, {}, el("p", { class: "hire-none", role: "status" }, "Loading repositories…"));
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
    return card(heading, { form: () => !foot.save.disabled && !foot.nodes[1].hidden && change(foot.save, foot.error,
      () => api("PUT", guardedPath(a), { repos: grant() })) },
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
        if (listRequest || before !== list) load();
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
    // Messaging policy stays CLI-only (--people), independent of machine and tool grants.
    const connection = (state.integrations || []).find(i => i.repos_endpoint);
    const cards = [machinesCard(a)];
    if (connection && (connection.connected || a.repos?.length)) {
      const catalog = repositories(connection);
      cards.push(part(a, "repos", [a.agent, connection.name, catalog.key, catalog.repos, catalog.error, catalog.app, a.repos, a.tools, a.sandbox, a.can_edit],
        () => repoCard(a, connection, catalog)));
    }
    return cards;
  }

  function toolCards(a) {
    const integrations = connections();
    const connection = integrations.find(i => i.repos_endpoint);
    const tools = list.tools;
    const extTools = list.extension_tools || [];
    const extByName = new Map(extTools.map(et => [et.name, et]));
    const reposReady = Boolean(connection?.connected && a.repos?.length);
    const available = t => {
      const et = extByName.get(t);
      if (et?.connected === false || (et?.requires_repos && !reposReady)) return false;
      return a.sandbox || !list.sandbox_tools.includes(t);
    };
    if (!toolEdits.has(a.agent)) toolEdits.set(a.agent, { next: new Map(), labels: new Map() });
    const changes = toolEdits.get(a.agent);
    const toolCard = part(a, "tools", [a.agent, a.sandbox, a.can_edit, reposReady, tools, extTools, list.sandbox_tools, integrations.map(i => [i.name, i.title, i.connected, i.server])], () => {
      const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
      // An extension's tools go under its connection's title, in the order the Connections page lists them.
      const titles = new Map(integrations.map((i) => [i.name, i.title]));
      const place = (et) => { const at = [...titles.keys()].indexOf(et.extension); return at < 0 ? 1e9 : at; };
      const toolLabel = name => name.replaceAll("_", " ").replace(/\b\w/g, c => c.toUpperCase());
      const extGroups = new Map();
      for (const et of [...extTools].sort((a, b) => place(a) - place(b))) {
        const g = et.extension || "";
        if (!extGroups.has(g)) extGroups.set(g, {});
        extGroups.get(g)[et.name] = et.label || toolLabel(et.name);
      }
      if (connection && !extGroups.has(connection.name)) extGroups.set(connection.name, {});
      const extensionGroups = [...extGroups].map(([name, words]) => [titles.get(name) || name || "Extensions", words,
        integrations.find(i => i.name === name)]);
      // An MCP server lists many tools. The ones that change something wait under Advanced, where it says
      // which those are.
      const servers = new Set((state.integrations || []).filter(i => i.server).map(i => i.name.replace(/^mcp:/, ""))
        .filter(name => extTools.some(et => et.extension === name && et.safe)));
      const serverWrite = et => servers.has(et.extension) && et.name.startsWith(et.extension.replaceAll("-", "_") + "_") && !et.safe;
      const known = new Set([...TOOLS, ...extensionGroups].flatMap(([, words]) => Object.keys(words)));
      // Keep newer server tools editable even when this console doesn't know them yet.
      const baseGroups = [...TOOLS, ["Additional Tools", Object.fromEntries(tools.filter(t => !known.has(t)).map(t => [t, toolLabel(t)]))]];
      const buttons = new Map();
      const disclosures = [];
      const makeCard = (heading, groups, empty, tip) => {
        const names = groups.flatMap(([, words]) => Object.keys(words)).filter(t => tools.includes(t));
        const count = el("span", { class: "hire-count", role: "status" });
        const rows = groups.flatMap(([title, words, integration]) => {
          const has = Object.entries(words).filter(([t]) => tools.includes(t));
          const repoLinks = integration?.repos_endpoint ? [
            integration.connected ? el("a", { class: "link", href: href(a.name, "permissions") }, "Repository scope") : el("span", { class: "hire-faint" }, "Not connected"),
            el("a", { class: "link", href: "#connections/" + encodeURIComponent(integration.name) }, "Organization connection"),
          ] : [];
          if (!has.length && !repoLinks.length) return [];
          const chips = el("div", { class: "hire-tools" }, repoLinks, repoLinks.length && has.length ? el("span", { class: "hire-tools-break" }) : null);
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
            if (et?.default_denied && (et.requires_repos || serverWrite(et))) advanced.push(t);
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
        });
        return { names, count, node: card(heading, { tip, side: names.length ? count : null }, ...rows,
          rows.length ? null : el("p", { class: "hire-none" }, empty)) };
      };
      const base = makeCard("Base Tools", baseGroups, "No base tools available.", "Tools built into Context Drop. Turning on a tool does not grant machine access.");
      const extensions = makeCard("Extension Tools", extensionGroups, "No extension tools available.", "An extension tool also needs its organization connection and any required scope.");
      const grid = el("div", { class: "hire-stack" }, base.node, extensions.node, error);
      grid.update = denied => {
        const pending = new Map([...(changes.saving || []), ...changes.next]);
        for (const [t, press] of buttons) {
          const pressed = available(t) && (pending.get(t) ?? !denied.includes(t));
          press.setAttribute("aria-pressed", String(pressed));
          press.setAttribute("aria-busy", String(pending.has(t)));
        }
        for (const { toggle, advanced } of disclosures) {
          for (const t of advanced) {
            const press = buttons.get(t);
            const hide = toggle.getAttribute("aria-expanded") === "false" && denied.includes(t) && !pending.has(t);
            if (hide && press === document.activeElement) toggle.focus();
            press.hidden = hide;
          }
        }
        for (const { names, count } of [base, extensions]) {
          const text = (names.some(t => pending.has(t)) ? "Saving… · " : "") + names.filter(t => buttons.get(t)?.getAttribute("aria-pressed") === "true").length + " of " + names.length;
          if (count.textContent !== text) count.textContent = text;
        }
        if (changes.error) said(error, changes.error);
        else error.hidden = true;
      };
      return grid;
    });
    toolCard.update(a.denied);
    return [toolCard];
  }

  // ———— A new agent ————

  // Keys typed here stay with this hire unless an owner opts into sharing them.
  function newAgent() {
    if (!list?.can_make) return;
    const name = el("input", { class: "input", placeholder: "ops", maxlength: "41", autocomplete: "off", autocapitalize: "none", spellcheck: "false", required: "", "aria-label": "Name" });
    slug(name);
    const open = () => newAgentForm(name);
    // Open immediately and let the person start naming the hire. Don't offer a
    // default model until we know which saved credentials they can use.
    const options = el("div");
    const waiting = el("div", { class: "form" }, el("label", { class: "field left" }, el("span", {}, "Name"), name), options,
      el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel")));
    openDialog("New Hire", NEW_HIRE_TIP, waiting);
    name.focus();
    async function optionsFor(force = false) {
      const read = loadCredentials(force);
      options.replaceChildren(read ? el("span", { role: "status", class: "muted" }, "Loading credentials…") : null);
      for (let pending = read; pending; pending = credsRequest) await pending;
      if (!waiting.isConnected || !$("dialog").open || !list?.can_make) return;
      if (creds) return open();
      options.replaceChildren(el("p", { class: "notice error", role: "alert" }, "Couldn’t load credentials: " + (credsError?.message || "try again")),
        el("button", { type: "button", class: "btn outline sm", onclick: () => optionsFor(true) }, "Reload Credentials"));
    }
    optionsFor(true);
  }

  const NEW_HIRE_TIP = "New hires have no machine access. Request specific access from Permissions after creating the hire.";
  function newAgentForm(name) {
    const field = (label, input) => el("div", { class: "field left" }, el("span", {}, label), input);
    const makeFields = () => {
      const saved = creds?.can_org && savedModel();
      const start = saved ? { provider: saved.kind, base: saved.base_url } : {};
      const first = !saved && list.server_model ? "The Server's Model" : plans().length && !saved ? "Choose a provider" : "";
      return modelFields({ start, first, wrap: field });
    };
    const sandbox = el("div", { class: "muted", role: "status" });
    const sender = tick("Each sender uses their own subscription", false);
    const senderField = el("label", { class: "hire-check" }, sender, "Each sender uses their own subscription · Console only");
    const modelFieldsBox = el("div", { class: "form" });
    let fields = makeFields();
    const shareLabel = "Save Model Key for the Organization";
    const keep = tick(shareLabel, false);
    const keepField = el("label", { class: "hire-check", hidden: "" }, keep, shareLabel);
    let shareScope = "", busy = false;
    const told = el("textarea", { class: "input style-input", rows: "4", maxlength: String(list.max_prompt), placeholder: "What it does and how. It can be given later.", "aria-label": "Prompt" });
    const error = el("div", { class: "notice error hire-note", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary" }, "Make Agent");
    const refreshCredentials = () => { loadCredentials(true); typed(); };
    const typed = () => {
      if (!list) { go.disabled = true; return; }
      senderField.hidden = !list.sender_plans || !plans().length;
      const bySender = !senderField.hidden && sender.checked;
      const body = bySender ? { sender_plan: true } : fields.body();
      const sub = !!provider(body.provider).sub;
      const scope = creds?.can_org && !bySender && !!body.key && !body.base_url ? body.provider : "";
      if (scope !== shareScope) keep.checked = false;
      shareScope = scope;
      keepField.hidden = !scope;
      const share = !!scope && keep.checked;
      // Fixed subscriptions and inline model keys make personal hires. The shared
      // sandbox must not turn either into an org hire unless the owner shares the model key.
      const personal = sub || (!!body.key && !share);
      const saved = personal ? null : orgSandbox();
      const missing = !saved && !list.server_sandbox;
      if (credsRequest) sandbox.replaceChildren("Loading credentials…");
      else if (!creds) sandbox.replaceChildren(credentialWait(refreshCredentials));
      else if (saved) sandbox.textContent = "E2B Account: " + (saved.label || "Organization’s Saved E2B Key");
      else if (!missing) sandbox.textContent = "E2B Account: The Server’s E2B Account";
      else if (personal && creds.can_org && orgSandbox()) sandbox.textContent = "Personal hires can’t use the organization’s saved sandbox. Choose a shared model credential or use a server with an E2B account.";
      else sandbox.replaceChildren(creds.can_org ? "No organization sandbox credential is saved. Add one in " : "An organization owner can set up a sandbox in ",
        sandboxLink(() => $("dialog").close()), ".");
      go.textContent = busy ? "Making Hire…" : sub && body.plan_at ? "Make Hire · Use " + payerName(body) + " Subscription" : "Make Agent";
      go.disabled = busy || !list.can_make || !creds || !!credsRequest || missing ||
        (!bySender && (fields.needsPlan() || (sub && (!fields.payerConfirmed() || !!fields.unsigned()))));
      return { body, share, saved, bySender };
    };
    const watch = () => {
      fields.key.placeholder = "Your key for this model";
      fields.onchange(() => { error.hidden = true; typed(); });
    };
    const rebuild = () => {
      fields = makeFields();
      modelFieldsBox.replaceChildren(...fields.nodes);
      modelFieldsBox.hidden = sender.checked;
      keep.checked = false;
      error.hidden = true;
      watch();
      typed();
    };
    sender.addEventListener("change", rebuild);
    keep.addEventListener("change", typed);
    modelFieldsBox.append(...fields.nodes);
    watch();
    typed();
    const form = el("form", { class: "form", onsubmit: async (e) => {
      e.preventDefault();
      const selection = typed();
      if (go.disabled) return;
      const { body, share, saved, bySender } = selection;
      body.name = name.value.trim();
      const chosen = !bySender && fields.chosen();
      if (!bySender && !chosen && !savedModel() && !list.server_model) return said(error, "This server has no model of its own for hires: choose one and give its key");
      if (chosen && !body.model && !provider(chosen).router) return said(error, "Choose a model or enter its ID");
      if (chosen && !body.key && !body.plan_at && !body.key_saved) return said(error, "Enter an API key or select a saved credential");
      if (saved) body.e2b_saved = true;
      if (told.value.trim()) body.prompt = told.value;
      const target = inOrg("agents"), credentials = credsPath();
      const open = () => form.isConnected && $("dialog").open && target === inOrg("agents");
      error.hidden = true;
      busy = true;
      typed();
      try {
        if (share) {
          await api("PUT", credentials, { org: true, key: body.key, provider: body.provider });
          if (!open()) return;
          delete body.key;
          body.key_saved = true;
        }
        await api("POST", target, body);
      } catch (err) {
        if (open()) {
          // A credential can be revoked or replaced between opening the form and submitting it.
          await loadCredentials(true);
          said(error, err.message);
        }
        return;
      } finally {
        busy = false;
        if (open()) typed();
      }
      if (!open()) return;
      $("dialog").close();
      // Its page opens once the list has it.
      await load();
      if (target === inOrg("agents")) location.hash = href(body.name);
    } },
      field("Name", name),
      senderField,
      modelFieldsBox,
      field("Sandbox", sandbox),
      keepField,
      field("Prompt", told),
      error,
      el("div", { class: "actions hire-payer-actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
    refreshNewHire = () => {
      if (!form.isConnected || !$("dialog").open || !onPage()) { refreshNewHire = null; return; }
      if (!list) { typed(); return; }
      if (sender.checked && (!list.sender_plans || !plans().length)) {
        sender.checked = false;
        rebuild();
      } else {
        if (creds) fields.refresh();
        typed();
      }
    };
    openDialog("New Hire", NEW_HIRE_TIP, form);
    name.focus();
  }

  // ———— Credentials ————

  const sandboxFor = (i) => i.kind === "e2b";
  const credentialName = (i) => i.label || (i.subscription ? subName(i) : sandboxFor(i) ? "E2B" : keyName(i.kind));
  const credentialPath = (i, scope, suffix = "") => credsPath("/" + scope + "/" + encodeURIComponent(slotOf(i)) + suffix);
  const credentialVersion = (i) => i.at || "0001-01-01T00:00:00Z";
  const credentialField = (label, input) => el("label", { class: "field left" }, el("span", {}, label), input);
  const credentialLabel = (value = "") => el("input", { class: "input", "aria-label": "Name", value, maxlength: "80", autocomplete: "off", required: "" });

  function credentialForm(title, description, fields, action, save, focus) {
    const error = el("div", { class: "notice error", role: "alert", hidden: "" });
    const go = el("button", { type: "submit", class: "btn primary" }, action);
    const form = el("form", { class: "form", onsubmit: (event) => {
      event.preventDefault();
      if (go.disabled) return;
      working(go, async () => {
        error.hidden = true;
        go.textContent = "Working…";
        try {
          const done = await save(() => form.isConnected && $("dialog").open);
          if (done === false) return;
          if (form.isConnected && $("dialog").open) $("dialog").close();
          await load();
        } catch (err) {
          said(error, err.message);
        } finally {
          go.textContent = action;
        }
      });
    } }, description ? el("p", { class: "page-sub" }, description) : null, ...fields, error,
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), go));
    openDialog(title, "", form);
    focus.focus();
  }

  const modelIDs = (input) => input.value.split(/[\s,]+/).filter(Boolean);
  function renameCredential(i, scope) {
    const name = credentialLabel(credentialName(i));
    const custom = scope === "org" && i.kind === "custom";
    const models = text("Model IDs", "Optional · comma-separated");
    models.value = (i.model_ids || []).join(", ");
    credentialForm(custom ? "Edit Endpoint Details" : scope === "mine" ? "Rename Subscription" : "Edit Credential", "This does not change what existing hires use.",
      [credentialField("Name", name), custom ? credentialField("Model IDs", models) : null], custom ? "Save Details" : "Save Name",
      () => api("PATCH", credentialPath(i, scope), { label: name.value.trim(), at: credentialVersion(i), ...(custom ? { model_ids: modelIDs(models) } : {}) }), name);
  }

  // The endpoint stays fixed on rotation; E2B rotation can move the computers.
  function saveKey(was, category) {
    const sandbox = category === "sandbox";
    const custom = category === "custom";
    const available = was ? [was.kind] : sandbox ? ["e2b"] : custom ? ["custom"] : shownProviders(true).filter(p => !p.custom).map(p => p.id);
    if (!available.length) return;
    const titleOf = (kind) => kind === "e2b" ? "E2B" : kind === "custom" ? "OpenAI-Compatible Endpoint" : keyName(kind);
    const who = el("select", { "aria-label": "Provider" }, available.map(kind => el("option", { value: kind }, titleOf(kind))));
    if (available.includes("openai")) who.value = "openai";
    const identity = available.length === 1 ? el("input", { class: "input", "aria-label": "Provider", value: titleOf(available[0]), readonly: "" }) : picker(who);
    const name = credentialLabel();
    const endpoint = el("input", { class: "input", type: "url", "aria-label": "Endpoint", placeholder: "https://…/v1", autocomplete: "off" });
    endpoint.value = was?.base_url || "";
    endpoint.readOnly = !!was;
    const base = credentialField("Endpoint", endpoint);
    const key = text("API Key", "Enter an API key", true);
    const reveal = el("button", { type: "button", class: "icon-btn", "aria-label": "Show Secret", onclick: () => {
      if (key.type === "password") {
        key.type = "text";
        reveal.setAttribute("aria-label", "Hide Secret");
        reveal.replaceChildren(icon("eye-off"));
      } else hideSecret();
    } }, icon("eye"));
    function hideSecret() {
      key.type = "password";
      reveal.setAttribute("aria-label", "Show Secret");
      reveal.replaceChildren(icon("eye"));
    }
    const models = text("Model IDs", "Optional · comma-separated");
    name.placeholder = custom ? "e.g. Team router" : "e.g. Team account";
    key.required = true;
    key.id = "hire-credential-secret";
    key.maxLength = 4096;
    const update = () => {
      base.hidden = !custom && who.value !== "dari";
      endpoint.required = custom;
      endpoint.placeholder = custom ? "https://…/v1" : "Default Dari router";
      key.placeholder = ({ openai: "sk-…", anthropic: "sk-ant-…", e2b: "e2b_…" })[who.value] || "Enter an API key";
    };
    who.addEventListener("change", () => { endpoint.value = key.value = ""; hideSecret(); update(); });
    update();
    const description = was ? (sandbox ? "A key for a different E2B account deletes the existing computers and their data. A key for the same account keeps them." :
      "Hires using this credential keep their models and use the new key on their next message.") : "This key is shared with the organization’s hires. It is encrypted and won’t be shown again.";
    const impact = was && namesOf(was) ? el("p", { class: "page-sub" }, "Used by " + namesOf(was) + ".") : null;
    const acknowledge = was && sandbox && namesOf(was) ? tick("I understand the computer impact", false) : null;
    if (acknowledge) acknowledge.required = true;
    credentialForm(was ? "Replace Key · " + credentialName(was) : sandbox ? "Add Sandbox" : custom ? "Add Endpoint" : "Add API Key",
      description, [impact, !custom ? credentialField(sandbox ? "Sandbox" : "Provider", identity) : null,
        !was ? credentialField("Name", name) : null, base,
        custom && !was ? credentialField("Model IDs", models) : null,
        el("div", { class: "field left" }, el("label", { for: "hire-credential-secret" }, "API Key"),
          el("div", { class: "hire-credential-secret" }, key, reveal)),
        acknowledge ? el("label", { class: "hire-check" }, acknowledge, "I understand the computer impact") : null], was ? "Replace Key" : "Save Key", () => {
        hideSecret();
        const value = key.value.trim();
        if (!value) throw new Error("Enter an API key");
        return api("PUT", credsPath(), { org: true,
          ...(was ? { id: slotOf(was), at: credentialVersion(was) } : { add: true, label: name.value.trim() }),
          ...(!was && custom ? { model_ids: modelIDs(models) } : {}),
          ...(sandbox ? { e2b_key: value } : { provider: who.value, key: value, base_url: endpoint.value.trim() }) });
      }, was ? key : name);
    $("dialog").addEventListener("close", () => { key.value = ""; hideSecret(); }, { once: true });
  }

  const namesOf = (i) => {
    const names = i.used_by || [];
    return names.length > 1 ? names.slice(0, -1).join(", ") + " and " + names[names.length - 1] : names[0] || "";
  };
  function onIt(i) {
    const many = (i.used_by || []).length > 1;
    const kept = i.subscription ? " This removes the sign-in from Context Drop, not from " + subName(i) + ". To revoke it there, sign out with the provider." : "";
    if (!namesOf(i)) return "No hire uses it." + kept;
    const computers = sandboxFor(i) ? " Removing this key deletes the affected computers and their data." : "";
    return namesOf(i) + (many ? " use it and stop" : " uses it and stops") + " until given another." + computers + kept;
  }

  // signInParts are what a sign-in under way shows: its code, the way to its provider, what it waits for, and
  // what went wrong with it. restart starts it over once it has ended.
  function signInParts(start, restart) {
    return {
      code: copyRow(start.code, "Your Code"),
      state: el("span", { class: "status hire-sub-state" }, el("span", { class: "dot" }), "Waiting for You to Approve"),
      wrong: el("div", { class: "notice error", role: "alert", hidden: "" }),
      again: el("button", { type: "button", class: "btn outline", hidden: "", onclick: restart }, "Start Again"),
      open: (kind) => el("a", { class: "btn " + kind, href: start.url, target: "_blank", rel: "noopener" }, "Open " + start.name, icon("out")),
    };
  }
  function signIn(kind, item, initialName) {
    const label = credentialLabel(initialName);
    const action = item ? "Sign In Again" : "Continue to Sign In";
    const words = item ? "Signing in again replaces this account’s sign-in. Hires with consent tied to the previous sign-in require confirmation again." :
      "Your sign-in is private and encrypted. Connecting does not authorize a hire to use it. Do not paste a provider token here.";
    credentialForm(item ? "Reconnect · " + credentialName(item) : "Add " + kind.name + " Account", words,
      item ? [] : [credentialField("Account Name", label)], action, async (stillOpen) => {
        const path = credsPath("/subscriptions/" + encodeURIComponent(kind.id));
        const start = await api("POST", path,
          item ? { slot: slotOf(item) } : { add: true, label: label.value.trim() });
        if (!stillOpen() || path !== credsPath("/subscriptions/" + encodeURIComponent(kind.id))) return false;
        const parts = signInParts(start, () => signIn(kind, item, label.value));
        openDialog("Sign In to " + start.name, "",
          el("div", { class: "form hire-signin" }, parts.code, parts.wrong,
            el("div", { class: "actions" }, parts.state, parts.again, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Cancel"), parts.open("primary"))));
        asking(kind.id, start, parts, () => { $("dialog").close(); return load(); });
        return false;
      }, item ? $("dialog") : label);
  }
  // A pending dialog polls only the account, attempt and organization it started with.
  async function asking(kind, start, { state, wrong, again }, done) {
    const path = credsPath("/subscriptions/" + encodeURIComponent(kind) + "/finish");
    const shown = () => state.isConnected && !state.closest("dialog:not([open])") &&
      path === credsPath("/subscriptions/" + encodeURIComponent(kind) + "/finish");
    let wait = start.interval;
    while (true) {
      await new Promise(ready => setTimeout(ready, Math.max(wait, 1) * 1000));
      if (!shown()) return;
      try {
        const res = await api("POST", path, { attempt: start.attempt });
        if (!shown()) return;
        wrong.hidden = true;
        if (res.status === "connected") return done();
        wait = res.retry_after || wait;
      } catch (e) {
        if (!shown()) return;
        said(wrong, e.message);
        if (e.status !== 502 || Date.now() >= Date.parse(start.expires)) {
          state.hidden = true;
          again.hidden = false;
          return;
        }
      }
    }
  }
  // planSignIn is the sign-in to a plan inside a form that chooses a model, in place of that plan's models: a
  // button that starts it, and then its code and the way to its provider, as the dialog on Credentials shows
  // them. show names the plan it is for, or none. signed runs once it is signed in to, before the page is loaded
  // with what the plan serves and again after.
  function planSignIn(signed) {
    const node = el("div", { class: "hire-signin hire-plan-signin", hidden: "" });
    let on = "";
    const idle = (p) => {
      const error = el("div", { class: "notice error", role: "alert", hidden: "" });
      const go = el("button", { type: "button", class: "btn outline", onclick: () => working(go, () => begin(p, error)) },
        (savedPlan(p.id) || {}).reconnect ? "Sign In to " + p.name + " Again" : "Connect " + p.name);
      node.replaceChildren(go, error);
    };
    async function begin(p, error) {
      let start;
      try {
        start = await api("POST", credsPath("/subscriptions/" + encodeURIComponent(p.kind || p.id)),
          p.kind ? { slot: p.id } : {});
      } catch (e) {
        return said(error, e.message);
      }
      if (on !== p.id) return;
      const parts = signInParts(start, () => idle(p));
      node.replaceChildren(parts.code, parts.wrong, el("div", { class: "actions" }, parts.state, parts.again, parts.open("outline")));
      asking(p.kind || p.id, start, parts, async () => {
        signed(p.id, false);
        await loadDrawn();
        // A plan that still serves nothing is asked for again, from its button.
        on = "";
        signed(p.id, true);
      });
    }
    return {
      node,
      show(p) {
        node.hidden = !p;
        if ((p ? p.id : "") === on) return;
        on = p ? p.id : "";
        if (p) idle(p);
        else node.replaceChildren();
      },
    };
  }

  const credentialTips = {
    "My Subscriptions": "These are your personal subscriptions. Connect a plan, then choose it explicitly when creating a hire.",
    "Legacy Keys": "These are your personal keys from an earlier version. You can remove them here.",
    "Model API Keys": "These API keys are saved for the organization’s hires.",
    "Sandboxes": "These keys provide E2B computers for the organization’s hires. Other sandbox providers are not supported.",
    "Custom Endpoints": "Use a deployment-approved HTTPS endpoint that serves OpenAI Chat Completions.",
  };

  // Keep help in the layout until a click lands, so the next button doesn't
  // move on pointerdown. WebKit may not send a click for a tap on plain text.
  let credentialTip;
  function hideCredentialHelp() {
    if (credentialTip) credentialTip.hidden = true;
    credentialTip = null;
  }
  document.addEventListener("pointerdown", e => {
    if (credentialTip && !e.target.closest("button, a, .tip")) hideCredentialHelp();
  });
  document.addEventListener("click", hideCredentialHelp, true);
  document.addEventListener("keydown", e => {
    if (e.key === "Escape" || e.key === "Tab") hideCredentialHelp();
  });

  function credentialSkeleton(count) {
    return el("div", { class: "hire-card" }, Array.from({ length: count }, () =>
      el("div", { class: "hire-credential-line" }, el("div", { class: "hire-credential-identity" }, bone(144), bone(192, 10)))));
  }

  function credentialSection(title, action, panel, count) {
    const info = help(title, credentialTips[title]);
    const button = info.querySelector("button"), tip = info.querySelector(".tip");
    tip.hidden = true;
    tip.addEventListener("touchend", e => {
      e.preventDefault(); // Don't synthesize a click on whatever moves into the tip's place.
      hideCredentialHelp();
    });
    // Escape dismisses the pinned tip without moving keyboard focus. A later
    // hover is temporary even if this button still has focus.
    let hoverOnly;
    const showTip = (fromHover = false) => {
      if (fromHover && credentialTip === tip) return;
      hideCredentialHelp();
      hoverOnly = fromHover;
      credentialTip = tip;
      tip.hidden = false;
    };
    button.addEventListener("pointerenter", e => { if (e.pointerType === "mouse") showTip(true); });
    button.addEventListener("pointerleave", e => {
      if (e.pointerType === "mouse" && credentialTip === tip && hoverOnly) hideCredentialHelp();
    });
    button.addEventListener("click", () => { button.focus(); showTip(); });
    button.addEventListener("focus", () => { if (button.matches(":focus-visible")) showTip(); });
    return el("section", { class: "hire-credentials", "aria-label": title },
      el("header", { class: "hire-card-head" }, el("div", { class: "heading" }, el("h2", {}, title),
        count === undefined ? null : el("span", { class: "hire-count", "aria-label": count + (count === 1 ? " credential" : " credentials") }, count), info), action),
      tip, panel);
  }

  // Read once per account and sign-in while Credentials is open, not on every
  // org poll. Account inventory changes retire old entries, as does leaving the page.
  const credentialLimits = new Map();
  const usageKey = i => keyOf([me.user?.id, credentialPath(i, "mine", "/usage"), credentialVersion(i)]);
  const minutesPerDay = 24 * 60;
  function windowLabel(minutes) {
    if (minutes === 7 * minutesPerDay) return "Weekly";
    if (minutes === 30 * minutesPerDay) return "Monthly";
    if (minutes % minutesPerDay === 0) return minutes / minutesPerDay + " Day";
    return minutes % 60 === 0 ? minutes / 60 + " Hour" : minutes + " Minute";
  }
  function resetLabel(value) {
    const date = new Date(value);
    if (!value || !Number.isFinite(date.getTime())) return "";
    const now = new Date();
    const when = date.toDateString() === now.toDateString()
      ? date.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" })
      : date - now < 7 * minutesPerDay * 60_000
        ? date.toLocaleString(undefined, { weekday: "short", hour: "numeric" })
        : date.toLocaleDateString(undefined, { month: "short", day: "numeric" });
    return "Resets " + when;
  }
  function usageMeters(windows) {
    return el("dl", { class: "hire-usage" }, windows.map(({ minutes, utilization, resets_at }) => {
      const label = windowLabel(minutes);
      const percent = Math.max(0, Math.min(100, Math.round(utilization * 100)));
      const fill = el("span");
      fill.style.width = Math.max(percent, 1) + "%";
      return el("div", { class: percent === 100 ? "reached" : "" },
        el("dt", {}, label),
        el("dd", { class: "hire-usage-bar" }, el("span", { role: "meter", "aria-label": label + " Usage",
          "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": percent }, fill)),
        el("dd", { class: "hire-usage-number" }, percent === 100 ? "Limit Reached" : percent + "%"),
        el("dd", { class: "hire-usage-reset" }, resetLabel(resets_at)));
    }));
  }
  function credentialUsage(i) {
    const detail = el("div", { class: "hire-account-usage", "aria-live": "polite" });
    const key = usageKey(i);
    function read() {
      if (!credentialLimits.has(key)) credentialLimits.set(key, api("POST", credentialPath(i, "mine", "/usage"))
        .then(value => Array.isArray(value?.windows) ? value : { unavailable: true }, () => ({ unavailable: true })));
      const request = credentialLimits.get(key);
      detail.textContent = "Reading provider usage…";
      request.then(({ windows, unavailable }) => {
        if (!onCreds() || !detail.isConnected || credentialLimits.get(key) !== request) return;
        if (unavailable) detail.replaceChildren("Could not read usage. ", el("button", {
          type: "button", class: "text-btn", onclick: () => { credentialLimits.delete(key); read(); },
        }, "Retry"));
        else detail.replaceChildren(windows.length ? usageMeters(windows) : "The provider did not report any usage windows.");
      });
    }
    read();
    return detail;
  }

  const subscriptionDisplay = {
    openai_codex: { name: "Codex", vendor: "OpenAI", icon: "openai" },
    xai_grok: { name: "Grok", vendor: "xAI", icon: "key" },
    opencode_go: { name: "OpenCode Go", vendor: "OpenCode", icon: "opencode" },
  };
  function subscriptionList(accounts, remove, more, add) {
    const kinds = new Map(subKinds().map(k => [k.id, k]));
    const eligible = new Set(accounts.filter(i => !i.reconnect && kinds.get(i.kind)?.usage).map(usageKey));
    for (const key of credentialLimits.keys()) if (!eligible.has(key)) credentialLimits.delete(key);
    const ids = new Set([...kinds.keys(), ...accounts.map(i => i.kind)]);
    if (!ids.size) return el("p", { class: "hire-card hire-credential-empty" }, "Private sign-in is unavailable on this deployment.");
    return el("div", { class: "hire-card hire-subscriptions" }, [...ids].map(id => {
      const kind = kinds.get(id);
      const rows = accounts.filter(i => i.kind === id);
      const { name, vendor, icon: mark } = subscriptionDisplay[id] || { name: kind?.name || subName(rows[0]), icon: "key" };
      return el("div", { class: "hire-subscription-provider" },
        el("div", { class: "hire-subscription-head" }, icon(mark),
          el("div", { class: "hire-credential-identity" }, el("h3", {}, name),
            el("p", {}, !kind ? "Sign-in unavailable" : !rows.length ? "Not connected" : vendor || "Connected")),
          kind ? add("Add", () => signIn(kind, null, nextAccountName(rows)), "Add " + name + " Account") : null),
        rows.length ? el("ul", {}, rows.map(i => {
          const label = credentialName(i);
          const disconnect = "Disconnect " + name + " · " + label;
          return el("li", { class: "hire-subscription-account", "aria-label": label },
            el("div", { class: "hire-subscription-name" }, el("h4", { title: label }, label),
              more(i, [{ icon: "pencil", label: "Rename", run: () => renameCredential(i, "mine") },
                ...(kind ? [{ icon: "refresh", label: "Sign In Again", run: () => signIn(kind, i) }] : [])]),
              el("button", { class: "icon-btn hire-disconnect", type: "button", title: disconnect, "aria-label": disconnect,
                onclick: () => remove(i, "mine") }, icon("trash"))),
            i.account ? el("p", { class: "hire-account-meta" }, i.account) : null,
            i.reconnect ? el("p", { class: "hire-account-usage" }, "Sign-in ended. Sign in again to resume using this account.")
              : eligible.has(usageKey(i)) ? credentialUsage(i)
              : el("p", { class: "hire-account-usage" }, "Usage is not available for this provider."));
        })) : null);
    }));
  }
  function nextAccountName(rows) {
    const names = new Set(rows.map(i => credentialName(i).toLowerCase()));
    if (!names.size) return "Personal";
    let n = names.size + 1;
    while (names.has("account " + n)) n++;
    return "Account " + n;
  }
  function credentialKeyLine(i, menu) {
    const prefix = sandboxFor(i) ? "E2B" : keyName(i.kind);
    const metadata = [prefix, " · API Key", i.last_four ? " · Ends in " + i.last_four : null,
      i.fingerprint ? [" · Fingerprint ", el("code", {}, i.fingerprint)] : null,
      i.base_url ? [" · ", el("code", {}, i.base_url)] : null,
      i.model_ids?.length ? " · " + i.model_ids.join(", ") : null,
      i.unchecked ? " · Provider Could Not Verify" : null,
      namesOf(i) ? " · Used by " + namesOf(i) : null].flat();
    return el("li", { class: "hire-credential-line" },
      el("div", { class: "hire-credential-identity" }, el("p", { title: credentialName(i) }, credentialName(i)),
        el("p", { class: "hire-credential-meta", title: metadata.map(x => x instanceof Node ? x.textContent : x).join("") }, metadata)), menu);
  }

  function drawCreds() {
    const box = $("hire-saved"), key = keyOf([me.user?.id, org, creds]);
    if (box.dataset.key === key) return;
    box.dataset.key = key;
    const remove = (i, scope) => {
      const label = i.subscription ? "Disconnect" : "Delete Key";
      const path = credentialPath(i, scope);
      const qs = (path.includes("?") ? "&" : "?") + "at=" + encodeURIComponent(credentialVersion(i));
      return confirmDo(label + " · " + credentialName(i) + "?", onIt(i), label, "destructive", () => api("DELETE", path + qs), load);
    };
    const more = (i, actions) => {
      const label = "Actions for " + credentialName(i);
      return el("button", { type: "button", class: "icon-btn", title: label, "aria-label": label, "aria-haspopup": "menu", "aria-expanded": "false",
        onclick: (e) => itemMenu(e.currentTarget, "", actions, label) }, icon("more"));
    };
    const add = (label, run, accessibleName) => el("button", { type: "button", class: "btn outline sm", onclick: run,
      ...(accessibleName ? { "aria-label": accessibleName } : {}) }, icon("plus"), label);
    const sections = [];
    if (creds.mine) sections.push(credentialSection("My Subscriptions", null,
      subscriptionList(creds.mine.filter(i => i.subscription), remove, more, add)));
    else credentialLimits.clear();
    const legacy = (creds.mine || []).filter(i => !i.subscription);
    const keyPanel = (items, actions) => items.length
      ? el("ul", { class: "hire-card hire-credential-keys" }, items.map(i => credentialKeyLine(i, actions(i))))
      : el("p", { class: "hire-card hire-credential-empty" }, "No credentials yet.");
    if (legacy.length) sections.push(credentialSection("Legacy Keys", null, keyPanel(legacy, i =>
      more(i, [{ icon: "trash", label: "Delete", run: () => remove(i, "mine") }])), legacy.length));

    const canWrite = creds.can_org && creds.can_validate !== false;
    const keys = creds.org || [];
    const group = (title, category, items, action) => credentialSection(title, action, keyPanel(items, i =>
      creds.can_org ? more(i, [
        { icon: "pencil", label: "Edit", run: () => renameCredential(i, "org") },
        ...(canWrite && i.can_replace !== false && (category !== "custom" || creds.custom_endpoints) ? [{ icon: "refresh", label: "Replace", run: () => saveKey(i, category) }] : []),
        null, { icon: "trash", label: "Delete", run: () => remove(i, "org") },
      ]) : null), items.length);
    const models = keys.filter(i => !sandboxFor(i) && i.kind !== "custom");
    const sandboxes = keys.filter(sandboxFor);
    const endpoints = keys.filter(i => i.kind === "custom");
    sections.push(group("Model API Keys", "model", models, canWrite && shownProviders(true).some(p => !p.custom) ? add("Add API Key", () => saveKey(null, "model")) : null));
    sections.push(group("Sandboxes", "sandbox", sandboxes, canWrite && !sandboxes.length ? add("Add Sandbox", () => saveKey(null, "sandbox")) : null));
    if (creds.custom_endpoints || endpoints.length) sections.push(group("Custom Endpoints", "custom", endpoints,
      canWrite && creds.custom_endpoints ? add("Add Endpoint", () => saveKey(null, "custom")) : null));

    hideCredentialHelp();
    const shared = (me.orgs || []).find(o => o.id === org)?.name || org || "the organization";
    box.replaceChildren(...[el("header", { class: "page-head" }, el("div", {}, el("h1", {}, "Credentials"), el("p", { class: "page-sub" },
      (creds.mine ? "Only you can authorize a hire to use your subscriptions. " : "") + (creds.mine ? "Other credentials are shared with " : "Shared with ") + shared + "."))),
      !creds.can_org ? el("p", { class: "page-sub" }, "Only organization owners can change shared credentials.") : null,
      creds.can_org && !canWrite ? el("p", { class: "page-sub" }, "Adding and replacing keys requires a hires worker.") : null, ...sections].filter(Boolean));
  }

  $("hire-new").addEventListener("click", newAgent);

  // Start the roster alongside the full console state on a direct Hires link.
  // Both reads authorize the selected org; nothing is drawn before state succeeds.
  let preloaded = false, asked = false;
  hireHooks.preload = () => {
    if (onPage()) {
      preloaded = true;
      loadList();
    }
  };
  function readPage(usePreload = false) {
    // Detail headers may need subscription model names; fetch them without blocking the page.
    if (needsCredentials() || (onPage() && at()[0])) loadCredentials();
    if (!usePreload) loadList();
    draw();
  }
  hireHooks.render = () => {
    show("nav-hires", !!state.keeps_agents);
    show("nav-credentials", !!state.keeps_agents && (creds ? !!creds.mine || creds.can_org : !!me.user));
    if (!state.keeps_agents || (asked && !onPage() && !onCreds())) return;
    asked = true;
    readPage(preloaded);
    preloaded = false;
  };
  hireHooks.reset = () => {
    list = creds = listError = credsError = listRequest = credsRequest = refreshNewHire = null;
    credentialLimits.clear();
    $("hire-saved").replaceChildren();
    delete $("hire-saved").dataset.key;
    $("hire-detail").replaceChildren();
    tabSizes.disconnect();
    $("hire-rows").replaceChildren();
    delete $("hire-rows").dataset.key;
    places.clear();
    asked = preloaded = false;
    parts.clear();
    toolEdits.clear();
    machineAccess.clear();
  };
  addEventListener("hashchange", () => {
    if (!onCreds()) {
      credentialLimits.clear();
      delete $("hire-saved").dataset.key;
    }
    if (state && (onPage() || onCreds())) readPage();
  });
})();
