-- SPEC-016 §3.3 fallback rule (v0.1.28). From this version a row's
-- rotated_from is always an address that completed its cooling-off.
-- Rows that are still inside a cooling-off when this migration runs
-- were written under the earlier wording, so their rotated_from is
-- cleared once. Such a provider is not selected for payout until the
-- current address matures (at most one cooling-off period); matured
-- rows and their payouts are not affected.
UPDATE provider_payout_addresses
   SET rotated_from = NULL
 WHERE rotated_from IS NOT NULL
   AND pending_until_utc IS NOT NULL
   AND pending_until_utc > strftime('%Y-%m-%dT%H:%M:%SZ', 'now');
