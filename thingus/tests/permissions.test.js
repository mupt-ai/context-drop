import { test } from "node:test";
import assert from "node:assert/strict";
import {
  agentSettings,
  discordIdentity,
  sessionScope,
  scopeChanges,
  client,
  mentionExample,
  previewMention,
  inviteURL,
  machineLabel,
  blockedComputer,
  routeParts,
  grantLinks,
  visibleSessions,
  discordPosting,
  selectedAgent,
  nativeAgent,
  messagePolicy,
} from "../src/model.js";
import { sample } from "../src/sample.js";
import { startCommands } from "../src/guide.js";

test("hosted agent starts without local tools, front status or other destinations", async () => {
  const catalog = await sample()("agents");
  catalog.tools.push("message_slack", "run_command");
  for (const personal of [true, false]) {
    const settings = agentSettings(
      catalog,
      "  studio ",
      "help the team",
      personal,
    );
    assert.equal(settings.name, "studio");
    assert.equal(settings.people, personal ? "owner" : "org");
    assert.equal(settings.front, false);
    assert.deepEqual(settings.channels, []);
    assert.deepEqual(settings.allow, ["message_discord"]);
    assert.deepEqual(settings.deny, catalog.tools.slice(1));
  }
  for (const flag of [
    "can_make",
    "can_make_orgs",
    "server_model",
    "server_sandbox",
  ])
    assert.throws(() =>
      agentSettings({ ...catalog, [flag]: false }, "studio", "", false),
    );
  assert.throws(() =>
    agentSettings({ ...catalog, tools: [] }, "studio", "", false),
  );
});

test("machine edits preserve unrelated tools and never send a wildcard or empty scope", () => {
  const agent = {
    tools: ["message_discord", "list_agents", "message_slack"],
    machines: ["*"],
  };
  const managed = ["list_agents", "start_agent"];
  assert.deepEqual(scopeChanges(agent, ["desk"], ["start_agent"], managed), {
    allow: ["start_agent"],
    deny: ["list_agents"],
    machines: ["desk"],
  });
  assert.deepEqual(scopeChanges(agent, [], [], managed), {
    allow: [],
    deny: ["list_agents"],
  });
  for (const invalid of [[], ["*"], ["mine"]])
    assert.throws(() => scopeChanges(agent, invalid, ["start_agent"], managed));
});

test("distinguish offline, disabled, ungranted and inaccessible folders", () => {
  const desk = {
    given: true,
    lets: true,
    online: true,
    folders: ["/work/a", "/work/b"],
  };
  assert.equal(machineLabel(desk, true), "/work/a · /work/b");
  assert.equal(machineLabel({ ...desk, given: false }, true), "Outside reach");
  assert.equal(machineLabel(desk, false), "Start tool off");
  assert.equal(
    machineLabel({ ...desk, lets: false }, true),
    "Needs local permission",
  );
  assert.equal(machineLabel({ ...desk, online: false }, true), "Offline");
  assert.equal(
    machineLabel({ ...desk, folders: null }, true),
    "Folders unknown",
  );
  assert.equal(
    machineLabel({ ...desk, folders: [] }, true),
    "No folders allowed",
  );
});

test("installation links are limited to Discord OAuth and the local linking flow", () => {
  const origin = "https://console.example";
  assert.equal(
    inviteURL("/discord/link?item=name", origin),
    origin + "/discord/link?item=name",
  );
  const valid = "https://discord.com/oauth2/authorize?client_id=11";
  assert.equal(inviteURL(valid, origin), valid);
  for (const url of [
    "http://discord.com/oauth2/authorize",
    "https://example.org/discord/link",
    "/discord/other",
    "https://discord.com/about",
    "javascript:void(0)",
  ])
    assert.throws(() => inviteURL(url, origin));
});

test("requests stay scoped to the original workspace and preserve query parameters", async () => {
  const old = globalThis.location;
  try {
    globalThis.location = new URL("https://console.example/thingus/");
    const calls = [];
    const api = client("studio", async (url, options) => {
      calls.push({ url, options });
      return new Response(null, { status: 204 });
    });
    await api("discord/servers/12/places?threads=1");
    await api("connections/discord/setup?org=elsewhere", {
      values: { version: "1" },
    });
    assert.equal(calls[0].url.searchParams.get("threads"), "1");
    assert.equal(calls[1].options.method, "POST");
    for (const { url, options } of calls) {
      assert.equal(url.searchParams.get("org"), "studio");
      assert.equal(options.credentials, "same-origin");
      assert.equal(options.headers["X-Context-Drop"], "web");
      assert.equal(options.redirect, "error");
    }
    await assert.rejects(
      client(
        "studio",
        async () => new Response("not a workspace", { status: 403 }),
      )("agents"),
    );
  } finally {
    if (old) globalThis.location = old;
    else delete globalThis.location;
  }
});

