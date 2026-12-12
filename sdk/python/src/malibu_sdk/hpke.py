"""RFC 9180 HPKE Base Mode for DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / AES-256-GCM."""

from __future__ import annotations

import hashlib
import hmac
import math
import struct

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.asymmetric.x25519 import X25519PrivateKey, X25519PublicKey
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

from .errors import EHBPErrorCode, MalibuEHBPError

KEM_ID_DHKEM_X25519 = 0x0020
KDF_ID_HKDF_SHA256 = 0x0001
AEAD_ID_AES256_GCM = 0x0002

_HPKE_VERSION_LABEL = b"HPKE-v1"
_KEM_SUITE_ID = b"KEM" + struct.pack(">H", KEM_ID_DHKEM_X25519)
_HPKE_SUITE_ID = (
    b"HPKE"
    + struct.pack(">HHH", KEM_ID_DHKEM_X25519, KDF_ID_HKDF_SHA256, AEAD_ID_AES256_GCM)
)
_MODE_BASE = b"\x00"
_ZERO_SALT_32 = b"\x00" * 32
_ZERO_32 = b"\x00" * 32

_N_SECRET = 32
_N_KEY = 32
_N_NONCE = 12
_N_HASH = 32
_MAX_SEQ = (1 << 64) - 1


def hkdf_extract(salt: bytes, ikm: bytes) -> bytes:
    effective_salt = salt if salt else _ZERO_SALT_32
    return hmac.new(effective_salt, ikm, hashlib.sha256).digest()


def hkdf_expand(prk: bytes, info: bytes, length: int) -> bytes:
    if length < 0 or length > 255 * _N_HASH:
        raise MalibuEHBPError(
            EHBPErrorCode.HPKE_SETUP_FAILED,
            f"invalid HKDF-Expand length: {length}",
        )
    if length == 0:
        return b""
    n = math.ceil(length / _N_HASH)
    okm = bytearray()
    prev = b""
    for i in range(1, n + 1):
        prev = hmac.new(prk, prev + info + bytes([i]), hashlib.sha256).digest()
        okm.extend(prev)
    return bytes(okm[:length])


def _labeled_extract(suite_id: bytes, salt: bytes, label: bytes, ikm: bytes) -> bytes:
    labeled_ikm = _HPKE_VERSION_LABEL + suite_id + label + ikm
    return hkdf_extract(salt, labeled_ikm)


def _labeled_expand(
    suite_id: bytes, prk: bytes, label: bytes, info: bytes, length: int
) -> bytes:
    labeled_info = struct.pack(">H", length) + _HPKE_VERSION_LABEL + suite_id + label + info
    return hkdf_expand(prk, labeled_info, length)


def _extract_and_expand(dh: bytes, kem_context: bytes) -> bytes:
    eae_prk = _labeled_extract(_KEM_SUITE_ID, b"", b"eae_prk", dh)
    return _labeled_expand(_KEM_SUITE_ID, eae_prk, b"shared_secret", kem_context, _N_SECRET)


def _compute_nonce(base_nonce: bytes, seq: int) -> bytes:
    nonce = bytearray(base_nonce)
    for i in range(8):
        nonce[_N_NONCE - 1 - i] ^= (seq >> (i * 8)) & 0xFF
    return bytes(nonce)


class _HPKEContext:
    def __init__(self, key: bytes, base_nonce: bytes, exporter_secret: bytes) -> None:
        self._aead = AESGCM(key)
        self._base_nonce = bytearray(base_nonce)
        self._exporter_secret = bytearray(exporter_secret)
        self._seq = 0

    def seal(self, aad: bytes, plaintext: bytes) -> bytes:
        if self._seq >= _MAX_SEQ:
            raise MalibuEHBPError(EHBPErrorCode.SEQUENCE_OVERFLOW, "HPKE sequence overflow")
        nonce = _compute_nonce(self._base_nonce, self._seq)
        self._seq += 1
        return self._aead.encrypt(nonce, plaintext, aad)

    def open(self, aad: bytes, ciphertext: bytes) -> bytes:
        if self._seq >= _MAX_SEQ:
            raise MalibuEHBPError(EHBPErrorCode.SEQUENCE_OVERFLOW, "HPKE sequence overflow")
        nonce = _compute_nonce(self._base_nonce, self._seq)
        try:
            plaintext = self._aead.decrypt(nonce, ciphertext, aad)
        except InvalidTag as exc:
            raise MalibuEHBPError(
                EHBPErrorCode.AEAD_DECRYPT_FAILED,
                "HPKE AEAD decryption failed",
            ) from exc
        self._seq += 1
        return plaintext

    def export_secret(self, exporter_context: bytes, length: int) -> bytes:
        return _labeled_expand(
            _HPKE_SUITE_ID, bytes(self._exporter_secret), b"sec", exporter_context, length
        )

    def zeroize(self) -> None:
        for i in range(len(self._base_nonce)):
            self._base_nonce[i] = 0
        for i in range(len(self._exporter_secret)):
            self._exporter_secret[i] = 0


