# SPEC-056 - Seller API-Key & Quota Marketplace

**Version:** 0.1.0
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2710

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
  "depends_on": ["SPEC-002", "SPEC-005", "SPEC-006", "SPEC-052"],
  "implementation_status": "partial",
  "production_status": "not-deployed",
  "last_reconciled_commit": null,
  "last_reconciled_at": null,
  "evidence": [],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/2710",
    "rationale": "SPEC-056 v0.1.0 implements Phase 1 of the seller API-key & quota marketplace: envelope-encrypted key vault, SSRF-guarded provider allowlist & prober, IP/account rate-limited SIWE & offer APIs (/v1/seller/*), order book routing exclusion invariants, and operator-queued Base USDC payouts (/admin/seller-payouts). Automated hot-wallet EIP-3009 sweeper and signed production journey remain for Stage 2."
  }
}
```

## 1. Purpose and Scope

SPEC-056 specifies Malibu's **Seller API-Key & Quota Marketplace** (`seller-marketplace`), enabling quota holders to list OpenAI-compatible provider API keys (`buyback` at `0.90` or `cost_multiplier` in `[0.50, 0.95]`) for Base USDC settlement while strictly isolating buyer privacy, billing conservation, and key custody.

## 2. Requirements

### SPEC-056-R001 - Envelope-Encrypted Key Vault & SSRF-Guarded Egress

- Seller keys MUST be encrypted with per-offer 256-bit DEKs wrapped under `MALIBU_SELLER_VAULT_KEK` with canonical `OfferAAD(seller_account_id, offer_id, provider_id, base_url)` bound to both DEK wrapping and ciphertext, and NEVER returned in plaintext API responses or logs.
- Outbound probing and inference MUST pass curated allowlist host/region validation (`Providers`, `AllowedRegions`), reject private/loopback/link-local/CGNAT/NAT64/metadata IPs at both static and dial time (`NewIsolatedSellerHTTPClient`), enforce TLS >= 1.2, and disable HTTP redirects (`http.ErrUseLastResponse`).

### SPEC-056-R002 - Scoped Auth & Rate-Limited Management API (`/v1/seller/*`)

- `POST /v1/seller/auth/challenge` + `POST /v1/seller/auth/keys` verify dedicated seller-scoped SIWE messages (`https://malibu.tech/seller/auth`), retain consumed nonces until TTL expiry for per-IP caps, and mint `ml_seller_` keys rejected (`403 seller_key_not_allowed_on_buyer_route`) on all buyer inference and billing routes.
- Console auth on `/v1/seller/*` requires a verified GitHub identity and rejects demo, wallet-session, prepaid-only, and budgeted sub-keys. Probing endpoints enforce joint per-account and per-IP sliding-window limits (`20/min`) and `max 50` active offers / `cap_daily_usd <= 1_000_000`.
- Retired `system:chronic_failure` offers MUST pass `POST /v1/seller/offers/{id}/check-again` and cannot be reactivated or moved to `inactive` via `PATCH`.

### SPEC-056-R003 - Strict Route Eligibility & Fallback Isolation

- Seller offers MUST be excluded (`isSellerRouteEligible`) when non-pool privacy mode, `X-MacProvider-Privacy-Class`, `X-Malibu-Sort: privacy`, wholesale accounts/rates, TEE-routed models, video inputs, Anthropic nativehints, non-prepaid funding, `PromoBoundCredits > 0`, or `StripeFunded` apply.
- Buyer self-dealing (`seller_account_id == buyer_account_id`) MUST be skipped. Seller requests omit `prompt_cache_key`, disable hedged racing, cap retries (`max 2` offers), fall through cleanly on non-200 status before first token without mutating primary breakers/prefix affinity, and release concurrency slots after body close.

### SPEC-056-R004 - Conservation-Safe Accrual & Operator Payout Queue

- Coordinator `CloseRoutedHold` clamps `seller_earned_credits <= usdc_charge_credits` after excluding promo credits and Stripe-funded spend, suppresses affiliate commissions when `supplier_offer_id != ""`, and records attribution in `routed_charge_suppliers`.
- Gateway persists seller earnings synchronously (`AccrualWorker.Persist`) after confirmed `CloseRoutedHold` (and idempotently on `EffectRoutedClose` journal redrive prior to sealing).
- `POST /v1/seller/payouts/withdraw` locks withdrawals to the seller's bound Base wallet (`403 payout_address_mismatch` otherwise), fails closed on `self_submit` unless dev-stub mode is explicitly enabled, enforces `$0.01` min and per-tx/24h caps under `BEGIN IMMEDIATE`, and normalizes lowercased unique `tx_hash` values across `/admin/seller-payouts/{id}/mark-paid` and `/fail`.
