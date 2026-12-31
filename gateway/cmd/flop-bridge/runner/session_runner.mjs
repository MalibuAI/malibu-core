import { realpathSync } from "node:fs";
import fs from "node:fs/promises";
import { pathToFileURL } from "node:url";
import { connectCompatibleFlopClient, createBoundedDirectRuntime } from "./bounded_runtime.mjs";
import {
  checkFeeMultiplier,
  checkSpendableBalance,
  classifyRunnerError,
  estimateOpenFeeWei,
  feeMultiplierToFixedU128,
  flopToWeiBigInt,
  normalizeSessionOutput,
  sanitizeChatPayload,
} from "./lib.mjs";

class BridgeStopError extends Error {
  constructor(bridgeCode, bridgeMessage, failoverMiner = false) {
    super(bridgeMessage);
    this.bridgeCode = bridgeCode;
    this.bridgeMessage = bridgeMessage;
    this.failoverMiner = failoverMiner;
  }
}

async function readStdinJSON() {
  const chunks = [];
  for await (const chunk of process.stdin) {
    chunks.push(chunk);
  }
  const text = Buffer.concat(chunks).toString("utf8").trim();
  if (!text) {
    throw new BridgeStopError("turn_failed", "empty stdin payload", false);
  }
  return JSON.parse(text);
}

async function loadSigner(wallet, keyringMod, utilCryptoMod) {
  await utilCryptoMod.cryptoWaitReady();
  const Keyring = keyringMod.Keyring;
  const keyring = new Keyring({ type: "sr25519" });
  if (wallet?.keystorePath) {
    const raw = await fs.readFile(wallet.keystorePath, "utf8");
    const pair = keyring.addFromJson(JSON.parse(raw));
    pair.unlock(String(wallet.keystorePassword || ""));
    return pair;
  }
  if (wallet?.uri) {
    return keyring.addFromUri(String(wallet.uri));
  }
  throw new BridgeStopError("unavailable", "buyer wallet credentials missing", false);
}

function extractSpendableWei(accountInfo) {
  const data = accountInfo?.data;
  if (!data) return 0n;
  const free = BigInt(data.free?.toString?.() ?? data.free ?? "0");
  const frozen = BigInt(data.frozen?.toString?.() ?? data.frozen ?? "0");
  const miscFrozen = BigInt(data.miscFrozen?.toString?.() ?? data.miscFrozen ?? "0");
  const feeFrozen = BigInt(data.feeFrozen?.toString?.() ?? data.feeFrozen ?? "0");
  const locked = [frozen, miscFrozen, feeFrozen].reduce((a, b) => (a > b ? a : b), 0n);
  return free > locked ? free - locked : 0n;
}

/**
 * Execute one direct session turn using injected or dynamically loaded
 * @flop-labs/sdk modules. Returns structured JSON response object.
 */
