import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { type TDXMeasurements } from "../src/attestation.js";
import { bytesToHex, concatBytes, hexToBytes, sha384, uint32LE, utf8Bytes } from "../src/bytes.js";
import { runMalibuCli } from "../src/cli.js";
import { ATTESTATION_PATH, KEYS_MEDIA_TYPE, KEYS_PATH } from "../src/ehbp.js";
import {
  type MalibuProofReport,
  renderProofCard,
  verifyEventLog,
  verifyMalibuProof,
} from "../src/proof.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
// Compiled tests run from dist/test/test/proof.test.js; fixtures live at sdk/js/test/fixtures/
const fixturePath = resolve(__dirname, "../../../test/fixtures/live-proof-fixture.json");
const liveFixture = JSON.parse(readFileSync(fixturePath, "utf8")) as {
  captured_at: string;
  ohttp_keys_hex: string;
  bundle: Record<string, unknown>;
};

const liveKeysBytes = hexToBytes(liveFixture.ohttp_keys_hex)!;
const FIXTURE_NOW_MS = Date.parse(liveFixture.captured_at);

function makeMockFetch(options: {
  keysBytes?: Uint8Array;
  keysStatus?: number;
  keysContentType?: string;
  bundle?: Record<string, unknown>;
  attStatus?: number;
  balanceResponse?: Response | (() => Promise<Response>);
  activityResponse?: Response | (() => Promise<Response>);
  receiptResponse?: Response | (() => Promise<Response>);
  onRequest?: (url: string, init?: RequestInit) => void;
} = {}): typeof globalThis.fetch {
  const keysBytes = options.keysBytes ?? liveKeysBytes;
  const keysStatus = options.keysStatus ?? 200;
  const keysContentType = options.keysContentType ?? KEYS_MEDIA_TYPE;
  const bundle = options.bundle ?? liveFixture.bundle;
  const attStatus = options.attStatus ?? 200;

  return (async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    options.onRequest?.(url, init);
    const parsed = new URL(url);

    if (parsed.pathname === KEYS_PATH) {
      return new Response(new Uint8Array(keysBytes), {
        status: keysStatus,
        headers: { "content-type": keysContentType },
      });
    }
    if (parsed.pathname === ATTESTATION_PATH) {
      return new Response(JSON.stringify(bundle), {
        status: attStatus,
        headers: { "content-type": "application/json" },
      });
    }
    if (parsed.pathname === "/v1/balance") {
      if (typeof options.balanceResponse === "function") return options.balanceResponse();
      if (options.balanceResponse) return options.balanceResponse;
      return new Response(JSON.stringify({ paid: "25.00", available: "18.42", credit_balance: "18.42" }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }
    if (parsed.pathname === "/v1/activity") {
      if (typeof options.activityResponse === "function") return options.activityResponse();
      if (options.activityResponse) return options.activityResponse;
      return new Response(
        JSON.stringify({
          window_start: "2026-12-12T00:00:00Z",
          data: [
            {
              request_id: "req_019b1234567890abcdef",
              created_at: "2026-12-13T02:50:00Z",
              kind: "text",
              model: "deepseek-v4.1-flash-uncensored-tee",
              ttft_ms: 210,
              total_latency_ms: 940,
              decode_tok_per_s: 112.4,
              prompt_tokens: 1024,
              cached_prompt_tokens: 800,
              completion_tokens: 180,
              cost_usd_micros: 1250,
              cache_savings_usd_micros: 420,
              status: "ok",
              http_status: 200,
            },
          ],
        }),
        {
          status: 200,
          headers: { "content-type": "application/json" },
        },
      );
    }
    if (parsed.pathname.startsWith("/v1/receipts/") && options.receiptResponse) {
      return typeof options.receiptResponse === "function" ? options.receiptResponse() : options.receiptResponse;
    }
    return new Response("not found", { status: 404 });
  }) as typeof globalThis.fetch;
}

async function buildSyntheticEventLog(composePayloadHex: string): Promise<{
  eventLogJson: string;
  measurements: TDXMeasurements;
}> {
  const zero48 = new Uint8Array(48);
  const d0 = await sha384(utf8Bytes("boot-rtmr0"));
  const d1 = await sha384(utf8Bytes("boot-rtmr1"));
  const d2 = await sha384(utf8Bytes("boot-rtmr2"));

  const composeEventType = 134217729;
  const composeDigest = await sha384(
    concatBytes(
      uint32LE(composeEventType),
      new Uint8Array([0x3a]),
      utf8Bytes("compose-hash"),
      new Uint8Array([0x3a]),
      hexToBytes(composePayloadHex)!,
    ),
  );
  const appIdPayload = "703a48245c795bc4648772e2252fa3de31167a06";
  const appIdDigest = await sha384(
    concatBytes(
      uint32LE(composeEventType),
      new Uint8Array([0x3a]),
      utf8Bytes("app-id"),
      new Uint8Array([0x3a]),
      hexToBytes(appIdPayload)!,
    ),
  );

  const rtmr0 = await sha384(concatBytes(zero48, d0));
  const rtmr1 = await sha384(concatBytes(zero48, d1));
  const rtmr2 = await sha384(concatBytes(zero48, d2));
  const rtmr3Step1 = await sha384(concatBytes(zero48, appIdDigest));
  const rtmr3 = await sha384(concatBytes(rtmr3Step1, composeDigest));

  const entries = [
    { imr: 0, event_type: 1, digest: bytesToHex(d0), event: "", event_payload: "" },
    { imr: 1, event_type: 1, digest: bytesToHex(d1), event: "", event_payload: "" },
    { imr: 2, event_type: 1, digest: bytesToHex(d2), event: "", event_payload: "" },
    { imr: 3, event_type: composeEventType, digest: bytesToHex(appIdDigest), event: "app-id", event_payload: appIdPayload },
    {
      imr: 3,
      event_type: composeEventType,
      digest: bytesToHex(composeDigest),
      event: "compose-hash",
      event_payload: composePayloadHex,
    },
  ];

  return {
    eventLogJson: JSON.stringify(entries),
    measurements: {
      mrtd: "aa".repeat(48),
      mrconfigid: "bb".repeat(48),
      mrowner: "00".repeat(48),
      mrownerconfig: "00".repeat(48),
      rtmr0: bytesToHex(rtmr0),
      rtmr1: bytesToHex(rtmr1),
      rtmr2: bytesToHex(rtmr2),
      rtmr3: bytesToHex(rtmr3),
    },
  };
}

describe("verifyEventLog", () => {
  it("replays RTMR0-3 via SHA-384 and verifies dstack v3 compose-hash digest", async () => {
    const composeHex = "d853489e34dfb1a9a87d534c8c85bf020d85155f612832624956c80aab79ad11";
    const { eventLogJson, measurements } = await buildSyntheticEventLog(composeHex);
    const res = await verifyEventLog(eventLogJson, measurements);

    assert.equal(res.verified, true);
    assert.deepEqual(res.rtmrMatched, [true, true, true, true]);
    assert.equal(res.composeHash, composeHex);
    assert.equal(res.composeHashDigestVerified, true);
    assert.equal(res.appId, "703a48245c795bc4648772e2252fa3de31167a06");
    assert.deepEqual(res.reasons, []);
  });

  it("rejects tampered compose-hash event_payload even when RTMR3 digest still matches", async () => {
    const composeHex = "d853489e34dfb1a9a87d534c8c85bf020d85155f612832624956c80aab79ad11";
    const { eventLogJson, measurements } = await buildSyntheticEventLog(composeHex);
    const entries = JSON.parse(eventLogJson) as Array<Record<string, unknown>>;
    entries[4]!.event_payload = "00".repeat(32); // tampered payload with original digest

    const res = await verifyEventLog(JSON.stringify(entries), measurements);
    assert.equal(res.verified, false);
    assert.equal(res.composeHashDigestVerified, false);
    assert.deepEqual(res.rtmrMatched, [true, true, true, true]);
    assert.ok(res.reasons.some((r) => r.includes("SHA-384")));

    // A tampered app-id payload fails the whole replay (every RTMR3 entry must
    // reproduce its digest) and is never exposed.
    const badAppIdEntries = JSON.parse(eventLogJson) as Array<Record<string, unknown>>;
    badAppIdEntries[3]!.event_payload = "deadbeef".repeat(5);
    const badAppIdRes = await verifyEventLog(JSON.stringify(badAppIdEntries), measurements);
    assert.equal(badAppIdRes.verified, false);
    assert.equal(badAppIdRes.appId, "");
  });

  it("rejects RTMR mismatch, missing compose-hash, duplicate compose-hash, and malformed logs", async () => {
    const composeHex = "d853489e34dfb1a9a87d534c8c85bf020d85155f612832624956c80aab79ad11";
    const { eventLogJson, measurements } = await buildSyntheticEventLog(composeHex);

    const badRtmr = await verifyEventLog(eventLogJson, { ...measurements, rtmr3: "ff".repeat(48) });
    assert.equal(badRtmr.verified, false);
    assert.equal(badRtmr.rtmrMatched[3], false);
    assert.ok(badRtmr.reasons.some((r) => r.includes("RTMR3")));

    const entries = JSON.parse(eventLogJson) as Array<Record<string, unknown>>;
    const noCompose = await verifyEventLog(JSON.stringify(entries.slice(0, 4)), measurements);
    assert.equal(noCompose.verified, false);
    assert.ok(noCompose.reasons.some((r) => r.includes("missing compose-hash")));

    const dupCompose = await verifyEventLog(JSON.stringify([...entries, entries[4]]), measurements);
    assert.equal(dupCompose.verified, false);
    assert.ok(dupCompose.reasons.some((r) => r.includes("multiple compose-hash")));

    assert.equal((await verifyEventLog(undefined, measurements)).verified, false);
    assert.equal((await verifyEventLog("not-json", measurements)).verified, false);
    assert.equal((await verifyEventLog("[]", measurements)).verified, false);
    assert.equal(
      (await verifyEventLog(JSON.stringify([{ imr: 9, event_type: 1, digest: "aa".repeat(48) }]), measurements)).verified,
      false,
    );
  });
});

describe("verifyMalibuProof", () => {
  it("verifies real Intel-signed TDX quote, 32-entry event_log replay, and pins end-to-end", async () => {
    const seenUrls: string[] = [];
    const fetchImpl = makeMockFetch({
      onRequest: (url, init) => {
        seenUrls.push(url);
        assert.equal(init?.redirect, "error");
      },
    });

    const report = await verifyMalibuProof({
      fetch: fetchImpl,
      nowMs: FIXTURE_NOW_MS,
    });

    assert.equal(report.valid, true, report.reasons.join("; "));
    assert.equal(report.quoteSignatureVerified, true);
    assert.equal(report.quoteVersion, 4);
    assert.equal(report.ramOnlyKey, true);
    assert.equal(report.imagePinsMatched, true);
    assert.equal(report.tcbStatus, "not_evaluated");
    assert.equal(report.eventLog?.verified, true);
    assert.deepEqual(report.eventLog?.rtmrMatched, [true, true, true, true]);
    assert.equal(report.eventLog?.composeHashDigestVerified, true);
    assert.equal(report.eventLog?.composeHash.length, 64);
    assert.equal(report.account, null);
    assert.deepEqual(seenUrls, [
      "https://api.malibu.tech/.well-known/hpke-keys",
      "https://api.malibu.tech/v1/ehbp/attestation",
    ]);

    // Matching pins pass
    const pinned = await verifyMalibuProof({
      fetch: fetchImpl,
      nowMs: FIXTURE_NOW_MS,
      expectedComposeHash: report.eventLog!.composeHash,
      expectedMrConfigId: report.measurements!.mrconfigid,
      expectedBinaryZdrProofSha256: report.binaryZdrProofSha256,
    });
    assert.equal(pinned.valid, true, pinned.reasons.join("; "));

    // Mismatched pins fail closed
    const badCompose = await verifyMalibuProof({
      fetch: fetchImpl,
      nowMs: FIXTURE_NOW_MS,
      expectedComposeHash: "00".repeat(32),
    });
    assert.equal(badCompose.valid, false);
    assert.ok(badCompose.reasons.some((r) => r.includes("expectedComposeHash")));

    const badMrConfig = await verifyMalibuProof({
      fetch: fetchImpl,
      nowMs: FIXTURE_NOW_MS,
      expectedMrConfigId: "00".repeat(48),
    });
    assert.equal(badMrConfig.valid, false);
    assert.ok(badMrConfig.reasons.some((r) => r.includes("expectedMrConfigId")));
  });

  it("fails closed on ram_only_key: false or missing event_log and never sends apiKey to unverified endpoint", async () => {
    const secretKey = "mlbu_never_send_to_unverified_host_12345";
    const seenAuthHeaders: string[] = [];

    const noEventLogBundle = { ...liveFixture.bundle };
    delete noEventLogBundle.event_log;

    const failed = await verifyMalibuProof({
      fetch: makeMockFetch({
        bundle: noEventLogBundle,
        onRequest: (_url, init) => {
          const headers = init?.headers as Record<string, string> | undefined;
          if (headers?.Authorization) seenAuthHeaders.push(headers.Authorization);
        },
      }),
      apiKey: secretKey,
      nowMs: FIXTURE_NOW_MS,
    });

    assert.equal(failed.valid, false);
    assert.equal(failed.account, null);
    assert.deepEqual(seenAuthHeaders, []);

    const nonRamBundle = { ...liveFixture.bundle, ram_only_key: false };
    const nonRam = await verifyMalibuProof({
      fetch: makeMockFetch({ bundle: nonRamBundle }),
      nowMs: FIXTURE_NOW_MS,
    });
    assert.equal(nonRam.valid, false);
    assert.equal(nonRam.ramOnlyKey, false);
    assert.ok(nonRam.reasons.some((r) => r.includes("ram_only_key")));
    const nonRamCard = renderProofCard(nonRam, { color: false });
    assert.ok(nonRamCard.includes("Hardware    : FAIL"));
    assert.ok(nonRamCard.includes("ram_only_key FAIL"));
    assert.ok(!nonRamCard.includes("Hardware    : PASS"));
    assert.ok(!nonRamCard.includes("RAM-only key"));
  });

  it("enforces MALIBU_TEE_IMAGE_PINS when requireImagePins is enabled", async () => {
    const matched = await verifyMalibuProof({
      fetch: makeMockFetch(),
      requireImagePins: true,
      nowMs: FIXTURE_NOW_MS,
    });
    assert.equal(matched.valid, true, matched.reasons.join("; "));
    assert.equal(matched.imagePinsMatched, true);
    assert.equal(matched.codeIdentityPinned, false);

    // Combining requireImagePins with expectedRtmr3 pins all 5 registers (full code identity)
    const fullPinned = await verifyMalibuProof({
      fetch: makeMockFetch(),
      requireImagePins: true,
      attestationPolicy: { expectedRtmr3: matched.measurements!.rtmr3 },
      nowMs: FIXTURE_NOW_MS,
    });
    assert.equal(fullPinned.valid, true, fullPinned.reasons.join("; "));
    assert.equal(fullPinned.codeIdentityPinned, true);
    const fullPinnedCard = renderProofCard(fullPinned, { color: false });
    assert.ok(fullPinnedCard.includes("[VERIFIED]"));
    assert.ok(fullPinnedCard.includes("code ID PINNED"));

    const unpinnedCard = renderProofCard({ ...matched, imagePinsMatched: false }, { color: false });
    assert.ok(unpinnedCard.includes("[HW VERIFIED]"));
    assert.ok(unpinnedCard.includes("image UNPINNED (not enforced)"));
    assert.ok(unpinnedCard.includes("Identity    : hardware-only"));

    const failedPinCard = renderProofCard(
      {
        ...matched,
        valid: false,
        imagePinsMatched: false,
        reasons: ["quote MRTD/RTMR0-2 measurements do not match MALIBU_TEE_IMAGE_PINS"],
      },
      { color: false },
    );
    assert.ok(failedPinCard.includes("dstack image pin MISMATCH"));
  });

  it("fetches read-only balance and latest activity when apiKey is set without ever leaking apiKey", async () => {
    const secretKey = "mlbu_super_secret_test_key_99999";
    let sawBearer = false;

    const report = await verifyMalibuProof({
      fetch: makeMockFetch({
        onRequest: (url, init) => {
          const headers = init?.headers as Record<string, string> | undefined;
          if (url.includes("/v1/balance") && headers?.Authorization === `Bearer ${secretKey}`) {
            sawBearer = true;
          }
        },
      }),
      apiKey: secretKey,
      nowMs: FIXTURE_NOW_MS,
    });

    assert.equal(report.valid, true);
    assert.equal(sawBearer, true);
    assert.equal(report.account?.balance?.availableUsd, "18.42");
    assert.equal(report.account?.latestRequest?.model, "deepseek-v4.1-flash-uncensored-tee");
    assert.equal(report.account?.latestRequest?.decodeTokPerS, 112.4);

    const card = renderProofCard(report);
    assert.ok(!JSON.stringify(report).includes(secretKey));
    assert.ok(!card.includes(secretKey));
    assert.ok(card.includes("$18.42 available"));
    assert.ok(card.includes("deepseek-v4.1-flash-uncensored-tee"));
  });

  it("keeps crypto proof valid when optional account endpoints fail", async () => {
    const report = await verifyMalibuProof({
      fetch: makeMockFetch({
        balanceResponse: new Response("unauthorized", { status: 401 }),
        activityResponse: () => Promise.reject(new Error("network blip")),
      }),
      apiKey: "mlbu_expired_key",
      nowMs: FIXTURE_NOW_MS,
    });

    assert.equal(report.valid, true);
    assert.equal(report.account?.balance, null);
    assert.equal(report.account?.balanceError, "HTTP 401");
    assert.equal(report.account?.latestRequest, null);
    assert.equal(report.account?.activityError, "activity request failed");
  });

  describe("latest request receipt", () => {
    const REQUEST_ID = "req_019b1234567890abcdef";
    const receiptView = (attempts: unknown[], requestId = REQUEST_ID) =>
      new Response(JSON.stringify({ request_id: requestId, surface: "metadata", attempts }), { status: 200 });
    const run = (extra: Parameters<typeof makeMockFetch>[0]) =>
      verifyMalibuProof({ fetch: makeMockFetch(extra), apiKey: "mlbu_receipt_key", nowMs: FIXTURE_NOW_MS });

    it("asks for the latest completed request and its receipt with the key", async () => {
      const urls: string[] = [];
      const report = await run({
        receiptResponse: receiptView([
          { attempt_n: 0, settlement_outcome: "quarantined", receipt_result: "invalid", closed: true },
          {
            attempt_n: 1,
            settlement_outcome: "verified",
            receipt_result: "valid",
            closed: true,
            provider_receipt_key_fingerprint: "ab".repeat(32),
          },
        ]),
        onRequest: (url, init) => {
          urls.push(url);
          if (url.includes("/v1/receipts/")) {
            assert.equal((init?.headers as Record<string, string>).Authorization, "Bearer mlbu_receipt_key");
            assert.equal(init?.redirect, "error");
          }
        },
      });
      assert.ok(urls.some((u) => u.endsWith("/v1/activity?limit=1&status=ok")));
      assert.ok(urls.some((u) => u.endsWith(`/v1/receipts/${REQUEST_ID}`)));
      assert.deepEqual(report.account?.receipt, {
        requestId: REQUEST_ID,
        kind: "provider_signed",
        settlementOutcome: "verified",
        receiptResult: "valid",
        closed: true,
        providerKeyFingerprint: "ab".repeat(32),
        signatureVerifiedLocally: false,
      });
      const card = renderProofCard(report);
      assert.ok(card.includes("Receipt     : provider-signed, checked by Malibu only · key abababab...abab"));
      assert.ok(card.split("\n").every((line) => line.length === 80));
    });

    it("never calls a gateway-metered, pending or missing receipt signed", async () => {
      const cases: Array<[unknown[], string, string]> = [
        [
          [{ settlement_outcome: "gateway_metered", receipt_result: "none", closed: true }],
          "none",
          "unsigned, metered by Malibu's gateway",
        ],
        [
          [{ settlement_outcome: "pending", receipt_result: "inconclusive", closed: false }],
          "not_settled",
          "no settled receipt (pending, still open)",
        ],
        [[{ settlement_outcome: "verified" }], "not_settled", "no settled receipt (verified, still open)"],
        [
          [
            { settlement_outcome: "zero_settled", receipt_result: "valid", closed: true },
            { settlement_outcome: "quarantined", receipt_result: "invalid", closed: true },
          ],
          "not_settled",
          "no settled receipt (quarantined)",
        ],
        [
          [{ settlement_outcome: "zero_settled", receipt_result: "valid", closed: true }],
          "not_settled",
          "no settled receipt (zero_settled)",
        ],
        [[], "not_recorded", "no provider receipt recorded"],
      ];
      for (const [attempts, kind, text] of cases) {
        const report = await run({ receiptResponse: receiptView(attempts) });
        assert.equal(report.valid, true);
        assert.equal(report.account?.receipt?.kind, kind);
        const card = renderProofCard(report);
        assert.ok(card.includes(`Receipt     : ${text}`), card);
        assert.ok(!card.includes("provider-signed"));
      }
    });

    it("keeps the proof valid when the receipt lookup fails or answers for another request", async () => {
      const cases: Array<[Response | (() => Promise<Response>), string]> = [
        [new Response("no", { status: 404 }), "HTTP 404"],
        [() => Promise.reject(new Error("blip")), "receipt request failed"],
        [new Response("{", { status: 200 }), "invalid response from /v1/receipts"],
        [receiptView([{ receipt_result: "valid" }], "req_other"), "invalid response from /v1/receipts"],
      ];
      for (const [receiptResponse, want] of cases) {
        const report = await run({ receiptResponse });
        assert.equal(report.valid, true);
        assert.equal(report.account?.receipt, null);
        assert.equal(report.account?.receiptError, want);
        assert.ok(renderProofCard(report).includes(`Receipt     : unavailable (${want})`));
      }
    });

    it("does not build a receipt URL from an unsafe request id, or without a request", async () => {
      for (const rows of [[{ request_id: ".." }], [{ request_id: "../balance" }], [{ request_id: "" }], []]) {
        const report = await run({
          activityResponse: new Response(JSON.stringify({ data: rows }), { status: 200 }),
          onRequest: (url) => assert.ok(!url.includes("/v1/receipts") && !url.endsWith("/v1/")),
        });
        assert.equal(report.account?.receipt, null);
        assert.equal(report.account?.receiptError, rows.length ? "invalid request id" : undefined);
      }
    });

    it("strips terminal escapes from receipt fields", async () => {
      const report = await run({
        receiptResponse: receiptView([
          { receipt_result: "valid", settlement_outcome: "x\u009b31m", provider_receipt_key_fingerprint: "ab\u001b]0;pwn\u0007cd" },
        ]),
      });
      assert.equal(report.account?.receipt?.settlementOutcome, "");
      assert.equal(report.account?.receipt?.providerKeyFingerprint, "");
      assert.ok(!renderProofCard(report).includes("\u001b"));
    });
  });

  it("rejects non-loopback plain HTTP origins", async () => {
    await assert.rejects(() => verifyMalibuProof({ baseURL: "http://api.malibu.tech" }));
  });
});

describe("renderProofCard", () => {
  it("renders fixed-width aligned box and strips ANSI/control injection from untrusted fields", async () => {
    const base = await verifyMalibuProof({
      fetch: makeMockFetch(),
      apiKey: "mlbu_test",
      nowMs: FIXTURE_NOW_MS,
    });

    const plainCard = renderProofCard(base, { color: false });
    const lines = plainCard.split("\n");
    assert.ok(lines.length >= 14 && lines.length <= 21, `unexpected line count: ${lines.length}`);
    for (const line of lines) {
      assert.equal(line.length, 80, `line width mismatch (${line.length}): ${line}`);
    }
    assert.ok(plainCard.includes("[HW VERIFIED]"));
    assert.ok(plainCard.includes("Identity    : hardware-only"));
    assert.ok(plainCard.includes("4/4 RTMR replay OK"));

    const colorCard = renderProofCard(base, { color: true });
    assert.ok(colorCard.includes("\u001b[32m"));

    // Test ANSI/OSC/newline escape injection sanitization across all fields including bundle hex fields
    const tainted: MalibuProofReport = {
      ...base,
      valid: false,
      keyId: "2e71\u001b[31mINJECT\u001b]0;pwned\u0007",
      binaryZdrProofSha256: "e0f8\u001b]52;c;evil\u0007\nINJECT",
      confinementHash: "c01a\u001b[31m\r\nBAD",
      reasons: ["bad\u001b[2Jreason\r\n"],
      account: {
        balance: { availableUsd: "10.00\u001b[31m", creditBalanceUsd: "10.00", paidUsd: "0.00" },
        latestRequest: {
          ...base.account!.latestRequest!,
          model: "evil\u001b[31m-model\u0007",
        },
      },
    };
    const safeCard = renderProofCard(tainted, { color: false });
    assert.ok(!safeCard.includes("\u001b"), "rendered plain card must not contain ESC sequences");
    assert.ok(!safeCard.includes("\u0007"), "rendered plain card must not contain BEL");
    assert.ok(!safeCard.includes("\r"), "rendered plain card must not contain CR");
    for (const line of safeCard.split("\n")) {
      assert.equal(line.length, 80, `sanitized line width mismatch (${line.length}): ${line}`);
    }
    assert.ok(safeCard.includes("[FAILED]"));
    assert.ok(safeCard.includes("evil-model"));

    // Malicious gateway returning escape sequences in binary_zdr_proof_sha256 / confinement_hash
    const malicious = await verifyMalibuProof({
      fetch: makeMockFetch({
        bundle: {
          ...liveFixture.bundle,
          binary_zdr_proof_sha256: "abc\u001b]0;pwn\u0007\n",
          confinement_hash: "def\u001b[31m\n",
        },
      }),
      nowMs: FIXTURE_NOW_MS,
    });
    assert.equal(malicious.valid, false);
    assert.equal(malicious.binaryZdrProofSha256, "");
    assert.equal(malicious.confinementHash, "");
    const maliciousCard = renderProofCard(malicious, { color: false });
    assert.ok(!maliciousCard.includes("\u001b"));
    assert.ok(!maliciousCard.includes("\u0007"));

    // Hardware line must report FAIL when nonDebugPolicyVerified is false even if quoteSignatureVerified is true
    const badPolicyCard = renderProofCard(
      { ...base, valid: false, nonDebugPolicyVerified: false },
      { color: false },
    );
    assert.ok(badPolicyCard.includes("Hardware    : FAIL"));
    assert.ok(badPolicyCard.includes("TD policy FAIL"));
    assert.ok(!badPolicyCard.includes("Non-debug"));
  });
});

describe("runMalibuCli", () => {
  it("handles help, unknown commands, invalid flags, verify card, --json, --require-image-pins, NO_COLOR=, and --no-account", async () => {
    const run = async (
      argv: string[],
      extra: { env?: Record<string, string | undefined>; fetch?: typeof globalThis.fetch; isTTY?: boolean } = {},
    ) => {
      let stdout = "";
      let stderr = "";
      const code = await runMalibuCli(argv, {
        stdout: (s) => {
          stdout += s;
        },
        stderr: (s) => {
          stderr += s;
        },
        isTTY: extra.isTTY ?? false,
        env: extra.env ?? {},
        fetch: extra.fetch ?? makeMockFetch(),
        nowMs: FIXTURE_NOW_MS,
      });
      return { code, stdout, stderr };
    };

    const help = await run(["--help"]);
    assert.equal(help.code, 0);
    assert.ok(help.stdout.includes("malibu verify"));

    assert.equal((await run(["bogus"])).code, 2);
    assert.equal((await run(["verify", "--unknown-flag"])).code, 2);
    assert.equal((await run(["verify", "--timeout-ms", "5"])).code, 2);

    const okCard = await run(["verify"]);
    assert.equal(okCard.code, 0);
    assert.ok(okCard.stdout.includes("[HW VERIFIED]"));

    const okJson = await run(["verify", "--json"]);
    assert.equal(okJson.code, 0);
    const parsed = JSON.parse(okJson.stdout) as MalibuProofReport;
    assert.equal(parsed.valid, true);
    assert.equal(parsed.eventLog?.verified, true);

    const badPin = await run(["verify", "--expected-compose-hash", "00".repeat(32)]);
    assert.equal(badPin.code, 1);
    assert.ok(badPin.stdout.includes("[FAILED]"));

    const reqImgPins = await run([
      "verify",
      "--require-image-pins",
      "--expected-rtmr3",
      parsed.measurements!.rtmr3,
    ]);
    assert.equal(reqImgPins.code, 0);
    assert.ok(reqImgPins.stdout.includes("[VERIFIED]"));
    assert.ok(reqImgPins.stdout.includes("code ID PINNED"));

    // NO_COLOR="" (present but empty) must still disable ANSI escape sequences on a TTY
    const ttyWithEmptyNoColor = await run(["verify"], { isTTY: true, env: { NO_COLOR: "" } });
    assert.equal(ttyWithEmptyNoColor.code, 0);
    assert.ok(!ttyWithEmptyNoColor.stdout.includes("\u001b["));

    const ttyWithColor = await run(["verify"], { isTTY: true, env: {} });
    assert.equal(ttyWithColor.code, 0);
    assert.ok(ttyWithColor.stdout.includes("\u001b[32m"));

    let hitAccount = false;
    const noAcct = await run(["verify", "--no-account"], {
      env: { MALIBU_API_KEY: "mlbu_should_not_be_used" },
      fetch: makeMockFetch({
        onRequest: (url) => {
          if (/\/v1\/(balance|activity|receipts)/.test(url)) hitAccount = true;
        },
      }),
    });
    assert.equal(noAcct.code, 0);
    assert.equal(hitAccount, false);
  });
});
