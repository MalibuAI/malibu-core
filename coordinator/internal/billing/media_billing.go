package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// SPEC-005 §2.1e (D1d): media generation billing (#67).
//
// Image and video generation are priced per output unit from
// billing.media_rate_card and metered on their own lane, the same shape as
// the D1c routed lane: an active media_holds row reserves the worst case
// (requested units x frozen unit price) against the joint prepaid, promo,
// and stake-allowance balance in one BEGIN IMMEDIATE transaction, and closing
// it writes one append-only media_billing_charges row. A succeeded job pays
// for the units it delivered, never more than it held; a failed, cancelled,
// or timed-out job pays nothing and its whole hold is released. Media work
// produces no provider credits (provider_share_bps = 0) and touches neither
// request_log nor ledger_request_credits.

const mediaBillingSchema = `
CREATE TABLE IF NOT EXISTS media_holds (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    model TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('image','video','speech','transcription','realtime')),
    size TEXT NOT NULL,
    quality TEXT NOT NULL DEFAULT '',
    tier_max_duration_seconds INTEGER NOT NULL DEFAULT 0 CHECK(tier_max_duration_seconds >= 0),
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    max_units INTEGER NOT NULL CHECK(max_units > 0),
    unit_credits INTEGER NOT NULL CHECK(unit_credits > 0),
    bound_credits INTEGER NOT NULL CHECK(bound_credits > 0 AND bound_credits = max_units * unit_credits),
    rate_card_sha256 TEXT NOT NULL,
    key_id TEXT NOT NULL DEFAULT '',
    crypto_only INTEGER NOT NULL DEFAULT 0 CHECK(crypto_only IN (0,1)),
    status TEXT NOT NULL CHECK(status IN ('active','closed')),
    created_at TEXT NOT NULL,
    closed_at TEXT NULL
);
CREATE INDEX IF NOT EXISTS idx_media_holds_account_status ON media_holds(account_id, status, funding, day);
CREATE INDEX IF NOT EXISTS idx_media_holds_status_created ON media_holds(status, created_at);
CREATE TABLE IF NOT EXISTS media_billing_charges (
    charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
    hold_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('image','video','speech','transcription','realtime')),
    size TEXT NOT NULL,
    quality TEXT NOT NULL DEFAULT '',
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    held_units INTEGER NOT NULL CHECK(held_units > 0),
    billed_units INTEGER NOT NULL CHECK(billed_units >= 0 AND billed_units <= held_units),
    unit_credits INTEGER NOT NULL CHECK(unit_credits > 0),
    bound_credits INTEGER NOT NULL CHECK(bound_credits = held_units * unit_credits),
    gross_credits INTEGER NOT NULL CHECK(gross_credits = billed_units * unit_credits),
    refunded_credits INTEGER NOT NULL CHECK(refunded_credits = bound_credits - gross_credits),
    provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0),
    provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0),
    operator_credits INTEGER NOT NULL CHECK(operator_credits = gross_credits),
    outcome TEXT NOT NULL CHECK(outcome IN ('succeeded','failed','cancelled','timed_out')),
    charged_at TEXT NOT NULL,
    CHECK(outcome = 'succeeded' OR billed_units = 0)
);
CREATE INDEX IF NOT EXISTS idx_media_charges_account ON media_billing_charges(account_id, funding, day);
CREATE INDEX IF NOT EXISTS idx_media_charges_account_id ON media_billing_charges(account_id, charge_id);
CREATE TRIGGER IF NOT EXISTS media_billing_charges_no_update
BEFORE UPDATE ON media_billing_charges BEGIN SELECT RAISE(ABORT, 'media_billing_charges is append-only'); END;
CREATE TRIGGER IF NOT EXISTS media_billing_charges_no_delete
BEFORE DELETE ON media_billing_charges BEGIN SELECT RAISE(ABORT, 'media_billing_charges is append-only'); END;
`

// Promo holds and charges gain the 'media' source. The widening edits only
// the stored CHECK text: every existing row already satisfies it, and a
// contract-8 binary that never writes 'media' rows reads the table unchanged.
const (
	promoSourceTypeCheckV1 = "CHECK(source_type IN ('fleet','routed'))"
	promoSourceTypeCheckV2 = "CHECK(source_type IN ('fleet','routed','media'))"
)

var mediaPromoSourceWidenings = []schemaCheckWidening{
	{table: "promo_credit_holds", from: promoSourceTypeCheckV1, to: promoSourceTypeCheckV2},
	{table: "promo_credit_charges", from: promoSourceTypeCheckV1, to: promoSourceTypeCheckV2},
}

// Media holds and charges gain the voice kinds. As above, only the stored
// CHECK text changes and existing rows are not rewritten; contract 18 is
// recorded with the first voice hold.
const (
	mediaKindCheckV1 = "CHECK(kind IN ('image','video'))"
	mediaKindCheckV2 = "CHECK(kind IN ('image','video','speech','transcription','realtime'))"
)

