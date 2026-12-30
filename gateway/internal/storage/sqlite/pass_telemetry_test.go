package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPassClientTelemetryExplainQueryPlans(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, q, want string
		args          []any
	}{
		{"acct_window", `EXPLAIN QUERY PLAN SELECT subnet_hash FROM pass_client_telemetry WHERE account_id = ? AND ts_ms >= ? AND ts_ms <= ? ORDER BY ts_ms DESC LIMIT ?`, "idx_pass_client_telemetry_acct_ts", []any{"a", 1, 2, 200}},
		{"subnet_peers", `EXPLAIN QUERY PLAN SELECT DISTINCT account_id FROM pass_client_telemetry WHERE subnet_hash = ? AND ts_ms >= ? AND ts_ms <= ? AND account_id <> ? LIMIT ?`, "idx_pass_client_telemetry_subnet_ts", []any{"s", 1, 2, "a", 10}},
		{"window_accts", `EXPLAIN QUERY PLAN SELECT DISTINCT account_id FROM pass_client_telemetry WHERE ts_ms >= ? AND ts_ms <= ? ORDER BY account_id LIMIT ?`, "idx_pass_client_telemetry_ts", []any{1, 2, 500}},
		{"chunked_prune", `EXPLAIN QUERY PLAN DELETE FROM pass_client_telemetry WHERE id IN (SELECT id FROM pass_client_telemetry WHERE ts_ms < ? ORDER BY ts_ms ASC LIMIT ?)`, "idx_pass_client_telemetry_ts", []any{1, 500}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.db.QueryContext(ctx, tc.q, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var b strings.Builder
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				b.WriteString(detail + "\n")
			}
			if plan := b.String(); !strings.Contains(plan, tc.want) || strings.Contains(plan, "SCAN pass_client_telemetry") {
				t.Fatalf("bad plan (want %s):\n%s", tc.want, plan)
			}
		})
	}
}

func TestPassClientTelemetrySignalsAndRetentionPrune(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, r := range []storage.PassClientTelemetryRow{
		{AccountID: "old", TimestampMs: now.Add(-50 * time.Hour).UnixMilli(), SubnetHash: "s0"},
		{AccountID: "keep", TimestampMs: now.Add(-30 * time.Hour).UnixMilli(), SubnetHash: "s1"},
		{AccountID: "a", TimestampMs: now.Add(-10 * time.Minute).UnixMilli(), SubnetHash: "sh", ASN: "13335", UAFamily: "cursor", HasToolLoop: true, CacheRatioBps: 8000, PromptTokens: 1000},
		{AccountID: "a", TimestampMs: now.Add(-8 * time.Minute).UnixMilli(), SubnetHash: "sh", ASN: "13335", UAFamily: "cursor", HasToolLoop: true, CacheRatioBps: 8500, PromptTokens: 1600},
		{AccountID: "b", TimestampMs: now.Add(-5 * time.Minute).UnixMilli(), SubnetHash: "sh", ASN: "15169", UAFamily: "curl", SessionMissing: true, PromptTokens: 500},
	} {
		if err := store.RecordPassClientTelemetry(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// Seed 205 rows for acct_desc: newest rows must be included (DESC LIMIT 200).
	for i := 0; i < 205; i++ {
		sh := "clean"
		if i == 204 {
			sh = "rotated"
		}
		if err := store.RecordPassClientTelemetry(ctx, storage.PassClientTelemetryRow{
			AccountID: "c_desc", TimestampMs: now.Add(-time.Duration(210-i) * time.Second).UnixMilli(), SubnetHash: sh,
		}); err != nil {
			t.Fatal(err)
		}
	}
	sigs, err := store.QueryPassTelemetryWindow(ctx, now.Add(-time.Hour).UnixMilli(), now.UnixMilli(), 100)
	if err != nil || len(sigs) != 3 {
		t.Fatalf("expected 3 accounts, got %d err=%v", len(sigs), err)
	}
	for _, s := range sigs {
		if s.AccountID == "a" && (s.RequestCount != 2 || s.SharedSubnetPeers != 1 || s.ToolLoopCount != 2 || s.MonotonicGrowthRatio != 1.0) {
			t.Fatalf("unexpected signals for a: %+v", s)
		}
		if s.AccountID == "c_desc" && (s.RequestCount != 200 || s.DistinctSubnets != 2) {
			t.Fatalf("expected newest 200 rows including rotated subnet, got %+v", s)
		}
	}
	if deleted, err := store.PrunePassClientTelemetryRetention(ctx, 48, now); err != nil || deleted != 1 {
		t.Fatalf("expected 1 pruned row, got %d err=%v", deleted, err)
	}
	if got := fmt.Sprintf("%d,%d", config.ClampPassTelemetryRetentionHours(4), config.ClampPassTelemetryRetentionHours(200)); got != "24,72" {
		t.Fatalf("retention clamp failed: %s", got)
	}
}
