package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// mediaJournalRig is an image test rig whose server has a real journal and
// whose fake coordinator can be switched down (every admit and close
// answers 503) and back up.
type mediaJournalRig struct {
	*imageTestRig
	srv  *Server
	jnl  *journal.Journal
	down atomic.Bool
}

func newMediaJournalRig(t *testing.T, mutate ...func(*imageTestRig)) *mediaJournalRig {
	t.Helper()
	old := imageChargeConfirmWindow
	imageChargeConfirmWindow = 200 * time.Millisecond
	t.Cleanup(func() { imageChargeConfirmWindow = old })
	mr := &mediaJournalRig{}
	unavailable := map[string]any{"error": map[string]string{"code": ""}}
	mr.imageTestRig = newImageTestRig(t, append([]func(*imageTestRig){func(r *imageTestRig) {
		r.admitFn = func(a mediaBillingAdmitRequest, _ int) (int, any) {
			if mr.down.Load() {
				return http.StatusServiceUnavailable, unavailable
			}
			return http.StatusOK, map[string]any{"hold_id": "mh_1", "status": "active", "max_units": a.Units, "bound_credits": a.Units * 40}
		}
		r.closeFn = func(c mediaBillingCloseRequest) (int, any) {
			if mr.down.Load() {
				return http.StatusServiceUnavailable, unavailable
			}
			billed := int64(0)
			if c.Outcome == "succeeded" {
				billed = c.DeliveredUnits
			}
			return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": c.Outcome, "billed_units": billed}
		}
	}}, mutate...)...)
	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jnl.Close() })
	mr.jnl = jnl
	mr.srv = New(mr.cfg, mr.store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	return mr
}

func (mr *mediaJournalRig) post(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mr.key)
	rec := httptest.NewRecorder()
	mr.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (mr *mediaJournalRig) unsealed(t *testing.T) []journal.Record {
	t.Helper()
	scan, err := mr.jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	return scan.Unsealed
}

func (mr *mediaJournalRig) lastClose() mediaBillingCloseRequest {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if len(mr.closes) == 0 {
		return mediaBillingCloseRequest{}
	}
	return mr.closes[len(mr.closes)-1]
}

const imageBody = `{"model":"test/image-model","prompt":"x","n":2}`

func TestMediaJournalSealsDeliveredJob(t *testing.T) {
	mr := newMediaJournalRig(t)
	if rec := mr.post(imageBody); rec.Code != http.StatusOK {
		t.Fatalf("job: %d %s", rec.Code, rec.Body.String())
	}
	scan, err := mr.jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if scan.Effects != 1 || len(scan.Unsealed) != 0 {
		t.Fatalf("delivered job: %d effects, unsealed %+v", scan.Effects, scan.Unsealed)
	}
}

func TestMediaJournalAdmitRecordCarriesTheAdmitRequest(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	if rec := mr.post(imageBody); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("admit while coordinator down: %d %s", rec.Code, rec.Body.String())
	}
	pending := mr.unsealed(t)
	if len(pending) != 1 || pending[0].Effect != journal.EffectMediaAdmit {
		t.Fatalf("unsealed = %+v", pending)
	}
	mr.mu.Lock()
	sent := mr.admits[0]
	mr.mu.Unlock()
	if got := mediaAdmitRequestFromRecord(pending[0]); got != sent {
		t.Fatalf("journaled admit %+v differs from the admit sent %+v", got, sent)
	}
}

// A lost admit answer: the hold landed but the gateway never learned it.
// Recovery re-sends the identical admit, gets the hold, and refunds it.
func TestMediaJournalRecoversLostAdmit(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	mr.post(imageBody)
	mr.down.Store(false)
	sum, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Settled != 1 || len(mr.unsealed(t)) != 0 {
		t.Fatalf("recovery %+v, unsealed %+v", sum, mr.unsealed(t))
	}
	mr.mu.Lock()
	last := mr.admits[len(mr.admits)-1]
	first := mr.admits[0]
	mr.mu.Unlock()
	if last != first {
		t.Fatalf("recovery admit %+v is not identical to %+v", last, first)
	}
	if c := mr.lastClose(); c.HoldID != "mh_1" || c.Outcome != "failed" || c.DeliveredUnits != 0 {
		t.Fatalf("recovery close = %+v", c)
	}
}

