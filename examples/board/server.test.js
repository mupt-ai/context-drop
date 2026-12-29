import { test, expect } from "bun:test";
import { board, summarize } from "./server.js";

const config = { machine: "mini", owner: "u_test", folder: "demo" };
const member = {
  name: "mini/cx-12345678", id: "agent_one", kind: "agent", owner: { id: config.owner },
  agent: { machine: "mini", folder: "demo", started_at: "start" }, can: ["message"], status: "idle",
};
const input = { name: member.name, id: member.id, started: "start", text: "fixture" };
function run(m, posts, result = { id: member.id, delivered: true }) {
  return board(new Request("https://example.org/board", {
    method: "POST", headers: { Authorization: "Bearer cdk_fixture" }, body: JSON.stringify(input),
  }), config, async (url, options) => {
    expect(options.headers.authorization).toBe("Bearer cdk_fixture");
    if (options.method === "GET") {
      expect(url).toBe("https://cdrop.dev/v1/members?kind=agent&owner=me");
      return Response.json({ members: [m] });
    }
    posts.push([url, JSON.parse(options.body)]);
    return Response.json({ results: [result] });
  });
}

test("anonymous requests cannot read cards", async () => {
  expect((await board(new Request("https://example.org/board"), config)).status).toBe(401);
});
test("send only the typed text to the exact session", async () => {
  const posts = [];
  expect((await run(member, posts)).status).toBe(200);
  expect(posts).toEqual([["https://cdrop.dev/v1/messages", { to: member.name, text: "fixture" }]]);
});
test("recheck ownership, session and availability before sending", async () => {
  const posts = [];
  for (const change of [{ owner: null }, { status: "offline" }, { status: "unknown" }, { can: [] },
    { name: "mini/cx-87654321" }, { id: "agent_two" }, { agent: { ...member.agent, started_at: "later" } }]) {
    expect((await run({ ...member, ...change }, posts)).status).toBe(409);
  }
  expect(posts).toHaveLength(0);
});
test("a successful HTTP response alone cannot confirm delivery", async () => {
  expect((await run(member, [], { delivered: false, id: member.id })).status).toBe(502);
});
test("review and checks are independent", () => {
  const pr = { state: "OPEN", statusCheckRollup: [{ conclusion: "NEUTRAL" }] };
  expect(summarize(pr).review).toBe(true);
  expect(summarize(pr).checks).toBe("0/1 passed");
  expect(summarize({ ...pr, isDraft: true }).review).toBe(false);
});

test("only the owner sees missing pinned tasks, always read-only", async () => {
  const request = new Request("https://example.org/board", { headers: { Authorization: "Bearer cdk_fixture" } });
  const pinned = { ...config, branches: { "cx-12345678": "demo-task" } };
  const read = id => board(request, pinned, async url =>
    Response.json(url.endsWith("members/me") ? { id } : { members: [] }));
  expect((await read("u_other")).status).toBe(403);
  const { cards } = await (await read(config.owner)).json();
  expect(cards).toEqual([{ name: member.name, title: "demo-task", status: "unavailable", pinned: true, writable: false }]);
});
