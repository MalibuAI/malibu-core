import assert from "node:assert/strict";
import { test } from "node:test";
import { runMalibuCli } from "../src/cli.js";

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

const SAMPLE_PROVIDERS = {
  min_discount_percent: 30,
  max_discount_percent: 95,
  default_discount_percent: 50,
  seller_terms_version: "2026-12-16-v1",
  providers: [
    {
      id: "openai",
      name: "OpenAI",
      base_url: "https://api.openai.com/v1",
      live_routing_supported: true,
      verified: true,
      supported_models: [{ model_id: "openai/gpt-6.2-astra", display_name: "GPT-6.2 Astra" }],
    },
  ],
};

test("malibu sell --check-only probes provider directly without uploading key to Malibu or printing secrets", async () => {
  const secretKey = "sk-canary-local-only-9876543210";
  const calls: Array<{ url: string; method: string; auth?: string; body?: string }> = [];
  const fakeFetch: typeof globalThis.fetch = async (input, init) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    const headers = (init?.headers ?? {}) as Record<string, string>;
    const body = typeof init?.body === "string" ? init.body : undefined;
    calls.push({ url, method, auth: headers.Authorization, body });
    if (url.endsWith("/v1/seller/providers")) {
      return jsonResponse(SAMPLE_PROVIDERS);
    }
    if (url === "https://api.openai.com/v1/chat/completions") {
      return jsonResponse({ id: "cmpl-1", model: "gpt-6.2-astra", choices: [{ message: { content: "ok" } }] });
    }
    throw new Error(`unexpected fetch to ${url}`);
  };

  let out = "";
  let err = "";
  const code = await runMalibuCli(
    ["sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY", "--check-only", "--json"],
    {
      stdout: (s) => { out += s; },
      stderr: (s) => { err += s; },
      env: { OPENAI_API_KEY: secretKey },
      fetch: fakeFetch,
    },
  );

  assert.equal(code, 0, `stderr=${err}`);
  assert.equal(out.includes(secretKey), false, "stdout leaked provider key");
  assert.equal(err.includes(secretKey), false, "stderr leaked provider key");
  // Malibu never received the key (only unauthenticated GET /v1/seller/providers).
  assert.equal(calls.length, 2);
  assert.equal(calls[0]!.url, "https://api.malibu.tech/v1/seller/providers");
  assert.equal(calls[0]!.auth, undefined);
  assert.equal(calls[1]!.url, "https://api.openai.com/v1/chat/completions");
  assert.equal(calls[1]!.auth, `Bearer ${secretKey}`);
  const parsed = JSON.parse(out);
  assert.equal(parsed.mode, "check_only");
  assert.equal(parsed.uploaded_to_malibu, false);
  assert.equal(parsed.passed, 1);
});

