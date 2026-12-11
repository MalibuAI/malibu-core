from __future__ import annotations

import json
from pathlib import Path

from malibu_sdk.attestation import AttestationPolicy, verify_attestation_bundle

VECTORS = json.loads(
    (Path(__file__).resolve().parents[2] / "test-vectors" / "ehbp-vectors.json").read_text("utf-8")
)
OHTTP_KEYS = bytes.fromhex(VECTORS["key_config"]["ohttp_keys_hex"])


def test_valid_tdx_attestation_with_pins() -> None:
    bundle = VECTORS["tdx_attestation"]["bundle"]
    res = verify_attestation_bundle(
        OHTTP_KEYS,
        bundle,
        AttestationPolicy(
            expected_confinement_hash=bundle["confinement_hash"],
            expected_mrtd=VECTORS["tdx_attestation"]["mrtd"],
            expected_rtmr0=VECTORS["tdx_attestation"]["rtmr0"],
            expected_rtmr1=VECTORS["tdx_attestation"]["rtmr1"],
            expected_rtmr2=VECTORS["tdx_attestation"]["rtmr2"],
            expected_rtmr3=VECTORS["tdx_attestation"]["rtmr3"],
        ),
    )
    assert res.valid, f"unexpected failure: {res.reasons}"
    assert res.quote_version == 4
    assert res.measurements is not None
    assert res.measurements.mrtd == VECTORS["tdx_attestation"]["mrtd"]


def test_key_hash_mismatch_fails_closed() -> None:
    wrong = bytearray(OHTTP_KEYS)
    wrong[10] ^= 0xFF
    res = verify_attestation_bundle(bytes(wrong), VECTORS["tdx_attestation"]["bundle"])
    assert not res.valid
    assert any("ohttp_keys_sha256" in r for r in res.reasons)


def test_quote_report_data_mismatch_fails_closed() -> None:
    q = bytearray.fromhex(VECTORS["tdx_attestation"]["quote_hex"])
    q[48 + 520] ^= 0x01
    bundle = {**VECTORS["tdx_attestation"]["bundle"], "quote": q.hex()}
    res = verify_attestation_bundle(OHTTP_KEYS, bundle)
    assert not res.valid
    assert any("embedded report_data" in r for r in res.reasons)


def test_debug_td_fails_closed() -> None:
    q = bytearray.fromhex(VECTORS["tdx_attestation"]["quote_hex"])
    q[48 + 120] |= 0x01
    bundle = {**VECTORS["tdx_attestation"]["bundle"], "quote": q.hex()}
    res = verify_attestation_bundle(OHTTP_KEYS, bundle)
    assert not res.valid
    assert any("debug mode" in r for r in res.reasons)


def test_migratable_td_fails_closed() -> None:
    q = bytearray.fromhex(VECTORS["tdx_attestation"]["quote_hex"])
    q[48 + 123] |= 0x20
    bundle = {**VECTORS["tdx_attestation"]["bundle"], "quote": q.hex()}
    res = verify_attestation_bundle(OHTTP_KEYS, bundle)
    assert not res.valid
    assert any("migratable" in r for r in res.reasons)


def test_mrtd_pin_mismatch_fails_closed() -> None:
    res = verify_attestation_bundle(
        OHTTP_KEYS,
        VECTORS["tdx_attestation"]["bundle"],
        AttestationPolicy(expected_mrtd="ff" * 48),
    )
    assert not res.valid
    assert any("mrtd" in r for r in res.reasons)


def test_ram_only_key_false_fails_closed() -> None:
    bundle = {**VECTORS["tdx_attestation"]["bundle"], "ram_only_key": False}
    res = verify_attestation_bundle(OHTTP_KEYS, bundle)
    assert not res.valid
    assert any("ram_only_key" in r for r in res.reasons)
