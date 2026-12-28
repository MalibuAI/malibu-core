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
	// identitySyncRoute records the account's verified GitHub, Google and
	// wallet sign-in links on the coordinator (POST /internal/affiliate/identity)
	// so the account is eligible for operator grants right after OAuth signup.
	identitySyncRoute = "identity"
	// identitySyncInterval spaces repeat syncs for the same account from the
	// frequently polled /v1/plans/me and /v1/balance reads. A refused sync
	// (4xx other than 408/429, e.g. a coordinator without the route yet)
	// also waits this long.
	identitySyncInterval = 6 * time.Hour
	// identitySyncRetryAfter spaces retries after a transient failure
	// (lookup error, transport error, 408, 429, 5xx).
	identitySyncRetryAfter = 5 * time.Minute
	// identitySyncTimeout bounds one background sync, local lookups included.
	identitySyncTimeout = 15 * time.Second
	// identitySyncMaxTracked bounds the per-process dedupe map.
	identitySyncMaxTracked = 100_000
)

type identitySyncOutcome int

const (
	identitySyncOK identitySyncOutcome = iota // recorded, or nothing to record
	identitySyncTransient
	identitySyncRefused
)

// syncAccountIdentityAsync sends the account's verified sign-in links to the
// coordinator in the background. Without force, an account is synced at most
// once per identitySyncInterval per process, and a failed sync is retried no
// sooner than its backoff. It never blocks or fails the caller's request.
func (s *Server) syncAccountIdentityAsync(accountID string, force bool) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return
	}
	now := s.now()
	s.identitySyncMu.Lock()
	if next, ok := s.identitySyncNext[accountID]; ok && !force && now.Before(next) {
		s.identitySyncMu.Unlock()
		return
	}
	if s.identitySyncNext == nil {
		s.identitySyncNext = map[string]time.Time{}
	}
	if len(s.identitySyncNext) >= identitySyncMaxTracked {
		for id, next := range s.identitySyncNext {
			if !now.Before(next) {
				delete(s.identitySyncNext, id)
			}
		}
		// Wipe unless the scan freed at least 10%, so a full map is not
		// rescanned under the mutex for every new account.
		if len(s.identitySyncNext) >= identitySyncMaxTracked*9/10 {
			s.identitySyncNext = map[string]time.Time{}
		}
	}
	// Marking before the goroutine starts keeps one sync in flight per account.
	marker := now.Add(identitySyncInterval)
	s.identitySyncNext[accountID] = marker
	s.identitySyncMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), identitySyncTimeout)
		outcome := s.syncAccountIdentity(ctx, accountID)
		cancel()
		if outcome == identitySyncTransient {
			s.identitySyncMu.Lock()
			if next, ok := s.identitySyncNext[accountID]; ok && next.Equal(marker) {
				s.identitySyncNext[accountID] = now.Add(identitySyncRetryAfter)
			}
			s.identitySyncMu.Unlock()
		}
		if s.identitySyncDoneForTest != nil {
			s.identitySyncDoneForTest(accountID)
		}
	}()
}

func (s *Server) syncAccountIdentity(ctx context.Context, accountID string) identitySyncOutcome {
	ids, err := s.lookupCoordinatorIdentity(ctx, accountID, "", "")
	if err != nil {
		slog.Warn("account identity sync skipped", "account_id", accountID, "error", err)
		return identitySyncTransient
	}
	if ids.empty() {
		return identitySyncOK
	}
	cctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.newCoordinatorAccountRequest(cctx, http.MethodPost, affiliateUpstreamPrefix, identitySyncRoute, "", []byte("{}"), accountID, ids)
	if err != nil {
		slog.Warn("account identity sync skipped", "account_id", accountID, "error", err)
		return identitySyncTransient
	}
	upReq.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(upReq)
	if err != nil {
		slog.Warn("account identity sync failed", "account_id", accountID, "error", err)
		return identitySyncTransient
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	switch {
	case resp.StatusCode/100 == 2:
		return identitySyncOK
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests:
		slog.Warn("account identity sync failed", "account_id", accountID, "status", resp.StatusCode)
		return identitySyncTransient
	case resp.StatusCode/100 == 4:
		slog.Warn("account identity sync refused", "account_id", accountID, "status", resp.StatusCode)
		return identitySyncRefused
	default:
		slog.Warn("account identity sync failed", "account_id", accountID, "status", resp.StatusCode)
		return identitySyncTransient
	}
}
