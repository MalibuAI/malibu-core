import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import {
  type AttestationPolicy,
  type ImagePin,
  MALIBU_TEE_APP_IDENTITY,
  MALIBU_TEE_IMAGE_PINS,
  MALIBU_TEE_IMAGES,
  type TDXMeasurements,
  verifyAttestationBundle,
} from "../src/attestation.js";
import { bytesToHex, concatBytes, hexToBytes, sha384, uint32LE, utf8Bytes } from "../src/bytes.js";
import { parseKeyProviderPayload, verifyEventLog } from "../src/event-log.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
// Compiled tests run from dist/test/test/; shared files live under sdk/ and deploy/.
const repoRoot = resolve(__dirname, "../../../../..");
const reference = JSON.parse(readFileSync(resolve(repoRoot, "sdk/reference/malibu-tee-reference.json"), "utf8"));
const corpus = JSON.parse(readFileSync(resolve(repoRoot, "sdk/test-vectors/tee-app-identity-corpus.json"), "utf8"));
const kmsPin = readFileSync(resolve(repoRoot, "deploy/tee/kms-key-provider-id.txt"), "utf8").trim();

type Mutation = { op: string; event?: string; value?: string | number; to?: string; with?: string; imr?: number; index?: number };

function applyMutations(bundle: Record<string, unknown>, mutations: Mutation[]): Record<string, unknown> {
  const out: Record<string, unknown> = { ...bundle };
  for (const m of mutations) {
    if (m.op === "drop_event_log") {
      delete out.event_log;
      continue;
    }
    const entries = JSON.parse(out.event_log as string) as Array<Record<string, unknown>>;
    if (m.op === "set_digest") {
      const hits = entries.filter((e) => e.imr === m.imr);
      assert.ok(hits[m.index!], "corpus set_digest targets a missing entry");
      hits[m.index!]!.digest = m.value;
      out.event_log = JSON.stringify(entries);
      continue;
    }
    const find = (name: string) => entries.findIndex((e) => e.imr === 3 && e.event === name);
    const i = find(m.event!);
    assert.ok(i >= 0, `corpus mutation targets missing event ${m.event}`);
    if (m.op === "set_payload") entries[i]!.event_payload = m.value;
    else if (m.op === "rename") entries[i]!.event = m.to;
    else if (m.op === "set_event_type") entries[i]!.event_type = m.value;
    else if (m.op === "remove") entries.splice(i, 1);
    else if (m.op === "swap") {
      const j = find(m.with!);
      [entries[i], entries[j]] = [entries[j]!, entries[i]!];
    } else assert.fail(`unknown corpus op ${m.op}`);
    out.event_log = JSON.stringify(entries);
  }
  return out;
}

function corpusPolicy(p: Record<string, unknown>, nowMs: number): AttestationPolicy {
  const base: AttestationPolicy = p.preset === "malibu" ? { ...MALIBU_TEE_APP_IDENTITY } : {};
  const ref = (v: unknown, field: "app_id" | "key_provider_id") => (v === "@ref" ? reference.app[field] : (v as string));
  return {
    ...base,
    ...(p.expected_app_id !== undefined ? { expectedAppId: ref(p.expected_app_id, "app_id") } : {}),
    ...(p.expected_key_provider_id !== undefined
      ? { expectedKeyProviderId: ref(p.expected_key_provider_id, "key_provider_id") }
      : {}),
    ...(p.expected_mrtd !== undefined ? { expectedMrtd: p.expected_mrtd as string } : {}),
    ...(p.require_app_identity !== undefined ? { requireAppIdentity: p.require_app_identity as boolean } : {}),
    nowMs,
  };
}

describe("reference values", () => {
  it("SDK constants equal sdk/reference/malibu-tee-reference.json and the deploy KMS pin", () => {
    const expectedImages = reference.images.map((im: ImagePin) => ({
      mrtd: im.mrtd,
      rtmr0: im.rtmr0,
      rtmr1: im.rtmr1,
      rtmr2: im.rtmr2,
    }));
    assert.deepEqual(MALIBU_TEE_IMAGES, expectedImages);
    assert.deepEqual(MALIBU_TEE_IMAGE_PINS.expectedImages, expectedImages);
    assert.equal(MALIBU_TEE_IMAGE_PINS.expectedMrtd, undefined);
    assert.equal(MALIBU_TEE_IMAGE_PINS.expectedRtmr0, undefined);
    assert.equal(MALIBU_TEE_IMAGE_PINS.expectedRtmr1, undefined);
    assert.equal(MALIBU_TEE_IMAGE_PINS.expectedRtmr2, undefined);
    assert.deepEqual(MALIBU_TEE_APP_IDENTITY.expectedImages, expectedImages);
    assert.equal(MALIBU_TEE_APP_IDENTITY.expectedAppId, reference.app.app_id);
    assert.equal(MALIBU_TEE_APP_IDENTITY.expectedKeyProviderId, reference.app.key_provider_id);
    assert.equal(reference.app.key_provider_id, kmsPin);
    assert.equal(MALIBU_TEE_APP_IDENTITY.requireAppIdentity, true);
  });
});

