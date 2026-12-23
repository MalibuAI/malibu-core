package router

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Routed offline admit v2: Unlimited, free access, wholesale and
// long-context classes; /poolz outage dispatch; replay pacing.

func v2Tiers(t ...routedOfflineTier) *[]routedOfflineTier { return &t }

// v2Prepaid feeds a v2 prepaid admit answer (rates 1 credit per token).
func (h *offlineHarness) v2Prepaid(account, key string, prepaid int64, wholesale bool, tiers *[]routedOfflineTier, lateMax int64) {
	req := offlineAdmitReq(account, "seed-"+account+"-"+key, key, 1, 1)
	h.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: account, Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 250_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		WholesaleApplied: wholesale, OfflineEligible: true, PrepaidAvailableCredits: prepaid,
		OfflineAdmitVersion: 2, LateAdmitMaxCredits: lateMax, LongContextPrefillTiers: tiers,
	}, nil)
}

func (h *offlineHarness) v2Unlimited(account, key string, units, weightPPM int64, agents int) {
	req := offlineAdmitReq(account, "seed-u-"+account+"-"+key, key, 1, 1)
	h.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: account, Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		UnlimitedApplied: true, UnlimitedAgents: agents, UnlimitedLane: unlimitedLaneFast,
		OfflineEligible: true, OfflineAdmitVersion: 2, LateAdmitMaxCredits: 1_000_000, LongContextPrefillTiers: v2Tiers(),
		UnlimitedOfflineUnits: units, UnlimitedInputWeightPPM: weightPPM,
	}, nil)
}

const v2FreeModel = "deepseek-v4.1-flash-free"

func freeOfflineReq(account, reqID, key string) routedBillingAdmitRequest {
	r := offlineAdmitReq(account, reqID, key, 100, 100)
	r.Model, r.FreeAccess = v2FreeModel, true
	return r
}

func (h *offlineHarness) v2Free(account, key string, acctLeft, globalLeft int64) {
	req := freeOfflineReq(account, "seed-f-"+account+"-"+key, key)
	h.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: account, Funding: "prepaid", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		FreeAccessApplied: true, OfflineEligible: true, OfflineAdmitVersion: 2, LateAdmitMaxCredits: 1_000_000,
		FreeAccessRemainingRequests: acctLeft, FreeAccessGlobalRemaining: globalLeft,
	}, nil)
}

func lateBodyOf(t *testing.T, h *offlineHarness, holdID string) (journal.Record, routedLateAdmitRequest) {
	t.Helper()
	for _, r := range h.unsealed(t) {
		if r.Effect == journal.EffectRoutedOfflineAdmit && r.RoutedHoldID == holdID {
			var body routedLateAdmitRequest
			if err := json.Unmarshal(r.RoutedLateAdmitBody, &body); err != nil {
				t.Fatal(err)
			}
			return r, body
		}
	}
	t.Fatalf("no offline record for %s", holdID)
	return journal.Record{}, routedLateAdmitRequest{}
}

