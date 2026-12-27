"""Intel TDX DCAP quote and /v1/ehbp/attestation binding verification."""

from __future__ import annotations

import dataclasses
import datetime
import hashlib
import hmac
import re
from dataclasses import dataclass
from typing import Any

from .dcap import (
    INTEL_SGX_ROOT_CA_SHA256,
    MAX_QUOTE_BYTES,
    MEASUREMENT_BYTES,
    MEASUREMENT_HEX_LENGTH,
    REPORT_DATA_SIZE,
    TDXMeasurements,
    VerifiedDCAPQuote,
    verify_dcap_quote,
)
from .errors import MalibuEHBPError
from .event_log import verify_event_log

__all__ = [
    "MALIBU_TEE_APP_IDENTITY",
    "MALIBU_TEE_IMAGES",
    "MALIBU_TEE_IMAGE_PINS",
    "AttestationPolicy",
    "AttestationVerificationResult",
    "INTEL_SGX_ROOT_CA_SHA256",
    "ImagePin",
    "MAX_ATTESTATION_BYTES",
    "MAX_QUOTE_BYTES",
    "MEASUREMENT_BYTES",
    "MEASUREMENT_HEX_LENGTH",
    "REPORT_DATA_SIZE",
    "TDXMeasurements",
    "VerifiedDCAPQuote",
    "verify_attestation_bundle",
    "verify_dcap_quote",
]

MAX_ATTESTATION_BYTES = 512 * 1024
TCB_STATUS_NOT_EVALUATED = "not_evaluated"
_HEX_RE = re.compile(r"^[0-9a-f]+$")
_APP_ID_PIN_RE = re.compile(r"[0-9a-f]{40}")
_KEY_PROVIDER_PIN_RE = re.compile(r"(?:[0-9a-f]{2})+")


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
class ImagePin:
    """Complete 4-register Intel TDX firmware/OS image tuple (MRTD, RTMR0-2)."""

    mrtd: str
    rtmr0: str
    rtmr1: str
    rtmr2: str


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
    # Optional tuple/list of accepted complete 4-register image tuples (MRTD,
    # RTMR0-2). An empty collection or any malformed entry fails closed. A quote
    # satisfies expected_images only when a single entry matches all four
    # registers simultaneously. Combined with single-register pins via strict AND.
    expected_images: tuple[ImagePin, ...] | list[ImagePin] | None = None
    require_measurement_pins: bool = False
    now: datetime.datetime | None = None
    # Expected 40-hex dstack app-id, read from the replayed RTMR3 event log
    # (sdk/reference/APP-IDENTITY.md). Pinned together with
    # expected_key_provider_id and the image registers (expected_mrtd,
    # expected_rtmr0-2) it gives app_identity_pinned, which survives Malibu releases.
    expected_app_id: str | None = None
    # Expected KMS key-provider id (lowercase hex) from the RTMR3 key-provider event.
    expected_key_provider_id: str | None = None
    # When True, fail closed unless app_identity_pinned (use MALIBU_TEE_APP_IDENTITY).
    require_app_identity: bool = False


# All reference dstack OS image tuples from sdk/reference/malibu-tee-reference.json
# (tdx.small, tdx.medium). Ordered with the primary image first.
MALIBU_TEE_IMAGES: tuple[ImagePin, ...] = (
    ImagePin(
        mrtd="2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
        rtmr0="68102e7b524af310f7b7d426ce75481e36c40f5d513a9009c046e9d37e31551f0134d954b496a3357fd61d03f07ffe96",
        rtmr1="21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
        rtmr2="d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
    ),
    ImagePin(
        mrtd="2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70",
        rtmr0="027b610ab0555482f8a3868524093bdf3cdbe2539f81dfeeb886864654cb2fe3422f7fc36d4bab6fa46683aad11d1ba7",
        rtmr1="21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a",
        rtmr2="d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6",
    ),
)

# Malibu's published MRTD and RTMR0-2 tuples for the production gateway
# (sdk/reference/malibu-tee-reference.json). They measure the TDX firmware and
# the dstack OS image (kernel, boot configuration), which other CVMs on the
# same image share, so they do NOT pin Malibu's application: that is RTMR3,
# which changes with every release. Opt-in only: pass them as a policy to
# reject TDX machines on any other image, and add an RTMR3 pin for full code
# identity. Single-register fields are left unset so any explicit caller
# override is combined with expected_images via strict AND.
MALIBU_TEE_IMAGE_PINS = AttestationPolicy(expected_images=MALIBU_TEE_IMAGES)

