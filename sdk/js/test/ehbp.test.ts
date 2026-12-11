import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { bytesToHex, concatBytes, uint32BE, utf8Bytes } from "../src/bytes.js";
import {
  createResponseDecryptStream,
  deriveResponseKeys,
  parseOhttpKeys,
  ResponseAEAD,
} from "../src/ehbp.js";
import { EHBPErrorCode, MalibuEHBPError } from "../src/errors.js";

async function makeEncryptedResponse(chunks: Uint8Array[], includeFinalFrame = true) {
  const exportedSecret = crypto.getRandomValues(new Uint8Array(32));
  const requestEnc = crypto.getRandomValues(new Uint8Array(32));
  const responseNonce = crypto.getRandomValues(new Uint8Array(32));
  const km = await deriveResponseKeys(exportedSecret, requestEnc, responseNonce);
  const aead = await ResponseAEAD.create(km);

  const frames: Uint8Array[] = [];
  for (const chunk of chunks) {
    const ct = await aead.seal(chunk);
    frames.push(uint32BE(ct.length), ct);
  }
  if (includeFinalFrame) {
    const finalCt = await aead.seal(new Uint8Array(0));
    frames.push(uint32BE(finalCt.length), finalCt);
  }
  km.zeroize();
  aead.zeroize();

  return {
    exportedSecret,
    requestEnc,
    responseNonceHex: bytesToHex(responseNonce),
    ciphertext: concatBytes(...frames),
  };
}

function streamFromBytes(bytes: Uint8Array): ReadableStream<Uint8Array> {
  return new ReadableStream({
    start(controller) {
      controller.enqueue(bytes);
      controller.close();
    },
  });
}

describe("EHBP framing and error handling", () => {
  it("delivers SSE streaming chunks incrementally", async () => {
    const chunks = [
      utf8Bytes('data: {"delta":"one"}\n\n'),
      utf8Bytes('data: {"delta":"two"}\n\n'),
      utf8Bytes("data: [DONE]\n\n"),
    ];
    const enc = await makeEncryptedResponse(chunks, true);
    const decrypted = await createResponseDecryptStream(
      streamFromBytes(enc.ciphertext),
      enc.responseNonceHex,
      enc.exportedSecret,
      enc.requestEnc,
    );

    const reader = decrypted.getReader();
    const got: string[] = [];
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      got.push(new TextDecoder().decode(value));
    }
    assert.deepEqual(got, chunks.map((c) => new TextDecoder().decode(c)));
  });

  it("rejects tampered ciphertext", async () => {
    const enc = await makeEncryptedResponse([utf8Bytes('{"ok":true}')], true);
    enc.ciphertext[8]! ^= 0x01;

    const decrypted = await createResponseDecryptStream(
      streamFromBytes(enc.ciphertext),
      enc.responseNonceHex,
      enc.exportedSecret,
      enc.requestEnc,
    );
    const reader = decrypted.getReader();
    await assert.rejects(
      async () => {
        while (!(await reader.read()).done) {
          // drain
        }
      },
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AEADDecryptFailed,
    );
  });

  it("rejects truncated stream missing final empty frame", async () => {
    const enc = await makeEncryptedResponse([utf8Bytes('{"partial":true}')], false);
    const decrypted = await createResponseDecryptStream(
      streamFromBytes(enc.ciphertext),
      enc.responseNonceHex,
      enc.exportedSecret,
      enc.requestEnc,
      { requireFrame: true, requireFinalFrame: true },
    );
    const reader = decrypted.getReader();
    await assert.rejects(
      async () => {
        while (!(await reader.read()).done) {
          // drain
        }
      },
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.FramingTruncated,
    );
  });

  it("rejects trailing unauthenticated bytes after end-of-stream frame", async () => {
    const enc = await makeEncryptedResponse([utf8Bytes('{"ok":true}')], true);
    const withTrailing = concatBytes(enc.ciphertext, new Uint8Array([0xde, 0xad]));

    const decrypted = await createResponseDecryptStream(
      streamFromBytes(withTrailing),
      enc.responseNonceHex,
      enc.exportedSecret,
      enc.requestEnc,
    );
    const reader = decrypted.getReader();
    await assert.rejects(
      async () => {
        while (!(await reader.read()).done) {
          // drain
        }
      },
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.FramingTruncated,
    );
  });

  it("rejects unsupported KEM/KDF/AEAD in ohttp-keys", async () => {
    const badKem = new Uint8Array(41);
    badKem[0] = 1;
    badKem[1] = 0x00;
    badKem[2] = 0x10; // P-256 instead of X25519
    await assert.rejects(
      () => parseOhttpKeys(badKem),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.UnsupportedSuite,
    );
  });
});
