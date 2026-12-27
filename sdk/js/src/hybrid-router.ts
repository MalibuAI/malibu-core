import { createHash } from "node:crypto";
import { chmodSync, closeSync, existsSync, openSync, readFileSync, rmSync, writeSync } from "node:fs";
import { join } from "node:path";

import { ensurePrivateDir, malibuConfigDir } from "./login.js";

export type HybridLane = "malibu" | "byok";
export type HybridProvider = "anthropic" | "openai";
export type HybridPolicy = "balanced" | "conservative" | "aggressive";
export type HybridWireFormat = "anthropic" | "openai-chat" | "openai-responses";

export type HybridReason =
  | "explicit_malibu"
  | "explicit_byok"
  | "provider_bound_artifacts"
  | "fast_slot_offload"
  | "sticky_byok_cache"
  | "sticky_malibu_cache"
  | "escalation_thinking"
  | "escalation_reasoning_high"
  | "escalation_flagship_model"
  | "escalation_complexity"
  | "cold_start_byok"
  | "cold_start_malibu"
  | "byok_fallback_to_malibu";

export const DEFAULT_HYBRID_PROXY_PORT = 8474;
export const DEFAULT_HYBRID_CACHE_TTL_MS = 5 * 60 * 1000;
export const DEFAULT_HYBRID_MALIBU_MODEL = "auto";
export const DEFAULT_ANTHROPIC_BASELINE_MODEL = "claude-sonnet-4-5";
export const DEFAULT_OPENAI_BASELINE_MODEL = "gpt-4.1";
export const DEFAULT_STICKINESS_MAX_ENTRIES = 512;

export const HYBRID_POLICIES: readonly HybridPolicy[] = ["balanced", "conservative", "aggressive"];
export const HYBRID_PROVIDERS: readonly HybridProvider[] = ["anthropic", "openai"];

const OPEN_WEIGHT_PREFIXES = ["deepseek", "glm-", "qwen", "kimi", "minimax", "llama", "mistral"] as const;
const FAST_SLOT_RE = /(haiku|mini|nano|flash|small)/i;
const FLAGSHIP_MODEL_RE = /(opus|(?:^|[-_/.:])pro(?:$|[-_/.:]))/i;
const MID_TIER_MODEL_RE = /(sonnet|gpt-5|gpt-4\.1|gpt-4o|(?:^|[-_/.:])o[134](?:$|[-_/.:]))/i;

const POLICY_THRESHOLDS: Record<HybridPolicy, { coldByok: number; escalateByok: number }> = {
  conservative: { coldByok: 2, escalateByok: 4 },
  balanced: { coldByok: 5, escalateByok: 7 },
  aggressive: { coldByok: 8, escalateByok: 10 },
};

/** Approximate public list pricing (USD / 1M tokens) for offline estimation only, not billing truth. */
export interface ModelReferencePrice {
  readonly inputPerM: number;
  readonly cachedInputPerM: number;
  readonly outputPerM: number;
}

const REFERENCE_PRICES: readonly [RegExp, number, number, number][] = [
  [/opus/i, 15, 1.5, 75],
  [/sonnet/i, 3, 0.3, 15],
  [/haiku/i, 0.8, 0.08, 4],
  [/o[13]-pro/i, 20, 10, 80],
  [/gpt-5.*pro/i, 15, 1.5, 60],
  [/gpt-5-nano/i, 0.05, 0.005, 0.4],
  [/gpt-5-mini/i, 0.25, 0.025, 2],
  [/gpt-5/i, 1.25, 0.125, 10],
  [/gpt-4\.1-nano/i, 0.1, 0.025, 0.4],
  [/gpt-4\.1-mini/i, 0.4, 0.1, 1.6],
  [/gpt-4\.1/i, 2, 0.5, 8],
  [/gpt-4o-mini/i, 0.15, 0.075, 0.6],
  [/gpt-4o/i, 2.5, 1.25, 10],
  [/o3-mini|o4-mini/i, 1.1, 0.55, 4.4],
  [/\bo[13]\b/i, 2, 0.5, 8],
  [/deepseek|qwen|llama|mistral/i, 0.2, 0.05, 0.6],
  [/glm-/i, 0.25, 0.06, 0.8],
  [/kimi/i, 0.35, 0.08, 1.2],
  [/minimax/i, 0.25, 0.05, 0.9],
];

