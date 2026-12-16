package sellermarket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// LedgerClient is the Gateway's S2S client for Coordinator
// /internal/seller-ledger/* (SPEC-005 Appendix H), the sole owner of seller
// balances, payout wallets and payouts. It sends only the Gateway-derived
// seller_account_id.
const (
	LedgerPathWallet         = "/internal/seller-ledger/wallet"
	LedgerPathSummary        = "/internal/seller-ledger/summary"
	LedgerPathPayouts        = "/internal/seller-ledger/payouts"
	LedgerPathWithdraw       = "/internal/seller-ledger/payouts/withdraw"
	LedgerPathConvertCredits = "/internal/seller-ledger/convert-credits"
	LedgerPathAccounts       = "/internal/seller-ledger/accounts"
	LedgerPathConfig         = "/internal/seller-ledger/config"
	LedgerPathFreeze         = "/internal/seller-ledger/freeze"

	DefaultLedgerTimeout = 10 * time.Second
	MaxLedgerListLimit   = 200

	maxLedgerResponseBytes = 1 << 20
	// maxLedgerAccountsBytes bounds GET accounts (about 90 bytes a seller).
	maxLedgerAccountsBytes = 16 << 20
)

// Seller tracks and trust levels (SPEC-056-R007, SPEC-005 Appendix H.1).
const (
	SellerTrackPartner     = "partner"
	SellerTrackOpen        = "open"
	SellerLevelNew         = "new"
	SellerLevelEstablished = "established"
	SellerLevelTrusted     = "trusted"
)

// LedgerAccount mirrors the Coordinator SellerAccountSnapshot. A seller the
// ledger does not list is open at level new.
type LedgerAccount struct {
	SellerAccountID string  `json:"seller_account_id"`
	Track           string  `json:"track"`
	TrustLevel      *string `json:"trust_level"`
	Frozen          bool    `json:"frozen"`
}

// Level is the account's trust level; a partner has none ("").
func (a LedgerAccount) Level() string {
	if a.Track == SellerTrackPartner {
		return ""
	}
	if a.TrustLevel == nil {
		return SellerLevelNew
	}
	return *a.TrustLevel
}

// LedgerLevelValues is one value per open-track trust level.
type LedgerLevelValues struct {
	New         int64 `json:"new"`
	Established int64 `json:"established"`
	Trusted     int64 `json:"trusted"`
}

// LedgerConfig mirrors GET /internal/seller-ledger/config.
type LedgerConfig struct {
	HoldHours           LedgerLevelValues `json:"hold_hours"`
	PayoutCap24hCredits LedgerLevelValues `json:"payout_cap_24h_credits"`
}

// LedgerWallet mirrors the Coordinator SellerPayoutWallet.
type LedgerWallet struct {
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address"`
	UpdatedAtUTC    string `json:"updated_at_utc"`
}

// LedgerEarning mirrors the Coordinator SellerEarning.
type LedgerEarning struct {
	EarningID       int64  `json:"earning_id"`
	OfferID         string `json:"offer_id"`
	SellerAccountID string `json:"seller_account_id"`
	AmountCredits   int64  `json:"amount_credits"`
	Matured         bool   `json:"matured"`
	CreatedAtUTC    string `json:"created_at_utc"`
	MatureAtUTC     string `json:"mature_at_utc"`
}

// LedgerSummary mirrors the Coordinator SellerEarningsSummary.
type LedgerSummary struct {
	SellerAccountID  string          `json:"seller_account_id"`
	Wallet           *LedgerWallet   `json:"wallet,omitempty"`
	PendingCredits   int64           `json:"pending_credits"`
	AvailableCredits int64           `json:"available_credits"`
	TotalEarned      int64           `json:"total_earned_credits"`
	InFlightCredits  int64           `json:"in_flight_credits"`
	PaidCredits      int64           `json:"paid_credits"`
	ConvertedCredits int64           `json:"converted_credits"`
	MinPayoutCredits int64           `json:"min_payout_credits"`
	HoldWindowHours  int             `json:"hold_window_hours"`
	RecentEarnings   []LedgerEarning `json:"recent_earnings"`
	VoidedCredits    int64           `json:"voided_credits"`
	NextMatureAtUTC  *string         `json:"next_mature_at_utc"`
	Track            string          `json:"track"`
	TrustLevel       *string         `json:"trust_level"`
	// Frozen is safe to show the seller; the Coordinator's free-text
	// frozen_reason is operator-only and deliberately not decoded here.
	Frozen bool `json:"frozen"`
}

