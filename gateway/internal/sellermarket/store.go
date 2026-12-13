package sellermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	PricingModeBuyback        = "buyback"
	PricingModeCostMultiplier = "cost_multiplier"

	OfferStatusActive         = "active"
	OfferStatusInactive       = "inactive"
	OfferStatusChronicFailure = "system:chronic_failure"

	DefaultBuybackFactor = 0.90
	MinCostMultiplier    = 0.50
	MaxCostMultiplier    = 0.95
	MaxCapDailyUSD       = 1_000_000.0
)

var (
	ErrDuplicateOffer          = errors.New("duplicate_offer_for_credential")
	ErrOfferNotFound           = errors.New("offer_not_found")
	ErrInvalidOffer            = errors.New("invalid_offer")
	ErrTooManyOffers           = errors.New("too_many_offers")
	ErrNoAvailableEarnings     = errors.New("no_available_earnings")
	ErrMinPayoutNotMet         = errors.New("min_payout_not_met")
	ErrPayoutCapExceeded       = errors.New("payout_cap_exceeded")
	ErrPayoutNotFound          = errors.New("payout_not_found")
	ErrInvalidPayoutTransition = errors.New("invalid_payout_transition")
	ErrInvalidTxHash           = errors.New("invalid_tx_hash")
	ErrDuplicateTxHash         = errors.New("duplicate_tx_hash")
	ErrChallengeRateLimited    = errors.New("seller_challenge_rate_limited")

	txHashRe = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
)

const minPayoutUSDC = 0.01

