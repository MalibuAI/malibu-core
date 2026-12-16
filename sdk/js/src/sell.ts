import * as readline from "node:readline/promises";
import { DEFAULT_DISCOVERY_TIMEOUT_MS, DEFAULT_MALIBU_ORIGIN } from "./key-manager.js";

export interface SellCliIO {
  readonly stdout: (text: string) => void;
  readonly stderr: (text: string) => void;
  readonly isTTY?: boolean;
  readonly env?: Record<string, string | undefined>;
  readonly fetch?: typeof globalThis.fetch;
  readonly prompt?: (question: string) => Promise<string>;
}

const SELL_USAGE = `Usage:
  malibu sell --provider <id> --key-env <ENV_VAR> [options]

Checks a provider API key locally (--check-only) or lists it on the Malibu
Seller Marketplace (SPEC-056). API keys are read only from environment
variables and are never printed to stdout, stderr, or logs.

Options:
  --provider <id>               Curated provider ID (e.g. openai, groq, openrouter)
  --key-env <ENV_VAR>           Environment variable holding the provider API key
  --check-only                  Probe provider directly from this machine without uploading key to Malibu
  --models <m1,m2,...>          Comma-separated model IDs to check/list (default: all supported/discovered)
  --discount <N>                Whole-number discount percent off Malibu list price (default: 50)
  --daily-cap <USD>             Optional daily spend cap in USD (default: 0 = uncapped)
  --region <region>             Provider region (required for aws_bedrock_mantle)
  --url, --base-url <url>       Malibu Gateway origin (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN})
  --seller-key-env <ENV_VAR>    Env var holding ml_seller_ or Console bearer key (default: MALIBU_SELLER_API_KEY)
  --wallet-address <0x...>      Base wallet address for SIWE challenge / session key mint
  --wallet-nonce <nonce>        SIWE challenge nonce (with --wallet-signature)
  --wallet-signature <0x...>    EIP-191 personal_sign signature for SIWE challenge
  --ack-provider-terms          Confirm provider terms permit API resale (SPEC-056)
  --ack-persists-state          Confirm provider may keep records of buyers' calls (SPEC-056)
  --yes                         Non-interactive mode (requires both --ack-* flags)
  --json                        Emit structured JSON output
  --timeout-ms <ms>             Per-request timeout in ms (default: ${DEFAULT_DISCOVERY_TIMEOUT_MS})
  -h, --help                    Show this help message
`;

interface ParsedSellArgs {
  readonly help: boolean;
  readonly provider?: string;
  readonly keyEnv?: string;
  readonly checkOnly: boolean;
  readonly models: readonly string[];
  readonly discount?: number;
  readonly dailyCapUsd: number;
  readonly region?: string;
  readonly baseURL?: string;
  readonly sellerKeyEnv: string;
  readonly walletAddress?: string;
  readonly walletNonce?: string;
  readonly walletSignature?: string;
  readonly ackProviderTerms: boolean;
  readonly ackPersistsState: boolean;
  readonly yes: boolean;
  readonly json: boolean;
  readonly timeoutMs: number;
}

interface ProviderModelInfo {
  readonly model_id: string;
  readonly display_name?: string;
}

interface ProviderInfo {
  readonly id: string;
  readonly name: string;
  readonly base_url: string;
  readonly live_routing_supported?: boolean;
  readonly verified?: boolean;
  readonly requires_region?: boolean;
  readonly allowed_regions?: readonly string[];
  readonly supported_models?: readonly ProviderModelInfo[];
}

interface ProvidersResponse {
  readonly providers?: readonly ProviderInfo[];
  readonly min_discount_percent?: number;
  readonly max_discount_percent?: number;
  readonly default_discount_percent?: number;
  readonly seller_terms_version?: string;
}

export function redactSecrets(text: string, secrets: readonly (string | undefined)[]): string {
  let out = text;
  for (const s of secrets) {
    const trimmed = s?.trim();
    if (trimmed && trimmed.length >= 6) {
      out = out.split(trimmed).join("[REDACTED]");
    }
  }
  return out;
}

