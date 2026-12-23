package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAnswers records the calls of the fence in order.
type fakeAnswers struct {
	AnswerHandoff // the seller writes are not used here

	mu         sync.Mutex
	log        []string
	frozen     bool
	handedOver bool
	freezeErr  error
	finishErr  error
}

func (f *fakeAnswers) note(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, s)
}

func (f *fakeAnswers) has(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.log, s)
}

func (f *fakeAnswers) isFrozen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frozen
}

func (f *fakeAnswers) Freeze(context.Context) error {
	f.note("freeze")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.freezeErr != nil {
		return f.freezeErr
	}
	f.frozen = true
	return nil
}

func (f *fakeAnswers) Thaw(context.Context) error {
	f.note("thaw")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.handedOver {
		return errors.New("handed over")
	}
	f.frozen = false
	return nil
}

func (f *fakeAnswers) HandOver() {
	f.note("handover")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handedOver = true
}

func (f *fakeAnswers) HandedOver() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handedOver
}

func (f *fakeAnswers) Finish(context.Context) error {
	f.note("finish")
	return f.finishErr
}

type answerRig struct {
	*switchRig
	answers *fakeAnswers
	release chan struct{} // ends the running requests

	mu         sync.Mutex
	records    [][2]bool
	persistErr error
}

func (r *answerRig) lastRecord() [2]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.records) == 0 {
		return [2]bool{}
	}
	return r.records[len(r.records)-1]
}

func newAnswerRig(t *testing.T) *answerRig {
	t.Helper()
	r := &answerRig{answers: &fakeAnswers{}, release: make(chan struct{})}
	r.switchRig = newSwitchRig(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Long") != "" {
			_, _ = io.WriteString(w, "begin ")
			_ = http.NewResponseController(w).Flush()
			<-r.release
			_, _ = io.WriteString(w, "end")
			return
		}
		echo(w, req)
	}, func(s *switchRig) {
		s.answers = r.answers
		s.persisted = func(fenced, answers bool) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.persistErr != nil {
				return r.persistErr
			}
			r.records = append(r.records, [2]bool{fenced, answers})
			return nil
		}
	})
	r.peerAnswers.Store(true)
	return r
}

func (r *answerRig) long(t *testing.T, path string) <-chan holdAnswer {
	t.Helper()
	before := r.old.InFlightBuyerRequests()
	req := r.post(path, "")
	req.Header.Set("X-Long", "1")
	c := r.send(req)
	eventually(t, "the request runs", func() bool { return r.old.InFlightBuyerRequests() == before+1 })
	return c
}

func (r *answerRig) wantWhole(t *testing.T, c <-chan holdAnswer) {
	t.Helper()
	if a := wait(t, c); a.err != nil || a.code != http.StatusOK || a.body != "begin end" || a.header.Get("X-Served-By") != "old" {
		t.Fatalf("running answer = %+v", a)
	}
}

const demoteABody = `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5"}}`

// TestAnswersGoOnAfterTheHandoff: the fence does not wait for a running
// answer, new requests go to the peer, and the databases go only after the
// answer ended and its rest was settled.
func TestAnswersGoOnAfterTheHandoff(t *testing.T) {
	r := newAnswerRig(t)
	running := r.long(t, "/v1/chat/completions")
	r.fence(t)
	if !r.answers.isFrozen() || r.lastRecord() != [2]bool{true, true} {
		t.Fatalf("after the fence: %v, recorded %v", r.answers.log, r.lastRecord())
	}
	if n := r.old.HandoffInFlight(); n != 0 {
		t.Fatalf("the peer waits for %d requests", n)
	}
	held := r.send(r.post("/v1/chat/completions", "x"))
	eventually(t, "held", func() bool { return r.held() == 1 })
	r.peerServes.Store(true)
	if a := wait(t, held); a.err != nil || a.body != "echo:x" || a.header.Get("X-Served-By") != "next" {
		t.Fatalf("held request = %+v", a)
	}
	if !r.answers.HandedOver() {
		t.Fatal("the store calls were not handed over")
	}
	// Even a peer that now answers as a standby may have buyers' writes.
	for _, body := range []string{`{}`, `{"force":true}`} {
		if code, got := r.admin(t, "/admin/replication/unfence", body); code != http.StatusConflict || !strings.Contains(got, "replication_superseded") {
			t.Fatalf("unfence %s = %d %s", body, code, got)
		}
	}

	type result struct {
		code int
		body string
	}
	done := make(chan result, 1)
	go func() {
		code, body := r.admin(t, "/admin/replication/demote-reset", demoteABody)
		done <- result{code, body}
	}()
	eventually(t, "the demotion runs", r.old.ReplicationDemotingOrDemoted)
	rec := httptest.NewRecorder()
	r.old.handleFrontDoor(rec, httptest.NewRequest(http.MethodGet, FrontDoorPath, nil))
	if code, body := r.admin(t, "/admin/replication/demote-reset", demoteABody); code != http.StatusAccepted || !strings.Contains(body, `"running_answers":1`) {
		t.Fatalf("a second demote-reset = %d %s, want 202", code, body)
	}
	time.Sleep(300 * time.Millisecond)
	if r.demoted.Load() || r.answers.has("finish") {
		t.Fatal("the databases went while an answer ran")
	}
	close(r.release)
	r.wantWhole(t, running)
	if res := <-done; res.code != http.StatusOK || !strings.Contains(res.body, `"demoted":true`) {
		t.Fatalf("demote-reset = %+v", res)
	}
	if !r.demoted.Load() || !r.answers.has("finish") {
		t.Fatalf("demoted %t, calls %v", r.demoted.Load(), r.answers.log)
	}
}

