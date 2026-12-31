import test from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import {
  BoundedDirectError,
  connectCompatibleFlopClient,
  createBoundedDirectRuntime,
  parseSignedOfferRow,
  wrapComputeChannelTx,
} from "./bounded_runtime.mjs";
import { createPoolWorker, resolveModelIdentity } from "./pool_worker.mjs";
import {
  checkFeeMultiplier,
  checkSpendableBalance,
  classifyRunnerError,
  estimateOpenFeeWei,
  feeMultiplierToFixedU128,
  flopToWeiBigInt,
  formatHashValue,
  normalizeHex32,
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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
  assert.equal(decoded.offer.forward, false);
  const undefRow = { offer: { ...decoded.offer, modelHash: "0x" + "11".repeat(32), enclaveKey: "0x" + "22".repeat(32), minEscrow: "1", maxDuration: "1", expiry: "1", nonce: "1" }, minerSignature: "0x" + "33".repeat(64) };
  delete undefRow.offer.forward;
  assert.equal(parseSignedOfferRow(undefRow).offer.forward, undefined);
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
    await bounded.runtime.info(channelId, {}, new Uint8Array(32).fill(0x42));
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
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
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

test("estimateOpenFeeWei includes forceOpen and fails closed if forceOpen fails", async () => {
  const withWorstForceOpen = feeApi({
    openChannel: 900n,
    forceOpen: 1500n,
    openChannelWithOffer: 1000n,
    openChannelWithProfiledOffer: 950n,
  });
  assert.deepEqual(await estimateOpenFeeWei(withWorstForceOpen, "5Addr"), { feeWei: 1800n, failed: [] });

  const failingForceOpen = feeApi({
    openChannel: 900n,
    forceOpen: new Error("forceOpen failed"),
    openChannelWithOffer: 1000n,
  });
  assert.deepEqual(await estimateOpenFeeWei(failingForceOpen, "5Addr"), { feeWei: null, failed: ["forceOpen"] });
});

test("normalizeSessionOutput extracts result.settlement.aggregateGn for bigint, string, and number", () => {
  assert.equal(
    normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: 123456n } }).flop_gn,
    123456,
  );
  assert.equal(
    normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: "789" } }).flop_gn,
    789,
  );
  assert.equal(
    normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: 42 } }).flop_gn,
    42,
  );
  assert.equal(
    "flop_gn" in normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: 0n } }),
    false,
  );
  assert.equal(
    "flop_gn" in normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: "   " } }),
    false,
  );
  assert.equal(
    "flop_gn" in normalizeSessionOutput({ reply: "ok", settlement: { aggregateGn: "not-a-number" } }),
    false,
  );
  assert.equal(
    normalizeSessionOutput({
      reply: "ok",
      receipts: [{ gN: 0, gn: 99 }],
      settlement: { aggregateGn: 555n },
    }).flop_gn,
    99,
  );
});