def _key_schedule_base(shared_secret: bytes, info: bytes) -> _HPKEContext:
    psk_id_hash = _labeled_extract(_HPKE_SUITE_ID, b"", b"psk_id_hash", b"")
    info_hash = _labeled_extract(_HPKE_SUITE_ID, b"", b"info_hash", info)
    key_schedule_context = _MODE_BASE + psk_id_hash + info_hash
    secret = _labeled_extract(_HPKE_SUITE_ID, shared_secret, b"secret", b"")

    key = _labeled_expand(_HPKE_SUITE_ID, secret, b"key", key_schedule_context, _N_KEY)
    base_nonce = _labeled_expand(
        _HPKE_SUITE_ID, secret, b"base_nonce", key_schedule_context, _N_NONCE
    )
    exporter_secret = _labeled_expand(
        _HPKE_SUITE_ID, secret, b"exp", key_schedule_context, _N_HASH
    )
    return _HPKEContext(key, base_nonce, exporter_secret)


class HPKESender:
    """RFC 9180 HPKE Base Mode sender context."""

    def __init__(self, enc: bytes, ctx: _HPKEContext) -> None:
        self.enc = enc
        self._ctx = ctx

    def seal(self, aad: bytes, plaintext: bytes) -> bytes:
        return self._ctx.seal(aad, plaintext)

    def export_secret(self, exporter_context: bytes, length: int) -> bytes:
        return self._ctx.export_secret(exporter_context, length)

    def zeroize(self) -> None:
        self._ctx.zeroize()


class HPKERecipient:
    """RFC 9180 HPKE Base Mode recipient context."""

    def __init__(self, ctx: _HPKEContext) -> None:
        self._ctx = ctx

    def open(self, aad: bytes, ciphertext: bytes) -> bytes:
        return self._ctx.open(aad, ciphertext)

    def export_secret(self, exporter_context: bytes, length: int) -> bytes:
        return self._ctx.export_secret(exporter_context, length)

    def zeroize(self) -> None:
        self._ctx.zeroize()


def setup_base_sender(recipient_public_key_raw: bytes, info: bytes) -> HPKESender:
    """RFC 9180 SetupBaseS for DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / AES-256-GCM."""
    if len(recipient_public_key_raw) != 32:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_KEY_CONFIG,
            f"X25519 public key must be 32 bytes, got {len(recipient_public_key_raw)}",
        )
    try:
        pk_r = X25519PublicKey.from_public_bytes(recipient_public_key_raw)
    except Exception as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_KEY_CONFIG, "invalid X25519 public key"
        ) from exc

    sk_e = X25519PrivateKey.generate()
    enc = sk_e.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
    dh = sk_e.exchange(pk_r)
    if len(dh) != 32 or hmac.compare_digest(dh, _ZERO_32):
        raise MalibuEHBPError(
            EHBPErrorCode.HPKE_SETUP_FAILED, "X25519 shared secret is all zeros"
        )
    shared_secret = _extract_and_expand(dh, enc + recipient_public_key_raw)
    ctx = _key_schedule_base(shared_secret, info)
    return HPKESender(enc, ctx)


def setup_base_recipient(
    enc: bytes,
    recipient_private_key_raw: bytes,
    recipient_public_key_raw: bytes,
    info: bytes,
) -> HPKERecipient:
    """RFC 9180 SetupBaseR for DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / AES-256-GCM."""
    if len(enc) != 32:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_ENCAPSULATED_KEY,
            f"encapsulated key must be 32 bytes, got {len(enc)}",
        )
    if len(recipient_private_key_raw) != 32:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT,
            f"X25519 private key must be 32 bytes, got {len(recipient_private_key_raw)}",
        )
    try:
        sk_r = X25519PrivateKey.from_private_bytes(recipient_private_key_raw)
        pk_e = X25519PublicKey.from_public_bytes(enc)
    except Exception as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT, "invalid X25519 key material"
        ) from exc

    dh = sk_r.exchange(pk_e)
    if len(dh) != 32 or hmac.compare_digest(dh, _ZERO_32):
        raise MalibuEHBPError(
            EHBPErrorCode.HPKE_SETUP_FAILED, "X25519 shared secret is all zeros"
        )
    shared_secret = _extract_and_expand(dh, enc + recipient_public_key_raw)
    ctx = _key_schedule_base(shared_secret, info)
    return HPKERecipient(ctx)
