# SPEC-052 - Prepaid Wallet Balance

**Version:** 0.15.1
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2644

```json
{
  "spec_id": "SPEC-052",
  "title": "Prepaid Wallet Balance",
  "version": "0.15.1",
  "path": "specs/SPEC-052-prepaid-wallet-balance.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["prepaid-wallet-balance"],
  "supersedes": [],
  "depends_on": ["SPEC-005", "SPEC-006", "SPEC-022", "SPEC-050"],
  "implementation_status": "pending-reconciliation",
  "production_status": "not-deployed",
  "last_reconciled_commit": null,
  "last_reconciled_at": null,
  "evidence": [],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/2644",
    "rationale": "SPEC-052 v0.1.0 lets a buyer pay as they go from a crypto wallet. Every requirement stays pending until a wallet tops up and a paid request is served through the live gateway."
  }
}
```

## 1. Purpose and scope

A buyer adds USDC from a wallet to a balance and pays per request from it, with
or without a Malibu sign-in. Free daily tokens stay free and are used first.

Out of scope: refunds to a wallet, SPEC-040 wallet sessions and demo traffic.
Opt-in Stripe card top-ups and off-session auto-recharge (`stripe_card`) are
specified in **SPEC-052-R008**. Direct ERC-20 Base USDC deposits, watch-only
BIP-44 Tron TRC-20 USDT deposits (`tron_trc20`), isolated promotional credits,
affiliate revshare, and Console payout account wallet binding / read-only
summary are specified in **SPEC-053**.

## 2. Dependencies and authority

SPEC-052 owns `prepaid-wallet-balance`: the payment, the balance, the hold and
the charge.

- **SPEC-005** owns credits (1 credit = $0.000001 = 1 USDC base unit), prices,
  and what a provider earns. D1b permits this charge.
- **SPEC-022** owns which ledger rows are payable and when a request is final.
- **SPEC-006** owns the gateway, its daily quota and its error envelope.
- **SPEC-050** owns the chat-hop admission headers this spec reuses.

## 3. Requirements

### SPEC-052-R001 - Payment terms

`POST /v1/balance/topup?amount=<USDC>` follows x402 version 2, scheme `exact`:
USDC on Base (`eip155:8453`) by EIP-3009, 1 to 1,000 USDC, 5 by default. Without
a payment it answers 402 with the terms in the body and in `PAYMENT-REQUIRED`.
A payment in `PAYMENT-SIGNATURE` MUST match those terms, name the configured
receiver, and expire within 10 minutes. Without a configured receiver no payment
is taken (503 `payments_closed`); balances stay readable and spendable.

### SPEC-052-R002 - Credit from the chain, once

The facilitator checks and submits the buyer's signed transfer. Its answer MUST
NOT credit or end a payment. The coordinator MUST record the authorization and
the current block before it sends the facilitator anything. It needs two or more
Base endpoints on different hosts, and credits only when every one shows, in the
same successful transaction after that block and 2 blocks deep, the USDC `AuthorizationUsed` event for this payer and nonce,
directly followed by the `Transfer` of exactly this amount to the receiver the
buyer signed for. One authorization credits one account, once; another account
sending it gets 409. A payment still pending when the buyer disconnects or the
coordinator restarts MUST be credited later without the buyer. It is closed only
when every endpoint shows it can no longer arrive; while they disagree it stays
pending. An account may have 10 payments pending, and top-ups share the account's
request rate limit.

### SPEC-052-R003 - Free first, then the balance

A request uses the daily quota and any SPEC-050 allowance first. Once neither
can take it and the account's overage setting is on, the coordinator MUST hold
the request's maximum cost in the balance before any provider is dispatched. A
pool model is priced at its signed entry. A request the balance cannot cover is
refused with 402 `insufficient_quota` / `insufficient_balance`. A request has one
payer: its retries stay on the balance and MUST fit it too. A request paid from
the balance does not draw on the daily quota.

### SPEC-052-R004 - Charge what providers earn on

Once no ledger row of the request waits for a receipt or is under a
compute-integrity hold, the balance MUST be charged the gross credits of its
payable rows, all attempts together, and the rest of the hold released. Work that
is not payable costs the buyer nothing. A charge is never undone: a request id
used again adds the charge of its new rows. A hold is charged with what is
payable after 24 hours at the latest. The balance never changes a provider's
credit.

### SPEC-052-R005 - Account surface

`GET /v1/balance` returns paid, spent, held and available balance, along with
`deposit_rails` (listing enabled rails among `base_usdc` and `tron_trc20`),
optional `base_hd` watch-only BIP-44 Base USDC address metadata
(`SPEC-053-R007`), and when the Tron TRC-20 USDT rail is enabled, the
`tron_trc20` rail descriptor (`enabled`, `chain`, `asset`, `usdt_contract`,
`min_confirmations`, `min_deposit_usdt`, `min_deposit_units`, and
`pending_deposit` while a transfer is confirming) as specified in
**SPEC-053-R006**.
`POST /v1/balance/account` issues an API key without a sign-in. It counts toward
the SPEC-006 signup limit and closes with signup. Its body is optional, but one
that is over 4 KiB, times out or is cut short is refused (SPEC-006 §17.1) and
creates no account. Such an account has no free quota, and its key is the only way to
its balance. The key is issued before any payment and never in exchange for a
wallet signature, so nobody can reach a balance by having a buyer sign something.
The coordinator's internal routes MUST accept only the gateway's service
credential.

