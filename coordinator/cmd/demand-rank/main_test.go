package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/demand"
)

func TestDemandRankCLIProducesFeedAndState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	models := map[string]demand.ModelSpec{
		"zai-org/glm-5.3-flash": {
			Recommendable:      true,
			MinProviderTarget:  10,
			ReadyProviderCount: 2,
		},
	}
	events := make([]demand.SignalEvent, 0, 7)
	for i := 0; i < 7; i++ {
		events = append(events, demand.SignalEvent{
			RequestID:              fmt.Sprintf("req-%d", i),
			Timestamp:              now.Add(-time.Minute),
			BuyerHash:              fmt.Sprintf("buyer-%d", i),
			OwnerClusterID:         fmt.Sprintf("owner-%d", i),
			ProviderOwnerClusterID: "provider-owner-1",
			TrafficClass:           "paid",
			RequestedModel:         "zai-org/glm-5.3-flash",
			TerminalResult:         "success",
			Settled:                true,
			SettledUSD:             10.0,
		})
	}

	modelsPath := filepath.Join(dir, "models.json")
	eventsPath := filepath.Join(dir, "events.json")
	outFeedPath := filepath.Join(dir, "demand-rank.json")
	outStatePath := filepath.Join(dir, "state.json")

	mb, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	eb, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, mb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(eventsPath, eb, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{
		"--models", modelsPath,
		"--events", eventsPath,
		"--out", outFeedPath,
		"--out-state", outStatePath,
		"--now", now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("run: %v", err)
	}

	feedBytes, err := os.ReadFile(outFeedPath)
	if err != nil {
		t.Fatalf("read out feed: %v", err)
	}
	var feed demand.Feed
	if err := json.Unmarshal(feedBytes, &feed); err != nil {
		t.Fatalf("unmarshal feed: %v", err)
	}
	row := feed.Rows["zai-org/glm-5.3-flash"]
	if row.DemandWeight != 1.0 || row.Rank == nil || *row.Rank != 1 {
		t.Fatalf("unexpected row: %+v", row)
	}

	// Second run using prev-state
	outFeed2 := filepath.Join(dir, "demand-rank-2.json")
	if err := run([]string{
		"--models", modelsPath,
		"--events", eventsPath,
		"--prev-state", outStatePath,
		"--out", outFeed2,
		"--now", now.Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	feed2Bytes, err := os.ReadFile(outFeed2)
	if err != nil {
		t.Fatalf("read out feed 2: %v", err)
	}
	var feed2 demand.Feed
	if err := json.Unmarshal(feed2Bytes, &feed2); err != nil {
		t.Fatalf("unmarshal feed 2: %v", err)
	}
	if feed2.Sequence == nil || *feed2.Sequence != 2 {
		t.Fatalf("feed2.Sequence=%v, want 2", feed2.Sequence)
	}
	if feed2.Rows["zai-org/glm-5.3-flash"].DemandWeight != 1.0 {
		t.Fatalf("feed2 weight=%v, want 1.0", feed2.Rows["zai-org/glm-5.3-flash"].DemandWeight)
	}
}
