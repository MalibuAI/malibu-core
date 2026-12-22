package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveRuntimeOptions(t *testing.T) {
	opts, err := resolveRuntimeOptions("", "", "", "", envMap(nil))
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if opts.Listen != "" || opts.Instance != "" || opts.ShutdownDrain != gracefulShutdownTimeout {
		t.Fatalf("defaults=%+v; legacy behavior must be unchanged", opts)
	}
	cfg := config.Default()
	if opts.listenAddress(cfg) != cfg.Address() {
		t.Fatalf("listenAddress without override=%q want %q", opts.listenAddress(cfg), cfg.Address())
	}

	env := envMap(map[string]string{envListen: "127.0.0.1:19444", envInstance: "green", envShutdownDrain: "360"})
	opts, err = resolveRuntimeOptions("", "", "", "", env)
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	if opts.Listen != "127.0.0.1:19444" || opts.Instance != "green" || opts.ShutdownDrain != 360*time.Second {
		t.Fatalf("env opts=%+v", opts)
	}
	if opts.listenAddress(cfg) != "127.0.0.1:19444" {
		t.Fatalf("listenAddress=%q", opts.listenAddress(cfg))
	}
	// Flags win over the environment.
	opts, err = resolveRuntimeOptions("127.0.0.1:19443", "blue", "120", "", env)
	if err != nil || opts.Listen != "127.0.0.1:19443" || opts.Instance != "blue" || opts.ShutdownDrain != 120*time.Second {
		t.Fatalf("flag precedence opts=%+v err=%v", opts, err)
	}

	// Legacy mode may bind a non-loopback address (as gateway.yaml may).
	if _, err := resolveRuntimeOptions("0.0.0.0:9443", "", "", "", envMap(nil)); err != nil {
		t.Fatalf("legacy 0.0.0.0: %v", err)
	}
	if _, err := resolveRuntimeOptions("localhost:19443", "green", "", "", envMap(nil)); err != nil {
		t.Fatalf("green localhost: %v", err)
	}
	for _, bad := range []struct{ listen, inst, drain string }{
		{":19443", "", ""},
		{":19443", "blue", ""},
		{"19443", "", ""},
		{"127.0.0.1:0", "", ""},
		{"127.0.0.1:70000", "", ""},
		{"gateway.internal:19443", "", ""},
		{"", "red", ""},
		{"", "", "0"},
		{"", "", "361"},
		{"", "", "abc"},
	} {
		if _, err := resolveRuntimeOptions(bad.listen, bad.inst, bad.drain, "", envMap(nil)); err == nil {
			t.Fatalf("accepted listen=%q instance=%q drain=%q", bad.listen, bad.inst, bad.drain)
		}
	}
}

func testJournalConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Settlement.JournalDir = filepath.Join(t.TempDir(), "settlement-journal")
	return cfg
}

func TestAcquireInstanceIsExclusivePerInstance(t *testing.T) {
	cfg := testJournalConfig(t)
	old := instanceLockWait
	instanceLockWait = 50 * time.Millisecond
	t.Cleanup(func() { instanceLockWait = old })

	blue, dir, err := acquireInstance(cfg, "blue")
	if err != nil {
		t.Fatalf("acquire blue: %v", err)
	}
	defer blue.Unlock()
	if dir != cfg.Settlement.JournalDir+"-blue" {
		t.Fatalf("blue journal dir=%q", dir)
	}
	if _, _, err := acquireInstance(cfg, "blue"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second blue err=%v, want already running", err)
	}
	green, _, err := acquireInstance(cfg, "green")
	if err != nil {
		t.Fatalf("green must start alongside blue: %v", err)
	}
	defer green.Unlock()
}

func TestAcquireLegacyInstanceClearsRetiredMarker(t *testing.T) {
	cfg := testJournalConfig(t)
	if err := instance.MarkRetired(cfg.Settlement.JournalDir); err != nil {
		t.Fatalf("MarkRetired: %v", err)
	}
	lock, dir, err := acquireInstance(cfg, instance.Legacy)
	if err != nil {
		t.Fatalf("acquire legacy: %v", err)
	}
	defer lock.Unlock()
	if dir != cfg.Settlement.JournalDir || instance.Retired(dir) {
		t.Fatalf("legacy dir=%q retired=%v; a live legacy process must clear the marker", dir, instance.Retired(dir))
	}
}

type fakePeerRecoverer struct {
	calls   []string
	summary router.SettlementJournalRecoverySummary
	err     error
}

func (f *fakePeerRecoverer) RecoverPeerSettlementJournal(_ context.Context, peer router.SettlementJournal, _ int) (router.SettlementJournalRecoverySummary, error) {
	f.calls = append(f.calls, peer.(*journal.Journal).Dir())
	return f.summary, f.err
}

type fakePeerReleaser struct{ owners []string }

