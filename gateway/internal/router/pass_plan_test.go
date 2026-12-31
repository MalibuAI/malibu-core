package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPassPerReplicaRPMLimit(t *testing.T) {
	if got := passPerReplicaRPMLimit(30, 1); got != 30 {
		t.Fatalf("1 replica got %d want 30", got)
	}
	if got := passPerReplicaRPMLimit(30, 0); got != 30 {
		t.Fatalf("0 replica got %d want 30", got)
	}
	if got := passPerReplicaRPMLimit(30, 3); got != 10 {
		t.Fatalf("3 replicas got %d want 10", got)
	}
	if got := passPerReplicaRPMLimit(60, 4); got != 15 {
		t.Fatalf("4 replicas got %d want 15", got)
	}
	if got := passPerReplicaRPMLimit(2, 10); got != 1 {
		t.Fatalf("floor got %d want 1", got)
	}
	if got := passPerReplicaRPMLimit(0, 3); got != 0 {
		t.Fatalf("disabled got %d want 0", got)
	}
}

func TestPassGitHubExchangeDecodesCreatedAt(t *testing.T) {
	wantCreated := time.Date(2020, 5, 10, 12, 30, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "scope": "read:user user:email"})
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 12345, "email": "dev@example.com", "created_at": wantCreated.Format(time.RFC3339)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := auth.NewGitHubProvider(config.GitHubOAuthConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		TokenURL:     srv.URL + "/token",
		UserURL:      srv.URL + "/user",
	}, srv.Client())
	id, err := p.Exchange(context.Background(), "code", "https://api.malibu.tech/cb")
	if err != nil {
		t.Fatalf("Exchange failed: %v", err)
	}
	if !id.ProviderCreatedAt.Equal(wantCreated) {
		t.Fatalf("ProviderCreatedAt = %v, want %v", id.ProviderCreatedAt, wantCreated)
	}
}

type fakePassIdentityStore struct {
	Store
	identities map[string]storage.AccountIdentity
}

func (f fakePassIdentityStore) LookupAccountIdentityByProvider(_ context.Context, _, provider string) (storage.AccountIdentity, error) {
	id, ok := f.identities[provider]
	if !ok {
		return storage.AccountIdentity{}, storage.ErrNotFound
	}
	return id, nil
}

func TestPassReputationGatePaths(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldGH := now.Add(-200 * 24 * time.Hour)
	newGH := now.Add(-30 * 24 * time.Hour)

	var rep passReputationResponse
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(rep)
	}))
	defer coord.Close()

	makeServer := func(ids map[string]storage.AccountIdentity) *Server {
		cfg := config.Default()
		cfg.Coordinator.BuyerURL = coord.URL
		cfg.Coordinator.ServiceToken = "tok"
		return &Server{
			cfg:    cfg,
			client: coord.Client(),
			store:  fakePassIdentityStore{identities: ids},
			now:    func() time.Time { return now },
		}
	}

	cases := []struct {
		name   string
		ids    map[string]storage.AccountIdentity
		rep    passReputationResponse
		body   string
		expect bool
	}{
		{
			name:   "old github with verified email allowed",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: true}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: true,
		},
		{
			name:   "old github with unverified email rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: false}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "old github with empty email rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "", ProviderCreatedAt: &oldGH}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "young github rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &newGH}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "anonymous keyless rejected",
			ids:    map[string]storage.AccountIdentity{},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "wallet only rejected without spend",
			ids:    map[string]storage.AccountIdentity{"evm": {Provider: "evm", ProviderUserID: "0xabc"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "email otp only rejected without spend",
			ids:    map[string]storage.AccountIdentity{"email": {Provider: "email", Email: "user@example.com"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "existing account with $5 settled PAYG and 14d age allowed",
			ids:    map[string]storage.AccountIdentity{"email": {Provider: "email", Email: "user@example.com"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14, SettledPAYGCredits: 5_000_000, FirstActivityMs: now.Add(-15 * 24 * time.Hour).UnixMilli()},
			body:   `{"tier":"pass"}`,
			expect: true,
		},
		{
			name:   "valid invite code allowed",
			ids:    map[string]storage.AccountIdentity{},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14, InviteCodesEnabled: true, InviteValid: true},
			body:   `{"tier":"pass","invite_code":"ONE-TIME"}`,
			expect: true,
		},
		{
			name:   "zero min github age days fails closed",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: true}},
			rep:    passReputationResponse{MinGitHubAgeDays: 0, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep = tc.rep
			s := makeServer(tc.ids)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/plans/pass/checkout", nil)
			got := s.passReputationGate(context.Background(), rec, req, "acct_1", []byte(tc.body))
			if got != tc.expect {
				t.Fatalf("got %v want %v (code=%d body=%s)", got, tc.expect, rec.Code, rec.Body.String())
			}
			if !tc.expect && rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d", rec.Code)
			}
		})
	}
}

