package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
)

const adConversionsSchemaSQL = `
CREATE TABLE IF NOT EXISTS ad_checkout_attributions (
    checkout_session_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    stripe_subscription_id TEXT NOT NULL DEFAULT '',
    utm_source TEXT NOT NULL DEFAULT '',
    utm_medium TEXT NOT NULL DEFAULT '',
    utm_campaign TEXT NOT NULL DEFAULT '',
    utm_content TEXT NOT NULL DEFAULT '',
    utm_term TEXT NOT NULL DEFAULT '',
    gclid TEXT NOT NULL DEFAULT '',
    wbraid TEXT NOT NULL DEFAULT '',
    gbraid TEXT NOT NULL DEFAULT '',
    fbclid TEXT NOT NULL DEFAULT '',
    rdt_cid TEXT NOT NULL DEFAULT '',
    twclid TEXT NOT NULL DEFAULT '',
    fbp TEXT NOT NULL DEFAULT '',
    fbc TEXT NOT NULL DEFAULT '',
    landing_path TEXT NOT NULL DEFAULT '',
    clicked_at_ms INTEGER NOT NULL DEFAULT 0,
    marketing_consent INTEGER NOT NULL DEFAULT 0 CHECK(marketing_consent IN (0, 1)),
    email_sha256 TEXT NOT NULL DEFAULT '',
    user_agent TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ad_checkout_attr_sub ON ad_checkout_attributions(stripe_subscription_id) WHERE stripe_subscription_id <> '';
CREATE INDEX IF NOT EXISTS idx_ad_checkout_attr_acct ON ad_checkout_attributions(account_id, updated_at_utc DESC);

CREATE TABLE IF NOT EXISTS ad_conversion_outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_key TEXT NOT NULL UNIQUE,
    provider TEXT NOT NULL,
    event_name TEXT NOT NULL,
    event_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    stripe_subscription_id TEXT NOT NULL DEFAULT '',
    stripe_invoice_id TEXT NOT NULL DEFAULT '',
    checkout_session_id TEXT NOT NULL DEFAULT '',
    amount_cents INTEGER NOT NULL CHECK(amount_cents > 0),
    currency TEXT NOT NULL DEFAULT 'USD',
    event_time_sec INTEGER NOT NULL,
    payload_json TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'sent', 'failed', 'dead')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    next_attempt_at_utc TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    sent_at_utc TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ad_conv_outbox_due ON ad_conversion_outbox(status, next_attempt_at_utc, id);
`

const (
	// AdConversionTimeFormat uses fixed-width UTC milliseconds so SQLite text
	// ordering matches chronological order exactly.
	AdConversionTimeFormat = "2006-01-02T15:04:05.000Z"

	// AdAttributionWindow is the maximum age for falling back from a
	// subscription-bound attribution row to the account's latest checkout row.
	AdAttributionWindow = 90 * 24 * time.Hour

	adAttrMaxParamLen = 256
	adAttrMaxPathLen  = 200
	adAttrMaxUALen    = 256
	adAttrMaxErrLen   = 512

	AdConversionStatusPending = "pending"
	AdConversionStatusSent    = "sent"
	AdConversionStatusFailed  = "failed"
	AdConversionStatusDead    = "dead"
)

// AdCheckoutAttribution stores sanitized paid-traffic attribution, consent
// state, and hashed contact signals captured when a Stripe Checkout session is
// created. Raw email addresses are never stored.
type AdCheckoutAttribution struct {
	CheckoutSessionID    string
	AccountID            string
	StripeSubscriptionID string
	UTMSource            string
	UTMMedium            string
	UTMCampaign          string
	UTMContent           string
	UTMTerm              string
	GCLID                string
	WBRAID               string
	GBRAID               string
	FBCLID               string
	RdtCID               string
	TwCLID               string
	FBP                  string
	FBC                  string
	LandingPath          string
	ClickedAtMs          int64
	MarketingConsent     bool
	EmailSHA256          string
	UserAgent            string
	CreatedAtUTC         string
	UpdatedAtUTC         string
}

