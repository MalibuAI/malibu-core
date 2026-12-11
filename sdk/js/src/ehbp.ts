import {
  bytesToHex,
  concatBytes,
  hexToBytes,
  readUint16BE,
  readUint32BE,
  sha256,
  toArrayBuffer,
  uint32BE,
  utf8Bytes,
  zeroize,
} from "./bytes.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";
import {
  AEAD_ID_AES256_GCM,
  hkdfExpand,
  hkdfExtract,
  KDF_ID_HKDF_SHA256,
  KEM_ID_DHKEM_X25519,
  setupBaseSender,
} from "./hpke.js";

export const ENCAPSULATED_KEY_HEADER = "Ehbp-Encapsulated-Key";
export const RESPONSE_NONCE_HEADER = "Ehbp-Response-Nonce";
export const KEYS_MEDIA_TYPE = "application/ohttp-keys";
export const KEYS_PATH = "/.well-known/hpke-keys";
export const ATTESTATION_PATH = "/v1/ehbp/attestation";
export const PROBLEM_JSON_MEDIA_TYPE = "application/problem+json";
export const KEY_CONFIG_PROBLEM_TYPE = "urn:ietf:params:ehbp:error:key-config";

export const HPKE_REQUEST_INFO = utf8Bytes("ehbp request");
export const EXPORT_LABEL = utf8Bytes("ehbp response");
export const RESPONSE_KEY_LABEL = utf8Bytes("key");
export const RESPONSE_NONCE_LABEL = utf8Bytes("nonce");

export const EXPORT_LENGTH = 32;
export const REQUEST_ENC_LENGTH = 32;
export const RESPONSE_NONCE_LENGTH = 32;
export const AES256_KEY_LENGTH = 32;
export const AES_GCM_NONCE_LENGTH = 12;

export const MAX_CHUNK_BYTES = 64 * 1024 * 1024;
export const MAX_DISCOVERY_BYTES = 64 * 1024;
export const MAX_CONSECUTIVE_EMPTY_FRAMES = 100_000;
const REQUEST_CHUNK_SIZE = 16_384;
const MAX_SEQ = (1n << 64n) - 1n;
const EMPTY_AAD = new Uint8Array(0);

export interface ParsedOhttpKeyConfig {
  readonly keyId: number;
  readonly kemId: number;
  readonly kdfId: number;
  readonly aeadId: number;
  readonly publicKey: Uint8Array;
  readonly rawConfig: Uint8Array;
  readonly sha256Hex: string;
  readonly fingerprint: string;
}

export function isReservedEHBPHeader(name: string): boolean {
  const lower = name.toLowerCase();
  return (
    lower === ENCAPSULATED_KEY_HEADER.toLowerCase() ||
    lower === RESPONSE_NONCE_HEADER.toLowerCase()
  );
}

/**
 * Parses an RFC 9458 application/ohttp-keys configuration (matches ehbp.UnmarshalPublicConfig).
 */
export async function parseOhttpKeys(data: Uint8Array): Promise<ParsedOhttpKeyConfig> {
  if (data.length < 3) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidKeyConfig, "key config too short");
  }
  const keyId = data[0]!;
  const kemId = readUint16BE(data, 1);
  if (kemId !== KEM_ID_DHKEM_X25519) {
    throw new MalibuEHBPError(
      EHBPErrorCode.UnsupportedSuite,
      `unsupported KEM: 0x${kemId.toString(16).padStart(4, "0")}`,
    );
  }
  const pkSize = 32;
  if (data.length < 3 + pkSize + 2) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidKeyConfig, "truncated key config");
  }
  const publicKey = data.slice(3, 3 + pkSize);
  const suitesLen = readUint16BE(data, 3 + pkSize);
  const suitesStart = 3 + pkSize + 2;
  if (data.length < suitesStart + suitesLen) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidKeyConfig, "truncated cipher suites");
  }
  if (suitesLen === 0 || suitesLen % 4 !== 0) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidKeyConfig,
      `invalid cipher suites length: ${suitesLen}`,
    );
  }
  if (suitesLen !== 4) {
    throw new MalibuEHBPError(
      EHBPErrorCode.UnsupportedSuite,
      `expected exactly one cipher suite, got ${suitesLen / 4}`,
    );
  }
  const kdfId = readUint16BE(data, suitesStart);
  const aeadId = readUint16BE(data, suitesStart + 2);
  if (kdfId !== KDF_ID_HKDF_SHA256 || aeadId !== AEAD_ID_AES256_GCM) {
    throw new MalibuEHBPError(
      EHBPErrorCode.UnsupportedSuite,
      `unsupported cipher suite: KDF=0x${kdfId.toString(16).padStart(4, "0")}, AEAD=0x${aeadId.toString(16).padStart(4, "0")}`,
    );
  }

  // Validate that the X25519 public key is importable.
  try {
    await globalThis.crypto.subtle.importKey(
      "raw",
      toArrayBuffer(publicKey),
      { name: "X25519" },
      false,
      [],
    );
  } catch (err) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidKeyConfig, "invalid X25519 public key", {
      cause: err,
    });
  }

  const rawConfig = data.slice();
  const digest = await sha256(rawConfig);
  const sha256Hex = bytesToHex(digest);
  const fingerprint = sha256Hex.slice(0, 16);

  return {
    keyId,
    kemId,
    kdfId,
    aeadId,
    publicKey,
    rawConfig,
    sha256Hex,
    fingerprint,
  };
}