const FALLBACK_CLOSED_PRICE: ModelReferencePrice = { inputPerM: 3, cachedInputPerM: 0.3, outputPerM: 15 };
const FALLBACK_MALIBU_PRICE: ModelReferencePrice = { inputPerM: 0.25, cachedInputPerM: 0.05, outputPerM: 0.8 };

export function lookupReferencePrice(model: string, lane: HybridLane): ModelReferencePrice {
  for (const [match, inputPerM, cachedInputPerM, outputPerM] of REFERENCE_PRICES) {
    if (match.test(model)) return { inputPerM, cachedInputPerM, outputPerM };
  }
  return lane === "malibu" ? FALLBACK_MALIBU_PRICE : FALLBACK_CLOSED_PRICE;
}

const roundUsd = (v: number): number => Math.round(v * 1_000_000) / 1_000_000;

export function estimateCostUsd(model: string, lane: HybridLane, inputTokens: number, cachedInputTokens: number, outputTokens: number): number {
  const price = lookupReferencePrice(model, lane);
  const safeIn = Math.max(0, Number.isFinite(inputTokens) ? inputTokens : 0);
  const safeCached = Math.max(0, Math.min(safeIn, Number.isFinite(cachedInputTokens) ? cachedInputTokens : 0));
  const safeOut = Math.max(0, Number.isFinite(outputTokens) ? outputTokens : 0);
  return roundUsd(((safeIn - safeCached) * price.inputPerM + safeCached * price.cachedInputPerM + safeOut * price.outputPerM) / 1_000_000);
}

export function computeHybridUsageCosts(params: {
  lane: HybridLane;
  model: string;
  baselineModel: string;
  inputTokens: number;
  cachedInputTokens: number;
  outputTokens: number;
}): { estimatedActualUsd: number; estimatedClosedUsd: number; estimatedSavingsUsd: number } {
  const estimatedActualUsd = estimateCostUsd(params.model, params.lane, params.inputTokens, params.cachedInputTokens, params.outputTokens);
  const estimatedClosedUsd =
    params.lane === "byok" && params.model === params.baselineModel
      ? estimatedActualUsd
      : estimateCostUsd(params.baselineModel, "byok", params.inputTokens, params.cachedInputTokens, params.outputTokens);
  return { estimatedActualUsd, estimatedClosedUsd, estimatedSavingsUsd: roundUsd(estimatedClosedUsd - estimatedActualUsd) };
}

export interface HybridConfig {
  version: 1;
  harness?: string;
  policy?: HybridPolicy;
  malibuModel?: string;
  port?: number;
  updatedAt?: string;
}

export function hybridConfigPath(env: Record<string, string | undefined> = process.env): string {
  return join(malibuConfigDir(env), "hybrid.json");
}

export function readHybridConfig(env: Record<string, string | undefined> = process.env): HybridConfig | undefined {
  const path = hybridConfigPath(env);
  if (!existsSync(path)) return undefined;
  try {
    const parsed = JSON.parse(readFileSync(path, "utf8")) as Record<string, unknown>;
    if (!parsed || parsed.version !== 1) return undefined;
    const out: HybridConfig = { version: 1 };
    if (typeof parsed.harness === "string") out.harness = parsed.harness;
    if (typeof parsed.policy === "string" && (HYBRID_POLICIES as readonly string[]).includes(parsed.policy)) {
      out.policy = parsed.policy as HybridPolicy;
    }
    if (typeof parsed.malibuModel === "string" && parsed.malibuModel.trim() !== "") out.malibuModel = parsed.malibuModel.trim();
    if (typeof parsed.port === "number" && Number.isInteger(parsed.port) && parsed.port >= 1 && parsed.port <= 65535) {
      out.port = parsed.port;
    }
    if (typeof parsed.updatedAt === "string") out.updatedAt = parsed.updatedAt;
    return out;
  } catch {
    return undefined;
  }
}

