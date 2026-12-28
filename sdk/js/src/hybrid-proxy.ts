import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import {
  classifyHybridTurn,
  computeHybridUsageCosts,
  DEFAULT_HYBRID_CACHE_TTL_MS,
  DEFAULT_HYBRID_MALIBU_MODEL,
  DEFAULT_HYBRID_PROXY_PORT,
  type HybridLane,
  type HybridPolicy,
  type HybridProvider,
  type HybridReason,
  HybridStickinessStore,
  type HybridUsageRecord,
  HybridUsageStore,
  type HybridWireFormat,
  summarizeHybridUsage,
} from "./hybrid-router.js";
import { DEFAULT_MALIBU_ORIGIN, isLoopbackHostname, parseAndValidateOrigin } from "./key-manager.js";

export const DEFAULT_ANTHROPIC_ORIGIN = "https://api.anthropic.com";
export const DEFAULT_OPENAI_ORIGIN = "https://api.openai.com";
export const DEFAULT_HYBRID_MAX_BODY_BYTES = 32 * 1024 * 1024;
export const HYBRID_LANE_HEADER = "X-Malibu-Hybrid-Lane";
export const HYBRID_MODEL_HEADER = "X-Malibu-Hybrid-Model";
export const HYBRID_REASON_HEADER = "X-Malibu-Hybrid-Reason";

const MAX_CONNECTIONS = 64;
const HEADERS_TIMEOUT_MS = 30_000;
const REQUEST_TIMEOUT_MS = 120_000;
const MAX_JSON_RESPONSE_BYTES = 64 * 1024 * 1024;
const MAX_MODELS_BODY_BYTES = 4 * 1024 * 1024;
const MAX_SSE_LINE_BYTES = 256 * 1024;
const MAX_MEMORY_RECORDS = 5000;

const nonEmpty = (v: string | undefined): string | undefined => (typeof v === "string" && v.trim() !== "" ? v.trim() : undefined);
const ROUTES: ReadonlyMap<string, HybridWireFormat> = new Map([["/v1/messages", "anthropic"], ["/v1/messages/count_tokens", "anthropic"], ["/v1/responses", "openai-responses"], ["/v1/chat/completions", "openai-chat"]]);
const SAFE_REQUEST_HEADERS = new Set(["accept", "idempotency-key", "x-request-id"]);
const SAFE_RESPONSE_HEADERS = new Set(["content-type", "retry-after", "x-request-id", "openai-processing-ms", "openai-version", "x-malibu-tee"]);
const SAFE_RESPONSE_PREFIXES = ["x-ratelimit-", "anthropic-ratelimit-"];

export type HybridByokProviderMode = HybridProvider | "auto";

export interface HybridProxyOptions { host?: string; port?: number; malibuBaseURL?: string; malibuApiKey?: string; byokProvider?: HybridByokProviderMode; anthropicBaseURL?: string; anthropicApiKey?: string; openaiBaseURL?: string; openaiApiKey?: string; malibuModel?: string; policy?: HybridPolicy; cacheTtlMs?: number; fallbackToMalibu?: boolean; maxBodyBytes?: number; maxConnections?: number; headersTimeoutMs?: number; requestTimeoutMs?: number; usageStore?: HybridUsageStore | null; stickiness?: HybridStickinessStore; log?: (line: string) => void; fetch?: typeof globalThis.fetch; now?: () => number; }

export interface HybridProxy { readonly url: string; readonly port: number; readonly host: string; close(): Promise<void>; }
class HybridRefusal extends Error { constructor(readonly status: number, readonly code: string, message: string) { super(message); } }
interface ExtractedUsage { inputTokens: number; cachedInputTokens: number; outputTokens: number; }

function normalizeBindHost(host: string): string {
  const h = host.trim().toLowerCase();
  if (h === "localhost" || h === "127.0.0.1") return "127.0.0.1";
  if (h === "::1" || h === "[::1]") return "::1";
  throw new HybridRefusal(0, "non_loopback_bind", `refusing to listen on ${host}: hybrid proxy only binds to 127.0.0.1 or ::1`);
}

function hostAllowed(hostHeader: string | undefined, port: number): boolean {
  if (!hostHeader) return false;
  let url: URL;
  try { url = new URL(`http://${hostHeader}`); } catch { return false; }
  if (url.username !== "" || url.password !== "" || url.pathname !== "/") return false;
  const p = url.port === "" ? 80 : Number(url.port);
  return p === port && isLoopbackHostname(url.hostname);
}

