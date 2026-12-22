package router

import (
	"github.com/augstar/macprovider-gateway/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A declared Content-Length over the read limit is refused before the body
// is read or the account's request rate is charged.
func TestChatRefusesOversizeDeclaredLengthBeforeReadingBody(t *testing.T) {
	dispatches := 0
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) { c.Quotas.AccountRequestRatePerSecond = 1 }, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dispatches++
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, retryChatSuccessBody), nil
	})}))
	key := createAccountAndKey(t, store, cfg, "acct_prebody_413")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.ContentLength = 1 << 40
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d body %s, want 413", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "request_too_large")
	if dispatches != 0 {
		t.Fatalf("dispatches = %d, want 0", dispatches)
	}

	// The refused request did not use the account's request rate.
	ok := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
	ok.Header.Set("Authorization", "Bearer "+key)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, ok)
	if okRec.Code != http.StatusOK {
		t.Fatalf("follow-up status %d body %s, want 200", okRec.Code, okRec.Body.String())
	}
	// The bucket holds one request per second (frozen test clock): the next
	// request is refused, so the 200 above proves the 413 spent nothing.
	again := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"model-a","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
	again.Header.Set("Authorization", "Bearer "+key)
	againRec := httptest.NewRecorder()
	h.ServeHTTP(againRec, again)
	if againRec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status %d, want 429 (rate bucket live)", againRec.Code)
	}
}