export interface StickinessEntry {
  lane: HybridLane;
  model: string;
  reason: HybridReason;
  updatedAtMs: number;
  expiresAtMs: number;
}

/** Bounded LRU mapping opaque SHA-256 conversation keys to active lanes. Never stores prompts. */
export class HybridStickinessStore {
  private readonly maxEntries: number;
  private readonly entries = new Map<string, StickinessEntry>();

  constructor(maxEntries = DEFAULT_STICKINESS_MAX_ENTRIES) {
    if (!Number.isInteger(maxEntries) || maxEntries < 1) throw new Error("maxEntries must be a positive integer");
    this.maxEntries = maxEntries;
  }

  get size(): number { return this.entries.size; }

  get(key: string, nowMs = Date.now()): StickinessEntry | undefined {
    const entry = this.entries.get(key);
    if (!entry) return undefined;
    if (nowMs >= entry.expiresAtMs) {
      this.entries.delete(key);
      return undefined;
    }
    this.entries.delete(key);
    this.entries.set(key, entry);
    return entry;
  }

  set(key: string, entry: StickinessEntry): void {
    this.entries.delete(key);
    this.entries.set(key, entry);
    while (this.entries.size > this.maxEntries) {
      const oldest = this.entries.keys().next().value;
      if (oldest === undefined) break;
      this.entries.delete(oldest);
    }
  }

  delete(key: string): void { this.entries.delete(key); }
  clear(): void { this.entries.clear(); }
}

export interface ClassifyHybridTurnInput {
  wire: HybridWireFormat;
  provider: HybridProvider;
  body: Record<string, unknown>;
  headers?: Record<string, string | string[] | undefined>;
  policy?: HybridPolicy;
  malibuModel?: string;
  stickiness?: HybridStickinessStore;
  cacheTtlMs?: number;
  nowMs?: number;
}

export interface HybridClassification {
  lane: HybridLane;
  model: string;
  baselineClosedModel: string;
  reason: HybridReason;
  sticky: boolean;
  conversationKey: string;
}

const sha256Hex = (value: string): string => createHash("sha256").update(value, "utf8").digest("hex");

function getHeader(headers: Record<string, string | string[] | undefined> | undefined, name: string): string | undefined {
  if (!headers) return undefined;
  const target = name.toLowerCase();
  for (const [k, v] of Object.entries(headers)) {
    if (k.toLowerCase() !== target) continue;
    const raw = Array.isArray(v) ? v[0] : v;
    if (typeof raw === "string" && raw.trim() !== "") return raw.trim();
  }
  return undefined;
}

function isOpenWeightOrAuto(model: string): boolean {
  const lower = model.toLowerCase();
  return lower === "auto" || lower.startsWith("malibu/") || lower.startsWith("aa:") || OPEN_WEIGHT_PREFIXES.some((p) => lower.startsWith(p));
}

function baselineFor(rawModel: string, provider: HybridProvider): string {
  const trimmed = rawModel.trim();
  if (trimmed !== "" && !trimmed.toLowerCase().startsWith("malibu/")) {
    const stripped = trimmed.toLowerCase().startsWith("byok/") ? trimmed.slice(5).trim() : trimmed;
    if (stripped !== "" && !isOpenWeightOrAuto(stripped)) return stripped;
  }
  return provider === "anthropic" ? DEFAULT_ANTHROPIC_BASELINE_MODEL : DEFAULT_OPENAI_BASELINE_MODEL;
}