// Offer represents a seller's listed API-key / quota offer in the marketplace.
// EncryptedKey is NEVER serialized to JSON; only ProviderID and KeyLast4 are exposed.
type Offer struct {
	ID                  string    `json:"id"`
	SellerAccountID     string    `json:"seller_account_id"`
	ProviderID          string    `json:"provider_id"`
	BaseURL             string    `json:"base_url"`
	RouteKind           string    `json:"route_kind"`
	Model               string    `json:"model"`
	UpstreamModel       string    `json:"upstream_model"`
	EncryptedKey        string    `json:"-"`
	KeyFingerprint      string    `json:"-"`
	KeyLast4            string    `json:"key_last4"`
	PricingMode         string    `json:"pricing_mode"`
	CostMultiplier      float64   `json:"cost_multiplier"`
	CapDailyUSD         float64   `json:"cap_daily_usd"`
	DailySpentUSD       float64   `json:"daily_spent_usd"`
	DailySpentDay       string    `json:"daily_spent_day"`
	RPMCap              int       `json:"rpm_cap,omitempty"`
	ConcurrencyCap      int       `json:"concurrency_cap,omitempty"`
	PayoutAddress       string    `json:"payout_address"`
	Status              string    `json:"status"`
	Healthy             bool      `json:"healthy"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	FirstFailureAt      time.Time `json:"first_failure_at,omitempty"`
	BackoffUntil        time.Time `json:"backoff_until,omitempty"`
	LastErrorCode       string    `json:"last_error_code,omitempty"`
	LastErrorStatus     int       `json:"last_error_status,omitempty"`
	LastErrorMessage    string    `json:"last_error_message,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// RemainingDailyCapUSD returns the remaining daily USD cap, or -1 if uncapped.
func (o Offer) RemainingDailyCapUSD(day string) float64 {
	if o.CapDailyUSD <= 0 {
		return -1
	}
	spent := o.DailySpentUSD
	if o.DailySpentDay != day {
		spent = 0
	}
	rem := o.CapDailyUSD - spent
	if rem < 0 {
		return 0
	}
	return rem
}

// EffectiveCostFactor returns the sorting key for order-book selection
// (cheapest effective cost first).
func (o Offer) EffectiveCostFactor() float64 {
	if o.PricingMode == PricingModeCostMultiplier && o.CostMultiplier >= MinCostMultiplier && o.CostMultiplier <= MaxCostMultiplier {
		return o.CostMultiplier
	}
	return DefaultBuybackFactor
}

// EarningRecord represents an anonymized post-response accrual row.
// Prompts, outputs, and buyer identity are NEVER stored or exposed.
type EarningRecord struct {
	ID                 int64     `json:"id"`
	OfferID            string    `json:"offer_id"`
	SellerAccountID    string    `json:"-"`
	RequestID          string    `json:"request_id"`
	Model              string    `json:"model"`
	PromptTokens       int64     `json:"prompt_tokens"`
	CachedPromptTokens int64     `json:"cached_prompt_tokens"`
	CompletionTokens   int64     `json:"completion_tokens"`
	LatencyMS          int64     `json:"latency_ms"`
	SellerEarnedUSD    float64   `json:"seller_earned_usd"`
	PayoutAddress      string    `json:"payout_address,omitempty"`
	PayoutBatchID      string    `json:"payout_batch_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

// HealthLogEvent records passive failures, backoffs, recoveries, and retirements.
type HealthLogEvent struct {
	ID             int64     `json:"id"`
	OfferID        string    `json:"offer_id"`
	SellerAccount  string    `json:"-"`
	EventType      string    `json:"event_type"`
	StatusCode     int       `json:"status_code,omitempty"`
	Reason         string    `json:"reason"`
	BackoffSeconds int64     `json:"backoff_seconds,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// PayoutRecord tracks a batched or on-demand Base USDC payout.
type PayoutRecord struct {
	ID            string    `json:"id"`
	SellerAccount string    `json:"-"`
	PayoutAddress string    `json:"payout_address"`
	AmountUSDC    float64   `json:"amount_usdc"`
	Status        string    `json:"status"`
	Mode          string    `json:"mode"`
	TxHash        string    `json:"tx_hash,omitempty"`
	EIP3009Auth   string    `json:"eip3009_authorization,omitempty"`
	TriggerReason string    `json:"trigger_reason"`
	CreatedAt     time.Time `json:"created_at"`
	SettledAt     time.Time `json:"settled_at,omitempty"`
}

// SellerAPIKey represents a scoped ml_seller_ key minted via SIWE.
type SellerAPIKey struct {
	ID            string    `json:"id"`
	SellerAccount string    `json:"seller_account_id"`
	WalletAddress string    `json:"wallet_address"`
	KeyPrefix     string    `json:"key_prefix"`
	KeyHash       string    `json:"-"`
	Label         string    `json:"label,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
}

// SIWEChallenge tracks a single-use SIWE challenge for seller auth.
type SIWEChallenge struct {
	Nonce         string
	WalletAddress string
	Message       string
	ClientIP      string
	ExpiresAt     time.Time
	Used          bool
}

// Store persists seller marketplace offers, earnings, health logs, payouts, and SIWE keys.
type Store struct {
	db *sql.DB
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS seller_offers (
	id TEXT PRIMARY KEY,
	seller_account_id TEXT NOT NULL,
	provider_id TEXT NOT NULL,
	base_url TEXT NOT NULL,
	route_kind TEXT NOT NULL,
	model TEXT NOT NULL,
	upstream_model TEXT NOT NULL,
	encrypted_key TEXT NOT NULL,
	key_fingerprint TEXT NOT NULL,
	key_last4 TEXT NOT NULL,
	pricing_mode TEXT NOT NULL CHECK(pricing_mode IN ('buyback','cost_multiplier')),
	cost_multiplier REAL NOT NULL DEFAULT 0.90,
	cap_daily_usd REAL NOT NULL DEFAULT 0,
	daily_spent_usd REAL NOT NULL DEFAULT 0,
	daily_spent_day TEXT NOT NULL DEFAULT '',
	rpm_cap INTEGER NOT NULL DEFAULT 0,
	concurrency_cap INTEGER NOT NULL DEFAULT 0,
	payout_address TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','inactive','system:chronic_failure')),
	healthy INTEGER NOT NULL DEFAULT 1,
	consecutive_failures INTEGER NOT NULL DEFAULT 0,
	first_failure_at TEXT NOT NULL DEFAULT '',
	backoff_until TEXT NOT NULL DEFAULT '',
	last_error_code TEXT NOT NULL DEFAULT '',
	last_error_status INTEGER NOT NULL DEFAULT 0,
	last_error_message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE(key_fingerprint, base_url, model)
);
CREATE INDEX IF NOT EXISTS idx_seller_offers_account ON seller_offers(seller_account_id);
CREATE INDEX IF NOT EXISTS idx_seller_offers_active_model ON seller_offers(status, model);

CREATE TABLE IF NOT EXISTS seller_earnings (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	offer_id TEXT NOT NULL,
	seller_account_id TEXT NOT NULL,
	request_id TEXT NOT NULL UNIQUE,
	model TEXT NOT NULL,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	cached_prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	seller_earned_usd REAL NOT NULL DEFAULT 0,
	payout_address TEXT NOT NULL DEFAULT '',
	payout_batch_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_seller_earnings_account ON seller_earnings(seller_account_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_seller_earnings_unpaid ON seller_earnings(seller_account_id, payout_batch_id);

CREATE TABLE IF NOT EXISTS seller_health_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	offer_id TEXT NOT NULL,
	seller_account_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	status_code INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	backoff_seconds INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_seller_health_account ON seller_health_log(seller_account_id, created_at DESC);

CREATE TABLE IF NOT EXISTS seller_payouts (
	id TEXT PRIMARY KEY,
	seller_account_id TEXT NOT NULL,
	payout_address TEXT NOT NULL,
	amount_usdc REAL NOT NULL,
	status TEXT NOT NULL,
	mode TEXT NOT NULL,
	tx_hash TEXT NOT NULL DEFAULT '',
	eip3009_auth_json TEXT NOT NULL DEFAULT '',
	trigger_reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	settled_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_seller_payouts_account ON seller_payouts(seller_account_id, created_at DESC);

CREATE TABLE IF NOT EXISTS seller_api_keys (
	id TEXT PRIMARY KEY,
	seller_account_id TEXT NOT NULL,
	wallet_address TEXT NOT NULL,
	key_prefix TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'active',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS seller_siwe_challenges (
	nonce TEXT PRIMARY KEY,
	wallet_address TEXT NOT NULL,
	message TEXT NOT NULL,
	client_ip TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_seller_siwe_expires ON seller_siwe_challenges(expires_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_seller_payouts_tx_hash ON seller_payouts(tx_hash COLLATE NOCASE) WHERE tx_hash != '';
CREATE INDEX IF NOT EXISTS idx_seller_payouts_status_created ON seller_payouts(status, created_at);

CREATE TABLE IF NOT EXISTS seller_payout_wallets (
	seller_account_id TEXT PRIMARY KEY,
	payout_address TEXT NOT NULL,
	method TEXT NOT NULL DEFAULT 'manual',
	updated_at TEXT NOT NULL
);
`

func sellerSQLiteDSN(path string) string {
	values := url.Values{}
	for _, pragma := range []string{
		"busy_timeout=5000",
		"auto_vacuum(INCREMENTAL)",
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"secure_delete(ON)",
		"journal_size_limit=67108864",
	} {
		values.Add("_pragma", pragma)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + values.Encode()
}

// OpenStore opens (or creates) a SQLite database for the seller marketplace.
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", sellerSQLiteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open seller marketplace db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init seller marketplace schema: %w", err)
	}
	s := &Store{db: db}
	if err := s.ensureColumn(ctx, "seller_siwe_challenges", "client_ip", `ALTER TABLE seller_siwe_challenges ADD COLUMN client_ip TEXT NOT NULL DEFAULT ''`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate seller_siwe_challenges.client_ip: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_seller_siwe_ip_expires ON seller_siwe_challenges(client_ip, expires_at)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create seller_siwe_challenges ip index: %w", err)
	}
	return s, nil
}

func (s *Store) ensureColumn(ctx context.Context, table, column, alterSQL string) error {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notnull    int
			dflt       sql.NullString
			primaryKey int
		)
		if scanErr := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &primaryKey); scanErr != nil {
			return scanErr
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, alterSQL)
	return err
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// CreateOffer inserts a new seller offer, enforcing global uniqueness on (key_fingerprint, base_url, model).
func (s *Store) CreateOffer(ctx context.Context, o Offer) (Offer, error) {
	now := time.Now().UTC()
	if o.CreatedAt.IsZero() {
		o.CreatedAt = now
	}
	o.UpdatedAt = now
	if o.Status == "" {
		o.Status = OfferStatusActive
	}
	if o.PricingMode == "" {
		o.PricingMode = PricingModeBuyback
	}
	if o.PricingMode == PricingModeBuyback {
		o.CostMultiplier = DefaultBuybackFactor
	}
	if math.IsNaN(o.CapDailyUSD) || math.IsInf(o.CapDailyUSD, 0) || o.CapDailyUSD < 0 || o.CapDailyUSD > MaxCapDailyUSD {
		return Offer{}, fmt.Errorf("%w: cap_daily_usd must be between 0 and %.0f", ErrInvalidOffer, MaxCapDailyUSD)
	}
	if o.DailySpentDay == "" {
		o.DailySpentDay = now.Format("2006-01-02")
	}

	healthyInt := 0
	if o.Healthy {
		healthyInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO seller_offers (
	id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
	encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier,
	cap_daily_usd, daily_spent_usd, daily_spent_day, rpm_cap, concurrency_cap,
	payout_address, status, healthy, consecutive_failures, first_failure_at, backoff_until,
	last_error_code, last_error_status, last_error_message, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.SellerAccountID, o.ProviderID, o.BaseURL, o.RouteKind, o.Model, o.UpstreamModel,
		o.EncryptedKey, o.KeyFingerprint, o.KeyLast4, o.PricingMode, o.CostMultiplier,
		o.CapDailyUSD, o.DailySpentUSD, o.DailySpentDay, o.RPMCap, o.ConcurrencyCap,
		o.PayoutAddress, o.Status, healthyInt, o.ConsecutiveFailures, formatTime(o.FirstFailureAt), formatTime(o.BackoffUntil),
		o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage, formatTime(o.CreatedAt), formatTime(o.UpdatedAt),
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return Offer{}, ErrDuplicateOffer
		}
		return Offer{}, fmt.Errorf("create seller offer: %w", err)
	}
	return o, nil
}

