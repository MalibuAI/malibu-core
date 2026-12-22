import { readFileSync, statSync } from "node:fs";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { homedir } from "node:os";
import { join } from "node:path";

import {
  anthropicToChat,
  BridgeError,
  ChatStreamToAnthropic,
  chatErrorToAnthropic,
  chatToAnthropic,
  type ConvertedRequest,
  estimateInputTokens,
} from "./anthropic-bridge.js";
import { type AttestationPolicy, MALIBU_TEE_APP_IDENTITY } from "./attestation.js";
import { toArrayBuffer } from "./bytes.js";
import { RESPONSE_NONCE_HEADER } from "./ehbp.js";
import { MalibuEHBPError } from "./errors.js";
import {
  type CachedKeyState,
  DEFAULT_MALIBU_ORIGIN,
  isLoopbackHostname,
  MalibuKeyManager,
} from "./key-manager.js";
import { createMalibuFetch } from "./transport.js";

/**
 * Local EHBP loopback proxy (malibu-core#295).
 *
 * Off-the-shelf coding agents (Claude Code, Cline, OpenCode) speak plain
 * OpenAI or Anthropic HTTP. Pointed at this proxy on 127.0.0.1, every
 * request body is sealed with RFC 9458 EHBP to a key that the proxy has
 * bound, by verifying the Intel TDX quote itself, to the model's attested TEE
 * route. Nothing is ever sent unsealed: a model without an attested route, a
 * failed quote, or a body that cannot be read is refused locally.
 *
 * Anthropic /v1/messages requests are converted to /v1/chat/completions on
 * this machine before sealing (a TEE route serves chat completions, and the
 * gateway cannot convert a body it cannot read), and the decrypted reply is
 * converted back, streaming included.
 */

export const DEFAULT_PROXY_PORT = 8473;
export const DEFAULT_PROXY_MAX_BODY_BYTES = 32 * 1024 * 1024;
/** Header the proxy adds to every response it relays (see README). */
export const PROXY_STATUS_HEADER = "X-Malibu-Proxy";
const MAX_MODEL_MANAGERS = 32;
const NOT_ATTESTED_TTL_MS = 60_000;
const MAX_NOT_ATTESTED = 256;
const MAX_CONNECTIONS = 64;
const REQUEST_TIMEOUT_MS = 120_000;
const MODEL_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$/;

type Shape = "openai" | "anthropic";

/** POST paths the proxy serves, with their wire shape. */
const ROUTES: ReadonlyMap<string, Shape> = new Map([
  ["/v1/chat/completions", "openai"],
  ["/v1/messages", "anthropic"],
  ["/v1/messages/count_tokens", "anthropic"],
]);

/** Request headers copied from the local client to Malibu (lowercase). */
const FORWARDED_REQUEST_HEADERS = new Set(["accept", "idempotency-key", "x-request-id"]);

/**
 * Upstream response headers copied back (lowercase). Response headers are
 * not covered by EHBP, so only informational ones pass.
 */
const RELAYED_RESPONSE_HEADERS = new Set([
  "content-type",
  "retry-after",
  "x-request-id",
  "x-malibu-tee",
  "x-malibu-ehbp-key-id",
  "x-malibu-ehbp-boundary",
]);
const RELAYED_RESPONSE_PREFIXES = ["x-ratelimit-"];
/** Status for responses the proxy answers itself (refusals, count_tokens, health). */
const LOCAL_STATUS = "v=1; ehbp=none; attestation=none; response=local";
/** Largest unauthenticated body read from Malibu (plaintext errors). */
const MAX_PLAINTEXT_BODY = 64 * 1024;
/** Largest /v1/models listing relayed. */
const MAX_MODELS_BODY = 4 * 1024 * 1024;
/** Largest decrypted non-streaming reply buffered. */
const MAX_SEALED_REPLY = 64 * 1024 * 1024;
const MALIBU_KEY_RE = /^mp_[A-Za-z0-9_-]{8,256}$/;

