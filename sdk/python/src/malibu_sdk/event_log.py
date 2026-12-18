"""TDX RTMR0-3 event-log replay and dstack app identity (sdk/reference/APP-IDENTITY.md).

Port of sdk/js/src/event-log.ts: same rules, same failure semantics.
"""

from __future__ import annotations

import hashlib
import hmac
import json
import re
import struct
from dataclasses import dataclass
from typing import Any

from .dcap import MEASUREMENT_BYTES, MEASUREMENT_HEX_LENGTH, TDXMeasurements

__all__ = [
    "DSTACK_RUNTIME_EVENT_TYPE",
    "MAX_EVENT_LOG_ENTRIES",
    "EventLogVerification",
    "parse_key_provider_payload",
    "verify_event_log",
]

MAX_EVENT_LOG_ENTRIES = 2048
# dstack's runtime event type: every RTMR3 entry must carry it (sdk/reference/APP-IDENTITY.md rule 4).
DSTACK_RUNTIME_EVENT_TYPE = 0x08000001
_APP_ID_HEX_LENGTH = 40
_MAX_KEY_PROVIDER_PAYLOAD_BYTES = 4096
_ASCII_WS = " \t\r\n"
_LOWER_HEX_RE = re.compile(r"[0-9a-f]+")
_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")


@dataclass(frozen=True)
class EventLogVerification:
    # RTMR0-3 replay matches the quote and RTMR3 has one digest-verified compose-hash.
    verified: bool
    event_count: int
    rtmr_matched: tuple[bool, bool, bool, bool]
    replayed_rtmr: tuple[str, str, str, str]
    compose_hash: str
    compose_hash_digest_verified: bool
    # 40-hex app-id; set only for exactly one digest-verified RTMR3 app-id event.
    app_id: str
    # KMS key-provider id (lowercase hex); set only for exactly one digest-verified,
    # well-formed RTMR3 key-provider event.
    key_provider_id: str
    # True when app_id and key_provider_id are both set.
    app_identity_events_verified: bool
    instance_id: str
    os_image_hash: str
    reasons: tuple[str, ...]
    # Problems with the app-id / key-provider events; they fail verification only
    # when app identity is pinned.
    app_identity_reasons: tuple[str, ...]


def _ascii_lower(s: str) -> str:
    return s.translate(_ASCII_LOWER)


def _hex_to_bytes(val: Any) -> bytes | None:
    if not isinstance(val, str):
        return None
    clean = _ascii_lower(val.strip(_ASCII_WS))
    if not clean or len(clean) % 2 != 0 or not _LOWER_HEX_RE.fullmatch(clean):
        return None
    return bytes.fromhex(clean)


def _is_lower_hex(value: str, length: int | None = None) -> bool:
    if length is None:
        ok_len = len(value) > 0 and len(value) % 2 == 0
    else:
        ok_len = len(value) == length
    return ok_len and _LOWER_HEX_RE.fullmatch(value) is not None


def _is_number(v: Any) -> bool:
    # JSON numbers (JS typeof "number"); bool is an int subclass in Python but not a number in JSON.
    return isinstance(v, (int, float)) and not isinstance(v, bool)


def _is_integer(v: Any) -> bool:
    if not _is_number(v):
        return False
    return isinstance(v, int) or v.is_integer()


def _reject_constant(name: str) -> Any:
    # JSON.parse rejects NaN / Infinity / -Infinity; match it.
    raise ValueError(f"invalid JSON constant {name}")


def _json_loads(text: str) -> Any:
    return json.loads(text, parse_constant=_reject_constant)


def _compute_dstack_event_digest(event_type: Any, event_name: str, payload_hex: str) -> bytes | None:
    if not _is_integer(event_type) or event_type < 0 or event_type > 0xFFFFFFFF:
        return None
    clean = payload_hex.strip(_ASCII_WS)
    if clean:
        payload = _hex_to_bytes(clean)
        if payload is None:
            return None
    else:
        payload = b""
    # Lone surrogates (possible from JSON "\ud800" escapes) become U+FFFD, as
    # JavaScript's TextEncoder and Go's decoder do, instead of raising.
    name_bytes = (
        event_name.encode("utf-16-le", "surrogatepass").decode("utf-16-le", "replace").encode("utf-8")
    )
    return hashlib.sha384(struct.pack("<I", int(event_type)) + b":" + name_bytes + b":" + payload).digest()


def _event_digest_matches(event_type: Any, event_name: str, payload: str, digest: bytes) -> bool:
    if not _is_number(event_type):
        return False
    expected = _compute_dstack_event_digest(event_type, event_name, payload)
    return expected is not None and hmac.compare_digest(expected, digest)


