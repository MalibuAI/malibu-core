package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// preCacheBillingCloseRequest is the coordinator's close body before
// prompt-cache-hit billing (#102), decoded with DisallowUnknownFields.
type preCacheBillingCloseRequest struct {
	HoldID           string `json:"hold_id"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	UseBound         bool   `json:"use_bound"`
	SettleReason     string `json:"settle_reason"`
}

// currentBillingCloseRequest is the coordinator's close body since #102.
type currentBillingCloseRequest struct {
	HoldID             string `json:"hold_id"`
	PromptTokens       int64  `json:"prompt_tokens"`
	CachedPromptTokens int64  `json:"cached_prompt_tokens"`
	CompletionTokens   int64  `json:"completion_tokens"`
	UseBound           bool   `json:"use_bound"`
	SettleReason       string `json:"settle_reason"`
}

func strictDecode(t *testing.T, raw []byte, out any) error {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func TestRoutedBillingCloseOmitsZeroCachedTokens(t *testing.T) {
	raw, err := json.Marshal(routedBillingCloseRequest{HoldID: "rh_1", PromptTokens: 10, CompletionTokens: 4, SettleReason: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cached_prompt_tokens") {
		t.Fatalf("zero cached_prompt_tokens was sent: %s", raw)
	}
	var old preCacheBillingCloseRequest
	if err := strictDecode(t, raw, &old); err != nil {
		t.Fatalf("pre-#102 coordinator body rejected: %v", err)
	}
	if old != (preCacheBillingCloseRequest{HoldID: "rh_1", PromptTokens: 10, CompletionTokens: 4, SettleReason: "completed"}) {
		t.Fatalf("decoded %+v", old)
	}
	var cur currentBillingCloseRequest
	if err := strictDecode(t, raw, &cur); err != nil || cur.CachedPromptTokens != 0 {
		t.Fatalf("current coordinator decode: %+v %v", cur, err)
	}
}

func TestRoutedBillingCloseSendsNonzeroCachedTokens(t *testing.T) {
	raw, err := json.Marshal(routedBillingCloseRequest{HoldID: "rh_1", PromptTokens: 10, CachedPromptTokens: 6, CompletionTokens: 4, SettleReason: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"cached_prompt_tokens":6`) {
		t.Fatalf("nonzero cached_prompt_tokens missing: %s", raw)
	}
	var cur currentBillingCloseRequest
	if err := strictDecode(t, raw, &cur); err != nil || cur.CachedPromptTokens != 6 || cur.PromptTokens != 10 {
		t.Fatalf("current coordinator decode: %+v %v", cur, err)
	}
}

// The admit body is already the pre-#102 shape (key_id was omitempty there too).
func TestRoutedBillingAdmitDecodesOnPreCacheCoordinator(t *testing.T) {
	type preCacheAdmitRequest struct {
		AccountID            string `json:"account_id"`
		RequestID            string `json:"request_id"`
		Model                string `json:"model"`
		Funding              string `json:"funding"`
		Day                  string `json:"day"`
		MaxPromptTokensBound int64  `json:"max_prompt_tokens_bound"`
		MaxOutputTokensBound int64  `json:"max_output_tokens_bound"`
		KeyID                string `json:"key_id,omitempty"`
	}
	raw, err := json.Marshal(routedBillingAdmitRequest{AccountID: "a", RequestID: "r", Model: "m", Funding: "prepaid", Day: "2026-12-10", MaxPromptTokensBound: 1, MaxOutputTokensBound: 2, KeyID: "k"})
	if err != nil {
		t.Fatal(err)
	}
	var old preCacheAdmitRequest
	if err := strictDecode(t, raw, &old); err != nil {
		t.Fatalf("pre-#102 coordinator admit body rejected: %v", err)
	}
}

// closeRoutedBilling (also used by the settlement journal redrive) reaches a
// coordinator that decodes the close strictly with the pre-#102 struct.
func TestRoutedBillingCloseAcceptedByPreCacheCoordinator(t *testing.T) {
	var got preCacheBillingCloseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		if r.URL.Path != routedBillingClosePath || strictDecode(t, body.Bytes(), &got) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "invalid_request_body"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
	}))
	t.Cleanup(srv.Close)
	s := newCoordinatorTLSServer(t, func(c *config.Config) { c.Coordinator.BuyerURL = srv.URL })
	for _, req := range []routedBillingCloseRequest{
		{HoldID: "rh_1", PromptTokens: 10, CompletionTokens: 4, SettleReason: "completed"},
		// The journal's crash-recovery redrive body (redriveRoutedDispatchEffect).
		{HoldID: "rh_2", UseBound: true, SettleReason: "crash_recovery"},
	} {
		if herr := s.closeRoutedBilling(context.Background(), req); herr != nil {
			t.Fatalf("close %s rejected: %+v", req.HoldID, herr)
		}
		if got.HoldID != req.HoldID {
			t.Fatalf("coordinator decoded %+v", got)
		}
	}
}
