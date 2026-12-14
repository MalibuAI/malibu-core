# SPEC-056 - Seller API-Key & Quota Marketplace

**Version:** 0.1.0
Status: draft
Owner: @Augustas11
Issue: https://github.com/MalibuAI/malibu-core/issues/212

```json
{
  "spec_id": "SPEC-056",
  "title": "Seller API-Key & Quota Marketplace",
  "version": "0.1.0",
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
    "rationale": "SPEC-056 v0.1.0 documents the seller marketplace contract. The key vault, provider allowlist, prober and the Coordinator seller ledger (SPEC-005 Appendix H) are on main; the intake path, the public /v1/seller/* Gateway routes, order book, passive health machine, seller_marketplace.enabled switch and payout broadcaster are not yet implemented, and nothing is deployed."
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

### 1.1 Implementation status (v0.1.0)

| Area | Status | Where |
|---|---|---|
| Envelope key vault, credential fingerprint | on `main` | `gateway/internal/sellermarket/vault.go` |
| Provider allowlist, SSRF-guarded seller HTTP client | on `main` | `gateway/internal/sellermarket/providers.go` |
| 1-request live probe (building block; not yet called at intake) | on `main` | `gateway/internal/sellermarket/probe.go` |
| Seller earnings and payout ledger, S2S routes | on `main` | SPEC-005 Appendix H; `coordinator/internal/billing/seller_ledger.go` |
| Multi-RPC Base USDC transfer verifier | on `main` | `coordinator/internal/payout/base_transfer_verifier.go` |
| Public `/v1/seller/*` routes, `ml_seller_` keys | not implemented | R003 |
| Order book, dual pricing, passive health | not implemented | R004 |
| `seller_marketplace.enabled`, payout broadcaster | not implemented | R006 |

## 2. Dependencies and authority

- **SPEC-006:** buyer API Gateway, buyer auth and the `router_backend` path.
- **SPEC-005:** routed billing and **Appendix H (`seller-ledger`)**, which owns
  the seller ledger tables, S2S routes, error codes and operator runbook.
  SPEC-056 does not restate or override Appendix H.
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

Contract for the public routes. Not yet implemented in v0.1.0.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/v1/seller/providers` | Allowlist from R002 |
| `POST` | `/v1/seller/auth/challenge` | SIWE challenge for programmatic sellers |
| `POST` | `/v1/seller/auth/keys` | Verify SIWE, mint a scoped `ml_seller_` key |
| `POST` | `/v1/seller/discover` | Live probe per candidate model (R002) |
| `POST` | `/v1/seller/offers` | Create an offer (pricing mode, `cap_daily_usd`) |
| `GET` | `/v1/seller/offers` | List offers with status, health and cap usage |
| `PATCH` / `DELETE` | `/v1/seller/offers/{id}` | Reprice, change cap, pause or remove |
| `POST` | `/v1/seller/offers/{id}/check-again` | Re-probe a retired or paused offer |
| `POST` | `/v1/seller/payout-wallet` | Bind or change the Base payout wallet (new in v0.1.0; proxied to `/internal/seller-ledger/wallet`). A SIWE seller's verified wallet is bound automatically at key minting. |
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
- The request feed joins Coordinator `seller_earnings` rows (offer, request,
  amount, time) with Gateway request metadata (model, token counts, latency).
  It is display data, not a balance.
- Sellers MUST NOT see prompts, outputs or buyer identity.
- Errors use `{error:{type, code, message}}`.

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
  first (pricing mode only breaks ties), then Malibu's own upstreams.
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

### SPEC-056-R005 - Seller ledger, instant maturity and Base USDC payouts

The Coordinator ledger in SPEC-005 Appendix H is the only source of truth for
seller earnings and payouts.

- **Crypto-only finality.** `seller_earnings` accrues only on spend that
  `debitCryptoHeadroomTx` confirmed as crypto-funded. Stripe-funded, promo and
  allowance credits never pay a seller. Affiliate commission is not paid on
  seller-served charges.
- **Seller share cap.** Seller earnings per charge are clamped to at most 95%
  of the crypto-eligible buyer USDC (`maxSellerShareBps`), and are zero when
  the charge is self-dealing or carries no valid seller account and payout
  address.
- **Instant maturity.** `SellerEarningMaturityWindow = 0` (`hold_window_hours = 0`).
  Accrued earnings are available immediately.
- **Minimum and caps.** A withdrawal needs at least `$1.00` available
  (`min_payout_credits = 1000000`). Per-transaction, per-seller 24 h and global
  24 h caps apply. One payout can be in flight per seller.
- **States:** `queued → submitted → paid`; `queued → failed`; and
  `submitted → failed` only through the operator runbook (R006). Modes are
  `sponsored` (default; Malibu broadcasts the transfer from the seller treasury)
  and `self_submit` (the seller submits a signed EIP-3009 authorization
  themselves; not implemented). `confirm`
  requires a matching Base USDC transfer seen by at least two HTTPS RPCs
  (`VerifyBaseUSDCTransfer`).
- **Wallet isolation.** `seller_payout_wallets` and
  `seller_payout_wallet_history` MUST NOT write `account_wallet_links`. A seller
  payout address grants no buyer login or deposit attribution. Wallet history
  feeds self-dealing checks (`409 seller_payout_self_dealing`).
- **Dedicated treasury.** Payouts are sent from
  `payout.security.seller_treasury_address`, which MUST differ from the provider
  `payout.security.hot_wallet_address`. If the treasury or verifier is missing
  or invalid, withdraw fails closed with `503`.

### SPEC-056-R006 - Operator deployment checklist and runbook

Before enabling the marketplace in an environment, the operator MUST confirm:

1. **Feature switch (not yet implemented).** The Gateway
   `seller_marketplace.enabled` switch defaults to off. With it off, no
   `/v1/seller/*` route is served and no seller offer is routed.
2. **Vault keys.** `MALIBU_SELLER_VAULT_KEK` and
   `MALIBU_SELLER_VAULT_FINGERPRINT_KEK` are both set from a secret store from
   first boot (32 bytes each, never committed); the vault will not start
   without the fingerprint key. On rotation, move the old KEK to
   `MALIBU_SELLER_VAULT_KEK_PREVIOUS` and keep the fingerprint key unchanged.
3. **Seller treasury.** `payout.security.seller_treasury_address` is a dedicated
   Base wallet, EIP-55 valid, not on the deny-list, and different from
   `payout.security.hot_wallet_address`. With `payout.enabled` true, the
   Coordinator logs `seller verifier disabled (503 fail-closed)` at startup if
   not; with it false, withdraw returns `503` and nothing is logged.
4. **Verifier RPCs.** `payout.enabled` is true, and
   `payout.security.rpc_url_primary` and `payout.security.rpc_url_secondary`
   are distinct HTTPS endpoints, each with an SPKI pin
   (`payout.tuning.rpc_url_*_pin_spki`). **Side effect:** `payout.enabled` also
   turns on the SPEC-016 provider payout pipeline and its own config
   requirements (provider hot wallet and related settings). Do not flip it for
   the seller marketplace alone without that pipeline being ready.
5. **Isolated egress.** Seller-key traffic leaves through a dedicated egress
   proxy or IP, separate from the egress used for Malibu's own upstream
   accounts, so a seller key that gets flagged cannot affect Malibu's accounts.
6. **Payout broadcaster (not yet implemented).** Until a broadcaster signs from
   the seller treasury, queued payouts wait for an operator.

**Runbook (store-only actions, SPEC-005 Appendix H):**

- **Stuck `submitted` payout:** prove the transaction was dropped with
  `VerifyBaseTxInvalidated`, then call `OperatorReleaseDroppedSubmittedPayout`.
  A cancel transaction applies to `sponsored` payouts only. Never release a
  payout whose transaction may still land.
- **Self-dealing found after broadcast:** reconcile with
  `OperatorReconcileSettledSelfDealingPaid`. Do not re-send or claw back on chain
  from the runbook.

## 4. Implementation, tests, and journeys

Mappings live in `specs/CONFORMANCE.json`. R001, R002, R005 and R006 map to code
on `main`. R003 and R004 have no implementation mapping yet.

## 5. Open gaps

- R003 and R004: intake, public seller routes, `ml_seller_` keys, order book
  and passive health are not implemented.
- R004: where the `buyback` factor is published is undecided.
- R006: `seller_marketplace.enabled` and the payout broadcaster are not
  implemented.
- No environment runs the marketplace. Every requirement stays `pending` until
  deployed evidence exists.

## 6. Evidence

None yet.

## 7. Current contract notes

- Seller ledger route shapes, error codes and caps are owned by SPEC-005
  Appendix H and `golden/specs/seller-ledger.spec.json`.
- Payout amounts use integer micro-USD credits (`1000000` = `$1.00`).

## 8. Changelog and history

- 0.1.0 (2026-12-14): Initial draft. Records the shipped vault, allowlist, probe
  and Coordinator seller ledger, and the contract for the remaining public
  routes, order book and operator checklist.
