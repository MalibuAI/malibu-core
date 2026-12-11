import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { bytesToHex, hexToBytes, readUint32BE, utf8Bytes } from "../src/bytes.js";
import {
  createResponseDecryptStream,
  deriveResponseKeys,
  EXPORT_LABEL,
  EXPORT_LENGTH,
  HPKE_REQUEST_INFO,
  parseOhttpKeys,
  ResponseAEAD,
  sealRequestBody,
} from "../src/ehbp.js";
import { setupBaseRecipient, setupBaseSender } from "../src/hpke.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const vectorsPath = resolve(__dirname, "../../../../test-vectors/ehbp-vectors.json");
const vectors = JSON.parse(readFileSync(vectorsPath, "utf8"));

describe("HPKE and Go ehbp/ cross-language vectors", () => {
  it("parses RFC 9458 application/ohttp-keys matching Go ehbp", async () => {
    const raw = hexToBytes(vectors.key_config.ohttp_keys_hex)!;
    const parsed = await parseOhttpKeys(raw);
    assert.equal(parsed.keyId, vectors.key_config.key_id);
    assert.equal(bytesToHex(parsed.publicKey), vectors.key_config.public_key_hex);
    assert.equal(parsed.sha256Hex, vectors.key_config.ohttp_keys_sha256);
    assert.equal(parsed.fingerprint, vectors.key_config.fingerprint);
  });

  it("derives response keys and sequence nonces matching Go ehbp", async () => {
    const v = vectors.response_key_derivation;
    const km = await deriveResponseKeys(
      hexToBytes(v.exported_secret_hex)!,
      hexToBytes(v.request_enc_hex)!,
      hexToBytes(v.response_nonce_hex)!,
    );
    assert.equal(bytesToHex(km.key), v.derived_key_hex);
    assert.equal(bytesToHex(km.nonceBase), v.derived_nonce_base_hex);

    const aead = await ResponseAEAD.create(km);
    assert.equal(bytesToHex(aead.nonceForSeq(0)), v.seq0_nonce_hex);
    assert.equal(bytesToHex(aead.nonceForSeq(1)), v.seq1_nonce_hex);
    assert.equal(bytesToHex(aead.nonceForSeq(256)), v.seq256_nonce_hex);
    km.zeroize();
    aead.zeroize();
  });

  it("decrypts Go-sealed request and matches exported secret", async () => {
    const enc = hexToBytes(vectors.roundtrip.encap_key_hex)!;
    const priv = hexToBytes(vectors.key_config.private_key_hex)!;
    const pub = hexToBytes(vectors.key_config.public_key_hex)!;
    const framed = hexToBytes(vectors.roundtrip.request_ciphertext_hex)!;

    const recipient = await setupBaseRecipient(enc, priv, pub, HPKE_REQUEST_INFO);
    const chunkLen = readUint32BE(framed, 0);
    const ct = framed.subarray(4, 4 + chunkLen);
    const pt = await recipient.open(new Uint8Array(0), ct);
    assert.equal(new TextDecoder().decode(pt), vectors.roundtrip.request_plaintext);

    const exported = await recipient.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);
    assert.equal(bytesToHex(exported), vectors.roundtrip.exported_secret_hex);
    recipient.zeroize();
  });

  it("decrypts Go-sealed streaming SSE response end-to-end", async () => {
    const respCipher = hexToBytes(vectors.roundtrip.response_ciphertext_hex)!;
    // Split into arbitrary 17-byte network chunks to test incremental framing
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        for (let i = 0; i < respCipher.length; i += 17) {
          controller.enqueue(respCipher.subarray(i, Math.min(i + 17, respCipher.length)));
        }
        controller.close();
      },
    });

    const decrypted = await createResponseDecryptStream(
      stream,
      vectors.roundtrip.response_nonce_hex,
      hexToBytes(vectors.roundtrip.exported_secret_hex)!,
      hexToBytes(vectors.roundtrip.encap_key_hex)!,
    );

    const reader = decrypted.getReader();
    const parts: Uint8Array[] = [];
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      parts.push(value);
    }
    const text = new TextDecoder().decode(Buffer.concat(parts));
    assert.equal(text, vectors.roundtrip.response_plaintext);
  });

  it("round-trips JS sender -> JS recipient with matching exported secret", async () => {
    const priv = hexToBytes(vectors.key_config.private_key_hex)!;
    const pub = hexToBytes(vectors.key_config.public_key_hex)!;
    const message = utf8Bytes("confidential inference payload");

    const sender = await setupBaseSender(pub, HPKE_REQUEST_INFO);
    const ct = await sender.seal(new Uint8Array(0), message);
    const senderExp = await sender.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);

    const recipient = await setupBaseRecipient(sender.enc, priv, pub, HPKE_REQUEST_INFO);
    const pt = await recipient.open(new Uint8Array(0), ct);
    const recipientExp = await recipient.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);

    assert.deepEqual(pt, message);
    assert.deepEqual(senderExp, recipientExp);

    const sealed = await sealRequestBody(pub, message);
    assert.equal(sealed.encapKeyHex.length, 64);
    assert.ok(sealed.ciphertext.length > message.length);
    sealed.zeroize();
    sender.zeroize();
    recipient.zeroize();
  });
});
