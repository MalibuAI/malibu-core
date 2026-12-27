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

const OPEN_WEIGHT_PREFIXES = [
  "deepseek",
  "glm-",
  "qwen",
  "kimi",
  "minimax",
  "llama",
  "mistral",
] as const;

const FAST_SLOT_RE = /(haiku|mini|nano|flash|small)/i;
const FLAGSHIP_MODEL_RE = /(opus|(?:^|[-_/.:])pro(?:$|[-_/.:]))/i;
const MID_TIER_MODEL_RE = /(sonnet|gpt-5|gpt-4\.1|gpt-4o|(?:^|[-_/.:])o[134](?:$|[-_/.:]))/i;

const POLICY_THRESHOLDS: Record<HybridPolicy, { coldByok: number; escalateByok: number }> = {
  conservative: { coldByok: 2, escalateByok: 4 },
  balanced: { coldByok: 5, escalateByok: 7 },
  aggressive: { coldByok: 8, escalateByok: 10 },
};

/** Public reference list pricing in USD per 1,000,000 tokens. */
export interface ModelReferencePrice {
  readonly inputPerM: number;
  readonly cachedInputPerM: number;
  readonly outputPerM: number;
}

const REFERENCE_PRICES: readonly { match: RegExp; price: ModelReferencePrice }[] = [
  // Anthropic closed reference pricing
  { match: /opus/i, price: { inputPerM: 15, cachedInputPerM: 1.5, outputPerM: 75 } },
  { match: /sonnet/i, price: { inputPerM: 3, cachedInputPerM: 0.3, outputPerM: 15 } },
  { match: /haiku/i, price: { inputPerM: 0.8, cachedInputPerM: 0.08, outputPerM: 4 } },
  // OpenAI closed reference pricing
  { match: /o[13]-pro/i, price: { inputPerM: 20, cachedInputPerM: 10, outputPerM: 80 } },
  { match: /gpt-5.*pro/i, price: { inputPerM: 15, cachedInputPerM: 1.5, outputPerM: 60 } },
  { match: /gpt-5-nano/i, price: { inputPerM: 0.05, cachedInputPerM: 0.005, outputPerM: 0.4 } },
  { match: /gpt-5-mini/i, price: { inputPerM: 0.25, cachedInputPerM: 0.025, outputPerM: 2 } },
  { match: /gpt-5/i, price: { inputPerM: 1.25, cachedInputPerM: 0.125, outputPerM: 10 } },
  { match: /gpt-4\.1-nano/i, price: { inputPerM: 0.1, cachedInputPerM: 0.025, outputPerM: 0.4 } },
  { match: /gpt-4\.1-mini/i, price: { inputPerM: 0.4, cachedInputPerM: 0.1, outputPerM: 1.6 } },
  { match: /gpt-4\.1/i, price: { inputPerM: 2, cachedInputPerM: 0.5, outputPerM: 8 } },
  { match: /gpt-4o-mini/i, price: { inputPerM: 0.15, cachedInputPerM: 0.075, outputPerM: 0.6 } },
  { match: /gpt-4o/i, price: { inputPerM: 2.5, cachedInputPerM: 1.25, outputPerM: 10 } },
  { match: /o3-mini|o4-mini/i, price: { inputPerM: 1.1, cachedInputPerM: 0.55, outputPerM: 4.4 } },
  { match: /\bo[13]\b/i, price: { inputPerM: 2, cachedInputPerM: 0.5, outputPerM: 8 } },
  // Open-weight reference pricing (Malibu lane)
  { match: /deepseek/i, price: { inputPerM: 0.2, cachedInputPerM: 0.05, outputPerM: 0.6 } },
  { match: /glm-/i, price: { inputPerM: 0.25, cachedInputPerM: 0.06, outputPerM: 0.8 } },
  { match: /qwen/i, price: { inputPerM: 0.2, cachedInputPerM: 0.05, outputPerM: 0.6 } },
  { match: /kimi/i, price: { inputPerM: 0.35, cachedInputPerM: 0.08, outputPerM: 1.2 } },
  { match: /minimax/i, price: { inputPerM: 0.25, cachedInputPerM: 0.05, outputPerM: 0.9 } },
  { match: /llama|mistral/i, price: { inputPerM: 0.2, cachedInputPerM: 0.05, outputPerM: 0.6 } },
];

