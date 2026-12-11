import {
  concatBytes,
  isAllZero,
  toArrayBuffer,
  uint16BE,
  utf8Bytes,
  zeroize,
} from "./bytes.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";

export const KEM_ID_DHKEM_X25519 = 0x0020;
export const KDF_ID_HKDF_SHA256 = 0x0001;
export const AEAD_ID_AES256_GCM = 0x0002;

const HPKE_VERSION_LABEL = utf8Bytes("HPKE-v1");
const KEM_SUITE_ID = concatBytes(utf8Bytes("KEM"), uint16BE(KEM_ID_DHKEM_X25519));
const HPKE_SUITE_ID = concatBytes(
  utf8Bytes("HPKE"),
  uint16BE(KEM_ID_DHKEM_X25519),
  uint16BE(KDF_ID_HKDF_SHA256),
  uint16BE(AEAD_ID_AES256_GCM),
);

const MODE_BASE = new Uint8Array([0x00]);
const EMPTY = new Uint8Array(0);
const ZERO_SALT_32 = new Uint8Array(32);

const N_SECRET = 32;
const N_KEY = 32;
const N_NONCE = 12;
const N_HASH = 32;
const MAX_SEQ = (1n << 64n) - 1n;

// ASN.1 PKCS#8 prefix for a 32-byte raw X25519 private key (RFC 8410).
const X25519_PKCS8_PREFIX = new Uint8Array([
  0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06,
  0x03, 0x2b, 0x65, 0x6e, 0x04, 0x22, 0x04, 0x20,
]);

async function hmacSha256(keyBytes: Uint8Array, data: Uint8Array): Promise<Uint8Array> {
  const effectiveKey = keyBytes.length === 0 ? ZERO_SALT_32 : keyBytes;
  const key = await globalThis.crypto.subtle.importKey(
    "raw",
    toArrayBuffer(effectiveKey),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const sig = await globalThis.crypto.subtle.sign("HMAC", key, toArrayBuffer(data));
  return new Uint8Array(sig);
}

export async function hkdfExtract(salt: Uint8Array, ikm: Uint8Array): Promise<Uint8Array> {
  return hmacSha256(salt.length === 0 ? ZERO_SALT_32 : salt, ikm);
}

export async function hkdfExpand(
  prk: Uint8Array,
  info: Uint8Array,
  length: number,
): Promise<Uint8Array> {
  if (length < 0 || length > 255 * N_HASH) {
    throw new MalibuEHBPError(EHBPErrorCode.HPKESetupFailed, `invalid HKDF-Expand length: ${length}`);
  }
  if (length === 0) return new Uint8Array(0);

  const n = Math.ceil(length / N_HASH);
  const okm = new Uint8Array(n * N_HASH);
  let prev: Uint8Array = EMPTY;
  const counter = new Uint8Array(1);

  for (let i = 1; i <= n; i++) {
    counter[0] = i;
    const input = concatBytes(prev, info, counter);
    prev = await hmacSha256(prk, input);
    okm.set(prev, (i - 1) * N_HASH);
  }
  return okm.slice(0, length);
}

async function labeledExtract(
  suiteId: Uint8Array,
  salt: Uint8Array,
  label: string,
  ikm: Uint8Array,
): Promise<Uint8Array> {
  const labeledIkm = concatBytes(HPKE_VERSION_LABEL, suiteId, utf8Bytes(label), ikm);
  return hkdfExtract(salt, labeledIkm);
}

async function labeledExpand(
  suiteId: Uint8Array,
  prk: Uint8Array,
  label: string,
  info: Uint8Array,
  length: number,
): Promise<Uint8Array> {
  const labeledInfo = concatBytes(uint16BE(length), HPKE_VERSION_LABEL, suiteId, utf8Bytes(label), info);
  return hkdfExpand(prk, labeledInfo, length);
}

async function importX25519PublicKey(raw32: Uint8Array): Promise<CryptoKey> {
  if (raw32.length !== 32) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidKeyConfig,
      `X25519 public key must be 32 bytes, got ${raw32.length}`,
    );
  }
  try {
    return await globalThis.crypto.subtle.importKey(
      "raw",
      toArrayBuffer(raw32),
      { name: "X25519" },
      false,
      [],
    );
  } catch (err) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidKeyConfig, "invalid X25519 public key", {
      cause: err,
    });
  }
}

