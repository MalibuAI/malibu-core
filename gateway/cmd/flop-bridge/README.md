# FLOP Network Routed Upstream Bridge (`flop-bridge`)

`flop-bridge` exposes a local OpenAI-compatible HTTP endpoint (`/v1/models`,
`/v1/chat/completions`, `/healthz`) backed by FLOP Network decentralized direct
compute channels (`@flop-labs/sdk`).

Malibu Gateway routes buyer traffic through `router_backend` over loopback
(`http://127.0.0.1:8790`) so buyers pay normal Malibu credits with zero
Substrate wallet, escrow, or gas management, while `flop-bridge` settles P2P
compute channels with FLOP miners.

## How It Works

1. **Miner Selection & Liveness**:
   - Queries TensorMesh picker (`https://flop.tensornet.app/api/pick`) with
     dynamic `min_flop_now` adjustment capped at `session.max_escrow_flop`.
   - Queries Firstset's pick endpoint (`catalog.pick_url`, default
     `https://flop-catalog.firstset.xyz/v1/pick`) with `max_escrow` in planck
     (`10^-18` FLOP) so `flop-bridge` can route directly through Firstset
     without downloading the full snapshot.
   - Falls back to cached Firstset catalog snapshots (`catalog.url`, default
     `https://flop-catalog.firstset.xyz/v1/snapshot.json`), filtering bound,
     active, unslashed miners ranked by settled success rate and 24h uptime.
   - Falls back to configured `static_miners` when discovery endpoints are down.
   - Excludes configured `excluded_miners` / `excluded_miners_file` across any
     SS58 network prefix by comparing decoded Blake2b-512 verified 32-byte
     public keys.
   - Probes `POST <endpoint>/session/offer` before committing a chain transaction
     and puts failing miners into cooldown (`session.bad_miner_ttl_s`).
2. **Wallet Serialization, Signed-Offer Fast Path & Bounded Failover**:
   - Queries the selected miner's `POST /session/offer` directly (verifying
     signature, fee profile, expiry, and unused nonce) so `via: auto` opens
     with a single finalized transaction when a signed offer matches, and bounds
     `PendingAck` and zero-turn post-open failure waits so interactive requests
     fail over immediately (`miner_rejected`) instead of blocking on-chain
     refund deadlines (logging `channel` + `refundable_after_block` for cleanup).
   - When `session.pool.enabled: false` (default single-turn mode), serializes
     direct-session turns per buyer wallet (`max_concurrency: 1`, bounded by
     `session.max_queue_depth`).
   - When `session.pool.enabled: true` (`pool_worker.mjs`), executes off-chain
     `/session/turn` and cooperative `/session/close` calls concurrently across
     up to `session.pool.max_concurrency` (defaulting to `max_sessions`)
     distinct `(model, miner)` pooled `LongSession` channels on a single buyer
     wallet while serializing only on-chain wallet spend extrinsics
     (`openChannel*` and `topUpEscrow`) so Substrate nonces never race.
   - Spreads concurrent same-model requests across distinct healthy miners via
     idle-only `LookupPooled` and `BusyMiners`, falling back to queuing on an
     in-flight miner slot (bounded by `session.timeout_s`) when only one healthy
     miner serves that model.
   - Exposes `max_concurrency`, `queue_depth`, `pool_enabled`, and
     `pool_active_sessions` on `GET /healthz`, and returns HTTP `429`
     (`type: "rate_limit_error"`, `code: "server_busy"`) without marking miners
     bad when either `session.max_queue_depth` or all `session.pool.max_sessions`
     pooled slots are actively busy.
   - Enforces `session.balance_floor_flop` and `session.max_fee_multiplier`
     fail-closed before opening channels.
   - Validates miner endpoints (`https://` public IPs/hosts only) against SSRF.
3. **Gateway Integration**:
   - Accepts `max_completion_tokens`, normalizes `developer` -> `system`, strips
     gateway metadata (`store`, `prompt_cache_key`, `stream_options`) and client
     sampling overrides (`temperature`, `top_p`, `seed`, penalties, `logit_bias`)
     so turns match each FLOP model's pinned on-chain `DecodePolicy`, and returns
     both non-streaming JSON and SSE streams compatible with `router_backend`.
   - Supports direct routed models (`Qwen/Qwen3-14B`, `Qwen/Qwen3-32B-FP8`) as
     well as Apple Silicon spillover (`Qwen/Qwen3-8B` with `allow_spillover: true`).

## Setup

Install Node runner dependencies alongside the built binary:

```bash
cd gateway/cmd/flop-bridge/runner
npm ci --omit=dev --ignore-scripts
```

Build and run:

```bash
cd gateway
go build -o flop-bridge ./cmd/flop-bridge
export FLOP_BRIDGE_API_KEY="replace-with-random-secret"
export FLOP_BUYER_URI="replace-with-wallet-secret"
./flop-bridge -config cmd/flop-bridge/flop-bridge.yaml.example
```

Then configure `router_backend` in `gateway/gateway.yaml` (see
`gateway/gateway.yaml.example`). Routed FLOP models carry `routed_backend`
tier disclosure (`receipts: "none"`, plaintext to the local bridge operator).
