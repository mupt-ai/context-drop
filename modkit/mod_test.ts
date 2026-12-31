import { type Context, defineMod, event, method, z } from "./mod.ts"
import hello from "./hello.example.ts"
import expected from "./testdata/hello.json" with { type: "json" }
import { deepStrictEqual, equal, rejects, throws } from "node:assert/strict"

const ctx: Context = {
  caller: { namespace: "demo", id: "user" },
  self: { namespace: "demo", id: "hello" },
  signal: new AbortController().signal,
  async invoke() { throw new Error("unexpected invocation") },
  async publish() { throw new Error("unexpected publication") },
}

Deno.test("Go and TypeScript share the same public definition", async () => {
  deepStrictEqual(JSON.parse(JSON.stringify(hello)), expected)
  const answer: string = await hello.methods.greet.run(ctx, { name: "Ada" })
  equal(answer, "Hello, Ada")
  await rejects(hello.methods.greet.run(ctx, { name: 1 }))
  await rejects(hello.methods.greet.run(ctx, { name: "Ada", extra: true }))
})

Deno.test("handlers stay inert, receive parsed input and check their result", async () => {
  let calls = 0
  const mod = defineMod({
    name: "counter",
    methods: {
      next: method({
        input: z.object({ count: z.number().default(0) }),
        output: z.number().positive(),
        run(_ctx, { count }) {
          calls++
          return count + 1
        },
      }),
    },
  })
  JSON.stringify(mod)
  equal(calls, 0)
  equal(await mod.methods.next.run(ctx, {}), 1)
  await rejects(mod.methods.next.run(ctx, { count: -1 }))
  equal(calls, 2)
})

Deno.test("invalid names, empty mods and collisions are rejected", () => {
  const events = { greet: event(z.string()) }
  throws(() => defineMod({ name: "hello" }))
  throws(() => defineMod({ name: "two.parts", events }))
  throws(() => defineMod({ name: "hello", events, methods: hello.methods }))
  throws(() => defineMod({ name: "hello", events: { "bad.name": events.greet } }))
  throws(() => defineMod({ name: "hello", events: { ["x".repeat(123)]: events.greet } }))
  throws(() => defineMod({ name: "hello", events: { bad: { input: { $ref: "#" } } } }))
  throws(() => defineMod({ name: "hello", events: { bad: event(z.string().describe("x".repeat(16384))) } }))
  equal(defineMod({ name: "events", events }).name, "events")
})

// These declarations are type-checked and never called.
function typeChecksOnly() {
  method({
    input: z.string(),
    output: z.string(),
    // @ts-expect-error The handler must return a string.
    run() { return 42 },
  })
  // @ts-expect-error Storage belongs to a separate mod.
  ctx.storage.get("key")
}