export interface ResponseKeyMaterial {
  readonly key: Uint8Array;
  readonly nonceBase: Uint8Array;
  zeroize(): void;
}

/**
 * Derives response AES-256-GCM key and 12-byte nonce base per EHBP / RFC 9458.
 */
export async function deriveResponseKeys(
  exportedSecret: Uint8Array,
  requestEnc: Uint8Array,
  responseNonce: Uint8Array,
): Promise<ResponseKeyMaterial> {
  if (exportedSecret.length !== EXPORT_LENGTH) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidInput,
      `exported secret must be ${EXPORT_LENGTH} bytes, got ${exportedSecret.length}`,
    );
  }
  if (requestEnc.length !== REQUEST_ENC_LENGTH) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidInput,
      `request enc must be ${REQUEST_ENC_LENGTH} bytes, got ${requestEnc.length}`,
    );
  }
  if (responseNonce.length !== RESPONSE_NONCE_LENGTH) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidInput,
      `response nonce must be ${RESPONSE_NONCE_LENGTH} bytes, got ${responseNonce.length}`,
    );
  }

  const salt = concatBytes(requestEnc, responseNonce);
  let prk: Uint8Array | null = null;
  try {
    prk = await hkdfExtract(salt, exportedSecret);
    const key = await hkdfExpand(prk, RESPONSE_KEY_LABEL, AES256_KEY_LENGTH);
    const nonceBase = await hkdfExpand(prk, RESPONSE_NONCE_LABEL, AES_GCM_NONCE_LENGTH);
    return {
      key,
      nonceBase,
      zeroize() {
        zeroize(key);
        zeroize(nonceBase);
      },
    };
  } finally {
    zeroize(salt);
    zeroize(prk);
  }
}

export class ResponseAEAD {
  private readonly cryptoKey: CryptoKey;
  private readonly nonceBase: Uint8Array;
  private seq = 0n;

  private constructor(cryptoKey: CryptoKey, nonceBase: Uint8Array) {
    this.cryptoKey = cryptoKey;
    this.nonceBase = nonceBase;
  }

