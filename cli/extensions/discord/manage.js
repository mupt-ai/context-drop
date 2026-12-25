// Mount in the native console or another same-origin frontend.
// Only the host decides which grants a signed-in owner can make.

// Whether people outside the org can be let reach a hire. One that hears only
// its owner, uses its owner's machine permissions, or needs each sender's own
// plan can't answer for a shared bot.
const shareable = (a) =>
  a.people === "org" && !a.delegate_creator && !a.sender_plan;

function el(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props)) {
    if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else if (value !== false) node.setAttribute(key, value);
  }
  node.append(...children.flat().filter((c) => c != null));
  return node;
}
const action = (name, onclick, kind = "") =>
  el("button", { type: "button", class: kind, onclick }, name);
const help = (t) => el("p", {}, t);
const option = (value, name) => el("option", { value }, name);
const selected = (root, name) =>
  Array.from(
    root.querySelectorAll(`input[name="${name}"]:checked`),
    (box) => box.value,
  );
const contains = (set, all) => all.every((id) => set.includes(id));
const checkbox = (key, id, checked, label) =>
  el(
    "label",
    {},
    el("input", { type: "checkbox", name: key, value: id, checked }),
    label,
  );
function checklist(title, name, set, allowed, format, empty) {
  return el(
    "fieldset",
    {},
    el("legend", {}, title),
    set.size
      ? Array.from(set, (id) =>
          checkbox(name, id, allowed?.includes(id) === true, format(id)),
        )
      : help(empty),
  );
}

// Labels must identify the destination even when two servers, channels or
// forum posts have the same name. Missing choices remain removable by ID.
export const serverLabel = (server) => server.name + " · " + server.id;

// A saved request disappears from the server's pending list. Keep its
// display name through the next setup steps in this workspace tab. Only
// approved IDs and fresh requests carry forward. Never authorize by name.
export function personLabels() {
  const servers = new Map();
  return (server) => {
    const previous = servers.get(server.id);
    const names = new Map();
    for (const id of server.users || []) {
      if (previous?.has(id)) names.set(id, previous.get(id));
    }
    for (const r of server.requests || []) {
      if (r.name) names.set(r.id, r.name);
    }
    servers.set(server.id, names);
    return (id) => (names.has(id) ? names.get(id) + " · " + id : id);
  };
}

export async function loadPlaces(api, guild) {
  const path = "discord/servers/" + encodeURIComponent(guild) + "/places";
  const results = await Promise.allSettled([
    api(path),
    api(path + "?threads=1"),
  ]);
  const names = new Map();
  for (const result of results) {
    if (result.status !== "fulfilled") continue;
    for (const c of result.value || []) {
      const label = c.type === 11 ? "Thread · " + c.name : "#" + c.name;
      names.set(c.id, label + " · " + c.id);
    }
  }
  return { names, partial: results.some((r) => r.status === "rejected") };
}