func TestOfflineV2WholesaleAndLongContext(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	// A v1 (pre-v2) wholesale admit is never eligible.
	req := offlineAdmitReq("ws1", "seed", "k", 1, 1)
	s.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{HoldID: req.HoldID, Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1, CompletionRateMtok: 1, GlobalMultiplierPPM: 1_000_000, WholesaleApplied: true, OfflineEligible: true, PrepaidAvailableCredits: 10_000_000}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ws1", "r", "k", 10, 10), outage, ""); ok {
		t.Fatal("v1 wholesale snapshot admitted offline")
	}
	// v2 wholesale: priced at the member rates the admit carried.
	h.v2Prepaid("ws2", "k", 100_000_000, true, v2Tiers(), 1_000_000)
	resp, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ws2", "r1", "k", 1_000, 2_000), outage, "")
	if !ok || resp.BoundCredits != 3_000 || resp.UnlimitedApplied || resp.FreeAccessApplied {
		t.Fatalf("v2 wholesale offline admit: %+v ok=%v %v", resp, ok, s.offlineAdmit.outcomes)
	}
	rec, body := lateBodyOf(t, h, resp.HoldID)
	if rec.RoutedOfflineClass != "" || body.OfflineClass != "" || body.OfflineBoundCredits != 3_000 {
		t.Fatalf("prepaid record must carry no class: %+v %+v", rec, body)
	}

	// Long context with tiers: the prompt is priced at the largest
	// multiplier of every tier at or below the prompt bound (tiers need not
	// grow), no long_context refusal.
	h.v2Prepaid("lc", "k", 100_000_000, false, v2Tiers(
		routedOfflineTier{MinPromptTokens: 100_000, PromptMultiplierPPM: 3_000_000},
		routedOfflineTier{MinPromptTokens: 200_000, PromptMultiplierPPM: 2_000_000},
	), 10_000_000)
	resp, ok = s.tryRoutedOfflineAdmit(offlineAdmitReq("lc", "lc1", "k", 250_000, 1_000), outage, "")
	if !ok || resp.BoundCredits != 250_000*3+1_000 {
		t.Fatalf("long-context offline bound: %+v ok=%v %v", resp, ok, s.offlineAdmit.outcomes)
	}
	resp, ok = s.tryRoutedOfflineAdmit(offlineAdmitReq("lc", "lc2", "k", 99_999, 1), outage, "")
	if !ok || resp.BoundCredits != 100_000 {
		t.Fatalf("below the first tier: %+v ok=%v", resp, ok)
	}
	// A bound above the coordinator's per-hold late-admit cap is refused
	// (the coordinator would clamp the hold and undercharge).
	h.v2Prepaid("cap", "k", 100_000_000, false, v2Tiers(), 5_000)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("cap", "c1", "k", 3_000, 3_000), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_hold_cap"] != 1 {
		t.Fatalf("over the late-admit cap admitted: %v", s.offlineAdmit.outcomes)
	}
	// Tiers unknown (an older coordinator omitted them): long prompts keep
	// the max_prompt_tokens_bound refusal.
	s.offlineAdmit.mu.Lock()
	s.offlineAdmit.tiersAt = time.Time{}
	s.offlineAdmit.mu.Unlock()
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("lc", "lc3", "k", 128_000, 1), outage, ""); ok || s.offlineAdmit.outcomes["refused_long_context"] != 1 {
		t.Fatalf("long prompt without tiers admitted: %v", s.offlineAdmit.outcomes)
	}
}

func TestOfflineV2UnlimitedClass(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	// 250_000 weight: units = output + ceil(prompt / 4).
	h.v2Unlimited("ul", "k", 1_000, 250_000, 3)
	resp, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "u1", "k", 2_000, 300), outage, "")
	if !ok || !resp.UnlimitedApplied || resp.BoundCredits != 0 || resp.UnlimitedAgents != 3 || resp.UnlimitedLane != unlimitedLaneFast || !resp.Offline {
		t.Fatalf("Unlimited offline admit: %+v ok=%v %v", resp, ok, s.offlineAdmit.outcomes)
	}
	rec, body := lateBodyOf(t, h, resp.HoldID)
	if rec.RoutedOfflineClass != routedOfflineClassUnlimited || rec.RoutedOfflineUnits != 800 || rec.RoutedBoundCredits != 0 ||
		body.OfflineClass != routedOfflineClassUnlimited || body.OfflineBoundCredits != 0 || body.FreeAccess {
		t.Fatalf("Unlimited record/body: %+v %+v", rec, body)
	}
	if got := s.offlineAdmit.accountUnits("ul", routedOfflineClassUnlimited); got != 800 || s.offlineAdmit.accountExposure("ul") != 0 {
		t.Fatalf("units %d credits %d", got, s.offlineAdmit.accountExposure("ul"))
	}
	// 200 units left: a 201-unit request is refused, a 200-unit one fits.
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "u2", "k", 4, 200), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_fair_use"] != 1 {
		t.Fatalf("over the fair-use headroom admitted: %v", s.offlineAdmit.outcomes)
	}
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "u3", "k", 0, 200), outage, ""); !ok {
		t.Fatalf("exactly-at-headroom refused: %v", s.offlineAdmit.outcomes)
	}
	// A slow-lane admit (or one from a coordinator before v2) is not
	// eligible and drops the Unlimited class.
	req := offlineAdmitReq("ul", "slow", "k", 1, 1)
	s.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{HoldID: req.HoldID, Funding: "prepaid", UnlimitedApplied: true, UnlimitedLane: unlimitedLaneSlow,
		OfflineEligible: true, OfflineAdmitVersion: 2, UnlimitedOfflineUnits: 1_000_000}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "u4", "k", 0, 1), outage, ""); ok {
		t.Fatal("admitted after a slow-lane admit")
	}

	// The exposure is rebuilt from the journal after a restart.
	dir := h.jnl.Dir()
	_ = h.jnl.Close()
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 503, errorBody("routed_billing_unavailable") })
	h2 := newOfflineHarness(t, coord, "", dir, true)
	h2.startup(t)
	if got := h2.srv.offlineAdmit.accountUnits("ul", routedOfflineClassUnlimited); got < 1_000 {
		t.Fatalf("rebuilt Unlimited units %d", got)
	}
}