def parse_key_provider_payload(payload_hex: str) -> str:
    """Decode a dstack key-provider payload (hex of {"name":"kms","id":"<hex>"}) to its lowercase id, or ""."""
    if not isinstance(payload_hex, str) or not _is_lower_hex(payload_hex):
        return ""
    if len(payload_hex) // 2 > _MAX_KEY_PROVIDER_PAYLOAD_BYTES:
        return ""
    raw = bytes.fromhex(payload_hex)
    try:
        text = raw.decode("utf-8")
        # TextDecoder (as used by the JS SDK) drops one leading BOM.
        if text.startswith("\ufeff"):
            text = text[1:]
        obj = _json_loads(text)
    except (UnicodeDecodeError, ValueError, RecursionError):
        return ""
    if not isinstance(obj, dict):
        return ""
    name = obj.get("name")
    key_id = obj.get("id")
    if not isinstance(name, str) or name != "kms" or not isinstance(key_id, str):
        return ""
    return key_id if _is_lower_hex(key_id) else ""


def _failure(reason: str, event_count: int = 0) -> EventLogVerification:
    return EventLogVerification(
        verified=False,
        event_count=event_count,
        rtmr_matched=(False, False, False, False),
        replayed_rtmr=("", "", "", ""),
        compose_hash="",
        compose_hash_digest_verified=False,
        app_id="",
        key_provider_id="",
        app_identity_events_verified=False,
        instance_id="",
        os_image_hash="",
        reasons=(reason,),
        app_identity_reasons=(reason,),
    )


