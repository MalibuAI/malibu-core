# @malibu-ai/sdk

Drop-in RFC 9458 EHBP encrypted inference transport for `https://api.malibu.tech` (Intel TDX attested). Zero runtime dependencies.

## Install

```bash
npm install @malibu-ai/sdk openai
# or with Anthropic SDK:
npm install @malibu-ai/sdk @anthropic-ai/sdk
```

## Quickstart: OpenAI SDK (2 lines)

```ts
import OpenAI from "openai";
import { createMalibuFetch, MALIBU_BASE_URL } from "@malibu-ai/sdk";

const client = new OpenAI({
  baseURL: MALIBU_BASE_URL,
  apiKey: process.env.MALIBU_API_KEY,
  fetch: createMalibuFetch(),
});

const response = await client.chat.completions.create({
  model: "deepseek-v4.1-flash-uncensored-tee",
  messages: [{ role: "user", content: "Summarize confidential computing in two sentences." }],
});
console.log(response.choices[0]?.message.content);
```

Streaming SSE works out of the box:

```ts
const stream = await client.chat.completions.create({
  model: "glm-5.3-flash-uncensored",
  messages: [{ role: "user", content: "Write a haiku about hardware enclaves." }],
  stream: true,
});
for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? "");
}
```

## Quickstart: Anthropic SDK (2 lines)

```ts
import Anthropic from "@anthropic-ai/sdk";
import { createMalibuFetch, MALIBU_ANTHROPIC_BASE_URL } from "@malibu-ai/sdk";

const client = new Anthropic({
  baseURL: MALIBU_ANTHROPIC_BASE_URL,
  apiKey: process.env.MALIBU_API_KEY,
  fetch: createMalibuFetch(),
});

const message = await client.messages.create({
  model: "deepseek-v4.1-flash-uncensored-tee",
  max_tokens: 256,
  messages: [{ role: "user", content: "Hello from an encrypted channel." }],
});
console.log(message.content);
```

## Convenience Helpers

```ts
import { createOpenAI, createAnthropic } from "@malibu-ai/sdk";

const openai = await createOpenAI({ apiKey: process.env.MALIBU_API_KEY });
const anthropic = await createAnthropic({ apiKey: process.env.MALIBU_API_KEY });
```

## Terminal Proof Card (`malibu verify`)

Run a live cryptographic verification card directly from your terminal (works standalone via `npx` or installed globally/locally):

```bash
npx @malibu-ai/sdk verify
# or, if @malibu-ai/sdk is installed:
malibu verify

# Machine-readable JSON output (exits 0 if valid, 1 if failed):
malibu verify --json

# Require Malibu's app identity (image + app-id + KMS; stays valid across Malibu releases):
malibu verify --require-app-identity

# Pin a reviewed compose_hash, RTMR3 release, or Malibu's published CVM image pins:
malibu verify --require-image-pins --expected-compose-hash <64-hex> --expected-rtmr3 <96-hex>

# Include read-only balance + latest ZDR-safe request summary (key read from env only):
MALIBU_API_KEY="mlbu_..." malibu verify
```

What `malibu verify` checks locally:
- Intel TDX DCAP ECDSA-P256 quote signature, `TD_QE` identity, PCK certificate chain to the pinned Intel SGX Root CA, non-debug/non-migratable TD policy, `report_data` binding to `SHA256(ohttp-keys)`, and `ram_only_key: true`.
- Full SHA-384 `event_log` replay into all four quote registers (`RTMR0`–`RTMR3`) and cryptographic verification of the dstack v3 `compose-hash` event digest (`SHA384(uint32LE(event_type) || ":" || event || ":" || payload)`).
- By default, `malibu verify` verifies genuine Intel TDX hardware, non-debug TD policy, key binding, and RTMR0–3 event-log replay (rendering `[HW VERIFIED]` and `Identity: hardware-only`) while reporting `imagePinsMatched` without failing on mismatch so CVM OS image upgrades do not break older CLI installations. Pass `--require-image-pins --expected-rtmr3 <96-hex>` (or pin all 5 registers via `attestationPolicy`) for full code-identity pinning (`codeIdentityPinned: true`, `[VERIFIED]`).
- Optional balance + latest ZDR-safe activity metadata when `MALIBU_API_KEY` is set (only queried after TEE verification passes; the key is never printed).