function errorBody(wire: HybridWireFormat, status: number, code: string, message: string): string {
  if (wire === "anthropic") {
    const type = status === 401 ? "authentication_error" : status === 403 ? "permission_error" : status === 404 ? "not_found_error" : status === 413 ? "request_too_large" : status >= 500 ? "api_error" : "invalid_request_error";
    return JSON.stringify({ type: "error", error: { type, message: `${message} (${code})` } });
  }
  return JSON.stringify({ error: { message, type: status >= 500 ? "api_error" : "invalid_request_error", code } });
}

function sendJSON(res: ServerResponse, status: number, body: string, extra: Record<string, string> = {}): void {
  res.writeHead(status, { "content-type": "application/json", "content-length": String(Buffer.byteLength(body)), "cache-control": "no-store", ...extra });
  res.end(body);
}

function sendError(res: ServerResponse, wire: HybridWireFormat, status: number, code: string, message: string): void {
  if (res.headersSent) { res.destroy(); return; }
  sendJSON(res, status, errorBody(wire, status, code, message), status === 413 ? { connection: "close" } : {});
}

async function readBody(req: IncomingMessage, maxBytes: number): Promise<Buffer> {
  const declared = req.headers["content-length"];
  if (declared !== undefined && Number(declared) > maxBytes) throw new HybridRefusal(413, "request_too_large", `request body exceeds ${maxBytes} bytes`);
  const chunks: Buffer[] = [];
  let total = 0;
  for await (const chunk of req) {
    const buf = chunk as Buffer;
    total += buf.length;
    if (total > maxBytes) throw new HybridRefusal(413, "request_too_large", `request body exceeds ${maxBytes} bytes`);
    chunks.push(buf);
  }
  return Buffer.concat(chunks, total);
}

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
        throw new HybridRefusal(502, "upstream_reply_too_large", `upstream reply exceeded ${max} bytes`);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  return Buffer.concat(chunks, total);
}

function parseJSONObject(body: Buffer): Record<string, unknown> {
  let parsed: unknown;
  try { parsed = JSON.parse(body.toString("utf8")); } catch { throw new HybridRefusal(400, "invalid_json", "request body must be a JSON object"); }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) throw new HybridRefusal(400, "invalid_json", "request body must be a JSON object");
  return parsed as Record<string, unknown>;
}

function relayedHeaders(upstream: Response): Record<string, string> {
  const out: Record<string, string> = {};
  const blocked = new Set([HYBRID_LANE_HEADER.toLowerCase(), HYBRID_MODEL_HEADER.toLowerCase(), HYBRID_REASON_HEADER.toLowerCase()]);
  upstream.headers.forEach((value, name) => {
    const lower = name.toLowerCase();
    if (!blocked.has(lower) && (SAFE_RESPONSE_HEADERS.has(lower) || SAFE_RESPONSE_PREFIXES.some((pre) => lower.startsWith(pre)))) {
      out[lower] = value;
    }
  });
  return out;
}

const num = (v: unknown): number => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? v : 0);

function applyUsageObject(target: ExtractedUsage, usage: Record<string, unknown>, wire: HybridWireFormat): void {
  if (wire === "anthropic") {
    const totalIn = num(usage.input_tokens) + num(usage.cache_read_input_tokens) + num(usage.cache_creation_input_tokens);
    if (totalIn > 0) { target.inputTokens = totalIn; target.cachedInputTokens = num(usage.cache_read_input_tokens); }
    const out = num(usage.output_tokens);
    if (out > 0) target.outputTokens = Math.max(target.outputTokens, out);
    return;
  }
  const inputKey = wire === "openai-responses" ? "input_tokens" : "prompt_tokens";
  const detailsKey = wire === "openai-responses" ? "input_tokens_details" : "prompt_tokens_details";
  const outputKey = wire === "openai-responses" ? "output_tokens" : "completion_tokens";
  const inp = num(usage[inputKey]);
  if (inp > 0) target.inputTokens = inp;
  const details = usage[detailsKey];
  if (details && typeof details === "object") {
    const cached = num((details as Record<string, unknown>).cached_tokens);
    if (cached > 0) target.cachedInputTokens = cached;
  }
  const out = num(usage[outputKey]);
  if (out > 0) target.outputTokens = Math.max(target.outputTokens, out);
}

