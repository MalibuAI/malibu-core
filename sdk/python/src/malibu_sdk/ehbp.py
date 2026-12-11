"""RFC 9458 / Malibu EHBP key config parsing, response key derivation, and streaming framing."""

from __future__ import annotations

import hashlib
import struct
from collections.abc import AsyncIterator, Iterator
from dataclasses import dataclass

import httpx
from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.asymmetric.x25519 import X25519PublicKey
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from .errors import EHBPErrorCode, MalibuEHBPError
from .hpke import (
    AEAD_ID_AES256_GCM,
    KDF_ID_HKDF_SHA256,
    KEM_ID_DHKEM_X25519,
    hkdf_expand,
    hkdf_extract,
    setup_base_sender,
)

ENCAPSULATED_KEY_HEADER = "Ehbp-Encapsulated-Key"
RESPONSE_NONCE_HEADER = "Ehbp-Response-Nonce"
KEYS_MEDIA_TYPE = "application/ohttp-keys"
KEYS_PATH = "/.well-known/hpke-keys"
ATTESTATION_PATH = "/v1/ehbp/attestation"
PROBLEM_JSON_MEDIA_TYPE = "application/problem+json"
KEY_CONFIG_PROBLEM_TYPE = "urn:ietf:params:ehbp:error:key-config"

HPKE_REQUEST_INFO = b"ehbp request"
EXPORT_LABEL = b"ehbp response"
RESPONSE_KEY_LABEL = b"key"
RESPONSE_NONCE_LABEL = b"nonce"

EXPORT_LENGTH = 32
REQUEST_ENC_LENGTH = 32
RESPONSE_NONCE_LENGTH = 32
AES256_KEY_LENGTH = 32
AES_GCM_NONCE_LENGTH = 12

MAX_CHUNK_BYTES = 64 * 1024 * 1024
MAX_DISCOVERY_BYTES = 64 * 1024
MAX_CONSECUTIVE_EMPTY_FRAMES = 100_000
_REQUEST_CHUNK_SIZE = 16_384
_MAX_SEQ = (1 << 64) - 1


def is_reserved_ehbp_header(name: str) -> bool:
    lower = name.lower()
    return lower in (
        ENCAPSULATED_KEY_HEADER.lower(),
        RESPONSE_NONCE_HEADER.lower(),
    )


def is_media_type(content_type: str | None, expected: str) -> bool:
    if not content_type:
        return False
    base = content_type.split(";", 1)[0].strip().lower()
    return base == expected.lower()


@dataclass(frozen=True)
class ParsedOhttpKeyConfig:
    key_id: int
    kem_id: int
    kdf_id: int
    aead_id: int
    public_key: bytes
    raw_config: bytes
    sha256_hex: str
    fingerprint: str


