package buyer

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func testGatewayPolicySigningPair(t *testing.T, seedByte byte) (string, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = seedByte
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return "ops-key-1", pub, priv
}

func writeSignedGatewayPolicyFiles(t *testing.T, dir string, raw []byte, keyID string, priv ed25519.PrivateKey) (string, string) {
	t.Helper()
	policyPath := filepath.Join(dir, "gateway-policy.json")
	sigPath := filepath.Join(dir, "gateway-policy.json.sig")
	if err := os.WriteFile(policyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := append([]byte(GatewayPolicySignatureDomain), raw...)
	sig := ed25519.Sign(priv, payload)
	sigDoc, err := json.Marshal(map[string]string{
		"key_id":           keyID,
		"signature_base64": base64.StdEncoding.EncodeToString(sig),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigPath, sigDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	return policyPath, sigPath
}

func TestLoadAndVerifyGatewayPolicy(t *testing.T) {
	keyID, pub, priv := testGatewayPolicySigningPair(t, 42)
	keyring := map[string]ed25519.PublicKey{keyID: pub}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	v1 := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":1,"generated_at":"2026-12-14T23:59:00Z","limits":{"max_tokens_per_request":16384},"quotas":{"account_daily_tokens":500000}}`)
	p1, s1 := writeSignedGatewayPolicyFiles(t, t.TempDir(), v1, keyID, priv)
	snap1, err := LoadAndVerifyGatewayPolicy(p1, s1, keyring, nil, now)
	if err != nil {
		t.Fatalf("LoadAndVerifyGatewayPolicy(v1): %v", err)
	}
	if snap1.Version != 1 || snap1.KeyID != keyID || snap1.SHA256 == "" {
		t.Fatalf("unexpected snap1: %+v", snap1)
	}

	// Same bytes/version reloads cleanly.
	snapSame, err := LoadAndVerifyGatewayPolicy(p1, s1, keyring, snap1, now)
	if err != nil || snapSame.SHA256 != snap1.SHA256 {
		t.Fatalf("same version+hash reload failed: %v", err)
	}

	// Higher version advances cleanly.
	v2 := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","expires_at":"2026-12-16T00:00:00Z","auth":{"wholesale_account_ids":["acct_partner_1"]}}`)
	p2, s2 := writeSignedGatewayPolicyFiles(t, t.TempDir(), v2, keyID, priv)
	snap2, err := LoadAndVerifyGatewayPolicy(p2, s2, keyring, snap1, now)
	if err != nil {
		t.Fatalf("LoadAndVerifyGatewayPolicy(v2): %v", err)
	}
	if snap2.Version != 2 {
		t.Fatalf("version = %d, want 2", snap2.Version)
	}

	// Reject rollback, same-version conflict, unknown/security fields, wrong signature, expired.
	if _, err := LoadAndVerifyGatewayPolicy(p1, s1, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	v2Conflict := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","limits":{"max_tokens_per_request":8192}}`)
	p2c, s2c := writeSignedGatewayPolicyFiles(t, t.TempDir(), v2Conflict, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(p2c, s2c, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	badSecurityField := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","features":{"responses_api_enabled":false}}`)
	pb, sb := writeSignedGatewayPolicyFiles(t, t.TempDir(), badSecurityField, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(pb, sb, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}

	// Missing domain separation (raw signed directly without prefix) must fail.
	dirBadSig := t.TempDir()
	rawNoDomainPath := filepath.Join(dirBadSig, "gateway-policy.json")
	rawNoDomainSigPath := filepath.Join(dirBadSig, "gateway-policy.json.sig")
	if err := os.WriteFile(rawNoDomainPath, v2, 0o600); err != nil {
		t.Fatal(err)
	}
	sigNoDomain, _ := json.Marshal(map[string]string{
		"key_id":           keyID,
		"signature_base64": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, v2)),
	})
	if err := os.WriteFile(rawNoDomainSigPath, sigNoDomain, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAndVerifyGatewayPolicy(rawNoDomainPath, rawNoDomainSigPath, keyring, nil, now); err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("expected signature verification error without domain separation, got %v", err)
	}

	expired := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-14T00:00:00Z","expires_at":"2026-12-14T23:59:59Z"}`)
	pe, se := writeSignedGatewayPolicyFiles(t, t.TempDir(), expired, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(pe, se, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error, got %v", err)
	}

	// Reject non-ASCII SimpleFold (\u017f) and mixed-case nested schema keys inside model_shared_concurrency.
	unicodeFoldedKey := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","limits":{"\u017fhared":1}}`)
	puf, suf := writeSignedGatewayPolicyFiles(t, t.TempDir(), unicodeFoldedKey, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(puf, suf, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "canonical lowercase ASCII") {
		t.Fatalf("expected canonical lowercase ASCII error for unicode fold key, got %v", err)
	}

	nestedMixed := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","limits":{"model_shared_concurrency":{"gpt-oss-120b":{"Max_In_Flight":2}}}}`)
	pnm, snm := writeSignedGatewayPolicyFiles(t, t.TempDir(), nestedMixed, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(pnm, snm, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "canonical lowercase ASCII") {
		t.Fatalf("expected canonical lowercase ASCII error for nested mixed-case key, got %v", err)
	}

	longPrompt := func(tokens, places string) error {
		raw := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","limits":{"model_shared_concurrency":{"gpt-oss-120b":{"max_in_flight":7,"long_prompt_tokens":` + tokens + `,"long_prompt_max_in_flight":` + places + `}}}}`)
		p, sig := writeSignedGatewayPolicyFiles(t, t.TempDir(), raw, keyID, priv)
		_, err := LoadAndVerifyGatewayPolicy(p, sig, keyring, snap2, now)
		return err
	}
	if err := longPrompt("8000", "3"); err != nil {
		t.Fatalf("long-prompt limit refused: %v", err)
	}
	if err := longPrompt("8000", "8"); err == nil || !strings.Contains(err.Error(), "<= max_in_flight") {
		t.Fatalf("expected long_prompt_max_in_flight error, got %v", err)
	}
	if err := longPrompt("-1", "3"); err == nil || !strings.Contains(err.Error(), "long_prompt_tokens") {
		t.Fatalf("expected long_prompt_tokens error, got %v", err)
	}

	// Reject quotas.reservation_max_age_hours shorter than longest request bound + 60s.
	shortRes := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","quotas":{"reservation_max_age_hours":1},"timeouts":{"stream_ceiling_max_seconds":7200}}`)
	psr, ssr := writeSignedGatewayPolicyFiles(t, t.TempDir(), shortRes, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(psr, ssr, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "reservation_max_age_hours") {
		t.Fatalf("expected reservation_max_age_hours error, got %v", err)
	}

	// Reject untrimmed auth.wholesale_account_ids.
	paddedWholesale := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","auth":{"wholesale_account_ids":[" acct_partner_1"]}}`)
	ppw, spw := writeSignedGatewayPolicyFiles(t, t.TempDir(), paddedWholesale, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(ppw, spw, keyring, snap2, now); err == nil || !strings.Contains(err.Error(), "wholesale_account_ids") {
		t.Fatalf("expected wholesale_account_ids trim error, got %v", err)
	}
}

func TestInternalGatewayPolicyHandler(t *testing.T) {
	srv := NewServer(pool.NewRegistry(nil), zerolog.Nop(), time.Now().UTC(),
		WithGatewayServiceToken("svc-secret-123"),
	)
	h := srv.InternalHandler()

	// Unauthorized without bearer token.
	reqUnauth := httptest.NewRequest(http.MethodGet, "/internal/gateway-policy", nil)
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", recUnauth.Code)
	}

	// Authorized when unconfigured -> 404 gateway_policy_not_configured.
	reqEmpty := httptest.NewRequest(http.MethodGet, "/internal/gateway-policy", nil)
	reqEmpty.Header.Set("Authorization", "Bearer svc-secret-123")
	recEmpty := httptest.NewRecorder()
	h.ServeHTTP(recEmpty, reqEmpty)
	if recEmpty.Code != http.StatusNotFound {
		t.Fatalf("empty status = %d, want 404", recEmpty.Code)
	}
	if got := recEmpty.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	// Configured -> 200 JSON envelope.
	keyID, pub, priv := testGatewayPolicySigningPair(t, 42)
	v1 := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":1,"generated_at":"2026-12-14T23:59:00Z","limits":{"max_tokens_per_request":8192}}`)
	p1, s1 := writeSignedGatewayPolicyFiles(t, t.TempDir(), v1, keyID, priv)
	snap, err := LoadAndVerifyGatewayPolicy(p1, s1, map[string]ed25519.PublicKey{keyID: pub}, nil, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	srv.SetGatewayPolicy(snap)

	reqOK := httptest.NewRequest(http.MethodGet, "/internal/gateway-policy", nil)
	reqOK.Header.Set("Authorization", "Bearer svc-secret-123")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("ok status = %d, want 200 (%s)", recOK.Code, recOK.Body.String())
	}
	var env GatewayPolicyEnvelope
	if err := json.Unmarshal(recOK.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.PolicyBase64 != snap.PolicyBase64 || env.KeyID != keyID || env.SignatureBase64 != snap.SignatureBase64 {
		t.Fatalf("unexpected envelope: %+v", env)
	}
}

func TestLoadGatewayPolicyAcceptsGoogleSignupQuotas(t *testing.T) {
	keyID, pub, priv := testGatewayPolicySigningPair(t, 43)
	raw := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","quotas":{"google_signup_accounts_per_ip_per_day":15,"google_signup_accounts_per_subnet_per_day":30,"google_signup_global_per_day":1500}}`)
	p, s := writeSignedGatewayPolicyFiles(t, t.TempDir(), raw, keyID, priv)
	snap, err := LoadAndVerifyGatewayPolicy(p, s, map[string]ed25519.PublicKey{keyID: pub}, nil, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("LoadAndVerifyGatewayPolicy failed on google_signup_* quotas: %v", err)
	}
	if snap.Version != 2 {
		t.Fatalf("Version = %d, want 2", snap.Version)
	}
}

func TestLoadGatewayPolicyPublicAndDemandModelIDs(t *testing.T) {
	keyID, pub, priv := testGatewayPolicySigningPair(t, 44)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	good := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova-frontier-1":"vendor/nova-frontier-1-preview"},"demand_model_ids":["vendor/nova-frontier-1-preview","nova-frontier-1"]}`)
	p, s := writeSignedGatewayPolicyFiles(t, t.TempDir(), good, keyID, priv)
	snap, err := LoadAndVerifyGatewayPolicy(p, s, map[string]ed25519.PublicKey{keyID: pub}, nil, now)
	if err != nil {
		t.Fatalf("valid public_model_ids/demand_model_ids rejected: %v", err)
	}
	if snap.Version != 3 {
		t.Fatalf("Version = %d, want 3", snap.Version)
	}
	if snap.PublicModelIDs["nova-frontier-1"] != "vendor/nova-frontier-1-preview" {
		t.Fatalf("snapshot PublicModelIDs = %+v", snap.PublicModelIDs)
	}

	// Coordinator rate-card ?model= and economicsSnapshotForModel resolve overlay aliases.
	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default": runtimeParityEntry(100, 100, 200),
	})
	routed := config.RoutedRateCard{
		"vendor/nova-frontier-1-preview": runtimeParityEntry(80000, 20000, 320000),
	}
	srv := NewServer(
		pool.NewRegistry(nil),
		zerolog.Nop(),
		now,
		WithBilling(nil, rewards),
		WithRoutedRateCard(routed),
		WithRateCardUSDPerMillionCredits(1.0),
		WithGatewayPolicy(snap),
	)
	if got := srv.economicsSnapshotForModel("nova-frontier-1"); got.rateEntry.PromptCreditsPerMtok != 80000 {
		t.Fatalf("economicsSnapshotForModel(nova-frontier-1) = %+v, want 80000", got.rateEntry)
	}
	if got := srv.CurrentRewardsConfig().RateCard["nova-frontier-1"]; got.PromptCreditsPerMtok != 80000 {
		t.Fatalf("CurrentRewardsConfig()[nova-frontier-1] = %+v, want 80000", got)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=nova-frontier-1", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"prompt_rate_per_mtok":80000`) {
		t.Fatalf("GET /v1/rate-card?model=nova-frontier-1 = (%d, %s)", rr.Code, rr.Body.String())
	}

	badCases := map[string]string{
		"override compiled public id": `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"grok-4.7":"x-ai/other"}}`,
		"override compiled canonical": `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"custom-grok":"x-ai/grok-4.7"}}`,
		"malibu prefix":               `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"malibu/nova":"vendor/nova"}}`,
		"pool prefix pub":             `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"pool/nova":"vendor/nova"}}`,
		"pool prefix canon":           `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova":"pool/secret/nova"}}`,
		"pool trailing canon":         `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova":"vendor/pool"}}`,
		"duplicate canon":             `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova-1":"vendor/nova","nova-2":"vendor/nova"}}`,
		"demand pool":                 `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","demand_model_ids":["pool/secret/nova"]}`,
		"demand pool trailing":        `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","demand_model_ids":["vendor/pool"]}`,
		"demand dup":                  `{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":"2026-12-15T00:00:00Z","demand_model_ids":["vendor/nova","vendor/nova"]}`,
	}
	for name, raw := range badCases {
		dir := t.TempDir()
		bp, bs := writeSignedGatewayPolicyFiles(t, dir, []byte(raw), keyID, priv)
		if _, err := LoadAndVerifyGatewayPolicy(bp, bs, map[string]ed25519.PublicKey{keyID: pub}, nil, now); err == nil {
			t.Fatalf("%s: expected rejection, got nil", name)
		}
	}
}

func TestLoadGatewayPolicyRoutedRateCardAndRelayRoutes(t *testing.T) {
	keyID, pub, priv := testGatewayPolicySigningPair(t, 45)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	good := []byte(`{
		"schema_version": "macprovider.gateway-policy.v1",
		"version": 10,
		"generated_at": "2026-12-15T00:00:00Z",
		"public_model_ids": {
			"nova-2-flash": "vendor/nova-2-flash"
		},
		"demand_model_ids": ["vendor/nova-2-flash", "nova-2-flash"],
		"routed_rate_card": {
			"vendor/nova-2-flash": {
				"prompt_credits_per_mtok": 120000,
				"prompt_cache_hit_credits_per_mtok": 30000,
				"completion_credits_per_mtok": 480000
			}
		},
		"relay_routes": [
			{
				"id": "vendor/nova-2-flash",
				"upstream_id": "vendor/nova-2-flash",
				"relay_path": "/_relay/or",
				"aliases": ["vendor/nova-2-flash-alias"],
				"owned_by": "vendor",
				"max_output_tokens": 16384,
				"context_window": 131072,
				"reasoning": true,
				"supported_reasoning_efforts": ["low", "medium", "high"],
				"reasoning_field": "reasoning_content",
				"tools": true,
				"response_format": true,
				"vision": false,
				"zdr": true
			}
		]
	}`)
	p, s := writeSignedGatewayPolicyFiles(t, t.TempDir(), good, keyID, priv)
	snap, err := LoadAndVerifyGatewayPolicy(p, s, map[string]ed25519.PublicKey{keyID: pub}, nil, now)
	if err != nil {
		t.Fatalf("valid routed_rate_card/relay_routes rejected: %v", err)
	}
	if len(snap.RoutedRateCard) != 1 || snap.RoutedRateCard["vendor/nova-2-flash"].PromptCreditsPerMtok != 120000 {
		t.Fatalf("unexpected RoutedRateCard: %+v", snap.RoutedRateCard)
	}
	if len(snap.RelayRoutes) != 1 || snap.RelayRoutes[0].RelayPath != "/_relay/or" {
		t.Fatalf("unexpected RelayRoutes: %+v", snap.RelayRoutes)
	}

	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":        runtimeParityEntry(100, 100, 200),
		"native/model-a": runtimeParityEntry(50000, 10000, 150000),
	})
	if err := ValidateGatewayPolicyAgainstFeeds(snap, AutotuneFeeds{}, rewards.RateCard, nil); err != nil {
		t.Fatalf("ValidateGatewayPolicyAgainstFeeds(clean) = %v", err)
	}

	// Colliding with native rewards.rate_card must fail closed.
	collidingRewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":             runtimeParityEntry(100, 100, 200),
		"vendor/nova-2-flash": runtimeParityEntry(999, 100, 200),
	})
	if err := ValidateGatewayPolicyAgainstFeeds(snap, AutotuneFeeds{}, collidingRewards.RateCard, nil); err == nil {
		t.Fatal("expected collision with rewards.rate_card to be rejected")
	}

	// Colliding with static billing.routed_rate_card with differing rates must fail closed.
	conflictingStatic := config.RoutedRateCard{
		"vendor/nova-2-flash": runtimeParityEntry(99999, 10000, 200000),
	}
	if err := ValidateGatewayPolicyAgainstFeeds(snap, AutotuneFeeds{}, rewards.RateCard, conflictingStatic); err == nil {
		t.Fatal("expected conflicting static billing.routed_rate_card collision to be rejected")
	}
	// Static billing.routed_rate_card wins on overlap in effectiveRoutedRateCard.
	if eff := effectiveRoutedRateCard(conflictingStatic, snap); eff["vendor/nova-2-flash"].PromptCreditsPerMtok != 99999 {
		t.Fatalf("expected static routed_rate_card precedence, got %+v", eff["vendor/nova-2-flash"])
	}

	// Colliding with native autotune-candidates.json must fail closed.
	candidatesFeeds := AutotuneFeeds{
		AutotuneCandidatesJSON: []byte(`{"rows":{"vendor/nova-2-flash":{"model_id":"vendor/nova-2-flash","status":"recommendable"}}}`),
		AutotuneCandidatesSig:  []byte("sig"),
	}
	if err := ValidateGatewayPolicyAgainstFeeds(snap, candidatesFeeds, rewards.RateCard, nil); err == nil {
		t.Fatal("expected collision with autotune-candidates.json to be rejected")
	}

	// Verify Server wiring: CurrentRewardsConfig, /v1/rate-card?include_routed=1,
	// /v1/rate-card?model=, economicsSnapshotForModel, funnel_metrics, and billing.Store overlay.
	store := &billing.Store{}

	srv := NewServer(
		pool.NewRegistry(nil),
		zerolog.Nop(),
		now,
		WithBilling(store, rewards),
		WithRateCardUSDPerMillionCredits(1.0),
		WithGatewayPolicy(snap),
	)
	if got := srv.economicsSnapshotForModel("nova-2-flash"); got.rateEntry.PromptCreditsPerMtok != 120000 {
		t.Fatalf("economicsSnapshotForModel(nova-2-flash) = %+v, want 120000", got.rateEntry)
	}
	if got := srv.CurrentRewardsConfig().RateCard["vendor/nova-2-flash"]; got.CompletionCreditsPerMtok != 480000 {
		t.Fatalf("CurrentRewardsConfig()[vendor/nova-2-flash] = %+v, want 480000", got)
	}
	if cat := srv.classifyNotFoundModelCategory("nova-2-flash"); cat != "unadvertised_known" {
		t.Fatalf("classifyNotFoundModelCategory(nova-2-flash) = %q, want unadvertised_known", cat)
	}
	// Overlay-only models persist immutable canonical keys in allowed_models.
	normAllowed, err := store.NormalizeKeyAllowedModels([]string{"vendor/nova-2-flash", "nova-2-flash"})
	if err != nil || len(normAllowed) != 1 || normAllowed[0] != "vendor/nova-2-flash" {
		t.Fatalf("store.NormalizeKeyAllowedModels = (%v, %v), want [vendor/nova-2-flash]", normAllowed, err)
	}
	p2c, _ := store.PublicModelIDsOverlay()
	if !billing.AllowedKeyModelWithOverlay(normAllowed, "nova-2-flash", p2c) {
		t.Fatal("expected AllowedKeyModelWithOverlay to match dynamic public id")
	}
	if !billing.AllowedKeyModelWithOverlay(normAllowed, "vendor/nova-2-flash", nil) {
		t.Fatal("expected immutable canonical allowed_models to keep matching after overlay removal")
	}

	rrModel := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrModel, httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=nova-2-flash", nil))
	if rrModel.Code != http.StatusOK || !strings.Contains(rrModel.Body.String(), `"prompt_rate_per_mtok":120000`) {
		t.Fatalf("GET /v1/rate-card?model=nova-2-flash = (%d, %s)", rrModel.Code, rrModel.Body.String())
	}
	rrMerged := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrMerged, httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=1", nil))
	if rrMerged.Code != http.StatusOK || !strings.Contains(rrMerged.Body.String(), `"vendor/nova-2-flash"`) {
		t.Fatalf("GET /v1/rate-card?include_routed=1 = (%d, %s)", rrMerged.Code, rrMerged.Body.String())
	}

	// Verify anti-rollback fails closed while preserving v10.
	rollback := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z"}`)
	rp, rs := writeSignedGatewayPolicyFiles(t, t.TempDir(), rollback, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(rp, rs, map[string]ed25519.PublicKey{keyID: pub}, snap, now); err == nil {
		t.Fatal("expected rollback v9 < v10 to fail")
	}

	badCases := map[string]string{
		"rate missing cache":   `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"completion_credits_per_mtok":20}}}`,
		"rate cache > prompt":  `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":11,"completion_credits_per_mtok":20}}}`,
		"rate negative":        `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":-1,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}}}`,
		"rate default":         `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"default":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}}}`,
		"rate malibu prefix":   `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"malibu/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}}}`,
		"rate non-canonical":   `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"openai/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}}}`,
		"rate pool":            `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"pool/secret/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}}}`,
		"route ehbp forbidden": `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"ehbp_upstream_url":"http://127.0.0.1:18443"}]}`,
		"route apikey forbid":  `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"api_key":"secret"}]}`,
		"route baseurl forbid": `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"base_url":"https://evil.example.invalid"}]}`,
		"route bad path":       `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/images","max_output_tokens":100,"context_window":1000}]}`,
		"route path traversal": `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or/../admin","max_output_tokens":100,"context_window":1000}]}`,
		"route non-canonical":  `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"openai/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000}]}`,
		"route dup alias":      `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","aliases":["a","a"],"max_output_tokens":100,"context_window":1000}]}`,
		"route alias == id":    `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","aliases":["vendor/m"],"max_output_tokens":100,"context_window":1000}]}`,
		"route tee forbidden":  `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/tee","max_output_tokens":100,"context_window":1000}]}`,
		"route missing rate":   `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000}]}`,
		"pub chaining":         `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"a":"b","b":"vendor/c"}}`,
		"pub canon malibu":     `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"a":"malibu/vendor/c"}}`,
		"alias shadows pubid":  `{"schema_version":"macprovider.gateway-policy.v1","version":11,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"foo":"vendor/a"},"routed_rate_card":{"vendor/b":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/b","upstream_id":"b","relay_path":"/_relay/or","aliases":["foo"],"max_output_tokens":100,"context_window":1000}]}`,
	}
	for name, raw := range badCases {
		dir := t.TempDir()
		bp, bs := writeSignedGatewayPolicyFiles(t, dir, []byte(raw), keyID, priv)
		if _, err := LoadAndVerifyGatewayPolicy(bp, bs, map[string]ed25519.PublicKey{keyID: pub}, nil, now); err == nil {
			t.Fatalf("%s: expected rejection, got nil", name)
		}
	}
}

func TestLoadGatewayPolicyVideoRelayRoutes(t *testing.T) {
	keyID, pub, priv := testGatewayPolicySigningPair(t, 46)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	// Existing v6/v7 policy without video_relay_routes remains valid.
	legacy := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":7,"generated_at":"2026-12-15T00:00:00Z"}`)
	lp, ls := writeSignedGatewayPolicyFiles(t, t.TempDir(), legacy, keyID, priv)
	legacySnap, err := LoadAndVerifyGatewayPolicy(lp, ls, map[string]ed25519.PublicKey{keyID: pub}, nil, now)
	if err != nil {
		t.Fatalf("legacy policy without video_relay_routes rejected: %v", err)
	}
	if len(legacySnap.VideoRelayRoutes) != 0 {
		t.Fatalf("expected empty VideoRelayRoutes, got %+v", legacySnap.VideoRelayRoutes)
	}

	good := []byte(`{
		"schema_version": "macprovider.gateway-policy.v1",
		"version": 8,
		"generated_at": "2026-12-15T00:00:00Z",
		"video_relay_routes": [
			{
				"id": "kling-4.5-preview",
				"upstream_id": "kling-4.5-preview",
				"relay_path": "/_relay/video",
				"aliases": ["kling-4.5"],
				"owned_by": "kling",
				"sizes": ["1280x720", "720x1280"],
				"seconds": [5, 10],
				"timeout_s": 1800,
				"content_ttl_s": 86400,
				"input_reference": true,
				"input_reference_mode": "metadata_content",
				"buyer_ref": true
			}
		]
	}`)
	gp, gs := writeSignedGatewayPolicyFiles(t, t.TempDir(), good, keyID, priv)
	snap, err := LoadAndVerifyGatewayPolicy(gp, gs, map[string]ed25519.PublicKey{keyID: pub}, legacySnap, now)
	if err != nil {
		t.Fatalf("valid video_relay_routes rejected: %v", err)
	}
	if len(snap.VideoRelayRoutes) != 1 || snap.VideoRelayRoutes[0].ID != "kling-4.5-preview" || !snap.VideoRelayRoutes[0].BuyerRef {
		t.Fatalf("unexpected VideoRelayRoutes: %+v", snap.VideoRelayRoutes)
	}

	// Clean feed check passes (note: no routed_rate_card required; media pricing lives in billing.media_rate_card).
	rewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default": runtimeParityEntry(100, 100, 200),
	})
	if err := ValidateGatewayPolicyAgainstFeeds(snap, AutotuneFeeds{}, rewards.RateCard, nil); err != nil {
		t.Fatalf("ValidateGatewayPolicyAgainstFeeds(clean) = %v", err)
	}
	// Collision with rewards.rate_card or autotune-candidates.json fails closed even when relay_routes/public_model_ids are empty.
	collidingRewards := runtimeParityRewards(map[string]config.RateCardEntry{
		"default":           runtimeParityEntry(100, 100, 200),
		"kling-4.5-preview": runtimeParityEntry(1000, 100, 2000),
	})
	if err := ValidateGatewayPolicyAgainstFeeds(snap, AutotuneFeeds{}, collidingRewards.RateCard, nil); err == nil {
		t.Fatal("expected video_relay_routes collision with rewards.rate_card to be rejected")
	}
	candidatesFeeds := AutotuneFeeds{
		AutotuneCandidatesJSON: []byte(`{"rows":{"kling-4.5":{"model_id":"kling-4.5","status":"recommendable"}}}`),
		AutotuneCandidatesSig:  []byte("sig"),
	}
	if err := ValidateGatewayPolicyAgainstFeeds(snap, candidatesFeeds, rewards.RateCard, nil); err == nil {
		t.Fatal("expected video_relay_routes alias collision with autotune-candidates.json to be rejected")
	}

	badCases := map[string]string{
		"inline api_key":                  `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"api_key":"secret"}]}`,
		"inline base_url":                 `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"base_url":"https://evil.example.invalid"}]}`,
		"inline ehbp":                     `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"ehbp_upstream_url":"http://127.0.0.1:18443"}]}`,
		"allowed_accounts forbidden":      `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"allowed_accounts":["acct_1"]}]}`,
		"restricted forbidden":            `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"restricted":true}]}`,
		"disallowed relay_path or":        `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/or","sizes":["720x1280"],"seconds":[5]}]}`,
		"disallowed relay_path traversal": `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video/../admin","sizes":["720x1280"],"seconds":[5]}]}`,
		"empty sizes":                     `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":[],"seconds":[5]}]}`,
		"uppercase size":                  `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720X1280"],"seconds":[5]}]}`,
		"dup size":                        `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280","720x1280"],"seconds":[5]}]}`,
		"empty seconds":                   `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[]}]}`,
		"zero seconds":                    `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[0]}]}`,
		"dup seconds":                     `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5,5]}]}`,
		"timeout too high":                `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"timeout_s":14401}]}`,
		"ttl below min":                   `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"content_ttl_s":3600}]}`,
		"mode without input_ref":          `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"input_reference_mode":"form_url"}]}`,
		"end_ref without input_ref":       `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"end_reference":true}]}`,
		"video_input with input_ref":      `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[2,3],"video_input":true,"input_reference":true}]}`,
		"video_input gapped seconds":      `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[2,3,5],"video_input":true}]}`,
		"bad input_ref mode":              `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"input_reference":true,"input_reference_mode":"raw"}]}`,
		"dup route id":                    `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]},{"id":"v1","upstream_id":"v2","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"alias == id":                     `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","aliases":["v1"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"collide with relay_routes":       `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000}],"video_relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"alias collide with relay_routes": `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/m":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/m","upstream_id":"m","relay_path":"/_relay/or","aliases":["shared-a"],"max_output_tokens":100,"context_window":1000}],"video_relay_routes":[{"id":"vendor/v","upstream_id":"v","relay_path":"/_relay/video","aliases":["shared-a"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"collide with public_model_ids":   `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"kling-4.5":"vendor/other"},"video_relay_routes":[{"id":"kling-4.5","upstream_id":"kling","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"malibu prefix":                   `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"malibu/kling","upstream_id":"kling","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"pool prefix":                     `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"pool/secret/kling","upstream_id":"kling","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"alias pool colon":                `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"kling-v","upstream_id":"kling","relay_path":"/_relay/video","aliases":["pool:kling"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"alias traversal":                 `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"kling-v","upstream_id":"kling","relay_path":"/_relay/video","aliases":["../evil"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"alias query chars":               `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"kling-v","upstream_id":"kling","relay_path":"/_relay/video","aliases":["foo?a=1#b"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"pub value targets video id":      `{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"kling-pub":"kling-v"},"video_relay_routes":[{"id":"kling-v","upstream_id":"kling","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
	}
	for name, raw := range badCases {
		bp, bs := writeSignedGatewayPolicyFiles(t, t.TempDir(), []byte(raw), keyID, priv)
		if _, err := LoadAndVerifyGatewayPolicy(bp, bs, map[string]ed25519.PublicKey{keyID: pub}, nil, now); err == nil {
			t.Fatalf("%s: expected rejection, got nil", name)
		}
	}

	// end_reference with input_reference is accepted and kept.
	er := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"end-vid","upstream_id":"ev","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"input_reference":true,"end_reference":true}]}`)
	erp, ers := writeSignedGatewayPolicyFiles(t, t.TempDir(), er, keyID, priv)
	erPol, err := LoadAndVerifyGatewayPolicy(erp, ers, map[string]ed25519.PublicKey{keyID: pub}, nil, now)
	if err != nil {
		t.Fatalf("end_reference with input_reference rejected: %v", err)
	}
	if erPol == nil || len(erPol.VideoRelayRoutes) != 1 || !erPol.VideoRelayRoutes[0].EndReference {
		t.Fatalf("end_reference not kept: %+v", erPol)
	}

	// video_input with every whole second listed is accepted and kept.
	vi := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"edit-vid","upstream_id":"ev","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[2,3,4],"video_input":true}]}`)
	vip, vis := writeSignedGatewayPolicyFiles(t, t.TempDir(), vi, keyID, priv)
	viPol, err := LoadAndVerifyGatewayPolicy(vip, vis, map[string]ed25519.PublicKey{keyID: pub}, nil, now)
	if err != nil {
		t.Fatalf("video_input route rejected: %v", err)
	}
	if viPol == nil || len(viPol.VideoRelayRoutes) != 1 || !viPol.VideoRelayRoutes[0].VideoInput {
		t.Fatalf("video_input not kept: %+v", viPol)
	}

	// "default-video" is allowed (only exact "default" is reserved).
	dv := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":9,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"default-video","upstream_id":"dv","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`)
	dp, ds := writeSignedGatewayPolicyFiles(t, t.TempDir(), dv, keyID, priv)
	if _, err := LoadAndVerifyGatewayPolicy(dp, ds, map[string]ed25519.PublicKey{keyID: pub}, nil, now); err != nil {
		t.Fatalf("default-video unexpectedly rejected: %v", err)
	}
}
