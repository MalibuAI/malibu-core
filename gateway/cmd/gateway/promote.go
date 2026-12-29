package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const manifestFetchTimeout = 15 * time.Second

// promoteSummary is emitted as JSON on stdout by -promote and -promote-dry-run.
type promoteSummary struct {
	OK        bool                             `json:"ok"`
	DryRun    bool                             `json:"dry_run"`
	Databases map[string]replica.PromoteResult `json:"databases"`
	Report    *replica.PromoteBatchReport      `json:"report,omitempty"`
	Error     string                           `json:"error,omitempty"`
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
		return func(ctx context.Context, db *sql.DB) error {
			err := sqlite.CheckSchemaVersionReadOnly(ctx, db)
			if errors.Is(err, sqlite.ErrSchemaVersionAhead) {
				return fmt.Errorf("%w: %v", replica.ErrSchemaAhead, err)
			}
			return err
		}
	case "seller":
		return func(ctx context.Context, db *sql.DB) error {
			err := sellermarket.CheckSchemaVersionReadOnly(ctx, db)
			if errors.Is(err, sellermarket.ErrSchemaVersionAhead) {
				return fmt.Errorf("%w: %v", replica.ErrSchemaAhead, err)
			}
			return err
		}
	default:
		return nil
	}
}

// runPromote promotes all configured standby replica databases to primary
// database identities while holding copy locks across both preflight and commit.
// Operators must stop the standby follower before invoking -promote.
func runPromote(ctx context.Context, configPath string, getenv func(string) string, dryRun bool, minGen uint64, stdout, stderr io.Writer) int {
	if role := strings.TrimSpace(getenv(envReplicationRole)); strings.EqualFold(role, rolePrimary) {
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
	retired, err := parseRetireDatabases(getenv(envRetireDatabases))
	if err != nil {
		fmt.Fprintf(stderr, "promote: invalid %s: %v\n", envRetireDatabases, err)
		return exitFailed
	}
	if err := validateRetireDatabases(replicationOptions{RetireDatabases: retired}, dbs); err != nil {
		fmt.Fprintf(stderr, "promote: %v\n", err)
		return exitFailed
	}
	caddyDataDir := strings.TrimSpace(getenv(envCaddyDataDir))
	return runPromoteDBsWithCerts(ctx, dbs, caddyDataDir, dryRun, minGen, stdout, stderr)
}

func runPromoteDBs(ctx context.Context, dbs map[string]string, dryRun bool, minGen uint64, stdout, stderr io.Writer) int {
	return runPromoteDBsWithCerts(ctx, dbs, "", dryRun, minGen, stdout, stderr)
}

func runPromoteDBsWithCerts(ctx context.Context, dbs map[string]string, caddyDataDir string, dryRun bool, minGen uint64, stdout, stderr io.Writer) int {
	summary, err := runPromoteDBsCore(ctx, dbs, caddyDataDir, dryRun, minGen, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "promote failed: %v\n", err)
		if !dryRun && summary.Report != nil && (len(summary.Report.Promoted) > 0 || summary.Report.Failed != "") {
			if encErr := json.NewEncoder(stdout).Encode(summary); encErr != nil {
				fmt.Fprintf(stderr, "promote: write failure summary: %v\n", encErr)
			}
		}
		return exitFailed
	}
	if err := json.NewEncoder(stdout).Encode(summary); err != nil {
		fmt.Fprintf(stderr, "promote: write summary: %v\n", err)
		return exitFailed
	}
	return 0
}

func runPromoteDBsCore(ctx context.Context, dbs map[string]string, caddyDataDir string, dryRun bool, minGen uint64, stderr io.Writer) (promoteSummary, error) {
	names := sortedMapKeys(dbs)
	if len(names) == 0 {
		return promoteSummary{}, errors.New("no databases configured")
	}
	targets := make([]replica.PromoteTarget, 0, len(names))
	for _, name := range names {
		targets = append(targets, replica.PromoteTarget{
			Name:   name,
			DBPath: dbs[name],
			Options: replica.PromoteOptions{
				MinGeneration: minGen,
				CheckSchema:   schemaCheckerForDB(name),
			},
		})
	}
	if caddyDataDir != "" {
		if dryRun {
			if err := replica.CheckCertsSwapClean(caddyDataDir); err != nil {
				return promoteSummary{}, fmt.Errorf("certs dir check failed: %w", err)
			}
		} else {
			if err := replica.RecoverCertsSwap(caddyDataDir); err != nil {
				return promoteSummary{}, fmt.Errorf("recover certs swap dirs failed before DB commit: %w", err)
			}
		}
	}
	results, report, err := replica.PromoteBatch(ctx, targets, dryRun)
	outMap := make(map[string]replica.PromoteResult, len(results))
	for i, r := range results {
		if i < len(names) {
			outMap[names[i]] = r
		}
	}
	if err != nil {
		summary := promoteSummary{
			OK:        false,
			DryRun:    dryRun,
			Databases: outMap,
			Error:     err.Error(),
		}
		if !dryRun && (len(report.Promoted) > 0 || report.Failed != "") {
			summary.Report = &report
		}
		return summary, err
	}
	return promoteSummary{
		OK:        true,
		DryRun:    dryRun,
		Databases: outMap,
	}, nil
}

