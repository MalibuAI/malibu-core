package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SPEC-052-R006 per-API-key safety controls: spending budgets, rolling UTC
// reset windows (daily/weekly/monthly), canonical allowed_models allowlists,
// and once-per-period spend-alert webhooks.
//
// A request is attributed to the key that first admitted it with a prepaid
// hold. Its cost is what it currently holds or has been charged on the
// prepaid balance: for the fleet hold, the charged credits plus, while open,
// the USDC and promo bounds; for a routed or media prepaid hold, its charge
// or, until charged, its bound. prepaid_request_keys keeps, per request, how
// much of that cost is counted toward the key (counted_credits) and how much
// is not (base_credits: charges settled before the key took the request over
// or before the key's last reset; holds still open then keep counting).
// prepaid_key_budgets keeps each key's running spent_credits, the sum of
// counted_credits of its requests in the current epoch. After every write that
// changes a request's cost the request is synced: its cost is recomputed and
// the difference applied to the key, so a budget check costs O(1) whatever the
// key's history.
//
// When budget_interval is daily, weekly, or monthly, rollover happens
// atomically inside the billing transaction whenever now crosses into a new
// UTC period (budget_period_start_utc), rebasing open holds into a fresh epoch
// without any cron race.
//
// An admission is checked after its hold is written, in the same immediate
// transaction as the balance check; a refusal rolls the transaction back, so a
// refused request writes nothing and concurrent requests cannot overshoot.
const keyBudgetSchema = `
CREATE TABLE IF NOT EXISTS prepaid_key_budgets (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    budget_credits INTEGER CHECK(budget_credits IS NULL OR budget_credits >= 0),
    spent_credits INTEGER NOT NULL DEFAULT 0,
    epoch_unix_ns INTEGER NOT NULL DEFAULT 0 CHECK(epoch_unix_ns >= 0),
    allowed_models_json TEXT NOT NULL DEFAULT '[]',
    default_trust_tier TEXT NOT NULL DEFAULT 'standard' CHECK(default_trust_tier IN ('standard', 'zdr', 'relay-blind', 'tee')),
    budget_interval TEXT NOT NULL DEFAULT 'none' CHECK(budget_interval IN ('none', 'daily', 'weekly', 'monthly')),
    budget_period_start_utc TEXT NOT NULL DEFAULT '',
    spend_alert_webhook_url TEXT NOT NULL DEFAULT '',
    spend_alert_signing_secret TEXT NOT NULL DEFAULT '',
    spend_alert_thresholds_json TEXT NOT NULL DEFAULT '[]',
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id)
);
CREATE TABLE IF NOT EXISTS prepaid_request_keys (
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    epoch_unix_ns INTEGER NOT NULL CHECK(epoch_unix_ns >= 0),
    base_credits INTEGER NOT NULL DEFAULT 0 CHECK(base_credits >= 0),
    counted_credits INTEGER NOT NULL DEFAULT 0 CHECK(counted_credits >= 0),
    open_hold INTEGER NOT NULL DEFAULT 0 CHECK(open_hold IN (0, 1)),
    created_unix_ns INTEGER NOT NULL CHECK(created_unix_ns >= 0),
    PRIMARY KEY(account_id, request_id)
);
CREATE INDEX IF NOT EXISTS idx_prepaid_request_keys_open ON prepaid_request_keys(account_id, key_id) WHERE open_hold = 1;
CREATE TABLE IF NOT EXISTS prepaid_key_spend_alerts (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    budget_period_start_utc TEXT NOT NULL,
    threshold_pct INTEGER NOT NULL CHECK(threshold_pct >= 1 AND threshold_pct <= 100),
    event_id TEXT NOT NULL,
    spent_credits INTEGER NOT NULL CHECK(spent_credits >= 0),
    budget_credits INTEGER NOT NULL CHECK(budget_credits > 0),
    budget_interval TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'delivered', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    next_attempt_unix_ns INTEGER NOT NULL DEFAULT 0 CHECK(next_attempt_unix_ns >= 0),
    last_result TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id, budget_period_start_utc, threshold_pct)
);
CREATE INDEX IF NOT EXISTS idx_prepaid_key_spend_alerts_pending
    ON prepaid_key_spend_alerts(status, next_attempt_unix_ns)
    WHERE status = 'pending';
`

const (
	// MaxKeyAllowedModels bounds a key's canonical model allowlist.
	MaxKeyAllowedModels = 50
	// MaxKeyAllowedModelLen bounds each raw model ID string in allowed_models.
	MaxKeyAllowedModelLen = 256
	// MaxKeySpendAlertThresholds bounds the number of percentage thresholds per key.
	MaxKeySpendAlertThresholds = 10

	BudgetIntervalNone    = "none"
	BudgetIntervalDaily   = "daily"
	BudgetIntervalWeekly  = "weekly"
	BudgetIntervalMonthly = "monthly"

	DefaultTrustTierStandard   = "standard"
	DefaultTrustTierZDR        = "zdr"
	DefaultTrustTierRelayBlind = "relay-blind"
	DefaultTrustTierTEE        = "tee"
)

var (
	// ErrKeyBudgetExceeded reports a hold the key's budget cannot cover, or a
	// retry of a request whose key differs from the caller's while either key has
	// a budget.
	ErrKeyBudgetExceeded = errors.New("prepaid: key budget exceeded")
	// errKeyBudgetReached is the ErrKeyBudgetExceeded refusal of a request
	// that would take the key past its budget (not an attribution clash).
	errKeyBudgetReached = fmt.Errorf("%w: budget reached", ErrKeyBudgetExceeded)
	// ErrKeyModelNotAllowed reports a request whose model is outside the key's
	// non-empty allowed_models allowlist.
	ErrKeyModelNotAllowed = errors.New("prepaid: model not allowed for key")
	// ErrKeyAllowedModelsInvalid reports an invalid allowed_models value.
	ErrKeyAllowedModelsInvalid = errors.New("prepaid: invalid allowed_models")
	// ErrKeyDefaultTrustTierInvalid reports an invalid default_trust_tier value.
	ErrKeyDefaultTrustTierInvalid = errors.New("prepaid: invalid default_trust_tier")
	// ErrKeyBudgetIntervalInvalid reports an invalid budget_interval value.
	ErrKeyBudgetIntervalInvalid = errors.New("prepaid: invalid budget_interval")
	// ErrKeySpendAlertInvalid reports invalid spend-alert webhook or threshold settings.
	ErrKeySpendAlertInvalid = errors.New("prepaid: invalid spend alert configuration")
)

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// ValidKeyID reports a key id the budget tables accept.
func ValidKeyID(keyID string) bool { return keyIDPattern.MatchString(keyID) }

// ValidBudgetInterval reports whether interval is a supported budget reset window.
func ValidBudgetInterval(interval string) bool {
	switch interval {
	case BudgetIntervalNone, BudgetIntervalDaily, BudgetIntervalWeekly, BudgetIntervalMonthly:
		return true
	default:
		return false
	}
}

// NormalizeDefaultTrustTier validates a per-key default trust tier. Empty
// normalizes to "standard". Unknown values fail closed.
func NormalizeDefaultTrustTier(raw string) (string, error) {
	switch raw {
	case "", DefaultTrustTierStandard:
		return DefaultTrustTierStandard, nil
	case DefaultTrustTierZDR, DefaultTrustTierRelayBlind, DefaultTrustTierTEE:
		return raw, nil
	default:
		return "", ErrKeyDefaultTrustTierInvalid
	}
}