var mediaVoiceKindWidenings = []schemaCheckWidening{
	{table: "media_holds", from: mediaKindCheckV1, to: mediaKindCheckV2},
	{table: "media_billing_charges", from: mediaKindCheckV1, to: mediaKindCheckV2},
}

var (
	ErrMediaInvalid      = errors.New("media billing: invalid input")
	ErrMediaUnpriced     = errors.New("media billing: no media rate-card row")
	ErrMediaHoldNotFound = errors.New("media billing: hold not found")
	ErrMediaHoldConflict = errors.New("media billing: hold conflict")
	// ErrMediaHoldSettled is a close whose outcome or billed units differ
	// from the line item already stored for the hold (for example a late
	// close after the stale-hold reaper refunded it). The caller MUST NOT
	// deliver output it has not been charged for.
	ErrMediaHoldSettled           = errors.New("media billing: hold already settled differently")
	ErrMediaInsufficientPrepaid   = errors.New("media billing: insufficient prepaid balance")
	ErrMediaCryptoFundingRequired = errors.New("media billing: crypto-funded prepaid balance required")
	ErrMediaAllowanceExhausted    = errors.New("media billing: allowance exhausted")
	ErrMediaBillingUnsupported    = errors.New("media billing: account billing mode unsupported")
)

// Media job outcomes. Only succeeded bills; the others refund the hold.
const (
	MediaOutcomeSucceeded = "succeeded"
	MediaOutcomeFailed    = "failed"
	MediaOutcomeCancelled = "cancelled"
	MediaOutcomeTimedOut  = "timed_out"
)

// MediaHoldAdmission asks for a hold on one media job. Units is the number of
// images requested (n), the requested video duration in whole seconds, the
// input characters of a speech request, or the audio or session seconds of a
// transcription or realtime segment.
type MediaHoldAdmission struct {
	HoldID    string
	AccountID string
	RequestID string
	Model     string
	Kind      string
	Size      string // image size or video resolution
	Quality   string // image only
	Units     int64
	Funding   string
	Day       string
	// KeyID is the API key that started the request, empty without one
	// (SPEC-052-R006).
	KeyID string
	Now   time.Time
}

type MediaHold struct {
	HoldID                 string `json:"hold_id"`
	AccountID              string `json:"account_id"`
	RequestID              string `json:"request_id"`
	Model                  string `json:"model"`
	Kind                   string `json:"kind"`
	Size                   string `json:"size"`
	Quality                string `json:"quality,omitempty"`
	TierMaxDurationSeconds int64  `json:"tier_max_duration_seconds,omitempty"`
	RateCardSHA256         string `json:"rate_card_sha256"`
	KeyID                  string `json:"key_id,omitempty"`
	CryptoOnly             bool   `json:"crypto_only,omitempty"`
	Funding                string `json:"funding"`
	Day                    string `json:"day"`
	MaxUnits               int64  `json:"max_units"`
	UnitCredits            int64  `json:"unit_credits"`
	BoundCredits           int64  `json:"bound_credits"`
	Status                 string `json:"status"`
	CreatedAt              string `json:"created_at"`
	ClosedAt               string `json:"closed_at,omitempty"`
	// ReapAfter is when the stale-hold reaper refunds the hold if it is still
	// open. The gateway's job deadline MUST end before it.
	ReapAfter string `json:"reap_after"`
}

// MediaHoldReapAge is how long a media hold may stay open before the
// stale-hold reaper refunds it as timed_out. Gateways keep the reap_after
// they were given, so this MUST NOT be shortened while holds may be open;
// it may only grow.
const MediaHoldReapAge = 6 * time.Hour

func (h *MediaHold) setReapAfter() {
	if t, err := time.Parse(time.RFC3339Nano, h.CreatedAt); err == nil {
		h.ReapAfter = t.Add(MediaHoldReapAge).UTC().Format(time.RFC3339Nano)
	}
}

// sameMediaAdmission reports whether a retried admission asks for exactly
// the hold already stored for its request_id. It compares against the stored
// hold, not the current table, so a price change between the attempts cannot
// block recovering the hold_id.
func sameMediaAdmission(h MediaHold, in MediaHoldAdmission) bool {
	n := config.NormalizeMediaToken
	return h.AccountID == in.AccountID && h.Model == n(in.Model) && h.Kind == in.Kind &&
		h.Size == n(in.Size) && h.Quality == n(in.Quality) && h.MaxUnits == in.Units &&
		h.KeyID == in.KeyID && (in.Funding == RoutedFundingAuto || in.Funding == h.Funding)
}

