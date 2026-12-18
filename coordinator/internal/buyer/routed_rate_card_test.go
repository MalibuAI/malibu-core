package buyer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

func TestValidateRoutedRateCardAgainstFeeds(t *testing.T) {
	candidates := candidateCatalogFeed{
		Version:       "rel-1",
		PolicyVersion: "autotune-policy-v1",
		GeneratedAt:   "2026-07-10T00:00:00Z",
		Source:        "test",
		Rows: map[string]candidateRow{
			"qwen3-8b": {
				ModelID:       "mlx-community/Qwen3-8B-4bit",
				RuntimeStatus: "recommendable",
			},
			"google-gemma-4-26b-a4b-it": {
				ModelID:       "mlx-community/gemma-4-26b-a4b-it-4bit",
				RuntimeStatus: "recommendable",
			},
		},
	}
	candJSON, err := json.Marshal(candidates)
	if err != nil {
		t.Fatal(err)
	}
	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":                   runtimeParityEntry(100, 100, 200),
		"qwen3-8b":                  runtimeParityEntry(500, 500, 1000),
		"google-gemma-4-26b-a4b-it": runtimeParityEntry(700, 700, 1400),
	})
	feeds := runtimeParityFeeds(t, rewards, 1.0)
	feeds.AutotuneCandidatesJSON = candJSON
	feeds.AutotuneCandidatesSig = []byte("sig")

	// Valid routed-only models succeed.
	good := config.RoutedRateCard{
		"grok-4.7":                 runtimeParityEntry(120000, 30000, 600000),
		"deepseek-v4.1-flash-1214": runtimeParityEntry(50000, 10000, 200000),
	}
	if err := ValidateRoutedRateCardAgainstFeeds(feeds, good, rewards.RateCard); err != nil {
		t.Fatalf("valid routed rate card failed: %v", err)
	}

	// Even with no feeds loaded, rewards.RateCard normalized/alias collisions fail closed.
	aliasCollision := config.RoutedRateCard{
		"gemma-4-26b-a4b-it": runtimeParityEntry(1000, 500, 2000),
	}
	if err := ValidateRoutedRateCardAgainstFeeds(AutotuneFeeds{}, aliasCollision, rewards.RateCard); err == nil || !strings.Contains(err.Error(), "collides with native") {
		t.Fatalf("expected rewards.RateCard alias collision error, got %v", err)
	}

	// Collisions with native candidate keys, ModelIDs, or exact aliases fail closed.
	for _, key := range []string{
		"qwen3-8b",
		"mlx-community/qwen3-8b-4bit",
		"gemma-4-26b-a4b-it",
		"google-gemma-4-26b-a4b-it",
	} {
		colliding := config.RoutedRateCard{
			key: runtimeParityEntry(1000, 500, 2000),
		}
		if err := ValidateRoutedRateCardAgainstFeeds(feeds, colliding, rewards.RateCard); err == nil || !strings.Contains(err.Error(), "collides with native") {
			t.Fatalf("key %q: expected native collision error, got %v", key, err)
		}
	}
}

