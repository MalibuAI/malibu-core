package sellermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Gateway-owned seller state only: offers, health log, ml_seller_ keys and
// SIWE challenges. Balances, payout wallets and payouts belong to Coordinator
// /internal/seller-ledger/* (LedgerClient). Money is integer: micro-USD
// credits for caps/spend, basis points of the buyer charge for prices.
const (
	PricingModeBuyback        = "buyback"
	PricingModeCostMultiplier = "cost_multiplier"

	OfferStatusActive         = "active"
	OfferStatusInactive       = "inactive"
	OfferStatusChronicFailure = "system:chronic_failure"

	SellerKeyStatusActive  = "active"
	SellerKeyStatusRevoked = "revoked"

	HealthEventBackoff  = "backoff"
	HealthEventRetired  = "retired"
	HealthEventRecovery = "recovery"
	HealthEventRestored = "restored"
	HealthEventProbe    = "probe_failed"

	BpsDenominator = 10_000
	// MarketplaceFeeBps is Malibu's minimum fee (30% discount): a seller is
	// paid at most 70% of the buyer charge (7000 bps).
	MarketplaceFeeBps = 3_000
	// DefaultBuybackBps is retained as the legacy ceiling constant for
	// backwards-compatible response fields; buyback pricing_mode is retired
	// for new offers and updates.
	DefaultBuybackBps = BpsDenominator - MarketplaceFeeBps
	// Explicit discounts: 5%..70% seller share of the buyer charge, i.e. a
	// discount of 95%..30% off Malibu's rate card.
	MinCostMultiplierBps = 500
	MaxCostMultiplierBps = BpsDenominator - MarketplaceFeeBps

	// Discount pricing: a whole-number percent off Malibu's rate card that
	// maps to cost_multiplier_bps = (100 - discount) * 100. The store and the
	// earnings path accept the full 30..95 range; new prices deeper than
	// SafeMaxDiscountPercent need seller_marketplace.max_discount_percent,
	// because a release before v0.4.11 pays any stored share under 5000 bps at
	// its 9000 buyback share (blue/green overlap or rollback).
	MinDiscountPercent     = 30
	MaxDiscountPercent     = 95
	DefaultDiscountPercent = 50
	SafeMaxDiscountPercent = 50

	// SellerTermsVersion names the resale notice a seller accepts when
	// listing an offer (ack_provider_terms, ack_persists_state). Bump it
	// whenever the Console notice wording changes.
	SellerTermsVersion = "2026-12-16-v1"

	// CreditsPerUSD matches the Coordinator's integer micro-USD credit unit.
	CreditsPerUSD = 1_000_000
	// MaxCapDailyCredits is $1,000,000/day.
	MaxCapDailyCredits int64 = 1_000_000 * CreditsPerUSD

	// MaxActiveSellerKeysPerAccount bounds ml_seller_ key growth per seller.
	// Expired session keys do not count.
	MaxActiveSellerKeysPerAccount = 20
	// SellerSessionKeyTTL is the lifetime of a Console session key (label
	// SellerSessionKeyLabel or minted with session: true). Other keys never
	// expire.
	SellerSessionKeyTTL = 24 * time.Hour
	// SellerSessionKeyLabel is the label the Console mints its keys with.
	SellerSessionKeyLabel = "Malibu Console"

	maxHealthReasonLen = 256
	maxLabelLen        = 64
)

var (
	ErrDuplicateOffer       = errors.New("duplicate_offer_for_credential")
	ErrOfferNotFound        = errors.New("offer_not_found")
	ErrInvalidOffer         = errors.New("invalid_offer")
	ErrInvalidPricing       = errors.New("invalid_pricing")
	ErrChallengeRateLimited = errors.New("seller_challenge_rate_limited")
	ErrClientIPRequired     = errors.New("seller_challenge_client_ip_required")
	ErrChallengeNotFound    = errors.New("challenge_not_found")
	ErrChallengeUsed        = errors.New("challenge_already_used")
	ErrChallengeExpired     = errors.New("challenge_expired")
	ErrTooManySellerKeys    = errors.New("too_many_seller_keys")
	ErrSellerKeyNotFound    = errors.New("seller_key_not_found")
	ErrTermsAckRequired     = errors.New("seller_terms_ack_required")
)

// DiscountBps converts a whole-number discount percent (30..95) to
// cost_multiplier_bps (7000..500).
func DiscountBps(discountPercent int) (int, bool) {
	if discountPercent < MinDiscountPercent || discountPercent > MaxDiscountPercent {
		return 0, false
	}
	return (100 - discountPercent) * 100, true
}

// Offer is a seller's listed API-key / quota offer. EncryptedKey and
// KeyFingerprint are never serialized; only KeyLast4 is exposed.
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
	CostMultiplierBps   int       `json:"cost_multiplier_bps"`
	CapDailyCredits     int64     `json:"cap_daily_credits"`
	DailySpentCredits   int64     `json:"daily_spent_credits"`
	DailySpentDay       string    `json:"daily_spent_day"`
	RPMCap              int       `json:"rpm_cap,omitempty"`
	ConcurrencyCap      int       `json:"concurrency_cap,omitempty"`
	Status              string    `json:"status"`
	Healthy             bool      `json:"healthy"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	FirstFailureAt      time.Time `json:"first_failure_at,omitzero"`
	BackoffUntil        time.Time `json:"backoff_until,omitzero"`
	LastErrorCode       string    `json:"last_error_code,omitempty"`
	LastErrorStatus     int       `json:"last_error_status,omitempty"`
	LastErrorMessage    string    `json:"last_error_message,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	// TermsVersion and the ack times record the resale notice the seller
	// accepted at creation (server time). Empty for offers created before
	// the notice existed.
	TermsVersion       string    `json:"terms_version,omitempty"`
	AckProviderTermsAt time.Time `json:"ack_provider_terms_at,omitzero"`
	AckPersistsStateAt time.Time `json:"ack_persists_state_at,omitzero"`
}

// RemainingDailyCapCredits returns the remaining daily cap for day in credits,
// or -1 when the offer is uncapped.
func (o Offer) RemainingDailyCapCredits(day string) int64 {
	if o.CapDailyCredits <= 0 {
		return -1
	}
	spent := o.DailySpentCredits
	if o.DailySpentDay < day {
		spent = 0
	}
	return max(o.CapDailyCredits-spent, 0)
}

// PricingEligible reports whether o's stored pricing is within the active
// 30-95% discount range (cost_multiplier mode, 500..7000 bps). Legacy buyback
// offers and offers with discount < 30% (> 7000 bps) are excluded until
// repriced into range.
func (o Offer) PricingEligible() bool {
	return o.PricingMode == PricingModeCostMultiplier &&
		o.CostMultiplierBps >= MinCostMultiplierBps &&
		o.CostMultiplierBps <= MaxCostMultiplierBps
}

// EffectiveCostBps is the seller share in bps and the order-book sort key
// (cheapest effective cost first). Out-of-range legacy rows clamp defensively
// to MaxCostMultiplierBps so earnings can never exceed the 70% ceiling.
func (o Offer) EffectiveCostBps() int {
	if o.PricingEligible() {
		return o.CostMultiplierBps
	}
	return MaxCostMultiplierBps
}