describe("multi-image tuple pinning", () => {
  const keys = hexToBytes(corpus.ohttp_keys_hex)!;
  const img0: ImagePin = {
    mrtd: reference.images[0].mrtd,
    rtmr0: reference.images[0].rtmr0,
    rtmr1: reference.images[0].rtmr1,
    rtmr2: reference.images[0].rtmr2,
  };
  const alt: ImagePin = {
    mrtd: "11".repeat(48),
    rtmr0: "22".repeat(48),
    rtmr1: img0.rtmr1,
    rtmr2: img0.rtmr2,
  };

  it("accepts a matching tuple at any index", async () => {
    const res = await verifyAttestationBundle(keys, corpus.bundle, {
      ...MALIBU_TEE_APP_IDENTITY,
      expectedImages: [alt, img0],
      nowMs: corpus.now_ms,
    });
    assert.equal(res.valid, true, res.reasons.join("; "));
    assert.equal(res.appIdentityPinned, true);
  });

  it("rejects hybrid cross-image tuples, empty lists, and malformed entries", async () => {
    const hybridA: ImagePin = { ...img0, rtmr0: alt.rtmr0 };
    const hybridB: ImagePin = { ...img0, mrtd: alt.mrtd };
    for (const [label, images] of [
      ["hybrids", [hybridA, hybridB]],
      ["empty", []],
      ["malformed", [img0, { ...alt, rtmr2: "abcd" }]],
      ["non-array", { ...img0 } as unknown as ImagePin[]],
    ] as Array<[string, ImagePin[]]>) {
      const res = await verifyAttestationBundle(keys, corpus.bundle, {
        ...MALIBU_TEE_APP_IDENTITY,
        expectedImages: images,
        nowMs: corpus.now_ms,
      });
      assert.equal(res.valid, false, `${label} must fail closed`);
      assert.equal(res.appIdentityPinned, false, `${label} must not pin app identity`);
    }
  });

  it("enforces strict AND when single-register pins are combined with expectedImages", async () => {
    const res = await verifyAttestationBundle(keys, corpus.bundle, {
      ...MALIBU_TEE_APP_IDENTITY,
      expectedRtmr0: "33".repeat(48),
      nowMs: corpus.now_ms,
    });
    assert.equal(res.valid, false);
    assert.equal(res.appIdentityPinned, false);
    assert.equal(res.codeIdentityPinned, false);
    assert.ok(res.reasons.some((r) => r.startsWith("rtmr0 does not match")), res.reasons.join("; "));
  });
});

describe("shared app-identity corpus (real production bundle)", () => {
  const keys = hexToBytes(corpus.ohttp_keys_hex)!;
  for (const c of corpus.cases as Array<{ name: string; policy: Record<string, unknown>; mutations: Mutation[]; expect: { valid: boolean; app_identity_pinned: boolean } }>) {
    it(c.name, async () => {
      const bundle = applyMutations(corpus.bundle, c.mutations);
      const res = await verifyAttestationBundle(keys, bundle, corpusPolicy(c.policy, corpus.now_ms));
      assert.equal(res.valid, c.expect.valid, `valid; reasons: ${res.reasons.join("; ")}`);
      assert.equal(res.appIdentityPinned, c.expect.app_identity_pinned, "app_identity_pinned");
      if (c.name === "baseline") {
        assert.equal(res.appId, reference.app.app_id);
        assert.equal(res.keyProviderId, reference.app.key_provider_id);
        assert.equal(res.codeIdentityPinned, false, "app identity never claims exact code identity");
      }
    });
  }
});

async function digestFor(name: string, payloadHex: string, type = 134217729): Promise<Uint8Array> {
  return sha384(concatBytes(uint32LE(type), utf8Bytes(":"), utf8Bytes(name), utf8Bytes(":"), hexToBytes(payloadHex)!));
}

async function syntheticLog(events: Array<[string, string]>): Promise<{ json: string; m: TDXMeasurements }> {
  const zero = new Uint8Array(48);
  let r3: Uint8Array = zero;
  const entries: Array<Record<string, unknown>> = [];
  for (const [name, payload] of events) {
    const d = await digestFor(name, payload);
    r3 = await sha384(concatBytes(r3, d));
    entries.push({ imr: 3, event_type: 134217729, digest: bytesToHex(d), event: name, event_payload: payload });
  }
  const others: Uint8Array[] = [];
  for (let i = 0; i < 3; i++) {
    const d = await sha384(utf8Bytes(`boot-${i}`));
    entries.unshift({ imr: 2 - i, event_type: 1, digest: bytesToHex(d), event: "", event_payload: "" });
    others[2 - i] = await sha384(concatBytes(zero, d));
  }
  return {
    json: JSON.stringify(entries),
    m: {
      mrtd: "aa".repeat(48), mrconfigid: "00".repeat(48), mrowner: "00".repeat(48), mrownerconfig: "00".repeat(48),
      rtmr0: bytesToHex(others[0]!), rtmr1: bytesToHex(others[1]!), rtmr2: bytesToHex(others[2]!), rtmr3: bytesToHex(r3),
    },
  };
}

