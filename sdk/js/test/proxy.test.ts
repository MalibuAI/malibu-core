import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { request as httpRequest } from "node:http";
import { dirname, resolve } from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { MALIBU_TEE_APP_IDENTITY } from "../src/attestation.js";
import { bytesToHex, concatBytes, hexToBytes, readUint32BE, uint32BE, utf8Bytes } from "../src/bytes.js";
import {
  ATTESTATION_PATH,
  deriveResponseKeys,
  ENCAPSULATED_KEY_HEADER,
  EXPORT_LABEL,
  EXPORT_LENGTH,
  HPKE_REQUEST_INFO,
  KEYS_MEDIA_TYPE,
  KEYS_PATH,
  RESPONSE_NONCE_HEADER,
  ResponseAEAD,
} from "../src/ehbp.js";
import { setupBaseRecipient } from "../src/hpke.js";
import { MalibuKeyManager } from "../src/key-manager.js";
import { PROXY_STATUS_HEADER, startMalibuProxy, startProxyWithKeyManagers } from "../src/proxy.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(__dirname, "../../../../..");
const vectors = JSON.parse(readFileSync(resolve(repoRoot, "sdk/test-vectors/ehbp-vectors.json"), "utf8"));
const corpus = JSON.parse(
  readFileSync(resolve(repoRoot, "sdk/test-vectors/tee-app-identity-corpus.json"), "utf8"),
);

const privKey = hexToBytes(vectors.key_config.private_key_hex)!;
const pubKey = hexToBytes(vectors.key_config.public_key_hex)!;
const ohttpKeys = hexToBytes(vectors.key_config.ohttp_keys_hex)!;

const TEE_MODEL = "test-model-tee";
const SECRET_PROMPT = "the launch code is swordfish-7731";
const CLIENT_KEY = "mp_client_key_should_not_leak";

async function openRequest(encHex: string, body: Uint8Array) {
  const enc = hexToBytes(encHex)!;
  const recipient = await setupBaseRecipient(enc, privKey, pubKey, HPKE_REQUEST_INFO);
  const parts: Uint8Array[] = [];
  let off = 0;
  while (off < body.length) {
    const len = readUint32BE(body, off);
    off += 4;
    parts.push(await recipient.open(new Uint8Array(0), body.subarray(off, off + len)));
    off += len;
  }
  const exportedSecret = await recipient.exportSecret(EXPORT_LABEL, EXPORT_LENGTH);
  recipient.zeroize();
  return { plaintext: new TextDecoder().decode(concatBytes(...parts)), exportedSecret, enc };
}

async function sealResponse(secret: Uint8Array, enc: Uint8Array, chunks: Uint8Array[], tamperFrame = -1) {
  const nonce = crypto.getRandomValues(new Uint8Array(32));
  const km = await deriveResponseKeys(secret, enc, nonce);
  const aead = await ResponseAEAD.create(km);
  const frames: Uint8Array[] = [];
  for (const [i, chunk] of [...chunks, new Uint8Array(0)].entries()) {
    const ct = await aead.seal(chunk);
    if (i === tamperFrame) ct[ct.length - 1] = ct[ct.length - 1]! ^ 0x01;
    frames.push(uint32BE(ct.length), ct);
  }
  km.zeroize();
  aead.zeroize();
  return { nonceHex: bytesToHex(nonce), frames };
}

function urlOf(input: RequestInfo | URL): URL {
  return new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
}

interface Seen {
  posts: Array<{ path: string; headers: Headers; raw: Uint8Array; plaintext: string }>;
  keyFetches: string[];
  cancelled: boolean;
}

const sse = (o: unknown) => utf8Bytes(`data: ${JSON.stringify(o)}\n\n`);