// SellerEarnedCredits returns the provisional seller share of a buyer gross
// charge, rounded down. The Coordinator clamps it again at close.
func (o Offer) SellerEarnedCredits(grossCredits int64) int64 {
	if grossCredits <= 0 {
		return 0
	}
	bps := int64(o.EffectiveCostBps())
	return grossCredits/BpsDenominator*bps + grossCredits%BpsDenominator*bps/BpsDenominator
}

// HealthLogEvent records passive failures, backoffs, recoveries and retirements.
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

// SellerAPIKey is a scoped ml_seller_ key minted via SIWE. Only the SHA-256
// hash of the key is stored.
type SellerAPIKey struct {
	ID            string    `json:"id"`
	SellerAccount string    `json:"seller_account_id"`
	WalletAddress string    `json:"wallet_address"`
	KeyPrefix     string    `json:"key_prefix"`
	KeyHash       string    `json:"-"`
	Label         string    `json:"label,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	// ExpiresAt is set only for session keys; zero means no expiry.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// SIWEChallenge is a single-use SIWE challenge for seller key minting.
type SIWEChallenge struct {
	Nonce         string
	WalletAddress string
	Message       string
	ClientIP      string
	ExpiresAt     time.Time
	Used          bool
}

// OfferPatch lists the mutable fields for PATCH /v1/seller/offers/{id}.
type OfferPatch struct {
	PricingMode       *string
	CostMultiplierBps *int
	CapDailyCredits   *int64
	RPMCap            *int
	ConcurrencyCap    *int
	Status            *string
}

// FailureTransition is the OrderBook's passive-failure policy. It sees the
// offer with counters already bumped and returns the event type and backoff;
// the store keeps only a status change from active to retired.
type FailureTransition func(o *Offer, statusCode int, now time.Time) (eventType string, backoff time.Duration)

// Store is the SQLite persistence layer for the Gateway seller marketplace.
type Store struct {
	db *sql.DB
}

// storeMigrations are append-only, counted by PRAGMA user_version. Enums are
// validated in Go (no CHECK lists) so new values never need a table rebuild.
// Blue/green colours overlap and a rollback binary refuses a newer
// user_version, so migrations MUST stay additive and readable by the
// previous release.
// seller_offers also has the nullable offerAckColumns, added outside this
// list by ensureOfferAckColumns: a migration that rebuilds seller_offers
// MUST carry them.
var storeMigrations = []string{
	`
CREATE TABLE seller_offers (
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
	pricing_mode TEXT NOT NULL,
	cost_multiplier_bps INTEGER NOT NULL DEFAULT 9000 CHECK(typeof(cost_multiplier_bps) = 'integer'),
	cap_daily_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(cap_daily_credits) = 'integer' AND cap_daily_credits >= 0),
	daily_spent_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(daily_spent_credits) = 'integer' AND daily_spent_credits >= 0),
	daily_spent_day TEXT NOT NULL DEFAULT '',
	rpm_cap INTEGER NOT NULL DEFAULT 0 CHECK(rpm_cap >= 0),
	concurrency_cap INTEGER NOT NULL DEFAULT 0 CHECK(concurrency_cap >= 0),
	status TEXT NOT NULL,
	healthy INTEGER NOT NULL DEFAULT 1,
	consecutive_failures INTEGER NOT NULL DEFAULT 0,
	first_failure_at TEXT NOT NULL DEFAULT '',
	backoff_until TEXT NOT NULL DEFAULT '',
	last_error_code TEXT NOT NULL DEFAULT '',
	last_error_status INTEGER NOT NULL DEFAULT 0,
	last_error_message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_seller_offers_credential ON seller_offers(key_fingerprint, base_url, model);
CREATE INDEX idx_seller_offers_account ON seller_offers(seller_account_id);
CREATE INDEX idx_seller_offers_active_model ON seller_offers(status, model);

CREATE TABLE seller_health_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	offer_id TEXT NOT NULL,
	seller_account_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	status_code INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	backoff_seconds INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_seller_health_account ON seller_health_log(seller_account_id, id DESC);

