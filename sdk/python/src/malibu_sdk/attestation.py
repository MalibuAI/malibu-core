"""Intel TDX v4/v5 quote structure and /v1/ehbp/attestation binding verification."""

from __future__ import annotations

import hashlib
import hmac
import re
import struct
from dataclasses import dataclass
from typing import Any

from .errors import EHBPErrorCode, MalibuEHBPError

REPORT_DATA_SIZE = 64
MEASUREMENT_BYTES = 48
MEASUREMENT_HEX_LENGTH = 96
MAX_ATTESTATION_BYTES = 512 * 1024
MAX_QUOTE_BYTES = 64 * 1024

_TDX_HEADER_SIZE = 48
_TDX_V5_BODY_DESC_SIZE = 6
_TDX_BODY_MIN_SIZE = 584
_TDX_ATT_KEY_TYPE_ECDSA_P256 = 2
_TDX_TEE_TYPE = 0x00000081

_TDX_MRSIGNERSEAM_OFFSET = 64
_TDX_SEAMATTR_OFFSET = 112
_TDX_TDATTR_OFFSET = 120
_TDX_MRTD_OFFSET = 136
_TDX_MRCONFIGID_OFFSET = 184
_TDX_MROWNER_OFFSET = 232
_TDX_MROWNERCFG_OFFSET = 280
_TDX_RTMR0_OFFSET = 328
_TDX_REPORT_DATA_OFFSET = 520

_TDX_TDATTR_DEBUG = 0x01
_TDX_TDATTR_TUD_RESERVED = 0xFE
_TDX_TDATTR_MIGRATABLE = 0x20

_INTEL_QE_VENDOR_ID = bytes.fromhex("939a7233f79c4ca9940a0db3957f0607")
_HEX_RE = re.compile(r"^[0-9a-f]+$")


def _hex_to_bytes(val: Any) -> bytes | None:
    if not isinstance(val, str):
        return None
    clean = val.strip(" \t\r\n").lower()
    if not clean or len(clean) % 2 != 0 or not _HEX_RE.match(clean):
        return None
    return bytes.fromhex(clean)


def _is_all_zero(data: bytes) -> bool:
    return hmac.compare_digest(data, b"\x00" * len(data))


@dataclass(frozen=True)
class TDXMeasurements:
    mrtd: str
    rtmr0: str
    rtmr1: str
    rtmr2: str
    rtmr3: str
    mrconfigid: str
    mrowner: str
    mrownerconfig: str


@dataclass(frozen=True)
class ParsedTDXQuote:
    version: int
    report_data: bytes
    measurements: TDXMeasurements


@dataclass(frozen=True)
class AttestationPolicy:
    """Optional pinning policy for /v1/ehbp/attestation verification."""

    expected_confinement_hash: str | None = None
    expected_mrtd: str | None = None
    expected_rtmr0: str | None = None
    expected_rtmr1: str | None = None
    expected_rtmr2: str | None = None
    expected_rtmr3: str | None = None
    expected_rtmr: tuple[str | None, ...] | list[str | None] | None = None
    require_ram_only_key: bool = True


@dataclass(frozen=True)
class AttestationVerificationResult:
    valid: bool
    key_id: str
    ohttp_keys_sha256: str
    report_data_hex: str
    confinement_hash: str
    boundary: str
    ram_only_key: bool
    attested: bool
    quote_version: int | None
    measurements: TDXMeasurements | None
    reasons: tuple[str, ...]


