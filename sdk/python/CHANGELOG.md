# Changelog

## Unreleased

- **Multi-image tuple pinning (`ImagePin`, `MALIBU_TEE_IMAGES`).**
  `MALIBU_TEE_IMAGE_PINS` and `MALIBU_TEE_APP_IDENTITY` now match any complete
  4-register tuple (`mrtd`, `rtmr0-2`) in `MALIBU_TEE_IMAGES` (synced with
  `sdk/reference/malibu-tee-reference.json`, including `tdx.small` and
  `tdx.medium`).
- **Breaking value change:** `MALIBU_TEE_IMAGE_PINS` and
  `MALIBU_TEE_APP_IDENTITY` leave the single-register fields (`expected_mrtd`,
  `expected_rtmr0-2`) unset (`None`) so explicit caller overrides combine via
  strict AND instead of being bypassed. Read `MALIBU_TEE_IMAGES[0]` for the
  primary single-image register values.
- **Behaviour change:** the key manager now sends `keys_query` (for example
  `model=...`) on the attestation request as well as the key request, so the
  verified quote belongs to the same route as the key.

## 0.1.0

First release on PyPI.

- Drop-in EHBP (RFC 9458) encrypted inference for the OpenAI and Anthropic
  Python SDKs, with Intel TDX DCAP attestation and key binding.
- `MALIBU_TEE_IMAGE_PINS` and measurement pins (MRTD, RTMR0-3) for code
  identity.
- App identity pin: `MALIBU_TEE_APP_IDENTITY`, `expected_app_id`,
  `expected_key_provider_id`, `require_app_identity`, and
  `verify_event_log`. Rule:
  [`sdk/reference/APP-IDENTITY.md`](https://github.com/MalibuAI/malibu-core/blob/main/sdk/reference/APP-IDENTITY.md).