// GetOffer returns an offer by ID.
func (s *Store) GetOffer(ctx context.Context, id string) (Offer, error) {
	row := s.db.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, id)
	o, err := scanOffer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Offer{}, ErrOfferNotFound
	}
	return o, err
}

// ListOffersByAccount returns all offers belonging to a seller account.
func (s *Store) ListOffersByAccount(ctx context.Context, sellerAccountID string) ([]Offer, error) {
	rows, err := s.db.QueryContext(ctx, offerSelectCols+` WHERE seller_account_id = ? ORDER BY created_at DESC`, sellerAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOffers(rows)
}

// ListActiveOffers returns all offers with status = 'active' for order-book reload.
func (s *Store) ListActiveOffers(ctx context.Context) ([]Offer, error) {
	rows, err := s.db.QueryContext(ctx, offerSelectCols+` WHERE status = 'active' ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOffers(rows)
}

// OfferPatch specifies mutable fields for PATCH /v1/seller/offers/{id}.
type OfferPatch struct {
	PricingMode    *string
	CostMultiplier *float64
	CapDailyUSD    *float64
	RPMCap         *int
	ConcurrencyCap *int
	PayoutAddress  *string
	Status         *string
}

// CountOffersByAccount returns the total number of non-deleted offers owned by sellerAccountID.
func (s *Store) CountOffersByAccount(ctx context.Context, sellerAccountID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_offers WHERE seller_account_id = ?`, sellerAccountID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// OfferExistsByCredential reports whether an offer already exists for (key_fingerprint, base_url, model).
func (s *Store) OfferExistsByCredential(ctx context.Context, keyFingerprint, baseURL, model string) (bool, error) {
	var dummy int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM seller_offers WHERE key_fingerprint = ? AND base_url = ? AND model = ? LIMIT 1`,
		keyFingerprint, baseURL, model).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// UpdateOffer mutates pricing, caps, payout address, or active/inactive status atomically.
func (s *Store) UpdateOffer(ctx context.Context, sellerAccountID, offerID string, patch OfferPatch) (Offer, error) {
	var updated Offer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, offerID)
		o, err := scanOffer(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		if o.SellerAccountID != sellerAccountID {
			return ErrOfferNotFound
		}
		if patch.PricingMode != nil {
			mode := strings.TrimSpace(*patch.PricingMode)
			if mode != PricingModeBuyback && mode != PricingModeCostMultiplier {
				return fmt.Errorf("%w: invalid pricing_mode", ErrInvalidOffer)
			}
			o.PricingMode = mode
			if mode == PricingModeBuyback {
				o.CostMultiplier = DefaultBuybackFactor
			} else if patch.CostMultiplier == nil && (o.CostMultiplier < MinCostMultiplier || o.CostMultiplier > MaxCostMultiplier) {
				o.CostMultiplier = DefaultBuybackFactor
			}
		}
		if patch.CostMultiplier != nil {
			m := *patch.CostMultiplier
			if o.PricingMode == PricingModeCostMultiplier {
				if m < MinCostMultiplier || m > MaxCostMultiplier {
					return fmt.Errorf("%w: cost_multiplier must be between %.2f and %.2f", ErrInvalidOffer, MinCostMultiplier, MaxCostMultiplier)
				}
				o.CostMultiplier = m
			} else {
				o.CostMultiplier = DefaultBuybackFactor
			}
		}
		if patch.CapDailyUSD != nil {
			capVal := *patch.CapDailyUSD
			if math.IsNaN(capVal) || math.IsInf(capVal, 0) || capVal < 0 || capVal > MaxCapDailyUSD {
				return fmt.Errorf("%w: cap_daily_usd must be between 0 and %.0f", ErrInvalidOffer, MaxCapDailyUSD)
			}
			o.CapDailyUSD = capVal
		}
		if patch.RPMCap != nil {
			o.RPMCap = max(*patch.RPMCap, 0)
		}
		if patch.ConcurrencyCap != nil {
			o.ConcurrencyCap = max(*patch.ConcurrencyCap, 0)
		}
		if patch.PayoutAddress != nil {
			o.PayoutAddress = strings.TrimSpace(*patch.PayoutAddress)
		}
		if patch.Status != nil {
			if o.Status == OfferStatusChronicFailure {
				return fmt.Errorf("%w: retired chronic-failure offers must pass /check-again before reactivation", ErrInvalidOffer)
			}
			st := strings.TrimSpace(*patch.Status)
			if st != OfferStatusActive && st != OfferStatusInactive {
				return fmt.Errorf("%w: status must be active or inactive", ErrInvalidOffer)
			}
			o.Status = st
		}
		o.UpdatedAt = time.Now().UTC()
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET pricing_mode = ?, cost_multiplier = ?, cap_daily_usd = ?, rpm_cap = ?, concurrency_cap = ?,
    payout_address = ?, status = ?, updated_at = ?
WHERE id = ? AND seller_account_id = ?`,
			o.PricingMode, o.CostMultiplier, o.CapDailyUSD, o.RPMCap, o.ConcurrencyCap,
			o.PayoutAddress, o.Status, formatTime(o.UpdatedAt), offerID, sellerAccountID); err != nil {
			return err
		}
		updated = o
		return nil
	})
	if err != nil {
		return Offer{}, err
	}
	return updated, nil
}