func TestPassFetchReputationSendsInviteInHeader(t *testing.T) {
	var gotHeader, gotQuery string
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Malibu-Invite-Code")
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(passReputationResponse{InviteCodesEnabled: true, InviteValid: true})
	}))
	defer coord.Close()
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.ServiceToken = "tok"
	s := &Server{
		cfg:    cfg,
		client: coord.Client(),
		now:    func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) },
	}
	if rep, ok := s.fetchPassReputation(context.Background(), "acct_1", "req_1", "SECRET-INV"); !ok || !rep.InviteValid {
		t.Fatalf("fetch failed: ok=%v rep=%+v", ok, rep)
	}
	if gotHeader != "SECRET-INV" || gotQuery != "" {
		t.Fatalf("invite code must be in header only: header=%q query=%q", gotHeader, gotQuery)
	}
}

func TestPassEntitlementCacheAndBounds(t *testing.T) {
	var nilSrv *Server
	nilSrv.notePassAdmit("acct_nil", unlimitedTestModel, true)
	if nilSrv.passEntitledFor("acct_nil", unlimitedTestModel) || nilSrv.passNegativeCached("acct_nil", unlimitedTestModel) {
		t.Fatal("nil server must report unentitled and not negative-cached")
	}

	e := newUnlimitedHarness(t, 8)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := base
	e.srv.now = func() time.Time { return now }

	p := e.srv.policy().cloneForDerivedMutation()
	p.Quotas.AccountConcurrency = 8
	p.Quotas.FreeAccountConcurrency = 2
	p.Quotas.InstantSignupConcurrency = 2

	acct := "acct_inst_pass_test"
	if !e.srv.isFreeAccountBoundedForModelWithPolicy(acct, unlimitedTestModel, p) {
		t.Fatal("cold instant-signup account with $0 balance must start free-bounded")
	}
	if got := e.srv.concurrencyLimitForModelWithPolicy(acct, unlimitedTestModel, p); got != 2 {
		t.Fatalf("cold concurrencyLimitForModel = %d, want 2", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	modelCfg := config.RouterBackendModelConfig{ID: unlimitedTestModel, AllowSpillover: true}
	if !e.srv.isUpstreamToWSFailoverEligibleWithPolicy(req, authResult{}, usageSubject{AccountID: acct}, privacyModePool, modelCfg, p) {
		t.Fatal("cold non-Pass model must start eligible for routed->WS failover")
	}

	// Positive mark lifts free/instant-signup bounds and blocks routed->WS failover on covered model only.
	e.srv.notePassAdmit(acct, unlimitedTestModel, true)
	if e.srv.passNegativeCached(acct, unlimitedTestModel) {
		t.Fatal("positive Pass mark must not be negative-cached")
	}
	if e.srv.isFreeAccountBoundedForModelWithPolicy(acct, unlimitedTestModel, p) {
		t.Fatal("Pass-entitled account must not be free-bounded on covered model")
	}
	if got := e.srv.concurrencyLimitForModelWithPolicy(acct, unlimitedTestModel, p); got != 8 {
		t.Fatalf("Pass-entitled concurrencyLimitForModel = %d, want 8", got)
	}
	if !e.srv.passEntitledFor(acct, strings.ToUpper(unlimitedTestModel)) {
		t.Fatal("passEntitledFor must resolve model aliases/case via matchModel")
	}
	if e.srv.passEntitledFor(acct, "") {
		t.Fatal("model-agnostic lookup must return false")
	}
	if !e.srv.isFreeAccountBoundedForModelWithPolicy(acct, paygTestModel, p) {
		t.Fatal("non-covered model must stay free-bounded")
	}
	if got := e.srv.concurrencyLimitForModelWithPolicy(acct, paygTestModel, p); got != 2 {
		t.Fatalf("non-covered model concurrencyLimitForModel = %d, want 2", got)
	}
	if e.srv.isUpstreamToWSFailoverEligibleWithPolicy(req, authResult{}, usageSubject{AccountID: acct}, privacyModePool, modelCfg, p) {
		t.Fatal("Pass-entitled model must not be eligible for routed->WS failover")
	}

	// Positive mark expires after 5m.
	now = base.Add(passEntitlementTTL + time.Second)
	if e.srv.passEntitledFor(acct, unlimitedTestModel) {
		t.Fatal("positive Pass mark must expire after passEntitlementTTL")
	}
	if !e.srv.isFreeAccountBoundedForModelWithPolicy(acct, unlimitedTestModel, p) {
		t.Fatal("expired Pass mark must revert to free-bounded")
	}

	// Negative mark clears positive entitlement and expires after 30s.
	e.srv.notePassAdmit(acct, unlimitedTestModel, true)
	e.srv.notePassAdmit(acct, unlimitedTestModel, false)
	if e.srv.passEntitledFor(acct, unlimitedTestModel) {
		t.Fatal("negative Pass mark must clear entitlement")
	}
	if !e.srv.passNegativeCached(acct, unlimitedTestModel) {
		t.Fatal("negative Pass mark must report passNegativeCached")
	}
	now = now.Add(passNegativeEntitlementTTL + time.Second)
	if e.srv.passNegativeCached(acct, unlimitedTestModel) {
		t.Fatal("negative Pass mark must expire after passNegativeEntitlementTTL")
	}

	// Bounded map cap: inserting at cap evicts expired/arbitrary entries, while updating an existing key preserves size.
	for i := 0; i < passMaxEntitledEntries; i++ {
		e.srv.notePassAdmit(fmt.Sprintf("acct_%d", i), unlimitedTestModel, true)
	}
	if len(e.srv.passEntitled) != passMaxEntitledEntries {
		t.Fatalf("cache len = %d, want %d", len(e.srv.passEntitled), passMaxEntitledEntries)
	}
	e.srv.notePassAdmit("acct_0", unlimitedTestModel, true)
	if len(e.srv.passEntitled) != passMaxEntitledEntries {
		t.Fatalf("updating existing key must keep cache len %d, got %d", passMaxEntitledEntries, len(e.srv.passEntitled))
	}
	e.srv.notePassAdmit("acct_overflow", unlimitedTestModel, true)
	if len(e.srv.passEntitled) != passMaxEntitledEntries {
		t.Fatalf("inserting past cap must stay bounded at %d, got %d", passMaxEntitledEntries, len(e.srv.passEntitled))
	}
}

func TestPassColdCacheAllowsFourConcurrentStreamsAndMapsSlotsBusy(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	p := e.srv.policy().cloneForDerivedMutation()
	p.Quotas.AccountConcurrency = 8
	p.Quotas.FreeAccountConcurrency = 2
	e.srv.runtimePolicy.Store(p)

	var active atomic.Int32
	allFourAtAdmit := make(chan struct{})
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		n := active.Add(1)
		if n == 4 {
			close(allFourAtAdmit)
		}
		if n <= 4 {
			select {
			case <-allFourAtAdmit:
			case <-time.After(5 * time.Second):
			}
		}
		if n > 4 {
			active.Add(-1)
			return http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{
					"type":    "rate_limit_exceeded",
					"code":    "pass_slots_busy",
					"message": "Pass concurrent request limit reached; retry shortly.",
				},
			}
		}
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass_plus", PassRPM: 60,
		}
	}

	// Cold cache, $0 balance: barrier ensures all 4 reach admit before any warms
	// passEntitled, proving streams 3 and 4 succeed via pre-admit probes, release
	// their probe slots right after admit, and omit X-RateLimit-*-Requests.
	recs := make([]*httptest.ResponseRecorder, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			recs[idx] = e.do(unlimitedTestModel, "block", nil)
		}(i)
	}
	for range 4 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("expected all 4 Pass Plus streams to reach upstream concurrently")
		}
	}
	e.srv.unlimitedSlots.mu.Lock()
	probingNow := 0
	if a := e.srv.unlimitedSlots.accounts["acct_unlimited"]; a != nil {
		probingNow = a.probing
	}
	e.srv.unlimitedSlots.mu.Unlock()
	if probingNow != 0 {
		t.Fatalf("probing slots still held after PassApplied admit: got %d, want 0", probingNow)
	}

	// 5th stream hits Coordinator ErrPassSlotsBusy -> retryable HTTP 429 pass_slots_busy (not 503).
	busyRec := e.do(unlimitedTestModel, "fifth", nil)
	if busyRec.Code != http.StatusTooManyRequests || !strings.Contains(busyRec.Body.String(), "pass_slots_busy") {
		t.Fatalf("5th stream = %d %s, want 429 pass_slots_busy", busyRec.Code, busyRec.Body.String())
	}
	if busyRec.Header().Get("Retry-After") != "1" || busyRec.Header().Get(shouldRetryHeader) != "true" {
		t.Fatalf("pass_slots_busy headers = Retry-After:%q X-Should-Retry:%q, want 1 / true",
			busyRec.Header().Get("Retry-After"), busyRec.Header().Get(shouldRetryHeader))
	}
	if !e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("pass_slots_busy must not clear positive Pass entitlement")
	}
	if e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("Pass-entitled account must not be pass-negative-cached")
	}
	if !e.srv.unlimitedNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("Pass-only admit should keep Unlimited negative-cached")
	}

	close(e.release)
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK {
			t.Fatalf("stream %d = %d %s, want 200", i, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-RateLimit-Limit-Requests"); got != "" {
			t.Fatalf("stream %d emitted misleading X-RateLimit-Limit-Requests: %q", i, got)
		}
		if got := rec.Header().Get("X-RateLimit-Remaining-Requests"); got != "" {
			t.Fatalf("stream %d emitted misleading X-RateLimit-Remaining-Requests: %q", i, got)
		}
	}
}