// LedgerPayout mirrors the Coordinator SellerPayout.
type LedgerPayout struct {
	PayoutID        string `json:"payout_id"`
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address"`
	AmountCredits   int64  `json:"amount_credits"`
	MinBlockNumber  uint64 `json:"min_block_number,omitempty"`
	Status          string `json:"status"`
	Mode            string `json:"mode"`
	TxHash          string `json:"tx_hash,omitempty"`
	RequestedAtUTC  string `json:"requested_at_utc"`
	UpdatedAtUTC    string `json:"updated_at_utc"`
	PaidAtUTC       string `json:"paid_at_utc,omitempty"`
}

// WithdrawRequest is a seller-initiated payout request.
type WithdrawRequest struct {
	ExpectedPayoutAddress string
	AmountCredits         int64
	Mode                  string
}

// ConvertCreditsRequest is a seller-initiated API-credit conversion request (SPEC-005 H.2).
type ConvertCreditsRequest struct {
	IdempotencyKey string
	AmountCredits  int64
}

// LedgerCreditConversion mirrors Coordinator billing.SellerCreditConversion.
type LedgerCreditConversion struct {
	ConversionID    string `json:"conversion_id"`
	SellerAccountID string `json:"seller_account_id"`
	AmountCredits   int64  `json:"amount_credits"`
	PromoGrantID    string `json:"promo_grant_id"`
	IdempotencyKey  string `json:"idempotency_key"`
	CreatedAtUTC    string `json:"created_at_utc"`
}

// LedgerError is a seller-facing error derived from a Coordinator response.
// Status, Type and Code are safe to return to the seller verbatim.
type LedgerError struct {
	Status  int
	Type    string
	Code    string
	Message string
}

func (e *LedgerError) Error() string {
	return fmt.Sprintf("seller ledger: %d %s", e.Status, e.Code)
}

// Is matches by status and code.
func (e *LedgerError) Is(target error) bool {
	t, ok := target.(*LedgerError)
	return ok && t.Status == e.Status && t.Code == e.Code
}

// ErrLedgerUnavailable is the fail-closed sentinel (match with errors.Is).
var ErrLedgerUnavailable error = &LedgerError{
	Status: http.StatusServiceUnavailable, Type: "server_error",
	Code: "seller_ledger_unavailable", Message: "Seller ledger is temporarily unavailable",
}

func unavailable() error {
	e := *ErrLedgerUnavailable.(*LedgerError)
	return &e
}

