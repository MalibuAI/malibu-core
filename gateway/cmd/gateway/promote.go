package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// promoteSummary is emitted as JSON on stdout by -promote and -promote-dry-run.
type promoteSummary struct {
	OK        bool                             `json:"ok"`
	DryRun    bool                             `json:"dry_run"`
	Databases map[string]replica.PromoteResult `json:"databases"`
}

// syncFinalSummary is emitted as JSON on stdout by -sync-final.
type syncFinalSummary struct {
	OK        bool                     `json:"ok"`
	Databases map[string]replica.Stats `json:"databases"`
	Certs     *replica.CertSyncStats   `json:"certs,omitempty"`
}

func schemaCheckerForDB(name string) func(context.Context, *sql.DB) error {
	switch name {
	case "gateway":
		return sqlite.CheckSchemaVersionReadOnly
	case "seller":
		return sellermarket.CheckSchemaVersionReadOnly
	default:
		return nil
	}
}

// runPromote promotes all configured standby replica databases to primary
// database identities after preflighting every database with DryRun: true.
func runPromote(ctx context.Context, configPath string, getenv func(string) string, dryRun bool, minGen uint64, stdout, stderr io.Writer) int {
	if role := getenv(envReplicationRole); role == rolePrimary {
		fmt.Fprintf(stderr, "promote refused: %s=%s (cannot promote a primary)\n", envReplicationRole, role)
		return exitFailed
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "promote: load config: %v\n", err)
		return exitFailed
	}
	dbs, err := replicaDatabases(&cfg)
	if err != nil {
		fmt.Fprintf(stderr, "promote: %v\n", err)
		return exitFailed
	}
	return runPromoteDBs(ctx, dbs, dryRun, minGen, stdout, stderr)
}

func runPromoteDBs(ctx context.Context, dbs map[string]string, dryRun bool, minGen uint64, stdout, stderr io.Writer) int {
	names := sortedMapKeys(dbs)
	if len(names) == 0 {
		fmt.Fprintln(stderr, "promote: no databases configured")
		return exitFailed
	}
	// Phase 1: preflight every configured database before mutating any file.
	preflight := make(map[string]replica.PromoteResult, len(names))
	for _, name := range names {
		res, err := replica.Promote(ctx, dbs[name], replica.PromoteOptions{
			DryRun:        true,
			MinGeneration: minGen,
			CheckSchema:   schemaCheckerForDB(name),
		})
		if err != nil {
			fmt.Fprintf(stderr, "promote preflight failed for %s (%s): %v\n", name, dbs[name], err)
			return exitFailed
		}
		preflight[name] = res
	}
	if dryRun {
		_ = json.NewEncoder(stdout).Encode(promoteSummary{
			OK:        true,
			DryRun:    true,
			Databases: preflight,
		})
		return 0
	}
	// Phase 2: commit promotion for every configured database.
	results := make(map[string]replica.PromoteResult, len(names))
	for _, name := range names {
		res, err := replica.Promote(ctx, dbs[name], replica.PromoteOptions{
			DryRun:        false,
			MinGeneration: minGen,
			CheckSchema:   schemaCheckerForDB(name),
		})
		if err != nil {
			fmt.Fprintf(stderr, "promote failed for %s (%s): %v\n", name, dbs[name], err)
			return exitFailed
		}
		results[name] = res
	}
	_ = json.NewEncoder(stdout).Encode(promoteSummary{
		OK:        true,
		DryRun:    false,
		Databases: results,
	})
	return 0
}

// runSyncFinal verifies that the remote primary is fenced and fully drained
// (fenced == true, in_flight == 0, journal_pending == 0), then performs one
// final verified replication pass for every configured database (and C1 certs
// when configured) and confirms no .unverified marker remains.
func runSyncFinal(ctx context.Context, configPath string, getenv func(string) string, stdout, stderr io.Writer) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: load config: %v\n", err)
		return exitFailed
	}
	repl, err := resolveReplicationOptions(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: invalid replication options: %v\n", err)
		return exitFailed
	}
	if repl.Role == rolePrimary {
		fmt.Fprintln(stderr, "sync-final refused: cannot run on a primary")
		return exitFailed
	}
	if repl.PeerURL == "" {
		fmt.Fprintf(stderr, "sync-final: %s is required\n", envPeerURL)
		return exitFailed
	}
	dbs, err := replicaDatabases(&cfg)
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: %v\n", err)
		return exitFailed
	}
	return runSyncFinalWithOpts(ctx, repl, dbs, stdout, stderr)
}

func runSyncFinalWithOpts(ctx context.Context, repl replicationOptions, dbs map[string]string, stdout, stderr io.Writer) int {
	id, err := repl.peerIdentity()
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: peer identity: %v\n", err)
		return exitFailed
	}
	client := id.Client(replicaPassTimeout)
	manifest, err := replica.FetchDatabasesManifest(ctx, client, repl.PeerURL)
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: fetch primary manifest: %v\n", err)
		return exitFailed
	}
	if !manifest.Fenced {
		fmt.Fprintln(stderr, "sync-final refused: primary is not fenced")
		return exitFailed
	}
	if manifest.InFlight != 0 {
		fmt.Fprintf(stderr, "sync-final refused: primary still has %d in-flight buyer requests\n", manifest.InFlight)
		return exitFailed
	}
	if manifest.JournalPending != 0 {
		fmt.Fprintf(stderr, "sync-final refused: primary still has %d pending settlement journal effects\n", manifest.JournalPending)
		return exitFailed
	}
	names := sortedMapKeys(dbs)
	for _, name := range names {
		if !slices.Contains(manifest.Databases, name) {
			fmt.Fprintf(stderr, "sync-final refused: primary is not serving configured database %q\n", name)
			return exitFailed
		}
	}
	summary := syncFinalSummary{
		OK:        true,
		Databases: make(map[string]replica.Stats, len(names)),
	}
	for _, name := range names {
		f := &replica.Follower{
			Path:    dbs[name],
			Name:    name,
			BaseURL: repl.PeerURL,
			Client:  client,
		}
		passCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
		st, err := f.SyncOnce(passCtx)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "sync-final: sync %s failed: %v\n", name, err)
			return exitFailed
		}
		if !st.Verified {
			fmt.Fprintf(stderr, "sync-final: sync %s completed without verification\n", name)
			return exitFailed
		}
		if _, err := os.Lstat(dbs[name] + replica.UnverifiedSuffix); err == nil {
			fmt.Fprintf(stderr, "sync-final: %s still marked unverified after final pass\n", name)
			return exitFailed
		} else if !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "sync-final: stat unverified flag for %s: %v\n", name, err)
			return exitFailed
		}
		summary.Databases[name] = st
	}
	if repl.CaddyDataDir != "" {
		if !manifest.CertsEnabled {
			fmt.Fprintln(stderr, "sync-final refused: standby expects C1 certs but primary has certs disabled")
			return exitFailed
		}
		certCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
		cst, err := replica.SyncCertsOnce(certCtx, client, repl.PeerURL, repl.CaddyDataDir)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "sync-final: cert sync failed: %v\n", err)
			return exitFailed
		}
		summary.Certs = &cst
	}
	_ = json.NewEncoder(stdout).Encode(summary)
	return 0
}
