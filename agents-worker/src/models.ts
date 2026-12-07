// The model an agent thinks with. The key comes with each request and is held for that request only: the
// worker serves many orgs, so none can come from its environment.
import * as ai from "@earendil-works/pi-ai";
import type { Model } from "./types.ts";

const PROVIDERS: Record<string, string> = {
	anthropic: "ANTHROPIC_API_KEY",
	openai: "OPENAI_API_KEY",
	google: "GEMINI_API_KEY",
	openrouter: "OPENROUTER_API_KEY",
};

// selection is the model as pi-durable's agent choices name it.
export const selection = ({ provider, model }: Model) => ({ provider, modelId: model });

export async function openModels({ provider, model, base_url }: Model, key: string) {
	if (provider === "custom") {
		if (!base_url) throw new Error("a custom model needs a base URL");
		// Any OpenAI-compatible endpoint the org or the server named.
		const models = ai.createModels();
		const { openAICompletionsApi } = await import("@earendil-works/pi-ai/api/openai-completions.lazy");
		models.setProvider(
			ai.createProvider({
				id: provider,
				name: "Custom",
				baseUrl: base_url,
				auth: {
					apiKey: {
						name: "Model key",
						resolve: async () => ({ auth: { apiKey: key }, source: "request" }),
					},
				},
				models: [
					{
						id: model,
						name: model,
						api: "openai-completions",
						provider,
						baseUrl: base_url,
						reasoning: false,
						input: ["text"],
						cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
						contextWindow: 200000,
						maxTokens: 16384,
					},
				],
				api: openAICompletionsApi(),
			}),
		);
		return models;
	}
	const env = PROVIDERS[provider];
	if (!env) throw new Error(`no such provider: ${provider}`);
	// One of pi-ai's own providers, which reads its key from the environment it is given.
	const models = ai.createModels({
		authContext: { env: async (name) => (name === env ? key : undefined), fileExists: async () => false },
	});
	const mod = await import(`@earendil-works/pi-ai/providers/${provider}`);
	models.setProvider(mod[`${provider}Provider`]());
	return models;
}
