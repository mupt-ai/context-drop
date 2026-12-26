import { verifyKey } from "@mupt-ai/dari-gateway/keys";
import { DARI_ROUTER } from "./models.ts";
import type { CheckRequest } from "./types.ts";

/** A catalog/auth probe for the vault, not an inference request. Never follow redirects with a saved key. */
export async function checkSavedKey({ model, key }: CheckRequest, request: typeof fetch = fetch) {
	const { provider, base_url } = model;
	const baseUrl = base_url || (provider === "dari" ? DARI_ROUTER : "");
	const result = await verifyKey(provider, key, {
		...(baseUrl ? { endpoint: { baseUrl } } : {}),
		fetch: (input, init) => request(input, { ...init, redirect: "error" }),
	});
	if (!result.ok) return { failed: "The provider did not accept that API key.", checked: false };
	return { checked: result.checked };
}