// MediaCloseInput closes a hold. DeliveredUnits counts only for a succeeded
// outcome and is clamped to [0, held units].
type MediaCloseInput struct {
	HoldID         string
	Outcome        string
	DeliveredUnits int64
	Now            time.Time
}

// MediaCharge is one media-generation line item.
type MediaCharge struct {
	ChargeID        int64  `json:"charge_id"`
	HoldID          string `json:"hold_id"`
	RequestID       string `json:"request_id"`
	AccountID       string `json:"account_id"`
	Model           string `json:"model"`
	Kind            string `json:"kind"`
	Size            string `json:"size"`
	Quality         string `json:"quality,omitempty"`
	Funding         string `json:"funding"`
	Day             string `json:"day"`
	HeldUnits       int64  `json:"held_units"`
	BilledUnits     int64  `json:"billed_units"`
	UnitCredits     int64  `json:"unit_credits"`
	BoundCredits    int64  `json:"bound_credits"`
	GrossCredits    int64  `json:"gross_credits"`
	RefundedCredits int64  `json:"refunded_credits"`
	ProviderCredits int64  `json:"provider_credits"`
	OperatorCredits int64  `json:"operator_credits"`
	Outcome         string `json:"outcome"`
	ChargedAt       string `json:"charged_at"`
}