  static async create(km: ResponseKeyMaterial): Promise<ResponseAEAD> {
    if (km.key.length !== AES256_KEY_LENGTH || km.nonceBase.length !== AES_GCM_NONCE_LENGTH) {
      throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "invalid response key material");
    }
    const cryptoKey = await globalThis.crypto.subtle.importKey(
      "raw",
      toArrayBuffer(km.key),
      { name: "AES-GCM" },
      false,
      ["encrypt", "decrypt"],
    );
    return new ResponseAEAD(cryptoKey, km.nonceBase.slice());
  }

  nonceForSeq(seq: bigint | number): Uint8Array {
    const nonce = new Uint8Array(this.nonceBase);
    let v = typeof seq === "bigint" ? seq : BigInt(seq);
    for (let i = 0; i < 8; i++) {
      nonce[AES_GCM_NONCE_LENGTH - 1 - i]! ^= Number(v & 0xffn);
      v >>= 8n;
    }
    return nonce;
  }

  async seal(plaintext: Uint8Array, aad: Uint8Array = EMPTY_AAD): Promise<Uint8Array> {
    if (this.seq >= MAX_SEQ) {
      throw new MalibuEHBPError(EHBPErrorCode.SequenceOverflow, "response chunk sequence overflow");
    }
    const nonce = this.nonceForSeq(this.seq);
    this.seq += 1n;
    const ct = await globalThis.crypto.subtle.encrypt(
      {
        name: "AES-GCM",
        iv: toArrayBuffer(nonce),
        additionalData: toArrayBuffer(aad),
        tagLength: 128,
      },
      this.cryptoKey,
      toArrayBuffer(plaintext),
    );
    return new Uint8Array(ct);
  }

  async open(ciphertext: Uint8Array, aad: Uint8Array = EMPTY_AAD): Promise<Uint8Array> {
    if (this.seq >= MAX_SEQ) {
      throw new MalibuEHBPError(EHBPErrorCode.SequenceOverflow, "response chunk sequence overflow");
    }
    const nonce = this.nonceForSeq(this.seq);
    try {
      const pt = await globalThis.crypto.subtle.decrypt(
        {
          name: "AES-GCM",
          iv: toArrayBuffer(nonce),
          additionalData: toArrayBuffer(aad),
          tagLength: 128,
        },
        this.cryptoKey,
        toArrayBuffer(ciphertext),
      );
      this.seq += 1n;
      return new Uint8Array(pt);
    } catch (err) {
      throw new MalibuEHBPError(EHBPErrorCode.AEADDecryptFailed, "decrypt response chunk failed", {
        cause: err,
      });
    }
  }

  zeroize(): void {
    zeroize(this.nonceBase);
  }
}

export interface SealedRequest {
  readonly encapKeyHex: string;
  readonly requestEnc: Uint8Array;
  readonly ciphertext: Uint8Array;
  readonly exportedSecret: Uint8Array;
  zeroize(): void;
}

/**
 * Encrypts a non-empty request body into 4-byte length-prefixed HPKE chunks.
 */
export async function sealRequestBody(
  publicKeyRaw: Uint8Array,
  plaintext: Uint8Array,
): Promise<SealedRequest> {
  if (plaintext.length === 0) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "plaintext must not be empty");
  }

  const sender = await setupBaseSender(publicKeyRaw, HPKE_REQUEST_INFO);
  try {
    const exportedSecret = await sender.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);
    const frames: Uint8Array[] = [];

    for (let offset = 0; offset < plaintext.length; offset += REQUEST_CHUNK_SIZE) {
      const end = Math.min(offset + REQUEST_CHUNK_SIZE, plaintext.length);
      const chunk = plaintext.subarray(offset, end);
      const sealed = await sender.seal(EMPTY_AAD, chunk);
      frames.push(uint32BE(sealed.length), sealed);
    }

    const ciphertext = concatBytes(...frames);
    const requestEnc = sender.enc.slice();
    return {
      encapKeyHex: bytesToHex(requestEnc),
      requestEnc,
      ciphertext,
      exportedSecret,
      zeroize() {
        zeroize(exportedSecret);
      },
    };
  } finally {
    sender.zeroize();
  }
}

export interface ResponseDecryptOptions {
  requireFrame?: boolean;
  requireFinalFrame?: boolean;
}

/**
 * Wraps an encrypted HTTP response body stream in an incremental authenticated decryptor.
 * Emits plaintext chunks immediately for SSE streaming and enforces authenticated EOF.
 */