const FALLBACK_CLOSED_PRICE: ModelReferencePrice = { inputPerM: 3, cachedInputPerM: 0.3, outputPerM: 15 };
const FALLBACK_MALIBU_PRICE: ModelReferencePrice = { inputPerM: 0.25, cachedInputPerM: 0.05, outputPerM: 0.8 };

export function lookupReferencePrice(model: string, lane: HybridLane): ModelReferencePrice {
  for (const entry of REFERENCE_PRICES) {
    if (entry.match.test(model)) return entry.price;
  }
  return lane === "malibu" ? FALLBACK_MALIBU_PRICE : FALLBACK_CLOSED_PRICE;
}

function roundUsd(value: number): number {
  return Math.round(value * 1_000_000) / 1_000_000;
}

export function estimateCostUsd(
  model: string,
  lane: HybridLane,
  inputTokens: number,
  cachedInputTokens: number,
  outputTokens: number,
): number {
  const price = lookupReferencePrice(model, lane);
  const safeInput = Math.max(0, Number.isFinite(inputTokens) ? inputTokens : 0);
  const safeCached = Math.max(0, Math.min(safeInput, Number.isFinite(cachedInputTokens) ? cachedInputTokens : 0));
  const safeOutput = Math.max(0, Number.isFinite(outputTokens) ? outputTokens : 0);
  const uncachedInput = safeInput - safeCached;
  const cost =
    (uncachedInput * price.inputPerM + safeCached * price.cachedInputPerM + safeOutput * price.outputPerM) /
    1_000_000;
  return roundUsd(cost);
}

export function computeHybridUsageCosts(params: {
  lane: HybridLane;
  model: string;
  baselineModel: string;
  inputTokens: number;
  cachedInputTokens: number;
  outputTokens: number;
}): { estimatedActualUsd: number; estimatedClosedUsd: number; estimatedSavingsUsd: number } {
  const estimatedActualUsd = estimateCostUsd(
    params.model,
    params.lane,
    params.inputTokens,
    params.cachedInputTokens,
    params.outputTokens,
  );
  const estimatedClosedUsd =
    params.lane === "byok" && params.model === params.baselineModel
      ? estimatedActualUsd
      : estimateCostUsd(
          params.baselineModel,
          "byok",
          params.inputTokens,
          params.cachedInputTokens,
          params.outputTokens,
        );
  return {
    estimatedActualUsd,
    estimatedClosedUsd,
    estimatedSavingsUsd: roundUsd(estimatedClosedUsd - estimatedActualUsd),
  };
}

export interface StickinessEntry {
  lane: HybridLane;
  model: string;
  reason: HybridReason;
  updatedAtMs: number;
  expiresAtMs: number;
}

/**
 * Bounded in-memory LRU mapping opaque SHA-256 conversation keys to their
 * active routing lane for cache-aware stickiness. Never stores raw prompts.
 */
export class HybridStickinessStore {
  private readonly maxEntries: number;
  private readonly entries = new Map<string, StickinessEntry>();

  constructor(maxEntries = DEFAULT_STICKINESS_MAX_ENTRIES) {
    if (!Number.isInteger(maxEntries) || maxEntries < 1) {
      throw new Error("maxEntries must be a positive integer");
    }
    this.maxEntries = maxEntries;
  }

  get size(): number {
    return this.entries.size;
  }

