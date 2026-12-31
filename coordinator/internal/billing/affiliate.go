package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const affiliateSchema = `
CREATE TABLE IF NOT EXISTS affiliate_profiles (
    account_id TEXT PRIMARY KEY,
    code TEXT NOT NULL UNIQUE,
    is_vanity INTEGER NOT NULL DEFAULT 0 CHECK(is_vanity IN (0,1)),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ap_code ON affiliate_profiles(code);

-- Generated default codes an account handed out before its code changed. They
-- keep resolving to the account, so links in circulation still credit it.
CREATE TABLE IF NOT EXISTS affiliate_code_aliases (
    code TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_aca_account ON affiliate_code_aliases(account_id);

CREATE TABLE IF NOT EXISTS account_github_links (
    account_id TEXT PRIMARY KEY,
    github_user_id INTEGER NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agl_github ON account_github_links(github_user_id);

CREATE TABLE IF NOT EXISTS affiliate_click_counts (
    code TEXT NOT NULL,
    day TEXT NOT NULL,
    clicks INTEGER NOT NULL DEFAULT 0 CHECK(clicks >= 0),
    PRIMARY KEY(code, day)
);

CREATE TABLE IF NOT EXISTS affiliate_attributions (
    referred_account_id TEXT PRIMARY KEY,
    referrer_account_id TEXT NOT NULL,
    referral_code TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'link',
    attributed_at_utc TEXT NOT NULL,
    expires_at_utc TEXT NOT NULL,
    blocked_reason TEXT NOT NULL DEFAULT '',
    first_deposit_bonus_granted INTEGER NOT NULL DEFAULT 0 CHECK(first_deposit_bonus_granted IN (0,1)),
    CHECK(referred_account_id <> referrer_account_id)
);
CREATE INDEX IF NOT EXISTS idx_aa_referrer ON affiliate_attributions(referrer_account_id, blocked_reason);

CREATE TABLE IF NOT EXISTS affiliate_ledger (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    referrer_account_id TEXT NOT NULL,
    referred_account_id TEXT NOT NULL,
    source_type TEXT NOT NULL CHECK(source_type IN ('fleet','routed')),
    source_ref_id TEXT NOT NULL UNIQUE,
    model TEXT NOT NULL DEFAULT '',
    paid_spend_credits INTEGER NOT NULL CHECK(paid_spend_credits > 0),
    net_margin_credits INTEGER NOT NULL CHECK(net_margin_credits >= 0),
    rate_bps INTEGER NOT NULL CHECK(rate_bps >= 0),
    commission_credits INTEGER NOT NULL CHECK(commission_credits >= 0),
    settled_credits INTEGER NOT NULL DEFAULT 0 CHECK(settled_credits >= 0 AND settled_credits <= commission_credits),
    tier_at_accrual TEXT NOT NULL CHECK(tier_at_accrual IN ('starter','partner')),
    status TEXT NOT NULL CHECK(status IN ('pending','available','converted','void')),
    accrued_at_utc TEXT NOT NULL,
    mature_at_utc TEXT NOT NULL,
    settled_at_utc TEXT NULL,
    settlement_ref TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_al_referrer_status ON affiliate_ledger(referrer_account_id, status, id);
CREATE INDEX IF NOT EXISTS idx_al_pending_mature ON affiliate_ledger(mature_at_utc) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_al_referred ON affiliate_ledger(referred_account_id, status);

CREATE TABLE IF NOT EXISTS affiliate_credit_conversions (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    commission_credits INTEGER NOT NULL CHECK(commission_credits > 0),
    promo_credits_granted INTEGER NOT NULL CHECK(promo_credits_granted >= commission_credits),
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_acc_account ON affiliate_credit_conversions(account_id, created_at_utc);
CREATE TRIGGER IF NOT EXISTS affiliate_credit_conversions_no_update
BEFORE UPDATE ON affiliate_credit_conversions BEGIN SELECT RAISE(ABORT, 'affiliate_credit_conversions is append-only'); END;
CREATE TRIGGER IF NOT EXISTS affiliate_credit_conversions_no_delete
BEFORE DELETE ON affiliate_credit_conversions BEGIN SELECT RAISE(ABORT, 'affiliate_credit_conversions is append-only'); END;

CREATE TABLE IF NOT EXISTS account_payout_wallets (
    account_id TEXT PRIMARY KEY,
    wallet_address TEXT NOT NULL,
    chain TEXT NOT NULL DEFAULT 'base-mainnet',
    nonce TEXT NOT NULL,
    sig_hex TEXT NOT NULL,
    digest_hex TEXT NOT NULL,
    bound_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_apw_wallet ON account_payout_wallets(lower(wallet_address));

CREATE TABLE IF NOT EXISTS account_payout_wallet_nonces (
    nonce TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    wallet_address TEXT NOT NULL,
    issued_at_utc TEXT NOT NULL,
    expires_at_utc TEXT NOT NULL,
    used_at_utc TEXT NULL
);

CREATE TABLE IF NOT EXISTS provider_verified_hardware (
    provider_id TEXT PRIMARY KEY,
    hardware_class TEXT NOT NULL CHECK(hardware_class IN ('apple_silicon','nvidia','other')),
    updated_at_utc TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS account_wallet_links (
    account_id TEXT NOT NULL,
    chain TEXT NOT NULL CHECK(chain IN ('evm','solana')),
    wallet_address TEXT NOT NULL,
    wallet_key TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY (account_id, chain, wallet_key)
);
CREATE INDEX IF NOT EXISTS idx_awl_wallet ON account_wallet_links(chain, wallet_key);

CREATE TABLE IF NOT EXISTS account_google_links (
    account_id TEXT NOT NULL,
    google_user_id TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY (account_id, google_user_id)
);
CREATE INDEX IF NOT EXISTS idx_agl_google ON account_google_links(google_user_id);

CREATE TABLE IF NOT EXISTS account_card_fingerprints (
    account_id TEXT NOT NULL,
    card_fingerprint TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'unlimited_paid',
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY (account_id, card_fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_acf_fingerprint ON account_card_fingerprints(card_fingerprint);
`

const (
	// AffiliateAttributionWindow is the 90-day first-touch click attribution window.
	AffiliateAttributionWindow = 90 * 24 * time.Hour
	// NodeMinWithdrawalCredits is $1.00 USDC in micro-USD.
	NodeMinWithdrawalCredits int64 = 1_000_000
	// PayoutChallengeTTL bounds EIP-712 bind-wallet challenge nonces.
	PayoutChallengeTTL = 10 * time.Minute
)

var (
	ErrAffiliateDisabled          = errors.New("affiliate: program is disabled")
	ErrAffiliateInvalidCode       = errors.New("affiliate: referral code must be 3-32 lowercase letters, digits, hyphens, or underscores")
	ErrAffiliateCodeTaken         = errors.New("affiliate: referral code is already claimed")
	ErrAffiliateNameLimit         = errors.New("affiliate: account holds the maximum number of custom names")
	ErrAffiliateNameReserved      = errors.New("affiliate: custom name looks official")
	ErrAffiliatePartnerRequired   = errors.New("affiliate: partner tier required to claim a custom vanity slug")
	ErrAffiliateSelfReferral      = errors.New("affiliate: self-referrals are not permitted")
	ErrAffiliateAlreadyActive     = errors.New("affiliate: existing funded accounts cannot be retroactively attributed")
	ErrAffiliateNotFound          = errors.New("affiliate: referral code not found")
	ErrAffiliateInsufficientFunds = errors.New("affiliate: insufficient balance")
	ErrWithdrawalChallengeInvalid = errors.New("payout: wallet challenge is invalid or expired")
	// ErrAccountPayoutWalletAlreadyBound is returned when an account already
	// has a different payout wallet bound. A bound wallet is not replaced
	// through BindAccountPayoutWallet.
	ErrAccountPayoutWalletAlreadyBound = errors.New("payout: a different payout wallet is already bound")
)

var referralCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,30}[a-z0-9]$`)
var googleUserIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
var cardFingerprintPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

var reservedReferralSlugs = map[string]bool{
	"admin": true, "api": true, "app": true, "affiliate": true, "affiliates": true,
	"auth": true, "balance": true, "billing": true, "blog": true, "cdn": true,
	"console": true, "dashboard": true, "docs": true, "ehbp": true, "help": true,
	"host": true, "keys": true, "login": true, "logout": true, "mail": true,
	"malibu": true, "models": true, "network": true, "null": true, "oauth": true,
	"pricing": true, "privacy": true, "root": true, "settings": true, "signup": true,
	"status": true, "support": true, "team": true, "terms": true, "undefined": true,
	"v1": true, "wallet": true, "www": true,
}

// AffiliateConfig is re-exported for callers coordinating billing + affiliate settings.
type AffiliateConfig = config.AffiliateConfig

// AffiliateProfile describes an account's referral code and share link.
type AffiliateProfile struct {
	AccountID    string
	Code         string
	IsVanity     bool
	CreatedAtUTC string
	UpdatedAtUTC string
}

// AffiliateAttribution links a referred account to its lifetime first-touch referrer.
type AffiliateAttribution struct {
	ReferredAccountID        string
	ReferrerAccountID        string
	ReferralCode             string
	Source                   string
	AttributedAtUTC          string
	ExpiresAtUTC             string
	BlockedReason            string
	FirstDepositBonusGranted bool
}

// AffiliateLedgerEntry represents one accrual row in affiliate_ledger.
type AffiliateLedgerEntry struct {
	ID                int64  `json:"id"`
	ReferrerAccountID string `json:"-"`
	ReferredAccountID string `json:"referred_account_id"`
	SourceType        string `json:"source_type"`
	Model             string `json:"model"`
	PaidSpendCredits  int64  `json:"paid_spend_credits"`
	NetMarginCredits  int64  `json:"net_margin_credits"`
	RateBps           int64  `json:"rate_bps"`
	CommissionCredits int64  `json:"commission_credits"`
	SettledCredits    int64  `json:"settled_credits"`
	RemainingCredits  int64  `json:"remaining_credits"`
	TierAtAccrual     string `json:"tier_at_accrual"`
	Status            string `json:"status"`
	AccruedAtUTC      string `json:"accrued_at_utc"`
	MatureAtUTC       string `json:"mature_at_utc"`
	SettledAtUTC      string `json:"settled_at_utc,omitempty"`
}

// AffiliateConversion records a +10% credit conversion from matured commission.
type AffiliateConversion struct {
	ID                  string `json:"id"`
	CommissionCredits   int64  `json:"commission_credits"`
	PromoCreditsGranted int64  `json:"promo_credits_granted"`
	CreatedAtUTC        string `json:"created_at_utc"`
}

// AffiliateDashboard contains all metrics and controls for the Console Referrals tab.
type AffiliateDashboard struct {
	Enabled                  bool                       `json:"enabled"`
	Code                     string                     `json:"code"`
	IsVanity                 bool                       `json:"is_vanity"`
	ShareURL                 string                     `json:"share_url"`
	Tier                     string                     `json:"tier"`
	FleetBps                 int64                      `json:"fleet_bps"`
	RoutedBps                int64                      `json:"routed_bps"`
	MaxNetMarginShareBps     int64                      `json:"max_net_margin_share_bps"`
	FirstDepositBonusBps     int64                      `json:"first_deposit_bonus_bps"`
	FirstDepositBonusCap     int64                      `json:"first_deposit_bonus_cap_credits"`
	CreditConversionBonusBps int64                      `json:"credit_conversion_bonus_bps"`
	MinWithdrawalCredits     int64                      `json:"min_withdrawal_credits"`
	SettlementHoldDays       int                        `json:"settlement_hold_days"`
	PartnerThreshold         int                        `json:"partner_threshold"`
	CanClaimVanity           bool                       `json:"can_claim_vanity"`
	CustomNamesLeft          int                        `json:"custom_names_left"`
	Clicks                   int64                      `json:"clicks"`
	Signups                  int64                      `json:"signups"`
	ActivePayingReferrals    int                        `json:"active_paying_referrals"`
	PendingCredits           int64                      `json:"pending_credits"`
	AvailableCredits         int64                      `json:"available_credits"`
	ConvertedCredits         int64                      `json:"converted_credits"`
	WithdrawnCredits         int64                      `json:"withdrawn_credits"`
	PreparedPayoutCredits    int64                      `json:"prepared_payout_credits"`
	Payouts                  []AffiliatePayout          `json:"payouts"`
	LifetimeEarnedCredits    int64                      `json:"lifetime_earned_credits"`
	ConvertPreviewCredits    int64                      `json:"convert_preview_credits"`
	AttributedByCode         string                     `json:"attributed_by_code,omitempty"`
	Ledger                   []AffiliateLedgerEntry     `json:"ledger"`
	Conversions              []AffiliateConversion      `json:"conversions"`
	PaygCryptoBps            int64                      `json:"payg_crypto_bps"`
	PaygCardBps              int64                      `json:"payg_card_bps"`
	NewTermsSinceUTC         string                     `json:"new_terms_since_utc"`
	UnlimitedBps             int64                      `json:"unlimited_bps"`
	NewTermsMonths           int                        `json:"new_terms_months"`
	CardHoldDays             int                        `json:"card_hold_days"`
	CommissionLedger         []AffiliateCommissionEntry `json:"commission_ledger"`
	BuyerGifts               BuyerGiftSummary           `json:"buyer_gifts"`
}

// AccountPayoutWallet stores an account's verified EIP-712 Base USDC destination.
type AccountPayoutWallet struct {
	AccountID     string `json:"account_id"`
	WalletAddress string `json:"wallet_address"`
	Chain         string `json:"chain"`
	BoundAtUTC    string `json:"bound_at_utc"`
}

// AccountPayoutWalletChallenge holds a single-use nonce for EIP-712 binding.
type AccountPayoutWalletChallenge struct {
	Nonce        string `json:"nonce"`
	AccountID    string `json:"account_id"`
	Wallet       string `json:"wallet"`
	Chain        string `json:"chain"`
	ExpiresAtUTC string `json:"expires_at_utc"`
}

// AccountPayoutSummary aggregates withdrawable USDC (Apple/NVIDIA nodes + Affiliate USDC).
type AccountPayoutSummary struct {
	Eligible                  bool     `json:"eligible"`
	NodeProviderEligible      bool     `json:"node_provider_eligible"`
	AffiliateEligible         bool     `json:"affiliate_eligible"`
	HardwareClasses           []string `json:"hardware_classes"`
	OwnedProviderIDs          []string `json:"owned_provider_ids"`
	NodeWithdrawableCredits   int64    `json:"node_withdrawable_credits"`
	NodePendingCredits        int64    `json:"node_pending_credits"`
	AffiliateAvailableCredits int64    `json:"affiliate_available_credits"`
	AffiliatePendingCredits   int64    `json:"affiliate_pending_credits"`
	TotalWithdrawableCredits  int64    `json:"total_withdrawable_credits"`
	MinWithdrawalCredits      int64    `json:"min_withdrawal_credits"`
	// AffiliateMonthlyPayouts says commissions are sent once a month by staff.
	AffiliateMonthlyPayouts bool                 `json:"affiliate_monthly_payouts"`
	BoundWallet             *AccountPayoutWallet `json:"bound_wallet,omitempty"`
	RecentWithdrawals       []string             `json:"recent_withdrawals"`
	SpendOrder              []string             `json:"spend_order"`
}

// SetAffiliateConfig sets the runtime affiliate configuration on the store.
func (s *Store) SetAffiliateConfig(cfg config.AffiliateConfig) {
	s.affiliateCfgMu.Lock()
	s.affiliateCfg = cfg.WithDefaults()
	s.affiliateCfgSet = true
	s.affiliateCfgMu.Unlock()
}

// AffiliateConfig returns the active affiliate configuration.
func (s *Store) AffiliateConfig() config.AffiliateConfig {
	s.affiliateCfgMu.RLock()
	cfg := s.affiliateCfg
	set := s.affiliateCfgSet
	s.affiliateCfgMu.RUnlock()
	if !set {
		return config.DefaultAffiliateConfig()
	}
	return cfg.WithDefaults()
}

func (s *Store) ensureAffiliateTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, affiliateSchema+affiliateCommissionSchema+affiliateQueueSchema+affiliateBuyerGiftSchema+affiliatePayoutSchema); err != nil {
		return fmt.Errorf("affiliate schema: %w", err)
	}
	return nil
}

// NormalizeReferralCode canonicalizes and validates a referral code or vanity slug.
func NormalizeReferralCode(raw string) (string, error) {
	code := strings.ToLower(strings.TrimSpace(raw))
	if !referralCodePattern.MatchString(code) {
		return "", ErrAffiliateInvalidCode
	}
	if strings.Contains(code, "--") || strings.Contains(code, "__") {
		return "", ErrAffiliateInvalidCode
	}
	if reservedReferralSlugs[code] {
		return "", ErrAffiliateInvalidCode
	}
	return code, nil
}

// generatedReferralCodePattern matches the codes generateDefaultReferralCode makes.
var generatedReferralCodePattern = regexp.MustCompile(`^mb[0-9a-f]{8}$`)

// referralCodeOwnerQ resolves a normalized referral code, current or retired,
// to the account it credits. It returns "" when nobody holds the code.
func referralCodeOwnerQ(ctx context.Context, q allowanceDB, code string) (string, error) {
	var owner string
	err := q.QueryRowContext(ctx, `
SELECT account_id FROM affiliate_profiles WHERE code = ?1
UNION ALL
SELECT account_id FROM affiliate_code_aliases WHERE code = ?1
LIMIT 1`, code).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("affiliate: lookup code owner: %w", err)
	}
	return owner, nil
}

// accountClickCodes selects the click rows of one account: its current code (?1)
// and the retired codes of the account (?2).
const accountClickCodes = `(code = ?1 OR code IN (SELECT code FROM affiliate_code_aliases WHERE account_id = ?2))`

// retireGeneratedCodeTx keeps an account's generated code resolving to it after
// newCode replaces it. Custom codes are not kept here: this path does not limit
// how many an account claims, so keeping each would let it hold names it no
// longer uses. ClaimVanityCode keeps them once newTermsStarted limits them.
func retireGeneratedCodeTx(ctx context.Context, conn *sql.Conn, accountID, newCode, stamp string) error {
	prof, found, err := loadAffiliateProfile(ctx, conn, accountID)
	if err != nil {
		return err
	}
	if !found || prof.Code == newCode || !generatedReferralCodePattern.MatchString(prof.Code) {
		return nil
	}
	return insertCodeAliasTx(ctx, conn, prof.Code, accountID, stamp)
}

func insertCodeAliasTx(ctx context.Context, conn *sql.Conn, code, accountID, stamp string) error {
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_code_aliases (code, account_id, created_at_utc)
VALUES (?, ?, ?)
ON CONFLICT(code) DO NOTHING`, code, accountID, stamp); err != nil {
		return fmt.Errorf("affiliate: retire code: %w", err)
	}
	return nil
}

// maxCustomNames is how many custom names one account can hold. Each keeps
// crediting it after a change, so a published link never breaks or moves to
// someone else.
const maxCustomNames = 3

// newTermsStarted reports whether the limited-term program has started. From
// then on every account may claim a custom name and payouts are open.
func newTermsStarted(cfg config.AffiliateConfig, now time.Time) bool {
	since, ok := parseStamp(cfg.NewTermsSinceUTC)
	return ok && !now.Before(since)
}

// officialLookingName reports whether a new custom name could pass as ours.
func officialLookingName(slug string) bool {
	plain := foldLookalikes(slug)
	for _, w := range []string{"malibu", "official", "support"} {
		if strings.Contains(plain, foldLookalikes(w)) {
			return true
		}
	}
	for _, names := range []map[string]bool{reservedReferralSlugs, officialNames} {
		for w := range names {
			if plain == foldLookalikes(w) {
				return true
			}
		}
	}
	return false
}

// foldLookalikes maps characters that read alike to one form.
func foldLookalikes(s string) string {
	s = strings.NewReplacer("-", "", "_", "").Replace(s)
	return strings.NewReplacer("rn", "m", "0", "o", "1", "i", "l", "i", "3", "e", "4", "a", "5", "s").Replace(s)
}

var officialNames = map[string]bool{
	"careers": true, "contact": true, "legal": true, "news": true, "partner": true, "partners": true,
	"pass": true, "passplus": true, "payment": true, "payments": true, "refund": true, "refunds": true,
	"security": true, "staff": true, "unlimited": true,
}

// customNamesLeftQ returns how many more custom names an account can claim.
func customNamesLeftQ(ctx context.Context, q allowanceDB, accountID string) (int, error) {
	rows, err := q.QueryContext(ctx, `
SELECT code FROM affiliate_profiles WHERE account_id = ?1
UNION
SELECT code FROM affiliate_code_aliases WHERE account_id = ?1`, accountID)
	if err != nil {
		return 0, fmt.Errorf("affiliate: count custom names: %w", err)
	}
	left := maxCustomNames
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !generatedReferralCodePattern.MatchString(code) {
			left--
		}
	}
	return max(left, 0), errors.Join(rows.Err(), rows.Close())
}

func generateDefaultReferralCode() (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "mb" + hex.EncodeToString(raw[:]), nil
}

func generateRandomID(prefix string) (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func generateNonce32Hex() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(raw[:]), nil
}

func syncAccountGitHubTx(ctx context.Context, conn *sql.Conn, accountID string, githubUserID int64, now time.Time) error {
	if accountID == "" || githubUserID <= 0 {
		return nil
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO account_github_links (account_id, github_user_id, updated_at_utc)
VALUES (?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    github_user_id = excluded.github_user_id,
    updated_at_utc = excluded.updated_at_utc`,
		accountID, githubUserID, stamp); err != nil {
		return fmt.Errorf("affiliate: sync github link: %w", err)
	}
	return nil
}

// SyncAccountGitHub links a gateway buyer account to its verified GitHub user ID
// so self-referral and node ownership checks stay consistent across requests.
func (s *Store) SyncAccountGitHub(ctx context.Context, accountID string, githubUserID int64, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || githubUserID <= 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Fast-path repeat requests once the link already holds this GitHub user
	// ID so steady-state syncs avoid acquiring a SQLite write lock.
	var existing int
	if qErr := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM account_github_links WHERE account_id = ? AND github_user_id = ?)`,
		accountID, githubUserID).Scan(&existing); qErr == nil && existing == 1 {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now)
	})
}

