# Seller self-serve rollout (SPEC-056 R006 item 7, R007)

This runbook covers turning on ledger seller tracks, trust-level ceilings and
the `self_serve` switch. Hosts, account IDs and balances stay in the private
operator checklist, never here.

## 1. Order of rollout

1. **Coordinator first.** Every Coordinator colour must run the seller ledger
   tracks (SPEC-005 Appendix H.1: tracks and holds, freeze, unfreeze and void,
   and the moving-up job) before any Gateway image with ledger tracks is
   pinned. A Gateway with ledger tracks reads
   `GET /internal/seller-ledger/accounts` on every order book reload. If the
   Coordinator does not answer it, no seller is routable and only sellers
   already covered by an earlier good read keep listing (fail closed).
2. **Seed the partner track** (section 2) on the Coordinator.
3. **Then repin the Gateway image** in the TEE compose, in its own PR. A
   Gateway with the quota probe code (SPEC-056 v0.4.10) needs the Console
   to map `provider_quota_exhausted` first, because the Console never shows
   server text.
4. **Then decide `self_serve`** (section 4).

## 2. Partner seed: set it, even to "none"

The Coordinator config key `seller_ledger.partner_seed_accounts` decides which
sellers start on the `partner` track. It is applied once, on the first boot or
SIGHUP that sets it.

- **Partners exist:** set it to a comma-separated list of seller account IDs,
  or `env:NAME` pointing at an encrypted env var holding that list.
- **No partners yet:** set it to the explicit empty list `none`:

  ```yaml
  seller_ledger:
    partner_seed_accounts: none
  ```

  or set the env var it points at to `none`. A literal blank value counts as
  unset; an `env:NAME` reference to an unset or empty variable fails
  Coordinator config load; a list with no account ID (such as `,`) is refused
  at startup. Only `none` means "no partners".

While the key is unset, the seed never runs: the Coordinator logs an ERROR at
every boot and SIGHUP, every seller reads as `open` at level `new`, and an
operator freeze returns `503 seller_accounts_unavailable`. Setting `none`
records the seed marker, so freeze works with no partners.

After the seed has run, only the operator `track` route changes a track; an
applied `none` is final.

The Gateway key `seller_marketplace.partner_accounts` is deprecated. The
Gateway no longer routes or gates by it; at startup it only logs how many listed
IDs are not on the ledger's partner track. Keep it set until every Gateway
colour runs ledger tracks, so a rollback to an older image keeps its partners.

## 3. Open-track ceilings (Gateway)

`seller_marketplace.open_daily_ceiling_usd` caps what one credential group (the
key fingerprint, until R008 provider-account binding ships) serves to buyers
per UTC day, by the seller's trust level:

```yaml
seller_marketplace:
  open_daily_ceiling_usd:
    new: 25
    established: 150
    trusted: 0      # 0 = no level ceiling
```

Unset levels take these launch defaults; a set value must be 0 or at least 1.
Partners have no level ceiling. An offer's own `cap_daily_usd` still applies;
the lower of the two wins. Spend per credential group is counted at request
close against the leased key, so deleting and re-listing the same key, even
mid-request, never resets it. Because spend lands at close, a ceiling-bound
group also runs at most 4 requests at once across all its offers, per
Gateway process (two colours in overlap allow 4 each).

Until R008 provider-account binding ships, each key is its own group: an open
seller with several keys on one provider account gets one ceiling per key.
Payout caps still bound what can be withdrawn.

## 4. The self_serve startup gate

With `self_serve: true`, Gateway startup calls
`GET /internal/seller-ledger/config` and requires:

- ledger `hold_hours.new > 0` and `hold_hours.established > 0`, and
- Gateway `open_daily_ceiling_usd.new > 0` and `.established > 0`.

If the ledger does not answer or any value fails, the Gateway logs
`CRITICAL: seller_marketplace.self_serve forced off` and runs partner-only.
`scripts/check_tee_compose.py` also refuses a prod compose that sets
`self_serve: true` without `new` and `established` ceilings of at least 1.
The gate runs only at startup: after a forced-off start, fix the cause and
restart that colour.

While `self_serve` is off (configured or forced), only sellers on the ledger
partner track may discover, create, re-check or resume offers
(`403 seller_self_serve_closed` otherwise), and routing skips every other
seller.

## 5. Checks after a Gateway rollout