async function importX25519PrivateKey(raw32: Uint8Array): Promise<CryptoKey> {
  if (raw32.length !== 32) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidInput,
      `X25519 private key must be 32 bytes, got ${raw32.length}`,
    );
  }
  const pkcs8 = concatBytes(X25519_PKCS8_PREFIX, raw32);
  try {
    return await globalThis.crypto.subtle.importKey(
      "pkcs8",
      toArrayBuffer(pkcs8),
      { name: "X25519" },
      false,
      ["deriveBits"],
    );
  } catch (err) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "invalid X25519 private key", {
      cause: err,
    });
  } finally {
    zeroize(pkcs8);
  }
}

async function x25519DH(privateKey: CryptoKey, publicKey: CryptoKey): Promise<Uint8Array> {
  const bits = await globalThis.crypto.subtle.deriveBits(
    { name: "X25519", public: publicKey },
    privateKey,
    256,
  );
  const dh = new Uint8Array(bits);
  if (dh.length !== 32 || isAllZero(dh)) {
    zeroize(dh);
    throw new MalibuEHBPError(EHBPErrorCode.HPKESetupFailed, "X25519 shared secret is all zeros");
  }
  return dh;
}

async function extractAndExpand(dh: Uint8Array, kemContext: Uint8Array): Promise<Uint8Array> {
  const eaePrk = await labeledExtract(KEM_SUITE_ID, EMPTY, "eae_prk", dh);
  try {
    return await labeledExpand(KEM_SUITE_ID, eaePrk, "shared_secret", kemContext, N_SECRET);
  } finally {
    zeroize(eaePrk);
  }
}

function computeNonce(baseNonce: Uint8Array, seq: bigint): Uint8Array {
  const nonce = new Uint8Array(baseNonce);
  let v = seq;
  for (let i = 0; i < 8; i++) {
    nonce[N_NONCE - 1 - i]! ^= Number(v & 0xffn);
    v >>= 8n;
  }
  return nonce;
}

class HPKEContext {
  private readonly key: CryptoKey;
  private readonly baseNonce: Uint8Array;
  private readonly exporterSecret: Uint8Array;
  private seq = 0n;

  constructor(key: CryptoKey, baseNonce: Uint8Array, exporterSecret: Uint8Array) {
    this.key = key;
    this.baseNonce = baseNonce;
    this.exporterSecret = exporterSecret;
  }

  async seal(aad: Uint8Array, plaintext: Uint8Array): Promise<Uint8Array> {
    if (this.seq >= MAX_SEQ) {
      throw new MalibuEHBPError(EHBPErrorCode.SequenceOverflow, "HPKE sequence overflow");
    }
    const nonce = computeNonce(this.baseNonce, this.seq);
    this.seq += 1n;
    const ct = await globalThis.crypto.subtle.encrypt(
      {
        name: "AES-GCM",
        iv: toArrayBuffer(nonce),
        additionalData: toArrayBuffer(aad),
        tagLength: 128,
      },
      this.key,
      toArrayBuffer(plaintext),
    );
    return new Uint8Array(ct);
  }

  async open(aad: Uint8Array, ciphertext: Uint8Array): Promise<Uint8Array> {
    if (this.seq >= MAX_SEQ) {
      throw new MalibuEHBPError(EHBPErrorCode.SequenceOverflow, "HPKE sequence overflow");
    }
    const nonce = computeNonce(this.baseNonce, this.seq);
    try {
      const pt = await globalThis.crypto.subtle.decrypt(
        {
          name: "AES-GCM",
          iv: toArrayBuffer(nonce),
          additionalData: toArrayBuffer(aad),
          tagLength: 128,
        },
        this.key,
        toArrayBuffer(ciphertext),
      );
      this.seq += 1n;
      return new Uint8Array(pt);
    } catch (err) {
      throw new MalibuEHBPError(EHBPErrorCode.AEADDecryptFailed, "HPKE AEAD decryption failed", {
        cause: err,
      });
    }
  }

  async exportSecret(exporterContext: Uint8Array, length: number): Promise<Uint8Array> {
    return labeledExpand(HPKE_SUITE_ID, this.exporterSecret, "sec", exporterContext, length);
  }

  zeroize(): void {
    zeroize(this.baseNonce);
    zeroize(this.exporterSecret);
  }
}