// AdConversionEvent is one idempotent server-side conversion delivery row
// stored in ad_conversion_outbox.
type AdConversionEvent struct {
	ID                   int64
	EventKey             string
	Provider             string
	EventName            string
	EventID              string
	AccountID            string
	StripeSubscriptionID string
	StripeInvoiceID      string
	CheckoutSessionID    string
	AmountCents          int64
	Currency             string
	EventTimeSec         int64
	PayloadJSON          string
	Status               string
	Attempts             int
	NextAttemptAtUTC     string
	LastError            string
	CreatedAtUTC         string
	SentAtUTC            string
}

func formatAdConversionTime(t time.Time) string {
	return t.UTC().Format(AdConversionTimeFormat)
}

func sanitizeAdString(raw string, maxLen int) string {
	if raw == "" || maxLen <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(raw), maxLen))
	for _, r := range raw {
		if unicode.IsControl(r) || r == '<' || r == '>' || r == '"' || r == '\'' || r == ';' {
			continue
		}
		if b.Len() >= maxLen {
			break
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > maxLen {
		out = out[:maxLen]
	}
	return out
}

// NormalizeAndHashEmail trims, lowercases, and SHA-256 hex-hashes an email
// address for server-side ad-platform matching. Returns "" for blank inputs.
func NormalizeAndHashEmail(raw string) string {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(e))
	return hex.EncodeToString(sum[:])
}

// SanitizeAdAttribution strips control characters and HTML/quote delimiters and
// enforces column length limits without rejecting checkout requests.
func SanitizeAdAttribution(in AdCheckoutAttribution) AdCheckoutAttribution {
	out := in
	out.CheckoutSessionID = sanitizeAdString(in.CheckoutSessionID, adAttrMaxParamLen)
	out.AccountID = sanitizeAdString(in.AccountID, adAttrMaxParamLen)
	out.StripeSubscriptionID = sanitizeAdString(in.StripeSubscriptionID, adAttrMaxParamLen)
	out.UTMSource = sanitizeAdString(in.UTMSource, adAttrMaxParamLen)
	out.UTMMedium = sanitizeAdString(in.UTMMedium, adAttrMaxParamLen)
	out.UTMCampaign = sanitizeAdString(in.UTMCampaign, adAttrMaxParamLen)
	out.UTMContent = sanitizeAdString(in.UTMContent, adAttrMaxParamLen)
	out.UTMTerm = sanitizeAdString(in.UTMTerm, adAttrMaxParamLen)
	out.GCLID = sanitizeAdString(in.GCLID, adAttrMaxParamLen)
	out.WBRAID = sanitizeAdString(in.WBRAID, adAttrMaxParamLen)
	out.GBRAID = sanitizeAdString(in.GBRAID, adAttrMaxParamLen)
	out.FBCLID = sanitizeAdString(in.FBCLID, adAttrMaxParamLen)
	out.RdtCID = sanitizeAdString(in.RdtCID, adAttrMaxParamLen)
	out.TwCLID = sanitizeAdString(in.TwCLID, adAttrMaxParamLen)
	out.FBP = sanitizeAdString(in.FBP, adAttrMaxParamLen)
	out.FBC = sanitizeAdString(in.FBC, adAttrMaxParamLen)
	out.LandingPath = sanitizeAdString(in.LandingPath, adAttrMaxPathLen)
	out.UserAgent = sanitizeAdString(in.UserAgent, adAttrMaxUALen)
	out.EmailSHA256 = strings.ToLower(strings.TrimSpace(in.EmailSHA256))
	if len(out.EmailSHA256) != 64 || !isLowerHex(out.EmailSHA256) {
		out.EmailSHA256 = ""
	}
	if out.ClickedAtMs < 0 {
		out.ClickedAtMs = 0
	}
	return out
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func (s *Store) ensureAdConversionTables(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, adConversionsSchemaSQL)
	return err
}