test("bounded runtime forwards x-flop-session-key across info, transport, open, close and rejects invalid enclaveKey", async () => {
  const channelId = new Uint8Array(32).fill(0x21);
  const enclaveKey = new Uint8Array(32).fill(0x42);
  const expectedRouteKey = "0x" + "42".repeat(32);
  const key = { publicKey: new Uint8Array(32).fill(0x13), sign: () => new Uint8Array(64).fill(0x77) };
  const u8aEq = (a, b) => a.length === b.length && a.every((v, i) => v === b[i]);

  const seen = {
    probeHeaders: null,
    infoHeaders: null,
    transportOptions: null,
    openHeaders: null,
    closeHeaders: null,
  };

  class MockHttpSessionTransport {
    constructor(_endpoint, _timeout, opts) {
      seen.transportOptions = opts;
    }
    bind() {}
  }

  const bounded = await createBoundedDirectRuntime(
    {
      api: { genesisHash: { toU8a: () => new Uint8Array(32) } },
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
      closeBudgetMs: 2_000,
      closeDeliveryBudgetMs: 1_000,
    },
    {
      computeChannel: {
        u8aEq,
        sessionRouteKey: (ek) => {
          if (!(ek instanceof Uint8Array) || ek.length !== 32) {
            throw new TypeError("the miner session key (enclaveKey) must be a 32-byte Uint8Array");
          }
          return "0x" + Array.from(ek, (b) => b.toString(16).padStart(2, "0")).join("");
        },
        signSessionRequest: (_k, _id, _m, _p, _b, ch) => ({ "x-flop-challenge": ch }),
        fetchMinerSessionInfo: async (_url, headers) => {
          seen.infoHeaders = headers;
          return { isReady: true };
        },
        HttpSessionTransport: MockHttpSessionTransport,
        notifyMinerOpen: async (_url, _id, _pk, headers) => {
          seen.openHeaders = headers;
        },
        notifyMinerClose: async (_url, _claim, headers) => {
          seen.closeHeaders = headers;
          return null;
        },
      },
      fetch: async (_url, opts) => {
        seen.probeHeaders = opts.headers;
        return {
          headers: { get: (name) => (name === "x-flop-session-challenge" ? "chal-1" : null) },
          body: { cancel: async () => {} },
        };
      },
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
    },
  );

  // Missing, hex-string, and wrong-length keys must throw TypeError before any fetch.
  await assert.rejects(() => bounded.runtime.info(channelId, key, undefined), TypeError);
  await assert.rejects(() => bounded.runtime.info(channelId, key, expectedRouteKey), TypeError);
  await assert.rejects(() => bounded.runtime.info(channelId, key, new Uint8Array(31)), TypeError);
  assert.equal(seen.probeHeaders, null);

  await bounded.runtime.info(channelId, key, enclaveKey);
  bounded.runtime.transport(channelId, key);
  await bounded.runtime.open(channelId, key);
  await bounded.runtime.close(
    {
      channelId,
      finalRoot: new Uint8Array(32),
      aggregateGn: 1n,
      claimedMeasuredRoot: new Uint8Array(32),
      agentReceiptSig: new Uint8Array(64),
      transcriptRef: null,
    },
    key,
    100n,
  );

  assert.equal(seen.probeHeaders["x-flop-session-key"], expectedRouteKey);
  assert.equal(seen.infoHeaders["x-flop-session-key"], expectedRouteKey);
  assert.equal(seen.infoHeaders["x-flop-challenge"], "chal-1");
  assert.equal(seen.transportOptions.headers["x-flop-session-key"], expectedRouteKey);
  assert.equal(seen.openHeaders["x-flop-session-key"], expectedRouteKey);
  assert.equal(seen.closeHeaders["x-flop-session-key"], expectedRouteKey);

  // Route headers are scoped per channel and fail loudly when info() was not called for that channel.
  const otherChannel = new Uint8Array(32).fill(0x98);
  assert.throws(() => bounded.runtime.transport(otherChannel, key), /missing x-flop-session-key/);
  await assert.rejects(() => bounded.runtime.open(otherChannel, key), /missing x-flop-session-key/);

  // deps.info still validates malformed enclaveKey when provided.
  const boundedMockInfo = await createBoundedDirectRuntime(
    {
      api: { genesisHash: { toU8a: () => new Uint8Array(32) } },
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
      info: async () => ({ isReady: true }),
    },
  );
  await assert.rejects(() => boundedMockInfo.runtime.info(channelId, key, expectedRouteKey), TypeError);
  await assert.rejects(() => boundedMockInfo.runtime.info(channelId, key, undefined), TypeError);

  // Non-deps mode fails closed if cc.sessionRouteKey is missing from the SDK.
  const boundedNoHelper = await createBoundedDirectRuntime(
    {
      api: { genesisHash: { toU8a: () => new Uint8Array(32) } },
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" },
      miner: "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 5_000_000_000_000_000_000n,
    },
    { computeChannel: {}, chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await assert.rejects(
    () => boundedNoHelper.runtime.info(channelId, key, enclaveKey),
    /sessionRouteKey is required/,
  );
});

test("bounded runtime unwraps utility.forceBatch, batch, and batchAll in close()", async () => {
  const channelId = new Uint8Array(32).fill(0x11);
  const otherChannelId = new Uint8Array(32).fill(0x99);
  const finalRoot = new Uint8Array(32).fill(0x22);
  const measuredRoot = new Uint8Array(32).fill(0x33);
  const agentSig = new Uint8Array(64).fill(0x44);
  const batchTxHex = "0x" + "aa".repeat(32);
  const u8aEq = (a, b) => a.length === b.length && a.every((v, i) => v === b[i]);

  const baseClaim = {
    channelId,
    finalRoot,
    aggregateGn: 42n,
    claimedMeasuredRoot: measuredRoot,
    agentReceiptSig: agentSig,
    transcriptRef: null,
  };

  for (const batchMethod of ["forceBatch", "batch", "batchAll"]) {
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
                  hash: { toHex: () => batchTxHex },
                  method: {
                    section: "utility",
                    method: batchMethod,
                    args: [
                      [
                        {
                          section: "computeChannel",
                          method: "settle",
                          args: [
                            "0x" + "99".repeat(32),
                            "0x" + "00".repeat(32),
                            "1",
                            "0x" + "00".repeat(32),
                            "0x" + "00".repeat(64),
                            { isSome: false },
                          ],
                        },
                        {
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
                      ],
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
                  data: ["0x" + "99".repeat(32), "500", "0", "1", { isTrue: true }],
                },
              },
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

    const bounded = await createBoundedDirectRuntime(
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
        notifyMinerClose: async () => ({ txHash: batchTxHex }),
      },
    );

    const settled = await bounded.runtime.close(baseClaim, {}, 100n);
    assert.equal(settled.cooperative, true);
    assert.equal(settled.txHash, batchTxHex, `${batchMethod} should match outer batch txHash`);
    assert.equal(settled.aggregateGn, 42n);
    assert.ok(!u8aEq(otherChannelId, channelId));
  }

  // Negative batch cases: no matching settle, mismatched aggregateGn, depth > 4, duplicate settle for same channel.
  const makeSettleCall = (chHex, agg = "42") => ({
    section: "computeChannel",
    method: "settle",
    args: [
      chHex,
      "0x" + "22".repeat(32),
      agg,
      "0x" + "33".repeat(32),
      "0x" + "44".repeat(64),
      { isSome: false },
    ],
  });
  const wrapDepth = (call, depth) => {
    let cur = call;
    for (let i = 0; i < depth; i++) {
      cur = { section: "utility", method: "batch", args: [[cur]] };
    }
    return cur;
  };
  const negativeCases = [
    {
      name: "no matching settle",
      method: { section: "utility", method: "forceBatch", args: [[makeSettleCall("0x" + "99".repeat(32))]] },
    },
    {
      name: "mismatched aggregateGn",
      method: { section: "utility", method: "forceBatch", args: [[makeSettleCall("0x" + "11".repeat(32), "99")]] },
    },
    {
      name: "nested deeper than depth 4",
      method: wrapDepth(makeSettleCall("0x" + "11".repeat(32)), 5),
    },
    {
      name: "duplicate settles for same channel",
      method: {
        section: "utility",
        method: "batchAll",
        args: [[makeSettleCall("0x" + "11".repeat(32), "42"), makeSettleCall("0x" + "11".repeat(32), "99")]],
      },
    },
    {
      name: "mismatched finalRoot in batch",
      method: {
        section: "utility",
        method: "forceBatch",
        args: [[{
          section: "computeChannel",
          method: "settle",
          args: [
            "0x" + "11".repeat(32),
            "0x" + "ff".repeat(32),
            "42",
            "0x" + "33".repeat(32),
            "0x" + "44".repeat(64),
            { isSome: false },
          ],
        }]],
      },
    },
  ];
  for (const tc of negativeCases) {
    let viewBlock = 100n;
    const negApi = {
      genesisHash: { toU8a: () => new Uint8Array(32) },
      rpc: {
        chain: {
          getBlockHash: async (h) => `hash-${h}`,
          getBlock: async () => ({
            block: {
              extrinsics: [{ hash: { toHex: () => batchTxHex }, method: tc.method }],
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
                  data: ["0x" + "99".repeat(32), "500", "0", "1", { isTrue: true }],
                },
              },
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
    const boundedNeg = await createBoundedDirectRuntime(
      {
        api: negApi,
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
        notifyMinerClose: async () => ({ txHash: batchTxHex }),
      },
    );
    await assert.rejects(
      () => boundedNeg.runtime.close(baseClaim, {}, 100n),
      (err) => {
        assert.equal(err.code, "RECONCILIATION_UNKNOWN", tc.name);
        const scanErr = err.errors?.[0];
        assert.ok(!(scanErr instanceof TypeError), `${tc.name} must not throw TypeError`);
        assert.match(scanErr?.message ?? "", /does not match the verified claim/, tc.name);
        return true;
      },
    );
  }
});

test("bounded runtime wraps computeChannel tx with dynamic priority tip and mortal era", async () => {
  const methods = [
    "forceOpen",
    "openChannel",
    "openChannelWithOffer",
    "openChannelWithProfiledOffer",
    "topUpEscrow",
    "expireForceOpen",
    "timeout",
    "forceSettle",
    "finalize",
  ];
  const makeApi = ({ multiplier, finalized, best, refTime }) => {
    const captured = [];
    const pallet = {};
    for (const name of methods) {
      const fn = () => ({
        paymentInfo: async () => ({ weight: { refTime: { toString: () => String(refTime) } } }),
        signAndSend: async (_account, optsOrCb, maybeCb) => {
          captured.push({ method: name, opts: typeof optsOrCb === "object" ? optsOrCb : undefined, cb: typeof optsOrCb === "function" ? optsOrCb : maybeCb });
          return () => {};
        },
      });
      fn.meta = { args: [{ name: "arg0" }] };
      pallet[name] = fn;
    }
    return {
      captured,
      api: {
        genesisHash: { toU8a: () => new Uint8Array(32) },
        tx: { computeChannel: pallet },
        query: {
          transactionPayment: {
            nextFeeMultiplier: async () => ({ toString: () => String(multiplier) }),
          },
        },
        rpc: {
          chain: {
            getFinalizedHead: async () => "0xfinhash",
            getHeader: async (hash) => ({ number: { toString: () => String(hash ? finalized : best) } }),
          },
          system: {
            accountNextIndex: async () => ({ toNumber: () => 7 }),
          },
        },
      },
    };
  };

  // <10x fee multiplier -> tip 0n, era 32
  const low = makeApi({ multiplier: 5n * 10n ** 18n, finalized: 100n, best: 110n, refTime: 10_000_000_000n });
  await createBoundedDirectRuntime(
    {
      api: low.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  assert.deepEqual(low.api.tx.computeChannel.openChannelWithOffer.meta, { args: [{ name: "arg0" }] });
  const cb = () => {};
  await low.api.tx.computeChannel.openChannelWithOffer("x").signAndSend({ address: "5Addr" }, cb);
  assert.deepEqual(low.captured[0].opts, { tip: 0n, era: 32, blockHash: "0xfinhash", nonce: 7 });
  assert.equal(low.captured[0].cb, cb);

  // 100x with large refTime -> capped at 0.45 FLOP, era 32
  const capped = makeApi({ multiplier: 100n * 10n ** 18n, finalized: 100n, best: 124n, refTime: 50_000_000_000n });
  await createBoundedDirectRuntime(
    {
      api: capped.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await capped.api.tx.computeChannel.forceOpen("x").signAndSend({ address: "5Addr" }, { signer: "ext" }, cb);
  assert.deepEqual(capped.captured[0].opts, {
    signer: "ext",
    tip: 450_000_000_000_000_000n,
    era: 32,
    blockHash: "0xfinhash",
    nonce: 7,
  });

  // 100x with finality lag > 24 and small refTime -> recovery methods keep 0.07 FLOP floor, era 64;
  // open/top-up methods under >=50x use 0.24 FLOP floor, while 10x <= mult < 50x keeps 0.07 FLOP floor.
  const lagging = makeApi({ multiplier: 100n * 10n ** 18n, finalized: 100n, best: 125n, refTime: 1_000_000_000n });
  await createBoundedDirectRuntime(
    {
      api: lagging.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await lagging.api.tx.computeChannel.forceSettle("x").signAndSend({ address: "5Addr" });
  assert.deepEqual(lagging.captured[0].opts, {
    tip: 70_000_000_000_000_000n,
    era: 64,
    blockHash: "0xfinhash",
    nonce: 7,
  });
  await lagging.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" });
  assert.equal(lagging.captured[1].opts.tip, 70_000_000_000_000_000n);
  await lagging.api.tx.computeChannel.openChannelWithOffer("x").signAndSend({ address: "5Addr" });
  assert.equal(lagging.captured[2].opts.tip, 240_000_000_000_000_000n);
  await lagging.api.tx.computeChannel.topUpEscrow("x", 1n).signAndSend({ address: "5Addr" });
  assert.equal(lagging.captured[3].opts.tip, 240_000_000_000_000_000n);

  // Exact 50x boundary on open method uses 0.24 FLOP floor, whereas <50x (>=10x) keeps 0.07 FLOP floor.
  const exact50x = makeApi({ multiplier: 50n * 10n ** 18n, finalized: 100n, best: 102n, refTime: 1_000_000_000n });
  await createBoundedDirectRuntime(
    {
      api: exact50x.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await exact50x.api.tx.computeChannel.openChannel("x").signAndSend({ address: "5Addr" });
  assert.equal(exact50x.captured[0].opts.tip, 240_000_000_000_000_000n);
  await exact50x.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" });
  assert.equal(exact50x.captured[1].opts.tip, 70_000_000_000_000_000n);

  const sub50x = makeApi({
    multiplier: 50n * 10n ** 18n - 1n,
    finalized: 100n,
    best: 102n,
    refTime: 1_000_000_000n,
  });
  await createBoundedDirectRuntime(
    {
      api: sub50x.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await sub50x.api.tx.computeChannel.openChannelWithOffer("x").signAndSend({ address: "5Addr" });
  assert.equal(sub50x.captured[0].opts.tip, 70_000_000_000_000_000n);

  // 100x with mid refTime (10e9) -> exact formula ((2^64 - 1) / 75) + 0.015 FLOP
  const mid = makeApi({ multiplier: 100n * 10n ** 18n, finalized: 100n, best: 102n, refTime: 10_000_000_000n });
  await createBoundedDirectRuntime(
    {
      api: mid.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await mid.api.tx.computeChannel.finalize("x").signAndSend({ address: "5Addr" });
  const expectedMidTip = ((1n << 64n) - 1n) / 75n + 15_000_000_000_000_000n;
  assert.equal(mid.captured[0].opts.tip, expectedMidTip);
  assert.equal(mid.captured[0].opts.era, 32);

  // Safe when query.transactionPayment is omitted
  const noPayment = makeApi({ multiplier: 0n, finalized: 100n, best: 105n, refTime: 0n });
  delete noPayment.api.query.transactionPayment;
  await createBoundedDirectRuntime(
    {
      api: noPayment.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await noPayment.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" });
  assert.deepEqual(noPayment.captured[0].opts, { tip: 0n, era: 32, blockHash: "0xfinhash", nonce: 7 });

  // Caller-supplied options win over wrapper defaults.
  await mid.api.tx.computeChannel
    .finalize("x")
    .signAndSend({ address: "5Addr" }, { tip: 123n, era: 16, blockHash: "0xcustom", nonce: 99 });
  assert.deepEqual(mid.captured[1].opts, { tip: 123n, era: 16, blockHash: "0xcustom", nonce: 99 });

  // paymentInfo failure under >=10x congestion falls back to method- and multiplier-aware floor tip
  // (0.24 FLOP for open methods at >=50x; 0.07 FLOP for recovery methods or <50x multipliers).
  const failingInfo = makeApi({ multiplier: 100n * 10n ** 18n, finalized: 100n, best: 102n, refTime: 0n });
  for (const failingMethod of ["openChannel", "timeout"]) {
    const origFn = failingInfo.api.tx.computeChannel[failingMethod];
    failingInfo.api.tx.computeChannel[failingMethod] = () => {
      const tx = origFn();
      tx.paymentInfo = async () => {
        throw new Error("rpc timeout");
      };
      return tx;
    };
  }
  await createBoundedDirectRuntime(
    {
      api: failingInfo.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await failingInfo.api.tx.computeChannel.openChannel("x").signAndSend({ address: "5Addr" });
  assert.equal(failingInfo.captured[0].opts.tip, 240_000_000_000_000_000n);
  await failingInfo.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" });
  assert.equal(failingInfo.captured[1].opts.tip, 70_000_000_000_000_000n);

  const failingInfoModerate = makeApi({ multiplier: 25n * 10n ** 18n, finalized: 100n, best: 102n, refTime: 0n });
  const origModOpen = failingInfoModerate.api.tx.computeChannel.openChannel;
  failingInfoModerate.api.tx.computeChannel.openChannel = () => {
    const tx = origModOpen();
    tx.paymentInfo = async () => {
      throw new Error("rpc timeout");
    };
    return tx;
  };
  await createBoundedDirectRuntime(
    {
      api: failingInfoModerate.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await failingInfoModerate.api.tx.computeChannel.openChannel("x").signAndSend({ address: "5Addr" });
  assert.equal(failingInfoModerate.captured[0].opts.tip, 70_000_000_000_000_000n);

  // nextFeeMultiplier failure does not abort time-critical recovery submission.
  const failingMult = makeApi({ multiplier: 0n, finalized: 100n, best: 105n, refTime: 0n });
  failingMult.api.query.transactionPayment.nextFeeMultiplier = async () => {
    throw new Error("multiplier unavailable");
  };
  await createBoundedDirectRuntime(
    {
      api: failingMult.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await failingMult.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" });
  assert.deepEqual(failingMult.captured[0].opts, {
    tip: 70_000_000_000_000_000n,
    era: 32,
    blockHash: "0xfinhash",
    nonce: 7,
  });

  // Preflight RPC failure on recovery falls back to floor tip with caller options.
  const failingRpc = makeApi({ multiplier: 0n, finalized: 100n, best: 105n, refTime: 0n });
  failingRpc.api.rpc.chain.getFinalizedHead = async () => {
    throw new Error("rpc disconnected");
  };
  await createBoundedDirectRuntime(
    {
      api: failingRpc.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await failingRpc.api.tx.computeChannel.finalize("x").signAndSend({ address: "5Addr" }, { signer: "ext" });
  assert.deepEqual(failingRpc.captured[0].opts, { tip: 70_000_000_000_000_000n, signer: "ext" });

  // Preflight RPC failure on an open extrinsic fails closed instead of sending immortal/untipped.
  await assert.rejects(
    () => failingRpc.api.tx.computeChannel.openChannel("x").signAndSend({ address: "5Addr" }),
    /rpc disconnected/,
  );
  assert.equal(failingRpc.captured.length, 1);

  // Malformed header during recovery preflight must not leave partial blockHash/era/nonce defaults.
  const badHeader = makeApi({ multiplier: 0n, finalized: 100n, best: 105n, refTime: 0n });
  badHeader.api.rpc.chain.getHeader = async () => ({ number: { toString: () => "not-a-number" } });
  await createBoundedDirectRuntime(
    {
      api: badHeader.api,
      signer: { address: "5Addr" },
      miner: "5Miner",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      maxFlop: 10n ** 18n,
    },
    { chain: {}, genesisHash: new Uint8Array(32), blockMs: 1000n, basePerTurn: 1n },
  );
  await badHeader.api.tx.computeChannel.timeout("x").signAndSend({ address: "5Addr" }, { signer: "ext" });
  assert.deepEqual(badHeader.captured[0].opts, { tip: 70_000_000_000_000_000n, signer: "ext" });
});

test("wrapComputeChannelTx signAsync injects dynamic tip under >=10x preserving mortal params and skipping local delegate", async () => {
  const makeSignAsyncApi = ({ multiplier, refTime }) => {
    const calls = [];
    const makeTx = () => ({
      paymentInfo: async () => ({ weight: { refTime: { toString: () => String(refTime) } } }),
      signAndSend: async () => {},
      signAsync: async (account, opts) => {
        calls.push({ account, opts });
        return "0xsigned";
      },
    });
    const api = {
      rpc: {
        chain: {
          getFinalizedHead: async () => "0xfinhash",
          getHeader: async () => ({ number: { toString: () => "100" } }),
        },
        system: { accountNextIndex: async () => 7 },
      },
      query: {
        transactionPayment: { nextFeeMultiplier: async () => multiplier },
      },
      tx: {
        computeChannel: {
          openChannelWithOffer: makeTx,
          openChannelWithProfiledOffer: makeTx,
          topUpEscrow: makeTx,
          timeout: makeTx,
          forceSettle: makeTx,
        },
      },
    };
    return { api, calls };
  };

  // High congestion (>=10x): injects tip while preserving nonce, blockHash, era, signer.
  const high = makeSignAsyncApi({ multiplier: 100n * 10n ** 18n, refTime: 10_000_000_000n });
  wrapComputeChannelTx(high.api, { address: "5Addr" });
  const era64 = { isMortalEra: true, asMortalEra: { period: { toString: () => "64" } } };
  await high.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "12", blockHash: "0xabc", era: era64, signer: "ext" });
  assert.equal(high.calls.length, 1);
  assert.equal(high.calls[0].opts.nonce, "12");
  assert.equal(high.calls[0].opts.blockHash, "0xabc");
  assert.equal(high.calls[0].opts.era, era64);
  assert.equal(high.calls[0].opts.signer, "ext");
  assert.ok(high.calls[0].opts.tip >= 240_000_000_000_000_000n);
  assert.ok(high.calls[0].opts.tip <= 450_000_000_000_000_000n);

  // topUpEscrow also receives tip under >=10x congestion.
  await high.api.tx.computeChannel
    .topUpEscrow("c", 10n)
    .signAsync("5Addr", { nonce: "13", blockHash: "0xdef", era: era64 });
  assert.ok(high.calls[1].opts.tip >= 240_000_000_000_000_000n);

  // >=50x with small refTime floors open methods at 0.24 FLOP and recovery methods at 0.07 FLOP.
  const highSmallWeight = makeSignAsyncApi({ multiplier: 50n * 10n ** 18n, refTime: 1_000_000_000n });
  wrapComputeChannelTx(highSmallWeight.api, { address: "5Addr" });
  await highSmallWeight.api.tx.computeChannel
    .openChannelWithProfiledOffer("x")
    .signAsync("5Addr", { nonce: "21", blockHash: "0xaaa", era: era64 });
  await highSmallWeight.api.tx.computeChannel
    .timeout("c")
    .signAsync("5Addr", { nonce: "22", blockHash: "0xbbb", era: era64 });
  await highSmallWeight.api.tx.computeChannel
    .forceSettle("c")
    .signAsync("5Addr", { nonce: "23", blockHash: "0xccc", era: era64 });
  assert.equal(highSmallWeight.calls[0].opts.tip, 240_000_000_000_000_000n);
  assert.equal(highSmallWeight.calls[1].opts.tip, 70_000_000_000_000_000n);
  assert.equal(highSmallWeight.calls[2].opts.tip, 70_000_000_000_000_000n);

  // 10x <= multiplier < 50x with small refTime keeps 0.07 FLOP floor even on open methods.
  const moderateSmallWeight = makeSignAsyncApi({ multiplier: 25n * 10n ** 18n, refTime: 1_000_000_000n });
  wrapComputeChannelTx(moderateSmallWeight.api, { address: "5Addr" });
  await moderateSmallWeight.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "24", blockHash: "0xddd", era: era64 });
  assert.equal(moderateSmallWeight.calls[0].opts.tip, 70_000_000_000_000_000n);

  // Local delegate mode (32-block era) is never altered.
  const era32 = { isMortalEra: true, asMortalEra: { period: { toString: () => "32" } } };
  await high.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "14", blockHash: "0x123", era: era32 });
  assert.equal(high.calls[2].opts.tip, undefined);

  // Explicit caller tip is preserved verbatim.
  await high.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "15", blockHash: "0x456", era: era64, tip: 42n });
  assert.equal(high.calls[3].opts.tip, 42n);

  // Low fee multiplier (<10x) leaves options unchanged.
  const low = makeSignAsyncApi({ multiplier: 1_500_000_000_000_000_000n, refTime: 10_000_000_000n });
  wrapComputeChannelTx(low.api, { address: "5Addr" });
  const lowOpts = { nonce: "1", blockHash: "0x001", era: era64 };
  await low.api.tx.computeChannel.openChannelWithOffer("x").signAsync("5Addr", lowOpts);
  assert.equal(low.calls[0].opts.tip, undefined);
});

test("wrapComputeChannelTx signAsync adapts mortal era (16/32/64) under >=10x congestion", async () => {
  const makeAdaptiveApi = ({ multiplier, refTime, birth, best, getHeaderError }) => {
    const calls = [];
    const createdTypes = [];
    const makeTx = () => ({
      paymentInfo: async () => ({ weight: { refTime: { toString: () => String(refTime) } } }),
      signAndSend: async () => {},
      signAsync: async (account, opts) => {
        calls.push({ account, opts });
        return "0xsigned";
      },
    });
    const api = {
      registry: {
        createType: (type, value) => {
          const obj = { type, value };
          createdTypes.push(obj);
          return obj;
        },
      },
      rpc: {
        chain: {
          getFinalizedHead: async () => "0xfinhash",
          getHeader: async (hash) => {
            if (getHeaderError) throw getHeaderError;
            const n = hash ? birth : best;
            return { number: { toString: () => String(n) } };
          },
        },
        system: { accountNextIndex: async () => 7 },
      },
      query: {
        transactionPayment: { nextFeeMultiplier: async () => multiplier },
      },
      tx: {
        computeChannel: {
          openChannelWithOffer: makeTx,
          timeout: makeTx,
        },
      },
    };
    return { api, calls, createdTypes };
  };

  const era64 = { isMortalEra: true, asMortalEra: { period: { toString: () => "64" } } };
  const highMult = 100n * 10n ** 18n;
  const lowMult = 1_500_000_000_000_000_000n;

  // lag = 2 (birth=100, best=102, 100x, era64, no external signer) -> period 16 + tip injected.
  const short = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: 102 });
  wrapComputeChannelTx(short.api, { address: "5Addr" });
  await short.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "1", blockHash: "0xbirth", era: era64 });
  assert.deepEqual(short.createdTypes, [{ type: "ExtrinsicEra", value: { current: 100, period: 16 } }]);
  assert.deepEqual(short.calls[0].opts.era, { type: "ExtrinsicEra", value: { current: 100, period: 16 } });
  assert.equal(short.calls[0].opts.nonce, "1");
  assert.equal(short.calls[0].opts.blockHash, "0xbirth");
  assert.ok(short.calls[0].opts.tip >= 70_000_000_000_000_000n);

  // lag = 6 (birth=100, best=106, 100x, era64) -> still period 16 (SHORT_ERA_MAX_LAG = 6n) + tip injected.
  const shortBoundary = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: 106 });
  wrapComputeChannelTx(shortBoundary.api, { address: "5Addr" });
  await shortBoundary.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "2a", blockHash: "0xbirth", era: era64 });
  assert.deepEqual(shortBoundary.createdTypes, [{ type: "ExtrinsicEra", value: { current: 100, period: 16 } }]);
  assert.deepEqual(shortBoundary.calls[0].opts.era, { type: "ExtrinsicEra", value: { current: 100, period: 16 } });
  assert.ok(shortBoundary.calls[0].opts.tip >= 240_000_000_000_000_000n);

  // lag = 7..12 (birth=100, best=107 and best=112, 100x, era64) -> period 32 + tip injected.
  for (const bestBlock of [107, 112]) {
    const mid = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: bestBlock });
    wrapComputeChannelTx(mid.api, { address: "5Addr" });
    await mid.api.tx.computeChannel
      .openChannelWithOffer("x")
      .signAsync("5Addr", { nonce: "2", blockHash: "0xbirth", era: era64 });
    assert.deepEqual(mid.createdTypes, [{ type: "ExtrinsicEra", value: { current: 100, period: 32 } }]);
    assert.deepEqual(mid.calls[0].opts.era, { type: "ExtrinsicEra", value: { current: 100, period: 32 } });
    assert.ok(mid.calls[0].opts.tip >= 240_000_000_000_000_000n);
  }

  // lag = 13 and lag = 15 (birth=100, best=113/115, 100x, era64) -> preserves original era64 + tip injected.
  for (const bestBlock of [113, 115]) {
    const wide = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: bestBlock });
    wrapComputeChannelTx(wide.api, { address: "5Addr" });
    await wide.api.tx.computeChannel
      .openChannelWithOffer("x")
      .signAsync("5Addr", { nonce: "3", blockHash: "0xbirth", era: era64 });
    assert.equal(wide.createdTypes.length, 0);
    assert.equal(wide.calls[0].opts.era, era64);
    assert.ok(wide.calls[0].opts.tip >= 240_000_000_000_000_000n);
  }

  // External signer preserves original era64 even at lag = 2.
  const ext = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: 102 });
  wrapComputeChannelTx(ext.api, { address: "5Addr" });
  await ext.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "4", blockHash: "0xbirth", era: era64, signer: "ext" });
  assert.equal(ext.createdTypes.length, 0);
  assert.equal(ext.calls[0].opts.era, era64);
  assert.equal(ext.calls[0].opts.signer, "ext");
  assert.ok(ext.calls[0].opts.tip >= 70_000_000_000_000_000n);

  // < 10x fee multiplier leaves original era64 and omits tip.
  const low = makeAdaptiveApi({ multiplier: lowMult, refTime: 10_000_000_000n, birth: 100, best: 102 });
  wrapComputeChannelTx(low.api, { address: "5Addr" });
  await low.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "5", blockHash: "0xbirth", era: era64 });
  assert.equal(low.createdTypes.length, 0);
  assert.equal(low.calls[0].opts.era, era64);
  assert.equal(low.calls[0].opts.tip, undefined);

  // Non-open method (timeout) preserves original era64 while injecting tip.
  const recovery = makeAdaptiveApi({ multiplier: highMult, refTime: 10_000_000_000n, birth: 100, best: 102 });
  wrapComputeChannelTx(recovery.api, { address: "5Addr" });
  await recovery.api.tx.computeChannel
    .timeout("c")
    .signAsync("5Addr", { nonce: "6", blockHash: "0xbirth", era: era64 });
  assert.equal(recovery.createdTypes.length, 0);
  assert.equal(recovery.calls[0].opts.era, era64);
  assert.ok(recovery.calls[0].opts.tip >= 70_000_000_000_000_000n);

  // getHeader failure preserves original era64 while injecting tip.
  const failed = makeAdaptiveApi({
    multiplier: highMult,
    refTime: 10_000_000_000n,
    birth: 100,
    best: 102,
    getHeaderError: new Error("rpc unavailable"),
  });
  wrapComputeChannelTx(failed.api, { address: "5Addr" });
  await failed.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "7", blockHash: "0xbirth", era: era64 });
  assert.equal(failed.createdTypes.length, 0);
  assert.equal(failed.calls[0].opts.era, era64);
  assert.ok(failed.calls[0].opts.tip >= 70_000_000_000_000_000n);
});

