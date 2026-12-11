package demand_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/demand"
)

func TestFeedConformsToBuyerLoadAutotuneFeeds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	models := map[string]demand.ModelSpec{
		"zai-org/glm-5.3-flash": {
			Recommendable:      true,
			MinProviderTarget:  10,
			ReadyProviderCount: 2,
		},
		"qwen/qwen3.5-27b": {
			Recommendable:      true,
			MinProviderTarget:  5,
			ReadyProviderCount: 5,
		},
		"meta-llama/llama-3.2-3b-instruct": {
			Recommendable:      true,
			MinProviderTarget:  5,
			ReadyProviderCount: 1, // sub-k-anonymity lockout case
		},
		"experimental/unlisted-model": {
			Recommendable:      false,
			MinProviderTarget:  2,
			ReadyProviderCount: 0, // non-recommendable lockout case
		},
	}
	var events []demand.SignalEvent
	for i := 0; i < 8; i++ {
		events = append(events,
			demand.SignalEvent{
				RequestID:              fmt.Sprintf("glm-%d", i),
				Timestamp:              now.Add(-time.Minute),
				BuyerHash:              fmt.Sprintf("buyer-glm-%d", i),
				OwnerClusterID:         fmt.Sprintf("owner-glm-%d", i),
				ProviderOwnerClusterID: "provider-owner-1",
				TrafficClass:           "paid",
				RequestedModel:         "zai-org/glm-5.3-flash",
				TerminalResult:         "success",
				Settled:                true,
				SettledUSD:             10.0,
			},
			demand.SignalEvent{
				RequestID:              fmt.Sprintf("qwen-%d", i),
				Timestamp:              now.Add(-time.Minute),
				BuyerHash:              fmt.Sprintf("buyer-qwen-%d", i),
				OwnerClusterID:         fmt.Sprintf("owner-qwen-%d", i),
				ProviderOwnerClusterID: "provider-owner-1",
				TrafficClass:           "paid",
				RequestedModel:         "qwen/qwen3.5-27b",
				TerminalResult:         "success",
				Settled:                true,
				SettledUSD:             5.0,
			},
		)
	}
	// Sub-k-anonymity (only 2 buyers) and non-recommendable demand
	for i := 0; i < 2; i++ {
		events = append(events, demand.SignalEvent{
			RequestID:              fmt.Sprintf("llama-subk-%d", i),
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              fmt.Sprintf("buyer-llama-%d", i),
			OwnerClusterID:         fmt.Sprintf("owner-llama-%d", i),
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "meta-llama/llama-3.2-3b-instruct",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             50.0,
		})
	}
	for i := 0; i < 8; i++ {
		events = append(events, demand.SignalEvent{
			RequestID:              fmt.Sprintf("exp-%d", i),
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              fmt.Sprintf("buyer-exp-%d", i),
			OwnerClusterID:         fmt.Sprintf("owner-exp-%d", i),
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "experimental/unlisted-model",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             50.0,
		})
	}

	res, err := demand.Aggregate(now, demand.DefaultParams(), models, events, nil)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	demandRaw, err := res.Feed.MarshalDeterministicJSON()
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON: %v", err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	dir := t.TempDir()

	writeSigned := func(name string, payload []byte) (string, string) {
		p := filepath.Join(dir, name+".json")
		sp := filepath.Join(dir, name+".json.sig")
		if err := os.WriteFile(p, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(priv, payload)
		sidecar, err := json.Marshal(map[string]any{
			"alg":       "ed25519",
			"key_id":    "test-key",
			"signature": base64.StdEncoding.EncodeToString(sig),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sp, sidecar, 0o600); err != nil {
			t.Fatal(err)
		}
		return p, sp
	}

	demPath, demSig := writeSigned("demand-rank", demandRaw)
	staticCand, err := os.ReadFile(filepath.Join("..", "..", "..", "catalog", "static", "autotune-candidates.json"))
	if err != nil {
		t.Fatalf("read static autotune-candidates: %v", err)
	}
	var ac map[string]any
	if err := json.Unmarshal(staticCand, &ac); err != nil {
		t.Fatalf("unmarshal static autotune-candidates: %v", err)
	}
	ac["version"] = res.Feed.Version
	ac["generated_at"] = res.Feed.GeneratedAt
	candRaw, err := json.Marshal(ac)
	if err != nil {
		t.Fatal(err)
	}
	candPath, candSig := writeSigned("autotune-candidates", candRaw)

	staticRate, err := os.ReadFile(filepath.Join("..", "..", "..", "catalog", "static", "rate-card.json"))
	if err != nil {
		t.Fatalf("read static rate-card: %v", err)
	}
	var rc map[string]any
	if err := json.Unmarshal(staticRate, &rc); err != nil {
		t.Fatalf("unmarshal static rate-card: %v", err)
	}
	rc["generated_at"] = res.Feed.GeneratedAt
	rcUpdated, err := json.Marshal(rc)
	if err != nil {
		t.Fatal(err)
	}
	rcPath, rcSig := writeSigned("rate-card", rcUpdated)

	feeds, err := buyer.LoadAutotuneFeeds(config.AutotuneFeedsConfig{
		RateCardPath:              rcPath,
		RateCardSigPath:           rcSig,
		DemandRankPath:            demPath,
		DemandRankSigPath:         demSig,
		AutotuneCandidatesPath:    candPath,
		AutotuneCandidatesSigPath: candSig,
		PublicKeys: map[string]string{
			"test-key": base64.StdEncoding.EncodeToString(pub),
		},
	})
	if err != nil {
		t.Fatalf("buyer.LoadAutotuneFeeds rejected demand.Aggregate output: %v", err)
	}
	if feeds.DemandRankVerification.Version != res.Feed.Version {
		t.Fatalf("version=%q, want %q", feeds.DemandRankVerification.Version, res.Feed.Version)
	}

	// Negative control: prove LoadAutotuneFeeds reaches validateDemandRankFeed and
	// rejects an out-of-bounds supply_deficit_multiplier on demand-rank.json.
	var badFeed map[string]any
	if err := json.Unmarshal(demandRaw, &badFeed); err != nil {
		t.Fatal(err)
	}
	badRows := badFeed["rows"].(map[string]any)
	badRows["zai-org/glm-5.3-flash"].(map[string]any)["supply_deficit_multiplier"] = 2.5
	badRaw, err := json.Marshal(badFeed)
	if err != nil {
		t.Fatal(err)
	}
	badDemPath, badDemSig := writeSigned("demand-rank-bad", badRaw)
	if _, err := buyer.LoadAutotuneFeeds(config.AutotuneFeedsConfig{
		RateCardPath:              rcPath,
		RateCardSigPath:           rcSig,
		DemandRankPath:            badDemPath,
		DemandRankSigPath:         badDemSig,
		AutotuneCandidatesPath:    candPath,
		AutotuneCandidatesSigPath: candSig,
		PublicKeys: map[string]string{
			"test-key": base64.StdEncoding.EncodeToString(pub),
		},
	}); err == nil {
		t.Fatal("expected buyer.LoadAutotuneFeeds to reject out-of-bounds supply_deficit_multiplier=2.5")
	}
}