function extractTextSnippet(value: unknown, maxLen = 2048): string {
  if (typeof value === "string") return value.slice(0, maxLen);
  if (!Array.isArray(value)) return "";
  let out = "";
  for (const item of value) {
    if (out.length >= maxLen) break;
    if (typeof item === "string") out += item;
    else if (item && typeof item === "object") {
      const rec = item as Record<string, unknown>;
      if (typeof rec.text === "string") out += rec.text;
      else if (typeof rec.content === "string") out += rec.content;
    }
  }
  return out.slice(0, maxLen);
}

/** Opaque SHA-256 conversation key from headers, response IDs, or system + first user turn. */
export function deriveConversationKey(input: {
  wire: HybridWireFormat;
  body: Record<string, unknown>;
  headers?: Record<string, string | string[] | undefined>;
}): string {
  const headerId = getHeader(input.headers, "x-conversation-id");
  if (headerId) return sha256Hex(`hdr:${headerId}`);
  const prevResp = input.body.previous_response_id;
  if (typeof prevResp === "string" && prevResp.trim() !== "") return sha256Hex(`resp:${prevResp.trim()}`);
  const systemText = extractTextSnippet(input.body.system ?? input.body.instructions);
  const list = Array.isArray(input.body.messages)
    ? input.body.messages
    : Array.isArray(input.body.input)
      ? input.body.input
      : typeof input.body.input === "string"
        ? [{ role: "user", content: input.body.input }]
        : [];
  let firstUser = "";
  for (const item of list) {
    if (item && typeof item === "object" && (item as Record<string, unknown>).role === "user") {
      firstUser = extractTextSnippet((item as Record<string, unknown>).content);
      break;
    }
  }
  if (systemText !== "" || firstUser !== "") return sha256Hex(`turn:${input.wire}:${systemText}\0${firstUser}`);
  return sha256Hex(`anon:${input.wire}:${typeof input.body.model === "string" ? input.body.model.trim() : ""}`);
}

/** Detects provider-bound signed/encrypted artifacts that must stay on BYOK. */
export function hasProviderBoundArtifacts(body: Record<string, unknown>): boolean {
  if (typeof body.previous_response_id === "string" && body.previous_response_id.trim() !== "") return true;
  if (body.reasoning && typeof body.reasoning === "object") {
    const enc = (body.reasoning as Record<string, unknown>).encrypted_content;
    if (typeof enc === "string" && enc.trim() !== "") return true;
  }
  const stack: Array<{ value: unknown; depth: number }> = [];
  if (Array.isArray(body.messages)) stack.push({ value: body.messages, depth: 0 });
  if (Array.isArray(body.input)) stack.push({ value: body.input, depth: 0 });
  let visited = 0;
  while (stack.length > 0 && visited < 4096) {
    const { value, depth } = stack.pop()!;
    visited++;
    if (Array.isArray(value)) {
      if (depth < 8) for (const item of value) if (item && typeof item === "object") stack.push({ value: item, depth: depth + 1 });
      continue;
    }
    if (!value || typeof value !== "object") continue;
    const rec = value as Record<string, unknown>;
    if (rec.type === "redacted_thinking") return true;
    if (rec.type === "thinking" && typeof rec.signature === "string" && rec.signature.trim() !== "") return true;
    if (rec.type === "reasoning" && typeof rec.encrypted_content === "string" && rec.encrypted_content.trim() !== "") return true;
    if (rec.reasoning && typeof rec.reasoning === "object") {
      const enc = (rec.reasoning as Record<string, unknown>).encrypted_content;
      if (typeof enc === "string" && enc.trim() !== "") return true;
    }
    if (depth < 8) {
      if (Array.isArray(rec.content)) stack.push({ value: rec.content, depth: depth + 1 });
      if (Array.isArray(rec.output)) stack.push({ value: rec.output, depth: depth + 1 });
    }
  }
  return false;
}