func TestPassProbedPastAcctCapRejectsNonPassAdmit(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	var admits atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if admits.Add(1) <= 2 {
			return http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
				PassApplied: true, PassTier: "pass",
			}
		}
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-nonpass-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
		}
	}

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.do(unlimitedTestModel, "block", nil)
		}()
	}
	for range 2 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first 2 streams did not start")
		}
	}

	rec := e.do(unlimitedTestModel, "third-nonpass", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("non-Pass probed stream = %d %s, want 429 account_concurrency_exceeded", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-RateLimit-Limit-Requests") != "2" || rec.Header().Get("X-RateLimit-Remaining-Requests") != "0" {
		t.Fatalf("non-Pass probed X-RateLimit-*-Requests = %q/%q, want 2/0",
			rec.Header().Get("X-RateLimit-Limit-Requests"), rec.Header().Get("X-RateLimit-Remaining-Requests"))
	}
	if !e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("non-Pass admit must mark passNegativeCached")
	}

	e.mu.Lock()
	var closedReq *routedBillingCloseRequest
	for i := range e.closed {
		if strings.HasPrefix(e.closed[i].HoldID, "hold-nonpass-") {
			c := e.closed[i]
			closedReq = &c
		}
	}
	e.mu.Unlock()
	if closedReq == nil || closedReq.SettleReason != "account_concurrency_exceeded" || closedReq.PromptTokens != 0 || closedReq.CompletionTokens != 0 || closedReq.UseBound {
		t.Fatalf("non-Pass probed hold close = %+v, want zero-usage account_concurrency_exceeded", closedReq)
	}

	close(e.release)
	wg.Wait()
}

