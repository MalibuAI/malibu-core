import test from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  BoundedDirectError,
  createBoundedDirectRuntime,
  parseSignedOfferRow,
} from "./bounded_runtime.mjs";
import {
  checkFeeMultiplier,
  checkSpendableBalance,
  classifyRunnerError,
  feeMultiplierToFixedU128,
  flopToWeiBigInt,
  formatHashValue,
  normalizeSessionOutput,
  sanitizeChatPayload,
} from "./lib.mjs";
import { executeRunnerInput } from "./session_runner.mjs";

test("flopToWeiBigInt converts exact decimals without float drift", () => {
  assert.equal(flopToWeiBigInt(5), 5_000_000_000_000_000_000n);
  assert.equal(flopToWeiBigInt("0.25"), 250_000_000_000_000_000n);
  assert.throws(() => flopToWeiBigInt(-1));
});

test("checkSpendableBalance enforces escrow plus safety floor", () => {
  const below = checkSpendableBalance(54_000_000_000_000_000_000n, 5, 50);
  assert.equal(below.ok, false);

  const exact = checkSpendableBalance(55_000_000_000_000_000_000n, 5, 50);
  assert.equal(exact.ok, true);
});

test("checkFeeMultiplier rejects spikes above configured threshold", () => {
  const onePointTwo = 1_200_000_000_000_000_000n;
  const twoPointZero = 2_000_000_000_000_000_000n;
  assert.equal(checkFeeMultiplier(onePointTwo, 1.5).ok, true);
  assert.equal(checkFeeMultiplier(twoPointZero, 1.5).ok, false);
  assert.equal(feeMultiplierToFixedU128(1.5), 1_500_000_000_000_000_000n);
});

test("sanitizeChatPayload strips gateway metadata, sampling overrides, and normalizes developer role", () => {
  const cleaned = sanitizeChatPayload(
    {
      model: "qwen/qwen3-14b",
      messages: [
        { role: "developer", content: "You are concise." },
        { role: "user", content: "Say pong" },
      ],
      max_tokens: 128,
      temperature: 0,
      top_p: 0.9,
      seed: 42,
      presence_penalty: 0.1,
      frequency_penalty: 0.1,
      logit_bias: { 123: -1 },
      store: false,
      prompt_cache_key: "secret-cache-key",
      stream_options: { include_usage: true },
      stream: true,
      tools: [{ type: "function", function: { name: "ping" } }],
    },
    "qwen/qwen3-14b",
    512,
  );
  assert.equal(cleaned.version, "flop.chat-turn.v2");
  assert.equal(cleaned.messages[0].role, "system");
  assert.equal(cleaned.stream, false);
  assert.equal("temperature" in cleaned, false);
  assert.equal("top_p" in cleaned, false);
  assert.equal("seed" in cleaned, false);
  assert.equal("presence_penalty" in cleaned, false);
  assert.equal("frequency_penalty" in cleaned, false);
  assert.equal("logit_bias" in cleaned, false);
  assert.equal("store" in cleaned, false);
  assert.equal("prompt_cache_key" in cleaned, false);
  assert.equal("stream_options" in cleaned, false);
});

test("normalizeSessionOutput aggregates receipt token usage and tool calls", () => {
  assert.equal(formatHashValue(new Uint8Array([0xab, 0x0c])), "0xab0c");
  const normalized = normalizeSessionOutput({
    reply: "",
    channelId: new Uint8Array([0x0a, 0xbc]),
    settleTx: "0xdef",
    receipts: [
      {
        promptTokens: 18,
        completionTokens: 9,
        finishReason: "tool_calls",
        output: {
          content: "",
          tool_calls: [{ id: "call_1", type: "function", function: { name: "ping", arguments: "{}" } }],
        },
      },
    ],
  });
  assert.equal(normalized.ok, true);
  assert.equal(normalized.prompt_tokens, 18);
  assert.equal(normalized.completion_tokens, 9);
  assert.equal(normalized.finish_reason, "tool_calls");
  assert.equal(normalized.tool_calls.length, 1);
  assert.equal(normalized.channel_id, "0x0abc");
});