// TestFenceWaitsForWhatCannotGoOn: requests that are no answers, and answers
// whose store calls the peer cannot take.
func TestFenceWaitsForWhatCannotGoOn(t *testing.T) {
	for name, tc := range map[string]struct {
		path        string
		peerAnswers bool
	}{
		"another request":            {"/v1/usage", true},
		"a peer of another contract": {"/v1/chat/completions", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAnswerRig(t)
			r.peerAnswers.Store(tc.peerAnswers)
			running := r.long(t, tc.path)
			if code, body := r.admin(t, "/admin/replication/fence", `{"drain_timeout_seconds":1}`); code != http.StatusConflict || !strings.Contains(body, "drain_timeout") {
				t.Fatalf("fence = %d %s", code, body)
			}
			if r.answers.has("freeze") {
				t.Fatal("the databases were closed under a running request")
			}
			close(r.release)
			r.wantWhole(t, running)
			r.fence(t)
			if r.answers.isFrozen() != tc.peerAnswers || r.lastRecord() != [2]bool{true, tc.peerAnswers} {
				t.Fatalf("frozen %t, recorded %v", r.answers.isFrozen(), r.lastRecord())
			}
			r.peerServes.Store(true)
			if a := wait(t, r.send(r.post("/v1/chat/completions", "x"))); a.body != "echo:x" {
				t.Fatalf("forwarded = %+v", a)
			}
			if r.answers.HandedOver() != tc.peerAnswers {
				t.Fatalf("handed over = %t", r.answers.HandedOver())
			}
		})
	}
}

// TestUnfenceOpensTheDatabases: the running answer goes on here.
func TestUnfenceOpensTheDatabases(t *testing.T) {
	r := newAnswerRig(t)
	running := r.long(t, "/v1/chat/completions")
	r.fence(t)
	if code, body := r.admin(t, "/admin/replication/unfence", `{}`); code != http.StatusOK {
		t.Fatalf("unfence = %d %s", code, body)
	}
	if r.answers.isFrozen() || r.lastRecord() != [2]bool{false, false} || r.old.answersGoOn() {
		t.Fatalf("after the unfence: %v, recorded %v", r.answers.log, r.lastRecord())
	}
	close(r.release)
	r.wantWhole(t, running)
}

// TestTakeoverDuringAnUnfenceStaysClosed: the peer serves although it answered
// as a standby before.
func TestTakeoverDuringAnUnfenceStaysClosed(t *testing.T) {
	r := newAnswerRig(t)
	r.fence(t)
	calls := 0
	r.checkUnfence = func() error {
		if calls++; calls == 1 {
			return nil
		}
		r.old.handOverAnswers() // the watcher was faster than this check
		return nil
	}
	if code, body := r.admin(t, "/admin/replication/unfence", `{}`); code != http.StatusConflict {
		t.Fatalf("unfence = %d %s", code, body)
	}
	if !r.old.ReplicationFenced() || !r.answers.isFrozen() || r.lastRecord() != [2]bool{true, true} {
		t.Fatalf("fenced %t, frozen %t, recorded %v", r.old.ReplicationFenced(), r.answers.isFrozen(), r.lastRecord())
	}
}

// TestFailedFenceCanBeRepeated: neither a freeze nor a record that failed
// leaves the databases closed or counts as a handoff candidate.
func TestFailedFenceCanBeRepeated(t *testing.T) {
	r := newAnswerRig(t)
	running := r.long(t, "/v1/chat/completions")
	fence := func(want int) {
		t.Helper()
		if code, body := r.admin(t, "/admin/replication/fence", `{"drain_timeout_seconds":2}`); code != want {
			t.Fatalf("fence = %d %s, want %d", code, body, want)
		}
	}
	r.answers.freezeErr = errors.New("busy")
	fence(http.StatusInternalServerError)
	r.answers.freezeErr = nil
	r.persistErr = errors.New("disk full")
	fence(http.StatusInternalServerError)
	if r.old.ReplicationFenceDrained() || r.answers.isFrozen() {
		t.Fatalf("drained %t, frozen %t", r.old.ReplicationFenceDrained(), r.answers.isFrozen())
	}
	r.persistErr = nil
	fence(http.StatusOK)
	if !r.answers.isFrozen() {
		t.Fatal("not frozen")
	}
	close(r.release)
	r.wantWhole(t, running)
}

