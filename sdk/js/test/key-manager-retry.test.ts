import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { hexToBytes } from "../src/bytes.js";
import { ATTESTATION_PATH, KEYS_MEDIA_TYPE, KEYS_PATH } from "../src/ehbp.js";
import { EHBPErrorCode, MalibuEHBPError } from "../src/errors.js";
import {
  DEFAULT_ATTESTATION_RETRY_AFTER_MS,
  MalibuKeyManager,
  MAX_ATTESTATION_429_RETRIES,
  MAX_ATTESTATION_RETRY_AFTER_MS,
  MAX_ATTESTATION_STALE_MS,
  MIN_ATTESTATION_RETRY_AFTER_MS,
  parseRetryAfterMs,
} from "../src/key-manager.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
// Compiled tests run from dist/test/test/; fixtures live at sdk/js/test/fixtures/
const fixturePath = resolve(__dirname, "../../../test/fixtures/live-proof-fixture.json");
const liveFixture = JSON.parse(readFileSync(fixturePath, "utf8")) as {
  captured_at: string;
  ohttp_keys_hex: string;
  bundle: Record<string, unknown>;
};
const ohttpKeys = hexToBytes(liveFixture.ohttp_keys_hex)!;
const validBundle = liveFixture.bundle;
const attestationNowMs = Date.parse(liveFixture.captured_at);

