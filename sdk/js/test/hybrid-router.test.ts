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

function makeTempDir(): string {
  const dir = mkdtempSync(join(tmpdir(), "malibu-hybrid-router-"));
  tempDirs.push(dir);
  return dir;
}

after(() => {
  for (const dir of tempDirs) {
    rmSync(dir, { recursive: true, force: true });
  }
});

describe("hybrid-router classifier", () => {
  it("routes explicit malibu/*, auto, aa:*, and open-weight prefixes to malibu", () => {
    for (const [model, expectedModel] of [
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
      const res = classifyHybridTurn({
        wire: "anthropic",
        provider: "anthropic",
        malibuModel: "custom-malibu-model",
        body: { model, messages: [{ role: "user", content: "hi" }] },
      });
      assert.equal(res.lane, "malibu", model);
      assert.equal(res.model, expectedModel, model);
      assert.equal(res.reason, "explicit_malibu", model);
    }
  });

  it("routes explicit byok/* to byok and strips the prefix", () => {
    const res = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      body: { model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] },
    });
    assert.equal(res.lane, "byok");
    assert.equal(res.model, "claude-sonnet-4-5");
    assert.equal(res.reason, "explicit_byok");
  });

  it("pins provider-bound artifacts to byok", () => {
    const bodies = [
      { model: "claude-haiku-4-5", messages: [{ role: "assistant", content: [{ type: "thinking", thinking: "t", signature: "sig-1" }] }] },
      { model: "claude-haiku-4-5", messages: [{ role: "assistant", content: [{ type: "redacted_thinking", data: "abc" }] }] },
      { model: "gpt-4.1-mini", previous_response_id: "resp_123", input: "follow up" },
      { model: "gpt-4.1-mini", input: [{ type: "reasoning", encrypted_content: "enc_blob" }] },
      { model: "gpt-4.1-mini", reasoning: { encrypted_content: "enc_top" }, input: "hi" },
    ];
    for (const body of bodies) {
      assert.equal(hasProviderBoundArtifacts(body), true);
      const res = classifyHybridTurn({
        wire: "openai-responses",
        provider: "openai",
        body,
      });
      assert.equal(res.lane, "byok");
      assert.equal(res.reason, "provider_bound_artifacts");
      assert.equal(res.sticky, true);
    }
  });

  it("offloads fast/lightweight model slots to malibu when no artifacts are present", () => {
    for (const model of ["claude-haiku-4-5", "gpt-5-mini", "gpt-4.1-nano", "some-flash-model", "small-fast"]) {
      const res = classifyHybridTurn({
        wire: "anthropic",
        provider: "anthropic",
        body: { model, messages: [{ role: "user", content: "classify this" }] },
      });
      assert.equal(res.lane, "malibu", model);
      assert.equal(res.reason, "fast_slot_offload", model);
    }
  });

  it("applies conservative, balanced, and aggressive policy thresholds on cold starts", () => {
    const midTurnBody = {
      model: "claude-sonnet-4-5",
      messages: [{ role: "user", content: "Write a helper function." }],
    };
    const conservative = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "conservative",
      body: midTurnBody,
    });
    const balanced = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      body: midTurnBody,
    });
    const aggressive = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "aggressive",
      body: midTurnBody,
    });
    assert.equal(conservative.lane, "byok");
    assert.equal(conservative.reason, "cold_start_byok");
    assert.equal(balanced.lane, "malibu");
    assert.equal(balanced.reason, "cold_start_malibu");
    assert.equal(aggressive.lane, "malibu");
    assert.equal(aggressive.reason, "cold_start_malibu");

    const heavyBody = {
      model: "claude-opus-4-5",
      thinking: { type: "enabled", budget_tokens: 4000 },
      tools: Array.from({ length: 12 }, (_, i) => ({ name: `t${i}`, description: "tool" })),
      messages: Array.from({ length: 16 }, (_, i) => ({ role: i % 2 === 0 ? "user" : "assistant", content: "x".repeat(1000) })),
    };
    assert.equal(
      classifyHybridTurn({ wire: "anthropic", provider: "anthropic", policy: "aggressive", body: heavyBody }).lane,
      "byok",
    );
  });

  it("maintains 5-minute cache-aware stickiness and escalates sticky malibu turns on strong signals", () => {
    const stickiness = new HybridStickinessStore(512);
    const t0 = 1_700_000_000_000;
    const baseBody = {
      model: "claude-sonnet-4-5",
      system: "You are a helpful coding assistant.",
      messages: [{ role: "user", content: "First secret-free question." }],
    };
    const key = deriveConversationKey({ wire: "anthropic", body: baseBody });
    assert.match(key, /^[0-9a-f]{64}$/);
    assert.ok(!key.includes("secret-free"));

    const first = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      stickiness,
      body: baseBody,
      nowMs: t0,
    });
    assert.equal(first.lane, "malibu");
    assert.equal(first.reason, "cold_start_malibu");

    // Within 5 minutes, stay sticky on malibu.
    const second = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      stickiness,
      body: baseBody,
      nowMs: t0 + 60_000,
    });
    assert.equal(second.lane, "malibu");
    assert.equal(second.reason, "sticky_malibu_cache");
    assert.equal(second.sticky, true);

    // Explicit thinking escalates immediately.
    const escalatedThinking = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      stickiness,
      body: { ...baseBody, thinking: { type: "enabled", budget_tokens: 2048 } },
      nowMs: t0 + 90_000,
    });
    assert.equal(escalatedThinking.lane, "byok");
    assert.equal(escalatedThinking.reason, "escalation_thinking");

    // Subsequent turn stays sticky on byok inside 5m.
    const stickyByok = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      stickiness,
      body: baseBody,
      nowMs: t0 + 120_000,
    });
    assert.equal(stickyByok.lane, "byok");
    assert.equal(stickyByok.reason, "sticky_byok_cache");
    assert.equal(stickyByok.sticky, true);

    // After TTL expires, cold-start runs again.
    const expired = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      policy: "balanced",
      stickiness,
      body: baseBody,
      nowMs: t0 + 120_000 + DEFAULT_HYBRID_CACHE_TTL_MS + 1,
    });
    assert.equal(expired.lane, "malibu");
    assert.equal(expired.reason, "cold_start_malibu");
    assert.equal(expired.sticky, false);
  });

  it("escalates sticky malibu turns on high reasoning effort and flagship opus/pro models", () => {
    const stickiness = new HybridStickinessStore(16);
    const t0 = 1_700_000_000_000;
    const headers = { "x-conversation-id": "conv-high" };
    assert.equal(
      classifyHybridTurn({
        wire: "openai-responses",
        provider: "openai",
        headers,
        stickiness,
        body: { model: "gpt-4.1", input: "hello" },
        nowMs: t0,
      }).lane,
      "malibu",
    );
    const rHigh = classifyHybridTurn({
      wire: "openai-responses",
      provider: "openai",
      headers,
      stickiness,
      body: { model: "gpt-4.1", reasoning: { effort: "high" }, input: "debug" },
      nowMs: t0 + 1000,
    });
    assert.equal(rHigh.lane, "byok");
    assert.equal(rHigh.reason, "escalation_reasoning_high");

    const headers2 = { "x-conversation-id": "conv-opus" };
    assert.equal(
      classifyHybridTurn({
        wire: "anthropic",
        provider: "anthropic",
        headers: headers2,
        stickiness,
        body: { model: "claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] },
        nowMs: t0,
      }).lane,
      "malibu",
    );
    const rOpus = classifyHybridTurn({
      wire: "anthropic",
      provider: "anthropic",
      headers: headers2,
      stickiness,
      body: { model: "claude-opus-4-5", messages: [{ role: "user", content: "plan" }] },
      nowMs: t0 + 1000,
    });
    assert.equal(rOpus.lane, "byok");
    assert.equal(rOpus.reason, "escalation_flagship_model");
  });

  it("enforces bounded LRU eviction", () => {
    const store = new HybridStickinessStore(2);
    store.set("a", { lane: "malibu", model: "auto", reason: "cold_start_malibu", updatedAtMs: 0, expiresAtMs: 1000 });
    store.set("b", { lane: "malibu", model: "auto", reason: "cold_start_malibu", updatedAtMs: 0, expiresAtMs: 1000 });
    assert.ok(store.get("a", 10)); // refresh a
    store.set("c", { lane: "byok", model: "gpt-4.1", reason: "cold_start_byok", updatedAtMs: 0, expiresAtMs: 1000 });
    assert.equal(store.size, 2);
    assert.equal(store.get("b", 10), undefined);
    assert.ok(store.get("a", 10));
    assert.ok(store.get("c", 10));
  });
});