func TestPassNegativeCacheBlocksProbesAnd402Clears(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	e.srv.notePassAdmit("acct_unlimited", unlimitedTestModel, true)
	var admits atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		admits.Add(1)
		return http.StatusPaymentRequired, map[string]any{
			"error": map[string]any{"type": "insufficient_balance", "code": "insufficient_balance", "message": "no balance"},
		}
	}
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("402 check = %d %s", rec.Code, rec.Body.String())
	}
	if e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) || !e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("402 must clear Pass entitlement and set negative cache")
	}
	if !e.srv.unlimitedNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("402 must set Unlimited negative cache")
	}

	// Fill accountConc=2 with Pass admits, then restore negative cache to prove 3rd stream fails fast without probing.
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		admits.Add(1)
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.do(unlimitedTestModel, "block", nil)
		}()
	}
	for range 2 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first 2 streams did not start")
		}
	}
	e.srv.notePassAdmit("acct_unlimited", unlimitedTestModel, false)
	e.srv.noteUnlimitedAdmit("acct_unlimited", unlimitedTestModel, false)
	before := admits.Load()
	blocked := e.do(unlimitedTestModel, "should-not-probe", nil)
	if blocked.Code != http.StatusTooManyRequests || !strings.Contains(blocked.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("negative-cached 3rd stream = %d %s, want 429 account_concurrency_exceeded", blocked.Code, blocked.Body.String())
	}
	if admits.Load() != before {
		t.Fatalf("negative-cached 3rd stream probed coordinator (%d -> %d)", before, admits.Load())
	}
	close(e.release)
	wg.Wait()
}

