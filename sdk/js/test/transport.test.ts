import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { bytesToHex, concatBytes, hexToBytes, readUint32BE, uint32BE, utf8Bytes } from "../src/bytes.js";
import {
  ATTESTATION_PATH,
  deriveResponseKeys,
  ENCAPSULATED_KEY_HEADER,
  EXPORT_LABEL,
  EXPORT_LENGTH,
  HPKE_REQUEST_INFO,
  KEY_CONFIG_PROBLEM_TYPE,
  KEYS_MEDIA_TYPE,
  KEYS_PATH,
  PROBLEM_JSON_MEDIA_TYPE,
  RESPONSE_NONCE_HEADER,
  ResponseAEAD,
} from "../src/ehbp.js";
import { EHBPErrorCode, MalibuEHBPError } from "../src/errors.js";
import { setupBaseRecipient } from "../src/hpke.js";
import { createAnthropic, createMalibuFetch, createOpenAI } from "../src/transport.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const vectorsPath = resolve(__dirname, "../../../../test-vectors/ehbp-vectors.json");
const vectors = JSON.parse(readFileSync(vectorsPath, "utf8"));

const privKey = hexToBytes(vectors.key_config.private_key_hex)!;
const pubKey = hexToBytes(vectors.key_config.public_key_hex)!;
const ohttpKeys = hexToBytes(vectors.key_config.ohttp_keys_hex)!;

async function decryptServerRequest(
  encHex: string,
  bodyBytes: Uint8Array,
): Promise<{ plaintext: string; exportedSecret: Uint8Array; requestEnc: Uint8Array }> {
  const enc = hexToBytes(encHex)!;
  const recipient = await setupBaseRecipient(enc, privKey, pubKey, HPKE_REQUEST_INFO);
  const parts: Uint8Array[] = [];
  let offset = 0;
  while (offset < bodyBytes.length) {
    const len = readUint32BE(bodyBytes, offset);
    offset += 4;
    const ct = bodyBytes.subarray(offset, offset + len);
    offset += len;
    parts.push(await recipient.open(new Uint8Array(0), ct));
  }
  const exportedSecret = await recipient.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);
  recipient.zeroize();
  return {
    plaintext: new TextDecoder().decode(concatBytes(...parts)),
    exportedSecret,
    requestEnc: enc,
  };
}

async function encryptServerResponse(
  exportedSecret: Uint8Array,
  requestEnc: Uint8Array,
  chunks: Uint8Array[],
): Promise<{ nonceHex: string; body: Uint8Array }> {
  const nonce = crypto.getRandomValues(new Uint8Array(32));
  const km = await deriveResponseKeys(exportedSecret, requestEnc, nonce);
  const aead = await ResponseAEAD.create(km);
  const frames: Uint8Array[] = [];
  for (const chunk of chunks) {
    const ct = await aead.seal(chunk);
    frames.push(uint32BE(ct.length), ct);
  }
  const finalCt = await aead.seal(new Uint8Array(0));
  frames.push(uint32BE(finalCt.length), finalCt);
  km.zeroize();
  aead.zeroize();
  return { nonceHex: bytesToHex(nonce), body: concatBytes(...frames) };
}

