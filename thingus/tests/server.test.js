import { test } from "node:test";
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import {
  answersDiscord,
  audience,
  canOpen,
  closedReason,
  discordConnected,
  discordPosting,
  grantLinks,
  hireSettings,
  mentionExample,
  messagePolicy,
  previewMention,
  scopeChanges,
  sessionScope,
  shareable,
  sharedBotNote,
  visibleSessions,
} from "../src/model.js";
import { sample } from "../src/sample.js";

// What the forms send and what the server answers. A test of the server's,
// cli/extensions/discord/thingus_test.go, posts the first file and checks
// the second, and says how to write it again.
const fixture = async (name) =>
  JSON.parse(await readFile(new URL("fixtures/" + name, import.meta.url)));
const requests = await fixture("requests.json");
const server = await fixture("responses.json");
const catalog = server.agents;
const hire = (name) => catalog.agents.find((a) => a.name === name);

test("the create form sends what the server was tried with", () => {
  const make = (name, people, mode, machine) =>
    hireSettings(catalog, name, " Help the team. ", people, mode, machine);
  assert.deepEqual(make("team", "org"), requests.create.team);
  assert.deepEqual(make("private", "owner"), requests.create.private);
  assert.deepEqual(make("hosted", "org", "hosted"), requests.create.hosted);
  assert.deepEqual(
    make("coordinate", "org", "coordinate", "edit-pc"),
    requests.create.coordinate,
  );
});

test("each kind of hire comes back reachable the way the form said", () => {
  for (const [name, tools, scope] of [
    ["team", ["message_discord"], null],
    ["hosted", requests.create.hosted.allow, null],
    ["coordinate", requests.create.coordinate.allow, "edit-pc"],
  ]) {
    const a = server["created_" + name];
    assert.deepEqual(new Set(a.tools), new Set(tools));
    assert.equal(sessionScope(a), scope);
    assert.equal(audience(a), "Hears anyone in the workspace");
    assert.ok(shareable(a) && answersDiscord(a));
    assert.equal(a.front, false);
  }
  const own = server.created_private;
  assert.equal(audience(own), "Hears only Ada Lovelace");
  assert.ok(!answersDiscord(own) && canOpen(own));
});

test("a hire that can't be opened to the shared bot says what would help", () => {
  const fresh = server.created_elsewhere;
  const note = (a) => sharedBotNote({ ...fresh, ...a }).join(" ");
  assert.match(note({ can_edit: false }), /let the workspace message it/);
  assert.match(note({ people: "org" }), /^Uses the workspace/);
  assert.match(note({ sender_plan: true }), /own plan.*another hire/);
  // Opening one that acts with its owner's access changes nothing.
  for (const people of ["owner", "org"]) {
    const legacy = { ...fresh, people, delegate_creator: true };
    assert.ok(!canOpen(legacy) && !shareable(legacy));
    assert.match(note(legacy), /another hire/);
    assert.doesNotMatch(note(legacy), /let the workspace/);
  }
});

test("a member can see that Discord is connected", () => {
  assert.ok(discordConnected(catalog));
  const tools = catalog.extension_tools.map((t) => ({
    ...t,
    connected: false,
  }));
  assert.ok(!discordConnected({ ...catalog, extension_tools: tools }));
  assert.ok(!discordConnected({ agents: [] }));
});

test("a hire made elsewhere cannot answer in Discord until it is opened", () => {
  const fresh = server.created_elsewhere;
  assert.equal(fresh.people, "owner");
  assert.match(closedReason(fresh), /only from Ada Lovelace/);
  assert.equal(discordPosting(catalog, fresh), "disabled");
  assert.deepEqual(grantLinks(server.access, fresh, false), []);
  assert.ok(canOpen(fresh) && !answersDiscord(fresh));
  assert.ok(!canOpen({ ...fresh, can_edit: false }));

  assert.deepEqual(requests.edit.open, { people: "org" });
  assert.equal(closedReason(server.edited_open), "");
  assert.ok(!canOpen(server.edited_open));
  assert.ok(!answersDiscord(server.edited_open));
  assert.deepEqual(requests.edit.enable, { allow: ["message_discord"] });
  assert.ok(answersDiscord(server.edited_enable));
  assert.equal(
    grantLinks(server.access, server.edited_enable, false).length,
    1,
  );
});