CREATE TABLE seller_api_keys (
	id TEXT PRIMARY KEY,
	seller_account_id TEXT NOT NULL,
	wallet_address TEXT NOT NULL,
	key_prefix TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_seller_api_keys_account ON seller_api_keys(seller_account_id, status);

CREATE TABLE seller_siwe_challenges (
	nonce TEXT PRIMARY KEY,
	wallet_address TEXT NOT NULL,
	message TEXT NOT NULL,
	client_ip TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_seller_siwe_expires ON seller_siwe_challenges(expires_at);
CREATE INDEX idx_seller_siwe_ip_expires ON seller_siwe_challenges(client_ip, expires_at);
`,
	`
CREATE TABLE seller_bind_tickets (
	ticket_hash TEXT PRIMARY KEY,
	seller_account_id TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_seller_bind_tickets_account ON seller_bind_tickets(seller_account_id);
CREATE INDEX idx_seller_bind_tickets_expires ON seller_bind_tickets(expires_at);
`,
}

func sellerSQLiteDSN(path string) string {
	values := url.Values{}
	for _, pragma := range []string{
		"busy_timeout=5000",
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

// OpenStore opens (or creates) the seller marketplace SQLite database and
// applies pending migrations. It refuses a database written by a newer build.
func OpenStore(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("seller marketplace db path is required")
	}
	db, err := sql.Open("sqlite", sellerSQLiteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open seller marketplace db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureSellerKeyExpiryColumn(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureOfferAckColumns(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, groupSpendSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create seller group spend table: %w", err)
	}
	if _, err := db.ExecContext(ctx, denySchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create seller deny list table: %w", err)
	}
	if _, err := db.ExecContext(ctx, reportSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create seller report tables: %w", err)
	}
	// Every key listed so far has a holder row, so a later delete cannot
	// hide it from a stolen-key report (R009).
	if _, err := db.ExecContext(ctx, `INSERT INTO seller_key_holders (key_fingerprint, seller_account_id, first_seen_at) SELECT key_fingerprint, seller_account_id, MIN(created_at) FROM seller_offers GROUP BY key_fingerprint, seller_account_id ON CONFLICT DO NOTHING`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("backfill seller key holders: %w", err)
	}
	// Pause any pre-existing active offer using retired buyback pricing or a
	// seller share outside [MinCostMultiplierBps, MaxCostMultiplierBps]
	// (discount < 30% or > 95%) so it cannot serve until repriced into 30-95%,
	// and log a health event for each auto-paused offer.
	if err := s.pauseOutOfRangeOffers(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pause out-of-range seller offers: %w", err)
	}
	return s, nil
}

// ErrSchemaVersionAhead is returned when the seller marketplace DB's
// PRAGMA user_version exceeds len(storeMigrations).
var ErrSchemaVersionAhead = errors.New("seller marketplace DB schema version is ahead of this binary")

// CheckSchemaVersionReadOnly verifies that db's PRAGMA user_version does not
// exceed this binary's len(storeMigrations) without modifying db.
func CheckSchemaVersionReadOnly(ctx context.Context, db *sql.DB) error {
	var v int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("read seller marketplace schema version: %w", err)
	}
	if v > len(storeMigrations) {
		return fmt.Errorf("%w: seller marketplace db schema version %d is newer than this build (%d)", ErrSchemaVersionAhead, v, len(storeMigrations))
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var v int
		if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
			return fmt.Errorf("read seller marketplace schema version: %w", err)
		}
		if v > len(storeMigrations) {
			return fmt.Errorf("seller marketplace db schema version %d is newer than this build (%d)", v, len(storeMigrations))
		}
		for i := v; i < len(storeMigrations); i++ {
			if _, err := conn.ExecContext(ctx, storeMigrations[i]); err != nil {
				return fmt.Errorf("apply seller marketplace migration %d: %w", i+1, err)
			}
		}
		if v != len(storeMigrations) {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, len(storeMigrations))); err != nil {
				return fmt.Errorf("record seller marketplace schema version: %w", err)
			}
		}
		return nil
	})
}

// offerAckColumns are nullable seller_offers columns added outside the
// versioned migrations, so PRAGMA user_version is unchanged and the previous
// release (which names its columns) still opens and writes the database.
var offerAckColumns = []struct{ name, ddl string }{
	{"terms_version", "TEXT"},
	{"ack_provider_terms_at", "INTEGER CHECK(ack_provider_terms_at IS NULL OR typeof(ack_provider_terms_at) = 'integer')"},
	{"ack_persists_state_at", "INTEGER CHECK(ack_persists_state_at IS NULL OR typeof(ack_persists_state_at) = 'integer')"},
}

// ensureSellerKeyExpiryColumn adds seller_api_keys.expires_at (NULL = no
// expiry) outside the versioned migrations, so an older image, which names
// its columns, still opens and writes the database. On every start it then
// gives the session lifetime to active Console keys without an expiry
// (minted before v0.4.12, or by an older colour during an overlap or
// rollback) and marks session keys already past expiry revoked, so an older
// image never accepts them again.
func (s *Store) ensureSellerKeyExpiryColumn(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('seller_api_keys') WHERE name = 'expires_at'`).Scan(&n); err != nil {
			return fmt.Errorf("read seller_api_keys columns: %w", err)
		}
		if n == 0 {
			if _, err := conn.ExecContext(ctx, `ALTER TABLE seller_api_keys ADD COLUMN expires_at TEXT`); err != nil {
				return fmt.Errorf("add seller_api_keys.expires_at: %w", err)
			}
		}
		rows, err := conn.QueryContext(ctx, `SELECT id, created_at FROM seller_api_keys WHERE label = ? AND status = ? AND (expires_at IS NULL OR expires_at = '')`, SellerSessionKeyLabel, SellerKeyStatusActive)
		if err != nil {
			return fmt.Errorf("read console seller keys: %w", err)
		}
		type idCreated struct{ id, created string }
		var old []idCreated
		for rows.Next() {
			var k idCreated
			if err := rows.Scan(&k.id, &k.created); err != nil {
				rows.Close()
				return err
			}
			old = append(old, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range old {
			// An unparseable created_at gives an expiry in year 1: expired.
			exp := parseTime(k.created).Add(SellerSessionKeyTTL)
			if _, err := conn.ExecContext(ctx, `UPDATE seller_api_keys SET expires_at = ? WHERE id = ?`, formatFixedTime(exp), k.id); err != nil {
				return fmt.Errorf("expire console seller key: %w", err)
			}
		}
		return revokeExpiredSellerKeys(ctx, conn, "", time.Now().UTC())
	})
}

// revokeExpiredSellerKeys marks active keys past their expiry revoked (all
// accounts when account is empty), so an older image, which ignores
// expires_at, refuses them too.
func revokeExpiredSellerKeys(ctx context.Context, conn *sql.Conn, account string, now time.Time) error {
	q := `UPDATE seller_api_keys SET status = ? WHERE status = ? AND expires_at IS NOT NULL AND expires_at != '' AND expires_at <= ?`
	args := []any{SellerKeyStatusRevoked, SellerKeyStatusActive, formatFixedTime(now.UTC())}
	if account != "" {
		q += ` AND seller_account_id = ?`
		args = append(args, account)
	}
	if _, err := conn.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("revoke expired seller keys: %w", err)
	}
	return nil
}

