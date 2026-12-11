package demand

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"
)

func testBaseTime() time.Time {
	return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
}

func testModels() map[string]ModelSpec {
	return map[string]ModelSpec{
		"zai-org/glm-5.3-flash": {
			Recommendable:      true,
			MinProviderTarget:  10,
			ReadyProviderCount: 2, // 80% deficit -> 1.8
		},
		"qwen/qwen3.5-27b": {
			Recommendable:      true,
			MinProviderTarget:  5,
			ReadyProviderCount: 5, // at target -> 1.0
		},
		"meta-llama/llama-3.2-3b-instruct": {
			Recommendable:      true,
			MinProviderTarget:  5,
			ReadyProviderCount: 10, // 2x surplus -> 0.5
		},
		"experimental/unlisted-model": {
			Recommendable:      false,
			MinProviderTarget:  2,
			ReadyProviderCount: 0,
		},
	}
}

func makePaidEvents(now time.Time, model string, numBuyers int, usdEach float64, prefix string) []SignalEvent {
	out := make([]SignalEvent, 0, numBuyers)
	for i := 0; i < numBuyers; i++ {
		out = append(out, SignalEvent{
			RequestID:              fmt.Sprintf("%s-%s-%d", prefix, model, i),
			Timestamp:              now.Add(-time.Duration(i+1) * time.Minute),
			BuyerHash:              fmt.Sprintf("buyer-%s-%d", prefix, i),
			OwnerClusterID:         fmt.Sprintf("owner-%s-%d", prefix, i),
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         model,
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             usdEach,
		})
	}
	return out
}