describe("createMalibuFetch transport", () => {
  it("encrypts requests and decrypts non-streaming and SSE streaming responses with attestation", async () => {
    let keyFetches = 0;
    let attFetches = 0;

    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        keyFetches++;
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      if (url.pathname === ATTESTATION_PATH) {
        attFetches++;
        return new Response(JSON.stringify(vectors.tdx_attestation.bundle), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      const headers = new Headers(init?.headers);
      const encHex = headers.get(ENCAPSULATED_KEY_HEADER);
      assert.ok(encHex, "request must carry Ehbp-Encapsulated-Key");
      assert.equal(headers.get("authorization"), "Bearer test-key");

      const bodyBytes = init?.body instanceof Uint8Array ? init.body : new Uint8Array();
      const { plaintext, exportedSecret, requestEnc } = await decryptServerRequest(encHex, bodyBytes);
      const parsed = JSON.parse(plaintext) as { stream?: boolean };

      if (parsed.stream) {
        const sse = [
          utf8Bytes('data: {"choices":[{"delta":{"content":"Hi"}}]}\n\n'),
          utf8Bytes("data: [DONE]\n\n"),
        ];
        const resp = await encryptServerResponse(exportedSecret, requestEnc, sse);
        return new Response(new Uint8Array(resp.body), {
          status: 200,
          headers: {
            "content-type": "text/event-stream",
            [RESPONSE_NONCE_HEADER]: resp.nonceHex,
          },
        });
      }

      const jsonResp = utf8Bytes(JSON.stringify({ id: "chatcmpl-ok", echo: parsed }));
      const resp = await encryptServerResponse(exportedSecret, requestEnc, [jsonResp]);
      return new Response(new Uint8Array(resp.body), {
        status: 200,
        headers: {
          "content-type": "application/json",
          [RESPONSE_NONCE_HEADER]: resp.nonceHex,
        },
      });
    };

    const malibuFetch = createMalibuFetch({
      baseURL: "https://api.malibu.tech/v1",
      apiKey: "test-key",
      verifyAttestation: true,
      attestationPolicy: { expectedMrtd: vectors.tdx_attestation.mrtd },
      fetch: mockFetch,
    });

    // Non-streaming
    const r1 = await malibuFetch("https://api.malibu.tech/v1/chat/completions", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "deepseek-v4.1-flash-uncensored-tee", stream: false }),
    });
    assert.equal(r1.status, 200);
    const data1 = (await r1.json()) as { id: string };
    assert.equal(data1.id, "chatcmpl-ok");

    // Streaming SSE (uses cached key!)
    const r2 = await malibuFetch("https://api.malibu.tech/v1/chat/completions", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "deepseek-v4.1-flash-uncensored-tee", stream: true }),
    });
    assert.equal(r2.status, 200);
    const sseText = await r2.text();
    assert.ok(sseText.includes('"content":"Hi"'));
    assert.ok(sseText.includes("[DONE]"));

    assert.equal(keyFetches, 1, "keys should be cached across requests");
    assert.equal(attFetches, 1, "attestation should be cached across requests");
  });

  it("retries once transparently on 422 key-config rotation", async () => {
    let keyFetches = 0;
    let postAttempts = 0;

    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        keyFetches++;
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      postAttempts++;
      if (postAttempts === 1) {
        return new Response(
          JSON.stringify({ type: KEY_CONFIG_PROBLEM_TYPE, title: "stale key rotated" }),
          { status: 422, headers: { "content-type": PROBLEM_JSON_MEDIA_TYPE } },
        );
      }
      const headers = new Headers(init?.headers);
      const { exportedSecret, requestEnc } = await decryptServerRequest(
        headers.get(ENCAPSULATED_KEY_HEADER)!,
        init?.body as Uint8Array,
      );
      const resp = await encryptServerResponse(exportedSecret, requestEnc, [utf8Bytes('{"rotated":true}')]);
      return new Response(new Uint8Array(resp.body), {
        status: 200,
        headers: {
          "content-type": "application/json",
          [RESPONSE_NONCE_HEADER]: resp.nonceHex,
        },
      });
    };

    const malibuFetch = createMalibuFetch({
      baseURL: "https://api.malibu.tech/v1",
      verifyAttestation: false,
      fetch: mockFetch,
    });

    const resp = await malibuFetch("https://api.malibu.tech/v1/chat/completions", {
      method: "POST",
      body: JSON.stringify({ model: "glm-5.3-flash-uncensored" }),
    });
    assert.equal(resp.status, 200);
    assert.deepEqual(await resp.json(), { rotated: true });
    assert.equal(keyFetches, 2);
    assert.equal(postAttempts, 2);
  });

  it("enforces HTTPS-only except explicit loopback", () => {
    assert.throws(
      () => createMalibuFetch({ baseURL: "http://api.malibu.tech/v1" }),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.InsecureTransport,
    );
    assert.doesNotThrow(() => createMalibuFetch({ baseURL: "http://127.0.0.1:8080/v1" }));
    assert.doesNotThrow(() => createMalibuFetch({ baseURL: "http://localhost:8080/v1" }));
  });

  it("blocks redirects on key discovery and inference requests", async () => {
    const redirectFetch: typeof globalThis.fetch = async () =>
      new Response(null, { status: 302, headers: { location: "https://evil.example/" } });

    const malibuFetch = createMalibuFetch({
      baseURL: "https://api.malibu.tech/v1",
      verifyAttestation: false,
      fetch: redirectFetch,
    });

    await assert.rejects(
      () =>
        malibuFetch("https://api.malibu.tech/v1/chat/completions", {
          method: "POST",
          body: "{}",
        }),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.UnexpectedRedirect,
    );
  });

  it("rejects caller-supplied reserved EHBP headers", async () => {
    const malibuFetch = createMalibuFetch({
      baseURL: "https://api.malibu.tech/v1",
      verifyAttestation: false,
      fetch: async () => new Response("ok"),
    });

    await assert.rejects(
      () =>
        malibuFetch("https://api.malibu.tech/v1/chat/completions", {
          method: "POST",
          headers: { [ENCAPSULATED_KEY_HEADER]: "00".repeat(32) },
          body: "{}",
        }),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.InvalidInput,
    );
  });

  it("fails closed when attestation verification fails", async () => {
    const mockFetch: typeof globalThis.fetch = async (input) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (url.pathname === KEYS_PATH) {
        return new Response(new Uint8Array(ohttpKeys), {
          status: 200,
          headers: { "content-type": KEYS_MEDIA_TYPE },
        });
      }
      if (url.pathname === ATTESTATION_PATH) {
        return new Response(
          JSON.stringify({ ...vectors.tdx_attestation.bundle, attested: false }),
          { status: 200, headers: { "content-type": "application/json" } },
        );
      }
      throw new Error("inference endpoint must never be called when attestation fails");
    };

    const malibuFetch = createMalibuFetch({
      baseURL: "https://api.malibu.tech/v1",
      verifyAttestation: true,
      fetch: mockFetch,
    });

    await assert.rejects(
      () =>
        malibuFetch("https://api.malibu.tech/v1/chat/completions", {
          method: "POST",
          body: JSON.stringify({ model: "deepseek-v4.1-flash-uncensored-tee" }),
        }),
      (err: unknown) => err instanceof MalibuEHBPError && err.code === EHBPErrorCode.AttestationFailed,
    );
  });

  it("wires createOpenAI and createAnthropic helpers cleanly", async () => {
    class MockClient {
      readonly opts: Record<string, unknown>;
      constructor(opts: Record<string, unknown>) {
        this.opts = opts;
      }
    }

    const openai = await createOpenAI({
      apiKey: "sk-malibu-test",
      OpenAI: MockClient,
    });
    assert.equal(openai.opts.baseURL, "https://api.malibu.tech/v1");
    assert.equal(openai.opts.apiKey, "sk-malibu-test");
    assert.equal(typeof openai.opts.fetch, "function");

    const anthropic = await createAnthropic({
      apiKey: "sk-malibu-test",
      Anthropic: MockClient,
    });
    assert.equal(anthropic.opts.baseURL, "https://api.malibu.tech");
    assert.equal(anthropic.opts.apiKey, "sk-malibu-test");
    assert.equal(typeof anthropic.opts.fetch, "function");
  });
});
