package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestResellerChildAndProvisioningRouteAllowlists(t *testing.T) {
	childAllowed := [][2]string{
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/messages/count_tokens"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodGet, "/v1/models"},
	}
	for _, tc := range childAllowed {
		if !resellerChildRouteAllowed(tc[0], tc[1]) {
			t.Errorf("child route should be allowed: %s %s", tc[0], tc[1])
		}
	}
	childDenied := [][2]string{
		{http.MethodGet, "/v1/models/extra"},
		{http.MethodGet, "/v1/balance"},
		{http.MethodGet, "/v1/keys"},
		{http.MethodPost, "/v1/keys"},
		{http.MethodGet, "/v1/plans/me"},
		{http.MethodPost, "/v1/plans/subscribe"},
		{http.MethodGet, "/v1/payout/summary"},
		{http.MethodGet, "/v1/affiliate/summary"},
		{http.MethodGet, "/v1/usage"},
		{http.MethodGet, "/v1/activity"},
		{http.MethodDelete, "/v1/sticky"},
		{http.MethodPost, "/v1/videos"},
		{http.MethodGet, "/v1/videos/vid_1"},
		{http.MethodPost, "/v1/images/generations"},
		{http.MethodPost, "/v1/audio/speech"},
		{http.MethodGet, "/v1/realtime"},
		{http.MethodPost, "/v1/swarm/completions"},
		{http.MethodPost, "/auth/api-keys"},
		{http.MethodPost, "/auth/api-keys/key_1/revoke"},
		{http.MethodGet, "/v1/tickets"},
	}
	for _, tc := range childDenied {
		if resellerChildRouteAllowed(tc[0], tc[1]) {
			t.Errorf("child route MUST be forbidden: %s %s", tc[0], tc[1])
		}
	}

	provAllowed := [][2]string{
		{http.MethodGet, "/v1/keys"},
		{http.MethodPost, "/v1/keys"},
		{http.MethodGet, "/v1/keys/key_1"},
		{http.MethodPatch, "/v1/keys/key_1"},
		{http.MethodPost, "/v1/keys/key_1/topup"},
		{http.MethodPost, "/v1/keys/key_1/revoke"},
		{http.MethodGet, "/v1/balance"},
	}
	for _, tc := range provAllowed {
		if !resellerProvisioningRouteAllowed(tc[0], tc[1]) {
			t.Errorf("provisioning route should be allowed: %s %s", tc[0], tc[1])
		}
	}
	provDenied := [][2]string{
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/responses"},
		{http.MethodPost, "/v1/balance"},
		{http.MethodPost, "/v1/balance/stripe/checkout"},
		{http.MethodPost, "/v1/plans/subscribe"},
		{http.MethodGet, "/v1/payout/summary"},
		{http.MethodPost, "/auth/api-keys"},
		{http.MethodPost, "/auth/api-keys/key_1/revoke"},
		{http.MethodDelete, "/v1/keys/key_1"},
	}
	for _, tc := range provDenied {
		if resellerProvisioningRouteAllowed(tc[0], tc[1]) {
			t.Errorf("provisioning route MUST be forbidden: %s %s", tc[0], tc[1])
		}
	}
}

func TestResellerKeyPrefixesAndNeverSelfUnlock(t *testing.T) {
	km := auth.NewKeyManager("mp_", "sha256", "")
	child, cRec, err := km.GenerateResellerChild("acct_r")
	if err != nil {
		t.Fatalf("GenerateResellerChild: %v", err)
	}
	if !auth.IsResellerChildKey(child) || cRec.KeyKind != storage.KeyKindResellerChild {
		t.Fatalf("unexpected child key: prefix=%s kind=%s", cRec.KeyHashPrefix, cRec.KeyKind)
	}
	prov, pRec, err := km.GenerateResellerProvisioning("acct_r")
	if err != nil {
		t.Fatalf("GenerateResellerProvisioning: %v", err)
	}
	if !auth.IsResellerProvisioningKey(prov) || pRec.KeyKind != storage.KeyKindResellerProvisioning {
		t.Fatalf("unexpected prov key: prefix=%s kind=%s", pRec.KeyHashPrefix, pRec.KeyKind)
	}

	// Sole remaining child key on a prepaid_* account with budget_credits=null MUST stay locked.
	keys := []storage.APIKeySummary{{KeyID: cRec.KeyID, Status: "active", KeyKind: storage.KeyKindResellerChild}}
	budgets := map[string]coordinatorKeyBudget{
		cRec.KeyID: {KeyID: cRec.KeyID, BudgetCredits: nil, IsResellerChild: true},
	}
	if !keyBudgetLocked("prepaid_123", keys, budgets, cRec.KeyID) {
		t.Fatal("reseller child key must NEVER self-unlock even as sole active key with null budget")
	}
}

