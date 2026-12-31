import { mod, z } from "@contextdrop/mod"

export default mod({
  name: "route-issue",
  description: "Choose a queue and hand an issue to the tracker",
  input: z.object({ issue: z.string(), finding: z.string(), agent: z.string() }),
  can: ["call", "read", "tracker"],
  async run({ issue, finding, agent }, cd) {
    const decision = await cd.call("base:ask", {
      id: agent,
      question: "Which queue handles " + finding + "?",
    }) as { answer: string }
    return cd.ext("tracker").call("file", { issue, finding, queue: decision.answer })
  },
})