function parseSellArgs(args: readonly string[]): ParsedSellArgs {
  let help = false;
  let provider: string | undefined;
  let keyEnv: string | undefined;
  let checkOnly = false;
  let models: string[] = [];
  let discount: number | undefined;
  let dailyCapUsd = 0;
  let region: string | undefined;
  let baseURL: string | undefined;
  let sellerKeyEnv = "MALIBU_SELLER_API_KEY";
  let walletAddress: string | undefined;
  let walletNonce: string | undefined;
  let walletSignature: string | undefined;
  let ackProviderTerms = false;
  let ackPersistsState = false;
  let yes = false;
  let json = false;
  let timeoutMs = DEFAULT_DISCOVERY_TIMEOUT_MS;

  const takeValue = (flag: string, idx: number): string => {
    const next = args[idx + 1];
    if (next === undefined || next.startsWith("-")) {
      throw new Error(`missing value for ${flag}`);
    }
    return next;
  };

  for (let i = 0; i < args.length; i++) {
    const arg = args[i]!;
    if (arg === "-h" || arg === "--help") {
      help = true;
    } else if (arg === "--provider") {
      provider = takeValue(arg, i).trim().toLowerCase();
      i++;
    } else if (arg === "--key-env") {
      keyEnv = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--check-only") {
      checkOnly = true;
    } else if (arg === "--models") {
      models = takeValue(arg, i)
        .split(",")
        .map((m) => m.trim())
        .filter(Boolean);
      i++;
    } else if (arg === "--discount") {
      const n = Number(takeValue(arg, i));
      if (!Number.isInteger(n) || n < 1 || n > 99) {
        throw new Error("--discount must be a whole number between 1 and 99");
      }
      discount = n;
      i++;
    } else if (arg === "--daily-cap") {
      const n = Number(takeValue(arg, i));
      if (!Number.isFinite(n) || n < 0 || n > 1_000_000) {
        throw new Error("--daily-cap must be a number between 0 and 1000000");
      }
      dailyCapUsd = n;
      i++;
    } else if (arg === "--region") {
      region = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--url" || arg === "--base-url") {
      baseURL = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--seller-key-env") {
      sellerKeyEnv = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--wallet-address") {
      walletAddress = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--wallet-nonce") {
      walletNonce = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--wallet-signature") {
      walletSignature = takeValue(arg, i).trim();
      i++;
    } else if (arg === "--ack-provider-terms") {
      ackProviderTerms = true;
    } else if (arg === "--ack-persists-state") {
      ackPersistsState = true;
    } else if (arg === "--yes" || arg === "-y") {
      yes = true;
    } else if (arg === "--json") {
      json = true;
    } else if (arg === "--timeout-ms") {
      const n = Number(takeValue(arg, i));
      if (!Number.isInteger(n) || n < 100 || n > 120_000) {
        throw new Error("--timeout-ms must be an integer in [100, 120000]");
      }
      timeoutMs = n;
      i++;
    } else {
      throw new Error(`unknown option: ${arg}`);
    }
  }

  return {
    help,
    provider,
    keyEnv,
    checkOnly,
    models,
    discount,
    dailyCapUsd,
    region,
    baseURL,
    sellerKeyEnv,
    walletAddress,
    walletNonce,
    walletSignature,
    ackProviderTerms,
    ackPersistsState,
    yes,
    json,
    timeoutMs,
  };
}

async function fetchJSON(
  fetchFn: typeof globalThis.fetch,
  url: string,
  init: RequestInit,
  timeoutMs: number,
): Promise<{ ok: boolean; status: number; data: Record<string, unknown> | null; rawText: string }> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetchFn(url, { ...init, signal: controller.signal, redirect: "manual" });
    const rawText = await res.text();
    let data: Record<string, unknown> | null = null;
    try {
      const parsed = JSON.parse(rawText);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        data = parsed as Record<string, unknown>;
      }
    } catch {
      // non-JSON response
    }
    return { ok: res.ok, status: res.status, data, rawText };
  } finally {
    clearTimeout(timer);
  }
}

function resolveUpstreamModelId(providerId: string, canonicalModel: string): string {
  const directStrip = new Set([
    "openai",
    "google_ai_studio",
    "moonshot",
    "deepseek",
    "zai",
    "zai_coding",
    "mistral",
    "alibaba_dashscope_cn",
    "meta_llama",
  ]);
  if (directStrip.has(providerId)) {
    const idx = canonicalModel.indexOf("/");
    if (idx >= 0 && idx + 1 < canonicalModel.length) {
      return canonicalModel.slice(idx + 1);
    }
  }
  return canonicalModel;
}