// BudgetPeriodStart returns the deterministic UTC period start (RFC3339) for
// interval at now, or "" when interval is "none". Weekly periods start on
// Monday 00:00:00 UTC; monthly periods start on day 1 at 00:00:00 UTC.
func BudgetPeriodStart(interval string, now time.Time) string {
	t := now.UTC()
	switch interval {
	case BudgetIntervalDaily:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	case BudgetIntervalWeekly:
		offset := (int(t.Weekday()) + 6) % 7 // Monday=0 .. Sunday=6
		return time.Date(t.Year(), t.Month(), t.Day()-offset, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	case BudgetIntervalMonthly:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	default:
		return ""
	}
}

type publicModelIDOverlay struct {
	pubToCanon map[string]string
	canonToPub map[string]string
}

// SetPublicModelIDsOverlay atomically replaces the store's dynamic
// public_model_ids overlay (sourced from signed gateway_policy). Keys are
// normalized via publicModelIDKey and reserved/pool/default/malibu/ entries
// are dropped so direct callers stay safe. Passing an empty or nil map clears
// the overlay back to compiled baseline IDs only.
func (s *Store) SetPublicModelIDsOverlay(pubToCanon map[string]string) {
	if s == nil {
		return
	}
	if len(pubToCanon) == 0 {
		s.publicModelIDOverlay.Store(nil)
		return
	}
	normPairs := make(map[string]string, len(pubToCanon))
	for pub, canon := range pubToCanon {
		normPub := publicModelIDKey(pub)
		normCanon := strings.ToLower(strings.TrimSpace(canon))
		if normPub == "" || normCanon == "" || normPub == "default" || normCanon == "default" {
			continue
		}
		if strings.HasPrefix(normCanon, "malibu/") || isPoolScopedModelKey(normPub) || isPoolScopedModelKey(normCanon) {
			continue
		}
		normPairs[normPub] = normCanon
	}
	if len(normPairs) == 0 {
		s.publicModelIDOverlay.Store(nil)
		return
	}
	p2c := make(map[string]string, len(normPairs))
	c2p := make(map[string]string, len(normPairs))
	pubs := make([]string, 0, len(normPairs))
	for pub := range normPairs {
		pubs = append(pubs, pub)
	}
	sort.Strings(pubs)
	for _, pub := range pubs {
		canon := normPairs[pub]
		p2c[pub] = canon
		if _, exists := c2p[canon]; !exists {
			c2p[canon] = pub
		}
	}
	s.publicModelIDOverlay.Store(&publicModelIDOverlay{
		pubToCanon: p2c,
		canonToPub: c2p,
	})
}

// PublicModelIDsOverlay returns the immutable dynamic public_model_ids overlay
// maps (pubToCanon, canonToPub), or (nil, nil) when unset.
func (s *Store) PublicModelIDsOverlay() (pubToCanon, canonToPub map[string]string) {
	if s == nil {
		return nil, nil
	}
	ov := s.publicModelIDOverlay.Load()
	if ov == nil {
		return nil, nil
	}
	return ov.pubToCanon, ov.canonToPub
}

// HasDB reports whether the store is backed by an open SQLite database.
func (s *Store) HasDB() bool {
	return s != nil && s.db != nil
}

// NormalizeKeyAllowedModels validates and canonicalizes allowed_models using
// the store's active public_model_ids overlay in addition to compiled baseline IDs.
func (s *Store) NormalizeKeyAllowedModels(models []string) ([]string, error) {
	var p2c map[string]string
	if s != nil {
		p2c, _ = s.PublicModelIDsOverlay()
	}
	return NormalizeAllowedKeyModelsWithOverlay(models, p2c)
}

// CanonicalAllowedModelID normalizes a model ID through NormalizeModelKey and
// PublicModelIDFor, returning the clean public ID when registered or the
// normalized catalog key otherwise.
func CanonicalAllowedModelID(raw string) string {
	return CanonicalKeyModelWithOverlay(raw, nil)
}

// CanonicalKeyModelWithOverlay normalizes a model ID using compiled baseline
// IDs and an optional signed public_model_ids overlay. Permanent compiled public
// IDs are preserved; overlay-only models return their immutable canonical key
// so subsequent policy edits cannot brick persisted allowlists.
func CanonicalKeyModelWithOverlay(raw string, pubToCanon map[string]string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxKeyAllowedModelLen {
		return ""
	}
	norm := NormalizeModelKeyWithOverlay(trimmed, pubToCanon)
	if norm == "" {
		return ""
	}
	if pub := PublicModelIDFor(trimmed); pub != "" {
		return pub
	}
	return norm
}

// NormalizeAllowedModels validates, canonicalizes, deduplicates, and sorts an
// allowed_models list. Empty or nil returns an empty non-nil slice.
func NormalizeAllowedModels(models []string) ([]string, error) {
	return NormalizeAllowedKeyModelsWithOverlay(models, nil)
}

// NormalizeAllowedKeyModelsWithOverlay validates, canonicalizes, deduplicates,
// and sorts an allowed_models list using compiled baseline IDs and an optional
// signed public_model_ids overlay. Permanent compiled public IDs are stored as
// public IDs; overlay-only models persist their immutable canonical key so
// removing or remapping a dynamic public ID never breaks existing keys.
func NormalizeAllowedKeyModelsWithOverlay(models []string, pubToCanon map[string]string) ([]string, error) {
	if len(models) > MaxKeyAllowedModels {
		return nil, ErrKeyAllowedModelsInvalid
	}
	if len(models) == 0 {
		return []string{}, nil
	}
	seenNorm := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || len(trimmed) > MaxKeyAllowedModelLen {
			return nil, ErrKeyAllowedModelsInvalid
		}
		norm := NormalizeModelKeyWithOverlay(trimmed, pubToCanon)
		if norm == "" {
			return nil, ErrKeyAllowedModelsInvalid
		}
		if _, dup := seenNorm[norm]; dup {
			continue
		}
		seenNorm[norm] = struct{}{}
		canon := PublicModelIDFor(trimmed)
		if canon == "" {
			canon = norm
		}
		out = append(out, canon)
	}
	sort.Strings(out)
	return out, nil
}

// KeyModelAllowed reports whether model is permitted under allowedModels.
// An empty allowlist allows all models; a non-empty allowlist fails closed.
func KeyModelAllowed(allowedModels []string, model string) bool {
	return AllowedKeyModelWithOverlay(allowedModels, model, nil)
}

// AllowedKeyModelWithOverlay reports whether model is permitted under
// allowedModels using compiled baseline IDs and an optional signed
// public_model_ids overlay. Stored allowlist entries are normalized strictly
// against compiled baseline IDs (never the mutable overlay) so a legacy or
// manually stored alias can never silently widen after an overlay remap.
func AllowedKeyModelWithOverlay(allowedModels []string, model string, pubToCanon map[string]string) bool {
	if len(allowedModels) == 0 {
		return true
	}
	reqNorm := NormalizeModelKeyWithOverlay(model, pubToCanon)
	if reqNorm == "" {
		return false
	}
	for _, allowed := range allowedModels {
		if NormalizeModelKey(allowed) == reqNorm {
			return true
		}
	}
	return false
}

// NormalizeSpendAlertThresholds validates, deduplicates, and sorts threshold
// percentages in [1, 100].
func NormalizeSpendAlertThresholds(thresholds []int) ([]int, error) {
	if len(thresholds) > MaxKeySpendAlertThresholds {
		return nil, ErrKeySpendAlertInvalid
	}
	if len(thresholds) == 0 {
		return []int{}, nil
	}
	seen := make(map[int]struct{}, len(thresholds))
	out := make([]int, 0, len(thresholds))
	for _, pct := range thresholds {
		if pct < 1 || pct > 100 {
			return nil, ErrKeySpendAlertInvalid
		}
		if _, dup := seen[pct]; dup {
			continue
		}
		seen[pct] = struct{}{}
		out = append(out, pct)
	}
	sort.Ints(out)
	return out, nil
}

// KeyBudget is one key's safety controls and spend. BudgetCredits is nil when
// the key has no budget. SpendAlertSigningSecret is never serialized here.
type KeyBudget struct {
	KeyID                   string   `json:"key_id"`
	BudgetCredits           *int64   `json:"budget_credits"`
	SpentCredits            int64    `json:"spent_credits"`
	BudgetInterval          string   `json:"budget_interval"`
	BudgetPeriodStart       string   `json:"budget_period_start,omitempty"`
	AllowedModels           []string `json:"allowed_models"`
	DefaultTrustTier        string   `json:"default_trust_tier"`
	SpendAlertWebhookURL    string   `json:"spend_alert_webhook_url,omitempty"`
	SpendAlertThresholdsPct []int    `json:"spend_alert_thresholds_pct"`
	SpendAlertSecretSet     bool     `json:"spend_alert_secret_set"`
	IsResellerChild         bool     `json:"is_reseller_child,omitempty"`
}

// KeyBudgetUpdate describes a partial update to one key's safety controls.
type KeyBudgetUpdate struct {
	SetBudgetCredits        bool
	BudgetCredits           *int64
	ResetSpent              bool
	SetBudgetInterval       bool
	BudgetInterval          string
	SetAllowedModels        bool
	AllowedModels           []string
	SetDefaultTrustTier     bool
	DefaultTrustTier        string
	SetSpendAlertWebhookURL bool
	SpendAlertWebhookURL    string
	SetSpendAlertThresholds bool
	SpendAlertThresholdsPct []int
	RotateSpendAlertSecret  bool
	// SetIsResellerChild marks the key as an immutable reseller child key.
	// Once set to true (1), it can never be cleared back to false (0).
	SetIsResellerChild bool
	IsResellerChild    bool
}

// KeySpendAlert is one pending per-key threshold crossing queued for async
// signed webhook delivery.
type KeySpendAlert struct {
	AccountID         string
	KeyID             string
	BudgetPeriodStart string
	ThresholdPct      int
	EventID           string
	SpentCredits      int64
	BudgetCredits     int64
	BudgetInterval    string
	WebhookURL        string
	SigningSecret     string
	Attempts          int
	CreatedAt         time.Time
}

