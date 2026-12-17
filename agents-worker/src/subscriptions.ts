// A person's own subscription, such as a ChatGPT plan, through Dari's SDK (@mupt-ai/dari-gateway/sdk). The SDK keeps
// nothing and runs no server: it signs a person in with the provider, renews what the provider gave, and serves a
// request with it. The org server keeps what the provider gave, sealed, and sends it with each call, as it does a key.
//
//   POST /v1/subscriptions/providers                      → {providers: [{id, name, authorization}]}
//   POST /v1/subscriptions/authorize {provider}           → {authorization, state}
//   POST /v1/subscriptions/complete  {state, code?, key?} → {status: "pending", retry_after, state?}
//                                                         | {status: "connected", credentials, models}
//   POST /v1/subscriptions/refresh   {credentials}        → {credentials, models}
//
// authorization is what the person is shown: a link, and for most providers a code to type there. state is the other
// half, which the server keeps to itself and sends back with complete until the person has approved. A message on a
// subscription is a turn whose model's provider is "subscription" and whose key is the credentials, as JSON.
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
	complete(state: string, input?: { code: string } | { key: string }): Promise<Completed>;
	refresh(credentials: Credentials): Promise<Credentials>;
	listModels(credentials: Credentials): Promise<string[]>;
	handle(request: Request, options: { routes: readonly { model: string; credentials: Credentials }[] }): Promise<Response>;
}

// The SDK is loaded when it is first asked for. A worker built without it has no subscriptions, and says so.
const PACKAGE = "@mupt-ai/dari-gateway/sdk";
let loading: Promise<Sdk | undefined> | undefined;

function sdk(): Promise<Sdk | undefined> {
	loading ??= import(PACKAGE).then(
		(module) => module as Sdk,
		(error) => {
			if ((error as { code?: string })?.code === "ERR_MODULE_NOT_FOUND") return undefined;
			throw error;
		},
	);
	return loading;
}

/** useSdk has the worker use an SDK other than the installed one, for a test. */
export function useSdk(other: Sdk | undefined) {
	loading = Promise.resolve(other);
}

async function need(): Promise<Sdk> {
	const loaded = await sdk();
	if (!loaded) throw new HttpError(501, "this worker was built without subscriptions", "unavailable");
	return loaded;
}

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

async function asked<T>(work: (loaded: Sdk) => Promise<T>): Promise<T> {
	const loaded = await need();
	try {
		return await work(loaded);
	} catch (error) {
		const code = (error as { name?: string; code?: string })?.name === "DariError" ? String((error as { code?: string }).code) : "";
		if (code) throw new HttpError(REFUSED[code] ?? 502, code, code);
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
	"/v1/subscriptions/providers": async () => ({ providers: (await sdk())?.providers ?? [] }),
	"/v1/subscriptions/authorize": (req) => asked((s) => s.authorize(text(req.provider))),
	"/v1/subscriptions/complete": (req) =>
		asked(async (s) => {
			if (!text(req.state)) throw new HttpError(400, "missing fields");
			const given = text(req.code) ? { code: text(req.code) } : text(req.key) ? { key: text(req.key) } : undefined;
			const done = await s.complete(text(req.state), given);
			if (done.status === "pending") return { status: done.status, retry_after: done.retryAfter, ...(done.state ? { state: done.state } : {}) };
			return { status: done.status, credentials: done.credentials, models: await s.listModels(done.credentials) };
		}),
	"/v1/subscriptions/refresh": (req) =>
		asked(async (s) => {
			const credentials = await s.refresh(credentialsOf(req.credentials));
			return { credentials, models: await s.listModels(credentials) };
		}),
};

/** SUBSCRIPTION is the provider of a model served with a person's subscription. */
export const SUBSCRIPTION = "subscription";

// Where the model's client is told its requests go. They never leave the process: served sends them through the SDK.
export const SUBSCRIPTION_URL = "https://subscription.invalid/v1";

/** served has an API's requests answered by the SDK with one subscription, for the one model, and nothing else. */
export function served(api: ProviderStreams, model: string, key: string): ProviderStreams {
	let credentials: Credentials | undefined;
	const fetch: typeof globalThis.fetch = async (input, init) => {
		try {
			const loaded = await need();
			credentials ??= credentialsOf(JSON.parse(key));
			return await loaded.handle(new Request(input, init), { routes: [{ model, credentials }] });
		} catch (error) {
			// Refused as a provider refuses a request, which the model's client does not ask again: a key that is not
			// credentials will not be next time either.
			if (init?.signal?.aborted) throw error;
			const refused = error instanceof HttpError ? error : new HttpError(400, "not a subscription's credentials", "invalid_credentials");
			return Response.json({ error: { message: refused.message, type: "invalid_request_error", code: refused.code } }, { status: refused.status });
		}
	};
	return {
		stream: (m, context, options) => api.stream(m, context, { ...options, fetch }),
		streamSimple: (m, context, options) => api.streamSimple(m, context, { ...options, fetch }),
	};
}
