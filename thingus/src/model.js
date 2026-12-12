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

export function agentSettings(catalog, name, prompt, personal) {
  if (!catalog.can_make || (!personal && !catalog.can_make_orgs) || catalog.off)
    throw Error("Your account cannot create this kind of agent here.");
  if (!catalog.tools?.includes("message_discord"))
    throw Error("Enable the Discord extension on your server first.");
  if (!catalog.server_model || !catalog.server_sandbox)
    throw Error(
      "A hosted model and computer are required for this setup. An owner can configure them through Context Drop.",
    );
  return {
    name: name.trim(),
    prompt: prompt.trim(),
    personal,
    people: personal ? "owner" : "org",
    front: false,
    channels: [],
    allow: ["message_discord"],
    deny: catalog.tools.filter((t) => t !== "message_discord"),
  };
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

// A read-only explanation of grants. Only the extension can authorize delivery.
export function explain(view, catalog, guild, channel, user, bot) {
  const s = view.servers?.find((g) => g.id === guild);
  if (!s?.channels?.includes(channel) || !s.users?.includes(user))
    return "Outside the server policy";
  const p = s.grants?.find(
    (g) => g.app === bot && g.channels.includes(channel),
  );
  if (!p) return "No assigned agent";
  if (!p.users.includes(user)) return "This person cannot prompt that agent";
  const a = catalog.agents?.find((a) => a.agent === p.agent);
  if (!a || (p.bot === "front" && !a.front))
    return "Assignment changed. Ask an owner to review it.";
  if (!a.tools?.includes("message_discord")) return "Discord Post is off";
  const bound = view.bots?.find((b) => b.agent === a.agent);
  if ((bound && bound.app !== bot) || (bot !== view.app && !bound))
    return "Bot assignment changed. Review access.";
  if (bound?.personal)
    return bound.linked
      ? "Only the verified owner may use this bot"
      : "Discord account link required";
  if (a.people !== "org") return "This agent only accepts its owner";
  if (a.channels?.includes("*"))
    return "Choose explicit channels in Context Drop first";
  return "Assigned to " + a.name;
}

// Never submit an empty machine list. Empty has server-defined defaults,
// which may include computers that weren't selected.
export function scopeChanges(agent, machines, selected, managed) {
  if (machines.some((m) => !m || m === "*" || m === "mine"))
    throw Error("Choose specific computers.");
  const allow = selected.filter(
    (t) => managed.includes(t) && !agent.tools?.includes(t),
  );
  const deny = managed.filter(
    (t) => agent.tools?.includes(t) && !selected.includes(t),
  );
  if (!machines.length && selected.length)
    throw Error("Choose a computer or turn off the session tools.");
  const changes = { allow, deny };
  if (
    machines.length &&
    (selected.length ||
      (!agent.machines?.includes("*") && !agent.machines?.includes("mine")))
  )
    changes.machines = machines;
  if (!allow.length && !deny.length && !changes.machines)
    throw Error(
      "Choose a computer and at least one session tool. Manage other tools in Context Drop.",
    );
  return changes;
}