function estimatePromptTokens(body: Record<string, unknown>): number {
  let chars = 0;
  const measure = (value: unknown, depth: number): void => {
    if (depth > 8 || chars > 2_000_000) return;
    if (typeof value === "string") { chars += value.length; return; }
    if (Array.isArray(value)) { for (const item of value) measure(item, depth + 1); return; }
    if (value && typeof value === "object") {
      const rec = value as Record<string, unknown>;
      for (const k of ["text", "content", "input", "instructions", "system", "arguments", "description"]) {
        if (k in rec) measure(rec[k], depth + 1);
      }
    }
  };
  for (const field of [body.system, body.instructions, body.messages, body.input, body.tools]) measure(field, 0);
  return Math.ceil(chars / 4);
}

function extractReasoningEffort(body: Record<string, unknown>): string | undefined {
  if (typeof body.reasoning_effort === "string") return body.reasoning_effort.trim().toLowerCase();
  if (body.reasoning && typeof body.reasoning === "object") {
    const eff = (body.reasoning as Record<string, unknown>).effort;
    if (typeof eff === "string") return eff.trim().toLowerCase();
  }
  return undefined;
}

function hasExplicitThinkingEnabled(body: Record<string, unknown>): boolean {
  const t = body.thinking;
  return Boolean(t && typeof t === "object" && ((t as Record<string, unknown>).type === "enabled" || (t as Record<string, unknown>).type === "adaptive"));
}

function scoreComplexity(body: Record<string, unknown>, rawModel: string): {
  score: number;
  thinkingEnabled: boolean;
  highReasoning: boolean;
  flagshipModel: boolean;
} {
  const lower = rawModel.toLowerCase();
  const thinkingEnabled = hasExplicitThinkingEnabled(body);
  const effort = extractReasoningEffort(body);
  const highReasoning = effort === "high" || effort === "xhigh";
  const flagshipModel = FLAGSHIP_MODEL_RE.test(lower);
  let score = flagshipModel ? 4 : MID_TIER_MODEL_RE.test(lower) ? 2 : !FAST_SLOT_RE.test(lower) && rawModel !== "" ? 1 : 0;
  if (thinkingEnabled) score += 3;
  if (highReasoning) score += 3;
  else if (effort === "medium") score += 1;
  const estTokens = estimatePromptTokens(body);
  score += estTokens >= 64_000 ? 3 : estTokens >= 16_000 ? 2 : estTokens >= 4_000 ? 1 : 0;
  const toolCount = Array.isArray(body.tools) ? body.tools.length : 0;
  score += toolCount >= 12 ? 2 : toolCount >= 4 ? 1 : 0;
  const depth = Array.isArray(body.messages) ? body.messages.length : Array.isArray(body.input) ? body.input.length : 1;
  score += depth >= 16 ? 2 : depth >= 6 ? 1 : 0;
  return { score, thinkingEnabled, highReasoning, flagshipModel };
}