// ledgerPassthrough: Coordinator code -> required status and fixed message.
// Anything else is ErrLedgerUnavailable.
var ledgerPassthrough = map[string]LedgerError{
	"seller_ledger_invalid":                {http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "Invalid seller ledger request"},
	"seller_payout_minimum_not_met":        {http.StatusBadRequest, "invalid_request_error", "seller_payout_minimum_not_met", "Available balance is below the minimum payout"},
	"seller_payout_not_found":              {http.StatusNotFound, "invalid_request_error", "seller_payout_not_found", "Payout not found"},
	"seller_payout_wallet_mismatch":        {http.StatusConflict, "invalid_request_error", "seller_payout_wallet_mismatch", "Payout address does not match the bound wallet"},
	"seller_payout_self_dealing":           {http.StatusConflict, "invalid_request_error", "seller_payout_self_dealing", "Payout wallet is not eligible"},
	"seller_payout_insufficient_available": {http.StatusConflict, "invalid_request_error", "seller_payout_insufficient_available", "Insufficient available balance"},
	"seller_payout_already_in_flight":      {http.StatusConflict, "invalid_request_error", "seller_payout_already_in_flight", "A payout is already in flight"},
	"seller_payout_state_invalid":          {http.StatusConflict, "invalid_request_error", "seller_payout_state_invalid", "Payout is not in a valid state for this action"},
	"seller_payout_wallet_locked":          {http.StatusConflict, "invalid_request_error", "payout_wallet_locked", "Your payout wallet is already bound and cannot be changed"},
	"seller_payout_wallet_required":        {http.StatusPreconditionFailed, "invalid_request_error", "seller_payout_wallet_required", "Bind a Base payout wallet first"},
	"seller_payout_velocity_exceeded":      {http.StatusTooManyRequests, "rate_limit_error", "seller_payout_velocity_exceeded", "Payout limit reached, try again later"},
	"seller_transfer_verifier_unavailable": {http.StatusServiceUnavailable, "server_error", "seller_transfer_verifier_unavailable", "Payouts are temporarily unavailable"},
	// SPEC-056-R009: a frozen seller sees only this fixed text.
	"seller_frozen": {http.StatusLocked, "permission_error", "seller_frozen", "Payouts are paused while Malibu reviews your account; contact support to request review"},
	"seller_credit_convert_requires_console_account": {http.StatusForbidden, "permission_error", "seller_credit_convert_requires_console_account", "Sign in with a Malibu Console account to convert earnings into API credits"},
	"seller_credit_convert_minimum_not_met":          {http.StatusBadRequest, "invalid_request_error", "seller_credit_convert_minimum_not_met", "Credit conversions start at $0.01 available"},
	"seller_credit_convert_idempotency_conflict":     {http.StatusConflict, "invalid_request_error", "seller_credit_convert_idempotency_conflict", "That conversion key was already used for a different amount"},
}

// LedgerClient calls the Coordinator seller ledger with the Gateway service token.
type LedgerClient struct {
	baseURL string
	token   func() string
	client  *http.Client
}

