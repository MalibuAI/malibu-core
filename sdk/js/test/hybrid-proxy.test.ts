import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer, type IncomingMessage, request as httpRequest, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, describe, it } from "node:test";
import { HYBRID_LANE_HEADER, HYBRID_MODEL_HEADER, HYBRID_REASON_HEADER, startHybridProxy } from "../src/hybrid-proxy.js";
import { HybridUsageStore } from "../src/hybrid-router.js";

const MALIBU_KEY = "mp_test_malibu_secret_111";
const ANTHROPIC_KEY = "sk-ant-test-byok-secret-222";
const OPENAI_KEY = "sk-openai-test-byok-secret-333";

interface CapReq { method: string; url: string; headers: IncomingMessage["headers"]; body: Record<string, unknown>; }
interface MockSrv { url: string; requests: CapReq[]; close: () => Promise<void>; }

async function startMock(handler: (req: CapReq, res: ServerResponse) => void): Promise<MockSrv> {
  const requests: CapReq[] = [];
  const server: Server = createServer(async (req, res) => {
    const chunks: Buffer[] = [];
    for await (const c of req) chunks.push(c as Buffer);
    let body: Record<string, unknown> = {};
    if (chunks.length > 0) { try { body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as Record<string, unknown>; } catch { body = {}; } }
    const cap: CapReq = { method: req.method ?? "GET", url: req.url ?? "/", headers: req.headers, body };
    requests.push(cap);
    handler(cap, res);
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
    requests,
    close: () => new Promise<void>((r) => { server.close(() => r()); server.closeAllConnections(); setImmediate(() => server.closeAllConnections()); }),
  };
}

const closers: Array<() => Promise<void>> = [];
const tempDirs: string[] = [];
after(async () => {
  for (const fn of closers.splice(0)) await fn();
  for (const d of tempDirs.splice(0)) rmSync(d, { recursive: true, force: true });
});

describe("hybrid-proxy integration", () => {
  it("isolates credentials across Malibu, Anthropic, and OpenAI and records usage", async () => {
    const malibu = await startMock((req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify(req.url === "/v1/messages" ? { id: "m1", usage: { input_tokens: 100, output_tokens: 20 } } : { data: [] }));
    });
    const anthropic = await startMock((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "a1", usage: { input_tokens: 500, cache_read_input_tokens: 100, output_tokens: 40 } }));
    });
    const openai = await startMock((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "o1", usage: { input_tokens: 300, input_tokens_details: { cached_tokens: 50 }, output_tokens: 25 } }));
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
      usageStore,
    });
    closers.push(proxy.close);

    const r1 = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-api-key": "rogue", authorization: "Bearer rogue" },
      body: JSON.stringify({ model: "claude-haiku-4-5", max_tokens: 64, messages: [{ role: "user", content: "hi" }] }),
    });
    assert.equal(r1.status, 200);
    assert.deepEqual([r1.headers.get(HYBRID_LANE_HEADER), r1.headers.get(HYBRID_MODEL_HEADER), r1.headers.get(HYBRID_REASON_HEADER), r1.headers.get("cache-control")], ["malibu", "deepseek-v4.1-flash", "fast_slot_offload", "no-store"]);
    assert.equal(malibu.requests[0]!.headers.authorization, `Bearer ${MALIBU_KEY}`);
    assert.equal(malibu.requests[0]!.headers["x-api-key"], undefined);
    assert.equal(malibu.requests[0]!.body.model, "deepseek-v4.1-flash");

    const r2 = await fetch(`${proxy.url}/v1/messages`, {
      method: "POST",
      headers: { "content-type": "application/json", "anthropic-beta": "interleaved-thinking-2025-05-14", authorization: `Bearer ${MALIBU_KEY}` },
      body: JSON.stringify({ model: "claude-opus-4-5", thinking: { type: "enabled", budget_tokens: 2048 }, max_tokens: 128, messages: [{ role: "user", content: "think" }] }),
    });
    assert.equal(r2.status, 200);
    assert.equal(r2.headers.get(HYBRID_LANE_HEADER), "byok");
    assert.equal(anthropic.requests[0]!.headers["x-api-key"], ANTHROPIC_KEY);
    assert.equal(anthropic.requests[0]!.headers["anthropic-version"], "2023-06-01");
    assert.equal(anthropic.requests[0]!.headers["anthropic-beta"], "interleaved-thinking-2025-05-14");
    assert.equal(anthropic.requests[0]!.headers.authorization, undefined);

    const r3 = await fetch(`${proxy.url}/v1/responses`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-api-key": ANTHROPIC_KEY },
      body: JSON.stringify({ model: "gpt-5", previous_response_id: "resp_prev_1", reasoning: { effort: "high" }, input: "cont" }),
    });
    assert.equal(r3.status, 200);
    assert.deepEqual([r3.headers.get(HYBRID_LANE_HEADER), r3.headers.get(HYBRID_REASON_HEADER)], ["byok", "provider_bound_artifacts"]);
    assert.equal(openai.requests[0]!.headers.authorization, `Bearer ${OPENAI_KEY}`);
    assert.equal(openai.requests[0]!.headers["x-api-key"], undefined);

    const recs = usageStore.readAll();
    assert.deepEqual([recs.length, recs[0]!.inputTokens, recs[1]!.inputTokens, recs[1]!.cachedInputTokens, recs[2]!.cachedInputTokens], [3, 100, 600, 100, 50]);
    const stats = (await (await fetch(`${proxy.url}/_malibu/hybrid/stats`)).json()) as { requests: number; malibuRequests: number; byokRequests: number };
    assert.deepEqual([stats.requests, stats.malibuRequests, stats.byokRequests], [3, 1, 2]);
  });

  it("streams SSE for messages, responses, and chat completions with usage", async () => {
    const anthropic = await startMock((_req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream; charset=utf-8" });
      res.end('data: {"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":20}}}\n\ndata: {"type":"message_delta","usage":{"output_tokens":35}}\n\n');
    });
    const openai = await startMock((req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream; charset=utf-8" });
      res.end(req.url === "/v1/chat/completions"
        ? 'data: {"choices":[{"delta":{"content":"chat"}}]}\n\ndata: {"choices":[],"usage":{"prompt_tokens":90,"prompt_tokens_details":{"cached_tokens":15},"completion_tokens":30}}\n\ndata: [DONE]\n\n'
        : 'data: {"type":"response.completed","response":{"usage":{"input_tokens":210,"input_tokens_details":{"cached_tokens":10},"output_tokens":45}}}\n\n');
    });
    closers.push(anthropic.close, openai.close);

    const dir = mkdtempSync(join(tmpdir(), "malibu-hybrid-sse-"));
    tempDirs.push(dir);
    const usageStore = new HybridUsageStore(join(dir, "hybrid-usage.jsonl"));
    const proxy = await startHybridProxy({ port: 0, anthropicBaseURL: anthropic.url, anthropicApiKey: ANTHROPIC_KEY, openaiBaseURL: openai.url, openaiApiKey: OPENAI_KEY, usageStore });
    closers.push(proxy.close);

    assert.equal((await fetch(`${proxy.url}/v1/messages`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "byok/claude-sonnet-4-5", stream: true, messages: [{ role: "user", content: "hi" }] }) })).status, 200);
    assert.equal((await fetch(`${proxy.url}/v1/responses`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "byok/gpt-5", stream: true, input: "hi" }) })).status, 200);
    assert.match(await (await fetch(`${proxy.url}/v1/chat/completions`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "byok/gpt-4.1", stream: true, messages: [{ role: "user", content: "hi" }] }) })).text(), /"chat"/);
    assert.deepEqual(openai.requests[1]!.body.stream_options, { include_usage: true });
    const recs = usageStore.readAll();
    assert.deepEqual([recs[0]!.inputTokens, recs[0]!.cachedInputTokens, recs[0]!.outputTokens], [140, 20, 35]);
    assert.deepEqual([recs[1]!.inputTokens, recs[1]!.cachedInputTokens, recs[1]!.outputTokens], [210, 10, 45]);
    assert.deepEqual([recs[2]!.inputTokens, recs[2]!.cachedInputTokens, recs[2]!.outputTokens], [90, 15, 30]);
  });

  it("enforces security guards (loopback bind, Origin, Sec-Fetch-Site, Host, 3xx, missing key)", async () => {
    await assert.rejects(() => startHybridProxy({ host: "0.0.0.0", port: 0 }), /only binds to 127\.0\.0\.1 or ::1/);
    const redirectSrv = await startMock((_req, res) => { res.writeHead(302, { location: "https://example.invalid/x" }); res.end(); });
    closers.push(redirectSrv.close);
    const proxy = await startHybridProxy({ port: 0, malibuBaseURL: redirectSrv.url, malibuApiKey: MALIBU_KEY, usageStore: null });
    closers.push(proxy.close);

    assert.equal((await fetch(`${proxy.url}/healthz`, { headers: { origin: "https://evil.example" } })).status, 403);
    assert.equal((await fetch(`${proxy.url}/healthz`, { headers: { "sec-fetch-site": "cross-site" } })).status, 403);
    const hostStatus = await new Promise<number>((resolve, reject) => {
      const req = httpRequest({ hostname: "127.0.0.1", port: proxy.port, path: "/healthz", headers: { host: "evil.example" } }, (res) => { res.resume(); resolve(res.statusCode ?? 0); });
      req.on("error", reject); req.end();
    });
    assert.equal(hostStatus, 403);
    assert.equal((await fetch(`${proxy.url}/v1/messages`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "malibu/auto", messages: [{ role: "user", content: "hi" }] }) })).status, 502);
    const rMissing = await fetch(`${proxy.url}/v1/messages`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] }) });
    assert.equal(rMissing.status, 401);
    assert.match(await rMissing.text(), /byok_credential_missing/);
  });

  it("falls back to Malibu when opted in, except for provider-bound artifacts", async () => {
    const malibu = await startMock((_req, res) => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ id: "msg_fb", usage: { input_tokens: 10, output_tokens: 5 } }));
    });
    closers.push(malibu.close);
    const proxy = await startHybridProxy({ port: 0, malibuBaseURL: malibu.url, malibuApiKey: MALIBU_KEY, fallbackToMalibu: true, usageStore: null });
    closers.push(proxy.close);

    const resp = await fetch(`${proxy.url}/v1/messages`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "byok/claude-sonnet-4-5", messages: [{ role: "user", content: "hi" }] }) });
    assert.equal(resp.status, 200);
    assert.deepEqual([resp.headers.get(HYBRID_LANE_HEADER), resp.headers.get(HYBRID_REASON_HEADER)], ["malibu", "byok_fallback_to_malibu"]);

    const pinned = await fetch(`${proxy.url}/v1/responses`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ model: "gpt-5", previous_response_id: "resp_1", input: "cont" }) });
    assert.equal(pinned.status, 401);
    assert.match(await pinned.text(), /byok_credential_missing/);
    assert.equal(malibu.requests.length, 1);
  });

  it("accepts matching bracketed IPv6 Host headers when bound to ::1", async () => {
    let proxy: Awaited<ReturnType<typeof startHybridProxy>>;
    try { proxy = await startHybridProxy({ host: "::1", port: 0, usageStore: null }); } catch { return; }
    closers.push(proxy.close);
    assert.equal((await fetch(`${proxy.url}/healthz`)).status, 200);
  });
});