  get(key: string, nowMs = Date.now()): StickinessEntry | undefined {
    const entry = this.entries.get(key);
    if (!entry) return undefined;
    if (nowMs >= entry.expiresAtMs) {
      this.entries.delete(key);
      return undefined;
    }
    // Refresh LRU recency.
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

  delete(key: string): void {
    this.entries.delete(key);
  }

  clear(): void {
    this.entries.clear();
  }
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

function sha256Hex(value: string): string {
  return createHash("sha256").update(value, "utf8").digest("hex");
}

function getHeader(
  headers: Record<string, string | string[] | undefined> | undefined,
  name: string,
): string | undefined {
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
  if (lower === "auto" || lower.startsWith("malibu/") || lower.startsWith("aa:")) return true;
  return OPEN_WEIGHT_PREFIXES.some((prefix) => lower.startsWith(prefix));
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
    if (typeof item === "string") {
      out += item;
    } else if (item && typeof item === "object") {
      const rec = item as Record<string, unknown>;
      if (typeof rec.text === "string") out += rec.text;
      else if (typeof rec.content === "string") out += rec.content;
    }
  }
  return out.slice(0, maxLen);
}

/**
 * Computes an opaque SHA-256 conversation key from headers, response IDs, or
 * the system prompt plus first user turn. Callers never store raw prompt text.
 */
export function deriveConversationKey(input: {
  wire: HybridWireFormat;
  body: Record<string, unknown>;
  headers?: Record<string, string | string[] | undefined>;
}): string {
  const headerId = getHeader(input.headers, "x-conversation-id");
  if (headerId) return sha256Hex(`hdr:${headerId}`);

  const prevResp = input.body.previous_response_id;
  if (typeof prevResp === "string" && prevResp.trim() !== "") {
    return sha256Hex(`resp:${prevResp.trim()}`);
  }

  const systemText = extractTextSnippet(input.body.system ?? input.body.instructions);
  let firstUser = "";
  const list = Array.isArray(input.body.messages)
    ? input.body.messages
    : Array.isArray(input.body.input)
      ? input.body.input
      : typeof input.body.input === "string"
        ? [{ role: "user", content: input.body.input }]
        : [];
  for (const item of list) {
    if (item && typeof item === "object") {
      const rec = item as Record<string, unknown>;
      if (rec.role === "user") {
        firstUser = extractTextSnippet(rec.content);
        break;
      }
    }
  }
  if (systemText !== "" || firstUser !== "") {
    return sha256Hex(`turn:${input.wire}:${systemText}\0${firstUser}`);
  }
  const model = typeof input.body.model === "string" ? input.body.model.trim() : "";
  return sha256Hex(`anon:${input.wire}:${model}`);
}

/** Detects provider-bound signed/encrypted artifacts that must stay on BYOK. */
export function hasProviderBoundArtifacts(body: Record<string, unknown>): boolean {
  if (typeof body.previous_response_id === "string" && body.previous_response_id.trim() !== "") {
    return true;
  }
  const topReasoning = body.reasoning;
  if (topReasoning && typeof topReasoning === "object") {
    const enc = (topReasoning as Record<string, unknown>).encrypted_content;
    if (typeof enc === "string" && enc.trim() !== "") return true;
  }

  const roots: unknown[] = [];
  if (Array.isArray(body.messages)) roots.push(body.messages);
  if (Array.isArray(body.input)) roots.push(body.input);

  const stack: Array<{ value: unknown; depth: number }> = roots.map((value) => ({ value, depth: 0 }));
  let visited = 0;
  const maxNodes = 4096;
  const maxDepth = 8;

  while (stack.length > 0 && visited < maxNodes) {
    const current = stack.pop()!;
    visited++;
    const val = current.value;
    if (Array.isArray(val)) {
      if (current.depth < maxDepth) {
        for (const item of val) {
          if (item && typeof item === "object") stack.push({ value: item, depth: current.depth + 1 });
        }
      }
      continue;
    }
    if (!val || typeof val !== "object") continue;
    const rec = val as Record<string, unknown>;
    if (rec.type === "redacted_thinking") return true;
    if (rec.type === "thinking" && typeof rec.signature === "string" && rec.signature.trim() !== "") {
      return true;
    }
    if (rec.type === "reasoning" && typeof rec.encrypted_content === "string" && rec.encrypted_content.trim() !== "") {
      return true;
    }
    if (rec.reasoning && typeof rec.reasoning === "object") {
      const enc = (rec.reasoning as Record<string, unknown>).encrypted_content;
      if (typeof enc === "string" && enc.trim() !== "") return true;
    }
    if (current.depth < maxDepth) {
      if (Array.isArray(rec.content)) stack.push({ value: rec.content, depth: current.depth + 1 });
      if (Array.isArray(rec.output)) stack.push({ value: rec.output, depth: current.depth + 1 });
    }
  }
  return false;
}

function estimatePromptTokens(body: Record<string, unknown>): number {
  let chars = 0;
  const measure = (value: unknown, depth: number): void => {
    if (depth > 8 || chars > 2_000_000) return;
    if (typeof value === "string") {
      chars += value.length;
      return;
    }
    if (Array.isArray(value)) {
      for (const item of value) measure(item, depth + 1);
      return;
    }
    if (value && typeof value === "object") {
      const rec = value as Record<string, unknown>;
      for (const k of ["text", "content", "input", "instructions", "system", "arguments", "description"]) {
        if (k in rec) measure(rec[k], depth + 1);
      }
    }
  };
  measure(body.system, 0);
  measure(body.instructions, 0);
  measure(body.messages, 0);
  measure(body.input, 0);
  measure(body.tools, 0);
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
  const thinking = body.thinking;
  if (!thinking || typeof thinking !== "object") return false;
  const type = (thinking as Record<string, unknown>).type;
  return type === "enabled" || type === "adaptive";
}

function turnDepth(body: Record<string, unknown>): number {
  if (Array.isArray(body.messages)) return body.messages.length;
  if (Array.isArray(body.input)) return body.input.length;
  return 1;
}

function scoreComplexity(body: Record<string, unknown>, rawModel: string): {
  score: number;
  thinkingEnabled: boolean;
  highReasoning: boolean;
  flagshipModel: boolean;
} {
  const lowerModel = rawModel.toLowerCase();
  const thinkingEnabled = hasExplicitThinkingEnabled(body);
  const effort = extractReasoningEffort(body);
  const highReasoning = effort === "high" || effort === "xhigh";
  const flagshipModel = FLAGSHIP_MODEL_RE.test(lowerModel);

  let score = 0;
  if (flagshipModel) score += 4;
  else if (MID_TIER_MODEL_RE.test(lowerModel)) score += 2;
  else if (!FAST_SLOT_RE.test(lowerModel) && rawModel !== "") score += 1;

  if (thinkingEnabled) score += 3;
  if (highReasoning) score += 3;
  else if (effort === "medium") score += 1;

  const estTokens = estimatePromptTokens(body);
  if (estTokens >= 64_000) score += 3;
  else if (estTokens >= 16_000) score += 2;
  else if (estTokens >= 4_000) score += 1;

  const toolCount = Array.isArray(body.tools) ? body.tools.length : 0;
  if (toolCount >= 12) score += 2;
  else if (toolCount >= 4) score += 1;

  const depth = turnDepth(body);
  if (depth >= 16) score += 2;
  else if (depth >= 6) score += 1;

  return { score, thinkingEnabled, highReasoning, flagshipModel };
}

/**
 * Deterministically classifies a single request into either the `malibu` lane
 * or the `byok` lane without issuing an extra LLM call.
 */
export function classifyHybridTurn(input: ClassifyHybridTurnInput): HybridClassification {
  const policy: HybridPolicy = input.policy ?? "balanced";
  const configuredMalibu = (input.malibuModel ?? DEFAULT_HYBRID_MALIBU_MODEL).trim() || DEFAULT_HYBRID_MALIBU_MODEL;
  const cacheTtlMs = input.cacheTtlMs ?? DEFAULT_HYBRID_CACHE_TTL_MS;
  const nowMs = input.nowMs ?? Date.now();
  const rawModel = typeof input.body.model === "string" ? input.body.model.trim() : "";
  const lowerModel = rawModel.toLowerCase();
  const baselineClosedModel = baselineFor(rawModel, input.provider);
  const conversationKey = deriveConversationKey({
    wire: input.wire,
    body: input.body,
    headers: input.headers,
  });

  const remember = (lane: HybridLane, model: string, reason: HybridReason): void => {
    input.stickiness?.set(conversationKey, {
      lane,
      model,
      reason,
      updatedAtMs: nowMs,
      expiresAtMs: nowMs + cacheTtlMs,
    });
  };

  // 1. Explicit malibu/*, auto, aa:*, or open-weight prefixes.
  if (isOpenWeightOrAuto(rawModel)) {
    let target: string;
    if (lowerModel === "malibu/auto") {
      target = "malibu/auto";
    } else if (lowerModel === "auto") {
      target = configuredMalibu;
    } else if (lowerModel.startsWith("malibu/")) {
      const stripped = rawModel.slice("malibu/".length).trim();
      target = stripped === "" ? configuredMalibu : stripped;
    } else {
      target = rawModel;
    }
    remember("malibu", target, "explicit_malibu");
    return {
      lane: "malibu",
      model: target,
      baselineClosedModel,
      reason: "explicit_malibu",
      sticky: false,
      conversationKey,
    };
  }

  // 2. Explicit byok/*.
  if (lowerModel.startsWith("byok/")) {
    const stripped = rawModel.slice("byok/".length).trim();
    const target = stripped === "" ? baselineClosedModel : stripped;
    remember("byok", target, "explicit_byok");
    return {
      lane: "byok",
      model: target,
      baselineClosedModel,
      reason: "explicit_byok",
      sticky: false,
      conversationKey,
    };
  }

  // 3. Provider-bound artifacts must stay on BYOK.
  if (hasProviderBoundArtifacts(input.body)) {
    const target = rawModel || baselineClosedModel;
    remember("byok", target, "provider_bound_artifacts");
    return {
      lane: "byok",
      model: target,
      baselineClosedModel,
      reason: "provider_bound_artifacts",
      sticky: true,
      conversationKey,
    };
  }

  // 4. Fast/lightweight model slots offload to Malibu.
  if (rawModel !== "" && FAST_SLOT_RE.test(lowerModel)) {
    // Do not clobber an active BYOK pin on the same conversation key.
    if (!input.stickiness?.get(conversationKey, nowMs)) {
      remember("malibu", configuredMalibu, "fast_slot_offload");
    }
    return {
      lane: "malibu",
      model: configuredMalibu,
      baselineClosedModel,
      reason: "fast_slot_offload",
      sticky: false,
      conversationKey,
    };
  }

  // 5 & 6. Cache-aware conversation stickiness + complexity scoring.
  const thresholds = POLICY_THRESHOLDS[policy];
  const complexity = scoreComplexity(input.body, rawModel);
  const byokModel = rawModel || baselineClosedModel;
  const activePin = input.stickiness?.get(conversationKey, nowMs);

  if (activePin) {
    if (activePin.lane === "byok") {
      const target = rawModel || activePin.model || baselineClosedModel;
      remember("byok", target, "sticky_byok_cache");
      return {
        lane: "byok",
        model: target,
        baselineClosedModel,
        reason: "sticky_byok_cache",
        sticky: true,
        conversationKey,
      };
    }

    // Active malibu pin stays warm unless a strong escalation signal fires.
    if (complexity.thinkingEnabled) {
      remember("byok", byokModel, "escalation_thinking");
      return {
        lane: "byok",
        model: byokModel,
        baselineClosedModel,
        reason: "escalation_thinking",
        sticky: false,
        conversationKey,
      };
    }
    if (complexity.highReasoning) {
      remember("byok", byokModel, "escalation_reasoning_high");
      return {
        lane: "byok",
        model: byokModel,
        baselineClosedModel,
        reason: "escalation_reasoning_high",
        sticky: false,
        conversationKey,
      };
    }
    if (complexity.flagshipModel) {
      remember("byok", byokModel, "escalation_flagship_model");
      return {
        lane: "byok",
        model: byokModel,
        baselineClosedModel,
        reason: "escalation_flagship_model",
        sticky: false,
        conversationKey,
      };
    }
    if (complexity.score >= thresholds.escalateByok) {
      remember("byok", byokModel, "escalation_complexity");
      return {
        lane: "byok",
        model: byokModel,
        baselineClosedModel,
        reason: "escalation_complexity",
        sticky: false,
        conversationKey,
      };
    }

    const stickyModel = activePin.model || configuredMalibu;
    remember("malibu", stickyModel, "sticky_malibu_cache");
    return {
      lane: "malibu",
      model: stickyModel,
      baselineClosedModel,
      reason: "sticky_malibu_cache",
      sticky: true,
      conversationKey,
    };
  }

  // Cold-start classification.
  if (complexity.score >= thresholds.coldByok) {
    remember("byok", byokModel, "cold_start_byok");
    return {
      lane: "byok",
      model: byokModel,
      baselineClosedModel,
      reason: "cold_start_byok",
      sticky: false,
      conversationKey,
    };
  }

  remember("malibu", configuredMalibu, "cold_start_malibu");
  return {
    lane: "malibu",
    model: configuredMalibu,
    baselineClosedModel,
    reason: "cold_start_malibu",
    sticky: false,
    conversationKey,
  };
}

// ---------------------------------------------------------------------------
// Local aggregate usage & savings ledger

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

/**
 * Append-only JSONL store for aggregate hybrid routing metrics.
 * Strictly writes an allowlisted set of numeric/metadata fields (0600 file in 0700 dir).
 */
export class HybridUsageStore {
  readonly path: string;