func TestOfflineV2FreeAccessClass(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	h.v2Free("fa", "k", 2, 3)
	h.v2Free("fb", "k", 5, 3)
	// A free request is admitted only as free access; a paid request for
	// the free model is never admitted.
	paid := freeOfflineReq("fa", "paid", "k")
	paid.FreeAccess = false
	if _, ok := s.tryRoutedOfflineAdmit(paid, outage, ""); ok {
		t.Fatal("paid request for the free model admitted offline")
	}
	for i := 0; i < 2; i++ {
		resp, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("fa", "fa"+strconv.Itoa(i), "k"), outage, "")
		if !ok || !resp.FreeAccessApplied || resp.BoundCredits != 0 {
			t.Fatalf("free offline admit %d: %+v ok=%v %v", i, resp, ok, s.offlineAdmit.outcomes)
		}
		if i == 0 {
			rec, body := lateBodyOf(t, h, resp.HoldID)
			if rec.RoutedOfflineClass != routedOfflineClassFreeAccess || rec.RoutedOfflineUnits != 1 || body.OfflineClass != routedOfflineClassFreeAccess || !body.FreeAccess || body.OfflineBoundCredits != 0 {
				t.Fatalf("free record/body: %+v %+v", rec, body)
			}
		}
	}
	// The account's daily requests left (2) are used up.
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("fa", "fa2", "k"), outage, ""); ok || s.offlineAdmit.outcomes["refused_free_limit"] != 1 {
		t.Fatalf("past the account's free requests: %v", s.offlineAdmit.outcomes)
	}
	// The global requests left (3) cap the process across accounts.
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("fb", "fb0", "k"), outage, ""); !ok {
		t.Fatal("third free request refused")
	}
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("fb", "fb1", "k"), outage, ""); ok || s.offlineAdmit.outcomes["refused_free_limit"] != 2 {
		t.Fatalf("past the global free requests: %v", s.offlineAdmit.outcomes)
	}
}

// A zero-bound class record answered 400 invalid_request_body (an older
// coordinator after a rollback) is kept and retried toward quarantine,
// never sealed without a record.
func TestOfflineV2ClassRecordNeverSealedOnInvalidBody(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.v2Unlimited("ul", "k", 1_000_000, 250_000, 1)
	resp, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "rb", "k", 10, 10), outage, "")
	if !ok {
		t.Fatal(h.srv.offlineAdmit.outcomes)
	}
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 400, errorBody("invalid_request_body") })
	h.advance(time.Hour)
	if _, err := h.srv.RecoverSettlementJournalStartup(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range h.unsealed(t) {
		found = found || (r.Effect == journal.EffectRoutedOfflineAdmit && r.RoutedHoldID == resp.HoldID)
	}
	if !found {
		t.Fatal("zero-bound class record sealed on 400 invalid_request_body")
	}
}