func (f *fakePeerReleaser) ReleaseInstanceReservations(_ context.Context, owner string, _ time.Time) (int64, int64, error) {
	f.owners = append(f.owners, owner)
	return 1, 1, nil
}

func newTestSweeper(cfg config.Config, self string, rec *fakePeerRecoverer, rel *fakePeerReleaser) peerSweeper {
	return peerSweeper{
		self:           self,
		journalBase:    cfg.SettlementJournalDir(),
		recoverJournal: true,
		limit:          100,
		timeout:        5 * time.Second,
		openJournal:    func(dir string) (*journal.Journal, error) { return openPeerSettlementJournal(cfg, dir) },
		recoverer:      rec,
		releaser:       rel,
		now:            time.Now,
	}
}

func TestPeerSweepAdoptsOnlyProvablyDeadPeers(t *testing.T) {
	cfg := testJournalConfig(t)
	base := cfg.SettlementJournalDir()
	rec, rel := &fakePeerRecoverer{}, &fakePeerReleaser{}
	sweeper := newTestSweeper(cfg, "green", rec, rel)

	// Nothing ever ran: no dirs, nothing adopted.
	sweeper.sweepDeadPeers(context.Background())
	if len(rec.calls) != 0 || len(rel.owners) != 0 {
		t.Fatalf("adopted peers that never ran: %v %v", rec.calls, rel.owners)
	}

	// Blue is alive (holds its lock): never adopted.
	blueLock, err := instance.TryLock(instance.JournalDir(base, "blue"))
	if err != nil {
		t.Fatalf("lock blue: %v", err)
	}
	// Legacy dir exists, lock free, but no retired marker: an old binary
	// that never takes the lock may still be serving.
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	sweeper.sweepDeadPeers(context.Background())
	if len(rec.calls) != 0 || len(rel.owners) != 0 {
		t.Fatalf("adopted a live peer: %v %v", rec.calls, rel.owners)
	}

	// Blue exits: adopted (journal recovered, then reservations released).
	_ = blueLock.Unlock()
	sweeper.sweepDeadPeers(context.Background())
	if len(rec.calls) != 1 || rec.calls[0] != base+"-blue" || len(rel.owners) != 1 || rel.owners[0] != "blue" {
		t.Fatalf("dead blue adoption calls=%v owners=%v", rec.calls, rel.owners)
	}
	// The sweep released blue's lock: blue can start again.
	again, err := instance.TryLock(base + "-blue")
	if err != nil {
		t.Fatalf("blue lock still held after sweep: %v", err)
	}
	_ = again.Unlock()

	// Deploy tooling retires the legacy unit: adopted.
	if err := instance.MarkRetired(base); err != nil {
		t.Fatal(err)
	}
	rec.calls, rel.owners = nil, nil
	sweeper.sweepDeadPeers(context.Background())
	if len(rel.owners) != 2 || rel.owners[0] != "" || rel.owners[1] != "blue" {
		t.Fatalf("owners after legacy retirement=%q want [\"\" blue]", rel.owners)
	}
	// The adoption consumed the marker: a legacy process started later is
	// never adopted on a stale mark.
	if instance.Retired(base) {
		t.Fatal("retired marker not consumed by the legacy adoption")
	}
	rec.calls, rel.owners = nil, nil
	sweeper.sweepDeadPeers(context.Background())
	for _, owner := range rel.owners {
		if owner == "" {
			t.Fatal("legacy adopted again without a fresh marker")
		}
	}
}

func TestPeerSweepHoldsLockShorterThanStartupWait(t *testing.T) {
	// A peer restarting while this process sweeps it must wait the sweep
	// out, not exit as "already running".
	if peerSweepTimeout*2 > instanceLockWait {
		t.Fatalf("peerSweepTimeout=%s must be at most half of instanceLockWait=%s", peerSweepTimeout, instanceLockWait)
	}
}

