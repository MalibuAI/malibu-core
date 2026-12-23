package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	prom "github.com/prometheus/client_golang/prometheus"
)

func TestMoneyDBSizeAndAllowanceTotalsMetrics(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "coordinator.db")
	if err := os.WriteFile(db, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := prom.NewRegistry()
	registerMoneyDBSizeMetrics(reg, db)
	registerAllowanceDayTotalsMetrics(reg)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		m := mf.GetMetric()[0]
		if g := m.GetGauge(); g != nil {
			got[mf.GetName()] = g.GetValue()
		} else if c := m.GetCounter(); c != nil {
			got[mf.GetName()] = c.GetValue()
		}
	}
	if got["coordinator_money_db_size_bytes"] != 4096 {
		t.Fatalf("db size = %v", got["coordinator_money_db_size_bytes"])
	}
	if v, ok := got["coordinator_money_db_wal_size_bytes"]; !ok || v != 0 {
		t.Fatalf("missing WAL must read 0, got %v ok=%v", v, ok)
	}
	want := float64(billing.AllowanceDayTotalsCounters().Hits)
	if got["coordinator_allowance_day_totals_hits_total"] != want {
		t.Fatalf("hits = %v want %v", got["coordinator_allowance_day_totals_hits_total"], want)
	}
	if len(mfs) != 6 {
		t.Fatalf("gathered %d metric families, want 6", len(mfs))
	}
}
