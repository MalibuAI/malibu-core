# SPEC-053 - Base USDC Direct Deposits, Promo Credits, Affiliate Revshare, and Payout Account Surface

**Version:** 0.3.7
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2710

```json
{
  "spec_id": "SPEC-053",
  "title": "Base USDC Direct Deposits, Promo Credits, Affiliate Revshare, and Payout Account Surface",
  "version": "0.3.7",
  "path": "specs/SPEC-053-base-usdc-deposits-affiliate-and-withdrawals.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["base-usdc-affiliate-and-withdrawals", "tron-trc20-usdt-deposits"],
  "supersedes": [],
  "depends_on": ["SPEC-005", "SPEC-006", "SPEC-016", "SPEC-022", "SPEC-034", "SPEC-052"],
  "implementation_status": "pending-reconciliation",
  "production_status": "not-deployed",
  "last_reconciled_commit": null,
  "last_reconciled_at": null,
  "evidence": [],
  "requirement_id_migration": "complete",
  "gap": {
    "verdict": "DECISION_REQUIRED",
    "owner": "@Augustas11",
    "issue": "https://github.com/Augustas11/macprovider/issues/2710",
    "rationale": "SPEC-053 v0.1.0 defines direct Base USDC deposits, isolated promo credits, lifetime Base USDC affiliate commissions, EIP-712 account payout wallet binding, and the read-only Console payout summary. Automated withdrawal execution is deferred to a follow-up SPEC-016 payout runner integration."
  }
}
```

## 1. Purpose and scope

This specification extends SPEC-052 and SPEC-005 with five prepaid deposit,
promo credit, affiliate, and payout capabilities:

1. Direct ERC-20 USDC deposits on Base (`chainId = 8453`, rail `base_usdc`)
   with cryptographic sender proof (`wallet` mode) or unique micro-USDC tag
   matching (`address` mode).
2. Non-withdrawable promotional credit balances (`promo_credits`) consumed
   strictly before paid credits on both fleet and routed inference.
3. Margin-capped lifetime Base USDC affiliate commissions with first-touch
   attribution, self-referral prevention, and a 7-day settlement hold.
