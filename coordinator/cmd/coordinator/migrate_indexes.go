package main

// SPEC-002 v1.4.2 R-2 / ISS-188 operator-runbook subcommand:
//
//	coordinator migrate-indexes --config <path> [--config-overlay <path>]
//	    [--timeout <duration>] [--ledger-indexes]
//	coordinator migrate-indexes --config <path> [--config-overlay <path>]
//	    --check [--format text|json] [--timeout <duration>]
//
// One-shot CREATE INDEX for the request_log migration keys and the routed
// charge rollup read indexes; --ledger-indexes also builds the
// ledger_request_credits indexes (quiet window only). --check reports every
// key's state without changing the schema; a key whose schema cannot be read
// is reported as unknown, with its error, and the others are still read. Intentionally NOT invoked from the daemon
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
		// A key whose schema read fails comes back as unknown, with its
		// error; the returned error is always nil.
		rcrKeys, _ := billing.RoutedChargeRollupIndexStates(ctx, store.DB())
		lrcKeys, _ := billing.LedgerCreditIndexStates(ctx, store.DB())
		for _, k := range operatorKeyStates(rcrKeys) {
			status.Keys = append(status.Keys, k)
			status.Aggregate = requestlog.FoldMigrationState(status.Aggregate, k.State)
		}
		// Ledger credit indexes are built only with --ledger-indexes, so they
		// are reported apart, in operator_keys: deploy tooling derives the
		// aggregate from every entry of keys and runs migrate-indexes when it
		// is not indexed, and ignores fields it does not know.
		out := migrateIndexesCheckOutput{
			MigrationStatus: status,
			OperatorKeys:    operatorKeyStates(lrcKeys),
		}
		for _, k := range append(append([]requestlog.MigrationKeyState{}, status.Keys...), out.OperatorKeys...) {
			if k.Error != "" {
				fmt.Fprintf(stderr, "%s: state unknown: %s\n", k.Key, k.Error)
			}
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
	// A legacy table (an index column missing) is skipped, not built: say
	// which, so a quiet-window run does not end on a bare "ok".
	skipped, _ := billing.RoutedChargeRollupIndexStates(ctx, store.DB())
	if *ledgerIndexes {
		lrc, _ := billing.LedgerCreditIndexStates(ctx, store.DB())
		skipped = append(skipped, lrc...)
	}
	for _, k := range skipped {
		if k.State == "legacy" {
			fmt.Fprintf(stderr, "migrate-indexes: skipped %s (%s): columns missing\n", k.Key, k.IndexName)
		}
	}
	fmt.Fprintf(stdout, "migrate-indexes ok (%s)\n", time.Since(started).Round(time.Millisecond))
	return 0
}

// operatorKeyStates converts the billing operator index states to the
// --check key schema.
func operatorKeyStates(states []billing.OperatorIndexState) []requestlog.MigrationKeyState {
	var out []requestlog.MigrationKeyState
	for _, st := range states {
		out = append(out, requestlog.MigrationKeyState{
			Key:            st.Key,
			ColumnNames:    st.ColumnNames,
			ColumnsPresent: st.ColumnsPresent,
			IndexName:      st.IndexName,
			IndexPresent:   st.IndexPresent,
			State:          st.State,
			Error:          st.Error,
		})
	}
	return out
}

// migrateIndexesCheckOutput is the --check JSON: the request_log migration
// status (migration_state and keys, the contract deploy tooling reads) plus
// operator_keys, indexes that only an explicit flag builds and that never
// count toward migration_state.
type migrateIndexesCheckOutput struct {
	requestlog.MigrationStatus
	OperatorKeys []requestlog.MigrationKeyState `json:"operator_keys,omitempty"`
}