  constructor(pathOrEnv?: string | Record<string, string | undefined>) {
    this.path = typeof pathOrEnv === "string" ? pathOrEnv : hybridUsagePath(pathOrEnv);
  }

  append(input: HybridUsageInput): HybridUsageRecord {
    const inputTokens = Math.max(0, Math.round(Number.isFinite(input.inputTokens) ? input.inputTokens : 0));
    const cachedInputTokens = Math.max(
      0,
      Math.min(inputTokens, Math.round(Number.isFinite(input.cachedInputTokens ?? 0) ? (input.cachedInputTokens ?? 0) : 0)),
    );
    const outputTokens = Math.max(0, Math.round(Number.isFinite(input.outputTokens) ? input.outputTokens : 0));
    const costs = computeHybridUsageCosts({
      lane: input.lane,
      model: input.model,
      baselineModel: input.baselineModel,
      inputTokens,
      cachedInputTokens,
      outputTokens,
    });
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
      estimatedActualUsd: costs.estimatedActualUsd,
      estimatedClosedUsd: costs.estimatedClosedUsd,
      estimatedSavingsUsd: costs.estimatedSavingsUsd,
    };

    const dir = join(this.path, "..");
    ensurePrivateDir(dir);
    const fd = openSync(this.path, "a", 0o600);
    try {
      writeSync(fd, JSON.stringify(record) + "\n", undefined, "utf8");
    } finally {
      closeSync(fd);
    }
    if (process.platform !== "win32") chmodSync(this.path, 0o600);
    return record;
  }

