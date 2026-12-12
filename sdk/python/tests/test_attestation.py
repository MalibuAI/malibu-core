from __future__ import annotations

import dataclasses
import datetime
import json
import struct
from pathlib import Path

import pytest

from malibu_sdk import (
    INTEL_SGX_ROOT_CA_SHA256,
    MALIBU_TEE_IMAGE_PINS,
    AttestationPolicy,
    EHBPErrorCode,
    MalibuEHBPError,
    verify_attestation_bundle,
    verify_dcap_quote,
)

REPO_ROOT = Path(__file__).resolve().parents[3]
VECTORS = json.loads((REPO_ROOT / "sdk" / "test-vectors" / "ehbp-vectors.json").read_text("utf-8"))
OHTTP_KEYS = bytes.fromhex(VECTORS["key_config"]["ohttp_keys_hex"])

DCAP_DIR = REPO_ROOT / "verify" / "internal" / "tee" / "testdata" / "dcap"
REAL_V4_RAW = bytes.fromhex("".join((DCAP_DIR / "tdx_v4_quote.dat.hex").read_text("utf-8").split()))
REAL_V5_RAW = bytes.fromhex("".join((DCAP_DIR / "tdx_v5_quote.dat.hex").read_text("utf-8").split()))
_v4_sig_len = struct.unpack_from("<I", REAL_V4_RAW, 48 + 584)[0]
REAL_V4_TRIMMED = REAL_V4_RAW[: 48 + 584 + 4 + _v4_sig_len]
VECTOR_NOW = datetime.datetime(2026, 12, 10, 0, 0, 0, tzinfo=datetime.timezone.utc)


def test_real_intel_tdx_v4_and_v5_dcap_quotes_verify() -> None:
    v4 = verify_dcap_quote(REAL_V4_TRIMMED, VECTOR_NOW)
    assert v4.version == 4
    assert v4.root_sha256 == INTEL_SGX_ROOT_CA_SHA256
    assert len(v4.report_data) == 64
    assert len(v4.measurements.mrtd) == 96

    v5 = verify_dcap_quote(REAL_V5_RAW, VECTOR_NOW)
    assert v5.version == 5
    assert v5.root_sha256 == INTEL_SGX_ROOT_CA_SHA256


def test_tampered_real_tdx_quote_signature_rejected() -> None:
    tampered = bytearray(REAL_V4_TRIMMED)
    tampered[636] ^= 0x01
    with pytest.raises(MalibuEHBPError) as exc_info:
        verify_dcap_quote(bytes(tampered), VECTOR_NOW)
    assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED


def test_unsigned_forged_quote_fails_closed() -> None:
    res = verify_attestation_bundle(
        OHTTP_KEYS,
        VECTORS["tdx_attestation"]["bundle"],
        AttestationPolicy(now=VECTOR_NOW),
    )
    assert not res.valid
    assert not res.quote_signature_verified
    assert res.measurements is None


def test_real_dcap_quote_with_mismatched_key_fails_closed() -> None:
    v4 = verify_dcap_quote(REAL_V4_TRIMMED, VECTOR_NOW)
    bundle = {
        "key_id": VECTORS["key_config"]["fingerprint"],
        "ohttp_keys_sha256": VECTORS["key_config"]["ohttp_keys_sha256"],
        "report_data_hex": v4.report_data.hex(),
        "boundary": "tee",
        "ram_only_key": True,
        "attested": True,
        "quote": REAL_V4_TRIMMED.hex(),
    }
    res = verify_attestation_bundle(OHTTP_KEYS, bundle, AttestationPolicy(now=VECTOR_NOW))
    assert not res.valid
    assert not res.quote_signature_verified
    assert any("report_data[0:32]" in r for r in res.reasons)


def test_require_measurement_pins_rejects_confinement_hash_only() -> None:
    res = verify_attestation_bundle(
        OHTTP_KEYS,
        VECTORS["tdx_attestation"]["bundle"],
        AttestationPolicy(
            expected_confinement_hash=VECTORS["tdx_attestation"]["bundle"]["confinement_hash"],
            require_measurement_pins=True,
            now=VECTOR_NOW,
        ),
    )
    assert not res.valid
    assert not res.code_identity_pinned
    assert any("require_measurement_pins" in r for r in res.reasons)


LIVE = VECTORS["live_gateway_attestation"]
LIVE_KEYS = bytes.fromhex(LIVE["ohttp_keys_hex"])
LIVE_NOW = datetime.datetime.fromisoformat(LIVE["captured_at"].replace("Z", "+00:00"))


def _live(policy: AttestationPolicy):
    return verify_attestation_bundle(LIVE_KEYS, LIVE["bundle"], dataclasses.replace(policy, now=LIVE_NOW))


def test_unpinned_default_verifies_hardware_and_key_binding_only() -> None:
    res = _live(AttestationPolicy())
    assert res.valid and res.quote_signature_verified
    assert not res.code_identity_pinned


def test_image_pins_match_the_live_gateway_but_are_not_code_identity() -> None:
    res = _live(MALIBU_TEE_IMAGE_PINS)
    assert res.valid and not res.code_identity_pinned
    strict = _live(dataclasses.replace(MALIBU_TEE_IMAGE_PINS, require_measurement_pins=True))
    assert not strict.valid
    assert any("MRTD and RTMR0-3" in r for r in strict.reasons), strict.reasons


def test_all_five_registers_pin_code_identity() -> None:
    rtmr3 = _live(AttestationPolicy()).measurements.rtmr3
    res = _live(dataclasses.replace(MALIBU_TEE_IMAGE_PINS, expected_rtmr3=rtmr3, require_measurement_pins=True))
    assert list(res.reasons) == []
    assert res.valid and res.code_identity_pinned


def test_mismatched_or_empty_pins_fail_closed() -> None:
    res = _live(dataclasses.replace(MALIBU_TEE_IMAGE_PINS, expected_rtmr1="00" * 48))
    assert not res.valid and any(r.startswith("rtmr1 does not match") for r in res.reasons)
    for policy in (
        AttestationPolicy(expected_mrtd=""),
        AttestationPolicy(expected_rtmr=["", "", ""]),
        AttestationPolicy(expected_confinement_hash=""),
    ):
        assert not _live(policy).valid, policy
