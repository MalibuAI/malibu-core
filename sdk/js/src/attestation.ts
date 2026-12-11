import {
  asciiLower,
  bytesToHex,
  constantTimeEqual,
  hexToBytes,
  isAllZero,
  readUint16LE,
  readUint32LE,
  sha256,
  trimASCII,
} from "./bytes.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";

export const REPORT_DATA_SIZE = 64;
export const MEASUREMENT_BYTES = 48;
export const MEASUREMENT_HEX_LENGTH = 96;
export const MAX_ATTESTATION_BYTES = 512 * 1024;
export const MAX_QUOTE_BYTES = 64 * 1024;

const TDX_HEADER_SIZE = 48;
const TDX_V5_BODY_DESC_SIZE = 6;
const TDX_BODY_MIN_SIZE = 584;
const TDX_ATT_KEY_TYPE_ECDSA_P256 = 2;
const TDX_TEE_TYPE = 0x00000081;

const TDX_MRSIGNERSEAM_OFFSET = 64;
const TDX_SEAMATTR_OFFSET = 112;
const TDX_TDATTR_OFFSET = 120;
const TDX_MRTD_OFFSET = 136;
const TDX_MRCONFIGID_OFFSET = 184;
const TDX_MROWNER_OFFSET = 232;
const TDX_MROWNERCFG_OFFSET = 280;
const TDX_RTMR0_OFFSET = 328;
const TDX_REPORT_DATA_OFFSET = 520;

const TDX_TDATTR_DEBUG = 0x01;
const TDX_TDATTR_TUD_RESERVED = 0xfe;
const TDX_TDATTR_MIGRATABLE = 0x20;

const INTEL_QE_VENDOR_ID = new Uint8Array([
  0x93, 0x9a, 0x72, 0x33, 0xf7, 0x9c, 0x4c, 0xa9,
  0x94, 0x0a, 0x0d, 0xb3, 0x95, 0x7f, 0x06, 0x07,
]);

export interface TDXMeasurements {
  readonly mrtd: string;
  readonly rtmr0: string;
  readonly rtmr1: string;
  readonly rtmr2: string;
  readonly rtmr3: string;
  readonly mrconfigid: string;
  readonly mrowner: string;
  readonly mrownerconfig: string;
}

export interface ParsedTDXQuote {
  readonly version: 4 | 5;
  readonly reportData: Uint8Array;
  readonly measurements: TDXMeasurements;
}

export interface AttestationBundle {
  key_id?: string;
  ohttp_keys_sha256?: string;
  report_data_hex?: string;
  confinement_hash?: string;
  model_weight_root_hash?: string;
  binary_zdr_proof_sha256?: string;
  boundary?: string;
  ram_only_key?: boolean;
  attested?: boolean;
  quote?: string;
  event_log?: string;
}

export interface AttestationPolicy {
  /** Expected 64-hex-char confinement hash in report_data[32:64]. */
  expectedConfinementHash?: string;
  /** Expected 96-hex-char Intel TDX MRTD measurement. */
  expectedMrtd?: string;
  /** Expected 96-hex-char RTMR0 measurement. */
  expectedRtmr0?: string;
  /** Expected 96-hex-char RTMR1 measurement. */
  expectedRtmr1?: string;
  /** Expected 96-hex-char RTMR2 measurement. */
  expectedRtmr2?: string;
  /** Expected 96-hex-char RTMR3 measurement. */
  expectedRtmr3?: string;
  /** Optional array [rtmr0, rtmr1, rtmr2, rtmr3] alternative to individual fields. */
  expectedRtmr?: readonly (string | undefined)[];
  /** Require ram_only_key === true (default: true). */
  requireRamOnlyKey?: boolean;
}

export interface AttestationVerificationResult {
  readonly valid: boolean;
  readonly keyId: string;
  readonly ohttpKeysSha256: string;
  readonly reportDataHex: string;
  readonly confinementHash: string;
  readonly boundary: string;
  readonly ramOnlyKey: boolean;
  readonly attested: boolean;
  readonly quoteVersion: 4 | 5 | null;
  readonly measurements: TDXMeasurements | null;
  readonly reasons: readonly string[];
}

/**
 * Parses an Intel TDX v4/v5 quote structure, validates TD policy (non-debug,
 * non-migratable, Intel-signed TDX module, Intel QE vendor ID), and extracts
 * report_data and TD measurements.
 */