// The job completed but its charge was never confirmed, so nothing was
// delivered. Recovery refunds the still-open hold.
func TestMediaJournalRefundsUnconfirmedUndeliveredJob(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.upBody = func(int) string {
		mr.down.Store(true)
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	rec := mr.post(imageBody)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), testPNG) {
		t.Fatalf("unconfirmed job: %d %s", rec.Code, rec.Body.String())
	}
	mr.down.Store(false)
	if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if c := mr.lastClose(); c.Outcome != "failed" {
		t.Fatalf("recovery close = %+v", c)
	}
	if len(mr.unsealed(t)) != 0 {
		t.Fatalf("still unsealed: %+v", mr.unsealed(t))
	}
}

// If the hold is already closed (the unconfirmed charge landed, or it was
// refunded), recovery's identical admit is answered media_hold_settled: the
// job is sealed and nothing is closed.
func TestMediaJournalSealsWhenTheHoldIsAlreadyClosed(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	mr.post(imageBody)
	mr.down.Store(false)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_settled"}}
	}
	closesBefore := len(mr.closes)
	if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if len(mr.closes) != closesBefore || len(mr.unsealed(t)) != 0 {
		t.Fatalf("closes %d -> %d, unsealed %+v", closesBefore, len(mr.closes), mr.unsealed(t))
	}
}

// A decided refund whose answer was lost is journaled as a media_close and
// re-sent identically, keeping its outcome.
func TestMediaJournalResendsUnconfirmedClose(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.upStatus = http.StatusInternalServerError
	mr.upBody = func(int) string {
		mr.down.Store(true)
		return `{"error":"boom"}`
	}
	if rec := mr.post(imageBody); rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure: %d %s", rec.Code, rec.Body.String())
	}
	effects := map[string]bool{}
	for _, r := range mr.unsealed(t) {
		effects[r.Effect] = true
	}
	if !effects[journal.EffectMediaClose] || !effects[journal.EffectMediaAdmit] {
		t.Fatalf("unsealed effects = %v", effects)
	}
	mr.down.Store(false)
	admitsBefore := len(mr.admits)
	if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if len(mr.admits) != admitsBefore {
		t.Fatal("recovery re-admitted a job whose close record drives it")
	}
	if c := mr.lastClose(); c.HoldID != "mh_1" || c.Outcome != "failed" {
		t.Fatalf("recovery close = %+v", c)
	}
	if len(mr.unsealed(t)) != 0 {
		t.Fatalf("still unsealed: %+v", mr.unsealed(t))
	}
}

func TestMediaJournalSealsFinalAdmitRefusal(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance"}}
	}
	if rec := mr.post(imageBody); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("refusal: %d", rec.Code)
	}
	if len(mr.unsealed(t)) != 0 {
		t.Fatalf("a refused admit left %+v", mr.unsealed(t))
	}
}

