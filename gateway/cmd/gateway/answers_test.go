package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestPairOwnerRecord(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gateway.db")
	name, err := ensurePairOwner(db)
	if err != nil || !sqlite.ValidPairOwner(name) {
		t.Fatalf("owner %q, %v", name, err)
	}
	if err := replica.WritePairOwner(db, replica.PairOwner{Name: name, Answers: true}); err != nil {
		t.Fatal(err)
	}
	// A gateway that serves again recovers what it left by itself.
	if again, err := ensurePairOwner(db); err != nil || again != name {
		t.Fatalf("second start: %q, %v", again, err)
	}
	if got, err := replica.ReadPairOwner(db); err != nil || got != (replica.PairOwner{Name: name}) {
		t.Fatalf("record %+v, %v", got, err)
	}
	if _, err := wipeDemotedPrimaryDBs([]string{db}); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(db + "*"); len(left) != 0 {
		t.Fatalf("left after a demote-reset: %v", left)
	}
	if err := os.WriteFile(db+replica.PairOwnerSuffix, []byte(`{"v":1,"name":"blue"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensurePairOwner(db); err == nil {
		t.Fatal("took a name that is not a pair's")
	}
}

// TestHeldGatewaySettlesItsAnswersOnThePeer: a gateway that stopped while its
// answers ended on the new primary brings what is left there at its next
// start, and changes nothing in its own databases.
func TestHeldGatewaySettlesItsAnswersOnThePeer(t *testing.T) {
	ctx := context.Background()
	const oldOwner, newOwner = "pair-00000000000000aa", "pair-00000000000000bb"
	now := time.Now().UTC()
	day := now.Format("2006-01-02")
	prepare := func(dir string) string {
		db := filepath.Join(dir, "gateway.db")
		s, err := sqlite.Open(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.CreateAccount(ctx, storage.Account{AccountID: "acct", Status: "active", QuotaClass: "default", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"answered", "cut"} {
			if _, err := s.ReserveQuota(storage.WithReservationOwner(ctx, oldOwner), storage.ReservationRequest{
				AccountID: "acct", RequestID: id, WindowDate: day, RequestedTokens: 100, DailyQuota: 1 << 30, CreatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return db
	}
	usage := func(s *sqlite.Store) [2]int64 {
		t.Helper()
		used, reserved, err := s.DailyUsage(ctx, "acct", day)
		if err != nil {
			t.Fatal(err)
		}
		return [2]int64{used, reserved}
	}
	oldDB, newDB := prepare(t.TempDir()), prepare(t.TempDir())
	id, _, err := replica.StartGeneration(ctx, oldDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := replica.WritePairOwner(oldDB, replica.PairOwner{Name: oldOwner, Answers: true}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Coordinator.BuyerURL = "http://127.0.0.1:1"
	cfg.Storage.DBPath = oldDB
	j, err := openSettlementJournal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.WriteEffect(journal.Record{
		AccountID: "acct", RequestID: "answered", Effect: journal.EffectSettle, WindowDate: day,
		PromptTokens: 8, CompletionTokens: 12, TotalTokens: 20, MaxTotalTokens: 100, TokenSource: "provider_reported", Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// The new primary.
	store, err := sqlite.Open(ctx, newDB)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SetPairOwner(newOwner); err != nil {
		t.Fatal(err)
	}
	newCfg := cfg
	newCfg.Storage.DBPath = newDB
	seed := bytes.Repeat([]byte{7}, replica.SeedBytes)
	peer := replicationOptions{Role: rolePrimary, Seed: seed, PeerListen: freePort(t)}
	database, _, err := replica.ParseGeneration(id.String())
	if err != nil {
		t.Fatal(err)
	}
	next := newGatewayRouter(newCfg, store, store, nil, http.DefaultClient, nil)
	status := func() replica.PeerStatus {
		return replica.PeerStatus{Role: replica.PeerRolePrimary, Serving: true, Answers: handoff.Contract, Generations: map[string]string{"gateway": generationOf(id, 1)}}
	}
	srv, err := startPeerServerWithStatus(peer, nil, status, nil, peerAnswersHandler(next, store, newOwner, database, func() bool { return true }), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	repl := replicationOptions{Auto: true, Seed: seed, PeerURL: "https://" + peer.PeerListen, PeerListen: freePort(t), StandbyListen: freePort(t)}
	start, err := newPrimaryStart(repl, map[string]string{"gateway": oldDB}, standbyControlKeys{}, filepath.Join(filepath.Dir(oldDB), "settlement-journal"))
	if err != nil {
		t.Fatal(err)
	}
	start.finishAnswers = func(ctx context.Context, local replica.Identity) error {
		return finishHeldAnswers(ctx, cfg, repl, "", oldDB, local)
	}
	if err := replica.WriteHandover(oldDB, replica.HandoverSuperseded); err != nil {
		t.Fatal(err)
	}
	reason, err := start.evaluate(ctx, 1)
	if err != nil || reason != replica.HandoverSuperseded {
		t.Fatalf("evaluate = %q, %v", reason, err)
	}
	start.finishOnPeer(ctx, reason)
	if start.pending {
		t.Fatal("still pending")
	}
	if got := usage(store); got != [2]int64{20, 0} {
		t.Fatalf("the new primary counts used, reserved = %v; want 20 used and nothing held", got)
	}
	if owner, err := replica.ReadPairOwner(oldDB); err != nil || owner.Answers {
		t.Fatalf("record %+v, %v", owner, err)
	}
	if err := journalClean(filepath.Join(filepath.Dir(oldDB), "settlement-journal")); err != nil {
		t.Fatal(err)
	}
	stale, err := sqlite.Open(ctx, oldDB)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	if got := usage(stale); got != [2]int64{0, 200} {
		t.Fatalf("its own database changed: %v", got)
	}
}

func journalClean(dir string) error {
	if code := runJournalStatus(dir, bytes.NewBuffer(nil), bytes.NewBuffer(nil)); code != 0 {
		return errors.New("the journal has unsettled effects")
	}
	return nil
}

// TestHeldGatewayAsksThePeerOnlyWhenItMay lists what must hold before the
// journal goes to the peer.
func TestHeldGatewayAsksThePeerOnlyWhenItMay(t *testing.T) {
	p, _ := newTestPrimaryStart(t, "https://127.0.0.1:1")
	calls := 0
	var result error
	p.finishAnswers = func(context.Context, replica.Identity) error { calls++; return result }
	good := peerView{Reachable: true, Role: replica.PeerRolePrimary, SameData: true, Newer: true, Open: true, Answers: true}
	try := func(answers bool, reason string, edit func(*peerView)) int {
		t.Helper()
		if err := replica.WritePairOwner(p.mainPath(), replica.PairOwner{Name: "pair-00000000000000aa", Answers: answers}); err != nil {
			t.Fatal(err)
		}
		p.lastPeer, p.finishNext, calls = good, time.Time{}, 0
		if edit != nil {
			edit(&p.lastPeer)
		}
		p.finishOnPeer(context.Background(), reason)
		return calls
	}
	const superseded = replica.HandoverSuperseded
	if try(true, superseded, nil) != 1 || p.pending {
		t.Fatal("did not settle on the new primary")
	}
	for name, n := range map[string]int{
		"no answers ran":       try(false, superseded, nil),
		"another reason":       try(true, replica.HandoverConflict, nil),
		"not newer":            try(true, superseded, func(v *peerView) { v.Newer = false }),
		"not serving yet":      try(true, superseded, func(v *peerView) { v.Open = false }),
		"another contract":     try(true, superseded, func(v *peerView) { v.Answers = false }),
		"a standby, not newer": try(true, superseded, func(v *peerView) { v.Role = replica.PeerRoleStandby }),
	} {
		if n != 0 {
			t.Errorf("%s: asked the peer", name)
		}
	}
	result = errors.New("the peer is gone")
	if try(true, superseded, nil) != 1 || !p.pending {
		t.Fatal("a failed attempt must stay pending")
	}
	if p.finishOnPeer(context.Background(), superseded); calls != 1 {
		t.Fatal("tried again without a pause")
	}
}

// TestFenceRecordsNameTheHandoff: what a restart reads.
func TestFenceRecordsNameTheHandoff(t *testing.T) {
	url, stop := startTestPeer(t, func() replica.PeerStatus { return replica.PeerStatus{Role: replica.PeerRoleStandby} })
	defer stop()
	p, id := newTestPrimaryStart(t, url)
	s, err := sqlite.Open(context.Background(), p.mainPath())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const owner = "pair-00000000000000aa"
	h, _, err := newAnswerHandoff(p.repl, s, owner, id, handoff.Wait, handoff.SettleWait)
	if err != nil {
		t.Fatal(err)
	}
	hooks := newAnswerFenceHooks(h, p, owner, id)
	want := func(state string, answers bool) {
		t.Helper()
		got, err := replica.ReadHandover(p.mainPath())
		rec, recErr := replica.ReadPairOwner(p.mainPath())
		if err := errors.Join(err, recErr); err != nil || got != state || rec != (replica.PairOwner{Name: owner, Answers: answers}) {
			t.Fatalf("recorded %q, %+v, %v; want %q, answers %t", got, rec, err, state, answers)
		}
	}
	for _, step := range []struct {
		fenced, answers bool
		state           string
	}{{true, true, replica.HandoverFenced}, {false, false, ""}, {true, false, replica.HandoverFenced}, {true, true, replica.HandoverFenced}} {
		if err := hooks(step.fenced, step.answers); err != nil {
			t.Fatal(err)
		}
		want(step.state, step.answers)
	}
	h.HandOver()
	if err := hooks(true, true); err != nil {
		t.Fatal(err)
	}
	want(replica.HandoverSuperseded, true)
}

func newAnswerFenceHooks(h *handoff.Handoff, p *primaryStart, owner string, id replica.Identity) func(fenced, answers bool) error {
	hooks := router.ReplicationFenceHooks{Answers: h}
	autoFenceHooks(&hooks, p.peer, p.mainPath(), owner, func() replica.Identity { return id })
	return hooks.PersistFence
}

// TestHeldGatewayKeepsItsDatabasesUntilItsAnswersEnded: the peer still holds
// their reservations.
func TestHeldGatewayKeepsItsDatabasesUntilItsAnswersEnded(t *testing.T) {
	var gens map[string]string
	url, stop := startTestPeer(t, func() replica.PeerStatus {
		return replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: gens}
	})
	defer stop()
	p, id := newTestPrimaryStart(t, url)
	gens = map[string]string{"gateway": generationOf(id, 1)}
	if err := replica.WritePairOwner(p.mainPath(), replica.PairOwner{Name: "pair-00000000000000aa", Answers: true}); err != nil {
		t.Fatal(err)
	}
	body := func(extra string) string {
		return `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"` + id.String() + `"}` + extra + `}`
	}
	call := func(extra string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/admin/replication/demote-reset", strings.NewReader(body(extra)))
		r.Header.Set("Authorization", "Bearer repl")
		w := httptest.NewRecorder()
		p.handler().ServeHTTP(w, r)
		return w
	}
	if w := call(""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "replication_answers_pending") {
		t.Fatalf("demote-reset = %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(p.mainPath()); err != nil {
		t.Fatal(err)
	}
	if w := call(`,"accept_pending_journal":true`); w.Code != http.StatusOK {
		t.Fatalf("accepted demote-reset = %d %s", w.Code, w.Body)
	}
}

// TestPromotionWithoutTheFormerPrimary: nobody will say that its answers
// ended, so the first start releases them.
func TestPromotionWithoutTheFormerPrimary(t *testing.T) {
	ctx := context.Background()
	url, stop := startTestPeer(t, func() replica.PeerStatus { return replica.PeerStatus{Role: replica.PeerRolePrimary, Fenced: true} })
	alive, _ := newTestPrimaryStart(t, url)
	defer stop()
	gone, _ := newTestPrimaryStart(t, "https://127.0.0.1:1")
	for _, tc := range []struct {
		p         *primaryStart
		finalPass bool
		want      bool
	}{{gone, false, true}, {gone, true, false}, {alive, false, false}} {
		if peerGone, err := recordPromotion(ctx, tc.p.repl, tc.p.mainPath(), tc.finalPass); err != nil || peerGone != tc.want {
			t.Fatalf("final pass %t: peerGone=%v err=%v", tc.finalPass, peerGone, err)
		}
		if rec, err := replica.ReadPairOwner(tc.p.mainPath()); err != nil || rec.PeerGone != tc.want {
			t.Fatalf("final pass %t: %+v %v", tc.finalPass, rec, err)
		}
	}

	db := gone.mainPath()
	if peerGone, err := recordPromotion(ctx, gone.repl, db, false); err != nil || !peerGone {
		t.Fatalf("peerGone=%v err=%v", peerGone, err)
	}
	name, err := ensurePairOwner(db)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	if err := errors.Join(s.SetPairOwner(name), s.CreateAccount(ctx, storage.Account{AccountID: "acct", Status: "active", CreatedAt: now})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveQuota(storage.WithReservationOwner(ctx, "pair-00000000000000aa"), storage.ReservationRequest{
		RequestID: "r", AccountID: "acct", WindowDate: now.Format(time.DateOnly), RequestedTokens: 10, DailyQuota: 100, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := releaseGonePeer(ctx, s, db); err != nil {
		t.Fatal(err)
	}
	if _, reserved, err := s.DailyUsage(ctx, "acct", now.Format(time.DateOnly)); err != nil || reserved != 0 {
		t.Fatalf("still reserved: %d %v", reserved, err)
	}
	if rec, err := replica.ReadPairOwner(db); err != nil || rec != (replica.PairOwner{Name: name}) {
		t.Fatalf("%+v %v", rec, err)
	}
}

// TestOperatorStopsASettleAttempt: an attempt at the peer can take a minute,
// and an operator does not wait for it.
func TestOperatorStopsASettleAttempt(t *testing.T) {
	p, _ := newTestPrimaryStart(t, "https://127.0.0.1:1")
	if err := replica.WritePairOwner(p.mainPath(), replica.PairOwner{Name: "pair-00000000000000aa", Answers: true}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	p.finishAnswers = func(ctx context.Context, _ replica.Identity) error { close(started); <-ctx.Done(); return ctx.Err() }
	p.lastPeer = peerView{Reachable: true, Role: replica.PeerRolePrimary, SameData: true, Newer: true, Open: true, Answers: true}
	if !p.begin() {
		t.Fatal("no slot")
	}
	go func() { p.finishOnPeer(context.Background(), replica.HandoverSuperseded); p.end(false) }()
	<-started
	r := httptest.NewRequest(http.MethodPost, "/admin/replication/demote-reset", strings.NewReader(`{"confirm":"reset-fenced-primary","expected_generations":{}}`))
	r.Header.Set("Authorization", "Bearer repl")
	w := httptest.NewRecorder()
	p.handler().ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "replication_generation_mismatch") { // it had the slot
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if !p.pending || p.waitsFor == "" {
		t.Fatal("a stopped attempt must stay pending")
	}
}

// TestHeldGatewaySaysAtOnceThatAnswersArePending: a script that polls must not
// read "settled" before the first look at the peer.
func TestHeldGatewaySaysAtOnceThatAnswersArePending(t *testing.T) {
	p, _ := newTestPrimaryStart(t, "https://127.0.0.1:1")
	if err := errors.Join(replica.WriteHandover(p.mainPath(), replica.HandoverSuperseded),
		replica.WritePairOwner(p.mainPath(), replica.PairOwner{Name: "pair-00000000000000aa", Answers: true})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := p.run(ctx); done <- err }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+p.repl.StandbyListen+"/admin/replication/status", nil)
		req.Header.Set("Authorization", "Bearer read")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			continue
		}
		var body struct {
			Role    string `json:"role"`
			Pending bool   `json:"answers_pending"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if err != nil || body.Role != "held" || !body.Pending {
			t.Fatalf("first status: %+v %v", body, err)
		}
		return
	}
}