func TestPeerSweepRefusesLegacyJournalWrittenAfterMarker(t *testing.T) {
	cfg := testJournalConfig(t)
	base := cfg.SettlementJournalDir()
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := instance.MarkRetired(base); err != nil {
		t.Fatal(err)
	}
	segment := filepath.Join(base, "segment-1-1.jsonl")
	if err := os.WriteFile(segment, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(segment, future, future); err != nil {
		t.Fatal(err)
	}
	rec, rel := &fakePeerRecoverer{}, &fakePeerReleaser{}
	newTestSweeper(cfg, "green", rec, rel).sweepDeadPeers(context.Background())
	if len(rec.calls) != 0 || len(rel.owners) != 0 {
		t.Fatalf("adopted a legacy instance that wrote after retirement: %v %v", rec.calls, rel.owners)
	}
}

func TestPeerSweepKeepsReservationsWhileEffectsRemainUnsealed(t *testing.T) {
	cfg := testJournalConfig(t)
	if err := os.MkdirAll(cfg.SettlementJournalDir()+"-blue", 0o700); err != nil {
		t.Fatal(err)
	}
	for name, rec := range map[string]*fakePeerRecoverer{
		"error":   {err: errors.New("coordinator down")},
		"errors":  {summary: router.SettlementJournalRecoverySummary{Errors: 1}},
		"retried": {summary: router.SettlementJournalRecoverySummary{Retried: 1}},
		"limit":   {summary: router.SettlementJournalRecoverySummary{Scanned: 100}},
		"skipped": {summary: router.SettlementJournalRecoverySummary{Skipped: 1}},
	} {
		rel := &fakePeerReleaser{}
		newTestSweeper(cfg, "green", rec, rel).sweepDeadPeers(context.Background())
		if len(rec.calls) != 1 || len(rel.owners) != 0 {
			t.Fatalf("%s: recover calls=%d releases=%v, want 1 and none", name, len(rec.calls), rel.owners)
		}
	}
}

func TestPeerSweepStopsOnShutdown(t *testing.T) {
	cfg := testJournalConfig(t)
	if err := os.MkdirAll(cfg.SettlementJournalDir()+"-blue", 0o700); err != nil {
		t.Fatal(err)
	}
	rec, rel := &fakePeerRecoverer{}, &fakePeerReleaser{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	newTestSweeper(cfg, "green", rec, rel).sweepDeadPeers(ctx)
	done := make(chan struct{})
	go func() {
		runPeerSweeper(ctx, newTestSweeper(cfg, "green", rec, rel), time.Millisecond, loopPhase{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runPeerSweeper did not stop on a cancelled context")
	}
	if len(rec.calls) != 0 || len(rel.owners) != 0 {
		t.Fatalf("swept after shutdown: %v %v", rec.calls, rel.owners)
	}
}

func TestValidateInstanceListen(t *testing.T) {
	for _, ok := range []struct{ inst, addr string }{
		{"", "0.0.0.0:9443"},
		{"blue", "127.0.0.1:19443"},
		{"green", "[::1]:19444"},
		{"green", "localhost:19444"},
	} {
		if err := validateInstanceListen(ok.inst, ok.addr); err != nil {
			t.Fatalf("validateInstanceListen(%q, %q): %v", ok.inst, ok.addr, err)
		}
	}
	// Colors must be loopback whether the address came from a flag or from
	// gateway.yaml (cfg.Address()).
	for _, bad := range []struct{ inst, addr string }{
		{"blue", "0.0.0.0:19443"},
		{"green", "10.0.0.5:19444"},
		{"blue", ":19443"},
	} {
		if err := validateInstanceListen(bad.inst, bad.addr); err == nil {
			t.Fatalf("validateInstanceListen(%q, %q) accepted", bad.inst, bad.addr)
		}
	}
}

func TestPartialLegacyAdoptionDoesNotBlockTheNextSweep(t *testing.T) {
	// The adopter's own seals land in adopter-tagged segments in the legacy
	// directory; they must not read as a live legacy writer.
	cfg := testJournalConfig(t)
	base := cfg.SettlementJournalDir()
	if err := instance.MarkRetired(base); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(base, ".retired"), past, past); err != nil {
		t.Fatal(err)
	}
	peer, err := openPeerSettlementJournal(cfg, base)
	if err != nil {
		t.Fatalf("open peer journal: %v", err)
	}
	if err := peer.WriteSeal(journal.Key{AccountID: "a", RequestID: "r", Effect: journal.EffectSettle}, journal.SealSettled); err != nil {
		t.Fatalf("adopter seal: %v", err)
	}
	_ = peer.Close()
	if !instance.LegacyAdoptable(base) {
		t.Fatal("an adopter's own seal segment blocked further adoption")
	}
	// The first pass stopped early (e.g. a coordinator blip): no release,
	// marker kept; the next sweep resumes.
	failing := &fakePeerRecoverer{summary: router.SettlementJournalRecoverySummary{Errors: 1}}
	rel := &fakePeerReleaser{}
	newTestSweeper(cfg, "green", failing, rel).sweepDeadPeers(context.Background())
	if len(failing.calls) != 1 || len(rel.owners) != 0 || !instance.Retired(base) {
		t.Fatalf("partial pass calls=%d releases=%v retired=%v", len(failing.calls), rel.owners, instance.Retired(base))
	}
	ok := &fakePeerRecoverer{}
	newTestSweeper(cfg, "green", ok, rel).sweepDeadPeers(context.Background())
	if len(ok.calls) != 1 || len(rel.owners) != 1 || rel.owners[0] != "" || instance.Retired(base) {
		t.Fatalf("resumed adoption calls=%d owners=%q retired=%v", len(ok.calls), rel.owners, instance.Retired(base))
	}
}