// runSyncFinal verifies that the remote primary is fenced and fully drained
// (fenced == true, in_flight == 0, journal_pending == 0), then performs one
// final verified replication pass for every configured database (and C1 certs
// when configured), re-verifying the manifest after each pass so an unfence or
// primary restart mid-sync fails closed.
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
	if err := validateRetireDatabases(repl, dbs); err != nil {
		fmt.Fprintf(stderr, "sync-final: %v\n", err)
		return exitFailed
	}
	return runSyncFinalWithOpts(ctx, repl, dbs, stdout, stderr)
}

func fetchAndVerifyFencedManifest(
	ctx context.Context,
	client *http.Client,
	peerURL string,
	names []string,
	standbyRetire []string,
	wantCerts bool,
	initialGens map[string]string,
	phase string,
	stderr io.Writer,
) (replica.DatabasesManifest, bool) {
	mCtx, cancel := context.WithTimeout(ctx, manifestFetchTimeout)
	defer cancel()
	manifest, err := replica.FetchDatabasesManifest(mCtx, client, peerURL)
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: fetch primary manifest (%s): %v\n", phase, err)
		return manifest, false
	}
	if !manifest.Fenced {
		fmt.Fprintf(stderr, "sync-final refused (%s): primary is not fenced/drained\n", phase)
		return manifest, false
	}
	if manifest.InFlight != 0 {
		fmt.Fprintf(stderr, "sync-final refused (%s): primary still has %d in-flight requests/writers\n", phase, manifest.InFlight)
		return manifest, false
	}
	if manifest.JournalPending != 0 {
		fmt.Fprintf(stderr, "sync-final refused (%s): primary still has %d pending/unhealthy settlement journal effects\n", phase, manifest.JournalPending)
		return manifest, false
	}
	if _, errCode := validateRetireManifest(manifest, names, standbyRetire); errCode != "" {
		fmt.Fprintf(stderr, "sync-final refused (%s): invalid manifest or retire configuration (%s)\n", phase, errCode)
		return manifest, false
	}
	if len(standbyRetire) == 0 {
		if !slices.Equal(manifest.Configured, names) {
			fmt.Fprintf(stderr, "sync-final refused (%s): configured database mismatch (primary=%q standby=%q)\n", phase, manifest.Configured, names)
			return manifest, false
		}
	} else {
		for _, name := range names {
			if !slices.Contains(manifest.Configured, name) {
				fmt.Fprintf(stderr, "sync-final refused (%s): primary does not configure standby database %q (primary=%q standby=%q)\n", phase, name, manifest.Configured, names)
				return manifest, false
			}
		}
		for _, name := range manifest.Configured {
			if !slices.Contains(names, name) && !slices.Contains(standbyRetire, name) {
				fmt.Fprintf(stderr, "sync-final refused (%s): configured database mismatch (primary=%q standby=%q retired=%q)\n", phase, manifest.Configured, names, standbyRetire)
				return manifest, false
			}
		}
	}
	for _, name := range names {
		if !slices.Contains(manifest.Databases, name) {
			fmt.Fprintf(stderr, "sync-final refused (%s): primary is not serving configured database %q\n", phase, name)
			return manifest, false
		}
	}
	if manifest.CertsEnabled != wantCerts {
		fmt.Fprintf(stderr, "sync-final refused (%s): certs parity mismatch (primary=%v standby=%v)\n", phase, manifest.CertsEnabled, wantCerts)
		return manifest, false
	}
	for _, name := range names {
		gen := strings.TrimSpace(manifest.Generations[name])
		if gen == "" {
			fmt.Fprintf(stderr, "sync-final refused (%s): primary omitted generation identity for %q\n", phase, name)
			return manifest, false
		}
		if initialGens != nil && gen != initialGens[name] {
			fmt.Fprintf(stderr, "sync-final refused (%s): primary generation changed for %q (%q -> %q)\n",
				phase, name, initialGens[name], gen)
			return manifest, false
		}
	}
	return manifest, true
}

func runSyncFinalWithOpts(ctx context.Context, repl replicationOptions, dbs map[string]string, stdout, stderr io.Writer) int {
	summary, err := runSyncFinalCore(ctx, repl, dbs, nil, stderr)
	if err != nil {
		return exitFailed
	}
	if err := json.NewEncoder(stdout).Encode(summary); err != nil {
		fmt.Fprintf(stderr, "sync-final: write summary: %v\n", err)
		return exitFailed
	}
	return 0
}

