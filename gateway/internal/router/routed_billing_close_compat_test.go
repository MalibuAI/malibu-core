package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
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

func TestRoutedCloseCachedTokensFollowTheAdmitHitRate(t *testing.T) {
	cases := []struct {
		cached, hitRate, want int64
	}{
		{6, 0, 0},  // old coordinator admit: no hit rate, field omitted
		{6, -1, 0}, // nonsense rate treated as none
		{6, 12, 6}, // current coordinator: count sent
		{0, 12, 0},
		{-3, 12, 0},
	}
	for _, tc := range cases {
		if got := routedCloseCachedTokens(tc.cached, tc.hitRate); got != tc.want {
			t.Fatalf("routedCloseCachedTokens(%d, %d)=%d want %d", tc.cached, tc.hitRate, got, tc.want)
		}
		raw, _ := json.Marshal(routedBillingCloseRequest{HoldID: "h", CachedPromptTokens: routedCloseCachedTokens(tc.cached, tc.hitRate)})
		if sent := strings.Contains(string(raw), "cached_prompt_tokens"); sent != (tc.want > 0) {
			t.Fatalf("cached=%d rate=%d: field sent=%v body=%s", tc.cached, tc.hitRate, sent, raw)
		}
	}
}

// The journal redrive: a record from before the rate was journaled (nil)
// keeps its recorded cached count; a journaled 0 omits it; >0 sends it.
func TestRoutedCloseRedriveAppliesTheCachedTokenRule(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		mu.Lock()
		bodies = append(bodies, body.String())
		mu.Unlock()
		if err := strictDecode(t, body.Bytes(), new(currentBillingCloseRequest)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "invalid_request_body"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
	}))
	t.Cleanup(srv.Close)
	s := newCoordinatorTLSServer(t, func(c *config.Config) { c.Coordinator.BuyerURL = srv.URL })
	lastBody := func() string {
		mu.Lock()
		defer mu.Unlock()
		return bodies[len(bodies)-1]
	}

	var legacy journal.Record
	legacyLine := `{"v":1,"kind":"effect","account_id":"a","request_id":"r1","effect":"routed_close","routed_hold_id":"rh_old","prompt_tokens":10,"completion_tokens":4,"routed_cached_prompt_tokens":6,"routed_settle_reason":"completed"}`
	if err := json.Unmarshal([]byte(legacyLine), &legacy); err != nil || legacy.Version != journal.RecordVersion || legacy.RoutedPromptCacheHitRatePerMtok != nil {
		t.Fatalf("legacy journal record decode: %+v %v", legacy, err)
	}
	cases := []struct {
		name     string
		rate     *int64
		wantSent bool
	}{
		{"legacy record without the rate", nil, true},
		{"journaled zero rate", ptrInt64(0), false},
		{"journaled nonzero rate", ptrInt64(12), true},
	}
	for i, tc := range cases {
		rec := legacy
		rec.RequestID = fmt.Sprintf("r%d", i)
		rec.RoutedHoldID = fmt.Sprintf("rh_%d", i)
		rec.RoutedPromptCacheHitRatePerMtok = tc.rate
		if res, err := s.redriveRoutedCloseEffect(context.Background(), s.journal, rec); err != nil || res != journal.RecoveredSettled {
			t.Fatalf("%s: redrive %q %v", tc.name, res, err)
		}
		body := lastBody()
		if sent := strings.Contains(body, `"cached_prompt_tokens":6`); sent != tc.wantSent {
			t.Fatalf("%s: cached count sent=%v want %v: %s", tc.name, sent, tc.wantSent, body)
		}
		if !tc.wantSent && strings.Contains(body, "cached_prompt_tokens") {
			t.Fatalf("%s: field present: %s", tc.name, body)
		}
	}
}

// A new record writes the rate even when it is 0, and reads back non-nil.
func TestRoutedCloseJournalRecordKeepsAZeroRate(t *testing.T) {
	rec := journal.Record{Version: journal.RecordVersion, Kind: journal.KindEffect, Effect: journal.EffectRoutedClose,
		RoutedHoldID: "rh", RoutedCachedPromptTokens: 6, RoutedPromptCacheHitRatePerMtok: ptrInt64(0)}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"routed_prompt_cache_hit_rate_per_mtok":0`) {
		t.Fatalf("zero rate not written: %s", raw)
	}
	var back journal.Record
	if err := json.Unmarshal(raw, &back); err != nil || back.RoutedPromptCacheHitRatePerMtok == nil || *back.RoutedPromptCacheHitRatePerMtok != 0 {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	// A gateway that still has the plain int64 field reads the number.
	var older struct {
		Rate int64 `json:"routed_prompt_cache_hit_rate_per_mtok,omitempty"`
	}
	if err := json.Unmarshal(raw, &older); err != nil {
		t.Fatalf("older reader: %v", err)
	}
}
