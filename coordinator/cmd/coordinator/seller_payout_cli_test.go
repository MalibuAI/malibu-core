package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func sellerPayoutCLIFixture(t *testing.T, treasury string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath, cfgPath := filepath.Join(dir, "coordinator.db"), filepath.Join(dir, "coordinator.yaml")
	req, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := billing.NewStore(req.DB())
	if err != nil {
		t.Fatal(err)
	}
	if treasury != "" {
		if _, err := store.AcquireSellerWorkerLease(context.Background(), billing.SellerWorkerLease{Treasury: strings.ToLower(treasury), Token: "t", Host: "blue", PID: 1}, time.Minute, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	_ = req.Close()
	yaml := "auth:\n  operator_key: 0123456789abcdefABCDEFghijklmnop\n  gateway_service_token: fedcba9876543210PONMLKJIHGFEDCBA\nstorage:\n  db_path: " + dbPath + "\n"
	if treasury != "" {
		yaml += "payout:\n  security:\n    seller_treasury_address: " + treasury + "\n"
	}
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dbPath
}

func runSellerPayoutCLI(t *testing.T, args ...string) (int, billing.SellerWorkerControl, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	rc := runSellerPayoutIO(args, &stdout, &stderr, func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) })
	var rep sellerPayoutReport
	var ctl billing.SellerWorkerControl
	if rc == 0 {
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || rep.Control == nil || rep.DBPath == "" {
			t.Fatalf("report = %s (%v)", stdout.String(), err)
		}
		ctl = *rep.Control
	}
	return rc, ctl, stderr.String()
}

func TestSellerPayoutCLIControls(t *testing.T) {
	const tr = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	cfg, dbPath := sellerPayoutCLIFixture(t, tr)
	if rc, _, _ := runSellerPayoutCLI(t); rc != 2 {
		t.Fatal("no command must print usage")
	}
	if rc, _, _ := runSellerPayoutCLI(t, "explode", "--config", cfg); rc != 2 {
		t.Fatal("unknown command must be a usage error")
	}
	if rc, ctl, _ := runSellerPayoutCLI(t, "status", "--config", cfg); rc != 0 || ctl.Paused || ctl.NonceFloor != -1 {
		t.Fatalf("status = %d %+v", rc, ctl)
	}
	if rc, _, _ := runSellerPayoutCLI(t, "pause", "--config", cfg, "--actor", "ops"); rc != 2 {
		t.Fatal("pause without --reason must be refused")
	}
	if rc, _, msg := runSellerPayoutCLI(t, "raise-nonce-floor", "--config", cfg, "--actor", "ops", "--reason", "sweep", "--next-nonce", "9"); rc != 1 || !strings.Contains(msg, "pause the worker first") {
		t.Fatalf("raising the floor while running must be refused in the write: %d %s", rc, msg)
	}
	if rc, ctl, _ := runSellerPayoutCLI(t, "pause", "--config", cfg, "--actor", "ops", "--reason", "incident"); rc != 0 || !ctl.Paused {
		t.Fatalf("pause = %d %+v", rc, ctl)
	}
	if rc, ctl, _ := runSellerPayoutCLI(t, "raise-nonce-floor", "--config", cfg, "--actor", "ops", "--reason", "sweep", "--next-nonce", "9"); rc != 0 || ctl.NonceFloor != 9 {
		t.Fatalf("raise = %d %+v", rc, ctl)
	}
	if rc, _, _ := runSellerPayoutCLI(t, "raise-nonce-floor", "--config", cfg, "--actor", "ops", "--reason", "x", "--next-nonce", "8"); rc != 1 {
		t.Fatal("the floor only moves up")
	}
	if rc, ctl, _ := runSellerPayoutCLI(t, "resume", "--config", cfg, "--actor", "ops", "--reason", "done"); rc != 0 || ctl.Paused || ctl.NonceFloor != 9 {
		t.Fatalf("resume = %d %+v", rc, ctl)
	}
	req, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer req.Close()
	store, err := billing.NewStore(req.DB())
	if err != nil {
		t.Fatal(err)
	}
	if ctl, err := store.GetSellerWorkerControl(context.Background(), strings.ToLower(tr)); err != nil || ctl.Paused || ctl.NonceFloor != 9 || ctl.Actor != "ops" {
		t.Fatalf("persisted control = %+v %v", ctl, err)
	}
}

