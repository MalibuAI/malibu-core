package router

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestLookupPaymentRecipientIgnoresMarketingOptOut(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) { c.Notifications.Enabled = false })
	ctx, now := context.Background(), fixedNow()
	seed := func(id, status, email string) {
		if err := store.CreateAccount(ctx, storage.Account{AccountID: id, Status: status, QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: id, Provider: "github", ProviderUserID: "gh_" + id, Email: email, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	seed("acct_optout", "active", "buyer@example.com")
	_ = store.SetQuotaRefillEnabled(ctx, "acct_optout", false, now)
	seed("acct_susp", "blocked", "susp@example.com")

	srv := &Server{store: store}
	if rec, err := srv.lookupPaymentRecipient(ctx, "acct_optout", true); err != nil || !rec.Eligible || rec.Email != "buyer@example.com" {
		t.Fatalf("optout: %+v %v", rec, err)
	}
	if rec, err := srv.lookupPaymentRecipient(ctx, "acct_susp", true); err != nil || rec.Eligible {
		t.Fatalf("blocked: %+v %v", rec, err)
	}
}

func TestAdminNotificationStatsIncludesPaymentEmails(t *testing.T) {
	h, store, _, _ := newTestHarnessConfig(t, &countingOAuth{}, nil)
	ctx, now := context.Background(), fixedNow()
	if ok, err := store.ClaimPaymentEmail(ctx, "prepaid:stripe:tx:stripe:pi_1", storage.EmailTemplatePaymentTopUpConfirmed, "acct_p", "2026-05-29", now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := store.FinishPaymentEmail(ctx, "prepaid:stripe:tx:stripe:pi_1", storage.EmailTemplatePaymentTopUpConfirmed, storage.EmailStatusSent, "msg_1", now); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/admin/notifications/stats", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out struct {
		Days []struct {
			Templates map[string]map[string]int `json:"templates"`
		} `json:"days"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Days[0].Templates[storage.EmailTemplatePaymentTopUpConfirmed]["sent"] != 1 {
		t.Fatalf("stats: %d %s", rec.Code, rec.Body.String())
	}
}
