# malibu-verify

Buyer-side verification for Malibu: SPEC-015 signed inference receipts, and TEE gateway attestation (`tee` subcommand).

`malibu-verify` is the current name of the verifier. `macprovider-verify` is the same CLI under its original name, still built for backward compatibility; every command below works with either binary.

`malibu-verify` checks an `X-MacProvider-Receipt` value against the buyer's recorded request and response, resolves the provider receipt key, and returns a deterministic `valid`, `invalid`, or `inconclusive` result. `malibu-verify tee` checks the attestation of a Malibu TEE gateway.

## Build from source

Source: [MalibuAI/malibu-core](https://github.com/MalibuAI/malibu-core), directory `verify/`. The verifier is pure Go (no cgo) and needs the Go version named in [`go.mod`](go.mod).

From a checkout of `MalibuAI/malibu-core`, build and check the TEE gateway:

```sh
cd verify && CGO_ENABLED=0 go build -o malibu-verify ./cmd/malibu-verify
./malibu-verify tee --url https://api.malibu.tech --json
```

`make build` (in `verify/`) builds both `malibu-verify` and `macprovider-verify`; `make build-all` cross-compiles both for darwin-arm64, darwin-amd64 and linux-amd64 into `dist/`.

### Release binaries

Releases use tags named `verify-v<version>`. No `verify-v*` release is published from `MalibuAI/malibu-core` yet; build from source as above. Older `verify-v1.1.0` and `verify-v1.0.0` binaries are deprecated: both default `--provider-id` key lookup to `coordinator.streamvc.live`, which is not Malibu infrastructure (pass `--pubkey` or `--coordinator https://coordinator.malibu.tech` on those), and `verify-v1.1.0` also rejects current v0.3 buyer receipts (`model_hash` present). Use a build of this source (1.1.1 or later).

## TEE attestation

```sh
./malibu-verify tee --url https://api.malibu.tech --json
```

`tee` fetches the gateway's attestation bundle from `--url`, checks the Intel TDX quote (Intel DCAP: quote signature, QE identity, PCK chain to the pinned Intel SGX root CA, TD policy), that the quote's `report_data` commits to the published OHTTP keys and confinement profile, and that the key is RAM-only. A run that passes every required check but has limitations reports `PARTIAL` and lists them in `limitations`, for example `code_identity_not_pinned` (pass `--expected-mrtd` and `--expected-rtmr0`..`--expected-rtmr3` to pin which image and app run in the TD) and `tcb_not_evaluated` (TCB level and PCK revocation are not checked against Intel PCS collateral). `--require-app-identity` pins Malibu's app rather than one release: it replays the bundle's `event_log` with SHA-384, requires it to reproduce RTMR0-3 of the DCAP-verified quote, requires every RTMR3 entry to have dstack's runtime `event_type` and a digest equal to SHA-384 of its type, name and payload, requires exactly one `compose-hash`, `app-id` and `key-provider` event in RTMR3, and pins MRTD, RTMR0-2 (requiring a single full-tuple match from `sdk/reference/malibu-tee-reference.json`), the app-id and the KMS key-provider id to the Malibu reference values. Explicit image flags (`--expected-mrtd`, `--expected-rtmr0`..`2`) are enforced strictly alongside the reference tuples (strict AND); `--expected-app-id` and `--expected-key-provider-id` override the reference defaults. It reports `app_identity_pinned`, `app_id` and `key_provider_id`; when a pin flag given with it differs from the Malibu reference value, a `NOTE` line (text) and `app_identity_caller_pins` (JSON) list those flags; `code_identity_pinned` stays false, because the compose hashes authorized in the app's KMS decide which release runs (rule: `sdk/reference/APP-IDENTITY.md`). The event log is read only when an app-identity flag is given. Run `./malibu-verify tee --help` for every pin flag (`--expected-confinement-hash`, `--expected-binary-proof`, `--expected-weight-hash`, `--expected-mrconfigid`, and others).

| Code | `tee` result |
|---|---|
| 0 | `VALID`: every required check passed and no limitation is listed |
| 3 | `PARTIAL`: every required check passed; read the listed `limitations` |
| 1 | `INVALID` |
| 2 | `INCONCLUSIVE` (for example, the attestation could not be fetched) |
| 64 | Usage error |

To tie the running deployment to reviewed source, compare its `app_compose.json` with `deploy/tee/verify_app_compose.py` (see [`deploy/tee/README.md`](../deploy/tee/README.md)).

## Receipt verification

Verify a captured receipt header when you already have the canonical prompt and output hashes:

```sh
./malibu-verify \
  --receipt "$X_MACPROVIDER_RECEIPT" \
  --prompt-hash "$PROMPT_SHA256_HEX" \
  --output-hash "$OUTPUT_SHA256_HEX" \
  --provider-id m1-anon \
  --json
```

To verify raw buyer captures instead, place the receipt, OpenAI request body, OpenAI response body, and `provider_id` in a bundle JSON file and run:

```sh
./malibu-verify --bundle receipt-bundle.json --json
```

## CLI Reference

| Flag | Semantics |
|---|---|
| `--version` | Print (from either binary) `macprovider-verify <binary-version> (verifies up to SPEC-015 v<max-spec-version>)` and exit 0. |
| `--help` | Print usage and all supported flags, then exit 0. |
| `--bundle <path|->` | Verify a bundle JSON file. Use `-` to read the bundle from stdin. Mutually exclusive with `--receipt`. |
| `--receipt <value>` | Verify a raw `X-MacProvider-Receipt` header value in header+hashes mode. Requires `--prompt-hash` and `--output-hash`. Mutually exclusive with `--bundle`. |
| `--prompt-hash <hex>` | Expected canonical prompt SHA-256 hex in header+hashes mode. Required with `--receipt`. Malformed hex is a usage error. |
| `--output-hash <hex>` | Expected canonical output SHA-256 hex in header+hashes mode. Required with `--receipt`. Malformed hex is a usage error. |
| `--pubkey <base64>` | Explicit base64 ed25519 public key. This is the trust root for offline or air-gapped verification. When supplied with `--provider-id` and not `--offline`, the verifier still attempts a live divergence check; an explicit key wins the result. |
| `--provider-id <id>` | Provider identifier used to address `/v1/receipt-keys/<provider_id>`. Required for online header+hashes mode unless `--pubkey` is supplied. Optional in bundle/stdin mode when the bundle carries the same `provider_id`; a mismatch is a usage error. |
| `--json` | Emit exactly one line of JSON conforming to `schemas/output.schema.json`. Warnings remain in the JSON `warnings` array even with `--quiet`. |
| `--offline` | Disable live coordinator fetches. With `--pubkey`, verification can still be `valid`. Without `--pubkey`, cache misses or stale cache entries produce `inconclusive`. |
| `--quiet` | Suppress stderr diagnostics, `warning:` lines, and `--explain` text. Does not suppress JSON `warnings` records and does not change the exit code. |
| `--coordinator <host>` | Coordinator host for `/v1/receipt-keys`. Defaults to `coordinator.malibu.tech` or `MACPROVIDER_COORDINATOR` when that environment variable is set. Non-default hosts emit a `non_default_coordinator` warning. |
| `--explain` | After a `valid` result, print the SPEC-015 trust-boundary text to stderr unless `--quiet` is also set. Does not change the result or exit code. |

### Running against a private coordinator

By default, `--coordinator` rejects literal loopback, RFC1918, link-local, and unspecified IP hosts. This prevents accidental verification against a private or local endpoint when a buyer expected the public coordinator.

For local development or an explicitly private deployment, set `MACPROVIDER_VERIFY_ALLOW_PRIVATE_COORDINATOR=1` before using a private coordinator URL. Hostnames are not blocked by this literal-IP guard; operators remain responsible for choosing trusted DNS names.

Input modes:

| Mode | Required flags and data |
|---|---|
| Header+hashes | `--receipt`, `--prompt-hash`, `--output-hash`, and `--provider-id` unless `--pubkey` is supplied. |
| Bundle file | `--bundle <path>` where the JSON contains `bundle_version`, `receipt`, `request`, `response`, and optionally `provider_id`. |
| Stdin bundle | `--bundle -` or positional `-`, with the same JSON shape as bundle mode. |

Flag interactions follow the SPEC-015 section 10.4.4 matrix: `--bundle` and `--receipt` are mutually exclusive; `--offline` prevents live fetches; `--pubkey` prevents resolver failures from downgrading an otherwise valid explicit-key verification; `--provider-id` must match the bundle field when both are present.

## Exit Codes

| Code | Meaning |
|---|---|
| 0 | `valid` |
| 1 | `invalid` (signature, canonicalization, coordinator-rejected pubkey, or previous-key-outside-grace-window) |
| 2 | `inconclusive` (pubkey unresolvable, provider_id not in pool per `/v1/receipt-keys` 404, cache stale plus live unreachable) |
| 64 | Usage error: unknown CLI flag, missing required CLI argument, mutually exclusive flags, or invalid value format for a CLI flag such as malformed `--pubkey` base64. |
| 65 | Input format error: malformed bundle JSON, missing required bundle field, unknown bundle top-level key, unsupported `bundle_version`, malformed receipt header, tuple/signature base64 decode failure, or tuple JSON with the wrong key set. |

## JSON Output Schema

JSON mode emits one line conforming to the shipped Draft-07 schema:

[schemas/output.schema.json](schemas/output.schema.json)

## Version Compatibility

| Verifier version | SPEC-015 receipt versions verified |
|---|---|
| 1.0.x | 0.2.0 through 0.2.4. Deprecated. Default key host is `coordinator.streamvc.live`. |
| 1.1.0 | Deprecated. Rejects v0.3 tuples that contain `model_hash` (exit 65, `unknown field "model_hash"`) and defaults key lookup to `coordinator.streamvc.live`. |
| 1.1.1 | 0.2.0 through 0.3.3 (catalog-based model-hash binding per §M). Default key host is `coordinator.malibu.tech`. |
| 1.2.0 | Same as 1.1.1. Adds `tee --require-app-identity` (see `CHANGELOG.md`). |

A `receipt_version` other than `"3"`, including a SPEC-015 v0.4 settlement receipt (`"4"`), returns `inconclusive` / `unknown_receipt_version`. This binary does not verify settlement receipts.

**§M.1.2 forward-incompat note.** Locked v1.0.x verifiers report v0.3 receipts as `invalid` per SPEC-015 §M.1.2. `verify-v1.1.0` was intended to verify v0.3 and does not. Buyers verifying current receipts need `verify-v1.1.1`.

## Trust Boundary

Read the locked trust-boundary contract in [SPEC-015 section 10.6](../specs/SPEC-015-receipts.md#106-trust-boundary).

In short, a `valid` result proves that a holder of the provider signing key signed the canonical tuple and that the verifier resolved that key through the configured trust source. It does not prove model honesty, timestamp honesty, response uniqueness, privacy, replay resistance, or absolute trust in the coordinator.

## Reporting Bugs and Security Issues

Report verifier bugs through GitHub Issues with:

- `malibu-verify --version` output
- the command mode used (`--bundle`, `--receipt`, or stdin)
- exit code
- stdout and stderr
- whether `--offline`, `--pubkey`, or a non-default `--coordinator` was used

Do not attach private prompts, responses, API keys, or receipt bundles to public issues. For security-sensitive reports, use GitHub's private vulnerability reporting for the repository.

Gateway receipt-header forwarding compatibility with the OpenAI Python SDK was verified when PR #123 landed. This Step 10 release does not add a new SDK smoke script; regressions in forwarding should be reported against the gateway path with the SDK version and captured response headers.