func TestPassRPMExceededKeepsEntitlementAndClosesHold(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass", PassRPM: 1,
		}
	}
	if rec := e.do(unlimitedTestModel, "first", nil); rec.Code != http.StatusOK {
		t.Fatalf("first Pass call = %d %s", rec.Code, rec.Body.String())
	}
	rec := e.do(unlimitedTestModel, "second", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "pass_rpm_exceeded") {
		t.Fatalf("second Pass call = %d %s, want 429 pass_rpm_exceeded", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" || rec.Header().Get(shouldRetryHeader) != "true" {
		t.Fatalf("pass_rpm_exceeded headers = Retry-After:%q X-Should-Retry:%q, want non-empty / true",
			rec.Header().Get("Retry-After"), rec.Header().Get(shouldRetryHeader))
	}
	if !e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("pass_rpm_exceeded must preserve positive Pass entitlement")
	}
	e.mu.Lock()
	var sawClose bool
	for _, c := range e.closed {
		if c.SettleReason == "pass_rpm_exceeded" {
			sawClose = true
		}
	}
	e.mu.Unlock()
	if !sawClose {
		t.Fatal("pass_rpm_exceeded must close its hold")
	}
}

func TestPassUnlimitedMutualExclusion(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.notePassAdmit("acct_unlimited", unlimitedTestModel, true)
	// Default harness returns UnlimitedApplied: true for unlimitedTestModel.
	if rec := e.do(unlimitedTestModel, "unl", nil); rec.Code != http.StatusOK {
		t.Fatalf("unlimited call = %d %s", rec.Code, rec.Body.String())
	}
	if e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("UnlimitedApplied must clear stale Pass entitlement")
	}
	if !e.srv.unlimitedEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("UnlimitedApplied must set Unlimited entitlement")
	}

	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}
	if rec := e.do(unlimitedTestModel, "pass", nil); rec.Code != http.StatusOK {
		t.Fatalf("pass call = %d %s", rec.Code, rec.Body.String())
	}
	if e.srv.unlimitedEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("PassApplied must clear stale Unlimited entitlement")
	}
	if !e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("PassApplied must set Pass entitlement")
	}
}

func TestPassSlotsBusyPreservesOfflineSnapshots(t *testing.T) {
	var st routedOfflineAdmitState
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	st.snapshots = map[string]*routedOfflineSnapshot{
		"acct_1": {
			prepaidAt:   now,
			unlimitedAt: now,
			freeAt:      now,
		},
	}
	st.clearOnRefusal("acct_1", "pass_slots_busy", now, nil)
	snap := st.snapshots["acct_1"]
	if snap.prepaidAt.IsZero() || snap.unlimitedAt.IsZero() || snap.freeAt.IsZero() {
		t.Fatalf("pass_slots_busy cleared unrelated offline snapshot timestamps: %+v", snap)
	}
}

func TestPassEHBPAdmitCachesAndHandlesSlotsBusy(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	modelCfg, _ := e.srv.routerBackend.matchModel(unlimitedTestModel)
	subject := usageSubject{AccountID: "acct_ehbp_pass"}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var writtenCode string
	writeErr := func(_ http.ResponseWriter, _ int, _, code, _ string) {
		writtenCode = code
	}

	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}
	e.srv.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, true)
	var out routedBillingAdmitResponse
	maxTok := int64(256)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !e.srv.admitEHBPPaidOrFree(rec, req, writeErr, authResult{}, subject, modelCfg, "req_ehbp_1", now, 100, &maxTok, &demandTelemetryState{}, &out, nil) {
		t.Fatalf("expected EHBP Pass admit to succeed, code=%q", writtenCode)
	}
	if e.srv.passEntitledFor(subject.AccountID, modelCfg.ID) {
		t.Fatal("EHBP Pass admit must not warm positive passEntitled on a route that rejects Pass with 503")
	}
	if !e.srv.unlimitedNegativeCached(subject.AccountID, modelCfg.ID) {
		t.Fatal("EHBP PassApplied must clear stale unlimitedEntitled")
	}

	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{"type": "rate_limit_exceeded", "code": "pass_slots_busy", "message": "busy"},
		}
	}
	rec = httptest.NewRecorder()
	writtenCode = ""
	if e.srv.admitEHBPPaidOrFree(rec, req, writeErr, authResult{}, subject, modelCfg, "req_ehbp_2", now, 100, &maxTok, &demandTelemetryState{}, &out, nil) {
		t.Fatal("expected EHBP pass_slots_busy to fail")
	}
	if writtenCode != "pass_slots_busy" || rec.Header().Get("Retry-After") != "1" || rec.Header().Get(shouldRetryHeader) != "true" {
		t.Fatalf("EHBP pass_slots_busy code=%q Retry-After=%q X-Should-Retry=%q", writtenCode, rec.Header().Get("Retry-After"), rec.Header().Get(shouldRetryHeader))
	}

	e.srv.notePassAdmit(subject.AccountID, modelCfg.ID, true)
	e.srv.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, true)
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusPaymentRequired, map[string]any{
			"error": map[string]any{"type": "insufficient_balance", "code": "insufficient_balance", "message": "no balance"},
		}
	}
	rec = httptest.NewRecorder()
	if e.srv.admitEHBPPaidOrFree(rec, req, writeErr, authResult{}, subject, modelCfg, "req_ehbp_3", now, 100, &maxTok, &demandTelemetryState{}, &out, nil) {
		t.Fatal("expected EHBP 402 to fail")
	}
	if e.srv.passEntitledFor(subject.AccountID, modelCfg.ID) || !e.srv.passNegativeCached(subject.AccountID, modelCfg.ID) {
		t.Fatal("EHBP 402 must clear Pass entitlement and mark passNegativeCached")
	}
	if !e.srv.unlimitedNegativeCached(subject.AccountID, modelCfg.ID) {
		t.Fatal("EHBP 402 must clear Unlimited entitlement and mark unlimitedNegativeCached")
	}
}

