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
  model: "deepseek-v4.1-flash-1214-uncensored-tee",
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
  model: "deepseek-v4.1-flash-1214-uncensored-tee",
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

## Set up a coding agent in one command (`malibu login`, `malibu connect`)

```bash
npm install -g @malibu-ai/sdk     # or prefix each command with: npx @malibu-ai/sdk
malibu login                      # browser sign-in; saves the key to ~/.config/malibu/api_key (0600)
malibu connect claude-code        # or: codex, opencode, hermes, cursor
```

`malibu login` uses the OAuth device flow (RFC 8628): it prints a link and a short code, opens your browser, and waits for you to approve the code in the Malibu Console. The key Malibu issues is listed as `malibu-cli` at [Console API keys](https://malibu.tech/console/keys), where you can revoke it. It is never printed. Headless: `malibu login --key-stdin < keyfile`, or run `malibu login` with `MALIBU_API_KEY` set. `malibu logout` deletes the saved key file (revoke the key itself in the Console).

`malibu connect <harness> [--model auto|<id>] [--tee] [--dry-run]` edits the harness config:

| Harness | File | What is set |
|---|---|---|
| `claude-code` | `~/.claude/settings.json` (`$CLAUDE_CONFIG_DIR`) | `env.ANTHROPIC_BASE_URL`, `env.ANTHROPIC_AUTH_TOKEN`; with `--model` or `--tee`, every model slot (`ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_OPUS/SONNET/HAIKU_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, `CLAUDE_CODE_SUBAGENT_MODEL`). Without `--model`, Claude Code's own slots are kept. `ANTHROPIC_API_KEY` and the Bedrock/Vertex switches are removed from the `env` block. |
| `codex` | `~/.codex/config.toml` (`$CODEX_HOME`) | `model_provider = "malibu"`, `model`, and a `[model_providers.malibu]` table (Responses API, key from `MALIBU_API_KEY`) in marked blocks |
| `opencode` | `~/.config/opencode/opencode.json` | `provider.malibu` (`@ai-sdk/openai-compatible`, key read from the key file) and `model` |
| `hermes` | `~/.hermes/.env`, `~/.hermes/config.yaml` (`$HERMES_HOME`) | `MALIBU_API_KEY` and `MALIBU_BASE_URL`; `model.provider: malibu`, `model.default`. Needs the [hermes-malibu](https://github.com/malibu-integrations/hermes-malibu) plugin. |
| `cursor` | none | Cursor keeps these settings in an internal database, so connect prints the base URL, model and key location to enter by hand. |

- `--model` defaults to `auto`, Malibu's auto-router, which picks a concrete model per request (`malibu/auto` for Cursor, which has its own "Auto").
- `--tee` points the harness at the local EHBP proxy on `http://127.0.0.1:8473` and needs a `-tee` model (default `deepseek-v4.1-flash-1214-uncensored-tee`). Run `malibu proxy` and keep it running. Codex is not supported with `--tee` (it only speaks the Responses API, which the proxy does not seal), nor is Cursor (it calls custom base URLs from its own servers).
- Every file is backed up under `~/.config/malibu/connect/` before the first change, with a small state file listing what was touched. Edits merge into your config and keep other settings; running connect again gives the same result. Invalid JSON, `opencode.jsonc`, or a hand-written `[model_providers.malibu]` table are refused rather than rewritten.
- `malibu disconnect <harness>` restores each file byte for byte (or deletes it if connect created it). If you edited a file after connect, your edited version is kept next to the backups as `*.before-disconnect`.
- `claude-code` and `hermes` hold the key in their config files, which are written with mode 0600.

## Local proxy for coding agents (`malibu proxy`)

Tools that only speak plain OpenAI or Anthropic HTTP (Claude Code, Cline, OpenCode and other OpenAI-compatible agents) can send their requests encrypted to Malibu's attested TEE router through a local proxy:

```bash
export MALIBU_API_KEY=...   # or put the key in ~/.config/malibu/api_key (chmod 600; honours $XDG_CONFIG_HOME)
npx @malibu-ai/sdk proxy    # listens on http://127.0.0.1:8473
```

Claude Code (point every model slot at a TEE model, so no request falls back to a model the proxy refuses):

```bash
M=deepseek-v4.1-flash-1214-uncensored-tee
ANTHROPIC_BASE_URL=http://127.0.0.1:8473 ANTHROPIC_AUTH_TOKEN=unused \
ANTHROPIC_MODEL=$M ANTHROPIC_SMALL_FAST_MODEL=$M ANTHROPIC_DEFAULT_HAIKU_MODEL=$M \
ANTHROPIC_DEFAULT_SONNET_MODEL=$M ANTHROPIC_DEFAULT_OPUS_MODEL=$M claude
```

OpenAI-compatible tools: base URL `http://127.0.0.1:8473/v1`, any API key when the proxy has one configured, and a TEE model.

What the proxy does:

- Before it uses a model's key, it fetches that model's keys and TDX attestation (`?model=`) and verifies them itself, by default with `MALIBU_TEE_APP_IDENTITY` (`--hardware-only` checks only that the key is held by genuine TDX hardware, not that the machine runs Malibu's code). It refuses to start if the default route does not verify.
- It seals every `POST /v1/chat/completions` body with RFC 9458 EHBP and decrypts the reply, streaming included. `POST /v1/messages` (Anthropic) is converted to chat completions on your machine, then sealed; the reply is converted back, including streaming events, tool use and thinking. Non-streaming replies are authenticated in full before they are returned; a streaming frame that fails to authenticate drops the connection.
- It never sends a prompt unsealed. Models without an attested TEE route and unknown paths are refused locally, and `/v1/messages/count_tokens` is answered locally with an estimate. `GET /v1/models` (no prompt) is relayed over TLS.
- Every response carries `X-Malibu-Proxy`, for example `v=1; ehbp=rfc9458; attestation=client-verified; identity=app; response=sealed`:
  - `attestation=client-verified` means the proxy itself verified the route's quote; `identity=app` (Malibu's app identity pinned), `hardware` (`--hardware-only`) or `custom` says against what.
  - `response=sealed` means the reply carried an EHBP response nonce (streams are authenticated frame by frame as they arrive); `plaintext-error` marks a gateway error that was not sealed; `local` marks a reply the proxy wrote itself (refusals, `count_tokens`, `/healthz`), and `/v1/models` is marked `ehbp=none; attestation=none`.
  - `converted=anthropic-messages` marks a converted Anthropic request.
  - The gateway's own `X-Malibu-TEE` header is passed through unchanged; ignore keys and values you do not recognise.
- It binds to `127.0.0.1` or `::1` only, refuses requests that carry `Origin` or `Sec-Fetch-Site` (web pages, including browser-based clients) and requests whose `Host` is not this loopback address (DNS rebinding), and logs one line per request (method, route, model, status, time), never bodies, prompts or keys.
- With `MALIBU_API_KEY` or the key file set, that key replaces whatever credential the client sends, and any local process or user on the machine that can reach the port can spend it. Without one, only a Malibu key (`mp_...`) sent by the client is forwarded; other credentials are refused locally and never leave the machine.

What it does not prove: the TDX quote covers the TEE router that decrypts the request. The router's onward connection to the model server is TLS and is not measured, and Intel TCB level and revocation are not checked offline (`tcbStatus` is `not_evaluated`).

Cursor reportedly sends custom-base-URL requests from its own servers rather than from your machine, so it would not reach a proxy on `127.0.0.1`.

## Hybrid local split-routing (`malibu proxy --hybrid`)

If you already hold a commercial `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, the opt-in hybrid proxy keeps flagship turns, extended thinking, and stateful turns on your own account while routing fast slots and routine turns to Malibu open models. It runs on `http://127.0.0.1:8474`, separate from the EHBP TEE-only proxy on port `8473`.

```bash
export MALIBU_API_KEY=...
export ANTHROPIC_API_KEY=...   # and/or OPENAI_API_KEY
malibu proxy --hybrid --hybrid-policy balanced
```

Connect Claude Code or Codex to the hybrid proxy (`--hybrid` is incompatible with `--tee`):

```bash
malibu connect claude-code --hybrid --hybrid-policy balanced
malibu connect codex --hybrid --hybrid-policy balanced
```

Inspect local aggregate metrics and approximate list-price estimates (stored in `~/.config/malibu/hybrid-usage.jsonl` with mode `0600`; no prompts, responses, or API keys are recorded; estimates are not billing truth and may drift from the signed rate card):

```bash
malibu usage --days 7
malibu usage --json
malibu usage --reset
```

Security and credential hygiene:

- Commercial API keys stay on your machine and talk directly to `https://api.anthropic.com` or `https://api.openai.com`. Malibu never sees BYOK keys, BYOK prompts, or BYOK responses.
- Consumer OAuth tokens (Claude Pro/Max, ChatGPT Plus/Pro) are never collected, stored, or proxied through Malibu servers.
- Missing BYOK keys fail closed with HTTP `401` (`byok_credential_missing`) unless `--fallback-to-malibu` is passed explicitly. Requests carrying provider-bound artifacts never fall back to Malibu.
- `malibu proxy --hybrid` reads `~/.config/malibu/hybrid.json` as defaults for `policy`, `malibuModel`, and `port`, with explicit CLI flags overriding.
- Requests carrying provider-bound artifacts (`thinking` blocks with `signature`, `redacted_thinking`, `previous_response_id`, or `reasoning.encrypted_content`) stay pinned to `byok`.
- Open-weight prefixes (`deepseek*`, `glm-*`, `qwen*`, `kimi*`, `minimax*`, `llama*`, `mistral*`), `auto`, `aa:*`, and `malibu/*` route to Malibu. Prefix custom/fine-tuned BYOK models with `byok/` to keep them on your own provider.
- Like `malibu proxy`, any local process/user able to reach `127.0.0.1:8474` can spend configured keys; do not run it on untrusted multi-user hosts.
- The proxy binds to `127.0.0.1` or `::1` only, rejects browser `Origin` and `Sec-Fetch-Site` headers, checks the `Host` header, and disables upstream redirects.

See [ADR-005](../../docs/adrs/ADR-005-hybrid-local-split-routing.md) for the full design rationale.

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

# Include read-only balance, latest completed request and its receipt status (key read from env only):
MALIBU_API_KEY="mlbu_..." malibu verify
```

What `malibu verify` checks locally:
- Intel TDX DCAP ECDSA-P256 quote signature, `TD_QE` identity, PCK certificate chain to the pinned Intel SGX Root CA, non-debug/non-migratable TD policy, `report_data` binding to `SHA256(ohttp-keys)`, and `ram_only_key: true`.
- Full SHA-384 `event_log` replay into all four quote registers (`RTMR0`–`RTMR3`) and cryptographic verification of the dstack v3 `compose-hash` event digest (`SHA384(uint32LE(event_type) || ":" || event || ":" || payload)`).
- By default, `malibu verify` verifies genuine Intel TDX hardware, non-debug TD policy, key binding, and RTMR0–3 event-log replay (rendering `[HW VERIFIED]` and `Identity: hardware-only`) while reporting `imagePinsMatched` without failing on mismatch so CVM OS image upgrades do not break older CLI installations. Pass `--require-image-pins --expected-rtmr3 <96-hex>` (or pin all 5 registers via `attestationPolicy`) for full code-identity pinning (`codeIdentityPinned: true`, `[VERIFIED]`).
- Optional balance, latest completed request (last 24 hours: model, speed, exact charge) and its receipt status when `MALIBU_API_KEY` is set (only queried after TEE verification passes; the key is never printed).

The receipt line repeats what Malibu recorded in `GET /v1/receipts/{request_id}`. It is not a local signature check: that route returns metadata, not the signed envelope, so `account.receipt.signatureVerifiedLocally` is always `false`.

- `provider-signed`: Malibu settled the request on a valid receipt signed by the provider that served it. You cannot retrieve that settlement receipt.
- `unsigned`: Malibu's gateway metered the request (router-only models and media jobs). No provider receipt exists.
- `no settled receipt (<outcome>)`: an attempt is recorded but did not settle on a receipt, for example `pending`.
- `no provider receipt recorded`: nothing is recorded yet, or the request moved from the provider network to a gateway-metered backend.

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