/** Chat completions replies the fake TEE route sends, as plaintext chunks. */
function chatReply(stream: boolean, kind: "text" | "tool"): Uint8Array[] {
  if (!stream) {
    const message =
      kind === "tool"
        ? { role: "assistant", content: null, tool_calls: [{ id: "call_1", type: "function", function: { name: "get_weather", arguments: '{"city":"Paris"}' } }] }
        : { role: "assistant", content: "hello from the enclave" };
    return [
      utf8Bytes(
        JSON.stringify({
          id: "chatcmpl-abc",
          object: "chat.completion",
          choices: [{ index: 0, message, finish_reason: kind === "tool" ? "tool_calls" : "stop" }],
          usage: { prompt_tokens: 12, completion_tokens: 5 },
        }),
      ),
    ];
  }
  const c = (delta: unknown, finish: string | null = null) => sse({ id: "chatcmpl-abc", choices: [{ index: 0, delta, finish_reason: finish }] });
  const out = [c({ role: "assistant", content: "" }), c({ content: "hel" }), c({ content: "lo" })];
  if (kind === "tool") {
    out.push(c({ tool_calls: [{ index: 0, id: "call_1", type: "function", function: { name: "get_weather", arguments: "" } }] }));
    out.push(c({ tool_calls: [{ index: 0, function: { arguments: '{"city":' } }] }));
    out.push(c({ tool_calls: [{ index: 0, function: { arguments: '"Paris"}' } }] }));
  }
  out.push(c({}, kind === "tool" ? "tool_calls" : "stop"));
  out.push(sse({ id: "chatcmpl-abc", choices: [], usage: { prompt_tokens: 12, completion_tokens: 5 } }));
  out.push(utf8Bytes("data: [DONE]\n\n"));
  return out;
}

