// A disposable, offline client. Never used as a fallback for a failed API call.
// It answers with the fields the server does, which tests/server.test.js holds it to.
const core = [
  "list_agents",
  "list_people",
  "list_machines",
  "read_agent",
  "message_agent",
  "ask_agent",
  "start_agent",
  "stop_agent",
  "peek_pane",
  "send_keys",
  "list_sessions",
  "agent_messages",
  "message_app",
  "list_mods",
  "call_mod",
  "bash",
  "read",
  "write",
  "edit",
];
const coordinator = [
  "list_agents",
  "list_machines",
  "read_agent",
  "message_agent",
  "ask_agent",
  "start_agent",
  "message_discord",
];
const at = "2026-12-01T09:00:00Z";

export function sample() {
  const tools = [...core, "message_discord"];
  const computer = (name, person) => ({
    name,
    online: true,
    joined_at: at,
    agents: 1,
    added_by: person,
    added_by_id: person.toLowerCase(),
    accept: "org",
    removable: true,
  });
  const machines = [computer("edit-pc", "Maya"), computer("studio-mac", "Ben")];
  // Where each computer lets a hire start sessions.
  const starts = { "edit-pc": ["/studio/Production/Cuts"] };
  const people = ["14401", "14402"];
  // Left out settings are the server's defaults for a new hire.
  const make = ({
    name,
    people: who = "owner",
    machines: given = [],
    allow = [],
    deny = ["message_discord"],
    prompt = "",
  }) => {
    const denied = deny.filter((t) => !allow.includes(t)).sort();
    return {
      name,
      agent: "agent-" + name + "/pi-sample",
      running: true,
      creator_edits: false,
      private_history: true,
      member_console: false,
      owner: "Ben",
      by: "Ben",
      at,
      people: who,
      machines: given,
      channels: [],
      tools: tools.filter((t) => t !== "message_app" && !denied.includes(t)),
      denied,
      prompt,
      front: false,
      sandbox: true,
      waiting: 0,
      can_edit: true,
      can_remove: true,
      can_message: true,
      sources: [
        {
          kind: "discord",
          title: "Discord",
          apps: [],
          ready: false,
          connected: true,
        },
      ],
    };
  };
  const agents = [
    ["editor", "edit-pc"],
    ["builder", "studio-mac"],
  ].map(([name, pc]) =>
    make({
      name,
      people: "org",
      machines: [pc],
      deny: tools.filter((t) => !coordinator.includes(t)),
      prompt:
        "Help the team find previews. Check the destination before sharing a file.",
    }),
  );
  const catalog = {
    off: false,
    server_model: true,
    server_sandbox: true,
    can_make: true,
    max_prompt: 20000,
    agents,
    tools,
    extension_tools: [
      {
        extension: "discord",
        name: "message_discord",
        label: "Post",
        default_denied: true,
        connected: true,
      },
    ],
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
    requests: [{ name: "Sam", id: "14403", at }],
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
        if (!agent?.tools.includes("message_discord") || agent.people !== "org")
          throw Error(
            "Turn on Discord Post and let the workspace message this hire first.",
          );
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
            machine: "edit-pc",
            kind: "claude",
            name: "Check the latest cut",
            cwd: starts["edit-pc"][0],
            status: "idle",
            role: "main",
          },
          {
            id: "studio-mac/cx-example",
            machine: "studio-mac",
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
        requests: [{ name: "Alex", id: "12234", at }],
      });
      return {};
    }
    if (path.startsWith("discord/servers/"))
      return places.filter((p) =>
        path.endsWith("?threads=1") ? p.type === 11 : p.type === 0,
      );

    if (path === "agents") {
      if (!/^[a-z0-9][a-z0-9-]{0,40}$/.test(body.name))
        throw Error("Name it with lowercase letters, digits and dashes.");
      if (agents.some((a) => a.name === body.name))
        throw Error("Choose a different name.");
      const a = make(body);
      agents.push(a);
      return structuredClone(a);
    }
    const a = agents.find(
      (x) => x.name === decodeURIComponent(path.split("/")[1]),
    );
    if (a && path.endsWith("/machines"))
      return machines.map(({ name, added_by, online }) => ({
        name,
        added_by,
        online,
        given: a.machines.includes(name) || a.machines.includes("*"),
        lets: name in starts,
        folders: starts[name] || null,
      }));
    if (a && method === "PUT") {
      if (body.prompt != null) a.prompt = body.prompt;
      if (body.machines) a.machines = body.machines;
      if (body.people) a.people = body.people;
      const { allow = [], deny = [] } = body;
      const had = [...a.tools, ...allow].filter((t) => !deny.includes(t));
      a.tools = tools.filter((t) => had.includes(t));
      a.denied = tools
        .filter(
          (t) =>
            deny.includes(t) || (a.denied.includes(t) && !allow.includes(t)),
        )
        .sort();
      return structuredClone(a);
    }

    throw Error("This action needs a connected workspace.");
  };
}
