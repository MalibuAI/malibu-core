package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-052: a key issued without a sign-in has no free quota, reaches the
// coordinator once it paid in, and is refused locally before that.
func TestPrepaidAccountPaysFromItsBalance(t *testing.T) {
	var paths []string
	chatStatus, funding := http.StatusOK, "allowance"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/topup":
			if !isPrepaidAccount(r.Header.Get(prepaidAccountHeader)) || r.URL.Query().Get("amount") != "5" ||
				!strings.HasSuffix(r.Header.Get(prepaidResourceHeader), "/v1/balance/topup?amount=5") {
				t.Errorf("topup url %s headers %v", r.URL, r.Header)
			}
			if r.Header.Get("PAYMENT-SIGNATURE") == "" {
				jsonHeader.Set("PAYMENT-REQUIRED", "terms")
				return responseWithBody(http.StatusPaymentRequired, jsonHeader, `{"x402Version":2}`), nil
			}
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000","payment":"credited"}`), nil
		case "/internal/prepaid/balance":
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"0.000000"}`), nil
		}
		if r.Header.Get(allowanceRequiredHeader) != "1" {
			t.Error("a prepaid account was sent on free quota")
		}
		if chatStatus != http.StatusOK {
			h := markedNoProviderHeaders()
			return responseWithBody(chatStatus, h, `{"error":{"code":"insufficient_balance","message":"low","type":"insufficient_quota"}}`), nil
		}
		return responseWithBody(http.StatusOK, allowanceOKHeaders(funding, "0"), retryChatSuccessBody), nil
	})}
	h, _, _, _ := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })

	do := func(method, path, key, payment string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if payment != "" {
			req.Header.Set("PAYMENT-SIGNATURE", payment)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodPost, "/v1/balance/account", "", "")
	var created struct {
		Key string `json:"api_key"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Key == "" {
		t.Fatalf("create status %d body %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/balance", created.Key, ""); rec.Code != http.StatusOK {
		t.Fatalf("balance status %d body %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/balance", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("balance without a key: %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/v1/balance/topup?amount=5", created.Key, ""); rec.Code != http.StatusPaymentRequired || rec.Header().Get("PAYMENT-REQUIRED") != "terms" {
		t.Fatalf("terms status %d headers %v", rec.Code, rec.Header())
	}
	before := len(paths)
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000300"}); rec.Code != http.StatusTooManyRequests || len(paths) != before {
		t.Fatalf("unpaid chat status %d, hops %v", rec.Code, paths[before:])
	}
	if rec := do(http.MethodPost, "/v1/balance/topup?amount=5", created.Key, "signed"); rec.Code != http.StatusOK {
		t.Fatalf("topup status %d body %s", rec.Code, rec.Body)
	}
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000301"}); rec.Code != http.StatusOK {
		t.Fatalf("paid chat status %d body %s", rec.Code, rec.Body)
	}
	chatStatus = http.StatusPaymentRequired
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000302"}); rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "insufficient_balance") {
		t.Fatalf("refused chat status %d body %s", rec.Code, rec.Body)
	}
	if used := dailyTokensUsed(t, h, created.Key); used != 0 {
		t.Fatalf("daily_tokens_used %v", used)
	}
	// A coordinator that serves without funding knows no balance: the refusal
	// above kept the account going, this answer stops it.
	chatStatus, funding = http.StatusOK, "quota"
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000303"}); rec.Code != http.StatusOK {
		t.Fatalf("unfunded chat status %d", rec.Code)
	}
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000304"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("chat after an unfunded answer: %d", rec.Code)
	}
}

func TestPrepaidTronRailForwarding(t *testing.T) {
	var gotIntentBody, gotTxBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/deposit-intent":
			gotIntentBody = string(raw)
			return responseWithBody(http.StatusCreated, jsonHeader, `{"rail":"tron_trc20","deposit_address":"TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH","status":"open"}`), nil
		case "/internal/prepaid/deposit-tx":
			gotTxBody = string(raw)
			return responseWithBody(http.StatusOK, jsonHeader, `{"status":"credited","rail":"tron_trc20","credited_usdt":"10.000000"}`), nil
		default:
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"0.000000","deposit_rails":["base_usdc","tron_trc20"]}`), nil
		}
	})}
	h, _, _, _ := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })

	// Create a prepaid account + API key.
	createReq := httptest.NewRequest(http.MethodPost, "/v1/balance/account", nil)
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	var created struct {
		Key string `json:"api_key"`
	}
	if createRec.Code != http.StatusCreated || json.Unmarshal(createRec.Body.Bytes(), &created) != nil {
		t.Fatalf("create account: %d %s", createRec.Code, createRec.Body)
	}

	// POST /v1/balance/deposit-intent with rail: "tron_trc20".
	intentReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-intent", strings.NewReader(`{"rail":"tron_trc20"}`))
	intentReq.Header.Set("Authorization", "Bearer "+created.Key)
	intentReq.Header.Set("Content-Type", "application/json")
	intentRec := httptest.NewRecorder()
	h.ServeHTTP(intentRec, intentReq)
	if intentRec.Code != http.StatusCreated || !strings.Contains(gotIntentBody, `"rail":"tron_trc20"`) {
		t.Fatalf("deposit-intent status=%d forwarded=%q body=%s", intentRec.Code, gotIntentBody, intentRec.Body)
	}

	// POST /v1/balance/deposit-tx with rail: "tron_trc20".
	txPayload := `{"rail":"tron_trc20","tx_hash":"` + strings.Repeat("a", 64) + `"}`
	txReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-tx", strings.NewReader(txPayload))
	txReq.Header.Set("Authorization", "Bearer "+created.Key)
	txReq.Header.Set("Content-Type", "application/json")
	txRec := httptest.NewRecorder()
	h.ServeHTTP(txRec, txReq)
	if txRec.Code != http.StatusOK || !strings.Contains(gotTxBody, `"rail":"tron_trc20"`) || !strings.Contains(gotTxBody, `"tx_hash"`) {
		t.Fatalf("deposit-tx status=%d forwarded=%q body=%s", txRec.Code, gotTxBody, txRec.Body)
	}
}
