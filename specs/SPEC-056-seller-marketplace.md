# SPEC-056 - Seller API-Key & Quota Marketplace

**Version:** 0.3.2
Status: draft
Owner: @Augustas11
Issue: https://github.com/MalibuAI/malibu-core/issues/212

```json
{
  "spec_id": "SPEC-056",
  "title": "Seller API-Key & Quota Marketplace",
  "version": "0.3.2",
  "path": "specs/SPEC-056-seller-marketplace.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["seller-marketplace"],
  "supersedes": [],
  "depends_on": ["SPEC-005", "SPEC-006", "SPEC-052"],
  "implementation_status": "partial",
  "production_status": "not-deployed",
  "last_reconciled_commit": null,
  "last_reconciled_at": null,
  "evidence": [],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/2804",
    "rationale": "SPEC-056 v0.3.0: the key vault, provider allowlist, prober, order book, seller routing, the public /v1/seller/* Gateway routes and the Gateway startup wiring (seller_marketplace.enabled, off by default, with the seller_marketplace_off runtime kill switch) are on main, with the Coordinator seller ledger (SPEC-005 Appendix H), which locks a bound payout wallet. The seller payout worker is on main but off; no environment enables the marketplace and nothing is deployed."
  }
}
```

## 1. Purpose and scope

SPEC-056 defines the **Seller API-Key & Quota Marketplace** (`seller-marketplace`).
A seller lists an API key or spare quota from an allowlisted provider. The
Gateway's `router_backend` path serves eligible paid buyer requests through that
key, and the seller earns USDC on Base for the tokens served.

The Gateway makes the upstream HTTPS call itself, so it observes the endpoint,
model and token counts directly. No external attestation or receipt protocol is
needed.

Out of scope: Mac provider onboarding (SPEC-003), hosted connectors, and any
change to buyer pricing.

### 1.1 Implementation status (v0.3.0)

| Area | Status | Where |
|---|---|---|
| Envelope key vault, credential fingerprint | on `main` | `gateway/internal/sellermarket/vault.go` |
| Provider allowlist, SSRF-guarded seller HTTP client | on `main` | `gateway/internal/sellermarket/providers.go` |
| 1-request live probe, called by discover, create and check-again | on `main` | `gateway/internal/sellermarket/probe.go` |
| Seller earnings and payout ledger, S2S routes | on `main` | SPEC-005 Appendix H; `coordinator/internal/billing/seller_ledger.go` |
| Multi-RPC Base USDC transfer verifier | on `main` | `coordinator/internal/payout/base_transfer_verifier.go` |
| Public `/v1/seller/*` routes, `ml_seller_` keys | on `main`, off until `seller_marketplace.enabled` | R003; `gateway/internal/router/seller_api*.go` |
| Order book, dual pricing, passive health, seller routing | on `main`, off until `seller_marketplace.enabled` | R004; `gateway/internal/sellermarket/orderbook.go`, `gateway/internal/router/router_seller.go` |
| `ml_seller_` rejection on buyer routes | on `main` | R003; `gateway/internal/router/auth_helpers.go` |
| `seller_marketplace.enabled` wiring, `seller_marketplace_off` kill switch | on `main`, off by default; no environment enables it | R006; `gateway/cmd/gateway/seller_market.go`, `gateway/internal/config/seller_marketplace.go` |
| Seller payout worker (broadcaster) | on `main`, off by default | R006; `coordinator/internal/payout/seller_worker.go` |

## 2. Dependencies and authority

- **SPEC-006:** buyer API Gateway, buyer auth and the `router_backend` path.
- **SPEC-005:** routed billing and **Appendix H (`seller-ledger`)**, which owns
  the seller ledger tables, S2S routes, error codes and operator runbook.
  SPEC-056 does not override Appendix H; any summary of it here is informative.
- **SPEC-052:** prepaid crypto headroom (`debitCryptoHeadroomTx`), which decides
  which buyer spend can pay a seller.
- Model IDs and display names come from `catalog/models/**` (ADR-002). The
  provider allowlist does not duplicate them.

## 3. Normative requirements

### SPEC-056-R001 - Key custody and seller egress

- Seller keys MUST be encrypted at rest with AES-256-GCM under a per-key data
  key wrapped by the external key-encryption key `MALIBU_SELLER_VAULT_KEK`
  (32 bytes, base64 or hex). The KEK MUST NOT be stored in a database.
