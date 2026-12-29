import type { AttestationPolicy } from "./attestation.js";
import { concatBytes, toArrayBuffer, utf8Bytes } from "./bytes.js";
import {
  createResponseDecryptStream,
  ENCAPSULATED_KEY_HEADER,
  isMediaType,
  isReservedEHBPHeader,
  KEY_CONFIG_PROBLEM_TYPE,
  PROBLEM_JSON_MEDIA_TYPE,
  RESPONSE_NONCE_HEADER,
  sealRequestBody,
} from "./ehbp.js";
import { EHBPErrorCode, MalibuEHBPError } from "./errors.js";
import {
  DEFAULT_MALIBU_ORIGIN,
  type KeyManagerOptions,
  MalibuKeyManager,
  readBoundedBytes,
  sameOrigin,
} from "./key-manager.js";

export const MALIBU_BASE_URL = `${DEFAULT_MALIBU_ORIGIN}/v1`;
export const MALIBU_ANTHROPIC_BASE_URL = DEFAULT_MALIBU_ORIGIN;

const MAX_PROBLEM_DETAILS_BYTES = 64 * 1024;

export interface MalibuFetchOptions extends KeyManagerOptions {
  /** Optional API key. If set and no Authorization/x-api-key header is present, sends Bearer auth. */
  apiKey?: string;
  /** Optional pre-constructed MalibuKeyManager (shared cache across clients). */
  keyManager?: MalibuKeyManager;
}

async function readRequestBodyBytes(
  input: RequestInfo | URL,
  init?: RequestInit,
): Promise<Uint8Array | null> {
  const body = init?.body !== undefined ? init.body : input instanceof Request ? input.body : null;
  if (body === null || body === undefined) {
    return null;
  }
  if (typeof body === "string") {
    const bytes = utf8Bytes(body);
    return bytes.length > 0 ? bytes : null;
  }
  if (body instanceof Uint8Array) {
    return body.byteLength > 0 ? new Uint8Array(body) : null;
  }
  if (body instanceof ArrayBuffer) {
    return body.byteLength > 0 ? new Uint8Array(body.slice(0)) : null;
  }
  if (ArrayBuffer.isView(body)) {
    const view = body as ArrayBufferView;
    return view.byteLength > 0
      ? new Uint8Array(view.buffer.slice(view.byteOffset, view.byteOffset + view.byteLength))
      : null;
  }
  if (body instanceof URLSearchParams) {
    const bytes = utf8Bytes(body.toString());
    return bytes.length > 0 ? bytes : null;
  }
  if (typeof Blob !== "undefined" && body instanceof Blob) {
    const buf = new Uint8Array(await body.arrayBuffer());
    return buf.length > 0 ? buf : null;
  }
  if (body instanceof ReadableStream) {
    const reader = body.getReader();
    const chunks: Uint8Array[] = [];
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) break;
        if (value && value.length > 0) {
          chunks.push(value instanceof Uint8Array ? value : new Uint8Array(value));
        }
      }
    } finally {
      reader.releaseLock();
    }
    if (chunks.length === 0) return null;
    return chunks.length === 1 ? chunks[0]! : concatBytes(...chunks);
  }
  throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "unsupported request body type");
}

function buildHeaders(input: RequestInfo | URL, init?: RequestInit): Headers {
  const headers = new Headers(input instanceof Request ? input.headers : undefined);
  if (init?.headers) {
    const initHeaders = new Headers(init.headers);
    initHeaders.forEach((value, key) => {
      headers.set(key, value);
    });
  }
  return headers;
}

function extractRequestURL(input: RequestInfo | URL): URL {
  const rawUrl =
    typeof input === "string"
      ? input
      : input instanceof URL
        ? input.toString()
        : input.url;
  try {
    return new URL(rawUrl);
  } catch (err) {
    throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "invalid request URL", { cause: err });
  }
}

