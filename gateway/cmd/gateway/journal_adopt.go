package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Adoption of the settlement journal mirror after an unplanned promotion
// (SPEC-006 "Settlement journal adoption").

const (
	journalAdoptMarkerVersion = 1
	journalAdoptMarkerMax     = 64 << 10
	// journalAdoptedInfix names a mirror whose adoption finished.
	journalAdoptedInfix = ".adopted."
	// journalDiscardedInfix names a blocked mirror an operator discarded; not
	// an archive, so it takes none of the follower's archive slots.
	journalDiscardedInfix = ".discarded."
	// journalWatermarkFile, beside the mirror, keeps the start of the last
	// verified main-database pass across a standby restart.
	journalWatermarkFile = replica.JournalMirrorDirName + "-watermark.json"
	// journalAdoptMinMargin is the smallest re-check margin before the
	// watermark; the margin is max(5 min, 3 × replication interval).
	journalAdoptMinMargin = 5 * time.Minute
	// journalAdoptFastInterval is the adoption cadence while effects remain.
	journalAdoptFastInterval = time.Second
	// journalAdoptInheritedMax bounds the adopter segment names a marker
	// records, well inside journalAdoptMarkerMax.
	journalAdoptInheritedMax = 512
)

// Reasons an adoption is blocked.
const (
	adoptBlockedPeerAnswered   = "peer_answered"
	adoptBlockedNotAutomatic   = "not_automatic_role"
	adoptBlockedSourceUnknown  = "source_unknown"
	adoptBlockedSourceMismatch = "source_mismatch"
	adoptBlockedPlannedMark    = "planned_mark_present"
	adoptBlockedArchived       = "archived_during_promote"
	adoptBlockedUnreadable     = "marker_unreadable"
	adoptBlockedHeld           = "held_while_standby" // pending when held
	adoptBlockedStaleMarker    = "stale_marker"       // marker of an earlier promotion
	adoptBlockedPromoteRetried = "promote_retried"    // finished on a retry
)

// journalAdoptMarker is adopt.pending / adopt.blocked.
type journalAdoptMarker struct {
	Version        int       `json:"v"`
	Reason         string    `json:"reason,omitempty"`
	SourceDatabase string    `json:"source_database"`
	PromotedAt     time.Time `json:"promoted_at,omitzero"`
	// DBWatermark is when the last verified pass of the promoted main
	// database copy started (standby clock). Absent: every sealed settle
	// effect is re-checked.
	DBWatermark             *time.Time `json:"db_watermark,omitempty"`
	RevalidateMarginSeconds int64      `json:"revalidate_margin_seconds,omitempty"`
	// The mirror as the promotion left it, after its final pull (absent in
	// markers written before these fields and in operator-written ones):
	// bytes the primary served that the mirror lacked as of the follower's
	// last successful listing (a lower bound when the final pull failed),
	// seconds since it last had every byte (absent: it never caught up;
	// what the primary wrote since may be missing), the follower's last
	// error code.
	MirrorLagBytes   *int64 `json:"mirror_lag_bytes,omitempty"`
	MirrorLagSeconds *int64 `json:"mirror_lag_seconds,omitempty"`
	MirrorLastError  string `json:"mirror_last_error,omitempty"`
	// InheritedAdopterSegments names the adopter-tagged segments the mirror
	// held when the marker was written (a blue/green peer sweep wrote them
	// on the former primary; nothing writes into a marked mirror before the
	// adoption): their seals are re-checked like the former primary's own.
	// Absent (older or operator-written markers, too many names, listing
	// failed): the adopter counts every adopter segment present when it
	// opens the mirror as inherited (re-checked again after a restart,
	// idempotently).
	InheritedAdopterSegments *[]string `json:"inherited_adopter_segments,omitempty"`
}

