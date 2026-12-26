package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.16 permanent account deletion. An owner asks by email and an
// operator, who has checked that the account is theirs, deletes it here; there
// is no buyer route. The account is shut at once, the coordinator closes the
// billing side (SPEC-005 §2.1i), then the personal data is erased. A
// background worker finishes whatever a failure, Stripe or an open card dispute
// left over.

const (
	adminAccountDeletionPath       = "/admin/accounts/deletion"
	adminAccountDeletionLookupPath = "/admin/accounts/deletion/lookup"

	deletionMaxBody     = 4 << 10
	deletionQueryMax    = 320
	deletionNoteMax     = 200
	deletionLookupLimit = 5
	deletionsPerTick    = 10
	deletionStepTimeout = 30 * time.Second

	deletionBlockerPartner   = "partner_account"
	deletionBlockerReferrals = "affiliate_earnings_unpaid"
)

var (
	errDeletionCoordinator = errors.New("account deletion: coordinator refused or unavailable")
	errDeletionBlocked     = errors.New("account deletion: coordinator reported blocker")
)

type accountDeletionStore interface {
	FindAccountsForDeletion(ctx context.Context, query string, wallets []string, limit int) ([]storage.DeletionCandidate, error)
	LookupAccountDeletion(ctx context.Context, accountID string) (*storage.AccountDeletionState, error)
	BeginAccountDeletion(ctx context.Context, req storage.AccountDeletionRequest) error
	EraseDeletedAccount(ctx context.Context, accountID string, now time.Time) error
	MarkAccountDeletionDone(ctx context.Context, accountID string, now time.Time) error
	DueAccountDeletions(ctx context.Context, now time.Time, limit int) ([]string, error)
	DeferAccountDeletion(ctx context.Context, accountID, reason string, now time.Time) error
}

func writeDeletionUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "account_deletion_unavailable", "Account deletion is unavailable; nothing was deleted. Retry shortly")
}

// accountDeletionPreview is the coordinator's account of what the owner loses.
type accountDeletionPreview struct {
	Closed              bool     `json:"closed"`
	UnspentBalance      string   `json:"unspent_balance"`
	UnspentCrypto       string   `json:"unspent_crypto"`
	PromoCredit         string   `json:"promo_credit"`
	AffiliateUnpaid     string   `json:"affiliate_unpaid"`
	SellerUnpaid        string   `json:"seller_unpaid"`
	AmountOwed          string   `json:"amount_owed"`
	SubscriptionActive  bool     `json:"subscription_active"`
	SubscriptionEndsUTC string   `json:"subscription_ends_utc"`
	OpenDispute         bool     `json:"open_dispute"`
	Blockers            []string `json:"blockers"`
}

func (s *Server) accountDeletionPreview(ctx context.Context, accountID, reqID string) (accountDeletionPreview, error) {
	var p accountDeletionPreview
	status, payload, err := s.callStripeInternal(ctx, http.MethodGet, "account-closure", accountID, reqID, "", "", "", nil)
	if err != nil {
		return p, err
	}
	if status != http.StatusOK || json.Unmarshal(payload, &p) != nil || p.Blockers == nil {
		return p, fmt.Errorf("%w: status %d", errDeletionCoordinator, status)
	}
	if s.isWholesaleAccount(accountID) && !slices.Contains(p.Blockers, deletionBlockerPartner) {
		p.Blockers = append(p.Blockers, deletionBlockerPartner)
	}
	if p.Closed {
		// The gateway lost this deletion in a restore; billing did not.
		p.Blockers = []string{}
	}
	return p, nil
}

// admitAdminDeletion checks the method, the operator key and the JSON body.
func (s *Server) admitAdminDeletion(w http.ResponseWriter, r *http.Request, body any) (accountDeletionStore, bool) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return nil, false
	}
	if !s.operatorAuthorized(w, r) || !decodeWalletAuthJSON(w, r, deletionMaxBody, body) {
		return nil, false
	}
	store, ok := s.store.(accountDeletionStore)
	if !ok {
		writeDeletionUnavailable(w)
	}
	return store, ok
}