const AWS_REGION_RE = /^[a-z]{2}-[a-z]+-[0-9]+$/;

// Static client-side host allowlist for --check-only so a spoofed /v1/seller/providers
// response can never redirect a local provider key to an arbitrary HTTPS host.
const CHECK_ONLY_ALLOWED_HOST_BY_PROVIDER: Readonly<Record<string, string>> = Object.freeze({
  openai: "api.openai.com",
  google_ai_studio: "generativelanguage.googleapis.com",
  moonshot: "api.moonshot.ai",
  zai: "api.z.ai",
  zai_coding: "api.z.ai",
  mistral: "api.mistral.ai",
  alibaba_dashscope_cn: "dashscope.aliyuncs.com",
  meta_llama: "api.meta.ai",
  venice: "api.venice.ai",
  openrouter: "openrouter.ai",
  together: "api.together.xyz",
  fireworks: "api.fireworks.ai",
  deepseek: "api.deepseek.com",
  groq: "api.groq.com",
  akashml: "api.akashml.com",
  concentrate: "api.concentrate.ai",
  bankr: "llm.bankr.bot",
  uncensored_ai: "api.uncensored.com",
  mordiem: "api.mordiem.com",
  engy: "api.engy.ai",
  capminal: "gw.capminal.ai",
  baseten: "inference.baseten.co",
  ollama_cloud: "ollama.com",
  morpheus: "api.mor.org",
  cheaperinference: "api.cheaperinference.com",
  jatevo: "jatevo.ai",
  aiflow: "api.tryaiflow.io",
  dolphin: "lighthouse.dphn.ai",
  blazeapi: "api.blazeapi.org",
  inferhub: "api.inferhub.dev",
  neuralwatt: "api.neuralwatt.com",
  oneapi: "api.oneapi.id",
  orbio: "api.orbio.so",
  pareto_inference: "api.paretoinference.com",
  dot: "api.usedot.xyz",
  zerog_compute: "router-api.0g.ai",
  nararouter: "router.bynara.id",
  softforge: "softforge.cc",
});

function validateCheckOnlyBaseUrl(providerId: string, rawBaseUrl: string): string {
  let u: URL;
  try {
    u = new URL(rawBaseUrl);
  } catch {
    throw new Error("provider base_url is not a valid URL");
  }
  if (u.protocol !== "https:" || u.username || u.password || u.search || u.hash || (u.port && u.port !== "443")) {
    throw new Error("provider base_url must be plain HTTPS on port 443");
  }
  const host = u.hostname.toLowerCase();
  if (providerId === "aws_bedrock_mantle") {
    if (!/^bedrock-mantle\.[a-z]{2}-[a-z]+-[0-9]+\.api\.aws$/.test(host)) {
      throw new Error(`refusing non-allowlisted host "${host}" for ${providerId}`);
    }
    return rawBaseUrl.replace(/\/+$/, "");
  }
  const expected = CHECK_ONLY_ALLOWED_HOST_BY_PROVIDER[providerId];
  if (!expected || host !== expected) {
    throw new Error(`refusing non-allowlisted host "${host}" for ${providerId}`);
  }
  return rawBaseUrl.replace(/\/+$/, "");
}

function resolveLocalBaseUrl(prov: ProviderInfo, region?: string): string {
  if (prov.id === "aws_bedrock_mantle" && region) {
    if (!AWS_REGION_RE.test(region)) {
      throw new Error(`invalid AWS region "${region}"`);
    }
    return `https://bedrock-mantle.${region}.api.aws/v1`;
  }
  return prov.base_url;
}

async function defaultPrompt(question: string): Promise<string> {
  const rl = readline.createInterface({ input: process.stdin, output: process.stderr });
  try {
    return await rl.question(question);
  } finally {
    rl.close();
  }
}

