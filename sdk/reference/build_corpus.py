#!/usr/bin/env python3
"""Rebuild sdk/test-vectors/tee-app-identity-corpus.json from a captured bundle.

Usage: build_corpus.py BUNDLE_JSON OHTTP_KEYS_BIN CAPTURED_AT_MS
The bundle is the public response of GET /v1/ehbp/attestation, the keys are the
public GET /.well-known/hpke-keys body (Accept: application/ohttp-keys) of the
same origin, fetched together; neither holds a secret.
"""
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "..", "test-vectors", "tee-app-identity-corpus.json")
WRONG96 = "00" * 48

def main() -> None:
    bundle = json.load(open(sys.argv[1]))
    keys = open(sys.argv[2], "rb").read()
    now_ms = int(sys.argv[3])
    malibu = {"preset": "malibu", "require_app_identity": True}
    cases = [
        {"name": "baseline", "policy": malibu, "mutations": [], "expect": {"valid": True, "app_identity_pinned": True}},
        {"name": "no_pins_valid_but_unpinned", "policy": {}, "mutations": [], "expect": {"valid": True, "app_identity_pinned": False}},
        {"name": "app_id_only_without_image_pins", "policy": {"expected_app_id": "@ref", "expected_key_provider_id": "@ref", "require_app_identity": True}, "mutations": [], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "wrong_expected_app_id", "policy": dict(malibu, expected_app_id="ab" * 20), "mutations": [], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "wrong_expected_key_provider", "policy": dict(malibu, expected_key_provider_id="ab" * 91), "mutations": [], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "wrong_image_mrtd", "policy": dict(malibu, expected_mrtd=WRONG96), "mutations": [], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "tampered_app_id_payload", "policy": malibu, "mutations": [{"op": "set_payload", "event": "app-id", "value": "ab" * 20}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "tampered_key_provider_payload", "policy": malibu, "mutations": [{"op": "set_payload", "event": "key-provider", "value": "7b226e616d65223a226b6d73222c226964223a22616222207d"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "renamed_app_id_event", "policy": malibu, "mutations": [{"op": "rename", "event": "app-id", "to": "app-idx"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "renamed_key_provider_event", "policy": malibu, "mutations": [{"op": "rename", "event": "key-provider", "to": "key-providerx"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "removed_app_id_event", "policy": malibu, "mutations": [{"op": "remove", "event": "app-id"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "swapped_rtmr3_events", "policy": malibu, "mutations": [{"op": "swap", "event": "app-id", "with": "compose-hash"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "renamed_unrelated_rtmr3_event", "policy": malibu, "mutations": [{"op": "rename", "event": "gpu-policy-hash", "to": "gpu-policy-hashx"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "rtmr3_event_type_changed", "policy": malibu, "mutations": [{"op": "set_event_type", "event": "system-ready", "value": 134217730}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "tampered_rtmr0_digest", "policy": malibu, "mutations": [{"op": "set_digest", "imr": 0, "index": 0, "value": "00" * 48}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "missing_event_log", "policy": malibu, "mutations": [{"op": "drop_event_log"}], "expect": {"valid": False, "app_identity_pinned": False}},
        {"name": "unpinned_policy_ignores_event_log_damage", "policy": {}, "mutations": [{"op": "drop_event_log"}], "expect": {"valid": True, "app_identity_pinned": False}},
    ]
    corpus = {
        "_comment": "Shared app-identity cases (see sdk/reference/APP-IDENTITY.md). Real production bundle; '@ref' means the reference value for that field (app.app_id or app.key_provider_id). Mutations apply to the first RTMR3 (imr 3) event_log entry whose event equals 'event' (ops set_payload, rename, remove, swap, set_event_type), except set_digest, which applies to the index-th entry (0-based) whose imr equals 'imr'; drop_event_log removes the field. Rebuild with sdk/reference/build_corpus.py.",
        "now_ms": now_ms,
        "ohttp_keys_hex": keys.hex(),
        "bundle": bundle,
        "cases": cases,
    }
    with open(OUT, "w") as f:
        json.dump(corpus, f, indent=1)
        f.write("\n")

if __name__ == "__main__":
    main()
