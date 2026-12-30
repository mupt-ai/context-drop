// Deploy this file, then open Morning briefing in the console and press Run.
import { mod, z } from "@contextdrop/mod"

export default mod({
  name: "briefing",
  description: "Show which agents are waiting for an answer or approval",
  panel: { title: "Morning briefing" },
  input: z.object({}),
  can: ["list"],
  async run(_, cd) {
    const agents = await cd.list()
    const blocked = agents.filter((agent) => agent.status === "blocked").map((agent) => String(agent.id)).sort()
    const lines = [`${blocked.length} of ${agents.length} agents waiting for input`, ...blocked.slice(0, 10)]
    if (blocked.length > 10) lines.push(`And ${blocked.length - 10} more`)
    return { lines }
  },
})
