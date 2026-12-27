import {
  asciiLower,
  bytesToHex,
  constantTimeEqual,
  hexToBytes,
  sha256,
  trimASCII,
  utf8Bytes,
} from "./bytes.js";
import {
  INTEL_SGX_ROOT_CA_SHA256,
  MAX_QUOTE_BYTES,
  MEASUREMENT_BYTES,
  MEASUREMENT_HEX_LENGTH,
  REPORT_DATA_SIZE,
  type TDXMeasurements,
  type VerifiedDCAPQuote,
  verifyDCAPQuote,
} from "./dcap.js";
import { verifyEventLog } from "./event-log.js";

export {
  INTEL_SGX_ROOT_CA_SHA256,
  MAX_QUOTE_BYTES,
  MEASUREMENT_BYTES,
  MEASUREMENT_HEX_LENGTH,
  REPORT_DATA_SIZE,
  type TDXMeasurements,
  type VerifiedDCAPQuote,
  verifyDCAPQuote,
};

export const MAX_ATTESTATION_BYTES = 512 * 1024;
export const TCB_STATUS_NOT_EVALUATED = "not_evaluated" as const;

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

/** Complete 4-register Intel TDX firmware/OS image tuple (MRTD, RTMR0-2). */
export interface ImagePin {
  readonly mrtd: string;
  readonly rtmr0: string;
  readonly rtmr1: string;
  readonly rtmr2: string;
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
  /**
   * Optional list of accepted complete 4-register image tuples (MRTD, RTMR0-2).
   * An empty array or any malformed entry fails closed. A quote satisfies
   * expectedImages only when a single entry matches all four registers
   * simultaneously. When combined with single-register pins (expectedMrtd,
   * expectedRtmr0-2), both must pass (strict AND).
   */
  expectedImages?: readonly ImagePin[];
  /**
   * When true, fail closed unless MRTD and RTMR0-3 are all pinned and match
   * (full code identity). expectedConfinementHash never satisfies it: it is
   * checked against report_data[32:64], which the guest supplies.
   */
  requireMeasurementPins?: boolean;
  /**
   * Expected 40-hex dstack app-id, read from the replayed RTMR3 event log
   * (sdk/reference/APP-IDENTITY.md). Pinned together with expectedKeyProviderId
   * and the image registers (expectedMrtd, expectedRtmr0-2) it gives
   * `appIdentityPinned`, which survives Malibu releases.
   */
  expectedAppId?: string;
  /** Expected KMS key-provider id (lowercase hex) from the RTMR3 key-provider event. */
  expectedKeyProviderId?: string;
  /** When true, fail closed unless `appIdentityPinned` (use MALIBU_TEE_APP_IDENTITY). */
  requireAppIdentity?: boolean;
  /** Optional verification timestamp in ms (defaults to Date.now()). */
  nowMs?: number;
}

/**
 * All reference dstack OS image tuples from sdk/reference/malibu-tee-reference.json
 * (tdx.small, tdx.medium). Ordered with the primary image first.
 */
export const MALIBU_TEE_IMAGES: readonly Readonly<ImagePin>[] = Object.freeze([
  Object.freeze({
    mrtd: "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
    rtmr0: "68102e7b524af310f7b7d426ce75481e36c40f5d513a9009c046e9d37e31551f0134d954b496a3357fd61d03f07ffe96",
    rtmr1: "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
    rtmr2: "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
  }),
  Object.freeze({
    mrtd: "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
    rtmr0: "027b610ab0555482f8a3868524093bdf3cdbe2539f81dfeeb886864654cb2fe3422f7fc36d4bab6fa46683aad11d1ba7",
    rtmr1: "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
    rtmr2: "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
  }),
]);

/**
 * Malibu's published MRTD and RTMR0-2 tuples for the production gateway
 * (sdk/reference/malibu-tee-reference.json). They measure the TDX firmware and
 * the dstack OS image (kernel, boot configuration), which other CVMs on the
 * same image share, so they do NOT pin Malibu's application: that is RTMR3,
 * which changes with every release. Opt-in only: pass them as a policy to
 * reject TDX machines on any other image, and add an RTMR3 pin for full code
 * identity. Single-register fields are left unset so any explicit caller
 * override is combined with expectedImages via strict AND.
 */
export const MALIBU_TEE_IMAGE_PINS: Readonly<AttestationPolicy> = Object.freeze({
  expectedImages: MALIBU_TEE_IMAGES,
});

/**
 * Malibu's app identity for the production gateway: the image registers plus
 * the app-id and KMS key-provider id from the replayed RTMR3 event log, with
 * requireAppIdentity. Unlike an RTMR3 pin it stays valid across Malibu
 * releases; a dstack OS image upgrade still changes the image registers.
 * Values: sdk/reference/malibu-tee-reference.json. Opt-in.
 */