// SetKeySpendAlertNotifier registers a non-blocking callback invoked after a
// billing transaction commits new key spend-alert rows.
func (s *Store) SetKeySpendAlertNotifier(fn func()) {
	if fn == nil {
		s.keySpendAlertNotify.Store(nil)
		return
	}
	s.keySpendAlertNotify.Store(&fn)
}

func (s *Store) notifyKeySpendAlert() {
	if fn := s.keySpendAlertNotify.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

func (s *Store) ensureKeyBudgetTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, keyBudgetSchema); err != nil {
		return fmt.Errorf("key budget schema: %w", err)
	}
	for _, item := range []struct {
		column string
		sql    string
	}{
		{"allowed_models_json", `ALTER TABLE prepaid_key_budgets ADD COLUMN allowed_models_json TEXT NOT NULL DEFAULT '[]'`},
		{"default_trust_tier", `ALTER TABLE prepaid_key_budgets ADD COLUMN default_trust_tier TEXT NOT NULL DEFAULT 'standard' CHECK(default_trust_tier IN ('standard', 'zdr', 'relay-blind', 'tee'))`},
		{"budget_interval", `ALTER TABLE prepaid_key_budgets ADD COLUMN budget_interval TEXT NOT NULL DEFAULT 'none' CHECK(budget_interval IN ('none', 'daily', 'weekly', 'monthly'))`},
		{"budget_period_start_utc", `ALTER TABLE prepaid_key_budgets ADD COLUMN budget_period_start_utc TEXT NOT NULL DEFAULT ''`},
		{"spend_alert_webhook_url", `ALTER TABLE prepaid_key_budgets ADD COLUMN spend_alert_webhook_url TEXT NOT NULL DEFAULT ''`},
		{"spend_alert_signing_secret", `ALTER TABLE prepaid_key_budgets ADD COLUMN spend_alert_signing_secret TEXT NOT NULL DEFAULT ''`},
		{"spend_alert_thresholds_json", `ALTER TABLE prepaid_key_budgets ADD COLUMN spend_alert_thresholds_json TEXT NOT NULL DEFAULT '[]'`},
		{"is_reseller_child", `ALTER TABLE prepaid_key_budgets ADD COLUMN is_reseller_child INTEGER NOT NULL DEFAULT 0 CHECK(is_reseller_child IN (0, 1))`},
	} {
		exists, err := s.columnExists(ctx, "prepaid_key_budgets", item.column)
		if err != nil {
			return fmt.Errorf("key budget: check prepaid_key_budgets.%s: %w", item.column, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, item.sql); err != nil {
			return fmt.Errorf("key budget: migrate prepaid_key_budgets.%s: %w", item.column, err)
		}
	}
	return nil
}

type keyRow struct {
	budget                  *int64
	spent                   int64
	epoch                   int64
	allowedModels           []string
	defaultTrustTier        string
	budgetInterval          string
	budgetPeriodStart       string
	spendAlertWebhookURL    string
	spendAlertSigningSecret string
	spendAlertThresholds    []int
	isResellerChild         bool
}

func parseStringSliceJSON(raw string) []string {
	if raw == "" || raw == "[]" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		// An unreadable allowlist matches no model (fail closed) instead of
		// reading as empty, which would allow every model.
		return []string{unreadableAllowedModelsSentinel}
	}
	return out
}

// unreadableAllowedModelsSentinel stands for a stored allowlist that could not
// be parsed; NormalizeModelKey maps no model ID to it.
const unreadableAllowedModelsSentinel = "\x00unreadable-allowed-models"

// alertOnKeyBudgetReached queues the key's 100% (and higher) spend-alert
// thresholds after an admission was refused at the budget. The refused
// transaction rolled back, so without this the 100% alert would rarely fire.
func (s *Store) alertOnKeyBudgetReached(ctx context.Context, err error, accountID, keyID string, now time.Time) {
	if keyID == "" || !errors.Is(err, errKeyBudgetReached) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	enqueued := false
	txErr := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		kr, ok, err := loadKeyRowTx(ctx, conn, accountID, keyID)
		if err != nil || !ok {
			return err
		}
		if kr, err = rolloverKeyRowTx(ctx, conn, accountID, keyID, kr, now); err != nil {
			return err
		}
		if kr.budget == nil {
			return nil
		}
		enqueued, err = enqueueKeySpendAlertsTx(ctx, conn, accountID, keyID, kr, true, now)
		return err
	})
	if txErr == nil && enqueued {
		s.notifyKeySpendAlert()
	}
}

func parseIntSliceJSON(raw string) []int {
	if raw == "" || raw == "[]" {
		return []int{}
	}
	var out []int
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []int{}
	}
	return out
}

