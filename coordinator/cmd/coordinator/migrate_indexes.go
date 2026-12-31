package main

// SPEC-002 v1.4.2 R-2 / ISS-188 operator-runbook subcommand:
//
//	coordinator migrate-indexes --config <path> [--config-overlay <path>]
//
// One-shot CREATE INDEX for request_log.external_request_id (and any
// future ensureIndex DDL). Intentionally NOT invoked from the daemon
// path: the request-log store caps the pool at one writer connection,
// so running CREATE INDEX inside the daemon would contend with the 6s
// INSERT timeout on the hot path. Operator runs this once per deploy
// before re-binding traffic, or during a maintenance window.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func runMigrateIndexes(args []string) int {
	return runMigrateIndexesIO(args, os.Stdout, os.Stderr)
}

func runMigrateIndexesIO(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate-indexes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "coordinator.yaml", "path to coordinator YAML config")
	configOverlay := fs.String("config-overlay", "", "optional coordinator YAML config overlay")
	timeout := fs.Duration("timeout", 30*time.Minute, "max time the index build may run")
	// SPEC-002 v1.5.1 R-2 / issue #197: --check reports per-key
	// migration state without mutating the schema. Intended for
	// reconciliation tooling and operator dashboards.
	check := fs.Bool("check", false, "report migration state without building indexes")
	// #355 P1.5: the first build of a ledger_request_credits index reads the
	// whole table under the writer lock, longer than the daemon's busy
	// timeout on a large ledger. Deploy tooling runs migrate-indexes
	// whenever --check is not indexed, so these are built only on request,
	// in a quiet window, and stay out of the aggregate migration_state.
	ledgerIndexes := fs.Bool("ledger-indexes", false, "also build the ledger_request_credits indexes (quiet window only; holds the writer lock for the whole build)")
	format := fs.String("format", "text", "output format when --check is set: text|json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// --ledger-indexes builds; --check must never build or alter anything.
	if *check && *ledgerIndexes {
		fmt.Fprintln(stderr, "--ledger-indexes builds indexes; it cannot be combined with --check")
		return 2
	}
	// SPEC-002 v1.5.1 R-2 / issue #197 R2 code: validate --format BEFORE
	// touching the store so an invalid --format never causes an open
	// that could trigger ALTER TABLE on a legacy DB.
	if *check {
		switch *format {
		case "json", "text", "":
		default:
			fmt.Fprintf(stderr, "unknown --format %q (want text|json)\n", *format)
			return 2
		}
	}
	cfg, err := config.LoadWithOverlay(*configPath, *configOverlay)
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if *check {
		// Read-only path: do NOT run migrations. A legacy DB MUST be
		// observable as state `legacy` here; otherwise the operator
		// can't tell whether they need to run the daemon first.
		store, err := requestlog.OpenStoreReadOnly(cfg.Storage.DBPath)
		if err != nil {
			fmt.Fprintf(stderr, "open request_log store (ro): %v\n", err)
			return 1
		}
		defer store.Close()
		status, err := store.MigrationState(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "MigrationState: %v\n", err)
			return 1
		}
		rcrKeys, err := billing.RoutedChargeRollupIndexStates(ctx, store.DB())
		if err != nil {
			fmt.Fprintf(stderr, "RoutedChargeRollupIndexStates: %v\n", err)
			return 1
		}
		for _, rk := range rcrKeys {
			status.Keys = append(status.Keys, requestlog.MigrationKeyState{
				Key:            rk.Key,
				ColumnNames:    rk.ColumnNames,
				ColumnsPresent: rk.ColumnsPresent,
				IndexName:      rk.IndexName,
				IndexPresent:   rk.IndexPresent,
				State:          rk.State,
			})
			switch {
			case rk.State == "legacy":
				status.Aggregate = "legacy"
			case rk.State == "unindexed" && status.Aggregate != "legacy":
				status.Aggregate = "unindexed"
			}
		}
		// Ledger credit indexes are built only with --ledger-indexes, so they
		// are reported apart, in operator_keys: deploy tooling derives the
		// aggregate from every entry of keys and runs migrate-indexes when it
		// is not indexed, and ignores fields it does not know.
		lrcKeys, err := billing.LedgerCreditIndexStates(ctx, store.DB())
		if err != nil {
			fmt.Fprintf(stderr, "LedgerCreditIndexStates: %v\n", err)
			return 1
		}
		out := migrateIndexesCheckOutput{MigrationStatus: status}
		for _, lk := range lrcKeys {
			out.OperatorKeys = append(out.OperatorKeys, requestlog.MigrationKeyState{
				Key:            lk.Key,
				ColumnNames:    lk.ColumnNames,
				ColumnsPresent: lk.ColumnsPresent,
				IndexName:      lk.IndexName,
				IndexPresent:   lk.IndexPresent,
				State:          lk.State,
			})
		}
		switch *format {
		case "json":
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(out); err != nil {
				fmt.Fprintf(stderr, "encode json: %v\n", err)
				return 1
			}
		case "text", "":
			fmt.Fprintf(stdout, "migration_state: %s\n", status.Aggregate)
			for _, k := range status.Keys {
				fmt.Fprintf(stdout, "  %s: %s (columns_present=%t index=%s index_present=%t)\n",
					k.Key, k.State, k.ColumnsPresent, k.IndexName, k.IndexPresent)
			}
			if len(out.OperatorKeys) > 0 {
				fmt.Fprintln(stdout, "operator_keys (built only with --ledger-indexes; not in migration_state):")
				for _, k := range out.OperatorKeys {
					fmt.Fprintf(stdout, "  %s: %s (columns_present=%t index=%s index_present=%t)\n",
						k.Key, k.State, k.ColumnsPresent, k.IndexName, k.IndexPresent)
				}
			}
		}
		return 0
	}

	store, err := requestlog.OpenStore(cfg.Storage.DBPath)
	if err != nil {
		fmt.Fprintf(stderr, "open request_log store: %v\n", err)
		return 1
	}
	defer store.Close()

	started := time.Now()
	if err := store.MigrateIndexes(ctx); err != nil {
		fmt.Fprintf(stderr, "MigrateIndexes: %v\n", err)
		return 1
	}
	if err := billing.EnsureRoutedChargeRollupIndexes(ctx, store.DB()); err != nil {
		fmt.Fprintf(stderr, "EnsureRoutedChargeRollupIndexes: %v\n", err)
		return 1
	}
	if *ledgerIndexes {
		if err := billing.EnsureLedgerCreditIndexes(ctx, store.DB()); err != nil {
			fmt.Fprintf(stderr, "EnsureLedgerCreditIndexes: %v\n", err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "migrate-indexes ok (%s)\n", time.Since(started).Round(time.Millisecond))
	return 0
}

// migrateIndexesCheckOutput is the --check JSON: the request_log migration
// status (migration_state and keys, the contract deploy tooling reads) plus
// operator_keys, indexes that only an explicit flag builds and that never
// count toward migration_state.
type migrateIndexesCheckOutput struct {
	requestlog.MigrationStatus
	OperatorKeys []requestlog.MigrationKeyState `json:"operator_keys,omitempty"`
}
