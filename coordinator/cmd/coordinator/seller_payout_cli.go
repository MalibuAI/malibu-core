package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

const sellerPayoutUsage = `usage: coordinator seller-payout <command> --config <path> [--config-overlay <path>] [--force] [flags]
  status
  pause                  --actor NAME --reason TEXT
  resume                 --actor NAME --reason TEXT
  raise-nonce-floor      --next-nonce N --actor NAME --reason TEXT   (worker must be paused)
  release-dropped        --payout-id ID [--cancel-tx HASH] --reason TEXT
  reconcile-self-dealing --payout-id ID --tx-hash HASH --reason TEXT`

func runSellerPayout(args []string) int {
	return runSellerPayoutIO(args, os.Stdout, os.Stderr, func() time.Time { return time.Now().UTC() })
}

// runSellerPayoutIO is the operator surface for the seller treasury worker
// (dist/payout-runbook.md#seller-treasury-worker): the runtime kill switch,
// the nonce floor after a treasury transaction sent outside the worker, and
// the two verified recovery transitions. It acts only on the configured
// treasury, every chain proof goes through the pinned seller verifier, and it
// never creates or migrates the database: the daemon owns the schema.
// Changes are refused unless that database shows the worker on this treasury
// (a lease, control or worker payout row; --force overrides), so a missing
// overlay or a wrong db_path cannot report success while the live worker
// keeps signing.
func runSellerPayoutIO(args []string, stdout, stderr io.Writer, now func() time.Time) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, sellerPayoutUsage)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet("seller-payout "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "coordinator.yaml", "path to coordinator YAML config")
	configOverlay := fs.String("config-overlay", "", "optional coordinator YAML config overlay")
	actor := fs.String("actor", "", "operator name recorded with the change")
	reason := fs.String("reason", "", "why (recorded with the change)")
	nextNonce := fs.Int64("next-nonce", -1, "first treasury nonce the worker may use")
	payoutID := fs.String("payout-id", "", "seller payout id")
	cancelTx := fs.String("cancel-tx", "", "0-value self-transfer that replaced the dropped tx at its nonce")
	txHash := fs.String("tx-hash", "", "settled transfer hash")
	timeout := fs.Duration("timeout", 2*time.Minute, "max time the command may run")
	force := fs.Bool("force", false, "act even though no worker has held the treasury lease in this database")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, sellerPayoutUsage)
		return 2
	}
	cfg, err := config.LoadWithOverlay(*configPath, *configOverlay)
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}
	treasury := validSellerTreasuryAddress(cfg.Payout.Security.SellerTreasuryAddress)
	if treasury == "" {
		fmt.Fprintln(stderr, "payout.security.seller_treasury_address is missing or invalid")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	dbPath, err := filepath.Abs(cfg.Storage.DBPath)
	if err != nil || strings.ContainsAny(dbPath, "?#%") {
		fmt.Fprintf(stderr, "unsupported storage.db_path %q\n", cfg.Storage.DBPath)
		return 1
	}
	if st, err := os.Stat(dbPath); err != nil || !st.Mode().IsRegular() {
		fmt.Fprintf(stderr, "coordinator database %q not found; pass the daemon's --config and --config-overlay\n", dbPath)
		return 1
	}
	// A file: URI makes SQLite enforce the mode (plain paths drop it): status
	// opens read-only, changes read-write without create, with the daemon's
	// pragmas minus its WAL checkpoint (left to the daemon).
	dsn := sqliteutil.ReadOnlyDSN("file:" + dbPath)
	if cmd != "status" {
		dsn = sqliteutil.WithManualWALCheckpointPragmas("file:" + dbPath + "?mode=rw")
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		fmt.Fprintf(stderr, "open db: %v\n", err)
		return 1
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	store, err := billing.OpenSellerOperatorStore(ctx, db)
	if err != nil {
		fmt.Fprintf(stderr, "open db: %v\n", err)
		return 1
	}
	rep := sellerPayoutReport{DBPath: dbPath, Treasury: treasury}
	if rep.Lease, err = store.GetSellerWorkerLeaseHolder(ctx, treasury); err != nil {
		fmt.Fprintf(stderr, "read lease: %v\n", err)
		return 1
	}
	if cmd != "status" && !*force && rep.Lease == nil {
		used, err := store.SellerTreasuryWorkerHistory(ctx, treasury)
		if err != nil {
			fmt.Fprintf(stderr, "read treasury history: %v\n", err)
			return 1
		}
		if !used {
			fmt.Fprintf(stderr, "no seller worker has used treasury %s in %s; check --config/--config-overlay (or pass --force)\n", treasury, dbPath)
			return 1
		}
	}
	out, err := sellerPayoutCommand(ctx, cmd, &cfg, store, treasury, sellerPayoutArgs{
		actor: *actor, reason: *reason, nextNonce: *nextNonce, payoutID: *payoutID, cancelTx: *cancelTx, txHash: *txHash,
	}, now())
	if errors.Is(err, errSellerPayoutUsage) {
		fmt.Fprintf(stderr, "%v\n%s\n", err, sellerPayoutUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "seller-payout %s: %v\n", cmd, err)
		return 1
	}
	if ctl, ok := out.(billing.SellerWorkerControl); ok {
		rep.Control = &ctl
	} else {
		rep.Payout = out
		if c, err := store.GetSellerWorkerControl(ctx, treasury); err == nil {
			rep.Control = &c
		}
	}
	if rep.SubmittedRows, err = store.CountSponsoredSellerPayoutsForTreasury(ctx, billing.SellerPayoutStatusSubmitted, treasury); err != nil {
		fmt.Fprintf(stderr, "count submitted: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)
	return 0
}

// sellerPayoutReport is what every command prints: where it acted, who holds
// the treasury lease, how many submitted rows are still unconfirmed (wait for
// zero after a pause before using the key), and the result.
type sellerPayoutReport struct {
	DBPath        string                           `json:"db_path"`
	Treasury      string                           `json:"treasury"`
	Lease         *billing.SellerWorkerLeaseHolder `json:"lease"`
	SubmittedRows int64                            `json:"submitted_rows"`
	Control       *billing.SellerWorkerControl     `json:"control,omitempty"`
	Payout        any                              `json:"payout,omitempty"`
}

type sellerPayoutArgs struct {
	actor, reason, payoutID, cancelTx, txHash string
	nextNonce                                 int64
}

var errSellerPayoutUsage = errors.New("missing or invalid flags")

func sellerPayoutCommand(ctx context.Context, cmd string, cfg *config.Config, store *billing.Store, treasury string, a sellerPayoutArgs, now time.Time) (any, error) {
	need := func(vals ...string) error {
		for _, v := range vals {
			if strings.TrimSpace(v) == "" {
				return errSellerPayoutUsage
			}
		}
		return nil
	}
	switch cmd {
	case "status":
		return store.GetSellerWorkerControl(ctx, treasury)
	case "pause", "resume":
		if err := need(a.actor, a.reason); err != nil {
			return nil, err
		}
		return store.SetSellerWorkerPaused(ctx, treasury, cmd == "pause", a.actor, a.reason, now)
	case "raise-nonce-floor":
		if err := need(a.actor, a.reason); err != nil || a.nextNonce < 0 {
			return nil, errSellerPayoutUsage
		}
		ctl, err := store.RaiseSellerTreasuryNonceFloor(ctx, treasury, a.nextNonce, a.actor, a.reason, now)
		if errors.Is(err, billing.ErrSellerPayoutStateInvalid) {
			return nil, errors.New("refused: pause the worker first, and the floor only moves up (confirm the treasury's chain nonce, raise, then resume)")
		}
		return ctl, err
	case "release-dropped", "reconcile-self-dealing":
		if err := need(a.payoutID, a.reason); err != nil {
			return nil, err
		}
		v, _, rsn := newSellerTransferVerifier(cfg)
		if v == nil {
			return nil, fmt.Errorf("seller verifier unavailable (%s)", rsn)
		}
		if cmd == "release-dropped" {
			return store.OperatorReleaseDroppedSubmittedPayout(ctx, a.payoutID, treasury, a.cancelTx, a.reason, now, v)
		}
		if err := need(a.txHash); err != nil {
			return nil, err
		}
		return store.OperatorReconcileSettledSelfDealingPaid(ctx, a.payoutID, treasury, a.txHash, a.reason, now, v)
	}
	return nil, fmt.Errorf("%w: unknown command %q", errSellerPayoutUsage, cmd)
}