export const MALIBU_TEE_APP_IDENTITY: Readonly<AttestationPolicy> = Object.freeze({
  ...MALIBU_TEE_IMAGE_PINS,
  expectedAppId: "703a48245c795bc4648772e2252fa3de31167a06",
  expectedKeyProviderId:
    "3059301306072a8648ce3d020106082a8648ce3d03010703420004e8e325a477b0bf22800dc927a46c68638938d283fe73d1f9028eeac7028193f3470122193875f598b7addc503e534712ab437b4120776bbac32ddf8897f844ee",
  requireAppIdentity: true,
});

export interface AttestationVerificationResult {
  readonly valid: boolean;
  readonly quoteSignatureVerified: boolean;
  readonly nonDebugPolicyVerified: boolean;
  readonly codeIdentityPinned: boolean;
  /**
   * True when the image registers, app-id and key-provider id were all pinned
   * and matched the DCAP-verified quote and its replayed event log.
   */
  readonly appIdentityPinned: boolean;
  /** App-id from the replayed event log ("" unless app identity was requested and verified). */
  readonly appId: string;
  /** KMS key-provider id from the replayed event log ("" unless requested and verified). */
  readonly keyProviderId: string;
  readonly keyId: string;
  readonly ohttpKeysSha256: string;
  readonly reportDataHex: string;
  readonly confinementHash: string;
  /** Informational metadata reported by the endpoint (not covered by the TDX quote). */
  readonly boundary: string;
  /** Informational metadata reported by the endpoint (not covered by the TDX quote). */
  readonly ramOnlyKey: boolean;
  readonly attested: boolean;
  readonly quoteVersion: 4 | 5 | null;
  readonly pckRootSha256: string;
  /** Intel PCS TCB level and PCK CRL collateral are not evaluated offline. */
  readonly tcbStatus: typeof TCB_STATUS_NOT_EVALUATED | "";
  readonly measurements: TDXMeasurements | null;
  readonly reasons: readonly string[];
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
 * Verifies full Intel DCAP ECDSA-P256 quote signature + PCK chain to the pinned
 * Intel SGX Root CA and constant-time report_data binding to SHA256(ohttp-keys).
 *
 * Trust model:
 * - By default, verifies genuine Intel TDX hardware (pinned Intel SGX Root CA)
 *   and key binding (SHA256(ohttp-keys) in report_data[0:32]).
 * - For enclave code identity pinning, pass expectedMrtd / expectedRtmr0-3
 *   and optionally set requireMeasurementPins: true.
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
      quoteSignatureVerified: false,
      nonDebugPolicyVerified: false,
      codeIdentityPinned: false,
      appIdentityPinned: false,
      appId: "",
      keyProviderId: "",
      keyId: "",
      ohttpKeysSha256: "",
      reportDataHex: "",
      confinementHash: "",
      boundary: "",
      ramOnlyKey: false,
      attested: false,
      quoteVersion: null,
      pckRootSha256: "",
      tcbStatus: "",
      measurements: null,
      reasons: [objErr ?? "invalid attestation bundle"],
    };
  }

  const keyId = typeof bundle.key_id === "string" ? bundle.key_id : "";
  const boundary = typeof bundle.boundary === "string" ? asciiLower(trimASCII(bundle.boundary)) : "";
  const ramOnlyKey = bundle.ram_only_key === true;
  const attested = bundle.attested === true;
  const confinementHash =
    typeof bundle.confinement_hash === "string" ? asciiLower(trimASCII(bundle.confinement_hash)) : "";

  let computedKeysHex = "";
  let reportDataHex = "";
  let quoteVersion: 4 | 5 | null = null;
  let quoteSignatureVerified = false;
  let nonDebugPolicyVerified = false;
  let pckRootSha256 = "";
  let measurements: TDXMeasurements | null = null;
  const matchedAllPins = new Set<string>();
  const matchedImageFields = new Set<string>();
  const failedImageFields = new Set<string>();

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

      if (policy.expectedConfinementHash !== undefined) {
        const wantConf = hexToBytes(policy.expectedConfinementHash);
        if (!wantConf || wantConf.length !== 32 || !constantTimeEqual(wantConf, rdBytes.subarray(32, 64))) {
          reasons.push("report_data[32:64] does not match expectedConfinementHash");
        }
      }

      if (!attested || typeof bundle.quote !== "string" || trimASCII(bundle.quote).length === 0) {
        reasons.push("TDX hardware attestation quote is missing or unattested");
      } else {
        const rawQuote = hexToBytes(bundle.quote);
        if (!rawQuote) {
          reasons.push("TDX quote is not valid hex");
        } else {
          try {
            const dcap = await verifyDCAPQuote(rawQuote, policy.nowMs ?? Date.now());
            quoteVersion = dcap.version;
            if (!constantTimeEqual(dcap.reportData, rdBytes)) {
              reasons.push("TDX quote embedded report_data does not match report_data_hex");
            } else if (reasons.length === 0) {
              quoteSignatureVerified = true;
              nonDebugPolicyVerified = dcap.nonDebugPolicyVerified;
              pckRootSha256 = dcap.rootSha256;
              measurements = dcap.measurements;
            }
          } catch (err) {
            reasons.push(err instanceof Error ? err.message : String(err));
          }
        }
      }
    }
  }

  // Check optional hardware measurement pins (MRTD, RTMR0-3).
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
    if (expected === undefined) continue; // an empty string is a malformed pin, not "unset"
    const wantBytes = hexToBytes(expected);
    if (!wantBytes || wantBytes.length !== MEASUREMENT_BYTES) {
      if (field !== "rtmr3") failedImageFields.add(field);
      reasons.push(`${pinName} must be ${MEASUREMENT_HEX_LENGTH} hex characters`);
      continue;
    }
    if (!quoteSignatureVerified || !measurements) {
      if (field !== "rtmr3") failedImageFields.add(field);
      reasons.push(`${pinName} requires a DCAP-verified TDX quote bound to the served key`);
      continue;
    }
    const gotBytes = hexToBytes(measurements[field]);
    if (!gotBytes || gotBytes.length !== MEASUREMENT_BYTES || !constantTimeEqual(wantBytes, gotBytes)) {
      if (field !== "rtmr3") failedImageFields.add(field);
      reasons.push(`${field} does not match DCAP-verified TDX quote measurement`);
    } else {
      matchedAllPins.add(field);
      if (field !== "rtmr3") matchedImageFields.add(field);
    }
  }

  // Optional full 4-register image tuple list (MRTD, RTMR0-2). Any empty array
  // or malformed entry fails closed; explicit single-register failures are
  // never overridden.
  if (policy.expectedImages !== undefined) {
    let expectedImagesOk = false;
    if (!Array.isArray(policy.expectedImages) || policy.expectedImages.length === 0) {
      reasons.push("expectedImages must be a non-empty array of image tuples");
    } else {
      const imageFields = ["mrtd", "rtmr0", "rtmr1", "rtmr2"] as const;
      const decoded: Array<Record<(typeof imageFields)[number], Uint8Array>> = [];
      let allValid = true;
      for (let i = 0; i < policy.expectedImages.length; i++) {
        const entry = policy.expectedImages[i];
        if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
          reasons.push(`expectedImages[${i}] must be an object with mrtd, rtmr0, rtmr1 and rtmr2`);
          allValid = false;
          continue;
        }
        const tuple = {} as Record<(typeof imageFields)[number], Uint8Array>;
        let entryValid = true;
        for (const f of imageFields) {
          const raw = Object.prototype.hasOwnProperty.call(entry, f)
            ? (entry as unknown as Record<string, unknown>)[f]
            : undefined;
          const b = typeof raw === "string" ? hexToBytes(raw) : null;
          if (!b || b.length !== MEASUREMENT_BYTES) {
            reasons.push(`expectedImages[${i}].${f} must be ${MEASUREMENT_HEX_LENGTH} hex characters`);
            entryValid = false;
            allValid = false;
            continue;
          }
          tuple[f] = b;
        }
        if (entryValid) decoded.push(tuple);
      }
      if (allValid) {
        if (!quoteSignatureVerified || !measurements) {
          reasons.push("expectedImages requires a DCAP-verified TDX quote bound to the served key");
        } else {
          const gotMrtd = hexToBytes(measurements.mrtd);
          const gotRtmr0 = hexToBytes(measurements.rtmr0);
          const gotRtmr1 = hexToBytes(measurements.rtmr1);
          const gotRtmr2 = hexToBytes(measurements.rtmr2);
          const gotValid =
            gotMrtd !== null && gotMrtd.length === MEASUREMENT_BYTES &&
            gotRtmr0 !== null && gotRtmr0.length === MEASUREMENT_BYTES &&
            gotRtmr1 !== null && gotRtmr1.length === MEASUREMENT_BYTES &&
            gotRtmr2 !== null && gotRtmr2.length === MEASUREMENT_BYTES;
          if (!gotValid) {
            reasons.push("quote image measurements (MRTD, RTMR0-2) do not match any entry in expectedImages");
          } else {
            let matched = 0;
            for (const d of decoded) {
              const eq =
                (constantTimeEqual(d.mrtd, gotMrtd) ? 1 : 0) &
                (constantTimeEqual(d.rtmr0, gotRtmr0) ? 1 : 0) &
                (constantTimeEqual(d.rtmr1, gotRtmr1) ? 1 : 0) &
                (constantTimeEqual(d.rtmr2, gotRtmr2) ? 1 : 0);
              matched |= eq;
            }
            if (matched === 1) {
              expectedImagesOk = true;
              for (const f of imageFields) {
                if (!failedImageFields.has(f)) {
                  matchedAllPins.add(f);
                  matchedImageFields.add(f);
                }
              }
            } else {
              reasons.push("quote image measurements (MRTD, RTMR0-2) do not match any entry in expectedImages");
            }
          }
        }
      }
    }
    if (!expectedImagesOk) {
      for (const f of ["mrtd", "rtmr0", "rtmr1", "rtmr2"] as const) {
        matchedAllPins.delete(f);
        matchedImageFields.delete(f);
      }
    }
  }

  // Code identity needs every register: MRTD and RTMR0-2 measure the shared CVM image,
  // RTMR3 the application (same rule as the Go verifier).
  const codeIdentityPinned = quoteSignatureVerified && matchedAllPins.size === pinChecks.length;
  if (policy.requireMeasurementPins && !codeIdentityPinned) {
    reasons.push("requireMeasurementPins is enabled but MRTD and RTMR0-3 are not all pinned and matched");
  }

  // App identity (sdk/reference/APP-IDENTITY.md): image registers + replayed
  // RTMR3 app-id and key-provider events.
  let appIdentityPinned = false;
  let appId = "";
  let keyProviderId = "";
  const appRequested =
    policy.expectedAppId !== undefined || policy.expectedKeyProviderId !== undefined || policy.requireAppIdentity === true;
  if (appRequested) {
    const wantAppId = policy.expectedAppId;
    const wantKeyProvider = policy.expectedKeyProviderId;
    const appIdOk = wantAppId === undefined || /^[0-9a-f]{40}$/.test(wantAppId);
    const keyProviderOk = wantKeyProvider === undefined || /^(?:[0-9a-f]{2})+$/.test(wantKeyProvider);
    if (!appIdOk) reasons.push("expectedAppId must be 40 lowercase hex characters");
    if (!keyProviderOk) reasons.push("expectedKeyProviderId must be lowercase hex");
    if (!quoteSignatureVerified || !measurements) {
      reasons.push("app identity requires a DCAP-verified TDX quote bound to the served key");
    } else if (appIdOk && keyProviderOk) {
      const ev = await verifyEventLog(bundle.event_log, measurements);
      appId = ev.appId;
      keyProviderId = ev.keyProviderId;
      if (!ev.appIdentityEventsVerified) {
        reasons.push(...ev.appIdentityReasons);
      } else {
        if (wantAppId !== undefined && !constantTimeEqual(utf8Bytes(wantAppId), utf8Bytes(ev.appId))) {
          reasons.push("event_log app-id does not match expectedAppId");
        }
        if (wantKeyProvider !== undefined && !constantTimeEqual(utf8Bytes(wantKeyProvider), utf8Bytes(ev.keyProviderId))) {
          reasons.push("event_log key-provider id does not match expectedKeyProviderId");
        }
      }
      const imagePinned = ["mrtd", "rtmr0", "rtmr1", "rtmr2"].every((f) => matchedImageFields.has(f));
      appIdentityPinned =
        imagePinned &&
        ev.appIdentityEventsVerified &&
        wantAppId !== undefined &&
        wantKeyProvider !== undefined &&
        wantAppId === ev.appId &&
        wantKeyProvider === ev.keyProviderId;
    }
    if (policy.requireAppIdentity && !appIdentityPinned) {
      reasons.push(
        "requireAppIdentity is enabled but MRTD, RTMR0-2, app-id and key-provider id are not all pinned and matched",
      );
    }
  }

  return {
    valid: reasons.length === 0 && quoteSignatureVerified,
    quoteSignatureVerified,
    nonDebugPolicyVerified,
    codeIdentityPinned,
    appIdentityPinned,
    appId,
    keyProviderId,
    keyId,
    ohttpKeysSha256: computedKeysHex,
    reportDataHex,
    confinementHash,
    boundary,
    ramOnlyKey,
    attested,
    quoteVersion,
    pckRootSha256,
    tcbStatus: quoteSignatureVerified ? TCB_STATUS_NOT_EVALUATED : "",
    measurements,
    reasons,
  };
}
