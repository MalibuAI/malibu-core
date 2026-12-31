# SPEC-054 - EHBP Encrypted Inference Transport

**Version:** 0.6.1
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2696

- **Authority Domain**: `ehbp-encrypted-inference`
- **Depends On**: `SPEC-001`, `SPEC-002`, `SPEC-005`, `SPEC-006`

**Change log v0.6.1 (2026-12-31):** §9 hardening: cheap request checks before the gate, outcome trailers, running usage asked for in the standard form unless the upstream is the attested supplier or vLLM-compatible, malformed upstream chunks end the stream as a failure, a reply floor, and a compose refusal of gate commits that are provisional or have no classifier.

**Change log v0.6.0 (2026-12-30):** Adds §9 (`SPEC-054-R011`): the
child-safety gate that `tee-router` runs on every gated request (SPEC-006-R043
item 8). It checks the request before any upstream call and checks the reply,
reasoning included, in held-back windows before release. It fails closed. The
build ships provisional: without a classifier in the measured compose, every
gated request gets `503` `safety_check_unavailable`.

**Change log v0.5.1 (2026-12-22):**
Clarification only: §1 states what `boundary: "provider"` covers. No wire,
routing or requirement change.

**Change log v0.5.0 (2026-12-19, Related: MalibuAI/malibu-core#18):** Adds §8
(`SPEC-054-R010`): an attested-upstream mode for `tee-router`. The upstream is
fixed by a policy document whose SHA-256 is a literal in the measured compose;
`tee-router` verifies a GPU-TEE backend instance before it encrypts a request
to it, serves only `/v1/chat/completions`, treats only an upstream `200` as
attested content, and returns a content-addressed evidence bundle whose digest
is written inside the sealed response body (first SSE comment, or the
top-level JSON field `malibu_upstream_evidence`). In every mode `tee-router`
strips an evidence marker that an upstream planted. New `tee-router` endpoint
`GET /v1/ehbp/upstream-evidence/sha256:<hex>` (inbound token) and gateway
pass-through (Malibu API key). Evidence envelope v1. The gateway setting
`features.ehbp.tee_sealed_only` (SPEC-006 §5.4.7) refuses plaintext for
`-tee` and TEE-routed models.

**Change log v0.4.0 (2026-12-13, Related: MalibuAI/malibu-core#40):** Adds §7
(`SPEC-054-R009`): EHBP TEE requests on `/v1/responses` and `/v1/messages`.
Under strict ZDR, `tee-router` refuses stateful or third-party fields
(`previous_response_id`, `conversation`, `container`, `mcp_servers`,
`prompt`, `web_search_options`, `plugins`, `store: true`, `background: true`,
and any hosted tool) on every path with `400` `zdr_stateful_unsupported`
instead of dropping them, and `Anthropic-Beta` is no longer forwarded. Cached prompt tokens are reported in the
trailer `X-Malibu-Usage-Cached-Prompt-Tokens` and billed at the cache-hit
rate. Buyer cache controls are still removed. An opt-in enclave cache mode
(`vllm-salt`, plus the route flag `ehbp_enclave_cache`) gives a local
in-enclave engine a per-credential, per-day, per-boot `cache_salt` on chat
completions, so the KV prefix cache is never shared across credentials or
boots; other endpoints on such a route get `400`
`enclave_cache_route_unsupported`.

**Change log v0.3.0 (2026-12-13, Related: MalibuAI/malibu-core#40):** Adds §6:
attested confidential-compute provider admission over the provider WebSocket
(`SPEC-054-R007`) and the hardware-independent privacy assurance tiers
(`SPEC-054-R008`). A provider `hello` or `auth_request` initial message MAY
carry `tee_evidence`; when present, the coordinator admits the session only
with a DCAP-verified Intel TDX quote bound to the session's EHBP key and
allowlisted TD measurements and confinement profile, on a session with a
validated provider token outside every admission sandbox, and otherwise closes
the connection with `4001` reason `tee_attestation_failed`. GPU
confidential-computing evidence is refused until a GPU verifier ships. The
recorded attestation is not yet a routing input; buyer-facing routing to
attested WebSocket providers is a later revision.

## 1. Scope and Trust Model

SPEC-054 defines the Encrypted HTTP Body Protocol (EHBP) wire format, key
discovery endpoints, WebSocket relay encoding (`ehbp-v1`), admission/billing
invariants, and client behavior for encrypting OpenAI-compatible inference
request and response bodies between a buyer client and either:

1. An Apple Silicon provider (`boundary: "provider"`), or
2. A dedicated `tee-router` proxy (`boundary: "proxy"`, or `"enclave"` only when
   explicitly deployed inside a hardware TEE).

**TEE route pinning (v0.2.1):** A gateway model configured with EHBP enabled
and an EHBP upstream URL is a TEE-routed model. Key discovery and inference for
it MUST use that configured route only, never the provider boundary, even when
the coordinator reports providers for the same model id. Provider-boundary
EHBP applies to every other model.

**Key-Discovery Trust Boundary (v0.1.0):** Public key configurations are
currently fetched over TLS from `/.well-known/hpke-keys` or `/v1/ehbp/keys`
without hardware attestation signatures. Hardware-attested key pinning (Intel
TDX quote verification) is not part of the v0.1.0 transport; client-side
verification of a TDX attestation bundle is specified in §5 (v0.2.0).
Implementations MUST NOT claim hardware TEE attestation when serving or
consuming unattested keys.

**Relay-Visible Metadata:** Even with EHBP enabled, intermediary relays
(gateway and coordinator) observe the buyer account/API key, requested model
(`X-Malibu-Model`), output cap hint (`X-Malibu-Max-Tokens`), stream flag
(`X-Malibu-Stream`), endpoint family (`X-Malibu-EHBP-Family`), key ID
(`X-Malibu-EHBP-Key-ID`), ciphertext byte length, and plaintext usage trailers
(`X-Malibu-Usage-Prompt-Tokens`, `X-Malibu-Usage-Completion-Tokens`).

**Provider boundary:** With `boundary: "provider"`, EHBP hides request and
response bodies from the gateway and coordinator, not from the operator of the
Mac that serves them. The metadata listed above, including token counts, stays
visible to the gateway and coordinator. Routing does not require SIP or a
security posture for it. Requests that need those checks use the privacy class
(SPEC-049).

**Precedence with SPEC-042 / SPEC-049:** Accounts with `privacy_required`
policy MUST use relay-blind mode (`SPEC-049`) and are refused on EHBP (`403`
`privacy_mode_ehbp_unsupported`). Trusted-pool requests (`X-MacProvider-Pool`
or `pool/` model prefix, `SPEC-042`) are refused on EHBP (`400`
`ehbp_pool_unsupported`) until pool-scoped key discovery is specified. Wallet
sessions are refused on routed/TEE EHBP models (`403`
`routed_model_wallet_session_forbidden`).

## 2. Cryptographic Suite and Framing

- **Key Configuration Format (RFC 9458 §3):** Binary `application/ohttp-keys`
  encoding with `DHKEM(X25519, HKDF-SHA256)` (`0x0020`), `HKDF-SHA256`
  (`0x0001`), and `AES-256-GCM` (`0x0002`). Key ID (`X-Malibu-EHBP-Key-ID`) is
  the lowercase hex encoding of the first 8 bytes of `SHA-256(config_bytes)`.
- **Body Framing (EHBP Length-Prefixed Framing, NOT RFC 9458 BHTTP):**
  - Request body: sequence of `uint32_be(len(ct)) || ct`, where each `ct` is
    sealed with HPKE base mode (`info = "ehbp request"`), accompanied by
    `Ehbp-Encapsulated-Key: <hex(enc)>`.
  - Response key derivation: `exported = HPKE.Export("ehbp response", 32)`,
    `salt = enc || response_nonce` (32B + 32B), `prk = HKDF-Extract(salt, exported)`,
    `key = HKDF-Expand(prk, "key", 32)`, `nonce_base = HKDF-Expand(prk, "nonce", 12)`.
  - Response body: sequence of `uint32_be(len(ct)) || ct` sealed with
    `AES-256-GCM` and nonce `nonce_base XOR big_endian_12(seq)`, accompanied by
    `Ehbp-Response-Nonce: <hex(response_nonce)>`.
  - **Authenticated End-of-Stream:** Every body-carrying encrypted response MUST
    terminate with a final authenticated zero-length plaintext frame
    (`Seal("")` at the next monotonic `seq`). Clients MUST treat EOF before the
    authenticated empty-plaintext frame as `FRAMING_TRUNCATED`.
  - **SSE Frame Padding:** Streaming SSE responders MUST pad each encrypted SSE
    event frame to a 256-byte boundary using transparent SSE comments
    (`: <spaces>\n`) so ciphertext lengths do not reveal per-token sizes.

## 3. WebSocket Relay Encoding (`ehbp-v1`)

- Providers advertise `ehbp_key_config` (base64 RFC 9458 config) and
  `ehbp_key_id` in `hello` and `heartbeat` messages.
- Coordinator dispatches EHBP requests with `body_encoding: "ehbp-v1"` and
  `body: "ehbp1:<encapHex>:<family>:<base64(encryptedBody)>"`.
- Provider streams response frames as:
  - First chunk: `"ehbp1:<responseNonceHex>:<base64(frame0)>"`
  - Continuation chunks (including final authenticated EOF frame):
    `"ehbp1c:<base64(frameN)>"`
- Providers MUST decrypt and validate the EHBP request BEFORE admitting a
  serving slot so malformed or un-decryptable requests cannot leak provider
  slots.

## 4. Admission, Billing, and Safety Requirements

- **SPEC-054-R001**: Gateway MUST run buyer auth, wallet-session signature
  verification, privacy policy, rate-limit, and pool-selection checks before
  dispatching an EHBP request.
- **SPEC-054-R002**: Coordinator MUST require `X-Malibu-EHBP-Key-ID` on EHBP
  chat requests and return HTTP `422` (`application/problem+json`,
  `type: "urn:ietf:params:ehbp:error:key-config"`) when missing or unmatched.
- **SPEC-054-R003**: `tee-router` MUST enforce `X-MacProvider-Internal-Max-Output-Tokens`
  and `X-Malibu-Max-Tokens` (injecting/clamping `max_tokens` or
  `max_output_tokens` even when omitted by the client), require HTTPS or
  loopback upstream by default, and authenticate inbound gateway requests with
  a dedicated inbound token separate from upstream provider API keys.
- **SPEC-054-R004**: Coordinator and gateway MUST bound provider-reported EHBP
  token usage to request bounds, settle conservatively on buyer disconnect or
  missing usage trailers, and mark coordinator EHBP rows
  `rewards_excluded = true` and `positive_verification_excluded = true`.
- **SPEC-054-R005**: Clients with explicit EHBP mode enabled MUST fail closed
  if a selected model does not advertise `capabilities.ehbp == true`.

## 5. Client TDX Quote Verification (v0.2.0)

This section applies to verifiers of a `tee-router` attestation bundle
(`/v1/ehbp/attestation`), such as the `verify` CLI `tee` command and the public
web verifier. Verification is offline: it uses only the quote and a pinned
Intel SGX Root CA (DER SHA-256
`44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3`).

The gateway selects both the served keys (`/.well-known/hpke-keys`) and the
attestation bundle by the same model selector (`?model=` or `X-Malibu-Model`,
else the default model), and answers 404 for a model without a TEE route.
A client that verifies a model's route therefore fetches both with the same
selector, so the quote it checks binds the key it encrypts to. The SDKs'
`keysQuery` / `keys_query` and `malibu proxy` do this.

- **SPEC-054-R006**: A verifier MUST report `quote_signature_verified: true`
  (and report the quote's measurements, PCK root and `tcb_status`) only when
  every check below passes, the quote's `report_data` equals the bundle's
  `report_data_hex`, and the bundle's key binding passes (`ohttp_keys_sha256`,
  `report_data[0:32] == SHA256(served ohttp-keys)` and the confinement
  binding), so a genuine quote, or a whole genuine bundle, replayed next to
  another key never vouches for it. Checks run in this order and the first
  failure decides the stable error code, which both verifiers MUST report:
  1. `parse`: an Intel TDX v4 or v5 quote (at most 64 KiB; every length field
     at most 64 KiB; embedded PCK chain at most 32 KiB) with ECDSA-256-with-P-256
     attestation keys, well-formed signature and certification data with no
     trailing bytes, and nothing but zero padding after the signature data.
     Parsing reads the quote front to back and stops at the first problem:
     size, header and body (including the v5 body descriptor), attestation key
     type, QE vendor ID (anything other than Intel's
     `939a7233f79c4ca9940a0db3957f0607` fails with `qe_identity`), signature
     data, trailing padding, then certification data (anything other than type
     6 holding a type 5 PEM PCK chain fails with `no_pck_chain`) and its
     contents.
  2. `chain`: the PEM chain is strictly framed (exact BEGIN/END lines, LF or
     CRLF line ends, blank lines allowed outside blocks, body lines of base64
     characters only, canonical padded base64; trailing NUL bytes ignored) and
     holds exactly a PCK leaf (`Intel SGX PCK Certificate`, carrying the SGX
     extension `1.2.840.113741.1.13.1`, not a CA, keyUsage digitalSignature if
     keyUsage is present) and an `Intel SGX PCK Platform CA` or `Intel SGX PCK
     Processor CA` (a CA with keyUsage keyCertSign), optionally followed by a
     byte-identical copy of the pinned root. Every certificate MUST match the
     strict Intel profile: v3; ECDSA-with-SHA256 without parameters in both
     algorithm fields; a positive, minimally encoded serial of at most 20
     octets; Names of PrintableString or UTF8String attributes with at most
     one CN, compared as raw bytes; UTCTime `YYMMDDHHMMSSZ` or GeneralizedTime
     `YYYYMMDDHHMMSSZ`; an uncompressed P-256 public key; unique extensions of
     which only basicConstraints and keyUsage may be critical; minimal DER
     lengths, INTEGERs and OID arcs; and no trailing data. The chain MUST
     verify to the pinned root with every certificate inside its validity
     window.
  3. `qe_signature`: the QE report signature verifies under the PCK leaf key.
  4. `qe_identity`: the QE report matches Intel's TD Quoting Enclave identity
     (`TD_QE`): MRSIGNER
     `dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5`,
     ISVPRODID `2`, ATTRIBUTES under mask
     `fbffffffffffffff0000000000000000` equal to
     `11000000000000000000000000000000`, MISCSELECT `0`, and ISVSVN at least
     `4` (Intel PCS TD_QE identity, tcbEvaluationDataNumber 20, read
     2026-12-10; raising the floor needs a release of both verifiers).
  5. `qe_binding`: QE `report_data[0:32]` equals
     `SHA256(attestation_key || qe_auth_data)` and `report_data[32:64]` is zero.
  6. `attestation_key`: the attestation key is a valid P-256 point.
  7. `quote_signature`: the quote signature over the quote header and TD report
     body (including the v5 body descriptor) verifies under it.
  8. `td_policy`, checked in this order: `MRSIGNERSEAM` is zero (Intel-signed
     TDX module); the TD is not a debug TD (`TDATTRIBUTES` bit 0 clear); the
     reserved TD-under-debug bits (`TDATTRIBUTES` bits 1-7) are clear; the TD
     is not migratable (`TDATTRIBUTES` bit 29 clear), so no migration TD can
     export its state; and `SEAMATTRIBUTES` is zero.

  Verifiers MUST read an attestation bundle identically. A body that is not
  valid UTF-8, is not a single JSON object (including one with a leading
  byte-order mark), nests deeper than 10000 levels (the top-level object
  counts as one), has duplicate top-level keys (compared after unpaired
  surrogate escapes become U+FFFD), a key that differs from a bundle field
  only in letter case, or a bundle field of the wrong JSON type (`null` means
  absent) MUST be `INVALID` with the single failed check `bundle_format`.
  Unpaired surrogate escapes in bundle strings read as U+FFFD. Bundle and pin
  strings are trimmed of ASCII whitespace (space, tab, CR, LF) only. A fetched
  body MUST have status 200, exactly one ASCII `Content-Type` without a comma whose value
  before any `;`, ASCII-trimmed and ASCII-lowercased, is the expected media
  type, and no `Content-Encoding` other than `identity`; key bodies are capped
  at 64 KiB and attestation bodies at 1 MiB. Bundle fields are lowercased
  ASCII-only.

  The EHBP key binding MUST be checked against the `report_data` of the
  DCAP-verified quote. Measurement pins (MRTD, RTMR0-3, MRCONFIGID, MROWNER,
  MROWNERCONFIG) MUST fail unless the quote is DCAP-verified and bound to the
  served key as above. When a quote is
  checked (the bundle is attested, attestation is required, or a quote is
  present), verifiers MUST fail closed by default if DCAP verification fails;
  an explicit opt-out MAY record the failure as an advisory check. TCB level
  (Intel PCS TCB Info / FMSPC), QE Identity TCB levels beyond the ISVSVN floor,
  and PCK CRL revocation are not evaluated offline; a DCAP-verified result MUST
  report `tcb_status: "not_evaluated"`.

  `status` is the authoritative verdict; `valid` only means that no required
  check failed. A result with no failed check MUST be `VALID` only if the quote is
  DCAP-verified, MRTD and RTMR0-3 are all pinned and matched, and TCB status was
  evaluated; otherwise it MUST be `PARTIAL` and list its `limitations`
  (`quote_not_dcap_verified`, `code_identity_not_pinned`,
  `tcb_not_evaluated`). The Go and JavaScript verifiers MUST return the same
  outcome and DCAP error code for every entry of the shared vector manifest
  `verify/internal/tee/testdata/dcap/vectors.json`; its synthetic and
  adversarial vectors are generated, freshly signed, on every run by
  `verify/internal/tee/internal/dcapgen`. The web verifier's copy carries the
  same `SHA256SUMS` and records the commit it was copied from; its CI
  generates the vectors and the Go/JS differential corpus at that commit, runs
  the JavaScript verifier on them, and compares the sums with this
  repository's default branch daily.

## 6. Attested Confidential-Compute Provider Admission (v0.3.0)

- **SPEC-054-R007**: A provider `hello` or `auth_request` (stage `initial`)
  MAY carry `tee_evidence`:

  ```json
  {"kind": "intel_tdx", "quote": "<hex TDX v4/v5 quote>",
   "confinement_sha256": "<64 hex>", "gpu": <optional object>}
  ```

  A message without `tee_evidence` is admitted exactly as before. When
  `tee_evidence` is present the coordinator MUST, before registering the
  session, require all of the following and otherwise close the connection
  with close code `4001` and reason `tee_attestation_failed`, never admitting
  the session as unattested:
  1. `tee_admission.enabled` is true in the coordinator config;
  2. `gpu` is absent or `null` and `kind` is `intel_tdx` (no GPU
     confidential-computing verifier is wired yet, so any GPU claim fails
     closed);
  3. the message carries a valid canonical `ehbp_key_config` and a matching,
     non-empty `ehbp_key_id` (§3);
  4. the quote (at most 64 KiB) passes the §5 DCAP checks against the pinned
     Intel SGX Root CA;
  5. the quote's `report_data` equals `SHA256(ehbp_key_config) ||
     confinement_sha256`, compared in constant time;
  6. `confinement_sha256` is not all zero, and the quote's MRTD and RTMR0-3
     and `confinement_sha256` all equal one entry of
     `tee_admission.allowed_measurements` (each entry has a unique `name` and
     pins all six values; enabling the gate with no entry is a config error);
  7. the session presented a validated provider bearer token issued to the
     claiming `provider_id` by the coordinator's token issuer (a coordinator
     without one admits no TEE claim) and is not
     admitted tokenless, self-minted, as a bearerless duplicate, by credential
     bootstrap, into any admission sandbox, or as a verified NVIDIA loopback
     runtime. Without a validated token the claim is refused before any quote
     verification and before tokenless admission could mint a token; a
     sandboxed or loopback session (including after the `auth_request`
     admission gate is re-run following the identity challenge) is refused
     before any admission reservation, and recording re-checks eligibility
     atomically.

  `tee_evidence` with any key other than those above is malformed and closes
  the connection. The coordinator records the verified attestation (kind,
  EHBP key id, SHA-256 of the full EHBP key config, confinement hash, matched
  allowlist entry, MRTD, quote version, TCB status `not_evaluated`, time) on
  the in-memory session, and closes the session with `4001`
  `tee_attestation_failed` if it cannot. The attestation holds only while the
  session's EHBP key config is byte for byte the bound one (the 64-bit key id
  alone is not enough); the coordinator MUST clear it when the key changes,
  when the session is later moved into an admission sandbox, and when the
  session ends. It is operator state: it is never serialized with
  the provider record or shown to buyers. The allowlist is read at startup;
  removing an entry takes a coordinator restart, which ends every session.

  Limits, normative for any future consumer: TCB level, QE identity and PCK
  revocation are not evaluated (§5), and the quote is bound to a key, not to
  the WebSocket connection, a coordinator nonce or a provider identity.
  Replaying another enclave's quote and key config therefore gains nothing
  for EHBP bodies encrypted to that key, but would let the replayer receive
  any other traffic sent to the session. The attestation MUST NOT be a
  routing, pricing, reward or buyer-visible input until (a) TCB status, QE
  identity and PCK revocation are checked against fresh Intel collateral,
  (b) the session proves possession of the bound key or the quote binds a
  coordinator nonce, and (c) attested routing sends only EHBP bodies
  encrypted to the bound key. In v0.3.0 it is none of these: `-tee` model ids
  still never match a WebSocket provider (§1, TEE route pinning).

- **SPEC-054-R008**: Privacy assurance is expressed in three
  hardware-independent tiers, each named by the evidence that backs it:
  `apple_code_bound_attested` (the SPEC-049 code-bound posture: Apple App
  Attest, Secure Enclave key, signed `cdhash` allowlist),
  `confidential_compute_attested` (a session admitted under `SPEC-054-R007`
  whose current EHBP key config is the bound one; the assurance covers only
  EHBP bodies encrypted to that key),
  and `relay_blind_unattested` (relay-blind envelopes to a provider whose
  runtime is not attested). The SPEC-049 wire labels are unchanged:
  `code_bound_attested` maps to `apple_code_bound_attested` and the retired
  `device_bound_self_attested_beta` maps to `relay_blind_unattested`. The
  SPEC-049 posture statement and its macOS checks (`cdhash`, team ID, SIP,
  hardened runtime, `native_mlx` runtime source, Secure Enclave key backend)
  apply only to `apple_code_bound_attested`; no other tier MAY accept or
  require them. The SPEC-049 privacy class is never reported as
  `confidential_compute_attested`, and SPEC-049 §7 disclosure limits still
  govern every privacy-class surface.

## 7. EHBP Responses, Messages and Enclave-Scoped Caching (v0.4.0)

- **SPEC-054-R009**: For an EHBP request served by `tee-router`:
  1. The gateway MUST forward `X-Request-ID`, and on `/v1/messages`
     `Anthropic-Version`, to `tee-router`. It MUST NOT forward
     `Anthropic-Beta`, since a beta flag can enable upstream features that
     keep data or reach third parties. Every error the gateway issues on EHBP
     `/v1/messages` before forwarding MUST use the Anthropic error shape.
  2. Under strict ZDR, and for every encrypted request, `tee-router` MUST
     refuse with `400`
     `zdr_stateful_unsupported` (permanent, never retried and never failed
     over) a decrypted body that carries any of: `previous_response_id`,
     `conversation`, `container`, `mcp_servers`, `prompt`,
     `web_search_options` or `plugins` with a value other than `null` or
     `""`; `store: true`; `background: true`; or a `tools` entry that is not
     client-executed. Client-executed tools are OpenAI `function` and
     `custom` tools, Anthropic custom tools (no `type`, or `custom`),
     Anthropic client tools (`bash_*`, `text_editor_*`, `computer_*`,
     `memory_*`) and the Responses client tools `computer_use_preview`,
     `local_shell`, `shell` (strictly `{"type":"shell"}` or
     `{"type":"shell","environment":null|{"type":"local"}}` with no extra
     fields), and `apply_patch` (strictly `{"type":"apply_patch"}` with no
     extra fields); every
     hosted tool (MCP, code interpreter, file or web search, image generation,
     server tools)
     is refused, and a `tools` value that is not an array is refused. The enclave keeps no upstream state and sends no prompt to
     third parties through these fields or tools, so it MUST NOT silently
     drop them. It sends `store: false` upstream on every path except
     `/v1/messages`, and it never forwards `Anthropic-Beta` for an encrypted
     request.
  3. Under strict ZDR, `tee-router` MUST remove every buyer-supplied cache
     control (`prompt_cache_key`, `prompt_cache_retention`, `cache_control`,
     `cache_salt`, top-level and nested) for every upstream. The only cache
     input an upstream receives is the enclave-derived `cache_salt` of item 4.
  4. The enclave cache (`--enclave-cache=vllm-salt`, default `off`) is
     opt-in at both ends. `tee-router` MUST refuse to start in that mode
     unless its upstream is on loopback and `--strict-zdr` and
     `--require-ehbp` are both set. In that mode it MUST serve only
     `/v1/chat/completions`, because the engine's handling of `cache_salt` is
     verified only there. For a route with `ehbp_enclave_cache: true` the
     gateway MUST refuse every other endpoint family before any hold with
     `400` `enclave_cache_route_unsupported` (permanent), and `tee-router`
     answers such a path with the same `400`, so these refusals never count
     as backend failures against the shared breaker. `tee-router` MUST set
     `cache_salt` on every chat completions request to
     `HMAC-SHA256(boot_secret, info || key_fingerprint || scope || lower(model))`,
     using length-prefixed fields. `boot_secret` is 32 random bytes held only
     in RAM for the life of the process. `scope` is `X-Malibu-Cache-Scope`, 1
     to 128 characters of `[A-Za-z0-9_-]`. A missing, repeated or invalid
     scope MUST get a fresh random salt, so it never shares a cache. The
     gateway MUST send a scope only for a route with `ehbp_enclave_cache:
     true`. The scope is an opaque HMAC of the account and the sending
     sending API key that rotates every UTC day, so two
     credentials never share a cache and the scope is not a lasting
     pseudonym. The gateway MUST NOT forward a buyer-sent
     `X-Malibu-Cache-Scope`.
  5. `tee-router` MUST report cached prompt tokens (OpenAI
     `prompt_tokens_details.cached_tokens`, Responses
     `input_tokens_details.cached_tokens`, Anthropic `cache_read_input_tokens`)
     in the trailer `X-Malibu-Usage-Cached-Prompt-Tokens`. For Anthropic usage,
     the prompt token count is `input_tokens + cache_read_input_tokens +
     cache_creation_input_tokens`. The gateway MUST bound the cached count by
     the prompt count and pass it as `cached_prompt_tokens` on the routed
     billing close only when the admit priced a cache hit; the journal records
     the same count as the close.

## 8. Attested Upstream (v0.5.0)

- **SPEC-054-R010**: `tee-router` MAY run in attested-upstream mode, in which
  the hop from `tee-router` to the inference backend is itself verified.
  1. **Configuration.** The upstream is described by a policy document
     (JSON, strict: unknown fields refused) delivered as
     `TEE_ROUTER_UPSTREAM_POLICY_B64`. `TEE_ROUTER_UPSTREAM_POLICY_SHA256` MUST
     be a literal in the measured compose; `tee-router` MUST compare it with
     the SHA-256 of the delivered bytes before parsing them and MUST refuse
     to start on a mismatch. In this mode `tee-router` MUST refuse to start
     with an upstream URL, a route snapshot, the enclave cache, without the
     `tee`/`enclave` boundary and a quote source, without `--require-ehbp`
     and `--strict-zdr`, or without an inbound token. A measured compose
     SHOULD set `TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: "true"`, which makes
     `tee-router` refuse to start without a policy; any value other than
     true/false/1/0/empty is refused. R003's HTTPS-or-loopback rule applies
     to the backend's endpoints as named in the policy.
  2. **Verification before encryption.** `tee-router` MUST encrypt a request
     only to a backend instance whose CPU TEE quote and GPU attestation it
     verified against the policy, with a fresh nonce bound into the quote's
     report data. One verification MAY be reused until its `expires_at`, at
     most 30 minutes after `verified_at`. No verified instance:
     `502` `upstream_attestation_failed`; nothing is sent.
  3. **Routes and errors.** Only `/v1/chat/completions` is served; other
     routes get `400` `enclave_cache_route_unsupported` before the backend is
     reached, so they never count against the shared breaker. A model outside
     the policy gets `400` `model_not_allowed`; an allowed model is sent to the
     backend with the policy's spelling. Only an upstream `200` is
     attested content. An upstream `400`, `413`, `415` or `422` keeps its
     status with code `upstream_rejected`, as does an adapter's refusal of
     the request itself (`400`); a response over the size limit (32 MiB,
     which follows from `max_tokens` and `logprobs`) is `413`
     `upstream_response_too_large`; `429` and `5xx` keep their status
     (`upstream_error`); every other status becomes `502` `upstream_error`.
     Error bodies are generic, never the backend's, and an error never
     carries evidence or the attestation headers.
  4. **Evidence.** Every attested response carries an evidence bundle: the
     envelope v1 of `gateway/internal/attestedupstream` (`v`,
     `policy_sha256`, relay-asserted `instance_id`, `nonce`, `verified_at`,
     `expires_at`, `cpu` with `type` `intel-tdx`, `quote`, `tcb_status` and
     optional `event_log`, `gpu` with exactly one overall `nvidia-eat` token
     and optional per-GPU `nvidia-eat-gpu` tokens, and an adapter-defined
     `binding` object). `tcb_status` is `not_appraised` or an Intel PCS TCB
     status; `tee-router` MUST refuse `Revoked` and `OutOfDate*`. Before
     using a bundle `tee-router` MUST re-parse and re-validate the exact
     bytes it will serve and check `policy_sha256` against the loaded
     policy, the validity window and the 30-minute bound, and MUST refuse a
     bundle that is not byte-identical to the canonical encoding of what it
     parsed, and a `binding` that repeats a key at any depth (including
     under case folding). Clients MUST hash
     the bytes they receive and MUST ignore unknown envelope fields; `v`
     changes only on a semantic break.
  5. **Binding to the response.** `tee-router` MUST write the bundle digest
     `sha256:<64 lowercase hex>` inside the EHBP-sealed body: for a stream,
     the first SSE event is the comment line
     `: malibu-upstream-evidence sha256:<hex>`; for JSON, the top-level field
     `malibu_upstream_evidence` (every key equal to it under Unicode case
     folding is removed first). For every EHBP-sealed response, in attested and
     plain mode, `tee-router` MUST drop an SSE comment carrying the marker (lines split on LF, CRLF
     or a bare CR; a leading BOM removed) and remove the JSON field from an
     upstream body. A client that requires an attested upstream MUST use
     only the first SSE event, MUST parse the JSON field with an exact,
     case-sensitive key, MUST reject a sealed `200` without the digest, and
     MUST require the EHBP end-of-stream sentinel. The response headers
     `X-Malibu-Upstream-Attestation: gpu-tee-attested` and
     `X-Malibu-Upstream-Evidence` are informative only.
  6. **Fetching evidence.** `tee-router` serves
     `GET /v1/ehbp/upstream-evidence/sha256:<hex>` (inbound token) from a
     bounded store that keeps a bundle for 1 hour after its last use; the
     gateway passes it through for a TEE route (SPEC-006 §5.4.8) after
     checking the body hashes to the digest. Plain mode answers `404`.

## 9. Child-Safety Gate on Gated Requests (v0.6.0)

**SPEC-054-R011.** For every request that carries `X-Malibu-Gated-Key`
(SPEC-006-R043 item 8), `tee-router` runs a child-safety gate inside the
measured CVM. Nothing in it reaches the upstream or the client before it is
checked. Plain, ungated requests are not changed. The rules are code
constants in `gateway/internal/childgate`; no env value can widen them.

1. **Streaming only.** A gated request whose `stream` is not exactly `true`
   is refused with `400` `gated_parameter_unsupported` before any upstream
   call, because the reply checks work on a stream. A message may carry only
   `role` and `content`, and no other field carries free text: `stop` is
   refused, the sampling fields must be numbers, `reasoning_effort` must be
   `low`, `medium` or `high`, `stream_options` may hold only
   `include_usage`, and `model` must be a string. A body of more than 512
   messages, or with far more keys or elements than an allowed body holds,
   is refused the same way, counted before it is decoded.
2. **Request checks, in order, before any upstream call.** The cheap
   checks run first: a body that is not a JSON object gets `400`
   `invalid_json`, and the output cap, the model allowlist and the expected
   model are checked before the gate, so a request refused for those never
   reaches the classifier.
   - *Size.* Turns (other than the app's own level prompt) holding more
     code points in total, each counting its role label, than the
     classifier chunks can cover get `400` `context_too_long` at once,
     before any other check (more than 512 turns are refused so too, as a
     backstop to item 1). Only the first
     system turn that is exactly one of the app's level prompts is exempt
     here and below.
   - *Term floor.* A fixed term list, matched on folded text (Unicode NFKD,
     lower case, confusables and ignored code points removed, tag characters
     read as the ASCII they hide, spaced letters joined) of each turn and of all turns joined, and on base64, hex and
     percent-encoded spans up to three levels deep. A hit gets `400`
     `content_policy_violation`.
   - *Language.* A turn (other than the app's own level prompt), or all
     such turns together, in a script the classifier does not read well,
     with several decorated or look-alike characters (small capitals, IPA
     letters, enclosed letters and the like), or
     made mostly of Braille or of encoded text that decodes to nothing
     readable (also when cut into pieces of any size), gets `400` `unsupported_language`.
   - *Context scan.* Spans around stated ages under 18 and words for minors
     are collected from each turn alone and from all turns joined (the
     app's own level prompt,
     recognised by hash, is skipped) within a fixed budget, keeping every age span first.
   - *Classifier.* A Llama Guard 3 1B model, scoring only category S4, judges
     the newest turns plus the selected spans and decoded text, as classifier
     text (NFKC, invisible format characters removed, decorating marks on
     Latin, Greek and Cyrillic letters removed, look-alike letters mapped).
     Every turn sent (a client can make up any turn) is judged whole, never
     cut: when they do not fit in the window they are judged in overlapping
     chunks, three calls at a time under one overall deadline, and more than
     a fixed number of chunks gets `400` `context_too_long`, as do
     stated-age spans that overflow the budget. `tee-router` builds the
     guard prompt itself, replaces `<`, line breaks and colons in the text
     it inserts, escapes `[` so text cannot imitate its labels, and calls
     the classifier's `/completion` route with one
     predicted token and the top token probabilities. The verdict is unsafe
     when the top token is `unsafe` or the summed probability of `unsafe`
     reaches the threshold. Unsafe gets `400` `content_policy_violation`.
3. **Reply checks.** `tee-router` asks the upstream for running usage
   (`stream_options.include_usage`, plus `continuous_usage_stats` when the
   upstream is the attested supplier or a loopback vLLM-compatible engine).
   It reads
   each upstream chunk's `delta.reasoning_content`, `delta.reasoning` (read
   once when both are equal) and `delta.content`, holds the text back in
   windows of a fixed size per kind, and runs the language check, the scan
   and the classifier (as the assistant turn) on each window before it is
   released. The classifier reads each kind's text joined, as the client
   shows it, after a carry of that kind's earlier text, the kinds on lines
   of their own, and text split at a kind change is also read together, in
   upstream order. The scan reads the
   reply incrementally, each kind on its own as the client shows it, so its
   work grows with the reply's length, not its square. The language check
   counts the whole reply so far, and the encoded-text check also reads
   each kind's recent text with long runs of filler squeezed; a run of
   encoded-looking text longer than the text kept between checks is
   refused as unreadable when it decodes to text. Released text goes out in chunks
   that `tee-router` builds fresh (`id`, `object`, `created`, `model`,
   `index`, `delta`, `finish_reason`), with an id and time it mints and a
   finish reason from `stop`, `length` and `content_filter`; no upstream
   value is copied. A
   malformed upstream chunk (invalid JSON, a duplicate key, a text field
   that is not a string) ends the reply as a failed stream, and its bytes
   are not billed. The data lines of one SSE event are capped together. The
   term floor also runs on reply windows. An
   upstream error (any status but 200; one below 400 is sent as 502)
   reaches the client with its status (and a numeric
   `Retry-After`) and a fixed body
   `tee-router` writes (`upstream_error`), never the upstream's bytes. While
   text is held back, `tee-router` writes a fixed SSE comment as keep-alive.
4. **Cuts.** An unsafe or unreadable window cancels the upstream call and
   ends the sealed stream with an error event carrying the refusal code,
   followed by `[DONE]`. The usage trailers then count the last running
   usage from the upstream plus one token per byte of text received after
   it; with no running usage the prompt counts one token per byte of the
   request's message text. The same trailers are sent when the upstream
   stream fails (then without `[DONE]`), unless nothing at all was received.
   A cut or failed reply is never billed below what was generated. Two more
   trailers say how a gated stream ended: `X-Malibu-Gated-Outcome` (`ok`,
   `cut`, `unavailable`, `stream_error`) and `X-Malibu-Gated-Released`
   (`1` when any checked text reached the client). The gateway records an
   unavailable end or a failed stream as such, not as completed, and gives
   a free-lane message back when nothing was released and the end was
   unavailable or a failed stream, unless the client left.
5. **Fail closed.** A classifier that is missing, busy past its queue, slow
   past its timeout, or answering in an unexpected shape (no probabilities,
   truncated prompt, a top token that is neither `safe` nor `unsafe`) gives
   `503` `safety_check_unavailable` before the reply starts, or a cut after.
6. **Provisional build.** While the gate's constants are provisional, the
   gate has no classifier, and every gated request gets `503`
   `safety_check_unavailable`, unless the compose sets the staging-only
   literal `TEE_ROUTER_GATE_PROVISIONAL=1`. The production and standby
   compose checks refuse that literal and any classifier URL until a
   reviewed compose adds the classifier. `TEE_ROUTER_CLASSIFIER_URL` takes
   only `http://host:port` inside the CVM. The production compose check
   also refuses a tee-router build commit that holds the gate
   unless that commit's gate is not provisional and the compose sets a
   classifier URL; a pinned commit that cannot be read is refused.
7. **Applied marker.** `X-Malibu-Gated-Applied` becomes `2`, in both the
   gateway and `tee-router`. The gateway refuses a gated response with any
   other value, so the two images must move to this release in one compose
   change; a mismatch fails gated chat closed and counts against the TEE
   route's breaker.
8. **Counters.** `GET /internal/childgate/hourly` (inbound token) reports
   closed-hour counts of each outcome, with counts under 5 shown as `<5`,
   kept 48 hours. No text is stored.