func TestPassEvictionPrefersExpiredAndNegativeOverPositive(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := base
	e.srv.now = func() time.Time { return now }

	// Fill cache completely with live positive entries.
	for i := 0; i < passMaxEntitledEntries; i++ {
		e.srv.notePassAdmit(fmt.Sprintf("pos_%d", i), unlimitedTestModel, true)
	}
	// Attempting to insert a new negative mark must NOT evict any live positive entry.
	e.srv.notePassAdmit("neg_flood", unlimitedTestModel, false)
	if len(e.srv.passEntitled) != passMaxEntitledEntries {
		t.Fatalf("len = %d, want %d", len(e.srv.passEntitled), passMaxEntitledEntries)
	}
	if e.srv.passNegativeCached("neg_flood", unlimitedTestModel) {
		t.Fatal("negative mark must not evict live positive Pass entitlements when cache is full")
	}
	for i := 0; i < passMaxEntitledEntries; i++ {
		if !e.srv.passEntitledFor(fmt.Sprintf("pos_%d", i), unlimitedTestModel) {
			t.Fatalf("live positive entry pos_%d was evicted", i)
		}
	}

	// Replace one slot with a negative entry, then insert a new positive entry: the negative entry must be evicted first.
	e.srv.notePassAdmit("pos_0", unlimitedTestModel, false)
	e.srv.notePassAdmit("pos_new", unlimitedTestModel, true)
	if e.srv.passNegativeCached("pos_0", unlimitedTestModel) {
		t.Fatal("expected earliest negative entry pos_0 to be evicted before live positive entries")
	}
	if !e.srv.passEntitledFor("pos_new", unlimitedTestModel) || !e.srv.passEntitledFor("pos_1", unlimitedTestModel) {
		t.Fatal("new and existing positive entries must remain cached")
	}
}

func TestPassPaygFallbackPreservesExistingEntitlementWithoutExtending(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := base
	e.srv.now = func() time.Time { return now }
	acct := "acct_unlimited"
	e.srv.notePassAdmit(acct, unlimitedTestModel, true)

	// Advance 2m, then receive a funded prepaid non-Pass admit (e.g. payg_fallback).
	now = base.Add(2 * time.Minute)
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-fb-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 500,
		}
	}
	if rec := e.do(unlimitedTestModel, "fallback", nil); rec.Code != http.StatusOK {
		t.Fatalf("fallback call = %d %s", rec.Code, rec.Body.String())
	}
	if !e.srv.passEntitledFor(acct, unlimitedTestModel) {
		t.Fatal("funded prepaid non-Pass admit must preserve an unexpired positive Pass mark")
	}
	// Original 5m TTL must NOT have been extended past base+5m.
	now = base.Add(passEntitlementTTL + time.Second)
	if e.srv.passEntitledFor(acct, unlimitedTestModel) {
		t.Fatal("funded prepaid non-Pass admit must not extend the original positive TTL")
	}
}