def parse_tdx_quote(raw: bytes) -> ParsedTDXQuote:
    """Parse Intel TDX v4/v5 quote structure, enforce TD policy, and extract report_data + measurements."""
    if len(raw) < _TDX_HEADER_SIZE + _TDX_BODY_MIN_SIZE + 4:
        raise MalibuEHBPError(EHBPErrorCode.ATTESTATION_FAILED, "TDX quote is too short")
    if len(raw) > MAX_QUOTE_BYTES:
        raise MalibuEHBPError(EHBPErrorCode.ATTESTATION_FAILED, "TDX quote exceeds maximum size")

    version, att_key_type, tee_type = struct.unpack_from("<HHI", raw, 0)
    if version not in (4, 5):
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            f"unsupported TDX quote version: {version}",
        )
    if att_key_type != _TDX_ATT_KEY_TYPE_ECDSA_P256:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            f"unsupported TDX attestation key type: {att_key_type}",
        )
    if tee_type != _TDX_TEE_TYPE:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            f"quote TEE type is not Intel TDX: 0x{tee_type:x}",
        )
    qe_vendor_id = raw[12:28]
    if not hmac.compare_digest(qe_vendor_id, _INTEL_QE_VENDOR_ID):
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "quote QE vendor ID is not Intel"
        )

    if version == 4:
        body_offset = _TDX_HEADER_SIZE
        body_size = _TDX_BODY_MIN_SIZE
    else:
        body_type, body_size = struct.unpack_from("<HI", raw, _TDX_HEADER_SIZE)
        if body_type not in (2, 3):
            raise MalibuEHBPError(
                EHBPErrorCode.ATTESTATION_FAILED,
                f"unsupported TDX v5 body type: {body_type}",
            )
        if body_size < _TDX_BODY_MIN_SIZE:
            raise MalibuEHBPError(
                EHBPErrorCode.ATTESTATION_FAILED,
                f"TDX v5 body size too small: {body_size}",
            )
        body_offset = _TDX_HEADER_SIZE + _TDX_V5_BODY_DESC_SIZE

    if body_offset + body_size + 4 > len(raw):
        raise MalibuEHBPError(EHBPErrorCode.ATTESTATION_FAILED, "truncated TDX quote body")

    (sig_data_len,) = struct.unpack_from("<I", raw, body_offset + body_size)
    if sig_data_len == 0 or body_offset + body_size + 4 + sig_data_len > len(raw):
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "invalid or truncated TDX quote signature data"
        )

    body = raw[body_offset : body_offset + body_size]

    # TD policy checks matching verify/internal/tee/dcap.go:
    if not _is_all_zero(body[_TDX_MRSIGNERSEAM_OFFSET : _TDX_MRSIGNERSEAM_OFFSET + 48]):
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "TDX policy violation: non-zero MRSIGNERSEAM",
        )
    if not _is_all_zero(body[_TDX_SEAMATTR_OFFSET : _TDX_SEAMATTR_OFFSET + 8]):
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "TDX policy violation: non-zero SEAMATTRIBUTES",
        )
    td_attr_b0 = body[_TDX_TDATTR_OFFSET]
    td_attr_b3 = body[_TDX_TDATTR_OFFSET + 3]
    if td_attr_b0 & _TDX_TDATTR_DEBUG:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "TDX policy violation: TD is in debug mode",
        )
    if td_attr_b0 & _TDX_TDATTR_TUD_RESERVED:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "TDX policy violation: reserved TUD attribute bits set",
        )
    if td_attr_b3 & _TDX_TDATTR_MIGRATABLE:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "TDX policy violation: TD is migratable",
        )

    report_data = bytes(body[_TDX_REPORT_DATA_OFFSET : _TDX_REPORT_DATA_OFFSET + REPORT_DATA_SIZE])
    measurements = TDXMeasurements(
        mrtd=body[_TDX_MRTD_OFFSET : _TDX_MRTD_OFFSET + MEASUREMENT_BYTES].hex(),
        mrconfigid=body[_TDX_MRCONFIGID_OFFSET : _TDX_MRCONFIGID_OFFSET + MEASUREMENT_BYTES].hex(),
        mrowner=body[_TDX_MROWNER_OFFSET : _TDX_MROWNER_OFFSET + MEASUREMENT_BYTES].hex(),
        mrownerconfig=body[_TDX_MROWNERCFG_OFFSET : _TDX_MROWNERCFG_OFFSET + MEASUREMENT_BYTES].hex(),
        rtmr0=body[_TDX_RTMR0_OFFSET : _TDX_RTMR0_OFFSET + MEASUREMENT_BYTES].hex(),
        rtmr1=body[_TDX_RTMR0_OFFSET + 48 : _TDX_RTMR0_OFFSET + 96].hex(),
        rtmr2=body[_TDX_RTMR0_OFFSET + 96 : _TDX_RTMR0_OFFSET + 144].hex(),
        rtmr3=body[_TDX_RTMR0_OFFSET + 144 : _TDX_RTMR0_OFFSET + 192].hex(),
    )
    return ParsedTDXQuote(version=version, report_data=report_data, measurements=measurements)


