import {
  type AttestationBundle,
  type AttestationPolicy,
  type AttestationVerificationResult,
  MALIBU_TEE_APP_IDENTITY,
  MALIBU_TEE_IMAGE_PINS,
  MALIBU_TEE_IMAGES,
  MAX_ATTESTATION_BYTES,
  MEASUREMENT_BYTES,
  MEASUREMENT_HEX_LENGTH,
  TCB_STATUS_NOT_EVALUATED,
  type TDXMeasurements,
  verifyAttestationBundle,
} from "./attestation.js";
import {
  asciiLower,
  bytesToHex,
  concatBytes,
  constantTimeEqual,
  hexToBytes,
  sha384,
  trimASCII,
  uint32LE,
  utf8Bytes,
} from "./bytes.js";
import { type EventLogVerification, verifyEventLog } from "./event-log.js";
import {
  ATTESTATION_PATH,
  isMediaType,
  KEYS_MEDIA_TYPE,
  KEYS_PATH,
  MAX_DISCOVERY_BYTES,
  parseOhttpKeys,
} from "./ehbp.js";
import {
  DEFAULT_DISCOVERY_TIMEOUT_MS,
  DEFAULT_MALIBU_ORIGIN,
  parseAndValidateOrigin,
  readBoundedBytes,
} from "./key-manager.js";

export const MAX_ACCOUNT_RESPONSE_BYTES = 64 * 1024;
const BALANCE_PATH = "/v1/balance";
const ACTIVITY_PATH = "/v1/activity?limit=1&status=ok";
const RECEIPT_PATH_PREFIX = "/v1/receipts/";
// The request id alphabet the gateway echoes to buyers; "." and ".." are
// refused separately because a URL parser resolves them as path segments.
const RECEIPT_REQUEST_ID_PATTERN = /^[A-Za-z0-9_.:-]{1,128}$/;
const RECEIPT_TOKEN_PATTERN = /^[a-z][a-z0-9_]{0,63}$/;
const RECEIPT_FINGERPRINT_PATTERN = /^[A-Za-z0-9:+/=_-]{1,128}$/;
// Outcomes that settle a request on a provider's receipt. zero_settled also has
// a valid receipt but means nothing was delivered.
const RECEIPT_SETTLED_OUTCOMES = new Set(["verified", "relay_blind_settled"]);

export interface ProofBalanceSummary {
  readonly availableUsd: string;
  readonly creditBalanceUsd: string;
  readonly paidUsd: string;
}

export interface ProofLatestRequestSummary {
  readonly requestId: string;
  readonly createdAt: string;
  readonly kind: string;
  readonly model: string;
  readonly status: string;
  readonly ttftMs: number | null;
  readonly totalLatencyMs: number | null;
  readonly decodeTokPerS: number | null;
  readonly promptTokens: number | null;
  readonly cachedPromptTokens: number | null;
  readonly completionTokens: number | null;
  readonly costUsdMicros: number | null;
  readonly cacheSavingsUsdMicros: number | null;
}

/**
 * What Malibu recorded about the latest request's receipt, from
 * GET /v1/receipts/{request_id}. That route returns metadata only, never the
 * signed envelope, so this is Malibu's statement and not a local signature check.
 */
export interface ProofReceiptSummary {
  readonly requestId: string;
  /**
   * `provider_signed`: Malibu reports it settled the request on a valid provider-signed receipt.
   * `none`: metered by the gateway, no provider receipt exists.
   * `not_settled`: an attempt exists but did not settle on a receipt; see `settlementOutcome`.
   * `not_recorded`: no attempt is recorded (yet), also when a request moved from
   *   the provider network to a gateway-metered backend.
   */
  readonly kind: "provider_signed" | "none" | "not_settled" | "not_recorded";
  /** Settlement outcome Malibu reports, for example `verified` or `gateway_metered`. */
  readonly settlementOutcome: string;
  /** Receipt result Malibu reports: `valid`, `invalid`, `inconclusive` or `none`. */
  readonly receiptResult: string;
  readonly closed: boolean;
  readonly providerKeyFingerprint: string;
  /** Always false: the signed envelope is not retrievable, so nothing was checked locally. */
  readonly signatureVerifiedLocally: false;
}

export interface ProofAccountSummary {
  readonly balance: ProofBalanceSummary | null;
  /** The latest completed (status ok) request in the last 24 hours. */
  readonly latestRequest: ProofLatestRequestSummary | null;
  /** Receipt metadata for `latestRequest`. */
  readonly receipt?: ProofReceiptSummary | null;
  readonly balanceError?: string;
  readonly activityError?: string;
  readonly receiptError?: string;
}

