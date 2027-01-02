package router

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func (h *offlineHarness) v3Pass(account, key string, units, inputWeightPPM, cachedWeightPPM int64, maxSlots, rpm int, tier string) {
	req := offlineAdmitReq(account, "seed-p-"+account+"-"+key, key, 1, 1)
	h.srv.notePassAdmit(account, offlineTestModel, true)
	h.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: account, Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		PassApplied: true, PassTier: tier, PassRPM: rpm,
		OfflineEligible: true, OfflineAdmitVersion: 3, LateAdmitMaxCredits: 1_000_000, LongContextPrefillTiers: v2Tiers(),
		PassOfflineUnits: units, PassInputWeightPPM: inputWeightPPM, PassCachedWeightPPM: cachedWeightPPM, PassMaxConcurrentSlots: maxSlots,
	}, nil)
}

func TestPassOfflineAdmitVersionGatingAndInvalidation(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv

	// Older v2 Coordinator response must never enable offline_class: "pass".
	req := offlineAdmitReq("pv2", "seed", "k", 1, 1)
	s.notePassAdmit("pv2", offlineTestModel, true)
	s.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: "pv2", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		PassApplied: true, PassTier: "pass",
		OfflineEligible: true, OfflineAdmitVersion: 2,
		PassOfflineUnits: 50_000, PassInputWeightPPM: 250_000, PassCachedWeightPPM: 5_000, PassMaxConcurrentSlots: 2,
	}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pv2", "p1", "k", 10, 10), outage, ""); ok {
		t.Fatal("v2 Pass snapshot must not admit offline")
	}

	// Refusal invalidation: pass_slow_lane_paced, pass_period_cap_reached, 402, and non-Pass live admit clear Pass snapshot.
	for _, code := range []string{"pass_slots_busy", "pass_slow_lane_paced", "pass_period_cap_reached", "pass_rolling_cap_reached", "insufficient_balance"} {
		acct := "pinv-" + code
		h.v3Pass(acct, "k", 10_000, 250_000, 5_000, 2, 30, "pass")
		status := http.StatusTooManyRequests
		if code == "insufficient_balance" {
			status = http.StatusPaymentRequired
		}
		s.observeRoutedAdmitForOffline(offlineAdmitReq(acct, "ref", "k", 1, 1), routedBillingAdmitResponse{},
			&routedBillingHTTPError{Status: status, RawStatus: status, RawCode: code})
		if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq(acct, "after", "k", 10, 10), outage, ""); ok {
			t.Fatalf("Pass admitted offline after refusal %q", code)
		}
	}

	// Non-Pass live admit (e.g. payg_fallback returning prepaid offline_eligible=false) clears Pass snapshot.
	h.v3Pass("pfb", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	s.observeRoutedAdmitForOffline(offlineAdmitReq("pfb", "fb", "k", 1, 1), routedBillingAdmitResponse{
		HoldID: "rh_fallback", AccountID: "pfb", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		BoundCredits: 500, OfflineEligible: false,
	}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pfb", "after-fb", "k", 10, 10), outage, ""); ok {
		t.Fatal("Pass admitted offline after PAYG-fallback non-Pass live admit")
	}

	// Cross-key invalidation: k1 warmed Pass, k2 receives PAYG-fallback (ineligible) -> k1 must NOT admit Pass offline.
	h.v3Pass("pxkey", "k1", 10_000, 250_000, 5_000, 2, 30, "pass")
	s.observeRoutedAdmitForOffline(offlineAdmitReq("pxkey", "fb-k2", "k2", 1, 1), routedBillingAdmitResponse{
		HoldID: "rh_fb_k2", AccountID: "pxkey", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		BoundCredits: 500, OfflineEligible: false,
	}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pxkey", "after-xk", "k1", 10, 10), outage, ""); ok {
		t.Fatal("k1 admitted Pass offline after k2 received PAYG-fallback non-Pass live admit")
	}

	// Cross-key eligible prepaid invalidation (e.g. revoked Pass subscriber with prepaid balance on k2).
	h.v3Pass("pxkey2", "k1", 10_000, 250_000, 5_000, 2, 30, "pass")
	h.v2Prepaid("pxkey2", "k2", 10_000_000, false, v2Tiers(), 1_000_000)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pxkey2", "after-xk2", "k1", 10, 10), outage, ""); ok {
		t.Fatal("k1 admitted Pass offline after k2 received eligible prepaid non-Pass live admit")
	}

	// Cross-alias invalidation: alias model warmed Pass, canonical NormalizedModel gets non-Pass live admit -> alias refused offline.
	aliasReq := offlineAdmitReq("palias", "seed-alias", "k1", 1, 1)
	aliasReq.Model = "deepseek/alias-pass-model"
	s.notePassAdmit("palias", offlineTestModel, true)
	s.observeRoutedAdmitForOffline(aliasReq, routedBillingAdmitResponse{
		HoldID: aliasReq.HoldID, AccountID: "palias", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		PassApplied: true, PassTier: "pass", PassRPM: 30,
		OfflineEligible: true, OfflineAdmitVersion: 3, LateAdmitMaxCredits: 1_000_000, LongContextPrefillTiers: v2Tiers(),
		PassOfflineUnits: 10_000, PassInputWeightPPM: 250_000, PassCachedWeightPPM: 5_000, PassMaxConcurrentSlots: 2,
	}, nil)
	s.observeRoutedAdmitForOffline(offlineAdmitReq("palias", "canon-fb", "k1", 1, 1), routedBillingAdmitResponse{
		HoldID: "rh_canon_fb", AccountID: "palias", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		BoundCredits: 500, OfflineEligible: false,
	}, nil)
	afterAlias := offlineAdmitReq("palias", "after-alias", "k1", 10, 10)
	afterAlias.Model = "deepseek/alias-pass-model"
	if _, ok := s.tryRoutedOfflineAdmit(afterAlias, outage, ""); ok {
		t.Fatal("alias admitted Pass offline after canonical model received non-Pass live admit")
	}

	// PassApplied=true with OfflineEligible=false clears cached Pass snapshot.
	h.v3Pass("pinel", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	s.observeRoutedAdmitForOffline(offlineAdmitReq("pinel", "inel", "k", 1, 1), routedBillingAdmitResponse{
		HoldID: "rh_inel", AccountID: "pinel", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PassApplied: true, OfflineEligible: false,
	}, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pinel", "after-inel", "k", 10, 10), outage, ""); ok {
		t.Fatal("Pass admitted offline after PassApplied=true, OfflineEligible=false answer")
	}

	// Coordinator rollback v3 -> v2: eligible v2 answer clears cached v3 Pass snapshot.
	h.v3Pass("prb", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	h.v2Prepaid("prb", "k-other", 10_000_000, false, v2Tiers(), 1_000_000)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("prb", "after-rb", "k", 10, 10), outage, ""); ok {
		t.Fatal("Pass admitted offline after Coordinator rolled back from v3 to v2")
	}

	// pass_not_entitled refusal when passEntitled cache is cleared.
	h.v3Pass("pnoent", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	s.notePassAdmit("pnoent", offlineTestModel, false)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pnoent", "noent", "k", 10, 10), outage, ""); ok || s.offlineAdmit.outcomes["refused_pass_not_entitled"] != 1 {
		t.Fatalf("expected refused_pass_not_entitled, got ok=%v outcomes=%v", ok, s.offlineAdmit.outcomes)
	}

	// Shared live+offline slot limit: an already-streaming online Pass request (passSlots.track) consumes one slot.
	h.v3Pass("plive", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	relLive := s.passSlots.track("plive")
	rOff, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("plive", "off-1", "k", 10, 10), outage, "")
	if !ok {
		t.Fatalf("expected 2nd slot (offline) to succeed alongside 1 online stream: %v", s.offlineAdmit.outcomes)
	}
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("plive", "off-2", "k", 10, 10), outage, ""); ok {
		t.Fatal("3rd concurrent Pass stream (1 online + 2 offline) exceeded max_concurrent_slots=2")
	}
	relLive()
	rOff.offlinePassSlotRelease()
	if s.passSlots.inFlight("plive") != 0 {
		t.Fatalf("expected 0 active slots after releasing online+offline streams, got %d", s.passSlots.inFlight("plive"))
	}

	// Flapping Coordinator: a live Pass answer sent before an offline Pass hold sealed keeps that seal deducted.
	h.v3Pass("pflap", "k", 1_000, 250_000, 5_000, 2, 30, "pass")
	flapR1, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pflap", "flap-1", "k", 800, 400), outage, "") // 600 units
	if !ok {
		t.Fatalf("flap-1 failed: %v", s.offlineAdmit.outcomes)
	}
	flapR1.offlinePassSlotRelease()
	liveReq := offlineAdmitReq("pflap", "flap-live", "k", 1, 1)
	mark := s.offlineAdmit.sealMark(liveReq.AccountID, liveReq.KeyID)
	h.advance(6 * time.Minute)
	if _, err := s.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	s.notePassAdmit("pflap", offlineTestModel, true)
	s.observeRoutedAdmitForOfflineSince(liveReq, routedBillingAdmitResponse{
		HoldID: liveReq.HoldID, AccountID: "pflap", Funding: "prepaid", NormalizedModel: offlineTestModel,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		PassApplied: true, PassTier: "pass", PassRPM: 30,
		OfflineEligible: true, OfflineAdmitVersion: 3, LateAdmitMaxCredits: 1_000_000, LongContextPrefillTiers: v2Tiers(),
		PassOfflineUnits: 1_000, PassInputWeightPPM: 250_000, PassCachedWeightPPM: 5_000, PassMaxConcurrentSlots: 2,
	}, nil, &mark)
	overBefore := s.offlineAdmit.outcomes["refused_over_fair_use"]
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pflap", "flap-2", "k", 400, 400), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_fair_use"] != overBefore+1 {
		t.Fatalf("in-flight live Pass answer forgot 600-unit hold sealed during its flight: %v", s.offlineAdmit.outcomes)
	}
	flapR3, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("pflap", "flap-3", "k", 400, 300), outage, "") // 400 units == remaining
	if !ok {
		t.Fatalf("exact remaining 400 units after sealedPass deduction should succeed: %v", s.offlineAdmit.outcomes)
	}
	flapR3.offlinePassSlotRelease()

	// EHBP must refuse offline Pass.
	h.v3Pass("pehbp", "k", 10_000, 250_000, 5_000, 2, 30, "pass")
	ehbpReq := offlineAdmitReq("pehbp", "e1", "k", 10, 10)
	ehbpReq.offlineNoPass = true
	if _, ok := s.tryRoutedOfflineAdmit(ehbpReq, outage, ""); ok {
		t.Fatal("Pass admitted offline on EHBP")
	}
	if s.passSlots.inFlight("pehbp") != 0 || s.offlineAdmit.accountUnits("pehbp", routedOfflineClassPass) != 0 {
		t.Fatalf("EHBP refusal leaked slot or units: slots=%d units=%d", s.passSlots.inFlight("pehbp"), s.offlineAdmit.accountUnits("pehbp", routedOfflineClassPass))
	}
}