// EHBP cannot serve Unlimited: offline admit refuses the Unlimited class
// there before it reserves units or writes a record.
func TestOfflineUnlimitedClassRefusedOnEHBP(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.v2Unlimited("ul", "k", 1_000, 250_000, 1)
	req := offlineAdmitReq("ul", "ehbp-1", "k", 10, 10)
	req.offlineNoUnlimited = true
	if _, ok := h.srv.tryRoutedOfflineAdmit(req, outage, ""); ok {
		t.Fatal("Unlimited admitted offline on EHBP")
	}
	if got := h.srv.offlineAdmit.accountUnits("ul", routedOfflineClassUnlimited); got != 0 || len(h.unsealed(t)) != 0 {
		t.Fatalf("units %d records %d after an EHBP refusal", got, len(h.unsealed(t)))
	}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("ul", "plain-1", "k", 10, 10), outage, ""); !ok {
		t.Fatal("plaintext Unlimited refused")
	}
}

// Refusals clear only what they speak for: an Unlimited pacing refusal
// keeps the account's prepaid snapshot; reaching the global free limit (or
// a free answer withholding the counts) stops free offline admits on every
// account.
func TestOfflineSnapshotRefusalScope(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	h.v2Prepaid("a", "k", 10_000_000, false, v2Tiers(), 1_000_000)
	h.v2Unlimited("a", "ku", 1_000, 0, 1)
	s.observeRoutedAdmitForOffline(offlineAdmitReq("a", "busy", "ku", 1, 1), routedBillingAdmitResponse{},
		&routedBillingHTTPError{Status: 429, RawStatus: 429, RawCode: "plan_slots_busy"})
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("a", "p1", "k", 1, 1), outage, ""); !ok {
		t.Fatalf("prepaid dropped by an Unlimited refusal: %v", s.offlineAdmit.outcomes)
	}
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("a", "u1", "ku", 1, 1), outage, ""); ok {
		t.Fatal("Unlimited admitted after plan_slots_busy")
	}

	h.v2Free("f1", "k", 5, 100)
	h.v2Free("f2", "k", 5, 100)
	s.observeRoutedAdmitForOffline(freeOfflineReq("f3", "gl", "k"), routedBillingAdmitResponse{},
		&routedBillingHTTPError{Status: 429, RawStatus: 429, RawCode: "free_access_global_limit"})
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("f1", "fr1", "k"), outage, ""); ok {
		t.Fatal("free admitted offline after the global limit was reached")
	}
	h.v2Free("f2", "k", 5, 100) // a fresh eligible answer reports the counts again
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("f2", "fr2", "k"), outage, ""); !ok {
		t.Fatalf("free refused after a fresh answer: %v", s.offlineAdmit.outcomes)
	}
	req := freeOfflineReq("f4", "nl", "k")
	s.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{HoldID: req.HoldID, Funding: "prepaid", FreeAccessApplied: true}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(freeOfflineReq("f2", "fr3", "k"), outage, ""); ok {
		t.Fatal("free admitted after an answer that withheld the counts")
	}
}

