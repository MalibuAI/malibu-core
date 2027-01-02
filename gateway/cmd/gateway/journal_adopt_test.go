package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// adoptHarness is a standby with a mirror of the primary's journal and a
// verified copy of its main database, ready to be promoted.
type adoptHarness struct {
	*promoteHarness
	db     string
	cancel context.CancelFunc
}

func newAdoptHarness(t *testing.T) *adoptHarness {
	t.Helper()
	h := newPromoteHarness(t)
	h.ctrl.repl.Auto = true
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.ctrl.runJournalMirror(ctx)
	h.waitMirror(t, h.p.keys[len(h.p.keys)-1])
	if _, err := runSyncFinalCore(ctx, h.ctrl.repl, h.ctrl.dbs, h.ctrl.followers, io.Discard); err != nil {
		t.Fatalf("copy the main database: %v", err)
	}
	return &adoptHarness{promoteHarness: h, db: h.ctrl.dbs[mainDatabase], cancel: cancel}
}

func (h *adoptHarness) promoteWith(t *testing.T, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	h.ctrl.handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("promote %d %s", rr.Code, rr.Body.String())
	}
}

// primary starts the promoted gateway's adopter and router, the way main
// does. The router's coordinator counts every call.
func (h *adoptHarness) primary(t *testing.T) (*journalAdopter, *int) {
	t.Helper()
	calls := new(int)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(coord.Close)
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = h.db
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Settlement.JournalRecoveryGraceSeconds = 0
	store, err := sqlite.Open(context.Background(), h.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	a := newJournalAdopter(cfg, replicationOptions{Role: rolePrimary, JournalReplication: true, Interval: 30 * time.Second}, h.db)
	a.load()
	a.rec = newGatewayRouter(cfg, store, store, nil, http.DefaultClient, nil)
	t.Cleanup(a.close)
	return a, calls
}

func usageRows(t *testing.T, db string) int64 {
	t.Helper()
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int64
	if err := conn.QueryRow(`SELECT COUNT(*) FROM usage_events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func adoptedDirs(t *testing.T, mirror string) []string {
	t.Helper()
	m, err := filepath.Glob(mirror + journalAdoptedInfix + "*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func markerFiles(mirror string) (pending, blocked bool) {
	_, e1 := os.Lstat(filepath.Join(mirror, replica.JournalAdoptPendingFile))
	_, e2 := os.Lstat(filepath.Join(mirror, replica.JournalAdoptBlockedFile))
	return e1 == nil, e2 == nil
}

// T-9 / T-12 through the promote and the adopter: a promotion with the peer
// gone writes adopt.pending; the new primary settles every effect exactly
// once across a restart in the middle, renames the mirror and drops the
// marker.
func TestJournalAdoptAfterPeerGonePromote(t *testing.T) {
	h := newAdoptHarness(t)
	effects := int64(len(h.p.keys))
	src, _, err := replica.ReadJournalMirrorSource(h.mirror)
	if err != nil || src.DatabaseID == "" {
		t.Fatalf("mirror source %+v %v", src, err)
	}
	// The standby loop's hook after a verified main-database pass; then a
	// standby restart forgets it in memory.
	wm := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	h.ctrl.noteVerifiedPass(mainDatabase, h.db, wm)
	h.ctrl.status = newStandbyStatus([]string{mainDatabase}, false, "test")
	h.p.srv.Close() // the primary is gone
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile)
	if err != nil || !ok || m.Reason != "" || m.SourceDatabase != src.DatabaseID || m.PromotedAt.IsZero() || m.RevalidateMarginSeconds != 300 || m.DBWatermark == nil || !m.DBWatermark.Equal(wm) {
		t.Fatalf("adopt.pending %+v ok=%v err=%v", m, ok, err)
	}
	if _, blocked := markerFiles(h.mirror); blocked {
		t.Fatal("adopt.blocked beside adopt.pending")
	}
	if n := usageRows(t, h.db); n != 0 {
		t.Fatalf("setup: the database copy already has %d usage rows", n)
	}

	// First start: a short pass, then the process dies.
	a, calls := h.primary(t)
	if st := a.status(); st.State != router.JournalAdoptionPending || st.Pending() == 0 || st.SourceDatabase != src.DatabaseID {
		t.Fatalf("status after load %+v, want pending", st)
	}
	// The mirror lock is taken: the pass fails, the status says so and the
	// adoption stays pending.
	held, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatal(err)
	}
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionPending || st.LastError != "adoption_pass_failed" || st.Pending() == 0 || usageRows(t, h.db) != 0 {
		t.Fatalf("status with the mirror locked %+v, want pending with last_error", st)
	}
	_ = held.Unlock()
	a.limit = 2
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionPending || st.Unsealed != effects-2 || st.LastError != "" {
		t.Fatalf("status after a limited pass %+v, want %d unsealed", st, effects-2)
	}
	if n := usageRows(t, h.db); n != 2 {
		t.Fatalf("usage rows %d after the limited pass, want 2", n)
	}
	if _, err := instance.TryLock(h.mirror); err == nil {
		t.Fatal("the adopter does not hold the mirror lock")
	}
	a.close()

	// Restart. The rename fails first: pending, nothing settled twice.
	a, calls2 := h.primary(t)
	_ = os.Chmod(filepath.Dir(h.mirror), 0o555)
	a.startup(context.Background())
	_ = os.Chmod(filepath.Dir(h.mirror), 0o755)
	if st := a.status(); st.State != router.JournalAdoptionPending || st.LastError == "" || usageRows(t, h.db) != effects {
		t.Fatalf("status with the rename failing %+v", st)
	}
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionDone || st.Pending() != 0 {
		t.Fatalf("status after the restart %+v, want done", st)
	}
	if n := usageRows(t, h.db); n != effects {
		t.Fatalf("usage rows %d, want exactly one per effect (%d)", n, effects)
	}
	if *calls+*calls2 != 0 {
		t.Fatalf("%d coordinator calls for settle effects", *calls+*calls2)
	}
	if _, err := os.Lstat(h.mirror); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mirror directory still there: %v", err)
	}
	dirs := adoptedDirs(t, h.mirror)
	if len(dirs) != 1 {
		t.Fatalf("adopted dirs %v, want one", dirs)
	}
	if p, b := markerFiles(dirs[0]); p || b {
		t.Fatalf("marker kept in the adopted dir: pending=%v blocked=%v", p, b)
	}
	if n, err := replica.CountJournalArchives(h.mirror); err != nil || n != 0 {
		t.Fatalf("archives %d %v: an adopted mirror is no archive", n, err)
	}
	res, err := journal.ScanDir(dirs[0])
	if err != nil || len(res.Unsealed) != 0 {
		t.Fatalf("adopted mirror unsealed %d err %v", len(res.Unsealed), err)
	}
	// Nothing to adopt any more.
	if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_adoption_done") {
		t.Fatalf("trigger after done: %v", err)
	}
}

// A database imported or replaced under a pending mirror gets a new identity
// at startup (StartGeneration). The automatic adoption must then block as
// source_mismatch and re-drive nothing into it, across a restart too.
func TestJournalAdoptPendingMirrorOfAnotherMainDatabaseBlocks(t *testing.T) {
	h := newAdoptHarness(t)
	src, _, err := replica.ReadJournalMirrorSource(h.mirror)
	if err != nil || src.DatabaseID == "" {
		t.Fatalf("mirror source %+v %v", src, err)
	}
	h.p.srv.Close() // the primary is gone: adopt.pending
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	if pending, blocked := markerFiles(h.mirror); !pending || blocked {
		t.Fatalf("setup: pending=%v blocked=%v, want adopt.pending", pending, blocked)
	}
	// As after a db-import: the identity file no longer matches, the
	// primary's start makes a new one.
	if err := os.Remove(h.db + replica.IdentitySuffix); err != nil {
		t.Fatal(err)
	}
	id, renewed, err := replica.StartGeneration(context.Background(), h.db)
	if mid, _, _ := replica.ParseGeneration(id.String()); err != nil || !renewed || mid == src.DatabaseID {
		t.Fatalf("setup: new identity %s renewed=%v err=%v", id, renewed, err)
	}
	for restart := range 2 {
		a, calls := h.primary(t)
		a.startup(context.Background())
		if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedSourceMismatch || st.Pending() != 0 {
			t.Fatalf("start %d: status %+v, want blocked source_mismatch", restart, st)
		}
		if n := usageRows(t, h.db); n != 0 || *calls != 0 {
			t.Fatalf("start %d: usage rows %d, coordinator calls %d: another database's effects were re-driven", restart, n, *calls)
		}
		m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
		if pending, _ := markerFiles(h.mirror); pending || err != nil || !ok || m.Reason != adoptBlockedSourceMismatch || m.SourceDatabase != src.DatabaseID {
			t.Fatalf("start %d: adopt.blocked %+v ok=%v err=%v pending=%v", restart, m, ok, err, pending)
		}
		if dirs := adoptedDirs(t, h.mirror); len(dirs) != 0 {
			t.Fatalf("start %d: mirror renamed as adopted: %v", restart, dirs)
		}
		res, err := journal.ScanDir(h.mirror)
		if err != nil || len(res.Unsealed) != len(h.p.keys) {
			t.Fatalf("start %d: mirror unsealed %d err %v, want all %d effects untouched", restart, len(res.Unsealed), err, len(h.p.keys))
		}
		lock, err := instance.TryLock(h.mirror)
		if err != nil {
			t.Fatalf("start %d: mirror lock kept after the block: %v", restart, err)
		}
		_ = lock.Unlock()
		if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_mirror_not_adoptable") {
			t.Fatalf("start %d: forced trigger: %v", restart, err)
		}
		a.close()
	}
}

// An unreadable main database identity adopts nothing and blocks nothing:
// the adoption stays pending and goes on once the identity reads again.
// A promoted database keeps its id through the primary's StartGeneration.
func TestJournalAdoptUnreadableMainIdentityRetries(t *testing.T) {
	h := newAdoptHarness(t)
	h.p.srv.Close()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	if _, renewed, err := replica.StartGeneration(context.Background(), h.db); err != nil || renewed {
		t.Fatalf("setup: the promoted identity was renewed=%v err=%v", renewed, err)
	}
	a, calls := h.primary(t)
	idFile := h.db + replica.IdentitySuffix
	if err := os.Rename(idFile, idFile+".away"); err != nil {
		t.Fatal(err)
	}
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionPending || st.LastError != "adoption_pass_failed" {
		t.Fatalf("status %+v, want pending with last_error", st)
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d, coordinator calls %d with the identity unreadable", n, *calls)
	}
	if pending, blocked := markerFiles(h.mirror); !pending || blocked {
		t.Fatalf("markers pending=%v blocked=%v, want adopt.pending kept", pending, blocked)
	}
	lock, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatalf("mirror lock kept after the failed pass: %v", err)
	}
	_ = lock.Unlock()
	if err := os.Rename(idFile+".away", idFile); err != nil {
		t.Fatal(err)
	}
	a.startup(context.Background())
	if n := usageRows(t, h.db); a.status().State != router.JournalAdoptionDone || n != int64(len(h.p.keys)) || *calls != 0 {
		t.Fatalf("state %s rows %d calls %d, want done with one row per effect", a.status().State, n, *calls)
	}
}

func isAdoptRefusal(err error, code string) bool {
	var e *router.JournalAdoptionError
	return errors.As(err, &e) && e.Code == code
}

// T-10: a promotion while the peer still answers writes adopt.blocked and
// nothing is adopted; the operator endpoint then runs the adoption.
func TestJournalAdoptBlockedWhilePeerAnswers(t *testing.T) {
	h := newAdoptHarness(t)
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
	if err != nil || !ok || m.Reason != adoptBlockedPeerAnswered {
		t.Fatalf("adopt.blocked %+v ok=%v err=%v", m, ok, err)
	}
	if pending, _ := markerFiles(h.mirror); pending {
		t.Fatal("adopt.pending written although the peer answered")
	}
	a, calls := h.primary(t)
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedPeerAnswered || st.Pending() != 0 {
		t.Fatalf("status %+v, want blocked", st)
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d, coordinator calls %d: a blocked mirror must not be settled", n, *calls)
	}
	lock, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatalf("a blocked mirror was opened: %v", err)
	}
	_ = lock.Unlock()

	unchanged := func(code string) {
		t.Helper()
		if p, b := markerFiles(h.mirror); p || !b || a.status().State != router.JournalAdoptionBlocked || usageRows(t, h.db) != 0 {
			t.Fatalf("after the %s refusal: pending=%v blocked=%v status %+v", code, p, b, a.status())
		}
	}
	// Through the route, only force adopts: a silent peer proves nothing.
	if _, err := a.trigger(context.Background(), false); !isAdoptRefusal(err, "journal_adoption_needs_force") {
		t.Fatalf("unforced trigger: %v", err)
	}
	unchanged("journal_adoption_needs_force")
	// A mirror of another database is never adopted, forced or not.
	realID := a.mainID
	a.mainID = func() (string, error) { return "ffffffffffff", nil }
	if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_mirror_source_mismatch") {
		t.Fatalf("trigger for another database: %v", err)
	}
	unchanged("journal_mirror_source_mismatch")
	a.mainID = realID
	for _, reason := range []string{adoptBlockedSourceMismatch, adoptBlockedArchived, adoptBlockedSourceUnknown} {
		if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile, journalAdoptMarker{Reason: reason, SourceDatabase: m.SourceDatabase}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_mirror_not_adoptable") {
			t.Fatalf("trigger on a mirror blocked as %s: %v", reason, err)
		}
		unchanged(reason)
	}
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile, m); err != nil {
		t.Fatal(err)
	}
	if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending {
		t.Fatalf("forced trigger %+v %v", st, err)
	}
	if pending, blocked := markerFiles(h.mirror); !pending || blocked {
		t.Fatalf("markers after the trigger: pending=%v blocked=%v", pending, blocked)
	}
	if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_adoption_running") {
		t.Fatalf("second trigger: %v", err)
	}
	if _, err := a.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := usageRows(t, h.db); n != int64(len(h.p.keys)) || a.status().State != router.JournalAdoptionDone {
		t.Fatalf("usage rows %d state %s after the endpoint's adoption", n, a.status().State)
	}
}

// T-11: a planned switch (sync_final) writes no adoption marker, and the
// mirror it marked cannot be adopted.
func TestJournalAdoptNeverAfterPlannedPromote(t *testing.T) {
	h := newAdoptHarness(t)
	h.promoteWith(t, `{"dry_run":false,"sync_final":true}`)
	if p, b := markerFiles(h.mirror); p || b {
		t.Fatalf("planned promote wrote a marker: pending=%v blocked=%v", p, b)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != replica.JournalClosedPlannedPromote {
		t.Fatalf("setup: no planned mark: %+v", src)
	}
	a, calls := h.primary(t)
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionNone || st.Pending() != 0 {
		t.Fatalf("status %+v, want none", st)
	}
	if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_mirror_planned_promote") {
		t.Fatalf("trigger on a planned-promote mirror: %v", err)
	}
	if p, b := markerFiles(h.mirror); p || b {
		t.Fatalf("refused trigger left a marker: pending=%v blocked=%v", p, b)
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d, coordinator calls %d after a planned switch", n, *calls)
	}
	// A pending marker appearing beside the mark is refused at open.
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile, journalAdoptMarker{SourceDatabase: h.ctrl.journal.f.Status().SourceDatabase}); err != nil {
		t.Fatal(err)
	}
	a.close()
	a, _ = h.primary(t)
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedPlannedMark || usageRows(t, h.db) != 0 {
		t.Fatalf("status %+v rows %d, want blocked planned_mark_present and nothing settled", st, usageRows(t, h.db))
	}
}

// T-13: the marker reasons a promotion can record, the durable watermark,
// and archives that are never adopted.
func TestJournalAdoptMarkerGuards(t *testing.T) {
	newCtrl := func(t *testing.T) (*standbyController, string, replica.PromoteResult) {
		dir := t.TempDir()
		db := filepath.Join(dir, "gateway.db")
		mirror := replica.JournalMirrorDir(db)
		if err := os.MkdirAll(mirror, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mirror, replica.JournalMirrorSourceFile), []byte(`{"v":1,"database_id":"0123456789ab","generation":3,"last_generation":3}`), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := replicationOptions{Role: roleStandby, Auto: true, JournalReplication: true, Interval: 30 * time.Second}
		c := newStandbyController(opts, map[string]string{mainDatabase: db}, "op", newStandbyStatus([]string{mainDatabase}, false, "test"))
		var err error
		if c.journal, err = newStandbyJournal(opts, db, http.DefaultClient); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.journal.f.Close() })
		c.adoptPeerGone = true
		c.noteJournalArchives()
		var id replica.Identity
		copy(id.ID[:], []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab})
		id.Generation = 4
		return c, mirror, replica.PromoteResult{Identity: id}
	}
	reason := func(t *testing.T, mirror string) string {
		t.Helper()
		if m, ok, _ := readJournalAdoptMarker(mirror, replica.JournalAdoptPendingFile); ok {
			return "pending:" + m.Reason
		}
		m, ok, _ := readJournalAdoptMarker(mirror, replica.JournalAdoptBlockedFile)
		if !ok {
			return "none"
		}
		return m.Reason
	}
	for _, tc := range []struct {
		name    string
		mutate  func(c *standbyController, mirror string, main *replica.PromoteResult)
		want    string
		retried bool
	}{
		{"pending", func(*standbyController, string, *replica.PromoteResult) {}, "pending:", false},
		{"peer_answered", func(c *standbyController, _ string, _ *replica.PromoteResult) { c.adoptPeerGone = false }, adoptBlockedPeerAnswered, false},
		{"not_automatic", func(c *standbyController, _ string, _ *replica.PromoteResult) { c.repl.Auto = false }, adoptBlockedNotAutomatic, false},
		{"archived_during_promote", func(_ *standbyController, mirror string, _ *replica.PromoteResult) {
			if err := os.Mkdir(mirror+".1767225600", 0o700); err != nil {
				t.Fatal(err)
			}
		}, adoptBlockedArchived, false},
		{"source_mismatch", func(_ *standbyController, _ string, main *replica.PromoteResult) { main.Identity.ID[0] = 0xff }, adoptBlockedSourceMismatch, false},
		{"source_unknown", func(_ *standbyController, mirror string, _ *replica.PromoteResult) {
			_ = os.Remove(filepath.Join(mirror, replica.JournalMirrorSourceFile))
		}, adoptBlockedSourceUnknown, false},
		{"promote_retried", func(*standbyController, string, *replica.PromoteResult) {}, adoptBlockedPromoteRetried, true},
		{"stale_pending", func(_ *standbyController, mirror string, _ *replica.PromoteResult) {
			if err := writeJournalAdoptMarker(mirror, replica.JournalAdoptPendingFile, journalAdoptMarker{SourceDatabase: "0123456789ab"}); err != nil {
				t.Fatal(err)
			}
		}, adoptBlockedStaleMarker, false},
		{"stale_blocked", func(_ *standbyController, mirror string, _ *replica.PromoteResult) {
			if err := writeJournalAdoptMarker(mirror, replica.JournalAdoptBlockedFile, journalAdoptMarker{Reason: adoptBlockedSourceMismatch, SourceDatabase: "0123456789ab"}); err != nil {
				t.Fatal(err)
			}
		}, adoptBlockedSourceMismatch, false}, // kept: never turned adoptable
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, mirror, main := newCtrl(t)
			tc.mutate(c, mirror, &main)
			c.writeJournalAdoption(main, tc.retried)
			if got := reason(t, mirror); got != tc.want {
				t.Fatalf("marker %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("watermark_survives_restart", func(t *testing.T) {
		c, mirror, main := newCtrl(t)
		wm := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
		if err := persistJournalWatermark(c.dbs[mainDatabase], wm, "0123456789ab"); err != nil {
			t.Fatal(err)
		}
		c.writeJournalAdoption(main, false)
		m, ok, err := readJournalAdoptMarker(mirror, replica.JournalAdoptPendingFile)
		if err != nil || !ok || m.DBWatermark == nil || !m.DBWatermark.Equal(wm) {
			t.Fatalf("marker %+v: want the persisted watermark", m)
		}
		if got := m.sealedSince(); !got.Equal(wm.Add(-5 * time.Minute)) {
			t.Fatalf("sealedSince %s, want the watermark less 5 min", got)
		}
		// Another source's watermark is not used: every seal is re-checked.
		if err := persistJournalWatermark(c.dbs[mainDatabase], wm, "ffffffffffff"); err != nil {
			t.Fatal(err)
		}
		if w := c.journalDBWatermark("0123456789ab"); w != nil {
			t.Fatalf("watermark of another source used: %s", w)
		}
		late := wm.Add(time.Hour)
		if got := (journalAdoptMarker{DBWatermark: &late, PromotedAt: wm}).sealedSince(); !got.Equal(wm.Add(-5 * time.Minute)) {
			t.Fatalf("sealedSince with a watermark after the promotion %s, want the promote time less 5 min", got)
		}
		if got := (journalAdoptMarker{}).sealedSince(); !got.IsZero() {
			t.Fatalf("sealedSince without a watermark %s, want zero (all seals)", got)
		}
		if got := journalRevalidateMargin(5 * time.Minute); got != 15*time.Minute {
			t.Fatalf("margin %s, want 3 x interval", got)
		}
	})

	t.Run("mirror_never_caught_up", func(t *testing.T) {
		c, mirror, main := newCtrl(t) // the follower never ran
		c.writeJournalAdoption(main, false)
		raw, err := os.ReadFile(filepath.Join(mirror, replica.JournalAdoptPendingFile))
		if err != nil {
			t.Fatal(err)
		}
		if s := string(raw); !strings.Contains(s, `"mirror_lag_bytes":0`) || strings.Contains(s, "mirror_lag_seconds") || strings.Contains(s, "mirror_last_error") {
			t.Fatalf("adopt.pending %s, want mirror_lag_bytes 0 and no lag seconds for a mirror that never caught up", s)
		}
	})

	t.Run("mirror_lag_recorded", func(t *testing.T) {
		c, mirror, main := newCtrl(t)
		caught := time.Now().Add(-90 * time.Second)
		orig := journalFollowerStatus
		journalFollowerStatus = func(f *replica.JournalFollower) replica.JournalFollowerStatus {
			st := orig(f)
			st.LagBytes, st.CaughtUpAt, st.LastError = 12345, caught, "unreachable"
			return st
		}
		t.Cleanup(func() { journalFollowerStatus = orig })
		c.writeJournalAdoption(main, false)
		m, ok, err := readJournalAdoptMarker(mirror, replica.JournalAdoptPendingFile)
		if err != nil || !ok || m.MirrorLagBytes == nil || *m.MirrorLagBytes != 12345 || m.MirrorLastError != "unreachable" ||
			m.MirrorLagSeconds == nil || *m.MirrorLagSeconds < 89 || *m.MirrorLagSeconds > 92 {
			t.Fatalf("adopt.pending %+v (lag bytes %v seconds %v), want 12345 bytes, ~90 s, unreachable", m, m.MirrorLagBytes, m.MirrorLagSeconds)
		}
	})

	t.Run("archives_never_adopted", func(t *testing.T) {
		c, mirror, _ := newCtrl(t)
		archive := mirror + ".1767225600"
		if err := os.Rename(mirror, archive); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		a := newJournalAdopter(cfg, replicationOptions{Role: rolePrimary, JournalReplication: true}, c.dbs[mainDatabase])
		if _, err := a.trigger(context.Background(), true); !isAdoptRefusal(err, "journal_mirror_absent") {
			t.Fatalf("trigger with only an archive: %v", err)
		}
		entries, _ := os.ReadDir(archive)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "adopt.") {
				t.Fatalf("marker %s written into an archive", e.Name())
			}
		}
	})
}

// heldAfterRoleFlip promotes with the peer answering (adopt.blocked), then
// does what the follower does once this gateway runs as a standby: the
// marked mirror is held aside and a fresh mirror starts.
func heldAfterRoleFlip(t *testing.T, h *adoptHarness) string {
	t.Helper()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	if _, blocked := markerFiles(h.mirror); !blocked {
		t.Fatal("setup: no adopt.blocked")
	}
	held := replica.JournalMirrorHeldDir(h.mirror)
	if err := os.Rename(h.mirror, held); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.mirror, 0o700); err != nil {
		t.Fatal(err)
	}
	return held
}

// A blocked mirror held while this gateway was a standby stays blocked
// (never archived, never adopted on its own) once it is primary again, and
// is next once the live one is adopted; only a forced route adopts it, and
// that adoption resumes after a restart and settles every effect once.
func TestJournalAdoptHeldMirrorAfterRoleFlip(t *testing.T) {
	h := newAdoptHarness(t)
	held := heldAfterRoleFlip(t, h)
	m, _, _ := readJournalAdoptMarker(held, replica.JournalAdoptBlockedFile)
	m.Reason = adoptBlockedNotAutomatic // held keeps its own reason
	if err := writeJournalAdoptMarker(held, replica.JournalAdoptBlockedFile, m); err != nil {
		t.Fatal(err)
	}
	liveMirror(t, h.mirror, m.SourceDatabase, replica.JournalAdoptPendingFile, "")
	a, calls := h.primary(t)
	a.startup(context.Background()) // adopts the (empty) live mirror; the held one is next
	// Held, it keeps the reason it was blocked for.
	if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedNotAutomatic || !st.HeldMirror || st.Pending() != 0 {
		t.Fatalf("status %+v, want the held mirror blocked with its reason and outside journal_pending", st)
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d, calls %d: a held mirror was settled without an operator", n, *calls)
	}
	if _, err := a.trigger(context.Background(), false); !isAdoptRefusal(err, "journal_adoption_needs_force") {
		t.Fatalf("unforced trigger on the held mirror: %v", err)
	}
	if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending {
		t.Fatalf("forced trigger on the held mirror %+v %v", st, err)
	}
	a.close()
	a, calls = h.primary(t) // loads as startup does before its first pass
	if st := a.status(); st.State != router.JournalAdoptionPending || st.Pending() == 0 || a.dir != held {
		t.Fatalf("status %+v dir %s after restart, want the held adoption pending", st, filepath.Base(a.dir))
	}
	if _, err := a.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := usageRows(t, h.db); n != int64(len(h.p.keys)) || a.status().State != router.JournalAdoptionDone || *calls != 0 {
		t.Fatalf("usage rows %d state %s calls %d after adopting the held mirror", n, a.status().State, *calls)
	}
	if d1, d2 := adoptedDirs(t, held), adoptedDirs(t, h.mirror); len(d1) != 1 || len(d2) != 1 {
		t.Fatalf("adopted dirs %v %v, want the held and the live mirror renamed once each", d1, d2)
	}
}

// An operator may instead discard a blocked mirror: it is renamed aside
// (no archive slot), nothing is settled, and only a blocked mirror is
// discarded. A held mirror behind the live one is noted, and is next.
func TestJournalAdoptDiscardArchivesABlockedMirror(t *testing.T) {
	h := newAdoptHarness(t)
	held := heldAfterRoleFlip(t, h)
	src, _, _ := replica.ReadJournalMirrorSource(held)
	liveMirror(t, h.mirror, src.DatabaseID, replica.JournalAdoptBlockedFile, "") // as the follower blocks it
	a, calls := h.primary(t)
	if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedHeld || !st.HeldMirror {
		t.Fatalf("status %+v, want the live mirror blocked with a held one noted", st)
	}
	for i, want := range []string{adoptBlockedPeerAnswered, ""} {
		if _, err := a.discard(context.Background()); err != nil {
			t.Fatal(err)
		}
		if st := a.status(); st.Reason != want || (want == "") != (st.State == router.JournalAdoptionNone) {
			t.Fatalf("status %+v after discard %d, want reason %q", st, i+1, want)
		}
	}
	if _, err := os.Lstat(held); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("held mirror still there after discard")
	}
	discarded, _ := filepath.Glob(h.mirror + "*" + journalDiscardedInfix + "*")
	if n, _ := replica.CountJournalArchives(h.mirror); n != 0 || len(discarded) != 2 || !strings.Contains(strings.Join(discarded, " "), held+journalDiscardedInfix) {
		t.Fatalf("discarded %v, archives %d: want two discarded mirrors taking no archive slot", discarded, n)
	}
	for _, d := range discarded {
		if p, b := markerFiles(d); p || b {
			t.Fatal("discarded mirror keeps an adoption marker")
		}
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d, calls %d: discard settled something", n, *calls)
	}
	if _, err := a.discard(context.Background()); !isAdoptRefusal(err, "journal_adoption_not_blocked") {
		t.Fatalf("third discard: %v", err)
	}
	// A held dir without a marker is blocked too, so it can be discarded.
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	if a, _ = h.primary(t); a.status().Reason != adoptBlockedHeld {
		t.Fatalf("markerless held dir: %+v", a.status())
	}
	if _, err := a.discard(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A crash inside blockLocked leaves both markers: blocked wins and nothing
// is adopted. An unreadable blocked marker is adopted only with force.
func TestJournalAdoptBlockedMarkerWinsAndUnreadableNeedsForce(t *testing.T) {
	h := newAdoptHarness(t)
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
	if err != nil || !ok {
		t.Fatalf("setup: %v %v", ok, err)
	}
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile, m); err != nil {
		t.Fatal(err)
	}
	a, calls := h.primary(t)
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionBlocked {
		t.Fatalf("status %+v with both markers, want blocked", st)
	}
	if pending, blocked := markerFiles(h.mirror); pending || !blocked {
		t.Fatalf("markers pending=%v blocked=%v, want the stale pending removed", pending, blocked)
	}
	if n := usageRows(t, h.db); n != 0 || *calls != 0 {
		t.Fatalf("usage rows %d calls %d: adopted despite adopt.blocked", n, *calls)
	}
	if err := os.WriteFile(filepath.Join(h.mirror, replica.JournalAdoptBlockedFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.trigger(context.Background(), false); !isAdoptRefusal(err, "journal_adoption_needs_force") {
		t.Fatalf("unforced trigger on an unreadable marker: %v", err)
	}
	if pending, _ := markerFiles(h.mirror); pending || usageRows(t, h.db) != 0 {
		t.Fatal("the refused trigger changed the mirror")
	}
	// At start, an unreadable blocked marker loads as blocked, not none.
	a2, _ := h.primary(t)
	a2.load()
	if st := a2.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedUnreadable {
		t.Fatalf("status %+v with an unreadable blocked marker, want blocked marker_unreadable", st)
	}
	a2.close()
	if err := os.WriteFile(filepath.Join(h.mirror, replica.JournalAdoptBlockedFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending {
		t.Fatalf("forced trigger %+v %v", st, err)
	}
	if _, err := a.pass(context.Background()); err != nil || usageRows(t, h.db) != int64(len(h.p.keys)) {
		t.Fatalf("forced adoption of an unreadable-marker mirror: rows %d err %v", usageRows(t, h.db), err)
	}
}

// Standby start blocks a stale pending marker; a blocked one keeps its reason.
func TestStandbyStartBlocksStaleAdoptions(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gateway.db")
	live := replica.JournalMirrorDir(db)
	held := replica.JournalMirrorHeldDir(live)
	for _, d := range []string{live, held} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJournalAdoptMarker(d, replica.JournalAdoptPendingFile, journalAdoptMarker{SourceDatabase: "0123456789ab"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJournalAdoptMarker(held, replica.JournalAdoptBlockedFile, journalAdoptMarker{Reason: adoptBlockedSourceMismatch}); err != nil {
		t.Fatal(err)
	}
	// An unreadable pending takes its source from the mirror.
	liveMirror(t, live, "0123456789ab", replica.JournalAdoptPendingFile, "")
	if err := os.WriteFile(filepath.Join(live, replica.JournalAdoptPendingFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Also with journal replication off at this start.
	if j, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient); j != nil || err != nil {
		t.Fatalf("journal mirror on with replication off, or start refused: %v", err)
	}
	for d, want := range map[string]string{live: adoptBlockedStaleMarker, held: adoptBlockedSourceMismatch} {
		m, _, _ := readJournalAdoptMarker(d, replica.JournalAdoptBlockedFile)
		if p, _ := markerFiles(d); p || m.Reason != want || d == live && m.SourceDatabase != "0123456789ab" {
			t.Fatalf("%s: pending=%v blocked reason %q, want %q", filepath.Base(d), p, m.Reason, want)
		}
	}
}

// liveMirror makes the (empty) live mirror of db carry marker.
func liveMirror(t *testing.T, dir, db, marker, reason string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, replica.JournalMirrorSourceFile), []byte(`{"v":1,"database_id":"`+db+`","generation":1,"last_generation":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJournalAdoptMarker(dir, marker, journalAdoptMarker{Reason: reason, SourceDatabase: db}); err != nil {
		t.Fatal(err)
	}
}

// A promote finished on a retry after a partial commit reuses no peer
// verdict: blocked as promote_retried.
func TestJournalAdoptRetriedPromoteIsBlocked(t *testing.T) {
	h := newAdoptHarness(t)
	h.p.srv.Close()
	if err := os.Rename(h.db+replica.MarkerSuffix, h.db+replica.IdentitySuffix); err != nil {
		t.Fatal(err)
	}
	id, _, _ := replica.ReadSourceIdentity(h.db)
	h.ctrl.halted.Store(true)
	h.ctrl.adoptPeerGone = true // without the retry rule this would write adopt.pending
	h.ctrl.noteJournalArchives()
	h.ctrl.completedDBs[mainDatabase] = replica.PromoteResult{DBPath: h.db, Identity: id}
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	if m, ok, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile); !ok || m.Reason != adoptBlockedPromoteRetried {
		t.Fatalf("marker %+v ok=%v, want blocked promote_retried", m, ok)
	}
}

// failStaleBlockedWrites makes every adopt.blocked write for a stale
// pending marker fail until the test ends.
func failStaleBlockedWrites(t *testing.T) {
	t.Helper()
	writeStaleBlockedMarker = func(string, string, journalAdoptMarker) error { return errors.New("disk full") }
	t.Cleanup(func() { writeStaleBlockedMarker = writeJournalAdoptMarker })
}

// Standby start: a stale adopt.pending whose blocked marker cannot be
// written is still removed; one that can be neither blocked nor removed
// (an unwritable mirror directory) refuses the standby start, since the
// next start as primary would adopt it on its own.
func TestStandbyStartFailsClosedOnAnUnblockableStaleAdoption(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gateway.db")
	live := replica.JournalMirrorDir(db)
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	liveMirror(t, live, "0123456789ab", replica.JournalAdoptPendingFile, "")

	// The blocked write fails: pending is removed anyway.
	failStaleBlockedWrites(t)
	j, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient)
	writeStaleBlockedMarker = writeJournalAdoptMarker
	if pending, blocked := markerFiles(live); err != nil || j != nil || pending || blocked {
		t.Fatalf("blocked write failing: err %v, pending=%v blocked=%v; want pending removed and the start allowed", err, pending, blocked)
	}

	// Both fail: the start is refused and says so.
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	liveMirror(t, live, "0123456789ab", replica.JournalAdoptPendingFile, "")
	if err := os.Chmod(live, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(live, 0o700) })
	if _, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient); err == nil {
		t.Fatal("standby journal started with a stale adopt.pending it could neither block nor remove")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // a started standby returns 0 at once; a refused start returns 1
	o := replicationOptions{Role: roleStandby, Seed: bytes.Repeat([]byte{7}, replica.SeedBytes), PeerURL: "https://127.0.0.1:1", Interval: time.Hour}
	if code := runStandbyWithControlKeys(ctx, o, map[string]string{mainDatabase: db}, standbyControlKeys{}); code != 1 {
		t.Fatalf("standby start returned %d, want 1", code)
	}
	if pending, blocked := markerFiles(live); !pending || blocked {
		t.Fatalf("pending=%v blocked=%v: the test did not make both writes fail", pending, blocked)
	}
	// An existing but unreadable adopt.blocked still wins over a pending one
	// that cannot be removed: the start goes on, both markers stay.
	if err := os.Chmod(live, 0o700); err != nil {
		t.Fatal(err)
	}
	blockedPath := filepath.Join(live, replica.JournalAdoptBlockedFile)
	if err := os.WriteFile(blockedPath, []byte("{}"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(live, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient); err != nil {
		t.Fatalf("start refused although an (unreadable) adopt.blocked wins: %v", err)
	}
	if pending, blocked := markerFiles(live); !pending || !blocked {
		t.Fatalf("pending=%v blocked=%v, want both kept", pending, blocked)
	}
	if err := os.Chmod(live, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(blockedPath); err != nil {
		t.Fatal(err)
	}
	// A directory that cannot be searched: adopt.blocked cannot even be
	// looked up, so it is not known to win; still refused.
	if err := os.Chmod(live, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient); err == nil {
		t.Fatal("standby journal started with a stale adopt.pending in an unsearchable mirror")
	}
	// The held copy is checked the same way.
	if err := os.Chmod(live, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(live, replica.JournalAdoptPendingFile)); err != nil {
		t.Fatal(err)
	}
	held := replica.JournalMirrorHeldDir(live)
	if err := os.MkdirAll(held, 0o700); err != nil {
		t.Fatal(err)
	}
	liveMirror(t, held, "0123456789ab", replica.JournalAdoptPendingFile, "")
	if err := os.Chmod(held, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
	if _, err := newStandbyJournal(replicationOptions{Role: roleStandby}, db, http.DefaultClient); err == nil {
		t.Fatal("standby journal started with a stale adopt.pending it could neither block nor remove in the held copy")
	}
}

// adoptRoute is the promoted gateway's admin route wired to a, as main
// wires it.
func (h *adoptHarness) adoptRoute(t *testing.T, a *journalAdopter) func(method, body string) (int, string) {
	t.Helper()
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = h.db
	cfg.Coordinator.OperatorKey = "op_secret"
	store, err := sqlite.Open(context.Background(), h.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hooks := router.ReplicationFenceHooks{Role: "primary", JournalAdoption: a.status, AdoptJournal: a.trigger, DiscardJournal: a.discard}
	handler := newGatewayRouter(cfg, store, store, nil, http.DefaultClient, nil, router.WithReplicationFence(hooks)).Handler()
	return func(method, body string) (int, string) {
		req := httptest.NewRequest(method, "/admin/replication/adopt-journal", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}
}

// Through the admin endpoint: a blocked marker naming another database than
// the mirror is refused (the main database matches the mirror, so only the
// marker check stands in the way) and changes nothing; the same request
// adopts once the marker matches.
func TestJournalAdoptRouteRefusesAMarkerOfAnotherSource(t *testing.T) {
	h := newAdoptHarness(t)
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`) // the peer answers: blocked
	m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
	if err != nil || !ok || m.Reason != adoptBlockedPeerAnswered {
		t.Fatalf("setup: adopt.blocked %+v ok=%v err=%v", m, ok, err)
	}
	other := m
	other.SourceDatabase = "ffffffffffff"
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile, other); err != nil {
		t.Fatal(err)
	}
	a, calls := h.primary(t)
	if id, err := a.mainID(); err != nil || id != m.SourceDatabase {
		t.Fatalf("setup: main database %s %v, want the mirror's %s", id, err, m.SourceDatabase)
	}
	call := h.adoptRoute(t, a)
	force := `{"confirm":"` + router.AdoptJournalForceConfirmPhrase + `","force":true}`
	if code, body := call(http.MethodPost, force); code != http.StatusConflict || !strings.Contains(body, `"journal_mirror_source_mismatch"`) {
		t.Fatalf("forced adopt with a marker of another database: %d %s", code, body)
	}
	if _, err := a.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
	if p, b := markerFiles(h.mirror); p || !b || got.SourceDatabase != other.SourceDatabase || got.Reason != adoptBlockedPeerAnswered ||
		a.status().State != router.JournalAdoptionBlocked || usageRows(t, h.db) != 0 || *calls != 0 {
		t.Fatalf("after the refusal: pending=%v blocked=%v marker %+v status %+v rows %d calls %d", p, b, got, a.status(), usageRows(t, h.db), *calls)
	}
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile, m); err != nil {
		t.Fatal(err)
	}
	if code, body := call(http.MethodPost, force); code != http.StatusOK {
		t.Fatalf("forced adopt with a matching marker: %d %s", code, body)
	}
	if _, err := a.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := usageRows(t, h.db); n != int64(len(h.p.keys)) || a.status().State != router.JournalAdoptionDone || *calls != 0 {
		t.Fatalf("rows %d state %s calls %d, want the adoption done", n, a.status().State, *calls)
	}
}

// Finishing an adoption keeps the newest adopted mirrors (live and held
// ones alike, the new one included) and removes the older ones.
func TestJournalAdoptFinishKeepsTheNewestAdoptedMirrors(t *testing.T) {
	h := newAdoptHarness(t)
	h.p.srv.Close()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	old := map[string]bool{ // name -> kept
		h.mirror + journalAdoptedInfix + "100":           false,
		h.mirror + journalAdoptedInfix + "200":           false,
		h.mirror + ".held" + journalAdoptedInfix + "300": true,
	}
	for d := range old {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "effects-1-1.jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := h.primary(t)
	if a.keep != journalAdoptedKeepDefault {
		t.Fatalf("keep %d, want the default %d", a.keep, journalAdoptedKeepDefault)
	}
	if k := newJournalAdopter(config.Default(), replicationOptions{Role: rolePrimary, JournalAdoptedKeep: 5}, h.db).keep; k != 5 {
		t.Fatalf("keep %d from the option, want 5", k)
	}
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionDone {
		t.Fatalf("status %+v, want done", st)
	}
	for d, kept := range old {
		if _, err := os.Lstat(d); (err == nil) != kept {
			t.Fatalf("%s: present=%v, want %v", filepath.Base(d), err == nil, kept)
		}
	}
	var fresh []string
	for _, d := range adoptedDirs(t, h.mirror) {
		if _, isOld := old[d]; !isOld {
			fresh = append(fresh, d)
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("new adopted mirror %v, want exactly one", fresh)
	}
	if res, err := journal.ScanDir(fresh[0]); err != nil || res.Effects != len(h.p.keys) {
		t.Fatalf("new adopted mirror: %d effects err %v", res.Effects, err)
	}
}

// pruneAdoptedJournalMirrors against real directories: only adopted mirrors
// beyond the newest keep go, never the live or held mirror, an archive, a
// discarded mirror, a symlink or file, one still marked or one in use.
func TestPruneAdoptedJournalMirrors(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, replica.JournalMirrorDirName)
	mk := func(name string) string {
		t.Helper()
		d := filepath.Join(parent, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "effects-1-1.jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return d
	}
	n := replica.JournalMirrorDirName
	keep := []string{
		mk(n), mk(n + ".held"), mk(n + ".1000"), mk(n + ".discarded.1000"), mk(n + ".held.discarded.1000"),
		mk(n + ".adopted.900"), mk(n + ".held.adopted.800"), // the newest two
		mk(n + ".adopted.50"),                             // still marked
		mk(n + ".adopted.60"),                             // in use
		mk(n + ".adopted.x70"), mk(n + ".adopted.70.bak"), // not the adopted name
		mk("other.adopted.10"),
	}
	protect := mk(n + ".adopted.5")
	keep = append(keep, protect)
	gone := []string{mk(n + ".adopted.700-9"), mk(n + ".adopted.700-10"), mk(n + ".held.adopted.100")}
	if err := writeJournalAdoptMarker(filepath.Join(parent, n+".adopted.50"), replica.JournalAdoptBlockedFile, journalAdoptMarker{}); err != nil {
		t.Fatal(err)
	}
	inUse, err := instance.TryLock(filepath.Join(parent, n+".adopted.60"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inUse.Unlock() }()
	target := mk("target")
	keep = append(keep, target)
	if err := os.Symlink(target, filepath.Join(parent, n+".adopted.40")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, n+".adopted.30"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// keep splits 700-10 from 700-9 (the later one of that second is kept).
	if removed, err := pruneAdoptedJournalMirrors(base, 3, protect); err != nil || removed != 2 {
		t.Fatalf("keep 3: removed %d err %v, want 2", removed, err)
	}
	if _, err := os.Lstat(gone[1]); err != nil {
		t.Fatalf("keep 3 removed %s: %v", filepath.Base(gone[1]), err)
	}
	if _, err := os.Lstat(gone[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("keep 3 kept %s: %v", filepath.Base(gone[0]), err)
	}
	removed, err := pruneAdoptedJournalMirrors(base, 2, protect)
	if err != nil || removed != 1 {
		t.Fatalf("keep 2: removed %d err %v, want 1", removed, err)
	}
	for _, d := range keep {
		if _, err := os.Stat(filepath.Join(d, "effects-1-1.jsonl")); err != nil {
			t.Fatalf("%s lost: %v", filepath.Base(d), err)
		}
	}
	for _, d := range gone {
		if _, err := os.Lstat(d); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s kept: %v", filepath.Base(d), err)
		}
	}
	for _, name := range []string{n + ".adopted.40", n + ".adopted.30"} {
		if _, err := os.Lstat(filepath.Join(parent, name)); err != nil {
			t.Fatalf("%s removed: %v", name, err)
		}
	}
}

// A held mirror whose forced adoption resumes after a restart is blocked,
// with nothing re-driven, when the main database got another identity in
// between (as after a db-import).
func TestJournalAdoptHeldResumeBlockedByAnIdentityChange(t *testing.T) {
	h := newAdoptHarness(t)
	held := heldAfterRoleFlip(t, h)
	a, _ := h.primary(t)
	if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending || a.dir != held {
		t.Fatalf("setup: forced trigger on the held mirror %+v %v", st, err)
	}
	a.close()
	if err := os.Remove(h.db + replica.IdentitySuffix); err != nil {
		t.Fatal(err)
	}
	if _, renewed, err := replica.StartGeneration(context.Background(), h.db); err != nil || !renewed {
		t.Fatalf("setup: identity renewed=%v err=%v", renewed, err)
	}
	a, calls := h.primary(t)
	if st := a.status(); st.State != router.JournalAdoptionPending || a.dir != held {
		t.Fatalf("status %+v dir %s after restart, want the held adoption resumed", st, filepath.Base(a.dir))
	}
	a.startup(context.Background())
	if st := a.status(); st.State != router.JournalAdoptionBlocked || st.Reason != adoptBlockedSourceMismatch || !st.HeldMirror {
		t.Fatalf("status %+v, want the held mirror blocked source_mismatch", st)
	}
	if p, b := markerFiles(held); p || !b || usageRows(t, h.db) != 0 || *calls != 0 || len(adoptedDirs(t, held)) != 0 {
		t.Fatalf("pending=%v blocked=%v rows %d calls %d: the held mirror was re-driven into another database", p, b, usageRows(t, h.db), *calls)
	}
}

// Adopter segments copied with the mirror (a blue/green peer sweep wrote
// them on the former primary) are not the adopter's own: the effects they
// seal are re-checked against the promoted database copy. The marker records
// them at promote and the forced route when the marker lacks them; a marker
// without the field (older binary) counts every adopter segment present when
// the adopter opens the mirror.
func TestJournalAdoptRechecksCopiedAdopterSeals(t *testing.T) {
	for _, mode := range []string{"recorded", "legacy_marker", "forced_unmarked"} {
		t.Run(mode, func(t *testing.T) {
			h := newAdoptHarness(t)
			effects := int64(len(h.p.keys))
			h.cancel() // the follower stops: nothing copies into the mirror now
			<-h.ctrl.journal.done
			// The copied sweep segment: two effects sealed by a peer adopter.
			sweep, err := journal.Open(journal.Options{Dir: h.mirror, Fsync: true, Adopter: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range h.p.keys[:2] {
				if err := sweep.WriteSeal(k, journal.SealSettled); err != nil {
					t.Fatal(err)
				}
			}
			_ = sweep.Close()
			copied, err := journal.ListAdopterSegments(h.mirror)
			if err != nil || len(copied) != 1 {
				t.Fatalf("setup: adopter segments %v %v", copied, err)
			}
			h.p.srv.Close() // the primary is gone
			h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
			recorded := func(want bool) {
				t.Helper()
				m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile)
				switch {
				case err != nil || !ok:
					t.Fatalf("adopt.pending ok=%v err=%v", ok, err)
				case want && (m.InheritedAdopterSegments == nil || strings.Join(*m.InheritedAdopterSegments, ",") != strings.Join(copied, ",")):
					t.Fatalf("marker inherited_adopter_segments %v, want %v", m.InheritedAdopterSegments, copied)
				case !want && m.InheritedAdopterSegments != nil:
					t.Fatalf("setup: marker still records %v", *m.InheritedAdopterSegments)
				}
			}
			recorded(true)
			switch mode {
			case "legacy_marker":
				path := filepath.Join(h.mirror, replica.JournalAdoptPendingFile)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatal(err)
				}
				delete(m, "inherited_adopter_segments")
				raw, _ = json.Marshal(m)
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				recorded(false)
			case "forced_unmarked":
				if err := os.Remove(filepath.Join(h.mirror, replica.JournalAdoptPendingFile)); err != nil {
					t.Fatal(err)
				}
			}
			a, calls := h.primary(t)
			if mode == "forced_unmarked" {
				if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending {
					t.Fatalf("forced trigger %+v %v", st, err)
				}
				recorded(true)
			}
			if mode == "legacy_marker" {
				// The first pass records the list it took (the rename fails,
				// so the marker stays): later opens and restarts keep it.
				_ = os.Chmod(filepath.Dir(h.mirror), 0o555)
				a.startup(context.Background())
				_ = os.Chmod(filepath.Dir(h.mirror), 0o755)
				recorded(true)
			}
			for i := 0; i < 5 && a.status().State == router.JournalAdoptionPending; i++ {
				a.startup(context.Background())
			}
			if st := a.status(); st.State != router.JournalAdoptionDone {
				t.Fatalf("status %+v, want done", st)
			}
			if n := usageRows(t, h.db); n != effects || *calls != 0 {
				t.Fatalf("usage rows %d (coordinator calls %d), want one per effect (%d): the effects sealed in the copied adopter segment were never re-checked", n, *calls, effects)
			}
		})
	}
}

// Promote: a stale adopt.pending in the mirror that can be neither blocked
// nor removed refuses the promote before anything commits, as it refuses a
// standby start (the new primary would adopt it on its own). One whose
// blocked write fails but which is removed lets the promote go on, and this
// promotion still marks nothing for adoption.
func TestJournalAdoptPromoteFailsClosedOnAnUnblockableStaleAdoption(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	stale := func(t *testing.T, alive ...bool) *adoptHarness {
		t.Helper()
		h := newAdoptHarness(t)
		h.cancel() // a running follower would hold the marked mirror aside
		<-h.ctrl.journal.done
		src, _, err := replica.ReadJournalMirrorSource(h.mirror)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile, journalAdoptMarker{SourceDatabase: src.DatabaseID}); err != nil {
			t.Fatal(err)
		}
		if len(alive) == 0 {
			h.p.srv.Close() // the primary is gone
		}
		return h
	}
	promote := func(h *adoptHarness, body ...string) *httptest.ResponseRecorder {
		b := `{"dry_run":false,"sync_final":false}`
		if len(body) > 0 {
			b = body[0]
		}
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(b))
		req.Header.Set("Authorization", "Bearer op-token")
		rr := httptest.NewRecorder()
		h.ctrl.handler().ServeHTTP(rr, req)
		return rr
	}

	t.Run("neither_blocked_nor_removed", func(t *testing.T) {
		h := stale(t)
		if err := os.Chmod(h.mirror, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(h.mirror, 0o700) })
		rr := promote(h)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "journal_adoption_marker_stuck") {
			t.Fatalf("promote %d %s, want 409 journal_adoption_marker_stuck", rr.Code, rr.Body.String())
		}
		if _, err := os.Lstat(h.db + replica.MarkerSuffix); err != nil || h.ctrl.promoted.Load() {
			t.Fatalf("the database was promoted (marker: %v, promoted=%v)", err, h.ctrl.promoted.Load())
		}
		if p, b := markerFiles(h.mirror); !p || b {
			t.Fatalf("pending=%v blocked=%v: the test did not make both writes fail", p, b)
		}
		// Once the directory is writable again the promote goes on and the
		// stale marker is blocked, never adopted on its own.
		_ = os.Chmod(h.mirror, 0o700)
		if rr := promote(h); rr.Code != http.StatusOK {
			t.Fatalf("promote after the fix %d %s", rr.Code, rr.Body.String())
		}
		if m, ok, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile); !ok || m.Reason != adoptBlockedStaleMarker {
			t.Fatalf("blocked marker %+v ok=%v, want stale_marker", m, ok)
		}
		a, calls := h.primary(t)
		a.startup(context.Background())
		if st := a.status(); st.State != router.JournalAdoptionBlocked || usageRows(t, h.db) != 0 || *calls != 0 {
			t.Fatalf("status %+v rows %d calls %d: the stale mirror was adopted", st, usageRows(t, h.db), *calls)
		}
	})

	t.Run("removed_but_not_blocked", func(t *testing.T) {
		h := stale(t)
		failStaleBlockedWrites(t)
		if rr := promote(h); rr.Code != http.StatusOK {
			t.Fatalf("promote %d %s", rr.Code, rr.Body.String())
		}
		m, ok, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
		if p, _ := markerFiles(h.mirror); p || !ok || m.Reason != adoptBlockedStaleMarker || m.PromotedAt.IsZero() {
			t.Fatalf("pending=%v blocked %+v ok=%v: a mirror that carried a stale marker stays blocked stale_marker, never pending or unmarked", p, m, ok)
		}
	})

	// A planned promotion never marks such a mirror planned: it stays blocked.
	t.Run("removed_but_not_blocked_planned", func(t *testing.T) {
		h := stale(t, true)
		failStaleBlockedWrites(t)
		marks := 0
		markJournalPlanned = func(*replica.JournalFollower) error { marks++; return nil }
		t.Cleanup(func() { markJournalPlanned = (*replica.JournalFollower).MarkPlannedPromote })
		if rr := promote(h, `{"dry_run":false,"sync_final":true}`); rr.Code != http.StatusOK {
			t.Fatalf("promote %d %s", rr.Code, rr.Body.String())
		}
		m, ok, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
		if p, _ := markerFiles(h.mirror); p || !ok || m.Reason != adoptBlockedStaleMarker || marks != 0 {
			t.Fatalf("pending=%v blocked %+v ok=%v planned marks %d: want blocked stale_marker and no planned mark", p, m, ok, marks)
		}
	})

	// The attempt that found the marker fails; the follower then holds that
	// mirror aside and starts a new one under the same name. A later real
	// promotion marks the new mirror as usual.
	t.Run("held_aside_then_promoted", func(t *testing.T) {
		h := stale(t)
		if err := os.Chmod(h.mirror, 0o500); err != nil {
			t.Fatal(err)
		}
		if rr := promote(h); rr.Code != http.StatusConflict {
			t.Fatalf("setup: promote %d %s", rr.Code, rr.Body.String())
		}
		_ = os.Chmod(h.mirror, 0o700)
		held := replica.JournalMirrorHeldDir(h.mirror)
		if err := os.Rename(h.mirror, held); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(h.mirror, 0o700); err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(held)
		for _, e := range entries {
			if n := e.Name(); n == replica.JournalMirrorSourceFile || strings.HasSuffix(n, ".jsonl") {
				raw, err := os.ReadFile(filepath.Join(held, n))
				if err != nil || os.WriteFile(filepath.Join(h.mirror, n), raw, 0o600) != nil {
					t.Fatalf("copy %s: %v", n, err)
				}
			}
		}
		if rr := promote(h); rr.Code != http.StatusOK {
			t.Fatalf("promote %d %s", rr.Code, rr.Body.String())
		}
		if m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile); !ok || err != nil || m.Reason != "" {
			t.Fatalf("new mirror adopt.pending %+v ok=%v err=%v: the earlier attempt's stale finding applied to another directory", m, ok, err)
		}
	})
}

// An adoption cut short (a role change) left its own adopter segments in the
// mirror; the stale marker keeps the list recorded at the first promotion.
// Forced again later, those segments are re-checked: the database that has
// their rows may be gone.
func TestJournalAdoptForcedAgainRechecksAnEarlierAdoptersSeals(t *testing.T) {
	h := newAdoptHarness(t)
	effects := int64(len(h.p.keys))
	h.cancel()
	<-h.ctrl.journal.done
	h.p.srv.Close()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	m, ok, err := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile)
	if err != nil || !ok || m.InheritedAdopterSegments == nil || len(*m.InheritedAdopterSegments) != 0 {
		t.Fatalf("setup marker %+v %v %v", m, ok, err)
	}
	// The first adoption seals two effects in its own segment, then the
	// gateway starts as a standby: the pending marker becomes blocked.
	part, err := journal.Open(journal.Options{Dir: h.mirror, Fsync: true, Adopter: true, InheritedAdopterSegments: *m.InheritedAdopterSegments})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range h.p.keys[:2] {
		if err := part.WriteSeal(k, journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	_ = part.Close()
	if err := blockStaleJournalAdoptions(h.mirror); err != nil {
		t.Fatal(err)
	}
	a, calls := h.primary(t)
	if st, err := a.trigger(context.Background(), true); err != nil || st.State != router.JournalAdoptionPending {
		t.Fatalf("trigger %+v %v", st, err)
	}
	earlier, _ := journal.ListAdopterSegments(h.mirror)
	if m, _, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile); m.InheritedAdopterSegments == nil || strings.Join(*m.InheritedAdopterSegments, ",") != strings.Join(earlier, ",") || len(earlier) != 1 {
		t.Fatalf("forced marker inherited %v, want %v", m.InheritedAdopterSegments, earlier)
	}
	for i := 0; i < 5 && a.status().State == router.JournalAdoptionPending; i++ {
		a.startup(context.Background())
	}
	if st, n := a.status(), usageRows(t, h.db); st.State != router.JournalAdoptionDone || n != effects || *calls != 0 {
		t.Fatalf("status %+v usage rows %d calls %d, want done with one row per effect (%d)", st, n, *calls, effects)
	}
}

// The marker records at most journalAdoptInheritedMax names, merged with
// those it already lists; more, or a listing error, leaves the field absent.
func TestRecordInheritedAdopterSegments(t *testing.T) {
	dir := t.TempDir()
	name := func(i int) string { return fmt.Sprintf("effects-%d-1-adopt.jsonl", 1_800_000_000_000+i) }
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(dir, name(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "effects-1800000000000-1.jsonl"), nil, 0o600)
	old := []string{name(9999)}
	m := journalAdoptMarker{InheritedAdopterSegments: &old}
	recordInheritedAdopterSegments(&m, dir)
	if m.InheritedAdopterSegments == nil || strings.Join(*m.InheritedAdopterSegments, ",") != strings.Join([]string{name(0), name(1), name(2), name(9999)}, ",") {
		t.Fatalf("recorded %v", m.InheritedAdopterSegments)
	}
	for i := 3; i < journalAdoptInheritedMax; i++ {
		if err := os.WriteFile(filepath.Join(dir, name(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m = journalAdoptMarker{}
	recordInheritedAdopterSegments(&m, dir)
	if m.InheritedAdopterSegments == nil || len(*m.InheritedAdopterSegments) != journalAdoptInheritedMax {
		t.Fatalf("at the cap: %v names", m.InheritedAdopterSegments)
	}
	m = journalAdoptMarker{InheritedAdopterSegments: &old} // one more than the cap
	recordInheritedAdopterSegments(&m, dir)
	if m.InheritedAdopterSegments != nil {
		t.Fatalf("past the cap: %d names recorded, want none", len(*m.InheritedAdopterSegments))
	}
	m = journalAdoptMarker{InheritedAdopterSegments: &old}
	recordInheritedAdopterSegments(&m, filepath.Join(dir, "missing"))
	if m.InheritedAdopterSegments != nil {
		t.Fatal("a listing error must leave the field absent")
	}
}