export function parseTDXQuote(raw: Uint8Array): ParsedTDXQuote {
  if (raw.length < TDX_HEADER_SIZE + TDX_BODY_MIN_SIZE + 4) {
    throw new MalibuEHBPError(EHBPErrorCode.AttestationFailed, "TDX quote is too short");
  }
  if (raw.length > MAX_QUOTE_BYTES) {
    throw new MalibuEHBPError(EHBPErrorCode.AttestationFailed, "TDX quote exceeds maximum size");
  }

  const version = readUint16LE(raw, 0);
  if (version !== 4 && version !== 5) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      `unsupported TDX quote version: ${version}`,
    );
  }
  const attKeyType = readUint16LE(raw, 2);
  if (attKeyType !== TDX_ATT_KEY_TYPE_ECDSA_P256) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      `unsupported TDX attestation key type: ${attKeyType}`,
    );
  }
  const teeType = readUint32LE(raw, 4);
  if (teeType !== TDX_TEE_TYPE) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      `quote TEE type is not Intel TDX: 0x${teeType.toString(16)}`,
    );
  }
  const qeVendorId = raw.subarray(12, 28);
  if (!constantTimeEqual(qeVendorId, INTEL_QE_VENDOR_ID)) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "quote QE vendor ID is not Intel",
    );
  }

  let bodyOffset: number;
  let bodySize: number;
  if (version === 4) {
    bodyOffset = TDX_HEADER_SIZE;
    bodySize = TDX_BODY_MIN_SIZE;
  } else {
    const bodyType = readUint16LE(raw, TDX_HEADER_SIZE);
    if (bodyType !== 2 && bodyType !== 3) {
      throw new MalibuEHBPError(
        EHBPErrorCode.AttestationFailed,
        `unsupported TDX v5 body type: ${bodyType}`,
      );
    }
    bodySize = readUint32LE(raw, TDX_HEADER_SIZE + 2);
    if (bodySize < TDX_BODY_MIN_SIZE) {
      throw new MalibuEHBPError(
        EHBPErrorCode.AttestationFailed,
        `TDX v5 body size too small: ${bodySize}`,
      );
    }
    bodyOffset = TDX_HEADER_SIZE + TDX_V5_BODY_DESC_SIZE;
  }

  if (bodyOffset + bodySize + 4 > raw.length) {
    throw new MalibuEHBPError(EHBPErrorCode.AttestationFailed, "truncated TDX quote body");
  }

  const sigDataLen = readUint32LE(raw, bodyOffset + bodySize);
  if (sigDataLen === 0 || bodyOffset + bodySize + 4 + sigDataLen > raw.length) {
    throw new MalibuEHBPError(EHBPErrorCode.AttestationFailed, "invalid or truncated TDX quote signature data");
  }

  const body = raw.subarray(bodyOffset, bodyOffset + bodySize);

  // TD policy checks matching verify/internal/tee/dcap.go:
  // 1. MRSIGNERSEAM must be all zeros (Intel-signed TDX module).
  if (!isAllZero(body.subarray(TDX_MRSIGNERSEAM_OFFSET, TDX_MRSIGNERSEAM_OFFSET + 48))) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "TDX policy violation: non-zero MRSIGNERSEAM",
    );
  }
  // 2. SEAMATTRIBUTES must be all zeros.
  if (!isAllZero(body.subarray(TDX_SEAMATTR_OFFSET, TDX_SEAMATTR_OFFSET + 8))) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "TDX policy violation: non-zero SEAMATTRIBUTES",
    );
  }
  // 3. TDATTRIBUTES: non-debug (bit 0), no reserved TUD bits (bits 1-7), non-migratable (bit 29).
  const tdAttrByte0 = body[TDX_TDATTR_OFFSET]!;
  const tdAttrByte3 = body[TDX_TDATTR_OFFSET + 3]!;
  if ((tdAttrByte0 & TDX_TDATTR_DEBUG) !== 0) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "TDX policy violation: TD is in debug mode",
    );
  }
  if ((tdAttrByte0 & TDX_TDATTR_TUD_RESERVED) !== 0) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "TDX policy violation: reserved TUD attribute bits set",
    );
  }
  if ((tdAttrByte3 & TDX_TDATTR_MIGRATABLE) !== 0) {
    throw new MalibuEHBPError(
      EHBPErrorCode.AttestationFailed,
      "TDX policy violation: TD is migratable",
    );
  }

  const reportData = body.slice(TDX_REPORT_DATA_OFFSET, TDX_REPORT_DATA_OFFSET + REPORT_DATA_SIZE);
  const measurements: TDXMeasurements = {
    mrtd: bytesToHex(body.subarray(TDX_MRTD_OFFSET, TDX_MRTD_OFFSET + MEASUREMENT_BYTES)),
    mrconfigid: bytesToHex(body.subarray(TDX_MRCONFIGID_OFFSET, TDX_MRCONFIGID_OFFSET + MEASUREMENT_BYTES)),
    mrowner: bytesToHex(body.subarray(TDX_MROWNER_OFFSET, TDX_MROWNER_OFFSET + MEASUREMENT_BYTES)),
    mrownerconfig: bytesToHex(body.subarray(TDX_MROWNERCFG_OFFSET, TDX_MROWNERCFG_OFFSET + MEASUREMENT_BYTES)),
    rtmr0: bytesToHex(body.subarray(TDX_RTMR0_OFFSET, TDX_RTMR0_OFFSET + MEASUREMENT_BYTES)),
    rtmr1: bytesToHex(body.subarray(TDX_RTMR0_OFFSET + 48, TDX_RTMR0_OFFSET + 96)),
    rtmr2: bytesToHex(body.subarray(TDX_RTMR0_OFFSET + 96, TDX_RTMR0_OFFSET + 144)),
    rtmr3: bytesToHex(body.subarray(TDX_RTMR0_OFFSET + 144, TDX_RTMR0_OFFSET + 192)),
  };

  return {
    version,
    reportData,
    measurements,
  };
}

