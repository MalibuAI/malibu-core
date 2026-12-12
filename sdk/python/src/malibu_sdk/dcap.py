"""Full Intel DCAP ECDSA-P256 quote and PCK certificate chain verification."""

from __future__ import annotations

import base64
import datetime
import hashlib
import hmac
import struct
from dataclasses import dataclass

from cryptography import x509
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.asymmetric.utils import encode_dss_signature
from cryptography.x509.oid import ExtensionOID, NameOID, ObjectIdentifier

from .errors import EHBPErrorCode, MalibuEHBPError

# DER of the pinned Intel SGX Root CA (certificates.trustedservices.intel.com).
_INTEL_SGX_ROOT_CA_DER_B64 = (
    "MIICjzCCAjSgAwIBAgIUImUM1lqdNInzg7SVUr9QGzknBqwwCgYIKoZIzj0EAwIw"
    "aDEaMBgGA1UEAwwRSW50ZWwgU0dYIFJvb3QgQ0ExGjAYBgNVBAoMEUludGVsIENv"
    "cnBvcmF0aW9uMRQwEgYDVQQHDAtTYW50YSBDbGFyYTELMAkGA1UECAwCQ0ExCzAJ"
    "BgNVBAYTAlVTMB4XDTE4MDUyMTEwNDUxMFoXDTQ5MTIzMTIzNTk1OVowaDEaMBgG"
    "A1UEAwwRSW50ZWwgU0dYIFJvb3QgQ0ExGjAYBgNVBAoMEUludGVsIENvcnBvcmF0"
    "aW9uMRQwEgYDVQQHDAtTYW50YSBDbGFyYTELMAkGA1UECAwCQ0ExCzAJBgNVBAYT"
    "AlVTMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEC6nEwMDIYZOj/iPWsCzaEKi7"
    "1OiOSLRFhWGjbnBVJfVnkY4u3IjkDYYL0MxO4mqsyYjlBalTVYxFP2sJBK5zlKOB"
    "uzCBuDAfBgNVHSMEGDAWgBQiZQzWWp00ifODtJVSv1AbOScGrDBSBgNVHR8ESzBJ"
    "MEegRaBDhkFodHRwczovL2NlcnRpZmljYXRlcy50cnVzdGVkc2VydmljZXMuaW50"
    "ZWwuY29tL0ludGVsU0dYUm9vdENBLmRlcjAdBgNVHQ4EFgQUImUM1lqdNInzg7SV"
    "Ur9QGzknBqwwDgYDVR0PAQH/BAQDAgEGMBIGA1UdEwEB/wQIMAYBAf8CAQEwCgYI"
    "KoZIzj0EAwIDSQAwRgIhAOW/5QkR+S9CiSDcNoowLuPRLsWGf/Yi7GSX94BgwTwg"
    "AiEA4J0lrHoMs+Xo5o/sX6O9QWxHRAvZUGOdRQ7cvqRXaqI="
)

INTEL_SGX_ROOT_CA_SHA256 = "44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3"

_TD_QE_MRSIGNER = bytes.fromhex("dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5")
_TD_QE_ISVPRODID = 2
_TD_QE_ATTRIBUTES = bytes.fromhex("11000000000000000000000000000000")
_TD_QE_ATTRIBUTES_MASK = bytes.fromhex("fbffffffffffffff0000000000000000")
_TD_QE_MISCSELECT = 0
_TD_QE_MISCSELECT_MASK = 0xFFFFFFFF
_TD_QE_MIN_ISVSVN = 4

_PCK_LEAF_CN = "Intel SGX PCK Certificate"
_PCK_CA_CNS = frozenset({"Intel SGX PCK Platform CA", "Intel SGX PCK Processor CA"})
_INTEL_QE_VENDOR_ID = bytes.fromhex("939a7233f79c4ca9940a0db3957f0607")
_SGX_EXTENSION_OID = ObjectIdentifier("1.2.840.113741.1.13.1")
_ALLOWED_CRITICAL_OIDS = frozenset({ExtensionOID.BASIC_CONSTRAINTS, ExtensionOID.KEY_USAGE})

REPORT_DATA_SIZE = 64
MEASUREMENT_BYTES = 48
MEASUREMENT_HEX_LENGTH = 96
MAX_QUOTE_BYTES = 64 * 1024
_MAX_CHAIN_BYTES = 32 * 1024