/** Deterministically classifies a turn into `malibu` or `byok` without an extra LLM call. */
export function classifyHybridTurn(input: ClassifyHybridTurnInput): HybridClassification {
  const policy: HybridPolicy = input.policy ?? "balanced";
  const configuredMalibu = (input.malibuModel ?? DEFAULT_HYBRID_MALIBU_MODEL).trim() || DEFAULT_HYBRID_MALIBU_MODEL;
  const cacheTtlMs = input.cacheTtlMs ?? DEFAULT_HYBRID_CACHE_TTL_MS;
  const nowMs = input.nowMs ?? Date.now();
  const rawModel = typeof input.body.model === "string" ? input.body.model.trim() : "";
  const lowerModel = rawModel.toLowerCase();
  const baselineClosedModel = baselineFor(rawModel, input.provider);
  const conversationKey = deriveConversationKey({ wire: input.wire, body: input.body, headers: input.headers });

  const done = (lane: HybridLane, model: string, reason: HybridReason, sticky: boolean, save = true): HybridClassification => {
    if (save) input.stickiness?.set(conversationKey, { lane, model, reason, updatedAtMs: nowMs, expiresAtMs: nowMs + cacheTtlMs });
    return { lane, model, baselineClosedModel, reason, sticky, conversationKey };
  };

  // 1. Explicit malibu/*, auto, aa:*, or open-weight prefixes.
  // Gateway auto-routing accepts "malibu/auto" verbatim (see gateway/internal/router/auto_routing_test.go).
  if (isOpenWeightOrAuto(rawModel)) {
    const target =
      lowerModel === "malibu/auto"
        ? "malibu/auto"
        : lowerModel === "auto"
          ? configuredMalibu
          : lowerModel.startsWith("malibu/")
            ? rawModel.slice("malibu/".length).trim() || configuredMalibu
            : rawModel;
    return done("malibu", target, "explicit_malibu", false);
  }

  // 2. Explicit byok/*.
  if (lowerModel.startsWith("byok/")) {
    return done("byok", rawModel.slice("byok/".length).trim() || baselineClosedModel, "explicit_byok", false);
  }

  // 3. Provider-bound artifacts stay on BYOK.
  const byokModel = rawModel || baselineClosedModel;
  if (hasProviderBoundArtifacts(input.body)) {
    return done("byok", byokModel, "provider_bound_artifacts", true);
  }

  // 4. Score complexity before fast-slot offload so explicit thinking or high/xhigh effort escalates.
  const thresholds = POLICY_THRESHOLDS[policy];
  const complexity = scoreComplexity(input.body, rawModel);
  const activePin = input.stickiness?.get(conversationKey, nowMs);

  if (rawModel !== "" && FAST_SLOT_RE.test(lowerModel) && !complexity.thinkingEnabled && !complexity.highReasoning) {
    return done("malibu", configuredMalibu, "fast_slot_offload", false, !activePin);
  }

  // 5. Cache-aware conversation stickiness.
  if (activePin) {
    if (activePin.lane === "byok") return done("byok", rawModel || activePin.model || baselineClosedModel, "sticky_byok_cache", true);
    if (complexity.thinkingEnabled) return done("byok", byokModel, "escalation_thinking", false);
    if (complexity.highReasoning) return done("byok", byokModel, "escalation_reasoning_high", false);
    if (complexity.flagshipModel) return done("byok", byokModel, "escalation_flagship_model", false);
    if (complexity.score >= thresholds.escalateByok) return done("byok", byokModel, "escalation_complexity", false);
    return done("malibu", activePin.model || configuredMalibu, "sticky_malibu_cache", true);
  }

  // 6. Cold-start decision.
  if (complexity.thinkingEnabled) return done("byok", byokModel, "escalation_thinking", false);
  if (complexity.highReasoning) return done("byok", byokModel, "escalation_reasoning_high", false);
  if (complexity.score >= thresholds.coldByok) return done("byok", byokModel, "cold_start_byok", false);
  return done("malibu", configuredMalibu, "cold_start_malibu", false);
}

// ---------------------------------------------------------------------------
// Local aggregate usage ledger

export interface HybridUsageRecord {
  ts: string;
  lane: HybridLane;
  provider: HybridProvider;
  wire: HybridWireFormat;
  model: string;
  baselineModel: string;
  reason: HybridReason;
  inputTokens: number;
  cachedInputTokens: number;
  outputTokens: number;
  estimatedActualUsd: number;
  estimatedClosedUsd: number;
  estimatedSavingsUsd: number;
}

export interface HybridUsageInput {
  ts?: string;
  lane: HybridLane;
  provider: HybridProvider;
  wire: HybridWireFormat;
  model: string;
  baselineModel: string;
  reason: HybridReason;
  inputTokens: number;
  cachedInputTokens?: number;
  outputTokens: number;
}

