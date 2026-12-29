import {
  type AttestationPolicy,
  type AttestationVerificationResult,
  MAX_ATTESTATION_BYTES,
  verifyAttestationBundle,
} from "./attestation.js";
import { concatBytes } from "./bytes.js";
import {
  ATTESTATION_PATH,
  isMediaType,
  KEYS_MEDIA_TYPE,
  KEYS_PATH,
  MAX_DISCOVERY_BYTES,
  type ParsedOhttpKeyConfig,
  parseOhttpKeys,
} from "./ehbp.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";

export const DEFAULT_MALIBU_ORIGIN = "https://api.malibu.tech";
export const DEFAULT_KEY_TTL_MS = 5 * 60 * 1000;
export const MIN_KEY_TTL_MS = 5 * 1000;
export const MAX_KEY_TTL_MS = 60 * 60 * 1000;
export const DEFAULT_DISCOVERY_TIMEOUT_MS = 10_000;
export const DEFAULT_ATTESTATION_RETRY_AFTER_MS = 5 * 1000;
export const MIN_ATTESTATION_RETRY_AFTER_MS = 1 * 1000;
export const MAX_ATTESTATION_RETRY_AFTER_MS = 60 * 1000;
export const MAX_ATTESTATION_TOTAL_RETRY_WAIT_MS = 90 * 1000;
export const MAX_ATTESTATION_429_RETRIES = 2;
/** Maximum grace period past expiresAt during which a cached verified key may be reused on 429. */
export const MAX_ATTESTATION_STALE_MS = 30 * 60 * 1000;

// Strict RFC 9110 IMF-fixdate (e.g. "Tue, 29 Dec 2026 10:00:15 GMT").
const IMF_FIXDATE_RE =
  /^(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun), [0-9]{2} (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2} GMT$/;

function trimOWS(value: string): string {
  return value.replace(/^[ \t]+|[ \t]+$/g, "");
}

export function parseRetryAfterMs(headerValue: string | null, nowMs: number): number {
  if (!headerValue) {
    return DEFAULT_ATTESTATION_RETRY_AFTER_MS;
  }
  const trimmed = trimOWS(headerValue);
  if (!trimmed) {
    return DEFAULT_ATTESTATION_RETRY_AFTER_MS;
  }
  if (/^[0-9]+$/.test(trimmed)) {
    const seconds = Number(trimmed);
    if (!Number.isFinite(seconds)) {
      return MAX_ATTESTATION_RETRY_AFTER_MS;
    }
    return Math.max(MIN_ATTESTATION_RETRY_AFTER_MS, Math.min(MAX_ATTESTATION_RETRY_AFTER_MS, seconds * 1000));
  }
  if (!IMF_FIXDATE_RE.test(trimmed)) {
    return DEFAULT_ATTESTATION_RETRY_AFTER_MS;
  }
  const parsedDate = Date.parse(trimmed);
  if (Number.isNaN(parsedDate)) {
    return DEFAULT_ATTESTATION_RETRY_AFTER_MS;
  }
  const delta = parsedDate - nowMs;
  if (!Number.isFinite(delta)) {
    return DEFAULT_ATTESTATION_RETRY_AFTER_MS;
  }
  return Math.max(MIN_ATTESTATION_RETRY_AFTER_MS, Math.min(MAX_ATTESTATION_RETRY_AFTER_MS, delta));
}

function defaultSleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

export function isLoopbackHostname(hostname: string): boolean {
  const lower = hostname.toLowerCase();
  return lower === "localhost" || lower === "127.0.0.1" || lower === "::1" || lower === "[::1]";
}

export function parseAndValidateOrigin(baseURL: string): URL {
  let parsed: URL;
  try {
    parsed = new URL(baseURL);
  } catch (err) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "invalid baseURL", { cause: err });
  }
  if (parsed.username !== "" || parsed.password !== "") {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "baseURL must not include credentials");
  }
  if (parsed.protocol === "https:") {
    return new URL(parsed.origin);
  }
  if (parsed.protocol === "http:" && isLoopbackHostname(parsed.hostname)) {
    return new URL(parsed.origin);
  }
  throw new MalibuEHBPError(
    EHBPErrorCode.InsecureTransport,
    `HTTPS is required (got ${parsed.protocol}//${parsed.hostname}); plain HTTP is only allowed for loopback hosts`,
  );
}

