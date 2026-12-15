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
  estimateOpenFeeWei,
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

test("checkSpendableBalance also reserves the estimated open fee", () => {
  const ONE = 1_000_000_000_000_000_000n;
  // 1 FLOP covers 0.3 escrow + 0.1 floor, but not a 0.9 FLOP open fee on top.
  const withoutFee = checkSpendableBalance(ONE, 0.3, 0.1);
  assert.equal(withoutFee.ok, true);
  const withFee = checkSpendableBalance(ONE, 0.3, 0.1, 900_000_000_000_000_000n);
  assert.equal(withFee.ok, false);
  assert.equal(withFee.requiredWei, 1_300_000_000_000_000_000n);
  assert.throws(() => checkSpendableBalance(ONE, 0.3, 0.1, -1n));
});

function feeApi(fees) {
  const tx = {};
  for (const [name, fee] of Object.entries(fees)) {
    const call = () => ({
      paymentInfo: async () => {
        if (fee instanceof Error) throw fee;
        return { partialFee: { toString: () => String(fee) } };
      },
    });
    call.meta = { args: [{ type: { toString: () => "u128" } }] };
    tx[name] = call;
  }
  return { tx: { computeChannel: tx }, createType: () => 0 };
}

test("estimateOpenFeeWei takes the worst open variant plus 20% margin and fails closed on any gap", async () => {
  const api = feeApi({ openChannel: 900n, openChannelWithOffer: 1000n, openChannelWithProfiledOffer: new Error("boom") });
  const all = feeApi({ openChannel: 900n, openChannelWithOffer: 1000n, openChannelWithProfiledOffer: 950n });
  assert.deepEqual(await estimateOpenFeeWei(all, "5Addr"), { feeWei: 1200n, failed: [] });
  // Any variant failing (it may be the one the SDK signs) fails closed.
  assert.deepEqual(await estimateOpenFeeWei(api, "5Addr"), { feeWei: null, failed: ["openChannelWithProfiledOffer"] });
  // A zero / missing partialFee counts as a failure, not a zero reserve.
  assert.equal((await estimateOpenFeeWei(feeApi({ openChannel: 0n }), "5Addr")).feeWei, null);
  assert.equal((await estimateOpenFeeWei(feeApi({}), "5Addr")).feeWei, null);
  assert.equal((await estimateOpenFeeWei({ tx: {} }, "5Addr")).feeWei, null);
});

test("executeRunnerInput fails closed without opening when the open fee cannot be estimated", async () => {
  let factoryCalled = false;
  const api = {
    ...feeApi({ openChannelWithOffer: new Error("metadata mismatch") }),
    query: {
      system: { account: async () => ({ data: { free: 100_000_000_000_000_000_000n, frozen: 0n } }) },
      transactionPayment: { nextFeeMultiplier: async () => 1_000_000_000_000_000_000n },
    },
  };
  const out = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 0.3,
      balanceFloorFlop: 0.1,
      maxFeeMultiplier: 1.5,
      chat: { messages: [{ role: "user", content: "hello" }] },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      sdk: {
        getFlopNetworkProfile: () => ({ rpc: "wss://testnet.flop.network" }),
        FlopClient: { createWithKeypair: async () => ({ api, disconnect: async () => {} }) },
      },
      runtimeFactory: async () => {
        factoryCalled = true;
        throw new Error("must not open a channel");
      },
    },
  );
  assert.equal(out.ok, false);
  assert.equal(out.code, "fee_too_high");
  assert.match(out.message, /could not be estimated/);
  assert.equal(factoryCalled, false);
});

test("executeRunnerInput refuses to open when balance cannot cover escrow, floor and open fee", async () => {
  let factoryCalled = false;
  const api = {
    ...feeApi({ openChannelWithOffer: 900_000_000_000_000_000n }),
    query: {
      system: { account: async () => ({ data: { free: 1_000_000_000_000_000_000n, frozen: 0n } }) },
      transactionPayment: { nextFeeMultiplier: async () => 1_000_000_000_000_000_000n },
    },
  };
  const out = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 0.3,
      balanceFloorFlop: 0.1,
      maxFeeMultiplier: 1.5,
      chat: { messages: [{ role: "user", content: "hello" }] },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      sdk: {
        getFlopNetworkProfile: () => ({ rpc: "wss://testnet.flop.network" }),
        FlopClient: { createWithKeypair: async () => ({ api, disconnect: async () => {} }) },
      },
      runtimeFactory: async () => {
        factoryCalled = true;
        throw new Error("must not open a channel");
      },
    },
  );
  assert.equal(out.ok, false);
  assert.equal(out.code, "insufficient_balance");
  assert.equal(factoryCalled, false);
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

