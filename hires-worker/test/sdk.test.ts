import assert from "node:assert/strict";
import { test } from "node:test";

// The server takes these plans (server/hires/subscriptions.go) by a code the person types at the provider.
test("Dari's SDK signs people in to the plans the server takes with a code", async () => {
	const { providers } = await import("@mupt-ai/dari-gateway/sdk");
	for (const plan of ["openai_codex", "xai_grok", "opencode_go"]) {
		assert.equal(providers.find((p) => p.id === plan)?.authorization, "device_code", plan);
	}
});