func TestAnswerRequests(t *testing.T) {
	for path, want := range map[string]bool{
		"/v1/chat/completions": true, "/v1/messages": true, "/v1/images/edits": true, "/v1/videos": true, "/v1/videos/x/content": true,
		"/v1/realtime": false, "/v1/api-keys": false, "/v1/videosx": false, "/admin/replication/fence": false,
	} {
		if got := answerRequest(httptest.NewRequest(http.MethodPost, path, nil)); got != want {
			t.Errorf("%s = %t", path, got)
		}
	}
}

// TestNothingStartsWhileTheDatabasesAreStillClosed: between the lifted fence
// and the thaw.
func TestNothingStartsWhileTheDatabasesAreStillClosed(t *testing.T) {
	r := newAnswerRig(t)
	r.fence(t)
	calls := 0
	var c <-chan holdAnswer
	r.checkUnfence = func() error {
		if calls++; calls == 2 {
			if !r.answers.isFrozen() || r.old.ReplicationFenced() {
				t.Error("not the moment this test is about")
			}
			if _, ok := r.old.EnterBackgroundWriter(); ok {
				t.Error("a background writer started")
			}
			c = r.send(r.post("/v1/chat/completions", "x"))
			eventually(t, "held", func() bool { return r.held() == 1 })
		}
		return nil
	}
	if code, body := r.admin(t, "/admin/replication/unfence", `{}`); code != http.StatusOK {
		t.Fatalf("unfence = %d %s", code, body)
	}
	if a := wait(t, c); a.code != http.StatusOK || a.header.Get("X-Served-By") != "old" {
		t.Fatalf("answer = %+v", a)
	}
	if leave, ok := r.old.EnterBackgroundWriter(); !ok {
		t.Fatal("background writers stay out")
	} else {
		leave()
	}
}

// TestDemoteRecordsTheTakeoverFirst: a crash while answers still run must not
// look like a fence that can be undone.
func TestDemoteRecordsTheTakeoverFirst(t *testing.T) {
	r := newAnswerRig(t)
	running := r.long(t, "/v1/chat/completions")
	r.fence(t)
	r.mu.Lock()
	before := len(r.records)
	r.mu.Unlock()
	done := make(chan int, 1)
	go func() { // before the watcher saw the peer serve
		code, _ := r.admin(t, "/admin/replication/demote-reset", demoteABody)
		done <- code
	}()
	eventually(t, "the takeover is recorded", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.records) == before+1
	})
	if !r.answers.HandedOver() || r.demoted.Load() {
		t.Fatal("recorded at the wrong time")
	}
	close(r.release)
	r.wantWhole(t, running)
	if code := <-done; code != http.StatusOK {
		t.Fatal(code)
	}
}

// TestRepeatedUnfenceWaitsForTheFirst: the repeat must not open the databases
// while the first one still asks the peer. Neither may a new fence begin.
func TestRepeatedUnfenceWaitsForTheFirst(t *testing.T) {
	r := newAnswerRig(t)
	running := r.long(t, "/v1/chat/completions")
	r.fence(t)
	var calls atomic.Int32
	asking, answer := make(chan struct{}), make(chan struct{})
	r.checkUnfence = func() error {
		switch calls.Add(1) {
		case 1:
			return nil
		case 2:
			close(asking)
			<-answer
		}
		return errors.New("the peer is a primary")
	}
	codes := make(chan int, 2)
	unfence := func() { code, _ := r.admin(t, "/admin/replication/unfence", `{}`); codes <- code }
	go unfence()
	<-asking
	go unfence()
	if code, body := r.admin(t, "/admin/replication/fence", `{"drain_timeout_seconds":1}`); code != http.StatusConflict || !strings.Contains(body, "replication_fence_aborted") {
		t.Fatalf("fence during an unfence = %d %s", code, body)
	}
	time.Sleep(100 * time.Millisecond)
	if !r.answers.isFrozen() {
		t.Fatal("the repeat opened the databases")
	}
	close(answer)
	for range 2 {
		if code := <-codes; code != http.StatusConflict {
			t.Fatalf("unfence = %d", code)
		}
	}
	if !r.old.ReplicationFenced() || !r.answers.isFrozen() || !r.old.answersGoOn() {
		t.Fatal("not fenced again")
	}
	r.peerServes.Store(true)
	eventually(t, "handed over", r.answers.HandedOver)
	close(r.release)
	r.wantWhole(t, running)
}

// TestFinishAnswersSaysWhenThePeerWasNotTold: a held gateway tries again, a
// demote goes on.
func TestFinishAnswersSaysWhenThePeerWasNotTold(t *testing.T) {
	r := newAnswerRig(t)
	r.answers.finishErr = errors.New("the peer restarts")
	if err := r.old.FinishAnswers(context.Background(), r.answers, time.Second); !errors.Is(err, errPeerNotTold) {
		t.Fatal(err)
	}
	r.fence(t)
	r.peerServes.Store(true)
	eventually(t, "handed over", r.answers.HandedOver)
	if code, body := r.admin(t, "/admin/replication/demote-reset", demoteABody); code != http.StatusOK {
		t.Fatalf("demote-reset = %d %s", code, body)
	}
}
