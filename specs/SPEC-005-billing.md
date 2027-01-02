# SPEC-005 - Billing, Settlement, and Provider Rewards

**Version:** 0.6.133 (2027-01-03, settlement quarantine watermark)
**Depends on:** SPEC-001 v1.2.4, SPEC-002 v1.6.7, SPEC-003 v0.7, SPEC-004 v0.3.2, SPEC-006 v0.9.39, SPEC-024 v0.2.7 (prefix-cache cache-isolation; its billing sections are superseded by this spec). Lockstep with SPEC-023 v0.18.0 / SPEC-005-R011 / SPEC-005-R013 (SPEC-023-R019) is recorded in prose, not as a CONFORMANCE `depends_on` edge (avoids a cycle through SPEC-017/SPEC-047).

**Change log v0.6.133 (2027-01-02, Related: MalibuAI/malibu-core#355):** §7 settlement run: the `conflicting_settlement_id` and `operator_split_mismatch` quarantine sweeps check only credits above a persisted checked-through credit id (`ledger_settlement_quarantine_watermark`), not every unsettled credit before the window end. The id moves to just below the first credit above it that the run could not check (`ts_utc` at or after the window end, reachable by a later window), or to the largest id, and never moves back. The writers that change a credit at or below it afterwards queue it in the same transaction (`ledger_settlement_quarantine_recheck`): a verified receipt that rewrites its credits and operator row, and a payout void or payout-claim source-check void that unsettles it. Each run applies both checks to the queued credits stamped before the window end, before the eligible set is built, and keeps only the queued credits stamped after it for a later window. A new writer that changes a checked credit's credits, operator rows, settled state or settlement link must queue it; after a manual ledger repair, or after running an older binary (rollback or side by side; it does not queue), delete the watermark row so the next run sweeps every credit again. Which credits are quarantined is unchanged. Schema: two new tables only. The run logs the watermark, its lag behind the largest credit id and any credit holding it back, and warns when that credit is stamped in the future. No balance, price, payable sum or payout amount changes.

**Change log v0.6.132 (2027-01-02):** §2.1l item 14: booking the payment of a Pass renewal keeps a cancel that the ledger already has for the same period. Stripe charges about an hour after the period begins, and the booking used to show such a Pass as renewing. Stripe itself kept the cancel. No balance or price changes.

**Change log v0.6.131 (2027-01-02):** §2.1l items 3 to 5, 8 and 10 changed, items 11 to 14 new; §2.1j item 7 and §2.1k item 14: a Malibu Pass that runs nonstop again after its customer was warned can be set to not renew, with an undo for staff. Off by default (`nonstop.non_renewal.mode`). The gateway reports which slowdown emails were sent, and a repeat that was never warned about is emailed like a first one. No balance or price changes.

**Change log v0.6.130 (2027-01-02):** §2.1d item 6: offline admit v3 (`offline_admit_version: 3`, still gated by `routed_billing.late_admit.enabled`). Active (`status = 'active'`), un-paced (`abuse_pace_tier = 'none'`), non-revoked, non-PAYG-fallback (`pass_applied = true`) Malibu Pass admits return `offline_eligible: true` with `pass_offline_units` (remaining fair-use units to the nearest active cap across monthly, day-1, 1h, 24h, and 7d net of live open holds including this one), `pass_input_weight_ppm`, `pass_cached_weight_ppm`, and `pass_max_concurrent_slots`. Soft/deep paced, `past_due`/`unpaid`, revoked, and PAYG-fallback admits return `offline_eligible: false`. `POST /internal/routed-billing/late-admit` accepts `offline_class: "pass"` strictly with `offline_bound_credits == 0`, checks active subscription coverage at `offline_admitted_at` (else `409 late_admit_not_eligible`), inserts a zero-bound `pass_applied = 1, offline = 1` hold (excluded from live slot counts, matching Unlimited), and books actual usage idempotently to `pass_usage_hourly` bucketed at `offline_admitted_at` on close. Deploy Coordinator before Gateway.

**Change log v0.6.129 (2027-01-01):** §11.6.1, §11.6.2: force-credit answers HTTP 422 `evidence_archived_unpayable` for a credit whose evidence the SPEC-022 R-15.13 never-payable archive removed (it has a row in `settlement_evidence_archived_unpayable_credits`); a trigger refuses such a resolution insert too. Force-void is unchanged. No balance, price, payable sum or payout amount changes.

**Change log v0.6.128 (2027-01-01):** §2.1j items 3 and 6, §2.1k items 1, 3, 4, 6 and 11: staff refuse subscriptions on one route and always name which: `pass`, `unlimited` or `all`. Refusing one plan leaves the other available, and works before the account has the plan. These routes replace the four `non-renewal` and `subscription-ban` routes and the match release before their first use. The wording is now "subscription refusal". No balance, price or customer text changes.

**Change log v0.6.127 (2027-01-01):** §2.1k item 14, items 7 and 12, §2.1j item 1: while matching is on, an operator non-renewal without a ban also covers matched accounts, for its own plan only. An automatic non-renewal matches no other account. Matching MUST NOT be turned on before this version (item 12). No balance or price changes.

**Change log v0.6.126 (2027-01-01):** §2.1k item 14 (new), items 7, 9, 11 and 12, §2.1j items 1 and 7: while matching is on, a plan that a ban stopped also stops at the end of its period on the matched accounts; another plan there is left to the operator. Matching MUST NOT be turned on before this version (item 12). No balance or price changes.

**Change log v0.6.125 (2027-01-01):** §2.1k items 8 and 13 (new): `prepaid.stripe.subscription_ban_card_list_id` names a Stripe Radar value list that receives the cards of active bans while matching is on. Unset by default. No balance or price changes.

**Change log v0.6.124 (2027-01-01):** §7.8 and §7.10 item 4: the ledger rollup may also roll up the credits of a `ready` payout that can never be sent, under SPEC-022 R-15.11a. This is off by default. It applies when the window ended at least `billing.ledger_rollup.abandoned_payouts.after_days` ago (default 180, at least 120) and the provider has no payout address the runner can use. The payout stays `ready` with its totals and is paid in full once an address is registered. It cannot be voided after that. The append-only `ledger_rollup_abandoned_payouts` records it as unclaimed liability, and the first one records `billing_compat_contract = 22`. No balance, price, payable sum or payout amount changes.

**Change log v0.6.123 (2027-01-01):** §2.1k items 8 to 12 (new): a subscription ban also covers other accounts of the same customer. The gateway sends keyed hashes of an account's sign-ins on the plan routes, and the coordinator compares cards and sign-ins with those of banned accounts. An operator can release a wrong match. All of it is off unless `prepaid.subscription_ban_matching_enabled` is true (item 12). No balance or price changes.

**Change log v0.6.122 (2027-01-01):** §2.1j items 5 and 6 and §2.1k item 6: operators record a non-renewal (`POST /admin/plans/non-renewal`, `/clear`) and switch subscriptions off for an account (`POST /admin/accounts/subscription-ban`, `/subscription-unban`), at the end of the paid periods or at once. A non-renewal also bans the account unless the operator sets `ban: false`. The automatic Pass non-renewal is recorded too and sends the same email. I.11 *Manage*: resume answers `403 plan_not_renewed` for a plan that Malibu does not renew. No balance or price changes.

**Change log v0.6.121 (2027-01-01):** §2.1j items 7 and 9: which ended plans the non-renewal email covers and what it says without a ban, `source` on `GET /internal/plans/non-renewal-notices`, and a gateway rollback. `plan_failed_payments` keeps, per subscription and `period_start_ms`, that a `period_end` operator stop ended a plan after a failed payment. No route starts a non-renewal yet, so no email goes out. No balance or price changes.

**Change log v0.6.120 (2027-01-01):** §2.1n (new): a leaderboard of the Pass waitlist, under made-up names. It shows only while the line is on; `leaderboard_disabled` hides it. Adds one index and the table `pass_leaderboard_key`.

**Change log v0.6.119 (2027-01-01):** §2.1d item 7 (new): the routed retention job and its rules are written down. It deletes closed `prepaid_request_keys` rows after 45 days (this was not documented) and can now also delete closed, charged `routed_holds` rows after `holds_retention_days` (default 60, at least 46), once an operator sets `holds_enabled` (default `false`). Because a hold can now be gone, every `request_id` and caller `hold_id` check on admit, late admit, free access and media admission also reads `routed_billing_charges`. A repeated close returns the stored charge without the hold, and a late admit of a deleted hold's ids answers `already_settled` or `routed_hold_conflict`, as for its closed hold. `routed_billing_charges` gains a nullable `member_discount_bps`, written with each new charge. The partner split reads the discount from the charge, then from the new append-only `routed_charge_member_discounts` (filled when a hold of an older charge is deleted), then from the hold. The first deleted hold records `billing_compat_contract = 21`. No charge, balance or price changes.

**Change log v0.6.118 (2026-12-31):** §2.1j items 3 and 4, §2.1k item 5: a plan stop that meets a new, unpaid period ends the subscription at once, also when it is carried out from a subscription event. Open invoices of an ended Pass subscription are voided from its event, as for Unlimited. A late payment of a Pass that Malibu stopped is refunded and does not count towards the pause after rejected payments. The times at which unfinished stops are repeated are stated. No schema, route, balance or price change.

**Change log v0.6.117 (2026-12-31):** §2.1m (new): the Malibu Pass waitlist can be a line. Accounts that may buy a Pass get a number, new friends who join through a referral link move a person up, and Passes are sold in sales with three steps: seats kept for the first numbers, then the whole line, then everyone. A payment for a Pass that sold out in the meantime no longer counts towards the checkout pause. Off by default.

**Change log v0.6.116 (2026-12-31):** §10.3: the orphan pass of a recovery run reads only credits whose `request_log` rows retention still keeps (newer than `storage.request_log_retention_days` less one day). A failed run is resumed with the window it started with, so an old window could otherwise quarantine a valid credit as `missing_request_log` after its `request_log` rows were pruned. The orphan scan also keeps its batch reads on the credit id list. No schema, route or compat change.

**Change log v0.6.115 (2026-12-31):** §2.1j items 2 to 4 and §2.1k items 3 to 5: how a non-renewal and a subscription ban are carried out in Stripe. Renewal stays off, a ban can end plans at once, open checkout pages are closed, and a first payment that still arrives is refunded and starts nothing. The renewal invoice of a stopped plan is not charged early. No route starts this yet. No balance or price changes.

**Change log v0.6.114 (2026-12-31):** §2.1l (new): a daily rule can move a Malibu Pass in nonstop use to the slow lane and back, with a dry-run mode. Off by default. The soft pace can be set per tier, counts the current UTC clock hour only (it also counted the hour before), and a request refused because the hour is used up gets a `Retry-After` for the next clock hour. The deep pace is never looser than the tier's soft pace. Every pace change is recorded with its source, reason and time. No balance or price changes, and no `billing_compat_contract` floor.

**Change log v0.6.113 (2026-12-31):** Appendix I.8 and I.18 (`unlimited-plan`): Unlimited refunds keep the fee for usage. A Stripe refund of a one-time Unlimited payment ends the period it bought and restores exactly the refunded amount, so the unrefunded part is neither left as balance nor owed, and the account's other balance is not touched. A refund after that period has ended gives up the fee instead of taking it from other balance. `POST /admin/plans/unlimited/revoke` with `reason: operator_refund` and `restore_credits: true` restores the fee less the period's covered usage at pay-as-you-go rates. Other reasons, top-up refunds and disputes are unchanged. No schema, route or compat change.

**Change log v0.6.112 (2026-12-31):** §2.1j items 7 and 9. The non-renewal email covers only a plan that was paid for and ran, gives the time it really ended, and says that a plan has ended only while the account is banned. The gateway reads each notice again right before its email. Adds the rollout and rollback order. No route writes a record yet, so no email goes out. No balance or price changes.

**Change log v0.6.111 (2026-12-31):** §2.1j item 7: the gateway emails a customer whose plan Malibu does not renew, from the new `GET /internal/plans/non-renewal-notices`. No route writes a record yet, so no email goes out. Clarified, without a change in behavior: a free Unlimited period is refused with `409` and the codes `plan_not_renewed` or `subscriptions_unavailable`, not with the `403` named in v0.6.109, and I.16 lists both; §2.1j item 2 says which refused Pass payments count towards the pause. No balance or price changes.

**Change log v0.6.110 (2026-12-30):** Appendix I.13a (`unlimited-plan`): lower the default `slow_lane_close_debit_cap_max_s` from `165` to `75`. The `5 -> 2 -> 1` concurrency step-down, early-warning reporting, admit headroom check, config validation bound `[0, 240]`, and ramp-slope cap are unchanged. With a `45` s base close cap and `33%` mid band, the ramped close cap is `45` s up to `33%` debt, about `60` s at `66%`, and `75` s at the ceiling. No schema change, no compat floor.

**Change log v0.6.109 (2026-12-30):** §2.1j (new): plan non-renewal, and §2.1k (new): subscription bans. This version adds the records and the checks on them; no route writes a record yet. A plan that Malibu does not renew for an account cannot be resumed, extended, bought or given for free (`403 plan_not_renewed`), and a banned account can have no plan (`403 subscriptions_unavailable`); pay as you go keeps working. Plan summaries add `renewal_locked` and `subscriptions_unavailable`, and `trial_eligible` is `false` while either applies. No balance or price changes.

**Change log v0.6.108 (2026-12-30):** Appendix I.13a (new, `unlimited-plan`): slow-lane debt taper and early warning. With I.13 on, an account at full slow-lane concurrency could run into `slow_lane_deferred_max_units` and then be refused for up to an hour. Now, as deferred debt `d` rises: from `slow_lane_taper_mid_pct` (default `33`) of the ceiling at most `slow_lane_taper_mid_inflight_per_seat` (default `2`) requests per agent are open, from `slow_lane_taper_high_pct` (default `66`) one per agent; the close cap `S` rises linearly from the mid band to `slow_lane_close_debit_cap_max_s` (default `165`, at most `240`) at the ceiling; and an admit needs room under the ceiling for what it would defer. `/internal/plans/me` adds `slow_lane_deferred_units`, `slow_lane_deferred_max_units`, `slow_lane_debt_pct`, `slow_lane_debt_warning` and `slow_lane_inflight_limit` (slow lane with I.13 on only), and a slow-lane admit at or above `slow_lane_debt_warning_pct` (default `65`) carries `X-Malibu-Slow-Lane-Debt: <pct>`. On by default wherever I.13 is on; `slow_lane_taper_mid_pct = 0` turns the taper off. Admission can differ from I.13 in both directions; sustained throughput, the I.13 bound (with `C` at `S_max`) and the never-forgiven rule hold. Deploy with `slow_lane_deferred_max_units` unchanged and lower it only as described in I.13a. No schema change, no compat floor.

**Change log v0.6.107 (2026-12-29):** §2.1d item 3 and Appendix I.15: prepaid holds (`funding = 'prepaid'`, not Unlimited, not free access, not allowance) closing with `use_bound = true` on any of the 6 canonical upstream-fault settle reasons (`invalid_provider_response`, `stream_incomplete`, `stream_truncated`, `stream_malformed`, `upstream_read_failed`, `upstream_parse_failed`, matched case-insensitively after trimming whitespace, regardless of `use_bound_observed`) now settle at `(0, 0, 0)` tokens, `0` video units/credits/visual tokens deducted, `0` cache-write tokens, and `gross_credits = 0` (matching Unlimited Appendix I.15). With `gross_credits = 0`, promo holds release cleanly (`promo_charge = 0`, `usdc_charge = 0`), offline holds insert zero overdraft rows, crypto headroom is untouched, affiliate commission accrues `0`, and `seller_earned_credits` clamps to `0`. Measured closes (`use_bound = false`, including `invalid_provider_response`, `stream_error_with_usage`, and `stream_truncated_with_usage`), prepaid observed disconnects (`client_disconnect_without_usage`, `client_disconnect_after_dispatch`), `completed_without_usage`, `crash_recovery`, `stale_hold_reaped`, `stream_byte_cap_exceeded`, `response_byte_cap_exceeded`, `stream_output_exceeded`, allowance holds, free-access holds, and Unlimited holds are unchanged. Coordinator-only deploy (works immediately with existing live gateways; rollback-safe). No schema change and no `billing_compat_contract` floor.

**Change log v0.6.106 (2026-12-29):** Appendix I.17 (`unlimited-plan`): `GET /internal/plans/unlimited/long-waits` lists paid subscribers with a recent long slow-lane wait and slow-lane overflow off, for one gateway email about PAYG overflow in 30 days. Read only. No schema, admission or billing change.

**Change log v0.6.105 (2026-12-29):** §2.1i item 5: a Stripe payment that is credited after its account was closed is refunded in full, instead of staying as credit nobody can spend. A daily sweep repeats failed refunds and logs `late_payment_unreturned`; a `refund.failed` event logs `stripe_refund_failed`. Item 7: payment events are sent again before accounts are closed again after a restore. No schema or config change; the Stripe endpoint should also be subscribed to `refund.failed`.

**Change log v0.6.104 (2026-12-29):** §2.1d item 3 and Appendix I.15: prepaid holds (not Unlimited, not free access, not allowance) closing with `use_bound = true`, `use_bound_observed = true`, and `settle_reason` in `{"client_disconnect_without_usage", "client_disconnect_after_dispatch"}` now settle at the gateway's conservative upper-bound uncached prompt estimate (`promptTokenUpperWeights`) plus delivered output estimate (content, reasoning, `tool_calls`, `thinking_blocks`, and `reasoning_details` under `promptTokenUpperWeights`, plus any buffered pre-token SSE probe chunks), clamped to `[0, max(max_prompt_tokens, 0)]` / `[0, max(max_output_tokens, 0)]` with `cached_prompt_tokens = 0`, long-context prefill tiers applied when `prompt_tokens > 0`, frozen `prompt_cache_write_ppm` applied across all `prompt_tokens` when `> 1_000_000`, existing video hold units/credits preserved, and total capped at `bound_credits`. When either raw observed count is negative, when both clamped counts are `0`, or when `prompt_tokens == 0` on a hold with `max_prompt_tokens > 0` (or `use_bound_observed = false`), settlement fails closed to full hold bounds and `bound_credits`. The gateway sends `use_bound_observed = true` for prepaid disconnects only on streaming requests (`stream: true`), failing closed on non-streaming disconnects where upstream output cannot be observed. Non-disconnect `use_bound = true` reasons (`completed_without_usage`, `stream_output_exceeded`, `stream_byte_cap_exceeded`, `response_byte_cap_exceeded`, `stale_hold_reaped`, `crash_recovery`, upstream faults), allowance holds, free-access holds, and Unlimited holds are unchanged. Gateway `estimateRoutedGrossCredits` / `sellerCloseAttribution` mirror the Coordinator rule for observed `use_bound` closes (including post-clamp fail-closed and cache-write surcharge), and `promptEst` / `prepaidPromptEst` refresh after `clamped` and cache-drop payload rebuilds. No schema change and no `billing_compat_contract` floor. Deploy Coordinator before Gateway for effect; mixed-version and rollback are safe because an older Coordinator ignores `use_bound_observed` on non-Unlimited holds and settles at full bounds (and the gateway's existing `400 invalid_request_body` retry strips `use_bound_observed` against pre-v0.6.71 coordinators).

**Change log v0.6.103 (2026-12-29):** Appendix I.18 (`unlimited-plan`): a buyer can pay for one 30-day Unlimited period once, by Alipay or WeChat Pay, behind `unlimited_plan.wallet_enabled` (default `false`). The webhook credits the payment and buys the period in one transaction. Adds `wallet_enabled` to the plan catalog and `GET /internal/plans/unlimited/ending-periods` for the gateway's renewal reminder. No schema change.

**Change log v0.6.102 (2026-12-28):** Appendix I.11 (`unlimited-plan`): `/internal/plans/me` adds optional `daily_reset_rolloff_units` (omitted when `0` or when `daily_reset_utc` is empty), reporting how many weighted units leave the rolling 24-hour window by `daily_reset_utc` assuming no new usage (oldest counted hour bucket in the fast lane; cumulative oldest buckets needed to drop back under the daily allowance in the slow or metered-by-day lane). Additive read-only status field; no schema, admission, or `billing_compat_contract` change.

**Change log v0.6.101 (2026-12-28, Related: MalibuAI/malibu-core#678):** Appendix I.17 (`unlimited-plan`): in the slow lane, busy-slots PAYG overflow now follows the same rule as slow-lane paced overflow. A covered request of a `payg_overflow` account that busy slots would refuse (the gateway's `unlimited_slots_full` on an admit the Coordinator grants in the slow lane, or the `2 x slots` ceiling for a request the slow lane would carry or pace: with the slow lane on, past the daily allowance, or inside it where the daily-boundary wait would pace it: open provisional charges plus this request's above what is left with I.12 bucket admission, open worst cases plus this request's on the clock) overflows onto PAYG only with `slow_lane_overflow = 1`. With `slow_lane_overflow = 0` it is never billed PAYG: on `unlimited_slots_full` the slow-lane plan admit stands (`unlimited_applied`, `unlimited_lane: "slow"`) and the Gateway waits for one of its slots as under `wait` (bounded slot wait, then `429 plan_slots_busy`); at the ceiling the admit returns the `429 plan_slots_busy` refusal unchanged. Fast-lane behavior and slow-lane behavior with `slow_lane_overflow = 1` are unchanged. One rule owner: `UnlimitedBusySettings.overflowFor(slowLane)`; at the ceiling `admitUnlimitedCheckTx` reports the lane of the refused request. Coordinator-only in code: the Gateway sends `unlimited_slots_full` without knowing the lane and already waits for a slot on a plan admit, so its code is unchanged (doc comments only). Formal model `unlimited-plan`: `AdmitRoutedPaygOverflowHold` in `slow_lane` now requires `slots_and_slow_lane`. No schema, wire, compat floor or `billing_compat_contract` change; a Coordinator rollback restores the v0.6.100 behavior.

**Change log v0.6.100 (2026-12-28, Related: MalibuAI/malibu-core#678):** Appendix I.12 (`unlimited-plan`): `unlimited_plan.slow_lane_inflight_per_seat` accepts `[1, 5]` (was `[1, 2]`), matching the 5 Unlimited streams per seat of I.9 (v0.6.92); the Coordinator constant `config.MaxSlowLaneInflightPerSeat = 5` is tested equal to `UnlimitedSlotsPerSeat`. Values above `1` still require `slow_lane_burst_units > 0`. The default stays `1` and the admission code is unchanged: past the daily allowance at most `inflight_per_seat x agents` holds are open (else the 2 s busy wait), and each admit needs `balance(now) > 0` plus, without I.13, `balance(now) - sum(open provisional) > 0`, or, with I.13, `d + sum(open provisional) <= D_max x agents`. Provisional charges are a moving-average estimate, so how many turns run at once on a low balance depends on that estimate (with I.13 on D_max headroom, not the balance); the debt carried past the point where the balance turns negative is bounded by `inflight_per_seat x agents` whole requests (at `5`, up to `5 x agents` largest requests), as the I.12 and I.13 bounds state, and it is repaid, never forgiven. I.13 *Admit* is restated to match the code (unchanged since v0.6.72). I.17 interaction (superseded by v0.6.101, which makes the slow-lane case follow `slow_lane_overflow`): the I.17 busy-slots overflow (`unlimited_slots_full` on an admit the Coordinator would grant) does not depend on the lane or on `slow_lane_overflow`, so a `payg_overflow` account in the slow lane can be billed PAYG with `slow_lane_overflow = 0` at any `inflight_per_seat` value, today included: each Gateway instance's slot count includes open holds, slots that concurrent requests of the account take before their admit, and slots not yet freed after a close (and its pool follows a cached seat count). A higher value leaves fewer slots free beyond the slow-lane holds, so it happens more often: at `5` the holds leave no spare slot, so one concurrent pre-admit or unfreed slot is enough (with all `5 x agents` holds open the in-flight limit refuses first, as `plan_slow_lane_paced`). Config-only widening: no schema, no compat floor, no `billing_compat_contract` change. Rollout: set a value above `2` only after every Coordinator colour runs v0.6.100 (an older colour refuses the config at startup and keeps its previous config on SIGHUP) and every Gateway has 5 slots per seat (the I.9 v0.6.92 change, #601; an older Gateway serves at most 2 per seat); set it back to at most `2` on every colour before rolling any colour back.

**Change log v0.6.99 (2026-12-28, Related: MalibuAI/malibu-core#658):** Adds internal route `POST /internal/affiliate/identity` (gateway service bearer, same identity headers as the other `/internal/affiliate/*` routes). It records only the verified wallet and Google links (existing header sync) and the GitHub link (`SyncAccountGitHub`, now skipping the write when the row already matches), and returns `{"synced": true}`. The gateway calls it after the OAuth handoff exchange and, at most once per account per 6 h, on `GET /v1/plans/me` and `GET /v1/balance` (SPEC-006 v0.9.213), so a new GitHub or Google account is eligible for operator grants without opening Billing first. No schema, balance, hold, grant or settlement change. Deploy Coordinator before Gateway.

**Change log v0.6.98 (2026-12-27):** Adds internal gateway-only support grant routes (authenticated by `GatewayServiceToken`, zero schema migrations or `billing_compat_contract` changes) and retryable duplicate-subscription paid-invoice refund healing:
- `POST /internal/plans/support-grants/credit` (`billing.Store.GrantSupportCredits`): `$1` to `$25` whole-dollar bonus credit grant (`source = 'admin_grant'`), `$100` rolling 24h cap across all accounts inside an immediate SQLite transaction, disjoint `support_grant:<len>:<account>:<key>` prefix (sargable `support_grant:`..`support_grant;` scan with `COALESCE(julianday(created_at_utc), 1e30)` fail-closed cutoff and overflow-safe subtraction), returning `429 daily_limit_exceeded` at cap; replays check idempotency before the cap.
- `POST /internal/plans/support-grants/unlimited` (`billing.Store.GrantSupportUnlimited`): one free 30-day, one-seat Unlimited period (`funding = 'operator_grant'`, `price_credits = 0`), `5` rolling 24h cap across all accounts inside an immediate SQLite transaction, disjoint `supgrant:` prefix (sargable `period_end_ms > cutoffMs` and `supgrant:`..`supgrant;` scan), returning `429 daily_limit_exceeded` at cap; replays check idempotency before the cap.
- Duplicate-subscription refund healing (`healDuplicateSubscriptionInvoice` in `coordinator/internal/prepaid/stripe_unlimited.go`): cancels live duplicate subscriptions, voids open invoices, records any already-paid unrecorded `latest_invoice` non-granting and idempotently refunds it (`unlim-refund:<invoice_id>`), never refunds already-granted invoices (`g.Found && g.Granted`), retries refunds on already-recorded ungranted invoices (`!inv.chargeReversed()`), and propagates transient refund/DB failures so Stripe retries instead of swallowing errors behind HTTP 200.

**Change log v0.6.97 (2026-12-27):** Appendix I.17 (new, `unlimited-plan`): per-account Unlimited busy behavior (`wait` default, `fail_fast`, `payg_overflow`, plus `slow_lane_overflow`) in new table `unlimited_busy_settings`, read and written by `GET`/`PUT /internal/plans/unlimited/busy-behavior`. With `payg_overflow`, a covered request that busy slots (or, with `slow_lane_overflow`, slow-lane pacing) would refuse is admitted as an ordinary funded prepaid hold labelled by new column `routed_holds.payg_overflow`; it never counts toward the daily allowance, fair use, pacing or the open Unlimited slots, and a balance or key budget that cannot cover it leaves the original `429` in place. Routed admit gains optional request fields `unlimited_overflow`, `unlimited_slots_full` and response fields `billing_mode`, `busy_behavior`; busy and paced refusals carry `busy_behavior` and `overflow_declined`. No `billing_compat_contract` change. Formal model `unlimited-plan` adds the overflow hold and opt-in (notes in `billing-settlement`, `seller-ledger`, `inference-loop`, `buyer-auth`).

**Change log v0.6.96 (2026-12-26):** §2.1i (new): account closures. `POST /internal/prepaid/account-closure` atomically re-checks blockers inside the closing transaction (honoring optional `waive_referral_earnings`), closes an account for good: `Available()` is `0` and card payments are refused as for a freeze, stakes release with a deterministic idempotency key inside the advisory-locked transaction, FLOP campaign claims delete fail-closed with runtime reconnect retry, subscriptions are cancelled, and personal data in the billing store is erased. New tables `account_closures` and `account_closure_self_dealing`; no `billing_compat_contract` change.

**Change log v0.6.95 (2026-12-26):** §2.1h (new, `billing-settlement`): `POST /admin/accounts/credits/grant` gives one account $1 to $100 of free, non-withdrawable bonus credit as a `promo_credit_events` row with `source = 'admin_grant'`. No schema change and no compat floor.

**Change log v0.6.94 (2026-12-26):** Appendix H.3 gateway: the seller record runs in the background (a streamed response no longer waits for it; a non-streamed one is written after its close, which waits for it) and is no longer tied to the buyer's connection; each attempt waits `6s` (longer than the coordinator's `5s` database lock wait) and a transport error, a `5xx` or any other answer that is neither `200` nor a `4xx` is tried once more (the record is idempotent). Every close of the hold waits for it, at most `13.25s`, also a close that names no seller. Only a `4xx` other than the exact `404 not_found` envelope (a definite refusal: nothing was recorded) leaves the seller out of the close; an outcome that is not known (transport error, timeout, `5xx` after the retry, a record still running when the close's wait ends) names the serving seller and the coordinator decides as before (the recorded seller only; on a hold without a record, only while `routed_billing.require_seller_binding` is `false`). A close whose seller the coordinator refuses is sent again without the seller, so the buyer's usage settles, and such a request does not count against the offer's daily cap (except a close deferred to the settlement journal, which counts its estimate when written). New gateway metric `gateway_seller_hold_record_unknown_total`; `gateway_seller_hold_record_failed_total` now counts only refusals. Logged ids are cut at 256 bytes on both sides. No coordinator rule, table or transition changes. Formal model notes (`billing-settlement`, `inference-loop`, `seller-ledger`, `unlimited-plan`) and `golden/drift-lock.json` updated.

**Change log v0.6.93 (2026-12-26):** Appendix I.16 (new, `unlimited-plan`): `POST /admin/plans/unlimited/grant` gives one account a free 30-day, one-seat Unlimited period. `plan_fee_charges` accepts `funding = 'operator_grant'` with `price_credits = 0` (in-place CHECK widening, no row rewritten); new append-only table `plan_fee_grants`. No `billing_compat_contract` change.

**Change log v0.6.92 (2026-12-26):** Appendix I (`unlimited-plan` I.9): raises Unlimited concurrency from `2` to `5` streams per seat. Coordinator `UnlimitedSlotsPerSeat = 5` (`UnlimitedMaxConcurrentSlots = 25`; `/internal/plans/catalog` `max_concurrent_slots = 5`, `/internal/plans/me` `max_concurrent_slots = 5 x agents`) and its open-hold ceiling follows as `open_count >= 2 x slots = 10 x agents` -> `429 plan_slots_busy`. Gateway `unlimitedSlotsPerSeat = 5`, `unlimitedSlotsPerAccount = 25` (so `X-RateLimit-Limit-Requests = 5 x agents` on a Gateway-originated `429 plan_slots_busy`, `25` on a Coordinator-originated one). The pre-admit probe bound becomes its own constant `unlimitedMaxPreAdmitProbesPerAccount = 10` (unchanged value; it no longer follows `unlimitedSlotsPerAccount`). New optional Gateway `router_backend.unlimited_max_inflight` (default `0` = no cap) caps Unlimited requests in flight per Gateway instance across accounts (a fleet limit is instances x cap); a request over it is closed at zero and answered `503 unlimited_capacity_unavailable` (`Retry-After: 5`). `unlimitedMaxWaitersPerAccount = 2` and `unlimitedMaxPaceWaitersPerAccount = 4` are unchanged (`5 x agents + 2` open holds stay under `10 x agents`). The rolling-24h allowance, slow-lane pacing, `slow_lane_inflight_per_seat`, per-seat price, seat range and schema are unchanged; no `billing_compat_contract` change. Deploy the Coordinator before the Gateway: a new Gateway against an old Coordinator (`4 x agents` ceiling) has the 5th concurrent stream refused with `plan_slots_busy`. Roll back in the reverse order (Gateway first): a Coordinator-only rollback refuses the 5th stream per seat the same way until the Gateway is reverted. Remove `router_backend.unlimited_max_inflight` from the Gateway config before rolling the Gateway back to a binary that predates it (strict config decoding refuses unknown keys).

**Change log v0.6.91 (2026-12-26):** §5.6.3: distinguishes pure `member_tiers` percentage discounts from legacy Malibu Plans flat wholesale rates when accruing routed affiliate commission. Adds additive `routed_holds.member_discount_bps` (`INTEGER NOT NULL DEFAULT 0 CHECK(member_discount_bps >= 0 AND member_discount_bps < 10000)`, idempotent migration, no `billing_compat_contract` bump; `json:"-"` on `RoutedHold`). `wholesale_applied` stays `1` for both so admission remains not `offline_eligible` and existing charge flags are backwards-compatible. Pure member-tier discounts (`member_discount_bps > 0`, where no legacy flat rate lowered prompt, cache-hit, or completion below the member-discounted rate) remain eligible for routed affiliate commission on non-offline, non-seller-served eligible crypto USDC spend, adjusting the configured list-price gross margin `marginBps` conservatively to `floor(((marginBps - memberDiscountBps) * 10000) / (10000 - memberDiscountBps))` (clamped to `0` when `marginBps <= memberDiscountBps` or out of range). Legacy flat wholesale rates (`member_discount_bps = 0`), below-list multipliers (`global_multiplier_ppm < 1_000_000`, which fail closed to `member_discount_bps = 0`), offline holds (`offline = 1`, explicit `!hold.Offline` guard and `eligibleUSDC = 0`), and pre-deploy in-flight holds continue accruing `0` affiliate commission. Golden `billing-settlement`, `seller-ledger`, and `unlimited-plan` notes and `golden/drift-lock.json` updated; no JSON Schema files exist under `schemas/` for `/internal/routed-billing/*`.

**Change log v0.6.90 (2026-12-25):** Appendix I (`unlimited-plan`):
- Adds `ReapStaleUnlimitedRoutedHolds` closing active non-offline Unlimited holds (`status = 'active' AND unlimited_applied = 1 AND offline = 0 AND created_at < ?`) older than `25m` on a `2m` sweep interval (paired with the gateway `20m` Unlimited request budget cap; paid/prepaid and `offline = 1` Unlimited holds stay on the `3h` reaper). Reuses existing partial index `idx_routed_holds_active_created` with zero new DDL. **Rollout/rollback:** enabled by default (`MALIBU_UNLIMITED_HOLD_REAPER_ENABLED`); deploy **gateway before coordinator** so live 25m–60m Unlimited holds on older gateways are never reaped prematurely, or set `MALIBU_UNLIMITED_HOLD_REAPER_ENABLED=false` during a coordinator-first deploy or independent rollback (unrecognized values warn and fall back to the `3h` reaper).
- Clamps slow-lane bucket `provisional = min(provisionalUnits(ewma), incomingUnits)` when `incomingUnits > 0` (`incomingUnits == 0` retains the EWMA provisional charge) so small requests are not blocked by a large EWMA at the daily fast/slow boundary. No stale-hold exemption is added at the boundary.
- Adds closed-vocabulary internal `pace_reason` (`daily_boundary_open_hold`, `slow_lane_inflight`, `slow_lane_provisional`, `slow_lane_bucket`, `slow_lane_clock`, normalized to `unknown` on unexpected values) on `UnlimitedPaceError`, logs it on the coordinator, exposes `coordinator_unlimited_paced_refusals_total{reason}`, and includes `pace_reason` strictly on the internal coordinator-to-gateway 429 JSON (never emitted to buyer responses). No schema or `billing_compat_contract` change.

**Change log v0.6.89 (2026-12-25):** Multi-model tiered `free_access` (Phase 2, part 1/2): extends `free_access.*` with optional `models[]` (`model`, `paid_model`, `min_tier`, `global_daily_requests`) and `tiers` (`test_drive`, `entry_paid`, `pro_plus`, `entry_paid_min_deposit_credits`) while keeping legacy single-model YAML fields backwards compatible when `models` is empty. Zero values for tier caps, `entry_paid_min_deposit_credits`, and `global_daily_requests` fall back to defaults (never disabled). `POST /internal/routed-billing/admit` and `/late-admit` (whose `lateAdmitRequest` embeds `admitRequest` and returns `admitResponseFor(hold)`, already mapped to `409 late_admit_not_eligible` on `ErrRoutedLateAdmitNotEligible`; no JSON Schema files exist under `schemas/` for `/internal/routed-billing/*`) accept optional `account_verified` (bool, default `false`, fail-closed) and return optional `free_access_tier`. Additive `routed_holds` columns: `free_access_tier TEXT NOT NULL DEFAULT ''` and `free_access_model_counted INTEGER NOT NULL DEFAULT 0 CHECK(free_access_model_counted IN (0,1))` (set by both `admitFreeAccessHold` and `lateAdmitZeroBoundTx`). Legacy mode also increments `*m:<model>` intentionally so a mid-day switch to multi-model mode carries the day's usage forward instead of resetting the cap. Multi-model mode keeps `offline_eligible: false`; `test_drive` is rejected on late admit; `offline_class: unlimited` on a free model returns terminal `409 late_admit_not_eligible`. No `billing_compat_contract` change.

**Change log v0.6.88 (2026-12-25):** Appendix H.3 (new, #542): the seller of a seller-served routed request is recorded on the hold before the close (`POST /internal/seller-ledger/hold-seller`, a seller-ledger route taking the payout credential; non-POST returns `405 method_not_allowed`), and a close that names a seller must name the recorded one (`409 routed_hold_seller_mismatch`, nothing written). `routed_billing.require_seller_binding` (default `false`) also refuses a close that names a seller on a hold with no record; while it is `false`, such closes settle as before. New append-only table `routed_hold_sellers`; no backfill. Formal models `billing-settlement`, `inference-loop`, `seller-ledger`, and `unlimited-plan` notes and `golden/drift-lock.json` updated.

**Change log v0.6.87 (2026-12-25):** Prompt-cache write billing (split Part B of #546). A routed admit carrying `cache_write: true` freezes `prompt_cache_write_ppm` (`config.DefaultPromptCacheWriteMultiplierPPM` = `1_250_000`, 1.25x, or `0` when the row has no positive prompt rate; validated in `[1_000_000, 10_000_000]` when nonzero) on `routed_holds` and reserves every prompt token at `RoutedCacheWriteRate(promptRate, writePPM)` across standard, wholesale, long-context tier, balance-clamped, promo-capped, and allowance-capped bounds so gross never exceeds the bound. Close carries optional `cache_write_prompt_tokens` (clamped to `prompt - cached`, zeroed on `use_bound`), priced at `RoutedCacheWriteRate(closePromptRate, hold.PromptCacheWritePPM)`, and records `cache_write_prompt_tokens` and `prompt_cache_write_rate_per_mtok` on `routed_billing_charges` (additive columns defaulting to `0`). Late admit refuses nonzero `prompt_cache_write_ppm`; offline holds never forward breakpoints.

**Change log v0.6.86 (2026-12-25):** Appendix I.11 (`unlimited-plan`): `/internal/plans/me` also returns `trial_card_refused_utc` while the refused payment's own trial subscription is still `incomplete`, which Stripe keeps until the Checkout page ends. Before, the field appeared only once that subscription had ended. No schema or `billing_compat_contract` change.

**Change log v0.6.85 (2026-12-24):** Appendix I.11 (`unlimited-plan`): `POST /internal/plans/unlimited/checkout` answers `403 card_payments_paused` while the account's card checkouts are paused after 4 failed card payments (SPEC-052-R008). Failed first payments of a trial or plan count toward that pause; renewals, seat changes and used trial cards do not. New table `card_payment_failures`; no `billing_compat_contract` change.

**Change log v0.6.84 (2026-12-24):** Appendix I.11 (`unlimited-plan`): a card that already had the trial can be refused before it is charged. The Coordinator copies trial card fingerprints to the Stripe Radar value list `prepaid.stripe.unlimited_trial_card_list_id` (unset = off), handles `charge.failed`, and `/internal/plans/me` adds `trial_card_refused_utc`. New table `unlimited_trial_card_refusals` and columns `unlimited_trial_fingerprints.radar_list_id`, `radar_refused_list_id` and `radar_refused_ms`; no `billing_compat_contract` change.

**Change log v0.6.83 (2026-12-24):** Appendix I.11 (`unlimited-plan`): `POST /internal/plans/unlimited/cancel` follows the subscription's status as Stripe reports it at the time. A `trialing` or `active` subscription still gets `cancel_at_period_end`. A `past_due`, `unpaid`, `incomplete` or `paused` one, or an `active` one whose current-period renewal is still unpaid, is ended at once. The subscription's open invoices with nothing paid are then voided, because Stripe leaves finalized invoices open and collectible after ending a subscription. Subscription events end a subscription that is set to cancel at period end and has become delinquent. Every subscription event for an ended Unlimited subscription voids its open invoices that have nothing paid. An invoice Stripe definitively refuses to void, and open invoices beyond what one pass reads, are logged for an operator and do not fail the cancel or the event. No schema or `billing_compat_contract` change.

**Change log v0.6.82 (2026-12-24):** Appendix I.11 (`unlimited-plan`): adds `POST /internal/plans/unlimited/resume`, which turns renewal back on for a card subscription set to end at its period end. No schema or `billing_compat_contract` change.

**Change log v0.6.81 (2026-12-23):** §2.1d item 6: offline admit v2 (`routed_billing.late_admit.enabled`, still the single switch). Eligible admit answers add `offline_admit_version: 2`, `late_admit_max_credits`, `long_context_prefill_tiers` and, for the new zero-bound classes, `unlimited_offline_units` / `unlimited_input_weight_ppm` (Unlimited Plan, fast lane) or `free_access_remaining_requests` / `free_access_global_remaining` (free access); wholesale admissions are eligible. `POST /internal/routed-billing/late-admit` adds optional `offline_class` (`unlimited`, `free_access`) recording a zero-bound offline hold, eligibility judged at `offline_admitted_at` (a free request is not recorded past the day's limits); an Unlimited offline hold records usage at that time. Appendix I: an offline Unlimited hold no longer counts as an open request at admission, so offline holds never pin the account at the fast/slow boundary. Accepted: a request whose plan or perk lapsed during the outage is sealed uncharged, and the zero-bound caps are per gateway process. The gateway side is SPEC-006 v0.9.184 (landing with the gateway change).

**Change log v0.6.80 (2026-12-23):** §2.1g (new): account card blocks. An operator turns card payments off for one account (`POST /admin/accounts/card-block` and `/admin/accounts/card-unblock`); it keeps spending its balance and can still top up with crypto, while card top-ups, Unlimited card checkout, seat increases, enabling auto-recharge and editing it while on answer `403 card_payments_disabled`. New table `account_card_blocks`; no `billing_compat_contract` change.

**Change log v0.6.79 (2026-12-23):** §7.9: a card-funded credit also waits while its buyer account is on a payment hold (open or lost card dispute, early-fraud-warning freeze, owed clawback). An operator releases or voids held credits (`/admin/accounts/card-review`); a release covers the hold reasons of its time, and a decision may be partial. A hold that starts, a lost dispute and an undecided hold emit `card_hold_started`, `card_dispute_lost` and `card_hold_decision_due`. §7.10 (new): voiding a `ready` payout row releases its source credits for one later settlement; the payout runner does this by itself for a row with a held credit. Released credits settle below `settlement.min_payout_credits` too. The earnings rollup keeps its buckets on upgrade while no credit is card-funded. §11.1 gains `held_provider_credits` and `voided_provider_credits`; §11.4 gains `maturing_credits`, `usdc_maturing`, `maturing_earliest_at_utc`, `held_credits` and `usdc_held`. A settlement run uses the configuration in force when it takes the write lock. New tables `card_hold_reasons`, `card_funded_account_holds`, `card_hold_reminders`, `card_funding_decisions`, `card_dispute_releases`, `card_topup_reservations`, `ledger_payout_void_releases`. The migration is additive; existing rows are unchanged. No `billing_compat_contract` change.

**Change log v0.6.78 (2026-12-23):** §7.9 (new): settlement maturity. `settlement.min_credit_age_hours` (default 0) and `settlement.card_funded_hold_hours` (default 720) defer a provider credit to the first settlement run after its period; a Fleet prepaid hold records whether card money funds it. New view `spec022_qualified_request_credits`, column `prepaid_holds.card_funded`, tables `card_funded_request_credits` and `settlement_maturity_settings`; the admin summary gains `maturing_provider_credits`. The migration is additive; existing rows are unchanged. No `billing_compat_contract` change. The payout claim accepts a §9.5b.1 reorg-compensation row, which has no source credits.

**Change log v0.6.77 (2026-12-23):** Appendix I (`unlimited-plan` I.9): raises `UnlimitedMaxAgents` from `2` to `5` (`UnlimitedMaxConcurrentSlots = 10`, gateway `unlimitedSlotsPerAccount = 10`; per-seat price `$29`, `2` slots/seat, trial locked to `1` seat, and `unlimitedMaxPaceWaitersPerAccount = 4` unchanged). Widens `plan_fee_charges.agents` and `unlimited_subscriptions.agents` from `CHECK(agents IN (1,2))` to `CHECK(agents BETWEEN 1 AND 5)` via zero-copy `widenSchemaChecks(..., 0)` without bumping `billing_compat_floor` at startup. Adds lazy `billingCompatContractUnlimitedMultiSeat = 19` recorded inside the write transaction whenever `agents > 2` (and `<= UnlimitedMaxAgents`) is written to `plan_fee_charges` or `unlimited_subscriptions` (balance subscribe, Stripe initial/renewal/seat invoices, upsert, and status sync), and replaces the hardcoded `BETWEEN 1 AND 2` SQL predicate in `SetUnlimitedSubscriptionStatusAt` with `BETWEEN 1 AND ?` (`UnlimitedMaxAgents`).

**Change log v0.6.76 (2026-12-23):** Updates Appendix I.11 Google conversion uploads from the legacy Google Ads API to Google Data Manager API v1 (`POST https://datamanager.googleapis.com/v1/events:ingest`, optional `google_login_customer_id`, `google_quota_project` -> `x-goog-user-project`, and dispatch-time `google_validate_only`; `google_developer_token` is deprecated and no longer required). Legacy Google Ads v18 outbox rows (`{"conversions":[...]}`) are refused retryably (`google_legacy_payload_format`) rather than posted to Data Manager. Adds optional `google_paid_after_trial_action_id` to report only each trial subscription's first granted, unrevoked, non-trial/non-seat paid invoice (`billing.Store.IsFirstPaidPostTrialInvoice`, writer pool, ordered by `period_start_ms`, `charge_id`, `rowid`, plus `st.TrialEnd` proximity guard) using the Stripe invoice ID as `transactionId` and per-subscription outbox key `google:paid_after_trial:<subscription_id>`. `EnqueueAdConversionEvents` atomically skips canceled subscriptions and revoked charges inside `BEGIN IMMEDIATE`, and `enforceUnlimitedCancel` propagates ledger cancellation to `handleUnlimitedInvoicePaid`. All ledger, hold, settlement, and conservation invariants are unchanged.

**Change log v0.6.75 (2026-12-22):** §2.1d item 3: states the completion value of a routed with-usage close for a stream that ends before its terminal marker. It applies to every funding type. Gateway-only; no wire, schema or compat change.

**Change log v0.6.74 (2026-12-22):** §2.1f (new): account freezes. An operator (`POST /admin/accounts/freeze`, `/admin/accounts/unfreeze`) or a Stripe `radar.early_fraud_warning.created` event freezes an account: `Available()` is `0` and card payments are refused, as for an open dispute, until an operator releases it. New table `account_freezes`; no `billing_compat_contract` change.

**Change log v0.6.73 (2026-12-22):** §2.1e item 12: the media lane bills voice. New kinds `speech` (per input character), `transcription` (per second of audio) and `realtime` (per session second, in segments of 60 s) are priced by `credits_per_unit` in `billing.media_rate_card`. `media_holds` and `media_billing_charges` accept the new kinds; `billing_compat_contract` goes to `18`, recorded with the first voice hold. Item 4 gains the streaming exception: speech and realtime output is sent under an active hold, before its charge.

**Change log v0.6.72 (2026-12-22):** Extends Appendix I.11 with optional, consent-gated server-side ad conversion tracking (`prepaid.conversions`, disabled unless provider credentials are configured). Checkout stores sanitized attribution metadata (including canonical public `client_ip` from the gateway's `X-MacProvider-Buyer-IP` header and `User-Agent`, stripped and wiped when `marketing_consent` is false) keyed by `checkout_session_id` in `ad_checkout_attributions`. `checkout.session.completed` binds the exact `stripe_subscription_id` and backfills any already-granted latest invoice that is not canceled or reversed. `invoice.paid` enqueues Meta (`StartTrial`/`Purchase`), Reddit (`SignUp`/`Purchase`), and Google Ads click-conversion rows into `ad_conversion_outbox` strictly after the billing grant, subscription sync, and cancel enforcement commit, filtered by an explicit `billing_reason` allowlist (`subscription_create` or `subscription_cycle`); transient outbox errors return `503` so Stripe replays idempotently. Refunds and disputes cancel unsent outbox rows and scrub stored payloads. All ledger, hold, settlement, and conservation invariants are unchanged.

**Change log v0.6.71 (2026-12-21):** Appendix I.15 (`unlimited-plan`): exempts genuine upstream-fault `UseBound` closes from Unlimited fair-use accounting, adds optional `use_bound_observed` (sent only for Unlimited holds with `400 invalid_request_body` fallback on older coordinators, journaled as `routed_use_bound_observed`), preserves `unlimited_pace.ewma_units` on `UseBound` closes, uses close-specific `promptTokenUseBoundCloseWeights` with `routedTextMetrics` (including `thinking_blocks` and `reasoning_details`), canonicalizes dynamic upstream-fault outcomes via `routedUpstreamFaultOutcome`, separates client disconnects/byte caps/`stream_output_exceeded` from upstream faults, and checks both adapters before downstream write errors. Non-Unlimited holds unchanged. No `schemas/` JSON schema covers `/internal/routed-billing/close` or the settlement journal record. No schema change and no compat floor.

**Change log v0.6.70 (2026-12-21):** §5.6.3 (new): member tiers price pay-as-you-go for depositors. An account's tier (`starter` $9, `builder` $19, `pro` $49, `max` $149) follows from its paid deposits credited in the last 30 days; a reached tier stays active 30 days and never drops early except when a card refund or open/lost dispute removes the deposit that reached it. While a tier is active, the models in the operator's `member_tiers.models` bill at the live pay-as-you-go rate less `member_tiers.discount_bps[tier]` on prompt, cache-hit (preserving explicit `0` cache-hit rates on the fleet lane; routed lanes still apply `effectiveRoutedCacheRate`) and completion rates (`applyMemberPricing`, fleet hot path, fleet reconciler `recovery.go`, and routed lanes), never above pay-as-you-go; a legacy Malibu Plans subscription keeps the lower of its fixed wholesale rate and the member rate per token class until it ends. `ApplyStripeDisputeClosed` now settles `warning_closed` inquiries as `won` (no funds debited, unknown statuses still fail closed to `lost`); additive `prepaid_stripe_payments.refund_deferred_credits` tracks refund slices covered by open/lost disputes so a later `won`/`warning_closed` absorbs them without double-restoring credits or wiping owed clawback, `ApplyStripeDisputeCreated` caps overlapping disputes against `credited - net_refunded - other_disputed`, and `dispute_frozen` stays `1` while any `open` or `lost` dispute exists on the account. `ledger_request_credits` gains additive provenance columns (`member_pricing_applied`, `prompt_cache_hit_rate_per_mtok`, `prefill_multiplier_ppm`) so `RecoverLedger` and verified-receipt enforce sync (`settlement_receipts.go`, including `ceiling_restatement.go`) validate existing member/legacy-priced fleet rows deterministically against the snapshot's scaled base PAYG rates and persisted `prefill_multiplier_ppm` (requiring non-NULL, non-zero cache rate when base cache rate > 0) instead of live SIGHUP config, mutable `prompt_tokens`, or mutable refund/dispute state. `ApplyStripeDisputeClosed` reverses eligible `stripe_dispute` promo clawbacks before netting won restorations (or available unspent balance when `restore == 0`) against already-settled `clawback_owed_credits`; append-only `promo_dispute_clawback_settlements` marks `stripe_dispute` promo clawbacks settled once a dispute is lost or no open disputes remain on that `payment_intent_id`, and both `CreditStripeDeposit` and `ApplyStripeDisputeClosed` exclude unsettled tentative shortfalls and promo clawbacks via `openDisputeTentativeOwedTx`, preventing real-cash loss, settled-debt over-shielding, and order-dependent deadlocks across multi-dispute and promo-clawback flows. New top-level `member_tiers` config (`enabled`, default `false`; SIGHUP-reloadable). While enabled, `POST /internal/plans/subscribe` refuses deposit-plan tiers with `410 plans_replaced_by_member_tiers` (Unlimited unaffected), `GET /internal/plans/catalog` adds `member_tiers`, and `GET /internal/plans/me` adds `member`. Tiers are computed from `prepaid_payments`, filtered by `closed_at_utc` (bounded below by 61d lookback and above by `now + 1s`) and ordered by `closed_at_utc` through partial index `idx_prepaid_payments_account_credited_closed (account_id, closed_at_utc) WHERE status = 'credited' AND closed_at_utc IS NOT NULL`, with unconditional `idx_prepaid_stripe_disputes_acct_pi_status (account_id, payment_intent_id, status)`. Member-priced charges keep `wholesale_applied = 1`, so they accrue no affiliate commission and are not offline-admit eligible. A tier is reached at every deposit whose 30-day total is at or above the threshold, each restarting the 30 days; a lookup reads at most the 1,000 newest deposits. Golden `billing-settlement`, `seller-ledger` and `unlimited-plan` change notes updated; modeled transitions are unchanged.

**Change log v0.6.69 (2026-12-20):** Phase 2B Stripe PAYG Spend-to-Unlock Promo Bonuses (`billing-settlement` C4):
- **Opt-in `stripe_card` rail & lazy compat contract 17:** `payg_topup` promos default to crypto rails (`base_usdc,tron_trc20`); `stripe_card` is opt-in only via explicit `allowed_rails`. Adds `pending_promo_grants`, append-only `promo_credit_clawbacks`, and append-only `promo_credit_clawback_reversals` (with no-update/no-delete triggers on both append-only tables) and `billingCompatContractStripePaygPromos = 17` (recorded lazily on the first `pending_promo_grants` or `promo_credit_clawbacks` insert).
- **Dual-webhook idempotent booking & card fingerprint capture:** `POST /internal/prepaid/stripe/checkout` accepts optional `promo_code` and SHA-256-scoped `Idempotency-Key` (`payg_checkout:<hex32>`), validates via `ValidatePaygPromo` (counting reserved Stripe PAYG grants, never applying Stripe Checkout coupons), and stamps `promo_code` on both Checkout Session and PaymentIntent metadata. `payment_intent.succeeded` calls `RetrievePaymentMethodCard` when `payment_method` is non-empty to capture `card.fingerprint` (returning `503` on lookup error when a promo is present) and calls `recordAccountCardFingerprintTx` on all Stripe PAYG payments. Both `checkout.session.completed` and `payment_intent.succeeded` invoke `bookStripePaygPromoTx` (checkout only, never `auto_recharge`), booking (snapshotting promo terms and real prior-purchase/metered-spend baseline even on `AlreadyCredited`) or backfilling `card_fingerprint`/`checkout_session_id` while preventing `card_fingerprint_limit` rejections from self-poisoning earlier grants and deterministically tie-breaking simultaneous dual-account races.
- **Spend-to-Unlock + 24h hold & clawback backstop:** `UnlockPendingStripePromoGrants` rotates deferred (unspent/blocked/errored) rows behind `next_check_at_utc` (no head-of-line starvation), requires cumulative metered paid spend (excluding promo and balance-funded Unlimited Plan fees) minus spend overlapping other granted deposits `>= deposit_credits`, `!bal.StripeBlocked()`, zero refunds/disputes, non-empty `card_fingerprint`, active promo, and fingerprint cap. Unlocks grant via `grantPromoCreditsTx`, flip `promo_redemptions` to `'redeemed'`, mark `affiliate_attributions.first_deposit_bonus_granted = 1` (D5 cross-rail non-stacking), and apply vanity partner attribution for organic first-purchase accounts. `ApplyStripeRefund` voids `'pending'` grants on any refund and claws back `'granted'` bonuses conservation-safely using snapshotted terms (net of `promo_credit_clawback_reversals`, respecting active `promo_credit_holds`; 100% clawback if net deposit drops below `min_deposit_credits`, proportional excess otherwise, charging already-spent excess to `clawback_owed_credits`). `ApplyStripeDisputeCreated` voids/claws back; `ApplyStripeDisputeClosed` (`won` or `warning_closed`) restores pending or clawed-back bonuses (handling multiple disputes and partial refunds when net deposit `>= min_deposit_credits`) by appending `promo_credit_clawback_reversals`.
- **Admin report & active API:** `GET /internal/promos/active` returns additive `pending_grants`; `GET /admin/promos/report` adds `pending_unlock_credits` and net `clawed_back_credits` (clawbacks minus reversals). Deploy notes: drain old Coordinator colours before enabling any opt-in `stripe_card` PAYG promo.

**Change log v0.6.68 (2026-12-20):** Appendix I.14 (`unlimited-plan`): when an account's first paid Unlimited period (Stripe `monthly`/`annual` conversion or balance-funded subscribe) starts within 25 hours after an unrevoked `$1` trial, clear the trial's rolling 24h `unlimited_usage_hourly` buckets (`<= floor_hour(period_start_ms)`) and delete its `unlimited_pace` row once per trial — eagerly at grant when `now_ms >= period_start_ms`, or lazily on the first covered paid admission (and reflected read-only in `GET /internal/plans/me`, preserving buckets strictly after `floor_hour(period_start_ms)`) when minted early with `now_ms < period_start_ms` so an active trial is never reset early. In-flight or stale-reaped trial holds closing at `effective_ms >= paid.period_start_ms` still record `unlimited_usage` on the trial period but skip `unlimited_usage_hourly` and `unlimited_pace`. No schema change and no compat floor.

**Change log v0.6.67 (2026-12-20):** Phase 2A Multi-Rail PAYG Crypto Promo Bonuses (`billing-settlement` v1.10.3):
- **Fleet USDC-only C5 & offline-admit cap:** `AdmitPrepaidForKey` now admits Fleet strictly against `balance.USDCAvailable()` (`promoBound = 0`, closing promo-to-Fleet cash-out; in-flight pre-deploy Fleet promo holds continue settling via `ClosePrepaidHold`/`ChargePrepaidHolds`, and `NoFleetPromoHold` invariant asserts `fleet_promo_held == 0`). `routed_billing.go` excludes `PromoAvailable()` from `PrepaidAvailableCredits` returned to the Gateway offline-admit overdraft cap.
- **Schema & lazy compat floor 16:** Adds `billingCompatContractPaygPromos = 16` (recorded lazily only on the first PAYG promo credit grant). Widens `promo_credit_events.source` (`'promo_code'`, zero-copy via `widenSchemaChecks(..., 0)` on Phase 1 DBs; pre-`'seller_credit_convert'` DBs rebuild once to add both values), `promo_codes.kind` (`'bonus_percent'`, `'bonus_fixed'`), `promo_codes.applies_to` (`'payg_topup'`), and `promo_redemptions.status` (`'superseded_by_referral'`). Adds additive columns `promo_codes.{bonus_bps, bonus_credits, min_deposit_credits, max_bonus_credits}`, `promo_redemptions.bonus_credits`, and table `promo_crypto_claims` (`UNIQUE(account_id, rail) WHERE status='pending'`). `bonus_percent` requires `1..10000` bps and `max_bonus_credits > 0`; `bonus_fixed` requires `min_deposit_credits > 0` and `bonus_credits <= min_deposit_credits`.
- **Anchored crypto claims (`base_usdc`, `tron_trc20`):** Claims pre-validate eligibility and idempotent reuse before querying external RPCs, then anchor to `base_from_block` (`CurrentBaseBlockNumber`, requiring >= 2 Base RPCs) for `base_usdc` or `max(now.UnixMilli(), CurrentTronBlockTimestampMs)` (requiring >= 2 Tron RPCs) for `tron_trc20` (with dual-RPC `blockTimeStamp > 0` equality verification in `verifyTronTRC20Tx`). Claim expiry is clamped to `promo_codes.expires_at_utc` plus a 15-minute confirmation grace window (evaluated fail-closed, using `blockTimestampMs` on Tron). Retroactive transactions (`block <= base_from_block` or `blockTimestampMs <= tron_created_at_ms`) and below-`min_deposit_credits` deposits credit normally without awarding a bonus and leave the claim pending. `x402` (`CreditPrepaidPayment`) and legacy direct (`CreditDirectDeposit`) deposits ignore `promo_crypto_claims`.
- **D5 non-stacking & vanity attribution:** Settlement awards strictly `max(promoBonus, refBonus)` inside the deposit's `BEGIN IMMEDIATE` transaction. When `promoBonus >= refBonus`, the promo bonus is granted (`source='promo_code'`), `affiliate_attributions.first_deposit_bonus_granted` is set to `1`, and organic first-purchase accounts with `promo.PartnerCode` (and no prior `affiliate_attributions`, `partner_attributions`, or pending `unlimited_subscriptions.referral_code`) record first-touch `partner_attributions` (`source='checkout'`, skipping self-referral and cross-chain EVM/Tron wallet match). `tx:tron_trc20:%` payers are excluded from `accountVerifiedWalletsTx` matching `tx:base_hd:%` to avoid omnibus exchange false positives. When `refBonus > promoBonus`, the referral bonus is granted and the claim is marked `superseded_by_referral` without burning promo redemption caps.
- **Internal & admin APIs:** Adds `POST /internal/promos/claim`, `GET /internal/promos/active`, and `DELETE /internal/promos/claim/{claim_id}`; extends `POST /internal/promos/validate` for `applies_to="payg_topup"` (`rail`, `amount_credits`/`amount_usd`) and `POST /admin/promos` for PAYG bonus fields (gating `CouponVerifier` strictly to Stripe coupon kinds).

**Change log v0.6.66 (2026-12-20):** Phase 1 Unlimited Plan Stripe Coupons (`unlimited-plan`, `billing-settlement`): adds `promo_codes` and `promo_redemptions` tables and additive `invoice_kind`, `subtotal_cents`, `discount_cents`, and `promo_code` columns on `unlimited_subscription_invoices` (backfilled idempotently for legacy rows; lazy `billing_compat_floor` contract 15 recorded only on the first discounted invoice mint). Only whole-percent (`1%..90%`) and fixed-USD `duration=once` Stripe coupons applied on `monthly` or `annual` `subscription_create` checkouts are accepted; `$1` 24-hour trials are rejected, net invoice totals must be at least `$2.00` (`200` cents), and `$0` discounted invoices fail closed. Checkout sessions pass server-validated `discounts[0][coupon]` (never `allow_promotion_codes`), scoped `Idempotency-Key`, dynamic discounted renewal text, and bind a bounded 35-minute reservation released on `checkout.session.expired` or refused mint. Invoice minting checks active code, `first_purchase_only` (across all 5 paid-activity tables, counting `$1` trials), coupon/subtotal/discount/net match, card-fingerprint cap, and partner self-redemption, and keeps strict first-touch attribution (vanity `partner_code` sets `referral_code` only for organic accounts with no prior referrer/partner or purchase). `partners.go` and `unlimitedTrialUsedTx` now filter by `invoice_kind` instead of `amount_cents` heuristics, and partner share computes strictly on net paid `amount_cents`. Adds `/internal/promos/validate`, operator `/admin/promos*` (create/list/enable/disable/report with Stripe coupon verification), and additive `unlimited_discounts_daily` / `unlimited_discounts_summary` fields on `/admin/explorer/sales`.

**Change log v0.6.65 (2026-12-20):** Appendix I.12/I.13 (`unlimited-plan`): paced slow-lane `429`s no longer stop agent clients. Gateway: `Retry-After` on a `429 plan_slow_lane_paced` is capped at `60` (agent clients such as Claude Code give up at once on more), `X-Should-Retry: true` is added, `X-Malibu-Next-Admit-At` keeps the true time, and the pace hold rises from 2 min to `router_backend.unlimited_pace_max_wait_s` (default `210`, at most `240`, counted from the request's arrival, and cut so that headers still come within the 5 min response-header idle timeout of agent clients after the Unlimited slot wait and a 60 s first-byte allowance); a wait longer than what is left of the hold is slept to the hold's end and admitted once more before the `429`, so each client attempt covers a whole hold. Coordinator (I.13, off by default): `unlimited_plan.slow_lane_close_debit_cap_s` spreads one close's paced units into a new `unlimited_pace.deferred_units` column instead of the balance once the balance is that many seconds of half-rate refill below zero, repaid by giving the balance half the refill while it is owed; `slow_lane_deferred_max_units` (default `400_000` per seat) bounds it. Sustained throughput stays at the pace; nothing is forgiven; no compat floor.

**Change log v0.6.64 (2026-12-19):** Appendix I.11 (`unlimited-plan`): the v0.6.63 `invoice.created` charge now covers every Unlimited renewal (monthly and annual), not only the first one after a trial. The renewal (`billing_reason=subscription_cycle`) is finalized and paid once when its recurring line starts at the subscription's `current_period_start` while Stripe shows it `active`, or at its `trial_end` while it is still `trialing`, and only when Stripe would charge it itself (`collection_method=charge_automatically` on the subscription and the invoice, no `pause_collection`, `auto_advance` on); `cancel_at_period_end`, `past_due`, `unpaid`, `incomplete`, `paused` and `canceled` subscriptions, subscriptions with paused payment collection or emailed invoices, first invoices and seat (`subscription_update`) invoices keep Stripe's schedule. A paid period ends exactly at the renewal and only `invoice.paid` grants the next one, so before this change every paying subscriber lost Unlimited for Stripe's ~1 h draft period at each renewal. Idempotency, the always-`200` answer, the gateway acknowledgement and recording through `invoice.paid` are unchanged.

**Change log v0.6.63 (2026-12-19):** Appendix I.11 (`unlimited-plan`): `invoice.created` for the first renewal of an Unlimited trial subscription (`billing_reason=subscription_cycle`, metadata `mode=trial`, Stripe status `active` or `trialing`, recurring period starting at the subscription's `trial_end`, ledger row live) finalizes the draft at once (`auto_advance=true`) and attempts payment once, instead of waiting for Stripe's ~1 h draft period, so the first monthly charge lands when the 24 h trial ends. One best-effort try: every Unlimited `invoice.created` answers `200`, and the gateway acknowledges `invoice.created` (`200`, `deferred`) when the coordinator cannot be reached, because Stripe holds back automatic finalization of every invoice while `invoice.created` deliveries fail. Access is unchanged: only a paid invoice (`invoice.paid`) grants a period, so a declined or unpaid renewal leaves no Unlimited access after the trial. Other invoices, including non-trial renewals, keep Stripe's schedule. Rollout: subscribe the Stripe endpoint to `invoice.created`.

**Change log v0.6.62 (2026-12-19):** Appendix I.12 (`unlimited-plan`): optional slow-lane token bucket (`unlimited_plan.slow_lane_burst_units`, default `0` = the I.9 clock unchanged). The bucket refills at the current slow-lane pace up to the burst, each slow-lane close takes its paced units out with no floor and no 1 h forgiveness, admit reserves a provisional charge per open request (`routed_holds.unlimited_provisional_units`, a moving average of request sizes clamped to `slow_lane_provisional_min_units`/`max_units`) so `slow_lane_inflight_per_seat` may be above 1, `Retry-After` is capped by `slow_lane_max_reported_wait_s` while the debt is not, and the full-speed near-cap check uses provisional charges instead of prompt bounds. New columns `unlimited_pace.balance_units`, `updated_ms`, `ewma_units`, `mirror_next_ms`; `next_admit_ms` mirrors the bucket, so no compat floor is recorded. Gateway paced `429`s add `X-Malibu-Next-Admit-At`.

**Change log v0.6.61 (2026-12-18):** Appendix I.11: sign-in gate on every Unlimited purchase route for keyless and instant-signup accounts (`unlimited_sign_in_required`) and the buyer email on the Stripe Customer.

**Change log v0.6.60 (2026-12-18):** §2.1d item 2 (prepaid ledger running totals; no API or value change): `prepaidBalance` reads routed and media prepaid spend, and the crypto-headroom attribution (`cryptoAttributionTx`) reads credited non-Stripe deposits and affiliate and supplier attributed spend, from one `prepaid_ledger_totals` row per account instead of summing `routed_billing_charges`, `media_billing_charges`, `promo_credit_charges`, `prepaid_payments`, `affiliate_ledger` and `routed_charge_suppliers` on every paid admit and close. Each total equals the sum it replaces: AFTER triggers on the source table keep it in the same transaction as the row, except the supplier total, which `CloseRoutedHold` (the only writer of append-only `routed_charge_suppliers`) adds in its transaction. A routed or media settlement whose promo share is zero no longer writes a `promo_credit_charges` row (every reader already treats a missing row as zero promo); its USDC goes to `prepaid_ledger_totals.unlogged_usdc_credits`, which the affiliate paying-referral check adds to the logged USDC. Startup rebuilds the totals in one write transaction when any trigger of the current version is missing from its table, when `routed_charge_suppliers` has rows past the supplier watermark (written by a binary that kept no total, e.g. during a rollback), or when an operator sets `force_rebuild` in `prepaid_ledger_totals_meta`; a read-only check 10 minutes after start and then daily (15-minute timeout) logs any account whose totals differ from the sums and any missing trigger, never fatally. Routed and media `promo_credit_charges` rows can no longer be deleted. The Stripe admit path no longer reads the balance twice, and `isSelfDealingSupplierTx` gains `lower(...)` expression indexes on `account_wallet_links`, `prepaid_payments` and `prepaid_deposit_intents`. Rollback note: a binary before this version keeps reading the sums and stays correct, and the triggers keep the totals current while it runs; its supplier attributions are recounted by the rebuild at the next start of this version. Its affiliate paying-referral check does not see zero-promo USDC settled by this version. No billing compat floor is recorded, so rollback stays possible.

**Change log v0.6.59 (2026-12-18):** §2.1d item 6: a `409 routed_request_open_hold` without a `hold_id` is a counted gateway retry, quarantined at the journal retry limit (matches the gateway).

**Change log v0.6.58 (2026-12-18):** §2.1d item 6: on `409 routed_request_open_hold` from late admit the gateway now seals its offline record without closing any hold; the named open hold is closed by its owner, or by the stale-hold reaper at its bound if the owner died. Earlier text told the gateway to close the named hold with the offline request's usage.

**Change log v0.6.57 (2026-12-18):** §2.1d item 6 (routed offline admit, coordinator side; off by default): `POST /internal/routed-billing/admit` adds optional `offline_eligible` (only while `routed_billing.late_admit.enabled` is true and the account still has USDC after the hold), `prepaid_available_credits` and `key_remaining_credits` to its response; new `POST /internal/routed-billing/late-admit` records a routed request the gateway admitted while the coordinator was unreachable (`routed_billing.late_admit.enabled`, default `false`; `routed_billing.late_admit.max_credits`, default `1_000_000`), refuses any request with an open hold before any write (`409 routed_request_open_hold` naming it), refuses an Unlimited-covered request (`409 late_admit_not_eligible`; coverage is judged at replay time) and applies wholesale rates, with a per-response gateway contract; new `routed_holds.offline` and `routed_holds.offline_admitted_at` columns; new append-only `routed_overdrafts` table recording the increase of the USDC deficit an offline close causes; `POST /internal/routed-billing/close` adds optional `overdraft_credits`; an offline hold's close accrues no affiliate commission and no seller share; billing compat floor `14` on the first offline hold. Golden `billing-settlement` v1.10.0 models it. The gateway side (journal, replay, outage cap) is a later SPEC-006-R030 change.

**Change log v0.6.56 (2026-12-18):** Appendix I (`unlimited-plan` I.1): the per-seat price `UnlimitedPriceCredits` is `29_000_000` ($29); the card monthly (`2900` cents) and annual (`29000` cents, 10x monthly) prices follow it. Existing `plan_fee_charges` rows keep their stored `price_credits`, which I.8 restores and Stripe revocations use, so periods bought at the earlier price are unaffected.

**Change log v0.6.55 (2026-12-18, Related: MalibuAI/malibu-core#360):** §5.6.1 identical-overlap handoff: states which check enforces which part of the tolerance. `Config.Validate` checks only the config (same key, identical row, sole `rewards.rate_card` claimant); the native-candidate and signed-row conditions are checked by the feed validator at boot and on SIGHUP. A config-only validation is not the full guarantee. Wording only; no behaviour change.

**Change log v0.6.54 (2026-12-17):** Appendix I (`unlimited-plan` I.11): adds `POST /internal/plans/unlimited/checkout|cancel|seats|portal|activate`, the Stripe subscription webhooks (`checkout.session.completed` subscription mode, `invoice.paid`, `invoice.payment_failed`, `customer.subscription.created|updated|deleted`), subscription-scoped `charge.refunded`/`charge.dispute.created` routing, seat sibling revocation, the new-subscription cap at mint, `/internal/plans/me` `subscription_mode`/`subscription_seats`/`lane`/`daily_reset_utc`, and the `X-Malibu-Priority`/`X-Malibu-Daily-Reset-At` response headers.

**Change log v0.6.53 (2026-12-17):** Appendix I (`unlimited-plan` I.10): adds `plan_fee_charges.funding` (`balance`|`stripe_subscription`), sub/trial/invoice tables (compat `13`), card-only admit, `balance`/`stripe_subscription` exclusion, `restore_credits=0` revocations, dispute freezes, and `/internal/plans/catalog|me` sub fields.

**Change log v0.6.52 (2026-12-17, PR 1B):** Appendix I (`unlimited-plan` I.9): completes Gateway Unlimited slot pool (`2 x unlimited_agents` slots, bounded slow-lane waiter on `429 plan_slow_lane_paced` releasing general routed lease, silent `client_disconnect` return without `429`, clamped `[0, 3_600_000]` `retry_after_ms`), wires `agents` (`1..2`) on `POST /internal/plans/subscribe`, adds `max_agents` / `fair_use_units_per_day` / `slow_lane_start_units_per_hour` / `slow_lane_floor_units_per_hour` to `/internal/plans/catalog`, and clamps `unlimited_plan.go` `waitMs` pre-multiply.

**Change log v0.6.51 (2026-12-17, #334):** Appendix I (`unlimited-plan` I.9): adds Coordinator slow-lane pacing (`unlimited_pace`, `slow_lane_start_units_per_hour` default `0` so legacy daily fallback stays unchanged unless enabled, `slow_lane_floor_units_per_hour`, `slow_lane_decay_step_units`, `429 plan_slow_lane_paced` with bounded `1h` debt, near-cap burst protection when `open_count > 0`, and compat floor `12` on pace upsert).

**Change log v0.6.50 (2026-12-17, #330):** Appendix I (`unlimited-plan` I.9): preserves existing defaults (`deepseek/deepseek-v4.1-flash`, `100M/period`, `15M/day`, `25k` cached PPM) while making `unlimited_plan.model` SIGHUP-configurable and allowing `fair_use_units_per_period = 0` (new purchases/renewals lock in `unlimited_plan.model` on `plan_fee_charges.model`, active rows retain their stored model), adds 1 or 2 seats (`plan_fee_charges.agents`, `price_credits = 25_000_000 * agents`, `UnlimitedSlotsPerSeat = 2`, `COUNT(DISTINCT account_id)` for `max_active_subscribers`, `UnlimitedAgents` on routed admit), and records compat floor `12` (`billingCompatContractUnlimitedAgents`) lazily when `agents > 1` or `NormalizeModelKey(model) != NormalizeModelKey(UnlimitedModel)`. Slow-lane pacing (`unlimited_pace`), `plans/subscribe` `agents` HTTP wiring, and Gateway slots/waiter follow in subsequent PRs.

**Change log v0.6.49 (2026-12-16):** Appendix I (`unlimited-plan` v1.1.0): new I.8 Revocation. Append-only `plan_fee_revocations` (one row per revoked `plan_fee_charges` row, `UNIQUE(charge_id)`, `restore_credits` between `0` and the fee) ends a period early; revoked charges grant no entitlement, hold no `max_active_subscribers` seat and no longer count toward `paid_through`. `prepaidBalance`, the plan eligibility check and the explorer sales spend subtract restored credits from counted fees. New operator route `POST /admin/plans/unlimited/revoke`. The Stripe `charge.refunded` and lost-dispute (`charge.dispute.closed`) handlers revoke live periods when unspent balance cannot cover the refund or shortfall, restoring the unused value of their fees (whole days served stay paid) and deducting from it in the same transaction (`billing-settlement` v1.9.10). All revocation writes are gated by `unlimited_plan.revocation_enabled` (default `false`) until every Coordinator colour reads the new table; the first revocation row records billing compat floor `11`.

**Change log v0.6.48 (2026-12-16, Related: MalibuAI/malibu-core#212):** Appendix H.2 (pending, spec-first): adds atomic seller credit conversion (`POST /internal/seller-ledger/convert-credits`) moving matured, unvoided, available seller earnings into non-withdrawable buyer inference credit (`promo_credit_balances`, `source = 'seller_credit_convert'`) on the same account. Enforces matured-only hold rule (no 0-hold bypass), `423 seller_frozen` check, `(seller_account_id, idempotency_key)` uniqueness, and anti-self-dealing accounting invariants (never increases `prepaid_crypto_headroom`, never withdrawable as USDC, never accrues seller earnings or affiliate commissions). Formal model `seller-ledger` and `golden/drift-lock.json` change with the implementation PR.

**Change log v0.6.47 (2026-12-16):** Appendix I (`unlimited-plan` v1.0.2): add `unlimited_plan.fair_use_units_per_day` (default `15_000_000`, `0` disables) backed by `unlimited_usage_hourly`, tighten `fair_use_units_per_period` default to `100_000_000` and `fair_use_input_weight_ppm` default to `250_000`, include the incoming request's worst-case weighted units in admission headroom checks against both period and rolling 24-hour caps, permit SIGHUP reload of `unlimited_plan`, and expose `fair_use_units_24h`, `fair_use_units_per_day`, and `fair_use_daily_exceeded` on `GET /internal/plans/me`.

**Change log v0.6.46 (2026-12-15, Related: MalibuAI/malibu-core#268):** §2.1d item 3: `POST /internal/routed-billing/admit` accepts optional `clamp_output_tokens` and optional `hold_id` (validated `rh_` prefix, length `[19, 64]`, uniqueness enforced alongside `request_id`), and returns `max_output_tokens`. When `clamp_output_tokens` is true and the worst-case bound exceeds available budget (`RoutedFundingAuto` stake allowance when prepaid cannot cover the full unclamped request or when `overage = false`, `RoutedFundingAllowance`, or `min(bal.Available(), key remaining budget)` on `RoutedFundingPrepaid` with `bal.Available() > 0`), `AdmitRoutedHold` clamps `max_output_tokens` into `[min(requested, 64), requested]` under effective (list or wholesale) rates and recomputes `bound_credits`, `promo_bound_credits`, and `stripe_funded`, failing closed if fewer than `min(requested, 64)` output tokens fit. `POST /internal/routed-billing/close` remains strictly keyed by `hold_id`.

**Change log v0.6.45 (2026-12-15, Related: MalibuAI/malibu-core#212):** H.1 the open-track moving-up job is implemented (`PromoteSellerLevels`), run hourly by every Coordinator colour, a pass does nothing until the partner seed is applied, and each move writes a `level_change` audit row (actor `system`). Formal model `seller-ledger` v1.8.0 adds trust levels.

**Change log v0.6.44 (2026-12-15, Related: MalibuAI/malibu-core#212):** H.1 freeze, unfreeze and void are implemented, with `seller_voids` and per-earning `seller_void_allocations`, the `423 seller_frozen` checks on withdraw and submit, and the payout worker failing a queued payout frozen after it was picked up. Freeze takes the Gateway service token (open sellers only) or the operator key; unfreeze and void take only the operator key. Formal model `seller-ledger` v1.7.0.

**Change log v0.6.43 (2026-12-15, Related: MalibuAI/malibu-core#212):** H.1 tracks, levels, holds, payout caps, the one-time partner seed and the `accounts`, `config` and operator-only `track` routes are implemented; the policy lives in `seller_ledger_meta`. Freeze, void and moving up are pending. Formal model `seller-ledger` v1.6.0.

**Change log v0.6.42 (2026-12-15, Related: MalibuAI/malibu-core#212):** Appendix H.1 (pending, not implemented): a new `seller_accounts` table with an operator-set `partner` or `open` track and, for open sellers, a trust level (`new`, `established`, `trusted`); `partner` sellers keep today's zero hold, while an `open` seller's earnings mature after the hold for its level at accrual (defaults 72 h / 24 h / 0 h; `hold_hours >= 0`); 24-hour payout caps per account override, else today's default for partners and per level for open sellers (defaults $25 / $150 / $500); a `frozen` seller state that blocks payouts with `423 seller_frozen` while accrual continues; and an operator-only void of unpaid earnings per case. Driven by SPEC-056-R007 and SPEC-056-R009 (v0.4.0). The formal model `seller-ledger` changes with the code.

**Change log v0.6.41 (2026-12-14, Related: MalibuAI/malibu-core#212):** Appendix H: a seller payout wallet binds once. `POST /internal/seller-ledger/wallet` returns the stored row for the same address and refuses a different one with `409 seller_payout_wallet_locked`; changing a bound wallet is an operator action outside the API. Withdraw refuses a missing or mismatched wallet, a payout in flight and a balance under the minimum before any Base RPC call, and re-checks them in the write transaction. Formal model `seller-ledger` v1.5.0.

**Change log v0.6.40 (2026-12-14, Related: MalibuAI/malibu-core#224):** §2.1d and new Appendix I: add the Unlimited Plan, a consumed `subscription_fee` plan next to the `credit_deposit` Malibu Plans. Each paid 30-day period is one append-only `plan_fee_charges` row that `prepaidBalance` adds to `spent_credits` (`paid_credits` is never decremented), payable from available prepaid balance (Stripe card, Base USDC, or Tron USDT; promo credits and dispute-blocked accounts excluded). `POST /internal/routed-billing/admit` admits a covered `deepseek/deepseek-v4.1-flash` text request from an entitled account with `bound_credits = 0` and `unlimited_applied = 1` (no `bal.Available() > 0` requirement; Stripe dispute and clawback blocks still apply), and `POST /internal/routed-billing/close` settles it at `gross_credits = 0` while recording non-zero usage in `unlimited_usage`. `GET /internal/plans/catalog`, `GET /internal/plans/me` and `POST /internal/plans/subscribe` gain the `unlimited` fields and error codes listed in Appendix I. The state machine is proven in `golden/specs/unlimited-plan.spec.json` (new golden path `unlimited-plan`); `billing-settlement` v1.9.0 and `seller-ledger` v1.4.2 record how it touches their ledgers.

**Change log v0.6.39 (2026-12-11, Related: MalibuAI/malibu-core#64, #61):** §2.1d: extend routed billing (`routed_holds` and `routed_billing_charges`, additive columns) with fail-closed multimodal video input metering backed by a new SIGHUP-reloadable coordinator config table `billing.video_input_rate_card` (no `default` fallback; outside SPEC-023 FeedSchema-A signed `rate-card.json`). Each priced model declares one contract: `per_second` (`credits_per_second`, `max_duration_seconds`), `per_frame` (`credits_per_frame`, `max_frames`), or `visual_tokens` (`credits_per_mtok`, `max_visual_tokens`, deterministic ceiling credits). Admission freezes the video rate, enforces hard caps (`<= 3600s`, `<= 3600` frames, `<= 10_000_000` visual tokens), and holds `text_bound + video_bound` against the same joint prepaid, promo-first, stake-allowance, and per-key budget transaction. At close, estimated admission units are billed when a served request omits the direct billing unit (while zero-usage pre-dispatch errors refund in full), visual tokens reported as included in `prompt_tokens` are deducted before text-token pricing (zero double-billing), `video_credits <= video_bound_credits`, and `gross_credits <= bound_credits`. Gateway requires server-verified video metering (refusing unverified client-declared video parts fail-closed), enforces free-tier gating for demo sessions and declared D1a `$0` free SKUs before admit, preserves `usage.prompt_tokens_details.video_tokens`, emits `X-Malibu-Video-{Pricing-Mode,Billed-Units,Credits}` headers on non-streaming responses (`X-Malibu-Video-Pricing-Mode` on SSE streams, where headers commit before final settlement), and journals video close fields on `EffectRoutedClose`.

**Change log v0.6.38 (2026-12-11, Related: MalibuAI/malibu-core#66):** §2.1e item 11: the gateway serves async video on the media lane (SPEC-006-R033). A video hold is admitted for the requested seconds before the upstream create and closed from the gateway's job row: `succeeded` for all requested seconds on completion (content is served only after the confirmed charge), `failed`, `timed_out` or `cancelled` otherwise, each decided once and re-sent until confirmed. Item 10: the formal model (v1.8.4) notes that the job row stands in for the journal record of a video job.

**Change log v0.6.37 (2026-12-11, Related: MalibuAI/malibu-core#125):** §2.1e item 10: the formal model (v1.8.3) adds `media_gateway_job`, `RedriveMediaJournal` and the invariant `NoUnjournaledActiveMediaHold`: every open media hold has a gateway journal record written before its admit, and recovery closes it (SPEC-006-R032 item 5).

**Change log v0.6.36 (2026-12-11, Related: MalibuAI/malibu-core#65):** §2.1e items 7 and 9: the gateway now serves image generation on the media lane (SPEC-006-R032) and `GET /v1/media/charges`, the buyer view of media line items. An admitted image generation always runs to completion and is charged for its delivered images even if the caller disconnected; failed or timed-out jobs refund.

**Change log v0.6.35 (2026-12-11, Related: MalibuAI/malibu-core#117):** §2.1a (D1a): a wholesale statement line item is `$0` only when its wire id is a declared free SKU: it ends in `-free` and resolves through model-key normalization to a declared free model (today `meta-llama/llama-3.2-3b-instruct`, the `mlx-community/llama-3.2-3b-instruct-4bit-free` alias). Any other wire id ending in `-free` is billed as its paid model, matching how it is routed and priced. Every free id a gateway OpenRouter listing can advertise MUST be a declared free SKU.

**Change log v0.6.34 (2026-12-11, Related: MalibuAI/malibu-core#67, #62):** §2.1e (D1d): add media generation billing for image (`/v1/images/*`) and async video (`/v1/videos`) jobs. A new coordinator table `billing.media_rate_card` prices images per image by (model, size, quality) and video per second by (model, resolution, duration tier), with no `default` fallback. An isolated lane (`media_holds` and append-only `media_billing_charges`) sits behind `/internal/media-billing/{admit,close,charges}`. Admission holds the worst case (requested units x frozen unit price), promo first, against the same joint prepaid, promo, stake-allowance and per-key budget reads as the fleet and routed lanes. A succeeded job is charged its delivered units, capped at the hold. A failed, cancelled or timed-out job is refunded in full, and a stale-hold reaper refunds holds the gateway never closed. Promo `source_type` widens to `'media'` (a CHECK-text widening a contract-8 binary still reads). `billing_compat_contract` goes to `9`, recorded on the first media hold insert. `/internal/settlement/receipts` falls back to media line items as `gateway_metered` metadata. An identical admit retry (same key) returns the stored hold while it is open; a retry for a closed hold gets 409 `media_hold_settled`. A close that disagrees with the stored line item gets 409 `media_hold_settled`. Holds report `reap_after` and `rate_card_sha256`. Video tiers must not make longer jobs cheaper. A §5.6 scope note keeps the media table outside R011/R013 until a signed media feed exists.

**Change log v0.6.33 (2026-12-06, Related: #2688):** §2.1d: Add isolated routed billing (`routed_holds` and append-only `routed_billing_charges`) behind `/internal/routed-billing/admit` and `/internal/routed-billing/close`, bump `billing_compat_contract` to `8` (recorded on first routed hold insertion), include active routed holds and closed routed charges in joint `prepaidBalance` (`SPEC-052`) and `allowanceBalance` (`SPEC-050`) reads, record immutable catalog list-price rate snapshots at close without deducting `provider_credits` (`provider_share_bps = 0`, `provider_credits = 0`, `operator_credits = gross_credits`), and expose `gateway_metered` metadata on `/internal/settlement/receipts`.

**Change log v0.6.32 (2026-12-05):** §6.8: a streamed request with a
tool-selection policy (`tool_choice` none, required or named) is bounded by the
text the buyer received and by the request's output limit, instead of by the
output limit alone. The provider sends the reasoning it generated before the
held answer or calls, and the coordinator renders it to the buyer, so that
reasoning is billed as delivered text. A buffered tool-call stream without a
policy (kill switch or provider downgrade) also delivers reasoning ahead of its
calls, as the incremental stream does.

**Change log v0.6.31 (2026-12-04):** (1) D1b (§2.1c): a public buyer may prepay
from a wallet (SPEC-052). (2) §5.3 and §6.8: a reported completion is bounded by
the text the attempt generated and by the request's output limit, not by the size
of the response, so padding a response no longer raises what a provider is paid.

**Change log v0.6.30 (2026-12-04):** §5.3.1 and `SPEC-005-R014`: a valid
first-attempt cached count is creditable whenever the provider received the
request's authenticated conversation key, sticky or cache-only. Before, the next
turn of a sticky conversation whose affinity had expired was quarantined
`ambiguous_cache`, so the provider earned nothing for it. Keyless reports still
quarantine.

**Change log v0.6.29 (2026-12-04):** (1) §6.1: under SPEC-022 enforce mode the
buyer's final debit uses the §5.3 billable completion, the count the provider
credit is priced on, not the larger reported count the row keeps. A
breaker-fault row keeps its ceiling through verified-receipt re-pricing, so its
buyer owes at most the delivered completion. (2) §6.8: the
ceiling of a completed SSE stream that reports its completion no longer falls
below an honest count when the provider holds text, tool calls, or reasoning and
sends them in one event, when the coordinator buffers the stream, or when a held tool
selection sends no reasoning. A read-only production re-measurement found 13 of
233 recent streamed rows clamped, all tool calls with honest counts. The clamp
direction, `min` semantics, and `tier2.output_bytes_per_token_ceiling` are
unchanged.

**Change log v0.6.28 (2026-11-30):** §5.4 and §13 separate the code
default for `rewards.rate_card.default` (500000/1000000, used only when the
yaml omits it) from the shipped yaml row, which a market-pegged release sets
to the SPEC-023 §3.3.2 rule-8 minimum (13500/3375/27000 from release
`published-2026-11-30-openrouter-reprice`, an operator-approved market
reprice 2026-11-30). Recovery's served-alias carve-out for rows before
2026-08-05T05:21:11Z compares against the historical default 500000/1000000
those rows were billed at, not the live `default` row.

**Change log v0.6.27 (2026-11-16, Related: #2338):** §11.4 states the
`credits_by_model` sum exactly: its values sum to `total_credits` minus the
credits of payable rows that carry no model, which no key names. Text only;
no ledger, settlement, or payout change.

**Change log v0.6.26 (2026-11-16, Related: #2338):** §11.4 `GET
/providers/{provider_id}/earnings` adds `credits_by_model`: `total_credits`
split by model, over the same payable rows and in the same provider-credit
unit, so its values sum to `total_credits` and its keys are `models_served`.
Additive; every existing field is unchanged. Read-only: no ledger,
settlement, or payout change.

**Change log v0.6.25 (2026-10-18, #2029):** §11.4 `GET
/providers/{provider_id}/earnings` documents the `usdc_*` fields it already
returns and adds `payouts_enabled` (the `payout.enabled` setting) and
`last_paid_job_at_utc` (the newest payable request still in the hot ledger).
Clients MUST NOT describe unpaid USDC as having a payout path while
`payouts_enabled` is false. Read-only; no ledger, settlement, or payout change.

**Change log v0.6.24 (2026-10-15, issue #1793):** New §2.1b bounds
`request_log` to `storage.request_log_retention_days` (default 14, down from
90; it must exceed the nightly reconcile window) and keeps D1a statements
exact: rows with an account leave only through a fold into
`wholesale_usage_daily`, a request at a time, and a statement reads the folded
days and the live rows. New §7.8 rolls settled ledger detail rows up into
per-payout aggregates once their payout window is
`billing.ledger_rollup.min_settlement_cycles` (default 5) completed windows
old; payouts, earnings views, admin totals, and statements read the same
totals (SPEC-022 R-15.11).

**Change log v0.6.23 (2026-10-15, issue #1793):** The §7 settlement sweep's
run-local eligible set now matches `spec022_payable_request_credits` for a
credit whose evidence SPEC-022 R-15 retention archived before it settled: the
sweep selects it through its archived-credit tombstone, as the projection
does (SPEC-022 v0.4.5 R-15.6). Settlement of such a credit reads only ledger
rows, quarantine resolutions, and the tombstone, so its payout, sums, and
settlement link are the ones live evidence would have produced. No rate,
credit, or payout rule changes.

**Change log v0.6.22 (2026-10-14, public-repo cleanup):** Editorial, no normative change: the provider economics reference moved to docs/provider-economics.md.

**Change log v0.6.21 (2026-10-13, issue #1062):** §2.1a notes that requests
funded by a SPEC-050 MALIBU stake allowance are left off D1a wholesale
statements. Provider credits, rates, gross credits, settlement, and payout are
unchanged; SPEC-050 measures allowance spend from the ledger rows this spec
owns.

**Change log v0.6.20 (2026-10-13, issue #1793):** §4.3 drops
`idx_lrc_request(request_id)` from `ledger_request_credits`. The unique
`(request_id, attempt_n, provider_id)` key has the same leading column and
serves every lookup by `request_id`. Startup drops the index once (SPEC-022
R-15.10). No billing, settlement, or payout behavior changes.

**Change log v0.6.19 (2026-10-10):** §5.3.2 adds 64 tokens of chat-template
headroom to the ordinary chat prompt cap, matching the gateway allowance.
The bare estimate substituted for missing provider usage stays unchanged.
Relay-blind input caps remain the buyer-authorized reservation limits.

**Change log v0.6.18 (2026-10-09):** Money-path decision recorded in
`beta/DECISION_CRITERIA.md` Entry 250. (1) §5.3/§6.8: a successful
non-streaming attempt that reports its completion, and a streaming tool-call
request the provider answers with one JSON body, record the provider body
length as the completion ceiling (one byte per token); the `/16` estimate
stays for per-token SSE streaming (delivered SSE bytes) and for every attempt
with no reported completion. The clamp, its direction, `min(provider_reported,
ceiling)`, the `byte_estimated` downgrade, and
`tier2.output_bytes_per_token_ceiling` are unchanged. (2) §7.5b: the
verified-receipt re-pricing keeps the ceiling it clamped to (it was described
as clearing it), and a second sanctioned mutation is added, a one-time,
operator-triggered, audited restatement of unsettled rows clamped under the
superseded non-streaming `/16` basis, gated by the new
`billing.ceiling_restatement_enabled` flag (§13). (3) Nightly reconcile
re-prices a verified row against its stored ceiling, so a clamped or restated
row is not a mismatch.

**Change log v0.6.17 (2026-10-05, issue #1851):** Note only; no arithmetic,
ledger-owner, or formula change. The §7.5a enforce payable gate gains a second
admitted outcome, SPEC-022 `relay_blind_settled`, payable only under the
SPEC-022 R-7.9 entrypoint, basis, and profile binding. The v0.6.5 relay-blind
composition still holds for `off` and `observe`. Under `enforce`, relay-blind
work settles only through SPEC-022 R-14.

**Change log v0.6.16 (2026-10-01, issue #1816 freeze audit R1, fixer B):**
- R015 bounds config is a closed object: a missing, duplicated, unknown, or non-integer key fails config load (startup or SIGHUP), instead of silently decoding to zero. The overflow check is per maximum at the largest pool `max_context_tokens` (2^20) and `rewards.global_multiplier`; the per-request 10,000,000-token ceiling would reject rates the live catalog already uses.
- An applied SIGHUP reload replaces the one bounds snapshot that acceptance, binding, routing, listing, and status read (previously reload was recorded as applied while every reader kept the startup bounds). Existing route snapshots and ledger rows are never re-priced.

**Change log v0.6.15 (2026-10-01, issue #1816 round-1 audit fixes):**
- R015 bounds move out of the signed rate card, whose FeedSchema-A is closed (SPEC-023) and whose fleet CLI parser rejects extra keys, into coordinator config `trusted_pools.pool_model_pricing_bounds`. Unset or invalid bounds fail every pool model entry closed. The rate card and its schema are unchanged.
- Entry pricing is the formula's own three int64 rates (`prompt_rate_per_mtok`, `prompt_cache_hit_rate_per_mtok` <= prompt, `completion_rate_per_mtok`); `provider_share_bps` and `global_multiplier_ppm` come from the rate card `default` row. The formula is unchanged.

**Change log v0.6.14 (2026-10-01, issue #1816 — pool-manifest trusted pricing):**
- Registers `SPEC-005-R015`. A current signed SPEC-042-R015 pool model entry's pricing is a trusted price source only for the same pool's R011 routes. The buyer quote and reservation use it after inclusive network floor/ceiling validation; the existing units, formula, platform fee/provider share, usage bounds, finality, and no-repricing history rules are unchanged.
- Draft network floor/ceiling bounds (moved to coordinator config in v0.6.14). Missing or out-of-bounds pricing fails manifest acceptance and route reservation closed. No provider proposal, global route, or different pool may consume the price.

**Change log v0.6.13 (2026-10-03, issue #1793):** The hot-path transaction
atomically commits a compact immutable settlement-attempt-output journal row
with each provider credit. A bounded idempotent materializer maintains the
existing settlement projection. Receipt adjudication materializes matching
journal evidence on demand and defers on transient projection pressure rather
than manufacturing an evidence gap.

**Change log v0.6.12 (2026-10-02, issue #1793):** Recovery uses durable,
atomically advanced bounded progress with overlap fencing; weekly settlement
records every completed window in the settlement transaction and catches up
missed closed windows after restart. Receipt-audit drain, exact/stale stats,
and retention pruning are independently paced and indexed. Expired pending
receipt verdicts are terminalized for both pool and non-pool attempts through
the existing per-row verifier; a signed receipt already observed and queued
for bounded persistence recovery fences that missing-receipt writer until the
retry commits or exhausts.

**Change log v0.6.11 (2026-10-02, issue #1793):** The primary money database
and dedicated route-snapshot journal each own one bounded WAL checkpoint loop
on a connection separate from their writer pools. Route-snapshot
materialization cannot consume the post-credit attempt-output write budget.
Periodic receipt-audit delivery performs bounded multi-batch catch-up while
remaining subordinate to buyer traffic. Registers `SPEC-002-R003`; extends
`SPEC-005-R003` and SPEC-022-R003/R011 without changing pricing, settlement,
quarantine, or payout eligibility.

**Change log v0.6.10 (2026-09-27, issue #1768 — auto-prefix cache-hit billing):**
- §5.3.1 accepts a valid first-attempt provider `cached_prompt_tokens` report on an authenticated conversation-cache-only auto-prefix request as creditable reuse. The row keeps the cached count, applies the configured cache-hit rate, and exposes the same count in the flat buyer field. This supersedes v0.6.8's full-prompt-rate carve-out for that request class without enabling sticky routing.
- A positive non-hit report without the authenticated cache-only marker still quarantines `ambiguous_cache`; invalid values and retries retain their existing gates. Registers `SPEC-005-R014`.

**Change log v0.6.9 (2026-09-24, issue #1693 — MoneyTable-A pricing corrections without a runtime release):**
- §5.6 registers `SPEC-005-R013`: the money invariants I1–I5 for a MoneyTable-A price change. At runtime the request money table changes only through one SIGHUP that applies a verified signed `rate-card.json` together with base-yaml `rewards.rate_card` rows that match it byte-for-byte under SPEC-023 §3.3.1; the request table and the coordinator-served signed card switch in one critical section (I2); `usd_per_million_credits`, `rewards.provider_share`, and `rewards.global_multiplier` stay runtime-lane; rollback is the same transaction reversed; history is never re-priced. The operator lane that performs the change is SPEC-023-R019.
- §11.7 wholesale statements price every source row at its own rate generation (linked `config_snapshot_id`, else the snapshot in effect at `ts_utc`) instead of the current in-memory table, group by `(model, resolved rate row, global_multiplier_ppm)`, and compute aggregate gross in arbitrary precision without the per-request 10M-token cap; an int64 overflow fails the statement closed. This fixes the pre-existing re-pricing of earlier requests (a violation of §13 "config changes affect only new request-credit rows") and the pre-existing zeroing of a model-month above 10M tokens. List-price semantics (provider-reported prompt/completion at the generation's prompt/completion rates; no cache discount; no completion clamp) are made normative; they are today's behavior.
- §13.2 states the price-change propagation contract (I3): bounded only on the coordinator → gateway → one direct client path (≤ 600 s); every other cache is unbounded and the feed is informational. SPEC-006-R008 carries the gateway half.
- Formula, ledger columns, lookup order, `default` fallback, and the 90/10 split are unchanged. MoneyTable-B (§5.6) is not implemented by this revision; when it lands, R013 is re-stated against signed-feed bytes in the same PR.

**Change log v0.6.8 (2026-09-20, issue #1636 — auto-prefix cache reports):**
- §5.3.1 gate 4 carve-out: a positive `cached_prompt_tokens` on a conversation-cache-only auto-prefix request (`X-MacProvider-Internal-Conv-Cache`, no sticky key) is **cleared** and priced at the full prompt rate. It MUST NOT quarantine `ambiguous_cache` / whole-row-zero. Sticky-miss and keyless positive reports keep gate 4 quarantine. The cache-hit **discount** remains sticky-hit only. Registers `SPEC-005-R012`. Buyer-visible OpenAI nested `cached_tokens` is SPEC-024-R002 / SPEC-006-R013.

**Change log v0.6.7 (2026-09-11, issue #1484):** Per-model credits are authored from one OpenRouter snapshot (SPEC-023 §3.3.2) and published as signed `rate-card.json` (`SPEC-005-R011`). MoneyTable-A: yaml is a required byte-parity copy and `RateFor` still reads yaml. MoneyTable-B: `RateFor` reads verified signed-feed bytes; yaml `default`+globals only; missing signed feed fails closed rather than billing yaml. Formula, ledger columns, lookup **order**, and 90/10 split are unchanged. Operator reopens D3 **storage and authoring path**; arithmetic / multiplier / `default` fallback are not reopened; option C (live-fetch) stays rejected. `SPEC-005-R010` remains the D1a wholesale statement unit from v0.6.6 and is not reused. Do not promote R011 from this close.

**Change log v0.6.6 (2026-09-11, D1a wholesale partner postpaid USD statement):**
- Operator SCOPE reopen of D1 **only** as D1a: public buyers stay donation-only (no Stripe, no checkout, no cards). A named wholesale partner class MAY be billed by an operator-issued monthly postpaid USD statement from metered settled usage on paid SKUs. Free SKUs are $0 to the partner. Provider `ComputeCredits` 90% `provider_share` still accrues for free and paid SKU work.
- HTTP 402 is forbidden on live wholesale inference. Unpaid statements are an operator kill-switch, not a mid-request 402.
- Appendix G: `invoice_id` is replaced by `stripe_invoice_id`. Coordinator `wholesale_period_statements` / `wholesale_statement_id` are D1a identifiers. `buyer_invoice` and `gateway/internal/billing` remain forbidden.
- Registers `SPEC-005-R010` for the wholesale statement ledger and operator export.

**Change log v0.6.5 (SPEC-041 composition):** Relay-blind work uses the existing quota, journal, request-log, refund, finality, delivered-output, ordinary provider-earnings, payment, and payout-readiness formulas. Billable input is the lesser of reported input and its clear cap; unknown input is zero, never a ciphertext estimate. Output remains bounded by clear output cap and delivered-output rules. Durable relay context must recover to at most one settlement. The draft pilot is excluded only from positive SPEC-022 receipt/verified-work reward claims and may run only under SPEC-022 off/observe; enforce rejects before quota. No arithmetic or ledger owner changes.

**Change log v0.6.4 (2026-08-18, issue #1023 — close requirement-ID migration):**
- Accepts `SPEC-005-R001`..`SPEC-005-R009` as the exhaustive evidencable
  conformance units for this spec. `requirement_id_migration` is `complete`.
  R004–R009 stay pending until a signed journey-result promotes them. No
  formula, ledger, or payout behavior change. Do not promote from this close.

**Change log v0.6.3 (2026-08-18, issue #1023 — remaining conformance unit IDs):**
- Registers `SPEC-005-R004`..`SPEC-005-R009` in `specs/CONFORMANCE.json` as
  pending anchors for D8 failed-request accounting, settlement/payout-ready,
  multi-attempt attribution, operator endpoints, account-scope identity, and
  quarantine resolutions. No formula, ledger, or payout behavior change.
  `requirement_id_migration` remains `pending`. Do not promote.

**Change log v0.6.2 (2026-08-17, issue #614 — preliminary paid-path conformance unit IDs):**
- Registers `SPEC-005-R001`..`SPEC-005-R003` in `specs/CONFORMANCE.json` as
  pending preliminary conformance anchors for the paid buyer-path #614 slice.
  These IDs group existing normative obligation areas without changing them:
  closed-form credit arithmetic (`R001`), hot-path ledger write (`R002`), and
  crash recovery (`R003`). Remaining SPEC-005 clause migration is issue #1023.
  No formula, ledger, or payout behavior change.

## Preliminary conformance unit IDs

SPEC-005 v0.6.16 registers `SPEC-005-R001`..`SPEC-005-R015` in
`specs/CONFORMANCE.json`. R001–R003 remain the paid-path formula, hot-path,
and crash-recovery units. R004–R009 group additional existing obligation
areas without changing them. R010 is the D1a wholesale statement unit.
R011 is the v0.6.7 signed-feed money-table unit. R012 is the v0.6.8
auto-prefix cache carve-out. R013 is the v0.6.9 MoneyTable-A price-change
invariant unit:

- `SPEC-005-R001` — closed-form credit formula, units, rounding, and rate-card
  resolution (§5).
- `SPEC-005-R002` — hot-path ledger persistence of buyer debit / provider
  credit (§4, §7).
- `SPEC-005-R003` — crash recovery, WAL, and reconcile of in-flight ledger
  rows (§10).
- `SPEC-005-R004` — D8 failed-request accounting (§6).
- `SPEC-005-R005` — settlement cadence, threshold, and payout-ready
  idempotency (§7, §4.5).
- `SPEC-005-R006` — multi-attempt attribution (§8).
- `SPEC-005-R007` — operator and provider ledger endpoints (§11).
- `SPEC-005-R008` — settlement account-scope hashing / identity snapshots
  (§4.8).
- `SPEC-005-R009` — operator quarantine resolutions (§4.10, §10.5).
- `SPEC-005-R010` — D1a wholesale partner monthly USD statement ledger and
  operator export (§2.1a, §11.7).
- `SPEC-005-R011` — MoneyTable-A then MoneyTable-B: signed feed authors
  per-model rates; yaml is a parity copy until `RateFor` reads signed
  bytes (§5.6, D3 storage/authoring).
- `SPEC-005-R012` — historical v0.6.8 auto-prefix carve-out: conversation-cache
  positive reports were re-priced at the full prompt rate instead of quarantined
  (§5.3.1 gate 4); superseded for valid first-attempt reports by R014.
- `SPEC-005-R013` — MoneyTable-A price-change invariants I1–I5: runtime table
  change only via one SIGHUP applying a signed card plus byte-matching yaml
  rows, one-step publication of table and served card, runtime-lane globals,
  reversible transaction, per-generation history (§5.6, §11.7, §13.2).
- `SPEC-005-R014` — hits under an authenticated conversation key, sticky or
  cache-only, keep valid first-attempt cached tokens and earn the configured
  cache-hit rate, whatever the sticky result (§5.3.1 gate 4).
- `SPEC-005-R015` — creator-signed pool-manifest pricing as a trusted source for
  the same pool's routes only, bounded by coordinator config
  `trusted_pools.pool_model_pricing_bounds` and used by quote, reservation,
  immutable rate snapshot, and the unchanged formula (§5.7).

`requirement_id_migration` is `complete`. R004–R015 are not promoted from
this close. Signed journey-result evidence is still required before any of
those rows can become conformant.

**Change log v0.6.1 (2026-07-29, B1 — request-log TTFT/decode consumer boundary):**
- Dependency bump: SPEC-002 v1.5.2 → v1.5.6 to acknowledge
  `request_log.ttft_ms` and `request_log.decode_ms`. They are
  coordinator-observed, nullable, read-only observability fields.
  SPEC-005 MAY expose or join them for operational reconciliation, but
  MUST NOT use them in credit arithmetic, payout eligibility, quarantine
  classification, or request-log migrations.

**Change log v0.6 (2026-07-12, money-path reconciliation — runbook item 11; spec-only, reconciled to shipped code):**

v0.6 reconciles SPEC-005 to the shipped billing implementation
(`coordinator/internal/billing/formula.go`, `store.go`,
`internal/config/config.go`) — the code is the money-path source of truth and any
disagreement is a spec bug. No behavior change. Six reconciliations:

- **§4.3 — six ledger columns added** that ship but were unspecced:
  `charged_prompt_tokens`, `provider_reported_prompt_tokens`, `cached_prompt_tokens`
  (SPEC-024), `settlement_account_scope_hash`, `settlement_policy_mode`,
  `settlement_policy_version`; plus the table-level
  `CHECK(usage_source != 'null_error' OR gross_credits = 0)`.
- **§5.3 — completion clamp (runbook item 2 / audit H1).** The billable completion is
  `min(provider_reported, byte_estimate)`, and when the byte estimate is the smaller value
  on a `provider_reported` row the clamp **downgrades `usage_source` to `byte_estimated`**.
  The byte estimate is `ceil(wire_bytes/16)` (computed upstream in the buyer path); since v0.6.18
  a successful non-streaming attempt with a reported completion uses the body length instead
  (one byte per token, §6.8). The G1
  ledger probe (2026-07-11, re-confirmed 2026-07-12) measured this clamp as negligible
  (~3–5% of reported rows, ~1-token median, ~$0.001 provider / 35 d), so v0.6 **documents**
  the shipped `/16` clamp rather than reverting the divisor.
- **§5.3 — SPEC-024 prefix-cache split folded in.** Prompt billing splits into
  `uncached = prompt_tokens − cached_prompt_tokens` priced at the prompt rate plus
  `cached_prompt_tokens` priced at the prompt-cache-hit rate. **Default:** an unconfigured
  `prompt_cache_hit_credits_per_mtok` bills cached tokens at the **full prompt rate**
  (no discount) — conservative, never over-discounts (`EffectivePromptCacheHitCreditsPerMtok`).
  A `cached_prompt_tokens > prompt_tokens` (or negative) row is caught by the §5.3.1 hot-path gate as
  an `invalid_cached_prompt_tokens` **quarantine** (zero credit); the §5.3 formula bound and the DB
  CHECK are defense-in-depth backstops. Either way the row pays zero.
- **§5.3 — 10,000,000-token per-field cap.** Any of `prompt_tokens`, `cached_prompt_tokens`,
  or the billable completion exceeding `maxBillableTokens = 10_000_000`, or any
  multiply/add overflow in the numerator, yields `null_usage_error` + zero credits.
- **§5.5 (new) — model-key normalization + rate-card resolution order.** Rate lookup is
  exact key → `NormalizeModelKey` (lowercase/trim, strip a known namespace prefix, strip
  `-mxfp4-q8`/`-4bit`/`-8bit` quant suffixes, canonical `meta-llama`/`nvidia-nemotron`/
  `gpt-oss` remaps) → `default` → empty, emitting `rate_card_normalized`.
- **§13 — rate-card config key** `prompt_cache_hit_credits_per_mtok` added.

SPEC-024's billing **arithmetic** sections — §4 (ledger), §5 (rate card), §6 (formula) — are hereby
**absorbed** into SPEC-005 v0.6 as the canonical home for prefix-cache billing. SPEC-024 **retains**
the provider **wire field** `cached_prompt_tokens` (§3, SPEC-002 addendum) and the **buyer-visible**
mirror (§8, SPEC-006 addendum) — which this spec consumes/prices but does not define — plus the fraud
model (§7) and the cache-**isolation** invariant (§11–§16).

- **R1-audit additions (3-lane codex).** The byte-estimate divisor is the configurable `tier2.output_bytes_per_token_ceiling` (default 16), swept across §6.7/§6.8/§15/AC-DISCONNECT/appendix (the stale `/4` superseded; SPEC-006 §17.7 `/4` flagged as a carried cross-spec drift). Added **§5.3.1** (cache-eligibility gates + NULL⇒COALESCE(0) + the `0<=cache_hit_rate<=prompt_rate` ceiling — SPEC-024 §14 folded in). Added **§7.5a** (settlement-policy `enforce` payout gate) and **§7.5b** (the verified-receipt re-pricing exception that the prior blanket no-update rule contradicted). Reconciled the byte_estimated+nil branch, the bare-`llama-` non-remap, the `rate_card_normalized` log shape, the cache-rate snapshot provenance (rate_card_json, not a §4.3 column), the exact settlement-hash CHECK SQL, and Appendix C's six columns. Amended **SPEC-024 → v0.2.1** to hand billing ownership to this spec (bundled).
- **R2-audit additions (3-lane codex).** Completed the **§7.5b** verified-receipt exception: it also
  re-prices `ledger_operator_credits` (gross/operator/fault) and is scoped to matched, `enforce`-mode,
  verified, unsettled, non-quarantined rows with the receipt-count downward clamp and cache-snapshot
  quarantines; carved the `insert only` rule in §4.1/§4.3/§4.4/Appendix C to name that one exception.
  Added **§5.3.2** (charged-vs-provider-reported **prompt**-token bound — the money-affecting
  `min(provider_reported, coordinator_estimate)` cap analogous to the completion clamp). Specified the
  non-null-error **NULL `prompt_tokens` ⇒ COALESCE(0)** completion-only path (§5.3). Added the two
  shipped `ledger_provider_identity_snapshots` columns (`config_snapshot_id`,
  `provider_reported_prompt_tokens`, §4.8). Reconciled the `cached > prompt` classification to the
  §5.3.1 `invalid_cached_prompt_tokens` quarantine in the changelog + §4.3. Bumped the stale boundary
  labels (SPEC-004 v0.3.1→v0.3.2, SPEC-006 v0.9.1→v0.9.8) and finished the SPEC-024 §1 billing-handoff
  banner. Security lane confirmed 0 C/H/M.
- **R3-audit additions (3-lane codex).** Corrected R2 over-claims against code. **§5.3.2**:
  `provider_reported_prompt_tokens` holds the provider value **or** the coordinator
  `estimateTokens(req.raw)` substitution (not strictly "raw"); the bound is a loose `len(req.raw)/4`
  heuristic (caps gross over-reporting, leaves slack; NULL-bound legacy rows unbounded) — the absolute
  "cannot over-charge" claim removed. **§5.3.1**: disclosed that cache **under**-reporting is
  undetectable (full-rate billing, provider-favorable) and stated the fallback quarantine-preservation
  invariant with the shipped fallback code gap flagged as a carried money-path follow-up. **§7.5b**:
  cached count is read from the existing ledger row (receipt has no cached field), added the
  clamp-below-cached `invalid_cached_prompt_tokens` quarantine branch, and the `settled = 0` **AND**
  `settlement_id IS NULL` guard; carved a one-time additive-migration backfill exception. **D7**:
  clarified quarantine is a reviewable hold, not a final zero-credit. **AC-D3**: cache-hit rate lives
  in the config snapshot, not the credit row. Added **AC-PROMPT-BOUND**. Reconciled the SPEC-024
  handoff to §4–§6 only (wire §3 + buyer-mirror §8 retained by SPEC-024); swept stale SPEC-006 v0.9.1
  pins to v0.9.8; reconciled `ledger_config_snapshots` immutability to by-convention (no shipped
  `UNIQUE(config_hash)`). §5.3 breaker-before-null precedence made explicit.
- **R4-audit corrections (3-lane codex).** All three lanes converged on the **D7 clarification**: R3's
  claim that operator force-credit "restores the legitimate prompt/completion credit" is **false** —
  cache quarantine permanently zeroes credits, force-credit re-admits the row **as-is** (no recompute;
  only §7.5b re-prices), so a force-credited cache-quarantine row pays zero. Retracted the claim;
  reframed the D7 reconciliation on the *unverifiable-report* basis (ambiguous_cache fires only on a
  provider report inconsistent with the coordinator route view) and carried the "zero the cache
  discount vs the whole row" question as an open money-path decision. Fixed the **§4.8**
  identity-snapshot `provider_reported_prompt_tokens` meaning (still said "raw"; now reported-or-
  substituted, matching §4.3) and extended **AC-PROMPT-BOUND** to assert the identity-snapshot mirror.
  Code lane confirmed §5.3.2 provenance/bound, §5.3.1 disclosures, §7.5b, breaker precedence, and
  schema fidelity all PASS.
- **R5-audit corrections (3-lane codex).** Tightened the R4 D7 rewrite, which was still imprecise on
  quarantine mechanics. Corrected two over-broad claims against code: (1) "both ledger tables" — the
  **hot-path** quarantine writes only `ledger_request_credits` and creates **no** operator-credit row
  (only the receipt-time path zeroes both); (2) the universal "cache-quarantine pays zero" — the
  **recovery** path (`recovery.go` flag-only UPDATE) leaves stored credits **intact**, so a pre-credited
  row cache-quarantined by recovery **retains its non-zero credits**. §2.7 now documents all **three**
  quarantine paths with their distinct credit effects, states §7.5b re-pricing skips `quarantined=1`
  rows (cannot restore), and reframes the D7 reconciliation on SPEC-024's **legitimate-but-non-creditable
  reuse** basis (not "dishonest/inconsistent report"). Reconciled SPEC-024's stale "simply withholds the
  discount" / "priced as if cached=0" language (§2/§7/§14) to the shipped whole-row quarantine. Added
  **AC-CACHE-QUARANTINE-CREDIT-EFFECT** and a force-credit-no-recompute assertion to **AC-Q055**.
- **R6-audit corrections (3-lane codex).** All three lanes converged on the completeness of the §2.7
  quarantine taxonomy: the **recovery** path has **two** subpaths, not one — flag-only (row exists,
  credits retained) **and** `insertQuarantineTx` (no row exists → inserts a NEW zero-credit,
  no-operator-row shape like the hot path). §2.7 + AC-CACHE-QUARANTINE-CREDIT-EFFECT now cover all
  **four** write shapes. Architect additionally flagged that SPEC-024 §3 (canonical, non-superseded)
  states an absolute "quarantine MUST zero payable credits" invariant that the recovery **flag-only**
  path does not enforce — reconciled by keeping §3 as the intended invariant and documenting the
  recovery flag-only retention as a **shipped deviation** (carried code follow-up: recovery flag-only
  should zero stored credits), with a cross-referenced caveat in SPEC-024 §3 and the fixed AC-CI-5
  wording. Non-§2.7 checks (clamps, caps, cache ceiling, rate resolution, snapshot immutability) PASS.
- **R7-audit corrections (3-lane codex).** All lanes confirmed the four-shape taxonomy **complete and
  accurate** ("no fifth cache-quarantine credit mutation"); residual fixes were text-consistency and one
  adjacent path: (1) the SPEC-024 §3 deviation caveat now applies to **both** quarantine bullets
  (`ambiguous_cache` + `invalid_cached_prompt_tokens`) as a shared paragraph (recovery flag-only touches
  both); (2) **AC-CI-5** de-conflicted — the **retry** case is NOT quarantined (nulled + full prompt
  rate), distinct from the non-hit/range quarantine cases; (3) **§5.3** now notes the out-of-range
  `null_usage_error` classification is the **formula/hot-path** behavior, while **recovery** reconciles
  the same out-of-range prompt/completion as an **`invalid_usage_tokens`** quarantine sharing the §2.7
  two-subpath structure (flag-only retains / insert zeroes); §2.7 cross-references it. **Carried code
  follow-up (LOW):** the shipped `internal/billing` tests assert the four AC shapes only partially (hot
  path/recovery-insert check gross but not all rates/provider credits; no test asserts recovery flag-only
  credit retention; AC-Q055 doesn't snapshot unchanged credits) — a test-hardening task, not a spec gap.
- **R8-audit corrections (3-lane codex).** Core (four shapes, §3 caveat, AC-CI-5) confirmed PASS by all
  lanes. Refined the R7 `invalid_usage_tokens` note against code: (1) **completion carve-out** (code +
  security + architect) — an out-of-range **completion** is `invalid_usage_tokens` only when there is **no
  valid in-range estimate**; with a clampable in-range estimate the completion is priced at the estimate
  (mirrors the §5.3 clamp), NOT quarantined (`invalidRecoveryCompletion`); prompt/estimate out-of-range
  and completion `<0` still always quarantine. (2) **recovery cache-snapshot strictness** (code) — a
  positive first-attempt cache row requires the identity snapshot's **exact `config_snapshot_id`** and
  quarantines **`missing_cache_config_snapshot`** if absent (does not fall back to the §10.2 timestamp
  lookup); documented in §10.2. (3) **force-credit is not reason-gated** (security) — shipped §11.6.1
  accepts any `quarantined=1` row regardless of reason, so §2.4's "integrity reasons MUST stay
  quarantined" is operator policy, not code-enforced; reconciled at §2.4 + §11.6.1, carried a
  reason-allowlist policy follow-up. **Carried LOW (security):** the recovery orphan pass can display an
  earlier `missing_request_log` reason instead of `invalid_usage_tokens` (COALESCE preserves the first
  reason) — money stays quarantined, only the operator-visible reason can mislead; a diagnostic follow-up.
- **R9-audit corrections (3-lane codex).** All three lanes flagged that two R8 fixes had landed **only in
  the changelog**, not the normative text — a concurrent audit lane running in the worktree had reverted
  those two working-tree edits before the R8 commit. Both are now applied to the normative sections (and
  the extra locations that repeat the same claims): (1) the **completion carve-out** — a >10M completion
  with a valid in-range estimate is clamped, not quarantined — now in the **§5.3** recovery note, **§2.7**
  intro, and the **§5.4** 10M example; (2) the **recovery cache-snapshot strictness** (exact
  `config_snapshot_id`, `missing_cache_config_snapshot`, no timestamp fallback for positive first-attempt
  cache rows) now in **§10.2** and **§10.4**. Also fixed a stale **§11.6.1** cross-reference ("§2.4" →
  the v0.3.3 "Quarantine rule narrowing" changelog) and softened the overstated "monotonic-quarantine
  **schema** invariant" to application-enforced (the schema CHECK only constrains `quarantined IN (0,1)`,
  not the transition). Process fix: never edit this worktree while an audit lane is running in it.
- **R10-audit corrections (3-lane codex).** Architect lane **PASSED 0 C/H/M**; the completion carve-out
  confirmed normative by all lanes. Corrected the **snapshot-selection precedence** (code + security): my
  R9 wording said non-cache recovery rows use timestamp-qualified selection, but code uses the **exact
  identity-linked `config_snapshot_id` for EVERY row when present** — the timestamp-qualified latest
  snapshot is only the **fallback when that id is absent**, and a positive first-attempt cache row
  quarantines `missing_cache_config_snapshot` instead of falling back. Fixed in **§4.7**, **§10.2**, and
  **§10.4**. LOW fixes: **§4.1** now lists `updated_at_utc` among recovery-updatable columns (matches
  §2.7/§4.3); the remaining "monotonic-quarantine **schema** invariant" in normative **§4.10** softened to
  application-enforced.
- **R11-audit corrections (3-lane codex).** The R10 identity-first fix added correct new paragraphs but
  left **two stale timestamp-primary sentences** that now self-contradicted them (architect HIGH; code +
  security MED): §4.7's immutability rationale ("Recovery selects a snapshot by `effective_at_utc`
  ordering") and §10.2's original "Recovery rows use the latest ... `effective_at_utc`" line — both
  removed/corrected to the identity-first precedence. LOW: softened §4.7's absolute "never UPDATEs"
  snapshot-immutability wording to allow the startup `effective_at_utc` **format normalization**
  (semantic-preserving, never a priced-value change); annotated the two non-normative stale copies
  (`GOAL_SPEC_005_IMPL.md`, `BUILD_SPEC_005_IMPL_PROMPT.md`) with a v0.6 supersession pointer rather than
  rewriting the historical stubs.

**Change log v0.5 (2026-07-08, issue #253 — force-credit + pre-payout hold + corrective resolution):**

v0.5 lands the force-credit arm that v0.4 deliberately deferred.
The new surface is intentionally coupled to a pre-payout hold so an
operator mistake can be corrected before SPEC-016 consumes a
`ledger_payout_ready` row for real-money payout.

- **New force-credit endpoint (§11.6.1).**
  `POST /admin/ledger/quarantine/{request_credit_id}/force-credit`
  uses the same operator-key, JSON validation, rate-limit bucket,
  same-transaction audit, and route-layer invisibility posture as
  force-void. It emits `ledger_quarantine_force_credit`.
- **Pre-payout hold.** A successful force-credit writes
  `force_credit_matures_at_utc = created_at_utc +
  billing.force_credit_settlement_hold_seconds`. The default is
  86400 seconds (24h). Until that timestamp has elapsed, the
  quarantined row remains excluded from `spec022_payable_request_credits`
  and therefore cannot enter §7 settlement or SPEC-016 payout.
- **Persisted correction deadline.** Every resolution row also writes
  `correction_deadline_at_utc`. Corrective eligibility is evaluated
  against that persisted deadline, not against a later hot-reloaded
  hold value.
- **UNIQUE relaxation and latest-row projection (§4.10).**
  `UNIQUE(request_credit_id)` is removed. Resolution rows are
  append-only history. Readers that need the current state MUST use
  the latest row by `(created_at_utc DESC, id DESC)`.
- **Corrective-resolution rule.** The handler permits at most one
  opposite-kind corrective resolution during the hold window
  (`force_credit -> force_void` before `force_credit_matures_at_utc`,
  or `force_void -> force_credit` before the prior row's persisted
  `correction_deadline_at_utc`).
  Same-kind repeats and third resolutions return HTTP 409
  `already_resolved`; corrections after the window return HTTP 409
  `resolution_locked`.
- **Settlement snapshot ordering (§7).** The settlement sweep MUST
  acquire a SQLite `BEGIN IMMEDIATE` transaction before computing the
  payable-row snapshot, and MUST materialize one fixed eligible source
  set before inserting or updating `ledger_payout_ready`. Force-credit
  maturity and corrective mutations cannot interleave with
  payout-ready materialization or mutate the already-computed source
  set.
- **Existing payout-ready interaction.** If a force-credit matures
  after a prior settlement window has already produced a
  `ledger_payout_ready` row, the row MUST NOT mutate that old payout.
  It rolls forward as an unsettled payable row and can be captured by
  the next settlement sweep whose `window_end_utc` is after the row's
  original `ts_utc`.
- **First-class open-quarantine list.**
  `GET /admin/ledger/quarantine?status=open` returns unresolved
  quarantined rows. A row with any resolution history is no longer
  "open"; held force-credit rows are resolved-but-not-yet-payable.
- **SPEC-007 explorer projection.** Explorer-style reads MUST separate
  current state from history after UNIQUE relaxation: the current
  resolution is the latest row; full history is an ordered collection.
- **Acceptance.** AC-Q040 and AC-Q043 are updated for history-capable
  resolution rows; AC-Q055 now verifies held force-credit exclusion
  and post-maturity payable inclusion.

**Change log v0.4 (2026-06-29, issue #169 — manual quarantine VOID admin surface, partial §OQ-5 close; force-credit + pre-payout hold deferred to v0.5):**

**Scope cut after R1+R2+R3 codex audit.** The three rounds of
audit converged on a fundamental issue: `force-credit` is unsafe
in v0.4 without a pre-payout hold primitive, because SPEC-016 USDC
payout is a real-money path that consumes `ledger_payout_ready`
rows; any mistaken `force_credit` flows to chain payout within one
settlement window. v0.4 therefore ships ONLY the `force-void`
endpoint — voiding a quarantined row never produces money-out.
Force-credit and the pre-payout hold ship together in v0.5 as a
coordinated design (issue to be filed); v0.5 also lifts the
UNIQUE constraint to allow a corrective resolution within the hold
window. §OQ-5 is PARTIALLY closed by v0.4 (the operational
need to clear false-positive quarantines from the open count is
satisfied); the full close moves to v0.5.

- **New table `ledger_quarantine_resolutions` (§4.10).** Records the
  operator-issued force-void decision for a quarantined
  `ledger_request_credits` row. The base row's `quarantined=1` marker
  remains immutable (preserves the v0.3.3 monotonic-quarantine
  invariant; operators MUST NOT execute direct `UPDATE` on the base
  row). One resolution per quarantined row, terminal, via
  `UNIQUE(request_credit_id)`. The `resolution_kind` enum reserves
  `force_credit` as a value but v0.4 IMPL MUST reject INSERTs with
  that value (CHECK constraint) — v0.5 will lift the constraint.
- **One new admin endpoint (§11.6).** `POST /admin/ledger/quarantine/{request_credit_id}/force-void`.
  Gated behind the operator key (same posture as the existing
  `/admin/ledger/*` GETs per §11). Body carries the operator-supplied
  reason string (1..500 chars; v0.4 §11.6.4 validation rules).
  Idempotent at the row level: any second POST returns HTTP 409 with
  the existing resolution row in the response body. v0.4 does NOT
  support resolution flips or amendments. Schema immutability of the
  resolution makes the audit trail unambiguous.
- **Aggregation queries narrowed (§11.1 / §11.2 / §11.3).** v0.4's
  force-void does NOT add a row to the payable set — the
  pre-v0.4 `quarantined=0` filter remains correct for
  `total_provider_credits` / `total_operator_credits` /
  `provider_gross_credits`. What v0.4 narrows is the
  `quarantined_count` reader (§11.1 / §11.2 / §11.3): it MUST now
  use the `OPEN_PREDICATE` (§11.6.5) which excludes force-voided
  rows. Force-voided rows are a third state — present in the base
  table with `quarantined=1`, present in
  `ledger_quarantine_resolutions` with `resolution_kind='force_void'`,
  but counted as neither payable nor open.
- **Two new audit-log event types (§16.5 + §11.6.4).**
  `ledger_quarantine_force_void` is written to the existing
  `audit_log` table on every successful 200 from §11.6.1, severity
  WARN. `billing_config_flag_changed` is written on every
  hot-reload-acknowledged change to
  `billing.quarantine_resolution_force_void_enabled`, severity
  WARN. Both go through the billing store's `*sql.Tx` (not
  `audit.Store.Insert`) to share atomicity with the operational
  write. v0.4 reserves the `ledger_quarantine_force_credit`
  event-type name for v0.5; v0.4 IMPL MUST NOT emit it.
- **SPEC-007 explorer surface (§11.6.5).** The quarantined-row
  detail view (SPEC-007 explorer) is amended to LEFT JOIN
  `ledger_quarantine_resolutions` and surface the resolution kind
  / operator / reason / timestamp when present. v0.4 does NOT
  mandate a "Resolve" UI button; UI scope is owned by the operator
  portal repo. The single POST endpoint is the normative interface;
  any UI surface composes on top of it.
- **§OQ-5 partially resolved.** v0.4 closes the void-arm of §OQ-5
  ("Manual quarantine resolution"); the credit-arm moves to v0.5
  along with the pre-payout hold primitive. Pointer:
  `docs/OPEN_QUESTIONS.md` row `SPEC-005/OQ-5` — flip to PARTIAL
  with issue #169 (void-arm landed) / v0.5 tracking issue
  (credit-arm pending).
- **Acceptance.** AC block (§18 AC-Q040, Q042–Q045, Q047–Q051,
  Q053, Q055) covers: schema (table shape, UNIQUE, CHECK
  including the v0.4 `resolution_kind IN ('force_void')` carve-
  out), force-void happy path (Q042), idempotent UNIQUE conflict
  (Q043), exhaustive validation matrix including Unicode bidi /
  zero-width / default-ignorable (Q044), reader-side narrowing
  (Q045 — `OPEN_PREDICATE` excludes voided rows), same-transaction
  audit atomicity (Q047), method enforcement (Q048), 64-thread
  concurrent UNIQUE-conflict mapping (Q049), SPEC-007 explorer
  alias visibility (Q050), reconcile `rows_force_resolved_in_range`
  field (Q051 — `delta_gross_credits` unchanged because force-void
  doesn't shift the payable sum), route-layer config-flag gate
  with config-flip audit event (Q053), v0.4 force-credit schema-
  level rejection (Q055).
- **Audit-round summary.** R1 / R2 / R3 three-lane codex audit
  (see `specs/SPEC-005-v0-4-r1-audit.md` for the R1→R2 narrative)
  converged on the structural finding that force-credit is unsafe
  in v0.4 without the v0.5 pre-payout hold primitive. v0.4 cuts
  force-credit to ship a smaller, safer surface: force-void only,
  route-layer-gated, with the immutable-resolution UNIQUE
  constraint preserved. v0.5 will land force-credit + pre-payout
  hold + UNIQUE-relaxation for corrective resolutions together as
  one coordinated design (separate tracking issue to be filed).
- **Deferred to v0.5:** force-credit endpoint, pre-payout hold
  (~24h default delay between resolution commit and §7 sweep
  eligibility), corrective-resolution rule (lifting UNIQUE during
  hold), SPEC-016 USDC payout interaction text, settlement-sweep
  snapshot ordering, existing-payout-ready interaction, mistaken-
  resolution operator runbook, first-class
  `GET /admin/ledger/quarantine?status=open` list endpoint,
  **SPEC-007 explorer current-vs-history projection** (the v0.4
  LEFT JOIN in §11.6.5 projects exactly one resolution row per
  base row because of the v0.4 UNIQUE constraint; v0.5's UNIQUE
  relaxation turns the join into one-to-many, so v0.5 MUST define
  whether the explorer surfaces the latest resolution, the entire
  history, or both via separate columns). All become coherent
  once the v0.5 hold primitive exists.

**Change log v0.3.3 (2026-06-29, issue #168 — SPEC-002 v1.5.2 monotonic `attempt_n` adoption, closes §OQ-1):**
- Dependency bump: SPEC-002 v1.5.1 → v1.5.2 to absorb the new
  `request_log.attempt_n` column (zero-based monotonic ordinal
  populated at INSERT time by the writer, scoped to
  `(account_id, request_id)` under SQLite `IS`).
- **Row-mapping rule promotion.** §8.2 / §10.4 / §15.2 attempt-
  ordinal derivation MUST prefer `request_log.attempt_n` exact match
  when non-NULL. When NULL (legacy pre-SPEC-002-v1.5.2 row OR
  rollback window), the derivation falls back to the v0.3.1 id-ASC
  arithmetic within the same `(account_id, request_id)` group under
  SQLite `IS` clustering. Both paths produce byte-identical ordinals
  because the writer's INSERT-time COUNT and the fallback's read-time
  COUNT compute the same value over the same row set; v0.3.3 just
  persists it.
- **Quarantine rule narrowing.** v0.3.1's "row 3+ MUST be quarantined
  until SPEC-002 gains monotonic `attempt_n`" rule is satisfied as of
  SPEC-002 v1.5.2 — both via the persisted `attempt_n` column AND via
  the byte-identical id-ASC fallback derivation. Row 3+ in BOTH the
  v1.5.2 write path and the legacy NULL-`attempt_n` fallback path
  receives a stable `attempt_n=2, 3, ...` ordinal and is credited
  normally on a fresh reconciliation pass.

  The only remaining steady-state quarantine class is `attempt_n=1`
  with `retried=0` — legitimate retry without an explicit `retried`
  marker. Cannot be safely distinguished from a buggy duplicate
  insert; quarantined for operator review per §OQ-5 (issue #169).
- **Pre-existing quarantine rows are immutable.** Quarantine rows
  written under the v0.3.1 row-3+ rule BEFORE the SPEC-005 v0.3.3
  IMPL deploy remain in their existing quarantined=1 state. The
  ledger schema constrains `quarantined` to a `0 → 1` monotonic
  transition; SPEC-005 v0.3.3 does NOT introduce an unquarantine
  flow. **Operator action is required to resolve these legacy
  quarantines** — the SPEC-005 §OQ-5 force-credit / force-void admin
  surface (issue #169) is the natural counterpart. v0.3.3 closes the
  quarantine **CREATION** class for row 3+; resolution of pre-existing
  quarantines is out of scope and tracked in #169. **Operators MUST
  NOT execute direct `UPDATE ledger_request_credits SET quarantined=0`
  SQL** — that violates the monotonic-quarantine invariant
  (application-enforced: the schema CHECK only constrains `quarantined
  IN (0,1)`, not the 0→1-only transition, so a direct `SET quarantined=0`
  is not DB-blocked and would immediately re-enter the payable
  projection), bypasses the §OQ-5 audit-log requirement, and risks crediting a row
  that was legitimately quarantined for a non-row-3+ reason. The
  current quarantine reason strings (per `internal/billing/recovery.go`
  and `internal/billing/settlement.go`) include: `ambiguous_attempt_n`
  (the row-3+ class — only attempts before v0.3.3 IMPL are now
  affected), `missing_request_log`, `missing_provider_identity`,
  `missing_config_snapshot`, `invalid_usage_tokens`,
  `reconciliation_mismatch`, `operator_split_mismatch`, and
  `conflicting_settlement_id` — only the first should ever be
  candidates for an unquarantine flow; the others reflect real
  invariant violations and (as an operator-policy stance) should stay
  quarantined. **Shipped reality (v0.6):** #169 landed the §11.6.1
  force-credit resolution flow, which is **NOT reason-gated** — it can
  re-admit any quarantined row regardless of reason (see §11.6.1 "Not
  reason-gated"). So this "should stay quarantined" is operator policy,
  **not** a code-enforced restriction; a reason allowlist is a carried
  follow-up. The prohibition on direct `UPDATE ... SET quarantined=0`
  SQL still stands (that bypasses the §OQ-5 audit log entirely).
- **Acceptance.** On a backfilled deployment (`attempt_n` populated
  everywhere) the quarantine count from the row-3+ class drops to
  zero on a fresh nightly reconciliation pass. The v0.3.1 fallback
  path and the v0.3.3 `attempt_n` path remain valid in IMPL code
  during the migration window (no big-bang).
- **Cross-spec.** Closes the SPEC-005 §OQ-1 long-tail item. The
  §OQ-5 admin surface (force-credit / force-void) remains a
  separate open item for the legitimate-retry-without-marker
  ambiguity class (issue #169).
- No new SPEC-002 indexes; `attempt_n` is a per-row ordinal, not a
  join key. The SPEC-002 v1.5.1 per-key migration-state machine is
  unchanged. SPEC-002 v1.5.2 adds a parallel **per-column** migration
  state (`legacy | populating | populated`) for `attempt_n`,
  observable via the new `coordinator backfill-attempt-n --check
  --format json` subcommand.

**Change log v0.3.2 (2026-06-29, issue #197 — SPEC-002 v1.5.1 dependency bump + per-key migration-state contract):**
- Dependency bump: SPEC-002 v1.5.0 → v1.5.1 to absorb the per-key
  `legacy | unindexed | indexed` migration-state machine. The §10.4
  "production startup MUST fail the schema check" sentence below is
  reworded to read the per-key state instead of the prior binary
  legacy/migrated model. Schema-check failure conditions are now:
  - any depended-on composite reconciliation key in state `legacy`
    (column absent) → production reconciliation MUST fail closed;
  - any depended-on composite reconciliation key in state `unindexed`
    (column present, partial-NULL composite index absent) →
    production reconciliation MUST fail closed unless an explicit
    bounded `--allow-unindexed-scan` override is provided (operator
    response: run `coordinator migrate-indexes`).
  Scope is by **data-surface contract, not process placement**: this
  binding governs any reconciliation surface that performs **closing-
  the-books joins** between coordinator `request_log` and gateway
  `usage_events` / `audit_events` (the SPEC-005 v0.3+ contract) —
  out-of-process harnesses AND any future coordinator-hosted endpoint
  that exposes the same join. The coordinator's own in-process
  `RecoverLedger`, admin reconcile, and hot-path AttemptN paths
  derive ordinals via single-table SQLite `IS` clustering and are
  correct (just unindexed-slow) under state `unindexed`; they do NOT
  fail closed during the daemon-startup rollout window. No code
  change in this version.

**Change log v0.3.1 (2026-06-29, issue #211):**
- Dependency bump: SPEC-002 v1.3.4 → v1.5.0 and SPEC-006 v0.8.2 → v0.9.1
  to absorb the coordinator-side account-scoped reconciliation key
  introduced in #211 (follow-up to #196). No new normative billing
  rate / formula change; §4.2 and §8.2 fallback-attempt-ordinal
  derivation text updated in-place to group rows by
  `(account_id, request_id)` under SQLite `IS` semantics. Under `IS`
  a NULL-`account_id` row clusters with NULL-`account_id` rows
  only — it does NOT mix with non-NULL `account_id` rows that
  happen to share the same `request_id`. This preserves the
  pre-v0.3.1 intra-NULL grouping for legacy rows while keeping
  all three IMPL sites (`hotpath.go`, `recovery.go`, and
  `endpoints.go` admin reconcile) consistent on the same
  derivation contract. Per ISS-211 R1/R2/R3/R4 audit convergence.

**Triage note 2026-06-26 (no version bump, no normative change):**
- §OQ-2 (round-half-to-even) and §OQ-3 (24h/7d recovery windows) marked RESOLVED inline as implicitly confirmed by sustained production traffic. Pointer: `docs/OPEN_QUESTIONS.md` 2026-06-26 triage row for SPEC-005. OQ-1 / OQ-4 / OQ-5 remain open and are routed to follow-up issues per the ledger.

**Change log v0.3:**
- 2026-06-01 SPEC-007 v0.2 cross-spec fix: renames the misleading settlement
  consumer surface to the payout-rail consumer contract. The `spec_007_claim`
  enum literal remains reserved for a future payout-rail spec; SPEC-007 v0.2 is
  internal-read-only and MUST NOT emit it.
- Fixed the Claude R2 audit at `specs/SPEC-005-r2-audit.md` (0 CRITICAL, 10 MAJOR, 5 MINOR, 3 operator questions) with a narrow v0.3 pass.
- Encodes R2-D1 by dropping the phantom quota-overshoot column and preserving D7 as a no-clawback rule.
- Encodes R2-D2 by explicitly disclaiming cross-process gateway crash boundaries in section  10.6.
- Encodes R2-D3 by bundling SPEC-002 v1.3.4 and SPEC-006 v0.8.2 cross-spec patches.
- Encodes R2-D4 by disabling `/providers/{provider_id}/earnings` at the route layer when `auth.require_provider_tokens = false`.
- Adds null-prompt/null-completion guards, WAL-mode and recovery-grace requirements, payout consumer contract, byte-estimate formula mirroring, and `buyer_equivalent_credits` reconciliation naming.

**Change log v0.2:**
- Fixed R1 M-1 by adding D1-D12 normative references outside section  2.
- Fixed R1 M-2 and GATE 2 Q-2 with `ledger_provider_identity_snapshots`.
- Fixed R1 M-3 and GATE 2 Q-1 with `ledger_config_snapshots`.
- Fixed R1 M-4 and GATE 2 Q-3 with deterministic `request_log.id ASC` fallback quarantine.
- Fixed R1 M-5 by completing section  11 JSON endpoint contracts and rate-limit posture.
- Fixed R1 M-6 by adding behavior-level deterministic AC-D1 through AC-D12 fixtures.
- Fixed R1 M-7 by specifying zero-tolerance H-005 gross reconciliation.
- Fixed R1 M-8 by removing unreachable provider-not-reached usage_source rows.

**Change log v0.1:**
- Initial draft following `specs/design/spec-005/SPEC-005-design.md` and `specs/design/spec-005/SPEC-005-operator-decisions.md`.
- Encodes D1-D12 as read-only locked decisions in section  2.
- Defines the coordinator-side provider-credit ledger, weekly settlement-ready batch, recovery algorithm, and four JSON endpoints.
- Closes H-005 by mirroring SPEC-006 v0.8.1 section  17.7 with deterministic provider-credit formulas.

---

## 1. Scope

### 1.1 Mission

SPEC-005 defines Mac Provider's billing, settlement-ready batching, and provider-rewards layer.
The layer is a coordinator-side provider-credit ledger.
It records nominal provider credits for work the coordinator already routed.
It does not collect buyer revenue.
It does not pay providers by itself.
It does not alter the provider binary.
It does not add billing state to the gateway.
It emits `ledger_payout_ready` rows that a future payout-rail spec may later consume.
### 1.2 In scope

- Provider-credit ledger rows written by the coordinator.
- Operator-credit rows that preserve the D5 split.
- Weekly settlement-ready rows for future payout-rail consumption.
- Coordinator-local recovery and reconciliation scans.
- Four JSON visibility endpoints from D11.
- No-live-network acceptance criteria and deterministic fixtures.
- Rate-card configuration in coordinator.yaml.
- H-005 closure against SPEC-006 section  17.7.

### 1.3 Out of scope for v1

- AntFeed USDC payment rail.
- On-chain settlement of any kind (buyer top-ups: SPEC-052).
- Stripe, checkout, credit cards, fiat invoices, refunds, or buyer revenue.
- Billing logic in the Phase 5 gateway.
- SPEC-001 wire-format changes.
- Per-provider negotiated splits.
- Reputation-weighted reward formulas.
- Dynamic market-rate pegging.
- Tier 2 attested-provider reward multipliers.
- KYC, 1099, tax, or regulatory paperwork.
- Refund or clawback workflows.
- Multi-currency ledger entries written by SPEC-005.
- Web charts and dashboards.
- Slack, email, webhook, or digest notification surfaces.
- Multi-coordinator or multi-region ledger replication.
- Buyer-visible donation buttons, tip jars, or payment-adjacent SPEC-006 UI.

This section implements the locked billing and unit decisions (D1)(D6) and the SPEC-007 boundary by keeping SPEC-005 to internal coordinator credits and payout-ready handoff only.

### 1.4 Cross-spec boundaries

**SPEC-001 v1.2.4:**
- frozen Phase 3 binary wire format.
- usage object has prompt_tokens, completion_tokens, total_tokens.
- cancel usage is authoritative for v1.2.4+ providers.
- SPEC-005 MUST NOT require new provider fields.
**SPEC-002 v1.5.6:**
- coordinator owns request_log and provider auth.
- request_log is read-only to SPEC-005.
- request_log carries deterministic `error_code` for SPEC-001 null-usage errors.
- request_log has `ts_utc`, `(request_id, id)`, `external_request_id` (partial-NULL), and `(account_id, external_request_id)` (partial-NULL composite) indexes for reconciliation scans and attempt fallback. (Composite index added in v1.5.0 / issue #211.)
- per-key migration state `legacy | unindexed | indexed` is exposed by `coordinator migrate-indexes --check --format json`. SPEC-005 reconciliation tooling that performs **closing-the-books joins** between coordinator `request_log` and gateway `usage_events` / `audit_events` MUST consume this state and fail closed on any depended-on key in state `legacy` or `unindexed` (v0.3.2 / issue #197).
- each provider attempt for a repeated request_id has its own request_log row.
- request_log carries `account_id` (v1.5.0 / issue #211). The composite `(account_id, request_id)` is the grouping key for attempt-ordinal derivation; SQLite `IS` semantics preserve the pre-v1.5.0 grouping for legacy NULL-`account_id` rows.
- request_log carries `attempt_n` (v1.5.2 / issue #168). Zero-based monotonic ordinal populated at INSERT time by the writer within the same `(account_id, request_id)` group. SPEC-005 v0.3.3 reads this directly when non-NULL; falls back to id-ASC derivation when NULL (legacy / rollout window). Both paths produce byte-identical ordinals.
- request_log carries nullable `ttft_ms` and `decode_ms` (v1.5.6 / B1). SPEC-005 treats them as read-only observability fields, never billing formula inputs.
- FR-P11a supplies fault categories.
- FR-P12 supplies provider bearer-token auth.
- FR-R3 distinguishes stable provider_id from assigned_id.
- FR-R4 excludes non-ready providers from routing.
**SPEC-003 v0.7:**
- provider onboarding is stranger-readable.
- provider docs must be honest that rewards/billing were deferred to SPEC-005.
- SPEC-005 docs must avoid cash-payout promises.
**SPEC-004 v0.3.2:**
- smart-router attempts must preserve accounting.
- retried is a fallback but not a full attempt ordinal.
- FR-SR-18 composes routing with FR-P11a and eligibility checks.
- (v0.3.2) FR-SR-2 provider-visibility carve-out permits the coordinator to hand the derived,
  account-scoped `conv:` key to the provider for prefix caching — a SPEC-024 isolation concern with
  no billing-boundary impact here.
**SPEC-006 v0.9.8:**
- gateway has no billing state.
- section  17.7 is the buyer-debit source of truth.
- section  17.7 includes the SPEC-001 null-usage error row with zero buyer debit.
- SPEC-005 mirrors the matrix. (Cross-spec drift carried: SPEC-006 §17.7 still divides by `/4` where
  SPEC-005 §6.8 uses the configurable default `/16`; reconciliation is a tracked follow-up, §6.8.)
- gateway MUST forward `X-MacProvider-Account` + upstream `Authorization` bearer on every chat forward (issue #211); the coordinator persists the account into `request_log.account_id` for SPEC-005's attempt-ordinal grouping rule.
**SPEC-007 future:**
- owns AntFeed and USDC conversion.
- consumes payout-ready rows.
- may populate payout_currency later.
**SPEC-008 v0.3 informational:**
- attestation_class is nullable storage only.
- no v1 reward multiplier may use attestation_class.

## 2. Locked decisions

This section reproduces the operator pre-commitments from `specs/design/spec-005/SPEC-005-operator-decisions.md`.
It is read-only except for the v0.6.7 **D3 storage and authoring-path** reopen (#1484): signed `rate-card.json` is the authoring source of truth (SPEC-023 §3.3.2); yaml is not the per-model book after MoneyTable-B. D3 arithmetic, global multiplier, and `default` fallback are **not** reopened. Option C (installer live-fetch of market rates) remains rejected. SCOPE is not otherwise reopened. Any further D1–D12 change still requires operator review and a reopened SCOPE stage.

### 2.1 D1 - Billing model

**Operator decision:** **D** - donation-only; no tip jar in v1; SPEC-005 ledger tracks provider credits only, not buyer revenue; no Stripe, no checkout, no credit card collection.
**Normative effect:** Implementations MUST satisfy D1 exactly as written for public buyers.
**Reference discipline:** Later sections may cite D1; they MUST NOT weaken it. D1a (named wholesale partners) and D1b (prepaid wallet balance) are the only approved exceptions.

### 2.1a D1a - Wholesale partner postpaid USD statement (SCOPE reopen)

**Operator decision:** Public D1 remains **D**. A named wholesale partner class (OpenRouter join on the live pool) MAY be billed by an operator-issued monthly postpaid USD statement derived from metered settled usage on **paid** SKUs. Free SKUs are $0 to the partner. Provider credits still follow D3/D5 `ComputeCredits` at 90% `provider_share` for both free and paid SKU work; Malibu absorbs free-SKU partner cost the same way it absorbs donation-tier public usage. Still no Stripe, no checkout, no card collection, no auto top-up.
**Normative effect:**
- Public buyers remain under D1 and D1b.
- Wholesale statements MUST be generated from coordinator `request_log` settled usage keyed by partner `account_id` + UTC calendar month. Identifiers MUST be `wholesale_statement_id` / `wholesale_period_statements` (not `invoice_id`, not `buyer_invoice`).
- Paid SKU line items MUST convert rate-card credits to USD using the existing `usd_per_million_credits` peg (1 credit = $0.000001 when the peg is 1.0). Declared free SKU line items MUST be $0. A declared free SKU is a wire id ending in `-free` that resolves through model-key normalization to a free model declared by coordinator billing; any other wire id ending in `-free` MUST be billed as its paid model.
- Live wholesale inference MUST NOT return HTTP 402. Unpaid statements are an operator kill-switch (disable the partner account or `kill_switch.all_public_api`), not a mid-request 402.
- Billing logic MUST stay in `coordinator/internal/billing`. The Phase 5 gateway MUST NOT grow a billing package.
**Reference discipline:** Later sections may cite D1a; they MUST NOT extend it to public buyers or introduce Stripe.
**SPEC-050 allowance (v0.6.21).** Requests funded by a SPEC-050 MALIBU stake allowance are not partner-paid usage and are left off wholesale statements; SPEC-050-R008 owns that rule. Their provider credits follow D3/D5 unchanged (SPEC-050-R009).

### 2.1c D1b - Prepaid wallet balance (SCOPE reopen, v0.6.31)

**Operator decision (2026-12-04):** A public buyer MAY pay as they go from a balance they filled with USDC from a crypto wallet. SPEC-052 owns it. Free daily usage stays free. Still no Stripe, no cards, no automatic top-up. Provider credits follow D3/D5 unchanged.

### 2.1d D1c - Isolated routed backend billing (Phase A, v0.6.33)

**Operator decision (2026-12-06, Related: #2688):** Requests dispatched by the gateway's Phase A router backend are metered and billed on an isolated coordinator billing lane (`routed_holds` and append-only `routed_billing_charges`) backed by joint `prepaidBalance` (SPEC-052) and `allowanceBalance` (SPEC-050) availability checks. Routed billing shares no provider payout tables: routed work produces no provider credits (`provider_share_bps = 0`, `provider_credits = 0`, `operator_credits = gross_credits`), touches neither `request_log` nor `ledger_request_credits`, and enforces exact integer credit arithmetic under existing §5.3 list-price rates.

Normative requirements for Phase A routed billing:

1. **Isolated tables & immutability.**
   - `routed_holds` stores `(hold_id TEXT PRIMARY KEY, account_id TEXT NOT NULL, request_id TEXT NOT NULL UNIQUE, model TEXT NOT NULL, normalized_model TEXT NOT NULL, funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')), day TEXT NOT NULL, max_prompt_tokens INTEGER NOT NULL, max_output_tokens INTEGER NOT NULL, bound_credits INTEGER NOT NULL, prompt_rate_per_mtok INTEGER NOT NULL, prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0, completion_rate_per_mtok INTEGER NOT NULL, global_multiplier_ppm INTEGER NOT NULL, wholesale_applied INTEGER NOT NULL DEFAULT 0, promo_bound_credits INTEGER NOT NULL DEFAULT 0, stripe_funded INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL CHECK(status IN ('active','closed')), created_at TEXT NOT NULL, closed_at TEXT)` with an index on `(account_id, status, funding, day)`.
   - `routed_billing_charges` is append-only (`BEFORE UPDATE` and `BEFORE DELETE` SQLite triggers abort mutations). Since v0.6.119 it also has a nullable `member_discount_bps` column, set from the hold on every new charge and NULL on charges written before (item 7). It stores `(charge_id INTEGER PRIMARY KEY, hold_id TEXT NOT NULL UNIQUE, request_id TEXT NOT NULL UNIQUE, account_id TEXT NOT NULL, model TEXT NOT NULL, normalized_model TEXT NOT NULL, funding TEXT NOT NULL, day TEXT NOT NULL, prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL, cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens), prompt_rate_per_mtok INTEGER NOT NULL, prompt_cache_hit_rate_per_mtok INTEGER NOT NULL DEFAULT 0, completion_rate_per_mtok INTEGER NOT NULL, global_multiplier_ppm INTEGER NOT NULL, wholesale_applied INTEGER NOT NULL DEFAULT 0, provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0), gross_credits INTEGER NOT NULL, provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0), operator_credits INTEGER NOT NULL, settle_reason TEXT NOT NULL, charged_at TEXT NOT NULL)`. Prompt-cache-hit discounts apply via `prompt_cache_hit_rate_per_mtok`; provider revenue share (`0 bps`) does not apply to routed rows.
   - When a charge is served by a marketplace supplier, `routed_charge_suppliers` is append-only (`BEFORE UPDATE` and `BEFORE DELETE` SQLite triggers abort mutations) and records `(charge_id INTEGER PRIMARY KEY, hold_id TEXT NOT NULL UNIQUE, request_id TEXT NOT NULL UNIQUE, supplier_offer_id TEXT NOT NULL, seller_account_id TEXT NOT NULL DEFAULT '', payout_address TEXT NOT NULL DEFAULT '', seller_earned_credits INTEGER NOT NULL DEFAULT 0 CHECK(seller_earned_credits >= 0), usdc_charge_credits INTEGER NOT NULL DEFAULT 0 CHECK(usdc_charge_credits >= 0), eligible_usdc_credits INTEGER NOT NULL DEFAULT 0 CHECK(eligible_usdc_credits >= 0), created_at TEXT NOT NULL)`.
2. **Joint balance checks (`prepaidBalance` & `allowanceBalance`).**
   - `prepaidBalance` MUST subtract `COALESCE((SELECT SUM(bound_credits) FROM routed_holds WHERE account_id = ?1 AND funding = 'prepaid' AND status = 'active'), 0)` in `HeldCredits` and `COALESCE((SELECT SUM(gross_credits) FROM routed_billing_charges WHERE account_id = ?1 AND funding = 'prepaid'), 0)` in `SpentCredits` within the same `IMMEDIATE` transaction as `AdmitRoutedHold` / `CloseRoutedHold` and existing `ReservePrepaid` / `ReserveAllowance`.
   - **Running totals (v0.6.60).** `prepaidBalance` MAY read the routed and media charge sums (prepaid `gross_credits` less routed or media `promo_credits`) from `prepaid_ledger_totals` instead of summing the ledgers, and `cryptoAttributionTx` its three sums, provided each stored total equals the sum it replaces after every committed transaction. Totals are kept in the writing transaction (AFTER triggers on `routed_billing_charges`, `media_billing_charges`, `promo_credit_charges`, `prepaid_payments` and `affiliate_ledger`, each touching only its own row and the totals; `CloseRoutedHold` for `routed_charge_suppliers`). A zero-promo routed or media settlement writes no `promo_credit_charges` row and adds its USDC to `unlogged_usdc_credits`; that column equals the prepaid routed and media `gross_credits` past the watermarks recorded at the first build (`prepaid_ledger_totals_meta`) that have no `promo_credit_charges` row. Routed and media `promo_credit_charges` rows MUST NOT be deleted. Startup rebuilds every total from the ledgers when any trigger of the current version is missing from its table, when `routed_charge_suppliers` holds a `charge_id` past `supplier_watermark` (rows written without the total), or when `prepaid_ledger_totals_meta` holds `('force_rebuild', 1)`, the operator's way to repair drift (insert it, restart); a periodic read-only check logs drift and missing triggers and never blocks.
   - `allowanceBalance` MUST include `routed_holds` (`funding = 'allowance' AND status = 'active'`) in `held` and `routed_billing_charges` (`funding = 'allowance'`) in `spent` on the `(account_id, day)` index so buyers cannot double-spend across local and routed capacity.
3. **Admit, close & stale-hold reaper endpoints.**
   - `POST /internal/routed-billing/admit` resolves the exact normalized rate-card row (refusing `default` fallback and unpriced/non-positive rows fail-closed with HTTP 400 `routed_model_unpriced`), rejects duplicate `request_id` admissions fail-closed with HTTP 409 `routed_hold_conflict` (a `request_id` or caller `hold_id` is taken while its hold or its charge exists, so it stays taken after routed hold retention deletes the hold, item 7), snapshots `(prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm)` (falling back/clamping `prompt_cache_hit_rate_per_mtok` to `prompt_rate_per_mtok` when `<= 0` or `> prompt_rate_per_mtok`, and for prepaid wholesale members scaling and min-clamping the cache-hit rate against the wholesale prompt/cache rate with `global_multiplier_ppm = 1_000_000`), computes the conservative worst-case integer `bound_credits` from `(max_prompt_tokens_bound, max_output_tokens_bound)` at uncached `prompt_rate_per_mtok` via `ComputeRoutedBoundCredits`, respects `allowanceOverage` in `auto` mode (`ErrRoutedAllowanceExhausted` when `overage = false`), returns HTTP 402 `insufficient_balance` when an account has neither an allowance grant nor a prepaid balance record, requires `bal.Available() > 0` for prepaid funding inside a single `withImmediateTx` (the only exception is a zero-bound Unlimited Plan admission, Appendix I), inserts into `routed_holds`, and returns the frozen rates including `prompt_cache_hit_rate_per_mtok`.
   - **Balance-aware output-token clamping & optional caller `hold_id` (v0.6.46, #268):** `AdmitRoutedHold` accepts an optional `hold_id` (`rh_` + `[a-z0-9_-]`, total length `19..64`; duplicate returns `ErrRoutedHoldConflict`). When `clamp_output_tokens` is true and `!unlimitedApplied`, `AdmitRoutedHold` clamps within remaining daily stake allowance on `auto` funding when neither allowance nor prepaid can cover the full unclamped request (or on `errAutoAllowanceExhausted`), clamps `RoutedFundingAllowance` against remaining allowance, and clamps `RoutedFundingPrepaid` against `min(bal.Available(), key remaining budget)` after `prepareKeyAdmissionTx`, persisting the effective `max_output_tokens` and recomputing `bound_credits`, `promo_bound_credits`, and `stripe_funded`. `POST /internal/routed-billing/close` requires `hold_id`.
   - `POST /internal/routed-billing/close` closes the active `hold_id` inside a single `withImmediateTx`, clamps observed `prompt_tokens` and `completion_tokens` to `[0, hold bound]` and `cached_prompt_tokens` to `[0, clamped prompt_tokens]`, evaluates `ComputeRoutedCredits` using the snapshotted rates (`prompt_cache_hit_rate_per_mtok` frozen at admit with fallback/clamp to `prompt_rate_per_mtok` when `<= 0` or `> prompt_rate_per_mtok`), inserts the immutable `routed_billing_charges` row, and transitions the hold to `'closed'` (idempotent per `hold_id`: the charge is looked up by `hold_id` before the hold, so a repeated close returns the stored charge even after routed hold retention deleted the hold, item 7). Pre-response upstream transport/timeout/status failures and explicit upstream error payloads with zero relayed choice content settle at `0` credits (`UseBound = false`); prepaid non-Unlimited non-free-access `UseBound = true` closes on any of the 6 canonical upstream-fault settle reasons (`invalid_provider_response`, `stream_incomplete`, `stream_truncated`, `stream_malformed`, `upstream_read_failed`, `upstream_parse_failed`, case-insensitive trimmed, regardless of `use_bound_observed`) settle at `(0, 0, 0)` tokens, `0` video units/credits/visual tokens deducted, `0` cache-write tokens, and `gross_credits = 0` (v0.6.107, releasing any promo hold with `0` debit, inserting no offline overdraft, debiting no crypto headroom, accruing no affiliate commission, and clamping `seller_earned_credits` to `0`); prepaid non-free-access `client_disconnect_without_usage` and `client_disconnect_after_dispatch` closes with `UseBound = true` and `use_bound_observed = true` (v0.6.104, streaming requests only from the gateway) settle at the upper-bound uncached observed prompt estimate plus delivered output estimate (applying long-context prefill tiers when `prompt_tokens > 0`, applying any frozen `prompt_cache_write_ppm > 1_000_000` across all `prompt_tokens`, keeping any video hold bound, forcing `cached_prompt_tokens = 0`, and failing closed to full hold bounds and `bound_credits` when either raw count is negative, both clamped counts are `0`, `prompt_tokens == 0` with `max_prompt_tokens > 0`, or `use_bound_observed = false`); other missing usage after upstream HTTP 200, allowance/free-access disconnects and upstream-fault `UseBound` closes, and crash-recovery/stale-hold closes settle at `bound_credits` (`UseBound = true`), and a periodic coordinator reaper closes active holds older than 3 hours at `bound_credits`. `gross_credits` MUST remain capped by `bound_credits` (which is reserved conservatively at uncached `prompt_rate_per_mtok`).
   - **Completion value of a with-usage close that ends early (v0.6.75).** This applies to every funding type. When a routed stream reported usage and then ends before its terminal marker (buyer disconnect, upstream error, truncation, or a response the gateway rejects), the gateway closes with `UseBound = false` and the unchanged `settle_reason`. The completion value is the reported completion tokens when that usage arrived at or after the finish reason. Otherwise it is the reported completion tokens plus a lower-leaning estimate of the plain text delivered after the latest usage frame (`ceil(text bytes / 4)`, JSON structure not counted), capped at the hold's output bound. Usage that kept pace with the output is therefore closed as reported. A `[DONE]` write failure after a clean upstream end closes with the reported usage. On an Unlimited hold this close is a measured close like any other `UseBound = false` close.
   - **Additive supplier attribution & crypto-headroom fields (`/internal/routed-billing/{admit,close}`):** Admit additionally persists and returns `promo_bound_credits`, `stripe_funded` (`hasStripe && unspentCryptoHeadroomTx < bound_credits`), and `wholesale_applied`. When close receives optional supplier fields (`supplier_offer_id`, `seller_account_id`, `seller_payout_address`, `seller_earned_credits`), Coordinator records `(charge_id, hold_id, request_id, supplier_offer_id, seller_account_id, payout_address, seller_earned_credits, usdc_charge_credits, eligible_usdc_credits)` in `routed_charge_suppliers`, suppresses affiliate commission on that supplier-served charge, zeroes `seller_earned_credits` when either `seller_account_id` or valid non-zero EIP-55 `seller_payout_address` is omitted (fail-closed) or on same-account / shared-GitHub / shared-wallet cross-namespace self-dealing (`isSelfDealingSupplierTx`; `payout_address` is stored solely as a self-dealing/audit snapshot while downstream Coordinator payouts key strictly off `seller_account_id`'s Coordinator-bound wallet), excludes promo/allowance/Stripe card deposits via `debitCryptoHeadroomTx` (`prepaid_crypto_headroom`), clamps `seller_earned_credits <= 95%` (`maxSellerShareBps = 9500`) of crypto-eligible buyer USDC, and returns additive `usdc_charge_credits` (with `promo_credit_charges` read-back parity), `supplier_offer_id`, and `seller_earned_credits`.
4. **Compatibility contract (`billing_compat_contract = 8`).** `billingCompatContractRoutedBilling = 8` is recorded via `recordBillingCompatFloorAt` only when inserting the first `routed_holds` row so an unexercised upgrade remains cleanly rollback-safe.
5. **Receipt metadata surface (`/internal/settlement/receipts`).** When no `request_log` row exists for `{request_id}`, `/internal/settlement/receipts` queries `routed_billing_charges` by `request_id` and returns `gateway_metered` metadata (`receipt: "none"`, `settlement_outcome: "gateway_metered"`, `settlement_source: "gateway_metered"`) under the same owner authorization rules.

6. **Offline admission (late admit) and overdraft (v0.6.57).** When the gateway cannot reach `POST /internal/routed-billing/admit` (transport error or `5xx`), it may admit a funded request locally, journal it, and replay it later: first a late admit under its own `hold_id`, then the normal close. `routed_billing.late_admit.enabled` is the single switch for the whole feature. The coordinator side:
   - **Admit snapshot.** The admit response adds optional fields; older gateways ignore them. `offline_eligible` (bool, omitted when false) is true only when `routed_billing.late_admit.enabled` is true (while it is off the coordinator skips the eligibility read entirely) and the admission is on the prepaid lane, not Unlimited Plan, not a free-tier SKU (wholesale admissions are eligible since v0.6.81; Unlimited and free access admissions as in the v2 bullet below), on an account that is not Stripe dispute-frozen or clawback-owed and still has USDC after this hold: `paid - spent - held(non-offline) - this hold's USDC part > 0` (settled spend and funded holds; a promo-only, spent-out or overdrawn account, or a hold that takes the last USDC, is never eligible). Allowance (free) admissions are never eligible; seller-offer routing is decided by the gateway after admit. `prepaid_available_credits` (int64, omitted when 0) is `max(bal.USDCAvailable() - max(bound_credits - promo_bound_credits, 0), 0)` on the prepaid lane, the spendable USDC prepaid balance after this hold's USDC share is reserved (promo credits excluded since v0.6.67). `key_remaining_credits` (int64, omitted when the key has no budget or the request has no key) is `max(budget - spent, 0)` for the request's key in the current budget interval after this hold is counted. The two numbers are sent whether or not late admit is enabled. There is no idempotent replay of an admit: a repeated `request_id` stays `409 routed_hold_conflict`. The per-account outage cap (`min($1, 10% of the last known balance)`) is enforced by each gateway process from this snapshot; the coordinator bounds each offline hold (below) and does not see the cap.
   - **Offline admit v2 (v0.6.81).** While `routed_billing.late_admit.enabled` is true, an eligible admit answer also carries `offline_admit_version: 2`, `late_admit_max_credits` (the configured `max_credits`) and `long_context_prefill_tiers` (the current `billing.long_context_prefill_tiers` as `[{min_prompt_tokens, prompt_multiplier_ppm}]`, an empty list when none, so a gateway can tell no tiers from an older coordinator), and the gateway prices an offline bound with them. Two zero-bound classes become eligible: an Unlimited Plan admission on the fast lane (not Stripe-blocked) answers `offline_eligible: true` with `unlimited_offline_units`, the fair-use units left before the daily or period allowance after every open hold's worst case and this request's (`math.MaxInt64` when neither allowance is set), and `unlimited_input_weight_ppm` (`fair_use_input_weight_ppm`); a free access admission answers it with `free_access_remaining_requests` and `free_access_global_remaining`, the account's and the global daily requests left after this one, when both are above `0`. With late admit off none of these fields is sent. A late admit with `offline_class` runs `lateAdmitZeroBoundTx` after the same idempotency, open-hold and settled checks, judging eligibility at `offline_admitted_at` (at the coordinator's time when that is outside the clock-skew window below); a Stripe-blocked or frozen account is `409 late_admit_not_eligible` for both classes, as online; `unlimited` requires the account's Unlimited Plan to cover the model at `offline_admitted_at` (else `409 late_admit_not_eligible`, sealed by the gateway without a charge); `free_access` requires free access to be enabled, the model to be the free model and the account to have been entitled at `offline_admitted_at`, and counts the request in that UTC day's per-account and global `free_access_usage` (`day` is that day); when either count is already at its daily limit it answers `409 late_admit_not_eligible` instead and records nothing (the request was served free; the gateway seals it), so the counts never pass the limits whatever the gateways admitted. Either inserts an `offline = 1` hold with `bound_credits = 0`, `unlimited_applied` or `free_access_applied` set and no provisional units, skips every key refusal as the prepaid class does, and records compat floor `14`. Its close is the ordinary close of its lane: an Unlimited offline hold records its usage at `offline_admitted_at` when that lies within `[created_at - 6h, created_at + 5m]` (else at the close time), a free one releases its counted request on a zero-token close. Admission (`admitUnlimitedCheckTx`) no longer counts an offline Unlimited hold as an open request (slots, provisional charge, reserved units): the gateway late-admits it only after the request was served and its routed grace window passed, so an offline or restart backlog never pins the account at the fast/slow boundary (Appendix I); its close still settles its real usage. Every other active hold counts however old it is, since a live routed request may run up to the reaper age. **Accepted leaks:** a request whose Unlimited Plan or free access no longer covers it at `offline_admitted_at`, or a free request past the day's limits, is sealed uncharged and unrecorded (`late_admit_not_eligible`), bounded by the snapshot age and the classes' offline caps; the Unlimited units and free request counts a gateway admits within are enforced per gateway process (each blue/green colour spends its own snapshot's headroom), as the prepaid outage cap is; and between an offline Unlimited hold's late admit and its close (which the gateway sends right after) a live admit does not reserve that hold's worst case, so live traffic in that window can overrun the allowance by at most the offline holds' units, whose closes then record the real usage.
   - **Offline admit v3 (v0.6.130).** Raises `offline_admit_version` to `3` (backward-compatible with v2 gateways, which ignore the new fields). Adds `offline_class: "pass"` for active (`status = 'active'`), un-paced (`abuse_pace_tier = 'none'`), non-revoked, non-PAYG-fallback (`pass_applied = true`, not Stripe-blocked) Malibu Pass admissions: the admit response adds `pass_offline_units` (minimum remaining fair-use units across monthly `units_per_period`, active `day1_units_cap`, and rolling `1h`/`24h`/`7d` caps net of live open holds with `offline = 0` and this hold's worst-case units), `pass_input_weight_ppm`, `pass_cached_weight_ppm`, and `pass_max_concurrent_slots`. Soft/deep paced, `past_due`/`unpaid`, revoked, and PAYG-fallback admits report `offline_eligible: false`. `POST /internal/routed-billing/late-admit` accepts `offline_class: "pass"` only with `offline_bound_credits == 0`, rejects `free_access` or video input, verifies active subscription coverage at `offline_admitted_at` (else `409 late_admit_not_eligible`), inserts a zero-bound `pass_applied = 1, offline = 1` hold (excluded from live `admitPassCheckTx` slot/provisional counts so recovery backlogs never block live traffic), and records compat floor `pass_plan` plus `routed_offline`. Close books usage idempotently to `pass_usage_hourly` bucketed at `offline_admitted_at` (within `[created_at - 6h, created_at + 5m]`) with `gross_credits = 0`.
   - **`POST /internal/routed-billing/late-admit`.** Same authentication and strict JSON decode as admit. Body: every admit field plus required `hold_id` (`rh_` and 32 lowercase hex characters), required `offline_bound_credits` (int64 `> 0`; `>= 0` with `unlimited`/`free_access`; strictly `0` with `pass`), required `offline_admitted_at` (RFC 3339) and, since v0.6.81/v0.6.130, optional `offline_class` (`unlimited`, `free_access`, or `pass`; absent for the prepaid class; any other value is `400 invalid_request`). The model is priced from the current rate card exactly as on admit (the request carries no rates; an unpriced model answers `400 routed_model_unpriced`). Responses and what the gateway MUST do with each:
     - `200` with the admit response shape (`offline: true`; the snapshot fields are not set): proceed to close the hold.
     - `404` with error code `late_admit_disabled`, or a `404` with any other code not listed here (an older coordinator without the route answers `404 not_found`): keep the journal record and retry later.
     - `404 account_not_found` (the account has no prepaid balance row, promo balance row or linked wallet): seal the record without a charge and count it.
     - `400 invalid_request_body` / `invalid_request` (malformed body, bad `hold_id`, `funding: "allowance"`, free-tier SKU): seal and count; the record cannot be replayed.
     - `409 routed_hold_conflict` (the `hold_id` exists for another account or request, or the `request_id` belongs to another account or a media job): seal and count.
     - `409 routed_request_open_hold` with a top-level `hold_id` naming the request's open hold (it was admitted, and balance-checked, online): seal the offline record without sending any close, count it under its own outcome and log the named `hold_id`. The gateway never closes the named hold: it may still be live, and its owner closes it with its own usage, or the stale-hold reaper closes it at its bound if the owner died. The coordinator never sends this code without a `hold_id` (it answers `503` instead); a gateway that receives it with an empty `hold_id` retries later as a counted retry and quarantines the record at its journal retry limit.
     - `409 routed_request_already_settled` (the `request_id` was already charged): seal the record and never charge it again.
     - `409 late_admit_not_eligible` (the account's Unlimited Plan covers the request now): seal without a charge; the service is free under the plan.
     - `400 routed_model_unpriced` (the model left the rate card during the outage; pricing runs before the open-hold check, so an online hold may still exist): retry later, never seal on it; the journal's retry limit quarantines the record for operator review.
     - `400 invalid_video_input` and `401`: retry later (configuration or credential problem, not a property of the request); quarantined by the retry limit like any repeated failure.
     - `503 routed_billing_unavailable` or a transport error: retry later.
   - **Transaction.** One `BEGIN IMMEDIATE` transaction (`LateAdmitRoutedHold`). A `hold_id` already stored for the same `account_id` and `request_id` returns that hold unchanged (idempotent `200`). Before any other check and before any write, an open hold of the same `request_id` under another `hold_id`, of any lane (plain prepaid, allowance, Unlimited Plan, wholesale or another offline hold), is refused with `409 routed_request_open_hold`; a closed one with `409 routed_request_already_settled`. A late admit never closes, converts or replaces another hold. A hold that routed hold retention deleted (item 7) answers through its charge as its closed hold would: a charge under the given `hold_id` for another account or request, or under the `request_id` for another account, is `409 routed_hold_conflict`; any other match is `409 routed_request_already_settled` (where the stored hold itself would have been a `200` replay, the gateway then closed it idempotently; either way the request is charged once). The transaction then re-checks what admit would decide now: a request the account's Unlimited Plan covers (`admitUnlimitedCheckTx` applies, including busy slots or slow-lane pacing) is refused with `late_admit_not_eligible`; a wholesale member's request is priced at its wholesale rates (`wholesaleRateOverrideTx`, `wholesale_applied = 1`). Accepted leak: Unlimited coverage is judged at replay time, not at the offline admit, so a request served while the plan was not yet (or no longer) active is charged (or free) by the plan state at replay; each such request is bounded by the gateway's outage cap. A prepaid-class hold (no `offline_class`) is always `funding = 'prepaid'` (never allowance, Unlimited or seller lanes; zero-bound classes are in the v2 bullet below), `bound_credits = min(offline_bound_credits, routed_billing.late_admit.max_credits)`, `offline = 1`, `offline_admitted_at` stored as given, `created_at` = the coordinator's insert time. `day` is the UTC day of `offline_admitted_at` when that time is within `[now - 6h, now + 5m]` of the coordinator's clock, else the coordinator's current UTC day (counted in `routed_billing_late_admit_clock_skew_total`). It skips the balance check and every key refusal: an attribution clash keeps the request with its earlier key, and an allowlist or budget refusal is skipped, so the request's cost still counts toward its key at admit and close. Promo credits are held first (`min(bound, promo available)`), as on any prepaid hold. A Stripe-blocked account or one with no USDC left is still admitted (the request was served) and counted under the `admitted_ineligible` outcome. The stale-hold reaper reads `created_at`, so an offline hold gets the same 3 hours as any hold to receive its close.
   - **Close and overdraft.** `CloseRoutedHold` is unchanged for normal holds and stays idempotent per `hold_id`. For an offline hold it first reads `available_usdc = max(paid - spent - held(non-offline), 0)`: paid USDC less settled spend and funded (non-offline) holds. Other offline holds are left out because they are not funded reservations; each records its own overdraft when it closes. After the promo/USDC split, `overdraft_credits = max(usdc_charge - available_usdc, 0)`, the increase this charge causes in the account's USDC deficit `max(0, spent + held(non-offline) - paid)`, so overlapping offline holds never count the same shortfall twice. When positive it inserts `routed_overdrafts(hold_id TEXT PRIMARY KEY, account_id, request_id, overdraft_credits > 0, available_before_credits = available_usdc + promo charge, gross_credits, cap_credits = the hold's bound_credits, created_at)` with `CHECK(overdraft_credits = gross_credits - available_before_credits)`, append-only (`BEFORE UPDATE` and `BEFORE DELETE` triggers abort). Stripe blocks do not change the figure. Because funded holds are counted as committed, an overdraft can exceed the final deficit when such a hold later closes below its bound; it never falls short of it. The charge is recorded in full, so the account's implied balance goes negative until a deposit covers it. The close response adds optional `overdraft_credits` (also on idempotent replays and reaper closes). An offline charge accrues no affiliate commission and no seller share: eligible USDC is forced to 0 after the crypto-headroom debit, so `routed_charge_suppliers` records `seller_earned_credits = 0` and `eligible_usdc_credits = 0`.
   - **Compatibility contract (`billing_compat_contract = 14`).** `billingCompatContractRoutedOffline = 14` is recorded via `recordBillingCompatFloorExec` in the transaction that inserts the first `offline = 1` hold (a refused late admit writes nothing), so an unexercised upgrade stays rollback-safe. A contract-13 binary would close offline holds as ordinary prepaid holds (affiliate and seller accrual on unfunded spend, no overdraft record), so after the first late admit it fails closed at startup.
   - **Config.** `routed_billing.late_admit.enabled` (bool, default `false`) and `routed_billing.late_admit.max_credits` (micro-USD credits, default `1_000_000` = $1, must be in `[1, 1_000_000_000]`), read at startup.
   - **Metrics.** `routed_billing_late_admits_total{outcome}` (`admitted`, `admitted_ineligible`, `replayed`, `conflict`, `open_hold`, `not_eligible`, `already_settled`, `account_not_found`, `invalid`, `error` (including a transaction that fails to commit), else `other`), `routed_billing_late_admit_clock_skew_total`, `routed_billing_overdrafts_total` and `routed_billing_overdraft_credits_total` (reaper closes included).

7. **Routed retention (Epic #355, v0.6.119).** One paced background job, `billing.routed_retention` (SIGHUP-reloadable), deletes rows that no reader needs, then releases free pages with bounded `incremental_vacuum` steps. It shares the single-flight lock of the nightly evidence retention. Each pass walks each table in rowid order from a stored cursor, in short `BEGIN IMMEDIATE` transactions, stopping at the first row created after the cutoff. A second cursor runs a re-check lap over the rows the walk kept. Every delete re-checks its row in the delete transaction. The table's newest row is never deleted, so SQLite never reuses its rowid. Neither table has an `INTEGER PRIMARY KEY`, so a `VACUUM` may renumber rowids. When `PRAGMA schema_version` differs from the value stored with the cursors, or a cursor is above the table's highest rowid, the job starts every cursor from 0. The schema version is checked at the start of each pass and again inside every batch transaction; a batch that finds it changed resets every cursor in that transaction and ends the walks of that pass (the vacuum step still runs). This only re-reads kept rows.
   - **`prepaid_request_keys`** (SPEC-052-R006 key attribution). A row goes once it is older than `retention_days` (default 45, in `[35, 3650]`; a fleet re-admission of the same request after the cutoff keeps it). Its `open_hold` flag must be 0, and the request must have no open hold on any lane, by the same rule as the key budget's open-hold check. Nothing reads such a row: the key's running spend already holds the request's cost, the activity views reach back at most 30 days, and a key reset rebases only requests with an open hold.
   - **`routed_holds`.** A hold goes once its `created_at` and its `closed_at` are both older than `holds_retention_days` (default 60, in `[46, 3650]`, and greater than `retention_days` while `holds_enabled` is true). Times are compared as `julianday`, and an unreadable time keeps the row. The hold must be `closed` and its `routed_billing_charges` row must exist with the same `hold_id`, `request_id` and `account_id`. No `prepaid_request_keys` row of its request may be left. Its `routed_hold_sellers` record, `routed_overdrafts` row, charge and supplier attribution stay; those tables are append-only.
   - **What reads the charge instead.** Every `request_id` or `hold_id` check on online admit, free access admit, late admit and media admit (`request_id` only) also reads `routed_billing_charges`, where both ids are `UNIQUE`. A repeated close and a repeated hold-seller record answer as before. Account closure finds the sellers of a deleted hold through its charge. The sibling-exclusion evidence check (SPEC-022 R-8.6) also counts a routed charge. Allowance spend reads routed holds only while they are `active`, and no admission outside those listed above reads `routed_holds` by `request_id`, so an open media hold or allowance reservation of the same `request_id` does not depend on the deleted hold. Every other reader of `routed_holds` reads only open holds, holds younger than the window (the activity views reach back at most 30 days plus a day of cursor age, below the 46-day floor), or a request's cost and its key's settled base together, where a deleted hold drops out of both and the difference is unchanged.
   - **Member discount.** The partner split (`member_tier` bucket) reads `COALESCE(routed_billing_charges.member_discount_bps, routed_charge_member_discounts.member_discount_bps, routed_holds.member_discount_bps, 0)`. A charge written before the column existed has NULL there, and the append-only trigger forbids a backfill. When retention deletes such a charge's hold and the discount is not 0, it inserts `routed_charge_member_discounts(hold_id TEXT PRIMARY KEY, member_discount_bps INTEGER NOT NULL CHECK(> 0 AND < 10000))` in the same transaction. That table is append-only (`BEFORE UPDATE` and `BEFORE DELETE` triggers abort). Every charge therefore lands in the same bucket before and after its hold is deleted.
   - **Kill switches and rollout.** `enabled: false` stops the whole job and `holds_enabled: false` stops only the `routed_holds` part, each at the next transaction. `holds_enabled` defaults to `false`: an operator turns it on (SIGHUP is enough) once a rollback past this release is no longer wanted, because the first deleted hold raises the compatibility contract below. No coordinator older than contract 21 may still write the same database once it is on. The `routed_holds` part runs after the `prepaid_request_keys` part in the same pass budget; the report's `holds_skipped` says when it did not run (`disabled`, `budget spent`, `prepaid_request_keys part failed`, `cursors reset`) or failed (`error`; the vacuum step still runs).
   - **Compatibility contract (`billing_compat_contract = 21`).** `billingCompatContractRoutedHoldRetention = 21` is recorded in the transaction that deletes the first hold. An older coordinator would admit a deleted hold's `request_id` again (its charge insert then fails on the `UNIQUE` `request_id`), answer a repeated close with 404, and count such charges outside the member bucket. It therefore fails closed at startup once a hold has been deleted. Until then a rollback is safe.
   - **Gateway re-drives.** The gateway settlement journal keeps an unsealed record until it is sealed or quarantined, with no age limit, so a late admit, close or ambiguous-admit close can arrive after the hold is deleted. Each is answered from the charge as above: a close returns the stored charge, and a late admit is `already_settled` or a conflict, which the gateway seals. None charges the request a second time.

### 2.1e D1d - Media generation billing (v0.6.34)

**Scope (MalibuAI/malibu-core#67).** Image generation (`/v1/images/generations`, `/v1/images/edits`, #65) and async video generation (`/v1/videos`, #66) are billed per output unit on an isolated coordinator lane with the D1c shape: an active hold reserves the worst case before the job starts, and closing it writes one immutable line item. Media work produces no provider credits (`provider_share_bps = 0`, `provider_credits = 0`, `operator_credits = gross_credits`), touches neither `request_log` nor `ledger_request_credits`, and accrues no affiliate commission.

1. **Media rate card.** `billing.media_rate_card` in coordinator config maps a lowercase model id to `kind: image` with `images` rows `(size, quality, credits_per_image)`, or `kind: video` with `videos` rows `(resolution, max_duration_seconds, credits_per_second)`, or to a voice kind (item 12), plus optional `crypto_only` (default false) and `restricted` (default false). Config load and SIGHUP reload MUST reject a non-lowercase or `default` key, an unknown kind, rows of another kind, a non-token size, quality or resolution, a duplicate row, a unit price outside `[1, 2^40]`, or a tier bound outside `[1, 3600]` seconds. For one model and resolution, video tiers MUST NOT let a longer job cost less: for consecutive tiers, `(prev.max_duration_seconds + 1) x next.credits_per_second >= prev.max_duration_seconds x prev.credits_per_second`. The table is separate from `rewards.rate_card` and is not published in the signed rate-card feed, whose schema (SPEC-023 FeedSchema-A) is closed and has no per-unit rows. §5.6 R011/R013 therefore do not govern it yet (see the §5.6 scope note). History is still never repriced: every hold freezes its unit price and records `rate_card_sha256`, the sha256 of the table's canonical JSON at admission. Unit prices are final list credits: `rewards.global_multiplier` does not apply. There is no fallback row: a model, size, quality, or duration the table does not price MUST be refused before any hold is written. A video job uses the tier with the smallest `max_duration_seconds` at or above its requested duration, for the whole job, and delivered seconds are billed at that frozen tier price.
2. **Tables.** `media_holds(hold_id PK, account_id, request_id UNIQUE, model, kind, size, quality, tier_max_duration_seconds, funding IN ('prepaid','allowance'), day, max_units > 0, unit_credits > 0, bound_credits = max_units * unit_credits, rate_card_sha256, key_id, crypto_only INTEGER NOT NULL DEFAULT 0 CHECK(crypto_only IN (0,1)), status IN ('active','closed'), created_at, closed_at)`. `media_billing_charges(charge_id PK, hold_id UNIQUE, request_id UNIQUE, account_id, model, kind, size, quality, funding, day, held_units, billed_units IN [0, held_units], unit_credits, bound_credits = held_units * unit_credits, gross_credits = billed_units * unit_credits, refunded_credits = bound_credits - gross_credits, provider_share_bps = 0, provider_credits = 0, operator_credits = gross_credits, outcome IN ('succeeded','failed','cancelled','timed_out'), charged_at)` with `CHECK(outcome = 'succeeded' OR billed_units = 0)`. `media_billing_charges` is append-only (`BEFORE UPDATE` / `BEFORE DELETE` triggers abort).
3. **Admit (`POST /internal/media-billing/admit`, gateway service token).** The coordinator resolves the unit price itself from the table in force, requires `units` (images `n` in `[1, 16]`, or whole video seconds in `[1, 3600]`; item 12 for voice), and computes `bound_credits = units x unit_credits` in checked arithmetic. Then, inside one `withImmediateTx`, it handles a known `request_id`: an identical retry (same account, model, kind, size, quality and units, and a compatible funding request) returns the stored hold with HTTP 200 and moves nothing, so a gateway that lost the admit response can recover the `hold_id`. The retry is matched against the stored hold, not the current table, so a price change between attempts cannot block recovery, and it must carry the same API key (stored on the hold as `key_id`). A retry for a hold that is already closed is refused with HTTP 409 `media_hold_settled`, so a re-run job can never reuse a stored charge. Any other reuse is refused (HTTP 409 `media_hold_conflict`). `request_id` is unique across all accounts and shares the receipt lookup with the routed lane, so the gateway MUST mint media request ids server-side in a namespace of their own (never a buyer-supplied value or a chat/routed request id). The coordinator also refuses a media admit whose `request_id` already names a routed hold (HTTP 409 `media_hold_conflict`), and a routed admit whose `request_id` already names a media hold (`ErrRoutedHoldConflict`). The 6-hour reap age MUST NOT be shortened while media holds may be open, because gateways keep the `reap_after` they were given. It then picks funding: when `crypto_only` is true, explicit `allowance` is refused with HTTP 402 `crypto_funding_required`, `auto` forces `prepaid`, promo credits and Stripe card credits are excluded by checking `prepaid_crypto_headroom` minus other active `crypto_only = 1` media holds (`crypto_funding_required` when uneligible or `insufficient_balance` when pure crypto deposits are depleted), and `debitCryptoHeadroomTx` preserves active `crypto_only = 1` holds against concurrent non-crypto settlements; otherwise it picks funding as D1c `auto` does (allowance when the day's remaining allowance covers the bound, else prepaid when overage is on and the account is prepaid-known; `allowance_exhausted` / `media_billing_unsupported` otherwise), requiring `bound_credits <= Available()`, holding `min(bound, promo available)` as a `promo_credit_holds(source_type='media')` row, and applying the SPEC-052-R006 key budget, rolling the whole transaction back on refusal. It records compat floor `10` for `crypto_only` holds (`9` otherwise) and inserts the hold with its frozen unit price and table digest. The response carries `reap_after` (`created_at` + 6 hours). A later price change MUST NOT reprice an open hold (I5).
4. **Close (`POST /internal/media-billing/close`).** Inside one `withImmediateTx`: `outcome = succeeded` bills `billed_units = clamp(delivered_units, 0, held units)`. Every other outcome bills `0`, which refunds the whole hold. The coordinator inserts the line item, marks the hold `closed`, settles the promo hold promo-first (`settlePromoHoldTx`, source `media`), and resyncs the key's spend. A repeated close with the same outcome and billed units returns the stored line item (idempotent retry). A close whose outcome or billed units differ from the stored line item, for example `succeeded` after the reaper refunded the job as `timed_out`, is refused with HTTP 409 `media_hold_settled`. The gateway MUST deliver generated output only after a close response that reports `outcome = succeeded`, except streamed voice output (item 12).
5. **Joint balance reads.** `prepaidBalance` MUST add active prepaid `media_holds` (minus their uncharged media promo holds) to `HeldCredits` and prepaid `media_billing_charges` (minus media promo charges) to `SpentCredits`. `allowanceBalance` MUST add allowance media holds to `held` and allowance media charges to `spent` for the day. SPEC-052-R006 request cost, open-hold, and settled-cost reads MUST count prepaid media holds and charges. Fleet, routed, and media admissions therefore cannot double-spend one balance.
6. **Stale-hold reaper.** A coordinator sweep closes active media holds older than 6 hours as `timed_out` (refund). The gateway's job deadline (#66) MUST end before the hold's `reap_after`, so the sweep only refunds jobs the gateway lost. The sweep shares its loop with the routed lane's.
7. **Line items and receipts.** `GET /internal/media-billing/charges?account_id=&limit=&before_charge_id=` lists an account's line items newest first (`limit` in `[1, 200]`, `has_more`, `next_before_charge_id`). Each item carries model, kind, size, quality, held and billed units, unit price, gross, refunded credits, and outcome, for the gateway and Console usage surfaces. The gateway serves these line items to buyers as `GET /v1/media/charges`, an allowlisted view of the caller's own account (SPEC-006-R032). `/v1/usage` rows, Console display (malibu#225), the stats billing mirror and rollups, and a buyer-visible read path for media prices are follow-ups. When neither `request_log` nor `routed_billing_charges` has the request, `/internal/settlement/receipts` returns the media line item as `gateway_metered` metadata (`TerminalState` = outcome) under the same owner rules.
8. **Compatibility contract (`billing_compat_contract = 18` for voice holds (item 12), `10` for `crypto_only` holds, `9` otherwise).** Compat floor `9` is recorded on non-crypto media holds, and `10` on the first `crypto_only` hold, so an unexercised upgrade stays rollback-safe. A contract-9 binary does not reserve active `crypto_only` holds in `debitCryptoHeadroomTx`, so it MUST NOT open a database containing `crypto_only` holds.
9. **Out of scope here (decisions for #65/#66).** Media spend accrues no affiliate commission and wholesale member rates do not apply. A cancelled or failed job refunds in full, even after work has started. A buyer cannot cancel a job once generation has completed. For synchronous image jobs, where a disconnect is the only cancel, an admitted generation always runs to completion and is charged for its delivered images even if the caller has gone; only failed, timed-out or refused jobs refund (operator decision, 2026-12-11). An explicit cancel of an async video job (#66) refunds in full. Fractional seconds must be rounded up to whole `delivered_units` by the gateway. Image requests without a quality setting must be normalized by the gateway to a priced quality token.
10. **Formal model.** `golden/specs/billing-settlement.spec.json` v1.8.4 models media as a third hold dimension (`media_hold_status` none/active/settled, `media_usdc_held`, `media_promo_held`) under `BalanceConservation`, `PromoConservation`, and `NoMediaHoldLeak`. `media_job_charged` and `DeliverMediaOutput` model gateway delivery under `MediaOutputOnlyAfterSucceededCharge`; `media_gateway_job` and `RedriveMediaJournal` model the gateway media journal under `NoUnjournaledActiveMediaHold` (for a video job, its `gateway.db` row stands in for the journal record once written); a charged job that is never delivered is a reachable, accepted state (SPEC-006-R032 item 5). `StreamVoiceOutput` models voice output sent before its charge (item 12) under `VoiceStreamOnlyUnderActiveHold`. The DB trace `DirectDeposit_MediaSplitPartial_Refund_Charge` proves the real writes conform; delivery itself is gateway-only and is proven by the gateway tests.
11. **Async video (SPEC-006-R033).** The gateway admits a video hold for the requested seconds (units = seconds, size = resolution, no quality) before the upstream create, and closes it from its `gateway.db` job row: `succeeded` with `delivered_units` = the requested seconds once the upstream reports completion, `failed` on an upstream failure, an upstream job lost (unknown on 3 polls in a row) or whose content would expire within 15 minutes, or a refused create, `timed_out` past the model's job timeout (at most 4 hours, below the 6-hour reap), and `cancelled` on a buyer cancel before completion. Each close is decided once, written to the row, and re-sent until the coordinator confirms it; a hold no gateway closes is refunded by the reaper (item 6), and a job ends before its hold's `reap_after`. A `succeeded` close still unconfirmed 15 minutes before the content expires is replaced by a `failed` close, unless that answers `media_hold_settled` (the charge landed). Content is served only after a confirmed `succeeded` charge; deleting a completed video changes no billing.
12. **Voice (SPEC-006-R041).** Kinds `speech`, `transcription` and `realtime` use the same tables, admit, close, reaper and refund rules.
   - *Price.* A voice entry in `billing.media_rate_card` has `credits_per_unit` in `[1, 2^40]` and no `images` or `videos` rows; an image or video entry MUST NOT have it. One unit is one Unicode code point of input for `speech`, and one second for `transcription` and `realtime`. There is no fallback price. The published table (SPEC-006-R032 item 9) carries the row as `audio: {unit: "character" | "second", credits_per_unit, usd_per_unit}`.
   - *Hold.* `size` MUST be `standard` and `quality` empty. `units` MUST be in `[1, 100000]` characters for `speech`, `[1, 21600]` seconds for `transcription` and `[1, 3600]` seconds for `realtime`. The kinds share the frozen unit price and table digest rules of item 3.
   - *Speech* holds every input character, those of `instructions` included, and bills all of them when the audio completes. A job that fails refunds in full, also after part of the audio was sent. It is billed in full when the buyer is the cause: a disconnect after audio started, a buyer who reads too slowly to finish, or an upstream that failed right after it had to wait at least 10 seconds for the buyer. Audio is cut at 256 MiB, far above any input the gateway accepts, and is then billed in full because it was delivered. A job that runs out of time refunds, and the gateway limits how often an account can cause that.
   - *Transcription* holds the length counted from the audio (WAV, MP3, AAC), or for other files an upper bound worked out from the size, and bills the length in whole seconds, rounded up and never above the hold. A transcript of more audio than was held (beyond one second of codec padding) MUST NOT be delivered, and its job is refunded. The billed length is the one the upstream reports; a job without one MUST be refunded, never estimated or billed from the gateway's own count.
   - *Realtime* bills a session as consecutive holds of 60 seconds, each with its own request id. The gateway MUST have a segment's hold before that segment starts, and closes it `succeeded` for the whole seconds used, rounded up. No segment starts at the maximum session length, and a session is never billed beyond it. A session that never delivered an upstream event other than an error refunds. A prefetched segment that was not started closes `cancelled` and is not listed in `GET /v1/activity`.
   - *Realtime tokens.* On an upstream that bills tokens the operator MUST set `max_tokens_per_minute`. The session is then billed the larger of its length and the seconds that cover its reported tokens at that rate, never above what is held. A session that ends during a response cancels it and waits up to 2 seconds for its usage. If the usage stays unknown, or a response that sent output reports none, the rest of the held segment is billed; if the upstream failed or the gateway is restarting, the largest earlier response is the estimate. That estimate does not apply when the caller could have caused the failure: the upstream sent an event above the size limit, or had recently waited 5 seconds or more for the caller to read.
   - *Streaming exception to item 4.* Speech and realtime output is sent while its hold is `active`, because it is played as it is generated. The full price of the output is held before any of it is sent. Transcripts follow item 4 unchanged.
   - *Compatibility.* The kind CHECK of both tables is widened in place (no row is rewritten). `billing_compat_contract` `18` is recorded with the first voice hold, so an older coordinator can still open the database until voice is used. Rollout order: every coordinator, then the price rows, then every gateway, then `audio_models`. Before a voice model is public (no `allowed_accounts`), the website and Console MUST handle the three modalities and activity kinds; clients that know only image and video would list it as a chat model. A gateway without this item cannot list voice rows in `GET /v1/activity` and cannot settle voice journal records, so `audio_models` MUST NOT be enabled until the gateway rollback target contains this item. To undo voice, remove `audio_models`, wait until no voice hold is active, then remove the price rows.

### 2.1f Account freezes (v0.6.74)

A freeze stops an account from spending prepaid credits and from paying by card while the operator reviews it. It moves no money. It is separate from the dispute freeze (`dispute_frozen`, SPEC-052-R008).

1. **State.** `account_freezes(id, account_id, source IN ('operator','early_fraud_warning'), warning_id, payment_intent_id, note, frozen_at_utc, released_at_utc, release_note)`. An account is frozen while it has a row with an empty `released_at_utc`. Rows are never deleted. At most one operator freeze per account is active, and `warning_id` is unique.
2. **Effect.** `prepaidBalance` reads the freeze in the admit transaction and `StripeBlocked()` includes it. `Available()` and `USDCAvailable()` are `0`, so new fleet, routed, media, free-access and Unlimited Plan admissions are refused as for an open dispute, and offline admission is not granted. Card top-ups, Unlimited checkout, seat increases, turning Unlimited renewal back on and enabling auto-recharge (whose settings then show `account_frozen: true`) answer `403 stripe_account_frozen`, also for an account with no Stripe customer. Auto-recharge is skipped while frozen, checked again right before each charge, and resumes after the release with its settings unchanged.
3. **Not affected.** Holds admitted before the freeze close and charge normally. Refunds and disputes apply as usual. A payment that completes after the freeze is credited and stays unspendable. A freeze does not cancel an Unlimited card subscription, which Stripe keeps renewing on its own schedule (the coordinator does not charge the renewal early): the operator cancels it separately. The stake allowance is not bought with card payments and is not frozen. Seller earnings have their own freeze.
4. **Operator routes** (provider surface, `Authorization: Bearer <auth.operator_key>`). `POST /admin/accounts/freeze` and `POST /admin/accounts/unfreeze` take `{"account_id", "note"}` (body at most 16 KiB, unknown fields refused, `note` 1 to 500 characters without control characters) and return `changed`, `frozen`, `spend_blocked`, `unspent_paid_credits`, `live_card_subscription` and `freezes` (newest 200). Repeating either call is a no-op with `changed: false`. Unfreeze releases every active freeze of the account, whatever its source. With the optional `max_freeze_id` it releases only freezes up to that ID, so a warning that arrived after the operator looked stays active (`frozen` stays `true`); an open dispute or owed clawback still blocks the account (`spend_blocked`). `closed` reports a closed account (§2.1i), which stays frozen after an unfreeze. `GET /admin/accounts/freeze?account_id=` returns the same state; without `account_id` it lists the newest 200 active freezes.
5. **Fraud warnings.** `radar.early_fraud_warning.created` freezes the account that made the payment, found by payment intent in `prepaid_stripe_payments` or `unlimited_subscription_invoices`. A payment not recorded yet answers `503` so Stripe retries. An event without a payment intent is acknowledged and logged. Processing is idempotent on the warning ID: a redelivery never freezes again after a release, and a new warning does. The response carries `account_id` and `recheck_free_tier: true`, so the gateway re-reads the balance. Only an operator releases this freeze; a won dispute does not.
6. **Buyer surface.** The balance body sets `account_frozen: true`. It MUST NOT set `stripe_dispute_frozen`, which means an open dispute. The gateway treats the account as not spendable and moves a wallet account off the free tier with reason `account_frozen`. Unlike a dispute this is not permanent: after the release the account qualifies again, by deposit at the next balance read or by on-chain proof at the next sign-in. The gateway MUST read the balance before an on-chain grant and refuse it while the account is blocked or the balance is unreadable.
7. **Compatibility.** No `billing_compat_contract` floor is recorded: the change is additive and every ledger reads the same. Rollout and rollback steps are in the operations manual.

### 2.1g Account card blocks (v0.6.80)

A card block limits one account to crypto top-ups. Unlike a freeze (§2.1f) the account keeps spending its balance.

1. **State.** `account_card_blocks(id, account_id, note, blocked_at_utc, released_at_utc, release_note)`. An account is blocked while it has a row with an empty `released_at_utc`; at most one such row exists. Rows are never deleted.
2. **Effect.** Card top-ups, Unlimited card checkout, seat increases, turning Unlimited renewal back on, enabling auto-recharge and editing it while it is on answer `403 card_payments_disabled`, also for an account with no Stripe customer. Auto-recharge is skipped while blocked, checked again right before each charge, and resumes after the release with its settings unchanged. An account that is also frozen gets `stripe_account_frozen`; so does a disputed one, except for a seat increase, which does not check disputes. If the block cannot be read, no card is charged.
3. **Not affected.** Balance, admissions, charges, promo credits, crypto deposits, refunds, disputes and buying Unlimited from the balance. An open dispute or owed clawback still blocks spending, and crypto deposits do not pay off a clawback: such an account can deposit crypto but not spend it (`spend_blocked`). A Stripe Checkout page opened before the block can still be paid until it expires (35 minutes for Unlimited), and that payment is credited. An Unlimited checkout paid this way starts a subscription that renews, so read the state again after 35 minutes. The billing portal stays open because buyers cancel there; it can also change the saved card. A subscription set to end at its period end (`card_subscription_ending`) still exists in Stripe until then: cancel it in Stripe to rule out a later charge. Every accepted subscription payment on a blocked account is logged as a warning; if the block cannot be read, the lookup failure is logged and the webhook still succeeds because the grant has already committed. A block does not cancel an Unlimited card subscription, which Stripe keeps renewing on its own schedule (the coordinator does not charge the renewal early): the operator cancels it separately. The block covers one account; it does not stop the same person or card on another account.
4. **Operator routes** (provider surface, `Authorization: Bearer <auth.operator_key>`). `POST /admin/accounts/card-block` and `POST /admin/accounts/card-unblock` take `{"account_id", "note"}` with the limits of §2.1f item 4 and return `changed`, `cards_blocked`, `account_known`, `spend_blocked`, `clawback_owed_credits`, `unspent_paid_credits`, `live_card_subscription`, `card_subscription_ending`, `closed` (§2.1i) and `blocks` (newest 200). IDs are case-sensitive and an unknown ID is accepted: `account_known: false` means the account never had a balance or a Stripe customer. Repeating either call is a no-op with `changed: false`. `GET /admin/accounts/card-block?account_id=` returns the same state; without `account_id` it lists the newest 200 active blocks. Freezing and card blocks are independent: releasing one keeps the other.
5. **Buyer surface.** `GET /v1/balance` leaves `stripe_card` out of `deposit_rails`, omits the `stripe_card` descriptor and sets `card_payments_disabled: true` while Stripe is configured. `GET /v1/balance/auto-recharge` sets `card_payments_disabled: true`. If the block cannot be read, the balance is still returned, without the card rail and without the flag.
6. **Rollback.** No `billing_compat_contract` floor is recorded. An older coordinator ignores the table, so blocked accounts can pay by card again until it is upgraded.
7. **Rollout.** Deploy the gateway before or together with the coordinator, and block accounts only when both run v0.6.80: an older gateway reports the refusal as `503 stripe_unavailable`. The Console can ship at any time.

### 2.1h Operator credit grants (v0.6.95)

`POST /admin/accounts/credits/grant` (provider surface, `Authorization: Bearer <auth.operator_key>`, POST only, body at most 16 KiB, unknown fields refused) takes `{"account_id", "amount_usd", "note", "idempotency_key"}`, all required (`amount_usd` a whole number from 1 to 100, `note` 1 to 500 characters without control characters, `idempotency_key` 1 to 128 bytes), and adds that much bonus credit to the account ($1 = 1,000,000 credits).
- *Ledger.* One `BEGIN IMMEDIATE` transaction writes an append-only `promo_credit_events` row with `source = 'admin_grant'`, the note in `metadata_json` and a stored key built from the account and `idempotency_key`, and adds the amount to `promo_credit_balances.granted_credits`. The credit is spent, held and settled like any other bonus credit: before deposited balance, on routed and media requests only, never withdrawable, and without expiry.
- *Refusals, in this order.* `404 account_not_found` when no GitHub, Google or wallet sign-in is recorded for the account (a mistyped ID, or an account whose sign-in has not reached the coordinator yet: the gateway syncs it at OAuth sign-in and on the account's next `GET /v1/plans/me` or `GET /v1/balance`); `409 account_blocked` while the account is frozen, has an open Stripe dispute or owes a clawback. A repeated key on the same account returns the first grant with `replayed: true`, also when the account was blocked later; with another amount or note it fails with `409 idempotency_conflict`.
- *Not a purchase.* A grant never counts as a deposit, sales, a prior purchase for promo codes, prior funding for referral or partner attribution, a member-tier deposit, or commissionable spend. The partner channel rollup includes it in `promo_granted_credits`, as it does all bonus credit.
- *No reversal.* There is no route that takes a grant back, which is why one grant is capped at $100. The cap is per call: another key grants again, and there is no per-account or daily total. An account freeze (§2.1f) pauses spending of a mistaken grant but does not remove it, and it also blocks the customer's own paid balance. All bonus credit is one pool, so a later clawback of a referral or promo bonus can take unspent granted credit.
- *Response.* `200 {"account_id", "grant_id", "amount_usd", "amount_credits", "created_at_utc", "replayed", "bonus_available_credits"}`; `bonus_available_credits` is all bonus credit the account can spend now, `0` while it is blocked. Other errors: `401 unauthorized`, `404 not_found`, `405 method_not_allowed`, `400 invalid_json | invalid_account | invalid_request`, `413 request_too_large`, `503 plans_unavailable | credit_grant_failed`.
- *Rollback.* `admin_grant` has been an accepted `source` since the table was created, so older binaries read these rows as ordinary bonus credit.

### 2.1i Account closures (v0.6.96)

The billing side of a permanent account deletion (SPEC-006 §5.16). The routes are internal and take the general gateway service token: an operator starts the deletion at the gateway.

1. **Preview.** `GET /internal/prepaid/account-closure` returns what the owner would lose (`unspent_balance`, the part of it from Base deposits as `unspent_crypto`, `promo_credit`, and in `subscription_active` and `subscription_ends_utc` a live card subscription or any plan period paid from the balance), `amount_owed` after refunds or disputes, `affiliate_unpaid`, `seller_unpaid`, `open_dispute` and `blockers`. A blocker is `account_under_review` (§2.1f freeze), `affiliate_earnings_unpaid`, `seller_earnings_unpaid` or `partner_account`. A card block (§2.1g) is no blocker, and its record stays. The gateway MUST NOT close an account with a blocker, except `affiliate_earnings_unpaid` when the owner gave those earnings up (SPEC-006 §5.16).
2. **Closing.** `POST` on the same route (accepting optional JSON `{"waive_referral_earnings": true, "waive_referral_max_credits": <int64>, "wholesale_account": true}`) atomically re-checks all blockers inside the write transaction before writing one `account_closures` row (returning `409 account_deletion_blocked` if any unwaived blocker exists or if unpaid affiliate earnings exceed `waive_referral_max_credits`; already-closed accounts bypass blocker checks so retries and post-restore replays remain idempotent) and, in the same transaction, turns off auto-recharge, plan renewal, the account's referral code and further referral commissions. A customer the account referred keeps the first-deposit bonus. A closed account is treated as frozen everywhere: `Available()` is `0`, and top-ups, checkouts, renewals and new Stripe customers are refused. A plan invoice Stripe collects before the cancellation reaches it grants nothing and is refunded. A closure cannot be undone and its row cannot be deleted. The call is idempotent.
3. **Erasure.** First the parts in other stores: the account's MALIBU stake is unlocked and goes back to its providers after the usual cooldown (SPEC-050-R004), and its FLOP campaign claims are deleted with their handles (SPEC-055-R004). The erasure waits until both succeed. Personal data in the billing store is then removed: GitHub, Google and wallet links, the GitHub user id on allowance grants, the affiliate profile and code aliases, partner applications and their terms, the affiliate and seller payout wallets with their history, balance-alert settings, spend-alert webhooks, saved-card details, also those of a started auto-recharge, and ad attribution. A payment whose card is still to be looked up (§7.9, SPEC-052-R008) keeps the reference to its payment method until the lookup ends or is given up. Links and wallets written later for the account are removed at once. Payment, usage and ledger rows stay under the account id, with what they record: the sending address of a crypto deposit, the address a payout went to, the operator's freeze notes, and the hash keys that make stored content hashes checkable. If the erased GitHub user owned a provider, the closure row records that fact without the id, and the account's past traffic earns no Genesis credits, because self-dealing can no longer be ruled out. If the account shared an identity or wallet with a seller it bought from, or with a partner, the pair of account ids is recorded in `account_closure_self_dealing` before the links go, without the reason, and that seller's payouts and that partner's share stay refused as before the erasure. The append-only stake ledger keeps the numeric GitHub user id of each lock, because that id decides whose locks count on a provider. The card fingerprints that stop a second trial and tell which payments used a disputed card (§7.9), and the reasons of card reviews, also stay. So do the counted failed card payments (SPEC-052-R008) and the copy of trial card fingerprints on the Stripe Radar list (Appendix I.11).
4. **Open disputes.** While a card dispute is open, the erasure and the deletion of the Stripe customer wait (`records_held: true`). The account is closed and its subscription is cancelled all the same.
5. **Stripe.** Every open checkout, for a top-up or a plan, is expired and live subscriptions are cancelled at once, with their open unpaid invoices voided. An invoice that is partly paid, collected by hand or refused by Stripe stays open for an operator (Appendix I.11) and does not hold the closure. Then the Stripe customer is deleted, which removes the saved card. The answer carries `complete: true` only once all of this is done. A checkout session that Stripe creates while the account is being closed is expired and never returned. A payment (top-up or plan, by card, Alipay or WeChat Pay) that is credited after the closure is refunded in full with the idempotency key `closed-refund:<payment_intent>`; its credit goes with the `charge.refunded` event. A failed refund answers the webhook with `503`, so Stripe sends the event again. Once a day the coordinator also tries again every late payment that is not refunded yet, however it was credited. A payment credited before the closure is not refunded this way, also when its events are sent again; one credited while the closure is being written may count as either. One that settled an amount owed, or has an open or lost dispute, is kept for an operator; once the dispute is won, the payment is refunded too, unless it then settled an amount owed. Two limits: a refund or dispute of an older payment that takes its credits from a late one before that is refunded leaves the late one refundable in full, and the older amount is owed again, as if the refund had come first; and credits that a won dispute returns to a closed account beyond that payment stay there, as its unspent balance did, also when they came from a late payment; no event reports them. A late payment still here after a day logs `late_payment_unreturned` (severity=WARN) with its reason once a day, those with an open or lost dispute excepted (§7.9). `stripe_refund_failed` (severity=WARN) reports a refund that Stripe accepted but could not deliver. If Stripe is unreachable the coordinator retries with a backoff from 1 minute to 6 hours; the local erasure does not wait for it, also when Stripe accepts the call and does not answer. A finished closure whose later run failed is retried in the same way.
6. **Late deposits and payment holds.** A crypto deposit that arrives after the closure is still recorded, but it cannot be spent. Support handles it. Payment holds (§7.9) do not end with the account: disputes, amounts owed and held provider credits stay, and operators decide them as before.
7. **Restores.** A backup may hold accounts closed after it was taken. After a restore the operator MUST close them again before serving traffic. First, the operator MUST send again the Stripe payment, refund and dispute events since the backup: a payment that is only recorded after the closure counts as late and is refunded, also when it was spent before the restore.
8. **Rollout and rollback.** Deploy every gateway, then the coordinator, and start no deletion before all of them run v0.6.96. No `billing_compat_contract` floor is recorded. Avoid running an older coordinator concurrently during blue/green overlap: its startup re-creates `allowance_grants_append_only_update`, which blocks clearing `allowance_grants.github_user_id` until a newer coordinator restarts. After a rollback an older coordinator ignores the closures: it neither refuses payments and spending for that reason nor finishes a started one, and an older gateway does not finish a started deletion. It also ignores `account_closure_self_dealing` and the note that a closed account owned a provider, so an operator MUST pause seller and partner payouts and Genesis credits before such a rollback. Revoked keys and a blocked account stay so. Start no deletion then, and repeat those that were unfinished once both run this version again.

### 2.1j Plan non-renewal (v0.6.109)

Malibu may decide not to renew a plan. The plan then runs to the end of its period, does not renew, and the customer is told by email. Staff do this with a *subscription refusal* of `pass` (Pass and Pass Plus), `unlimited` or `all`. A refusal of one plan is an operator lock of that plan (this section); a refusal of `all` is described in §2.1k.

1. **State.** `plan_renewal_locks(id, account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, released_at_utc, release_note, ban_id, matched_ban_id, matched_lock_id)`; `plan` is `unlimited` or `pass`; `mode` is `period_end`, or `now` for a plan that §2.1k ended at once. A lock is active while `released_at_utc` is empty. Rows are never deleted or replaced and change only by one release. `ban_id` is the active refusal of `all` (§2.1k) with which an operator lock was recorded, `0` when there was none. `matched_ban_id` or `matched_lock_id` is the refusal of `all` or of one plan on another account that caused the lock (§2.1k item 14), `0` otherwise. `source = 'operator'` covers the account's plan until it is released, at most one active per account, plan, mode and cause. `source = 'automatic'` covers one Pass subscription, at most one active per subscription.
2. **Effect of an active operator lock.** `403 plan_not_renewed` for turning Unlimited renewal back on, adding seats, an Unlimited card checkout, buying or renewing Unlimited from the balance or by wallet, a free Unlimited period (I.16, support grants), and a Pass checkout, each for the locked plan only. A checkout page of the plan that was opened earlier is handled as in §2.1k item 5. Cancelling, giving up seats, the billing portal, the running period, top-ups and pay as you go are unaffected. The ending-period reminder (I.18) skips the account. If the lock cannot be read, the plan is not sold or resumed.
3. **Setting it** writes the lock first, also when the account does not have the plan: then nothing is stopped and no email is sent. For a running plan it then turns renewal off in Stripe with the rules of a Console cancel (I.11 *Manage*), for Pass too: a subscription whose current period is unpaid ends at once and its open invoices are voided. That includes a Pass whose paid period is over while its renewal is not paid yet. The period is checked again after renewal is turned off, because a new one may have begun in the meantime. An `incomplete` subscription never started a plan, so the lock does not name it; a refusal of `unlimited` or `all` ends it. The change is recorded as `console.operator_nonrenewal_requested`. A period paid from the balance has nothing to turn off. The work in Stripe goes on when the staff client has left, for up to 60 seconds, or 90 when Unlimited ends at once. When Stripe fails the lock stays and the call answers `502 stripe_upstream_error`; repeating it finishes the work, and the coordinator repeats it itself every 10 minutes, also after a restart, until renewal is off and no unpaid subscription is left. A pass that runs out of time goes on after 1 minute with the next plans, and one that cannot read the list tries again at the next reconcile tick. From the third failure in a row of the same stop it logs an error.
4. **Enforcement.** When a subscription event shows a locked subscription set to renew, the coordinator sets `cancel_at_period_end` again. If the current period of a locked subscription is not paid, it ends the subscription at once as in item 3, also when renewal is already off, and only then writes the event to the ledger, so that the unpaid period is never announced as the last one. When Stripe fails, the event is delivered again. The renewal invoice of a locked plan is not charged early (I.11), so that this can finish before Stripe charges it. Turning renewal on and adding seats check the lock again right before the change in Stripe.
5. **Automatic Pass non-renewal.** `pass_plan.abuse_pacing.auto_non_renew_on_deep` writes an automatic lock before it turns renewal off, unless the customer had already cancelled. It does not refuse a later Pass purchase.
6. **Staff routes** (v0.6.128; provider surface, `Authorization: Bearer <auth.operator_key>`; `note` as in §2.1f item 4).
   - `POST /admin/accounts/subscription-refusal` refuses. `account_id`, `plan` and `note` are required; `plan` is `pass`, `unlimited` or `all`, and there is no default (`400 invalid_plan`). `mode` is required for `all` (§2.1k item 3) and not accepted for one plan, which always stops at the end of its paid period (`400 invalid_mode`).
   - `POST /admin/accounts/subscription-refusal/clear` with `account_id`, `plan` and `note` allows again. For one plan it releases every active lock of that plan, an automatic one included. It never turns renewal back on, restores no plan and charges nothing.
   - `pass` and `unlimited` are refused and allowed independently. While `all` is refused, neither call changes one plan: both answer `409 all_subscriptions_refused`. To go from `all` to one plan, clear `all` first and then refuse that plan.
   - `GET /admin/accounts/subscription-refusal?account_id=` returns one account's state; without `account_id` it lists the newest 200 active refusals as `{"account_id", "plan", "note", "refused_at_utc"}`. Automatic locks (item 5) are not listed there.
   - Both `POST` calls return the same state and `changed`, which is `false` when there was nothing to do: `account_id`, `account_known`, `refused` (the active refusals, for example `["pass"]`), `all_subscriptions_refused`, `plans` (per plan: `locked`, `purchase_refused`, `active`, `started_utc`, `period_end_utc`, `renewal_off`), `locks` (newest 200; `refusal_id` on a lock that came with a refusal of `all`) and `refusals_of_all`.

   How staff use it:

   | Goal | `POST /admin/accounts/subscription-refusal` |
   |---|---|
   | No Pass or Pass Plus; Unlimited stays available | `{"account_id": "<account>", "plan": "pass", "note": "<reason>"}` |
   | No Unlimited; Pass stays available | `{"account_id": "<account>", "plan": "unlimited", "note": "<reason>"}` |
   | No subscription; running plans end with their paid period | `{"account_id": "<account>", "plan": "all", "mode": "period_end", "note": "<reason>"}` |
   | No subscription; running plans end now, without a refund | `{"account_id": "<account>", "plan": "all", "mode": "now", "note": "<reason>"}` |

   *Check:* `refused` names the choice, and each refused plan shows `purchase_refused: true`. A plan that still runs must show `renewal_off: true`; if it does not, or the call answered `502`, the refusal is saved but Stripe is not finished: send the same call again, which is always safe. The retry of item 3 covers running plans, not an unfinished purchase. After a `504` or a timeout (the public proxy gives up after 30 seconds), run the check; the work may go on for up to 90. `account_known: false`, with a `warning`, means that the ledger has no records of this ID: the refusal is saved, but check the ID for a typing mistake. `mode: "now"` needs `unlimited_plan.revocation_enabled` while Unlimited runs; without it the call answers `503 revocation_disabled` and records nothing. *Lift:* send `{"account_id": "<account>", "plan": "<the same plan>", "note": "<reason>"}` to `/admin/accounts/subscription-refusal/clear` and check that `refused` no longer names it. The customer then buys or turns on renewal themself.
7. **Email.** `GET /internal/plans/non-renewal-notices` (gateway service bearer; `limit` 1 to 500, `after_id`) lists active locks by id as `{"id", "account_id", "tier", "mode", "period_end_utc", "locked_at_utc", "subscriptions_banned", "source", "reason"}`, one per subscription and mode (`reason` since v0.6.131, only for §2.1l item 13); it never returns the note. `subscriptions_banned` is `true` while `all` is refused and for one that is matched with a ban (§2.1k item 9). `source` is `operator` while an operator lock on the plan is active, also when an automatic lock came first, and `automatic` otherwise.
   - `mode: "period_end"`: the plan is still running and has renewal off. It is not listed while a `now` lock on the same plan is active.
   - `mode: "now"`, with `ended_at_utc` instead of `period_end_utc`: the plan was paid for, ran, and ended early at or after the lock. A time from Stripe may lie up to 10 seconds before the lock, because the two clocks differ. It is listed for 7 days from that end, while `all` is refused (§2.1k). A `period_end` lock that ended an unpaid plan at once (item 3) is listed this way too, with the end of its card subscription, unless a paid period ran past that end. A refund after the end keeps the time the plan ended. Without a refusal of `all` the email says that the last payment did not go through, so a plan is listed only under a `period_end` operator lock for that subscription when Stripe showed its subscription as `past_due` or `unpaid` right before the stop ended it (kept per subscription and `period_start_ms` in `plan_failed_payments`), and no payment for the period in which it ended is on record. A plan that ended before its renewal was charged at all is not listed; Console shows it.
   - The gateway polls every 15 minutes and sends one transactional email (`plan_non_renewal`) per lock that says when the plan ends, and one if the plan ended early. When `all` is refused they also say that new subscriptions are not available. When only the plan is refused, with `source` `operator`, they say that this plan cannot be bought again. After an automatic non-renewal, or when an older coordinator sends no `source`, the email says neither. Customers who opted out of other emails get them too. It reads the notice again right before the send and sends nothing when it has changed, for example because the refusal was lifted. A send that fails for a passing reason is tried again while the lock is listed; after three such failures in a row the next pass goes on with the later notices first. An account without a deliverable address gets no email. `notifications.plan_non_renewal_disabled` turns it off.
   - A customer who already got the email that the plan does not renew, and for whom `all` is refused later at the end of the period, gets no second email; Console shows it.
8. **Buyer surface.** The `unlimited` and `pass` plan summaries set `renewal_locked: true` while a lock applies; without a running plan it means the plan cannot be bought. An automatic lock covers one Pass subscription (item 1), so it shows while that subscription is current and not after, when a new Pass can be bought. The field is absent otherwise.
9. **Rollout and rollback.** Deploy the coordinator before the gateway. Either order is safe, but the email needs both. To roll back, take the gateway first; before that, set `notifications.plan_non_renewal_disabled` to `true` on it and leave it set until the newer version is back, because a version before v0.6.112 records an "ended" email under another key and could send it a second time. An older coordinator ignores the records: what is already done in Stripe stays done, but the refusals, the email and the repeats of unfinished work stop until it is upgraded, so finish open work before a rollback. The records stay and apply again after the upgrade, which also turns off a renewal that was turned on in between. No `billing_compat_contract` floor is recorded.

### 2.1k Refusal of all subscriptions (v0.6.109)

Staff can refuse every subscription to an account (`plan: "all"`, §2.1j item 6). The customer cannot switch them back on. Table names, configuration keys and items 8 to 14 call this refusal a *ban*.

1. **State.** `subscription_bans(id, account_id, note, banned_at_utc, released_at_utc, release_note)`, at most one active per account. Rows are never deleted or replaced, also when the account is closed, and change only by one release. A refusal lasts until staff lift it. Lifting it releases the operator locks recorded under it (`ban_id`) in the same transaction; a refusal of one plan from before stays until it is lifted itself. Without an active refusal of `all` nothing is released.
2. **Effect.** `403 subscriptions_unavailable` for every way to start, resume or extend a plan: an Unlimited card checkout or trial, a period from the balance or by wallet, turning renewal on, adding seats, a Pass checkout, the earlier deposit plans, and the free Unlimited periods an operator or support gives (`POST /admin/plans/unlimited/grant`, `POST /internal/plans/support-grants/unlimited`; both answer the same codes with `409`, like their other refusals). A repeated grant call whose key already gave its period still returns that period. One check serves all of them (`subscriptionsAllowedQ`, repeated in the query of the ending-period reminder); if it cannot run, the plan is not sold. Top-ups, the balance and pay as you go are unaffected; §2.1f and §2.1g stop those. Member tiers follow from deposits and are not subscriptions.
3. **Modes.** `period_end`: every plan of the account gets an operator lock and stops renewing as in §2.1j item 3. `now`: every plan ends at once and nothing already granted is refunded. For Unlimited the Stripe subscription is ended first, then the period is revoked (reason `operator_abuse`; needs `unlimited_plan.revocation_enabled`, else `503 revocation_disabled` before anything is recorded); for Pass the subscription is ended. Open invoices of an ended subscription are voided; its Stripe event does this too, and is delivered again until they are. `all` can be refused to an account without a plan too.
4. **Order and repeats.** The refusal and the locks of its plans are written in one transaction before any Stripe call and stay when Stripe fails (`502 stripe_upstream_error`). The coordinator repeats unfinished work as in §2.1j item 3, and §2.1j item 4 applies to these accounts.
5. **Checkout pages opened earlier.** The refusal expires the account's open subscription pages, and a page made while it began is not returned. A first payment that still arrives grants nothing: it is refunded in full and its subscription is ended. The transaction that records the payment checks this too. A Pass payment refused only because of a refusal does not count towards the pause after rejected payments; one with a card that Pass does not take still does. The same holds for a late payment of a Pass subscription that Malibu stopped, also after the lock was released. A renewal or an added seat paid while a `now` lock is active is refunded and grants nothing. Under a `period_end` lock a renewal that Stripe charged before it could be turned off grants its period, which is then the last one. A wallet payment is kept as balance (I.18).
6. **Staff routes.** Those of §2.1j item 6, with `plan: "all"`.
7. **Buyer surface.** The `unlimited` and `pass` plan summaries set `subscriptions_unavailable: true`, and `renewal_locked: true` with it. An account that is only matched (item 9) gets `subscriptions_unavailable` alone, except for a plan that item 14 stops. `trial_eligible` is `false` with either.
8. **What a ban remembers** (v0.6.123). Items 8 to 11 apply only while matching is on (item 12). `subscription_ban_signals(ban_id, kind, value, radar_list_id, created_at_utc)` (`radar_list_id`: item 13): the Stripe fingerprints of the cards the account used (`card`; never a card number) and keyed hashes of its sign-ins (`sign_in`), which the coordinator cannot reverse. They are kept when the account is closed, for as long as the ban lasts, and are dropped when it is released.
9. **Matches** (v0.6.123). `subscription_ban_matches(ban_id, account_id, kind, matched_at_utc, released_at_utc, release_note)`: another account that used one of these cards or has one of these sign-ins, a verified email address included. It is refused like the banned account (item 2). A match stops the same plan that the ban stopped (item 14). A different plan runs on and renews, its renewal is charged as usual, and an operator decides about it. The ending-period reminder (I.18) skips it, since it could not renew. Cards are compared when the ban is set, regularly after that, and on the first payment of a subscription, before it grants anything (item 5). Sign-ins are compared on every request that starts or extends a plan.
10. **Sign-in hashes** (v0.6.123). From SPEC-006 v0.9.226 on, the gateway sends `X-MacProvider-Sign-In-Hashes` (single header, at most 32 HMAC-SHA256 values) on the plan routes that start, extend or show a plan and on a wallet payment for a plan. If it cannot read the sign-ins, or the coordinator cannot check them, a purchase answers `503 plans_unavailable`; cancelling is never affected. `GET /internal/plans/subscription-bans/sign-ins` (gateway service bearer) lists banned accounts without known sign-ins, and the gateway answers with `POST`.
11. **Staff view** (v0.6.123; routes v0.6.128). The state of §2.1j item 6 adds `subscriptions_matched`, `subscription_matching_enabled` and `matches`. `POST /admin/accounts/subscription-refusal/match-release` with `{"account_id", "note"}` lifts the account's matches and the plan locks of item 14; the same bans and non-renewals never match it again. Each entry of `matches` names the `running_plans` of the matched account, and `matched_locks` lists the locks that a ban or lock of this account caused on others.
12. **Switch** (v0.6.123). `prepaid.subscription_ban_matching_enabled` (coordinator, applied at boot and on SIGHUP; every colour must carry the same value) and `features.subscription_ban_matching_enabled` (gateway, applied at boot) turn matching on. Both are off when unset.
    - *Off.* A ban covers its own account in full (items 1 to 7) and no other. No card, sign-in or match is recorded, a hash that still arrives is not read, and existing matches have no effect.
    - *Version.* Matching MUST NOT be turned on before every coordinator runs v0.6.127 or later. Turn it off before a rollback to an older version, and release the locks of item 14 first: an older coordinator treats them as locks of the account itself, also while matching is off.
    - *Order.* Turn the coordinator on first and off last. Every combination is safe: with only the coordinator on, cards are compared and sign-ins are not; with only the gateway on, the coordinator drops the hashes unread.
    - *Turned on later.* Bans that already exist are covered: their cards at once, their sign-ins within minutes, when the gateway sends them. The same plan bought while matching was off stops at the end of its period once matching is turned on (item 14); another plan keeps running. The sign-ins of a banned account that was closed meanwhile are gone, so only its cards are compared; an operator who recognises the customer by other means bans the other account itself.
    - *Turned off again.* Matching stops at once and the stored cards and sign-in hashes are deleted. Match rows stay as history (account IDs, kind and dates, no card and no hash) and count again if matching is turned back on; a released match stays released.
13. **Radar list** (v0.6.125). `prepaid.stripe.subscription_ban_card_list_id` names a Stripe Radar value list that receives the cards of active bans while matching is on, for a Radar rule on subscription payments only. It must differ from the trial card list and Pass Radar lists, and every coordinator colour must carry the same list ID. Unset lists nothing. A card leaves the list on the next background pass after its ban is released, matching is turned off, or the list ID is rotated; the pass retries refused cards after backoff (24h) and only deletes a stored card once Stripe accepts removal.
14. **The same plan on a matched account** (v0.6.126; without a ban v0.6.127). "Plan" is the plan of a lock: `pass` (Pass and Pass Plus together) or `unlimited`. Everything here applies only while matching is on. A lock of the nonstop rule (§2.1l item 11) is not such a decision: it remembers nothing and covers no matched account. A refusal of `all` carries it over only if the Pass still ran at the time of that refusal.
    - *After a ban.* When a ban stopped a plan, a matched account on which that plan runs gets an operator lock of it with `matched_ban_id`. Its other plan is not touched.
    - *Without a ban.* An active operator non-renewal without a ban (§2.1j item 6, `ban: false`) remembers the cards and sign-ins of its account in `plan_lock_signals(lock_id, kind, value, created_at_utc)`, compared as in items 8 to 10. A matched account gets an operator lock of that plan with `matched_lock_id`, also when it has no such plan yet: buying, extending or resuming it answers `403 plan_not_renewed`. The other plan can be bought and keeps running. An automatic non-renewal (§2.1j item 5) never matches another account. These cards never go to the Radar list (item 13).
    - *How it stops.* Always `period_end`, also when the ban ended its own account's plans at once, so a wrong match loses no paid time; an unpaid period ends as in §2.1j item 3. The lock is written first. The background pass that repeats unfinished stops looks for matches, checks each lock again right before Stripe is called, and repeats until renewal is off. A match that is found later, by any comparison of item 9, is covered the same way.
    - *Email.* The one of §2.1j item 7: with a ban it says that new subscriptions are not available, and without one that this plan cannot be bought again.
    - *Release.* Releasing the match, or lifting the ban or the lock that caused it, also releases the lock, and the customer can turn renewal back on. The same ban or lock never locks that plan of the account again. A lock of the account itself stays. A matched account does not match further accounts.
    - *Data.* The signals of a lock (card fingerprints and previously received keyed sign-in hashes) survive account closure while the lock stays active and matching is on; they are deleted when the lock is released or matching is turned off. Subscriptions stopped by an operator or matched lock are recorded in `plan_stopped_subscriptions(stripe_subscription_id, account_id, plan, stopped_at_utc)` so late payments stay recognized as Malibu-stopped after a matched lock is released or matching is turned off. While matching is off these locks have no effect; they count again when it is turned back on.

### 2.1l Nonstop use of a Pass (v0.6.114)

A Malibu Pass is for interactive use. A daily rule can slow a Pass that runs nonstop, and undo that when the use is regular again. The limits are deployment config and have no defaults in this repository.

1. **Config.** `pass_plan.abuse_pacing.nonstop`: `mode` (`off`, the default, `dry_run` or `enforce`), `min_requests_per_hour`, `min_active_hours`, `consecutive_days`, `min_units_per_day.{pass,pass_plus}`, `release_days`, `repeat_window_days`, and `rolling_hours` with `rolling_min_active_hours` for a second check that is only recorded. SIGHUP reloads it. The limits are required unless the mode is `off`. While `abuse_pacing.enabled` is `false`, `enforce` acts as `dry_run`, because the slow lane has no effect.
2. **Nonstop day.** An hour is active from `min_requests_per_hour` served requests, booked on the UTC hour of their admission. A UTC day is nonstop from `min_active_hours` active hours, if its usage reaches the tier's minimum.
3. **Slowing.** The day is evaluated once per account, 30 minutes or more after it closed. A Pass whose renewal is not booked yet at that time is not evaluated for that day; the next day looks back over the same hours. After `consecutive_days` nonstop days in a row the Pass moves from `none` to `soft`. Days before the account's last pace change or the end of an exemption do not count, so an operator who clears the pace gives the customer a fresh start. A second time within `repeat_window_days` is recorded as `slow_repeat`; items 11 to 14 say what follows.
4. **Release.** After `release_days` days in a row below `min_active_hours` the pace returns to `none`, unless the rule decided not to renew the Pass (item 11) and that, or a refusal by staff that replaced it, still holds. Here every covered request that the slowed Pass did not serve counts as activity: refused by the slow lane, by another cap or for a missing balance, or paid by pay-as-you-go fallback. An hour whose usage reaches the tier's soft hourly unit limit (`soft_pace_units_per_hour_by_tier` or `soft_pace_units_per_hour`) also counts toward activity for release, so a client that exhausts the hour in few requests and waits for `Retry-After` is not released. There is no minimum usage. So a loop that keeps sending is not released, however few of its requests are served. These requests are counted in every `mode`, once each, in `pass_paced_hourly`, apart from served usage; they never count as served requests or usage. They are collected in memory and stored about once a minute, so a restart can lose the last ones.
5. **Limits of the rule.** It MUST NOT set `deep`, revoke or refund, and it stops a renewal only under item 11. It releases only its own slowdowns: the newest row of `pass_pace_events` for the account names the owner of the pace (`nonstop`, `scorer` or `operator`), if it is for the present subscription and pace, and a scorer or operator who sets `soft` on a Pass that the rule slowed takes it over.
6. **Records.** `pass_pace_events` (append-only) holds every pace change with source, reason and time. `pass_nonstop_days` holds one row per account and evaluated day, also in `dry_run`; it makes a second run of the same day do nothing. The daily run deletes rows of `pass_nonstop_days` and `pass_paced_hourly` older than 90 days. Operator notes and reasons cannot be deleted, so they MUST NOT hold personal data.
7. **Exemption.** `POST /admin/plans/pass/nonstop-exemption` (operator bearer) with `{"account_id", "until_utc", "note"}`, at most 366 days ahead; a time in the past ends it. It stops new slowdowns only. The answer includes the present `pace`, which `POST /admin/plans/pass/pace` clears; that route takes an optional `note` for the history.
8. **Email.** `GET /internal/plans/pass-nonstop-notices` (gateway service bearer; `limit` 1 to 500, `after_id`) lists slowdowns of the last 3 days that still apply, if no email about a slowdown of the account within `repeat_window_days` is reported as sent and staff or the rule did not refuse the Pass, as `{"id", "account_id", "tier", "slowed_at_utc", "payg_fallback", "consecutive_days", "release_days"}`. It is empty unless the rule enforces. The gateway polls it every 15 minutes and sends one transactional email (`pass_nonstop_slowdown`) per row, which says why the Pass is slower, when that ends, and which plans fit other use; it reads the row again right before the send. After the send the gateway reports it with `POST` on the same path and `{"id"}`, from its next poll on and until that succeeds; only an email that its log shows as sent is reported. `notifications.pass_nonstop_disabled` turns it off. The email names two and three days: with another `consecutive_days` or `release_days` the gateway logs an error and sends nothing, until its wording is changed too.
9. **Soft pace.** `abuse_pacing.soft_pace_units_per_hour_by_tier.{pass,pass_plus}` overrides `soft_pace_units_per_hour` for a tier; `0` keeps the shared value. Soft counts the current UTC clock hour, deep the current and the previous one.
10. **Rollout and rollback.** Deploy the coordinator, then the gateway, then set the config with `dry_run`, then `enforce`; enforcing before the gateway sends the email slows customers without telling them. `off` and `dry_run` also stop releases: Passes that the rule slowed stay at `soft` (their newest `pass_pace_events` row has source `nonstop` and `to_pace` `soft`) until an operator clears them, the rule enforces again, or `abuse_pacing.enabled: false` lifts every pace. An older coordinator ignores the new tables, keeps the `soft` pace it finds and changes a pace without a history row; after an upgrade the rule leaves such a slowdown alone, but it does not see a pace that was cleared meanwhile as a fresh start. Remove `notifications.pass_nonstop_disabled` before rolling the gateway back, because an older gateway refuses unknown keys. For items 11 to 14 deploy both services first, then set `non_renewal.mode` to `dry_run`, then `enforce`. An older coordinator keeps the locks, so those Passes still end, but it may release their pace and its notices carry no `reason`. An older coordinator also takes these locks for a decision by staff and would cover matched accounts (§2.1k item 14): matching MUST be off before a rollback while such a lock is active, and MUST NOT be turned on before every coordinator runs v0.6.131. This version releases matched locks of that kind with the undo, and whenever any lock or refusal is lifted; an older gateway sends the general non-renewal email and reports no warnings. Customers whose warning was reported before can still be stopped, so set `non_renewal.mode` to `off` before rolling the gateway back.
11. **Non-renewal (v0.6.131).** `nonstop.non_renewal.mode` is `off` (the default), `dry_run` or `enforce`, and acts only while the rule itself enforces. On a `slow_repeat` the coordinator decides in the same transaction. The renewal stops only if all of these hold: (a) the email of an earlier slowdown within `repeat_window_days` was reported as sent before the nonstop days that led to this one began; (b) the Pass started at or after `terms_from`, or those days began at or after `earlier_passes_from` (both RFC 3339, required unless the mode is `off`); (c) no lock or refusal covers the Pass yet. It then writes an operator lock of `pass` with mode `period_end` (§2.1j), so the Pass runs to the end of its period, stays at its pace, and no Pass can be bought until staff allow it. Unlimited and pay as you go stay available. Stripe is changed by the repeat of unfinished stops (§2.1j item 3). The lock never covers a matched account (§2.1k item 14). When staff refuse `pass` later, their refusal replaces the lock, with its own note and matches; the customer then also gets the general email. A slowdown that an undo covers, and any before it, no longer count as a first time or as a warning. A warning from before an operator cleared the pace does not count either, so the customer is warned again first. `dry_run` only records the case.
12. **Records (v0.6.131).** `pass_nonstop_warnings` holds the slowdowns whose email was sent, with the time of the report. `pass_nonstop_non_renewals` holds one row per case, with `lock_id` 0 in `dry_run`, and is never deleted.
13. **Email (v0.6.131).** The notice of §2.1j item 7 carries `"reason": "nonstop_use"` for such a lock. The gateway then sends its own text in place of the general one, under the same event, so the customer gets one of the two. A plan that ended at once, and an account to which `unlimited` or all subscriptions are refused, get the general text and no `reason`.
14. **Staff routes (v0.6.131; operator bearer).** `GET /admin/plans/pass/nonstop-non-renewals` lists the newest 200 cases and the `mode` in force; with `account_id` only those of one account, with its served and refused requests by hour for 14 days. `POST /admin/plans/pass/nonstop-non-renewals/undo` with `{"account_id", "exempt_until_utc", "note"}` lifts the newest one: it releases the lock, returns a pace that the rule set to `none`, exempts the account as in item 7, and turns renewal back on in Stripe if it was on before the decision and the customer did not cancel since. A cancel made in the hour before the renewal of the running period was charged counts too: booking that payment keeps it (v0.6.132). The ledger is written first; `502 stripe_upstream_error` means that only Stripe is left, and the same request finishes it. Once renewal was turned on, a repeat does not touch it again. `warning` says when this Pass cannot renew any more, also because it ended. Answers `404 non_renewal_not_found` without a case, `409 pass_refused` while another refusal covers the Pass, `409 pass_deep_pace` while the pace is `deep` and `auto_non_renew_on_deep` would stop the renewal too (either way nothing is changed) and `409 all_subscriptions_refused` under a refusal of all plans.

### 2.1m Pass waitlist as a line (v0.6.117)

1. **Config.** `pass_plan.waitlist_line`: `enabled` (default `false`), `places_per_friend` (`10`), `max_friends` (`5`) and `sale`: `starts_at` (RFC 3339, default empty), `guaranteed_hours` (`24`), `line_hours` (`24`), and for `pass` and `pass_plus` each `waitlist_seats` and `open_seats` (`0`). With `enabled` and `starts_at` set, a tier's sale seats must fit in its `max_active_subscribers`. SIGHUP reloads it. With `enabled`, a Pass is sold only in a sale.
2. **Number.** Each tier has its own line: the accounts that wait, may buy a Pass without an invite code, and have no Pass that is live or waits for its renewal, in the order in which they joined. An account that may not buy yet has no number and cannot buy, but keeps its joining date. The gateway says whether the account may buy (item 7).
3. **Moving up.** A person's place is their joining place less `places_per_friend` for each counted friend, up to `max_friends`. An account with an unblocked referral that paid for Unlimited (not the trial or an operator grant, and not revoked) goes before everyone else. Friends count for one seat: after a person buys a Pass or lets a guaranteed seat go, only friends who come later count, in both lines. An account counts as a friend once, for the person whose referral link it came through, when it joins the waitlist, may buy a Pass, was attributed within 24 hours of its creation, and the person waits at that time. If it may buy only later, it counts then.
4. **Sale.** At `starts_at`, or as soon after it as a seat is free, a job that runs every minute opens one sale per tier with seats in the plan. Its size, the smaller of the plan and the free seats (waitlist seats first), and its times are fixed then. `starts_at` names the sale: a new time is a new sale, and without it the sale ends. The steps have the same clock for everyone:
   - `guaranteed`: the first numbers, as many as there are waitlist seats, each have one kept for them, in whatever order they pay. The seat is kept for `guaranteed_hours`. For 30 minutes more it takes a payment for a card page opened in time, and nobody else gets it; then this step ends. Accounts that are closed, frozen or banned are passed over. While waitlist seats have no one, they go to the next number, also one that is new, until an hour before the seats end.
   - `line`: everyone with a number may buy the waitlist seats that are left, first come, first served.
   - `open`: everyone who may buy a Pass can buy the open seats and the waitlist seats that are left. It begins when the `line` step is over, or earlier once all waitlist seats are sold.

   A sale ends when its seats are sold. A seat that becomes free during a sale goes into the next one. A seat counts as taken for 72 hours after a period ends without a cancellation, so that a renewal that is recorded late keeps its seat. A renewal never needs a seat from a sale, and a guaranteed seat is good even if the tier filled up in the meantime. A planned sale is announced with no more seats than are free. The job logs each step of a sale, and warns when a sale is smaller than planned or cannot begin.
5. **After a guaranteed seat.** Whoever did not buy waits on at the end of the line, and can still buy in the later steps. The place is kept if the person had less than 12 hours to buy, counted from the offer or from the end of the last stop of sales, if sales are stopped then, or if the account could not buy any more. Everyone else in the line keeps the place for the next sale.
6. **Checkout.** A new card page opens only for an account that can take a seat in the current step; otherwise the answer is `pass_sold_out`. The payment is checked again. If someone else paid for the last seat first, it is refunded and does not count towards the pause of the Pass checkout. A valid invite code takes one of the open seats before the `open` step, and a free seat outside a sale or after the sale was stopped. The catalog reports `waitlist_line: true` and, per tier, `sale` (`phase` `planned`, `guaranteed`, `line` or `open`, the three start times, `seats`, `waitlist_seats` and `waitlist_seats_left`, which is never more than the tier has room for); a sale stays `planned` until the job opens it. The gateway keeps the catalog for 5 minutes, but not past the start of a sale and only 30 seconds while one runs. Closing the waitlist (`waitlist_enabled: false`) stops new entries, not the line or a sale; `seats_left` and `sold_out` describe what anyone can buy, so they open in the `open` step.
7. **Status.** `GET /internal/plans/pass/waitlist` returns the account's friends, referral code, and for each tier its state (`waiting`, `offered`, `bought`), position (`0` without a number), how many have a number, `can_buy`, `guaranteed` and `buy_until_utc`, and `email_missing` when no email is known for the account. The gateway sends `X-Malibu-Pass-Eligible` (`true`, `false`, or absent when unknown) and `X-Malibu-Account-Created` with this call and with a join.
8. **Email.** `GET /internal/plans/pass-waitlist-notices` (gateway service bearer; `kind` `sale`, `other` or `check`, `limit` 1 to 500, `after_id`) lists notices of the last 3 days that still apply. `other`: `joined` once, with the number; `connect` once for an account without one, and once more after 3 days (`reminder`); `friend` for each friend that moved the person up. An account that was not checked yet gets neither. Together `joined` and `connect` are at most about 4,000 in 3 days. `sale`: `offer` for a guaranteed seat, and one notice per sale for everyone in the line, which reads `line` in that step and `open` after it. It keeps its ID and email template, so each person gets one of the two; none is listed while sales are stopped. `sale` notices carry `price_cents`, the monthly price, and an `offer` that can be let go without losing the place carries `keeps_place`. A notice about a seat that is read alone (`limit` 1, right before the email) is left out if the account may not buy. Emails go to the address of a sign-in. An account that has none, for example one with a wallet, gets them at the address it gave when it joined (`email`), but only once it has a number. Before it sends `connect`, the gateway checks the account and reports the result with a status call, so that an account that may buy already gets `joined` instead. `check` lists the accounts without a number; the gateway checks them all when it starts and every 6 hours (after 10 minutes if a round did not finish, found nobody, or could not check most of them), because GitHub accounts get older and usage grows. `notifications.pass_waitlist_disabled` turns the emails and these checks off.
9. **Rollout and rollback.** Deploy the coordinator, then the gateway, then the website, then set `enabled`, and `sale` when the next round is planned. Raise `tiers.*.max_active_subscribers` for the sale first: seats of live Passes count towards it. Enable the line well before the first sale, so that everyone who waits is checked. The Passes page states the default `places_per_friend`, `max_friends` and hours: change it with them. An older coordinator, and `enabled: false`, ignore the line and sell free seats to anyone; to stop a sale set `sales_enabled: false` or remove `starts_at`. A guaranteed seat stays valid without `starts_at`. Closing an account deletes its waitlist rows and notices and frees a held seat; `pass_waitlist_friends`, `pass_waitlist_offers` and `pass_sale_purchases` keep only account IDs.

### 2.1n Leaderboard of the Pass waitlist (v0.6.120)

1. **Ranking.** While `pass_plan.waitlist_line.enabled` is true and `leaderboard_disabled` (default `false`) is not, people are ranked by the friends counted for them (§2.1m item 3) since the start of the latest sale that opened, or since the beginning without one. Friends beyond `max_friends` count here, although they do not move the person up in the line. With the same number, whoever reached it first goes first. Both tiers share one leaderboard. A friend whose referral was blocked later or whose account is closed does not count. An account that is closed, frozen or banned from plans is not on the leaderboard.
2. **Names.** The public list never shows an account, email or text that someone typed. Everyone has a made-up name, such as `Swift Dolphin 42`, that stays the same until the next sale opens. It is derived from the account ID with a random key that stays in the database, so knowing an account ID is not enough to work it out. Two accounts may share one.
3. **Catalog.** The Pass entry carries `leaderboard`: `top`, up to 10 rows of `name` and `friends`, empty until 10 people have a friend that counts; and `recent`, up to 3 friends counted in the last 3 days, as times cut to the full hour. They name nobody, because a new row could show whose link was used. It is left out while it is off or if it cannot be read, which is logged; sales and the line do not depend on it. It is up to 30 seconds old, and older with the gateway's cache.
4. **Status.** `GET /internal/plans/pass/waitlist` carries `leaderboard` for an account on the waitlist that can be on the leaderboard: its `name`, `friends`, `rank` (`0` while `top` is empty or without a friend) and `friends_to_top`, how many more friends lead into the 10 rows.
5. **No prize.** The leaderboard changes no place in the line, price or seat.
6. **Rollout and rollback.** The coordinator and the website can be deployed in any order. An older coordinator ignores the key `leaderboard_disabled` and shows no leaderboard, so it can stay in place for a rollback. A misspelled key is ignored too: after setting it, check that the plan catalog has no `leaderboard`.

### 2.1b request_log retention and the D1a usage fold (v0.6.24)

`request_log` keeps `storage.request_log_retention_days` (default 14). The
value MUST exceed `settlement.nightly_reconcile_window_days` and the startup
reconcile window, so every reconcile that reads a row still finds it. Pruning
runs off the startup path in bounded hourly passes.

Rows without an account leave at the window. Rows with an account leave only
through the D1a usage fold, a whole `(account_id, request_id)` at a time and
only once every row of the request is past the window, so no row's attempt
ordinal changes while it can still be priced:

- In one transaction, each status-200 row that §2.1a would price (not
  allowance-funded) is added to `wholesale_usage_daily`, keyed by account,
  UTC day, model, the config snapshot linked at its persisted attempt
  ordinal, the one linked at its id ordinal, and (when neither is linked)
  the snapshot in effect at its timestamp; the request's rows are then
  deleted.
- A statement reads the account's live rows and its folded days of the
  month in one read transaction, so a fold committing meanwhile neither
  doubles nor drops a request, and prices them exactly as it priced the rows: each folded key resolves
  to the same generation, and its token sums join the same (model, rate row,
  multiplier) group. A key whose generations conflict or do not resolve fails
  the statement closed, as the row did.
- `wholesale_usage_daily` rows are permanent; they hold no request id,
  prompt, or output.

Buyer receipt retrieval and the operator explorer read `request_log` and see
the same window (SPEC-006 §5.10). The admin reconcile (§11.3) compares buyer
and provider totals from `request_log`, so it refuses a range that starts
before the window. The fold scans the `ts_utc` index by keyset, and each fold
transaction deletes at most about 500 rows (whole requests).

### 2.2 D2 - Settlement cadence

**Operator decision:** **A** - real-time accrue + weekly settlement-ready batch UTC Monday 00:00; `settlement.cadence_days: 7` in coordinator.yaml; in-process goroutine (no new ops surface).
**Normative effect:** Implementations MUST satisfy D2 exactly as written.
**Reference discipline:** Later sections may cite D2; they MUST NOT weaken it.

### 2.3 D3 - Provider reward formula

**Operator decision:** **B** - per-model rate card with global multiplier; initial rates (placeholder, tuned once live traffic data available): 7B models = 1,000,000 prompt / 2,000,000 completion credits per Mtok; 3B models = 500,000 prompt / 1,000,000 completion credits per Mtok; default fallback = 3B rates; `global_multiplier: 1.0`; rate card stored in coordinator.yaml (git-auditable), NOT in database; unknown models fall back to default.
**v0.6.7 storage and authoring-path amendment (operator, #1484):** per-model credit **authoring** is SPEC-023 §3.3.2 (OpenRouter snapshot + undercut, operator-signed cut). Per-model credit **storage** is the signed `rate-card.json` feed. `coordinator.yaml` keeps `rewards.rate_card.default` and the release-global share/multiplier. MoneyTable-A still requires yaml as a byte-parity copy and `RateFor` still reads yaml. MoneyTable-B: `RateFor` reads verified signed-feed bytes; extra per-model yaml keys fail load. Still NOT in the database. Lookup **order** §5.5 is unchanged. Option C remains rejected (installer does not live-fetch). The placeholder 7B/3B credit examples above are historical.
**Normative effect:** Implementations MUST satisfy D3 as amended in v0.6.7.
**Reference discipline:** Later sections may cite D3; they MUST NOT weaken it.

### 2.4 D4 - Minimum payout threshold

**Operator decision:** **B** - $0.50 nominal = 500,000 credits (using 1 credit = $0.000001); `settlement.min_payout_credits: 500000` in coordinator.yaml; sub-threshold credits roll forward to next weekly cycle (`settled=0`); configurable for SPEC-007 gas calibration.
**Normative effect:** Implementations MUST satisfy D4 exactly as written.
**Reference discipline:** Later sections may cite D4; they MUST NOT weaken it.

### 2.5 D5 - Revenue split

**Operator decision:** **B** - 90/10 global; `rewards.provider_share: 0.90`; stored as `provider_share_bps=9000` INTEGER on every `ledger_request_credits` row at creation time (historical splits immutable); operator share recorded as `ledger_operator_credits`; not publicly exposed in v1 but visible in per-provider earnings endpoint.
**Normative effect:** Implementations MUST satisfy D5 exactly as written.
**Reference discipline:** Later sections may cite D5; they MUST NOT weaken it.

### 2.6 D6 - Currency / unit

**Operator decision:** **B** - internal credits; 1 credit = 1 micro-dollar = $0.000001; all columns INTEGER, never FLOAT; all credit arithmetic is integer arithmetic; a future payout-rail spec converts credits to USDC at payout time; `payout_currency` column on `ledger_payout_ready` is nullable for that future spec to populate.
**Normative effect:** Implementations MUST satisfy D6 exactly as written.
**Reference discipline:** Later sections may cite D6; they MUST NOT weaken it.

### 2.7 D7 - Buyer balance enforcement

**Operator decision:** **A** - hard limit at account-day boundary per SPEC-006 section 17.7 (not re-implemented in SPEC-005); provider is credited for actual reported usage regardless of buyer quota state; provider is never zero-credited for legitimate completed work.
**Normative effect:** Implementations MUST satisfy D7 exactly as written.
**Reference discipline:** Later sections may cite D7; they MUST NOT weaken it.

**Clarification — cache quarantine vs D7, honest shipped behavior (v0.6).** A cache quarantine
(`ambiguous_cache`, `invalid_cached_prompt_tokens`) always sets `quarantined = 1`, but its effect on
**stored credits depends on which code path applies** — there is **no** universal "cache-quarantined
rows pay zero" guarantee. (The recovery subpaths below carry the same structure for the
`invalid_usage_tokens` out-of-range reason — subject to the §5.3 completion carve-out, where a >10M
completion with a valid in-range estimate is clamped, not quarantined — see §5.3's recovery-path note.)
Four effects across three paths:
- **Hot-path** quarantine (`hotpath.go`, first-write): the formula result is **zeroed**, the row is
  inserted with zero credits, and the path **returns before inserting any `ledger_operator_credits`
  row** — so a hot-path cache-quarantine row stores zero and has **no** operator-credit row.
- **Receipt-time** quarantine (§7.5b, on a row that was `quarantined = 0`): **zeroes both**
  `ledger_request_credits` and the existing linked `ledger_operator_credits` row (`settlement_receipts.go`).
- **Recovery** quarantine (`recovery.go`) has **two** subpaths, chosen by whether a ledger row already
  exists for the `(request_id, attempt_n)`:
  - **Existing row** (`quarantineExistingLedgerForRequestAttemptTx`): a **flag-only** UPDATE of
    `quarantined` / `quarantine_reason` / `updated_at_utc` — it does **NOT** modify stored credits. A row
    already credited **non-zero** therefore **retains its non-zero credits**.
  - **No existing row** (`insertQuarantineTx`): recovery **inserts a NEW** quarantined
    `ledger_request_credits` row with **all rates and credits zero**, `quarantined = 1`, and **no**
    `ledger_operator_credits` row — i.e. the same zero-credit/no-operator-row shape as the hot path.

**Force-credit never recomputes.** Force-credit (§11.6.1) inserts a resolution and re-admits the row to
the payable projection **as-is** (`quarantine.go` / `store.go` payable view); force-void voids it;
settlement sums the **stored** amounts (`settlement.go`). So a force-credited cache-quarantine row pays
exactly what is stored: **zero** for the hot-path / receipt-time / recovery-insert cases, but the
**original non-zero** for a recovery **flag-only** row (pre-existing non-zero credits). §7.5b re-pricing —
the only runtime re-price — **selects only
`quarantined = 0` rows** (`settlement_receipts.go`), so it operates *before* quarantine and **cannot**
restore an already-quarantined row. An earlier draft's claim that force-credit "restores the legitimate
prompt/completion credit" is **false** and is retracted; so is the over-broad "permanently pays zero"
claim (the recovery flag-only path is the counterexample).

**Note — the recovery flag-only path deviates from the intended invariant.** SPEC-024 §3 (the canonical,
non-superseded cache wire contract) states the *intended* rule: an `ambiguous_cache` /
`invalid_cached_prompt_tokens` quarantine MUST set payable credit fields to 0 and never produce
provider-creditable credits. The recovery **flag-only** subpath does **not** honor that invariant — it
leaves a pre-existing row's stored non-zero credits in place, so a subsequent force-credit can pay them.
This is a **shipped deviation** from the SPEC-024 §3 zero-payable rule, not intended behavior; it is
tracked with the "unify the quarantine credit effect" follow-up below (the fix is for recovery flag-only
to also zero the stored credits). v0.6 documents the deviation honestly rather than restating an
invariant the code does not uniformly enforce.

Reconciliation with D7 (which forbids zero-crediting *legitimate completed work*): a positive
`cached_prompt_tokens` on a non-sticky-hit route is **not** necessarily a dishonest report — per
SPEC-024 §2/§7/§14 the provider reports its **actual** reuse without seeing `sticky_result`, so the
value can be **legitimate reuse that merely lacks sticky billing provenance** (`ambiguous_cache` is a
billing-eligibility decision, not a wire violation). The tension with D7 is real: the shipped **hot-path
and receipt-time** quarantines zero the **whole row** (not just the un-creditable cache discount), which
*can* zero legitimate uncached-prompt + completion work. **Carried design follow-up:** whether an
ambiguous/invalid cache signal should zero only the **cache discount** (re-price `cached = 0`, still
paying the legitimate uncached-prompt + completion credit) rather than the entire row — and whether the
four quarantine write shapes (hot-path, receipt-time, recovery flag-only, recovery insert) should be
**unified** to one credit effect (in particular, recovery flag-only zeroing stored credits to honor the
SPEC-024 §3 invariant) — is an open money-path decision (a code change gated by the G-series probe + a
`beta/DECISION_CRITERIA.md` entry). v0.6 **documents** the shipped path-dependent behavior; it does not
ratify it as optimal.

### 2.8 D8 - Failed-request accounting

**Operator decision:** **Recommended** - 1:1 mapping to SPEC-006 section 17.7 D3 matrix for every request state: null-usage error paths (`error_model_not_loaded`, `error_context_exceeded`, `error_queue_full`, `error_internal`) -> 0 provider credit; buyer cancel with reported usage -> full credit per actual tokens; provider-not-reached -> 0 credit. Closes H-005 by construction.
**Normative effect:** Implementations MUST satisfy D8 exactly as written.
**Reference discipline:** Later sections may cite D8; they MUST NOT weaken it.

### 2.9 D9 - Crash recovery policy

**Operator decision:** **B** - request_log JOIN + ledger rows written in the same SQLite transaction (ACID); coordinator startup scans last 24h for uncommitted ledger rows; nightly goroutine reconciles 7-day window; no 2PC; recovery algorithm must be deterministic and testable without live network.
**Normative effect:** Implementations MUST satisfy D9 exactly as written.
**Reference discipline:** Later sections may cite D9; they MUST NOT weaken it.

### 2.10 D10 - Multi-provider attribution

**Operator decision:** **B** - per-attempt credit; each attempt row in `request_log` has its own `provider_id` and `attempt_n`; `ledger_request_credits` keyed by `(request_id, attempt_n, provider_id)`; mirrors SPEC-006 per-attempt debit exactly; winner-takes-all explicitly rejected.
**Normative effect:** Implementations MUST satisfy D10 exactly as written.
**Reference discipline:** Later sections may cite D10; they MUST NOT weaken it.

### 2.11 D11 - Operator dashboard scope

**Operator decision:** **B** - all four JSON endpoints in v1: `GET /admin/ledger/summary`, `GET /admin/ledger/providers`, `GET /admin/ledger/reconcile`, `GET /providers/{id}/earnings`; no charts; no Slack/email; provider endpoint authenticated via existing FR-P12 bearer tokens; no new auth surface required.
**Normative effect:** Implementations MUST satisfy D11 exactly as written.
**Reference discipline:** Later sections may cite D11; they MUST NOT weaken it.

### 2.12 D12 - Fraud floor for degraded providers

**Operator decision:** **C** - zero credit for requests fault-classified under FR-P11a; full earnings restored after recovery preflight passes; `degraded` and `unavailable` states receive no traffic so earning rate is moot; no reduced-credit tier in v1; no extended re-warmup penalty beyond recovery preflight.
**Normative effect:** Implementations MUST satisfy D12 exactly as written.
**Reference discipline:** Later sections may cite D12; they MUST NOT weaken it.

## 3. Terms and definitions

- **credit:** integer accounting unit; one credit equals one USD micro-dollar.
- **USD micro-dollar:** one millionth of one United States dollar.
- **gross credits:** pre-split request value produced by the rate card.
- **provider credits:** provider-share net amount recorded in ledger_request_credits.
- **operator credits:** operator-share amount recorded in ledger_operator_credits.
- **rate card:** coordinator.yaml mapping from model to prompt/completion rates per million tokens.
- **default rate row:** fallback rate-card entry for unknown models.
- **global multiplier:** operator volume knob parsed to integer parts per million.
- **settlement window:** half-open UTC interval used by the weekly job.
- **settlement-ready row:** ledger_payout_ready row emitted above threshold.
- **payout:** future SPEC-007 action; not executed by SPEC-005.
- **provider_id:** stable provider identity for economics.
- **provider_assigned_id:** session-scoped routing identity copied for diagnostics.
- **attempt_n:** zero-based monotonic attempt ordinal.
- **fault_flag:** ledger diagnostic for FR-P11a or null-error zeroing.
- **attestation_class:** nullable SPEC-008 future-proofing field.
- **recovery_source:** hot_path, startup_scan, or nightly_reconcile.
- **quarantined row:** row requiring operator review.
- **reconciliation delta:** provider gross credits minus buyer-equivalent credits.
- **creditable row:** request_log row that reached a provider and has a deterministic credit outcome.
- **provider-not-reached:** SPEC-006 503 path with no provider to credit.

## 4. Storage layer

### 4.1 Storage invariants

- SPEC-005 adds side tables only.
- SPEC-005 MUST NOT ALTER request_log.
- SPEC-005 reads request_log by JOIN only.
- Every credit amount column is INTEGER.
- No FLOAT or REAL credit arithmetic is allowed.
- Every economic row snapshots config values used at issuance.
- Hot-path ledger rows are append-only.
- Settlement may update settled and settlement_id only — **except** verified-receipt finalization
  (§7.5b, v0.6), the one sanctioned re-price of token/credit/usage/fault columns on `enforce`-mode
  verified rows.
- Recovery may update quarantined, quarantine_reason, and the accompanying updated_at_utc only.
- Migrations are additive and idempotent.

### 4.2 request_log read-only contract

SPEC-005 reads request_id, ts_utc, model, provider_assigned_id, prompt_tokens, completion_tokens, total_tokens, status, stream, error, error_code, provider_header, retried, and (v0.3.1) account_id.
SPEC-005 never changes these columns.
**SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168):** the D10 `attempt_n` need is satisfied by `request_log.attempt_n` (monotonic, populated at INSERT time within each `(account_id, request_id)` group under SQLite `IS`). SPEC-005 reads `attempt_n` directly when non-NULL; falls back to the legacy id-ASC derivation when NULL (rollout window). Both paths produce byte-identical ordinals.
**SPEC-005 v0.6.1 / SPEC-002 v1.5.6 (B1):** `request_log.ttft_ms` and `request_log.decode_ms` are nullable coordinator-observed provider timing fields. SPEC-005 MAY read them for operator diagnostics, but MUST NOT use them to compute credits, provider rewards, settlement readiness, or quarantine reasons.

Legacy fallback (NULL `attempt_n` only — pre-v1.5.2 rows OR rollback window): group rows that share the same `(account_id, request_id)` under SQLite `IS`, then order each group by `request_log.id ASC`. Under `IS` a NULL-`account_id` row clusters with NULL-`account_id` rows only — it does NOT cluster with non-NULL rows that happen to share `request_id`. Row 1 becomes `attempt_n=0`. Row 2 becomes `attempt_n=1` only when `request_log.retried` indicates an explicit retry. **Row 3+ in the fallback path is also assigned a stable monotonic ordinal (`attempt_n=2, 3, ...`) and is credited normally** — the prior v0.3.1 "row 3+ MUST be quarantined" rule is satisfied by the deterministic id-ASC derivation. Quarantining is reserved for the legitimate-retry-without-explicit-marker class (`attempt_n=1` with `retried=0`).

If rows cannot be ordered uniquely within their `(account_id, request_id)` group (a SQLite invariant violation; should never occur because `id INTEGER PRIMARY KEY AUTOINCREMENT` is strictly monotonic), all ambiguous rows MUST be quarantined.
SPEC-005 resolves stable provider_id through `ledger_provider_identity_snapshots`; it MUST NOT require ALTER request_log.

### 4.3 Table `ledger_request_credits`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `request_id` | TEXT | NOT NULL | joins request_log.request_id | insert only |
| `attempt_n` | INTEGER | NOT NULL CHECK(attempt_n >= 0) | zero-based attempt ordinal | insert only |
| `provider_id` | TEXT | NOT NULL | stable SPEC-002 FR-R3 provider id | insert only |
| `provider_assigned_id` | TEXT | NULL | session-scoped assigned id | insert only |
| `ts_utc` | TEXT | NOT NULL | request timestamp | insert only |
| `model` | TEXT | NOT NULL | model id used for rate card | insert only |
| `status` | INTEGER | NOT NULL | buyer-visible HTTP status | insert only |
| `stream` | INTEGER | NOT NULL CHECK(stream IN (0,1)) | streaming flag | insert only |
| `prompt_tokens` | INTEGER | NULL CHECK(prompt_tokens IS NULL OR prompt_tokens >= 0) | prompt tokens (the value priced by §5.3) | insert only |
| `charged_prompt_tokens` | INTEGER | NULL CHECK(charged_prompt_tokens IS NULL OR charged_prompt_tokens >= 0) | prompt tokens actually billed — the §5.3.2 bounded value `min(attributed, PromptTokenUpperBound)`, equal to `prompt_tokens` (diagnostic) | insert only |
| `provider_reported_prompt_tokens` | INTEGER | NULL CHECK(provider_reported_prompt_tokens IS NULL OR provider_reported_prompt_tokens >= 0) | prompt count attributed to the provider before the §5.3.2 bound: the provider's reported value, or the coordinator's `estimateTokens(req.raw)` substitution when the provider omitted it (diagnostic) | insert only |
| `cached_prompt_tokens` | INTEGER | NULL CHECK(cached_prompt_tokens IS NULL OR (cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens)) | prefix-cache-reused prompt tokens (SPEC-024), priced at the cache-hit rate in §5.3 | insert only |
| `completion_tokens` | INTEGER | NULL CHECK(completion_tokens IS NULL OR completion_tokens >= 0) | reported completion tokens | insert only |
| `estimated_completion_tokens` | INTEGER | NULL CHECK(estimated_completion_tokens IS NULL OR estimated_completion_tokens >= 0) | byte-estimated completion tokens | insert only |
| `usage_source` | TEXT | NOT NULL CHECK(usage_source IN ('provider_reported','byte_estimated','null_error')) | usage source | insert only |
| `prompt_rate_per_mtok` | INTEGER | NOT NULL CHECK(prompt_rate_per_mtok >= 0) | rate snapshot | insert only |
| `completion_rate_per_mtok` | INTEGER | NOT NULL CHECK(completion_rate_per_mtok >= 0) | rate snapshot | insert only |
| `global_multiplier_ppm` | INTEGER | NOT NULL CHECK(global_multiplier_ppm >= 0) | multiplier snapshot | insert only |
| `gross_credits` | INTEGER | NOT NULL CHECK(gross_credits >= 0) | pre-split credits | insert only |
| `provider_share_bps` | INTEGER | NOT NULL CHECK(provider_share_bps BETWEEN 0 AND 10000) | share snapshot | insert only |
| `provider_credits` | INTEGER | NOT NULL CHECK(provider_credits >= 0) | provider net credits | insert only |
| `fault_flag` | TEXT | NOT NULL DEFAULT 'none' CHECK(fault_flag IN ('none','breaker_qualifying','null_usage_error')) | fault diagnostic | insert only |
| `attestation_class` | TEXT | NULL | SPEC-008 future-proofing | insert only |
| `settled` | INTEGER | NOT NULL DEFAULT 0 CHECK(settled IN (0,1)) | settlement marker | 0 to 1 only |
| `settlement_id` | INTEGER | NULL | ledger_payout_ready id | set once |
| `quarantined` | INTEGER | NOT NULL DEFAULT 0 CHECK(quarantined IN (0,1)) | operator-review marker | 0 to 1 only |
| `quarantine_reason` | TEXT | NULL | quarantine explanation | set by recovery |
| `settlement_account_scope_hash` | TEXT | NULL CHECK(settlement_account_scope_hash IS NULL OR (length(settlement_account_scope_hash) = 64 AND settlement_account_scope_hash NOT GLOB '*[^0-9a-f]*')) | 64-lowercase-hex account-scope hash for settlement partitioning | insert only |
| `settlement_policy_mode` | TEXT | NOT NULL DEFAULT 'legacy' CHECK(settlement_policy_mode IN ('legacy','observe','enforce')) | settlement-policy rollout mode at insert time | insert only |
| `settlement_policy_version` | TEXT | NULL | settlement-policy version tag | insert only |
| `recovery_source` | TEXT | NOT NULL DEFAULT 'hot_path' CHECK(recovery_source IN ('hot_path','startup_scan','nightly_reconcile')) | row origin | insert only |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |
| `updated_at_utc` | TEXT | NULL | settlement/quarantine update time | bounded update |

Indexes and uniqueness constraints:
- `UNIQUE(request_id, attempt_n, provider_id)` (also serves lookups by `request_id`; v0.6.20 dropped the redundant `idx_lrc_request`)
- `INDEX idx_lrc_provider_ts(provider_id, ts_utc)`
- `INDEX idx_lrc_unsettled(provider_id, settled, ts_utc)`
- `INDEX idx_lrc_quarantine(quarantined, ts_utc)`
- `INDEX idx_lrc_fault(provider_id, fault_flag, ts_utc)`

Table-level CHECK: `CHECK(usage_source != 'null_error' OR gross_credits = 0)` — when `usage_source = 'null_error'`, `gross_credits` MUST be 0 (DB-enforced). The hot path and recovery MUST enforce this before the formula in section  5.3 would otherwise evaluate nullable operands.

**Cache column CHECK.** `cached_prompt_tokens` additionally CHECKs `cached_prompt_tokens <= prompt_tokens` at the DB layer. A `cached > prompt_tokens` (or negative) value is caught **first** on the hot path by the §5.3.1 eligibility gate as an **`invalid_cached_prompt_tokens` quarantine** (zero credit, cache field cleared, usage source otherwise preserved) — not as `null_usage_error`; the §5.3 formula's cached-bound rejection and this DB CHECK are defense-in-depth backstops for a path that reaches the formula/insert without the §5.3.1 gate. Either way the row is zero-credit. (See §5.3.1 for the authoritative precedence.)

**Insert-only exception (v0.6).** The `insert only` update rule on `prompt_tokens`,
`charged_prompt_tokens`, `completion_tokens`, `estimated_completion_tokens`, `usage_source`,
`gross_credits`, `provider_credits`, and `fault_flag` is subject to the single verified-receipt
re-price of §7.5b (`enforce`-mode verified rows only); `updated_at_utc` is the "bounded update"
column that records it. Separately, a **one-time additive migration backfill** (§4.9) MAY populate a
newly-added nullable column (e.g. `charged_prompt_tokens`, `provider_reported_prompt_tokens`) on
pre-existing rows without touching any credit amount. No other post-insert mutation is permitted.

### 4.4 Table `ledger_operator_credits`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `request_credit_id` | INTEGER | NOT NULL REFERENCES ledger_request_credits(id) | request credit row | insert only |
| `request_id` | TEXT | NOT NULL | copy for joins | insert only |
| `attempt_n` | INTEGER | NOT NULL CHECK(attempt_n >= 0) | attempt ordinal | insert only |
| `provider_id` | TEXT | NOT NULL | stable provider id | insert only |
| `ts_utc` | TEXT | NOT NULL | request timestamp | insert only |
| `gross_credits` | INTEGER | NOT NULL CHECK(gross_credits >= 0) | gross request credits | insert only |
| `operator_share_bps` | INTEGER | NOT NULL CHECK(operator_share_bps BETWEEN 0 AND 10000) | operator share | insert only |
| `operator_credits` | INTEGER | NOT NULL CHECK(operator_credits >= 0) | operator net credits | insert only |
| `fault_flag` | TEXT | NOT NULL DEFAULT 'none' CHECK(fault_flag IN ('none','breaker_qualifying','null_usage_error')) | fault diagnostic | insert only |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |

Indexes and uniqueness constraints:
- `UNIQUE(request_credit_id)`
- `INDEX idx_loc_request(request_id)`
- `INDEX idx_loc_provider_ts(provider_id, ts_utc)`
- `INDEX idx_loc_ts(ts_utc)`

**Insert-only exception (v0.6).** As with `ledger_request_credits`, the `insert only` rule on
`gross_credits`, `operator_credits`, and `fault_flag` is subject to the §7.5b verified-receipt
re-price, which UPDATEs the linked operator-credit row (`WHERE request_credit_id = ?`) so the
operator split tracks the re-priced gross. No other post-insert mutation is permitted.

### 4.5 Table `ledger_payout_ready`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `provider_id` | TEXT | NOT NULL | stable provider id | insert only |
| `window_start_utc` | TEXT | NOT NULL | inclusive window start | insert only |
| `window_end_utc` | TEXT | NOT NULL | exclusive window end | insert only |
| `cadence_days` | INTEGER | NOT NULL CHECK(cadence_days > 0) | cadence snapshot | insert only |
| `source_credit_count` | INTEGER | NOT NULL CHECK(source_credit_count > 0) | source row count | insert only |
| `gross_credits` | INTEGER | NOT NULL CHECK(gross_credits >= 0) | gross included credits | insert only |
| `provider_credits` | INTEGER | NOT NULL CHECK(provider_credits >= 0) | provider included credits | insert only |
| `operator_credits` | INTEGER | NOT NULL CHECK(operator_credits >= 0) | operator included credits | insert only |
| `min_payout_credits` | INTEGER | NOT NULL CHECK(min_payout_credits >= 0) | threshold snapshot | insert only |
| `payout_currency` | TEXT | NULL | future payout-rail spec reserved; SPEC-005 writes NULL | future payout-rail spec only |
| `payout_external_id` | TEXT | NULL | future payout-rail spec reserved; SPEC-005 writes NULL | future payout-rail spec only |
| `status` | TEXT | NOT NULL DEFAULT 'ready' CHECK(status IN ('ready','consumed','voided')) | payout row status | future payout-rail spec writes after ready |
| `idempotency_key` | TEXT | NOT NULL | rerun-safe key | insert only |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |

Indexes and uniqueness constraints:
- `UNIQUE(provider_id, window_start_utc, window_end_utc)`
- `UNIQUE(idempotency_key)`
- `INDEX idx_lpr_provider_status(provider_id, status, window_end_utc)`
- `INDEX idx_lpr_status(status, window_end_utc)`

#### 4.5.1 Payout-rail consumer contract

**Status transition graph:** `ready` -> `consumed` (terminal); `ready` -> `voided` (terminal); no reverse transitions; no transitions out of `consumed` or `voided`. SPEC-005 writes only `ready`; the future payout-rail spec may write `consumed` or `voided`.

**JSON projection schema** consumed by payout-rail readers:

```text
{
  "id": int,
  "provider_id": string,
  "window_start_utc": ISO8601,
  "window_end_utc": ISO8601,
  "provider_credits": int,
  "min_payout_credits": int,
  "idempotency_key": string,
  "status": "ready"|"consumed"|"voided",
  "payout_currency": string|null,
  "payout_external_id": string|null
}
```

**Claim pattern** (normative, race-safe):

```sql
UPDATE ledger_payout_ready
   SET status = 'consumed',
       payout_external_id = ?,
       payout_currency = ?
 WHERE id = ? AND status = 'ready';
```

The payout-rail consumer MUST check the affected-row-count: if 0, the claim raced or the row is no longer `ready`; the payout-rail consumer MUST NOT pay.

**Audit trail:** every status mutation MUST also insert one row into `ledger_reconciliation_runs` with `run_type = 'spec_007_claim'`, populating `from_utc/to_utc` from the payout window and `status = 'complete'` or `'failed'`. The existing CHECK constraint on `ledger_reconciliation_runs.run_type` MUST be extended in MIG-005-008 to include `'spec_007_claim'`.

### 4.6 Table `ledger_reconciliation_runs`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `run_type` | TEXT | NOT NULL CHECK(run_type IN ('startup_scan','nightly_reconcile','admin_reconcile','spec_007_claim')) | caller type | insert only |
| `from_utc` | TEXT | NOT NULL | inclusive scan start | insert only |
| `to_utc` | TEXT | NOT NULL | exclusive scan end | insert only |
| `request_log_rows_scanned` | INTEGER | NOT NULL CHECK(request_log_rows_scanned >= 0) | source row count | insert only |
| `missing_credit_rows_created` | INTEGER | NOT NULL CHECK(missing_credit_rows_created >= 0) | recovery count | insert only |
| `orphan_credit_rows_quarantined` | INTEGER | NOT NULL CHECK(orphan_credit_rows_quarantined >= 0) | quarantine count | insert only |
| `buyer_equivalent_credits` | INTEGER | NOT NULL CHECK(buyer_equivalent_credits >= 0) | SPEC-005-internal buyer-equivalent total | insert only |
| `provider_gross_credits` | INTEGER | NOT NULL CHECK(provider_gross_credits >= 0) | ledger gross total | insert only |
| `reconciliation_delta_credits` | INTEGER | NOT NULL | provider minus buyer gross | insert only |
| `started_at_utc` | TEXT | NOT NULL | run start | insert only |
| `finished_at_utc` | TEXT | NULL | run finish | set once |
| `status` | TEXT | NOT NULL CHECK(status IN ('running','complete','failed')) | run status | running to final |
| `error` | TEXT | NULL | failure text | set on failure |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |

Footnote: The literal token `spec_007_claim` predates the SPEC-007 v0.2
internal-read-only scope decision. It remains as a reserved enum value for a future
payout-rail spec. SPEC-007 v0.2 MUST NOT emit rows with this `run_type`.

Indexes and uniqueness constraints:
- `INDEX idx_lrr_type_started(run_type, started_at_utc)`
- `INDEX idx_lrr_range(from_utc, to_utc)`

Legacy `buyer_debit_credits` from v0.2 is deprecated after MIG-005-009. New rows MUST write NULL to the deprecated column when it exists and MUST write `buyer_equivalent_credits`.

### 4.7 Table `ledger_config_snapshots`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `effective_at_utc` | TEXT | NOT NULL | first timestamp covered by this config | insert only |
| `config_hash` | TEXT | NOT NULL | canonical hash of applied SPEC-005 config | insert only |
| `provider_share_bps` | INTEGER | NOT NULL CHECK(provider_share_bps BETWEEN 0 AND 10000) | provider share snapshot | insert only |
| `global_multiplier_ppm` | INTEGER | NOT NULL CHECK(global_multiplier_ppm >= 0) | multiplier snapshot | insert only |
| `rate_card_json` | TEXT | NOT NULL | canonical rate-card JSON | insert only |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |

Indexes and uniqueness constraints:
- `INDEX idx_lcs_effective_at(effective_at_utc)`

**Snapshot immutability is by-convention, not DB-enforced (v0.6 reconciliation).** Earlier drafts
specified `UNIQUE(config_hash)`; the **shipped** schema deliberately has **no** uniqueness or
immutability constraint on `ledger_config_snapshots`, and a migration removes the legacy unique index
(`store.go`) so that an unchanged config re-inserts an identical-hash snapshot on each startup (this is
required by the append-on-restart behavior). Insert-only immutability of the **priced values**
(`rate_card_json`, `provider_share_bps`, `global_multiplier_ppm`) is therefore a **convention** the
coordinator upholds; it is not a database guarantee. The one exception is a startup **normalization**
that may `UPDATE ledger_config_snapshots.effective_at_utc` to a canonical timestamp format (`store.go`)
— this preserves the same semantic instant and never changes a priced value. No remote or API path
mutates a snapshot, so the absence of a DB constraint is defense-in-depth drift rather than a
demonstrated risk. Recovery snapshot **selection** follows the identity-first precedence below (and
§10.2/§10.4), not a bare `effective_at_utc` ordering.

The coordinator MUST insert a config snapshot on startup and whenever a valid SPEC-005 config reload is acknowledged.
Recovery prices historical rows from the **exact `ledger_provider_identity_snapshots.config_snapshot_id`** the row was priced under at insert **when that id is present** (all rows, cache and non-cache); the timestamp-qualified "latest snapshot whose effective_at_utc ≤ request_log.ts_utc" rule is the **fallback used only when that id is absent** (§10.2/§10.4). A positive first-attempt cache row is the exception that does **not** fall back — it quarantines `missing_cache_config_snapshot` when the exact id is absent.
If no snapshot can be selected for a recoverable row, recovery MUST quarantine instead of pricing with current config.

### 4.8 Table `ledger_provider_identity_snapshots`

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `request_id` | TEXT | NOT NULL | joins request_log.request_id | insert only |
| `attempt_n` | INTEGER | NOT NULL CHECK(attempt_n >= 0) | zero-based attempt ordinal | insert only |
| `provider_assigned_id` | TEXT | NOT NULL | session-scoped serving provider id | insert only |
| `provider_id` | TEXT | NOT NULL | stable SPEC-002 FR-R3 provider id | insert only |
| `resolved_from` | TEXT | NOT NULL CHECK(resolved_from IN ('pool_entry','response_header','admin_recovery')) | identity source | insert only |
| `pool_session_started_at_utc` | TEXT | NULL | active session start if known | insert only |
| `config_snapshot_id` | INTEGER | NULL CHECK(config_snapshot_id IS NULL OR config_snapshot_id > 0) | `ledger_config_snapshots.id` the row was priced under; §5.5/§7.5b use it to reconstruct the historical cache-hit rate during verified-receipt re-pricing | insert only |
| `provider_reported_prompt_tokens` | INTEGER | NULL CHECK(provider_reported_prompt_tokens IS NULL OR provider_reported_prompt_tokens >= 0) | prompt count attributed to the provider before the §5.3.2 bound — the provider's reported value, or the coordinator's `estimateTokens(req.raw)` substitution when omitted (diagnostic; mirrors the `ledger_request_credits` column, §4.3) | insert only |
| `created_at_utc` | TEXT | NOT NULL | creation time | insert only |

Indexes and uniqueness constraints:
- `UNIQUE(request_id, attempt_n, provider_assigned_id)`
- `INDEX idx_lpis_request(request_id, attempt_n)`
- `INDEX idx_lpis_provider(provider_id, created_at_utc)`

The hot path MUST write this snapshot in the same SQLite transaction as request_log, ledger_request_credits, and ledger_operator_credits.
Provider-not-reached rows with provider_assigned_id NULL MUST NOT write an identity snapshot.
Recovery MUST use this snapshot when request_log lacks stable provider identity.

### 4.9 Migration ordering

- MIG-005-001 creates ledger_request_credits.
- MIG-005-002 creates ledger_operator_credits.
- MIG-005-003 creates ledger_payout_ready.
- MIG-005-004 creates ledger_reconciliation_runs.
- MIG-005-005 creates ledger_config_snapshots.
- MIG-005-006 creates ledger_provider_identity_snapshots.
- MIG-005-007 validates request_log columns by read-only introspection.
- MIG-005-008 extends `ledger_reconciliation_runs.run_type` to include
  `spec_007_claim` as a reserved enum value for a future payout-rail spec.
- MIG-005-009 adds `ledger_reconciliation_runs.buyer_equivalent_credits INTEGER`, backfills it from `buyer_debit_credits`, and deprecates `buyer_debit_credits` as write-NULL for new rows.
- MIG-005-010 creates `ledger_quarantine_resolutions` per §4.10
  (SPEC-005 v0.4, issue #169). The migration MUST be `CREATE TABLE IF
  NOT EXISTS` + `CREATE INDEX IF NOT EXISTS` only — no backfill, no
  touch on existing ledger_request_credits rows. Idempotent under
  re-run (production restart). On a fresh coordinator install the
  table is created empty; on an upgrade install no pre-v0.4
  quarantine row carries a resolution row, which is the intended
  v0.4 semantic (operator MUST issue the resolution explicitly per
  §11.6).
- MIG-005-011 widens `ledger_quarantine_resolutions` for v0.5
  (issue #253): `resolution_kind` permits `force_void` and
  `force_credit`; `UNIQUE(request_credit_id)` is removed;
  `force_credit_matures_at_utc` and `correction_deadline_at_utc` are
  present; `idx_lqr_request_latest` exists. This migration MUST run
  transactionally. On SQLite versions where altering CHECK/UNIQUE
  constraints requires a rebuild, the implementation MUST rebuild via
  create-copy-count-check-rename inside one transaction and recover
  safely from an interrupted prior attempt before making further
  schema changes.
- No SPEC-005 migration alters request_log.

### 4.10 Table `ledger_quarantine_resolutions`

Added by SPEC-005 v0.4 (issue #169) and widened by v0.5
(issue #253) to record operator-issued resolutions for a
quarantined `ledger_request_credits` row. The base row's
`quarantined=1` marker remains immutable — this table records the
OUTCOME of operator review without violating the v0.3.3
monotonic-quarantine invariant (application-enforced; the schema
CHECK only constrains `quarantined IN (0,1)`, not the 0→1-only
transition). v0.5 supports `force_void`
and `force_credit`; force-credit rows are held from settlement until
`force_credit_matures_at_utc`.

| Column | Type | Constraint | Meaning | Update rule |
|---|---|---|---|---|
| `id` | INTEGER | PRIMARY KEY AUTOINCREMENT | local row id | insert only |
| `request_credit_id` | INTEGER | NOT NULL REFERENCES ledger_request_credits(id) | quarantined row being resolved | insert only |
| `resolution_kind` | TEXT | NOT NULL CHECK(resolution_kind IN ('force_void','force_credit')) | operator's resolution | insert only |
| `operator_id` | TEXT | NOT NULL CHECK(length(operator_id) BETWEEN 1 AND 64) | self-asserted operator identity; the SCHEMA enforces only length; endpoint-layer validation (§11.6.1, §11.6.4) is authoritative for charset, trim, and UTF-8 | insert only |
| `resolution_reason` | TEXT | NOT NULL CHECK(length(resolution_reason) BETWEEN 1 AND 500) | operator-supplied justification; SCHEMA enforces only length; endpoint-layer validation (§11.6.4) is authoritative for sanitization | insert only |
| `created_at_utc` | TEXT | NOT NULL | resolution time (RFC3339Nano) | insert only |
| `force_credit_matures_at_utc` | TEXT NULL | populated for `force_credit`; NULL for `force_void` | earliest time the force-credited row may enter `spec022_payable_request_credits` / settlement | insert only |
| `correction_deadline_at_utc` | TEXT | NOT NULL | final time an opposite-kind correction may be appended for this resolution | insert only |

Indexes and uniqueness constraints:
- v0.5 removes `UNIQUE(request_credit_id)`. The table is append-only
  history. The handler enforces the current lifecycle rule: zero or
  one initial resolution, plus at most one opposite-kind correction
  within the hold window. Readers that need current state MUST use
  the latest row ordered by `(created_at_utc DESC, id DESC)`.
- `INDEX idx_lqr_kind_created(resolution_kind, created_at_utc)` —
  covers operator-facing audit-of-resolutions browsing.
- `INDEX idx_lqr_request_latest(request_credit_id, created_at_utc DESC, id DESC)` —
  covers latest-resolution projection and current-state joins.

**Schema choice rationale (v0.4).** The separate
`ledger_quarantine_resolutions` table — instead of adding a
`resolution_kind` column to `ledger_request_credits` — exists to
preserve the v0.3.3 monotonic-quarantine invariant on the base
row. A column on `ledger_request_credits` would either need to
break the insert-only/0→1-only update rule, or would force a
schema-version bump on the base table for every future
resolution-related field. The separate table also keeps the
audit-of-resolutions browse path (`idx_lqr_kind_created`) on a
narrow table with no money-path index contention. v0.5+ may
reconsider if v0.5's expanded resolution surface (force-credit +
hold + corrective-resolution) and any future operator-lifecycle
extensions (defer, split, amend) require schema changes; until
then the simpler two-table shape stays.

**Schema invariants (v0.5).**
- v0.5 does NOT introduce an update path. The columns are insert-only.
  Mistakes are
  corrected by appending one opposite-kind corrective row inside the
  hold window, NOT by mutating prior history.
- `correction_deadline_at_utc` is set at resolution INSERT time using
  the then-effective hold duration. Later config reloads MUST NOT
  shorten or extend an already-inserted row's correction window.
- `resolution_kind` enum is constrained to
  `{'force_credit', 'force_void'}`. Additional kinds (e.g. `defer`,
  `split`) are not planned.
- The base `ledger_request_credits` row referenced by
  `request_credit_id` MUST have `quarantined=1` at resolution time.
  The hot path MUST enforce this at the endpoint layer (§11.6.2)
  BEFORE the INSERT, because a foreign-key check alone would not
  catch a non-quarantined target.
- The resolution does NOT modify the base row. Force-void remains
  non-payable. Force-credit becomes payable only when it is the
  latest resolution and its `force_credit_matures_at_utc` has elapsed.

## 5. Units and arithmetic

This section implements the locked formula, split, unit, and failed-request accounting decisions (D3)(D5)(D6)(D8) by defining integer-only request pricing, immutable split arithmetic, and the shared formula used by hot-path, recovery, and reconciliation rows.

### 5.1 Unit definition

1 credit = 1 USD micro-dollar = $0.000001.
All credit columns MUST be INTEGER.
All split fields use INTEGER basis points or INTEGER PPM.
YAML decimal multiplier MUST be converted to exact integer PPM before arithmetic.

### 5.2 Rounding rule

SPEC-005 uses round half to even.
If twice the remainder is below denominator, round down.
If twice the remainder is above denominator, round up.
If exactly half, choose the nearest even integer.
Operator credits equal gross minus provider credits so split sums exactly.

### 5.3 Closed-form request formula

The shipped formula is `ComputeCreditsWithCache` (`internal/billing/formula.go`). It applies, in
order: (1) fault/null short-circuits, (2) the completion clamp, (3) the token-validity gates,
(4) the cache-split prompt numerator, (5) the multiplier + split.

```text
# (1) short-circuits (no arithmetic on NULL operands) — EVALUATED IN THIS ORDER:
#   (1a) fault_flag = 'breaker_qualifying'  => return immediately, fault_flag stays 'breaker_qualifying'
#   (1b) usage_source = 'null_error'        => fault_flag := 'null_usage_error', return
# breaker is checked FIRST (formula.go), so a row that is both breaker-qualifying and null_error keeps
# fault_flag = 'breaker_qualifying'. Either way: gross = provider = operator = 0 (rate columns still
# snapshotted).

# (2) completion clamp — billable completion is the SMALLER of reported and byte-estimate.
#     byte_estimate = ceil(wire_bytes / tier2.output_bytes_per_token_ceiling) (default 16, §6.8),
#     except a successful non-streaming attempt with a reported completion, whose ceiling is
#     body_bytes (one byte per token, v0.6.18, §6.8).
#     The selection is BRANCHED ON usage_source (billableCompletion, formula.go):
#
#   usage_source == 'byte_estimated':
#       estimate == NULL                      => 0        (even if a reported value exists)
#       reported != NULL and reported < est   => reported (stays 'byte_estimated')
#       otherwise                             => estimate
#   usage_source == 'provider_reported':
#       reported == NULL, estimate == NULL    => 0
#       reported == NULL, estimate present    => estimate  (CLAMP: downgrade usage_source -> 'byte_estimated')
#       estimate == NULL                      => reported
#       estimate < reported                   => estimate  (CLAMP: downgrade usage_source -> 'byte_estimated')
#       otherwise                             => reported
#
# i.e. a provider_reported row whose byte-estimate is the smaller value is CLAMPED and its
# usage_source is DOWNGRADED to 'byte_estimated'; a negative reported/estimate is a null_usage_error
# (exception: on a byte_estimated row with a NULL estimate the selection short-circuits to 0 before a
# negative reported value is inspected — an edge `usageFor` construction makes effectively unreachable).

# (3) validity gates — any failure => usage_source='null_error', gross=provider=operator=0
#   - prompt_tokens, cached_prompt_tokens, effective_completion_tokens each in [0, 10_000_000]
#     (maxBillableTokens); a value <0 or >10_000_000 is a null_usage_error
#   - cached_prompt_tokens <= prompt_tokens
#   - any multiply/add below overflowing int64 is a null_usage_error (checked arithmetic)
#
# Precedence note (v0.6): for cached_prompt_tokens specifically, the §5.3.1 hot-path gate runs
# FIRST — a negative cached count or cached>prompt is classified there as
# 'invalid_cached_prompt_tokens' QUARANTINE (not null_error). The cached bounds in this gate (3)
# are therefore a defensive backstop that only fires for a code path reaching the formula without
# the §5.3.1 gate; the prompt/completion bounds and overflow checks are the primary null_error
# classifiers. Either way credits are zeroed.
#
# RECOVERY-path note (v0.6): the null_usage_error classification above is the FORMULA / hot-path
# behavior. During RECOVERY (recovery.go), an out-of-range token is intercepted BEFORE the formula and
# classified as an 'invalid_usage_tokens' QUARANTINE (not null_usage_error), but the interception is
# NARROWER than the formula gate (recovery.go invalidRecoveryToken/Estimate/Completion):
#   - prompt <0 or >10_000_000            => invalid_usage_tokens (always)
#   - estimate <0 or >10_000_000          => invalid_usage_tokens (always)
#   - completion <0                       => invalid_usage_tokens (always)
#   - completion >10_000_000              => invalid_usage_tokens ONLY IF there is no valid in-range
#       estimate; WITH a valid in-range estimate the completion is CLAMPED to that estimate and priced
#       normally (mirrors the §5.3 billableCompletion clamp) — e.g. completion=10_000_001, estimate=2
#       prices at 2, it is NOT quarantined.
# An invalid_usage_tokens quarantine shares the same two recovery subpaths as the cache quarantines
# (§2.7): flag-only on a pre-existing row (stored credits RETAINED — the §2.7 deviation) or
# insertQuarantineTx on a new row (zero credits, no operator row). So the "out-of-range => null_error"
# rule holds for the formula path; recovery reconciles the same condition as invalid_usage_tokens.

# (4) cache-split prompt numerator (SPEC-024, folded in)
uncached_prompt_tokens = prompt_tokens - cached_prompt_tokens
prompt_numerator = uncached_prompt_tokens * prompt_rate_per_mtok
                 + cached_prompt_tokens   * effective_prompt_cache_hit_rate_per_mtok
# effective_prompt_cache_hit_rate = prompt_cache_hit_credits_per_mtok if configured
#   (or explicitly 0, or if prompt rate is 0); OTHERWISE defaults to prompt_rate_per_mtok
#   (cached tokens billed at the FULL prompt rate — no discount unless configured, §5.5)

# (5) numerator, multiplier, split
base_numerator = prompt_numerator + effective_completion_tokens * completion_rate_per_mtok
rate_scaled_numerator = base_numerator * global_multiplier_ppm
gross_credits = round_half_even(rate_scaled_numerator, 1_000_000 * 1_000_000)
provider_credits = round_half_even(gross_credits * provider_share_bps, 10_000)
operator_credits = gross_credits - provider_credits
```

When `usage_source = 'null_error'`, any of `prompt_tokens`, `cached_prompt_tokens`, and
`completion_tokens` MAY be NULL. The row MUST set `gross_credits = 0`, `provider_credits = 0`, and
`operator_credits = 0` before the formula evaluates; the formula MUST NOT be evaluated on NULL
operands. Fault (`breaker_qualifying`) and null-error overrides set gross/provider/operator to 0
before split (the rate/multiplier/share columns are still snapshotted for audit).

**NULL `prompt_tokens` on a non-null-error row (v0.6).** The §5.3 formula treats a NULL
`prompt_tokens` as **`COALESCE(prompt_tokens, 0)` = 0** (`ComputeCreditsWithCache`, `formula.go`): the
prompt numerator contributes 0 and a present `completion_tokens` is still billed. **But on the paths
that would otherwise reach the formula with a nil prompt, the server substitutes an estimate first**
(§5.3.2): when the prompt count is absent and the row is a `byte_estimated` completion or a `502`/`504`
with no error code, `server.go` sets `prompt_tokens = estimateTokens(req.raw)` **before** billing — so
those rows charge the coordinator's prompt estimate, not zero, and the estimate is recorded in
`provider_reported_prompt_tokens`. The genuine `COALESCE(0)` completion-only path is therefore the
**residual** case: a provider-reported row whose prompt was omitted with no substitution trigger (no
estimate, not 502/504) — it bills completion alone and is not an error. It is distinct from
`null_error`, where the whole row zeroes.
Recovery rows MUST use the `ledger_config_snapshots` row selected by section  10.4; they MUST NOT
price historical rows from current coordinator.yaml when a historical snapshot is required.

**Clamp provenance (runbook item 2 / audit H1).** The `min(reported, byte_estimate)` clamp with a
`byte_estimated` usage-source downgrade means an honest provider-reported completion larger than
`ceil(wire_bytes/16)` is billed at the byte estimate. The 2026-07-11/07-12 production-ledger G1
probe measured this as negligible (~3–5% of reported rows bound, ~1-token median loss, ~$0.001
provider credit over 35 days), so v0.6 documents the shipped `/16` divisor and clamp rather than
reverting it; any future change to the divisor or the clamp direction is a money-path decision that
MUST re-run the G1 probe and append a `beta/DECISION_CRITERIA.md` entry.

**Ceiling of a reported completion (v0.6.31).** `/16` applies only to an attempt that reports no
completion count. A reported count is bounded by the generated text (§6.8). Generated text is never
stored, so the probe behind this basis counts text with the served models' own tokenizers: 5,136
samples of prose, code, JSON and 22 other kinds of text in 4 tokenizers, none clamped.

### 5.3.1 Cache-eligibility gating and NULL semantics (SPEC-024 §14, folded in)

`cached_prompt_tokens` is a nullable optimization signal, and the cache **discount** is applied by
the formula only for a row that has passed a coordinator eligibility gate on the hot path
(`normalizeCachedPromptTokens`, `internal/billing/hotpath.go`) **before** §5.3 runs. The gate,
applied in order:

1. **NULL** `cached_prompt_tokens` — no cache term. The formula treats a NULL as **`COALESCE(cached,
   0)`**: `uncached = prompt_tokens`, no cached numerator, and the row bills **identically to
   pre-SPEC-024** (a legacy / non-cache row is unaffected — implementations MUST NOT null-propagate).
2. **Invalid** — `cached < 0`, or `prompt_tokens` NULL, or `cached > prompt_tokens` — the row is
   **quarantined** with `quarantine_reason = 'invalid_cached_prompt_tokens'`, `cached` is cleared,
   and credits are **zeroed** (`quarantined = 1`, no payable credit).
3. **Retry** (`attempt_n > 0`) — `cached` is cleared (set NULL); the row is priced **fully at the
   prompt rate** (cache reuse is trusted only on the first attempt). Not quarantined.
4. **Authenticated conversation key** (coordinator saw `X-MacProvider-Internal-Conv` or
   `X-MacProvider-Internal-Conv-Cache`, and forwarded the key to the provider) — valid
   `cached` is kept and the §5.3 cache split applies. The trusted gateway derived this key from
   the authenticated account; sticky affinity is not required for the provider's
   first-attempt report of reuse under that key (v0.6.30).
5. **No key, or a withheld key**, and `sticky_result != "hit"`: a **positive** `cached` is
   **quarantined** with `quarantine_reason = 'ambiguous_cache'` and credits **zeroed**. A zero
   `cached` is simply cleared (no discount, not quarantined).
6. **Sticky hit, first attempt, valid** — `cached` is kept and the §5.3 cache split applies.

So the cache discount is earned on an `attempt_n = 0`, valid-`cached` row with either
`sticky_result = "hit"` or an authenticated conversation key. Every other case is
priced at the full prompt rate or **quarantined to zero payable credit** — never a
partial/ambiguous discount. This is the SPEC-024 §14 (FR-CI11/CI11a/CI12/CI13) coordinator
cross-check, now normative here. (A `cached_prompt_tokens > prompt_tokens` value is additionally
rejected by the DB CHECK, §4.3.)

**Cache-hit-rate ceiling (config-validated).** `prompt_cache_hit_credits_per_mtok` MUST satisfy
`0 <= prompt_cache_hit_credits_per_mtok <= prompt_credits_per_mtok` for every rate-card row,
enforced at config load (`internal/config/config.go`); a cache-hit rate above the prompt rate, or
negative, fails startup. So a cached token can never be billed **higher** than an uncached one — the
cache split can only reduce or hold cost, never increase it. Combined with the §5.5 default (unset ⇒
full prompt rate), cache accounting is bounded in `[0, prompt_rate]` per token.

**Directionality limit — under-reporting is not detectable (v0.6, honest disclosure).** The §5.3.1
gates and the §14 coordinator cross-check only constrain the **over**-reporting direction (a positive
`cached_prompt_tokens` on a route the coordinator cannot corroborate is quarantined). They do **not**
detect **under**-reporting: a provider that actually reused its KV cache but reports
`cached_prompt_tokens = 0` or omits the field is priced with **no discount** — every prompt token
bills at the full prompt rate (NULL ⇒ COALESCE(0), §5.3). This **over**-credits that provider (and
mirrors into buyer **over**-charge) by the configured prompt-rate/cache-rate delta, and verified
receipts cannot repair it because the receipt schema carries no cached-token count (§7.5b). This is an
accepted residual of provider-self-reported cache reuse, not a solved property; it bounds buyer harm
only by the size of the configured cache discount. (SPEC-024 §7 fraud model / §13 threat model own the
non-billing framing.)

**Fallback quarantine-preservation invariant (v0.6) + known code gap.** The eligibility gate MUST run
against the **same** prompt bound used for billing so that a cached count exceeding the *bounded*
prompt is caught as `invalid_cached_prompt_tokens`. **Known shipped gap (carried code follow-up):**
the request-log cache fields are currently computed against the *un*bounded prompt, and on a hot-path
**fallback** the prompt is lowered but a now-over-bound cached count is **cleared without recording
the quarantine reason** (`hotpath.go` fallback path), so recovery can create ordinary payable credits
for such a row (e.g. prompt 1000 → bound 500, cached 600 should zero-quarantine but can pay 500 +
completion). This is a **code** defect, not intended behavior; the invariant above is normative and
the fallback path MUST be fixed to preserve the quarantine. Tracked as a money-path code follow-up
(does not block this spec-reconciliation PR; pre-existing to this change).

### 5.3.2 Charged-vs-reported prompt-token bounding (v0.6)

The prompt count the formula prices is bounded above by a coordinator-side estimate, analogous to the
§5.3 completion clamp. The hot path (`boundProviderReportedPromptTokens`, `internal/billing/hotpath.go`)
applies, in order:

1. **Independent estimate.** The coordinator estimates the request's prompt tokens from the buyer
   request at routing time — `PromptTokenUpperBound = estimateTokens(req.raw) + 64`
   (`internal/buyer/server.go`), where `estimateTokens ≈ len(req.raw)/4`. This is a **loose heuristic
   upper bound**, not a tokenizer-exact count: `req.raw` is the whole request JSON (whitespace,
   non-model fields, formatting). The byte heuristic can overestimate or underestimate the true
   prompt count; role markers and default system prompts added by the model's chat template can
   put short prompts above the bare estimate. The fixed 64-token allowance matches the gateway's
   template headroom and applies only to the cap, never to the substituted billable estimate.
   Token-dense prompts or larger templates can still exceed this heuristic cap. Relay-blind
   requests instead retain the buyer-authorized `InputTokenUpperBound` from their reservation;
   the coordinator cannot inspect their encrypted prompt or enlarge the signed reservation cap.
2. **Provider-attributed prompt (`provider_reported_prompt_tokens`).** This column holds the prompt
   count **attributed to the provider**, which is the provider's own reported value **when present**.
   When the provider omits the prompt count on a path that still bills prompt — an estimated-completion
   (`byte_estimated`) row or a `502`/`504` with no usage — the coordinator **substitutes**
   `estimateTokens(req.raw)` as the prompt (`server.go` `logAttemptWithReceiptState`) **before** the
   hot path, and that substituted estimate is what is copied into `provider_reported_prompt_tokens`. So
   this column is "the prompt count the coordinator attributed to the provider (reported-or-substituted)",
   **not** strictly a raw provider wire value; it is never zeroed by this step.
3. **Billable cap.** If the attributed prompt exceeds the estimate the charged value is lowered to the
   bound — `charged_prompt = min(provider_reported_prompt_tokens, PromptTokenUpperBound)` — and the
   bounded value is stored as **both** `prompt_tokens` (the §5.3-priced value) and
   `charged_prompt_tokens`. A `warn` log records any row where the bound reduced the charge. When the
   coordinator has no estimate (`PromptTokenUpperBound == NULL`, e.g. legacy/recovery rows) or no
   attributed prompt, the value passes through **unbounded**.

This is a **money-affecting** normalization that caps *gross* prompt over-reporting: a provider claiming
far more prompt tokens than `estimateTokens(req.raw) + 64` is billed only for that heuristic bound. It is **not** a
tight anti-inflation guarantee — because the ordinary chat bound is `estimateTokens(req.raw) + 64` rather than a tokenizer count, a dishonest
provider retains **slack** to inflate the prompt report up to the heuristic, and NULL-bound
(legacy/recovery) rows are not capped at all. A conforming implementation MUST price the bounded
`prompt_tokens`, MUST NOT price a value above `PromptTokenUpperBound` when a bound exists, and MUST
record the raw-or-substituted attribution in `provider_reported_prompt_tokens`. (§7.5b applies the same
`min(receipt, existing)` discipline again at verified-receipt finalization.) Provider **under**-reporting
of prompt tokens is not corrected here (see the §5.3.1 cache-under-reporting disclosure for the
analogous provider-favorable direction).

### 5.4 Worked examples

- 200 with 1000 prompt and 2000 completion tokens on 7B rates: gross=5000, provider=4500, operator=500.
- 502 prompt-only with 1000 prompt tokens on 7B rates: gross=1000, provider=900, operator=100.
- Null usage error path: gross=0, provider=0, operator=0.
- Unknown model: the configured `default` rates are snapshotted (the code default 500000 prompt and 1000000 completion applies only when `coordinator.yaml` omits the row; the shipped yaml carries the SPEC-023 §3.3.2 rule-8 minimum, 13500/27000 since 2026-11-30). Recovery's pre-2026-08-05T05:21:11Z served-alias carve-out matches only the historical 500000/1000000 those rows were billed at.
- global_multiplier 0.5: parse to 500000 PPM before the formula.
- **Cache split (no configured cache-hit rate):** 1000 prompt of which 400 `cached_prompt_tokens`, 7B rates, no `prompt_cache_hit_credits_per_mtok`. Cached tokens default to the full prompt rate, so `prompt_numerator = 600*1_000_000 + 400*1_000_000 = 1000*1_000_000` — identical to no cache split. Cache accounting is a no-op on cost until a discount rate is configured.
- **Cache split (discount configured):** same row with `prompt_cache_hit_credits_per_mtok = 250000`. `prompt_numerator = 600*1_000_000 + 400*250_000 = 700_000_000` — the 400 cached tokens billed at ¼ the prompt rate.
- **Completion clamp:** provider reports 5000 completion tokens but `estimated_completion_tokens = ceil(wire_bytes/16) = 4200`. Billable completion clamps to 4200 and `usage_source` is recorded as `byte_estimated`.
- **10M cap:** a row with `prompt_tokens = 10_000_001` (or a cached/completion field over 10M) is `null_usage_error` with gross=provider=operator=0 **in the formula path**. Exception: a `completion_tokens` over 10M is first subject to the §5.3 completion clamp — with a valid in-range `estimated_completion_tokens` the completion is clamped to the estimate (and priced) before the 10M gate sees it, so it is not a `null_usage_error`. During recovery the same case is `invalid_usage_tokens` only when no in-range estimate exists (§5.3 recovery note).

## 5.5 Model-key normalization and rate-card resolution

Rate lookup (`RateFor`, `internal/billing/formula.go`) resolves a request `model` string against
the **active money table** (MoneyTable-A: coordinator.yaml, parity-checked against the signed feed;
MoneyTable-B: verified signed `rate-card.json` bytes, the same bytes `/v1/rate-card` serves) in this
order, stopping at the first hit:

1. **Exact** `model` key.
2. **Normalized** key via `NormalizeModelKey(model)` (below), if it differs from `model`.
3. **`default`** rate-card row.
4. **Empty** entry (all-zero rates) if there is no `default` — priced at zero. (§13.x requires a
   `default` row at config load; cold start without one fails.)

The `rate_card_normalized` structured log is emitted **only when normalization changed the input**
(`NormalizeModelKey(model) != model`) and a fallback tier was used; an exact hit on the original key
logs nothing. Its `matched` field carries the **actual matched key** — the normalized key string on
a normalized hit, `"default"` on the default fallback, or `""` when nothing matched — not a literal
tier name.

`NormalizeModelKey(model)`:

1. Lowercase and trim whitespace.
2. If the key has a `<namespace>/` prefix and `<namespace>` is a **known** namespace
   (`mlx-community`, `openai`, `google`, `meta-llama`, `nvidia`, `qwen`), strip the prefix
   (recording the stripped namespace).
3. Strip a trailing quantization suffix — one of `-mxfp4-q8`, `-4bit`, `-8bit`.
4. Apply canonical remaps (exact, from the shipped `switch`):
   - stripped namespace was exactly `meta-llama` **and** the remaining key starts with `llama-`
     → `meta-llama/<key>`;
   - else the key starts with `meta-llama-` → `meta-llama/` + (key with the `meta-` prefix removed);
   - else the key starts with `nvidia-nemotron-` → key with the leading `nvidia-` removed;
   - else the key starts with `gpt-oss-` → `openai/<key>`;
   - otherwise the stripped key unchanged.
   **A bare `llama-…` key (no `meta-llama` namespace and no `meta-llama-` prefix) is NOT remapped** —
   it falls through unchanged, so it resolves to its own rate-card row or `default`, not
   `meta-llama/…`.

Normalization affects **only rate-card lookup**; the original `model` string is stored verbatim in
`ledger_request_credits.model`. The resolved **prompt and completion** rates are snapshotted as the
`prompt_rate_per_mtok` / `completion_rate_per_mtok` columns (§4.3); the **cache-hit** rate has no
dedicated column — it is captured only inside the full rate-card JSON in
`ledger_config_snapshots.rate_card_json` (§4.7), which a request row is tied to through the
`config_snapshot_id` linkage (§4.8), so historical cache-rate reconstruction goes through the
config snapshot, not `ledger_request_credits`.

## 5.6 Signed rate-card feed is the authoring source of truth (v0.6.7)

**Scope note (v0.6.34).** R011 and R013 govern the per-million-token request money table. The §2.1e per-unit media table (`billing.media_rate_card`) is outside them until a signed media feed exists (a SPEC-023 FeedSchema change). Until then it is a reviewed coordinator config change, and each media hold freezes its unit price and table digest.

**SPEC-005-R011.** Per-model credits are **authored** from one OpenRouter snapshot (SPEC-023 §3.3.2) and **published** in the signed `rate-card.json` feed.

**MoneyTable-A:** signed feed is the authoring source of truth. yaml is a required byte-parity copy of every per-model row **including `default`** (SPEC-023 §3.3.1 rule 9). `RateFor` still reads yaml. Process MUST refuse to start if yaml disagrees with the verified signed feed on any key, `default` included. Missing or extra yaml keys fail.

**MoneyTable-B (separate coordinator PR):** `RateFor` and `InsertConfigSnapshot` MUST use the verified signed-feed bytes. yaml MUST contain `rewards.rate_card.default` and globals only. Extra per-model yaml keys fail config load. If the signed feed is missing or unverified, do **not** bill from yaml per-model rows — fail closed.

Lookup **order** (§5.5) is unchanged. Ledger snapshots still freeze resolved rates. Unknown models still fall back to `default`. Small-dense overlays MUST NOT appear as yaml-only rates. The engine MUST NOT apply. A snapshot whose digest-bound ranking window is older than 48 hours MUST NOT mint a new signed cut.

**SPEC-005-R013 — A MoneyTable-A price change is one reviewed, signed, reversible transaction.** While MoneyTable-A is in force (R011), the coordinator MUST uphold the invariants below at every instant — forward activation, rollback, boot, and crash — and MUST change the request money table only through the path they describe. The operator lane that performs such a change is SPEC-023-R019; this requirement owns the money semantics, SPEC-023-R019 owns the host procedure.

1. **Single runtime change path.** Outside a process start, the MoneyTable-A request table MUST change only through one SIGHUP that loads a verified signed `rate-card.json` together with base-yaml `rewards.rate_card` rows that match it under SPEC-023 §3.3.1 rules 4 and 9 (the reviewed block, taken verbatim from the release commit — SPEC-023-R019). A reload that fails any check, parity included, MUST keep the prior request table and the prior served card (§13.2 "invalid reload keeps prior valid config"). A process start applies the same parity check to the on-disk pair and MUST refuse to start on a mismatch (R011).
2. **I1 — Billing integrity.** Every request-credit row MUST be priced by a table that (a) passed the runtime rate-card parity check against a signed card verified in the same load — `usd_per_million_credits`, per-row `provider_share_bps` / `global_multiplier_ppm`, row-set equality in both directions, the settlement lookup, and alias drift; (b) was committed as a `ledger_config_snapshots` row (§4.7) before it could price any request; and (c) is the table named by the row's linked `ledger_provider_identity_snapshots.config_snapshot_id` (§4.8). The order is parity → snapshot commit → publish. A crash between commit and publish MAY leave an unreferenced snapshot row; it MUST NOT leave any request priced by a table that was never published. No path MAY make the coordinator bill a table that has no parity-matching signed card.
3. **I2 — Coordinator publication.** After parity passes, the request-pricing table (rows, multiplier, share, `usd_per_million_credits`, snapshot id) and the coordinator-served signed card (`/v1/rate-card` and `/v1/rate-card.sig`) MUST switch in one critical section. Every request-pricing read — the rate row, multiplier, share, and snapshot id resolved together, before the billing write begins — and every served-card read MUST be ordered entirely before or entirely after that switch, so no request is priced at a table the coordinator is not serving at that instant. The critical section MUST contain only in-memory assignments; feed loading, snapshot commit, and response I/O run outside it. Bytes already read and in flight, and downstream cached copies (I3), MAY trail the switch and are informational.
4. **I3 — Downstream convergence** is bounded only on the path stated in §13.2 and is otherwise informational. A slow downstream cache is never a billing fault and MUST NOT by itself cause a correct price change to be rolled back.
5. **Globals stay runtime-lane.** `usd_per_million_credits` (the USD peg, `stats.rollup.usd_per_million_credits`), `rewards.provider_share` / per-row `provider_share_bps`, and `rewards.global_multiplier` / per-row `global_multiplier_ppm` MUST NOT change through the catalog-content lane; they change only through a coordinator runtime release. The `default` row MUST NOT be removed (§13.2 cold-start rule).
6. **I4 — Disk pair.** Outside a journaled pricing transaction (SPEC-023-R019), the on-disk base-yaml `rewards.rate_card` MUST equal the on-disk `current` signed card under parity. Inside one, exactly two mixed intervals MAY exist, each inside one host script: forward, between the yaml install and the `current` swap; rollback or recovery, between the yaml restore and the `current` restore (restore order is always yaml, then `current`, then the retained window). A process start inside a mixed interval fails boot parity closed — an outage, never mis-billing — and pre-start recovery restores the prior pair.
7. **Rollback is the same transaction reversed.** Restoring the prior pair is itself a MoneyTable-A change under rules 1–6: the prior yaml rows and the prior signed card are restored, one SIGHUP applies them, and the reload inserts a new snapshot row whose table equals the prior table. Rollback MUST NOT delete, edit, or re-point earlier snapshot rows or request rows.
8. **I5 — History.** A price change MUST NOT re-price earlier requests. `ledger_request_credits` rates and credits are frozen at record time (§4.3; the §7.5/§7.5b exceptions are unchanged), recovery prices from the historical snapshot (§4.7, §13.2), and wholesale statements price each row at its own generation (§11.7).

Invariant check: every `ledger_config_snapshots` row inserted by a pricing reload equals a reviewed table (the candidate or the prior), and every provider-bound request row links to a snapshot id whose table was published when the row was priced.

### 5.6.1 SIGHUP-reloadable `billing.routed_rate_card` (routed-only API models)

Routed-only API models (models not present in `autotune-candidates.json` or the signed `rate-card.json` feed) MAY be priced under `billing.routed_rate_card` (`map[string]RateCardEntry`, SIGHUP-reloadable) without re-cutting the Ed25519-signed MLX catalog bundle.
- **Strict native parity & collision guard:** `ValidateRuntimeRateCardParity` continues to enforce 1:1 signed parity between `rewards.rate_card` and `rate-card.json` for all native models and `default`. Config validation and SIGHUP/boot feed validation MUST fail closed if any key in `billing.routed_rate_card` is non-lowercase/untrimmed/`default`/overlong, has negative rates or `prompt_cache_hit_credits_per_mtok > prompt_credits_per_mtok`, or collides with any key (or normalized/alias form) in `rewards.rate_card`, `autotune-candidates.json`, or `rate-card.json`.
- **Snapshot & settlement invariant:** `EffectiveRewardsConfig(rewards, routed_rate_card)` merges `billing.routed_rate_card` into the `ledger_config_snapshots.rate_card_json` row and `AppliedEconomics.RateTableSHA256` at boot and SIGHUP (without mutating `rewards.rate_card`), while `AppliedEconomics.SignedRateCardSHA256` continues to record the SHA-256 of the signed `rate-card.json` feed verbatim. In-flight request pricing resolves `RateForWithRouted` (native `rewards.rate_card` first, then `billing.routed_rate_card`, then `rewards.rate_card["default"]`) and `buyer.Server.PublishEconomicsWithRouted` swaps `routedRateCard` atomically under `economicsMu` after snapshot commit.
- **Identical-overlap handoff (moving a routed model out of the signed card):** the one tolerated collision is a `billing.routed_rate_card` key `k` that equals a `rewards.rate_card` key exactly, whose row is identical to `rewards.rate_card[k]` (all three rates, with the cache-hit rate spelled or omitted alike), that is not an `autotune-candidates.json` key, model id or alias, and whose every colliding token is claimed only by `rewards.rate_card[k]` and the signed row runtime parity ties to it. `rewards.rate_card` wins every lookup, so prices and the merged `RateTableSHA256` are unchanged. A later pricing release then removes `k` from `rate-card.json` and `rewards.rate_card` with no effective price change: the pricing lane's effective-price diff and `--resolve-model-names` judge moves on the merged table (signed rows plus the live, base-owned `billing.routed_rate_card`), while its `rows` diff still lists the signed-row removal. `pricing_guard` judges the signed rows, with a handed-off row counted as its routed row so that the handoff is no removal; routed-only rows stay outside its floor and ceiling. The preflight requires the script's effective-table digest to equal the dry-load `rate_table_sha256`. Any non-identical overlap still fails closed. The checks are split: `Config.Validate` sees only the config, so it checks the exact key, the identical row and that `rewards.rate_card[k]` is the sole rewards claimant. The conditions on `autotune-candidates.json` and on the signed row are checked by the feed validator (`ValidateRoutedRateCardAgainstFeeds`) at boot and on every SIGHUP, before a routed card is applied. A config-only validation (for example a dry load without feeds) is therefore not the full guarantee.

### 5.6.2 Malibu Plans Fleet/Routed Parity, Hardware-Class Share Schedules, & Long-Context Prefill Tiers (`malibu-core#40`)

- **Malibu Plans fleet/routed parity:** Active Malibu Plans tiers (`starter` -> `t1`; `builder`, `pro`, `max` -> `t2`) apply their member wholesale rate overrides uniformly across both routed billing (`routed_billing.go`) and fleet hot-path settlement (`hotpath.go`, non-pool-manifest authenticated account requests) via the shared `applyWholesaleRateOverride` floor (`min(normal, wholesale)` per leg, `effectiveMultiplierPPM = 1_000_000`) so members never pay more than PAYG on either lane. With `member_tiers` enabled, member-tier discounts combine with these rates per §5.6.3.
- **Optional hardware-class provider share overrides (`billing.hardware_class_provider_shares`):** Optional map from canonical hardware class (`apple_silicon`, `nvidia_gpu`, `tee_enclave`, duplicate normalized keys rejected) to provider share in `[0.0, 1.0]` (`ResolveProviderShareBps`, SIGHUP-reloadable via `Store.SetHardwareClassProviderShares`). Fleet hot-path settlement auto-classifies verified NVIDIA loopback as `nvidia_gpu` and native MLX as `apple_silicon` (with `tee_enclave` applied when `HotPathInput.HardwareClass` is explicitly set). When unset or absent for a class, `rewards.provider_share` (default `0.90`, `9000` bps) applies unchanged. Lives under `billing` so `GET /v1/rate-card` and `/v1/rate-card.sig` remain byte-exact.
- **Optional long-context prefill tiers (`billing.long_context_prefill_tiers`):** Optional strictly ascending slice of `{min_prompt_tokens > 0, prompt_multiplier_ppm in [1_000_000, 10_000_000]}` entries (`ApplyLongContextPrefillTier`, SIGHUP-reloadable via `Store.SetLongContextPrefillTiers`). Applied uniformly across fleet settlement (`hotpath.go`, excluding pool-manifest/pool routes) and routed billing (`AdmitRoutedHold` reserves the worst-case bound for `MaxPromptTokens` while keeping base rates on the hold, and `CloseRoutedHold` prices actual `PromptTokens` capped at `BoundCredits` so buyers never overpay when actual prompt tokens fall in a lower tier). Prompt (and prompt cache-hit, clamped `<= prompt`) rates scale by the highest matching tier's `prompt_multiplier_ppm / 1_000_000` (RoundHalfEven) while completion rates remain unchanged. Empty/nil keeps flat per-token pricing unchanged.

### 5.6.3 Member tiers for pay-as-you-go (`member_tiers`)

- **Tier.** An account's 30-day total is the sum of its paid deposits (`prepaid_payments` rows with `status = 'credited'`, at `closed_at_utc`) over the last 30 days. A card deposit counts net of `prepaid_stripe_payments.refunded_credits` and not at all while a dispute on it is `open` or `lost`. Promo, affiliate and free credits are not deposits. Unlimited Plan fees are ignored: a deposit counts even when later spent on an Unlimited fee. Thresholds: `starter` 9,000,000, `builder` 19,000,000, `pro` 49,000,000, `max` 149,000,000 credits.
- **Reach and keep.** A tier is reached at a deposit when the 30-day total ending at that deposit (deposits in `(t - 30d, t]`) is at or above its threshold, and stays active for 30 days from that deposit; every such deposit restarts the 30 days (for example, $149 on day 1 and $1 on day 29 keep `max` to day 59). The active tier is the highest one reached in the last 30 days, until its latest reach plus 30 days. Deposits aging out of the total never end a tier early; a refund or open/lost dispute that removes the deposit does (a `warning_closed` inquiry settles as `won`, restoring the deposit net of refunds; `refund_deferred_credits` tracks refund slices absorbed by open/lost disputes and `dispute_frozen` stays `1` while any `open` or `lost` dispute exists), because tiers are recomputed from the net deposits on every lookup. A lookup reads at most the 1,000 newest credited deposits by `closed_at_utc` in `[now - 61d, now + 1s]`, through partial index `idx_prepaid_payments_account_credited_closed` and unconditional `idx_prepaid_stripe_disputes_acct_pi_status`; past that, older ones are left out, which can only lower a tier (an account topping up more than 1,000 times in 61 days may show a lower tier than its deposits reach).
- **Pricing.** While a tier is active, a request on a model in `member_tiers.models` (matched after §5.5 normalization) bills each of prompt, cache-hit (preserving explicit `0` cache-hit rates on the fleet lane; routed lanes still apply `effectiveRoutedCacheRate`) and completion at the multiplier-scaled pay-as-you-go rate times `(10000 - discount_bps[tier]) / 10000`, rounded down (overflow-safe `math/big`), never below 1 credit for a non-zero rate, with `global_multiplier_ppm = 1_000_000` on the charge. The discount applies on the fleet hot path (persisting `member_pricing_applied = 1`, `prompt_cache_hit_rate_per_mtok`, and `prefill_multiplier_ppm` on `ledger_request_credits` so `recovery.go` and verified-receipt enforce sync in `settlement_receipts.go` / `ceiling_restatement.go` reconcile existing rows deterministically against the snapshot's scaled base PAYG rates and persisted `prefill_multiplier_ppm` without reading live SIGHUP config, mutable `prompt_tokens`, or mutable refund/dispute state; missing-row recovery re-inserts at current member pricing), and on routed admit, late admit and close (holds freeze the member rate at admit; late admit judges the tier at replay time), and sets `wholesale_applied = 1`. As for legacy plan rates, that flag keeps the admission not `offline_eligible` (§2.1d item 6), so a member request on a member model is not admitted offline during a coordinator outage. On routed holds, additive column `routed_holds.member_discount_bps` (`INTEGER NOT NULL DEFAULT 0 CHECK(member_discount_bps >= 0 AND member_discount_bps < 10000)`, not serialized to S2S/API JSON, no `billing_compat_contract` bump) records the tier's percentage discount only when no legacy §5.6.2 flat wholesale rate lowered any token class (prompt, cache-hit, or completion) strictly below the member-discounted rate; exact ties retain `member_discount_bps = discount_bps[tier]`. Non-offline, non-seller-served routed closes on eligible crypto USDC spend accrue affiliate commission when `!wholesale_applied || member_discount_bps > 0`, reducing the configured list-price gross margin `marginBps` (`default_routed_margin_bps` or `routed_margin_bps_by_model`) conservatively to `floor(((marginBps - memberDiscountBps) * 10000) / (10000 - memberDiscountBps))`, clamped to `0` if `marginBps <= memberDiscountBps` or `memberDiscountBps` is outside `(0, 10000)`. Legacy flat wholesale rates (`member_discount_bps = 0`), below-list multipliers (`global_multiplier_ppm < 1_000_000`, which fail closed to `member_discount_bps = 0`), offline holds (`offline = 1`, explicit `!hold.Offline` guard and `eligibleUSDC = 0`), and pre-deploy holds (defaulting to `0`) continue to accrue no affiliate commission. Members never pay more than pay-as-you-go. A legacy Malibu Plans subscription active at the time keeps the lower of its §5.6.2 wholesale rate and the member rate per token class.
- **Config.** `member_tiers: {enabled, discount_bps: {starter, builder, pro, max}, models: [...]}`, SIGHUP-reloadable. The shipped config leaves it off; production turns it on with the operator overlay, which sets the discounts and models. When enabled, every tier needs a discount in `[1, 5000]` bps that does not decrease with rank, and `models` is non-empty with no duplicates (case-insensitive). Disabled (the default) applies no member discount.
- **API.** While enabled: `POST /internal/plans/subscribe` refuses `starter`/`builder`/`pro`/`max` with `410 plans_replaced_by_member_tiers` (an unknown tier is still `400 invalid_plan_tier`; Unlimited unchanged; plans bought earlier run to their end); `GET /internal/plans/catalog` adds `member_tiers: {window_days, tiers: [{tier, min_deposit_credits, discount_bps}], models}`; `GET /internal/plans/me` adds `member: {tier, active_until_utc, deposits_30d_credits, next_tier, next_tier_shortfall_credits, discount_bps, models}`.

## 5.7 Pool-manifest trusted price source

**SPEC-005-R015.** The three rates of a verified current SPEC-042-R015 pool model entry (the `pool_model_entries/v1` extension) are a trusted price source only for a SPEC-047-R011 binding and buyer route carrying the same `pool_id`, `manifest_version`, and `manifest_core_digest`. They are creator-signed policy, not a provider-proposed price and not a global catalog rate. Global/poolless routes, other pools, catalog lookup, `RateFor`, and the `default` fallback MUST ignore them.

**Rates.** An entry carries exactly the formula's three per-million-token rates: `prompt_rate_per_mtok`, `prompt_cache_hit_rate_per_mtok`, and `completion_rate_per_mtok`, each an integer in `[0, 2^63 - 1]` (the signed 64-bit domain of `BilledRow`, `coordinator/internal/billing/formula.go`), with `prompt_cache_hit_rate_per_mtok <= prompt_rate_per_mtok`. `provider_share_bps` and `global_multiplier_ppm` are not pool-settable: they come from the signed rate card's `default` row in force when the route is quoted, exactly as for a model that falls through to `default`.

**Bounds live in coordinator config, not the rate card.** The signed rate card is a closed schema (SPEC-023 FeedSchema-A, §3.3) and the fleet CLI rejects extra keys, so it carries no pool bounds and is unchanged by this requirement. The coordinator config key `trusted_pools.pool_model_pricing_bounds` holds exactly six integers: `min_prompt_rate_per_mtok`, `max_prompt_rate_per_mtok`, `min_prompt_cache_hit_rate_per_mtok`, `max_prompt_cache_hit_rate_per_mtok`, `min_completion_rate_per_mtok`, and `max_completion_rate_per_mtok`. The object is closed: config load MUST fail (startup refuses to start; a SIGHUP reload is rejected and the prior applied config stays in force) when any key is missing, duplicated, or unknown, any value is not an integer, any value is negative, any minimum exceeds its maximum, or any maximum times 1,048,576 tokens (the largest SPEC-042-R015 `max_context_tokens`, the most prompt or completion tokens a pool-model request can legitimately carry) times `rewards.global_multiplier` in ppm overflows signed 64-bit arithmetic. The ceiling is the pool context bound rather than the per-request `maxBillableTokens` (10,000,000) because catalog rows in force already exceed the latter's per-rate limit; a provider-reported count above the context bound still meets the formula's checked arithmetic and zero-bills (§5.3 gate 3). When the bounds are unset, every pool model entry fails closed: manifest acceptance rejects any core carrying `pool_model_entries/v1`, and route reservation refuses every R011 binding. An entry is acceptable only when each of its three rates lies within the inclusive bound for that rate. Manifest acceptance, the R011 binding sweep, route reservation, the SPEC-006-R018 pool view, and SPEC-047 provider status read one bounds snapshot, which an applied SIGHUP reload replaces atomically. A config change applies only to manifests accepted, and bindings rebound (SPEC-047-R011), after the reload; a binding whose rates fall outside new bounds is unroutable (and its status non-earning) until the creator publishes conforming rates. It MUST NOT re-price an existing immutable route snapshot or ledger row.

**Quote, reservation, and snapshot.** For an authorized pool route, the buyer quote and quota reservation MUST resolve the R011 binding before dispatch and use its three rates with the `default` row's `provider_share_bps` and `global_multiplier_ppm`. The route snapshot/config snapshot MUST durably record those five values, a digest of the bounds object in force, the rate card digest/generation that supplied the `default` row, `pool_id`, `manifest_version`, `manifest_core_digest`, and `pool_model_id`. The existing closed-form token arithmetic, rounding, cache rule, completion clamp, platform fee/provider-share formula, buyer finality, provider credit, reconciliation, and historical no-repricing rules apply unchanged. The price source changes; the formula and platform fee do not.

A quote/reservation produced from one manifest, bounds, or rate-card generation MUST NOT be silently refreshed to another after dispatch. A mismatch before dispatch fails closed and may retry only from a newly quoted reservation; a mismatch after dispatch follows the immutable snapshot and SPEC-042-R006/SPEC-022-R013 dispute rules. A `label_disputed` or non-verifiable pool attempt receives no buyer-final debit or positive provider credit. No pool entry rate may be exposed as network-verified, globally available, or usable outside the signing pool.

## 6. Credit calculation: D8 mapping

SPEC-006 **v0.9.8** section  17.7 is the source of truth for buyer debits. (v0.8.2 introduced this section; v0.9.1 added the X-MacProvider-Account forward contract; v0.9.8 narrowed the Tier-2 survivability invariant for the SPEC-024 provider-visibility carve-out. The 200 row now records the streaming symmetric token clamp — downward to gateway-observed, upward to provider-reported — which is buyer-debit accounting on the SPEC-006 side and does not change SPEC-005's provider-credit byte math.)
SPEC-005 mirrors every row with a provider-credit derivation.
This section implements the locked failed-request accounting decision (D8) by mirroring the SPEC-006 section  17.7 D3 matrix after the coordinated v0.8.2 null-usage row.

### 6.1 200 success

**SPEC-006 section  17.7 status:** 200.
**Completion-token state:** as reported.
**Buyer debit:** prompt + completion. Under SPEC-022 enforce mode the completion is the §5.3 billable (clamped) completion (v0.6.29).
**SPEC-005 provider-credit rule:** Write ledger row; provider_reported; compute prompt plus completion.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.2 503 no provider reached

**SPEC-006 section  17.7 status:** 503.
**Completion-token state:** 0.
**Buyer debit:** none.
**SPEC-005 provider-credit rule:** Write no provider or operator ledger row.
**Closed form:** not applicable because no ledger row is written.
The 503 provider-not-reached path writes zero ledger rows of any kind: no `ledger_request_credits`, no `ledger_operator_credits`, and no `ledger_provider_identity_snapshots`.
If a reconciliation summary needs to count provider-not-reached requests, it does so via the `request_log` JOIN where provider_assigned_id IS NULL, not via a `usage_source` value.

### 6.3 502 zero completion

**SPEC-006 section  17.7 status:** 502.
**Completion-token state:** 0.
**Buyer debit:** prompt only.
**SPEC-005 provider-credit rule:** Write prompt-only ledger row unless FR-P11a override applies.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.4 502 partial stream

**SPEC-006 section  17.7 status:** 502.
**Completion-token state:** >0 partial.
**Buyer debit:** prompt + actual completion.
**SPEC-005 provider-credit rule:** Write prompt plus actual completion ledger row unless FR-P11a override applies.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.5 504 zero completion

**SPEC-006 section  17.7 status:** 504.
**Completion-token state:** 0.
**Buyer debit:** prompt only.
**SPEC-005 provider-credit rule:** Write prompt-only ledger row unless FR-P11a override applies.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.6 504 partial stream

**SPEC-006 section  17.7 status:** 504.
**Completion-token state:** >0 partial.
**Buyer debit:** prompt + actual completion.
**SPEC-005 provider-credit rule:** Write prompt plus actual completion ledger row unless FR-P11a override applies.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.7 Client disconnect v1.2.4+

**SPEC-006 section  17.7 status:** client_disconnect.
**Completion-token state:** provider reported actual.
**Buyer debit:** prompt + actual completion.
**SPEC-005 provider-credit rule:** Use the provider-reported completion, **subject to the §5.3 clamp** (`min(reported, byte_estimate)` — when a byte estimate is present and smaller, the row is clamped and its `usage_source` downgraded to `byte_estimated`).
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.

### 6.8 Client disconnect pre-v1.2.4

**SPEC-006 section  17.7 status:** client_disconnect.
**Completion-token state:** byte estimated.
**Buyer debit:** prompt + the §5.3 byte estimate.
**SPEC-005 provider-credit rule:** Use the same estimate as buyer debit.
**Closed form:** apply section  5.3 to this row after its token-source selection and overrides.
**Byte-estimate formula (reconciled to shipped code, v0.6).** The completion byte estimate is
`ceil(bytes_emitted_so_far / tier2.output_bytes_per_token_ceiling)`, floored at 1 token and
capped at the request-log usage cap (`estimatedCompletionTokensFromBytes`,
`internal/buyer/server.go`). **Reported completions (v0.6.31, v0.6.32).** When an attempt reports its
completion count, streamed or not, completed or cancelled, the ceiling follows the text it
generated (content, reasoning, refusal, tool-call names and arguments): the SPEC-006 §7.2.1 upper
estimate of that text, at least one token per word of one or two letters, 24 per tool call, plus 64, and at most the
request's authenticated output limit (`reportedCompletionCeiling`,
`internal/buyer/completion_ceiling.go`). Response framing, padding and extra JSON fields do not
raise it. A fully delivered stream also counts text the provider sent and the rendering dropped. A
request with a tool-selection policy is bounded by the text the buyer received only (the
coordinator renders the validated answer or calls, so provider output it dropped does not count).
Its provider holds the completion until it validates, then sends the reasoning it generated
ahead of the answer or calls. With `tool_choice` none the stream reaches the buyer as sent; with
required or named the coordinator renders the reasoning in one event before the calls
(`consolidatedToolCallSSEForSelection`, which does the same for a buffered tool-call stream without
a policy). Either way it counts as delivered text. A provider that does not send it, or text the
rendering drops (content beside required or named calls), is not paid for. The ceiling is a coordinator config knob with **default 16**; a
non-positive ceiling falls back to a `4` divisor defensively (never the normal path). **This
supersedes the prior `ceil(bytes/4)` text** (runbook item 2). The historical `ceil(bytes/4)` in
**SPEC-006 v0.9.8 §17.7** is a documented **cross-spec drift** — SPEC-005 billing is authoritative
on the coordinator estimate (default `/16`); reconciling the SPEC-006 §17.7 buyer-debit wording is
a separate carried follow-up. Any change to `tier2.output_bytes_per_token_ceiling` or the clamp
direction is a money-path decision (re-run the G1 probe + append a `beta/DECISION_CRITERIA.md` entry).

### 6.9 Null usage error path

If SPEC-002 v1.5.0 `request_log.error_code` is `error_model_not_loaded`, `error_context_exceeded`, `error_queue_full`, or `error_internal`, provider credit is 0.
When `usage_source = 'null_error'`, both `prompt_tokens` and `completion_tokens` MAY be NULL. The row MUST set `gross_credits = 0`, `provider_credits = 0`, and `operator_credits = 0` before the formula evaluates; the formula MUST NOT be evaluated on NULL operands.
A provider-reached null-error path writes a zero-credit row for audit completeness.
The row sets usage_source=null_error and fault_flag=null_usage_error unless FR-P11a breaker_qualifying is more specific.

### 6.10 Buyer-cancel exclusion

Buyer-initiated cancels are not faults.
Cancel with provider-reported usage credits actual tokens.
Cancel with absent usage on pre-v1.2.4 providers credits the same byte estimate used by the buyer side.
A cancel MUST NOT be zeroed merely because the buyer disconnected.

### 6.11 FR-P11a fault override

FR-P11a breaker-qualifying categories are relay-timeout-mid-inference, dead-WS-mid-inference, and qualified zero-token-completion.
A breaker-qualifying row writes ledger_request_credits with fault_flag=breaker_qualifying.
gross_credits, provider_credits, and operator_credits are all 0.
The corresponding ledger_operator_credits row is also 0.
This override takes precedence over prompt-only credit.
It changes provider credit only: under SPEC-022 enforce mode the buyer of a verified attempt owes
the prompt plus the delivered completion, bounded by the row's ceiling (SPEC-006 §17.7) and subject
to the SPEC-022 R-5.6 buyer-delivered bound.

## 7. Settlement

This section implements the locked cadence, threshold, and split decisions (D2)(D4)(D5) by accruing immediately, emitting weekly UTC payout-ready rows, enforcing the configurable minimum threshold, and preserving the provider/operator split.

### 7.1 Cadence

Weekly cadence is locked by D2.
The job runs as an in-process coordinator goroutine.
The boundary is UTC Monday 00:00.
settlement.cadence_days defaults to 7.
No cron or external scheduler is introduced in v1.
Every attempted closed window MUST have a durable completion marker committed
in the same transaction as its payout/source-row effects, including empty and
below-threshold windows. Startup and every scheduler wake MUST replay unmarked
closed cadence windows in chronological order. A transient catch-up failure
MUST retry before the next weekly boundary. The marker guides scheduling only;
it MUST NOT remove the existing idempotent direct-rerun behavior or prevent
below-threshold credits from rolling forward.
When upgrading a database with no markers, the first closed boundary after the
oldest ledger credit anchors replay; an empty ledger bootstraps only the latest
closed window.
Catch-up MUST inspect the complete cadence sequence from that anchor so a hole
before a later marker is repaired. Each invocation MUST process at most four
unmarked windows; when more remain, the scheduler MUST retry within one minute
through the committed markers rather than hold the money writer indefinitely.

### 7.2 Threshold

settlement.min_payout_credits defaults to 500000.
Below-threshold rows remain unsettled and roll forward. A provider with a credit
released from a voided payout row (§7.10) settles below the threshold too, if
its total is above zero.
At or above threshold, one payout-ready row per provider per week is emitted.
The threshold is configurable for SPEC-007 gas calibration.

### 7.3 Split recording

provider_share_bps is snapshotted on every request-credit row.
operator_share_bps is derived as 10000 - provider_share_bps.
Historical rows are immutable after share changes.
operator_credits is gross_credits minus provider_credits.

### 7.4 Idempotency

The idempotency key is provider_id plus window_start_utc plus window_end_utc.
Re-running a window cannot create duplicate payout-ready rows.
If payout-ready exists and source rows are unsettled, rerun may mark only matching source rows settled.
Conflicting settlement_id values quarantine rows.

### 7.4.1 Settlement source-set snapshot

Each settlement run MUST acquire `BEGIN IMMEDIATE` before computing
eligible source rows. Within that transaction it MUST materialize a
fixed source set for the run before inserting or updating
`ledger_payout_ready`, and subsequent source-row settlement updates
MUST use only that materialized set. The eligibility timestamp for
force-credit maturity is one run-local snapshot timestamp, not a
fresh wall-clock evaluation per SQL statement.

If a force-credit row matures after a provider/window already has a
`ledger_payout_ready` row, rerunning that old window MUST NOT mutate
the old payout-ready row. The matured source row remains unsettled
and can roll forward into the next settlement run whose
`window_end_utc` is after the row's original `ts_utc`.

### 7.5 Update exception

The hot path never updates ledger_request_credits.
Settlement may update settled and settlement_id.
Recovery may update quarantine fields.
Tokens, rates, split snapshots, and credit amounts are otherwise immutable — **with one shipped
exception (v0.6): verified-receipt finalization (§7.5b).**

### 7.5a Settlement-policy mode (columns reconciled, v0.6)

Each row records `settlement_policy_mode` (`legacy` / `observe` / `enforce`, default `legacy`) and
`settlement_policy_version` at insert (§4.3). The payable-credits projection
(`spec022_payable_request_credits`) treats them as: `legacy` and `observe` rows are payable on the
usual `quarantined = 0` basis (observe is measure-only); an **`enforce`** row is payout-eligible
only when it additionally has a **matched route, a matched settlement receipt, a matching policy
version, a verified outcome, and no overlapping row** (`internal/billing/store.go` payable query).
`settlement_account_scope_hash` is the 64-hex account partition the enforce gate matches on. This is
the SPEC-022 settlement-policy enforcement surface; SPEC-022 is authoritative on the policy
lifecycle, SPEC-005 documents only how the columns gate the payable projection.

*Note (v0.6.17, #1851):* SPEC-022 R-7.9 adds a second admitted outcome to that
enforce gate. A `relay_blind_settled` verdict is payable only when its route
snapshot carries the relay-blind entrypoint and the `relay_blind_envelope_digest_v1`
basis and its receipt is `relay-blind-settlement-v1`. All the other predicates
above apply unchanged. The same admission applies wherever this section's gate
is materialized, including the §7 settlement sweep. Pricing, split, rounding,
ceilings, and the `quarantined = 0` basis are unchanged. Verified-work counters
and rewards stay `verified`-only and are owned by SPEC-022.

### 7.5b Verified-receipt finalization (re-pricing exception, v0.6)

When a **verified settlement receipt** arrives for a request (SPEC-015/016), the coordinator
**re-prices** the matched credit row from the receipt's authoritative token counts
(`internal/billing/settlement_receipts.go`), running it back through the §5.3 formula. The receipt
schema (`settlementUsageV04`) carries only `billable_input_tokens` / `billable_output_tokens` and
observed counts — it does **not** carry a `cached_prompt_tokens` value. The **cached** count used in
re-pricing is therefore read from the **existing ledger row** (`lrc.cached_prompt_tokens`), not from
the receipt; the receipt authoritatively sets only prompt (input) and completion (output). The
re-price touches **two** tables (both otherwise insert-only, §4.3/§4.4):

- `ledger_request_credits` — UPDATEs `prompt_tokens`, `charged_prompt_tokens`, `completion_tokens`,
  `estimated_completion_tokens` (the stored ceiling when it clamped the receipt count, which
  re-prices as `byte_estimated`, or on a `breaker_qualifying` row, where it bounds the buyer
  debit; otherwise NULL), `usage_source`, `gross_credits`,
  `provider_credits`, `fault_flag`, and `updated_at_utc`.
- `ledger_operator_credits` — UPDATEs `gross_credits`, `operator_credits`, and `fault_flag` on the
  linked row (`WHERE request_credit_id = ?`) so the operator split stays consistent with the
  re-priced gross.

**Scope of the exception (v0.6).** Re-pricing is **not** unconditional: it applies only to a row
that is matched by `id`, in **`enforce`** settlement mode, carrying a **verified** receipt,
**unsettled**, and **not already quarantined**. "Unsettled" is enforced as **both** `settled = 0`
**and** `settlement_id IS NULL` (`settlement_receipts.go`); a row inconsistent between those two
columns (no CHECK binds them) is not re-priced. Rows outside that set are untouched.

**Cache-quarantine branches during re-pricing (v0.6).** When the existing ledger row carries a
positive `cached_prompt_tokens`, re-pricing **quarantines** rather than guessing in three cases:
(1) the downward prompt clamp (next paragraph) lowers `prompt_tokens` **below** the existing cached
count → `invalid_cached_prompt_tokens`; (2) the historical cache-rate config snapshot is unavailable
→ `missing_cache_config_snapshot`; (3) the snapshot rate/multiplier/share disagree with the row →
`cache_config_snapshot_rate_mismatch`. Each zeroes the row's credits on both ledger tables
(`settlement_receipts.go`).

**Prompt count is bounded, never inflated (v0.6).** Re-pricing MUST NOT raise the prompt charge
above the count already on the row. The receipt's `billable_input_tokens` is applied under a
downward clamp against the existing ledger `prompt_tokens`:
`charged = min(receipt.billable_input_tokens, existing prompt_tokens)` when the row already carries a
prompt count, and both `prompt_tokens` and `charged_prompt_tokens` are set to that bounded value
(`settlement_receipts.go`). A verified receipt reporting **more** prompt tokens than the insert-time
count therefore does **not** over-credit the provider or over-charge the buyer — it can only confirm
or lower the charge (and, per the branch above, a clamp that drops below the cached count quarantines
rather than pays). The receipt's `billable_output_tokens` sets `completion_tokens` directly.

**One-time ceiling restatement (v0.6.18, `beta/DECISION_CRITERIA.md` Entry 250).** Unsettled rows
clamped under the superseded non-streaming `/16` ceiling MAY be restated once, by
`POST /admin/ledger/ceiling-restatement` (`internal/billing/ceiling_restatement.go`). It re-runs the
verified-receipt re-pricing computation above, unchanged, with one input replaced: the stored
estimate `e = ceil(body_bytes/16)` implies `body_bytes ≥ (e−1)·16+1`, and that lower bound is the
row's v0.6.18 body-bytes ceiling. The request then credits `min(receipt completion, ceiling)`; an
unclamped result sets `usage_source = provider_reported` and `estimated_completion_tokens = NULL`
exactly as the re-pricing does, and the linked `ledger_operator_credits` row is updated with it.
- **Scope:** `settled = 0 AND settlement_id IS NULL AND quarantined = 0`; `enforce` policy mode;
  `stream = 0`; `usage_source = 'byte_estimated'`; `estimated_completion_tokens IS NOT NULL AND
  estimated_completion_tokens < completion_tokens`; `ts_utc` in the operator-supplied half-open
  window `[from_utc, to_utc)`; the same closed, payable, enforce verdict, matching route snapshot,
  and non-overlapping attempt output the re-pricing requires; and no `ledger_ceiling_restatements`
  row for it. Historical streaming tool-call JSON rows (`stream = 1`) are **out of scope**: neither
  the ledger nor `request_log` records which streaming rows took that path, so they cannot be told
  apart from per-token SSE rows, whose `/16` ceiling is not superseded.
- **Code-enforced preconditions:** the restatement refuses (HTTP 409 `restatement_refused`) unless
  (a) the never-pruned `ledger_markers` row `nonstream_body_ceiling_active` exists (written once,
  `INSERT OR IGNORE`, when a v0.6.18 coordinator first opens the ledger) and `to_utc` is not later
  than it, so no row written under the body-bytes basis can match; and (b) the effective
  `tier2.output_bytes_per_token_ceiling` is `16`, the divisor the reconstruction assumes.
- **Gate:** the `billing.ceiling_restatement_enabled` flag (§13, default `false`; the route returns
  404 while it is off, and each reload flip emits a `billing_config_flag_changed` audit row) AND the
  operator bearer, under the admin rate limit, with `operator_id` and `reason` validated as in
  §11.6.3.
- **Execution:** one `BEGIN IMMEDIATE` transaction per batch of at most 1000 rows. Each restated
  row gets, in the same transaction, a never-pruned `ledger_ceiling_restatements` row keyed by
  `request_credit_id` (the dedupe: a second insert for the same row is a primary-key violation that
  aborts the batch) and a `ledger_ceiling_restatement` audit-log row (old and new estimate,
  `usage_source`, and gross, provider, and operator credits). A rejected billing reload forces the
  flag off. A dry run
  returns the same rows and credit deltas and writes nothing. A row the re-pricing would quarantine
  is skipped, never quarantined. Settled or quarantined rows and buyer debits are never touched.
  A restated row no longer matches the scope, so a repeat run is a no-op.

The verified-receipt re-pricing and this restatement are the only sanctioned **runtime** mutations
of token/credit fields after insert; the re-pricing is idempotent and applies only to a row matched
by `id` under a verified receipt (both the request-credit and the linked operator-credit row). The
only other permitted post-insert write is a **one-time additive migration backfill**: when a migration (§4.9) adds a new nullable column, its idempotent
backfill MAY populate that column on pre-existing rows — e.g. the `charged_prompt_tokens` /
`provider_reported_prompt_tokens` backfill (`store.go`) — but it MUST NOT alter any credit amount
(`gross_credits`/`provider_credits`/`operator_credits`) or the priced `prompt_tokens`. Any OTHER
process updating tokens/rates/credits remains forbidden.

### 7.8 Settled ledger rollup (v0.6.24)

Settled ledger detail rows leave the hot store into per-payout aggregates
(SPEC-022 R-15.11). A request rolls up only when every one of its credits:

- settled into a `consumed` payout (never `voided`), or into a `ready` payout
  that SPEC-022 R-15.11a finds abandoned (off by default: its window ended
  at least `billing.ledger_rollup.abandoned_payouts.after_days` ago, default
  180, its provider has no payout address the runner can send to, and the
  operator-built `idx_lrc_settlement_request` exists), whose
  window ended at or before the end of the window that has
  `billing.ledger_rollup.min_settlement_cycles` (default 5, at least 2, and at
  least 31 days at the configured cadence) completed windows after it, and
  before the `request_log` window minus a day;
- is payable, unquarantined, with no quarantine resolution and no ceiling
  restatement; and
- had its evidence archived by SPEC-022 R-15 (a tombstone of a deleted
  evidence archive); and
- has been copied by the stats billing mirror, when one is configured (its
  watermark is at or above the credit id).

Its `ledger_request_credits`, `ledger_operator_credits`,
`ledger_provider_identity_snapshots`, and evidence tombstones are written to a
verified archive (the R-15.3/R-15.4 mechanism) and, in one transaction per
batch that re-checks every condition and requires every hot row to equal its
archived copy, deleted and added to `ledger_settled_rollups` keyed by
`(settlement_id, provider_id, hour_utc, model, fault_flag, pool_id)` with the
credit count, gross, provider, and operator sums. Rollup rows only grow and are never
deleted. The money record stays complete: each payout row, each settlement
window, and the per-payout sums are kept, and every reader adds the rollup
rows:

- payout revalidation (§7.4.1) counts a payout's rolled-up credits as its
  source credits;
- the admin summary, provider listing, reconcile provider gross, provider
  earnings (rollup and view paths, lifetime and ranged, models, faults), the
  explorer overview totals, the earnings rollup buckets, and the creator
  pool earnings add the rollup rows of their providers, pools, and whole
  hours;
- a request whose `request_log` rows remain does not roll up, so no
  reconcile, recovery, or fold meets a row whose credit left.

A request skipped for a reason that can clear is held in
`ledger_rollup_holds` and re-checked by every run before the payout walk.
The walk's cursor passes only consumed or voided payouts; a `ready` payout
is walked again, so credits a settlement rerun adds to it still roll up.

Per-request listings (explorer ledger and session detail) cover hot rows only;
the archive holds the rolled-up rows. The frozen settlement finality of a
rolled-up request stays hot (SPEC-022 R-15.6). The run follows the nightly
evidence retention run under its run budget, batch size, pause, archive
directory, and free-space floor; `billing.ledger_rollup.enabled: false`
(SIGHUP-reloadable) stops it.

### 7.9 Settlement maturity (v0.6.79)

A provider credit settles only once it is older than its maturity period and
not on a payment hold.

1. **Periods.** `settlement.min_credit_age_hours` applies to every credit.
   `settlement.card_funded_hold_hours` applies to the credits of card-funded
   requests. The longer period that applies counts, from the credit's `ts_utc`.
   `0` turns a period off. Both reload on SIGHUP. The coordinator writes them to
   the one-row table `settlement_maturity_settings` at startup, on reload and in
   each settlement transaction, so every reader uses the same values. A missing
   row means both are off. A run reads the configuration under its write lock,
   so a run that was started earlier never restores older values. A period ends
   at the next whole minute, so that readers within one minute agree.
2. **Card-funded requests.** `AdmitPrepaid` classifies a Fleet hold in its admit
   transaction. The hold is card-funded when the account has any card deposit and
   its unspent crypto deposits, net of open non-promo holds, do not cover the
   hold's USDC bound (the §2.1d routed rule). The test is repeated when a hold is
   reopened, when a retry adds bound, and when the request is charged, against
   the amount charged. `prepaid_holds.card_funded` never
   returns to `0`. The transaction that writes a `ledger_request_credits` row
   also records its id and buyer account in `card_funded_request_credits` when
   its request's hold is card-funded, whichever path writes the row; when a hold becomes card-funded later, the unsettled credits
   the request already has are recorded in that transaction.
3. **Deferral.** A settlement run MUST select only mature credits, judged at its
   snapshot timestamp (§7.4.1). An immature credit stays `settled = 0` and is
   selected by the first later run after its period, exactly once. As for force
   credits (§7.4.1), rerunning a window that already has a payout row MUST NOT
   add credits that were immature when the row was created, nor any card-funded
   credit.
4. **Payment holds.** A card-funded credit is held, whatever its age and the
   configured periods, while its buyer account has an active hold reason that no
   operator release covers. The reasons are an `open` or `lost` card dispute
   (top-up or Unlimited subscription payment), an active `early_fraud_warning`
   freeze (§2.1f), and `clawback_owed_credits > 0`. An `operator` freeze alone is
   not one.
   - Each reason is one row of `card_hold_reasons`, with an id that only grows.
     The transaction that changes a dispute, freeze or clawback starts and ends
     its reason. A clawback that grows is a new reason.
     `card_funded_account_holds` has one row per account with an active reason
     and names the newest one, the hold version.
   - While any reason is active, all unpaid card-funded credits of the account
     are held: a credit is paid from the account's one balance, so none belongs
     to one payment.
   - A dispute closed as `won` ends its reason, and the credits mature by age.
     A `lost` dispute does not: its credits MUST NOT become payable without an
     operator decision.
   - A `ready` payout row with a held source credit is not sent. The runner
     releases its credits (SPEC-016 §4.3 step 5a, §7.10): the others settle
     again and the held ones wait.
5. **Operator decisions.** `GET /admin/accounts/card-review` (operator key)
   lists the accounts on hold with their reasons, `hold_version`, counts and
   amounts, and under `held_payouts` the `ready` rows that wait (payout id,
   provider id, amounts, reason); `?account_id=` returns one account with its
   disputes, blocked cards and past decisions. `POST
   /admin/accounts/card-review/credits` takes `{"account_id", "action",
   "provider_credits", "hold_version", "limit_provider_credits" (optional),
   "confirm": true, "reason"}` and an `Idempotency-Key`:
   - `release`: the held credits, unsettled or in a `ready` row, mature by age
     alone. A release covers the reasons up to `hold_version` only, and a dispute
     among them that is lost later stays covered. A reason that
     starts later holds the credits that are still unpaid again, and they can
     then be decided again. Credits of later requests are held.
   - `void`: the unsettled held credits stay out of every payout for good.
     Refused with `409 dispute_open` before every dispute is decided. Credits in
     a `ready` row are released from it first (§7.10).
   - With `limit_provider_credits` the decision is partial: it covers held
     credits one after the other while their sum stays within the limit, a
     release from the oldest and a void from the newest.
     `409 limit_too_small` when that is none. The other credits stay held.

   `provider_credits` MUST equal the whole amount the action could cover (`409
   amount_changed`) and `hold_version` the current hold version (`409
   hold_changed`), so a dispute that opens after the read refuses the decision.
   `409 nothing_held` when there is nothing to cover. Each decision is one row
   of the append-only table `card_funding_decisions`, and the resolution of a
   credit can change only together with such a row; a voided credit never
   changes again. Repeating a request returns its first result, and the same key
   with other content, also with other `dispute_ids` for a card, is `409
   idempotency_key_reused`. A `ready` row whose transfer is signed and not
   abandoned is on its way: its credits are in no amount, list or decision here.
6. **Alerts.** The coordinator logs:
   - `card_hold_started` (severity=PAGE) once for every reason that starts, and
     once more when a hold that kept back nothing at that time does so later,
     as the charge of a running request can;
   - `card_dispute_lost` (severity=PAGE) once when a dispute closes as `lost`;
   - `card_hold_decision_due` (severity=WARN) once every 24 hours while holds
     older than a day keep credits back.

   They carry the counts and amounts of the held credits, unsettled and in
   `ready` rows; the first two also carry `hold_version` and `dispute_ids`. They
   name no account and repeat no operator text. What is due is read from the
   database on each webhook and once a minute, and is recorded after it was
   logged, so a failed read or a restart repeats an alert and never loses one.
7. **Settled credits.** The rule never applies to a credit with `settled = 1`.
   A changed period leaves existing payout rows and their revalidation as they
   are. A hold does not change a settled credit; the runner releases a `ready`
   row that has one (§7.10). A row it cannot release waits unsent, and a claim
   after a confirmed transfer ignores the hold.
8. **Views.** `spec022_qualified_request_credits` holds the credits that meet
   every other payable condition. `spec022_payable_request_credits` holds those
   of them that are settled or mature. Settlement, payout revalidation, provider
   earnings, creator earnings and the settled ledger rollup read the payable
   view, so a deferred credit is not shown as payable. The buyer charge of a
   prepaid hold, §11.1, §11.2, §11.3, the explorer, pool proofs and evidence
   retention read the qualified view: a deferral changes neither what a buyer
   pays nor the ledger totals. The §11.1 summary reports the difference as
   `maturing_provider_credits` (waiting for age) and `held_provider_credits`
   (payment holds), and credits an operator voided as `voided_provider_credits`.
9. **Earnings rollup.** Each bucket also keeps its ageing and held amounts and
   the time its first ageing credit matures. §11.1 and §11.4 read these, so a
   request costs the provider's buckets and never a scan of its credits. A bucket
   with immature credits goes stale when the earliest of them matures, so cached
   earnings change at that time without a write. A hold that starts or ends and an
   operator decision mark the buckets of the credits they change in the same
   transaction, and the refresher computes them shortly after. When a matured
   bucket waited more than five minutes for that, the waiting amounts are omitted,
   because the live figures already count its matured credits. The migration keeps
   the buckets an earlier version filled when no credit is marked and no minimum
   age is set: both definitions then select the same credits.
10. **Evidence.** SPEC-022 R-15 retention may archive the evidence of a deferred
   credit. Its tombstone keeps the credit qualified, so it settles after its
   period.
11. **Compatibility.** The migration is additive; existing rows are unchanged.
   Credits from before v0.6.78, and credits a binary from before it writes, are
   not recorded as card-funded and follow `min_credit_age_hours` only. Such a
   binary does not apply this section: before one is started,
   `settlement.job_enabled`, `payout.enabled` and `billing.ledger_rollup.enabled`
   MUST be `false`.

### 7.10 Release of a voided payout row (v0.6.79)

A void of a `ready` payout row (SPEC-016 §4.6a) releases its source
credits in the same transaction, so that a later settlement pays them exactly
once.

1. The transaction records every source credit in the append-only table
   `ledger_payout_void_releases`, sets the row to `voided`, then clears
   `settled` and `settlement_id` of those credits. No money field of a credit or
   of the voided row changes.
2. A release row can be inserted only while its payout row is `ready` and the
   credit is settled into it. `trg_lrc_settled_link_immutable` allows clearing
   the link only for a credit with such a row whose payout row is `voided`. A
   credit of a `consumed` row can therefore never be unlinked, nor one of a row
   voided any other way.
3. A released credit is an ordinary unsettled credit: every rule of §7 applies
   when a later window selects it. A credit that fails the source check, or is
   on hold, stays out for as long as it does. The voided window itself is not
   settled again; the next window carries the credits. They met the minimum
   once, so a provider with a released credit settles whatever its total above zero is, and
   a row below `settlement.min_payout_credits` records `min_payout_credits = 0`.
   A credit inside a held compute-integrity hold (SPEC-022 R-16) waits for that
   hold once it is unsettled; the void reports such credits separately.
4. A row whose source credits were rolled up (SPEC-022 R-15.11) cannot be
   voided. Therefore the credits of a `ready` row roll up only when SPEC-022
   R-15.11a finds the row abandoned (no usable payout address, long past its
   window, no attempt, no card-funded source credit, no integrity hold, and
   sources that pass the source check). The row then stays
   `ready` with its totals and is recorded in `ledger_rollup_abandoned_payouts`.
   A `ready` row whose credits were rolled up, earlier or under R-15.11a, is
   sent as before once it can be, and its claim is accepted for the full
   amount.
5. The payout runner uses the same path for a `ready` row that has a source
   credit on hold or no longer payable and no transfer attempt (SPEC-016 §4.3
   step 5a), so that one such credit does not delay the others.
6. A §9.5b.1 compensation row has no source credits and cannot be voided.

## 8. Multi-attempt attribution (D10)

This section implements the locked multi-provider attribution decision (D10) by crediting each routed attempt independently using request_id, attempt_n, and stable provider_id.

### 8.1 Key

Every credit row is keyed by request_id, attempt_n, and provider_id.
The unique index rejects duplicate attempt credits.
Stable provider_id is the economic identity.

### 8.2 Derivation

**SPEC-005 v0.3.3 (issue #168): prefer the persisted `request_log.attempt_n` exact match when non-NULL.** SPEC-002 v1.5.2 populates `attempt_n` monotonically at INSERT time within the same `(account_id, request_id)` group; the value is the canonical ordinal and MUST be copied directly into the ledger row.
For legacy NULL-`attempt_n` rows (pre-SPEC-002-v1.5.2 OR rollback window), the fallback derivation is unchanged from v0.3.1: group rows by `(account_id, request_id)` under SQLite `IS`, order each group by `request_log.id ASC`. NULL-`account_id` rows cluster with NULL-`account_id` rows only. The first ordered row uses `attempt_n=0`; the second uses `attempt_n=1` only when `request_log.retried` indicates an explicit retry. The fallback arithmetic is byte-identical to the writer's INSERT-time COUNT, so backfilled and derivation-time ordinals match exactly.
**Quarantine rules (v0.3.3):** the v0.3.1 "row 3+ MUST be quarantined" rule is satisfied in BOTH paths — the persisted monotonic `attempt_n` path AND the byte-identical id-ASC fallback path. Row 3+ in either path receives a stable `attempt_n=2, 3, ...` ordinal and is credited normally. The only remaining quarantine class is `attempt_n=1` with `retried=0` (legitimate retry without explicit marker) — operator resolution via SPEC-005 §OQ-5 force-credit / force-void (issue #169).
If request_log.id cannot produce a unique order within an `(account_id, request_id)` group, all ambiguous rows in that group MUST be quarantined.
Stable provider_id MUST be copied from `ledger_provider_identity_snapshots` when request_log only supplies provider_assigned_id.

### 8.3 Invariant

Every attempt independently runs through section  6.
Request-level gross is the sum of attempt gross credits.
Winner-takes-all is forbidden.
No attempt may borrow tokens from another attempt.

### 8.4 Cross-spec patch

SPEC-002 needs an attempt_n column or equivalent monotonic attempt ordinal. **Closed in SPEC-002 v1.5.2 / SPEC-005 v0.3.3 (issue #168) — see §15.2 below.**
SPEC-005 does not apply that patch.
The operator must gate that patch in audit or v0.2 work.

## 9. Fraud floor and FR-P11a integration (D12)

This section implements the locked fraud-floor decision (D12) by zero-crediting FR-P11a fault-classified requests and restoring normal earning eligibility only after the recovery preflight returns the provider to ready.

### 9.1 Fault categories

relay-timeout-mid-inference qualifies.
dead-WS-mid-inference qualifies.
qualified zero-token-completion qualifies.
buyer-initiated cancel does not qualify.

### 9.2 Zero-credit audit row

Every provider-reached fault writes a row.
The row sets fault_flag=breaker_qualifying.
All economic amounts are 0.
The provider earnings endpoint exposes the count.

### 9.3 Degraded and unavailable states

FR-R4 routes no traffic to degraded or unavailable providers.
No routed traffic means no new earning rows.
Rows that contradict state must be quarantined unless timing proves otherwise.

### 9.4 Recovery

After FR-P11a recovery preflight returns ready, normal credits resume.
No carry-over penalty.
No reduced-credit tier.
No extra re-warmup beyond FR-P11a.

## 10. Crash recovery and reconciliation (D9)

This section implements the locked crash-recovery decision (D9) by keeping hot-path writes in one SQLite transaction and making startup and nightly recovery deterministic without live network calls.

### 10.1 Transaction contract

Hot path MUST use BEGIN IMMEDIATE; ...; COMMIT.
request_log, ledger_request_credits, ledger_operator_credits, any provider
identity snapshot for the reached provider, and the compact immutable
settlement-attempt-output journal row are written together.
Crash before COMMIT loses all rows together.
Crash after COMMIT preserves all rows together.
No 2PC is used.
The primary coordinator money database and dedicated route-snapshot journal
MUST be operated in WAL mode (`PRAGMA journal_mode = WAL`). Each physical WAL
MUST have exactly one coordinator-owned bounded checkpoint worker on a
connection separate from the writer pool; all writer handles MUST disable
automatic checkpointing. A worker MUST use PASSIVE checkpointing while buyer
traffic is active, MAY use TRUNCATE only after the configured idle condition,
and MUST leave a failed or timed-out WAL for a later retry. Recovery scans MUST
execute under `BEGIN DEFERRED` to obtain a consistent reader snapshot.

The attempt-output journal is the recovery authority until its existing
`settlement_attempt_outputs` projection is materialized. Journal append and
replay MUST be idempotent on `(account_scope, request_id, attempt_n,
provider_id)`. Pending selection MUST use an indexed keyset and every worker
pass MUST be bounded. A transient projection failure MUST retain the journal
row and MUST NOT mark the corresponding provider credit as missing evidence.
The compact event MUST retain output hashes and range/terminal metadata, not
raw provider output content. Materialized journal rows MAY be pruned only after
the configured audit retention window by an indexed bounded pass; pending and
poison rows MUST remain retained.

**Pool cap (operational invariant).** The Go `*sql.DB` handle backing the coordinator SQLite store MUST set `MaxOpenConns(1)` and `MaxIdleConns(1)`. SQLite already serializes writers at one-at-a-time; the Go-pool cap converts that into an enforceable serialization point and eliminates the implicit-pool unbounded growth that surfaced as latent p99 latency and post-inference `request_log_failed` 500s on prior uncapped builds (issue #21 / ARCH-3 / 2026-06-10 audit QW-5). Callers that share the requestlog/billing/admission `*sql.DB` MUST NOT hold an outer `*sql.Rows` cursor open across an inner query against the SAME pool, and inside a transaction MUST NOT call helpers that issue against the un-pinned `*sql.DB` (they will deadlock waiting for a second connection that cannot be obtained while the tx pins the only one). The reference IMPL is `coordinator/internal/requestlog/store.go` `OpenStore`.

### 10.2 Startup scan

Startup scans prior 24 hours.
Creditable request_log rows missing ledger rows get recovery rows.
Recovery rows set recovery_source=startup_scan.
Recovery rows select the config snapshot by the identity-first precedence stated below (exact identity-linked `config_snapshot_id` when present; timestamp-qualified fallback only when absent). If no snapshot can be selected, the row is quarantined (`missing_config_snapshot`, or `missing_cache_config_snapshot` for a positive first-attempt cache row) instead of priced with current config.
Recovery rows use `ledger_provider_identity_snapshots` to resolve provider_assigned_id to stable provider_id.
The scan is idempotent.

**Snapshot selection precedence — identity snapshot first (v0.6).** Recovery does **not** use the
timestamp-qualified "latest snapshot ≤ `ts_utc`" rule as its primary. For **every** recovery row (cache
and non-cache), recovery first uses the **exact** `ledger_provider_identity_snapshots.config_snapshot_id`
the row was priced under at insert, **when that id is present** (`recovery.go` — `identityConfigSnapshotID`
is normally set for all provider-reached rows). The timestamp-qualified latest-snapshot rule is the
**fallback used only when that id is absent**. Behavior when the id is absent then diverges:
- a **positive `cached_prompt_tokens` on `attempt_n = 0`** (`cacheProvenanceRequired`) does **NOT** fall
  back — it **quarantines** `missing_cache_config_snapshot`, because a cache discount must be
  reconstructed from the exact historical rate, not an approximate by-timestamp one;
- every **other** row falls back to the timestamp-qualified latest snapshot and quarantines
  `missing_config_snapshot` only when no snapshot at or before `ts_utc` exists.

(This mirrors the §7.5b receipt-time `missing_cache_config_snapshot` strictness.) §10.4's snapshot-selection
step follows this same identity-first precedence.

### 10.3 Nightly reconcile

Nightly goroutine scans prior 7 days.
It uses the same deterministic classifier as startup.
It writes ledger_reconciliation_runs.
It quarantines orphan ledger rows.
The orphan pass of any recovery run (startup, nightly, or a resumed earlier
run, which keeps the window it started with) MUST read only credits with
`ts_utc` after now minus `storage.request_log_retention_days` plus one day: an
older credit's `request_log` rows may have been pruned, and a missing row there
is not evidence of an orphan. (v0.6.116)
It does not delete rows.
For a clean range, delta_gross_credits MUST equal 0 when provider gross credits are recomputed from the same section  5.3 formula and historical config snapshot.
Provider/operator split deltas MUST be checked separately by verifying provider_credits + operator_credits == gross_credits for each row.
A non-zero gross delta MUST be recorded in `/admin/ledger/reconcile` output and MUST fail AC-H005.
`buyer_equivalent_credits` is the SPEC-005-internal buyer-equivalent total computed from `request_log` via the section  6 D8 matrix and the same section  5.3 formula. SPEC-005 does NOT read SPEC-006 usage tables. AC-H005 verifies symmetry of the SPEC-005 model only; cross-process consistency between SPEC-005 and SPEC-006 is a separate H-005-EXT verification owned by the operator outside SPEC-005 v0.3.

Startup, nightly, and administrative recovery MUST share one durable overlap
fence. Each writer transaction MUST have a fixed row ceiling and a short time
budget, including orphan quarantine. Each source table and persisted cursor
MUST use canonical fixed-width UTC text and an indexed `(ts_utc, id)` keyset so
selector cost does not grow with history outside the requested window. The
upgrade migration MUST re-normalize timestamps written by an older recovery
writer after the prior normalization pass. A selected-row cursor MUST preserve
the source timestamp bytes so malformed historical rows still advance in the
same lexical order; only a zero-ID scan-boundary cursor may be canonicalized.
The recovery phase and both cursor members MUST
advance in the same transaction as the ledger effects and cumulative counters.
After a crash or timeout, a later owner MAY reclaim an expired lease and MUST
resume from the last committed cursor; it MUST NOT restart committed work from
the beginning of the range.

### 10.4 Deterministic algorithm

Function signature: RecoverLedger(requestLogRows, ledgerRows, configSnapshots, providerIdentitySnapshots, scanWindow).
Outputs: recoveryRows, quarantineUpdates, reconciliationSummary.
Same inputs produce byte-identical outputs.
Time is explicit input.
No live network call may affect output.
`scanWindow.to_utc` MUST be no closer to wall-clock now than `settlement.recovery_grace_seconds` (default 30s). Rows with `request_log.ts_utc` newer than this cutoff are excluded from the scan to prevent races with in-flight hot-path transactions.
SPEC-002 v1.5.1 indexes `request_log.ts_utc`, `(request_id, id)`, `external_request_id` (partial-NULL), and `(account_id, external_request_id)` (partial-NULL composite) are preconditions for production-scale reconciliation scans. Any reconciliation surface that performs closing-the-books joins between coordinator `request_log` and gateway `usage_events` / `audit_events` by composite reconciliation key — whether run as an out-of-process harness OR as a future coordinator-hosted reconciliation endpoint — MUST read per-key migration state via `coordinator migrate-indexes --check --format json` (`requestlog.Store.MigrationState`) and fail closed when any depended-on composite key is in state `legacy` or `unindexed`, per the SPEC-002 v1.5.1 operational binding. Fixture / dev / one-shot recovery runs MAY pass an explicit bounded `--allow-unindexed-scan` override; the override MUST NOT be the default. Coordinator's own in-process AttemptN paths (`hotpath.go`, `recovery.go`, `endpoints.go` `/admin/ledger/reconcile`) use single-table SQLite `IS` clustering and are correct (just unindexed-slow) under state `unindexed`; they do NOT fail closed during the rollout window. (v0.3.2 / issue #197; v0.3.1 / issue #211 added the composite index dependency.)
For each recoverable request_log row, the algorithm uses the exact identity-linked `config_snapshot_id` when present (all rows); only when that id is absent does it fall back to the latest config snapshot whose effective_at_utc is less than or equal to request_log.ts_utc — **except** a positive first-attempt cache row, which does not fall back and quarantines `missing_cache_config_snapshot` (the §10.2 identity-first precedence).
If no config snapshot or provider identity snapshot can be selected for a provider-reached row, the row is quarantined.

### 10.5 Quarantine

Absent request_log join quarantines ledger rows.
Inconsistent immutable math quarantines ledger rows.
Ambiguous `attempt_n=1` with `retried=0` (legitimate retry without explicit marker) quarantines rows. (v0.3.3: row 3+ is no longer in this class — see §15.2.)
Quarantine is review, not deletion.
Quarantined rows are exposed in admin endpoints.

### 10.6 Out-of-scope crash boundaries

SPEC-005 owns only coordinator-side crash recovery. The following cross-process states are explicitly OUT OF SCOPE for SPEC-005 v0.3 and remain the responsibility of SPEC-006:

1. Gateway crashes after the buyer-quota debit (SPEC-006 section  7.2 reservation) but before forwarding the request to the coordinator. SPEC-005 sees no `request_log` row; the reservation reaper (SPEC-006 section  7.2 D3 lock) reclaims the reservation within 24h.
2. Gateway-coordinator network partition during an in-flight SSE stream; SPEC-005 credits based on whatever `request_log` row eventually commits.

AC-H005 explicitly excludes these states; `delta_gross_credits` is computed over the SPEC-005-owned request_log + ledger dataset only.

## 11. Operator and provider endpoints (D11)

This section implements the locked operator-dashboard decision (D11) by defining the four JSON visibility endpoints plus the D1a wholesale-statement export, and no charts, HTML dashboards, Slack, email, or digest surface.
All endpoint errors use this envelope:

```json
{"error":{"code":"forbidden","message":"operator key required"}}
```

Admin endpoints share the existing `/admin/*` operator-key protection and rate-limit posture.

### 11.1 `GET /admin/ledger/summary`

**Method and path:** `GET /admin/ledger/summary`.
**Auth requirement:** operator key.
**Query parameters:** none.
**Rate-limit posture:** existing `/admin/*` protection.
**Purpose:** totals, this week, last 4 weeks, pending payouts, quarantined rows.
**HTTP 200 JSON example:**

```json
{
  "total_gross_credits": 8123456,
  "total_provider_credits": 7311110,
  "total_operator_credits": 812346,
  "current_window_provider_credits": 525000,
  "pending_payout_count": 2,
  "pending_payout_credits": 1010000,
  "maturing_provider_credits": 90000,
  "held_provider_credits": 0,
  "voided_provider_credits": 0,
  "quarantined_count": 0,
  "fault_count": 3,
  "last_reconciliation_delta_credits": 0
}
```

**403 JSON error example:**

```json
{"error":{"code":"forbidden","message":"operator key required"}}
```

No HTML, chart markup, Slack payload, or email body is returned.

### 11.2 `GET /admin/ledger/providers`

**Method and path:** `GET /admin/ledger/providers`.
**Auth requirement:** operator key.
**Query parameters:** optional `limit`, `cursor`, and `include_quarantined`.
**Rate-limit posture:** existing `/admin/*` protection.
**Purpose:** per-provider breakdown.
**HTTP 200 JSON example:**

```json
{
  "providers": [
    {
      "provider_id": "m4-anon",
      "total_provider_credits": 640000,
      "current_window_credits": 125000,
      "pending_payout_credits": 500000,
      "last_activity_utc": "2026-05-31T08:12:00Z",
      "fault_count": 1,
      "quarantined_count": 0,
      "attestation_class": null
    }
  ],
  "next_cursor": null
}
```

**403 JSON error example:**

```json
{"error":{"code":"forbidden","message":"operator key required"}}
```

No HTML, chart markup, Slack payload, or email body is returned.

### 11.3 `GET /admin/ledger/reconcile?from=YYYY-MM-DD&to=YYYY-MM-DD`

**Method and path:** `GET /admin/ledger/reconcile`.
**Auth requirement:** operator key.
**Query parameters:** required `from=YYYY-MM-DD`, required `to=YYYY-MM-DD`.
**Rate-limit posture:** existing `/admin/*` protection.
**Purpose:** H-005 reconciliation report.
**HTTP 200 JSON example:**

```json
{
  "from_utc": "2026-05-24T00:00:00Z",
  "to_utc": "2026-05-31T00:00:00Z",
  "buyer_equivalent_credits": 8123456,
  "provider_gross_credits": 8123456,
  "delta_gross_credits": 0,
  "split_delta_rows": 0,
  "rows_scanned": 128,
  "rows_recovered": 1,
  "rows_quarantined": 0,
  "rows_force_resolved_in_range": 0
}
```

`delta_gross_credits` MUST be 0 for a clean H-005 range. v0.5
computes included rows through `spec022_qualified_request_credits` (§7.9):
force-void rows stay excluded, while held force-credit rows enter
only after maturity. The `rows_force_resolved_in_range` field is
mandatory and counts `force_void` and `force_credit` resolutions
with `created_at_utc` inside the range; see §11.6.5.
`buyer_equivalent_credits` is computed by SPEC-005 from request_log and the section  6 D8 matrix; it is not read from SPEC-006 usage tables.
Provider/operator split validation is reported separately with `split_delta_rows`.
A non-zero `delta_gross_credits` MUST be returned in this JSON response and MUST fail AC-H005.
The reconciliation fixture MUST NOT require live network access.

**403 JSON error example:**

```json
{"error":{"code":"forbidden","message":"operator key required"}}
```

No HTML, chart markup, Slack payload, or email body is returned.

### 11.4 `GET /providers/{provider_id}/earnings`

**Method and path:** `GET /providers/{provider_id}/earnings`.
**Auth requirement:** FR-P12 provider bearer token with subject equal to path `provider_id`.
**Query parameters:** optional `from=YYYY-MM-DD` and `to=YYYY-MM-DD`.
**Rate-limit posture:** bounded by the per-provider read limit configured at `endpoints.provider_earnings.rate_limit_per_minute`.
**Purpose:** provider-owned earnings view.
**HTTP 200 JSON example:**

```json
{
  "provider_id": "m4-anon",
  "total_credits": 640000,
  "current_window_credits": 125000,
  "last_payout_ready": {
    "window_start_utc": "2026-05-18T00:00:00Z",
    "window_end_utc": "2026-05-25T00:00:00Z",
    "provider_credits": 515000,
    "status": "ready"
  },
  "provider_share_bps": 9000,
  "models_served": ["mlx-community/Qwen2.5-7B-Instruct-4bit"],
  "credits_by_model": {"mlx-community/Qwen2.5-7B-Instruct-4bit": 640000},
  "rate_card_excerpt": {
    "mlx-community/Qwen2.5-7B-Instruct-4bit": {
      "prompt_credits_per_mtok": 1000000,
      "completion_credits_per_mtok": 2000000
    }
  },
  "fault_count": 1,
  "usdc_today": 0,
  "usdc_week": 0.125,
  "usdc_pending": 0.64,
  "usdc_lifetime": 0.64,
  "payouts_enabled": false,
  "last_paid_job_at_utc": "2026-05-24T19:49:00Z",
  "maturing_credits": 90000,
  "usdc_maturing": 0.09,
  "maturing_earliest_at_utc": "2026-06-20T08:12:00Z",
  "held_credits": 0,
  "usdc_held": 0
}
```

`credits_by_model` (v0.6.26) maps each model in `models_served` to its share
of `total_credits`: the same payable rows (hot ledger, earnings rollup and
settled ledger rollups, honouring any `from`/`to` range), grouped by the
`model` of each row, in the same integer provider-credit
unit with no rounding. A payable row with no `model` (NULL) counts in
`total_credits` and under no key, so the values sum to `total_credits`
minus the credits of such rows, and to `total_credits` exactly when every
row names a model. It is a
read of the rows the totals already read; it changes no credit, settlement
or payout.

`usdc_*` are `provider_credits / 1,000,000` (SPEC-016 §4.3); `usdc_today` is
the current UTC day and `usdc_week` starts Monday 00:00 UTC. `payouts_enabled`
is the coordinator's `payout.enabled`; when it is false no payout run will pay
`usdc_pending`, and clients MUST NOT say or imply that one will.
`last_paid_job_at_utc` is the RFC3339 UTC time of the newest credited request
(`spec022_qualified_request_credits`, `provider_credits > 0`) in the last 7 days;
it is omitted when there is none (the read is bounded so it never scans a
provider's whole history).

`maturing_credits` and `usdc_maturing` (v0.6.79) are the provider's earned
credits that wait for their maturity period (§7.9), `held_credits` and
`usdc_held` those that wait for a payment hold; no other figure of the response
includes them. Credits an operator voided are left out. A request with
`from`/`to` does not limit them. `maturing_earliest_at_utc` is when the first of
the maturing credits matures; it is omitted when there is none. The five fields
come from the earnings rollup (§7.9 item 9). They are additive: clients MUST
ignore fields they do not know, and the coordinator omits all five while the
rollup is being rebuilt or lags behind (§7.9 item 9). A client
that shows them MUST NOT present them as payable.

**401 JSON error example:**

```json
{"error":{"code":"unauthorized","message":"provider bearer token required"}}
```

**403 JSON error example:**

```json
{"error":{"code":"forbidden","message":"provider token subject mismatch"}}
```

**404 JSON error example:**

```json
{"error":{"code":"not_found","message":"provider not found"}}
```

No HTML, chart markup, Slack payload, or email body is returned.

### 11.5 Provider endpoint authorization

Provider endpoint MUST use FR-P12 bearer-token auth.
Token subject MUST equal path provider_id.
Wrong-subject token returns 403.
Missing token returns 401.
Unknown provider_id returns 404 without enumerating valid providers.
When SPEC-002 v1.5.0 `auth.require_provider_tokens` is `false`, the `/providers/{provider_id}/earnings` endpoint MUST be disabled at the route layer. SPEC-005 v0.3.1 does NOT specify a side-channel per-provider bearer-token provisioning scheme; provider economics in this deployment mode are available only via the operator-keyed `/admin/ledger/providers` endpoint. SPEC-005 v0.3.1 production launch gate adds this as item 9 alongside the SPEC-006 production launch gate.

**Production launch gate item 10 (v0.5, issue #253).** §11.6 is
gated at the route layer by independent config keys:
`billing.quarantine_resolution_force_void_enabled` and
`billing.quarantine_resolution_force_credit_enabled` (both default
`false`). When a flag is `false`, its endpoint MUST return HTTP
404 `not_found` — the endpoint is invisible to clients. The flags
are operator-toggleable via the existing config-reload primitive
(no coordinator restart required); §13 lists them. Force-credit
also reads `billing.force_credit_settlement_hold_seconds`, default
86400.

Before flipping the flag to `true` in production the operator
MUST: (a) document the operator-key holder set (who can hit
`/admin/ledger/quarantine/*`) and the per-human attribution
limitation per §11.6.4; (b) verify the §13 config-table entry is
present in the deployment's `coordinator.yaml`.

The route-layer default-disabled posture is a MUST, not a SHOULD.
v0.5 ships the SPEC text and IMPL with both flags FALSE; operator
flip is a deliberate, runbook-gated event. The SPEC-006 production
launch gate is NOT modified by SPEC-005 v0.5 — gate item 10 lives
in SPEC-005 alone.

### 11.6 Quarantine resolution admin surface (v0.5, issue #253)

Added by SPEC-005 v0.4 to PARTIALLY close the §OQ-5 "Manual
quarantine resolution" open question. The §OQ-1 closure in v0.3.3
narrowed the quarantine creation class to `attempt_n=1` with
`retried=0` (legitimate retry without explicit marker); v0.4 ships
the operator action to clear false-positive quarantines from the
open-quarantine count via a `force-void` resolution. v0.5 adds the
credit arm via `force-credit`, gated by a 24h default pre-payout
hold.

The endpoint is operator-only (same `/admin/ledger/*` posture as
§11.1 / §11.2 / §11.3 — operator_key bearer, no gateway service
token). POST only; other methods MUST return 405. The endpoint
writes to the `ledger_quarantine_resolutions` table (§4.10) and
emits an audit-log row (§11.6.4) on success, all inside the same
SQLite `BEGIN IMMEDIATE` transaction.

#### 11.6.1 `POST /admin/ledger/quarantine/{request_credit_id}/force-void` and `/force-credit`

**Purpose:** mark the quarantined row as a non-credit (duplicate,
over-count, fraud, or other reason the operator decided not to pay
it). After this resolution, the row remains excluded from §11.1 /
§11.2 / §11.4 / §7 aggregations exactly as a quarantined-and-
unresolved row was excluded under v0.3.3 — but the row is no
longer counted toward the open-quarantine surface (`quarantined_count`
in §11.1 / §11.2). Force-void produces NO money-out; this is the
v0.4 safety property.

**Force-credit purpose:** mark the quarantined row as payable after
operator review. The successful resolution remains out of
`spec022_payable_request_credits`, §7 settlement, and SPEC-016
payout until `force_credit_matures_at_utc`. The maturity timestamp
is `created_at_utc + billing.force_credit_settlement_hold_seconds`
and defaults to 24h.

**Not reason-gated (v0.6 honest disclosure).** Shipped force-credit
(`internal/billing/quarantine.go`) accepts **any** `quarantined = 1`
row **regardless of `quarantine_reason`** — there is no reason
allowlist. This is in tension with the v0.3.3 changelog's "Quarantine
rule narrowing" pre-#169 stance (§ Change log v0.3.3) that
integrity reasons (`invalid_usage_tokens`, `missing_config_snapshot`,
`missing_cache_config_snapshot`, `reconciliation_mismatch`,
`operator_split_mismatch`, `conflicting_settlement_id`, etc.) "MUST
stay quarantined": §11.6.1 (the #169 operator-resolution mechanism)
does **not** enforce that restriction in code — it relies on operator
discipline plus the maturity hold, audit log (§11.6.4), and correction
window (§11.6.2). Because a **recovery flag-only** quarantine can leave
non-zero credits stored (§2.7), force-crediting such an integrity-reason
row re-admits and pays those retained credits. **Carried policy
follow-up:** whether force-credit should enforce a `quarantine_reason`
allowlist (block integrity reasons, permit only reviewable classes) is
an open money-path decision; v0.6 documents the shipped un-gated
behavior, it does not ratify it.

**Path parameter:** `request_credit_id` MUST be the integer
primary key of a row in `ledger_request_credits`. Decimal digits
only; any other character returns HTTP 400 `bad_request`.

**Auth:** operator key (per §11). Missing OR wrong key returns
HTTP 403 `forbidden` with the §11 envelope. (This matches the
existing §11.1 / §11.2 / §11.3 admin contract — the prior R2
draft introduced a 401/403 split that conflicted with §16.1
"Invalid or missing key returns 403" and AC-ENDPOINTS-AUTH; v0.4
uses the existing global posture for consistency.)

**Request body:** JSON object with these fields:

| Field | Type | Required | Validation |
|---|---|---|---|
| `operator_id` | string | yes | 1..64 chars after trim; charset `[A-Za-z0-9_.-]` only; identifies the operator-key user; the audit trail proves operator-KEY use, not human identity (per §11.6.4 attribution note) |
| `reason` | string | yes | 1..500 chars after trim; per-character reject classes per §11.6.3 |

Body MUST be `Content-Type: application/json` (or HTTP 415).
Empty body → HTTP 400. Duplicate JSON keys, unknown JSON keys, or
a top-level non-object → HTTP 400 `bad_request`. Body exceeding 4
KiB → HTTP 413. Validation failures return HTTP 422
`unprocessable_entity` with one of the `code` values enumerated
in §11.6.1.1 (no echo of submitted values to avoid log-injection).

##### 11.6.1.1 Response code table (normative)

| HTTP | `code` | Trigger |
|---|---|---|
| 200 | (n/a — success body) | resolution row inserted; see §11.6.1 200 example |
| 400 | `bad_request` | path `{request_credit_id}` not a base-10 integer, OR overflows int64, OR body not valid JSON, OR top-level not an object, OR contains duplicate keys, OR contains unknown keys |
| 403 | `forbidden` | missing OR wrong operator key (per §11, §16.1 envelope) |
| 404 | `not_found` | (a) the endpoint's config flag is `false` — endpoint is route-layer disabled per §11.5 launch-gate item 10; OR (b) the flag is true but no `ledger_request_credits` row exists with that `id`; the response body is identical in both cases (no leak of which) |
| 405 | `method_not_allowed` | method is not POST |
| 409 | `already_resolved` | same-kind repeat, third resolution attempt, or other already-resolved state that is not an allowed hold-window correction (per §11.6.2) |
| 409 | `resolution_locked` | opposite-kind correction attempted after the hold window has elapsed |
| 413 | `request_too_large` | body > 4 KiB |
| 415 | `unsupported_media_type` | `Content-Type` not `application/json` |
| 422 | `not_quarantined` | row exists but `quarantined=0` |
| 422 | `evidence_archived_unpayable` | force-credit only (v0.6.129): the credit's evidence was archived as never payable (SPEC-022 R-15.13) |
| 422 | `empty_reason` | `reason` is whitespace-only after trim |
| 422 | `reason_too_long` | trimmed `reason` length > 500 |
| 422 | `unsanitized_reason` | `reason` contains a rejected codepoint per §11.6.3 |
| 422 | `invalid_utf8` | `reason` or `operator_id` not well-formed UTF-8 |
| 422 | `bad_operator_id` | `operator_id` empty after trim, length > 64, or contains characters outside `[A-Za-z0-9_.-]` |
| 422 | `missing_field` | `operator_id` or `reason` field absent from body |
| 500 | `internal_error` | any unreachable FK / CHECK violation surfaces after validation (NOT silent corruption) |

All error responses follow the §11 envelope shape.

**HTTP 200 JSON response on success:**

```json
{
  "request_credit_id": 12345,
  "resolution_kind": "force_void",
  "operator_id": "alice",
  "resolution_reason": "Duplicate row confirmed via gateway audit log",
  "created_at_utc": "2026-07-12T18:23:51.000000000Z",
  "force_credit_matures_at_utc": null,
  "correction_deadline_at_utc": "2026-07-13T18:23:51.000000000Z"
}
```

The 200 body is a top-level resolution object mirroring the
inserted row. The 409 body is the §11 error envelope with
`existing_resolution` nested inside (§11.6.2) — different shape.

#### 11.6.2 Idempotency and corrective resolution rule

v0.5 removes `UNIQUE(request_credit_id)` but keeps idempotency at
the handler layer. A second same-kind POST against the same
`request_credit_id` — even with a different `reason` — MUST return
HTTP 409 `conflict` with this body:

```json
{
  "error": {
    "code": "already_resolved",
    "message": "row already resolved",
    "existing_resolution": {
      "request_credit_id": 12345,
      "resolution_kind": "force_void",
      "operator_id": "alice",
      "resolution_reason": "Duplicate row confirmed via gateway audit log",
      "created_at_utc": "2026-07-12T18:23:51.000000000Z",
      "force_credit_matures_at_utc": null,
      "correction_deadline_at_utc": "2026-07-13T18:23:51.000000000Z"
    }
  }
}
```

Exactly one opposite-kind correction is allowed while the hold
window is open. A `force_credit` row can be corrected to
`force_void` before `force_credit_matures_at_utc`. A `force_void`
row can be corrected to `force_credit` before that row's persisted
`correction_deadline_at_utc`. The latest row wins for current-state
projection. A third resolution attempt returns 409
`already_resolved`; an opposite-kind correction after the hold
window returns 409 `resolution_locked`.

The endpoint MUST also enforce, INSIDE the same `BEGIN IMMEDIATE`
transaction that performs the resolution INSERT:

- HTTP 404 `not_found` when no `ledger_request_credits` row has
  the given `id`.
- HTTP 422 `not_quarantined` when the row exists but
  `quarantined=0`.
- (v0.6.129) For force-credit, HTTP 422 `evidence_archived_unpayable`
  when the credit has a never-payable marker
  (`settlement_evidence_archived_unpayable_credits`, SPEC-022 R-15.13).
  Its evidence is gone, so it could not be paid correctly. A trigger on
  `ledger_quarantine_resolutions` refuses such an insert as well.

Both checks happen on `ledger_request_credits` (the base ledger
row); they are NOT a TOCTOU pre-check on
`ledger_quarantine_resolutions`. The current-state lookup,
correction-window decision, resolution INSERT, and audit INSERT
MUST happen inside one `BEGIN IMMEDIATE` transaction.

**Conflict and SQLite error-class mapping.** When the lifecycle
decision or INSERT into `ledger_quarantine_resolutions` fails:

- Same-kind repeat or third resolution → HTTP 409
  `already_resolved`; the handler MUST re-read the latest row to
  populate `existing_resolution`.
- Opposite-kind correction after the hold window → HTTP 409
  `resolution_locked`; the handler MUST re-read the latest row to
  populate `existing_resolution`.
- `SQLITE_CONSTRAINT_CHECK` on the `resolution_kind` CHECK → HTTP
  500 `internal_error`. The endpoint MUST never insert any
  resolution kind outside `force_void` / `force_credit`; if a 500
  surfaces here it indicates an IMPL bug, not silent corruption.
- `SQLITE_CONSTRAINT_FOREIGN_KEY` → unreachable after the 404
  precondition; HTTP 500 `internal_error` if it surfaces.
- `SQLITE_CONSTRAINT_CHECK` on length checks → unreachable after
  endpoint validation; HTTP 500 `internal_error`.

#### 11.6.3 Reason-string sanitization

The `reason` field is written verbatim into the audit log and the
ledger table. Per-codepoint reject classes:

1. **UTF-8 well-formedness:** invalid sequences → HTTP 422
   `invalid_utf8`. (Reject before length-measurement.)
2. **ASCII control reject:** bytes `0x00..0x1F` (excluding `\t`,
   `\n`, `\r`) and `0x7F` → HTTP 422 `unsanitized_reason`.
3. **C1 control reject:** code points `U+0080..U+009F` → HTTP 422.
4. **Unicode bidi / format reject:** U+200E, U+200F, U+202A..U+202E,
   U+2066..U+2069 → HTTP 422.
5. **Unicode zero-width / BOM reject:** U+200B..U+200D, U+FEFF → HTTP 422.
6. **Unicode variation selectors / tag chars / private-use:**
   U+FE00..U+FE0F, U+180B..U+180D, U+E0000..U+E007F, U+E0080..U+E00FF,
   U+E000..U+F8FF, U+F0000..U+FFFFD, U+100000..U+10FFFD → HTTP 422.
7. **Unicode `Default_Ignorable_Code_Point` (DICP) set:** every
   codepoint with `Default_Ignorable_Code_Point=Yes` in Unicode
   16.0 `DerivedCoreProperties.txt` MUST be rejected with HTTP 422
   `unsanitized_reason`. The reference list (Unicode 16.0):
   - U+00AD (SOFT HYPHEN)
   - U+034F (COMBINING GRAPHEME JOINER)
   - U+061C (ARABIC LETTER MARK)
   - U+115F, U+1160 (HANGUL CHOSEONG/JUNGSEONG FILLER)
   - U+17B4, U+17B5 (KHMER vowel-inherent markers)
   - U+180B..U+180D (Mongolian variation selectors — also in #6)
   - U+180E (MONGOLIAN VOWEL SEPARATOR)
   - U+180F (MONGOLIAN FREE VARIATION SELECTOR FOUR — Unicode 14+)
   - U+200B..U+200F (zero-width + LRM/RLM — also in #4/#5)
   - U+202A..U+202E (bidi controls — also in #4)
   - U+2060..U+2064 (WORD JOINER + invisible operators)
   - U+2065 (reserved)
   - U+2066..U+2069 (bidi isolates — also in #4)
   - U+206A..U+206F (deprecated format chars — DICP per Unicode 16.0)
   - U+3164 (HANGUL FILLER)
   - U+FE00..U+FE0F (variation selectors — also in #6)
   - U+FEFF (ZWNBSP / BOM — also in #5)
   - U+FFA0 (HALFWIDTH HANGUL FILLER)
   - U+FFF0..U+FFF8 (reserved)
   - U+1BCA0..U+1BCA3 (Duployan shorthand format)
   - U+1D173..U+1D17A (musical-notation format chars)
   - U+E0000 (reserved; tag identifier)
   - U+E0001 (LANGUAGE TAG)
   - U+E0002..U+E001F (reserved tag range between LANGUAGE TAG
     and TAG SPACE; DICP=Yes per Unicode 16.0)
   - U+E0020..U+E007F (tag chars — also in #6)
   - U+E0080..U+E00FF (reserved tag range — also in #6)
   - U+E0100..U+E01EF (variation selectors supplement)
   - U+E01F0..U+E0FFF (reserved supplementary tag plane)
   The implementation MUST source this list from the Unicode 16.0
   `DerivedCoreProperties.txt` file (or equivalent shipped data)
   rather than re-deriving from the SPEC's enumerated ranges,
   because Unicode property assignments can shift between
   versions and the DICP=Yes set is the load-bearing identity. A
   future Unicode-version bump in the coordinator MUST re-extract
   the list; the SPEC pins Unicode 16.0 as the v0.4 reference.

Length is measured AFTER trimming whitespace (`\t \n \r \v \f` +
ASCII space), NOT raw byte length, BEFORE the per-codepoint
checks. Empty after trim → HTTP 422 `empty_reason`. Trimmed
length > 500 → HTTP 422 `reason_too_long`.

The `operator_id` field is subject to the same UTF-8 well-formedness
rule (1) and the same length-after-trim rule (1..64 instead of
1..500), plus the explicit charset restriction `[A-Za-z0-9_.-]`.
Any character outside that set → HTTP 422 `bad_operator_id`.

Implementation MUST use `json.Marshal` for the audit-log payload
(never hand-rolled JSON concatenation). The sanitizer is
REJECT-based, not transform-based.

#### 11.6.4 Audit-log emit (mandatory on success)

Every successful 200 response from §11.6.1 MUST write exactly one
row into the existing `audit_log` table (defined at
`coordinator/internal/audit/store.go` line 87) WITHIN the
same SQLite `BEGIN IMMEDIATE` transaction as the
`ledger_quarantine_resolutions` INSERT. Atomic on success; absent
on failure (audit-log INSERT failure MUST roll back the resolution
INSERT).

**Insertion-path requirement.** The audit row MUST be INSERTed
via the SAME `*sql.Tx` that performs the resolution INSERT —
directly via raw SQL against the `audit_log` table — NOT via the
`audit.Store.Insert(...)` helper. The `audit.Store` opens its own
`*sql.DB` handle (per `cmd/coordinator/main.go` line 153) so calls
through the helper cannot participate in the billing transaction.
The endpoint handler MUST emit the audit row as part of the
billing transaction by executing the equivalent
`INSERT INTO audit_log (ts_utc, event_type, provider_id, payload_json) VALUES (?, ?, ?, ?)`
statement on the resolution-INSERT `*sql.Tx`. The `audit_log`
table is shared (single SQLite database file); only the insertion
code path differs.

Event type: `ledger_quarantine_force_void`. Severity: WARN.
`provider_id` column equals the `provider_id` from the resolved
`ledger_request_credits` row. `ts_utc` equals the resolution's
`created_at_utc`.

`payload_json` MUST be a JSON object (built with `json.Marshal`)
with EXACTLY these fields:

| Field | Type | Source |
|---|---|---|
| `severity` | string | constant `"WARN"` |
| `operator_attribution` | string | constant `"operator_key_self_asserted"` — makes the limitation forensically explicit |
| `operator_id` | string | request body, post-sanitization (§11.6.3) |
| `request_credit_id` | integer (int64) | path parameter |
| `request_id` | string | `request_id` column of base row |
| `attempt_n` | integer (int64, >=0) | `attempt_n` column of base row |
| `provider_id` | string | `provider_id` column of base row |
| `quarantine_reason` | string \| null | `quarantine_reason` column of base row |
| `resolution_reason` | string | request body, post-sanitization |
| `ts_utc` | string (RFC3339Nano) | identical byte value to `ledger_quarantine_resolutions.created_at_utc` |

Severity is WARN because this is money-path operator action (it
modifies what `quarantined_count` returns, which is operator-
visible). The retention sweep (`audit.Store.PruneBefore`) treats
these like any other audit row.

**Operator attribution caveat.** `operator_id` is free-form input
from the POST body and is NOT bound to any authenticated
principal in v0.4 — the §11 operator-key authentication proves
only that some holder of the operator key made the call. The
`operator_attribution: "operator_key_self_asserted"` constant in
the payload makes this limitation visible to a forensic reader
who sees only the audit row.

**Config-flag flip auditing.** Every hot-reload-acknowledged
CHANGE to `billing.quarantine_resolution_force_void_enabled` or
`billing.quarantine_resolution_force_credit_enabled` — i.e., the
post-reload value differs from the pre-reload value —
MUST emit a separate audit-log row with `event_type =
"billing_config_flag_changed"`, payload `{"flag":
"quarantine_resolution_force_void_enabled"|"quarantine_resolution_force_credit_enabled"|"ceiling_restatement_enabled", "old_value": <bool>,
"new_value": <bool>, "reload_source": "sighup"|"http_reload",
"ts_utc": "<RFC3339Nano>"}`. The `reload_source` enum is
restricted to actual reload mechanisms; v0.5 does NOT emit at
startup, because "no prior acknowledged value" has no defined
`old_value` and the startup `ledger_config_snapshots` row already
captures the initial state. A reload that ACKNOWLEDGES the same
value (no change) MUST NOT emit. This is in addition to the
existing `ledger_config_snapshots` row §13.2 already requires;
it surfaces the flip as a discrete WARN event so an audit-log
scan can correlate quarantine resolutions to the flag state at
the time.

#### 11.6.5 Reader-side composition (SPEC-007 explorer and §11 aggregates)

v0.4's force-void resolution does NOT add a row to the payable
set. v0.5's force-credit resolution adds a row to the payable set
only after the hold matures and only while `force_credit` is the
latest resolution. Included aggregations and §7 settlement MUST use
the `spec022_payable_request_credits` projection rather than a raw
`quarantined=0` filter. The OPEN aggregation remains a count of
quarantined rows with no resolution history. SPEC-007 explorer
detail MUST expose both the latest/current resolution and ordered
history after v0.5 removes `UNIQUE(request_credit_id)`.

Define one reusable SQL fragment:

```sql
-- OPEN set: quarantined rows awaiting operator decision.
OPEN_PREDICATE :=
  (ledger_request_credits.quarantined = 1
   AND NOT EXISTS (SELECT 1
                     FROM ledger_quarantine_resolutions r
                    WHERE r.request_credit_id = ledger_request_credits.id))
```

Force-voided rows are a resolved-and-excluded third state: still
have `quarantined=1` in the base table, have a corresponding row
in `ledger_quarantine_resolutions` with `resolution_kind = 'force_void'`,
and match NEITHER the v0.3.3 `quarantined=0` payable filter NOR
the new `OPEN_PREDICATE`.

Concrete touch-list:

| Reader | v0.3.3 filter | v0.5 filter |
|---|---|---|
| §11.1 `total_gross_credits`, `total_provider_credits`, `total_operator_credits`, `current_window_provider_credits` | `WHERE quarantined=0` | use `spec022_qualified_request_credits` (§7.9) |
| §11.1 `quarantined_count` | `WHERE quarantined=1` | `WHERE OPEN_PREDICATE` — narrows to exclude voided rows |
| §11.2 per-provider rollup credits | `WHERE quarantined=0` | use `spec022_qualified_request_credits` (§7.9) |
| §11.2 per-provider `quarantined_count` | `WHERE quarantined=1` | `WHERE OPEN_PREDICATE` |
| §11.3 reconcile `provider_gross_credits`, `buyer_equivalent_credits` | `WHERE quarantined=0` | use `spec022_qualified_request_credits` (§7.9) |
| §11.3 reconcile `rows_quarantined` | `WHERE quarantined=1` | `WHERE OPEN_PREDICATE` |
| §11.4 `/providers/{id}/earnings` `total_credits`, `current_window_credits` | `WHERE quarantined=0` | use `spec022_payable_request_credits` |
| §7 settlement sweep | `WHERE quarantined=0` | materialize one run-local eligible set equivalent to `spec022_payable_request_credits`, plus §7.4.1 old-window protection |
| SPEC-007 explorer quarantined-row detail view | `WHERE quarantined=1` (no resolution data) | current projection uses the latest row by `(created_at_utc DESC, id DESC)`; history projection returns all rows ordered by `(created_at_utc ASC, id ASC)` |

The §11.3 reconcile response also gains a new top-level field
`rows_force_resolved_in_range` (integer, COUNT of
`ledger_quarantine_resolutions` rows with `created_at_utc` in
[from_utc, to_utc]). v0.5 counts both `force_void` and
`force_credit` resolutions.

The §10.3 AC-H005 `delta_gross_credits` contract remains clean-range
zero. Force-void rows stay excluded from provider gross. Force-credit
rows shift into provider gross only after maturity, through the same
`spec022_payable_request_credits` projection used by §11 and §7.

#### 11.6.6 Rate limit, concurrency, and threat-model notes

The endpoint shares the existing `/admin/*` rate-limit posture
(per §11 preamble — operator key, /admin/* bucket). Authentication
runs before the operator-key bucket so unauthenticated traffic cannot
drain authenticated admin capacity. After successful operator-key
authentication, every response code path — 200, 4xx, 5xx — consumes
the SAME bucket; authenticated failure responses (404, 409, 422, etc.)
do NOT bypass.

Concurrent POSTs against the same `request_credit_id` race at the
UNIQUE constraint layer: SQLite's serialization yields exactly
one INSERT success (200) and one or more 409 conflicts. The
endpoint MUST NOT pre-check existence in
`ledger_quarantine_resolutions` and then INSERT — TOCTOU race.
Single `INSERT … ON CONFLICT(request_credit_id) DO NOTHING
RETURNING …` (or equivalent: catch SQLITE_CONSTRAINT_UNIQUE on
a bare INSERT) is the correct shape.

**Threat-model acceptances (v0.4).**

1. **Operator-key user enumeration of `request_credit_id`.**
   Distinct 404 / 422 `not_quarantined` / 409 status codes reveal
   whether an ID exists / is quarantined / already resolved. The
   endpoint is `/admin/*`-gated; the status distinction is
   operator UX (different remediation paths), accepted under the
   v0.4 threat model.
2. **Self-asserted `operator_id`.** Per §11.6.4: the audit trail
   proves operator-KEY use, not human identity. The
   `operator_attribution` constant in the payload makes the
   limitation forensically explicit.
3. **Money-out risk bounded by hold.** Force-credit can produce a
   payable row only after the hold elapses. A mistaken force-credit
   can be corrected to force-void during that window; settlement
   snapshots acquire `BEGIN IMMEDIATE` so a correction cannot
   interleave with payout-ready materialization.

### 11.7 D1a wholesale period statements

**Method and path:**
- `GET /admin/ledger/wholesale-statements` — list statements (optional `account_id`, `period=YYYY-MM`).
- `POST /admin/ledger/wholesale-statements` — generate or refresh the UTC calendar-month statement for `account_id`.
- `GET /admin/ledger/wholesale-statements/{statement_id}` — JSON body. `?format=csv` returns the same line items as CSV.

**Auth requirement:** operator key. Same `/admin/*` bucket as §11.1.

**Purpose:** operator-issued monthly USD statement for a named wholesale partner. This is not a Stripe invoice, not a buyer-facing checkout, and not a live 402.

**Source of truth:** `request_log` rows for that `account_id` in `[period_start_utc, period_end_utc)` with HTTP `status=200`. The original buyer model string is preserved on `request_log.model` so paid vs `-free` alias split is exact.

**Line items:**
- Paid SKU: USD from rate-card credits × `usd_per_million_credits` (integer micro-dollars).
- Declared free SKU (a `-free` wire id that resolves to a declared free model, for example `mlx-community/llama-3.2-3b-instruct-4bit-free`): `$0` to the partner. Other `-free` wire ids are paid SKUs. Provider `ComputeCredits` for those rows is unchanged (D3/D5).

**Identifiers:** `wholesale_statement_id` (opaque). MUST NOT use `invoice_id` or `buyer_invoice`.

**Idempotency:** generating the same `(account_id, period_start_utc, period_end_utc)` replaces the draft row in place. Issued statements are not silently rewritten; a later POST returns 409 unless `force=true` (operator explicit).

**HTTP 402:** these endpoints never cause live partner inference to return 402.

**Rate generation and aggregate arithmetic (v0.6.9, SPEC-005-R013 I5):**
- A statement MUST NOT price from the current in-memory table. Each source row is priced at its own **generation**: the rate row and `global_multiplier_ppm` of the `ledger_config_snapshots` row linked to that request through `ledger_provider_identity_snapshots.config_snapshot_id`, joined on the identity key `(request_id, attempt_n, provider_assigned_id)` (§4.8). A NULL `request_log.attempt_n` is derived by the one shared ordinal expression that recovery and the admin reconcile use; every copy of that expression MUST be the same definition. An identity persisted at a hot-path-derived ordinal that differs from `request_log.attempt_n` (an ambiguous-attempt row) is matched by trying both ordinals. Any linked non-null id wins; only when no linked id exists is the snapshot in effect at the row's `ts_utc` used (the §4.7 fallback). The rate row is resolved within that generation's `rate_card_json` by the §5.5 lookup.
- If the identities of one request attempt resolve to different `(rate row, global_multiplier_ppm)` pairs, statement generation MUST fail closed with a named error and issue no line.
- Rows are grouped by `(model, resolved rate row, global_multiplier_ppm)`. Group gross is the exact §5.3 numerator over the group's summed tokens — `(Σprompt × prompt_rate + Σcompletion × completion_rate) × global_multiplier_ppm` — computed in arbitrary precision and rounded half-even by `1_000_000 × 1_000_000` exactly as §5.2. The per-request 10,000,000-token bound and int64-overflow zeroing (§5.3 gate 3) are request-scoped guards and MUST NOT apply to the statement aggregate. A group or line gross that exceeds int64 MUST fail the statement closed; it MUST NOT be zeroed, clamped, or truncated. Line gross is the sum of its group grosses; USD is line gross × `usd_per_million_credits` in integer micro-dollars (unchanged conversion, process peg).
- For any group whose totals lie within the request-scoped bounds, group gross MUST equal `ComputeCredits` over the summed tokens. For a period with one `(rate row, multiplier)` per model and at most 10,000,000 tokens per model, the statement output is byte-identical to pre-v0.6.9 output. Pre-v0.6.9 statements zeroed a model-month above 10,000,000 tokens (partner under-billing); v0.6.9 corrects it.
- **List-price semantics.** The billed tokens are the persisted `request_log.prompt_tokens` and `request_log.completion_tokens` columns (provider-reported, as bounded by the hot path before the row is written), priced at the generation's prompt and completion rates. No cache-hit discount and no completion clamp apply to a statement; the discount applies to provider credits only, and the clamp to provider credits and verified buyer debits (§5.3, §6.1). The free-SKU rule and quarantine treatment are unchanged.

## 12. Buyer-balance interaction (D7)

This section implements the locked buyer-balance decision (D7) by leaving buyer balance enforcement to SPEC-006 and crediting providers for legitimate completed work regardless of buyer quota state.

SPEC-005 does not enforce buyer quota.
SPEC-006 gateway quota is authoritative.
If the gateway forwarded and the provider performed work, provider credit follows section  6.
Over-quota overshoot does not zero provider credit.
Operator recourse is quota tuning, not provider clawback.

## 13. Configuration

This section implements D2-D6 and D9 config commitments (D2)(D3)(D4)(D5)(D6)(D9) by keeping the cadence, threshold, rate card, multiplier, split, and recovery windows in coordinator.yaml with immutable row snapshots.

All SPEC-005 configuration lives in coordinator.yaml.
Config changes affect only new request-credit rows.

| Key | Type | Default | Notes |
|---|---|---|---|
| `rewards.global_multiplier` | number | `1.0` | operator volume knob; parse to PPM |
| `rewards.provider_share` | number | `0.90` | parse to provider_share_bps=9000 |
| `rewards.rate_card.default.prompt_credits_per_mtok` | integer | `500000` | default prompt rate; code default when the yaml omits it. The shipped yaml sets the SPEC-023 §3.3.2 rule-8 minimum (13500 since 2026-11-30) |
| `rewards.rate_card.default.completion_credits_per_mtok` | integer | `1000000` | default completion rate; code default when the yaml omits it. The shipped yaml sets the rule-8 minimum (27000 since 2026-11-30) |
| `rewards.rate_card.default.prompt_cache_hit_credits_per_mtok` | integer | *unset* → prompt rate | default cache-hit rate for prefix-cache-reused prompt tokens (SPEC-024); **when unset, cached tokens bill at the full prompt rate — no discount** (§5.3, §5.5). Config load enforces `0 <= value <= prompt_credits_per_mtok` (§5.3.1); a value above the prompt rate or negative fails startup. |
| `rewards.rate_card.<model>.prompt_credits_per_mtok` | integer | `model-specific` | enumerated model prompt rate |
| `rewards.rate_card.<model>.completion_credits_per_mtok` | integer | `model-specific` | enumerated model completion rate |
| `rewards.rate_card.<model>.prompt_cache_hit_credits_per_mtok` | integer | *unset* → prompt rate | enumerated model cache-hit rate (SPEC-024); unset ⇒ full prompt rate |
| `settlement.cadence_days` | integer | `7` | weekly cadence |
| `settlement.min_payout_credits` | integer | `500000` | threshold |
| `settlement.min_credit_age_hours` | integer | `0` | §7.9 age every provider credit reaches before it settles; 0 is off; at most 8760; SIGHUP-reloadable |
| `settlement.card_funded_hold_hours` | integer | `720` | §7.9 the same for credits of card-funded requests; 0 is off; at most 8760; SIGHUP-reloadable. Payment holds (§7.9 item 4) apply whatever the value |
| `settlement.startup_reconcile_window_hours` | integer | `24` | startup scan window |
| `settlement.nightly_reconcile_window_days` | integer | `7` | nightly scan window |
| `settlement.recovery_grace_seconds` | integer | `30` | recovery scan grace cutoff |
| `settlement.job_enabled` | boolean | `true` | test-disable switch for scheduler only |
| `billing.quarantine_resolution_force_void_enabled` | boolean | `false` | route-layer gate for force-void |
| `billing.quarantine_resolution_force_credit_enabled` | boolean | `false` | route-layer gate for force-credit |
| `billing.force_credit_settlement_hold_seconds` | integer | `86400` | pre-payout hold for force-credit maturity; zero/missing uses the default |
| `billing.ceiling_restatement_enabled` | boolean | `false` | route-layer gate for the §7.5b one-time ceiling restatement; SIGHUP-reloadable, each flip audited as `billing_config_flag_changed` |
| `endpoints.provider_earnings.rate_limit_per_minute` | integer | `60` | per-provider read limit for earnings endpoint |

The SQLite files governed by §10.1 MUST run in WAL mode. SPEC-005 behavior is
undefined under `journal_mode = DELETE` or when a physical WAL has no bounded
checkpoint owner.

### 13.1 Initial placeholder rate card

| Model class | prompt credits/Mtok | completion credits/Mtok |
|---|---:|---:|
| 7B, e.g. `mlx-community/Qwen2.5-7B-Instruct-4bit` | 1000000 | 2000000 |
| 3B, e.g. `mlx-community/Llama-3.2-3B-Instruct-4bit` | 500000 | 1000000 |
| default | 500000 | 1000000 |

### 13.2 Hot reload

New values apply only after reload acknowledgement.
Rows snapshot the applied values.
The coordinator MUST insert a `ledger_config_snapshots` row on startup and after each valid reload acknowledgement.
Invalid reload keeps prior valid config.
Cold start without default rate-card row fails.
Recovery MUST use historical `ledger_config_snapshots`; it MUST NOT price old request_log rows from a newer acknowledged config.

**Price-change propagation contract (v0.6.9, SPEC-005-R013 I3).** A MoneyTable-A price change takes effect for billing at the SIGHUP publication step (R013 I2); it never waits for downstream convergence. The public signed card converges downstream on a bounded schedule for exactly one path: coordinator → buyer gateway public-feed cache (at most 300 s, body and signature cached as one unit) → one direct client that honors the forwarded `Cache-Control: public, max-age=300` (at most 300 s more), so such a client observes the new card within 600 s of publication (SPEC-006-R008). Further intermediary caches, provider CLIs (next scheduled fetch), and partner ingest (their own cadence) have no bound. The published card is a recommendation feed and is informational for every consumer except the coordinator's own billing: a stale downstream copy is never a billing fault. The same contract applies to runtime-lane price changes.

**v0.5 route-layer flags and hold (issue #253).** The
`billing.quarantine_resolution_force_void_enabled` and
`billing.quarantine_resolution_force_credit_enabled` booleans are
route-layer hot-reload settings: a flip applies on the next inbound
HTTP request, NOT just to "new request-credit rows" as the
pre-v0.4 hot-reload prose implied. Each flip is recorded in
`ledger_config_snapshots` (existing §4.7 mechanism) AND emits an
explicit WARN audit-log row per §11.6.4 "Config-flag flip
auditing". The coordinator MUST treat the flags as
strictly-additive: the GET-summary path (§11.1
`quarantined_count`) reads the same database regardless of flag
values; only the POST §11.6.1 endpoints observe their flags.
`billing.force_credit_settlement_hold_seconds` is snapshotted with
the route flags and applies to subsequently inserted force-credit
resolution rows.

## 14. Instrumentation and metrics

- Metric: per-provider total credits. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: current-window credits. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: pending payout-ready rows. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: pending payout-ready credits. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: quarantined rows. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: breaker-qualifying faults. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: null-usage zero-credit rows. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: startup recovery rows. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: nightly recovery rows. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: reconciliation delta. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: rate-card default fallback count. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: unknown model count. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: settlement job duration. Source: section  11 endpoints. No new metrics surface in v1.
- Metric: idempotent settlement replay count. Source: section  11 endpoints. No new metrics surface in v1.

## 15. Backward compatibility

### 15.1 Pre-v1.2.4 cancel usage

Use byte-estimation fallback only when usage is absent.
Use the §5.3 byte estimate: `ceil(bytes_emitted_so_far / tier2.output_bytes_per_token_ceiling)` (default 16; the prior `/4` is superseded — runbook item 2 / § 6.8).
Set usage_source=byte_estimated.

### 15.2 attempt_n derivation

**SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168) — current rule:** the canonical attempt ordinal is `request_log.attempt_n` (populated at INSERT time by the writer as `COUNT(*) FROM request_log WHERE account_id IS ? AND request_id = ?` within the same writer transaction). Read-side consumers (SPEC-005 §8.2, §10.4, §15.2 itself) MUST copy `request_log.attempt_n` directly when non-NULL.

**Legacy fallback (v0.3.1 / SPEC-002 v1.5.0 / issue #211) — retained for the v1.5.2 rollout window:** when `request_log.attempt_n IS NULL` (pre-v1.5.2 row OR rollback window), rows are grouped by `(account_id, request_id)` (using SQLite `IS` so legacy NULL-`account_id` rows cluster identically to pre-v0.3.1 behavior) and ordered within each group by `request_log.id ASC`. The first ordered row maps to `attempt_n=0`; the second to `attempt_n=1` only with explicit `retried` semantics; the third and later receive `attempt_n=2, 3, ...` from the same deterministic id-ASC arithmetic and are credited normally — byte-identical to what the writer would have persisted under v1.5.2.

**Migration acceptance:** on a backfilled deployment (operator has run `backfill-attempt-n` and `--check` reports `populated`), the legacy fallback path is unreachable in steady state but remains in IMPL code as a defense against future schema-rollback windows. Both paths produce byte-identical ordinals because the writer's INSERT-time COUNT and the fallback's read-time COUNT compute the same value over the same row set.

The only steady-state quarantine class under v0.3.3 is `attempt_n=1` with `retried=0` (legitimate retry without explicit marker), resolved via the SPEC-005 §OQ-5 admin surface (issue #169).

### 15.3 Unknown models

Use default rate-card row.
Snapshot default rates on row.
Expose fallback count to operator metrics.

### 15.4 Missed settlement

Rerun is safe.
Idempotency key prevents duplicate payout-ready rows.
All unsettled rows up to window end are included.

## 16. Security and privacy

This section implements the locked billing, unit, and visibility decisions (D1)(D6)(D11) by keeping SPEC-005 economics internal, authenticated, and credit-denominated.

### 16.1 Admin auth

/admin/ledger/* uses existing operator-key auth.
Invalid or missing key returns 403.
Admin endpoints are coordinator-side, not gateway-side.

### 16.2 Provider auth

Provider earnings uses FR-P12.
Authenticated provider must match path provider.
Provider earnings are provider-private.

### 16.3 Buyer secrecy

No SPEC-005 endpoint is buyer-facing.
No buyer-visible response may leak provider earnings.
SPEC-005 adds no buyer-visible headers.

### 16.4 Rate-card privacy

Full rate card is not public.
Provider endpoint may return only models served by that provider.
Admin endpoint may expose full operator view.

### 16.5 Audit trail

Hot-path rows append only.
Settlement and quarantine are bounded exceptions.
Future manual review should append audit events.

**v0.4 (issue #169) audit-log event types.** Two new `audit_log.event_type`
values are introduced:
- `ledger_quarantine_force_void` — emitted per §11.6.4 on every
  successful 200 from `POST /admin/ledger/quarantine/{id}/force-void`.
- `billing_config_flag_changed` — emitted per §11.6.4 on every
  hot-reload-acknowledged change to
  `billing.quarantine_resolution_force_void_enabled` (and any
  future quarantine-resolution flag added by a later SPEC bump).
Both are severity WARN. Both are written through the billing
store's `*sql.Tx` (not via `audit.Store.Insert`) per §11.6.4
insertion-path requirement, so they share atomicity with the
operational write (resolution INSERT or config-snapshot row).

## 17. Failure modes

Endpoint failures MUST return the section  11 JSON error envelope and no ledger data.

| Failure | Surface | Result | Required behavior |
|---|---|---|---|
| Admin key invalid | /admin/ledger/* | 403 | JSON envelope; no ledger data |
| Admin key missing | /admin/ledger/* | 403 | JSON envelope; no ledger data |
| Provider token missing | /providers/{provider_id}/earnings | 401 | JSON envelope; no provider data |
| Provider token invalid | /providers/{provider_id}/earnings | 401 | JSON envelope; no provider data |
| Provider token wrong subject | /providers/{provider_id}/earnings | 403 | JSON envelope; no provider data |
| Provider tokens disabled in deployment | /providers/{provider_id}/earnings | route disabled | provider economics available only through `/admin/ledger/providers` |
| Unknown provider_id | /providers/{provider_id}/earnings | 404 | JSON envelope; no enumeration |
| Provider earnings read limit exceeded | /providers/{provider_id}/earnings | 429 | JSON envelope; no provider data |
| Settlement crash before payout row | settlement goroutine | retry | source rows remain unsettled |
| Settlement crash after payout row | settlement goroutine | repair | rerun marks matching source rows |
| Missing ledger row | startup/nightly | repair | write deterministic recovery row |
| WAL mode missing | coordinator startup | startup failure | fail fast before SPEC-005 ledger work |
| Orphan ledger row | startup/nightly | quarantine | quarantined=1 |
| Missing default rate | config load | startup failure | unknown models cannot be priced |
| Invalid multiplier | config reload | reload failure | keep prior valid config |
| audit_log INSERT fails during quarantine-resolution POST (v0.5) | /admin/ledger/quarantine/{id}/force-void or /force-credit | 500 `internal_error` | the same `BEGIN IMMEDIATE` transaction MUST roll back; no resolution row inserted; no audit row written; client retry safe |
| Same-kind already-resolved row hit by second POST (v0.5) | /admin/ledger/quarantine/{id}/force-void or /force-credit | 409 `already_resolved` | response includes latest `existing_resolution`; no second same-kind resolution row; no second audit row; rate-limit bucket charged |
| Correction after hold expires (v0.5) | /admin/ledger/quarantine/{id}/force-void or /force-credit | 409 `resolution_locked` | response includes latest `existing_resolution`; no corrective row; no audit row |
| Route flag disabled (v0.5) | /admin/ledger/quarantine/{id}/force-void or /force-credit | 404 `not_found` | same body as row-not-found 404; no flag-leak; no resolution INSERT; no audit row |

## 18. Acceptance criteria

Every AC is deterministic and requires no live network.
Fixtures may use in-memory SQLite, temporary SQLite, or pure functions.

### AC-D1: Billing model encoded

**Traceability verification:** Parse section  2 and locate D1; then locate at least one later normative reference.
**Behavior verification:** Run SPEC-005 migrations in an empty SQLite fixture and inspect tables.
**Expected:** D1 exists in section  2, is enforced outside section  2, and no Stripe, checkout, donation, tip-jar, or card-collection table is created by SPEC-005 migrations. D1a MAY create `wholesale_period_statements` / `wholesale_statement_line_items` as an operator export of metered partner usage; that is not public buyer revenue collection.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D2: Settlement cadence encoded

**Traceability verification:** Parse section  2 and locate D2; then locate at least one later normative reference.
**Behavior verification:** Seed a completed request and run the hot path, then run settlement before and at the UTC Monday boundary.
**Expected:** D2 exists in section  2, is enforced outside section  2, completed request credits accrue immediately, and payout-ready rows emit only at the weekly boundary.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D3: Provider reward formula encoded

**Traceability verification:** Parse section  2 and locate D3; then locate at least one later normative reference.
**Behavior verification:** Price one known-model row and one unknown-model row through the section  5.3 formula.
**Expected:** D3 exists in section  2, is enforced outside section  2, known-model rates are used, unknown model uses the default row, and the prompt/completion rates + multiplier + share are snapshotted on the credit row. **Exception (v0.6, §5.5):** the prompt-**cache-hit** rate has no `ledger_request_credits` column; it is snapshotted only in `ledger_config_snapshots.rate_card_json`, reachable from the credit row via `ledger_provider_identity_snapshots.config_snapshot_id`. A discounted-cache row therefore snapshots its cache-hit rate in the config snapshot, not the credit row.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D4: Minimum payout threshold encoded

**Traceability verification:** Parse section  2 and locate D4; then locate at least one later normative reference.
**Behavior verification:** Run settlement with provider totals one credit below and exactly at settlement.min_payout_credits.
**Expected:** D4 exists in section  2, is enforced outside section  2, below-threshold credits roll forward unsettled, and at-threshold credits emit one payout-ready row.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D5: Revenue split encoded

**Traceability verification:** Parse section  2 and locate D5; then locate at least one later normative reference.
**Behavior verification:** Create one row at provider_share_bps=9000, reload share to 9500, then create a second row.
**Expected:** D5 exists in section  2, is enforced outside section  2, each row satisfies provider_credits + operator_credits == gross_credits, and the historical row remains immutable after the share change.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D6: Currency / unit encoded

**Traceability verification:** Parse section  2 and locate D6; then locate at least one later normative reference.
**Behavior verification:** Inspect the SQLite schema and run formula fixtures with half, below-half, and above-half remainders.
**Expected:** D6 exists in section  2, is enforced outside section  2, economic columns are INTEGER, no REAL/FLOAT economic storage exists, and rounding is exact round half to even.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D7: Buyer balance enforcement encoded

**Traceability verification:** Parse section  2 and locate D7; then locate at least one later normative reference.
**Behavior verification:** Seed a SPEC-006 over-quota overshoot row that reached a provider with reported usage.
**Expected:** D7 exists in section  2, is enforced outside section  2, provider credit follows section  6, and provider credit is greater than 0 for legitimate completed work that reached a provider.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D8: Failed-request accounting encoded

**Traceability verification:** Parse section  2 and locate D8; then locate at least one later normative reference.
**Behavior verification:** Run the full SPEC-006 section  17.7 D3 matrix through the section  6 classifier.
**Expected:** D8 exists in section  2, is enforced outside section  2, every buyer-debit state maps to the matching provider-credit action, null-usage errors produce zero-credit audit rows, and provider-not-reached produces no ledger rows.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D9: Crash recovery policy encoded

**Traceability verification:** Parse section  2 and locate D9; then locate at least one later normative reference.
**Behavior verification:** Run the same startup recovery input twice, including request_log rows, ledger rows, config snapshots, identity snapshots, and scan window.
**Expected:** D9 exists in section  2, is enforced outside section  2, output is byte-identical for the same state pair, no live network is called, and missing config or identity snapshots quarantine instead of guessing.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D10: Multi-provider attribution encoded

**Traceability verification:** Parse section  2 and locate D10; then locate at least one later normative reference.
**Behavior verification:** Seed two rows that share the same `(account_id, request_id)` group, ordered by request_log.id ASC, plus matching provider identity snapshots. (Legacy fixtures may use NULL `account_id` on both rows; SQLite `IS` clusters NULLs.)
**Expected:** D10 exists in section  2, is enforced outside section  2, rows receive distinct `attempt_n`/`provider_id` keys (`attempt_n=0, 1, 2, ...` monotonically from `request_log.attempt_n` when populated, or from the byte-identical id-ASC fallback when NULL), row 2 is accepted only with explicit `retried` semantics (else quarantined), and row 3+ is credited normally under SPEC-005 v0.3.3 / SPEC-002 v1.5.2.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D11: Operator dashboard scope encoded

**Traceability verification:** Parse section  2 and locate D11; then locate at least one later normative reference.
**Behavior verification:** Invoke all four handlers with fixture stores and with missing or wrong credentials.
**Expected:** D11 exists in section  2, is enforced outside section  2, each handler returns the documented JSON shape, admin failures use the error envelope, provider subject mismatch returns 403, unknown provider returns 404, and no HTML/charts are emitted.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-D12: Fraud floor for degraded providers encoded

**Traceability verification:** Parse section  2 and locate D12; then locate at least one later normative reference.
**Behavior verification:** Seed an FR-P11a breaker-qualifying fault, a buyer cancel, and a provider that returns ready after recovery preflight.
**Expected:** D12 exists in section  2, is enforced outside section  2, breaker-qualified work is zero-credit, buyer cancel is not fault-zeroed, degraded/unavailable providers receive no new earning rows, and normal credits resume after recovery preflight.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-H005: H-005 symmetry

**Verification:** Construct all nine SPEC-006 v0.9.8 section  17.7 states and run the section  6 credit function.
**Expected:** Each buyer-debit state has the specified provider-credit state; provider-not-reached writes no row; null-usage errors write zero-credit rows; cross-process states disclaimed in section  10.6 are excluded; delta_gross_credits equals 0 for a clean SPEC-005-owned range; provider/operator splits satisfy provider_credits + operator_credits == gross_credits per row.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-200: 200 success formula

**Verification:** Fixture prompt=1000 completion=2000 7B rates share=9000.
**Expected:** gross=5000 provider=4500 operator=500.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-503: 503 no provider reached

**Verification:** Fixture status=503 provider_assigned_id=NULL.
**Expected:** No ledger_request_credits or ledger_operator_credits row.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-502-0: 502 prompt-only

**Verification:** Fixture status=502 prompt=1000 completion=0.
**Expected:** Gross uses prompt only.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-502-PARTIAL: 502 partial

**Verification:** Fixture status=502 prompt=1000 completion=17.
**Expected:** Gross uses prompt plus 17 completion tokens.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-504-0: 504 prompt-only

**Verification:** Fixture status=504 prompt=1000 completion=0.
**Expected:** Gross uses prompt only.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ROW-504-PARTIAL: 504 partial

**Verification:** Fixture status=504 prompt=1000 completion=19.
**Expected:** Gross uses prompt plus 19 completion tokens.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-DISCONNECT-ACTUAL: Cancel actual usage

**Verification:** Fixture cancel usage prompt=1000 completion=30.
**Expected:** usage_source=provider_reported and gross includes 30 completion.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-DISCONNECT-ESTIMATE: Cancel byte estimate

**Verification:** Fixture bytes_emitted=120 prompt=1000 usage absent.
**Expected:** estimated_completion_tokens=8 by `ceil(bytes_emitted_so_far / tier2.output_bytes_per_token_ceiling)` = ceil(120/16) = 8 (default ceiling; the prior `/4`→30 is superseded, § 6.8) and gross includes 8 completion.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NULL-PROMPT: Null prompt and completion zero credit

**Verification:** Fixture prompt_tokens=NULL, completion_tokens=NULL, and error_code=`error_internal`.
**Expected:** One ledger row is written with gross_credits=0, provider_credits=0, operator_credits=0, and usage_source=`null_error`; section  5.3 formula is not evaluated on NULL operands.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-PROMPT-BOUND: Charged prompt bounded to coordinator estimate plus template headroom (§5.3.2)

**Verification:** Price a row whose attributed prompt (`provider_reported_prompt_tokens`) **exceeds** the coordinator `PromptTokenUpperBound`, and a second row whose attributed prompt is at or below the bound. Cover both a provider-reported prompt and a coordinator-substituted prompt (prompt absent on a `byte_estimated`/502/504 path). Include a short chat whose provider-reported prompt exceeds the bare estimate but fits within the 64-token headroom, a report exactly at the cap, and gross over-reporting above it; the substituted estimate MUST NOT include headroom.
**Expected:** For the over-bound row, `prompt_tokens = charged_prompt_tokens = PromptTokenUpperBound` (the raw/attributed value preserved separately in `provider_reported_prompt_tokens`) and §5.3 prices the bounded value; for the at/below-bound row the value passes through unchanged; a NULL bound (legacy/recovery) passes through unbounded. Store order is `prompt_tokens = charged_prompt_tokens = min(attributed, bound)` with `provider_reported_prompt_tokens` = the raw/substituted attribution. The **`ledger_provider_identity_snapshots.provider_reported_prompt_tokens`** mirror MUST carry the same reported-or-substituted attribution as the credit-row column (§4.8), including for the substituted-prompt case.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NULL: Null usage zero credit

**Verification:** Fixture provider reached, SPEC-001 error_internal, completion_tokens NULL.
**Expected:** One zero-credit row with usage_source=null_error.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-FAULT: FR-P11a fault zero credit

**Verification:** Fixture relay-timeout-mid-inference.
**Expected:** One zero-credit row with fault_flag=breaker_qualifying.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-MULTIHOP: Two-attempt attribution

**Verification:** Fixture two providers and one logical request sharing the same `(account_id, request_id)` group (single account; cross-account fixtures need their own account scope per v0.3.1).
**Expected:** Two rows with distinct attempt_n/provider_id keys from identity snapshots; sums match attempt totals.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ATTEMPT-FALLBACK: retried fallback limit

**Verification:** Fixture three rows sharing the same `(account_id, request_id)` group under SQLite `IS` clustering (legacy NULL-`account_id` fixtures cluster identically among themselves). One fixture variant pre-populates `request_log.attempt_n` (post-v1.5.2 schema); a second variant leaves `attempt_n` NULL to exercise the id-ASC fallback derivation.
**Expected:** Both fixtures produce identical ordinals: row 1 → `attempt_n=0`; row 2 → `attempt_n=1` accepted only with explicit `retried` semantics (else quarantined as legitimate-retry-without-marker); row 3 → `attempt_n=2` credited normally (per SPEC-005 v0.3.3 / SPEC-002 v1.5.2). The persisted-attempt_n path and the id-ASC fallback path are byte-identical.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-CRASH: ACID crash boundary

**Verification:** Abort a transaction before COMMIT and commit a second transaction.
**Expected:** Abort leaves no partial rows; commit leaves request_log plus ledger rows.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-WAL: WAL mode and checkpoint ownership required

**Verification:** Coordinator startup runs `PRAGMA journal_mode` against the
primary money database and route-snapshot journal fixtures, with sustained
writers active.
**Expected:** Both files use WAL mode, automatic checkpointing is disabled on
writer handles, and each file has one separate bounded checkpoint worker.
PASSIVE checkpoints keep live frames bounded during writes; TRUNCATE is
idle-only and lock wait is capped.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-STARTUP-SCAN: Startup scan recovery

**Verification:** Seed a prior-24h creditable request_log row without ledger row.
**Expected:** Exactly one startup_scan recovery row using the historical config snapshot and provider identity snapshot.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NIGHTLY: Nightly reconcile recovery

**Verification:** Seed a prior-7d row outside startup window without ledger row.
**Expected:** Exactly one nightly_reconcile recovery row using the historical config snapshot and provider identity snapshot.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-QUARANTINE: Orphan quarantine

**Verification:** Seed ledger row with absent request_log.
**Expected:** quarantined=1 with reason.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-THRESHOLD-BELOW: Below threshold roll forward

**Verification:** Seed 499999 unsettled provider credits.
**Expected:** No payout-ready row; source rows remain unsettled.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-THRESHOLD-AT: At threshold payout ready

**Verification:** Seed 500000 unsettled provider credits.
**Expected:** One payout-ready row; source rows settled=1.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-SETTLEMENT-IDEMPOTENT: Settlement rerun safe

**Verification:** Run same settlement window twice.
**Expected:** Exactly one payout-ready row.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-PAYOUT-CLAIM-CONTRACT: payout-ready consumer contract

**Verification:** Seed a `ready` payout row, run the section  4.5.1 claim pattern once, then run it a second time and attempt a mutation from a terminal state.
**Expected:** First claim changes `ready` to `consumed` and appends a `ledger_reconciliation_runs` row with `run_type='spec_007_claim'`; second claim affects 0 rows; `voided` is terminal and cannot transition; the future payout-rail spec MUST NOT pay on a 0-row claim.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-SPLIT: Split immutable

**Verification:** Create one row at 9000 bps; change config to 9500; create second row.
**Expected:** Old row stays 9000; new row uses 9500.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-RATE-CARD-DEFAULT: Unknown model fallback

**Verification:** Create row for unknown model.
**Expected:** Default rates are snapshotted.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-RATE-CARD-HOT-RELOAD: New rates only

**Verification:** Create row, reload config, create second row.
**Expected:** Only second row uses new rates.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-INTEGER-ARITHMETIC: No float storage

**Verification:** Inspect SQLite schema.
**Expected:** No credit/split/payout amount column uses REAL or FLOAT.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-Q040: Quarantine resolution table shape (v0.5 §4.10)

**Verification:** Inspect SQLite schema after MIG-005-011.
**Expected:** Table `ledger_quarantine_resolutions` exists with columns `id`, `request_credit_id`, `resolution_kind`, `operator_id`, `resolution_reason`, `created_at_utc`, `force_credit_matures_at_utc`, `correction_deadline_at_utc`; no `UNIQUE(request_credit_id)`; CHECK constraints per §4.10 including `CHECK(resolution_kind IN ('force_void','force_credit'))`; `idx_lqr_kind_created` and `idx_lqr_request_latest` present.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q042: Force-void happy path (v0.4 §11.6.1)

**Verification:** Seed a `ledger_request_credits` row with `quarantined=1`, `gross_credits=10000`, `provider_credits=9000`. With `billing.quarantine_resolution_force_void_enabled = true`, POST `/admin/ledger/quarantine/{id}/force-void` with valid operator_key + body `{"operator_id":"alice","reason":"Duplicate row confirmed"}`.
**Expected:** HTTP 200 with response mirroring the inserted resolution row. One row in `ledger_quarantine_resolutions` with `resolution_kind='force_void'`. One row in `audit_log` with `event_type='ledger_quarantine_force_void'` and the §11.6.4 payload shape (including `operator_attribution: "operator_key_self_asserted"`). Base row's `quarantined` column unchanged (=1). Provider earnings (§11.4) and §11.1 `total_provider_credits` are UNCHANGED (force-void doesn't add the row to the payable set; it just removes it from `quarantined_count`).
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q043: Idempotent conflict and corrective resolution (v0.5 §11.6.2)

**Verification:** With route flags enabled, issue two sequential same-kind POSTs against the same `request_credit_id`; also drive two concurrent same-kind POSTs from separate clients against the same id. Separately, issue `force-credit` followed by `force-void` before maturity, then attempt a third resolution. Separately, attempt `force-credit` followed by `force-void` after maturity.
**Expected:** Same-kind repeats produce exactly one current resolution and return HTTP 409 with `code: "already_resolved"` and the existing/latest resolution body. The hold-window opposite-kind correction appends exactly one second row; latest row wins for current projection. A third resolution returns 409 `already_resolved`. A correction after maturity returns 409 `resolution_locked`. No losing/conflict path writes an extra `audit_log` row.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q044: Validation rejection (v0.4 §11.6.3, §11.6.1.1)

**Verification:** With the route flag enabled, POST each malformed body in turn: (a) missing `operator_id`, (b) `reason` containing ASCII ESC (0x1b), (c) `reason` containing C1 CSI (U+009B), (d) invalid UTF-8 sequence, (e) `reason` whitespace-only after trim, (f) `reason` 501 chars after trim, (g) Content-Type `text/plain`, (h) body 4 KiB + 1, (i) row not found (`/quarantine/999999/force-void`), (j) row exists with `quarantined=0`, (k) `reason` containing U+202E (RLO bidi), (l) `reason` containing U+200B (ZWSP), (m) `reason` containing U+034F (CGJ — default-ignorable), (n) `operator_id` containing space (outside allowed charset).
**Expected:** (a) HTTP 422 `missing_field`. (b,c) HTTP 422 `unsanitized_reason`. (d) HTTP 422 `invalid_utf8`. (e) HTTP 422 `empty_reason`. (f) HTTP 422 `reason_too_long`. (g) HTTP 415. (h) HTTP 413 `request_too_large`. (i) HTTP 404 `not_found`. (j) HTTP 422 `not_quarantined`. (k,l,m) HTTP 422 `unsanitized_reason`. (n) HTTP 422 `bad_operator_id`. No `ledger_quarantine_resolutions` row inserted in any case. No `audit_log` row in any case.
**Network:** Not required.
**State reset:** Fresh fixture database per scenario.

### AC-Q045: Reader-side narrowing (v0.4 §11.6.5)

**Verification:** Seed THREE rows in `ledger_request_credits`: (a) `quarantined=0`, (b) `quarantined=1` with no resolution, (c) `quarantined=1` with a `force_void` resolution row. Hit `/admin/ledger/summary` and `/providers/{id}/earnings`.
**Expected:** `total_provider_credits` covers (a) ONLY — UNCHANGED from v0.3.3 semantics. `quarantined_count` = 1 (row (b) only — `OPEN_PREDICATE`). Provider earnings `total_credits` covers (a) ONLY. Row (c) contributes to NEITHER total: not payable (force-void), not open (resolved).
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q047: Same-transaction audit atomicity (v0.4 §11.6.4)

**Verification:** Patch the resolution-INSERT handler to fault between the `ledger_quarantine_resolutions` INSERT and the `audit_log` INSERT (inject a transaction error after the first INSERT). Issue a force-void POST.
**Expected:** HTTP 500 `internal_error`. SELECT on `ledger_quarantine_resolutions` shows zero rows for that `request_credit_id`. SELECT on `audit_log` shows zero rows for that `request_credit_id` payload. A retry (without the fault injection) succeeds with HTTP 200 — no UNIQUE conflict because the first attempt rolled back fully.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q048: Method enforcement (v0.4 §11.6.1)

**Verification:** With route flag enabled, issue GET, PUT, DELETE, PATCH against `/admin/ledger/quarantine/12345/force-void` with valid operator key.
**Expected:** Every non-POST returns HTTP 405 `method_not_allowed`. No resolution INSERT in any case. No audit row in any case.
**Network:** Not required.
**State reset:** Fresh fixture database (row 12345 quarantined).

### AC-Q049: Concurrent same-kind conflict mapping (v0.5 §11.6.2, §11.6.6)

**Verification:** With route flag enabled, seed a `quarantined=1` row. Fire 64 parallel POST `/force-void` requests against it from independent client goroutines, each with a distinct `reason` value.
**Expected:** Exactly one 200 response. Exactly 63 × 409 `already_resolved` responses, each with `existing_resolution` populated with the winner's identity. SELECT on `ledger_quarantine_resolutions` returns exactly one row. SELECT on `audit_log` returns exactly one row of `event_type='ledger_quarantine_force_void'`. The implementation MUST serialize the lifecycle decision and INSERT in one `BEGIN IMMEDIATE` transaction. All 64 authenticated responses count against the `/admin/*` rate-limit bucket.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q050: SPEC-007 explorer current and history projection (v0.5 §11.6.5)

**Verification:** Seed three rows: (a) `quarantined=0`, (b) `quarantined=1` with no resolution, (c) `quarantined=1` with two resolution rows: first `force_credit`, then corrective `force_void`. Hit the SPEC-007 explorer detail view for each.
**Expected:** (a) view returns base columns; current resolution fields are absent or JSON null and history is empty. (b) same as (a). (c) current projection returns the latest row (`force_void`) using the `resolution_*` aliases; history projection returns both rows in chronological order with the original `force_credit` before the corrective `force_void`.
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q051: Reconcile `rows_force_resolved_in_range` (v0.4 §11.6.5)

**Verification:** Seed eight `quarantined=1` rows over a 7-day window. Force-void five within the window; leave three open. Hit `/admin/ledger/reconcile?from=…&to=…` over that window.
**Expected:** Response includes `rows_force_resolved_in_range: 5`. `provider_gross_credits` is UNCHANGED from the pre-force-void value (force-void doesn't shift the payable sum). `delta_gross_credits == 0`. `rows_quarantined: 3` (open ones only — voided rows excluded per `OPEN_PREDICATE`).
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-Q053: Route-layer config flag gates (v0.5 §11.5 / §13.2)

**Verification:** With both route flags false by default, POST `/force-void` and `/force-credit` against valid quarantined rows. Config-reload either flag to true and POST that endpoint again. Config-reload back to false and POST a third time against a DIFFERENT quarantined row.
**Expected:** Disabled endpoints return HTTP 404 `not_found` with the §11.6.1.1 envelope; no resolution INSERT; no audit row. Enabled endpoints return HTTP 200 with a fresh resolution row + audit row. Re-disabled endpoints return HTTP 404 again. The 404 body for the disabled-flag case is byte-identical to the row-not-found 404 body — no leak of which case fired. After each flag flip, a separate `audit_log` row exists with `event_type='billing_config_flag_changed'` carrying the flag name, old/new values, and reload-source per §11.6.4.
**Network:** Not required.
**State reset:** Fresh fixture database; config-reload primitive exercised between scenarios.

### AC-Q055: Force-credit hold and payable inclusion (v0.5 §11.6.1)

**Verification:** Seed a quarantined `ledger_request_credits` row, enable `billing.quarantine_resolution_force_credit_enabled`, POST `/admin/ledger/quarantine/{id}/force-credit`, and inspect `spec022_payable_request_credits` before and after `force_credit_matures_at_utc`.
**Expected:** The POST returns HTTP 200, writes `resolution_kind='force_credit'`, sets `force_credit_matures_at_utc = created_at_utc + billing.force_credit_settlement_hold_seconds`, sets `correction_deadline_at_utc` at INSERT time, and emits `ledger_quarantine_force_credit`. Before maturity the row is absent from `spec022_payable_request_credits`. After maturity, if force-credit remains the latest resolution, the row appears in `spec022_payable_request_credits` while the base `ledger_request_credits.quarantined` marker remains 1. **Force-credit MUST NOT recompute credits:** the re-admitted row's `gross_credits`/`provider_credits` equal the stored values unchanged (zero for a hot-path/receipt cache-quarantine row; the pre-existing non-zero value for a recovery-flagged row — §2.7).
**Network:** Not required.
**State reset:** Fresh fixture database.

### AC-CACHE-QUARANTINE-CREDIT-EFFECT: Path-dependent cache-quarantine credits (v0.6 §2.7)

**Verification:** Drive the four cache-quarantine write shapes: (a) hot-path `ambiguous_cache` first-write; (b) §7.5b receipt-time quarantine on a previously `quarantined=0` row; (c) recovery `quarantineExistingLedgerForRequestAttemptTx` on a pre-existing non-zero-credit row; (d) recovery `insertQuarantineTx` when **no** ledger row exists. Inspect `ledger_request_credits` and `ledger_operator_credits`.
**Expected:** (a) request-credit row stored with `gross_credits=provider_credits=0` and **no** `ledger_operator_credits` row exists; (b) both request- and operator-credit rows zeroed; (c) `quarantined=1`/`quarantine_reason` set with `gross_credits`/`provider_credits` **unchanged** (non-zero retained — the SPEC-024 §3 zero-payable invariant deviation, §2.7); (d) a NEW `quarantined=1` request-credit row with all rates and credits `0` and **no** operator-credit row. No path recomputes to a new non-zero value; §7.5b re-pricing skips any `quarantined=1` row.
**Network:** Not required.
**State reset:** Fresh fixture database.


### AC-ROUND-HALF-EVEN: Rounding exactness

**Verification:** Run half, below-half, above-half fixtures.
**Expected:** Half rounds to even.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ENDPOINTS-SHAPE: Endpoint JSON shape

**Verification:** Invoke handlers with fixture stores.
**Expected:** All four endpoints return documented JSON fields.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-ENDPOINTS-AUTH: Endpoint auth

**Verification:** Invoke without credentials.
**Expected:** Admin 403; provider 401; no data leak.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-PROVIDER-SCOPE: Provider isolation

**Verification:** Token for provider A requests provider B path.
**Expected:** 403; no B earnings leak.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NO-WIRE-CHANGE: No SPEC-001 wire change

**Verification:** Grep SPEC-005 for Phase 3 new-field requirements.
**Expected:** No such requirement.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NO-GATEWAY-CHANGE: No gateway billing state

**Verification:** Grep SPEC-005 for gateway ledger write/read requirements.
**Expected:** No such requirement.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-NO-ONCHAIN: No AntFeed/on-chain

**Verification:** Grep implementation prompts, migration files, and implementation code for the machine-checkable prohibited patterns in Appendix G.
**Expected:** No such requirement.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-REQUEST-LOG-READONLY: request_log read only

**Verification:** Grep migrations for ALTER TABLE request_log.
**Expected:** No ALTER appears.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-CONFIG-DEFAULTS: Config defaults

**Verification:** Load empty SPEC-005 config fixture.
**Expected:** Defaults match section  13.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-METRICS: Metrics through endpoints

**Verification:** Compare section  14 metrics to endpoint fixture output.
**Expected:** Every metric is available through section  11 endpoints.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

### AC-DOCS-HONESTY: Provider docs honest

**Verification:** Render provider docs snippet.
**Expected:** Snippet says v1 accrues credits and payout requires SPEC-007/operator decision.
**Network:** Not required.
**State reset:** Fresh fixture database or pure-function input.

## 19. Audit categories

- **Category A: Locked-decision fidelity.** D1-D12 encoded and referenced.
- **Category B: Storage completeness.** Every table, column, type, constraint, index, and migration is listed.
- **Category C: request_log boundary.** JOIN-only, never ALTER.
- **Category D: Credit arithmetic.** integer-only, exact rounding, split sums.
- **Category E: SPEC-006 symmetry.** each section  17.7 row maps to one credit rule.
- **Category F: FR-P11a fraud floor.** fault rows present and zero-credit.
- **Category G: Crash recovery.** same transaction plus deterministic scans.
- **Category H: Settlement idempotency.** reruns safe, no duplicate payout-ready rows.
- **Category I: Endpoint auth.** operator/provider auth scopes correct.
- **Category J: Rate-card reload.** new rows only, old rows immutable.
- **Category K: Out-of-scope discipline.** no AntFeed, on-chain, gateway, Stripe, KYC, or dashboard creep.
- **Category L: Provider-facing honesty.** no cash-payout promise in v1.
- **Category M: Backward compatibility.** pre-v1.2.4 fallback and retried fallback deterministic.
- **Category N: Acceptance criteria quality.** every AC has no-live-network verification.

## 20. Open questions to operator

### OQ-1: SPEC-002 attempt_n patch

**RESOLVED in SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168, 2026-06-29).** `request_log.attempt_n` is now the canonical monotonic ordinal, populated at INSERT time within `(account_id, request_id)` groups under SQLite `IS`. SPEC-005 reads it directly when non-NULL; falls back to the byte-identical id-ASC derivation when NULL (rollout window). Row 3+ is credited normally; the only steady-state quarantine class is `attempt_n=1` with `retried=0`, deferred to §OQ-5 admin surface (issue #169).

### OQ-2: Rounding rule acceptance

_RESOLVED 2026-06-26 (`docs/OPEN_QUESTIONS.md` triage): closed as implicitly confirmed — round-half-to-even shipped 2026-05 and has run in production ~7 months with no operator pushback. The pre-production-gate confirmation condition is moot once the gate has been crossed._

This draft chooses round half to even. Operator should confirm before v0.2.

### OQ-3: Recovery windows

_RESOLVED 2026-06-26 (`docs/OPEN_QUESTIONS.md` triage): closed as implicitly confirmed — 24h startup + 7d nightly shipped 2026-05 and have not surfaced as wrong in ~7 months of production. Same reasoning as OQ-2._

Defaults are 24h startup and 7d nightly. Operator should confirm the operational fit.

### OQ-4: Provider docs wording

_RESOLVED 2026-06-26 (`docs/OPEN_QUESTIONS.md` triage): closed. `docs/provider-economics.md:137-140` explicitly names this OQ ("v1 payout boundary (SPEC-005 AC-DOCS-HONESTY / OQ-4). v1 accrues credits and emits payout-ready rows; the actual payout rail (USDC settlement) requires SPEC-007 and an operator decision.") `phase3-binary/README.md` links readers to that doc for the full reference. The wording will need a fresh refresh once SPEC-016 USDC pipeline lands and changes the answer to "automatically paid" — but that's a v0.4 docs update, not this OQ._

Provider-facing copy should say v1 accrues credits and payout requires SPEC-007/operator decision.

### OQ-5: Manual quarantine resolution

**PARTIALLY RESOLVED in SPEC-005 v0.4 (issue #169, 2026-06-29).**
v0.4 adds the `ledger_quarantine_resolutions` table (§4.10) and
the single `POST /admin/ledger/quarantine/{id}/force-void`
endpoint (§11.6.1) plus the audit-log emit contract (§11.6.4) and
the reader-side aggregation narrowing (§11.6.5
`quarantined_count` excludes voided rows). Force-void is terminal
and has no money-out risk, so it ships safely under v0.4.

**Force-credit (the credit-arm of §OQ-5) is DEFERRED to v0.5**
along with the pre-payout hold primitive and a corrective-
resolution rule (lifting the UNIQUE constraint for in-hold-window
amendments). Three rounds of R1/R2/R3 codex audit on v0.4
converged on the finding that force-credit without a hold
primitive is unsafe in the presence of SPEC-016 USDC payout
(real-money chain transfers). v0.5 is the right surface for the
full close. Tracking issue (separate from #169) to be filed with
the v0.4 PR; #169 itself stays open until v0.5 lands.

Pointer: `docs/OPEN_QUESTIONS.md` row `SPEC-005/OQ-5` flips to
PARTIAL — credit-arm pending v0.5.

## Appendix A. Self-verification checklist

- [x] dependency pins current
- [x] D1-D12 present
- [x] storage columns complete
- [x] request_log read-only
- [x] attempt_n patch surfaced
- [x] integer arithmetic defined
- [x] rounding rule defined
- [x] D8 matrix complete
- [x] weekly settlement specified
- [x] multi-attempt key specified
- [x] FR-P11a fault names present
- [x] BEGIN IMMEDIATE named
- [x] deterministic recovery signature named
- [x] four endpoints specified
- [x] config keys specified
- [x] ACs deterministic
- [x] out-of-scope guards explicit
- [x] no SPEC-001 change
- [x] SPEC-006 v0.9.8 dependency pinned (bumped v0.9.1->v0.9.8 in v0.6; originally pinned v0.3.1 / issue #211; was v0.8.2 in v0.3)
- [x] no gateway billing state
- [x] Go coordinator assumed
- [x] single SQLite deployment assumed
- [ ] WAL mode required (section  10.1, section  13)
- [ ] recovery has explicit grace-window cutoff (section  10.4)
- [ ] Payout-rail consumer interface defined (section  4.5.1)
- [ ] cross-process crash boundaries disclaimed (section  10.6)

## Appendix B. Decision traceability matrix

| Decision | section  2 anchor | Normative anchors | AC anchor |
|---|---|---|---|
| D1 | section  2.1 | section  1.3, section  12, section  16 | AC-D1 |
| D2 | section  2.2 | section  7, section  13 | AC-D2 |
| D3 | section  2.3 | section  5, section  13 | AC-D3 |
| D4 | section  2.4 | section  7.2, section  13 | AC-D4 |
| D5 | section  2.5 | section  4.3, section  4.4, section  5.3, section  7.3, section  13 | AC-D5 |
| D6 | section  2.6 | section  1.3, section  5, section  13, section  16 | AC-D6 |
| D7 | section  2.7 | section  12 | AC-D7 |
| D8 | section  2.8 | section  6 | AC-D8 |
| D9 | section  2.9 | section  4.7, section  10, section  13 | AC-D9 |
| D10 | section  2.10 | section  4.8, section  8 | AC-D10 |
| D11 | section  2.11 | section  11 | AC-D11 |
| D12 | section  2.12 | section  9 | AC-D12 |

## Appendix C. Column contract detail

> **v0.6 note on "insert only".** The per-column `Update rule` is a documentation contract, not a
> schema constraint (SQLite cannot enforce immutability). The token/credit/usage/fault columns marked
> `insert only` on `ledger_request_credits` and `ledger_operator_credits` are subject to the single
> verified-receipt re-price of §7.5b (`enforce`-mode verified rows), and `settled` / `settlement_id` /
> `quarantined` / `quarantine_reason` to their stated settlement/recovery transitions. No other
> post-insert mutation is permitted.

### Appendix C - `ledger_request_credits` columns

#### `ledger_request_credits.id`

- Type: INTEGER.
- Constraint: PRIMARY KEY AUTOINCREMENT.
- Meaning: local row id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.request_id`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: joins request_log.request_id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.attempt_n`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(attempt_n >= 0).
- Meaning: zero-based attempt ordinal.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.provider_id`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: stable SPEC-002 FR-R3 provider id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.provider_assigned_id`

- Type: TEXT.
- Constraint: NULL.
- Meaning: session-scoped assigned id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.ts_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: request timestamp.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.model`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: model id used for rate card.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.status`

- Type: INTEGER.
- Constraint: NOT NULL.
- Meaning: buyer-visible HTTP status.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.stream`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(stream IN (0,1)).
- Meaning: streaming flag.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.prompt_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(prompt_tokens IS NULL OR prompt_tokens >= 0).
- Meaning: prompt tokens (the value priced by §5.3).
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.charged_prompt_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(charged_prompt_tokens IS NULL OR charged_prompt_tokens >= 0).
- Meaning: prompt tokens actually billed — the §5.3.2 bounded value `min(attributed, PromptTokenUpperBound)`, equal to `prompt_tokens` (diagnostic).
- Update rule: insert only (plus the §7.5b re-price / one-time additive-migration backfill; see §4.3 note).
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.provider_reported_prompt_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(provider_reported_prompt_tokens IS NULL OR provider_reported_prompt_tokens >= 0).
- Meaning: prompt count attributed to the provider before the §5.3.2 bound — the provider's reported value, or the coordinator's `estimateTokens(req.raw)` substitution when the provider omitted it (diagnostic).
- Update rule: insert only (plus one-time additive-migration backfill; see §4.3 note).
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.cached_prompt_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(cached_prompt_tokens IS NULL OR (cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens)).
- Meaning: prefix-cache-reused prompt tokens (SPEC-024); priced at the cache-hit rate (§5.3) only on an eligible first-attempt sticky-hit or authenticated auto-prefix cache row (§5.3.1).
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.completion_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(completion_tokens IS NULL OR completion_tokens >= 0).
- Meaning: reported completion tokens.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.estimated_completion_tokens`

- Type: INTEGER.
- Constraint: NULL CHECK(estimated_completion_tokens IS NULL OR estimated_completion_tokens >= 0).
- Meaning: byte-estimated completion tokens.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.usage_source`

- Type: TEXT.
- Constraint: NOT NULL CHECK(usage_source IN ('provider_reported','byte_estimated','null_error')).
- Meaning: usage source.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.prompt_rate_per_mtok`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(prompt_rate_per_mtok >= 0).
- Meaning: rate snapshot.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.completion_rate_per_mtok`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(completion_rate_per_mtok >= 0).
- Meaning: rate snapshot.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.global_multiplier_ppm`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(global_multiplier_ppm >= 0).
- Meaning: multiplier snapshot.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.gross_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(gross_credits >= 0).
- Meaning: pre-split credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.provider_share_bps`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(provider_share_bps BETWEEN 0 AND 10000).
- Meaning: share snapshot.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.provider_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(provider_credits >= 0).
- Meaning: provider net credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.fault_flag`

- Type: TEXT.
- Constraint: NOT NULL DEFAULT 'none' CHECK(fault_flag IN ('none','breaker_qualifying','null_usage_error')).
- Meaning: fault diagnostic.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.attestation_class`

- Type: TEXT.
- Constraint: NULL.
- Meaning: SPEC-008 future-proofing.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.settled`

- Type: INTEGER.
- Constraint: NOT NULL DEFAULT 0 CHECK(settled IN (0,1)).
- Meaning: settlement marker.
- Update rule: 0 to 1 only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.settlement_id`

- Type: INTEGER.
- Constraint: NULL.
- Meaning: ledger_payout_ready id.
- Update rule: set once.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.quarantined`

- Type: INTEGER.
- Constraint: NOT NULL DEFAULT 0 CHECK(quarantined IN (0,1)).
- Meaning: operator-review marker.
- Update rule: 0 to 1 only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.quarantine_reason`

- Type: TEXT.
- Constraint: NULL.
- Meaning: quarantine explanation (includes `invalid_cached_prompt_tokens` and `ambiguous_cache`, §5.3.1).
- Update rule: set by recovery.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.settlement_account_scope_hash`

- Type: TEXT.
- Constraint: NULL CHECK(settlement_account_scope_hash IS NULL OR (length(settlement_account_scope_hash) = 64 AND settlement_account_scope_hash NOT GLOB '*[^0-9a-f]*')).
- Meaning: 64-lowercase-hex account-scope hash for settlement partitioning (SPEC-022 policy).
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.settlement_policy_mode`

- Type: TEXT.
- Constraint: NOT NULL DEFAULT 'legacy' CHECK(settlement_policy_mode IN ('legacy','observe','enforce')).
- Meaning: settlement-policy rollout mode recorded at insert (§7.5a); `enforce` rows are payout-gated on matched route/receipt/policy-version/verified-outcome/non-overlap.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.settlement_policy_version`

- Type: TEXT.
- Constraint: NULL.
- Meaning: settlement-policy version tag at insert (§7.5a).
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.recovery_source`

- Type: TEXT.
- Constraint: NOT NULL DEFAULT 'hot_path' CHECK(recovery_source IN ('hot_path','startup_scan','nightly_reconcile')).
- Meaning: row origin.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.created_at_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: creation time.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_request_credits.updated_at_utc`

- Type: TEXT.
- Constraint: NULL.
- Meaning: settlement/quarantine update time.
- Update rule: bounded update.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

### Appendix C - `ledger_operator_credits` columns

#### `ledger_operator_credits.id`

- Type: INTEGER.
- Constraint: PRIMARY KEY AUTOINCREMENT.
- Meaning: local row id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.request_credit_id`

- Type: INTEGER.
- Constraint: NOT NULL REFERENCES ledger_request_credits(id).
- Meaning: request credit row.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.request_id`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: copy for joins.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.attempt_n`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(attempt_n >= 0).
- Meaning: attempt ordinal.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.provider_id`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: stable provider id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.ts_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: request timestamp.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.gross_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(gross_credits >= 0).
- Meaning: gross request credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.operator_share_bps`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(operator_share_bps BETWEEN 0 AND 10000).
- Meaning: operator share.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.operator_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(operator_credits >= 0).
- Meaning: operator net credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.fault_flag`

- Type: TEXT.
- Constraint: NOT NULL DEFAULT 'none' CHECK(fault_flag IN ('none','breaker_qualifying','null_usage_error')).
- Meaning: fault diagnostic.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_operator_credits.created_at_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: creation time.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

### Appendix C - `ledger_payout_ready` columns

#### `ledger_payout_ready.id`

- Type: INTEGER.
- Constraint: PRIMARY KEY AUTOINCREMENT.
- Meaning: local row id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.provider_id`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: stable provider id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.window_start_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: inclusive window start.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.window_end_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: exclusive window end.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.cadence_days`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(cadence_days > 0).
- Meaning: cadence snapshot.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.source_credit_count`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(source_credit_count > 0).
- Meaning: source row count.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.gross_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(gross_credits >= 0).
- Meaning: gross included credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.provider_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(provider_credits >= 0).
- Meaning: provider included credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.operator_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(operator_credits >= 0).
- Meaning: operator included credits.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.min_payout_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(min_payout_credits >= 0).
- Meaning: threshold snapshot; 0 for a row that settled below it (§7.10).
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.payout_currency`

- Type: TEXT.
- Constraint: NULL.
- Meaning: future payout-rail spec reserved; SPEC-005 writes NULL.
- Update rule: future payout-rail spec only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.payout_external_id`

- Type: TEXT.
- Constraint: NULL.
- Meaning: future payout-rail spec reserved; SPEC-005 writes NULL.
- Update rule: future payout-rail spec only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.status`

- Type: TEXT.
- Constraint: NOT NULL DEFAULT 'ready' CHECK(status IN ('ready','consumed','voided')).
- Meaning: payout row status.
- Update rule: future payout-rail spec writes after ready.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.idempotency_key`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: rerun-safe key.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_payout_ready.created_at_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: creation time.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

### Appendix C - `ledger_reconciliation_runs` columns

#### `ledger_reconciliation_runs.id`

- Type: INTEGER.
- Constraint: PRIMARY KEY AUTOINCREMENT.
- Meaning: local row id.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.run_type`

- Type: TEXT.
- Constraint: NOT NULL CHECK(run_type IN ('startup_scan','nightly_reconcile','admin_reconcile','spec_007_claim')).
- Meaning: caller type.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.from_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: inclusive scan start.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.to_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: exclusive scan end.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.request_log_rows_scanned`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(request_log_rows_scanned >= 0).
- Meaning: source row count.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.missing_credit_rows_created`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(missing_credit_rows_created >= 0).
- Meaning: recovery count.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.orphan_credit_rows_quarantined`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(orphan_credit_rows_quarantined >= 0).
- Meaning: quarantine count.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.buyer_equivalent_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(buyer_equivalent_credits >= 0).
- Meaning: SPEC-005-internal buyer-equivalent total computed from request_log through section  6 and section  5.3.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.buyer_debit_credits` (deprecated)

- Type: INTEGER.
- Constraint: NULL for new rows after MIG-005-009; legacy v0.2 rows may contain NOT NULL values.
- Meaning: deprecated name for `buyer_equivalent_credits`.
- Update rule: write NULL for new rows when the legacy column exists.
- Verification: schema introspection MAY find this legacy column for backward compatibility, but new-row fixtures MUST assert it is NULL.

#### `ledger_reconciliation_runs.provider_gross_credits`

- Type: INTEGER.
- Constraint: NOT NULL CHECK(provider_gross_credits >= 0).
- Meaning: ledger gross total.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.reconciliation_delta_credits`

- Type: INTEGER.
- Constraint: NOT NULL.
- Meaning: provider minus buyer gross.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.started_at_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: run start.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.finished_at_utc`

- Type: TEXT.
- Constraint: NULL.
- Meaning: run finish.
- Update rule: set once.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.status`

- Type: TEXT.
- Constraint: NOT NULL CHECK(status IN ('running','complete','failed')).
- Meaning: run status.
- Update rule: running to final.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.error`

- Type: TEXT.
- Constraint: NULL.
- Meaning: failure text.
- Update rule: set on failure.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

#### `ledger_reconciliation_runs.created_at_utc`

- Type: TEXT.
- Constraint: NOT NULL.
- Meaning: creation time.
- Update rule: insert only.
- Verification: schema introspection MUST find this exact column contract or a stricter equivalent.

## Appendix D. D8 deterministic fixture catalog

### Fixture: 200 success

- SPEC-006 status: 200.
- Completion-token state: as reported.
- Buyer debit basis: prompt + completion.
- Provider credit action: Write ledger row; provider_reported; compute prompt plus completion.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: 503 no provider reached

- SPEC-006 status: 503.
- Completion-token state: 0.
- Buyer debit basis: none.
- Provider credit action: Write no provider, operator, or provider identity ledger row.
- Verification function: assert no ledger rows are written and count the state only via request_log JOIN where provider_assigned_id IS NULL.
- Expected network use: none.

### Fixture: 502 zero completion

- SPEC-006 status: 502.
- Completion-token state: 0.
- Buyer debit basis: prompt only.
- Provider credit action: Write prompt-only ledger row unless FR-P11a override applies.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: 502 partial stream

- SPEC-006 status: 502.
- Completion-token state: >0 partial.
- Buyer debit basis: prompt + actual completion.
- Provider credit action: Write prompt plus actual completion ledger row unless FR-P11a override applies.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: 504 zero completion

- SPEC-006 status: 504.
- Completion-token state: 0.
- Buyer debit basis: prompt only.
- Provider credit action: Write prompt-only ledger row unless FR-P11a override applies.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: 504 partial stream

- SPEC-006 status: 504.
- Completion-token state: >0 partial.
- Buyer debit basis: prompt + actual completion.
- Provider credit action: Write prompt plus actual completion ledger row unless FR-P11a override applies.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: Client disconnect v1.2.4+

- SPEC-006 status: client_disconnect.
- Completion-token state: provider reported actual.
- Buyer debit basis: prompt + actual completion.
- Provider credit action: Use provider-reported completion, subject to the § 5.3 clamp (min(reported, byte_estimate)).
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: Client disconnect pre-v1.2.4

- SPEC-006 status: client_disconnect.
- Completion-token state: byte estimated.
- Buyer debit basis: prompt + `ceil(bytes_emitted_so_far / tier2.output_bytes_per_token_ceiling)` (default 16; § 6.8).
- Provider credit action: Use the same estimate as buyer debit.
- Verification function: pass fixture through the section  5.3 arithmetic after row-specific token selection.
- Expected network use: none.

### Fixture: SPEC-001 null-usage error

- SPEC-006 status: SPEC-001 null-usage error.
- Completion-token state: 0 (NULL).
- Buyer debit basis: none.
- Provider credit action: Write a zero-credit audit row with `usage_source='null_error'` and `fault_flag='null_usage_error'` unless FR-P11a is more specific.
- Verification function: assert prompt_tokens=NULL and completion_tokens=NULL never enter the section  5.3 arithmetic.
- Expected network use: none.

## Appendix E. Acceptance criterion fixture details

### AC-D1 fixture detail

- Claim: Billing model encoded.
- Setup: Parse section  2 and later D1 references; run migrations in an empty SQLite fixture.
- Oracle: D1 exists in section  2, is enforced outside section  2, and no Stripe, checkout, donation, tip-jar, or card-collection table exists. D1a wholesale statement tables are operator export, not Stripe/checkout.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D2 fixture detail

- Claim: Settlement cadence encoded.
- Setup: Parse section  2 and later D2 references; seed completed usage and run settlement before and at UTC Monday 00:00.
- Oracle: D2 exists in section  2, is enforced outside section  2, credits accrue immediately, and payout-ready rows emit only at the weekly boundary.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D3 fixture detail

- Claim: Provider reward formula encoded.
- Setup: Parse section  2 and later D3 references; price known-model and unknown-model rows.
- Oracle: D3 exists in section  2, is enforced outside section  2, known-model rates are used, default fallback applies for unknown model, and rates are snapshotted.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D4 fixture detail

- Claim: Minimum payout threshold encoded.
- Setup: Parse section  2 and later D4 references; run settlement one credit below and exactly at the configured threshold.
- Oracle: D4 exists in section  2, is enforced outside section  2, below-threshold credits roll forward, and at-threshold credits emit one payout-ready row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D5 fixture detail

- Claim: Revenue split encoded.
- Setup: Parse section  2 and later D5 references; create rows before and after a provider_share_bps reload.
- Oracle: D5 exists in section  2, is enforced outside section  2, split sums to gross per row, and the historical row is immutable after the share change.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D6 fixture detail

- Claim: Currency / unit encoded.
- Setup: Parse section  2 and later D6 references; inspect schema and run half/below-half/above-half rounding fixtures.
- Oracle: D6 exists in section  2, is enforced outside section  2, economic storage is INTEGER only, and round-half-even behavior is exact.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D7 fixture detail

- Claim: Buyer balance enforcement encoded.
- Setup: Parse section  2 and later D7 references; seed an over-quota overshoot row that reached a provider with reported usage.
- Oracle: D7 exists in section  2, is enforced outside section  2, provider credit follows section  6, and legitimate completed work that reached a provider has provider credit greater than 0.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D8 fixture detail

- Claim: Failed-request accounting encoded.
- Setup: Parse section  2 and later D8 references; run all SPEC-006 section  17.7 D3 rows through the section  6 classifier.
- Oracle: D8 exists in section  2, is enforced outside section  2, each buyer-debit state maps to matching provider-credit action, and provider-not-reached writes no ledger rows.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D9 fixture detail

- Claim: Crash recovery policy encoded.
- Setup: Parse section  2 and later D9 references; run the same recovery input twice with request_log rows, ledger rows, config snapshots, identity snapshots, and scan window.
- Oracle: D9 exists in section  2, is enforced outside section  2, outputs are byte-identical, no live network is called, and missing snapshots quarantine instead of guessing.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D10 fixture detail

- Claim: Multi-provider attribution encoded.
- Setup: Parse section  2 and later D10 references; seed rows sharing the same `(account_id, request_id)` group, ordered by request_log.id ASC, plus identity snapshots. (Legacy fixtures may use NULL account_id; SQLite `IS NULL` clusters NULLs identically to the v0.3 pre-account-scope behavior.)
- Oracle: D10 exists in section  2, is enforced outside section  2, rows receive distinct `attempt_n`/`provider_id` keys (monotonic 0, 1, 2, ... from `request_log.attempt_n` when populated, byte-identical id-ASC fallback when NULL), row 2 requires explicit `retried` semantics (else quarantined), and row 3+ is credited normally under SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168).
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D11 fixture detail

- Claim: Operator dashboard scope encoded.
- Setup: Parse section  2 and later D11 references; invoke all four handlers with fixture stores and missing/wrong credentials.
- Oracle: D11 exists in section  2, is enforced outside section  2, documented JSON shapes and error envelopes are returned, provider auth scopes hold, and no HTML/charts are emitted.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-D12 fixture detail

- Claim: Fraud floor for degraded providers encoded.
- Setup: Parse section  2 and later D12 references; seed a breaker-qualified fault, buyer cancel, and provider recovery preflight.
- Oracle: D12 exists in section  2, is enforced outside section  2, breaker faults are zero-credit, buyer cancels are not fault-zeroed, and normal credits resume after recovery preflight.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-H005 fixture detail

- Claim: H-005 symmetry.
- Setup: Construct all nine SPEC-006 v0.9.8 section  17.7 states and run the section  6 credit function.
- Oracle: Each buyer-debit state has the specified provider-credit state; provider-not-reached writes no row; null-usage errors write zero-credit rows; section  10.6 cross-process states are excluded; delta_gross_credits is 0 for a clean SPEC-005-owned range; provider/operator split sums to gross per row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-200 fixture detail

- Claim: 200 success formula.
- Setup: Fixture prompt=1000 completion=2000 7B rates share=9000.
- Oracle: gross=5000 provider=4500 operator=500.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-503 fixture detail

- Claim: 503 no provider reached.
- Setup: Fixture status=503 provider_assigned_id=NULL.
- Oracle: No ledger_request_credits or ledger_operator_credits row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-502-0 fixture detail

- Claim: 502 prompt-only.
- Setup: Fixture status=502 prompt=1000 completion=0.
- Oracle: Gross uses prompt only.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-502-PARTIAL fixture detail

- Claim: 502 partial.
- Setup: Fixture status=502 prompt=1000 completion=17.
- Oracle: Gross uses prompt plus 17 completion tokens.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-504-0 fixture detail

- Claim: 504 prompt-only.
- Setup: Fixture status=504 prompt=1000 completion=0.
- Oracle: Gross uses prompt only.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROW-504-PARTIAL fixture detail

- Claim: 504 partial.
- Setup: Fixture status=504 prompt=1000 completion=19.
- Oracle: Gross uses prompt plus 19 completion tokens.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-DISCONNECT-ACTUAL fixture detail

- Claim: Cancel actual usage.
- Setup: Fixture cancel usage prompt=1000 completion=30.
- Oracle: usage_source=provider_reported and gross includes 30 completion.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-DISCONNECT-ESTIMATE fixture detail

- Claim: Cancel byte estimate.
- Setup: Fixture bytes_emitted=120 prompt=1000 usage absent.
- Oracle: estimated_completion_tokens=8 by `ceil(bytes_emitted_so_far / tier2.output_bytes_per_token_ceiling)` = ceil(120/16) = 8 (default ceiling; § 6.8) and gross includes 8 completion.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NULL-PROMPT fixture detail

- Claim: Null prompt and completion zero credit.
- Setup: Fixture prompt_tokens=NULL, completion_tokens=NULL, error_code=error_internal.
- Oracle: One zero-credit row with gross_credits=0, provider_credits=0, operator_credits=0, usage_source=null_error, and no section  5.3 NULL-operand evaluation.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NULL fixture detail

- Claim: Null usage zero credit.
- Setup: Fixture provider reached, SPEC-001 error_internal, completion_tokens NULL.
- Oracle: One zero-credit row with usage_source=null_error.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-FAULT fixture detail

- Claim: FR-P11a fault zero credit.
- Setup: Fixture relay-timeout-mid-inference.
- Oracle: One zero-credit row with fault_flag=breaker_qualifying.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-MULTIHOP fixture detail

- Claim: Two-attempt attribution.
- Setup: Fixture two providers and one logical request sharing the same `(account_id, request_id)` group (single account; legacy NULL-`account_id` fixtures cluster identically among themselves under SQLite `IS`).
- Oracle: Two rows with distinct attempt_n/provider_id keys; sums match attempt totals.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ATTEMPT-FALLBACK fixture detail

- Claim: retried fallback limit.
- Setup: Fixture three rows sharing the same `(account_id, request_id)` group under SQLite `IS` clustering. One variant uses persisted `request_log.attempt_n=0,1,2` (post-v1.5.2); a second variant leaves `attempt_n` NULL to exercise the id-ASC fallback. Set `retried=1` on row 2 to avoid the legitimate-retry-without-marker quarantine class.
- Oracle: Both variants produce identical credit rows for `attempt_n=0, 1, 2`. Row 3 (`attempt_n=2`) is credited normally under SPEC-005 v0.3.3 / SPEC-002 v1.5.2 — the v0.3.1 row-3+ quarantine is satisfied by both the persisted column and the byte-identical fallback derivation. The only quarantine class that remains is `attempt_n=1` with `retried=0`.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-CRASH fixture detail

- Claim: ACID crash boundary.
- Setup: Abort a transaction before COMMIT and commit a second transaction.
- Oracle: Abort leaves no partial rows; commit leaves request_log plus ledger rows.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-WAL fixture detail

- Claim: WAL mode required.
- Setup: Run coordinator startup against SQLite fixtures with `journal_mode=WAL` and `journal_mode=DELETE`.
- Oracle: WAL fixture passes; DELETE fixture fails fast before ledger work.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-STARTUP-SCAN fixture detail

- Claim: Startup scan recovery.
- Setup: Seed a prior-24h creditable request_log row without ledger row.
- Oracle: Exactly one startup_scan recovery row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NIGHTLY fixture detail

- Claim: Nightly reconcile recovery.
- Setup: Seed a prior-7d row outside startup window without ledger row.
- Oracle: Exactly one nightly_reconcile recovery row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-QUARANTINE fixture detail

- Claim: Orphan quarantine.
- Setup: Seed ledger row with absent request_log.
- Oracle: quarantined=1 with reason.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-THRESHOLD-BELOW fixture detail

- Claim: Below threshold roll forward.
- Setup: Seed 499999 unsettled provider credits.
- Oracle: No payout-ready row; source rows remain unsettled.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-THRESHOLD-AT fixture detail

- Claim: At threshold payout ready.
- Setup: Seed 500000 unsettled provider credits.
- Oracle: One payout-ready row; source rows settled=1.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-SETTLEMENT-IDEMPOTENT fixture detail

- Claim: Settlement rerun safe.
- Setup: Run same settlement window twice.
- Oracle: Exactly one payout-ready row.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-PAYOUT-CLAIM-CONTRACT fixture detail

- Claim: payout-ready consumer contract.
- Setup: Seed ready and voided payout rows, run the section  4.5.1 claim update twice, and inspect ledger_reconciliation_runs.
- Oracle: First ready claim consumes one row and appends run_type=spec_007_claim; second claim affects 0 rows; voided remains terminal; no pay action is allowed on a 0-row claim.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-SPLIT fixture detail

- Claim: Split immutable.
- Setup: Create one row at 9000 bps; change config to 9500; create second row.
- Oracle: Old row stays 9000; new row uses 9500.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-RATE-CARD-DEFAULT fixture detail

- Claim: Unknown model fallback.
- Setup: Create row for unknown model.
- Oracle: Default rates are snapshotted.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-RATE-CARD-HOT-RELOAD fixture detail

- Claim: New rates only.
- Setup: Create row, reload config, create second row.
- Oracle: Only second row uses new rates.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-INTEGER-ARITHMETIC fixture detail

- Claim: No float storage.
- Setup: Inspect SQLite schema.
- Oracle: No credit/split/payout amount column uses REAL or FLOAT.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ROUND-HALF-EVEN fixture detail

- Claim: Rounding exactness.
- Setup: Run half, below-half, above-half fixtures.
- Oracle: Half rounds to even.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ENDPOINTS-SHAPE fixture detail

- Claim: Endpoint JSON shape.
- Setup: Invoke handlers with fixture stores.
- Oracle: All four endpoints return documented JSON fields.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-ENDPOINTS-AUTH fixture detail

- Claim: Endpoint auth.
- Setup: Invoke without credentials.
- Oracle: Admin 403; provider 401; no data leak.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-PROVIDER-SCOPE fixture detail

- Claim: Provider isolation.
- Setup: Token for provider A requests provider B path.
- Oracle: 403; no B earnings leak.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NO-WIRE-CHANGE fixture detail

- Claim: No SPEC-001 wire change.
- Setup: Grep SPEC-005 for Phase 3 new-field requirements.
- Oracle: No such requirement.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NO-GATEWAY-CHANGE fixture detail

- Claim: No gateway billing state.
- Setup: Grep SPEC-005 for gateway ledger write/read requirements.
- Oracle: No such requirement.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-NO-ONCHAIN fixture detail

- Claim: No AntFeed/on-chain.
- Setup: Grep implementation prompts, migration files, and implementation code for the machine-checkable prohibited patterns in Appendix G.
- Oracle: No such requirement.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-REQUEST-LOG-READONLY fixture detail

- Claim: request_log read only.
- Setup: Grep migrations for ALTER TABLE request_log.
- Oracle: No ALTER appears.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-CONFIG-DEFAULTS fixture detail

- Claim: Config defaults.
- Setup: Load empty SPEC-005 config fixture.
- Oracle: Defaults match section  13.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-METRICS fixture detail

- Claim: Metrics through endpoints.
- Setup: Compare section  14 metrics to endpoint fixture output.
- Oracle: Every metric is available through section  11 endpoints.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

### AC-DOCS-HONESTY fixture detail

- Claim: Provider docs honest.
- Setup: Render provider docs snippet.
- Oracle: Snippet says v1 accrues credits and payout requires SPEC-007/operator decision.
- Live network: forbidden.
- Failure handling: failing this fixture blocks claiming SPEC-005 implementation complete.

## Appendix F. Non-normative implementation estimate

- Day 1: additive SQLite migrations and schema tests.
- Day 2: hot-path credit calculation and same-transaction writes.
- Day 3: rate-card config parsing and immutable row snapshots.
- Day 4: weekly settlement goroutine and idempotency tests.
- Day 5: operator/provider JSON endpoints and auth tests.
- Day 6: startup/nightly recovery scanner and quarantine tests.
- Day 7: H-005 full fixture matrix and AC_STATUS-equivalent implementation report.

## Appendix G. Out-of-scope guard verification strings

AC-NO-ONCHAIN and related scope checks MUST grep the machine-checkable prohibited pattern column, not the prose-level guard column.

| Prose-level guard | Machine-checkable prohibited pattern |
|---|---|
| AntFeed USDC payment rail | `antfeed.Client`, `ANTFEED_`, `antfeed_settlement` |
| On-chain settlement of any kind | `eth_sendRawTransaction`, `solana_client`, `chain_id`, `wallet_private_key` |
| Stripe, checkout, credit cards, Stripe invoices, refunds, or buyer revenue | `stripe.`, `STRIPE_`, `checkout_session`, `stripe_invoice_id`, `refund_id`, `buyer_revenue_cents` |
| Billing logic in the Phase 5 gateway | `gateway/internal/billing`, `gateway_ledger_write`, `buyer_invoice` |
| SPEC-001 wire-format changes | `inference_response_billing`, `provider_payout`, `billing_credits` in SPEC-001 protocol messages |
| Per-provider negotiated splits | `provider_share_overrides`, `negotiated_share_bps`, `provider_contract_terms` |
| Reputation-weighted reward formulas | `reputation_multiplier`, `quality_weighted_credits`, `rating_adjusted_payout` |
| Dynamic market-rate pegging | `market_rate_oracle`, `spot_price_feed`, `dynamic_rate_card` |
| Tier 2 attested-provider reward multipliers | `attestation_multiplier`, `tier2_reward_bonus`, `attested_provider_bps` |
| KYC, 1099, tax, or regulatory paperwork | `kyc_status`, `tax_form_1099`, `tin_hash`, `w9_document` |
| Refund or clawback workflows | `clawback_credits`, `refund_workflow`, `reverse_provider_credit` |
| Multi-currency ledger entries written by SPEC-005 | `ledger_currency_amount`, `fx_rate_snapshot`, `multi_currency_ledger` |
| Web charts and dashboards | `ledger_chart`, `dashboard_widget`, `chart_series_provider_credits` |
| Slack, email, webhook, or digest notification surfaces | `slack_webhook_url`, `earnings_digest_email`, `provider_payout_webhook` |
| Multi-coordinator or multi-region ledger replication | `ledger_replica_region`, `coordinator_shard_id`, `multi_region_ledger_sync` |
| Buyer-visible donation buttons, tip jars, or payment-adjacent SPEC-006 UI | `donation_button`, `tip_jar`, `payment_cta`, `buyer_donate_url` |

Expected result: any implementation hit on a prohibited pattern is rejected or moved to SPEC-007/SPEC-008/later unless a future operator-approved spec explicitly changes this boundary.

## Appendix H. Seller Ledger (`seller-ledger`)

Internal Coordinator S2S routes follow `routed-billing` / `media-billing` (SPEC-005 only, no `schemas/`; `AUTHORITY.json` / `CONFORMANCE.json` unchanged): `Authorization: Bearer <GatewayServiceToken>`, `POST` + strict JSON (no unknown fields), Gateway-derived `seller_account_id`. `payout.security.seller_treasury_address` (disjoint from `hot_wallet_address`) and `BaseTransferVerifier` (`>=2` HTTPS SPKI Base RPCs) are startup-owned. `seller_earnings` (each row matures after the hold of its seller at accrual, H.1) is append-only on confirmed `debitCryptoHeadroomTx` crypto spend only; `seller_payout_wallets` + `seller_payout_wallet_history` never write `account_wallet_links` (`golden/specs/seller-ledger.spec.json`).

Routes & contracts:
- `POST /internal/seller-ledger/wallet` `{seller_account_id, payout_address}` -> `SellerPayoutWallet` (EIP-55 + deny-list; binds once: same address returns the stored row, a different one `409 seller_payout_wallet_locked`; first bind `409` if in-flight).
- `POST /internal/seller-ledger/summary` `{seller_account_id, limit?}` (`[1,200]`, def `50`) -> `SellerEarningsSummary` (`min_payout_credits=1000000`, the seller's own `hold_window_hours`, `recent_earnings[]` and the H.1 fields).
- `POST /internal/seller-ledger/payouts` `{seller_account_id, limit?}` -> `{payouts: []SellerPayout}`.
- `POST /internal/seller-ledger/payouts/withdraw` `{seller_account_id, expected_payout_address?, amount_credits?, mode?}` -> `SellerPayout` (`queued`; `amount_credits==0` -> `min(available, MaxPerTxCredits, what the per-seller and global 24h caps leave)`, `$1.00` min, 24h caps (per-seller cap per H.1), anchors `min_block_number`, `503` if verifier/treasury unset, C4 lock; wallet, mismatch, in-flight and minimum refusals run before the Base RPC call).
- `POST /internal/seller-ledger/payouts/submit` `{seller_account_id, payout_id, tx_hash, tx_nonce}` (`tx_nonce>=0` req) -> `SellerPayout` (`submitted`; idempotent on exact hash+nonce; checks ownership, invariant, self-dealing, `payout_attempts`+`seller_payouts` nonce/hash dedup).
- `POST /internal/seller-ledger/payouts/fail` `{seller_account_id, payout_id, reason?}` -> `SellerPayout` (`failed`; `queued` only; idempotent on reason).
- `POST /internal/seller-ledger/payouts/confirm` `{seller_account_id, payout_id, tx_hash}` -> `SellerPayout` (`paid`; `>=2`-RPC `VerifyBaseUSDCTransfer`; idempotent from `paid`).

Errors: `400` (`seller_ledger_invalid`, `seller_payout_minimum_not_met`), `401` (`unauthorized`), `404` (`seller_payout_not_found`, `not_found`), `405` (`method_not_allowed`), `409` (`seller_payout_wallet_mismatch`, `seller_payout_wallet_locked`, `seller_payout_self_dealing`, `seller_payout_insufficient_available`, `seller_payout_already_in_flight`, `seller_payout_state_invalid`, `seller_payout_duplicate_tx_hash`, `seller_payout_duplicate_nonce`), `412` (`seller_payout_wallet_required`), `422` (`seller_transfer_verification_failed`), `429` (`seller_payout_velocity_exceeded`), `500` (`seller_ledger_invariant`), `503` (`seller_transfer_verifier_unavailable`, `seller_ledger_unavailable`). Runbook (store-only): wallet change (seller lost the wallet) -> with no payout in flight, delete the seller's `seller_payout_wallets` row (history keeps the old address blocked for other sellers), then the seller binds again; stuck `submitted` -> `OperatorReleaseDroppedSubmittedPayout` (`VerifyBaseTxInvalidated`; cancel tx `sponsored` only); post-broadcast self-dealing -> `OperatorReconcileSettledSelfDealingPaid`.

### H.1 Seller tracks, trust levels, holds, freeze and void (SPEC-056-R007 / R009)

Added in v0.6.42. Tracks, levels, holds, payout caps and the `accounts`, `config` and `track` routes are implemented (v0.6.43), freeze, unfreeze and void (v0.6.44), and the moving-up job (v0.6.45, formal model `seller-ledger` v1.8.0). SPEC-056-R006 item 7 keeps `self_serve` off until SPEC-056-R007 to R009 are deployed, except under the operator-approved open-beta override in SPEC-056 v0.4.1.

- **Credentials.** `GET /internal/seller-ledger/accounts` and `GET /internal/seller-ledger/config` take the Gateway service token. `freeze` takes either the Gateway service token (open sellers only) or the operator key. The operator-only routes (`track`, `unfreeze`, `void`) take only the operator key (`auth.operator_key`); the Gateway service token gets `401` there, and so does an operator key equal to it.
- **Partner seed and audit.** Partner list: Coordinator config `seller_ledger.partner_seed_accounts` (comma-separated, `env:NAME`, `none` = no partners; a list with no account is refused). Unset: nothing seeded, no marker, ERROR at every boot and SIGHUP; unseeded sellers read as `open`/`new`. Applied once, on the first boot or SIGHUP that sets it (marker in `seller_ledger_meta`): listed accounts become `partner` unless an operator set their row, every other known seller becomes `open`, with `track_reason`; unknown listed IDs and each later diff against the ledger's partners are logged. After that only `track` changes a track (an applied `none` is final); each change writes `seller_account_audit`. A move to `open` drops the cap override unless the request sets one; an override may exceed `$500` (the system-wide 24h cap still applies). Routes under `/internal/seller-ledger/` come from one table with a credential class each; an unlisted sub-path is `404`. Boot and SIGHUP log a changed or invalid stored policy; an invalid row reads as 72 h and `$25` at every level and withdraw returns `503` until rewritten. Rollout: `self_serve` stays off until every Coordinator colour runs this code (an older colour accrues with no hold and pays up to `$500`).

- **Tracks and levels.** Table `seller_accounts(seller_account_id PRIMARY KEY, track IN ('partner','open') DEFAULT 'open', trust_level IN ('new','established','trusted') NULL, payout_cap_24h_credits NULL, level_changed_at_utc, level_reason, track_changed_at_utc, track_reason, frozen_at_utc NULL, frozen_reason NULL, frozen_case_id NULL, pre_freeze_trust_level NULL, pre_freeze_level_changed_at_utc NULL)`. A seller with no row is `open` at level `new`. `trust_level` is null for `partner` and set for `open`. `GET /internal/seller-ledger/accounts` (Gateway service token bearer) returns the `{seller_account_id, track, trust_level, frozen}` slice used by `OrderBook.Reload` (missing IDs default to `open`/`new`; if the read fails, Gateway excludes uncached sellers from routing and listing until a successful read; true fail-closed for both `self_serve: false` and `self_serve: true`, never defaulting unread sellers to routable `open`/`new` and never falling back to `partner_accounts`). `POST /internal/seller-ledger/track` `{seller_account_id, track, payout_cap_24h_credits?, reason}` is operator-only and the only way to set or clear `partner`; each change writes `track_reason`. Moving a seller to `open` sets level `new` and updates `level_changed_at_utc`. The migration seeds the table from the operator partner list (see Partner seed and audit); the Gateway compares its `seller_marketplace.partner_accounts` with the ledger. Level changes come from the moving-up job (which reads `first_accrual_at_utc = MIN(created_at_utc)` from non-voided `seller_earnings` rows) and from freezes/unfreezes (SPEC-056-R007), and never touch `track`. **Moving-up job.** `PromoteSellerLevels` runs hourly on every colour (a pass moves only sellers whose window has passed, so the hourly cadence changes only latency). It does nothing until the one-time partner seed is applied, since creating a row for a listed partner would keep it `open`. Candidates are unfrozen `open` rows at `new` or `established` and sellers with earnings but no row. Each seller moves at most one step per pass, in its own write transaction that re-reads the account and updates only `WHERE track='open' AND frozen_at_utc IS NULL AND trust_level=<from>`, so concurrent passes from two colours move a seller once. The thresholds are `seller_ledger.promotion` (`established_after_days` 7, `trusted_after_days` 14, `trusted_min_matured_credits` `100000000` = $100 of unvoided matured earnings; launch defaults), stored with the holds and caps in the ledger policy row; a stored policy without them (written by an older colour) reads as the defaults, and an invalid stored policy promotes nobody. A `void` or `void_nothing` audit row of the seller restarts the window (the window starts no earlier than the latest void case, even one that found nothing to void). A window is clean when no `freeze` or `freeze_additional_case` audit row of the seller falls at or after its start, unless the next `unfreeze` restored the level; freezes recorded before the latest plain unfreeze (in audit order) never count, since that unfreeze already moved `level_changed_at_utc` past them. A seller first frozen with no account row gets an empty `level_changed_at_utc`, so a restoring unfreeze keeps its window counted from its first accrual. Any track change clears `pre_freeze_trust_level` and `pre_freeze_level_changed_at_utc`, so a restoring unfreeze never undoes an operator track change. One seller's error is logged and skipped; the pass goes on. While an older colour is still live, its boot or SIGHUP rewrites the policy row without `promotion`, so non-default thresholds read as the launch defaults until every colour runs v0.6.45; set them only after that. Likewise, until every colour runs v0.6.45 a `track` change on an older colour keeps `pre_freeze_*`, so make no `track` change of a frozen seller before the cutover. The first pass runs one interval after start. A move sets `level_changed_at_utc` to the pass time, `level_reason = 'moving up: N clean days'`, and writes a `level_change` audit row (actor `system`, detail `from=<level> to=<level>`). It changes holds and caps only for later accruals and payouts.
- **Hold.** `accrueSellerEarningTx` sets `mature_at_utc = created_at_utc + hold`, where `hold` is `0` for a `partner` seller (today's behaviour, unchanged) and, for an `open` seller, the hold of its level at accrual. Coordinator config `seller_ledger.hold_hours` `{new, established, trusted}` applies to `open` sellers only, defaults `72 / 24 / 0` hours, each `>= 0`; a negative value refuses to start. Coordinator serves `GET /internal/seller-ledger/config` (Gateway service token bearer) returning `{hold_hours: {new, established, trusted}, payout_cap_24h_credits: {new, established, trusted}, promotion: {established_after_days, trusted_after_days, trusted_min_matured_credits}}` (`promotion` is omitted while the stored policy is invalid). SPEC-056-R006 item 7 owns the Gateway startup `self_serve` gate: whenever `seller_marketplace.self_serve` is `true`, Gateway MUST fail closed by forcing `self_serve` off with a `CRITICAL` log if `hold_hours.new <= 0`, `hold_hours.established <= 0`, `seller_marketplace.open_daily_ceiling_usd.new <= 0`, `seller_marketplace.open_daily_ceiling_usd.established <= 0`, or `GET /internal/seller-ledger/config` is unreachable. A later track, level or config change does not rewrite `mature_at_utc` on existing rows. `summary` returns the seller's `track`, `trust_level`, `frozen`, `frozen_reason`, own `hold_window_hours`, `next_mature_at_utc` (earliest unmatured row, or null) and `payout_cap_24h_credits` (the cap in force).
- **Payout caps.** Payout caps use micro-USD credits (`1,000,000 credits = $1.00 USD`). `MaxPerSeller24hCredits` is the account's `payout_cap_24h_credits` when set (operator, either track). Otherwise a `partner` uses `DefaultMaxSellerPayoutPerSeller24hCredits` (`500_000_000` credits, `$500`), and an `open` seller the value for its level from config `seller_ledger.payout_cap_24h_credits` `{new, established, trusted}`, defaults `25_000_000 / 150_000_000 / 500_000_000` credits (`$25 / $150 / $500`). An operator-set `payout_cap_24h_credits` override persists across freeze and unfreeze (while frozen, `423 seller_frozen` blocks all payouts regardless of cap; operators adjust or clear overrides via `POST /internal/seller-ledger/track`). Global per-transaction (`MaxPerTxCredits`) and system-wide 24-hour payout caps are unchanged.
- **Freeze.** `POST /internal/seller-ledger/freeze` `{seller_account_id, case_id, reason}` sets `frozen_at_utc`, `frozen_reason`, and `frozen_case_id`, and for an `open` seller writes `pre_freeze_trust_level` and `pre_freeze_level_changed_at_utc` ONLY on the `unfrozen -> frozen` transition (`WHERE frozen_at_utc IS NULL`), before setting `trust_level = 'new'` and `level_changed_at_utc = now` (a `partner` keeps its track). It is idempotent per `case_id`. The caller mints a fresh `case_id` per report, never derived from the key or provider (a derived ID would let a reporter pre-claim the real owner's case); case IDs and reasons reject control and format characters (a case already used to freeze this seller is a no-op, also after an unfreeze, so a replayed report never re-freezes a cleared seller; a `case_id` belongs to one seller across freeze, unfreeze and void); if `frozen_at_utc` is already set when a different `case_id` calls `freeze`, the existing `pre_freeze_*`, `frozen_at_utc`, `frozen_case_id`, and `frozen_reason` remain untouched and the additional `case_id` is recorded in the operator audit log only, so a second freeze can never overwrite the real pre-freeze trust state with `new`. A stolen-key report calls it automatically for `open` sellers only; a `partner` is frozen only by an operator (SPEC-056-R009). While frozen, withdraw returns `423 seller_frozen` before any Base RPC call and the payout worker skips the seller; `queued` payouts move to `failed` with reason `seller_frozen`; `submitted` payouts are left to confirm or the existing runbook. Accrual continues. `POST /internal/seller-ledger/unfreeze` `{seller_account_id, case_id, restore_trust_level?}` is operator-only and by default keeps `new` while updating `level_changed_at_utc = now` so the 7-day promotion window restarts from unfreeze (restoring `pre_freeze_trust_level` and `pre_freeze_level_changed_at_utc` only when `restore_trust_level` is true for a cleared report).
- **Void.** `POST /internal/seller-ledger/void` `{seller_account_id, case_id, offer_id?, reason}` (operator-only) runs inside a single `withImmediateTx` write transaction and allocates the void to earning rows in `seller_void_allocations(case_id, earning_id, amount_credits > 0)`, append-only like `seller_voids(case_id UNIQUE, seller_account_id, offer_id TEXT NULL, amount_credits > 0, reason, created_at_utc)`, which stores the total and the requested `offer_id` (else `NULL`). In-flight (`queued`, `submitted`) and paid credit is charged to the oldest unvoided matured rows first. A void then takes every unvoided held row in scope (the seller's, or that offer's), then all remaining free matured credit in scope (newest rows first), so it never takes in-flight, paid or another offer's credit. Because a void stays on its rows, a voided held earning matures as voided credit and never makes a later held earning available early. `pending` and `matured` count only unvoided credit, `available = matured - in_flight - paid`, and the summary adds `voided_credits`. A row is non-voided while `amount_credits` exceeds its allocations; `next_mature_at_utc` skips fully voided rows. A call with nothing to void records `void_nothing` in the audit log. Repeating a call with the same `case_id` changes nothing.
- **Rollout.** Freeze and void are only reliable once every Coordinator colour runs them: an older colour neither refuses a frozen seller's withdraw nor subtracts voids. Nothing may call `freeze` or `void` in production, and the Gateway automatic freeze stays off, until every colour (and the colour holding the payout worker lease) runs Coordinator ledger v0.6.44. Once `seller_voids` has rows, no colour may be rolled back below v0.6.44, since an older colour ignores void allocations. A void never takes in-flight credit: if a payout that was in flight fails after a void, the operator voids again under a new `case_id` before any unfreeze.
- **New errors.** `400` (`seller_track_invalid`); `423` (`seller_frozen`); `409` (`seller_void_case_conflict`, when a `case_id` is reused for a different seller); `403` (`seller_freeze_operator_only`, a Gateway freeze of a `partner`); `503` (`seller_accounts_unavailable`, any freeze before the one-time partner seed is applied, since every seller would read as `open`; an operator may apply an empty seed).

### Appendix H.2. Seller Payout Conversion to Malibu API Credits (pending, spec-first)

Allows a seller to convert matured available seller earnings into non-withdrawable Malibu buyer inference credits (`1:1` micro-USD credits, zero Base gas or bridge friction) instead of withdrawing USDC on Base.

- **Route & credential:** `POST /internal/seller-ledger/convert-credits` (Gateway service token bearer) `{seller_account_id, idempotency_key, amount_credits?}` -> `SellerCreditConversion` `{conversion_id, seller_account_id, amount_credits, promo_grant_id, idempotency_key, created_at_utc}`. The Gateway MUST derive `seller_account_id` exclusively from the authenticated seller session (`SPEC-056-R003`) and MUST NOT accept or forward any client-supplied account ID.
- **Hold rule (matured earnings only):** Only unvoided, matured, available earnings (`available = matured - in_flight - paid - converted`) MAY be converted. Held (unmatured) open-track earnings MUST NOT be converted (no 0-hold bypass).
- **Buyer-capable account guard (no stranded credits on wallet-only seller accounts):**
  - Wallet-only Earn accounts use a synthetic `SellerAccountIDForWallet(addr)` ID (`seller_wallet_<hex>`) with no buyer `mp_` key, and `ml_seller_` keys are rejected on buyer inference routes (`403 seller_key_not_for_inference`). Crediting `promo_credit_balances` on such an account would strand funds permanently.
  - **Gateway:** `POST /v1/seller/payouts/convert-credits` MUST require a Console buyer-capable account and reject `ml_seller_` wallet-only bearers (or any account with prefix `seller_wallet_`) with `403 seller_credit_convert_requires_console_account`.
  - **Coordinator (fail-closed defense in depth):** `POST /internal/seller-ledger/convert-credits` MUST reject any synthetic wallet-only seller ID (`seller_wallet_` prefix) with `403 seller_credit_convert_requires_console_account` before debiting or writing any ledger row.
- **Deterministic check order (inside a single `withImmediateTx` transaction):**
  1. **Input validation:** `seller_account_id` non-empty, `idempotency_key` 1..128 printable ASCII chars, `amount_credits >= 0`; otherwise `400 seller_ledger_invalid`.
  2. **Buyer-capable account guard:** If `seller_account_id` has prefix `seller_wallet_` (synthetic wallet-only seller account), refuse with `403 seller_credit_convert_requires_console_account`.
  3. **Idempotency replay:** Look up `(seller_account_id, idempotency_key)` in `seller_credit_conversions`. If a row exists, return it immediately (even if the account was frozen after the original conversion succeeded), unless the caller supplied a non-zero `amount_credits` that differs from the stored row (`409 seller_credit_convert_idempotency_conflict`).
  4. **Freeze guard:** If `seller_accounts.frozen_at_utc IS NOT NULL`, refuse with `423 seller_frozen` before modifying any ledger row.
  5. **Resolve amount:** Let `resolved = amount_credits`; if `resolved == 0`, set `resolved = available`.
  6. **Sufficiency & minimum:** If `available == 0` or `resolved > available`, return `409 seller_payout_insufficient_available`. If `resolved < 10_000` (`$0.01`, `MinSellerCreditConvertCredits`), return `400 seller_credit_convert_minimum_not_met`.
- **Idempotency storage & schema migration:**
  - Table `seller_credit_conversions(conversion_id TEXT PRIMARY KEY, seller_account_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, amount_credits INTEGER NOT NULL CHECK(amount_credits > 0), promo_grant_id TEXT NOT NULL, created_at_utc TEXT NOT NULL, UNIQUE(seller_account_id, idempotency_key))` is append-only.
  - Widens `promo_credit_events.source` CHECK constraint to include `'seller_credit_convert'` (idempotent table-rebuild migration on existing SQLite DBs).
- **Atomic accounting, non-expiry, & anti-self-dealing invariants:**
  - Inserts the `seller_credit_conversions` row and grants the identical `resolved` amount to `promo_credit_balances` on `seller_account_id` via `grantPromoCreditsTx(..., source = "seller_credit_convert", ref_id = "seller_conv:" + conversion_id)` in the same SQLite `BEGIN IMMEDIATE` transaction.
  - **Non-expiring by schema (no `expires_at_utc`):** Per SPEC-005 `promo_credit_balances` and `promo_credit_events` carry no `expires_at_utc` column (sentinel: absent / null, no expiry sweep), matching `affiliate_convert` grants. Converted credits never expire, and are non-withdrawable, non-refundable, and non-transferable.
  - **No `crypto_headroom` inflation:** Converted credits land strictly in `promo_credit_balances`, NEVER in `prepaid_balances.paid_credits` and NEVER in `prepaid_crypto_headroom`.
  - **No circular self-dealing loop:** Because `AdmitRoutedHold` flags promo-funded holds (`promo_bound_credits > 0`), `sellerRouteEligible` refuses `promo_bound_credits != 0`, and `CloseRoutedHold` excludes promo spend from `usdc_charge_credits`, converted credits MUST NEVER generate withdrawable seller earnings or affiliate commissions.
- **Conservation & void interaction:**
  - Single canonical formula across `withdraw`, `convert-credits`, `summary`, and payout checks: `available = matured - in_flight - paid - converted`, maintaining the exact conservation identity `paid + in_flight + converted + voided + available == matured <= earned`.
  - `VoidSellerEarnings` reserves `in_flight + paid + converted` against the oldest unvoided matured rows first and allocates voids only to the remaining unencumbered free matured or held rows, so `voided` never overlaps `converted` and a later operator void never claws back already-converted credit. Because conversion is restricted to matured earnings (after the open-track hold window), stolen-key fraud is caught during the hold window before conversion is possible; like confirmed USDC payouts, completed conversions are terminal.
  - `POST /internal/seller-ledger/summary` adds `converted_credits` (micro-USD), which the Gateway exposes as `converted_usdc` on `GET /v1/seller/earnings` and `GET /v1/seller/payouts` (`SPEC-056-R003`).
- **Gateway public route contract (`SPEC-056-R003`):** `POST /v1/seller/payouts/convert-credits` requires a Console buyer-capable seller account (`authenticateSeller`; rejects `ml_seller_` wallet-only bearers with `403 seller_credit_convert_requires_console_account`), accepts `{idempotency_key, amount_credits?}` (rejecting unknown fields), returns `{conversion_id, amount_usdc, amount_credits, promo_grant_id, idempotency_key, created_at}`, shares the per-minute Gateway payout rate limit (`5/min`, `429 seller_withdraw_rate_limited`), and proxies to `POST /internal/seller-ledger/convert-credits`. No `schemas/` file is needed (matching Appendix H); `specs/CONFORMANCE.json` links update with the implementation PRs.
- **Rollout:** All Coordinator colours must run v0.6.48+ before Gateway enables `POST /v1/seller/payouts/convert-credits`. Once `seller_credit_conversions` has rows, no Coordinator colour may be rolled back below v0.6.48 (an older colour ignores `seller_credit_conversions` when computing `available` for withdraw). The formal model `seller-ledger` and `golden/drift-lock.json` are updated alongside the Coordinator implementation PR.

### Appendix H.3. Seller recorded on the routed hold

The gateway admits a routed hold before it chooses a seller offer (§2.1d), so the seller is not part of the admit. Who is paid is fixed on the hold before the close instead:

- **Record.** `POST /internal/seller-ledger/hold-seller` `{hold_id, supplier_offer_id, seller_account_id, seller_payout_address?}` -> `{hold_id, supplier_offer_id, seller_account_id, payout_address?, bound_at}`. Credential: the seller-ledger set (`auth.gateway_payout_token`; the general token only while no payout token is set or `auth.gateway_payout_rollout` is on). Non-POST requests return `405 method_not_allowed` with `Allow: POST`. Strict JSON. `supplier_offer_id` and `seller_account_id` are required, at most 256 bytes each. The address is read as the close reads it: EIP-55, an invalid or zero address is recorded as none. The record is written once, in the same write transaction as a check that the hold is `active` and has no charge, into `routed_hold_sellers(hold_id PRIMARY KEY, supplier_offer_id, seller_account_id, payout_address, bound_at)` (append-only by trigger). The same seller again returns the stored record (also after the close). Errors: `400 invalid_request`, `404 routed_hold_not_found`, `405 method_not_allowed`, `409 routed_hold_seller_mismatch` (a different offer, seller or address), `409 routed_hold_conflict` (closed or charged hold without a record).
- **Close.** A close that names a seller (`supplier_offer_id` or `seller_account_id` non-empty) on a hold with a record MUST name the recorded offer, seller and (canonical) address, otherwise `409 routed_hold_seller_mismatch` and nothing is written. A close that names no seller is accepted and pays no seller. A close of a hold with no record that names a seller is the legacy path: accepted as before while `routed_billing.require_seller_binding` is `false` (default), refused with `409 routed_hold_seller_mismatch` when it is `true`. A free access hold is not checked (its seller fields are dropped). A replayed close of a charged hold returns the stored charge, whatever it names. Earnings are still clamped at close as §2.1d describes.
- **Gateway.** As soon as a seller offer has served the request, the gateway starts recording the seller with the payout credential in the background; a streamed response does not wait for it (a non-streamed response is written after its close, so it can), and a buyer who leaves does not cancel it. Each attempt waits `6s` (longer than the coordinator's database lock wait); a transport error, a `5xx` or any other answer that is neither `200` nor a `4xx` is tried once more after `250ms` (the record is idempotent). Every close of the hold waits for the record, at most `13.25s` (also a close that names no seller, so it cannot overtake the record), and names exactly the values it recorded. `200`: the close names that recorded seller. Exact `404 not_found` envelope (`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"}}`, a coordinator without the route): the close names the seller as before. Any other `4xx` (including non-matching 404 bodies and a refused payout credential) is a definite refusal: nothing was recorded, the buyer is served and charged, the close names no seller and the request does not count against the offer's daily cap. Any other outcome (transport error, timeout, `5xx` or another status after the retry, or a record still running when the close's wait ends) is unknown, since the record may have been written: the close names the seller and the coordinator decides by the close rule above. A close answered `409 routed_hold_seller_mismatch` is sent once more without seller fields, so the buyer's usage settles and nobody is paid for that hold; such a request does not count against the offer's daily cap (a close that goes to the settlement journal instead counts its estimate when it is written, before any redrive).
- **Logs and metrics.** Each refusal logs `event=routed_seller_mismatch` (route, hold, reason `offer` / `seller` / `payout_address` / `unbound`, recorded and requested values); each legacy close `event=routed_seller_legacy_close`. Coordinator `coordinator_routed_hold_seller_total{outcome=recorded|matched|legacy_unbound|mismatch}`; gateway `gateway_seller_hold_recorded_total`, `gateway_seller_hold_legacy_total`, `gateway_seller_hold_record_failed_total` (refused: close without the seller), `gateway_seller_hold_record_unknown_total` (outcome unknown: the coordinator decides). Logged ids are cut at 256 bytes.
- **Rollout.** Coordinator first, then gateways, then `require_seller_binding: true` once `legacy_unbound` stops growing (runbook `docs/runbooks/coordinator-internal-listener.md` section 6). The record protects the payout only once the coordinator refuses the general token on seller-ledger routes.

## Appendix I. Unlimited Plan (`unlimited-plan`)

The Unlimited Plan is a flat-rate, consumed monthly fee for one model. It is separate from the Malibu deposit plans (Starter, Builder, Pro, Max, `billing_mode = "credit_deposit"`), whose deposits stay spendable credit. Internal Coordinator S2S routes follow `routed-billing` (SPEC-005 only, no `schemas/`; `AUTHORITY.json` / `CONFORMANCE.json` unchanged): `Authorization: Bearer <GatewayServiceToken>`, Gateway-derived `X-MacProvider-Affiliate-Account-ID`. Formal model: `golden/specs/unlimited-plan.spec.json`.

**I.1 Constants and config.** `tier = "unlimited"`, `billing_mode = "subscription_fee"`, `price_credits = UnlimitedPriceCredits = 29_000_000` ($29; rows store the price paid), `duration_days = 30`, `max_concurrent_slots = 5`, covered model `deepseek/deepseek-v4.1-flash`, `auto_renew = false`. Coordinator config `unlimited_plan` (applied at boot and on SIGHUP reload; updated caps apply immediately to both active and new periods): `sales_enabled` (default `false`; enabled explicitly once gateway and relay gates are live), `max_active_subscribers` (default `50`, `[0, 1_000_000]`), `fair_use_units_per_period` (default `100_000_000`, `[1, 10^12]`), `fair_use_units_per_day` (default `15_000_000`, `[0, 10^12]`, `0` disables the rolling 24h pace cap; on upgrade `ensureUnlimitedPlanTables` creates `unlimited_usage_hourly` via `CREATE TABLE IF NOT EXISTS` at startup without historical backfill, so rolling 24h counters start cleanly at `0` while period `unlimited_usage` stays intact), `fair_use_input_weight_ppm` (default `250_000`) and `fair_use_cached_weight_ppm` (default `25_000`), both `[0, 1_000_000]`.

**I.2 Fee ledger.** Table `plan_fee_charges(id, account_id, tier = 'unlimited', event_type IN ('subscribe','renew'), model, price_credits > 0, period_start_ms, period_end_ms > period_start_ms, idempotency_key, created_at_utc)` is append-only (UPDATE and DELETE abort). `price_credits` is `0` only for operator grants (I.16). `prepaidBalance` adds `SUM(price_credits)` to `spent_credits`; `paid_credits` is never decremented, so the fee is consumed and cannot also pay for other models. A purchase requires both `USDCAvailable() >= price_credits` and uncommitted deposit headroom `>= price_credits` after subtracting `plan_committed_balances` and prior `plan_fee_charges` (accepting available paid balance from Stripe card, Base USDC, or Tron USDT top-ups; promo credits and accounts blocked by Stripe disputes/clawbacks cannot pay), and debits any available crypto headroom like any settled USDC charge so card deposits cannot inflate crypto seller headroom.

**I.3 Periods.** A period covers `now` when `period_start_ms <= now < period_end_ms`. With no current period, a purchase is a `subscribe` starting now and counts against `max_active_subscribers` (accounts with a current or future paid period). With a current period, a purchase is a `renew` only when `paid_through - now <= 7 days`, starts at `paid_through`, and is not counted against the cap. `sales_enabled = false` refuses both, and never shortens a paid period. A retry with an `Idempotency-Key` already recorded for `unlimited` returns the current state without charging; reusing an `Idempotency-Key` from a deposit plan (`plan_idempotency_keys`) or vice versa fails closed with `409 plan_idempotency_conflict`.

**I.4 Admission and close.** `POST /internal/routed-billing/admit` treats a request as covered only when both `model` and the rate-card key `normalized_model` normalize to the covered model (so `-uncensored`, `:fast` and other variants are not covered), it carries no video input, and `funding != "allowance"`. A covered request from an entitled account (a period covers now, settled `unlimited_usage.fair_use_units < fair_use_units_per_period`, settled plus worst-case weighted units reserved across active open `unlimited_applied = 1` holds plus the incoming request's worst-case weighted units is `<= fair_use_units_per_period`, rolling 24-hour `unlimited_usage_hourly.fair_use_units < fair_use_units_per_day` and `settled_24h + reserved + incoming <= fair_use_units_per_day` whenever `fair_use_units_per_day > 0` where rolling 24-hour usage sums UTC hour buckets `hour_bucket_ms >= floor_hour(now - 24h)` — conservatively spanning 24 to ~25 hours depending on the minute within the UTC hour — and active open `unlimited_applied = 1` holds `< 2 * max_concurrent_slots` or else `429 plan_slots_busy`) is admitted with `funding = "prepaid"`, `bound_credits = 0`, `unlimited_applied = 1` and no promo hold. Under the default `15_000_000`/day pace cap, even worst-case coding-agent bounds (`200k` prompt + `32k` output = `82k` units, ~0.55% of daily budget; `1M` prompt + `64k` output = `314k` units, ~2.1%) allow normal multi-turn sessions until the tail ~2% of the daily cap, where strict incoming-bound checking prevents single or concurrent admits from overshooting the budget. Because `admitUnlimitedCheckTx` sums worst-case reserved bounds across all active holds and `CloseRoutedHold` clamps settled tokens to `<= max_*_tokens`, even if several concurrent holds close in one burst within a single UTC hour bucket, settled 24h usage stays bounded at `<= fair_use_units_per_day`. It needs no available balance, but a Stripe dispute or clawback block still refuses it, and key allowlists and budgets still apply. The admit response adds `unlimited_applied: true`. `POST /internal/routed-billing/close` settles such a hold at `gross_credits = 0` (provider, operator and seller credits 0), records exact tokens and reference rates on `routed_billing_charges` (`unlimited_applied = 1`), and adds non-zero usage (`prompt > 0 || completion > 0`) to `unlimited_usage(account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units)` for the period the hold was admitted in and to `unlimited_usage_hourly(account_id, hour_bucket_ms, fair_use_units)` for the UTC hour bucket of `max(admitted_at, closed_at)` (pruning stale buckets older than 48 hours for that account in the same transaction; while open holds reserve worst-case units across hour rollovers until closed so streams spanning UTC hour boundaries or closing later leave no accounting gap). `fair_use_units = completion + (prompt - cached) * input_weight_ppm / 10^6 + cached * cached_weight_ppm / 10^6` (saturating weighted token equivalents). After period or rolling daily fair use is used up, or after the period ends, covered requests are admitted and charged as normal prepaid routed requests.

**I.5 Seller and provider isolation.** The covered model is served by operator-paid upstream legs whose cost the fee covers, so an Unlimited close pays no provider or seller. The gateway MUST NOT route a hold with `unlimited_applied = true` to a seller-market offer. If a close for such a hold carries `supplier_offer_id` anyway, it has no eligible crypto USDC, so `seller_earned_credits = 0` and `seller_earnings` is not written (`seller-ledger` v1.4.2).

**I.6 Plans API.**
- `GET /internal/plans/catalog` -> `{plans: [...deposit plans, each with billing_mode: "credit_deposit"], unlimited: {tier, billing_mode, price_credits, duration_days, max_concurrent_slots, covered_models, auto_renew, sales_enabled, sold_out}}`. If the subscriber count cannot be read, the deposit plans are still returned and `unlimited.sold_out = true`.
- `GET /internal/plans/me` adds `unlimited: {active, model, max_concurrent_slots, period_start_utc, period_end_utc, paid_through_utc, renewable_from_utc, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units, fair_use_units_per_period, fair_use_units_24h, fair_use_units_per_day, fair_use_daily_exceeded, fair_use_exceeded}`. `fair_use_exceeded` is `true` whenever either the period cap (`fair_use_units >= fair_use_units_per_period`) or the rolling 24-hour cap (`fair_use_daily_exceeded`) is reached, signaling PAYG overflow while `fair_use_daily_exceeded` distinguishes daily pacing exhaustion from full-period exhaustion.
- `POST /internal/plans/subscribe` with `{"tier": "unlimited"}` returns the account summary. Errors: `400 auto_renew_unsupported` (`auto_renew: true`), `400 invalid_plan_tier`, `402 insufficient_deposit`, `409 plan_already_active` (current period ends more than 7 days out), `409 plan_idempotency_conflict`, `409 plan_sold_out`, `503 plan_sales_closed`, `503 plans_subscribe_failed`.

**I.7 Gateway obligations (separate change).** For a request whose admit returned `unlimited_applied: true`, the gateway enforces at most `max_concurrent_slots` in-flight Unlimited requests per account, counted apart from other routed traffic (`X-Wait-For-Slot: false` fails fast with `429 plan_slots_busy`, otherwise waits up to 10 s), strips any client-supplied `X-Malibu-Traffic-Class` and sets `X-Malibu-Traffic-Class: unlimited` toward the control plane, which then refuses legs above the Unlimited cost ceiling. Any gateway balance pre-check before admit must let a subscriber with a $0 balance through for covered requests.

**I.8 Revocation.** Table `plan_fee_revocations(id, charge_id UNIQUE REFERENCES plan_fee_charges(id), account_id, reason, restore_credits >= 0, actor, idempotency_key, created_at_utc)` is append-only (UPDATE and DELETE abort); an insert trigger refuses a row whose `account_id` differs from the charge's or whose `restore_credits` exceeds the charge's `price_credits`. `reason` is one of `operator_refund`, `operator_convert_payg`, `operator_abuse`, `operator_other` (actor `operator`) or `stripe_refund`, `stripe_dispute` (actor `stripe_webhook`). A revoked charge is ignored by the period, `paid_through` and subscriber-count lookups, so `/internal/plans/me` reports `unlimited.active = false` and the seat is free at once; the account may subscribe again with a new fee. A hold admitted with `unlimited_applied = 1` before the revocation still closes at `gross_credits = 0` (it adds no fair-use usage, as no period is current). `prepaidBalance`, the plan eligibility check and explorer sales spend count `max(SUM(price_credits) - SUM(restore_credits), 0)` of the account's fees as spent. A revocation row never changes `paid_credits` (only the Stripe deductions below do, in the same transaction), so `BalanceConservation` holds for any `restore_credits` between `0` and `price_credits`. An operator restore returns the full fee whatever fair use was consumed, except for `operator_refund` (below). The gateway may keep treating an account as an Unlimited subscriber for its positive-status cache TTL (up to 5 minutes) after a revocation; billing is unaffected because the Coordinator admit decides.
- Config `unlimited_plan.revocation_enabled` (default `false`, SIGHUP-reloadable) gates every revocation write: the operator route answers `503 revocation_disabled` (an idempotent replay still returns its stored result) and the Stripe handlers keep their pre-revocation behaviour while it is off. Turn it on only once every Coordinator colour sharing the database runs a build that reads `plan_fee_revocations`. The transaction that writes the first revocation row records billing compat floor `11` (§2.1e), so a later rollback onto a contract-10 binary, which would ignore revocations (re-granting entitlement and counting restored fees as spent), fails closed at startup.
- `POST /admin/plans/unlimited/revoke` (provider surface, `Authorization: Bearer <auth.operator_key>`, POST only, body at most 16 KiB, unknown fields refused): `{"account_id", "reason", "restore_credits": bool, "idempotency_key"}`, where `reason` must be an `operator_*` value. In one `BEGIN IMMEDIATE` transaction it revokes every active or future unrevoked Unlimited charge of the account. With `restore_credits: true` each row stores `restore_credits = price_credits`, returning the fee as PAYG balance. For `operator_refund` (v0.6.113) a balance-funded row instead stores the fee less the period's `unlimited_usage` tokens at the PAYG rates of the billing config snapshot in force at the refund, not at purchase (rounded up, never below `0`); if the covered model has no listed rate, usage makes the request fail with `503 plans_revoke_failed` and nothing changes. A card-funded or granted row stores `0` for every reason, since its fee never came from the balance (card fees are refunded in Stripe). In all cases crypto headroom consumed at purchase is not re-credited, and the request fails with `409 restore_blocked` while the account has an open Stripe dispute or owes a clawback. `operator_convert_payg` requires `restore_credits: true` (`400 invalid_request`). Restoring nothing for any reason other than `operator_abuse` is refused with `409 use_stripe_refund` on an account with Stripe card payments: a card refund is issued in Stripe, whose `charge.refunded` handler ends the period a one-time payment bought (I.18), and for a top-up revokes and restores against the refund when it exceeds unspent balance (otherwise the plan stays, and the operator may then revoke with `restore_credits: true`). Nothing to revoke (`404 plan_not_found`) is reported before these `409`s. A repeated `idempotency_key` for the account returns the first call's counts; reusing it with another `reason` or `restore_credits`, for another charge, or after the account bought a period that is still live fails with `409 plan_idempotency_conflict`. Response `200 {"account_id", "revoked_count", "restored_credits", "unlimited": <unlimited status>}`. Errors: `401 unauthorized`, `404 not_found` (other path), `405 method_not_allowed`, `400 invalid_json | invalid_account | invalid_reason | invalid_request` (e.g. `idempotency_key` over 128 bytes), `413 request_too_large`, `404 plan_not_found` (nothing to revoke), `409 restore_blocked | use_stripe_refund | plan_idempotency_conflict` (`revoke_order` is store-API only), `503 revocation_disabled | plans_revoke_failed`. The store API can also revoke one charge, but only the latest live one (`revoke_order` otherwise), so no later period is left behind a revoked one.
- Stripe (with the flag on; a refund of a one-time Unlimited payment follows I.18 instead): when `ApplyStripeRefund`'s refund delta exceeds the account's unspent paid balance, the handler first revokes every live Unlimited charge, restoring each fee's unused value (a period not yet started in full, the current one pro rata to whole days not yet served, so a refund in the first day restores the whole fee), and then deducts the refund in the same transaction. The refund is so taken from the value not yet delivered instead of leaving a clawback on top of it; days already served stay paid for (any refund beyond that is owed as before), and unused value the refund does not need stays as PAYG balance, from which a later refund is taken. `ApplyStripeDisputeCreated` does not touch the plan: the dispute freeze already blocks admission. `ApplyStripeDisputeClosed` with Stripe status `lost` (not an inquiry closed as `warning_closed`, which pulled no funds) and `shortfall_credits > 0`, on an account with a live plan, collects `min(shortfall_credits, max(clawback_owed_credits - shortfall of the account's other open disputes, 0))` (deposits may have paid the pooled debt down meanwhile): from unspent paid balance first and, if that is short, by revoking with the same unused-value restore; in the same transaction it deducts what it collected from `paid_credits`, moves it from `shortfall_credits` to `clawed_back_credits` and lowers `clawback_owed_credits` by it. A won dispute, or a refund covered by unspent balance, leaves the plan active. A lost dispute leaves the account dispute-frozen as before, so a plan it did not revoke stays unusable until an operator handles the account. Because the frozen account cannot use the plan anyway, revoking it to collect even a small unused value costs the buyer no service.

**I.9 Configurable model, seats, and slow lane (v0.6.52).** Extends I.1, I.4, I.6, and I.7 without altering legacy defaults (internal `/internal/plans/*` and `/internal/routed-billing/*` contracts live here in Appendix I rather than `schemas/*.schema.json`, which covers only S2S export/manifest/acceptance schemas).
- *Seats (`agents`), Model Lock-in, Catalog & Subscribe Wiring, & Lazy Compat (`billing_compat_contract = 12` / `19`).* `agents` in `{1..5}` (`UnlimitedMaxAgents = 5`; `plan_fee_charges.agents INTEGER NOT NULL DEFAULT 1 CHECK(agents BETWEEN 1 AND 5)` and `unlimited_subscriptions.agents INTEGER NOT NULL CHECK(agents BETWEEN 1 AND 5)`, widened from `CHECK(agents IN (1,2))` via `widenSchemaChecks(..., 0)` without bumping `billing_compat_floor` at startup; pre-existing `$25` rows keep `1` seat = `UnlimitedSlotsPerSeat` slots and renew at `1` seat, charged the current `UnlimitedPriceCredits`). Each period records `unlimited_plan.model` in `plan_fee_charges.model`, and `admitUnlimitedCheckTx` / `unlimitedStatusTx` check that stored `cur.model` (fallback `unlimitedCoveredModel(cfg)` only if empty). Each seat gives `UnlimitedSlotsPerSeat = 5` slots (`open_count >= 10 x agents` returns `ErrUnlimitedSlotsBusy`, `429 plan_slots_busy`) and costs `UnlimitedPriceCredits` credits (`price_credits = UnlimitedPriceCredits * agents` on row, used by I.8 full/pro-rata `restore_credits`, Stripe revocations, `prepaidBalance`, `debitCryptoHeadroomTx`). `/internal/plans/catalog` returns per-seat `price_credits = UnlimitedPriceCredits`, `max_concurrent_slots = 5`, `max_agents = 5`, `fair_use_units_per_day`, and `slow_lane_start_units_per_hour` / `slow_lane_floor_units_per_hour` (`0` when slow lane is off). `POST /internal/plans/subscribe` accepts optional `agents` (`1` to `5`; explicit `agents: 0` or out-of-range returns `400 invalid_agents`; `agents` on non-unlimited tier returns `400 invalid_agents`; omitting `agents` uses `1` on new subscriptions or inherits prior period's count on renewal). `max_active_subscribers` counts `COUNT(DISTINCT account_id)` (multi-seat = `1` subscriber slot; renewals bypass cap; I.8 revocation frees that `1` slot). `SubscribeUnlimitedAgents` accepts `agents` in `{1..5}` (`0` = `1` new or prior period on renewal with defensive `sql.ErrNoRows` fallback to `1`; else `ErrPlanInvalidInput`; mismatched `agents` on `Idempotency-Key` replay -> `ErrPlanIdempotencyConflict`). Per-seat fair-use limits scale `x agents`. Admit returns `unlimited_agents`. Coordinator compat floor `12` (`billingCompatContractUnlimitedAgents`) is recorded lazily inside `BEGIN IMMEDIATE` when `agents == 2`, `NormalizeModelKey(model) != NormalizeModelKey(UnlimitedModel)`, or inserting into `unlimited_pace`, and floor `19` (`billingCompatContractUnlimitedMultiSeat`) is recorded lazily inside `BEGIN IMMEDIATE` whenever `agents > 2` (and `<= UnlimitedMaxAgents`) is written, so legacy `agents <= 2` migrations and sales remain rollback-safe on contract-18 binaries.
- *Config (`unlimited_plan.*`).* Preserves `origin/main` defaults (`model = deepseek/deepseek-v4.1-flash`, `fair_use_units_per_period = 100_000_000`, `fair_use_units_per_day = 15_000_000`, `slow_lane_start_units_per_hour = 0`, `slow_lane_floor_units_per_hour = 18_000`, `slow_lane_decay_step_units = 500_000`, `fair_use_input_weight_ppm = 250_000`, `fair_use_cached_weight_ppm = 25_000`, `max_active_subscribers = 50`), all SIGHUP-overridable (`model` `[A-Za-z0-9/_.:-]` len `<= 128`, `fair_use_units_per_period = 0` disables period ceiling). When `slow_lane_start_units_per_hour > 0`, validation requires `slow_lane_floor_units_per_hour in [1, start]` and `slow_lane_decay_step_units > 0`. `UnlimitedMaxPaceDebt = 1 h (3_600_000 ms)`.
- *Admission, Near-Cap Bound, & Precedence.* Incoming worst-case units = `floor((max_prompt_tokens * fair_use_input_weight_ppm) / 1_000_000) + max_output_tokens` (`cached = 0`, saturated to `MaxInt64`). Period lookup, active `routed_holds` scan, `unlimited_pace` read, and hold insert run inside one `BEGIN IMMEDIATE` tx (`s.withImmediateTx`). Covered entitled requests: (1) if period ceiling (`> 0`) or slow-lane-off daily cap cannot fit `settled + open_hold_worst_case + incoming_worst_case`, bill normally; (2) Coordinator checks `open_count >= 10 x agents` first -> `ErrUnlimitedSlotsBusy` (`429 rate_limit_exceeded / plan_slots_busy`, `Retry-After: 1`); (3) if `slow_lane_start_units_per_hour == 0 || fair_use_units_per_day == 0`, admit zero-bound; (4) with slow lane on and `daily_units < fair_use_units_per_day x agents`, if `open_count == 0 || needed <= (fair_use_units_per_day x agents) - daily_units`, admit zero-bound; else refuse `429 plan_slow_lane_paced` (`retry_after_ms = 2_000`, `Retry-After: 2`) so at most 1 request may overshoot the daily allowance; (5) past daily allowance with slow lane on, if `open_count > 0` -> `429 plan_slow_lane_paced` (`retry_after_ms = 2_000`, `Retry-After: 2`); else if `now < next_admit_ms` -> `429 plan_slow_lane_paced` (`retry_after_ms = min(next_admit_ms - now, 3_600_000)`, clamped `waitMs` pre-multiply, `Retry-After = ceil(retry_after_ms / 1000)`); else admit (`open_count == 0`, 1 slow-lane request in flight).
- *Pacing & Status.* `unlimited_pace(account_id PRIMARY KEY, next_admit_ms)`. On close with rolling 24h `over > 0` past `fair_use_units_per_day x agents`, `paced_units = min(units, over)`, `rate = max((slow_lane_start_units_per_hour x agents) >> floor(over / (slow_lane_decay_step_units x agents)), slow_lane_floor_units_per_hour x agents)`, `debt_ms = min(floor(paced_units x 3_600_000 / rate), 3_600_000)`, `effective_ms = max(closed_at, admitted_at)`, records compat floor `12`, and SQL `UPSERT` sets `next_admit_ms = max(next_admit_ms, min(max(next_admit_ms, effective_ms) + debt_ms, effective_ms + 3_600_000))`. Capping per-close debt at `UnlimitedMaxPaceDebt = 1h` prevents multi-hour lockouts while intentionally allowing oversized closes (`> rate * 1h`, bounded per request by Gateway/model max token limits) to exceed the sustained floor rate. `/internal/plans/me` adds `slow_lane`, `slow_lane_units_per_hour`, `next_admit_utc`, and sets `fair_use_exceeded` only when covered requests bill normally.
- *Gateway Slots & Slow-Lane Waiter (`waitUnlimitedPace`).* Gateway `unlimitedSlots` acquires `5 x unlimited_agents` concurrent slots (clamped to `[5, unlimitedSlotsPerAccount = 25]`, with `0` from an older coordinator defaulting to `unlimitedSlotsPerSeat = 5`) via `unlimitedSlots.acquire` (`unlimitedSlotLimit`), reports `X-RateLimit-Limit-Requests = 5 x agents` on Gateway-originated `429 plan_slots_busy` (Coordinator-originated `429 plan_slots_busy` reports `unlimitedSlotsPerAccount = 25`); after taking its slot, when `router_backend.unlimited_max_inflight > 0` (per Gateway instance) the request also takes one of that many Gateway-wide Unlimited slots or has its hold closed at zero with `503 unlimited_capacity_unavailable`, clamps `env.Error.RetryAfterMs` into `[0, 3_600_000]` before multiplying `* time.Millisecond` (`<= 0` defaults to `1s`), waits in `waitUnlimitedPace` up to `unlimitedPaceMaxWait = 2m` across repeated `plan_slow_lane_paced` refusals inside `enterPaceWait` (`unlimitedMaxPaceWaitersPerAccount = 4`) while releasing any general routed lease upfront (`X-Wait-For-Slot: false` opts out; `waitUnlimitedPace` is skipped for `spillover` and non-final `models: [...]` fallback candidates), never fails an `unlimited_applied` hold over to the paid WS pool via `allowWSFailover`, returns silently recording `client_disconnect` telemetry without writing `429` or synthesizing adapter/fallback errors across `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, and `models: [...]` if `r.Context().Err() != nil`, and maps unwaited/exceeded `plan_slow_lane_paced` responses to HTTP `429` with `Retry-After = ceil(wait / 1s)`.

**I.10 Card-subscription ledger (v0.6.53).** Extends I.2, I.6, I.8.
- *Schema & isolation (compat `13`).* `plan_fee_charges.funding` (`balance`|`stripe_subscription`) grants `unlimitedCoveredModel` via card-only `AdmitRoutedHold` (`!unlimitedApplied`), excluding `stripe_subscription` from `prepaidBalance`, plan eligibility, sales, PAYG restores (`restore_credits=0`), and headroom. Adds `unlimited_subscriptions` (`<=1` live/account; 1:1 `stripe_customer_id`; `canceled` terminal unless live unrevoked charge remains or non-granting sub cancels), `unlimited_trial_fingerprints`, and `unlimited_subscription_invoices` (unique PI, `stripe_customer_id`, `charge_id=0`); writes compat `13`.
- *Mint & gates.* SIGHUP `trial_enabled`/`annual_enabled` (`false`). `MintUnlimitedSubscriptionInvoice` is idempotent on `(stripe_invoice_id,account_id)`, skips `$0`, requires `CustomerID`, rejects `subscription_update`/`canceled`/`agents!=1` trials (`ErrPlanInvalidInput`) and PI reuse (`ErrUnlimitedPaymentIntentUsed`), validates monthly (`27–32d`), annual (`300–380d`, 12 slices), trial (`$1`, 24h cap, `card_fingerprint`), and stores `charge_id=0` (canceling non-granting sub) on trial/canceled/revoked/other-sub/live-balance conflicts.
- *Revocation & API.* Refunds revoke PI charges (`charge_id=0` no-op) at 0 live sub charges canceling sub; disputes revoke sub charges and cancel if granted, else open dispute (`dispute_id` replay no-op), freeze (`dispute_frozen=1`; `prepaidBalance` checks open disputes), and disable auto-recharge. Both check `prepaid_stripe_events` and `revocation_enabled`. PAYG scopes to `balance`; operator keys forbid `\x1f` (`ChargeID>0` replay needs `n=1`). Live card subs/fees block `SubscribeUnlimitedAgents`; `/internal/plans/catalog|me` expose sub/trial fields (`TrialActive` requires `Active`).

**I.11 Card checkout routes & webhooks (v0.6.54).** Extends I.10. *Price changes (v0.6.56):* `ClassifyUnlimitedInvoice` accepts only `UnlimitedMonthlyCentsPerSeat` / `UnlimitedAnnualCentsPerSeat` x seats, so a deploy that changes `UnlimitedPriceCredits` must happen while no live card subscription is on the old Stripe Price (migrate or cancel them first); otherwise their renewals fail with `ErrUnlimitedInvoiceAmount` and need operator review. Create the new Stripe Prices and point `unlimited_*_price_id` at them in the same restart as the binary: until both match, `checkUnlimitedPrice` returns `ErrUnlimitedCardUnavailable` (fail closed). A Checkout Session opened on the old binary and paid after the deploy is refunded and canceled. Rolling back to a binary with the earlier price sells balance periods at the earlier price again.
- *Prices.* Card prices derive from `UnlimitedPriceCredits`: monthly cents per seat = `UnlimitedPriceCredits / 10_000`, annual = `UnlimitedAnnualMonthsBilled x` monthly. `prepaid.stripe.unlimited_monthly_price_id`, `unlimited_annual_price_id` and `unlimited_trial_fee_price_id` (`^price_[A-Za-z0-9]{1,200}$`, optional) name the Stripe Prices; each is retrieved and checked against the code amount, `usd`, interval (`month`/`year`, count 1) and licensed per-unit billing before a session is created (cached 10 min). A mismatch or a missing ID returns `503 plan_checkout_unavailable`. Stripe calls pin `Stripe-Version: 2024-06-20`. The IDs are read at start-up, not on SIGHUP.
- *Checkout.* `POST /internal/plans/unlimited/checkout` `{mode: trial|monthly|annual, seats: 1..2 (default 1; trial 1 only), src?, success_url?, cancel_url?}` returns `200 {checkout_url, session_id, mode, seats}`. Redirect URLs must be `https://malibu.tech/...` (no port, userinfo, fragment, backslash, whitespace or `//` path; `<= 512` bytes); omitted URLs default to `/console/balance/?plan=unlimited&checkout=success|cancel`. Precheck (no Stripe call on failure): `400 invalid_mode|invalid_seats|invalid_attribution|invalid_redirect_url`, `503 plan_sales_closed`, `503 plan_checkout_unavailable` while `unlimited_plan.revocation_enabled` is false (a refund or dispute could not end the period), `409 mode_unavailable` (trial/annual gate off), `409 trial_already_used` (account fingerprint row, a granted trial invoice, a live `mode=trial` subscription, or the account's Stripe customer in `unlimited_trial_fingerprints`; a trial refused at payment and refunded does not count, and `/me` `trial_eligible` uses the same test), `409 plan_already_active` (live card subscription or live balance period), `409 plan_sold_out`, `403 stripe_account_frozen`. The session is `mode=subscription`, card-only (`payment_method_types[0]=card`, `payment_method_collection=always`), reuses the account's Stripe customer, carries `account_id`, `malibu_product=unlimited`, `mode`, `src` and referral metadata on the session and the subscription, states the renewal amount in `custom_text`, and expires 35 minutes after creation. Trial = `subscription_data[trial_period_days]=1` plus the one-time trial fee Price as a second line item. *Sign-in gate (v0.6.61).* Every gateway route that buys the Unlimited Plan (`POST /v1/plans/unlimited/checkout`, `/v1/plans/unlimited/activate`, and `/v1/plans/subscribe` with `tier` equal to `unlimited`, trimmed and case-insensitive) refuses keyless `prepaid_…` and instant-signup `acct_inst_…` accounts that have no GitHub, Google, `evm` or `solana` identity with `403 permission_error unlimited_sign_in_required` before calling the coordinator (a lost key would leave a paid plan nobody can reach); an identity read error, or a store that cannot read identities, is `503 plans_unavailable` (fail closed). Other plan tiers, other plan routes and keyless PAYG are unchanged. *Buyer email.* On checkout only, the gateway sends the account's deliverable GitHub (else Google) email as `X-MacProvider-Buyer-Email` on its own upstream request (a client copy is stripped at ingress); the coordinator ignores a missing, repeated or malformed value. The Stripe Customer is still created with idempotency key `customer:<account>` and no email (the card top-up path shares that key); after the bind, the email is set on the bound customer only when it has none, within 3 s, best effort (never overwrites, never blocks checkout).
- *Manage.* `POST .../cancel` reads the subscription from Stripe; Stripe's status decides, not the ledger's (`404 plan_not_found` without a live card subscription). It sets `cancel_at_period_end` on a `trialing` or `active` subscription, so the paid period or trial runs out. Some subscriptions are ended at once instead (`DELETE`, no proration or final invoice): any in status `past_due`, `unpaid`, `incomplete` or `paused`, and any `active` one whose latest invoice is the current period's renewal (`subscription_cycle`, recurring line starting at `current_period_start`), still `draft` or `open`, with `amount_due > 0` and nothing paid. In those cases no paid period remains, and `cancel_at_period_end` would leave Stripe collecting the unpaid invoice. When the `cancel_at_period_end` write returns one of those statuses, the subscription is ended at once too. After ending it, every `open` invoice of the subscription with `collection_method=charge_automatically`, `paid=false` and `amount_paid=0` is voided; one an operator collects by hand (`send_invoice`) is left alone. Stripe leaves a finalized invoice open after ending its subscription, and voiding ends its collection. Paid invoices are never touched. A partly paid open invoice, a list or void Stripe definitively refuses (a 4xx other than 401, 403, 408, 409 or 429), and open invoices beyond 10 pages of 20 are left open and logged at Error; Stripe may still retry them, so an operator voids them by hand. The ledger row moves to `canceled` (with `canceled_at_ms`) and a `console.cancel_requested` event is recorded only after the voiding succeeds. So when a call fails part way with an error worth retrying, it returns that error, and repeating it voids what is left. A subscription Stripe has already ended is handled the same way. `POST .../resume` clears it while Stripe reports the subscription `active` or `trialing`, so it renews again; it charges nothing itself, repeating it is a no-op, and it returns the same summary as `cancel`. It is refused with `404 plan_not_found` without a live card subscription, `409 plan_not_resumable` in any other Stripe status, when Stripe holds a cancel date other than the period end, or when the plan was revoked meanwhile, and `403` while the account may not pay by card (`card_payments_disabled`) or is frozen, disputed or owes a clawback (`stripe_account_frozen`). Cancel and resume run one at a time per account. A failure after the Stripe write turns renewal off again; if that fails too, the subscription webhook applies Stripe's state and ends a revoked plan. An operator who decides not to renew a plan uses the non-renewal route (§2.1j), which resume answers with `403 plan_not_renewed`. Deploy the coordinator and Gateway before a Console that calls it. `POST .../seats {seats: 1..2}` returns `{seats_status: applied|pending_payment|scheduled|unchanged, plans}`: an increase uses `proration_behavior=always_invoice` with `payment_behavior=pending_if_incomplete`; a decrease uses `proration_behavior=none` and takes effect at the next invoice; refused in trial (`409 seats_unavailable_in_trial`). `POST .../portal {return_url?}` returns `{portal_url}` (`404 billing_portal_unavailable` without a customer). The session always names `prepaid.stripe.unlimited_portal_configuration_id` (`^bpc_[A-Za-z0-9]{1,200}$`), a configuration that allows payment-method updates, invoices and cancel at period end with subscription updates off; unset returns `503 plan_checkout_unavailable`. `POST .../activate {seats}` is the balance purchase (same as `subscribe` with `tier=unlimited`). Stripe errors map to `502 stripe_upstream_error`. The Gateway proxies all six at 10 requests/min per account.
- *Webhooks.* Every event re-fetches its object. `invoice.paid` is idempotent on the invoice ID, refunds and disputes on `prepaid_stripe_events`, and subscription events re-sync current Stripe state. `invoice.paid` for an Unlimited subscription mints through `MintUnlimitedSubscriptionInvoice` (I.10); a `subscription_update` invoice whose quantity rises mints through `MintUnlimitedSeatInvoice`: one sibling `plan_fee_charges` row per live window (same start/end, `agents` = new seats, key `stripe:<invoice>:seat:<i>`), priced at most the added seats' full price. A subscription's first invoice is stored with `charge_id=0` when it is past `max_active_subscribers`, `sales_enabled` is false or `revocation_enabled` is false (a session opened before the change); renewals need none of them. A first or seat invoice that can never mint (amount matching no plan price, a trial without a card fingerprint, non-USD, more than one page of lines, or no single recurring line) is stored with `charge_id=0`, refunded and answered `200`; a first invoice's subscription is also ended in Stripe. An invoice already granted by an earlier delivery is never refunded on that path. An invoice whose charge was refunded (any amount) or disputed before the ledger saw it is stored with `charge_id=0`, never granted and not refunded again; when it is the subscription's latest invoice (and not a seat invoice), its subscription is ended in Stripe. A renewal (`billing_reason=subscription_cycle`, or any invoice other than a first or seat invoice) that cannot mint is never refunded or canceled automatically: it is answered `503` and logged for operator review, since it points at drift on the operator side (for example a changed `UnlimitedPriceCredits` while subscriptions are still on the old Stripe Price, or tax or discounts turned on). A price change therefore moves existing subscriptions to the new Stripe Price before the new code price ships. `invoice.created` for a renewal (`billing_reason=subscription_cycle`; monthly, annual, or the first one after a trial) of an Unlimited subscription that Stripe does not show set to cancel at period end, a USD invoice with one page of lines whose recurring line's period starts where the subscription's current period starts (its `current_period_start` while Stripe shows it `active`, or its `trial_end` while it is still `trialing` when the event is read; `past_due`, `unpaid`, `incomplete`, `paused` and `canceled` subscriptions are left to Stripe, as is a subscription Stripe has not yet moved into the new period), that Stripe would charge itself (`collection_method=charge_automatically` on the subscription and the invoice, `pause_collection` unset, `auto_advance` on), and a ledger row that is found, on the same account and not `canceled`, is finalized at once with `auto_advance=true` while it is a `draft` (Stripe would otherwise leave it in draft for about an hour), then paid once (`POST /v1/invoices/{id}/pay`, off-session, default payment method) while it is `open`, unpaid, with `amount_due > 0` and `attempt_count = 0`. Both calls use per-invoice idempotency keys (`unlim-finalize:<invoice>`, `unlim-pay:<invoice>`; Stripe replays the first result, errors included, for 24 h), so duplicate deliveries make no second attempt; it is one try, and after any failure Stripe charges the invoice on its own schedule; a decline leaves the invoice open for Stripe's retries and `invoice.payment_failed`. Nothing is minted there: the period is granted only by that invoice's `invoice.paid`, exactly once. Every Unlimited `invoice.created` answers `200`, errors included, and the calls share a 6 s budget, because Stripe holds back automatic finalization of every invoice (up to 72 h) while `invoice.created` deliveries fail or time out; for the same reason the gateway answers `invoice.created` that carries a well-formed `Stripe-Signature` with a timestamp within 5 minutes (a shape check; the gateway holds no webhook secret and acts on nothing in the body) with `200 {"received":true,"deferred":true}` when the coordinator call fails, returns a non-`400` error or takes longer than 10 s (every other event still gets `503`). Subscribing to `invoice.created` puts webhook availability in Stripe's finalization path, so failed `invoice.created` deliveries are worth alerting on. Other `invoice.created` events (first invoices, seat invoices, renewals that fail those checks, non-Unlimited invoices) change nothing. Every subscription event also checks the subscription's `latest_invoice`: when it is paid and missing from the ledger, it is applied as if its `invoice.paid` had arrived; if that fails, the subscription event still answers `200` and the invoice's own retries carry it. An invoice stored with `charge_id=0` is refunded in Stripe (idempotency key per invoice; already-refunded is success) and its subscription is canceled when the ledger shows it canceled. A second live subscription for an account is canceled in Stripe. `customer.subscription.*` syncs status, period end and `cancel_at_period_end`. A subscription set to cancel at period end that Stripe shows `past_due`, `unpaid`, `incomplete` or `paused` is ended at once and synced, whether the cancel came from the Console, the Billing Portal or an operator. Every subscription event for an ended Unlimited subscription (however it ended: Console, dunning, Dashboard, revocation, or a duplicate) voids its open invoices with nothing paid, as `cancel` does, after the ledger sync and the event record. A failure worth retrying (network, 5xx, 401, 403, 408, 409, 429) answers `503` so Stripe delivers the event again; a definitive refusal is logged for an operator and does not block the event. `charge.refunded`/`charge.dispute.created` for a subscription payment intent use the I.10 revocation and never fall through to PAYG; a refund or dispute of a base period also revokes live seat siblings sharing its window, while a refunded seat invoice revokes only its siblings and leaves the base period and its renewals in place. Any refund amount revokes the whole period (I.10); a won dispute does not restore it. A dispute response carries `account_id` with `revoke_free_tier`, a refund response `account_id` with `recheck_free_tier`, as on the pay-as-you-go path. With `revocation_enabled=false` the handler returns `503` so Stripe retries. Any handler error returns non-2xx.
- *Used trial cards (v0.6.84).* Without the list below, a card that already had a trial is charged and then refunded (I.10). `prepaid.stripe.unlimited_trial_card_list_id` (`^rsl_[A-Za-z0-9]{1,200}$`, optional, read at start-up) names a Stripe Radar value list of item type `card_fingerprint`. A background pass beside the prepaid tick adds each `card_fingerprint` of `unlimited_trial_fingerprints` whose `radar_list_id` is not that list, 50 per pass, and then stores the list ID, so the first passes load the existing cards and a new list is loaded in full. A card already on the list counts as added. After a failure the next pass waits 10 minutes. A card Stripe refuses to list waits 24 hours for that list by itself (`radar_refused_list_id`, `radar_refused_ms`) and holds back no other card. Fingerprints are never logged. The blocking rule lives in Stripe, not in code: it MUST match the list and only the first payment of a subscription (`billing_reason` `subscription_create`) of under $2. The list also holds the cards of trial buyers who became subscribers, so without the `billing_reason` condition the rule would block a small prorated seat increase late in a period. Top-ups, renewals, seat increases and paid plans then keep working with the same card. The list MUST NOT be Stripe's built-in card block list, which refuses every payment. The refund path stays as the fallback. `charge.failed` with `outcome.type=blocked`, currency `usd`, the trial fee as amount and a card that had a trial on another account upserts the account of the charge's Stripe customer in `unlimited_trial_card_refusals` (the newest refusal wins); it does not count toward the pause below, and any other failed charge is handled there. A refusal that cannot be stored is logged and also answered `200`: only the Console notice is lost. `/internal/plans/me` returns `trial_card_refused_utc` for 1 hour after a refusal while `trial_eligible` is true, and also (v0.6.86) while the account's live subscription is an `incomplete` trial whose period started no later than the refusal: that is the refused payment's own subscription, which counts as a used trial until it ends. The trial Checkout text says "One trial per card." and, with the list set, that used cards will be declined. Set-up order: deploy, create the list, set the key and restart, check that the cards were added, turn on the Radar rule, and subscribe the Stripe endpoint to `charge.failed`.
- *Failed card payments (v0.6.85).* The pause of SPEC-052-R008 also covers this checkout: after the precheck, and again once the session exists, a paused account gets `403 card_payments_paused` with the end time in the message, and a session made meanwhile is expired and not returned. A failed `charge.failed` payment counts when its invoice has `billing_reason=subscription_create`; `subscription_cycle`, `subscription_update` and every other reason do not. The first granted invoice of a subscription ends the pause. Cancel, resume, seats, the portal, renewals and buying from the balance do not check it.
- *Status & headers.* `/internal/plans/me` adds `subscription_mode`, `subscription_seats`, `lane` (`fast`|`slow`|`metered`), `daily_reset_utc` (below the daily allowance: when the oldest counted hour bucket leaves the rolling 24h window; at or over it: when enough buckets leave for usage to fall back under the allowance) and optional `daily_reset_rolloff_units` (v0.6.102: weighted units leaving the rolling 24h window by `daily_reset_utc`, assuming no new usage; omitted when zero or when `daily_reset_utc` is empty). Routed admit returns `unlimited_lane` and `unlimited_daily_reset_ms`; the Gateway copies them onto covered responses as `X-Malibu-Priority: fast|slow` and `X-Malibu-Daily-Reset-At` (RFC 3339 UTC), sets `X-Malibu-Priority: slow` on a paced `429`, removes both on other traffic and when the admit carries no lane (an older Coordinator or an admit replay), and exposes both via CORS.
- *Ad conversions (v0.6.76).* Checkout (`POST /internal/plans/unlimited/checkout`) accepts optional `attribution` and persists one row per `checkout_session_id` in `ad_checkout_attributions` (including `client_ip` from `X-MacProvider-Buyer-IP` and `User-Agent`, validated with `webhook.PublicAddr`, unmapped IPv4-mapped IPv6, no zone suffix; all tracking IDs, `email_sha256`, `user_agent`, and `client_ip` are cleared when `marketing_consent` is false, and explicit withdrawal clears them on conflict). `checkout.session.completed` binds the exact `stripe_subscription_id` and backfills any already-granted latest invoice that is paid, non-canceled, and not refunded/disputed. `invoice.paid` enqueues Meta CAPI (`StartTrial` for initial trial, `Purchase` otherwise, including consented `client_ip_address` from checkout), Reddit CAPI (`SignUp`/`Purchase`), and Google Data Manager API v1 (`POST /v1/events:ingest` with DMA consent signals `CONSENT_GRANTED`/`CONSENT_DENIED`, optional `google_login_customer_id` and `x-goog-user-project`, no `developer-token`) only for exact subscription-bound rows with `marketing_consent=1` and `billing_reason` in `{"subscription_create", "subscription_cycle"}`, strictly after grant, subscription sync, and cancel enforcement commit; transient outbox errors return `503` for idempotent Stripe replay. When `google_paid_after_trial_action_id` is configured, post-trial `subscription_cycle` events (`mode=trial`) emit only for the subscription's first granted, unrevoked, non-trial/non-seat invoice (`IsFirstPaidPostTrialInvoice`, ordered by `period_start_ms`, `charge_id`, `rowid`, with a `±7d` `trial_end` guard against out-of-order Month-2+ delivery), keyed by `google:paid_after_trial:<subscription_id>` with the Stripe invoice ID as `transactionId`, and never fall through to `google_paid_action_id`. `EnqueueAdConversionEvents` atomically skips canceled subscriptions and revoked charges inside `BEGIN IMMEDIATE`, `enforceUnlimitedCancel` propagates ledger cancellation to `handleUnlimitedInvoicePaid`, and `charge.refunded`/`charge.dispute.created` cancel unsent outbox rows and scrub payloads to `{}`. Delivery runs asynchronously via `conversions.Dispatcher` only when `prepaid.conversions` credentials are configured; legacy Google Ads v18 outbox rows (`{"conversions":[...]}`) are refused retryably (`google_legacy_payload_format`) rather than sent to Data Manager. *Cutover:* drain pending Google rows in `ad_conversion_outbox` and remove any explicit legacy `googleads.googleapis.com` `google_api_base_url` override before deploying (startup rejects `googleads.googleapis.com`). Stop Google dispatch on pre-v0.6.76 colors or complete full cutover before allowing v0.6.76+ colors to enqueue Data Manager v1 rows, and do not roll back to a pre-v0.6.76 color while unsent Data Manager v1 rows remain in `ad_conversion_outbox` (an older color would POST them to legacy `uploadClickConversions` and permanently dead-letter them on HTTP 400). `enforceUnlimitedCancel` propagates ledger cancellation to both `handleUnlimitedInvoicePaid` and `enqueueBoundLatestInvoiceConversions`. `google_validate_only: true` is applied at dispatch time and marks dry-run HTTP 200 responses as `sent`, so use it only for non-production verification.
- *Rollout.* Older Coordinator colours answer `invoice.paid` and `customer.subscription.*` with `200 ignored`, so a card invoice they receive would be charged without a grant. Set the `unlimited_*_price_id` keys in no colour until every Coordinator colour runs v0.6.54 or later, subscribe the Stripe endpoint to `invoice.paid`, `invoice.payment_failed` and `customer.subscription.created|updated|deleted` first (and to `invoice.created` once every colour runs v0.6.63 or later; a colour before v0.6.63 answers it `200 ignored`, and v0.6.63 charges only the first renewal after a trial early; both leave every other invoice on Stripe's schedule. v0.6.63 lacks the collection checks, so while any colour runs it, do not pause payment collection on a trial subscription or switch one to emailed invoices), turn on `revocation_enabled` before card sales, and do not roll back below v0.6.54 once `unlimited_subscriptions` has rows. If a colour that predates v0.6.54 did receive card events, resend the dropped `invoice.paid` events from Stripe; a later subscription event that reaches a current colour may also apply the subscription's latest paid invoice.

**I.12 Slow-lane token bucket (v0.6.62).** Extends I.9; with `slow_lane_burst_units = 0` (the default) every I.9 rule applies unchanged and the hold's `unlimited_provisional_units` is `0`.
- *Config (`unlimited_plan.*`, SIGHUP, per seat, x agents except the provisional clamps and the reported wait).* `slow_lane_burst_units` in `[0, 1e12]` (B, default `0`); `slow_lane_inflight_per_seat` in `[1, 5]` (default `1`; above `1` requires `B > 0`; the Gateway runs at most 5 Unlimited requests per seat since I.9 v0.6.92 (#601), 2 before; set a value above `2` only after every Coordinator colour runs v0.6.100 and every Gateway has 5 slots per seat, and back to at most `2` before rolling a Coordinator back; a higher value leaves fewer spare gateway slots in the slow lane, where the I.17 busy-slots overflow applies only with `slow_lane_overflow` since v0.6.101); `slow_lane_provisional_min_units` in `[1, max]` (default `4_000`) and `slow_lane_provisional_max_units` at most `1e12` (default `150_000`); `slow_lane_max_reported_wait_s` in `[1, 3_600]` (default `3_600`, also applied to the I.9 clock's reported wait).
- *State.* `unlimited_pace` gains `balance_units INTEGER NOT NULL DEFAULT 0` (negative = carried debt), `updated_ms INTEGER NOT NULL DEFAULT 0`, `ewma_units INTEGER NOT NULL DEFAULT 0 CHECK(ewma_units >= 0)` and `mirror_next_ms INTEGER NOT NULL DEFAULT 0` (the `next_admit_ms` the bucket last wrote); `routed_holds` gains `unlimited_provisional_units INTEGER NOT NULL DEFAULT 0 CHECK(unlimited_provisional_units >= 0)`. With `r = slowLaneRate(over)` (I.9) the balance at `t` is `min(B, balance + floor((t - updated_ms) x r / 3_600_000))` (`B` when `updated_ms = 0`: no row yet, or one written by the I.9 clock), less `floor((next_admit_ms - max(mirror_next_ms, t)) x r / 3_600_000)` when `next_admit_ms` is past both: clock debt another writer added past the bucket's own mirror (the I.9 clock before the switch, a binary without the bucket, or a period with `B = 0`) is never forgiven, and the next close folds it into the balance; the bucket's own mirror never binds, even after the pace changes. All arithmetic saturates.
- *Admit (inside the I.9 transaction, after the period/slot checks).* `provisional = clamp(ewma_units, min, max)`, stored on the hold. Below the daily allowance: admit at full speed unless `open_count > 0` and `sum(open provisional) + provisional > allowance - daily_units` (then `429 plan_slow_lane_paced`, `retry_after_ms = 2_000`). Past it: `open_count >= inflight_per_seat x agents` -> `retry_after_ms = 2_000`; else with `avail = balance(now) - sum(open provisional)`, admit when `avail > 0`; when `balance(now) > 0` but `avail <= 0` -> `retry_after_ms = 2_000`; else `retry_after_ms = min(ceil((1 - balance(now)) x 3_600_000 / r), slow_lane_max_reported_wait_s x 1000)`. The cap changes only the reported wait.
- *Close (CloseRoutedHold / the reaper's BEGIN IMMEDIATE transaction, for every covered close with units > 0).* Refill to `max(effective_ms, updated_ms)`, then `balance -= min(units, over)` when `over > 0` (no lower floor, no forgiveness), `ewma_units = units` when it was `0`, else `floor((3 x ewma_units + units) / 4)`, `updated_ms` = that time, and `next_admit_ms` = `mirror_next_ms` = when the balance is next positive (that time when it already is). Compat floor `12` is recorded as for I.9 (the same floor the I.9 clock records, below the current contract, so it never blocks a rollback). The provisional charge is never subtracted from the balance, so closing or reaping the hold releases it.
- *Bound.* Covered units charged to the bucket over any span `T` are at most `B + r x T` plus the requests open when the balance last turned negative: at most `inflight_per_seat x agents` admitted in the slow lane, or at the daily boundary up to the `10 x agents` hard ceiling admitted at full speed (bounded by their provisional charges against the remaining allowance). (With `inflight_per_seat = 5` that is up to `5 x agents` whole requests, whatever their provisional charges.) That overshoot is carried debt, repaid before the next slow-lane admit, so sustained slow-lane throughput equals `r`.
- *Compatibility.* No compat floor: a binary without the bucket reads and writes `next_admit_ms`, which the bucket keeps current, so it paces the same account one request at a time with the debt intact, and the debt it adds past `mirror_next_ms` is subtracted from the balance as above (while such a writer is active the subtracted remainder and the bucket's own refill run in parallel, so that debt is repaid up to about twice as fast, at most `B` sooner). It ignores provisional charges and the in-flight limit, so set `slow_lane_burst_units` and `slow_lane_inflight_per_seat` only after every Coordinator colour runs this version, and set them back to `0` and `1` on every colour before rolling any colour back. With `B = 0` again the I.9 clock resumes from the mirrored `next_admit_ms`, which can be more than the 1 h reported wait ahead: the debt is still not forgiven, so clients may be refused past their `Retry-After`.
- *Status and gateway.* `/internal/plans/me` `next_admit_utc` is when the slow lane next admits (balance positive and, with I.13, deferred debt within its limit; it does not count open requests' provisional charges or the in-flight limit, so an admit may still get the 2 s busy wait). On a paced `429` the Gateway sets `Retry-After = min(ceil(wait / 1 s), 60)`, `X-Should-Retry: true` (the request was never admitted, so a retry is always safe) and `X-Malibu-Next-Admit-At` (RFC 3339 UTC, now + the full wait rounded up to the second) on `/v1/chat/completions`, `/v1/messages`, `/v1/responses` and the EHBP lane (v0.6.65). Why 60: Claude Code (behind a custom base URL) stops at once on a `Retry-After` above 60 s and otherwise retries up to 10 times; the official OpenAI Node SDK honours `Retry-After` only up to 60 s (above it, its own 0.5-8 s backoff) and the OpenAI Python SDK stops retrying above 120 s; the Anthropic Python and Node SDKs honour any value. All four read `X-Should-Retry` (`true` retries a `429`) and default to 2 retries and a 10 min request timeout. None of them is sent `retry-after-ms`, which they would prefer over `Retry-After`. The Gateway holds a paced request (not on the EHBP lane, nor with `X-Wait-For-Slot: false`, nor on spillover or a non-final models-fallback candidate) until the hold has passed since the request arrived. The hold is `router_backend.unlimited_pace_max_wait_s` (default `210`, in `[0, 240]`, `0` = default, restart-only), cut to `290 s - modelSlotWait - min(FirstTokenTimeout, 60 s)` so that the hold, the Unlimited slot wait and a 60 s first-byte allowance after it typically still give response headers within the 5 min idle timeout (a large prompt's prefill allowance can exceed 60 s; 210 s with the defaults; a longer first-token timeout is a give-up bound and does not shorten the hold further). Time in the routed slot queue before the first admit counts against the hold. While holding, the Gateway re-admits after each coordinator wait, and when a wait runs past the hold it sleeps to the hold's end and admits once more before answering `429`, so each client attempt covers a whole hold. A client whose own request timeout is shorter than the hold sends `X-Wait-For-Slot: false` to get the `429` at once (still `Retry-After <= 60` and `X-Should-Retry: true`). Past `unlimitedMaxPaceWaitersPerAccount = 4` held paced requests per account a paced request gets the `429` at once. `router_backend` is decoded strictly, so a Gateway binary without this key refuses a config that sets it: remove the key before rolling the Gateway back (the default needs no key). The paced request holds no coordinator hold and no general routed lease while it waits.

**I.13 Deferred-debt spreading (v0.6.65).** Extends I.12; off with `slow_lane_close_debit_cap_s = 0` (the default), where every I.12 rule applies unchanged and `deferred_units` stays `0`.
- *Config (`unlimited_plan.*`, SIGHUP).* `slow_lane_close_debit_cap_s` in `[0, 240]` (S, default `0`; above `0` needs `B > 0`; set it at or under the Gateway's effective hold above, `210` with the defaults); `slow_lane_deferred_max_units` in `[0, 1e12]` per seat (D_max, `0` = default `400_000`), x agents.
- *State.* `unlimited_pace` gains `deferred_units INTEGER NOT NULL DEFAULT 0 CHECK(deferred_units >= 0)` (d). With refill `R = floor(dt x r / 3_600_000)` over a span: `d` above `D_max x agents` (when nothing is admitted anyway) takes the whole refill first; then, while `d > 0`, the balance gets `floor(R / 2)` and `d` is repaid by the rest; once `d` reaches `0` within the span the rest of `R` goes to the balance; the balance is capped at `B` and refill past `B` repays `d`. So `balance - d` moves exactly as the I.12 balance would, and no refill is lost while any debt is owed. With S = 0 any `d` left from before is folded into the balance (`balance -= d`, `d = 0`) at read and written back at the next close: never forgiven.
- *Close.* As I.12, except the paced units `p = min(units, over)` are split: with `C = max(floor(S x 1000 x floor(r / 2) / 3_600_000) - 1, 0)`, `debit = min(p, max(balance + C, 0))` comes out of the balance and `p - debit` is added to `d`; a balance below `-C` (the pace fell since another close drew it, debt from before S was turned on, or debt folded in from the clock) moves its excess into `d` as well, both when the bucket is read and at each close. The balance is never below `-C`, so the balance is positive again within S seconds (at half rate) of the close that drew it. `next_admit_ms` = `mirror_next_ms` = when the balance is positive and `d = 0` (everything repaid), so a reader that paces with the I.9 clock from `next_admit_ms` keeps the whole debt.
- *Admit.* As I.12 past the allowance (the in-flight limit first), except that the I.12 `avail` check is replaced: admit when `balance(now) > 0`, `d <= D_max x agents` and `d + sum(open provisional) <= D_max x agents`; when the first two hold but open provisional charges do not fit, `retry_after_ms = 2_000`; otherwise `retry_after_ms` is the first time both the balance is positive and `d` is within the limit (computed exactly by bisection over the refill rule), capped at `slow_lane_max_reported_wait_s`. (Restated in v0.6.100 to match the code since v0.6.72.)
- *Bound.* Covered units charged over any span `T` are at most `B + r x T` plus the I.12 open-request overshoot plus the outstanding `d`, which is at most `D_max x agents` plus the units of the requests open when it last passed the limit. Every unit of refill goes to the balance or to `d`, so sustained slow-lane throughput still equals `r` (`balance - d` moves exactly as the I.12 balance); spreading changes only when a large request's debt is paid (over the following requests, at half rate), never how much.
- *Compatibility.* No compat floor. A binary without I.13 reads and writes every other column and never touches `deferred_units`: while it serves, the deferred debt is not applied (accounts are paced on the balance alone, a bounded leniency of at most the outstanding `d`), and it is applied again, unreduced except by refill, when a binary with I.13 runs. Turn S on only after every Coordinator colour runs this version; set S back to `0` before rolling a colour back. S = 0 folds `d` into the balance at each account's next read and writes it at its next close, so an account with no close in between keeps `d` in its row, which an older binary does not apply (the bounded leniency above) until a binary with I.13 runs again.

**I.13a Debt taper and early warning (v0.6.108).** Extends I.13; applies only while I.13 is on (`S > 0`). `slow_lane_taper_mid_pct = 0` turns off the bands, the cap ramp and the admit check below (admission is then exactly I.13); the early-warning reporting depends only on W.
- *Config (`unlimited_plan.*`, SIGHUP).* `slow_lane_taper_mid_pct` M in `[0, 99]` (default `33`, `0` = taper off); `slow_lane_taper_high_pct` H in `[M + 1, 100]` (default `66`); `slow_lane_taper_mid_inflight_per_seat` in `[0, 5]` (`0` = default `2`); `slow_lane_close_debit_cap_max_s` S_max in `[0, 240]` (default `75`; no ramp when not above S; keep it under the Gateway's effective slow-lane hold, `210` with the defaults); `slow_lane_debt_warning_pct` W in `[0, 100]` (default `65`, `0` = off). A binary without I.13a ignores these keys.
- *Bands.* With `D = D_max x agents` and `x = d / D`: the in-flight limit of I.12 becomes `inflight_per_seat x agents` below M, `min(mid_inflight_per_seat x agents, inflight_per_seat x agents)` from M, and `min(agents, inflight_per_seat x agents)` from H. The close cap of I.13 becomes `S(d) = S` up to M and `S + (S_max - S) x (x - M) / (100% - M)` above it, `S_max` from the ceiling up (x is taken in whole basis points, rounded down, and `S(d)` in whole milliseconds, rounded down), so `C = max(floor(S(d) x 1000 x floor(r / 2) / 3_600_000) - 1, 0)` is read with the `d` of the bucket at that moment (at a close, before its paced units are added). The balance is never below `-C`, so each wait drawn from the balance still ends within `S(d) <= S_max` seconds. The ramp must be shallow: with the start pace `r_0`, the effective `S_max` is capped (never refused, so an upgrade cannot fail on it) so that `(S_max - S) x 1000 < D_max x (100% - M) x 3_600_000 / r_0` ms (per seat), i.e. while `d` is repaid the cap shrinks by less than half of what the balance refills.
- *Admit.* As I.13 past the allowance, with the in-flight limit at the current band, except that the `d + sum(open provisional) <= D` check becomes: `d + max(sum(open provisional) + min(provisional, D) - max(balance(now) + C_0, 0), 0) <= D`, with `C_0` the cap at `S` (`d = 0`): what the open requests and this one would defer at their closes fits under the ceiling. When the balance is positive and `d <= D` but this fails: with open provisional charges, `retry_after_ms = 2_000`; with none, `retry_after_ms` is the first time the balance is positive, `d <= D` and the check holds (by bisection over the refill rule; the check only gets easier as time passes), capped at `slow_lane_max_reported_wait_s`. The same combined time is reported when the balance is not positive or `d > D` and nothing is open, so a client is not refused again for headroom right after its wait. An account with no debt and nothing open always fits. Because the check subtracts what the balance can still take, it can admit where the I.13 check `d + sum(open provisional) <= D` refuses (e.g. balance `100_000`, `d = 260_000`, `D = 400_000`, open provisional `150_000`, incoming `4_000`); it also refuses where I.13 admits. Bands limit new admits only: closes of requests admitted in a lower band can move `d` past a band without an admit in between.
- *Early warning.* `/internal/plans/me`, in the slow lane with I.13 on: `slow_lane_deferred_units` (`d` now, omitted when `0`), `slow_lane_deferred_max_units` (`D`; its presence means the fields are reported), `slow_lane_debt_pct` (`floor(100 x d / D)`, `>= 100` when `d >= D`, at most `1000`), `slow_lane_debt_warning` (`x >= W`, when W > 0) and `slow_lane_inflight_limit` (the band's in-flight limit). A slow-lane admit returns `unlimited_debt_pct` and `unlimited_debt_warning` (same values at admit), and the Gateway sets `X-Malibu-Slow-Lane-Debt: <pct>` (CORS-exposed) only on a slow-lane plan admit with the warning set, clearing it on every other admit (not on the EHBP lane, which sets no lane headers). Read-only: the warning changes no admit.
- *Bound.* Every unit of refill still goes to the balance or to `d` (`balance - d` moves exactly as the I.12 balance), so sustained throughput equals `r` and nothing is forgiven. Admission differs from I.13 in both directions (above), but the admit check keeps `d` within `D` plus what open requests settle beyond their provisional charges plus this admit's provisional charge beyond `D` (counted at most `D`); the larger cap adds at most `C(S_max) - C(S)` units to what the balance may owe. So the I.13 bound holds with `C` read at `S_max`.
- *PAYG overflow (I.17).* Taper refusals use the existing reasons (`slow_lane_inflight`, `slow_lane_provisional`, `slow_lane_bucket`), so for an account with `slow_lane_overflow = 1` more slow-lane requests go to PAYG from the mid band on (e.g. 3 of 5 streams per seat); accounts without it are unaffected.
- *Lowering D_max.* An account whose `d` is above a new, lower `D` keeps all of it: it is admitted nothing until `d - D` is repaid (that excess takes the whole refill, so at pace `r` it takes `(d - D) / r`; `2.4M` at `200_000/h` is 12 h), then one stream per agent once there is room. So: deploy I.13a with `D_max` unchanged (the taper bands follow it); lower `D_max` only after every Coordinator colour runs I.13a, and never below the largest current `d / agents`; step it down as debt drains; restore it before rolling a colour back. A seat reduction shrinks `D` the same way and can leave an account above it, with the same drain.
- *Compatibility.* No schema change, no compat floor. A Coordinator without I.13a ignores the new keys and admits as I.13. While colours are mixed, an older colour ignores the taper, and a balance a newer colour left below the older colour's `-C` (up to `C(S_max) - C(S)` units) is moved into `d` by the older colour's clamp: nothing is forgiven, and `d` may pass `D` by at most that much. Rolling back needs no config change other than restoring a lowered `D_max`.

**I.14 Trial-to-paid carryover reset (v0.6.68).** Inside the `BEGIN IMMEDIATE` transaction that grants a non-trial Unlimited period (`MintUnlimitedSubscriptionInvoice` for `monthly`/`annual`, or `SubscribeUnlimitedAgents`), before inserting the new `plan_fee_charges` row(s), look up the account's latest unrevoked trial fee row joined on `i.account_id = p.account_id AND i.charge_id = p.id` (`invoice_kind = 'trial'`, or legacy `invoice_kind = ''` with `amount_cents = 100` and `instr(p.idempotency_key, ':seat:') = 0`). When `period_start_ms > 0`, `trial_start_ms < period_start_ms`, `trial_end_ms > period_start_ms - 25h`, and no prior non-trial `plan_fee_charges` row exists for the account with `period_start_ms >= trial_start_ms` (excluding pre-trial revoked rows with `p.id < trial_charge_id`), delete `unlimited_usage_hourly` rows with `hour_bucket_ms <= floor_hour(period_start_ms)` and delete the account's `unlimited_pace` row. Eager reset runs at grant time only when `now_ms >= period_start_ms` so an active trial is never reset early. When an early conversion invoice is minted with `now_ms < period_start_ms`, the active trial keeps its rolling usage and pacing until `period_start_ms` arrives; once `now_ms >= cur.startMs` while `unlimited_usage` for `(account_id, cur.startMs)` has zero settled requests (`requests == 0`), the first covered paid admission (`admitUnlimitedCheckTx`, inside its `BEGIN IMMEDIATE` transaction) performs the same clear lazily (deleting `unlimited_pace` rows with `updated_ms < cur.startMs`, clearing both trial token-bucket rows and legacy `updated_ms = 0` rows while preserving any row updated at or after `cur.startMs`), and `unlimitedStatusTx` ignores buckets `<= floor_hour(cur.startMs)` read-only (still counting any buckets strictly after `floor_hour(cur.startMs)`). For lazy eligibility, unrevoked sibling rows sharing `cur.startMs` and later annual slices (`period_start_ms > cur.startMs`) are excluded while earlier paid rows and revoked rows at `cur.startMs` still block a second reset. In-flight or stale-reaped holds admitted under a trial period whose `effective_ms = max(admitted_at, closed_at)` lands at or after an unrevoked non-trial Unlimited period's `period_start_ms` still record `unlimited_usage` under the trial period but skip `unlimited_usage_hourly` and `unlimited_pace`. Runs at most once per trial; renewals, seat upgrades, invoice replays, rejected/no-grant invoices, revoked trials, and revoked-first-paid re-purchases leave rolling usage and pace untouched. No schema change and no compat floor.

**I.15 Unlimited `UseBound` fair-use accounting (v0.6.71).** Inside `CloseRoutedHold`, when `hold.UnlimitedApplied` is true and `in.UseBound` is true:
- *Upstream-fault exemption.* If `settle_reason` (trimmed, lowercased) is one of `invalid_provider_response`, `stream_incomplete`, `stream_truncated`, `stream_malformed`, `upstream_read_failed`, or `upstream_parse_failed`, record `(0, 0, 0)` tokens in `routed_billing_charges` and skip `unlimited_usage`, `unlimited_usage_hourly`, and `unlimited_pace` updates (the hold still closes with `gross_credits = 0`, releasing its `unlimited_provisional_units`). Measured closes (`UseBound = false`) pass through unchanged even with `invalid_provider_response`.
- *Observed estimates for non-upstream-fault `UseBound` closes.* Add optional `use_bound_observed` (sent by the gateway only when `UnlimitedApplied` is true, with a one-shot retry stripping `use_bound_observed` on `400 invalid_request_body` in `closeRoutedBillingWithResponse` to preserve zero compat floor against older `DisallowUnknownFields` coordinators; forwarded through `routedbilling/service.go` and journaled as `routed_use_bound_observed`). When `use_bound_observed = true`, clamp caller-supplied `(prompt_tokens, completion_tokens)` to `[0, max_prompt_tokens]` and `[0, max_output_tokens]` with `cached_prompt_tokens = 0`, never falling back to full hold bounds even when both are `0`. When `use_bound_observed = false` (older gateway, `stale_hold_reaped`, or `crash_recovery`), clamp both when both are non-zero, keep completion `0` when only prompt is non-zero, fall back prompt to `max_prompt_tokens` when only completion is non-zero, and fall back to full hold bounds `(max_prompt_tokens, 0, max_output_tokens)` when both are `0`. The exact same `(prompt, 0, completion)` values are persisted in `routed_billing_charges` and passed to `recordUnlimitedUsageWithOptionsTx` so `routed_billing_charges`, `unlimited_usage`, `unlimited_usage_hourly`, `unlimited_pace`, and `explorer/plans_usage.go` stay consistent.
- *EWMA preservation.* `UseBound = true` closes pass `updateEWMA = false` so synthetic/unmeasured token estimates never dilute or inflate `unlimited_pace.ewma_units` (provisional reservations stay driven by measured closes).
- *Gateway estimates and `settle_reason` separation.* The gateway uses close-specific conservative `promptTokenUseBoundCloseWeights` (leaving golden-locked `prompt_token_estimate.go` synced verbatim with the coordinator copy) to compute `promptEst = min(max(ceil(accountingBytes/3), promptTokenClassEstimate(accounting)) + images*visionMediaTokenAllowance (+ excess Vision image bound), promptBound)` (floored at `1` for non-empty bodies when `promptBound > 0`) and `estComp = min(max(ceil(outputBytes/3), ceil(tokenMilli/1000)), effectiveMaxTokens)` using `routedTextMetrics` across delivered content, reasoning, `tool_calls`, `thinking_blocks`, and `reasoning_details` (or `promptTokenClassJSONMilli` over response bytes on `response_byte_cap_exceeded`, short-circuiting when `ceil(len(respBytes)/3) >= effectiveMaxTokens`; `0` before stream output; observed delivered tokens on `stream_output_exceeded`). Billable observed-estimate `UseBound = true` closes (`client_disconnect_after_dispatch`, `client_disconnect_without_usage`, `response_byte_cap_exceeded`, `stream_byte_cap_exceeded`, `stream_output_exceeded`, `completed_without_usage`) set `use_bound_observed = true` when `UnlimitedApplied` is true; `response_byte_cap_exceeded` stays billable even though the buyer receives `502` because the upstream already generated >8 MiB of billed output tokens triggered by the buyer's prompt/`max_tokens` (exempting it as `(0, 0, 0)` would allow unbounded free upstream-burn retries and diverge from non-Unlimited prepaid holds settling at full bounds). Upstream-fault `UseBound = true` closes leave `use_bound_observed = false` and canonicalize dynamic adapter outcomes through `routedUpstreamFaultOutcome`. On `sseErr != nil`, both `responsesAdapter` and `anthropicMessagesAdapter` failure states are checked before `errRoutedDownstreamWrite`; downstream `[DONE]` and adapter `writeErr` failures without an upstream adapter failure close as `client_disconnect_without_usage` (or `client_disconnect_with_usage` when `sawUsage`) without striking the breaker; `errRoutedStreamByteCap` closes as `stream_byte_cap_exceeded` (no breaker strike); `routedMaxResponseBytes` overflow closes as `response_byte_cap_exceeded`; `responsesAdapter` post-terminal upstream data sets `streamOutcome = "invalid_provider_response"` only when `streamOutcome` is empty or `"ok"` (preserving `stream_output_exceeded`); `anthropicMessagesAdapter.streamOutcome` is preserved (checking `!= "ok"` on both `sseErr != nil` and `cleanEOF == true` branches); and `!cleanEOF` with `r.Context().Err() != nil` closes as `client_disconnect_*`.
- *Non-Unlimited invariance and compatibility.* Allowance, free-access, and non-disconnect/non-upstream-fault prepaid `UseBound = true` closes ignore caller token fields and settle at full `(max_prompt_tokens, 0, max_output_tokens)` and `bound_credits` exactly as before. Since v0.6.107, prepaid non-Unlimited non-free-access `UseBound = true` closes on any of the 6 canonical upstream-fault settle reasons (`invalid_provider_response`, `stream_incomplete`, `stream_truncated`, `stream_malformed`, `upstream_read_failed`, `upstream_parse_failed`, case-insensitive trimmed, regardless of `use_bound_observed`) settle at `(0, 0, 0)` tokens, `0` video units/credits/visual tokens deducted, `0` cache-write tokens, and `gross_credits = 0` (matching Unlimited upstream-fault handling). Since v0.6.104, prepaid non-free-access `UseBound = true` closes with `use_bound_observed = true` (sent by the gateway only on streaming plaintext requests, and on EHBP/TEE pre-response disconnects after request write when the caller sent `X-Malibu-Stream: true`) and `settle_reason` in `{"client_disconnect_without_usage", "client_disconnect_after_dispatch"}` settle at clamped uncached `(prompt_tokens, 0, completion_tokens)` estimated with `promptTokenUpperWeights` on plaintext routes (or `(prompt_bound, 0)` on streaming EHBP/TEE pre-response disconnects after write, with `(0, 0, use_bound = false, "client_disconnect_pre_dispatch")` before write; `gateway` forwards `X-Malibu-EHBP-Require-Stream: 1` only when `X-Malibu-Stream: true` is explicitly set (not on `Accept: text/event-stream` alone), `tee-router` rejects sealed `stream: false` requests with `400 ehbp_stream_required` before calling upstream, and EHBP requests without `X-Malibu-Stream: true` fail closed at full hold bounds; deploy `tee-router` before the gateway so `X-Malibu-EHBP-Require-Stream: 1` is enforced before prompt-bound disconnects are enabled) with long-context prefill tiers, frozen `prompt_cache_write_ppm > 1_000_000` applied across all `prompt_tokens`, and any video hold bound, capped at `bound_credits`, failing closed to full hold bounds when either raw count is negative, both clamped counts are `0`, `prompt_tokens == 0` with `max_prompt_tokens > 0`, or `use_bound_observed = false`. EHBP mid-answer disconnects without usage trailers keep `use_bound = false` with `(prompt_bound, ehbpEstimateCompletionTokensFromCiphertext)`. No schema change and no compat floor.

**I.16 Operator grants (v0.6.93).** Extends I.2, I.3, I.8 and I.10. `POST /admin/plans/unlimited/grant` (provider surface, `Authorization: Bearer <auth.operator_key>`, POST only, body at most 16 KiB, unknown fields refused) takes `{"account_id", "note", "idempotency_key"}`, all required (`note` 1 to 500 characters without control characters, `idempotency_key` 1 to 122 bytes), and gives the account one free period of 30 days and one seat, starting now. It never renews by itself and moves no money.
- *Ledger.* One `BEGIN IMMEDIATE` transaction writes a `plan_fee_charges` row with `event_type = 'subscribe'`, `price_credits = 0`, `agents = 1`, `funding = 'operator_grant'` and the key stored as `grant:<idempotency_key>`, and a `plan_fee_grants(charge_id, account_id, note, created_at_utc)` row (append-only: UPDATE and DELETE abort). `plan_fee_charges` enforces `price_credits = 0` exactly when `funding = 'operator_grant'`. The I.14 trial carryover reset applies.
- *Refusals, in this order.* `409 subscriptions_unavailable` while the account is banned from subscriptions (§2.1k) and `409 plan_not_renewed` while an operator lock covers its Unlimited Plan (§2.1j), both since v0.6.109; `503 revocation_disabled` while `revocation_enabled = false` (a grant must be reversible); `404 account_not_found` when no GitHub, Google or wallet sign-in is recorded for the account (a mistyped ID, or an account whose sign-in has not reached the coordinator yet: the gateway syncs it at OAuth sign-in and on the account's next `GET /v1/plans/me` or `GET /v1/balance`); `409 plan_already_active` with a current or future unrevoked period or a live card subscription; `409 account_blocked` while the account is frozen, has an open Stripe dispute or owes a clawback; `409 plan_sold_out` at `max_active_subscribers`. `sales_enabled` does not apply. A repeated key returns the first period with `replayed: true` (also after it ended or was revoked); with another `note`, or when an Unlimited purchase on the account already used the stored key, it fails with `409 plan_idempotency_conflict`.
- *Same as a paid period.* Entitlement, fair use, the subscriber cap, plan status, balance renewal in the last 7 days (I.3) and the card checkout refusal while a period is live. A card invoice paid during a granted period grants nothing and is refunded, as during a balance period (I.10).
- *Not a purchase.* A granted row never counts as balance spend, sales, a prior purchase for promo codes, or prior funding for referral and partner attribution. It does count as a live plan: the partner funnel's active accounts include it, and the plans-usage export (SPEC-007 §5.16) lists it with `price_credits = 0`.
- *Revocation.* The I.8 route ends a granted period; `restore_credits` returns `0`, and `409 use_stripe_refund` does not apply when only granted periods are revoked. Stripe refunds and disputes do not revoke it.
- *Response.* `200 {"account_id", "charge_id", "period_start_utc", "period_end_utc", "replayed", "unlimited": <unlimited status>}`. Other errors: `401 unauthorized`, `404 not_found`, `405 method_not_allowed`, `400 invalid_json | invalid_account | invalid_request`, `413 request_too_large`, `503 plans_unavailable | plans_grant_failed`.
- *Rollback.* No compat floor is recorded for the grant itself: an older binary reads the row as a live period that adds nothing to the balance. It would count the row as a prior purchase, would let a card payment overlap it, and may answer `409 use_stripe_refund` when it is revoked without `restore_credits`.

**I.17 Busy behavior and PAYG overflow (v0.6.97).** Extends I.7, I.12 and I.13. `unlimited_busy_settings(account_id PRIMARY KEY, busy_behavior IN ('wait','fail_fast','payg_overflow') DEFAULT 'wait', slow_lane_overflow IN (0,1) DEFAULT 0, updated_at)` with `slow_lane_overflow = 1` only when `busy_behavior = 'payg_overflow'`. No row means `wait`, so every existing account keeps today's behavior. *Slow-lane rule (v0.6.101).* Busy-slots overflow follows the lane: in the fast lane `payg_overflow` alone overflows busy slots; in the slow lane busy slots overflow only with `slow_lane_overflow = 1`, the same rule as slow-lane pacing. A refusal is a slow-lane one when it is a slow-lane pacing refusal (`plan_slow_lane_paced`), when the Gateway reports `unlimited_slots_full` for an admit the Coordinator grants in the slow lane, or when the `2 x slots` ceiling refuses a request the slow lane would carry or pace (slow lane on, and the account past its daily allowance or, inside it, in the region where the daily-boundary wait would pace the request, by the same test as the admit: open provisional charges plus this request's above what is left with I.12 bucket admission, open worst cases plus this request's on the clock). With `slow_lane_overflow = 0` such a request MUST NOT be billed PAYG: on `unlimited_slots_full` the slow-lane plan admit stands and the Gateway waits for a slot as under `wait` (bounded, then `429 plan_slots_busy`); at the ceiling the `429 plan_slots_busy` refusal is returned. The Gateway finds its slots full more often with a higher `slow_lane_inflight_per_seat` (I.12, v0.6.100): its count includes open holds, slots taken before admit by concurrent requests and slots not yet freed after a close, and at `5` the slow-lane holds leave no spare slot (with all of them open the in-flight limit refuses first).
- *Routes.* `GET /internal/plans/unlimited/busy-behavior` returns `{"busy_behavior", "slow_lane_overflow", "updated_at"?}`; `PUT` takes `{"busy_behavior", "slow_lane_overflow"?}` (a missing or unknown `busy_behavior`, or `slow_lane_overflow: true` without `payg_overflow`, is `400 invalid_busy_behavior`; malformed JSON or unknown fields `400 invalid_json`; an oversized body `413 request_too_large`) and returns the saved setting. Both take the account from the gateway-set account header (`400` without it), other methods are `405` with `Allow: GET, PUT`, and a store error is `503 plans_unavailable`. The setting can be saved without a live plan and only matters while one covers the request.
- *Header first.* The stored behavior applies only to a request without `X-Wait-For-Slot`; an explicit header (`true` or `false`) always wins. `fail_fast` with no header answers like `X-Wait-For-Slot: false` (busy slots and slow-lane pacing are refused at once). The gateway sends `unlimited_overflow: true` on admit only for a request without the header while it believes the account chose `payg_overflow`, and `unlimited_slots_full: true` when its own Unlimited slots for the account are all taken. The coordinator re-reads the stored setting inside the admit transaction and ignores the flag unless it is `payg_overflow`.
- *Overflow admit.* Inside the admit transaction, when the covered request would be refused with `plan_slots_busy` (open Unlimited holds at the `2 x slots` ceiling, or the gateway's `unlimited_slots_full`) outside the slow lane, or, with `slow_lane_overflow`, with `plan_slow_lane_paced` or with `plan_slots_busy` in the slow lane (slow-lane rule above), the request is admitted instead as an ordinary routed prepaid hold: funding forced to prepaid, `bound_credits > 0`, `unlimited_applied = 0`, `payg_overflow = 1` (a CHECK forbids `payg_overflow = 1` with `unlimited_applied = 1`), never offline-eligible. It goes through the normal PAYG balance and key-budget checks, reserve, idempotency (`request_id` and `hold_id` replays), close and refund, so it is charged once at its real usage. It writes nothing to `unlimited_usage`, `unlimited_usage_hourly` or `unlimited_pace`, and open-hold, fair-use and pacing counts (all `unlimited_applied = 1`) exclude it. The admit answers `billing_mode: "payg_overflow"`.
- *Declined.* When the balance or a key budget cannot cover the overflow, the admit returns the original refusal (`429 plan_slots_busy` or `plan_slow_lane_paced`, same shape) with `overflow_declined: true`, and the gateway answers that `429` at once: an opted-in account whose overflow cannot be funded does not wait for a slot or in the slow lane as a `wait` account would. Busy and paced refusals also carry the stored `busy_behavior`, so a gateway with no cached setting re-admits the same request once with `unlimited_overflow` (a refusal writes no hold). Pace-wait re-admits never ask for overflow, so a held stream is never billed after its headers are sent.
- *Gateway.* For a request without `X-Wait-For-Slot` of an account that chose `payg_overflow`, once the gateway knows the account's setting and seat count (from an earlier admit answer) and the account is entitled on the model, it takes a gateway Unlimited slot without waiting before the admit and sends `unlimited_slots_full: true` when none is free, so a burst never admits more plan requests than there are slots. A request id is admitted once, so a plan hold is never traded for an overflow hold afterwards: with no cached setting (just after a gateway restart) a plan admit with every slot taken waits for a slot as under `wait`. An overflow answer or a declined overflow stops prepaid offline admission for the account until a fresh eligible answer. An overflow response carries `X-Malibu-Billing-Mode: payg_overflow` (exposed to browsers), takes no Unlimited slot, carries no Unlimited traffic class or lane headers, and counts against normal routed concurrency. Waiter caps (2 slot waiters, 4 slow-lane waiters, 10 s slot wait) are unchanged. Activity rows of overflow requests carry `billing_mode: "payg_overflow"` (SPEC-006 §5.5.2).
- *Long-wait email (v0.6.106).* `GET /internal/plans/unlimited/long-waits` (gateway service bearer; `within_minutes` 1 to 1440, default 120; `limit` 1 to 500; `after_id`) lists accounts with a slow-lane refusal whose reported wait was 5 minutes or more in an hourly `unlimited_paced_hourly` bucket that reaches into the window, a current unrevoked period longer than the 24-hour trial, and `slow_lane_overflow` not `1`. Each row is `{"id", "account_id", "last_wait_utc"}` with the current period's id; `last_wait_utc` is the last paced request in a qualifying hour. The gateway polls every 15 minutes with a 24-hour window and emails each account about `payg_overflow` with `slow_lane_overflow`, never more than once in 30 days. A send that fails for a passing reason is tried again while the wait is still listed. `notifications.unlimited_long_wait_tip_disabled` turns it off. An older coordinator does not serve the route and no email is sent.
- *Rollback.* No compat floor. Deploy the coordinator first (an older coordinator answers the new route with `405`). An older coordinator refuses admit bodies with the new fields (`400 invalid_request_body`); the gateway then admits again without them, so the account falls back to `wait`. An older coordinator ignores `unlimited_busy_settings` and `routed_holds.payg_overflow`; a closed overflow hold stays an ordinary charged prepaid hold.

**I.18 One-time wallet payment (v0.6.103).** Extends I.2, I.3 and I.8. Alipay and WeChat Pay have no recurring charge here, so a buyer pays once for one 30-day balance-funded period.
- *Switch.* `unlimited_plan.wallet_enabled` (`false`, SIGHUP) allows new wallet checkouts and turns on the reminder listing. The catalog reports `wallet_enabled` only while `revocation_enabled` is on too, since a refund must be able to end the period. A payment made on a page opened before the switch went off still buys its period.
- *Checkout.* `POST /internal/prepaid/stripe/checkout` accepts `{"plan":"unlimited","wallet":"alipay"|"wechat_pay","seats"?}` (SPEC-052-R008). The Coordinator sets the USD price from the seats (omitted: 1 for a new plan, the current count for a renewal). It refuses before any charge what the purchase would refuse, and `409 balance_owed` when the payment, after settling a clawback the account owes, would not cover the price. Only a Stripe payment settles that debt.
- *Purchase.* The session and its PaymentIntent carry `metadata[activate_plan]=unlimited` and `metadata[plan_seats]`. The event that credits the payment (`CreditStripeDeposit`) buys the period in the same `BEGIN IMMEDIATE` transaction by the I.2 rules, with idempotency key `stripe-period:<payment_intent>`. Buyer keys may not start with `stripe-period:`. Later events of the payment buy nothing, so a refunded payment never spends other money. A business refusal (plan started meanwhile, sold out, sales closed, not enough left) keeps the payment as balance and logs `unlimited_period_not_activated`; a storage error undoes the credit too, answers `503`, and Stripe delivers the event again.
- *After.* A Stripe refund of the payment, of any amount, while its period has not ended revokes that period whatever the unspent balance, and restores exactly the credits refunded so far, which the refund then deducts (v0.6.113). The rest of the fee stays spent: it pays for the usage, is not left as balance and is not owed. Balance-funded periods bought after it are revoked too and return their unused value; earlier ones stay. Once the period is over, because its time ran out or because it was revoked for any reason, a refund of the payment first takes back the value restored by that revocation (none if its time ran out), and only past that gives up the fee kept, so splitting a refund changes nothing and no other balance is taken for the fee. This holds with `revocation_enabled` off too. With `revocation_enabled` off a live period is not revoked: the refund is taken from unspent balance and the rest is owed, as before v0.6.113. A refund fully covered by an open dispute on the payment does not end the period (Alipay and WeChat Pay payments have no disputes). While Coordinators of versions before and after v0.6.113 share the database, issue no Unlimited refunds: the older one applies the older rule for good. A lost dispute acts as for any balance-funded period (I.8). The payment appears in the payment events as `unlimited_invoice` with rail `wallet` and event type `period`; a payment kept as balance appears as a top-up.
- *Reminder.* `GET /internal/plans/unlimited/ending-periods` (gateway service bearer; `within_minutes` 1 to 10080, `limit`, `after_id`) lists balance-funded, unrevoked periods that end within that time, with no later period and no live card subscription. It is empty while sales are closed or the catalog reports no `wallet_enabled`. The gateway sends one email per period and tries again at the next hourly poll when the send fails for a passing reason, or on the next UTC day when the provider refuses further sends.
- *Rollout and rollback.* No schema change and no compat floor. Deploy the gateway, then every Coordinator, then set `wallet_enabled`. To roll back, set it to `false` and wait 35 minutes (the life of a checkout page) before an older Coordinator runs: an older one credits the payment as plain balance.