export interface VerifyMalibuProofOptions {
  /** Malibu gateway origin (defaults to https://api.malibu.tech). */
  baseURL?: string;
  /** Optional attestation measurement policy (MRTD, RTMR0-3, confinement hash). */
  attestationPolicy?: AttestationPolicy;
  /** Optional expected 64-hex dstack compose_hash to pin against the RTMR3 event log. */
  expectedComposeHash?: string;
  /** Optional expected 96-hex TDX MRCONFIGID measurement to pin against the DCAP quote. */
  expectedMrConfigId?: string;
  /** Optional expected 64-hex binary_zdr_proof_sha256 to pin. */
  expectedBinaryZdrProofSha256?: string;
  /**
   * When true, fail closed unless quote MRTD and RTMR0-2 match all published
   * MALIBU_TEE_IMAGE_PINS constants. Defaults to false (opt-in, matching
   * verifyAttestationBundle so CVM image upgrades do not break older CLI releases).
   */
  requireImagePins?: boolean;
  /**
   * When true, fail closed unless Malibu's app identity matches
   * (MALIBU_TEE_APP_IDENTITY: image registers + app-id + KMS key-provider from
   * the replayed event log; survives Malibu releases). Defaults to false.
   */
  requireAppIdentity?: boolean;
  /**
   * Optional Malibu API key (e.g. from process.env.MALIBU_API_KEY) for read-only
   * balance, latest ZDR-safe activity and receipt metadata lookup. Never logged or included in output.
   */
  apiKey?: string;
  /** Per-request timeout in ms (defaults to 10000). */
  timeoutMs?: number;
  /** Custom fetch implementation (defaults to globalThis.fetch). */
  fetch?: typeof globalThis.fetch;
  /** Optional verification clock in ms (defaults to Date.now()). */
  nowMs?: number;
}

export interface MalibuProofReport {
  readonly valid: boolean;
  readonly origin: string;
  readonly verifiedAt: string;
  readonly quoteSignatureVerified: boolean;
  readonly quoteVersion: 4 | 5 | null;
  readonly nonDebugPolicyVerified: boolean;
  readonly ramOnlyKey: boolean;
  readonly boundary: string;
  readonly tcbStatus: typeof TCB_STATUS_NOT_EVALUATED | "";
  readonly enclaveScopeNote: string;
  readonly keyId: string;
  readonly ohttpKeyId: number | null;
  readonly ohttpKeysSha256: string;
  readonly confinementHash: string;
  readonly binaryZdrProofSha256: string;
  readonly pckRootSha256: string;
  readonly measurements: TDXMeasurements | null;
  /**
   * True only when all four published MALIBU_TEE_IMAGE_PINS constants (MRTD,
   * RTMR0-2) are defined and match the verified quote. Informational by default
   * (returns false if any pin constant is unset or mismatched) unless
   * `requireImagePins: true` is passed.
   */
  readonly imagePinsMatched: boolean;
  readonly codeIdentityPinned: boolean;
  /** Image registers, app-id and key-provider id pinned and matched (sdk/reference/APP-IDENTITY.md). */
  readonly appIdentityPinned: boolean;
  readonly eventLog: EventLogVerification | null;
  readonly account: ProofAccountSummary | null;
  readonly reasons: readonly string[];
}

export interface RenderProofCardOptions {
  /** Emit ANSI color sequences (defaults to false). */
  color?: boolean;
  /** Inner card width in characters (defaults to 76 for an 80-column card, minimum 60). */
  width?: number;
}

function isValidHexOfLength(value: string, expectedLength: number): boolean {
  return value.length === expectedLength && /^[0-9a-f]+$/.test(value);
}

/**
 * Strip ANSI escape sequences and non-printable ASCII control chars so untrusted
 * remote fields can never inject terminal escape codes.
 */
function sanitizeTerminalText(input: string): string {
  // Strip CSI/OSC/ESC sequences first, then drop remaining C0/DEL/C1 control chars.
  return input
    .replace(/\u001b\[[0-?]*[ -/]*[@-~]/g, "")
    .replace(/\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)/g, "")
    .replace(/[\u0000-\u001f\u007f-\u009f]/g, "");
}

function shortHex(hex: string, head = 16, tail = 8): string {
  const clean = sanitizeTerminalText(hex);
  if (!clean) return "(none)";
  if (clean.length <= head + tail + 3) return clean;
  return `${clean.slice(0, head)}...${clean.slice(-tail)}`;
}

