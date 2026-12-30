// Runs one mod call. The server writes an entry file that imports the mod and this runner, then passes
// the call on stdin. The result is the last line on stdout; the mod's own console output goes to stderr.

import type { ContextDrop, ModDefinition } from "./mod.ts"

type Invocation = {
  mode: "describe" | "run"
  input?: Record<string, unknown>
  caller?: ContextDrop["caller"]
  api?: { base: string; kv_base?: string; org: string; token: string }
}

const out = (v: unknown) => Deno.stdout.writeSync(new TextEncoder().encode("\n" + JSON.stringify(v) + "\n"))
for (const level of ["log", "info", "warn", "error", "debug"] as const) {
  console[level] = (...args: unknown[]) =>
    Deno.stderr.writeSync(new TextEncoder().encode(args.map((a) => (typeof a === "string" ? a : Deno.inspect(a))).join(" ") + "\n"))
}

function client(inv: Invocation): ContextDrop {
  const api = inv.api!
  async function postTo(base: string, path: string, body: unknown) {
    const r = await fetch(`${base}/v1/${api.org}/${path}`, {
      method: "POST",
      headers: { authorization: `Bearer ${api.token}`, "content-type": "application/json" },
      body: JSON.stringify(body ?? {}),
    })
    const data = await r.json().catch(() => ({}))
    if (!r.ok) throw new Error(data?.error?.message ?? `${path} failed: HTTP ${r.status}`)
    return data
  }
  const post = (path: string, body: unknown) => postTo(api.base, path, body)
  const kvPost = (body: unknown) => postTo(api.kv_base || api.base, "kv", body)
  const ext = (name: string) => ({
    call: <T = Record<string, unknown>>(method: string, input: Record<string, unknown> = {}) =>
      post(`ext/${encodeURIComponent(name)}/${encodeURIComponent(method)}`, input) as Promise<T>,
  })
  return {
    caller: inv.caller!,
    list: (selector = {}) => post("list", selector),
    read: (id, options = {}) => post("read", { id, ...options }),
    send: (target, text) =>
      post(
        "send",
        typeof target === "string" && /^(#|@|[a-z][a-z0-9]*:)/.test(target)
          ? { to: target, text }
          : { target: typeof target === "string" ? { id: target } : target, text },
      ),
    ext: ext as ContextDrop["ext"],
    call: async (name, input = {}) => (await post(`mods/${name}/call`, { input })).output,
    kv: {
      get: async (key) => (await kvPost({ op: "get", key })).value,
      set: async (key, value, options = {}) => void (await kvPost({ op: "set", key, value, ttl: options.ttl })),
      cas: async (key, expected, value, options = {}) => (await kvPost({ op: "cas", key, expected, value, ttl: options.ttl })).written,
      list: async (prefix = "", { after, reverse, limit = 100 } = {}) => {
        const entries: { key: string; value: unknown }[] = []
        for (;;) {
          const page = await kvPost({ op: "list", prefix, after, reverse, limit: limit - entries.length })
          entries.push(...page.entries)
          if (!page.more) return entries
          after = entries[entries.length - 1].key
        }
      },
    },
  }
}

export async function main(def: ModDefinition<unknown>) {
  const inv: Invocation = JSON.parse(await new Response(Deno.stdin.readable).text())
  try {
    if (!def || typeof def.run !== "function" || typeof def.name !== "string") {
      throw new Error("the file must `export default mod({ name, description, run, ... })`")
    }
    if (inv.mode === "describe") {
      if (def.panel !== undefined && typeof def.panel?.title !== "string") {
        throw new Error('panel must be { title: "..." }')
      }
      out({
        ok: true,
        output: {
          name: def.name,
          panel: def.panel,
          description: def.description ?? "",
          input: def.input ? def.input.toJSON() : { type: "object", properties: {}, required: [] },
          can: def.can ?? [],
          requires: def.requires ?? {},
        },
      })
      return
    }
    const input = def.input ? def.input.parse(inv.input ?? {}) : inv.input ?? {}
    const result = await def.run(input, client(inv))
    out({ ok: true, output: result === undefined ? null : result })
  } catch (e) {
    out({ ok: false, error: e instanceof Error ? e.message : String(e) })
  }
}