// runSyncFinalCore makes the final passes. following holds the followers of a
// running standby, or nil: a follower that read its whole copy a short time
// ago and has seen every change since asks only for the last ones. Any other
// reads its copy again, which takes as long as the database is large while no
// primary serves.
func runSyncFinalCore(ctx context.Context, repl replicationOptions, dbs map[string]string, following map[string]*replica.Follower, stderr io.Writer) (syncFinalSummary, error) {
	if err := validateRetireDatabases(repl, dbs); err != nil {
		fmt.Fprintf(stderr, "sync-final: %v\n", err)
		return syncFinalSummary{}, err
	}
	id, err := repl.peerIdentity()
	if err != nil {
		fmt.Fprintf(stderr, "sync-final: peer identity: %v\n", err)
		return syncFinalSummary{}, fmt.Errorf("peer identity: %w", err)
	}
	client := id.Client(replicaPassTimeout)
	names := sortedMapKeys(dbs)
	wantCerts := repl.CaddyDataDir != ""

	initialManifest, ok := fetchAndVerifyFencedManifest(ctx, client, repl.PeerURL, names, repl.RetireDatabases, wantCerts, nil, "pre-sync", stderr)
	if !ok {
		return syncFinalSummary{}, errors.New("primary manifest pre-sync verification failed")
	}
	initialGens := make(map[string]string, len(names))
	for _, name := range names {
		initialGens[name] = initialManifest.Generations[name]
	}

	summary := syncFinalSummary{
		OK:        true,
		Databases: make(map[string]replica.Stats, len(names)),
	}
	for _, name := range names {
		f := following[name]
		if f == nil {
			f = &replica.Follower{
				Path:    dbs[name],
				Name:    name,
				BaseURL: repl.PeerURL,
				Client:  client,
			}
		}
		passCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
		st, err := f.SyncFinal(passCtx)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "sync-final: sync %s failed: %v\n", name, err)
			return syncFinalSummary{}, fmt.Errorf("sync %s failed: %w", name, err)
		}
		if !st.Verified {
			fmt.Fprintf(stderr, "sync-final: sync %s completed without verification\n", name)
			return syncFinalSummary{}, fmt.Errorf("sync %s completed without verification", name)
		}
		if _, err := os.Lstat(dbs[name] + replica.UnverifiedSuffix); err == nil {
			fmt.Fprintf(stderr, "sync-final: %s still marked unverified after final pass\n", name)
			return syncFinalSummary{}, fmt.Errorf("%s still marked unverified after final pass", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "sync-final: stat unverified flag for %s: %v\n", name, err)
			return syncFinalSummary{}, fmt.Errorf("stat unverified flag for %s: %w", name, err)
		}
		copyID, known, err := replica.ReadCopyIdentity(dbs[name])
		if err != nil || !known || copyID.String() != initialGens[name] {
			fmt.Fprintf(stderr, "sync-final: local copy identity for %s (%q, known=%v, err=%v) does not match pre-sync primary generation %q\n",
				name, copyID.String(), known, err, initialGens[name])
			return syncFinalSummary{}, fmt.Errorf("local copy identity for %s does not match pre-sync primary generation", name)
		}
		postManifest, ok := fetchAndVerifyFencedManifest(ctx, client, repl.PeerURL, names, repl.RetireDatabases, wantCerts, initialGens, "post-"+name, stderr)
		if !ok {
			return syncFinalSummary{}, fmt.Errorf("primary manifest post-%s verification failed", name)
		}
		if !slices.Equal(postManifest.Configured, initialManifest.Configured) || !slices.Equal(postManifest.Retired, initialManifest.Retired) {
			fmt.Fprintf(stderr, "sync-final refused (post-%s): primary manifest changed mid-sync (configured=%q->%q retired=%q->%q)\n",
				name, initialManifest.Configured, postManifest.Configured, initialManifest.Retired, postManifest.Retired)
			return syncFinalSummary{}, fmt.Errorf("primary manifest changed during post-%s verification", name)
		}
		summary.Databases[name] = st
	}
	if wantCerts {
		certCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
		cst, err := replica.SyncCertsOnce(certCtx, client, repl.PeerURL, repl.CaddyDataDir)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "sync-final: cert sync failed: %v\n", err)
			return syncFinalSummary{}, fmt.Errorf("cert sync failed: %w", err)
		}
		postManifest, ok := fetchAndVerifyFencedManifest(ctx, client, repl.PeerURL, names, repl.RetireDatabases, wantCerts, initialGens, "post-certs", stderr)
		if !ok {
			return syncFinalSummary{}, errors.New("primary manifest post-certs verification failed")
		}
		if !slices.Equal(postManifest.Configured, initialManifest.Configured) || !slices.Equal(postManifest.Retired, initialManifest.Retired) {
			fmt.Fprintf(stderr, "sync-final refused (post-certs): primary manifest changed mid-sync (configured=%q->%q retired=%q->%q)\n",
				initialManifest.Configured, postManifest.Configured, initialManifest.Retired, postManifest.Retired)
			return syncFinalSummary{}, errors.New("primary manifest changed during post-certs verification")
		}
		summary.Certs = &cst
	}
	return summary, nil
}