export interface MalibuProxyOptions {
  /** Loopback address to bind: 127.0.0.1 (default), ::1 or localhost. Anything else is refused. */
  host?: string;
  /** Port to bind (default 8473; 0 picks a free port). */
  port?: number;
  /** Malibu gateway origin (default https://api.malibu.tech). */
  baseURL?: string;
  /**
   * Malibu API key. When set it replaces whatever credential the local
   * client sends. When unset, a Malibu key (`mp_...`) sent by the client in
   * Authorization or x-api-key is forwarded; any other credential is refused
   * locally and never leaves this machine.
   */
  apiKey?: string;
  /**
   * Attestation policy every model's route must satisfy before a request is
   * sealed to it. Default: MALIBU_TEE_APP_IDENTITY (Malibu's app identity,
   * survives releases). `{}` checks the quote and key binding only.
   */
  attestationPolicy?: AttestationPolicy;
  /** Largest request body accepted from the local client (default 32 MiB). */
  maxBodyBytes?: number;
  /** Key and attestation discovery timeout in ms (default 10000). */
  discoveryTimeoutMs?: number;
  /** One line per request: method, route, model, status, duration. Never bodies, prompts or keys. */
  log?: (line: string) => void;
  /** @internal Underlying fetch (tests). */
  fetch?: typeof globalThis.fetch;
  /** @internal Clock override (tests). */
  now?: () => number;
}

export interface MalibuProxy {
  /** http://host:port of the listening proxy. */
  readonly url: string;
  readonly port: number;
  readonly host: string;
  /** Verify a model's TEE route now (used at startup). Throws if it does not verify. */
  verifyModel(model?: string): Promise<CachedKeyState>;
  close(): Promise<void>;
}

class ProxyRefusal extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

/** Reads ~/.config/malibu/api_key (or $XDG_CONFIG_HOME/malibu/api_key). */
export function readMalibuApiKeyFile(
  env: Record<string, string | undefined> = process.env,
  warn?: (line: string) => void,
): string | undefined {
  const base = env.XDG_CONFIG_HOME && env.XDG_CONFIG_HOME !== "" ? env.XDG_CONFIG_HOME : join(homedir(), ".config");
  const path = join(base, "malibu", "api_key");
  let raw: string;
  try {
    const st = statSync(path);
    if (!st.isFile()) return undefined;
    if (process.platform !== "win32" && (st.mode & 0o077) !== 0 && warn) {
      warn(`warning: ${path} is readable by other users; run: chmod 600 ${path}`);
    }
    raw = readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
  const key = raw.trim();
  return key === "" ? undefined : key;
}

function normalizeBindHost(host: string): string {
  const h = host.trim().toLowerCase();
  if (h === "localhost" || h === "127.0.0.1") return "127.0.0.1";
  if (h === "::1" || h === "[::1]") return "::1";
  throw new ProxyRefusal(
    0,
    "non_loopback_bind",
    `refusing to listen on ${host}: the proxy only binds to 127.0.0.1 or ::1`,
  );
}

function policyIdentity(policy: AttestationPolicy): "app" | "hardware" | "custom" {
  if (policy.requireAppIdentity === true) return "app";
  const pinned = Object.entries(policy).some(([, v]) => v !== undefined && v !== false);
  return pinned ? "custom" : "hardware";
}

function anthropicErrorType(status: number): string {
  if (status === 401) return "authentication_error";
  if (status === 403) return "permission_error";
  if (status === 404) return "not_found_error";
  if (status === 413) return "request_too_large";
  if (status >= 500) return "api_error";
  return "invalid_request_error";
}

function errorBody(shape: Shape, status: number, code: string, message: string): string {
  if (shape === "anthropic") {
    return JSON.stringify({ type: "error", error: { type: anthropicErrorType(status), message: `${message} (${code})` } });
  }
  return JSON.stringify({
    error: { message, type: status >= 500 ? "api_error" : "invalid_request_error", code },
  });
}

function sendJSON(res: ServerResponse, status: number, body: string, extra: Record<string, string> = {}): void {
  res.writeHead(status, {
    "content-type": "application/json",
    "content-length": String(Buffer.byteLength(body)),
    "cache-control": "no-store",
    [PROXY_STATUS_HEADER.toLowerCase()]: LOCAL_STATUS,
    ...extra,
  });
  res.end(body);
}

function sendError(res: ServerResponse, shape: Shape, status: number, code: string, message: string): void {
  if (res.headersSent) {
    res.destroy();
    return;
  }
  // A refused body may still be arriving; do not reuse the connection.
  sendJSON(res, status, errorBody(shape, status, code, message), status === 413 ? { connection: "close" } : {});
}

/** Host must name this proxy (defeats DNS rebinding). */
function hostAllowed(hostHeader: string | undefined, port: number): boolean {
  if (!hostHeader) return false;
  let url: URL;
  try {
    url = new URL(`http://${hostHeader}`);
  } catch {
    return false;
  }
  if (url.username !== "" || url.password !== "" || url.pathname !== "/") return false;
  const p = url.port === "" ? 80 : Number(url.port);
  return p === port && isLoopbackHostname(url.hostname);
}

async function readBody(req: IncomingMessage, maxBytes: number): Promise<Buffer> {
  const declared = req.headers["content-length"];
  if (declared !== undefined && Number(declared) > maxBytes) {
    throw new ProxyRefusal(413, "request_too_large", `request body exceeds ${maxBytes} bytes`);
  }
  const chunks: Buffer[] = [];
  let total = 0;
  for await (const chunk of req) {
    const buf = chunk as Buffer;
    total += buf.length;
    if (total > maxBytes) {
      throw new ProxyRefusal(413, "request_too_large", `request body exceeds ${maxBytes} bytes`);
    }
    chunks.push(buf);
  }
  return Buffer.concat(chunks, total);
}

function parseJSONObject(body: Buffer): Record<string, unknown> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body.toString("utf8"));
  } catch {
    throw new ProxyRefusal(400, "invalid_json", "request body must be a JSON object");
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new ProxyRefusal(400, "invalid_json", "request body must be a JSON object");
  }
  return parsed as Record<string, unknown>;
}

