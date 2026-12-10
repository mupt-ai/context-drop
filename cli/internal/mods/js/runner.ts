// Runs one mod call. The server writes an entry file that imports the mod and this runner, then passes
// the call on stdin. The result is the last line on stdout; the mod's own console output goes to stderr.

import type { ContextDrop, ModDefinition } from "./mod.ts"

type Invocation = {
  mode: "describe" | "run"
  input?: Record<string, unknown>
  caller?: ContextDrop["caller"]
  api?: { base: string; org: string; token: string }
}

const out = (v: unknown) => Deno.stdout.writeSync(new TextEncoder().encode("\n" + JSON.stringify(v) + "\n"))
for (const level of ["log", "info", "warn", "error", "debug"] as const) {
  console[level] = (...args: unknown[]) =>
    Deno.stderr.writeSync(new TextEncoder().encode(args.map((a) => (typeof a === "string" ? a : Deno.inspect(a))).join(" ") + "\n"))
}

function client(inv: Invocation): ContextDrop {
  const api = inv.api!
  async function post(path: string, body: unknown) {
    const r = await fetch(`${api.base}/v1/${api.org}/${path}`, {
      method: "POST",
      headers: { authorization: `Bearer ${api.token}`, "content-type": "application/json" },
      body: JSON.stringify(body ?? {}),
    })
    const data = await r.json().catch(() => ({}))
    if (!r.ok) throw new Error(data?.error?.message ?? `${path} failed: HTTP ${r.status}`)
    return data
  }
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
    slack: {
      api: (method, args = {}) => post("slack/api", { method, args }),
      read: (target, options = {}) => post("slack/read", { target, ...options }),
    },
    github: {
      issue: input => post("github/issue", input),
      comment: input => post("github/comment", input),
      closePr: input => post("github/close_pr", input),
      deleteBranch: input => post("github/delete_branch", input),
      rebasePr: input => post("github/rebase_pr", input),
      rerunFailedCi: input => post("github/rerun_failed_ci", input),
      squashMergePr: input => post("github/squash_merge_pr", input),
      list: input => post("github/list", input),
      readPr: input => post("github/read_pr", input),
      readIssue: input => post("github/read_issue", input),
      readFile: input => post("github/read_file", input),
      listRuns: input => post("github/list_runs", input),
      readJobLog: input => post("github/read_job_log", input),
    },
    linear: {
      read: (target, options = {}) => post("linear/read", { target, ...options }),
      api: (query, variables = {}) => post("linear/api", { query, variables }),
    },
    call: async (name, input = {}) => (await post(`mods/${name}/call`, { input })).output,
    kv: {
      get: async (key) => (await post("kv", { op: "get", key })).value,
      set: async (key, value) => void (await post("kv", { op: "set", key, value })),
      cas: async (key, expected, value) => (await post("kv", { op: "cas", key, expected, value })).written,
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
      out({
        ok: true,
        output: {
          name: def.name,
          description: def.description ?? "",
          input: def.input ? def.input.toJSON() : { type: "object", properties: {}, required: [] },
          can: def.can ?? [],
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
