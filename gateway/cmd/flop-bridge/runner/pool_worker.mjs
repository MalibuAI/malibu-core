import { createHash } from "node:crypto";
import { realpathSync } from "node:fs";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { pathToFileURL } from "node:url";
import { parseSignedOfferRow, wrapComputeChannelTx } from "./bounded_runtime.mjs";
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

const PRECISIONS = ["FP32", "FP16", "BF16", "INT8", "INT4", "Mixed"];
const CLOSE_TIMEOUT_MS = 30_000;
const DEFAULT_SHUTDOWN_DRAIN_TIMEOUT_MS = 5_000;
const MAX_OFFER_PROBE_BYTES = 256 * 1024;
const MAX_MULTI_POLICY_CANDIDATES = 8;
const DEFAULT_MULTI_POLICY_PROBE_TIMEOUT_MS = 10_000;

function createMutex() {
  let tail = Promise.resolve();
  return {
    acquire() {
      let release;
      const next = new Promise((resolve) => {
        release = resolve;
      });
      const prev = tail;
      tail = tail.then(() => next);
      return prev.then(() => {
        let released = false;
        return () => {
          if (!released) {
            released = true;
            release();
          }
        };
      });
    },
  };
}

// Serializes on-chain spend preparation + broadcast across all slots sharing a
// single buyer wallet without any wall-clock timer race:
//   - prepare() acquires walletSpendMutex, runs checkBeforeSpend(), and delegates
//     to baseSubmitter.prepare() (which reads accountNextIndex and signs locally).
//   - walletSpendMutex remains held across journal.reserve() and prepared.send()
//     so no concurrent slot can ever read the same accountNextIndex while a
//     prepared extrinsic is still live.
//   - If journal.reserve() or the enclosing LongSession.open()/turn() unwinds
//     with an error before prepared.send() is called, abortPendingPrepared()
//     deterministically marks the prepared spend aborted (preventing any late
//     send()), invokes optional cancel()/discard() cleanup hooks, and releases
//     walletSpendMutex immediately.
function createSerializedSubmitter(baseSubmitter, walletSpendMutex, onBeforeSpend, assertNotCanceled) {
  const target = baseSubmitter && typeof baseSubmitter === "object" ? baseSubmitter : {};
  let pendingAbort = null;

  function abortPendingPrepared() {
    if (pendingAbort) {
      const fn = pendingAbort;
      pendingAbort = null;
      fn();
    }
  }

  async function prepare(pallet, method, args) {
    if (pendingAbort !== null) {
      abortPendingPrepared();
      throw new Error("cannot prepare a second spend before sending or aborting the pending spend");
    }
    const releaseSpend = await walletSpendMutex.acquire();
    let prepared;
    try {
      if (typeof assertNotCanceled === "function") {
        assertNotCanceled();
      }
      if (typeof onBeforeSpend === "function") {
        await onBeforeSpend();
      }
      if (typeof assertNotCanceled === "function") {
        assertNotCanceled();
      }
      if (typeof target.prepare !== "function") {
        throw new Error("submitter does not implement prepare()");
      }
      prepared = await target.prepare(pallet, method, args);
    } catch (err) {
      releaseSpend();
      throw err;
    }

    let aborted = false;
    let released = false;
    let sendCalled = false;
    const onceRelease = () => {
      if (released) return;
      released = true;
      if (pendingAbort === abortThis) {
        pendingAbort = null;
      }
      releaseSpend();
    };
    const abortThis = () => {
      if (sendCalled || released) return;
      aborted = true;
      try {
        prepared?.cancel?.();
        prepared?.discard?.();
      } catch {
        // Ignore optional cleanup hook errors on aborted prepared spend.
      }
      onceRelease();
    };
    pendingAbort = abortThis;

    const proto =
      prepared && typeof prepared === "object" ? Object.getPrototypeOf(prepared) : Object.prototype;
    return Object.assign(Object.create(proto), prepared, {
      async send() {
        if (aborted) {
          throw new Error("prepared spend aborted before send");
        }
        if (sendCalled) {
          throw new Error("prepared spend already sent");
        }
        if (typeof assertNotCanceled === "function") {
          try {
            assertNotCanceled();
          } catch (err) {
            abortThis();
            throw err;
          }
        }
        sendCalled = true;
        if (pendingAbort === abortThis) {
          pendingAbort = null;
        }
        try {
          return await prepared.send();
        } finally {
          onceRelease();
        }
      },
    });
  }

  async function submit(pallet, method, args) {
    if (typeof target.prepare === "function") {
      const prepared = await prepare(pallet, method, args);
      return await prepared.send();
    }
    const releaseSpend = await walletSpendMutex.acquire();
    try {
      if (typeof assertNotCanceled === "function") {
        assertNotCanceled();
      }
      if (typeof onBeforeSpend === "function") {
        await onBeforeSpend();
      }
      if (typeof assertNotCanceled === "function") {
        assertNotCanceled();
      }
      return await target.submit(pallet, method, args);
    } finally {
      releaseSpend();
    }
  }

  const proxy = new Proxy(
    {},
    {
      get(_stub, prop) {
        if (prop === "prepare") return prepare;
        if (prop === "submit") return submit;
        if (prop === "abortPendingPrepared") return abortPendingPrepared;
        const val = target[prop];
        return typeof val === "function" ? val.bind(target) : val;
      },
      has(_stub, prop) {
        if (prop === "prepare" || prop === "submit" || prop === "abortPendingPrepared") return true;
        return prop in target;
      },
    },
  );
  return { submitter: proxy, abortPendingPrepared };
}

function wrapJournalWithSpendAbort(baseJournal, abortPendingPrepared) {
  if (!baseJournal || typeof baseJournal !== "object" || typeof baseJournal.reserve !== "function") {
    return baseJournal;
  }
  return new Proxy(
    {},
    {
      get(_stub, prop) {
        if (prop === "reserve") {
          return async (...args) => {
            try {
              return await baseJournal.reserve(...args);
            } catch (err) {
              abortPendingPrepared();
              throw err;
            }
          };
        }
        const val = baseJournal[prop];
        return typeof val === "function" ? val.bind(baseJournal) : val;
      },
      has(_stub, prop) {
        return prop in baseJournal;
      },
    },
  );
}