- Gateway logs show no `CRITICAL: seller_marketplace.self_serve forced off`
  unless intended.
- `GET /v1/seller/providers` reports the expected `self_serve`.
- A partner's `GET /v1/seller/offers` shows `"track": "partner"` and
  `"trust_level": null`; an open seller's shows its level and
  `effective_cap_usd`.
- `gateway_seller_book_accounts_errors_total` is not growing and
  `gateway_seller_book_last_accounts_age_seconds` stays near the reload
  interval. Account read failures also log a WARN.

During a Coordinator outage the last accounts snapshot stands. Sellers it never
covered stay unroutable. Once it is older than 3 reload intervals (at least 5
minutes), partners keep their track and every open seller routes at level
`new`.

## 6. The credential deny list (R008)

A listed key is refused on discover, create and reactivation with
`403 credential_reported`, which never says why it was listed. Its offers go
`system:reported` and stop routing. Every route below needs the operator
key (`admin.operator_key`, SPEC-006-R042). In the TEE production deployment
the seller admin routes are served on the Gateway's instance origin
(`:8080`); the public origin serves `GET /admin/seller/analytics` only:

- `POST /admin/seller/denylist` `{"api_keys": [...]}` imports up to 100
  known leaked keys. Each is fingerprinted and dropped; offers holding one
  stop, with no freeze: at once on the colour that took the import, within
  one reload interval (at most 30 s) on the others. The answer lists the
  fingerprints. `GET` lists
  entries (fingerprints only; no route ever shows a key).
- `POST /admin/seller/denylist/remove` `{"key_fingerprint", "reason"}` lifts
  a cleared or mistaken entry. Stopped offers stay stopped; the seller
  deletes the stopped offer, then lists the key again.

Do not import until every Gateway colour runs an image with the deny list
(the same rule as the payout worker). The deny-list table is created outside the versioned seller DB migrations,
so an older image ignores it, but it also does not check the list, and its
PATCH lets a seller set a `system:reported` offer back to `active`. While an
older colour serves seller routes, or after a rollback, stop such offers
again once the new image serves (the new image already keeps them out of
routing, but lifting the entry would let them route):
`UPDATE seller_offers SET status = 'system:reported' WHERE status != 'system:reported' AND key_fingerprint IN (SELECT key_fingerprint FROM seller_credential_denylist WHERE removed_at = '')`.

## 7. Stolen-key reports (R009)

Anyone holding a provider key can report it with
`POST /v1/seller/reports/stolen-key` `{"provider_id", "api_key"}`. The answer
is `202 {"received": true}` whether or not the key is listed; the work runs
after it. Only load refuses a well-formed report: `429` over the per-IP or
per-net budget, `503 reports_busy` with 16 reports recording or during
shutdown (watch `gateway_seller_key_reports_busy_total`). When any seller
holds or once held the key (deleting the offer does not hide it), its offers
go `system:reported`, the key is deny-listed, and each holder without a case
for that key gets one:

- The case freezes the seller through the Coordinator (log WARN
  `seller frozen by stolen-key report`). A partner is refused there and the
  case pages. A failing freeze retries every minute and pages an hour after
  the report. A key an operator imported first pages instead of freezing.
- A page logs `CRITICAL: seller stolen-key report needs operator review`
  and sets the case to `needs_review`.

`GET /admin/seller/reports?status=needs_review` (operator key, instance origin) lists cases
waiting for an operator; `status=pending` lists freezes still retrying.
The list is history: there is no route to close a case, so note the outcome
in the incident record. Each
case shows `case_id`, seller, action, attempts, last error and the reporter
IP bucket. A seller never gets a second case for the same key, even after its
entry is removed. To clear a mistaken report: unfreeze in the Coordinator
(optionally restoring the level), then remove the deny-list entry
(section 6). Watch `gateway_seller_key_reports_record_failed_total` (reports
lost after retries), `gateway_seller_key_report_freeze_retries_total` and
`gateway_seller_key_reports_paged_total`.

Rollout: ship the Coordinator with the freeze route to every colour first,
and publish the route only once every Gateway colour runs this image (an
older one answers 404). Ingress MUST NOT log the query string or body for
`/v1/seller/reports/`: check the access log format omits `$args` and
`$request_uri` there, or turn logging off for that location. While the
seller kill switch is on, the route answers 503 and pending cases keep
working.

## 8. Rollback