// ensureOfferAckColumns adds any missing offerAckColumns. It runs in an
// immediate transaction so two colours starting together do not race.
func (s *Store) ensureOfferAckColumns(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, c := range offerAckColumns {
			var n int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('seller_offers') WHERE name = ?`, c.name).Scan(&n); err != nil {
				return fmt.Errorf("read seller_offers columns: %w", err)
			}
			if n > 0 {
				continue
			}
			if _, err := conn.ExecContext(ctx, "ALTER TABLE seller_offers ADD COLUMN "+c.name+" "+c.ddl); err != nil {
				return fmt.Errorf("add seller_offers.%s: %w", c.name, err)
			}
		}
		return nil
	})
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func validCapDailyCredits(v int64) bool { return v >= 0 && v <= MaxCapDailyCredits }

func validPricing(mode string, bps int) error {
	switch mode {
	case PricingModeCostMultiplier:
		if bps < MinCostMultiplierBps || bps > MaxCostMultiplierBps {
			return fmt.Errorf("%w: %w: cost_multiplier_bps must be between %d and %d", ErrInvalidOffer, ErrInvalidPricing, MinCostMultiplierBps, MaxCostMultiplierBps)
		}
		return nil
	case PricingModeBuyback:
		return fmt.Errorf("%w: %w: buyback pricing_mode is retired; use discount pricing (%d-%d%%)", ErrInvalidOffer, ErrInvalidPricing, MinDiscountPercent, MaxDiscountPercent)
	default:
		return fmt.Errorf("%w: %w: invalid pricing_mode", ErrInvalidOffer, ErrInvalidPricing)
	}
}

// pauseOutOfRangeOffers atomically pauses any active offer whose stored
// pricing falls outside the active 30-95% discount range (cost_multiplier,
// 500..7000 bps) and records a health-log event for each paused offer.
func (s *Store) pauseOutOfRangeOffers(ctx context.Context) error {
	now := time.Now().UTC()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
SELECT id, seller_account_id
FROM seller_offers
WHERE status = ?
  AND (pricing_mode != ? OR cost_multiplier_bps < ? OR cost_multiplier_bps > ?)`,
			OfferStatusActive, PricingModeCostMultiplier, MinCostMultiplierBps, MaxCostMultiplierBps,
		)
		if err != nil {
			return err
		}
		type target struct{ id, seller string }
		var paused []target
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.id, &t.seller); err != nil {
				_ = rows.Close()
				return err
			}
			paused = append(paused, t)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(paused) == 0 {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET status = ?, updated_at = ?
WHERE status = ?
  AND (pricing_mode != ? OR cost_multiplier_bps < ? OR cost_multiplier_bps > ?)`,
			OfferStatusInactive, formatFixedTime(now),
			OfferStatusActive, PricingModeCostMultiplier, MinCostMultiplierBps, MaxCostMultiplierBps,
		); err != nil {
			return err
		}
		for _, t := range paused {
			if err := insertHealthEvent(ctx, conn, HealthLogEvent{
				OfferID: t.id, SellerAccount: t.seller, EventType: HealthEventBackoff,
				Reason: "offer_paused_pricing_out_of_range_reprice_30_95", CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// CreateOffer inserts a new offer. A credential (key fingerprint) may be
// listed at most once per (base_url, model) across all sellers.
func (s *Store) CreateOffer(ctx context.Context, o Offer) (Offer, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(o.ID) == "" || strings.TrimSpace(o.SellerAccountID) == "" || o.EncryptedKey == "" || o.KeyFingerprint == "" {
		return Offer{}, fmt.Errorf("%w: id, seller_account_id, encrypted key and fingerprint are required", ErrInvalidOffer)
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = now
	}
	o.UpdatedAt = now
	if o.Status == "" {
		o.Status = OfferStatusActive
	}
	if o.Status != OfferStatusActive && o.Status != OfferStatusInactive {
		return Offer{}, fmt.Errorf("%w: status must be active or inactive", ErrInvalidOffer)
	}
	if o.PricingMode == "" {
		return Offer{}, fmt.Errorf("%w: pricing_mode is required", ErrInvalidOffer)
	}
	if err := validPricing(o.PricingMode, o.CostMultiplierBps); err != nil {
		return Offer{}, err
	}
	if !validCapDailyCredits(o.CapDailyCredits) {
		return Offer{}, fmt.Errorf("%w: cap_daily_credits must be between 0 and %d", ErrInvalidOffer, MaxCapDailyCredits)
	}
	// Every new offer carries the seller's resale acknowledgements.
	if o.TermsVersion == "" || o.AckProviderTermsAt.IsZero() || o.AckPersistsStateAt.IsZero() {
		return Offer{}, ErrTermsAckRequired
	}
	o.RPMCap = max(o.RPMCap, 0)
	o.ConcurrencyCap = max(o.ConcurrencyCap, 0)
	// Offers are created only after a successful live probe.
	o.Healthy = true
	o.DailySpentCredits = 0
	o.DailySpentDay = now.Format(time.DateOnly)
	o.ConsecutiveFailures = 0
	o.FirstFailureAt, o.BackoffUntil = time.Time{}, time.Time{}
	o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage = "", 0, ""
	// The deny-list check is part of the insert, so a create racing a
	// deny-list import (or, later, a stolen-key report) never lists a key.
	res, err := s.db.ExecContext(ctx, `
INSERT INTO seller_offers (
	id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
	encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier_bps,
	cap_daily_credits, daily_spent_credits, daily_spent_day, rpm_cap, concurrency_cap,
	status, healthy, consecutive_failures, first_failure_at, backoff_until,
	last_error_code, last_error_status, last_error_message, created_at, updated_at,
	terms_version, ack_provider_terms_at, ack_persists_state_at
) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, 1, 0, '', '', '', 0, '', ?, ?, ?, ?, ?
WHERE NOT EXISTS (SELECT 1 FROM seller_credential_denylist WHERE key_fingerprint = ? AND removed_at = '')`,
		o.ID, o.SellerAccountID, o.ProviderID, o.BaseURL, o.RouteKind, o.Model, o.UpstreamModel,
		o.EncryptedKey, o.KeyFingerprint, o.KeyLast4, o.PricingMode, o.CostMultiplierBps,
		o.CapDailyCredits, o.DailySpentDay, o.RPMCap, o.ConcurrencyCap,
		o.Status, formatFixedTime(o.CreatedAt), formatFixedTime(o.UpdatedAt),
		o.TermsVersion, o.AckProviderTermsAt.Unix(), o.AckPersistsStateAt.Unix(),
		o.KeyFingerprint,
	)
	if err != nil {
		if isUniqueViolation(err, "seller_offers.key_fingerprint") {
			var n int
			if s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_offers WHERE key_fingerprint = ? AND base_url = ? AND model = ? AND status = ? AND seller_account_id = ?`,
				o.KeyFingerprint, o.BaseURL, o.Model, OfferStatusReported, o.SellerAccountID).Scan(&n) == nil && n > 0 {
				return Offer{}, ErrReportedOfferExists
			}
			return Offer{}, ErrDuplicateOffer
		}
		return Offer{}, fmt.Errorf("create seller offer: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return Offer{}, fmt.Errorf("create seller offer: %w", err)
	} else if n != 1 {
		return Offer{}, ErrCredentialReported
	}
	return o, nil
}

// GetOffer returns an offer by ID. Internal use only: seller-triggered reads
// must use GetOfferForAccount.
func (s *Store) GetOffer(ctx context.Context, id string) (Offer, error) {
	o, err := scanOffer(s.db.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Offer{}, ErrOfferNotFound
	}
	return o, err
}

// GetOfferForAccount returns an offer only if sellerAccountID owns it.
func (s *Store) GetOfferForAccount(ctx context.Context, sellerAccountID, id string) (Offer, error) {
	o, err := scanOffer(s.db.QueryRowContext(ctx, offerSelectCols+` WHERE id = ? AND seller_account_id = ?`, id, sellerAccountID))
	if errors.Is(err, sql.ErrNoRows) {
		return Offer{}, ErrOfferNotFound
	}
	return o, err
}