// TestValidateRoutedRateCardAllowsOnlyIdenticalRewardsOverlap: the first step
// of moving a routed model out of the signed card puts an identical row in
// billing.routed_rate_card while rewards.rate_card (and the signed row) still
// carry it. Only that exact, identical, non-native overlap is tolerated.
func TestValidateRoutedRateCardAllowsOnlyIdenticalRewardsOverlap(t *testing.T) {
	candidates := candidateCatalogFeed{
		Version:       "rel-1",
		PolicyVersion: "autotune-policy-v1",
		GeneratedAt:   "2026-07-10T00:00:00Z",
		Source:        "test",
		Rows: map[string]candidateRow{
			"qwen3-8b":                  {ModelID: "mlx-community/Qwen3-8B-4bit", RuntimeStatus: "recommendable"},
			"google-gemma-4-26b-a4b-it": {ModelID: "mlx-community/gemma-4-26b-a4b-it-4bit", RuntimeStatus: "recommendable"},
		},
	}
	candJSON, err := json.Marshal(candidates)
	if err != nil {
		t.Fatal(err)
	}
	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":                   runtimeParityEntry(100, 100, 200),
		"qwen3-8b":                  runtimeParityEntry(500, 500, 1000),
		"google-gemma-4-26b-a4b-it": runtimeParityEntry(700, 700, 1400),
		"gemma-4-26b-a4b-it":        runtimeParityEntry(700, 700, 1400),
		"grok-4.7":                  runtimeParityEntry(120000, 30000, 600000),
		"deepseek/deepseek-v4-pro":  runtimeParityEntry(50000, 10000, 200000),
	})
	feeds := runtimeParityFeeds(t, rewards, 1.0)
	feeds.AutotuneCandidatesJSON = candJSON
	feeds.AutotuneCandidatesSig = []byte("sig")

	identical := config.RoutedRateCard{
		"grok-4.7":                 runtimeParityEntry(120000, 30000, 600000),
		"deepseek/deepseek-v4-pro": runtimeParityEntry(50000, 10000, 200000),
		"routed-only-model":        runtimeParityEntry(1000, 500, 2000),
	}
	if err := ValidateRoutedRateCardAgainstFeeds(feeds, identical, rewards.RateCard); err != nil {
		t.Fatalf("identical rewards overlap rejected: %v", err)
	}
	// Same with no feeds loaded (config-only boot path).
	if err := ValidateRoutedRateCardAgainstFeeds(AutotuneFeeds{}, identical, rewards.RateCard); err != nil {
		t.Fatalf("identical rewards overlap rejected without feeds: %v", err)
	}

	for name, card := range map[string]config.RoutedRateCard{
		"different prompt rate":     {"grok-4.7": runtimeParityEntry(120001, 30000, 600000)},
		"different cache-hit rate":  {"grok-4.7": runtimeParityEntry(120000, 30001, 600000)},
		"different completion rate": {"grok-4.7": runtimeParityEntry(120000, 30000, 600001)},
		// The rewards row is identical but the key is a native candidate.
		"identical native candidate": {"qwen3-8b": runtimeParityEntry(500, 500, 1000)},
		// The rewards row is identical but its alias is also claimed by a
		// native candidate key: a second claimant is never shadowed.
		"identical row, shared alias": {"gemma-4-26b-a4b-it": runtimeParityEntry(700, 700, 1400)},
		// The routed key is the projection key of a rewards row with another
		// key (grok-4.7 publishes as x-ai/grok-4.7): it is not the tolerated
		// same-key overlap, so it can never be published next to that row.
		"identical row at the projection key": {"x-ai/grok-4.7": runtimeParityEntry(120000, 30000, 600000)},
	} {
		if err := ValidateRoutedRateCardAgainstFeeds(feeds, card, rewards.RateCard); err == nil || !strings.Contains(err.Error(), "collides with native") {
			t.Fatalf("%s: expected collision error, got %v", name, err)
		}
	}

	// The tolerated overlap is never published twice: grok-4.7's signed row
	// lives at its projection key x-ai/grok-4.7, and the identical routed row
	// must not reappear as an unsigned routed row.
	var card recommendationRateCardResponse
	if err := json.Unmarshal(feeds.RateCardJSON, &card); err != nil {
		t.Fatal(err)
	}
	if _, ok := card.Rows["x-ai/grok-4.7"]; !ok {
		t.Fatalf("fixture: signed card lacks the projection row: %v", card.Rows)
	}
	routedKeys := mergeRoutedRowsIntoCard(&card, rewards, identical)
	if routedKeys["grok-4.7"] || routedKeys["deepseek/deepseek-v4-pro"] {
		t.Fatalf("overlap keys re-published as routed: %v", routedKeys)
	}
	if _, dup := card.Rows["grok-4.7"]; dup {
		t.Fatal("overlap key added as a second row")
	}
	if !routedKeys["routed-only-model"] {
		t.Fatalf("routed-only row not published: %v", routedKeys)
	}

	// A cache-hit rate spelled on one side and omitted on the other is not
	// the same row (the merged rate-table bytes would differ).
	var implicit config.RateCardEntry
	implicit.PromptCreditsPerMtok = 120000
	implicit.CompletionCreditsPerMtok = 600000
	explicit := runtimeParityEntry(120000, 120000, 600000)
	if config.RoutedRateCardEntryIdentical(implicit, explicit) {
		t.Fatal("implicit and explicit cache-hit rows must not count as identical")
	}
	rewardsImplicit := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":  runtimeParityEntry(100, 100, 200),
		"grok-4.7": implicit,
	})
	if err := ValidateRoutedRateCardAgainstFeeds(AutotuneFeeds{}, config.RoutedRateCard{"grok-4.7": explicit}, rewardsImplicit.RateCard); err == nil {
		t.Fatal("implicit/explicit cache-hit overlap accepted")
	}
}