export interface HybridUsageSummary {
  requests: number;
  malibuRequests: number;
  byokRequests: number;
  malibuShare: number;
  inputTokens: number;
  cachedInputTokens: number;
  outputTokens: number;
  estimatedActualUsd: number;
  estimatedClosedUsd: number;
  estimatedSavingsUsd: number;
  byReason: Record<string, number>;
  byModel: Record<string, { requests: number; lane: HybridLane; estimatedActualUsd: number; estimatedSavingsUsd: number }>;
}

export function hybridUsagePath(env: Record<string, string | undefined> = process.env): string {
  return join(malibuConfigDir(env), "hybrid-usage.jsonl");
}

function isValidUsageRecord(value: unknown): value is HybridUsageRecord {
  if (!value || typeof value !== "object") return false;
  const r = value as Record<string, unknown>;
  return (
    typeof r.ts === "string" &&
    (r.lane === "malibu" || r.lane === "byok") &&
    (r.provider === "anthropic" || r.provider === "openai") &&
    (r.wire === "anthropic" || r.wire === "openai-chat" || r.wire === "openai-responses") &&
    typeof r.model === "string" &&
    typeof r.baselineModel === "string" &&
    typeof r.reason === "string" &&
    typeof r.inputTokens === "number" &&
    typeof r.cachedInputTokens === "number" &&
    typeof r.outputTokens === "number" &&
    typeof r.estimatedActualUsd === "number" &&
    typeof r.estimatedClosedUsd === "number" &&
    typeof r.estimatedSavingsUsd === "number"
  );
}

/** Append-only JSONL ledger (0600 file in 0700 dir) writing allowlisted numeric/metadata fields only. */
export class HybridUsageStore {
  readonly path: string;

  constructor(pathOrEnv?: string | Record<string, string | undefined>) {
    this.path = typeof pathOrEnv === "string" ? pathOrEnv : hybridUsagePath(pathOrEnv);
  }

  append(input: HybridUsageInput): HybridUsageRecord {
    const inputTokens = Math.max(0, Math.round(Number.isFinite(input.inputTokens) ? input.inputTokens : 0));
    const cachedInputTokens = Math.max(0, Math.min(inputTokens, Math.round(Number.isFinite(input.cachedInputTokens ?? 0) ? (input.cachedInputTokens ?? 0) : 0)));
    const outputTokens = Math.max(0, Math.round(Number.isFinite(input.outputTokens) ? input.outputTokens : 0));
    const costs = computeHybridUsageCosts({ lane: input.lane, model: input.model, baselineModel: input.baselineModel, inputTokens, cachedInputTokens, outputTokens });
    const record: HybridUsageRecord = {
      ts: input.ts ?? new Date().toISOString(),
      lane: input.lane,
      provider: input.provider,
      wire: input.wire,
      model: input.model,
      baselineModel: input.baselineModel,
      reason: input.reason,
      inputTokens,
      cachedInputTokens,
      outputTokens,
      ...costs,
    };
    ensurePrivateDir(join(this.path, ".."));
    const fd = openSync(this.path, "a", 0o600);
    try { writeSync(fd, JSON.stringify(record) + "\n", undefined, "utf8"); } finally { closeSync(fd); }
    if (process.platform !== "win32") chmodSync(this.path, 0o600);
    return record;
  }

  readAll(): HybridUsageRecord[] {
    if (!existsSync(this.path)) return [];
    let raw: string;
    try { raw = readFileSync(this.path, "utf8"); } catch { return []; }
    const out: HybridUsageRecord[] = [];
    for (const line of raw.split("\n")) {
      const trimmed = line.trim();
      if (trimmed === "") continue;
      try {
        const parsed = JSON.parse(trimmed) as unknown;
        if (isValidUsageRecord(parsed)) out.push(parsed);
      } catch {
        // Skip malformed lines.
      }
    }
    return out;
  }

  reset(): void { rmSync(this.path, { force: true }); }
}

