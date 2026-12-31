package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestKeySafetyControlsAllowedModelsAndLockedEnforcement(t *testing.T) {
	var mu sync.Mutex
	policies := map[string]coordinatorKeyBudget{}
	var chatDispatches atomic.Int32

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		if r.URL.Path == prepaidUpstreamPrefix+"key-budgets" && r.Method == http.MethodGet {
			mu.Lock()
			data := make([]coordinatorKeyBudget, 0, len(policies))
			for _, b := range policies {
				data = append(data, b)
			}
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, nil, string(raw)), nil
		}
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodPut {
			keyID := strings.TrimPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/")
			var req map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return responseWithBody(http.StatusBadRequest, nil, `{"error":{"code":"invalid_request_body"}}`), nil
			}
			mu.Lock()
			b := policies[keyID]
			b.KeyID = keyID
			if b.BudgetInterval == "" {
				b.BudgetInterval = "none"
			}
			if raw, ok := req["budget_credits"]; ok {
				if string(raw) == "null" {
					b.BudgetCredits = nil
				} else {
					var v int64
					_ = json.Unmarshal(raw, &v)
					b.BudgetCredits = &v
				}
			}
			if raw, ok := req["budget_interval"]; ok {
				_ = json.Unmarshal(raw, &b.BudgetInterval)
				if b.BudgetInterval != "none" {
					b.BudgetPeriodStart = "2026-04-17T00:00:00Z"
				} else {
					b.BudgetPeriodStart = ""
				}
			}
			if raw, ok := req["allowed_models"]; ok {
				var models []string
				_ = json.Unmarshal(raw, &models)
				b.AllowedModels = models
			}
			if raw, ok := req["spend_alert_webhook_url"]; ok {
				if string(raw) == "null" {
					b.SpendAlertWebhookURL = ""
					b.SpendAlertSecretSet = false
				} else {
					_ = json.Unmarshal(raw, &b.SpendAlertWebhookURL)
					if b.SpendAlertWebhookURL != "" {
						b.SpendAlertSecretSet = true
						b.SpendAlertSigningSecret = "whsec_onetime_secret"
					}
				}
			}
			if raw, ok := req["spend_alert_thresholds_pct"]; ok {
				var pcts []int
				_ = json.Unmarshal(raw, &pcts)
				b.SpendAlertThresholdsPct = pcts
			}
			policies[keyID] = b
			resp := b
			b.SpendAlertSigningSecret = ""
			policies[keyID] = b
			mu.Unlock()
			out, _ := json.Marshal(resp)
			return responseWithBody(http.StatusOK, nil, string(out)), nil
		}
		chatDispatches.Add(1)
		return responseWithBody(http.StatusOK, allowanceOKHeaders("allowance", "0"), retryChatSuccessBody), nil
	})}
	h, st, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	if err := st.CreateAccount(context.Background(), storage.Account{
		AccountID:        "acct_safety",
		Status:           "active",
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	agentKey, agentRec := issueKey(t, st, cfg, "acct_safety")
	agentKeyID := agentRec.KeyID
	ownerKey, _ := issueKey(t, st, cfg, "acct_safety")

	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Owner sets allowed_models (with alias), budget_interval, and spend_alert_webhook_url on agentKey.
	rec := do(http.MethodPatch, "/v1/keys/"+agentKeyID, ownerKey, `{
		"allowed_models": ["malibu/deepseek/deepseek-v4-flash", "deepseek-v4-flash"],
		"budget_interval": "daily",
		"spend_alert_webhook_url": "https://hooks.example.com/spend",
		"spend_alert_thresholds_pct": [80, 100]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PATCH: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"allowed_models":["deepseek-v4-flash"]`) {
		t.Fatalf("expected canonicalized allowed_models, got %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"spend_alert_signing_secret":"whsec_onetime_secret"`) {
		t.Fatalf("expected one-time signing secret in PATCH response, got %s", rec.Body)
	}

	// Disallowed model fails closed with 403 model_not_allowed_for_key BEFORE dispatch!
	chatRec := postChat(t, h, agentKey, `{"model":"qwen3-32b","messages":[{"role":"user","content":"hi"}]}`, nil)
	if chatRec.Code != http.StatusForbidden || !strings.Contains(chatRec.Body.String(), "model_not_allowed_for_key") {
		t.Fatalf("disallowed model expected 403 model_not_allowed_for_key, got %d %s", chatRec.Code, chatRec.Body)
	}
	if chatDispatches.Load() != 0 {
		t.Fatalf("disallowed model must not reach coordinator dispatch, hits=%d", chatDispatches.Load())
	}

	// Allowed model (via alias) succeeds!
	chatRec = postChat(t, h, agentKey, `{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`, nil)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("allowed model alias expected 200, got %d %s", chatRec.Code, chatRec.Body)
	}
	if chatDispatches.Load() != 1 {
		t.Fatalf("allowed model expected 1 dispatch, got %d", chatDispatches.Load())
	}

	// agentKey has current_key_locked: true and sees masked webhook URL on GET /v1/keys.
	listRec := do(http.MethodGet, "/v1/keys", agentKey, "")
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"current_key_locked":true`) {
		t.Fatalf("expected current_key_locked:true, got %d %s", listRec.Code, listRec.Body)
	}
	if strings.Contains(listRec.Body.String(), "hooks.example.com") || !strings.Contains(listRec.Body.String(), maskedWebhookURL) {
		t.Fatalf("locked key must see masked webhook URL, got %s", listRec.Body)
	}

	// Locked key MUST be refused (403 key_budget_locked) on EVERY new safety-control field.
	for _, body := range []string{
		`{"allowed_models":[]}`,
		`{"allowed_models":["qwen3-32b"]}`,
		`{"budget_interval":"monthly"}`,
		`{"budget_credits":999999}`,
		`{"spend_alert_webhook_url":null}`,
		`{"spend_alert_webhook_url":"https://evil.example.com/hook"}`,
		`{"spend_alert_thresholds_pct":[100]}`,
		`{"rotate_spend_alert_secret":true}`,
	} {
		if r := do(http.MethodPatch, "/v1/keys/"+agentKeyID, agentKey, body); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "key_budget_locked") {
			t.Fatalf("locked key PATCH %s: want 403 key_budget_locked, got %d %s", body, r.Code, r.Body)
		}
	}

	// Locked key with allowed_models (even without budget_credits) cannot rotate.
	if r := do(http.MethodPost, "/auth/api-keys", agentKey, ""); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "key_budget_rotation_blocked") {
		t.Fatalf("locked key rotation: want 409 key_budget_rotation_blocked, got %d %s", r.Code, r.Body)
	}

	// Locked key STILL allowed to revoke ITSELF.
	if r := do(http.MethodPost, "/auth/api-keys/"+agentKeyID+"/revoke", agentKey, ""); r.Code != http.StatusOK {
		t.Fatalf("locked key self-revoke: want 200, got %d %s", r.Code, r.Body)
	}
}

// A key whose gateway allowlist mirror is missing (fresh gateway.db, failed
// write, pre-#154 key) is re-read from the coordinator before dispatch and
// fails closed when the coordinator cannot answer.
func TestKeyAllowedModelsUnsyncedMirrorResyncsAndFailsClosed(t *testing.T) {
	var coordinatorDown atomic.Bool
	var dispatches atomic.Int32
	var keyID atomic.Value
	keyID.Store("")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		if r.URL.Path == prepaidUpstreamPrefix+"key-budgets" && r.Method == http.MethodGet {
			if coordinatorDown.Load() {
				return responseWithBody(http.StatusBadGateway, nil, `{}`), nil
			}
			raw, _ := json.Marshal(map[string]any{"data": []coordinatorKeyBudget{{KeyID: keyID.Load().(string), BudgetInterval: "none", AllowedModels: []string{"some-other-model"}}}})
			return responseWithBody(http.StatusOK, nil, string(raw)), nil
		}
		dispatches.Add(1)
		return responseWithBody(http.StatusInternalServerError, nil, `{}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_unsynced_allowlist")
	validation, err := store.ValidateAPIKeyHash(context.Background(), auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret).Hash(key))
	if err != nil {
		t.Fatal(err)
	}
	keyID.Store(validation.KeyID)
	if err := store.InvalidateAPIKeyAllowedModels(context.Background(), validation.KeyID); err != nil {
		t.Fatal(err)
	}

	coordinatorDown.Store(true)
	resp := postChat(t, h, key, `{"model":"dsv4","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusServiceUnavailable || !strings.Contains(resp.Body.String(), "key_budgets_unavailable") {
		t.Fatalf("unsynced key with coordinator down must fail closed: %d %s", resp.Code, resp.Body.String())
	}

	coordinatorDown.Store(false)
	resp = postChat(t, h, key, `{"model":"dsv4","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "model_not_allowed_for_key") {
		t.Fatalf("resynced allowlist must refuse the model: %d %s", resp.Code, resp.Body.String())
	}
	if dispatches.Load() != 0 {
		t.Fatalf("refused requests must not dispatch, got %d", dispatches.Load())
	}
	after, err := store.ValidateAPIKeyHash(context.Background(), auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret).Hash(key))
	if err != nil || !after.AllowedModelsSynced || len(after.AllowedModels) != 1 {
		t.Fatalf("resync must store the mirror: %+v %v", after, err)
	}
}

