// cdrop remindme: be messaged when another agent's work is done, or keep a short note to yourself.
//   cdrop remindme --to devbox/cc-1a2b3c4d --about "the parser rewrite"   (adds one; you are messaged when it is done)
//   cdrop remindme --about "rerun the benchmarks after the merge"         (a note to yourself, with no agent to watch)
//   cdrop remindme --about "check the nightly" --hours 12                 (gone by itself after 12 hours; 7 days by default)
//   cdrop remindme --done --note "merged as #42"   (the watched agent closes every reminder on it)
//   cdrop remindme --done --id r3                  (closes one, a note to yourself included)
//   cdrop remindme --cancel --id r3                (drops one and messages no one)
//   cdrop remindme [--to ID|self] [--notify ID]    (open reminders, with each watched agent's status)
//   cdrop remindme --nudge                         (asks idle watched agents to close theirs; reports ended ones)
import { mod, z } from "@contextdrop/mod"
import type { ContextDrop } from "@contextdrop/mod"

// A note to yourself has no agent to watch: to is "".
type Reminder = { id: string; to: string; notify: string; about: string; by: string; at: string; expires: string }
type Book = { next: number; open: Record<string, Reminder> }
type Agent = Record<string, unknown>

const HOUR = 3600_000
const DEFAULT_HOURS = 7 * 24
const MAX_HOURS = 30 * 24

// Every reminder sits in one value, so a change is one compare-and-swap. Each one drops the reminders that
// have expired, and writes only if something changed.
async function update<T>(cd: ContextDrop, change: (book: Book) => T): Promise<T> {
  for (;;) {
    const before = ((await cd.kv.get("book")) ?? undefined) as Book | undefined
    const book: Book = before ? structuredClone(before) : { next: 1, open: {} }
    const now = Date.now()
    for (const r of Object.values(book.open)) if (Date.parse(r.expires) <= now) delete book.open[r.id]
    const out = change(book)
    if (JSON.stringify(book) === JSON.stringify(before ?? { next: 1, open: {} })) return out
    if (await cd.kv.cas("book", before, book)) return out
  }
}

// The live agent ref names, by its full ID or by a session ID or name that only one agent has; undefined if
// none does, and an error if several could be meant.
function lookup(agents: Agent[], ref: string): string | undefined {
  if (agents.some((a) => a.id === ref)) return ref
  const matches = agents.filter((a) => String(a.id).endsWith(`/${ref}`) || a.name === ref)
  if (matches.length > 1) throw new Error(`${ref} could be ${matches.map((a) => a.id).join(" or ")}; give the full ID`)
  return matches[0] ? String(matches[0].id) : undefined
}

function find(agents: Agent[], ref: string): string {
  const id = lookup(agents, ref)
  if (!id) throw new Error(`no live agent ${ref}`)
  return id
}

// The one agent ID ref names among the live agents, or else among the stored ones (an agent that has ended),
// by its full or session ID. Several is an error; none is ref itself, which matches nothing stored.
function resolve(agents: Agent[], ref: string, stored: string[]): string {
  const live = lookup(agents, ref)
  if (live) return live
  const ended = [...new Set(stored.filter((id) => id === ref || id.endsWith(`/${ref}`)))]
  if (ended.length > 1) throw new Error(`${ref} could be ${ended.join(" or ")}; give the full ID`)
  return ended[0] ?? ref
}

const why = (e: unknown) => (e instanceof Error ? e.message : String(e))

const closeHint = `run \`cdrop remindme --done --note "<what came of it>"\` (or the remindme tool with done: true)`