type deletionSignInView struct {
	Provider string `json:"provider"`
	Wallet   string `json:"wallet,omitempty"`
	Email    string `json:"email,omitempty"`
	// Unverified marks an address that whoever signed up typed in. It proves
	// nothing about who owns the account.
	Unverified bool `json:"unverified,omitempty"`
}

type deletionStateView struct {
	RequestedAt string `json:"requested_at"`
	ErasedAt    string `json:"erased_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	WaitingOn   string `json:"waiting_on,omitempty"`
}

type deletionAccountView struct {
	AccountID string                  `json:"account_id"`
	Status    string                  `json:"status"`
	CreatedAt string                  `json:"created_at,omitempty"`
	SignIns   []deletionSignInView    `json:"sign_ins"`
	Deletion  *deletionStateView      `json:"deletion"`
	Preview   *accountDeletionPreview `json:"preview"`
}

// handleAdminAccountDeletionLookup serves POST /admin/accounts/deletion/lookup
// {"query"}: the accounts behind an account id, sign-in email or wallet
// address, with what each would lose and what blocks its deletion. It is a
// POST so that the email stays out of URLs and access logs.
func (s *Server) handleAdminAccountDeletionLookup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query string `json:"query"`
	}
	store, ok := s.admitAdminDeletion(w, r, &req)
	if !ok {
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > deletionQueryMax {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_deletion", "query must be an account id, a sign-in email or a wallet address")
		return
	}
	var wallets []string
	for _, chain := range []string{auth.WalletAuthChainEVM, auth.WalletAuthChainSolana} {
		if address, err := auth.CanonicalizeWalletAddress(chain, query); err == nil {
			wallets = append(wallets, address)
		}
	}
	found, err := store.FindAccountsForDeletion(r.Context(), query, wallets, deletionLookupLimit+1)
	if err != nil {
		slog.Error("account deletion lookup failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return
	}
	more := len(found) > deletionLookupLimit
	if more {
		found = found[:deletionLookupLimit]
	}
	if found, err = s.appendWalletSellers(r.Context(), store, found, query, wallets); err != nil {
		slog.Error("account deletion seller lookup failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return
	}
	views := make([]deletionAccountView, 0, len(found))
	for _, c := range found {
		v := deletionAccountView{
			AccountID: c.Account.AccountID, Status: c.Account.Status, SignIns: []deletionSignInView{},
		}
		if !c.Account.CreatedAt.IsZero() {
			v.CreatedAt = c.Account.CreatedAt.UTC().Format(time.RFC3339)
		}
		for _, i := range c.SignIns {
			view := deletionSignInView{Provider: i.Provider, Email: i.Email, Unverified: i.Provider == instantSignupProvider}
			if i.Provider == auth.WalletAuthChainEVM || i.Provider == auth.WalletAuthChainSolana {
				view.Wallet = i.ProviderUserID
			}
			v.SignIns = append(v.SignIns, view)
		}
		if c.Deletion != nil {
			v.Deletion = newDeletionStateView(c.Deletion)
		} else if p, err := s.accountDeletionPreview(r.Context(), c.Account.AccountID, requestID(r)); err == nil {
			v.Preview = &p
		} else {
			slog.Warn("account deletion preview failed", "request_id", requestID(r), "error", err)
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": views, "more": more})
}

func newDeletionStateView(d *storage.AccountDeletionState) *deletionStateView {
	v := &deletionStateView{RequestedAt: d.RequestedAt.Format(time.RFC3339), WaitingOn: d.LastStep}
	if !d.ErasedAt.IsZero() {
		v.ErasedAt = d.ErasedAt.Format(time.RFC3339)
	}
	if !d.DoneAt.IsZero() {
		v.CompletedAt = d.DoneAt.Format(time.RFC3339)
	}
	return v
}

// handleAdminAccountDeletion serves POST /admin/accounts/deletion
// {"account_id","confirm","note","waive_referral_earnings"}. confirm repeats
// the account id. Repeating the call for a started deletion, even a finished
// one, runs every step again: that also closes the billing side again after the
// coordinator was restored from a backup.
func (s *Server) handleAdminAccountDeletion(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"account_id"`
		Confirm   string `json:"confirm"`
		Note      string `json:"note"`
		// Referred customers keep earning the owner a commission, so that
		// blocker may never clear by itself. The owner may give it up.
		WaiveReferralEarnings bool `json:"waive_referral_earnings"`
	}
	store, ok := s.admitAdminDeletion(w, r, &req)
	if !ok {
		return
	}
	accountID, note := strings.TrimSpace(req.AccountID), strings.TrimSpace(req.Note)
	if accountID == "" || !validDeletionNote(note) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account_deletion", "account_id and a note of at most 200 characters are required. The note is kept for good: use a reference, not an email address")
		return
	}
	if req.Confirm != accountID {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "deletion_not_confirmed", "confirm must repeat the account id")
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), accountID)
	if !locked {
		writeDeletionUnavailable(w)
		return
	}
	defer unlock()
	state, err := store.LookupAccountDeletion(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	waiveReferrals := state != nil && state.WaivedReferrals
	if state == nil {
		var started bool
		started, waiveReferrals = s.beginAccountDeletion(w, r, store, accountID, note, req.WaiveReferralEarnings)
		if !started {
			return
		}
	}
	// The account is shut. What follows must not stop if the operator leaves.
	ctx := context.WithoutCancel(r.Context())
	s.finishAccountDeletion(ctx, store, accountID, waiveReferrals)
	status := "in_progress"
	if state, err = store.LookupAccountDeletion(ctx, accountID); err != nil || state == nil {
		// Begun, but its progress is unreadable; the worker goes on.
		writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "status": status, "deletion": nil})
		return
	}
	if !state.DoneAt.IsZero() {
		status = "deleted"
	}
	writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "status": status, "deletion": newDeletionStateView(state)})
}

