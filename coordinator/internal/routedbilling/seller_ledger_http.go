package routedbilling

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// SellerLedgerPrefix is the internal Coordinator prefix for seller ledger S2S routes.
const SellerLedgerPrefix = "/internal/seller-ledger/"

// SellerLedgerStore is implemented by *billing.Store (Gateway-authenticated internal S2S only).
type SellerLedgerStore interface {
	BindSellerPayoutWallet(ctx context.Context, sellerAccountID, rawPayoutAddress string, now time.Time) (billing.SellerPayoutWallet, error)
	GetSellerEarningsSummary(ctx context.Context, sellerAccountID string, limit int, now time.Time) (billing.SellerEarningsSummary, error)
	GetSellerPayout(ctx context.Context, sellerAccountID, payoutID string) (billing.SellerPayout, error)
	ListSellerPayouts(ctx context.Context, sellerAccountID string, limit int) ([]billing.SellerPayout, error)
	RequestSellerPayout(ctx context.Context, in billing.SellerPayoutRequest) (billing.SellerPayout, error)
	MarkSellerPayoutSubmitted(ctx context.Context, payoutID, txHash string, txNonce int64, now time.Time) (billing.SellerPayout, error)
	FailSellerPayoutAndRelease(ctx context.Context, payoutID, reason string, now time.Time) (billing.SellerPayout, error)
	MarkSellerPayoutPaid(ctx context.Context, payoutID, expectedFrom, txHash string, now time.Time, verifier billing.BaseTransferVerifier) (billing.SellerPayout, error)
	ConvertSellerCredits(ctx context.Context, sellerAccountID, idempotencyKey string, amountCredits int64, now time.Time) (billing.SellerCreditConversion, error)
}

// HoldSellerStore records the seller of a routed hold (SPEC-005 Appendix
// H.3); implemented by *billing.Store.
type HoldSellerStore interface {
	BindRoutedHoldSeller(ctx context.Context, in billing.RoutedHoldSellerInput) (billing.RoutedHoldSeller, error)
}

type holdSellerRequest struct {
	HoldID              string `json:"hold_id"`
	SupplierOfferID     string `json:"supplier_offer_id"`
	SellerAccountID     string `json:"seller_account_id"`
	SellerPayoutAddress string `json:"seller_payout_address,omitempty"`
}

type sellerWalletBindRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address"`
}

type sellerSummaryRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	Limit           int    `json:"limit,omitempty"`
}

type sellerWithdrawRequest struct {
	SellerAccountID       string `json:"seller_account_id"`
	ExpectedPayoutAddress string `json:"expected_payout_address,omitempty"`
	AmountCredits         int64  `json:"amount_credits,omitempty"`
	Mode                  string `json:"mode,omitempty"`
}

type sellerPayoutTxRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	PayoutID        string `json:"payout_id"`
	TxHash          string `json:"tx_hash"`
	TxNonce         *int64 `json:"tx_nonce"`
}

type sellerConvertCreditsRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	IdempotencyKey  string `json:"idempotency_key"`
	AmountCredits   int64  `json:"amount_credits,omitempty"`
}

type sellerPayoutFailRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	PayoutID        string `json:"payout_id"`
	Reason          string `json:"reason,omitempty"`
}

func serveSellerJSON[T any](s *Service, w http.ResponseWriter, r *http.Request, fn func(T) (any, error)) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "POST required")
		return
	}
	var req T
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	v, err := fn(req)
	if err != nil {
		s.writeSellerLedgerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) utcNow() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now().UTC()
}