// NewLedgerClient requires https (http only for loopback). httpClient lends
// transport and timeout; redirects are never followed, so the token stays put.
func NewLedgerClient(coordinatorURL string, token func() string, httpClient *http.Client) (*LedgerClient, error) {
	base := strings.TrimRight(strings.TrimSpace(coordinatorURL), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("seller ledger: coordinator URL must be an absolute URL without credentials, query or fragment")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return nil, errors.New("seller ledger: coordinator URL must use https (http only for loopback)")
	}
	if token == nil {
		return nil, errors.New("seller ledger: service token source is required")
	}
	c := &http.Client{Timeout: DefaultLedgerTimeout}
	if httpClient != nil {
		c.Transport, c.Jar, c.Timeout = httpClient.Transport, nil, httpClient.Timeout
		if c.Timeout <= 0 {
			c.Timeout = DefaultLedgerTimeout
		}
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &LedgerClient{baseURL: base, token: token, client: c}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && addr.Unmap().IsLoopback()
}

// BindWallet binds the seller's Base payout wallet once; the Coordinator
// refuses a different address with payout_wallet_locked.
func (c *LedgerClient) BindWallet(ctx context.Context, sellerAccountID, payoutAddress string) (LedgerWallet, error) {
	addr, err := ValidateBaseAddress(payoutAddress)
	if err != nil {
		return LedgerWallet{}, &LedgerError{http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", "payout_address must be a valid Base address"}
	}
	var out LedgerWallet
	err = c.post(ctx, LedgerPathWallet, sellerAccountID, map[string]any{"seller_account_id": sellerAccountID, "payout_address": addr}, &out)
	if err != nil {
		return LedgerWallet{}, err
	}
	if out.SellerAccountID != sellerAccountID {
		return LedgerWallet{}, unavailable()
	}
	return out, nil
}

// Summary returns the seller's balances and recent earnings.
func (c *LedgerClient) Summary(ctx context.Context, sellerAccountID string, limit int) (LedgerSummary, error) {
	var out LedgerSummary
	err := c.post(ctx, LedgerPathSummary, sellerAccountID, map[string]any{"seller_account_id": sellerAccountID, "limit": clampLedgerLimit(limit)}, &out)
	if err != nil {
		return LedgerSummary{}, err
	}
	if out.SellerAccountID != sellerAccountID || (out.Wallet != nil && out.Wallet.SellerAccountID != sellerAccountID) {
		return LedgerSummary{}, unavailable()
	}
	for _, e := range out.RecentEarnings {
		if e.SellerAccountID != sellerAccountID {
			return LedgerSummary{}, unavailable()
		}
	}
	if out.RecentEarnings == nil {
		out.RecentEarnings = []LedgerEarning{}
	}
	return out, nil
}

// ListPayouts returns the seller's payout history.
func (c *LedgerClient) ListPayouts(ctx context.Context, sellerAccountID string, limit int) ([]LedgerPayout, error) {
	var out struct {
		Payouts *[]LedgerPayout `json:"payouts"`
	}
	err := c.post(ctx, LedgerPathPayouts, sellerAccountID, map[string]any{"seller_account_id": sellerAccountID, "limit": clampLedgerLimit(limit)}, &out)
	if err != nil {
		return nil, err
	}
	if out.Payouts == nil {
		return nil, unavailable()
	}
	for _, p := range *out.Payouts {
		if p.SellerAccountID != sellerAccountID {
			return nil, unavailable()
		}
	}
	return *out.Payouts, nil
}

// Withdraw queues a payout of the seller's available balance.
func (c *LedgerClient) Withdraw(ctx context.Context, sellerAccountID string, req WithdrawRequest) (LedgerPayout, error) {
	if req.AmountCredits < 0 {
		return LedgerPayout{}, &LedgerError{http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "amount_credits must not be negative"}
	}
	body := map[string]any{"seller_account_id": sellerAccountID}
	if strings.TrimSpace(req.ExpectedPayoutAddress) != "" {
		addr, err := ValidateBaseAddress(req.ExpectedPayoutAddress)
		if err != nil {
			return LedgerPayout{}, &LedgerError{http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", "expected_payout_address must be a valid Base address"}
		}
		body["expected_payout_address"] = addr
	}
	if req.AmountCredits > 0 {
		body["amount_credits"] = req.AmountCredits
	}
	if mode := strings.TrimSpace(req.Mode); mode != "" {
		body["mode"] = mode
	}
	var out LedgerPayout
	if err := c.post(ctx, LedgerPathWithdraw, sellerAccountID, body, &out); err != nil {
		return LedgerPayout{}, err
	}
	if out.SellerAccountID != sellerAccountID || out.PayoutID == "" {
		return LedgerPayout{}, unavailable()
	}
	return out, nil
}

// ConvertCredits proxies POST /internal/seller-ledger/convert-credits (SPEC-005 Appendix H.2).
func (c *LedgerClient) ConvertCredits(ctx context.Context, sellerAccountID string, req ConvertCreditsRequest) (LedgerCreditConversion, error) {
	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" || len(idem) > 128 || req.AmountCredits < 0 {
		return LedgerCreditConversion{}, &LedgerError{http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "idempotency_key is required and amount_credits must not be negative"}
	}
	body := map[string]any{
		"seller_account_id": sellerAccountID,
		"idempotency_key":   idem,
	}
	if req.AmountCredits > 0 {
		body["amount_credits"] = req.AmountCredits
	}
	var out LedgerCreditConversion
	if err := c.post(ctx, LedgerPathConvertCredits, sellerAccountID, body, &out); err != nil {
		return LedgerCreditConversion{}, err
	}
	if out.SellerAccountID != sellerAccountID || out.ConversionID == "" || out.AmountCredits <= 0 {
		return LedgerCreditConversion{}, unavailable()
	}
	return out, nil
}

// Accounts reads every seller's track, level and freeze state (Gateway
// service token). Order book reloads call it.
func (c *LedgerClient) Accounts(ctx context.Context) ([]LedgerAccount, error) {
	var out struct {
		Accounts []LedgerAccount `json:"accounts"`
	}
	if err := c.get(ctx, LedgerPathAccounts, maxLedgerAccountsBytes, &out); err != nil {
		return nil, err
	}
	return out.Accounts, nil
}

// ErrFreezeOperatorOnly is the Coordinator refusing a Gateway freeze of a
// partner seller: only an operator freezes one.
var ErrFreezeOperatorOnly = errors.New("seller freeze: partner, operator only")

// FreezeError is any other refused freeze, with the Coordinator's status and
// code. It never reaches a seller.
type FreezeError struct {
	Status int
	Code   string
}

func (e *FreezeError) Error() string { return fmt.Sprintf("seller freeze: %d %s", e.Status, e.Code) }

// Freeze asks the Coordinator to freeze a seller for a stolen-key report
// case (SPEC-056 R009). It is idempotent per (seller, case_id). Its errors
// are its own and never use the seller-facing passthrough table.
func (c *LedgerClient) Freeze(ctx context.Context, sellerAccountID, caseID, reason string) error {
	if c == nil {
		return &FreezeError{Status: http.StatusServiceUnavailable, Code: "no_ledger"}
	}
	token := strings.TrimSpace(c.token())
	if token == "" || strings.TrimSpace(sellerAccountID) == "" {
		return &FreezeError{Status: http.StatusServiceUnavailable, Code: "no_token"}
	}
	raw, err := json.Marshal(map[string]string{"seller_account_id": sellerAccountID, "case_id": caseID, "reason": reason})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+LedgerPathFreeze, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return &FreezeError{Status: 0, Code: "transport"}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxLedgerResponseBytes))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	if resp.StatusCode == http.StatusForbidden && env.Error.Code == "seller_freeze_operator_only" {
		return ErrFreezeOperatorOnly
	}
	return &FreezeError{Status: resp.StatusCode, Code: env.Error.Code}
}

