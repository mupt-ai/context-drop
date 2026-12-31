// Authoring only. Importing a mod never registers or starts it.
import { z } from "npm:zod@4.1.13"
export { z }

export type Identity = Readonly<{ namespace: string; id: string }>
export interface Context {
  readonly caller: Identity
  readonly self: Identity
  readonly signal: AbortSignal
  invoke(name: string, input: unknown): Promise<unknown>
  publish(name: string, input: unknown): Promise<void>
}

type Schema = Record<string, unknown>
export type Event = { readonly input: Schema }
export type Method = Event & {
  readonly description?: string
  readonly output: Schema
  run(ctx: Context, input: unknown): Promise<unknown>
}

export interface Definition {
  readonly name: string
  readonly description?: string
  readonly methods?: Readonly<Record<string, Method>>
  readonly events?: Readonly<Record<string, Event>>
}

function schema(type: z.ZodType, io: "input" | "output"): Schema {
  const json = z.toJSONSchema(type, { io, cycles: "throw" })
  delete json.$schema
  return json
}

export function method<I extends z.ZodType, O extends z.ZodType>(spec: {
  description?: string
  input: I
  output: O
  run(ctx: Context, input: z.output<NoInfer<I>>): z.input<NoInfer<O>> | Promise<z.input<NoInfer<O>>>
}) {
  const { input, output, run, description } = spec
  if (typeof run !== "function") throw new Error("missing handler")
  return {
    ...(description && { description }),
    input: schema(input, "input"),
    output: schema(output, "output"),
    async run(ctx: Context, value: unknown): Promise<z.output<O>> {
      return await output.parseAsync(await run(ctx, await input.parseAsync(value)))
    },
  } satisfies Method
}

export function event(type: z.ZodType): Event {
  return { input: schema(type, "output") }
}

function checkSchema(value: unknown) {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("missing schema")
  function inline(node: unknown, depth: number) {
    if (depth > 24) throw new Error("schema nesting exceeds 24")
    if (node && typeof node === "object") {
      for (const [key, child] of Object.entries(node)) {
        if (key.startsWith("$") && key.toLowerCase().endsWith("ref")) throw new Error("schema references are unsupported")
        inline(child, depth + 1)
      }
    }
  }
  inline(value, 0)
  if (new TextEncoder().encode(JSON.stringify(value)).length > 16384) throw new Error("schema exceeds 16 KiB")
}

export function defineMod<const D extends Definition>(definition: D): D {
  const { name, methods = {}, events = {} } = definition
  if (typeof name !== "string" || !/^[a-z][a-z0-9-]{0,39}$/.test(name)) throw new Error("invalid mod name")
  const names = [...Object.keys(methods), ...Object.keys(events)]
  if (!names.length) throw new Error("no exports")
  if (new Set(names).size !== names.length) throw new Error("duplicate export")
  for (const local of names) {
    if (!/^[a-zA-Z][a-zA-Z0-9_-]*$/.test(local) || name.length + 1 + local.length > 128) {
      throw new Error("invalid export name")
    }
  }
  for (const m of Object.values(methods)) {
    if (typeof m.run !== "function") throw new Error("missing handler")
    checkSchema(m.input)
    checkSchema(m.output)
  }
  for (const e of Object.values(events)) checkSchema(e.input)
  return definition
}