// recordInheritedAdopterSegments records in m the adopter segments dir
// holds now, with those m already names; it leaves the field absent when
// they cannot be listed or are too many for a marker.
func recordInheritedAdopterSegments(m *journalAdoptMarker, dir string) {
	names, err := journal.ListAdopterSegments(dir)
	if err == nil && m.InheritedAdopterSegments != nil {
		for _, n := range *m.InheritedAdopterSegments {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
	}
	if err != nil || len(names) > journalAdoptInheritedMax {
		slog.Warn("replication: adopter segments of the journal mirror not recorded in the marker; the adopter lists them when it opens the mirror", "count", len(names), "error", err)
		m.InheritedAdopterSegments = nil
		return
	}
	m.InheritedAdopterSegments = &names
}

// sealedSince is the seal time from which settle effects are re-checked.
func (m journalAdoptMarker) sealedSince() time.Time {
	if m.DBWatermark == nil || m.DBWatermark.IsZero() {
		return time.Time{}
	}
	wm := *m.DBWatermark
	if !m.PromotedAt.IsZero() && wm.After(m.PromotedAt) {
		wm = m.PromotedAt // a clock step must not narrow the re-check
	}
	margin := max(time.Duration(m.RevalidateMarginSeconds)*time.Second, journalAdoptMinMargin)
	return wm.Add(-margin)
}

func journalRevalidateMargin(interval time.Duration) time.Duration {
	return max(journalAdoptMinMargin, 3*interval)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	return errors.Join(err, d.Close())
}

// writeJSONFileSynced writes v to dir/name through a temp file named
// tmpPattern: file and directory fsynced.
func writeJSONFileSynced(dir, name, tmpPattern string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(data, '\n'))
	err = errors.Join(err, f.Sync(), f.Close(), os.Chmod(tmp, 0o600))
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

func readJSONFile(path string, limit int64, v any) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > limit {
		return false, fmt.Errorf("%s is not a regular file of at most %d bytes", path, limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, v)
}

// writeJournalAdoptMarker writes a marker; its temp name is no segment,
// follower temp or hidden file.
func writeJournalAdoptMarker(dir, name string, m journalAdoptMarker) error {
	m.Version = journalAdoptMarkerVersion
	return writeJSONFileSynced(dir, name, "adopt.marker-*", m)
}

func readJournalAdoptMarker(dir, name string) (journalAdoptMarker, bool, error) {
	var m journalAdoptMarker
	ok, err := readJSONFile(filepath.Join(dir, name), journalAdoptMarkerMax, &m)
	if err == nil && ok && m.Version != journalAdoptMarkerVersion {
		err = fmt.Errorf("%s: unknown version %d", name, m.Version)
	}
	return m, ok, err
}

func removeJournalAdoptMarker(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(dir)
}

// journalWatermark is journalWatermarkFile.
type journalWatermark struct {
	Version           int       `json:"v"`
	VerifiedPassStart time.Time `json:"verified_pass_start"`
	SourceDatabase    string    `json:"source_database"`
}

// persistJournalWatermark records a verified main-database pass.
func persistJournalWatermark(mainDBPath string, start time.Time, source string) error {
	if source == "" {
		return nil
	}
	w := journalWatermark{Version: 1, VerifiedPassStart: start.UTC(), SourceDatabase: source}
	return writeJSONFileSynced(filepath.Dir(mainDBPath), journalWatermarkFile, journalWatermarkFile+".tmp-*", w)
}

func readJournalWatermark(mainDBPath string) (journalWatermark, bool) {
	var w journalWatermark
	ok, err := readJSONFile(filepath.Join(filepath.Dir(mainDBPath), journalWatermarkFile), 4096, &w)
	if err != nil || !ok || w.Version != 1 || w.VerifiedPassStart.IsZero() {
		return journalWatermark{}, false
	}
	return w, true
}

// noteJournalArchives counts mirror archives before promote's final pull
// (which archives on an identity change), once per promotion.
func (c *standbyController) noteJournalArchives() {
	if c.journal == nil || c.adoptArchives != nil {
		return
	}
	n, err := replica.CountJournalArchives(c.journal.f.Dir)
	if err != nil {
		n = -1
	}
	c.adoptArchives = &n
}

// noteVerifiedPass records the start of a verified database pass; the main
// database's is also kept beside the mirror for a promote after a restart.
func (c *standbyController) noteVerifiedPass(name, path string, start time.Time) {
	c.status.recordDBVerifiedPassStart(name, start)
	if name != mainDatabase || c.journal == nil {
		return
	}
	if err := persistJournalWatermark(path, start, c.journal.f.Status().SourceDatabase); err != nil {
		slog.Warn("replication standby: journal watermark not recorded", "error", err)
	}
}

// journalDBWatermark is the start of the last verified main-database pass:
// this process's, else the persisted one of the same source.
func (c *standbyController) journalDBWatermark(source string) *time.Time {
	if t, ok := c.status.lastVerifiedPassStart(mainDatabase); ok {
		return &t
	}
	if w, ok := readJournalWatermark(c.dbs[mainDatabase]); ok && source != "" && w.SourceDatabase == source {
		return &w.VerifiedPassStart
	}
	return nil
}

// writeJournalAdoption writes the adoption marker after a promote without a
// final sync. main is the promoted main database.
func (c *standbyController) writeJournalAdoption(main replica.PromoteResult, retried bool) {
	if c.journal == nil {
		return
	}
	dir := c.journal.f.Dir
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return // nothing was mirrored
	}
	// An older planned-promote mark must not stay beside adoption state.
	c.clearJournalPlannedPromote()
	m := journalAdoptMarker{
		PromotedAt:              time.Now().UTC(),
		RevalidateMarginSeconds: int64(journalRevalidateMargin(c.repl.Interval) / time.Second),
	}
	src, ok, err := replica.ReadJournalMirrorSource(dir)
	if ok {
		m.SourceDatabase = src.DatabaseID
	}
	m.DBWatermark = c.journalDBWatermark(m.SourceDatabase)
	fst := journalFollowerStatus(c.journal.f)
	m.MirrorLagBytes, m.MirrorLastError = &fst.LagBytes, fst.LastError
	if !fst.CaughtUpAt.IsZero() {
		lag := max(int64(m.PromotedAt.Sub(fst.CaughtUpAt)/time.Second), 0)
		m.MirrorLagSeconds = &lag
	}
	recordInheritedAdopterSegments(&m, dir)
	mainID, _, idErr := replica.ParseGeneration(main.Identity.String())
	archives, archErr := replica.CountJournalArchives(dir)
	stale, staleErr := replica.HasJournalAdoptMarker(dir)
	switch {
	case stale || staleErr != nil || c.adoptStaleHere(dir):
		m.Reason = adoptBlockedStaleMarker
	case retried:
		m.Reason = adoptBlockedPromoteRetried
	case err != nil || !ok:
		m.Reason = adoptBlockedSourceUnknown
	case !c.repl.Auto:
		m.Reason = adoptBlockedNotAutomatic
	case !c.adoptPeerGone:
		m.Reason = adoptBlockedPeerAnswered
	case src.Closed == replica.JournalClosedPlannedPromote:
		m.Reason = adoptBlockedPlannedMark
	case c.adoptArchives == nil || *c.adoptArchives < 0 || archErr != nil || archives != *c.adoptArchives:
		m.Reason = adoptBlockedArchived
	case idErr != nil || mainID != src.DatabaseID:
		m.Reason = adoptBlockedSourceMismatch
	}
	if m.Reason == adoptBlockedStaleMarker {
		blockStaleJournalMirror(dir, m)
		return
	}
	name := replica.JournalAdoptPendingFile
	if m.Reason != "" {
		name = replica.JournalAdoptBlockedFile
	}
	if err := writeJournalAdoptMarker(dir, name, m); err != nil {
		slog.Error("CRITICAL replication standby: journal adoption marker not written; use POST /admin/replication/adopt-journal", "error", err)
		return
	}
	slog.Warn("replication standby: settlement journal mirror marked for the new primary", "marker", name, "reason", m.Reason, "watermark_known", m.DBWatermark != nil,
		"mirror_lag_bytes", fst.LagBytes, "mirror_last_error", fst.LastError)
}