func (s *Store) ensureMediaBillingTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, mediaBillingSchema); err != nil {
		return fmt.Errorf("media billing schema: %w", err)
	}
	exists, err := s.columnExists(ctx, "media_holds", "crypto_only")
	if err != nil {
		return fmt.Errorf("media billing: check crypto_only column: %w", err)
	}
	if !exists {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE media_holds ADD COLUMN crypto_only INTEGER NOT NULL DEFAULT 0 CHECK(crypto_only IN (0,1))`); err != nil {
			return fmt.Errorf("media billing: add crypto_only column: %w", err)
		}
	}
	// No floor here: the widening alone is readable by a contract-8 binary.
	// Contract 9 is recorded with the first media hold.
	if err := s.widenSchemaChecks(ctx, mediaPromoSourceWidenings, 0); err != nil {
		return fmt.Errorf("media billing: widen promo source_type: %w", err)
	}
	if err := s.widenSchemaChecks(ctx, mediaVoiceKindWidenings, 0); err != nil {
		return fmt.Errorf("media billing: widen media kind: %w", err)
	}
	return nil
}

// SetMediaRateCard installs the validated billing.media_rate_card (boot and
// SIGHUP). Holds already admitted keep the price they froze.
func (s *Store) SetMediaRateCard(card config.MediaRateCard) {
	cp := make(config.MediaRateCard, len(card))
	for k, v := range card {
		e := config.MediaRateCardEntry{Kind: v.Kind, CryptoOnly: v.CryptoOnly, Restricted: v.Restricted, CreditsPerUnit: v.CreditsPerUnit}
		e.Images = append([]config.MediaImageRate(nil), v.Images...)
		e.Videos = append([]config.MediaVideoRate(nil), v.Videos...)
		cp[k] = e
	}
	s.mediaRateCard.Store(&cp)
}

// MediaRateCard returns the media price table in force (empty if unset).
func (s *Store) MediaRateCard() config.MediaRateCard {
	if p := s.mediaRateCard.Load(); p != nil {
		return *p
	}
	return nil
}

// ResolveMediaPrice resolves the unit price of one media job from the table
// in force. It refuses unknown kinds, out-of-range units, and anything the
// table does not price.
func ResolveMediaPrice(card config.MediaRateCard, kind, model, size, quality string, units int64) (config.MediaPrice, error) {
	switch kind {
	case config.MediaKindImage:
		if units <= 0 || units > config.MaxMediaImagesPerRequest {
			return config.MediaPrice{}, fmt.Errorf("%w: image count must be in [1, %d]", ErrMediaInvalid, config.MaxMediaImagesPerRequest)
		}
		p, ok := card.ImagePrice(model, size, quality)
		if !ok {
			return config.MediaPrice{}, ErrMediaUnpriced
		}
		return p, nil
	case config.MediaKindVideo:
		if units <= 0 || units > config.MaxMediaVideoSeconds {
			return config.MediaPrice{}, fmt.Errorf("%w: video seconds must be in [1, %d]", ErrMediaInvalid, config.MaxMediaVideoSeconds)
		}
		if strings.TrimSpace(quality) != "" {
			return config.MediaPrice{}, fmt.Errorf("%w: video jobs take no quality", ErrMediaInvalid)
		}
		p, ok := card.VideoPrice(model, size, units)
		if !ok {
			return config.MediaPrice{}, ErrMediaUnpriced
		}
		return p, nil
	case config.MediaKindSpeech, config.MediaKindTranscription, config.MediaKindRealtime:
		if limit := config.MaxMediaAudioUnits(kind); units <= 0 || units > limit {
			return config.MediaPrice{}, fmt.Errorf("%w: %s units must be in [1, %d]", ErrMediaInvalid, kind, limit)
		}
		if size != config.MediaAudioSize || strings.TrimSpace(quality) != "" {
			return config.MediaPrice{}, fmt.Errorf("%w: voice jobs take size %q and no quality", ErrMediaInvalid, config.MediaAudioSize)
		}
		p, ok := card.AudioPrice(kind, model)
		if !ok {
			return config.MediaPrice{}, ErrMediaUnpriced
		}
		return p, nil
	default:
		return config.MediaPrice{}, fmt.Errorf("%w: kind must be image, video, speech, transcription or realtime", ErrMediaInvalid)
	}
}

// mediaCredits is units x unitCredits, refusing anything outside int64.
func mediaCredits(units, unitCredits int64) (int64, error) {
	if units < 0 || unitCredits <= 0 {
		return 0, fmt.Errorf("%w: negative units or non-positive unit price", ErrMediaInvalid)
	}
	n := new(big.Int).Mul(big.NewInt(units), big.NewInt(unitCredits))
	if !n.IsInt64() {
		return 0, fmt.Errorf("%w: credit overflow", ErrMediaInvalid)
	}
	return n.Int64(), nil
}

// mediaSettlement is the close arithmetic: only a succeeded outcome bills,
// at most the held units, and whatever is not billed is refunded, so
// billed x unit + refunded = bound always holds.
func mediaSettlement(outcome string, delivered, maxUnits, unitCredits, bound int64) (billed, gross, refunded int64, err error) {
	if maxUnits <= 0 || unitCredits <= 0 {
		return 0, 0, 0, fmt.Errorf("%w: hold has no units or price", ErrMediaInvalid)
	}
	if want, err := mediaCredits(maxUnits, unitCredits); err != nil || want != bound {
		return 0, 0, 0, fmt.Errorf("%w: hold bound does not match units x price", ErrMediaInvalid)
	}
	if outcome == MediaOutcomeSucceeded {
		billed = min(max(delivered, 0), maxUnits)
	}
	if gross, err = mediaCredits(billed, unitCredits); err != nil {
		return 0, 0, 0, err
	}
	return billed, gross, bound - gross, nil
}

func newMediaHoldID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "mh_" + hex.EncodeToString(buf[:]), nil
}

// AdmitMediaHold prices the job from the media rate card in force, then
// checks the joint prepaid/promo/allowance balance and writes an active
// media hold for the full worst case inside one BEGIN IMMEDIATE transaction.
// Promo credit is held before USDC. Reusing a request_id fails closed with
// ErrMediaHoldConflict.
func (s *Store) AdmitMediaHold(ctx context.Context, in MediaHoldAdmission) (MediaHold, error) {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.RequestID = strings.TrimSpace(in.RequestID)
	in.Model = config.NormalizeMediaToken(in.Model)
	in.Kind = config.NormalizeMediaToken(in.Kind)
	in.Size = config.NormalizeMediaToken(in.Size)
	in.Quality = config.NormalizeMediaToken(in.Quality)
	in.Funding = strings.TrimSpace(in.Funding)
	if in.Funding == "" {
		in.Funding = RoutedFundingAuto
	}
	in.KeyID = strings.TrimSpace(in.KeyID)
	if in.AccountID == "" || len(in.AccountID) > 256 || in.RequestID == "" || len(in.RequestID) > 256 || in.Model == "" ||
		(in.KeyID != "" && !ValidKeyID(in.KeyID)) {
		return MediaHold{}, ErrMediaInvalid
	}
	if in.Funding != RoutedFundingAuto && in.Funding != RoutedFundingPrepaid && in.Funding != RoutedFundingAllowance {
		return MediaHold{}, fmt.Errorf("%w: invalid funding %q", ErrMediaInvalid, in.Funding)
	}
	// Pricing errors wait until the request_id lookup: a retry of a stored
	// hold must succeed even if the table no longer prices it.
	card := s.MediaRateCard()
	var bound int64
	price, priceErr := ResolveMediaPrice(card, in.Kind, in.Model, in.Size, in.Quality, in.Units)
	if priceErr == nil {
		bound, priceErr = mediaCredits(in.Units, price.UnitCredits)
		if priceErr == nil && bound <= 0 {
			priceErr = fmt.Errorf("%w: bound must be positive", ErrMediaInvalid)
		}
	}
	var err error
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	day := admissionDay(AllowanceAdmission{Day: strings.TrimSpace(in.Day), Now: in.Now})
	holdID := strings.TrimSpace(in.HoldID)
	if holdID == "" {
		if holdID, err = newMediaHoldID(); err != nil {
			return MediaHold{}, fmt.Errorf("media billing: generate hold id: %w", err)
		}
	}

	var out MediaHold
	var alertEnqueued bool
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// A retry of the same admission (lost response, gateway restart)
		// gets the stored hold back; anything else reusing the id is refused.
		if existing, found, err := scanMediaHoldWhere(ctx, conn, `request_id = ?`, in.RequestID); err != nil {
			return err
		} else if found {
			if !sameMediaAdmission(existing, in) {
				return fmt.Errorf("%w: request_id already admitted", ErrMediaHoldConflict)
			}
			// Only an open hold may be handed back: a closed one would let a
			// re-run job reuse the stored charge and deliver output free.
			if existing.Status != "active" {
				return fmt.Errorf("%w: request_id %q is already closed", ErrMediaHoldSettled, in.RequestID)
			}
			out = existing
			return nil
		}
		if priceErr != nil {
			return priceErr
		}
		// Enforce reseller isolation parity with AdmitRoutedHold / ReservePrepaid:
		// reseller accounts and accounts with reseller child keys must pass a
		// KeyID, be active on reseller_accounts, and use crypto-only USDC funding
		// on every media hold (never promo credits or stake allowance).
		isResellerIsolated, rErr := resellerUnattributedBlockedTx(ctx, conn, in.AccountID)
		if rErr != nil {
			return rErr
		}
		if isResellerIsolated {
			if in.KeyID == "" {
				return ErrChildKeyForbidden
			}
			resellerRec, resellerFound, rErr := getResellerAccountQ(ctx, conn, in.AccountID)
			if rErr != nil {
				return rErr
			}
			if !resellerFound || resellerRec.Status != ResellerStatusActive {
				return ErrResellerNotApproved
			}
		}
		cryptoOnly := price.CryptoOnly || isResellerIsolated
		if cryptoOnly && in.Funding == RoutedFundingAllowance {
			return ErrMediaCryptoFundingRequired
		}
		// The routed lane shares the receipt lookup by request_id; a media
		// job may not reuse one of its ids, whether its routed hold is still
		// stored or retention has deleted it and only the charge is left.
		var routedTaken int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM routed_holds WHERE request_id = ?1) OR EXISTS(SELECT 1 FROM routed_billing_charges WHERE request_id = ?1)`, in.RequestID).Scan(&routedTaken); err != nil {
			return fmt.Errorf("media billing: request_id lookup: %w", err)
		}
		if routedTaken == 1 {
			return fmt.Errorf("%w: request_id belongs to a routed request", ErrMediaHoldConflict)
		}

		funding := in.Funding
		if funding == RoutedFundingAuto {
			if cryptoOnly {
				funding = RoutedFundingPrepaid
			} else {
				var err error
				funding, err = selectAutoFundingTx(ctx, conn, in.AccountID, day, bound, in.Now)
				switch {
				case errors.Is(err, errAutoAllowanceExhausted):
					return ErrMediaAllowanceExhausted
				case errors.Is(err, errAutoBillingUnsupported):
					return ErrMediaBillingUnsupported
				case err != nil:
					return err
				}
			}
		}

		var ka keyAdmission
		switch funding {
		case RoutedFundingPrepaid:
			known, err := prepaidKnownTx(ctx, conn, in.AccountID)
			if err != nil {
				return err
			}
			if !known {
				if cryptoOnly {
					return ErrMediaCryptoFundingRequired
				}
				return ErrMediaBillingUnsupported
			}
			bal, err := prepaidBalance(ctx, conn, in.AccountID)
			if err != nil {
				return err
			}
			if cryptoOnly {
				if bal.StripeBlocked() {
					return ErrMediaInsufficientPrepaid
				}
				remaining, attr, err := ensureCryptoHeadroomRowTx(ctx, conn, in.AccountID, 0, 0, true)
				if err != nil {
					return err
				}
				cryptoPaid, alreadyAttribs := attr.cryptoPaid, attr.alreadyAttribs
				reservedCryptoOnly, err := reservedCryptoOnlyHoldsTx(ctx, conn, in.AccountID)
				if err != nil {
					return err
				}
				cryptoRemaining := max(min(remaining, max(cryptoPaid-alreadyAttribs, 0))-reservedCryptoOnly, 0)
				if cryptoRemaining < bound {
					if cryptoPaid == 0 || bal.Available() >= bound {
						return ErrMediaCryptoFundingRequired
					}
					return ErrMediaInsufficientPrepaid
				}
				if bal.USDCAvailable() < bound {
					if bal.Available() >= bound {
						return ErrMediaCryptoFundingRequired
					}
					return ErrMediaInsufficientPrepaid
				}
				if ka, err = s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, price.Model, in.Now); err != nil {
					return err
				}
			} else {
				if bal.Available() <= 0 || bound > bal.Available() {
					return ErrMediaInsufficientPrepaid
				}
				if ka, err = s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, price.Model, in.Now); err != nil {
					return err
				}
				if err := upsertPromoHoldTx(ctx, conn, in.AccountID, in.RequestID, "media", min(bound, bal.PromoAvailable()), true, in.Now); err != nil {
					return err
				}
			}
		case RoutedFundingAllowance:
			granted, spent, held, err := allowanceBalanceTx(ctx, conn, in.AccountID, day, in.Now)
			if err != nil {
				return err
			}
			if granted <= 0 || bound > remainingAllowance(granted, spent, held) {
				return ErrMediaAllowanceExhausted
			}
		}

		compatContract := int64(billingCompatContractMediaBilling)
		if cryptoOnly {
			compatContract = billingCompatContractCryptoOnlyMedia
		}
		if config.IsMediaAudioKind(price.Kind) {
			compatContract = billingCompatContractVoiceMedia
		}
		if err := recordBillingCompatFloorExec(ctx, conn, compatContract); err != nil {
			return fmt.Errorf("media billing: compat floor: %w", err)
		}
		cryptoOnlyInt := 0
		if cryptoOnly {
			cryptoOnlyInt = 1
		}
		createdAt := in.Now.UTC().Format(time.RFC3339Nano)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO media_holds (
    hold_id, account_id, request_id, model, kind, size, quality, tier_max_duration_seconds,
    funding, day, max_units, unit_credits, bound_credits, rate_card_sha256, key_id, crypto_only, status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?)`,
			holdID, in.AccountID, in.RequestID, price.Model, price.Kind, price.Size, price.Quality, price.MaxDuration,
			funding, day, in.Units, price.UnitCredits, bound, card.Digest(), in.KeyID, cryptoOnlyInt, createdAt); err != nil {
			return fmt.Errorf("media billing: insert hold: %w", err)
		}
		// SPEC-052-R006: a no-op unless a prepaid admission prepared a key.
		if err := finishKeyAdmissionTx(ctx, conn, &ka, in.Now); err != nil {
			return err
		}
		alertEnqueued = alertEnqueued || ka.alertEnqueued
		out = MediaHold{
			HoldID:                 holdID,
			AccountID:              in.AccountID,
			RequestID:              in.RequestID,
			Model:                  price.Model,
			Kind:                   price.Kind,
			Size:                   price.Size,
			Quality:                price.Quality,
			TierMaxDurationSeconds: price.MaxDuration,
			Funding:                funding,
			Day:                    day,
			MaxUnits:               in.Units,
			UnitCredits:            price.UnitCredits,
			BoundCredits:           bound,
			RateCardSHA256:         card.Digest(),
			KeyID:                  in.KeyID,
			CryptoOnly:             cryptoOnly,
			Status:                 "active",
			CreatedAt:              createdAt,
		}
		out.setReapAfter()
		return nil
	})
	if err == nil && alertEnqueued {
		s.notifyKeySpendAlert()
	}
	s.alertOnKeyBudgetReached(ctx, err, in.AccountID, in.KeyID, in.Now)
	return out, err
}

// CloseMediaHold settles an active media hold and appends its
// media_billing_charges line item in one BEGIN IMMEDIATE transaction. A
// succeeded job is charged its delivered units (clamped to the held units)
// at the frozen unit price; any other outcome charges zero and releases the
// whole hold. Closing a hold again returns the stored line item unchanged.
func (s *Store) CloseMediaHold(ctx context.Context, in MediaCloseInput) (MediaCharge, error) {
	in.HoldID = strings.TrimSpace(in.HoldID)
	in.Outcome = strings.TrimSpace(in.Outcome)
	if in.HoldID == "" {
		return MediaCharge{}, ErrMediaInvalid
	}
	switch in.Outcome {
	case MediaOutcomeSucceeded, MediaOutcomeFailed, MediaOutcomeCancelled, MediaOutcomeTimedOut:
	default:
		return MediaCharge{}, fmt.Errorf("%w: outcome must be succeeded, failed, cancelled, or timed_out", ErrMediaInvalid)
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}

	var out MediaCharge
	var alertEnqueued bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		hold, found, err := scanMediaHoldWhere(ctx, conn, `hold_id = ?`, in.HoldID)
		if err != nil {
			return err
		}
		if !found {
			return ErrMediaHoldNotFound
		}
		if existing, has, err := scanMediaChargeWhere(ctx, conn, `hold_id = ?`, in.HoldID); err != nil {
			return err
		} else if has {
			// Same outcome and billed units: an idempotent retry. Anything
			// else (e.g. succeeded after the reaper refunded the job) must
			// not look like success to the caller.
			billed, _, _, err := mediaSettlement(in.Outcome, in.DeliveredUnits, hold.MaxUnits, hold.UnitCredits, hold.BoundCredits)
			if err != nil {
				return err
			}
			if existing.Outcome != in.Outcome || existing.BilledUnits != billed {
				return fmt.Errorf("%w: hold %q was closed as %s with %d units billed", ErrMediaHoldSettled, in.HoldID, existing.Outcome, existing.BilledUnits)
			}
			out = existing
			return nil
		}
		if hold.Status != "active" {
			return fmt.Errorf("%w: hold %q is %q without charge", ErrMediaHoldConflict, in.HoldID, hold.Status)
		}

		billed, gross, refunded, err := mediaSettlement(in.Outcome, in.DeliveredUnits, hold.MaxUnits, hold.UnitCredits, hold.BoundCredits)
		if err != nil {
			return err
		}
		chargedAt := in.Now.UTC().Format(time.RFC3339Nano)
		res, err := conn.ExecContext(ctx, `