// With offline admit on, a routed model keeps its routed dispatch when
// /poolz has no answer young enough (the coordinator is down: the fleet
// cannot serve either); a 401/403 from the coordinator still fails closed.
func TestRoutedDispatchSurvivesPoolzOutageOnlyWithOfflineAdmit(t *testing.T) {
	coord := newOfflineCoordinator(t)
	coord.srv.Close()
	for _, enabled := range []bool{true, false} {
		h := newOfflineHarness(t, coord, "", "", enabled)
		_, routed, err := h.srv.willDispatchRouted(context.Background(), nil, offlineTestModel)
		if enabled && (err != nil || !routed) {
			t.Fatalf("offline on: routed=%v err=%v", routed, err)
		}
		if !enabled && err == nil {
			t.Fatalf("offline off: poolz failure ignored (routed=%v)", routed)
		}
	}
	h := newOfflineHarness(t, coord, "", "", true)
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		if h.srv.routedDispatchSurvivesPoolzOutage(&poolzStatusError{code: code}) {
			t.Fatalf("poolz %d survived", code)
		}
	}
	for _, code := range []int{http.StatusNotFound, http.StatusTooManyRequests} {
		if h.srv.routedDispatchSurvivesPoolzOutage(&poolzStatusError{code: code}) {
			t.Fatalf("poolz %d survived: the coordinator is up", code)
		}
	}
	if h.srv.routedDispatchSurvivesPoolzOutage(errors.New("invalid character '<' looking for beginning of value")) {
		t.Fatal("an unreadable /poolz answer survived")
	}
	if h.srv.routedDispatchSurvivesPoolzOutage(&url.Error{Op: "Get", URL: "http://coord/poolz", Err: context.Canceled}) {
		t.Fatal("a cancelled caller survived")
	}
	if !h.srv.routedDispatchSurvivesPoolzOutage(&poolzStatusError{code: http.StatusBadGateway}) {
		t.Fatal("poolz 502 did not survive")
	}
	refused := &url.Error{Op: "Get", URL: "http://coord/poolz", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	if !h.srv.routedDispatchSurvivesPoolzOutage(refused) {
		t.Fatal("an unreachable coordinator did not survive")
	}
	if !h.srv.routedDispatchSurvivesPoolzOutage(&url.Error{Op: "Get", URL: "http://coord/poolz", Err: poolzTestTimeout{}}) {
		t.Fatal("a /poolz timeout did not survive")
	}
	for name, err := range map[string]error{
		"tls":   &url.Error{Op: "Get", URL: "https://coord/poolz", Err: &tls.CertificateVerificationError{Err: errors.New("x509: unknown authority")}},
		"dns":   &url.Error{Op: "Get", URL: "http://coord/poolz", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "coord", IsNotFound: true}}},
		"plain": &url.Error{Op: "Get", URL: "http://coord/poolz", Err: errors.New("unsupported protocol scheme")},
	} {
		if h.srv.routedDispatchSurvivesPoolzOutage(err) {
			t.Fatalf("a %s error survived: a misconfigured coordinator may be up", name)
		}
	}
}

// The replay stops starting late admits at the first unavailable answer,
// so a still-down coordinator is not hit once per backlog record.
func TestOfflineReplayStopsOnUnavailable(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.srv.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsPerAccount = 1000
	h.srv.cfg.RouterBackend.OfflineAdmit.RecoveryConcurrency = 8
	for i := 0; i < 20; i++ {
		h.admitOffline(t, "down-"+strconv.Itoa(i), "close")
	}
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 503, errorBody("routed_billing_unavailable") })
	h.advance(time.Hour)
	sum, err := h.srv.RecoverSettlementJournalStartup(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, lates, _ := coord.counts(); lates != 1 {
		t.Fatalf("late admits while unavailable: %d want 1", lates)
	}
	if sum.OfflinePending != 20 || sum.OfflineSettled != 0 {
		t.Fatalf("summary %+v", sum)
	}
	if m := h.srv.routedOfflinePrometheus(); !strings.Contains(m, `gateway_routed_offline_replay_passes_stopped_total{reason="coordinator_unavailable"} 1`) ||
		!strings.Contains(m, "gateway_routed_offline_replay_pending 20") {
		t.Fatalf("drain metrics:\n%s", m)
	}
	// Back up: the whole backlog drains, concurrently, in one pass.
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = http.StatusOK, nil })
	h.srv.cfg.RouterBackend.OfflineAdmit.RecoveryConcurrency = 8
	sum, err = h.srv.RecoverSettlementJournalStartup(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if sum.OfflinePending != 0 || sum.OfflineSettled != 20 {
		t.Fatalf("drain summary %+v", sum)
	}
	if _, _, closes := coord.counts(); closes != 20 {
		t.Fatalf("closes %d want 20", closes)
	}
	if h.srv.offlineAdmit.accountExposure("acct") != 0 {
		t.Fatalf("exposure left %d", h.srv.offlineAdmit.accountExposure("acct"))
	}
}

