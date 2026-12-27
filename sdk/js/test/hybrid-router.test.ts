import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, describe, it } from "node:test";
import { runMalibuCli } from "../src/cli.js";
import {
  classifyHybridTurn,
  DEFAULT_HYBRID_CACHE_TTL_MS,
  deriveConversationKey,
  hasProviderBoundArtifacts,
  HybridStickinessStore,
  HybridUsageStore,
  renderHybridUsageTable,
  summarizeHybridUsage,
} from "../src/hybrid-router.js";

const isPosix = process.platform !== "win32";
const tempDirs: string[] = [];
const makeTempDir = () => { const d = mkdtempSync(join(tmpdir(), "malibu-hybrid-router-")); tempDirs.push(d); return d; };
after(() => { for (const d of tempDirs) rmSync(d, { recursive: true, force: true }); });

describe("hybrid-router classifier", () => {
  it("routes explicit malibu/*, auto, aa:*, and open-weight prefixes to malibu", () => {
    for (const [model, expected] of [
      ["malibu/deepseek-v4.1-flash", "deepseek-v4.1-flash"],
      ["malibu/auto", "malibu/auto"],
      ["auto", "custom-malibu-model"],
      ["aa:glm-5", "aa:glm-5"],
      ["deepseek-r2", "deepseek-r2"],
      ["glm-5.3-flash", "glm-5.3-flash"],
      ["qwen3-coder", "qwen3-coder"],
      ["kimi-k2", "kimi-k2"],
      ["minimax-m2", "minimax-m2"],
      ["llama-4-scout", "llama-4-scout"],
      ["mistral-large", "mistral-large"],
    ] as const) {
      const res = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", malibuModel: "custom-malibu-model", body: { model, messages: [{ role: "user", content: "hi" }] } });
      assert.equal(res.lane, "malibu", model);
      assert.equal(res.model, expected, model);
      assert.equal(res.reason, "explicit_malibu", model);
    }
  });

  it("routes explicit byok/* to byok and strips the prefix", () => {
    const res = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", body: { model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] } });
    assert.deepEqual([res.lane, res.model, res.reason], ["byok", "claude-sonnet-4-5", "explicit_byok"]);
  });

  it("pins provider-bound artifacts to byok", () => {
    for (const body of [
      { model: "claude-haiku-4-5", messages: [{ role: "assistant", content: [{ type: "thinking", thinking: "t", signature: "sig-1" }] }] },
      { model: "claude-haiku-4-5", messages: [{ role: "assistant", content: [{ type: "redacted_thinking", data: "abc" }] }] },
      { model: "gpt-4.1-mini", previous_response_id: "resp_123", input: "follow up" },
      { model: "gpt-4.1-mini", input: [{ type: "reasoning", encrypted_content: "enc_blob" }] },
      { model: "gpt-4.1-mini", reasoning: { encrypted_content: "enc_top" }, input: "hi" },
    ]) {
      assert.equal(hasProviderBoundArtifacts(body), true);
      const res = classifyHybridTurn({ wire: "openai-responses", provider: "openai", body });
      assert.deepEqual([res.lane, res.reason, res.sticky], ["byok", "provider_bound_artifacts", true]);
    }
  });

  it("offloads fast slots to malibu unless thinking or high reasoning is set", () => {
    for (const model of ["claude-haiku-4-5", "gpt-5-mini", "gpt-4.1-nano", "some-flash-model", "small-fast"]) {
      const res = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", body: { model, messages: [{ role: "user", content: "hi" }] } });
      assert.deepEqual([res.lane, res.reason], ["malibu", "fast_slot_offload"], model);
    }
    const tf = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", body: { model: "claude-haiku-4-5", thinking: { type: "enabled", budget_tokens: 1024 }, messages: [{ role: "user", content: "r" }] } });
    assert.deepEqual([tf.lane, tf.reason], ["byok", "escalation_thinking"]);
    const hf = classifyHybridTurn({ wire: "openai-responses", provider: "openai", body: { model: "gpt-5-mini", reasoning: { effort: "high" }, input: "d" } });
    assert.deepEqual([hf.lane, hf.reason], ["byok", "escalation_reasoning_high"]);
  });

  it("applies conservative, balanced, and aggressive policy thresholds", () => {
    const mid = { model: "claude-sonnet-4-5", messages: [{ role: "user", content: "Write a helper." }] };
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", policy: "conservative", body: mid }).lane, "byok");
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", policy: "balanced", body: mid }).lane, "malibu");
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", policy: "aggressive", body: mid }).lane, "malibu");
    const heavy = {
      model: "claude-opus-4-5",
      thinking: { type: "enabled", budget_tokens: 4000 },
      tools: Array.from({ length: 12 }, (_, i) => ({ name: `t${i}`, description: "tool" })),
      messages: Array.from({ length: 16 }, (_, i) => ({ role: i % 2 === 0 ? "user" : "assistant", content: "x".repeat(1000) })),
    };
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", policy: "aggressive", body: heavy }).lane, "byok");
  });

  it("maintains 5-minute stickiness, escalates on strong signals, and expires", () => {
    const stickiness = new HybridStickinessStore(512);
    const t0 = 1_700_000_000_000;
    const base = { model: "claude-sonnet-4-5", system: "Helpful.", messages: [{ role: "user", content: "secret-free question" }] };
    const key = deriveConversationKey({ wire: "anthropic", body: base });
    assert.match(key, /^[0-9a-f]{64}$/);
    assert.ok(!key.includes("secret-free"));
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: base, nowMs: t0 }).reason, "cold_start_malibu");
    const stickyM = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: base, nowMs: t0 + 60_000 });
    assert.deepEqual([stickyM.lane, stickyM.reason, stickyM.sticky], ["malibu", "sticky_malibu_cache", true]);
    const escT = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: { ...base, thinking: { type: "enabled", budget_tokens: 2048 } }, nowMs: t0 + 90_000 });
    assert.deepEqual([escT.lane, escT.reason], ["byok", "escalation_thinking"]);
    const stickyB = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: base, nowMs: t0 + 120_000 });
    assert.deepEqual([stickyB.lane, stickyB.reason, stickyB.sticky], ["byok", "sticky_byok_cache", true]);
    const fastOnByok = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: { ...base, model: "claude-haiku-4-5" }, nowMs: t0 + 150_000 });
    assert.deepEqual([fastOnByok.lane, fastOnByok.reason, fastOnByok.sticky], ["byok", "sticky_byok_cache", true]);
    const exp = classifyHybridTurn({ wire: "anthropic", provider: "anthropic", stickiness, body: base, nowMs: t0 + 150_000 + DEFAULT_HYBRID_CACHE_TTL_MS + 1 });
    assert.deepEqual([exp.lane, exp.reason, exp.sticky], ["malibu", "cold_start_malibu", false]);
  });

  it("escalates sticky malibu turns on high reasoning effort and opus/pro models", () => {
    const stickiness = new HybridStickinessStore(16);
    const t0 = 1_700_000_000_000;
    const h1 = { "x-conversation-id": "conv-high" };
    assert.equal(classifyHybridTurn({ wire: "openai-responses", provider: "openai", headers: h1, stickiness, body: { model: "gpt-4.1", input: "hi" }, nowMs: t0 }).lane, "malibu");
    assert.equal(classifyHybridTurn({ wire: "openai-responses", provider: "openai", headers: h1, stickiness, body: { model: "gpt-4.1", reasoning: { effort: "high" }, input: "d" }, nowMs: t0 + 1000 }).reason, "escalation_reasoning_high");
    const h2 = { "x-conversation-id": "conv-opus" };
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", headers: h2, stickiness, body: { model: "claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] }, nowMs: t0 }).lane, "malibu");
    assert.equal(classifyHybridTurn({ wire: "anthropic", provider: "anthropic", headers: h2, stickiness, body: { model: "claude-opus-4-5", messages: [{ role: "user", content: "p" }] }, nowMs: t0 + 1000 }).reason, "escalation_flagship_model");
  });

  it("enforces bounded LRU eviction", () => {
    const store = new HybridStickinessStore(2);
    store.set("a", { lane: "malibu", model: "auto", reason: "cold_start_malibu", updatedAtMs: 0, expiresAtMs: 1000 });
    store.set("b", { lane: "malibu", model: "auto", reason: "cold_start_malibu", updatedAtMs: 0, expiresAtMs: 1000 });
    assert.ok(store.get("a", 10));
    store.set("c", { lane: "byok", model: "gpt-4.1", reason: "cold_start_byok", updatedAtMs: 0, expiresAtMs: 1000 });
    assert.equal(store.size, 2);
    assert.equal(store.get("b", 10), undefined);
  });
});

