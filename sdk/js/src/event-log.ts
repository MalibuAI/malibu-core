import { MEASUREMENT_BYTES, MEASUREMENT_HEX_LENGTH, type TDXMeasurements } from "./dcap.js";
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

export const MAX_EVENT_LOG_ENTRIES = 2048;
const COLON_BYTE = new Uint8Array([0x3a]);
/** dstack's runtime event type: every RTMR3 entry must carry it (sdk/reference/APP-IDENTITY.md rule 4). */
export const DSTACK_RUNTIME_EVENT_TYPE = 0x08000001;
const APP_ID_HEX_LENGTH = 40;
const MAX_KEY_PROVIDER_PAYLOAD_BYTES = 4096;

export interface EventLogEntry {
  readonly imr: number;
  readonly event_type: number;
  readonly digest: string;
  readonly event?: string;
  readonly event_payload?: string;
}

export interface EventLogVerification {
  /** RTMR0-3 replay matches the quote and RTMR3 has one digest-verified compose-hash. */
  readonly verified: boolean;
  readonly eventCount: number;
  readonly rtmrMatched: readonly [boolean, boolean, boolean, boolean];
  readonly replayedRtmr: readonly [string, string, string, string];
  readonly composeHash: string;
  readonly composeHashDigestVerified: boolean;
  /** 40-hex app-id; set only for exactly one digest-verified RTMR3 app-id event. */
  readonly appId: string;
  /** KMS key-provider id (lowercase hex); set only for exactly one digest-verified, well-formed RTMR3 key-provider event. */
  readonly keyProviderId: string;
  /** True when appId and keyProviderId are both set (see sdk/reference/APP-IDENTITY.md). */
  readonly appIdentityEventsVerified: boolean;
  readonly instanceId: string;
  readonly osImageHash: string;
  readonly reasons: readonly string[];
  /** Problems with the app-id / key-provider events; they fail verification only when app identity is pinned. */
  readonly appIdentityReasons: readonly string[];
}

async function computeDstackEventDigest(
  eventType: number,
  eventName: string,
  payloadHex: string,
): Promise<Uint8Array | null> {
  if (!Number.isInteger(eventType) || eventType < 0 || eventType > 0xffffffff) {
    return null;
  }
  const cleanPayload = trimASCII(payloadHex);
  const payloadBytes = cleanPayload.length === 0 ? new Uint8Array(0) : hexToBytes(cleanPayload);
  if (payloadBytes === null) {
    return null;
  }
  return sha384(concatBytes(uint32LE(eventType), COLON_BYTE, utf8Bytes(eventName), COLON_BYTE, payloadBytes));
}

async function eventDigestMatches(eventType: unknown, eventName: string, payload: string, digest: Uint8Array): Promise<boolean> {
  if (typeof eventType !== "number") return false;
  const expected = await computeDstackEventDigest(eventType, eventName, payload);
  return expected !== null && constantTimeEqual(expected, digest);
}

function isLowerHex(value: string, length?: number): boolean {
  return (length === undefined ? value.length > 0 && value.length % 2 === 0 : value.length === length) &&
    /^[0-9a-f]+$/.test(value);
}

/** Decode a dstack key-provider payload (hex of {"name":"kms","id":"<hex>"}) to its lowercase id, or "". */
export function parseKeyProviderPayload(payloadHex: string): string {
  if (!isLowerHex(payloadHex) || payloadHex.length / 2 > MAX_KEY_PROVIDER_PAYLOAD_BYTES) return "";
  const bytes = hexToBytes(payloadHex);
  if (!bytes) return "";
  let obj: unknown;
  try {
    obj = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
  } catch {
    return "";
  }
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) return "";
  const rec = obj as Record<string, unknown>;
  if (rec.name !== "kms" || typeof rec.id !== "string") return "";
  return isLowerHex(rec.id) ? rec.id : "";
}

function failure(reason: string, eventCount = 0): EventLogVerification {
  return {
    verified: false,
    eventCount,
    rtmrMatched: [false, false, false, false],
    replayedRtmr: ["", "", "", ""],
    composeHash: "",
    composeHashDigestVerified: false,
    appId: "",
    keyProviderId: "",
    appIdentityEventsVerified: false,
    instanceId: "",
    osImageHash: "",
    reasons: [reason],
    appIdentityReasons: [reason],
  };
}

