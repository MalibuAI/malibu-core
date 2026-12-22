# SPEC-056 - Seller API-Key & Quota Marketplace

**Version:** 0.4.20
Status: draft
Owner: @Augustas11
Issue: https://github.com/MalibuAI/malibu-core/issues/212

```json
{
  "spec_id": "SPEC-056",
  "title": "Seller API-Key & Quota Marketplace",
  "version": "0.4.20",
  "path": "specs/SPEC-056-seller-marketplace.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["seller-marketplace"],
  "supersedes": [],
  "depends_on": ["SPEC-005", "SPEC-006", "SPEC-052"],
  "implementation_status": "partial",
  "production_status": "partially-deployed",
  "last_reconciled_commit": "98e9e73a5fa98290265e6be15d752fbeedc928ce",
  "last_reconciled_at": "2026-12-16",
  "evidence": [
    {
      "artifact": "commit:98e9e73a5fa98290265e6be15d752fbeedc928ce",
      "source": "deploy/tee/docker-compose.prod.yaml",
      "captured_at": "2026-12-16",
      "expires_at": "2027-03-16"
    },
    {
      "artifact": "commit:dd24ba8b783557a47584e108a05c9b122e03d66c",
      "source": "deploy/tee/docker-compose.prod.yaml",
      "captured_at": "2026-12-16",
      "expires_at": "2027-03-16"
    },
    {
      "artifact": "commit:15105e4953649cb1e5ac8141cd7888d8ac5fe644",
      "source": "deploy/tee/docker-compose.prod.yaml",
      "captured_at": "2026-12-16",
      "expires_at": "2027-03-16"
    }
  ],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/2804",
    "rationale": "SPEC-056 v0.4.12 is partially deployed in production (reconciled at commit 98e9e73a, Gateway image e7f3882f, Coordinator v1.8.351). v0.4.13-v0.4.14 (Tier 1 and Tier 2 OpenAI-compatible providers and verified flag on GET /v1/seller/providers, R002) are on main, not deployed. Remaining open gaps: R008 provider-account binding and the R009 freeze notice email."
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

### 1.1 Implementation status (v0.4.11)

| Area | Status | Where |
|---|---|---|
| Envelope key vault, credential fingerprint | on `main` | `gateway/internal/sellermarket/vault.go` |
| Provider allowlist, SSRF-guarded seller HTTP client | on `main` | `gateway/internal/sellermarket/providers.go` |
| 1-request live probe, called by discover, create and check-again | on `main` | `gateway/internal/sellermarket/probe.go` |
| Seller earnings and payout ledger, S2S routes | on `main` | SPEC-005 Appendix H; `coordinator/internal/billing/seller_ledger.go` |
| Multi-RPC Base USDC transfer verifier | on `main` | `coordinator/internal/payout/base_transfer_verifier.go` |
| Public `/v1/seller/*` routes, `ml_seller_` keys | on `main`, off until `seller_marketplace.enabled` | R003; `gateway/internal/router/seller_api*.go` |
| Order book, dual pricing, passive health, seller routing | on `main`, off until `seller_marketplace.enabled` | R004; `gateway/internal/sellermarket/orderbook.go`, `gateway/internal/router/router_seller.go` |
| Discount pricing 5-80% per model, 5% fee floor, resale acknowledgements per offer | on `main`, not deployed (v0.4.11) | R003, R004; `gateway/internal/router/seller_api.go`, `gateway/internal/sellermarket/store.go` |
| `ml_seller_` rejection on buyer routes | on `main` | R003; `gateway/internal/router/auth_helpers.go` |
| `seller_marketplace.enabled` wiring, `seller_marketplace_off` kill switch | on `main`; enabled in `deploy/tee/docker-compose.prod.yaml` | R006; `gateway/cmd/gateway/seller_market.go`, `gateway/internal/config/seller_marketplace.go` |
| `self_serve` switch (`true` in prod under v0.4.1 open-beta override) & `partner_accounts` (deprecated) | on `main` (v0.3.2); ledger partner track and startup gate on `main`, not deployed (v0.4.6) | R003, R004, R006; `gateway/internal/config/seller_marketplace.go`, `gateway/internal/router/seller_api.go`, `gateway/internal/sellermarket/orderbook.go` |
| Seller payout worker (broadcaster) | on `main`, off by default | R006; `coordinator/internal/payout/seller_worker.go` |
| Console seller sign-in with a wallet (SIWE `ml_seller_` key in the browser) | not implemented; the routes exist, the Console does not call them | R003; `MalibuAI/malibu` `console/views/earn.js` |
| Partner and open ledger tracks, trust levels, payout holds, payout caps (Coordinator) | on `main`, not deployed, with the moving-up job (v0.4.4) | R007; SPEC-005 Appendix H.1; `coordinator/internal/billing/seller_accounts.go` |
| Open-track daily ceilings, order book track sync (Gateway) | on `main`, not deployed (v0.4.6) | R004, R007; `gateway/internal/sellermarket/orderbook.go`, `gateway/internal/router/seller_api.go`, `docs/runbooks/seller-self-serve-rollout.md` |
| Leaked-key deny list (Gateway) | on `main`, not deployed (v0.4.8) | R008; `gateway/internal/sellermarket/denylist.go`, `gateway/internal/router/seller_denylist.go` |
| Provider-account binding, credential groups by account | not implemented | R008 |
| Seller freeze, unfreeze, void of unpaid earnings (Coordinator) | on `main`, not deployed | R009; SPEC-005 Appendix H.1; `coordinator/internal/billing/seller_freeze.go` |
| Stolen-key report route, automatic freeze (Gateway) | on `main`, not deployed (v0.4.9); freeze notice email not implemented | R009; `gateway/internal/router/seller_reports.go`, `gateway/internal/sellermarket/reports.go` |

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
  `base_url`, `route_kind` (`openai` or `anthropic`), `live_routing_supported`
  and `verified` (boolean exposed on `GET /v1/seller/providers` since v0.4.13).
  `verified: true` is a curation-tier flag reserved for established labs and
  cloud inference platforms whose static HTTPS host and TLS endpoint are
  curated by Malibu; smaller or newer gateways and Tier 2 endpoints carry
  `verified: false`, and non-routable entries (`live_routing_supported: false`,
  such as direct `anthropic`) MUST keep `verified: false`. `verified` is a
  curation tier indicator, not an endorsement of third-party terms or uptime.
- v0.1.0 allowlist: `openai`, `google_ai_studio`, `moonshot`, `zai`,
  `aws_bedrock_mantle` (region-pinned host `bedrock-mantle.<region>.api.aws`),
  `venice`, `openrouter`, `together`, `fireworks`, `deepseek`, and `anthropic`.
- v0.4.13 Tier 1 additions (12 live-routable static HTTPS host allowlist
  entries): `zai_coding`, `groq`, `mistral`, `alibaba_dashscope_cn`,
  `meta_llama` (`verified: true`, major labs and cloud inference platforms),
  plus `akashml`, `concentrate`, `bankr`, `uncensored_ai`, `mordiem`, `engy`,
  and `capminal` (`verified: false` until promoted). The legacy
  `zai_coding_plan` ID was removed in v0.1.0
  before per-offer resale terms acknowledgements existed and remains rejected;
  since v0.4.11, every offer creation enforces `ack_provider_terms` and
  `ack_persists_state` server-side so the seller attests their specific plan
  permits resale, enabling `zai_coding` (`https://api.z.ai/api/coding/paas/v4`)
  under the same seller-attested terms model as all other allowlisted
  providers. Per R004,
  seller offers only ever serve non-TEE, non-ZDR routed-tier buyer traffic
  (matching existing international endpoints such as `api.deepseek.com`,
  `api.moonshot.ai`, and `api.z.ai`); TEE and ZDR-required buyers are never
  routed to seller offers, so international endpoints such as
  `dashscope.aliyuncs.com` do not introduce new data-residency exposure for
  protected tiers.
- v0.4.14 Tier 2 additions (17 live-routable OpenAI-compatible routers and
  compute hosts, static HTTPS host allowlist, `verified: false`): `baseten`,
  `ollama_cloud`, `morpheus`, `cheaperinference`, `jatevo`, `aiflow`,
  `dolphin`, `blazeapi`, `inferhub`, `neuralwatt`, `oneapi`, `orbio`,
  `pareto_inference`, `dot`, `zerog_compute`, `nararouter`, and `softforge`.
- Each item in `GET /v1/seller/providers` `providers[]` has the JSON shape:
  `{"id", "name", "category", "base_url", "live_routing_supported", "verified", "key_prefix_hint", "requires_region", "allowed_regions", "supported_models": [{"model_id", "display_name"}]}`.
- `anthropic` (direct `api.anthropic.com`) MUST stay
  `live_routing_supported: false` until a `/v1/messages` upstream adapter
  exists. Claude capacity is sellable through `aws_bedrock_mantle` or
  `openrouter` keys meanwhile.
- Adding a provider requires an allowlist entry (host pattern, region rule,
  route kind) and a spec version bump. UI copy MUST NOT name a provider that has
  no entry.
- `GET /v1/seller/providers` lists only allowlist entries a seller can use
  now: `live_routing_supported: true` and at least one live catalog model.
  Other entries, such as direct `anthropic`, stay in `CuratedProviders()` and
  in offer validation, and are left out of the list until they qualify. Each
  listed model carries a non-empty `display_name`: for a routed
  `catalog/models` model, its catalog `display_name`; otherwise a readable
  form of the model ID. `key_prefix_hint` is set only where the provider
  documents one key prefix (since v0.4.7).
- The probe (`ProbeModel`, on `main`) sends one minimal completion request
  (`max_tokens: 1`, 10 s timeout) with the seller's key and checks that the
  upstream answers cleanly and reports a model matching the mapped upstream or
  Malibu model ID (dated or versioned suffixes allowed). Once intake exists
  (R003), it MUST run this probe per candidate model before an offer goes live.
  Probe calls are never billed to buyers or credited to sellers.
- **Probe failures (v0.4.10).** A `429` whose OpenAI-style error names
  `insufficient_quota` (in `error.code` or `error.type`), or any `402`, means
  the seller's provider account is out of credit or over its quota: the
  probe MUST answer `provider_quota_exhausted` (permanent; the seller adds
  credit or raises the limit). Any other `429` is `rate_limited` (retry in a
  minute). An OpenAI quota `429` holds for the whole account, so discover
  stops probing the other models; when no model passed, discover answers
  `400 provider_quota_exhausted` (not `no_servable_models`), and create and
  check-again answer the same code. Only a `429` is read for the OpenAI
  error shape (any `402` is quota already): other providers' quota `429`s,
  and a quota error inside a `200` stream before the first token, keep their
  old codes. Rollout: deploy this Gateway only after the Console maps
  `provider_quota_exhausted` to its own copy, because the Console never
  shows server text.

### SPEC-056-R003 - Seller API surface and auth boundaries

Contract for the public routes. On `main` since v0.2.0; no environment enables them yet.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/v1/seller/providers` | Usable allowlist entries from R002, with model display names |
| `POST` | `/v1/seller/auth/challenge` | SIWE challenge for programmatic sellers |
| `POST` | `/v1/seller/auth/keys` | Verify SIWE, mint a scoped `ml_seller_` key |
| `DELETE` | `/v1/seller/auth/keys/current` | Revoke the presented `ml_seller_` key (Sign out) |
| `POST` | `/v1/seller/discover` | Live probe per candidate model (R002) |
| `POST` | `/v1/seller/offers` | Create an offer (`discount_percent` or pricing mode, `cap_daily_usd`, resale acknowledgements) |
| `GET` | `/v1/seller/offers` | List offers with status, health and cap usage |
| `PATCH` / `DELETE` | `/v1/seller/offers/{id}` | Reprice, change cap, pause or remove |
| `POST` | `/v1/seller/offers/{id}/check-again` | Re-probe a retired offer and reactivate it |
| `POST` | `/v1/seller/payout-wallet` | Bind the Base payout wallet once (proxied to `/internal/seller-ledger/wallet`). A SIWE seller's verified wallet is bound automatically at key minting. |
| `GET` | `/v1/seller/earnings` | Earnings summary and an anonymized request feed |
| `GET` | `/v1/seller/health-log` | Recent passive failures, backoffs and recoveries |
| `GET` | `/v1/seller/payouts` | Balances and Base payout history (proxied from SPEC-005 Appendix H) |
| `POST` | `/v1/seller/payouts/withdraw` | Withdraw to the bound Base wallet (proxied from SPEC-005 Appendix H) |
| `POST` | `/v1/seller/payouts/convert-credits` | Convert matured seller earnings into non-withdrawable Malibu API credits (proxied from SPEC-005 Appendix H.2, pending) |
| `POST` | `/v1/seller/reports/stolen-key` | Unauthenticated stolen-key leak report (R009) |

- **Two auth paths, one scope (extended to Google OAuth in v0.4.19).** Every
  authenticated `/v1/seller/*` route MUST accept either a Console session
  backed by a verified GitHub or Google OAuth identity, or an `ml_seller_` key.
  Because `gateway/internal/auth/google_oauth.go` stores a `"google"` identity
  row with `email = ""` when Google reports `email_verified: false`, Google
  seller auth (`authenticateSeller`) and Google `action=seller_bind` MUST
  require a stored `"google"` identity with a non-empty deliverable email;
  Google accounts without a verified email MUST be rejected with
  `403 seller_console_auth_required`. Setting `auth.google_oauth_enabled: false`
  blocks new `/auth/google/*` sign-ins and fresh Google `action=seller_bind`
  re-auth, while existing Console keys for accounts with an already-verified
  Google identity keep working on `/v1/seller/*`. Demo, wallet-session,
  prepaid-only and budgeted sub-keys MUST be rejected on all authenticated
  `/v1/seller/*` routes. (A SPEC-040 buyer wallet session stays rejected; a
  seller who signs in with a wallet uses the SIWE seller routes below instead.)
  Verified Google OAuth Console accounts are buyer-capable Console accounts and
  MAY list offers, bind a Base payout wallet using a fresh Google OAuth
  re-authentication ticket (`GET /auth/google/start?action=seller_bind` issuing
  `X-Malibu-Seller-Bind-Ticket` alongside a wallet SIWE signature, and optional
  `#seller_bind=<ticket>` on `action=mint`/new-account Google sign-in), convert
  matured earnings into Malibu API credits (`POST /v1/seller/payouts/convert-credits`),
  and withdraw USDC on Base identically to GitHub Console accounts. The four
  unauthenticated endpoints (`GET /v1/seller/providers`, `POST /v1/seller/auth/challenge`,
  `POST /v1/seller/auth/keys`, and `POST /v1/seller/reports/stolen-key`) are
  exempt: `POST /v1/seller/reports/stolen-key` ignores any presented credentials,
  never grants seller scope, and MUST NOT be blocked by the demo/wallet/prepaid
  rejection rule.
- **Wallet-first Console sellers (v0.4.0).** The Console Earn view MUST let a
  seller sign in with a wallet alone: it calls `/v1/seller/auth/challenge`,
  has the seller's injected Base wallet sign the SIWE message, and calls
  `/v1/seller/auth/keys` for an `ml_seller_` key, which binds that wallet as
  the payout wallet (the existing rule for programmatic sellers). The Console
  MUST NOT require a GitHub sign-in to sell; GitHub stays an optional path.
  The Console MAY keep a minted `ml_seller_` key in `sessionStorage` (one
  tab, cleared when the tab closes) so a reload needs no new signature, and
  MUST clear it on sign-out. It MUST NOT put the key in `localStorage`,
  cookies or the URL. Script injected into the page could read the key from
  memory as easily as from `sessionStorage`, and the key can only withdraw to
  the wallet bound when it was minted, so memory-only storage would cost a
  signature on every reload for little protection.
- **Session keys and revoke (v0.4.12).** A key minted with `session: true`,
  or with the label `Malibu Console` (what the Console sends), is a session
  key: it expires 24 h after minting and the mint answer carries
  `expires_at`. Other keys never expire. An account holds at most 20 live
  keys; expired and revoked keys do not count. Minting a session key at the
  cap revokes the account's oldest live session keys to make room, so a
  Console seller is never locked out; minting another key at the cap, or a
  session key when every live key is permanent, is refused with
  `409 too_many_seller_keys`. A wallet whose seller account was deleted
  (SPEC-006 §5.16) gets `403 seller_account_deleted`. `DELETE /v1/seller/auth/keys/current` accepts
  only an `ml_seller_` bearer and revokes that key (`200 {"revoked": true,
  "key_id"}`); any other bearer, or a revoked or expired key, gets
  `401 invalid_seller_key`. The Console calls it on Sign out and ignores a
  failure. An expired or revoked key gets `401 invalid_seller_key` on every
  seller route, which ends the Console session. Every Gateway start gives active
  `Malibu Console` keys without an expiry (older keys, or keys an older
  colour minted) the 24 h lifetime from their creation time, and marks
  session keys past expiry revoked, so an older image refuses them too.
  `DELETE /v1/seller/auth/keys/current` works while
  `seller_marketplace_off` is on. Clients MUST NOT send `session: true`
  until every colour runs v0.4.12: an older Gateway refuses the unknown
  field with `400`. A seller who signs up this way is on the `open`
  track (R007), so while `seller_marketplace.self_serve` is `false` they can
  sign in but cannot list offers. Seller abuse controls rest on R007-R009,
  not on the sign-in method.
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
- **Payout wallet binding.** A seller signed in with a wallet has the signing
  wallet bound when its `ml_seller_` key is minted, with no further step. A
  Console seller signed in with GitHub or Google OAuth binds separately: the
  first bind MUST carry a fresh OAuth sign-in (a completed GitHub or Google
  OAuth flow; the identity provider may reuse an active browser session, and
  Google requires a verified non-empty email) and a SIWE signature from the
  wallet being bound. The sign-in is
  `GET /auth/github/start?action=seller_bind&return_to=...` or
  `GET /auth/google/start?action=seller_bind&return_to=...`; its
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
  (`action=mint`, or a new account) via GitHub or verified Google OAuth MAY
  also carry `#seller_bind=<ticket>` next to `?handoff=`, so a new seller signs
  in once. It is best effort: it is added only while the marketplace is active
  and `return_to` has no fragment of its own, and when the ticket cannot be
  issued the sign-in completes unchanged, without the fragment. The bind sends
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
  Every new binding is recorded, and the account's deliverable GitHub or Google
  email on file (when mail is configured) gets a notice naming the wallet.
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
- **Resale acknowledgements (v0.4.11).** `POST /v1/seller/offers` and
  `POST /v1/seller/offers/bulk` MUST carry `ack_provider_terms: true` (the
  seller's agreement with the provider allows reselling or sharing access to
  the key, and the seller alone answers for the provider's terms and their
  account standing) and `ack_persists_state: true` (the provider may keep
  records of buyers' calls on the seller's account). A missing or `false`
  value fails with `400 seller_terms_ack_required` before any live probe.
  The Gateway stores, per offer, its own `terms_version`
  (`seller_terms_version` on `GET /v1/seller/providers`) and the server time
  of both acknowledgements (`ack_provider_terms_at`, `ack_persists_state_at`),
  never a client-supplied time, and returns them on offer views. Offers
  created before v0.4.11 have none. The provider list is not filtered on
  provider-terms grounds; the seller is responsible for having the right to
  resell. The columns are nullable and added outside the versioned
  migrations, so `PRAGMA user_version` is unchanged and the previous release
  still opens the database.
- **Self-serve gate (`v0.3.2` on `main`).** `GET /v1/seller/providers` exposes
  `self_serve` (`bool`). While `seller_marketplace.self_serve` is `false`,
  non-partner accounts MUST be rejected with `403 seller_self_serve_closed` on
  `POST /v1/seller/discover`, `POST /v1/seller/offers`,
  `POST /v1/seller/offers/bulk`, `POST /v1/seller/offers/{id}/check-again`, and
  `PATCH /v1/seller/offers/{id}` when the trimmed `status` is `active`.
  Listing reads, pausing or deleting offers, earnings, health logs and
  withdrawals remain open. (Partner membership is the ledger `partner` track
  of R007; `seller_marketplace.partner_accounts` is deprecated.)

### SPEC-056-R004 - Dual pricing, order book and passive health

Contract for routing. Not yet implemented in v0.1.0.

- **Pricing modes (updated v0.4.16).** The buyer always pays Malibu's rate
  card; the offer sets the seller's share of that charge. Malibu keeps a
  discount of at least 30%, so a seller is paid at most 70%
  (`marketplace_fee_bps` 3000, `MaxCostMultiplierBps` 7000) and at least 5%
  (`MinCostMultiplierBps` 500, 95% discount).
  - `buyback` mode is **retired** for new offers and PATCH updates (rejected
    with `400 invalid_pricing`). Pre-existing offers with `pricing_mode !=
    'cost_multiplier'` or `cost_multiplier_bps > 7000` (discount < 30%) are
    automatically paused on store open, excluded from `ListActiveOffers` and
    the order book, and cannot be reactivated until repriced into 30-95%.
  - `cost_multiplier`: the seller sets a share of Malibu's reference price in
    `[0.05, 0.70]` (500..7000 bps) to rank earlier.
- **Discount pricing (v0.4.11, widened v0.4.16).** `discount_percent`, a whole
  number from 30 to `max_discount_percent` (`min_discount_percent` is 30; the
  Console pre-fills `default_discount_percent`, 50), is the seller-facing form
  of `cost_multiplier`: `cost_multiplier_bps = (100 - discount_percent) * 100`.
  A fractional value, out-of-range value, or missing pricing fails with
  `400 invalid_pricing`. `max_discount_percent` is
  `seller_marketplace.max_discount_percent` (30..95; unset means 50), and
  `min_multiplier` follows it. It caps new prices only: stored in-range offers
  keep their price, and routing and earnings accept any share in
  `[0.05, 0.70]`. The operator MUST NOT raise `max_discount_percent` above 50
  until every serving colour, and every release a rollback could return to,
  runs v0.4.11 or later (and MUST raise to 95 only once every serving colour
  and rollback target runs v0.4.16 or later): a pre-v0.4.11 release pays any
  stored share below 0.50 at its 0.90 buyback factor and refuses to update
  such an offer.
  It is accepted on `POST /v1/seller/offers`, `POST /v1/seller/offers/bulk`
  and `PATCH /v1/seller/offers/{id}`, and MUST NOT be combined with
  `pricing_mode` or `cost_multiplier` (`400 invalid_pricing`). On bulk create,
  `model_discounts` (`{model_id: discount_percent}`, matched case-insensitively
  against `models`) overrides the `discount_percent` default per model; it
  requires `discount_percent` and names only requested models. Offer views
  return `discount_percent` next to `cost_multiplier`. `pricing_mode` and
  `cost_multiplier` stay accepted for existing callers, with the same floor.
  When a JSON object repeats the same key, the last value counts.
- **Rollout order (v0.4.11).** The Console sends `discount_percent`,
  `model_discounts` and the acknowledgements only when
  `GET /v1/seller/providers` returns `seller_terms_version` (an older Gateway
  refuses unknown fields), and otherwise sends `pricing_mode` and
  `cost_multiplier`. That Console MUST be live before this Gateway is
  deployed, because this Gateway refuses a create without the
  acknowledgements.
- **Seller protections:** per-offer `cap_daily_usd`, and pause or delete that
  takes effect in routing within one order-book reload (target 15–30 s). The
  daily cap applied in routing is the lower of the seller's `cap_daily_usd`
  and the trust-level ceiling of R007, counted per credential group (R008).
- **Order book.** `router_backend` reloads active, healthy offers into memory on
  a fixed interval and tries them in order of effective cost factor, cheapest
  first, then Malibu's own upstreams. Among offers with the same effective
  cost factor, `partner` sellers go first, then open sellers by higher trust
  level (R007), then pricing mode (the Gateway order is tested in
  `gateway/internal/sellermarket/ledger_tracks_test.go`; the formal ledger
  model does not cover routing). While
  `seller_marketplace.self_serve` is `false`, the order book filters out offers
  from sellers not on the ledger `partner` track (R007).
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
  | other `429` | 15 s → 20 s → 30 s |
  | `5xx` or timeout | 30 s → 10 min |
  | `401` / `402` / `403`, or a `429` naming `insufficient_quota` (v0.4.10) | 10 min → 1 h |
  | any other non-200 | same as `5xx` |

  An out-of-quota `429` is recorded as `402`, code `upstream_quota_exhausted`,
  with the reason noting the provider sent `429`; a plain `429` keeps
  `upstream_rate_limited`.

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
available immediately for `partner` sellers and after a hold per trust
level for `open` sellers (R007); a withdrawal needs `$1.00`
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
7. **Partner-only self-serve switch and self-serve gate.**
   `seller_marketplace.self_serve` defaults to `false` and MUST stay `false` in
   `deploy/tee/docker-compose.prod.yaml` while listing is restricted to
   invited partners: sellers on the ledger `partner` track (R007). The
   deprecated `seller_marketplace.partner_accounts` (comma-separated IDs,
   `env:NAME`, `none` = empty, required via
   `${MALIBU_SELLER_PARTNER_ACCOUNTS:?required}` on prod TEE gateway) is kept
   only for rollback to an older image and is drift-logged at startup. The
   marketplace MAY be enabled for `partner` sellers on its own.
   `seller_marketplace.self_serve` SHOULD NOT be set to `true` until R007, the
   R008 deny list, and R009 are deployed in the same environment so that
   open-track ceilings apply in routing, reported keys are refused, and
   stolen-key reports stop payouts. Under an explicit operator-approved
   open-beta override while `R007-R009` are being implemented,
   `deploy/tee/docker-compose.prod.yaml` MAY set `self_serve: true` while
   payout blast radius is bounded by a small operator-managed seller treasury
   balance (`MALIBU_SELLER_PARTNER_ACCOUNTS` stays required so a rollback to
   an older image never drops partners). Once R007-R009 are deployed,
   whenever `seller_marketplace.self_serve` is `true`, Gateway startup MUST
   call `GET /internal/seller-ledger/config` (SPEC-005 Appendix H.1) and verify
   that `hold_hours.new > 0` and `hold_hours.established > 0`, AND verify that
   Gateway's configured `seller_marketplace.open_daily_ceiling_usd.new > 0` and
   `seller_marketplace.open_daily_ceiling_usd.established > 0`; if any required
   hold or ceiling is missing or `<= 0`, or if the S2S call fails, Gateway MUST
   fail closed by forcing `self_serve` off (partner-only mode) and logging
   `CRITICAL`. Rollout order when R007 lands: deploy Coordinator Appendix H.1
   (`GET /internal/seller-ledger/config`) before repinning an R007 Gateway image
   to `deploy/tee/docker-compose.prod.yaml`, provide positive defaults or explicit
   `open_daily_ceiling_usd.{new, established}` config, and tighten
   `scripts/check_tee_compose.py` to require `open_daily_ceiling_usd.{new, established} > 0`
   whenever `self_serve` is `true` so open-beta prod cannot silently revert to
   partner-only mode at startup. Provider-account binding (the rest of R008) is not part of this
   gate. Only a `trusted` open seller, who reached that level through a clean
   window, may be paid with no hold.

7a. **Operator analytics (`GET /admin/seller/analytics`).** Operator-bearer only
   (matching sibling `/admin/seller/*` routes), returns a read-only rollup over
   seller offers and Coordinator seller ledger balances (`generated_at`,
   `marketplace_enabled`, `ledger_ok`, `totals`, `models`, `offers`, `sellers`),
   omitting encrypted keys, key fingerprints, key `last4`, upstream model IDs,
   and payout wallet addresses. Requests are guarded by a concurrency cap
   (`adminAnalyticsMaxInFlight = 2` -> retryable `503 seller_analytics_busy`),
   bounded offer scan (`adminAnalyticsMaxOffers = 10000`, setting
   `totals.offers_truncated` and `totals.sold_partial`), bounded seller ledger
   fan-out prioritizing sellers with offers (`adminAnalyticsMaxSellers = 500`
   across a fixed `8`-worker pool, setting `totals.sellers_truncated` and
   `totals.sold_partial`), and a single `20s` end-to-end deadline (deadline
   expiry or client cancellation aborts with retryable `503
   seller_analytics_failed` rather than returning partial `200`; store errors
   return retryable `500 seller_analytics_failed`; no separate `schemas/` JSON
   file per Section 5).

**Runbook (store-only actions, SPEC-005 Appendix H):**

- **Stuck `submitted` payout:** prove the transaction was dropped with
  `VerifyBaseTxInvalidated`, then call `OperatorReleaseDroppedSubmittedPayout`.
  A cancel transaction applies to `sponsored` payouts only. Never release a
  payout whose transaction may still land.
- **Self-dealing found after broadcast:** reconcile with
  `OperatorReconcileSettledSelfDealingPaid`. Do not re-send or claw back on chain
  from the runbook.

### SPEC-056-R007 - Seller tracks, trust levels, payout holds and ceilings

Contract added in v0.4.0. On `main`, not deployed (Coordinator v0.4.2 to
v0.4.4, Gateway v0.4.5 and v0.4.6). The ledger parts (tracks and
levels table, holds, payout caps) are owned by SPEC-005 Appendix H; this
requirement sets the tracks, the levels and the Gateway's use of them.

- **Tracks.** Every seller account is on one track:
  - `partner`: a company Malibu onboards itself under an agreement, which
    gives Malibu recourse outside the ledger. Only an operator sets or removes
    it, with a recorded reason; no seller action and no automatic job does.
  - `open`: everyone else, including every account created through self-serve
    sign-up (R003). An account with no track recorded is `open`.
  The Coordinator seller ledger is the only authoritative source of a seller's
  track and level once SPEC-005 Appendix H.1 lands; the Gateway reads all
  accounts' `{track, trust_level}` snapshots on each order-book reload via
  `GET /internal/seller-ledger/accounts` (`GET /v1/seller/offers` reads the
  same snapshot; `GET /v1/seller/earnings` reads `summary`). If `GET /internal/seller-ledger/accounts`
  fails at reload, the Gateway MUST exclude uncached sellers from routing and
  listing (for both `self_serve: false` and `self_serve: true`) until a
  successful read, never routing unread sellers under a default level and never
  falling back to `seller_marketplace.partner_accounts`, which is deprecated
  and only compared with the ledger at startup (the seed is the Coordinator's
  `seller_ledger.partner_seed_accounts`). A snapshot older than
  max(3 reload intervals, 5 minutes) keeps partners and routes open sellers at
  level `new`.
- **Partner track.** No payout hold: earnings are available when accrued, as
  on `main` today. No trust level and no new-seller ceiling: R004 applies the
  seller's own `cap_daily_usd` only. The 24-hour payout cap is the one set on
  the account by the operator, or the ledger default ($500) when none is set.
  R008 and R009 still apply: reported or leaked keys are refused and their
  offers stop. A stolen-key report does not freeze a partner automatically
  (R009), but an operator freeze blocks a partner's payouts like any other
  seller's.
- **Open track: levels.** Each open account has one trust level: `new`,
  `established` or `trusted`. An open account with no level recorded is
  `new`.
- **Open track: holds.** Each earning matures after the hold of the seller's
  level at accrual time (SPEC-005 Appendix H). A hold may be zero hours.
  Defaults: `new` 72 hours, `established` 24 hours, `trusted` 0 hours. A
  level or track change MUST NOT shorten a hold already set on an earning.
  Earnings come only from crypto-funded buyer spend, so there are no card
  chargebacks to wait out; the hold exists to give a stolen key's real owner
  time to notice and report it (R009), which is normally hours to two days.
  An attacker can open new accounts and wallets cheaply, so long holds cost
  honest sellers far more than they cost an attacker; the ceilings below
  bound what one stolen key can earn instead.
- **Open track: ceilings.** Gateway config
  `seller_marketplace.open_daily_ceiling_usd` (`{new, established, trusted}`)
  caps what a credential group (R008) earns per UTC day at the ceiling of the
  seller's level. Launch defaults: `new: 25`, `established: 150`, `trusted: 0`
  (no level ceiling beyond the seller's own `cap_daily_usd`; `0` in `trusted`
  means uncapped by level, whereas `new` and `established` ceilings MUST be
  strictly positive when `self_serve` is `true`, per R006 item 7). R004 applies
  the lower of the seller's `cap_daily_usd` and the level ceiling.
- **Open track: payout caps.** Per-seller 24-hour payout caps follow the level
  (SPEC-005 Appendix H). Defaults: `new` $25, `established` $150, `trusted`
  $500.
- **Open track: moving up.** A Coordinator job (run hourly; SPEC-005 H.1) computes each open
  seller's `first_accrual_at_utc` from `MIN(created_at_utc)` over their
  non-voided `seller_earnings` rows. It moves `new` to `established` after 7
  clean days counted from `max(first_accrual_at_utc, level_changed_at_utc)`,
  and `established` to `trusted` after 14 clean days counted from
  `level_changed_at_utc` plus at least $100 of matured earnings. Either move
  needs a clean window: no freeze, stolen-key report or (once R008
  provider-account binding ships; ignored until then) `409 provider_account_claimed`
  flag in that window. Each change is recorded with its reason. No level leads
  to the `partner` track. A freeze (R009) MUST save the open seller's prior
  `trust_level` and `level_changed_at_utc`, set `trust_level = 'new'` and
  update `level_changed_at_utc = frozen_at_utc` at once; unfreezing without
  `restore_trust_level` keeps `new` and sets `level_changed_at_utc = now`
  (the unfreeze transaction timestamp) so the 7-day window restarts from
  unfreeze, while a false-positive report unfrozen with
  `restore_trust_level: true` restores `pre_freeze_trust_level` and
  `pre_freeze_level_changed_at_utc` without disqualifying the clean window.
- **Self-serve switch.** While `seller_marketplace.self_serve` (default `false`)
  is `false`, `POST /v1/seller/discover`, `POST /v1/seller/offers`,
  `POST /v1/seller/offers/bulk`, `POST /v1/seller/offers/{id}/check-again`, and
  `PATCH /v1/seller/offers/{id}` with trimmed `status` `active` MUST refuse a
  seller whose track is not `partner` with `403 seller_self_serve_closed`, and
  the order book MUST NOT route to offers of such sellers (matching the R003 and
  R006 item 7 gate). Listing reads, pausing or deleting offers, earnings, health
  logs and withdrawals remain open, and partner sellers are unaffected.
  R006 item 7 defines when `self_serve` may be enabled and the startup check.
- **Config.** Single-owner config per ADR-002, changeable without a release
  (values above are launch defaults). Gateway owns `seller_marketplace.self_serve`
  and `seller_marketplace.open_daily_ceiling_usd` (`{new, established, trusted}`,
  read at startup/reload and applied in `R004` + `R006` item 7). Coordinator owns
  `seller_ledger.hold_hours`, `seller_ledger.payout_cap_24h_credits`, and
  the moving-up thresholds (`seller_ledger.promotion`), exposing holds, payout caps and the thresholds to Gateway via
  `GET /internal/seller-ledger/config`.
- **Visibility.** `GET /v1/seller/offers` MUST return `track`, `trust_level`
  (null for partners) and `effective_cap_usd` per offer, and
  `GET /v1/seller/earnings` the seller's `hold_window_hours` and
  `next_mature_at_utc`. For open sellers, the Console MUST show the hold and
  the ceiling before an offer goes live. `GET /v1/seller/providers` MUST
  return `self_serve` (the switch's value), so the Console can tell visitors
  whether self-serve selling is open before they sign in.

### SPEC-056-R008 - Provider-account binding and leaked-key screening

Contract added in v0.4.0. The deny list is on `main`, not deployed
(v0.4.8); the rest is not implemented. It ships in two parts. The deny
list ships first and is part of the R006 item 7 self-serve gate. The
provider-account fingerprint, credential groups and
`409 provider_account_claimed` follow once an audit confirms which
allowlisted providers return a stable account ID on ordinary responses; they
are not part of the gate. Until then, every credential group is a key
fingerprint.

- **Provider account fingerprint (after the audit).** For a provider whose allowlist entry names
  where its responses carry an organization, project or account ID, the probe
  MUST read that ID and store only a keyed HMAC of it, `provider_account_fp`,
  under `MALIBU_SELLER_VAULT_FINGERPRINT_KEK`, on each offer made with the key.
  The plain ID MUST NOT be stored, logged or returned. A provider whose entry
  names no source gets no `provider_account_fp`.
- **Credential group.** An offer's credential group is its
  `provider_account_fp` when present, otherwise its key fingerprint. R004 and
  R007 count ceilings per credential group, so offers on one provider account
  share one ceiling whichever seller accounts list them.
- **One seller per provider account (after the audit).** Creating an offer whose
  `provider_account_fp` already belongs to another seller account MUST fail
  with `409 provider_account_claimed` and record a review flag for operators.
  Offers that already exist keep serving until that review.
- **Deny list (ships first).** Discover and create MUST refuse a key whose fingerprint is on
  the seller credential deny list, with `403 credential_reported`. Entries come
  from stolen-key reports (R009) and from fingerprints of known leaked keys an
  operator imports. The error MUST NOT say which source listed the key. An
  operator MAY remove an erroneous or rotated entry from the deny list with a
  recorded reason so the seller can list a fresh key or recover from a cleared
  report; removing an entry does NOT delete its retained report-history record
  used for R009 replay deduplication. Offers whose key is listed get status
  `system:reported`; a seller cannot reactivate one, and lifting the entry
  does not reactivate it either (the seller deletes the stopped offer and
  lists the key again). Operators
  use `GET`/`POST /admin/seller/denylist` (list; import raw leaked keys, which
  are fingerprinted and dropped) and `POST /admin/seller/denylist/remove`
  `{key_fingerprint, reason}`, all behind the operator bearer.

### SPEC-056-R009 - Stolen-key reports, freeze and void

Contract added in v0.4.0. The Coordinator freeze, unfreeze and void are
implemented (v0.4.3); the Gateway report route and automatic freeze are on
`main`, not deployed (v0.4.9). The freeze notice email is not implemented. The freeze and void states
are owned by SPEC-005 Appendix H.

- **Case IDs.** The Gateway mints a fresh random `case_id` for each report
  and never derives it from the key or provider, so a reporter cannot
  pre-claim the case the real owner's report would use.
- **Report route.** `POST /v1/seller/reports/stolen-key` takes a bounded JSON
  body (`<= 4 KiB`, over HTTPS only) `{provider_id, api_key}` with
  `ValidateKeyFormat` checked and no seller auth, so the key's real owner can
  use it. Gateway and ingress MUST NOT log request bodies or query parameters.
  It is rate-limited per IP and records reporter IP/timestamp on the opened
  case (never the key). Possession of the full plaintext API key is the proof
  that this specific credential escaped private custody; an unauthenticated
  caller without the raw key cannot match or affect any seller. The key is used
  only to compute its fingerprint and MUST then be discarded: never stored,
  logged or returned.
- **No disclosure.** The response MUST be `202 {"received": true}` whether or
  not the key was listed, so the route cannot be used to test keys. Only
  load, never the key, may refuse a well-formed report: `429 rate_limited`
  over the per-IP or per-net budget and `503 reports_busy` while too many
  reports are recording or the Gateway is shutting down; the reporter
  retries.
- **On a match**, within one order-book reload, for every seller: every offer
  with that fingerprint goes inactive with status `system:reported`, the
  fingerprint goes on the deny list (R008), a retained report-history record
  keyed by `(provider_id, key_fingerprint)` is written (independent of active
  deny-list membership), and an operator case is opened.
  - **Deduplication (no repeat-freeze loop).** A seller gets at most one
    case per key fingerprint, whatever `provider_id` the report names and
    even if an operator later removed the key from the R008 deny list. A
    replay therefore never re-freezes a cleared seller or opens duplicate
    cases, while a different seller who later lists the same key still gets
    a case when it is reported. A seller that deleted its offers before the
    report still counts as a holder.
  - A key an operator imported (R008) before any report pages an operator
    instead of freezing, since the operator chose not to freeze for it.
  - An `open` seller's account is also frozen (SPEC-005 Appendix H) and set
    to `new` (R007) while operator review runs (intentional because possession of
    the full plaintext key proves the credential escaped private custody and
    carries payout-drain risk).
  - A `partner` account is not frozen automatically: one reported key must
    not stop payouts for its other keys. The case pages an operator, who
    reviews it and may freeze the account by hand.
- **Frozen seller and notification.** No payout is queued or sent; earnings
  still accrue, so nothing is lost if the freeze is lifted. Withdraw returns
  `423 seller_frozen`. While frozen, `GET /v1/seller/earnings` and
  `GET /v1/seller/payouts` report `frozen: true` and the fixed
  `frozen_code: "seller_frozen"`; the operator's free-text `frozen_reason`
  stays operator-only and MUST NOT appear in seller responses. When
  an account email is on file and mail is configured, Malibu sends a freeze
  notice with instructions to request operator review.
- **Operator recovery and void.** Only an operator, after reviewing the case,
  may void the seller's unpaid earnings (SPEC-005 Appendix H). Paid earnings
  MUST NOT be voided. On a cleared or mistaken report, an operator lifts the
  freeze (`unfreeze`, optionally restoring the seller's pre-freeze `trust_level`)
  and may remove the fingerprint from the deny list (R008).

## 4. Implementation, tests, and journeys

Mappings live in `specs/CONFORMANCE.json`. Every requirement maps to code on
`main`.

## 5. Open gaps

- R004: a release before v0.4.11, during a blue/green overlap or after a
  rollback, pays an offer priced below `cost_multiplier` 0.50 at its 0.90
  buyback factor, and pays buyback offers 0.90 instead of 0.95.
  `seller_marketplace.max_discount_percent` stays at 50 until no such release
  can serve; if one must serve again after it was raised, first lower it to 50
  and pause offers with `cost_multiplier_bps < 5000`.
- R006: the prod TEE vault-key passthroughs land with the PR that enables
  the marketplace there.
- Every requirement stays `pending` until deployed evidence exists.
- R006 item 7: the `self_serve` switch (R007, default `false`) SHOULD remain
  off until R007-R009 are deployed in the environment, except under the
  operator-approved open-beta override in `SPEC-056-R006` item 7 while
  R007-R009 are being implemented.
- Authority & schemas: `specs/AUTHORITY.json` (`id: "seller-marketplace"`,
  `owner_spec: "SPEC-056"`, consumers `SPEC-005`, `SPEC-006`, `SPEC-052`) is the
  domain authority entry, and `specs/CONFORMANCE.json` maps `SPEC-056-R007`
  through `SPEC-056-R009` (covering `SPEC-005` Appendix H.1). The HTTP request
  and response bodies for `POST /v1/seller/reports/stolen-key` and
  `/internal/seller-ledger/*` require no JSON schema file in `schemas/`
  (which stores only governance, journey, and compatibility-manifest schemas,
  matching `SPEC-005` Appendix H and Appendix I). Each implementation PR
  updates `specs/CONFORMANCE.json`, `golden/specs/seller-ledger.spec.json` (and
  `golden/specs/inference-loop.spec.json` if modeled code changes), and
  `golden/drift-lock.json` alongside code changes (`Augustas11/macprovider#2804`).
- R007: the default holds, ceilings and payout caps are launch values, to be
  tuned from real traffic.
- R007: when the tracks table ships, which existing seller accounts become
  `partner` comes from an operator-supplied list; every other account becomes
  `open`. Nothing promotes an existing account to `partner` automatically.
- R008: which allowlisted providers return an organization, project or account
  ID on an ordinary completion response is not yet checked provider by
  provider. The provider-account part of R008 waits on that audit; until then
  every credential group is a key fingerprint.
- Payouts: whether seller payout wallets need screening against sanctions lists,
  or identity checks above some payout amount, is a legal decision not yet
  made. If needed, it applies at payout, not at sign-in.

## 6. Evidence

All commits below are merged on `main` in this repository (`MalibuAI/malibu-core`), modifying `deploy/tee/docker-compose.prod.yaml`; reconciliation date `2026-12-16` UTC is validated by `scripts/check_spec_governance.py`:

- `commit:15105e4953649cb1e5ac8141cd7888d8ac5fe644` (`deploy/tee/docker-compose.prod.yaml`, PR #271): enables `seller_marketplace.enabled: true` and `self_serve: true` in production under the SPEC-056 v0.4.1 open-beta override.
- `commit:dd24ba8b783557a47584e108a05c9b122e03d66c` (`deploy/tee/docker-compose.prod.yaml`, PR #283): wires the R006/R007 ledger-track sync, open-track ceilings, and fail-closed `self_serve` startup gate in production compose.
- `commit:98e9e73a5fa98290265e6be15d752fbeedc928ce` (`deploy/tee/docker-compose.prod.yaml`, PR #299, captured 2026-12-16): pins production TEE Gateway image `e7f3882f` (SPEC-056 v0.4.12).
- Live check (2026-12-16 UTC): `GET https://api.malibu.tech/v1/seller/providers` confirms `self_serve: true` and `seller_terms_version: "2026-12-16-v1"` alongside Coordinator `v1.8.351`.

## 7. Current contract notes

- Seller ledger route shapes, error codes and caps are owned by SPEC-005
  Appendix H and `golden/specs/seller-ledger.spec.json`.
- Payout amounts use integer micro-USD credits (`1000000` = `$1.00`).

## 8. Changelog and history

- 0.4.20 (2026-12-23): The wallet of a deleted seller account (SPEC-006 §5.16)
  gets `403 seller_account_deleted` instead of a new seller key.
- 0.4.19 (2026-12-16): Spec-first design for Google OAuth seller sign-in rail
  (R003). Extends `authenticateSeller` to accept Console sessions backed by a
  verified Google OAuth identity (`LookupAccountIdentityByProvider(..., "google")`)
  alongside GitHub and wallet-only SIWE (`ml_seller_`), enables `action=seller_bind`
  and optional `#seller_bind=<ticket>` on `/auth/google/{start,callback}`
  (`googleOAuthFlow().allowSeller = true`), and allows verified Google Console
  sellers to list offers, bind a Base payout wallet with fresh Google re-auth +
  SIWE signature, convert matured earnings to API credits, and withdraw USDC.
  Demo, buyer wallet-session, prepaid-only, and budgeted sub-keys remain
  rejected. Pending implementation.
- 0.4.18 (2026-12-16): Added operator-only `GET /admin/seller/analytics`
  (R006 item 7a) with `adminAnalyticsMaxInFlight=2` (`503 seller_analytics_busy`),
  `adminAnalyticsMaxOffers=10000`, `adminAnalyticsMaxSellers=500`, fixed
  `8`-worker ledger pool, `20s` single deadline, and retryable
  `seller_analytics_failed`/`seller_analytics_busy` error codes, without
  exposing keys, fingerprints, or `last4`.
- 0.4.17 (2026-12-16): Spec-first design for Seller Payout Conversion to
  Malibu API Credits (`POST /v1/seller/payouts/convert-credits`, SPEC-005
  Appendix H.2, R003). Converts matured, unvoided available seller earnings
  (`>= $0.01`) into non-withdrawable, non-expiring buyer inference credits
  (`promo_credit_balances`) on the same buyer-capable Console account using a
  required `idempotency_key`. Wallet-only `ml_seller_` bearers (synthetic
  `seller_wallet_*` accounts with no buyer API key) are refused with `403
  seller_credit_convert_requires_console_account` at both Gateway and
  Coordinator so credits can never be stranded. Enforces `423 seller_frozen`,
  per-minute Gateway rate limiting, no `crypto_headroom` increase, and
  anti-self-dealing isolation (promo-funded spend never routes to seller
  offers or accrues seller payouts). Exposes `converted_usdc` on `GET
  /v1/seller/earnings` and `GET /v1/seller/payouts`. Pending implementation.
- 0.4.16 (2026-12-16): Seller discount range updated to 30-95%
  (`MinDiscountPercent` 30, `MaxDiscountPercent` 95, `DefaultDiscountPercent`
  50, `MinCostMultiplierBps` 500, `MaxCostMultiplierBps` 7000,
  `MarketplaceFeeBps` 3000; R003, R004). Retired `buyback` mode on create and
  PATCH (`400 invalid_pricing`). Pre-existing offers with `buyback` mode or
  `cost_multiplier_bps > 7000` (discount < 30%) are automatically paused on
  store open, excluded from `ListActiveOffers` and `OrderBook`, and require
  repricing into 30-95% before reactivation. `seller_marketplace.max_discount_percent`
  now accepts 0 (50) or `[30, 95]`. On `main`, not deployed.
- 0.4.15 (2026-12-16): Market intelligence (R003, R004):
  - `GET /v1/seller/providers` adds `market_summary`, a non-supply-disclosing
    per-model map `{model_id, best_discount_percent, competition_band}`
    (`"low"` for 1-2 eligible distinct sellers with `best_discount_percent`
    bucketed to the nearest 5% increment; `"active"` for 3+ distinct sellers
    with exact integer `best_discount_percent`; models with 0 eligible offers
    omitted). No seller identities or exact supply counts are exposed.
  - `POST /v1/seller/offers`, `POST /v1/seller/offers/bulk`, and `PATCH
    /v1/seller/offers/{id}` accept `match_best: true` (mutually exclusive with
    `discount_percent`, `model_discounts`, `pricing_mode`, and
    `cost_multiplier`; returns `400 invalid_pricing` if mixed). `match_best`
    resolves each model at write time using the same privacy-floored
    `market_summary` discount clamped to
    `[min_discount_percent, max_discount_percent]` (fallback
    `default_discount_percent`), storing a standard `cost_multiplier` offer.
  - `GET /v1/seller/earnings` adds `demand_by_model` (per-model daily UTC
    in-memory counters scoped strictly to the authenticated seller:
    `requests_won`, `skipped_price`, `skipped_backoff`, `skipped_cap`,
    `skipped_concurrency`, and `win_rate_pct`). On `main`, not deployed.
- 0.4.14 (2026-12-16): Added 17 live-routable Tier 2 OpenAI-compatible
  routers and compute hosts (`baseten`, `ollama_cloud`, `morpheus`,
  `cheaperinference`, `jatevo`, `aiflow`, `dolphin`, `blazeapi`, `inferhub`,
  `neuralwatt`, `oneapi`, `orbio`, `pareto_inference`, `dot`,
  `zerog_compute`, `nararouter`, `softforge`), all with `verified: false`
  (R002). Total allowlist is now 40 entries (39 live-routable + direct
  `anthropic` hidden). On `main`, not deployed.
- 0.4.13 (2026-12-16): Added 12 live-routable Tier 1 OpenAI-compatible
  providers (`zai_coding`, `groq`, `mistral`, `alibaba_dashscope_cn`,
  `meta_llama`, `akashml`, `concentrate`, `bankr`, `uncensored_ai`, `mordiem`,
  `engy`, `capminal`) to `CuratedProviders()` and exposed the `verified`
  boolean on `GET /v1/seller/providers` (R002). Direct `anthropic` remains
  `live_routing_supported: false` and hidden from the public list. On `main`,
  not deployed.
- 0.4.12 (2026-12-16): Console session keys (label `Malibu Console` or
  `session: true`) expire after 24 h and at the 20-key cap evict the oldest
  session keys; expired keys free their slot. `DELETE
  /v1/seller/auth/keys/current` revokes the bearer key (R003). On `main`,
  not deployed.
- 0.4.11 (2026-12-16): Discount pricing and resale acknowledgements (R003,
  R004). Offers price by whole-number `discount_percent` 5-80 (pre-filled 50),
  per model on bulk create (`model_discounts`); `cost_multiplier` widens to
  `[0.20, 0.95]` and the buyback factor rises from 0.90 to 0.95, so Malibu's
  fee is at least 5%. New prices deeper than 50% need
  `seller_marketplace.max_discount_percent` (default 50), raised only once no
  older release can serve. The Console that sends the new fields must be
  live before this Gateway. Creating an offer requires `ack_provider_terms` and
  `ack_persists_state` (`400 seller_terms_ack_required`), stored per offer
  with the server time and `terms_version`. `GET /v1/seller/providers` adds
  `min_discount_percent`, `max_discount_percent`, `default_discount_percent`,
  `marketplace_fee_bps` and `seller_terms_version`.
- 0.4.10 (2026-12-16): The probe answers `provider_quota_exhausted` for a
  `402` or a `429` naming `insufficient_quota`, instead of `rate_limited` or
  `provider_probe_failed` (R002). Passive health records an out-of-quota
  `429` as `402` with the 10 min to 1 h backoff (R004). On `main`, not
  deployed.
- 0.4.9 (2026-12-16): The Gateway R009 report route is on `main`, not
  deployed. It answers `202` before doing the work, rate-limited per IP and
  per wider net. A report of a key any seller holds or once held stops every
  offer with it, deny-lists it, keeps the history row and opens one case per
  holder without one for that key, with its own random `case_id`. A case
  freezes through the Coordinator (a partner is refused there and paged),
  retries each minute and pages if the freeze still fails an hour after the
  report; a key imported first pages. Paged cases are `needs_review` in
  `GET /admin/seller/reports`. Dedup is per seller and key (R009).
- 0.4.8 (2026-12-16): The Gateway R008 deny list is on `main`, not
  deployed. Discover, create and reactivation refuse a listed key with
  `403 credential_reported`; the create insert checks the list in the same
  statement. Listed keys' offers go `system:reported`. Operator routes under
  `/admin/seller/` import leaked keys (fingerprinted, then dropped), list
  and remove entries with a reason.
- 0.4.7 (2026-12-15): `GET /v1/seller/providers` lists only providers with
  live routing and at least one live catalog model, so direct Anthropic is
  left out; every model has a non-empty `display_name` (the catalog name
  for routed catalog models); Fireworks gets the `fw_` key prefix hint
  (R002, R003).
- 0.4.6 (2026-12-15): The Gateway order book part of R007 is on `main`,
  not deployed: ledger track sync on each reload (fail closed), the partner
  track gates self-serve (`partner_accounts` deprecated), level tie-breaks,
  per-group open-track ceilings, the R006 item 7 startup gate and the offer
  `track`, `trust_level` and `effective_cap_usd`. Runbook:
  `docs/runbooks/seller-self-serve-rollout.md`.
- 0.4.5 (2026-12-15): The Gateway ledger client reads accounts and config
  (R007), passes `423 seller_frozen` through with fixed text, and earnings
  and payouts show `frozen` with a fixed `frozen_code`, never the free-text
  reason (R009). Earnings show the hold window and next maturity.
- 0.4.4 (2026-12-15): The Coordinator moving-up job of R007 is on `main`
  (SPEC-005 Appendix H.1 v0.6.45). The Gateway parts of R007 are pending.
- 0.4.3 (2026-12-15): The Coordinator freeze, unfreeze and void of R009
  are on `main` (SPEC-005 Appendix H.1 v0.6.44). The report route and the
  Gateway automatic freeze are pending.
- 0.4.2 (2026-12-15): The Coordinator ledger part of R007 is on `main`
  (SPEC-005 Appendix H.1 v0.6.43): tracks, levels, holds and payout caps.
  Freeze, void, the moving-up job and the Gateway parts are pending.
- 0.4.1 (2026-12-15): Allow operator-approved open-beta override in
  `deploy/tee/docker-compose.prod.yaml` (`self_serve: true` while keeping
  `MALIBU_SELLER_PARTNER_ACCOUNTS` required) so early testers can exercise
  Earn while payout blast radius is capped by an operator-managed treasury
  balance pending R007-R009 rollout.

- 0.4.0 (2026-12-15): Wallet-first Console sellers: the Earn view signs a
  seller in with a SIWE wallet signature and needs no GitHub sign-in (R003).
  New R007 (`partner` and `open` seller tracks; partners keep no hold;
  open sellers get trust levels, short payout holds (default 72 h / 24 h /
  0 h), daily ceilings and payout caps; `self_serve` gating extended to
  Coordinator tracks), R008 (provider-account binding, credential groups,
  leaked-key deny list; the deny list ships first, account binding after a
  provider audit) and R009 (stolen-key reports; open sellers are frozen,
  partners are paged to an operator; operator void of unpaid earnings). R004 applies the ceiling and breaks cost ties by
  track, then trust level. R006 item 7: the marketplace may run for partners;
  `self_serve` stays off until R007, the R008 deny list and R009 are
  deployed. Console Earn may keep the `ml_seller_` key in `sessionStorage`
  (R003). Ledger parts are in
  SPEC-005 Appendix H v0.6.42.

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