function isAllowedOfferEndpoint(raw) {
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || (u.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(u.hostname));
  } catch {
    return false;
  }
}

function resolveGenesisBytes(raw) {
  if (raw instanceof Uint8Array && raw.length === 32) return raw;
  const u8a = raw?.toU8a?.();
  if (u8a instanceof Uint8Array && u8a.length === 32) return u8a;
  const hex = typeof raw === "string" ? raw : raw?.toHex?.();
  return typeof hex === "string" && /^0x[0-9a-f]{64}$/i.test(hex) ? toBytes(hex) : undefined;
}

async function readBoundedOfferJson(resp) {
  if (typeof resp?.body?.getReader === "function") {
    const reader = resp.body.getReader();
    const chunks = [];
    let size = 0;
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        size += value.byteLength;
        if (size > MAX_OFFER_PROBE_BYTES) throw new Error("offer response exceeds byte limit");
        chunks.push(value);
      }
    } finally {
      await reader.cancel().catch(() => {});
    }
    const buf = new Uint8Array(size);
    let off = 0;
    for (const c of chunks) {
      buf.set(c, off);
      off += c.byteLength;
    }
    return size ? JSON.parse(new TextDecoder().decode(buf)) : null;
  }
  const text = typeof resp?.text === "function" ? await resp.text() : "";
  if (Buffer.byteLength(text, "utf8") > MAX_OFFER_PROBE_BYTES) throw new Error("offer response exceeds byte limit");
  return text ? JSON.parse(text) : null;
}

class PoolStopError extends Error {
  constructor(bridgeCode, bridgeMessage, failoverMiner = false) {
    super(bridgeMessage);
    this.bridgeCode = bridgeCode;
    this.bridgeMessage = bridgeMessage;
    this.failoverMiner = failoverMiner;
  }
}

function toBytes(v) {
  if (v instanceof Uint8Array) return v;
  if (typeof v === "string") {
    const clean = v.startsWith("0x") ? v.slice(2) : v;
    const out = new Uint8Array(clean.length / 2);
    for (let i = 0; i < out.length; i++) {
      out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
    }
    return out;
  }
  return v.toU8a(true);
}

function u8aToHex(bytes) {
  return `0x${Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("")}`;
}

function decodeChainText(value) {
  if (value === undefined || value === null) return "";
  if (typeof value === "string" && !value.startsWith("0x")) return value;
  const bytes = toBytes(value);
  return new TextDecoder("utf-8", { fatal: true }).decode(bytes);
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
  throw new PoolStopError("unavailable", "buyer wallet credentials missing", false);
}

export async function resolveModelIdentity(api, model, computeChannel, peerOpts = {}) {
  const hash = await api.rpc.chain.getFinalizedHead();
  const at = await api.at(hash);
  const registry = at.query.modelRegistry;
  const entries = await registry.models.entries();
  // @flop-labs/sdk@0.19.0 compares requestedSlug in lowercase (qwen4-chat, metered-pricing)
  // and hashes both requestedSlug and backendModelName in modelIdentityHash().
  const requestedSlug = String(model).trim().toLowerCase();
  const candidates = [];
  const multiPolicyCandidates = [];
  for (const [storageKey, raw] of entries) {
    if (!raw.isSome) continue;
    const entry = raw.unwrap();
    const modelHash = toBytes(storageKey.args[0]);
    const name = decodeChainText(entry.get?.("modelName") ?? entry.modelName);
    const slugMatch =
      u8aToHex(modelHash).toLowerCase() === requestedSlug ||
      name.toLowerCase() === requestedSlug ||
      name.split("/").pop().toLowerCase() === requestedSlug.split("/").pop();
    if (!slugMatch || entry.status.toString() !== "Verified") continue;
    const policies = await registry.allowedDecodePolicies(modelHash);
    if (!policies.isSome) continue;
    const allowed = Array.from(policies.unwrap(), toBytes);
    if (allowed.length === 0) continue;
    const registryVersion = decodeChainText(entry.get?.("version") ?? entry.version);
    for (const precision of entry.supportedPrecisions) {
      const code = computeChannel.modelPrecisionCode(precision.toString());
      const root = await registry.measuredRoots(modelHash, PRECISIONS[code]);
      if (!root.isSome) continue;
      const base = {
        requestedSlug,
        registryModel: name,
        registryVersion,
        modelHash,
        measuredRoot: toBytes(root.unwrap()),
        precision: code,
        backendModelName: name,
      };
      if (allowed.length === 1) {
        candidates.push({ ...base, decodePolicyHash: allowed[0] });
      } else {
        for (const policy of allowed) {
          multiPolicyCandidates.push({ ...base, decodePolicyHash: policy });
        }
      }
    }
  }
  if (
    candidates.length === 0 &&
    multiPolicyCandidates.length > 0 &&
    multiPolicyCandidates.length <= MAX_MULTI_POLICY_CANDIDATES
  ) {
    const opts = peerOpts && typeof peerOpts === "object" ? peerOpts : {};
    const probeBudgetMs = Math.max(1, Number(opts.probeTimeoutMs ?? DEFAULT_MULTI_POLICY_PROBE_TIMEOUT_MS));
    const probeSignal = AbortSignal.timeout(probeBudgetMs);
    const fetchProven = opts.fetchProvenSessionInfo ?? computeChannel?.fetchProvenSessionInfo;
    const fetchImpl = opts.fetchFn ?? globalThis.fetch;
    const endpoint = typeof opts.endpoint === "string" ? opts.endpoint.trim().replace(/\/$/, "") : "";
    let enclaveKey =
      opts.enclaveKey instanceof Uint8Array && opts.enclaveKey.length === 32
        ? opts.enclaveKey
        : typeof opts.enclaveKey === "string" && /^0x[0-9a-f]{64}$/i.test(opts.enclaveKey)
          ? toBytes(opts.enclaveKey)
          : undefined;
    if (!enclaveKey && endpoint && isAllowedOfferEndpoint(endpoint) && typeof fetchImpl === "function") {
      try {
        const resp = await fetchImpl(`${endpoint}/session/offer`, {
          method: "POST",
          headers: { "content-type": "application/json", accept: "application/json" },
          body: "{}",
          redirect: "error",
          signal: AbortSignal.any([probeSignal, AbortSignal.timeout(5_000)]),
        });
        if (resp?.ok) {
          const parsed = await readBoundedOfferJson(resp);
          const rows = Array.isArray(parsed?.data) ? parsed.data : parsed ? [parsed] : [];
          for (const row of rows.slice(0, 16)) {
            try {
              enclaveKey = parseSignedOfferRow(row).offer.enclaveKey;
              break;
            } catch {
              // Ignore malformed offer row during optional enclaveKey probe.
            }
          }
        } else {
          await resp?.body?.cancel?.().catch(() => {});
        }
      } catch {
        // Optional probe failure falls through cleanly; final strict check fails closed.
      }
    }
    const genesisHash = resolveGenesisBytes(opts.genesisHash ?? api?.genesisHash);
    if (
      typeof fetchProven === "function" &&
      endpoint &&
      isAllowedOfferEndpoint(endpoint) &&
      typeof opts.miner === "string" &&
      opts.miner.trim() &&
      enclaveKey?.length === 32 &&
      genesisHash?.length === 32
    ) {
      const minerAddress = opts.miner.trim();
      const decodeAddr = opts.decodeAddress ?? (await import("@polkadot/util-crypto")).decodeAddress;
      const account = decodeAddr(minerAddress);
      for (const cand of multiPolicyCandidates) {
        if (probeSignal.aborted) break;
        try {
          await fetchProven(
            endpoint,
            { genesisHash, account, minerAddress, enclaveKey, modelIdentity: cand },
            fetchImpl,
            probeSignal,
            1,
          );
          candidates.push(cand);
        } catch {
          // Non-matching decodePolicyHash/precision for this miner's pinned identity.
        }
      }
    }
  }
  if (candidates.length !== 1) {
    throw new Error("model must resolve to one verified registry identity, measured root and decode policy");
  }
  return candidates[0];
}