/**
 * Replays the TDX RTMR0-3 event log via SHA-384 against the DCAP-verified quote
 * measurements, verifies the dstack v3 `compose-hash` event digest, and reads the
 * `app-id` and `key-provider` events (sdk/reference/APP-IDENTITY.md).
 */
export async function verifyEventLog(
  eventLogJson: string | undefined,
  measurements: TDXMeasurements | null,
): Promise<EventLogVerification> {
  if (!measurements) {
    return failure("cannot replay event_log without DCAP-verified quote measurements");
  }
  if (typeof eventLogJson !== "string" || trimASCII(eventLogJson).length === 0) {
    return failure("event_log is missing from attestation bundle");
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(eventLogJson);
  } catch {
    return failure("event_log is not valid JSON");
  }
  if (!Array.isArray(parsed) || parsed.length === 0) {
    return failure("event_log must be a non-empty JSON array");
  }
  if (parsed.length > MAX_EVENT_LOG_ENTRIES) {
    return failure(`event_log exceeds maximum of ${MAX_EVENT_LOG_ENTRIES} entries`, parsed.length);
  }

  const reasons: string[] = [];
  const appReasons: string[] = [];
  const zero48 = new Uint8Array(MEASUREMENT_BYTES);
  const acc: [Uint8Array, Uint8Array, Uint8Array, Uint8Array] = [
    new Uint8Array(zero48),
    new Uint8Array(zero48),
    new Uint8Array(zero48),
    new Uint8Array(zero48),
  ];

  let composeHash = "";
  let composeHashCount = 0;
  let composeHashDigestVerified = false;
  let appIdCount = 0;
  let appIdCandidate = "";
  let keyProviderCount = 0;
  let keyProviderCandidate = "";
  let instanceId = "";
  let osImageHash = "";
  let parseError = false;

  for (let i = 0; i < parsed.length; i++) {
    const raw = parsed[i];
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
      reasons.push(`event_log[${i}] must be a JSON object`);
      parseError = true;
      break;
    }
    const entry = raw as Record<string, unknown>;
    const imr = entry.imr;
    const digestStr = entry.digest;
    const eventType = entry.event_type;
    const eventName = typeof entry.event === "string" ? entry.event : "";
    const eventPayload = typeof entry.event_payload === "string" ? asciiLower(trimASCII(entry.event_payload)) : "";

    if (typeof imr !== "number" || !Number.isInteger(imr) || imr < 0 || imr > 3) {
      reasons.push(`event_log[${i}].imr must be an integer in [0, 3]`);
      parseError = true;
      break;
    }
    if (typeof digestStr !== "string") {
      reasons.push(`event_log[${i}].digest must be a string`);
      parseError = true;
      break;
    }
    const digestBytes = hexToBytes(digestStr);
    if (!digestBytes || digestBytes.length !== MEASUREMENT_BYTES) {
      reasons.push(`event_log[${i}].digest must be ${MEASUREMENT_HEX_LENGTH} hex characters`);
      parseError = true;
      break;
    }

    acc[imr] = await sha384(concatBytes(acc[imr]!, digestBytes));
    if (imr !== 3) continue;

    // Rule 4: the replay binds only digests, so every RTMR3 entry's name and
    // payload must reproduce its digest; otherwise a served log could relabel
    // the OS image's events.
    if (eventType !== DSTACK_RUNTIME_EVENT_TYPE) {
      reasons.push(`event_log[${i}] RTMR3 event_type must be ${DSTACK_RUNTIME_EVENT_TYPE}`);
      continue;
    }
    if (eventPayload.length > 0 && !isLowerHex(eventPayload)) {
      reasons.push(`event_log[${i}] RTMR3 event_payload must be hex`);
      continue;
    }
    if (!(await eventDigestMatches(eventType, eventName, eventPayload, digestBytes))) {
      reasons.push(`event_log[${i}] RTMR3 digest does not match SHA-384(event_type:event:payload)`);
      continue;
    }

    if (eventName === "compose-hash") {
      composeHashCount++;
      if (!isLowerHex(eventPayload, 64)) {
        reasons.push("RTMR3 compose-hash event_payload must be 64 hex characters");
      } else {
        composeHash = eventPayload;
        if (typeof eventType !== "number") {
          reasons.push("RTMR3 compose-hash event_type must be a number");
        } else if (await eventDigestMatches(eventType, eventName, eventPayload, digestBytes)) {
          composeHashDigestVerified = true;
        } else {
          reasons.push("RTMR3 compose-hash digest does not match SHA-384(event_type:event:payload)");
        }
      }
    } else if (eventName === "app-id") {
      appIdCount++;
      if (!isLowerHex(eventPayload, APP_ID_HEX_LENGTH)) {
        appReasons.push("RTMR3 app-id event_payload must be 40 hex characters");
      } else if (!(await eventDigestMatches(eventType, eventName, eventPayload, digestBytes))) {
        appReasons.push("RTMR3 app-id digest does not match SHA-384(event_type:event:payload)");
      } else {
        appIdCandidate = eventPayload;
      }
    } else if (eventName === "key-provider") {
      keyProviderCount++;
      const id = parseKeyProviderPayload(eventPayload);
      if (!id) {
        appReasons.push('RTMR3 key-provider event_payload must be hex of {"name":"kms","id":"<hex>"}');
      } else if (!(await eventDigestMatches(eventType, eventName, eventPayload, digestBytes))) {
        appReasons.push("RTMR3 key-provider digest does not match SHA-384(event_type:event:payload)");
      } else {
        keyProviderCandidate = id;
      }
    } else if (
      (eventName === "instance-id" || eventName === "os-image-hash") &&
      (eventName === "os-image-hash" ? isLowerHex(eventPayload, 64) : isLowerHex(eventPayload)) &&
      (await eventDigestMatches(eventType, eventName, eventPayload, digestBytes))
    ) {
      if (eventName === "instance-id") instanceId = eventPayload;
      else osImageHash = eventPayload;
    }
  }

  if (composeHashCount === 0) {
    reasons.push("RTMR3 event_log is missing compose-hash event");
  } else if (composeHashCount > 1) {
    reasons.push("RTMR3 event_log contains multiple compose-hash events");
    composeHashDigestVerified = false;
  }
  if (appIdCount !== 1) {
    appReasons.push(`RTMR3 event_log must contain exactly one app-id event (found ${appIdCount})`);
  }
  if (keyProviderCount !== 1) {
    appReasons.push(`RTMR3 event_log must contain exactly one key-provider event (found ${keyProviderCount})`);
  }

  const replayedRtmr: [string, string, string, string] = [
    bytesToHex(acc[0]),
    bytesToHex(acc[1]),
    bytesToHex(acc[2]),
    bytesToHex(acc[3]),
  ];
  const quoteRtmr = [measurements.rtmr0, measurements.rtmr1, measurements.rtmr2, measurements.rtmr3] as const;
  const rtmrMatched: [boolean, boolean, boolean, boolean] = [false, false, false, false];
  for (let i = 0; i < 4; i++) {
    const qBytes = hexToBytes(quoteRtmr[i]!);
    const matched = qBytes !== null && qBytes.length === MEASUREMENT_BYTES && constantTimeEqual(acc[i]!, qBytes);
    rtmrMatched[i] = matched;
    if (!matched && !parseError) {
      reasons.push(`event_log SHA-384 replay for RTMR${i} does not match signed TDX quote`);
    }
  }

  const allRtmrMatched = rtmrMatched[0] && rtmrMatched[1] && rtmrMatched[2] && rtmrMatched[3];
  const verified = reasons.length === 0 && allRtmrMatched && composeHashDigestVerified;
  const appId = appIdCount === 1 ? appIdCandidate : "";
  const keyProviderId = keyProviderCount === 1 ? keyProviderCandidate : "";
  const appIdentityEventsVerified = verified && appId !== "" && keyProviderId !== "";
  return {
    verified,
    eventCount: parsed.length,
    rtmrMatched,
    replayedRtmr,
    composeHash,
    composeHashDigestVerified,
    appId: verified ? appId : "",
    keyProviderId: verified ? keyProviderId : "",
    appIdentityEventsVerified,
    instanceId,
    osImageHash,
    reasons,
    appIdentityReasons: [...reasons, ...appReasons],
  };
}