function checkModel(model: unknown): string {
  if (typeof model !== "string" || model === "") {
    throw new ProxyRefusal(400, "invalid_model", "request body must name a model");
  }
  if (!MODEL_ID_RE.test(model)) {
    throw new ProxyRefusal(400, "invalid_model", "unsupported model id");
  }
  return model;
}

function maxTokensOf(body: Record<string, unknown>): number | undefined {
  for (const k of ["max_tokens", "max_completion_tokens", "max_output_tokens"]) {
    const v = body[k];
    if (typeof v === "number" && Number.isSafeInteger(v) && v > 0) return v;
  }
  return undefined;
}

function describeVerificationError(model: string, err: unknown): ProxyRefusal {
  if (err instanceof ProxyRefusal) return err;
  const message = err instanceof Error ? err.message : String(err);
  if (/(attestation endpoint|key discovery) returned HTTP 404/.test(message)) {
    return new ProxyRefusal(
      400,
      "model_not_attested",
      `model ${model} is not served from an attested TEE route (or does not exist); the proxy only sends to models whose TDX attestation it can verify, and nothing was sent`,
    );
  }
  return new ProxyRefusal(
    502,
    "attestation_failed",
    `could not verify the TEE route for model ${model}; nothing was sent: ${message}`,
  );
}

function credentialFor(req: IncomingMessage, apiKey: string | undefined): string {
  if (apiKey) return apiKey;
  const auth = req.headers.authorization;
  const bearer = typeof auth === "string" && /^Bearer\s+/i.test(auth) ? auth.replace(/^Bearer\s+/i, "").trim() : "";
  const xKey = typeof req.headers["x-api-key"] === "string" ? req.headers["x-api-key"].trim() : "";
  for (const candidate of [bearer, xKey]) {
    if (MALIBU_KEY_RE.test(candidate)) return candidate;
  }
  throw new ProxyRefusal(
    401,
    "missing_malibu_key",
    "no Malibu API key: set MALIBU_API_KEY or ~/.config/malibu/api_key for the proxy, or send a Malibu key (mp_...); other credentials are never forwarded",
  );
}

function relayedHeaders(upstream: Response): Record<string, string> {
  const out: Record<string, string> = {};
  upstream.headers.forEach((value, name) => {
    const lower = name.toLowerCase();
    if (lower === PROXY_STATUS_HEADER.toLowerCase()) return;
    if (RELAYED_RESPONSE_HEADERS.has(lower) || RELAYED_RESPONSE_PREFIXES.some((pre) => lower.startsWith(pre))) {
      out[lower] = value;
    }
  });
  return out;
}

