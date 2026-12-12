import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import {
  type AttestationPolicy,
  INTEL_SGX_ROOT_CA_SHA256,
  MALIBU_TEE_IMAGE_PINS,
  verifyAttestationBundle,
  verifyDCAPQuote,
} from "../src/attestation.js";
import { bytesToHex, hexToBytes, readUint32LE } from "../src/bytes.js";
import { EHBPErrorCode, MalibuEHBPError } from "../src/errors.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(__dirname, "../../../../..");
const vectorsPath = resolve(repoRoot, "sdk/test-vectors/ehbp-vectors.json");
const vectors = JSON.parse(readFileSync(vectorsPath, "utf8"));

const dcapDir = resolve(repoRoot, "verify/internal/tee/testdata/dcap");
const realV4Raw = hexToBytes(readFileSync(resolve(dcapDir, "tdx_v4_quote.dat.hex"), "utf8").replace(/\s+/g, ""))!;
const realV5Raw = hexToBytes(readFileSync(resolve(dcapDir, "tdx_v5_quote.dat.hex"), "utf8").replace(/\s+/g, ""))!;
// Trim v4 quote to exact signed + signature data length (matching vectors.json trim_to_signed)
const v4SigLen = readUint32LE(realV4Raw, 48 + 584);
const realV4Trimmed = realV4Raw.subarray(0, 48 + 584 + 4 + v4SigLen);
const VECTOR_NOW_MS = Date.parse("2026-12-10T00:00:00Z");

const ohttpKeys = hexToBytes(vectors.key_config.ohttp_keys_hex)!;

describe("Intel TDX DCAP attestation verification", () => {
  it("verifies real Intel-signed TDX v4 and v5 hardware quotes to pinned Intel SGX Root CA", async () => {
    const v4 = await verifyDCAPQuote(realV4Trimmed, VECTOR_NOW_MS);
    assert.equal(v4.version, 4);
    assert.equal(v4.rootSha256, INTEL_SGX_ROOT_CA_SHA256);
    assert.equal(v4.reportData.length, 64);
    assert.equal(v4.measurements.mrtd.length, 96);

    const v5 = await verifyDCAPQuote(realV5Raw, VECTOR_NOW_MS);
    assert.equal(v5.version, 5);
    assert.equal(v5.rootSha256, INTEL_SGX_ROOT_CA_SHA256);
  });

  it("rejects tampered signature in real Intel TDX v4 quote", async () => {
    const tampered = realV4Trimmed.slice();
    tampered[636]! ^= 0x01; // flip 1 bit in quote ECDSA-P256 signature
    await assert.rejects(
      () => verifyDCAPQuote(tampered, VECTOR_NOW_MS),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );
  });

  it("rejects forged/unsigned quote in verifyAttestationBundle (fail closed)", async () => {
    const res = await verifyAttestationBundle(ohttpKeys, vectors.tdx_attestation.bundle, {
      nowMs: VECTOR_NOW_MS,
    });
    assert.equal(res.valid, false);
    assert.equal(res.quoteSignatureVerified, false);
    assert.equal(res.measurements, null);
  });

  it("fails closed when real DCAP quote report_data does not bind to served ohttp_keys", async () => {
    const v4 = await verifyDCAPQuote(realV4Trimmed, VECTOR_NOW_MS);
    const bundle = {
      key_id: vectors.key_config.fingerprint,
      ohttp_keys_sha256: vectors.key_config.ohttp_keys_sha256,
      report_data_hex: bytesToHex(v4.reportData),
      boundary: "tee",
      ram_only_key: true,
      attested: true,
      quote: bytesToHex(realV4Trimmed),
    };
    const res = await verifyAttestationBundle(ohttpKeys, bundle, { nowMs: VECTOR_NOW_MS });
    assert.equal(res.valid, false);
    assert.equal(res.quoteSignatureVerified, false);
    assert.ok(res.reasons.some((r) => r.includes("report_data[0:32]")));
  });

  it("fails closed when requireMeasurementPins is true and only self-asserted confinement_hash is provided", async () => {
    const res = await verifyAttestationBundle(ohttpKeys, vectors.tdx_attestation.bundle, {
      expectedConfinementHash: vectors.tdx_attestation.bundle.confinement_hash,
      requireMeasurementPins: true,
      nowMs: VECTOR_NOW_MS,
    });
    assert.equal(res.valid, false);
    assert.equal(res.codeIdentityPinned, false);
    assert.ok(res.reasons.some((r) => r.includes("requireMeasurementPins")));
  });
});

describe("measurement pinning on a real gateway quote", () => {
  const live = vectors.live_gateway_attestation;
  const liveKeys = hexToBytes(live.ohttp_keys_hex)!;
  const nowMs = Date.parse(live.captured_at);
  const check = (policy: AttestationPolicy) => verifyAttestationBundle(liveKeys, live.bundle, { ...policy, nowMs });

  it("verifies hardware and key binding without pinning code identity by default", async () => {
    const res = await check({});
    assert.equal(res.valid, true);
    assert.equal(res.quoteSignatureVerified, true);
    assert.equal(res.codeIdentityPinned, false);
  });

  it("image pins match the live gateway but are not code identity", async () => {
    const res = await check(MALIBU_TEE_IMAGE_PINS);
    assert.equal(res.valid, true);
    assert.equal(res.codeIdentityPinned, false);
    const strict = await check({ ...MALIBU_TEE_IMAGE_PINS, requireMeasurementPins: true });
    assert.equal(strict.valid, false);
    assert.ok(strict.reasons.some((r) => r.includes("MRTD and RTMR0-3")), strict.reasons.join("; "));
  });

  it("all five registers pin code identity", async () => {
    const rtmr3 = (await check({})).measurements!.rtmr3;
    const res = await check({ ...MALIBU_TEE_IMAGE_PINS, expectedRtmr3: rtmr3, requireMeasurementPins: true });
    assert.deepEqual(res.reasons, []);
    assert.equal(res.valid, true);
    assert.equal(res.codeIdentityPinned, true);
  });

  it("mismatched or empty pins fail closed", async () => {
    const res = await check({ ...MALIBU_TEE_IMAGE_PINS, expectedRtmr1: "00".repeat(48) });
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.startsWith("rtmr1 does not match")), res.reasons.join("; "));
    for (const policy of [{ expectedMrtd: "" }, { expectedRtmr: ["", "", ""] }, { expectedConfinementHash: "" }]) {
      assert.equal((await check(policy)).valid, false, JSON.stringify(policy));
    }
  });
});