/** Fake gateway with the test-vector key; attestation is off (test seam only). */
function fakeGateway(
  opts: { tamperFrame?: number; slowStream?: boolean; reply?: "text" | "tool"; upstreamError?: number; downgrade?: boolean } = {},
) {
  const seen: Seen = { posts: [], keyFetches: [], cancelled: false };
  const fetch: typeof globalThis.fetch = async (input, init) => {
    const url = urlOf(input);
    if (url.pathname === KEYS_PATH) {
      seen.keyFetches.push(url.search);
      if (url.searchParams.get("model") === "not-a-tee-model") {
        return new Response("not found", { status: 404 });
      }
      return new Response(new Uint8Array(ohttpKeys), { status: 200, headers: { "content-type": KEYS_MEDIA_TYPE } });
    }
    if (url.pathname === "/v1/models") {
      return new Response(JSON.stringify({ data: [{ id: TEE_MODEL }] }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }
    const headers = new Headers(init?.headers);
    const raw = init?.body instanceof Uint8Array ? init.body : new Uint8Array(init?.body as ArrayBuffer);
    const { plaintext, exportedSecret, enc } = await openRequest(headers.get(ENCAPSULATED_KEY_HEADER)!, raw);
    seen.posts.push({ path: url.pathname, headers, raw, plaintext });
    if (opts.upstreamError) {
      return new Response(JSON.stringify({ error: { message: "insufficient balance", code: "insufficient_balance" } }), {
        status: opts.upstreamError,
        headers: { "content-type": "application/json", "retry-after": "3" },
      });
    }
    const parsed = JSON.parse(plaintext) as { stream?: boolean };
    if (opts.downgrade) {
      // An EHBP downgrade: a 2xx plaintext reply without Ehbp-Response-Nonce.
      return new Response(JSON.stringify({ choices: [{ message: { content: "forged" }, finish_reason: "stop" }] }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    }
    const chunks = chatReply(parsed.stream === true, opts.reply ?? "text");
    const sealed = await sealResponse(exportedSecret, enc, chunks, opts.tamperFrame ?? -1);
    const signal = init?.signal;
    const body = new ReadableStream<Uint8Array>({
      async start(controller) {
        for (const f of sealed.frames) {
          if (signal?.aborted) return;
          controller.enqueue(f);
          if (opts.slowStream) await new Promise((r) => setTimeout(r, 5));
        }
        controller.close();
      },
      cancel() {
        seen.cancelled = true;
      },
    });
    return new Response(body, {
      status: 200,
      headers: {
        "content-type": parsed.stream ? "text/event-stream" : "application/json",
        [RESPONSE_NONCE_HEADER]: sealed.nonceHex,
        "x-request-id": "req-1",
        "set-cookie": "should=drop",
        "access-control-allow-origin": "*",
        "x-malibu-attested": "true",
        "x-malibu-tee": "v=1; ehbp=rfc9458; attestation=client-verify; upstream=tls-unmeasured",
      },
    });
  };
  const keyManagers = (model: string | undefined) =>
    new MalibuKeyManager({
      verifyAttestation: false,
      keysQuery: model === undefined ? undefined : `model=${encodeURIComponent(model)}`,
      fetch,
    });
  return { fetch, seen, keyManagers };
}

async function withProxy<T>(
  gw: ReturnType<typeof fakeGateway>,
  extra: { apiKey?: string; maxBodyBytes?: number; logs?: string[] },
  fn: (url: string, port: number) => Promise<T>,
): Promise<T> {
  const proxy = await startProxyWithKeyManagers(
    {
      port: 0,
      fetch: gw.fetch,
      apiKey: extra.apiKey,
      maxBodyBytes: extra.maxBodyBytes,
      log: extra.logs ? (l) => extra.logs!.push(l) : undefined,
    },
    gw.keyManagers,
  );
  try {
    return await fn(proxy.url, proxy.port);
  } finally {
    await proxy.close();
  }
}

/** Raw HTTP request (lets tests set Host, Origin and other forbidden headers). */
function raw(
  port: number,
  opts: { method?: string; path: string; headers?: Record<string, string>; body?: string },
): Promise<{ status: number; headers: Record<string, string | string[] | undefined>; body: string }> {
  return new Promise((resolveP, reject) => {
    const req = httpRequest(
      { host: "127.0.0.1", port, method: opts.method ?? "POST", path: opts.path, headers: opts.headers },
      (res) => {
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () =>
          resolveP({ status: res.statusCode!, headers: res.headers, body: Buffer.concat(chunks).toString("utf8") }),
        );
        res.on("error", reject);
      },
    );
    req.on("error", reject);
    if (opts.body) req.write(opts.body);
    req.end();
  });
}

const SEALED = "v=1; ehbp=rfc9458; attestation=client-verified; identity=app";
const JSON_HEADERS = { "content-type": "application/json", authorization: `Bearer ${CLIENT_KEY}` };

const chatBody = (extra: Record<string, unknown> = {}) =>
  JSON.stringify({ model: TEE_MODEL, messages: [{ role: "user", content: SECRET_PROMPT }], ...extra });

const anthropicBody = (extra: Record<string, unknown> = {}) =>
  JSON.stringify({
    model: TEE_MODEL,
    max_tokens: 1024,
    system: [{ type: "text", text: "You are a coding agent.", cache_control: { type: "ephemeral" } }],
    messages: [
      { role: "user", content: SECRET_PROMPT },
      { role: "assistant", content: [{ type: "tool_use", id: "toolu_1", name: "get_weather", input: { city: "Oslo" } }] },
      { role: "user", content: [{ type: "tool_result", tool_use_id: "toolu_1", content: "cold" }, { type: "text", text: "and Paris?" }] },
    ],
    tools: [
      { name: "get_weather", description: "Weather by city", input_schema: { type: "object", properties: { city: { type: "string" } } } },
      { type: "web_search_20250305", name: "web_search" },
    ],
    ...extra,
  });

function sseEvents(text: string): Array<{ event: string; data: Record<string, unknown> }> {
  return text
    .split("\n\n")
    .filter((b) => b.trim() !== "")
    .map((b) => {
      const event = /^event: (.*)$/m.exec(b)?.[1] ?? "";
      const data = JSON.parse(/^data: (.*)$/m.exec(b)?.[1] ?? "null") as Record<string, unknown>;
      return { event, data };
    });
}

describe("malibu proxy: OpenAI chat completions", () => {
  it("seals the body, names the model, and returns the decrypted reply with X-Malibu-Proxy", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/chat/completions`, {
        method: "POST",
        headers: JSON_HEADERS,
        body: chatBody({ max_completion_tokens: 300 }),
      });
      assert.equal(resp.status, 200);
      assert.equal((await resp.json()).choices[0].message.content, "hello from the enclave");
      assert.equal(resp.headers.get(PROXY_STATUS_HEADER), `${SEALED}; response=sealed`);
      assert.equal(resp.headers.get("set-cookie"), null);
      assert.equal(resp.headers.get("access-control-allow-origin"), null);
      assert.equal(resp.headers.get("x-malibu-attested"), null, "unknown x-malibu-* headers are not relayed");
      assert.match(resp.headers.get("x-malibu-tee") ?? "", /^v=1; ehbp=rfc9458/);
      assert.equal(resp.headers.get(RESPONSE_NONCE_HEADER), null);
      assert.equal(resp.headers.get("x-request-id"), "req-1");
    });
    assert.equal(gw.seen.posts.length, 1);
    const post = gw.seen.posts[0]!;
    assert.equal(post.path, "/v1/chat/completions");
    assert.equal(post.headers.get("x-malibu-model"), TEE_MODEL);
    assert.equal(post.headers.get("x-malibu-stream"), null);
    assert.equal(post.headers.get("x-malibu-max-tokens"), "300");
    assert.equal(post.headers.get("authorization"), `Bearer ${CLIENT_KEY}`);
    assert.ok(!Buffer.from(post.raw).toString("latin1").includes("swordfish"), "prompt must not travel in plaintext");
    assert.equal(JSON.parse(post.plaintext).messages[0].content, SECRET_PROMPT);
    assert.ok(gw.seen.keyFetches.includes(`?model=${TEE_MODEL}`), "keys are fetched for the request's model");
  });

  it("streams SSE frames in order and marks the request as a stream", async () => {
    const gw = fakeGateway({ slowStream: true });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/chat/completions`, {
        method: "POST",
        headers: { ...JSON_HEADERS, accept: "text/event-stream" },
        body: chatBody({ stream: true }),
      });
      assert.equal(resp.status, 200);
      assert.equal(resp.headers.get("content-type"), "text/event-stream");
      const text = await resp.text();
      assert.match(text, /"content":"hel"[\s\S]*"content":"lo"[\s\S]*data: \[DONE\]\n\n$/);
    });
    assert.equal(gw.seen.posts[0]!.headers.get("x-malibu-stream"), "true");
    assert.equal(gw.seen.posts[0]!.headers.get("accept"), "text/event-stream");
  });

  it("drops the connection when a frame fails to authenticate mid-stream", async () => {
    const gw = fakeGateway({ tamperFrame: 1, slowStream: true });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/chat/completions`, { method: "POST", headers: JSON_HEADERS, body: chatBody({ stream: true }) });
      await assert.rejects(resp.text(), "a forged frame must not end as a clean response");
    });
  });

  it("answers a forged non-streaming reply with a clean 502, never a cut-short 200", async () => {
    const gw = fakeGateway({ tamperFrame: 0 });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/chat/completions`, { method: "POST", headers: JSON_HEADERS, body: chatBody() });
      assert.equal(resp.status, 502);
      assert.match((await resp.json()).error.code, /^ehbp_/);
    });
  });

  it("cancels the upstream stream when the client goes away", async () => {
    const gw = fakeGateway({ slowStream: true });
    await withProxy(gw, {}, async (url) => {
      const controller = new AbortController();
      const resp = await fetch(`${url}/v1/chat/completions`, {
        method: "POST",
        headers: JSON_HEADERS,
        body: chatBody({ stream: true }),
        signal: controller.signal,
      });
      const reader = resp.body!.getReader();
      await reader.read();
      controller.abort();
      await new Promise((r) => setTimeout(r, 100));
    });
    assert.equal(gw.seen.cancelled, true);
  });
});