- KEK rotation uses a `kid` keyring: `MALIBU_SELLER_VAULT_KEK_PREVIOUS` holds
  retired keys. `MALIBU_SELLER_VAULT_FINGERPRINT_KEK` (32 bytes) pins the
  credential fingerprint key so fingerprints survive rotation; the vault MUST
  refuse to start without it, even with a single KEK.
- Duplicate detection MUST use a keyed HMAC fingerprint of the key, never the
  key itself. Plaintext keys MUST NOT be logged, traced or returned; APIs expose
  only the provider ID and the last four characters.
- All seller-key traffic (probes and live requests) MUST go through
  `NewIsolatedSellerHTTPClient`: allowlisted HTTPS hosts on port 443 only, no
  IP literals, TLS verification on, redirects disabled. Without a proxy,
  private, loopback, link-local, CGNAT, NAT64, metadata and reserved addresses
  are also blocked at dial time. With an egress proxy configured, the dial-time
  IP check is skipped and the URL allowlist checks still apply, so the proxy
  itself MUST refuse private destinations.

### SPEC-056-R002 - Provider allowlist and live probe

- Sellers MAY list keys only for providers in `CuratedProviders()`. Each entry
  carries `id`, `name`, `category` (`direct_lab` or `cloud_aggregator`),
  `base_url`, `route_kind` (`openai` or `anthropic`) and
  `live_routing_supported`.
- v0.1.0 allowlist: `openai`, `google_ai_studio`, `moonshot`, `zai`,
  `aws_bedrock_mantle` (region-pinned host `bedrock-mantle.<region>.api.aws`),
  `venice`, `openrouter`, `together`, `fireworks`, `deepseek`, and `anthropic`.
- `anthropic` (direct `api.anthropic.com`) MUST stay
  `live_routing_supported: false` until a `/v1/messages` upstream adapter
  exists. Claude capacity is sellable through `aws_bedrock_mantle` or
  `openrouter` keys meanwhile.
- Adding a provider requires an allowlist entry (host pattern, region rule,
  route kind) and a spec version bump. UI copy MUST NOT name a provider that has
  no entry.
- The probe (`ProbeModel`, on `main`) sends one minimal completion request
  (`max_tokens: 1`, 10 s timeout) with the seller's key and checks that the
  upstream answers cleanly and reports a model matching the mapped upstream or
  Malibu model ID (dated or versioned suffixes allowed). Once intake exists
  (R003), it MUST run this probe per candidate model before an offer goes live.
  Probe calls are never billed to buyers or credited to sellers.

### SPEC-056-R003 - Seller API surface and auth boundaries

