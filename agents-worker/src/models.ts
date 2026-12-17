// The model an agent thinks with. The key comes with each request and is held for that request only: the worker serves
// many orgs, so none can come from its environment.
import { createModels, createProvider, type Models, type ProviderStreams } from "@earendil-works/pi-ai";
import { openAICompletionsApi } from "@earendil-works/pi-ai/api/openai-completions.lazy";
import { anthropicProvider } from "@earendil-works/pi-ai/providers/anthropic";
import { googleProvider } from "@earendil-works/pi-ai/providers/google";
import { metaProvider } from "@earendil-works/pi-ai/providers/meta";
import { openaiProvider } from "@earendil-works/pi-ai/providers/openai";
import { openrouterProvider } from "@earendil-works/pi-ai/providers/openrouter";
import { xaiProvider } from "@earendil-works/pi-ai/providers/xai";
import { SUBSCRIPTION, SUBSCRIPTION_URL, served } from "./subscriptions.ts";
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

// Link names plan models as dari/model/<provider>/<id>. Only forward images to a named
// model when pi-ai lists image input for it. The router itself accepts images.
const catalog = createModels();
for (const [make] of Object.values(PROVIDERS)) catalog.setProvider(make());

function dariAcceptsImages(model: string): boolean {
	if (model === "dari/routing") return true;
	// A subscription's models are named <provider>/<id>, without Link's prefix.
	const named = /^(?:dari\/model\/)?([^/]+)\/(.+)$/.exec(model);
	if (!named) return false;
	return catalog.getModel(named[1], named[2])?.input.includes("image") ?? false;
}

// selection is the model as pi-durable's agent choices name it.
export const selection = ({ provider, model }: Model) => ({ provider, modelId: model });

// DARI_ROUTER is the endpoint of a Dari account's default router; a router of its own has its own endpoint.
export const DARI_ROUTER = "https://routing.dari.dev/v1";

export function openModels({ provider, model, base_url, context_window }: Model, key: string): Models {
	if (provider === "custom") {
		// Any OpenAI-compatible endpoint the org or the server named.
		if (!base_url) throw new Error("a custom model needs a base URL");
		return openAICompatible(provider, "Custom", base_url, model, key, { contextWindow: 200000, maxTokens: 16384 });
	}
	if (provider === "dari" || provider === "dari-link") {
		// A Dari router speaks OpenAI's API and picks the model for each request. Each request carries its
		// conversation's session ID, as Dari's setup for coding agents sends it. On Dari Link the key is an
		// access token the server made for this message, and the model the router or one of the person's
		// plans' models, as Dari said; Dari serves it with the plan's sign-in, which it keeps.
		return openAICompatible(provider, provider === "dari" ? "Dari" : "Dari Link", base_url || DARI_ROUTER, model, key, {
			contextWindow: dariContextWindow({ provider, model, context_window }),
			maxTokens: 32000,
			compat: { sendSessionAffinityHeaders: true },
		});
	}
	if (provider === SUBSCRIPTION) {
		// A person's own subscription: the key is what its provider gave them, and the SDK serves the model with it,
		// in this process. The address is never called.
		return openAICompatible(provider, "Subscription", SUBSCRIPTION_URL, model, "subscription", {
			contextWindow: dariContextWindow({ provider, model, context_window }),
			maxTokens: 32000,
			through: (api) => served(api, model, key),
		});
	}
	if (!(provider in PROVIDERS)) throw new Error(`no such provider: ${provider}`);
	const [make, env] = PROVIDERS[provider as keyof typeof PROVIDERS];
	const models = createModels({ authContext: { env: async (name) => (name === env ? key : undefined), fileExists: async () => false } });
	models.setProvider(make());
	return models;
}

// Dari refuses a prompt over a model's standard-price context range (for the router, over every model it may pick),
// well short of the models' full windows, so an agent must compact against that range. The server passes the one Dari
// states where it has one; else it is OpenAI's GPT-5.6 and later range, or Grok's.
const DARI_CONTEXT_WINDOW = 272_000;
const DARI_GROK_CONTEXT_WINDOW = 200_000;

function dariContextWindow({ model, context_window }: Model): number {
	if (context_window !== undefined && context_window > 0) return context_window;
	return /(^|\/)xai\/grok-/.test(model) ? DARI_GROK_CONTEXT_WINDOW : DARI_CONTEXT_WINDOW;
}

// openAICompatible is a provider of one model at an OpenAI-compatible endpoint, with the key of the request.
function openAICompatible(
	provider: string,
	name: string,
	baseUrl: string,
	model: string,
	key: string,
	{ through, ...limits }: { contextWindow: number; maxTokens: number; compat?: { sendSessionAffinityHeaders: boolean }; through?: (api: ProviderStreams) => ProviderStreams },
): Models {
	const api = openAICompletionsApi();
	const models = createModels();
	models.setProvider(
		createProvider({
			id: provider,
			name,
			baseUrl,
			auth: { apiKey: { name: "Model key", resolve: async () => ({ auth: { apiKey: key }, source: "request" }) } },
			models: [
				{
					id: model,
					name: model,
					api: "openai-completions",
					provider,
					baseUrl,
					reasoning: false,
					input: provider !== "custom" && dariAcceptsImages(model) ? ["text", "image"] : ["text"],
					cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
					...limits,
				},
			],
			api: through ? through(api) : api,
		}),
	);
	return models;
}