function extractUsageFromJSON(parsed: unknown, wire: HybridWireFormat): ExtractedUsage {
  const out: ExtractedUsage = { inputTokens: 0, cachedInputTokens: 0, outputTokens: 0 };
  if (parsed && typeof parsed === "object" && (parsed as Record<string, unknown>).usage && typeof (parsed as Record<string, unknown>).usage === "object") {
    applyUsageObject(out, (parsed as Record<string, unknown>).usage as Record<string, unknown>, wire);
  }
  return out;
}

class SSEUsageExtractor {
  readonly usage: ExtractedUsage = { inputTokens: 0, cachedInputTokens: 0, outputTokens: 0 };
  private lineBuffer = "";
  private droppingLine = false;
  constructor(private readonly wire: HybridWireFormat) {}

  push(chunk: string): void {
    let start = 0;
    for (let i = 0; i < chunk.length; i++) {
      if (chunk.charCodeAt(i) === 10) {
        const piece = chunk.slice(start, i);
        if (!this.droppingLine && this.lineBuffer.length + piece.length <= MAX_SSE_LINE_BYTES) this.processLine(this.lineBuffer + piece);
        this.lineBuffer = "";
        this.droppingLine = false;
        start = i + 1;
      }
    }
    if (start < chunk.length && !this.droppingLine) {
      const rest = chunk.slice(start);
      if (this.lineBuffer.length + rest.length > MAX_SSE_LINE_BYTES) { this.lineBuffer = ""; this.droppingLine = true; }
      else this.lineBuffer += rest;
    }
  }

  finish(): void {
    if (!this.droppingLine && this.lineBuffer !== "") this.processLine(this.lineBuffer);
    this.lineBuffer = "";
    this.droppingLine = false;
  }

  private processLine(rawLine: string): void {
    const line = rawLine.endsWith("\r") ? rawLine.slice(0, -1) : rawLine;
    if (!line.startsWith("data:")) return;
    const payload = line.slice(5).trim();
    if (payload === "" || payload === "[DONE]" || !payload.includes("usage")) return;
    let parsed: unknown;
    try { parsed = JSON.parse(payload); } catch { return; }
    if (!parsed || typeof parsed !== "object") return;
    const rec = parsed as Record<string, unknown>;
    for (const candidate of [rec.usage, (rec.message as Record<string, unknown> | undefined)?.usage, (rec.response as Record<string, unknown> | undefined)?.usage]) {
      if (candidate && typeof candidate === "object") applyUsageObject(this.usage, candidate as Record<string, unknown>, this.wire);
    }
  }
}

async function writeWithBackpressure(res: ServerResponse, chunk: Uint8Array | string, signal: AbortSignal): Promise<boolean> {
  if (res.destroyed || signal.aborted) return false;
  if (res.write(chunk)) return true;
  if (res.destroyed || signal.aborted) return false;
  await new Promise<void>((resolve) => {
    const done = () => {
      res.off("drain", done);
      res.off("close", done);
      signal.removeEventListener("abort", done);
      resolve();
    };
    res.once("drain", done);
    res.once("close", done);
    signal.addEventListener("abort", done, { once: true });
  });
  return !res.destroyed && !signal.aborted;
}