Contract for the public routes. On `main` since v0.2.0; no environment enables them yet.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/v1/seller/providers` | Allowlist from R002 |
| `POST` | `/v1/seller/auth/challenge` | SIWE challenge for programmatic sellers |
| `POST` | `/v1/seller/auth/keys` | Verify SIWE, mint a scoped `ml_seller_` key |
| `POST` | `/v1/seller/discover` | Live probe per candidate model (R002) |
| `POST` | `/v1/seller/offers` | Create an offer (pricing mode, `cap_daily_usd`) |
| `GET` | `/v1/seller/offers` | List offers with status, health and cap usage |
| `PATCH` / `DELETE` | `/v1/seller/offers/{id}` | Reprice, change cap, pause or remove |
| `POST` | `/v1/seller/offers/{id}/check-again` | Re-probe a retired offer and reactivate it |
| `POST` | `/v1/seller/payout-wallet` | Bind the Base payout wallet once (proxied to `/internal/seller-ledger/wallet`). A SIWE seller's verified wallet is bound automatically at key minting. |
| `GET` | `/v1/seller/earnings` | Earnings summary and an anonymized request feed |
| `GET` | `/v1/seller/health-log` | Recent passive failures, backoffs and recoveries |
| `GET` | `/v1/seller/payouts` | Balances and Base payout history (proxied from SPEC-005 Appendix H) |
| `POST` | `/v1/seller/payouts/withdraw` | Withdraw to the bound Base wallet (proxied from SPEC-005 Appendix H) |

- **Two auth paths, one scope.** `/v1/seller/*` MUST accept either a Console
  session backed by a verified GitHub identity, or an `ml_seller_` key.
  Demo, wallet-session, prepaid-only and budgeted sub-keys MUST be rejected on
  `/v1/seller/*`.
- **`ml_seller_` keys are seller-only.** They MUST be rejected on every buyer
  inference and billing route. Buyer keys and Console buyer sessions MUST NOT
  gain seller powers beyond what the Console seller view exposes.
- **The Gateway derives `seller_account_id`** from the authenticated caller and
  passes it to the Coordinator with the Gateway service token. A
  client-supplied account ID MUST be ignored.
- Wallet, earnings-balance and payout routes MUST be thin proxies to
  `/internal/seller-ledger/*`. The Gateway MUST NOT keep its own earnings or
  payout balance.
- The request feed lists the newest Coordinator `seller_earnings` rows (offer,
  model, amount, time); token counts and latency are not joined yet. It is
  display data, not a balance. `recent_requests` counts the feed (at most
  50). `today_earned_usd` sums the feed and sets `today_earned_partial` when
  the feed does not reach back past today. `today_cap_usd` sums the daily caps
  of active offers; `today_cap_unlimited` is true when one has no cap.
- **Payout wallet binding.** A Console seller's first bind MUST carry a fresh
  GitHub sign-in (a completed GitHub OAuth flow; GitHub may reuse an active
  browser session) and a SIWE signature from the wallet being bound. The
  sign-in is `GET /auth/github/start?action=seller_bind&return_to=...`; its
  callback redirects to `return_to` with the ticket in the URL fragment
  (`#seller_bind=<ticket>`, never sent to a server) and, for a new account,
  the usual `?handoff=`. If no ticket can be issued, an existing account gets
  `?error=<code>` and a new account still gets its `handoff` plus
  `?seller_bind_error=<code>`. Callback-owned params (`handoff`,
  `seller_bind`, `seller_bind_error`, `error`) preset on `return_to` are
  dropped (a preset fragment holding one is dropped whole). The
  redirect-only codes are `seller_marketplace_unavailable` (retry later)
  and `seller_bind_ticket_failed` (sign in again). The ticket is single-use, belongs to the signed-in account,
  expires after 10 minutes, and a newer sign-in replaces it. A Console sign-in that issues a key
  (`action=mint`, or a new account) MAY also carry `#seller_bind=<ticket>`
  next to `?handoff=`, so a new seller signs in with GitHub once. It is best
  effort: it is added only while the marketplace is active and `return_to`
  has no fragment of its own, and when the ticket cannot be issued the
  sign-in completes unchanged, without the fragment. The bind sends
  it in the `X-Malibu-Seller-Bind-Ticket` header; a missing, foreign, expired
  or spent ticket fails with `401 seller_fresh_signin_required` (a store
  failure is `503 seller_auth_unavailable`), and a failed signature check
  does not spend it; it is spent before the ledger call. An unsigned bind
  fails with `400 payout_wallet_signature_required`. Every Gateway instance
  MUST share one seller marketplace database, or tickets and challenges
  issued on one instance fail on another. An `ml_seller_` key
  binds only its own SIWE wallet, also automatically at key minting or its
  first offer. A bound wallet is locked: the same address answers `200`, a
  different one `409 payout_wallet_locked`. The Coordinator ledger enforces the
  lock (bind once), so concurrent first binds cannot both win. A Console seller's offer
  creation without a bound wallet fails with `412 seller_payout_wallet_required`.
  Every new binding is recorded, and the account's GitHub email (when one is
  on file and mail is configured) gets a notice naming the wallet.
- **Seller keys stay scoped.** An `ml_seller_` key on any buyer route fails
  with `403 seller_key_not_for_inference`.
- **Withdraw pinning.** `/v1/seller/payouts/withdraw` requires `payout_address`
  (Console) or `expected_payout_address` and forwards it to the ledger as
  `expected_payout_address`; when both are sent they MUST match. Only the
  `sponsored` mode (the default) is accepted. A present `amount_credits` MUST
  be a positive integer of micro-USDC; absent means as much of the available
  balance as the ledger's per-payout cap allows. A seller may request at most 5
  withdrawals a minute per account and per IP; past that the Gateway answers
  `429 seller_withdraw_rate_limited` with `Retry-After: 60` (the ledger's 24-hour
  caps keep `429 seller_payout_velocity_exceeded`).
- **Live checks.** Discover, create and check-again share a per-seller and
  per-IP budget of live probes a minute. Discover checks at most 20 models, a
  few at a time under one deadline, and sets `truncated` when the provider has
  more. Each entry of its `models` list carries `model_id`, `display_name` and
  `check`; a `check` carries `model_id`, `ok`, `status_code`, `latency_ms` and
  `error_code` only. A passing discover check is reused once, for a create of
  the same key, endpoint and model within 2 minutes. Check-again applies only
  to a retired (`system:chronic_failure`) offer whose model is still sold
  through its provider at the same upstream model; active offers recover
  through passive health only.
- **No supply disclosure.** `/v1/seller/*` responses MUST NOT reveal upstream
  model IDs or which supplier serves Malibu a model; offer views omit
  `upstream_model`. The provider catalog is built from public model IDs and
  aliases only.
- Sellers MUST NOT see prompts, outputs or buyer identity.
- Errors use `{error:{type, code, message}}`.
- **Self-serve gate.** `GET /v1/seller/providers` exposes `self_serve` (`bool`).
  While `seller_marketplace.self_serve` is `false`, non-partner accounts MUST
  be rejected with `403 seller_self_serve_closed` on `POST /v1/seller/discover`,
  `POST /v1/seller/offers`, `POST /v1/seller/offers/bulk`,
  `POST /v1/seller/offers/{id}/check-again`, and `PATCH /v1/seller/offers/{id}`
  when the trimmed `status` is `active`. Listing reads, pausing or deleting
  offers, earnings, health logs and withdrawals remain open.

### SPEC-056-R004 - Dual pricing, order book and passive health

Contract for routing. Not yet implemented in v0.1.0.

- **Pricing modes.** Every offer uses one of two modes:
  - `buyback`: the seller accepts Malibu's standard buyback factor of the
    reference price. No manual repricing. Where that factor is published is an
    open design point; it is not part of the SPEC-023 rate card today.
  - `cost_multiplier`: the seller sets a multiplier of Malibu's reference price
    in `[0.50, 0.95]` to rank earlier.
- **Seller protections:** per-offer `cap_daily_usd`, and pause or delete that
  takes effect in routing within one order-book reload (target 15–30 s).
- **Order book.** `router_backend` reloads active, healthy offers into memory on
  a fixed interval and tries them in order of effective cost factor, cheapest
  first (pricing mode only breaks ties), then Malibu's own upstreams. When
  `seller_marketplace.self_serve` is `false`, the order book filters out offers
  whose `seller_account_id` is not in `seller_marketplace.partner_accounts`.
- **Eligibility.** Seller offers MUST NOT serve privacy-class or
  privacy-sorted requests, TEE-routed models, wholesale routes, video inputs,
  or requests whose hold is not prepaid-funded or carries promo-bound or
  Stripe-funded credits (the signals known at hold time; R005 re-checks crypto
  funding at settlement). A buyer MUST NOT be routed to their own offer.
- **Fallthrough.** Any non-200 status or timeout from a seller key before the
  first byte MUST fall through to the next offer, then to Malibu's own
  upstreams, with no buyer-visible error. At most 2 seller offers are tried per
  request.
- **Passive health and backoff.** No pings while healthy. A live failure marks
  the offer unhealthy until a backoff expires:

  | Upstream result | Backoff ladder |
  |---|---|
  | `429` | 15 s → 20 s → 30 s |
  | `5xx` or timeout | 30 s → 10 min |
  | `401` / `402` / `403` | 10 min → 1 h |
  | any other non-200 | same as `5xx` |

  After the backoff, the next eligible request is the recovery probe; success
  restores `healthy`. An offer with 100 consecutive failures spanning at least
  7 days becomes `system:chronic_failure`. Only
  `POST /v1/seller/offers/{id}/check-again` can reactivate it; `PATCH` cannot.

### SPEC-056-R005 - Seller ledger and payouts defer to SPEC-005 Appendix H

The Coordinator ledger in SPEC-005 Appendix H is the only normative source for
seller earnings, payout constants, caps and the payout state machine
(ADR-002). SPEC-056 adds no ledger rules of its own.

- Seller earnings and payouts MUST be recorded and settled only through
  `/internal/seller-ledger/*` as specified in SPEC-005 Appendix H.
- Any seller-facing surface (R003, Console) MUST read payout minimum, hold
  window, caps and payout state from that ledger, never from its own copy.

**Informative summary (non-normative; SPEC-005 Appendix H and the code win on
any difference):** earnings accrue only on crypto-funded spend confirmed by
`debitCryptoHeadroomTx` (never Stripe, promo or allowance credits) and are
available immediately (`hold_window_hours = 0`); a withdrawal needs `$1.00`
available; the seller share is clamped below the crypto-eligible buyer amount;
per-transaction and 24 h caps apply with one payout in flight per seller;
payouts go `queued → submitted → paid` (or `failed`) and are confirmed against
at least two Base RPCs; seller payout wallets never become buyer wallet links;
payouts are sent from `payout.security.seller_treasury_address`, which differs
from the provider `payout.security.hot_wallet_address`, and withdraw fails
closed with `503` when the treasury or verifier is missing. Payout modes are
`sponsored` (default; Malibu broadcasts from the seller treasury) and
`self_submit` (seller-submitted EIP-3009 authorization; not implemented).

### SPEC-056-R006 - Operator deployment checklist and runbook

Before enabling the marketplace in an environment, the operator MUST confirm:

1. **Feature switch.** The Gateway `seller_marketplace` block defaults to
   off. With it off, `/v1/seller/*` returns `503 seller_marketplace_unavailable`
   and no seller offer is routed. Its keys are `enabled`, `db_path`,
   `proxy_url` (http, https or socks5, may be `env:NAME`; credentials never
   over http), `local_egress_ip`, `allow_shared_egress` (dev and staging
   only) and `reload_interval_seconds`. `db_path` MUST be one file shared by
   every Gateway colour. At startup the Gateway checks that both vault keys
   are set, that the Coordinator seller ledger answers through
   `coordinator.buyer_url` with `coordinator.service_token`, and that the
   order book loads. If any check fails, the Gateway still serves, the
   marketplace stays off, a CRITICAL line is logged and
   `gateway_seller_marketplace_enabled` reads 0; it retries only on restart.
   On the TEE, enabling it is its own PR that also passes both vault keys
   through as required encrypted env (`scripts/check_tee_compose.py` pins
   the prod block to `enabled: false` until then).
1a. **Kill switch.** `kill_switch.seller_marketplace_off`, set at runtime
   through `POST /admin/kill-switch` and stored with the other switches,
   stops the seller API and seller routing (between offers too) without a
   restart; Coordinator payouts are paused separately. It applies at once on
   the instance that received the call and on other colours at their next
   restart, so set it on each live colour and check the gauge per colour.
   `true` in YAML cannot be cleared at runtime across restarts, a capacity
   pause never clears a stored `true`, and an imported database starts with
   it set. Seller metrics (`gateway_seller_*` on `/metrics`) need the
   operator key or loopback.
1b. **Migrations and rollback.** Seller store migrations are additive and
   readable by the previous release, because colours overlap. A rollback
   binary that finds a newer seller database refuses it, so the marketplace
   stays off on that colour while the Gateway keeps serving.
2. **Vault keys.** `MALIBU_SELLER_VAULT_KEK` and
   `MALIBU_SELLER_VAULT_FINGERPRINT_KEK` are both set from a secret store from
   first boot (32 bytes each, never committed); the vault will not start
   without the fingerprint key. On rotation, move the old KEK to
   `MALIBU_SELLER_VAULT_KEK_PREVIOUS` and keep the fingerprint key unchanged.
3. **Seller treasury.** `payout.security.seller_treasury_address` is a dedicated
   Base wallet, EIP-55 valid, not on the deny-list, and different from
   `payout.security.hot_wallet_address`. With `payout.enabled` or
   `payout.seller_worker.enabled` true, the Coordinator logs
   `seller verifier disabled (503 fail-closed)` at startup if not; with both
   false, withdraw returns `503` and nothing is logged.
4. **Verifier RPCs.** `payout.seller_worker.enabled` is true (it does not need
   `payout.enabled`, which would also turn on the SPEC-016 provider payout
   pipeline), and `payout.security.rpc_url_primary` and
   `payout.security.rpc_url_secondary` are HTTPS endpoints on distinct hosts,
   each with an SPKI pin (`payout.tuning.rpc_url_*_pin_spki`); config
   validation refuses to start otherwise. Transfers are verified at
   `payout.seller_worker.min_confirmations` Base blocks (default 3).
5. **Isolated egress.** Seller-key traffic leaves through a dedicated egress
   proxy or IP, separate from the egress used for Malibu's own upstream
   accounts, so a seller key that gets flagged cannot affect Malibu's accounts.
6. **Payout broadcaster.** The in-process seller treasury worker signs queued
   `sponsored` payouts. Of several Coordinator processes sharing a database,
   only the holder of the treasury's database lease persists or broadcasts a
   nonce, and an operator can pause it at runtime without a restart.
7. **Partner-only self-serve switch.** `seller_marketplace.self_serve`
   defaults to `false` and MUST stay `false` in `deploy/tee/docker-compose.prod.yaml`
   while listing is restricted to invited partner accounts.
   `seller_marketplace.partner_accounts` holds a comma-separated list of
   partner seller account IDs (supporting `env:NAME`; unset or case-insensitive
   `none` resolves to an empty set). Production TEE compose MUST require
   `MALIBU_SELLER_PARTNER_ACCOUNTS` (`${MALIBU_SELLER_PARTNER_ACCOUNTS:?required}`)
   so partner access is explicit on every deploy.

**Runbook (store-only actions, SPEC-005 Appendix H):**

- **Stuck `submitted` payout:** prove the transaction was dropped with
  `VerifyBaseTxInvalidated`, then call `OperatorReleaseDroppedSubmittedPayout`.
  A cancel transaction applies to `sponsored` payouts only. Never release a
  payout whose transaction may still land.
- **Self-dealing found after broadcast:** reconcile with
  `OperatorReconcileSettledSelfDealingPaid`. Do not re-send or claw back on chain
  from the runbook.

## 4. Implementation, tests, and journeys

Mappings live in `specs/CONFORMANCE.json`. Every requirement maps to code on
`main`.

## 5. Open gaps

- R004: where the `buyback` factor is published is undecided.
- R006: the prod TEE vault-key passthroughs land with the PR that enables
  the marketplace there.
- No environment runs the marketplace. Every requirement stays `pending` until
  deployed evidence exists.

## 6. Evidence

None yet.

## 7. Current contract notes

- Seller ledger route shapes, error codes and caps are owned by SPEC-005
  Appendix H and `golden/specs/seller-ledger.spec.json`.
- Payout amounts use integer micro-USD credits (`1000000` = `$1.00`).

## 8. Changelog and history

- 0.3.2 (2026-12-15): Add `seller_marketplace.self_serve` (default `false`) and
  `seller_marketplace.partner_accounts` (supports `env:NAME`, `none` = empty),
  returning `403 seller_self_serve_closed` for non-partner listing/activation
  while filtering non-partner offers from the order book and publishing
  `self_serve` on `GET /v1/seller/providers`.

- 0.3.1 (2026-12-14): The kill switch also cuts in between seller offers; a
  runtime swap stops and drains the old seller write worker (later writes run
  inline); seller routing counters on `/metrics`.

- 0.3.0 (2026-12-14): Gateway startup wiring behind `seller_marketplace`
  (off by default, fail-closed startup checks, isolated egress required),
  the `seller_marketplace_off` runtime kill switch, seller metrics, and the
  migration and rollback rules.

- 0.2.2 (2026-12-14): A Console seller's first wallet bind needs a fresh
  GitHub sign-in (seller bind ticket); new bindings send a notice; `ml_seller_`
  keys are refused on buyer routes; the per-minute withdraw limit has its own
  error code.
- 0.2.1 (2026-12-14): The Coordinator seller ledger now locks a bound payout
  wallet itself (bind once), closing the concurrent first-bind race.
- 0.2.0 (2026-12-14): The public `/v1/seller/*` routes, order book and seller
  routing are on `main`. Adds the signed, locked payout-wallet binding, withdraw
  pinning, the live-check budget and reuse, and the no-supply-disclosure rule.
- 0.1.0 (2026-12-14): Initial draft. Records the shipped vault, allowlist, probe
  and Coordinator seller ledger, and the contract for the remaining public
  routes, order book and operator checklist.
