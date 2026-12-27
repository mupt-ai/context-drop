// Model resolution. Keys arrive per request and are never read from worker env.
import { createModels, createProvider, type Models } from "@earendil-works/pi-ai";
import { openAICompletionsApi } from "@earendil-works/pi-ai/api/openai-completions.lazy";
import { anthropicProvider } from "@earendil-works/pi-ai/providers/anthropic";
import { googleProvider } from "@earendil-works/pi-ai/providers/google";
import { metaProvider } from "@earendil-works/pi-ai/providers/meta";
import { openaiProvider } from "@earendil-works/pi-ai/providers/openai";
import { openrouterProvider } from "@earendil-works/pi-ai/providers/openrouter";
import { vercelAIGatewayProvider } from "@earendil-works/pi-ai/providers/vercel-ai-gateway";
import { xaiProvider } from "@earendil-works/pi-ai/providers/xai";
import { SUBSCRIPTION, SUBSCRIPTION_URL, served } from "./subscriptions.ts";
import type { Model } from "./types.ts";

const PROVIDERS = {
	anthropic: [anthropicProvider, "ANTHROPIC_API_KEY"],
	openai: [openaiProvider, "OPENAI_API_KEY"],
	google: [googleProvider, "GEMINI_API_KEY"],
	xai: [xaiProvider, "XAI_API_KEY"],
	meta: [metaProvider, "META_API_KEY"],
	openrouter: [openrouterProvider, "OPENROUTER_API_KEY"],
	"vercel-ai-gateway": [vercelAIGatewayProvider, "AI_GATEWAY_API_KEY"],
} as const;

const catalog = createModels();
for (const [make] of Object.values(PROVIDERS)) catalog.setProvider(make());

function dariAcceptsImages(model: string): boolean {
	if (model === "dari/routing") return true;
	const named = /^([^/]+)\/(.+)$/.exec(model);
	return Boolean(named && catalog.getModel(named[1], named[2])?.input.includes("image"));
}

// Dari and subscription plans enforce standard-price context ranges below model maximums.
const dariContextWindow = (model: string) => (/(^|\/)xai\/grok-/.test(model) ? 200_000 : 272_000);

export const selection = ({ provider, model }: Model) => ({ provider, modelId: model });
export const DARI_ROUTER = "https://routing.dari.dev/v1";

export function openModels({ provider, model, base_url }: Model, key: string): Models {
	if (provider === "custom" || provider === "dari" || provider === SUBSCRIPTION) {
		const custom = provider === "custom";
		const sub = provider === SUBSCRIPTION;
		if (custom && !base_url) throw new Error("a custom model needs a base URL");
		const baseUrl = sub ? SUBSCRIPTION_URL : base_url || DARI_ROUTER;
		const api = openAICompletionsApi();
		const models = createModels();
		models.setProvider(createProvider({
			id: provider,
			name: custom ? "Custom" : sub ? "Subscription" : "Dari",
			baseUrl,
			auth: { apiKey: { name: "Model key", resolve: async () => ({ auth: { apiKey: sub ? "subscription" : key }, source: "request" }) } },
			models: [{
				id: model,
				name: model,
				api: "openai-completions",
				provider,
				baseUrl,
				reasoning: false,
				input: !custom && dariAcceptsImages(model) ? ["text", "image"] : ["text"],
				cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
				contextWindow: custom ? 200_000 : dariContextWindow(model),
				maxTokens: custom ? 16384 : 32000,
				...(provider === "dari" ? { compat: { sendSessionAffinityHeaders: true } } : {}),
			}],
			api: sub ? served(api, model, key) : api,
		}));
		return models;
	}
	if (!(provider in PROVIDERS)) throw new Error(`no such provider: ${provider}`);
	const [make, env] = PROVIDERS[provider as keyof typeof PROVIDERS];
	const models = createModels({ authContext: { env: async (name) => (name === env ? key : undefined), fileExists: async () => false } });
	models.setProvider(make());
	return models;
}
