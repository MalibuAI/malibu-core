package plansapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

// The customer routes answer a refused plan with one code each.
func TestPlanNotRenewedCode(t *testing.T) {
	h := &Handler{deps: Deps{Logger: zerolog.Nop()}}
	for name, write := range map[string]func(http.ResponseWriter, string, string, error){"card": h.writeCardError, "pass": h.writePassError} {
		rec := httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrPlanNotRenewed)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"plan_not_renewed"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		rec = httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrSubscriptionsUnavailable)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"subscriptions_unavailable"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// Both grant routes refuse a stopped account with a status that the gateway
// passes on to support staff.
func TestGrantRoutesRefuseStoppedAccount(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	store.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{MaxActiveSubscribers: 20, RevocationEnabled: true})
	for i, acct := range []string{"acct_ban", "acct_lock"} {
		if err := store.SyncAccountGoogle(ctx, acct, fmt.Sprintf("800%d", i), now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.BanSubscriptions(ctx, "acct_ban", "terms", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockPlanRenewal(ctx, "acct_lock", "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", now); err != nil {
		t.Fatal(err)
	}
	const token = "gw-service-token-1234567890abcdef"
	clock := func() time.Time { return now }
	for path, h := range map[string]http.Handler{
		AdminUnlimitedGrantPath:           NewUnlimitedGrantHandler(AdminDeps{OperatorKey: token, Store: store, Logger: zerolog.Nop(), Now: clock}),
		InternalSupportUnlimitedGrantPath: NewSupportGrantsHandler(SupportGrantsDeps{GatewayServiceToken: token, Store: store, Logger: zerolog.Nop(), Now: clock}),
	} {
		for acct, code := range map[string]string{"acct_ban": "subscriptions_unavailable", "acct_lock": "plan_not_renewed"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"account_id":"`+acct+`","note":"n","idempotency_key":"k"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"`+code+`"`) {
				t.Fatalf("%s %s: %d %s", path, acct, rec.Code, rec.Body)
			}
		}
	}
}

func getNotices(store *billing.Store, clock func() time.Time, method, key, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, PlanNonRenewalNoticesPath+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	NewPlanNonRenewalNoticesHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock}).ServeHTTP(rec, req)
	return rec
}

func TestPlanNonRenewalNoticesRoute(t *testing.T) {
	store := openTestBillingStore(t)
	clock := func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		method, key, query string
		want               int
	}{
		{http.MethodGet, "wrong", "", 401}, {http.MethodPost, "gw-tok", "", 405}, {http.MethodGet, "gw-tok", "?limit=0", 400},
		{http.MethodGet, "gw-tok", "?limit=501", 400}, {http.MethodGet, "gw-tok", "?after_id=-1", 400}, {http.MethodGet, "gw-tok", "", 200},
	} {
		if rec := getNotices(store, clock, tc.method, tc.key, tc.query); rec.Code != tc.want || (tc.want == 200 && !strings.Contains(rec.Body.String(), `"notices":[]`)) {
			t.Fatalf("%+v: %d %s", tc, rec.Code, rec.Body)
		}
	}
}
