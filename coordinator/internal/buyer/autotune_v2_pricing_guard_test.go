package buyer

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func signFeedForV2Test(t *testing.T, dir, name string, body []byte, keyID string, priv ed25519.PrivateKey) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	sp := p + ".sig"
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, body)
	sidecar, _ := json.Marshal(map[string]string{
		"key_id":    keyID,
		"alg":       "ed25519",
		"signature": base64.StdEncoding.EncodeToString(sig),
	})
	if err := os.WriteFile(sp, sidecar, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, sp
}

func buildRateCardJSONForV2Test(t *testing.T, generatedAt, expiresAt string, seq int64, promptRate int64) []byte {
	t.Helper()
	rows := map[string]recommendationRateCardRow{
		"default": {
			PromptRatePerMtok:         1000,
			PromptCacheHitRatePerMtok: 250,
			CompletionRatePerMtok:     2000,
			ProviderShareBPS:          9000,
			GlobalMultiplierPPM:       1000000,
		},
		"qwen3-8b": {
			PromptRatePerMtok:         promptRate,
			PromptCacheHitRatePerMtok: promptRate / 4,
			CompletionRatePerMtok:     promptRate * 3,
			ProviderShareBPS:          9000,
			GlobalMultiplierPPM:       1000000,
		},
	}
	ver := recommendationRateCardVersion(rows, 9000, 1000000, 1.0)
	doc := map[string]any{
		"version":                 ver,
		"policy_version":          "autotune-policy-v1",
		"generated_at":            generatedAt,
		"expires_at":              expiresAt,
		"sequence":                seq,
		"usd_per_million_credits": 1.0,
		"rows":                    rows,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAutotuneV2SplitSigningKeyRolesExpiryAndAntiRollback(t *testing.T) {
	catPub, catPriv, _ := ed25519.GenerateKey(nil)
	prcPub, prcPriv, _ := ed25519.GenerateKey(nil)
	demPub, demPriv, _ := ed25519.GenerateKey(nil)

	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	candRaw := []byte(`{
		"version":"published-2026-12-09-catalog-v1",
		"policy_version":"autotune-policy-v1",
		"generated_at":"2026-12-09T00:00:00Z",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{
			"qwen3-8b":{
				"model_id":"mlx-community/Qwen3-8B-4bit",
				"model_revision":"1111111111111111111111111111111111111111",
				"model_sha256":"2222222222222222222222222222222222222222222222222222222222222222",
				"min_ram_gb":16,
				"min_bandwidth_tier":"C",
				"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000,"provenance":{"source":"legacy_unverified","notes":"test fixture"}},
				"runtime_status":"recommendable"
			}
		}
	}`)
	candPath, candSig := signFeedForV2Test(t, dir, "autotune-candidates.json", candRaw, "cold-cat-1", catPriv)

	candDigest := sha256.Sum256(candRaw)
	manifestRaw, _ := json.Marshal(map[string]any{
		"schema_version": releaseManifestSchemaV2,
		"release_id":     "published-2026-12-09-catalog-v1",
		"generated_at":   "2026-12-09T00:00:00Z",
		"policy_version": "autotune-policy-v1",
		"feeds": map[string]any{
			"autotune-candidates.json": map[string]any{
				"bytes":         len(candRaw),
				"sha256":        hex.EncodeToString(candDigest[:]),
				"signer_key_id": "cold-cat-1",
				"version":       "published-2026-12-09-catalog-v1",
			},
		},
	})
	signFeedForV2Test(t, dir, "release.json", manifestRaw, "cold-cat-1", catPriv)

	rcRaw := buildRateCardJSONForV2Test(t, "2026-12-09T11:30:00Z", "2026-12-09T13:00:00Z", 10, 13500)
	rcPath, rcSig := signFeedForV2Test(t, dir, "rate-card.json", rcRaw, "online-pricing-1", prcPriv)

	demRaw := []byte(`{
		"version":"demand-2026-12-09T11:45:00Z",
		"policy_version":"autotune-policy-v1",
		"generated_at":"2026-12-09T11:45:00Z",
		"expires_at":"2026-12-09T13:00:00Z",
		"sequence":5,
		"source":"openrouter_completion_token_rank_operator_curated",
		"cold_start_floor":0.15,
		"diversification_band":0.85,
		"rows":{"qwen3-8b":{"demand_weight":0.8,"rank":1,"recommendable":true,"min_provider_target":1}}
	}`)
	demPath, demSig := signFeedForV2Test(t, dir, "demand-rank.json", demRaw, "online-demand-1", demPriv)

	cfg := config.AutotuneFeedsConfig{
		AutotuneCandidatesPath:    candPath,
		AutotuneCandidatesSigPath: candSig,
		RateCardPath:              rcPath,
		RateCardSigPath:           rcSig,
		DemandRankPath:            demPath,
		DemandRankSigPath:         demSig,
		PublicKeys: map[string]string{
			"cold-cat-1":       base64.StdEncoding.EncodeToString(catPub),
			"online-pricing-1": base64.StdEncoding.EncodeToString(prcPub),
			"online-demand-1":  base64.StdEncoding.EncodeToString(demPub),
		},
		KeyRoles: map[string][]string{
			"cold-cat-1":       {config.AutotuneKeyRoleCatalog},
			"online-pricing-1": {config.AutotuneKeyRolePricing},
			"online-demand-1":  {config.AutotuneKeyRoleDemand},
		},
	}

	loaded, err := LoadAutotuneFeeds(cfg, WithAutotuneNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("LoadAutotuneFeeds v2 split roles failed: %v", err)
	}
	if loaded.RateCardVerification.Sequence != 10 || !loaded.RateCardVerification.HasSequence {
		t.Fatalf("unexpected rate card sequence: %+v", loaded.RateCardVerification)
	}

	// Expired rate_card must fail closed.
	if _, err := LoadAutotuneFeeds(cfg, WithAutotuneNow(func() time.Time { return now.Add(2 * time.Hour) })); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired rate_card rejection, got %v", err)
	}

	// Sequence rollback must fail closed when previous feeds are provided.
	rcRollback := buildRateCardJSONForV2Test(t, "2026-12-09T11:30:00Z", "2026-12-09T13:00:00Z", 9, 13500)
	signFeedForV2Test(t, dir, "rate-card.json", rcRollback, "online-pricing-1", prcPriv)
	if _, err := LoadAutotuneFeeds(cfg, WithAutotuneNow(func() time.Time { return now }), WithPreviousAutotuneFeeds(loaded)); err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("expected sequence rollback rejection, got %v", err)
	}

	// Pricing key MUST NOT be able to sign autotune-candidates.json (role violation),
	// including via retained previous-release candidate loaders.
	signFeedForV2Test(t, dir, "rate-card.json", rcRaw, "online-pricing-1", prcPriv)
	signFeedForV2Test(t, dir, "autotune-candidates.json", candRaw, "online-pricing-1", prcPriv)
	if _, err := LoadAutotuneFeeds(cfg, WithAutotuneNow(func() time.Time { return now })); err == nil || !strings.Contains(err.Error(), "lacks required role") {
		t.Fatalf("expected role violation when pricing key signs catalog, got %v", err)
	}
	if _, err := LoadPreviousAutotuneCandidateFeed(cfg); err == nil || !strings.Contains(err.Error(), "lacks required role") {
		t.Fatalf("expected previous candidate loader to reject pricing-only key, got %v", err)
	}
}