export async function executeRunnerInput(input, deps = {}) {
  let client;
  let bounded;
  try {
    const [sdk, keyringMod, utilCryptoMod] = await Promise.all([
      deps.sdk ?? import("@flop-labs/sdk"),
      deps.keyring ?? import("@polkadot/keyring"),
      deps.utilCrypto ?? import("@polkadot/util-crypto"),
    ]);

    const pair = deps.signer ?? (await loadSigner(input.wallet, keyringMod, utilCryptoMod));
    const network = input.network || "testnet";
    const profile = sdk.getFlopNetworkProfile ? sdk.getFlopNetworkProfile(network) : undefined;
    const rpc = input.rpcUrl || profile?.rpc;
    if (!rpc) {
      throw new BridgeStopError("unavailable", "missing FLOP RPC URL", false);
    }

    const createOpts = {};
    if (profile?.expectedGenesisHash && (!input.rpcUrl || input.rpcUrl === profile.rpc)) {
      createOpts.expectedGenesisHash = profile.expectedGenesisHash;
    }

    client = await connectCompatibleFlopClient(sdk, rpc, pair, createOpts, deps);
    const api = client.api;

    const maxFeeMultiplier = Number(input.maxFeeMultiplier ?? 1.5);
    if (api?.query?.transactionPayment?.nextFeeMultiplier) {
      const currentMultiplierRaw = await api.query.transactionPayment.nextFeeMultiplier();
      const feeCheck = checkFeeMultiplier(currentMultiplierRaw?.toString?.() ?? currentMultiplierRaw, maxFeeMultiplier);
      if (!feeCheck.ok) {
        throw new BridgeStopError("fee_too_high", "FLOP fee multiplier exceeds configured limit", false);
      }
    }

    const escrowFlop = Number(input.escrowFlop ?? 5);
    const floorFlop = Number(input.balanceFloorFlop ?? 0);
    if (api?.query?.system?.account) {
      // Reserve the estimated open fee too: an open that cannot cover escrow
      // after fees fails on-chain but still pays the congestion-scaled fee.
      // A real chain API always exposes api.tx; only bare test doubles omit it.
      let feeReserveWei = 0n;
      if (api?.tx) {
        const { feeWei, failed } = await estimateOpenFeeWei(api, pair.address);
        if (feeWei === null) {
          throw new BridgeStopError(
            "fee_too_high",
            `FLOP channel open fee could not be estimated (${failed.join(", ")}); refusing to open`,
            false,
          );
        }
        feeReserveWei = feeWei;
      }
      const accountInfo = await api.query.system.account(pair.address);
      const spendableWei = extractSpendableWei(accountInfo);
      const balCheck = checkSpendableBalance(spendableWei, escrowFlop, floorFlop, feeReserveWei);
      if (!balCheck.ok) {
        throw new BridgeStopError(
          "insufficient_balance",
          "FLOP buyer wallet balance is below required escrow, floor and open fee",
          false,
        );
      }
    }

    let chat = sanitizeChatPayload(input.chat, input.model, input.maxTokens);
    const maxFlop = sdk.flopToRaw ? sdk.flopToRaw(escrowFlop) : flopToWeiBigInt(escrowFlop);
    const maxFeeMultiplierRaw = feeMultiplierToFixedU128(maxFeeMultiplier);

    const maxDurationSeconds = Number(input.maxDurationSeconds);
    const useBounded = Boolean(deps.runtimeFactory || sdk.computeChannel?.ComputeChannelChainClient);
    if (useBounded) {
      const factory = deps.runtimeFactory ?? createBoundedDirectRuntime;
      bounded = await factory(
        {
          api,
          signer: pair,
          computeChannel: sdk.computeChannel,
          utilCrypto: utilCryptoMod,
          miner: input.miner,
          endpoint: input.endpoint,
          model: input.model,
          maxFlop,
          via: input.via || "auto",
          ...(Number.isSafeInteger(maxDurationSeconds) && maxDurationSeconds > 0
            ? { maxDurationSeconds }
            : {}),
        },
        deps,
      );
    }

    const callDirectSession = (chatPayload) => {
      const sessionOpts = {
        api,
        signer: pair,
        miner: input.miner,
        endpoint: input.endpoint,
        model: input.model,
        chat: chatPayload,
        maxFlop,
        maxTokens: Number(chatPayload.max_tokens || input.maxTokens || 1024),
        ...(Number.isSafeInteger(maxDurationSeconds) && maxDurationSeconds > 0
          ? { maxDurationSeconds }
          : {}),
        via: input.via || "auto",
        maxFeeMultiplierRaw,
        ...(bounded
          ? {
              onVerified: async (_turn, settlement) => {
                bounded.markTurnVerified(settlement?.channelId);
              },
            }
          : {}),
      };
      return bounded ? sdk.runDirectSession(sessionOpts, bounded.runtime) : sdk.runDirectSession(sessionOpts);
    };

    let result;
    try {
      result = await callDirectSession(chat);
    } catch (err) {
      const msg = String(err?.message || err || "");
      if (chat.version !== "flop.chat-turn.v2" && msg.includes("requires a flop.chat-turn.v2")) {
        chat = { ...chat, version: "flop.chat-turn.v2" };
        result = await callDirectSession(chat);
      } else {
        throw err;
      }
    }

    return normalizeSessionOutput(result);
  } catch (err) {
    return classifyRunnerError(
      err,
      bounded?.getDeferredRefund?.() ?? null,
      bounded?.getPostTurnContext?.() ?? null,
    );
  } finally {
    if (client && typeof client.disconnect === "function") {
      try {
        await client.disconnect();
      } catch {
        // Ignore teardown errors after response payload has been finalized.
      }
    }
  }
}

async function main() {
  let out;
  try {
    const input = await readStdinJSON();
    out = await executeRunnerInput(input);
  } catch (err) {
    out = classifyRunnerError(err);
  }
  process.stdout.write(`${JSON.stringify(out)}\n`);
  process.exit(out.ok ? 0 : 1);
}

let isMain = false;
if (process.argv[1]) {
  try {
    isMain = import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href;
  } catch {
    isMain = import.meta.url === pathToFileURL(process.argv[1]).href;
  }
}
if (isMain) {
  await main();
}