def parse_ohttp_keys(data: bytes) -> ParsedOhttpKeyConfig:
    """Parse RFC 9458 application/ohttp-keys matching ehbp.UnmarshalPublicConfig."""
    if len(data) < 3:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_KEY_CONFIG, "key config too short")
    key_id = data[0]
    (kem_id,) = struct.unpack(">H", data[1:3])
    if kem_id != KEM_ID_DHKEM_X25519:
        raise MalibuEHBPError(
            EHBPErrorCode.UNSUPPORTED_SUITE,
            f"unsupported KEM: 0x{kem_id:04x}",
        )
    pk_size = 32
    if len(data) < 3 + pk_size + 2:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_KEY_CONFIG, "truncated key config")
    public_key = bytes(data[3 : 3 + pk_size])
    (suites_len,) = struct.unpack(">H", data[3 + pk_size : 3 + pk_size + 2])
    suites_start = 3 + pk_size + 2
    if len(data) < suites_start + suites_len:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_KEY_CONFIG, "truncated cipher suites")
    if suites_len == 0 or suites_len % 4 != 0:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_KEY_CONFIG,
            f"invalid cipher suites length: {suites_len}",
        )
    if suites_len != 4:
        raise MalibuEHBPError(
            EHBPErrorCode.UNSUPPORTED_SUITE,
            f"expected exactly one cipher suite, got {suites_len // 4}",
        )
    kdf_id, aead_id = struct.unpack(">HH", data[suites_start : suites_start + 4])
    if kdf_id != KDF_ID_HKDF_SHA256 or aead_id != AEAD_ID_AES256_GCM:
        raise MalibuEHBPError(
            EHBPErrorCode.UNSUPPORTED_SUITE,
            f"unsupported cipher suite: KDF=0x{kdf_id:04x}, AEAD=0x{aead_id:04x}",
        )
    try:
        X25519PublicKey.from_public_bytes(public_key)
    except Exception as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_KEY_CONFIG, "invalid X25519 public key"
        ) from exc

    raw_config = bytes(data)
    sha256_hex = hashlib.sha256(raw_config).hexdigest()
    return ParsedOhttpKeyConfig(
        key_id=key_id,
        kem_id=kem_id,
        kdf_id=kdf_id,
        aead_id=aead_id,
        public_key=public_key,
        raw_config=raw_config,
        sha256_hex=sha256_hex,
        fingerprint=sha256_hex[:16],
    )


@dataclass
class ResponseKeyMaterial:
    key: bytearray
    nonce_base: bytearray

    def zeroize(self) -> None:
        for i in range(len(self.key)):
            self.key[i] = 0
        for i in range(len(self.nonce_base)):
            self.nonce_base[i] = 0


def derive_response_keys(
    exported_secret: bytes, request_enc: bytes, response_nonce: bytes
) -> ResponseKeyMaterial:
    """Derive response AES-256-GCM key and 12-byte nonce base per EHBP / RFC 9458."""
    if len(exported_secret) != EXPORT_LENGTH:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT,
            f"exported secret must be {EXPORT_LENGTH} bytes, got {len(exported_secret)}",
        )
    if len(request_enc) != REQUEST_ENC_LENGTH:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT,
            f"request enc must be {REQUEST_ENC_LENGTH} bytes, got {len(request_enc)}",
        )
    if len(response_nonce) != RESPONSE_NONCE_LENGTH:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT,
            f"response nonce must be {RESPONSE_NONCE_LENGTH} bytes, got {len(response_nonce)}",
        )

    salt = request_enc + response_nonce
    prk = hkdf_extract(salt, exported_secret)
    key = hkdf_expand(prk, RESPONSE_KEY_LABEL, AES256_KEY_LENGTH)
    nonce_base = hkdf_expand(prk, RESPONSE_NONCE_LABEL, AES_GCM_NONCE_LENGTH)
    return ResponseKeyMaterial(key=bytearray(key), nonce_base=bytearray(nonce_base))


class ResponseAEAD:
    """AES-256-GCM response cipher with monotonic sequence-based nonce computation."""

    def __init__(self, km: ResponseKeyMaterial) -> None:
        if len(km.key) != AES256_KEY_LENGTH or len(km.nonce_base) != AES_GCM_NONCE_LENGTH:
            raise MalibuEHBPError(EHBPErrorCode.INVALID_INPUT, "invalid response key material")
        self._aead = AESGCM(bytes(km.key))
        self._nonce_base = bytearray(km.nonce_base)
        self._seq = 0

    def nonce_for_seq(self, seq: int) -> bytes:
        nonce = bytearray(self._nonce_base)
        for i in range(8):
            nonce[AES_GCM_NONCE_LENGTH - 1 - i] ^= (seq >> (i * 8)) & 0xFF
        return bytes(nonce)

    def seal(self, plaintext: bytes, aad: bytes = b"") -> bytes:
        if self._seq >= _MAX_SEQ:
            raise MalibuEHBPError(
                EHBPErrorCode.SEQUENCE_OVERFLOW, "response chunk sequence overflow"
            )
        nonce = self.nonce_for_seq(self._seq)
        self._seq += 1
        return self._aead.encrypt(nonce, plaintext, aad)

    def open(self, ciphertext: bytes, aad: bytes = b"") -> bytes:
        if self._seq >= _MAX_SEQ:
            raise MalibuEHBPError(
                EHBPErrorCode.SEQUENCE_OVERFLOW, "response chunk sequence overflow"
            )
        nonce = self.nonce_for_seq(self._seq)
        try:
            plaintext = self._aead.decrypt(nonce, ciphertext, aad)
        except InvalidTag as exc:
            raise MalibuEHBPError(
                EHBPErrorCode.AEAD_DECRYPT_FAILED, "decrypt response chunk failed"
            ) from exc
        self._seq += 1
        return plaintext

    def zeroize(self) -> None:
        for i in range(len(self._nonce_base)):
            self._nonce_base[i] = 0


