# SPEC-054 - EHBP Encrypted Inference Transport

**Version:** 0.2.0
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2696

- **Authority Domain**: `ehbp-encrypted-inference`
- **Depends On**: `SPEC-001`, `SPEC-002`, `SPEC-005`, `SPEC-006`

## 1. Scope and Trust Model

SPEC-054 defines the Encrypted HTTP Body Protocol (EHBP) wire format, key
discovery endpoints, WebSocket relay encoding (`ehbp-v1`), admission/billing
invariants, and client behavior for encrypting OpenAI-compatible inference
request and response bodies between a buyer client and either:

1. An Apple Silicon provider (`boundary: "provider"`), or
2. A dedicated `tee-router` proxy (`boundary: "proxy"`, or `"enclave"` only when
   explicitly deployed inside a hardware TEE).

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

- **SPEC-054-R006**: A verifier MUST report `quote_signature_verified: true`
  only when all of the following hold for an Intel TDX v4 or v5 quote with
  ECDSA-256-with-P-256 attestation keys and embedded certification data
  (type 6 containing a type 5 PEM PCK chain):
  1. The PCK chain is exactly PCK leaf (`Intel SGX PCK Certificate`, carrying
     the SGX extension `1.2.840.113741.1.13.1`, not a CA, P-256 key) and an
     `Intel SGX PCK Platform CA` or `Intel SGX PCK Processor CA` (a CA),
     optionally followed by a byte-identical copy of the pinned root; it
     verifies to the pinned root with every certificate inside its validity
     window, no unknown critical extension, and ECDSA-SHA256 signatures.
  2. The QE report signature verifies under the PCK leaf key, and the QE
     report matches Intel's TD Quoting Enclave identity (`TD_QE`): MRSIGNER
     `dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5`,
     ISVPRODID `2`, ATTRIBUTES under mask
     `fbffffffffffffff0000000000000000` equal to
     `11000000000000000000000000000000`, MISCSELECT `0`, and ISVSVN at least
     `4`.
  3. QE `report_data[0:32]` equals `SHA256(attestation_key || qe_auth_data)`
     and `report_data[32:64]` is zero.
  4. The quote signature over the quote header and TD report body (including
     the v5 body descriptor) verifies under the attestation key.
  5. The TD is not a debug TD (`TDATTRIBUTES` bit 0 clear) and
     `SEAMATTRIBUTES` is zero.
  6. Nothing other than zero padding follows the signature data.

  The EHBP key binding MUST be checked against the `report_data` of the
  DCAP-verified quote. Measurement pins (MRTD, RTMR0-3) MUST fail unless the
  quote is DCAP-verified. Verifiers MUST fail closed by default when a quote
  is checked and DCAP verification fails; an explicit opt-out MAY record the
  failure as an advisory check. TCB level (Intel PCS TCB Info / FMSPC), QE
  Identity TCB levels beyond the ISVSVN floor, and PCK CRL revocation are not
  evaluated offline and MUST be reported as `tcb_status: "not_evaluated"`. The
  Go and JavaScript verifiers MUST agree on the shared vector manifest
  `verify/internal/tee/testdata/dcap/vectors.json`.