func (s *Service) serveSellerLedger(w http.ResponseWriter, r *http.Request) {
	sl, ok := s.store.(SellerLedgerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "seller_ledger_unavailable", "Seller ledger unavailable")
		return
	}
	now := s.utcNow()
	if strings.TrimPrefix(r.URL.Path, SellerLedgerPrefix) == "hold-seller" {
		s.serveHoldSeller(w, r, now)
		return
	}
	requireOwned := func(sa, pid string) error {
		_, err := sl.GetSellerPayout(r.Context(), sa, pid)
		return err
	}
	switch strings.TrimPrefix(r.URL.Path, SellerLedgerPrefix) {
	case "wallet":
		serveSellerJSON(s, w, r, func(q sellerWalletBindRequest) (any, error) {
			return sl.BindSellerPayoutWallet(r.Context(), q.SellerAccountID, q.PayoutAddress, now)
		})
	case "summary":
		serveSellerJSON(s, w, r, func(q sellerSummaryRequest) (any, error) {
			return sl.GetSellerEarningsSummary(r.Context(), q.SellerAccountID, q.Limit, now)
		})
	case "payouts":
		serveSellerJSON(s, w, r, func(q sellerSummaryRequest) (any, error) {
			payouts, err := sl.ListSellerPayouts(r.Context(), q.SellerAccountID, q.Limit)
			return map[string]any{"payouts": payouts}, err
		})
	case "convert-credits":
		serveSellerJSON(s, w, r, func(q sellerConvertCreditsRequest) (any, error) {
			return sl.ConvertSellerCredits(r.Context(), q.SellerAccountID, q.IdempotencyKey, q.AmountCredits, now)
		})
	case "payouts/withdraw":
		serveSellerJSON(s, w, r, func(q sellerWithdrawRequest) (any, error) {
			return sl.RequestSellerPayout(r.Context(), billing.SellerPayoutRequest{
				SellerAccountID: q.SellerAccountID, ExpectedPayoutAddress: q.ExpectedPayoutAddress,
				TreasuryAddress: s.cfg.SellerTreasuryAddress, AmountCredits: q.AmountCredits,
				Mode: q.Mode, Verifier: s.cfg.SellerTransferVerifier, Limits: s.cfg.SellerPayoutLimits, Now: now,
			})
		})
	case "payouts/submit":
		serveSellerJSON(s, w, r, func(q sellerPayoutTxRequest) (any, error) {
			if q.TxNonce == nil || *q.TxNonce < 0 {
				return nil, billing.ErrSellerLedgerInvalid
			}
			// Sponsored rows carry treasury nonces: only the in-process worker stamps them.
			if p, err := sl.GetSellerPayout(r.Context(), q.SellerAccountID, q.PayoutID); err != nil {
				return nil, err
			} else if p.Mode == "sponsored" {
				return nil, billing.ErrSellerPayoutStateInvalid
			}
			return sl.MarkSellerPayoutSubmitted(r.Context(), q.PayoutID, q.TxHash, *q.TxNonce, now)
		})
	case "payouts/fail":
		serveSellerJSON(s, w, r, func(q sellerPayoutFailRequest) (any, error) {
			if err := requireOwned(q.SellerAccountID, q.PayoutID); err != nil {
				return nil, err
			}
			return sl.FailSellerPayoutAndRelease(r.Context(), q.PayoutID, q.Reason, now)
		})
	case "payouts/confirm":
		serveSellerJSON(s, w, r, func(q sellerPayoutTxRequest) (any, error) {
			if err := requireOwned(q.SellerAccountID, q.PayoutID); err != nil {
				return nil, err
			}
			return sl.MarkSellerPayoutPaid(r.Context(), q.PayoutID, s.cfg.SellerTreasuryAddress, q.TxHash, now, s.cfg.SellerTransferVerifier)
		})
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

// serveHoldSeller records who is paid for a routed hold before its close
// (SPEC-005 Appendix H.3). It takes the seller-ledger credential, so the
// general gateway token alone cannot choose the seller of a hold.
func (s *Service) serveHoldSeller(w http.ResponseWriter, r *http.Request, now time.Time) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	store, ok := s.store.(HoldSellerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
		return
	}
	var req holdSellerRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	rec, err := store.BindRoutedHoldSeller(r.Context(), billing.RoutedHoldSellerInput{
		HoldID:          req.HoldID,
		SupplierOfferID: req.SupplierOfferID,
		SellerAccountID: req.SellerAccountID,
		PayoutAddress:   req.SellerPayoutAddress,
		Now:             now,
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrRoutedSellerMismatch):
			s.logSellerMismatch(err, "hold-seller")
			s.countSellerBinding(SellerBindingMismatch)
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_seller_mismatch", "A different seller is already recorded on the hold")
		case errors.Is(err, billing.ErrRoutedHoldNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "routed_hold_not_found", "Routed hold not found")
		case errors.Is(err, billing.ErrRoutedHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "routed_hold_conflict", "Routed hold is closed")
		case errors.Is(err, billing.ErrRoutedInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("hold_id", cutLogValue(req.HoldID)).Msg("routed hold seller record failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Routed billing unavailable")
		}
		return
	}
	s.countSellerBinding(SellerBindingRecorded)
	writeJSON(w, http.StatusOK, rec)
}

