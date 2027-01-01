package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestAdmitDepositTx(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	newServer := func() *Server { return &Server{now: func() time.Time { return now }} }
	submit := func(s *Server, account, ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-tx", nil)
		req.RemoteAddr = ip + ":1234"
		rec := httptest.NewRecorder()
		s.admitDepositTx(rec, req, account)
		return rec
	}
	t.Run("account per minute", func(t *testing.T) {
		s := newServer()
		for i := range depositTxAccountRPM {
			if rec := submit(s, "acct_a", "192.0.2.1"); rec.Code != http.StatusOK {
				t.Fatalf("request %d: status %d", i+1, rec.Code)
			}
		}
		rec := submit(s, "acct_a", "192.0.2.1")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("over the limit: status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
		}
		if rec := submit(s, "acct_b", "192.0.2.2"); rec.Code != http.StatusOK {
			t.Fatalf("another account: status %d", rec.Code)
		}
		now = now.Add(time.Minute)
		if rec := submit(s, "acct_a", "192.0.2.1"); rec.Code != http.StatusOK {
			t.Fatalf("a minute later: status %d", rec.Code)
		}
	})
	t.Run("IPv6 network per minute", func(t *testing.T) {
		s, refused := newServer(), 0
		for i := range depositTxIPRPM + 5 {
			if submit(s, fmt.Sprintf("acct_%d", i), fmt.Sprintf("[2001:db8::%x]", i+1)).Code == http.StatusTooManyRequests {
				refused++
			}
		}
		if refused != 5 {
			t.Fatalf("refused %d requests from one /64, want 5", refused)
		}
	})
	t.Run("account per day", func(t *testing.T) {
		s, admitted := newServer(), 0
		for range 12 * 60 { // every 2 seconds for 24 minutes
			if submit(s, "acct_a", "192.0.2.1").Code == http.StatusOK {
				admitted++
			}
			now = now.Add(2 * time.Second)
		}
		if admitted < depositTxAccountPerDay || admitted > depositTxAccountPerDay+6 {
			t.Fatalf("admitted %d, want about %d", admitted, depositTxAccountPerDay)
		}
	})
	t.Run("changing addresses does not reset an account", func(t *testing.T) {
		s, admitted := newServer(), 0
		for i := range 2 * requestRateMaxBuckets {
			if submit(s, fmt.Sprintf("acct_%d", i%8), fmt.Sprintf("[2001:db8:0:%x::1]", i)).Code == http.StatusOK {
				admitted++
			}
			now = now.Add(time.Second)
		}
		// 8 full daily allowances, and what comes back in the 2.3 hours.
		if most := 8 * (depositTxAccountPerDay + 30); admitted > most {
			t.Fatalf("admitted %d submissions from 8 accounts, want at most %d", admitted, most)
		}
	})
}

func TestDepositTxLimitAppliesOnlyToItsRoute(t *testing.T) {
	forwarded := map[string]int{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		forwarded[r.URL.Path]++
		return responseWithBody(http.StatusAccepted, http.Header{"Content-Type": []string{"application/json"}}, `{"status":"pending"}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(*config.Config) {})
	key := createAccountAndKey(t, store, cfg, "acct_deposit_limit")
	post := func(route string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/balance/"+route, strings.NewReader(`{"rail":"tron_trc20"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	last := 0
	for range depositTxAccountRPM + 10 {
		last = post("deposit-tx")
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("deposit-tx over the limit: status %d, want 429", last)
	}
	if n := forwarded["/internal/prepaid/deposit-tx"]; n < depositTxAccountRPM || n >= depositTxAccountRPM+10 {
		t.Fatalf("forwarded %d submissions, want about %d", n, depositTxAccountRPM)
	}
	if code := post("deposit-intent"); code != http.StatusAccepted {
		t.Fatalf("deposit-intent: status %d, want it unaffected", code)
	}
}