const KP = bytesToHex(utf8Bytes(JSON.stringify({ name: "kms", id: "abcd" })));
const COMPOSE = "11".repeat(32);
const APP = "22".repeat(20);

describe("app-id / key-provider exactly-once rule", () => {
  it("accepts exactly one of each", async () => {
    const { json, m } = await syntheticLog([["app-id", APP], ["compose-hash", COMPOSE], ["key-provider", KP]]);
    const ev = await verifyEventLog(json, m);
    assert.equal(ev.appIdentityEventsVerified, true);
    assert.equal(ev.appId, APP);
    assert.equal(ev.keyProviderId, "abcd");
  });

  it("rejects a second app-id appended after boot even with a valid digest", async () => {
    const { json, m } = await syntheticLog([["app-id", APP], ["compose-hash", COMPOSE], ["key-provider", KP], ["app-id", "33".repeat(20)]]);
    const ev = await verifyEventLog(json, m);
    assert.equal(ev.verified, true, "replay itself is fine");
    assert.equal(ev.appIdentityEventsVerified, false);
    assert.equal(ev.appId, "");
  });

  it("rejects a second key-provider", async () => {
    const other = bytesToHex(utf8Bytes(JSON.stringify({ name: "kms", id: "ef01" })));
    const { json, m } = await syntheticLog([["app-id", APP], ["compose-hash", COMPOSE], ["key-provider", KP], ["key-provider", other]]);
    const ev = await verifyEventLog(json, m);
    assert.equal(ev.appIdentityEventsVerified, false);
    assert.equal(ev.keyProviderId, "");
  });

  it("rejects a missing key-provider", async () => {
    const { json, m } = await syntheticLog([["app-id", APP], ["compose-hash", COMPOSE]]);
    const ev = await verifyEventLog(json, m);
    assert.equal(ev.verified, true);
    assert.equal(ev.appIdentityEventsVerified, false);
  });
});

describe("relabelling defence (rule 4)", () => {
  it("rejects a renamed OS app-id plus a forged appended one", async () => {
    // What an attacker on the reference image could serve: genuine events renamed,
    // forged identity events appended after boot. Digests of the renamed entries no
    // longer match their names, so the whole replay fails.
    const { json, m } = await syntheticLog([
      ["app-id", APP], ["compose-hash", COMPOSE], ["key-provider", KP],
      ["app-id", "33".repeat(20)], ["key-provider", bytesToHex(utf8Bytes(JSON.stringify({ name: "kms", id: "ef01" })))],
    ]);
    const entries = JSON.parse(json) as Array<Record<string, unknown>>;
    const firstApp = entries.findIndex((e) => e.event === "app-id");
    const firstKp = entries.findIndex((e) => e.event === "key-provider");
    entries[firstApp]!.event = "renamed-app-id";
    entries[firstKp]!.event = "renamed-key-provider";
    const ev = await verifyEventLog(JSON.stringify(entries), m);
    assert.equal(ev.verified, false);
    assert.equal(ev.appIdentityEventsVerified, false);
    assert.equal(ev.appId, "");
    assert.ok(ev.reasons.some((r) => r.includes("RTMR3 digest does not match")));
  });

  it("rejects an RTMR3 entry with another event_type", async () => {
    const { json, m } = await syntheticLog([["app-id", APP], ["compose-hash", COMPOSE], ["key-provider", KP]]);
    const entries = JSON.parse(json) as Array<Record<string, unknown>>;
    entries[entries.length - 1]!.event_type = 1;
    const ev = await verifyEventLog(JSON.stringify(entries), m);
    assert.equal(ev.verified, false);
  });
});

describe("parseKeyProviderPayload", () => {
  it("reads only {name: kms, id: lowercase hex}", () => {
    const enc = (v: unknown) => bytesToHex(utf8Bytes(JSON.stringify(v)));
    assert.equal(parseKeyProviderPayload(enc({ name: "kms", id: "00ff" })), "00ff");
    assert.equal(parseKeyProviderPayload(enc({ name: "local", id: "00ff" })), "");
    assert.equal(parseKeyProviderPayload(enc({ name: "kms", id: "00FF" })), "");
    assert.equal(parseKeyProviderPayload(enc({ name: "kms", id: "0" })), "");
    assert.equal(parseKeyProviderPayload(enc(["kms", "00ff"])), "");
    assert.equal(parseKeyProviderPayload("zz"), "");
    assert.equal(parseKeyProviderPayload("ff"), "");
  });
});