func marshalStringSliceJSON(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func marshalIntSliceJSON(v []int) string {
	if len(v) == 0 {
		return "[]"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func loadKeyRowTx(ctx context.Context, q allowanceDB, accountID, keyID string) (keyRow, bool, error) {
	var r keyRow
	var budget sql.NullInt64
	var allowedJSON, thresholdsJSON string
	var isChild int
	err := q.QueryRowContext(ctx, `
SELECT budget_credits, spent_credits, epoch_unix_ns,
       allowed_models_json, default_trust_tier, budget_interval, budget_period_start_utc,
       spend_alert_webhook_url, spend_alert_signing_secret, spend_alert_thresholds_json,
       is_reseller_child
  FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`,
		accountID, keyID).Scan(
		&budget, &r.spent, &r.epoch,
		&allowedJSON, &r.defaultTrustTier, &r.budgetInterval, &r.budgetPeriodStart,
		&r.spendAlertWebhookURL, &r.spendAlertSigningSecret, &thresholdsJSON,
		&isChild,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return keyRow{}, false, nil
	}
	if err != nil {
		return keyRow{}, false, fmt.Errorf("key budget: lookup: %w", err)
	}
	if budget.Valid {
		v := budget.Int64
		r.budget = &v
	}
	if r.budgetInterval == "" {
		r.budgetInterval = BudgetIntervalNone
	}
	if r.defaultTrustTier == "" {
		r.defaultTrustTier = DefaultTrustTierStandard
	}
	r.allowedModels = parseStringSliceJSON(allowedJSON)
	r.spendAlertThresholds = parseIntSliceJSON(thresholdsJSON)
	r.isResellerChild = isChild != 0
	return r, true, nil
}

func keyHasBudgetTx(ctx context.Context, q allowanceDB, accountID, keyID string) (bool, error) {
	if keyID == "" {
		return false, nil
	}
	r, ok, err := loadKeyRowTx(ctx, q, accountID, keyID)
	return ok && r.budget != nil, err
}

func ensureKeyRowTx(ctx context.Context, q allowanceDB, accountID, keyID string, now time.Time) (keyRow, error) {
	if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_key_budgets (account_id, key_id, budget_credits, spent_credits, epoch_unix_ns, updated_at_utc)
VALUES (?, ?, NULL, 0, 0, ?)
ON CONFLICT(account_id, key_id) DO NOTHING`, accountID, keyID, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return keyRow{}, fmt.Errorf("key budget: create key: %w", err)
	}
	r, _, err := loadKeyRowTx(ctx, q, accountID, keyID)
	return r, err
}

// rolloverKeyRowTx atomically resets spent_credits inside the active billing
// transaction when a key's rolling UTC budget_interval enters a new period.
func rolloverKeyRowTx(ctx context.Context, q allowanceDB, accountID, keyID string, kr keyRow, now time.Time) (keyRow, error) {
	if kr.budgetInterval == "" || kr.budgetInterval == BudgetIntervalNone {
		return kr, nil
	}
	periodStart := BudgetPeriodStart(kr.budgetInterval, now)
	// Roll forward only. Callers read the clock before taking the write
	// lock, so a caller that waited across a boundary may hold an earlier
	// period than the one already stored; rolling back would discard the
	// stored period's settled spend. RFC3339 UTC strings compare in time
	// order.
	if periodStart == "" || (kr.budgetPeriodStart != "" && periodStart <= kr.budgetPeriodStart) {
		return kr, nil
	}
	kr.budgetPeriodStart = periodStart
	kr.epoch = max(now.UTC().UnixNano(), kr.epoch+1)
	var err error
	if kr.spent, err = rebaseKeyRequestsTx(ctx, q, accountID, keyID, kr.epoch); err != nil {
		return keyRow{}, err
	}
	if _, err := q.ExecContext(ctx, `
UPDATE prepaid_key_budgets
   SET spent_credits = ?, epoch_unix_ns = ?, budget_period_start_utc = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ?`,
		kr.spent, kr.epoch, kr.budgetPeriodStart, now.UTC().Format(time.RFC3339Nano), accountID, keyID); err != nil {
		return keyRow{}, fmt.Errorf("key budget: rollover: %w", err)
	}
	return kr, nil
}

// requestPrepaidCostTx is what a request holds or has been charged on the
// prepaid balance. prepaid_holds.charged_credits is the gross of every charge
// of the fleet request, promo part included, so a charged promo hold is not
// added again; open promo and USDC bounds are.
func requestPrepaidCostTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int64, error) {
	var cost int64
	err := q.QueryRowContext(ctx, `
SELECT
  COALESCE((SELECT ph.charged_credits + CASE WHEN ph.status <> 'charged' THEN ph.bound_credits ELSE 0 END
              FROM prepaid_holds ph WHERE ph.account_id = ?1 AND ph.request_id = ?2), 0)
+ COALESCE((SELECT pc.bound_credits FROM promo_credit_holds pc
             WHERE pc.account_id = ?1 AND pc.request_id = ?2 AND pc.source_type = 'fleet' AND pc.status <> 'charged'), 0)
+ COALESCE((SELECT SUM(COALESCE(rc.gross_credits, rh.bound_credits))
              FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
             WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid'), 0)
+ COALESCE((SELECT SUM(COALESCE(mc.gross_credits, mh.bound_credits))
              FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
             WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid'), 0)`,
		accountID, requestID).Scan(&cost)
	if err != nil {
		return 0, fmt.Errorf("key budget: request cost: %w", err)
	}
	return cost, nil
}

// rebaseKeyRequestsTx starts keyID's new epoch: requests with open holds
// keep those holds counted and leave their settled charges as base, and the
// key's spend becomes the sum. Fully settled requests rebase on their next
// sync; their settled cost cannot change before then, since a charge needs an
// open hold (of any bound, zero included) and admitting one syncs. It reads
// only the key's requests with an open hold, through a partial index.
func rebaseKeyRequestsTx(ctx context.Context, q allowanceDB, accountID, keyID string, newEpoch int64) (int64, error) {
	rows, err := q.QueryContext(ctx, `
SELECT request_id FROM prepaid_request_keys WHERE account_id = ? AND key_id = ? AND open_hold = 1`, accountID, keyID)
	if err != nil {
		return 0, fmt.Errorf("key budget: rebase list: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	var total int64
	for _, id := range ids {
		settled, err := requestSettledCostTx(ctx, q, accountID, id)
		if err != nil {
			return 0, err
		}
		cost, err := requestPrepaidCostTx(ctx, q, accountID, id)
		if err != nil {
			return 0, err
		}
		open := max(cost-settled, 0)
		if _, err := q.ExecContext(ctx, `
UPDATE prepaid_request_keys SET epoch_unix_ns = ?, base_credits = ?, counted_credits = ?
 WHERE account_id = ? AND request_id = ?`, newEpoch, settled, open, accountID, id); err != nil {
			return 0, fmt.Errorf("key budget: rebase: %w", err)
		}
		total += open
	}
	return total, nil
}

// requestHasOpenHoldTx reports whether the request has a prepaid hold that
// can still be charged: an uncharged fleet or fleet promo hold, or a routed
// prepaid hold without a charge. A zero bound counts: its charge is the
// ledger's, not capped by the bound.
func requestHasOpenHoldTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int, error) {
	var open int
	err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_holds WHERE account_id = ?1 AND request_id = ?2 AND status <> 'charged')
    OR EXISTS(SELECT 1 FROM promo_credit_holds WHERE account_id = ?1 AND request_id = ?2 AND source_type = 'fleet' AND status <> 'charged')
    OR EXISTS(SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
               WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid' AND rc.hold_id IS NULL)
    OR EXISTS(SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
               WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`,
		accountID, requestID).Scan(&open)
	if err != nil {
		return 0, fmt.Errorf("key budget: open hold: %w", err)
	}
	return open, nil
}

// requestSettledCostTx is the part of a request's cost already charged:
// the fleet hold's charges and the routed prepaid charges. It never falls.
func requestSettledCostTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int64, error) {
	var settled int64
	err := q.QueryRowContext(ctx, `
SELECT
  COALESCE((SELECT ph.charged_credits FROM prepaid_holds ph WHERE ph.account_id = ?1 AND ph.request_id = ?2), 0)
+ COALESCE((SELECT SUM(rc.gross_credits)
              FROM routed_holds rh JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
             WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid'), 0)
+ COALESCE((SELECT SUM(mc.gross_credits)
              FROM media_holds mh JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
             WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid'), 0)`,
		accountID, requestID).Scan(&settled)
	if err != nil {
		return 0, fmt.Errorf("key budget: settled cost: %w", err)
	}
	return settled, nil
}

// keyAdmission is prepared before an admission writes its hold and finished
// after it.
type keyAdmission struct {
	accountID, requestID string
	keyID                string // key the request's cost is counted toward; "" for none
	budget               *int64
	spentBefore          int64
	alertEnqueued        bool
	// budgetAfter and spentAfter are the key's budget and spend once the
	// admission's hold is counted; set by finishKeyAdmissionTx.
	budgetAfter *int64
	spentAfter  int64
}

// remainingAfter is the key's budget left in this interval after the
// admission's hold, or nil when the key has no budget.
func (a keyAdmission) remainingAfter() *int64 {
	if a.keyID == "" || a.budgetAfter == nil {
		return nil
	}
	rem := max(*a.budgetAfter-a.spentAfter, 0)
	return &rem
}

// prepareKeyAdmissionTx attributes the request to callerKey if it is new to
// the budget tables, enforces the key's allowed_models allowlist (defense in
// depth), performs atomic UTC period rollover if due, and refuses a retry
// whose attributed key differs from the caller's while either key has a budget.
func prepareKeyAdmissionTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey, model string, now time.Time) (keyAdmission, error) {
	return prepareKeyAdmissionModeWithOverlayTx(ctx, q, accountID, requestID, callerKey, model, now, true, nil)
}

// prepareKeyAdmissionNoRefuseTx is prepareKeyAdmissionTx for a request that
// was already served (routed late admit, SPEC-005 §2.1d item 6): it
// attributes the request exactly as prepareKeyAdmissionTx would, but never
// refuses for an attribution clash or the key's allowed_models allowlist, so
// the request's cost still counts toward its key. A request already
// attributed to another key stays with that key.
func prepareKeyAdmissionNoRefuseTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey, model string, now time.Time) (keyAdmission, error) {
	return prepareKeyAdmissionModeWithOverlayTx(ctx, q, accountID, requestID, callerKey, model, now, false, nil)
}

func (s *Store) storePrepareKeyAdmissionTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey, model string, now time.Time) (keyAdmission, error) {
	var p2c map[string]string
	if s != nil {
		p2c, _ = s.PublicModelIDsOverlay()
	}
	return prepareKeyAdmissionModeWithOverlayTx(ctx, q, accountID, requestID, callerKey, model, now, true, p2c)
}

func (s *Store) storePrepareKeyAdmissionNoRefuseTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey, model string, now time.Time) (keyAdmission, error) {
	var p2c map[string]string
	if s != nil {
		p2c, _ = s.PublicModelIDsOverlay()
	}
	return prepareKeyAdmissionModeWithOverlayTx(ctx, q, accountID, requestID, callerKey, model, now, false, p2c)
}

func prepareKeyAdmissionModeWithOverlayTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey, model string, now time.Time, refuse bool, pubToCanon map[string]string) (keyAdmission, error) {
	a := keyAdmission{accountID: accountID, requestID: requestID}
	var attributed string
	err := q.QueryRowContext(ctx, `
SELECT key_id FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`, accountID, requestID).Scan(&attributed)
	switch {
	case err == nil:
		if refuse && attributed != callerKey {
			for _, k := range []string{attributed, callerKey} {
				has, err := keyHasBudgetTx(ctx, q, accountID, k)
				if err != nil {
					return a, err
				}
				if has {
					return a, ErrKeyBudgetExceeded
				}
			}
			// The caller's own allowlist applies even when it reuses a
			// request id attributed to another key.
			if callerKey != "" {
				ckr, ok, err := loadKeyRowTx(ctx, q, accountID, callerKey)
				if err != nil {
					return a, err
				}
				if ok && len(ckr.allowedModels) > 0 && !AllowedKeyModelWithOverlay(ckr.allowedModels, model, pubToCanon) {
					return a, ErrKeyModelNotAllowed
				}
			}
		}
		a.keyID = attributed
	case !errors.Is(err, sql.ErrNoRows):
		return a, fmt.Errorf("key budget: attribution lookup: %w", err)
	case callerKey == "":
		return a, nil
	default:
		kr, err := ensureKeyRowTx(ctx, q, accountID, callerKey, now)
		if err != nil {
			return a, err
		}
		if refuse && len(kr.allowedModels) > 0 && !AllowedKeyModelWithOverlay(kr.allowedModels, model, pubToCanon) {
			return a, ErrKeyModelNotAllowed
		}
		kr, err = rolloverKeyRowTx(ctx, q, accountID, callerKey, kr, now)
		if err != nil {
			return a, err
		}
		// Charges the request settled before the key took it over are not
		// the key's; holds still open are, until they settle.
		base, err := requestSettledCostTx(ctx, q, accountID, requestID)
		if err != nil {
			return a, err
		}
		if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, base_credits, counted_credits, created_unix_ns)
VALUES (?, ?, ?, ?, ?, 0, ?)`, accountID, requestID, callerKey, kr.epoch, base, now.UTC().UnixNano()); err != nil {
			return a, fmt.Errorf("key budget: attribute: %w", err)
		}
		a.keyID = callerKey
		a.budget = kr.budget
		a.spentBefore = kr.spent
		return a, nil
	}
	kr, ok, err := loadKeyRowTx(ctx, q, accountID, a.keyID)
	if err != nil {
		return a, err
	}
	if ok {
		if refuse && len(kr.allowedModels) > 0 && !AllowedKeyModelWithOverlay(kr.allowedModels, model, pubToCanon) {
			return a, ErrKeyModelNotAllowed
		}
		kr, err = rolloverKeyRowTx(ctx, q, accountID, a.keyID, kr, now)
		if err != nil {
			return a, err
		}
	}
	a.budget = kr.budget
	a.spentBefore = kr.spent
	return a, nil
}

// finishKeyAdmissionTx syncs the request after its hold was written and
// refuses the admission if the key is over its budget, or was already spent
// out before it. The caller must roll back on ErrKeyBudgetExceeded.
func finishKeyAdmissionTx(ctx context.Context, q allowanceDB, a *keyAdmission, now time.Time) error {
	if a.keyID == "" {
		return nil
	}
	kr, enqueued, err := syncRequestKeyTx(ctx, q, a.accountID, a.requestID, now)
	if err != nil {
		return err
	}
	// Refuse past the budget, and refuse a key already at its budget anything
	// that does not lower its spend (a zero bound included).
	if kr.budget != nil && (kr.spent > *kr.budget || (a.spentBefore >= *kr.budget && kr.spent >= a.spentBefore)) {
		return errKeyBudgetReached
	}
	a.alertEnqueued = enqueued
	a.budgetAfter, a.spentAfter = kr.budget, kr.spent
	return nil
}

func thresholdReached(spent, budget int64, pct int) bool {
	if budget <= 0 || pct <= 0 {
		return false
	}
	if spent >= budget {
		return true
	}
	// Both spent and budget are capped well below math.MaxInt64/100, but guard
	// against overflow defensively.
	if spent > math.MaxInt64/100 || budget > math.MaxInt64/100 {
		return (spent / 100) >= (budget*int64(pct))/10000
	}
	return spent*100 >= budget*int64(pct)
}

func keySpendAlertEventID(accountID, keyID, periodKey string, pct int) string {
	sum := sha256.Sum256([]byte(accountID + "|" + keyID + "|" + periodKey + "|" + strconv.Itoa(pct)))
	return "evt_kba_" + hex.EncodeToString(sum[:12])
}

// maxPendingKeySpendAlertsPerAccount caps undelivered alerts per account;
// further crossings are dropped until the queue drains.
const maxPendingKeySpendAlertsPerAccount = 50

// keySpendAlertsPerAccountPerSweep keeps one account's slow webhook from
// taking every delivery slot in a sweep.
const keySpendAlertsPerAccountPerSweep = 2

// enqueueKeySpendAlertsTx queues the thresholds the key's spend has reached.
// With refusedAtBudget it queues only thresholds of 100% and above: an
// admission was refused because it would pass the budget, which says nothing
// about lower thresholds. The stored spend is always the key's real spend.
func enqueueKeySpendAlertsTx(ctx context.Context, q allowanceDB, accountID, keyID string, kr keyRow, refusedAtBudget bool, now time.Time) (bool, error) {
	if kr.budget == nil || *kr.budget <= 0 || kr.spendAlertWebhookURL == "" || kr.spendAlertSigningSecret == "" || len(kr.spendAlertThresholds) == 0 {
		return false, nil
	}
	periodKey := kr.budgetPeriodStart
	if periodKey == "" {
		periodKey = "epoch:" + strconv.FormatInt(kr.epoch, 10)
	}
	// Bound one account's share of the shared delivery queue.
	var pending int
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(*) FROM prepaid_key_spend_alerts WHERE account_id = ? AND status = 'pending'`, accountID).Scan(&pending); err != nil {
		return false, fmt.Errorf("key budget: count pending spend alerts: %w", err)
	}
	if pending >= maxPendingKeySpendAlertsPerAccount {
		return false, nil
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	enqueued := false
	for _, pct := range kr.spendAlertThresholds {
		reached := thresholdReached(kr.spent, *kr.budget, pct)
		if refusedAtBudget {
			reached = pct >= 100
		}
		if !reached {
			continue
		}
		eventID := keySpendAlertEventID(accountID, keyID, periodKey, pct)
		res, err := q.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_key_spend_alerts
    (account_id, key_id, budget_period_start_utc, threshold_pct, event_id,
     spent_credits, budget_credits, budget_interval, status, attempts,
     next_attempt_unix_ns, last_result, created_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, '', ?, ?)`,
			accountID, keyID, periodKey, pct, eventID,
			kr.spent, *kr.budget, kr.budgetInterval, now.UTC().UnixNano(), nowStr, nowStr)
		if err != nil {
			return false, fmt.Errorf("key budget: enqueue spend alert: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			enqueued = true
		}
	}
	return enqueued, nil
}

// syncRequestKeyTx recomputes an attributed request's cost and applies the
// change to its key's spend. A request last counted before the key's reset
// keeps that amount as its base; only cost beyond it counts again.
func syncRequestKeyTx(ctx context.Context, q allowanceDB, accountID, requestID string, now time.Time) (keyRow, bool, error) {
	var keyID string
	var epoch, base, counted int64
	err := q.QueryRowContext(ctx, `
SELECT key_id, epoch_unix_ns, base_credits, counted_credits FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`,
		accountID, requestID).Scan(&keyID, &epoch, &base, &counted)
	if errors.Is(err, sql.ErrNoRows) {
		return keyRow{}, false, nil
	}
	if err != nil {
		return keyRow{}, false, fmt.Errorf("key budget: attribution lookup: %w", err)
	}
	kr, err := ensureKeyRowTx(ctx, q, accountID, keyID, now)
	if err != nil {
		return keyRow{}, false, err
	}
	kr, err = rolloverKeyRowTx(ctx, q, accountID, keyID, kr, now)
	if err != nil {
		return keyRow{}, false, err
	}
	if epoch != kr.epoch {
		// After a reset only the request's settled charges stay out of the
		// key's spend; its open holds count again until they settle.
		settled, err := requestSettledCostTx(ctx, q, accountID, requestID)
		if err != nil {
			return keyRow{}, false, err
		}
		base, counted, epoch = settled, 0, kr.epoch
	}
	cost, err := requestPrepaidCostTx(ctx, q, accountID, requestID)
	if err != nil {
		return keyRow{}, false, err
	}
	// base is settled charges, which are never undone, so cost does not
	// fall below it; min keeps that true if it ever did.
	base = min(base, cost)
	next := cost - base
	delta := next - counted
	openHold, err := requestHasOpenHoldTx(ctx, q, accountID, requestID)
	if err != nil {
		return keyRow{}, false, err
	}
	if _, err := q.ExecContext(ctx, `
UPDATE prepaid_request_keys SET epoch_unix_ns = ?, base_credits = ?, counted_credits = ?, open_hold = ?
 WHERE account_id = ? AND request_id = ?`, epoch, base, next, openHold, accountID, requestID); err != nil {
		return keyRow{}, false, fmt.Errorf("key budget: sync request: %w", err)
	}
	if delta != 0 {
		if _, err := q.ExecContext(ctx, `
UPDATE prepaid_key_budgets SET spent_credits = MAX(spent_credits + ?, 0)
 WHERE account_id = ? AND key_id = ?`, delta, accountID, keyID); err != nil {
			return keyRow{}, false, fmt.Errorf("key budget: sync key: %w", err)
		}
		kr.spent = max(kr.spent+delta, 0)
	}
	enqueued, err := enqueueKeySpendAlertsTx(ctx, q, accountID, keyID, kr, false, now)
	if err != nil {
		return keyRow{}, false, err
	}
	return kr, enqueued, nil
}

// KeyBudgets lists the safety controls and spend of every key of the account
// that has a policy or recorded prepaid spend, applying any due UTC rollover.
func (s *Store) KeyBudgets(ctx context.Context, accountID string) ([]KeyBudget, error) {
	return s.KeyBudgetsAt(ctx, accountID, s.now().UTC())
}

// KeyBudgetsAt lists the account's key safety controls at now, rolling over
// any rolling-interval keys whose UTC period has advanced.
func (s *Store) KeyBudgetsAt(ctx context.Context, accountID string, now time.Time) ([]KeyBudget, error) {
	if accountID == "" {
		return nil, ErrPrepaidInvalid
	}
	out, staleKeys, err := s.readKeyBudgets(ctx, accountID, now)
	if err != nil {
		return nil, err
	}
	if len(staleKeys) == 0 {
		return out, nil
	}
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, keyID := range staleKeys {
			kr, ok, err := loadKeyRowTx(ctx, conn, accountID, keyID)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if _, err := rolloverKeyRowTx(ctx, conn, accountID, keyID, kr, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	out, _, err = s.readKeyBudgets(ctx, accountID, now)
	return out, err
}

func (s *Store) readKeyBudgets(ctx context.Context, accountID string, now time.Time) ([]KeyBudget, []string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT key_id, budget_credits, spent_credits,
       allowed_models_json, default_trust_tier, budget_interval, budget_period_start_utc,
       spend_alert_webhook_url, spend_alert_signing_secret, spend_alert_thresholds_json,
       is_reseller_child
  FROM prepaid_key_budgets WHERE account_id = ? ORDER BY key_id`, accountID)
	if err != nil {
		return nil, nil, fmt.Errorf("key budget: list: %w", err)
	}
	defer rows.Close()
	out := []KeyBudget{}
	var stale []string
	for rows.Next() {
		var keyID string
		var r keyRow
		var budget sql.NullInt64
		var allowedJSON, thresholdsJSON string
		var isChild int
		if err := rows.Scan(
			&keyID, &budget, &r.spent,
			&allowedJSON, &r.defaultTrustTier, &r.budgetInterval, &r.budgetPeriodStart,
			&r.spendAlertWebhookURL, &r.spendAlertSigningSecret, &thresholdsJSON,
			&isChild,
		); err != nil {
			return nil, nil, err
		}
		if budget.Valid {
			v := budget.Int64
			r.budget = &v
		}
		if r.budgetInterval == "" {
			r.budgetInterval = BudgetIntervalNone
		}
		if r.defaultTrustTier == "" {
			r.defaultTrustTier = DefaultTrustTierStandard
		}
		r.allowedModels = parseStringSliceJSON(allowedJSON)
		r.spendAlertThresholds = parseIntSliceJSON(thresholdsJSON)
		r.isResellerChild = isChild != 0
		if r.budgetInterval != BudgetIntervalNone && r.budgetPeriodStart != BudgetPeriodStart(r.budgetInterval, now) {
			stale = append(stale, keyID)
		}
		out = append(out, keyBudgetView(keyID, r))
	}
	return out, stale, rows.Err()
}

// GetKeyBudgetAt performs an O(1) primary-key lookup of one key's policy and
// spend, rolling over only that key when its UTC period has advanced.
func (s *Store) GetKeyBudgetAt(ctx context.Context, accountID, keyID string, now time.Time) (KeyBudget, bool, error) {
	if accountID == "" || !ValidKeyID(keyID) {
		return KeyBudget{}, false, ErrPrepaidInvalid
	}
	kr, ok, err := loadKeyRowTx(ctx, s.db, accountID, keyID)
	if err != nil || !ok {
		return KeyBudget{}, ok, err
	}
	if kr.budgetInterval != BudgetIntervalNone && kr.budgetPeriodStart != BudgetPeriodStart(kr.budgetInterval, now) {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			cur, found, err := loadKeyRowTx(ctx, conn, accountID, keyID)
			if err != nil || !found {
				return err
			}
			updated, err := rolloverKeyRowTx(ctx, conn, accountID, keyID, cur, now)
			if err != nil {
				return err
			}
			kr = updated
			return nil
		}); err != nil {
			return KeyBudget{}, false, err
		}
	}
	return keyBudgetView(keyID, kr), true, nil
}

// KeyBudgetsPageAt returns a bounded cursor-paginated slice of key budgets
// (default 50, max 200). Rollover is applied lazily per key on the page only.
func (s *Store) KeyBudgetsPageAt(ctx context.Context, accountID, cursor string, limit int, now time.Time) ([]KeyBudget, string, error) {
	if accountID == "" {
		return nil, "", ErrPrepaidInvalid
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if cursor != "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT key_id, budget_credits, spent_credits,
       allowed_models_json, default_trust_tier, budget_interval, budget_period_start_utc,
       spend_alert_webhook_url, spend_alert_signing_secret, spend_alert_thresholds_json,
       is_reseller_child
  FROM prepaid_key_budgets
 WHERE account_id = ? AND key_id > ?
 ORDER BY key_id ASC
 LIMIT ?`, accountID, cursor, limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT key_id, budget_credits, spent_credits,
       allowed_models_json, default_trust_tier, budget_interval, budget_period_start_utc,
       spend_alert_webhook_url, spend_alert_signing_secret, spend_alert_thresholds_json,
       is_reseller_child
  FROM prepaid_key_budgets
 WHERE account_id = ?
 ORDER BY key_id ASC
 LIMIT ?`, accountID, limit+1)
	}
	if err != nil {
		return nil, "", fmt.Errorf("key budget: page: %w", err)
	}
	defer rows.Close()
	out := []KeyBudget{}
	for rows.Next() {
		var keyID string
		var r keyRow
		var budget sql.NullInt64
		var allowedJSON, thresholdsJSON string
		var isChild int
		if err := rows.Scan(
			&keyID, &budget, &r.spent,
			&allowedJSON, &r.defaultTrustTier, &r.budgetInterval, &r.budgetPeriodStart,
			&r.spendAlertWebhookURL, &r.spendAlertSigningSecret, &thresholdsJSON,
			&isChild,
		); err != nil {
			return nil, "", err
		}
		if budget.Valid {
			v := budget.Int64
			r.budget = &v
		}
		if r.budgetInterval == "" {
			r.budgetInterval = BudgetIntervalNone
		}
		if r.defaultTrustTier == "" {
			r.defaultTrustTier = DefaultTrustTierStandard
		}
		r.allowedModels = parseStringSliceJSON(allowedJSON)
		r.spendAlertThresholds = parseIntSliceJSON(thresholdsJSON)
		r.isResellerChild = isChild != 0
		out = append(out, keyBudgetView(keyID, r))
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = out[len(out)-1].KeyID
	}
	// Collect stale keys strictly from the returned page (never the dropped
	// limit+1 lookahead row).
	var stale []string
	periodCache := map[string]string{}
	for _, b := range out {
		if b.BudgetInterval == BudgetIntervalNone {
			continue
		}
		want, ok := periodCache[b.BudgetInterval]
		if !ok {
			want = BudgetPeriodStart(b.BudgetInterval, now)
			periodCache[b.BudgetInterval] = want
		}
		if b.BudgetPeriodStart != want {
			stale = append(stale, b.KeyID)
		}
	}
	if len(stale) > 0 {
		updated := make(map[string]keyRow, len(stale))
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, keyID := range stale {
				cur, ok, err := loadKeyRowTx(ctx, conn, accountID, keyID)
				if err != nil || !ok {
					if err != nil {
						return err
					}
					continue
				}
				kr, err := rolloverKeyRowTx(ctx, conn, accountID, keyID, cur, now)
				if err != nil {
					return err
				}
				updated[keyID] = kr
			}
			return nil
		}); err != nil {
			return nil, "", err
		}
		for i := range out {
			if kr, ok := updated[out[i].KeyID]; ok {
				out[i] = keyBudgetView(out[i].KeyID, kr)
			}
		}
	}
	return out, nextCursor, nil
}

// GetKeyBudgetsBatchAt fetches up to 200 keys' policies in a single call
// (used by paginated GET /v1/keys to avoid N+1 coordinator RPCs).
func (s *Store) GetKeyBudgetsBatchAt(ctx context.Context, accountID string, keyIDs []string, now time.Time) ([]KeyBudget, error) {
	if accountID == "" || len(keyIDs) > 200 {
		return nil, ErrPrepaidInvalid
	}
	if len(keyIDs) == 0 {
		return []KeyBudget{}, nil
	}
	out := make([]KeyBudget, 0, len(keyIDs))
	var stale []string
	for _, keyID := range keyIDs {
		if !ValidKeyID(keyID) {
			return nil, ErrPrepaidInvalid
		}
		kr, ok, err := loadKeyRowTx(ctx, s.db, accountID, keyID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if kr.budgetInterval != BudgetIntervalNone && kr.budgetPeriodStart != BudgetPeriodStart(kr.budgetInterval, now) {
			stale = append(stale, keyID)
		}
		out = append(out, keyBudgetView(keyID, kr))
	}
	if len(stale) > 0 {
		updated := make(map[string]keyRow, len(stale))
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, keyID := range stale {
				cur, ok, err := loadKeyRowTx(ctx, conn, accountID, keyID)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				kr, err := rolloverKeyRowTx(ctx, conn, accountID, keyID, cur, now)
				if err != nil {
					return err
				}
				updated[keyID] = kr
			}
			return nil
		}); err != nil {
			return nil, err
		}
		for i := range out {
			if kr, ok := updated[out[i].KeyID]; ok {
				out[i] = keyBudgetView(out[i].KeyID, kr)
			}
		}
	}
	return out, nil
}