describe("HybridUsageStore and malibu usage CLI", () => {
  it("writes 0600 JSONL with allowlisted fields only and supports --days, --json, --reset", async () => {
    const xdg = makeTempDir();
    const env = { XDG_CONFIG_HOME: xdg };
    const store = new HybridUsageStore(env);
    const nowMs = Date.parse("2026-12-27T12:00:00.000Z");
    store.append({ ts: new Date(nowMs - 10 * 86_400_000).toISOString(), lane: "malibu", provider: "anthropic", wire: "anthropic", model: "deepseek-v4.1-flash", baselineModel: "claude-sonnet-4-5", reason: "fast_slot_offload", inputTokens: 1_000_000, cachedInputTokens: 0, outputTokens: 100_000 });
    store.append({ ts: new Date(nowMs - 86_400_000).toISOString(), lane: "malibu", provider: "anthropic", wire: "anthropic", model: "deepseek-v4.1-flash", baselineModel: "claude-sonnet-4-5", reason: "fast_slot_offload", inputTokens: 1_000_000, cachedInputTokens: 200_000, outputTokens: 100_000, prompt: "DO_NOT_STORE_PROMPT", apiKey: "DO_NOT_STORE_KEY" } as Parameters<HybridUsageStore["append"]>[0]);
    store.append({ ts: new Date(nowMs - 3_600_000).toISOString(), lane: "byok", provider: "anthropic", wire: "anthropic", model: "claude-sonnet-4-5", baselineModel: "claude-sonnet-4-5", reason: "cold_start_byok", inputTokens: 100_000, cachedInputTokens: 0, outputTokens: 10_000 });
    if (isPosix) {
      assert.equal(statSync(store.path).mode & 0o777, 0o600);
      assert.equal(statSync(join(xdg, "malibu")).mode & 0o777, 0o700);
    }
    const raw = readFileSync(store.path, "utf8");
    assert.ok(!raw.includes("DO_NOT_STORE_PROMPT") && !raw.includes("DO_NOT_STORE_KEY"));
    assert.match(renderHybridUsageTable(summarizeHybridUsage(store.readAll())), /approximate list-price estimates/);
    const out: string[] = [];
    assert.equal(await runMalibuCli(["usage", "--days", "7", "--json"], { stdout: (s) => out.push(s), stderr: () => undefined, env, nowMs }), 0);
    const parsed = JSON.parse(out.join(""));
    assert.deepEqual([parsed.requests, parsed.malibuRequests, parsed.byokRequests], [2, 1, 1]);
    assert.ok(parsed.estimatedSavingsUsd > 0);
    assert.equal(await runMalibuCli(["usage", "--reset"], { stdout: () => undefined, stderr: () => undefined, env, nowMs }), 0);
    assert.equal(store.readAll().length, 0);
  });
});