describe("HybridUsageStore and malibu usage CLI", () => {
  it("writes 0600 JSONL with allowlisted fields only and computes savings", async () => {
    const xdg = makeTempDir();
    const env = { XDG_CONFIG_HOME: xdg };
    const store = new HybridUsageStore(env);
    const nowMs = Date.parse("2026-12-27T12:00:00.000Z");

    // Old record (10 days ago)
    store.append({
      ts: new Date(nowMs - 10 * 86_400_000).toISOString(),
      lane: "malibu",
      provider: "anthropic",
      wire: "anthropic",
      model: "deepseek-v4.1-flash",
      baselineModel: "claude-sonnet-4-5",
      reason: "fast_slot_offload",
      inputTokens: 1_000_000,
      cachedInputTokens: 0,
      outputTokens: 100_000,
    });
    // Recent Malibu record (1 day ago) — deliberately pass extra secret fields
    const dirty = {
      ts: new Date(nowMs - 86_400_000).toISOString(),
      lane: "malibu" as const,
      provider: "anthropic" as const,
      wire: "anthropic" as const,
      model: "deepseek-v4.1-flash",
      baselineModel: "claude-sonnet-4-5",
      reason: "fast_slot_offload" as const,
      inputTokens: 1_000_000,
      cachedInputTokens: 200_000,
      outputTokens: 100_000,
      prompt: "DO_NOT_STORE_PROMPT",
      apiKey: "DO_NOT_STORE_KEY",
    };
    store.append(dirty);
    // Recent BYOK record
    store.append({
      ts: new Date(nowMs - 3_600_000).toISOString(),
      lane: "byok",
      provider: "anthropic",
      wire: "anthropic",
      model: "claude-sonnet-4-5",
      baselineModel: "claude-sonnet-4-5",
      reason: "cold_start_byok",
      inputTokens: 100_000,
      cachedInputTokens: 0,
      outputTokens: 10_000,
    });

    if (isPosix) {
      assert.equal(statSync(store.path).mode & 0o777, 0o600);
      assert.equal(statSync(join(xdg, "malibu")).mode & 0o777, 0o700);
    }
    const raw = readFileSync(store.path, "utf8");
    assert.ok(!raw.includes("DO_NOT_STORE_PROMPT"));
    assert.ok(!raw.includes("DO_NOT_STORE_KEY"));

    const allSummary = summarizeHybridUsage(store.readAll());
    assert.equal(allSummary.requests, 3);
    assert.ok(allSummary.estimatedSavingsUsd > 0);
    const table = renderHybridUsageTable(allSummary);
    assert.match(table, /Malibu Hybrid Routing Usage/);

    // CLI --days 7 --json
    const out: string[] = [];
    const code = await runMalibuCli(["usage", "--days", "7", "--json"], {
      stdout: (s) => out.push(s),
      stderr: () => undefined,
      env,
      nowMs,
    });
    assert.equal(code, 0);
    const parsed = JSON.parse(out.join(""));
    assert.equal(parsed.requests, 2);
    assert.equal(parsed.malibuRequests, 1);
    assert.equal(parsed.byokRequests, 1);
    assert.ok(parsed.estimatedSavingsUsd > 0);

    // CLI --reset
    const resetOut: string[] = [];
    const resetCode = await runMalibuCli(["usage", "--reset"], {
      stdout: (s) => resetOut.push(s),
      stderr: () => undefined,
      env,
      nowMs,
    });
    assert.equal(resetCode, 0);
    assert.equal(store.readAll().length, 0);
  });
});
