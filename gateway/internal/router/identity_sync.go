package router

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	// identitySyncRoute records the account's verified GitHub/Google sign-in
	// links on the coordinator (POST /internal/affiliate/identity) so the
	// account is eligible for operator grants right after OAuth signup.
	identitySyncRoute = "identity"
	// identitySyncInterval spaces repeat syncs for the same account from the
	// frequently polled /v1/plans/me and /v1/balance reads.
	identitySyncInterval = 6 * time.Hour
	// identitySyncMaxTracked bounds the per-process dedupe map.
	identitySyncMaxTracked = 100_000
)

// syncAccountIdentityAsync sends the account's verified sign-in links to the
// coordinator in the background. Without force, an account is synced at most
// once per identitySyncInterval per process; a failed sync is retried on the
// next call. It never blocks or fails the caller's request.
func (s *Server) syncAccountIdentityAsync(accountID string, force bool) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return
	}
	now := s.now()
	s.identitySyncMu.Lock()
	if last, ok := s.identitySyncAt[accountID]; ok && !force && now.Sub(last) < identitySyncInterval {
		s.identitySyncMu.Unlock()
		return
	}
	if s.identitySyncAt == nil || len(s.identitySyncAt) >= identitySyncMaxTracked {
		s.identitySyncAt = map[string]time.Time{}
	}
	s.identitySyncAt[accountID] = now
	s.identitySyncMu.Unlock()
	go func() {
		if s.syncAccountIdentity(context.Background(), accountID) {
			return
		}
		s.identitySyncMu.Lock()
		if last, ok := s.identitySyncAt[accountID]; ok && last.Equal(now) {
			delete(s.identitySyncAt, accountID)
		}
		s.identitySyncMu.Unlock()
	}()
}

// syncAccountIdentity reports whether the coordinator recorded the account's
// links, or whether there was nothing to record (no GitHub or Google sign-in).
func (s *Server) syncAccountIdentity(ctx context.Context, accountID string) bool {
	ghID, err := s.lookupGitHubUserIDHeader(ctx, accountID)
	if err != nil {
		slog.Warn("account identity sync skipped", "account_id", accountID, "error", err)
		return false
	}
	googleID, err := s.lookupGoogleUserIDHeader(ctx, accountID)
	if err != nil {
		slog.Warn("account identity sync skipped", "account_id", accountID, "error", err)
		return false
	}
	if ghID == "" && googleID == "" {
		return true
	}
	cctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.buildCoordinatorAccountRequest(cctx, http.MethodPost, affiliateUpstreamPrefix, identitySyncRoute, []byte("{}"), accountID, "", "")
	if err != nil {
		slog.Warn("account identity sync skipped", "account_id", accountID, "error", err)
		return false
	}
	upReq.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(upReq)
	if err != nil {
		slog.Warn("account identity sync failed", "account_id", accountID, "error", err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode/100 != 2 {
		slog.Warn("account identity sync refused", "account_id", accountID, "status", resp.StatusCode)
		return false
	}
	return true
}