test("computers are given by name and the last one can be taken away", () => {
  const managed = ["list_agents", "ask_agent"];
  const before = server.edited_enable;
  assert.equal(sessionScope(before), "No computers selected");
  assert.deepEqual(
    scopeChanges(before, ["edit-pc"], ["list_agents"], managed),
    requests.edit.scope,
  );
  const given = server.edited_scope;
  assert.equal(sessionScope(given), "edit-pc");
  assert.deepEqual(
    scopeChanges(given, [], ["list_agents"], managed, { initial: ["edit-pc"] }),
    requests.edit.clear,
  );
  assert.equal(sessionScope(server.edited_clear), "No computers selected");
});

test("only the assigned hire answers, and none by default", () => {
  const { access } = server;
  const [guild] = access.servers;
  const [grant] = guild.grants;
  const { app, channel, user } = mentionExample(access, guild, grant);
  assert.deepEqual(previewMention(access, catalog, "22", channel, user, app), {
    text: "Assigned to team",
    target: grant.bot,
  });
  assert.ok(catalog.agents.every((a) => !a.front));
  guild.grants = [];
  assert.equal(
    previewMention(access, catalog, "22", channel, user, app).text,
    "No assigned hire",
  );
  guild.grants = [grant];
});

test("computers that only take their owner's messages refuse every new hire", () => {
  const { machines } = server.state;
  const policy = (name, a, viewer) =>
    messagePolicy(
      machines.find((m) => m.name === name),
      a,
      viewer,
    );
  assert.equal(policy("edit-pc", hire("team"), "u_ada"), "");
  assert.match(policy("bob-mac", hire("team"), "u_bob"), /only takes work/);
  // Its owner's own computer can reply to a hire that hears only them.
  assert.equal(policy("edit-pc", hire("private"), "u_ada"), "");
  const sessions = visibleSessions(server.state, "edit-pc");
  assert.deepEqual(
    sessions.map((s) => s.id),
    ["edit-pc/cc-00000001"],
  );
});

// Every field an answer of the sample has must be one the server sends, with
// the same kind of value.
const kind = (v) =>
  Array.isArray(v) ? "list" : v === null ? "null" : typeof v;
function fits(at, given, sent) {
  sent = sent.filter((v) => v !== null && v !== undefined);
  if (given === null || !sent.length) return;
  for (const v of sent) assert.equal(kind(given), kind(v), at);
  if (kind(given) === "list")
    for (const v of given) fits(at + "[]", v, sent.flat());
  if (kind(given) !== "object") return;
  for (const [key, value] of Object.entries(given)) {
    const field = at + "." + key;
    assert.ok(
      sent.some((v) => Object.hasOwn(v, key)),
      field + " is not a field the server sends",
    );
    fits(
      field,
      value,
      sent.map((v) => v[key]),
    );
  }
}

test("the sample workspace answers with nothing the server does not", async () => {
  const api = sample();
  const made = await api("agents", requests.create.coordinate);
  fits("me", await api("me"), [server.me]);
  fits("state", await api("state"), [server.state]);
  fits("agents", await api("agents"), [catalog]);
  fits("access", await api("discord/access"), [server.access]);
  fits("created", made, [server.created_coordinate]);
  for (const key of ["agent", "at", "by", "owner", "sources"]) delete made[key];
  for (const [key, value] of Object.entries(made))
    assert.deepEqual(value, server.created_coordinate[key], key);
  fits("machines", await api("agents/coordinate/machines"), [server.machines]);
  const places = "discord/servers/12/places";
  fits("places", await api(places), [server.places]);
  fits("threads", await api(places + "?threads=1"), [server.threads]);
  const edited = await api("agents/coordinate", requests.edit.clear, "PUT");
  assert.deepEqual(edited.machines, []);
});

test("the sample's new hires start as the server's do", async () => {
  const api = sample();
  const made = await api("agents", { name: "elsewhere" });
  const real = server.created_elsewhere;
  for (const key of ["people", "machines", "tools", "denied", "front"])
    assert.deepEqual(made[key], real[key], key);
  for (const step of ["open", "enable", "scope", "clear", "prompt"]) {
    const now = await api("agents/elsewhere", requests.edit[step], "PUT");
    for (const key of ["people", "machines", "tools", "denied"])
      assert.deepEqual(now[key], server["edited_" + step][key], step + key);
  }
  await assert.rejects(api("agents", { name: "Cut Room" }), /lowercase/);
});
