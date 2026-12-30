// @contextdrop/mod: what a mod imports.
//
//   import { mod, z } from "@contextdrop/mod"
//   export default mod({ name, description, input, can, run(input, cd) { ... } })

export type Capability = "list" | "read" | "send" | "call" | "kv" | (string & {})

// ExtensionClient calls an extension's methods. T is the extension's tools, for one that lists them:
//
//   import type { LinearTools } from "@contextdrop/ext/linear"
//   await cd.ext<LinearTools>("linear").call("list_issues", { team: "ENG" })
export type ExtensionClient<T = never> = [T] extends [never]
  ? { call<R = Record<string, unknown>>(method: string, input?: Record<string, unknown>): Promise<R> }
  : { call<M extends keyof T & string>(method: M, ...input: MethodInput<T[M]>): Promise<MethodResult<T[M]>> }

type MethodInput<F> = F extends (input: infer I) => unknown ? (Record<never, never> extends I ? [input?: I] : [input: I]) : never
type MethodResult<F> = F extends (input: never) => infer R ? R : never

export type Caller =
  | { kind: "machine"; machine: string }
  | { kind: "agent"; machine: string; agent: string }
  | { kind: "person"; person: string } // with their own API key
  | { kind: "mod"; mod: string }

/** A session visible to this org, as returned by cd.list(). */
export type Agent = {
  id: string
  kind: string
  machine?: string
  name?: string
  status?: "working" | "idle" | "blocked" | "unknown" | "offline"
  role?: string
  cwd?: string
  last_active?: string
  started_at?: string
  parent?: string
  root?: string
  agent_type?: string
  location_label?: string
  owner?: { id: string; name: string; handle: string }
}

export type ContextDrop = {
  caller: Caller
  list(selector?: Record<string, unknown>): Promise<Agent[]>
  read(id: string, options?: { last?: number; all?: boolean; after?: string }): Promise<Record<string, unknown>>
  // Send a message to an agent or an extension target (such as "#channel", "@person", or "<ext>:id").
  send(target: string | Record<string, unknown>, text: string): Promise<Record<string, unknown>>
  // Call any extension registered on the org server: POST /v1/{org}/ext/{name}/{method}.
  ext<T = never>(name: string): ExtensionClient<T>
  call(name: string, input?: Record<string, unknown>): Promise<unknown>
  kv: {
    get(key: string): Promise<unknown>
    // ttl is how many seconds the value lives, after which the key is absent; without one it is kept.
    // Each write starts over: setting a key again without a ttl keeps it.
    set(key: string, value: unknown, options?: { ttl?: number }): Promise<void>
    // cas writes value only if the key still holds expected (undefined = absent); returns whether it wrote.
    cas(key: string, expected: unknown, value: unknown, options?: { ttl?: number }): Promise<boolean>
    // list returns the entries whose key starts with prefix, in key order (reverse: last first), up to
    // limit (100, at most 1000). For the next page, pass the last key as after.
    list(prefix?: string, options?: { after?: string; limit?: number; reverse?: boolean }): Promise<{ key: string; value: unknown }[]>
  }
}

// Discovery uses toJSON. Each call passes the parsed value to run.
export interface InputSchema<I> {
  toJSON(): JSONSchema
  parse(value: unknown): I
}

export type ModDefinition<I> = {
  name: string
  description: string
  /** Add an explicit Run button for empty input. Return text, rows for a table, or JSON. */
  panel?: { title: string }
  input?: InputSchema<I>
  can?: Capability[]
  requires?: Record<string, string>
  run(input: I, cd: ContextDrop): unknown | Promise<unknown>
}

export function mod<I>(definition: ModDefinition<I>): ModDefinition<I> {
  return definition
}

// A small schema builder: validates input and describes it as JSON Schema, so the CLI can turn flags
// into input and agents see each mod as a typed tool.

type JSONSchema = Record<string, unknown>

export class Schema<T> {
  constructor(
    readonly check: (value: unknown, path: string) => T,
    readonly json: JSONSchema,
    readonly isOptional = false,
    readonly fallback?: unknown,
  ) {}

  parse(value: unknown, path = "input"): T {
    if (value === undefined) {
      if (this.fallback !== undefined) return structuredClone(this.fallback) as T
      if (this.isOptional) return undefined as T
      throw new Error(`${path} is required`)
    }
    return this.check(value, path)
  }

  optional(): Schema<T | undefined> {
    return new Schema<T | undefined>(this.check, this.json, true, this.fallback)
  }

  default(value: T): Schema<T> {
    return new Schema<T>(this.check, { ...this.json, default: value }, true, value)
  }

  describe(description: string): Schema<T> {
    return new Schema<T>(this.check, { ...this.json, description }, this.isOptional, this.fallback)
  }

  toJSON(): JSONSchema {
    return this.json
  }
}

function fail(path: string, want: string, value: unknown): never {
  throw new Error(`${path} must be ${want}, got ${JSON.stringify(value)}`)
}

export const z = {
  string: () => new Schema<string>((v, p) => (typeof v === "string" ? v : fail(p, "a string", v)), { type: "string" }),
  number: () => new Schema<number>((v, p) => (typeof v === "number" && Number.isFinite(v) ? v : fail(p, "a number", v)), { type: "number" }),
  boolean: () => new Schema<boolean>((v, p) => (typeof v === "boolean" ? v : fail(p, "true or false", v)), { type: "boolean" }),
  any: () => new Schema<unknown>((v) => v, {}),
  enum: <const V extends readonly string[]>(values: V) =>
    new Schema<V[number]>((v, p) => ((values as readonly unknown[]).includes(v) ? (v as V[number]) : fail(p, `one of ${values.join(", ")}`, v)), {
      type: "string",
      enum: [...values],
    }),
  array: <T>(item: Schema<T>) =>
    new Schema<T[]>((v, p) => (Array.isArray(v) ? v.map((x, i) => item.parse(x, `${p}[${i}]`)) : fail(p, "an array", v)), {
      type: "array",
      items: item.toJSON(),
    }),
  object: <S extends Record<string, Schema<unknown>>>(shape: S) =>
    new Schema<{ [K in keyof S]: S[K] extends Schema<infer T> ? T : never }>(
      (v, p) => {
        if (typeof v !== "object" || v === null || Array.isArray(v)) fail(p, "an object", v)
        const out: Record<string, unknown> = {}
        for (const [k, s] of Object.entries(shape)) {
          const parsed = s.parse((v as Record<string, unknown>)[k], `${p}.${k}`)
          if (parsed !== undefined) out[k] = parsed
        }
        return out as { [K in keyof S]: S[K] extends Schema<infer T> ? T : never }
      },
      {
        type: "object",
        properties: Object.fromEntries(Object.entries(shape).map(([k, s]) => [k, s.toJSON()])),
        required: Object.entries(shape).filter(([, s]) => !s.isOptional).map(([k]) => k),
      },
    ),
}