function sessionKey(model, miner) {
  return `${String(model || "").trim().toLowerCase()}\n${String(miner || "").trim()}`;
}

function slotHash(key) {
  return createHash("sha256").update(key).digest("hex").slice(0, 24);
}

async function closeWithTimeout(session, timeoutMs = CLOSE_TIMEOUT_MS) {
  if (!session || typeof session.close !== "function") return;
  let timer;
  try {
    await Promise.race([
      Promise.resolve(session.close()),
      new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error("session close timed out")), timeoutMs);
      }),
    ]);
  } catch {
    // Cooperative close failed or timed out; session leaves channel for timeout refund.
  } finally {
    clearTimeout(timer);
  }
}

function defaultWorstCaseTurnGn(envelope, encodeEnvelope) {
  let bytes = 0;
  if (typeof encodeEnvelope === "function") {
    try {
      bytes = encodeEnvelope(envelope).length;
    } catch {
      bytes = Buffer.byteLength(JSON.stringify(envelope), "utf8");
    }
  } else {
    bytes = Buffer.byteLength(JSON.stringify(envelope), "utf8");
  }
  const maxTokens = Math.max(1, Number(envelope?.max_tokens || 1024));
  return BigInt(Math.max(1, bytes + maxTokens));
}

/**
 * Create an in-memory pooled LongSession worker handler.
 * Accepts injectable SDK dependencies for unit testing.
 */
