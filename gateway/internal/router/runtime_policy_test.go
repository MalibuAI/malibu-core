package router

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
)

func signGatewayPolicyEnvelope(t *testing.T, keyID string, priv ed25519.PrivateKey, rawPolicy []byte) GatewayPolicyEnvelope {
	t.Helper()
	signed := make([]byte, 0, len(GatewayPolicySignatureDomain)+len(rawPolicy))
	signed = append(signed, GatewayPolicySignatureDomain...)
	signed = append(signed, rawPolicy...)
	sig := ed25519.Sign(priv, signed)
	return GatewayPolicyEnvelope{
		PolicyBase64:    base64.StdEncoding.EncodeToString(rawPolicy),
		KeyID:           keyID,
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	}
}

func makeRuntimePolicyBaseConfig(pub ed25519.PublicKey, keyID string) config.Config {
	cfg := config.Default()
	cfg.RuntimePolicy = config.RuntimePolicyConfig{
		Enabled:             true,
		PollIntervalSeconds: 10,
		SigningPublicKeys: map[string]string{
			keyID: base64.StdEncoding.EncodeToString(pub),
		},
	}
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Coordinator.BuyerURL = "http://coordinator.test"
	cfg.Coordinator.OperatorURL = "http://coordinator.test"
	cfg.Coordinator.OperatorKey = "op-secret"
	cfg.Coordinator.ServiceToken = "svc-secret"
	return cfg
}