_HEADER_SIZE = 48
_TEE_TYPE_TDX = 0x00000081
_TD10_BODY_SIZE = 584
_TD15_BODY_SIZE = 648
_MRSIGNERSEAM_OFFSET = 64
_SEAM_ATTR_OFFSET = 112
_TD_ATTR_OFFSET = 120
_MRTD_OFFSET = 136
_MRCONFIGID_OFFSET = 184
_MROWNER_OFFSET = 232
_MROWNERCONFIG_OFFSET = 280
_RTMR0_OFFSET = 328
_REPORT_DATA_OFFSET = 520

_SIG_SIZE = 64
_PUBKEY_SIZE = 64
_QE_REPORT_SIZE = 384
_QE_MISCSELECT_OFFSET = 16
_QE_ATTRIBUTES_OFFSET = 48
_QE_MRSIGNER_OFFSET = 128
_QE_ISVPRODID_OFFSET = 256
_QE_ISVSVN_OFFSET = 258
_QE_REPORT_DATA_OFFSET = 320
_CERT_TYPE_QE_REPORT = 6
_CERT_TYPE_PCK_CHAIN = 5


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
class VerifiedDCAPQuote:
    version: int
    report_data: bytes
    measurements: TDXMeasurements
    root_sha256: str


def _fail(msg: str) -> None:
    raise MalibuEHBPError(EHBPErrorCode.ATTESTATION_FAILED, msg)


class _Reader:
    def __init__(self, buf: bytes, off: int = 0) -> None:
        self.buf = buf
        self.off = off

    def take(self, n: int, what: str) -> bytes:
        if n < 0 or self.off + n > len(self.buf):
            _fail(f"TDX quote truncated reading {what}")
        out = self.buf[self.off : self.off + n]
        self.off += n
        return out

    def u16(self, what: str) -> int:
        return struct.unpack("<H", self.take(2, what))[0]

    def u32(self, what: str) -> int:
        (val,) = struct.unpack("<I", self.take(4, what))
        if val > MAX_QUOTE_BYTES:
            _fail(f"TDX quote {what} length exceeds limit")
        return val


def _raw_ecdsa_sig_to_der(sig64: bytes) -> bytes:
    r = int.from_bytes(sig64[:32], "big")
    s = int.from_bytes(sig64[32:], "big")
    return encode_dss_signature(r, s)


def _load_p256_pubkey_from_xy(xy64: bytes, what: str) -> ec.EllipticCurvePublicKey:
    try:
        return ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), b"\x04" + xy64)
    except Exception as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, f"{what} is not a valid P-256 point"
        ) from exc


def _parse_pem_chain(pem_bytes: bytes) -> list[x509.Certificate]:
    trimmed = pem_bytes.rstrip(b"\x00")
    try:
        text = trimmed.decode("ascii")
    except UnicodeDecodeError as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "PCK certificate chain is not ASCII PEM"
        ) from exc

    certs: list[x509.Certificate] = []
    in_block = False
    b64_lines: list[str] = []
    for raw_line in text.split("\n"):
        line = raw_line[:-1] if raw_line.endswith("\r") else raw_line
        if not in_block and line == "":
            continue
        if not in_block and line == "-----BEGIN CERTIFICATE-----":
            in_block = True
            b64_lines = []
        elif in_block and line == "-----END CERTIFICATE-----":
            try:
                der = base64.b64decode("".join(b64_lines), validate=True)
                certs.append(x509.load_der_x509_certificate(der))
            except Exception as exc:
                raise MalibuEHBPError(
                    EHBPErrorCode.ATTESTATION_FAILED, "malformed certificate in PCK chain"
                ) from exc
            in_block = False
        elif in_block and line:
            b64_lines.append(line)
        else:
            _fail("PCK certificate chain contains malformed PEM data")
    if in_block:
        _fail("PCK certificate chain has unterminated PEM block")
    return certs


def _cert_cn(cert: x509.Certificate) -> str:
    attrs = cert.subject.get_attributes_for_oid(NameOID.COMMON_NAME)
    if len(attrs) > 1:
        _fail("certificate has multiple CNs")
    return str(attrs[0].value) if attrs else ""