func syncAccountGoogleTx(ctx context.Context, conn *sql.Conn, accountID, googleUserID string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	googleUserID = strings.TrimSpace(googleUserID)
	if accountID == "" || googleUserID == "" {
		return nil
	}
	if !googleUserIDPattern.MatchString(googleUserID) {
		return fmt.Errorf("affiliate: invalid google user id")
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO account_google_links (account_id, google_user_id, updated_at_utc)
VALUES (?, ?, ?)`,
		accountID, googleUserID, stamp)
	if err != nil {
		return fmt.Errorf("affiliate: sync google link: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	}
	return nil
}

// SyncAccountGoogle links a gateway buyer account to its verified Google OAuth
// subject ID (append-only so switching/unlinking never erases prior evidence)
// and retroactively reconciles self-referrals when a new link is inserted.
func (s *Store) SyncAccountGoogle(ctx context.Context, accountID, googleUserID string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	googleUserID = strings.TrimSpace(googleUserID)
	if accountID == "" || googleUserID == "" {
		return nil
	}
	if !googleUserIDPattern.MatchString(googleUserID) {
		return fmt.Errorf("affiliate: invalid google user id")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Fast-path repeat requests once this (account_id, google_user_id) row exists
	// so steady-state reads avoid acquiring a SQLite write lock.
	var existing int
	if qErr := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM account_google_links WHERE account_id = ? AND google_user_id = ?)`,
		accountID, googleUserID).Scan(&existing); qErr == nil && existing == 1 {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return syncAccountGoogleTx(ctx, conn, accountID, googleUserID, now)
	})
}

// recordAccountCardFingerprintTx stores a Stripe card fingerprint captured on a
// paid Unlimited invoice or seat upgrade (append-only). Missing or malformed
// fingerprints are ignored so paid invoice settlement never fails on non-card
// payment methods. New (account_id, card_fingerprint) pairs trigger
// retroactive self-referral reconciliation.
func recordAccountCardFingerprintTx(ctx context.Context, conn *sql.Conn, accountID, rawFingerprint, source string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	fp := strings.TrimSpace(rawFingerprint)
	if accountID == "" || fp == "" || !cardFingerprintPattern.MatchString(fp) {
		return nil
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = "unlimited_paid"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO account_card_fingerprints (account_id, card_fingerprint, source, updated_at_utc)
VALUES (?, ?, ?, ?)`,
		accountID, fp, source, stamp)
	if err != nil {
		return fmt.Errorf("affiliate: record card fingerprint: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return reconcileAccountSelfReferralsTx(ctx, conn, accountID)
	}
	return nil
}

func accountCardFingerprintsTx(ctx context.Context, q allowanceDB, accountID string) (map[string]bool, error) {
	fps := map[string]bool{}
	rows, err := q.QueryContext(ctx, `
SELECT DISTINCT card_fingerprint FROM account_card_fingerprints
 WHERE account_id = ? AND card_fingerprint <> ''
UNION
SELECT DISTINCT card_fingerprint FROM unlimited_trial_fingerprints
 WHERE account_id = ? AND card_fingerprint <> ''`, accountID, accountID)
	if err != nil {
		return nil, fmt.Errorf("affiliate: query card fingerprints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, err
		}
		if fp != "" {
			fps[fp] = true
		}
	}
	return fps, rows.Err()
}

func ensureAffiliateProfileTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) (AffiliateProfile, error) {
	var prof AffiliateProfile
	var isVanity int
	err := conn.QueryRowContext(ctx, `
SELECT account_id, code, is_vanity, created_at_utc, updated_at_utc
  FROM affiliate_profiles
 WHERE account_id = ?`, accountID).Scan(&prof.AccountID, &prof.Code, &isVanity, &prof.CreatedAtUTC, &prof.UpdatedAtUTC)
	if err == nil {
		prof.IsVanity = isVanity == 1
		return prof, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AffiliateProfile{}, fmt.Errorf("affiliate: profile lookup: %w", err)
	}

	stamp := now.UTC().Format(time.RFC3339Nano)
	for range 8 {
		code, err := generateDefaultReferralCode()
		if err != nil {
			return AffiliateProfile{}, fmt.Errorf("affiliate: generate code: %w", err)
		}
		// No row is inserted when the code is taken, as a current or a retired
		// code; either way the next attempt draws a new one.
		res, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc)
SELECT ?1, ?2, 0, ?3, ?3
 WHERE NOT EXISTS (SELECT 1 FROM affiliate_code_aliases WHERE code = ?2)
ON CONFLICT(code) DO NOTHING`,
			accountID, code, stamp)
		if err != nil {
			return AffiliateProfile{}, fmt.Errorf("affiliate: insert profile: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return AffiliateProfile{
				AccountID:    accountID,
				Code:         code,
				IsVanity:     false,
				CreatedAtUTC: stamp,
				UpdatedAtUTC: stamp,
			}, nil
		}
	}
	return AffiliateProfile{}, fmt.Errorf("affiliate: could not allocate unique code")
}

// RecordAffiliateClick increments the daily click counter for an existing referral code.
// Unknown codes are ignored cleanly without exposing oracle errors.
func (s *Store) RecordAffiliateClick(ctx context.Context, rawCode string, now time.Time) (bool, error) {
	if !s.AffiliateConfig().Enabled {
		return false, ErrAffiliateDisabled
	}
	code, err := NormalizeReferralCode(rawCode)
	if err != nil {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	day := now.UTC().Format("2006-01-02")
	owner, err := referralCodeOwnerQ(ctx, s.db, code)
	if err != nil {
		return false, err
	}
	if owner == "" {
		return false, nil
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO affiliate_click_counts (code, day, clicks)
VALUES (?, ?, 1)
ON CONFLICT(code, day) DO UPDATE SET clicks = clicks + 1`,
		code, day); err != nil {
		return false, fmt.Errorf("affiliate: click insert: %w", err)
	}
	return true, nil
}

func tableExistsTx(ctx context.Context, q allowanceDB, name string) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// accountVerifiedWalletsTx collects wallet addresses verified as controlled by accountID
// (explicit links, payout wallets, provider payout wallets, and non-HD deposit payers).
// Dedicated Base HD (`tx:base_hd:%`) and Tron (`tx:tron_trc20:%`) payers are intentionally
// kept separate so shared exchange omnibus hot wallets do not falsely link unrelated buyers.
func accountVerifiedWalletsTx(ctx context.Context, q allowanceDB, accountID string) (map[string]bool, error) {
	wallets := map[string]bool{}
	rows, err := q.QueryContext(ctx, `
SELECT DISTINCT lower(payer) FROM prepaid_payments
 WHERE account_id = ?
   AND COALESCE(payer, '') != ''
   AND lower(payer) <> 'stripe'
   AND COALESCE(nonce, '') NOT LIKE 'tx:base_hd:%'
   AND COALESCE(nonce, '') NOT LIKE 'tx:tron_trc20:%'
   AND COALESCE(nonce, '') NOT LIKE 'stripe:%'
   AND COALESCE(nonce, '') NOT LIKE 'tx:stripe:%'
UNION
SELECT DISTINCT lower(wallet_address) FROM account_payout_wallets WHERE account_id = ?
UNION
SELECT DISTINCT wallet_key FROM account_wallet_links WHERE account_id = ?
UNION
SELECT wallet_key FROM account_payer_wallets WHERE account_id = ?`, accountID, accountID, accountID, accountID)
	if err != nil {
		return nil, fmt.Errorf("affiliate: query account wallets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			return nil, err
		}
		if w != "" {
			wallets[w] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var ghID sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ?`, accountID).Scan(&ghID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if ghID.Valid && ghID.Int64 > 0 {
		hasOwnership, err := tableExistsTx(ctx, q, "provider_ownership")
		if err != nil {
			return nil, err
		}
		hasPayoutAddrs, err := tableExistsTx(ctx, q, "provider_payout_addresses")
		if err != nil {
			return nil, err
		}
		if hasOwnership && hasPayoutAddrs {
			prows, err := q.QueryContext(ctx, `
SELECT DISTINCT lower(ppa.address)
  FROM provider_payout_addresses ppa
  JOIN provider_ownership po ON po.provider_id = ppa.provider_id
 WHERE po.github_user_id = ?`, ghID.Int64)
			if err != nil {
				return nil, fmt.Errorf("affiliate: query provider wallets: %w", err)
			}
			defer prows.Close()
			for prows.Next() {
				var w string
				if err := prows.Scan(&w); err != nil {
					return nil, err
				}
				if w != "" {
					wallets[w] = true
				}
			}
			if err := prows.Err(); err != nil {
				return nil, err
			}
		}
	}
	return wallets, nil
}

// accountBaseHDPayersTx returns sender addresses from dedicated Base HD deposits (`tx:base_hd:%`),
// which may represent either a user's personal wallet or a shared exchange omnibus wallet.
func accountBaseHDPayersTx(ctx context.Context, q allowanceDB, accountID string) (map[string]bool, error) {
	payers := map[string]bool{}
	rows, err := q.QueryContext(ctx, `
SELECT DISTINCT lower(payer) FROM prepaid_payments
 WHERE account_id = ? AND COALESCE(nonce, '') LIKE 'tx:base_hd:%' AND COALESCE(payer, '') != ''`, accountID)
	if err != nil {
		return nil, fmt.Errorf("affiliate: query base hd payers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			return nil, err
		}
		if w != "" {
			payers[w] = true
		}
	}
	return payers, rows.Err()
}

func walletsOverlap(a, b map[string]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for w := range a {
		if b[w] {
			return true
		}
	}
	return false
}

func checkSelfReferralTx(ctx context.Context, q allowanceDB, referrerAccountID, referredAccountID string) (string, error) {
	if referrerAccountID == referredAccountID {
		return "same_account", nil
	}
	var refGH, buyerGH sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ?`, referrerAccountID).Scan(&refGH); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err := q.QueryRowContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ?`, referredAccountID).Scan(&buyerGH); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if refGH.Valid && buyerGH.Valid && refGH.Int64 > 0 && refGH.Int64 == buyerGH.Int64 {
		return "shared_github_identity", nil
	}

	var sharedGG int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1 FROM account_google_links a
      JOIN account_google_links b ON b.google_user_id = a.google_user_id
     WHERE a.account_id = ?1 AND b.account_id = ?2 AND a.google_user_id <> ''
)`, referrerAccountID, referredAccountID).Scan(&sharedGG); err != nil {
		return "", err
	}
	if sharedGG == 1 {
		return "shared_google_identity", nil
	}

	refCards, err := accountCardFingerprintsTx(ctx, q, referrerAccountID)
	if err != nil {
		return "", err
	}
	if len(refCards) > 0 {
		buyerCards, err := accountCardFingerprintsTx(ctx, q, referredAccountID)
		if err != nil {
			return "", err
		}
		if walletsOverlap(refCards, buyerCards) {
			return "shared_card_fingerprint", nil
		}
	}

	refVerified, err := accountVerifiedWalletsTx(ctx, q, referrerAccountID)
	if err != nil {
		return "", err
	}
	refBaseHD, err := accountBaseHDPayersTx(ctx, q, referrerAccountID)
	if err != nil {
		return "", err
	}
	if len(refVerified) == 0 && len(refBaseHD) == 0 {
		return "", nil
	}
	buyerVerified, err := accountVerifiedWalletsTx(ctx, q, referredAccountID)
	if err != nil {
		return "", err
	}
	buyerBaseHD, err := accountBaseHDPayersTx(ctx, q, referredAccountID)
	if err != nil {
		return "", err
	}
	// Never intersect Base HD payers with other Base HD payers directly (shared exchange hot wallets),
	// while still catching any match between a verified account wallet and a Base HD payer.
	if walletsOverlap(refVerified, buyerVerified) || walletsOverlap(refVerified, buyerBaseHD) || walletsOverlap(refBaseHD, buyerVerified) {
		return "shared_wallet", nil
	}
	return "", nil
}

// AttributeReferral records a strict 90-day first-touch referral attribution.
// Existing first-touch attributions are preserved idempotently. Self-referrals
// return ErrAffiliateSelfReferral.
func (s *Store) AttributeReferral(ctx context.Context, referredAccountID string, githubUserID int64, rawCode string, firstClickAt time.Time, source string, now time.Time) (AffiliateAttribution, bool, error) {
	cfg := s.AffiliateConfig()
	if !cfg.Enabled {
		return AffiliateAttribution{}, false, ErrAffiliateDisabled
	}
	referredAccountID = strings.TrimSpace(referredAccountID)
	if referredAccountID == "" {
		return AffiliateAttribution{}, false, ErrPrepaidInvalid
	}
	code, err := NormalizeReferralCode(rawCode)
	if err != nil {
		return AffiliateAttribution{}, false, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if source == "" {
		source = "link"
	}
	// Reject expired 90-day first-touch clicks silently without attributing.
	if !firstClickAt.IsZero() && now.Sub(firstClickAt) > AffiliateAttributionWindow {
		return AffiliateAttribution{}, false, nil
	}

	var out AffiliateAttribution
	var newlyAttributed bool
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := syncAccountGitHubTx(ctx, conn, referredAccountID, githubUserID, now); err != nil {
			return err
		}
		// Keep existing first-touch attribution immutable.
		var bonusInt int
		err := conn.QueryRowContext(ctx, `
SELECT referred_account_id, referrer_account_id, referral_code, source,
       attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted
  FROM affiliate_attributions
 WHERE referred_account_id = ?`, referredAccountID).Scan(
			&out.ReferredAccountID, &out.ReferrerAccountID, &out.ReferralCode, &out.Source,
			&out.AttributedAtUTC, &out.ExpiresAtUTC, &out.BlockedReason, &bonusInt)
		if err == nil {
			out.FirstDepositBonusGranted = bonusInt == 1
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("affiliate: attribution lookup: %w", err)
		}

		referrerAccountID, err := referralCodeOwnerQ(ctx, conn, code)
		if err != nil {
			return err
		}
		if referrerAccountID == "" {
			return ErrAffiliateNotFound
		}
		// The code of a closed account lives on until its erasure, which an
		// open dispute can hold.
		if closed, err := accountClosedQ(ctx, conn, referrerAccountID); err != nil {
			return err
		} else if closed {
			return ErrAffiliateNotFound
		}

		// Block retroactive attribution of already-funded buyer accounts (M4),
		// including Stripe Unlimited subscribers (paid_credits == 0) and prior
		// deposited/refunded accounts. Each table below only records realized
		// money (never checkout creation or failed payment intents):
		//   - plan_fee_charges: inserted only by PurchaseUnlimited (after
		//     verifying eligible >= price), MintUnlimitedStripeInvoice, and
		//     MintUnlimitedSeatInvoice (paid Stripe invoices only). Free
		//     operator_grant rows (GrantUnlimited) are left out.
		//   - prepaid_stripe_payments: inserted only by CreditStripeDeposit
		//     with CHECK(credited_credits > 0) for settled card deposits.
		//   - prepaid_payments: filtered to status = 'credited', so 'pending'
		//     and 'expired' deposits do not block attribution.
		// All three tables are created unconditionally at store startup
		// (ensureAllowanceTables -> ensurePrepaidTables/ensurePrepaidStripeTables
		// and ensurePlanTables -> ensureUnlimitedPlanTables) and carry leading
		// account_id indexes (idx_plan_fee_charges_account_end,
		// idx_prepaid_stripe_payments_account, idx_prepaid_payments_account).
		// The block is intentionally permanent after spend-down or refund /
		// revocation so prior paying accounts cannot be retroactively poached.
		var alreadyFunded int
		if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_balances WHERE account_id = ?1 AND paid_credits > 0)
    OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND funding <> 'operator_grant')
    OR EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?1)
    OR EXISTS(SELECT 1 FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited')`, referredAccountID).Scan(&alreadyFunded); err != nil {
			return fmt.Errorf("affiliate: check prior funding: %w", err)
		}
		if alreadyFunded == 1 {
			return ErrAffiliateAlreadyActive
		}

		// Block circular referral rings (A -> B -> ... -> A) of any length.
		cur := referrerAccountID
		visited := map[string]bool{referredAccountID: true}
		for cur != "" {
			if visited[cur] {
				return ErrAffiliateSelfReferral
			}
			visited[cur] = true
			var parent string
			pErr := conn.QueryRowContext(ctx, `SELECT referrer_account_id FROM affiliate_attributions WHERE referred_account_id = ? AND blocked_reason = ''`, cur).Scan(&parent)
			if errors.Is(pErr, sql.ErrNoRows) {
				break
			}
			if pErr != nil {
				return fmt.Errorf("affiliate: cycle check: %w", pErr)
			}
			cur = parent
		}

		// Block circular referral rings (A -> B -> A, M4).
		var circular int
		if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1 FROM affiliate_attributions
     WHERE referred_account_id = ? AND referrer_account_id = ?
)`, referrerAccountID, referredAccountID).Scan(&circular); err != nil {
			return fmt.Errorf("affiliate: check circular referral: %w", err)
		}
		if circular == 1 {
			return ErrAffiliateSelfReferral
		}

		reason, err := checkSelfReferralTx(ctx, conn, referrerAccountID, referredAccountID)
		if err != nil {
			return err
		}
		if reason != "" {
			return ErrAffiliateSelfReferral
		}

		attrAt := now.UTC()
		if !firstClickAt.IsZero() && firstClickAt.Before(attrAt) {
			attrAt = firstClickAt.UTC()
		}
		attrStamp := now.UTC().Format(time.RFC3339Nano)
		expStamp := attrAt.Add(AffiliateAttributionWindow).Format(time.RFC3339Nano)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_attributions (
    referred_account_id, referrer_account_id, referral_code, source,
    attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted
) VALUES (?, ?, ?, ?, ?, ?, '', 0)`,
			referredAccountID, referrerAccountID, code, source, attrStamp, expStamp); err != nil {
			return fmt.Errorf("affiliate: insert attribution: %w", err)
		}
		out = AffiliateAttribution{
			ReferredAccountID:        referredAccountID,
			ReferrerAccountID:        referrerAccountID,
			ReferralCode:             code,
			Source:                   source,
			AttributedAtUTC:          attrStamp,
			ExpiresAtUTC:             expStamp,
			FirstDepositBonusGranted: false,
		}
		newlyAttributed = true
		return nil
	})
	return out, newlyAttributed, err
}

