package plansapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestUnlimitedNudgeHandler(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	token := "svc-token-test"

	h := NewUnlimitedNudgeHandler(UnlimitedNudgeDeps{
		GatewayServiceToken: token,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	do := func(method, path, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unauthorized.
	if rec := do(http.MethodGet, UnlimitedZeroUsageTrialsPath, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: got %d, want 401", rec.Code)
	}
	if rec := do(http.MethodGet, UnlimitedZeroUsageTrialsPath, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth: got %d, want 401", rec.Code)
	}

	// Wrong method.
	if rec := do(http.MethodPost, UnlimitedZeroUsageTrialsPath, token); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: got %d, want 405", rec.Code)
	}

	// Invalid query params.
	for _, bad := range []string{
		"?min_age_minutes=abc",
		"?min_age_minutes=4",
		"?min_age_minutes=200&max_age_minutes=200",
		"?min_age_minutes=200&max_age_minutes=100",
		"?max_age_minutes=2881",
		"?limit=0",
		"?limit=501",
		"?limit=nope",
		"?after_id=-1",
		"?after_id=abc",
	} {
		if rec := do(http.MethodGet, UnlimitedZeroUsageTrialsPath+bad, token); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", bad, rec.Code)
		}
	}

	// Empty list.
	rec := do(http.MethodGet, UnlimitedZeroUsageTrialsPath, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty GET: got %d body=%s", rec.Code, rec.Body.String())
	}
	var emptyOut struct {
		Object string                            `json:"object"`
		Trials []billing.UnlimitedZeroUsageTrial `json:"trials"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyOut); err != nil {
		t.Fatal(err)
	}
	if emptyOut.Object != "list" || emptyOut.Trials == nil || len(emptyOut.Trials) != 0 {
		t.Fatalf("empty response = %+v", emptyOut)
	}

	// Populate one eligible trial and one used trial.
	ctx := context.Background()
	futureEnd := now.Add(20 * time.Hour).UnixMilli()
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: "acct_nudge_1", StripeSubscriptionID: "sub_nudge_1", StripeCustomerID: "cus_1",
		Mode: "trial", Agents: 1, Status: "trialing", TrialEndMs: futureEnd,
	}, now.Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}

	rec = do(http.MethodGet, UnlimitedZeroUsageTrialsPath+"?min_age_minutes=120&max_age_minutes=1080&limit=10", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("populated GET: got %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Object string                            `json:"object"`
		Trials []billing.UnlimitedZeroUsageTrial `json:"trials"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Trials) != 1 || out.Trials[0].ID <= 0 || out.Trials[0].AccountID != "acct_nudge_1" || out.Trials[0].StripeSubscriptionID != "sub_nudge_1" {
		t.Fatalf("populated response = %+v", out)
	}
	// Cursor past the row returns empty slice.
	rec = do(http.MethodGet, UnlimitedZeroUsageTrialsPath+"?after_id="+jsonNumber(out.Trials[0].ID), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("after_id GET: got %d body=%s", rec.Code, rec.Body.String())
	}
	var afterOut struct {
		Trials []billing.UnlimitedZeroUsageTrial `json:"trials"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &afterOut); err != nil {
		t.Fatal(err)
	}
	if afterOut.Trials == nil || len(afterOut.Trials) != 0 {
		t.Fatalf("after_id response = %#v, want empty non-nil slice", afterOut.Trials)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
