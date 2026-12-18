# Changelog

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