// The replay rate caps late admits per second.
func TestOfflineReplayIsRatePaced(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.srv.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsPerAccount = 1000
	h.srv.cfg.RouterBackend.OfflineAdmit.RecoveryMaxPerSecond = 20
	for i := 0; i < 10; i++ {
		h.admitOffline(t, "paced-"+strconv.Itoa(i), "close")
	}
	h.advance(time.Hour)
	start := time.Now()
	if _, err := h.srv.RecoverSettlementJournalStartup(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	// 10 replays at 20/s: the last starts no sooner than 9 intervals in.
	if took := time.Since(start); took < 400*time.Millisecond {
		t.Fatalf("10 replays at 20/s took %s", took)
	}
	if _, lates, _ := coord.counts(); lates != 10 {
		t.Fatalf("late admits %d", lates)
	}
}

// An answer computed before a hold sealed (its request was in flight) keeps
// that seal on the books: its headroom cannot include the hold's charge.
func TestOfflineAnswerInFlightKeepsLaterSeals(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	s := h.srv
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil) // cap 1_000_000
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c1", "k1", 100_000, 500_000), outage, ""); !ok {
		t.Fatal("first offline admit refused")
	}
	req := offlineAdmitReq("acct", "live", "k1", 1, 1)
	mark := s.offlineAdmit.sealMark(req.AccountID, req.KeyID) // the live admit is sent
	h.advance(6 * time.Minute)
	if _, err := s.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	s.observeRoutedAdmitForOfflineSince(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: "acct", Funding: "prepaid", NormalizedModel: routedTestModel,
		PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 250_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		OfflineEligible: true, PrepaidAvailableCredits: 10_000_000,
	}, nil, &mark)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c2", "k1", 100_000, 500_000), outage, ""); ok {
		t.Fatal("a seal during the answer's flight was forgotten")
	}
}

// An answer older than a refusal never brings the snapshot back.
func TestOfflineOlderAnswerAfterRefusalIgnored(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	s := h.srv
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	live := offlineAdmitReq("acct", "live", "k1", 1, 1)
	older := s.offlineAdmit.sealMark("acct", "k1")
	newer := s.offlineAdmit.sealMark("acct", "k1")
	s.observeRoutedAdmitForOfflineSince(live, routedBillingAdmitResponse{}, &routedBillingHTTPError{Status: 402, RawStatus: 402, RawCode: "insufficient_balance"}, &newer)
	s.observeRoutedAdmitForOfflineSince(live, routedBillingAdmitResponse{
		HoldID: live.HoldID, AccountID: "acct", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 250_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		OfflineEligible: true, PrepaidAvailableCredits: 10_000_000,
	}, nil, &older)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c1", "k1", 10, 10), outage, ""); ok {
		t.Fatal("an answer older than a refusal re-enabled offline admit")
	}
}

func TestAmbiguousBlockExpiryAndEviction(t *testing.T) {
	var st routedOfflineAdmitState
	st.markRequestKnown("a", "seed")
	base := time.Now().Add(-time.Hour)
	for i := 0; i < routedOfflineAmbiguousMax; i++ {
		st.ambiguous[routedOfflineRequestKey{accountID: "a", requestID: fmt.Sprint(i)}] = base.Add(time.Duration(i) * time.Millisecond)
	}
	st.ambiguous[routedOfflineRequestKey{accountID: "a", requestID: "old"}] = time.Now().Add(-2 * routedOfflineAmbiguousTTL)
	st.mu.Lock()
	if st.knownRequestLocked("a", "old") {
		t.Fatal("expired block still known")
	}
	st.mu.Unlock()
	st.markRequestKnown("a", "new")
	if n := len(st.ambiguous); n >= routedOfflineAmbiguousMax || n < routedOfflineAmbiguousMax*7/8 {
		t.Fatalf("eviction left %d blocks", n)
	}
	_, oldest := st.ambiguous[routedOfflineRequestKey{accountID: "a", requestID: "0"}]
	_, newest := st.ambiguous[routedOfflineRequestKey{accountID: "a", requestID: fmt.Sprint(routedOfflineAmbiguousMax - 1)}]
	if oldest || !newest || !st.knownRequestLocked("a", "new") {
		t.Fatalf("evicted the wrong blocks: oldest kept=%v newest kept=%v", oldest, newest)
	}
}

