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

// A hire hears only its owner unless it is told otherwise, so who may message
// it is always sent: "org" for anyone in the workspace, or "owner".
export function hireSettings(
  catalog,
  name,
  prompt,
  people,
  mode = "chat",
  machine = "",
) {
  if (!catalog.can_make || catalog.off)
    throw Error("Your account can’t make a hire here.");
  if (!["org", "owner"].includes(people))
    throw Error("Choose who can message this hire.");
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
  } else if (mode !== "chat") throw Error("Choose how the hire will work.");
  if (allow.some((t) => !catalog.tools.includes(t)))
    throw Error("This server lacks tools for that mode.");
  return {
    ...(mode === "coordinate" ? { machines: [machine] } : {}),
    name: name.trim(),
    prompt: prompt.trim(),
    people,
    front: false,
    channels: [],
    allow,
    deny: catalog.tools.filter((t) => !allow.includes(t)),
  };
}

// A hire can be given computers without a tool that reaches them.
// Describe the effective access on both pages.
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
  if (names.includes("mine")) return "Computers belonging to the hire’s owner";
  return names.join(", ") || "No computers selected";
}

export function discordIdentity(agent) {
  const source = agent.sources?.find((s) => s.kind === "discord");
  if (source?.apps?.length) return "dedicated";
  if (source?.ready) return "unbound";
  return "shared";
}

// Who a hire takes messages from, in a few words.
export function audience(a) {
  if (a.sender_plan) return "Console only · each sender pays";
  if (a.people === "org") return "Hears anyone in the workspace";
  return "Hears only " + (a.owner || "its owner");
}

// Why the server would turn away what other people say to a hire, or "".
export function closedReason(a) {
  if (a.sender_plan)
    return "Each sender pays for this hire with their own plan, so it only answers in the Context Drop console.";
  if (a.people !== "org")
    return (
      "This hire takes messages only from " + (a.owner || "its owner") + "."
    );
  return "";
}

// Whether a hire is offered for the bot everyone shares. The native access
// editor leaves out the same ones, also one that acts with its owner's access.
export const shareable = (a) => !closedReason(a) && !a.delegate_creator;

// Whether opening it to the workspace is all that is missing, and this
// person may do that.
export const canOpen = (a) =>
  a.can_edit === true &&
  a.people !== "org" &&
  shareable({ ...a, people: "org" });

// Whether someone in Discord could get an answer once an owner assigns it.
export const answersDiscord = (a) =>
  a.tools?.includes("message_discord") === true &&
  (discordIdentity(a) === "dedicated" ||
    (discordIdentity(a) === "shared" && shareable(a)));

// What to say about the shared bot on a hire this person can't open to it.
export function sharedBotNote(a) {
  if (a.sender_plan) return [closedReason(a), "Use another hire for Discord."];
  // Opening one of these to the workspace would not get it offered.
  if (a.delegate_creator)
    return [
      "This hire uses its owner’s access to computers, so it isn’t offered for the shared bot. Use another hire for Discord.",
    ];
  if (closedReason(a))
    return [
      closedReason(a),
      "Ask whoever can edit this hire to let the workspace message it, or the server operator for a dedicated application.",
    ];
  return ["Uses the workspace’s shared bot."];
}

// Whether the workspace has a Discord server. Members can see this, but not
// the servers themselves.
export const discordConnected = (catalog) =>
  catalog.extension_tools?.some(
    (t) => t.name === "message_discord" && t.connected,
  ) === true;

// Only a hire the workspace's owners control can answer as its default.
const isDefault = (a) => a.front === true && !a.creator_edits;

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
  if (!a || (grant.bot === "front" && !isDefault(a)))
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
          : "Ask whoever can edit this hire to bind the dedicated Discord bot.";
      case "dedicated":
        return "Bot assignment changed. Review access.";
    }
  }
  return closedReason(a);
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
  if (!grant) return { text: "No assigned hire", target: "server" };
  const target = grant.bot;
  if (!grant.users.includes(user))
    return { text: "This person cannot prompt that hire", target };
  const { agent, issue } = assignment(view, catalog, grant);
  return { text: issue || "Assigned to " + agent.name, target };
}

// The machine chooser is a snapshot. A tool-only edit must omit the
// machine field, preserving dynamic scopes and any offline machines the
// server did not return.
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
  // A first session tool would otherwise put a scope nobody chose to use.
  if (allow.length && !machines.length)
    throw Error("Choose a computer before turning on a session tool.");
  const changes = { allow, deny };
  // Pinning is distinct from editing the checkboxes.
  const changed =
    pin ||
    machines.length !== initial.length ||
    machines.some((m) => !initial.includes(m));
  if (changed && (selected.length || sessionScope(agent)))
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
    (!binding && (!shareable(agent) || discordIdentity(agent) !== "shared"))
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
    if (binding || !isDefault(agent) || !assigned("front")) return [direct];

    // A single server can use the org default in one channel and an
    // explicit assignment to the same hire in a different channel.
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

// An explicit stale link must never open another hire's editable form.
export function selectedHire(hires, id) {
  if (!id) return hires[0];
  const name = decodeURIComponent(id);
  return hires.find((a) => a.name === name);
}

export function nativeHire(org, hire) {
  const base = "/?org=" + encodeURIComponent(org) + "#hires";
  return hire
    ? base + "/" + encodeURIComponent(hire.name) + "/permissions"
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

// Whether the person looking is a hire's owner. The server names the owner
// without their ID, but lets nobody else edit a hire its creator controls, or
// message one that hears only its owner.
const isMine = (hire) =>
  hire.creator_edits
    ? hire.can_edit === true
    : hire.people === "owner" && !hire.member_console && !!hire.can_message;

// What stands between a hire and the sessions on a computer, or "".
export function messagePolicy(machine, hire, userID) {
  if (!machine?.accept) return "Message policy unavailable";
  if (machine.accept === "mine" && hire.delegate_creator && !isMine(hire))
    return "Only its owner’s computers and hires that act for them can send work";
  if (blockedComputer(machine, hire, userID))
    return machine.accept === "mine"
      ? "This computer only takes work from its owner’s computers. Its owner can accept the whole workspace in cdrop setup."
      : "This computer blocks messages and questions";
  if (hire.people === "owner") {
    if (!isMine(hire) || !machine.added_by_id || !userID)
      return "Only computers added by the hire’s owner can send a reply";
    if (machine.added_by_id !== userID)
      return "Work can be sent, but this computer cannot reply to a hire that hears only its owner. Let anyone in the workspace message it to collaborate.";
  }
  return "";
}

// A new hire has an identity of its own, which no computer counts as its
// owner's. Only one from before hires had permissions acts as its creator.
export function blockedComputer(machine, hire, userID) {
  if (machine?.accept === "none") return true;
  return (
    machine?.accept === "mine" &&
    !(
      hire?.delegate_creator &&
      isMine(hire) &&
      userID &&
      machine.added_by_id === userID
    )
  );
}