export function createPoolWorker(deps = {}) {
  const now = deps.now ?? (() => Date.now());
  const sessions = new Map(); // key -> { key, model, miner, endpoint, session, turns, maxTurns, inUse, createdAt, lastUsedAt, signalHolder }
  const walletSpendMutex = createMutex();
  const slotTails = new Map(); // key -> Promise
  const slotWaiters = new Map(); // key -> active + waiting count
  const openingSlots = new Set(); // keys currently reserved for channel open
  const activeTurns = new Map(); // msg.id -> AbortController
  const inFlightOps = new Set(); // active turn/prewarm/evict/status Promises
  let initialized = false;
  let shuttingDownWorker = false;
  let client = null;
  let api = null;
  let pair = null;
  let sdkRef = null;
  let cfg = null;
  const queuedIds = new Set();
  const canceledIds = new Set();

  function isSlotBusy(key) {
    const entry = sessions.get(key);
    return (slotWaiters.get(key) ?? 0) > 0 || (entry?.inUse ?? 0) > 0;
  }

  async function withSlotLock(key, fn) {
    slotWaiters.set(key, (slotWaiters.get(key) ?? 0) + 1);
    const prev = slotTails.get(key) ?? Promise.resolve();
    let release;
    const gate = new Promise((resolve) => {
      release = resolve;
    });
    const tail = prev.then(() => gate);
    slotTails.set(key, tail);
    await prev;
    try {
      return await fn();
    } finally {
      const rem = (slotWaiters.get(key) ?? 1) - 1;
      if (rem <= 0) {
        slotWaiters.delete(key);
      } else {
        slotWaiters.set(key, rem);
      }
      release();
      if (slotTails.get(key) === tail) {
        slotTails.delete(key);
      }
    }
  }

  function activeSessionList() {
    return Array.from(sessions.values()).map((e) => ({
      model: e.model,
      miner: e.miner,
      turns: e.turns,
      last_used_at: e.lastUsedAt,
    }));
  }

  async function closeEntry(key) {
    const entry = sessions.get(key);
    if (!entry) return false;
    sessions.delete(key);
    await closeWithTimeout(entry.session, deps.closeTimeoutMs ?? CLOSE_TIMEOUT_MS);
    return true;
  }

  async function closeDetachedWithSlotLock(victimKey, victimEntry) {
    return await withSlotLock(victimKey, async () => {
      await closeWithTimeout(victimEntry.session, deps.closeTimeoutMs ?? CLOSE_TIMEOUT_MS);
    });
  }

  async function reapExpired() {
    if (!cfg) return;
    const cutoff = now() - cfg.idleTtlMs;
    const closePromises = [];
    for (const [key, entry] of sessions.entries()) {
      if (isSlotBusy(key)) continue;
      if (entry.lastUsedAt <= cutoff || entry.turns >= (entry.maxTurns ?? cfg.maxTurnsPerSession)) {
        sessions.delete(key);
        // Register withSlotLock(key) synchronously on detach so any subsequent
        // reopen for the same (model, miner) waits until close finishes before
        // touching that slot's FileSpendJournal directory.
        closePromises.push(closeDetachedWithSlotLock(key, entry));
      }
    }
    if (closePromises.length > 0) {
      await Promise.all(closePromises);
    }
  }

  async function reserveSlotForOpen(openingKey) {
    if (sessions.has(openingKey) || openingSlots.has(openingKey)) {
      return;
    }
    const needed = sessions.size + openingSlots.size - cfg.maxSessions + 1;
    if (needed > 0) {
      const idleEntries = [];
      for (const [key, entry] of sessions.entries()) {
        if (!isSlotBusy(key)) {
          idleEntries.push([key, entry]);
        }
      }
      if (idleEntries.length < needed) {
        throw new PoolStopError("server_busy", "all pooled FLOP session slots are busy", false);
      }
      idleEntries.sort((a, b) => a[1].lastUsedAt - b[1].lastUsedAt);
      const victims = idleEntries.slice(0, needed);
      const closePromises = [];
      for (const [victimKey, victimEntry] of victims) {
        sessions.delete(victimKey);
        closePromises.push(closeDetachedWithSlotLock(victimKey, victimEntry));
      }
      openingSlots.add(openingKey);
      try {
        await Promise.all(closePromises);
      } catch (err) {
        openingSlots.delete(openingKey);
        throw err;
      }
      return;
    }
    openingSlots.add(openingKey);
  }

  async function checkBeforeSpend(escrowFlop) {
    if (!api) return;
    if (api?.query?.transactionPayment?.nextFeeMultiplier) {
      const currentMultiplierRaw = await api.query.transactionPayment.nextFeeMultiplier();
      const feeCheck = checkFeeMultiplier(
        currentMultiplierRaw?.toString?.() ?? currentMultiplierRaw,
        cfg.maxFeeMultiplier,
      );
      if (!feeCheck.ok) {
        throw new PoolStopError("fee_too_high", "FLOP fee multiplier exceeds configured limit", false);
      }
    }
    if (api?.query?.system?.account) {
      let feeReserveWei = 0n;
      if (api?.tx) {
        const { feeWei, failed } = await estimateOpenFeeWei(api, pair.address);
        if (feeWei === null) {
          throw new PoolStopError(
            "fee_too_high",
            `FLOP channel open fee could not be estimated (${failed.join(", ")}); refusing to open`,
            false,
          );
        }
        feeReserveWei = feeWei;
      }
      const accountInfo = await api.query.system.account(pair.address);
      const spendableWei = extractSpendableWei(accountInfo);
      const balCheck = checkSpendableBalance(spendableWei, escrowFlop, cfg.balanceFloorFlop, feeReserveWei);
      if (!balCheck.ok) {
        throw new PoolStopError(
          "insufficient_balance",
          "FLOP buyer wallet balance is below required escrow, floor and open fee",
          false,
        );
      }
    }
  }

  async function openPooledSession(req) {
    const cc = sdkRef.computeChannel;
    const key = sessionKey(req.model, req.miner);
    const slot = slotHash(key);
    const slotDir = path.join(cfg.journalDir, "slots", slot);
    const payersRoot = path.join(cfg.journalDir, "payers", slot);
    await fs.mkdir(slotDir, { recursive: true, mode: 0o700 });
    await fs.mkdir(payersRoot, { recursive: true, mode: 0o700 });

    const genesisHex = formatHashValue(api?.genesisHash?.toU8a?.() ?? api?.genesisHash);
    const baseJournal = deps.journalFactory
      ? deps.journalFactory(slotDir, genesisHex, pair.address, payersRoot)
      : new cc.FileSpendJournal(slotDir, genesisHex, pair.address, { payersRoot });

    const escrowFlop = Number(req.escrowFlop ?? cfg.maxChannelFlop);
    const signalHolder = { current: undefined };
    const opState = { currentMsgId: req.id ?? null };
    const assertNotCanceled = () => {
      if (!initialized || shuttingDownWorker) {
        throw new PoolStopError("unavailable", "pool worker is shutting down", false);
      }
      const activeId = opState.currentMsgId;
      if (
        (activeId !== undefined && activeId !== null && canceledIds.delete(activeId)) ||
        signalHolder.current?.aborted
      ) {
        if (activeId !== undefined && activeId !== null) {
          queuedIds.delete(activeId);
        }
        throw new PoolStopError("timeout", "spend canceled before broadcast", true);
      }
    };

    // Non-delegate FlopChainSubmitter (waitForFinality=true). Never enable local delegate mode here.
    // Serialize ONLY on-chain spend preparation + submission across all slots on this buyer wallet.
    const baseSubmitter = deps.submitterFactory
      ? deps.submitterFactory(api, pair)
      : new cc.FlopChainSubmitter(api, pair, true);
    const { submitter, abortPendingPrepared } = createSerializedSubmitter(
      baseSubmitter,
      walletSpendMutex,
      () => checkBeforeSpend(escrowFlop),
      assertNotCanceled,
    );
    const journal = wrapJournalWithSpendAbort(baseJournal, abortPendingPrepared);

    let preprobedOffer;
    if (req.signedOffer) {
      try {
        preprobedOffer = parseSignedOfferRow(req.signedOffer);
      } catch {
        preprobedOffer = undefined;
      }
    }

    const peerOpts = {
      endpoint: req.endpoint,
      miner: req.miner,
      enclaveKey: preprobedOffer?.offer?.enclaveKey,
      genesisHash: resolveGenesisBytes(api?.genesisHash),
      decodeAddress: deps.decodeAddress,
      fetchFn: deps.fetch,
      fetchProvenSessionInfo: deps.fetchProvenSessionInfo ?? cc?.fetchProvenSessionInfo,
    };
    const modelIdentity = deps.resolveModelIdentity
      ? await deps.resolveModelIdentity(api, req.model, cc, peerOpts)
      : await resolveModelIdentity(api, req.model, cc, peerOpts);

    const maxChannelFlop = Math.max(cfg.maxChannelFlop, escrowFlop);
    const toPlanck = sdkRef.flopToRaw ?? flopToWeiBigInt;
    const maxChannelPlanck = toPlanck(maxChannelFlop);
    const budgetPlanck = toPlanck(cfg.budgetFlop);
    const maxFeeMultiplierRaw = feeMultiplierToFixedU128(cfg.maxFeeMultiplier);
    const worstFn = deps.worstCaseTurnGn
      ? deps.worstCaseTurnGn
      : (env) => defaultWorstCaseTurnGn(env, cc.encodeChatTurnEnvelope);

    const openCfg = {
      api,
      submitter,
      journal,
      miner: req.miner,
      endpoint: req.endpoint,
      modelIdentity,
      windowSeconds: cfg.windowSeconds,
      minOfferWindowSeconds: cfg.minOfferWindowSeconds,
      maxLockSeconds: cfg.maxLockSeconds,
      maxChannelPlanck,
      topUpPlanck: "required",
      budgetPlanck,
      maxFeeMultiplierRaw,
      maxTurns: cfg.maxTurnsPerSession,
      turnTimeoutSeconds: cfg.turnTimeoutSeconds,
      worstCaseTurnGn: worstFn,
      // Explicitly keep walletEvidence disabled: @flop-labs/sdk@0.19.0
      // wallet-reconciliation.js strictly rejects nonzero priority tips.
      walletEvidence: false,
      get turnSignal() {
        return signalHolder.current;
      },
      beforeSpend: undefined,
    };
    if (cfg.indexerUrl) {
      openCfg.indexerUrl = cfg.indexerUrl;
    }

    const runtimeFactory = deps.runtimeFactory ?? cc.createLongSessionRuntime;
    if (preprobedOffer && typeof runtimeFactory === "function") {
      const baseRt = await runtimeFactory(openCfg);
      let pendingOffer = preprobedOffer;
      openCfg.runtime = {
        ...baseRt,
        async offers(identity) {
          const seed = pendingOffer;
          pendingOffer = undefined;
          let listed = [];
          try {
            const rawListed = await baseRt.offers?.(identity);
            listed = Array.isArray(rawListed) ? rawListed : [];
          } catch (err) {
            if (!seed) throw err;
          }
          return seed ? [seed, ...listed] : listed;
        },
      };
    }

    let session;
    try {
      session = await cc.LongSession.open(openCfg);
    } finally {
      abortPendingPrepared();
      opState.currentMsgId = null;
    }
    if (!initialized || shuttingDownWorker) {
      openingSlots.delete(key);
      await closeWithTimeout(session, deps.closeTimeoutMs ?? CLOSE_TIMEOUT_MS);
      throw new PoolStopError("unavailable", "pool worker shut down during channel open", false);
    }
    const rawOfferMax = preprobedOffer?.offer?.maxTurns;
    const offerMaxTurns = Number.isInteger(rawOfferMax) && rawOfferMax >= 1 ? rawOfferMax : undefined;
    const maxTurns = offerMaxTurns ? Math.min(cfg.maxTurnsPerSession, offerMaxTurns) : cfg.maxTurnsPerSession;

    const ts = now();
    const entry = {
      key,
      model: req.model,
      miner: req.miner,
      endpoint: req.endpoint,
      session,
      signalHolder,
      opState,
      abortPendingPrepared,
      turns: 0,
      maxTurns,
      inUse: 0,
      createdAt: ts,
      lastUsedAt: ts,
    };
    openingSlots.delete(key);
    sessions.set(key, entry);
    return entry;
  }

  async function handleInit(msg) {
    if (initialized) {
      return { id: msg.id, ok: true, payer: pair?.address ?? "" };
    }
    const c = msg.config || {};
    const sdk = await (deps.sdk ?? import("@flop-labs/sdk"));
    sdkRef = sdk;
    if (deps.signer) {
      pair = deps.signer;
    } else {
      const [keyringMod, utilCryptoMod] = await Promise.all([
        deps.keyring ?? import("@polkadot/keyring"),
        deps.utilCrypto ?? import("@polkadot/util-crypto"),
      ]);
      pair = await loadSigner(c.wallet, keyringMod, utilCryptoMod);
    }

    const network = c.network || "testnet";
    const profile = sdk.getFlopNetworkProfile ? sdk.getFlopNetworkProfile(network) : undefined;
    const rpc = c.rpcUrl || profile?.rpc;
    if (!rpc) {
      throw new PoolStopError("unavailable", "missing FLOP RPC URL", false);
    }
    const createOpts = {};
    if (profile?.expectedGenesisHash && (!c.rpcUrl || c.rpcUrl === profile.rpc)) {
      createOpts.expectedGenesisHash = profile.expectedGenesisHash;
    }

    client = await sdk.FlopClient.createWithKeypair(rpc, pair, createOpts);
    api = client.api;
    wrapComputeChannelTx(api, pair);

    const journalDir = path.resolve(c.journalDir || path.join(os.tmpdir(), "flop-bridge-journal"));
    await fs.mkdir(journalDir, { recursive: true, mode: 0o700 });

    const indexerUrl =
      typeof c.indexerUrl === "string" && c.indexerUrl.trim() ? c.indexerUrl.trim() : undefined;
    cfg = {
      journalDir,
      indexerUrl,
      balanceFloorFlop: Number(c.balanceFloorFlop ?? 0),
      maxFeeMultiplier: Number(c.maxFeeMultiplier ?? 1.5),
      turnTimeoutSeconds: Math.max(1, Number(c.timeoutSeconds ?? 360)),
      windowSeconds: Math.max(1, Number(c.windowSeconds ?? 1800)),
      minOfferWindowSeconds: Math.max(1, Number(c.minOfferWindowSeconds ?? 600)),
      maxLockSeconds: Math.max(1, Number(c.maxLockSeconds ?? 14400)),
      maxChannelFlop: Math.max(0.01, Number(c.maxChannelFlop ?? 10)),
      budgetFlop: Math.max(0.01, Number(c.budgetFlop ?? 500)),
      idleTtlMs: Math.max(1, Number(c.idleTtlSeconds ?? 900)) * 1000,
      maxTurnsPerSession: Math.max(1, Number(c.maxTurnsPerSession ?? 20)),
      maxSessions: Math.max(1, Number(c.maxSessions ?? 3)),
    };
    initialized = true;
    shuttingDownWorker = false;
    return { id: msg.id, ok: true, payer: pair.address };
  }

  async function handlePrewarm(msg) {
    if (!initialized) {
      throw new PoolStopError("unavailable", "pool worker is not initialized", false);
    }
    if (canceledIds.delete(msg.id)) {
      queuedIds.delete(msg.id);
      throw new PoolStopError("timeout", "prewarm canceled before execution", true);
    }
    // handleInit clamps maxTurnsPerSession >= 1 (Go config defaults 0 to 20 and enforces 1..1000).
    if (cfg.maxTurnsPerSession < 2) {
      throw new PoolStopError("turn_failed", "prewarm requires max_turns_per_session >= 2", false);
    }
    if (msg.id !== undefined && msg.id !== null) {
      queuedIds.add(msg.id);
    }
    const key = sessionKey(msg.model, msg.miner);
    try {
      return await withSlotLock(key, async () => {
        if (!initialized) {
          throw new PoolStopError("unavailable", "pool worker is not initialized", false);
        }
        if (canceledIds.delete(msg.id)) {
          queuedIds.delete(msg.id);
          throw new PoolStopError("timeout", "prewarm canceled before execution", true);
        }
        await reapExpired();
        let entry = sessions.get(key);
        const cutoff = now() - cfg.idleTtlMs;
        if (
          entry &&
          entry.endpoint === msg.endpoint &&
          entry.lastUsedAt > cutoff &&
          entry.turns < (entry.maxTurns ?? cfg.maxTurnsPerSession)
        ) {
          return {
            id: msg.id,
            ok: true,
            reused: true,
            session_turns: entry.turns,
            pool_active_sessions: sessions.size,
          };
        }
        if (entry) {
          await closeEntry(key);
        }
        if (msg.signedOffer) {
          let prewarmOffer;
          try {
            prewarmOffer = parseSignedOfferRow(msg.signedOffer);
          } catch {
            throw new PoolStopError("miner_rejected", "prewarm received malformed signedOffer", true);
          }
          if (!Number.isInteger(prewarmOffer?.offer?.maxTurns) || prewarmOffer.offer.maxTurns < 2) {
            throw new PoolStopError("miner_rejected", "prewarm requires offer maxTurns >= 2", true);
          }
        }
        try {
          await reserveSlotForOpen(key);
          if (canceledIds.delete(msg.id)) {
            queuedIds.delete(msg.id);
            throw new PoolStopError("timeout", "prewarm canceled before opening session", true);
          }
          entry = await openPooledSession(msg);
        } finally {
          openingSlots.delete(key);
        }
        if (canceledIds.delete(msg.id)) {
          queuedIds.delete(msg.id);
          await closeEntry(key);
          throw new PoolStopError("timeout", "prewarm canceled before warmup turn", true);
        }
        const warmupChat = sanitizeChatPayload(
          { model: msg.model, messages: [{ role: "user", content: "ok" }], max_tokens: 1, temperature: 0 },
          msg.model,
          1,
        );
        const requestId = `prewarm-${now()}-${msg.id}`;
        const controller = new AbortController();
        queuedIds.delete(msg.id);
        if (msg.id !== undefined && msg.id !== null) {
          activeTurns.set(msg.id, controller);
        }
        // Match handleTurn: @flop-labs/sdk reads abort state via openCfg.turnSignal -> signalHolder.current.
        entry.signalHolder.current = controller.signal;
        if (entry.opState) {
          entry.opState.currentMsgId = msg.id ?? null;
        }
        entry.inUse = (entry.inUse || 0) + 1;
        let turnResult;
        try {
          turnResult = await entry.session.turn(warmupChat, { requestId });
        } catch (err) {
          // Release any pending prepared top-up spend BEFORE awaiting slow cooperative close.
          entry.abortPendingPrepared?.();
          await closeEntry(key);
          throw err;
        } finally {
          entry.abortPendingPrepared?.();
          if (entry.opState) {
            entry.opState.currentMsgId = null;
          }
          entry.inUse = Math.max(0, (entry.inUse || 1) - 1);
          entry.signalHolder.current = undefined;
          if (msg.id !== undefined && msg.id !== null) {
            activeTurns.delete(msg.id);
            queuedIds.delete(msg.id);
            canceledIds.delete(msg.id);
          }
        }
        entry.turns += 1;
        entry.lastUsedAt = now();
        let sessionClosed = false;
        if (entry.turns >= (entry.maxTurns ?? cfg.maxTurnsPerSession)) {
          await closeEntry(key);
          sessionClosed = true;
        }
        return {
          id: msg.id,
          ok: true,
          reused: false,
          channel_id: formatHashValue(turnResult?.channelId),
          session_turns: entry.turns,
          session_closed: sessionClosed,
          pool_active_sessions: sessions.size,
        };
      });
    } finally {
      if (msg.id !== undefined && msg.id !== null) {
        activeTurns.delete(msg.id);
        queuedIds.delete(msg.id);
        canceledIds.delete(msg.id);
      }
    }
  }

  async function handleTurn(msg) {
    if (!initialized) {
      throw new PoolStopError("unavailable", "pool worker is not initialized", false);
    }
    if (canceledIds.delete(msg.id)) {
      queuedIds.delete(msg.id);
      throw new PoolStopError("timeout", "turn canceled before execution", true);
    }
    if (msg.id !== undefined && msg.id !== null) {
      queuedIds.add(msg.id);
    }

    const key = sessionKey(msg.model, msg.miner);
    try {
      return await withSlotLock(key, async () => {
        if (!initialized) {
          throw new PoolStopError("unavailable", "pool worker is not initialized", false);
        }
        if (canceledIds.delete(msg.id)) {
          queuedIds.delete(msg.id);
          throw new PoolStopError("timeout", "turn canceled before execution", true);
        }

        let entry = sessions.get(key);
        let reused = false;
        const cutoff = now() - cfg.idleTtlMs;
        if (
          entry &&
          (entry.endpoint !== msg.endpoint ||
            entry.lastUsedAt <= cutoff ||
            entry.turns >= (entry.maxTurns ?? cfg.maxTurnsPerSession))
        ) {
          await closeEntry(key);
          entry = undefined;
        }
        if (entry) {
          reused = true;
        } else {
          await reapExpired();
          try {
            await reserveSlotForOpen(key);
            if (canceledIds.delete(msg.id)) {
              queuedIds.delete(msg.id);
              throw new PoolStopError("timeout", "turn canceled before opening session", true);
            }
            entry = await openPooledSession(msg);
          } finally {
            openingSlots.delete(key);
          }
        }
        if (canceledIds.delete(msg.id)) {
          queuedIds.delete(msg.id);
          if (!reused) {
            await closeEntry(key);
          }
          throw new PoolStopError("timeout", "turn canceled before execution", true);
        }

        const chat = sanitizeChatPayload(msg.chat, msg.model, msg.maxTokens);
        const requestId = String(msg.requestId || `req-${now()}-${entry.turns + 1}`);
        let streamed = "";
        let turnResult;
        const controller = new AbortController();
        queuedIds.delete(msg.id);
        if (msg.id !== undefined && msg.id !== null) {
          activeTurns.set(msg.id, controller);
        }
        entry.signalHolder.current = controller.signal;
        if (entry.opState) {
          entry.opState.currentMsgId = msg.id ?? null;
        }
        entry.inUse = (entry.inUse || 0) + 1;
        try {
          turnResult = await entry.session.turn(chat, {
            requestId,
            onText: (chunk) => {
              streamed += chunk;
            },
          });
        } catch (err) {
          // Release any pending prepared top-up spend BEFORE awaiting slow cooperative close.
          entry.abortPendingPrepared?.();
          await closeEntry(key);
          throw err;
        } finally {
          entry.abortPendingPrepared?.();
          if (entry.opState) {
            entry.opState.currentMsgId = null;
          }
          entry.inUse = Math.max(0, (entry.inUse || 1) - 1);
          entry.signalHolder.current = undefined;
          if (msg.id !== undefined && msg.id !== null) {
            activeTurns.delete(msg.id);
            queuedIds.delete(msg.id);
            canceledIds.delete(msg.id);
          }
        }

        entry.turns += 1;
        entry.lastUsedAt = now();
        const explicitSettleTx = normalizeHex32(turnResult?.settleTx);
        const runningRoot = normalizeHex32(turnResult?.receipt?.runningRoot);
        const turnIdx = turnResult?.receipt?.turnIndex;
        const pooledSettleRef =
          !explicitSettleTx && runningRoot && Number.isSafeInteger(turnIdx) && turnIdx >= 0
            ? `turn:${turnIdx}:${runningRoot}`
            : undefined;
        const out = normalizeSessionOutput({
          reply: streamed,
          channelId: turnResult?.channelId,
          receipts: turnResult?.receipt ? [turnResult.receipt] : [],
          settleTx: explicitSettleTx || pooledSettleRef,
        });
        let sessionClosed = false;
        if (entry.turns >= (entry.maxTurns ?? cfg.maxTurnsPerSession)) {
          await closeEntry(key);
          sessionClosed = true;
        }
        return {
          id: msg.id,
          ...out,
          reused,
          session_turns: entry.turns,
          session_closed: sessionClosed,
          pool_active_sessions: sessions.size,
        };
      });
    } finally {
      if (msg.id !== undefined && msg.id !== null) {
        activeTurns.delete(msg.id);
        queuedIds.delete(msg.id);
        canceledIds.delete(msg.id);
      }
    }
  }

  async function handleEvict(msg) {
    const key = sessionKey(msg.model, msg.miner);
    return await withSlotLock(key, async () => {
      const evicted = await closeEntry(key);
      return { id: msg.id, ok: true, evicted, pool_active_sessions: sessions.size };
    });
  }

  function abortAllInFlight() {
    for (const qid of queuedIds) {
      canceledIds.add(qid);
    }
    for (const controller of activeTurns.values()) {
      controller.abort(new Error("pool worker shutting down"));
    }
  }

  async function drainInFlightBounded(timeoutMs = deps.shutdownDrainTimeoutMs ?? DEFAULT_SHUTDOWN_DRAIN_TIMEOUT_MS) {
    if (inFlightOps.size === 0) return;
    const deadline = Date.now() + Math.max(1, timeoutMs);
    while (inFlightOps.size > 0) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) break;
      let timer;
      await Promise.race([
        Promise.allSettled([...inFlightOps]),
        new Promise((resolve) => {
          timer = setTimeout(resolve, remaining);
        }),
      ]);
      clearTimeout(timer);
    }
  }

  async function handleShutdown(msg) {
    shuttingDownWorker = true;
    abortAllInFlight();
    await drainInFlightBounded();
    openingSlots.clear();
    const idleClosePromises = [];
    for (const [key, entry] of Array.from(sessions.entries())) {
      if ((entry.inUse ?? 0) > 0 || isSlotBusy(key)) {
        // Undrained slot ignored abort past shutdownDrainTimeoutMs: do not run
        // cooperative close concurrently with its active turn; release any
        // pending prepared spend and detach so process teardown / on-chain
        // timeout handles the orphaned channel cleanly.
        entry.abortPendingPrepared?.();
        sessions.delete(key);
        continue;
      }
      idleClosePromises.push(
        withSlotLock(key, async () => {
          await closeEntry(key);
        }),
      );
    }
    await Promise.all(idleClosePromises);
    if (client && typeof client.disconnect === "function") {
      try {
        await client.disconnect();
      } catch {
        // Ignore teardown errors on shutdown.
      }
    }
    client = null;
    api = null;
    initialized = false;
    shuttingDownWorker = false;
    return { id: msg.id, ok: true, pool_active_sessions: 0 };
  }

  function markQueued(targetId) {
    if (targetId !== undefined && targetId !== null) {
      queuedIds.add(targetId);
    }
  }

  function clearQueued(targetId) {
    if (targetId !== undefined && targetId !== null) {
      queuedIds.delete(targetId);
      canceledIds.delete(targetId);
    }
  }

  function cancelTurn(targetId) {
    if (targetId === undefined || targetId === null) {
      return false;
    }
    const controller = activeTurns.get(targetId);
    if (controller) {
      controller.abort(new Error("turn canceled by caller"));
      return true;
    }
    if (queuedIds.has(targetId)) {
      if (canceledIds.size >= 256) {
        const first = canceledIds.values().next().value;
        canceledIds.delete(first);
      }
      canceledIds.add(targetId);
      return true;
    }
    return false;
  }

  function trackInFlight(promise) {
    const settled = promise.then(
      () => {},
      () => {},
    );
    inFlightOps.add(settled);
    settled.finally(() => {
      inFlightOps.delete(settled);
    });
    return promise;
  }

  async function handle(msg) {
    if (!msg || typeof msg !== "object") {
      return { id: null, ok: false, code: "turn_failed", message: "invalid message", failoverMiner: true };
    }
    try {
      switch (msg.op) {
        case "init":
          if (!initialized) {
            await drainInFlightBounded();
          }
          return await handleInit(msg);
        case "prewarm":
          return await trackInFlight(handlePrewarm(msg));
        case "turn":
          return await trackInFlight(handleTurn(msg));
        case "cancel":
          return { id: msg.id, ok: true, canceled: cancelTurn(msg.targetId), pool_active_sessions: sessions.size };
        case "evict":
          return await trackInFlight(handleEvict(msg));
        case "status":
          return await trackInFlight(
            (async () => {
              await reapExpired();
              return {
                id: msg.id,
                ok: true,
                pool_active_sessions: sessions.size,
                sessions: activeSessionList(),
              };
            })(),
          );
        case "shutdown":
          return await handleShutdown(msg);
        default:
          return {
            id: msg.id ?? null,
            ok: false,
            code: "turn_failed",
            message: `unsupported pool worker op: ${String(msg.op)}`,
            failoverMiner: false,
          };
      }
    } catch (err) {
      const classified = classifyRunnerError(err);
      return {
        id: msg.id ?? null,
        ...classified,
        pool_active_sessions: sessions.size,
      };
    }
  }

  return {
    handle,
    cancelTurn,
    abortAllInFlight,
    markQueued,
    clearQueued,
    getActiveSessions: () => sessions.size,
  };
}