func TestValidateRateCardDeltaCircuitBreakers(t *testing.T) {
	prev := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 10000, PromptCacheHitCreditsPerMtok: 2500, CompletionCreditsPerMtok: 30000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	guard := RateCardDeltaGuard{
		MaxRelativeDelta:  0.50,
		MinCreditsPerMtok: 100,
		MaxCreditsPerMtok: 50_000_000,
	}

	// Within 50% move -> pass.
	okNext := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 14000, PromptCacheHitCreditsPerMtok: 3500, CompletionCreditsPerMtok: 42000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	if err := ValidateRateCardDelta(prev, okNext, guard); err != nil {
		t.Fatalf("expected valid delta to pass, got %v", err)
	}

	// Invalid negative / NaN / -Inf bounds must fail closed (never silently disable).
	for _, bad := range []RateCardDeltaGuard{
		{MaxRelativeDelta: -0.5},
		{MaxRelativeDelta: math.NaN()},
		{MaxRelativeDelta: math.Inf(-1)},
		{MinCreditsPerMtok: -10},
		{MaxCreditsPerMtok: -10},
	} {
		if !bad.Active() {
			t.Fatalf("invalid guard %+v must report Active()=true", bad)
		}
		if err := ValidateRateCardDelta(prev, okNext, bad); err == nil {
			t.Fatalf("invalid guard %+v must fail closed", bad)
		}
	}

	// Zero-rate prompt/completion bypass of MinCreditsPerMtok must fail closed.
	zeroNext := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 0, PromptCacheHitCreditsPerMtok: 0, CompletionCreditsPerMtok: 30000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	if err := ValidateRateCardDelta(prev, zeroNext, RateCardDeltaGuard{MinCreditsPerMtok: 100}); err == nil || !strings.Contains(err.Error(), "below floor") {
		t.Fatalf("expected zero-rate floor bypass rejection, got %v", err)
	}

	// Alias shadowing bypass must fail closed against the canonical baseline in prev.
	aliasShadowNext := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 10000, PromptCacheHitCreditsPerMtok: 2500, CompletionCreditsPerMtok: 30000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"z-ai/glm-5.3-flash":    {PromptCreditsPerMtok: 1000000, PromptCacheHitCreditsPerMtok: 250000, CompletionCreditsPerMtok: 2000000},
	}
	if err := ValidateRateCardDelta(prev, aliasShadowNext, guard); err == nil || !strings.Contains(err.Error(), "delta") {
		t.Fatalf("expected alias shadowing delta breach rejection, got %v", err)
	}

	// > 50% move -> fail closed.
	spikeNext := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 20000, PromptCacheHitCreditsPerMtok: 2500, CompletionCreditsPerMtok: 30000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	if err := ValidateRateCardDelta(prev, spikeNext, guard); err == nil || !strings.Contains(err.Error(), "delta") {
		t.Fatalf("expected delta breach rejection, got %v", err)
	}

	// Floor breach -> fail closed.
	floorNext := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
		"qwen3-8b":              {PromptCreditsPerMtok: 50, PromptCacheHitCreditsPerMtok: 2500, CompletionCreditsPerMtok: 30000},
		"zai-org/glm-5.3-flash": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	if err := ValidateRateCardDelta(prev, floorNext, guard); err == nil || !strings.Contains(err.Error(), "below floor") {
		t.Fatalf("expected floor breach rejection, got %v", err)
	}

	// Removed active model -> fail closed unless AllowRemovedModels.
	removedNext := map[string]config.RateCardEntry{
		"default": {PromptCreditsPerMtok: 1000, PromptCacheHitCreditsPerMtok: 250, CompletionCreditsPerMtok: 2000},
	}
	if err := ValidateRateCardDelta(prev, removedNext, guard); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("expected removed model rejection, got %v", err)
	}
	guard.AllowRemovedModels = true
	if err := ValidateRateCardDelta(prev, removedNext, guard); err != nil {
		t.Fatalf("expected AllowRemovedModels=true to pass, got %v", err)
	}
}