// DeleteOffer permanently removes an offer owned by sellerAccountID.
func (s *Store) DeleteOffer(ctx context.Context, sellerAccountID, offerID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM seller_offers WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrOfferNotFound
	}
	return nil
}

// RecordOfferFailureTx atomically records a live request failure on an offer,
// preserving paused (inactive) status and returning ErrOfferNotFound if deleted.
func (s *Store) RecordOfferFailureTx(ctx context.Context, offerID string, statusCode int, reason string, now time.Time) (Offer, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var updated Offer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, offerID)
		o, err := scanOffer(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		o.Healthy = false
		o.ConsecutiveFailures++
		if o.FirstFailureAt.IsZero() {
			o.FirstFailureAt = now
		}
		o.LastErrorStatus = statusCode
		o.LastErrorCode = classifyErrorCode(statusCode)
		o.LastErrorMessage = reason

		backoff := ComputeBackoff(statusCode, o.ConsecutiveFailures)
		o.BackoffUntil = now.Add(backoff)
		eventType := "backoff"
		if o.Status == OfferStatusActive && o.ConsecutiveFailures >= ChronicFailureCount && now.Sub(o.FirstFailureAt) >= ChronicFailureWindow {
			o.Status = OfferStatusChronicFailure
			eventType = "retired"
		}
		o.UpdatedAt = now
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET status = ?, healthy = 0, consecutive_failures = ?, first_failure_at = ?, backoff_until = ?,
    last_error_code = ?, last_error_status = ?, last_error_message = ?, updated_at = ?
WHERE id = ?`,
			o.Status, o.ConsecutiveFailures, formatTime(o.FirstFailureAt), formatTime(o.BackoffUntil),
			o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage, formatTime(o.UpdatedAt), o.ID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO seller_health_log (offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
			o.ID, o.SellerAccountID, eventType, statusCode, reason, int64(backoff.Seconds()), formatTime(now)); err != nil {
			return err
		}
		updated = o
		return nil
	})
	if err != nil {
		return Offer{}, err
	}
	return updated, nil
}

// RecordOfferSuccessTx atomically resets passive failure state on a live request
// success while preserving paused (inactive) status.
func (s *Store) RecordOfferSuccessTx(ctx context.Context, offerID string, now time.Time) (Offer, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		updated   Offer
		recovered bool
	)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, offerID)
		o, err := scanOffer(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		if o.Healthy && o.ConsecutiveFailures == 0 && o.BackoffUntil.IsZero() {
			updated = o
			return nil
		}
		recovered = true
		o.Healthy = true
		o.ConsecutiveFailures = 0
		o.FirstFailureAt = time.Time{}
		o.BackoffUntil = time.Time{}
		o.LastErrorCode = ""
		o.LastErrorStatus = 0
		o.LastErrorMessage = ""
		o.UpdatedAt = now
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET healthy = 1, consecutive_failures = 0, first_failure_at = '', backoff_until = '',
    last_error_code = '', last_error_status = 0, last_error_message = '', updated_at = ?
WHERE id = ?`, formatTime(o.UpdatedAt), o.ID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO seller_health_log (offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at)
VALUES (?, ?, 'recovery', 200, 'live_request_succeeded', 0, ?)`,
			o.ID, o.SellerAccountID, formatTime(now)); err != nil {
			return err
		}
		updated = o
		return nil
	})
	if err != nil {
		return Offer{}, false, err
	}
	return updated, recovered, nil
}

// UpdateOfferHealth persists explicit recovery/check-again transitions and appends a health log entry.
func (s *Store) UpdateOfferHealth(ctx context.Context, o Offer, event *HealthLogEvent) error {
	healthyInt := 0
	if o.Healthy {
		healthyInt = 1
	}
	o.UpdatedAt = time.Now().UTC()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET status = ?, healthy = ?, consecutive_failures = ?, first_failure_at = ?, backoff_until = ?,
    last_error_code = ?, last_error_status = ?, last_error_message = ?, updated_at = ?
WHERE id = ?`,
			o.Status, healthyInt, o.ConsecutiveFailures, formatTime(o.FirstFailureAt), formatTime(o.BackoffUntil),
			o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage, formatTime(o.UpdatedAt), o.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrOfferNotFound
		}
		if event != nil {
			created := event.CreatedAt
			if created.IsZero() {
				created = o.UpdatedAt
			}
			_, err = conn.ExecContext(ctx, `
INSERT INTO seller_health_log (offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
				event.OfferID, event.SellerAccount, event.EventType, event.StatusCode, event.Reason, event.BackoffSeconds, formatTime(created))
		}
		return err
	})
}

// ListHealthLog returns recent passive health events for a seller account.
func (s *Store) ListHealthLog(ctx context.Context, sellerAccountID string, limit int) ([]HealthLogEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at
FROM seller_health_log
WHERE seller_account_id = ?
ORDER BY id DESC
LIMIT ?`, sellerAccountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HealthLogEvent
	for rows.Next() {
		var e HealthLogEvent
		var created string
		if err := rows.Scan(&e.ID, &e.OfferID, &e.SellerAccount, &e.EventType, &e.StatusCode, &e.Reason, &e.BackoffSeconds, &created); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTime(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecordEarning inserts an idempotent seller_earnings row and updates the offer's daily spent counter.
func (s *Store) RecordEarning(ctx context.Context, rec EarningRecord) (bool, error) {
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO seller_earnings (
	offer_id, seller_account_id, request_id, model,
	prompt_tokens, cached_prompt_tokens, completion_tokens, latency_ms,
	seller_earned_usd, payout_address, payout_batch_id, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.OfferID, rec.SellerAccountID, rec.RequestID, rec.Model,
		rec.PromptTokens, rec.CachedPromptTokens, rec.CompletionTokens, rec.LatencyMS,
		rec.SellerEarnedUSD, rec.PayoutAddress, rec.PayoutBatchID, formatTime(rec.CreatedAt))
	if err != nil {
		return false, err
	}
	inserted, _ := res.RowsAffected()
	if inserted == 0 {
		return false, tx.Commit()
	}

	day := rec.CreatedAt.UTC().Format("2006-01-02")
	_, err = tx.ExecContext(ctx, `
UPDATE seller_offers
SET daily_spent_usd = CASE
      WHEN daily_spent_day < ? THEN ?
      WHEN daily_spent_day = ? THEN daily_spent_usd + ?
      ELSE daily_spent_usd
    END,
    daily_spent_day = CASE WHEN daily_spent_day < ? THEN ? ELSE daily_spent_day END,
    updated_at = ?
WHERE id = ?`, day, rec.SellerEarnedUSD, day, rec.SellerEarnedUSD, day, day, formatTime(rec.CreatedAt), rec.OfferID)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// EarningsSummary aggregates a seller's earned USD, request count, and recent anonymized feed.
type EarningsSummary struct {
	EarnedUSD      float64         `json:"earned_usd"`
	AvailableUSDC  float64         `json:"available_usdc"`
	PaidUSDC       float64         `json:"paid_usdc"`
	Requests       int64           `json:"requests"`
	TodayEarnedUSD float64         `json:"today_earned_usd"`
	TodayCapUSD    float64         `json:"today_cap_usd"`
	Feed           []EarningRecord `json:"feed"`
}

// GetEarningsSummary returns summary totals and the recent anonymized request feed.
func (s *Store) GetEarningsSummary(ctx context.Context, sellerAccountID string, feedLimit int) (EarningsSummary, error) {
	if feedLimit <= 0 || feedLimit > 50 {
		feedLimit = 20
	}
	var sum EarningsSummary
	err := s.db.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(seller_earned_usd), 0),
	COALESCE(SUM(CASE WHEN payout_batch_id = '' THEN seller_earned_usd ELSE 0 END), 0),
	COUNT(*)
FROM seller_earnings
WHERE seller_account_id = ?`, sellerAccountID).Scan(&sum.EarnedUSD, &sum.AvailableUSDC, &sum.Requests)
	if err != nil {
		return sum, err
	}
	todayPrefix := time.Now().UTC().Format("2006-01-02") + "%"
	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(seller_earned_usd), 0)
FROM seller_earnings
WHERE seller_account_id = ? AND created_at LIKE ?`, sellerAccountID, todayPrefix).Scan(&sum.TodayEarnedUSD); err != nil {
		return sum, err
	}

	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(cap_daily_usd), 0)
FROM seller_offers
WHERE seller_account_id = ? AND status = 'active'`, sellerAccountID).Scan(&sum.TodayCapUSD); err != nil {
		return sum, err
	}

	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(amount_usdc), 0)
FROM seller_payouts
WHERE seller_account_id = ? AND status = 'paid'`, sellerAccountID).Scan(&sum.PaidUSDC); err != nil {
		return sum, err
	}

	sum.EarnedUSD = roundUSD(sum.EarnedUSD)
	sum.AvailableUSDC = roundUSD(sum.AvailableUSDC)
	sum.TodayEarnedUSD = roundUSD(sum.TodayEarnedUSD)
	sum.TodayCapUSD = roundUSD(sum.TodayCapUSD)
	sum.PaidUSDC = roundUSD(sum.PaidUSDC)

	rows, err := s.db.QueryContext(ctx, `
SELECT id, offer_id, seller_account_id, request_id, model,
       prompt_tokens, cached_prompt_tokens, completion_tokens, latency_ms,
       seller_earned_usd, payout_address, payout_batch_id, created_at
FROM seller_earnings
WHERE seller_account_id = ?
ORDER BY id DESC
LIMIT ?`, sellerAccountID, feedLimit)
	if err != nil {
		return sum, err
	}
	defer rows.Close()
	for rows.Next() {
		var r EarningRecord
		var created string
		if err := rows.Scan(&r.ID, &r.OfferID, &r.SellerAccountID, &r.RequestID, &r.Model,
			&r.PromptTokens, &r.CachedPromptTokens, &r.CompletionTokens, &r.LatencyMS,
			&r.SellerEarnedUSD, &r.PayoutAddress, &r.PayoutBatchID, &created); err != nil {
			return sum, err
		}
		r.CreatedAt = parseTime(created)
		sum.Feed = append(sum.Feed, r)
	}
	if sum.Feed == nil {
		sum.Feed = []EarningRecord{}
	}
	return sum, rows.Err()
}

// OldestUnpaidEarningTime returns the timestamp of the oldest unpaid earning for 72h batch tracking.
func (s *Store) OldestUnpaidEarningTime(ctx context.Context, sellerAccountID string) (time.Time, bool, error) {
	var created string
	err := s.db.QueryRowContext(ctx, `
SELECT created_at FROM seller_earnings
WHERE seller_account_id = ? AND payout_batch_id = ''
ORDER BY id ASC LIMIT 1`, sellerAccountID).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return parseTime(created), true, nil
}

// withImmediateTx runs fn inside an explicit BEGIN IMMEDIATE SQLite transaction.
func (s *Store) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

// CreatePayoutBatch atomically locks unpaid earnings for sellerAccountID into a
// payout batch under BEGIN IMMEDIATE while enforcing minimum and treasury caps.
// When available earnings exceed maxPerTxUSD or remaining daily treasury headroom,
// a prefix of unpaid earning rows fitting within the cap is batched instead of stranding funds.
func (s *Store) CreatePayoutBatch(ctx context.Context, p PayoutRecord, maxPerTxUSD, maxPerDayUSD float64) (PayoutRecord, error) {
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
SELECT id, seller_earned_usd
FROM seller_earnings
WHERE seller_account_id = ? AND payout_batch_id = ''
ORDER BY id ASC`, p.SellerAccount)
		if err != nil {
			return err
		}
		type earningRow struct {
			id  int64
			usd float64
		}
		var unpaid []earningRow
		var totalAvail float64
		for rows.Next() {
			var er earningRow
			if scanErr := rows.Scan(&er.id, &er.usd); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			unpaid = append(unpaid, er)
			totalAvail += er.usd
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return rowsErr
		}
		_ = rows.Close()

		totalAvail = roundUSD(totalAvail)
		if totalAvail <= 0 || len(unpaid) == 0 {
			return ErrNoAvailableEarnings
		}
		if totalAvail < minPayoutUSDC {
			return ErrMinPayoutNotMet
		}

		batchCap := 0.0
		if maxPerTxUSD > 0 {
			batchCap = roundUSD(maxPerTxUSD)
		}
		if maxPerDayUSD > 0 {
			windowStart := p.CreatedAt.UTC().Add(-24 * time.Hour)
			dateFloor := windowStart.Add(-24 * time.Hour).Format("2006-01-02")
			capRows, err := conn.QueryContext(ctx, `
SELECT amount_usdc, created_at
FROM seller_payouts
WHERE status IN ('queued', 'in_flight', 'paid', 'self_submit_ready') AND substr(created_at, 1, 10) >= ?`, dateFloor)
			if err != nil {
				return err
			}
			var daySum float64
			for capRows.Next() {
				var amt float64
				var createdStr string
				if scanErr := capRows.Scan(&amt, &createdStr); scanErr != nil {
					_ = capRows.Close()
					return scanErr
				}
				if !parseTime(createdStr).Before(windowStart) {
					daySum += amt
				}
			}
			if capErr := capRows.Err(); capErr != nil {
				_ = capRows.Close()
				return capErr
			}
			_ = capRows.Close()
			daySum = roundUSD(daySum)
			remDay := roundUSD(maxPerDayUSD - daySum)
			if remDay < minPayoutUSDC {
				return fmt.Errorf("%w: 24h treasury payout cap %.2f reached", ErrPayoutCapExceeded, maxPerDayUSD)
			}
			if batchCap <= 0 || remDay < batchCap {
				batchCap = remDay
			}
		}

		var claimedIDs []int64
		var claimedUSD float64
		for _, er := range unpaid {
			next := roundUSD(claimedUSD + er.usd)
			if batchCap > 0 && next > batchCap {
				continue
			}
			claimedIDs = append(claimedIDs, er.id)
			claimedUSD = next
		}
		claimedUSD = roundUSD(claimedUSD)
		if len(claimedIDs) == 0 || claimedUSD < minPayoutUSDC {
			return fmt.Errorf("%w: unpaid earnings cannot fit within active payout cap %.2f", ErrPayoutCapExceeded, batchCap)
		}

		p.AmountUSDC = claimedUSD
		if _, err := conn.ExecContext(ctx, `
INSERT INTO seller_payouts (
	id, seller_account_id, payout_address, amount_usdc, status, mode,
	tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.SellerAccount, p.PayoutAddress, p.AmountUSDC, p.Status, p.Mode,
			p.TxHash, p.EIP3009Auth, p.TriggerReason, formatTime(p.CreatedAt), formatTime(p.SettledAt)); err != nil {
			return err
		}
		for i := 0; i < len(claimedIDs); i += 500 {
			end := min(i+500, len(claimedIDs))
			chunk := claimedIDs[i:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, 1+len(chunk))
			args = append(args, p.ID)
			for _, id := range chunk {
				args = append(args, id)
			}
			if _, err := conn.ExecContext(ctx, `UPDATE seller_earnings SET payout_batch_id = ? WHERE id IN (`+placeholders+`) AND payout_batch_id = ''`, args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return PayoutRecord{}, err
	}
	return p, nil
}

// SetPayoutEIP3009Auth persists signed EIP-3009 metadata onto an existing payout row.
func (s *Store) SetPayoutEIP3009Auth(ctx context.Context, payoutID, authJSON string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE seller_payouts SET eip3009_auth_json = ? WHERE id = ?`, authJSON, payoutID)
	return err
}

// ListPayouts returns full-ledger aggregates and recent payout history for a seller account.
func (s *Store) ListPayouts(ctx context.Context, sellerAccountID string) (inFlight, paid float64, history []PayoutRecord, err error) {
	aggRows, err := s.db.QueryContext(ctx, `
SELECT status, COALESCE(SUM(amount_usdc), 0)
FROM seller_payouts
WHERE seller_account_id = ?
GROUP BY status`, sellerAccountID)
	if err != nil {
		return 0, 0, nil, err
	}
	for aggRows.Next() {
		var status string
		var total float64
		if scanErr := aggRows.Scan(&status, &total); scanErr != nil {
			_ = aggRows.Close()
			return 0, 0, nil, scanErr
		}
		switch status {
		case "paid":
			paid += total
		case "queued", "in_flight", "self_submit_ready":
			inFlight += total
		}
	}
	if aggErr := aggRows.Err(); aggErr != nil {
		_ = aggRows.Close()
		return 0, 0, nil, aggErr
	}
	_ = aggRows.Close()

	rows, err := s.db.QueryContext(ctx, `
SELECT id, seller_account_id, payout_address, amount_usdc, status, mode,
       tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
FROM seller_payouts
WHERE seller_account_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 50`, sellerAccountID)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, scanErr := scanPayoutRow(rows)
		if scanErr != nil {
			return 0, 0, nil, scanErr
		}
		history = append(history, p)
	}
	if history == nil {
		history = []PayoutRecord{}
	}
	return roundUSD(inFlight), roundUSD(paid), history, rows.Err()
}

// ListAdminPayouts returns payout batches for operator review, optionally filtered by status.
func (s *Store) ListAdminPayouts(ctx context.Context, statusFilter string, limit int) ([]PayoutRecord, error) {
	statusFilter = strings.TrimSpace(statusFilter)
	if statusFilter != "" {
		switch statusFilter {
		case "queued", "in_flight", "paid", "failed", "self_submit_ready":
		default:
			return nil, fmt.Errorf("invalid status filter %q", statusFilter)
		}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if statusFilter != "" {
		orderClause := "ORDER BY created_at DESC, id DESC"
		if statusFilter == "queued" {
			orderClause = "ORDER BY created_at ASC, id ASC"
		}
		rows, err = s.db.QueryContext(ctx, `
SELECT id, seller_account_id, payout_address, amount_usdc, status, mode,
       tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
FROM seller_payouts
WHERE status = ?
`+orderClause+`
LIMIT ?`, statusFilter, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, seller_account_id, payout_address, amount_usdc, status, mode,
       tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
FROM seller_payouts
ORDER BY created_at DESC, id DESC
LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayoutRecord
	for rows.Next() {
		p, scanErr := scanPayoutRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, p)
	}
	if out == nil {
		out = []PayoutRecord{}
	}
	return out, rows.Err()
}

// MarkPayoutPaid marks a queued or in_flight payout batch as settled on-chain.
func (s *Store) MarkPayoutPaid(ctx context.Context, payoutID, txHash string, settledAt time.Time) (PayoutRecord, error) {
	payoutID = strings.TrimSpace(payoutID)
	txHash = strings.ToLower(strings.TrimSpace(txHash))
	if !txHashRe.MatchString(txHash) {
		return PayoutRecord{}, ErrInvalidTxHash
	}
	if settledAt.IsZero() {
		settledAt = time.Now().UTC()
	}
	var updated PayoutRecord
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
SELECT id, seller_account_id, payout_address, amount_usdc, status, mode,
       tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
FROM seller_payouts WHERE id = ?`, payoutID)
		p, err := scanPayoutRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPayoutNotFound
		}
		if err != nil {
			return err
		}
		if p.Status != "queued" && p.Status != "in_flight" && p.Status != "self_submit_ready" {
			return fmt.Errorf("%w: cannot mark %s payout as paid", ErrInvalidPayoutTransition, p.Status)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_payouts
SET status = 'paid', tx_hash = ?, settled_at = ?
WHERE id = ?`, txHash, formatTime(settledAt), payoutID); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return ErrDuplicateTxHash
			}
			return err
		}
		p.Status = "paid"
		p.TxHash = txHash
		p.SettledAt = settledAt.UTC()
		updated = p
		return nil
	})
	if err != nil {
		return PayoutRecord{}, err
	}
	return updated, nil
}

// FailPayoutAndRelease marks a queued or in_flight payout batch as failed and
// atomically releases its seller_earnings rows back to available_usdc.
func (s *Store) FailPayoutAndRelease(ctx context.Context, payoutID, reason string, failedAt time.Time) (PayoutRecord, error) {
	payoutID = strings.TrimSpace(payoutID)
	reason = strings.TrimSpace(reason)
	if failedAt.IsZero() {
		failedAt = time.Now().UTC()
	}
	var updated PayoutRecord
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
SELECT id, seller_account_id, payout_address, amount_usdc, status, mode,
       tx_hash, eip3009_auth_json, trigger_reason, created_at, settled_at
FROM seller_payouts WHERE id = ?`, payoutID)
		p, err := scanPayoutRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPayoutNotFound
		}
		if err != nil {
			return err
		}
		if p.Status != "queued" && p.Status != "in_flight" && p.Status != "self_submit_ready" {
			return fmt.Errorf("%w: cannot fail %s payout", ErrInvalidPayoutTransition, p.Status)
		}
		nextTrigger := "operator_failed"
		if reason != "" {
			if len(reason) > 120 {
				reason = reason[:120]
			}
			nextTrigger = "operator_failed: " + reason
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_payouts
SET status = 'failed', trigger_reason = ?, settled_at = ?
WHERE id = ?`, nextTrigger, formatTime(failedAt), payoutID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_earnings
SET payout_batch_id = ''
WHERE payout_batch_id = ?`, payoutID); err != nil {
			return err
		}
		p.Status = "failed"
		p.TriggerReason = nextTrigger
		p.SettledAt = failedAt.UTC()
		updated = p
		return nil
	})
	if err != nil {
		return PayoutRecord{}, err
	}
	return updated, nil
}