// blockStaleJournalMirror leaves a mirror found carrying a marker of an
// earlier promotion blocked: a blocked marker keeps its reason, a pending
// one is blocked, and when neither remains (the pending marker was removed
// but could not be blocked) adopt.blocked stale_marker is written from m.
func blockStaleJournalMirror(dir string, m journalAdoptMarker) {
	if err := blockStaleJournalAdoptions(dir); err != nil {
		slog.Error("CRITICAL replication standby: stale adoption marker neither blocked nor removed", "error", err)
	}
	if marked, err := replica.HasJournalAdoptMarker(dir); !marked && err == nil {
		m.Reason = adoptBlockedStaleMarker
		if err := writeJournalAdoptMarker(dir, replica.JournalAdoptBlockedFile, m); err != nil {
			slog.Error("CRITICAL replication standby: the journal mirror of an earlier promotion is left without a marker; settle it by hand or write adopt.blocked", "error", err)
		}
	}
	slog.Warn("replication standby: the journal mirror already carries an adoption marker; not adopted on its own")
}

// blockStaleJournalAdoption runs before a promote attempt commits: a marker
// in the mirror then is from an earlier promotion (adoptStaleDir keeps which
// directory, even once blockStaleJournalAdoptions removed the marker). A
// stale adopt.pending that can be neither blocked nor removed fails the
// promote, as it fails a standby start.
func (c *standbyController) blockStaleJournalAdoption() error {
	if c.journal == nil {
		return nil
	}
	dir := c.journal.f.Dir
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return nil // nothing was mirrored
	}
	if stale, err := replica.HasJournalAdoptMarker(dir); stale || err != nil {
		c.adoptStaleDir = fi
	}
	return blockStaleJournalAdoptions(dir)
}

// adoptStaleHere reports whether dir is the directory a promote attempt
// found carrying a marker (the follower may since have held it aside and
// started a new mirror under the same name).
func (c *standbyController) adoptStaleHere(dir string) bool {
	if c.adoptStaleDir == nil {
		return false
	}
	fi, err := os.Lstat(dir)
	return err == nil && os.SameFile(fi, c.adoptStaleDir)
}

// journalFollowerStatus reads the mirror's follower at promote; a test seam.
var journalFollowerStatus = (*replica.JournalFollower).Status

// writeStaleBlockedMarker writes the adopt.blocked of a stale pending
// marker; a test seam.
var writeStaleBlockedMarker = writeJournalAdoptMarker

// isMarkerPresent reports whether dir/name exists (Lstat succeeds).
func isMarkerPresent(dir, name string) bool {
	_, err := os.Lstat(filepath.Join(dir, name))
	return err == nil
}

// blockStaleJournalAdoptions runs at standby start: a pending marker is then
// from an earlier time as primary. It fails only when the pending marker
// could be neither blocked nor removed: it would then be adopted on its own
// at the next start as primary.
func blockStaleJournalAdoptions(dir string) error {
	m, ok, err := readJournalAdoptMarker(dir, replica.JournalAdoptPendingFile)
	if !ok && err == nil {
		return nil
	}
	var blockErr error
	_, bok, berr := readJournalAdoptMarker(dir, replica.JournalAdoptBlockedFile)
	switch {
	case bok:
		// A readable blocked marker wins over the pending one at load.
	case berr != nil && !isMarkerPresent(dir, replica.JournalAdoptBlockedFile):
		blockErr = berr // unreadable and maybe absent: not known to win
	case berr == nil:
		if err != nil {
			src, _, _ := replica.ReadJournalMirrorSource(dir)
			m = journalAdoptMarker{SourceDatabase: src.DatabaseID}
		}
		m.Reason = adoptBlockedStaleMarker
		if blockErr = writeStaleBlockedMarker(dir, replica.JournalAdoptBlockedFile, m); blockErr != nil {
			slog.Error("replication standby: stale adopt.pending not blocked; removing it", "error", blockErr)
		}
	} // an existing unreadable blocked marker wins too (marker_unreadable)
	// Even unblocked, a mirror without a marker is never adopted on its own.
	if err := removeJournalAdoptMarker(dir, replica.JournalAdoptPendingFile); err != nil {
		slog.Error("CRITICAL replication standby: stale adopt.pending not removed", "error", err)
		if blockErr != nil {
			what := "stale adopt.pending"
			if !ok {
				what = "adoption markers (unreadable)"
			}
			return fmt.Errorf("%s in %s neither blocked (%v) nor removed (make the directory searchable and writable, or once the former primary is known stopped write adopt.blocked or remove adopt.pending by hand): %w", what, filepath.Base(dir), blockErr, err)
		}
	}
	return nil
}

// journalAdoptRecoverer is the router's adoption pass.
type journalAdoptRecoverer interface {
	RecoverAdoptedSettlementJournal(ctx context.Context, j router.SettlementJournal, limit int, sealedSince time.Time) (router.SettlementJournalRecoverySummary, error)
}

