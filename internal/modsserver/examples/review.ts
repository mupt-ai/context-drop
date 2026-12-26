import { mod, z, type ContextDrop } from "@contextdrop/mod"

type Actor = { machine: string; agent?: string }
type Change = { action: "added" | "updated" | "resolved" | "withdrawn"; by: Actor; at: number }
type Payload = { ask: string; project: string; link: string; blocker: boolean }
type Item = Payload & {
  id: string
  from: Actor
  created: number
  updated: number
  status: "pending" | "resolved" | "withdrawn"
  changes: Change[]
}

const pendingLimit = 100
const closedLimit = 100
const historyLimit = 12
const closedLifetime = 30 * 86_400_000
const machineName = /^[a-z0-9][a-z0-9-]{0,62}$/
const itemID = /^[a-z0-9][a-z0-9._/-]{0,95}$/
const control = /[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u
const obviousSecret = /(?:\bBearer\s+\S|-----BEGIN |\b(?:gh[pousr]_|github_pat_|xox[baprs]-|sk-(?:proj-|live-)?|cd[xim]_|AKIA)[A-Za-z0-9_-]{12,})/

function actor({ caller }: ContextDrop): Actor {
  if (caller.kind === "mod" || !machineName.test(caller.machine)) {
    throw new Error("Review needs a direct call from a joined machine or hire.")
  }
  // The credential verifies the machine, not a session label supplied with the call.
  const agent = caller.kind === "agent" && caller.agent.startsWith(caller.machine + "/") &&
    /^[a-zA-Z0-9._-]{1,80}$/.test(caller.agent.slice(caller.machine.length + 1)) ? caller.agent : undefined
  return { machine: caller.machine, ...(agent ? { agent } : {}) }
}

function publicText(field: string, value: string | undefined, max: number) {
  const text = value?.trim()
  if (!text || text.length > max || control.test(value ?? "") || obviousSecret.test(text)) {
    throw new Error(`${field} must be a single public-safe line (1–${max} characters). Do not include secrets.`)
  }
  return text
}

function publicLink(value: string | undefined) {
  if (!value) return ""
  try {
    const text = publicText("Link", value, 280)
    const url = new URL(text)
    if (!text.startsWith("https://") || url.username || url.password || /[?#\\\s]/.test(text) ||
      obviousSecret.test(decodeURIComponent(url.pathname))) throw new Error()
    return url.href
  } catch {
    throw new Error("Use a public HTTPS link without credentials, a query, or a fragment.")
  }
}

function recent(items: Item[], now: number) {
  return items.filter((item) => item.status === "pending" || now - item.updated < closedLifetime)
}

function duration(ms: number) {
  const minutes = Math.floor(Math.max(ms, 0) / 60_000)
  if (!minutes) return "<1m"
  if (minutes < 60) return `${minutes}m`
  if (minutes < 1440) return `${Math.floor(minutes / 60)}h`
  return `${Math.floor(minutes / 1440)}d`
}

function view(item: Item, now: number) {
  const { changes: _changes, ...fields } = item
  return { ...fields, age: duration(now - item.created) }
}

function display(item: Item, now: number) {
  return `${item.blocker && item.status === "pending" ? "BLOCKER · " : ""}${item.id} · ${item.status} · ${duration(now - item.created)}\n` +
    `${item.project} · ${item.from.agent ?? item.from.machine}\n${item.ask}` + (item.link ? `\n${item.link}` : "")
}

export default mod({
  name: "review",
  description: "A public-safe human review queue, scoped to a reviewer machine. Queue status is never approval.",
  input: z.object({
    action: z.enum(["list", "put", "resolve", "withdraw", "history"]).default("list").describe("Queue operation"),
    reviewer: z.string().optional().describe("Reviewer machine (defaults to yours; foreign list/history are sent items only)"),
    id: z.string().optional().describe("Stable request key such as owner/repo/pr-42"),
    ask: z.string().optional().describe("One public-safe action or decision for the reviewer"),
    project: z.string().optional().describe("Public-safe project label"),
    link: z.string().optional().describe("Optional public HTTPS link, without credentials, query or fragment"),
    blocker: z.boolean().default(false).describe("Work cannot proceed without this action"),
    demo: z.boolean().default(false).describe("Use the separate, short-lived synthetic queue"),
    format: z.enum(["text", "json"]).default("text").describe("Output format"),
  }),
  can: ["kv"],
  async run(input, cd) {
    const who = actor(cd)
    const { action, id, format } = input
    const reviewer = input.reviewer ?? who.machine
    if (!machineName.test(reviewer)) throw new Error("Use the exact reviewer machine name from cdrop machines.")
    const own = reviewer === who.machine
    if (action === "resolve" && !own) throw new Error("Only the reviewer machine can resolve its requests.")
    if (action !== "list" && !(action === "history" && id === undefined) && (!id || !itemID.test(id))) {
      throw new Error("Supply a stable lowercase --id (letters, digits, dots, slashes, underscores or dashes).")
    }
    const key = `v1/${input.demo ? "demo" : "queue"}/${reviewer}`
    const now = Date.now()
    if (action === "list" || action === "history") {
      const items = recent((await cd.kv.get(key) as Item[] | undefined) ?? [], now)
        .filter((item) => own || item.from.machine === who.machine)
      if (action === "list") {
        const pending = items.filter((item) => item.status === "pending")
          .sort((a, b) => Number(b.blocker) - Number(a.blocker) || a.created - b.created || a.id.localeCompare(b.id))
        if (format === "json") return pending.map((item) => view(item, now))
        return pending.length ? pending.map((item) => display(item, now)).join("\n\n") : "No pending review requests."
      }
      if (id !== undefined) {
        const item = items.find((item) => item.id === id)
        if (!item) throw new Error("No accessible request with that ID.")
        if (format === "json") return { ...view(item, now), changes: item.changes }
        return [display(item, now), "", ...item.changes.map(({ at, by, action }) =>
          `${new Date(at).toISOString()} · ${action} · ${by.agent ?? by.machine}`)].join("\n")
      }
      const closed = items.filter((item) => item.status !== "pending").sort((a, b) => b.updated - a.updated)
      if (format === "json") return closed.map((item) => view(item, now))
      return closed.length ? closed.map((item) => display(item, now)).join("\n\n") : "No closed review requests in the last 30 days."
    }

    if (!id) throw new Error("Supply a request ID.")
    const payload: Payload | undefined = action === "put" ? {
      project: publicText("Project", input.project, 64),
      ask: publicText("Ask", input.ask, 220),
      link: publicLink(input.link),
      blocker: input.blocker,
    } : undefined
    for (let attempt = 0; attempt < 8; attempt++) {
      const before = await cd.kv.get(key) as Item[] | undefined
      const items = recent(before ?? [], now)
      const index = items.findIndex((item) => item.id === id)
      const prev = items[index]
      // Do not disclose another submitter's request or let a matching key overwrite it.
      if ((action === "put" || action === "withdraw") && prev && prev.from.machine !== who.machine) {
        throw new Error("No writable request with that ID.")
      }
      if (!prev && !payload) throw new Error("No writable request with that ID.")
      let next: Item
      let change: Change["action"]
      if (prev && prev.status !== "pending") {
        if (prev.status === (action === "resolve" ? "resolved" : action === "withdraw" ? "withdrawn" : "")) {
          return format === "json" ? view(prev, now) : display(prev, now)
        }
        throw new Error("This request is closed. Use a new ID for a new ask.")
      }
      if (payload) {
        if (!prev && items.filter((item) => item.status === "pending").length >= pendingLimit) {
          throw new Error("This queue has reached its 100-pending-request limit.")
        }
        if (prev && prev.project === payload.project && prev.ask === payload.ask && prev.link === payload.link && prev.blocker === payload.blocker) {
          return format === "json" ? view(prev, now) : display(prev, now)
        }
        change = prev ? "updated" : "added"
        next = { ...payload, id, from: prev?.from ?? who, created: prev?.created ?? now,
          updated: now, status: "pending", changes: [] }
      } else {
        const status = action === "resolve" ? "resolved" : "withdrawn"
        change = status
        next = { ...prev, status, updated: now }
      }
      next.changes = [...(prev?.changes ?? []), { action: change, at: now, by: who }].slice(-historyLimit)
      if (index < 0) items.push(next)
      else items[index] = next
      const retained = items.filter((item) => item.status === "pending").concat(
        items.filter((item) => item.status !== "pending").sort((a, b) => b.updated - a.updated).slice(0, closedLimit),
      )
      if (await cd.kv.cas(key, before, retained, input.demo ? { ttl: 3600 } : undefined)) {
        return format === "json" ? view(next, now) : display(next, now)
      }
    }
    throw new Error("The queue changed concurrently. Retry the same operation.")
  },
})