// SaveAdCheckoutAttribution inserts or updates sanitized attribution metadata
// keyed by Stripe Checkout session ID.
func (s *Store) SaveAdCheckoutAttribution(ctx context.Context, rec AdCheckoutAttribution, now time.Time) error {
	rec = SanitizeAdAttribution(rec)
	if rec.CheckoutSessionID == "" || rec.AccountID == "" {
		return nil
	}
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	consent := 0
	if rec.MarketingConsent {
		consent = 1
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO ad_checkout_attributions (
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_session_id) DO UPDATE SET
    stripe_subscription_id = CASE WHEN excluded.stripe_subscription_id <> '' THEN excluded.stripe_subscription_id ELSE ad_checkout_attributions.stripe_subscription_id END,
    utm_source = CASE WHEN excluded.utm_source <> '' THEN excluded.utm_source ELSE ad_checkout_attributions.utm_source END,
    utm_medium = CASE WHEN excluded.utm_medium <> '' THEN excluded.utm_medium ELSE ad_checkout_attributions.utm_medium END,
    utm_campaign = CASE WHEN excluded.utm_campaign <> '' THEN excluded.utm_campaign ELSE ad_checkout_attributions.utm_campaign END,
    utm_content = CASE WHEN excluded.utm_content <> '' THEN excluded.utm_content ELSE ad_checkout_attributions.utm_content END,
    utm_term = CASE WHEN excluded.utm_term <> '' THEN excluded.utm_term ELSE ad_checkout_attributions.utm_term END,
    gclid = CASE WHEN excluded.gclid <> '' THEN excluded.gclid ELSE ad_checkout_attributions.gclid END,
    wbraid = CASE WHEN excluded.wbraid <> '' THEN excluded.wbraid ELSE ad_checkout_attributions.wbraid END,
    gbraid = CASE WHEN excluded.gbraid <> '' THEN excluded.gbraid ELSE ad_checkout_attributions.gbraid END,
    fbclid = CASE WHEN excluded.fbclid <> '' THEN excluded.fbclid ELSE ad_checkout_attributions.fbclid END,
    rdt_cid = CASE WHEN excluded.rdt_cid <> '' THEN excluded.rdt_cid ELSE ad_checkout_attributions.rdt_cid END,
    twclid = CASE WHEN excluded.twclid <> '' THEN excluded.twclid ELSE ad_checkout_attributions.twclid END,
    fbp = CASE WHEN excluded.fbp <> '' THEN excluded.fbp ELSE ad_checkout_attributions.fbp END,
    fbc = CASE WHEN excluded.fbc <> '' THEN excluded.fbc ELSE ad_checkout_attributions.fbc END,
    landing_path = CASE WHEN excluded.landing_path <> '' THEN excluded.landing_path ELSE ad_checkout_attributions.landing_path END,
    clicked_at_ms = CASE WHEN excluded.clicked_at_ms > 0 THEN excluded.clicked_at_ms ELSE ad_checkout_attributions.clicked_at_ms END,
    marketing_consent = excluded.marketing_consent,
    email_sha256 = CASE WHEN excluded.email_sha256 <> '' THEN excluded.email_sha256 ELSE ad_checkout_attributions.email_sha256 END,
    user_agent = CASE WHEN excluded.user_agent <> '' THEN excluded.user_agent ELSE ad_checkout_attributions.user_agent END,
    updated_at_utc = excluded.updated_at_utc
`,
		rec.CheckoutSessionID, rec.AccountID, rec.StripeSubscriptionID,
		rec.UTMSource, rec.UTMMedium, rec.UTMCampaign, rec.UTMContent, rec.UTMTerm,
		rec.GCLID, rec.WBRAID, rec.GBRAID, rec.FBCLID, rec.RdtCID, rec.TwCLID, rec.FBP, rec.FBC,
		rec.LandingPath, rec.ClickedAtMs, consent, rec.EmailSHA256, rec.UserAgent,
		ts, ts,
	)
	return err
}

// BindAdAttributionSubscription links a Stripe subscription ID to its checkout
// attribution row (matching checkoutSessionID when provided, else the account's
// most recent unbound attribution row).
func (s *Store) BindAdAttributionSubscription(ctx context.Context, accountID, checkoutSessionID, stripeSubscriptionID string, now time.Time) error {
	accountID = sanitizeAdString(accountID, adAttrMaxParamLen)
	checkoutSessionID = sanitizeAdString(checkoutSessionID, adAttrMaxParamLen)
	stripeSubscriptionID = sanitizeAdString(stripeSubscriptionID, adAttrMaxParamLen)
	if accountID == "" || stripeSubscriptionID == "" {
		return nil
	}
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	if checkoutSessionID != "" {
		_, err := s.db.ExecContext(ctx, `
UPDATE ad_checkout_attributions
   SET stripe_subscription_id = ?, updated_at_utc = ?
 WHERE checkout_session_id = ? AND account_id = ?`,
			stripeSubscriptionID, ts, checkoutSessionID, accountID,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_checkout_attributions
   SET stripe_subscription_id = ?, updated_at_utc = ?
 WHERE checkout_session_id = (
     SELECT checkout_session_id
       FROM ad_checkout_attributions
      WHERE account_id = ? AND stripe_subscription_id = ''
      ORDER BY updated_at_utc DESC, rowid DESC
      LIMIT 1
 )`,
		stripeSubscriptionID, ts, accountID,
	)
	return err
}

