import { readFile, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";
import { getApiProvider } from "@earendil-works/pi-ai/compat";
import type { Api, Model, ModelsStoreEntry, RefreshModelsContext } from "@earendil-works/pi-ai";
import type { ExtensionAPI, ExtensionContext, ProviderConfig, ProviderModelConfig } from "@earendil-works/pi-coding-agent";

const PROVIDER_ID = "piso";
const LEGACY_PROVIDER_ID = "routstr";
const MANAGED_PREFIX = "piso-";
const DEFAULT_CONTEXT_WINDOW = 128_000;
const DEFAULT_MAX_TOKENS = 16_384;
const STARTUP_DISCOVERY_TIMEOUT_MS = 10_000;
// The shared pi profile is a read-only mount the gateway rewrites. Poll it so
// an already-running session picks up a provider or default change without a
// restart. 15s keeps a switch feeling live without busy-looping.
const PROFILE_POLL_MS = 15_000;

type JsonObject = Record<string, unknown>;

// ProviderProfile is one dashboard-managed endpoint from models.json.
export type ProviderProfile = {
	id: string;
	name?: string;
	api?: Api;
	apiKey: string;
	baseUrl: string;
	models: JsonObject[];
};

type ActiveDefault = {
	provider: string;
	model: string;
	// thinking is the level the gateway resolved for this worker: the
	// override's own, else its provider's, else "". An empty one means the
	// gateway has no opinion and settings.json (which pi already read) governs
	// the session.
	thinking: string;
};

// ThinkingLevelName mirrors pi's defaultThinkingLevel enum. Kept as a local
// union so the worker rejects a level the gateway should never have sent
// instead of handing pi a string it does not understand.
export type ThinkingLevelName = "off" | "minimal" | "low" | "medium" | "high" | "xhigh" | "max";

const THINKING_LEVELS: ThinkingLevelName[] = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];

function thinkingLevel(level: unknown): ThinkingLevelName | "" {
	const value = typeof level === "string" ? level.trim() : "";
	return (THINKING_LEVELS as string[]).includes(value) ? (value as ThinkingLevelName) : "";
}

// The gateway's per-worker answer lives in the agent dir rather than in the
// shared profile: settings.json is a read-only mount, and a worker that starts
// while the gateway is unreachable must still know which provider it was pinned
// to. The file holds no secret — a provider id, a model id and a thinking
// level.
const OVERRIDE_CACHE_FILE = "piso-model.json";
const OVERRIDE_FETCH_TIMEOUT_MS = 3_000;