func TestSellerPayoutCLIRecoveryNeedsVerifierAndTreasury(t *testing.T) {
	cfg, _ := sellerPayoutCLIFixture(t, "")
	if rc, _, msg := runSellerPayoutCLI(t, "status", "--config", cfg); rc != 1 || !strings.Contains(msg, "seller_treasury_address") {
		t.Fatalf("missing treasury must fail: %d %s", rc, msg)
	}
	cfg, _ = sellerPayoutCLIFixture(t, "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B")
	if rc, _, msg := runSellerPayoutCLI(t, "release-dropped", "--config", cfg, "--payout-id", "p1", "--reason", "dropped"); rc != 1 || !strings.Contains(msg, "seller verifier unavailable") {
		t.Fatalf("recovery without the pinned verifier must fail closed: %d %s", rc, msg)
	}
	if rc, _, _ := runSellerPayoutCLI(t, "reconcile-self-dealing", "--config", cfg, "--payout-id", "p1", "--reason", "x"); rc != 1 {
		t.Fatal("reconcile without the pinned verifier must fail closed")
	}
	if rc, _, _ := runSellerPayoutCLI(t, "release-dropped", "--config", cfg, "--reason", "x"); rc != 2 {
		t.Fatal("release without --payout-id is a usage error")
	}
}

func TestSellerPayoutCLINeverCreatesOrMigratesAndNeedsTheLiveLease(t *testing.T) {
	const tr = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	cfg, dbPath := sellerPayoutCLIFixture(t, tr)
	// A database no worker has used (a missing overlay, a wrong db_path) is refused.
	other := filepath.Join(t.TempDir(), "other.db")
	req, err := requestlog.OpenStore(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := billing.NewStore(req.DB()); err != nil {
		t.Fatal(err)
	}
	_ = req.Close()
	raw, _ := os.ReadFile(cfg)
	otherCfg := filepath.Join(t.TempDir(), "other.yaml")
	_ = os.WriteFile(otherCfg, []byte(strings.Replace(string(raw), dbPath, other, 1)), 0o600)
	if rc, _, msg := runSellerPayoutCLI(t, "pause", "--config", otherCfg, "--actor", "ops", "--reason", "x"); rc != 1 || !strings.Contains(msg, "no seller worker has used treasury") {
		t.Fatalf("pause without a lease row must be refused: %d %s", rc, msg)
	}
	if rc, ctl, _ := runSellerPayoutCLI(t, "pause", "--config", otherCfg, "--actor", "ops", "--reason", "pre-enable", "--force"); rc != 0 || !ctl.Paused {
		t.Fatalf("--force pause = %d %+v", rc, ctl)
	}
	// After a clean shutdown (lease row deleted) the control row still proves
	// this is the worker's database, so no --force is needed.
	if rc, ctl, msg := runSellerPayoutCLI(t, "resume", "--config", otherCfg, "--actor", "ops", "--reason", "restart gap"); rc != 0 || ctl.Paused {
		t.Fatalf("resume after the worker left a trace = %d %+v %s", rc, ctl, msg)
	}
	// A missing file is never created.
	gone := filepath.Join(t.TempDir(), "missing.db")
	_ = os.WriteFile(otherCfg, []byte(strings.Replace(string(raw), dbPath, gone, 1)), 0o600)
	if rc, _, _ := runSellerPayoutCLI(t, "pause", "--config", otherCfg, "--actor", "ops", "--reason", "x", "--force"); rc != 1 {
		t.Fatal("a missing database must fail")
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatal("the CLI must not create a database")
	}
	// A database without the seller tables is refused, and nothing is migrated.
	bare := filepath.Join(t.TempDir(), "bare.db")
	rl, err := requestlog.OpenStore(bare)
	if err != nil {
		t.Fatal(err)
	}
	_ = rl.Close()
	_ = os.WriteFile(otherCfg, []byte(strings.Replace(string(raw), dbPath, bare, 1)), 0o600)
	for _, cmd := range [][]string{{"status"}, {"pause", "--actor", "ops", "--reason", "x", "--force"}} {
		if rc, _, msg := runSellerPayoutCLI(t, append([]string{cmd[0], "--config", otherCfg}, cmd[1:]...)...); rc != 1 || !strings.Contains(msg, "is missing") {
			t.Fatalf("%s on an unmigrated database = %d %s", cmd[0], rc, msg)
		}
	}
	rl, err = requestlog.OpenStoreReadOnly(bare)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	var n int
	if err := rl.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'seller_%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the CLI created seller tables: %d %v", n, err)
	}
	// status on the live database reports where it looked and who holds the lease.
	var stdout, stderr bytes.Buffer
	if rc := runSellerPayoutIO([]string{"status", "--config", cfg}, &stdout, &stderr, time.Now); rc != 0 {
		t.Fatal(stderr.String())
	}
	var rep sellerPayoutReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || rep.DBPath != dbPath || rep.Lease == nil || rep.Lease.Host != "blue" || rep.SubmittedRows != 0 {
		t.Fatalf("status report = %s", stdout.String())
	}
}