func TestMediaJournalNeverRedrivesALiveJob(t *testing.T) {
	mr := newMediaJournalRig(t)
	req := mediaBillingAdmitRequest{AccountID: "acct-img", RequestID: "img_live", Model: "test/image-model", Kind: "image", Size: "1024x1024", Quality: "standard", Units: 1, Funding: "auto"}
	untrack := mr.srv.trackMediaJob(req.RequestID)
	if err := mr.srv.writeMediaAdmitEffect(req); err != nil {
		t.Fatal(err)
	}
	sum, err := mr.srv.RecoverSettlementJournal(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Skipped != 1 || len(mr.admits) != 0 {
		t.Fatalf("live job re-driven: %+v, admits %d", sum, len(mr.admits))
	}
	untrack()
	if sum, _ = mr.srv.RecoverSettlementJournal(context.Background(), 0); sum.Settled != 1 {
		t.Fatalf("finished job not re-driven: %+v", sum)
	}
}

func TestMediaJournalPeerRecovery(t *testing.T) {
	mr := newMediaJournalRig(t)
	peer, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	req := mediaBillingAdmitRequest{AccountID: "acct-img", RequestID: "img_peer", Model: "test/image-model", Kind: "image", Size: "1024x1024", Quality: "standard", Units: 1, Funding: "auto"}
	if err := peer.WriteEffect(mediaAdmitRecord(req, fixedNow().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	// A job with the same id running here does not block a dead peer's.
	defer mr.srv.trackMediaJob(req.RequestID)()
	if _, err := mr.srv.RecoverPeerSettlementJournal(context.Background(), peer, 0); err != nil {
		t.Fatal(err)
	}
	scan, _ := peer.Scan()
	if len(scan.Unsealed) != 0 || mr.lastClose().Outcome != "failed" {
		t.Fatalf("peer job not closed: unsealed %+v, close %+v", scan.Unsealed, mr.lastClose())
	}
}

type failingEffectJournal struct{ SettlementJournal }

func (failingEffectJournal) WriteEffect(journal.Record) error { return errors.New("disk full") }

func TestMediaJournalWriteFailureRefusesBeforeAdmit(t *testing.T) {
	mr := newMediaJournalRig(t)
	srv := New(mr.cfg, mr.store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(failingEffectJournal{mr.jnl}))
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mr.key)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || len(mr.admits) != 0 || mr.upHits.Load() != 0 {
		t.Fatalf("journal failure: %d, admits %d, upstream %d", rec.Code, len(mr.admits), mr.upHits.Load())
	}
}

func TestMediaJournalQuarantinesConflictingAdmitAfterRetries(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	mr.post(imageBody)
	mr.down.Store(false)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_conflict"}}
	}
	var sum SettlementJournalRecoverySummary
	for i := 0; i < settlementJournalMaxConflictAttempts; i++ {
		sum, _ = mr.srv.RecoverSettlementJournalStartup(context.Background(), 0)
	}
	if sum.Quarantined != 1 {
		t.Fatalf("conflicting admit not quarantined: %+v", sum)
	}
}

// A decided timed_out refund whose answer was lost is re-sent with its own
// outcome, not re-derived from the admit record.
func TestMediaJournalKeepsTheJournaledCloseOutcome(t *testing.T) {
	mr := newMediaJournalRig(t, func(r *imageTestRig) {
		r.mutateCfg = func(c *config.Config) { c.RouterBackend.ImageModels[0].TimeoutSeconds = 1 }
	})
	mr.upBody = func(int) string {
		mr.down.Store(true)
		time.Sleep(1500 * time.Millisecond)
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	if rec := mr.post(imageBody); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout: %d %s", rec.Code, rec.Body.String())
	}
	mr.down.Store(false)
	if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if c := mr.lastClose(); c.Outcome != "timed_out" || len(mr.unsealed(t)) != 0 {
		t.Fatalf("recovery close = %+v, unsealed %+v", c, mr.unsealed(t))
	}
}

func TestMediaJournalCloseAnswersThatEndTheJob(t *testing.T) {
	for _, code := range []string{"media_hold_not_found", "media_hold_conflict", "media_hold_settled"} {
		mr := newMediaJournalRig(t)
		if err := mr.srv.writeMediaCloseEffect("acct-img", "img_c", mediaBillingCloseRequest{HoldID: "mh_9", Outcome: "failed"}); err != nil {
			t.Fatal(err)
		}
		mr.closeFn = func(mediaBillingCloseRequest) (int, any) {
			return http.StatusConflict, map[string]any{"error": map[string]string{"code": code}}
		}
		if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		if len(mr.unsealed(t)) != 0 {
			t.Fatalf("%s: close record not sealed", code)
		}
	}
}

// Only synchronous image jobs are abandoned on recovery; another kind's
// record is left alone until that kind defines its own recovery.
func TestMediaJournalLeavesNonImageJobsAlone(t *testing.T) {
	mr := newMediaJournalRig(t)
	req := mediaBillingAdmitRequest{AccountID: "acct-img", RequestID: "aud_1", Model: "test/audio-model", Kind: "audio", Size: "1280x720", Quality: "standard", Units: 5, Funding: "auto"}
	if err := mr.srv.writeMediaAdmitEffect(req); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < settlementJournalMaxConflictAttempts+1; i++ {
		if _, err := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
	}
	if n := mr.srv.journalAttempts.next(journal.Key{AccountID: req.AccountID, RequestID: req.RequestID, Effect: journal.EffectMediaAdmit}); n != 1 {
		t.Fatalf("leaving an audio record alone consumed %d quarantine attempts", n-1)
	}
	if len(mr.admits) != 0 || len(mr.closes) != 0 || len(mr.unsealed(t)) != 1 {
		t.Fatalf("audio record touched: admits %d closes %d unsealed %d", len(mr.admits), len(mr.closes), len(mr.unsealed(t)))
	}
}

// An auth or route error says nothing about the hold, so it never counts
// toward quarantine.
func TestMediaJournalAuthErrorsAreTransient(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	mr.post(imageBody)
	mr.down.Store(false)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "unauthorized"}}
	}
	for i := 0; i < settlementJournalMaxConflictAttempts+2; i++ {
		sum, _ := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0)
		if sum.Quarantined != 0 {
			t.Fatalf("pass %d quarantined on an auth error", i)
		}
	}
	if len(mr.unsealed(t)) != 1 {
		t.Fatalf("record lost: %+v", mr.unsealed(t))
	}
}