After a rollback the deny list is not enforced and sellers can reactivate
stopped offers; run the check in section 6 once the new image serves again.
While an older image serves, reports get 404, pending cases wait, and an
offer deleted there leaves no holder record, so a later report of that key
cannot reach the seller who deleted it.

Repin the previous Gateway image. Older images ignore
`open_daily_ceiling_usd` and gate by `partner_accounts` again. The new spend
table is created outside the versioned seller DB migrations, so an older image
still opens the shared seller DB and ignores it; while an older colour serves,
its spend is not counted toward group ceilings.

## 9. Discount pricing and resale acknowledgements (SPEC-056 v0.4.11, updated v0.4.16)

1. Ship the Console that reads `min_discount_percent`, `max_discount_percent`,
   and `seller_terms_version` from `GET /v1/seller/providers` first. It sends
   `discount_percent` and the two acknowledgements only when
   `seller_terms_version` is present, so it works with both 5-50% and 30-95%
   Gateways.
2. Deploy the v0.4.16 Gateway with `seller_marketplace.max_discount_percent`
   unset (50). On store open, any pre-existing active offer using retired
   `buyback` pricing or a discount under 30% (`cost_multiplier_bps > 7000`) is
   automatically paused (`status = 'inactive'`) and excluded from the order
   book until the seller reprices it into 30-95%; `user_version` does not
   change, so no manual DB surgery is needed.
3. Once every serving colour and every rollback target runs v0.4.16 or later,
   set `seller_marketplace.max_discount_percent: 95` and check that
   `GET /v1/seller/providers` reports `min_discount_percent: 30`,
   `max_discount_percent: 95`, `min_multiplier: 0.05`, and
   `max_multiplier: 0.7`.

**Rollback safety:** A pre-v0.4.11 Gateway pays any stored share below 0.50
(discount > 50%) at its old 0.90 buyback factor and refuses to update such an
offer. Pre-v0.4.11 Gateways MUST NEVER serve once >50% discounts exist, and
`seller_marketplace.max_discount_percent` MUST NOT be raised to 95 until every
serving colour and rollback target runs v0.4.16 or later. If an older Gateway
must ever serve again after step 3, first set `max_discount_percent` back to
50 and pause every offer with `pricing_mode = 'cost_multiplier' AND
cost_multiplier_bps < 5000` on a v0.4.16+ colour (or directly in the seller
DB) before the older image takes traffic.

## 10. Seller session keys and Sign out (SPEC-056 v0.4.12)

Console wallet sign-ins mint keys labelled `Malibu Console`. From v0.4.12
they expire after 24 h, and at the 20-key cap a new one revokes the oldest
session key instead of failing with `too_many_seller_keys`. Keys minted
with any other label (CLI, agents) never expire and are refused at the cap,
as before. The Console revokes its key on Sign out with
`DELETE /v1/seller/auth/keys/current`.

- **Mixed colours.** An older image ignores expiry: it accepts a session
  key that expired since the last v0.4.12 start or mint for that seller,
  and counts it toward the cap. A Console key an older colour mints has no
  expiry until the next v0.4.12 start. Revoked keys (Sign out or eviction)
  are refused on every colour, and an older colour has no revoke route
  (Sign out there only clears the tab). Keep the overlap short.
- **Every start.** v0.4.12 adds the `expires_at` column if needed, gives
  every active `Malibu Console` key without an expiry one 24 h after its
  creation time, and marks session keys past expiry revoked. Old Console
  keys stop counting toward the cap, so a locked-out Console seller can sign
  in again. Keys with other labels keep no expiry. The first start signs
  out Console tabs whose key is over 24 h old (they sign in again), and a
  CLI or agent key someone labelled `Malibu Console` is treated as a
  session key too.
- **Rollback.** The `expires_at` column stays and older images ignore it.
  Before an older image takes traffic, revoke session keys that expired
  since the last start so it cannot accept them:
  `UPDATE seller_api_keys SET status = 'revoked' WHERE status = 'active' AND expires_at IS NOT NULL AND expires_at != '' AND expires_at <= strftime('%Y-%m-%dT%H:%M:%S.000000000Z', 'now');`
  Session keys still valid at rollback keep working on the older image
  until a v0.4.12 colour starts again.
- **Kill switch.** Sign out (the revoke route) keeps working while
  `seller_marketplace_off` is on; every other seller route answers `503`.