// Config reads the ledger's holds and payout caps (R006 item 7 startup gate).
func (c *LedgerClient) Config(ctx context.Context) (LedgerConfig, error) {
	var out LedgerConfig
	err := c.get(ctx, LedgerPathConfig, maxLedgerResponseBytes, &out)
	return out, err
}

func (c *LedgerClient) get(ctx context.Context, path string, limit int64, out any) error {
	if c == nil {
		return unavailable()
	}
	token := strings.TrimSpace(c.token())
	if token == "" {
		return unavailable()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return unavailable()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return c.do(req, limit, out)
}

func clampLedgerLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	return min(limit, MaxLedgerListLimit)
}

func (c *LedgerClient) post(ctx context.Context, path, sellerAccountID string, payload any, out any) error {
	if c == nil {
		return unavailable()
	}
	if strings.TrimSpace(sellerAccountID) == "" || sellerAccountID != strings.TrimSpace(sellerAccountID) {
		return &LedgerError{http.StatusUnauthorized, "authentication_error", "seller_auth_required", "Seller authentication required"}
	}
	token := strings.TrimSpace(c.token())
	if token == "" {
		return unavailable()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return unavailable()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return unavailable()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return c.do(req, maxLedgerResponseBytes, out)
}

func (c *LedgerClient) do(req *http.Request, limit int64, out any) error {
	resp, err := c.client.Do(req)
	if err != nil {
		return unavailable()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return unavailable()
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			return unavailable()
		}
		return nil
	}
	return mapLedgerError(resp.StatusCode, body)
}

func mapLedgerError(status int, body []byte) error {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return unavailable()
	}
	m, ok := ledgerPassthrough[env.Error.Code]
	if !ok || m.Status != status {
		return unavailable()
	}
	return &m
}
