# SPEC-055 - FLOP Pioneer Leaderboard and Isolated Partner Campaign

**Version:** 0.1.4
Status: draft
Owner: @Augustas11
Issue: https://github.com/MalibuAI/malibu-core/issues/49

```json
{
  "spec_id": "SPEC-055",
  "title": "FLOP Pioneer Leaderboard and Isolated Partner Campaign",
  "version": "0.1.4",
  "path": "specs/SPEC-055-flop-pioneer-leaderboard.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["flop-pioneer-leaderboard"],
  "supersedes": [],
  "depends_on": ["SPEC-002", "SPEC-006", "SPEC-017", "SPEC-022"],
  "implementation_status": "partial",
  "production_status": "not-deployed",
  "last_reconciled_commit": null,
  "last_reconciled_at": null,
  "evidence": [],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/614",
    "rationale": "SPEC-055 v0.1.0 (MalibuAI/malibu-core#49) specifies Stage 1 of the isolated FLOP Pioneer Leaderboard and partner campaign ledger, canonical ss58/sr25519 verification module, anti-wash clustering/hard gates, claim/opt-out protocol, and public read projection. Stage 2 routed-execution attribution and live production rollout remain pending."
  }
}
```

**Change log v0.1.4 (2027-01-02):** Retire duplicate `gateway/cmd/flop-bridge` and `gateway/internal/flopbridge` from `malibu-core`; `MalibuAI/malibu-flop-bridge` is now the canonical bridge repository. The `X-Malibu-Flop-Proof` HMAC contract and `POST /internal/flop/bridge-telemetry` Coordinator ingestion contract remain anchored in `malibu-core`.

**Change log v0.1.3 (2026-12-29):** R005: document `flop-bridge` pooled `max_concurrency`, serialized single-wallet spends, `/healthz` `max_concurrency`, and `429` `server_busy` OpenAI saturation envelope.

**Change log v0.1.2 (2026-12-28):** R003, R005: add proof-verified FLOP bridge telemetry (`POST /internal/flop/bridge-telemetry` + `bridge_telemetry_url`) and `miners[].{active_bridge, routed_count, routed_gn}` on `GET /v1/stats/flop-leaderboard` (`0` points; upgrades into `routed-execution`).

**Change log v0.1.1 (2026-12-23):** R004: closing a Malibu account for good (SPEC-005 §2.1i) deletes its claims, with their handles, and its challenges. Audit events no longer hold handles; migration `038_flop_audit_drop_handles.up.sql` removes them from older events; run it after the coordinator deploy, because an older coordinator still writes them. Traffic of a closed buyer account earns no active-track points.

## 1. Purpose and Scope

SPEC-055 defines the **FLOP Pioneer Campaign** (`flop-pioneer-leaderboard`), an
isolated partner campaign leaderboard tracking FLOP Network miners, awarding
integer-scaled **FLOP Pioneer Points** (`points_micro`, `1 pt = 1,000,000`),
enforcing anti-wash clustering and hard quality gates, supporting cryptographic
`sr25519` miner claiming and opt-out, and exposing a public read-only
leaderboard under `SPEC-017 §11b`.

### 1.1 Isolation & Conversion Boundaries

- **Campaign-only accounting units:** `points_micro` are strictly isolated
  partner-campaign accounting units. They MUST NOT mint, alter, or convert into
  `SPEC-021` `MALIBU` emission ledger entries or `SPEC-022` settlement credits.
- **Golden-path boundary (`ADR-001..004`):** `coordinator/internal/flop/**` and
  `MalibuAI/malibu-flop-bridge` sit outside `golden/registry.json` (`bridge-telemetry`
  touches `0` credits/`0` ledger rows; `routed-execution` only reads `BillingReadDB`).
- **Database role isolation:** Postgres migration `036_flop_partner_campaign.up.sql`
  creates dedicated role `flop_campaign_writer` (`NOLOGIN`), revokes all
  privileges on FLOP tables from `PUBLIC`, `rewards_writer`, `stats_rollup`,
  `provider_portal`, and `stats_reader` (except `SELECT` on the precomputed
  public projection `flop_leaderboard_current` for `stats_reader`), and denies
  `flop_campaign_writer` all access to `SPEC-021`, `SPEC-022`, `stats_*`,
  `provider_*`, and `genesis_season1_slots` tables.
- **Privacy boundary:** Public endpoints (`GET /v1/stats/flop-leaderboard`)
  expose public CC0 catalog identity (`ss58_address`, `ss58_short`, `handle`,
  optional opt-in `display_handle` and `x_handle`) and campaign points/metrics,
  and MUST NEVER expose raw IP addresses, miner endpoint URLs, or GitHub user
  IDs.

## 2. Canonical SS58 & `sr25519` Module (`ADR-002`)

Root Go module `ss58/` (`github.com/augstar/macprovider-ss58`) is the single
canonical owner of Substrate SS58 address encoding/decoding and offline `sr25519`
signature verification across coordinator and gateway:

- `DecodeSS58`, `EncodeSS58`, `CanonicalPubkeyHex`, `TruncateSS58`
- `VerifySR25519(pubkey [32]byte, msg, sig []byte) error` enforcing:
  - `len(sig) == 64` and Schnorrkel marker bit `(sig[63] & 0x80) != 0`
  - Canonical Ristretto255 point decoding for `PK` (rejecting identity) and `R`
  - Canonical scalar decoding `s < L`
  - Merlin `"SigningContext"` (`"substrate"`) verification accepting exact `msg`
    or Substrate `polkadot-js` `"<Bytes>" + msg + "</Bytes>"` wrapping.

## 3. Requirements

### SPEC-055-R001 - Isolated FLOP Campaign Ledger & Role Boundary

Migration `036_flop_partner_campaign.up.sql` MUST keep `flop_*` campaign tables
strictly isolated under `flop_campaign_writer`, enforce append-only
immutability on `flop_points_ledger` via `BEFORE UPDATE OR DELETE OR TRUNCATE`
triggers, and grant `stats_reader` `SELECT` ONLY on `flop_leaderboard_current`.

### SPEC-055-R002 - Anti-Wash Clustering & Hard Quality Gates

The coordinator poller MUST parse the CC0 FLOP catalog snapshot, normalize
embedded/resolved IPv4 (`/32`) and IPv6 (`/64`) hosts, mark Anycast/CDN CIDRs
as `behind_cdn = true` without cross-domain merging, build union-find
`org_cluster` groups across `/24`, `/48`, `eTLD+1`, `.ts.net` tailnets, DDNS
stems, and claimed owner graphs, and enforce all Play 3 hard gates including:

- `opt_out == false`, valid SS58, `keyBinding.status == "bound"`, `status == "ok"`,
  `active == true`, `endpoints[0].status == "ok"`, `offers >= 1`,
  `minEscrow <= 25 FLOP`
- Zero slashes, disputes, fraud, degraded, or voided counters
- `calibration.leaseActive && capGflopsPerSec >= 25000` (strict `flop-pioneer-v1` also requires `calibration.verifiedJobs >= 8`)
- `total_stake >= 1000 FLOP`
- Rejection of ephemeral tunnels (`trycloudflare.com`, `ngrok*`, `loca.lt`, `serveo.net`)
- Pubkey-only Sybil/closed-loop exclusion from FLOPMesh `/api/network-map` (`excludedSybilOperators[].sampleSs58`, `closedLoopClusters[].sampleSs58` / `topMiners[].miner`, and zero-organic `operators[].miners[]`). For coordinator leaderboard scoring, when the configured Sybil feed has no fresh or non-expired fallback snapshot (`DefaultMaxSybilFallbackAge = 1h`, `DefaultMaxFallbackAge = 6h` for non-Sybil feeds), prior Sybil exclusions remain enforced and passive ledger accrual pauses while the display leaderboard stays live. For `flop-bridge` live inference routing, the selector enforces a bounded 1h last-good fallback (`maxSybilFallbackAge = 1h`) and fails open after expiry so a prolonged third-party feed outage cannot halt or permanently lock out routing. Unauthenticated third-party Sybil hits exclude from leaderboard/passive points only and do not unilaterally zero internal routing weights. Outbound production fetches require public HTTPS URLs (including redirect/dial checks with `Proxy: nil`); custom `MALIBU_FLOP_*_URL` overrides must use public HTTPS targets.
- Policy-parameterized congestion floors (`flop-pioneer-v2` default, reversible to strict `flop-pioneer-v1` via `MALIBU_FLOP_SCORING_MODE=strict`): default congestion mode sets `ready24h >= 0.20`, `live7d >= 0.20`, `settled >= 1`, `settle_rate >= 0.15`, `forceOpenExpired / channelsOpened < 0.70`, and converts `no_offers` / `minEscrow > 25 FLOP` into a `0.75x` multiplier; FLOPMesh-only miners with `signed_offer == true`, `ready == true`, `cap_gflops >= 25000`, valid HTTPS endpoint, and non-Sybil status are displayed with neutral `0.80` uptime/settle defaults but earn `0` passive ledger points (`ExternalOnly = true`, `RawMultiplierM = 0`) until verified by Firstset telemetry (directory-only miners without Firstset or FLOPMesh `signed_offer` telemetry are indexed for metadata only and never eligible)
- `#2457`/`#2560` wash-outlier exclusion (`paid_per_gn > 0.008 && paid_flop > 2000`
  or burst-wash spike)

### SPEC-055-R003 - FLOP Pioneer Points Budget, Caps, and Active Tiers

All ledger math MUST execute in integer `points_micro` (`1 pt = 1,000,000`):

- Passive formula `M_raw = 5.0 * U * C * R * L * O`
- Global passive budget `1,500 pts/day` split 90% established / 10% newcomer
- Caps: `5.0 pts/day` and `150 pts/season` per miner; `10.0 pts/day` per host
  IP/tailnet; `min(25.0, 10.0 * sqrt(clean_ips))` pts/day and `300 pts/season`
  per `org_cluster`