# Malibu's app identity for the production gateway: the image registers plus the
# app-id and KMS key-provider id from the replayed RTMR3 event log, with
# require_app_identity. Unlike an RTMR3 pin it stays valid across Malibu
# releases; a dstack OS image upgrade still changes the image registers.
# Values: sdk/reference/malibu-tee-reference.json. Opt-in.
MALIBU_TEE_APP_IDENTITY = dataclasses.replace(
    MALIBU_TEE_IMAGE_PINS,
    expected_app_id="703a48245c795bc4648772e2252fa3de31167a06",
    expected_key_provider_id=(
        "3059301306072a8648ce3d020106082a8648ce3d03010703420004e8e325a477b0bf22800dc927a46c68638938d283fe73d1f9"
        "028eeac7028193f3470122193875f598b7addc503e534712ab437b4120776bbac32ddf8897f844ee"
    ),
    require_app_identity=True,
)


@dataclass(frozen=True)
class AttestationVerificationResult:
    valid: bool
    quote_signature_verified: bool
    code_identity_pinned: bool
    key_id: str
    ohttp_keys_sha256: str
    report_data_hex: str
    confinement_hash: str
    boundary: str
    ram_only_key: bool
    attested: bool
    quote_version: int | None
    pck_root_sha256: str
    tcb_status: str
    measurements: TDXMeasurements | None
    reasons: tuple[str, ...]
    # True when the image registers, app-id and key-provider id were all pinned
    # and matched the DCAP-verified quote and its replayed event log.
    app_identity_pinned: bool = False
    # App-id from the replayed event log ("" unless app identity was requested and verified).
    app_id: str = ""
    # KMS key-provider id from the replayed event log ("" unless requested and verified).
    key_provider_id: str = ""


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
    """Verify full Intel DCAP quote signature + PCK chain and constant-time report_data binding.

    Trust model:
    - By default, verifies genuine Intel TDX hardware (pinned Intel SGX Root CA)
      and key binding (SHA256(ohttp-keys) in report_data[0:32]).
    - For enclave code identity pinning, pass expected_mrtd / expected_rtmr0-3
      and optionally set require_measurement_pins=True.
    """
    pol = policy or AttestationPolicy()
    if not isinstance(bundle, dict):
        return AttestationVerificationResult(
            valid=False,
            quote_signature_verified=False,
            code_identity_pinned=False,
            key_id="",
            ohttp_keys_sha256="",
            report_data_hex="",
            confinement_hash="",
            boundary="",
            ram_only_key=False,
            attested=False,
            quote_version=None,
            pck_root_sha256="",
            tcb_status="",
            measurements=None,
            reasons=("attestation bundle must be a JSON object",),
        )

    for f in _STRING_FIELDS:
        v = bundle.get(f)
        if v is not None and not isinstance(v, str):
            return AttestationVerificationResult(
                valid=False,
                quote_signature_verified=False,
                code_identity_pinned=False,
                key_id="",
                ohttp_keys_sha256="",
                report_data_hex="",
                confinement_hash="",
                boundary="",
                ram_only_key=False,
                attested=False,
                quote_version=None,
                pck_root_sha256="",
                tcb_status="",
                measurements=None,
                reasons=(f'attestation bundle field "{f}" must be a string',),
            )
    for f in _BOOL_FIELDS:
        v = bundle.get(f)
        if v is not None and not isinstance(v, bool):
            return AttestationVerificationResult(
                valid=False,
                quote_signature_verified=False,
                code_identity_pinned=False,
                key_id="",
                ohttp_keys_sha256="",
                report_data_hex="",
                confinement_hash="",
                boundary="",
                ram_only_key=False,
                attested=False,
                quote_version=None,
                pck_root_sha256="",
                tcb_status="",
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
    quote_signature_verified = False
    pck_root_sha256 = ""
    measurements: TDXMeasurements | None = None
    matched_all_pins: set[str] = set()
    matched_image_fields: set[str] = set()
    failed_image_fields: set[str] = set()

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

            if pol.expected_confinement_hash is not None:
                want_conf = _hex_to_bytes(pol.expected_confinement_hash)
                if want_conf is None or len(want_conf) != 32 or not hmac.compare_digest(want_conf, rd_bytes[32:64]):
                    reasons.append("report_data[32:64] does not match expected_confinement_hash")

            quote_hex = bundle.get("quote")
            if not attested or not isinstance(quote_hex, str) or not quote_hex.strip(" \t\r\n"):
                reasons.append("TDX hardware attestation quote is missing or unattested")
            else:
                raw_quote = _hex_to_bytes(quote_hex)
                if raw_quote is None:
                    reasons.append("TDX quote is not valid hex")
                else:
                    try:
                        dcap = verify_dcap_quote(raw_quote, pol.now)
                        quote_version = dcap.version
                        if not hmac.compare_digest(dcap.report_data, rd_bytes):
                            reasons.append("TDX quote embedded report_data does not match report_data_hex")
                        elif not reasons:
                            quote_signature_verified = True
                            pck_root_sha256 = dcap.root_sha256
                            measurements = dcap.measurements
                    except MalibuEHBPError as exc:
                        reasons.append(exc.detail)

    rtmr_pins = list(pol.expected_rtmr) if pol.expected_rtmr is not None else []
    if len(rtmr_pins) > 4:
        reasons.append("expected_rtmr must contain at most 4 entries")

    def _pin_at(idx: int) -> str | None:
        return rtmr_pins[idx] if idx < len(rtmr_pins) else None

    pin_checks = [
        ("expected_mrtd", "mrtd", pol.expected_mrtd),
        ("expected_rtmr0", "rtmr0", pol.expected_rtmr0 if pol.expected_rtmr0 is not None else _pin_at(0)),
        ("expected_rtmr1", "rtmr1", pol.expected_rtmr1 if pol.expected_rtmr1 is not None else _pin_at(1)),
        ("expected_rtmr2", "rtmr2", pol.expected_rtmr2 if pol.expected_rtmr2 is not None else _pin_at(2)),
        ("expected_rtmr3", "rtmr3", pol.expected_rtmr3 if pol.expected_rtmr3 is not None else _pin_at(3)),
    ]
    for pin_name, field_name, expected in pin_checks:
        if expected is None:  # an empty string is a malformed pin, not "unset"
            continue
        want_bytes = _hex_to_bytes(expected)
        if want_bytes is None or len(want_bytes) != MEASUREMENT_BYTES:
            if field_name != "rtmr3":
                failed_image_fields.add(field_name)
            reasons.append(f"{pin_name} must be {MEASUREMENT_HEX_LENGTH} hex characters")
            continue
        if not quote_signature_verified or measurements is None:
            if field_name != "rtmr3":
                failed_image_fields.add(field_name)
            reasons.append(f"{pin_name} requires a DCAP-verified TDX quote bound to the served key")
            continue
        got_bytes = _hex_to_bytes(getattr(measurements, field_name))
        if got_bytes is None or len(got_bytes) != MEASUREMENT_BYTES or not hmac.compare_digest(want_bytes, got_bytes):
            if field_name != "rtmr3":
                failed_image_fields.add(field_name)
            reasons.append(f"{field_name} does not match DCAP-verified TDX quote measurement")
        else:
            matched_all_pins.add(field_name)
            if field_name != "rtmr3":
                matched_image_fields.add(field_name)

    # Optional full 4-register image tuple list (MRTD, RTMR0-2). Any empty
    # collection or malformed entry fails closed; explicit single-register
    # failures are never overridden.
    if pol.expected_images is not None:
        expected_images_ok = False
        if not isinstance(pol.expected_images, (tuple, list)) or len(pol.expected_images) == 0:
            reasons.append("expected_images must be a non-empty sequence of ImagePin tuples")
        else:
            image_fields = ("mrtd", "rtmr0", "rtmr1", "rtmr2")
            decoded: list[dict[str, bytes]] = []
            all_valid = True
            for idx, entry in enumerate(pol.expected_images):
                if not isinstance(entry, ImagePin):
                    reasons.append(f"expected_images[{idx}] must be an ImagePin")
                    all_valid = False
                    continue
                tup: dict[str, bytes] = {}
                entry_valid = True
                for f in image_fields:
                    b = _hex_to_bytes(getattr(entry, f))
                    if b is None or len(b) != MEASUREMENT_BYTES:
                        reasons.append(f"expected_images[{idx}].{f} must be {MEASUREMENT_HEX_LENGTH} hex characters")
                        entry_valid = False
                        all_valid = False
                        continue
                    tup[f] = b
                if entry_valid:
                    decoded.append(tup)
            if all_valid:
                if not quote_signature_verified or measurements is None:
                    reasons.append("expected_images requires a DCAP-verified TDX quote bound to the served key")
                else:
                    got_mrtd = _hex_to_bytes(measurements.mrtd)
                    got_rtmr0 = _hex_to_bytes(measurements.rtmr0)
                    got_rtmr1 = _hex_to_bytes(measurements.rtmr1)
                    got_rtmr2 = _hex_to_bytes(measurements.rtmr2)
                    if (
                        got_mrtd is None or len(got_mrtd) != MEASUREMENT_BYTES
                        or got_rtmr0 is None or len(got_rtmr0) != MEASUREMENT_BYTES
                        or got_rtmr1 is None or len(got_rtmr1) != MEASUREMENT_BYTES
                        or got_rtmr2 is None or len(got_rtmr2) != MEASUREMENT_BYTES
                    ):
                        reasons.append("quote image measurements (MRTD, RTMR0-2) do not match any entry in expected_images")
                    else:
                        matched = 0
                        for d in decoded:
                            eq = (
                                int(hmac.compare_digest(d["mrtd"], got_mrtd))
                                & int(hmac.compare_digest(d["rtmr0"], got_rtmr0))
                                & int(hmac.compare_digest(d["rtmr1"], got_rtmr1))
                                & int(hmac.compare_digest(d["rtmr2"], got_rtmr2))
                            )
                            matched |= eq
                        if matched == 1:
                            expected_images_ok = True
                            for f in image_fields:
                                if f not in failed_image_fields:
                                    matched_all_pins.add(f)
                                    matched_image_fields.add(f)
                        else:
                            reasons.append(
                                "quote image measurements (MRTD, RTMR0-2) do not match any entry in expected_images"
                            )
        if not expected_images_ok:
            for f in ("mrtd", "rtmr0", "rtmr1", "rtmr2"):
                matched_all_pins.discard(f)
                matched_image_fields.discard(f)

    # Code identity needs every register: MRTD and RTMR0-2 measure the shared CVM image,
    # RTMR3 the application (same rule as the Go verifier).
    code_identity_pinned = quote_signature_verified and len(matched_all_pins) == len(pin_checks)
    if pol.require_measurement_pins and not code_identity_pinned:
        reasons.append("require_measurement_pins is enabled but MRTD and RTMR0-3 are not all pinned and matched")

    # App identity (sdk/reference/APP-IDENTITY.md): image registers + replayed
    # RTMR3 app-id and key-provider events. The event log is replayed only when
    # app identity is requested, so other policies are unaffected by it.
    app_identity_pinned = False
    app_id = ""
    key_provider_id = ""
    want_app_id = pol.expected_app_id
    want_key_provider = pol.expected_key_provider_id
    if want_app_id is not None or want_key_provider is not None or pol.require_app_identity:
        app_id_ok = want_app_id is None or (
            isinstance(want_app_id, str) and _APP_ID_PIN_RE.fullmatch(want_app_id) is not None
        )
        key_provider_ok = want_key_provider is None or (
            isinstance(want_key_provider, str) and _KEY_PROVIDER_PIN_RE.fullmatch(want_key_provider) is not None
        )
        if not app_id_ok:
            reasons.append("expected_app_id must be 40 lowercase hex characters")
        if not key_provider_ok:
            reasons.append("expected_key_provider_id must be lowercase hex")
        if not quote_signature_verified or measurements is None:
            reasons.append("app identity requires a DCAP-verified TDX quote bound to the served key")
        elif app_id_ok and key_provider_ok:
            ev = verify_event_log(bundle.get("event_log"), measurements)
            app_id = ev.app_id
            key_provider_id = ev.key_provider_id
            app_id_match = want_app_id is not None and hmac.compare_digest(
                want_app_id.encode("utf-8"), ev.app_id.encode("utf-8")
            )
            key_provider_match = want_key_provider is not None and hmac.compare_digest(
                want_key_provider.encode("utf-8"), ev.key_provider_id.encode("utf-8")
            )
            if not ev.app_identity_events_verified:
                reasons.extend(ev.app_identity_reasons)
            else:
                if want_app_id is not None and not app_id_match:
                    reasons.append("event_log app-id does not match expected_app_id")
                if want_key_provider is not None and not key_provider_match:
                    reasons.append("event_log key-provider id does not match expected_key_provider_id")
            image_pinned = all(f in matched_image_fields for f in ("mrtd", "rtmr0", "rtmr1", "rtmr2"))
            app_identity_pinned = (
                image_pinned and ev.app_identity_events_verified and app_id_match and key_provider_match
            )
        if pol.require_app_identity and not app_identity_pinned:
            reasons.append(
                "require_app_identity is enabled but MRTD, RTMR0-2, app-id and key-provider id are not all "
                "pinned and matched"
            )

    return AttestationVerificationResult(
        valid=len(reasons) == 0 and quote_signature_verified,
        quote_signature_verified=quote_signature_verified,
        code_identity_pinned=code_identity_pinned,
        key_id=key_id,
        ohttp_keys_sha256=computed_keys_hex,
        report_data_hex=report_data_hex,
        confinement_hash=confinement_hash,
        boundary=boundary,
        ram_only_key=ram_only_key,
        attested=attested,
        quote_version=quote_version,
        pck_root_sha256=pck_root_sha256,
        tcb_status=TCB_STATUS_NOT_EVALUATED if quote_signature_verified else "",
        measurements=measurements,
        reasons=tuple(reasons),
        app_identity_pinned=app_identity_pinned,
        app_id=app_id,
        key_provider_id=key_provider_id,
    )