func TestPassOfflineAdmitUnitsSlotsAndSimulated3MinOutage(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv

	// Snapshot: 1000 units left, 250_000 input weight PPM (ceil(prompt/4) + output), max 2 concurrent slots.
	h.v3Pass("p3m", "k", 1_000, 250_000, 5_000, 2, 30, "pass")

	// Request 1 at t=0: worst-case = ceil(800/4)+200 = 400 units -> admitted, holds slot 1.
	r1, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "outage-1", "k", 800, 200), outage, "")
	if !ok || !r1.PassApplied || r1.PassTier != "pass" || r1.PassRPM != 30 || r1.BoundCredits != 0 || !r1.Offline || r1.offlinePassSlotRelease == nil {
		t.Fatalf("request 1 failed: %+v ok=%v %v", r1, ok, s.offlineAdmit.outcomes)
	}
	rec, body := lateBodyOf(t, h, r1.HoldID)
	if rec.RoutedOfflineClass != routedOfflineClassPass || rec.RoutedOfflineUnits != 400 || rec.RoutedBoundCredits != 0 ||
		body.OfflineClass != routedOfflineClassPass || body.OfflineBoundCredits != 0 {
		t.Fatalf("unexpected journal/body: rec=%+v body=%+v", rec, body)
	}

	// Request 2 at t=60s: worst-case = ceil(400/4)+200 = 300 units -> admitted, holds slot 2.
	h.advance(60 * time.Second)
	r2, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "outage-2", "k", 400, 200), outage, "")
	if !ok || r2.offlinePassSlotRelease == nil {
		t.Fatalf("request 2 failed: %+v ok=%v %v", r2, ok, s.offlineAdmit.outcomes)
	}

	// Request 3 while both slots are occupied -> refused pass_slots_busy without writing journal record or spending units.
	beforeUnsealed := len(h.unsealed(t))
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "outage-busy", "k", 10, 10), outage, ""); ok || s.offlineAdmit.outcomes["refused_pass_slots_busy"] != 1 {
		t.Fatalf("3rd concurrent request should hit pass_slots_busy: %v", s.offlineAdmit.outcomes)
	}
	if len(h.unsealed(t)) != beforeUnsealed || s.offlineAdmit.accountUnits("p3m", routedOfflineClassPass) != 700 {
		t.Fatalf("slot-busy refusal polluted journal or units: records=%d units=%d", len(h.unsealed(t)), s.offlineAdmit.accountUnits("p3m", routedOfflineClassPass))
	}

	// Release slot 1 and simulate 120s more (total 3-minute Coordinator outage).
	r1.offlinePassSlotRelease()
	h.advance(120 * time.Second)

	// Request 4 (301 units > 300 remaining) -> refused over_fair_use.
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "outage-over", "k", 4, 300), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_fair_use"] != 1 {
		t.Fatalf("request over nearest-cap remainder should fail: %v", s.offlineAdmit.outcomes)
	}

	// Request 5 (exactly 300 units) -> admitted!
	r5, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "outage-5", "k", 400, 200), outage, "")
	if !ok || r5.offlinePassSlotRelease == nil {
		t.Fatalf("exact-remainder request refused: %v", s.offlineAdmit.outcomes)
	}
	r2.offlinePassSlotRelease()
	r5.offlinePassSlotRelease()
	if s.passSlots.inFlight("p3m") != 0 {
		t.Fatalf("expected 0 active Pass slots after release, got %d", s.passSlots.inFlight("p3m"))
	}

	// Check prometheus gauge exposes pass class units.
	if m := s.routedOfflinePrometheus(); !strings.Contains(m, `gateway_routed_offline_class_units{class="pass"} 1000`) {
		t.Fatalf("missing pass gauge in metrics:\n%s", m)
	}

	// Coordinator comes back after 3-minute outage: replay books all 3 requests exactly once and clears exposure.
	h.advance(6 * time.Minute)
	sum, err := s.RecoverSettlementJournal(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if sum.OfflineSettled != 3 || sum.OfflinePending != 0 {
		t.Fatalf("unexpected recovery summary: %+v", sum)
	}
	coord.mu.Lock()
	lateCount := len(coord.lateAdmits)
	closeCount := len(coord.closes)
	for i, la := range coord.lateAdmits {
		if la.OfflineClass != routedOfflineClassPass || la.OfflineBoundCredits != 0 {
			t.Fatalf("lateAdmit[%d] wrong class/bound: %+v", i, la)
		}
	}
	coord.mu.Unlock()
	if lateCount != 3 || closeCount != 3 {
		t.Fatalf("expected 3 late admits and 3 closes, got late=%d close=%d", lateCount, closeCount)
	}
	if got := s.offlineAdmit.accountUnits("p3m", routedOfflineClassPass); got != 0 {
		t.Fatalf("expected 0 unsealed pass units after recovery, got %d", got)
	}

	// Re-running recovery does not replay or double-book.
	if _, err := s.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, lates, closes := coord.counts(); lates != 3 || closes != 3 {
		t.Fatalf("recovery double-replayed: late=%d close=%d", lates, closes)
	}

	// Sealed Pass holds keep spending their snapshot until a fresh live answer arrives.
	h.srv.cfg.RouterBackend.OfflineAdmit.SnapshotMaxAgeSeconds = 3600
	h.srv.notePassAdmit("p3m", offlineTestModel, true)
	overBefore := s.offlineAdmit.outcomes["refused_over_fair_use"]
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("p3m", "after-seal", "k", 10, 10), outage, ""); ok || s.offlineAdmit.outcomes["refused_over_fair_use"] != overBefore+1 {
		t.Fatalf("sealed Pass holds forgot their snapshot spend: %v", s.offlineAdmit.outcomes)
	}

	// Check journal rebuild counts unsealed Pass holds across Gateway restart.
	h.v3Pass("preb", "k", 1_000, 250_000, 5_000, 2, 30, "pass")
	for i := 0; i < 2; i++ {
		resp, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("preb", "reb-"+strconv.Itoa(i), "k", 400, 200), outage, "")
		if !ok {
			t.Fatalf("rebuild seed %d failed: %v", i, s.offlineAdmit.outcomes)
		}
		resp.offlinePassSlotRelease()
	}
	dir := h.jnl.Dir()
	_ = h.jnl.Close()
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 503, errorBody("routed_billing_unavailable") })
	h2 := newOfflineHarness(t, coord, "", dir, true)
	h2.startup(t)
	if got := h2.srv.offlineAdmit.accountUnits("preb", routedOfflineClassPass); got != 600 {
		t.Fatalf("rebuilt Pass units = %d, want 600", got)
	}
	// Verify late-admit JSON body still preserved.
	var sawPass int
	for _, r := range h2.unsealed(t) {
		if r.Effect == journal.EffectRoutedOfflineAdmit && r.RoutedOfflineClass == routedOfflineClassPass {
			var b routedLateAdmitRequest
			if err := json.Unmarshal(r.RoutedLateAdmitBody, &b); err == nil && b.OfflineClass == routedOfflineClassPass && b.OfflineBoundCredits == 0 {
				sawPass++
			}
		}
	}
	if sawPass != 2 {
		t.Fatalf("expected 2 unsealed pass records after restart, got %d", sawPass)
	}
}
