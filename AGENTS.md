# Malibu Core Agent Guide

Repository for the Go coordinator, OpenAI-compatible gateway, cryptographic
receipt verifier, relay-blind protocol module, signed catalog feeds, normative
SPECs, and golden-path verification suite (`MalibuAI/malibu-core`).

## What Done Looks Like

1. **Implement the goal directly.** Pick the single best path and build it.
2. **Work in a fresh sibling worktree** rather than mutating the canonical checkout.
3. **Every touched golden path is proven.** Before pushing, `make golden-affected`
   (or `make golden-check` for core changes) passes with zero lint violations,
   all formal specs + broken-config checks green, drift lock synced, DB-trace
   conformance green, boundary fuzz seeds green, and seeded-DB E2E green.
4. **Never publish internal information on GitHub** (keys, IPs, private hosts,
   machine names, home paths, supplier/margin/customer/audit details).
5. **Live user-facing sync after deploy.** Every buyer- or node-operator-facing
   change (API endpoints, auth/keys, billing/plans, model catalog, routing,
   TEE/attestation, verifier CLI, or provider behavior) is not complete until
   verified live after merge and deploy against `https://api.malibu.tech`, AND
   public web (`malibu.tech`), Console (`malibu.tech/console`), and docs
   (`malibu.tech/docs`) in `MalibuAI/malibu` (plus `Malibu.app` where
   node-operator facing) are synced and live-verified.

## Golden Path Registry

Canonical machine-readable registry: [`golden/registry.json`](golden/registry.json)  
Drift lock: [`golden/drift-lock.json`](golden/drift-lock.json)

| Path ID | Flow | Formal Spec & Broken Proof | Seeded-DB E2E (`test/integration`) |
|---|---|---|---|
| `buyer-auth` | OAuth/handoff, demo, API keys, wallet sessions | `golden/specs/buyer-auth.{spec,broken}.json` | `TestGoldenPath_BuyerAuth_SeededDB` |
| `provider-onboarding` | Register, App Attest, MDM enroll, WS admission | `golden/specs/provider-onboarding.{spec,broken}.json` | `TestGoldenPath_ProviderOnboarding_SeededDB` |
| `inference-loop` | `/v1/models`, `/v1/chat/completions`, WS dispatch, SSE | `golden/specs/inference-loop.{spec,broken}.json` | `TestGoldenPath_InferenceLoop_SeededDB` |
| `billing-settlement` | Prepaid balance, routed billing, allowance, ledger | `golden/specs/billing-settlement.{spec,broken}.json` | `TestGoldenPath_BillingSettlement_SeededDB` |
| `provider-payouts` | EIP-712 wallet, payout attempts, ledger claim, rewards | `golden/specs/provider-payouts.{spec,broken}.json` | `TestGoldenPath_ProviderPayouts_SeededDB` |
| `receipt-verification` | `verify` CLI, JCS/Ed25519, settlement verdicts | `golden/specs/receipt-verification.{spec,broken}.json` | `TestGoldenPath_ReceiptVerification_SeededDB` |
| `trust-pools` | Trust pool lifecycle, creator proxy, relay-blind privacy | `golden/specs/trust-pools.{spec,broken}.json` | `TestGoldenPath_TrustPools_SeededDB` |
| `seller-ledger` | Seller earnings, bound Base wallet, USDC payouts | `golden/specs/seller-ledger.{spec,broken}.json` | `TestGoldenPath_SellerLedger_SeededDB` |
| `unlimited-plan` | Unlimited Plan fee, zero-bound admission, fair use | `golden/specs/unlimited-plan.{spec,broken}.json` | `TestGoldenPath_UnlimitedPlan_SeededDB` |

## Core Laws (ADRs)

All architectural laws live in [`docs/adrs/`](docs/adrs/README.md) and are
enforced by CI:

- [`ADR-001`](docs/adrs/ADR-001-one-canonical-path.md) — One canonical path per golden flow.
- [`ADR-002`](docs/adrs/ADR-002-one-owner-per-concept.md) — One owner per shared concept.
- [`ADR-003`](docs/adrs/ADR-003-golden-paths-require-proof.md) — Golden paths change only with formal spec, drift lock, DB-trace, fuzz, and E2E proofs passing.
- [`ADR-004`](docs/adrs/ADR-004-unbypassable-guards.md) — Lint rules, golden tests, and CI guard files are unbypassable.

## Commands to Run

```bash
# Golden-path proofs (fast-skips unrelated changes; full run on core changes)
make golden-affected                       # selective proofs for current diff
make golden-check                          # full lint + specs + drift + all 7 paths
make golden-lint                           # ADR-001..004 lint + guard self-tests
make golden-specs                          # exhaustive BFS spec + broken-config check
python3 scripts/golden/check_drift_lock.py --update  # after reviewing/updating a spec

# Canonical model registry (catalog/models -> catalog/dist)
make model-registry-check                  # schema, aliases, rate-card parity, generated drift
make model-registry-generate               # regenerate catalog/dist after editing model TOML

# Service builds, tests, and static checks
make vet                                   # go vet across all Go modules
make lint-coordinator                      # golangci-lint (depguard + forbidigo)
make fmt-check                             # verify gofmt across Go modules
make test                                  # coordinator, gateway, verifier, relayblind, integration

# Live releases & ops (ONLY through scripts/ops/)
scripts/ops/catalog-activate.sh status     # catalog / CB / native-MTP policy
scripts/ops/station-runtime.sh status        # Malibu Station runtime train
```

