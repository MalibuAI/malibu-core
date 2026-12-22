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
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.16 permanent account deletion. An owner asks by email and an
// operator, who has checked that the account is theirs, deletes it here; there
// is no buyer route. The account is shut at once, the coordinator closes the
// billing side (SPEC-005 §2.1g), then the personal data is erased. A
// background worker finishes whatever a failure or an open card dispute left
// over.

const (
	adminAccountDeletionPath       = "/admin/accounts/deletion"
	adminAccountDeletionLookupPath = adminAccountDeletionPath + "/lookup"

	deletionMaxBody     = 4 << 10
	deletionQueryMax    = 320
	deletionNoteMax     = 200
	deletionLookupLimit = 5
	deletionsPerTick    = 10
	deletionStepTimeout = 30 * time.Second

	deletionBlockerPartner = "partner_account"
)

var errDeletionCoordinator = errors.New("account deletion: coordinator refused or unavailable")

type accountDeletionStore interface {
	FindAccountsForDeletion(ctx context.Context, query string, wallets []string, limit int) ([]storage.DeletionCandidate, error)
	LookupAccountDeletion(ctx context.Context, accountID string) (*storage.AccountDeletionState, error)
	BeginAccountDeletion(ctx context.Context, req storage.AccountDeletionRequest) error
	EraseDeletedAccount(ctx context.Context, accountID string, now time.Time) error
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
	SubscriptionActive  bool     `json:"subscription_active"`
	SubscriptionEndsUTC string   `json:"subscription_ends_utc"`
	OpenDispute         bool     `json:"open_dispute"`
	Blockers            []string `json:"blockers"`
}

