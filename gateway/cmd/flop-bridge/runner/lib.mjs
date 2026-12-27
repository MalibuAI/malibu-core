const CHAT_TURN_ALLOWED_KEYS = new Set([
  "version",
  "model",
  "messages",
  "max_tokens",
  "stop",
  "tools",
  "tool_choice",
  "parallel_tool_calls",
  "response_format",
  "reasoning_effort",
  "stream",
]);

const TEN_POW_18 = 10n ** 18n;

/**
 * Convert a non-negative FLOP number or decimal string to exact 1e18 base units.
 */
export function flopToWeiBigInt(value) {
  if (typeof value === "bigint") {
    if (value < 0n) throw new RangeError("FLOP amount must be non-negative");
    return value * TEN_POW_18;
  }
  const str = typeof value === "number" ? value.toFixed(9) : String(value ?? "").trim();
  if (!/^\d+(\.\d+)?$/.test(str)) {
    throw new RangeError(`invalid FLOP amount: ${str}`);
  }
  const [whole, fracRaw = ""] = str.split(".");
  const frac = fracRaw.slice(0, 18).padEnd(18, "0");
  return BigInt(whole) * TEN_POW_18 + BigInt(frac || "0");
}

/**
 * Convert a multiplier float (>= 1.0) into Substrate FixedU128 (1e18) BigInt.
 */
export function feeMultiplierToFixedU128(multiplier) {
  const num = Number(multiplier);
  if (!Number.isFinite(num) || num < 1.0) {
    throw new RangeError(`maxFeeMultiplier must be >= 1.0, got ${multiplier}`);
  }
  return BigInt(Math.round(num * 1e9)) * 1_000_000_000n;
}

/**
 * Verify spendable account balance covers requested escrow, the floor reserve,
 * and the estimated on-chain fee for opening the channel. Without the fee term
 * a wallet that covers escrow+floor but not the open fee submits an open that
 * fails on-chain and still pays the (congestion-scaled) fee.
 */
export function checkSpendableBalance(spendableWei, escrowFlop, floorFlop, feeReserveWei = 0n) {
  const spendable = BigInt(spendableWei ?? 0n);
  const escrow = flopToWeiBigInt(escrowFlop ?? 0);
  const floor = flopToWeiBigInt(floorFlop ?? 0);
  const fee = BigInt(feeReserveWei ?? 0n);
  if (fee < 0n) throw new RangeError("fee reserve must be non-negative");
  const required = escrow + floor + fee;
  return {
    ok: spendable >= required,
    spendableWei: spendable,
    feeReserveWei: fee,
    requiredWei: required,
  };
}

// Extrinsics @flop-labs/sdk may submit to open a channel (auto/offer/force paths).
export const OPEN_CHANNEL_METHODS = [
  "openChannel",
  "forceOpen",
  "openChannelWithOffer",
  "openChannelWithProfiledOffer",
];
export const OPEN_FEE_SAFETY_BPS = 12_000n;

/**
 * Estimate the worst-case partial fee (base units) of a channel-open extrinsic
 * at the current fee multiplier, with a 20% safety margin. Fees are dominated by
 * call weight and the multiplier, so default-typed arguments give a close
 * estimate without building the real offer.
 *
 * Every open variant the chain exposes must estimate to a positive fee: if any
 * of them fails (or none exist), returns { feeWei: null, failed } so the caller
 * fails closed instead of reserving for a lighter variant than the SDK signs.
 */
export async function estimateOpenFeeWei(api, address, methods = OPEN_CHANNEL_METHODS) {
  const pallet = api?.tx?.computeChannel;
  if (!pallet || typeof api.createType !== "function") return { feeWei: null, failed: ["computeChannel"] };
  let worst = 0n;
  let estimated = 0;
  const failed = [];
  for (const name of methods) {
    const call = pallet[name];
    if (typeof call !== "function") continue;
    try {
      const args = (call.meta?.args ?? []).map((a) => api.createType(a.type.toString()));
      const info = await call(...args).paymentInfo(address);
      const raw = info?.partialFee?.toString?.() ?? info?.partialFee;
      const fee = raw === undefined || raw === null ? 0n : BigInt(raw);
      if (fee <= 0n) throw new Error("missing partialFee");
      if (fee > worst) worst = fee;
      estimated += 1;
    } catch {
      failed.push(name);
    }
  }
  if (estimated === 0 || failed.length > 0) return { feeWei: null, failed: estimated === 0 && !failed.length ? ["no open calls"] : failed };
  return { feeWei: (worst * OPEN_FEE_SAFETY_BPS) / 10_000n, failed: [] };
}

/**
 * Verify chain transactionPayment.nextFeeMultiplier does not exceed configured cap.
 */
export function checkFeeMultiplier(currentRaw, maxFeeMultiplier) {
  const raw = BigInt(currentRaw ?? TEN_POW_18);
  const cap = feeMultiplierToFixedU128(maxFeeMultiplier ?? 1.5);
  return {
    ok: raw <= cap,
    currentRaw: raw,
    capRaw: cap,
  };
}

