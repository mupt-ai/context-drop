// The model an agent thinks with. The key comes with each request and is held for that request only: the worker serves
// many orgs, so none can come from its environment.
import { createModels, createProvider, type Models } from "@earendil-works/pi-ai";
import { openAICompletionsApi } from "@earendil-works/pi-ai/api/openai-completions.lazy";
import { anthropicProvider } from "@earendil-works/pi-ai/providers/anthropic";
import { googleProvider } from "@earendil-works/pi-ai/providers/google";
import { metaProvider } from "@earendil-works/pi-ai/providers/meta";
import { openaiProvider } from "@earendil-works/pi-ai/providers/openai";
import { openrouterProvider } from "@earendil-works/pi-ai/providers/openrouter";
import { xaiProvider } from "@earendil-works/pi-ai/providers/xai";
import type { Model } from "./types.ts";

// pi-ai's own providers, each with the environment variable it reads its key from.
const PROVIDERS = {
	anthropic: [anthropicProvider, "ANTHROPIC_API_KEY"],
	openai: [openaiProvider, "OPENAI_API_KEY"],
	google: [googleProvider, "GEMINI_API_KEY"],
	xai: [xaiProvider, "XAI_API_KEY"],
	meta: [metaProvider, "META_API_KEY"],
	openrouter: [openrouterProvider, "OPENROUTER_API_KEY"],
} as const;

// selection is the model as pi-durable's agent choices name it.
export const selection = ({ provider, model }: Model) => ({ provider, modelId: model });

export function openModels({ provider, model, base_url }: Model, key: string): Models {
	if (provider === "custom") {
		// Any OpenAI-compatible endpoint the org or the server named.
		if (!base_url) throw new Error("a custom model needs a base URL");
		const models = createModels();
		models.setProvider(
			createProvider({
				id: provider,
				name: "Custom",
				baseUrl: base_url,
				auth: { apiKey: { name: "Model key", resolve: async () => ({ auth: { apiKey: key }, source: "request" }) } },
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
	if (!(provider in PROVIDERS)) throw new Error(`no such provider: ${provider}`);
	const [make, env] = PROVIDERS[provider as keyof typeof PROVIDERS];
	const models = createModels({ authContext: { env: async (name) => (name === env ? key : undefined), fileExists: async () => false } });
	models.setProvider(make());
	return models;
}