4. EIP-712 account payout wallet binding (`malibu-payout`) and read-only
   Console payout summary for eligible Apple Silicon / NVIDIA node providers
   and affiliate earners (`POST /v1/payout/withdraw` fails closed with `503`
   until integrated into SPEC-016's payout runner).
5. Watch-only BIP-44 Tron TRC-20 USDT deposits (rail `tron_trc20`) with
   monotonic per-account address derivation from an `xpub`, dual-RPC consensus,
   configurable confirmation floor (`min_confirmations`), and minimum deposit
   floor (`min_deposit_credits`).
6. Opt-in watch-only BIP-44 Base USDC per-account HD deposits (`prepaid.base_hd`)
   eliminating 6-decimal unique-amount tags for `mode: "address"` (exchange and
   manual deposits) while keeping shared-`PayTo` `wallet` intents and x402 intact.

Out of scope: card/fiat rails (see **SPEC-052-R008** for opt-in Stripe card
top-ups and auto-recharge; Stripe card deposits are excluded from withdrawable
crypto affiliate bonuses and commissions in v1), chains other than Base USDC
and Tron TRC-20 USDT, custody of Tron private keys (`xprv`/seed) on the
coordinator, unverified off-chain credits, and automated hot-wallet withdrawal
execution (deferred to the follow-up SPEC-016 payout runner integration).

## 2. Dependencies and authority

SPEC-053 owns `base-usdc-affiliate-and-withdrawals` and
`tron-trc20-usdt-deposits`, including the
`malibu-payout` EIP-712 domain (`version = "1"`, `chainId = 8453`,
`verifyingContract` pinned to the configured payout hot wallet address) used
for `WalletDepositIntent`, `DirectDepositClaim`, and
`AccountPayoutWalletBinding`.

- **SPEC-005** owns credit unit scale (1 credit = `$0.000001` = 1 Base USDC base
  unit) and provider/operator fee splits.
- **SPEC-006** owns gateway authentication, bearer parsing, rate limiting, and
  error envelopes.
- **SPEC-016** owns the `macprovider-payout` EIP-712 domain,
  `provider_payout_addresses`, `ledger_payout_ready` settlement consumption,
  and the canonical Base USDC hot-wallet payout runner. SPEC-053 reads
  `ledger_payout_ready` strictly read-only for `GET /v1/payout/summary` and
  does not mutate SPEC-016 payout tables.
  - **Payout wallet table relation:** `account_payout_wallets` (`malibu-payout`,
    account-scoped) is currently consumed only as a self-referral anti-abuse
    wallet signal and read-only Console display while `POST /v1/payout/withdraw`
    returns `503 payouts_disabled`. SPEC-016 `provider_payout_addresses`
    (`macprovider-payout`, provider-scoped) remains the sole live execution
    destination for provider payouts; the follow-up withdrawal execution PR
    MUST establish a single canonical payout destination owner before enabling
    automated account withdrawals.
- **SPEC-022** owns `spec022_payable_request_credits` settlement finality and
  quarantine filtering.
- **SPEC-034** owns provider referral/invite policy; SPEC-053's buyer affiliate
  program is strictly separate from SPEC-034 provider invites and does not
  modify SPEC-034 invite validation.
- **SPEC-052** owns x402 EIP-3009 prepaid deposits and prepaid balance holds.

## 3. Requirements

### SPEC-053-R001 - Direct Base USDC deposits and EIP-712 proof

`POST /v1/balance/deposit-intent` and `POST /v1/balance/deposit-tx` accept
direct ERC-20 `Transfer` events of Base USDC (`0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913`)
to the configured receiver address after at least 2 confirmations agreed across
all configured Base RPC endpoints.

- In `wallet` mode, the caller MUST prove control of `sender_address` via a
  fresh EIP-712 `WalletDepositIntent(string accountId,address sender,address payTo,uint256 amountUnits,uint64 tsUtc)`
  signature under domain `(name="malibu-payout", version="1", chainId=8453, verifyingContract=<payout hot wallet>)`.
  If `verifyingContract` is unset, wallet-mode intent creation MUST fail closed
  with `503`.
- In `address` mode, requested amounts MUST be whole cents
  (`expected_credits % 10_000 == 0`; sub-cent amounts fail closed with `400
  invalid_intent`). The coordinator assigns a unique non-whole-cent micro-USDC
  tag (`+1..+999` base units) quarantined for 7 days (`AddressTagQuarantineTTL`)
  across `open`, `expired`, and `claimed` states so late exchange transfers
  cannot be sniped; if all 999 tags are occupied or quarantined, intent
  creation MUST fail closed (`429`).
- Whole-cent transfers (`amount % 10_000 == 0`) and transfers whose sender
  holds an open `wallet`-mode intent MUST NOT be auto-credited to an
  `address`-mode intent without a valid `DirectDepositClaim` signature.
- Expired deposit intents MUST NEVER be credited (`410 Gone`).
- Any claim without a matching open `wallet` intent or exact `address` quoted
  amount MUST supply a valid fresh EIP-712 `DirectDepositClaim(string accountId,bytes32 txHash,uint64 tsUtc)`
  signature recovering the on-chain `Transfer.from` address.
- Each `tx_hash` credits at most one account once (unique non-empty `tx_hash`).
- Open intents per account are bounded (`<= 2`). Background reconciliation
  bounds scan windows by the minimum head across all configured RPCs, drops
  already-credited transactions before matching, matches `wallet` intents
  before `address` intents, and MUST NEVER advance an intent's block watermark
  past any unverified, lagging, RPC-disagreed, or transiently failed
  transaction.

### SPEC-053-R002 - Promo credit isolation and spend-first conservation

Promotional credits (first-deposit referral bonuses and affiliate-to-credit
conversions) are stored in isolated `promo_credit_*` tables and MUST NEVER be
added to `prepaid_balances.paid_credits` or withdrawn as USDC.

- Spend order is strictly `promo_credits` first, then paid `prepaid_balances`.
- `promo_credit_holds` is keyed by `(account_id, request_id, source_type)` and
  `promo_credit_charges` is unique on `(account_id, request_id, source_type)` so
  neither cross-account request ID collisions nor fleet-to-routed fallback under
  the same request ID can drop or double-charge promo credits.
- A routed or media settlement with zero promo share writes no
  `promo_credit_charges` row (SPEC-005 v0.6.60 §2.1d item 2); a missing row
  means zero promo, and the USDC it would have recorded is counted in
  `prepaid_ledger_totals.unlogged_usdc_credits`.
- Promo spend MUST NEVER earn affiliate commissions.

### SPEC-053-R003 - Margin-capped affiliate revshare and anti-abuse

- First-touch referral attribution is immutable once set, rejects self-referrals
  (same account, same GitHub user, shared funding/payout wallet, or circular
  rings of any length), and rejects retroactive attribution on already-funded
  accounts.
- When a generated default code (`mb` + 8 hex) is replaced by a custom or
  partner code, the old code MUST keep crediting the same account for clicks,
  signups and Unlimited checkout, and MUST NOT be issued to or claimed by
  another account. Codes of that shape cannot be claimed as custom codes, except
  by the account that already holds them (v0.3.4).
- Before `affiliate.new_terms_since_utc` an account needs Partner tier to claim a
  custom code. From then on every account MAY claim one. An account can hold 3
  custom codes; replaced ones MUST keep crediting it, MUST NOT be claimed by
  others, and can be used again. Names that look official are refused. A partner
  account keeps its operator-set code.
- Public referral click tracking (`POST /v1/affiliate/click`) MUST be rate
  limited per client IP at the gateway.
- Commissions accrue strictly on paid USDC spend (`paid_spend_credits > 0`) and
  are capped at `<= 50%` of realized net margin. Explicit `0` configuration
  values for rates, margins, or bonuses MUST be preserved (not replaced by
  defaults).
- Partner tier promotion requires qualifying active referrals whose paid spend
  meets `partner_min_referral_spend_credits` (default `$10.00`).
- Accrued commissions enter a 7-day `pending` hold before maturing to
  `available`, during which newly detected shared-wallet self-referrals void the
  pending rows. Negative conversion amounts MUST fail closed with `400`.
- The limited-term program is off unless `affiliate.new_terms_since_utc` is set.
  It applies only to accounts referred at or after that time; earlier referrals
  and referrers with a partner record keep their existing terms. It pays for
  `new_terms_months` (default 12):
  - PAYG usage earns `payg_crypto_bps` on its crypto-funded part and
    `payg_card_bps` on its card-funded part, both under the same net-margin cap.
    The term starts with the first commissioned usage.
  - Every paid Unlimited fee earns `unlimited_bps`, by card or from the balance.
    The term starts with the first full payment. Each month of an annual invoice
    earns when that month starts. Trials and operator grants earn nothing.
  - Each term MUST start within `new_terms_months` of the referral.
- Card-funded and Unlimited commission stays `pending` for `card_hold_days`
  (default 30). A refund, dispute, or revocation of an Unlimited fee cancels its
  commission. A refund or dispute of a card deposit cancels commission on the
  returned amount that was already spent, newest first: card-funded usage in
  proportion, and any Unlimited fee paid from the balance that it reaches, also
  after its period ended. A one-time Unlimited payment answers for its own period
  first. A payment cancels each part of its amount once, however often it is
  disputed. A part already converted is owed back and MUST be taken from later
  commission first. These rows MUST NOT count as crypto-funded PAYG spend.
- Every purchase is decided once from `affiliate_queue`, in bounded batches.
  Returned payments are found in bounded batches too, so an affiliate's available
  commission MUST be checked again in the transaction that converts it or
  prepares its payout. `new_terms_since_utc` MUST NOT be moved once it has passed.
- An account on the limited-term program gets up to two buyer gifts as
  non-withdrawable credit: `buyer_unlimited_gift_credits` on its first paid
  Unlimited fee (never a trial, seat upgrade, or operator grant), and a share of
  its first top-up (`first_deposit_bonus_bps` by crypto, `buyer_card_topup_bps`
  by card). Each is given once, in either order. Both share
  `first_deposit_bonus_cap_credits`, and the second purchase MUST come within
  `buyer_gift_window_days` (default 30) of the first. A top-up with a promo code
  gets no gift, and only the first card top-up counts. An account that shares a
  card, Alipay or WeChat Pay account, or verified wallet with one that already
  got a gift MUST NOT get the same gift. A sender that several people can share
  (deposits to a personal address), or a payment that names no payer, brings at most 5 gifts
  of a kind in 30 days to the buyers of one affiliate. Like card fingerprints,
  the Alipay and WeChat Pay account references behind this check stay when an
  account is closed.
- When the purchase behind a gift is refunded or disputed, its unused credit is
  removed. Used credit of a top-up gift is charged to the paid balance, then
  owed, once the refund or lost dispute is final. Used credit of an Unlimited
  gift is reported as `used_credits` of that gift so the refund of its purchase
  can be reduced by it. A won dispute gives a top-up gift back.
- `GET /v1/affiliate/gifts` tells a buyer which gifts it got and can still get.
  It MUST NOT offer a gift or rate the next purchase would not bring.
  The first gift sends one email that also names the other gift and its last day;
  the second gift sends none. Staff read the same data, with the used amount to
  take off a refund, at `GET /admin/affiliate/payouts/gifts?account_id=`.

### SPEC-053-R004 - Account payout wallet binding (EIP-712)

- `POST /v1/payout/wallet-challenge` and `POST /v1/payout/wallet` bind a Base
  payout address per account in `account_payout_wallets` using EIP-712
  `AccountPayoutWalletBinding(string accountId,address address,string chain,bytes32 nonce,uint64 tsUtc)`
  under SPEC-053's domain `(name="malibu-payout", version="1", chainId=8453, verifyingContract=<payout hot wallet>)`.
- Keys with spending, model or trust-tier restrictions MUST NOT bind a wallet
  (`403 payout_restricted_key`).
- Binding MUST fail closed with `503` if `verifyingContract` is unset, and MUST
  reject the zero address and the Base USDC contract address.
- An account's bound payout wallet is not replaced through these endpoints
  (v0.3.2). With no wallet bound, the first bind is accepted. Binding the
  already-bound wallet again (case-insensitive match) is accepted. A challenge
  or bind request for a different wallet MUST be refused with `409`
  `wallet_already_bound` and MUST leave the bound wallet unchanged. The refusal MUST be decided in the same write
  transaction that would save the wallet. Replacing a bound wallet is an
  operator process until a request format that also proves control of the
  bound wallet is specified.

### SPEC-053-R005 - Hardware-verified payout summary and withdrawal gate

- Node withdrawal eligibility requires verified Apple Silicon (`apple_silicon`)
  or NVIDIA (`nvidia`) hardware (`AdmittedChipNormalized` only; self-reported
  heartbeat chips and offline providers with no persisted verified hardware
  class MUST NOT default to eligible).
- `GET /v1/payout/summary` exposes read-only node ready/pending earnings,
  affiliate available/pending USDC, bound EIP-712 wallet, and
  `payouts_enabled: false`.
- Owned nodes with no live or persisted hardware class MUST be reported in
  `unverified_node_count`, `unverified_node_ready_credits` / `_usdc`, and
  `unverified_node_pending_credits` / `_usdc`, and MUST NOT count toward
  eligibility or any withdrawable total. Owned nodes verified as other hardware
  are not eligible and are not included in these fields (v0.3.3).
- When node ownership or hardware cannot be read, `GET /v1/payout/summary` MUST
  return `503 payout_summary_unavailable`, never a summary with zero node
  earnings (v0.3.3).
- `POST /v1/payout/withdraw` fails closed with `503 payouts_disabled` without
  mutating `ledger_payout_ready` or `affiliate_ledger` until the follow-up
  SPEC-016 payout runner integration lands.

### SPEC-053-R006 - Watch-only Tron TRC-20 USDT deposits (`tron_trc20` rail)

`GET /v1/balance`, `POST /v1/balance/deposit-intent`, and
`POST /v1/balance/deposit-tx` support an optional `tron_trc20` deposit rail for
USDT on Tron (6 decimals; `1 USDT base unit = 1 credit = $0.000001`):

- **Rail dispatch and discovery:**
  - `GET /v1/balance` returns `deposit_rails` (subset of `["base_usdc", "tron_trc20"]`
    reflecting enabled rails) and, when `tron_trc20` is enabled, a `tron_trc20`
    object with `enabled`, `chain` (`"tron"`), `asset` (`"USDT"`),
    `usdt_contract`, `min_confirmations`, `min_deposit_usdt`, and
    `min_deposit_units`.
  - `POST /v1/balance/deposit-intent` and `POST /v1/balance/deposit-tx` accept
    optional `rail` (`""` or `"base_usdc"` defaults to Base USDC;
    `"tron_trc20"` dispatches to the Tron TRC-20 handler; any other value fails
    closed with `400 invalid_rail`). When `tron_trc20` is disabled, Tron
    requests fail closed with `503 tron_deposits_unavailable`.
  - `POST /v1/balance/deposit-intent` with `rail: "tron_trc20"` returns `201`
    with `rail`, `chain`, `asset`, `deposit_address`, `pay_to`,
    `usdt_contract`, `min_confirmations`, `min_deposit_usdt`,
    `min_deposit_units`, and `status: "open"`.
  - `POST /v1/balance/deposit-tx` with `rail: "tron_trc20"` accepts `tx_hash`
    or `txid` (64-character hex Tron transaction ID; invalid format fails with
    `400 invalid_tx_hash`). It returns `200` (`status: "credited"`,
    `credited_usdc`, `credited_usdt`, `referral_bonus_usdc`, updated balances)
    once confirmed and credited, `202` (`status: "pending"`, `confirmations`,
    `min_confirmations`) while still confirming, `400 below_min_deposit` for
    transfers below `min_deposit_credits`, `400 invalid_deposit_tx` for
    non-creditable/reverted/wrong-contract transfers, `409 tx_already_credited`
    on replay, and `503 prepaid_unavailable` on transient RPC failure or
    disagreement.
- **Watch-only `xpub` constraint and immutable address assignment:**
  - Coordinator configuration MUST accept only a BIP-32 extended public key
    (`xpub`, non-hardened child derivation `m/44'/195'/0'/0/i`) and MUST reject
    private key material (`xprv`, `tprv`, raw private keys, or mnemonics) so
    the coordinator never holds Tron signing keys.
  - Each account receives at most one immutable, monotonically indexed Tron
    deposit address persisted in `prepaid_tron_deposit_addresses` (protected by
    no-update and no-delete triggers).
- **Dual-RPC consensus, confirmation floor, and minimum deposit:**
  - Enabling `tron_trc20` requires `>= 2` Tron RPC endpoints on distinct hosts.
  - A transaction is creditable only when every configured Tron RPC agrees on
    block number, `head - block_number >= min_confirmations` (default `19`),
    outer `contractRet == "SUCCESS"`, smart-contract receipt
    `result == "SUCCESS"`, TRC-20 `Transfer` log on the configured USDT
    contract directed to the account's assigned address, sender address, and
    exact positive `uint256` amount fitting `int64`.
  - Transfers with `amount_credits < min_deposit_credits` (default `5_000_000`
    = `5.00 USDT`) MUST NOT be credited.
- **Idempotent settlement and bounded background reconciliation:**
  - `CreditTronDeposit` atomically verifies address ownership, inserts a unique
    `prepaid_payments` row keyed by `("tron_trc20", txid)`, increments
    `prepaid_balances.paid_credits`, and invokes the same referral
    first-deposit bonus and self-referral reconciliation hooks as Base USDC.
  - Background reconciliation (`reconcileTronDeposits`) persists finalized
    per-account rejections (`below_min_deposit`, `not_creditable`, `invalid_tx`)
    in `prepaid_tron_rejected_txs` so each rejected candidate txid is verified
    at most once across ticks. For `below_min_deposit` rejections, the active
    `min_deposit_credits` threshold is stored alongside the rejection so
    lowering `min_deposit_credits` automatically re-evaluates prior dust
    candidates while permanent rejections (`not_creditable`, `invalid_tx`)
    remain skipped. Reconciliation enforces per-address, per-tick, and
    wall-clock verification budgets so Tron polling cannot stall
    `ChargePrepaidHolds`, x402 reconciliation, or Base deposit scanning.

### SPEC-053-R007 - Watch-only Base USDC per-account HD deposits (`prepaid.base_hd`)

When `prepaid.base_hd.xpub` is configured alongside at least 2 distinct HTTPS
Base RPC endpoints (`prepaid.rpc_urls`), the `base_usdc` rail assigns each
account an immutable per-account watch-only EVM deposit address
(`m/44'/60'/0'/0/{index}`) for `mode: "address"` deposits without changing
shared-`PayTo` `wallet`-mode intents (`POST /v1/balance/deposit-intent` with
`mode: "wallet"`) or EIP-3009 x402 flows:

- **Watch-only `xpub` constraint and immutable address assignment:**
  - `prepaid.base_hd.xpub` MUST accept only a BIP-32 watch-only `xpub` (and MUST
    reject private keys such as `xprv`, `yprv`, `zprv`, `tprv`), MUST use distinct
    BIP-32 `(pubKey, chainCode)` material from `prepaid.tron.xpub`, and
    `min_confirmations` MUST be `0` (default `2`) or `>= 2`.
  - Each account receives at most one immutable, monotonically indexed EIP-55 /
    lowercase `0x` Base address in `prepaid_base_deposit_addresses` (protected
    by no-update and no-delete SQLite triggers). If a derived index collides
    with configured `prepaid.pay_to`, assignment skips ahead cleanly rather than
    stalling `MAX(derivation_index) + 1`, and startup fails closed if
    `prepaid.pay_to` already exists in `prepaid_base_deposit_addresses`.
- **Account discovery and intent response:**
  - `GET /v1/balance` returns `base_hd` (`enabled`, `chain: "base"`,
    `chain_id: 8453`, `asset: "USDC"`, `usdc_contract`, `min_confirmations`,
    `min_deposit_usdc`, `min_deposit_units`, plus `deposit_address` once assigned)
    and rate-limited refreshes of `viewed_at_utc` while keeping top-level
    `deposit_address` (`prepaid.pay_to`) intact for connected-wallet EIP-3009 /
    wallet intents.
  - `POST /v1/balance/deposit-intent` with `rail` empty or `"base_usdc"` and
    `mode: "address"` (and empty `sender_address`) returns an existing assigned
    address without requiring live RPCs, or anchors a new address behind the
    lowest verified RPC head (`paymentStartBlockMin`), returning `201` with
    `dedicated_address: true`, `deposit_address`, `pay_to`, `min_confirmations`,
    `min_deposit_usdc`, `min_deposit_units`, and `status: "open"` without
    requiring an `amount`, imposing x402 `$1-$1000` amount bounds, or
    allocating a 6-decimal `unique_usdc` tag.
- **Dual-RPC consensus, confirmation floor, and batch-tx-safe idempotent crediting:**
  - All configured Base RPCs (`>= 2`) must verify `chain_id == 8453`, agree on
    `receipt.TxHash`, non-empty `receipt.BlockHash`, `block_number`,
    `head - block_number >= min_confirmations` (default `2`, minimum `2`),
    single-sender confirmed Base USDC `Transfer` logs to the account's dedicated
    address (`ParseUSDCTransferReceipt`, rejecting `AuthorizationUsed` x402
    receipts), and `amount_credits >= min_deposit_credits` (default `1_000_000`
    = `$1.00`). Transfers below `min_deposit_credits` return `400 below_min_deposit`.
  - `POST /v1/balance/deposit-tx` without `intent_id` verifies against the
    account's assigned Base HD address first (returning `400 base_address_not_assigned`
    if no address is assigned and shared `PayTo` is disabled); if directed to
    shared `PayTo` while shared `PayTo` direct deposits are open, it falls
    through at `>= 2` confirmations to the legacy shared-`PayTo` path so wallet
    connect flows still work even when `base_hd.min_confirmations > 2`.
  - `CreditBaseHDDeposit` persists idempotently in `prepaid_payments` keyed by
    `("base_hd", tx_hash_lower, pay_to_lower)` so exchange batch withdrawal
    transactions paying multiple users credit each recipient cleanly while
    preventing double-credits, and applies promo/referral bonuses with
    asymmetric self-referral / self-dealing wallet matching
    (`accountVerifiedWalletsTx` vs `accountBaseHDPayersTx`, and
    `loadWalletsForAccountSplit` in FLOP): `tx:base_hd:%` payers of one
    account are intentionally NOT intersected directly against `tx:base_hd:%`
    payers of another account so shared centralized-exchange omnibus hot wallets
    never penalize unrelated buyers, while any verified account wallet
    (`account_payout_wallets`, `account_wallet_links`, `provider_payout_addresses`,
    or non-`base_hd` deposits excluding Stripe) is still matched against `tx:base_hd:%`
    payers alongside GitHub identity checks and capped non-withdrawable
    first-deposit promo bonuses.
  - Bounded background reconciliation (v0.3.6; `reconcileBaseHDDeposits`, 24h watch
    window, 100 addresses/tick, 2s per-address settlement timeout) verifies `chain_id == 8453`
    and looks up transfers for up to 50 watched addresses together (`TransferLogsTo`, one
    `eth_getLogs` per endpoint and range). Each tick first covers the newest 5,000 blocks
    (about 16 minutes at Base's 0.2-second blocks) for every address, so a new deposit is
    credited even while its address still has older blocks to check, then runs up to 6
    catch-up lookups of 5,000 blocks for addresses that were not watched for a while. A
    cursor only moves over contiguous, fully checked blocks. All configured Base RPCs are
    polled with adaptive block-range halving scoped to range/limit RPC errors
    (`discoverBaseHDTransfersAdaptive`). After a failed lookup its addresses are looked up
    in ever smaller groups until a flooded address is alone, and catch-up keeps its own
    share of each tick's time and verifications, so no address can stop deposits to others.
    `TouchBaseHDWatchChecks` rotates waiting addresses first. The scan keeps a
    3-block overlap behind `confirmedTip` alongside an unconditional
    non-skipping watermark on live interruptions (without letting historical
    re-evaluated dust rows freeze forward progress), and re-evaluates
    `below_min_deposit` rows in `prepaid_base_hd_rejected_txs` when
    `min_deposit_credits` is lowered (`ReevaluableBaseHDRejectedTxHashes`), pruning
    settled rows inside `CreditBaseHDDeposit`.

### SPEC-053-R008 - Monthly affiliate payouts sent by hand

From `affiliate.new_terms_since_utc` on, staff pay affiliate commission in Base
USDC once per UTC month. The coordinator keeps the books and never sends money;
`POST /v1/payout/withdraw` stays closed.

- **Who:** accounts with at least `min_payout_credits` (default 50 USDC) of
  available commission after anything they owe back, a bound payout wallet, and
  no active freeze or closure. An account gets at most one payout per month.
- **Operator API** (`/admin/affiliate/payouts`, operator key): `GET` lists the
  accounts to pay, those waiting and why, and the prepared and closed payouts.
  `POST` prepares a payout, `POST .../{id}/paid` closes it with its transfer,
  and `POST .../{id}/cancel` undoes one that was never sent.
- **Prepare** MUST take the whole available commission, rounded down to a cent,
  out of the available balance in one transaction, so it cannot also be converted
  to credit. The amount and wallet of a payout MUST NOT change afterwards.
- **Paid** MUST be recorded only after at least 2 Base RPC endpoints agree on a
  confirmed USDC transfer of the exact amount from the given address to the
  wallet. A transfer pays a wallet only once. If it cannot be checked, nothing
  is recorded.
- **Cancel** gives the amount back to the available balance, less commission
  that was returned in the meantime and commission of referrals blocked since. What
  a blocked referral owes, then or later, is settled with its own withheld part
  first, also when the block comes after the cancellation. The debt of a
  referral in a prepared payout waits until it is closed, and commission needed
  to cover it cannot be converted.
  A prepared payout shows both, and whether the account is under review; staff
  MUST cancel such a payout instead of sending it.
- Commission returned after it was paid out is owed and taken from later
  commission. A prepared payout blocks closing the account, and that MUST NOT be
  waived.

### Partner applications (v0.3.5)

`GET` and `POST /v1/affiliate/program/application` let a signed-in account read
and submit its own partner applications, under the same key, rate, in-flight and
`no-store` rules as the program stats API below. They exist only while
`partners.enabled` is true.

- **Opening:** `partners.application_terms_version` names the partner terms an
  applicant MUST accept. While it is empty (the default), `GET` reports
  `open: false` and `POST` returns `403 applications_closed`. A `POST` naming any
  other version returns `409 terms_not_accepted`.
- **Paths:** `api_reseller` is recorded as `accepted` at once and MUST NOT change
  any price, limit or permission. `unlimited` is recorded as `in_review`.
- **One per path:** an account holds at most one application per path that is not
  `rejected`. Submitting `api_reseller` again updates it, and
  `partner_application_terms` keeps when each terms version was first accepted; on `unlimited` a second
  submission returns `409 application_exists`, and an enrolled partner
  without one gets `409 already_partner`.
- **Decisions** are operator-only (`POST /admin/partners/applications/{id}/approve`
  and `/reject`) and need `decided_by`, a name the operator tool supplies for the
  record; it is not proof of identity. Approval requires the agreed code,
  share (at least 1 bps) and term; there are no default terms. It MUST create the
  partner and mark the application `approved` in one transaction. Repeating the
  same decision changes nothing; a different one returns
  `409 application_not_in_review`. A partner the operator creates or changes
  directly under `/admin/partners` approves its application in review on the
  partner's terms, once the partner is enabled with a share of at least 1 bps.
  It is recorded with `decided_by` `(direct enrollment)`, and approving it later
  gets the same `409`.
- **Operator list:** `GET /admin/partners/applications` returns up to 100, newest
  first, filtered by `status`. `next_before` is the `before` value of the next
  page, or `0` on the last. `applications` is a reserved partner code.
- **Privacy:** applicants never receive the operator's name or note. Submitted
  text is plain text: tabs become spaces, other control characters are refused
  except line breaks in the long texts, and text-direction and
  invisible characters are removed, except joiners and variation selectors, which
  some scripts and emoji need (a website keeps no joiners). Clients
  MUST NOT render a submitted website as a link.

### Read-Only Partner Program Stats API

When `partners.enabled` is true, authenticated enrolled partners can query
read-only aggregate stats under `/v1/affiliate/program/{me,summary,statements,timeseries}`:

- **Authorization & gateway controls:** Requires an unrestricted account API key
  (restricted keys receive `403 program_restricted_key`; ephemeral tokens are
  rejected). Enforces `15` RPM per account (using a non-nil fallback limiter if
  `plansLimits` is unset), max `2` concurrent in-flight requests per account,
  allowlisted query parameters capped at `32` bytes (`400 invalid_request` when
  exceeded), a `256 KiB` upstream response cap, and `Cache-Control: no-store` on
  every response including errors.
- **Privacy invariant:** Responses contain only aggregate counts, cent/credit
  rollups, terms, and ready-to-use `?ref=<code>` links. End-user account IDs,
  emails, API keys, Stripe invoice IDs, and per-invoice line items are never
  returned.
- **Timeseries vs statements semantics:** `/v1/affiliate/program/timeseries`
  reports net-non-voided retroactive invoice activity bucketed by UTC date (for
  trend charts; later refunds/disputes/revocations remove the affected slice from
  its historical bucket), whereas `/v1/affiliate/program/statements` is the
  authoritative append-only clawback and payout ledger.
- **Self-referral identity & card-fingerprint parity:** In addition to
  `account_id`, GitHub user ID (`account_github_links`), and asymmetric wallet
  matching, self-referral detection (`checkSelfReferralTx` and batched
  `loadPartnerSelfRefSetTx`) checks verified Google OAuth subject IDs
  (`account_google_links`, synced from gateway-verified
  `X-MacProvider-Google-User-ID`) and Stripe card fingerprints captured on paid
  Unlimited invoices and seat upgrades (`account_card_fingerprints`, unioned
  with `unlimited_trial_fingerprints`). Missing or non-card fingerprints never
  block paid invoice settlement.