test("a mention needs the right server, place, sender, identity, current agent and tool", async () => {
  const api = sample(),
    view = await api("discord/access"),
    catalog = await api("agents");
  const check = (g = "12", ch = "21", u = "14401", bot = "11") =>
    previewMention(view, catalog, g, ch, u, bot).text;
  assert.equal(check(), "Assigned to editor");
  for (const args of [
    ["99"],
    ["12", "24"],
    ["12", "21", "14403"],
    ["12", "21", "14401", "12"],
  ])
    assert.doesNotMatch(check(...args), /^Assigned/);
  view.servers[0].grants[0].users = ["14402"];
  assert.match(check(), /cannot prompt/);
  view.servers[0].grants[0].users = ["14401"];
  catalog.agents[0].tools = [];
  assert.match(check(), /off/);
  catalog.agents[0].agent = "replacement";
  assert.match(check(), /changed/);
});

test("sample follows the two saves, invalidates stale edits and clears revoked grants", async () => {
  const api = sample();
  const change = (v) =>
    api("connections/discord/setup", {
      values: {
        guild: "12",
        bot: "server",
        channels: "21,22,24",
        users: "14401,14402,14403",
        version: "1",
        ...v,
      },
    });
  const view = async () => (await api("discord/access")).servers[0];
  const bot = (await view()).grants[0].bot;
  await assert.rejects(change({ bot, channels: "24" }), /approved/);
  await change({});
  await assert.rejects(change({}), /changed/);
  await assert.rejects(
    change({ bot, channels: "22", version: "2" }),
    /already answers/,
  );
  await change({ bot, channels: "24", version: "2" });
  assert.equal((await view()).requests.length, 0);
  assert.deepEqual((await view()).grants.find((g) => g.bot === bot).channels, [
    "24",
  ]);
  await change({ version: "3", channels: "21,22" });
  assert.equal((await view()).grants.length, 1);
  await change({ version: "4", action: "revoke" });
  assert.equal(await view(), undefined);
  assert.equal((await sample()("discord/access")).servers.length, 1);
});
test("agent links preserve exact server and shared or dedicated identity", async () => {
  const api = sample();
  await api("connections/discord/connect", {});
  const view = await api("discord/access");
  const a = (await api("agents")).agents[0];
  assert.deepEqual(
    grantLinks(view, a, false).map((g) => g.href),
    [
      "#access/12/agent%3Aagent-editor%2Fpi-sample",
      "#access/101/agent%3Aagent-editor%2Fpi-sample",
    ],
  );
  assert.deepEqual(grantLinks(view, a, true), []);
  view.bots = [{ agent: a.agent, app: "289" }];
  assert.deepEqual(
    grantLinks(view, a, true).map((g) => g.href),
    ["#access/12/289", "#access/101/289"],
  );
  assert.deepEqual(grantLinks(view, a, false), []);
});
test("sample client round trips encoded agent names", async () => {
  const api = sample();
  const name = "cut room + 2";
  const path = "agents/" + encodeURIComponent(name);
  await api("agents", agentSettings(await api("agents"), name, "", false));
  assert.ok((await api(path + "/machines")).length);
  assert.equal(
    (await api(path, { prompt: "Make a cut." }, "PUT")).prompt,
    "Make a cut.",
  );
});
test("coordinate on a named computer without reading history, starting sessions or giving sandbox access", async () => {
  const api = sample(),
    catalog = await api("agents");
  const make = (mode, machine) =>
    agentSettings(catalog, "producer", "", false, mode, machine);
  for (const invalid of ["*", "mine", "", "agent-other"])
    assert.throws(() => make("coordinate", invalid));
  const settings = make("coordinate", "edit-pc");
  assert.deepEqual(settings.allow, [
    "message_discord",
    "list_machines",
    "list_agents",
    "message_agent",
  ]);
  assert.deepEqual(settings.machines, ["edit-pc"]);
  await api("agents", settings);
  assert.deepEqual(
    (await api("agents/producer/machines"))
      .filter((m) => m.given)
      .map((m) => m.name),
    ["edit-pc"],
  );
  const hosted = make("hosted", "edit-pc");
  assert.deepEqual(hosted.allow, [
    "message_discord",
    "bash",
    "read",
    "write",
    "edit",
  ]);
  assert.equal(hosted.machines, undefined);
});
test("show only shared main sessions on the requested computer", async () => {
  const state = await sample()("state");
  const first = state.agents[0];
  state.agents.push(
    { ...first, status: "offline" },
    { ...first, role: "subagent" },
  );
  assert.deepEqual(visibleSessions(state, "edit-pc"), [first]);
  assert.deepEqual(visibleSessions({ agents: null }, "other"), []);
});

