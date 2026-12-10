// Package instance owns gateway instance identity for zero-downtime
// blue/green deploys.
//
// Two gateway processes ("blue" and "green") may share one gateway.db while
// the old color drains. Each instance therefore has:
//
//   - its own settlement-journal directory (JournalDir), so neither process
//     ever re-drives an effect the other is still settling;
//   - an exclusive advisory lock (TryLock) held for the life of the process.
//     Holding a PEER's lock is the proof that the peer is dead, and is the
//     only thing that licenses recovering its journal or releasing its
//     reservations. Two processes of the same instance cannot run at once.
//
// The empty instance "" is the legacy single-process gateway. Gateways that
// predate this package never took its lock, so for "" a free lock is NOT
// proof of death: a peer additionally requires the retired marker
// (MarkRetired), written by the deploy tooling only after the legacy unit
// has stopped, cleared by any legacy-mode process at startup, ignored once
// the legacy journal is written after it (LegacyAdoptable), and consumed by
// the first successful adoption, so a stale marker cannot license a later one.
//
// A gateway binary that predates this package must never run alongside a
// color: its startup sweep is not owner-scoped and it never takes the lock.
// Roll back by swapping colors, not by starting an older binary.
package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

const (
	// Legacy is the single-process gateway (no blue/green).
	Legacy = ""
	// Blue and Green are the two blue/green deploy colors.
	Blue  = "blue"
	Green = "green"

	lockFileName    = ".instance.lock"
	retiredFileName = ".retired"
	dirMode         = 0o700
	fileMode        = 0o600
)

// ErrHeld means another live process holds the instance lock.
var ErrHeld = errors.New("gateway instance lock is held by a live process")

// Names lists every instance a gateway may run as.
func Names() []string { return []string{Legacy, Blue, Green} }

// Validate reports whether name is a known instance.
func Validate(name string) error {
	for _, known := range Names() {
		if name == known {
			return nil
		}
	}
	return fmt.Errorf("gateway instance %q must be one of \"\" (legacy), %q, %q", name, Blue, Green)
}

// Peers returns every known instance other than self.
func Peers(self string) []string {
	out := make([]string, 0, 2)
	for _, name := range Names() {
		if name != self {
			out = append(out, name)
		}
	}
	return out
}

// Label is a log-friendly name ("legacy" for "").
func Label(name string) string {
	if name == Legacy {
		return "legacy"
	}
	return name
}

// JournalDir returns the settlement-journal directory for instance, derived
// from the legacy directory base: base itself for the legacy instance, and
// the sibling "<base>-<color>" for a color.
func JournalDir(base, name string) string {
	if name == Legacy {
		return base
	}
	return filepath.Clean(base) + "-" + name
}

// Lock is a held instance lock.
type Lock struct {
	f    *os.File
	path string
}

// Path returns the lock file path.
func (l *Lock) Path() string { return l.path }

// TryLock takes the exclusive lock for the instance whose journal directory
// is dir, without blocking. It creates dir (0700) when missing. It returns
// ErrHeld when a live process holds the lock.
func TryLock(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("gateway instance lock: create dir %s: %w", dir, err)
	}
	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("gateway instance lock: open %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrHeld
		}
		return nil, fmt.Errorf("gateway instance lock: flock %s: %w", path, err)
	}
	return &Lock{f: f, path: path}, nil
}

// LockWithin retries TryLock until wait elapses. A starting process uses it
// because a peer's sweep may hold its lock for a moment; a lock still held
// after wait means another live process of the same instance.
func LockWithin(dir string, wait, step time.Duration) (*Lock, error) {
	if step <= 0 {
		step = 100 * time.Millisecond
	}
	deadline := time.Now().Add(wait)
	for {
		lock, err := TryLock(dir)
		if !errors.Is(err, ErrHeld) || !time.Now().Before(deadline) {
			return lock, err
		}
		time.Sleep(step)
	}
}

// Unlock releases the lock. Process exit releases it too.
func (l *Lock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// MarkRetired records that the legacy instance in dir has been stopped by
// the deploy tooling, so a color may adopt its leftovers.
func MarkRetired(dir string) error {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, retiredFileName), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), fileMode)
}

// Retired reports whether the retired marker is present in dir.
func Retired(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, retiredFileName))
	return err == nil
}

// LegacyAdoptable reports whether a peer may adopt the legacy instance in
// dir: the retired marker is present AND no file in dir (a journal segment)
// other than an adopter's own segments was modified after the marker was
// written. A pre-lock legacy binary never
// clears the marker, so a write after it is evidence that a legacy process
// is alive again and must not be adopted.
func LegacyAdoptable(dir string) bool {
	marker, err := os.Stat(filepath.Join(dir, retiredFileName))
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		// Adopter segments are written by a peer re-driving this journal
		// under the lock (a partial adoption); they are not evidence of a
		// live legacy writer, and counting them would block the adoption
		// from ever completing.
		if name == retiredFileName || name == lockFileName || entry.IsDir() || journal.IsAdopterSegment(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return false
		}
		if info.ModTime().After(marker.ModTime()) {
			return false
		}
	}
	return true
}

// ClearRetired removes the retired marker; a legacy-mode process calls it at
// startup because the legacy instance is alive again.
func ClearRetired(dir string) error {
	err := os.Remove(filepath.Join(dir, retiredFileName))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