function matchesMalibuImagePins(measurements: TDXMeasurements | null): boolean {
  if (!measurements || MALIBU_TEE_IMAGES.length === 0) return false;
  const gotMrtd = hexToBytes(measurements.mrtd);
  const gotRtmr0 = hexToBytes(measurements.rtmr0);
  const gotRtmr1 = hexToBytes(measurements.rtmr1);
  const gotRtmr2 = hexToBytes(measurements.rtmr2);
  if (
    !gotMrtd || gotMrtd.length !== MEASUREMENT_BYTES ||
    !gotRtmr0 || gotRtmr0.length !== MEASUREMENT_BYTES ||
    !gotRtmr1 || gotRtmr1.length !== MEASUREMENT_BYTES ||
    !gotRtmr2 || gotRtmr2.length !== MEASUREMENT_BYTES
  ) {
    return false;
  }
  let matched = 0;
  for (const img of MALIBU_TEE_IMAGES) {
    const wm = hexToBytes(img.mrtd);
    const w0 = hexToBytes(img.rtmr0);
    const w1 = hexToBytes(img.rtmr1);
    const w2 = hexToBytes(img.rtmr2);
    if (!wm || !w0 || !w1 || !w2) return false;
    const eq =
      (constantTimeEqual(wm, gotMrtd) ? 1 : 0) &
      (constantTimeEqual(w0, gotRtmr0) ? 1 : 0) &
      (constantTimeEqual(w1, gotRtmr1) ? 1 : 0) &
      (constantTimeEqual(w2, gotRtmr2) ? 1 : 0);
    matched |= eq;
  }
  return matched === 1;
}

async function fetchBoundedResponse(
  fetchImpl: typeof globalThis.fetch,
  url: string,
  headers: Record<string, string>,
  maxBytes: number,
  timeoutMs: number,
): Promise<{ status: number; contentType: string; bytes: Uint8Array }> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetchImpl(url, {
      method: "GET",
      headers,
      redirect: "error",
      signal: controller.signal,
    });
    const bytes = await readBoundedBytes(res, maxBytes);
    return {
      status: res.status,
      contentType: res.headers.get("content-type") ?? "",
      bytes,
    };
  } finally {
    clearTimeout(timer);
  }
}

function readOptionalNumber(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}

function readOptionalString(v: unknown): string {
  return typeof v === "string" ? sanitizeTerminalText(v) : "";
}

function readReceiptToken(v: unknown): string {
  return typeof v === "string" && RECEIPT_TOKEN_PATTERN.test(v) ? v : "";
}

function parseReceiptView(raw: unknown, requestId: string): ProofReceiptSummary | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const view = raw as Record<string, unknown>;
  if (view.request_id !== requestId || !Array.isArray(view.attempts)) return null;
  const attempts = view.attempts.filter(
    (a): a is Record<string, unknown> => !!a && typeof a === "object" && !Array.isArray(a),
  );
  // A retried request has several attempts: report the last one that settled on
  // a receipt, otherwise the last one.
  const settled = attempts.filter(
    (a) => a.receipt_result === "valid" && RECEIPT_SETTLED_OUTCOMES.has(String(a.settlement_outcome)),
  );
  const attempt = settled[settled.length - 1] ?? attempts[attempts.length - 1];
  const fingerprint = attempt?.provider_receipt_key_fingerprint;
  const receiptResult = readReceiptToken(attempt?.receipt_result);
  const kind = !attempt
    ? "not_recorded"
    : settled.length > 0
      ? "provider_signed"
      : receiptResult === "none"
        ? "none"
        : "not_settled";
  return {
    requestId,
    kind,
    settlementOutcome: readReceiptToken(attempt?.settlement_outcome),
    receiptResult,
    closed: attempt?.closed === true,
    providerKeyFingerprint:
      typeof fingerprint === "string" && RECEIPT_FINGERPRINT_PATTERN.test(fingerprint) ? fingerprint : "",
    signatureVerifiedLocally: false,
  };
}