- Active tracks: `0x` passive only (`none`), `5x` Play 1 FLOP bridge routed
  executions (`5x_bridge`, `active_malibu_routed`), and `10x` native
  `malibu-node` verified executions (`10x_native`, `active_verified_spec022`).
- Bridge telemetry (`POST /internal/flop/bridge-telemetry`, `funding = "bridge_telemetry"`)
  records `active_bridge = true`, `routed_count`, and `routed_gn` with **0**
  `flop_points_ledger` rows, upgrading into `routed-execution` on paid settlement
  (keeping `proof.TS` `executed_at` while ledger `epoch_day` uses `charge.Day`,
  and ANDing `bridge_proof_verified`; `flop_routed_executions` is `flop_campaign_writer`-only
  with 0 external readers and 0 migration `039` backfill).

### SPEC-055-R004 - `sr25519` Claim, Profile, and Opt-Out Protocol

Challenge issuance (`10m` TTL) for `flop_miner_claim_v1`,
`flop_miner_opt_out_v1`, and `flop_miner_reenroll_v1` MUST verify ownership
offline via `ss58.VerifySR25519`. Claims bind `pubkey_hex UNIQUE` to a
GitHub-linked Malibu account (`max 10` active claims per `github_user_id`) with
optional validated `display_handle` (case-insensitive unique, reserved words
and `node-`/`flop-` prefixes rejected) and `@`-stripped `x_handle`. Opt-out
appends an offsetting reversal entry with `status = 'opted_out'` zeroing
unclaimed balance without mutating historical ledger rows. Closing the Malibu
account for good (SPEC-005 §2.1i) MUST delete its claims, with their handles, and
its challenges; points stay with the public miner address, and the public
projection drops the handles at its next refresh. Audit events MUST NOT hold the
handles. A bridge proof recorded after the buyer account was closed MUST earn no
points, because its links are erased.

### SPEC-055-R005 - Public Projection & Internal Routing Weights

`GET /v1/stats/flop-leaderboard` MUST serve the cached in-memory projection
with zero DB reads (`SPEC-017 §11b`), exposing `summary` (including
`sybil_excluded_count` and `active_bridge_miners`), `miners[]` (capped at `MaxFlopLeaderboardLimit = 2500`,
with `external_unverified: true` on FLOPMesh-only zero-passive rows and additive
`active_bridge`, `routed_count`, and `routed_gn` directory fields), Top-3
`highlights`, 7-day `race`, `methodology`, optional `sources[]`, and explicit
coverage counts (`total_indexed`, `sybil_filtered`, `eligible_count`,
`active_bridge_count`) with zero raw IPs, endpoints, or GitHub IDs. Note that `summary` totals (`total_passive_points`, `total_active_points`,
`total_points`, and `eligible_count`) reflect all eligible miners before row
truncation and may exceed `len(miners)` when more than `2500` eligible miners
exist. The unified `GET /v1/stats/genesis-leaderboard` endpoint caps combined
rows at `UnifiedLeaderboardLimit = 2500`. `GET /internal/flop/routing-weights`
MUST be bearer-protected by `GatewayInternalBearerMatches` and assign `2.0`
weight to claimed clean unclustered miners, `1.0` default, `1.0` (`excluded:
false`, `reason: "external_sybil_uncorroborated"`) to unauthenticated
third-party Sybil feed hits (never the `2.0` claimed boost), and `0.0`
(`excluded: true`) to opted-out or internally wash-flagged miners.
`POST /internal/flop/bridge-telemetry` enforces 4 KiB strict JSON, pre-verify +
per-miner expiry-evicted 8,192-slot rate limits, `"bridge:"` `request_id`s,
telemetry `FlopGN <= 500,000` (`5,000` rows & `25,000,000` GN/miner/day by `proof.TS`; paid `routed-execution` uncapped), and
HMAC-SHA256 `VerifyBridgeProof` (`15m` window, `60s` `executed_at` skew, migration
039 indexes; `GatewayServiceToken` rejected). `withFlopCampaign` fails closed (`404`)
unless independent `MALIBU_FLOP_TELEMETRY_TOKEN` is set on direct loopback
`listen.internal_port`. `SPEC-055` is authoritative (`CONFORMANCE.json` `pending`,
`not-deployed`). `flop-bridge` (canonically in `MalibuAI/malibu-flop-bridge`, configured via `bridge_telemetry_url`) posts proofs asynchronously
(lossy on full `cap=256` queue, 2-attempt retry; `/healthz` `telemetry_dropped`);
when `session.pool.enabled` is active, `flop-bridge` runs up to
`session.pool.max_concurrency` (`<= max_sessions`) concurrent off-chain turns
with serialized single-wallet spends, exposes `max_concurrency` on `GET /healthz`,
and returns HTTP `429` (`{"error":{"message","type":"rate_limit_error","code":"server_busy"}}`
on `POST /v1/chat/completions`) when queue or pool slots saturate (`schemas/`
defines no JSON Schema for `flop-bridge` `/v1/chat/completions`, `/healthz`, or
`flop-bridge.yaml`).