describe("MalibuKeyManager attestation 429 handling", () => {
  it("clamps invalid, zero, oversized, Unicode, NBSP, non-IMF-date, and IMF-fixdate Retry-After headers", () => {
    const nowMs = Date.parse("2026-12-29T10:00:00Z");
    assert.equal(parseRetryAfterMs(null, nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("not-a-number", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("foo 2099", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("٢", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("12\u00a0", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("-5", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("2.5", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("0", nowMs), MIN_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("12", nowMs), 12_000);
    assert.equal(parseRetryAfterMs("99999", nowMs), MAX_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("999999999999999999999999999999", nowMs), MAX_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs(new Date(nowMs + 15_000).toUTCString(), nowMs), 15_000);
    assert.equal(parseRetryAfterMs(new Date(nowMs + 500_000).toUTCString(), nowMs), MAX_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs(new Date(nowMs - 10_000).toUTCString(), nowMs), MIN_ATTESTATION_RETRY_AFTER_MS);
  });

  it("keeps cached verified key on 429 within grace window, honors Retry-After, and fails closed past max staleness", async () => {
    let clock = attestationNowMs;
    let attCalls = 0;
    let return429 = false;
    const sleeps: number[] = [];

    const mockFetch: typeof globalThis.fetch = async (input) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      if (url.pathname === ATTESTATION_PATH) {
        attCalls++;
        if (return429) {
          return new Response(JSON.stringify({ error: { code: "rate_limited" } }), {
            status: 429,
            headers: { "content-type": "application/json", "retry-after": "15" },
          });
        }
        return new Response(JSON.stringify(validBundle), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      throw new Error(`unexpected URL ${url.toString()}`);
    };

    const km = new MalibuKeyManager({
      baseURL: "https://sg.api.malibu.tech",
      keyTtlMs: 10_000,
      attestationPolicy: { nowMs: attestationNowMs },
      fetch: mockFetch,
      now: () => clock,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
    });

    const first = await km.getKey();
    assert.equal(first.attestation?.valid, true);
    assert.equal(attCalls, 1);

    clock += 11_000;
    return429 = true;
    const fallback = await km.getKey();
    assert.equal(fallback, first);
    assert.equal(attCalls, 2);
    assert.deepEqual(sleeps, []);

    clock += 10_000;
    const duringBackoff = await km.getKey();
    assert.equal(duringBackoff, first);
    assert.equal(attCalls, 2);

    // Past MAX_ATTESTATION_STALE_MS, cached fallback must stop and fail closed after bounded retries.
    clock = first.expiresAt + MAX_ATTESTATION_STALE_MS + 1;
    await assert.rejects(
      () => km.getKey(),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );
    assert.ok(sleeps.length > 0);
    // Subsequent getKey(false) during cooldown must fail fast without extra requests or sleeps.
    const attAfterFail = attCalls;
    const sleepsAfterFail = sleeps.length;
    await assert.rejects(
      () => km.getKey(),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );
    assert.equal(attCalls, attAfterFail);
    assert.equal(sleeps.length, sleepsAfterFail);

    // After cooldown expires and server recovers, refresh succeeds.
    clock += 20_000;
    return429 = false;
    const refreshed = await km.getKey();
    assert.notEqual(refreshed, first);
    assert.equal(refreshed.attestation?.valid, true);
  });

  it("caps cold-start retries by count and total sleep budget", async () => {
    let attCalls = 0;
    const sleeps: number[] = [];
    let failCount = 2;

    const mockFetch: typeof globalThis.fetch = async (input) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      if (url.pathname === ATTESTATION_PATH) {
        attCalls++;
        if (attCalls <= failCount) {
          return new Response(JSON.stringify({ error: { code: "rate_limited" } }), {
            status: 429,
            headers: { "content-type": "application/json", "retry-after": attCalls === 1 ? "99999" : "bogus" },
          });
        }
        return new Response(JSON.stringify(validBundle), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      throw new Error(`unexpected URL ${url.toString()}`);
    };

    const km = new MalibuKeyManager({
      baseURL: "https://sg.api.malibu.tech",
      attestationPolicy: { nowMs: attestationNowMs },
      fetch: mockFetch,
      now: () => attestationNowMs,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
    });

    const state = await km.getKey();
    assert.equal(state.attestation?.valid, true);
    assert.equal(attCalls, 3);
    assert.deepEqual(sleeps, [MAX_ATTESTATION_RETRY_AFTER_MS, DEFAULT_ATTESTATION_RETRY_AFTER_MS]);

    // [60s, 60s] stops after 1 sleep because the second 60s would exceed the 90s total sleep budget.
    km.invalidate();
    attCalls = 0;
    failCount = 10;
    sleeps.length = 0;
    const budgetKm = new MalibuKeyManager({
      baseURL: "https://sg.api.malibu.tech",
      attestationPolicy: { nowMs: attestationNowMs },
      fetch: async (input) => {
        const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
        if (url.pathname === KEYS_PATH) {
          return new Response(new Uint8Array(ohttpKeys), { status: 200, headers: { "content-type": KEYS_MEDIA_TYPE } });
        }
        attCalls++;
        return new Response("{}", { status: 429, headers: { "retry-after": "60" } });
      },
      now: () => attestationNowMs,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
    });
    await assert.rejects(
      () => budgetKm.getKey(),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );
    assert.deepEqual(sleeps, [60_000]);
    assert.equal(attCalls, MAX_ATTESTATION_429_RETRIES);
  });

  it("coalesces concurrent refreshStaleKey callers, rejects forceRefresh on 429, and clears inFlight on invalidate", async () => {
    let clock = attestationNowMs;
    let attCalls = 0;
    let mode: "ok" | "429_always" = "ok";
    const sleeps: number[] = [];
    let releaseFirst429!: () => void;
    const firstAttEntered = new Promise<void>((res) => {
      releaseFirst429 = res;
    });
    let allowFirst429Return!: () => void;
    const firstAttGate = new Promise<void>((res) => {
      allowFirst429Return = res;
    });
    let gateNext = false;

    const km = new MalibuKeyManager({
      baseURL: "https://sg.api.malibu.tech",
      keyTtlMs: 10_000,
      attestationPolicy: { nowMs: attestationNowMs },
      fetch: async (input) => {
        const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
        if (url.pathname === KEYS_PATH) {
          return new Response(new Uint8Array(ohttpKeys), { status: 200, headers: { "content-type": KEYS_MEDIA_TYPE } });
        }
        attCalls++;
        if (gateNext) {
          gateNext = false;
          releaseFirst429();
          await firstAttGate;
        }
        if (mode === "429_always") {
          return new Response("{}", { status: 429, headers: { "retry-after": "10" } });
        }
        return new Response(JSON.stringify(validBundle), { status: 200, headers: { "content-type": "application/json" } });
      },
      now: () => clock,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
    });

    const first = await km.getKey();
    const staleFp = first.keyConfig.fingerprint;

    // Concurrent refreshStaleKey calls joining an in-flight getKey(false) that falls back on 429
    // must coalesce onto ONE single non-fallback fetch (never N storms).
    clock += 11_000;
    mode = "429_always";
    gateNext = true;
    attCalls = 0;
    const bgGet = km.getKey(false);
    await firstAttEntered;
    const r1 = km.refreshStaleKey(staleFp);
    const r2 = km.refreshStaleKey(staleFp);
    const r3 = km.refreshStaleKey(staleFp);
    allowFirst429Return();
    assert.equal(await bgGet, first);
    const results = await Promise.allSettled([r1, r2, r3]);
    assert.ok(results.every((r) => r.status === "rejected"));
    // 1 fallback getKey call + 1 coalesced 3-attempt refreshStaleKey cycle = 4 total (not 1 + 9 = 10).
    assert.equal(attCalls, 4);

    // Repeated refreshStaleKey and forceRefresh fail fast during failureCooldownUntil.
    const callsBeforeCooldown = attCalls;
    await assert.rejects(() => km.refreshStaleKey(staleFp), (err: unknown) => err instanceof MalibuEHBPError);
    await assert.rejects(() => km.getKey(true), (err: unknown) => err instanceof MalibuEHBPError);
    assert.equal(attCalls, callsBeforeCooldown);

    // invalidate() clears inFlight so post-invalidate callers start fresh and never get old keys.
    mode = "ok";
    km.invalidate();
    const fresh = await km.getKey(true);
    assert.notEqual(fresh, first);
  });
});
