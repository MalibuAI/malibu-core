package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Environment overrides. Flags win over the environment, which wins over
// gateway.yaml. Blue/green units set these per color so both colors can
// share one gateway.yaml.
const (
	envListen        = "MACPROVIDER_GATEWAY_LISTEN"
	envInstance      = "MACPROVIDER_GATEWAY_INSTANCE"
	envShutdownDrain = "MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS"
	envPreDrain      = "MACPROVIDER_GATEWAY_PRE_DRAIN_SECONDS"
)

// maxPreDrain caps the pre-drain delay: after SIGTERM, /readyz answers 503
// for this long while the listener stays open and new requests are still
// served, so a health gate in front of several gateways can stop sending
// traffic before the listener closes. The stop grace of the unit or
// container must cover pre-drain + drain + the seller-report drain + a
// margin (TestShutdownSequenceFitsEveryStopGrace checks the shipped files;
// a value set in a host env file is not covered by that test).
const maxPreDrain = 30 * time.Second

// maxShutdownDrain caps the SIGTERM HTTP drain. The blue/green units give the
// old color this long to finish streams after traffic has moved; their
// systemd TimeoutStopSec must exceed it.
const maxShutdownDrain = 360 * time.Second

// instanceLockWait bounds how long a starting process waits for its own
// instance lock: a peer's dead-instance sweep may hold it for up to
// peerSweepTimeout.
var instanceLockWait = 45 * time.Second

// peerSweepTimeout bounds one dead-peer adoption, and therefore how long a
// sweep holds a peer's lock. It must stay well below instanceLockWait so a
// peer restarting mid-sweep waits for the sweep instead of exiting as
// "already running" (TestPeerSweepHoldsLockShorterThanStartupWait).
const peerSweepTimeout = 20 * time.Second

type runtimeOptions struct {
	// Listen overrides cfg.Address() when non-empty.
	Listen string
	// Instance is the blue/green instance ("" = legacy single process).
	Instance string
	// ShutdownDrain bounds the SIGTERM HTTP drain.
	ShutdownDrain time.Duration
	// PreDrain is how long the gateway keeps its listener open and serving
	// after SIGTERM while /readyz already answers 503 (0 = close at once,
	// the behaviour before /readyz).
	PreDrain time.Duration
}

func resolveRuntimeOptions(listenFlag, instanceFlag, drainFlag, preDrainFlag string, getenv func(string) string) (runtimeOptions, error) {
	pick := func(flagValue, env string) string {
		if v := strings.TrimSpace(flagValue); v != "" {
			return v
		}
		return strings.TrimSpace(getenv(env))
	}
	opts := runtimeOptions{
		Listen:        pick(listenFlag, envListen),
		Instance:      pick(instanceFlag, envInstance),
		ShutdownDrain: gracefulShutdownTimeout,
	}
	if err := instance.Validate(opts.Instance); err != nil {
		return runtimeOptions{}, err
	}
	if opts.Listen != "" {
		host, port, err := net.SplitHostPort(opts.Listen)
		if err != nil {
			return runtimeOptions{}, fmt.Errorf("listen address %q: %w", opts.Listen, err)
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return runtimeOptions{}, fmt.Errorf("listen address %q: port must be 1-65535", opts.Listen)
		}
		if host != "localhost" && net.ParseIP(host) == nil {
			// Also rejects an empty host, which would bind every interface.
			return runtimeOptions{}, fmt.Errorf("listen address %q: host must be an IP literal or localhost", opts.Listen)
		}
	}
	if raw := pick(drainFlag, envShutdownDrain); raw != "" {
		secs, err := strconv.Atoi(raw)
		// Compare whole seconds before converting so a huge value cannot
		// overflow time.Duration into a bound that passes the check.
		if err != nil || secs < 1 || secs > int(maxShutdownDrain/time.Second) {
			return runtimeOptions{}, fmt.Errorf("shutdown drain %q: must be 1-%d seconds", raw, int(maxShutdownDrain/time.Second))
		}
		opts.ShutdownDrain = time.Duration(secs) * time.Second
	}
	if raw := pick(preDrainFlag, envPreDrain); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < 0 || secs > int(maxPreDrain/time.Second) {
			return runtimeOptions{}, fmt.Errorf("pre-drain %q: must be 0-%d seconds", raw, int(maxPreDrain/time.Second))
		}
		opts.PreDrain = time.Duration(secs) * time.Second
	}
	return opts, nil
}

// validateInstanceListen requires a blue/green instance to bind a loopback
// address (behind the stable local proxy), whether the address came from
// --listen / the environment or from gateway.yaml. The legacy instance may
// bind whatever gateway.yaml allows.
func validateInstanceListen(name, addr string) error {
	if name == instance.Legacy {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q: blue/green instance %s must bind a loopback address behind the stable proxy", addr, name)
	}
	return nil
}

// listenAddress is the address the HTTP server binds.
func (o runtimeOptions) listenAddress(cfg config.Config) string {
	if o.Listen != "" {
		return o.Listen
	}
	return cfg.Address()
}