function isObject(value: unknown): value is JsonObject {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

function managedProviderId(id: string): boolean {
	return id === PROVIDER_ID || id === LEGACY_PROVIDER_ID || id.startsWith(MANAGED_PREFIX);
}

// normalizeProviderId maps the legacy namespace onto the current one so a
// migrated profile does not register a second provider.
function normalizeProviderId(id: string): string {
	return id === LEGACY_PROVIDER_ID ? PROVIDER_ID : id;
}

function positiveNumber(...values: unknown[]): number | undefined {
	for (const value of values) {
		if (typeof value === "number" && Number.isFinite(value) && value > 0) return value;
	}
	return undefined;
}

function stringArray(value: unknown): string[] | undefined {
	if (!Array.isArray(value) || !value.every((entry) => typeof entry === "string")) return undefined;
	return value;
}

function cost(value: unknown): ProviderModelConfig["cost"] | undefined {
	if (!isObject(value)) return undefined;
	const input = positiveNumber(value.input) ?? (value.input === 0 ? 0 : undefined);
	const output = positiveNumber(value.output) ?? (value.output === 0 ? 0 : undefined);
	const cacheRead = positiveNumber(value.cacheRead, value.cache_read) ??
		(value.cacheRead === 0 || value.cache_read === 0 ? 0 : undefined);
	const cacheWrite = positiveNumber(value.cacheWrite, value.cache_write) ??
		(value.cacheWrite === 0 || value.cache_write === 0 ? 0 : undefined);
	if (input === undefined || output === undefined) return undefined;
	return { input, output, cacheRead: cacheRead ?? 0, cacheWrite: cacheWrite ?? 0 };
}

function normalizeInput(value: unknown, fallback: ProviderModelConfig["input"]): ProviderModelConfig["input"] {
	const modalities = stringArray(value);
	if (!modalities) return fallback;
	const input: ProviderModelConfig["input"] = ["text"];
	if (modalities.some((entry) => entry === "image" || entry === "vision")) input.push("image");
	return input;
}

export function normalizeModel(
	remote: JsonObject,
	fallback?: Partial<ProviderModelConfig>,
): ProviderModelConfig | undefined {
	if (typeof remote.id !== "string" || remote.id.trim() === "") return undefined;
	const id = remote.id.trim();
	const remoteName = typeof remote.name === "string" && remote.name.trim() ? remote.name.trim() : undefined;
	const remoteReasoning = typeof remote.reasoning === "boolean" ? remote.reasoning : undefined;
	const remoteInput = remote.input ?? remote.input_modalities ?? remote.modalities;

	return {
		id,
		name: remoteName ?? fallback?.name ?? id,
		reasoning: remoteReasoning ?? fallback?.reasoning ?? false,
		input: normalizeInput(remoteInput, fallback?.input ?? ["text"]),
		cost: cost(remote.cost) ?? fallback?.cost ?? { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
		contextWindow:
			positiveNumber(remote.contextWindow, remote.context_window, remote.context_length) ??
			fallback?.contextWindow ??
			DEFAULT_CONTEXT_WINDOW,
		maxTokens:
			positiveNumber(remote.maxTokens, remote.max_tokens, remote.max_output_tokens) ??
			fallback?.maxTokens ??
			DEFAULT_MAX_TOKENS,
		...(fallback?.thinkingLevelMap ? { thinkingLevelMap: fallback.thinkingLevelMap } : {}),
		...(fallback?.compat ? { compat: fallback.compat } : {}),
	};
}

function configModel(value: JsonObject): ProviderModelConfig | undefined {
	return normalizeModel(value, {
		name: typeof value.name === "string" ? value.name : undefined,
		reasoning: typeof value.reasoning === "boolean" ? value.reasoning : undefined,
		input: normalizeInput(value.input, ["text"]),
		cost: cost(value.cost),
		contextWindow: positiveNumber(value.contextWindow),
		maxTokens: positiveNumber(value.maxTokens),
		thinkingLevelMap: isObject(value.thinkingLevelMap)
			? (value.thinkingLevelMap as ProviderModelConfig["thinkingLevelMap"])
			: undefined,
		compat: isObject(value.compat) ? (value.compat as ProviderModelConfig["compat"]) : undefined,
	});
}

function storedModel(value: Readonly<Model<Api>>): ProviderModelConfig {
	return {
		id: value.id,
		name: value.name,
		reasoning: value.reasoning,
		input: [...value.input],
		cost: value.cost,
		contextWindow: value.contextWindow,
		maxTokens: value.maxTokens,
		...(value.thinkingLevelMap ? { thinkingLevelMap: value.thinkingLevelMap } : {}),
		...(value.compat ? { compat: value.compat } : {}),
	};
}

export function mergeCatalog(
	remote: JsonObject[],
	fallback: ProviderModelConfig[],
	stored: ProviderModelConfig[] = [],
): ProviderModelConfig[] {
	const metadata = new Map(fallback.map((model) => [model.id, model]));
	for (const model of stored) metadata.set(model.id, model);

	const models: ProviderModelConfig[] = [];
	const seen = new Set<string>();
	for (const entry of remote) {
		const id = typeof entry.id === "string" ? entry.id.trim() : "";
		if (!id || seen.has(id)) continue;
		const model = normalizeModel(entry, metadata.get(id));
		if (!model) continue;
		seen.add(id);
		models.push(model);
	}
	return models;
}

function persistedModels(profile: ProviderProfile, models: ProviderModelConfig[]): Model<Api>[] {
	const api = profile.api ?? "openai-completions";
	return models.map((model) => ({
		...model,
		api,
		provider: profile.id,
		baseUrl: profile.baseUrl,
	}));
}

function catalogEntries(payload: unknown): JsonObject[] {
	if (!isObject(payload) || !Array.isArray(payload.data)) {
		throw new Error("Piso returned an invalid /models response");
	}
	return payload.data.filter(isObject);
}

function modelsUrl(baseUrl: string): string {
	return `${baseUrl.replace(/\/+$/, "")}/models`;
}

function agentDir(): string {
	return process.env.PI_AGENT_DIR?.trim() || join(homedir(), ".pi", "agent");
}

async function readJson(path: string): Promise<unknown> {
	try {
		return JSON.parse(await readFile(path, "utf8"));
	} catch {
		return undefined;
	}
}

// loadProfiles reads every dashboard-managed provider from the shared
// models.json. The file is secret-free: apiKey is always a piso_ placeholder.
export async function loadProfiles(dir = agentDir()): Promise<ProviderProfile[]> {
	const payload = await readJson(join(dir, "models.json"));
	if (!isObject(payload) || !isObject(payload.providers)) return [];
	const providers = payload.providers;
	const byId = new Map<string, ProviderProfile>();
	for (const [rawId, raw] of Object.entries(providers)) {
		if (!managedProviderId(rawId) || !isObject(raw)) continue;
		if (typeof raw.baseUrl !== "string" || !raw.baseUrl.trim()) continue;
		if (typeof raw.apiKey !== "string" || !raw.apiKey.trim()) continue;
		const id = normalizeProviderId(rawId);
		byId.set(id, {
			id,
			name: typeof raw.name === "string" && raw.name.trim() ? raw.name.trim() : undefined,
			api: typeof raw.api === "string" ? (raw.api as Api) : undefined,
			apiKey: raw.apiKey,
			baseUrl: raw.baseUrl.replace(/\/+$/, ""),
			models: Array.isArray(raw.models) ? raw.models.filter(isObject) : [],
		});
	}
	return [...byId.values()];
}

// ModelOverride is the gateway's answer to "which provider should this worker
// start on", plus what this worker may run on every provider in the stack. An
// empty provider means the worker follows the account default. allowed is the
// closed set of model ids the gateway will accept from this worker on that
// provider; providers carries the same answer for the rest of the stack, which
// is what lets /model mirror the Model providers tab instead of a provider's
// whole catalog. The gateway decides usability — the pin is per worker, so only
// the pinned provider (and a local one, which the proxy never sees) may come
// back non-empty — and the worker only applies what it is told.
type ModelOverride = {
	provider: string;
	model: string;
	// thinking is the level this worker's session should run on. Empty means
	// "no opinion": pi's startup level from settings.json stands.
	thinking: string;
	allowed: string[];
	providers: Map<string, string[]>;
	policies: Record<string, ModelPolicy>;
};

type ModelPolicy = { mode: "restricted" | "worker-discovered" | "unavailable"; models?: string[]; baseUrl: string; discovery?: "worker" };
let modelPolicies: Record<string, ModelPolicy> = {};
let pinnedProvider = "";

function parsePolicies(value: unknown): Record<string, ModelPolicy> {
	const out: Record<string, ModelPolicy> = {};
	if (!isObject(value)) return out;
	for (const [id, raw] of Object.entries(value)) {
		if (!isObject(raw) || typeof raw.baseUrl !== "string") continue;
		if (raw.mode !== "restricted" && raw.mode !== "worker-discovered" && raw.mode !== "unavailable") continue;
		out[normalizeProviderId(id)] = { mode: raw.mode, models: stringArray(raw.models) ?? [], baseUrl: raw.baseUrl,
			discovery: raw.discovery === "worker" ? "worker" : undefined };
	}
	return out;
}

function overrideCachePath(dir: string): string {
	return join(dir, OVERRIDE_CACHE_FILE);
}

function gatewayBase(): string {
	// Remote control calls must be origin-form requests to the local forwarder,
	// just like the supervisor mailbox and gateway-post.sh. Fetching the public
	// GATEWAY_URL through HTTPS_PROXY instead CONNECTs back to the gateway's own
	// worker listener: its egress client cannot verify that listener's Piso CA.
	// The forwarder owns worker authentication, TLS and relay/direct assignment.
	if (process.env.PISO_EGRESS_UPSTREAM?.trim() && process.env.PISO_WORKER_TOKEN?.trim()) {
		return `http://127.0.0.1:${process.env.PISO_EGRESS_LISTEN_PORT?.trim() || "18080"}`;
	}
	return (process.env.GATEWAY_URL ?? "").trim().replace(/\/+$/, "");
}

function parseOverride(payload: unknown): ModelOverride | undefined {
	if (!isObject(payload)) return undefined;
	const raw = typeof payload.provider === "string" ? payload.provider.trim() : "";
	return {
		provider: raw ? normalizeProviderId(raw) : "",
		model: typeof payload.model === "string" ? payload.model.trim() : "",
		thinking: thinkingLevel(payload.thinkingLevel),
		allowed: stringArray(payload.allowedModels) ?? [],
		providers: parseAllowlists(payload.providers),
		policies: parsePolicies(payload.modelPolicies),
	};
}

// parseAllowlists reads the per-provider answer. The two shapes it can produce
// must stay distinguishable: an id mapped to an empty list is a provider the tab
// configured with nothing usable, while an id that is absent was not answered
// for at all and must not narrow anything.
function parseAllowlists(value: unknown): Map<string, string[]> {
	const out = new Map<string, string[]>();
	if (!isObject(value)) return out;
	for (const [rawId, raw] of Object.entries(value)) {
		if (!managedProviderId(rawId)) continue;
		const ids = stringArray(raw);
		if (!ids) continue;
		out.set(
			normalizeProviderId(rawId),
			ids.map((id) => id.trim()).filter((id) => id !== ""),
		);
	}
	return out;
}

function allowlistsJson(providers: Map<string, string[]>): Record<string, string[]> | undefined {
	return providers.size === 0 ? undefined : Object.fromEntries(providers);
}

function sameAllowlists(a: Map<string, string[]>, b: Map<string, string[]>): boolean {
	if (a.size !== b.size) return false;
	for (const [id, ids] of a) {
		const other = b.get(id);
		if (!other || !sameModelIds(ids, other)) return false;
	}
	return true;
}

// refreshOverrideCache asks the gateway which provider this worker is pinned to
// and stores the answer next to the agent profile. Failures are silent and
// non-retrying: the previous answer stays in the cache, so an unreachable
// gateway means a worker keeps starting on the provider it last used instead of
// losing its override. The file is only rewritten when the answer changes.
async function refreshOverrideCache(dir = agentDir()): Promise<void> {
	const base = gatewayBase();
	const worker = process.env.PISO_WORKER_NAME?.trim();
	if (!base || !worker) return;
	let next: ModelOverride | undefined;
	try {
		const response = await fetch(
			`${base}/api/v1/worker/model?worker=${encodeURIComponent(worker)}`,
			{
				headers: { accept: "application/json" },
				redirect: "error",
				signal: AbortSignal.timeout(OVERRIDE_FETCH_TIMEOUT_MS),
			},
		);
		if (!response.ok) return;
		next = parseOverride(await response.json());
	} catch {
		return;
	}
	if (!next) return;
	const current = parseOverride(await readJson(overrideCachePath(dir)));
	if (
		current &&
		current.provider === next.provider &&
		current.model === next.model &&
		current.thinking === next.thinking &&
		sameModelIds(current.allowed, next.allowed) &&
		sameAllowlists(current.providers, next.providers) &&
		JSON.stringify(current.policies) === JSON.stringify(next.policies)
	) return;
	try {
		await writeFile(
			overrideCachePath(dir),
			`${JSON.stringify({
				provider: next.provider,
				model: next.model,
				thinkingLevel: next.thinking || undefined,
				allowedModels: next.allowed,
				providers: allowlistsJson(next.providers),
				modelPolicies: Object.keys(next.policies).length ? next.policies : undefined,
			})}\n`,
		);
	} catch {
		// A read-only or full agent dir must not break the session.
	}
}

function sameModelIds(a: string[], b: string[]): boolean {
	return a.length === b.length && a.every((id, i) => id === b[i]);
}

// Allowance is what the Model providers tab allows on one provider. known is the
// part that carries the meaning: an absent answer (an older gateway, or an
// unreachable one and no cache) is not the same as an empty list, and only an
// answered empty list may narrow a menu to nothing.
type Allowance = { known: boolean; ids: string[] };

const NO_OPINION: Allowance = { known: false, ids: [] };

function allowanceOf(allowlists: Map<string, string[]>, providerId: string): Allowance {
	const ids = allowlists.get(providerId);
	return ids ? { known: true, ids } : NO_OPINION;
}

// isLoopback reports whether a provider's base URL is served by a proxy inside
// this worker rather than through the gateway. The tinfoil enclave proxy is the
// case: NO_PROXY keeps 127.0.0.1 off the proxy, so the gateway's model pin never
// sees the request and cannot refuse it.
function isLoopback(baseUrl: string): boolean {
	try {
		const host = new URL(baseUrl).hostname.replace(/^\[|\]$/g, "");
		return host === "127.0.0.1" || host === "localhost" || host === "::1";
	} catch {
		return false;
	}
}

// allowanceFor is the per-provider answer with the pin's boundary applied: a
// provider this worker is not pinned to cannot serve a request at all, because
// the gateway refuses every host but the pinned one. Offering its models is how a
// dashboard policy became a mid-session 403 (a second provider keeps its own
// default model, so it looked approved and still failed on
// model-provider-mismatch), so no list from the gateway can re-enable it here.
//
// A local (Tinfoil) provider is not exempt either. Its requests go to loopback,
// which the gateway's pin never sees, so this function and the stream guard are
// the only things that can keep an unpinned worker off it — otherwise a worker
// the dashboard says is running on one provider can generate on Tinfoil, on a
// secret the operator granted to it for some other purpose.
//
// An unknown pin narrows nothing: before the first successful poll a worker has
// no answer yet, and blanking the menu on a cold start is worse than showing the
// catalog it always showed.
function allowanceFor(
	providerId: string,
	baseUrl: string,
	pinned: string,
	allowlists: Map<string, string[]>,
): Allowance {
	const policy = modelPolicies[providerId];
	if (policy) {
		if (policy.baseUrl.replace(/\/+$/, "") !== baseUrl.replace(/\/+$/, "")) return { known: true, ids: [] };
		if (policy.mode === "worker-discovered") return NO_OPINION;
		return { known: true, ids: policy.mode === "unavailable" ? [] : policy.models ?? [] };
	}
	if (pinned && providerId !== pinned) {
		return { known: true, ids: [] };
	}
	return allowanceOf(allowlists, providerId);
}

// approvedModelsFor answers for one provider at load time.
async function approvedModelsFor(providerId: string, dir = agentDir()): Promise<Allowance> {
	return allowanceOf(await readAllowances(dir), providerId);
}

// readAllowances reads the cached answer once per pass: every provider in the
// stack needs it, and the profile is polled every 15s. A cache written before the
// per-provider map existed carries one answer for the provider it pins, and only
// when it names models: its empty list kept the old meaning of "the gateway did
// not say", so an older gateway's answer cannot blank a menu.
async function readAllowances(dir = agentDir()): Promise<Map<string, string[]>> {
	const cached = parseOverride(await readJson(overrideCachePath(dir)));
	modelPolicies = cached?.policies ?? {};
	if (!cached) return new Map();
	const out = new Map(cached.providers);
	if (cached.provider && cached.allowed.length > 0 && !out.has(cached.provider)) {
		out.set(cached.provider, cached.allowed);
	}
	return out;
}

// shapeCatalog makes a catalog equal to the allowlist the gateway published for
// this provider: the same ids in that order, each carrying the best metadata
// known for it. An approved id the
// provider's discovery has not returned yet is still offered — the tab is the
// authority here, and a menu that silently dropped it would make the tab a lie.
// Without an answer this is the identity function, so a worker talking to an
// older gateway registers exactly what it did before.
function shapeCatalog(models: ProviderModelConfig[], allowance: Allowance): ProviderModelConfig[] {
	if (!allowance.known) return models;
	const byId = new Map(models.map((model) => [model.id, model]));
	const out: ProviderModelConfig[] = [];
	const seen = new Set<string>();
	for (const id of allowance.ids) {
		if (seen.has(id)) continue;
		seen.add(id);
		const known = byId.get(id);
		if (known) {
			out.push(known);
			continue;
		}
		const synthesized = normalizeModel({ id });
		if (synthesized) out.push(synthesized);
	}
	return out;
}

// keepModel copies a registry model back into a registration config. The two
// shapes are structurally the same — ProviderModelConfig is a Model without the
// provider id — so the copy keeps the type discriminator and every limit that a
// chat-only filter would quietly drop.
function keepModel(model: Model<Api>): ProviderModelConfig {
	const { provider: _provider, ...rest } = model as Model<Api> & { provider?: string };
	return rest as unknown as ProviderModelConfig;
}

async function loadActiveDefault(dir = agentDir()): Promise<ActiveDefault> {
	// A worker override outranks the account default. The cache is written by
	// refreshOverrideCache, and an empty provider in it means "the gateway says
	// follow the account default", so a removed override cannot resurrect from
	// a stale file a restart later.
	const override = parseOverride(await readJson(overrideCachePath(dir)));
	const payload = await readJson(join(dir, "settings.json"));
	const settings = isObject(payload) ? payload : {};
	// The account level is read back from the same file pi read at startup, so a
	// level changed on the dashboard also reaches sessions that are already
	// running. It belongs to the account provider, so it is inherited only when
	// the session runs on that provider: a level tuned for one model says
	// nothing about another.
	const accountProvider =
		typeof settings.defaultProvider === "string" ? settings.defaultProvider.trim() : "";
	const accountThinking = thinkingLevel(settings.defaultThinkingLevel);
	if (override && override.provider) {
		return {
			provider: override.provider,
			model: override.model,
			thinking:
				override.thinking ||
				(override.provider === normalizeProviderId(accountProvider) ? accountThinking : ""),
		};
	}
	return {
		// The dashboard may still write the legacy namespace (or an older
		// write may not have migrated yet). loadProfiles normalizes it, so an
		// unnormalized id here would find neither the provider nor its catalog.
		provider: accountProvider ? normalizeProviderId(accountProvider) : "",
		model: typeof settings.defaultModel === "string" ? settings.defaultModel.trim() : "",
		thinking: accountThinking,
	};
}

// warned keeps one line per distinct problem. The shared profile is polled
// every 15s, so an unresolved default must not repeat on every tick.
const warned = new Set<string>();

function warnOnce(key: string, message: string): void {
	if (warned.has(key)) return;
	warned.add(key);
	console.warn(message);
}

// unresolvedStreak counts consecutive polls in which the dashboard default
// resolved to no model. An empty catalog is normal while providers register at
// start-up; a catalog that lists models without the configured one, or a long
// empty streak, means the saved default is stale.
const unresolvedStreak = new Map<string, number>();
const UNRESOLVED_POLLS = 8; // ~2 minutes at PROFILE_POLL_MS

// Read Pi's catalog snapshot without modifying the shared, read-only profile.
// Ignore catalogs from an old dashboard endpoint.
async function loadStartupModels(profile: ProviderProfile): Promise<ProviderModelConfig[]> {
	try {
		const payload = JSON.parse(await readFile(join(agentDir(), "models-store.json"), "utf8"));
		const models = payload?.[profile.id]?.models;
		if (!Array.isArray(models)) return [];
		return models.flatMap((model) => {
			if (!isObject(model) || model.provider !== profile.id || model.baseUrl !== profile.baseUrl) return [];
			const normalized = configModel(model);
			return normalized ? [normalized] : [];
		});
	} catch {
		return [];
	}
}

function isTinfoil(profile: ProviderProfile): boolean {
	const policy = modelPolicies[profile.id];
	return isLoopback(profile.baseUrl) && (profile.baseUrl === "http://127.0.0.1:3301/v1" ||
		(policy?.baseUrl === profile.baseUrl && (policy.mode === "worker-discovered" || policy.discovery === "worker")));
}

type DiscoveryState = { next: number; failures: number; models: ProviderModelConfig[] };
const discoveries = new Map<string, DiscoveryState>();
const discoveryKey = (p: ProviderProfile) => `${agentDir()}\0${p.id}\0${p.baseUrl}\0${p.apiKey}`;
function discoveryDue(p: ProviderProfile): boolean {
	return Date.now() >= (discoveries.get(discoveryKey(p))?.next ?? 0);
}
async function reportCatalog(profile: ProviderProfile, models: ProviderModelConfig[], failed: boolean): Promise<void> {
	const base = gatewayBase(), worker = process.env.PISO_WORKER_NAME;
	if (!base || !worker) return;
	try {
		await fetch(`${base}/api/v1/worker/model/catalog`, {
			method: "POST", headers: { "content-type": "application/json" },
			body: JSON.stringify({ worker, provider: profile.id, baseUrl: profile.baseUrl,
				models: models.map((m) => m.id), failed }),
			redirect: "error", signal: AbortSignal.timeout(3_000),
		});
	} catch { /* Reporting is advisory, never block local inference. */ }
}
async function discoverLocal(profile: ProviderProfile): Promise<ProviderModelConfig[]> {
	const key = discoveryKey(profile);
	let state = discoveries.get(key);
	if (state && !discoveryDue(profile)) return state.models;
	state ??= { next: 0, failures: 0, models: [] };
	try {
		const response = await fetch(modelsUrl(profile.baseUrl), {
			headers: { accept: "application/json", authorization: `Bearer ${profile.apiKey}` },
			redirect: "error", signal: AbortSignal.timeout(STARTUP_DISCOVERY_TIMEOUT_MS),
		});
		if (!response.ok) throw new Error("discovery failed");
		state.models = mergeCatalog(catalogEntries(await response.json()), []);
		state.failures = 0;
		state.next = Date.now() + 60_000;
		void reportCatalog(profile, state.models, false);
	} catch {
		state.failures++;
		state.next = Date.now() + Math.min(120_000, PROFILE_POLL_MS * 2 ** Math.min(state.failures - 1, 3));
		void reportCatalog(profile, [], true);
	}
	discoveries.set(key, state);
	return state.models;
}

// Capture native adapters before registering wrappers. Delegating directly avoids
// recursion through the provider registry and retains Pi's streaming hooks.
const nativeStreams = new Map<string, NonNullable<ProviderConfig["streamSimple"]>>();
function guardedStream(profile: ProviderProfile): ProviderConfig["streamSimple"] {
	const api = profile.api ?? "openai-completions";
	if (!nativeStreams.has(api)) {
		const native = getApiProvider(api)?.streamSimple;
		if (native) nativeStreams.set(api, native);
	}
	const native = nativeStreams.get(api);
	if (!native) throw new Error(`Unsupported Piso API: ${api}`);
	return (model, context, options) => {
		const policy = modelPolicies[profile.id];
		// The pin covers the local provider too: the gateway never sees a
		// loopback request, so this check is the only thing that stops an
		// unpinned worker from generating on Tinfoil.
		if (pinnedProvider && model.provider !== pinnedProvider) {
			throw new Error(`Piso: waiting for ${pinnedProvider} to become ready; the previous provider cannot generate.`);
		}
		if (policy && (policy.baseUrl.replace(/\/+$/, "") !== profile.baseUrl ||
			model.baseUrl.replace(/\/+$/, "") !== profile.baseUrl ||
			policy.mode === "unavailable" || (policy.mode === "restricted" && !policy.models?.includes(model.id)))) {
			throw new Error("Piso: this model is unavailable under the current worker policy. Wait for model discovery or update the provider settings.");
		}
		return native(model, context, options);
	};
}

// buildProviderConfig prepares one provider: cached catalog, then the
// models.json fallback, then a bounded cold-start discovery. A failed
// discovery leaves the provider registered with an empty catalog so the
// session still starts and the default can resolve later.
async function buildProviderConfig(
	profile: ProviderProfile,
	allowance: Allowance = NO_OPINION,
): Promise<ProviderConfig> {
	const fallback = (profile.models ?? []).flatMap((model) => {
		const normalized = configModel(model);
		return normalized ? [normalized] : [];
	});

	let startupModels = await loadStartupModels(profile);
	if (startupModels.length === 0) startupModels = fallback;
	if (isTinfoil(profile) && !process.env.PI_OFFLINE && !(allowance.known && allowance.ids.length === 0)) {
		const discovered = await discoverLocal(profile);
		if (discovered.length) startupModels = mergeCatalog(discovered as unknown as JsonObject[], fallback);
		// A manual unfiltered override must resolve even without catalog access.
		const active = await loadActiveDefault();
		if (active.provider === profile.id && active.model && !startupModels.some((m) => m.id === active.model)) {
			const manual = normalizeModel({ id: active.model });
			if (manual) startupModels.push(manual);
		}
	}
	// Interactive Pi refreshes in the background *after* initial model selection.
	// Await discovery only on a cold start, using the dashboard's literal scoped
	// placeholder. Do not interpret arbitrary credential commands here; normal
	// refresh below continues to use Pi's credential resolution.
	if (allowance.known && allowance.ids.length === 0) {
		// The tab allows nothing here, so /model must offer nothing and no request
		// is worth making: discovery could only return ids the gateway refuses.
		startupModels = [];
	} else if (startupModels.length === 0 && !process.env.PI_OFFLINE && !isTinfoil(profile)) {
		try {
			if (!profile.apiKey.startsWith("piso_")) throw new Error("unsupported bootstrap credential");
			const response = await fetch(modelsUrl(profile.baseUrl), {
				headers: { accept: "application/json", authorization: `Bearer ${profile.apiKey}` },
				redirect: "error",
				signal: AbortSignal.timeout(STARTUP_DISCOVERY_TIMEOUT_MS),
			});
			if (!response.ok) throw new Error("discovery failed");
			startupModels = mergeCatalog(catalogEntries(await response.json()), fallback);
			if (startupModels.length === 0) throw new Error("empty catalog");
		} catch {
			// Never print the response, URL, credentials, or raw network errors.
			console.warn("Piso: initial model discovery failed (10s limit). Check the dashboard API connection, then use /model or retry attach.");
		}
	}
	// Shape on every path, discovery included: one unshaped path would put the
	// provider's whole catalog back in /model.
	startupModels = shapeCatalog(startupModels, allowance);

	const config: ProviderConfig = {
		name: profile.name ?? "Piso",
		models: startupModels,
		baseUrl: profile.baseUrl,
		api: profile.api ?? "openai-completions",
		apiKey: profile.apiKey,
		streamSimple: guardedStream(profile),
		async refreshModels(context: RefreshModelsContext): Promise<ProviderModelConfig[]> {
			// Nothing is approved, so there is nothing to refresh. Returning before
			// the network check keeps a poll from reintroducing a refused catalog.
			if (allowance.known && allowance.ids.length === 0) return [];
			const cached = shapeCatalog(
				(context.stored?.models ?? [])
					.filter((model) => model.provider === profile.id && model.baseUrl === profile.baseUrl)
					.map(storedModel),
				allowance,
			);
			const current = cached.length > 0 ? cached : startupModels;
			if (!context.allowNetwork) return current;
			if (context.credential?.type !== "api_key" || !context.credential.key) return current;

			const headers = new Headers({
				accept: "application/json",
				authorization: `Bearer ${context.credential.key}`,
			});
			if (context.stored?.etag) headers.set("if-none-match", context.stored.etag);

			if (isTinfoil(profile)) {
				const discovered = await discoverLocal(profile);
				const refreshed = shapeCatalog(mergeCatalog(discovered as unknown as JsonObject[], fallback), allowance);
				if (refreshed.length) {
					startupModels = refreshed;
					await context.publish({ persist: { models: persistedModels(profile, refreshed), checkedAt: Date.now() } });
					return refreshed;
				}
				return current;
			}
			const response = await fetch(modelsUrl(profile.baseUrl), {
				headers,
				redirect: "error",
				signal: context.signal,
			});
			if (response.status === 304 && context.stored) {
				await context.publish({ persist: { ...context.stored, checkedAt: Date.now() } });
				return current;
			}
			if (!response.ok) throw new Error(`Piso model discovery failed: HTTP ${response.status}`);

			const refreshed = shapeCatalog(
				mergeCatalog(catalogEntries(await response.json()), fallback, cached),
				allowance,
			);
			if (refreshed.length === 0) throw new Error("Piso model discovery returned no models");
			const entry: ModelsStoreEntry = {
				// Persist the filtered list: the cache is read back as the catalog
				// on the next start, so storing every discovered id would put the
				// models the gateway refuses back into /model one session later.
				models: persistedModels(profile, refreshed),
				checkedAt: Date.now(),
				etag: response.headers.get("etag") ?? undefined,
			};
			await context.publish({ persist: entry });
			startupModels = refreshed;
			return refreshed;
		},
	};
	return config;
}

export default async function pisoModels(pi: ExtensionAPI): Promise<void> {
	const profiles = await loadProfiles();
	if (profiles.length === 0) return;
	await refreshOverrideCache();
	const allowlists = await readAllowances();
	const { provider: pinned } = await loadActiveDefault();
	pinnedProvider = pinned;
	for (const profile of profiles) {
		const allowance = allowanceFor(profile.id, profile.baseUrl, pinned, allowlists);
		pi.registerProvider(profile.id, await buildProviderConfig(profile, allowance));
	}
	if (typeof pi.on === "function") wireLiveApply(pi, profiles);
}

// A snapshot signature covers everything the shared profile can change about
// model selection. Comparing it avoids re-applying on every poll tick. The
// allowlists belong here: approving or revoking a model changes which model this
// session should run, even when no provider or default moved.
function snapshotKey(
	profiles: ProviderProfile[],
	active: ActiveDefault,
	allowlists: Map<string, string[]>,
): string {
	return JSON.stringify([
		profiles.map((p) => [p.id, p.baseUrl, p.api ?? "", p.models.map((m) => m.id)]),
		active.provider,
		active.model,
		active.thinking,
		[...allowlists].sort(([a], [b]) => a.localeCompare(b)),
		modelPolicies,
	]);
}

// providerConfigKey covers everything that changes a registered provider. The
// allowance belongs here: approving one more model, or narrowing a provider to
// nothing, must rebuild its catalog, or /model keeps offering what the tab no
// longer allows until the next restart.
function providerConfigKey(profile: ProviderProfile, allowance: Allowance = NO_OPINION): string {
	return JSON.stringify([
		profile.baseUrl,
		profile.api ?? "",
		profile.models.map((m) => m.id),
		allowance.known,
		allowance.ids,
	]);
}

// Note on the initial keys: they carry no allowance, so the first apply pass
// rebuilds each provider once with the real one. That pass runs at session start
// before any model is chosen, and it keeps this function synchronous for the
// callers and tests that treat registration as a load-time side effect.
type LiveState = {
	signature: string;
	configs: Map<string, string>;
	// hidden maps a provider the tab does not own to the non-chat catalog we
	// registered for it, so a change is applied once and a stack that disappears
	// can put the provider back.
	hidden: Map<string, string>;
	applied: string;
	// appliedThinking is the level this session was last switched to. It gates
	// the switch so a level picked by hand mid-session sticks until the
	// dashboard's answer actually changes, instead of snapping back every poll.
	appliedThinking: string;
	timer?: ReturnType<typeof setInterval>;
	pending: boolean;
};

// hideUnconfigured makes the Model providers tab the only source of a chat model
// in /model. Every provider the registry knows that the tab does not own — a
// built-in family whose API key happens to be exported into the worker, a
// models.json entry left behind by an older namespace — is registered with only
// its non-chat models, so its chat catalog cannot reappear behind the dashboard's
// back. Non-chat models survive because the tab only ever speaks about chat
// models, and codemode still needs its classifiers and image models.
//
// Nothing is hidden while the stack is empty: an install with no providers tab
// keeps the catalog pi shipped with rather than losing every provider at once.
function hideUnconfigured(
	ctx: ExtensionContext,
	pi: ExtensionAPI,
	profiles: ProviderProfile[],
	state: LiveState,
): void {
	if (profiles.length === 0) {
		for (const id of [...state.hidden.keys()]) {
			try {
				pi.unregisterProvider(id);
			} catch {
				// Ignore: unloading our registration restores what pi composed.
			}
			state.hidden.delete(id);
		}
		return;
	}
	const managed = new Set(profiles.map((profile) => profile.id));
	// A provider that became managed was re-registered from the tab, which replaced
	// the registration this map remembers; drop the stale mark so removing it from
	// the tab hides it again instead of skipping on a key that no longer describes
	// what is registered.
	for (const id of [...state.hidden.keys()]) {
		if (managed.has(id)) state.hidden.delete(id);
	}
	// Seed with chat providers so one with nothing left to keep is still hidden.
	const kept = new Map<string, ProviderModelConfig[]>();
	for (const model of ctx.modelRegistry.getModelsOfType("chat")) {
		if (managed.has(model.provider)) continue;
		if (!kept.has(model.provider)) kept.set(model.provider, []);
	}
	for (const type of ["image", "classifier"] as const) {
		for (const model of ctx.modelRegistry.getModelsOfType(type)) {
			if (managed.has(model.provider)) continue;
			const list = kept.get(model.provider) ?? [];
			list.push(keepModel(model));
			kept.set(model.provider, list);
		}
	}
	for (const [id, models] of kept) {
		const key = JSON.stringify(models.map((model) => [model.id, (model as { type?: string }).type ?? "chat"]));
		if (state.hidden.get(id) === key) continue;
		try {
			pi.registerProvider(id, { models });
			state.hidden.set(id, key);
		} catch {
			// A provider we cannot re-register keeps whatever pi composed for it.
		}
	}
}

// wireLiveApply re-reads the shared profile and applies changes to a running
// session at an idle boundary. No restart or manual /reload is needed. It
// returns the apply function so tests can drive it without waiting on timers.
// initialProfiles are the providers already registered during extension load,
// so the first pass does not redo their discovery.
export function wireLiveApply(
	pi: ExtensionAPI,
	initialProfiles: ProviderProfile[] = [],
): (ctx: ExtensionContext, force: boolean) => Promise<void> {
	const state: LiveState = {
		signature: "",
		configs: new Map(),
		hidden: new Map(),
		applied: "",
		appliedThinking: "",
		pending: false,
	};
	for (const profile of initialProfiles) state.configs.set(profile.id, providerConfigKey(profile));

	const apply = async (ctx: ExtensionContext, force: boolean): Promise<void> => {
		// Ask the gateway for this worker's provider pin before reading the
		// shared profile: the pin decides which of the shared providers wins.
		await refreshOverrideCache();
		const profiles = await loadProfiles();
		const active = await loadActiveDefault();
		pinnedProvider = active.provider;
		const allowlists = await readAllowances();
		const signature = snapshotKey(profiles, active, allowlists);

		// Reconcile providers even while busy: registration is safe and does
		// not disturb the in-flight request.
		const seen = new Set<string>();
		let catalogChanged = false;
		for (const profile of profiles) {
			seen.add(profile.id);
			const allowance = allowanceFor(profile.id, profile.baseUrl, active.provider, allowlists);
			const key = providerConfigKey(profile, allowance) + (isTinfoil(profile) && profile.id === active.provider ? active.model : "");
			if (state.configs.get(profile.id) === key && !(isTinfoil(profile) && discoveryDue(profile))) continue;
			try {
				pi.registerProvider(profile.id, await buildProviderConfig(profile, allowance));
				state.configs.set(profile.id, key);
				catalogChanged = true;
			} catch {
				// A registration failure must not take down the session.
			}
		}
		for (const id of [...state.configs.keys()]) {
			if (seen.has(id)) continue;
			try {
				pi.unregisterProvider(id);
			} catch {
				// Ignore: the provider may already be gone.
			}
			state.configs.delete(id);
		}
		hideUnconfigured(ctx, pi, profiles, state);

		if (signature === state.signature && !force && !catalogChanged) return;

		if (!ctx.isIdle()) {
			// Defer: agent_end re-applies. Do not record the signature yet, or
			// the change would be dropped.
			state.pending = true;
			return;
		}
		if (!active.provider) {
			state.signature = signature;
			return;
		}
		const modelId = active.model || firstModelId(ctx, active.provider);
		// A dashboard-chosen model that this session's catalog does not have
		// must not degrade into "whichever model the catalog listed first":
		// that is the arbitrary-model symptom. The first-model fallback stays
		// only for the documented case where the dashboard saved no model
		// (its catalog fetch failed).
		// The pinned provider always speaks for itself, so its own list applies
		// whether or not the provider list even mentions it.
		const activeProfile = profiles.find((p) => p.id === active.provider);
		const allowance = allowanceFor(active.provider, activeProfile?.baseUrl ?? "", active.provider, allowlists);
		if (allowance.known && allowance.ids.length === 0) {
			// The tab configured this provider with nothing usable, so there is no
			// model to switch to. Saying so once beats a /model menu that offers the
			// provider's whole catalog while every request through it is refused.
			warnOnce(
				`no-approved:${active.provider}`,
				`Piso: ${active.provider} has no approved model in the Model providers tab, so /model has nothing to offer; ` +
					"set a default model or approve one for it and this session switches over on its own.",
			);
			state.signature = signature;
			return;
		}
		const catalog = ctx.modelRegistry.getModelsOfType("chat", active.provider);
		const offered = shapeCatalog(catalog as ProviderModelConfig[], allowance);
		let model = modelId
			? ctx.modelRegistry.find(active.provider, modelId) ?? (active.model ? undefined : catalog[0])
			: undefined;
		// The tab is the authority, so a saved or pinned model it does not allow
		// cannot stay active — not even when the registry still holds it, which is
		// the case that used to 403 every request until restart. Switching to an
		// offered model is the same move the shrinking-list case already made.
		if (allowance.known && modelId && !allowance.ids.includes(modelId)) {
			const fallback = offered[0];
			const replacement = fallback
				? ctx.modelRegistry.find(active.provider, fallback.id) ?? fallback
				: undefined;
			warnOnce(
				`revoked:${active.provider}/${modelId}`,
				`Piso: model ${active.provider}/${modelId} is no longer approved for this worker; ` +
					(replacement ? `switching to ${replacement.id}.` : "no approved model is registered yet."),
			);
			model = replacement;
		}
		if (!model) {
			if (active.model) {
				const key = `unresolved:${active.provider}/${active.model}`;
				const streak = (unresolvedStreak.get(key) ?? 0) + 1;
				unresolvedStreak.set(key, streak);
				if (catalog.length > 0 || streak >= UNRESOLVED_POLLS) {
					warnOnce(
						key,
						`Piso: default model ${active.provider}/${active.model} is not in this session's catalog ` +
							`(${catalog.length} chat models registered for ${active.provider}); keeping the current model. ` +
							"Re-save the provider in the dashboard, or clear its default model to accept the first catalog entry.",
					);
				}
			} else if (catalog.length === 0) {
				// The selected provider has no models at all: a worker override
				// pointing at a provider the dashboard never wrote into the
				// shared profile lands here. Retry silently while the catalog
				// fills in, then say it once instead of looping forever.
				const key = `empty:${active.provider}`;
				const streak = (unresolvedStreak.get(key) ?? 0) + 1;
				unresolvedStreak.set(key, streak);
				if (streak >= UNRESOLVED_POLLS) {
					warnOnce(
						key,
						`Piso: waiting for ${active.provider} model discovery; generation through the previous provider is blocked. ` +
							"Check the worker proxy and secret grant, or specify a model id in the override.",
					);
				}
			}
			// The catalog may still be filling in. Retry on the next poll
			// instead of recording the change as applied.
			return;
		}
		if (active.model) unresolvedStreak.delete(`unresolved:${active.provider}/${active.model}`);
		const applied = `${active.provider}\u0000${model.id}`;
		if (applied !== state.applied || ctx.model?.provider !== model.provider) {
			const ok = await pi.setModel(model);
			if (!ok) return;
			state.applied = applied;
		}
		// The thinking level follows the model, because pi clamps a level to the
		// capabilities of the model it is set against: applying it first would
		// judge the new level by the model being replaced. A level is applied
		// once per distinct answer rather than on every poll, so a level chosen
		// by hand mid-session survives until the dashboard's answer changes.
		// Clearing it is deliberately not mirrored here: the account level lives
		// in settings.json and only pi's own startup read can unset it.
		const level = thinkingLevel(active.thinking);
		if (level && state.appliedThinking !== level) {
			try {
				// A pi that predates thinking levels has neither of these calls;
				// it must not take the model switch down with it.
				if (pi.getThinkingLevel?.() !== level)
					pi.setThinkingLevel(level as Parameters<ExtensionAPI["setThinkingLevel"]>[0]);
				state.appliedThinking = level;
			} catch {
				// Ignore: the level is advisory, the model is not.
			}
		}
		state.signature = signature;
	};

	const schedule = (ctx: ExtensionContext): void => {
		if (state.timer) clearInterval(state.timer);
		state.timer = setInterval(() => {
			void apply(ctx, false).catch(() => {});
		}, PROFILE_POLL_MS);
	};

	pi.on("session_start", async (_event, ctx) => {
		await apply(ctx, true);
		schedule(ctx);
	});
	pi.on("before_agent_start", async (_event, ctx) => {
		// Refresh the guard's policy immediately before a turn, not only on the poll.
		await apply(ctx, true);
	});
	pi.on("agent_end", async (_event, ctx) => {
		if (state.pending) {
			state.pending = false;
			await apply(ctx, true);
		}
	});
	pi.on("session_shutdown", () => {
		if (state.timer) clearInterval(state.timer);
		state.timer = undefined;
	});
	return apply;
}

// firstModelId picks a deterministic default from the registered catalog when
// the dashboard could not name one (its catalog fetch failed).
function firstModelId(ctx: ExtensionContext, provider: string): string | undefined {
	for (const model of ctx.modelRegistry.getModelsOfType("chat", provider)) {
		if (model.id) return model.id;
	}
	return undefined;
}