test("executeRunnerInput enforces balance floor and executes mock direct session cleanly", async () => {
  let disconnected = false;
  const mockClient = {
    api: {
      query: {
        system: {
          account: async () => ({
            data: { free: 60_000_000_000_000_000_000n, frozen: 0n },
          }),
        },
        transactionPayment: {
          nextFeeMultiplier: async () => 1_100_000_000_000_000_000n,
        },
      },
    },
    disconnect: async () => {
      disconnected = true;
    },
  };

  let capturedArgs;
  const okOut = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      balanceFloorFlop: 50,
      maxFeeMultiplier: 1.5,
      maxTokens: 256,
      maxDurationSeconds: 60,
      via: "auto",
      chat: {
        model: "qwen/qwen3-14b",
        messages: [{ role: "user", content: "hello" }],
      },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      sdk: {
        getFlopNetworkProfile: () => ({
          rpc: "wss://testnet.flop.network",
          expectedGenesisHash: "0x1234",
        }),
        flopToRaw: (n) => flopToWeiBigInt(n),
        FlopClient: { createWithKeypair: async () => mockClient },
        runDirectSession: async (args) => {
          capturedArgs = args;
          return {
            reply: "pong",
            channelId: "0x01",
            settleTx: "0x02",
            receipts: [{ promptTokens: 5, completionTokens: 1, finishReason: "stop" }],
          };
        },
      },
    },
  );

  assert.equal(disconnected, true);
  assert.equal(okOut.ok, true);
  assert.equal(okOut.reply, "pong");
  assert.equal(okOut.prompt_tokens, 5);
  assert.equal(okOut.completion_tokens, 1);
  assert.equal(capturedArgs.via, "auto");
  assert.equal(capturedArgs.messages, undefined);
  assert.equal(capturedArgs.maxDurationSeconds, 60);
  assert.equal(capturedArgs.chat.version, "flop.chat-turn.v1");

  const hybridVersions = [];
  let hybridArgs;
  const hybridOut = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      balanceFloorFlop: 50,
      maxFeeMultiplier: 1.5,
      maxTokens: 256,
      via: "auto",
      chat: {
        model: "qwen/qwen3-14b",
        messages: [{ role: "user", content: "hello" }],
      },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      sdk: {
        getFlopNetworkProfile: () => ({ rpc: "wss://testnet.flop.network" }),
        flopToRaw: (n) => flopToWeiBigInt(n),
        FlopClient: { createWithKeypair: async () => mockClient },
        runDirectSession: async (args) => {
          hybridArgs = args;
          hybridVersions.push(args.chat.version);
          if (args.chat.version === "flop.chat-turn.v1") {
            throw new Error("this model requires a flop.chat-turn.v2 chat turn; nothing was submitted");
          }
          return {
            reply: "v2-pong",
            channelId: new Uint8Array([0x01, 0x02]),
            settleTx: "0x03",
            receipts: [{ promptTokens: 4, completionTokens: 2, finishReason: "stop" }],
          };
        },
      },
    },
  );
  assert.deepEqual(hybridVersions, ["flop.chat-turn.v1", "flop.chat-turn.v2"]);
  assert.equal("maxDurationSeconds" in hybridArgs, false);
  assert.equal(hybridOut.ok, true);
  assert.equal(hybridOut.reply, "v2-pong");
  assert.equal(hybridOut.channel_id, "0x0102");

  // Now check insufficient balance stops with failoverMiner=false.
  mockClient.api.query.system.account = async () => ({
    data: { free: 40_000_000_000_000_000_000n, frozen: 0n },
  });
  const lowBalOut = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      balanceFloorFlop: 50,
      maxFeeMultiplier: 1.5,
      chat: { messages: [{ role: "user", content: "hello" }] },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      sdk: {
        getFlopNetworkProfile: () => ({ rpc: "wss://testnet.flop.network" }),
        FlopClient: { createWithKeypair: async () => mockClient },
        runDirectSession: async () => {
          throw new Error("should not call runDirectSession when balance below floor");
        },
      },
    },
  );
  assert.equal(lowBalOut.ok, false);
  assert.equal(lowBalOut.code, "insufficient_balance");
  assert.equal(lowBalOut.failoverMiner, false);

  const timeoutErr = classifyRunnerError(new Error("request timed out after 30s"));
  assert.equal(timeoutErr.code, "timeout");
  assert.equal(timeoutErr.failoverMiner, true);
});

