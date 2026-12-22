import assert from "node:assert/strict";
import { test } from "node:test";

// The worker loads Dari's SDK by name when a subscription is first asked for (subscriptions.ts), so nothing but
// this says it is installed: without the package the worker lists no plans, and the server offers none.
test("Dari's SDK is installed, and signs people in to the plans the server takes with a code", async () => {
	const { providers } = (await import("@mupt-ai/dari-gateway/sdk")) as { providers: readonly { id: string; authorization: string }[] };
	for (const plan of ["openai_codex", "xai_grok", "opencode_go"]) {
		assert.equal(providers.find((p) => p.id === plan)?.authorization, "device_code", plan);
	}
});