const sellerErrInvalid, sellerErrRate, sellerErrSrv = "invalid_request_error", "rate_limit_error", "server_error"

var sellerLedgerErrs = []struct {
	target         error
	st             int
	typ, code, msg string
}{
	{billing.ErrSellerLedgerInvalid, 400, sellerErrInvalid, "seller_ledger_invalid", ""},
	{billing.ErrSellerPayoutWalletRequired, 412, sellerErrInvalid, "seller_payout_wallet_required", "Bind wallet"},
	{billing.ErrSellerPayoutWalletMismatch, 409, sellerErrInvalid, "seller_payout_wallet_mismatch", "Wallet mismatch"},
	{billing.ErrSellerPayoutSelfDealing, 409, sellerErrInvalid, "seller_payout_self_dealing", "Self-dealing wallet"},
	{billing.ErrSellerPayoutWalletLocked, 409, sellerErrInvalid, "seller_payout_wallet_locked", "Payout wallet already bound"},
	{billing.ErrSellerPayoutMinimumNotMet, 400, sellerErrInvalid, "seller_payout_minimum_not_met", "Min payout $1.00"},
	{billing.ErrSellerPayoutInsufficientAvailable, 409, sellerErrInvalid, "seller_payout_insufficient_available", "Insufficient balance"},
	{billing.ErrSellerPayoutAlreadyInFlight, 409, sellerErrInvalid, "seller_payout_already_in_flight", "Payout in flight"},
	{billing.ErrSellerPayoutVelocityExceeded, 429, sellerErrRate, "seller_payout_velocity_exceeded", "Velocity limit"},
	{billing.ErrSellerPayoutNotFound, 404, sellerErrInvalid, "seller_payout_not_found", "Payout not found"},
	{billing.ErrSellerPayoutStateInvalid, 409, sellerErrInvalid, "seller_payout_state_invalid", "Invalid state"},
	{billing.ErrSellerPayoutDuplicateTxHash, 409, sellerErrInvalid, "seller_payout_duplicate_tx_hash", "Duplicate tx"},
	{billing.ErrSellerPayoutDuplicateNonce, 409, sellerErrInvalid, "seller_payout_duplicate_nonce", "Duplicate nonce"},
	{billing.ErrSellerLedgerInvariant, 500, sellerErrSrv, "seller_ledger_invariant", "Invariant violation"},
	{billing.ErrSellerTransferVerifierUnavailable, 503, sellerErrSrv, "seller_transfer_verifier_unavailable", "Verifier unavailable"},
	{billing.ErrSellerAccountsUnavailable, 503, sellerErrSrv, "seller_accounts_unavailable", "Seller accounts unavailable"},
	{billing.ErrSellerTransferVerificationFailed, 422, sellerErrInvalid, "seller_transfer_verification_failed", "Verification failed"},
	{billing.ErrSellerTrackInvalid, 400, sellerErrInvalid, "seller_track_invalid", "Track must be partner or open"},
	{billing.ErrSellerFrozen, 423, sellerErrInvalid, "seller_frozen", "Seller is frozen"},
	{billing.ErrSellerVoidCaseConflict, 409, sellerErrInvalid, "seller_void_case_conflict", "case_id belongs to another seller"},
	{billing.ErrSellerFreezeOperatorOnly, 403, "permission_error", "seller_freeze_operator_only", "Only an operator freezes a partner seller"},
	{billing.ErrSellerCreditConvertRequiresConsole, 403, "permission_error", "seller_credit_convert_requires_console_account", "Sign in with a Malibu Console account to convert earnings into API credits"},
	{billing.ErrSellerCreditConvertMinimumNotMet, 400, sellerErrInvalid, "seller_credit_convert_minimum_not_met", "Min credit conversion $0.01"},
	{billing.ErrSellerCreditConvertIdempotencyConflict, 409, sellerErrInvalid, "seller_credit_convert_idempotency_conflict", "Idempotency key already used with a different amount"},
}

