// User-owned subscriptions via @mupt-ai/dari-gateway/sdk (optional runtime dependency).
import type { PlanCredentials, readUsage } from "@mupt-ai/dari-gateway/sdk";
import type { ProviderStreams } from "@earendil-works/pi-ai";
import { HttpError, messageOf } from "./util.ts";

export interface Credentials {
	provider: string;
	accessToken: string;
	refreshToken?: string | null;
	expiresAt: string;
	[more: string]: unknown;
}

type Completed = { status: "pending"; retryAfter: number; state?: string } | { status: "connected"; credentials: Credentials };

export interface Sdk {
	providers: readonly { id: string; name: string; authorization: string }[];
	authorize(provider: string): Promise<{ authorization: object; state: string }>;
	complete(state: string, input?: { code: string } | { key: string }): Promise<Completed>;
	refresh(credentials: Credentials): Promise<Credentials>;
	listModels(credentials: Credentials): Promise<string[]>;
	readUsage?: typeof readUsage;
	handle(request: Request, options: { routes: readonly { model: string; credentials: Credentials }[] }): Promise<Response>;
}

let loading: Promise<Sdk | undefined> | undefined;

function sdk(): Promise<Sdk | undefined> {
	loading ??= import("@mupt-ai/dari-gateway/sdk").then(
		(module) => module as Sdk,
		(error) => ((error as { code?: string })?.code === "ERR_MODULE_NOT_FOUND" ? undefined : Promise.reject(error)),
	);
	return loading;
}

export function useSdk(other: Sdk | undefined) { loading = Promise.resolve(other); }

async function need(): Promise<Sdk> {
	const loaded = await sdk();
	if (!loaded) throw new HttpError(501, "this worker was built without subscriptions", "unavailable");
	return loaded;
}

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
const hasUsage = (id: string) => id === "openai_codex" || id === "opencode_go";
const listed = (s: Sdk, c: Credentials): Promise<{ models?: string[] }> => s.listModels(c).then((models) => ({ models }), () => ({}));

export function credentialsOf(value: unknown): Credentials {
	const given = value as Partial<Credentials> | null;
	if (!given || typeof given !== "object" || !text(given.provider) || !text(given.accessToken) || !text(given.expiresAt)) {
		throw new HttpError(400, "not a subscription's credentials", "invalid_credentials");
	}
	return given as Credentials;
}

export const subscriptionRoutes: Record<string, (req: Record<string, unknown>) => Promise<object>> = {
	"/v1/subscriptions/providers": async () => {
		const loaded = await sdk();
		return {
			providers: (loaded?.providers ?? []).map((p) => ({ ...p, usage: typeof loaded?.readUsage === "function" && hasUsage(p.id) })),
		};
	},
	"/v1/subscriptions/usage": (req) => asked(async (s) => {
		const credential = credentialsOf(req.credentials);
		if (!s.readUsage || !hasUsage(credential.provider)) return { windows: [] };
		// Strip baseUrl so stored credential metadata cannot redirect SDK hosts.
		const usage = await s.readUsage({ ...credential, id: "account", baseUrl: undefined } as PlanCredentials);
		return { windows: (usage?.windows ?? []).map(({ minutes, utilization, until }) => ({ minutes, utilization, resets_at: until })) };
	}),
	"/v1/subscriptions/authorize": (req) => asked((s) => s.authorize(text(req.provider))),
	"/v1/subscriptions/complete": (req) => asked(async (s) => {
		const state = text(req.state);
		if (!state) throw new HttpError(400, "missing fields");
		const code = text(req.code);
		const key = text(req.key);
		const done = await s.complete(state, code ? { code } : key ? { key } : undefined);
		if (done.status === "pending") return { status: done.status, retry_after: done.retryAfter, ...(done.state ? { state: done.state } : {}) };
		return { status: done.status, credentials: done.credentials, ...(await listed(s, done.credentials)) };
	}),
	"/v1/subscriptions/refresh": (req) => asked(async (s) => {
		const credentials = await s.refresh(credentialsOf(req.credentials));
		return { credentials, ...(await listed(s, credentials)) };
	}),
};

export const SUBSCRIPTION = "subscription";
export const SUBSCRIPTION_URL = "https://subscription.invalid/v1";

export function served(api: ProviderStreams, model: string, key: string): ProviderStreams {
	let credentials: Credentials | undefined;
	const answer = (status: number, type: string, message: string, code?: string) => Response.json({ error: { message, type, code } }, { status });
	const fetch: typeof globalThis.fetch = async (input, init) => {
		let loaded: Sdk;
		try {
			loaded = await need();
			if (!credentials) {
				let given: unknown;
				try { given = JSON.parse(key); } catch {}
				credentials = credentialsOf(given);
			}
		} catch (error) {
			const refused = error instanceof HttpError ? error : new HttpError(400, messageOf(error));
			return answer(refused.status, "invalid_request_error", refused.message, refused.code);
		}
		try {
			const response = await loaded.handle(new Request(input, init), { routes: [{ model, credentials }] });
			if (response.ok) return response;
			// Never journal upstream error bodies that may leak account details.
			await response.body?.cancel();
			return answer(response.status, "api_error", "The subscription provider rejected this request.");
		} catch (error) {
			if (init?.signal?.aborted) throw error;
			return answer(502, "api_error", "Could not reach the subscription provider.");
		}
	};
	return {
		stream: (m, context, options) => api.stream(m, context, { ...options, fetch }),
		streamSimple: (m, context, options) => api.streamSimple(m, context, { ...options, fetch }),
	};
}