export function sameOrigin(a: URL, b: URL): boolean {
  const portA = a.port || (a.protocol === "https:" ? "443" : "80");
  const portB = b.port || (b.protocol === "https:" ? "443" : "80");
  return (
    a.protocol.toLowerCase() === b.protocol.toLowerCase() &&
    a.hostname.toLowerCase() === b.hostname.toLowerCase() &&
    portA === portB
  );
}

export async function readBoundedBytes(response: Response, maxBytes: number): Promise<Uint8Array> {
  if (!response.body) {
    return new Uint8Array(0);
  }
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      if (!value || value.length === 0) continue;
      total += value.length;
      if (total > maxBytes) {
        await reader.cancel();
        throw new MalibuEHBPError(
          EHBPErrorCode.ChunkTooLarge,
          `response exceeded maximum allowed size of ${maxBytes} bytes`,
        );
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  return chunks.length === 1 ? chunks[0]! : concatBytes(...chunks);
}

export interface KeyManagerOptions {
  baseURL?: string;
  /** Verify /v1/ehbp/attestation and TDX quote binding on key fetch (default: true). */
  verifyAttestation?: boolean;
  /** Optional attestation pinning policy (MRTD, RTMR0-3, confinement hash). */
  attestationPolicy?: AttestationPolicy;
  /** Cache TTL in milliseconds (default: 300000, bounded to [5000, 3600000]). */
  keyTtlMs?: number;
  /** Timeout for key/attestation discovery fetches in milliseconds (default: 10000). */
  discoveryTimeoutMs?: number;
  /** Optional raw query string for /.well-known/hpke-keys (e.g. "model=..."). */
  keysQuery?: string;
  /** Custom underlying fetch implementation (defaults to globalThis.fetch). */
  fetch?: typeof globalThis.fetch;
  /** Optional clock override for deterministic tests. */
  now?: () => number;
  /** Optional sleep override for deterministic Retry-After tests. */
  sleep?: (ms: number) => Promise<void>;
}

export interface CachedKeyState {
  readonly keyConfig: ParsedOhttpKeyConfig;
  readonly attestation: AttestationVerificationResult | null;
  readonly fetchedAt: number;
  readonly expiresAt: number;
}

interface InFlightFetch {
  readonly promise: Promise<CachedKeyState>;
  readonly allowCachedOn429: boolean;
  readonly generation: number;
}

export class MalibuKeyManager {
  readonly origin: URL;
  private readonly verifyAttestation: boolean;
  private readonly attestationPolicy: AttestationPolicy;
  private readonly keyTtlMs: number;
  private readonly discoveryTimeoutMs: number;
  private readonly keysQuery: string;
  private readonly fetchImpl: typeof globalThis.fetch;
  private readonly now: () => number;
  private readonly sleep: (ms: number) => Promise<void>;

  private cached: CachedKeyState | null = null;
  private attestationRetryNotBefore = -Infinity;
  private failureCooldownUntil = -Infinity;
  private generation = 0;
  private inFlight: InFlightFetch | null = null;

  constructor(options: KeyManagerOptions = {}) {
    this.origin = parseAndValidateOrigin(options.baseURL ?? DEFAULT_MALIBU_ORIGIN);
    this.verifyAttestation = options.verifyAttestation ?? true;
    this.attestationPolicy = options.attestationPolicy ?? {};
    const requestedTtl = options.keyTtlMs ?? DEFAULT_KEY_TTL_MS;
    this.keyTtlMs = Math.max(MIN_KEY_TTL_MS, Math.min(MAX_KEY_TTL_MS, requestedTtl));
    this.discoveryTimeoutMs = options.discoveryTimeoutMs ?? DEFAULT_DISCOVERY_TIMEOUT_MS;
    this.keysQuery = (options.keysQuery ?? "").replace(/^\?/, "");
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.now = options.now ?? (() => Date.now());
    this.sleep = options.sleep ?? defaultSleep;
  }

  getCached(): CachedKeyState | null {
    return this.cached;
  }

  invalidate(): void {
    this.generation++;
    this.cached = null;
    this.attestationRetryNotBefore = -Infinity;
    this.failureCooldownUntil = -Infinity;
    this.inFlight = null;
  }

  private canUseCachedFallback(cached: CachedKeyState | null, now: number): boolean {
    if (!cached) return false;
    if (now >= cached.expiresAt + MAX_ATTESTATION_STALE_MS) return false;
    if (!this.verifyAttestation) return true;
    return cached.attestation?.valid === true;
  }

  private startFetch(allowCachedOn429: boolean): Promise<CachedKeyState> {
    const gen = this.generation;
    const promise = this.fetchAndVerify(allowCachedOn429, gen).finally(() => {
      if (this.inFlight?.promise === promise) {
        this.inFlight = null;
      }
    });
    this.inFlight = { promise, allowCachedOn429, generation: gen };
    return promise;
  }

  async getKey(forceRefresh = false): Promise<CachedKeyState> {
    while (true) {
      const now = this.now();
      if (!forceRefresh && this.cached && now < this.cached.expiresAt) {
        return this.cached;
      }
      if (!forceRefresh && this.canUseCachedFallback(this.cached, now) && now < this.attestationRetryNotBefore) {
        return this.cached!;
      }
      const cur = this.inFlight;
      if (cur && cur.generation === this.generation) {
        if (!forceRefresh || !cur.allowCachedOn429) {
          return cur.promise;
        }
        try {
          await cur.promise;
        } catch {
          // Re-check state after the fallback-capable fetch settles.
        }
        continue;
      }
      if (now < this.failureCooldownUntil && (forceRefresh || !this.canUseCachedFallback(this.cached, now))) {
        throw new MalibuEHBPError(
          EHBPErrorCode.AttestationFailed,
          "attestation endpoint returned HTTP 429 (rate limited)",
        );
      }
      return this.startFetch(!forceRefresh);
    }
  }

  /**
   * Refreshes the key if the cached key still matches the stale fingerprint
   * (coalescing concurrent rotation refreshes). Never silently returns the
   * rejected stale key on attestation 429, and honors failure cooldown so
   * repeated 422s do not trigger retry storms.
   */
  async refreshStaleKey(staleFingerprint: string): Promise<CachedKeyState> {
    while (true) {
      const now = this.now();
      if (this.cached && this.cached.keyConfig.fingerprint !== staleFingerprint && now < this.cached.expiresAt) {
        return this.cached;
      }
      const cur = this.inFlight;
      if (cur && cur.generation === this.generation) {
        if (!cur.allowCachedOn429) {
          return cur.promise;
        }
        try {
          const joined = await cur.promise;
          if (
            cur.generation === this.generation &&
            joined.keyConfig.fingerprint !== staleFingerprint &&
            this.now() < joined.expiresAt
          ) {
            return joined;
          }
        } catch {
          // Fall through and re-check state/inFlight before starting a new fetch.
        }
        continue;
      }
      if (now < this.failureCooldownUntil) {
        throw new MalibuEHBPError(
          EHBPErrorCode.AttestationFailed,
          "attestation endpoint returned HTTP 429 (rate limited)",
        );
      }
      return this.startFetch(false);
    }
  }

  private async fetchDiscovery(path: string, query: string): Promise<Response> {
    const url = new URL(path, this.origin);
    if (query) {
      url.search = query;
    }
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), this.discoveryTimeoutMs);
    try {
      const resp = await this.fetchImpl(url.toString(), {
        method: "GET",
        redirect: "manual",
        signal: controller.signal,
      });
      if (resp.status >= 300 && resp.status < 400) {
        try {
          await resp.body?.cancel();
        } catch {
          // ignore
        }
        throw new MalibuEHBPError(
          EHBPErrorCode.UnexpectedRedirect,
          `unexpected redirect (${resp.status}) while fetching ${path}`,
        );
      }
      return resp;
    } finally {
      clearTimeout(timer);
    }
  }

  private async fetchKeyConfig(): Promise<ParsedOhttpKeyConfig> {
    const keysResp = await this.fetchDiscovery(KEYS_PATH, this.keysQuery);
    if (keysResp.status !== 200) {
      try {
        await keysResp.body?.cancel();
      } catch {
        // ignore
      }
      throw new MalibuEHBPError(
        EHBPErrorCode.InvalidKeyConfig,
        `key discovery returned HTTP ${keysResp.status}`,
      );
    }
    const contentType = keysResp.headers.get("content-type");
    if (!isMediaType(contentType, KEYS_MEDIA_TYPE)) {
      try {
        await keysResp.body?.cancel();
      } catch {
        // ignore
      }
      throw new MalibuEHBPError(
        EHBPErrorCode.InvalidKeyConfig,
        `invalid key discovery content-type: ${contentType ?? "(missing)"}`,
      );
    }

    let rawKeys: Uint8Array;
    try {
      rawKeys = await readBoundedBytes(keysResp, MAX_DISCOVERY_BYTES);
    } catch (err) {
      if (err instanceof MalibuEHBPError && err.code === EHBPErrorCode.ChunkTooLarge) {
        throw new MalibuEHBPError(
          EHBPErrorCode.InvalidKeyConfig,
          `key discovery response exceeded ${MAX_DISCOVERY_BYTES} bytes`,
          { cause: err },
        );
      }
      throw err;
    }

    return parseOhttpKeys(rawKeys);
  }

  private async fetchAndVerify(allowCachedOn429: boolean, startGeneration: number): Promise<CachedKeyState> {
    let keyConfig = await this.fetchKeyConfig();
    let attestation: AttestationVerificationResult | null = null;

    if (this.verifyAttestation) {
      let totalWaitMs = 0;
      let attResp: Response | null = null;
      for (let attempt = 0; ; attempt++) {
        if (attempt > 0) {
          keyConfig = await this.fetchKeyConfig();
        }
        const resp = await this.fetchDiscovery(ATTESTATION_PATH, this.keysQuery);
        if (resp.status === 429) {
          let retryAfterMs = DEFAULT_ATTESTATION_RETRY_AFTER_MS;
          let now = 0;
          try {
            now = this.now();
            retryAfterMs = parseRetryAfterMs(resp.headers.get("retry-after"), now);
          } finally {
            try {
              await resp.body?.cancel();
            } catch {
              // ignore
            }
          }
          if (allowCachedOn429 && this.generation === startGeneration && this.canUseCachedFallback(this.cached, now)) {
            this.attestationRetryNotBefore = now + retryAfterMs;
            return this.cached!;
          }
          if (attempt < MAX_ATTESTATION_429_RETRIES && totalWaitMs + retryAfterMs <= MAX_ATTESTATION_TOTAL_RETRY_WAIT_MS) {
            totalWaitMs += retryAfterMs;
            await this.sleep(retryAfterMs);
            continue;
          }
          if (this.generation === startGeneration) {
            this.failureCooldownUntil = now + retryAfterMs;
          }
          throw new MalibuEHBPError(
            EHBPErrorCode.AttestationFailed,
            "attestation endpoint returned HTTP 429 (rate limited)",
          );
        }
        if (resp.status !== 200) {
          try {
            await resp.body?.cancel();
          } catch {
            // ignore
          }
          throw new MalibuEHBPError(
            EHBPErrorCode.AttestationFailed,
            `attestation endpoint returned HTTP ${resp.status}`,
          );
        }
        attResp = resp;
        break;
      }
      let rawAttBytes: Uint8Array;
      try {
        rawAttBytes = await readBoundedBytes(attResp, MAX_ATTESTATION_BYTES);
      } catch (err) {
        throw new MalibuEHBPError(
          EHBPErrorCode.AttestationFailed,
          `attestation response exceeded ${MAX_ATTESTATION_BYTES} bytes`,
          { cause: err },
        );
      }

      let bundle: unknown;
      try {
        const text = new TextDecoder("utf-8", { fatal: true }).decode(rawAttBytes);
        bundle = JSON.parse(text);
      } catch (err) {
        throw new MalibuEHBPError(
          EHBPErrorCode.AttestationFailed,
          "attestation response is not valid UTF-8 JSON",
          { cause: err },
        );
      }

      attestation = await verifyAttestationBundle(keyConfig.rawConfig, bundle, this.attestationPolicy);
      if (!attestation.valid) {
        throw new MalibuEHBPError(
          EHBPErrorCode.AttestationFailed,
          `TDX attestation verification failed: ${attestation.reasons.join("; ")}`,
        );
      }
    }

    const fetchedAt = this.now();
    const state: CachedKeyState = {
      keyConfig,
      attestation,
      fetchedAt,
      expiresAt: fetchedAt + this.keyTtlMs,
    };
    if (this.generation === startGeneration) {
      this.cached = state;
      this.attestationRetryNotBefore = -Infinity;
      this.failureCooldownUntil = -Infinity;
    }
    return state;
  }
}