func TestPassPlainNonPassAccountFailsFastWithoutProbing(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	var admits atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		admits.Add(1)
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
		}
	}
	if rec := e.do(paygTestModel, "warm", nil); rec.Code != http.StatusOK {
		t.Fatalf("warmup = %d %s", rec.Code, rec.Body.String())
	}
	if !e.srv.passNegativeCached("acct_unlimited", paygTestModel) || !e.srv.unlimitedNegativeCached("acct_unlimited", paygTestModel) {
		t.Fatal("plain non-Pass admit must populate both negative caches")
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.do(paygTestModel, "block", nil)
		}()
	}
	for range 2 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first 2 PAYG streams did not start")
		}
	}
	before := admits.Load()
	blocked := e.do(paygTestModel, "third", nil)
	if blocked.Code != http.StatusTooManyRequests || !strings.Contains(blocked.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("3rd plain non-Pass stream = %d %s, want 429 account_concurrency_exceeded", blocked.Code, blocked.Body.String())
	}
	if admits.Load() != before {
		t.Fatalf("plain non-Pass 3rd stream probed coordinator (%d -> %d)", before, admits.Load())
	}
	close(e.release)
	wg.Wait()
}

func TestPassAllowanceExhaustedSetsNegativeCache(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.notePassAdmit("acct_unlimited", unlimitedTestModel, true)
	e.srv.noteUnlimitedAdmit("acct_unlimited", unlimitedTestModel, true)
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		return http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{"type": "insufficient_quota", "code": "allowance_exhausted", "message": "exhausted"},
		}
	}
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("allowance_exhausted = %d %s", rec.Code, rec.Body.String())
	}
	if !e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) || !e.srv.unlimitedNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("auto allowance_exhausted must set both negative caches")
	}
}

func TestPassHalfNegativeCacheStillProbes(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	var admits atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		admits.Add(1)
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.do(unlimitedTestModel, "block", nil)
		}()
	}
	for range 2 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first 2 Pass streams did not start")
		}
	}
	// Simulate Unlimited negative-cached while Pass is not negative-cached.
	e.srv.noteUnlimitedAdmit("acct_unlimited", unlimitedTestModel, false)
	if !e.srv.unlimitedNegativeCached("acct_unlimited", unlimitedTestModel) || e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("expected half-negative cache state")
	}
	before := admits.Load()
	var thirdRec *httptest.ResponseRecorder
	wg.Add(1)
	go func() {
		defer wg.Done()
		thirdRec = e.do(unlimitedTestModel, "block", nil)
	}()
	select {
	case <-e.started:
	case <-time.After(5 * time.Second):
		t.Fatal("3rd Pass stream must probe past accountConc when only Unlimited is negative-cached")
	}
	if admits.Load() <= before {
		t.Fatal("expected coordinator admit probe for 3rd Pass stream")
	}
	close(e.release)
	wg.Wait()
	if thirdRec.Code != http.StatusOK {
		t.Fatalf("3rd Pass stream = %d %s, want 200", thirdRec.Code, thirdRec.Body.String())
	}
}

func TestPassMixedModelsNegativeMarkDoesNotBlockCoveredModel(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	var active atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model == paygTestModel {
			return http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-payg-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			}
		}
		if active.Add(1) > 3 {
			active.Add(-1)
			return http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{
					"type":    "rate_limit_exceeded",
					"code":    "pass_slots_busy",
					"message": "Pass concurrent request limit reached; retry shortly.",
				},
			}
		}
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-pass-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}

	// Non-covered model admit sets negative Pass mark on paygTestModel only.
	if rec := e.do(paygTestModel, "payg", nil); rec.Code != http.StatusOK {
		t.Fatalf("payg call = %d %s", rec.Code, rec.Body.String())
	}
	if !e.srv.passNegativeCached("acct_unlimited", paygTestModel) {
		t.Fatal("expected negative Pass mark on non-covered model")
	}
	if e.srv.passNegativeCached("acct_unlimited", unlimitedTestModel) {
		t.Fatal("negative Pass mark on non-covered model must not affect covered model")
	}

	// 3 concurrent Pass requests on the covered model still probe past accountConc=2 and succeed; 4th hits coordinator pass_slots_busy.
	recs := make([]*httptest.ResponseRecorder, 3)
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			recs[idx] = e.do(unlimitedTestModel, "block", nil)
		}(i)
	}
	for range 3 {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("expected all 3 covered-model Pass requests to start despite negative mark on non-covered model")
		}
	}
	fourth := e.do(unlimitedTestModel, "fourth", nil)
	if fourth.Code != http.StatusTooManyRequests || !strings.Contains(fourth.Body.String(), "pass_slots_busy") {
		t.Fatalf("4th covered-model request = %d %s, want 429 pass_slots_busy", fourth.Code, fourth.Body.String())
	}
	close(e.release)
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK {
			t.Fatalf("covered-model request %d = %d %s, want 200", i, rec.Code, rec.Body.String())
		}
	}
}