Programmatic API (also reusable by plugins such as `@malibu-ai/pi-provider`'s `/malibu-proof`):

```ts
import { verifyMalibuProof, renderProofCard } from "@malibu-ai/sdk";

const report = await verifyMalibuProof({
  apiKey: process.env.MALIBU_API_KEY,
});
console.log(renderProofCard(report, { color: process.stdout.isTTY }));
if (!report.valid) process.exit(1);
```

## Intel TDX DCAP Attestation & Pinning

By default (`verifyAttestation: true`), the SDK fetches `/.well-known/hpke-keys` and `/v1/ehbp/attestation`, verifies the full Intel DCAP ECDSA-P256 quote signature, Intel TD Quoting Enclave (`TD_QE`) identity, PCK certificate chain to the pinned Intel SGX Root CA, TD policy (non-debug, non-migratable, Intel-signed TDX module), and constant-time `report_data` binding to `SHA256(ohttp-keys)`.

**What the default proves, and what it does not.** With no pins, a passing check proves the key you encrypt to is held by a genuine Intel TDX machine. It does not prove that machine runs Malibu's code: `codeIdentityPinned` is `false`. Intel TCB level and PCK revocation are not checked offline either (`tcbStatus` is `not_evaluated`), so an out-of-date or revoked TDX platform would still pass.

To pin code identity, pin all five measurement registers and set `requireMeasurementPins`. `codeIdentityPinned` is `true` only when MRTD and RTMR0-3 all match, the same rule as the `malibu-verify tee` CLI. Check `valid` as well: `codeIdentityPinned` reports only the five registers, so it can be `true` while another check (such as the confinement hash) fails. MRTD and RTMR0-2 measure the TDX firmware and the dstack OS image, which other CVMs on the same image share. RTMR3 measures the application and changes with every Malibu release. `MALIBU_TEE_IMAGE_PINS` holds Malibu's published MRTD and RTMR0-2 (from https://malibu.tech/verify) as an opt-in starting point. On their own they only reject machines on a different image, and a CVM image upgrade changes them.

```ts
import { MALIBU_TEE_IMAGE_PINS, createMalibuFetch } from "@malibu-ai/sdk";

const fetch = createMalibuFetch({
  attestationPolicy: {
    ...MALIBU_TEE_IMAGE_PINS,             // MRTD + RTMR0-2: the published CVM image
    expectedRtmr3: "<96-hex-char-rtmr3>", // the application release you reviewed
    requireMeasurementPins: true,
  },
});
```

The current RTMR3 is shown on https://malibu.tech/verify and in `malibu-verify tee --json` ([MalibuAI/malibu-core](https://github.com/MalibuAI/malibu-core), `verify/`). To tie it to reviewed source, check the deployment's `app_compose.json` with `deploy/tee/verify_app_compose.py` (see `deploy/tee/README.md`). It changes with each release, so re-pin when Malibu deploys.

### App identity (survives Malibu releases)

`MALIBU_TEE_APP_IDENTITY` pins the image registers (MRTD, RTMR0-2) plus the dstack `app-id` and KMS `key-provider` id read from the replayed RTMR3 event log, and sets `requireAppIdentity`. Each event must appear exactly once in RTMR3, and its digest must match its payload. `appIdentityPinned` is then `true`.

```ts
import { MALIBU_TEE_APP_IDENTITY, createMalibuFetch } from "@malibu-ai/sdk";

const fetch = createMalibuFetch({ attestationPolicy: MALIBU_TEE_APP_IDENTITY });
```

It proves the endpoint is a CVM of Malibu's app, on the reference dstack image, configured to take its keys from the pinned KMS (this rests on assumptions about the dstack image and the KMS, listed in APP-IDENTITY.md). It does not pin which Malibu release runs: that is whichever `compose_hash` the app's owner has authorized in that KMS, so `codeIdentityPinned` stays `false`. Add `expectedRtmr3` (or `expectedComposeHash` in `verifyMalibuProof`) for exact code identity. A dstack OS image upgrade changes MRTD and RTMR0-2, so this preset is opt-in. The rule and the reference values are in [`sdk/reference/`](../reference/APP-IDENTITY.md).

An empty string is a malformed pin and fails verification; leave a field unset instead. `expectedConfinementHash` pins are checked against `report_data[32:64]`, which the guest supplies, so they never count toward code identity.

The SDKs accept only these TD attribute bits: SEPT_VE_DISABLE (28), PKS (30), KL (31) and PERFMON (63). That is stricter than the `malibu-verify` CLI, which rejects only DEBUG, the reserved TD-under-debug bits and MIGRATABLE. If Malibu's CVM ever sets another attribute bit, the CLI would still pass while every SDK client fails closed until the SDK allows that bit.

For local unattested development servers on loopback (`http://127.0.0.1:...` or `http://localhost:...`), pass `verifyAttestation: false`.

## Security Properties & Trust Model

- RFC 9180 HPKE (`DHKEM(X25519, HKDF-SHA256)` / `HKDF-SHA256` / `AES-256-GCM`) request encryption and derived `AES-256-GCM` streaming response decryption with authenticated end-of-stream framing.
- Automatic bounded-TTL key caching, single-flight refresh, and transparent one-shot retry on HTTP 422 key rotation.
- Offline Intel DCAP ECDSA-P256 verification against the pinned Intel SGX Root CA. Note: Intel PCS TCB level and PCK CRL revocation collateral are not evaluated offline (`tcbStatus: "not_evaluated"`). By default, attestation verifies genuine Intel TDX hardware and key binding only, not code identity; pin MRTD and RTMR0-3 with `requireMeasurementPins` for that.
- HTTPS-only by default (plain HTTP is rejected for all non-loopback hosts).
- Bodyless requests (such as `GET /v1/models`) and plaintext HTTP >= 400 error responses without `Ehbp-Response-Nonce` are protected by TLS only, not EHBP framing.
- Redirect blocking on key discovery, attestation, and encrypted inference requests.
- Bounded response reads for key discovery and attestation endpoints.
- Never logs API keys, prompts, or completions.
