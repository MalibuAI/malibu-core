import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { verifyAttestationBundle } from "../src/attestation.js";
import { bytesToHex, hexToBytes } from "../src/bytes.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const vectorsPath = resolve(__dirname, "../../../../test-vectors/ehbp-vectors.json");
const vectors = JSON.parse(readFileSync(vectorsPath, "utf8"));

const ohttpKeys = hexToBytes(vectors.key_config.ohttp_keys_hex)!;

describe("Intel TDX attestation verification", () => {
  it("verifies valid TDX quote + report_data binding + pinned measurements", async () => {
    const res = await verifyAttestationBundle(ohttpKeys, vectors.tdx_attestation.bundle, {
      expectedConfinementHash: vectors.tdx_attestation.bundle.confinement_hash,
      expectedMrtd: vectors.tdx_attestation.mrtd,
      expectedRtmr0: vectors.tdx_attestation.rtmr0,
      expectedRtmr1: vectors.tdx_attestation.rtmr1,
      expectedRtmr2: vectors.tdx_attestation.rtmr2,
      expectedRtmr3: vectors.tdx_attestation.rtmr3,
    });
    assert.equal(res.valid, true, `unexpected failure: ${res.reasons.join("; ")}`);
    assert.equal(res.quoteVersion, 4);
    assert.equal(res.measurements?.mrtd, vectors.tdx_attestation.mrtd);
  });

  it("fails closed when ohttp_keys bytes do not match attested hash", async () => {
    const wrongKeys = ohttpKeys.slice();
    wrongKeys[10]! ^= 0xff;
    const res = await verifyAttestationBundle(wrongKeys, vectors.tdx_attestation.bundle);
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("ohttp_keys_sha256")));
  });

  it("fails closed when quote report_data does not match bundle report_data_hex", async () => {
    const quoteBytes = hexToBytes(vectors.tdx_attestation.quote_hex)!;
    quoteBytes[48 + 520]! ^= 0x01; // flip 1 bit in report_data inside quote
    const tamperedBundle = {
      ...vectors.tdx_attestation.bundle,
      quote: bytesToHex(quoteBytes),
    };
    const res = await verifyAttestationBundle(ohttpKeys, tamperedBundle);
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("embedded report_data")));
  });

  it("fails closed on debug TD (TDATTRIBUTES.DEBUG = 1)", async () => {
    const quoteBytes = hexToBytes(vectors.tdx_attestation.quote_hex)!;
    quoteBytes[48 + 120]! |= 0x01;
    const tamperedBundle = {
      ...vectors.tdx_attestation.bundle,
      quote: bytesToHex(quoteBytes),
    };
    const res = await verifyAttestationBundle(ohttpKeys, tamperedBundle);
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("debug mode")));
  });

  it("fails closed on migratable TD (TDATTRIBUTES.MIGRATABLE = 1)", async () => {
    const quoteBytes = hexToBytes(vectors.tdx_attestation.quote_hex)!;
    quoteBytes[48 + 123]! |= 0x20;
    const tamperedBundle = {
      ...vectors.tdx_attestation.bundle,
      quote: bytesToHex(quoteBytes),
    };
    const res = await verifyAttestationBundle(ohttpKeys, tamperedBundle);
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("migratable")));
  });

  it("fails closed on MRTD pin mismatch", async () => {
    const res = await verifyAttestationBundle(ohttpKeys, vectors.tdx_attestation.bundle, {
      expectedMrtd: "ff".repeat(48),
    });
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("mrtd")));
  });

  it("fails closed when ram_only_key is false", async () => {
    const res = await verifyAttestationBundle(ohttpKeys, {
      ...vectors.tdx_attestation.bundle,
      ram_only_key: false,
    });
    assert.equal(res.valid, false);
    assert.ok(res.reasons.some((r) => r.includes("ram_only_key")));
  });
});
