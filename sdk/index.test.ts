import { test, expect } from "bun:test";
import { createContextDrop, type Transport } from "./index";

const origin = "https://fixture.invalid";
const key = "fake";
function setup(maxAgents = 2, maxSandboxes = 2, override?: Transport) {
  const calls: string[] = [];
  let count = 0;
  const transport: Transport = async (request) => {
    const { pathname, search } = new URL(request.url);
    expect(request.headers.get("authorization")).toBe("Bearer fake");
    expect(request.redirect).toBe("error");
    calls.push(request.method + " " + pathname + search);
    if (override) return override(request);
    if (pathname === "/v1/machines")
      return Response.json({
        machines: [{ id: "cloud", status: "online", owner: null, agents: 0 }],
      });
    if (pathname === "/v1/members") {
      expect(await request.json()).toEqual({
        kind: "agent",
        machine: "cloud",
        harness: "pi",
        prompt: "review",
      });
      return Response.json(
        {
          id: "agent_" + ++count,
          kind: "agent",
          agent: { machine: "cloud-0123456789abcdefabcd", harness: "pi" },
        },
        { status: 201 },
      );
    }
    if (pathname.endsWith("/steer"))
      expect(await request.json()).toEqual({ text: "continue" });
    if (pathname.endsWith("/events"))
      return Response.json({
        events: [
          {
            id: search.includes("after") ? "pi-00000000.2" : "pi-00000000.1",
            type: "message",
            from: "self",
            text: "done",
          },
        ],
        more: true,
      });
    if (request.method === "DELETE")
      return Response.json({ id: pathname.split("/").pop(), status: "ended" });
    return Response.json({ status: "sent" });
  };
  return {
    calls,
    ...createContextDrop({ origin, key, maxAgents, maxSandboxes, transport }),
  };
}

test("steer, resume, interrupt once, delete on failure", async () => {
  const { calls, run } = setup();
  await expect(
    run("review", async (s) => {
      await s.prompt("continue");
      const events = s.subscribe()[Symbol.asyncIterator]();
      expect((await events.next()).value.text).toBe("done");
      expect((await events.next()).value.id).toEndWith(".2");
      await Promise.all([s.abort(), s.abort()]);
      await expect(events.next()).rejects.toThrow();
      throw new Error("failed");
    }),
  ).rejects.toThrow("failed");
  expect(calls).toEqual([
    "GET /v1/machines",
    "POST /v1/members",
    "POST /v1/members/agent_1/steer",
    "GET /v1/members/agent_1/events?full=true",
    "GET /v1/members/agent_1/events?full=true&after=pi-00000000.1",
    "POST /v1/members/agent_1/interrupt",
    "DELETE /v1/members/agent_1?force=true",
  ]);
});
for (const [agents, boxes] of [
  [2, 3],
  [3, 2],
] as const) {
  test("shared child budget " + agents + "/" + boxes, async () => {
    const { calls, run } = setup(agents, boxes);
    await run("review", async (s) => {
      const results = await Promise.allSettled([
        s.child("review", async () => 1),
        s.child("review", async () => 2),
      ]);
      expect(results.map((r) => r.status)).toEqual(["fulfilled", "rejected"]);
    });
    await expect(run("review", async () => {})).rejects.toThrow("budget");
    expect(calls.filter((c) => c.startsWith("POST"))).toHaveLength(2);
    expect(calls.slice(-2)).toEqual([
      "DELETE /v1/members/agent_2?force=true",
      "DELETE /v1/members/agent_1?force=true",
    ]);
  });
}
test("reject a physical machine before starting", async () => {
  const { calls, run } = setup(1, 1, async () =>
    Response.json({
      machines: [{ id: "cloud", status: "online", owner: { id: "someone" } }],
    }),
  );
  await expect(run("review", async () => {})).rejects.toThrow("unavailable");
  expect(calls).toHaveLength(1);
});
test("no retry or server body on ambiguous failure", async () => {
  const { run } = setup(
    1,
    1,
    async () => new Response("private", { status: 504 }),
  );
  await expect(run("review", async () => {})).rejects.toThrow(
    /^Context Drop HTTP 504$/,
  );
  await expect(run("review", async () => {})).rejects.toThrow("budget");
});