const STRING_FIELDS = [
  "key_id",
  "ohttp_keys_sha256",
  "report_data_hex",
  "confinement_hash",
  "model_weight_root_hash",
  "binary_zdr_proof_sha256",
  "boundary",
  "quote",
  "event_log",
] as const;

const BOOL_FIELDS = ["ram_only_key", "attested"] as const;

function validateBundleObject(input: unknown): { bundle?: AttestationBundle; error?: string } {
  if (!input || typeof input !== "object" || Array.isArray(input)) {
    return { error: "attestation bundle must be a JSON object" };
  }
  const obj = input as Record<string, unknown>;
  for (const field of STRING_FIELDS) {
    const v = obj[field];
    if (v !== undefined && v !== null && typeof v !== "string") {
      return { error: `attestation bundle field "${field}" must be a string` };
    }
  }
  for (const field of BOOL_FIELDS) {
    const v = obj[field];
    if (v !== undefined && v !== null && typeof v !== "boolean") {
      return { error: `attestation bundle field "${field}" must be a boolean` };
    }
  }
  return { bundle: obj as AttestationBundle };
}

/**
 * Verifies cryptographic binding between fetched RFC 9458 ohttp-keys bytes and
 * a Malibu /v1/ehbp/attestation bundle + Intel TDX quote.
 */
