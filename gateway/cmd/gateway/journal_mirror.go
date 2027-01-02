package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

// The standby's settlement journal mirror (envJournalReplication on): a
// replica.JournalFollower on its own goroutine, beside the 30 s database
// pass loop, on a 1 s long-poll cadence. It never touches the database
// copies, their status entries or the parity checks.
//
// It joins the promotion protocol: while ctrl.pauseReq is set no pass runs
// (promote cancels the running one and takes journalSem), promote makes one
// last bounded pull, and once ctrl.halted is set the follower is closed for
// good and its mirror lock released.

// Journal mirror loop cadences.
const (
	// journalMirrorUnsupportedRetry: a primary that does not serve its
	// journal is asked again this rarely.
	journalMirrorUnsupportedRetry = 60 * time.Second
	// journalMirrorFullRetry: a full mirror is checked again this often.
	journalMirrorFullRetry = 30 * time.Second
	// journalMirrorMaxBackoff bounds the retry after any other error.
	journalMirrorMaxBackoff = 30 * time.Second
	// journalMirrorMinPass keeps passes at least this far apart.
	journalMirrorMinPass = time.Second
	// journalFinalPullTimeout bounds promote's last pull.
	journalFinalPullTimeout = 2 * time.Second
)

// standbyJournal is the journal mirror of a standby.
type standbyJournal struct {
	f *replica.JournalFollower
	// sem is held by a running pass, and by promote while paused.
	sem       chan struct{}
	unpauseCh chan struct{}
	cancelMu  sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
}

// newStandbyJournal returns the journal mirror of a standby whose main
// database is at mainDBPath, or nil when envJournalReplication is off. Stale
// pending markers are blocked either way; one that can be neither blocked
// nor removed fails the standby start.
func newStandbyJournal(o replicationOptions, mainDBPath string, client *http.Client) (*standbyJournal, error) {
	if strings.TrimSpace(mainDBPath) == "" {
		return nil, nil
	}
	dir := replica.JournalMirrorDir(mainDBPath)
	if err := errors.Join(blockStaleJournalAdoptions(dir), blockStaleJournalAdoptions(replica.JournalMirrorHeldDir(dir))); err != nil {
		return nil, err
	}
	if !o.JournalReplication {
		return nil, nil
	}
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return &standbyJournal{
		f: &replica.JournalFollower{
			Dir:      replica.JournalMirrorDir(mainDBPath),
			BaseURL:  o.PeerURL,
			Client:   client,
			Database: mainDatabase,
		},
		sem:       sem,
		unpauseCh: make(chan struct{}, 1),
		done:      make(chan struct{}),
	}, nil
}

func (j *standbyJournal) release() {
	select {
	case j.sem <- struct{}{}:
	default:
	}
}

func (j *standbyJournal) setCancel(fn context.CancelFunc) {
	j.cancelMu.Lock()
	j.cancel = fn
	j.cancelMu.Unlock()
}