test("owner-only computers require a personal agent with a matching owner", () => {
  const desk = { accept: "mine", added_by_id: "maya" };
  assert.equal(blockedComputer(desk, true, "maya"), false);
  assert.equal(blockedComputer(desk, false, "maya"), true);
  assert.equal(blockedComputer(desk, true, "ada"), true);
  assert.equal(blockedComputer({ accept: "mine" }, true, undefined), true);
  assert.equal(blockedComputer({ accept: "none" }, true, "maya"), true);
  assert.equal(blockedComputer({ accept: "org" }, false, "maya"), false);
});

test("access links keep the full bot identity including slash-delimited session ID", () => {
  for (const hash of [
    "#access/22/agent%3Aagent-editor%2Fpi-55",
    "#access/22/agent:agent-editor/pi-55",
  ]) {
    const { page, id, bot } = routeParts(hash);
    assert.equal(page, "access");
    assert.equal(id, "22");
    assert.equal(decodeURIComponent(bot), "agent:agent-editor/pi-55");
  }
});

test("a stale machine link cannot open an unrelated agent for editing", () => {
  const agents = [{ name: "artist" }, { name: "studio team" }];
  assert.equal(selectedAgent(agents), agents[0]);
  assert.equal(selectedAgent(agents, "studio%20team"), agents[1]);
  assert.equal(selectedAgent(agents, "removed"), undefined);
  assert.equal(nativeAgent("demo lab"), "/?org=demo%20lab#persistent");
  assert.equal(
    nativeAgent("demo lab", agents[1]),
    "/?org=demo%20lab#persistent/studio%20team/permissions",
  );
});

test("the route preview recognizes both stored and displayed wildcard channels", async () => {
  const api = sample(),
    view = await api("discord/access"),
    catalog = await api("agents");
  for (const ch of ["all", "*"]) {
    catalog.agents[0].channels = [ch];
    assert.match(
      previewMention(view, catalog, "12", "21", "14401", "11").text,
      /explicit channels/,
    );
  }
});

test("distinguish disconnected extension, missing tool and denied access", () => {
  const name = "message_discord",
    catalog = { tools: [name] },
    agent = { denied: [name] };
  assert.equal(discordPosting(catalog, agent), "disabled");
  assert.equal(discordPosting(catalog, {}), "unavailable");
  assert.equal(discordPosting(catalog, { ...agent, tools: [name] }), "enabled");
  assert.equal(
    discordPosting(
      { ...catalog, extension_tools: [{ name, connected: false }] },
      agent,
    ),
    "disconnected",
  );
  assert.equal(
    discordPosting(catalog, {
      ...agent,
      sources: [{ kind: "discord", connected: false }],
    }),
    "disconnected",
  );
});

test("show direction of communication independently of start and read access", () => {
  const privateAgent = { personal: true, people: "owner", can_edit: true };
  const team = { personal: false, people: "org", can_edit: true };
  const m = { accept: "org", added_by_id: "maya" };
  assert.equal(messagePolicy(m, team, "ben"), "");
  assert.match(messagePolicy(m, privateAgent, "ben"), /cannot reply/);
  assert.equal(messagePolicy(m, privateAgent, "maya"), "");
  assert.match(messagePolicy({ ...m, accept: "mine" }, team, "maya"), /blocks/);
  assert.match(
    messagePolicy({ ...m, accept: "none" }, privateAgent, "maya"),
    /blocks/,
  );
  assert.match(
    messagePolicy(
      { ...m, accept: "mine" },
      { ...privateAgent, can_edit: false },
      "ben",
    ),
    /Only the computer/,
  );
  assert.match(messagePolicy(undefined, team, "ben"), /unavailable/);
});

test("a configured but unbound dedicated app never suggests a shared agent", async () => {
  const api = sample(),
    view = await api("discord/access"),
    catalog = await api("agents");
  const agent = catalog.agents[0];
  agent.sources = [{ kind: "discord", ready: true }];
  assert.deepEqual(grantLinks(view, agent, false), []);
  assert.match(
    previewMention(view, catalog, "12", "21", "14401", "11").text,
    /Bind/,
  );
});