### SPEC-052-R006 - Per-key spending budgets

An account MAY give each API key a budget in credits. A prepaid request is
counted toward the key that first admitted it. Its cost is what it holds or
has been charged on the balance: the fleet hold's charges plus, while open, its
USDC and promo bounds, and each routed prepaid hold's charge or, until charged,
its bound. A charge counts once whichever credits pay it; the free daily quota
and SPEC-050 allowance never count. A key's spend is the cost of its requests,
kept as a running total that changes with every hold and charge. After writing
a new hold, or adding a retry's bound to one, and in the same transaction that
checks the balance, the coordinator MUST refuse the request with 402
`insufficient_quota` / `key_budget_exceeded` and write nothing if the key's
spend is then past its budget, or was already at it and the request does not
lower it (a retry replacing a larger unbilled hold can). A retry under a key other
than the one that started the request is refused while either key has a
budget; a key that takes over a request started without a key counts its open
holds but not its settled charges. A reset counts spend from then on: charges
settled before it do not count again, while holds still open at the reset and
anything added later do. Removing a budget removes the
limit and keeps the spend. A key without a budget is not limited. A budget
belongs to one key id: until the coordinator can carry a budget, spend and
requests to a rotated key's replacement, the gateway MUST NOT rotate a key that
has a budget.

The gateway reaches budgets through the coordinator's internal routes
`GET /internal/prepaid/key-budgets`, `PUT /internal/prepaid/key-budgets/{key_id}`
(`{"budget_credits": integer or null, "reset_spent": bool}`, or
`{"reset_spent": true}` to reset and keep the budget). It MUST pass the calling key with each prepaid
admission in the `X-MacProvider-Internal-Allowance-Key-ID` header and with each
routed admission as `key_id`, MUST change or list budgets only for keys of the
calling account. The gateway MUST deploy after the coordinator and the coordinator
MUST NOT roll back past this requirement while the gateway sends `key_id`,
because routed admission decodes its body strictly; an older coordinator
ignores the header, so budgets are not enforced on it.

Buyers reach budgets with their API key. `GET /v1/keys` lists the calling
account's keys, each with `key_id`, `key_prefix`, `status`, `current` (the key
that sent the request), `budget_credits` (integer or null) and `spent_credits`;
`budgets_available` is false, and the budget fields are absent, when the
coordinator cannot answer; when it can, `current_key_locked` says whether the
calling key may not change budgets or revoke other keys (see below). Budget
and spend are integer credits of 1e-6 USDC,
the unit of `bound_credits` (not the promo credits of `GET /v1/balance`); a
budget is at most 10^15 credits. `PATCH /v1/keys/{key_id}` takes the internal PUT
body, accepts nothing else, and answers `{key_id, budget_credits,
spent_credits}`. It answers 404 `api_key_not_found` for a key that is not an
active key of the calling account, before calling the coordinator; 400
`invalid_request_body` or `invalid_budget` for a bad body; 403
`key_budget_locked` when the calling key has a budget; and 503
`key_budgets_unavailable` when the coordinator cannot answer. A budgeted key
cannot lift its own limit, change another key's, or revoke another key
(`POST /auth/api-keys/{key_id}/revoke` answers the same 403; a key may always
revoke itself); an account with a sign-in gets a key without a budget by
signing in. The one exception is the sole active key of a key-only account
(a prepaid or instant-signup account, read from its id), which has no other
way in: it manages its own budget, so its balance is never stranded, and its
budget is a brake on whoever holds that key rather than a limit on them. Revoking another key answers 503
`key_budgets_unavailable` when the coordinator cannot say whether the caller is
locked. The gateway serializes, per account, each budget change, rotation and
revocation of another key from its check to its write. That serialization is
in-process and relies on SPEC-006's single gateway instance: a multi-replica
gateway MUST replace it with a shared per-account lock, or have the
coordinator check and write in one transaction, before it scales out.
`POST /auth/api-keys` refuses to rotate a key with a budget, non-empty
`allowed_models`, non-`standard` `default_trust_tier`, or `spend_alert_webhook_url` with 409
`key_budget_rotation_blocked`, and with 503 `key_budgets_unavailable` when the
coordinator cannot say whether it has one; a coordinator without the
key-budget route (404) holds no policy, so rotation goes ahead.

#### Key Safety Controls (`allowed_models`, Rolling Budget Windows, & Spend-Alert Webhooks)

`GET /v1/keys` and `PATCH /v1/keys/{key_id}` (and the internal coordinator
`key-budgets` routes) extend each key's policy additively:

