from __future__ import annotations

import os
import struct

import httpx
import pytest

from malibu_sdk.ehbp import (
    EHBPDecryptStream,
    ResponseAEAD,
    derive_response_keys,
    parse_ohttp_keys,
)
from malibu_sdk.errors import EHBPErrorCode, MalibuEHBPError


class _BytesStream(httpx.SyncByteStream):
    def __init__(self, data: bytes) -> None:
        self._data = data

    def __iter__(self):
        yield self._data


def _make_encrypted_response(chunks: list[bytes], *, include_final: bool = True):
    exp = os.urandom(32)
    enc = os.urandom(32)
    nonce = os.urandom(32)
    km = derive_response_keys(exp, enc, nonce)
    aead = ResponseAEAD(km)
    out = bytearray()
    for c in chunks:
        ct = aead.seal(c)
        out.extend(struct.pack(">I", len(ct)))
        out.extend(ct)
    if include_final:
        final_ct = aead.seal(b"")
        out.extend(struct.pack(">I", len(final_ct)))
        out.extend(final_ct)
    aead.zeroize()

    dec_aead = ResponseAEAD(km)
    km.zeroize()
    return bytes(out), dec_aead


def test_streaming_sse_chunks_delivered_incrementally() -> None:
    chunks = [
        b'data: {"delta":"one"}\n\n',
        b'data: {"delta":"two"}\n\n',
        b"data: [DONE]\n\n",
    ]
    cipher, aead = _make_encrypted_response(chunks, include_final=True)
    got = list(EHBPDecryptStream(_BytesStream(cipher), aead))
    assert got == chunks


def test_tampered_ciphertext_rejected() -> None:
    cipher, aead = _make_encrypted_response([b'{"ok":true}'], include_final=True)
    tampered = bytearray(cipher)
    tampered[8] ^= 0x01
    with pytest.raises(MalibuEHBPError) as exc_info:
        b"".join(EHBPDecryptStream(_BytesStream(bytes(tampered)), aead))
    assert exc_info.value.code == EHBPErrorCode.AEAD_DECRYPT_FAILED


def test_truncated_stream_without_final_frame_rejected() -> None:
    cipher, aead = _make_encrypted_response([b'{"partial":true}'], include_final=False)
    with pytest.raises(MalibuEHBPError) as exc_info:
        b"".join(
            EHBPDecryptStream(
                _BytesStream(cipher), aead, require_frame=True, require_final_frame=True
            )
        )
    assert exc_info.value.code == EHBPErrorCode.FRAMING_TRUNCATED


def test_trailing_unauthenticated_bytes_rejected() -> None:
    cipher, aead = _make_encrypted_response([b'{"ok":true}'], include_final=True)
    with pytest.raises(MalibuEHBPError) as exc_info:
        b"".join(EHBPDecryptStream(_BytesStream(cipher + b"\xde\xad"), aead))
    assert exc_info.value.code == EHBPErrorCode.FRAMING_TRUNCATED


def test_unsupported_suite_in_ohttp_keys_rejected() -> None:
    bad = bytearray(41)
    bad[0] = 1
    bad[1] = 0x00
    bad[2] = 0x10  # P-256 instead of X25519
    with pytest.raises(MalibuEHBPError) as exc_info:
        parse_ohttp_keys(bytes(bad))
    assert exc_info.value.code == EHBPErrorCode.UNSUPPORTED_SUITE