export async function runMalibuSellCli(args: readonly string[], io: SellCliIO): Promise<number> {
  let parsed: ParsedSellArgs;
  try {
    parsed = parseSellArgs(args);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${SELL_USAGE}`);
    return 2;
  }

  if (parsed.help) {
    io.stdout(SELL_USAGE);
    return 0;
  }

  const env = io.env ?? {};
  const fetchFn = io.fetch ?? globalThis.fetch;
  const origin = (parsed.baseURL ?? env.MALIBU_BASE_URL ?? DEFAULT_MALIBU_ORIGIN).replace(/\/+$/, "");

  if (!parsed.provider) {
    io.stderr("Error: --provider <id> is required.\n\n" + SELL_USAGE);
    return 2;
  }
  if (!parsed.keyEnv) {
    io.stderr("Error: --key-env <ENV_VAR> is required (API keys are read from env vars only).\n\n" + SELL_USAGE);
    return 2;
  }

  const providerApiKey = (env[parsed.keyEnv] ?? "").trim();
  if (!providerApiKey) {
    io.stderr(`Error: environment variable ${parsed.keyEnv} is empty or unset.\n`);
    return 2;
  }

  const secrets: (string | undefined)[] = [providerApiKey, parsed.walletSignature];
  const safeErr = (msg: string): void => {
    io.stderr(redactSecrets(msg, secrets) + "\n");
  };

  try {
  // 1. Fetch curated providers & discount bounds from Malibu Gateway (unauthenticated).
  const provRes = await fetchJSON(
    fetchFn,
    `${origin}/v1/seller/providers`,
    { method: "GET", headers: { Accept: "application/json" } },
    parsed.timeoutMs,
  );
  if (!provRes.ok || !provRes.data) {
    safeErr(`Error: failed to fetch seller providers (HTTP ${provRes.status}).`);
    return 1;
  }
  const catalog = provRes.data as unknown as ProvidersResponse;
  const prov = (catalog.providers ?? []).find((p) => p.id === parsed.provider);
  if (!prov) {
    safeErr(`Error: provider "${parsed.provider}" is not on Malibu's live allowlist.`);
    return 2;
  }
  if (prov.requires_region) {
    if (!parsed.region) {
      safeErr(`Error: --region <region> is required for ${prov.id}.${prov.allowed_regions?.length ? ` Allowed: ${prov.allowed_regions.join(", ")}` : ""}`);
      return 2;
    }
    if (!AWS_REGION_RE.test(parsed.region) || (prov.allowed_regions && !prov.allowed_regions.includes(parsed.region))) {
      safeErr(`Error: unsupported region "${parsed.region}" for ${prov.id}.${prov.allowed_regions?.length ? ` Allowed: ${prov.allowed_regions.join(", ")}` : ""}`);
      return 2;
    }
  }

  const candidateModels =
    parsed.models.length > 0
      ? parsed.models
      : (prov.supported_models ?? []).map((m) => m.model_id);
  if (candidateModels.length === 0) {
    safeErr(`Error: no candidate models found for provider "${prov.id}".`);
    return 2;
  }

  // 2. --check-only mode: probe provider directly from local machine; NEVER upload key to Malibu.
  if (parsed.checkOnly) {
    let localBase: string;
    try {
      localBase = validateCheckOnlyBaseUrl(prov.id, resolveLocalBaseUrl(prov, parsed.region));
    } catch (err) {
      safeErr(`Error: ${err instanceof Error ? err.message : String(err)}`);
      return 1;
    }
    const results: Array<{
      model_id: string;
      ok: boolean;
      status_code: number;
      latency_ms: number;
      reported_model?: string;
      error?: string;
    }> = [];
    for (const modelId of candidateModels) {
      const upstreamModel = resolveUpstreamModelId(prov.id, modelId);
      const t0 = Date.now();
      try {
        const res = await fetchJSON(
          fetchFn,
          `${localBase}/chat/completions`,
          {
            method: "POST",
            headers: {
              "Content-Type": "application/json",
              Authorization: `Bearer ${providerApiKey}`,
            },
            body: JSON.stringify({
              model: upstreamModel,
              max_tokens: 1,
              messages: [{ role: "user", content: "ok" }],
            }),
          },
          parsed.timeoutMs,
        );
        const latencyMs = Date.now() - t0;
        const reported = typeof res.data?.model === "string" ? res.data.model : undefined;
        if (res.ok && reported) {
          results.push({ model_id: modelId, ok: true, status_code: res.status, latency_ms: latencyMs, reported_model: reported });
        } else {
          const errDetail = res.ok ? "missing model field in response" : `HTTP ${res.status}`;
          results.push({ model_id: modelId, ok: false, status_code: res.status, latency_ms: latencyMs, error: errDetail });
        }
      } catch (err) {
        const latencyMs = Date.now() - t0;
        results.push({
          model_id: modelId,
          ok: false,
          status_code: 0,
          latency_ms: latencyMs,
          error: redactSecrets(err instanceof Error ? err.message : String(err), secrets),
        });
      }
    }
    const passed = results.filter((r) => r.ok).length;
    if (parsed.json) {
      io.stdout(JSON.stringify({ mode: "check_only", provider: prov.id, uploaded_to_malibu: false, passed, total: results.length, results }, null, 2) + "\n");
    } else {
      io.stdout(`Local check-only probe for ${prov.name} (${prov.id}) - key NOT sent to Malibu:\n`);
      for (const r of results) {
        const mark = r.ok ? "PASS" : "FAIL";
        const detail = r.ok ? `${r.latency_ms}ms` : (r.error ?? `HTTP ${r.status_code}`);
        io.stdout(`  [${mark}] ${r.model_id} (${detail})\n`);
      }
      io.stdout(`Summary: ${passed}/${results.length} models passed.\n`);
    }
    return passed > 0 ? 0 : 1;
  }

  // 3. Validate discount bounds before prompting or minting a SIWE session key.
  const minD = catalog.min_discount_percent ?? 30;
  const maxD = catalog.max_discount_percent ?? 95;
  const defD = catalog.default_discount_percent ?? 50;
  const discountPct = parsed.discount ?? defD;
  if (discountPct < minD || discountPct > maxD) {
    safeErr(`Error: --discount ${discountPct} is outside allowed range [${minD}, ${maxD}].`);
    return 2;
  }

  // 4. Live listing requires explicit SPEC-056 resale acknowledgements.
  let ackTerms = parsed.ackProviderTerms;
  let ackPersists = parsed.ackPersistsState;
  if (!ackTerms || !ackPersists) {
    if (parsed.yes || (!io.isTTY && !io.prompt)) {
      safeErr("Error: listing requires both --ack-provider-terms and --ack-persists-state (SPEC-056).");
      return 2;
    }
    const ask = io.prompt ?? defaultPrompt;
    if (!ackTerms) {
      const a1 = (await ask("Confirm your provider's terms allow API resale (y/N): ")).trim().toLowerCase();
      if (a1 !== "y" && a1 !== "yes") {
        safeErr("Aborted: provider resale acknowledgement is required.");
        return 2;
      }
      ackTerms = true;
    }
    if (!ackPersists) {
      const a2 = (await ask("Confirm you accept the provider may keep records of buyers' requests on your account (y/N): ")).trim().toLowerCase();
      if (a2 !== "y" && a2 !== "yes") {
        safeErr("Aborted: persistence acknowledgement is required.");
        return 2;
      }
      ackPersists = true;
    }
  }

  // 4. Seller authentication: existing key from env, or SIWE challenge / session key mint.
  let sellerBearer = (env[parsed.sellerKeyEnv] ?? "").trim();
  let mintedSessionKey = false;
  if (sellerBearer) secrets.push(sellerBearer);

  if (!sellerBearer) {
    if (!parsed.walletAddress) {
      safeErr(`Error: set ${parsed.sellerKeyEnv} or pass --wallet-address <0x...> for SIWE sign-in.`);
      return 2;
    }
    if (!parsed.walletSignature || !parsed.walletNonce) {
      const chRes = await fetchJSON(
        fetchFn,
        `${origin}/v1/seller/auth/challenge`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ address: parsed.walletAddress }),
        },
        parsed.timeoutMs,
      );
      if (!chRes.ok || !chRes.data) {
        safeErr(`Error: failed to request SIWE challenge (HTTP ${chRes.status}).`);
        return 1;
      }
      if (parsed.json) {
        io.stdout(JSON.stringify({ step: "sign_challenge", ...chRes.data }, null, 2) + "\n");
      } else {
        io.stdout("Sign this SIWE message with your Base wallet (EIP-191 personal_sign), then re-run with --wallet-nonce and --wallet-signature:\n\n");
        io.stdout(`${String(chRes.data.message ?? "")}\n\nNonce: ${String(chRes.data.nonce ?? "")}\n`);
      }
      return 0;
    }
    const mintRes = await fetchJSON(
      fetchFn,
      `${origin}/v1/seller/auth/keys`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          address: parsed.walletAddress,
          nonce: parsed.walletNonce,
          signature: parsed.walletSignature,
          label: "Malibu CLI",
          session: true,
        }),
      },
      parsed.timeoutMs,
    );
    if (!mintRes.ok || typeof mintRes.data?.api_key !== "string") {
      safeErr(`Error: SIWE key mint failed (HTTP ${mintRes.status}).`);
      return 1;
    }
    sellerBearer = mintRes.data.api_key;
    mintedSessionKey = true;
    secrets.push(sellerBearer);
  }

  const authHeaders = {
    "Content-Type": "application/json",
    Authorization: `Bearer ${sellerBearer}`,
  };

  try {
    // 5. Discover servable models via Malibu Gateway.
    const discoverBody: Record<string, unknown> = {
      provider_id: prov.id,
      api_key: providerApiKey,
    };
    if (parsed.region) discoverBody.region = parsed.region;
    if (parsed.models.length > 0) discoverBody.models = parsed.models;

    const discRes = await fetchJSON(
      fetchFn,
      `${origin}/v1/seller/discover`,
      { method: "POST", headers: authHeaders, body: JSON.stringify(discoverBody) },
      parsed.timeoutMs,
    );
    if (!discRes.ok || !discRes.data) {
      const code = (discRes.data?.error as Record<string, unknown> | undefined)?.code ?? `http_${discRes.status}`;
      safeErr(`Error: discover failed (${String(code)}).`);
      return 1;
    }
    const discResults = Array.isArray(discRes.data.results) ? (discRes.data.results as Array<{ model_id?: string; ok?: boolean }>) : [];
    const passingModels = discResults.filter((r) => r.ok && typeof r.model_id === "string").map((r) => r.model_id!);
    if (passingModels.length === 0) {
      safeErr("Error: no models passed live check for this key.");
      return 1;
    }

    // 6. List passing models via POST /v1/seller/offers/bulk.
    const bulkBody: Record<string, unknown> = {
      provider_id: prov.id,
      api_key: providerApiKey,
      models: passingModels,
      discount_percent: discountPct,
      cap_daily_usd: parsed.dailyCapUsd,
      ack_provider_terms: true,
      ack_persists_state: true,
    };
    if (parsed.region) bulkBody.region = parsed.region;

    const createRes = await fetchJSON(
      fetchFn,
      `${origin}/v1/seller/offers/bulk`,
      { method: "POST", headers: authHeaders, body: JSON.stringify(bulkBody) },
      parsed.timeoutMs,
    );
    if (!createRes.ok || !createRes.data) {
      const code = (createRes.data?.error as Record<string, unknown> | undefined)?.code ?? `http_${createRes.status}`;
      safeErr(`Error: offer creation failed (${String(code)}).`);
      return 1;
    }

    const offers = Array.isArray(createRes.data.offers) ? createRes.data.offers : [];
    const failures = Array.isArray(createRes.data.failures) ? createRes.data.failures : [];
    if (parsed.json) {
      io.stdout(JSON.stringify({ mode: "live", provider: prov.id, discount_percent: discountPct, daily_cap_usd: parsed.dailyCapUsd, offers, failures }, null, 2) + "\n");
    } else {
      io.stdout(`Listed ${offers.length} offer(s) on ${prov.name} at ${discountPct}% discount.\n`);
      if (failures.length > 0) {
        io.stdout(`${failures.length} model(s) failed to list.\n`);
      }
    }
    return offers.length > 0 ? 0 : 1;
  } finally {
    // 7. Always revoke minted session key on exit (best effort, never prints the key).
    if (mintedSessionKey && sellerBearer) {
      try {
        const rev = await fetchJSON(
          fetchFn,
          `${origin}/v1/seller/auth/keys/current`,
          { method: "DELETE", headers: { Authorization: `Bearer ${sellerBearer}` } },
          Math.min(parsed.timeoutMs, 5_000),
        );
        if (!rev.ok) {
          safeErr(`Warning: could not revoke temporary seller session key (HTTP ${rev.status}); it expires automatically in 24h.`);
        }
      } catch {
        safeErr("Warning: could not revoke temporary seller session key due to network error; it expires automatically in 24h.");
      }
    }
  }
  } catch (err) {
    safeErr(`Error: ${err instanceof Error ? err.message : String(err)}`);
    return 1;
  }
}
