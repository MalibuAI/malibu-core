"""Canonical EHBP error codes and exception class."""

from __future__ import annotations

from enum import Enum


class EHBPErrorCode(str, Enum):
    INVALID_KEY_CONFIG = "INVALID_KEY_CONFIG"
    UNSUPPORTED_SUITE = "UNSUPPORTED_SUITE"
    INVALID_ENCAPSULATED_KEY = "INVALID_ENCAPSULATED_KEY"
    HPKE_SETUP_FAILED = "HPKE_SETUP_FAILED"
    MISSING_RESPONSE_NONCE = "MISSING_RESPONSE_NONCE"
    UNEXPECTED_REDIRECT = "UNEXPECTED_REDIRECT"
    INVALID_RESPONSE_NONCE = "INVALID_RESPONSE_NONCE"
    DUPLICATE_RESPONSE_NONCE = "DUPLICATE_RESPONSE_NONCE"
    KEY_CONFIG_MISMATCH = "KEY_CONFIG_MISMATCH"
    FRAMING_TRUNCATED = "FRAMING_TRUNCATED"
    CHUNK_TOO_LARGE = "CHUNK_TOO_LARGE"
    AEAD_DECRYPT_FAILED = "AEAD_DECRYPT_FAILED"
    SEQUENCE_OVERFLOW = "SEQUENCE_OVERFLOW"
    INVALID_INPUT = "INVALID_INPUT"
    ATTESTATION_FAILED = "ATTESTATION_FAILED"
    INSECURE_TRANSPORT = "INSECURE_TRANSPORT"


class MalibuEHBPError(Exception):
    """Raised when EHBP encryption, framing, key discovery, or attestation fails."""

    def __init__(self, code: EHBPErrorCode, message: str) -> None:
        super().__init__(f"{code.value}: {message}")
        self.code = code
        self.detail = message