test("session_runner.mjs executes CLI main when invoked via symlink", () => {
  const runnerPath = path.join(path.dirname(fileURLToPath(import.meta.url)), "session_runner.mjs");
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-runner-link-"));
  const linkPath = path.join(tmpDir, "session_runner.mjs");
  try {
    fs.symlinkSync(runnerPath, linkPath);
    const res = spawnSync(process.execPath, [linkPath], {
      input: "",
      encoding: "utf8",
      timeout: 5000,
    });
    assert.equal(res.status, 1);
    const parsed = JSON.parse(res.stdout.trim());
    assert.equal(parsed.ok, false);
    assert.equal(parsed.code, "turn_failed");
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("parseSignedOfferRow validates and decodes miner /session/offer payload", () => {
  const decoded = parseSignedOfferRow({
    offer: {
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      modelHash: "0x" + "11".repeat(32),
      precision: 2,
      enclaveKey: "0x" + "22".repeat(32),
      minEscrow: "5000000000000000000",
      maxTurns: 1,
      maxDuration: "1200",
      reattestEvery: 1,
      capacityHint: 1,
      expiry: "1200000",
      nonce: "99",
      feeProfile: 1,
      forward: false,
    },
    minerSignature: "0x" + "33".repeat(64),
  });
  assert.equal(decoded.offer.minEscrow, 5_000_000_000_000_000_000n);
  assert.equal(decoded.offer.maxDuration, 1200n);
  assert.equal(decoded.offer.modelHash.length, 32);
  assert.equal(decoded.minerSignature.length, 64);
  assert.throws(() => parseSignedOfferRow({ offer: { miner: "x", modelHash: "bad" }, minerSignature: "0x00" }));
});

test("bounded runtime aborts zero-turn refund wait immediately for miner failover", async () => {
  const channelId = new Uint8Array(32).fill(0xab);
  let openCalls = 0;
  let refundLoops = 0;

  const bounded = await createBoundedDirectRuntime(
    {
      api: { genesisHash: { toU8a: () => new Uint8Array(32) } },
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
      ackTimeoutMs: 25,
      openMaxRetries: 2,
      openRetryDelayMs: 5,
      pauseMs: 5,
    },
    {
      chain: {},
      genesisHash: new Uint8Array(32),
      blockMs: 1000n,
      basePerTurn: 1n,
      snapshot: async () => ({
        block: 100n,
        channel: {
          state: "Open",
          openedAt: 95n,
          maxDuration: 3600n,
          authoredOpenedAt: 95n,
        },
      }),
      info: async () => ({ isReady: true }),
      open: async () => {
        openCalls++;
        throw new Error("miner rejected open (HTTP 503): unprofitable");
      },
    },
  );

  // Mirror runDirectSession()'s catch -> await refund() loop on 0 verified turns.
  const t0 = Date.now();
  let capturedErr;
  try {
    await bounded.runtime.info(channelId, {});
    await bounded.runtime.open(channelId, {});
  } catch (openErr) {
    try {
      for (;;) {
        refundLoops++;
        const snap = await bounded.runtime.snapshot(channelId);
        if (snap.channel.state === "Open" && snap.block > snap.channel.openedAt + snap.channel.maxDuration) {
          break;
        }
        await bounded.runtime.pause();
      }
    } catch (refundErr) {
      capturedErr = new AggregateError([openErr, refundErr], "session and recovery errors");
    }
  }
  const elapsed = Date.now() - t0;
  assert.equal(openCalls, 3); // 1 initial attempt + 2 bounded retries
  assert.equal(refundLoops, 1); // exits immediately on first snapshot inside refund()
  assert.ok(elapsed < 1000, `expected fast failover, took ${elapsed}ms`);

  const classified = classifyRunnerError(capturedErr, bounded.getDeferredRefund());
  assert.equal(classified.ok, false);
  assert.equal(classified.code, "miner_rejected");
  assert.equal(classified.failoverMiner, true);
  assert.equal(classified.channel_id, "0x" + "ab".repeat(32));
  assert.equal(classified.refundable_after_block, 3695);
});

test("bounded runtime times out stalled PendingAck cleanly with channel metadata", async () => {
  const channelId = new Uint8Array(32).fill(0xcd);
  const bounded = await createBoundedDirectRuntime(
    {
      api: { genesisHash: { toU8a: () => new Uint8Array(32) } },
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
      ackTimeoutMs: 25,
      pauseMs: 10,
    },
    {
      chain: {},
      genesisHash: new Uint8Array(32),
      blockMs: 1000n,
      basePerTurn: 1n,
      snapshot: async () => ({
        block: 210n,
        channel: {
          state: "PendingAck",
          openedAt: 200n,
          maxDuration: 3600n,
          authoredOpenedAt: 200n,
        },
      }),
    },
  );

  let thrown;
  try {
    for (let i = 0; i < 20; i++) {
      await bounded.runtime.snapshot(channelId);
      await bounded.runtime.pause();
    }
  } catch (err) {
    thrown = err;
  }
  assert.ok(thrown instanceof BoundedDirectError);
  const out = classifyRunnerError(thrown, bounded.getDeferredRefund());
  assert.equal(out.code, "miner_rejected");
  assert.equal(out.failoverMiner, true);
  assert.equal(out.channel_id, "0x" + "cd".repeat(32));
  assert.equal(out.refundable_after_block, 800);
});