// ListOffersByAccount returns all offers owned by a seller account, newest first.
func (s *Store) ListOffersByAccount(ctx context.Context, sellerAccountID string) ([]Offer, error) {
	rows, err := s.db.QueryContext(ctx, offerSelectCols+` WHERE seller_account_id = ? ORDER BY created_at DESC, id`, sellerAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOffers(rows)
}

// MaxAllOffersLimit is the hard cap on offers scanned in one ListAllOffers call.
const MaxAllOffersLimit = 10000

// ListAllOffers returns up to limit offers (clamped to MaxAllOffersLimit) across
// all sellers, newest first, for operator analytics, reporting whether more
// rows exist. Returns nil, false, nil when limit <= 0. Keys stay out of the
// JSON form (see Offer).
func (s *Store) ListAllOffers(ctx context.Context, limit int) ([]Offer, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	if limit > MaxAllOffersLimit {
		limit = MaxAllOffersLimit
	}
	rows, err := s.db.QueryContext(ctx, offerSelectCols+` ORDER BY created_at DESC, id LIMIT ?`, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	offers, err := scanOffers(rows)
	if err != nil {
		return nil, false, err
	}
	if len(offers) > limit {
		return offers[:limit], true, nil
	}
	return offers, false, nil
}

// ListActiveOffers returns every active, in-range offer whose key is not
// deny-listed, for order-book reloads. The pricing and deny checks also cover
// offers an older image left active.
func (s *Store) ListActiveOffers(ctx context.Context) ([]Offer, error) {
	rows, err := s.db.QueryContext(ctx, offerSelectCols+` WHERE status = ? AND pricing_mode = ? AND cost_multiplier_bps >= ? AND cost_multiplier_bps <= ? AND NOT EXISTS (SELECT 1 FROM seller_credential_denylist d WHERE d.key_fingerprint = seller_offers.key_fingerprint AND d.removed_at = '') ORDER BY created_at ASC, id`,
		OfferStatusActive, PricingModeCostMultiplier, MinCostMultiplierBps, MaxCostMultiplierBps)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOffers(rows)
}

// UpdateOffer atomically applies patch to an offer owned by sellerAccountID.
func (s *Store) UpdateOffer(ctx context.Context, sellerAccountID, offerID string, patch OfferPatch) (Offer, error) {
	var updated Offer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		o, err := scanOffer(conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		if err := applyOfferPatch(&o, patch); err != nil {
			return err
		}
		if patch.Status != nil && o.Status == OfferStatusActive {
			// R008: a listed key is never reactivated, even when an older
			// image left its offer in another status.
			var n int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_credential_denylist WHERE key_fingerprint = ? AND removed_at = ''`, o.KeyFingerprint).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrCredentialReported
			}
		}
		o.UpdatedAt = time.Now().UTC()
		if _, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET pricing_mode = ?, cost_multiplier_bps = ?, cap_daily_credits = ?, rpm_cap = ?, concurrency_cap = ?, status = ?, updated_at = ?
WHERE id = ? AND seller_account_id = ?`,
			o.PricingMode, o.CostMultiplierBps, o.CapDailyCredits, o.RPMCap, o.ConcurrencyCap, o.Status, formatFixedTime(o.UpdatedAt),
			offerID, sellerAccountID); err != nil {
			return err
		}
		updated = o
		return nil
	})
	return updated, err
}

func applyOfferPatch(o *Offer, patch OfferPatch) error {
	mode := o.PricingMode
	if patch.PricingMode != nil {
		mode = strings.TrimSpace(*patch.PricingMode)
	}
	pricingTouched := patch.PricingMode != nil || patch.CostMultiplierBps != nil
	if patch.PricingMode != nil && mode == PricingModeBuyback {
		return fmt.Errorf("%w: buyback pricing_mode is retired; use discount pricing (%d-%d%%)", ErrInvalidOffer, MinDiscountPercent, MaxDiscountPercent)
	}
	if patch.CostMultiplierBps != nil {
		if mode != PricingModeCostMultiplier {
			return fmt.Errorf("%w: cost_multiplier_bps applies only to cost_multiplier pricing", ErrInvalidOffer)
		}
		o.CostMultiplierBps = *patch.CostMultiplierBps
	} else if patch.PricingMode != nil && o.PricingMode != PricingModeCostMultiplier {
		return fmt.Errorf("%w: cost_multiplier_bps is required when switching to cost_multiplier pricing", ErrInvalidOffer)
	}
	if patch.CapDailyCredits != nil {
		if !validCapDailyCredits(*patch.CapDailyCredits) {
			return fmt.Errorf("%w: cap_daily_credits must be between 0 and %d", ErrInvalidOffer, MaxCapDailyCredits)
		}
		o.CapDailyCredits = *patch.CapDailyCredits
	}
	if patch.RPMCap != nil {
		o.RPMCap = max(*patch.RPMCap, 0)
	}
	if patch.ConcurrencyCap != nil {
		o.ConcurrencyCap = max(*patch.ConcurrencyCap, 0)
	}
	if patch.Status != nil {
		if o.Status == OfferStatusChronicFailure {
			return fmt.Errorf("%w: retired offers must pass check-again before reactivation", ErrInvalidOffer)
		}
		st := strings.TrimSpace(*patch.Status)
		if st != OfferStatusActive && st != OfferStatusInactive {
			return fmt.Errorf("%w: status must be active or inactive", ErrInvalidOffer)
		}
		if o.Status == OfferStatusReported {
			return ErrCredentialReported
		}
		o.Status = st
	}
	// Any pricing change or any active offer (including reactivating a paused
	// legacy offer) must satisfy the active 30-95% discount range. Pausing an
	// out-of-range legacy offer without changing its price remains allowed.
	if pricingTouched || o.Status == OfferStatusActive {
		if err := validPricing(mode, o.CostMultiplierBps); err != nil {
			return err
		}
	}
	o.PricingMode = mode
	return nil
}

// DeleteOffer removes an offer owned by sellerAccountID.
func (s *Store) DeleteOffer(ctx context.Context, sellerAccountID, offerID string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var fp string
		err := conn.QueryRowContext(ctx, `SELECT key_fingerprint FROM seller_offers WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID).Scan(&fp)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		// Keep who held the key: deleting an offer must not escape a later
		// stolen-key report (R009).
		if err := recordKeyHolderTx(ctx, conn, fp, sellerAccountID, time.Now().UTC()); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `DELETE FROM seller_offers WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID)
		return err
	})
}

// SellerAccountKnown reports whether the account has or had a seller key or
// offer.
func (s *Store) SellerAccountKnown(ctx context.Context, sellerAccountID string) (bool, error) {
	var known bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM seller_api_keys WHERE seller_account_id = ?1)
    OR EXISTS (SELECT 1 FROM seller_offers WHERE seller_account_id = ?1)
    OR EXISTS (SELECT 1 FROM seller_key_holders WHERE seller_account_id = ?1)`, sellerAccountID).Scan(&known)
	return known, err
}

// CloseSellerAccount removes a deleted account's offers with their stored
// vendor keys, and revokes its seller keys without their wallet and label. It
// returns the removed offer ids and is idempotent.
func (s *Store) CloseSellerAccount(ctx context.Context, sellerAccountID string, now time.Time) ([]string, error) {
	var ids []string
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `SELECT id, key_fingerprint FROM seller_offers WHERE seller_account_id = ?`, sellerAccountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var fingerprints []string
		for rows.Next() {
			var id, fp string
			if err := rows.Scan(&id, &fp); err != nil {
				return err
			}
			ids, fingerprints = append(ids, id), append(fingerprints, fp)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		// As in DeleteOffer: a later stolen-key report must still find the holder.
		for _, fp := range fingerprints {
			if err := recordKeyHolderTx(ctx, conn, fp, sellerAccountID, now.UTC()); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`DELETE FROM seller_offers WHERE seller_account_id = ?`,
			`DELETE FROM seller_bind_tickets WHERE seller_account_id = ?`,
			`DELETE FROM seller_siwe_challenges WHERE lower(wallet_address) IN (SELECT lower(wallet_address) FROM seller_api_keys WHERE seller_account_id = ? AND wallet_address <> '')`,
			`UPDATE seller_api_keys SET status = '` + SellerKeyStatusRevoked + `', wallet_address = '', label = '' WHERE seller_account_id = ?`,
		} {
			if _, err := conn.ExecContext(ctx, q, sellerAccountID); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

// AddOfferDailySpend adds deltaCredits to the daily spend, returning the stored
// day and total. Only a later day resets it; an earlier day adds to the current one.
func (s *Store) AddOfferDailySpend(ctx context.Context, offerID, day string, deltaCredits int64) (string, int64, error) {
	if deltaCredits < 0 || deltaCredits > MaxCapDailyCredits {
		return "", 0, fmt.Errorf("%w: spend delta out of range", ErrInvalidOffer)
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return "", 0, fmt.Errorf("%w: spend day must be YYYY-MM-DD", ErrInvalidOffer)
	}
	var (
		storedDay string
		spent     int64
	)
	err := s.db.QueryRowContext(ctx, `
UPDATE seller_offers
SET daily_spent_credits = CASE WHEN daily_spent_day >= ?1 THEN min(daily_spent_credits + ?2, ?4) ELSE ?2 END,
    daily_spent_day = max(daily_spent_day, ?1)
