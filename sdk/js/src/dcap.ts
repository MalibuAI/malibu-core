import {
  bytesToHex,
  concatBytes,
  constantTimeEqual,
  hexToBytes,
  isAllZero,
  readUint16LE,
  readUint32LE,
  sha256,
  toArrayBuffer,
} from "./bytes.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";

// DER of the pinned Intel SGX Root CA (certificates.trustedservices.intel.com).
const INTEL_SGX_ROOT_CA_DER_B64 =
  "MIICjzCCAjSgAwIBAgIUImUM1lqdNInzg7SVUr9QGzknBqwwCgYIKoZIzj0EAwIw" +
  "aDEaMBgGA1UEAwwRSW50ZWwgU0dYIFJvb3QgQ0ExGjAYBgNVBAoMEUludGVsIENv" +
  "cnBvcmF0aW9uMRQwEgYDVQQHDAtTYW50YSBDbGFyYTELMAkGA1UECAwCQ0ExCzAJ" +
  "BgNVBAYTAlVTMB4XDTE4MDUyMTEwNDUxMFoXDTQ5MTIzMTIzNTk1OVowaDEaMBgG" +
  "A1UEAwwRSW50ZWwgU0dYIFJvb3QgQ0ExGjAYBgNVBAoMEUludGVsIENvcnBvcmF0" +
  "aW9uMRQwEgYDVQQHDAtTYW50YSBDbGFyYTELMAkGA1UECAwCQ0ExCzAJBgNVBAYT" +
  "AlVTMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEC6nEwMDIYZOj/iPWsCzaEKi7" +
  "1OiOSLRFhWGjbnBVJfVnkY4u3IjkDYYL0MxO4mqsyYjlBalTVYxFP2sJBK5zlKOB" +
  "uzCBuDAfBgNVHSMEGDAWgBQiZQzWWp00ifODtJVSv1AbOScGrDBSBgNVHR8ESzBJ" +
  "MEegRaBDhkFodHRwczovL2NlcnRpZmljYXRlcy50cnVzdGVkc2VydmljZXMuaW50" +
  "ZWwuY29tL0ludGVsU0dYUm9vdENBLmRlcjAdBgNVHQ4EFgQUImUM1lqdNInzg7SV" +
  "Ur9QGzknBqwwDgYDVR0PAQH/BAQDAgEGMBIGA1UdEwEB/wQIMAYBAf8CAQEwCgYI" +
  "KoZIzj0EAwIDSQAwRgIhAOW/5QkR+S9CiSDcNoowLuPRLsWGf/Yi7GSX94BgwTwg" +
  "AiEA4J0lrHoMs+Xo5o/sX6O9QWxHRAvZUGOdRQ7cvqRXaqI=";

export const INTEL_SGX_ROOT_CA_SHA256 =
  "44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3";

const TD_QE_MRSIGNER = hexToBytes(
  "dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5",
)!;
const TD_QE_ISVPRODID = 2;
const TD_QE_ATTRIBUTES = hexToBytes("11000000000000000000000000000000")!;
const TD_QE_ATTRIBUTES_MASK = hexToBytes("fbffffffffffffff0000000000000000")!;
const TD_QE_MISCSELECT = 0;
const TD_QE_MISCSELECT_MASK = 0xffffffff;
const TD_QE_MIN_ISVSVN = 4;

const PCK_LEAF_CN = "Intel SGX PCK Certificate";
const PCK_CA_CNS = new Set(["Intel SGX PCK Platform CA", "Intel SGX PCK Processor CA"]);
const INTEL_QE_VENDOR_ID = hexToBytes("939a7233f79c4ca9940a0db3957f0607")!;

export const REPORT_DATA_SIZE = 64;
export const MEASUREMENT_BYTES = 48;
export const MEASUREMENT_HEX_LENGTH = 96;
export const MAX_QUOTE_BYTES = 64 * 1024;
const MAX_CHAIN_BYTES = 32 * 1024;

const HEADER_SIZE = 48;
const TEE_TYPE_TDX = 0x00000081;
const TD10_BODY_SIZE = 584;
const TD15_BODY_SIZE = 648;
const MRSIGNERSEAM_OFFSET = 64;
const SEAM_ATTR_OFFSET = 112;
const TD_ATTR_OFFSET = 120;
const MRTD_OFFSET = 136;
const MRCONFIGID_OFFSET = 184;
const MROWNER_OFFSET = 232;
const MROWNERCONFIG_OFFSET = 280;
const RTMR0_OFFSET = 328;
const REPORT_DATA_OFFSET = 520;