func TestResellerIPAllowlistAndRateLimiters(t *testing.T) {
	if !clientIPAllowed("203.0.113.10", []string{"203.0.113.0/24"}) {
		t.Fatal("expected CIDR match")
	}
	if clientIPAllowed("198.51.100.5", []string{"203.0.113.0/24"}) {
		t.Fatal("expected CIDR reject")
	}
	var rw keyRateWindow
	now := time.Now()
	if !rw.allow("k1", 2, now) || !rw.allow("k1", 2, now) {
		t.Fatal("first 2 requests should pass")
	}
	if rw.allow("k1", 2, now) {
		t.Fatal("3rd request in same minute should be rate limited")
	}
	var cl keyConcurrencyLimiter
	rel1, ok1 := cl.acquire("k1", 1)
	if !ok1 {
		t.Fatal("first slot should acquire")
	}
	if _, ok2 := cl.acquire("k1", 1); ok2 {
		t.Fatal("second concurrent slot should be rejected")
	}
	rel1()
	if rel3, ok3 := cl.acquire("k1", 1); !ok3 {
		t.Fatal("slot should re-acquire after release")
	} else {
		rel3()
	}
}

func TestResellerProvisioningLifecycleAndBalanceAlertsFix(t *testing.T) {
	var mu sync.Mutex
	budgets := map[string]map[string]any{}
	jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/internal/prepaid/reseller-status" && r.Method == http.MethodGet:
			return responseWithBody(http.StatusOK, jsonHeader, `{"approved":true,"status":"active","max_active_child_keys":10,"default_rpm_limit":60,"default_concurrency_limit":5,"cards_blocked":true}`), nil
		case r.URL.Path == "/internal/prepaid/key-budgets/batch" && r.Method == http.MethodPost:
			var req struct {
				KeyIDs []string `json:"key_ids"`
			}
			_ = json.Unmarshal(body, &req)
			var data []map[string]any
			for _, id := range req.KeyIDs {
				if cur, ok := budgets[id]; ok {
					data = append(data, cur)
				}
			}
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && strings.HasSuffix(r.URL.Path, "/topup") && r.Method == http.MethodPost:
			keyID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/prepaid/key-budgets/"), "/topup")
			var req struct {
				DeltaCredits int64 `json:"delta_credits"`
			}
			_ = json.Unmarshal(body, &req)
			cur := budgets[keyID]
			if cur == nil {
				cur = map[string]any{"key_id": keyID, "budget_credits": int64(0), "spent_credits": int64(0), "budget_interval": "none", "is_reseller_child": true}
			}
			prev, _ := cur["budget_credits"].(int64)
			cur["budget_credits"] = prev + req.DeltaCredits
			budgets[keyID] = cur
			out, _ := json.Marshal(cur)
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodPut:
			keyID := strings.TrimPrefix(r.URL.Path, "/internal/prepaid/key-budgets/")
			var req struct {
				BudgetCredits   *int64   `json:"budget_credits"`
				AllowedModels   []string `json:"allowed_models"`
				IsResellerChild bool     `json:"is_reseller_child"`
			}
			_ = json.Unmarshal(body, &req)
			cur := map[string]any{
				"key_id":            keyID,
				"spent_credits":     int64(0),
				"budget_interval":   "none",
				"allowed_models":    req.AllowedModels,
				"is_reseller_child": req.IsResellerChild,
			}
			if req.BudgetCredits != nil {
				cur["budget_credits"] = *req.BudgetCredits
			}
			budgets[keyID] = cur
			out, _ := json.Marshal(cur)
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet:
			keyID := strings.TrimPrefix(r.URL.Path, "/internal/prepaid/key-budgets/")
			cur, ok := budgets[keyID]
			if !ok {
				return responseWithBody(http.StatusNotFound, jsonHeader, `{"error":{"code":"key_budget_not_found"}}`), nil
			}
			out, _ := json.Marshal(cur)
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Retry503.Enabled = false
	}, WithHTTPClient(client), WithNow(func() time.Time { return time.Now().UTC() }))
	ctx := context.Background()
	acctID := "acct_reseller_e2e"
	if err := store.CreateAccount(ctx, storage.Account{AccountID: acctID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	ownerKey, owner := issueKey(t, store, cfg, acctID)

	// Bonus fix: allowed_models-only key MUST be locked on /v1/balance/alerts.
	modelsOnlyKey, modelsOnly := issueKey(t, store, cfg, acctID)
	mu.Lock()
	budgets[modelsOnly.KeyID] = map[string]any{
		"key_id":         modelsOnly.KeyID,
		"budget_credits": nil,
		"spent_credits":  int64(0),
		"allowed_models": []string{"deepseek/deepseek-v3"},
	}
	mu.Unlock()
	alertReq := httptest.NewRequest(http.MethodPut, "/v1/balance/alerts", strings.NewReader(`{"enabled":false,"threshold_credits":0}`))
	alertReq.Header.Set("Authorization", "Bearer "+modelsOnlyKey)
	alertRec := httptest.NewRecorder()
	h.ServeHTTP(alertRec, alertReq)
	if alertRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for allowed_models-only key on PUT /v1/balance/alerts, got %d body=%s", alertRec.Code, alertRec.Body.String())
	}

	// Mint a provisioning key via operator-equivalent storage insert.
	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	provKey, provRec, err := km.GenerateResellerProvisioning(acctID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key:              provRec,
		AllowedModels:    []string{},
		DefaultTrustTier: "standard",
		Actor:            "operator",
		RequestID:        "req_init_prov",
	}, fixedNow()); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, key, idem, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Provisioning key cannot run inference or revoke owner key.
	if rec := do(http.MethodPost, "/v1/chat/completions", provKey, "", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("provisioning key must not run inference: got %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/v1/keys/"+owner.KeyID+"/revoke", provKey, "", ``); rec.Code != http.StatusForbidden {
		t.Fatalf("provisioning key must not revoke owner key: got %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/v1/keys/"+provRec.KeyID+"/revoke", provKey, "", ``); rec.Code != http.StatusForbidden {
		t.Fatalf("provisioning key must not revoke itself: got %d", rec.Code)
	}

	// POST /v1/keys requires Idempotency-Key.
	if rec := do(http.MethodPost, "/v1/keys", provKey, "", `{"external_id":"sub-1","budget_credits":1000}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing idempotency key, got %d", rec.Code)
	}

	// Create child key, replay idempotently, reject conflict payload & duplicate external_id.
	createBody := `{"external_id":"sub-1","budget_credits":1000,"allowed_models":["deepseek/deepseek-v3"]}`
	rec := do(http.MethodPost, "/v1/keys", provKey, "idem-create-1", createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create child key: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		KeyID  string `json:"key_id"`
		APIKey string `json:"api_key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if !auth.IsResellerChildKey(created.APIKey) {
		t.Fatalf("expected mp_subkey1 prefix, got %q", created.APIKey[:min(12, len(created.APIKey))])
	}
	if replay := do(http.MethodPost, "/v1/keys", provKey, "idem-create-1", createBody); replay.Code != http.StatusCreated || replay.Header().Get("Idempotency-Replayed") != "true" || strings.Contains(replay.Body.String(), created.APIKey) || !strings.Contains(replay.Body.String(), `"api_key_redacted":true`) {
		t.Fatalf("expected redacted idempotent replay 201, got status=%d header=%q body=%s", replay.Code, replay.Header().Get("Idempotency-Replayed"), replay.Body.String())
	}
	if conflict := do(http.MethodPost, "/v1/keys", provKey, "idem-create-1", `{"external_id":"sub-2","budget_credits":500}`); conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", conflict.Code)
	}
	if extConflict := do(http.MethodPost, "/v1/keys", provKey, "idem-create-2", `{"external_id":"sub-1","budget_credits":500}`); extConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 external_id conflict, got %d", extConflict.Code)
	}

	// Top-up child key atomically with idempotency.
	topup := do(http.MethodPost, "/v1/keys/"+created.KeyID+"/topup", provKey, "idem-top-1", `{"delta_credits":500}`)
	if topup.Code != http.StatusOK {
		t.Fatalf("topup: status=%d body=%s", topup.Code, topup.Body.String())
	}
	var topupOut struct {
		BudgetCredits int64 `json:"budget_credits"`
	}
	_ = json.Unmarshal(topup.Body.Bytes(), &topupOut)
	if topupOut.BudgetCredits != 1500 {
		t.Fatalf("expected budget_credits=1500 after topup, got %d", topupOut.BudgetCredits)
	}

	// Suspend child key -> next request fails immediately with 403 api_key_suspended.
	if susp := do(http.MethodPatch, "/v1/keys/"+created.KeyID, provKey, "", `{"suspended":true}`); susp.Code != http.StatusOK {
		t.Fatalf("suspend: status=%d body=%s", susp.Code, susp.Body.String())
	}
	if blocked := do(http.MethodGet, "/v1/models", created.APIKey, "", ``); blocked.Code != http.StatusForbidden || !strings.Contains(blocked.Body.String(), "api_key_suspended") {
		t.Fatalf("expected 403 api_key_suspended, got %d body=%s", blocked.Code, blocked.Body.String())
	}

	// Child key blocked from non-allowlisted routes even after resume.
	if res := do(http.MethodPatch, "/v1/keys/"+created.KeyID, provKey, "", `{"suspended":false}`); res.Code != http.StatusOK {
		t.Fatalf("resume: status=%d body=%s", res.Code, res.Body.String())
	}
	if forb := do(http.MethodGet, "/v1/balance", created.APIKey, "", ``); forb.Code != http.StatusForbidden || !strings.Contains(forb.Body.String(), "child_key_forbidden") {
		t.Fatalf("expected 403 child_key_forbidden on /v1/balance, got %d body=%s", forb.Code, forb.Body.String())
	}
	// Child key cannot call PATCH /v1/keys/{id} with {suspended:false}.
	if childPatch := do(http.MethodPatch, "/v1/keys/"+created.KeyID, created.APIKey, "", `{"suspended":false}`); childPatch.Code != http.StatusForbidden || !strings.Contains(childPatch.Body.String(), "child_key_forbidden") {
		t.Fatalf("expected 403 child_key_forbidden on child PATCH, got %d body=%s", childPatch.Code, childPatch.Body.String())
	}
	// Child key cannot hit free SKU on /v1/messages or /v1/responses.
	for _, ep := range []struct{ path, body string }{
		{"/v1/messages", `{"model":"deepseek/deepseek-v3-free","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"deepseek/deepseek-v3-free","input":"hi"}`},
	} {
		if resp := do(http.MethodPost, ep.path, created.APIKey, "", ep.body); resp.Code != http.StatusForbidden {
			t.Fatalf("expected 403 blocking -free SKU on %s for child key, got %d body=%s", ep.path, resp.Code, resp.Body.String())
		}
	}
	// Standard owner key can suspend a sibling child key directly.
	if ownerSusp := do(http.MethodPatch, "/v1/keys/"+created.KeyID, ownerKey, "", `{"suspended":true}`); ownerSusp.Code != http.StatusOK {
		t.Fatalf("expected owner key PATCH suspend 200, got %d body=%s", ownerSusp.Code, ownerSusp.Body.String())
	}
	if ownerRes := do(http.MethodPatch, "/v1/keys/"+created.KeyID, ownerKey, "", `{"suspended":false}`); ownerRes.Code != http.StatusOK {
		t.Fatalf("expected owner key PATCH resume 200, got %d body=%s", ownerRes.Code, ownerRes.Body.String())
	}

	// Benign query param containing prefix substring must NOT trigger child route refusal.
	if benign := do(http.MethodGet, "/v1/keys?external_id=mp_subkey1-customer-1", provKey, "", ``); benign.Code != http.StatusOK {
		t.Fatalf("expected 200 on benign external_id containing prefix substring, got %d body=%s", benign.Code, benign.Body.String())
	}

	// Kill switch suspends all active child keys (and leaves owner key active).
	n, err := store.SuspendAllResellerChildren(ctx, acctID, "operator", "req_kill", fixedNow())
	if err != nil || n != 1 {
		t.Fatalf("SuspendAllResellerChildren: n=%d err=%v", n, err)
	}
	// Combined resume + budget patch MUST return 403 BEFORE mutating coordinator policy.
	if undo := do(http.MethodPatch, "/v1/keys/"+created.KeyID, provKey, "", `{"suspended":false,"budget_credits":999999}`); undo.Code != http.StatusForbidden || !strings.Contains(undo.Body.String(), "operator_suspended") {
		t.Fatalf("expected 403 operator_suspended on combined resume+budget patch, got %d body=%s", undo.Code, undo.Body.String())
	}
	mu.Lock()
	afterUndoBudget := budgets[created.KeyID]["budget_credits"]
	mu.Unlock()
	if afterUndoBudget != int64(1500) {
		t.Fatalf("expected coordinator budget unchanged (1500) after 403 operator_suspended, got %v", afterUndoBudget)
	}
	if blocked := do(http.MethodGet, "/v1/models", created.APIKey, "", ``); blocked.Code != http.StatusForbidden || !strings.Contains(blocked.Body.String(), "api_key_suspended") {
		t.Fatalf("expected 403 api_key_suspended after kill switch, got %d body=%s", blocked.Code, blocked.Body.String())
	}
	if okOwner := do(http.MethodGet, "/v1/keys", ownerKey, "", ``); okOwner.Code != http.StatusOK {
		t.Fatalf("owner key must remain active after kill switch: got %d", okOwner.Code)
	}
}