- **`allowed_models`**: optional bounded array (at most 50 entries, each <= 256
  chars) of canonical model IDs normalized through `NormalizeModelKey` and
  `PublicModelIDFor` (empty `[]` or `null` allows all models). Requests outside
  a non-empty allowlist MUST fail closed with HTTP `403` `permission_error` /
  `model_not_allowed_for_key` before inference dispatch or hold admission (on
  gateway chat, messages, responses, EHBP, relay-blind, image, and video routes
  via `api_key_allowed_models`, and defense-in-depth inside coordinator prepaid
  hold admission). The gateway keeps a mirror of each key's allowlist; a key
  whose mirror row is missing or unreadable is re-read from the coordinator on
  its first inference request, and the request fails closed with `503
  key_budgets_unavailable` when the coordinator cannot answer. `PATCH`
  invalidates the mirror before the coordinator update and rewrites it after,
  so a failure at any point leaves the key re-read rather than stale. A
  re-read stores only the caller's own key, only while its row is still
  absent, so it never overwrites a newer value. A coordinator without the
  key-budget route is treated as holding no policy for that request and is
  not stored. A newly created key (account creation, sign-in,
  instant signup, rotation) is stored with an empty synced row in the same
  write, since a new key id holds no coordinator policy. The
  coordinator check backs this up on prepaid-funded admissions only; an
  unreadable stored allowlist matches no model. Deploy order: coordinator
  first, then gateway; a gateway colour older than this change must not take
  traffic once any key has an allowlist or webhook.
- **`default_trust_tier`**: optional per-key default trust tier (`standard` |
  `zdr` | `relay-blind` | `tee`; `null` or `""` resets to `standard`, default
  `standard`). Invalid values fail closed with HTTP `400`
  `invalid_request_error` / `invalid_default_trust_tier`. Stored in coordinator
  `prepaid_key_budgets.default_trust_tier` and mirrored alongside
  `allowed_models` in gateway `api_key_allowed_models.default_trust_tier` with
  identical invalidation, unsynced re-read, absent-route (404 / unconfigured
  coordinator treated as no policy without persisting), coordinator-first
  deploy-order, and fail-closed `503 key_budgets_unavailable` guarantees. When `X-Malibu-Trust` is absent on an
  authenticated API-key request, the key's `default_trust_tier` applies; an
  explicit `X-Malibu-Trust` header overrides per request (including `standard` —
  `default_trust_tier` is a default for headerless requests, not a mandatory
  floor; rotation is blocked with `409 key_budget_rotation_blocked` so a
  rotation never silently drops a non-standard default; SPEC-006 §5.4.7).
- **`budget_interval`**: `none` (default, lifetime cap) | `daily` | `weekly`
  (Monday 00:00:00 UTC) | `monthly` (1st of month 00:00:00 UTC), accompanied by
  `budget_period_start` (RFC3339 UTC string or `null` when `none`). Period
  rollover resets `spent_credits` atomically inside the billing transaction
  whenever a new UTC period begins, rebasing open holds into a fresh epoch
  without cron races. Rollover only moves forward in time. Changing
  `budget_interval` starts a fresh epoch from the key's open holds.