func activePayingReferralsTx(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, referrerAccountID string) (int, error) {
	minSpend := cfg.PartnerMinReferralSpendCredits
	if minSpend <= 0 {
		minSpend = 10_000_000
	}
	var count int
	err := q.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM affiliate_attributions aa
 WHERE aa.referrer_account_id = ?1
   AND aa.blocked_reason = ''
   AND (
       (
         NOT EXISTS(SELECT 1 FROM prepaid_stripe_payments sp WHERE sp.account_id = aa.referred_account_id)
         AND (
             COALESCE((SELECT spent_credits FROM prepaid_balances pb WHERE pb.account_id = aa.referred_account_id), 0) >= ?2
          OR COALESCE((SELECT t.promo_usdc_credits + t.unlogged_usdc_credits FROM prepaid_ledger_totals t WHERE t.account_id = aa.referred_account_id), 0) >= ?2
         )
       )
    OR MIN(
           COALESCE((SELECT spent_credits FROM prepaid_balances pb WHERE pb.account_id = aa.referred_account_id), 0),
           COALESCE((SELECT t.crypto_paid_credits FROM prepaid_ledger_totals t WHERE t.account_id = aa.referred_account_id), 0)
       ) >= ?2
    OR COALESCE((SELECT t.affiliate_attributed_credits FROM prepaid_ledger_totals t WHERE t.account_id = aa.referred_account_id), 0) >= ?2
   )`, referrerAccountID, minSpend).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("affiliate: paying referrals count: %w", err)
	}
	return count, nil
}

func tierRatesForCount(cfg config.AffiliateConfig, payingCount int) (tier string, fleetBps int64, routedBps int64) {
	if payingCount >= cfg.PartnerMinPayingReferrals {
		return "partner", cfg.PartnerFleetBps, cfg.PartnerRoutedBps
	}
	return "starter", cfg.StarterFleetBps, cfg.StarterRoutedBps
}

// ClaimVanityCode assigns a custom vanity referral slug (e.g. "drj" -> ?ref=drj)
// to an affiliate account. Once the limited-term program has started every
// account may claim one; before that it must meet Partner qualification.
func (s *Store) ClaimVanityCode(ctx context.Context, accountID string, githubUserID int64, rawSlug string, now time.Time) (AffiliateProfile, error) {
	cfg := s.AffiliateConfig()
	if !cfg.Enabled {
		return AffiliateProfile{}, ErrAffiliateDisabled
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AffiliateProfile{}, ErrPrepaidInvalid
	}
	slug, err := NormalizeReferralCode(rawSlug)
	if err != nil {
		return AffiliateProfile{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var prof AffiliateProfile
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now); err != nil {
			return err
		}
		cur, err := ensureAffiliateProfileTx(ctx, conn, accountID, now)
		if err != nil {
			return err
		}
		openToAll := newTermsStarted(cfg, now)
		if !openToAll {
			paying, err := activePayingReferralsTx(ctx, conn, cfg, accountID)
			if err != nil {
				return err
			}
			if paying < cfg.PartnerMinPayingReferrals {
				return ErrAffiliatePartnerRequired
			}
		}
		// Partner codes are operator-set: a partner account keeps its code and
		// no one else can claim a partner code.
		if held, err := partnerHoldsAffiliateCodeTx(ctx, conn, accountID, slug); err != nil {
			return err
		} else if held {
			return ErrAffiliateCodeTaken
		}
		owner, err := referralCodeOwnerQ(ctx, conn, slug)
		if err != nil {
			return err
		}
		// Codes shaped like generated ones are never claimable by choice; an
		// account may only go back to its own.
		if owner != accountID && (owner != "" || generatedReferralCodePattern.MatchString(slug)) {
			return ErrAffiliateCodeTaken
		}
		stamp := now.UTC().Format(time.RFC3339Nano)
		if openToAll {
			if owner != accountID {
				if officialLookingName(slug) {
					return ErrAffiliateNameReserved
				}
				left, err := customNamesLeftQ(ctx, conn, accountID)
				if err != nil {
					return err
				}
				if left == 0 {
					return ErrAffiliateNameLimit
				}
			}
			if cur.Code != slug {
				if err := insertCodeAliasTx(ctx, conn, cur.Code, accountID, stamp); err != nil {
					return err
				}
			}
		} else if err := retireGeneratedCodeTx(ctx, conn, accountID, slug, stamp); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_profiles
   SET code = ?, is_vanity = 1, updated_at_utc = ?
 WHERE account_id = ?`, slug, stamp, accountID); err != nil {
			return fmt.Errorf("affiliate: claim vanity code: %w", err)
		}
		prof = AffiliateProfile{
			AccountID:    accountID,
			Code:         slug,
			IsVanity:     true,
			CreatedAtUTC: cur.CreatedAtUTC,
			UpdatedAtUTC: stamp,
		}
		return nil
	})
	return prof, err
}

func previewReferralFirstDepositBonusTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, accountID, payer string, depositCredits int64, now time.Time) (bonus int64, hasEligibleAttr bool, err error) {
	if !cfg.Enabled || cfg.FirstDepositBonusBps <= 0 || cfg.FirstDepositBonusCap <= 0 || depositCredits <= 0 {
		return 0, false, nil
	}
	var referrerID, blockedReason, attributedAt string
	var granted int
	err = conn.QueryRowContext(ctx, `
SELECT referrer_account_id, blocked_reason, attributed_at_utc, first_deposit_bonus_granted
  FROM affiliate_attributions
 WHERE referred_account_id = ?`, accountID).Scan(&referrerID, &blockedReason, &attributedAt, &granted)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("affiliate: deposit bonus lookup: %w", err)
	}
	if (blockedReason != "" && blockedReason != affiliateBlockedReferrerClosed) || granted == 1 {
		return 0, false, nil
	}

	// Re-check self-referral now that the buyer has funded from a real wallet.
	reason, err := checkSelfReferralTx(ctx, conn, referrerID, accountID)
	if err != nil {
		return 0, false, err
	}
	if reason == "" && payer != "" {
		refWallets, err := accountVerifiedWalletsTx(ctx, conn, referrerID)
		if err != nil {
			return 0, false, err
		}
		if walletMatchesSet(refWallets, payer) {
			reason = "shared_deposit_wallet"
		}
	}
	if reason != "" {
		if err := blockAttributionTx(ctx, conn, accountID, reason); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}

	// D5 cross-rail non-stacking: defer referral first-deposit bonus while a
	// first-purchase Stripe PAYG promo grant is inside its 24h Spend-to-Unlock hold
	// (after self-referral checks so shared deposit wallets are still blocked).
	var pendingFirstPromo int
	if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1 FROM pending_promo_grants
     WHERE account_id = ? AND status = 'pending' AND is_first_purchase = 1
)`, accountID).Scan(&pendingFirstPromo); err != nil {
		return 0, false, fmt.Errorf("affiliate: check pending stripe promo: %w", err)
	}
	if pendingFirstPromo != 0 {
		return 0, false, nil
	}

	bonus = mulDivInt64(depositCredits, cfg.FirstDepositBonusBps, 10_000)
	limit := cfg.FirstDepositBonusCap
	newTerms, _, err := affiliateNewTermsTx(ctx, conn, cfg, referrerID, accountID, attributedAt, now.UTC())
	if err != nil {
		return 0, false, err
	}
	if newTerms {
		room, _, open, err := buyerGiftRoomQ(ctx, conn, cfg, accountID, buyerGiftTopup, now.UTC())
		if err != nil || !open {
			return 0, false, err
		}
		if payer, err := buyerGiftPayerQ(ctx, conn, accountID, referrerID, buyerGiftTopup, now); err != nil || payer.refused {
			return 0, false, err
		}
		limit = room
	}
	bonus = min(bonus, limit)
	if bonus <= 0 {
		return 0, false, nil
	}
	return bonus, true, nil
}

func maybeGrantReferralFirstDepositBonusTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, accountID, payer string, depositCredits int64, now time.Time) (int64, error) {
	if isReseller, err := isResellerAccountTx(ctx, conn, accountID); err != nil {
		return 0, err
	} else if isReseller {
		return 0, nil
	}
	bonus, eligible, err := previewReferralFirstDepositBonusTx(ctx, conn, cfg, accountID, payer, depositCredits, now)
	if err != nil || !eligible || bonus <= 0 {
		return 0, err
	}
	var code, referrerID, attributedAt string
	if err := conn.QueryRowContext(ctx, `SELECT referral_code, referrer_account_id, attributed_at_utc FROM affiliate_attributions WHERE referred_account_id = ?`, accountID).Scan(&code, &referrerID, &attributedAt); err != nil {
		return 0, fmt.Errorf("affiliate: deposit bonus code lookup: %w", err)
	}
	metaBytes, _ := json.Marshal(map[string]any{
		"referral_code":   code,
		"deposit_credits": depositCredits,
	})
	added, err := grantPromoCreditsTx(ctx, conn, accountID, "referral_first_deposit", bonus, "ref_first_deposit:"+accountID, string(metaBytes), now)
	if err != nil {
		return 0, err
	}
	if added {
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_attributions SET first_deposit_bonus_granted = 1 WHERE referred_account_id = ?`, accountID); err != nil {
			return 0, fmt.Errorf("affiliate: mark deposit bonus granted: %w", err)
		}
		if newTerms, _, err := affiliateNewTermsTx(ctx, conn, cfg, referrerID, accountID, attributedAt, now.UTC()); err != nil {
			return 0, err
		} else if newTerms {
			payer, err := buyerGiftPayerQ(ctx, conn, accountID, referrerID, buyerGiftTopup, now)
			if err != nil {
				return 0, err
			}
			if err := insertBuyerGiftTx(ctx, conn, accountID, buyerGiftTopup, bonus, cfg.FirstDepositBonusBps, 0, "", payer.sharedRef, now, now); err != nil {
				return 0, err
			}
		}
		return bonus, nil
	}
	return 0, nil
}

func blockAttributionTx(ctx context.Context, conn *sql.Conn, referredAccountID, reason string) error {
	res, err := conn.ExecContext(ctx, `
UPDATE affiliate_attributions
   SET blocked_reason = ?
 WHERE referred_account_id = ? AND blocked_reason = ''`, reason, referredAccountID)
	if err != nil {
		return fmt.Errorf("affiliate: block attribution: %w", err)
	}
	newlyBlocked, _ := res.RowsAffected()
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_ledger
   SET status = 'void',
       settlement_ref = ?
 WHERE referred_account_id = ?
   AND (status = 'pending' OR (status = 'available' AND settled_credits = 0))`, reason, referredAccountID); err != nil {
		return fmt.Errorf("affiliate: void unsettled ledger: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_ledger
   SET commission_credits = settled_credits,
       status = 'converted',
       settlement_ref = ?
 WHERE referred_account_id = ?
   AND status = 'available'
   AND settled_credits > 0`, reason, referredAccountID); err != nil {
		return fmt.Errorf("affiliate: clamp partially settled ledger: %w", err)
	}
	if newlyBlocked > 0 {
		var grantedBonus int64
		bonusErr := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT amount_credits FROM promo_credit_events WHERE account_id = ?1 AND idempotency_key = ?2), 0)
     - COALESCE((SELECT taken_credits + collected_credits FROM affiliate_buyer_gifts WHERE account_id = ?1 AND kind = 'topup'), 0)
     + COALESCE((SELECT credits - taken_credits - collected_credits FROM affiliate_buyer_gifts WHERE account_id = ?1 AND kind = 'unlimited'), 0)`,
			referredAccountID, "ref_first_deposit:"+referredAccountID).Scan(&grantedBonus)
		if bonusErr != nil {
			return fmt.Errorf("affiliate: lookup referral deposit bonus: %w", bonusErr)
		}
		if grantedBonus > 0 {
			bal, balErr := promoBalance(ctx, conn, referredAccountID)
			if balErr != nil {
				return balErr
			}
			clawback := min(grantedBonus, bal.Available())
			if clawback > 0 {
				if _, err := conn.ExecContext(ctx, `
UPDATE promo_credit_balances
   SET granted_credits = granted_credits - ?
 WHERE account_id = ?
   AND granted_credits >= spent_credits + ?`,
					clawback, referredAccountID, clawback); err != nil {
					return fmt.Errorf("affiliate: clawback unspent referral bonus: %w", err)
				}
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_buyer_gifts SET status = 'blocked' WHERE account_id = ?`, referredAccountID); err != nil {
			return fmt.Errorf("affiliate: block buyer gifts: %w", err)
		}
	}
	return nil
}

func reconcileAccountSelfReferralsTx(ctx context.Context, conn *sql.Conn, accountID string) error {
	rows, err := conn.QueryContext(ctx, `
SELECT referrer_account_id, referred_account_id
  FROM affiliate_attributions
 WHERE (referrer_account_id = ?1 OR referred_account_id = ?1)
   AND blocked_reason = ''`, accountID)
	if err != nil {
		return fmt.Errorf("affiliate: scan attributions for self-check: %w", err)
	}
	type pair struct{ ref, buyer string }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.ref, &p.buyer); err != nil {
			_ = rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, p := range pairs {
		reason, err := checkSelfReferralTx(ctx, conn, p.ref, p.buyer)
		if err != nil {
			return err
		}
		if reason != "" {
			if err := blockAttributionTx(ctx, conn, p.buyer, reason); err != nil {
				return err
			}
		}
	}
	return nil
}

// accrueAffiliateCommissionTx is kept for isolated affiliate unit tests;
// production callers (chargePrepaidHold, CloseRoutedHold) call
// debitCryptoHeadroomTx once per settled charge followed by
// accrueAffiliateCommissionEligibleTx directly so headroom is never double-debited.
func (s *Store) accrueAffiliateCommissionTx(ctx context.Context, conn *sql.Conn, accountID, sourceType, sourceRefID, model, normalizedModel string, usdcSpendCredits, totalGrossCredits, providerCredits int64, now time.Time) error {
	if !s.AffiliateConfig().Enabled || usdcSpendCredits <= 0 {
		return nil
	}
	cryptoUSDC, eligibleUSDC, err := debitCryptoHeadroomSplitTx(ctx, conn, accountID, usdcSpendCredits)
	if err != nil {
		return err
	}
	return s.accrueAffiliateCommissionEligibleTx(ctx, conn, accountID, sourceType, sourceRefID, model, normalizedModel, eligibleUSDC, usdcSpendCredits-cryptoUSDC, totalGrossCredits, providerCredits, 0, now)
}