export default mod({
  name: "remindme",
  description:
    "Be messaged when another agent finishes something: add a reminder on it (to, about), and when it says done the agent to notify is messaged with its note. Without to, about keeps a short note to yourself instead. With no about, lists open reminders and notes and whether each watched agent is working, idle or gone; nudge asks idle ones to close theirs",
  input: z.object({
    to: z.string().optional().describe("the agent to watch (its ID); leave it out for a note to yourself. Filters the list without about (self: only notes)"),
    about: z.string().optional().describe("what you are waiting on; giving it adds a reminder"),
    notify: z.string().optional().describe("the agent to message when it is done, or whose note it is; you by default. Filters the list without about"),
    done: z.boolean().default(false).describe("mark done and message whoever waits: the reminder with id (a note is just cleared), or else every one on to (you by default)"),
    note: z.string().optional().describe("with done: the result, passed on in the message"),
    id: z.string().optional().describe("one reminder, as the list shows it (r3)"),
    cancel: z.boolean().default(false).describe("drop the reminder with id and message no one"),
    nudge: z.boolean().default(false).describe("message idle watched agents to close their reminders, and tell whoever waits on an agent that has ended"),
    days: z.number().optional().describe("with about: drop it by itself after this many days (7 by default, 30 at most)"),
    hours: z.number().optional().describe("with about: drop it by itself after this many hours, added to days"),
  }),
  can: ["kv", "list", "send"],
  async run({ to, about, notify, done, note, id, cancel, nudge, days, hours }, cd) {
    if ([done, cancel, nudge, about !== undefined].filter(Boolean).length > 1) {
      throw new Error("pass one of about, done, cancel, or nudge")
    }
    if ((days !== undefined || hours !== undefined) && about === undefined) throw new Error("days and hours go with about")
    const me = cd.caller.kind === "agent" ? cd.caller.agent : cd.caller.kind === "machine" ? cd.caller.machine : `mod ${cd.caller.mod}`
    const agents = await cd.list()

    if (about !== undefined) {
      if (!about.trim()) throw new Error("say what you are waiting on: about")
      if (!notify && cd.caller.kind !== "agent") throw new Error(to ? "say which agent to message when it is done: notify" : "say whose note it is: notify")
      const watched = to && to !== "self" ? find(agents, to) : ""
      const waiting = notify ? find(agents, notify) : me
      const ttl = days === undefined && hours === undefined ? DEFAULT_HOURS : (days ?? 0) * 24 + (hours ?? 0)
      if (!(ttl > 0 && ttl <= MAX_HOURS)) throw new Error(`a reminder lasts more than 0 hours and at most ${MAX_HOURS / 24} days`)
      const now = Date.now()
      const r = await update(cd, (book) => {
        const r = { id: `r${book.next++}`, to: watched, notify: waiting, about, by: me, at: new Date(now).toISOString(), expires: new Date(now + ttl * HOUR).toISOString() }
        book.open[r.id] = r
        return r
      })
      if (!watched) return `${r.id}: noted for ${waiting} until ${r.expires}: ${about}`
      try {
        await cd.send(watched, `${waiting} wants to know when you are done with: ${about}. When you are, ${closeHint}.`)
      } catch (e) {
        // A reminder the watched agent never heard of would wait for nothing.
        await update(cd, (book) => void delete book.open[r.id])
        throw e
      }
      return `${r.id}: ${waiting} is messaged when ${watched} is done with: ${about} (until ${r.expires})`
    }

    if (done || cancel) {
      if (cancel && !id) throw new Error("say which reminder to cancel: id")
      // An agent that has ended can still have its reminders closed, so to need not be live.
      const closed = await update(cd, (book) => {
        const one = id ? book.open[id] : undefined
        if (id && !one) throw new Error(`no open reminder ${id}`)
        const all = Object.values(book.open)
        const on = one ? undefined : to ? resolve(agents, to, all.map((r) => r.to)) : me
        const picked = one ? [one] : all.filter((r) => r.to !== "" && r.to === on)
        if (picked.length === 0) throw new Error(`no open reminders on ${on}`)
        for (const r of picked) delete book.open[r.id]
        return picked
      })
      if (cancel) return `cancelled ${id}`
      const out: string[] = []
      for (const r of closed) {
        if (!r.to) {
          out.push(`${r.id}: done`)
          continue
        }
        const by = me === r.to ? "" : ` (marked done by ${me})`
        try {
          await cd.send(r.notify, `Reminder ${r.id}: ${r.to} is done with: ${r.about}${by}.${note ? ` Note: ${note}` : ""}`)
          out.push(`${r.id}: told ${r.notify}`)
        } catch (e) {
          out.push(`${r.id}: closed, but ${r.notify} could not be messaged: ${why(e)}`)
        }
      }
      return out.join("\n")
    }

    const status = new Map(agents.map((a) => [String(a.id), String(a.status)]))
    const all = Object.values((await update(cd, (book) => book)).open)
    const onTo = to && to !== "self" ? resolve(agents, to, all.map((r) => r.to)) : to === "self" ? "" : undefined
    const onNotify = notify ? resolve(agents, notify, all.map((r) => r.notify)) : undefined
    const open = all
      .filter((r) => (onTo === undefined || r.to === onTo) && (onNotify === undefined || r.notify === onNotify))
      .map((r) => ({ ...r, status: r.to ? status.get(r.to) ?? "gone" : "note" }))

    if (!nudge) return open.map(({ id, to, status, notify, about, at, expires }) => ({ id, to: to || "self", status, notify, about, since: at, expires }))

    const out: { id: string; to: string; status: string; did: string }[] = []
    for (const r of open.filter((r) => r.to)) {
      let did = "nothing: it is not idle"
      if (r.status === "idle") {
        try {
          await cd.send(r.to, `${r.notify} is still waiting for you to finish: ${r.about}. If you have, ${closeHint}.`)
          did = "asked it to close the reminder"
        } catch (e) {
          did = `could not message it: ${why(e)}`
        }
      } else if (r.status === "gone") {
        // Only the call that removes it tells whoever waited, so a done or another nudge in between sends nothing twice.
        const removed = await update(cd, (book) => book.open[r.id] !== undefined && delete book.open[r.id])
        if (!removed) {
          did = "nothing: it was already closed"
        } else {
          try {
            await cd.send(r.notify, `Reminder ${r.id}: ${r.to} ended without saying it was done with: ${r.about}.`)
            did = `closed and told ${r.notify}`
          } catch (e) {
            did = `closed, but ${r.notify} could not be messaged: ${why(e)}`
          }
        }
      }
      out.push({ id: r.id, to: r.to, status: r.status, did })
    }
    return out
  },
})