// A final refusal is answered from memory for a while: no journal bytes and
// no admit, so an unfunded account cannot fill the journal.
func TestMediaRefusalCacheSkipsJournalAndAdmit(t *testing.T) {
	old := mediaRefusalTTL
	mediaRefusalTTL = 300 * time.Millisecond
	t.Cleanup(func() { mediaRefusalTTL = old })
	mr := newMediaJournalRig(t)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance"}}
	}
	for i := 0; i < 5; i++ {
		if rec := mr.post(imageBody); rec.Code != http.StatusPaymentRequired {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	scan, _ := mr.jnl.Scan()
	if len(mr.admits) != 1 || scan.Effects != 1 {
		t.Fatalf("refused flood: %d admits, %d journal effects", len(mr.admits), scan.Effects)
	}
	time.Sleep(350 * time.Millisecond)
	mr.post(imageBody)
	if len(mr.admits) != 2 {
		t.Fatalf("refusal cached past its TTL: %d admits", len(mr.admits))
	}
}

func TestMediaRefusalCacheScope(t *testing.T) {
	s := &Server{}
	base := mediaBillingAdmitRequest{AccountID: "a", KeyID: "k1", Model: "m", Size: "1024x1024", Quality: "hd", Units: 4}
	balance := &mediaBillingError{coordinatorCode: "insufficient_balance"}
	s.rememberMediaRefusal(base, balance)
	with := func(f func(*mediaBillingAdmitRequest)) mediaBillingAdmitRequest {
		r := base
		f(&r)
		return r
	}
	if s.cachedMediaRefusal(base) != balance || s.cachedMediaRefusal(with(func(r *mediaBillingAdmitRequest) { r.Units = 8 })) != balance {
		t.Fatal("same or larger job not refused from the cache")
	}
	for name, r := range map[string]mediaBillingAdmitRequest{
		"fewer units":   with(func(r *mediaBillingAdmitRequest) { r.Units = 1 }),
		"other quality": with(func(r *mediaBillingAdmitRequest) { r.Quality = "standard" }),
		"other account": with(func(r *mediaBillingAdmitRequest) { r.AccountID = "b" }),
	} {
		if s.cachedMediaRefusal(r) != nil {
			t.Fatalf("%s refused from the cache", name)
		}
	}
	budget := &mediaBillingError{coordinatorCode: "key_budget_exceeded"}
	s.rememberMediaRefusal(with(func(r *mediaBillingAdmitRequest) { r.KeyID = "k2"; r.Quality = "standard" }), budget)
	if s.cachedMediaRefusal(with(func(r *mediaBillingAdmitRequest) { r.Quality = "standard" })) != nil {
		t.Fatal("another key's budget refusal applied")
	}
	unpriced := &mediaBillingError{coordinatorCode: "media_model_unpriced"}
	s.rememberMediaRefusal(with(func(r *mediaBillingAdmitRequest) { r.Size = "512x512" }), unpriced)
	if s.cachedMediaRefusal(with(func(r *mediaBillingAdmitRequest) { r.Size = "512x512"; r.Units = 1 })) != unpriced {
		t.Fatal("unpriced refusal not reused for any unit count")
	}
}

type fullishJournal struct {
	SettlementJournal
	bytes int64
}

func (f fullishJournal) MetricsSnapshot() journal.Snapshot { return journal.Snapshot{Bytes: f.bytes} }

// Media may use only part of the journal: near the cap, new media jobs are
// refused before they write anything, leaving the rest to chat settlement.
func TestMediaJournalShareRefusesNearTheCap(t *testing.T) {
	mr := newMediaJournalRig(t)
	limit := mr.cfg.Settlement.JournalMaxTotalBytes
	srv := New(mr.cfg, mr.store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(fullishJournal{mr.jnl, limit / 4 * 3}))
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mr.key)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	scan, _ := mr.jnl.Scan()
	if rec.Code != http.StatusServiceUnavailable || len(mr.admits) != 0 || scan.Effects != 0 {
		t.Fatalf("near the cap: %d, admits %d, effects %d", rec.Code, len(mr.admits), scan.Effects)
	}
	srv = New(mr.cfg, mr.store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(fullishJournal{mr.jnl, limit/4*3 - 1}))
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mr.key)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("below the share: %d %s", rec.Code, rec.Body.String())
	}
}