// accrueAffiliateCommissionEligibleTx accrues commission on one settled charge.
// usdcSpendCredits is its part paid from crypto deposits and cardSpendCredits
// its part paid from card deposits, which earns only on the limited-term program.
func (s *Store) accrueAffiliateCommissionEligibleTx(ctx context.Context, conn *sql.Conn, accountID, sourceType, sourceRefID, model, normalizedModel string, usdcSpendCredits, cardSpendCredits, totalGrossCredits, providerCredits, memberDiscountBps int64, now time.Time) error {
	cfg := s.AffiliateConfig()
	newTermsOn := strings.TrimSpace(cfg.NewTermsSinceUTC) != ""
	if !cfg.Enabled || (usdcSpendCredits <= 0 && (cardSpendCredits <= 0 || !newTermsOn)) {
		return nil
	}
	if isReseller, err := isResellerAccountTx(ctx, conn, accountID); err != nil {
		return err
	} else if isReseller {
		return nil
	}
	var referrerID, blockedReason, attributedAt string
	err := conn.QueryRowContext(ctx, `
SELECT referrer_account_id, blocked_reason, attributed_at_utc
  FROM affiliate_attributions
 WHERE referred_account_id = ?`, accountID).Scan(&referrerID, &blockedReason, &attributedAt)
	if errors.Is(err, sql.ErrNoRows) || blockedReason != "" {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("affiliate: lookup buyer attribution: %w", err)
	}
	if reason, err := checkSelfReferralTx(ctx, conn, referrerID, accountID); err != nil {
		return err
	} else if reason != "" {
		return blockAttributionTx(ctx, conn, accountID, reason)
	}

	newTerms, inTerm, err := affiliateNewTermsTx(ctx, conn, cfg, referrerID, accountID, attributedAt, now.UTC())
	if err != nil {
		return err
	}
	if newTerms && !inTerm {
		return nil
	}
	tier, fleetBps, routedBps := "starter", cfg.PaygCryptoBps, cfg.PaygCryptoBps
	if !newTerms {
		if usdcSpendCredits <= 0 {
			return nil
		}
		payingCount, err := activePayingReferralsTx(ctx, conn, cfg, referrerID)
		if err != nil {
			return err
		}
		tier, fleetBps, routedBps = tierRatesForCount(cfg, payingCount)
	} else if cardSpendCredits > 0 && cfg.PaygCardBps > 0 {
		cardSpend, err := cardCommissionableTx(ctx, conn, accountID, cardSpendCredits)
		if err != nil {
			return err
		}
		margin := affiliateNetMargin(cfg, sourceType, model, normalizedModel, cardSpend, totalGrossCredits, providerCredits, memberDiscountBps)
		commission := min(mulDivInt64(cardSpend, cfg.PaygCardBps, 10_000), mulDivInt64(margin, cfg.MaxNetMarginShareBps, 10_000))
		if commission > 0 {
			if err := accrueCardUsageCommissionTx(ctx, conn, cfg, referrerID, accountID, cardSpend, commission, now); err != nil {
				return err
			}
			if err := startAffiliatePaygTermTx(ctx, conn, accountID, now); err != nil {
				return err
			}
		}
	}

	rateBps := routedBps
	if sourceType == "fleet" {
		rateBps = fleetBps
	}
	netMarginCredits := affiliateNetMargin(cfg, sourceType, model, normalizedModel, usdcSpendCredits, totalGrossCredits, providerCredits, memberDiscountBps)

	rawCommission := mulDivInt64(usdcSpendCredits, rateBps, 10_000)
	capCommission := mulDivInt64(netMarginCredits, cfg.MaxNetMarginShareBps, 10_000)
	commission := min(rawCommission, capCommission)
	if commission <= 0 {
		return nil
	}

	accruedAt := now.UTC()
	matureAt := accruedAt.Add(time.Duration(cfg.SettlementHoldDays) * 24 * time.Hour)
	_, err = conn.ExecContext(ctx, `
INSERT INTO affiliate_ledger (
    referrer_account_id, referred_account_id, source_type, source_ref_id, model,
    paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits,
    tier_at_accrual, status, accrued_at_utc, mature_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'pending', ?, ?)
ON CONFLICT(source_ref_id) DO NOTHING`,
		referrerID, accountID, sourceType, sourceRefID, model,
		usdcSpendCredits, netMarginCredits, rateBps, commission, tier,
		accruedAt.Format(time.RFC3339Nano), matureAt.Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("affiliate: insert ledger commission: %w", err)
	}
	if newTerms {
		return startAffiliatePaygTermTx(ctx, conn, accountID, now)
	}
	return nil
}

// affiliateNetMargin estimates the operator margin on spendCredits of a charge.
func affiliateNetMargin(cfg config.AffiliateConfig, sourceType, model, normalizedModel string, spendCredits, totalGrossCredits, providerCredits, memberDiscountBps int64) int64 {
	if sourceType == "fleet" {
		return mulDivInt64(spendCredits, max(totalGrossCredits-providerCredits, 0), totalGrossCredits)
	}
	// DefaultRoutedMarginBps and RoutedMarginBpsByModel are gross margin
	// estimates at list price (global_multiplier_ppm = 1_000_000).
	marginBps := cfg.DefaultRoutedMarginBps
	if mb, ok := cfg.RoutedMarginBpsByModel[normalizedModel]; ok && mb >= 0 {
		marginBps = mb
	} else if mb, ok := cfg.RoutedMarginBpsByModel[model]; ok && mb >= 0 {
		marginBps = mb
	}
	// Discounted revenue is (1 - d) * list and cost is (1 - m) * list, so
	// post-discount margin is (m - d) / (1 - d), floored via math/big.
	// Conservative whenever global_multiplier_ppm >= 1_000_000.
	if memberDiscountBps != 0 {
		if memberDiscountBps < 0 || memberDiscountBps >= 10_000 || marginBps <= memberDiscountBps {
			return 0
		}
		marginBps = mulDivInt64(marginBps-memberDiscountBps, 10_000, 10_000-memberDiscountBps)
	}
	return mulDivInt64(spendCredits, marginBps, 10_000)
}

// MatureAffiliateCommissions promotes commissions whose settlement hold window has
// elapsed from pending to available, voiding any rows tied to blocked self-referrals.
func (s *Store) MatureAffiliateCommissions(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var matured int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_ledger
   SET status = 'void',
       settlement_ref = 'blocked_attribution'
 WHERE status = 'pending'
   AND EXISTS(
       SELECT 1 FROM affiliate_attributions aa
        WHERE aa.referred_account_id = affiliate_ledger.referred_account_id
          AND aa.blocked_reason <> ''
   )`); err != nil {
			return fmt.Errorf("affiliate: void blocked commissions: %w", err)
		}
		res, err := conn.ExecContext(ctx, `
UPDATE affiliate_ledger
   SET status = 'available'
 WHERE status = 'pending'
   AND mature_at_utc <= ?`, stamp)
		if err != nil {
			return fmt.Errorf("affiliate: mature commissions: %w", err)
		}
		n, _ := res.RowsAffected()
		unlimited, err := settleAffiliateCommissionsTx(ctx, conn, s.AffiliateConfig(), now.UTC())
		matured = n + unlimited
		return err
	})
	return matured, err
}

type affiliateLedgerAlloc struct {
	referred string
	amount   int64
}

func mulDivInt64(a, b, denom int64) int64 {
	if a <= 0 || b <= 0 || denom <= 0 {
		return 0
	}
	res := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	res.Quo(res, big.NewInt(denom))
	if !res.IsInt64() {
		return 0
	}
	return res.Int64()
}

// RecordProviderHardwareClass persists a verified provider hardware class
// ("apple_silicon", "nvidia", or "other") so offline node eligibility checks
// never guess or default unknown hardware to Apple Silicon (M2).
func (s *Store) RecordProviderHardwareClass(ctx context.Context, providerID, hardwareClass string, now time.Time) error {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" || (hardwareClass != "apple_silicon" && hardwareClass != "nvidia" && hardwareClass != "other") {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO provider_verified_hardware (provider_id, hardware_class, updated_at_utc)
VALUES (?, ?, ?)
ON CONFLICT(provider_id) DO UPDATE SET
    hardware_class = excluded.hardware_class,
    updated_at_utc = excluded.updated_at_utc`,
		providerID, hardwareClass, now.UTC().Format(time.RFC3339Nano))
	return err
}

// LookupProviderHardwareClass returns a previously recorded verified hardware class.
func (s *Store) LookupProviderHardwareClass(ctx context.Context, providerID string) (string, bool, error) {
	var cls string
	err := s.db.QueryRowContext(ctx, `SELECT hardware_class FROM provider_verified_hardware WHERE provider_id = ?`, strings.TrimSpace(providerID)).Scan(&cls)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return cls, true, nil
}

// first names a referral whose commission is used before any other.
func consumeAvailableCommissionsTx(ctx context.Context, conn *sql.Conn, accountID, first string, amountCredits int64, targetStatus, settlementRef string, now time.Time) (int64, []affiliateLedgerAlloc, error) {
	rows, err := conn.QueryContext(ctx, `
SELECT 'affiliate_ledger' AS src, id, commission_credits, settled_credits, referred_account_id
  FROM affiliate_ledger
 WHERE referrer_account_id = ?1
   AND status = 'available'
   AND settled_credits < commission_credits
UNION ALL
SELECT 'affiliate_commission_ledger', id, commission_credits, settled_credits, referred_account_id
  FROM affiliate_commission_ledger
 WHERE referrer_account_id = ?1
   AND status = 'available'
   AND settled_credits < commission_credits
 ORDER BY 1, 2`, accountID)
	if err != nil {
		return 0, nil, fmt.Errorf("affiliate: select available rows: %w", err)
	}
	type availRow struct {
		table      string // one of the two literals selected above
		id         int64
		commission int64
		settled    int64
		referred   string
	}
	var avail []availRow
	var totalAvail int64
	for rows.Next() {
		var r availRow
		if err := rows.Scan(&r.table, &r.id, &r.commission, &r.settled, &r.referred); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		avail = append(avail, r)
		totalAvail += r.commission - r.settled
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, err
	}
	_ = rows.Close()

	if amountCredits <= 0 {
		amountCredits = totalAvail
	}
	if amountCredits <= 0 || totalAvail < amountCredits {
		return 0, nil, ErrAffiliateInsufficientFunds
	}

	if first != "" {
		slices.SortStableFunc(avail, func(a, b availRow) int {
			switch {
			case (a.referred == first) == (b.referred == first):
				return 0
			case a.referred == first:
				return -1
			}
			return 1
		})
	}
	remaining := amountCredits
	stamp := now.UTC().Format(time.RFC3339Nano)
	allocs := make([]affiliateLedgerAlloc, 0, len(avail))
	for _, r := range avail {
		if remaining <= 0 {
			break
		}
		rowRem := r.commission - r.settled
		take := min(remaining, rowRem)
		newSettled := r.settled + take
		newStatus := "available"
		var settledAt any
		if newSettled == r.commission {
			newStatus = targetStatus
			settledAt = stamp
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE `+r.table+`
   SET settled_credits = ?,
       status = ?,
       settled_at_utc = COALESCE(settled_at_utc, ?),
       settlement_ref = CASE WHEN ? <> '' THEN ? ELSE settlement_ref END
 WHERE id = ?`, newSettled, newStatus, settledAt, settlementRef, settlementRef, r.id); err != nil {
			return 0, nil, fmt.Errorf("affiliate: settle ledger row: %w", err)
		}
		allocs = append(allocs, affiliateLedgerAlloc{referred: r.referred, amount: take})
		remaining -= take
	}
	return amountCredits, allocs, nil
}

// ConvertAffiliateToCredit converts matured affiliate USDC commission into
// non-withdrawable Malibu inference credit with the configured +10% bonus.
func (s *Store) ConvertAffiliateToCredit(ctx context.Context, accountID string, amountCredits int64, now time.Time) (AffiliateConversion, error) {
	cfg := s.AffiliateConfig()
	if !cfg.Enabled {
		return AffiliateConversion{}, ErrAffiliateDisabled
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || amountCredits < 0 {
		return AffiliateConversion{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var out AffiliateConversion
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		convID, err := generateRandomID("conv_")
		if err != nil {
			return fmt.Errorf("affiliate: conversion id: %w", err)
		}
		// Cancel commission on returned payments before any of it is converted.
		if err := reverseReferrerCommissionsTx(ctx, conn, accountID, now.UTC()); err != nil {
			return err
		}
		if err := collectAffiliateDebtTx(ctx, conn, accountID, now.UTC()); err != nil {
			return err
		}
		// A debt that still waits for a prepared payout stays covered.
		var owed int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(owed_credits), 0) FROM affiliate_commission_ledger WHERE referrer_account_id = ? AND owed_credits > 0`, accountID).Scan(&owed); err != nil {
			return fmt.Errorf("affiliate: owed commission: %w", err)
		}
		if owed > 0 {
			available, err := availableCommissionTx(ctx, conn, accountID)
			if err != nil {
				return err
			}
			free := available - owed
			if amountCredits == 0 {
				amountCredits = free
			}
			if free <= 0 || amountCredits > free {
				return ErrAffiliateInsufficientFunds
			}
		}
		used, _, err := consumeAvailableCommissionsTx(ctx, conn, accountID, "", amountCredits, "converted", convID, now)
		if err != nil {
			return err
		}
		bonus := mulDivInt64(used, cfg.CreditConversionBonusBps, 10_000)
		granted := used + bonus
		stamp := now.UTC().Format(time.RFC3339Nano)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_credit_conversions (id, account_id, commission_credits, promo_credits_granted, created_at_utc)
VALUES (?, ?, ?, ?, ?)`,
			convID, accountID, used, granted, stamp); err != nil {
			return fmt.Errorf("affiliate: insert conversion: %w", err)
		}
		metaBytes, _ := json.Marshal(map[string]any{
			"conversion_id":      convID,
			"commission_credits": used,
			"bonus_bps":          cfg.CreditConversionBonusBps,
		})
		if _, err := grantPromoCreditsTx(ctx, conn, accountID, "affiliate_convert", granted, "aff_conv:"+convID, string(metaBytes), now); err != nil {
			return err
		}
		out = AffiliateConversion{
			ID:                  convID,
			CommissionCredits:   used,
			PromoCreditsGranted: granted,
			CreatedAtUTC:        stamp,
		}
		return nil
	})
	return out, err
}

func accountGitHubMatches(ctx context.Context, q allowanceDB, accountID string, githubUserID int64) bool {
	if githubUserID <= 0 {
		return true
	}
	var existing int64
	if err := q.QueryRowContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ?`, accountID).Scan(&existing); err != nil {
		return false
	}
	return existing == githubUserID
}