// TopUpKeyBudget atomically adds delta (> 0) credits to a reseller child key's
// non-null, non-rolling budget inside BEGIN IMMEDIATE, enforcing overflow <=
// MaxKeyBudgetCredits and optional coordinator-side idempotency.
func (s *Store) TopUpKeyBudget(ctx context.Context, accountID, keyID string, delta int64, now time.Time) (KeyBudget, error) {
	b, _, _, err := s.TopUpKeyBudgetIdempotent(ctx, accountID, keyID, "", delta, now)
	return b, err
}

// TopUpKeyBudgetIdempotent applies an atomic exactly-once top-up inside a
// single BEGIN IMMEDIATE transaction. On replay it returns the current
// consistent KeyBudget row along with the original recorded
// budget_after_credits and replayed=true.
func (s *Store) TopUpKeyBudgetIdempotent(ctx context.Context, accountID, keyID, idempotencyKey string, delta int64, now time.Time) (KeyBudget, int64, bool, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if accountID == "" || !ValidKeyID(keyID) || delta <= 0 || delta > MaxKeyBudgetCredits || len(idempotencyKey) > 128 {
		return KeyBudget{}, 0, false, ErrPrepaidInvalid
	}
	var out KeyBudget
	var recordedAfter int64
	var replayed bool
	nowStr := now.UTC().Format("2006-01-02T15:04:05.000000000Z")
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if idempotencyKey != "" {
			var prevDelta, prevAfter int64
			err := conn.QueryRowContext(ctx, `
SELECT delta_credits, budget_after_credits
  FROM reseller_key_topup_idempotency
 WHERE account_id = ? AND key_id = ? AND idempotency_key = ?`,
				accountID, keyID, idempotencyKey).Scan(&prevDelta, &prevAfter)
			if err == nil {
				if prevDelta != delta {
					return ErrKeyBudgetIdempotencyConflict
				}
				kr, found, lerr := loadKeyRowTx(ctx, conn, accountID, keyID)
				if lerr != nil {
					return lerr
				}
				if !found || !kr.isResellerChild {
					return ErrChildKeyForbidden
				}
				out = keyBudgetView(keyID, kr)
				recordedAfter = prevAfter
				replayed = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("key budget: topup idempotency lookup: %w", err)
			}
		}
		kr, found, err := loadKeyRowTx(ctx, conn, accountID, keyID)
		if err != nil {
			return err
		}
		if !found || !kr.isResellerChild {
			return ErrChildKeyForbidden
		}
		if kr.budgetInterval != BudgetIntervalNone {
			return ErrKeyBudgetTopUpInterval
		}
		if kr.budget == nil {
			return ErrKeyBudgetTopUpRequiresCap
		}
		base := *kr.budget
		if delta > MaxKeyBudgetCredits-base {
			return ErrKeyBudgetOverflow
		}
		next := base + delta
		kr.budget = &next
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_key_budgets
   SET budget_credits = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ?`,
			next, nowStr, accountID, keyID); err != nil {
			return fmt.Errorf("key budget: topup: %w", err)
		}
		if idempotencyKey != "" {
			// Opportunistically bound table growth (7-day retention, small batch).
			cutoffStr := now.UTC().Add(-7 * 24 * time.Hour).Format("2006-01-02T15:04:05.000000000Z")
			_, _ = conn.ExecContext(ctx, `DELETE FROM reseller_key_topup_idempotency WHERE rowid IN (SELECT rowid FROM reseller_key_topup_idempotency WHERE created_at_utc < ? LIMIT 100)`, cutoffStr)
			if _, err := conn.ExecContext(ctx, `
INSERT INTO reseller_key_topup_idempotency
    (account_id, key_id, idempotency_key, delta_credits, budget_after_credits, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?)`,
				accountID, keyID, idempotencyKey, delta, next, nowStr); err != nil {
				return fmt.Errorf("key budget: topup idempotency insert: %w", err)
			}
		}
		out = keyBudgetView(keyID, kr)
		recordedAfter = next
		return nil
	})
	return out, recordedAfter, replayed, err
}

func keyBudgetView(keyID string, r keyRow) KeyBudget {
	interval := r.budgetInterval
	if interval == "" {
		interval = BudgetIntervalNone
	}
	allowed := r.allowedModels
	if allowed == nil {
		allowed = []string{}
	}
	thresholds := r.spendAlertThresholds
	if thresholds == nil {
		thresholds = []int{}
	}
	defaultTrustTier := r.defaultTrustTier
	if defaultTrustTier == "" {
		defaultTrustTier = DefaultTrustTierStandard
	}
	return KeyBudget{
		KeyID:                   keyID,
		BudgetCredits:           r.budget,
		SpentCredits:            r.spent,
		BudgetInterval:          interval,
		BudgetPeriodStart:       r.budgetPeriodStart,
		AllowedModels:           slices.Clone(allowed),
		DefaultTrustTier:        defaultTrustTier,
		SpendAlertWebhookURL:    r.spendAlertWebhookURL,
		SpendAlertThresholdsPct: slices.Clone(thresholds),
		SpendAlertSecretSet:     r.spendAlertSigningSecret != "",
		IsResellerChild:         r.isResellerChild,
	}
}

func nullableCredits(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// UpdateKeyBudget applies a partial update to one key's safety controls.
// Returns a newly generated signing secret once when the webhook URL is first
// configured, changed, or explicitly rotated.
func (s *Store) UpdateKeyBudget(ctx context.Context, accountID, keyID string, u KeyBudgetUpdate, newSecret func() (string, error), now time.Time) (KeyBudget, string, error) {
	if accountID == "" || !ValidKeyID(keyID) {
		return KeyBudget{}, "", ErrPrepaidInvalid
	}
	if u.SetBudgetCredits && u.BudgetCredits != nil && *u.BudgetCredits < 0 {
		return KeyBudget{}, "", ErrPrepaidInvalid
	}
	if u.SetBudgetInterval && !ValidBudgetInterval(u.BudgetInterval) {
		return KeyBudget{}, "", ErrKeyBudgetIntervalInvalid
	}
	var normModels []string
	if u.SetAllowedModels {
		var err error
		normModels, err = s.NormalizeKeyAllowedModels(u.AllowedModels)
		if err != nil {
			return KeyBudget{}, "", err
		}
	}
	var normTrustTier string
	if u.SetDefaultTrustTier {
		var err error
		normTrustTier, err = NormalizeDefaultTrustTier(u.DefaultTrustTier)
		if err != nil {
			return KeyBudget{}, "", err
		}
	}
	var normThresholds []int
	if u.SetSpendAlertThresholds {
		var err error
		normThresholds, err = NormalizeSpendAlertThresholds(u.SpendAlertThresholdsPct)
		if err != nil {
			return KeyBudget{}, "", err
		}
	}
	var out KeyBudget
	var returnedSecret string
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		kr, err := ensureKeyRowTx(ctx, conn, accountID, keyID, now)
		if err != nil {
			return err
		}
		kr, err = rolloverKeyRowTx(ctx, conn, accountID, keyID, kr, now)
		if err != nil {
			return err
		}
		if u.SetBudgetCredits {
			kr.budget = u.BudgetCredits
		}
		if u.SetIsResellerChild && u.IsResellerChild {
			kr.isResellerChild = true
		}
		if u.SetBudgetInterval {
			if kr.isResellerChild && u.BudgetInterval != BudgetIntervalNone {
				return ErrKeyBudgetTopUpInterval
			}
			changed := u.BudgetInterval != kr.budgetInterval
			kr.budgetInterval = u.BudgetInterval
			if changed {
				kr.budgetPeriodStart = BudgetPeriodStart(kr.budgetInterval, now)
				// A new window starts from what is still open, not from
				// spend counted under the old window.
				kr.epoch = max(now.UTC().UnixNano(), kr.epoch+1)
				if kr.spent, err = rebaseKeyRequestsTx(ctx, conn, accountID, keyID, kr.epoch); err != nil {
					return err
				}
			}
		} else if kr.isResellerChild && kr.budgetInterval != BudgetIntervalNone {
			return ErrKeyBudgetTopUpInterval
		}
		if u.SetAllowedModels {
			kr.allowedModels = normModels
		}
		if u.SetDefaultTrustTier {
			kr.defaultTrustTier = normTrustTier
		}
		if u.SetSpendAlertWebhookURL {
			if u.SpendAlertWebhookURL == "" {
				kr.spendAlertWebhookURL = ""
				kr.spendAlertSigningSecret = ""
			} else {
				if u.SpendAlertWebhookURL != kr.spendAlertWebhookURL || kr.spendAlertSigningSecret == "" {
					if newSecret == nil {
						return ErrKeySpendAlertInvalid
					}
					sec, err := newSecret()
					if err != nil {
						return fmt.Errorf("key budget: new webhook secret: %w", err)
					}
					kr.spendAlertSigningSecret = sec
					returnedSecret = sec
				}
				kr.spendAlertWebhookURL = u.SpendAlertWebhookURL
				if !u.SetSpendAlertThresholds && len(kr.spendAlertThresholds) == 0 {
					kr.spendAlertThresholds = []int{80, 100}
				}
			}
		}
		if u.SetSpendAlertThresholds {
			kr.spendAlertThresholds = normThresholds
		}
		if u.RotateSpendAlertSecret {
			if kr.spendAlertWebhookURL == "" {
				return ErrKeySpendAlertInvalid
			}
			if returnedSecret == "" {
				if newSecret == nil {
					return ErrKeySpendAlertInvalid
				}
				sec, err := newSecret()
				if err != nil {
					return fmt.Errorf("key budget: rotate webhook secret: %w", err)
				}
				kr.spendAlertSigningSecret = sec
				returnedSecret = sec
			}
		}
		if u.ResetSpent {
			kr.epoch = max(now.UTC().UnixNano(), kr.epoch+1)
			if kr.spent, err = rebaseKeyRequestsTx(ctx, conn, accountID, keyID, kr.epoch); err != nil {
				return err
			}
		}
		isChildInt := 0
		if kr.isResellerChild {
			isChildInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_key_budgets
   SET budget_credits = ?, spent_credits = ?, epoch_unix_ns = ?,
       allowed_models_json = ?, default_trust_tier = ?, budget_interval = ?, budget_period_start_utc = ?,
       spend_alert_webhook_url = ?, spend_alert_signing_secret = ?, spend_alert_thresholds_json = ?,
       is_reseller_child = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ?`,
			nullableCredits(kr.budget), kr.spent, kr.epoch,
			marshalStringSliceJSON(kr.allowedModels), kr.defaultTrustTier, kr.budgetInterval, kr.budgetPeriodStart,
			kr.spendAlertWebhookURL, kr.spendAlertSigningSecret, marshalIntSliceJSON(kr.spendAlertThresholds),
			isChildInt, now.UTC().Format(time.RFC3339Nano), accountID, keyID); err != nil {
			return fmt.Errorf("key budget: update: %w", err)
		}
		out = keyBudgetView(keyID, kr)
		return nil
	})
	if err != nil {
		return KeyBudget{}, "", err
	}
	return out, returnedSecret, nil
}