async function waitSetBounded(promises, timeoutMs = DEFAULT_SHUTDOWN_DRAIN_TIMEOUT_MS) {
  if (promises.size === 0) return;
  const deadline = Date.now() + Math.max(1, timeoutMs);
  while (promises.size > 0) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) break;
    let timer;
    await Promise.race([
      Promise.allSettled([...promises]),
      new Promise((resolve) => {
        timer = setTimeout(resolve, remaining);
        timer.unref?.();
      }),
    ]);
    clearTimeout(timer);
  }
}

async function main() {
  const worker = createPoolWorker();
  const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
  const inFlight = new Set();
  let initBarrier = Promise.resolve();
  let shuttingDown = false;

  const writeShuttingDownReply = (id) => {
    process.stdout.write(
      `${JSON.stringify({
        id: id ?? null,
        ok: false,
        code: "unavailable",
        message: "pool worker is shutting down",
        failoverMiner: false,
      })}\n`,
    );
  };

  const enqueue = (line) => {
    if (!line.trim()) return;
    let msg;
    try {
      msg = JSON.parse(line);
    } catch {
      process.stdout.write(
        `${JSON.stringify({ id: null, ok: false, code: "turn_failed", message: "malformed NDJSON input", failoverMiner: false })}\n`,
      );
      return;
    }
    if (shuttingDown) {
      writeShuttingDownReply(msg?.id);
      return;
    }
    // Handle per-turn cancel immediately without waiting behind running turns.
    if (msg?.op === "cancel") {
      const canceled = worker.cancelTurn(msg.targetId);
      process.stdout.write(`${JSON.stringify({ id: msg.id, ok: true, canceled })}\n`);
      return;
    }
    if (msg?.op === "shutdown") {
      shuttingDown = true;
      worker.abortAllInFlight();
      (async () => {
        await waitSetBounded(inFlight);
        const res = await worker.handle(msg);
        process.stdout.write(`${JSON.stringify(res)}\n`);
        rl.close();
        process.exit(0);
      })();
      return;
    }
    if (msg?.op === "init") {
      const prevInit = initBarrier;
      initBarrier = (async () => {
        await prevInit;
        if (shuttingDown) {
          writeShuttingDownReply(msg.id);
          return;
        }
        const res = await worker.handle(msg);
        process.stdout.write(`${JSON.stringify(res)}\n`);
      })();
      return;
    }

    if ((msg?.op === "turn" || msg?.op === "prewarm") && msg.id !== undefined && msg.id !== null) {
      worker.markQueued(msg.id);
    }
    const waitInit = initBarrier;
    const task = (async () => {
      try {
        await waitInit;
        if (shuttingDown) {
          writeShuttingDownReply(msg?.id);
          return;
        }
        const res = await worker.handle(msg);
        process.stdout.write(`${JSON.stringify(res)}\n`);
      } finally {
        if ((msg?.op === "turn" || msg?.op === "prewarm") && msg.id !== undefined && msg.id !== null) {
          worker.clearQueued(msg.id);
        }
      }
    })();
    inFlight.add(task);
    task.finally(() => {
      inFlight.delete(task);
    });
  };

  rl.on("line", enqueue);
  rl.on("close", async () => {
    if (!shuttingDown) {
      shuttingDown = true;
      worker.abortAllInFlight();
      await waitSetBounded(inFlight);
      await worker.handle({ id: "eof", op: "shutdown" });
      process.exit(0);
    }
  });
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
