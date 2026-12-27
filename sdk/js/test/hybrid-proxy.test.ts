import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, describe, it } from "node:test";

import {
  HYBRID_LANE_HEADER,
  HYBRID_MODEL_HEADER,
  HYBRID_REASON_HEADER,
  startHybridProxy,
} from "../src/hybrid-proxy.js";
import { HybridUsageStore } from "../src/hybrid-router.js";

const MALIBU_KEY = "mp_test_malibu_secret_111";
const ANTHROPIC_KEY = "sk-ant-test-byok-secret-222";
const OPENAI_KEY = "sk-openai-test-byok-secret-333";

interface CapturedRequest {
  method: string;
  url: string;
  headers: IncomingMessage["headers"];
  body: Record<string, unknown>;
}

interface MockServer {
  url: string;
  requests: CapturedRequest[];
  close: () => Promise<void>;
}

async function startMockServer(
  handler: (req: CapturedRequest, res: ServerResponse) => void,
): Promise<MockServer> {
  const requests: CapturedRequest[] = [];
  const server: Server = createServer(async (req, res) => {
    const chunks: Buffer[] = [];
    for await (const c of req) chunks.push(c as Buffer);
    let body: Record<string, unknown> = {};
    if (chunks.length > 0) {
      try {
        body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as Record<string, unknown>;
      } catch {
        body = {};
      }
    }
    const captured: CapturedRequest = {
      method: req.method ?? "GET",
      url: req.url ?? "/",
      headers: req.headers,
      body,
    };
    requests.push(captured);
    handler(captured, res);
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  return {
    url: `http://127.0.0.1:${port}`,
    requests,
    close: () =>
      new Promise<void>((resolve) => {
        server.close(() => resolve());
        server.closeAllConnections();
        setImmediate(() => server.closeAllConnections());
      }),
  };
}

const closers: Array<() => Promise<void>> = [];
const tempDirs: string[] = [];

after(async () => {
  for (const fn of closers.splice(0)) {
    await fn();
  }
  for (const dir of tempDirs.splice(0)) {
    rmSync(dir, { recursive: true, force: true });
  }
});

describe("hybrid-proxy integration", () => {
  it("enforces airtight credential isolation across Malibu, Anthropic, and OpenAI", async () => {
    const malibu = await startMockServer((req, res) => {
      if (req.url === "/v1/messages") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ id: "msg_m", type: "message", role: "assistant", content: [{ type: "text", text: "ok" }], usage: { input_tokens: 100, output_tokens: 20 } }));
        return;
      }
      if (req.url === "/v1/responses") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ id: "resp_m", output_text: "ok", usage: { input_tokens: 80, output_tokens: 15 } }));
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ data: [] }));
    });
    const anthropic = await startMockServer((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "msg_a", type: "message", role: "assistant", content: [{ type: "text", text: "ok" }], usage: { input_tokens: 500, cache_read_input_tokens: 100, output_tokens: 40 } }));
    });
    const openai = await startMockServer((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "resp_o", output_text: "ok", usage: { input_tokens: 300, input_tokens_details: { cached_tokens: 50 }, output_tokens: 25 } }));
    });
    closers.push(malibu.close, anthropic.close, openai.close);

    const dir = mkdtempSync(join(tmpdir(), "malibu-hybrid-proxy-"));
    tempDirs.push(dir);
    const usageStore = new HybridUsageStore(join(dir, "hybrid-usage.jsonl"));

    const proxy = await startHybridProxy({
      port: 0,
      malibuBaseURL: malibu.url,
      malibuApiKey: MALIBU_KEY,
      anthropicBaseURL: anthropic.url,
      anthropicApiKey: ANTHROPIC_KEY,
      openaiBaseURL: openai.url,
      openaiApiKey: OPENAI_KEY,
      malibuModel: "deepseek-v4.1-flash",
      policy: "balanced",
      usageStore,
    });
    closers.push(proxy.close);

    // 1. Anthropic fast slot -> Malibu (never leaks Anthropic or client auth header).
    const r1 = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-api-key": "client-rogue-key",
        authorization: "Bearer client-rogue-bearer",
      },
      body: JSON.stringify({ model: "claude-haiku-4-5", max_tokens: 64, messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(r1.status, 200);
    assert.equal(r1.headers.get(HYBRID_LANE_HEADER), "malibu");
    assert.equal(r1.headers.get(HYBRID_MODEL_HEADER), "deepseek-v4.1-flash");
    assert.equal(r1.headers.get(HYBRID_REASON_HEADER), "fast_slot_offload");
    assert.equal(r1.headers.get("cache-control"), "no-store");
    assert.equal(malibu.requests[0]!.headers.authorization, `Bearer ${MALIBU_KEY}`);
    assert.equal(malibu.requests[0]!.headers["x-api-key"], undefined);
    assert.equal(malibu.requests[0]!.body.model, "deepseek-v4.1-flash");

    // 2. Anthropic BYOK turn -> Anthropic (never leaks Malibu key).
    const r2 = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "anthropic-beta": "interleaved-thinking-2025-05-14",
        authorization: `Bearer ${MALIBU_KEY}`,
      },
      body: JSON.stringify({
        model: "claude-opus-4-5",
        thinking: { type: "enabled", budget_tokens: 2048 },
        max_tokens: 128,
        messages: [{ role: "user", content: "think hard" }],
      }),
    });
    assert.equal(r2.status, 200);
    assert.equal(r2.headers.get(HYBRID_LANE_HEADER), "byok");
    assert.equal(anthropic.requests[0]!.headers["x-api-key"], ANTHROPIC_KEY);
    assert.equal(anthropic.requests[0]!.headers["anthropic-version"], "2023-06-01");
    assert.equal(anthropic.requests[0]!.headers["anthropic-beta"], "interleaved-thinking-2025-05-14");
    assert.equal(anthropic.requests[0]!.headers.authorization, undefined);

    // 3. OpenAI Responses with previous_response_id + reasoning.effort high -> OpenAI (never leaks Malibu key).
    const r3 = await fetch(`${proxy.url}/v1/responses`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-api-key": ANTHROPIC_KEY },
      body: JSON.stringify({
        model: "gpt-5",
        previous_response_id: "resp_prev_1",
        reasoning: { effort: "high" },
        input: "continue",
      }),
    });
    assert.equal(r3.status, 200);
    assert.equal(r3.headers.get(HYBRID_LANE_HEADER), "byok");
    assert.equal(r3.headers.get(HYBRID_REASON_HEADER), "provider_bound_artifacts");
    assert.equal(openai.requests[0]!.headers.authorization, `Bearer ${OPENAI_KEY}`);
    assert.equal(openai.requests[0]!.headers["x-api-key"], undefined);

    // 4. Verify recorded usage and stats endpoint.
    const records = usageStore.readAll();
    assert.equal(records.length, 3);
    assert.equal(records[0]!.inputTokens, 100);
    assert.equal(records[1]!.inputTokens, 600);
    assert.equal(records[1]!.cachedInputTokens, 100);
    assert.equal(records[2]!.cachedInputTokens, 50);

    const statsResp = await fetch(`${proxy.url}/_malibu/hybrid/stats`);
    assert.equal(statsResp.status, 200);
    const stats = (await statsResp.json()) as { requests: number; malibuRequests: number; byokRequests: number };
    assert.equal(stats.requests, 3);
    assert.equal(stats.malibuRequests, 1);
    assert.equal(stats.byokRequests, 2);
  });

  it("streams SSE responses for /v1/messages and /v1/responses and extracts usage", async () => {
    const anthropic = await startMockServer((_req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream; charset=utf-8" });
      res.write('event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":20}}}\n\n');
      res.write('event: content_block_delta\ndata: {"type":"content_block_delta","delta":{"text":"hello"}}\n\n');
      res.write('event: message_delta\ndata: {"type":"message_delta","usage":{"output_tokens":35}}\n\n');
      res.end();
    });
    const openai = await startMockServer((_req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream; charset=utf-8" });
      res.write('data: {"type":"response.output_text.delta","delta":"world"}\n\n');
      res.write('data: {"type":"response.completed","response":{"usage":{"input_tokens":210,"input_tokens_details":{"cached_tokens":10},"output_tokens":45}}}\n\n');
      res.end();
    });
    closers.push(anthropic.close, openai.close);

    const dir = mkdtempSync(join(tmpdir(), "malibu-hybrid-sse-"));
    tempDirs.push(dir);
    const usageStore = new HybridUsageStore(join(dir, "hybrid-usage.jsonl"));

    const proxy = await startHybridProxy({
      port: 0,
      anthropicBaseURL: anthropic.url,
      anthropicApiKey: ANTHROPIC_KEY,
      openaiBaseURL: openai.url,
      openaiApiKey: OPENAI_KEY,
      usageStore,
    });
    closers.push(proxy.close);

    const r1 = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "byok/claude-sonnet-4-5", stream: true, messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(r1.status, 200);
    const t1 = await r1.text();
    assert.match(t1, /"hello"/);

    const r2 = await fetch(`${proxy.url}/v1/responses`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "byok/gpt-5", stream: true, input: "hi" }),
    });
    assert.equal(r2.status, 200);
    const t2 = await r2.text();
    assert.match(t2, /"world"/);

    const records = usageStore.readAll();
    assert.equal(records.length, 2);
    assert.equal(records[0]!.inputTokens, 140);
    assert.equal(records[0]!.cachedInputTokens, 20);
    assert.equal(records[0]!.outputTokens, 35);
    assert.equal(records[1]!.inputTokens, 210);
    assert.equal(records[1]!.cachedInputTokens, 10);
    assert.equal(records[1]!.outputTokens, 45);
  });

  it("enforces security guards (loopback bind, Origin, Host, redirects, missing BYOK key)", async () => {
    await assert.rejects(() => startHybridProxy({ host: "0.0.0.0", port: 0 }), /only binds to 127\.0\.0\.1 or ::1/);

    const redirectServer = await startMockServer((_req, res) => {
      res.writeHead(302, { location: "https://example.invalid/steal" });
      res.end();
    });
    closers.push(redirectServer.close);

    const proxy = await startHybridProxy({
      port: 0,
      malibuBaseURL: redirectServer.url,
      malibuApiKey: MALIBU_KEY,
      usageStore: null,
    });
    closers.push(proxy.close);

    // Origin header -> 403
    const rOrigin = await fetch(`${proxy.url}/healthz`, { headers: { origin: "https://evil.example" } });
    assert.equal(rOrigin.status, 403);

    // Sec-Fetch-Site header -> 403
    const rFetchSite = await fetch(`${proxy.url}/healthz`, { headers: { "sec-fetch-site": "cross-site" } });
    assert.equal(rFetchSite.status, 403);

    // Invalid Host header -> 403 (use node:http since fetch forbids custom Host)
    const hostStatus = await new Promise<number>((resolve, reject) => {
      import("node:http").then(({ request }) => {
        const req = request(
          { hostname: "127.0.0.1", port: proxy.port, path: "/healthz", headers: { host: "evil.example" } },
          (res) => {
            res.resume();
            resolve(res.statusCode ?? 0);
          },
        );
        req.on("error", reject);
        req.end();
      });
    });
    assert.equal(hostStatus, 403);

    // 3xx redirect -> 502 (not followed)
    const rRedir = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "malibu/auto", messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(rRedir.status, 502);

    // Missing BYOK key -> 401 fail closed
    const rMissing = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(rMissing.status, 401);
    const errBody = await rMissing.text();
    assert.match(errBody, /byok_credential_missing/);
  });

  it("falls back to Malibu when fallbackToMalibu is explicitly enabled", async () => {
    const malibu = await startMockServer((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "msg_fb", type: "message", role: "assistant", content: [{ type: "text", text: "fb" }], usage: { input_tokens: 10, output_tokens: 5 } }));
    });
    closers.push(malibu.close);

    const proxy = await startHybridProxy({
      port: 0,
      malibuBaseURL: malibu.url,
      malibuApiKey: MALIBU_KEY,
      fallbackToMalibu: true,
      usageStore: null,
    });
    closers.push(proxy.close);

    const resp = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get(HYBRID_LANE_HEADER), "malibu");
    assert.equal(resp.headers.get(HYBRID_REASON_HEADER), "byok_fallback_to_malibu");
  });
});