test("a reserved bot has one identity for owners and viewers", () => {
  for (const can_edit of [true, false]) {
    const source = { kind: "discord", ready: true };
    const a = { can_edit, sources: [source] };
    assert.equal(discordIdentity(a), "unbound");
    source.ready = false;
    assert.equal(discordIdentity(a), "shared");
    a.personal = true;
    assert.equal(discordIdentity(a), "personal");
    source.apps = [{ name: "Maya", installed: false }];
    assert.equal(discordIdentity(a), "dedicated");
  }
});

test("hosted and chat modes have no session access, even with server default scope", async () => {
  const api = sample();
  const catalog = await api("agents");
  for (const personal of [true, false]) {
    for (const mode of ["hosted", "chat"]) {
      const name = mode + (personal ? "-private" : "-team");
      const created = await api(
        "agents",
        agentSettings(catalog, name, "", personal, mode),
      );
      assert.deepEqual(created.machines, []);
      assert.equal(sessionScope(created), null);
      const places = await api("agents/" + name + "/machines");
      assert.ok(places.every((m) => !m.given));
      const defaults = { ...created, machines: [personal ? "mine" : "*"] };
      assert.equal(sessionScope(defaults), null);
      const edited = await api(
        "agents/" + name,
        scopeChanges(
          defaults,
          ["studio-mac"],
          ["list_agents"],
          ["list_agents"],
        ),
        "PUT",
      );
      assert.equal(sessionScope(edited), "studio-mac");
    }
  }
  assert.equal(
    sessionScope({ tools: ["message_slack"], machines: ["*"] }),
    null,
  );
  assert.match(
    sessionScope({ tools: ["peek_pane"], machines: ["*"] }),
    /All computers/,
  );
  assert.match(
    sessionScope({ tools: ["read_agent"], machines: ["mine"] }),
    /owner/,
  );
});

test("manual launch commands use one literal agent name after the options", () => {
  const [grant, revoke] = startCommands("team editor's cut");
  const word = String.raw`'team editor'\''s cut'`;
  assert.equal(grant, "cdrop agent start-here --no-args -- " + word + " .");
  assert.equal(revoke, "cdrop agent start-here --off -- " + word);
});

test("tool changes preserve the current computer policy until explicitly replaced", () => {
  const managed = ["list_agents", "read_agent"];
  const current = ["studio", "desk"];
  for (const machines of [["*"], ["mine"], ["desk", "studio", "offline"]]) {
    const a = { machines, tools: ["list_agents"] };
    assert.deepEqual(
      scopeChanges(a, ["desk", "studio"], managed, managed, {
        initial: current,
      }),
      { allow: ["read_agent"], deny: [] },
    );
    assert.deepEqual(
      scopeChanges(a, ["desk"], a.tools, managed, { initial: current }),
      {
        machines: ["desk"],
        allow: [],
        deny: [],
      },
    );
    const pin = { initial: current, pin: true };
    assert.deepEqual(scopeChanges(a, current, a.tools, managed, pin), {
      machines: current,
      allow: [],
      deny: [],
    });
    assert.throws(() =>
      scopeChanges(a, current, a.tools, managed, { initial: current }),
    );
    assert.throws(() =>
      scopeChanges(a, [], a.tools, managed, { initial: current }),
    );
    assert.deepEqual(
      scopeChanges({ ...a, tools: managed }, [], a.tools, managed),
      { allow: [], deny: ["read_agent"] },
    );
    assert.throws(() => scopeChanges(a, [], managed, managed));
    for (const remaining of [managed, a.tools, []]) {
      assert.throws(
        () =>
          scopeChanges({ ...a, tools: managed }, [], remaining, managed, pin),
        /fixed list/,
      );
    }
    assert.throws(
      () =>
        scopeChanges(
          { ...a, tools: [...managed, "peek_pane"] },
          [],
          [],
          managed,
          { initial: current },
        ),
      /Other session tools/,
    );
    assert.deepEqual(scopeChanges(a, [], [], managed, { initial: current }), {
      allow: [],
      deny: a.tools,
    });
  }
});

test("links open the actual org-default or named grant for each server", async () => {
  const api = sample();
  const a = (await api("agents")).agents[0];
  a.front = true;
  const view = await api("discord/access");
  const server = view.servers[0];
  const named = server.grants[0];
  const front = { ...named, bot: "front", channels: ["23"] };
  const direct = "#access/12/" + encodeURIComponent(named.bot);
  const links = () => grantLinks(view, a, false);
  const routes = () => links().map((g) => g.href);
  assert.deepEqual(routes(), [direct]);
  server.grants = [front];
  assert.deepEqual(routes(), ["#access/12/front"]);
  server.grants.push(named);
  assert.deepEqual(routes(), ["#access/12/front", direct]);
  assert.match(links()[0].name, /Org default/);
  assert.match(links()[1].name, /Named assignment/);
  for (const changed of [{ agent: "former" }, { app: "99" }]) {
    server.grants = [{ ...front, ...changed }];
    assert.deepEqual(routes(), [direct]);
  }
  server.grants = [front];
  a.front = false;
  assert.deepEqual(routes(), [direct]);
});