interface Entry {
  km: MalibuKeyManager;
  fetch: typeof globalThis.fetch;
}

/**
 * Starts the loopback proxy. Resolves once it is listening. Every model's
 * key is used only after its TEE route's attestation verifies under
 * `attestationPolicy`.
 */
export async function startMalibuProxy(options: MalibuProxyOptions = {}): Promise<MalibuProxy> {
  const policy = options.attestationPolicy ?? MALIBU_TEE_APP_IDENTITY;
  const baseURL = options.baseURL ?? DEFAULT_MALIBU_ORIGIN;
  return startProxyWithKeyManagers(
    { ...options, attestationPolicy: policy, baseURL },
    (model) =>
      new MalibuKeyManager({
        baseURL,
        verifyAttestation: true,
        attestationPolicy: policy,
        discoveryTimeoutMs: options.discoveryTimeoutMs,
        keysQuery: model === undefined ? undefined : `model=${encodeURIComponent(model)}`,
        fetch: options.fetch ?? globalThis.fetch.bind(globalThis),
        now: options.now,
      }),
  );
}

/**
 * @internal Test seam: the same proxy with injected key managers. Not
 * exported from the package entry point; startMalibuProxy is the only public
 * way to start it, and it always verifies attestation.
 */
export async function startProxyWithKeyManagers(
  options: MalibuProxyOptions,
  newKeyManager: (model: string | undefined) => MalibuKeyManager,
): Promise<MalibuProxy> {
  const host = normalizeBindHost(options.host ?? "127.0.0.1");
  const requestedPort = options.port ?? DEFAULT_PROXY_PORT;
  if (!Number.isInteger(requestedPort) || requestedPort < 0 || requestedPort > 65535) {
    throw new Error(`invalid port: ${String(options.port)}`);
  }
  const baseURL = options.baseURL ?? DEFAULT_MALIBU_ORIGIN;
  const policy = options.attestationPolicy ?? MALIBU_TEE_APP_IDENTITY;
  const identity = policyIdentity(policy);
  const sealedStatus = `v=1; ehbp=rfc9458; attestation=client-verified; identity=${identity}`;
  const maxBodyBytes = options.maxBodyBytes ?? DEFAULT_PROXY_MAX_BODY_BYTES;
  const log = options.log;
  const now = options.now ?? (() => Date.now());
  const fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);

  // One key manager (and so one verified attestation) per model: the
  // gateway selects both the key and the quote by ?model=. A manager joins
  // the cache only once its route verified; models without an attested
  // route are remembered briefly so repeated requests stay local.
  const verified = new Map<string, Entry>();
  const pending = new Map<string, Promise<Entry>>();
  const notAttested = new Map<string, number>();

  const entryFor = async (model: string): Promise<Entry> => {
    const hit = verified.get(model);
    if (hit) {
      verified.delete(model);
      verified.set(model, hit);
      try {
        await hit.km.getKey();
      } catch (err) {
        verified.delete(model);
        throw describeVerificationError(model, err);
      }
      return hit;
    }
    const until = notAttested.get(model);
    if (until !== undefined) {
      if (until > now()) throw describeVerificationError(model, new Error("key discovery returned HTTP 404"));
      notAttested.delete(model);
    }
    let p = pending.get(model);
    if (!p) {
      p = (async () => {
        const km = newKeyManager(model);
        try {
          await km.getKey();
        } catch (err) {
          const refusal = describeVerificationError(model, err);
          if (refusal.code === "model_not_attested") {
            notAttested.set(model, now() + NOT_ATTESTED_TTL_MS);
            while (notAttested.size > MAX_NOT_ATTESTED) notAttested.delete(notAttested.keys().next().value as string);
          }
          throw refusal;
        }
        const entry = { km, fetch: createMalibuFetch({ baseURL, keyManager: km, fetch: fetchImpl }) };
        verified.set(model, entry);
        while (verified.size > MAX_MODEL_MANAGERS) verified.delete(verified.keys().next().value as string);
        return entry;
      })().finally(() => pending.delete(model));
      pending.set(model, p);
    }
    return p;
  };

  // The default route (no ?model=), used for GET /v1/models and startup.
  const defaultManager = newKeyManager(undefined);
  const verifyModel = async (model?: string): Promise<CachedKeyState> =>
    model === undefined ? defaultManager.getKey() : (await entryFor(model)).km.getKey();

  const origin = new URL(baseURL).origin;
  let boundPort = requestedPort;

  const handle = async (req: IncomingMessage, res: ServerResponse): Promise<void> => {
    const started = now();
    const method = (req.method ?? "GET").toUpperCase();
    const path = (req.url ?? "/").split("?")[0] ?? "/";
    const known = ROUTES.has(path) || path === "/healthz" || path === "/v1/models";
    // The log names only routes the proxy knows; a client-chosen path could carry anything.
    const logPath = known ? path : "(other)";
    const shape: Shape = ROUTES.get(path) ?? (path.startsWith("/v1/messages") ? "anthropic" : "openai");
    let model = "-";
    let logged = false;
    const finish = (status: number) => {
      if (logged) return;
      logged = true;
      log?.(`${method} ${logPath} model=${model} status=${status} ${now() - started}ms`);
    };

    // Browsers send Origin on cross-site requests; local agents do not. A
    // web page must never be able to spend the key through this proxy.
    if (req.headers.origin !== undefined || req.headers["sec-fetch-site"] !== undefined) {
      sendError(res, shape, 403, "browser_request_refused", "requests from web pages are refused");
      finish(403);
      return;
    }
    if (!hostAllowed(req.headers.host, boundPort)) {
      sendError(res, shape, 403, "invalid_host", "Host header must name this loopback proxy");
      finish(403);
      return;
    }

    const controller = new AbortController();
    res.on("close", () => {
      if (!res.writableFinished) {
        controller.abort();
        finish(499);
      }
    });

    try {
      if (method === "GET" && path === "/healthz") {
        sendJSON(res, 200, JSON.stringify({ ok: true, upstream: origin, identity }));
        finish(200);
        return;
      }

      if (method === "GET" && path === "/v1/models") {
        // No prompt crosses here, but still refuse unless the default route verifies.
        try {
          await verifyModel();
        } catch (err) {
          throw describeVerificationError("(default)", err);
        }
        const headers: Record<string, string> = { accept: "application/json" };
        if (options.apiKey) headers.authorization = `Bearer ${options.apiKey}`;
        const upstream = await fetchImpl(`${origin}/v1/models`, {
          method: "GET",
          headers,
          redirect: "manual",
          signal: controller.signal,
        });
        if (upstream.status >= 300 && upstream.status < 400) {
          throw new ProxyRefusal(502, "unexpected_redirect", "Malibu answered /v1/models with a redirect; not followed");
        }
        const body = await readCapped(upstream, MAX_MODELS_BODY);
        res.writeHead(upstream.status, {
          ...relayedHeaders(upstream),
          "content-length": String(body.length),
          "cache-control": "no-store",
          [PROXY_STATUS_HEADER.toLowerCase()]: "v=1; ehbp=none; attestation=none",
        });
        res.end(body);
        finish(upstream.status);
        return;
      }

      const route = ROUTES.get(path);
      if (method !== "POST" || route === undefined) {
        throw new ProxyRefusal(
          404,
          "not_supported_by_proxy",
          "not forwarded: the proxy serves POST /v1/chat/completions, /v1/messages and /v1/messages/count_tokens",
        );
      }

      const raw = await readBody(req, maxBodyBytes);
      const body = parseJSONObject(raw);

      if (path === "/v1/messages/count_tokens") {
        // Answered here: the prompt never leaves this machine for a count.
        model = checkModel(body.model);
        sendJSON(res, 200, JSON.stringify({ input_tokens: estimateInputTokens(body) }));
        finish(200);
        return;
      }

      let sealedBody: Record<string, unknown> = body;
      let converted: ConvertedRequest | undefined;
      if (route === "anthropic") {
        converted = anthropicToChat(body);
        sealedBody = converted.chat;
      }
      model = checkModel(sealedBody.model);
      const stream = sealedBody.stream === true;
      const credential = credentialFor(req, options.apiKey);
      const entry = await entryFor(model);

      const headers = new Headers();
      for (const [name, value] of Object.entries(req.headers)) {
        if (value === undefined || !FORWARDED_REQUEST_HEADERS.has(name)) continue;
        headers.set(name, Array.isArray(value) ? value.join(", ") : value);
      }
      if (route === "anthropic") headers.set("accept", stream ? "text/event-stream" : "application/json");
      headers.set("content-type", "application/json");
      headers.set("authorization", `Bearer ${credential}`);
      headers.set("x-malibu-model", model);
      if (stream) headers.set("x-malibu-stream", "true");
      const maxTokens = maxTokensOf(sealedBody);
      if (maxTokens !== undefined) headers.set("x-malibu-max-tokens", String(maxTokens));

      const payload = converted ? Buffer.from(JSON.stringify(sealedBody), "utf8") : raw;
      const upstream = await entry.fetch(`${origin}/v1/chat/completions`, {
        method: "POST",
        headers,
        body: toArrayBuffer(payload),
        signal: controller.signal,
      });
      const sealed = upstream.headers.has(RESPONSE_NONCE_HEADER);
      const status = `${sealedStatus}; response=${sealed ? "sealed" : "plaintext-error"}${converted ? "; converted=anthropic-messages" : ""}`;

      if (converted) {
        await relayAnthropic(upstream, res, status, converted);
      } else if (stream && upstream.ok) {
        await relayStream(upstream, res, status);
      } else {
        // Buffer the whole reply first: a reply that fails to authenticate
        // becomes a clean 502, never a 200 cut short.
        const buf = await readCapped(upstream, upstream.headers.has(RESPONSE_NONCE_HEADER) ? MAX_SEALED_REPLY : MAX_PLAINTEXT_BODY);
        res.writeHead(upstream.status, {
          ...relayedHeaders(upstream),
          "content-length": String(buf.length),
          "cache-control": "no-store",
          [PROXY_STATUS_HEADER.toLowerCase()]: status,
        });
        res.end(buf);
      }
      finish(upstream.status);
    } catch (err) {
      if (controller.signal.aborted) {
        res.destroy();
        finish(499);
        return;
      }
      if (err instanceof ProxyRefusal || err instanceof BridgeError) {
        sendError(res, shape, err.status, err.code, err.message);
        finish(err.status);
        return;
      }
      if (err instanceof MalibuEHBPError) {
        sendError(res, shape, 502, `ehbp_${err.code}`, `EHBP error: ${err.message}`);
        finish(502);
        return;
      }
      sendError(res, shape, 502, "upstream_unavailable", "could not reach Malibu");
      finish(502);
    }
  };

  const server: Server = createServer((req, res) => {
    handle(req, res).catch(() => {
      res.destroy();
    });
  });
  // A client that stops sending halfway through its body is dropped.
  server.headersTimeout = 30_000;
  server.requestTimeout = REQUEST_TIMEOUT_MS;
  server.maxConnections = MAX_CONNECTIONS;

  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(requestedPort, host, () => {
      server.off("error", reject);
      resolve();
    });
  });
  boundPort = (server.address() as AddressInfo).port;
  const urlHost = host === "::1" ? "[::1]" : host;

  return {
    url: `http://${urlHost}:${boundPort}`,
    port: boundPort,
    host,
    verifyModel,
    close: () =>
      new Promise<void>((resolve) => {
        server.close(() => resolve());
        server.closeAllConnections();
        // Connections still mid-request are not idle; drop them too.
        setImmediate(() => server.closeAllConnections());
      }),
  };
}

