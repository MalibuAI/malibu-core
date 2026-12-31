package billing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/augstar/macprovider-coordinator/internal/webhook"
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
    client_ip TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ad_checkout_attr_sub_uniq ON ad_checkout_attributions(stripe_subscription_id) WHERE stripe_subscription_id <> '';
CREATE INDEX IF NOT EXISTS idx_ad_checkout_attr_acct ON ad_checkout_attributions(account_id, created_at_utc DESC);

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
    lease_token TEXT NOT NULL DEFAULT '',
    next_attempt_at_utc TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    sent_at_utc TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ad_conv_outbox_due ON ad_conversion_outbox(status, next_attempt_at_utc, id);
CREATE INDEX IF NOT EXISTS idx_ad_conv_outbox_sub ON ad_conversion_outbox(stripe_subscription_id) WHERE stripe_subscription_id <> '';
CREATE INDEX IF NOT EXISTS idx_ad_conv_outbox_inv ON ad_conversion_outbox(stripe_invoice_id) WHERE stripe_invoice_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_ad_conv_outbox_prov_inv_uniq ON ad_conversion_outbox(provider, stripe_invoice_id) WHERE stripe_invoice_id <> '';
`

const (
	// AdConversionTimeFormat uses fixed-width UTC milliseconds so SQLite text
	// ordering matches chronological order exactly.
	AdConversionTimeFormat = "2006-01-02T15:04:05.000Z"

	// AdAttributionWindow is the maximum age for matching an unbound checkout
	// attribution row before checkout.session.completed binds the subscription.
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
	// ConsentExplicit distinguishes an explicit marketing_consent boolean from
	// an omitted attribution object (e.g. an Idempotency-Key retry).
	ConsentExplicit bool
	EmailSHA256     string
	UserAgent       string
	ClientIP        string
	CreatedAtUTC    string
	UpdatedAtUTC    string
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
	LeaseToken           string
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
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxLen*4 {
		trimmed = trimmed[:maxLen*4]
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	for _, r := range trimmed {
		if r == utf8.RuneError || unicode.IsControl(r) || r == '<' || r == '>' || r == '"' || r == '\'' || r == ';' {
			continue
		}
		rw := utf8.RuneLen(r)
		if rw <= 0 || b.Len()+rw > maxLen {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// sanitizeUserAgent preserves ';' delimiters while stripping control chars and
// quotes and enforcing a UTF-8 rune-safe byte limit.
func sanitizeUserAgent(raw string, maxLen int) string {
	if raw == "" || maxLen <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxLen*4 {
		trimmed = trimmed[:maxLen*4]
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	for _, r := range trimmed {
		if r == utf8.RuneError || unicode.IsControl(r) || r == '<' || r == '>' || r == '"' || r == '\'' {
			continue
		}
		rw := utf8.RuneLen(r)
		if rw <= 0 || b.Len()+rw > maxLen {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// sanitizeClientIP accepts only canonical, globally routable IPv4/IPv6
// literals (unmapping IPv4-mapped IPv6 and rejecting IPv6 zone suffixes).
func sanitizeClientIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" {
		return ""
	}
	addr = addr.Unmap()
	if !webhook.PublicAddr(addr) {
		return ""
	}
	return addr.String()
}

func sanitizeClickID(raw string, maxLen int) string {
	if raw == "" || maxLen <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	for i := 0; i < len(trimmed) && b.Len() < maxLen; i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func sanitizeLandingPath(raw string, maxLen int) string {
	p := strings.TrimSpace(raw)
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	if idx := strings.IndexAny(p, "?#"); idx >= 0 {
		p = p[:idx]
	}
	return sanitizeAdString(p, maxLen)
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

// SanitizeAdAttribution strips control characters and HTML/quote delimiters,
// strips query/fragment strings from landing_path, preserves ';' in User-Agent,
// and enforces UTF-8 rune-safe length limits without rejecting checkout.
func SanitizeAdAttribution(in AdCheckoutAttribution) AdCheckoutAttribution {
	out := in
	out.CheckoutSessionID = sanitizeClickID(in.CheckoutSessionID, adAttrMaxParamLen)
	out.AccountID = sanitizeAdString(in.AccountID, adAttrMaxParamLen)
	out.StripeSubscriptionID = sanitizeClickID(in.StripeSubscriptionID, adAttrMaxParamLen)
	out.UTMSource = sanitizeAdString(in.UTMSource, adAttrMaxParamLen)
	out.UTMMedium = sanitizeAdString(in.UTMMedium, adAttrMaxParamLen)
	out.UTMCampaign = sanitizeAdString(in.UTMCampaign, adAttrMaxParamLen)
	out.UTMContent = sanitizeAdString(in.UTMContent, adAttrMaxParamLen)
	out.UTMTerm = sanitizeAdString(in.UTMTerm, adAttrMaxParamLen)
	out.GCLID = sanitizeClickID(in.GCLID, adAttrMaxParamLen)
	out.WBRAID = sanitizeClickID(in.WBRAID, adAttrMaxParamLen)
	out.GBRAID = sanitizeClickID(in.GBRAID, adAttrMaxParamLen)
	out.FBCLID = sanitizeClickID(in.FBCLID, adAttrMaxParamLen)
	out.RdtCID = sanitizeClickID(in.RdtCID, adAttrMaxParamLen)
	out.TwCLID = sanitizeClickID(in.TwCLID, adAttrMaxParamLen)
	out.FBP = sanitizeClickID(in.FBP, adAttrMaxParamLen)
	out.FBC = sanitizeClickID(in.FBC, adAttrMaxParamLen)
	out.LandingPath = sanitizeLandingPath(in.LandingPath, adAttrMaxPathLen)
	out.UserAgent = sanitizeUserAgent(in.UserAgent, adAttrMaxUALen)
	out.ClientIP = sanitizeClientIP(in.ClientIP)
	out.EmailSHA256 = strings.ToLower(strings.TrimSpace(in.EmailSHA256))
	if !isLowerHex64Digest(out.EmailSHA256) {
		out.EmailSHA256 = ""
	}
	if out.ClickedAtMs < 0 {
		out.ClickedAtMs = 0
	}
	// Privacy minimization: never retain tracking IDs or pseudonymous PII
	// without explicit marketing consent.
	if !out.MarketingConsent {
		out.UTMSource = ""
		out.UTMMedium = ""
		out.UTMCampaign = ""
		out.UTMContent = ""
		out.UTMTerm = ""
		out.GCLID = ""
		out.WBRAID = ""
		out.GBRAID = ""
		out.FBCLID = ""
		out.RdtCID = ""
		out.TwCLID = ""
		out.FBP = ""
		out.FBC = ""
		out.LandingPath = ""
		out.ClickedAtMs = 0
		out.EmailSHA256 = ""
		out.UserAgent = ""
		out.ClientIP = ""
	}
	return out
}

func newLeaseToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("ad conversion lease token rng: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func (s *Store) ensureAdConversionTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, adConversionsSchemaSQL); err != nil {
		return err
	}
	return s.ensureAdConversionColumns(ctx)
}

func (s *Store) ensureAdConversionColumns(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		ensureCol := func(table, column, ddl string) error {
			rows, err := conn.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
			if err != nil {
				return err
			}
			var exists bool
			for rows.Next() {
				var cid int
				var name, colType string
				var notNull int
				var dflt sql.NullString
				var pk int
				if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
					_ = rows.Close()
					return err
				}
				if name == column {
					exists = true
					break
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if exists {
				return nil
			}
			_, err = conn.ExecContext(ctx, ddl)
			return err
		}
		if err := ensureCol("ad_conversion_outbox", "lease_token", `ALTER TABLE ad_conversion_outbox ADD COLUMN lease_token TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
		return ensureCol("ad_checkout_attributions", "client_ip", `ALTER TABLE ad_checkout_attributions ADD COLUMN client_ip TEXT NOT NULL DEFAULT ''`)
	})
}