async function fetchReceiptSummary(
  fetchImpl: typeof globalThis.fetch,
  origin: URL,
  authHeaders: Record<string, string>,
  requestId: string,
  timeoutMs: number,
): Promise<{ receipt: ProofReceiptSummary | null; receiptError?: string }> {
  if (!RECEIPT_REQUEST_ID_PATTERN.test(requestId) || /^\.+$/.test(requestId)) {
    return { receipt: null, receiptError: "invalid request id" };
  }
  let res: { status: number; bytes: Uint8Array };
  try {
    res = await fetchBoundedResponse(
      fetchImpl,
      new URL(RECEIPT_PATH_PREFIX + encodeURIComponent(requestId), origin).toString(),
      authHeaders,
      MAX_ACCOUNT_RESPONSE_BYTES,
      timeoutMs,
    );
  } catch {
    return { receipt: null, receiptError: "receipt request failed" };
  }
  if (res.status !== 200) return { receipt: null, receiptError: `HTTP ${res.status}` };
  let receipt: ProofReceiptSummary | null = null;
  try {
    receipt = parseReceiptView(JSON.parse(new TextDecoder().decode(res.bytes)), requestId);
  } catch {
    // Reported below as an invalid response.
  }
  return receipt ? { receipt } : { receipt: null, receiptError: "invalid response from /v1/receipts" };
}

async function fetchAccountSummary(
  fetchImpl: typeof globalThis.fetch,
  origin: URL,
  apiKey: string,
  timeoutMs: number,
): Promise<ProofAccountSummary> {
  const authHeaders = {
    Accept: "application/json",
    Authorization: `Bearer ${apiKey}`,
  };

  let balance: ProofBalanceSummary | null = null;
  let balanceError: string | undefined;
  let latestRequest: ProofLatestRequestSummary | null = null;
  let activityError: string | undefined;

  const [balOutcome, actOutcome] = await Promise.allSettled([
    fetchBoundedResponse(
      fetchImpl,
      new URL(BALANCE_PATH, origin).toString(),
      authHeaders,
      MAX_ACCOUNT_RESPONSE_BYTES,
      timeoutMs,
    ),
    fetchBoundedResponse(
      fetchImpl,
      new URL(ACTIVITY_PATH, origin).toString(),
      authHeaders,
      MAX_ACCOUNT_RESPONSE_BYTES,
      timeoutMs,
    ),
  ]);

  if (balOutcome.status === "fulfilled") {
    if (balOutcome.value.status === 200) {
      try {
        const parsed = JSON.parse(new TextDecoder().decode(balOutcome.value.bytes)) as Record<string, unknown>;
        balance = {
          availableUsd: readOptionalString(parsed.available) || readOptionalString(parsed.credit_balance) || "0.00",
          creditBalanceUsd: readOptionalString(parsed.credit_balance) || readOptionalString(parsed.available) || "0.00",
          paidUsd: readOptionalString(parsed.paid) || "0.00",
        };
      } catch {
        balanceError = "invalid JSON from /v1/balance";
      }
    } else {
      balanceError = `HTTP ${balOutcome.value.status}`;
    }
  } else {
    balanceError = "balance request failed";
  }

  if (actOutcome.status === "fulfilled") {
    if (actOutcome.value.status === 200) {
      try {
        const parsed = JSON.parse(new TextDecoder().decode(actOutcome.value.bytes)) as Record<string, unknown>;
        const rows = Array.isArray(parsed.data) ? parsed.data : [];
        const first = rows[0];
        if (first && typeof first === "object" && !Array.isArray(first)) {
          const row = first as Record<string, unknown>;
          latestRequest = {
            requestId: readOptionalString(row.request_id),
            createdAt: readOptionalString(row.created_at),
            kind: readOptionalString(row.kind) || "text",
            model: readOptionalString(row.model) || "(unknown)",
            status: readOptionalString(row.status) || "unknown",
            ttftMs: readOptionalNumber(row.ttft_ms),
            totalLatencyMs: readOptionalNumber(row.total_latency_ms),
            decodeTokPerS: readOptionalNumber(row.decode_tok_per_s),
            promptTokens: readOptionalNumber(row.prompt_tokens),
            cachedPromptTokens: readOptionalNumber(row.cached_prompt_tokens),
            completionTokens: readOptionalNumber(row.completion_tokens),
            costUsdMicros: readOptionalNumber(row.cost_usd_micros),
            cacheSavingsUsdMicros: readOptionalNumber(row.cache_savings_usd_micros),
          };
        }
      } catch {
        activityError = "invalid JSON from /v1/activity";
      }
    } else {
      activityError = `HTTP ${actOutcome.value.status}`;
    }
  } else {
    activityError = "activity request failed";
  }

  const receiptOutcome = latestRequest
    ? await fetchReceiptSummary(fetchImpl, origin, authHeaders, latestRequest.requestId, timeoutMs)
    : { receipt: null };

  return {
    balance,
    latestRequest,
    ...receiptOutcome,
    ...(balanceError ? { balanceError } : {}),
    ...(activityError ? { activityError } : {}),
  };
}

