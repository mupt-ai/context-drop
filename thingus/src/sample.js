// A disposable, offline client. Never used as a fallback for a failed API call.
export function sample() {
  const tools = [
    "message_discord",
    "read",
    "write",
    "bash",
    "edit",
    "list_machines",
    "list_agents",
    "ask_agent",
    "message_agent",
    "start_agent",
    "read_agent",
  ];
  const machines = [
    {
      name: "edit-pc",
      online: true,
      added_by: "Maya",
      added_by_id: "maya",
      accept: "org",
      lets: true,
      folders: ["/studio/Production/Cuts"],
    },
    {
      name: "studio-mac",
      online: true,
      added_by: "Ben",
      added_by_id: "ben",
      accept: "org",
      lets: false,
      folders: [],
    },
  ];
  const people = ["14401", "14402"];
  const make = (name, pc) => ({
    name,
    agent: "agent-" + name + "/pi-sample",
    running: true,
    can_edit: true,
    can_message: true,
    personal: false,
    people: "org",
    machines: [pc],
    tools: tools.filter((t) => !["bash", "read", "write", "edit"].includes(t)),
    prompt:
      "Help the team find previews. Check the destination before sharing a file.",
  });
  const agents = [make("editor", "edit-pc"), make("builder", "studio-mac")];
  const catalog = {
    server_model: true,
    server_sandbox: true,
    can_make_orgs: true,
    can_make: true,
    agents,
    tools,
  };
  const places = [
    { id: "21", name: "edits", type: 0 },
    { id: "22", name: "builds", type: 0 },
    { id: "23", name: "production", type: 0 },
    { id: "24", name: "Intro · cut 07", type: 11 },
    { id: "25", name: "general", type: 0 },
  ];
  const grant = (a, c) => ({
    bot: "agent:" + a.agent,
    agent: a.agent,
    app: "11",
    channels: [c],
    users: people,
  });
  const server = {
    name: "Hilltop Studio",
    id: "12",
    version: "1",
    users: people,
    channels: ["21", "22"],
    grants: [grant(agents[0], "21"), grant(agents[1], "22")],
    requests: [{ name: "Sam", id: "14403" }],
  };
  let nextServer = 100;
  const view = { app: "11", servers: [server], bots: [] };
  function save(v) {
    const s = view.servers.find((g) => g.id === v.guild);
    if (!s || s.version !== v.version)
      throw Error("Settings changed. Refresh to continue.");
    const ids = (x) => (x === "none" ? [] : x.split(","));
    const channels = ids(v.channels),
      users = ids(v.users);
    const subset = (part, all) => part.every((x) => all.includes(x));
    if (v.bot === "server") {
      if (v.action === "revoke")
        view.servers.splice(view.servers.indexOf(s), 1);
      else {
        s.channels = channels;
        s.users = users;
        s.grants = s.grants.filter(
          (g) => subset(g.channels, channels) && subset(g.users, users),
        );
        s.requests = s.requests.filter((r) => !users.includes(r.id));
      }
    } else {
      const rest = s.grants.filter((p) => p.bot !== v.bot);
      if (v.action !== "revoke") {
        if (!subset(channels, s.channels) || !subset(users, s.users))
          throw Error("Choose places and people approved for this server.");
        if (rest.some((p) => p.channels.some((id) => channels.includes(id))))
          throw Error(
            "A shared bot already answers here. Remove its previous assignment first.",
          );
        const agent = agents.find((a) => "agent:" + a.agent === v.bot);
        if (!agent || !agent.tools.includes("message_discord"))
          throw Error("Enable Discord Post for this agent first.");
        rest.push({
          bot: v.bot,
          agent: agent.agent,
          app: view.app,
          channels,
          users,
        });
      }
      s.grants = rest;
    }
    s.version = String(Number(s.version) + 1);
    return {};
  }
  return async (path, body, method = "GET") => {
    if (path === "state")
      return {
        machines,
        agents: [
          {
            id: "edit-pc/cc-example",
            kind: "claude",
            name: "Check the latest cut",
            cwd: machines[0].folders[0],
            status: "idle",
            role: "main",
          },
          {
            id: "studio-mac/cx-example",
            kind: "codex",
            name: "Build the landing site",
            cwd: "~/Projects/site",
            status: "working",
            role: "main",
          },
        ],
      };
    if (path === "me")
      return {
        user: { name: "Ben", id: "ben" },
        orgs: [{ name: "Hilltop Studio", role: "owner", id: "studio" }],
      };
    if (path === "discord/access") return structuredClone(view);
    if (path === "agents" && !body) return structuredClone(catalog);
    if (path === "connections/discord/setup") return save(body.values);
    if (path === "connections/discord/connect") {
      const id = String(++nextServer);

      view.servers.push({
        name: "Production " + id,
        id,
        version: "1",
        users: [],
        channels: [],
        grants: [],
        requests: [{ name: "Alex", id: "12234" }],
      });
      return {};
    }
    if (path.startsWith("discord/servers/"))
      return places.filter((p) =>
        path.endsWith("?threads=1") ? p.type === 11 : p.type === 0,
      );

    if (path === "agents") {
      if (agents.some((a) => a.name === body.name))
        throw Error("Choose a different agent name.");
      const a = {
        ...make(body.name, "edit-pc"),
        ...body,
        tools: body.allow,
        // Only coordination starts with a named computer. Never imply a
        // local grant when exploring conversation or sandbox mode.
        machines: body.machines || [],
      };
      agents.push(a);
      return structuredClone(a);
    }
    const a = agents.find(
      (x) => x.name === decodeURIComponent(path.split("/")[1]),
    );
    if (a && path.endsWith("/machines"))
      return machines.map((m) => ({
        ...m,
        given:
          a.machines.includes(m.name) ||
          a.machines.includes("*") ||
          (a.machines.includes("mine") && m.added_by === "Ben"),
      }));
    if (a && method === "PUT") {
      if (body.prompt != null) a.prompt = body.prompt;
      if (body.machines) a.machines = body.machines;
      a.tools = [...new Set([...a.tools, ...(body.allow || [])])].filter(
        (t) => !body.deny?.includes(t),
      );
      return structuredClone(a);
    }

    throw Error("This action needs a connected workspace.");
  };
}
