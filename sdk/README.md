# Cloud Pi Sessions

The Bun/TypeScript entry point is the repository root package `@mupt-ai/context-drop`. Pin a reviewed Git commit. No npm release is required.

Supply a trusted transport accepting a Web Request and returning a Response. Tests inject fixtures. Passing fetch connects to the configured server and can incur charges. Keep the Start key on the controller.

```ts
import { createContextDrop, type Transport } from "@mupt-ai/context-drop";

async function example(origin: string, key: string, transport: Transport) {
  const client = createContextDrop({ origin, key, transport, maxAgents: 1, maxSandboxes: 1 });
  return client.run("Summarize the plan", async session => {
    await session.prompt("Use one paragraph");
    for await (const event of session.subscribe()) {
      if (event.type === "error") throw new Error("Pi failed");
      if (event.type === "message" && event.from === "self") return event.text;
    }
  });
}
```

Each run starts one cloud Pi member without a repository grant. The initial prompt goes to members, follow-ups use steer and subscribe polls the latest transcript page then follows event IDs. Pass a saved event ID to resume. Decide when to stop reading in your callback. A self message may be intermediate. Use a deadline and await session.abort() to cancel local reads and request Escape. Escape is best effort. Returning or throwing always requests permanent deletion of the validated member. A failed stop rejects the run. A lost start response can require manual reconciliation in the owner console.

Await session.child(prompt, callback) for separate work. Every attempt including nested and concurrent calls consumes one agent and one sandbox from this client for its lifetime. Children have independent cancellation and cleanup. These limits cover launches through the client only. Deny independent launch permissions in the guest and enforce tenant quotas on the server. See [Cloud Pi](../cloud/README.md) for the guest trust boundary. A cloud machine name check cannot establish isolation.

Run `bun install --frozen-lockfile`, `bun run typecheck` and `bun test ./sdk` at the root. Tests use simulated member responses.
