"""App identity (sdk/reference/APP-IDENTITY.md); mirrors sdk/js/test/app-identity.test.ts."""

from __future__ import annotations

import dataclasses
import datetime
import hashlib
import json
import struct
from pathlib import Path
from typing import Any

import pytest

from malibu_sdk import (
    MALIBU_TEE_APP_IDENTITY,
    MALIBU_TEE_IMAGES,
    MALIBU_TEE_IMAGE_PINS,
    AttestationPolicy,
    ImagePin,
    TDXMeasurements,
    parse_key_provider_payload,
    verify_attestation_bundle,
    verify_event_log,
)

REPO_ROOT = Path(__file__).resolve().parents[3]
REFERENCE = json.loads((REPO_ROOT / "sdk" / "reference" / "malibu-tee-reference.json").read_text("utf-8"))
CORPUS = json.loads((REPO_ROOT / "sdk" / "test-vectors" / "tee-app-identity-corpus.json").read_text("utf-8"))
KMS_PIN = (REPO_ROOT / "deploy" / "tee" / "kms-key-provider-id.txt").read_text("utf-8").strip()


def _apply_mutations(bundle: dict[str, Any], mutations: list[dict[str, Any]]) -> dict[str, Any]:
    out = dict(bundle)
    for m in mutations:
        if m["op"] == "drop_event_log":
            out.pop("event_log", None)
            continue
        entries = json.loads(out["event_log"])
        if m["op"] == "set_digest":
            hits = [e for e in entries if e.get("imr") == m["imr"]]
            assert m["index"] < len(hits), "corpus set_digest targets a missing entry"
            hits[m["index"]]["digest"] = m["value"]
            out["event_log"] = json.dumps(entries)
            continue

        def find(name: str) -> int:
            for idx, e in enumerate(entries):
                if e.get("imr") == 3 and e.get("event") == name:
                    return idx
            return -1

        i = find(m["event"])
        assert i >= 0, f"corpus mutation targets missing event {m['event']}"
        if m["op"] == "set_payload":
            entries[i]["event_payload"] = m["value"]
        elif m["op"] == "rename":
            entries[i]["event"] = m["to"]
        elif m["op"] == "set_event_type":
            entries[i]["event_type"] = m["value"]
        elif m["op"] == "remove":
            del entries[i]
        elif m["op"] == "swap":
            j = find(m["with"])
            entries[i], entries[j] = entries[j], entries[i]
        else:
            pytest.fail(f"unknown corpus op {m['op']}")
        out["event_log"] = json.dumps(entries)
    return out


def _corpus_policy(p: dict[str, Any], now_ms: int) -> AttestationPolicy:
    base = MALIBU_TEE_APP_IDENTITY if p.get("preset") == "malibu" else AttestationPolicy()

    def ref(v: str, field: str) -> str:
        return REFERENCE["app"][field] if v == "@ref" else v

    changes: dict[str, Any] = {
        "now": datetime.datetime.fromtimestamp(now_ms / 1000, tz=datetime.timezone.utc),
    }
    if "expected_app_id" in p:
        changes["expected_app_id"] = ref(p["expected_app_id"], "app_id")
    if "expected_key_provider_id" in p:
        changes["expected_key_provider_id"] = ref(p["expected_key_provider_id"], "key_provider_id")
    if "expected_mrtd" in p:
        changes["expected_mrtd"] = p["expected_mrtd"]
    if "require_app_identity" in p:
        changes["require_app_identity"] = p["require_app_identity"]
    return dataclasses.replace(base, **changes)


def test_constants_equal_reference_file_and_deploy_kms_pin() -> None:
    expected_images = tuple(
        ImagePin(mrtd=im["mrtd"], rtmr0=im["rtmr0"], rtmr1=im["rtmr1"], rtmr2=im["rtmr2"])
        for im in REFERENCE["images"]
    )
    assert len(MALIBU_TEE_IMAGES) == len(REFERENCE["images"])
    assert MALIBU_TEE_IMAGES == expected_images
    assert MALIBU_TEE_IMAGE_PINS.expected_images == expected_images
    assert MALIBU_TEE_IMAGE_PINS.expected_mrtd is None
    assert MALIBU_TEE_IMAGE_PINS.expected_rtmr0 is None
    assert MALIBU_TEE_IMAGE_PINS.expected_rtmr1 is None
    assert MALIBU_TEE_IMAGE_PINS.expected_rtmr2 is None
    assert MALIBU_TEE_APP_IDENTITY.expected_images == expected_images
    assert MALIBU_TEE_APP_IDENTITY.expected_mrtd is None
    assert MALIBU_TEE_APP_IDENTITY.expected_rtmr0 is None
    assert MALIBU_TEE_APP_IDENTITY.expected_rtmr1 is None
    assert MALIBU_TEE_APP_IDENTITY.expected_rtmr2 is None
    assert MALIBU_TEE_APP_IDENTITY.expected_rtmr3 is None
    assert MALIBU_TEE_APP_IDENTITY.expected_app_id == REFERENCE["app"]["app_id"]
    assert MALIBU_TEE_APP_IDENTITY.expected_key_provider_id == REFERENCE["app"]["key_provider_id"]
    assert REFERENCE["app"]["key_provider_id"] == KMS_PIN
    assert MALIBU_TEE_APP_IDENTITY.require_app_identity is True