- **`spend_alert_webhook_url` & `spend_alert_thresholds_pct`**: optional HTTPS
  webhook URL (port 443, public host, no credentials, no fragment; validated
  via `webhook.ValidateURL`) and up to 10 unique integer thresholds in `[1,
  100]` (defaulting to `[80, 100]` when a URL is first configured without
  explicit thresholds). Setting, changing, or rotating (`rotate_spend_alert_secret:
  true`) generates an HMAC-SHA256 signing secret (`whsec_...`) returned once as
  `spend_alert_signing_secret` in the `PATCH` response and never returned on
  `GET /v1/keys` (`spend_alert_secret_set: true`).
  - Deliveries emit `key.budget_threshold` JSON events signed with both
    `Malibu-Signature` and `X-Malibu-Signature` (`t=<unix>,v1=<hex>`) plus
    `X-Malibu-Timestamp`, delivered asynchronously on a bounded worker pool
    with short timeout (5s) and bounded retries (never blocking inference or
    billing transactions).
  - Dial-time SSRF enforcement via `net.Dialer.Control` blocks loopback, RFC
    1918 private ranges, CGNAT `100.64.0.0/10`, link-local/metadata
    `169.254.0.0/16`, IPv6 loopback/ULA/link-local, and IPv4-mapped IPv6
    addresses, rejects redirects, and never logs webhook secrets or raw API
    keys.
  - Thresholds are evaluated on admitted spend (open holds included). An
    admission refused at the budget still queues the 100% threshold (with
    the key's real spend), so the 100% event fires; lower thresholds fire
    only on real crossings. At most 50 undelivered alerts are queued per
    account and each delivery sweep takes at most 2 per account; delivered
    and failed alerts are deleted after 90 days.
  - Firing is deduplicated once per `(account_id, key_id, budget_period_start,
    threshold_pct)` (or current epoch when `budget_interval == "none"`).
- **`current_key_locked` enforcement**: any key with `budget_credits`,
  non-empty `allowed_models`, or `spend_alert_webhook_url` is locked (except
  the sole active key of a key-only prepaid or instant-signup account). A
  locked key MUST be rejected with `403 key_budget_locked` when attempting to
  modify any safety control field via `PATCH /v1/keys/{key_id}` or revoke
  another key, sees `spend_alert_webhook_url` masked to `"https://…"` on
  `GET /v1/keys`, and MAY still revoke itself.

### SPEC-052-R007 - Low-balance alerts

An account MAY set one low-balance alert: a threshold in credits (1e-6 USDC,
at most 10^15) and an HTTPS webhook. `GET /v1/balance/alerts` returns it
(`threshold_credits`, `threshold_usdc`, `enabled`, `webhook_url`, `secret_set`,
`last_result`, `last_sent_at`, `last_attempt_at`). `PUT /v1/balance/alerts`
replaces it with `{"threshold_credits": integer, "webhook_url": string or null,
"enabled": bool, "rotate_secret": bool (optional)}`; enabling needs a webhook
and a positive threshold. The signing secret belongs to the webhook URL: the
coordinator makes a new one when a URL is first saved, when the URL changes,
or on `rotate_secret`, returns it once as `signing_secret` in that answer only,
and clears it with the URL. `POST /v1/balance/alerts/test` sends one
`balance.test` event to the saved webhook, at most once a minute (429
`alert_test_rate_limited`), and answers only `{delivered, status, result}`,
never the receiver's body or headers.

A key with a budget that SPEC-052-R006 locks may read the alert, with
`webhook_url` replaced by `"https://…"` (not a valid webhook URL) and
`webhook_url_masked: true`, but not change or test it (403
`key_budget_locked`); when the gateway cannot tell whether the key is locked
it answers 503 `balance_alerts_unavailable`. The gateway relays only the fields above from the
coordinator, and its refusals only as `invalid_request_body`,
`invalid_threshold`, `invalid_webhook_url` (400), `webhook_not_configured`
(409), `alert_test_rate_limited` (429) and otherwise 503
`balance_alerts_unavailable`; it adds its own `request_too_large` (413, bodies
over 4 KiB), `method_not_allowed`, `key_budget_locked` and authentication
refusals. The coordinator MUST be deployed before the gateway routes.

The coordinator sweeps enabled alerts each minute, least recently checked
first, up to 200 a minute with enough concurrent deliveries that a batch
whose receivers all stall for the full 5 seconds still finishes within the
minute, so every alert is checked about every ceil(N/200) minutes. An alert is armed while the available balance (USDC and
promo) is at or above its threshold. A sweep that finds an armed alert below
its threshold claims an attempt in one conditional write, which counts the
attempt before it is made, and sends one `balance.low` event. A delivered
alert is not sent again until the balance is back at or above the threshold,
and never within an hour of the last one. A failed or interrupted delivery is
retried with backoff (1, 4, 16, 60 minutes) under the same event `id`, at most
5 attempts per crossing. A save re-arms the alert, and an attempt or outcome
from before a save does not apply to it, except that a delivery made before
the save still starts the hour of cooldown. Delivery is at least once: receivers
SHOULD deduplicate on `id`.

Each event is a JSON POST with `Malibu-Event`, `Malibu-Delivery` (the event
`id`) and `Malibu-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of
"<t>.<body>">`, keyed with the whole signing secret string (including
`whsec_`) as UTF-8 bytes. `t` is the attempt time; receivers SHOULD reject a
`t` more than 5 minutes from their clock. A rotation takes effect at once, so
a retry after a rotation is signed with the new secret. The body carries `id`,
`type`, `created_at` (when the crossing was first claimed, the same on every
retry), `account_id`, `available_credits`, `available_usdc` (read at each
attempt), `threshold_credits` and `threshold_usdc`. Fields MAY be added;
receivers MUST ignore fields they do not know. `last_result` and the test
`result` are one of `http_<status>`, `timeout`, `tls_error`,
`connection_error` (including any address the coordinator refuses to reach,
reported the same way so the answer reveals nothing about internal names) or
`invalid_url`.

A webhook URL MUST be `https://` on port 443 with a public host name or public
IP, no credentials and no fragment, and is checked when saved. The coordinator
MUST refuse to connect to any address that is not public unicast (loopback,
private, link-local and metadata, shared, reserved, documentation, multicast,
and IPv6 prefixes that embed or tunnel to IPv4), checked at connect time for
every address dialed, so a host that resolves or rebinds to a private address
is not reached. It MUST NOT use a proxy or follow redirects, MUST bound each
delivery to 5 seconds, and MUST NOT return the receiver's answer. Signing
secrets are stored in the billing database, which is handled as secret.

### SPEC-052-R008 - Opt-in Stripe card top-up and auto-recharge (`stripe_card`)

When `prepaid.stripe` is configured on the coordinator (disabled cleanly by
default when `secret_key` is omitted), `GET /v1/balance` includes `"stripe_card"`
in `deposit_rails` and a `stripe_card` descriptor (`enabled`, `currency`,
`min_topup_usd`, `max_topup_usd`, `preset_amounts_usd`, `auto_recharge_supported: true`).

- **One-time card top-up (`POST /v1/balance/stripe/checkout`):**
  - Requires a non-ephemeral API key that is not key-budget locked (`403
    key_budget_locked`). Fails closed with `503 stripe_unavailable` when
    disabled and `403 stripe_account_frozen` while a dispute is open or the
    account is frozen (SPEC-005 §2.1f), and `403 card_payments_disabled` for
    an account limited to crypto top-ups (SPEC-005 §2.1g).
  - Accepts `{"amount_usd": number, "save_payment_method": bool}` in whole
    cents within `[min_topup_credits, max_topup_credits]` (defaults `$9.00` to
    `$500.00`, aligned with the `$9` Starter Plan; `preset_amounts_usd`
    advertises Malibu Plans presets `$9/$19/$49/$149` filtered to configured
    bounds; 100% credit-net: `$1.00` = `1,000,000` credits).
  - Also accepts `{"plan":"unlimited","wallet":"alipay"|"wechat_pay","seats"?}`:
    one payment for one 30-day Unlimited period (SPEC-005 I.18). The coordinator
    sets the USD price; `amount_usd`, `save_payment_method` and `promo_code` with
    it are `400`. `alipay` opens a USD page with Alipay. `wechat_pay` allows
    WeChat Pay and Alipay and leaves the currency to Stripe, which offers WeChat
    Pay when it shows the price in CNY to a buyer in China; the charge stays USD.
    The answer adds `plan` and `seats`, and the redirect URLs are the balance page
    with `?plan=unlimited&checkout=success|cancel&payment=wallet`. Limits,
    reservations, disputes and freezes below apply as to a top-up.
  - Lazily binds one Stripe Customer per account in `prepaid_stripe_customers`
    and creates a Checkout Session (`mode=payment`, `currency=usd`, optional
    `setup_future_usage=off_session` when `save_payment_method=true`). When
    `success_url` / `cancel_url` are omitted from config, fallback redirect URLs
    target `/console/balance/?stripe=success|cancel` on the web console origin
    (allowlisted to `malibu.tech` / `*.malibu.tech` and dev loopback, mapping
    `api.<domain>` from `X-MacProvider-Prepaid-Resource-URL` to `<domain>`,
    defaulting to `https://malibu.tech`).
  - **Limits.** Before any Stripe call the coordinator checks two rolling
    per-account limits on card top-ups: `prepaid.stripe.topup_limit_24h_credits`
    (default `$500`) and `prepaid.stripe.topup_limit_30d_credits` (default
    `$2,000`); `0` turns a limit off. They count checkout and auto-recharge
    payments together, by the amount charged, and top-ups that were started and
    are not finished; a refund or dispute gives no room back. A top-up that reaches a limit
    exactly is allowed. A payment leaves a window once it is as old as the
    window. A refusal is `403 topup_limit_reached` (`invalid_request_error`), and
    its message names the limit, its window and the amount that still fits, or that
    nothing fits when less than the minimum top-up is left. When the top-up would
    fit without started ones that cannot be replaced, the message says that an
    earlier top-up is pending and when it stops counting at the latest. The gateway
    relays code and message, and `409 idempotency_key_reused`.
  - **Reservations.** The transaction that checks the limits also reserves the
    amount in `card_topup_reservations`. A reservation ends when the payment is
    credited (it then counts as paid, once), when Stripe reports the session
    expired, when Stripe refused to create the session or charge, or 50 minutes
    after it was made. While it is not known whether Stripe created one (a
    timeout, a cancelled request, a 5xx, an idempotency conflict), the
    reservation stays until that time. Sessions are created with `expires_at`
    35 minutes ahead.
    A checkout `Idempotency-Key` names one account, amount, card option, promo
    code, and for an Unlimited period its wallet and seats: the key with another of them, or of a paid top-up, is `409 idempotency_key_reused`.
    Repeating the request while its session has two minutes or more left uses the
    same reservation and the same Stripe key, and returns the session when Stripe
    reports it `open`. When that session has ended, or the first request left none,
    the reservation is released and the request starts a new one. When Stripe
    answers the repeat with a server error, two minutes or more after the first
    request, the coordinator reads the customer's checkout sessions with that
    `metadata[reservation_id]`: one that exists is treated as above, and without one
    the reservation is released and a new one started. The session is
    recorded on its reservation before its URL is returned; when that is not
    possible the coordinator expires the session, releases the reservation and
    answers `503`.
    Unfinished checkouts of an account may stand side by side while they fit.
    When a new checkout fits only without them, the coordinator expires them at
    Stripe, releases those that Stripe expired, and checks once more. A
    session that Stripe reports as expired already counts as such. When one cannot
    be expired, the refusal names the amount that fits beside it.
  - **Disputed cards.** A checkout is refused with `403 stripe_account_frozen`
    when the account has used a card (by Stripe card fingerprint) that has an
    open or lost dispute on any account. The disputed payment's card is the one
    recorded in `prepaid_stripe_payments.card_fingerprint`, or in
    `unlimited_subscription_invoices.card_fingerprint` for an Unlimited
    subscription payment; a payment without a recorded card is matched through its
    account's cards where that is unambiguous. When the card could not be read as
    the payment was credited, the coordinator repeats the lookup, beside its other work and with a time limit,
    at most 50 times, with waits that double from one minute to one
    hour (about 45 hours in all), and logs when it gives up. A payment
    that is credited to an account that used such a card is logged as
    `card_dispute_card_reused` (severity=WARN). An operator
    can release a card for one account (`POST
    /admin/accounts/card-review/card` with `account_id`, `card_fingerprint`,
    `dispute_ids`, `confirm`, `reason` and an `Idempotency-Key`). The release covers the
    disputes the card has at that time, which `dispute_ids` must name (`409
    hold_changed` otherwise), and is recorded in
    `card_funding_decisions` (SPEC-005 §7.9).
  - **Failed payments.** After 4 failed card payments within a rolling 24 hours
    the account's new top-up and Unlimited card checkouts (SPEC-005 I.11) answer
    `403 card_payments_paused` (`permission_error`) until 24 hours after the
    fourth. A wallet payment for an Unlimited period takes no card: the pause
    neither refuses it nor closes its page. The message names that time as `after YYYY-MM-DD HH:MM UTC` (rounded up
    to the minute; the Console reads it) and says that crypto top-ups still work. The pause ends by itself; a failure during it neither extends it nor
    counts toward the next.
    - *Counted:* a signed `charge.failed` for a card or Link payment that the
      buyer entered on a Checkout page, once per charge ID, in
      `card_payment_failures`. A top-up is known by `metadata[source] = checkout`,
      which Stripe copies from the PaymentIntent. A subscription charge has no
      such metadata: the coordinator reads the charge with its invoice through the
      pinned API version, and only `billing_reason = subscription_create` (the
      trial or the first payment of a plan) counts. The account is the one bound
      to the charge's Stripe customer; `metadata[account_id]` MUST NOT differ from it.
    - *Not counted:* auto-recharge, renewals, seat changes and their retries,
      other payment methods, a charge whose origin or account cannot be told
      (logged), and a card refused only because it had a trial before (SPEC-005
      I.11), since that card works for any other payment.
    - Only failures after the account's last successful payment of the same kind
      count (a credited top-up checkout, or the first granted invoice of an
      Unlimited subscription), so such a payment also ends a pause. A failure has
      Stripe's charge time and a payment the time it was credited, so failures
      between a payment and its credit are forgiven too, in the buyer's favour.
    - When the limit is reached, and on every later failure during the pause, the
      coordinator expires the account's open Checkout sessions at Stripe and
      releases what they reserved. A session Stripe reports `complete` stays paid
      and is credited. When Stripe cannot be reached the webhook answers `503`, so
      Stripe delivers the event again. When Stripe refuses for good (a 4xx other
      than 429, such as a key without the permission) to return the charge or to list
      the sessions, the webhook answers `200` and logs an error: a failed subscription
      payment is then not counted, or the open sessions end by themselves. A session
      that is still open after a failed expiry, whatever Stripe answered, is a `503`;
      this ends when the session does, 35 minutes after it was made. A session created while the pause begins is
      expired and its URL is not returned.
    - Balance, crypto top-ups, API use, auto-recharge, renewals, seat changes and
      the billing portal are not affected.
    - The Stripe endpoint must be subscribed to `charge.failed`, and the key must be
      able to read charges with their invoice and to list and expire Checkout sessions.
  - **Product marker.** The session, its PaymentIntent and every auto-recharge
    PaymentIntent carry `metadata[product] = balance_topup`.
- **Signed webhooks (`POST /v1/webhooks/stripe`):**
  - Public gateway route, per-IP rate limited, 64 KiB body cap, requiring
    `Stripe-Signature` and proxying exact raw bytes to coordinator
    `/internal/prepaid/stripe/webhook` without logging raw payloads or secrets.
  - Coordinator verifies `Stripe-Signature` (`t=<unix>,v1=<hex>...`, constant-time
    HMAC-SHA256, `±300s` replay tolerance), enforces `event.livemode` parity with
    the configured key (`sk_live_` vs `sk_test_`), and verifies `metadata[account_id]`
    matches `prepaid_stripe_customers.stripe_customer_id`.
  - Credits `checkout.session.completed` (`payment_status == "paid"`) and
    `payment_intent.succeeded` idempotently on both `prepaid_stripe_events.event_id`
    and `prepaid_payments.tx_hash = "stripe:<payment_intent_id>"` inside one
    `BEGIN IMMEDIATE` transaction.
  - MUST credit every payment that passes the checks above, whatever the top-up
    limits or a card's disputes say: they stop new charges only. A payment
    without the product marker is credited too, and logged as a warning.
  - **Chargeback & affiliate safety (v1):** Stripe deposits do not grant crypto
    referral bonuses and are excluded from withdrawable crypto affiliate
    commissions and Partner-tier qualification. Monotonic unspent-crypto
    headroom (`prepaid_crypto_headroom.remaining_credits`) increments on
    confirmed non-Stripe crypto deposits (`creditCryptoHeadroomTx`) and decrements
    once per settled non-promo USDC charge across fleet, routed, and media
    (`debitCryptoHeadroomTx`, bounded below `cryptoPaid - alreadyAttribs`), while
    admit-time `unspentCryptoHeadroomTx` additionally subtracts active non-promo
    holds. Consequently, prior Stripe-funded spend before a fresh crypto deposit
    never exhausts the later crypto headroom for either affiliate commissions or
    routed supplier payouts. `charge.refunded` and
    `charge.dispute.created` deduct at most `RawUSDCAvailable()` from
    `paid_credits` so `BalanceConservation` (`spent + held <= paid_credits`) is
    never violated; any shortfall is recorded in `clawback_owed_credits` (offset
    first on future Stripe top-ups). While `dispute_frozen = 1` or
    `clawback_owed_credits > 0`, `Available()` is `0` (blocking all new fleet,
    routed, and media prepaid admissions), checkouts are refused, and
    auto-recharge is disabled until resolved (`charge.dispute.closed` `won`
    restores clawed-back credits and unfreezes when no open disputes remain).
    `radar.early_fraud_warning.created` freezes the account (SPEC-005 §2.1f)
    until an operator releases it; a won dispute does not release that freeze.
- **Auto-recharge (`GET` / `PATCH /v1/balance/auto-recharge`):**
  - `PATCH` updates `enabled`, `trigger_usd` (`>= $1.00`), `recharge_usd`
    (within top-up bounds), and `monthly_cap_usd` (`>= recharge_usd`, capped at
    `auto_recharge_max_monthly_cap_usd`, default `$10,000.00`). Key-budget-locked
    keys may `GET` but receive `403 key_budget_locked` on `PATCH`. Enabling
    (or editing while enabled) requires a saved payment method,
    `!dispute_frozen`, no account freeze and no card block.
  - Coordinator sweeps due accounts with an atomic per-account single-flight
    lease (`inflight_attempt_id`, `inflight_until_utc`) and deterministic Stripe
    `Idempotency-Key: autorecharge:<attempt_id>`, enforces the UTC-month cap,
    applies cooldown (`15m` after success; `15m -> 1h -> 6h` on failures), and
    trips a circuit breaker (`circuit_open = 1, enabled = 0`) after 3 consecutive
    failures or immediately on hard card declines so a declined card never loops.
  - **Unknown outcome.** An attempt without a known outcome is repeated under its
    key, with the amount and card it was started with, only within 23 hours of its
    first request to Stripe; that time is recorded before the request is sent. It is
    never repeated after that, once the account has another card or none, or once the
    buyer switched auto-recharge off, even if it is on again. Instead, when a
    recharge is due and five minutes passed since the last request, the coordinator
    reads the customer's PaymentIntents with that `metadata[attempt_id]`:
    - A paid one is credited and ends the attempt. One that is refunded or disputed
      is not credited here; its webhooks record the payment and what followed.
    - An unpaid one is cancelled. When Stripe confirms that, the attempt ends; when it
      was paid meanwhile, it is credited.
    - When there is none, the attempt ends only 24 hours after its first request.

    An attempt that ends unpaid releases its reservation, and the next one has a new
    key and the current settings. Until then, and while Stripe cannot be read in
    full, nothing is charged, `last_error_code` is `stripe_outcome_pending`, and the
    coordinator reads again after 15 minutes, or after one hour while only the 24
    hours are missing. An attempt left open by a version without reservations is
    handled the same way: its last recorded activity counts as the first request, and
    the lookup starts at the customer's creation. An attempt whose payment was credited
    meanwhile ends without another charge. All this comes before the monthly cap.
  - A due recharge that would pass a card top-up limit, or whose account used a
    disputed card, is not charged. The account keeps its settings, its
    `last_error_code` is `topup_limit_reached` or `stripe_account_frozen`, and it is
    checked again after one hour. The 30-day limit applies also where
    `monthly_cap_usd` is higher.
- **Ops activation note:** Enabling `prepaid.stripe` in production requires
  allowing `/internal/prepaid/stripe/` and `/internal/prepaid/auto-recharge` on
  the gateway→coordinator mTLS ingress allowlist.

## 4. Implementation, tests, and journeys

`CONFORMANCE.json` maps each requirement to its code and tests. The live journey is
one wallet top-up followed by one paid request through the Malibu gateway.

## 5. Changelog

- 0.15.1 - SPEC-052-R005: `tron_trc20` on `GET /v1/balance` has an optional,
  display-only `pending_deposit` (SPEC-053-R006).
- 0.15.0 - SPEC-052-R008: `POST /v1/balance/stripe/checkout` also takes one
  Alipay or WeChat Pay payment for a 30-day Unlimited period (SPEC-005 I.18). The
  card payment pause does not apply to it.
- 0.14.0 - SPEC-052-R005 (breaking): `POST /v1/balance/account` now refuses a
  body that is over 4 KiB (`413 request_too_large`), times out (`408 request_body_timeout`),
  or is cut short (`400 invalid_request_body`), and creates no account for it.
  Previously, read errors (including bodies over 4 KiB) were ignored, which could
  create an account without its referral or fail later. An absent body (`nil` or
  `http.NoBody`) and a complete body that is not the expected JSON still create
  an account.
- 0.13.0 - Account closures (SPEC-005 §2.1i): a closed account has no available balance, and card payments are refused with `stripe_account_frozen`. Its open checkouts are expired.
- 0.12.0 - SPEC-052-R008: 4 failed card payments that the buyer started within 24 hours pause new card checkouts for 24 hours (`card_payments_paused`) and close the open ones. New table `card_payment_failures`.
- 0.11.1 - SPEC-052-R008: an operator card block (SPEC-005 §2.1g) removes the card rail for one account and refuses card payments with `card_payments_disabled`.
- 0.11.0 - SPEC-052-R008: started top-ups reserve their amount in the limits, checkout sessions last 35 minutes and their `Idempotency-Key` names one amount and an account's unpaid ones are replaced when needed; an operator can release a disputed card for an account; Unlimited subscription disputes name their card; one refusal code, `stripe_account_frozen`, for checkout and auto-recharge.
- 0.10.0 - SPEC-052-R008: rolling 24-hour and 30-day card top-up limits (`topup_limit_reached`), refusal of card top-ups on accounts that used a card with an open or lost dispute, and the `balance_topup` product marker. Fleet holds record whether card money funds them (SPEC-005 §7.9).
- 0.9.1 - SPEC-052-R008: account freezes (operator or Stripe early fraud warning, SPEC-005 §2.1f) refuse card payments with `stripe_account_frozen`.
- 0.9.0 - Document optional `base_hd` per-account watch-only BIP-44 Base USDC deposit descriptor on `GET /v1/balance` (cross-referenced to SPEC-053-R007).
- 0.8.0 - Align SPEC-052-R008 Stripe default minimum top-up to `$9.00` (matching the `$9` Starter Plan), expose bounded Malibu Plans `preset_amounts_usd` (`$9/$19/$49/$149`) on `GET /v1/balance`, and fix fallback Checkout redirect URLs to `/console/balance/?stripe=success|cancel` on allowlisted `malibu.tech` origins.
- 0.7.1 - Track monotonic unspent crypto headroom (`prepaid_crypto_headroom`) across crypto deposit credits and fleet/routed/media USDC charges for symmetric SPEC-052-R008 affiliate/seller eligibility (`debitCryptoHeadroomTx` / `creditCryptoHeadroomTx`).
- 0.7.0 - Extend SPEC-052-R006 with per-key `allowed_models` allowlists (`403 model_not_allowed_for_key`), rolling UTC `budget_interval` (`none`|`daily`|`weekly`|`monthly`) atomic rollover, SSRF-safe HMAC-signed `spend_alert_webhook_url` + `spend_alert_thresholds_pct` with once-per-period deduplication, and extended `current_key_locked` enforcement across all new fields.
- 0.6.0 - Add SPEC-052-R008 opt-in Stripe card top-up (`POST /v1/balance/stripe/checkout`), signed webhooks (`POST /v1/webhooks/stripe`), conservation-safe refund/dispute freeze + clawback offset, v1 affiliate exclusion, and auto-recharge (`GET`/`PATCH /v1/balance/auto-recharge`).
- 0.5.0 - Add SPEC-052-R007 low-balance alerts: `GET`/`PUT /v1/balance/alerts`, `POST /v1/balance/alerts/test`, signed `balance.low` webhooks once per crossing with cooldown and retries, and SSRF-safe delivery.
- 0.4.0 - Add the buyer key routes `GET /v1/keys` and `PATCH /v1/keys/{key_id}`, the `key_budget_rotation_blocked` and `key_budget_locked` refusals (a budgeted key cannot change budgets or revoke other keys, except the sole key of a key-only account), and the gateway's per-account key-management serialization (single instance) to SPEC-052-R006.
- 0.3.0 - Add SPEC-052-R006 per-key spending budgets (`key_budget_exceeded`).
- 0.2.0 - Document `deposit_rails` and optional `tron_trc20` rail descriptor on `GET /v1/balance` (cross-referenced to SPEC-053-R006).
- 0.1.0 - Initial contract.