@dataclass
class SealedRequest:
    encap_key_hex: str
    request_enc: bytes
    ciphertext: bytes
    exported_secret: bytearray

    def zeroize(self) -> None:
        for i in range(len(self.exported_secret)):
            self.exported_secret[i] = 0


def seal_request_body(public_key_raw: bytes, plaintext: bytes) -> SealedRequest:
    """Encrypt a non-empty request body into 4-byte length-prefixed HPKE chunks."""
    if not plaintext:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_INPUT, "plaintext must not be empty")

    sender = setup_base_sender(public_key_raw, HPKE_REQUEST_INFO)
    try:
        exported_secret = sender.export_secret(EXPORT_LABEL, EXPORT_LENGTH)
        out = bytearray()
        for off in range(0, len(plaintext), _REQUEST_CHUNK_SIZE):
            chunk = plaintext[off : off + _REQUEST_CHUNK_SIZE]
            sealed = sender.seal(b"", chunk)
            out.extend(struct.pack(">I", len(sealed)))
            out.extend(sealed)
        return SealedRequest(
            encap_key_hex=sender.enc.hex(),
            request_enc=sender.enc,
            ciphertext=bytes(out),
            exported_secret=bytearray(exported_secret),
        )
    finally:
        sender.zeroize()


def parse_response_nonce_headers(nonce_values: list[str]) -> bytes:
    if not nonce_values:
        raise MalibuEHBPError(
            EHBPErrorCode.MISSING_RESPONSE_NONCE,
            f"missing {RESPONSE_NONCE_HEADER} header",
        )
    if len(nonce_values) > 1 or "," in nonce_values[0]:
        raise MalibuEHBPError(
            EHBPErrorCode.DUPLICATE_RESPONSE_NONCE,
            f"duplicate {RESPONSE_NONCE_HEADER} header",
        )
    raw_hex = nonce_values[0].strip()
    if not raw_hex:
        raise MalibuEHBPError(
            EHBPErrorCode.MISSING_RESPONSE_NONCE,
            f"missing {RESPONSE_NONCE_HEADER} header",
        )
    try:
        nonce = bytes.fromhex(raw_hex)
    except ValueError as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_RESPONSE_NONCE,
            f"invalid {RESPONSE_NONCE_HEADER} hex",
        ) from exc
    if len(nonce) != RESPONSE_NONCE_LENGTH:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_RESPONSE_NONCE,
            f"invalid {RESPONSE_NONCE_HEADER} length: expected {RESPONSE_NONCE_LENGTH}, got {len(nonce)}",
        )
    return nonce