def test_multi_image_tuple_matching_and_precedence() -> None:
    keys = bytes.fromhex(CORPUS["ohttp_keys_hex"])
    now = datetime.datetime.fromtimestamp(CORPUS["now_ms"] / 1000, tz=datetime.timezone.utc)
    img0 = MALIBU_TEE_IMAGES[0]
    alt = ImagePin(mrtd="11" * 48, rtmr0="22" * 48, rtmr1=img0.rtmr1, rtmr2=img0.rtmr2)

    # Matching tuple at non-zero index passes.
    res = verify_attestation_bundle(
        keys,
        CORPUS["bundle"],
        dataclasses.replace(MALIBU_TEE_APP_IDENTITY, expected_images=(alt, img0), now=now),
    )
    assert res.valid and res.app_identity_pinned, res.reasons

    # Hybrid cross-image tuples, empty lists, and malformed entries (including
    # non-string fields) fail closed without raising.
    hybrid_a = dataclasses.replace(img0, rtmr0=alt.rtmr0)
    hybrid_b = dataclasses.replace(img0, mrtd=alt.mrtd)
    for bad_images in (
        (hybrid_a, hybrid_b),
        (),
        (img0, dataclasses.replace(alt, rtmr2="abcd")),
        (img0, dataclasses.replace(alt, rtmr2=None)),  # type: ignore[arg-type]
        (img0, dataclasses.replace(alt, rtmr2=123)),  # type: ignore[arg-type]
    ):
        res = verify_attestation_bundle(
            keys,
            CORPUS["bundle"],
            dataclasses.replace(MALIBU_TEE_APP_IDENTITY, expected_images=bad_images, now=now),
        )
        assert not res.valid and not res.app_identity_pinned, (bad_images, res.reasons)

    # Strict AND: expected_images cannot bypass an explicit single-register override.
    res = verify_attestation_bundle(
        keys,
        CORPUS["bundle"],
        dataclasses.replace(MALIBU_TEE_APP_IDENTITY, expected_rtmr0="33" * 48, now=now),
    )
    assert not res.valid and not res.app_identity_pinned and not res.code_identity_pinned
    assert any(r.startswith("rtmr0 does not match") for r in res.reasons), res.reasons


@pytest.mark.parametrize("case", CORPUS["cases"], ids=[c["name"] for c in CORPUS["cases"]])
def test_shared_corpus(case: dict[str, Any]) -> None:
    keys = bytes.fromhex(CORPUS["ohttp_keys_hex"])
    bundle = _apply_mutations(CORPUS["bundle"], case["mutations"])
    res = verify_attestation_bundle(keys, bundle, _corpus_policy(case["policy"], CORPUS["now_ms"]))
    assert res.valid is case["expect"]["valid"], f"valid; reasons: {'; '.join(res.reasons)}"
    assert res.app_identity_pinned is case["expect"]["app_identity_pinned"], "app_identity_pinned"
    if case["name"] == "baseline":
        assert res.app_id == REFERENCE["app"]["app_id"]
        assert res.key_provider_id == REFERENCE["app"]["key_provider_id"]
        assert res.code_identity_pinned is False, "app identity never claims exact code identity"


_EVENT_TYPE = 134217729


def _digest_for(name: str, payload_hex: str, event_type: int = _EVENT_TYPE) -> bytes:
    return hashlib.sha384(
        struct.pack("<I", event_type) + b":" + name.encode("utf-8") + b":" + bytes.fromhex(payload_hex)
    ).digest()


def _synthetic_log(events: list[tuple[str, str]]) -> tuple[str, TDXMeasurements]:
    zero = b"\x00" * 48
    r3 = zero
    entries: list[dict[str, Any]] = []
    for name, payload in events:
        d = _digest_for(name, payload)
        r3 = hashlib.sha384(r3 + d).digest()
        entries.append({"imr": 3, "event_type": _EVENT_TYPE, "digest": d.hex(), "event": name, "event_payload": payload})
    others: list[bytes] = [b"", b"", b""]
    for i in range(3):
        d = hashlib.sha384(f"boot-{i}".encode()).digest()
        entries.insert(0, {"imr": 2 - i, "event_type": 1, "digest": d.hex(), "event": "", "event_payload": ""})
        others[2 - i] = hashlib.sha384(zero + d).digest()
    m = TDXMeasurements(
        mrtd="aa" * 48,
        rtmr0=others[0].hex(),
        rtmr1=others[1].hex(),
        rtmr2=others[2].hex(),
        rtmr3=r3.hex(),
        mrconfigid="00" * 48,
        mrowner="00" * 48,
        mrownerconfig="00" * 48,
    )
    return json.dumps(entries), m