// journalAdopter adopts a primary's mirror.
type journalAdopter struct {
	enabled bool
	base    string // the mirror directory; dir is it or its held copy
	dir     string
	limit   int
	keep    int // adopted mirrors kept (pruneAdoptedJournalMirrors)
	open    func(dir string, inherited []string) (*journal.Journal, error)
	mainID  func() (string, error) // this primary's main database id
	rec     journalAdoptRecoverer  // set once the router exists
	now     func() time.Time

	mu     sync.Mutex // one pass or request at a time; guards below
	marker journalAdoptMarker
	lock   *instance.Lock
	j      *journal.Journal
	st     atomic.Pointer[router.JournalAdoptionStatus]
	kick   chan struct{}
	// passFailures counts failed passes of pending adoptions since start.
	passFailures atomic.Uint64
}

func newJournalAdopter(cfg config.Config, o replicationOptions, mainDBPath string) *journalAdopter {
	a := &journalAdopter{
		enabled: o.Role == rolePrimary && o.JournalReplication && cfg.Settlement.JournalEnabled && mainDBPath != "",
		dir:     replica.JournalMirrorDir(mainDBPath),
		base:    replica.JournalMirrorDir(mainDBPath),
		limit:   cfg.Settlement.JournalRecoveryBatchLimit,
		keep:    cmp.Or(o.JournalAdoptedKeep, journalAdoptedKeepDefault),
		open: func(dir string, inherited []string) (*journal.Journal, error) {
			c := cfg // the mirror may be up to replica.JournalMirrorCap
			c.Settlement.JournalMaxTotalBytes = max(c.Settlement.JournalMaxTotalBytes, replica.JournalMirrorCap+64<<20)
			return openPeerSettlementJournal(c, dir, inherited...)
		},
		mainID: func() (string, error) {
			id, ok, err := replica.ReadSourceIdentity(mainDBPath)
			if err != nil || !ok {
				return "", fmt.Errorf("main database identity unreadable: %v", err)
			}
			mid, _, err := replica.ParseGeneration(id.String())
			return mid, err
		},
		now:  time.Now,
		kick: make(chan struct{}, 1),
	}
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionNone})
	return a
}

// set publishes st, noting a held mirror beside the one st describes and,
// but for state none, what the marker of a.marker recorded at the promotion.
// Callers set a.marker first (they hold a.mu, or nothing runs yet).
func (a *journalAdopter) set(st router.JournalAdoptionStatus) {
	if held := replica.JournalMirrorHeldDir(a.base); a.base != "" {
		if _, err := os.Lstat(held); err == nil {
			st.HeldMirror = true
		}
	}
	st.PromotedAt, st.PromoteMirrorLagBytes, st.PromoteMirrorLagSeconds, st.PromoteMirrorLastError = nil, nil, nil, ""
	if m := a.marker; st.State != router.JournalAdoptionNone {
		if !m.PromotedAt.IsZero() {
			t := m.PromotedAt
			st.PromotedAt = &t
		}
		// Copies: the published status shares nothing with a.marker.
		st.PromoteMirrorLagBytes, st.PromoteMirrorLagSeconds, st.PromoteMirrorLastError = copyInt64(m.MirrorLagBytes), copyInt64(m.MirrorLagSeconds), m.MirrorLastError
	}
	a.st.Store(&st)
}

func copyInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// status is the router's JournalAdoption hook.
func (a *journalAdopter) status() router.JournalAdoptionStatus { return *a.st.Load() }

// load reads the mirror's marker at startup.
func (a *journalAdopter) load() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if fi, err := os.Lstat(a.dir); err == nil && !fi.IsDir() {
		slog.Error("replication: journal mirror path is not a directory", "dir", filepath.Base(a.dir))
		return
	}
	// Blocked wins over pending (both exist only after a crash).
	if b, ok, err := readJournalAdoptMarker(a.dir, replica.JournalAdoptBlockedFile); (ok || err != nil) && a.enabled {
		if err != nil {
			src, _, _ := replica.ReadJournalMirrorSource(a.dir)
			a.marker = journalAdoptMarker{SourceDatabase: src.DatabaseID}
			_ = removeJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile)
			_ = a.blockLocked(adoptBlockedUnreadable)
			return
		}
		if rerr := removeJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile); rerr != nil {
			slog.Warn("replication: stale adopt.pending beside adopt.blocked not removed", "error", rerr)
		}
		if b.Reason == "" {
			b.Reason = adoptBlockedHeld // blocked by the follower, slot taken
		}
		a.marker = b
		a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionBlocked, Reason: b.Reason, SourceDatabase: b.SourceDatabase})
		return
	}
	m, ok, err := readJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile)
	if !a.enabled {
		_, bok, berr := readJournalAdoptMarker(a.dir, replica.JournalAdoptBlockedFile)
		held, _ := os.Lstat(replica.JournalMirrorHeldDir(a.base))
		if ok || err != nil || bok || berr != nil || held != nil {
			slog.Warn("replication: a settlement journal mirror waits for adoption, but journal replication is off", "env", envJournalReplication)
		}
		return
	}
	switch {
	case err != nil:
		slog.Error("replication: unreadable journal adoption marker; the mirror is not adopted until an operator asks", "error", err)
		src, _, _ := replica.ReadJournalMirrorSource(a.dir)
		a.marker = journalAdoptMarker{SourceDatabase: src.DatabaseID}
		_ = a.blockLocked(adoptBlockedUnreadable)
	case ok:
		a.marker = m
		a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionPending, SourceDatabase: m.SourceDatabase})
		slog.Warn("replication: adopting the settlement journal mirror of the former primary", "source_database", m.SourceDatabase, "revalidate_since", m.sealedSince())
	default:
		a.loadHeldLocked()
	}
}