const adAttrSelectCols = `
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent,
    created_at_utc, updated_at_utc`

func scanAdCheckoutAttribution(row interface{ Scan(...any) error }) (AdCheckoutAttribution, error) {
	var out AdCheckoutAttribution
	var consent int
	err := row.Scan(
		&out.CheckoutSessionID, &out.AccountID, &out.StripeSubscriptionID,
		&out.UTMSource, &out.UTMMedium, &out.UTMCampaign, &out.UTMContent, &out.UTMTerm,
		&out.GCLID, &out.WBRAID, &out.GBRAID, &out.FBCLID, &out.RdtCID, &out.TwCLID, &out.FBP, &out.FBC,
		&out.LandingPath, &out.ClickedAtMs, &consent, &out.EmailSHA256, &out.UserAgent,
		&out.CreatedAtUTC, &out.UpdatedAtUTC,
	)
	if err != nil {
		return AdCheckoutAttribution{}, err
	}
	out.MarketingConsent = consent != 0
	return out, nil
}

// LookupAdAttributionForConversion returns the subscription-bound attribution
// row if present, or falls back to the account's latest row within 90 days.
func (s *Store) LookupAdAttributionForConversion(ctx context.Context, stripeSubscriptionID, accountID string, now time.Time) (AdCheckoutAttribution, bool, error) {
	stripeSubscriptionID = sanitizeAdString(stripeSubscriptionID, adAttrMaxParamLen)
	accountID = sanitizeAdString(accountID, adAttrMaxParamLen)
	if now.IsZero() {
		now = s.now()
	}
	db := s.reader()
	if stripeSubscriptionID != "" {
		rec, err := scanAdCheckoutAttribution(db.QueryRowContext(ctx,
			`SELECT `+adAttrSelectCols+` FROM ad_checkout_attributions WHERE stripe_subscription_id = ? ORDER BY updated_at_utc DESC, rowid DESC LIMIT 1`,
			stripeSubscriptionID,
		))
		if err == nil {
			return rec, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return AdCheckoutAttribution{}, false, err
		}
	}
	if accountID == "" {
		return AdCheckoutAttribution{}, false, nil
	}
	cutoff := formatAdConversionTime(now.Add(-AdAttributionWindow))
	rec, err := scanAdCheckoutAttribution(db.QueryRowContext(ctx,
		`SELECT `+adAttrSelectCols+` FROM ad_checkout_attributions WHERE account_id = ? AND updated_at_utc >= ? ORDER BY updated_at_utc DESC, rowid DESC LIMIT 1`,
		accountID, cutoff,
	))
	if err == nil {
		return rec, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return AdCheckoutAttribution{}, false, nil
	}
	return AdCheckoutAttribution{}, false, err
}

