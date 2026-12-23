# Payout pipeline operator runbook (SPEC-016 v0.1.26)

This document is the cutover checklist + day-2 operations
guide for the SPEC-016 USDC-on-Base payout pipeline. Every
section maps to a normative SPEC §; this file is **operational
narrative**, the SPEC body is the source of truth on contract.

> **Read order for first-time deploy.**
>
> 1. §0 Registration-only posture (this doc — #954)
> 2. §1 Hot wallet provisioning + funding (this doc)
> 3. §2 Cap-decision worksheet (this doc, mirrors SPEC §9.3)
> 4. §3 BetterStack synthetic-alert verification (SPEC §9.7
>    prereq item 6 — required BEFORE cutover)
> 5. §4 Cutover sequence (this doc, mirrors SPEC §9 cutover)
> 6. Day-2: §5 key-rotation runbook (SPEC §6.4 steps 1–5)
> 7. Day-2: §6 SPKI pin rotation (when rotating RPC endpoint certificates)
> 8. Day-2: §7 weekly reconciliation (SPEC §7.4 queries A–F)

---

## 0. Registration-only posture (#954 / SPEC-016 v0.1.26)

`payout.enabled: false` no longer means "§3.3 is dark." When
`payout.security.hot_wallet_address` is set to the **final**
production EIP-55 address, the coordinator mounts:

- `GET /providers/{id}/payout-address/challenge`
- `POST /providers/{id}/payout-address`
- `POST /admin/payout/pause-registration` /
  `POST /admin/payout/resume-registration`

and does **not** start the runner, load the signer/KEK, open
RPC clients, or acquire the payout lease. Leave
`hot_wallet_address: ""` to keep §3.3 unmounted.

**Production remediation for Malibu "Open browser wallet" HTTP 404:**
set the real hot-wallet pin in the Pearl overlay while keeping
`payout.enabled: false`, then restart the coordinator. Confirm
journal line `payout registration-only enabled` and that
`/providers/{id}/payout-address/challenge` returns 401 (not 404)
without a bearer. Use the FINAL production address —
registrations stamp `registered_against_hot_wallet` and a later
rotation strands every prior row until re-registration (§6.4 step 5).

**Kill switch while registration-only:** call pause-registration
(operator key). Do **not** rely on flipping `payout.enabled` —
that flag no longer unmounts §3.3 when the hot wallet is set.

**Rotation ordering (§6.4 step 1):** pause-registration FIRST,
THEN flip `payout.enabled: false` / restart. Pause-before-disable.

---

## 1. Hot wallet provisioning + funding (SPEC §9.1 + §6.1)

### 1.1 + 1.2 Generate and encrypt the hot wallet (one vetted tool)

The hot wallet is the secp256k1 keypair that signs payout
transactions. Generate AND encrypt it with the checked-in
`payout-wallet-encrypt` tool, which uses the **exact** AES-256-GCM
format the coordinator decrypts (`LoadLocalFileSigner`), so the file
cannot be format-mismatched into an unloadable (funds-locked) wallet.
The plaintext private key is held only in memory and never written to
disk — there is no `/tmp/payout.key` to shred.

**Run offline on a dedicated, network-isolated machine.** Never paste
a key from a chat client or copy plaintext across the network.

```bash
# 1. Generate a fresh 32-byte KEK (AES-256).
openssl rand -hex 32 > kek.hex        # 64 hex chars

# 2. Build the tool from this repo checkout (offline machine).
#    The Go module root is coordinator/, so build from there.
(cd coordinator && go build -o ../payout-wallet-encrypt ./cmd/payout-wallet-encrypt)

# 3. Generate the wallet, encrypt under the KEK, write the file.
#    Prints ONLY the EIP-55 address (never the private key or KEK).
./payout-wallet-encrypt -kek-file kek.hex -out payout-wallet.hex
# -> hot wallet address (EIP-55): 0x....
#    encrypted wallet written:    payout-wallet.hex (mode 0600, OnDiskHex=true)
```

Record the printed address in `dist/coordinator.yaml`:

```yaml
payout:
  security:
    hot_wallet_address: "0x<EIP-55 from the tool output>"
    encrypted_wallet_path: "/etc/macprovider/payout-wallet.hex"
    encrypted_wallet_on_disk_hex: true   # REQUIRED: the tool writes hex.
    # The config default is false (raw bytes); leaving this unset/false
    # makes LoadLocalFileSigner read the hex file as raw bytes and fail
    # GCM decrypt at startup — payouts blocked after funding.
```

Transfer ONLY `payout-wallet.hex` to the coordinator host (mode 0600,
owned by the service user). Deliver `kek.hex` to the host as a systemd
credential — `LoadCredential=payout-wallet-kek:/path/to/kek.hex` on the
unit (preferred) or, only if LoadCredential is unavailable, the
`MACPROVIDER_PAYOUT_WALLET_KEK` env var. **Back up `payout-wallet.hex`
AND `kek.hex` on separate media (SPEC §9.8) BEFORE destroying the
originals** — losing either permanently locks the funds. Once backups
and the host credential are verified, `shred -u kek.hex` on the offline
machine.

> To re-encrypt an EXISTING raw key (e.g. migrating custody), pass it as
> 64 hex chars in a file: `payout-wallet-encrypt -kek-file kek.hex
> -key-file existing-key.hex -out payout-wallet.hex`.

### 1.2b Prove the deployed wallet loads — BEFORE funding

The coordinator does NOT load the signer while `payout.enabled: false`, so a
wrong `encrypted_wallet_on_disk_hex`, a mismatched KEK, or a corrupted transfer
is otherwise not caught until you flip enabled — AFTER the wallet is already
funded. Run `-verify` on the coordinator host against the EXACT deployed file +
KEK, and confirm it derives the address you are about to fund:

```bash
# On the coordinator host. Point -kek-file at the SAME 32-byte KEK the unit
# loads. $CREDENTIALS_DIRECTORY is only set inside the systemd unit context,
# so in a plain shell use the KEK file you deployed/backed up:
payout-wallet-encrypt -verify \
  -kek-file /root/payout-kek.hex \
  -wallet-file /etc/macprovider/payout-wallet.hex \
  -expect-address 0x<the address from §1.1> \
  -on-disk-hex
# -> OK: wallet loads and controls 0x... — safe to fund this address.
# A MISMATCH or load failure here means DO NOT FUND — fix the tuple first.
```

To exercise the EXACT `LoadCredential=` delivery path instead of a loose KEK
file (recommended when the KEK is only ever a systemd credential), run the same
check under `systemd-run`, which populates `$CREDENTIALS_DIRECTORY`:

```bash
# Wrap in sh -c so $CREDENTIALS_DIRECTORY is expanded by a shell inside the
# credential context (systemd-run runs the command directly, without a shell).
systemd-run --pipe --wait \
  -p "LoadCredential=payout-wallet-kek:/root/payout-kek.hex" \
  sh -c 'payout-wallet-encrypt -verify \
    -kek-file "$CREDENTIALS_DIRECTORY/payout-wallet-kek" \
    -wallet-file /etc/macprovider/payout-wallet.hex \
    -expect-address 0x<the address from §1.1> -on-disk-hex'
```

Only proceed to §1.3 once this prints OK.

### 1.3 First-time funding

After the encrypted wallet is deployed AND `payout.enabled: false`
is still in effect, fund the hot wallet from a treasury wallet:

```
# Send a small initial amount (e.g. $50 USDC) to verify the chain
# works end-to-end before scaling up. RECORD the tx_hash.
```

Then call the §4.9 record-funding admin endpoint in
**source='manual'** mode (only legal during the bootstrap
window, before the first confirmed payout flips
`payout_bootstrap_complete=1`).

Admin calls in this runbook use the coordinator's loopback port. Run them
on the coordinator host or through an SSH port forward of that port; the
public site forwards `/admin/` only for sources on the operator allow-list
(see the comment above `location = /poolz` in
`nginx-coordinator.malibu.tech.conf`).

```bash
curl -X POST http://127.0.0.1:8444/admin/payout/record-funding \
  -H "Authorization: Bearer <operator_key>" \
  -H "Idempotency-Key: <tx_hash>" \
  -H "Content-Type: application/json" \
  -d '{
    "from_address":   "<treasury wallet, EIP-55>",
    "to_address":     "<hot wallet, EIP-55>",
    "amount_base_units": 50000000,
    "tx_hash":        "<tx_hash from chain>",
    "block_number":   <block number>,
    "source":         "manual",
    "operator_note":  "initial funding"
  }'
```

After bootstrap (first confirmed payout), `source='manual'` is
**permanently forbidden**; subsequent funding records MUST use
`source='rpc-confirmed'` which two-RPC-verifies the receipt at
endpoint time.

---

## 2. Cap-decision worksheet (SPEC §5 + §9.3)

The four security caps are runtime-immutable. Pick conservatively
on first cutover; widening later requires a config edit + process
restart (NOT SIGHUP).

| Key | Default | Sizing guidance |
|-----|---------|-----------------|
| `per_payout_cap_usdc_base_units` | $500 (`500_000_000`) | Largest single payout you can afford to lose to a single-tx mishap. |
| `per_day_cap_usdc_base_units` | $5,000 (`5_000_000_000`) | Daily blast radius if the operator key is compromised. |
| `cancel_max_gas_native_wei` | 0.005 ETH | Single-cancel gas ceiling. Base sustained > 1 gwei is rare. |
| `cancel_max_gas_native_wei_per_24h` | 0.02 ETH | Rolling-24h cancel-gas budget; throttles DoS by burning operator gas via cancel spam. |

**`low_balance_threshold` constraint** (§6.5 cross-field bound):
must be `<= 2 × per_day_cap`. Set to `1 × per_day_cap` so the
WARN fires when ~1 day of headroom remains.

---

## 3. BetterStack synthetic-alert verification (SPEC §9.7 prereq)

Before flipping `payout.enabled: true`, verify EVERY §7.1
PAGE/WARN event fires a BetterStack alert (per SPEC §9 item 6,
the canonical event list lives at
`specs/SPEC-016-payout-pipeline.md` §9 item 6 — re-derive at
deploy time). The synthetic-alert harness lives at
`dist/synthetic-alerts/` (test fixtures only; never fire against
production).

Required PAGE-class events (test each by hand on a staging
coordinator):

- `payout_chain_balance_drift_negative`
- `payout_chain_balance_rpc_disagreement` (chain-balance worker; r3 rename from `payout_rpc_disagreement`)
- `payout_runner_lease_lost`
- `payout_runner_lease_taken_over`
- `payout_runner_lease_left_to_stale_out`
- `payout_invariant_violation` (e.g. `bootstrap_trigger_missing`)
- `payout_registration_paused`
- `payout_registration_resumed`
- `payout_reorg_orphan_recorded`
- `payout_cancel_self_transfer_reconfirm_stale`
- `payout_config_reloaded` / `payout_config_reload_rejected`
- `payout_rpc_chronic_outage` (NEW v0.1.22 — chronic single-RPC outage detector)

Required WARN-class events (also verified per §9 item 6):

- `payout_stale_outbox_backlog` (NEW v0.1.22 — §4.7 step 5 production capped; escalates to PAGE when `scan_ceiling_hit=true`)
- `payout_spki_drain_skipped_unsupported_client` (NEW v0.1.22 — verify SEPARATE synthetic alert per `rpc_label` value: `primary` AND `secondary`)
- `payout_stale_outbox_reaped`
- `payout_flag_audit_reaped`
- `payout_low_balance` / `payout_low_native_balance`
- `payout_nonce_gap`
- `provider_payout_address_change_rejected`
- `provider_payout_address_rejected_unknown_provider`

For each: pre-trigger the underlying state in staging, watch
BetterStack receive the alert within 60s, and tick the
prereq checklist in your local DEPLOY_LOG.

---

## 4. Cutover sequence (SPEC §9 cutover)

Run on the production coordinator host, in order:

1. ✅ All §9.1–§9.6 prereqs ticked in DEPLOY_LOG.
2. ✅ §3 BetterStack synthetic-alert verification complete.
3. ✅ `dist/check-deploy-config.sh dist/coordinator.yaml` exits 0
   (the §6.5 deploy gate; see also
   [[c2-gate-resolves-env-indirected-secrets]]).
4. ✅ Hot wallet funded ≥ `per_day_cap`, first manual
   record-funding written, no confirmed payouts yet.
5. Edit `dist/coordinator.yaml`: `payout.enabled: true`.
6. `systemctl restart macprovider-coordinator`.
7. Within 30s, check journalctl for:
   - `payout_run_started` — runner cycle began.
   - `payout_runner_lease_taken_over` is NOT present
     (would indicate a stale prior process).
   - `payout_low_balance` is NOT present (would indicate
     under-funding).
8. After the FIRST confirmed payout (watch journalctl for
   `payout_attempt_confirmed`), verify
   `payout_bootstrap_complete = 1` in DB:
   ```bash
   sqlite3 /var/lib/macprovider/coordinator.db \
     "SELECT payout_bootstrap_complete FROM payout_runner_state WHERE id=1;"
   ```
9. Tick "payout pipeline LIVE" in DEPLOY_LOG.

---

## 5. Key-rotation runbook (SPEC §6.4 steps 1–5)

When rotating the hot wallet (compromise, scheduled rotation,
or moving keys to new hardware), follow these steps **in
order**. Do NOT shortcut.

### Step 1 — Pause registration

```bash
curl -X POST http://127.0.0.1:8444/admin/payout/pause-registration \
  -H "Authorization: Bearer <operator_key>" \
  -d '{"reason": "scheduled hot wallet rotation"}'
```

The §3.3 provider-payout-address endpoint now returns 503
`rotation_in_progress`; the runtime_flags.registration_paused
row persists across restart (SPEC §4.8a).

### Step 2 — Drain in-flight payouts

Wait for `payout_run_finished` events to show `paid=0,
failed=0, capped=0` for ≥ 2 consecutive cycles (i.e.
`2 × run_interval`). This proves no payout is mid-flight.

### Step 3 — Disable the runner

Edit `dist/coordinator.yaml`: `payout.enabled: false`. Then
`systemctl restart macprovider-coordinator`. The runner shuts
down cleanly; the lease is released.

### Step 4 — Swap the wallet

1. Generate the new hot wallet per §1.1.
2. Encrypt with a NEW KEK per §1.2 (do NOT reuse the old KEK).
3. Replace `hot_wallet_address` + `encrypted_wallet_path` in
   `dist/coordinator.yaml`.
4. Update the systemd credential `payout-wallet-kek`.
5. Fund the new wallet (transfer from old hot wallet,
   record-funding the inbound tx; manual mode is forbidden
   post-bootstrap, so use `source='rpc-confirmed'`).

### Step 5 — Resume

```bash
# Re-enable + restart.
sed -i 's/payout.enabled: false/payout.enabled: true/' dist/coordinator.yaml
systemctl restart macprovider-coordinator

# Resume the §3.3 surface.
curl -X POST http://127.0.0.1:8444/admin/payout/resume-registration \
  -H "Authorization: Bearer <operator_key>" \
  -d '{"reason": "wallet rotation complete"}'
```

Verify provider payout addresses still resolve to the
correct downstream wallets via §7.3:

```bash
curl https://coordinator.malibu.tech/providers/<id>/payouts \
  -H "Authorization: Bearer <provider_token>"
```

---

## 6. SPKI pin rotation (SPEC §6.5 / [arch:r3-4.2])

The two RPC clients (primary + secondary) use TLS SPKI pinning.
The pinned SHA-256 fingerprint is reloadable at runtime via SIGHUP;
no process restart is required.

### When to rotate

- Planned certificate rotation on the RPC endpoint.
- Vendor notice of upcoming certificate change.
- Any incident where the RPC endpoint certificate is replaced.

### Steps

1. Obtain the new certificate's SPKI SHA-256 fingerprint as a
   **64-hex-character string** (the implementation validates exactly
   64 hex chars; base64 will be rejected):
   ```bash
   # From the DER-encoded cert on disk — outputs 64 hex chars:
   openssl x509 -in new_rpc_cert.pem -pubkey -noout \
     | openssl pkey -pubin -outform DER \
     | openssl dgst -sha256
   # Example output: SHA2-256(stdin)= a1b2c3...64hexchars
   # Copy the hex string (64 characters after the '= ').
   ```
   Cross-reference: `specs/SPEC-016-payout-pipeline.md` §6.5 (line 3654)
   specifies 64-hex-char SHA-256; base64 encoding is NOT accepted.
2. Update `dist/coordinator.yaml`:
   ```yaml
   payout:
     tuning:
       rpc_url_primary_pin_spki:   "<new 64-hex-char SHA-256 SPKI>"
       rpc_url_secondary_pin_spki: "<new 64-hex-char SHA-256 SPKI>"
   ```
3. Send SIGHUP to the coordinator process — **refuse while a pricing
   transaction journal (`/opt/macprovider/.pricing-txn`) exists** (#1693 L0
   one-writer rule). Run the HUP under the Pearl lock set (updater lock, then
   deploy lock) with the journal check inside it:
   ```bash
   flock -n /run/lock/malibu-station-updater.lock \
     flock -n /opt/macprovider/.coordinator-deploy.lock sh -c '
       if [ -e /opt/macprovider/.pricing-txn ] || [ -L /opt/macprovider/.pricing-txn ]; then
         echo "refusing: pricing transaction journal present at /opt/macprovider/.pricing-txn; run scripts/catalog-content-release.sh --recover-pricing-txn" >&2
         exit 75
       fi
       kill -HUP "$(systemctl show -p MainPID --value macprovider-coordinator)"'
   ```
   A non-zero exit means nothing was signalled: exit 75 = a pricing journal
   exists (resolve it with `scripts/catalog-content-release.sh
   --recover-pricing-txn` from the operator checkout, then retry); exit 1 = a
   deploy, updater run or pricing lane holds the lock set (wait, then retry).
   The same applies to the rollback SIGHUP below.
4. Watch journalctl for `payout_config_reloaded` events with
   `key=payout.tuning.rpc_url_primary_pin_spki` and
   `key=payout.tuning.rpc_url_secondary_pin_spki` to confirm
   the reload was accepted.
5. The SIGHUP handler drains the HTTP idle connection pool
   (`CloseIdleConnections`) when SPKI keys change. Note:
   `CloseIdleConnections` drains idle pooled TLS connections only.
   RPCs already in flight when SIGHUP lands may complete on the old
   TLS session; the next connection after pool drain handshakes
   against the live pin. No additional action is needed for in-flight
   requests — they complete normally under the prior handshake.

   **Step 4 r3 [sec:r3-1]/[arch:r3-4.2] CONVERGENT HIGH/MEDIUM closure.**
   Previously, pooled TLS connections (90s idle TTL) would bypass
   the live-read pin for up to 90 seconds after SIGHUP. The
   `CloseIdleConnections` call on SPKI-key SIGHUP closes this window.

   **Step 4 r4 [sec:r4-2] LOW closure:** corrected SPKI encoding to
   64-hex-char (was incorrectly documented as base64); clarified
   in-flight RPC semantics.

### Rollback

If the new pin is wrong (no `payout_config_reloaded` event, or
RPC calls start failing with TLS errors), update the YAML back to
the old fingerprint and SIGHUP again. The SIGHUP handler validates
the new config before applying; an invalid pin is rejected with
`payout_config_reload_rejected`.

---

## 7. Weekly reconciliation (SPEC §7.4 queries A–F)

The §7.4 queries are checked in at
`coordinator/internal/payout/reconcile.sql`. Run
them weekly against the coordinator DB:

```bash
sqlite3 /var/lib/macprovider/coordinator.db \
  -cmd ".param set :from_utc '2026-06-18T00:00:00Z'" \
  -cmd ".param set :to_utc   '2026-06-25T00:00:00Z'" \
  -cmd ".param set :now_minus_30d '2026-05-26T00:00:00Z'" \
  -cmd ".param set :hot_wallet '<EIP-55>'" \
  < coordinator/internal/payout/reconcile.sql
```

Triage:

| Query | Triage |
|-------|--------|
| (A) stale orphans > 30d | Resolve or document each row's `operator_resolution`. |
| (B) compensation forgery | **SECURITY INCIDENT** — investigate hand-edits / compromised operator key. |
| (C) reorg-comp orphan mismatch | **SECURITY INCIDENT** — same triage as (B). |
| (D) cancel observability | Audit-only; cross-check against `cancel_gas_native_wei_24h`. |
| (E) hot-wallet self-fund | **CRITICAL** — invariant violation; halt runner + investigate. |
| (F) money-conservation delta != 0 | **SEV-1 INCIDENT** — halt runner via `payout.enabled: false`; do NOT resume until root cause found. |
| in-DB vs on-chain delta (unlabeled #1) | Per-provider attribution if (F) is non-zero. |
| NULL `payout_currency` (unlabeled #2) | IMPL bug — file ticket. |
| chain-balance recon (unlabeled #3) | Pair against on-chain `balanceOf` for ground truth. |

The chain-balance worker (§7.4 hourly cadence) emits the
signed-drift events automatically; this manual run is a
weekly cross-check + the labeled (A–F) reads.

---

## 8. Rows that are not sent, and card review (SPEC-005 §7.9, §7.10)

All requests below need the operator key. The POSTs need an `Idempotency-Key`
and `"confirm": true`.

**`payout_invariant_violation where=source_credit_mismatch`.** The row stays
`ready`, is not sent, and pages once per 24 hours. Compare the row with its
source credits. To repair it, void the row; its credits are released and the
next settlement window pays the ones that pass the check:

```
POST /admin/payout/void-ready
{"payout_id": 123, "provider_id": "mp-example", "provider_credits": 900000,
 "confirm": true, "reason": "..."}
```

`409 row_mismatch` means the row differs from the request: read it again before
you retry. `409 sources_rolled_up` rows need an engineer, and `409
compensation_row` rows compensate an orphaned transfer and are not voided. After a
repair without a void, the runner looks at the row again in its next run when the
row or a quarantine resolution changed, else within an hour.

The response and the log event of a void count three groups: `released_*` settle in
the next settlement run, also below `settlement.min_payout_credits`; `withheld_*`
are not payable or are on a payment hold; `integrity_held_*` wait for a
compute-integrity hold (SPEC-022 R-16).

**`payout_capped`.** A row above `payout.security.per_payout_cap_usdc_base_units`
stays `ready` and is not sent. Settlement makes one row per provider and window and
cannot split it. Released credits settle together with the provider's new ones, so
such a row can pass the cap although neither part would. Raise the cap (§2) and
restart the coordinator, or leave the row until then.

**`payout_ready_released`.** The runner took a row out because some of its source
credits are on a payment hold. The others settle again in the next settlement
run, also when they are few; nothing is to do for them. A row with a transfer
attempt of any kind, or whose source credits were rolled up, cannot be split: it
stays `ready` as a whole until the hold ends or is released. At severity PAGE a source credit is not payable
for another reason: find out why before the next run.

**`card_hold_started`, `card_dispute_lost`, `card_hold_decision_due`, or
`on_hold` in `payout_run_finished`.** Card-funded credits of an account wait
because of a payment.

1. `GET /admin/accounts/card-review` lists the accounts with their reasons and
   amounts, and under `held_payouts` the `ready` rows that wait;
   `?account_id=` shows one account. The event's `hold_version` identifies it.
2. Act on the reason:
   - `dispute`, open: answer it at Stripe. Won: the hold ends by itself. Lost:
     decide (step 3).
   - `early_fraud_warning`: check the payment at Stripe. Refund it if the
     cardholder did not make it. End the freeze with
     `POST /admin/accounts/unfreeze` once the account is cleared (SPEC-005
     §2.1f); that ends this reason too. Until then the account buys nothing.
   - `clawback_owed`: the account spent money that was refunded or charged back.
     The reason ends when later deposits repay it. If they will not, decide.
3. Decide with `POST /admin/accounts/card-review/credits`: `{"account_id",
   "action": "release" | "void", "provider_credits", "hold_version", "confirm",
   "reason"}`. Copy `provider_credits` and `hold_version` from the GET: for
   `release` the unsettled plus the ready amount, for `void` the unsettled one.
   `release` pays the providers in a later run and covers today's reasons only.
   A release while a dispute is open stands also if that dispute is lost later.
   `void` never pays these credits and cannot be undone. Add
   `"limit_provider_credits"` to cover only a part, up to that sum: a `release`
   takes the oldest credits first, a `void` the newest. The newest can include
   credits bought after the disputed payment, with another one. Compare the dates
   first: when a later payment is good, do not use a partial `void`; decide the
   whole amount, or `release` a part first when the oldest credits are the good ones.
   `409 hold_changed` or `amount_changed`: read again, something new came in.
   Credits in a `ready` row must leave it with `void-ready` before they can be
   voided. A row whose transfer is signed is not listed and not covered. That
   includes a transfer that reverted: its row shows here again only after the
   attempt is abandoned, so read the review again then.
4. `POST /admin/accounts/card-review/card` with `{"account_id",
   "card_fingerprint", "dispute_ids", "confirm", "reason"}` lets one account use
   a blocked card again. Repeating it under one `Idempotency-Key` with other
   `dispute_ids` is `409 idempotency_key_reused`.

`card_dispute_card_reused` means an account paid with, or had used, a card that
is in dispute. New card top-ups of that account are refused; look at its recent
use.

**`stripe_outcome_pending`** as `last_error_code` of an auto-recharge: Stripe gave no
clear answer to an earlier charge, and the account is not charged until its outcome
is known. It ends by itself, at the latest about a day after the charge was sent.
If it stays longer, the log has the reason (`outcome of an earlier stripe
auto-recharge not known`, with `attempt_id`). Look up the customer's payment with
that `attempt_id` in its metadata at Stripe:
- unpaid: cancel it there; the next check ends the attempt.
- `processing`: wait.
- paid and refunded or disputed: send its events again from Stripe, first
  `payment_intent.succeeded`, then the refund or dispute event. They record the
  payment, and the attempt ends.

### 8.1 First deploy of this version

1. Deploy the gateway first: it relays the new refusals of a checkout.
2. On a copy of the database, run the source check over the `ready` rows: per row,
   the count and sums of the credits settled into it, plus its
   `ledger_settled_rollups` rows, against the row's own. Rows that differ will
   page and not be sent. Decide on them first.
3. Count the `ready` rows that have `ledger_settled_rollups` rows. They are sent
   as before, but can be neither voided nor released.
4. Deploy the coordinator. Its log must not say `card-funded credit triggers not
   installed`; without them no credit is marked as card-funded.
5. Existing holds are taken over at the start. Those that keep credits back page
   within a minute.
6. Credits from before this version, and credits written while an earlier binary
   runs, are not marked as card-funded. They settle as before, whatever happens to
   their payment. Compare the payments of open disputes with the `ready` rows
   before payouts are switched on.
7. The provider earnings cache is kept: the log says `provider earnings rollup:
   kept the cached buckets`. If it says `reset` instead, the cache is computed
   again in the background and `/providers/{id}/earnings` is slower until then.
8. Before the deploy, list the accounts with an auto-recharge in progress (read
   only):
   ```sql
   SELECT account_id, enabled, circuit_open, recharge_seq, consecutive_failures,
          last_error_code, inflight_attempt_id, inflight_until_utc, updated_at_utc
     FROM prepaid_stripe_auto_recharge
    WHERE inflight_attempt_id <> '' OR consecutive_failures > 0;
   ```
   This version looks these attempts up at Stripe before it charges again, which can
   take a day. Check each one at Stripe (`metadata[attempt_id]` is
   `ar_<account_id>_<recharge_seq>`): its payment must be credited, or not exist.
9. Add the matchers of the new events to the alert rules by hand: the deploy does
   not change them. `synthetic-alerts/catalog.tsv` lists every event with its
   severity. Then verify the alerts with `synthetic-alerts/emit.sh`.

### 8.2 Going back to an earlier version

An earlier binary knows neither the maturity periods nor the holds, and its
runner would send rows that wait. Before you start one, set all three of
`settlement.job_enabled: false`, `payout.enabled: false` and
`billing.ledger_rollup.enabled: false`, and keep them off until this version or a
later one runs again: an earlier rollup also rolls up the credits of `ready` rows,
which then can be neither voided nor released. Card-funded credits written
meanwhile stay unmarked (§8.1 step 6). The new tables and columns stay and
do not disturb it. Holds that start or end meanwhile are taken over at the next
start of this version.

An earlier binary computes the provider earnings cache from the start, and this
version does so again when it returns, unless no credit is marked as card-funded
yet. Until that is done, `/providers/{id}/earnings` is slower and the waiting
amounts are left out.

---

## Appendix — escalation contacts + on-call

Update this section with your on-call rota. The PAGE-class
events from §3 above are wired to the on-call rotation;
WARN-class go to a slower channel.

## Seller treasury worker

`payout.seller_worker.enabled` signs Base USDC seller payouts from the
dedicated treasury (`payout.security.seller_treasury_address`) and is then
the only writer of treasury nonces (S2S submit/fail and `self_submit`
withdrawals are refused). It does not need `payout.enabled` (community
provider payouts); on its own it requires two SPKI-pinned HTTPS RPCs on
distinct hosts and refuses to start without them. A payout is marked paid
once every RPC reports `seller_worker.min_confirmations` blocks (default 3;
this also applies with only `payout.enabled`, which previously used 2). With
the worker on, an `env:` `encrypted_wallet_path` must resolve or the
coordinator refuses to start; remove the key on hosts without that wallet.
Encrypt its key as in §1.1 + 1.2 into
`seller_treasury_wallet_path` under a KEK that differs from the provider KEK
(`LoadCredential=seller-treasury-wallet-kek` or
`MACPROVIDER_SELLER_TREASURY_WALLET_KEK`). Set `seller_worker.initial_nonce`
to the treasury's on-chain nonce before the first payout. Before enabling,
drain or fail queued `self_submit` rows, confirm no `self_submit` row holds
a `tx_nonce` at or above the treasury's chain nonce, and make sure every
coordinator colour already runs the build whose seller-ledger routes refuse
sponsored submits. Never send treasury
transactions outside the worker or run it on a copy of the production
database. The worker refuses to start, paging `payout_seller_nonce_mismatch`,
while any `self_submit` row holds a treasury nonce at or above the one it
would sign next.

Rollout: deploy this build to every colour with the worker off, then turn it
on. Older builds ignore the pause (the oldest also ignore the lease and
reject `seller_worker.enabled` without `payout.enabled`), so do not roll a
colour back while the worker is on. Every colour on this build may run with the
worker enabled: each tick renews a per-treasury lease in
`seller_worker_leases`, and only the holder persists or broadcasts (the
submit write re-checks it). A clean shutdown releases the lease; a crashed
holder is taken over after `3 x poll_interval` (at least 3 minutes).

Operator commands run on the coordinator host as the service user, with the
daemon's environment and the same `--config`/`--config-overlay` as its unit
(config `env:` references must resolve; never run them as root). They act only
on the configured treasury, never create or migrate the database, and refuse
changes unless that database shows the worker on that treasury (a lease,
control or worker payout row; `--force` only for a pause before the very first
start). Each prints `db_path`, the lease holder, the
number of unconfirmed submitted rows and the control row; check them:

    sudo -u <service-user> sh -c 'set -a; . <coordinator.env>; set +a; coordinator seller-payout status --config <cfg> --config-overlay <overlay>'
    ... seller-payout pause  --actor <you> --reason <why>
    ... seller-payout resume --actor <you> --reason <why>

A pause stops signing from the next tick (the submit write also refuses while
paused, no restart); the worker keeps its lease, confirms in-flight rows and
raises their alerts. Nothing pages for the pause itself or for queued payouts
waiting behind it, so resume or hand over before you leave. Colours on an
older build ignore the pause: keep the worker off there.

After a treasury transaction sent outside the worker: pause, wait until
`status` shows `submitted_rows: 0` or every remaining submitted row is mined
(`payout_seller_confirm_blocked`) or released (a row persisted just before the
pause is still broadcast), read the treasury's pending nonce on both RPCs, run
`seller-payout raise-nonce-floor --next-nonce <n> --actor <you> --reason <why>`
(refused unless paused; the floor only moves up), then resume. A floor set too
high stalls the worker with `payout_seller_nonce_mismatch` and cannot be
lowered: send 0-value self-transfers from the treasury until its pending nonce
reaches the floor, then resume.

- `payout_seller_stuck`: unconfirmed past `stuck_threshold`. If dropped, send
  a 0-value self-transfer at the same nonce, then
  `coordinator seller-payout release-dropped --payout-id <id> --cancel-tx
  <hash> --reason <why>`. A fee change since signing prevents automatic
  rebroadcast after a restart.
- `payout_seller_tx_verification_failed` (usually a revert):
  `coordinator seller-payout release-dropped --payout-id <id> --reason <why>`
  (no cancel hash). The pinned verifier must prove the tx can no longer land.
- `payout_seller_confirm_blocked` (landed, finalization refused): after
  review, `coordinator seller-payout reconcile-self-dealing --payout-id <id>
  --tx-hash <hash> --reason <why>`.
- `payout_seller_nonce_mismatch`: key used outside the worker, stale
  database, a nonce floor above the chain nonce, or another (`self_submit`)
  row already holds the next treasury nonce. Pause the worker and reconcile
  (nonce floor above) before resuming.
- `payout_seller_underfunded`: top up USDC or ETH.
- `payout_seller_backlog`: more than 1000 submitted rows; resolve parked
  rows. Parked (mined but unfinalizable) rows no longer hold new payouts.
