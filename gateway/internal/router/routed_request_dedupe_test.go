package router

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// #215: routed dispatch takes no quota_reservations claim. These tests pin
// the request-id dedupe that claim used to provide.

func routedDedupeChat(h http.Handler, key string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+offlineTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func countQuotaReservations(t *testing.T, h *offlineHarness, accountID string) int {
	t.Helper()
	db, err := sql.Open("sqlite", h.cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM quota_reservations WHERE account_id = ?`, accountID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRoutedConcurrentDuplicateRequestIDRefused: while a routed request is
// in flight, a second request with the same id (client X-Request-ID, or the
// same Idempotency-Key) gets 409 duplicate_request_id without reaching the
// coordinator or the upstream, also while routed admission is failing, and
// no request writes a quota_reservations row.
func TestRoutedConcurrentDuplicateRequestIDRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"client_request_id", map[string]string{"X-Request-ID": "0b6f3a52-7d0e-4c1b-9a51-3f2e8c4d1a7e"}},
		{"idempotency_key", map[string]string{"Idempotency-Key": "dup-inflight-215"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord := newOfflineCoordinator(t)
			entered := make(chan struct{}, 4)
			release := make(chan struct{})
			var hits atomic.Int32
			up := offlineUpstream(t, func() {
				hits.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				// A duplicate that wrongly reaches the upstream must not
				// hang the test; the hit count fails it below.
				select {
				case <-release:
				case <-time.After(5 * time.Second):
				}
			})
			h := newOfflineHarness(t, coord, up.URL, "", true)
			h.startup(t)
			handler := h.srv.Handler()
			key := createAccountAndKey(t, h.store, h.cfg, "acct-dup")

			first := make(chan *httptest.ResponseRecorder, 1)
			go func() { first <- routedDedupeChat(handler, key, tc.headers) }()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				close(release)
				t.Fatal("first request never reached the upstream")
			}
			admitsBefore, _, _ := coord.counts()

			dup := routedDedupeChat(handler, key, tc.headers)
			if dup.Code != http.StatusConflict {
				close(release)
				t.Fatalf("in-flight duplicate status=%d body=%s", dup.Code, dup.Body.String())
			}
			assertErrorCode(t, dup.Body.String(), "duplicate_request_id")

			// Routed admission down: the duplicate is still refused locally.
			coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
			dupOutage := routedDedupeChat(handler, key, tc.headers)
			if dupOutage.Code != http.StatusConflict {
				close(release)
				t.Fatalf("in-flight duplicate during outage status=%d body=%s", dupOutage.Code, dupOutage.Body.String())
			}
			assertErrorCode(t, dupOutage.Body.String(), "duplicate_request_id")
			if admits, _, _ := coord.counts(); admits != admitsBefore {
				close(release)
				t.Fatalf("duplicates reached routed admission: admits %d -> %d", admitsBefore, admits)
			}
			coord.set(func(c *offlineCoordinator) { c.admitMode = "" })

			close(release)
			if rec := <-first; rec.Code != http.StatusOK {
				t.Fatalf("first request status=%d body=%s", rec.Code, rec.Body.String())
			}
			if n := hits.Load(); n != 1 {
				t.Fatalf("upstream hits=%d want 1", n)
			}
			if n := countQuotaReservations(t, h, "acct-dup"); n != 0 {
				t.Fatalf("routed requests wrote %d quota_reservations rows, want 0", n)
			}
			// The id is free in this gateway once the request ends: the
			// coordinator's routed hold, not a local row, refuses a replay
			// (TestRouterBackendAuditRemediationSuite covers that 409).
			h.srv.routedInflight.mu.Lock()
			left := len(h.srv.routedInflight.keys)
			h.srv.routedInflight.mu.Unlock()
			if left != 0 {
				t.Fatalf("in-flight set kept %d keys after the request ended", left)
			}
		})
	}
}

// TestRoutedRequestIDUsedByLocalReservationRefused: an id the account
// already used on a local-reservation path (WS pool, EHBP, relay-blind,
// spillover), active or finished, is refused on the routed path with 409
// before routed admission, as the zero-token claim's conflict used to.
func TestRoutedRequestIDUsedByLocalReservationRefused(t *testing.T) {
	coord := newOfflineCoordinator(t)
	var hits atomic.Int32
	up := offlineUpstream(t, func() { hits.Add(1) })
	h := newOfflineHarness(t, coord, up.URL, "", true)
	h.startup(t)
	handler := h.srv.Handler()
	key := createAccountAndKey(t, h.store, h.cfg, "acct-local")
	now := fixedNow()

	for _, tc := range []struct {
		reqID  string
		settle bool
	}{
		{"5d1c2b3a-4e5f-4a6b-8c7d-9e0f1a2b3c4d", false},
		{"6e2d3c4b-5f60-4b7c-9d8e-0f1a2b3c4d5e", true},
	} {
		if _, err := h.store.ReserveQuota(context.Background(), storage.ReservationRequest{
			AccountID: "acct-local", RequestID: tc.reqID, WindowDate: now.Format("2006-01-02"),
			RequestedTokens: 10, DailyQuota: 1_000_000, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if tc.settle {
			if err := h.store.RefundReservation(context.Background(), "acct-local", tc.reqID, now.Unix()); err != nil {
				t.Fatal(err)
			}
		}
		rec := routedDedupeChat(handler, key, map[string]string{"X-Request-ID": tc.reqID})
		if rec.Code != http.StatusConflict {
			t.Fatalf("id %s (finished=%v) status=%d body=%s", tc.reqID, tc.settle, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), "duplicate_request_id")
	}
	if admits, _, _ := coord.counts(); admits != 0 || hits.Load() != 0 {
		t.Fatalf("refused ids reached admission or upstream: admits=%d hits=%d", admits, hits.Load())
	}
	// A fresh id is served and writes no local row.
	if rec := routedDedupeChat(handler, key, map[string]string{"X-Request-ID": "7f3e4d5c-6071-4c8d-ae9f-1a2b3c4d5e6f"}); rec.Code != http.StatusOK {
		t.Fatalf("fresh id status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countQuotaReservations(t, h, "acct-local"); n != 2 {
		t.Fatalf("quota_reservations rows=%d want the 2 seeded", n)
	}
}

// TestPoolChatRefusesRequestIDOfInFlightRoutedDispatch: a WS-pool chat
// request whose id a routed dispatch of this gateway is running gets 409
// duplicate_request_id after its own hold commits, the hold is refunded and
// nothing reaches upstream (the other half of the routed claim-then-read
// ordering). Once the routed dispatch ends, a fresh request is served.
func TestPoolChatRefusesRequestIDOfInFlightRoutedDispatch(t *testing.T) {
	var upstream atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstream.Add(1)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_inflight_routed",
			"object":"chat.completion",
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`), nil
	})}
	var srv *Server
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Quotas.AccountConcurrency = 4
	}, WithHTTPClient(client), func(s *Server) { srv = s })
	const account = "acct_inflight_routed"
	key := createAccountAndKey(t, store, cfg, account)

	reqID := newUUID()
	inflight := routedInflightKey(account, reqID)
	if !srv.routedInflight.claim(inflight) {
		t.Fatal("claim")
	}
	before := gatewaySettlementSnapshot(t, dbPath, account)
	body := `{"model":"llama","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	resp := postChat(t, h, key, body, map[string]string{"X-Request-ID": reqID})
	if resp.Code != http.StatusConflict {
		t.Fatalf("pool request during routed dispatch status=%d body=%s, want 409", resp.Code, resp.Body.String())
	}
	assertErrorCode(t, resp.Body.String(), "duplicate_request_id")
	if n := upstream.Load(); n != 0 {
		t.Fatalf("refused request reached upstream %d times", n)
	}
	after := gatewaySettlementSnapshot(t, dbPath, account)
	if after.refundedRows != before.refundedRows+1 || after.activeRows != 0 || after.usageRows != before.usageRows {
		t.Fatalf("hold not refunded: before=%+v after=%+v", before, after)
	}
	srv.routedInflight.release(inflight)

	if fresh := postChat(t, h, key, body, distinctRequestID(nil)); fresh.Code != http.StatusOK {
		t.Fatalf("fresh id status=%d body=%s", fresh.Code, fresh.Body.String())
	}
}