func loadAffiliateProfile(ctx context.Context, q allowanceDB, accountID string) (AffiliateProfile, bool, error) {
	var prof AffiliateProfile
	var isVanity int
	err := q.QueryRowContext(ctx, `
SELECT account_id, code, is_vanity, created_at_utc, updated_at_utc
  FROM affiliate_profiles
 WHERE account_id = ?`, accountID).Scan(&prof.AccountID, &prof.Code, &isVanity, &prof.CreatedAtUTC, &prof.UpdatedAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return AffiliateProfile{}, false, nil
	}
	if err != nil {
		return AffiliateProfile{}, false, fmt.Errorf("affiliate: profile lookup: %w", err)
	}
	prof.IsVanity = isVanity == 1
	return prof, true, nil
}

func loadAffiliateDashboard(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, prof AffiliateProfile, accountID string, limit int, now time.Time) (AffiliateDashboard, error) {
	paying, err := activePayingReferralsTx(ctx, q, cfg, accountID)
	if err != nil {
		return AffiliateDashboard{}, err
	}
	tier, fleetBps, routedBps := tierRatesForCount(cfg, paying)

	var clicks, signups int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(clicks), 0) FROM affiliate_click_counts WHERE `+accountClickCodes, prof.Code, accountID).Scan(&clicks); err != nil {
		return AffiliateDashboard{}, fmt.Errorf("affiliate: clicks sum: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_attributions WHERE referrer_account_id = ? AND blocked_reason = ''`, accountID).Scan(&signups); err != nil {
		return AffiliateDashboard{}, fmt.Errorf("affiliate: signups count: %w", err)
	}

	var pending, available, converted, lifetime int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN status = 'pending' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'available' THEN commission_credits - settled_credits ELSE 0 END), 0),
       COALESCE((SELECT SUM(commission_credits) FROM affiliate_credit_conversions WHERE account_id = ?1), 0),
       COALESCE(SUM(CASE WHEN status <> 'void' THEN commission_credits ELSE 0 END), 0)
  FROM affiliate_ledger
 WHERE referrer_account_id = ?1`, accountID).Scan(&pending, &available, &converted, &lifetime); err != nil {
		return AffiliateDashboard{}, fmt.Errorf("affiliate: commission summary: %w", err)
	}

	var attrCode string
	_ = q.QueryRowContext(ctx, `SELECT referral_code FROM affiliate_attributions WHERE referred_account_id = ? AND blocked_reason = ''`, accountID).Scan(&attrCode)

	lrows, err := q.QueryContext(ctx, `
SELECT id, referred_account_id, source_type, model, paid_spend_credits, net_margin_credits,
       rate_bps, commission_credits, settled_credits, tier_at_accrual, status,
       accrued_at_utc, mature_at_utc, COALESCE(settled_at_utc, '')
  FROM affiliate_ledger
 WHERE referrer_account_id = ?
 ORDER BY id DESC
 LIMIT ?`, accountID, limit)
	if err != nil {
		return AffiliateDashboard{}, fmt.Errorf("affiliate: ledger rows: %w", err)
	}
	ledger := []AffiliateLedgerEntry{}
	for lrows.Next() {
		var e AffiliateLedgerEntry
		if err := lrows.Scan(
			&e.ID, &e.ReferredAccountID, &e.SourceType, &e.Model, &e.PaidSpendCredits,
			&e.NetMarginCredits, &e.RateBps, &e.CommissionCredits, &e.SettledCredits,
			&e.TierAtAccrual, &e.Status, &e.AccruedAtUTC, &e.MatureAtUTC, &e.SettledAtUTC,
		); err != nil {
			_ = lrows.Close()
			return AffiliateDashboard{}, err
		}
		e.ReferrerAccountID = accountID
		if e.Status == "available" {
			e.RemainingCredits = max(e.CommissionCredits-e.SettledCredits, 0)
		}
		ledger = append(ledger, e)
	}
	if err := lrows.Err(); err != nil {
		_ = lrows.Close()
		return AffiliateDashboard{}, err
	}
	_ = lrows.Close()

	crows, err := q.QueryContext(ctx, `
SELECT id, commission_credits, promo_credits_granted, created_at_utc
  FROM affiliate_credit_conversions
 WHERE account_id = ?
 ORDER BY created_at_utc DESC
 LIMIT 20`, accountID)
	if err != nil {
		return AffiliateDashboard{}, fmt.Errorf("affiliate: conversion rows: %w", err)
	}
	conversions := []AffiliateConversion{}
	for crows.Next() {
		var c AffiliateConversion
		if err := crows.Scan(&c.ID, &c.CommissionCredits, &c.PromoCreditsGranted, &c.CreatedAtUTC); err != nil {
			_ = crows.Close()
			return AffiliateDashboard{}, err
		}
		conversions = append(conversions, c)
	}
	if err := crows.Err(); err != nil {
		_ = crows.Close()
		return AffiliateDashboard{}, err
	}
	_ = crows.Close()

	unlimited, err := loadAffiliateCommissionSummary(ctx, q, accountID, limit)
	if err != nil {
		return AffiliateDashboard{}, err
	}
	pending += unlimited.pending
	available += unlimited.available
	lifetime += unlimited.earned

	canClaim, namesLeft := paying >= cfg.PartnerMinPayingReferrals, 0
	if newTermsStarted(cfg, now) {
		partner, err := hasRow(ctx, q, "affiliate partner", `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id = ?)`, accountID)
		if err != nil {
			return AffiliateDashboard{}, err
		}
		if !partner {
			if namesLeft, err = customNamesLeftQ(ctx, q, accountID); err != nil {
				return AffiliateDashboard{}, err
			}
		}
		canClaim = namesLeft > 0
	}
	withdrawn, prepared, payouts, err := loadAffiliatePayoutsQ(ctx, q, accountID)
	if err != nil {
		return AffiliateDashboard{}, err
	}
	gifts, err := loadBuyerGiftSummary(ctx, q, cfg, accountID, now)
	if err != nil {
		return AffiliateDashboard{}, err
	}

	shareBase := strings.TrimRight(cfg.PublicBaseURL, "/")
	convertPreview := available + mulDivInt64(available, cfg.CreditConversionBonusBps, 10_000)
	return AffiliateDashboard{
		Enabled:                  cfg.Enabled,
		Code:                     prof.Code,
		IsVanity:                 prof.IsVanity,
		ShareURL:                 shareBase + "/?ref=" + prof.Code,
		Tier:                     tier,
		FleetBps:                 fleetBps,
		RoutedBps:                routedBps,
		MaxNetMarginShareBps:     cfg.MaxNetMarginShareBps,
		FirstDepositBonusBps:     cfg.FirstDepositBonusBps,
		FirstDepositBonusCap:     cfg.FirstDepositBonusCap,
		CreditConversionBonusBps: cfg.CreditConversionBonusBps,
		MinWithdrawalCredits:     affiliateMinPayout(cfg, now),
		PreparedPayoutCredits:    prepared,
		Payouts:                  payouts,
		SettlementHoldDays:       cfg.SettlementHoldDays,
		PartnerThreshold:         cfg.PartnerMinPayingReferrals,
		CanClaimVanity:           canClaim,
		CustomNamesLeft:          namesLeft,
		Clicks:                   clicks,
		Signups:                  signups,
		ActivePayingReferrals:    paying,
		PendingCredits:           pending,
		AvailableCredits:         available,
		ConvertedCredits:         converted,
		WithdrawnCredits:         withdrawn,
		LifetimeEarnedCredits:    lifetime,
		ConvertPreviewCredits:    convertPreview,
		AttributedByCode:         attrCode,
		Ledger:                   ledger,
		PaygCryptoBps:            cfg.PaygCryptoBps,
		PaygCardBps:              cfg.PaygCardBps,
		NewTermsSinceUTC:         cfg.NewTermsSinceUTC,
		UnlimitedBps:             cfg.UnlimitedBps,
		NewTermsMonths:           cfg.NewTermsMonths,
		CardHoldDays:             cfg.CardHoldDays,
		CommissionLedger:         unlimited.entries,
		BuyerGifts:               gifts,
		Conversions:              conversions,
	}, nil
}

// GetAffiliateDashboard ensures the account has a referral code and returns full
// analytics, tier progress, balances, and recent ledger/conversion rows.
func (s *Store) GetAffiliateDashboard(ctx context.Context, accountID string, githubUserID int64, limit int, now time.Time) (AffiliateDashboard, error) {
	cfg := s.AffiliateConfig()
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AffiliateDashboard{}, ErrPrepaidInvalid
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if prof, found, err := loadAffiliateProfile(ctx, s.db, accountID); err == nil && found && accountGitHubMatches(ctx, s.db, accountID, githubUserID) {
		return loadAffiliateDashboard(ctx, s.db, cfg, prof, accountID, limit, utcNow(now))
	}

	var out AffiliateDashboard
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now); err != nil {
			return err
		}
		prof, err := ensureAffiliateProfileTx(ctx, conn, accountID, now)
		if err != nil {
			return err
		}
		out, err = loadAffiliateDashboard(ctx, conn, cfg, prof, accountID, limit, utcNow(now))
		return err
	})
	return out, err
}

// CreatePayoutWalletChallenge generates a single-use nonce for binding a Base
// USDC withdrawal wallet via EIP-712 typed-data signature.
func (s *Store) CreatePayoutWalletChallenge(ctx context.Context, accountID, canonicalWallet string, now time.Time) (AccountPayoutWalletChallenge, error) {
	accountID = strings.TrimSpace(accountID)
	canonicalWallet = strings.TrimSpace(canonicalWallet)
	if accountID == "" || canonicalWallet == "" {
		return AccountPayoutWalletChallenge{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nonce, err := generateNonce32Hex()
	if err != nil {
		return AccountPayoutWalletChallenge{}, fmt.Errorf("payout: generate nonce: %w", err)
	}
	issuedAt := now.UTC()
	expiresAt := issuedAt.Add(PayoutChallengeTTL)
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO account_payout_wallet_nonces (nonce, account_id, wallet_address, issued_at_utc, expires_at_utc)
VALUES (?, ?, ?, ?, ?)`,
		nonce, accountID, canonicalWallet, issuedAt.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano)); err != nil {
		return AccountPayoutWalletChallenge{}, fmt.Errorf("payout: save nonce: %w", err)
	}
	return AccountPayoutWalletChallenge{
		Nonce:        nonce,
		AccountID:    accountID,
		Wallet:       canonicalWallet,
		Chain:        "base-mainnet",
		ExpiresAtUTC: expiresAt.Format(time.RFC3339Nano),
	}, nil
}

