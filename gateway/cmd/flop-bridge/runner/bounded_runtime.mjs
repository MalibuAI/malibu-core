import { formatHashValue } from "./lib.mjs";

function hexToU8a(hex) {
  const clean = String(hex).startsWith("0x") ? String(hex).slice(2) : String(hex);
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

function isHex(value, bits) {
  return typeof value === "string" && new RegExp(`^0x[0-9a-fA-F]{${bits / 4}}$`).test(value);
}

function u8aToHex(bytes) {
  return `0x${Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("")}`;
}

const PRECISIONS = ["FP32", "FP16", "BF16", "INT8", "INT4", "Mixed"];
const DEFAULT_DIRECT_DURATION_BLOCKS = 3600n;
const MAX_OFFER_RESPONSE_BYTES = 256 * 1024;
const FORCE_OPEN_ACK_WINDOW_BLOCKS = 600n;

const PRIORITY_TIP_METHODS = [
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
const OPEN_PRIORITY_METHODS = new Set([
  "forceOpen",
  "openChannel",
  "openChannelWithOffer",
  "openChannelWithProfiledOffer",
  "topUpEscrow",
]);
const LOCAL_DELEGATE_ERA_PERIOD = 32n;
const TEN_X_FEE_MULTIPLIER = 10_000_000_000_000_000_000n; // 10 * 1e18 FixedU128
const FIFTY_X_FEE_MULTIPLIER = 50_000_000_000_000_000_000n; // 50 * 1e18 FixedU128
const TIP_BUFFER_WEI = 15_000_000_000_000_000n; // 0.015 FLOP
const TIP_FLOOR_WEI = 70_000_000_000_000_000n; // 0.07 FLOP
const HIGH_CONGESTION_OPEN_TIP_FLOOR_WEI = 240_000_000_000_000_000n; // 0.24 FLOP
const TIP_CAP_WEI = 450_000_000_000_000_000n; // 0.45 FLOP
const MAX_U64 = (1n << 64n) - 1n;
const PRIORITY_REF_TIME_NUM = 750_000_000_000n;
const FALLBACK_SAT_TIP_WEI = 10n ** 17n;
const DEFAULT_MORTAL_ERA = 32;
const LAGGING_MORTAL_ERA = 64;
const SHORT_CONGESTION_ERA_PERIOD = 16;
const MID_CONGESTION_ERA_PERIOD = 32;
const SHORT_ERA_MAX_LAG = 6n;
const MID_ERA_MAX_LAG = 12n;
const FINALITY_LAG_THRESHOLD = 24n;
const BATCH_METHODS = new Set(["forceBatch", "batch", "batchAll"]);
const wrappedApiDecoratedHandlers = new WeakMap();
const WRAPPED_TX_CALL = Symbol("flopBridgeWrappedTxCall");

const COMPAT_CONNECT_TIMEOUT_MS = 15_000;
const COMPAT_DISCONNECT_TIMEOUT_MS = 2_000;
const COMPAT_SPEC_NAME = "flop-testnet";
const COMPAT_TRANSACTION_VERSION = 2;
const COMPAT_EXTRINSIC_VERSION = 4;
// Maintenance note: @flop-labs/sdk@0.19.1 qualifies flop-testnet up to specVersion 1014058,
// whereas flop-testnet enacted 1014062 in the same 1.14.x runtime train (transactionVersion 2,
// extrinsicVersion 4, identical pallet_compute_channel call signatures). COMPAT_MAX_SPEC_VERSION
// caps automatic wire-compatible admission to the 1014058..1014150 1.14.x patch window and fails
// closed outside it; re-verify arities and bump @flop-labs/sdk when the 1.15.x train lands.
const COMPAT_MIN_SPEC_VERSION = 1_014_058;
const COMPAT_MAX_SPEC_VERSION = 1_014_150;
const COMPAT_COMPUTE_CHANNEL_ARITY = Object.freeze({
  openChannel: 11,
  openChannelWithOffer: 8,
  openChannelWithProfiledOffer: 9,
  forceOpen: 9,
  topUpEscrow: 2,
  timeout: 1,
  settle: 7,
});

function isRuntimeIncompatibleError(err) {
  for (let cur = err, depth = 0; cur && depth < 4; cur = cur.cause, depth++) {
    if (cur.code === "RUNTIME_INCOMPATIBLE") return true;
    const msg = String(cur?.message || cur || "");
    if (/Unsupported runtime spec version/i.test(msg)) return true;
  }
  return false;
}

function makeRuntimeIncompatibleError(specVersion) {
  const err = new Error(
    `Unsupported or wire-incompatible FLOP runtime spec version ${String(specVersion)}`,
  );
  err.code = "RUNTIME_INCOMPATIBLE";
  return err;
}

function parseStrictIntField(val) {
  if (typeof val === "number") {
    return Number.isInteger(val) ? val : NaN;
  }
  if (typeof val === "bigint") {
    const n = Number(val);
    return Number.isSafeInteger(n) ? n : NaN;
  }
  if (typeof val?.toNumber === "function") {
    const n = val.toNumber();
    return typeof n === "number" && Number.isInteger(n) ? n : NaN;
  }
  if (val !== undefined && val !== null && typeof val !== "boolean") {
    const str = typeof val === "string" ? val.trim() : String(val?.toString?.() ?? "").trim();
    if (/^-?\d+$/.test(str)) {
      const n = Number(str);
      return Number.isSafeInteger(n) ? n : NaN;
    }
  }
  return NaN;
}

function assertCompatibleFlopRuntime(api, createOpts, incompatibleErr) {
  if (
    createOpts?.expectedGenesisHash !== undefined &&
    createOpts?.expectedGenesisHash !== null &&
    createOpts?.expectedGenesisHash !== ""
  ) {
    const actualGenesis = typeof api?.genesisHash?.toHex === "function" ? api.genesisHash.toHex() : null;
    if (
      typeof actualGenesis !== "string" ||
      typeof createOpts.expectedGenesisHash !== "string" ||
      actualGenesis.length === 0 ||
      actualGenesis.toLowerCase() !== createOpts.expectedGenesisHash.toLowerCase()
    ) {
      const genesisErr = new Error("FLOP RPC genesis hash does not match expectedGenesisHash");
      genesisErr.code = "GENESIS_MISMATCH";
      throw genesisErr;
    }
  }

  const rv = api?.runtimeVersion;
  const specName = rv?.specName?.toString?.();
  const txVersion = parseStrictIntField(rv?.transactionVersion);
  const extrinsicVersion = parseStrictIntField(api?.extrinsicVersion);
  const specVersion = parseStrictIntField(rv?.specVersion);

  if (
    specName !== COMPAT_SPEC_NAME ||
    txVersion !== COMPAT_TRANSACTION_VERSION ||
    extrinsicVersion !== COMPAT_EXTRINSIC_VERSION ||
    !Number.isInteger(specVersion) ||
    specVersion < COMPAT_MIN_SPEC_VERSION ||
    specVersion > COMPAT_MAX_SPEC_VERSION
  ) {
    throw incompatibleErr ?? makeRuntimeIncompatibleError(specVersion);
  }

  const pallet = api?.tx?.computeChannel;
  if (!pallet || typeof pallet !== "object") {
    throw incompatibleErr ?? makeRuntimeIncompatibleError(specVersion);
  }
  for (const [methodName, expectedArity] of Object.entries(COMPAT_COMPUTE_CHANNEL_ARITY)) {
    const call = pallet[methodName];
    const args = call?.meta?.args;
    if (
      typeof call !== "function" ||
      typeof args !== "object" ||
      args === null ||
      typeof args.length !== "number" ||
      args.length !== expectedArity
    ) {
      throw incompatibleErr ?? makeRuntimeIncompatibleError(specVersion);
    }
  }
}

// Mirrors @flop-labs/sdk HAS_STATUS_RPC passed by FlopClient.createWithKeypair -> connectFlopApi.
// All FLOP runtime types and signed extensions come from Substrate Metadata V14 during
// ApiPromise.create(); in-process KeyringPairs sign directly in tx.signAndSend / tx.signAsync,
// while external wallet signers ({ address, signer }) attach via api.setSigner(pair.signer).
const FLOP_CUSTOM_RPC = Object.freeze({
  hasStation: {
    checkHTLCStatus: {
      description: "Read HTLC status and its authenticated quote digest",
      params: [{ name: "hash_lock", type: "Text" }],
      type: "Json",
    },
  },
});

async function resolveRpcProviderCtor(polkadotApi, kind, deps) {
  const prop = kind === "ws" ? "WsProvider" : "HttpProvider";
  if (typeof polkadotApi?.[prop] === "function") {
    return polkadotApi[prop];
  }
  const rpcProviderMod = await (deps.polkadotRpcProvider ?? import("@polkadot/rpc-provider"));
  if (typeof rpcProviderMod?.[prop] === "function") {
    return rpcProviderMod[prop];
  }
  throw new Error(`missing ${prop} in @polkadot/api and @polkadot/rpc-provider`);
}

function makeSignerUnavailableError(message) {
  const err = new Error(message);
  err.code = "SIGNER_UNAVAILABLE";
  return err;
}

function attachFallbackSigner(api, pair) {
  if (!pair || typeof pair !== "object" || typeof pair.address !== "string" || pair.address.trim() === "") {
    throw makeSignerUnavailableError("FLOP fallback client requires a signer with a non-empty SS58 address");
  }
  if ("signer" in pair) {
    const extSigner = pair.signer;
    if (
      !extSigner ||
      typeof extSigner !== "object" ||
      (typeof extSigner.signPayload !== "function" && typeof extSigner.signRaw !== "function")
    ) {
      throw makeSignerUnavailableError(
        "FLOP external wallet signer must provide an initialized signer with signPayload or signRaw",
      );
    }
    if (typeof api?.setSigner !== "function") {
      throw makeSignerUnavailableError("FLOP fallback API does not support api.setSigner for external signer");
    }
    api.setSigner(extSigner);
    return;
  }
  if (typeof pair.sign !== "function") {
    throw makeSignerUnavailableError("FLOP fallback keypair must implement sign()");
  }
  if (pair.isLocked === true) {
    throw makeSignerUnavailableError("FLOP fallback keypair is locked");
  }
  if (typeof api?.setSigner === "function") {
    let payloadId = 0;
    api.setSigner({
      signPayload: async (payload) => {
        if (typeof api?.registry?.createType !== "function") {
          throw makeSignerUnavailableError("FLOP fallback API registry cannot construct ExtrinsicPayload");
        }
        const extrinsicPayload = api.registry.createType("ExtrinsicPayload", payload, {
          version: payload.version,
        });
        const { signature } = extrinsicPayload.sign(pair);
        payloadId += 1;
        return { id: payloadId, signature };
      },
      signRaw: async (raw) => {
        const dataHex = String(raw?.data ?? "");
        const bytes = dataHex.startsWith("0x") ? hexToU8a(dataHex) : new TextEncoder().encode(dataHex);
        const sig = pair.sign(bytes, { withType: true });
        payloadId += 1;
        return { id: payloadId, signature: typeof sig === "string" ? sig : u8aToHex(sig) };
      },
    });
  }
}

async function boundedDisconnect(target, timeoutMs = COMPAT_DISCONNECT_TIMEOUT_MS) {
  if (typeof target?.disconnect !== "function") return;
  let timer;
  try {
    await Promise.race([
      Promise.resolve(target.disconnect()),
      new Promise((resolve) => {
        timer = setTimeout(resolve, Math.max(1, timeoutMs));
      }),
    ]);
  } catch {
    // Ignore teardown errors during fail-closed disconnect.
  } finally {
    clearTimeout(timer);
  }
}

function detachRewrapListener(rawApi, offFn) {
  const rewrapHandler = wrappedApiDecoratedHandlers.get(rawApi);
  if (rewrapHandler) {
    wrappedApiDecoratedHandlers.delete(rawApi);
    if (offFn) {
      offFn("decorated", rewrapHandler);
    }
  }
}

function wrapGuardedFlopClient(rawApi, tearDown, createOpts, incompatibleErr = null, pair = undefined) {
  let runtimeError = null;
  let disconnectPromise = null;
  let onDecorated = null;
  const offFn =
    typeof rawApi?.off === "function"
      ? rawApi.off.bind(rawApi)
      : typeof rawApi?.removeListener === "function"
        ? rawApi.removeListener.bind(rawApi)
        : null;

  const disconnect = async () => {
    if (!disconnectPromise) {
      if (onDecorated && offFn) {
        offFn("decorated", onDecorated);
      }
      detachRewrapListener(rawApi, offFn);
      disconnectPromise = Promise.resolve().then(() => tearDown());
    }
    return disconnectPromise;
  };

  if (typeof rawApi?.on === "function") {
    onDecorated = () => {
      try {
        assertCompatibleFlopRuntime(rawApi, createOpts, incompatibleErr);
      } catch (upgradeErr) {
        runtimeError = upgradeErr;
        void disconnect().catch(() => {});
      }
    };
    rawApi.on("decorated", onDecorated);
  }

  return {
    get api() {
      if (runtimeError) throw runtimeError;
      return rawApi;
    },
    get signer() {
      if (runtimeError) throw runtimeError;
      return pair;
    },
    get address() {
      if (runtimeError) throw runtimeError;
      return pair?.address;
    },
    disconnect,
  };
}

/**
 * Connect a FLOP Substrate API client via sdk.FlopClient.createWithKeypair,
 * replacing FlopClient's hardcoded specVersion disconnect trap with a real
 * wire-compatibility check and falling back to a direct @polkadot/api
 * connection when the chain enacts a wire-compatible specVersion bump
 * (e.g. 1014062 while @flop-labs/sdk@0.19.1 still caps at 1014058).
 */
export async function connectCompatibleFlopClient(sdk, rpc, pair, createOpts, deps = {}) {
  let sdkErr = null;
  try {
    const client = await sdk.FlopClient.createWithKeypair(rpc, pair, createOpts);
    const rawApi = client.api;
    const offFn =
      typeof rawApi?.off === "function"
        ? rawApi.off.bind(rawApi)
        : typeof rawApi?.removeListener === "function"
          ? rawApi.removeListener.bind(rawApi)
          : null;
    if (typeof client?.onRuntimeUpgrade === "function" && offFn) {
      // @flop-labs/sdk@0.19.1 FlopClient (dist/client.js) attaches its own arrow-property
      // `api.on("decorated", this.onRuntimeUpgrade)` and detaches that exact reference in
      // `disconnect()`. Remove only that listener so other "decorated" subscribers remain intact.
      offFn("decorated", client.onRuntimeUpgrade);
      return wrapGuardedFlopClient(
        rawApi,
        () => (typeof client?.disconnect === "function" ? client.disconnect() : rawApi?.disconnect?.()),
        createOpts,
        null,
        pair,
      );
    }
    const isRealFlopClient =
      (typeof sdk?.FlopClient === "function" && client instanceof sdk.FlopClient) ||
      client?.constructor?.name === "FlopClient";
    if (!isRealFlopClient) {
      return wrapGuardedFlopClient(
        rawApi,
        () => (typeof client?.disconnect === "function" ? client.disconnect() : rawApi?.disconnect?.()),
        createOpts,
        null,
        pair,
      );
    }
    // If a future FlopClient release hides its decorated trap behind a private closure
    // (no public client.onRuntimeUpgrade reference to detach selectively), tear down the
    // unguardable FlopClient and connect via our verified @polkadot/api fallback rather
    // than leaving an active trap or blindly stripping all "decorated" subscribers.
    await Promise.resolve(
      typeof client?.disconnect === "function" ? client.disconnect() : rawApi?.disconnect?.(),
    ).catch(() => {});
  } catch (err) {
    if (!isRuntimeIncompatibleError(err)) {
      throw err;
    }
    sdkErr = err;
  }

  const endpoint = String(rpc || "").trim();
  let protocol;
  try {
    protocol = new URL(endpoint).protocol;
  } catch {
    throw new Error("invalid FLOP RPC URL");
  }
  const polkadotApi = await (deps.polkadotApi ?? import("@polkadot/api"));
  let provider;
  if (protocol === "ws:" || protocol === "wss:") {
    const WsProviderCtor = await resolveRpcProviderCtor(polkadotApi, "ws", deps);
    provider = new WsProviderCtor(endpoint);
  } else if (protocol === "http:" || protocol === "https:") {
    const HttpProviderCtor = await resolveRpcProviderCtor(polkadotApi, "http", deps);
    provider = new HttpProviderCtor(endpoint);
  } else {
    throw new Error(`unsupported FLOP RPC protocol: ${protocol}`);
  }

  const timeoutMs = Math.max(1, Number(deps.connectTimeoutMs ?? COMPAT_CONNECT_TIMEOUT_MS));
  const teardownBudgetMs = Math.min(timeoutMs, COMPAT_DISCONNECT_TIMEOUT_MS);
  let expired = false;
  let timer;
  let pending;
  try {
    pending = Promise.resolve(
      polkadotApi.ApiPromise.create({
        provider,
        noInitWarn: true,
        throwOnConnect: true,
        rpc: createOpts?.rpc ? { ...FLOP_CUSTOM_RPC, ...createOpts.rpc } : FLOP_CUSTOM_RPC,
        ...(createOpts?.types ? { types: createOpts.types } : {}),
        ...(createOpts?.typesBundle ? { typesBundle: createOpts.typesBundle } : {}),
        ...(createOpts?.signedExtensions ? { signedExtensions: createOpts.signedExtensions } : {}),
      }),
    );
  } catch (syncErr) {
    await boundedDisconnect(provider, teardownBudgetMs);
    throw syncErr;
  }
  const guardedPending = pending.then(
    async (resolvedApi) => {
      if (expired) {
        await boundedDisconnect(resolvedApi, teardownBudgetMs);
        await boundedDisconnect(provider, teardownBudgetMs);
      }
      return resolvedApi;
    },
    async (lateErr) => {
      if (expired) {
        await boundedDisconnect(provider, teardownBudgetMs);
        return undefined;
      }
      throw lateErr;
    },
  );

  let api;
  try {
    api = await Promise.race([
      guardedPending,
      new Promise((_, reject) => {
        timer = setTimeout(() => {
          expired = true;
          reject(new Error(`FLOP RPC connection timed out after ${timeoutMs}ms`));
        }, timeoutMs);
      }),
    ]);
  } catch (connectErr) {
    expired = true;
    await boundedDisconnect(provider, teardownBudgetMs);
    throw connectErr;
  } finally {
    clearTimeout(timer);
  }

  try {
    assertCompatibleFlopRuntime(api, createOpts, sdkErr);
    attachFallbackSigner(api, pair);
  } catch (verifyErr) {
    if (typeof api?.disconnect === "function") {
      await boundedDisconnect(api, teardownBudgetMs);
    } else {
      await boundedDisconnect(provider, teardownBudgetMs);
    }
    throw verifyErr;
  }

  return wrapGuardedFlopClient(
    api,
    async () => {
      if (typeof api?.disconnect === "function") {
        await api.disconnect();
      } else if (typeof provider?.disconnect === "function") {
        await provider.disconnect();
      }
    },
    createOpts,
    sdkErr,
    pair,
  );
}

function priorityTipFloorWei(multiplierRaw, method) {
  return multiplierRaw >= FIFTY_X_FEE_MULTIPLIER && OPEN_PRIORITY_METHODS.has(method)
    ? HIGH_CONGESTION_OPEN_TIP_FLOOR_WEI
    : TIP_FLOOR_WEI;
}

function computePriorityTipWei(refTime, multiplierRaw, method) {
  if (multiplierRaw < TEN_X_FEE_MULTIPLIER) {
    return 0n;
  }
  const floorTip = priorityTipFloorWei(multiplierRaw, method);
  const factor = refTime > 0n ? PRIORITY_REF_TIME_NUM / refTime : 1n;
  const satTip = factor > 0n ? MAX_U64 / factor : FALLBACK_SAT_TIP_WEI;
  let tip = satTip + TIP_BUFFER_WEI;
  if (tip < floorTip) tip = floorTip;
  if (tip > TIP_CAP_WEI) tip = TIP_CAP_WEI;
  return tip;
}

function extractRefTime(paymentInfo) {
  const rawWeight = paymentInfo?.weight;
  const rawRefTime =
    rawWeight?.refTime?.toString?.() ?? rawWeight?.refTime ?? rawWeight?.toString?.() ?? "0";
  try {
    const val = BigInt(rawRefTime);
    return val > 0n ? val : 0n;
  } catch {
    return 0n;
  }
}

function extractMortalPeriod(era) {
  if (!era || typeof era !== "object") {
    return null;
  }
  try {
    const rawPeriod = era.isMortalEra ? era.asMortalEra?.period : era.period;
    if (rawPeriod === undefined || rawPeriod === null) {
      return null;
    }
    return BigInt(rawPeriod.toString());
  } catch {
    return null;
  }
}

function isLocalDelegateEra(era) {
  return extractMortalPeriod(era) === LOCAL_DELEGATE_ERA_PERIOD;
}

async function resolveCongestionEra(api, method, baseOpts, tip) {
  // Under >=10x congestion, equal u64::MAX priority transactions are ordered by
  // shortest mortal longevity (flop-labs/network#4173). LOCAL_DELEGATE_ERA_PERIOD
  // (32n) is skipped by isLocalDelegateEra before reaching this helper, and
  // FileSpendJournal still tracks the caller's original eraPeriod for safe ambiguity recovery.
  if (
    !OPEN_PRIORITY_METHODS.has(method) ||
    tip <= 0n ||
    baseOpts.signer !== undefined ||
    baseOpts.blockHash === undefined ||
    baseOpts.blockHash === null ||
    typeof api?.registry?.createType !== "function"
  ) {
    return undefined;
  }
  const period = extractMortalPeriod(baseOpts.era);
  if (period === null || period <= LOCAL_DELEGATE_ERA_PERIOD) {
    return undefined;
  }
  try {
    const [birthHeader, bestHeader] = await Promise.all([
      api.rpc.chain.getHeader(baseOpts.blockHash),
      api.rpc.chain.getHeader(),
    ]);
    const birthNum = BigInt(birthHeader.number.toString());
    const bestNum = BigInt(bestHeader.number.toString());
    const lag = bestNum - birthNum;
    const targetPeriod =
      lag >= 0n && lag <= SHORT_ERA_MAX_LAG
        ? SHORT_CONGESTION_ERA_PERIOD
        : lag > SHORT_ERA_MAX_LAG && lag <= MID_ERA_MAX_LAG
          ? MID_CONGESTION_ERA_PERIOD
          : undefined;
    if (!targetPeriod || birthNum < 0n || birthNum > BigInt(Number.MAX_SAFE_INTEGER)) {
      return undefined;
    }
    return api.registry.createType("ExtrinsicEra", { current: Number(birthNum), period: targetPeriod });
  } catch {
    return undefined;
  }
}

async function resolveDynamicTipWei(tx, signerAddr, method, rawMultiplier) {
  if (rawMultiplier === undefined) {
    return TIP_FLOOR_WEI;
  }
  let multiplierRaw = 0n;
  try {
    multiplierRaw = BigInt(rawMultiplier?.toString?.() ?? rawMultiplier ?? "0");
  } catch {
    multiplierRaw = 0n;
  }
  if (multiplierRaw < TEN_X_FEE_MULTIPLIER) {
    return 0n;
  }
  if (typeof tx.paymentInfo === "function") {
    try {
      const info = await tx.paymentInfo(signerAddr);
      return computePriorityTipWei(extractRefTime(info), multiplierRaw, method);
    } catch (err) {
      const fallbackTip = priorityTipFloorWei(multiplierRaw, method);
      process.stderr?.write?.(
        `flop-bridge: paymentInfo failed under >=10x fee multiplier on ${method}, falling back to ${fallbackTip} wei floor tip: ${err?.message || err}\n`,
      );
      return fallbackTip;
    }
  }
  return computePriorityTipWei(0n, multiplierRaw, method);
}

/**
 * Wrap api.tx.computeChannel open/top-up/recovery extrinsics on our API instance
 * (never mutating node_modules) so both signAndSend AND signAsync attach
 * flop-labs/network#4361 dynamic priority tips when nextFeeMultiplier >= 10x.
 *
 * For signAsync (used by FlopChainSubmitter.prepare / prepareMortal), caller
 * nonce, blockHash, and signer are preserved verbatim. Under >=10x congestion,
 * open/top-up calls without an external signer may shorten >32-block mortal
 * eras to 16 or 32 blocks; local delegate mode (32-block era) is never modified.
 */
export function wrapComputeChannelTx(api, signer) {
  const pallet = api?.tx?.computeChannel;
  if (!pallet || typeof pallet !== "object") {
    return;
  }
  const hasRpc =
    typeof api?.rpc?.chain?.getFinalizedHead === "function" &&
    typeof api?.rpc?.chain?.getHeader === "function" &&
    typeof api?.rpc?.system?.accountNextIndex === "function";
  if (!hasRpc) {
    return;
  }

  let wrappedAny = false;
  for (const method of PRIORITY_TIP_METHODS) {
    const origCall = pallet[method];
    if (typeof origCall !== "function" || origCall[WRAPPED_TX_CALL]) continue;
    const desc = Object.getOwnPropertyDescriptor(pallet, method);
    if (desc && !desc.configurable) continue;

    const wrappedCall = function (...args) {
      const tx = origCall.apply(this, args);
      if (tx && typeof tx.signAndSend === "function") {
        const origSignAndSend = tx.signAndSend.bind(tx);
        Object.defineProperty(tx, "signAndSend", {
          configurable: true,
          writable: true,
          value: async function wrappedSignAndSend(account, optionsOrCb, maybeCb) {
            const hasOpts = typeof optionsOrCb === "object" && optionsOrCb !== null;
            const baseOpts = hasOpts ? optionsOrCb : {};
            const callback = typeof optionsOrCb === "function" ? optionsOrCb : maybeCb;
            const signerAddr =
              typeof account === "string" ? account : account?.address ?? signer?.address;

            const needTip = baseOpts.tip === undefined;
            const needEra = baseOpts.era === undefined;
            const needBlockHash = baseOpts.blockHash === undefined;
            const needNonce = baseOpts.nonce === undefined;

            let defaults = {};
            if (needTip || needEra || needBlockHash || needNonce) {
              try {
                const computed = {};
                const finHash =
                  needBlockHash || needEra ? await api.rpc.chain.getFinalizedHead() : undefined;
                const [finHeader, bestHeader, nextIndex, rawMultiplier] = await Promise.all([
                  needEra ? api.rpc.chain.getHeader(finHash) : Promise.resolve(undefined),
                  needEra ? api.rpc.chain.getHeader() : Promise.resolve(undefined),
                  needNonce ? api.rpc.system.accountNextIndex(signerAddr) : Promise.resolve(undefined),
                  needTip && api?.query?.transactionPayment?.nextFeeMultiplier
                    ? Promise.resolve(api.query.transactionPayment.nextFeeMultiplier()).catch((err) => {
                        process.stderr?.write?.(
                          `flop-bridge: nextFeeMultiplier read failed on ${method}, falling back to floor tip: ${err?.message || err}\n`,
                        );
                        return undefined;
                      })
                    : Promise.resolve(0n),
                ]);

                if (needBlockHash) {
                  computed.blockHash = finHash;
                }
                if (needEra) {
                  const finalized = BigInt(finHeader.number.toString());
                  const best = BigInt(bestHeader.number.toString());
                  computed.era =
                    best - finalized > FINALITY_LAG_THRESHOLD ? LAGGING_MORTAL_ERA : DEFAULT_MORTAL_ERA;
                }
                if (needNonce) {
                  computed.nonce =
                    typeof nextIndex?.toNumber === "function" ? nextIndex.toNumber() : Number(nextIndex);
                }
                if (needTip) {
                  computed.tip = await resolveDynamicTipWei(tx, signerAddr, method, rawMultiplier);
                }
                // Commit all computed defaults atomically so a failure never leaves partial era/blockHash/nonce.
                defaults = computed;
              } catch (err) {
                if (OPEN_PRIORITY_METHODS.has(method)) {
                  // Fail closed on opens/top-ups so we never submit an immortal/untipped extrinsic.
                  throw err;
                }
                defaults = needTip ? { tip: TIP_FLOOR_WEI } : {};
                // Time-critical recovery calls (expireForceOpen/timeout/forceSettle/finalize)
                // still proceed with floor tip and caller options so transient RPC hiccups do not block refunds.
                process.stderr?.write?.(
                  `flop-bridge: tx preflight (era/nonce/tip) failed on recovery ${method}, proceeding with floor tip: ${err?.message || err}\n`,
                );
              }
            }

            const mergedOpts = { ...defaults, ...baseOpts };
            return callback !== undefined
              ? origSignAndSend(account, mergedOpts, callback)
              : origSignAndSend(account, mergedOpts);
          },
        });
      }
      if (tx && typeof tx.signAsync === "function") {
        const origSignAsync = tx.signAsync.bind(tx);
        Object.defineProperty(tx, "signAsync", {
          configurable: true,
          writable: true,
          value: async function wrappedSignAsync(account, options, ...rest) {
            const baseOpts = typeof options === "object" && options !== null ? options : undefined;
            if (!baseOpts || baseOpts.tip !== undefined || isLocalDelegateEra(baseOpts.era)) {
              return origSignAsync(account, options, ...rest);
            }
            const signerAddr =
              typeof account === "string" ? account : account?.address ?? signer?.address;
            let rawMultiplier = 0n;
            if (api?.query?.transactionPayment?.nextFeeMultiplier) {
              rawMultiplier = await Promise.resolve(api.query.transactionPayment.nextFeeMultiplier()).catch((err) => {
                process.stderr?.write?.(
                  `flop-bridge: nextFeeMultiplier read failed on signAsync ${method}, falling back to floor tip: ${err?.message || err}\n`,
                );
                return undefined;
              });
            }
            const tip = await resolveDynamicTipWei(tx, signerAddr, method, rawMultiplier);
            if (tip > 0n) {
              const shortEra = await resolveCongestionEra(api, method, baseOpts, tip);
              // Preserve caller's nonce, blockHash, and signer verbatim.
              return origSignAsync(
                account,
                shortEra ? { ...baseOpts, era: shortEra, tip } : { ...baseOpts, tip },
                ...rest,
              );
            }
            return origSignAsync(account, options, ...rest);
          },
        });
      }
      return tx;
    };
    if (origCall.meta !== undefined) {
      wrappedCall.meta = origCall.meta;
    }
    Object.defineProperty(wrappedCall, WRAPPED_TX_CALL, { value: true });
    Object.defineProperty(pallet, method, {
      value: wrappedCall,
      configurable: true,
      writable: true,
      enumerable: true,
    });
    wrappedAny = true;
  }
  if (wrappedAny && !wrappedApiDecoratedHandlers.has(api)) {
    if (typeof api?.on === "function") {
      const rewrapHandler = () => {
        wrapComputeChannelTx(api, signer);
      };
      wrappedApiDecoratedHandlers.set(api, rewrapHandler);
      api.on("decorated", rewrapHandler);
    } else {
      wrappedApiDecoratedHandlers.set(api, null);
    }
  }
}

function collectSettleCalls(method, channelId, u8aEq, state, depth = 0) {
  if (!method || depth > 4) return;
  if (method.section === "computeChannel" && method.method === "settle") {
    if (method.args?.[0] === undefined) {
      state.corrupt = true;
      return;
    }
    try {
      if (u8aEq(toBytes(method.args[0]), channelId)) {
        state.matches.push(method);
      }
    } catch {
      state.corrupt = true;
    }
    return;
  }
  if (method.section === "utility" && BATCH_METHODS.has(method.method)) {
    const calls = method.args?.[0];
    if (calls && typeof calls[Symbol.iterator] === "function") {
      for (const inner of calls) {
        collectSettleCalls(inner, channelId, u8aEq, state, depth + 1);
      }
    }
  }
}

function findSettleCall(method, channelId, u8aEq) {
  if (!method || method.section !== "utility" || !BATCH_METHODS.has(method.method)) {
    // Non-batch calls pass through unchanged so the exact claim verification below handles them.
    return method ?? null;
  }
  const state = { matches: [], corrupt: false };
  collectSettleCalls(method, channelId, u8aEq, state);
  return !state.corrupt && state.matches.length === 1 ? state.matches[0] : null;
}

/**
 * Structured error carrying bridge failover classification and any on-chain
 * channel whose refund deadline has not yet elapsed.
 */
export class BoundedDirectError extends Error {
  constructor(bridgeCode, bridgeMessage, failoverMiner = true, channelId = undefined, refundableAfterBlock = undefined) {
    super(bridgeMessage);
    this.name = "BoundedDirectError";
    this.bridgeCode = bridgeCode;
    this.bridgeMessage = bridgeMessage;
    this.failoverMiner = failoverMiner;
    if (channelId !== undefined) {
      this.channelId = formatHashValue(channelId);
    }
    if (refundableAfterBlock !== undefined && Number.isFinite(Number(refundableAfterBlock))) {
      this.refundableAfterBlock = Number(refundableAfterBlock);
    }
  }
}

function decodeChainText(value) {
  if (value === undefined || value === null) return "";
  if (typeof value === "string" && !value.startsWith("0x")) return value;
  let bytes;
  if (typeof value === "string") {
    if (!/^0x(?:[0-9a-f]{2})*$/i.test(value)) {
      throw new Error("invalid hex in chain text field");
    }
    bytes = Uint8Array.from(value.slice(2).match(/../g) ?? [], (b) => parseInt(b, 16));
  } else if (value instanceof Uint8Array) {
    bytes = value;
  } else if (Array.isArray(value) && value.every((v) => Number.isInteger(v) && v >= 0 && v <= 255)) {
    bytes = Uint8Array.from(value);
  } else if (typeof value.toU8a === "function") {
    bytes = value.toU8a(true);
  } else {
    throw new Error("expected bytes in chain text field");
  }
  return new TextDecoder("utf-8", { fatal: true }).decode(bytes);
}

const toBytes = (v) => (typeof v === "string" ? hexToU8a(v) : v.toU8a(true));

function parseUnsignedBigInt(value) {
  if (typeof value === "number" && Number.isSafeInteger(value) && value >= 0) {
    return BigInt(value);
  }
  if (typeof value === "string" && /^\d{1,39}$/.test(value)) {
    return BigInt(value);
  }
  throw new Error("offer quantity must be an exact unsigned integer");
}

/**
 * Parse and validate one signed offer object returned by POST /session/offer
 * or a listing { data: [...] } payload.
 */
export function parseSignedOfferRow(row) {
  if (!row || typeof row !== "object") {
    throw new Error("invalid signed session offer envelope");
  }
  const raw = row.offer;
  if (
    !raw ||
    typeof raw !== "object" ||
    typeof raw.miner !== "string" ||
    !isHex(raw.modelHash, 256) ||
    !isHex(raw.enclaveKey, 256) ||
    !isHex(row.minerSignature, 512) ||
    ![raw.precision, raw.maxTurns, raw.reattestEvery, raw.capacityHint].every(Number.isSafeInteger)
  ) {
    throw new Error("invalid signed session offer row");
  }
  return {
    minerSignature: hexToU8a(row.minerSignature),
    offer: {
      miner: raw.miner,
      modelHash: hexToU8a(raw.modelHash),
      precision: raw.precision,
      enclaveKey: hexToU8a(raw.enclaveKey),
      minEscrow: parseUnsignedBigInt(raw.minEscrow),
      maxTurns: raw.maxTurns,
      maxDuration: parseUnsignedBigInt(raw.maxDuration),
      reattestEvery: raw.reattestEvery,
      capacityHint: raw.capacityHint,
      expiry: parseUnsignedBigInt(raw.expiry),
      nonce: parseUnsignedBigInt(raw.nonce),
      feeProfile: raw.feeProfile,
      forward: raw.forward,
    },
  };
}

async function readBoundedText(response, limit = MAX_OFFER_RESPONSE_BYTES) {
  if (!response.body) return "";
  const reader = response.body.getReader();
  const chunks = [];
  let size = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      if (size > limit) {
        throw new Error("offer response exceeds byte limit");
      }
      chunks.push(value);
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
  const total = new Uint8Array(size);
  let off = 0;
  for (const c of chunks) {
    total.set(c, off);
    off += c.byteLength;
  }
  return new TextDecoder().decode(total);
}

async function beforeDeadline(operation, deadlineMs, message = "operation deadline exceeded") {
  let timer;
  try {
    const result = await Promise.race([
      operation,
      new Promise((_, reject) => {
        const rem = deadlineMs - Date.now();
        if (rem <= 0) {
          reject(new Error(message));
          return;
        }
        timer = setTimeout(() => reject(new Error(message)), rem);
      }),
    ]);
    if (Date.now() > deadlineMs) {
      throw new Error(message);
    }
    return result;
  } finally {
    clearTimeout(timer);
  }
}

function isPermanentHttpOpenError(err) {
  if (err && typeof err === "object" && err.code === "MISSING_ROUTE_KEY") {
    return true;
  }
  const msg = String(err?.message || err || "");
  return /\b4(0[013456789]|1[0-9]|2[0-8])\b|another miner/i.test(msg);
}

/**
 * Build a DirectSessionRuntime that:
 * 1) Fetches and cryptographically verifies a miner's live POST /session/offer
 *    so auto-open uses one-tx openChannelWithOffer when available;
 * 2) Retries transient /session/open rejections bounded times instead of hanging;
 * 3) Bounds PendingAck and zero-turn refund waits so interactive callers fail over
 *    immediately instead of blocking ~60 minutes inside @flop-labs/sdk refund().
 */
export async function createBoundedDirectRuntime(options, deps = {}) {
  const cc = options.computeChannel ?? deps.computeChannel;
  const api = options.api;
  const signer = options.signer;
  const fetchImpl = deps.fetch ?? globalThis.fetch;
  const endpoint = String(options.endpoint || "").replace(/\/$/, "");
  const url = new URL(endpoint);
  if (url.protocol !== "https:" && !(url.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname))) {
    throw new Error("direct endpoint must use HTTPS or loopback HTTP");
  }

  const ackTimeoutMs = Number(options.ackTimeoutMs ?? 60_000);
  const openMaxRetries = Math.max(0, Number(options.openMaxRetries ?? 2));
  const openRetryDelayMs = Math.max(0, Number(options.openRetryDelayMs ?? 4_000));
  const offerTimeoutMs = Math.max(500, Number(options.offerTimeoutMs ?? 8_000));
  const closeBudgetMs = Math.max(1_000, Number(options.closeBudgetMs ?? 240_000));
  const closeDeliveryBudgetMs = Math.max(1_000, Number(options.closeDeliveryBudgetMs ?? 120_000));
  const pauseMs = Math.max(10, Number(options.pauseMs ?? 1_000));
  const via = String(options.via || "auto").toLowerCase();

  let state = {
    pendingAckStartedAt: null,
    sessionPhase: false,
    turnVerified: false,
    deferredRefund: null,
    lastChannel: null,
  };

  let viewFn = deps.view;
  let blockMs = deps.blockMs !== undefined ? BigInt(deps.blockMs) : 0n;
  let basePerTurn = deps.basePerTurn !== undefined ? BigInt(deps.basePerTurn) : 0n;
  let chain = deps.chain;
  let genesisHash = deps.genesisHash;

  if (!viewFn) {
    viewFn = async () => {
      const hash = await api.rpc.chain.getFinalizedHead();
      const [at, header] = await Promise.all([api.at(hash), api.rpc.chain.getHeader(hash)]);
      return { at, block: BigInt(header.number.toString()) };
    };
  }
  if (!chain || blockMs <= 0n || basePerTurn <= 0n || !genesisHash) {
    const initial = await viewFn();
    const constants = initial.at.consts;
    if (blockMs <= 0n) {
      blockMs = BigInt(constants.babe.expectedBlockTime.toString());
    }
    if (blockMs <= 0n) {
      throw new Error("invalid chain block time");
    }
    if (basePerTurn <= 0n) {
      basePerTurn = BigInt(constants.computeChannel.basePerTurn.toString());
    }
    if (!genesisHash) {
      genesisHash = api.genesisHash.toU8a();
    }
    if (!chain) {
      chain = new cc.ComputeChannelChainClient(new cc.FlopChainSubmitter(api, signer, true));
    }
  }

  let maxDuration = DEFAULT_DIRECT_DURATION_BLOCKS;
  if (options.maxDurationSeconds !== undefined) {
    const sec = Number(options.maxDurationSeconds);
    if (!Number.isSafeInteger(sec) || sec <= 0) {
      throw new Error("maxDurationSeconds must be a positive safe integer");
    }
    maxDuration = (BigInt(sec) * 1000n + blockMs - 1n) / blockMs;
  }

  wrapComputeChannelTx(api, signer);

  let challenge;
  const routeHeadersByChannel = new Map();
  const requireRouteHeaders = (id) => {
    const headers = routeHeadersByChannel.get(formatHashValue(id));
    if (!headers) {
      throw Object.assign(
        new Error(
          "missing x-flop-session-key route header for channel; call info(id, key, enclaveKey) first",
        ),
        { code: "MISSING_ROUTE_KEY" },
      );
    }
    return headers;
  };
  const deriveRouteKey = (enclaveKey, requireSdkHelper) => {
    if (typeof cc?.sessionRouteKey === "function") {
      return cc.sessionRouteKey(enclaveKey);
    }
    if (requireSdkHelper) {
      throw new Error("@flop-labs/sdk computeChannel.sessionRouteKey is required");
    }
    if (!(enclaveKey instanceof Uint8Array) || enclaveKey.length !== 32) {
      throw new TypeError("the miner session key (enclaveKey) must be a 32-byte Uint8Array");
    }
    return u8aToHex(enclaveKey);
  };
  const signedHeaders = (id, key) => (method, path, body) => {
    if (!challenge) {
      throw new Error("miner did not advertise a session authentication challenge");
    }
    return cc.signSessionRequest(key, id, method, path, body, challenge);
  };

  const readSnapshot = deps.snapshot
    ? deps.snapshot
    : async (id) => {
        const { at, block } = await viewFn();
        const raw = await at.query.computeChannel.channels(id);
        if (!raw.isSome) {
          return { block, channel: null };
        }
        const c = raw.unwrap();
        const queries = at.query.computeChannel;
        const [policy, authored, snapshot, accepted, forward, pinned] = await Promise.all([
          queries.channelDecodePolicies(id),
          queries.channelAuthoredOpenedAt(id),
          queries.channelCalibrationSnapshots(id),
          at.query.hwCalibration.benchmarkBurstCaps(c.miner),
          queries.forwardPositions?.(id),
          cc.runtimePinsChannelPrice(at) ? queries.channelPricePerGn(id) : undefined,
        ]);
        const current = accepted.isSome ? accepted.unwrap() : null;
        const lease = BigInt(at.consts.hwCalibration.calibrationLeaseBlocks.toString());
        const currentCap =
          current && block < BigInt(current.acceptedAt.toString()) + lease
            ? BigInt(current.capGflopsPerSec.toString())
            : null;
        return {
          block,
          channel: {
            state: c.state.type,
            miner: c.miner.toString(),
            agentKey: toBytes(c.agentKey),
            enclaveKey: toBytes(c.enclaveKey),
            modelHash: toBytes(c.modelHash),
            measuredRoot: toBytes(c.measuredRoot),
            decodePolicyHash: policy.isSome ? toBytes(policy.unwrap()) : new Uint8Array(),
            precision: cc.modelPrecisionCode(c.precision.toString()),
            escrow: BigInt(c.escrow.toString()),
            openedAt: BigInt(c.openedAt.toString()),
            maxDuration: BigInt(c.sla.maxDuration.toString()),
            authoredOpenedAt: BigInt((authored.isSome ? authored.unwrap() : c.openedAt).toString()),
            snapshotCap: snapshot.isSome ? BigInt(snapshot.unwrap().capGflopsPerSec.toString()) : null,
            currentCap,
            pricePerGn: cc.resolveChannelPricePerGn({
              forward: Boolean(forward?.isSome),
              pinned: pinned?.isSome ? BigInt(pinned.unwrap().toString()) : null,
            }),
          },
        };
      };

  const runtime = {
    chain,
    genesisHash,
    agentAddress: signer.address,
    basePerTurn,
    maxDuration,

    async resolveIdentity() {
      const { at } = await viewFn();
      const registry = at.query.modelRegistry;
      const entries = await registry.models.entries();
      const candidates = [];
      for (const [storageKey, raw] of entries) {
        if (!raw.isSome) continue;
        const entry = raw.unwrap();
        const modelHash = toBytes(storageKey.args[0]);
        const name = decodeChainText(entry.get?.("modelName") ?? entry.modelName);
        const slugMatch =
          u8aToHex(modelHash).toLowerCase() === options.model.toLowerCase() ||
          name.toLowerCase() === options.model.toLowerCase() ||
          name.split("/").pop().toLowerCase() === options.model.split("/").pop().toLowerCase();
        if (!slugMatch) continue;
        if (entry.status.toString() !== "Verified") continue;
        const policies = await registry.allowedDecodePolicies(modelHash);
        if (!policies.isSome) continue;
        const allowed = Array.from(policies.unwrap(), toBytes);
        const policy = allowed.length === 1 ? allowed[0] : undefined;
        if (!policy) continue;
        for (const precision of entry.supportedPrecisions) {
          const code = cc.modelPrecisionCode(precision.toString());
          const root = await registry.measuredRoots(modelHash, PRECISIONS[code]);
          if (!root.isSome) continue;
          candidates.push({
            requestedSlug: options.model,
            registryModel: name,
            registryVersion: decodeChainText(entry.get?.("version") ?? entry.version),
            modelHash,
            measuredRoot: toBytes(root.unwrap()),
            decodePolicyHash: policy,
            precision: code,
          });
        }
      }
      if (candidates.length !== 1) {
        throw new Error("model must resolve to one verified registry identity, measured root and decode policy");
      }
      return candidates[0];
    },

    async structuredChatOnly(identity) {
      const { at } = await viewFn();
      const archHashes = at.query.modelRegistry.modelArchHashes;
      const profiles = at.query.meteringVerifier?.hybridProfiles;
      if (!archHashes || !profiles) return false;
      const arch = await archHashes(identity.modelHash);
      return arch.isSome && (await profiles(arch.unwrap())).isSome;
    },

    async minerCalibrated() {
      const { at, block } = await viewFn();
      const calibration = at.query.hwCalibration;
      const [accepted, recoveryPending] = await Promise.all([
        calibration.benchmarkBurstCaps(options.miner),
        cc.hasPendingCalibrationRecovery(calibration, options.miner),
      ]);
      if (recoveryPending || !accepted.isSome) return false;
      const lease = BigInt(at.consts.hwCalibration.calibrationLeaseBlocks.toString());
      return block < BigInt(accepted.unwrap().acceptedAt.toString()) + lease;
    },

    async offers(identity) {
      const allowUnavailable = via === "auto";
      let response;
      try {
        response = await fetchImpl(`${endpoint}/session/offer`, {
          method: "POST",
          headers: { "content-type": "application/json", accept: "application/json" },
          body: "{}",
          redirect: "error",
          signal: AbortSignal.timeout(offerTimeoutMs),
        });
      } catch (err) {
        if (allowUnavailable) return [];
        throw err;
      }
      if (!response.ok) {
        if (allowUnavailable) return [];
        throw new Error(`miner /session/offer HTTP ${response.status}`);
      }
      let parsedJson;
      try {
        const text = await readBoundedText(response, MAX_OFFER_RESPONSE_BYTES);
        parsedJson = JSON.parse(text);
      } catch (err) {
        if (allowUnavailable) return [];
        throw err;
      }

      const rawRows = Array.isArray(parsedJson?.data) ? parsedJson.data : [parsedJson];
      await cc.ready();
      const decodeAddr =
        deps.decodeAddress ??
        options.utilCrypto?.decodeAddress ??
        (await import("@polkadot/util-crypto")).decodeAddress;
      const minerKey = decodeAddr(options.miner);
      const { at, block } = await viewFn();
      const feeProfile = await cc.newSessionOfferFeeProfile(at);
      const maxTurnsCap = Number(at.consts.computeChannel.maxSettlementTurns.toString());

      const valid = [];
      for (const row of rawRows.slice(0, 16)) {
        let signed;
        try {
          signed = parseSignedOfferRow(row);
          const { offer, minerSignature } = signed;
          if (
            offer.forward ||
            offer.feeProfile !== feeProfile ||
            !cc.u8aEq(decodeAddr(offer.miner), minerKey) ||
            offer.expiry <= block ||
            offer.maxTurns < 1 ||
            offer.maxTurns > maxTurnsCap ||
            offer.maxDuration <= 0n ||
            offer.minEscrow > options.maxFlop ||
            !cc.u8aEq(offer.modelHash, identity.modelHash) ||
            offer.precision !== identity.precision ||
            !cc.verify(minerKey, cc.sessionOfferMessage(genesisHash, offer), minerSignature)
          ) {
            continue;
          }
        } catch {
          continue;
        }
        const used = await at.query.computeChannel.usedOfferNonces(options.miner, signed.offer.nonce);
        if (used.isSome === false) {
          valid.push(signed);
        }
      }
      return valid;
    },

    nextFeeMultiplier: () => (deps.nextFeeMultiplier ? deps.nextFeeMultiplier() : cc.readNextFeeMultiplier(api)),
    specVersion: () => (deps.specVersion ? deps.specVersion() : api.runtimeVersion.specVersion.toNumber()),

    async snapshot(id) {
      const snap = await readSnapshot(id);
      const channel = snap?.channel;
      if (!channel) {
        return snap;
      }

      const refundBlock =
        channel.state === "PendingAck"
          ? channel.authoredOpenedAt + FORCE_OPEN_ACK_WINDOW_BLOCKS
          : channel.openedAt + channel.maxDuration;
      state.lastChannel = {
        channelId: formatHashValue(id),
        refundableAfterBlock: Number(refundBlock),
      };

      // If runDirectSession failed post-open with zero verified turns, its catch
      // calls await refund(). Avoid blocking ~60 minutes waiting for maxDuration.
      if (state.sessionPhase && !state.turnVerified) {
        if (channel.state === "Closed") {
          return snap;
        }
        if (snap.block > refundBlock) {
          return snap;
        }
        const chHex = formatHashValue(id);
        state.deferredRefund = {
          channelId: chHex,
          refundableAfterBlock: Number(refundBlock),
        };
        throw new BoundedDirectError(
          "miner_rejected",
          "FLOP miner rejected or failed session before turn completion; refund deferred",
          true,
          chHex,
          Number(refundBlock),
        );
      }

      if (!state.sessionPhase && channel.state === "PendingAck") {
        const ackDeadline = channel.authoredOpenedAt + FORCE_OPEN_ACK_WINDOW_BLOCKS;
        if (snap.block > ackDeadline) {
          return snap;
        }
        if (state.pendingAckStartedAt === null) {
          state.pendingAckStartedAt = Date.now();
        } else if (Date.now() - state.pendingAckStartedAt >= ackTimeoutMs) {
          const chHex = formatHashValue(id);
          state.deferredRefund = {
            channelId: chHex,
            refundableAfterBlock: Number(ackDeadline),
          };
          throw new BoundedDirectError(
            "miner_rejected",
            "FLOP miner acknowledgement timed out; refund deferred",
            true,
            chHex,
            Number(ackDeadline),
          );
        }
      }

      return snap;
    },

    pause: () => new Promise((resolve) => setTimeout(resolve, pauseMs)),

    async info(id, key, enclaveKey) {
      state.sessionPhase = true;
      const channelKey = formatHashValue(id);
      const routeKey = deriveRouteKey(enclaveKey, !deps.info);
      const routeHeaders = { "x-flop-session-key": routeKey };
      routeHeadersByChannel.set(channelKey, routeHeaders);
      if (deps.info) {
        return deps.info(id, key, enclaveKey);
      }
      const probe = await fetchImpl(`${endpoint}/session/info`, {
        headers: { "x-flop-session-key": routeKey },
        redirect: "error",
        signal: AbortSignal.timeout(10_000),
      });
      challenge = probe.headers.get("x-flop-session-challenge") ?? undefined;
      await probe.body?.cancel();
      return cc.fetchMinerSessionInfo(
        endpoint,
        { ...routeHeaders, ...signedHeaders(id, key)("GET", "/session/info", "") },
        AbortSignal.timeout(30_000),
      );
    },

    transport(id, key) {
      state.sessionPhase = true;
      if (deps.transport) {
        return deps.transport(id, key);
      }
      const tr = new cc.HttpSessionTransport(endpoint, 60_000, {
        headers: requireRouteHeaders(id),
        requestHeaders: signedHeaders(id, key),
      });
      tr.bind(id);
      return tr;
    },

    async open(id, key) {
      state.sessionPhase = true;
      const openFn = deps.open
        ? deps.open
        : (cid, k) =>
            cc.notifyMinerOpen(
              endpoint,
              cid,
              k.publicKey,
              requireRouteHeaders(cid),
              AbortSignal.timeout(30_000),
              signedHeaders(cid, k),
            );
      let lastErr;
      for (let attempt = 0; attempt <= openMaxRetries; attempt++) {
        try {
          await openFn(id, key);
          return;
        } catch (err) {
          lastErr = err;
          if (isPermanentHttpOpenError(err) || attempt === openMaxRetries) {
            throw err;
          }
          if (openRetryDelayMs > 0) {
            await new Promise((resolve) => setTimeout(resolve, openRetryDelayMs));
          }
        }
      }
      throw lastErr;
    },

    async close(claim, key, fromBlock) {
      if (deps.close) {
        return deps.close(claim, key, fromBlock);
      }
      const enteredAt = Date.now();
      const snap = await beforeDeadline(viewFn(), enteredAt + 30_000, "cooperative settlement lookup timed out");
      const raw = await beforeDeadline(
        snap.at.query.computeChannel.channels(claim.channelId),
        enteredAt + 30_000,
        "cooperative channel query timed out",
      );
      if (!raw.isSome) {
        throw new Error("channel unavailable at finalized head");
      }
      const ch = raw.unwrap();
      const end = BigInt(ch.openedAt.toString()) + BigInt(ch.sla.maxDuration.toString());
      const remaining = end > snap.block ? end - snap.block : 0n;
      const lifetimeBudgetMs = Number(remaining * blockMs + 60_000n);
      const deadlineMs = enteredAt + Math.min(closeBudgetMs, Math.max(30_000, lifetimeBudgetMs));
      const nextStepDeadline = () => Math.min(deadlineMs, Date.now() + 60_000);

      let result;
      let deliveryError;
      try {
        const dDeadline = Math.min(deadlineMs, Date.now() + closeDeliveryBudgetMs);
        const notifySignal = AbortSignal.timeout(Math.max(1, dDeadline - Date.now()));
        result = await beforeDeadline(
          deps.notifyMinerClose
            ? deps.notifyMinerClose(endpoint, claim, key, notifySignal)
            : cc.notifyMinerClose(
                endpoint,
                claim,
                requireRouteHeaders(claim.channelId),
                notifySignal,
                signedHeaders(claim.channelId, key),
              ),
          dDeadline,
          "cooperative close delivery timed out",
        );
      } catch (err) {
        deliveryError = err;
      }
      if (result === null) {
        return null;
      }

      let nextBlock = fromBlock ?? snap.block;
      try {
        while (Date.now() < deadlineMs) {
          const { block } = await beforeDeadline(viewFn(), nextStepDeadline());
          while (nextBlock <= block) {
            const heights = [];
            while (heights.length < 8 && nextBlock <= block) {
              heights.push(nextBlock++);
            }
            const pages = await beforeDeadline(
              Promise.all(
                heights.map(async (height) => {
                  const hash = await api.rpc.chain.getBlockHash(height);
                  const at = await api.at(hash);
                  return { hash, events: await at.query.system.events() };
                }),
              ),
              nextStepDeadline(),
            );
            for (const page of pages) {
              for (const { event, phase } of page.events) {
                if (
                  event.section !== "computeChannel" ||
                  !["Settled", "TimedOutRefunded", "ForceOpenExpired", "AuditDataForfeited"].includes(event.method) ||
                  !cc.u8aEq(toBytes(event.data[0]), claim.channelId)
                ) {
                  continue;
                }
                const signedBlock = await beforeDeadline(api.rpc.chain.getBlock(page.hash), nextStepDeadline());
                const extrinsic = signedBlock.block.extrinsics[phase.asApplyExtrinsic.toNumber()];
                const txHash = extrinsic.hash.toHex();
                if (event.method !== "Settled") {
                  throw Object.assign(new Error(`channel terminal outcome: ${event.method} (transaction ${txHash})`, { cause: deliveryError }), {
                    code: "TERMINAL_OUTCOME",
                  });
                }
                const aggregateGn = BigInt(event.data[3].toString());
                const call = findSettleCall(extrinsic.method, claim.channelId, cc.u8aEq);
                if (!call) {
                  throw new Error("finalized settlement does not match the verified claim");
                }
                const ref = call.args?.[5];
                const publishedRef = ref?.isSome ? ref.unwrap() : null;
                if (
                  call.section !== "computeChannel" ||
                  call.method !== "settle" ||
                  !cc.u8aEq(toBytes(call.args[0]), claim.channelId) ||
                  !cc.u8aEq(toBytes(call.args[1]), claim.finalRoot) ||
                  BigInt(call.args[2].toString()) !== claim.aggregateGn ||
                  !cc.u8aEq(toBytes(call.args[3]), claim.claimedMeasuredRoot) ||
                  !cc.u8aEq(toBytes(call.args[4]), claim.agentReceiptSig) ||
                  (claim.transcriptRef !== null &&
                    (!publishedRef ||
                      !cc.u8aEq(toBytes(publishedRef.commitment), claim.transcriptRef.commitment) ||
                      Number(publishedRef.providerId.toString()) !== claim.transcriptRef.providerId ||
                      publishedRef.retention.toString() !== claim.transcriptRef.retention)) ||
                  aggregateGn !== claim.aggregateGn ||
                  !event.data[4].isTrue ||
                  (result && txHash !== result.txHash)
                ) {
                  throw new Error("finalized settlement does not match the verified claim");
                }
                return {
                  channelId: claim.channelId,
                  minerPaid: BigInt(event.data[1].toString()),
                  burned: BigInt(event.data[2].toString()),
                  aggregateGn,
                  cooperative: true,
                  txHash,
                };
              }
            }
          }
          await new Promise((resolve) => setTimeout(resolve, Math.min(1_000, Math.max(1, nextStepDeadline() - Date.now()))));
        }
      } catch (scanErr) {
        if (scanErr && typeof scanErr === "object" && scanErr.code === "TERMINAL_OUTCOME") {
          throw scanErr;
        }
        throw Object.assign(new AggregateError(deliveryError ? [deliveryError, scanErr] : [scanErr], "cooperative close and reconciliation failed"), {
          code: "RECONCILIATION_UNKNOWN",
        });
      }
      throw Object.assign(new Error("cooperative settlement was not finalized within bounded wait", { cause: deliveryError }), {
        code: "RECONCILIATION_UNKNOWN",
      });
    },
  };

  return {
    runtime,
    markTurnVerified(channelId) {
      state.turnVerified = true;
      if (channelId !== undefined && !state.lastChannel) {
        state.lastChannel = {
          channelId: formatHashValue(channelId),
          refundableAfterBlock: null,
        };
      }
    },
    getDeferredRefund() {
      return state.deferredRefund;
    },
    getPostTurnContext() {
      return {
        turnVerified: state.turnVerified,
        channelId: state.lastChannel?.channelId ?? null,
        refundableAfterBlock: state.lastChannel?.refundableAfterBlock ?? null,
      };
    },
  };
}