// EnqueueAdConversionEvents inserts conversion delivery rows idempotently by
// event_key (existing rows are ignored).
func (s *Store) EnqueueAdConversionEvents(ctx context.Context, events []AdConversionEvent, now time.Time) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	inserted := 0
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, ev := range events {
			if strings.TrimSpace(ev.EventKey) == "" || strings.TrimSpace(ev.Provider) == "" || ev.AmountCents <= 0 {
				continue
			}
			currency := strings.ToUpper(strings.TrimSpace(ev.Currency))
			if currency == "" {
				currency = "USD"
			}
			res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO ad_conversion_outbox (
    event_key, provider, event_name, event_id, account_id,
    stripe_subscription_id, stripe_invoice_id, checkout_session_id,
    amount_cents, currency, event_time_sec, payload_json,
    status, attempts, next_attempt_at_utc, last_error, created_at_utc, sent_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, '', ?, '')`,
				ev.EventKey, ev.Provider, ev.EventName, ev.EventID, ev.AccountID,
				ev.StripeSubscriptionID, ev.StripeInvoiceID, ev.CheckoutSessionID,
				ev.AmountCents, currency, ev.EventTimeSec, ev.PayloadJSON,
				AdConversionStatusPending, ts, ts,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			inserted += int(n)
		}
		return nil
	})
	return inserted, err
}

// ClaimDueAdConversionOutbox atomically leases up to limit due pending/failed
// conversion rows and increments their attempt counters.
func (s *Store) ClaimDueAdConversionOutbox(ctx context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]AdConversionEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	if leaseDuration <= 0 {
		leaseDuration = 2 * time.Minute
	}
	if now.IsZero() {
		now = s.now()
	}
	nowStr := formatAdConversionTime(now)
	leaseUntilStr := formatAdConversionTime(now.Add(leaseDuration))

	var out []AdConversionEvent
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
SELECT id, event_key, provider, event_name, event_id, account_id,
       stripe_subscription_id, stripe_invoice_id, checkout_session_id,
       amount_cents, currency, event_time_sec, payload_json,
       status, attempts, next_attempt_at_utc, last_error, created_at_utc, sent_at_utc
  FROM ad_conversion_outbox
 WHERE status IN ('pending', 'failed') AND next_attempt_at_utc <= ?
 ORDER BY next_attempt_at_utc ASC, id ASC
 LIMIT ?`,
			nowStr, limit,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ev AdConversionEvent
			if err := rows.Scan(
				&ev.ID, &ev.EventKey, &ev.Provider, &ev.EventName, &ev.EventID, &ev.AccountID,
				&ev.StripeSubscriptionID, &ev.StripeInvoiceID, &ev.CheckoutSessionID,
				&ev.AmountCents, &ev.Currency, &ev.EventTimeSec, &ev.PayloadJSON,
				&ev.Status, &ev.Attempts, &ev.NextAttemptAtUTC, &ev.LastError, &ev.CreatedAtUTC, &ev.SentAtUTC,
			); err != nil {
				_ = rows.Close()
				return err
			}
			out = append(out, ev)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		for i := range out {
			if _, err := conn.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET attempts = attempts + 1, next_attempt_at_utc = ?
 WHERE id = ?`,
				leaseUntilStr, out[i].ID,
			); err != nil {
				return err
			}
			out[i].Attempts++
			out[i].NextAttemptAtUTC = leaseUntilStr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkAdConversionSent records successful delivery of an outbox row.
func (s *Store) MarkAdConversionSent(ctx context.Context, id int64, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = ?, sent_at_utc = ?, last_error = ''
 WHERE id = ?`,
		AdConversionStatusSent, ts, id,
	)
	return err
}

// MarkAdConversionRetryOrDead updates a failed delivery attempt, transitioning
// the row to dead when permanent is true or attempts reaches maxAttempts.
func (s *Store) MarkAdConversionRetryOrDead(ctx context.Context, id int64, errMsg string, permanent bool, nextAttemptAt time.Time, maxAttempts int, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	}
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	if nextAttemptAt.IsZero() {
		nextAttemptAt = now.Add(time.Minute)
	}
	errMsg = sanitizeAdString(errMsg, adAttrMaxErrLen)
	nextStr := formatAdConversionTime(nextAttemptAt)
	if permanent {
		_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = ?, last_error = ?, next_attempt_at_utc = ?
 WHERE id = ? AND status <> 'sent'`,
			AdConversionStatusDead, errMsg, nextStr, id,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = CASE WHEN attempts >= ? THEN ? ELSE ? END,
       last_error = ?,
       next_attempt_at_utc = ?
 WHERE id = ? AND status <> 'sent'`,
		maxAttempts, AdConversionStatusDead, AdConversionStatusFailed, errMsg, nextStr, id,
	)
	return err
}
