package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-052-R006: the gateway passes the calling key with prepaid admission
// (never a client-sent one), relays key_budget_exceeded, lists and changes
// budgets only for the caller's keys, and refuses to rotate a budgeted key.
func TestKeyBudgetGateway(t *testing.T) {
	var mu sync.Mutex
	var seenKeyIDs []string
	var putBodies []string
	budgets := map[string]*int64{}
	exceeded := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		account := r.Header.Get(prepaidAccountHeader)
		switch {
		case r.URL.Path == "/internal/prepaid/topup":
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000","payment":"credited"}`), nil
		case r.URL.Path == "/internal/prepaid/balance":
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000"}`), nil
		case r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet:
			if !isPrepaidAccount(account) {
				t.Errorf("key budgets listed for %q", account)
			}
			var data []map[string]any
			for k, b := range budgets {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 7})
			}
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodPut:
			key := strings.TrimPrefix(r.URL.Path, "/internal/prepaid/key-budgets/")
			putBodies = append(putBodies, string(body))
			var req map[string]json.RawMessage
			_ = json.Unmarshal(body, &req)
			if raw, ok := req["budget_credits"]; ok {
				var b *int64
				_ = json.Unmarshal(raw, &b)
				budgets[key] = b
			}
			out, _ := json.Marshal(map[string]any{"key_id": key, "budget_credits": budgets[key], "spent_credits": 7})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		}
		seenKeyIDs = append(seenKeyIDs, r.Header.Get(allowanceKeyIDHeader))
		if exceeded {
			return responseWithBody(http.StatusPaymentRequired, markedNoProviderHeaders(),
				`{"error":{"code":"key_budget_exceeded","message":"`+keyBudgetExceededMessage+`","type":"insufficient_quota"}}`), nil
		}
		return responseWithBody(http.StatusOK, allowanceOKHeaders("allowance", "0"), retryChatSuccessBody), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	do := func(method, path, key, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if method == http.MethodPost && strings.HasPrefix(path, "/v1/balance/topup") {
			req.Header.Set("PAYMENT-SIGNATURE", "signed")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var lastAccount string
	newAccount := func() (string, string) {
		t.Helper()
		rec := do(http.MethodPost, "/v1/balance/account", "", "")
		var created struct {
			Key       string `json:"api_key"`
			AccountID string `json:"account_id"`
		}
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Key == "" {
			t.Fatalf("create status %d body %s", rec.Code, rec.Body)
		}
		lastAccount = created.AccountID
		if rec := do(http.MethodPost, "/v1/balance/topup?amount=5", created.Key, ""); rec.Code != http.StatusOK {
			t.Fatalf("topup %d %s", rec.Code, rec.Body)
		}
		rec = do(http.MethodGet, "/v1/keys", created.Key, "")
		var keys struct {
			Data []struct {
				KeyID string `json:"key_id"`
			} `json:"data"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &keys) != nil || len(keys.Data) != 1 || keys.Data[0].KeyID == "" {
			t.Fatalf("keys %d %s", rec.Code, rec.Body)
		}
		return created.Key, keys.Data[0].KeyID
	}
	key, _ := newAccount()

	rec := do(http.MethodGet, "/v1/keys", key, "")
	var list struct {
		Data []struct {
			KeyID     string `json:"key_id"`
			KeyPrefix string `json:"key_prefix"`
			Current   bool   `json:"current"`
		} `json:"data"`
		BudgetsAvailable bool `json:"budgets_available"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 1 || !list.Data[0].Current ||
		list.Data[0].KeyPrefix == "" || !list.BudgetsAvailable {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	keyID := list.Data[0].KeyID
	account := lastAccount

	if rec := postChat(t, h, key, chatBody(false), map[string]string{
		"X-Request-ID":       "00000000-0000-4000-8000-000000000401",
		allowanceKeyIDHeader: "key_forged",
	}); rec.Code != http.StatusOK {
		t.Fatalf("paid chat %d %s", rec.Code, rec.Body)
	}
	if len(seenKeyIDs) == 0 || seenKeyIDs[len(seenKeyIDs)-1] != keyID {
		t.Fatalf("coordinator saw key ids %v, want %s", seenKeyIDs, keyID)
	}
	exceeded = true
	if rec := postChat(t, h, key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000402"}); rec.Code != http.StatusPaymentRequired ||
		!strings.Contains(rec.Body.String(), "key_budget_exceeded") {
		t.Fatalf("budget refusal %d %s", rec.Code, rec.Body)
	}
	exceeded = false

	if rec := do(http.MethodPatch, "/v1/keys/"+keyID, key, `{"budget_credits":2500000}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"budget_credits":2500000`) {
		t.Fatalf("patch %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/keys", key, ""); !strings.Contains(rec.Body.String(), `"budget_credits":2500000`) || !strings.Contains(rec.Body.String(), `"spent_credits":7`) {
		t.Fatalf("list after patch %s", rec.Body)
	}
	sent := len(putBodies)
	for _, bad := range []string{`{}`, `{"reset_spent":false}`, `{"budget_credits":-1}`, `{"budget_credits":1.5}`, `{"budget_credits":1,"x":1}`, `{"budget_credits":1000000000000000001}`, `nope`} {
		if rec := do(http.MethodPatch, "/v1/keys/"+keyID, key, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad body %s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	if len(putBodies) != sent {
		t.Fatalf("invalid bodies reached the coordinator: %v", putBodies[sent:])
	}
	// A budgeted key cannot lift its own budget or change another key's; an
	// unbudgeted key of the same account can.
	otherKey, otherID := newAccount()
	adminKey, admin := issueKey(t, store, cfg, account)
	for _, target := range []string{keyID, admin.KeyID} {
		for _, body := range []string{`{"budget_credits":null}`, `{"budget_credits":99999999}`, `{"reset_spent":true}`} {
			if rec := do(http.MethodPatch, "/v1/keys/"+target, key, body); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
				t.Fatalf("budgeted key changed %s with %s: %d %s", target, body, rec.Code, rec.Body)
			}
		}
	}
	if len(putBodies) != sent {
		t.Fatalf("a budgeted key reached the coordinator: %v", putBodies[sent:])
	}
	if rec := do(http.MethodGet, "/v1/keys", key, ""); !strings.Contains(rec.Body.String(), `"current_key_locked":true`) {
		t.Fatalf("budgeted key not shown locked: %s", rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/keys", adminKey, ""); !strings.Contains(rec.Body.String(), `"current_key_locked":false`) {
		t.Fatalf("unbudgeted key shown locked: %s", rec.Body)
	}
	// Nor can it revoke the unbudgeted key that manages it.
	if rec := do(http.MethodPost, "/auth/api-keys/"+admin.KeyID+"/revoke", key, ""); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
		t.Fatalf("budgeted key revoked the managing key: %d %s", rec.Code, rec.Body)
	}
	// A prepaid account's only key manages its own budget, so its balance is
	// never stranded behind a budget nobody can lift.
	for _, body := range []string{`{"budget_credits":5}`, `{"budget_credits":10}`, `{"reset_spent":true}`, `{"budget_credits":null}`} {
		if rec := do(http.MethodPatch, "/v1/keys/"+otherID, otherKey, body); rec.Code != http.StatusOK {
			t.Fatalf("sole key %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if b := budgets[otherID]; b != nil {
		t.Fatalf("sole key budget not cleared: %d", *b)
	}
	sent = len(putBodies)
	if rec := do(http.MethodPatch, "/v1/keys/"+otherID, key, `{"budget_credits":1}`); rec.Code != http.StatusNotFound {
		t.Fatalf("another account's key: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPatch, "/v1/keys/"+keyID, otherKey, `{"budget_credits":1}`); rec.Code != http.StatusNotFound {
		t.Fatalf("key changed by another account: %d %s", rec.Code, rec.Body)
	}
	if len(putBodies) != sent {
		t.Fatalf("a foreign key reached the coordinator: %v", putBodies[sent:])
	}
	if rec := do(http.MethodDelete, "/v1/keys/"+keyID, key, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete %d", rec.Code)
	}

	if rec := do(http.MethodPost, "/auth/api-keys", key, ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "key_budget_rotation_blocked") {
		t.Fatalf("rotation of a budgeted key %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPatch, "/v1/keys/"+keyID, adminKey, `{"budget_credits":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, "/auth/api-keys", key, ""); rec.Code != http.StatusCreated {
		t.Fatalf("rotation without a budget %d %s", rec.Code, rec.Body)
	}
}

// A coordinator without the key-budget route (older, or no prepaid store) can
// hold no budget, so rotation goes ahead; one that fails refuses it.
func TestKeyRotationWithoutKeyBudgetRoute(t *testing.T) {
	listStatus := http.StatusNotFound
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/internal/prepaid/key-budgets" {
			return responseWithBody(listStatus, jsonHeader, `{"error":{"code":"x"}}`), nil
		}
		return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	key := createAccountAndKey(t, store, cfg, "acct-rotate")
	rotate := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/api-keys", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := rotate(key)
	var out struct {
		Key string `json:"api_key"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("rotation without the route %d %s", rec.Code, rec.Body)
	}
	listStatus = http.StatusServiceUnavailable
	if rec := rotate(out.Key); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "key_budgets_unavailable") {
		t.Fatalf("rotation with a failing coordinator %d %s", rec.Code, rec.Body)
	}
}

// A budgeted key's clear that passed its lock check cannot land after the
// owner's budget: budget changes of one account are serialized from check to
// write.
func TestKeyBudgetChangesAreSerialized(t *testing.T) {
	var mu sync.Mutex
	budgets := map[string]*int64{}
	firstPut := make(chan struct{})
	release := make(chan struct{})
	puts := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/key-budgets":
			mu.Lock()
			var data []map[string]any
			for k, b := range budgets {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
			}
			mu.Unlock()
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodPut:
			key := strings.TrimPrefix(r.URL.Path, "/internal/prepaid/key-budgets/")
			mu.Lock()
			puts++
			first := puts == 1
			mu.Unlock()
			if first {
				close(firstPut)
				<-release
			}
			var req struct {
				BudgetCredits *int64 `json:"budget_credits"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			budgets[key] = req.BudgetCredits
			mu.Unlock()
			out, _ := json.Marshal(map[string]any{"key_id": key, "budget_credits": req.BudgetCredits, "spent_credits": 0})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		}
		return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	if err := store.CreateAccount(context.Background(), storage.Account{AccountID: "acct-race", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	agentKey, agent := issueKey(t, store, cfg, "acct-race")
	ownerKey, _ := issueKey(t, store, cfg, "acct-race")
	patch := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/v1/keys/"+agent.KeyID, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	agentDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { agentDone <- patch(agentKey, `{"budget_credits":null}`) }()
	<-firstPut
	ownerDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { ownerDone <- patch(ownerKey, `{"budget_credits":100}`) }()
	select {
	case rec := <-ownerDone:
		t.Fatalf("owner's change ran while the agent's was in flight: %d %s", rec.Code, rec.Body)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if rec := <-agentDone; rec.Code != http.StatusOK {
		t.Fatalf("agent %d %s", rec.Code, rec.Body)
	}
	if rec := <-ownerDone; rec.Code != http.StatusOK {
		t.Fatalf("owner %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	b := budgets[agent.KeyID]
	mu.Unlock()
	if b == nil || *b != 100 {
		t.Fatalf("budget after the race %v, want 100", b)
	}
	if rec := patch(agentKey, `{"budget_credits":null}`); rec.Code != http.StatusForbidden {
		t.Fatalf("agent clear after the owner's budget %d %s", rec.Code, rec.Body)
	}
}

// The lock rule against the audit scenarios: a budgeted key stays locked on an
// account with a sign-in, whatever the owner does with the other keys; only a
// key-only account's sole key manages its own budget.
func TestKeyBudgetLockedRule(t *testing.T) {
	five := int64(5)
	active := func(ids ...string) []storage.APIKeySummary {
		var out []storage.APIKeySummary
		for _, id := range ids {
			out = append(out, storage.APIKeySummary{KeyID: id, Status: "active"})
		}
		return out
	}
	budgeted := func(ids ...string) map[string]coordinatorKeyBudget {
		out := map[string]coordinatorKeyBudget{}
		for _, id := range ids {
			out[id] = coordinatorKeyBudget{KeyID: id, BudgetCredits: &five}
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		account string
		keys    []storage.APIKeySummary
		budgets map[string]coordinatorKeyBudget
		want    bool
	}{
		{"unbudgeted caller", "acct_x", active("k", "o"), budgeted("o"), false},
		{"budgeted caller, owner unbudgeted", "acct_x", active("k", "o"), budgeted("k"), true},
		{"owner budgeted every key", "acct_x", active("k", "o"), budgeted("k", "o"), true},
		{"owner revoked their own key", "acct_x", active("k"), budgeted("k"), true},
		{"prepaid sole key", "prepaid_x", active("k"), budgeted("k"), false},
		{"instant sole key", "acct_inst_x", active("k"), budgeted("k"), false},
		{"prepaid with a second key", "prepaid_x", active("k", "o"), budgeted("k", "o"), true},
	} {
		if got := keyBudgetLocked(tc.account, tc.keys, tc.budgets, "k"); got != tc.want {
			t.Errorf("%s: locked %v, want %v", tc.name, got, tc.want)
		}
	}
}