// loadHeldLocked picks up the mirror held while a standby: blocked until an
// operator adopts or discards it.
func (a *journalAdopter) loadHeldLocked() {
	held := replica.JournalMirrorHeldDir(a.base)
	if fi, err := os.Lstat(held); err != nil || !fi.IsDir() {
		return
	}
	b, ok, err := readJournalAdoptMarker(held, replica.JournalAdoptBlockedFile)
	if !ok && err == nil {
		p, pok, perr := readJournalAdoptMarker(held, replica.JournalAdoptPendingFile)
		if pok && perr == nil {
			// The follower blocks before holding and at standby start: this
			// is an operator's adoption cut short. Resume it.
			a.dir, a.marker = held, p
			a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionPending, SourceDatabase: p.SourceDatabase})
			slog.Warn("replication: resuming the adoption of the held settlement journal mirror", "source_database", p.SourceDatabase)
			return
		}
		if perr != nil {
			b, ok, err = p, true, perr
		}
	}
	src, _, _ := replica.ReadJournalMirrorSource(held)
	if err != nil || !ok {
		b = journalAdoptMarker{SourceDatabase: src.DatabaseID} // unreadable or none
	}
	if b.Reason == "" {
		b.Reason = adoptBlockedHeld // a pending marker the follower blocked
	} // else the original reason stays: it decides force and refusal
	a.dir, a.marker = held, b
	err = writeJournalAdoptMarker(held, replica.JournalAdoptBlockedFile, b)
	if err == nil {
		err = removeJournalAdoptMarker(held, replica.JournalAdoptPendingFile)
	}
	if err != nil {
		slog.Warn("replication: held settlement journal mirror marker not rewritten", "error", err)
	}
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionBlocked, Reason: b.Reason, SourceDatabase: b.SourceDatabase, HeldMirror: true})
	slog.Error("replication: a journal mirror held while a standby awaits an operator (adopt or discard)", "source_database", b.SourceDatabase)
}

// blockLocked turns a pending adoption into a blocked one.
func (a *journalAdopter) blockLocked(reason string) error {
	m := a.marker
	m.Reason = reason
	if p := m.InheritedAdopterSegments; p != nil && len(*p) > journalAdoptInheritedMax {
		m.InheritedAdopterSegments = nil // too long for a marker
	}
	err := writeJournalAdoptMarker(a.dir, replica.JournalAdoptBlockedFile, m)
	if err == nil {
		err = removeJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile)
	}
	if err != nil {
		return err
	}
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionBlocked, Reason: reason, SourceDatabase: m.SourceDatabase})
	slog.Error("replication: the settlement journal mirror is not adopted", "reason", reason)
	return fmt.Errorf("journal adoption blocked: %s", reason)
}

// openLocked locks the mirror the marker names and opens it as an adopter.
func (a *journalAdopter) openLocked() error {
	if fi, err := os.Lstat(a.dir); err != nil || !fi.IsDir() {
		return a.blockLocked(adoptBlockedSourceUnknown) // TryLock would create it
	}
	lock, err := instance.TryLock(a.dir)
	if err != nil {
		return fmt.Errorf("journal mirror lock: %w", err)
	}
	src, ok, err := replica.ReadJournalMirrorSource(a.dir)
	switch {
	case err != nil:
		_ = lock.Unlock()
		return err
	case !ok || src.DatabaseID != a.marker.SourceDatabase:
		_ = lock.Unlock()
		return a.blockLocked(adoptBlockedSourceMismatch)
	case src.Closed == replica.JournalClosedPlannedPromote:
		_ = lock.Unlock()
		return a.blockLocked(adoptBlockedPlannedMark)
	}
	// As trigger does: only this primary's main database adopts. A database
	// imported or replaced under an old marker has another identity. An
	// unreadable identity adopts nothing and is retried.
	id, err := a.mainID()
	switch {
	case err != nil:
		_ = lock.Unlock()
		return err
	case id != src.DatabaseID:
		_ = lock.Unlock()
		return a.blockLocked(adoptBlockedSourceMismatch)
	}
	// Only adopter segments this adoption writes are its own; the rest came
	// with the mirror and their seals are re-checked.
	// A marker without the list gets the adopter segments present now, once:
	// kept for later opens and, when it fits, in adopt.pending.
	if a.marker.InheritedAdopterSegments == nil {
		names, err := journal.ListAdopterSegments(a.dir)
		if err != nil {
			_ = lock.Unlock()
			return err
		}
		m := a.marker
		m.InheritedAdopterSegments = &names
		if len(names) <= journalAdoptInheritedMax {
			if err := writeJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile, m); err != nil {
				// Kept for this process; a restart lists again (re-checks).
				slog.Warn("replication: adopter segment list not recorded in adopt.pending", "error", err)
			}
		}
		a.marker = m
		slog.Warn("replication: the adoption marker did not record the mirror's adopter segments; every one present now is re-checked", "count", len(names))
	}
	j, err := a.open(a.dir, *a.marker.InheritedAdopterSegments)
	if err != nil {
		_ = lock.Unlock()
		return err
	}
	a.lock, a.j = lock, j
	return nil
}

// pass runs one adoption pass; finishes once the mirror is settled.
func (a *journalAdopter) pass(ctx context.Context) (router.SettlementJournalRecoverySummary, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.status()
	if st.State != router.JournalAdoptionPending || a.rec == nil {
		return router.SettlementJournalRecoverySummary{}, nil
	}
	if a.j == nil {
		if err := a.openLocked(); err != nil {
			return router.SettlementJournalRecoverySummary{}, a.failed(err)
		}
	}
	since := a.marker.sealedSince()
	sum, err := a.rec.RecoverAdoptedSettlementJournal(ctx, a.j, a.limit, since)
	if err != nil {
		return sum, a.failed(err)
	}
	scan, err := a.j.ScanWith(journal.ScanOptions{Revalidate: true, SealedSince: since, RevalidateLimit: 1})
	if err != nil {
		return sum, a.failed(err)
	}
	st.LastError = ""
	st.Unsealed, st.RevalidateRemaining, st.Quarantined = int64(len(scan.Unsealed)), int64(scan.RevalidateTotal), int64(scan.Quarantined)
	a.set(st)
	if st.Unsealed == 0 && st.RevalidateRemaining == 0 && st.Quarantined == 0 {
		return sum, a.failed(a.finishLocked())
	}
	return sum, nil
}