// ConsumePayoutWalletChallenge validates and marks single-use an active bind challenge.
func (s *Store) ConsumePayoutWalletChallenge(ctx context.Context, accountID, canonicalWallet, nonce string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var dbAcct, dbWallet, expStr string
		var used sql.NullString
		err := conn.QueryRowContext(ctx, `
SELECT account_id, wallet_address, expires_at_utc, used_at_utc
  FROM account_payout_wallet_nonces
 WHERE nonce = ?`, nonce).Scan(&dbAcct, &dbWallet, &expStr, &used)
		if errors.Is(err, sql.ErrNoRows) || used.Valid {
			return ErrWithdrawalChallengeInvalid
		}
		if err != nil {
			return fmt.Errorf("payout: challenge lookup: %w", err)
		}
		if dbAcct != accountID || !strings.EqualFold(dbWallet, canonicalWallet) {
			return ErrWithdrawalChallengeInvalid
		}
		expAt, err := time.Parse(time.RFC3339Nano, expStr)
		if err != nil || now.UTC().After(expAt) {
			return ErrWithdrawalChallengeInvalid
		}
		res, err := conn.ExecContext(ctx, `
UPDATE account_payout_wallet_nonces
   SET used_at_utc = ?
 WHERE nonce = ? AND used_at_utc IS NULL`, now.UTC().Format(time.RFC3339Nano), nonce)
		if err != nil {
			return fmt.Errorf("payout: consume challenge: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrWithdrawalChallengeInvalid
		}
		return nil
	})
}

// BindAccountPayoutWallet saves a verified EIP-712 Base USDC withdrawal wallet
// and re-evaluates self-referral guards across any attributions sharing that address.
//
// The first bind for an account is accepted; a stored row with a blank address
// counts as unbound. Binding the wallet that is already bound again is accepted
// and refreshes the stored proof. Binding a different wallet while one is bound
// returns ErrAccountPayoutWalletAlreadyBound and changes nothing; the check runs
// in the same write transaction as the save.
func (s *Store) BindAccountPayoutWallet(ctx context.Context, accountID string, githubUserID int64, canonicalWallet, nonce, sigHex, digestHex string, now time.Time) (AccountPayoutWallet, error) {
	accountID = strings.TrimSpace(accountID)
	canonicalWallet = strings.TrimSpace(canonicalWallet)
	if accountID == "" || canonicalWallet == "" || nonce == "" || sigHex == "" || digestHex == "" {
		return AccountPayoutWallet{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return AccountPayoutWallet{}, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var out AccountPayoutWallet
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		cur, err := accountPayoutWalletTx(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if cur != nil && !SamePayoutWallet(cur.WalletAddress, canonicalWallet) {
			return ErrAccountPayoutWalletAlreadyBound
		}
		if err := syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO account_payout_wallets (account_id, wallet_address, chain, nonce, sig_hex, digest_hex, bound_at_utc)
VALUES (?, ?, 'base-mainnet', ?, ?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    wallet_address = excluded.wallet_address,
    chain = excluded.chain,
    nonce = excluded.nonce,
    sig_hex = excluded.sig_hex,
    digest_hex = excluded.digest_hex,
    bound_at_utc = excluded.bound_at_utc`,
			accountID, canonicalWallet, nonce, sigHex, digestHex, stamp); err != nil {
			return fmt.Errorf("payout: bind account wallet: %w", err)
		}
		if err := upsertAccountWalletLinkTx(ctx, conn, accountID, "evm", canonicalWallet, strings.ToLower(canonicalWallet), now); err != nil {
			return err
		}
		if err := reconcileAccountSelfReferralsTx(ctx, conn, accountID); err != nil {
			return err
		}
		out = AccountPayoutWallet{
			AccountID:     accountID,
			WalletAddress: canonicalWallet,
			Chain:         "base-mainnet",
			BoundAtUTC:    stamp,
		}
		return nil
	})
	return out, err
}

// SamePayoutWallet reports whether a bind request for the wallet `requested`
// is compatible with the stored wallet address `stored`: either nothing is
// bound (stored is blank after trimming) or both name the same address
// (trimmed, case-insensitive).
func SamePayoutWallet(stored, requested string) bool {
	stored = strings.TrimSpace(stored)
	return stored == "" || strings.EqualFold(stored, strings.TrimSpace(requested))
}

// AccountPayoutWalletFor returns the account's stored payout wallet row, or
// nil when there is none. A row whose address is blank counts as unbound;
// compare with SamePayoutWallet.
func (s *Store) AccountPayoutWalletFor(ctx context.Context, accountID string) (*AccountPayoutWallet, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, ErrPrepaidInvalid
	}
	if err := s.ensureAffiliateTables(ctx); err != nil {
		return nil, err
	}
	return accountPayoutWalletTx(ctx, s.db, accountID)
}

func accountPayoutWalletTx(ctx context.Context, q allowanceDB, accountID string) (*AccountPayoutWallet, error) {
	var w AccountPayoutWallet
	err := q.QueryRowContext(ctx, `
SELECT account_id, wallet_address, chain, bound_at_utc
  FROM account_payout_wallets
 WHERE account_id = ?`, accountID).Scan(&w.AccountID, &w.WalletAddress, &w.Chain, &w.BoundAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("payout: wallet lookup: %w", err)
	}
	return &w, nil
}

func nodeEarningsForProvidersTx(ctx context.Context, q allowanceDB, _ string, providerIDs []string) (readyCredits int64, pendingCredits int64, err error) {
	if len(providerIDs) == 0 {
		return 0, 0, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(providerIDs)), ",")
	args := make([]any, 0, len(providerIDs))
	for _, id := range providerIDs {
		args = append(args, id)
	}
	hasReady, err := tableExistsTx(ctx, q, "ledger_payout_ready")
	if err != nil {
		return 0, 0, err
	}
	if hasReady {
		if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(provider_credits), 0)
  FROM ledger_payout_ready
 WHERE status = 'ready'
   AND provider_id IN (`+placeholders+`)`, args...).Scan(&readyCredits); err != nil {
			return 0, 0, fmt.Errorf("payout: ready node credits: %w", err)
		}
	}
	hasReqCredits, err := tableExistsTx(ctx, q, "ledger_request_credits")
	if err != nil {
		return 0, 0, err
	}
	if hasReqCredits {
		// The unary + keeps SQLite off idx_lrc_quarantine, which would scan
		// almost the whole ledger; a provider_id index serves this read.
		if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(provider_credits), 0)
  FROM ledger_request_credits
 WHERE provider_id IN (`+placeholders+`)
   AND settlement_id IS NULL
   AND +quarantined = 0`, args...).Scan(&pendingCredits); err != nil {
			return 0, 0, fmt.Errorf("payout: pending node credits: %w", err)
		}
	}
	return readyCredits, pendingCredits, nil
}

// NodeEarnings returns the ready and pending ledger credits of the given nodes
// (read-only). It says nothing about withdrawal eligibility.
func (s *Store) NodeEarnings(ctx context.Context, providerIDs []string) (readyCredits, pendingCredits int64, err error) {
	return nodeEarningsForProvidersTx(ctx, s.db, "", providerIDs)
}

func loadAccountPayoutSummary(ctx context.Context, q allowanceDB, cfg config.AffiliateConfig, accountID string, eligibleProviderIDs, hardwareClasses []string, now time.Time) (AccountPayoutSummary, error) {
	nodeReady, nodePending, err := nodeEarningsForProvidersTx(ctx, q, accountID, eligibleProviderIDs)
	if err != nil {
		return AccountPayoutSummary{}, err
	}
	var affAvail, affPending int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN status = 'available' THEN commission_credits - settled_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'pending' THEN commission_credits ELSE 0 END), 0)
  FROM (SELECT status, commission_credits, settled_credits FROM affiliate_ledger WHERE referrer_account_id = ?1
        UNION ALL
        SELECT status, commission_credits, settled_credits FROM affiliate_commission_ledger WHERE referrer_account_id = ?1)`, accountID).Scan(&affAvail, &affPending); err != nil {
		return AccountPayoutSummary{}, fmt.Errorf("payout: affiliate balance: %w", err)
	}
	wallet, err := accountPayoutWalletTx(ctx, q, accountID)
	if err != nil {
		return AccountPayoutSummary{}, err
	}

	nodeEligible := len(eligibleProviderIDs) > 0
	affEligible := affAvail > 0 || affPending > 0
	minW := affiliateMinPayout(cfg, now)
	if nodeEligible && nodeReady > 0 {
		minW = NodeMinWithdrawalCredits
	}
	if hardwareClasses == nil {
		hardwareClasses = []string{}
	}
	if eligibleProviderIDs == nil {
		eligibleProviderIDs = []string{}
	}
	return AccountPayoutSummary{
		Eligible:                  nodeEligible || affAvail > 0,
		NodeProviderEligible:      nodeEligible,
		AffiliateEligible:         affEligible,
		HardwareClasses:           hardwareClasses,
		OwnedProviderIDs:          eligibleProviderIDs,
		NodeWithdrawableCredits:   nodeReady,
		NodePendingCredits:        nodePending,
		AffiliateAvailableCredits: affAvail,
		AffiliatePendingCredits:   affPending,
		TotalWithdrawableCredits:  nodeReady + affAvail,
		MinWithdrawalCredits:      minW,
		AffiliateMonthlyPayouts:   newTermsStarted(cfg, now),
		BoundWallet:               wallet,
		RecentWithdrawals:         []string{},
		SpendOrder:                []string{"credit", "allowance", "usdc"},
	}, nil
}

// GetAccountPayoutSummary returns withdrawable Base USDC balances across eligible
// Apple Silicon / NVIDIA node earnings and matured Affiliate USDC commissions.
func (s *Store) GetAccountPayoutSummary(ctx context.Context, accountID string, githubUserID int64, eligibleProviderIDs, hardwareClasses []string, now time.Time) (AccountPayoutSummary, error) {
	cfg := s.AffiliateConfig()
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountPayoutSummary{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	if accountGitHubMatches(ctx, s.db, accountID, githubUserID) {
		return loadAccountPayoutSummary(ctx, s.db, cfg, accountID, eligibleProviderIDs, hardwareClasses, now)
	}

	var out AccountPayoutSummary
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := syncAccountGitHubTx(ctx, conn, accountID, githubUserID, now); err != nil {
			return err
		}
		var loadErr error
		out, loadErr = loadAccountPayoutSummary(ctx, conn, cfg, accountID, eligibleProviderIDs, hardwareClasses, now)
		return loadErr
	})
	return out, err
}
