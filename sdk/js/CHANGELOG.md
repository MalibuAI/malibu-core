# Changelog

## 0.6.0

- **`malibu proxy --hybrid`** (#662): opt-in local split-routing proxy on
  `http://127.0.0.1:8474` (separate from the EHBP TEE-only proxy on `8473`).
  Keeps commercial `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` traffic directly
  between the user's machine and Anthropic/OpenAI while routing fast slots and
  routine turns to Malibu open models (`--hybrid-policy
  balanced|conservative|aggressive`, `--byok-provider`, `--malibu-model`,
  `--fallback-to-malibu`). Fails closed (`401 byok_credential_missing`) when
  BYOK keys are missing unless `--fallback-to-malibu` is passed, pins
  provider-bound artifacts to `byok`, and uses 5-minute SHA-256 LRU
  warm-cache stickiness. Consumer OAuth tokens are never collected or proxied.
- **`malibu connect <claude-code|codex> --hybrid`** (`--hybrid-policy`): writes
  `~/.config/malibu/hybrid.json` and points Claude Code or Codex at
  `127.0.0.1:8474` (`--hybrid` is incompatible with `--tee`). Reversible via
  `malibu disconnect`, which restores backed-up files and cleans up
  `hybrid.json`.
- **`malibu usage [--days <n>] [--json] [--reset]`**: prints aggregate turn
  splits and approximate list-price savings from
  `~/.config/malibu/hybrid-usage.jsonl` (mode `0600`; no prompts, responses,
  or API keys stored).
- **Programmatic API exports**: `startHybridProxy`, `classifyHybridTurn`,
  `HybridStickinessStore`, `HybridUsageStore`, `summarizeHybridUsage`,
  `renderHybridUsageTable`, `readHybridConfig`, and related types/constants
  from `@malibu-ai/sdk`.

## 0.5.0

- **`malibu login` / `malibu logout`**: browser sign-in through the gateway's
  RFC 8628 device flow (`/v1/auth/device/start` and `/poll`, client name
  `malibu-cli`). The key is saved to `$XDG_CONFIG_HOME/malibu/api_key`
  (default `~/.config/malibu/api_key`, mode 0600 in a 0700 directory), the
  same file `malibu proxy` reads. `--key-stdin` and `MALIBU_API_KEY` cover
  headless use.
- **`malibu connect <harness>` / `malibu disconnect <harness>`** for
  `claude-code`, `codex`, `opencode` and `hermes` (`cursor` prints manual
  steps). Options `--model auto|<id>`, `--tee` (local EHBP proxy, `-tee`
  models only) and `--dry-run`. Each file is backed up before the first
  change; disconnect restores it byte for byte.
- **Multi-image tuple pinning (`ImagePin`, `MALIBU_TEE_IMAGES`).**
  `MALIBU_TEE_IMAGE_PINS` and `MALIBU_TEE_APP_IDENTITY` now match any complete
  4-register tuple (`mrtd`, `rtmr0-2`) in `MALIBU_TEE_IMAGES` (synced with
  `sdk/reference/malibu-tee-reference.json`, including `tdx.small` and
  `tdx.medium`).
- **Breaking value change:** `MALIBU_TEE_IMAGE_PINS` and
  `MALIBU_TEE_APP_IDENTITY` leave the single-register fields (`expectedMrtd`,
  `expectedRtmr0-2`) unset (`undefined`) so explicit caller overrides combine
  via strict AND instead of being bypassed. Read `MALIBU_TEE_IMAGES[0]` for the
  primary single-image register values.

## 0.4.0

- **`malibu verify` receipt status**: with `MALIBU_API_KEY` set, the proof card
  and `--json` report show what Malibu recorded about the latest request's
  receipt (`account.receipt`, from `GET /v1/receipts/{request_id}`). This is
  Malibu's statement; the signature is not checked locally.
- The latest request on the card is now the latest *completed* one. A failed
  request no longer takes its place. Its charge is shown to the micro-dollar.
- **`malibu proxy`**: a local EHBP proxy on 127.0.0.1 for coding agents. It
  verifies each model's TDX attestation, seals OpenAI chat completions, and
  converts Anthropic `/v1/messages` (streaming, tools, thinking) to chat
  completions before sealing, so Claude Code works through it. API:
  `startMalibuProxy`, `readMalibuApiKeyFile`, `PROXY_STATUS_HEADER`.
- **Behaviour change:** `MalibuKeyManager` now sends `keysQuery` (for example
  `model=...`) on the attestation request as well as the key request, so the
  verified quote belongs to the same route as the key.

## 0.3.0

- **App identity pin.** New `MALIBU_TEE_APP_IDENTITY` preset and
  `expectedAppId` / `expectedKeyProviderId` / `requireAppIdentity` in
  `AttestationPolicy`. `appIdentityPinned` is true when MRTD, RTMR0-2, the
  dstack app-id and the KMS key-provider id (read from the replayed RTMR3 event
  log) all match. Unlike an RTMR3 pin, it stays valid across Malibu releases. It
  never sets `codeIdentityPinned`. Rule:
  [`sdk/reference/APP-IDENTITY.md`](https://github.com/MalibuAI/malibu-core/blob/main/sdk/reference/APP-IDENTITY.md).
- `malibu verify --require-app-identity`; the proof card shows
  `app ID PINNED`.
- `malibu sell`: check a provider key locally (`--check-only`) or list offers
  on Malibu Earn.
- **Behaviour change:** `verifyEventLog` now fails when any RTMR3 entry does
  not carry dstack's runtime `event_type` (`0x08000001`) or its digest does
  not equal SHA-384 of its type, name and payload. Previously only the
  `compose-hash` event was checked. `appId` is now set only when the replay
  verifies and exactly one app-id event exists. New fields:
  `keyProviderId`, `appIdentityEventsVerified`, `appIdentityReasons`.
- `verifyEventLog`, `EventLogEntry`, `EventLogVerification` and
  `MAX_EVENT_LOG_ENTRIES` now live in `event-log.ts`. They are still exported
  from the package and from `proof.js`.

## 0.2.0

- `malibu verify`: terminal cryptographic proof card (Intel TDX DCAP, RTMR0-3
  event-log replay, EHBP key binding, optional balance and latest request).

## 0.1.0

- First release: drop-in EHBP (RFC 9458) encrypted inference for the OpenAI
  and Anthropic SDKs, with Intel TDX DCAP attestation.