// acquireInstance takes this process's instance lock and returns the
// instance's journal directory. A legacy-mode process clears the legacy
// retired marker, because the legacy instance is alive again.
func acquireInstance(cfg config.Config, name string) (*instance.Lock, string, error) {
	dir := instance.JournalDir(cfg.SettlementJournalDir(), name)
	lock, err := instance.LockWithin(dir, instanceLockWait, 100*time.Millisecond)
	if err != nil {
		if errors.Is(err, instance.ErrHeld) {
			return nil, "", fmt.Errorf("gateway instance %s is already running (lock %s held)", instance.Label(name), dir)
		}
		return nil, "", err
	}
	if name == instance.Legacy {
		if err := instance.ClearRetired(dir); err != nil {
			_ = lock.Unlock()
			return nil, "", fmt.Errorf("clear legacy retired marker: %w", err)
		}
	}
	return lock, dir, nil
}

type peerReservationReleaser interface {
	ReleaseInstanceReservations(ctx context.Context, owner string, now time.Time) (quota, concurrency int64, err error)
}

type peerJournalRecoverer interface {
	RecoverPeerSettlementJournal(ctx context.Context, peer router.SettlementJournal, limit int) (router.SettlementJournalRecoverySummary, error)
}

type peerSweeper struct {
	self           string
	journalBase    string
	recoverJournal bool
	limit          int
	timeout        time.Duration
	openJournal    func(dir string) (*journal.Journal, error)
	recoverer      peerJournalRecoverer
	releaser       peerReservationReleaser
	now            func() time.Time
	// observe receives the duration of each periodic sweep; may be nil.
	observe func(time.Duration)
}

// sweepDeadPeers adopts the leftovers of every peer instance that is
// provably dead: it recovers the peer's settlement journal, then releases the
// peer's still-active reservations. A peer is dead only while THIS process
// holds the peer's instance lock, which it holds for the whole adoption, so a
// peer restarting concurrently waits (acquireInstance) instead of admitting
// requests whose reservations this sweep would then release. The legacy
// instance additionally needs its retired marker, because gateways that
// predate the lock never took it.
func (p peerSweeper) sweepDeadPeers(ctx context.Context) {
	for _, peer := range instance.Peers(p.self) {
		if ctx.Err() != nil {
			return
		}
		p.sweepPeer(ctx, peer)
	}
}

func (p peerSweeper) sweepPeer(ctx context.Context, peer string) {
	dir := instance.JournalDir(p.journalBase, peer)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return // that instance never ran on this host
	}
	if peer == instance.Legacy && !instance.LegacyAdoptable(dir) {
		return
	}
	lock, err := instance.TryLock(dir)
	if err != nil {
		if !errors.Is(err, instance.ErrHeld) {
			slog.Warn("gateway peer instance lock probe failed", "peer", instance.Label(peer), "error", err)
		}
		return
	}
	defer func() { _ = lock.Unlock() }()
	// Re-check under the lock: a legacy process may have started (and
	// cleared the marker, or written its journal) between the probe and the lock.
	if peer == instance.Legacy && !instance.LegacyAdoptable(dir) {
		return
	}

	sweepCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if p.recoverJournal {
		j, err := p.openJournal(dir)
		if err != nil {
			slog.Error("gateway peer settlement journal open failed; peer reservations left for the next sweep",
				"peer", instance.Label(peer), "error", err)
			return
		}
		summary, err := p.recoverer.RecoverPeerSettlementJournal(sweepCtx, j, p.limit)
		if closeErr := j.Close(); closeErr != nil {
			slog.Warn("gateway peer settlement journal close failed", "peer", instance.Label(peer), "error", closeErr)
		}
		if err != nil {
			slog.Error("gateway peer settlement journal recovery failed; peer reservations left for the next sweep",
				"peer", instance.Label(peer), "error", err)
			return
		}
		if summary.Scanned > 0 || summary.Unsealed > 0 {
			slog.Info("gateway peer settlement journal recovered",
				"peer", instance.Label(peer),
				"scanned", summary.Scanned, "recovered", summary.Recovered,
				"quarantined", summary.Quarantined, "errors", summary.Errors, "unsealed", summary.Unsealed)
		}
		if summary.Errors > 0 || summary.Retried > 0 || summary.Skipped > 0 || summary.Scanned >= p.limit {
			// Some effects still need a re-drive (failed, retrying, or past
			// this pass's limit): keep the peer's reservations so the next
			// sweep settles them through the reservation, not the fallback.
			return
		}
	}
	quota, concurrency, err := p.releaser.ReleaseInstanceReservations(sweepCtx, peer, p.now().UTC())
	if err != nil {
		slog.Warn("gateway dead peer reservation release failed; retried next sweep", "peer", instance.Label(peer), "error", err)
		return
	}
	if quota > 0 || concurrency > 0 {
		slog.Info("gateway dead peer reservations released",
			"peer", instance.Label(peer), "quota_reservations", quota, "concurrency_reservations", concurrency)
	}
	if peer == instance.Legacy {
		// Adoption complete: consume the marker so it can never license a
		// later adoption of a legacy process started after this point.
		if err := instance.ClearRetired(dir); err != nil {
			slog.Warn("gateway legacy retired marker clear failed", "error", err)
		} else {
			slog.Info("gateway retired legacy instance adopted; marker consumed")
		}
	}
}

func runPeerSweeper(ctx context.Context, p peerSweeper, interval time.Duration, phase loopPhase, guard ...func() (func(), bool)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	sweep := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		start := time.Now()
		p.sweepDeadPeers(ctx)
		if p.observe != nil {
			p.observe(time.Since(start))
		}
	}
	runEvery(ctx, interval, phase, sweep)
}