export async function startHybridProxy(options: HybridProxyOptions = {}): Promise<HybridProxy> {
  const host = normalizeBindHost(options.host ?? "127.0.0.1");
  const requestedPort = options.port ?? DEFAULT_HYBRID_PROXY_PORT;
  if (!Number.isInteger(requestedPort) || requestedPort < 0 || requestedPort > 65535) throw new Error(`invalid port: ${String(options.port)}`);
  const malibuOrigin = parseAndValidateOrigin(options.malibuBaseURL ?? DEFAULT_MALIBU_ORIGIN).origin;
  const anthropicOrigin = parseAndValidateOrigin(options.anthropicBaseURL ?? DEFAULT_ANTHROPIC_ORIGIN).origin;
  const openaiOrigin = parseAndValidateOrigin(options.openaiBaseURL ?? DEFAULT_OPENAI_ORIGIN).origin;
  const malibuApiKey = nonEmpty(options.malibuApiKey);
  const anthropicApiKey = nonEmpty(options.anthropicApiKey);
  const openaiApiKey = nonEmpty(options.openaiApiKey);
  const byokProviderMode: HybridByokProviderMode = options.byokProvider ?? "auto";
  const malibuModel = nonEmpty(options.malibuModel) ?? DEFAULT_HYBRID_MALIBU_MODEL;
  const policy: HybridPolicy = options.policy ?? "balanced";
  const cacheTtlMs = options.cacheTtlMs ?? DEFAULT_HYBRID_CACHE_TTL_MS;
  const fallbackToMalibu = options.fallbackToMalibu === true;
  const maxBodyBytes = options.maxBodyBytes ?? DEFAULT_HYBRID_MAX_BODY_BYTES;
  const stickiness = options.stickiness ?? new HybridStickinessStore();
  const usageStore = options.usageStore === undefined ? new HybridUsageStore() : options.usageStore;
  const memoryRecords: HybridUsageRecord[] = [];
  const log = options.log;
  const now = options.now ?? (() => Date.now());
  const fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);

  const recordUsage = (e: { lane: HybridLane; provider: HybridProvider; wire: HybridWireFormat; model: string; baselineModel: string; reason: HybridReason; usage: ExtractedUsage }): void => {
    const ts = new Date(now()).toISOString();
    const rec: HybridUsageRecord = usageStore
      ? usageStore.append({ ts, lane: e.lane, provider: e.provider, wire: e.wire, model: e.model, baselineModel: e.baselineModel, reason: e.reason, ...e.usage })
      : (() => {
          const inputTokens = Math.max(0, Math.round(e.usage.inputTokens));
          const cachedInputTokens = Math.max(0, Math.min(inputTokens, Math.round(e.usage.cachedInputTokens)));
          const outputTokens = Math.max(0, Math.round(e.usage.outputTokens));
          return { ts, lane: e.lane, provider: e.provider, wire: e.wire, model: e.model, baselineModel: e.baselineModel, reason: e.reason, inputTokens, cachedInputTokens, outputTokens, ...computeHybridUsageCosts({ lane: e.lane, model: e.model, baselineModel: e.baselineModel, inputTokens, cachedInputTokens, outputTokens }) };
        })();
    if (memoryRecords.length >= MAX_MEMORY_RECORDS) memoryRecords.shift();
    memoryRecords.push(rec);
  };

  let boundPort = requestedPort;

  const handle = async (req: IncomingMessage, res: ServerResponse): Promise<void> => {
    const started = now();
    const method = (req.method ?? "GET").toUpperCase();
    const path = (req.url ?? "/").split("?")[0] ?? "/";
    const logPath = ROUTES.has(path) || path === "/healthz" || path === "/v1/models" || path === "/_malibu/hybrid/stats" ? path : "(other)";
    const wire: HybridWireFormat = ROUTES.get(path) ?? (path.startsWith("/v1/messages") ? "anthropic" : "openai-chat");
    let logLane = "-", logModel = "-", logReason = "-", logged = false;
    const finish = (status: number) => {
      if (logged) return;
      logged = true;
      log?.(`${method} ${logPath} lane=${logLane} model=${logModel} reason=${logReason} status=${status} ${now() - started}ms`);
    };

    if (req.headers.origin !== undefined || req.headers["sec-fetch-site"] !== undefined) {
      sendError(res, wire, 403, "browser_request_refused", "requests from web pages are refused");
      finish(403);
      return;
    }
    if (!hostAllowed(req.headers.host, boundPort)) {
      sendError(res, wire, 403, "invalid_host", "Host header must name this loopback proxy");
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
        sendJSON(res, 200, JSON.stringify({ ok: true, mode: "hybrid", policy, malibuModel, byokProvider: byokProviderMode, malibuConfigured: Boolean(malibuApiKey), anthropicConfigured: Boolean(anthropicApiKey), openaiConfigured: Boolean(openaiApiKey) }));
        finish(200);
        return;
      }
      if (method === "GET" && path === "/_malibu/hybrid/stats") {
        const summary = summarizeHybridUsage(usageStore ? usageStore.readAll() : memoryRecords);
        sendJSON(res, 200, JSON.stringify({ ...summary, stickinessEntries: stickiness.size }));
        finish(200);
        return;
      }
      if (method === "GET" && path === "/v1/models") {
        const headers: Record<string, string> = { accept: "application/json" };
        if (malibuApiKey) headers.authorization = `Bearer ${malibuApiKey}`;
        const upstream = await fetchImpl(`${malibuOrigin}/v1/models`, { method: "GET", headers, redirect: "manual", signal: controller.signal });
        if (upstream.status >= 300 && upstream.status < 400) {
          await upstream.body?.cancel().catch(() => undefined);
          throw new HybridRefusal(502, "unexpected_redirect", "upstream returned a redirect; not followed");
        }
        const body = await readCapped(upstream, MAX_MODELS_BODY_BYTES);
        res.writeHead(upstream.status, { ...relayedHeaders(upstream), "content-length": String(body.length), "cache-control": "no-store" });
        res.end(body);
        finish(upstream.status);
        return;
      }

      const routeWire = ROUTES.get(path);
      if (method !== "POST" || routeWire === undefined) {
        throw new HybridRefusal(404, "not_supported_by_proxy", "not forwarded: hybrid proxy serves POST /v1/messages, /v1/messages/count_tokens, /v1/responses, and /v1/chat/completions");
      }

      const body = parseJSONObject(await readBody(req, maxBodyBytes));
      const provider: HybridProvider = byokProviderMode === "auto" ? (routeWire === "anthropic" ? "anthropic" : "openai") : byokProviderMode;
      const isCountTokens = path === "/v1/messages/count_tokens";
      const nowMs = now();
      const decision = classifyHybridTurn({ wire: routeWire, provider, body, headers: req.headers, policy, malibuModel, stickiness, persistStickiness: false, cacheTtlMs, nowMs });

      let lane: HybridLane = decision.lane;
      let targetModel = decision.model;
      let reason: HybridReason = decision.reason;
      const existingPin = stickiness.get(decision.conversationKey, nowMs);
      if (isCountTokens && provider === "anthropic" && anthropicApiKey && decision.reason !== "explicit_malibu" && existingPin?.lane !== "malibu") {
        lane = "byok";
        targetModel = typeof body.model === "string" && body.model.trim() !== "" ? body.model.trim().replace(/^byok\//i, "") : decision.baselineClosedModel;
        reason = "explicit_byok";
      }

      const upstreamHeaders: Record<string, string> = { "content-type": "application/json" };
      for (const name of SAFE_REQUEST_HEADERS) {
        const v = req.headers[name];
        if (typeof v === "string" && v !== "") upstreamHeaders[name] = v;
      }
      let upstreamURL: string;

      const pickMalibu = (): void => {
        if (!malibuApiKey) throw new HybridRefusal(401, "missing_malibu_key", "no Malibu API key configured for the hybrid proxy; set MALIBU_API_KEY or run malibu login");
        upstreamURL = `${malibuOrigin}${path}`;
        upstreamHeaders.authorization = `Bearer ${malibuApiKey}`;
        delete upstreamHeaders["x-api-key"];
        delete upstreamHeaders["anthropic-beta"];
      };

      const handleMissingByok = (envVar: string): void => {
        if (reason === "provider_bound_artifacts") {
          throw new HybridRefusal(401, "byok_credential_missing", `${envVar} is required for requests carrying provider-bound artifacts (fallback to Malibu refused)`);
        }
        if (fallbackToMalibu && malibuApiKey) {
          lane = "malibu";
          targetModel = malibuModel;
          reason = "byok_fallback_to_malibu";
          pickMalibu();
          return;
        }
        throw new HybridRefusal(401, "byok_credential_missing", `${envVar} is not configured for BYOK routing`);
      };

      if (lane === "malibu") {
        pickMalibu();
      } else if (provider === "anthropic") {
        if (!anthropicApiKey) handleMissingByok("ANTHROPIC_API_KEY");
        else {
          upstreamURL = `${anthropicOrigin}${path}`;
          upstreamHeaders["x-api-key"] = anthropicApiKey;
          const ver = req.headers["anthropic-version"];
          upstreamHeaders["anthropic-version"] = typeof ver === "string" && ver.trim() !== "" ? ver.trim() : "2023-06-01";
          const beta = req.headers["anthropic-beta"];
          if (typeof beta === "string" && beta.trim() !== "") upstreamHeaders["anthropic-beta"] = beta.trim();
          delete upstreamHeaders.authorization;
        }
      } else {
        if (!openaiApiKey) handleMissingByok("OPENAI_API_KEY");
        else {
          upstreamURL = `${openaiOrigin}${path}`;
          upstreamHeaders.authorization = `Bearer ${openaiApiKey}`;
          delete upstreamHeaders["x-api-key"];
        }
      }

      logLane = lane;
      logModel = targetModel;
      logReason = reason;

      const forwardPayload: Record<string, unknown> = { ...body, model: targetModel };
      if (routeWire === "openai-chat" && body.stream === true && body.stream_options === undefined) {
        forwardPayload.stream_options = { include_usage: true };
      }
      const upstream = await fetchImpl(upstreamURL!, {
        method: "POST",
        headers: upstreamHeaders,
        body: JSON.stringify(forwardPayload),
        redirect: "manual",
        signal: controller.signal,
      });
      if (upstream.status >= 300 && upstream.status < 400) {
        await upstream.body?.cancel().catch(() => undefined);
        throw new HybridRefusal(502, "unexpected_redirect", "upstream answered with a redirect; not followed");
      }

      const routeHeaders: Record<string, string> = {
        ...relayedHeaders(upstream),
        "cache-control": "no-store",
        [HYBRID_LANE_HEADER.toLowerCase()]: lane,
        [HYBRID_MODEL_HEADER.toLowerCase()]: targetModel,
        [HYBRID_REASON_HEADER.toLowerCase()]: reason,
      };
      const contentType = (upstream.headers.get("content-type") ?? "").toLowerCase();

      const savePin = () => {
        if (upstream.ok && !isCountTokens && reason !== "byok_fallback_to_malibu") {
          const ts = now();
          stickiness.set(decision.conversationKey, { lane, model: targetModel, reason, updatedAtMs: ts, expiresAtMs: ts + cacheTtlMs });
        }
      };

      if (contentType.includes("text/event-stream") && upstream.body) {
        res.writeHead(upstream.status, routeHeaders);
        res.flushHeaders();
        const reader = upstream.body.getReader();
        const decoder = new TextDecoder();
        const extractor = new SSEUsageExtractor(routeWire);
        let cancelled = false;
        const cancelOnce = () => { if (!cancelled) { cancelled = true; void reader.cancel().catch(() => undefined); } };
        controller.signal.addEventListener("abort", cancelOnce, { once: true });
        try {
          while (!controller.signal.aborted) {
            const { value, done } = await reader.read();
            if (done) break;
            if (value && value.byteLength > 0) {
              extractor.push(decoder.decode(value, { stream: true }));
              if (!(await writeWithBackpressure(res, value, controller.signal))) { cancelOnce(); break; }
            }
          }
          if (!controller.signal.aborted) {
            extractor.push(decoder.decode());
            extractor.finish();
            res.end();
            savePin();
            if (upstream.ok && !isCountTokens) recordUsage({ lane, provider, wire: routeWire, model: targetModel, baselineModel: decision.baselineClosedModel, reason, usage: extractor.usage });
            finish(upstream.status);
          }
        } catch (err) {
          cancelOnce();
          finish(upstream.status);
          if (!controller.signal.aborted) res.destroy(err instanceof Error ? err : undefined);
          return;
        } finally {
          controller.signal.removeEventListener("abort", cancelOnce);
          reader.releaseLock();
        }
        return;
      }

      const respBody = await readCapped(upstream, MAX_JSON_RESPONSE_BYTES);
      res.writeHead(upstream.status, { ...routeHeaders, "content-length": String(respBody.length) });
      res.end(respBody);
      savePin();
      if (upstream.ok && !isCountTokens && contentType.includes("json")) {
        try { recordUsage({ lane, provider, wire: routeWire, model: targetModel, baselineModel: decision.baselineClosedModel, reason, usage: extractUsageFromJSON(JSON.parse(respBody.toString("utf8")), routeWire) }); } catch {}
      }
      finish(upstream.status);
    } catch (err) {
      if (controller.signal.aborted) { res.destroy(); finish(499); return; }
      if (err instanceof HybridRefusal) { sendError(res, wire, err.status, err.code, err.message); finish(err.status); return; }
      sendError(res, wire, 502, "upstream_unavailable", "could not reach upstream provider");
      finish(502);
    }
  };

  const server: Server = createServer((req, res) => { handle(req, res).catch(() => { res.destroy(); }); });
  server.headersTimeout = options.headersTimeoutMs ?? HEADERS_TIMEOUT_MS;
  server.requestTimeout = options.requestTimeoutMs ?? REQUEST_TIMEOUT_MS;
  server.maxConnections = options.maxConnections ?? MAX_CONNECTIONS;

  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(requestedPort, host, () => { server.off("error", reject); resolve(); });
  });
  boundPort = (server.address() as AddressInfo).port;
  return {
    url: `http://${host === "::1" ? "[::1]" : host}:${boundPort}`,
    port: boundPort,
    host,
    close: () => new Promise<void>((resolve) => {
      server.close(() => resolve());
      server.closeAllConnections();
      setImmediate(() => server.closeAllConnections());
    }),
  };
}