// A 401/404/405 with no billing code (a proxy page) is transient too.
func TestMediaJournalCodelessAuthAnswersAreTransient(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.down.Store(true)
	mr.post(imageBody)
	mr.down.Store(false)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusNotFound, map[string]any{"message": "no route"}
	}
	for i := 0; i < settlementJournalMaxConflictAttempts+2; i++ {
		if sum, _ := mr.srv.RecoverSettlementJournalStartup(context.Background(), 0); sum.Quarantined != 0 {
			t.Fatalf("pass %d quarantined a codeless 404", i)
		}
	}
}

// Varying n, size or quality misses the refusal cache, but an account gets
// only a few journal-writing refusals a minute.
func TestMediaRefusedAdmitsAreCappedPerAccount(t *testing.T) {
	mr := newMediaJournalRig(t)
	mr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance"}}
	}
	var last *httptest.ResponseRecorder
	for _, q := range []string{"standard", "hd"} {
		for n := 4; n >= 1; n-- {
			last = mr.post(`{"model":"test/image-model","prompt":"x","quality":"` + q + `","n":` + strconv.Itoa(n) + `}`)
		}
	}
	scan, _ := mr.jnl.Scan()
	if len(mr.admits) != mediaRefusedAdmitsPerMinute || scan.Effects != mediaRefusedAdmitsPerMinute {
		t.Fatalf("stepping n: %d admits, %d journal effects", len(mr.admits), scan.Effects)
	}
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("over the refusal budget: %d %s", last.Code, last.Body.String())
	}
	assertErrorCode(t, last.Body.String(), "rate_limited")
}

// A prepaid account created without sign-in and never funded is refused
// before it can hold a job slot or write to the journal.
func TestImageGenerationsRefuseUnfundedPrepaidAccount(t *testing.T) {
	mr := newMediaJournalRig(t)
	key := createAccountAndKey(t, mr.store, mr.cfg, "prepaid_unfunded")
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mr.srv.Handler().ServeHTTP(rec, req)
	scan, _ := mr.jnl.Scan()
	if rec.Code != http.StatusPaymentRequired || len(mr.admits) != 0 || scan.Effects != 0 {
		t.Fatalf("unfunded prepaid account: %d, admits %d, effects %d", rec.Code, len(mr.admits), scan.Effects)
	}
}

// The optimistic prepaid marker (set by any payment attempt) is not evidence
// of money: a prepaid account carrying it but holding nothing is refused.
func TestImageGenerationsIgnoreOptimisticPrepaidMarker(t *testing.T) {
	mr := newMediaJournalRig(t)
	key := createAccountAndKey(t, mr.store, mr.cfg, "prepaid_marked")
	mr.srv.noteAllowanceDay("prepaid_marked", prepaidMarker, true)
	if !mr.srv.allowanceActive(context.Background(), "prepaid_marked", prepaidMarker) {
		t.Fatal("marker not set")
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mr.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired || len(mr.admits) != 0 {
		t.Fatalf("marked but unfunded prepaid account: %d, admits %d", rec.Code, len(mr.admits))
	}
}

// A wallet-only account (acct_* with quota_class='prepaid') without funding
// is also refused cleanly before holding a job slot or writing to the journal.
func TestImageGenerationsRefuseUnfundedWalletPrepaidAccount(t *testing.T) {
	mr := newMediaJournalRig(t)
	if err := mr.store.CreateAccount(context.Background(), storage.Account{
		AccountID:        "acct_wallet_unfunded",
		Status:           "active",
		QuotaClass:       "prepaid",
		ConcurrencyClass: "default",
		CreatedAt:        fixedNow(),
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	raw, _ := issueKey(t, mr.store, mr.cfg, "acct_wallet_unfunded")
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imageBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := httptest.NewRecorder()
	mr.srv.Handler().ServeHTTP(rec, req)
	scan, scanErr := mr.jnl.Scan()
	if scanErr != nil {
		t.Fatalf("jnl.Scan: %v", scanErr)
	}
	if rec.Code != http.StatusPaymentRequired || len(mr.admits) != 0 || scan.Effects != 0 {
		t.Fatalf("unfunded wallet prepaid account: %d, admits %d, effects %d", rec.Code, len(mr.admits), scan.Effects)
	}
	if !strings.Contains(rec.Body.String(), "insufficient_balance") {
		t.Fatalf("expected insufficient_balance error code, got %s", rec.Body.String())
	}
}