func scanPayoutRow(row rowScanner) (PayoutRecord, error) {
	var p PayoutRecord
	var created, settled string
	if err := row.Scan(&p.ID, &p.SellerAccount, &p.PayoutAddress, &p.AmountUSDC, &p.Status, &p.Mode,
		&p.TxHash, &p.EIP3009Auth, &p.TriggerReason, &created, &settled); err != nil {
		return PayoutRecord{}, err
	}
	p.CreatedAt = parseTime(created)
	p.SettledAt = parseTime(settled)
	return p, nil
}

// SetPayoutWallet binds or updates a seller account's default Base payout address.
func (s *Store) SetPayoutWallet(ctx context.Context, sellerAccountID, address, method string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO seller_payout_wallets (seller_account_id, payout_address, method, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(seller_account_id) DO UPDATE SET
	payout_address = excluded.payout_address,
	method = excluded.method,
	updated_at = excluded.updated_at`,
		sellerAccountID, address, method, formatTime(time.Now().UTC()))
	return err
}

// BindPayoutWalletIfUnset atomically binds sellerAccountID's initial payout address
// under BEGIN IMMEDIATE without ever overwriting an already-bound wallet.
func (s *Store) BindPayoutWalletIfUnset(ctx context.Context, sellerAccountID, address, method string) (boundAddr string, created bool, err error) {
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, execErr := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO seller_payout_wallets (seller_account_id, payout_address, method, updated_at)
VALUES (?, ?, ?, ?)`,
			sellerAccountID, address, method, formatTime(time.Now().UTC()))
		if execErr != nil {
			return execErr
		}
		n, _ := res.RowsAffected()
		created = n > 0
		return conn.QueryRowContext(ctx, `SELECT payout_address FROM seller_payout_wallets WHERE seller_account_id = ?`, sellerAccountID).Scan(&boundAddr)
	})
	return boundAddr, created, err
}