func (s *Server) accountDeletionPreview(ctx context.Context, accountID, reqID string) (accountDeletionPreview, error) {
	var p accountDeletionPreview
	status, payload, err := s.callStripeInternal(ctx, http.MethodGet, "account-closure", accountID, reqID, "", "", nil)
	if err != nil {
		return p, err
	}
	if status != http.StatusOK || json.Unmarshal(payload, &p) != nil || p.Blockers == nil {
		return p, fmt.Errorf("%w: status %d", errDeletionCoordinator, status)
	}
	if s.isWholesaleAccount(accountID) && !slices.Contains(p.Blockers, deletionBlockerPartner) {
		p.Blockers = append(p.Blockers, deletionBlockerPartner)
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
}

type deletionStateView struct {
	RequestedAt string `json:"requested_at"`
	ErasedAt    string `json:"erased_at,omitempty"`
	WaitingOn   string `json:"waiting_on,omitempty"`
}

type deletionAccountView struct {
	AccountID string                  `json:"account_id"`
	Status    string                  `json:"status"`
	CreatedAt string                  `json:"created_at"`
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
	views := make([]deletionAccountView, 0, len(found))
	for _, c := range found {
		v := deletionAccountView{
			AccountID: c.Account.AccountID, Status: c.Account.Status,
			CreatedAt: c.Account.CreatedAt.UTC().Format(time.RFC3339), SignIns: []deletionSignInView{},
		}
		for _, i := range c.SignIns {
			view := deletionSignInView{Provider: i.Provider, Email: i.Email}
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
	return v
}

// handleAdminAccountDeletion serves POST /admin/accounts/deletion
// {"account_id","confirm","note"}. confirm repeats the account id. Repeating
// the call for a started deletion retries what is left and reports its state.
func (s *Server) handleAdminAccountDeletion(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"account_id"`
		Confirm   string `json:"confirm"`
		Note      string `json:"note"`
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
	if state == nil && !s.beginAccountDeletion(w, r, store, accountID, note) {
		return
	}
	// The account is shut. What follows must not stop if the operator leaves.
	ctx := context.WithoutCancel(r.Context())
	if state == nil || state.ErasedAt.IsZero() {
		s.finishAccountDeletion(ctx, store, accountID)
	}
	status := "in_progress"
	if state, err = store.LookupAccountDeletion(ctx, accountID); err != nil || state == nil {
		// Begun, but its progress is unreadable; the worker goes on.
		writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "status": status, "deletion": nil})
		return
	}
	if !state.ErasedAt.IsZero() {
		status = "deleted"
	}
	writeJSON(w, http.StatusOK, map[string]any{"account_id": accountID, "status": status, "deletion": newDeletionStateView(state)})
}

// beginAccountDeletion refuses a blocked account and shuts any other. It has
// answered the request when it returns false.
func (s *Server) beginAccountDeletion(w http.ResponseWriter, r *http.Request, store accountDeletionStore, accountID, note string) bool {
	if _, err := s.store.LookupAccount(r.Context(), accountID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "deletion_account_not_found", "No account has this id")
		} else {
			writeDeletionUnavailable(w)
		}
		return false
	}
	preview, err := s.accountDeletionPreview(r.Context(), accountID, requestID(r))
	if err != nil {
		slog.Warn("account deletion preview failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return false
	}
	if len(preview.Blockers) > 0 {
		writeError(w, http.StatusConflict, "invalid_request_error", "account_deletion_blocked", "This account cannot be deleted yet: "+strings.Join(preview.Blockers, ", "))
		return false
	}
	err = store.BeginAccountDeletion(r.Context(), storage.AccountDeletionRequest{
		AccountID: accountID, Note: note, RequestID: requestID(r), AuditEventID: mustID("audit"), Now: s.now(),
	})
	if err != nil && !errors.Is(err, storage.ErrAccountDeletionStarted) {
		slog.Error("account deletion could not start", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return false
	}
	return true
}

// validDeletionNote keeps email addresses out of the permanent audit event.
func validDeletionNote(note string) bool {
	return note != "" && len([]rune(note)) <= deletionNoteMax && !strings.Contains(note, "@") && !strings.ContainsFunc(note, unicode.IsControl)
}

// finishAccountDeletion runs every step after the account is shut and reports
// whether the personal data is gone. Each step is idempotent; an unfinished
// one is deferred for the worker.
func (s *Server) finishAccountDeletion(ctx context.Context, store accountDeletionStore, accountID string) bool {
	ctx, cancel := context.WithTimeout(ctx, deletionStepTimeout)
	defer cancel()
	step, err := s.runAccountDeletionSteps(ctx, store, accountID)
	if step == "" {
		return true
	}
	slog.Warn("account deletion unfinished; retrying", "account_id", accountID, "step", step, "error", err)
	// The step may have used up the deadline; the retry must be recorded.
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer dcancel()
	if err := store.DeferAccountDeletion(dctx, accountID, step, s.now()); err != nil {
		slog.Warn("account deletion retry not recorded", "account_id", accountID, "error", err)
	}
	return false
}

// runAccountDeletionSteps returns the step that did not finish, or "".
func (s *Server) runAccountDeletionSteps(ctx context.Context, store accountDeletionStore, accountID string) (string, error) {
	if sm := s.sellerMarket.Load(); sm != nil {
		offers, err := sm.Store.CloseSellerAccount(ctx, accountID, s.now())
		if err != nil {
			return "seller_market", err
		}
		for _, id := range offers {
			sm.Book.Invalidate(id)
		}
	} else if s.cfg.SellerMarketplace.Enabled {
		return "seller_market", errors.New("seller marketplace is not running")
	}
	status, payload, err := s.callStripeInternal(ctx, http.MethodPost, "account-closure", accountID, mustID("req"), "", "", nil)
	if err != nil {
		return "billing", err
	}
	var closure struct {
		RecordsHeld bool `json:"records_held"`
		Erased      bool `json:"erased"`
	}
	if status != http.StatusOK || json.Unmarshal(payload, &closure) != nil {
		return "billing", fmt.Errorf("%w: status %d", errDeletionCoordinator, status)
	}
	if closure.RecordsHeld {
		return "open_dispute", nil
	}
	if !closure.Erased {
		return "billing_erase", nil
	}
	if err := s.purgeStickyRouting(ctx, accountID); err != nil {
		return "sticky", err
	}
	if err := store.EraseDeletedAccount(ctx, accountID, s.now()); err != nil {
		return "erase", err
	}
	return "", nil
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
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return
	}
	defer leave()
	due, err := store.DueAccountDeletions(ctx, s.now(), deletionsPerTick)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("account deletion lookup failed", "error", err)
		}
		return
	}
	for _, accountID := range due {
		if ctx.Err() != nil {
			return
		}
		s.finishAccountDeletion(ctx, store, accountID)
	}
}
