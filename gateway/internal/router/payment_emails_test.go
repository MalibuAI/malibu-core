package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestLookupPaymentRecipientIgnoresMarketingOptOut(t *testing.T) {
	h, store, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
		c.Notifications.Enabled = false
	})
	_ = h
	ctx := context.Background()
	now := fixedNow()

	// Create active account opted OUT of marketing emails (quota_refill_enabled=0).
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID: "acct_optout", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{
		AccountID: "acct_optout", Provider: "github", ProviderUserID: "gh_optout", Email: "buyer@example.com", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetQuotaRefillEnabled(ctx, "acct_optout", false, now); err != nil {
		t.Fatal(err)
	}

	// Blocked account must be skipped.
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID: "acct_susp", Status: "blocked", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{
		AccountID: "acct_susp", Provider: "github", ProviderUserID: "gh_susp", Email: "susp@example.com", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{store: store}
	rec, err := srv.lookupPaymentRecipient(ctx, "acct_optout", true)
	if err != nil || !rec.Eligible || rec.Email != "buyer@example.com" {
		t.Fatalf("opted-out buyer should still receive receipt: rec=%+v err=%v", rec, err)
	}
	susp, err := srv.lookupPaymentRecipient(ctx, "acct_susp", true)
	if err != nil || susp.Eligible {
		t.Fatalf("blocked buyer must be skipped: rec=%+v err=%v", susp, err)
	}
}

func TestAdminNotificationStatsIncludesPaymentEmails(t *testing.T) {
	h, store, _, _ := newTestHarnessConfig(t, &countingOAuth{}, nil)
	ctx := context.Background()
	now := fixedNow() // 2026-05-29
	if ok, err := store.ClaimPaymentEmail(ctx, "prepaid:stripe:tx:stripe:pi_1", storage.EmailTemplatePaymentTopUpConfirmed, "acct_p", "2026-05-29", now); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if err := store.FinishPaymentEmail(ctx, "prepaid:stripe:tx:stripe:pi_1", storage.EmailTemplatePaymentTopUpConfirmed, storage.EmailStatusSent, "msg_pay_1", now); err != nil {
		t.Fatalf("finish: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/notifications/stats", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Days []struct {
			Templates map[string]map[string]int `json:"templates"`
		} `json:"days"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.Days[0].Templates[storage.EmailTemplatePaymentTopUpConfirmed]["sent"]; got != 1 {
		t.Fatalf("payment_topup_confirmed sent = %d, want 1", got)
	}
}