// GetPayoutWallet returns the bound Base payout address for a seller account, if any.
func (s *Store) GetPayoutWallet(ctx context.Context, sellerAccountID string) (address, method string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT payout_address, method FROM seller_payout_wallets WHERE seller_account_id = ?`, sellerAccountID).Scan(&address, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return address, method, true, nil
}

// SaveSIWEChallenge stores a single-use SIWE challenge without IP capping (for tests).
func (s *Store) SaveSIWEChallenge(ctx context.Context, c SIWEChallenge) error {
	return s.SaveSIWEChallengeWithCap(ctx, c, 0, time.Now().UTC())
}

// SaveSIWEChallengeWithCap prunes stale challenges, enforces an active per-IP limit,
// and stores a new single-use SIWE challenge inside BEGIN IMMEDIATE.
func (s *Store) SaveSIWEChallengeWithCap(ctx context.Context, c SIWEChallenge, maxPerIP int, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ip := strings.TrimSpace(c.ClientIP)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatFixedTime(now)
		// Keep consumed (used = 1) rows until expiry so Sybil challenge->mint loops
		// cannot reset the per-IP issuance window before TTL elapses.
		if _, err := conn.ExecContext(ctx, `DELETE FROM seller_siwe_challenges WHERE expires_at <= ?`, nowStr); err != nil {
			return err
		}
		if maxPerIP > 0 && ip != "" {
			var count int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_siwe_challenges WHERE client_ip = ? AND expires_at > ?`, ip, nowStr).Scan(&count); err != nil {
				return err
			}
			if count >= maxPerIP {
				return ErrChallengeRateLimited
			}
		}
		_, err := conn.ExecContext(ctx, `
INSERT INTO seller_siwe_challenges (nonce, wallet_address, message, client_ip, expires_at, used)
VALUES (?, ?, ?, ?, ?, 0)`, c.Nonce, c.WalletAddress, c.Message, ip, formatFixedTime(c.ExpiresAt))
		return err
	})
}