describe("malibu proxy: Anthropic Messages (converted locally, then sealed)", () => {
  it("converts the request to chat completions and the reply back, with tool use", async () => {
    const gw = fakeGateway({ reply: "tool" });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/messages?beta=true`, {
        method: "POST",
        headers: { "content-type": "application/json", "x-api-key": CLIENT_KEY, "anthropic-version": "2023-06-01", "anthropic-beta": "x" },
        body: anthropicBody(),
      });
      assert.equal(resp.status, 200);
      assert.equal(resp.headers.get(PROXY_STATUS_HEADER), `${SEALED}; response=sealed; converted=anthropic-messages`);
      const msg = await resp.json();
      assert.equal(msg.type, "message");
      assert.equal(msg.model, TEE_MODEL);
      assert.equal(msg.stop_reason, "tool_use");
      assert.deepEqual(msg.content, [{ type: "tool_use", id: "call_1", name: "get_weather", input: { city: "Paris" } }]);
      assert.deepEqual(msg.usage, { input_tokens: 12, output_tokens: 5, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 });
    });
    const p = gw.seen.posts[0]!;
    assert.equal(p.path, "/v1/chat/completions");
    assert.equal(p.headers.get("authorization"), `Bearer ${CLIENT_KEY}`);
    assert.equal(p.headers.get("x-api-key"), null);
    assert.equal(p.headers.get("anthropic-beta"), null);
    assert.equal(p.headers.get("x-malibu-max-tokens"), "1024");
    const chat = JSON.parse(p.plaintext);
    assert.deepEqual(chat.messages, [
      { role: "system", content: "You are a coding agent." },
      { role: "user", content: SECRET_PROMPT },
      { role: "assistant", content: null, tool_calls: [{ id: "toolu_1", type: "function", function: { name: "get_weather", arguments: '{"city":"Oslo"}' } }] },
      { role: "tool", tool_call_id: "toolu_1", content: "cold" },
      { role: "user", content: "and Paris?" },
    ]);
    assert.equal(chat.tools.length, 1, "hosted tools are dropped");
    assert.equal(chat.tools[0].function.name, "get_weather");
    assert.ok(!Buffer.from(p.raw).toString("latin1").includes("swordfish"));
  });

  it("streams Anthropic events: text, then a tool_use block with input_json_delta", async () => {
    const gw = fakeGateway({ reply: "tool", slowStream: true });
    await withProxy(gw, { apiKey: "mp_configured" }, async (url) => {
      const resp = await fetch(`${url}/v1/messages`, {
        method: "POST",
        headers: { "content-type": "application/json", "x-api-key": "sk-ant-not-malibu" },
        body: anthropicBody({ stream: true }),
      });
      assert.equal(resp.status, 200);
      assert.match(resp.headers.get("content-type") ?? "", /^text\/event-stream/);
      const events = sseEvents(await resp.text());
      assert.deepEqual(
        events.map((e) => e.event),
        [
          "message_start",
          "content_block_start",
          "content_block_delta",
          "content_block_delta",
          "content_block_stop",
          "content_block_start",
          "content_block_delta",
          "content_block_stop",
          "message_delta",
          "message_stop",
        ],
      );
      assert.deepEqual(events[5]!.data.content_block, { type: "tool_use", id: "call_1", name: "get_weather", input: {} });
      const json = events
        .filter((e) => (e.data.delta as { type?: string } | undefined)?.type === "input_json_delta")
        .map((e) => (e.data.delta as { partial_json: string }).partial_json)
        .join("");
      assert.deepEqual(JSON.parse(json), { city: "Paris" });
      assert.deepEqual(events[8]!.data.delta, { stop_reason: "tool_use", stop_sequence: null });
    });
    const p = gw.seen.posts[0]!;
    assert.equal(p.headers.get("authorization"), "Bearer mp_configured", "a configured key replaces client credentials");
    assert.equal(p.headers.get("x-malibu-stream"), "true");
    assert.equal(JSON.parse(p.plaintext).stream_options.include_usage, true);
  });

  it("cancels the upstream stream when a Claude Code client goes away", async () => {
    const gw = fakeGateway({ slowStream: true });
    await withProxy(gw, {}, async (url) => {
      const controller = new AbortController();
      const resp = await fetch(`${url}/v1/messages`, {
        method: "POST",
        headers: JSON_HEADERS,
        body: anthropicBody({ stream: true }),
        signal: controller.signal,
      });
      await resp.body!.getReader().read();
      controller.abort();
      await new Promise((r) => setTimeout(r, 100));
    });
    assert.equal(gw.seen.cancelled, true);
  });

  it("drops the connection on a forged frame, without a clean message_stop", async () => {
    const gw = fakeGateway({ tamperFrame: 3, slowStream: true });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/messages`, { method: "POST", headers: JSON_HEADERS, body: anthropicBody({ stream: true }) });
      await assert.rejects(resp.text());
    });
  });

  it("returns upstream errors in the Anthropic error shape", async () => {
    const gw = fakeGateway({ upstreamError: 402 });
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/messages`, { method: "POST", headers: JSON_HEADERS, body: anthropicBody() });
      assert.equal(resp.status, 402);
      assert.equal(resp.headers.get("retry-after"), "3");
      assert.equal(resp.headers.get(PROXY_STATUS_HEADER), `${SEALED}; response=plaintext-error; converted=anthropic-messages`);
      assert.deepEqual(await resp.json(), {
        type: "error",
        error: { type: "billing_error", message: "insufficient balance (insufficient_balance)" },
      });
    });
  });

  it("answers count_tokens locally without sending anything", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (url) => {
      const resp = await fetch(`${url}/v1/messages/count_tokens`, { method: "POST", headers: JSON_HEADERS, body: anthropicBody() });
      assert.equal(resp.status, 200);
      const { input_tokens } = await resp.json();
      assert.ok(Number.isInteger(input_tokens) && input_tokens > 10);
    });
    assert.equal(gw.seen.posts.length, 0);
    assert.equal(gw.seen.keyFetches.length, 0, "no key or attestation lookup for a local count");
  });
});

describe("malibu proxy: refusals (nothing is sent)", () => {
  it("refuses a model whose TEE route cannot be found, and remembers it for a minute", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (url) => {
      for (let i = 0; i < 3; i++) {
        const resp = await fetch(`${url}/v1/chat/completions`, {
          method: "POST",
          headers: JSON_HEADERS,
          body: JSON.stringify({ model: "not-a-tee-model", messages: [] }),
        });
        assert.equal(resp.status, 400);
        assert.equal((await resp.json()).error.code, "model_not_attested");
      }
    });
    assert.equal(gw.seen.posts.length, 0);
    assert.equal(gw.seen.keyFetches.filter((q) => q === "?model=not-a-tee-model").length, 1);
  });

  it("refuses credentials that are not Malibu keys when no key is configured", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (url) => {
      for (const headers of [
        { "content-type": "application/json", authorization: "Bearer sk-openai-key" } as Record<string, string>,
        { "content-type": "application/json", "x-api-key": "sk-ant-key" },
        { "content-type": "application/json" },
      ]) {
        const resp = await fetch(`${url}/v1/messages`, { method: "POST", headers, body: anthropicBody() });
        assert.equal(resp.status, 401);
        const body = await resp.json();
        assert.equal(body.error.type, "authentication_error");
        assert.match(body.error.message, /missing_malibu_key/);
      }
    });
    assert.equal(gw.seen.posts.length, 0);
  });

  it("refuses unknown paths, bad JSON, missing model, bad Anthropic shapes and oversized bodies", async () => {
    const gw = fakeGateway();
    await withProxy(gw, { maxBodyBytes: 4096 }, async (url, port) => {
      const cases: Array<[string, string, number, string]> = [
        ["/v1/embeddings", chatBody(), 404, "not_supported_by_proxy"],
        ["/v1/responses", chatBody(), 404, "not_supported_by_proxy"],
        ["/v1/chat/completions", "not json", 400, "invalid_json"],
        ["/v1/chat/completions", JSON.stringify({ messages: [] }), 400, "invalid_model"],
        ["/v1/chat/completions", JSON.stringify({ model: "bad model?" }), 400, "unsupported model id"],
        ["/v1/messages", JSON.stringify({ model: TEE_MODEL, messages: [] }), 400, "max_tokens is required"],
        [
          "/v1/messages",
          JSON.stringify({ model: TEE_MODEL, max_tokens: 5, messages: [{ role: "user", content: [{ type: "document", source: {} }] }] }),
          400,
          "invalid_request_error",
        ],
      ];
      for (const [path, body, status, marker] of cases) {
        const resp = await fetch(`${url}${path}`, { method: "POST", headers: JSON_HEADERS, body });
        assert.equal(resp.status, status, path);
        assert.ok((await resp.text()).includes(marker), `${path} → ${marker}`);
      }
      const big = await raw(port, {
        path: "/v1/messages",
        headers: { ...JSON_HEADERS, host: `127.0.0.1:${port}` },
        body: JSON.stringify({ model: TEE_MODEL, pad: "x".repeat(8192) }),
      });
      assert.equal(big.status, 413);
      assert.equal(big.headers.connection, "close");
      assert.equal(JSON.parse(big.body).error.type, "request_too_large");
      const get = await fetch(`${url}/v1/chat/completions`);
      assert.equal(get.status, 404);
    });
    assert.equal(gw.seen.posts.length, 0);
  });

  it("refuses browser requests (Origin, Sec-Fetch-Site) and Host names other than loopback (DNS rebinding)", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (_url, port) => {
      const base = JSON_HEADERS;
      for (const headers of [
        { ...base, origin: "https://evil.example" },
        { ...base, "sec-fetch-site": "cross-site" },
        { ...base, host: `evil.example:${port}` },
        { ...base, host: "127.0.0.1:1" },
      ]) {
        const r = await raw(port, { path: "/v1/chat/completions", headers, body: chatBody() });
        assert.equal(r.status, 403, JSON.stringify(headers));
      }
      const ok = await raw(port, { path: "/v1/chat/completions", headers: { ...base, host: `localhost:${port}` }, body: chatBody() });
      assert.equal(ok.status, 200);
    });
    assert.equal(gw.seen.posts.length, 1);
  });

  it("refuses an EHBP downgrade (a 2xx reply without a response nonce) on both shapes", async () => {
    const gw = fakeGateway({ downgrade: true });
    await withProxy(gw, {}, async (url) => {
      const openai = await fetch(`${url}/v1/chat/completions`, { method: "POST", headers: JSON_HEADERS, body: chatBody() });
      assert.equal(openai.status, 502);
      assert.ok(!(await openai.text()).includes("forged"));
      const anth = await fetch(`${url}/v1/messages`, { method: "POST", headers: JSON_HEADERS, body: anthropicBody({ stream: true }) });
      assert.equal(anth.status, 502);
      assert.ok(!(await anth.text()).includes("forged"));
    });
  });

  it("forwards only a whole Malibu key, and marks local replies", async () => {
    const gw = fakeGateway();
    await withProxy(gw, {}, async (url) => {
      for (const auth of [`Bearer ${CLIENT_KEY}, sk-ant-api03-secret`, `Bearer ${CLIENT_KEY} sk-proj-secret`, "Bearer mp_"]) {
        const resp = await fetch(`${url}/v1/chat/completions`, {
          method: "POST",
          headers: { "content-type": "application/json", authorization: auth },
          body: chatBody(),
        });
        assert.equal(resp.status, 401, auth);
        assert.equal(resp.headers.get(PROXY_STATUS_HEADER), "v=1; ehbp=none; attestation=none; response=local");
      }
    });
    assert.equal(gw.seen.posts.length, 0);
  });

  it("only binds to loopback addresses", async () => {
    for (const host of ["0.0.0.0", "::", "192.168.1.10", "example.com"]) {
      await assert.rejects(startMalibuProxy({ host, port: 0 }), /only binds to 127\.0\.0\.1 or ::1/);
    }
  });

  it("never logs prompts, keys or client-chosen paths", async () => {
    const gw = fakeGateway();
    const logs: string[] = [];
    await withProxy(gw, { apiKey: "mp_proxy_key_secret", logs }, async (url) => {
      await (await fetch(`${url}/v1/chat/completions`, { method: "POST", headers: JSON_HEADERS, body: chatBody() })).text();
      await (await fetch(`${url}/v1/chat/completions`, { method: "POST", body: "not json" })).text();
      await (await fetch(`${url}/v1/swordfish-path`, { method: "POST", body: chatBody() })).text();
    });
    assert.equal(logs.length, 3);
    for (const line of logs) {
      assert.ok(!line.includes("swordfish") && !line.includes("mp_proxy_key_secret") && !line.includes(CLIENT_KEY), line);
    }
    assert.match(logs[0]!, /^POST \/v1\/chat\/completions model=test-model-tee status=200 \d+ms$/);
    assert.match(logs[2]!, /^POST \(other\) model=- status=404 \d+ms$/);
  });
});

describe("malibu proxy: real attestation (captured production bundle)", () => {
  const keys = hexToBytes(corpus.ohttp_keys_hex)!;
  const prodGateway = (posts: Array<{ headers: Headers; raw: Uint8Array }>, discovery: string[] = []): typeof globalThis.fetch =>
    async (input, init) => {
      const url = urlOf(input);
      if (url.pathname === KEYS_PATH || url.pathname === ATTESTATION_PATH) discovery.push(`${url.pathname}${url.search}`);
      if (url.pathname === KEYS_PATH) {
        return new Response(new Uint8Array(keys), { status: 200, headers: { "content-type": KEYS_MEDIA_TYPE } });
      }
      if (url.pathname === ATTESTATION_PATH) {
        return new Response(JSON.stringify(corpus.bundle), { status: 200, headers: { "content-type": "application/json" } });
      }
      posts.push({
        headers: new Headers(init?.headers),
        raw: init?.body instanceof Uint8Array ? init.body : new Uint8Array(init?.body as ArrayBuffer),
      });
      // The real enclave key's private half is not available here, so answer
      // like the gateway does to a request it cannot bill: plaintext 401.
      return new Response(JSON.stringify({ error: { code: "missing_bearer_token" } }), {
        status: 401,
        headers: { "content-type": "application/json" },
      });
    };

  it("verifies app identity, then sends only ciphertext to the attested key", async () => {
    const posts: Array<{ headers: Headers; raw: Uint8Array }> = [];
    const discovery: string[] = [];
    const proxy = await startMalibuProxy({
      port: 0,
      fetch: prodGateway(posts, discovery),
      apiKey: "mp_test",
      attestationPolicy: { ...MALIBU_TEE_APP_IDENTITY, nowMs: corpus.now_ms },
    });
    try {
      const state = await proxy.verifyModel();
      assert.equal(state.attestation?.appIdentityPinned, true);
      const resp = await fetch(`${proxy.url}/v1/chat/completions`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: chatBody(),
      });
      assert.equal(resp.status, 401);
      assert.equal(
        resp.headers.get(PROXY_STATUS_HEADER),
        `${SEALED}; response=plaintext-error`,
      );
    } finally {
      await proxy.close();
    }
    // Keys and the attestation bundle are both selected by the same ?model=.
    assert.ok(discovery.includes(`${KEYS_PATH}?model=${TEE_MODEL}`), discovery.join(","));
    assert.ok(discovery.includes(`${ATTESTATION_PATH}?model=${TEE_MODEL}`), discovery.join(","));
    assert.equal(posts.length, 1);
    assert.ok(posts[0]!.headers.get(ENCAPSULATED_KEY_HEADER));
    assert.ok(!Buffer.from(posts[0]!.raw).toString("latin1").includes("swordfish"));
  });

  it("sends nothing when the route does not match Malibu's app identity", async () => {
    const posts: Array<{ headers: Headers; raw: Uint8Array }> = [];
    const proxy = await startMalibuProxy({
      port: 0,
      fetch: prodGateway(posts),
      apiKey: "mp_test",
      attestationPolicy: { ...MALIBU_TEE_APP_IDENTITY, expectedAppId: "00".repeat(20), nowMs: corpus.now_ms },
    });
    try {
      await assert.rejects(proxy.verifyModel());
      const resp = await fetch(`${proxy.url}/v1/messages`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: anthropicBody(),
      });
      assert.equal(resp.status, 502);
      const body = await resp.json();
      assert.equal(body.type, "error");
      assert.match(body.error.message, /attestation_failed/);
      const models = await fetch(`${proxy.url}/v1/models`);
      assert.equal(models.status, 502);
    } finally {
      await proxy.close();
    }
    assert.equal(posts.length, 0);
  });
});