/**
 * Performs live end-to-end cryptographic verification against a Malibu gateway:
 * - Fetches /.well-known/hpke-keys and /v1/ehbp/attestation (bounded, redirect-blocked)
 * - Verifies Intel SGX/TDX DCAP cert chain, TD_QE identity, quote signature,
 *   non-debug/non-migratable TD attributes, report_data binding, and ram_only_key
 * - Replays event_log via SHA-384 into RTMR0-3 and verifies dstack v3 compose_hash
 * - Optionally fetches balance, the latest completed request and its receipt metadata when apiKey is set
 */
export async function verifyMalibuProof(
  options: VerifyMalibuProofOptions = {},
): Promise<MalibuProofReport> {
  const origin = parseAndValidateOrigin(options.baseURL ?? DEFAULT_MALIBU_ORIGIN);
  const fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
  const timeoutMs = options.timeoutMs ?? DEFAULT_DISCOVERY_TIMEOUT_MS;
  const nowMs = options.nowMs ?? Date.now();
  const verifiedAt = new Date(nowMs).toISOString();
  const reasons: string[] = [];

  const enclaveScopeNote =
    "Attested Intel TDX enclave covers Malibu gateway routing, billing & EHBP decryption; external model providers execute outside this enclave.";

  let keysBytes: Uint8Array | null = null;
  let ohttpKeyId: number | null = null;
  let bundleRaw: AttestationBundle | null = null;

  try {
    const [keysRes, attRes] = await Promise.all([
      fetchBoundedResponse(
        fetchImpl,
        new URL(KEYS_PATH, origin).toString(),
        { Accept: KEYS_MEDIA_TYPE },
        MAX_DISCOVERY_BYTES,
        timeoutMs,
      ),
      fetchBoundedResponse(
        fetchImpl,
        new URL(ATTESTATION_PATH, origin).toString(),
        { Accept: "application/json" },
        MAX_ATTESTATION_BYTES,
        timeoutMs,
      ),
    ]);

    if (keysRes.status !== 200) {
      reasons.push(`key discovery failed with HTTP ${keysRes.status}`);
    } else if (keysRes.contentType && !isMediaType(keysRes.contentType, KEYS_MEDIA_TYPE)) {
      reasons.push(`unexpected key discovery Content-Type: ${sanitizeTerminalText(keysRes.contentType)}`);
    } else {
      keysBytes = keysRes.bytes;
      try {
        ohttpKeyId = (await parseOhttpKeys(keysBytes)).keyId;
      } catch (err) {
        reasons.push(err instanceof Error ? err.message : "invalid OHTTP key config");
      }
    }

    if (attRes.status !== 200) {
      reasons.push(`attestation endpoint failed with HTTP ${attRes.status}`);
    } else {
      try {
        bundleRaw = JSON.parse(new TextDecoder().decode(attRes.bytes)) as AttestationBundle;
      } catch {
        reasons.push("attestation response is not valid JSON");
      }
    }
  } catch (err) {
    reasons.push(err instanceof Error ? sanitizeTerminalText(err.message) : "network verification error");
  }

  let attResult: AttestationVerificationResult | null = null;
  let eventLog: EventLogVerification | null = null;

  if (keysBytes && bundleRaw) {
    const policy: AttestationPolicy = {
      ...(options.requireImagePins ? MALIBU_TEE_IMAGE_PINS : {}),
      ...(options.requireAppIdentity ? MALIBU_TEE_APP_IDENTITY : {}),
      ...(options.attestationPolicy ?? {}),
      nowMs: options.attestationPolicy?.nowMs ?? nowMs,
    };
    attResult = await verifyAttestationBundle(keysBytes, bundleRaw, policy);
    reasons.push(...attResult.reasons);

    if (!attResult.ramOnlyKey) {
      reasons.push("attestation bundle does not assert ram_only_key: true");
    }

    if (attResult.quoteSignatureVerified && attResult.measurements) {
      eventLog = await verifyEventLog(bundleRaw.event_log, attResult.measurements);
      reasons.push(...eventLog.reasons);

      if (options.expectedComposeHash !== undefined) {
        const want = hexToBytes(options.expectedComposeHash);
        const got = eventLog.composeHash ? hexToBytes(eventLog.composeHash) : null;
        if (!want || want.length !== 32) {
          reasons.push("expectedComposeHash must be 64 hex characters");
        } else if (!got || !constantTimeEqual(want, got)) {
          reasons.push("verified RTMR3 compose_hash does not match expectedComposeHash");
        }
      }

      if (options.expectedMrConfigId !== undefined) {
        const want = hexToBytes(options.expectedMrConfigId);
        const got = hexToBytes(attResult.measurements.mrconfigid);
        if (!want || want.length !== MEASUREMENT_BYTES) {
          reasons.push(`expectedMrConfigId must be ${MEASUREMENT_HEX_LENGTH} hex characters`);
        } else if (!got || !constantTimeEqual(want, got)) {
          reasons.push("quote MRCONFIGID does not match expectedMrConfigId");
        }
      }
    }

    const binaryZdr =
      typeof bundleRaw.binary_zdr_proof_sha256 === "string"
        ? asciiLower(trimASCII(bundleRaw.binary_zdr_proof_sha256))
        : "";
    if (options.expectedBinaryZdrProofSha256 !== undefined) {
      const want = hexToBytes(options.expectedBinaryZdrProofSha256);
      const got = binaryZdr ? hexToBytes(binaryZdr) : null;
      if (!want || want.length !== 32) {
        reasons.push("expectedBinaryZdrProofSha256 must be 64 hex characters");
      } else if (!got || !constantTimeEqual(want, got)) {
        reasons.push("binary_zdr_proof_sha256 does not match expectedBinaryZdrProofSha256");
      }
    }
  }

  const rawBinaryZdr =
    bundleRaw && typeof bundleRaw.binary_zdr_proof_sha256 === "string"
      ? asciiLower(trimASCII(bundleRaw.binary_zdr_proof_sha256))
      : "";
  const binaryZdrProofSha256 = isValidHexOfLength(rawBinaryZdr, 64) ? rawBinaryZdr : "";

  const rawConfinementHash = attResult?.confinementHash ?? "";
  const confinementHash = isValidHexOfLength(rawConfinementHash, 64) ? rawConfinementHash : "";

  const imagePinsMatched = matchesMalibuImagePins(attResult?.measurements ?? null);
  if (
    options.requireImagePins &&
    !imagePinsMatched &&
    !reasons.some(
      (r) =>
        r.includes("does not match DCAP-verified TDX quote measurement") ||
        r.includes("do not match any entry in expectedImages"),
    )
  ) {
    reasons.push("quote MRTD/RTMR0-2 measurements do not match MALIBU_TEE_IMAGE_PINS");
  }

  const quoteSignatureVerified = attResult?.quoteSignatureVerified === true;
  const nonDebugPolicyVerified = attResult?.nonDebugPolicyVerified === true;
  const eventLogVerified = eventLog?.verified === true;
  const ramOnlyKey = attResult?.ramOnlyKey === true;
  const valid =
    reasons.length === 0 &&
    quoteSignatureVerified &&
    nonDebugPolicyVerified &&
    eventLogVerified &&
    ramOnlyKey;

  // Never send a Bearer API key to an endpoint that failed TEE attestation.
  const cleanApiKey = typeof options.apiKey === "string" ? trimASCII(options.apiKey) : "";
  const account =
    cleanApiKey && valid
      ? await fetchAccountSummary(fetchImpl, origin, cleanApiKey, timeoutMs)
      : null;

  return {
    valid,
    origin: origin.origin,
    verifiedAt,
    quoteSignatureVerified,
    quoteVersion: attResult?.quoteVersion ?? null,
    nonDebugPolicyVerified,
    ramOnlyKey,
    boundary: attResult?.boundary ?? "",
    tcbStatus: attResult?.tcbStatus ?? "",
    enclaveScopeNote,
    keyId: sanitizeTerminalText(attResult?.keyId ?? ""),
    ohttpKeyId,
    ohttpKeysSha256: attResult?.ohttpKeysSha256 ?? "",
    confinementHash,
    binaryZdrProofSha256,
    pckRootSha256: attResult?.pckRootSha256 ?? "",
    measurements: attResult?.measurements ?? null,
    imagePinsMatched,
    codeIdentityPinned: attResult?.codeIdentityPinned === true,
    appIdentityPinned: attResult?.appIdentityPinned === true,
    eventLog,
    account,
    reasons: [...new Set(reasons)],
  };
}