// PruneExpiredSIWEChallenges deletes expired SIWE challenge rows (retaining consumed rows until expiry).
func (s *Store) PruneExpiredSIWEChallenges(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM seller_siwe_challenges WHERE expires_at <= ?`, formatFixedTime(now))
	return err
}

// ConsumeSIWEChallenge atomically marks a SIWE challenge as used and returns it.
func (s *Store) ConsumeSIWEChallenge(ctx context.Context, nonce string, now time.Time) (SIWEChallenge, error) {
	var c SIWEChallenge
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var exp string
		var used int
		err := conn.QueryRowContext(ctx, `SELECT nonce, wallet_address, message, expires_at, used FROM seller_siwe_challenges WHERE nonce = ?`, nonce).
			Scan(&c.Nonce, &c.WalletAddress, &c.Message, &exp, &used)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("challenge_not_found")
		}
		if err != nil {
			return err
		}
		c.ExpiresAt = parseTime(exp)
		c.Used = used != 0
		if c.Used {
			return errors.New("challenge_already_used")
		}
		if now.After(c.ExpiresAt) {
			return errors.New("challenge_expired")
		}
		if _, err := conn.ExecContext(ctx, `UPDATE seller_siwe_challenges SET used = 1 WHERE nonce = ?`, nonce); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return SIWEChallenge{}, err
	}
	return c, nil
}

// SaveSellerAPIKey stores a minted ml_seller_ key hash.
func (s *Store) SaveSellerAPIKey(ctx context.Context, k SellerAPIKey) error {
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	if k.Status == "" {
		k.Status = "active"
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO seller_api_keys (id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		k.ID, k.SellerAccount, k.WalletAddress, k.KeyPrefix, k.KeyHash, k.Label, k.Status, formatTime(k.CreatedAt))
	return err
}

// LookupSellerAPIKeyByHash validates a seller API key hash.
func (s *Store) LookupSellerAPIKeyByHash(ctx context.Context, keyHash string) (SellerAPIKey, bool, error) {
	var k SellerAPIKey
	var created string
	err := s.db.QueryRowContext(ctx, `
SELECT id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at
FROM seller_api_keys WHERE key_hash = ? AND status = 'active'`, keyHash).
		Scan(&k.ID, &k.SellerAccount, &k.WalletAddress, &k.KeyPrefix, &k.KeyHash, &k.Label, &k.Status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return SellerAPIKey{}, false, nil
	}
	if err != nil {
		return SellerAPIKey{}, false, err
	}
	k.CreatedAt = parseTime(created)
	return k, true, nil
}

const offerSelectCols = `
SELECT id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
       encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier,
       cap_daily_usd, daily_spent_usd, daily_spent_day, rpm_cap, concurrency_cap,
       payout_address, status, healthy, consecutive_failures, first_failure_at, backoff_until,
       last_error_code, last_error_status, last_error_message, created_at, updated_at
FROM seller_offers`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOffer(row rowScanner) (Offer, error) {
	var o Offer
	var healthy int
	var firstFail, backoff, created, updated string
	err := row.Scan(
		&o.ID, &o.SellerAccountID, &o.ProviderID, &o.BaseURL, &o.RouteKind, &o.Model, &o.UpstreamModel,
		&o.EncryptedKey, &o.KeyFingerprint, &o.KeyLast4, &o.PricingMode, &o.CostMultiplier,
		&o.CapDailyUSD, &o.DailySpentUSD, &o.DailySpentDay, &o.RPMCap, &o.ConcurrencyCap,
		&o.PayoutAddress, &o.Status, &healthy, &o.ConsecutiveFailures, &firstFail, &backoff,
		&o.LastErrorCode, &o.LastErrorStatus, &o.LastErrorMessage, &created, &updated,
	)
	if err != nil {
		return Offer{}, err
	}
	o.Healthy = healthy != 0
	o.FirstFailureAt = parseTime(firstFail)
	o.BackoffUntil = parseTime(backoff)
	o.CreatedAt = parseTime(created)
	o.UpdatedAt = parseTime(updated)
	return o, nil
}

func scanOffers(rows *sql.Rows) ([]Offer, error) {
	var out []Offer
	for rows.Next() {
		o, err := scanOffer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if out == nil {
		out = []Offer{}
	}
	return out, rows.Err()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// formatFixedTime emits a fixed-width UTC timestamp so SQLite lexicographical
// comparisons (<, <=, >) match chronological order without '.' vs 'Z' skew.
func formatFixedTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, _ = time.Parse(time.RFC3339, s)
	}
	return t.UTC()
}