def _assert_p256_ecdsa_cert(cert: x509.Certificate, label: str) -> ec.EllipticCurvePublicKey:
    pub = cert.public_key()
    if not isinstance(pub, ec.EllipticCurvePublicKey) or not isinstance(pub.curve, ec.SECP256R1):
        _fail(f"{label} public key is not ECDSA P-256")
    for ext in cert.extensions:
        if ext.critical and ext.oid not in _ALLOWED_CRITICAL_OIDS:
            _fail(f"{label} has unknown critical extension {ext.oid.dotted_string}")
    return pub


def _verify_cert_signature(cert: x509.Certificate, issuer: x509.Certificate, label: str) -> None:
    if cert.issuer != issuer.subject:
        _fail(f"{label} issuer does not match parent subject")
    issuer_pub = _assert_p256_ecdsa_cert(issuer, "issuer")
    try:
        issuer_pub.verify(
            cert.signature,
            cert.tbs_certificate_bytes,
            ec.ECDSA(hashes.SHA256()),
        )
    except InvalidSignature as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, f"{label} signature verification failed"
        ) from exc


def _pinned_intel_root() -> tuple[x509.Certificate, bytes]:
    der = base64.b64decode(_INTEL_SGX_ROOT_CA_DER_B64)
    if hashlib.sha256(der).hexdigest() != INTEL_SGX_ROOT_CA_SHA256:
        _fail("pinned Intel SGX Root CA fingerprint mismatch")
    return x509.load_der_x509_certificate(der), der


# Allowed 8-byte TDATTRIBUTES mask: SEPT_VE_DISABLE (bit 28), PKS (bit 30),
# KL (bit 31), PERFMON (bit 63). DEBUG, reserved TUD, MIGRATABLE, TPA, and
# all other reserved bits are rejected.
_ALLOWED_TD_ATTRIBUTES_MASK = bytes([0x00, 0x00, 0x00, 0xD0, 0x00, 0x00, 0x00, 0x80])