WHERE id = ?3
RETURNING daily_spent_day, daily_spent_credits`, day, deltaCredits, offerID, MaxCapDailyCredits).Scan(&storedDay, &spent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrOfferNotFound
	}
	return storedDay, spent, err
}

// groupSpendSchema is created at open, outside storeMigrations, so it never
// bumps user_version: an older Gateway image (blue/green overlap or a
// rollback) still opens the shared seller DB and simply ignores the table.
// SPEC-056-R007 ceilings count buyer spend per credential group (the key
// fingerprint until R008) per UTC day, apart from the offer rows so deleting
// and re-listing a key never resets it.
const groupSpendSchema = `
CREATE TABLE IF NOT EXISTS seller_group_daily_spend (
	key_fingerprint TEXT NOT NULL,
	day TEXT NOT NULL,
	spent_credits INTEGER NOT NULL,
	PRIMARY KEY (key_fingerprint, day)
)`

// groupSpendKeepDays is how long per-group daily spend rows are kept.
const groupSpendKeepDays = 7

// AddSpend adds deltaCredits to the offer's daily spend (as
// AddOfferDailySpend) and to credential group's spend for day, in one
// transaction. group "" means the offer row's key fingerprint. The group row
// is written even when the offer row is gone (deleted while serving), and
// then ErrOfferNotFound is returned after commit.
func (s *Store) AddSpend(ctx context.Context, offerID, group, day string, deltaCredits int64) (offerDay string, offerSpent, groupSpent int64, err error) {
	if deltaCredits < 0 || deltaCredits > MaxCapDailyCredits {
		return "", 0, 0, fmt.Errorf("%w: spend delta out of range", ErrInvalidOffer)
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return "", 0, 0, fmt.Errorf("%w: spend day must be YYYY-MM-DD", ErrInvalidOffer)
	}
	missing := false
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var fp string
		err := conn.QueryRowContext(ctx, `
UPDATE seller_offers
SET daily_spent_credits = CASE WHEN daily_spent_day >= ?1 THEN min(daily_spent_credits + ?2, ?4) ELSE ?2 END,
    daily_spent_day = max(daily_spent_day, ?1)
WHERE id = ?3
RETURNING daily_spent_day, daily_spent_credits, key_fingerprint`, day, deltaCredits, offerID, MaxCapDailyCredits).Scan(&offerDay, &offerSpent, &fp)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing = true
		case err != nil:
			return err
		}
		if group == "" {
			group = fp
		}
		if group == "" {
			return nil
		}
		return conn.QueryRowContext(ctx, `
INSERT INTO seller_group_daily_spend (key_fingerprint, day, spent_credits) VALUES (?1, ?2, ?3)
ON CONFLICT(key_fingerprint, day) DO UPDATE SET spent_credits = min(spent_credits + excluded.spent_credits, ?4)
RETURNING spent_credits`, group, day, deltaCredits, MaxCapDailyCredits).Scan(&groupSpent)
	})
	if err == nil && missing {
		err = ErrOfferNotFound
	}
	return offerDay, offerSpent, groupSpent, err
}

// GroupDailySpend returns each credential group's spend for day and prunes
// rows older than groupSpendKeepDays.
func (s *Store) GroupDailySpend(ctx context.Context, day string) (map[string]int64, error) {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return nil, fmt.Errorf("%w: spend day must be YYYY-MM-DD", ErrInvalidOffer)
	}
	// Pruning is best effort: a busy writer must not hide today's spend.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM seller_group_daily_spend WHERE day < ?`, d.AddDate(0, 0, -groupSpendKeepDays).Format(time.DateOnly))
	rows, err := s.db.QueryContext(ctx, `SELECT key_fingerprint, spent_credits FROM seller_group_daily_spend WHERE day = ?`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var g string
		var v int64
		if err := rows.Scan(&g, &v); err != nil {
			return nil, err
		}
		out[g] = v
	}
	return out, rows.Err()
}

// RecordOfferFailureTx records a passive failure, applies policy, and logs it.
func (s *Store) RecordOfferFailureTx(ctx context.Context, offerID string, statusCode int, errorCode, reason string, now time.Time, policy FailureTransition) (Offer, error) {
	if policy == nil {
		return Offer{}, errors.New("seller failure policy is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reason = truncateReason(reason)
	var updated Offer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		stored, err := scanOffer(conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, offerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		failed := stored
		failed.Healthy = false
		failed.ConsecutiveFailures++
		if failed.FirstFailureAt.IsZero() {
			failed.FirstFailureAt = now
		}
		failed.LastErrorStatus, failed.LastErrorCode, failed.LastErrorMessage = statusCode, errorCode, reason
		// The policy sees a copy; only the status it sets is kept.
		view := failed
		eventType, backoff := policy(&view, statusCode, now)
		if view.Status != stored.Status && (stored.Status != OfferStatusActive || view.Status != OfferStatusChronicFailure) {
			return errors.New("seller failure policy may only retire active offers")
		}
		failed.Status = view.Status
		backoff = max(backoff, 0)
		failed.BackoffUntil = now.Add(backoff)
		failed.UpdatedAt = now
		if err := writeOfferHealth(ctx, conn, failed); err != nil {
			return err
		}
		if err := insertHealthEvent(ctx, conn, HealthLogEvent{
			OfferID: stored.ID, SellerAccount: stored.SellerAccountID, EventType: eventType, StatusCode: statusCode,
			Reason: reason, BackoffSeconds: int64(backoff / time.Second), CreatedAt: now,
		}); err != nil {
			return err
		}
		updated = failed
		return nil
	})
	return updated, err
}

// RecordOfferSuccessTx clears failure state after a live success (status is
// kept); recovered reports a prior degradation. Healthy offers skip the lock.
func (s *Store) RecordOfferSuccessTx(ctx context.Context, offerID string, now time.Time) (Offer, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cur, err := s.GetOffer(ctx, offerID)
	if err != nil {
		return Offer{}, false, err
	}
	if !needsRecovery(cur) {
		return cur, false, nil
	}
	var (
		updated   Offer
		recovered bool
	)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		o, err := scanOffer(conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ?`, offerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		updated = o
		if !needsRecovery(o) {
			return nil
		}
		recovered = true
		resetOfferFailure(&o, now)
		if err := writeOfferHealth(ctx, conn, o); err != nil {
			return err
		}
		if err := insertHealthEvent(ctx, conn, HealthLogEvent{
			OfferID: o.ID, SellerAccount: o.SellerAccountID, EventType: HealthEventRecovery,
			StatusCode: 200, Reason: "live_request_succeeded", CreatedAt: now,
		}); err != nil {
			return err
		}
		updated = o
		return nil
	})
	return updated, recovered, err
}

func needsRecovery(o Offer) bool {
	return !o.Healthy || o.ConsecutiveFailures != 0 || !o.BackoffUntil.IsZero()
}

// RestoreOfferTx is the check-again transition: after a successful fresh
// probe it clears failure state and reactivates a retired offer for its owner.
func (s *Store) RestoreOfferTx(ctx context.Context, sellerAccountID, offerID string, now time.Time) (Offer, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var updated Offer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		o, err := scanOffer(conn.QueryRowContext(ctx, offerSelectCols+` WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		if o.Status != OfferStatusChronicFailure {
			return fmt.Errorf("%w: only a retired offer can be restored", ErrInvalidOffer)
		}
		resetOfferFailure(&o, now)
		restoreReason := "check_again_probe_succeeded"
		if o.PricingEligible() {
			o.Status = OfferStatusActive
		} else {
			// Legacy out-of-range offers stay paused until repriced into 30-95%.
			o.Status = OfferStatusInactive
			restoreReason = "check_again_probe_succeeded_reprice_required"
		}
		if err := writeOfferHealth(ctx, conn, o); err != nil {
			return err
		}
		if err := insertHealthEvent(ctx, conn, HealthLogEvent{
			OfferID: o.ID, SellerAccount: o.SellerAccountID, EventType: HealthEventRestored,
			StatusCode: 200, Reason: restoreReason, CreatedAt: now,
		}); err != nil {
			return err
		}
		updated = o
		return nil
	})
	return updated, err
}