const SIG_SIZE = 64;
const PUBKEY_SIZE = 64;
const QE_REPORT_SIZE = 384;
const QE_MISCSELECT_OFFSET = 16;
const QE_ATTRIBUTES_OFFSET = 48;
const QE_MRSIGNER_OFFSET = 128;
const QE_ISVPRODID_OFFSET = 256;
const QE_ISVSVN_OFFSET = 258;
const QE_REPORT_DATA_OFFSET = 320;
const CERT_TYPE_QE_REPORT = 6;
const CERT_TYPE_PCK_CHAIN = 5;

const ECDSA_P256: EcKeyImportParams = { name: "ECDSA", namedCurve: "P-256" };
const ECDSA_SHA256: EcdsaParams = { name: "ECDSA", hash: "SHA-256" };

export interface TDXMeasurements {
  readonly mrtd: string;
  readonly rtmr0: string;
  readonly rtmr1: string;
  readonly rtmr2: string;
  readonly rtmr3: string;
  readonly mrconfigid: string;
  readonly mrowner: string;
  readonly mrownerconfig: string;
}

export interface VerifiedDCAPQuote {
  readonly version: 4 | 5;
  readonly reportData: Uint8Array;
  readonly measurements: TDXMeasurements;
  readonly rootSha256: string;
  readonly nonDebugPolicyVerified: boolean;
}

function fail(msg: string): never {
  throw new MalibuEHBPError(EHBPErrorCode.AttestationFailed, msg);
}