  readAll(): HybridUsageRecord[] {
    if (!existsSync(this.path)) return [];
    let raw: string;
    try {
      raw = readFileSync(this.path, "utf8");
    } catch {
      return [];
    }
    const out: HybridUsageRecord[] = [];
    for (const line of raw.split("\n")) {
      const trimmed = line.trim();
      if (trimmed === "") continue;
      try {
        const parsed = JSON.parse(trimmed) as unknown;
        if (isValidUsageRecord(parsed)) out.push(parsed);
      } catch {
        // Skip malformed lines cleanly.
      }
    }
    return out;
  }

  reset(): void {
    rmSync(this.path, { force: true });
  }
}

export function summarizeHybridUsage(
  records: readonly HybridUsageRecord[],
  options: { sinceMs?: number } = {},
): HybridUsageSummary {
  const sinceMs = options.sinceMs;
  let requests = 0;
  let malibuRequests = 0;
  let byokRequests = 0;
  let inputTokens = 0;
  let cachedInputTokens = 0;
  let outputTokens = 0;
  let estimatedActualUsd = 0;
  let estimatedClosedUsd = 0;
  let estimatedSavingsUsd = 0;
  const byReason: Record<string, number> = {};
  const byModel: Record<string, { requests: number; lane: HybridLane; estimatedActualUsd: number; estimatedSavingsUsd: number }> = {};

  for (const r of records) {
    if (sinceMs !== undefined) {
      const tsMs = Date.parse(r.ts);
      if (!Number.isFinite(tsMs) || tsMs < sinceMs) continue;
    }
    requests++;
    if (r.lane === "malibu") malibuRequests++;
    else byokRequests++;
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
      byModel[key] = {
        requests: 1,
        lane: r.lane,
        estimatedActualUsd: roundUsd(r.estimatedActualUsd),
        estimatedSavingsUsd: roundUsd(r.estimatedSavingsUsd),
      };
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

function fmtUsd(value: number): string {
  return `$${value.toFixed(4)}`;
}

export function renderHybridUsageTable(summary: HybridUsageSummary): string {
  const lines: string[] = [
    "Malibu Hybrid Routing Usage",
    `  Requests:      ${summary.requests} (malibu: ${summary.malibuRequests}, byok: ${summary.byokRequests}, malibu share: ${(summary.malibuShare * 100).toFixed(1)}%)`,
    `  Tokens:        ${summary.inputTokens} in (${summary.cachedInputTokens} cached), ${summary.outputTokens} out`,
    `  Est. actual:   ${fmtUsd(summary.estimatedActualUsd)}`,
    `  Est. closed:   ${fmtUsd(summary.estimatedClosedUsd)}`,
    `  Est. savings:  ${fmtUsd(summary.estimatedSavingsUsd)}`,
  ];

  const modelKeys = Object.keys(summary.byModel).sort();
  if (modelKeys.length > 0) {
    lines.push("", "  Model                        Lane    Reqs   Actual     Savings");
    lines.push("  ---------------------------  ------  -----  ---------  ---------");
    for (const k of modelKeys) {
      const entry = summary.byModel[k]!;
      const label = k.slice(k.indexOf(":") + 1).slice(0, 27).padEnd(27);
      const lane = entry.lane.padEnd(6);
      const reqs = String(entry.requests).padStart(5);
      const act = fmtUsd(entry.estimatedActualUsd).padStart(9);
      const sav = fmtUsd(entry.estimatedSavingsUsd).padStart(9);
      lines.push(`  ${label}  ${lane}  ${reqs}  ${act}  ${sav}`);
    }
  }

  const reasonKeys = Object.keys(summary.byReason).sort();
  if (reasonKeys.length > 0) {
    lines.push("", "  Reasons:");
    for (const r of reasonKeys) {
      lines.push(`    ${r.padEnd(26)} ${summary.byReason[r]}`);
    }
  }

  return lines.join("\n");
}