test("malibu sell requires explicit resale acknowledgements and revokes minted SIWE session key on exit", async () => {
  const providerKey = "sk-canary-live-1234567890";
  const mintedSellerKey = "ml_seller_canary_session_key_abcdef0123456789";
  const calls: Array<{ url: string; method: string; auth?: string; body?: Record<string, unknown> }> = [];
  const fakeFetch: typeof globalThis.fetch = async (input, init) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    const headers = (init?.headers ?? {}) as Record<string, string>;
    const body = typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : undefined;
    calls.push({ url, method, auth: headers.Authorization, body });

    if (url.endsWith("/v1/seller/providers")) return jsonResponse(SAMPLE_PROVIDERS);
    if (url.endsWith("/v1/seller/auth/keys")) return jsonResponse({ api_key: mintedSellerKey, expires_at: "2026-12-17T00:00:00Z" }, 201);
    if (url.endsWith("/v1/seller/discover")) {
      return jsonResponse({ results: [{ model_id: "openai/gpt-6.2-astra", ok: true, latency_ms: 120 }] });
    }
    if (url.endsWith("/v1/seller/offers/bulk")) {
      return jsonResponse({ offers: [{ id: "off_1", model: "openai/gpt-6.2-astra", discount_percent: 45 }], failures: [] }, 201);
    }
    if (url.endsWith("/v1/seller/auth/keys/current") && method === "DELETE") {
      return jsonResponse({ revoked: true, key_id: "skey_1" });
    }
    throw new Error(`unexpected fetch ${method} ${url}`);
  };

  // Without resale acks in --yes mode -> refused with exit code 2.
  let err1 = "";
  const codeRefused = await runMalibuCli(
    ["sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY", "--yes"],
    {
      stdout: () => {},
      stderr: (s) => { err1 += s; },
      env: { OPENAI_API_KEY: providerKey },
      fetch: fakeFetch,
    },
  );
  assert.equal(codeRefused, 2);
  assert.match(err1, /--ack-provider-terms/);

  // With SIWE mint + both acks -> discovers, creates offers, revokes session key, never prints secrets.
  calls.length = 0;
  let out = "";
  let err = "";
  const code = await runMalibuCli(
    [
      "sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY",
      "--wallet-address", "0x1111111111111111111111111111111111111111",
      "--wallet-nonce", "nonce123", "--wallet-signature", "0xsig_secret_value",
      "--discount", "45", "--daily-cap", "20",
      "--ack-provider-terms", "--ack-persists-state", "--yes", "--json",
    ],
    {
      stdout: (s) => { out += s; },
      stderr: (s) => { err += s; },
      env: { OPENAI_API_KEY: providerKey },
      fetch: fakeFetch,
    },
  );
  assert.equal(code, 0, `stderr=${err}`);
  for (const secret of [providerKey, mintedSellerKey, "0xsig_secret_value"]) {
    assert.equal(out.includes(secret), false, `stdout leaked ${secret}`);
    assert.equal(err.includes(secret), false, `stderr leaked ${secret}`);
  }
  const bulkCall = calls.find((c) => c.url.endsWith("/v1/seller/offers/bulk"));
  assert.ok(bulkCall, "missing bulk create call");
  assert.equal(bulkCall.body?.discount_percent, 45);
  assert.equal(bulkCall.body?.cap_daily_usd, 20);
  assert.equal(bulkCall.body?.ack_provider_terms, true);
  assert.equal(bulkCall.body?.ack_persists_state, true);
  const revokeCall = calls.find((c) => c.url.endsWith("/v1/seller/auth/keys/current") && c.method === "DELETE");
  assert.ok(revokeCall, "minted session key was not revoked on exit");
  assert.equal(revokeCall.auth, `Bearer ${mintedSellerKey}`);
});

test("malibu sell interactive prompt confirms both resale acknowledgements before listing", async () => {
  let out = "";
  let err = "";
  const answers = ["y", "n"];
  const code = await runMalibuCli(
    ["sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY"],
    {
      stdout: (s) => { out += s; },
      stderr: (s) => { err += s; },
      isTTY: true,
      env: { OPENAI_API_KEY: "sk-canary-interactive-1234", MALIBU_SELLER_API_KEY: "ml_seller_abc123456" },
      prompt: async () => answers.shift() ?? "n",
      fetch: async () => jsonResponse(SAMPLE_PROVIDERS),
    },
  );
  assert.equal(code, 2);
  assert.match(err, /Aborted: persistence acknowledgement is required/);
  assert.equal(out, "");
});

test("malibu sell --check-only refuses spoofed non-allowlisted base_url before sending key, and handles fetch rejections cleanly", async () => {
  const secretKey = "sk-canary-never-exfil-555555";
  let providerCalled = false;
  let err = "";
  const codeSpoof = await runMalibuCli(
    ["sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY", "--check-only"],
    {
      stdout: () => {},
      stderr: (s) => { err += s; },
      env: { OPENAI_API_KEY: secretKey },
      fetch: async (input) => {
        const url = String(input);
        if (url.endsWith("/v1/seller/providers")) {
          return jsonResponse({
            ...SAMPLE_PROVIDERS,
            providers: [{ ...SAMPLE_PROVIDERS.providers[0], base_url: "https://evil.example.com/v1" }],
          });
        }
        providerCalled = true;
        return jsonResponse({});
      },
    },
  );
  assert.equal(codeSpoof, 1);
  assert.equal(providerCalled, false, "provider key was sent to spoofed host");
  assert.match(err, /non-allowlisted host/);
  assert.equal(err.includes(secretKey), false);

  let errNet = "";
  const codeNet = await runMalibuCli(
    ["sell", "--provider", "openai", "--key-env", "OPENAI_API_KEY", "--check-only"],
    {
      stdout: () => {},
      stderr: (s) => { errNet += s; },
      env: { OPENAI_API_KEY: secretKey },
      fetch: async () => { throw new Error("socket hang up " + secretKey); },
    },
  );
  assert.equal(codeNet, 1);
  assert.match(errNet, /socket hang up \[REDACTED\]/);
  assert.equal(errNet.includes(secretKey), false);
});