/**
 * Project incoming chat payload strictly to @flop-labs/sdk CHAT_TURN_KEYS,
 * stripping gateway-only keys (store, prompt_cache_key, stream_options) and
 * sampling overrides (temperature, top_p, seed, penalties, logit_bias) so
 * turns always match the model's pinned on-chain DecodePolicy, while
 * normalizing developer role to system.
 */
export function sanitizeChatPayload(chat, fallbackModel, fallbackMaxTokens) {
  if (!chat || !Array.isArray(chat.messages) || chat.messages.length === 0) {
    throw new Error("chat.messages must be a non-empty array");
  }
  const messages = chat.messages.map((m) => {
    const copy = { ...m };
    if (String(copy.role || "").toLowerCase() === "developer") {
      copy.role = "system";
    }
    return copy;
  });
  const out = {};
  for (const [k, v] of Object.entries(chat)) {
    if (!CHAT_TURN_ALLOWED_KEYS.has(k) || v === undefined || v === null) {
      continue;
    }
    out[k] = v;
  }
  out.model = out.model || fallbackModel;
  out.messages = messages;
  out.max_tokens = Number(out.max_tokens || fallbackMaxTokens || 1024);
  out.stream = false;
  if (!out.version) {
    const needsV2 = Boolean(
      out.tools?.length ||
        out.tool_choice !== undefined ||
        out.parallel_tool_calls !== undefined ||
        out.response_format !== undefined ||
        out.reasoning_effort,
    );
    out.version = needsV2 ? "flop.chat-turn.v2" : "flop.chat-turn.v1";
  }
  return out;
}

/**
 * Format binary hashes (such as Uint8Array channel IDs) or string hashes into 0x-hex.
 */
export function formatHashValue(value) {
  if (value === undefined || value === null) {
    return "";
  }
  if (value instanceof Uint8Array) {
    if (value.length === 0) return "";
    return `0x${Array.from(value, (b) => b.toString(16).padStart(2, "0")).join("")}`;
  }
  return String(value);
}

const HEX32_RE = /^0x[0-9a-f]{64}$/;
const ZERO_HEX32 = `0x${"0".repeat(64)}`;

/**
 * Format a 32-byte binary hash or 0x-prefixed 64-hex string as canonical
 * lowercase 0x-hex, returning "" for missing, malformed, or all-zero values.
 */
export function normalizeHex32(value) {
  if (value instanceof Uint8Array) {
    if (value.length !== 32) return "";
    const hex = `0x${Array.from(value, (b) => b.toString(16).padStart(2, "0")).join("")}`;
    return hex === ZERO_HEX32 ? "" : hex;
  }
  if (typeof value !== "string") return "";
  const lower = value.trim().toLowerCase();
  if (!HEX32_RE.test(lower) || lower === ZERO_HEX32) return "";
  return lower;
}

/**
 * Extract reply, tool calls, finish reason, and verified receipt token usage
 * from @flop-labs/sdk runDirectSession result.
 */
export function normalizeSessionOutput(result) {
  const receipts = Array.isArray(result?.receipts) ? result.receipts : [];
  let promptTokens = 0;
  let completionTokens = 0;
  let flopGn = 0;
  let finishReason = "";
  let reasoningContent = "";
  let toolCalls;
  let reply = typeof result?.reply === "string" ? result.reply : "";

  for (const receipt of receipts) {
    promptTokens += Number(receipt?.promptTokens || 0);
    completionTokens += Number(receipt?.completionTokens || 0);
    // @flop-labs/sdk@0.19.0 exposes TurnReceipt.gN (capital N) as the same
    // telemetry quantity as legacy gn/flopGn/flop_gn; active-tier points derive
    // strictly from settled paid_usdc_credits in Coordinator. Clamp bigints
    // above MAX_SAFE_INTEGER to avoid silent IEEE-754 rounding or Infinity.
    for (const candidate of [receipt?.gN, receipt?.gn, receipt?.flopGn, receipt?.flop_gn]) {
      const n =
        typeof candidate === "bigint"
          ? candidate > BigInt(Number.MAX_SAFE_INTEGER)
            ? Number.MAX_SAFE_INTEGER
            : Number(candidate)
          : Number(candidate ?? 0);
      if (Number.isFinite(n) && n > 0) {
        flopGn += n;
        break;
      }
    }
    if (receipt?.finishReason) {
      finishReason = String(receipt.finishReason);
    }
    const output = receipt?.output;
    if (output && typeof output === "object" && !(output instanceof Uint8Array)) {
      if (typeof output.content === "string" && !reply) {
        reply = output.content;
      }
      if (typeof output.reasoning_content === "string") {
        reasoningContent += output.reasoning_content;
      }
      if (Array.isArray(output.tool_calls) && output.tool_calls.length > 0) {
        toolCalls = output.tool_calls;
      }
    }
  }

  if (!finishReason) {
    finishReason = Array.isArray(toolCalls) && toolCalls.length > 0 ? "tool_calls" : "stop";
  }

  if (flopGn === 0) {
    const topGn = Number(result?.gn ?? result?.flopGn ?? result?.flop_gn ?? 0);
    if (Number.isFinite(topGn) && topGn > 0) {
      flopGn = topGn;
    }
  }

  if (flopGn === 0) {
    const rawAggregate = result?.settlement?.aggregateGn;
    if (
      typeof rawAggregate === "bigint" ||
      typeof rawAggregate === "number" ||
      (typeof rawAggregate === "string" && rawAggregate.trim() !== "")
    ) {
      const aggGn = Number(rawAggregate);
      if (Number.isFinite(aggGn) && aggGn > 0) {
        flopGn = aggGn;
      }
    }
  }

  return {
    ok: true,
    reply,
    ...(reasoningContent ? { reasoning_content: reasoningContent } : {}),
    ...(toolCalls ? { tool_calls: toolCalls } : {}),
    finish_reason: finishReason,
    prompt_tokens: promptTokens,
    completion_tokens: completionTokens,
    channel_id: formatHashValue(result?.channelId),
    settle_tx: formatHashValue(result?.settleTx),
    ...(flopGn > 0 ? { flop_gn: flopGn } : {}),
  };
}