// A coordinator without the key-budget route reads as "no policy" for the
// request but is never stored; a re-read never overwrites an existing row.
func TestKeyAllowedModelsAbsentRouteNotPersistedAndInsertOnly(t *testing.T) {
	var lists atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		if r.URL.Path == prepaidUpstreamPrefix+"key-budgets" && r.Method == http.MethodGet {
			lists.Add(1)
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
			`{"id":"c","object":"chat.completion","created":1,"model":"dsv4","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_absent_route")
	hash := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret).Hash(key)
	v, err := store.ValidateAPIKeyHash(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InvalidateAPIKeyAllowedModels(context.Background(), v.KeyID); err != nil {
		t.Fatal(err)
	}
	_ = postChat(t, h, key, `{"model":"dsv4","messages":[{"role":"user","content":"hi"}]}`, nil)
	if lists.Load() == 0 {
		t.Fatal("unsynced key must re-read the coordinator")
	}
	after, _ := store.ValidateAPIKeyHash(context.Background(), hash)
	if after.AllowedModelsSynced || after.DefaultTrustTier != "" {
		t.Fatalf("a 404 answer must not be stored as a synced mirror: %+v", after)
	}
	if err := store.SetAPIKeyAllowedModels(context.Background(), v.KeyID, []string{"new-model"}, "standard", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertAPIKeyAllowedModelsIfAbsent(context.Background(), v.KeyID, nil, "standard", time.Now()); err != nil {
		t.Fatal(err)
	}
	after, _ = store.ValidateAPIKeyHash(context.Background(), hash)
	if len(after.AllowedModels) != 1 || after.AllowedModels[0] != "new-model" {
		t.Fatalf("re-read must not overwrite a newer mirror: %+v", after.AllowedModels)
	}
}

func TestKeyDefaultTrustTierPatchListLockAndRotation(t *testing.T) {
	var mu sync.Mutex
	budgets := map[string]coordinatorKeyBudget{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		if r.URL.Path == prepaidUpstreamPrefix+"key-budgets" && r.Method == http.MethodGet {
			list := make([]coordinatorKeyBudget, 0, len(budgets))
			for _, b := range budgets {
				list = append(list, b)
			}
			raw, _ := json.Marshal(map[string]any{"data": list})
			return responseWithBody(http.StatusOK, nil, string(raw)), nil
		}
		if strings.HasPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/") && r.Method == http.MethodPut {
			keyID := strings.TrimPrefix(r.URL.Path, prepaidUpstreamPrefix+"key-budgets/")
			var req map[string]json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&req)
			b := budgets[keyID]
			b.KeyID = keyID
			if b.BudgetInterval == "" {
				b.BudgetInterval = "none"
			}
			if raw, ok := req["default_trust_tier"]; ok {
				var tier string
				_ = json.Unmarshal(raw, &tier)
				if tier == "" {
					tier = trustTierStandard
				}
				b.DefaultTrustTier = tier
			}
			budgets[keyID] = b
			raw, _ := json.Marshal(b)
			return responseWithBody(http.StatusOK, nil, string(raw)), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	ownerKey := createAccountAndKey(t, store, cfg, "acct_trust_tier_controls")
	agentKey, agentRec := issueKey(t, store, cfg, "acct_trust_tier_controls")
	agentKeyID := agentRec.KeyID
	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)

	do := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Default on GET /v1/keys is "standard".
	rec := do(http.MethodGet, "/v1/keys", ownerKey, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"standard"`) {
		t.Fatalf("GET /v1/keys default: %d %s", rec.Code, rec.Body)
	}

	// Invalid values fail closed with 400 invalid_default_trust_tier.
	for _, bad := range []string{
		`{"default_trust_tier":"bogus"}`,
		`{"default_trust_tier":"TEE"}`,
		`{"default_trust_tier":" zdr "}`,
		`{"default_trust_tier":123}`,
	} {
		if r := do(http.MethodPatch, "/v1/keys/"+agentKeyID, ownerKey, bad); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), `"invalid_default_trust_tier"`) {
			t.Fatalf("PATCH %s: want 400 invalid_default_trust_tier, got %d %s", bad, r.Code, r.Body)
		}
	}

	// Owner sets default_trust_tier = "tee" on agentKey.
	rec = do(http.MethodPatch, "/v1/keys/"+agentKeyID, ownerKey, `{"default_trust_tier":"tee"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"tee"`) {
		t.Fatalf("PATCH tee: %d %s", rec.Code, rec.Body)
	}
	v, err := store.ValidateAPIKeyHash(context.Background(), km.Hash(agentKey))
	if err != nil || !v.AllowedModelsSynced || v.DefaultTrustTier != trustTierTEE {
		t.Fatalf("mirrored default_trust_tier = %+v %v", v, err)
	}

	// Key with non-standard default_trust_tier cannot rotate (would drop the tier).
	if r := do(http.MethodPost, "/auth/api-keys", agentKey, ""); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "key_budget_rotation_blocked") {
		t.Fatalf("non-standard default_trust_tier key rotation: want 409 key_budget_rotation_blocked, got %d %s", r.Code, r.Body)
	}

	// Owner resets via null and empty string -> both normalize to standard.
	rec = do(http.MethodPatch, "/v1/keys/"+agentKeyID, ownerKey, `{"default_trust_tier":null}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"standard"`) {
		t.Fatalf("PATCH null: %d %s", rec.Code, rec.Body)
	}
	rec = do(http.MethodPatch, "/v1/keys/"+agentKeyID, ownerKey, `{"default_trust_tier":""}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default_trust_tier":"standard"`) {
		t.Fatalf("PATCH empty: %d %s", rec.Code, rec.Body)
	}
}