async function keyScheduleBase(
  sharedSecret: Uint8Array,
  info: Uint8Array,
  usage: "encrypt" | "decrypt",
): Promise<HPKEContext> {
  const pskIdHash = await labeledExtract(HPKE_SUITE_ID, EMPTY, "psk_id_hash", EMPTY);
  const infoHash = await labeledExtract(HPKE_SUITE_ID, EMPTY, "info_hash", info);
  const keyScheduleContext = concatBytes(MODE_BASE, pskIdHash, infoHash);
  const secret = await labeledExtract(HPKE_SUITE_ID, sharedSecret, "secret", EMPTY);

  try {
    const rawKey = await labeledExpand(HPKE_SUITE_ID, secret, "key", keyScheduleContext, N_KEY);
    const baseNonce = await labeledExpand(HPKE_SUITE_ID, secret, "base_nonce", keyScheduleContext, N_NONCE);
    const exporterSecret = await labeledExpand(HPKE_SUITE_ID, secret, "exp", keyScheduleContext, N_HASH);
    try {
      const key = await globalThis.crypto.subtle.importKey(
        "raw",
        toArrayBuffer(rawKey),
        { name: "AES-GCM" },
        false,
        [usage],
      );
      return new HPKEContext(key, baseNonce, exporterSecret);
    } finally {
      zeroize(rawKey);
    }
  } finally {
    zeroize(secret);
  }
}

export interface HPKESender {
  readonly enc: Uint8Array;
  seal(aad: Uint8Array, plaintext: Uint8Array): Promise<Uint8Array>;
  exportSecret(exporterContext: Uint8Array, length: number): Promise<Uint8Array>;
  zeroize(): void;
}

export interface HPKERecipient {
  open(aad: Uint8Array, ciphertext: Uint8Array): Promise<Uint8Array>;
  exportSecret(exporterContext: Uint8Array, length: number): Promise<Uint8Array>;
  zeroize(): void;
}

/**
 * RFC 9180 SetupBaseS for DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / AES-256-GCM.
 */
export async function setupBaseSender(
  recipientPublicKeyRaw: Uint8Array,
  info: Uint8Array,
): Promise<HPKESender> {
  const pkR = await importX25519PublicKey(recipientPublicKeyRaw);
  const ephemeral = (await globalThis.crypto.subtle.generateKey(
    { name: "X25519" },
    true,
    ["deriveBits"],
  )) as CryptoKeyPair;

  const enc = new Uint8Array(await globalThis.crypto.subtle.exportKey("raw", ephemeral.publicKey));
  const dh = await x25519DH(ephemeral.privateKey, pkR);
  let sharedSecret: Uint8Array | null = null;
  try {
    const kemContext = concatBytes(enc, recipientPublicKeyRaw);
    sharedSecret = await extractAndExpand(dh, kemContext);
    const ctx = await keyScheduleBase(sharedSecret, info, "encrypt");
    return {
      enc,
      seal: (aad, pt) => ctx.seal(aad, pt),
      exportSecret: (label, len) => ctx.exportSecret(label, len),
      zeroize: () => ctx.zeroize(),
    };
  } finally {
    zeroize(dh);
    zeroize(sharedSecret);
  }
}

/**
 * RFC 9180 SetupBaseR for DHKEM(X25519, HKDF-SHA256) / HKDF-SHA256 / AES-256-GCM.
 */
export async function setupBaseRecipient(
  enc: Uint8Array,
  recipientPrivateKeyRaw: Uint8Array,
  recipientPublicKeyRaw: Uint8Array,
  info: Uint8Array,
): Promise<HPKERecipient> {
  if (enc.length !== 32) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidEncapsulatedKey,
      `encapsulated key must be 32 bytes, got ${enc.length}`,
    );
  }
  const skR = await importX25519PrivateKey(recipientPrivateKeyRaw);
  const pkE = await importX25519PublicKey(enc);
  const dh = await x25519DH(skR, pkE);
  let sharedSecret: Uint8Array | null = null;
  try {
    const kemContext = concatBytes(enc, recipientPublicKeyRaw);
    sharedSecret = await extractAndExpand(dh, kemContext);
    const ctx = await keyScheduleBase(sharedSecret, info, "decrypt");
    return {
      open: (aad, ct) => ctx.open(aad, ct),
      exportSecret: (label, len) => ctx.exportSecret(label, len),
      zeroize: () => ctx.zeroize(),
    };
  } finally {
    zeroize(dh);
    zeroize(sharedSecret);
  }
}
