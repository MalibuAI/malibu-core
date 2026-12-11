from __future__ import annotations

import json
import struct
from pathlib import Path

import httpx

from malibu_sdk.ehbp import (
    EXPORT_LABEL,
    EXPORT_LENGTH,
    HPKE_REQUEST_INFO,
    EHBPDecryptStream,
    ResponseAEAD,
    derive_response_keys,
    parse_ohttp_keys,
    seal_request_body,
)
from malibu_sdk.hpke import setup_base_recipient, setup_base_sender

VECTORS = json.loads(
    (Path(__file__).resolve().parents[2] / "test-vectors" / "ehbp-vectors.json").read_text("utf-8")
)


class _ChunkedByteStream(httpx.SyncByteStream):
    def __init__(self, data: bytes, chunk_size: int = 17) -> None:
        self._data = data
        self._chunk_size = chunk_size

    def __iter__(self):
        for i in range(0, len(self._data), self._chunk_size):
            yield self._data[i : i + self._chunk_size]


def test_parse_ohttp_keys_matches_go_vector() -> None:
    raw = bytes.fromhex(VECTORS["key_config"]["ohttp_keys_hex"])
    parsed = parse_ohttp_keys(raw)
    assert parsed.key_id == VECTORS["key_config"]["key_id"]
    assert parsed.public_key.hex() == VECTORS["key_config"]["public_key_hex"]
    assert parsed.sha256_hex == VECTORS["key_config"]["ohttp_keys_sha256"]
    assert parsed.fingerprint == VECTORS["key_config"]["fingerprint"]


def test_derive_response_keys_matches_go_vector() -> None:
    v = VECTORS["response_key_derivation"]
    km = derive_response_keys(
        bytes.fromhex(v["exported_secret_hex"]),
        bytes.fromhex(v["request_enc_hex"]),
        bytes.fromhex(v["response_nonce_hex"]),
    )
    assert km.key.hex() == v["derived_key_hex"]
    assert km.nonce_base.hex() == v["derived_nonce_base_hex"]

    aead = ResponseAEAD(km)
    assert aead.nonce_for_seq(0).hex() == v["seq0_nonce_hex"]
    assert aead.nonce_for_seq(1).hex() == v["seq1_nonce_hex"]
    assert aead.nonce_for_seq(256).hex() == v["seq256_nonce_hex"]
    km.zeroize()
    aead.zeroize()


def test_decrypt_go_sealed_request_and_export_secret() -> None:
    enc = bytes.fromhex(VECTORS["roundtrip"]["encap_key_hex"])
    priv = bytes.fromhex(VECTORS["key_config"]["private_key_hex"])
    pub = bytes.fromhex(VECTORS["key_config"]["public_key_hex"])
    framed = bytes.fromhex(VECTORS["roundtrip"]["request_ciphertext_hex"])

    recipient = setup_base_recipient(enc, priv, pub, HPKE_REQUEST_INFO)
    (chunk_len,) = struct.unpack(">I", framed[:4])
    pt = recipient.open(b"", framed[4 : 4 + chunk_len])
    assert pt.decode("utf-8") == VECTORS["roundtrip"]["request_plaintext"]

    exported = recipient.export_secret(EXPORT_LABEL, EXPORT_LENGTH)
    assert exported.hex() == VECTORS["roundtrip"]["exported_secret_hex"]
    recipient.zeroize()


def test_decrypt_go_sealed_sse_response_stream() -> None:
    km = derive_response_keys(
        bytes.fromhex(VECTORS["roundtrip"]["exported_secret_hex"]),
        bytes.fromhex(VECTORS["roundtrip"]["encap_key_hex"]),
        bytes.fromhex(VECTORS["roundtrip"]["response_nonce_hex"]),
    )
    aead = ResponseAEAD(km)
    km.zeroize()

    cipher_bytes = bytes.fromhex(VECTORS["roundtrip"]["response_ciphertext_hex"])
    stream = EHBPDecryptStream(_ChunkedByteStream(cipher_bytes, chunk_size=13), aead)
    plaintext = b"".join(stream).decode("utf-8")
    assert plaintext == VECTORS["roundtrip"]["response_plaintext"]


def test_python_sender_recipient_roundtrip() -> None:
    priv = bytes.fromhex(VECTORS["key_config"]["private_key_hex"])
    pub = bytes.fromhex(VECTORS["key_config"]["public_key_hex"])
    msg = b"confidential inference payload"

    sender = setup_base_sender(pub, HPKE_REQUEST_INFO)
    ct = sender.seal(b"", msg)
    sender_exp = sender.export_secret(EXPORT_LABEL, EXPORT_LENGTH)

    recipient = setup_base_recipient(sender.enc, priv, pub, HPKE_REQUEST_INFO)
    pt = recipient.open(b"", ct)
    recipient_exp = recipient.export_secret(EXPORT_LABEL, EXPORT_LENGTH)

    assert pt == msg
    assert sender_exp == recipient_exp

    sealed = seal_request_body(pub, msg)
    assert len(sealed.encap_key_hex) == 64
    assert len(sealed.ciphertext) > len(msg)
    sealed.zeroize()
    sender.zeroize()
    recipient.zeroize()