function findBoundedMeta(err, visited = new Set()) {
  if (!err || typeof err !== "object" || visited.has(err)) {
    return null;
  }
  visited.add(err);
  if (err.bridgeCode) {
    return err;
  }
  if (Array.isArray(err.errors)) {
    for (const sub of err.errors) {
      const hit = findBoundedMeta(sub, visited);
      if (hit) return hit;
    }
  }
  if (err.cause) {
    return findBoundedMeta(err.cause, visited);
  }
  return null;
}

/**
 * Map a runtime exception into a safe structured error envelope without
 * exposing wallet seeds, passwords, local paths, or endpoints.
 */
export function classifyRunnerError(err, deferredRefund = null, postTurn = null) {
  const bounded = findBoundedMeta(err);
  if (bounded) {
    const channelId = formatHashValue(bounded.channelId ?? deferredRefund?.channelId);
    const refBlock = bounded.refundableAfterBlock ?? deferredRefund?.refundableAfterBlock;
    return {
      ok: false,
      code: String(bounded.bridgeCode),
      message: String(bounded.bridgeMessage || bounded.message || bounded.bridgeCode),
      failoverMiner: Boolean(bounded.failoverMiner),
      ...(channelId ? { channel_id: channelId } : {}),
      ...(Number.isFinite(Number(refBlock)) && Number(refBlock) > 0
        ? { refundable_after_block: Number(refBlock) }
        : {}),
    };
  }
  if (deferredRefund?.channelId) {
    const channelId = formatHashValue(deferredRefund.channelId);
    const refBlock = Number(deferredRefund.refundableAfterBlock);
    return {
      ok: false,
      code: "miner_rejected",
      message: "FLOP miner rejected or failed session; channel refund deferred",
      failoverMiner: true,
      ...(channelId ? { channel_id: channelId } : {}),
      ...(Number.isFinite(refBlock) && refBlock > 0 ? { refundable_after_block: refBlock } : {}),
    };
  }
  if (postTurn?.turnVerified) {
    const channelId = formatHashValue(postTurn.channelId);
    const refBlock = Number(postTurn.refundableAfterBlock);
    return {
      ok: false,
      code: "settlement_failed",
      message: "FLOP post-turn settlement did not finalize; inspect channel before retrying",
      failoverMiner: false,
      ...(channelId ? { channel_id: channelId } : {}),
      ...(Number.isFinite(refBlock) && refBlock > 0 ? { refundable_after_block: refBlock } : {}),
    };
  }
  const msg = String(err?.message || err || "session failed").trim();
  const lower = msg.toLowerCase();
  if (lower.includes("fee") && lower.includes("multiplier")) {
    return {
      ok: false,
      code: "fee_too_high",
      message: "FLOP fee multiplier exceeds configured limit",
      failoverMiner: false,
    };
  }
  if (lower.includes("insufficient") && lower.includes("balance")) {
    return {
      ok: false,
      code: "insufficient_balance",
      message: "FLOP buyer wallet balance is below required escrow and floor",
      failoverMiner: false,
    };
  }
  if (lower.includes("timeout") || lower.includes("timed out") || lower.includes("aborted")) {
    return {
      ok: false,
      code: "timeout",
      message: "FLOP direct session timed out",
      failoverMiner: true,
    };
  }
  if (
    lower.includes("offer") ||
    lower.includes("reject") ||
    lower.includes("econnrefused") ||
    lower.includes("503") ||
    lower.includes("502")
  ) {
    return {
      ok: false,
      code: "miner_rejected",
      message: "FLOP miner rejected or was unreachable during session",
      failoverMiner: true,
    };
  }
  return {
    ok: false,
    code: "turn_failed",
    message: "FLOP direct session failed",
    failoverMiner: true,
  };
}