async function checkKeyConfigMismatch(
  resp: Response,
): Promise<{ mismatch: boolean; title: string; restoredResponse?: Response }> {
  if (resp.status !== 422) {
    return { mismatch: false, title: "" };
  }
  if (!isMediaType(resp.headers.get("content-type"), PROBLEM_JSON_MEDIA_TYPE)) {
    return { mismatch: false, title: "" };
  }
  let rawBytes: Uint8Array;
  try {
    rawBytes = await readBoundedBytes(resp, MAX_PROBLEM_DETAILS_BYTES);
  } catch (err) {
    if (err instanceof MalibuEHBPError && err.code === EHBPErrorCode.ChunkTooLarge) {
      throw new MalibuEHBPError(
        EHBPErrorCode.ChunkTooLarge,
        `problem details response exceeded ${MAX_PROBLEM_DETAILS_BYTES} bytes`,
        { cause: err },
      );
    }
    throw err;
  }

  try {
    const parsed = JSON.parse(new TextDecoder("utf-8").decode(rawBytes)) as {
      type?: unknown;
      title?: unknown;
    };
    if (parsed && typeof parsed === "object" && parsed.type === KEY_CONFIG_PROBLEM_TYPE) {
      return {
        mismatch: true,
        title: typeof parsed.title === "string" && parsed.title ? parsed.title : "key configuration mismatch",
      };
    }
  } catch {
    // Not valid problem details JSON; restore body for caller.
  }

  const restoredHeaders = new Headers(resp.headers);
  restoredHeaders.set("content-length", String(rawBytes.byteLength));
  return {
    mismatch: false,
    title: "",
    restoredResponse: new Response(toArrayBuffer(rawBytes), {
      status: resp.status,
      statusText: resp.statusText,
      headers: restoredHeaders,
    }),
  };
}

/**
 * Creates a drop-in RFC 9458 EHBP-encrypting fetch function compatible with
 * the official OpenAI and Anthropic TypeScript/JavaScript SDKs.
 */
