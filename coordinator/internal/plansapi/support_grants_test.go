package plansapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func TestInternalSupportGrants(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	store.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{
		MaxActiveSubscribers: 20,
		RevocationEnabled:    true,
	})
	for i := 1; i <= 6; i++ {
		if err := store.SyncAccountGoogle(ctx, fmt.Sprintf("acct_sg_%d", i), fmt.Sprintf("400%d", i), now); err != nil {
			t.Fatal(err)
		}
	}

	const gwTok = "gw-service-token-1234567890abcdef"
	h := NewSupportGrantsHandler(SupportGrantsDeps{
		GatewayServiceToken: gwTok,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	creditBody := `{"account_id":"acct_sg_1","amount_usd":25,"note":"apology","idempotency_key":"sg-c-1"}`
	if rec := do(http.MethodPost, InternalSupportCreditGrantPath, "wrong", creditBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, InternalSupportCreditGrantPath, gwTok, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, InternalSupportCreditGrantPath, gwTok, strings.Replace(creditBody, ":25", ":26", 1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("over cap = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, InternalSupportCreditGrantPath, gwTok, creditBody); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":false`) {
		t.Fatalf("first credit = %d %s", rec.Code, rec.Body)
	}
	for i := 2; i <= 4; i++ {
		b := fmt.Sprintf(`{"account_id":"acct_sg_1","amount_usd":25,"note":"apology","idempotency_key":"sg-c-%d"}`, i)
		if rec := do(http.MethodPost, InternalSupportCreditGrantPath, gwTok, b); rec.Code != http.StatusOK {
			t.Fatalf("credit %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := do(http.MethodPost, InternalSupportCreditGrantPath, gwTok, `{"account_id":"acct_sg_1","amount_usd":1,"note":"over","idempotency_key":"sg-c-5"}`); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "daily_limit_exceeded") {
		t.Fatalf("5th credit = %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, InternalSupportCreditGrantPath, gwTok, creditBody); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":true`) {
		t.Fatalf("replay credit = %d %s", rec.Code, rec.Body)
	}

	// Unlimited grants capped at 5/24h.
	for i := 1; i <= 5; i++ {
		b := fmt.Sprintf(`{"account_id":"acct_sg_%d","note":"vip","idempotency_key":"sg-u-%d"}`, i, i)
		if rec := do(http.MethodPost, InternalSupportUnlimitedGrantPath, gwTok, b); rec.Code != http.StatusOK {
			t.Fatalf("unlimited %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := do(http.MethodPost, InternalSupportUnlimitedGrantPath, gwTok, `{"account_id":"acct_sg_6","note":"over","idempotency_key":"sg-u-6"}`); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "daily_limit_exceeded") {
		t.Fatalf("6th unlimited = %d %s", rec.Code, rec.Body)
	}
}