func TestRateCardProjectsRoutedRowsAndInvalidatesCache(t *testing.T) {
	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":  runtimeParityEntry(100, 100, 200),
		"qwen3-8b": runtimeParityEntry(500, 500, 1000),
	})
	feeds := runtimeParityFeeds(t, rewards, 1.0)
	routedV1 := config.RoutedRateCard{
		"grok-4.7": runtimeParityEntry(120000, 30000, 600000),
	}

	srv := NewServer(
		pool.NewRegistry(nil),
		zerolog.Nop(),
		time.Unix(1700000000, 0),
		WithBilling(nil, rewards),
		WithRoutedRateCard(routedV1),
		WithRateCardUSDPerMillionCredits(1.0),
		WithAutotuneFeeds(feeds),
	)

	// /v1/rate-card without include_routed preserves exact signed feed bytes matching /v1/rate-card.sig.
	reqSigned := httptest.NewRequest(http.MethodGet, "/v1/rate-card", nil)
	rrSigned := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrSigned, reqSigned)
	if rrSigned.Code != http.StatusOK || string(rrSigned.Body.Bytes()) != string(feeds.RateCardJSON) {
		t.Fatalf("GET /v1/rate-card did not preserve exact signed bytes: code=%d", rrSigned.Code)
	}
	reqSig := httptest.NewRequest(http.MethodGet, "/v1/rate-card.sig", nil)
	rrSig := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrSig, reqSig)
	if rrSig.Code != http.StatusOK || string(rrSig.Body.Bytes()) != string(feeds.RateCardSig) {
		t.Fatalf("GET /v1/rate-card.sig mismatch: code=%d", rrSig.Code)
	}

	// /v1/rate-card?include_routed=true merges routed rows alongside signed native rows.
	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=true", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/rate-card?include_routed=true status=%d body=%s", rr.Code, rr.Body.String())
	}
	var cardV1 recommendationRateCardResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &cardV1); err != nil {
		t.Fatal(err)
	}
	if cardV1.Rows["qwen3-8b"].PromptRatePerMtok != 500 || cardV1.Rows["grok-4.7"].PromptRatePerMtok != 120000 {
		t.Fatalf("unexpected merged rows: %+v", cardV1.Rows)
	}

	// ?model=qwen3-8b (native) keeps private max-age=60 and no merged header.
	reqNative := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=qwen3-8b", nil)
	rrNative := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrNative, reqNative)
	if rrNative.Code != http.StatusOK {
		t.Fatalf("GET /v1/rate-card?model=qwen3-8b status=%d", rrNative.Code)
	}
	if got := rrNative.Header().Get("X-Malibu-Rate-Card-Merged"); got != "" {
		t.Fatalf("native ?model= unexpected merged header %q", got)
	}
	if got := rrNative.Header().Get("Cache-Control"); got != "private, max-age=60" {
		t.Fatalf("native ?model= Cache-Control=%q, want private, max-age=60", got)
	}
	var nativeModelResp recommendationRateCardModelResponse
	if err := json.Unmarshal(rrNative.Body.Bytes(), &nativeModelResp); err != nil {
		t.Fatal(err)
	}
	var signedCardMeta struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(feeds.RateCardJSON, &signedCardMeta); err != nil {
		t.Fatal(err)
	}
	if nativeModelResp.Version != signedCardMeta.Version {
		t.Fatalf("native ?model= version=%q, want signed %q", nativeModelResp.Version, signedCardMeta.Version)
	}

	// ?model=grok-4.7 resolves from merged index with no-store and merged header, and economicsSnapshotForModel resolves it.
	reqModel := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=grok-4.7", nil)
	rrModel := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrModel, reqModel)
	if rrModel.Code != http.StatusOK {
		t.Fatalf("GET /v1/rate-card?model=grok-4.7 status=%d", rrModel.Code)
	}
	if got := rrModel.Header().Get("X-Malibu-Rate-Card-Merged"); got != "routed" {
		t.Fatalf("routed ?model= merged header=%q, want routed", got)
	}
	if got := rrModel.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("routed ?model= Cache-Control=%q, want no-store", got)
	}
	var modelResp recommendationRateCardModelResponse
	if err := json.Unmarshal(rrModel.Body.Bytes(), &modelResp); err != nil {
		t.Fatal(err)
	}
	if modelResp.Row.PromptRatePerMtok != 120000 {
		t.Fatalf("model query prompt rate = %d, want 120000", modelResp.Row.PromptRatePerMtok)
	}
	if snap := srv.economicsSnapshotForModel("grok-4.7"); snap.rateEntry.PromptCreditsPerMtok != 120000 {
		t.Fatalf("economicsSnapshotForModel = %+v, want 120000", snap.rateEntry)
	}
	if got := srv.CurrentRewardsConfig().RateCard["grok-4.7"]; got.PromptCreditsPerMtok != 120000 {
		t.Fatalf("CurrentRewardsConfig = %+v, want 120000", got)
	}

	// SIGHUP-style PublishEconomicsWithRouted invalidates cache & updates prices.
	routedV2 := config.RoutedRateCard{
		"grok-4.7": runtimeParityEntry(150000, 37500, 750000),
	}
	srv.PublishEconomicsWithRouted(rewards, routedV2, 2, 1.0, nil)

	reqModel2 := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=grok-4.7", nil)
	rrModel2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrModel2, reqModel2)
	if rrModel2.Code != http.StatusOK {
		t.Fatalf("GET /v1/rate-card?model=grok-4.7 v2 status=%d", rrModel2.Code)
	}
	var modelResp2 recommendationRateCardModelResponse
	if err := json.Unmarshal(rrModel2.Body.Bytes(), &modelResp2); err != nil {
		t.Fatal(err)
	}
	if modelResp2.Row.PromptRatePerMtok != 150000 || modelResp2.Version == modelResp.Version {
		t.Fatalf("cache did not invalidate on reload: v1=%s v2=%s row=%+v", modelResp.Version, modelResp2.Version, modelResp2.Row)
	}
	if snap := srv.economicsSnapshotForModel("grok-4.7"); snap.rateEntry.PromptCreditsPerMtok != 150000 {
		t.Fatalf("economicsSnapshotForModel v2 = %+v, want 150000", snap.rateEntry)
	}
}