func (s *Service) writeSellerLedgerError(w http.ResponseWriter, err error) {
	for _, m := range sellerLedgerErrs {
		if errors.Is(err, m.target) {
			msg := m.msg
			if msg == "" {
				msg = err.Error()
			}
			writeError(w, m.st, m.typ, m.code, msg)
			return
		}
	}
	s.cfg.Logger.Error().Err(err).Msg("seller ledger internal error")
	writeError(w, 503, sellerErrSrv, "seller_ledger_unavailable", "Seller ledger unavailable")
}

// SellerAccountStore is the SPEC-005 Appendix H.1 track and level surface,
// implemented by *billing.Store.
type SellerAccountStore interface {
	ListSellerAccountSnapshots(ctx context.Context) ([]billing.SellerAccountSnapshot, error)
	SellerLedgerPublicConfig(ctx context.Context) (billing.SellerLedgerPublicConfig, error)
	SetSellerTrack(ctx context.Context, in billing.SellerTrackChange, now time.Time) (billing.SellerAccount, error)
	FreezeSeller(ctx context.Context, in billing.SellerFreeze, allowPartner bool, now time.Time) (billing.SellerAccount, error)
	UnfreezeSeller(ctx context.Context, in billing.SellerUnfreeze, now time.Time) (billing.SellerAccount, error)
	VoidSellerEarnings(ctx context.Context, in billing.SellerVoidRequest, now time.Time) (billing.SellerVoid, error)
}

type sellerTrackRequest struct {
	SellerAccountID     string `json:"seller_account_id"`
	Track               string `json:"track"`
	PayoutCap24hCredits *int64 `json:"payout_cap_24h_credits,omitempty"`
	Reason              string `json:"reason"`
}

// sellerAccountsHandler applies sellerLedgerRouteAuth in front of the
// routed billing service.
type sellerAccountsHandler struct {
	svc         *Service
	operatorKey string
}

// WithSellerAccounts wraps svc with the SPEC-005 Appendix H.1 routes.
// operatorKey is auth.operator_key; empty, or equal to the Gateway service
// token, leaves the operator-only routes refusing every caller.
func WithSellerAccounts(svc *Service, operatorKey string) http.Handler {
	return sellerAccountsHandler{svc: svc, operatorKey: strings.TrimSpace(operatorKey)}
}

// operatorKeyIsGatewayToken reports whether the operator key equals one of
// the gateway credentials or the general service token; the operator-only
// routes then refuse every caller.
func (h sellerAccountsHandler) operatorKeyIsGatewayToken(creds auth.GatewayRouteCredentials) bool {
	for _, token := range append([]string{h.svc.cfg.GatewayServiceToken, creds.RolloutToken}, creds.Tokens...) {
		if t := strings.TrimSpace(token); t != "" && t == h.operatorKey {
			return true
		}
	}
	return false
}