// failed shows a pending adoption's last error in the status.
func (a *journalAdopter) failed(err error) error {
	if st := a.status(); err != nil && st.State == router.JournalAdoptionPending {
		st.LastError = "adoption_pass_failed" // the callers log the detail
		a.set(st)
		a.passFailures.Add(1)
	}
	return err
}

// journalAdoptMetricReasons are the blocked reasons a metric label names;
// any other (a marker written by hand) is "other".
var journalAdoptMetricReasons = map[string]bool{
	adoptBlockedPeerAnswered: true, adoptBlockedNotAutomatic: true, adoptBlockedSourceUnknown: true,
	adoptBlockedSourceMismatch: true, adoptBlockedPlannedMark: true, adoptBlockedArchived: true,
	adoptBlockedUnreadable: true, adoptBlockedHeld: true, adoptBlockedStaleMarker: true,
	adoptBlockedPromoteRetried: true,
}

// metrics formats the adoption's Prometheus series (a primary with journal
// replication on; nothing otherwise). It reads only the published status.
func (a *journalAdopter) metrics(b *strings.Builder, now time.Time) {
	if a == nil || !a.enabled {
		return
	}
	st := a.status()
	b.WriteString("# HELP gateway_settlement_journal_adoption_state State of the adoption of a former primary's settlement journal mirror (1 = current state).\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_state gauge\n")
	for _, state := range []string{router.JournalAdoptionNone, router.JournalAdoptionBlocked, router.JournalAdoptionPending, router.JournalAdoptionDone} {
		v := 0
		if st.State == state {
			v = 1
		}
		fmt.Fprintf(b, "gateway_settlement_journal_adoption_state{state=%q} %d\n", state, v)
	}
	b.WriteString("# HELP gateway_settlement_journal_adoption_blocked Why the adoption is blocked (1 while blocked, by reason).\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_blocked gauge\n")
	if st.State == router.JournalAdoptionBlocked {
		reason := st.Reason
		if !journalAdoptMetricReasons[reason] {
			reason = "other"
		}
		fmt.Fprintf(b, "gateway_settlement_journal_adoption_blocked{reason=%q} 1\n", reason)
	}
	b.WriteString("# HELP gateway_settlement_journal_adoption_unsealed Unsealed effects left in the adopted mirror after the last pass.\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_unsealed gauge\n")
	fmt.Fprintf(b, "gateway_settlement_journal_adoption_unsealed %d\n", st.Unsealed)
	b.WriteString("# HELP gateway_settlement_journal_adoption_revalidate_remaining Sealed effects of the adopted mirror still to re-check after the last pass.\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_revalidate_remaining gauge\n")
	fmt.Fprintf(b, "gateway_settlement_journal_adoption_revalidate_remaining %d\n", st.RevalidateRemaining)
	b.WriteString("# HELP gateway_settlement_journal_adoption_quarantined Quarantined effects in the adopted mirror; they keep the adoption pending.\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_quarantined gauge\n")
	fmt.Fprintf(b, "gateway_settlement_journal_adoption_quarantined %d\n", st.Quarantined)
	b.WriteString("# HELP gateway_settlement_journal_adoption_age_seconds Seconds since the promotion that marked the mirror, while its adoption is pending or blocked.\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_age_seconds gauge\n")
	if (st.State == router.JournalAdoptionPending || st.State == router.JournalAdoptionBlocked) && st.PromotedAt != nil {
		fmt.Fprintf(b, "gateway_settlement_journal_adoption_age_seconds %.3f\n", max(now.Sub(*st.PromotedAt).Seconds(), 0))
	}
	b.WriteString("# HELP gateway_settlement_journal_adoption_held_mirror A mirror held while this gateway was a standby waits beside the live one (1).\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_held_mirror gauge\n")
	held := 0
	if st.HeldMirror {
		held = 1
	}
	fmt.Fprintf(b, "gateway_settlement_journal_adoption_held_mirror %d\n", held)
	b.WriteString("# HELP gateway_settlement_journal_adoption_pass_failures_total Failed passes of a pending adoption since start.\n")
	b.WriteString("# TYPE gateway_settlement_journal_adoption_pass_failures_total counter\n")
	fmt.Fprintf(b, "gateway_settlement_journal_adoption_pass_failures_total %d\n", a.passFailures.Load())
}