func TestVerifyAndResolveRuntimePolicySecurityClampsAndAntiRollback(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	baseCfg := makeRuntimePolicyBaseConfig(pub, "k1")
	base := runtimePolicyFromConfig(baseCfg)
	keyring, err := baseCfg.RuntimePolicy.Keyring()
	if err != nil {
		t.Fatal(err)
	}

	validDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        10,
		"generated_at":   now.Add(-time.Minute).Format(time.RFC3339),
		"expires_at":     now.Add(time.Hour).Format(time.RFC3339),
		"limits": map[string]any{
			"max_tokens_per_request": 16384,
			"model_max_output_tokens": map[string]int64{
				"Qwen/Qwen3-235B": 8192,
			},
		},
		"quotas": map[string]any{
			"account_concurrency":          12,
			"idless_dedupe_window_seconds": 45,
		},
		"retry_503": map[string]any{
			"enabled":      false,
			"max_attempts": 2,
		},
		"routing": map[string]any{
			"sticky_enabled": true,
			"sticky_ttl_s":   300,
		},
		"auth": map[string]any{
			"wholesale_account_ids": []string{"acct_wholesale_1"},
		},
	}
	rawValid, _ := json.Marshal(validDoc)
	envValid := signGatewayPolicyEnvelope(t, "k1", priv, rawValid)

	resolved, err := VerifyAndResolveRuntimePolicy(envValid, keyring, base, base, now)
	if err != nil {
		t.Fatalf("VerifyAndResolveRuntimePolicy valid failed: %v", err)
	}
	if resolved.Version != 10 || resolved.KeyID != "k1" || resolved.Source != "signed_coordinator" {
		t.Fatalf("unexpected resolved metadata: %+v", resolved)
	}
	if resolved.Limits.MaxTokensPerRequest != 16384 || resolved.Quotas.AccountConcurrency != 12 {
		t.Fatalf("unexpected resolved values: max_tokens=%d concurrency=%d", resolved.Limits.MaxTokensPerRequest, resolved.Quotas.AccountConcurrency)
	}
	if !resolved.IsWholesaleAccount("acct_wholesale_1") || !resolved.Routing.StickyEnabled || resolved.Retry503.Enabled {
		t.Fatalf("unexpected resolved wholesale/routing/retry state: %+v", resolved)
	}

	// Wrong key_id.
	badKeyEnv := envValid
	badKeyEnv.KeyID = "unknown"
	if _, err := VerifyAndResolveRuntimePolicy(badKeyEnv, keyring, base, resolved, now); err == nil {
		t.Fatal("expected unknown key_id failure")
	}

	// Missing domain separation in signature.
	rawSigNoDomain := ed25519.Sign(priv, rawValid)
	noDomainEnv := envValid
	noDomainEnv.SignatureBase64 = base64.StdEncoding.EncodeToString(rawSigNoDomain)
	if _, err := VerifyAndResolveRuntimePolicy(noDomainEnv, keyring, base, resolved, now); err == nil {
		t.Fatal("expected failure when domain separator omitted")
	}

	// Non-canonical base64 or trailing JSON tokens.
	trailingEnv := signGatewayPolicyEnvelope(t, "k1", priv, append(rawValid, []byte(` {"extra":1}`)...))
	if _, err := VerifyAndResolveRuntimePolicy(trailingEnv, keyring, base, resolved, now); err == nil {
		t.Fatal("expected failure for trailing JSON tokens")
	}

	// Excluded / unknown fields must be rejected structurally.
	for _, field := range []string{"features", "logging", "proxy", "zdr", "storage", "kill_switch", "router_backend"} {
		badDoc := map[string]any{
			"schema_version": GatewayPolicySchemaV1,
			"version":        11,
			"generated_at":   now.Format(time.RFC3339),
			field:            map[string]any{"x": 1},
		}
		rawBad, _ := json.Marshal(badDoc)
		if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawBad), keyring, base, resolved, now); err == nil {
			t.Fatalf("expected structural rejection for excluded top-level field %q", field)
		}
	}
	for _, nested := range []struct {
		section string
		field   string
		val     any
	}{
		{"quotas", "wallet_free_tier", map[string]any{"min_deposit_usd": 1}},
		{"quotas", "reaper_interval_hours", 2},
		{"quotas", "stale_settlement_hold_grace_hours", 48},
		{"auth", "key_hash_secret", "forged"},
	} {
		badDoc := map[string]any{
			"schema_version": GatewayPolicySchemaV1,
			"version":        11,
			"generated_at":   now.Format(time.RFC3339),
			nested.section: map[string]any{
				nested.field: nested.val,
			},
		}
		rawBad, _ := json.Marshal(badDoc)
		if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawBad), keyring, base, resolved, now); err == nil {
			t.Fatalf("expected structural rejection for excluded field %s.%s", nested.section, nested.field)
		}
	}

	// Negative value rejected.
	negDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"max_tokens_per_request": -5,
		},
	}
	rawNeg, _ := json.Marshal(negDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawNeg), keyring, base, resolved, now); err == nil {
		t.Fatal("expected failure on negative limit")
	}

	// Excluded boot-measured transport timeout fields must be rejected on decode.
	for _, excludedTimeout := range []string{"coordinator_header_timeout_seconds", "coordinator_connect_seconds"} {
		badTimeoutDoc := map[string]any{
			"schema_version": GatewayPolicySchemaV1,
			"version":        11,
			"generated_at":   now.Format(time.RFC3339),
			"timeouts": map[string]any{
				excludedTimeout: 30,
			},
		}
		rawBadTimeout, _ := json.Marshal(badTimeoutDoc)
		if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawBadTimeout), keyring, base, resolved, now); err == nil {
			t.Fatalf("expected structural rejection for boot-measured field timeouts.%s", excludedTimeout)
		}
	}

	// Cross-field timeout ordering against boot transport ResponseHeaderTimeout rejected.
	badTimeoutDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Format(time.RFC3339),
		"timeouts": map[string]any{
			"coordinator_admission_seconds": base.Timeouts.CoordinatorHeaderTimeoutSeconds + 50,
		},
	}
	rawBadTimeout, _ := json.Marshal(badTimeoutDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawBadTimeout), keyring, base, resolved, now); err == nil {
		t.Fatal("expected failure when coordinator_admission_seconds > boot coordinator_header_timeout_seconds")
	}

	// Duplicate and case-colliding JSON fields rejected cleanly.
	dupRaw := []byte(`{"schema_version":"` + GatewayPolicySchemaV1 + `","version":11,"generated_at":"` + now.Format(time.RFC3339) + `","limits":{"max_tokens_per_request":100,"max_tokens_per_request":200}}`)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, dupRaw), keyring, base, resolved, now); err == nil {
		t.Fatal("expected duplicate JSON field rejection")
	}
	upperRaw := []byte(`{"schema_version":"` + GatewayPolicySchemaV1 + `","version":11,"generated_at":"` + now.Format(time.RFC3339) + `","LIMITS":{"max_tokens_per_request":100}}`)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, upperRaw), keyring, base, resolved, now); err == nil {
		t.Fatal("expected non-lowercase schema field rejection")
	}
	foldRaw := []byte(`{"schema_version":"` + GatewayPolicySchemaV1 + `","version":11,"generated_at":"` + now.Format(time.RFC3339) + `","limit` + "\u017f" + `":{"max_tokens_per_request":100}}`)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, foldRaw), keyring, base, resolved, now); err == nil {
		t.Fatal("expected Unicode SimpleFold key rejection")
	}
	nestedUpperRaw := []byte(`{"schema_version":"` + GatewayPolicySchemaV1 + `","version":11,"generated_at":"` + now.Format(time.RFC3339) + `","limits":{"model_shared_concurrency":{"model_shared_concurrency":{"Max_In_Flight":2}}}}`)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, nestedUpperRaw), keyring, base, resolved, now); err == nil {
		t.Fatal("expected nested mixed-case field rejection inside model_shared_concurrency")
	}

	// sticky_enabled without auth.key_hash_secret rejected.
	noSecretBase := runtimePolicyFromConfig(func() config.Config {
		c := baseCfg
		c.Auth.KeyHashSecret = ""
		return c
	}())
	stickyDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Format(time.RFC3339),
		"routing": map[string]any{
			"sticky_enabled": true,
		},
	}
	rawSticky, _ := json.Marshal(stickyDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawSticky), keyring, noSecretBase, noSecretBase, now); err == nil {
		t.Fatal("expected failure for sticky_enabled=true without key_hash_secret")
	}

	// Untrimmed auth.wholesale_account_ids rejected cleanly.
	paddedDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Format(time.RFC3339),
		"auth": map[string]any{
			"wholesale_account_ids": []string{" acct_partner_1"},
		},
	}
	rawPadded, _ := json.Marshal(paddedDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawPadded), keyring, base, resolved, now); err == nil {
		t.Fatal("expected failure for whitespace-padded wholesale_account_ids")
	}

	// Monotonic anti-rollback & same-version hash conflict.
	rollbackDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        9,
		"generated_at":   now.Format(time.RFC3339),
	}
	rawRollback, _ := json.Marshal(rollbackDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawRollback), keyring, base, resolved, now); err == nil {
		t.Fatal("expected rollback rejection for version 9 < 10")
	}

	conflictDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        10,
		"generated_at":   now.Format(time.RFC3339),
		"quotas": map[string]any{
			"account_concurrency": 99,
		},
	}
	rawConflict, _ := json.Marshal(conflictDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawConflict), keyring, base, resolved, now); err == nil {
		t.Fatal("expected same-version SHA-256 conflict rejection")
	}

	// Expired policy and future skew rejected.
	expiredDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Add(-2 * time.Hour).Format(time.RFC3339),
		"expires_at":     now.Add(-time.Minute).Format(time.RFC3339),
	}
	rawExpired, _ := json.Marshal(expiredDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawExpired), keyring, base, resolved, now); err == nil {
		t.Fatal("expected expired policy rejection")
	}

	futureDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Add(10 * time.Minute).Format(time.RFC3339),
	}
	rawFuture, _ := json.Marshal(futureDoc)
	if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawFuture), keyring, base, resolved, now); err == nil {
		t.Fatal("expected future-skew policy rejection")
	}

	// Safety clamps apply cleanly and record ClampedFields.
	clampDoc := map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        11,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"request_body_bytes":         int64(512 << 20),
			"max_feedback_body_bytes":    1000,
			"max_feedback_comment_bytes": 5000,
			"model_max_output_tokens": map[string]int64{
				"Qwen/Qwen3-235B": config.ModelMaxOutputTokensCeiling + 50000,
			},
			"model_shared_concurrency": map[string]any{
				"shared-model": map[string]any{
					"max_in_flight":      5000,
					"exempt_account_ids": []string{"acct_exempt"},
				},
			},
		},
		"quotas": map[string]any{
			"idless_dedupe_window_seconds": 99999,
		},
		"retry_503": map[string]any{
			"max_attempts": 100,
		},
	}
	rawClamp, _ := json.Marshal(clampDoc)
	clamped, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, rawClamp), keyring, base, resolved, now)
	if err != nil {
		t.Fatalf("clamped policy unexpectedly failed: %v", err)
	}
	if clamped.Limits.RequestBodyBytes != 64<<20 {
		t.Fatalf("RequestBodyBytes=%d, want 64MiB", clamped.Limits.RequestBodyBytes)
	}
	if clamped.Limits.MaxFeedbackCommentBytes != 1000 {
		t.Fatalf("MaxFeedbackCommentBytes=%d, want 1000", clamped.Limits.MaxFeedbackCommentBytes)
	}
	if clamped.Quotas.IdlessDedupeWindowSeconds != 3600 {
		t.Fatalf("IdlessDedupeWindowSeconds=%d, want 3600", clamped.Quotas.IdlessDedupeWindowSeconds)
	}
	if clamped.Retry503.MaxAttempts != 16 {
		t.Fatalf("Retry503.MaxAttempts=%d, want 16", clamped.Retry503.MaxAttempts)
	}
	for _, wantField := range []string{
		"limits.max_feedback_comment_bytes",
		"limits.model_max_output_tokens",
		"limits.model_shared_concurrency",
		"limits.request_body_bytes",
		"quotas.idless_dedupe_window_seconds",
		"retry_503.max_attempts",
	} {
		if !slices.Contains(clamped.ClampedFields, wantField) {
			t.Fatalf("ClampedFields=%v missing %q", clamped.ClampedFields, wantField)
		}
	}
}

