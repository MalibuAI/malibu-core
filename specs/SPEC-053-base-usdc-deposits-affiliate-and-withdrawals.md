# SPEC-053 - Base USDC Direct Deposits, Promo Credits, Affiliate Revshare, and Payout Account Surface

**Version:** 0.1.0
Status: draft
Owner: @Augustas11
Issue: https://github.com/Augustas11/macprovider/issues/2710

```json
{
  "spec_id": "SPEC-053",
  "title": "Base USDC Direct Deposits, Promo Credits, Affiliate Revshare, and Payout Account Surface",
  "version": "0.1.0",
  "path": "specs/SPEC-053-base-usdc-deposits-affiliate-and-withdrawals.md",
  "status": "draft",
  "owner": "@Augustas11",
  "authority_domains": ["base-usdc-affiliate-and-withdrawals"],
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

This specification extends SPEC-052 and SPEC-005 with four Base-native USDC
capabilities:

1. Direct ERC-20 USDC deposits on Base (`chainId = 8453`) with cryptographic
   sender proof (`wallet` mode) or unique micro-USDC tag matching (`address`
   mode).
2. Non-withdrawable promotional credit balances (`promo_credits`) consumed
   strictly before paid Base USDC on both fleet and routed inference.
3. Margin-capped lifetime Base USDC affiliate commissions with first-touch
   attribution, self-referral prevention, and a 7-day settlement hold.
4. EIP-712 account payout wallet binding (`malibu-payout`) and read-only
   Console payout summary for eligible Apple Silicon / NVIDIA node providers
   and affiliate earners (`POST /v1/payout/withdraw` fails closed with `503`
   until integrated into SPEC-016's payout runner).

Out of scope: card/fiat rails, non-Base chains, unverified off-chain credits,
and automated hot-wallet withdrawal execution (deferred to the follow-up
SPEC-016 payout runner integration).

## 2. Dependencies and authority

SPEC-053 owns `base-usdc-affiliate-and-withdrawals`, including the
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
- Promo spend MUST NEVER earn affiliate commissions.

### SPEC-053-R003 - Margin-capped affiliate revshare and anti-abuse

- First-touch referral attribution is immutable once set, rejects self-referrals
  (same account, same GitHub user, shared funding/payout wallet, or circular
  rings of any length), and rejects retroactive attribution on already-funded
  accounts.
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

### SPEC-053-R004 - Account payout wallet binding (EIP-712)

- `POST /v1/payout/wallet-challenge` and `POST /v1/payout/wallet` bind a Base
  payout address per account in `account_payout_wallets` using EIP-712
  `AccountPayoutWalletBinding(string accountId,address address,string chain,bytes32 nonce,uint64 tsUtc)`
  under SPEC-053's domain `(name="malibu-payout", version="1", chainId=8453, verifyingContract=<payout hot wallet>)`.
- Binding MUST fail closed with `503` if `verifyingContract` is unset, and MUST
  reject the zero address and the Base USDC contract address.

### SPEC-053-R005 - Hardware-verified payout summary and withdrawal gate

- Node withdrawal eligibility requires verified Apple Silicon (`apple_silicon`)
  or NVIDIA (`nvidia`) hardware (`AdmittedChipNormalized` only; self-reported
  heartbeat chips and offline providers with no persisted verified hardware
  class MUST NOT default to eligible).
- `GET /v1/payout/summary` exposes read-only node ready/pending earnings,
  affiliate available/pending USDC, bound EIP-712 wallet, and
  `payouts_enabled: false`.
- `POST /v1/payout/withdraw` fails closed with `503 payouts_disabled` without
  mutating `ledger_payout_ready` or `affiliate_ledger` until the follow-up
  SPEC-016 payout runner integration lands.