## Repo Layout

- `coordinator/` — Go coordinator (pool, billing, payouts, onboarding, trust pools, rewards, stats).
- `gateway/` — Go OpenAI-compatible gateway (buyer auth, routing, settlement journal).
- `verify/` — Standalone Go receipt verifier CLI.
- `relayblind/` — Shared relay-blind encryption, attestation, and directory module.
- `catalog/` — Signed static feeds (`static/`), autotune catalog metadata (`autotune/`), the canonical probe-verified model registry (`models/<org>/<model>.toml`, see `catalog/models/README.md`), and its generated artifacts (`dist/`, never hand-edited).
- `golden/` — Golden path registry (`registry.json`), formal specs & broken proofs (`specs/`), and drift lock (`drift-lock.json`).
- `docs/adrs/` — Core Architecture Decision Records (`ADR-001`..`ADR-004`).
- `test/` — Cross-service integration harness (`test/integration/`), network harness, and protocol fixtures.
- `specs/` — Normative protocol specs (`SPEC-NNN-*.md`, `AUTHORITY.json`, `CONFORMANCE.json`).
- `schemas/`, `security/`, `frontdoor/`, `ops/`, `scripts/` — Schemas, public trust keys, portal bundle, ops tooling, and CI guards.

## Operational Discipline

- **Sensitive paths require a 4-lane audit** (code, security, architecture, adversarial verifier; 0 CRITICAL/HIGH/MEDIUM) before merge: `coordinator/internal/{billing,buyer,auth,payout,requestlog}/` and `gateway/internal/{router,auth,settlement}/`. Run all 4 lanes in Round 1; any lane reporting 0 CRITICAL/HIGH/MEDIUM is cleared and skipped in subsequent rounds, so follow-up rounds re-run only lanes that reported open findings after fixes until all 4 lanes clear 0 C/H/M. This repo is public: store 4-lane audit write-ups privately (locally or in the private internal repo) and NEVER post audit summaries or security findings in public PR bodies or comments.
- **Post-Merge Live User-Facing Sync Gate:** Every buyer- and node-operator-facing change must pass live post-deploy verification across `https://api.malibu.tech`, public web (`malibu.tech`), Console (`malibu.tech/console`), and docs (`malibu.tech/docs`) before declaring done or publishing any announcement. Never rely solely on unit tests or PR summaries.
- **PR merge gate (`ci-required` + advisory `pr-reviewer`)**: `main` branch protection requires `ci-required`. `pr-reviewer` is advisory: inspect `gh pr view <num> --comments`, fix real bugs or security issues, and wait for `pr-reviewer` `SUCCESS` (`reviewer: ready` label) when feasible; verified false positives may be waived by the operator. For stacked PRs, merge without `--delete-branch`, retarget the child PR to `main` first, and then delete the old base branch.
- **No expiry dates on live features** and **proven changes ship enabled by default**.

## SQLite Hygiene

Applies to every SQLite store (e.g. the Coordinator's `coordinator/internal/audit/store.go`):

- **No scans under a write lock.** Inside a write transaction (`BEGIN IMMEDIATE` or any write lock), bound every statement by an indexed key and a `LIMIT`; batch large deletes.
- **TEMP-table joins.** TEMP tables are unanalyzed, so the planner can pick the wrong index: drive the loop from the TEMP table (`CROSS JOIN`, TEMP as outer), use unary `+col` to block a misleading index, and short-circuit empty batches.
- **Plan tests for hot queries.** Request-path and periodic queries (prune, exporters, dashboards) need an `EXPLAIN QUERY PLAN` test in CI asserting the intended index (no `SCAN` of a large table).
  - Coordinator billing and Gateway storage have one each: `query_plan_inventory_test.go` in `coordinator/internal/billing` and `gateway/internal/storage/sqlite`. A new hot or periodic query gets an inventory entry. Every UPDATE/DELETE statement is planned automatically, with and without statistics: literals and string-const concatenations are folded and planned. Statements assembled at run time must match an inventory entry or carry a reason in the dynamic allowlist. A statement that scans, or searches only by a 0/1 flag column, must be fixed or allowlisted with a reason (and a TODO when it is a follow-up).
  - Not covered yet: other packages that write `coordinator.db` (`requestlog` is swept), trigger bodies, and SQL built with `fmt.Sprintf` or `strings.Builder`. Those still need their own plan tests.
- **Bounded raw tables.** Raw event tables keep 24h-72h retention (env-configurable, clamped); dashboards and stats read rollup/totals tables, never multi-pass raw scans.
- **Paced maintenance.** Prune, incremental vacuum and WAL checkpoints run in small chunks that yield between steps, never overlap another checkpoint, and do not count toward worker liveness kills.
- **Slow-query warnings.** Warn at roughly 500ms-1s per query or worker tick (timings and counts only, no ids/PII), well before any watchdog timeout. Coordinator and Gateway log `sqlite_slow_step` through `sqliteutil.ObserveSlowStep` / `sqlite.ObserveSlowStep` (`billing.slow_step_warn_ms`, `storage.slow_step_warn_ms`).
- **Clean worker restarts.** Wait (bounded) for the old handle to close and retry `SQLITE_BUSY` with capped backoff instead of crash-looping.
