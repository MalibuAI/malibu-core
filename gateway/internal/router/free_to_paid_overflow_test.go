package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// TestFreeToPaidCrossModelFallbackOnQuotaExhausted covers MalibuAI/malibu-core#171:
//   - funded account: daily free-quota exhaustion on candidate #1 falls back to
//     paid routed candidate #2 and bills candidate #2;
//   - unfunded account: daily free-quota exhaustion on candidate #1 falls back
//     to candidate #2, which fails cleanly with 402 insufficient_balance;
//   - paid exhaustion (402 insufficient_balance, 429 allowance_exhausted, or
//     prepaid-only quota_exhausted) never falls back;
//   - X-Malibu-Sort: privacy fail-closed TEE invariant remains strictly enforced.
func TestFreeToPaidCrossModelFallbackOnQuotaExhausted(t *testing.T) {
	const freeModel = "meta-llama/llama-3.2-3b-instruct-free"
	const paidModel = "deepseek/deepseek-v4.1-flash-uncensored"
	const paidBackup = "qwen/qwen-4-35b-a3b-uncensored"

	var paidHits atomic.Int64
	var backupHits atomic.Int64
	okPaid := okUpstream(t, "paid-fallback-ok", &paidHits)
	okBackup := okUpstream(t, "paid-backup-ok", &backupHits)

	var coordChatHits atomic.Int64
	var admitMode atomic.Value // "ok" | "insufficient_balance" | "allowance_exhausted"
	admitMode.Store("ok")
	var admittedModels []string
	var closedHolds []recordedHoldClose

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/chat/completions":
			coordChatHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "coord-1", "object": "chat.completion", "created": 1700000000, "model": freeModel,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "free-ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			admittedModels = append(admittedModels, req.Model)
			switch admitMode.Load().(string) {
			case "insufficient_balance":
				writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient balance")
				return
			case "allowance_exhausted":
				writeError(w, http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Allowance exhausted")
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-paid-1", BoundCredits: 1000, Funding: "prepaid", Day: req.Day,
			})
		case routedBillingClosePath:
			var req recordedHoldClose
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedHolds = append(closedHolds, req)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.Quotas.AccountDailyTokens = 5 // tiny daily free cap so candidate #1 exhausts immediately
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.BreakerFailureThreshold = 10
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: paidModel, UpstreamID: paidModel, BaseURL: okPaid.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: paidBackup, UpstreamID: paidBackup, BaseURL: okBackup.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	})

	send := func(key, body string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	fundedKey := createAccountAndKey(t, store, cfg, "acct-free-to-paid-funded")
	unfundedKey := createAccountAndKey(t, store, cfg, "acct-free-to-paid-unfunded")
	prepaidOnlyKey := createAccountAndKey(t, store, cfg, "prepaid_only_no_free_quota")

	// 1. Funded account: free-SKU quota_exhausted falls back to paid candidate #2 and bills it.
	admitMode.Store("ok")
	rec := send(fundedKey, `{"models":["`+freeModel+`","`+paidModel+`"],"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "paid-fallback-ok") {
		t.Fatalf("funded free->paid fallback failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if coordChatHits.Load() != 0 {
		t.Fatalf("exhausted free candidate should not have dispatched to coordinator, got %d hits", coordChatHits.Load())
	}
	if len(admittedModels) != 1 || admittedModels[0] != paidModel || len(closedHolds) != 1 || closedHolds[0].UseBound {
		t.Fatalf("expected single settled hold on %s, got admitted=%v closes=%+v", paidModel, admittedModels, closedHolds)
	}

	// 2. Unfunded account: free-SKU quota_exhausted falls back to paid candidate #2, which refuses with 402 insufficient_balance.
	admitMode.Store("insufficient_balance")
	recUnfunded := send(unfundedKey, `{"models":["`+freeModel+`","`+paidModel+`"],"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if recUnfunded.Code != http.StatusPaymentRequired || !strings.Contains(recUnfunded.Body.String(), "insufficient_balance") {
		t.Fatalf("unfunded fallback should fail cleanly with 402 insufficient_balance: status=%d body=%s", recUnfunded.Code, recUnfunded.Body.String())
	}

	// 3. Paid candidate allowance_exhausted (429) must NOT fall back to paidBackup.
	admitMode.Store("allowance_exhausted")
	backupBefore := backupHits.Load()
	recPaidAllowance := send(fundedKey, `{"models":["`+paidModel+`","`+paidBackup+`"],"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if recPaidAllowance.Code != http.StatusTooManyRequests || !strings.Contains(recPaidAllowance.Body.String(), "allowance_exhausted") {
		t.Fatalf("expected 429 allowance_exhausted, got status=%d body=%s", recPaidAllowance.Code, recPaidAllowance.Body.String())
	}
	if backupHits.Load() != backupBefore {
		t.Fatalf("paid allowance_exhausted must not fall back to backup model; backupHits=%d", backupHits.Load())
	}

	// 4. Prepaid-only account (zero free quota) hitting coordinator quota_exhausted must NOT fall back.
	admitMode.Store("ok")
	paidBefore := paidHits.Load()
	recPrepaid := send(prepaidOnlyKey, `{"models":["`+freeModel+`","`+paidModel+`"],"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if recPrepaid.Code != http.StatusTooManyRequests || !strings.Contains(recPrepaid.Body.String(), "quota_exhausted") {
		t.Fatalf("prepaid-only quota_exhausted should not fall back: status=%d body=%s", recPrepaid.Code, recPrepaid.Body.String())
	}
	if paidHits.Load() != paidBefore {
		t.Fatalf("prepaid-only quota_exhausted unexpectedly fell back to paid routed candidate")
	}

	// 5. X-Malibu-Sort: privacy still fails closed when no candidate is an attested TEE route.
	recPrivacy := send(fundedKey, `{"models":["`+freeModel+`","`+paidModel+`"],"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, map[string]string{
		malibuSortHeader: sortModePrivacy,
	})
	if recPrivacy.Code != http.StatusBadRequest || !strings.Contains(recPrivacy.Body.String(), "privacy_mode_unsatisfied") {
		t.Fatalf("privacy sort must fail closed on non-TEE candidates: status=%d body=%s", recPrivacy.Code, recPrivacy.Body.String())
	}
}

// TestPassiveFundingSingleModelOverflowAndCooldown covers MalibuAI/malibu-core#188 Workstream 2:
// a passively funded regular account (never called /v1/balance first) probes coordinator
// prepaid balance on daily free-quota exhaustion and seamlessly overflows free_quota -> paid,
// while unpaid bursts respect the negative probe cooldown and declared -free SKUs stay free-only.
func TestPassiveFundingSingleModelOverflowAndCooldown(t *testing.T) {
	var balanceProbes atomic.Int64
	var allowanceHeaderSeen atomic.Bool
	var fundedAccount string

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case prepaidUpstreamPrefix + "balance":
			balanceProbes.Add(1)
			acct := r.Header.Get(prepaidAccountHeader)
			if acct == fundedAccount {
				writeJSON(w, http.StatusOK, map[string]any{
					"paid":           "9.000000",
					"available":      "9.000000",
					"credit_balance": "0.000000",
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"paid":           "0.000000",
				"available":      "0.000000",
				"credit_balance": "0.000000",
			})
		case "/v1/chat/completions":
			if r.Header.Get(allowanceRequiredHeader) == "1" {
				allowanceHeaderSeen.Store(true)
			}
			w.Header().Set(allowanceFundingHeader, allowanceFundingAllowance)
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "coord-overflow-1", "object": "chat.completion", "created": 1700000000, "model": "zai-org/glm-5.3-flash-uncensored",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "paid-overflow-ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.Quotas.AccountDailyTokens = 5 // forces immediate free-quota exhaustion on max_tokens=16
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(func() time.Time { return now }))
	h := srv.Handler()

	fundedAccount = "acct_passive_github_user"
	fundedKey := createAccountAndKey(t, store, cfg, fundedAccount)
	unfundedKey := createAccountAndKey(t, store, cfg, "acct_unfunded_regular")

	post := func(key, model string) *httptest.ResponseRecorder {
		body := `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Passively funded regular account never called /v1/balance: probes once and overflows seamlessly.
	rec := post(fundedKey, "zai-org/glm-5.3-flash-uncensored")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "paid-overflow-ok") {
		t.Fatalf("passive funding overflow failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !allowanceHeaderSeen.Load() {
		t.Fatal("expected X-MacProvider-Allowance-Required: 1 on paid overflow dispatch")
	}
	if !srv.hasSpendableFunding(fundedAccount) {
		t.Fatal("expected passive balance probe to cache hasSpendableFunding=true for priority slots")
	}

	// 2. Declared -free SKU must NOT silently overflow onto paid balance even for a funded account.
	recFree := post(fundedKey, "meta-llama/llama-3.2-3b-instruct-free")
	if recFree.Code != http.StatusTooManyRequests || !strings.Contains(recFree.Body.String(), "quota_exhausted") {
		t.Fatalf("declared -free SKU must return 429 quota_exhausted instead of billing paid balance: status=%d body=%s", recFree.Code, recFree.Body.String())
	}

	// 3. Unfunded regular account probes once and respects 5s zero-probe cooldown on bursts.
	probesBefore := balanceProbes.Load()
	for i := 0; i < 3; i++ {
		r := post(unfundedKey, "zai-org/glm-5.3-flash-uncensored")
		if r.Code != http.StatusTooManyRequests || !strings.Contains(r.Body.String(), "quota_exhausted") {
			t.Fatalf("unfunded req %d: status=%d body=%s", i, r.Code, r.Body.String())
		}
	}
	if got := balanceProbes.Load() - probesBefore; got != 1 {
		t.Fatalf("expected exactly 1 balance probe during 5s cooldown burst, got %d", got)
	}
}

// TestModelSlotsAutoExemptsFundedAccounts covers MalibuAI/malibu-core#188 Workstream 3:
// funded accounts (regular, instant-signup, and prepaid_* with confirmed spendable balance)
// plus wholesale accounts bypass the shared free-tier model_shared_concurrency queue,
// while unfunded accounts and unpaid prepaid intents remain bounded.
func TestModelSlotsAutoExemptsFundedAccounts(t *testing.T) {
	sh := newSlotHarness(t, 1, 40*time.Millisecond)
	freeKey := sh.key("acct_free_holder")
	freeWaiterKey := sh.key("acct_free_waiter")
	fundedRegularKey := sh.key("acct_funded_regular")
	fundedPrepaidKey := sh.key("prepaid_funded_buyer")
	unpaidIntentPrepaidKey := sh.key("prepaid_unpaid_intent")

	// Confirm spendable funding for funded accounts; unpaid intent only sets prepaidMarker (not spendable).
	sh.s.noteAccountFunding("acct_funded_regular", true)
	sh.s.noteAccountFunding("prepaid_funded_buyer", true)
	sh.s.notePrepaid(context.Background(), "prepaid_funded_buyer")
	sh.s.notePrepaid(context.Background(), "prepaid_unpaid_intent")

	// Saturate the single shared free-tier place with an unfunded account.
	holder := sh.chat(freeKey, slotModel)
	sh.waitStarted(1)

	// Funded accounts bypass the saturated shared queue immediately.
	fundedRun1 := sh.chat(fundedRegularKey, slotModel)
	if got := slotRecv(t, sh.started, "funded regular blocked by free queue"); got != "acct_funded_regular" {
		t.Fatalf("got %q, want acct_funded_regular", got)
	}
	fundedRun2 := sh.chat(fundedPrepaidKey, slotModel)
	if got := slotRecv(t, sh.started, "funded prepaid blocked by free queue"); got != "prepaid_funded_buyer" {
		t.Fatalf("got %q, want prepaid_funded_buyer", got)
	}

	// Unfunded regular and unpaid-intent prepaid accounts must still be shed while the shared place is full.
	for name, k := range map[string]string{
		"unfunded_regular":      freeWaiterKey,
		"unpaid_intent_prepaid": unpaidIntentPrepaidKey,
	} {
		resp := slotRecv(t, sh.chat(k, slotModel), name)
		assertGatewayCapacityShed(t, resp.Code, resp.Header(), resp.Body.String())
	}

	// Verify coordinator answer body wasn't leaked/corrupted and clean up all slots.
	sh.finishOK(holder, fundedRun1, fundedRun2)
	sh.waitFree()
	_ = io.Discard
}

// TestPrepaidBalanceProbeCoalescingAndErrorCooldown verifies that concurrent
// balance probes for one account coalesce into a single coordinator HTTP call
// and that 5xx / transport errors also arm the negative probe cooldown.
func TestPrepaidBalanceProbeCoalescingAndErrorCooldown(t *testing.T) {
	var hits atomic.Int64
	release := make(chan struct{})
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != prepaidUpstreamPrefix+"balance" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer coordSrv.Close()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(func() time.Time { return now }))

	const callers = 8
	done := make(chan bool, callers)
	for range callers {
		go func() {
			done <- srv.probePrepaidBalanceAndNote(context.Background(), "acct_burst_coalesce")
		}()
	}
	for deadline := time.Now().Add(2 * time.Second); hits.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("probe never reached coordinator")
		}
	}
	// Brief pause so sibling goroutines join the in-flight singleflight.
	time.Sleep(25 * time.Millisecond)
	close(release)
	for range callers {
		if <-done {
			t.Fatal("503 probe must return false")
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced coordinator probe across %d concurrent callers, got %d", callers, got)
	}
	// Immediate follow-up probe must be suppressed by the 5xx cooldown.
	if srv.probePrepaidBalanceAndNote(context.Background(), "acct_burst_coalesce") {
		t.Fatal("expected cooldown false")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 5xx cooldown to suppress repeat probe, got %d hits", got)
	}
}
