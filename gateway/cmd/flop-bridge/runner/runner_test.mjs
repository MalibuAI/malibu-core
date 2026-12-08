import test from "node:test";
import assert from "node:assert/strict";
import {
  checkFeeMultiplier,
  checkSpendableBalance,
  classifyRunnerError,
  feeMultiplierToFixedU128,
  flopToWeiBigInt,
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

test("sanitizeChatPayload strips gateway metadata and normalizes developer role", () => {
  const cleaned = sanitizeChatPayload(
    {
      model: "qwen/qwen3-14b",
      messages: [
        { role: "developer", content: "You are concise." },
        { role: "user", content: "Say pong" },
      ],
      max_tokens: 128,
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
  assert.equal("store" in cleaned, false);
  assert.equal("prompt_cache_key" in cleaned, false);
  assert.equal("stream_options" in cleaned, false);
});

test("normalizeSessionOutput aggregates receipt token usage and tool calls", () => {
  const normalized = normalizeSessionOutput({
    reply: "",
    channelId: "0xabc",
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
  assert.equal(normalized.channel_id, "0xabc");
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