export async function verifyAttestationBundle(
  ohttpKeysBytes: Uint8Array,
  bundleInput: unknown,
  policy: AttestationPolicy = {},
): Promise<AttestationVerificationResult> {
  const reasons: string[] = [];
  const { bundle, error: objErr } = validateBundleObject(bundleInput);
  if (objErr || !bundle) {
    return {
      valid: false,
      keyId: "",
      ohttpKeysSha256: "",
      reportDataHex: "",
      confinementHash: "",
      boundary: "",
      ramOnlyKey: false,
      attested: false,
      quoteVersion: null,
      measurements: null,
      reasons: [objErr ?? "invalid attestation bundle"],
    };
  }

  const requireRamOnlyKey = policy.requireRamOnlyKey ?? true;
  const keyId = typeof bundle.key_id === "string" ? bundle.key_id : "";
  const boundary = typeof bundle.boundary === "string" ? asciiLower(trimASCII(bundle.boundary)) : "";
  const ramOnlyKey = bundle.ram_only_key === true;
  const attested = bundle.attested === true;
  const confinementHash =
    typeof bundle.confinement_hash === "string" ? asciiLower(trimASCII(bundle.confinement_hash)) : "";

  let computedKeysHex = "";
  let reportDataHex = "";
  let quoteVersion: 4 | 5 | null = null;
  let measurements: TDXMeasurements | null = null;

  if (!ohttpKeysBytes || ohttpKeysBytes.length === 0) {
    reasons.push("ohttp-keys payload is empty");
  } else {
    const keySum = await sha256(ohttpKeysBytes);
    computedKeysHex = bytesToHex(keySum);

    const claimedKeys = typeof bundle.ohttp_keys_sha256 === "string"
      ? hexToBytes(bundle.ohttp_keys_sha256)
      : null;
    if (!claimedKeys || claimedKeys.length !== 32 || !constantTimeEqual(keySum, claimedKeys)) {
      reasons.push("bundle ohttp_keys_sha256 does not match SHA256(ohttp-keys)");
    }

    const rdBytes = typeof bundle.report_data_hex === "string"
      ? hexToBytes(bundle.report_data_hex)
      : null;
    if (!rdBytes || rdBytes.length !== REPORT_DATA_SIZE) {
      reasons.push("report_data_hex must be 128 hex characters (64 bytes)");
    } else {
      reportDataHex = bytesToHex(rdBytes);
      if (!constantTimeEqual(keySum, rdBytes.subarray(0, 32))) {
        reasons.push("report_data[0:32] does not match SHA256(ohttp-keys)");
      }

      const zero32 = new Uint8Array(32);
      if (confinementHash) {
        const confBytes = hexToBytes(confinementHash);
        if (!confBytes || confBytes.length !== 32) {
          reasons.push("confinement_hash must be 64 hex characters");
        } else if (!constantTimeEqual(confBytes, rdBytes.subarray(32, 64))) {
          reasons.push("report_data[32:64] does not match confinement_hash");
        }
      } else if (!constantTimeEqual(zero32, rdBytes.subarray(32, 64))) {
        reasons.push("report_data[32:64] is non-zero without confinement_hash");
      }

      if (policy.expectedConfinementHash) {
        const wantConf = hexToBytes(policy.expectedConfinementHash);
        if (!wantConf || wantConf.length !== 32 || !constantTimeEqual(wantConf, rdBytes.subarray(32, 64))) {
          reasons.push("report_data[32:64] does not match expectedConfinementHash");
        }
      }

      if (boundary !== "tee" && boundary !== "enclave") {
        reasons.push(`boundary "${boundary}" is not a hardware enclave ("tee" or "enclave")`);
      }

      if (!attested || typeof bundle.quote !== "string" || trimASCII(bundle.quote).length === 0) {
        reasons.push("TDX hardware attestation quote is missing or unattested");
      } else {
        const rawQuote = hexToBytes(bundle.quote);
        if (!rawQuote) {
          reasons.push("TDX quote is not valid hex");
        } else {
          try {
            const parsed = parseTDXQuote(rawQuote);
            quoteVersion = parsed.version;
            measurements = parsed.measurements;
            if (!constantTimeEqual(parsed.reportData, rdBytes)) {
              reasons.push("TDX quote embedded report_data does not match report_data_hex");
            }
          } catch (err) {
            reasons.push(err instanceof Error ? err.message : String(err));
          }
        }
      }
    }
  }

  if (requireRamOnlyKey && !ramOnlyKey) {
    reasons.push("enclave does not report ram_only_key=true");
  }

  // Check optional measurement pins (MRTD, RTMR0-3).
  const rtmrPins = policy.expectedRtmr ?? [];
  if (rtmrPins.length > 4) {
    reasons.push("expectedRtmr must contain at most 4 entries");
  }
  const pinChecks: Array<[string, keyof TDXMeasurements, string | undefined]> = [
    ["expectedMrtd", "mrtd", policy.expectedMrtd],
    ["expectedRtmr0", "rtmr0", policy.expectedRtmr0 ?? rtmrPins[0]],
    ["expectedRtmr1", "rtmr1", policy.expectedRtmr1 ?? rtmrPins[1]],
    ["expectedRtmr2", "rtmr2", policy.expectedRtmr2 ?? rtmrPins[2]],
    ["expectedRtmr3", "rtmr3", policy.expectedRtmr3 ?? rtmrPins[3]],
  ];

  for (const [pinName, field, expected] of pinChecks) {
    if (!expected) continue;
    const wantBytes = hexToBytes(expected);
    if (!wantBytes || wantBytes.length !== MEASUREMENT_BYTES) {
      reasons.push(`${pinName} must be ${MEASUREMENT_HEX_LENGTH} hex characters`);
      continue;
    }
    if (!measurements) {
      reasons.push(`${pinName} cannot be verified without a valid TDX quote`);
      continue;
    }
    const gotBytes = hexToBytes(measurements[field]);
    if (!gotBytes || !constantTimeEqual(wantBytes, gotBytes)) {
      reasons.push(`${field} does not match TDX quote measurement`);
    }
  }

  return {
    valid: reasons.length === 0,
    keyId,
    ohttpKeysSha256: computedKeysHex,
    reportDataHex,
    confinementHash,
    boundary,
    ramOnlyKey,
    attested,
    quoteVersion,
    measurements,
    reasons,
  };
}