function base64ToBytes(b64: string): Uint8Array {
  const bin = globalThis.atob(b64.replace(/\s+/g, ""));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

class Reader {
  private readonly buf: Uint8Array;
  off: number;
  constructor(buf: Uint8Array, off = 0) {
    this.buf = buf;
    this.off = off;
  }
  take(n: number, what: string): Uint8Array {
    if (n < 0 || this.off + n > this.buf.length) fail(`TDX quote truncated reading ${what}`);
    const out = this.buf.subarray(this.off, this.off + n);
    this.off += n;
    return out;
  }
  u16(what: string): number {
    return readUint16LE(this.take(2, what), 0);
  }
  u32(what: string): number {
    const v = readUint32LE(this.take(4, what), 0);
    if (v > MAX_QUOTE_BYTES) fail(`TDX quote ${what} length exceeds limit`);
    return v;
  }
}

// ---- Minimal DER/X.509 parser for Intel ECDSA-P256 PCK certificates ----

const TAG = {
  BOOLEAN: 0x01, INTEGER: 0x02, BIT_STRING: 0x03, OCTET_STRING: 0x04, OID: 0x06,
  UTF8: 0x0c, PRINTABLE: 0x13, UTC_TIME: 0x17, GEN_TIME: 0x18, SEQUENCE: 0x30, SET: 0x31, CTX3: 0xa3,
} as const;

const OID_CN = "2.5.4.3";
const OID_BASIC_CONSTRAINTS = "2.5.29.19";
const OID_KEY_USAGE = "2.5.29.15";
const OID_SGX_EXT = "1.2.840.113741.1.13.1";
const DER_ECDSA_SHA256 = hexToBytes("300a06082a8648ce3d040302")!;
const DER_P256_SPKI_PREFIX = hexToBytes("3059301306072a8648ce3d020106082a8648ce3d03010703420004")!;
const DER_VERSION_3 = hexToBytes("a003020102")!;

interface DerEl {
  tag: number;
  raw: Uint8Array;
  value: Uint8Array;
  rest: Uint8Array;
}

function derNext(buf: Uint8Array): DerEl {
  if (buf.length < 2) fail("DER truncated");
  const tag = buf[0]!;
  let n = buf[1]!;
  let hdr = 2;
  if (n & 0x80) {
    const k = n & 0x7f;
    if (k === 0 || k > 3 || buf.length < 2 + k || buf[2] === 0) fail("invalid DER length");
    n = 0;
    for (let i = 0; i < k; i++) n = n * 256 + buf[2 + i]!;
    if (n < 0x80) fail("non-minimal DER length");
    hdr += k;
  }
  if (buf.length - hdr < n) fail("DER element overruns buffer");
  return { tag, raw: buf.subarray(0, hdr + n), value: buf.subarray(hdr, hdr + n), rest: buf.subarray(hdr + n) };
}

function derChildren(value: Uint8Array): DerEl[] {
  const out: DerEl[] = [];
  let v = value;
  while (v.length > 0) {
    const e = derNext(v);
    out.push(e);
    v = e.rest;
  }
  return out;
}

function derOID(e: DerEl): string {
  if (e.tag !== TAG.OID || e.value.length === 0 || (e.value[e.value.length - 1]! & 0x80)) fail("malformed OID");
  const parts: bigint[] = [];
  let cur = 0n;
  for (const c of e.value) {
    cur = (cur << 7n) | BigInt(c & 0x7f);
    if (!(c & 0x80)) {
      parts.push(cur);
      cur = 0n;
    }
  }
  const first = parts[0]!;
  const [a, b] = first < 40n ? [0n, first] : first < 80n ? [1n, first - 40n] : [2n, first - 80n];
  return [a, b, ...parts.slice(1)].join(".");
}

function derPositiveInt(e: DerEl, maxLen: number): Uint8Array {
  let v = e.value;
  if (e.tag !== TAG.INTEGER || v.length === 0 || (v[0]! & 0x80)) fail("invalid DER integer");
  if (v.length > 1 && v[0] === 0 && !(v[1]! & 0x80)) fail("non-minimal DER integer");
  if (v[0] === 0) v = v.subarray(1);
  if (v.length === 0 || v.length > maxLen) fail("DER integer out of range");
  return v;
}

function derTime(e: DerEl): number {
  const s = String.fromCharCode(...e.value);
  let year: number;
  let t: string;
  if (e.tag === TAG.UTC_TIME && s.length === 13 && s[12] === "Z" && /^[0-9]+$/.test(s.slice(0, 12))) {
    year = Number(s.slice(0, 2));
    year += year >= 50 ? 1900 : 2000;
    t = s.slice(2);
  } else if (e.tag === TAG.GEN_TIME && s.length === 15 && s[14] === "Z" && /^[0-9]+$/.test(s.slice(0, 14))) {
    year = Number(s.slice(0, 4));
    t = s.slice(4);
  } else {
    fail("unsupported certificate time encoding");
  }
  const mon = Number(t.slice(0, 2));
  const day = Number(t.slice(2, 4));
  const hh = Number(t.slice(4, 6));
  const mm = Number(t.slice(6, 8));
  const ss = Number(t.slice(8, 10));
  const d = new Date(Date.UTC(2000, 0, 1, hh, mm, ss));
  d.setUTCFullYear(year, mon - 1, day);
  if (d.getUTCDate() !== day) fail("certificate time out of range");
  return d.getTime();
}

function derNameCN(e: DerEl): string {
  if (e.tag !== TAG.SEQUENCE) fail("malformed X.509 Name");
  let cn = "";
  let count = 0;
  for (const rdn of derChildren(e.value)) {
    if (rdn.tag !== TAG.SET) fail("malformed RDN");
    for (const atv of derChildren(rdn.value)) {
      const kv = derChildren(atv.value);
      if (kv.length !== 2 || (kv[1]!.tag !== TAG.PRINTABLE && kv[1]!.tag !== TAG.UTF8)) continue;
      if (derOID(kv[0]!) === OID_CN) {
        cn = String.fromCharCode(...kv[1]!.value);
        count++;
      }
    }
  }
  if (count > 1) fail("certificate Name has multiple CNs");
  return cn;
}

function ecdsaDerSigToRaw(der: Uint8Array): Uint8Array {
  const seq = derNext(der);
  if (seq.tag !== TAG.SEQUENCE || seq.rest.length !== 0) fail("malformed ECDSA signature");
  const ints = derChildren(seq.value);
  if (ints.length !== 2) fail("malformed ECDSA signature");
  const out = new Uint8Array(64);
  for (let i = 0; i < 2; i++) {
    const v = derPositiveInt(ints[i]!, 32);
    out.set(v, i * 32 + 32 - v.length);
  }
  return out;
}

interface ParsedCert {
  raw: Uint8Array;
  tbs: Uint8Array;
  sig: Uint8Array;
  issuer: Uint8Array;
  subject: Uint8Array;
  subjectCN: string;
  notBefore: number;
  notAfter: number;
  point: Uint8Array;
  isCA: boolean;
  hasKeyUsage: boolean;
  keyCertSign: boolean;
  digitalSig: boolean;
  hasSGXExt: boolean;
  key?: CryptoKey;
}

function parsePCKCert(der: Uint8Array): ParsedCert {
  const cert = derNext(der);
  if (cert.tag !== TAG.SEQUENCE || cert.rest.length !== 0) fail("malformed X.509 certificate");
  const top = derChildren(cert.value);
  if (top.length !== 3 || top[0]!.tag !== TAG.SEQUENCE || !constantTimeEqual(top[1]!.raw, DER_ECDSA_SHA256)) {
    fail("certificate is not ECDSA-SHA256");
  }
  if (top[2]!.tag !== TAG.BIT_STRING || top[2]!.value.length < 2 || top[2]!.value[0] !== 0) {
    fail("malformed certificate signature bit string");
  }
  const f = derChildren(top[0]!.value);
  if (f.length !== 8 || !constantTimeEqual(f[0]!.raw, DER_VERSION_3)) {
    fail("certificate is not X.509 v3");
  }
  if (!constantTimeEqual(f[2]!.raw, DER_ECDSA_SHA256)) fail("certificate signature algorithm mismatch");
  const validity = derChildren(f[4]!.value);
  if (validity.length !== 2) fail("malformed certificate validity");
  const spki = f[6]!.raw;
  if (
    spki.length !== DER_P256_SPKI_PREFIX.length + 64 ||
    !constantTimeEqual(spki.subarray(0, DER_P256_SPKI_PREFIX.length), DER_P256_SPKI_PREFIX)
  ) {
    fail("certificate public key is not uncompressed ECDSA P-256");
  }
  if (f[7]!.tag !== TAG.CTX3) fail("certificate extensions missing");

  const parsed: ParsedCert = {
    raw: der,
    tbs: top[0]!.raw,
    sig: ecdsaDerSigToRaw(top[2]!.value.subarray(1)),
    issuer: f[3]!.raw,
    subject: f[5]!.raw,
    subjectCN: derNameCN(f[5]!),
    notBefore: derTime(validity[0]!),
    notAfter: derTime(validity[1]!),
    point: spki.subarray(DER_P256_SPKI_PREFIX.length - 1),
    isCA: false,
    hasKeyUsage: false,
    keyCertSign: false,
    digitalSig: false,
    hasSGXExt: false,
  };

  const extSeq = derNext(f[7]!.value);
  if (extSeq.tag !== TAG.SEQUENCE || extSeq.rest.length !== 0) fail("malformed extensions");
  const seen = new Set<string>();
  for (const ext of derChildren(extSeq.value)) {
    const parts = derChildren(ext.value);
    let critical = false;
    let val: DerEl;
    if (parts.length === 2 && parts[1]!.tag === TAG.OCTET_STRING) {
      val = parts[1]!;
    } else if (parts.length === 3 && parts[1]!.tag === TAG.BOOLEAN && parts[1]!.value[0] === 0xff && parts[2]!.tag === TAG.OCTET_STRING) {
      critical = true;
      val = parts[2]!;
    } else {
      fail("malformed certificate extension");
    }
    const oid = derOID(parts[0]!);
    if (seen.has(oid)) fail("duplicate certificate extension");
    seen.add(oid);
    if (critical && oid !== OID_BASIC_CONSTRAINTS && oid !== OID_KEY_USAGE) {
      fail("PCK chain certificate has unknown critical extension");
    }
    if (oid === OID_BASIC_CONSTRAINTS) {
      const bc = derNext(val.value);
      const items = derChildren(bc.value);
      if (items.length > 0 && items[0]!.tag === TAG.BOOLEAN && items[0]!.value[0] === 0xff) {
        parsed.isCA = true;
      }
    } else if (oid === OID_KEY_USAGE) {
      const ku = derNext(val.value);
      if (ku.tag !== TAG.BIT_STRING || ku.value.length < 2) fail("malformed keyUsage");
      const bits = ku.value[1]!;
      parsed.hasKeyUsage = true;
      parsed.digitalSig = (bits & 0x80) !== 0;
      parsed.keyCertSign = (bits & 0x04) !== 0;
    } else if (oid === OID_SGX_EXT) {
      parsed.hasSGXExt = true;
    }
  }
  return parsed;
}

function parsePEMChain(pemBytes: Uint8Array): Uint8Array[] {
  let end = pemBytes.length;
  while (end > 0 && pemBytes[end - 1] === 0) end--;
  const text = String.fromCharCode(...pemBytes.subarray(0, end));
  const certs: Uint8Array[] = [];
  let body = "";
  let inBlock = false;
  for (let line of text.split("\n")) {
    if (line.endsWith("\r")) line = line.slice(0, -1);
    if (!inBlock && line === "") continue;
    if (!inBlock && line === "-----BEGIN CERTIFICATE-----") {
      inBlock = true;
      body = "";
    } else if (inBlock && line === "-----END CERTIFICATE-----") {
      certs.push(base64ToBytes(body));
      inBlock = false;
    } else if (inBlock && /^[A-Za-z0-9+/=]+$/.test(line)) {
      body += line;
    } else {
      fail("PCK certificate chain contains malformed PEM data");
    }
  }
  if (inBlock) fail("PCK certificate chain has unterminated PEM block");
  return certs;
}

async function importP256Point(point: Uint8Array, what: string): Promise<CryptoKey> {
  try {
    return await globalThis.crypto.subtle.importKey("raw", toArrayBuffer(point), ECDSA_P256, false, ["verify"]);
  } catch {
    fail(`${what} is not a valid P-256 point`);
  }
}

async function verifyECDSA(key: CryptoKey, sig: Uint8Array, data: Uint8Array): Promise<boolean> {
  return globalThis.crypto.subtle.verify(ECDSA_SHA256, key, toArrayBuffer(sig), toArrayBuffer(data));
}

let cachedIntelRoot: Promise<ParsedCert> | undefined;

async function getPinnedIntelRoot(): Promise<ParsedCert> {
  if (!cachedIntelRoot) {
    cachedIntelRoot = (async () => {
      const der = base64ToBytes(INTEL_SGX_ROOT_CA_DER_B64);
      const sum = bytesToHex(await sha256(der));
      if (sum !== INTEL_SGX_ROOT_CA_SHA256) fail("pinned Intel SGX Root CA fingerprint mismatch");
      const cert = parsePCKCert(der);
      cert.key = await importP256Point(cert.point, "Intel SGX Root CA key");
      return cert;
    })();
    cachedIntelRoot.catch(() => {
      cachedIntelRoot = undefined;
    });
  }
  return cachedIntelRoot;
}

// Allowed 8-byte TDATTRIBUTES mask: SEPT_VE_DISABLE (bit 28), PKS (bit 30),
// KL (bit 31), PERFMON (bit 63). DEBUG, reserved TUD, MIGRATABLE, TPA, and
// all other reserved bits are rejected.
const ALLOWED_TD_ATTRIBUTES_MASK = new Uint8Array([0x00, 0x00, 0x00, 0xd0, 0x00, 0x00, 0x00, 0x80]);

/**
 * Verifies an Intel TDX v4/v5 quote using full Intel DCAP ECDSA-P256 verification
 * against the pinned Intel SGX Root CA.
 */
export async function verifyDCAPQuote(
  rawInput: Uint8Array,
  nowMs: number = Date.now(),
): Promise<VerifiedDCAPQuote> {
  const raw = rawInput.slice();
  if (raw.length < HEADER_SIZE || raw.length > MAX_QUOTE_BYTES) fail("TDX quote length invalid");

  const version = readUint16LE(raw, 0);
  if (version !== 4 && version !== 5) fail(`unsupported TDX quote version: ${version}`);
  if (readUint16LE(raw, 2) !== 2) fail("unsupported TDX attestation key type (want ECDSA-P256)");
  if (readUint32LE(raw, 4) !== TEE_TYPE_TDX) fail("quote TEE type is not Intel TDX");
  if (!constantTimeEqual(raw.subarray(12, 28), INTEL_QE_VENDOR_ID)) fail("quote QE vendor ID is not Intel");

  const r = new Reader(raw, HEADER_SIZE);
  let body: Uint8Array;
  if (version === 4) {
    body = r.take(TD10_BODY_SIZE, "TD report body");
  } else {
    const bodyType = r.u16("v5 body_type");
    const bodySize = r.u32("v5 body_size");
    if (!((bodyType === 2 && bodySize === TD10_BODY_SIZE) || (bodyType === 3 && bodySize === TD15_BODY_SIZE))) {
      fail(`unsupported TDX v5 body_type ${bodyType} / body_size ${bodySize}`);
    }
    body = r.take(bodySize, "TD report body");
  }
  const signedData = raw.subarray(0, r.off);
  const sigData = r.take(r.u32("signature data length"), "signature data");
  for (let i = r.off; i < raw.length; i++) {
    if (raw[i] !== 0) fail("TDX quote has non-padding trailing bytes after signature data");
  }

  const s = new Reader(sigData);
  const quoteSig = s.take(SIG_SIZE, "quote signature");
  const attestKey = s.take(PUBKEY_SIZE, "attestation key");
  if (s.u16("certification data type") !== CERT_TYPE_QE_REPORT) {
    fail("quote does not embed QE report and PCK certificate chain (type 6)");
  }
  const certData = s.take(s.u32("certification data size"), "certification data");
  if (s.off !== sigData.length) fail("TDX quote signature data has trailing bytes");

  const c = new Reader(certData);
  const qeReport = c.take(QE_REPORT_SIZE, "QE report");
  const qeReportSig = c.take(SIG_SIZE, "QE report signature");
  const qeAuthData = c.take(c.u16("QE auth data length"), "QE auth data");
  if (c.u16("PCK cert data type") !== CERT_TYPE_PCK_CHAIN) {
    fail("QE certification data does not embed PCK certificate chain (type 5)");
  }
  const chainSize = c.u32("PCK cert chain size");
  if (chainSize > MAX_CHAIN_BYTES) fail("PCK certificate chain exceeds size limit");
  const pckChainPEM = c.take(chainSize, "PCK certificate chain");
  if (c.off !== certData.length) fail("QE certification data has trailing bytes");

  // 1. Verify PCK certificate chain to pinned Intel SGX Root CA.
  const root = await getPinnedIntelRoot();

  const ders = parsePEMChain(pckChainPEM);
  if (ders.length !== 2 && ders.length !== 3) fail("PCK chain must have 2 or 3 certificates");
  if (ders.length === 3 && !constantTimeEqual(ders[2]!, root.raw)) {
    fail("embedded root certificate does not match pinned Intel SGX Root CA");
  }
  const leaf = parsePCKCert(ders[0]!);
  const ca = parsePCKCert(ders[1]!);
  leaf.key = await importP256Point(leaf.point, "PCK leaf key");
  ca.key = await importP256Point(ca.point, "PCK CA key");

  if (!ca.isCA || !ca.hasKeyUsage || !ca.keyCertSign || !PCK_CA_CNS.has(ca.subjectCN)) {
    fail("PCK intermediate is not an Intel SGX PCK Platform/Processor CA");
  }
  if (leaf.isCA || leaf.subjectCN !== PCK_LEAF_CN || !leaf.hasSGXExt || (leaf.hasKeyUsage && !leaf.digitalSig)) {
    fail("PCK leaf is not an Intel SGX PCK certificate");
  }
  for (const [cert, label] of [
    [leaf, "PCK leaf"],
    [ca, "PCK CA"],
    [root, "Root CA"],
  ] as const) {
    if (nowMs < cert.notBefore || nowMs > cert.notAfter) fail(`${label} certificate outside validity window`);
  }
  if (!constantTimeEqual(ca.issuer, root.subject) || !(await verifyECDSA(root.key!, ca.sig, ca.tbs))) {
    fail("PCK CA signature does not verify under pinned Intel SGX Root CA");
  }
  if (!constantTimeEqual(leaf.issuer, ca.subject) || !(await verifyECDSA(ca.key!, leaf.sig, leaf.tbs))) {
    fail("PCK leaf signature does not verify under PCK CA");
  }

  // 2. Verify QE report signature under PCK leaf key and Intel TD_QE identity.
  if (!(await verifyECDSA(leaf.key!, qeReportSig, qeReport))) {
    fail("QE report signature does not verify under PCK leaf key");
  }
  if (!constantTimeEqual(qeReport.subarray(QE_MRSIGNER_OFFSET, QE_MRSIGNER_OFFSET + 32), TD_QE_MRSIGNER)) {
    fail("QE report MRSIGNER is not Intel TD_QE");
  }
  if (readUint16LE(qeReport, QE_ISVPRODID_OFFSET) !== TD_QE_ISVPRODID) {
    fail("QE report ISVPRODID is not Intel TD_QE (2)");
  }
  for (let i = 0; i < TD_QE_ATTRIBUTES.length; i++) {
    if ((qeReport[QE_ATTRIBUTES_OFFSET + i]! & TD_QE_ATTRIBUTES_MASK[i]!) !== TD_QE_ATTRIBUTES[i]!) {
      fail("QE report attributes do not match Intel TD_QE");
    }
  }
  if (((readUint32LE(qeReport, QE_MISCSELECT_OFFSET) & TD_QE_MISCSELECT_MASK) >>> 0) !== TD_QE_MISCSELECT) {
    fail("QE report MISCSELECT does not match Intel TD_QE");
  }
  if (readUint16LE(qeReport, QE_ISVSVN_OFFSET) < TD_QE_MIN_ISVSVN) {
    fail(`QE report ISVSVN is below minimum TD_QE version (${TD_QE_MIN_ISVSVN})`);
  }

  // 3. Verify QE report_data binds attestation key + QE auth data.
  const binding = await sha256(concatBytes(attestKey, qeAuthData));
  const qeRD = qeReport.subarray(QE_REPORT_DATA_OFFSET, QE_REPORT_DATA_OFFSET + 64);
  if (!constantTimeEqual(binding, qeRD.subarray(0, 32)) || !isAllZero(qeRD.subarray(32, 64))) {
    fail("QE report_data does not bind quote attestation key");
  }

  // 4. Verify quote ECDSA-P256 signature over header || TD report body.
  const attPoint = concatBytes(new Uint8Array([0x04]), attestKey);
  const attKey = await importP256Point(attPoint, "quote attestation key");
  if (!(await verifyECDSA(attKey, quoteSig, signedData))) {
    fail("TDX quote ECDSA-P256 signature verification failed");
  }

  // 5. Enforce TD policy (Intel-signed TDX module, strict 8-byte TDATTRIBUTES mask, zero SEAMATTRIBUTES).
  if (!isAllZero(body.subarray(MRSIGNERSEAM_OFFSET, MRSIGNERSEAM_OFFSET + MEASUREMENT_BYTES))) {
    fail("TDX policy violation: non-zero MRSIGNERSEAM");
  }
  const tdAttrs = body.subarray(TD_ATTR_OFFSET, TD_ATTR_OFFSET + 8);
  const nonDebug = (tdAttrs[0]! & 0x01) === 0;
  if (!nonDebug) fail("TDX policy violation: TD is in debug mode");
  const nonMigratable = (tdAttrs[3]! & 0x20) === 0;
  if (!nonMigratable) fail("TDX policy violation: TD is migratable");
  for (let i = 0; i < 8; i++) {
    if ((tdAttrs[i]! & ~ALLOWED_TD_ATTRIBUTES_MASK[i]!) !== 0) {
      fail(`TDX policy violation: disallowed TDATTRIBUTES bit set at byte ${i}`);
    }
  }
  if (!isAllZero(body.subarray(SEAM_ATTR_OFFSET, SEAM_ATTR_OFFSET + 8))) {
    fail("TDX policy violation: non-zero SEAMATTRIBUTES");
  }

  const rootSha256 = bytesToHex(await sha256(root.raw));
  const measurements: TDXMeasurements = {
    mrtd: bytesToHex(body.subarray(MRTD_OFFSET, MRTD_OFFSET + MEASUREMENT_BYTES)),
    mrconfigid: bytesToHex(body.subarray(MRCONFIGID_OFFSET, MRCONFIGID_OFFSET + MEASUREMENT_BYTES)),
    mrowner: bytesToHex(body.subarray(MROWNER_OFFSET, MROWNER_OFFSET + MEASUREMENT_BYTES)),
    mrownerconfig: bytesToHex(body.subarray(MROWNERCONFIG_OFFSET, MROWNERCONFIG_OFFSET + MEASUREMENT_BYTES)),
    rtmr0: bytesToHex(body.subarray(RTMR0_OFFSET, RTMR0_OFFSET + MEASUREMENT_BYTES)),
    rtmr1: bytesToHex(body.subarray(RTMR0_OFFSET + 48, RTMR0_OFFSET + 96)),
    rtmr2: bytesToHex(body.subarray(RTMR0_OFFSET + 96, RTMR0_OFFSET + 144)),
    rtmr3: bytesToHex(body.subarray(RTMR0_OFFSET + 144, RTMR0_OFFSET + 192)),
  };

  return {
    version,
    reportData: body.slice(REPORT_DATA_OFFSET, REPORT_DATA_OFFSET + REPORT_DATA_SIZE),
    measurements,
    rootSha256,
    nonDebugPolicyVerified: nonDebug && nonMigratable,
  };
}