func TestParamsValidate(t *testing.T) {
	t.Parallel()
	if err := DefaultParams().Validate(); err != nil {
		t.Fatalf("DefaultParams().Validate(): %v", err)
	}
	badCases := []struct {
		name   string
		mutate func(*Params)
	}{
		{"zero window", func(p *Params) { p.WindowDuration = 0 }},
		{"too large window", func(p *Params) { p.WindowDuration = 31 * 24 * time.Hour }},
		{"k below 7", func(p *Params) { p.KAnonymityMin = 6 }},
		{"zero min spend", func(p *Params) { p.MinPrincipalSpendUSD = 0 }},
		{"nan min spend", func(p *Params) { p.MinPrincipalSpendUSD = math.NaN() }},
		{"share > 0.15", func(p *Params) { p.MaxPrincipalShare = 0.16 }},
		{"zero share", func(p *Params) { p.MaxPrincipalShare = 0 }},
		{"zero ema", func(p *Params) { p.EMAHalfLifeHours = 0 }},
		{"step delta > 1", func(p *Params) { p.MaxWeightStepDelta = 1.1 }},
		{"mult delta > 1.5", func(p *Params) { p.MaxMultiplierStepDelta = 1.6 }},
		{"dwell > 720", func(p *Params) { p.MinDwellHours = 721 }},
		{"deadband > 0.5", func(p *Params) { p.HysteresisDeadband = 0.6 }},
		{"zero ttl", func(p *Params) { p.FeedTTL = 0 }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultParams()
			tc.mutate(&p)
			if err := p.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestAggregateRealDemandAndSupplyDeficitAcrossTiers(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	var events []SignalEvent
	// Top demand model with supply deficit (2/10 ready -> 1.8x)
	events = append(events, makePaidEvents(now, "zai-org/glm-5.3-flash", 10, 10.0, "glm")...)
	// Mid demand model at supply target (5/5 ready -> 1.0x)
	events = append(events, makePaidEvents(now, "qwen/qwen3.5-27b", 10, 5.0, "qwen")...)
	// Low demand model with 2x supply surplus (10/5 ready -> 0.5x)
	events = append(events, makePaidEvents(now, "meta-llama/llama-3.2-3b-instruct", 10, 2.0, "llama")...)
	// Non-recommendable model with heavy k-anonymous paid demand must remain 0 / null / 1.0
	events = append(events, makePaidEvents(now, "experimental/unlisted-model", 10, 50.0, "exp")...)

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if res.AcceptedEvents != 40 {
		t.Fatalf("AcceptedEvents=%d, want 40", res.AcceptedEvents)
	}

	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	qwen := res.Feed.Rows["qwen/qwen3.5-27b"]
	llama := res.Feed.Rows["meta-llama/llama-3.2-3b-instruct"]
	exp := res.Feed.Rows["experimental/unlisted-model"]

	if glm.DemandWeight != 1.0 || *glm.Rank != 1 {
		t.Fatalf("glm weight=%v rank=%v, want 1.0 rank 1", glm.DemandWeight, glm.Rank)
	}
	if *glm.SupplyDeficitMultiplier != 1.8 {
		t.Fatalf("glm supply_deficit_multiplier=%v, want 1.8", *glm.SupplyDeficitMultiplier)
	}
	if qwen.DemandWeight != 0.5 || *qwen.Rank != 2 {
		t.Fatalf("qwen weight=%v rank=%v, want 0.5 rank 2", qwen.DemandWeight, qwen.Rank)
	}
	if *qwen.SupplyDeficitMultiplier != 1.0 {
		t.Fatalf("qwen supply_deficit_multiplier=%v, want 1.0", *qwen.SupplyDeficitMultiplier)
	}
	if llama.DemandWeight != 0.2 || *llama.Rank != 3 {
		t.Fatalf("llama weight=%v rank=%v, want 0.2 rank 3", llama.DemandWeight, llama.Rank)
	}
	if *llama.SupplyDeficitMultiplier != 0.5 {
		t.Fatalf("llama supply_deficit_multiplier=%v, want 0.5", *llama.SupplyDeficitMultiplier)
	}
	if exp.DemandWeight != 0.0 || exp.Rank != nil || *exp.SupplyDeficitMultiplier != 1.0 {
		t.Fatalf("unlisted model should be 0/null/1.0, got %+v", exp)
	}
}

func TestAdversarialFreeDemoAndNoProviderSpamCannotHijack(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	// Real paid baseline for qwen
	events := makePaidEvents(now, "qwen/qwen3.5-27b", 8, 5.0, "real")

	// Adversarial flood targeting meta-llama: 1000 free, 1000 demo, 1000 no_provider 503, 1000 unsettled, 1000 self-test
	for i := 0; i < 1000; i++ {
		events = append(events,
			SignalEvent{
				RequestID:      fmt.Sprintf("free-%d", i),
				Timestamp:      now.Add(-time.Minute),
				BuyerHash:      fmt.Sprintf("free-buyer-%d", i),
				TrafficClass:   "free",
				RequestedModel: "meta-llama/llama-3.2-3b-instruct",
				TerminalResult: "success",
				Settled:        true,
				SettledUSD:     100.0,
			},
			SignalEvent{
				RequestID:      fmt.Sprintf("demo-%d", i),
				Timestamp:      now.Add(-time.Minute),
				BuyerHash:      fmt.Sprintf("demo-buyer-%d", i),
				TrafficClass:   "demo",
				RequestedModel: "meta-llama/llama-3.2-3b-instruct",
				TerminalResult: "success",
				Settled:        true,
				SettledUSD:     100.0,
			},
			SignalEvent{
				RequestID:      fmt.Sprintf("503-%d", i),
				Timestamp:      now.Add(-time.Minute),
				BuyerHash:      fmt.Sprintf("spam-buyer-%d", i),
				TrafficClass:   "paid",
				RequestedModel: "meta-llama/llama-3.2-3b-instruct",
				TerminalResult: "failure",
				FailureReason:  "no_provider",
				Settled:        false,
				SettledUSD:     100.0,
			},
			SignalEvent{
				RequestID:      fmt.Sprintf("unsettled-%d", i),
				Timestamp:      now.Add(-time.Minute),
				BuyerHash:      fmt.Sprintf("unsettled-buyer-%d", i),
				TrafficClass:   "paid",
				RequestedModel: "meta-llama/llama-3.2-3b-instruct",
				TerminalResult: "success",
				Settled:        false,
				SettledUSD:     100.0,
			},
			SignalEvent{
				RequestID:      fmt.Sprintf("selftest-%d", i),
				Timestamp:      now.Add(-time.Minute),
				BuyerHash:      fmt.Sprintf("op-buyer-%d", i),
				TrafficClass:   "paid",
				RequestedModel: "meta-llama/llama-3.2-3b-instruct",
				TerminalResult: "success",
				Settled:        true,
				SettledUSD:     100.0,
				OwnerSelfTest:  true,
			},
		)
	}

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if res.AcceptedEvents != 8 {
		t.Fatalf("AcceptedEvents=%d, want 8", res.AcceptedEvents)
	}
	if res.RejectedFreeOrDemo != 2000 {
		t.Fatalf("RejectedFreeOrDemo=%d, want 2000", res.RejectedFreeOrDemo)
	}
	if res.RejectedFailure != 1000 {
		t.Fatalf("RejectedFailure=%d, want 1000", res.RejectedFailure)
	}
	if res.RejectedUnsettled != 1000 {
		t.Fatalf("RejectedUnsettled=%d, want 1000", res.RejectedUnsettled)
	}
	if res.RejectedSelfTest != 1000 {
		t.Fatalf("RejectedSelfTest=%d, want 1000", res.RejectedSelfTest)
	}

	llama := res.Feed.Rows["meta-llama/llama-3.2-3b-instruct"]
	if llama.DemandWeight > ColdStartFloor || llama.Rank != nil || *llama.SupplyDeficitMultiplier > 1.0 {
		t.Fatalf("adversarial flood lifted meta-llama: %+v", llama)
	}
	qwen := res.Feed.Rows["qwen/qwen3.5-27b"]
	if qwen.DemandWeight != 1.0 || qwen.Rank == nil || *qwen.Rank != 1 {
		t.Fatalf("qwen should remain rank 1, got %+v", qwen)
	}
}

func TestAdversarialSingleBuyerWhaleSpikeCapped(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	// Genuine broad demand on qwen: 10 buyers spending $10 each ($100 total).
	events := makePaidEvents(now, "qwen/qwen3.5-27b", 10, 10.0, "broad")

	// Whale attack on glm: 9 tiny buyers spending $0.50 each ($4.50) + 1 whale spending $500,000.
	// With MaxPrincipalShare=0.15, whale is capped to (0.15/0.85)*4.50 = $0.794, total = $5.294.
	events = append(events, makePaidEvents(now, "zai-org/glm-5.3-flash", 9, 0.50, "minnow")...)
	events = append(events, SignalEvent{
		RequestID:              "whale-1",
		Timestamp:              now.Add(-time.Minute),
		BuyerHash:              "whale-buyer",
		OwnerClusterID:         "whale-owner",
		ProviderOwnerClusterID: "provider-owner-1",
		TrafficClass:           "paid",
		RequestedModel:         "zai-org/glm-5.3-flash",
		TerminalResult:         "success",
		Settled:                true,
		SettledUSD:             500000.0,
	})

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}

	qwen := res.Feed.Rows["qwen/qwen3.5-27b"]
	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	if *qwen.Rank != 1 || *glm.Rank != 2 {
		t.Fatalf("whale spike hijacked rank 1: qwen=%+v glm=%+v", qwen, glm)
	}
	if glm.DemandWeight >= 0.10 {
		t.Fatalf("whale-capped glm weight=%v should be small (<0.10) vs $100 broad qwen", glm.DemandWeight)
	}
}

func TestAdversarialWashTradingSelfDealingAndSybilClusterRejected(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	// Real demand on qwen
	events := makePaidEvents(now, "qwen/qwen3.5-27b", 7, 10.0, "real")

	// Attack 1: Prepaid wash-trading where buyer's OwnerClusterID == ProviderOwnerClusterID
	for i := 0; i < 20; i++ {
		events = append(events, SignalEvent{
			RequestID:              fmt.Sprintf("wash-%d", i),
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              fmt.Sprintf("wash-buyer-%d", i),
			OwnerClusterID:         "sybil-ring-A",
			ProviderOwnerClusterID: "sybil-ring-A",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             500.0,
		})
	}

	// Attack 2: 20 different BuyerHash accounts all belonging to one OwnerClusterID ("sybil-ring-B")
	// hitting a different provider. They must collapse into 1 principal, failing KAnonymityMin=5.
	for i := 0; i < 20; i++ {
		events = append(events, SignalEvent{
			RequestID:              fmt.Sprintf("sybil-%d", i),
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              fmt.Sprintf("sybil-acct-%d", i),
			OwnerClusterID:         "sybil-ring-B",
			ProviderOwnerClusterID: "innocent-provider",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             500.0,
		})
	}

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if res.RejectedSelfDealing != 20 {
		t.Fatalf("RejectedSelfDealing=%d, want 20", res.RejectedSelfDealing)
	}

	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	if glm.DemandWeight > ColdStartFloor || glm.Rank != nil || *glm.SupplyDeficitMultiplier > 1.0 {
		t.Fatalf("sybil/wash-trading lifted glm above cold_start_floor: %+v", glm)
	}
}

func TestAdversarialDuplicateRequestIDAndOutOfWindow(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	events := makePaidEvents(now, "qwen/qwen3.5-27b", 7, 10.0, "real")
	// Replay the exact same RequestID 100 times for glm
	for i := 0; i < 100; i++ {
		events = append(events, SignalEvent{
			RequestID:              "dup-req-1",
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              "buyer-dup-0",
			OwnerClusterID:         "owner-dup-0",
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             1000.0,
		})
	}
	// Expired and future events
	events = append(events,
		SignalEvent{
			RequestID:      "expired-1",
			Timestamp:      now.Add(-params.WindowDuration - time.Second),
			BuyerHash:      "old-buyer",
			TrafficClass:   "paid",
			RequestedModel: "zai-org/glm-5.3-flash",
			TerminalResult: "success",
			Settled:        true,
			SettledUSD:     100.0,
		},
		SignalEvent{
			RequestID:      "future-1",
			Timestamp:      now.Add(time.Minute),
			BuyerHash:      "future-buyer",
			TrafficClass:   "paid",
			RequestedModel: "zai-org/glm-5.3-flash",
			TerminalResult: "success",
			Settled:        true,
			SettledUSD:     100.0,
		},
	)

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if res.RejectedDuplicate != 99 {
		t.Fatalf("RejectedDuplicate=%d, want 99", res.RejectedDuplicate)
	}
	if res.RejectedOutOfWindow != 2 {
		t.Fatalf("RejectedOutOfWindow=%d, want 2", res.RejectedOutOfWindow)
	}
	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	if glm.Rank != nil || glm.DemandWeight > ColdStartFloor {
		t.Fatalf("replayed/out-of-window events lifted glm: %+v", glm)
	}
}

func TestAntiThrashSmoothingEMAAndStepDeltaAndDwellHysteresis(t *testing.T) {
	t.Parallel()
	t0 := testBaseTime()
	params := DefaultParams()
	params.MaxWeightStepDelta = 0.10
	params.MaxMultiplierStepDelta = 0.20
	params.MinDwellHours = 24
	params.HysteresisDeadband = 0.05
	models := testModels()

	// Refresh 1: glm is rank 1 (weight 1.0), qwen is rank 2 (weight 0.96).
	ev1 := append(
		makePaidEvents(t0, "zai-org/glm-5.3-flash", 7, 10.0, "r1-glm"),
		makePaidEvents(t0, "qwen/qwen3.5-27b", 7, 9.6, "r1-qwen")...,
	)
	res1, err := Aggregate(t0, params, models, ev1, nil)
	if err != nil {
		t.Fatalf("res1: %v", err)
	}
	if *res1.Feed.Rows["zai-org/glm-5.3-flash"].Rank != 1 || *res1.Feed.Rows["qwen/qwen3.5-27b"].Rank != 2 {
		t.Fatalf("unexpected initial ranks")
	}

	// Refresh 2 (6h later < 24h dwell): qwen slightly overtakes glm (10.0 vs 9.7),
	// within deadband (0.05). Hysteresis must hold glm at rank 1 and qwen at rank 2.
	t1 := t0.Add(6 * time.Hour)
	ev2 := append(
		makePaidEvents(t1, "zai-org/glm-5.3-flash", 7, 9.7, "r2-glm"),
		makePaidEvents(t1, "qwen/qwen3.5-27b", 7, 10.0, "r2-qwen")...,
	)
	res2, err := Aggregate(t1, params, models, ev2, &res1.NextState)
	if err != nil {
		t.Fatalf("res2: %v", err)
	}
	if *res2.Feed.Rows["zai-org/glm-5.3-flash"].Rank != 1 || *res2.Feed.Rows["qwen/qwen3.5-27b"].Rank != 2 {
		t.Fatalf("min_dwell_hours hysteresis failed to hold rank: glm=%d qwen=%d",
			*res2.Feed.Rows["zai-org/glm-5.3-flash"].Rank, *res2.Feed.Rows["qwen/qwen3.5-27b"].Rank)
	}

	// Verify step delta cap when demand collapses to 0 on llama (was 0.2 -> bounded by <= 0.10 drop).
	// Here qwen started at 0.96, llama had 0 -> stays <= 0.15.
	// Let's test explicit step delta on glm dropping to 0:
	t2 := t1.Add(30 * time.Hour) // past 24h dwell
	ev3 := makePaidEvents(t2, "qwen/qwen3.5-27b", 7, 10.0, "r3-qwen")
	res3, err := Aggregate(t2, params, models, ev3, &res2.NextState)
	if err != nil {
		t.Fatalf("res3: %v", err)
	}
	// glm lost k-anonymity so hard security invariant caps it at ColdStartFloor (0.15).
	if res3.Feed.Rows["zai-org/glm-5.3-flash"].DemandWeight > ColdStartFloor {
		t.Fatalf("sub-k model exceeded ColdStartFloor: %v", res3.Feed.Rows["zai-org/glm-5.3-flash"].DemandWeight)
	}
	// qwen is now rank 1, and its supply_deficit_multiplier step is bounded by MaxMultiplierStepDelta.
	if *res3.Feed.Rows["qwen/qwen3.5-27b"].Rank != 1 {
		t.Fatalf("expected qwen at rank 1 after glm lost k-anonymity, got %v", *res3.Feed.Rows["qwen/qwen3.5-27b"].Rank)
	}
	if math.Abs(*res3.Feed.Rows["qwen/qwen3.5-27b"].SupplyDeficitMultiplier-*res2.Feed.Rows["qwen/qwen3.5-27b"].SupplyDeficitMultiplier) > params.MaxMultiplierStepDelta+1e-6 {
		t.Fatalf("qwen multiplier step exceeded MaxMultiplierStepDelta")
	}

	// Test step delta bound directly on a model that stays k-anonymous while target jumps from 0.2 to 1.0.
	prev := PreviousState{
		GeneratedAt: t0,
		Sequence:    1,
		Rows: map[string]PreviousRowState{
			"zai-org/glm-5.3-flash": {
				DemandWeight:            0.20,
				SupplyDeficitMultiplier: 1.0,
			},
		},
	}
	evJump := makePaidEvents(t0.Add(72*time.Hour), "zai-org/glm-5.3-flash", 7, 10.0, "jump")
	resJump, err := Aggregate(t0.Add(72*time.Hour), params, models, evJump, &prev)
	if err != nil {
		t.Fatalf("resJump: %v", err)
	}
	glmJump := resJump.Feed.Rows["zai-org/glm-5.3-flash"]
	if glmJump.DemandWeight > 0.300001 {
		t.Fatalf("DemandWeight=%v exceeded MaxWeightStepDelta (0.20 + 0.10 = 0.30)", glmJump.DemandWeight)
	}
	if *glmJump.SupplyDeficitMultiplier > 1.200001 {
		t.Fatalf("SupplyDeficitMultiplier=%v exceeded MaxMultiplierStepDelta (1.0 + 0.20 = 1.20)", *glmJump.SupplyDeficitMultiplier)
	}
}

func TestDeterministicCanonicalJSONOutput(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	evA := append(
		makePaidEvents(now, "zai-org/glm-5.3-flash", 7, 10.0, "a"),
		makePaidEvents(now, "qwen/qwen3.5-27b", 7, 5.0, "b")...,
	)
	// Add multiple fractional events per principal to exercise float64 accumulation order.
	for i := 0; i < 7; i++ {
		for j, amt := range []float64{0.1, 0.2, 0.3, 1.1234567, 0.0000001} {
			evA = append(evA, SignalEvent{
				RequestID:              fmt.Sprintf("frac-%d-%d", i, j),
				Timestamp:              now.Add(-time.Minute),
				BuyerHash:              fmt.Sprintf("buyer-a-%d", i),
				OwnerClusterID:         fmt.Sprintf("owner-a-%d", i),
				ProviderOwnerClusterID: "provider-owner-1",
				TrafficClass:           "paid",
				RequestedModel:         "zai-org/glm-5.3-flash",
				TerminalResult:         "success",
				Settled:                true,
				SettledUSD:             amt,
			})
		}
	}
	// Add conflicting duplicate RequestIDs with differing SettledUSD: both must be rejected.
	evA = append(evA,
		SignalEvent{
			RequestID:              "conflict-dup-1",
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              "buyer-b-0",
			OwnerClusterID:         "owner-b-0",
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "qwen/qwen3.5-27b",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             99.0,
		},
		SignalEvent{
			RequestID:              "conflict-dup-1",
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              "buyer-b-0",
			OwnerClusterID:         "owner-b-0",
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "qwen/qwen3.5-27b",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             1.0,
		},
	)
	// Reverse order
	evB := make([]SignalEvent, len(evA))
	for i := range evA {
		evB[i] = evA[len(evA)-1-i]
	}

	resA, err := Aggregate(now, params, models, evA, nil)
	if err != nil {
		t.Fatalf("resA: %v", err)
	}
	resB, err := Aggregate(now, params, models, evB, nil)
	if err != nil {
		t.Fatalf("resB: %v", err)
	}

	if resA.RejectedConflictingDup != 2 || resB.RejectedConflictingDup != 2 {
		t.Fatalf("expected conflicting duplicates rejected: A=%d B=%d", resA.RejectedConflictingDup, resB.RejectedConflictingDup)
	}
	bytesA, err := resA.Feed.MarshalDeterministicJSON()
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON A: %v", err)
	}
	bytesB, err := resB.Feed.MarshalDeterministicJSON()
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON B: %v", err)
	}
	if !bytes.Equal(bytesA, bytesB) {
		t.Fatalf("non-deterministic output:\nA=%s\nB=%s", bytesA, bytesB)
	}

	// Verify round-trip JSON schema fields
	var decoded map[string]any
	if err := json.Unmarshal(bytesA, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["source"] != SourceID {
		t.Fatalf("source=%v, want %q", decoded["source"], SourceID)
	}
	if decoded["cold_start_floor"] != ColdStartFloor || decoded["diversification_band"] != DiversificationBand {
		t.Fatalf("unexpected floor/band in JSON: %v", decoded)
	}
}

func TestWhaleCapDoesNotCollapseOnDustPrincipal(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	// 7 equal $100 spenders on glm + 1 sub-cent dust spender ($0.000001) + 1 small qualifying spender ($0.10)
	// Must NOT collapse glm's $700 demand below qwen's $280.
	events := makePaidEvents(now, "zai-org/glm-5.3-flash", 7, 100.0, "glm-big")
	events = append(events,
		SignalEvent{
			RequestID:              "dust-subcent",
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              "dust-buyer-1",
			OwnerClusterID:         "dust-owner-1",
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             0.000001,
		},
		SignalEvent{
			RequestID:              "dust-qualifying",
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              "dust-buyer-2",
			OwnerClusterID:         "dust-owner-2",
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             0.10,
		},
	)
	events = append(events, makePaidEvents(now, "qwen/qwen3.5-27b", 7, 40.0, "qwen-mid")...)

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	qwen := res.Feed.Rows["qwen/qwen3.5-27b"]
	if glm.DemandWeight != 1.0 || *glm.Rank != 1 {
		t.Fatalf("dust principal collapsed glm: glm=%+v qwen=%+v", glm, qwen)
	}
	if qwen.DemandWeight < 0.35 || qwen.DemandWeight > 0.45 {
		t.Fatalf("unexpected qwen weight=%v (want ~0.40)", qwen.DemandWeight)
	}
}

func TestMissingOwnerAttributionRejected(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	var events []SignalEvent
	for i := 0; i < 10; i++ {
		events = append(events, SignalEvent{
			RequestID:      fmt.Sprintf("no-attr-%d", i),
			Timestamp:      now.Add(-time.Minute),
			BuyerHash:      fmt.Sprintf("buyer-%d", i),
			TrafficClass:   "paid",
			RequestedModel: "zai-org/glm-5.3-flash",
			TerminalResult: "success",
			Settled:        true,
			SettledUSD:     100.0,
		})
	}

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if res.AcceptedEvents != 0 || res.RejectedMissingAttribution != 10 {
		t.Fatalf("expected all 10 unattributed events rejected, got accepted=%d missing=%d",
			res.AcceptedEvents, res.RejectedMissingAttribution)
	}
	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	if glm.DemandWeight > ColdStartFloor || glm.Rank != nil || *glm.SupplyDeficitMultiplier > 1.0 {
		t.Fatalf("unattributed events lifted glm: %+v", glm)
	}
}

func TestWhaleCapStrictlyEnforcesMaxPrincipalShareWithFourWhalesAndDust(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	params := DefaultParams()
	models := testModels()

	// 4 large principals ($100 each) + 3 small qualifying principals ($0.10 each) on glm
	// vs 7 equal $10 principals ($70 total) on qwen.
	// Strict water-filling caps each of the 4 large principals to 15% of glm's capped total:
	// u = 0.30, cap = (0.15 / 0.40) * 0.30 = 0.1125, total = 0.75 (not $400.30).
	events := makePaidEvents(now, "zai-org/glm-5.3-flash", 4, 100.0, "glm-whale")
	events = append(events, makePaidEvents(now, "zai-org/glm-5.3-flash", 3, 0.10, "glm-small")...)
	events = append(events, makePaidEvents(now, "qwen/qwen3.5-27b", 7, 10.0, "qwen-broad")...)

	res, err := Aggregate(now, params, models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	qwen := res.Feed.Rows["qwen/qwen3.5-27b"]
	glm := res.Feed.Rows["zai-org/glm-5.3-flash"]
	if *qwen.Rank != 1 || qwen.DemandWeight != 1.0 {
		t.Fatalf("expected broad qwen at rank 1, got %+v", qwen)
	}
	if glm.DemandWeight > 0.02 {
		t.Fatalf("4-whale + 3-dust sybil cluster bypassed 15%% cap: glm.DemandWeight=%v", glm.DemandWeight)
	}
}

func TestNegativePreviousSequenceRejected(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	prev := &PreviousState{
		GeneratedAt: now.Add(-time.Hour),
		Sequence:    -1,
		Rows:        map[string]PreviousRowState{},
	}
	if _, err := Aggregate(now, DefaultParams(), testModels(), nil, prev); err == nil {
		t.Fatal("expected error for negative prev.Sequence")
	}
}

func TestThreeModelHysteresisOrderConsistency(t *testing.T) {
	t.Parallel()
	t0 := testBaseTime()
	params := DefaultParams()
	params.MinDwellHours = 24
	params.HysteresisDeadband = 0.05
	models := testModels()

	// Initial: glm=1, qwen=2, llama=3
	ev1 := append(makePaidEvents(t0, "zai-org/glm-5.3-flash", 7, 10.0, "h1-g"),
		makePaidEvents(t0, "qwen/qwen3.5-27b", 7, 9.8, "h1-q")...)
	ev1 = append(ev1, makePaidEvents(t0, "meta-llama/llama-3.2-3b-instruct", 7, 9.6, "h1-l")...)
	res1, err := Aggregate(t0, params, models, ev1, nil)
	if err != nil {
		t.Fatalf("res1: %v", err)
	}

	// 6h later (within 24h dwell): reverse weights slightly within deadband (llama > qwen > glm).
	// All three must retain their initial ranks (glm=1, qwen=2, llama=3).
	t1 := t0.Add(6 * time.Hour)
	ev2 := append(makePaidEvents(t1, "zai-org/glm-5.3-flash", 7, 9.6, "h2-g"),
		makePaidEvents(t1, "qwen/qwen3.5-27b", 7, 9.8, "h2-q")...)
	ev2 = append(ev2, makePaidEvents(t1, "meta-llama/llama-3.2-3b-instruct", 7, 10.0, "h2-l")...)
	res2, err := Aggregate(t1, params, models, ev2, &res1.NextState)
	if err != nil {
		t.Fatalf("res2: %v", err)
	}
	if *res2.Feed.Rows["zai-org/glm-5.3-flash"].Rank != 1 ||
		*res2.Feed.Rows["qwen/qwen3.5-27b"].Rank != 2 ||
		*res2.Feed.Rows["meta-llama/llama-3.2-3b-instruct"].Rank != 3 {
		t.Fatalf("3-model hysteresis failed: glm=%d qwen=%d llama=%d",
			*res2.Feed.Rows["zai-org/glm-5.3-flash"].Rank,
			*res2.Feed.Rows["qwen/qwen3.5-27b"].Rank,
			*res2.Feed.Rows["meta-llama/llama-3.2-3b-instruct"].Rank)
	}
}

func TestNonIncreasingTimestampRejected(t *testing.T) {
	t.Parallel()
	now := testBaseTime()
	prev := &PreviousState{
		GeneratedAt: now,
		Sequence:    1,
		Rows:        map[string]PreviousRowState{},
	}
	if _, err := Aggregate(now, DefaultParams(), testModels(), nil, prev); err == nil {
		t.Fatal("expected error when now == prev.GeneratedAt")
	}
	if _, err := Aggregate(now.Add(-time.Minute), DefaultParams(), testModels(), nil, prev); err == nil {
		t.Fatal("expected error when now < prev.GeneratedAt")
	}
}