// SetKeyBudget sets (budget non-nil) or removes (nil) a key's budget. With
// resetSpent the key's spend counts again from now. Removing a budget keeps
// the key's spend and epoch.
func (s *Store) SetKeyBudget(ctx context.Context, accountID, keyID string, budget *int64, resetSpent bool, now time.Time) (KeyBudget, error) {
	out, _, err := s.UpdateKeyBudget(ctx, accountID, keyID, KeyBudgetUpdate{
		SetBudgetCredits: true,
		BudgetCredits:    budget,
		ResetSpent:       resetSpent,
	}, nil, now)
	return out, err
}

// ResetKeySpend counts a key's spend again from now and keeps its budget.
func (s *Store) ResetKeySpend(ctx context.Context, accountID, keyID string, now time.Time) (KeyBudget, error) {
	out, _, err := s.UpdateKeyBudget(ctx, accountID, keyID, KeyBudgetUpdate{
		ResetSpent: true,
	}, nil, now)
	return out, err
}

// PendingKeySpendAlerts returns due pending per-key spend alerts joined with
// each key's current webhook URL and signing secret.
func (s *Store) PendingKeySpendAlerts(ctx context.Context, limit int, now time.Time) ([]KeySpendAlert, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT account_id, key_id, budget_period_start_utc, threshold_pct, event_id,
       spent_credits, budget_credits, budget_interval,
       spend_alert_webhook_url, spend_alert_signing_secret, attempts, created_at_utc
  FROM (
SELECT a.account_id, a.key_id, a.budget_period_start_utc, a.threshold_pct, a.event_id,
       a.spent_credits, a.budget_credits, a.budget_interval,
       b.spend_alert_webhook_url, b.spend_alert_signing_secret, a.attempts, a.created_at_utc,
       a.next_attempt_unix_ns,
       ROW_NUMBER() OVER (PARTITION BY a.account_id ORDER BY a.next_attempt_unix_ns ASC, a.created_at_utc ASC) AS account_rank
  FROM prepaid_key_spend_alerts a
  JOIN prepaid_key_budgets b ON b.account_id = a.account_id AND b.key_id = a.key_id
 WHERE a.status = 'pending' AND a.next_attempt_unix_ns <= ?
  )
 WHERE account_rank <= ?
 ORDER BY next_attempt_unix_ns ASC, created_at_utc ASC
 LIMIT ?`, now.UTC().UnixNano(), keySpendAlertsPerAccountPerSweep, limit)
	if err != nil {
		return nil, fmt.Errorf("key spend alerts: pending: %w", err)
	}
	defer rows.Close()
	out := make([]KeySpendAlert, 0)
	for rows.Next() {
		var a KeySpendAlert
		var createdStr string
		if err := rows.Scan(
			&a.AccountID, &a.KeyID, &a.BudgetPeriodStart, &a.ThresholdPct, &a.EventID,
			&a.SpentCredits, &a.BudgetCredits, &a.BudgetInterval,
			&a.WebhookURL, &a.SigningSecret, &a.Attempts, &createdStr,
		); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, createdStr); err == nil {
			a.CreatedAt = t.UTC()
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ClaimKeySpendAlert atomically claims one delivery attempt so concurrent
// workers cannot deliver the same attempt twice.
func (s *Store) ClaimKeySpendAlert(ctx context.Context, a KeySpendAlert, claimLease time.Duration, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE prepaid_key_spend_alerts
   SET attempts = attempts + 1, next_attempt_unix_ns = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ? AND budget_period_start_utc = ? AND threshold_pct = ?
   AND status = 'pending' AND attempts = ?`,
		now.UTC().Add(claimLease).UnixNano(), now.UTC().Format(time.RFC3339Nano),
		a.AccountID, a.KeyID, a.BudgetPeriodStart, a.ThresholdPct, a.Attempts)
	if err != nil {
		return false, fmt.Errorf("key spend alerts: claim: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// RecordKeySpendAlertOutcome stores the result of a claimed delivery attempt.
func (s *Store) RecordKeySpendAlertOutcome(ctx context.Context, a KeySpendAlert, delivered, exhausted bool, result string, nextRetryAt, now time.Time) error {
	status := "pending"
	nextUnix := nextRetryAt.UTC().UnixNano()
	switch {
	case delivered:
		status = "delivered"
		nextUnix = 0
	case exhausted:
		status = "failed"
		nextUnix = 0
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE prepaid_key_spend_alerts
   SET status = ?, last_result = ?, next_attempt_unix_ns = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ? AND budget_period_start_utc = ? AND threshold_pct = ?
   AND status = 'pending' AND attempts = ?`,
		status, result, nextUnix, now.UTC().Format(time.RFC3339Nano),
		a.AccountID, a.KeyID, a.BudgetPeriodStart, a.ThresholdPct, a.Attempts); err != nil {
		return fmt.Errorf("key spend alerts: record outcome: %w", err)
	}
	return nil
}

// PruneKeySpendAlerts deletes delivered and failed alerts last updated
// before cutoff. Pending alerts are never pruned.
func (s *Store) PruneKeySpendAlerts(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM prepaid_key_spend_alerts
 WHERE status IN ('delivered', 'failed') AND updated_at_utc < ?`, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("key spend alerts: prune: %w", err)
	}
	return res.RowsAffected()
}