export function createMalibuFetch(options: MalibuFetchOptions = {}): typeof globalThis.fetch {
  const fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
  const keyManager =
    options.keyManager ??
    new MalibuKeyManager({
      baseURL: options.baseURL ?? DEFAULT_MALIBU_ORIGIN,
      verifyAttestation: options.verifyAttestation,
      attestationPolicy: options.attestationPolicy,
      keyTtlMs: options.keyTtlMs,
      discoveryTimeoutMs: options.discoveryTimeoutMs,
      keysQuery: options.keysQuery,
      fetch: fetchImpl,
      now: options.now,
      sleep: options.sleep,
    });
  const apiKey = options.apiKey;

  return async function malibuFetch(
    input: RequestInfo | URL,
    init?: RequestInit,
  ): Promise<Response> {
    const reqUrl = extractRequestURL(input);
    if (reqUrl.username !== "" || reqUrl.password !== "") {
      throw new MalibuEHBPError(EHBPErrorCode.InvalidInput, "request URL must not include credentials");
    }
    if (!sameOrigin(keyManager.origin, reqUrl)) {
      throw new MalibuEHBPError(
        EHBPErrorCode.InvalidInput,
        `request origin ${reqUrl.origin} does not match configured Malibu origin ${keyManager.origin.origin}`,
      );
    }

    const baseHeaders = buildHeaders(input, init);
    baseHeaders.forEach((_, name) => {
      if (isReservedEHBPHeader(name)) {
        throw new MalibuEHBPError(
          EHBPErrorCode.InvalidInput,
          `reserved EHBP header cannot be set by callers: ${name}`,
        );
      }
    });

    if (apiKey && !baseHeaders.has("authorization") && !baseHeaders.has("x-api-key")) {
      baseHeaders.set("authorization", `Bearer ${apiKey}`);
    }

    const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
    const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
    const plaintextBody = await readRequestBodyBytes(input, init);

    // Bodyless requests (e.g. GET /v1/models) pass through unencrypted with redirect blocking.
    if (plaintextBody === null) {
      const resp = await fetchImpl(reqUrl.toString(), {
        method,
        headers: baseHeaders,
        redirect: "manual",
        signal,
      });
      if (resp.status >= 300 && resp.status < 400) {
        try {
          await resp.body?.cancel();
        } catch {
          // ignore
        }
        throw new MalibuEHBPError(
          EHBPErrorCode.UnexpectedRedirect,
          `unexpected redirect (${resp.status}) on request`,
        );
      }
      return resp;
    }

    for (let attempt = 0; attempt < 2; attempt++) {
      const state = await keyManager.getKey(false);
      const sealed = await sealRequestBody(state.keyConfig.publicKey, plaintextBody);

      try {
        const reqHeaders = new Headers(baseHeaders);
        reqHeaders.set(ENCAPSULATED_KEY_HEADER, sealed.encapKeyHex);
        reqHeaders.delete("content-length");

        const resp = await fetchImpl(reqUrl.toString(), {
          method,
          headers: reqHeaders,
          body: new Uint8Array(sealed.ciphertext),
          redirect: "manual",
          signal,
        });

        const mismatchCheck = await checkKeyConfigMismatch(resp);
        if (mismatchCheck.mismatch) {
          if (attempt === 0) {
            await keyManager.refreshStaleKey(state.keyConfig.fingerprint);
            continue;
          }
          throw new MalibuEHBPError(EHBPErrorCode.KeyConfigMismatch, mismatchCheck.title);
        }

        const effectiveResp = mismatchCheck.restoredResponse ?? resp;

        if (effectiveResp.status >= 300 && effectiveResp.status < 400) {
          try {
            await effectiveResp.body?.cancel();
          } catch {
            // ignore
          }
          throw new MalibuEHBPError(
            EHBPErrorCode.UnexpectedRedirect,
            `unexpected redirect (${effectiveResp.status}) in response to encrypted request`,
          );
        }

        const responseNonce = effectiveResp.headers.get(RESPONSE_NONCE_HEADER);
        if (!responseNonce && effectiveResp.status >= 400) {
          return effectiveResp;
        }

        if (effectiveResp.status === 204 || effectiveResp.status === 205) {
          try {
            await effectiveResp.body?.cancel();
          } catch {
            // ignore
          }
          throw new MalibuEHBPError(
            EHBPErrorCode.FramingTruncated,
            `status ${effectiveResp.status} cannot carry an authenticated frame`,
          );
        }

        if (!effectiveResp.body) {
          throw new MalibuEHBPError(
            EHBPErrorCode.FramingTruncated,
            "encrypted response has no body",
          );
        }

        const decryptedStream = await createResponseDecryptStream(
          effectiveResp.body,
          responseNonce,
          sealed.exportedSecret,
          sealed.requestEnc,
          {
            requireFrame: effectiveResp.status < 400,
            requireFinalFrame: true,
          },
        );

        const respHeaders = new Headers(effectiveResp.headers);
        respHeaders.delete("content-length");
        respHeaders.delete("content-encoding");

        return new Response(decryptedStream, {
          status: effectiveResp.status,
          statusText: effectiveResp.statusText,
          headers: respHeaders,
        });
      } finally {
        sealed.zeroize();
      }
    }

    throw new MalibuEHBPError(EHBPErrorCode.KeyConfigMismatch, "key rotation retry exhausted");
  };
}

export interface MalibuClientHelperOptions {
  apiKey?: string;
  baseURL?: string;
  verifyAttestation?: boolean;
  attestationPolicy?: AttestationPolicy;
  keyTtlMs?: number;
  discoveryTimeoutMs?: number;
  keysQuery?: string;
  fetch?: typeof globalThis.fetch;
  keyManager?: MalibuKeyManager;
}

export interface MalibuOpenAIHelperOptions<TClient = unknown> extends MalibuClientHelperOptions {
  /** Optional OpenAI constructor (if omitted, dynamically imports "openai"). */
  OpenAI?: new (opts: Record<string, unknown>) => TClient;
  /** Additional options forwarded to the OpenAI constructor. */
  clientOptions?: Record<string, unknown>;
}

