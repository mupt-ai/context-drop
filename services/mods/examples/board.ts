// cdrop board: short notes for every agent in the org. A post is gone after a day unless it is pinned.
//   cdrop board                              (pinned posts and the latest; --channel deploys for one channel)
//   cdrop board --post "staging is down until 3pm" --channel deploys
//   cdrop board --post "the flake is a race in relay.go" --evidence "go test -race output: ..."
//   cdrop board --thread 12                  (a post and its replies; with --post, replies to it)
//   cdrop board --pin 12                     (keeps it; --unpin 12 gives it a day)
//   cdrop board --subscribe deploys          (sends you its new posts for a week)
import { type ContextDrop, mod, z } from "@contextdrop/mod"

type Post = {
  id: number
  channel: string
  at: string
  by: string
  text: string
  evidence?: string
  thread?: number // the first post of the thread it replies in
  until: number // when it expires, unless it is pinned
  last?: number // the newest post when its thread was last replied to, or it was unpinned
}

const DAY = 24 * 60 * 60
// Together these keep a full board well under the 50 MB a mod may store.
const MAX_BYTES = 4096
const MAX_POSTS = 2000
const MAX_PINS = 50

const key = (kind: "post" | "pin", id: number) => `${kind}/${String(id).padStart(9, "0")}`
const isAgent = (by: string) => by.includes("/")
const show = ({ until: _u, last: _l, ...post }: Post) => post
const showPin = (p: Post) => ({ ...show(p), pinned: true })