function formatUsdMicros(micros: number | null): string {
  if (micros === null) return "n/a";
  const usd = micros / 1_000_000;
  if (usd === 0) return "$0.00";
  return `$${usd.toFixed(6)}`;
}

function describeReceipt(receipt: ProofReceiptSummary): string {
  const outcome = sanitizeTerminalText(receipt.settlementOutcome) || "unknown";
  switch (receipt.kind) {
    case "provider_signed": {
      const key = receipt.providerKeyFingerprint ? ` · key ${shortHex(receipt.providerKeyFingerprint, 8, 4)}` : "";
      return `provider-signed, checked by Malibu only${key}`;
    }
    case "none":
      return "unsigned, metered by Malibu's gateway";
    case "not_settled":
      return `no settled receipt (${outcome}${receipt.closed ? "" : ", still open"})`;
    default:
      return "no provider receipt recorded";
  }
}

/**
 * Renders a compact ~15-line terminal cryptographic proof card for `malibu verify`
 * and `@malibu-ai/pi-provider`'s `/malibu-proof` command.
 */
export function renderProofCard(
  report: MalibuProofReport,
  options: RenderProofCardOptions = {},
): string {
  const useColor = options.color === true;
  const innerWidth = Math.max(60, Math.floor(options.width ?? 76));
  const c = {
    reset: useColor ? "\u001b[0m" : "",
    bold: useColor ? "\u001b[1m" : "",
    dim: useColor ? "\u001b[2m" : "",
    green: useColor ? "\u001b[32m" : "",
    red: useColor ? "\u001b[31m" : "",
    yellow: useColor ? "\u001b[33m" : "",
    cyan: useColor ? "\u001b[36m" : "",
  };

  const stripAnsi = (s: string): string => s.replace(/\u001b\[[0-9;]*m/g, "");
  const padLine = (content: string): string => {
    const visible = stripAnsi(content).length;
    if (visible <= innerWidth) {
      return `│ ${content}${" ".repeat(innerWidth - visible)} │`;
    }
    // Strip all SGR sequences before slicing and append reset (empty in plain mode).
    const plain = stripAnsi(content).slice(0, innerWidth - 1) + "…";
    return `│ ${plain}${c.reset} │`;
  };
  const hr = (left: string, fill: string, right: string): string =>
    `${left}${fill.repeat(innerWidth + 2)}${right}`;

  const badge = !report.valid
    ? `${c.bold}${c.red}FAILED${c.reset}`
    : report.codeIdentityPinned || report.appIdentityPinned
      ? `${c.bold}${c.green}VERIFIED${c.reset}`
      : `${c.bold}${c.green}HW VERIFIED${c.reset}`;
  const header = `${c.bold}${c.cyan}MALIBU AI${c.reset} · Live Intel TDX Cryptographic Proof  [${badge}]`;

  let dcapLine: string;
  if (!report.quoteSignatureVerified) {
    dcapLine = `${c.red}FAIL${c.reset} Intel TDX DCAP verification did not pass`;
  } else if (report.nonDebugPolicyVerified && report.ramOnlyKey) {
    dcapLine = `${c.green}PASS${c.reset} TDX v${report.quoteVersion ?? "?"} DCAP · Intel Root CA · Non-debug · RAM-only key`;
  } else {
    const policyTag = report.nonDebugPolicyVerified ? "Non-debug" : `${c.red}TD policy FAIL${c.reset}`;
    const ramTag = report.ramOnlyKey ? "RAM-only key" : `${c.red}ram_only_key FAIL${c.reset}`;
    dcapLine = `${c.red}FAIL${c.reset} TDX v${report.quoteVersion ?? "?"} DCAP · ${policyTag} · ${ramTag}`;
  }

  const rtmrMatchedCount = report.eventLog
    ? report.eventLog.rtmrMatched.filter(Boolean).length
    : 0;
  const replayTag = report.eventLog?.verified
    ? `${c.green}4/4 RTMR replay OK${c.reset}`
    : `${c.red}${rtmrMatchedCount}/4 RTMR replay${c.reset}`;
  const imgTag = report.imagePinsMatched
    ? `${c.green}dstack image pin MATCH${c.reset}`
    : report.reasons.some(
          (r) =>
            r.includes("MALIBU_TEE_IMAGE_PINS") ||
            r.includes("do not match any entry in expectedImages") ||
            r.includes("does not match DCAP-verified TDX quote measurement"),
        )
      ? `${c.red}dstack image pin MISMATCH${c.reset}`
      : `${c.yellow}image UNPINNED (not enforced)${c.reset}`;

  const composeStr = report.eventLog?.composeHash
    ? `${shortHex(report.eventLog.composeHash, 20, 12)} (${report.eventLog.composeHashDigestVerified ? `${c.green}SHA-384 OK${c.reset}` : `${c.red}BAD DIGEST${c.reset}`})`
    : "(missing)";

  const identityLine = report.codeIdentityPinned
    ? `${c.green}code ID PINNED${c.reset} (MRTD + RTMR0-3 matched)`
    : report.appIdentityPinned
      ? `${c.green}app ID PINNED${c.reset} (image + app-id + KMS matched)`
      : `${c.yellow}hardware-only${c.reset} ${c.dim}(pin with --require-app-identity)${c.reset}`;

  const rows: string[] = [
    hr("┌", "─", "┐"),
    padLine(header),
    hr("├", "─", "┤"),
    padLine(`Endpoint    : ${sanitizeTerminalText(report.origin)}  ${c.dim}(${report.verifiedAt.slice(0, 19)}Z)${c.reset}`),
    padLine(`Hardware    : ${dcapLine}`),
    padLine(`Event Log   : ${replayTag} · ${imgTag}`),
    padLine(`Identity    : ${identityLine}`),
    padLine(`EHBP Key    : ${sanitizeTerminalText(report.keyId) || "(none)"}  ${c.dim}(ohttp=${report.ohttpKeyId ?? "?"} · sha256 ${shortHex(report.ohttpKeysSha256, 10, 6)})${c.reset}`),
    padLine(`MRTD        : ${shortHex(report.measurements?.mrtd ?? "", 24, 12)}`),
    padLine(`RTMR3       : ${shortHex(report.measurements?.rtmr3 ?? "", 24, 12)}`),
    padLine(`compose_hash: ${composeStr}`),
    padLine(`MRCONFIGID  : ${shortHex(report.measurements?.mrconfigid ?? "", 24, 12)}`),
    padLine(`ZDR / Conf  : bin ${shortHex(report.binaryZdrProofSha256, 12, 8)} · conf ${shortHex(report.confinementHash, 12, 8)}`),
  ];

  if (report.account) {
    rows.push(hr("├", "─", "┤"));
    if (report.account.balance) {
      rows.push(
        padLine(
          `Balance     : ${c.bold}$${sanitizeTerminalText(report.account.balance.availableUsd)}${c.reset} available  ${c.dim}(credit $${sanitizeTerminalText(report.account.balance.creditBalanceUsd)})${c.reset}`,
        ),
      );
    } else if (report.account.balanceError) {
      rows.push(padLine(`Balance     : ${c.yellow}unavailable (${sanitizeTerminalText(report.account.balanceError)})${c.reset}`));
    }

    if (report.account.latestRequest) {
      const req = report.account.latestRequest;
      const speed =
        req.decodeTokPerS !== null
          ? `${req.decodeTokPerS.toFixed(1)} tok/s`
          : req.totalLatencyMs !== null
            ? `${req.totalLatencyMs}ms`
            : "n/a";
      const cost = formatUsdMicros(req.costUsdMicros);
      const idShort = req.requestId ? shortHex(sanitizeTerminalText(req.requestId), 12, 6) : "n/a";
      rows.push(padLine(`Last Request: ${sanitizeTerminalText(req.model)} · ${speed} · ${cost} · id ${idShort}`));
      if (report.account.receipt) {
        rows.push(padLine(`Receipt     : ${describeReceipt(report.account.receipt)}`));
      } else if (report.account.receiptError) {
        rows.push(padLine(`Receipt     : ${c.yellow}unavailable (${sanitizeTerminalText(report.account.receiptError)})${c.reset}`));
      }
    } else if (report.account.activityError) {
      rows.push(padLine(`Last Request: ${c.yellow}unavailable (${sanitizeTerminalText(report.account.activityError)})${c.reset}`));
    } else {
      rows.push(padLine(`Last Request: ${c.dim}(no completed requests in the last 24h)${c.reset}`));
    }
  }

  rows.push(hr("├", "─", "┤"));
  rows.push(padLine(`${c.dim}TCB/PCS: not checked offline · Scope: gateway/EHBP (external LLMs outside)${c.reset}`));

  if (!report.valid && report.reasons.length > 0) {
    rows.push(hr("├", "─", "┤"));
    for (const reason of report.reasons.slice(0, 4)) {
      rows.push(padLine(`${c.red}✗${c.reset} ${sanitizeTerminalText(reason)}`));
    }
  }

  rows.push(hr("└", "─", "┘"));
  return rows.join("\n");
}

export {
  type EventLogEntry,
  type EventLogVerification,
  MAX_EVENT_LOG_ENTRIES,
  verifyEventLog,
} from "./event-log.js";
