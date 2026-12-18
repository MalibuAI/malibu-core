# Changelog

## Unreleased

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