// finishLocked renames the mirror to <dir>.adopted.<ts>, then drops its
// marker. The lock is an flock on an open fd: it follows the rename.
func (a *journalAdopter) finishLocked() error {
	err := a.j.Close()
	a.j = nil
	defer func() {
		_ = a.lock.Unlock()
		a.lock = nil
	}()
	if err != nil {
		return err // seals maybe not durable: opened again next pass
	}
	dst := a.dir + journalAdoptedInfix + strconv.FormatInt(a.now().Unix(), 10)
	for i := 1; ; i++ {
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		dst = fmt.Sprintf("%s%s%d-%d", a.dir, journalAdoptedInfix, a.now().Unix(), i)
	}
	if err := os.Rename(a.dir, dst); err != nil {
		return err
	}
	if err := errors.Join(syncDir(filepath.Dir(a.dir)), removeJournalAdoptMarker(dst, replica.JournalAdoptPendingFile)); err != nil {
		slog.Warn("replication: adopted settlement journal mirror renamed; marker cleanup incomplete", "dir", dst, "error", err)
	}
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionDone, SourceDatabase: a.marker.SourceDatabase})
	slog.Info("replication: the settlement journal mirror of the former primary is adopted", "dir", filepath.Base(dst))
	if n, err := pruneAdoptedJournalMirrors(a.base, a.keep, dst); err != nil {
		slog.Warn("replication: older adopted settlement journal mirrors not all removed", "removed", n, "keep", a.keep, "error", err)
	} else if n > 0 {
		slog.Info("replication: older adopted settlement journal mirrors removed", "removed", n, "keep", a.keep)
	}
	wasHeld := a.dir == replica.JournalMirrorHeldDir(a.base)
	if a.dir = a.base; !wasHeld {
		a.loadHeldLocked() // a held mirror is next, blocked
	}
	return nil
}

// journalAdoptedRe matches what follows the mirror directory's name in an
// adopted mirror's: [.held].adopted.<unix-ts>[-N].
var journalAdoptedRe = regexp.MustCompile(`^(\.held)?\.adopted\.([0-9]{1,19})(-([0-9]{1,9}))?$`)

// pruneAdoptedJournalMirrors keeps the keep newest adopted mirrors beside
// base (by the time in their name) and removes the older ones; protect is
// never removed. Only real directories named as finishLocked names them are
// candidates: never the live mirror, its held copy, an archive or a
// discarded mirror. A candidate that still carries an adoption marker, or
// whose lock another process holds, is kept.
func pruneAdoptedJournalMirrors(base string, keep int, protect string) (int, error) {
	if keep < 1 {
		keep = 1
	}
	parent, name := filepath.Dir(base), filepath.Base(base)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0, err
	}
	type cand struct {
		path   string
		ts, n  int64
		marked bool
	}
	var cands []cand
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), name)
		m := journalAdoptedRe.FindStringSubmatch(rest)
		if !ok || m == nil || e.Type()&os.ModeType != os.ModeDir {
			continue // a symlink or file is never a candidate
		}
		ts, err1 := strconv.ParseInt(m[2], 10, 64)
		n, err2 := int64(0), error(nil)
		if m[4] != "" {
			n, err2 = strconv.ParseInt(m[4], 10, 64)
		}
		if err1 != nil || err2 != nil {
			continue
		}
		cands = append(cands, cand{path: filepath.Join(parent, e.Name()), ts: ts, n: n})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].ts != cands[j].ts {
			return cands[i].ts > cands[j].ts
		}
		if cands[i].n != cands[j].n {
			return cands[i].n > cands[j].n
		}
		return cands[i].path > cands[j].path
	})
	removed := 0
	var errs []error
	for i, c := range cands {
		if i < keep || c.path == filepath.Clean(protect) {
			continue
		}
		if fi, err := os.Lstat(c.path); err != nil || !fi.IsDir() {
			continue // replaced since the listing
		}
		if marked, err := replica.HasJournalAdoptMarker(c.path); marked || err != nil {
			slog.Warn("replication: adopted settlement journal mirror kept: it still carries an adoption marker", "dir", filepath.Base(c.path), "error", err)
			continue
		}
		lock, err := instance.TryLock(c.path)
		if err != nil {
			slog.Warn("replication: adopted settlement journal mirror kept: in use", "dir", filepath.Base(c.path), "error", err)
			continue
		}
		err = os.RemoveAll(c.path)
		_ = lock.Unlock()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	if removed > 0 {
		errs = append(errs, syncDir(parent))
	}
	return removed, errors.Join(errs...)
}

// startup runs the bounded pass before the gateway listens.
func (a *journalAdopter) startup(ctx context.Context) {
	if a.status().State != router.JournalAdoptionPending {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, settlementJournalRecoveryTimeout)
	sum, err := a.pass(pctx)
	cancel()
	st := a.status()
	if err != nil {
		slog.Error("CRITICAL replication: journal adoption startup pass failed; serving anyway, the adoption goes on", "error", err)
	}
	slog.Info("replication: journal adoption startup pass", "scanned", sum.Scanned, "recovered", sum.Recovered, "skipped", sum.Skipped,
		"errors", sum.Errors, "state", st.State, "unsealed", st.Unsealed, "revalidate_remaining", st.RevalidateRemaining, "quarantined", st.Quarantined)
}

// run drives a pending adoption: every second while effects remain, else
// every interval, at once on request.
func (a *journalAdopter) run(ctx context.Context, interval time.Duration, guard func() (func(), bool)) {
	if !a.enabled {
		return
	}
	defer a.close()
	lastErr := ""
	for {
		delay := interval
		if a.status().State == router.JournalAdoptionPending {
			if release, ok := guard(); ok {
				pctx, cancel := context.WithTimeout(ctx, settlementJournalRecoveryTimeout)
				_, err := a.pass(pctx)
				cancel()
				release()
				if msg := fmt.Sprint(err); err != nil && msg != lastErr {
					slog.Warn("replication: journal adoption pass failed", "error", err)
					lastErr = msg
				} else if err == nil {
					lastErr = ""
				}
			}
			if st := a.status(); st.State == router.JournalAdoptionPending && st.Unsealed+st.RevalidateRemaining > 0 {
				delay = journalAdoptFastInterval
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-a.kick:
			t.Stop()
		case <-t.C:
		}
	}
}

// close releases the mirror on shutdown.
func (a *journalAdopter) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.j != nil {
		_ = a.j.Close()
		a.j = nil
	}
	if a.lock != nil {
		_ = a.lock.Unlock()
		a.lock = nil
	}
}