export async function mountAccess(root, api, options = {}) {
  const [view, catalog] = await Promise.all([
    api("discord/access"),
    api("agents").catch(() => null),
  ]);
  const labels = options.labels || personLabels();
  const servers = view.servers || [];
  const agents = catalog?.agents || [];
  const scope = el("section", { class: "dc-manager" });
  root.replaceChildren(scope);
  if (!servers.length) {
    scope.append(help("Connect a Discord server first."));
    return;
  }
  const server = el(
    "select",
    { "aria-label": "Discord server" },
    servers.map((g) => option(g.id, serverLabel(g))),
  );
  let selection = options.bot || "server";
  if (options.server) server.value = options.server;
  const body = el("div", {});
  const feedback = el("div", { role: "status", class: "dc-response" });
  scope.append(
    el(
      "div",
      { class: "dc-row" },
      server,
      action("Refresh", () => reload()),
    ),
    feedback,
    body,
  );
  async function reload(message = "", bot = selection, guild = server.value) {
    const controls = scope.querySelectorAll("button,select,input");
    for (const control of controls) control.disabled = true;
    try {
      await mountAccess(root, api, {
        ...options,
        labels,
        server: guild,
        bot,
        message,
      });
    } catch (err) {
      feedback.textContent = err.message;
    } finally {
      for (const control of controls) control.disabled = false;
    }
  }
  let revision = 0;
  async function show(initial) {
    const current = ++revision;
    const g = servers.find((x) => x.id === server.value);
    if (!g) {
      body.replaceChildren(
        help("This server is no longer available. Choose another server."),
      );
      return;
    }
    body.replaceChildren(help("Loading channels…"));
    feedback.textContent = initial ? options.message || "" : "";
    const { names, partial } = await loadPlaces(api, g.id);
    if (current !== revision || !root.contains(scope)) return;
    const channels = g.channels || [],
      users = g.users || [],
      grants = g.grants || [],
      requests = g.requests || [];
    const person = labels(g);
    const bots = new Map([["server", "Server access"]]);
    const front = agents.find((a) => a.front && !a.creator_edits);
    const usesDedicatedBot = (a) =>
      view.bots?.some((b) => b.agent === a.agent) ||
      a.sources?.some((s) => s.kind === "discord" && s.ready);
    if (front && !usesDedicatedBot(front))
      bots.set("front", "Org default · " + front.name);
    for (const a of agents) {
      const b = view.bots?.find((b) => b.agent === a.agent);
      if (b) bots.set(b.app, a.name + " · dedicated bot");
      else if (shareable(a) && !usesDedicatedBot(a))
        bots.set("agent:" + a.agent, a.name + " · shared bot");
    }
    for (const p of grants)
      if (!bots.has(p.bot)) bots.set(p.bot, p.agent + " · existing grant");
    const target = el(
      "select",
      { "aria-label": "Access for" },
      Array.from(bots, ([k, v]) => option(k, v)),
    );
    // New hires hear only their owner. Say why one is missing from the list.
    const closed = agents.filter(
      (a) =>
        a.people !== "org" &&
        shareable({ ...a, people: "org" }) &&
        !a.front &&
        !usesDedicatedBot(a),
    );
    if (!bots.has(selection)) {
      body.replaceChildren(
        help("That agent or assignment is no longer available."),
        action("Choose another assignment", () => {
          selection = "server";
          return show(false);
        }),
      );
      return;
    }
    target.value = selection;
    const box = el("div", {});
    target.addEventListener("change", () => {
      feedback.textContent = "";
      draw();
    });
    const lines = grants.map((p) => {
      const name = agents.find((a) => a.agent === p.agent)?.name || p.agent;
      const button = action("Edit", () => {
        target.value = p.bot;
        draw();
        target.focus();
      });
      const places = p.channels.map((id) => names.get(id) || id).join(", ");
      return el(
        "div",
        { class: "dc-line" },
        el(
          "div",
          {},
          el("strong", {}, name),
          help(
            (p.app === view.app ? "Shared" : "Dedicated") +
              " · " +
              places +
              " · " +
              p.users.length +
              " allowed" +
              (p.bot === "front" && front?.agent !== p.agent
                ? " · default changed"
                : ""),
          ),
        ),
        button,
      );
    });
    body.replaceChildren(
      ...lines,
      el("label", { class: "dc-target" }, "Manage access for", target),
      ...(closed.length
        ? [
            help(
              "Not listed: " +
                closed.map((a) => a.name).join(", ") +
                ". An agent can answer here once it takes messages from anyone in the org: cdrop hire edit NAME --people org",
            ),
          ]
        : []),
      box,
    );
    function draw() {
      selection = target.value;
      options.onSelection?.(g.id, selection);
      const bot = target.value,
        base = bot === "server",
        prior = base ? g : grants.find((p) => p.bot === bot);
      const cset = new Set(base ? [...names.keys(), ...channels] : channels);
      const uset = new Set(
        base ? [...users, ...requests.map((r) => r.id)] : users,
      );
      const people = checklist(
        "Who can ask",
        "person",
        uset,
        prior?.users,
        person,
        "No approved people yet.",
      );
      if (base) {
        const manual = el("input", {
          "aria-label": "Discord user ID",
          type: "text",
          inputmode: "numeric",
          placeholder: "Discord user ID",
        });
        people.append(
          help(
            "To appear here, mention the bot in this server with “request access”. Check the account before approving. You can also paste a Discord user ID.",
          ),
          el(
            "div",
            { class: "dc-row" },
            manual,
            action("Add ID", () => {
              const id = manual.value.trim();
              if (!/^[1-9][0-9]{0,19}$/.test(id)) {
                feedback.textContent = "Enter a numeric Discord user ID.";
                return;
              }
              if (!uset.has(id)) {
                people.append(checkbox("person", id, true, id));
                uset.add(id);
              } else
                people.querySelector(`input[value="${id}"]`).checked = true;
              manual.value = "";
              feedback.textContent = "Save to apply the change.";
            }),
          ),
        );
      }
      const channelsEl = checklist(
        "Where",
        "channel",
        cset,
        prior?.channels,
        (id) => names.get(id) || id + " · unavailable",
        base
          ? "No channels available. Check the installation and refresh."
          : "Save server access first.",
      );
      const save = action(
        base ? "Save server access" : "Save agent access",
        () => submit(false),
        "dc-primary",
      );
      const remove = action(base ? "Disconnect server" : "Remove grant", () =>
        submit(true),
      );
      box.replaceChildren(
        help(
          base
            ? "Start here. Approved coding sessions can post in these channels. Choose an agent separately to answer fresh mentions."
            : "This agent can receive work from the selected users here. Its other conversations can influence the answer.",
        ),
      );
      if (!catalog)
        box.append(
          help(
            "Agents could not be loaded. Check your connection and refresh.",
          ),
        );
      const next =
        bot === "front"
          ? front
          : agents.find((a) => "agent:" + a.agent === bot);
      if (next) {
        const reason = !next.tools?.includes("message_discord")
          ? "Enable Discord posting for this agent before assigning it."
          : !shareable(next)
            ? "Choose an agent that takes messages from anyone in the org."
            : next.channels?.some((ch) => ch === "*" || ch === "all")
              ? "Give this agent explicit channels in Context Drop before assigning it."
              : "";
        if (reason) box.append(help(reason));
      }
      if (partial)
        box.append(
          help(
            "Some places could not be loaded. Existing selections are preserved.",
          ),
        );
      box.append(
        el("div", { class: "dc-columns" }, channelsEl, people),
        help(
          "Everyone who can read the channel can see replies. Grant only the access this audience can share.",
        ),
        el("div", { class: "dc-row" }, save, prior ? remove : null),
      );
      async function submit(revoke) {
        const ch = selected(box, "channel"),
          us = selected(box, "person");
        if (
          !revoke &&
          (!ch.length || !us.length) &&
          (!base || ch.length + us.length > 0)
        ) {
          feedback.textContent =
            "Choose both channels and people. Clear both lists on the server to pause it.";
          return;
        }
        const dropped = base
          ? grants.filter(
              (p) => !contains(ch, p.channels) || !contains(us, p.users),
            )
          : [];
        const warning = revoke
          ? base
            ? "Disconnect this server and remove all its grants?"
            : "Remove this grant and its reply addresses?"
          : dropped.length
            ? `This removes ${dropped.length} agent grants outside the new policy. Continue?`
            : base && !ch.length
              ? "Pause this server and clear all reply addresses?"
              : "";
        if (warning && !window.confirm(warning)) return;
        if (!revoke && bot === "front") {
          if (!front) {
            feedback.textContent = "Choose an org default before saving.";
            return;
          }
          if (
            prior &&
            prior.agent !== front.agent &&
            !window.confirm(
              "Move this grant from " +
                prior.agent +
                " to the new default, " +
                front.name +
                "?",
            )
          )
            return;
        }
        for (const control of scope.querySelectorAll("button,select,input"))
          control.disabled = true;
        feedback.textContent = "Saving…";
        try {
          await api("connections/discord/setup", {
            values: {
              guild: g.id,
              version: g.version,
              bot,
              ...(bot === "front" && !revoke
                ? { front_agent: front.agent }
                : {}),
              channels: ch.join(",") || "none",
              users: us.join(",") || "none",
              action: revoke ? "revoke" : "save",
            },
          });
          options.onSaved?.();
          await reload(
            revoke ? "Access removed." : "Access saved.",
            revoke ? "server" : bot,
            revoke && base ? "" : g.id,
          );
        } catch (err) {
          feedback.textContent = err.message;
        } finally {
          for (const control of scope.querySelectorAll("button,select,input"))
            control.disabled = false;
        }
      }
    }
    draw();
  }
  server.addEventListener("change", () => show(false));
  await show(true);
}

const standalone = globalThis.document?.getElementById("dc-standalone");
if (standalone) {
  const org = new URLSearchParams(location.search).get("org") || "";
  document.getElementById("dc-back").href =
    "/?org=" + encodeURIComponent(org) + "#connections/discord";
  const api = async (path, body) => {
    const url = new URL("/api/" + path, location.origin);
    url.searchParams.set("org", org);
    const res = await fetch(url, {
      method: body ? "POST" : "GET",
      headers: { "X-Context-Drop": "web", "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    const data = await res.json();
    if (!res.ok)
      throw Error(data.error?.message || "Discord access unavailable.");
    return data;
  };
  mountAccess(standalone, api).catch((err) => {
    standalone.textContent = err.message;
  });
}