func TestRuntimePolicyPollerColdStartEndpointsAndHotReload(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)

	var coordStatus atomic.Int32
	coordStatus.Store(http.StatusNotFound)
	var coordBody atomic.Value
	coordBody.Store("")

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/gateway-policy" {
			return responseWithBody(int(coordStatus.Load()), http.Header{"Content-Type": []string{"application/json"}}, coordBody.Load().(string)), nil
		}
		if r.URL.Path == "/v1/models" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"qwen/qwen3-235b"}]}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}

	_, store, _, cfg := newTestHarnessConfig(t, auth.OAuthProvider(nil), func(c *config.Config) {
		c.RuntimePolicy = config.RuntimePolicyConfig{
			Enabled:             true,
			PollIntervalSeconds: 10,
			SigningPublicKeys: map[string]string{
				"k1": base64.StdEncoding.EncodeToString(pub),
			},
		}
		c.Coordinator.OperatorURL = "http://coordinator.test"
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Coordinator.OperatorKey = "op-secret"
		c.Coordinator.ServiceToken = "svc-secret"
		c.Auth.KeyHashSecret = "test-hash-secret"
		c.Limits.ModelMaxOutputTokens = map[string]int64{"qwen/qwen3-235b": 4096}
	})
	s := New(cfg, store, nil, WithNow(func() time.Time { return now }), WithHTTPClient(client))
	h := s.Handler()

	// Cold-start 404 keeps compose defaults cleanly.
	status, pollErr := s.PollRuntimePolicyOnce(context.Background())
	if pollErr != nil {
		t.Fatalf("cold-start 404 PollRuntimePolicyOnce failed: %v", pollErr)
	}
	if status.Source != "compose_default" || status.Version != 0 {
		t.Fatalf("unexpected cold-start status: %+v", status)
	}

	// Publish valid signed policy v1 updating concurrency, daily quota, dedupe, wholesale ID, model output limit, retry, routing, timeouts, capacity.
	rawV1, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        1,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"request_body_bytes":     int64(2048),
			"max_tokens_per_request": int64(24576),
			"model_max_output_tokens": map[string]int64{
				"qwen/qwen3-235b": 12288,
			},
		},
		"quotas": map[string]any{
			"account_daily_tokens":          int64(2_500_000),
			"account_concurrency":           19,
			"free_account_concurrency":      7,
			"wholesale_account_concurrency": 44,
			"idless_dedupe_window_seconds":  75,
		},
		"capacity": map[string]any{
			"monthly_budget_usd":                int64(9000),
			"ready_provider_degraded_threshold": 4,
			"tier_cooldown_seconds":             900,
		},
		"retry_503": map[string]any{
			"enabled":      true,
			"max_attempts": 5,
		},
		"routing": map[string]any{
			"sticky_enabled": true,
			"sticky_ttl_s":   600,
		},
		"timeouts": map[string]any{
			"coordinator_request_seconds": 45,
			"non_stream_request_seconds":  90,
		},
		"auth": map[string]any{
			"wholesale_account_ids": []string{"acct_ws_live"},
		},
	})
	envV1 := signGatewayPolicyEnvelope(t, "k1", priv, rawV1)
	envBytesV1, _ := json.Marshal(envV1)
	coordBody.Store(string(envBytesV1))
	coordStatus.Store(http.StatusOK)

	// Operator auth required for /admin/policy.
	unauthReq := httptest.NewRequest(http.MethodGet, "/admin/policy", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /admin/policy unauth code=%d, want 401", unauthRec.Code)
	}

	// POST /admin/policy/reload triggers pull & hot reload.
	reloadReq := httptest.NewRequest(http.MethodPost, "/admin/policy/reload", nil)
	reloadReq.Header.Set("Authorization", "Bearer op-secret")
	reloadRec := httptest.NewRecorder()
	h.ServeHTTP(reloadRec, reloadReq)
	if reloadRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/policy/reload code=%d body=%s", reloadRec.Code, reloadRec.Body.String())
	}

	// Verify live readers see reloaded policy immediately.
	s.noteAccountFunding("acct_funded", true)
	if got := s.concurrencyLimitForAccount("acct_funded"); got != 19 {
		t.Fatalf("funded account concurrency=%d, want 19", got)
	}
	if got := s.concurrencyLimitForAccount("acct_regular"); got != 7 {
		t.Fatalf("free account concurrency=%d, want 7", got)
	}
	if got := s.concurrencyLimitForAccount("acct_ws_live"); got != 44 {
		t.Fatalf("wholesale concurrency=%d, want 44", got)
	}
	if !s.isWholesaleAccount("acct_ws_live") {
		t.Fatal("expected acct_ws_live wholesale after reload")
	}
	if got := s.idlessDedupeWindow(); got != 75*time.Second {
		t.Fatalf("idlessDedupeWindow=%v, want 75s", got)
	}
	if got := s.effectiveAccountDailyQuota(context.Background()); got != 2_500_000 {
		t.Fatalf("daily quota=%d, want 2500000", got)
	}
	if got := s.policy().NonStreamRequestTimeout(); got != 90*time.Second {
		t.Fatalf("NonStreamRequestTimeout=%v, want 90s", got)
	}

	// /v1/models picks up updated model_max_output_tokens.
	fullKey := createAccountAndKey(t, store, cfg, "acct_regular")
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+fullKey)
	modelsReq.RemoteAddr = "1.2.3.4:1234"
	modelsRec := httptest.NewRecorder()
	h.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusOK || !strings.Contains(modelsRec.Body.String(), `"max_output_tokens":12288`) {
		t.Fatalf("/v1/models=%d body=%s", modelsRec.Code, modelsRec.Body.String())
	}

	// /v1/chat/completions enforces reloaded limits.request_body_bytes (2048).
	oversizeBody := strings.Repeat("a", 3000)
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"qwen/qwen3-235b","messages":[{"role":"user","content":"`+oversizeBody+`"}]}`))
	chatReq.Header.Set("Authorization", "Bearer "+fullKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.RemoteAddr = "1.2.3.4:1234"
	chatRec := httptest.NewRecorder()
	h.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize chat=%d want 413 body=%s", chatRec.Code, chatRec.Body.String())
	}

	// Coordinator timeout validation error returns 422 invalid_request (not 502 coordinator_unavailable) and preserves active v1.
	badTimeoutRaw, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        2,
		"generated_at":   now.Format(time.RFC3339),
		"timeouts": map[string]any{
			"coordinator_admission_seconds": 500,
		},
	})
	badBytes, _ := json.Marshal(signGatewayPolicyEnvelope(t, "k1", priv, badTimeoutRaw))
	coordBody.Store(string(badBytes))
	badReq := httptest.NewRequest(http.MethodPost, "/admin/policy/reload", nil)
	badReq.Header.Set("Authorization", "Bearer op-secret")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnprocessableEntity || !strings.Contains(badRec.Body.String(), `"invalid_request"`) {
		t.Fatalf("expected 422 invalid_request on timeout validation error, got %d body=%s", badRec.Code, badRec.Body.String())
	}
	if s.policy().Version != 1 {
		t.Fatalf("active version=%d after invalid v2, want 1", s.policy().Version)
	}

	// Coordinator 404 after active policy keeps v1 (never rolls back to compose defaults).
	coordStatus.Store(http.StatusNotFound)
	coordBody.Store(`{"error":{"code":"gateway_policy_not_configured"}}`)
	fetchErrReq := httptest.NewRequest(http.MethodPost, "/admin/policy/reload", nil)
	fetchErrReq.Header.Set("Authorization", "Bearer op-secret")
	fetchErrRec := httptest.NewRecorder()
	h.ServeHTTP(fetchErrRec, fetchErrReq)
	if fetchErrRec.Code != http.StatusBadGateway || !strings.Contains(fetchErrRec.Body.String(), `"coordinator_unavailable"`) {
		t.Fatalf("expected 502 coordinator_unavailable on 404 after v1, got %d body=%s", fetchErrRec.Code, fetchErrRec.Body.String())
	}
	if s.policy().Version != 1 {
		t.Fatalf("active version=%d after coordinator 404, want 1", s.policy().Version)
	}

	// /healthz and /metrics reflect policy telemetry.
	hzReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	hzRec := httptest.NewRecorder()
	h.ServeHTTP(hzRec, hzReq)
	if hzRec.Code != http.StatusOK || !strings.Contains(hzRec.Body.String(), `"policy_version":1`) {
		t.Fatalf("/healthz=%d body=%s", hzRec.Code, hzRec.Body.String())
	}

	metReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metRec := httptest.NewRecorder()
	h.ServeHTTP(metRec, metReq)
	body := metRec.Body.String()
	for _, wantMetric := range []string{
		"macprovider_gateway_policy_version 1",
		"macprovider_gateway_policy_reloads_total 1",
		"macprovider_gateway_policy_verify_errors_total 1",
		"macprovider_gateway_policy_fetch_errors_total 1",
	} {
		if !strings.Contains(body, wantMetric) {
			t.Fatalf("/metrics missing %q:\n%s", wantMetric, body)
		}
	}
}

func TestRuntimePolicyLongPromptLimit(t *testing.T) {
	entry := func(fields string) *gatewayPolicyLimits {
		var l gatewayPolicyLimits
		if err := json.Unmarshal([]byte(`{"model_shared_concurrency":{"M":{"max_in_flight":5`+fields+`}}}`), &l); err != nil {
			t.Fatal(err)
		}
		return &l
	}
	measured := map[string]config.ModelSharedConcurrency{"m": {MaxInFlight: 7, LongPromptTokens: 8000, LongPromptMaxInFlight: 3}}
	for _, tc := range []struct {
		name, fields string
		base         map[string]config.ModelSharedConcurrency
		tokens       int64
		max          int
		wantClamped  bool
		wantErr      string
	}{
		{name: "omitted keeps the measured pair", base: measured, tokens: 8000, max: 3},
		{name: "omitted without a measured pair"},
		{name: "one field overrides", fields: `,"long_prompt_max_in_flight":4`, base: measured, tokens: 8000, max: 4},
		{name: "both set", fields: `,"long_prompt_tokens":100,"long_prompt_max_in_flight":1`, tokens: 100, max: 1},
		{name: "zero turns it off", fields: `,"long_prompt_max_in_flight":0`, base: measured},
		{name: "measured places above the policy maximum", base: map[string]config.ModelSharedConcurrency{"m": {MaxInFlight: 9, LongPromptTokens: 8000, LongPromptMaxInFlight: 6}}, tokens: 8000, max: 5, wantClamped: true},
		{name: "explicit places above the maximum", fields: `,"long_prompt_max_in_flight":6`, base: measured, wantErr: "<= max_in_flight"},
		{name: "half a pair", fields: `,"long_prompt_tokens":100`, wantErr: "set together"},
		{name: "negative", fields: `,"long_prompt_tokens":-1`, base: measured, wantErr: "must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &RuntimePolicy{Limits: config.LimitsConfig{ModelSharedConcurrency: tc.base}}
			var clamped []string
			err := applyPolicyLimits(entry(tc.fields), next, &clamped)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			next.Limits = cloneLimitsConfig(next.Limits)
			next.rebuildLookups()
			rule := next.normalizedSharedSlots["m"]
			if rule.MaxInFlight != 5 || rule.LongPromptTokens != tc.tokens || rule.LongPromptMaxInFlight != tc.max {
				t.Fatalf("rule=%+v", rule)
			}
			if got := slices.Contains(clamped, "limits.model_shared_concurrency"); got != tc.wantClamped {
				t.Fatalf("clamped=%v want %t", clamped, tc.wantClamped)
			}
		})
	}
}

func TestRuntimePolicyModelSharedConcurrencyHotResize(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)

	var coordBody atomic.Value
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/gateway-policy" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, coordBody.Load().(string)), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}

	_, store, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.RuntimePolicy = config.RuntimePolicyConfig{
			Enabled:             true,
			PollIntervalSeconds: 10,
			SigningPublicKeys: map[string]string{
				"k1": base64.StdEncoding.EncodeToString(pub),
			},
		}
		c.Coordinator.OperatorURL = "http://coordinator.test"
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Coordinator.OperatorKey = "op-secret"
		c.Coordinator.ServiceToken = "svc-secret"
		c.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
			"hot-slot-model": {MaxInFlight: 1, ExemptAccountIDs: []string{"acct_init_exempt"}},
		}
	})
	s := New(cfg, store, nil, WithNow(func() time.Time { return now }), WithHTTPClient(client))
	s.modelSlotWait = 2 * time.Second

	hold, err := s.acquireModelSlot(context.Background(), "hot-slot-model", "acct_holder", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()

	wait1Done := make(chan func(), 1)
	wait2Done := make(chan func(), 1)
	wait3Done := make(chan func(), 1)
	spawnWaiter := func(acct string, ch chan<- func()) {
		go func() {
			rel, err := s.acquireModelSlot(context.Background(), "hot-slot-model", acct, 8)
			if err != nil {
				t.Errorf("%s acquireModelSlot failed: %v", acct, err)
				return
			}
			ch <- rel
		}()
	}

	spawnWaiter("acct_first", wait1Done)
	// Wait until acct_first is queued before spawning acct_second / acct_exempt_later.
	slots := s.modelSlots[config.NormalizeModelKey("hot-slot-model")]
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		slots.mu.Lock()
		queued := len(slots.waiters)
		slots.mu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("acct_first did not enqueue")
		}
	}
	spawnWaiter("acct_second", wait2Done)
	spawnWaiter("acct_exempt_later", wait3Done)
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		slots.mu.Lock()
		queued := len(slots.waiters)
		slots.mu.Unlock()
		if queued == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiters did not enqueue")
		}
	}

	// Raise max_in_flight from 1 -> 2 and add acct_exempt_later to exempt_account_ids.
	rawV1, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        1,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"model_shared_concurrency": map[string]any{
				"hot-slot-model": map[string]any{
					"max_in_flight":      2,
					"exempt_account_ids": []string{"acct_init_exempt", "acct_exempt_later"},
				},
			},
		},
	})
	envV1, _ := json.Marshal(signGatewayPolicyEnvelope(t, "k1", priv, rawV1))
	coordBody.Store(string(envV1))
	if _, err := s.PollRuntimePolicyOnce(context.Background()); err != nil {
		t.Fatalf("PollRuntimePolicyOnce v1 failed: %v", err)
	}

	// Head waiter acct_first gets the new 2nd slot, and acct_exempt_later bypasses immediately.
	select {
	case rel := <-wait1Done:
		defer rel()
	case <-time.After(time.Second):
		t.Fatal("acct_first did not unblock when max_in_flight increased")
	}
	select {
	case rel := <-wait3Done:
		defer rel()
	case <-time.After(time.Second):
		t.Fatal("acct_exempt_later did not bypass when exempted")
	}
	// acct_second stays queued while hold + acct_first occupy max_in_flight=2.
	select {
	case <-wait2Done:
		t.Fatal("acct_second unblocked prematurely while 2 slots full")
	case <-time.After(50 * time.Millisecond):
	}

	// Removing hot-slot-model from model_shared_concurrency unblocks acct_second immediately.
	rawV2, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        2,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"model_shared_concurrency": map[string]any{},
		},
	})
	envV2, _ := json.Marshal(signGatewayPolicyEnvelope(t, "k1", priv, rawV2))
	coordBody.Store(string(envV2))
	if _, err := s.PollRuntimePolicyOnce(context.Background()); err != nil {
		t.Fatalf("PollRuntimePolicyOnce v2 failed: %v", err)
	}
	select {
	case rel := <-wait2Done:
		rel()
	case <-time.After(time.Second):
		t.Fatal("acct_second did not unblock when shared limit removed")
	}
}

func TestRuntimePolicyPartialReversionClearingCollisionsAndNonBlockingMetrics(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	baseCfg := makeRuntimePolicyBaseConfig(pub, "k1")
	baseCfg.Limits.MaxTokensPerRequest = 4096
	baseCfg.Limits.ModelMaxOutputTokens = map[string]int64{"qwen/qwen3-235b": 2048}
	baseCfg.Auth.WholesaleAccountIDs = []string{"acct_ws_base"}
	baseCfg.RouterBackend.Enabled = true
	baseCfg.RouterBackend.TimeoutSeconds = 10750
	base := runtimePolicyFromConfig(baseCfg)
	keyring, _ := baseCfg.RuntimePolicy.Keyring()

	// v1 overrides max_tokens, clears model_max_output_tokens & wholesale_account_ids, and satisfies router upper bound.
	noRouterBase := runtimePolicyFromConfig(makeRuntimePolicyBaseConfig(pub, "k1"))
	v1Raw, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        1,
		"generated_at":   now.Format(time.RFC3339),
		"limits": map[string]any{
			"max_tokens_per_request":  9999,
			"model_max_output_tokens": map[string]int64{},
		},
		"auth": map[string]any{
			"wholesale_account_ids": []string{},
		},
	})
	v1, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, v1Raw), keyring, base, base, now)
	if err == nil {
		t.Fatal("expected requireRouterUpperBound failure when routerBackendTimeoutSec+60 > 10800")
	}

	v1, err = VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, v1Raw), keyring, noRouterBase, noRouterBase, now)
	if err != nil {
		t.Fatalf("v1 failed: %v", err)
	}
	if v1.Limits.MaxTokensPerRequest != 9999 {
		t.Fatalf("v1 MaxTokensPerRequest=%d, want 9999", v1.Limits.MaxTokensPerRequest)
	}
	if len(v1.Limits.ModelMaxOutputTokens) != 0 || v1.IsWholesaleAccount("acct_ws_base") {
		t.Fatalf("explicit empty collections should clear base values: outputs=%v ws=%v", v1.Limits.ModelMaxOutputTokens, v1.WholesaleAccountIDs)
	}

	// v2 omits limits and auth -> reverts to base compose values, not v1 overrides.
	v2Raw, _ := json.Marshal(map[string]any{
		"schema_version": GatewayPolicySchemaV1,
		"version":        2,
		"generated_at":   now.Format(time.RFC3339),
	})
	v2, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, v2Raw), keyring, base, v1, now)
	if err == nil {
		t.Fatal("expected v2 with router_backend upper bound violation to fail")
	}
	v2, err = VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, v2Raw), keyring, noRouterBase, v1, now)
	if err != nil {
		t.Fatalf("v2 failed: %v", err)
	}
	if v2.Limits.MaxTokensPerRequest != noRouterBase.Limits.MaxTokensPerRequest {
		t.Fatalf("v2 MaxTokensPerRequest=%d, want base %d", v2.Limits.MaxTokensPerRequest, noRouterBase.Limits.MaxTokensPerRequest)
	}

	// NormalizeModelKey collision rejection in model_max_output_tokens & model_shared_concurrency.
	for _, section := range []map[string]any{
		{"model_max_output_tokens": map[string]int64{"Qwen/Qwen3-235B": 1000, "qwen/qwen3-235b": 2000}},
		{"model_shared_concurrency": map[string]any{
			"Qwen/Qwen3-235B": map[string]any{"max_in_flight": 2},
			"qwen/qwen3-235b": map[string]any{"max_in_flight": 3},
		}},
	} {
		colRaw, _ := json.Marshal(map[string]any{
			"schema_version": GatewayPolicySchemaV1,
			"version":        3,
			"generated_at":   now.Format(time.RFC3339),
			"limits":         section,
		})
		if _, err := VerifyAndResolveRuntimePolicy(signGatewayPolicyEnvelope(t, "k1", priv, colRaw), keyring, noRouterBase, v2, now); err == nil {
			t.Fatalf("expected NormalizeModelKey collision error for %+v", section)
		}
	}

	// Verify routerBackend.clientForNonStreamHeader increases Transport.ResponseHeaderTimeout cleanly.
	mgr := newRouterBackendManager(config.RouterBackendConfig{Enabled: true, TimeoutSeconds: 30}, "sec", 30*time.Second)
	if mgr.clientForNonStreamHeader(60*time.Second) != mgr.nonStreamClient {
		t.Fatal("expected boot nonStreamClient when header <= nonStreamHeaderTimeout")
	}
	raised := mgr.clientForNonStreamHeader(120 * time.Second)
	if raised == mgr.nonStreamClient {
		t.Fatal("expected distinct dynamic client when header > boot nonStreamHeaderTimeout")
	}
	if tr, ok := raised.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 120*time.Second {
		t.Fatalf("expected ResponseHeaderTimeout=120s, got %+v", raised.Transport)
	}
	attemptRaised := mgr.clientForAttemptWithNonStreamHeader(15*time.Second, 120*time.Second, false)
	if tr, ok := attemptRaised.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 120*time.Second {
		t.Fatalf("expected attempt non-stream ResponseHeaderTimeout=120s, got %+v", attemptRaised.Transport)
	}

	// Verify GET /metrics and GET /admin/policy do not block while PollRuntimePolicyOnce waits on coordinator HTTP I/O.
	pollEntered := make(chan struct{})
	releasePoll := make(chan struct{})
	gateClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/gateway-policy" {
			close(pollEntered)
			<-releasePoll
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	_, store, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.RuntimePolicy = baseCfg.RuntimePolicy
		c.Coordinator.OperatorURL = "http://coordinator.test"
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Coordinator.OperatorKey = "op-secret"
		c.Coordinator.ServiceToken = "svc-secret"
	})
	srv := New(cfg, store, nil, WithHTTPClient(gateClient))
	h := srv.Handler()
	pollDone := make(chan struct{})
	go func() {
		_, _ = srv.PollRuntimePolicyOnce(context.Background())
		close(pollDone)
	}()
	<-pollEntered
	metRec := httptest.NewRecorder()
	h.ServeHTTP(metRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if metRec.Code != http.StatusOK {
		t.Fatalf("/metrics while poll in-flight=%d", metRec.Code)
	}
	stReq := httptest.NewRequest(http.MethodGet, "/admin/policy", nil)
	stReq.Header.Set("Authorization", "Bearer op-secret")
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("/admin/policy while poll in-flight=%d", stRec.Code)
	}
	close(releasePoll)
	<-pollDone
}