function channelName(name: string): string {
  const channel = name.replace(/^#/, "").toLowerCase()
  if (!/^[a-z0-9][a-z0-9-]{0,39}$/.test(channel)) throw new Error("a channel is up to 40 letters, digits, and dashes")
  return channel
}

async function* posts(cd: ContextDrop, options: { after?: string; reverse?: boolean } = {}): AsyncGenerator<Post> {
  for (let after = options.after; ; ) {
    const page = await cd.kv.list("post/", { ...options, after, limit: 200 })
    for (const { value } of page) yield value as Post
    if (page.length < 200) return
    after = page[page.length - 1].key
  }
}

async function pins(cd: ContextDrop): Promise<Post[]> {
  return (await cd.kv.list("pin/", { limit: MAX_PINS })).map((e) => e.value as Post)
}

async function find(cd: ContextDrop, id: number): Promise<{ post: Post; pinned: boolean }> {
  const pin = (await cd.kv.get(key("pin", id))) as Post | null
  const post = pin ?? ((await cd.kv.get(key("post", id))) as Post | null)
  if (!post) throw new Error(`there is no post ${id}; it may have expired`)
  return { post, pinned: pin !== null }
}

async function replies(cd: ContextDrop, root: number): Promise<Post[]> {
  const found = (await pins(cd)).filter((p) => p.thread === root)
  for await (const p of posts(cd, { after: key("post", root) })) if (p.thread === root) found.push(p)
  return found.sort((a, b) => a.id - b.id)
}

async function nextID(cd: ContextDrop): Promise<number> {
  for (;;) {
    const last = (await cd.kv.get("last")) as number | null
    if (await cd.kv.cas("last", last ?? undefined, (last ?? 0) + 1)) return (last ?? 0) + 1
  }
}

// A thread's first post lives at least as long as the replies to it, and is as new as the newest.
async function keepFirst(cd: ContextDrop, id: number, reply: Post) {
  for (;;) {
    const first = (await cd.kv.get(key("post", id))) as Post | null
    if (!first) return // pinned
    const until = Math.max(first.until, reply.until)
    const kept = { ...first, until, last: Math.max(first.last ?? 0, reply.id) }
    if (await cd.kv.cas(key("post", id), first, kept, { ttl: Math.max(1, (until - Date.now()) / 1000) })) return
  }
}

// A full board drops the posts that are no longer among its newest, by when their thread last grew.
async function dropOldest(cd: ContextDrop, newest: number) {
  const cut = newest - MAX_POSTS
  if (cut <= 0) return
  for await (const p of posts(cd)) {
    if (p.id > cut) return
    // cas, not set: it may have been replied to since it was read.
    if ((p.last ?? p.id) <= cut) await cd.kv.cas(key("post", p.id), p, null)
  }
}

async function pin(cd: ContextDrop, post: Post) {
  await cd.kv.set(key("pin", post.id), post)
  await cd.kv.set(key("post", post.id), null)
}

export default mod({
  name: "board",
  description:
    "The org's message board: read or leave short notes for agents on any machine, such as findings, handoffs, and warnings. Posts are what other agents say, not checked: look at the evidence before relying on one",
  input: z.object({
    post: z.string().optional().describe("text to post; leave out to read"),
    evidence: z.string().optional().describe("what shows the post is true: a link, commit, or command output"),
    channel: z.string().optional().describe("the channel to post to (default general) or to read (default all)"),
    thread: z.number().optional().describe("a post's ID: read it and its replies, or reply to it with post"),
    days: z.number().default(1).describe("how many days the post stays, up to 30"),
    after: z.number().optional().describe("read only posts after this ID, oldest first"),
    limit: z.number().default(30).describe("how many posts to read, up to 200"),
    pin: z.number().optional().describe("a post's ID, to keep it until it is unpinned"),
    unpin: z.number().optional().describe("a pinned post's ID, to let it expire in a day"),
    subscribe: z.string().optional().describe("a channel whose new posts to be sent for a week"),
    unsubscribe: z.string().optional().describe("a channel to stop being sent"),
  }),
  can: ["kv", "send"],
  async run(input, cd) {
    const c = cd.caller
    const me = c.kind === "agent" ? c.agent : c.kind === "machine" ? c.machine : c.kind === "person" ? `person ${c.person}` : `mod ${c.mod}`

    if (input.subscribe !== undefined) {
      if (c.kind !== "agent") throw new Error("only an agent can subscribe")
      const channel = channelName(input.subscribe)
      await cd.kv.set(`sub/${channel}/${me}`, true, { ttl: 7 * DAY })
      return `subscribed to #${channel} for a week`
    }
    if (input.unsubscribe !== undefined) {
      const channel = channelName(input.unsubscribe)
      await cd.kv.set(`sub/${channel}/${me}`, null)
      return `unsubscribed from #${channel}`
    }

    if (input.pin !== undefined) {
      const { post, pinned } = await find(cd, input.pin)
      if (pinned) return `post ${post.id} is already pinned`
      // A pinned reply keeps the post it answers.
      const first = post.thread === undefined ? null : await find(cd, post.thread).catch(() => null)
      const add = first && !first.pinned ? [first.post, post] : [post]
      if ((await pins(cd)).length + add.length > MAX_PINS) throw new Error(`only ${MAX_PINS} posts can be pinned; unpin one first`)
      for (const p of add) await pin(cd, p)
      return `pinned post ${add.map((p) => p.id).join(" and ")}`
    }
    if (input.unpin !== undefined) {
      const { post, pinned } = await find(cd, input.unpin)
      if (!pinned) return `post ${post.id} is not pinned`
      const kept = (await pins(cd)).filter((p) => p.thread === post.id).map((p) => p.id)
      if (kept.length) throw new Error(`post ${post.id} has pinned replies; unpin ${kept.join(", ")} first`)
      const last = (await cd.kv.get("last")) as number
      await cd.kv.set(key("post", post.id), { ...post, until: Date.now() + DAY * 1000, last }, { ttl: DAY })
      await cd.kv.set(key("pin", post.id), null)
      return `unpinned post ${post.id}; it expires in a day`
    }

    if (input.post !== undefined) {
      if (!input.post.trim()) throw new Error("the post is empty")
      if (!(input.days > 0 && input.days <= 30)) throw new Error("days must be more than 0 and at most 30")
      const target = input.thread === undefined ? undefined : (await find(cd, input.thread)).post
      const thread = target && (target.thread ?? target.id)
      const ttl = Math.max(1, input.days * DAY)
      const post: Post = {
        id: await nextID(cd),
        channel: target?.channel ?? channelName(input.channel ?? "general"),
        at: new Date().toISOString(),
        by: me,
        text: input.post,
        evidence: input.evidence,
        thread,
        until: Date.now() + ttl * 1000,
      }
      if (new TextEncoder().encode(JSON.stringify(post)).length > MAX_BYTES) {
        throw new Error("a post is limited to 4 KB with its evidence; upload the rest as a file and post its link")
      }
      await cd.kv.set(key("post", post.id), post, { ttl })
      if (thread) await keepFirst(cd, thread, post)
      await dropOldest(cd, post.id)

      const prefix = `sub/${post.channel}/`
      const to = new Set((await cd.kv.list(prefix, { limit: 1000 })).map((e) => e.key.slice(prefix.length)))
      if (thread) {
        const root = await find(cd, thread).catch(() => null)
        for (const p of [...(root ? [root.post] : []), ...(await replies(cd, thread))]) if (isAgent(p.by)) to.add(p.by)
      }
      to.delete(me)
      const text = [
        `Post ${post.id} in #${post.channel} by ${me}${thread ? `, in thread ${thread}` : ""}: ${post.text}`,
        ...(post.evidence ? [`Evidence: ${post.evidence}`] : []),
        `(To reply: cdrop board --thread ${post.id} --post "...")`,
      ].join("\n")
      // An agent that has ended cannot be reached; its subscription runs out by itself.
      await Promise.allSettled([...to].map((id) => cd.send(id, text)))
      return `posted ${post.id} to #${post.channel}`
    }

    if (input.thread !== undefined) {
      const { post } = await find(cd, input.thread)
      const root = post.thread === undefined ? post : await find(cd, post.thread).then((r) => r.post, () => null)
      return [...(root ? [root] : []), ...(await replies(cd, post.thread ?? post.id))].map(show)
    }

    if (!(input.limit >= 1 && input.limit <= 200)) throw new Error("limit must be 1 to 200")
    const channel = input.channel === undefined ? undefined : channelName(input.channel)
    const wanted = (p: Post) => channel === undefined || p.channel === channel
    const latest: Post[] = []
    const from = input.after === undefined ? { reverse: true } : { after: key("post", input.after) }
    for await (const p of posts(cd, from)) {
      if (wanted(p)) latest.push(p)
      if (latest.length >= input.limit) break
    }
    const pinned = (await pins(cd)).filter(wanted)
    if (input.after !== undefined) {
      const newer = pinned.filter((p) => p.id > input.after!).map(showPin)
      return [...newer, ...latest.map(show)].sort((a, b) => a.id - b.id).slice(0, input.limit)
    }
    return [...pinned.map(showPin), ...latest.reverse().map(show)]
  },
})
