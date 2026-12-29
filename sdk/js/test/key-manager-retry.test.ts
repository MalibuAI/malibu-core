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
  it("clamps invalid, zero, oversized, and HTTP-date Retry-After headers", () => {
    const nowMs = Date.parse("2026-12-29T10:00:00Z");
    assert.equal(parseRetryAfterMs(null, nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
    assert.equal(parseRetryAfterMs("not-a-number", nowMs), DEFAULT_ATTESTATION_RETRY_AFTER_MS);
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

  it("keeps cached verified key on 429 and honors Retry-After before retrying", async () => {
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

    // Expire TTL and make attestation return 429 with Retry-After: 15.
    clock += 11_000;
    return429 = true;
    const fallback = await km.getKey();
    assert.equal(fallback, first);
    assert.equal(attCalls, 2);
    assert.deepEqual(sleeps, []);

    // Before Retry-After elapses, subsequent calls reuse cached key without hitting attestation again.
    clock += 10_000;
    const duringBackoff = await km.getKey();
    assert.equal(duringBackoff, first);
    assert.equal(attCalls, 2);

    // After Retry-After elapses and server recovers, refresh succeeds.
    clock += 6_000;
    return429 = false;
    const refreshed = await km.getKey();
    assert.notEqual(refreshed, first);
    assert.equal(refreshed.attestation?.valid, true);
    assert.equal(attCalls, 3);
  });

  it("retries bounded times on cold-start 429 honoring clamped Retry-After, then succeeds or throws typed error", async () => {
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

    // Exhaust all retries when no cached key exists -> typed AttestationFailed error.
    km.invalidate();
    attCalls = 0;
    failCount = 10;
    sleeps.length = 0;
    await assert.rejects(
      () => km.getKey(),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed && err.message.includes("429"),
    );
    assert.equal(attCalls, MAX_ATTESTATION_429_RETRIES + 1);
    assert.equal(sleeps.length, MAX_ATTESTATION_429_RETRIES);
  });

  it("does not return the rejected stale key on refreshStaleKey 429 and honors forceRefresh / invalidate", async () => {
    let clock = attestationNowMs;
    let keyCalls = 0;
    let attCalls = 0;
    let mode: "ok" | "429_once" | "429_always" = "ok";
    const sleeps: number[] = [];

    const mockFetch: typeof globalThis.fetch = async (input) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        keyCalls++;
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      if (url.pathname === ATTESTATION_PATH) {
        attCalls++;
        if (mode === "429_always" || (mode === "429_once" && attCalls === 2)) {
          return new Response(JSON.stringify({ error: { code: "rate_limited" } }), {
            status: 429,
            headers: { "content-type": "application/json", "retry-after": "10" },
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
    const staleFp = first.keyConfig.fingerprint;

    // Stale-key refresh hitting 429 must retry (re-fetching keys) instead of returning stale key.
    mode = "429_once";
    const refreshed = await km.refreshStaleKey(staleFp);
    assert.notEqual(refreshed, first);
    assert.deepEqual(sleeps, [10_000]);
    assert.ok(keyCalls >= 3);

    // Persistent 429 on refreshStaleKey must throw AttestationFailed instead of returning stale key.
    mode = "429_always";
    sleeps.length = 0;
    await assert.rejects(
      () => km.refreshStaleKey(refreshed.keyConfig.fingerprint),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );

    // Normal expired getKey falls back to cached key and sets retry backoff.
    clock += 11_000;
    const beforeCalls = attCalls;
    assert.equal(await km.getKey(false), refreshed);
    assert.equal(attCalls, beforeCalls + 1);
    assert.equal(await km.getKey(false), refreshed);
    assert.equal(attCalls, beforeCalls + 1);

    // Explicit forceRefresh bypasses cached-key backoff.
    mode = "ok";
    const forced = await km.getKey(true);
    assert.notEqual(forced, refreshed);

    // invalidate() during sleep prevents the completed fetch from repopulating cache.
    km.invalidate();
    let releaseSleep!: () => void;
    const sleepStarted = new Promise<void>((res) => {
      releaseSleep = res;
    });
    let allowWake!: () => void;
    const wake = new Promise<void>((res) => {
      allowWake = res;
    });
    let callN = 0;
    const racingKm = new MalibuKeyManager({
      baseURL: "https://sg.api.malibu.tech",
      attestationPolicy: { nowMs: attestationNowMs },
      fetch: async (input) => {
        const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
        if (url.pathname === KEYS_PATH) {
          return new Response(new Uint8Array(ohttpKeys), { status: 200, headers: { "content-type": KEYS_MEDIA_TYPE } });
        }
        callN++;
        if (callN === 1) {
          return new Response("{}", { status: 429, headers: { "retry-after": "2" } });
        }
        return new Response(JSON.stringify(validBundle), { status: 200, headers: { "content-type": "application/json" } });
      },
      now: () => attestationNowMs,
      sleep: async () => {
        releaseSleep();
        await wake;
      },
    });
    const pending = racingKm.getKey();
    await sleepStarted;
    racingKm.invalidate();
    allowWake();
    await pending;
    assert.equal(racingKm.getCached(), null);
  });
});