func TestPassPaceReleasedLeaseAcquiresGlobalSlots(t *testing.T) {
	e := newUnlimitedHarness(t, 1)
	var calls atomic.Int32
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if calls.Add(1) == 1 {
			return http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{
					"type":           "rate_limit_exceeded",
					"code":           "plan_slow_lane_paced",
					"message":        "paced",
					"retry_after_ms": 20,
				},
			}
		}
		return http.StatusOK, routedBillingAdmitResponse{
			HoldID: "hold-after-pace-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
			Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
			PassApplied: true, PassTier: "pass",
		}
	}
	rec := e.do(unlimitedTestModel, "pace-to-pass", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("paceReleasedLease->PassApplied = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !e.srv.passEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("expected positive Pass mark after pace transition")
	}
	if got := rec.Header().Get("X-RateLimit-Limit-Requests"); got != "" {
		t.Fatalf("paceReleasedLease->PassApplied emitted misleading X-RateLimit-Limit-Requests: %q", got)
	}
}

func TestAddPassWaitlistFacts(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldGH := now.Add(-200 * 24 * time.Hour)
	status := http.StatusOK
	told := ""
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pass/waitlist") {
			told = r.Method + " " + r.Header.Get(affiliateAccountHeader) + " " + r.Header.Get(passEligibleHeader)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14})
	}))
	defer coord.Close()
	server := func(ids map[string]storage.AccountIdentity) *Server {
		cfg := config.Default()
		cfg.Coordinator.BuyerURL, cfg.Coordinator.ServiceToken = coord.URL, "tok"
		return &Server{cfg: cfg, client: coord.Client(), store: fakePassAccountStore{fakePassIdentityStore{identities: ids}, now}, now: func() time.Time { return now }}
	}
	facts := func(ids map[string]storage.AccountIdentity) map[string]string {
		h := map[string]string{}
		server(ids).addPassWaitlistFacts(context.Background(), h, "acct_1", "req")
		return h
	}
	github := map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: true}}
	if h := facts(github); h[passEligibleHeader] != "true" || h[passAccountCreatedHeader] != "2026-12-29T12:00:00Z" {
		t.Fatalf("github: %v", h)
	}
	if h := facts(nil); h[passEligibleHeader] != "false" {
		t.Fatalf("no github: %v", h)
	}
	// The email job uses the same facts before it asks someone to add GitHub.
	if !server(github).checkPassWaitlist(context.Background(), "acct_1") || told != "GET acct_1 true" {
		t.Fatalf("check: %q", told)
	}
	status, told = http.StatusInternalServerError, ""
	if server(github).checkPassWaitlist(context.Background(), "acct_1") || told != "" {
		t.Fatalf("an unknown answer was passed on: %q", told)
	}
	if h := facts(github); h[passAccountCreatedHeader] == "" || h[passEligibleHeader] != "" {
		t.Fatalf("unknown must stay unknown: %v", h)
	}
}

type fakePassAccountStore struct {
	fakePassIdentityStore
	created time.Time
}

func (f fakePassAccountStore) LookupAccount(_ context.Context, id string) (storage.Account, error) {
	return storage.Account{AccountID: id, CreatedAt: f.created}, nil
}

func TestGatewayProxiesPassWaitlist(t *testing.T) {
	var calls []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/pass/waitlist") {
			calls = append(calls, r.Method+" "+r.Header.Get(affiliateAccountHeader)+" "+r.Header.Get(passEligibleHeader))
			if _, err := time.Parse(time.RFC3339, r.Header.Get(passAccountCreatedHeader)); err != nil {
				t.Errorf("account created: %v", err)
			}
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_wait")
	for method, want := range map[string]int{http.MethodGet: http.StatusOK, http.MethodPost: http.StatusOK, http.MethodPut: http.StatusMethodNotAllowed} {
		req := httptest.NewRequest(method, "/v1/plans/pass/waitlist", strings.NewReader(`{"tier":"pass"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(passEligibleHeader, "true") // a buyer cannot say this
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body.String())
		}
	}
	slices.Sort(calls)
	if fmt.Sprint(calls) != "[GET acct_wait false POST acct_wait false]" {
		t.Fatalf("relayed %v", calls)
	}
}
