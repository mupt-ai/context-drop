import { z } from "zod";

const target = z.object({
  machines: z.array(
    z.object({
      id: z.string(),
      status: z.string(),
      owner: z.unknown().nullish(),
      seen_at: z.string().optional(),
    }),
  ),
});
const member = z.object({
  id: z.string().regex(/^agent_[\w-]+$/),
  kind: z.literal("agent"),
  agent: z.object({
    machine: z.string().regex(/^cloud-[0-9a-f]{20}$/),
    harness: z.literal("pi"),
  }),
});
const event = z
  .object({
    id: z.string().min(1),
    type: z.enum(["message", "tool", "compaction", "error"]),
    from: z.enum(["self", "agent", "user"]).optional(),
    text: z.string().optional(),
    cut: z.boolean().optional(),
  })
  .passthrough();
const page = z.object({ events: z.array(event), more: z.boolean() });

export type Transport = (request: Request) => Promise<Response>;
export interface Session {
  readonly id: string;
  prompt(text: string): Promise<void>;
  subscribe(after?: string): AsyncIterable<z.infer<typeof event>>;
  abort(): Promise<void>;
  child: Run;
}
type Run = <T>(
  prompt: string,
  work: (session: Session) => Promise<T>,
) => Promise<T>;

function parse<T>(schema: z.ZodType<T>, value: unknown): T {
  const result = schema.safeParse(value);
  if (!result.success) throw new Error("Unexpected Context Drop response");
  return result.data;
}

function checkPrompt(text: string) {
  if (!text.trim() || new TextEncoder().encode(text).length > 256 * 1024)
    throw new Error("Invalid Pi prompt size");
}

export function createContextDrop(options: {
  origin: string;
  key: string;
  transport: Transport;
  maxAgents: number;
  maxSandboxes: number;
}) {
  const { origin, key, transport, maxAgents, maxSandboxes } = options;
  if (
    !key ||
    new URL(origin).origin !== origin ||
    !origin.startsWith("https://")
  )
    throw new Error("Expected HTTPS origin and Start key");
  for (const limit of [maxAgents, maxSandboxes]) {
    if (!Number.isSafeInteger(limit) || limit < 0)
      throw new Error("Invalid session limit");
  }
  async function call(
    path: string,
    method = "GET",
    body?: unknown,
    signal?: AbortSignal,
  ) {
    const timeout = AbortSignal.timeout(120000);
    const response = await transport(
      new Request(origin + "/v1/" + path, {
        method,
        redirect: "error",
        signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
        headers: {
          Authorization: "Bearer " + key,
          "Content-Type": "application/json",
        },
        body: JSON.stringify(body),
      }),
    );
    if (!response.ok) throw new Error("Context Drop HTTP " + response.status);
    return response.json().catch(() => {
      throw new Error("Invalid Context Drop JSON");
    });
  }

  // Each launch consumes one of each for this client's lifetime. Never retry an
  // ambiguous start or recycle capacity after a potentially failed deletion.
  let starts = 0;
  const run: Run = async (prompt, work) => {
    checkPrompt(prompt);
    if (starts >= maxAgents || starts >= maxSandboxes)
      throw new Error("Cloud Pi budget exhausted");
    starts++;
    const machines = parse(target, await call("machines")).machines.filter(
      (m) => m.id === "cloud",
    );
    const [cloud] = machines;
    if (
      machines.length !== 1 ||
      cloud?.status !== "online" ||
      cloud.owner != null ||
      cloud.seen_at
    )
      throw new Error("Cloud Pi unavailable");
    const { id } = parse(
      member,
      await call("members", "POST", {
        kind: "agent",
        machine: "cloud",
        harness: "pi",
        prompt,
      }),
    );
    const path = "members/" + id;
    const controller = new AbortController();
    const { signal } = controller;
    let interrupt: Promise<void> | undefined;
    const session: Session = {
      id,
      async prompt(text) {
        signal.throwIfAborted();
        checkPrompt(text);
        await call(path + "/steer", "POST", { text }, signal);
      },
      child(prompt, work) {
        signal.throwIfAborted();
        return run(prompt, work);
      },
      async *subscribe(after = "") {
        for (;;) {
          signal.throwIfAborted();
          const cursor: string = after
            ? "&after=" + encodeURIComponent(after)
            : "";
          const data = parse(
            page,
            await call(
              path + "/events?full=true" + cursor,
              "GET",
              undefined,
              signal,
            ),
          );
          for (const item of data.events) {
            signal.throwIfAborted();
            if (item.id === after) throw new Error("Stalled event cursor");
            after = item.id;
            yield item;
          }
          if (!data.more || !data.events.length)
            await new Promise((resolve) => setTimeout(resolve, 1000));
        }
      },
      abort() {
        if (interrupt) return interrupt;
        signal.throwIfAborted();
        controller.abort();
        return (interrupt = call(path + "/interrupt", "POST").then(() => {}));
      },
    };
    try {
      return await work(session);
    } finally {
      controller.abort();
      parse(
        z.object({
          id: z.literal(id),
          status: z.literal("ended"),
          warning: z.never().optional(),
        }),
        await call(path + "?force=true", "DELETE"),
      );
    }
  };
  return { run };
}
