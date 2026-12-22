package genesis

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

// openBillingSchemaDB opens the production billing schema with no
// sqlite_stat1, as production runs it.
func openBillingSchemaDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()
	if _, err := billing.NewStore(db); err != nil {
		t.Fatal(err)
	}
	var stats int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_stat1'`).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	if stats != 0 {
		t.Fatal("fixture must not carry sqlite_stat1; production plans run without it")
	}
	return db
}

// The per-provider runtime_source read runs for every provider on every
// leaderboard refresh. It must seek the partial index, not sort the
// provider's identity rows (one per served request) by id.
func TestIdentityRuntimeSourceQueryUsesPartialIndex(t *testing.T) {
	db := openBillingSchemaDB(t)
	rows, err := db.Query("EXPLAIN QUERY PLAN "+identityRuntimeSourceSQL, "provider-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(plan, "\n")
	if !strings.Contains(got, "SEARCH ledger_provider_identity_snapshots USING INDEX idx_lpis_provider_runtime_source (provider_id=?)") {
		t.Fatalf("runtime_source read does not seek idx_lpis_provider_runtime_source:\n%s", got)
	}
	if strings.Contains(got, "TEMP B-TREE") {
		t.Fatalf("runtime_source read sorts:\n%s", got)
	}
}

// loadIdentityRuntimeSources must return what a full table scan of the same
// query returns: the newest non-empty runtime_source per provider, skipping
// NULL and empty values, and nothing for a provider without one.
func TestLoadIdentityRuntimeSourcesMatchesTableScan(t *testing.T) {
	db := openBillingSchemaDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7))
	providers := []string{"p-0", "p-1", "p-2", "p-3", "p-only-null", "p-only-empty"}
	sources := []any{nil, "", "  ", "llamacpp_loopback", "vllm_loopback", "mlx", " mlx "}
	insert := func(provider string, source any, i int) {
		t.Helper()
		if _, err := db.Exec(`
INSERT INTO ledger_provider_identity_snapshots(request_id, attempt_n, provider_assigned_id, provider_id, resolved_from, runtime_source, created_at_utc)
VALUES (?, 0, 'assigned', ?, 'pool_entry', ?, ?)`,
			fmt.Sprintf("r-%d", i), provider, source,
			// created_at deliberately disagrees with id order.
			fmt.Sprintf("2026-12-%02dT00:00:00Z", 28-i%27)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 400; i++ {
		p := providers[rng.Intn(4)]
		insert(p, sources[rng.Intn(len(sources))], i)
	}
	insert("p-only-null", nil, 1000)
	insert("p-only-empty", "", 1001)

	candidates := map[string]*providerCandidate{}
	for _, p := range append(providers, "p-absent") {
		candidates[p] = &providerCandidate{providerID: p}
	}
	candidates["p-preset"] = &providerCandidate{providerID: "p-preset", runtimeSource: "kept"}
	insert("p-preset", "other", 2000)
	if err := loadIdentityRuntimeSources(ctx, db, candidates); err != nil {
		t.Fatal(err)
	}
	reference := strings.Replace(identityRuntimeSourceSQL, "FROM ledger_provider_identity_snapshots", "FROM ledger_provider_identity_snapshots NOT INDEXED", 1)
	for pid, c := range candidates {
		want := ""
		if pid == "p-preset" {
			want = "kept"
		} else {
			var rs string
			err := db.QueryRow(reference, pid).Scan(&rs)
			if err != nil && err != sql.ErrNoRows {
				t.Fatal(err)
			}
			want = strings.TrimSpace(rs)
		}
		if c.runtimeSource != want {
			t.Fatalf("provider %s runtime_source=%q want %q", pid, c.runtimeSource, want)
		}
	}
	if candidates["p-only-null"].runtimeSource != "" || candidates["p-only-empty"].runtimeSource != "" || candidates["p-absent"].runtimeSource != "" {
		t.Fatal("providers without a recorded runtime_source must stay empty")
	}
}