export async function createResponseDecryptStream(
  body: ReadableStream<Uint8Array>,
  responseNonceHeader: string | null,
  exportedSecret: Uint8Array,
  requestEnc: Uint8Array,
  options: ResponseDecryptOptions = {},
): Promise<ReadableStream<Uint8Array>> {
  const requireFrame = options.requireFrame ?? true;
  const requireFinalFrame = options.requireFinalFrame ?? true;

  if (!responseNonceHeader) {
    throw new MalibuEHBPError(
      EHBPErrorCode.MissingResponseNonce,
      `missing ${RESPONSE_NONCE_HEADER} header`,
    );
  }
  if (responseNonceHeader.includes(",")) {
    throw new MalibuEHBPError(
      EHBPErrorCode.DuplicateResponseNonce,
      `duplicate ${RESPONSE_NONCE_HEADER} header`,
    );
  }
  const responseNonce = hexToBytes(responseNonceHeader);
  if (!responseNonce || responseNonce.length !== RESPONSE_NONCE_LENGTH) {
    throw new MalibuEHBPError(
      EHBPErrorCode.InvalidResponseNonce,
      `invalid ${RESPONSE_NONCE_HEADER} header`,
    );
  }

  const km = await deriveResponseKeys(exportedSecret, requestEnc, responseNonce);
  let aead: ResponseAEAD;
  try {
    aead = await ResponseAEAD.create(km);
  } finally {
    km.zeroize();
  }

  const reader = body.getReader();
  let pending: Uint8Array = new Uint8Array(0);
  let authenticated = false;
  let sawFinalFrame = false;
  let finished = false;
  let emptyFrames = 0;

  async function readExact(needed: number): Promise<Uint8Array | null> {
    while (pending.length < needed) {
      const { value, done } = await reader.read();
      if (done) {
        if (pending.length === 0) return null;
        throw new MalibuEHBPError(
          EHBPErrorCode.FramingTruncated,
          "truncated encrypted response frame",
        );
      }
      if (value && value.length > 0) {
        pending = pending.length === 0 ? value : concatBytes(pending, value);
      }
    }
    const out = pending.subarray(0, needed);
    pending = pending.subarray(needed);
    return out;
  }

  return new ReadableStream<Uint8Array>({
    async pull(controller) {
      if (finished) {
        controller.close();
        return;
      }
      try {
        while (true) {
          const lenBytes = await readExact(4);
          if (lenBytes === null) {
            if (requireFrame && !authenticated) {
              throw new MalibuEHBPError(
                EHBPErrorCode.FramingTruncated,
                "response ended before any authenticated frame",
              );
            }
            if (requireFinalFrame && !sawFinalFrame) {
              throw new MalibuEHBPError(
                EHBPErrorCode.FramingTruncated,
                "response stream truncated before authenticated end-of-stream frame",
              );
            }
            finished = true;
            aead.zeroize();
            controller.close();
            return;
          }

          const chunkLen = readUint32BE(lenBytes, 0);
          if (chunkLen === 0) {
            emptyFrames++;
            if (emptyFrames > MAX_CONSECUTIVE_EMPTY_FRAMES) {
              throw new MalibuEHBPError(
                EHBPErrorCode.FramingTruncated,
                "excessive empty frames",
              );
            }
            continue;
          }
          emptyFrames = 0;

          if (chunkLen > MAX_CHUNK_BYTES) {
            throw new MalibuEHBPError(
              EHBPErrorCode.ChunkTooLarge,
              "encrypted response chunk exceeds 64 MiB limit",
            );
          }

          const ciphertext = await readExact(chunkLen);
          if (ciphertext === null) {
            throw new MalibuEHBPError(
              EHBPErrorCode.FramingTruncated,
              "truncated encrypted response chunk",
            );
          }

          const plaintext = await aead.open(ciphertext, EMPTY_AAD);
          authenticated = true;

          if (plaintext.length === 0) {
            // Authenticated zero-length plaintext frame marks end-of-stream.
            // Ensure no trailing unauthenticated bytes follow.
            if (pending.length > 0) {
              throw new MalibuEHBPError(
                EHBPErrorCode.FramingTruncated,
                "unexpected trailing data after authenticated end-of-stream frame",
              );
            }
            while (true) {
              const { value, done } = await reader.read();
              if (done) break;
              if (value && value.length > 0) {
                throw new MalibuEHBPError(
                  EHBPErrorCode.FramingTruncated,
                  "unexpected trailing data after authenticated end-of-stream frame",
                );
              }
            }
            sawFinalFrame = true;
            finished = true;
            aead.zeroize();
            controller.close();
            return;
          }

          controller.enqueue(plaintext);
          return;
        }
      } catch (err) {
        finished = true;
        aead.zeroize();
        try {
          await reader.cancel();
        } catch {
          // ignore cancel errors
        }
        controller.error(err);
      }
    },
    async cancel(reason) {
      finished = true;
      aead.zeroize();
      await reader.cancel(reason);
    },
  });
}

export function isMediaType(contentType: string | null, expected: string): boolean {
  if (!contentType) return false;
  const semi = contentType.indexOf(";");
  const base = (semi >= 0 ? contentType.slice(0, semi) : contentType).trim().toLowerCase();
  return base === expected.toLowerCase();
}