// sellerLedgerRouteAuth classes every sub-path of SellerLedgerPrefix; an
// unlisted one is 404, so a new route is unreachable until classed here.
var sellerLedgerRouteAuth = map[string]string{
	"wallet": "gateway", "summary": "gateway", "payouts": "gateway",
	"convert-credits":  "gateway",
	"hold-seller":      "gateway", // seller of a routed hold (Appendix H.3)
	"payouts/withdraw": "gateway", "payouts/submit": "gateway",
	"payouts/fail": "gateway", "payouts/confirm": "gateway",
	"accounts": "gateway_read", "config": "gateway_read",
	"track": "operator", "unfreeze": "operator", "void": "operator",
	"freeze": "gateway_or_operator", // Gateway: open sellers only (stolen-key report)
}

type sellerFreezeRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	CaseID          string `json:"case_id"`
	Reason          string `json:"reason"`
}

type sellerUnfreezeRequest struct {
	SellerAccountID   string `json:"seller_account_id"`
	CaseID            string `json:"case_id"`
	RestoreTrustLevel bool   `json:"restore_trust_level,omitempty"`
}

type sellerVoidRequest struct {
	SellerAccountID string `json:"seller_account_id"`
	CaseID          string `json:"case_id"`
	OfferID         string `json:"offer_id,omitempty"`
	Reason          string `json:"reason"`
}

func (h sellerAccountsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, SellerLedgerPrefix) {
		h.svc.ServeHTTP(w, r)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, SellerLedgerPrefix)
	class, known := sellerLedgerRouteAuth[sub]
	if class == "gateway" {
		h.svc.ServeHTTP(w, r)
		return
	}
	creds := h.svc.sellerLedgerCredentials()
	isGw := creds.Authorized(r.Header)
	isOp := h.operatorKey != "" && !h.operatorKeyIsGatewayToken(creds) && auth.OperatorOnlyBearerMatches(r.Header, h.operatorKey)
	ok := isGw
	switch {
	case !known:
		if isGw {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
			return
		}
	case class == "operator":
		ok = isOp
	case class == "gateway_or_operator":
		ok = isOp || isGw
	}
	if !known || !ok {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	as, okStore := h.svc.store.(SellerAccountStore)
	if !okStore {
		writeError(w, http.StatusServiceUnavailable, "server_error", "seller_ledger_unavailable", "Seller ledger unavailable")
		return
	}
	now := h.svc.utcNow()
	switch sub {
	case "track":
		serveSellerJSON(h.svc, w, r, func(q sellerTrackRequest) (any, error) {
			return as.SetSellerTrack(r.Context(), billing.SellerTrackChange{SellerAccountID: q.SellerAccountID, Track: q.Track, PayoutCap24hCredits: q.PayoutCap24hCredits, Reason: q.Reason}, now)
		})
		return
	case "freeze":
		actor := billing.SellerActorGateway
		if isOp {
			actor = billing.SellerActorOperator
		}
		serveSellerJSON(h.svc, w, r, func(q sellerFreezeRequest) (any, error) {
			return as.FreezeSeller(r.Context(), billing.SellerFreeze{SellerAccountID: q.SellerAccountID, CaseID: q.CaseID, Reason: q.Reason, Actor: actor}, isOp, now)
		})
		return
	case "unfreeze":
		serveSellerJSON(h.svc, w, r, func(q sellerUnfreezeRequest) (any, error) {
			return as.UnfreezeSeller(r.Context(), billing.SellerUnfreeze{SellerAccountID: q.SellerAccountID, CaseID: q.CaseID, RestoreTrustLevel: q.RestoreTrustLevel}, now)
		})
		return
	case "void":
		serveSellerJSON(h.svc, w, r, func(q sellerVoidRequest) (any, error) {
			return as.VoidSellerEarnings(r.Context(), billing.SellerVoidRequest{SellerAccountID: q.SellerAccountID, CaseID: q.CaseID, OfferID: q.OfferID, Reason: q.Reason}, now)
		})
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "GET required")
		return
	}
	var v any
	var err error
	if sub == "config" {
		v, err = as.SellerLedgerPublicConfig(r.Context())
	} else {
		var accts []billing.SellerAccountSnapshot
		accts, err = as.ListSellerAccountSnapshots(r.Context())
		v = map[string]any{"accounts": accts}
	}
	if err != nil {
		h.svc.writeSellerLedgerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