test("pool_worker reuses sessions, rolls over at maxTurns, evicts idle/LRU/failures, and shuts down cleanly", async () => {
  let clock = 1_000;
  let opened = 0;
  let closed = 0;
  let disconnected = false;
  let failNextTurn = false;
  const openConfigs = [];
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-test-"));

  try {
    const fakeSdk = {
      FlopClient: {
        createWithKeypair: async () => ({
          api: {
            genesisHash: { toU8a: () => new Uint8Array(32).fill(1) },
            query: {
              transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
              system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
            },
          },
          disconnect: async () => {
            disconnected = true;
          },
        }),
      },
      computeChannel: {
        LongSession: {
          open: async (cfg) => {
            openConfigs.push(cfg);
            const id = ++opened;
            return {
              turn: async (_env, opts) => {
                if (failNextTurn) {
                  failNextTurn = false;
                  throw new Error("miner rejected turn");
                }
                opts.onText?.(`reply-${id}`);
                return {
                  channelId: `0x${String(id).padStart(64, "0")}`,
                  receipt: { promptTokens: 4, completionTokens: 2, gn: 10, finishReason: "stop" },
                };
              },
              close: async () => {
                closed += 1;
              },
            };
          },
        },
        FileSpendJournal: class FakeJournal {},
        FlopChainSubmitter: class FakeSubmitter {},
      },
    };

    const worker = createPoolWorker({
      sdk: fakeSdk,
      signer: { address: "5Buyer" },
      now: () => clock,
      journalFactory: () => ({}),
      submitterFactory: () => ({}),
      resolveModelIdentity: async (_api, model) => ({
        requestedSlug: model,
        registryModel: model,
        registryVersion: "1",
        modelHash: new Uint8Array(32),
        measuredRoot: new Uint8Array(32),
        decodePolicyHash: new Uint8Array(32),
        precision: 0,
      }),
    });

    const initRes = await worker.handle({
      id: 1,
      op: "init",
      config: {
        network: "local",
        rpcUrl: "ws://127.0.0.1:9944",
        journalDir: tmpDir,
        maxFeeMultiplier: 1.5,
        balanceFloorFlop: 10,
        timeoutSeconds: 15,
        windowSeconds: 1800,
        minOfferWindowSeconds: 600,
        maxLockSeconds: 3600,
        maxChannelFlop: 10,
        budgetFlop: 100,
        idleTtlSeconds: 10,
        maxTurnsPerSession: 2,
        maxSessions: 2,
      },
    });
    assert.equal(initRes.ok, true);

    const turnMsg = (id, miner, model = "qwen/qwen3-14b") => ({
      id,
      op: "turn",
      requestId: `r-${id}`,
      miner,
      endpoint: "https://miner.example.invalid",
      model,
      escrowFlop: 5,
      maxTokens: 128,
      chat: { messages: [{ role: "user", content: "hi" }] },
    });

    // Turn 1 opens session #1 with walletEvidence explicitly disabled.
    const t1 = await worker.handle(turnMsg(2, "5M1"));
    assert.equal(t1.ok, true);
    assert.equal(t1.reused, false);
    assert.equal(t1.session_turns, 1);
    assert.equal(openConfigs[0].walletEvidence, false);

    // Turn 2 reuses session #1 and rolls over (closes) upon reaching maxTurnsPerSession=2.
    clock += 1_000;
    const t2 = await worker.handle(turnMsg(3, "5M1"));
    assert.equal(t2.ok, true);
    assert.equal(t2.reused, true);
    assert.equal(t2.session_turns, 2);
    assert.equal(closed, 1);
    assert.equal(worker.getActiveSessions(), 0);

    // LRU eviction: open 5M1 (s2), 5M2 (s3), then 5M3 (s4) evicts oldest (5M1).
    clock += 1_000;
    await worker.handle(turnMsg(4, "5M1"));
    clock += 1_000;
    await worker.handle(turnMsg(5, "5M2"));
    clock += 1_000;
    await worker.handle(turnMsg(6, "5M3"));
    assert.equal(opened, 4);
    assert.equal(closed, 2);
    assert.equal(worker.getActiveSessions(), 2);

    // Idle close: advance past idleTtlSeconds (10s) and verify status reaps both.
    clock += 15_000;
    const st = await worker.handle({ id: 7, op: "status" });
    assert.equal(st.pool_active_sessions, 0);
    assert.equal(closed, 4);

    // Turn failure closes and evicts the failed session cleanly.
    const tOpen = await worker.handle(turnMsg(8, "5M4"));
    assert.equal(tOpen.ok, true);
    failNextTurn = true;
    const tFail = await worker.handle(turnMsg(9, "5M4"));
    assert.equal(tFail.ok, false);
    assert.equal(worker.getActiveSessions(), 0);
    assert.equal(closed, 5);

    // Explicit evict + graceful shutdown close remaining sessions and disconnect client.
    await worker.handle(turnMsg(10, "5M5"));
    const ev = await worker.handle({ id: 11, op: "evict", model: "qwen/qwen3-14b", miner: "5M5" });
    assert.equal(ev.evicted, true);
    assert.equal(closed, 6);

    await worker.handle(turnMsg(12, "5M6"));
    const sd = await worker.handle({ id: 13, op: "shutdown" });
    assert.equal(sd.ok, true);
    assert.equal(sd.pool_active_sessions, 0);
    assert.equal(closed, 7);
    assert.equal(disconnected, true);

    // Re-init and verify cancelTurn aborts active turnSignal without shutting down the worker.
    let sawAbort = false;
    const prevOpen = fakeSdk.computeChannel.LongSession.open;
    fakeSdk.computeChannel.LongSession.open = async (cfg) => ({
      turn: async () =>
        new Promise((resolve, reject) => {
          const sig = cfg.turnSignal;
          if (!sig) {
            resolve({ channelId: "0x00", receipt: { promptTokens: 1, completionTokens: 1 } });
            return;
          }
          sig.addEventListener("abort", () => {
            sawAbort = true;
            reject(sig.reason ?? new Error("aborted"));
          });
        }),
      close: async () => {
        closed += 1;
      },
    });
    await worker.handle({
      id: 14,
      op: "init",
      config: {
        network: "local",
        rpcUrl: "ws://127.0.0.1:9944",
        journalDir: tmpDir,
        maxFeeMultiplier: 1.5,
        balanceFloorFlop: 10,
        timeoutSeconds: 15,
        windowSeconds: 1800,
        minOfferWindowSeconds: 600,
        maxLockSeconds: 3600,
        maxChannelFlop: 10,
        budgetFlop: 100,
        idleTtlSeconds: 10,
        maxTurnsPerSession: 2,
        maxSessions: 2,
      },
    });
    const turnPromise = worker.handle(turnMsg(15, "5M7"));
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(worker.cancelTurn(15), true);
    const cancelledRes = await turnPromise;
    assert.equal(sawAbort, true);
    assert.equal(cancelledRes.ok, false);
    assert.equal(worker.getActiveSessions(), 0);
    // Cancel for an unknown or already-finished turn returns false without polluting canceledIds.
    assert.equal(worker.cancelTurn(999), false);
    // Cancel arriving while a turn is queued prevents opening any channel.
    worker.markQueued(16);
    assert.equal(worker.cancelTurn(16), true);
    const preCancelled = await worker.handle(turnMsg(16, "5M8"));
    assert.equal(preCancelled.ok, false);
    assert.equal(preCancelled.code, "timeout");
    assert.equal(worker.getActiveSessions(), 0);
    assert.equal(worker.cancelTurn(16), false);
    fakeSdk.computeChannel.LongSession.open = prevOpen;
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("pool_worker feeds pre-probed signedOffer once, falls back on baseRt.offers error, and forwards indexerUrl", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-offer-test-"));
  try {
    let requestOfferCalls = 0, baseOffersCalls = 0, failBaseOffers = false;
    const rtCfgs = [], openCfgs = [], firstOffers = [], secondOffers = [], secondErrs = [];
    const row = (nonce) => ({
      offer: {
        miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
        modelHash: "0x" + "11".repeat(32), precision: 2, enclaveKey: "0x" + "22".repeat(32),
        minEscrow: "5000000000000000000", maxTurns: 4, maxDuration: "1800",
        reattestEvery: 1, capacityHint: 1, expiry: "99999999", nonce: String(nonce), feeProfile: 1, forward: false,
      },
      minerSignature: "0x" + "33".repeat(64),
    });
    const fakeSdk = {
      FlopClient: { createWithKeypair: async () => ({
        api: { genesisHash: { toU8a: () => new Uint8Array(32).fill(1) }, query: {
          transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
          system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
        } },
        disconnect: async () => {},
      }) },
      computeChannel: {
        createLongSessionRuntime: async (cfg) => {
          rtCfgs.push(cfg);
          return {
            async offers() {
              baseOffersCalls += 1;
              if (failBaseOffers) throw new Error("indexer offline");
              return [{ offer: { nonce: 777n }, minerSignature: new Uint8Array(64) }];
            },
            async requestOffer() { requestOfferCalls += 1; return []; },
          };
        },
        LongSession: { open: async (cfg) => {
          openCfgs.push(cfg);
          firstOffers.push(await cfg.runtime.offers({ modelHash: new Uint8Array(32) }));
          try { secondOffers.push(await cfg.runtime.offers({ modelHash: new Uint8Array(32) })); secondErrs.push(null); }
          catch (err) { secondErrs.push(err); }
          return {
            turn: async (_env, opts) => { opts.onText?.("ok"); return { channelId: "0x01", receipt: { promptTokens: 2, completionTokens: 1, finishReason: "stop" } }; },
            close: async () => {},
          };
        } },
        FileSpendJournal: class FakeJournal {},
        FlopChainSubmitter: class FakeSubmitter {},
      },
    };
    const worker = createPoolWorker({
      sdk: fakeSdk, signer: { address: "5Buyer" }, journalFactory: () => ({}), submitterFactory: () => ({}),
      resolveModelIdentity: async (_api, model) => ({ requestedSlug: model, registryModel: model, registryVersion: "1", modelHash: new Uint8Array(32).fill(0x11), measuredRoot: new Uint8Array(32), decodePolicyHash: new Uint8Array(32), precision: 2 }),
    });
    assert.equal((await worker.handle({ id: 1, op: "init", config: { network: "local", rpcUrl: "ws://127.0.0.1:9944", journalDir: tmpDir, indexerUrl: "https://flopmesh.com", maxFeeMultiplier: 1.5, balanceFloorFlop: 10, timeoutSeconds: 15, windowSeconds: 1800, minOfferWindowSeconds: 600, maxChannelFlop: 10, budgetFlop: 100, idleTtlSeconds: 10, maxTurnsPerSession: 2, maxSessions: 2 } })).ok, true);

    const t1 = await worker.handle({ id: 2, op: "turn", requestId: "r-1", miner: "5M1", endpoint: "https://miner.example.invalid", model: "qwen/qwen3-14b", escrowFlop: 5, maxTokens: 128, signedOffer: row(42), chat: { messages: [{ role: "user", content: "hi" }] } });
    assert.equal(t1.ok, true);
    assert.equal(openCfgs[0].indexerUrl, "https://flopmesh.com");
    assert.equal(rtCfgs[0].indexerUrl, "https://flopmesh.com");
    assert.equal(openCfgs[0].maxLockSeconds, 14400);
    assert.equal(requestOfferCalls, 0);
    assert.equal(baseOffersCalls, 2);
    assert.deepEqual(firstOffers[0].map((o) => o.offer.nonce), [42n, 777n]);
    assert.deepEqual(secondOffers[0].map((o) => o.offer.nonce), [777n]);
    assert.equal(secondErrs[0], null);

    failBaseOffers = true;
    const t2 = await worker.handle({ id: 3, op: "turn", requestId: "r-2", miner: "5M2", endpoint: "https://miner.example.invalid", model: "qwen/qwen3-14b", escrowFlop: 5, maxTokens: 128, signedOffer: row(99), chat: { messages: [{ role: "user", content: "hi" }] } });
    assert.equal(t2.ok, true);
    assert.deepEqual(firstOffers[1].map((o) => o.offer.nonce), [99n]);
    assert.match(String(secondErrs[1]?.message || ""), /indexer offline/);
    await worker.handle({ id: 4, op: "shutdown" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("resolveModelIdentity normalizes requestedSlug and sets backendModelName matching registryModel", async (t) => {
  const modelHash = new Uint8Array(32).fill(0x11);
  const measuredRoot = new Uint8Array(32).fill(0x22);
  const decodePolicyHash = new Uint8Array(32).fill(0x33);
  const registryName = "Qwen/Qwen3-14B";
  const registryVersion = "1";

  const mockEntry = {
    modelName: registryName,
    version: registryVersion,
    status: { toString: () => "Verified" },
    supportedPrecisions: [{ toString: () => "BF16" }],
  };
  const mockApi = {
    rpc: { chain: { getFinalizedHead: async () => "0xhead" } },
    at: async () => ({
      query: {
        modelRegistry: {
          models: {
            entries: async () => [[{ args: [modelHash] }, { isSome: true, unwrap: () => mockEntry }]],
          },
          allowedDecodePolicies: async () => ({ isSome: true, unwrap: () => [decodePolicyHash] }),
          measuredRoots: async (_hash, precisionName) =>
            precisionName === "BF16" ? { isSome: true, unwrap: () => measuredRoot } : { isSome: false },
        },
      },
    }),
  };
  const mockComputeChannel = {
    modelPrecisionCode: (label) => (label === "BF16" ? 2 : -1),
  };

  const identity = await resolveModelIdentity(mockApi, "  Qwen/Qwen3-14B  ", mockComputeChannel);
  assert.equal(identity.requestedSlug, "qwen/qwen3-14b");
  assert.equal(identity.registryModel, registryName);
  assert.equal(identity.backendModelName, registryName);
  assert.equal(identity.registryVersion, registryVersion);
  assert.equal(identity.precision, 2);
  assert.deepEqual(identity.modelHash, modelHash);
  assert.deepEqual(identity.measuredRoot, measuredRoot);
  assert.deepEqual(identity.decodePolicyHash, decodePolicyHash);

  await t.test("matches @flop-labs/sdk modelIdentityHash and differs when backendModelName is omitted", async (st) => {
    const sdkRoot = path.join(
      path.dirname(fileURLToPath(import.meta.url)),
      "node_modules",
      "@flop-labs",
      "sdk",
    );
    const sdkMinerAdmissionPath = path.join(sdkRoot, "dist", "miner-admission.js");
    if (!fs.existsSync(sdkRoot)) {
      st.skip("@flop-labs/sdk is not installed in runner/node_modules");
      return;
    }
    // Fail loudly if the SDK is installed but its internal miner-admission layout changed.
    assert.equal(
      fs.existsSync(sdkMinerAdmissionPath),
      true,
      "expected @flop-labs/sdk/dist/miner-admission.js when @flop-labs/sdk is installed",
    );
    const { modelIdentityHash } = await import(pathToFileURL(sdkMinerAdmissionPath).href);
    const actualHash = modelIdentityHash(identity);
    const expectedHash = modelIdentityHash({
      requestedSlug: "qwen/qwen3-14b",
      registryModel: registryName,
      registryVersion,
      modelHash,
      measuredRoot,
      decodePolicyHash,
      precision: 2,
      backendModelName: registryName,
    });
    const missingBackend = { ...identity };
    delete missingBackend.backendModelName;
    const omittedHash = modelIdentityHash(missingBackend);

    assert.deepEqual(actualHash, expectedHash);
    assert.notDeepEqual(actualHash, omittedHash);
  });
});

test("pool_worker derives per-turn settle_tx and extracts TurnReceipt.gN when settleTx is absent", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-proof-test-"));
  try {
    const channelBytes = new Uint8Array(32).fill(0x11);
    const root0 = new Uint8Array(32).fill(0xab);
    const root1 = new Uint8Array(32).fill(0xcd);
    const scriptedTurns = [
      {
        channelId: channelBytes,
        receipt: {
          turnIndex: 0,
          runningRoot: root0,
          gN: 42000n,
          promptTokens: 10,
          completionTokens: 5,
          finishReason: "stop",
        },
      },
      {
        channelId: channelBytes,
        receipt: {
          turnIndex: 1,
          runningRoot: root1,
          gN: 51000n,
          promptTokens: 12,
          completionTokens: 7,
          finishReason: "stop",
        },
      },
      {
        channelId: channelBytes,
        receipt: {
          turnIndex: 2,
          gN: 1000n,
          promptTokens: 4,
          completionTokens: 2,
          finishReason: "stop",
        },
      },
    ];
    let turnPos = 0;

    const fakeSdk = {
      FlopClient: {
        createWithKeypair: async () => ({
          api: {
            genesisHash: { toU8a: () => new Uint8Array(32).fill(1) },
            query: {
              transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
              system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
            },
          },
          disconnect: async () => {},
        }),
      },
      computeChannel: {
        LongSession: {
          open: async () => ({
            turn: async (_env, opts) => {
              opts.onText?.("ok");
              return scriptedTurns[turnPos++];
            },
            close: async () => {},
          }),
        },
        FileSpendJournal: class FakeJournal {},
        FlopChainSubmitter: class FakeSubmitter {},
      },
    };

    const worker = createPoolWorker({
      sdk: fakeSdk,
      signer: { address: "5Buyer" },
      journalFactory: () => ({}),
      submitterFactory: () => ({}),
      resolveModelIdentity: async (_api, model) => ({
        requestedSlug: model,
        registryModel: model,
        registryVersion: "1",
        modelHash: new Uint8Array(32).fill(0x11),
        measuredRoot: new Uint8Array(32),
        decodePolicyHash: new Uint8Array(32),
        precision: 2,
      }),
    });

    assert.equal(
      (
        await worker.handle({
          id: 1,
          op: "init",
          config: {
            network: "local",
            rpcUrl: "ws://127.0.0.1:9944",
            journalDir: tmpDir,
            maxFeeMultiplier: 1.5,
            balanceFloorFlop: 10,
            timeoutSeconds: 15,
            windowSeconds: 1800,
            minOfferWindowSeconds: 600,
            maxChannelFlop: 10,
            budgetFlop: 100,
            idleTtlSeconds: 60,
            maxTurnsPerSession: 5,
            maxSessions: 2,
          },
        })
      ).ok,
      true,
    );

    const makeTurn = (id) => ({
      id,
      op: "turn",
      requestId: `proof-req-${id}`,
      miner: "5M1",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 128,
      chat: { messages: [{ role: "user", content: "hi" }] },
    });

    const t0 = await worker.handle(makeTurn(2));
    assert.equal(t0.ok, true);
    assert.equal(t0.channel_id, "0x" + "11".repeat(32));
    assert.equal(t0.settle_tx, `turn:0:0x${"ab".repeat(32)}`);
    assert.equal(t0.flop_gn, 42000);

    const t1 = await worker.handle(makeTurn(3));
    assert.equal(t1.ok, true);
    assert.equal(t1.reused, true);
    assert.equal(t1.channel_id, "0x" + "11".repeat(32));
    assert.equal(t1.settle_tx, `turn:1:0x${"cd".repeat(32)}`);
    assert.equal(t1.flop_gn, 51000);
    assert.notEqual(t0.settle_tx, t1.settle_tx);

    // Fail-closed: missing runningRoot with absent settleTx leaves settle_tx empty.
    const t2 = await worker.handle(makeTurn(4));
    assert.equal(t2.ok, true);
    assert.equal(t2.settle_tx, "");
    assert.equal(t2.flop_gn, 1000);

    await worker.handle({ id: 5, op: "shutdown" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("normalizeSessionOutput reads capital-N gN and preserves string/hex settleTx refs", () => {
  const fromGn = normalizeSessionOutput({
    reply: "ok",
    channelId: "0x" + "aa".repeat(32),
    settleTx: `turn:0:0x${"ab".repeat(32)}`,
    receipts: [{ gN: 42000n, promptTokens: 5, completionTokens: 3, finishReason: "stop" }],
  });
  assert.equal(fromGn.flop_gn, 42000);
  assert.equal(fromGn.settle_tx, `turn:0:0x${"ab".repeat(32)}`);

  const hexTx = "0x" + "ef".repeat(32);
  const fromHex = normalizeSessionOutput({
    reply: "ok",
    channelId: new Uint8Array(32).fill(0x22),
    settleTx: hexTx,
    receipts: [{ gN: 0n, gn: 99, promptTokens: 1, completionTokens: 1 }],
  });
  assert.equal(fromHex.settle_tx, hexTx);
  // Zero gN falls through to positive legacy gn per existing receipt precedence.
  assert.equal(fromHex.flop_gn, 99);

  const fromZeroOnly = normalizeSessionOutput({
    reply: "ok",
    channelId: new Uint8Array(32).fill(0x22),
    settleTx: hexTx,
    receipts: [{ gN: 0n, promptTokens: 1, completionTokens: 1 }],
  });
  assert.equal("flop_gn" in fromZeroOnly, false);

  const fromBothPositive = normalizeSessionOutput({
    reply: "ok",
    channelId: new Uint8Array(32).fill(0x22),
    settleTx: hexTx,
    receipts: [{ gN: 100n, gn: 50, promptTokens: 1, completionTokens: 1 }],
  });
  assert.equal(fromBothPositive.flop_gn, 100);

  const fromInvalidFallback = normalizeSessionOutput({
    reply: "ok",
    channelId: new Uint8Array(32).fill(0x22),
    settleTx: hexTx,
    receipts: [{ gN: -5, gn: Number.NaN, flopGn: Number.POSITIVE_INFINITY, flop_gn: 77 }],
  });
  assert.equal(fromInvalidFallback.flop_gn, 77);

  const fromHugeBigInt = normalizeSessionOutput({
    reply: "ok",
    channelId: new Uint8Array(32).fill(0x22),
    settleTx: hexTx,
    receipts: [{ gN: BigInt(Number.MAX_SAFE_INTEGER) + 12345n }],
  });
  assert.equal(fromHugeBigInt.flop_gn, Number.MAX_SAFE_INTEGER);
});

test("normalizeHex32 enforces canonical non-zero 32-byte hex and pool_worker fails closed on invalid refs", async () => {
  assert.equal(normalizeHex32(new Uint8Array(32).fill(0xab)), "0x" + "ab".repeat(32));
  assert.equal(normalizeHex32("  0x" + "AB".repeat(32) + "  "), "0x" + "ab".repeat(32));
  assert.equal(normalizeHex32(undefined), "");
  assert.equal(normalizeHex32(null), "");
  assert.equal(normalizeHex32(""), "");
  assert.equal(normalizeHex32("   "), "");
  assert.equal(normalizeHex32({}), "");
  assert.equal(normalizeHex32(new Uint8Array(0)), "");
  assert.equal(normalizeHex32(new Uint8Array(16).fill(0xab)), "");
  assert.equal(normalizeHex32(new Uint8Array(32)), "");
  assert.equal(normalizeHex32("0x" + "00".repeat(32)), "");
  assert.equal(normalizeHex32("0x1234"), "");
  assert.equal(normalizeHex32("0x" + "zz".repeat(32)), "");

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-proof-edge-"));
  try {
    const channelBytes = new Uint8Array(32).fill(0x11);
    const validRoot = new Uint8Array(32).fill(0xab);
    const explicitTxUpper = "0x" + "EF".repeat(32);
    const scriptedTurns = [
      // Explicit settleTx overrides pooledSettleRef and is lowercased.
      { channelId: channelBytes, settleTx: explicitTxUpper, receipt: { turnIndex: 0, runningRoot: validRoot, gN: 10n } },
      // Invalid runningRoot / turnIndex variants all fail closed to "".
      { channelId: channelBytes, receipt: { turnIndex: 1, runningRoot: new Uint8Array(32), gN: 10n } },
      { channelId: channelBytes, receipt: { turnIndex: 2, runningRoot: {}, gN: 10n } },
      { channelId: channelBytes, receipt: { turnIndex: 3, runningRoot: "   ", gN: 10n } },
      { channelId: channelBytes, receipt: { turnIndex: -1, runningRoot: validRoot, gN: 10n } },
      { channelId: channelBytes, receipt: { turnIndex: 0n, runningRoot: validRoot, gN: 10n } },
      { channelId: channelBytes, receipt: { turnIndex: 1.5, runningRoot: validRoot, gN: 10n } },
      // Mixed-case valid 32-byte hex runningRoot is lowercased.
      { channelId: channelBytes, receipt: { turnIndex: 4, runningRoot: "0x" + "CD".repeat(32), gN: 10n } },
    ];
    let turnPos = 0;

    const fakeSdk = {
      FlopClient: {
        createWithKeypair: async () => ({
          api: {
            genesisHash: { toU8a: () => new Uint8Array(32).fill(1) },
            query: {
              transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
              system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
            },
          },
          disconnect: async () => {},
        }),
      },
      computeChannel: {
        LongSession: {
          open: async () => ({
            turn: async (_env, opts) => {
              opts.onText?.("ok");
              return scriptedTurns[turnPos++];
            },
            close: async () => {},
          }),
        },
        FileSpendJournal: class FakeJournal {},
        FlopChainSubmitter: class FakeSubmitter {},
      },
    };

    const worker = createPoolWorker({
      sdk: fakeSdk,
      signer: { address: "5Buyer" },
      journalFactory: () => ({}),
      submitterFactory: () => ({}),
      resolveModelIdentity: async (_api, model) => ({
        requestedSlug: model,
        registryModel: model,
        registryVersion: "1",
        modelHash: new Uint8Array(32).fill(0x11),
        measuredRoot: new Uint8Array(32),
        decodePolicyHash: new Uint8Array(32),
        precision: 2,
      }),
    });

    await worker.handle({
      id: 1,
      op: "init",
      config: {
        network: "local",
        rpcUrl: "ws://127.0.0.1:9944",
        journalDir: tmpDir,
        maxFeeMultiplier: 1.5,
        balanceFloorFlop: 10,
        timeoutSeconds: 15,
        windowSeconds: 1800,
        minOfferWindowSeconds: 600,
        maxChannelFlop: 10,
        budgetFlop: 100,
        idleTtlSeconds: 60,
        maxTurnsPerSession: 20,
        maxSessions: 2,
      },
    });

    const makeTurn = (id) => ({
      id,
      op: "turn",
      requestId: `edge-req-${id}`,
      miner: "5M1",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 128,
      chat: { messages: [{ role: "user", content: "hi" }] },
    });

    const expected = [
      "0x" + "ef".repeat(32),
      "",
      "",
      "",
      "",
      "",
      "",
      "turn:4:0x" + "cd".repeat(32),
    ];
    for (let i = 0; i < expected.length; i++) {
      const res = await worker.handle(makeTurn(i + 2));
      assert.equal(res.ok, true);
      assert.equal(res.settle_tx, expected[i], `case ${i}`);
    }

    await worker.handle({ id: 99, op: "shutdown" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("pool_worker op:prewarm eagerly runs warmup turn, deduplicates repeats, handles failure and endpoint change, rejects maxTurns<2, and lets turn reuse channel", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-prewarm-test-"));
  try {
    let opened = 0;
    let closed = 0;
    let turnCalls = [];
    let failNextTurn = false;
    let lastOpenCfg = null;
    let onTurnStart = null;
    let onOpen = null;
    let clock = 1_000_000;
    const channelBytes = new Uint8Array(32).fill(0x22);
    const root0 = new Uint8Array(32).fill(0xaa);

    const fakeSdk = {
      FlopClient: {
        createWithKeypair: async () => ({
          api: {
            genesisHash: { toU8a: () => new Uint8Array(32).fill(1) },
            query: {
              transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
              system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
            },
          },
          disconnect: async () => {},
        }),
      },
      computeChannel: {
        LongSession: {
          open: async (openCfg) => {
            opened += 1;
            lastOpenCfg = openCfg;
            if (onOpen) {
              const hook = onOpen;
              onOpen = null;
              await hook();
            }
            return {
              turn: async (env, opts) => {
                turnCalls.push({ env, opts });
                if (onTurnStart) {
                  const hook = onTurnStart;
                  onTurnStart = null;
                  return await hook(openCfg, env, opts);
                }
                if (failNextTurn) {
                  failNextTurn = false;
                  throw new Error("warmup miner unavailable");
                }
                opts.onText?.("warm-reply");
                return {
                  channelId: channelBytes,
                  receipt: {
                    turnIndex: turnCalls.length - 1,
                    runningRoot: root0,
                    gN: 12345n,
                    promptTokens: 6,
                    completionTokens: 4,
                    finishReason: "stop",
                  },
                };
              },
              close: async () => {
                closed += 1;
              },
            };
          },
        },
        FileSpendJournal: class FakeJournal {},
        FlopChainSubmitter: class FakeSubmitter {},
      },
    };

    const makeWorker = () =>
      createPoolWorker({
        sdk: fakeSdk,
        signer: { address: "5Buyer" },
        now: () => clock,
        journalFactory: () => ({}),
        submitterFactory: () => ({}),
        resolveModelIdentity: async (_api, model) => ({
          requestedSlug: model,
          registryModel: model,
          registryVersion: "1",
          modelHash: new Uint8Array(32).fill(0x11),
          measuredRoot: new Uint8Array(32),
          decodePolicyHash: new Uint8Array(32),
          precision: 2,
        }),
      });

    const worker = makeWorker();

    // Reject prewarm before init.
    const uninit = await worker.handle({
      id: 0,
      op: "prewarm",
      miner: "5M1",
      endpoint: "https://miner-a.example.invalid",
      model: "qwen/qwen3-14b",
    });
    assert.equal(uninit.ok, false);
    assert.equal(uninit.code, "unavailable");

    assert.equal(
      (
        await worker.handle({
          id: 1,
          op: "init",
          config: {
            network: "local",
            rpcUrl: "ws://127.0.0.1:9944",
            journalDir: tmpDir,
            maxFeeMultiplier: 1.5,
            balanceFloorFlop: 10,
            timeoutSeconds: 15,
            windowSeconds: 1800,
            minOfferWindowSeconds: 600,
            maxChannelFlop: 10,
            budgetFlop: 100,
            idleTtlSeconds: 60,
            maxTurnsPerSession: 5,
            maxSessions: 2,
          },
        })
      ).ok,
      true,
    );

    const prewarmMsg = (id, endpoint = "https://miner-a.example.invalid") => ({
      id,
      op: "prewarm",
      miner: "5M1",
      endpoint,
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
    });

    // First prewarm opens a fresh session and runs one minimal warmup turn (max_tokens: 1).
    const p1 = await worker.handle(prewarmMsg(2));
    assert.equal(p1.ok, true);
    assert.equal(p1.reused, false);
    assert.equal(p1.channel_id, `0x${"22".repeat(32)}`);
    assert.equal(p1.session_turns, 1);
    assert.equal(p1.pool_active_sessions, 1);
    assert.equal(opened, 1);
    assert.equal(closed, 0);
    assert.equal(turnCalls.length, 1);
    assert.equal(turnCalls[0].env.max_tokens, 1);
    assert.match(turnCalls[0].opts.requestId, /^prewarm-\d+-2$/);

    // Duplicate prewarm for same (model, miner, endpoint) reuses without reopening or calling turn again.
    clock += 5_000;
    const p2 = await worker.handle(prewarmMsg(3));
    assert.equal(p2.ok, true);
    assert.equal(p2.reused, true);
    assert.equal(p2.session_turns, 1);
    assert.equal(p2.pool_active_sessions, 1);
    assert.equal(opened, 1);
    assert.equal(closed, 0);
    assert.equal(turnCalls.length, 1);

    // Subsequent turn reuses the prewarmed channel and increments session_turns to 2.
    const t1 = await worker.handle({
      id: 4,
      op: "turn",
      requestId: "warm-turn-1",
      miner: "5M1",
      endpoint: "https://miner-a.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
      chat: { messages: [{ role: "user", content: "hello" }] },
    });
    assert.equal(t1.ok, true);
    assert.equal(t1.reused, true);
    assert.equal(t1.session_turns, 2);
    assert.equal(t1.reply, "warm-reply");
    assert.equal(t1.settle_tx, `turn:1:0x${"aa".repeat(32)}`);
    assert.equal(opened, 1);
    assert.equal(closed, 0);
    assert.equal(turnCalls.length, 2);

    // Prewarm with a changed endpoint closes the stale session, opens a fresh one, and warms it up.
    const p3 = await worker.handle(prewarmMsg(5, "https://miner-b.example.invalid"));
    assert.equal(p3.ok, true);
    assert.equal(p3.reused, false);
    assert.equal(p3.channel_id, `0x${"22".repeat(32)}`);
    assert.equal(p3.session_turns, 1);
    assert.equal(p3.pool_active_sessions, 1);
    assert.equal(opened, 2);
    assert.equal(closed, 1);
    assert.equal(turnCalls.length, 3);
    assert.equal(turnCalls[2].env.max_tokens, 1);

    // Warmup turn failure closes and removes the entry cleanly.
    failNextTurn = true;
    const pFail = await worker.handle({
      id: 6,
      op: "prewarm",
      miner: "5M2",
      endpoint: "https://miner-c.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
    });
    assert.equal(pFail.ok, false);
    assert.equal(opened, 3);
    assert.equal(closed, 2);
    assert.equal(pFail.pool_active_sessions, 1); // only 5M1 remains

    // Evict 5M1 then confirm failed prewarm leaves pool_active_sessions: 0.
    await worker.handle({ id: 7, op: "evict", miner: "5M1", model: "qwen/qwen3-14b" });
    failNextTurn = true;
    const pFailZero = await worker.handle({
      id: 8,
      op: "prewarm",
      miner: "5M3",
      endpoint: "https://miner-d.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
    });
    assert.equal(pFailZero.ok, false);
    assert.equal(pFailZero.pool_active_sessions, 0);
    assert.equal(opened, 4);
    assert.equal(closed, 4);

    // Cooperative cancel aborts the in-flight warmup via openCfg.turnSignal and cleans up the entry.
    let observedAbort = false;
    onTurnStart = (openCfg) =>
      new Promise((_resolve, reject) => {
        const sig = openCfg.turnSignal;
        assert.ok(sig instanceof AbortSignal);
        sig.addEventListener("abort", () => {
          observedAbort = true;
          reject(new Error("aborted"));
        });
        assert.equal(worker.cancelTurn(10), true);
      });
    const pCanceled = await worker.handle({
      id: 10,
      op: "prewarm",
      miner: "5M4",
      endpoint: "https://miner-e.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
    });
    assert.equal(pCanceled.ok, false);
    assert.equal(observedAbort, true);
    assert.equal(pCanceled.pool_active_sessions, 0);
    assert.equal(lastOpenCfg.turnSignal, undefined);
    assert.equal(opened, 5);
    assert.equal(closed, 5);

    // Cancel arriving during openPooledSession closes the entry without running a warmup turn.
    const turnsBeforeOpenCancel = turnCalls.length;
    onOpen = async () => {
      worker.markQueued(11);
      assert.equal(worker.cancelTurn(11), true);
    };
    const pOpenCanceled = await worker.handle({
      id: 11,
      op: "prewarm",
      miner: "5M5",
      endpoint: "https://miner-f.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      maxTokens: 256,
    });
    assert.equal(pOpenCanceled.ok, false);
    assert.equal(pOpenCanceled.code, "timeout");
    assert.equal(pOpenCanceled.failoverMiner, true);
    assert.equal(pOpenCanceled.pool_active_sessions, 0);
    assert.equal(turnCalls.length, turnsBeforeOpenCancel);
    assert.equal(opened, 6);
    assert.equal(closed, 6);

    await worker.handle({ id: 9, op: "shutdown" });

    // maxTurnsPerSession < 2 rejects op:prewarm cleanly without opening a session.
    const smallWorker = makeWorker();
    assert.equal(
      (
        await smallWorker.handle({
          id: 1,
          op: "init",
          config: {
            network: "local",
            rpcUrl: "ws://127.0.0.1:9944",
            journalDir: tmpDir,
            maxFeeMultiplier: 1.5,
            balanceFloorFlop: 10,
            timeoutSeconds: 15,
            windowSeconds: 1800,
            minOfferWindowSeconds: 600,
            maxChannelFlop: 10,
            budgetFlop: 100,
            idleTtlSeconds: 60,
            maxTurnsPerSession: 1,
            maxSessions: 2,
          },
        })
      ).ok,
      true,
    );
    const rejected = await smallWorker.handle(prewarmMsg(2));
    assert.equal(rejected.ok, false);
    assert.equal(rejected.code, "turn_failed");
    assert.equal(rejected.failoverMiner, false);
    assert.match(rejected.message, /max_turns_per_session >= 2/);
    assert.equal(rejected.pool_active_sessions, 0);
    assert.equal(opened, 6);
    await smallWorker.handle({ id: 3, op: "shutdown" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("resolveModelIdentity disambiguates multi-policy models via fetchProvenSessionInfo and fails closed on 0 or 2 matches", async () => {
  const modelHash = new Uint8Array(32).fill(0x55);
  const measuredRoot = new Uint8Array(32).fill(0x66);
  const rawPolicy = new Uint8Array(32).fill(0xaa);
  const chatPolicy = new Uint8Array(32).fill(0xbb);
  const enclaveKey = new Uint8Array(32).fill(0x77);
  const genesisHash = new Uint8Array(32).fill(0x88);
  const accountBytes = new Uint8Array(32).fill(0x99);
  const miner = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY";
  const name = "deepseek-ai/DeepSeek-V4.1-Flash-1017";
  const cc = { modelPrecisionCode: (label) => (label === "BF16" ? 2 : 5) };
  const makeApi = (policies) => ({
    genesisHash: { toU8a: () => genesisHash },
    rpc: { chain: { getFinalizedHead: async () => "0xhead" } },
    at: async () => ({
      query: {
        modelRegistry: {
          models: {
            entries: async () => [[{ args: [modelHash] }, {
              isSome: true,
              unwrap: () => ({ modelName: name, version: "1", status: { toString: () => "Verified" }, supportedPrecisions: [{ toString: () => "BF16" }] }),
            }]],
          },
          allowedDecodePolicies: async () => ({ isSome: true, unwrap: () => policies }),
          measuredRoots: async (_h, prec) => (prec === "BF16" ? { isSome: true, unwrap: () => measuredRoot } : { isSome: false }),
        },
      },
    }),
  });

  // Single-policy fast path makes zero HTTP or fetchProvenSessionInfo calls.
  let probed = 0;
  const single = await resolveModelIdentity(makeApi([chatPolicy]), name, cc, {
    endpoint: "https://miner.example.invalid", miner, enclaveKey, genesisHash,
    decodeAddress: () => { probed++; return accountBytes; },
    fetchProvenSessionInfo: async () => { probed++; },
  });
  assert.equal(probed, 0);
  assert.deepEqual(single.decodePolicyHash, chatPolicy);

  // Multi-policy: 1 throws, 1 succeeds -> returns matching decodePolicyHash; probes /session/offer when enclaveKey omitted.
  let offerCalls = 0;
  const offerRow = {
    offer: {
      miner, modelHash: "0x" + "55".repeat(32), precision: 2, enclaveKey: "0x" + "77".repeat(32),
      minEscrow: "1000000000000000000", maxTurns: 3, maxDuration: "1200", reattestEvery: 1, capacityHint: 1,
      expiry: "99999999", nonce: "7", feeProfile: 1, forward: false,
    },
    minerSignature: "0x" + "33".repeat(64),
  };
  const resolved = await resolveModelIdentity(makeApi([rawPolicy, chatPolicy]), name, cc, {
    endpoint: "https://miner.example.invalid/", miner, genesisHash,
    decodeAddress: () => accountBytes,
    fetchFn: async (url) => {
      offerCalls++;
      assert.equal(url, "https://miner.example.invalid/session/offer");
      return { ok: true, text: async () => JSON.stringify(offerRow) };
    },
    fetchProvenSessionInfo: async (_ep, target) => {
      assert.deepEqual(target.enclaveKey, enclaveKey);
      if (target.modelIdentity.decodePolicyHash[0] !== 0xbb) throw new Error("no valid ready info proof");
      return { isReady: true };
    },
  });
  assert.equal(offerCalls, 1);
  assert.deepEqual(resolved.decodePolicyHash, chatPolicy);

  // 0 or 2 matching policies fail closed, and shared probeTimeoutMs aborts remaining candidates on slow miner.
  const baseOpts = { endpoint: "https://miner.example.invalid", miner, enclaveKey, genesisHash, decodeAddress: () => accountBytes };
  await assert.rejects(
    () => resolveModelIdentity(makeApi([rawPolicy, chatPolicy]), name, cc, { ...baseOpts, fetchProvenSessionInfo: async () => { throw new Error("mismatch"); } }),
    /one verified registry identity/,
  );
  await assert.rejects(
    () => resolveModelIdentity(makeApi([rawPolicy, chatPolicy]), name, cc, { ...baseOpts, fetchProvenSessionInfo: async () => ({ isReady: true }) }),
    /one verified registry identity/,
  );
  let stalledCalls = 0;
  const keepAlive = setTimeout(() => {}, 250);
  try {
    await assert.rejects(
      () => resolveModelIdentity(makeApi([rawPolicy, chatPolicy]), name, cc, {
        ...baseOpts,
        probeTimeoutMs: 20,
        fetchProvenSessionInfo: (_ep, _target, _f, sig) => {
          stalledCalls++;
          return new Promise((_res, rej) => sig.addEventListener("abort", () => rej(sig.reason), { once: true }));
        },
      }),
      /one verified registry identity/,
    );
  } finally {
    clearTimeout(keepAlive);
  }
  assert.equal(stalledCalls, 1);
});

test("pool_worker clamps session maxTurns to signedOffer.maxTurns and emits session_closed after 3 turns", async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "flop-pool-maxturns-"));
  try {
    let opened = 0, closed = 0;
    const seenOpts = [];
    const miner = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY";
    const makeOffer = (maxTurns, nonce) => ({
      offer: {
        miner, modelHash: "0x" + "55".repeat(32), precision: 2, enclaveKey: "0x" + "77".repeat(32),
        minEscrow: "1000000000000000000", maxTurns, maxDuration: "1800", reattestEvery: 1, capacityHint: 1,
        expiry: "99999999", nonce: String(nonce), feeProfile: 1, forward: false,
      },
      minerSignature: "0x" + "33".repeat(64),
    });
    const fakeSdk = {
      FlopClient: { createWithKeypair: async () => ({
        api: {
          // Plain hex genesisHash (no toU8a method) exercises resolveGenesisBytes fallback.
          genesisHash: "0x" + "88".repeat(32),
          query: {
            transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
            system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
          },
        },
        disconnect: async () => {},
      }) },
      computeChannel: {
        createLongSessionRuntime: async () => ({ offers: async () => [] }),
        LongSession: { open: async () => {
          const idx = ++opened;
          return {
            turn: async (_env, opts) => {
              opts.onText?.(`r-${idx}`);
              return { channelId: new Uint8Array(32).fill(idx), receipt: { turnIndex: 0, runningRoot: new Uint8Array(32).fill(0xab), gN: 10n, promptTokens: 4, completionTokens: 2, finishReason: "stop" } };
            },
            close: async () => { closed++; },
          };
        } },
        FileSpendJournal: class {},
        FlopChainSubmitter: class {},
      },
    };
    const worker = createPoolWorker({
      sdk: fakeSdk, signer: { address: "5Buyer" }, journalFactory: () => ({}), submitterFactory: () => ({}),
      resolveModelIdentity: async (_api, model, _cc, peerOpts) => {
        seenOpts.push(peerOpts);
        return { requestedSlug: model.toLowerCase(), registryModel: model, backendModelName: model, registryVersion: "1", modelHash: new Uint8Array(32).fill(0x55), measuredRoot: new Uint8Array(32), decodePolicyHash: new Uint8Array(32), precision: 2 };
      },
    });
    assert.equal((await worker.handle({ id: 1, op: "init", config: { network: "local", rpcUrl: "ws://127.0.0.1:9944", journalDir: tmpDir, maxFeeMultiplier: 1.5, balanceFloorFlop: 10, timeoutSeconds: 15, windowSeconds: 1800, minOfferWindowSeconds: 600, maxChannelFlop: 10, budgetFlop: 100, idleTtlSeconds: 60, maxTurnsPerSession: 20, maxSessions: 3 } })).ok, true);

    const badPrewarm = await worker.handle({ id: 2, op: "prewarm", miner, endpoint: "https://miner.example.invalid", model: "deepseek-ai/DeepSeek-V4.1-Flash-1017", escrowFlop: 5, signedOffer: makeOffer(1, 1) });
    assert.equal(badPrewarm.ok, false);
    const malformedPrewarm = await worker.handle({ id: 99, op: "prewarm", miner, endpoint: "https://miner.example.invalid", model: "deepseek-ai/DeepSeek-V4.1-Flash-1017", escrowFlop: 5, signedOffer: { offer: { miner: "bad" } } });
    assert.deepEqual([malformedPrewarm.ok, malformedPrewarm.code, malformedPrewarm.failoverMiner, opened], [false, "miner_rejected", true, 0]);

    const turn = (id, signedOffer) => worker.handle({ id, op: "turn", requestId: `r-${id}`, miner, endpoint: "https://miner.example.invalid", model: "deepseek-ai/DeepSeek-V4.1-Flash-1017", escrowFlop: 5, maxTokens: 128, ...(signedOffer ? { signedOffer } : {}), chat: { messages: [{ role: "user", content: "hi" }] } });
    const t1 = await turn(3, makeOffer(3, 2));
    assert.deepEqual([t1.ok, t1.reused, t1.session_turns, t1.session_closed, t1.pool_active_sessions], [true, false, 1, false, 1]);
    assert.deepEqual(seenOpts[0].enclaveKey, new Uint8Array(32).fill(0x77));
    assert.deepEqual(seenOpts[0].genesisHash, new Uint8Array(32).fill(0x88));

    const t2 = await turn(4);
    assert.deepEqual([t2.ok, t2.reused, t2.session_turns, t2.session_closed, t2.pool_active_sessions], [true, true, 2, false, 1]);

    const t3 = await turn(5);
    assert.deepEqual([t3.ok, t3.reused, t3.session_turns, t3.session_closed, t3.pool_active_sessions, closed], [true, true, 3, true, 0, 1]);

    await worker.handle({ id: 6, op: "shutdown" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

function deferred() {
  let resolve, reject;
  return { promise: new Promise((r, j) => { resolve = r; reject = j; }), resolve, reject };
}

async function withTmp(fn) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "fp-"));
  try { await fn(dir); } finally { fs.rmSync(dir, { recursive: true, force: true }); }
}

function makePoolHarness({ openSession, now, onAccountQuery, onDisconnect, journalFactory, submitterFactory, shutdownDrainTimeoutMs }) {
  return createPoolWorker({
    sdk: {
      FlopClient: { createWithKeypair: async () => ({
        api: {
          genesisHash: { toU8a: () => new Uint8Array(32).fill(1) },
          query: {
            transactionPayment: { nextFeeMultiplier: async () => 10n ** 18n },
            system: { account: async () => { onAccountQuery?.(); return { data: { free: 1000n * 10n ** 18n, frozen: 0n } }; } },
          },
        },
        disconnect: async () => { onDisconnect?.(); },
      }) },
      computeChannel: { LongSession: { open: openSession }, FileSpendJournal: class {}, FlopChainSubmitter: class {} },
    },
    signer: { address: "5Buyer" }, now, shutdownDrainTimeoutMs,
    journalFactory: journalFactory ?? (() => ({ owner: "5Buyer" })),
    submitterFactory: submitterFactory ?? (() => ({ waitsForFinality: true, payer: "5Buyer", prepare: async () => ({ send: async () => ({}) }) })),
    resolveModelIdentity: async (_a, m) => ({
      requestedSlug: m, registryModel: m, registryVersion: "1",
      modelHash: new Uint8Array(32).fill(0x11), measuredRoot: new Uint8Array(32), decodePolicyHash: new Uint8Array(32), precision: 2,
    }),
  });
}

const mkTurn = (id, miner, model = "qwen/qwen3-14b", content = "hi") => ({
  id, op: "turn", requestId: `r-${id}`, miner, endpoint: `https://${miner.toLowerCase()}.example.invalid`,
  model, escrowFlop: 5, maxTokens: 64, chat: { messages: [{ role: "user", content }] },
});
const mkOkTurn = (ch = 0x33, root = 0x44, gN = 10n) => ({
  channelId: new Uint8Array(32).fill(ch),
  receipt: { turnIndex: 0, runningRoot: new Uint8Array(32).fill(root), gN, promptTokens: 4, completionTokens: 2, finishReason: "stop" },
});
const mkInit = (journalDir, extra = {}) => ({
  id: 1, op: "init", config: { network: "local", rpcUrl: "ws://127.0.0.1:9944", journalDir, maxSessions: 3, ...extra },
});
const tick = (ms = 12) => new Promise((r) => setTimeout(r, ms));

test("pool_worker parallel distinct-slot turns + serialized walletSpendMutex", () => withTmp(async (tmpDir) => {
  let activeSpends = 0, maxSpends = 0, nonce = 0, activeTurns = 0, maxTurns = 0, failOnce = true;
  const events = [], sAIn = deferred(), sARel = deferred(), tAIn = deferred(), tBIn = deferred();
  const w = makePoolHarness({
    onAccountQuery: () => events.push("bal"),
    openSession: async (c) => {
      assert.deepEqual([c.submitter.waitsForFinality, c.submitter.payer, c.beforeSpend], [true, "5Buyer", undefined]);
      const prep = await c.submitter.prepare("computeChannel", "openChannel", [c.miner]);
      if (c.miner === "5Abandon" && failOnce) { failOnce = false; throw new Error("reserve fail"); }
      const sent = await prep.send();
      return {
        turn: async (_e, opts) => {
          maxTurns = Math.max(maxTurns, ++activeTurns);
          try {
            if (c.miner === "5M1") { tAIn.resolve(); await tBIn.promise; }
            else if (c.miner === "5M2") { tBIn.resolve(); await tAIn.promise; }
            opts.onText?.(`reply-${c.miner}`);
            return { ...mkOkTurn(0x11, 0xa1, 100n), channelId: sent.channelId };
          } finally { activeTurns -= 1; }
        },
        close: async () => {},
      };
    },
    submitterFactory: () => ({
      get waitsForFinality() { return true; },
      get payer() { return "5Buyer"; },
      async prepare(_p, _m, [miner]) {
        maxSpends = Math.max(maxSpends, ++activeSpends);
        const n = ++nonce;
        events.push(`prep:${miner}:${n}`);
        if (miner === "5M1") { sAIn.resolve(); await sARel.promise; }
        return { nonce: n, async send() { events.push(`send:${miner}:${n}`); activeSpends -= 1; return { channelId: new Uint8Array(32).fill(n) }; } };
      },
    }),
  });
  assert.equal((await w.handle(mkInit(tmpDir, { maxSessions: 4 }))).ok, true);
  assert.equal((await w.handle(mkTurn(90, "5Abandon", "qwen/qwen3-32b-fp8"))).ok, false);
  activeSpends = 0;
  const pA = w.handle(mkTurn(2, "5M1", "qwen/qwen3-32b-fp8"));
  await sAIn.promise;
  const pB = w.handle(mkTurn(3, "5M2", "qwen/qwen3-32b-fp8"));
  await tick();
  assert.equal(events.some((e) => e.includes("5M2")), false);
  sARel.resolve();
  const [rA, rB] = await Promise.all([pA, pB]);
  assert.deepEqual([rA.ok, rB.ok, rA.reply, rB.reply, maxSpends, maxTurns], [true, true, "reply-5M1", "reply-5M2", 1, 2]);
  assert.ok(events.findIndex((e) => e.startsWith("prep:5M2:")) > events.findIndex((e) => e.startsWith("send:5M1:")));
  await w.handle({ id: 99, op: "shutdown" });
}));

test("pool_worker cancelTurn isolation + >256 queued waiter unlinking", () => withTmp(async (tmpDir) => {
  const aIn = deferred(), bIn = deferred(), bRel = deferred();
  let aAborted = false, bAborted = false, qTurns = 0, qSpends = 0;
  const w = makePoolHarness({
    submitterFactory: () => ({
      waitsForFinality: true, payer: "5Buyer",
      async prepare(_p, _m, [miner]) { if (String(miner).startsWith("5Q")) qSpends += 1; return { send: async () => ({}) }; },
    }),
    openSession: async (c) => ({
      turn: async (env, opts) => {
        const sig = c.turnSignal;
        assert.ok(sig instanceof AbortSignal);
        if (String(env.messages?.[0]?.content).startsWith("q-")) qTurns += 1;
        if (c.miner === "5A") { aIn.resolve(); return await new Promise((_r, j) => sig.addEventListener("abort", () => { aAborted = true; j(new Error("aborted")); }, { once: true })); }
        bIn.resolve();
        sig.addEventListener("abort", () => { bAborted = true; }, { once: true });
        await bRel.promise;
        opts.onText?.("b-ok");
        return mkOkTurn(0xbb, 0xcc, 50n);
      },
      close: async () => {},
    }),
  });
  await w.handle(mkInit(tmpDir));
  const pA = w.handle(mkTurn(101, "5A", "qwen/qwen3-14b", "a")), pB = w.handle(mkTurn(102, "5B", "qwen/qwen3-8b", "b"));
  await Promise.all([aIn.promise, bIn.promise]);
  const waiters = Array.from({ length: 300 }, (_, i) => { w.markQueued(1000 + i); return w.handle(mkTurn(1000 + i, "5B", "qwen/qwen3-8b", `q-${i}`)); });
  await tick();
  for (let i = 0; i < 300; i++) assert.equal(w.cancelTurn(1000 + i), true);
  assert.equal((await Promise.all(waiters)).every((r) => !r.ok && r.code === "timeout" && r.preserved_session === true), true);
  assert.equal(w.cancelTurn(101), true);
  const rA = await pA;
  assert.deepEqual([rA.ok, rA.code, rA.session_closed, aAborted, bAborted], [false, "timeout", true, true, false]);
  bRel.resolve();
  const rB = await pB;
  await tick();
  assert.deepEqual([rB.ok, rB.reply, rB.pool_active_sessions, qTurns, qSpends], [true, "b-ok", 1, 0, 0]);
  await w.handle({ id: 103, op: "shutdown" });
}));

test("pool_worker busy LRU, maxSessions/maxConcurrency, and abortable reserveSlotForOpen", () => withTmp(async (tmpDir) => {
  let clock = 10_000, live = 0, maxLive = 0, blockReap = false;
  const closed = [], aIn = deferred(), aRel = deferred(), cIn = deferred(), cRel = deferred(), reapIn = deferred(), reapRel = deferred();
  const w = makePoolHarness({
    now: () => clock,
    openSession: async (c) => {
      maxLive = Math.max(maxLive, ++live);
      return {
        turn: async (env, opts) => {
          const p = env.messages?.[0]?.content;
          if (c.miner === "5A" && p === "hold") { aIn.resolve(); await aRel.promise; }
          else if (c.miner === "5C" && p === "hold") { cIn.resolve(); await cRel.promise; }
          opts.onText?.(`ok-${c.miner}`);
          return mkOkTurn();
        },
        close: async () => {
          if (blockReap && c.miner === "5A") { reapIn.resolve(); await reapRel.promise; }
          live -= 1;
          closed.push(c.miner);
        },
      };
    },
  });
  await w.handle(mkInit(tmpDir, { maxSessions: 2, idleTtlSeconds: 60 }));
  assert.equal((await w.handle(mkTurn(2, "5A"))).ok, true);
  clock = 20_000;
  assert.equal((await w.handle(mkTurn(3, "5B"))).ok, true);
  const hA = w.handle(mkTurn(4, "5A", undefined, "hold"));
  await aIn.promise;
  clock = 30_000;
  const hC = w.handle(mkTurn(5, "5C", undefined, "hold"));
  await cIn.promise;
  assert.deepEqual(closed, ["5B"]);
  const busy = await w.handle(mkTurn(6, "5D"));
  assert.deepEqual([busy.ok, busy.code, busy.failoverMiner, busy.pool_active_sessions], [false, "server_busy", false, 2]);
  aRel.resolve(); cRel.resolve();
  await Promise.all([hA, hC]);

  await w.handle({ id: 61, op: "evict", miner: "5C", model: "qwen/qwen3-14b" });
  blockReap = true; clock += 100_000;
  assert.equal((await w.handle(mkTurn(8, "5E"))).ok, true);
  await reapIn.promise;
  const cCold = w.handle(mkTurn(81, "5CancelT"));
  const cPre = w.handle({ id: 82, op: "prewarm", miner: "5CancelP", endpoint: "https://p.example.invalid", model: "qwen/qwen3-14b", escrowFlop: 5 });
  await tick();
  assert.deepEqual([w.cancelTurn(81), w.cancelTurn(82)], [true, true]);
  assert.deepEqual([(await cCold).code, (await cPre).code, closed.includes("5E")], ["timeout", "timeout", false]);
  let fDone = false;
  const openF = w.handle(mkTurn(9, "5F")).then((r) => { fDone = true; return r; });
  await tick();
  assert.deepEqual([fDone, maxLive], [false, 2]);
  reapRel.resolve();
  assert.deepEqual([(await openF).ok, maxLive, closed.includes("5E")], [true, 2, false]);
  await w.handle({ id: 10, op: "shutdown" });

  const uIn = deferred(), uRel = deferred();
  let off = 0, maxOff = 0;
  const cw = makePoolHarness({
    openSession: async (c) => ({
      turn: async (_e, opts) => {
        maxOff = Math.max(maxOff, ++off);
        try { if (c.miner === "5Slow") { uIn.resolve(); await uRel.promise; } opts.onText?.("ok"); return mkOkTurn(); }
        finally { off -= 1; }
      },
      close: async () => {},
    }),
  });
  await cw.handle(mkInit(tmpDir, { maxSessions: 2, maxConcurrency: 1 }));
  assert.equal((await cw.handle(mkTurn(20, "5Spare"))).ok, true);
  const slowP = cw.handle(mkTurn(21, "5Slow"));
  await uIn.promise;
  assert.equal(cw.cancelTurn(21), true);
  const nextP = cw.handle(mkTurn(22, "5Spare"));
  await tick();
  assert.equal(maxOff, 1);
  uRel.resolve(); await slowP;
  assert.deepEqual([(await nextP).ok, maxOff], [true, 1]);
  await cw.handle({ id: 23, op: "shutdown" });
}));

test("pool_worker spend cancel/unwind, slow journal nonces, victim close lock, and bounded shutdown", () => withTmp(async (tmpDir) => {
  const hIn = deferred(), hEnd = deferred(), lIn = deferred(), lRel = deferred(), scIn = deferred(), scRel = deferred();
  const tuIn = deferred(), tuRel = deferred(), hsIn = deferred(), hsRel = deferred();
  let sawAbort = false, closes = 0, hungClosed = false, waitPrepped = false, disc = false, abHook = false;
  let failOnce = true, leaked = null, nonce = 0, clock = 1_000;
  const nonces = [], evs = [];
  const w = makePoolHarness({
    now: () => clock, shutdownDrainTimeoutMs: 40, onDisconnect: () => { disc = true; },
    openSession: async (c) => {
      if (c.miner === "5Dbl") { await c.submitter.prepare("a", "b", ["1"]); await c.submitter.prepare("a", "b", ["2"]); }
      if (c.miner === "5Late") { lIn.resolve(); await lRel.promise; return { turn: async () => mkOkTurn(0x99), close: async () => { closes += 1; } }; }
      if (c.miner === "5Reop") evs.push("open");
      const prep = await c.submitter.prepare("a", "b", [c.miner]);
      if (c.miner === "5AbHook" && failOnce) leaked = prep;
      await c.journal.reserve({ miner: c.miner }, 100n);
      await prep.send();
      return {
        turn: async (env, opts) => {
          const m = env.messages?.[0]?.content;
          if (m === "tu-fail") { await c.submitter.prepare("a", "topUpEscrow", [c.miner]); throw new Error("topup fail"); }
          if (m !== "hang") { opts.onText?.("ok"); return mkOkTurn(0x55, 0x66, 1n); }
          c.turnSignal?.addEventListener("abort", () => { sawAbort = true; }, { once: true });
          hIn.resolve(); return await hEnd.promise;
        },
        close: async () => {
          if (c.miner === "5Hung") hungClosed = true;
          if (c.miner === "5TU") { tuIn.resolve(); await tuRel.promise; }
          if (c.miner === "5Reop") { evs.push("c0"); scIn.resolve(); await scRel.promise; evs.push("c1"); }
          closes += 1;
        },
      };
    },
    journalFactory: () => ({ owner: "5Buyer", async reserve(e) {
      if (e.miner === "5AbHook" && failOnce) { failOnce = false; throw new Error("disk fail"); }
      if (e.miner === "5SlowJ") await tick(30);
    } }),
    submitterFactory: () => ({ waitsForFinality: true, payer: "5Buyer", async prepare(_p, _m, [tag]) {
      const n = nonce;
      if (tag === "5CW") waitPrepped = true;
      if (tag === "5HS") { hsIn.resolve(); await hsRel.promise; }
      return { nonce: n, cancel() { abHook = true; }, async send() { assert.equal(n, nonce); nonces.push(n); nonce += 1; return {}; } };
    } }),
  });

  assert.equal((await w.handle(mkInit(tmpDir, { maxSessions: 4, idleTtlSeconds: 10 }))).ok, true);
  assert.equal((await w.handle(mkTurn(2, "5AbHook"))).ok, false);
  assert.equal(abHook, true);
  await assert.rejects(() => leaked.send(), /aborted before send/);
  assert.deepEqual([(await w.handle(mkTurn(29, "5Dbl"))).ok, nonce], [false, 0]);

  assert.equal((await w.handle(mkTurn(290, "5TU"))).ok, true);
  const nb = nonce, tuFail = w.handle(mkTurn(291, "5TU", "qwen/qwen3-14b", "tu-fail"));
  await tuIn.promise;
  assert.deepEqual([(await w.handle(mkTurn(292, "5Par", "qwen/qwen3-8b"))).ok, nonce], [true, nb + 1]);
  tuRel.resolve();
  assert.equal((await tuFail).ok, false);
  await w.handle({ id: 293, op: "evict", miner: "5Par", model: "qwen/qwen3-8b" });

  const hLock = w.handle(mkTurn(294, "5HS"));
  await hsIn.promise;
  const cWait = w.handle(mkTurn(295, "5CW", "qwen/qwen3-8b"));
  await tick();
  assert.equal(w.cancelTurn(295), true);
  hsRel.resolve();
  const [hRes, cRes] = await Promise.all([hLock, cWait]);
  assert.deepEqual([hRes.ok, cRes.ok, cRes.code, waitPrepped], [true, false, "timeout", false]);
  await w.handle({ id: 296, op: "evict", miner: "5HS", model: "qwen/qwen3-14b" });
  nonce = 0; nonces.length = 0;

  const [sA, fB] = await Promise.all([w.handle(mkTurn(20, "5SlowJ")), w.handle(mkTurn(21, "5FastJ", "qwen/qwen3-8b"))]);
  assert.deepEqual([sA.ok, fB.ok, nonces], [true, true, [0, 1]]);

  assert.equal((await w.handle(mkTurn(30, "5Reop", "qwen/qwen3-32b-fp8"))).ok, true);
  clock += 20_000;
  const stReap = w.handle({ id: 31, op: "status" });
  await scIn.promise;
  const reop = w.handle(mkTurn(32, "5Reop", "qwen/qwen3-32b-fp8"));
  await tick();
  assert.deepEqual(evs, ["open", "c0"]);
  scRel.resolve();
  const [, reopRes] = await Promise.all([stReap, reop]);
  assert.deepEqual([reopRes.ok, evs], [true, ["open", "c0", "c1", "open"]]);

  void w.handle(mkTurn(3, "5Hung", "qwen/qwen3-14b", "hang"));
  const lateP = w.handle(mkTurn(33, "5Late", "qwen/qwen3-8b", "late"));
  await Promise.all([hIn.promise, lIn.promise]);
  assert.equal((await w.handle({ id: 4, op: "init", config: {} })).ok, true);
  const t0 = Date.now(), sd = await w.handle({ id: 5, op: "shutdown" });
  assert.ok(Date.now() - t0 < 1000 && closes >= 3);
  assert.deepEqual([sd.ok, sd.pool_active_sessions, sawAbort, hungClosed, disc], [true, 0, true, false, true]);
  const cb = closes;
  lRel.resolve();
  assert.deepEqual([(await lateP).ok, w.getActiveSessions(), closes], [false, 0, cb + 1]);
  hEnd.reject(new Error("cleanup"));
}));

test("connectCompatibleFlopClient accepts wire-compatible 1014062 fallback, fails closed on wire mismatches, and guards decorated upgrades", async () => {
  const GENESIS = `0x${"ab".repeat(32)}`;
  const EXPECTED_ARITIES = {
    openChannel: 11,
    openChannelWithOffer: 8,
    openChannelWithProfiledOffer: 9,
    forceOpen: 9,
    topUpEscrow: 2,
    timeout: 1,
    settle: 7,
  };

  const makeMockExtrinsic = (arity) => {
    const fn = () => ({
      paymentInfo: async () => ({
        partialFee: { toString: () => "1000000000000000" },
        weight: { refTime: { toString: () => "1000000000" } },
      }),
      signAndSend: async () => () => {},
      signAsync: async () => "0xsigned",
    });
    fn.meta = {
      args: Array.from({ length: arity }, (_, i) => ({
        name: `arg${i}`,
        type: { toString: () => "u64" },
      })),
    };
    return fn;
  };

  const makeFallbackEnv = ({
    genesisHex = GENESIS,
    specName = "flop-testnet",
    specVersion = 1_014_062,
    transactionVersion = 2,
    extrinsicVersion = 4,
    arityOverrides = {},
    omitMethod = null,
    hangConnect = false,
    customPendingFactory = null,
    nextFeeMultiplier = 10n ** 18n,
  } = {}) => {
    const listeners = new Map();
    let apiDisconnected = 0;
    let providerDisconnected = 0;
    const providerLog = [];
    let createOptsSeen = null;
    let attachedExternalSigner = null;
    const submittedExtrinsics = [];

    const computeChannel = {};
    for (const [method, arity] of Object.entries({ ...EXPECTED_ARITIES, ...arityOverrides })) {
      if (method === omitMethod) continue;
      const fn = (...callArgs) => ({
        paymentInfo: async () => ({
          partialFee: { toString: () => "1000000000000000" },
          weight: { refTime: { toString: () => "1000000000" } },
        }),
        signAndSend: async (account, opts) => {
          submittedExtrinsics.push({ method, callArgs, account, opts });
          return () => {};
        },
        signAsync: async (account, opts) => {
          submittedExtrinsics.push({ method, callArgs, account, opts, async: true });
          return "0xsigned";
        },
      });
      fn.meta = makeMockExtrinsic(arity).meta;
      computeChannel[method] = fn;
    }

    const api = {
      genesisHash: {
        toHex: () => genesisHex,
        toU8a: () => new Uint8Array(32).fill(0xab),
      },
      extrinsicVersion,
      runtimeVersion: {
        specName: { toString: () => specName },
        specVersion: { toNumber: () => specVersion, toString: () => String(specVersion) },
        transactionVersion: { toNumber: () => transactionVersion, toString: () => String(transactionVersion) },
      },
      setSigner(s) {
        attachedExternalSigner = s;
      },
      createType: () => 0,
      tx: { computeChannel },
      query: {
        transactionPayment: { nextFeeMultiplier: async () => nextFeeMultiplier },
        system: { account: async () => ({ data: { free: 1000n * 10n ** 18n, frozen: 0n } }) },
      },
      rpc: {
        chain: {
          getFinalizedHead: async () => "0xfin",
          getHeader: async () => ({ number: { toString: () => "100" } }),
        },
        system: { accountNextIndex: async () => ({ toNumber: () => 1 }) },
      },
      on(evt, fn) {
        const set = listeners.get(evt) ?? new Set();
        set.add(fn);
        listeners.set(evt, set);
        return this;
      },
      off(evt, fn) {
        if (!fn) {
          listeners.delete(evt);
        } else {
          listeners.get(evt)?.delete(fn);
        }
        return this;
      },
      emit(evt) {
        for (const fn of [...(listeners.get(evt) ?? [])]) {
          fn();
        }
      },
      async disconnect() {
        apiDisconnected += 1;
      },
    };

    class WsProvider {
      constructor(endpoint) {
        this.kind = "ws";
        this.endpoint = endpoint;
        providerLog.push({ kind: "ws", endpoint });
      }
      async disconnect() {
        providerDisconnected += 1;
      }
    }
    class HttpProvider {
      constructor(endpoint) {
        this.kind = "http";
        this.endpoint = endpoint;
        providerLog.push({ kind: "http", endpoint });
      }
      async disconnect() {
        providerDisconnected += 1;
      }
    }

    const polkadotApi = {
      WsProvider,
      HttpProvider,
      ApiPromise: {
        create: (opts) => {
          createOptsSeen = opts;
          if (typeof customPendingFactory === "function") {
            return customPendingFactory(api, opts);
          }
          if (hangConnect) {
            return new Promise(() => {});
          }
          return Promise.resolve(api);
        },
      },
    };

    const incompatibleErr = Object.assign(
      new Error("Unsupported runtime spec version 1014062; qualified spec versions are 1014058."),
      { code: "RUNTIME_INCOMPATIBLE" },
    );
    const sdk = {
      getFlopNetworkProfile: () => ({
        rpc: "wss://testnet.flop.network",
        expectedGenesisHash: GENESIS.toUpperCase().replace(/^0X/, "0x"),
      }),
      flopToRaw: (n) => flopToWeiBigInt(n),
      FlopClient: {
        createWithKeypair: async () => {
          throw incompatibleErr;
        },
      },
    };

    return {
      api,
      sdk,
      polkadotApi,
      incompatibleErr,
      providerLog,
      listeners,
      submittedExtrinsics,
      getAttachedExternalSigner: () => attachedExternalSigner,
      getCreateOpts: () => createOptsSeen,
      getApiDisconnected: () => apiDisconnected,
      getProviderDisconnected: () => providerDisconnected,
    };
  };

  // 1) Compatible 1014062 runtime succeeds via WsProvider and HttpProvider when createWithKeypair throws RUNTIME_INCOMPATIBLE,
  // wires pair/signer + custom FLOP RPC + createOpts metadata, and signs/submits real extrinsics on the fallback API.
  const okWs = makeFallbackEnv({ nextFeeMultiplier: 60n * 10n ** 18n });
  const keypair = { address: "5Addr", type: "sr25519", sign: () => new Uint8Array(64) };
  const customTypes = { CustomFlopType: "u64" };
  const customSignedExt = { CheckCustom: { extrinsic: {}, payload: {} } };
  const clientWs = await connectCompatibleFlopClient(
    okWs.sdk,
    "wss://testnet.flop.network",
    keypair,
    {
      expectedGenesisHash: GENESIS.toUpperCase().replace(/^0X/, "0x"),
      types: customTypes,
      signedExtensions: customSignedExt,
    },
    { polkadotApi: okWs.polkadotApi },
  );
  assert.equal(clientWs.api, okWs.api);
  assert.equal(clientWs.signer, keypair);
  assert.equal(clientWs.address, "5Addr");
  assert.deepEqual(okWs.providerLog, [{ kind: "ws", endpoint: "wss://testnet.flop.network" }]);
  assert.equal(okWs.getCreateOpts().noInitWarn, true);
  assert.equal(okWs.getCreateOpts().throwOnConnect, true);
  assert.ok(okWs.getCreateOpts().rpc?.hasStation?.checkHTLCStatus);
  assert.deepEqual(okWs.getCreateOpts().types, customTypes);
  assert.deepEqual(okWs.getCreateOpts().signedExtensions, customSignedExt);
  // KeyringPair fallback ALSO installs a PolkadotJS Signer adapter on api.setSigner.
  assert.equal(typeof okWs.getAttachedExternalSigner()?.signPayload, "function");
  assert.equal(typeof okWs.getAttachedExternalSigner()?.signRaw, "function");
  const rawSig = await okWs.getAttachedExternalSigner().signRaw({ data: "0xdeadbeef" });
  assert.equal(rawSig.id, 1);
  assert.match(rawSig.signature, /^0x[0-9a-f]{128}$/);
  wrapComputeChannelTx(clientWs.api, clientWs.signer);
  assert.equal(okWs.listeners.get("decorated").size, 2);
  await clientWs.api.tx.computeChannel.openChannelWithOffer("offer").signAndSend(clientWs.signer);
  assert.equal(okWs.submittedExtrinsics.length, 1);
  assert.equal(okWs.submittedExtrinsics[0].account, keypair);
  assert.equal(okWs.submittedExtrinsics[0].opts.tip, 240_000_000_000_000_000n);
  assert.equal(okWs.getApiDisconnected(), 0);
  await clientWs.disconnect();
  assert.equal(okWs.getApiDisconnected(), 1);
  // Both connectCompatibleFlopClient's guard and wrapComputeChannelTx's re-wrap listener detach on disconnect.
  assert.equal(okWs.listeners.get("decorated").size, 0);

  // External wallet signer ({ address, signer }) registers via api.setSigner(pair.signer) on fallback,
  // while missing/uninitialized external signer, locked KeyringPair, or missing sign() fails closed (SIGNER_UNAVAILABLE).
  const extEnv = makeFallbackEnv();
  const extWalletSigner = { signPayload: async () => ({ id: 1, signature: "0x00" }) };
  const extClient = await connectCompatibleFlopClient(
    extEnv.sdk,
    "wss://testnet.flop.network",
    { address: "5Ext", signer: extWalletSigner },
    { expectedGenesisHash: GENESIS },
    { polkadotApi: extEnv.polkadotApi },
  );
  assert.equal(extEnv.getAttachedExternalSigner(), extWalletSigner);
  assert.equal(extClient.address, "5Ext");
  await extClient.disconnect();

  for (const badSigner of [
    null,
    { address: "" },
    { address: "5NoSign" },
    { address: "5Locked", isLocked: true, sign: () => new Uint8Array(64) },
    { address: "5LazyExt", signer: undefined },
    { address: "5BadExt", signer: {} },
  ]) {
    const badSignerEnv = makeFallbackEnv();
    await assert.rejects(
      () =>
        connectCompatibleFlopClient(
          badSignerEnv.sdk,
          "wss://testnet.flop.network",
          badSigner,
          { expectedGenesisHash: GENESIS },
          { polkadotApi: badSignerEnv.polkadotApi },
        ),
      (err) => err?.code === "SIGNER_UNAVAILABLE",
    );
    assert.equal(badSignerEnv.getApiDisconnected(), 1);
  }

  // HttpProvider resolves directly from @polkadot/api OR falls back to @polkadot/rpc-provider if omitted,
  // and runner/package-lock.json pins both @polkadot/api and @polkadot/rpc-provider.
  const lockPath = path.join(path.dirname(fileURLToPath(import.meta.url)), "package-lock.json");
  const lockJson = JSON.parse(fs.readFileSync(lockPath, "utf8"));
  assert.ok(lockJson.packages?.["node_modules/@polkadot/api"]?.version);
  assert.ok(lockJson.packages?.["node_modules/@polkadot/rpc-provider"]?.version);

  const okHttp = makeFallbackEnv();
  const msgOnlySdk = {
    FlopClient: {
      createWithKeypair: async () => {
        throw new Error("Unsupported runtime spec version 1014062");
      },
    },
  };
  const clientHttp = await connectCompatibleFlopClient(
    msgOnlySdk,
    "https://rpc.flop.example.invalid",
    keypair,
    { expectedGenesisHash: GENESIS },
    {
      polkadotApi: { ApiPromise: okHttp.polkadotApi.ApiPromise, WsProvider: okHttp.polkadotApi.WsProvider },
      polkadotRpcProvider: { HttpProvider: okHttp.polkadotApi.HttpProvider },
    },
  );
  assert.equal(clientHttp.api, okHttp.api);
  assert.deepEqual(okHttp.providerLog, [{ kind: "http", endpoint: "https://rpc.flop.example.invalid" }]);
  await clientHttp.disconnect();
  assert.equal(okHttp.getApiDisconnected(), 1);

  try {
    const realPolkadotApi = await import("@polkadot/api");
    assert.equal(typeof realPolkadotApi.HttpProvider, "function");
    assert.equal(typeof realPolkadotApi.WsProvider, "function");
    assert.equal(typeof realPolkadotApi.ApiPromise?.create, "function");
  } catch (err) {
    if (err?.code !== "ERR_MODULE_NOT_FOUND") throw err;
  }

  // 2) End-to-end wiring through session_runner.mjs (executeRunnerInput) and pool_worker.mjs (createPoolWorker).
  const runnerEnv = makeFallbackEnv();
  const runnerOut = await executeRunnerInput(
    {
      network: "testnet",
      miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
      endpoint: "https://miner.example.invalid",
      model: "qwen/qwen3-14b",
      escrowFlop: 5,
      balanceFloorFlop: 1,
      maxFeeMultiplier: 2,
      chat: { messages: [{ role: "user", content: "ping" }] },
    },
    {
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
      keyring: { Keyring: class {} },
      utilCrypto: { cryptoWaitReady: async () => true },
      polkadotApi: runnerEnv.polkadotApi,
      sdk: {
        ...runnerEnv.sdk,
        runDirectSession: async () => ({
          reply: "ok-1014062",
          channelId: "0x01",
          settleTx: "0x02",
          receipts: [{ promptTokens: 3, completionTokens: 1, finishReason: "stop" }],
        }),
      },
    },
  );
  assert.equal(runnerOut.ok, true);
  assert.equal(runnerOut.reply, "ok-1014062");
  assert.equal(runnerEnv.getApiDisconnected(), 1);

  await withTmp(async (journalDir) => {
    const poolEnv = makeFallbackEnv();
    const worker = createPoolWorker({
      signer: { address: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", sign: () => new Uint8Array(64) },
      polkadotApi: poolEnv.polkadotApi,
      sdk: {
        ...poolEnv.sdk,
        computeChannel: { LongSession: { open: async () => ({ close: async () => {} }) } },
      },
    });
    const initRes = await worker.handle({ id: 1, op: "init", config: { journalDir } });
    assert.equal(initRes.ok, true);
    const shutRes = await worker.handle({ id: 2, op: "shutdown" });
    assert.equal(shutRes.ok, true);
    assert.equal(poolEnv.getApiDisconnected(), 1);
  });

  // 3) Genesis mismatch disconnects api and throws GENESIS_MISMATCH.
  const badGenesis = makeFallbackEnv({ genesisHex: `0x${"cd".repeat(32)}` });
  await assert.rejects(
    () =>
      connectCompatibleFlopClient(
        badGenesis.sdk,
        "wss://testnet.flop.network",
        { address: "5Addr" },
        { expectedGenesisHash: GENESIS },
        { polkadotApi: badGenesis.polkadotApi },
      ),
    (err) => err?.code === "GENESIS_MISMATCH",
  );
  assert.equal(badGenesis.getApiDisconnected(), 1);

  // 4) Wire incompatibilities (transactionVersion, extrinsicVersion, specName, specVersion bounds, computeChannel arities)
  // fail closed, disconnect api, and rethrow the original RUNTIME_INCOMPATIBLE error.
  const badWireCases = [
    { transactionVersion: 3 },
    { extrinsicVersion: 5 },
    { specName: "flop-mainnet" },
    { specVersion: 1_014_057 },
    { specVersion: 1_014_151 },
    { arityOverrides: { openChannel: 12 } },
    { arityOverrides: { openChannelWithOffer: 7 } },
    { arityOverrides: { openChannelWithProfiledOffer: 10 } },
    { arityOverrides: { forceOpen: 8 } },
    { arityOverrides: { topUpEscrow: 3 } },
    { arityOverrides: { timeout: 2 } },
    { arityOverrides: { settle: 6 } },
    { omitMethod: "settle" },
  ];
  for (const overrides of badWireCases) {
    const bad = makeFallbackEnv(overrides);
    await assert.rejects(
      () =>
        connectCompatibleFlopClient(
          bad.sdk,
          "wss://testnet.flop.network",
          { address: "5Addr" },
          { expectedGenesisHash: GENESIS },
          { polkadotApi: bad.polkadotApi },
        ),
      (err) => err === bad.incompatibleErr && err.code === "RUNTIME_INCOMPATIBLE",
    );
    assert.equal(bad.getApiDisconnected(), 1);
  }

  // 5) Guarding FlopClient's "decorated" trap on live runtime upgrade using @flop-labs/sdk@0.19.1's
  // exact class shape (`onRuntimeUpgrade = () => ...; api.on("decorated", this.onRuntimeUpgrade)`):
  // selectively removes `client.onRuntimeUpgrade` while keeping unrelated "decorated" subscribers intact.
  const liveEnv = makeFallbackEnv({ specVersion: 1_014_058 });
  let trapFired = false;
  let unrelatedDecoratedCount = 0;
  const unrelatedObserver = () => {
    unrelatedDecoratedCount += 1;
  };
  liveEnv.api.on("decorated", unrelatedObserver);

  let createdFlopClient = null;
  class FlopClient {
    constructor(connectedApi) {
      this.connectedApi = connectedApi;
      this.onRuntimeUpgrade = () => {
        trapFired = true;
        void this.disconnect();
      };
      connectedApi.on("decorated", this.onRuntimeUpgrade);
    }
    get api() {
      if (this.connectedApi.runtimeVersion.specVersion.toNumber() > 1_014_058) {
        const e = new Error("Unsupported runtime spec version");
        e.code = "RUNTIME_INCOMPATIBLE";
        throw e;
      }
      return this.connectedApi;
    }
    async disconnect() {
      this.connectedApi.off("decorated", this.onRuntimeUpgrade);
      await this.connectedApi.disconnect();
    }
    static async createWithKeypair() {
      createdFlopClient = new FlopClient(liveEnv.api);
      return createdFlopClient;
    }
  }
  const liveSdk = { FlopClient };
  const guarded = await connectCompatibleFlopClient(
    liveSdk,
    "wss://testnet.flop.network",
    { address: "5Addr" },
    { expectedGenesisHash: GENESIS },
    { polkadotApi: liveEnv.polkadotApi },
  );
  // Prove FlopClient's own onRuntimeUpgrade listener was detached while unrelatedObserver + our guard remain.
  assert.equal(liveEnv.listeners.get("decorated").has(createdFlopClient.onRuntimeUpgrade), false);
  assert.equal(liveEnv.listeners.get("decorated").has(unrelatedObserver), true);
  assert.equal(liveEnv.listeners.get("decorated").size, 2);

  // Upgrade to wire-compatible 1014062 (even if @polkadot/api replaces api.tx.computeChannel methods):
  // must NOT trigger FlopClient trap or disconnect, unrelatedObserver fires, and wrapComputeChannelTx re-wraps replaced extrinsics.
  wrapComputeChannelTx(guarded.api, { address: "5Addr" });
  liveEnv.api.runtimeVersion.specVersion = { toNumber: () => 1_014_062, toString: () => "1014062" };
  liveEnv.api.query.transactionPayment.nextFeeMultiplier = async () => 100n * 10n ** 18n;
  let postUpgradeTip = null;
  const freshOpen = makeMockExtrinsic(8);
  const replacedOpen = () => {
    const tx = freshOpen();
    tx.signAsync = async (_acct, opts) => {
      postUpgradeTip = opts?.tip;
      return "0xsigned";
    };
    return tx;
  };
  replacedOpen.meta = freshOpen.meta;
  liveEnv.api.tx.computeChannel.openChannelWithOffer = replacedOpen;
  liveEnv.api.emit("decorated");
  assert.equal(trapFired, false);
  assert.equal(unrelatedDecoratedCount, 1);
  assert.equal(liveEnv.getApiDisconnected(), 0);
  assert.equal(guarded.api, liveEnv.api);
  const era64 = { isMortalEra: true, asMortalEra: { period: { toString: () => "64" } } };
  await guarded.api.tx.computeChannel
    .openChannelWithOffer("x")
    .signAsync("5Addr", { nonce: "1", blockHash: "0xfin", era: era64 });
  assert.equal(postUpgradeTip, 240_000_000_000_000_000n);

  // Subsequent upgrade to incompatible transactionVersion = 3: disconnects and throws RUNTIME_INCOMPATIBLE.
  liveEnv.api.runtimeVersion.transactionVersion = { toNumber: () => 3, toString: () => "3" };
  liveEnv.api.emit("decorated");
  await new Promise((r) => setImmediate(r));
  assert.equal(liveEnv.getApiDisconnected(), 1);
  assert.throws(() => guarded.api, (err) => err?.code === "RUNTIME_INCOMPATIBLE");

  // If a future FlopClient hides its decorated trap (no public onRuntimeUpgrade), connectCompatibleFlopClient
  // tears down that unguardable FlopClient and connects cleanly via the verified @polkadot/api fallback.
  const privateTrapInitialApi = makeFallbackEnv({ specVersion: 1_014_058 });
  const privateTrapFallbackEnv = makeFallbackEnv({ specVersion: 1_014_058 });
  let privateTrapFired = false;
  class OpaqueFlopClient {
    static get name() {
      return "FlopClient";
    }
    constructor(connectedApi) {
      this.connectedApi = connectedApi;
      connectedApi.on("decorated", () => {
        privateTrapFired = true;
      });
    }
    get api() {
      return this.connectedApi;
    }
    async disconnect() {
      await this.connectedApi.disconnect();
    }
    static async createWithKeypair() {
      return new OpaqueFlopClient(privateTrapInitialApi.api);
    }
  }
  const opaqueGuarded = await connectCompatibleFlopClient(
    { FlopClient: OpaqueFlopClient },
    "wss://testnet.flop.network",
    keypair,
    { expectedGenesisHash: GENESIS },
    { polkadotApi: privateTrapFallbackEnv.polkadotApi },
  );
  assert.equal(privateTrapInitialApi.getApiDisconnected(), 1);
  assert.equal(opaqueGuarded.api, privateTrapFallbackEnv.api);
  privateTrapFallbackEnv.api.runtimeVersion.specVersion = { toNumber: () => 1_014_062, toString: () => "1014062" };
  privateTrapFallbackEnv.api.emit("decorated");
  assert.equal(privateTrapFired, false);
  assert.equal(privateTrapFallbackEnv.getApiDisconnected(), 0);
  await opaqueGuarded.disconnect();

  // 6) Connect timeout disconnects provider cleanly (including late resolve OR late reject after timeout),
  // and non-RUNTIME_INCOMPATIBLE errors do not fall back.
  let resolveLateApi;
  const lateResolveEnv = makeFallbackEnv({
    customPendingFactory: () =>
      new Promise((resolve) => {
        resolveLateApi = resolve;
      }),
  });
  await assert.rejects(
    () =>
      connectCompatibleFlopClient(
        lateResolveEnv.sdk,
        "wss://testnet.flop.network",
        keypair,
        { expectedGenesisHash: GENESIS },
        { polkadotApi: lateResolveEnv.polkadotApi, connectTimeoutMs: 25 },
      ),
    /timed out/,
  );
  assert.equal(lateResolveEnv.getProviderDisconnected(), 1);
  resolveLateApi(lateResolveEnv.api);
  await new Promise((r) => setImmediate(r));
  assert.equal(lateResolveEnv.getApiDisconnected(), 1);

  let rejectLateApi;
  const lateRejectEnv = makeFallbackEnv({
    customPendingFactory: () =>
      new Promise((_, reject) => {
        rejectLateApi = reject;
      }),
  });
  await assert.rejects(
    () =>
      connectCompatibleFlopClient(
        lateRejectEnv.sdk,
        "wss://testnet.flop.network",
        keypair,
        { expectedGenesisHash: GENESIS },
        { polkadotApi: lateRejectEnv.polkadotApi, connectTimeoutMs: 25 },
      ),
    /timed out/,
  );
  assert.equal(lateRejectEnv.getProviderDisconnected(), 1);
  rejectLateApi(new Error("late socket failure"));
  await new Promise((r) => setImmediate(r));
  assert.equal(lateRejectEnv.getProviderDisconnected(), 2);

  const nonCompatSdk = {
    FlopClient: {
      createWithKeypair: async () => {
        throw new Error("ECONNREFUSED");
      },
    },
  };
  const unusedEnv = makeFallbackEnv();
  await assert.rejects(
    () =>
      connectCompatibleFlopClient(
        nonCompatSdk,
        "wss://testnet.flop.network",
        { address: "5Addr" },
        { expectedGenesisHash: GENESIS },
        { polkadotApi: unusedEnv.polkadotApi },
      ),
    /ECONNREFUSED/,
  );
  assert.equal(unusedEnv.providerLog.length, 0);
});