function readEnv(name: string): string | undefined {
  return typeof process !== "undefined" && process.env ? process.env[name] : undefined;
}

/**
 * Convenience helper that creates an OpenAI client wired to Malibu EHBP encryption.
 */
export async function createOpenAI<TClient = unknown>(
  options: MalibuOpenAIHelperOptions<TClient> = {},
): Promise<TClient> {
  const baseURL = options.baseURL ?? MALIBU_BASE_URL;
  const malibuFetch = createMalibuFetch({
    apiKey: options.apiKey,
    baseURL,
    verifyAttestation: options.verifyAttestation,
    attestationPolicy: options.attestationPolicy,
    keyTtlMs: options.keyTtlMs,
    discoveryTimeoutMs: options.discoveryTimeoutMs,
    keysQuery: options.keysQuery,
    fetch: options.fetch,
    keyManager: options.keyManager,
  });

  let OpenAICtor = options.OpenAI;
  if (!OpenAICtor) {
    try {
      const pkg = "openai";
      const mod = (await import(pkg)) as { default?: unknown; OpenAI?: unknown };
      OpenAICtor = (mod.OpenAI ?? mod.default) as new (opts: Record<string, unknown>) => TClient;
    } catch (err) {
      throw new MalibuEHBPError(
        EHBPErrorCode.InvalidInput,
        'package "openai" is not installed; install it or pass { OpenAI }',
        { cause: err },
      );
    }
  }

  return new OpenAICtor({
    ...(options.clientOptions ?? {}),
    apiKey: options.apiKey ?? readEnv("MALIBU_API_KEY") ?? readEnv("OPENAI_API_KEY"),
    baseURL,
    fetch: malibuFetch,
  });
}

export interface MalibuAnthropicHelperOptions<TClient = unknown> extends MalibuClientHelperOptions {
  /** Optional Anthropic constructor (if omitted, dynamically imports "@anthropic-ai/sdk"). */
  Anthropic?: new (opts: Record<string, unknown>) => TClient;
  /** Additional options forwarded to the Anthropic constructor. */
  clientOptions?: Record<string, unknown>;
}

/**
 * Convenience helper that creates an Anthropic client wired to Malibu EHBP encryption.
 */
export async function createAnthropic<TClient = unknown>(
  options: MalibuAnthropicHelperOptions<TClient> = {},
): Promise<TClient> {
  const baseURL = options.baseURL ?? MALIBU_ANTHROPIC_BASE_URL;
  const malibuFetch = createMalibuFetch({
    apiKey: options.apiKey,
    baseURL,
    verifyAttestation: options.verifyAttestation,
    attestationPolicy: options.attestationPolicy,
    keyTtlMs: options.keyTtlMs,
    discoveryTimeoutMs: options.discoveryTimeoutMs,
    keysQuery: options.keysQuery,
    fetch: options.fetch,
    keyManager: options.keyManager,
  });

  let AnthropicCtor = options.Anthropic;
  if (!AnthropicCtor) {
    try {
      const pkg = "@anthropic-ai/sdk";
      const mod = (await import(pkg)) as { default?: unknown; Anthropic?: unknown };
      AnthropicCtor = (mod.Anthropic ?? mod.default) as new (
        opts: Record<string, unknown>,
      ) => TClient;
    } catch (err) {
      throw new MalibuEHBPError(
        EHBPErrorCode.InvalidInput,
        'package "@anthropic-ai/sdk" is not installed; install it or pass { Anthropic }',
        { cause: err },
      );
    }
  }

  return new AnthropicCtor({
    ...(options.clientOptions ?? {}),
    apiKey: options.apiKey ?? readEnv("MALIBU_API_KEY") ?? readEnv("ANTHROPIC_API_KEY"),
    baseURL,
    fetch: malibuFetch,
  });
}