test("a saved mention example requires that exact bot, place and sender", async () => {
  const view = await sample()("discord/access");
  const [server] = view.servers;
  const [first] = server.grants;
  const example = (changes) =>
    mentionExample(view, server, { ...first, ...changes });
  const expected = { app: "11", channel: "21", user: "14401" };
  assert.deepEqual(example(), expected);
  for (const changes of [
    { app: "29" },
    { channels: ["23", "21"] }, // visible in the picker but no longer approved
    { users: ["14403", "14401"] },
    { channels: null },
    { users: [] },
  ])
    assert.equal(example(changes), null);

  view.bots = [{ app: "29", agent: first.agent }];
  assert.deepEqual(example({ app: "29" }), { ...expected, app: "29" });
  view.bots[0].agent = "replacement";
  assert.equal(example({ app: "29" }), null);
});

test("mention previews point back to the rule in the selected server", async () => {
  const api = sample();
  await api("connections/discord/connect", {});
  const view = await api("discord/access");
  const [studio, second] = view.servers;
  const catalog = await api("agents");
  const [editor, builder] = catalog.agents;
  const [first, next] = studio.grants;
  const check = (g, id = "14401") =>
    previewMention(view, catalog, g.id, "21", id, view.app);
  assert.deepEqual(check(studio), {
    text: "Assigned to editor",
    target: first.bot,
  });
  assert.equal(check(second).target, "server");
  second.users = ["14401", "14402"];
  second.channels = ["21"];
  assert.deepEqual(check(second), {
    text: "No assigned agent",
    target: "server",
  });
  second.grants = [{ ...next, channels: ["21"], users: ["14401"] }];
  assert.deepEqual(check(second), {
    text: "Assigned to builder",
    target: next.bot,
  });
  assert.equal(check(second, "14402").target, next.bot);
  assert.equal(check(second, "14403").target, "server");
  builder.front = true;
  second.grants[0].bot = "front";
  assert.deepEqual(check(second), {
    text: "Assigned to builder",
    target: "front",
  });
  builder.front = false;
  assert.match(check(second).text, /changed/);
  assert.equal(check(studio).text, "Assigned to editor");
  editor.sources = [{ kind: "discord", connected: false }];
  assert.match(check(studio).text, /disconnected/);
});

test("a dedicated bot can share a place with Drop without sharing a grant", async () => {
  const api = sample();
  const view = await api("discord/access");
  const catalog = await api("agents");
  const [server] = view.servers;
  const [a, b] = catalog.agents;
  view.bots = [{ agent: b.agent, app: "29" }];
  server.grants = [
    server.grants[0],
    { ...server.grants[0], bot: "29", app: "29", agent: b.agent },
  ];
  const check = (bot) =>
    previewMention(view, catalog, "12", "21", "14401", bot);
  assert.deepEqual(check("29"), { text: "Assigned to builder", target: "29" });
  assert.deepEqual(check("11"), {
    text: "Assigned to editor",
    target: "agent:" + a.agent,
  });
  view.bots[0].personal = true;
  assert.match(check("29").text, /link required/);
  view.bots[0].linked = true;
  assert.match(check("29").text, /verified owner/);
  view.bots = [];
  assert.match(check("29").text, /changed/);
  assert.equal(check("11").text, "Assigned to editor");
});

test("the routing check offers only the setup action available to this owner", async () => {
  const api = sample();
  const view = await api("discord/access");
  const catalog = await api("agents");
  const a = catalog.agents[0];
  const problem = () =>
    previewMention(view, catalog, "12", "21", "14401", "11").text;
  a.people = "owner";
  assert.match(problem(), /only accepts its owner/);
  a.personal = true;
  assert.match(problem(), /needs its own bot and a verified owner/);
  a.sources = [{ kind: "discord", ready: true }];
  a.can_edit = false;
  assert.match(problem(), /Ask the agent’s owner/);
  a.can_edit = true;
  assert.match(problem(), /^Bind the dedicated/);
  a.sources[0].apps = [{ name: "Editor" }];
  assert.match(problem(), /assignment changed/);
  a.personal = false;
  a.people = "org";
  assert.match(problem(), /assignment changed/);
});