/** Reads a response body, refusing one larger than `max` bytes. */
async function readCapped(upstream: Response, max: number): Promise<Buffer> {
  if (!upstream.body) return Buffer.alloc(0);
  const reader = upstream.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > max) {
        await reader.cancel().catch(() => undefined);
        throw new ProxyRefusal(502, "upstream_reply_too_large", `Malibu's reply exceeded ${max} bytes`);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  return Buffer.concat(chunks, total);
}

async function writeWithBackpressure(res: ServerResponse, chunk: Uint8Array | string): Promise<boolean> {
  if (res.destroyed) return false;
  if (res.write(chunk)) return true;
  if (res.destroyed) return false;
  await new Promise<void>((resolve) => {
    const done = () => {
      res.off("drain", done);
      res.off("close", done);
      resolve();
    };
    res.once("drain", done);
    res.once("close", done);
  });
  return !res.destroyed;
}

/** Streams an authenticated OpenAI SSE reply as it decrypts. */
async function relayStream(upstream: Response, res: ServerResponse, status: string): Promise<void> {
  res.writeHead(upstream.status, {
    ...relayedHeaders(upstream),
    "cache-control": "no-store",
    [PROXY_STATUS_HEADER.toLowerCase()]: status,
  });
  res.flushHeaders();
  if (!upstream.body) {
    res.end();
    return;
  }
  const reader = upstream.body.getReader();
  const onClose = () => void reader.cancel().catch(() => undefined);
  res.once("close", onClose);
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      if (value && value.byteLength > 0 && !(await writeWithBackpressure(res, value))) {
        await reader.cancel().catch(() => undefined);
        return;
      }
    }
    res.end();
  } catch (err) {
    // A frame that fails to authenticate mid-stream must not look like a
    // clean end: drop the connection so the client sees a truncated reply.
    res.destroy(err instanceof Error ? err : undefined);
    throw err;
  } finally {
    res.off("close", onClose);
    reader.releaseLock();
  }
}

