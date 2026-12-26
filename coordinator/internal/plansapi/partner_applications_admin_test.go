package plansapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestPartnerApplicationsAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	h := NewPartnersAdminHandler(PartnersAdminDeps{OperatorKey: "op-secret", Store: store, PayableAfterDays: 120, Logger: zerolog.Nop(), Now: func() time.Time { return at }})
	const base = AdminPartnersPath + "/applications"
	want := func(method, path, body string, code int, text string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer op-secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != code || !strings.Contains(rec.Body.String(), text) {
			t.Fatalf("%s %s: got %d %s, want %d %s", method, path, rec.Code, rec.Body, code, text)
		}
	}
	for _, acct := range []string{"acct_a", "acct_b"} {
		if _, err := store.SubmitPartnerApplication(context.Background(), acct, billing.PartnerApplicationForm{
			Path: billing.PartnerPathUnlimited, Company: "Bot Co", Contact: "@botco", Description: "Channel",
			ExpectedVolume: "50", Promotion: "Video", TermsVersion: "v1",
		}, at); err != nil {
			t.Fatal(err)
		}
	}
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodPost, base+"/1/approve", strings.NewReader(`{}`)))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", unauth.Code)
	}

	want(http.MethodGet, base+"?status=in_review", "", http.StatusOK, `"account_id":"acct_a"`)
	want(http.MethodGet, base+"?before=2", "", http.StatusOK, `"id":1`)
	want(http.MethodGet, base+"?status=x", "", http.StatusBadRequest, "invalid_application")
	want(http.MethodGet, base+"?before=-1", "", http.StatusBadRequest, "invalid_application")

	const agreed = `{"code":"botco","unlimited_share_bps":1500,"attribution_term_days":180,"decided_by":"op","note":"call"}`
	want(http.MethodPost, base+"/1/approve", `{"code":"botco","decided_by":"op"}`, http.StatusBadRequest, "invalid_partner")
	want(http.MethodPost, base+"/1/approve", `{"code":"botco","unlimited_share_bps":0,"attribution_term_days":180,"decided_by":"op"}`, http.StatusBadRequest, "1-5000 bps")
	want(http.MethodPost, base+"/9/approve", agreed, http.StatusNotFound, "application_not_found")
	want(http.MethodPost, base+"/x/reject", `{"decided_by":"op"}`, http.StatusNotFound, "application_not_found")
	want(http.MethodGet, base+"/1/approve", "", http.StatusMethodNotAllowed, "method_not_allowed")
	want(http.MethodPost, base+"/1/delete", "", http.StatusNotFound, "not_found")
	want(http.MethodPost, base+"/1/approve", agreed, http.StatusOK, `"status":"approved"`)
	want(http.MethodPost, base+"/1/approve", agreed, http.StatusOK, `"unlimited_share_bps":1500`)
	want(http.MethodPost, base+"/1/reject", `{"decided_by":"op"}`, http.StatusConflict, "application_not_in_review")
	want(http.MethodPost, base+"/2/approve", agreed, http.StatusConflict, "partner_exists")
	want(http.MethodPost, base+"/2/reject", `{"decided_by":"op","note":"later"}`, http.StatusOK, `"status":"rejected"`)
	want(http.MethodGet, AdminPartnersPath, "", http.StatusOK, `"code":"botco"`)
	want(http.MethodPatch, base, `{}`, http.StatusMethodNotAllowed, "method_not_allowed")
	want(http.MethodGet, base+"/statement", "", http.StatusNotFound, "not_found")
}
