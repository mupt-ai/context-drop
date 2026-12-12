// All live calls use the cdrop session on this origin. The workspace is
// captured once per client so a delayed save cannot follow an org switch.
export function client(org, send = fetch) {
  return async (path, body, method = body === undefined ? "GET" : "POST") => {
    const url = new URL("/api/" + path, location.origin);
    if (org) url.searchParams.set("org", org);
    const res = await send(url, {
      method,
      credentials: "same-origin",
      redirect: "error",
      headers: { "X-Context-Drop": "web", "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (res.status === 204) return null;
    const data = await res.json().catch(() => undefined);
    if (!res.ok || data === undefined)
      throw Error(
        data?.error?.message ||
          "Could not load this workspace. Check your connection or sign in again.",
      );
    return data;
  };
}

export function inviteURL(href, origin) {
  const url = new URL(href, origin);
  if (
    !url.username &&
    !url.password &&
    ((url.origin === origin && url.pathname === "/discord/link") ||
      (url.origin === "https://discord.com" &&
        url.pathname === "/oauth2/authorize"))
  )
    return url.href;
  throw Error("The server returned an unexpected installation address.");
}

export function agentSettings(
  catalog,
  name,
  prompt,
  personal,
  mode = "chat",
  machine = "",
) {
  if (!catalog.can_make || (!personal && !catalog.can_make_orgs) || catalog.off)
    throw Error("Your account cannot create this kind of agent here.");
  if (!catalog.tools?.includes("message_discord"))
    throw Error("Enable the Discord extension on your server first.");
  if (!catalog.server_model || !catalog.server_sandbox)
    throw Error(
      "A hosted model and computer are required for this setup. An owner can configure them through Context Drop.",
    );
  const allow = ["message_discord"];
  if (mode === "coordinate") {
    if (
      !machine ||
      ["*", "mine"].includes(machine) ||
      machine.startsWith("agent-")
    )
      throw Error("Select one connected computer.");
    allow.push("list_machines", "list_agents", "message_agent");
  } else if (mode === "hosted") {
    allow.push("bash", "read", "write", "edit");
  } else if (mode !== "chat") throw Error("Choose how the agent will work.");
  if (allow.some((t) => !catalog.tools.includes(t)))
    throw Error("This server lacks tools for that mode.");
  return {
    ...(mode === "coordinate" ? { machines: [machine] } : {}),
    name: name.trim(),
    prompt: prompt.trim(),
    personal,
    people: personal ? "owner" : "org",
    front: false,
    channels: [],
    allow,
    deny: catalog.tools.filter((t) => !allow.includes(t)),
  };
}

// cdrop can return a default scope even when none of an agent's tools
// work with local sessions. Describe the effective access on both pages.
const localTools = new Set([
  "list_machines",
  "list_agents",
  "ask_agent",
  "message_agent",
  "read_agent",
  "start_agent",
  "stop_agent",
  "peek_pane",
  "send_keys",
  "list_sessions",
  "agent_messages",
]);
export function sessionScope(agent) {
  if (!agent.tools?.some((t) => localTools.has(t))) return null;
  const names = agent.machines || [];
  if (names.includes("*")) return "All computers, including future ones";
  if (names.includes("mine")) return "Computers belonging to the agent’s owner";
  return names.join(", ") || "No computers selected";
}

export function discordIdentity(agent) {
  const source = agent.sources?.find((s) => s.kind === "discord");
  if (source?.apps?.length) return "dedicated";
  if (source?.ready) return "unbound";
  if (agent.personal) return "personal";
  return "shared";
}

export function machineLabel(m, starts) {
  if (!m.given) return "Outside reach";
  if (!starts) return "Start tool off";
  if (!m.lets) return "Needs local permission";
  if (!m.online) return "Offline";
  if (!m.folders) return "Folders unknown";
  if (!m.folders.length) return "No folders allowed";
  return m.folders.map((f) => (f === "/" ? "Any folder" : f)).join(" · ");
}

// Reuse one policy explanation on the map and in the mention preview.
// The extension alone authorizes delivery.
export function assignment(view, catalog, grant) {
  const agent = catalog.agents?.find((a) => a.agent === grant.agent);
  return { agent, issue: assignmentIssue(view, catalog, grant, agent) };
}

function assignmentIssue(view, catalog, grant, a) {
  if (!a || (grant.bot === "front" && !a.front))
    return "Assignment changed. Ask an owner to review it.";
  if (discordPosting(catalog, a) === "disconnected")
    return "Discord disconnected";
  if (!a.tools?.includes("message_discord")) return "Discord Post is off";
  const bound = view.bots?.find((b) => b.agent === a.agent);
  if ((bound && bound.app !== grant.app) || (grant.app !== view.app && !bound))
    return "Bot assignment changed. Review access.";
  if (a.channels?.some((ch) => ch === "*" || ch === "all"))
    return "Choose explicit channels in Context Drop first";
  if (bound?.personal)
    return bound.linked
      ? "Only the verified owner may use this bot"
      : "Discord account link required";
  if (!bound) {
    switch (discordIdentity(a)) {
      case "unbound":
        return a.can_edit
          ? "Bind the dedicated Discord bot first"
          : "Ask the agent’s owner to bind the dedicated Discord bot.";
      case "personal":
        return "This personal agent needs its own bot and a verified owner.";
      case "dedicated":
        return "Bot assignment changed. Review access.";
    }
  }
  if (a.people !== "org") return "This agent only accepts its owner";
  return "";
}

// A saved assignment must be reproducible from the current server policy.
// Never substitute another bot, channel or person from the pickers.
export function mentionExample(view, server, grant) {
  const app = grant.app;
  const channel = grant.channels?.[0];
  const user = grant.users?.[0];
  if (
    !app ||
    (app !== view.app &&
      !view.bots?.some((b) => b.app === app && b.agent === grant.agent)) ||
    !channel ||
    !server.channels?.includes(channel) ||
    !user ||
    !server.users?.includes(user)
  )
    return null;
  return { app, channel, user };
}

export function previewMention(view, catalog, guild, channel, user, app) {
  const server = view.servers?.find((g) => g.id === guild);
  if (!server?.channels?.includes(channel) || !server.users?.includes(user))
    return { text: "Outside the server policy", target: "server" };
  const grant = server.grants?.find(
    (g) => g.app === app && g.channels.includes(channel),
  );
  if (!grant) return { text: "No assigned agent", target: "server" };
  const target = grant.bot;
  if (!grant.users.includes(user))
    return { text: "This person cannot prompt that agent", target };
  const { agent, issue } = assignment(view, catalog, grant);
  return { text: issue || "Assigned to " + agent.name, target };
}

// The machine chooser is a snapshot. A tool-only edit must omit the
// machine field, preserving dynamic scopes and any offline machines the
// server did not return. Empty lists can restore server defaults.
export function scopeChanges(
  agent,
  machines,
  selected,
  managed,
  { initial = [], pin = false } = {},
) {
  if (machines.some((m) => !m || m === "*" || m === "mine"))
    throw Error("Choose specific computers.");
  const allow = selected.filter(
    (t) => managed.includes(t) && !agent.tools?.includes(t),
  );
  const deny = managed.filter(
    (t) => agent.tools?.includes(t) && !selected.includes(t),
  );
  // Pinning is distinct from editing the checkboxes. Clearing the list
  // with tools still active would leave the previous scope in effect.
  if (!machines.length) {
    if (pin)
      throw Error(
        "Select at least one computer for a fixed list or uncheck the limit.",
      );
    if (
      initial.length &&
      agent.tools?.some((t) => localTools.has(t) && !managed.includes(t))
    )
      throw Error(
        "Other session tools remain enabled in Context Drop. Choose a computer or turn off those tools there.",
      );
    // If no computers were listed, it is still safe to remove tools.
    if (allow.length || (initial.length && selected.length))
      throw Error("Choose a computer or turn off all session tools.");
  }
  const changes = { allow, deny };
  const changed =
    pin ||
    machines.length !== initial.length ||
    machines.some((m) => !initial.includes(m));
  if (changed && machines.length && (selected.length || sessionScope(agent)))
    changes.machines = machines;
  if (!allow.length && !deny.length && !changes.machines)
    throw Error(
      "Choose a session tool or change the computer selection first.",
    );
  return changes;
}

export function visibleSessions(state, machine) {
  return (state.agents || []).filter(
    (s) =>
      (s.machine || s.id?.split("/")[0]) === machine &&
      (!s.role || s.role === "main") &&
      s.status !== "offline",
  );
}

// Explicit targets avoid silently editing the first server or its outer policy.
export function grantLinks(view, agent, dedicated) {
  const binding = view.bots?.find((b) => b.agent === agent.agent);
  if (
    dedicated !== !!binding ||
    (!binding &&
      (agent.personal ||
        agent.people !== "org" ||
        discordIdentity(agent) !== "shared"))
  )
    return [];
  const target = binding?.app || "agent:" + agent.agent;
  return (view.servers || []).flatMap((s) => {
    const base = "#access/" + s.id + "/";
    const server = s.name + " · " + s.id;
    const direct = { name: server, href: base + encodeURIComponent(target) };
    const assigned = (key) =>
      s.grants?.some(
        (g) => g.bot === key && g.agent === agent.agent && g.app === view.app,
      );
    if (binding || !agent.front || !assigned("front")) return [direct];

    // A single server can use the org default in one channel and an
    // explicit assignment to the same agent in a different channel.
    const front = { name: server + " · Org default", href: base + "front" };
    return assigned(target)
      ? [front, { ...direct, name: server + " · Named assignment" }]
      : [front];
  });
}

// The browser leaves escapes in location.hash. Split before decoding and
// preserve the complete provider key even when a copied URL uses raw slashes.
export function routeParts(hash) {
  const [page, id, ...target] = (hash.slice(1) || "home").split("/");
  return { page, id, bot: target.join("/") };
}

// An explicit stale agent link must never open another agent's editable form.
export function selectedAgent(agents, id) {
  if (!id) return agents[0];
  const name = decodeURIComponent(id);
  return agents.find((a) => a.name === name);
}

export function nativeAgent(org, agent) {
  const base = "/?org=" + encodeURIComponent(org) + "#persistent";
  return agent
    ? base + "/" + encodeURIComponent(agent.name) + "/permissions"
    : base;
}

export function discordPosting(catalog, agent) {
  const name = "message_discord";
  const source = agent.sources?.find((s) => s.kind === "discord");
  const tool = catalog.extension_tools?.find((t) => t.name === name);
  if (source?.connected === false || tool?.connected === false)
    return "disconnected";
  if (agent.tools?.includes(name)) return "enabled";
  if (catalog.tools?.includes(name) && agent.denied?.includes(name))
    return "disabled";
  return "unavailable";
}

export function messagePolicy(machine, agent, userID) {
  if (!machine?.accept) return "Message policy unavailable";
  if (machine.accept === "mine" && agent.personal && !agent.can_edit)
    return "Only the computer owner’s machines and personal agents can send work";
  if (blockedComputer(machine, agent.personal, userID))
    return "This computer blocks messages and questions from this agent";
  if (agent.people === "owner") {
    if (!agent.can_edit || !machine.added_by_id || !userID)
      return "Only computers added by the agent’s owner can send a reply";
    if (machine.added_by_id !== userID)
      return "Work can be sent, but this computer cannot reply to an owner-only agent. Choose a team agent for collaboration.";
  }
  return "";
}

export function blockedComputer(machine, personal, userID) {
  if (machine?.accept === "none") return true;
  return (
    machine?.accept === "mine" &&
    (!personal || !userID || machine.added_by_id !== userID)
  );
}