// AppendProbeFailure logs a failed check-again probe for an offer owned by
// sellerAccountID without changing offer state.
func (s *Store) AppendProbeFailure(ctx context.Context, sellerAccountID, offerID string, statusCode int, reason string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var owner string
		err := conn.QueryRowContext(ctx, `SELECT seller_account_id FROM seller_offers WHERE id = ? AND seller_account_id = ?`, offerID, sellerAccountID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOfferNotFound
		}
		if err != nil {
			return err
		}
		return insertHealthEvent(ctx, conn, HealthLogEvent{
			OfferID: offerID, SellerAccount: owner, EventType: HealthEventProbe,
			StatusCode: statusCode, Reason: truncateReason(reason), CreatedAt: now,
		})
	})
}

func resetOfferFailure(o *Offer, now time.Time) {
	o.Healthy = true
	o.ConsecutiveFailures = 0
	o.FirstFailureAt, o.BackoffUntil = time.Time{}, time.Time{}
	o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage = "", 0, ""
	o.UpdatedAt = now
}

func writeOfferHealth(ctx context.Context, conn *sql.Conn, o Offer) error {
	_, err := conn.ExecContext(ctx, `
UPDATE seller_offers
SET status = ?, healthy = ?, consecutive_failures = ?, first_failure_at = ?, backoff_until = ?,
    last_error_code = ?, last_error_status = ?, last_error_message = ?, updated_at = ?
WHERE id = ?`,
		o.Status, boolInt(o.Healthy), o.ConsecutiveFailures, formatFixedTime(o.FirstFailureAt), formatFixedTime(o.BackoffUntil),
		o.LastErrorCode, o.LastErrorStatus, o.LastErrorMessage, formatFixedTime(o.UpdatedAt), o.ID)
	return err
}

func insertHealthEvent(ctx context.Context, conn *sql.Conn, e HealthLogEvent) error {
	_, err := conn.ExecContext(ctx, `
INSERT INTO seller_health_log (offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.OfferID, e.SellerAccount, e.EventType, e.StatusCode, e.Reason, e.BackoffSeconds, formatFixedTime(e.CreatedAt))
	return err
}

// ListHealthLog returns recent health events for a seller account, newest first.
func (s *Store) ListHealthLog(ctx context.Context, sellerAccountID string, limit int) ([]HealthLogEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, offer_id, seller_account_id, event_type, status_code, reason, backoff_seconds, created_at
FROM seller_health_log WHERE seller_account_id = ? ORDER BY id DESC LIMIT ?`, sellerAccountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HealthLogEvent{}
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

// NormalizeClientIP canonicalizes a client IP for per-IP limits: IPv4-mapped
// IPv6 is unmapped and IPv6 is grouped by /64. Invalid input returns "".
func NormalizeClientIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		p, err := addr.Prefix(64)
		if err != nil {
			return ""
		}
		return p.String()
	}
	return addr.String()
}

// SaveSIWEChallengeWithCap stores c under a per-IP cap (IP required when capped).
func (s *Store) SaveSIWEChallengeWithCap(ctx context.Context, c SIWEChallenge, maxPerIP int, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ip := NormalizeClientIP(c.ClientIP)
	if maxPerIP > 0 && ip == "" {
		return ErrClientIPRequired
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatFixedTime(now)
		// Consumed rows are kept until expiry so a challenge->mint loop cannot
		// reset the per-IP window early.
		if _, err := conn.ExecContext(ctx, `DELETE FROM seller_siwe_challenges WHERE expires_at <= ?`, nowStr); err != nil {
			return err
		}
		if maxPerIP > 0 {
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

// ConsumeSIWEChallenge marks a live challenge used only if verify accepts it,
// so a bad signature cannot burn someone else's nonce.
func (s *Store) ConsumeSIWEChallenge(ctx context.Context, nonce string, now time.Time, verify func(SIWEChallenge) error) (SIWEChallenge, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var c SIWEChallenge
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var exp string
		var used int
		err := conn.QueryRowContext(ctx, `SELECT nonce, wallet_address, message, expires_at, used FROM seller_siwe_challenges WHERE nonce = ?`, nonce).
			Scan(&c.Nonce, &c.WalletAddress, &c.Message, &exp, &used)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrChallengeNotFound
		}
		if err != nil {
			return err
		}
		c.ExpiresAt = parseTime(exp)
		if used != 0 {
			return ErrChallengeUsed
		}
		if c.ExpiresAt.IsZero() || !now.Before(c.ExpiresAt) {
			return ErrChallengeExpired
		}
		if err := verify(c); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE seller_siwe_challenges SET used = 1 WHERE nonce = ? AND used = 0`, nonce)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrChallengeUsed
		}
		c.Used = true
		return nil
	})
	if err != nil {
		return SIWEChallenge{}, err
	}
	return c, nil
}

// sellerKeyLive matches a key that is active and not expired at the bound
// time (the expires_at text is fixed width, so text order is time order).
const sellerKeyLive = `status = 'active' AND (expires_at IS NULL OR expires_at = '' OR expires_at > ?)`

// liveAt is the bound time for sellerKeyLive. A zero time would format as ""
// and make every expired key live, so it falls back to the wall clock.
func liveAt(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	return formatFixedTime(now.UTC())
}

// SaveSellerAPIKey stores a minted key hash, refusing once the account holds
// MaxActiveSellerKeysPerAccount live keys. A session key (ExpiresAt set) at
// the cap revokes the account's oldest live session keys to make room, so a
// Console seller is never locked out; other keys are refused. evicted lists
// the key IDs revoked.
func (s *Store) SaveSellerAPIKey(ctx context.Context, k SellerAPIKey) (evicted []string, err error) {
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	k.Status = SellerKeyStatusActive
	now := formatFixedTime(k.CreatedAt)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		evicted = nil
		if err := revokeExpiredSellerKeys(ctx, conn, k.SellerAccount, k.CreatedAt); err != nil {
			return err
		}
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_api_keys WHERE seller_account_id = ? AND `+sellerKeyLive, k.SellerAccount, now).Scan(&n); err != nil {
			return err
		}
		if over := n - MaxActiveSellerKeysPerAccount + 1; over > 0 {
			if k.ExpiresAt.IsZero() {
				return ErrTooManySellerKeys
			}
			rows, err := conn.QueryContext(ctx, `SELECT id FROM seller_api_keys WHERE seller_account_id = ? AND expires_at IS NOT NULL AND expires_at != '' AND `+sellerKeyLive+` ORDER BY created_at, id LIMIT ?`, k.SellerAccount, now, over)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				evicted = append(evicted, id)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(evicted) < over {
				return ErrTooManySellerKeys // the cap is held by keys that never expire
			}
			for _, id := range evicted {
				if _, err := conn.ExecContext(ctx, `UPDATE seller_api_keys SET status = ? WHERE id = ? AND status = ?`, SellerKeyStatusRevoked, id, SellerKeyStatusActive); err != nil {
					return err
				}
			}
		}
		var expires any
		if !k.ExpiresAt.IsZero() {
			expires = formatFixedTime(k.ExpiresAt)
		}
		_, err := conn.ExecContext(ctx, `
INSERT INTO seller_api_keys (id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			k.ID, k.SellerAccount, k.WalletAddress, k.KeyPrefix, k.KeyHash, k.Label, k.Status, now, expires)
		return err
	})
	if err != nil {
		return nil, err
	}
	return evicted, nil
}

// LookupSellerAPIKeyByHash returns the key with keyHash that is live
// (active, unexpired) at now, if any.
func (s *Store) LookupSellerAPIKeyByHash(ctx context.Context, keyHash string, now time.Time) (SellerAPIKey, bool, error) {
	k, err := scanSellerKey(s.db.QueryRowContext(ctx, sellerKeySelectCols+` WHERE key_hash = ? AND `+sellerKeyLive, keyHash, liveAt(now)))
	if errors.Is(err, sql.ErrNoRows) {
		return SellerAPIKey{}, false, nil
	}
	if err != nil {
		return SellerAPIKey{}, false, err
	}
	return k, true, nil
}

// ListSellerAPIKeys returns a seller account's keys (hashes never exposed).
func (s *Store) ListSellerAPIKeys(ctx context.Context, sellerAccountID string) ([]SellerAPIKey, error) {
	rows, err := s.db.QueryContext(ctx, sellerKeySelectCols+` WHERE seller_account_id = ? ORDER BY created_at DESC, id LIMIT 200`, sellerAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SellerAPIKey{}
	for rows.Next() {
		k, err := scanSellerKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeSellerAPIKey revokes a key owned by sellerAccountID.
func (s *Store) RevokeSellerAPIKey(ctx context.Context, sellerAccountID, keyID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE seller_api_keys SET status = ? WHERE id = ? AND seller_account_id = ? AND status = ?`,
		SellerKeyStatusRevoked, keyID, sellerAccountID, SellerKeyStatusActive)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrSellerKeyNotFound
	}
	return nil
}

