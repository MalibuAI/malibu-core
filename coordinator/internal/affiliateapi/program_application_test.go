package affiliateapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func TestProgramApplicationRoutes(t *testing.T) {
	const path = "/internal/affiliate/program/application"
	const form = `{"path":"unlimited","company":"Bot Co","contact":"@botco","description":"Video channel","expected_volume":"50 customers","promotion":"Weekly video","terms_version":"v1"}`
	post := func(h *Handler, acct, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(AccountIDHeader, acct)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	want := func(rec *httptest.ResponseRecorder, code int, text string) {
		t.Helper()
		if rec.Code != code || !strings.Contains(rec.Body.String(), text) {
			t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, code, text)
		}
	}

	off, _, _ := newProgramTestHandler(t, false)
	want(doProgramReq(off, path, "acct_a"), http.StatusNotFound, "not_found")
	want(post(off, "acct_a", form), http.StatusNotFound, "not_found")

	h, store, now := newProgramTestHandler(t, true)
	// Closed by default.
	want(doProgramReq(h, path, "acct_a"), http.StatusOK, `"open":false`)
	want(post(h, "acct_a", form), http.StatusForbidden, "applications_closed")

	h.deps.PartnerApplicationTermsVersion = "v1"
	want(doProgramReq(h, path, "acct_a"), http.StatusOK, `"applications":[]`)
	want(post(h, "acct_a", strings.Replace(form, `"v1"`, `"v0"`, 1)), http.StatusConflict, "terms_not_accepted")
	want(post(h, "acct_a", strings.Replace(form, `"Bot Co"`, `""`, 1)), http.StatusBadRequest, "invalid_application")
	want(post(h, "acct_a", strings.Replace(form, `{`, `{"status":"approved",`, 1)), http.StatusBadRequest, "invalid_json")
	want(post(h, "acct_a", form+` {"status":"approved"}`), http.StatusBadRequest, "invalid_json")
	want(post(h, "acct_a", form), http.StatusOK, `"status":"in_review"`)
	want(post(h, "acct_a", form), http.StatusConflict, "application_exists")

	apps, err := store.ListPartnerApplications(context.Background(), "", 0)
	if err != nil || len(apps) != 1 {
		t.Fatal(apps, err)
	}
	if _, err := store.RejectPartnerApplication(context.Background(), apps[0].ID, "operator-name", "internal remark", now); err != nil {
		t.Fatal(err)
	}
	rec := doProgramReq(h, path, "acct_a")
	want(rec, http.StatusOK, `"status":"rejected"`)
	for _, private := range []string{"operator-name", "internal remark", "decided_by", "decision_note", "account_id"} {
		if strings.Contains(rec.Body.String(), private) {
			t.Fatalf("applicant sees %q: %s", private, rec.Body)
		}
	}
	// Another account sees nothing of it.
	want(doProgramReq(h, path, "acct_b"), http.StatusOK, `"applications":[]`)

	if _, err := store.CreatePartner(context.Background(), billing.Partner{Code: "acme", AccountID: "acct_c", UnlimitedShareBps: 1000, AttributionTermDays: 90, Enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	want(post(h, "acct_c", form), http.StatusConflict, "already_partner")
}