INSERT INTO media_billing_charges (
    hold_id, request_id, account_id, model, kind, size, quality, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
    provider_share_bps, provider_credits, operator_credits, outcome, charged_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)`,
			hold.HoldID, hold.RequestID, hold.AccountID, hold.Model, hold.Kind, hold.Size, hold.Quality, hold.Funding, hold.Day,
			hold.MaxUnits, billed, hold.UnitCredits, hold.BoundCredits, gross, refunded,
			gross, in.Outcome, chargedAt)
		if err != nil {
			return fmt.Errorf("media billing: insert charge: %w", err)
		}
		chargeID, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("media billing: charge id: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE media_holds SET status = 'closed', closed_at = ? WHERE hold_id = ? AND status = 'active'`, chargedAt, hold.HoldID); err != nil {
			return fmt.Errorf("media billing: close hold: %w", err)
		}
		if hold.Funding == RoutedFundingPrepaid {
			// Promo is spent before USDC; a zero charge releases both.
			_, usdcCharge, err := settlePromoHoldTx(ctx, conn, hold.AccountID, hold.RequestID, "media", gross, in.Now)
			if err != nil {
				return err
			}
			if usdcCharge > 0 {
				if _, err := debitCryptoHeadroomTx(ctx, conn, hold.AccountID, usdcCharge); err != nil {
					return err
				}
			}
			_, enqueued, err := syncRequestKeyTx(ctx, conn, hold.AccountID, hold.RequestID, in.Now)
			if err != nil {
				return err
			}
			alertEnqueued = alertEnqueued || enqueued
		}
		out = MediaCharge{
			ChargeID:        chargeID,
			HoldID:          hold.HoldID,
			RequestID:       hold.RequestID,
			AccountID:       hold.AccountID,
			Model:           hold.Model,
			Kind:            hold.Kind,
			Size:            hold.Size,
			Quality:         hold.Quality,
			Funding:         hold.Funding,
			Day:             hold.Day,
			HeldUnits:       hold.MaxUnits,
			BilledUnits:     billed,
			UnitCredits:     hold.UnitCredits,
			BoundCredits:    hold.BoundCredits,
			GrossCredits:    gross,
			RefundedCredits: refunded,
			ProviderCredits: 0,
			OperatorCredits: gross,
			Outcome:         in.Outcome,
			ChargedAt:       chargedAt,
		}
		return nil
	})
	if err == nil && alertEnqueued {
		s.notifyKeySpendAlert()
	}
	return out, err
}