def verify_event_log(event_log_json: str | None, measurements: TDXMeasurements | None) -> EventLogVerification:
    """Replay the TDX RTMR0-3 event log with SHA-384 against DCAP-verified quote measurements.

    Also verifies the dstack v3 ``compose-hash`` event digest and reads the
    ``app-id`` and ``key-provider`` events (sdk/reference/APP-IDENTITY.md).
    """
    if measurements is None:
        return _failure("cannot replay event_log without DCAP-verified quote measurements")
    if not isinstance(event_log_json, str) or not event_log_json.strip(_ASCII_WS):
        return _failure("event_log is missing from attestation bundle")
    try:
        parsed = _json_loads(event_log_json)
    except (ValueError, RecursionError):
        return _failure("event_log is not valid JSON")
    if not isinstance(parsed, list) or len(parsed) == 0:
        return _failure("event_log must be a non-empty JSON array")
    if len(parsed) > MAX_EVENT_LOG_ENTRIES:
        return _failure(f"event_log exceeds maximum of {MAX_EVENT_LOG_ENTRIES} entries", len(parsed))

    reasons: list[str] = []
    app_reasons: list[str] = []
    acc = [b"\x00" * MEASUREMENT_BYTES for _ in range(4)]

    compose_hash = ""
    compose_hash_count = 0
    compose_hash_digest_verified = False
    app_id_count = 0
    app_id_candidate = ""
    key_provider_count = 0
    key_provider_candidate = ""
    instance_id = ""
    os_image_hash = ""
    parse_error = False

    for i, entry in enumerate(parsed):
        if not isinstance(entry, dict):
            reasons.append(f"event_log[{i}] must be a JSON object")
            parse_error = True
            break
        imr = entry.get("imr")
        digest_str = entry.get("digest")
        event_type = entry.get("event_type")
        raw_name = entry.get("event")
        event_name = raw_name if isinstance(raw_name, str) else ""
        raw_payload = entry.get("event_payload")
        event_payload = _ascii_lower(raw_payload.strip(_ASCII_WS)) if isinstance(raw_payload, str) else ""

        if not _is_integer(imr) or imr < 0 or imr > 3:
            reasons.append(f"event_log[{i}].imr must be an integer in [0, 3]")
            parse_error = True
            break
        imr = int(imr)
        if not isinstance(digest_str, str):
            reasons.append(f"event_log[{i}].digest must be a string")
            parse_error = True
            break
        digest_bytes = _hex_to_bytes(digest_str)
        if digest_bytes is None or len(digest_bytes) != MEASUREMENT_BYTES:
            reasons.append(f"event_log[{i}].digest must be {MEASUREMENT_HEX_LENGTH} hex characters")
            parse_error = True
            break

        acc[imr] = hashlib.sha384(acc[imr] + digest_bytes).digest()
        if imr != 3:
            continue

        # Rule 4: the replay binds only digests, so every RTMR3 entry's name and
        # payload must reproduce its digest; otherwise a served log could relabel
        # the OS image's events.
        if not _is_number(event_type) or event_type != DSTACK_RUNTIME_EVENT_TYPE:
            reasons.append(f"event_log[{i}] RTMR3 event_type must be {DSTACK_RUNTIME_EVENT_TYPE}")
            continue
        if len(event_payload) > 0 and not _is_lower_hex(event_payload):
            reasons.append(f"event_log[{i}] RTMR3 event_payload must be hex")
            continue
        if not _event_digest_matches(event_type, event_name, event_payload, digest_bytes):
            reasons.append(f"event_log[{i}] RTMR3 digest does not match SHA-384(event_type:event:payload)")
            continue

        if event_name == "compose-hash":
            compose_hash_count += 1
            if not _is_lower_hex(event_payload, 64):
                reasons.append("RTMR3 compose-hash event_payload must be 64 hex characters")
            else:
                compose_hash = event_payload
                if not _is_number(event_type):
                    reasons.append("RTMR3 compose-hash event_type must be a number")
                elif _event_digest_matches(event_type, event_name, event_payload, digest_bytes):
                    compose_hash_digest_verified = True
                else:
                    reasons.append("RTMR3 compose-hash digest does not match SHA-384(event_type:event:payload)")
        elif event_name == "app-id":
            app_id_count += 1
            if not _is_lower_hex(event_payload, _APP_ID_HEX_LENGTH):
                app_reasons.append("RTMR3 app-id event_payload must be 40 hex characters")
            elif not _event_digest_matches(event_type, event_name, event_payload, digest_bytes):
                app_reasons.append("RTMR3 app-id digest does not match SHA-384(event_type:event:payload)")
            else:
                app_id_candidate = event_payload
        elif event_name == "key-provider":
            key_provider_count += 1
            kp_id = parse_key_provider_payload(event_payload)
            if not kp_id:
                app_reasons.append('RTMR3 key-provider event_payload must be hex of {"name":"kms","id":"<hex>"}')
            elif not _event_digest_matches(event_type, event_name, event_payload, digest_bytes):
                app_reasons.append("RTMR3 key-provider digest does not match SHA-384(event_type:event:payload)")
            else:
                key_provider_candidate = kp_id
        elif (
            event_name in ("instance-id", "os-image-hash")
            and (
                _is_lower_hex(event_payload, 64)
                if event_name == "os-image-hash"
                else _is_lower_hex(event_payload)
            )
            and _event_digest_matches(event_type, event_name, event_payload, digest_bytes)
        ):
            if event_name == "instance-id":
                instance_id = event_payload
            else:
                os_image_hash = event_payload

    if compose_hash_count == 0:
        reasons.append("RTMR3 event_log is missing compose-hash event")
    elif compose_hash_count > 1:
        reasons.append("RTMR3 event_log contains multiple compose-hash events")
        compose_hash_digest_verified = False
    if app_id_count != 1:
        app_reasons.append(f"RTMR3 event_log must contain exactly one app-id event (found {app_id_count})")
    if key_provider_count != 1:
        app_reasons.append(f"RTMR3 event_log must contain exactly one key-provider event (found {key_provider_count})")

    replayed_rtmr = (acc[0].hex(), acc[1].hex(), acc[2].hex(), acc[3].hex())
    quote_rtmr = (measurements.rtmr0, measurements.rtmr1, measurements.rtmr2, measurements.rtmr3)
    rtmr_matched = [False, False, False, False]
    for i in range(4):
        q_bytes = _hex_to_bytes(quote_rtmr[i])
        matched = q_bytes is not None and len(q_bytes) == MEASUREMENT_BYTES and hmac.compare_digest(acc[i], q_bytes)
        rtmr_matched[i] = matched
        if not matched and not parse_error:
            reasons.append(f"event_log SHA-384 replay for RTMR{i} does not match signed TDX quote")

    verified = len(reasons) == 0 and all(rtmr_matched) and compose_hash_digest_verified
    app_id = app_id_candidate if app_id_count == 1 else ""
    key_provider_id = key_provider_candidate if key_provider_count == 1 else ""
    app_identity_events_verified = verified and app_id != "" and key_provider_id != ""
    return EventLogVerification(
        verified=verified,
        event_count=len(parsed),
        rtmr_matched=(rtmr_matched[0], rtmr_matched[1], rtmr_matched[2], rtmr_matched[3]),
        replayed_rtmr=replayed_rtmr,
        compose_hash=compose_hash,
        compose_hash_digest_verified=compose_hash_digest_verified,
        app_id=app_id if verified else "",
        key_provider_id=key_provider_id if verified else "",
        app_identity_events_verified=app_identity_events_verified,
        instance_id=instance_id,
        os_image_hash=os_image_hash,
        reasons=tuple(reasons),
        app_identity_reasons=tuple(reasons + app_reasons),
    )