class _FrameDecoderState:
    """Shared incremental frame decoder state machine for sync and async streams."""

    def __init__(
        self,
        aead: ResponseAEAD,
        *,
        require_frame: bool = True,
        require_final_frame: bool = True,
    ) -> None:
        self.aead = aead
        self.require_frame = require_frame
        self.require_final_frame = require_final_frame
        self.buf = bytearray()
        self.authenticated = False
        self.saw_final_frame = False
        self.empty_frames = 0

    def feed(self, data: bytes) -> list[bytes]:
        if not data:
            return []
        if self.saw_final_frame:
            raise MalibuEHBPError(
                EHBPErrorCode.FRAMING_TRUNCATED,
                "unexpected trailing data after authenticated end-of-stream frame",
            )
        self.buf.extend(data)
        outputs: list[bytes] = []

        while True:
            if len(self.buf) < 4:
                break
            (chunk_len,) = struct.unpack(">I", self.buf[:4])
            if chunk_len == 0:
                del self.buf[:4]
                self.empty_frames += 1
                if self.empty_frames > MAX_CONSECUTIVE_EMPTY_FRAMES:
                    raise MalibuEHBPError(
                        EHBPErrorCode.FRAMING_TRUNCATED, "excessive empty frames"
                    )
                continue
            self.empty_frames = 0
            if chunk_len > MAX_CHUNK_BYTES:
                raise MalibuEHBPError(
                    EHBPErrorCode.CHUNK_TOO_LARGE,
                    "encrypted response chunk exceeds 64 MiB limit",
                )
            if len(self.buf) < 4 + chunk_len:
                break

            ciphertext = bytes(self.buf[4 : 4 + chunk_len])
            del self.buf[: 4 + chunk_len]
            plaintext = self.aead.open(ciphertext, b"")
            self.authenticated = True

            if len(plaintext) == 0:
                self.saw_final_frame = True
                if len(self.buf) > 0:
                    raise MalibuEHBPError(
                        EHBPErrorCode.FRAMING_TRUNCATED,
                        "unexpected trailing data after authenticated end-of-stream frame",
                    )
                break
            outputs.append(plaintext)

        return outputs

    def finish(self) -> None:
        if len(self.buf) > 0:
            raise MalibuEHBPError(
                EHBPErrorCode.FRAMING_TRUNCATED, "truncated encrypted response frame"
            )
        if self.require_frame and not self.authenticated:
            raise MalibuEHBPError(
                EHBPErrorCode.FRAMING_TRUNCATED,
                "response ended before any authenticated frame",
            )
        if self.require_final_frame and not self.saw_final_frame:
            raise MalibuEHBPError(
                EHBPErrorCode.FRAMING_TRUNCATED,
                "response stream truncated before authenticated end-of-stream frame",
            )


class EHBPDecryptStream(httpx.SyncByteStream):
    """Sync httpx byte stream that incrementally decrypts EHBP response chunks."""

    def __init__(
        self,
        upstream: httpx.SyncByteStream,
        aead: ResponseAEAD,
        *,
        require_frame: bool = True,
        require_final_frame: bool = True,
    ) -> None:
        self._upstream = upstream
        self._decoder = _FrameDecoderState(
            aead,
            require_frame=require_frame,
            require_final_frame=require_final_frame,
        )

    def __iter__(self) -> Iterator[bytes]:
        try:
            for chunk in self._upstream:
                for pt in self._decoder.feed(chunk):
                    yield pt
            self._decoder.finish()
        finally:
            self._decoder.aead.zeroize()

    def close(self) -> None:
        self._decoder.aead.zeroize()
        self._upstream.close()


class AsyncEHBPDecryptStream(httpx.AsyncByteStream):
    """Async httpx byte stream that incrementally decrypts EHBP response chunks."""

    def __init__(
        self,
        upstream: httpx.AsyncByteStream,
        aead: ResponseAEAD,
        *,
        require_frame: bool = True,
        require_final_frame: bool = True,
    ) -> None:
        self._upstream = upstream
        self._decoder = _FrameDecoderState(
            aead,
            require_frame=require_frame,
            require_final_frame=require_final_frame,
        )

    async def __aiter__(self) -> AsyncIterator[bytes]:
        try:
            async for chunk in self._upstream:
                for pt in self._decoder.feed(chunk):
                    yield pt
            self._decoder.finish()
        finally:
            self._decoder.aead.zeroize()

    async def aclose(self) -> None:
        self._decoder.aead.zeroize()
        await self._upstream.aclose()