// beginAccountDeletion refuses a blocked account and shuts any other. It has
// answered the request when it returns false. The second return value reports
// whether unpaid referral earnings were actually present and waived.
func (s *Server) beginAccountDeletion(w http.ResponseWriter, r *http.Request, store accountDeletionStore, accountID, note string, waiveReferrals bool) (bool, bool) {
	walletSeller, err := s.walletSellerKnown(r.Context(), accountID)
	if err == nil && !walletSeller {
		_, err = s.store.LookupAccount(r.Context(), accountID)
	}
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "deletion_account_not_found", "No account has this id")
		} else {
			writeDeletionUnavailable(w)
		}
		return false, false
	}
	preview, err := s.accountDeletionPreview(r.Context(), accountID, requestID(r))
	if err != nil {
		slog.Warn("account deletion preview failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return false, false
	}
	waived := ""
	if waiveReferrals && slices.Contains(preview.Blockers, deletionBlockerReferrals) {
		waived = preview.AffiliateUnpaid
		preview.Blockers = slices.DeleteFunc(preview.Blockers, func(b string) bool { return b == deletionBlockerReferrals })
	}
	if len(preview.Blockers) > 0 {
		writeError(w, http.StatusConflict, "invalid_request_error", "account_deletion_blocked", "This account cannot be deleted yet: "+strings.Join(preview.Blockers, ", "))
		return false, false
	}
	err = store.BeginAccountDeletion(r.Context(), storage.AccountDeletionRequest{
		AccountID: accountID, Note: note, WaivedEarnings: waived, WalletSeller: walletSeller, RequestID: requestID(r), AuditEventID: mustID("audit"), Now: s.now(),
	})
	if err != nil && !errors.Is(err, storage.ErrAccountDeletionStarted) {
		slog.Error("account deletion could not start", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return false, false
	}
	return true, waived != ""
}

// validDeletionNote keeps email addresses out of the permanent audit event.
func validDeletionNote(note string) bool {
	return note != "" && len([]rune(note)) <= deletionNoteMax && !strings.Contains(note, "@") && !strings.ContainsFunc(note, unicode.IsControl)
}

// finishAccountDeletion runs every step after the account is shut. Each step is
// idempotent; an unfinished one is deferred for the worker.
func (s *Server) finishAccountDeletion(ctx context.Context, store accountDeletionStore, accountID string, waiveReferrals bool) {
	ctx, cancel := context.WithTimeout(ctx, deletionStepTimeout)
	defer cancel()
	step, err := s.runAccountDeletionSteps(ctx, store, accountID, waiveReferrals)
	if step == "" {
		if err = store.MarkAccountDeletionDone(ctx, accountID, s.now()); err == nil {
			return
		}
		step = "finish"
	}
	slog.Warn("account deletion unfinished; retrying", "account_id", accountID, "step", step, "error", err)
	// The step may have used up the deadline; the retry must be recorded.
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer dcancel()
	if err := store.DeferAccountDeletion(dctx, accountID, step, s.now()); err != nil {
		slog.Warn("account deletion retry not recorded", "account_id", accountID, "error", err)
	}
}

// runAccountDeletionSteps returns the step that did not finish, or "". A
// failure on the seller side never keeps the billing side open: a shut account
// must not be charged again.
func (s *Server) runAccountDeletionSteps(ctx context.Context, store accountDeletionStore, accountID string, waiveReferrals bool) (string, error) {
	sellerErr := s.closeSeller(ctx, accountID)
	closure, err := s.closeBilling(ctx, accountID, waiveReferrals)
	switch {
	case errors.Is(err, errDeletionBlocked):
		return "billing_blocked", errors.Join(err, sellerErr)
	case err != nil:
		return "billing", errors.Join(err, sellerErr)
	case closure.RecordsHeld:
		return "open_dispute", sellerErr
	case !closure.Erased:
		return "billing_erase", sellerErr
	}
	if err := s.purgeStickyRouting(ctx, accountID); err != nil {
		return "sticky", err
	}
	if err := store.EraseDeletedAccount(ctx, accountID, s.now()); err != nil {
		return "erase", err
	}
	if sellerErr != nil {
		return "seller_market", sellerErr
	}
	if !closure.Complete {
		// The subscription or customer is still at Stripe; the coordinator
		// retries that by itself.
		return "stripe", nil
	}
	return "", nil
}

type billingClosure struct {
	RecordsHeld bool `json:"records_held"`
	Erased      bool `json:"erased"`
	Complete    bool `json:"complete"`
}

func (s *Server) closeBilling(ctx context.Context, accountID string, waiveReferrals bool) (billingClosure, error) {
	var c billingClosure
	var body []byte
	if waiveReferrals {
		body = []byte(`{"waive_referral_earnings":true}`)
	}
	status, payload, err := s.callStripeInternal(ctx, http.MethodPost, "account-closure", accountID, mustID("req"), "", "", "", body)
	if err != nil {
		return c, err
	}
	if status == http.StatusConflict {
		return c, fmt.Errorf("%w: status %d", errDeletionBlocked, status)
	}
	if status != http.StatusOK {
		return c, fmt.Errorf("%w: status %d", errDeletionCoordinator, status)
	}
	return c, json.Unmarshal(payload, &c)
}

func (s *Server) closeSeller(ctx context.Context, accountID string) error {
	sm := s.sellerMarket.Load()
	if sm == nil {
		if s.cfg.SellerMarketplace.Enabled {
			return errors.New("seller marketplace is not running")
		}
		return nil
	}
	offers, err := sm.Store.CloseSellerAccount(ctx, accountID, s.now())
	if err != nil {
		return err
	}
	for _, id := range offers {
		sm.Book.Invalidate(id)
	}
	return nil
}

// walletSellerKnown reports whether the id is that of a seller who signed in
// with a wallet only (SPEC-056): such an account has no accounts row.
func (s *Server) walletSellerKnown(ctx context.Context, accountID string) (bool, error) {
	sm := s.sellerMarket.Load()
	if sm == nil || !strings.HasPrefix(accountID, sellermarket.SellerWalletAccountPrefix) {
		return false, nil
	}
	return sm.Store.SellerAccountKnown(ctx, accountID)
}

// appendWalletSellers adds the wallet-only seller accounts of the query and of
// the wallets the found accounts sign in with: one person may have both.
func (s *Server) appendWalletSellers(ctx context.Context, store accountDeletionStore, found []storage.DeletionCandidate, query string, wallets []string) ([]storage.DeletionCandidate, error) {
	addresses := slices.Clone(wallets)
	if hex, ok := strings.CutPrefix(query, sellermarket.SellerWalletAccountPrefix); ok {
		addresses = append(addresses, "0x"+hex)
	}
	for _, c := range found {
		for _, i := range c.SignIns {
			if i.Provider == auth.WalletAuthChainEVM {
				addresses = append(addresses, i.ProviderUserID)
			}
		}
	}
	seen := map[string]bool{}
	for _, raw := range addresses {
		address, err := auth.CanonicalizeWalletAddress(auth.WalletAuthChainEVM, raw)
		if err != nil {
			continue
		}
		id := sellermarket.SellerAccountIDForWallet(address)
		if seen[id] {
			continue
		}
		seen[id] = true
		deletion, err := store.LookupAccountDeletion(ctx, id)
		if err != nil {
			return nil, err
		}
		known, err := s.walletSellerKnown(ctx, id)
		if err != nil {
			return nil, err
		}
		if !known && deletion == nil {
			continue
		}
		c := storage.DeletionCandidate{Account: storage.Account{AccountID: id, Status: "active"}, Deletion: deletion}
		if deletion != nil {
			c.Account.Status = "blocked"
		} else {
			c.SignIns = []storage.AccountIdentity{{AccountID: id, Provider: auth.WalletAuthChainEVM, ProviderUserID: address}}
		}
		found = append(found, c)
	}
	return found, nil
}

// recloseDeletedSeller removes what a request in flight just wrote for a
// deleted seller: an offer, or a key, whose account id the wallet would bring
// back.
func (s *Server) recloseDeletedSeller(ctx context.Context, sm *SellerMarket, accountID string) (bool, error) {
	store, ok := s.store.(accountDeletionStore)
	if !ok {
		return false, nil
	}
	// The write is committed: the check must not stop with the caller.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deletionStepTimeout)
	defer cancel()
	deletion, err := store.LookupAccountDeletion(ctx, accountID)
	if err != nil {
		// Reopens a deletion if there is one, and changes nothing otherwise.
		return false, errors.Join(err, store.DeferAccountDeletion(ctx, accountID, "seller_market", s.now()))
	}
	if deletion == nil {
		return false, nil
	}
	if _, err = sm.Store.CloseSellerAccount(ctx, accountID, s.now()); err != nil {
		// Reopen the deletion, so that the worker removes it.
		err = errors.Join(err, store.DeferAccountDeletion(ctx, accountID, "seller_market", s.now()))
	}
	return true, err
}

func (s *Server) purgeStickyRouting(ctx context.Context, accountID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(s.cfg.Coordinator.OperatorURL, "/")+"/internal/sticky?account_id="+url.QueryEscape(accountID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sticky purge: status %d", resp.StatusCode)
	}
	return nil
}

// RunAccountDeletionWorker finishes started deletions until ctx ends.
func (s *Server) RunAccountDeletionWorker(ctx context.Context, interval time.Duration) {
	store, ok := s.store.(accountDeletionStore)
	if !ok {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.workAccountDeletions(ctx, store)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) workAccountDeletions(ctx context.Context, store accountDeletionStore) {
	due, err := store.DueAccountDeletions(ctx, s.now(), deletionsPerTick)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("account deletion lookup failed", "error", err)
		}
		return
	}
	for _, accountID := range due {
		if ctx.Err() != nil || !s.workAccountDeletion(ctx, store, accountID) {
			return
		}
	}
}

// workAccountDeletion holds one writer lease per account, so that a handover
// waits for one deletion at most. It returns false when this gateway may no
// longer write.
func (s *Server) workAccountDeletion(ctx context.Context, store accountDeletionStore, accountID string) bool {
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return false
	}
	defer leave()
	waived := false
	if state, err := store.LookupAccountDeletion(ctx, accountID); err == nil && state != nil {
		waived = state.WaivedReferrals
	}
	s.finishAccountDeletion(ctx, store, accountID, waived)
	return true
}