def _kp(key_id: str) -> str:
    return json.dumps({"name": "kms", "id": key_id}, separators=(",", ":")).encode("utf-8").hex()


KP = _kp("abcd")
COMPOSE = "11" * 32
APP = "22" * 20


def test_exactly_once_accepts_one_of_each() -> None:
    log, m = _synthetic_log([("app-id", APP), ("compose-hash", COMPOSE), ("key-provider", KP)])
    ev = verify_event_log(log, m)
    assert ev.app_identity_events_verified is True
    assert ev.app_id == APP
    assert ev.key_provider_id == "abcd"


def test_exactly_once_rejects_second_app_id_with_valid_digest() -> None:
    log, m = _synthetic_log(
        [("app-id", APP), ("compose-hash", COMPOSE), ("key-provider", KP), ("app-id", "33" * 20)]
    )
    ev = verify_event_log(log, m)
    assert ev.verified is True, "replay itself is fine"
    assert ev.app_identity_events_verified is False
    assert ev.app_id == ""


def test_exactly_once_rejects_second_key_provider() -> None:
    log, m = _synthetic_log(
        [("app-id", APP), ("compose-hash", COMPOSE), ("key-provider", KP), ("key-provider", _kp("ef01"))]
    )
    ev = verify_event_log(log, m)
    assert ev.app_identity_events_verified is False
    assert ev.key_provider_id == ""


def test_exactly_once_rejects_missing_key_provider() -> None:
    log, m = _synthetic_log([("app-id", APP), ("compose-hash", COMPOSE)])
    ev = verify_event_log(log, m)
    assert ev.verified is True
    assert ev.app_identity_events_verified is False


def test_relabelling_rejects_renamed_os_app_id_plus_forged_appended_one() -> None:
    # What an attacker on the reference image could serve: genuine events renamed,
    # forged identity events appended after boot. Digests of the renamed entries no
    # longer match their names, so the whole replay fails.
    log, m = _synthetic_log(
        [
            ("app-id", APP),
            ("compose-hash", COMPOSE),
            ("key-provider", KP),
            ("app-id", "33" * 20),
            ("key-provider", _kp("ef01")),
        ]
    )
    entries = json.loads(log)
    first_app = next(i for i, e in enumerate(entries) if e["event"] == "app-id")
    first_kp = next(i for i, e in enumerate(entries) if e["event"] == "key-provider")
    entries[first_app]["event"] = "renamed-app-id"
    entries[first_kp]["event"] = "renamed-key-provider"
    ev = verify_event_log(json.dumps(entries), m)
    assert ev.verified is False
    assert ev.app_identity_events_verified is False
    assert ev.app_id == ""
    assert any("RTMR3 digest does not match" in r for r in ev.reasons)


def test_relabelling_rejects_rtmr3_entry_with_another_event_type() -> None:
    log, m = _synthetic_log([("app-id", APP), ("compose-hash", COMPOSE), ("key-provider", KP)])
    entries = json.loads(log)
    entries[-1]["event_type"] = 1
    ev = verify_event_log(json.dumps(entries), m)
    assert ev.verified is False


def test_parse_key_provider_payload() -> None:
    def enc(v: Any) -> str:
        return json.dumps(v, separators=(",", ":")).encode("utf-8").hex()

    assert parse_key_provider_payload(enc({"name": "kms", "id": "00ff"})) == "00ff"
    assert parse_key_provider_payload(enc({"name": "local", "id": "00ff"})) == ""
    assert parse_key_provider_payload(enc({"name": "kms", "id": "00FF"})) == ""
    assert parse_key_provider_payload(enc({"name": "kms", "id": "0"})) == ""
    assert parse_key_provider_payload(enc(["kms", "00ff"])) == ""
    assert parse_key_provider_payload("zz") == ""
    assert parse_key_provider_payload("ff") == ""


def test_lone_surrogate_event_name_fails_closed_without_raising():
    import json as _json
    from malibu_sdk.event_log import verify_event_log as _v

    zero = "00" * 48
    log = _json.dumps([{"imr": 3, "event_type": 134217729, "digest": "11" * 48, "event": "\ud800", "event_payload": ""}])
    res = _v(log, type("M", (), {"rtmr0": zero, "rtmr1": zero, "rtmr2": zero, "rtmr3": zero})())
    assert res.verified is False