// ReapStaleMediaHolds refunds up to limit active media holds older than
// olderThan as timed_out, so a job the gateway never closed cannot strand
// the buyer's funds. The gateway's own job timeout (#66) is shorter; this is
// the backstop.
func (s *Store) ReapStaleMediaHolds(ctx context.Context, olderThan time.Duration, limit int, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 100
	}
	cutoff := now.UTC().Add(-olderThan).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `SELECT hold_id FROM media_holds WHERE status = 'active' AND created_at < ? ORDER BY created_at ASC LIMIT ?`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("media billing: list stale holds: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("media billing: scan stale hold: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("media billing: stale hold rows: %w", err)
	}
	_ = rows.Close()
	closed := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return closed, ctx.Err()
		}
		if _, err := s.CloseMediaHold(ctx, MediaCloseInput{HoldID: id, Outcome: MediaOutcomeTimedOut, Now: now}); err != nil {
			if errors.Is(err, ErrMediaHoldNotFound) || errors.Is(err, ErrMediaHoldConflict) || errors.Is(err, ErrMediaHoldSettled) {
				continue
			}
			return closed, err
		}
		closed++
	}
	return closed, nil
}

// MaxMediaChargePage bounds one ListMediaCharges page.
const MaxMediaChargePage = 200

// ListMediaCharges returns an account's media-generation line items, newest
// first. beforeChargeID > 0 pages past an earlier result.
func (s *Store) ListMediaCharges(ctx context.Context, accountID string, beforeChargeID int64, limit int) ([]MediaCharge, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, ErrMediaInvalid
	}
	// One row past a full page lets a caller tell whether more exist.
	if limit <= 0 || limit > MaxMediaChargePage+1 {
		return nil, fmt.Errorf("%w: limit must be in [1, %d]", ErrMediaInvalid, MaxMediaChargePage+1)
	}
	if beforeChargeID <= 0 {
		beforeChargeID = 1<<63 - 1
	}
	rows, err := s.reader().QueryContext(ctx, `SELECT `+mediaChargeColumns+` FROM media_billing_charges
 WHERE account_id = ? AND charge_id < ? ORDER BY charge_id DESC LIMIT ?`, accountID, beforeChargeID, limit)
	if err != nil {
		return nil, fmt.Errorf("media billing: list charges: %w", err)
	}
	defer rows.Close()
	out := []MediaCharge{}
	for rows.Next() {
		c, err := scanMediaCharge(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("media billing: scan charge: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LookupMediaBillingCharge fetches a media line item by buyer request_id.
func (s *Store) LookupMediaBillingCharge(ctx context.Context, requestID string) (MediaCharge, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return MediaCharge{}, false, nil
	}
	return scanMediaChargeWhere(ctx, s.reader(), `request_id = ?`, requestID)
}

func (s *Store) lookupMediaBuyerReceipt(ctx context.Context, accountID, requestID string, operator bool) (BuyerReceiptView, int, error) {
	charge, found, err := s.LookupMediaBillingCharge(ctx, requestID)
	if err != nil {
		return BuyerReceiptView{}, 0, err
	}
	if !found {
		return BuyerReceiptView{}, http.StatusNotFound, nil
	}
	if !operator && charge.AccountID != accountID {
		return BuyerReceiptView{}, http.StatusForbidden, nil
	}
	return BuyerReceiptView{
		SchemaVersion:             buyerReceiptViewSchema,
		RequestID:                 requestID,
		Surface:                   "metadata",
		Receipt:                   "none",
		PendingQuarantinedVisible: true,
		Attempts: []BuyerReceiptAttemptView{{
			AttemptN:          0,
			SettlementOutcome: "gateway_metered",
			ReceiptResult:     "none",
			SettlementSource:  "gateway_metered",
			Closed:            true,
			TerminalState:     charge.Outcome,
			ModelID:           charge.Model,
		}},
	}, http.StatusOK, nil
}

const mediaHoldColumns = `hold_id, account_id, request_id, model, kind, size, quality, tier_max_duration_seconds,
       funding, day, max_units, unit_credits, bound_credits, rate_card_sha256, key_id, crypto_only, status, created_at, closed_at`

func scanMediaHoldWhere(ctx context.Context, q allowanceDB, clause, arg string) (MediaHold, bool, error) {
	var h MediaHold
	var cryptoOnlyInt int
	var closed sql.NullString
	err := q.QueryRowContext(ctx, `SELECT `+mediaHoldColumns+` FROM media_holds WHERE `+clause, arg).Scan(
		&h.HoldID, &h.AccountID, &h.RequestID, &h.Model, &h.Kind, &h.Size, &h.Quality, &h.TierMaxDurationSeconds,
		&h.Funding, &h.Day, &h.MaxUnits, &h.UnitCredits, &h.BoundCredits, &h.RateCardSHA256, &h.KeyID, &cryptoOnlyInt, &h.Status, &h.CreatedAt, &closed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaHold{}, false, nil
	}
	if err != nil {
		return MediaHold{}, false, fmt.Errorf("media billing: scan hold: %w", err)
	}
	h.CryptoOnly = cryptoOnlyInt != 0
	h.ClosedAt = closed.String
	h.setReapAfter()
	return h, true, nil
}

const mediaChargeColumns = `charge_id, hold_id, request_id, account_id, model, kind, size, quality, funding, day,
       held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
       provider_credits, operator_credits, outcome, charged_at`

func scanMediaCharge(scan func(...any) error) (MediaCharge, error) {
	var c MediaCharge
	err := scan(&c.ChargeID, &c.HoldID, &c.RequestID, &c.AccountID, &c.Model, &c.Kind, &c.Size, &c.Quality, &c.Funding, &c.Day,
		&c.HeldUnits, &c.BilledUnits, &c.UnitCredits, &c.BoundCredits, &c.GrossCredits, &c.RefundedCredits,
		&c.ProviderCredits, &c.OperatorCredits, &c.Outcome, &c.ChargedAt)
	return c, err
}

func scanMediaChargeWhere(ctx context.Context, q allowanceDB, clause, arg string) (MediaCharge, bool, error) {
	c, err := scanMediaCharge(q.QueryRowContext(ctx, `SELECT `+mediaChargeColumns+` FROM media_billing_charges WHERE `+clause, arg).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaCharge{}, false, nil
	}
	if err != nil {
		return MediaCharge{}, false, fmt.Errorf("media billing: scan charge: %w", err)
	}
	return c, true, nil
}