// A refusal always clears, even one older than an applied answer, and an
// older eligible answer never overrides a newer ineligible one.
func TestOfflineRefusalAndIneligibleOrdering(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	s := h.srv
	h.startup(t)
	eligible := func(req routedBillingAdmitRequest, available int64, m *routedOfflineSealMark) {
		s.observeRoutedAdmitForOfflineSince(req, routedBillingAdmitResponse{
			HoldID: req.HoldID, AccountID: req.AccountID, Funding: "prepaid", NormalizedModel: offlineTestModel,
			PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 250_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
			OfflineEligible: available > 0, PrepaidAvailableCredits: available,
		}, nil, m)
	}
	req := offlineAdmitReq("acct", "live", "k1", 1, 1)
	m1, m2 := s.offlineAdmit.sealMark("acct", "k1"), s.offlineAdmit.sealMark("acct", "k1")
	eligible(req, 10_000_000, &m2)
	s.observeRoutedAdmitForOfflineSince(req, routedBillingAdmitResponse{}, &routedBillingHTTPError{Status: 403, RawStatus: 403, RawCode: "account_suspended"}, &m1)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c1", "k1", 10, 10), outage, ""); ok {
		t.Fatal("an older refusal was dropped")
	}
	m3, m4 := s.offlineAdmit.sealMark("acct", "k1"), s.offlineAdmit.sealMark("acct", "k1")
	eligible(req, 10_000_000, &m3) // re-enable from a fresh answer first
	m5 := s.offlineAdmit.sealMark("acct", "k1")
	eligible(req, 0, &m5) // newer ineligible
	eligible(req, 10_000_000, &m4)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c2", "k1", 10, 10), outage, ""); ok {
		t.Fatal("an older eligible answer overrode a newer ineligible one")
	}
}

// A /poolz outage within 30 s of an admit the coordinator answered fails
// closed: the coordinator is up, so the fleet is not bypassed.
func TestPoolzOutageFailsClosedAfterRecentAdmitAnswer(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	down := &poolzStatusError{code: http.StatusBadGateway}
	if h.srv.routedDispatchSurvivesPoolzOutage(down) {
		t.Fatal("/poolz failure bypassed the fleet right after an answered admit")
	}
	h.advance(31 * time.Second)
	if !h.srv.routedDispatchSurvivesPoolzOutage(down) {
		t.Fatal("/poolz failure did not survive once admits stopped being answered")
	}
}

// A pass cancelled while it waits for a replay slot returns: it never takes
// back a slot a running replay holds.
func TestOfflineReplayCancelledWaitingForSlotReturns(t *testing.T) {
	coord := newOfflineCoordinator(t)
	orig := coord.srv.Config.Handler
	var lates atomic.Int32
	wrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == routedLateAdmitPath && lates.Add(1) > 1 {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "slow")
			return
		}
		orig.ServeHTTP(w, r)
	}))
	t.Cleanup(wrap.Close)
	coord.srv = wrap
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.srv.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsPerAccount = 1000
	h.srv.cfg.RouterBackend.OfflineAdmit.RecoveryConcurrency = 2
	for i := 0; i < 6; i++ {
		h.admitOffline(t, "slot-"+strconv.Itoa(i), "close")
	}
	h.advance(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.srv.RecoverSettlementJournalStartup(ctx, 100)
	}()
	for deadline := time.Now().Add(5 * time.Second); lates.Load() < 3 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond) // the probe passed, both slots are held
	}
	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("recovery pass hung after a cancel while waiting for a slot")
	}
}
