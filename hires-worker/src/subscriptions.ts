// A person's own subscription, such as a ChatGPT plan, through Dari's SDK (@mupt-ai/dari-gateway/sdk). The SDK keeps
// nothing and runs no server: it signs a person in with the provider, renews what the provider gave, and serves a
// request with it. The org server keeps what the provider gave, sealed, and sends it with each call, as it does a key.
//
//   POST /v1/subscriptions/providers            → {providers: [{id, name, authorization, usage}]}
//   POST /v1/subscriptions/authorize {provider}  → {authorization, state}
//   POST /v1/subscriptions/complete {state}      → {status: "pending", retry_after, state?} | {status: "connected", credentials, models}
//   POST /v1/subscriptions/refresh {credentials} → {credentials, models}
//   POST /v1/subscriptions/usage {credentials}   → {windows: [{minutes, utilization, resets_at}]}
//
// authorization is what the person is shown: a link, and for most providers a code to type there. state is the other
// half, which the server keeps to itself and sends back with complete until the person has approved. A message on a
// subscription is a turn whose model's provider is "subscription" and whose key is the credentials, as JSON.
import * as dari from "@mupt-ai/dari-gateway/sdk";
import type { ProviderStreams } from "@earendil-works/pi-ai";
import { HttpError } from "./util.ts";

/** What a provider gave for a person's subscription. The worker reads only who it is from, and when it ends. */
export interface Credentials {
	provider: string;
	accessToken: string;
	refreshToken?: string | null;
	expiresAt: string;
	[more: string]: unknown;
}

type Completed = { status: "pending"; retryAfter: number; state?: string } | { status: "connected"; credentials: Credentials };

/** The part of the SDK the worker uses. */
export interface Sdk {
	providers: readonly { id: string; name: string; authorization: string }[];
	authorize(provider: string): Promise<{ authorization: object; state: string }>;
	complete(state: string): Promise<Completed>;
	refresh(credentials: Credentials): Promise<Credentials>;
	listModels(credentials: Credentials): Promise<string[]>;
	readUsage: typeof dari.readUsage;
	handle(request: Request, options: { routes: readonly { model: string; credentials: Credentials }[] }): Promise<Response>;
}

// The SDK in use. A test puts another in its place.
let sdk = dari as Sdk;
export const useSdk = (other: Sdk) => {
	sdk = other;
};

// The providers whose usage of a plan can be read.
const USAGE = ["openai_codex", "opencode_go"];

// What the SDK refuses with, as a status the server can tell apart. Its code says which.
const REFUSED: Record<string, number> = {
	unsupported_provider: 400,
	invalid_authorization: 400,
	authorization_expired: 410,
	authorization_denied: 403,
	reauthorization_required: 401,
	rate_limited: 429,
	network_error: 502,
	provider_error: 502,
};

async function asked<T>(work: () => Promise<T>): Promise<T> {
	try {
		return await work();
	} catch (error) {
		const { name, code } = error as { name?: string; code?: string };
		if (name === "DariError" && code) throw new HttpError(REFUSED[code] ?? 502, code, code);
		throw error;
	}
}

const text = (value: unknown) => (typeof value === "string" ? value.trim() : "");

/** credentialsOf reads credentials as the server sent them, or refuses what is not them. */
export function credentialsOf(value: unknown): Credentials {
	const given = value as Partial<Credentials> | null;
	if (!given || typeof given !== "object" || !text(given.provider) || !text(given.accessToken) || !text(given.expiresAt)) {
		throw new HttpError(400, "not a subscription's credentials", "invalid_credentials");
	}
	return given as Credentials;
}

type Body = Record<string, unknown>;

export const subscriptionRoutes: Record<string, (req: Body) => Promise<object>> = {
	"/v1/subscriptions/providers": async () => ({ providers: sdk.providers.map((p) => ({ ...p, usage: USAGE.includes(p.id) })) }),
	"/v1/subscriptions/usage": (req) =>
		asked(async () => {
			const credentials = credentialsOf(req.credentials);
			if (!USAGE.includes(credentials.provider)) return { windows: [] };
			// Only the SDK's own provider hosts; stored credential metadata cannot redirect this call.
			const usage = await sdk.readUsage({ ...credentials, id: "account", baseUrl: undefined } as dari.PlanCredentials);
			return { windows: (usage?.windows ?? []).map(({ minutes, utilization, until }) => ({ minutes, utilization, resets_at: until })) };
		}),
	"/v1/subscriptions/authorize": (req) => asked(() => sdk.authorize(text(req.provider))),
	"/v1/subscriptions/complete": (req) =>
		asked(async () => {
			if (!text(req.state)) throw new HttpError(400, "missing fields");
			const done = await sdk.complete(text(req.state));
			if (done.status === "pending") return { status: done.status, retry_after: done.retryAfter, ...(done.state ? { state: done.state } : {}) };
			return { status: done.status, credentials: done.credentials, ...(await listed(done.credentials)) };
		}),
	"/v1/subscriptions/refresh": (req) =>
		asked(async () => {
			const credentials = await sdk.refresh(credentialsOf(req.credentials));
			return { credentials, ...(await listed(credentials)) };
		}),
};

// What a subscription serves goes with what its provider gave, where it can be listed. What the provider gave is
// answered either way: it may have ended the sign-in this one replaces, so it is never dropped for want of a list.
async function listed(credentials: Credentials): Promise<{ models?: string[] }> {
	try {
		return { models: await sdk.listModels(credentials) };
	} catch {
		return {};
	}
}

/** SUBSCRIPTION is the provider of a model served with a person's subscription. */
export const SUBSCRIPTION = "subscription";

// Where the model's client is told its requests go. They never leave the process: served sends them through the SDK.
export const SUBSCRIPTION_URL = "https://subscription.invalid/v1";

/** served has an API's requests answered by the SDK with one subscription, for the one model, and nothing else. */
export function served(api: ProviderStreams, model: string, key: string): ProviderStreams {
	let credentials: Credentials | undefined;
	// Answered as a provider answers a request, which the model's client reads: what it refuses is not asked again,
	// and what failed is.
	const answer = (status: number, type: string, message: string, code?: string) => Response.json({ error: { message, type, code } }, { status });
	const fetch: typeof globalThis.fetch = async (input, init) => {
		try {
			credentials ??= credentialsOf(JSON.parse(key));
		} catch {
			// A key that is not credentials will not do next time either.
			return answer(400, "invalid_request_error", "not a subscription's credentials", "invalid_credentials");
		}
		try {
			const response = await sdk.handle(new Request(input, init), { routes: [{ model, credentials }] });
			// Error bodies and exceptions can contain account details. Never journal them on a shared hire.
			if (response.ok) return response;
			await response.body?.cancel();
			return answer(response.status, "api_error", "The subscription provider rejected this request.");
		} catch (error) {
			if (init?.signal?.aborted) throw error;
			// The SDK answers what a provider refuses itself. Anything it throws is a failure on the way there.
			return answer(502, "api_error", "Could not reach the subscription provider.");
		}
	};
	return {
		stream: (m, context, options) => api.stream(m, context, { ...options, fetch }),
		streamSimple: (m, context, options) => api.streamSimple(m, context, { ...options, fetch }),
	};
}