_STRING_FIELDS = (
    "key_id",
    "ohttp_keys_sha256",
    "report_data_hex",
    "confinement_hash",
    "model_weight_root_hash",
    "binary_zdr_proof_sha256",
    "boundary",
    "quote",
    "event_log",
)
_BOOL_FIELDS = ("ram_only_key", "attested")


def verify_attestation_bundle(
    ohttp_keys_bytes: bytes,
    bundle: Any,
    policy: AttestationPolicy | None = None,
) -> AttestationVerificationResult:
    """Verify cryptographic binding between fetched ohttp-keys bytes and /v1/ehbp/attestation."""
    pol = policy or AttestationPolicy()
    if not isinstance(bundle, dict):
        return AttestationVerificationResult(
            valid=False,
            key_id="",
            ohttp_keys_sha256="",
            report_data_hex="",
            confinement_hash="",
            boundary="",
            ram_only_key=False,
            attested=False,
            quote_version=None,
            measurements=None,
            reasons=("attestation bundle must be a JSON object",),
        )

    for f in _STRING_FIELDS:
        v = bundle.get(f)
        if v is not None and not isinstance(v, str):
            return AttestationVerificationResult(
                valid=False,
                key_id="",
                ohttp_keys_sha256="",
                report_data_hex="",
                confinement_hash="",
                boundary="",
                ram_only_key=False,
                attested=False,
                quote_version=None,
                measurements=None,
                reasons=(f'attestation bundle field "{f}" must be a string',),
            )
    for f in _BOOL_FIELDS:
        v = bundle.get(f)
        if v is not None and not isinstance(v, bool):
            return AttestationVerificationResult(
                valid=False,
                key_id="",
                ohttp_keys_sha256="",
                report_data_hex="",
                confinement_hash="",
                boundary="",
                ram_only_key=False,
                attested=False,
                quote_version=None,
                measurements=None,
                reasons=(f'attestation bundle field "{f}" must be a boolean',),
            )

    reasons: list[str] = []
    key_id = bundle.get("key_id") or ""
    boundary = (bundle.get("boundary") or "").strip(" \t\r\n").lower()
    ram_only_key = bundle.get("ram_only_key") is True
    attested = bundle.get("attested") is True
    confinement_hash = (bundle.get("confinement_hash") or "").strip(" \t\r\n").lower()

    computed_keys_hex = ""
    report_data_hex = ""
    quote_version: int | None = None
    measurements: TDXMeasurements | None = None

    if not ohttp_keys_bytes:
        reasons.append("ohttp-keys payload is empty")
    else:
        key_sum = hashlib.sha256(ohttp_keys_bytes).digest()
        computed_keys_hex = key_sum.hex()

        claimed_keys = _hex_to_bytes(bundle.get("ohttp_keys_sha256"))
        if claimed_keys is None or len(claimed_keys) != 32 or not hmac.compare_digest(key_sum, claimed_keys):
            reasons.append("bundle ohttp_keys_sha256 does not match SHA256(ohttp-keys)")

        rd_bytes = _hex_to_bytes(bundle.get("report_data_hex"))
        if rd_bytes is None or len(rd_bytes) != REPORT_DATA_SIZE:
            reasons.append("report_data_hex must be 128 hex characters (64 bytes)")
        else:
            report_data_hex = rd_bytes.hex()
            if not hmac.compare_digest(key_sum, rd_bytes[:32]):
                reasons.append("report_data[0:32] does not match SHA256(ohttp-keys)")

            if confinement_hash:
                conf_bytes = _hex_to_bytes(confinement_hash)
                if conf_bytes is None or len(conf_bytes) != 32:
                    reasons.append("confinement_hash must be 64 hex characters")
                elif not hmac.compare_digest(conf_bytes, rd_bytes[32:64]):
                    reasons.append("report_data[32:64] does not match confinement_hash")
            elif not _is_all_zero(rd_bytes[32:64]):
                reasons.append("report_data[32:64] is non-zero without confinement_hash")

            if pol.expected_confinement_hash:
                want_conf = _hex_to_bytes(pol.expected_confinement_hash)
                if want_conf is None or len(want_conf) != 32 or not hmac.compare_digest(want_conf, rd_bytes[32:64]):
                    reasons.append("report_data[32:64] does not match expected_confinement_hash")

            if boundary not in ("tee", "enclave"):
                reasons.append(f'boundary "{boundary}" is not a hardware enclave ("tee" or "enclave")')

            quote_hex = bundle.get("quote")
            if not attested or not isinstance(quote_hex, str) or not quote_hex.strip(" \t\r\n"):
                reasons.append("TDX hardware attestation quote is missing or unattested")
            else:
                raw_quote = _hex_to_bytes(quote_hex)
                if raw_quote is None:
                    reasons.append("TDX quote is not valid hex")
                else:
                    try:
                        parsed = parse_tdx_quote(raw_quote)
                        quote_version = parsed.version
                        measurements = parsed.measurements
                        if not hmac.compare_digest(parsed.report_data, rd_bytes):
                            reasons.append("TDX quote embedded report_data does not match report_data_hex")
                    except MalibuEHBPError as exc:
                        reasons.append(exc.detail)

    if pol.require_ram_only_key and not ram_only_key:
        reasons.append("enclave does not report ram_only_key=true")

    rtmr_pins = list(pol.expected_rtmr) if pol.expected_rtmr is not None else []
    if len(rtmr_pins) > 4:
        reasons.append("expected_rtmr must contain at most 4 entries")

    def _pin_at(idx: int) -> str | None:
        return rtmr_pins[idx] if idx < len(rtmr_pins) else None

    pin_checks = [
        ("expected_mrtd", "mrtd", pol.expected_mrtd),
        ("expected_rtmr0", "rtmr0", pol.expected_rtmr0 or _pin_at(0)),
        ("expected_rtmr1", "rtmr1", pol.expected_rtmr1 or _pin_at(1)),
        ("expected_rtmr2", "rtmr2", pol.expected_rtmr2 or _pin_at(2)),
        ("expected_rtmr3", "rtmr3", pol.expected_rtmr3 or _pin_at(3)),
    ]
    for pin_name, field_name, expected in pin_checks:
        if not expected:
            continue
        want_bytes = _hex_to_bytes(expected)
        if want_bytes is None or len(want_bytes) != MEASUREMENT_BYTES:
            reasons.append(f"{pin_name} must be {MEASUREMENT_HEX_LENGTH} hex characters")
            continue
        if measurements is None:
            reasons.append(f"{pin_name} cannot be verified without a valid TDX quote")
            continue
        got_bytes = bytes.fromhex(getattr(measurements, field_name))
        if not hmac.compare_digest(want_bytes, got_bytes):
            reasons.append(f"{field_name} does not match TDX quote measurement")

    return AttestationVerificationResult(
        valid=len(reasons) == 0,
        key_id=key_id,
        ohttp_keys_sha256=computed_keys_hex,
        report_data_hex=report_data_hex,
        confinement_hash=confinement_hash,
        boundary=boundary,
        ram_only_key=ram_only_key,
        attested=attested,
        quote_version=quote_version,
        measurements=measurements,
        reasons=tuple(reasons),
    )