func (j *standbyJournal) cancelActive() {
	j.cancelMu.Lock()
	fn := j.cancel
	j.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (j *standbyJournal) signalUnpause() {
	select {
	case j.unpauseCh <- struct{}{}:
	default:
	}
}

// journalMirrorDelay is the wait before the next pass.
func journalMirrorDelay(err error, started, now time.Time, backoff *time.Duration) time.Duration {
	switch {
	case err == nil:
		*backoff = 0
		return max(journalMirrorMinPass-now.Sub(started), 0)
	case errors.Is(err, replica.ErrJournalUnsupported):
		*backoff = 0
		return journalMirrorUnsupportedRetry
	case errors.Is(err, replica.ErrJournalMirrorFull):
		*backoff = 0
		return journalMirrorFullRetry
	}
	if *backoff == 0 {
		*backoff = time.Second
	} else {
		*backoff = min(*backoff*2, journalMirrorMaxBackoff)
	}
	return *backoff
}

// runJournalMirror runs the mirror until ctx ends or the standby halts,
// then closes the follower (releasing the mirror lock) and closes
// j.done.
func (c *standbyController) runJournalMirror(ctx context.Context) {
	j := c.journal
	defer close(j.done)
	defer func() {
		if err := j.f.Close(); err != nil {
			slog.Warn("replication standby: journal mirror lock release failed", "error", err)
		}
	}()
	slog.Info("replication standby: following the settlement journal", "mirror", replica.JournalMirrorDirName)
	var backoff time.Duration
	lastErr := ""
	for {
		if c.halted.Load() || ctx.Err() != nil {
			return
		}
		select {
		case <-j.sem:
		case <-ctx.Done():
			return
		case <-c.haltedCh:
			return
		}
		if c.halted.Load() {
			j.release()
			return
		}
		if c.pauseReq.Load() {
			j.release()
			select {
			case <-ctx.Done():
				return
			case <-c.haltedCh:
				return
			case <-j.unpauseCh:
			}
			continue
		}
		passCtx, cancel := context.WithCancel(ctx)
		j.setCancel(cancel)
		// promote may have set pauseReq before the cancel was registered.
		if c.pauseReq.Load() || c.halted.Load() {
			j.setCancel(nil)
			cancel()
			j.release()
			continue
		}
		started := time.Now()
		_, err := j.f.Pass(passCtx)
		cancelled := passCtx.Err() != nil
		j.setCancel(nil)
		cancel()
		j.release()
		if cancelled {
			continue // paused, halted or shutting down
		}
		// The unsealed count, outside the pass: a promote never waits for
		// this read of the mirror.
		j.f.ScanUnsealed()
		if err != nil {
			if code := j.f.Status().LastError; code != lastErr {
				slog.Warn("replication standby: journal mirror pass failed", "code", code, "error", err)
				lastErr = code
			}
		} else if lastErr != "" {
			slog.Info("replication standby: journal mirror following again")
			lastErr = ""
		}
		delay := journalMirrorDelay(err, started, time.Now(), &backoff)
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.haltedCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// pauseJournal stops the journal mirror between passes: it cancels the
// running pass and waits for it. The caller set pauseReq. A nil error
// means the caller holds the mirror until resumeJournal.
func (c *standbyController) pauseJournal(ctx context.Context) error {
	if c.journal == nil {
		return nil
	}
	c.journal.cancelActive()
	// An idle loop answers at once, even with ctx already done.
	select {
	case <-c.journal.sem:
		return nil
	default:
	}
	select {
	case <-c.journal.sem:
		return nil
	case <-c.journal.done:
		// The loop has ended: no pass can run.
		return nil
	case <-ctx.Done():
		return fmt.Errorf("journal mirror pass did not stop: %w", ctx.Err())
	}
}

// resumeJournal gives the mirror back after pauseJournal (after pauseReq
// was cleared, or with the standby halted, in which case the loop ends).
func (c *standbyController) resumeJournal() {
	if c.journal == nil {
		return
	}
	c.journal.signalUnpause()
	c.journal.release()
}

// finalJournalPull is promote's last best-effort copy of the primary's
// journal, at most journalFinalPullTimeout, skipped when the last request
// to the primary failed in transport or the primary does not serve its
// journal. The caller holds the mirror (pauseJournal).
func (c *standbyController) finalJournalPull(parent context.Context) {
	if c.journal == nil {
		return
	}
	st := c.journal.f.Status()
	if st.Unreachable || !st.Supported || st.Stopped {
		slog.Info("replication standby: promote skips the final journal pull", "unreachable", st.Unreachable, "supported", st.Supported)
		return
	}
	ctx, cancel := context.WithTimeout(parent, journalFinalPullTimeout)
	defer cancel()
	res, err := c.journal.f.FinalPull(ctx)
	if err != nil {
		slog.Warn("replication standby: final journal pull incomplete", "error", err, "bytes", res.Written)
		return
	}
	slog.Info("replication standby: final journal pull", "bytes", res.Written, "caught_up", res.CaughtUp)
}

// markJournalPlannedPromote records, before stopJournal, that this gateway
// was promoted with a final sync: its mirror is then reused, not archived,
// when it becomes a standby again (replica.JournalClosedPlannedPromote).
func (c *standbyController) markJournalPlannedPromote() {
	if c.journal == nil {
		return
	}
	if dir := c.journal.f.Dir; c.adoptStaleHere(dir) {
		// Found marked before the commit: stays blocked, never planned.
		src, _, _ := replica.ReadJournalMirrorSource(dir)
		blockStaleJournalMirror(dir, journalAdoptMarker{SourceDatabase: src.DatabaseID, PromotedAt: time.Now().UTC()})
		return
	}
	if err := markJournalPlanned(c.journal.f); err != nil {
		slog.Warn("replication standby: journal mirror planned-promote mark failed", "error", err)
	}
}

// markJournalPlanned writes the planned-promote mark; a test seam.
var markJournalPlanned = (*replica.JournalFollower).MarkPlannedPromote

// clearJournalPlannedPromote drops a mark left from an earlier planned
// promotion: a promote without a final sync may leave the mirror holding
// the only copy of an unreachable primary's effects.
func (c *standbyController) clearJournalPlannedPromote() {
	if c.journal == nil {
		return
	}
	if err := c.journal.f.ClearPlannedPromote(); err != nil {
		slog.Warn("replication standby: journal mirror planned-promote mark not cleared", "error", err)
	}
}

// stopJournal closes the follower for good (the standby halted). The
// caller holds the mirror, so no pass runs.
func (c *standbyController) stopJournal() {
	if c.journal == nil {
		return
	}
	if err := c.journal.f.Close(); err != nil {
		slog.Warn("replication standby: journal mirror lock release failed", "error", err)
	}
}

// journalReplicaPayload is the top-level journal_replica object of the
// standby's /readyz and /admin/replication/status. gateway-roll.sh does not
// read it; it is not part of "databases" or of any parity key.
type journalReplicaPayload struct {
	Enabled        bool     `json:"enabled"`
	Supported      bool     `json:"supported"`
	SourceDatabase string   `json:"source_database"`
	Segments       int      `json:"segments"`
	LagBytes       int64    `json:"lag_bytes"`
	LagSeconds     *float64 `json:"lag_seconds"`
	Verified       bool     `json:"verified"`
	VerifiedAt     string   `json:"verified_at,omitempty"`
	Unsealed       *int     `json:"unsealed"`
	Archives       int      `json:"archives"`
	LastError      string   `json:"last_error"`
	// Held: a mirror awaiting adoption is kept aside (see
	// replica.JournalFollowerStatus.Held).
	Held               bool   `json:"held_for_adoption"`
	HeldSourceDatabase string `json:"held_source_database,omitempty"`
}

func journalReplicaStatus(f *replica.JournalFollower, now time.Time) *journalReplicaPayload {
	if f == nil {
		return &journalReplicaPayload{}
	}
	st := f.Status()
	p := &journalReplicaPayload{
		Enabled:        !st.Stopped,
		Supported:      st.Supported,
		SourceDatabase: st.SourceDatabase,
		Segments:       st.Segments,
		LagBytes:       st.LagBytes,
		Verified:       st.Verified,
		Archives:       st.Archives,
		LastError:      st.LastError,
		Held:           st.Held,

		HeldSourceDatabase: st.HeldSourceDatabase,
	}
	if !st.CaughtUpAt.IsZero() {
		lag := max(now.Sub(st.CaughtUpAt).Seconds(), 0)
		p.LagSeconds = &lag
	}
	if !st.VerifiedAt.IsZero() {
		p.VerifiedAt = st.VerifiedAt.UTC().Format(time.RFC3339)
	}
	if !st.UnsealedAt.IsZero() {
		n := st.Unsealed
		p.Unsealed = &n
	}
	return p
}

// journalReplicaMetrics formats the mirror's Prometheus series.
func journalReplicaMetrics(b *strings.Builder, f *replica.JournalFollower, now time.Time) {
	if f == nil {
		return
	}
	st := f.Status()
	b.WriteString("# HELP gateway_settlement_journal_replica_lag_seconds Seconds since the journal mirror last had every byte the primary served.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_lag_seconds gauge\n")
	if !st.CaughtUpAt.IsZero() {
		fmt.Fprintf(b, "gateway_settlement_journal_replica_lag_seconds %.3f\n", max(now.Sub(st.CaughtUpAt).Seconds(), 0))
	}
	b.WriteString("# HELP gateway_settlement_journal_replica_lag_bytes Journal bytes the primary served that the mirror does not have.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_lag_bytes gauge\n")
	fmt.Fprintf(b, "gateway_settlement_journal_replica_lag_bytes %d\n", st.LagBytes)
	b.WriteString("# HELP gateway_settlement_journal_replica_verify_failures_total Journal mirror segments that differed from the primary's prefix hash.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_verify_failures_total counter\n")
	fmt.Fprintf(b, "gateway_settlement_journal_replica_verify_failures_total %d\n", st.VerifyFailures)
	b.WriteString("# HELP gateway_settlement_journal_replica_archives Journal mirror archives kept beside the mirror; at 8 the mirror stops.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_archives gauge\n")
	fmt.Fprintf(b, "gateway_settlement_journal_replica_archives %d\n", st.Archives)
	b.WriteString("# HELP gateway_settlement_journal_replica_held A journal mirror awaiting adoption is kept aside (1) until an operator adopts or discards it on a primary.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_held gauge\n")
	held := 0
	if st.Held {
		held = 1
	}
	fmt.Fprintf(b, "gateway_settlement_journal_replica_held %d\n", held)
	b.WriteString("# HELP gateway_settlement_journal_replica_pull_errors_total Failed journal mirror requests and writes, by code.\n")
	b.WriteString("# TYPE gateway_settlement_journal_replica_pull_errors_total counter\n")
	codes := make([]string, 0, len(st.PullErrors))
	for code := range st.PullErrors {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		fmt.Fprintf(b, "gateway_settlement_journal_replica_pull_errors_total{code=%q} %d\n", code, st.PullErrors[code])
	}
}