// trigger is POST /admin/replication/adopt-journal: it turns the live
// mirror (never an archive) into a pending adoption.
func (a *journalAdopter) trigger(ctx context.Context, force bool) (router.JournalAdoptionStatus, error) {
	refuse := func(code, msg string) (router.JournalAdoptionStatus, error) {
		return a.status(), &router.JournalAdoptionError{Code: code, Message: msg}
	}
	if !a.enabled {
		return refuse("journal_replication_off", "Settlement journal replication is off")
	}
	if !force {
		// A peer silent now proves nothing about the former primary; only
		// the operator states it is stopped.
		return refuse("journal_adoption_needs_force", "Adopt only with force, once the former primary is stopped")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch a.status().State {
	case router.JournalAdoptionPending:
		return refuse("journal_adoption_running", "The journal adoption is already running")
	case router.JournalAdoptionDone:
		return refuse("journal_adoption_done", "The journal mirror is already adopted")
	}
	// a.dir is the held mirror only while the live one has no marker.
	if fi, err := os.Lstat(a.dir); err != nil || !fi.IsDir() {
		return refuse("journal_mirror_absent", "There is no settlement journal mirror to adopt")
	}
	src, ok, err := replica.ReadJournalMirrorSource(a.dir)
	if err != nil || !ok {
		return refuse("journal_mirror_source_unknown", "The mirror does not say which database it follows")
	}
	if src.Closed == replica.JournalClosedPlannedPromote {
		return refuse("journal_mirror_planned_promote", "The mirror's primary was promoted away with a final sync and settles its own effects")
	}
	m, blocked, err := readJournalAdoptMarker(a.dir, replica.JournalAdoptBlockedFile)
	switch {
	case err != nil:
		m, blocked = journalAdoptMarker{}, false // no watermark: every sealed settle effect is re-checked
	case blocked && m.SourceDatabase != src.DatabaseID:
		return refuse("journal_mirror_source_mismatch", "The blocked marker names another database than the mirror")
	case blocked && (m.Reason == adoptBlockedSourceMismatch || m.Reason == adoptBlockedArchived || m.Reason == adoptBlockedSourceUnknown):
		// Not (all of) this database's journal: settled by hand.
		return refuse("journal_mirror_not_adoptable", "The mirror was blocked as "+m.Reason+"; it is not adopted through this route")
	}
	if id, err := a.mainID(); err != nil || id != src.DatabaseID {
		return refuse("journal_mirror_source_mismatch", "The mirror follows another database than this primary's")
	}
	if !blocked {
		m = journalAdoptMarker{}
	}
	// Every adopter segment present now is inherited: one an adoption of
	// this mirror cut short wrote (before a role change, say) proves only
	// that database's rows, so it is re-checked, idempotently.
	recordInheritedAdopterSegments(&m, a.dir)
	m.SourceDatabase, m.Reason = src.DatabaseID, ""
	if err := writeJournalAdoptMarker(a.dir, replica.JournalAdoptPendingFile, m); err != nil {
		return a.status(), err
	}
	if err := removeJournalAdoptMarker(a.dir, replica.JournalAdoptBlockedFile); err != nil {
		return a.status(), err
	}
	a.marker = m
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionPending, SourceDatabase: m.SourceDatabase})
	select {
	case a.kick <- struct{}{}:
	default:
	}
	return a.status(), nil
}

// discard renames a blocked mirror to <dir>.discarded.<ts>[-N], unadopted;
// the operator settles its effects by hand.
func (a *journalAdopter) discard(ctx context.Context) (router.JournalAdoptionStatus, error) {
	refuse := func(code, msg string) (router.JournalAdoptionStatus, error) {
		return a.status(), &router.JournalAdoptionError{Code: code, Message: msg}
	}
	if !a.enabled {
		return refuse("journal_replication_off", "Settlement journal replication is off")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status().State != router.JournalAdoptionBlocked || a.j != nil { // blocked never holds it open
		return refuse("journal_adoption_not_blocked", "Only a blocked journal mirror is discarded")
	}
	if fi, err := os.Lstat(a.dir); err != nil || !fi.IsDir() {
		return refuse("journal_mirror_absent", "There is no settlement journal mirror to discard")
	}
	lock, err := instance.TryLock(a.dir)
	if err != nil {
		return a.status(), fmt.Errorf("journal mirror lock: %w", err)
	}
	dst := ""
	for i := 0; ; i++ {
		dst = a.dir + journalDiscardedInfix + strconv.FormatInt(a.now().Unix(), 10)
		if i > 0 {
			dst = fmt.Sprintf("%s-%d", dst, i)
		}
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			_ = lock.Unlock()
			return a.status(), err
		}
	}
	err = os.Rename(a.dir, dst)
	_ = lock.Unlock()
	if err != nil {
		return a.status(), err
	}
	if err := errors.Join(syncDir(filepath.Dir(a.base)), removeJournalAdoptMarker(dst, replica.JournalAdoptBlockedFile)); err != nil {
		slog.Warn("replication: discarded settlement journal mirror archived; marker cleanup incomplete", "dir", filepath.Base(dst), "error", err)
	}
	source, wasHeld := a.marker.SourceDatabase, a.dir == replica.JournalMirrorHeldDir(a.base)
	a.dir, a.marker = a.base, journalAdoptMarker{}
	a.set(router.JournalAdoptionStatus{State: router.JournalAdoptionNone})
	if !wasHeld {
		a.loadHeldLocked() // a held mirror is next, blocked
	}
	slog.Warn("replication: blocked settlement journal mirror discarded unadopted", "source_database", source, "archive", filepath.Base(dst))
	return router.JournalAdoptionStatus{State: router.JournalAdoptionNone, SourceDatabase: source}, nil
}