def verify_dcap_quote(
    raw: bytes,
    now: datetime.datetime | None = None,
) -> VerifiedDCAPQuote:
    """Verify Intel TDX v4/v5 quote using full DCAP ECDSA-P256 and PCK chain verification against the pinned Intel SGX Root CA."""
    if len(raw) < _HEADER_SIZE or len(raw) > MAX_QUOTE_BYTES:
        _fail("TDX quote length invalid")

    version, att_key_type, tee_type = struct.unpack_from("<HHI", raw, 0)
    if version not in (4, 5):
        _fail(f"unsupported TDX quote version: {version}")
    if att_key_type != 2:
        _fail("unsupported TDX attestation key type (want ECDSA-P256)")
    if tee_type != _TEE_TYPE_TDX:
        _fail("quote TEE type is not Intel TDX")
    if not hmac.compare_digest(raw[12:28], _INTEL_QE_VENDOR_ID):
        _fail("quote QE vendor ID is not Intel")

    r = _Reader(raw, _HEADER_SIZE)
    if version == 4:
        body = r.take(_TD10_BODY_SIZE, "TD report body")
    else:
        body_type = r.u16("v5 body_type")
        body_size = r.u32("v5 body_size")
        if not ((body_type == 2 and body_size == _TD10_BODY_SIZE) or (body_type == 3 and body_size == _TD15_BODY_SIZE)):
            _fail(f"unsupported TDX v5 body_type {body_type} / body_size {body_size}")
        body = r.take(body_size, "TD report body")

    signed_data = raw[: r.off]
    sig_data = r.take(r.u32("signature data length"), "signature data")
    if any(b != 0 for b in raw[r.off :]):
        _fail("TDX quote has non-padding trailing bytes after signature data")

    s = _Reader(sig_data)
    quote_sig = s.take(_SIG_SIZE, "quote signature")
    attest_key = s.take(_PUBKEY_SIZE, "attestation key")
    if s.u16("certification data type") != _CERT_TYPE_QE_REPORT:
        _fail("quote does not embed QE report and PCK certificate chain (type 6)")
    cert_data = s.take(s.u32("certification data size"), "certification data")
    if s.off != len(sig_data):
        _fail("TDX quote signature data has trailing bytes")

    c = _Reader(cert_data)
    qe_report = c.take(_QE_REPORT_SIZE, "QE report")
    qe_report_sig = c.take(_SIG_SIZE, "QE report signature")
    qe_auth_data = c.take(c.u16("QE auth data length"), "QE auth data")
    if c.u16("PCK cert data type") != _CERT_TYPE_PCK_CHAIN:
        _fail("QE certification data does not embed PCK certificate chain (type 5)")
    chain_size = c.u32("PCK cert chain size")
    if chain_size > _MAX_CHAIN_BYTES:
        _fail("PCK certificate chain exceeds size limit")
    pck_chain_pem = c.take(chain_size, "PCK certificate chain")
    if c.off != len(cert_data):
        _fail("QE certification data has trailing bytes")

    # 1. Verify PCK certificate chain to pinned Intel SGX Root CA.
    root_cert, root_raw = _pinned_intel_root()

    certs = _parse_pem_chain(pck_chain_pem)
    if len(certs) not in (2, 3):
        _fail("PCK chain must have 2 or 3 certificates")
    if len(certs) == 3:
        embedded_root_der = certs[2].public_bytes(serialization.Encoding.DER)
        if not hmac.compare_digest(embedded_root_der, root_raw):
            _fail("embedded root certificate does not match pinned Intel SGX Root CA")

    leaf, ca = certs[0], certs[1]
    leaf_pub = _assert_p256_ecdsa_cert(leaf, "PCK leaf")
    _assert_p256_ecdsa_cert(ca, "PCK CA")
    _assert_p256_ecdsa_cert(root_cert, "Root CA")

    try:
        ca_bc = ca.extensions.get_extension_for_oid(ExtensionOID.BASIC_CONSTRAINTS).value
        ca_ku = ca.extensions.get_extension_for_oid(ExtensionOID.KEY_USAGE).value
    except x509.ExtensionNotFound as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "PCK CA missing BasicConstraints or KeyUsage"
        ) from exc
    if not ca_bc.ca or not ca_ku.key_cert_sign or _cert_cn(ca) not in _PCK_CA_CNS:
        _fail("PCK intermediate is not an Intel SGX PCK Platform/Processor CA")

    try:
        leaf_bc = leaf.extensions.get_extension_for_oid(ExtensionOID.BASIC_CONSTRAINTS).value
        leaf_is_ca = leaf_bc.ca
    except x509.ExtensionNotFound:
        leaf_is_ca = False
    try:
        leaf.extensions.get_extension_for_oid(_SGX_EXTENSION_OID)
        has_sgx_ext = True
    except x509.ExtensionNotFound:
        has_sgx_ext = False
    try:
        leaf_ku = leaf.extensions.get_extension_for_oid(ExtensionOID.KEY_USAGE).value
        leaf_dig_sig = leaf_ku.digital_signature
    except x509.ExtensionNotFound:
        leaf_dig_sig = True
    if leaf_is_ca or _cert_cn(leaf) != _PCK_LEAF_CN or not has_sgx_ext or not leaf_dig_sig:
        _fail("PCK leaf is not an Intel SGX PCK certificate")

    check_time = now if now is not None else datetime.datetime.now(datetime.timezone.utc)
    for cert, label in ((leaf, "PCK leaf"), (ca, "PCK CA"), (root_cert, "Root CA")):
        if check_time < cert.not_valid_before_utc or check_time > cert.not_valid_after_utc:
            _fail(f"{label} certificate outside validity window")

    _verify_cert_signature(ca, root_cert, "PCK CA")
    _verify_cert_signature(leaf, ca, "PCK leaf")

    # 2. Verify QE report signature under PCK leaf key and Intel TD_QE identity.
    try:
        leaf_pub.verify(_raw_ecdsa_sig_to_der(qe_report_sig), qe_report, ec.ECDSA(hashes.SHA256()))
    except InvalidSignature as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "QE report signature does not verify under PCK leaf key"
        ) from exc

    if not hmac.compare_digest(qe_report[_QE_MRSIGNER_OFFSET : _QE_MRSIGNER_OFFSET + 32], _TD_QE_MRSIGNER):
        _fail("QE report MRSIGNER is not Intel TD_QE")
    if struct.unpack_from("<H", qe_report, _QE_ISVPRODID_OFFSET)[0] != _TD_QE_ISVPRODID:
        _fail("QE report ISVPRODID is not Intel TD_QE (2)")
    for i in range(len(_TD_QE_ATTRIBUTES)):
        if (qe_report[_QE_ATTRIBUTES_OFFSET + i] & _TD_QE_ATTRIBUTES_MASK[i]) != _TD_QE_ATTRIBUTES[i]:
            _fail("QE report attributes do not match Intel TD_QE")
    if (struct.unpack_from("<I", qe_report, _QE_MISCSELECT_OFFSET)[0] & _TD_QE_MISCSELECT_MASK) != _TD_QE_MISCSELECT:
        _fail("QE report MISCSELECT does not match Intel TD_QE")
    if struct.unpack_from("<H", qe_report, _QE_ISVSVN_OFFSET)[0] < _TD_QE_MIN_ISVSVN:
        _fail(f"QE report ISVSVN is below minimum TD_QE version ({_TD_QE_MIN_ISVSVN})")

    # 3. Verify QE report_data binds attestation key + QE auth data.
    binding = hashlib.sha256(attest_key + qe_auth_data).digest()
    qe_rd = qe_report[_QE_REPORT_DATA_OFFSET : _QE_REPORT_DATA_OFFSET + 64]
    if not hmac.compare_digest(binding, qe_rd[:32]) or not hmac.compare_digest(qe_rd[32:], b"\x00" * 32):
        _fail("QE report_data does not bind quote attestation key")

    # 4. Verify quote ECDSA-P256 signature over header || TD report body.
    att_pub = _load_p256_pubkey_from_xy(attest_key, "quote attestation key")
    try:
        att_pub.verify(_raw_ecdsa_sig_to_der(quote_sig), signed_data, ec.ECDSA(hashes.SHA256()))
    except InvalidSignature as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED, "TDX quote ECDSA-P256 signature verification failed"
        ) from exc

    # 5. Enforce TD policy (Intel-signed TDX module, strict 8-byte TDATTRIBUTES mask, zero SEAMATTRIBUTES).
    if not hmac.compare_digest(body[_MRSIGNERSEAM_OFFSET : _MRSIGNERSEAM_OFFSET + MEASUREMENT_BYTES], b"\x00" * MEASUREMENT_BYTES):
        _fail("TDX policy violation: non-zero MRSIGNERSEAM")
    td_attrs = body[_TD_ATTR_OFFSET : _TD_ATTR_OFFSET + 8]
    if td_attrs[0] & 0x01:
        _fail("TDX policy violation: TD is in debug mode")
    if td_attrs[3] & 0x20:
        _fail("TDX policy violation: TD is migratable")
    for i in range(8):
        if td_attrs[i] & (~_ALLOWED_TD_ATTRIBUTES_MASK[i] & 0xFF):
            _fail(f"TDX policy violation: disallowed TDATTRIBUTES bit set at byte {i}")
    if not hmac.compare_digest(body[_SEAM_ATTR_OFFSET : _SEAM_ATTR_OFFSET + 8], b"\x00" * 8):
        _fail("TDX policy violation: non-zero SEAMATTRIBUTES")

    measurements = TDXMeasurements(
        mrtd=body[_MRTD_OFFSET : _MRTD_OFFSET + MEASUREMENT_BYTES].hex(),
        mrconfigid=body[_MRCONFIGID_OFFSET : _MRCONFIGID_OFFSET + MEASUREMENT_BYTES].hex(),
        mrowner=body[_MROWNER_OFFSET : _MROWNER_OFFSET + MEASUREMENT_BYTES].hex(),
        mrownerconfig=body[_MROWNERCONFIG_OFFSET : _MROWNERCONFIG_OFFSET + MEASUREMENT_BYTES].hex(),
        rtmr0=body[_RTMR0_OFFSET : _RTMR0_OFFSET + MEASUREMENT_BYTES].hex(),
        rtmr1=body[_RTMR0_OFFSET + 48 : _RTMR0_OFFSET + 96].hex(),
        rtmr2=body[_RTMR0_OFFSET + 96 : _RTMR0_OFFSET + 144].hex(),
        rtmr3=body[_RTMR0_OFFSET + 144 : _RTMR0_OFFSET + 192].hex(),
    )
    return VerifiedDCAPQuote(
        version=version,
        report_data=bytes(body[_REPORT_DATA_OFFSET : _REPORT_DATA_OFFSET + REPORT_DATA_SIZE]),
        measurements=measurements,
        root_sha256=hashlib.sha256(root_raw).hexdigest(),
    )