export function summarizeHybridUsage(records: readonly HybridUsageRecord[], options: { sinceMs?: number } = {}): HybridUsageSummary {
  const sinceMs = options.sinceMs;
  let requests = 0, malibuRequests = 0, byokRequests = 0, inputTokens = 0, cachedInputTokens = 0, outputTokens = 0;
  let estimatedActualUsd = 0, estimatedClosedUsd = 0, estimatedSavingsUsd = 0;
  const byReason: Record<string, number> = {};
  const byModel: HybridUsageSummary["byModel"] = {};

  for (const r of records) {
    if (sinceMs !== undefined) {
      const tsMs = Date.parse(r.ts);
      if (!Number.isFinite(tsMs) || tsMs < sinceMs) continue;
    }
    requests++;
    if (r.lane === "malibu") malibuRequests++; else byokRequests++;
    inputTokens += r.inputTokens;
    cachedInputTokens += r.cachedInputTokens;
    outputTokens += r.outputTokens;
    estimatedActualUsd += r.estimatedActualUsd;
    estimatedClosedUsd += r.estimatedClosedUsd;
    estimatedSavingsUsd += r.estimatedSavingsUsd;
    byReason[r.reason] = (byReason[r.reason] ?? 0) + 1;
    const key = `${r.lane}:${r.model}`;
    const existing = byModel[key];
    if (existing) {
      existing.requests++;
      existing.estimatedActualUsd = roundUsd(existing.estimatedActualUsd + r.estimatedActualUsd);
      existing.estimatedSavingsUsd = roundUsd(existing.estimatedSavingsUsd + r.estimatedSavingsUsd);
    } else {
      byModel[key] = { requests: 1, lane: r.lane, estimatedActualUsd: roundUsd(r.estimatedActualUsd), estimatedSavingsUsd: roundUsd(r.estimatedSavingsUsd) };
    }
  }

  return {
    requests,
    malibuRequests,
    byokRequests,
    malibuShare: requests === 0 ? 0 : Math.round((malibuRequests / requests) * 1000) / 1000,
    inputTokens,
    cachedInputTokens,
    outputTokens,
    estimatedActualUsd: roundUsd(estimatedActualUsd),
    estimatedClosedUsd: roundUsd(estimatedClosedUsd),
    estimatedSavingsUsd: roundUsd(estimatedSavingsUsd),
    byReason,
    byModel,
  };
}

const fmtUsd = (v: number): string => `$${v.toFixed(4)}`;

export function renderHybridUsageTable(s: HybridUsageSummary): string {
  const lines = [
    "Malibu Hybrid Routing Usage (approximate list-price estimates, not billing truth)",
    `  Requests:      ${s.requests} (malibu: ${s.malibuRequests}, byok: ${s.byokRequests}, share: ${(s.malibuShare * 100).toFixed(1)}%)`,
    `  Tokens:        ${s.inputTokens} in (${s.cachedInputTokens} cached), ${s.outputTokens} out`,
    `  Est. actual:   ${fmtUsd(s.estimatedActualUsd)}  closed: ${fmtUsd(s.estimatedClosedUsd)}  savings: ${fmtUsd(s.estimatedSavingsUsd)}`,
  ];
  const models = Object.keys(s.byModel).sort();
  if (models.length > 0) {
    lines.push("", "  Model                        Lane    Reqs   Actual     Savings");
    for (const k of models) {
      const e = s.byModel[k]!;
      lines.push(`  ${k.slice(k.indexOf(":") + 1).slice(0, 27).padEnd(27)}  ${e.lane.padEnd(6)}  ${String(e.requests).padStart(5)}  ${fmtUsd(e.estimatedActualUsd).padStart(9)}  ${fmtUsd(e.estimatedSavingsUsd).padStart(9)}`);
    }
  }
  const reasons = Object.keys(s.byReason).sort();
  if (reasons.length > 0) lines.push("", "  Reasons:", ...reasons.map((r) => `    ${r.padEnd(26)} ${s.byReason[r]}`));
  return lines.join("\n");
}