// SaveAdCheckoutAttribution inserts or updates sanitized attribution metadata
// keyed by Stripe Checkout session ID. Never retains tracking identifiers or
// email hashes without marketing consent, and never clobbers an existing
// consented row on an Idempotency-Key retry that omits marketing_consent.
// Consented (marketing_consent=true) upserts intentionally no-op on
// already-bound rows so delayed retries never re-enable consent post-binding.
func (s *Store) SaveAdCheckoutAttribution(ctx context.Context, rec AdCheckoutAttribution, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	}
	rec = SanitizeAdAttribution(rec)
	if rec.CheckoutSessionID == "" || rec.AccountID == "" {
		return nil
	}
	maxClickMs := now.UTC().Add(5 * time.Minute).UnixMilli()
	if rec.ClickedAtMs > maxClickMs {
		rec.ClickedAtMs = maxClickMs
	}
	ts := formatAdConversionTime(now)
	consent := 0
	if rec.MarketingConsent {
		consent = 1
	}
	if !rec.ConsentExplicit {
		// Retry without an explicit marketing_consent field: insert a minimal
		// non-consented row if missing, and never overwrite an existing row.
		_, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO ad_checkout_attributions (
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent, client_ip,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.CheckoutSessionID, rec.AccountID, rec.StripeSubscriptionID,
			rec.UTMSource, rec.UTMMedium, rec.UTMCampaign, rec.UTMContent, rec.UTMTerm,
			rec.GCLID, rec.WBRAID, rec.GBRAID, rec.FBCLID, rec.RdtCID, rec.TwCLID, rec.FBP, rec.FBC,
			rec.LandingPath, rec.ClickedAtMs, consent, rec.EmailSHA256, rec.UserAgent, rec.ClientIP,
			ts, ts,
		)
		return err
	}
	if !rec.MarketingConsent {
		// Explicit consent withdrawal/denial: write consent=0 and clear all
		// tracking IDs and pseudonymous PII on conflict.
		_, err := s.db.ExecContext(ctx, `
INSERT INTO ad_checkout_attributions (
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent, client_ip,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, '', '', '', '', '', '', '', '', '', '', '', '', '', '', 0, 0, '', '', '', ?, ?)
ON CONFLICT(checkout_session_id) DO UPDATE SET
    utm_source = '', utm_medium = '', utm_campaign = '', utm_content = '', utm_term = '',
    gclid = '', wbraid = '', gbraid = '', fbclid = '', rdt_cid = '', twclid = '', fbp = '', fbc = '',
    landing_path = '', clicked_at_ms = 0, marketing_consent = 0, email_sha256 = '', user_agent = '', client_ip = '',
    updated_at_utc = excluded.updated_at_utc
WHERE ad_checkout_attributions.account_id = excluded.account_id
  AND excluded.updated_at_utc >= ad_checkout_attributions.updated_at_utc`,
			rec.CheckoutSessionID, rec.AccountID, rec.StripeSubscriptionID, ts, ts,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO ad_checkout_attributions (
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent, client_ip,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_session_id) DO UPDATE SET
    stripe_subscription_id = CASE WHEN ad_checkout_attributions.stripe_subscription_id = '' AND excluded.stripe_subscription_id <> '' THEN excluded.stripe_subscription_id ELSE ad_checkout_attributions.stripe_subscription_id END,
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
    marketing_consent = 1,
    email_sha256 = CASE WHEN excluded.email_sha256 <> '' THEN excluded.email_sha256 ELSE ad_checkout_attributions.email_sha256 END,
    user_agent = CASE WHEN excluded.user_agent <> '' THEN excluded.user_agent ELSE ad_checkout_attributions.user_agent END,
    client_ip = CASE WHEN excluded.client_ip <> '' THEN excluded.client_ip ELSE ad_checkout_attributions.client_ip END,
    updated_at_utc = excluded.updated_at_utc
WHERE ad_checkout_attributions.account_id = excluded.account_id
  AND ad_checkout_attributions.stripe_subscription_id = ''
  AND excluded.updated_at_utc >= ad_checkout_attributions.updated_at_utc`,
		rec.CheckoutSessionID, rec.AccountID, rec.StripeSubscriptionID,
		rec.UTMSource, rec.UTMMedium, rec.UTMCampaign, rec.UTMContent, rec.UTMTerm,
		rec.GCLID, rec.WBRAID, rec.GBRAID, rec.FBCLID, rec.RdtCID, rec.TwCLID, rec.FBP, rec.FBC,
		rec.LandingPath, rec.ClickedAtMs, rec.EmailSHA256, rec.UserAgent, rec.ClientIP,
		ts, ts,
	)
	return err
}

// BindAdAttributionSubscription links a Stripe subscription ID to its exact
// checkout attribution row idempotently. Requires both checkoutSessionID and
// stripeSubscriptionID; each subscription binds to at most one session row.
func (s *Store) BindAdAttributionSubscription(ctx context.Context, accountID, checkoutSessionID, stripeSubscriptionID string, now time.Time) error {
	accountID = sanitizeAdString(accountID, adAttrMaxParamLen)
	checkoutSessionID = sanitizeClickID(checkoutSessionID, adAttrMaxParamLen)
	stripeSubscriptionID = sanitizeClickID(stripeSubscriptionID, adAttrMaxParamLen)
	if accountID == "" || checkoutSessionID == "" || stripeSubscriptionID == "" {
		return nil
	}
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var existing string
		err := conn.QueryRowContext(ctx,
			`SELECT checkout_session_id FROM ad_checkout_attributions WHERE stripe_subscription_id = ? LIMIT 1`,
			stripeSubscriptionID,
		).Scan(&existing)
		if err == nil {
			// Already bound to a session; keep binding immutable and do not
			// bump updated_at_utc on webhook replay.
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = conn.ExecContext(ctx, `
UPDATE ad_checkout_attributions
   SET stripe_subscription_id = ?, updated_at_utc = ?
 WHERE checkout_session_id = ? AND account_id = ? AND stripe_subscription_id = ''`,
			stripeSubscriptionID, ts, checkoutSessionID, accountID,
		)
		return err
	})
}

const adAttrSelectCols = `
    checkout_session_id, account_id, stripe_subscription_id,
    utm_source, utm_medium, utm_campaign, utm_content, utm_term,
    gclid, wbraid, gbraid, fbclid, rdt_cid, twclid, fbp, fbc,
    landing_path, clicked_at_ms, marketing_consent, email_sha256, user_agent, client_ip,
    created_at_utc, updated_at_utc`

func scanAdCheckoutAttribution(row interface{ Scan(...any) error }) (AdCheckoutAttribution, error) {
	var out AdCheckoutAttribution
	var consent int
	err := row.Scan(
		&out.CheckoutSessionID, &out.AccountID, &out.StripeSubscriptionID,
		&out.UTMSource, &out.UTMMedium, &out.UTMCampaign, &out.UTMContent, &out.UTMTerm,
		&out.GCLID, &out.WBRAID, &out.GBRAID, &out.FBCLID, &out.RdtCID, &out.TwCLID, &out.FBP, &out.FBC,
		&out.LandingPath, &out.ClickedAtMs, &consent, &out.EmailSHA256, &out.UserAgent, &out.ClientIP,
		&out.CreatedAtUTC, &out.UpdatedAtUTC,
	)
	if err != nil {
		return AdCheckoutAttribution{}, err
	}
	out.MarketingConsent = consent != 0
	return out, nil
}

// LookupAdAttributionForConversion returns strictly the attribution row bound
// to stripeSubscriptionID (and accountID when provided). Never falls back to
// unbound account rows, preventing cross-session consent bleed when webhooks
// arrive out of order.
func (s *Store) LookupAdAttributionForConversion(ctx context.Context, stripeSubscriptionID, accountID string, _ time.Time) (AdCheckoutAttribution, bool, error) {
	stripeSubscriptionID = sanitizeClickID(stripeSubscriptionID, adAttrMaxParamLen)
	accountID = sanitizeAdString(accountID, adAttrMaxParamLen)
	if stripeSubscriptionID == "" {
		return AdCheckoutAttribution{}, false, nil
	}
	db := s.reader()
	var (
		rec AdCheckoutAttribution
		err error
	)
	if accountID != "" {
		rec, err = scanAdCheckoutAttribution(db.QueryRowContext(ctx,
			`SELECT `+adAttrSelectCols+` FROM ad_checkout_attributions WHERE stripe_subscription_id = ? AND account_id = ? LIMIT 1`,
			stripeSubscriptionID, accountID,
		))
	} else {
		rec, err = scanAdCheckoutAttribution(db.QueryRowContext(ctx,
			`SELECT `+adAttrSelectCols+` FROM ad_checkout_attributions WHERE stripe_subscription_id = ? LIMIT 1`,
			stripeSubscriptionID,
		))
	}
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
    status, attempts, lease_token, next_attempt_at_utc, last_error, created_at_utc, sent_at_utc
)
SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', ?, '', ?, ''
 WHERE NOT EXISTS (
     SELECT 1 FROM unlimited_subscriptions s
      WHERE s.stripe_subscription_id = ? AND s.status = 'canceled'
 )
   AND NOT EXISTS (
     SELECT 1 FROM unlimited_subscription_invoices i
       JOIN plan_fee_revocations r ON r.charge_id = i.charge_id
      WHERE i.stripe_invoice_id = ? AND i.charge_id > 0
 )`,
				ev.EventKey, ev.Provider, ev.EventName, ev.EventID, ev.AccountID,
				ev.StripeSubscriptionID, ev.StripeInvoiceID, ev.CheckoutSessionID,
				ev.AmountCents, currency, ev.EventTimeSec, ev.PayloadJSON,
				AdConversionStatusPending, ts, ts,
				ev.StripeSubscriptionID, ev.StripeInvoiceID,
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
// conversion rows for the enabled providers, fencing updates with leaseToken
// and capping attempts at maxAttempts. Attempts are incremented only when a
// send actually fails (in MarkAdConversionRetryOrDead), so a process crash or
// lease expiry never burns attempts on never-attempted rows.
func (s *Store) ClaimDueAdConversionOutbox(ctx context.Context, now time.Time, leaseDuration time.Duration, limit, maxAttempts int, providers []string) ([]AdConversionEvent, string, error) {
	if len(providers) == 0 {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	if leaseDuration <= 0 {
		leaseDuration = 5 * time.Minute
	}
	if now.IsZero() {
		now = s.now()
	}
	nowStr := formatAdConversionTime(now)
	leaseUntilStr := formatAdConversionTime(now.Add(leaseDuration))
	leaseToken, err := newLeaseToken()
	if err != nil {
		return nil, "", err
	}

	placeholders := make([]string, len(providers))
	provArgs := make([]any, len(providers))
	for i, p := range providers {
		placeholders[i] = "?"
		provArgs[i] = p
	}
	inClause := strings.Join(placeholders, ",")

	var out []AdConversionEvent
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// Dead-letter any due rows that already exhausted maxAttempts (e.g.
		// after a crash mid-delivery) so they are never retried indefinitely.
		deadArgs := append([]any{AdConversionStatusDead, nowStr, maxAttempts}, provArgs...)
		if _, err := conn.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = ?, last_error = 'max_attempts_exceeded', lease_token = ''
 WHERE status IN ('pending', 'failed')
   AND next_attempt_at_utc <= ?
   AND attempts >= ?
   AND provider IN (`+inClause+`)`, deadArgs...); err != nil {
			return err
		}

		selArgs := append([]any{nowStr, maxAttempts}, provArgs...)
		selArgs = append(selArgs, limit)
		rows, err := conn.QueryContext(ctx, `
SELECT id, event_key, provider, event_name, event_id, account_id,
       stripe_subscription_id, stripe_invoice_id, checkout_session_id,
       amount_cents, currency, event_time_sec, payload_json,
       status, attempts, lease_token, next_attempt_at_utc, last_error, created_at_utc, sent_at_utc
  FROM ad_conversion_outbox
 WHERE status IN ('pending', 'failed')
   AND next_attempt_at_utc <= ?
   AND attempts < ?
   AND provider IN (`+inClause+`)
 ORDER BY next_attempt_at_utc ASC, id ASC
 LIMIT ?`, selArgs...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ev AdConversionEvent
			if err := rows.Scan(
				&ev.ID, &ev.EventKey, &ev.Provider, &ev.EventName, &ev.EventID, &ev.AccountID,
				&ev.StripeSubscriptionID, &ev.StripeInvoiceID, &ev.CheckoutSessionID,
				&ev.AmountCents, &ev.Currency, &ev.EventTimeSec, &ev.PayloadJSON,
				&ev.Status, &ev.Attempts, &ev.LeaseToken, &ev.NextAttemptAtUTC, &ev.LastError, &ev.CreatedAtUTC, &ev.SentAtUTC,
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
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range out {
			if _, err := conn.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET next_attempt_at_utc = ?, lease_token = ?
 WHERE id = ?`,
				leaseUntilStr, leaseToken, out[i].ID,
			); err != nil {
				return err
			}
			out[i].LeaseToken = leaseToken
			out[i].NextAttemptAtUTC = leaseUntilStr
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, leaseToken, nil
}

// MarkAdConversionSent records successful delivery of a leased outbox row.
func (s *Store) MarkAdConversionSent(ctx context.Context, id int64, leaseToken string, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = ?, sent_at_utc = ?, last_error = '', lease_token = ''
 WHERE id = ? AND status <> 'sent' AND lease_token = ?`,
		AdConversionStatusSent, ts, id, leaseToken,
	)
	return err
}

// MarkAdConversionRetryOrDead records a failed delivery attempt for a leased
// row, incrementing attempts and transitioning it to dead when permanent is
// true or attempts + 1 >= maxAttempts.
func (s *Store) MarkAdConversionRetryOrDead(ctx context.Context, id int64, leaseToken, errMsg string, permanent bool, nextAttemptAt time.Time, maxAttempts int, now time.Time) error {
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
   SET attempts = attempts + 1, status = ?, last_error = ?, next_attempt_at_utc = ?, lease_token = ''
 WHERE id = ? AND status <> 'sent' AND lease_token = ?`,
			AdConversionStatusDead, errMsg, nextStr, id, leaseToken,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET attempts = attempts + 1,
       status = CASE WHEN attempts + 1 >= ? THEN ? ELSE ? END,
       last_error = ?,
       next_attempt_at_utc = ?,
       lease_token = ''
 WHERE id = ? AND status <> 'sent' AND lease_token = ?`,
		maxAttempts, AdConversionStatusDead, AdConversionStatusFailed, errMsg, nextStr, id, leaseToken,
	)
	return err
}

// ReleaseAdConversionClaim releases a lease on clean shutdown so the row is
// retried immediately after restart without burning an attempt.
func (s *Store) ReleaseAdConversionClaim(ctx context.Context, id int64, leaseToken string, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	}
	ts := formatAdConversionTime(now)
	_, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET next_attempt_at_utc = ?,
       lease_token = ''
 WHERE id = ? AND status <> 'sent' AND lease_token = ?`,
		ts, id, leaseToken,
	)
	return err
}

// CancelAdConversionsBySubscription dead-letters unsent outbox rows tied to a
// refunded or disputed subscription and scrubs payload_json so reversed
// purchases never report. Under SPEC-005 I.10/I.11, any Unlimited refund or
// dispute revokes the entire subscription. Every enqueued row in Parts 2-3
// requires a bound stripe_subscription_id before enqueueing, so all queued
// rows are cancellable by subscription ID. An HTTP request already in flight
// to a provider cannot be recalled, though late status updates are fenced out.
func (s *Store) CancelAdConversionsBySubscription(ctx context.Context, stripeSubscriptionID, reason string, now time.Time) (int64, error) {
	stripeSubscriptionID = sanitizeClickID(stripeSubscriptionID, adAttrMaxParamLen)
	if stripeSubscriptionID == "" {
		return 0, nil
	}
	if now.IsZero() {
		now = s.now()
	}
	reason = sanitizeAdString(reason, adAttrMaxErrLen)
	if reason == "" {
		reason = "revoked_before_send"
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE ad_conversion_outbox
   SET status = ?, last_error = ?, lease_token = '', payload_json = '{}'
 WHERE stripe_subscription_id = ? AND stripe_subscription_id <> '' AND status IN ('pending', 'failed')`,
		AdConversionStatusDead, reason, stripeSubscriptionID,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// IsFirstPaidPostTrialInvoice reports whether stripeInvoiceID is the earliest
// granted non-trial, non-seat invoice recorded for stripeSubscriptionID
// (ordered by period_start_ms, charge_id, rowid) and is unrevoked. Selecting
// the earliest row including revoked ones ensures a refunded Day-2 invoice
// never promotes Month-2+ as a post-trial conversion. It queries the writer
// pool directly so callers immediately after MintUnlimitedSubscriptionInvoice
// observe the just-committed row.
func (s *Store) IsFirstPaidPostTrialInvoice(ctx context.Context, stripeSubscriptionID, stripeInvoiceID string) (bool, error) {
	subID := unlimTrim(stripeSubscriptionID)
	invID := unlimTrim(stripeInvoiceID)
	if !validUnlimitedStripeID(subID) || !validUnlimitedStripeID(invID) {
		return false, nil
	}
	var firstInvID string
	var unrevoked bool
	err := s.db.QueryRowContext(ctx, `
SELECT i.stripe_invoice_id,
       NOT EXISTS (
           SELECT 1 FROM plan_fee_revocations r
            WHERE r.charge_id = i.charge_id
       )
  FROM unlimited_subscription_invoices i
  INNER JOIN plan_fee_charges c ON c.id = i.charge_id
 WHERE i.stripe_subscription_id = ?
   AND i.charge_id > 0
   AND i.invoice_kind NOT IN ('trial', 'seat')
   AND NOT (i.invoice_kind = '' AND i.amount_cents <= ?)
   AND NOT (i.invoice_kind = '' AND instr(COALESCE(c.idempotency_key, ''), ':seat:') > 0)
 ORDER BY c.period_start_ms ASC, i.charge_id ASC, i.rowid ASC
 LIMIT 1`,
		subID, UnlimitedTrialFeeCents,
	).Scan(&firstInvID, &unrevoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return firstInvID == invID && unrevoked, nil
}
