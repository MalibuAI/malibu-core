# Changelog

## 1.2.0

The first `malibu-verify` release published from MalibuAI/malibu-core
(tag `verify-v1.2.0`).

- `tee`: Intel DCAP verification of the TDX quote (quote signature, QE
  identity, PCK chain to the pinned Intel SGX root CA, TD policy), key binding
  and RAM-only key.
- `tee --require-app-identity`, `--expected-app-id`,
  `--expected-key-provider-id`: replay the RTMR3 event log and pin Malibu's
  app identity (MRTD, RTMR0-2, app-id, KMS key-provider id). Rule:
  `sdk/reference/APP-IDENTITY.md`.
- `tee`: model-weight (dm-verity) hash pins.
- Catalog v2: multi-format artifacts and multi-variant checks.
- Builds as `malibu-verify` as well as `macprovider-verify`.

## 1.1.1

- Default coordinator for `--provider-id` lookups is
  `https://coordinator.malibu.tech`, and current v0.3 buyer receipts
  (`model_hash` present) are accepted.