// RevokeSellerAPIKeyByHash revokes the key with keyHash that is live at now
// (the bearer revoking itself).
func (s *Store) RevokeSellerAPIKeyByHash(ctx context.Context, keyHash string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE seller_api_keys SET status = ? WHERE key_hash = ? AND `+sellerKeyLive,
		SellerKeyStatusRevoked, keyHash, liveAt(now))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrSellerKeyNotFound
	}
	return nil
}

const sellerKeySelectCols = `SELECT id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at, COALESCE(expires_at, '') FROM seller_api_keys`

func scanSellerKey(row rowScanner) (SellerAPIKey, error) {
	var k SellerAPIKey
	var created, expires string
	if err := row.Scan(&k.ID, &k.SellerAccount, &k.WalletAddress, &k.KeyPrefix, &k.KeyHash, &k.Label, &k.Status, &created, &expires); err != nil {
		return SellerAPIKey{}, err
	}
	k.CreatedAt = parseTime(created)
	if expires != "" {
		k.ExpiresAt = parseTime(expires)
	}
	return k, nil
}

// withImmediateTx runs fn in BEGIN IMMEDIATE. COMMIT/ROLLBACK ignore ctx
// cancellation and panics roll back, so the one pooled conn never stays in a tx.
func (s *Store) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	finishCtx := context.WithoutCancel(ctx)
	committed := false
	defer func() {
		if committed {
			return
		}
		p := recover()
		_, _ = conn.ExecContext(finishCtx, `ROLLBACK`)
		if p != nil {
			panic(p)
		}
	}()
	if err = fn(conn); err != nil {
		return err
	}
	if _, err = conn.ExecContext(finishCtx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

const offerSelectCols = `
SELECT id, seller_account_id, provider_id, base_url, route_kind, model, upstream_model,
       encrypted_key, key_fingerprint, key_last4, pricing_mode, cost_multiplier_bps,
       cap_daily_credits, daily_spent_credits, daily_spent_day, rpm_cap, concurrency_cap,
       status, healthy, consecutive_failures, first_failure_at, backoff_until,
       last_error_code, last_error_status, last_error_message, created_at, updated_at,
       terms_version, ack_provider_terms_at, ack_persists_state_at
FROM seller_offers`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOffer(row rowScanner) (Offer, error) {
	var o Offer
	var healthy int
	var firstFail, backoff, created, updated string
	var termsVersion sql.NullString
	var ackTerms, ackState sql.NullInt64
	if err := row.Scan(
		&o.ID, &o.SellerAccountID, &o.ProviderID, &o.BaseURL, &o.RouteKind, &o.Model, &o.UpstreamModel,
		&o.EncryptedKey, &o.KeyFingerprint, &o.KeyLast4, &o.PricingMode, &o.CostMultiplierBps,
		&o.CapDailyCredits, &o.DailySpentCredits, &o.DailySpentDay, &o.RPMCap, &o.ConcurrencyCap,
		&o.Status, &healthy, &o.ConsecutiveFailures, &firstFail, &backoff,
		&o.LastErrorCode, &o.LastErrorStatus, &o.LastErrorMessage, &created, &updated,
		&termsVersion, &ackTerms, &ackState,
	); err != nil {
		return Offer{}, err
	}
	o.TermsVersion = termsVersion.String
	if ackTerms.Valid && ackTerms.Int64 > 0 {
		o.AckProviderTermsAt = time.Unix(ackTerms.Int64, 0).UTC()
	}
	if ackState.Valid && ackState.Int64 > 0 {
		o.AckPersistsStateAt = time.Unix(ackState.Int64, 0).UTC()
	}
	o.Healthy = healthy != 0
	o.FirstFailureAt = parseTime(firstFail)
	o.BackoffUntil = parseTime(backoff)
	o.CreatedAt = parseTime(created)
	o.UpdatedAt = parseTime(updated)
	return o, nil
}

func scanOffers(rows *sql.Rows) ([]Offer, error) {
	out := []Offer{}
	for rows.Next() {
		o, err := scanOffer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// isUniqueViolation reports whether err is a UNIQUE failure naming column
// (SQLite reports "UNIQUE constraint failed: table.col, ...").
func isUniqueViolation(err error, column string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	i := strings.Index(msg, "UNIQUE constraint failed:")
	return i >= 0 && strings.Contains(msg[i:], column)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func truncateReason(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxHealthReasonLen {
		return s
	}
	return strings.ToValidUTF8(s[:maxHealthReasonLen], "")
}

// formatFixedTime emits fixed-width UTC timestamps so SQLite string
// comparisons and ORDER BY match chronological order.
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
		return time.Time{}
	}
	return t.UTC()
}