test("bounded runtime reconciles finalized settlement after notifyMinerClose timeout", async () => {
  const channelId = new Uint8Array(32).fill(0x11);
  const finalRoot = new Uint8Array(32).fill(0x22);
  const measuredRoot = new Uint8Array(32).fill(0x33);
  const agentSig = new Uint8Array(64).fill(0x44);
  const txHex = "0x" + "55".repeat(32);

  const u8aEq = (a, b) => a.length === b.length && a.every((v, i) => v === b[i]);
  let viewBlock = 100n;

  const mockApi = {
    genesisHash: { toU8a: () => new Uint8Array(32) },
    rpc: {
      chain: {
        getBlockHash: async (h) => `hash-${h}`,
        getBlock: async () => ({
          block: {
            extrinsics: [
              {
                hash: { toHex: () => txHex },
                method: {
                  section: "computeChannel",
                  method: "settle",
                  args: [
                    "0x" + "11".repeat(32),
                    "0x" + "22".repeat(32),
                    "42",
                    "0x" + "33".repeat(32),
                    "0x" + "44".repeat(64),
                    { isSome: false },
                  ],
                },
              },
            ],
          },
        }),
      },
    },
    at: async () => ({
      query: {
        system: {
          events: async () => [
            {
              phase: { asApplyExtrinsic: { toNumber: () => 0 } },
              event: {
                section: "computeChannel",
                method: "Settled",
                data: ["0x" + "11".repeat(32), "1000", "0", "42", { isTrue: true }],
              },
            },
          ],
        },
      },
    }),
  };

  const baseClaim = {
    channelId,
    finalRoot,
    aggregateGn: 42n,
    claimedMeasuredRoot: measuredRoot,
    agentReceiptSig: agentSig,
    transcriptRef: null,
  };

  // Case 1: notifyMinerClose times out, but Settled landed asynchronously on-chain.
  const boundedTimeout = await createBoundedDirectRuntime(
    {
      api: mockApi,
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
      closeBudgetMs: 2_000,
      closeDeliveryBudgetMs: 1_000,
      pauseMs: 5,
    },
    {
      computeChannel: { u8aEq },
      chain: {},
      genesisHash: new Uint8Array(32),
      blockMs: 1000n,
      basePerTurn: 1n,
      view: async () => ({
        block: viewBlock++,
        at: {
          query: {
            computeChannel: {
              channels: async () => ({
                isSome: true,
                unwrap: () => ({ openedAt: 95n, sla: { maxDuration: 1200n } }),
              }),
            },
          },
        },
      }),
      notifyMinerClose: async () => {
        throw new Error("cooperative close delivery timed out");
      },
    },
  );

  const reconciled = await boundedTimeout.runtime.close(baseClaim, {}, 100n);
  assert.equal(reconciled.cooperative, true);
  assert.equal(reconciled.txHash, txHex);
  assert.equal(reconciled.minerPaid, 1000n);
  assert.equal(reconciled.aggregateGn, 42n);

  // Case 2: explicit null from notifyMinerClose still yields null for fallback.
  const boundedNull = await createBoundedDirectRuntime(
    {
      api: mockApi,
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
      closeBudgetMs: 2_000,
      closeDeliveryBudgetMs: 1_000,
    },
    {
      computeChannel: { u8aEq },
      chain: {},
      genesisHash: new Uint8Array(32),
      blockMs: 1000n,
      basePerTurn: 1n,
      view: async () => ({
        block: 100n,
        at: {
          query: {
            computeChannel: {
              channels: async () => ({
                isSome: true,
                unwrap: () => ({ openedAt: 95n, sla: { maxDuration: 1200n } }),
              }),
            },
          },
        },
      }),
      notifyMinerClose: async () => null,
    },
  );

  assert.equal(await boundedNull.runtime.close(baseClaim, {}, 100n), null);
});

test("executeRunnerInput halts failover and keeps channel metadata on post-turn settlement error", async () => {
  const channelId = new Uint8Array(32).fill(0xef);
  const mockClient = {
    api: {
      query: {
        system: { account: async () => ({ data: { free: "10000000000000000000", frozen: "0" } }) },
        transactionPayment: { nextFeeMultiplier: async () => "1000000000000000000" },
      },
    },
    disconnect: async () => {},
  };

  const out = await executeRunnerInput(
    {
      network: "testnet",
      rpcUrl: "wss://testnet.flop.network",
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      balanceFloorFLOP: 0.25,
      maxFeeMultiplier: 1.5,
      chat: { model: "qwen/qwen3-14b", messages: [{ role: "user", content: "hi" }] },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      runtimeFactory: async () =>
        createBoundedDirectRuntime(
          {
            api: mockClient.api,
            signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
            miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
            endpoint: "https://miner.example.invalid",
            model: "qwen/qwen3-14b",
            maxFlop: 5_000_000_000_000_000_000n,
          },
          {
            chain: {},
            genesisHash: new Uint8Array(32),
            blockMs: 1000n,
            basePerTurn: 1n,
            snapshot: async () => ({
              block: 100n,
              channel: { state: "Open", openedAt: 95n, maxDuration: 1200n, authoredOpenedAt: 95n },
            }),
          },
        ),
      sdk: {
        getFlopNetworkProfile: () => ({ rpc: "wss://testnet.flop.network" }),
        computeChannel: { ComputeChannelChainClient: class {} },
        FlopClient: { createWithKeypair: async () => mockClient },
        runDirectSession: async (opts, rt) => {
          await rt.snapshot(channelId);
          await opts.onVerified({ gN: 100n }, { channelId });
          throw new Error("RequiredToplocEvidenceMissing");
        },
      },
    },
  );

  assert.equal(out.ok, false);
  assert.equal(out.code, "settlement_failed");
  assert.equal(out.failoverMiner, false);
  assert.equal(out.channel_id, "0x" + "ef".repeat(32));
  assert.equal(out.refundable_after_block, 1295);
});