/** Converts an authenticated chat completions reply back to Anthropic Messages. */
async function relayAnthropic(
  upstream: Response,
  res: ServerResponse,
  status: string,
  converted: ConvertedRequest,
): Promise<void> {
  const base = {
    ...relayedHeaders(upstream),
    "cache-control": "no-store",
    [PROXY_STATUS_HEADER.toLowerCase()]: status,
  };
  if (!upstream.ok) {
    const text = (await readCapped(upstream, upstream.headers.has(RESPONSE_NONCE_HEADER) ? MAX_SEALED_REPLY : MAX_PLAINTEXT_BODY)).toString("utf8");
    const body = chatErrorToAnthropic(upstream.status, text);
    res.writeHead(upstream.status, {
      ...base,
      "content-type": "application/json",
      "content-length": String(Buffer.byteLength(body)),
    });
    res.end(body);
    return;
  }
  if (!converted.stream) {
    const text = (await readCapped(upstream, upstream.headers.has(RESPONSE_NONCE_HEADER) ? MAX_SEALED_REPLY : MAX_PLAINTEXT_BODY)).toString("utf8");
    let parsed: unknown;
    try {
      parsed = JSON.parse(text);
    } catch {
      throw new BridgeError(502, "invalid_upstream_response", "upstream reply is not JSON");
    }
    const body = JSON.stringify(chatToAnthropic(parsed, converted));
    res.writeHead(200, { ...base, "content-type": "application/json", "content-length": String(Buffer.byteLength(body)) });
    res.end(body);
    return;
  }
  const translator = new ChatStreamToAnthropic(converted);
  res.writeHead(200, { ...base, "content-type": "text/event-stream; charset=utf-8" });
  res.flushHeaders();
  if (!upstream.body) {
    res.destroy();
    throw new BridgeError(502, "upstream_stream_truncated", "upstream stream had no body");
  }
  const reader = upstream.body.getReader();
  const onClose = () => void reader.cancel().catch(() => undefined);
  res.once("close", onClose);
  const decoder = new TextDecoder();
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      const out = translator.push(decoder.decode(value, { stream: true }));
      if (out !== "" && !(await writeWithBackpressure(res, out))) {
        await reader.cancel().catch(() => undefined);
        return;
      }
    }
    const tail = translator.push(decoder.decode()) + translator.end();
    if (tail !== "") await writeWithBackpressure(res, tail);
    res.end();
  } catch (err) {
    // Unauthenticated, truncated or unconvertible stream: drop the
    // connection, never a clean message_stop.
    await reader.cancel().catch(() => undefined);
    res.destroy(err instanceof Error ? err : undefined);
    throw err;
  } finally {
    res.off("close", onClose);
    reader.releaseLock();
  }
}