type stubMetaErrStore struct {
	*sqlite.Store
	err error
}

func (s stubMetaErrStore) GetAPIKeyResellerMeta(context.Context, string) (storage.ResellerKeyMeta, error) {
	return storage.ResellerKeyMeta{}, s.err
}

type stubNoMetaStore struct {
	ReadStore
}

func TestResellerMetaLookupFailsClosed(t *testing.T) {
	ctx := context.Background()
	var s *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Retry503.Enabled = false
	}, func(srv *Server) { s = srv })
	acctID := "acct_reseller_fail_closed"
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID: acctID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	// Issue a reseller_child key whose token lacks the mp_subkey1 prefix to
	// verify defense-in-depth enforcement comes from GetAPIKeyResellerMeta.
	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	childTok, childRec, err := km.Generate(acctID)
	if err != nil {
		t.Fatal(err)
	}
	childRec.KeyKind = storage.KeyKindResellerChild
	if err := store.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key: childRec, AllowedModels: []string{}, DefaultTrustTier: "standard", Actor: "operator", RequestID: "r-fc-1",
		MaxActiveChildKeys: 10, MintLimitPerMinute: 10, MintLimitPerDay: 100,
	}, fixedNow()); err != nil {
		t.Fatal(err)
	}
	// Provisioning key without mp_prov1 prefix and restricted IP allowlist.
	provTok, provRec, err := km.Generate(acctID)
	if err != nil {
		t.Fatal(err)
	}
	provRec.KeyKind = storage.KeyKindResellerProvisioning
	provRec.IPAllowlist = []string{"203.0.113.5/32"}
	if err := store.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key: provRec, DefaultTrustTier: "standard", Actor: "operator", RequestID: "r-fc-2",
	}, fixedNow()); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Non-prefixed reseller child key is still blocked on /v1/balance.
	if rec := do(http.MethodGet, "/v1/balance", childTok); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeChildKeyForbidden) {
		t.Fatalf("non-prefixed child on /v1/balance: got %d body=%s", rec.Code, rec.Body.String())
	}
	// Non-prefixed provisioning key is still blocked on route and IP allowlist.
	if rec := do(http.MethodGet, "/v1/models", provTok); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeProvisioningKeyForbidden) {
		t.Fatalf("non-prefixed prov on /v1/models: got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/v1/keys", provTok); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeProvisioningIPForbidden) {
		t.Fatalf("non-prefixed prov wrong IP on /v1/keys: got %d body=%s", rec.Code, rec.Body.String())
	}

	// Verify real OpenReadOnly readStore() enforces non-prefixed reseller keys on the WAL reader pool.
	roStore, err := sqlite.OpenReadOnly(ctx, s.cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roStore.Close() })
	orig := s.readOnlyStore
	s.readOnlyStore = roStore
	if rec := do(http.MethodGet, "/v1/balance", childTok); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeChildKeyForbidden) {
		t.Fatalf("read-only non-prefixed child on /v1/balance: got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/v1/keys", provTok); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeProvisioningIPForbidden) {
		t.Fatalf("read-only non-prefixed prov wrong IP on /v1/keys: got %d body=%s", rec.Code, rec.Body.String())
	}

	// Missing metadata interface must fail closed (never downgrade to standard).
	s.readOnlyStore = stubNoMetaStore{ReadStore: store}
	if rec := do(http.MethodGet, "/v1/models", childTok); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "api_key_lookup_unavailable") {
		t.Fatalf("missing meta store: got %d body=%s", rec.Code, rec.Body.String())
	}
	// ErrNotFound from metadata lookup must fail closed.
	s.readOnlyStore = stubMetaErrStore{Store: store, err: storage.ErrNotFound}
	if rec := do(http.MethodGet, "/v1/models", childTok); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "api_key_lookup_failed") {
		t.Fatalf("ErrNotFound meta store: got %d body=%s", rec.Code, rec.Body.String())
	}
	// Generic DB error from metadata lookup must fail closed.
	s.readOnlyStore = stubMetaErrStore{Store: store, err: errors.New("boom")}
	if rec := do(http.MethodGet, "/v1/models", childTok); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "api_key_lookup_failed") {
		t.Fatalf("DB error meta store: got %d body=%s", rec.Code, rec.Body.String())
	}
	// syncKeyAllowedModels must fail closed on metadata lookup error when context lacks child flag.
	if err := s.syncKeyAllowedModels(ctx, &storage.KeyValidation{KeyID: childRec.KeyID, AccountID: acctID}, "req-sync-fc"); err == nil {
		t.Fatal("expected syncKeyAllowedModels to fail closed when meta lookup errors")
	}
	// Handed-over *handoff.Store must fail closed via its own stateRemote guard
	// even when s.replicationFence.hooks.Answers is nil.
	ho := handoff.New(store, nil, time.Second, time.Second)
	s.readOnlyStore = ho.Store(roStore)
	if meta, err := s.lookupResellerKeyMeta(ctx, childRec.KeyID); err != nil || meta.KeyKind != storage.KeyKindResellerChild {
		t.Fatalf("local handoff.Store meta: meta=%+v err=%v", meta, err)
	}
	ho.HandOver()
	if _, err := s.lookupResellerKeyMeta(ctx, childRec.KeyID); !errors.Is(err, handoff.ErrHandedOver) {
		t.Fatalf("handed-over handoff.Store lookupResellerKeyMeta: got %v want ErrHandedOver", err)
	}
	if err := s.syncKeyAllowedModels(ctx, &storage.KeyValidation{KeyID: childRec.KeyID, AccountID: acctID}, "req-sync-ho"); !errors.Is(err, handoff.ErrHandedOver) {
		t.Fatalf("handed-over handoff.Store syncKeyAllowedModels: got %v want ErrHandedOver", err)
	}
	s.readOnlyStore = orig
	// Handed-over gateway must fail closed with 503 before validating via remote RPC.
	origAnswers := s.replicationFence.hooks.Answers
	s.replicationFence.hooks.Answers = stubHandedOverAnswers{handedOver: true}
	if rec := do(http.MethodGet, "/v1/models", childTok); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "api_key_lookup_unavailable") {
		t.Fatalf("handed-over gateway: got %d body=%s", rec.Code, rec.Body.String())
	}
	s.replicationFence.hooks.Answers = origAnswers
}
