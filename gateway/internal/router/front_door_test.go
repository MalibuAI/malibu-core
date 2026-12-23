package router

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// TestAutomaticRoleFenceHooks: the fence is on disk before it counts as
// drained, an unfence and a demote-reset ask the peer first, and the front
// door closes before the databases do.
func TestAutomaticRoleFenceHooks(t *testing.T) {
	var (
		persistErr, unfenceErr, fenceErr error
		demoteErr                        = errors.New("peer is a standby")
		recorded                         bool
		drainedWhenRecorded              bool
		doorSeenBeforeDemote             bool
		polled                           = make(chan string, 1024)
		stopPolling, pollerDone          = make(chan struct{}), make(chan struct{})
	)
	var srv *Server
	var h http.Handler
	h, srv = newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role:        "primary",
		Generations: func() map[string]string { return map[string]string{"gateway": "abcd1234/5"} },
		DemoteReset: func(context.Context) ([]string, error) {
			select {
			case <-srv.replicationFence.doorClosedSeen:
				doorSeenBeforeDemote = true
			default:
			}
			return []string{"gateway.db"}, nil
		},
		PersistFence: func(fenced, _ bool) error {
			if persistErr != nil {
				return persistErr
			}
			recorded = fenced
			drainedWhenRecorded = srv.replicationFence.drained.Load()
			return nil
		},
		CheckFence:       func(context.Context) error { return fenceErr },
		CheckUnfence:     func(context.Context) error { return unfenceErr },
		CheckDemote:      func(context.Context) error { return demoteErr },
		ManagedFrontDoor: true,
	}))
	post := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	door := func() string {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, FrontDoorPath, nil))
		return rr.Body.String()
	}
	const fence, unfence, demote = "/admin/replication/fence", "/admin/replication/unfence", "/admin/replication/demote-reset"
	const demoteBody = `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5"}}`

	fenceErr = ErrPeerUnclear
	for _, body := range []string{`{"prepare_only":true}`, `{"prepare_only":true,"skip_full_hash":true}`} {
		if code := post(fence, body); code != http.StatusConflict || srv.ReplicationFenced() {
			t.Fatalf("fence %s without a standby = %d, fenced %t; want 409, false", body, code, srv.ReplicationFenced())
		}
	}
	// A plain standby has no peer listener; rolling back to it needs a fence.
	if code := post(fence, `{}`); code != http.StatusOK || !srv.ReplicationFenceDrained() {
		t.Fatalf("fence with a silent peer = %d, want 200", code)
	}
	epoch := srv.fenceEpoch()
	if code := post(fence, `{}`); code != http.StatusOK || srv.fenceEpoch() != epoch {
		t.Fatalf("repeated fence = %d, epoch %d; want 200 and no new drain", code, srv.fenceEpoch())
	}
	if code := post(unfence, `{}`); code != http.StatusOK {
		t.Fatalf("unfence = %d", code)
	}
	fenceErr = errors.New("the peer is a primary")
	if code := post(fence, `{}`); code != http.StatusConflict || srv.ReplicationFenced() {
		t.Fatalf("fence with a primary peer = %d, want 409", code)
	}
	fenceErr = nil

	persistErr = errors.New("disk full")
	if code := post(fence, `{}`); code != http.StatusInternalServerError || srv.ReplicationFenceDrained() {
		t.Fatalf("fence that cannot be recorded = %d, drained %t; want 500, false", code, srv.ReplicationFenceDrained())
	}
	if code := post(unfence, `{}`); code != http.StatusInternalServerError || !srv.ReplicationFenced() {
		t.Fatalf("unfence that cannot be recorded = %d, fenced %t; want 500, true", code, srv.ReplicationFenced())
	}
	persistErr = nil
	if code := post(fence, `{}`); code != http.StatusOK || !recorded || drainedWhenRecorded {
		t.Fatalf("fence = %d, recorded %t, drained before the record %t", code, recorded, drainedWhenRecorded)
	}
	if got := door(); got != FrontDoorOpen {
		t.Fatalf("front door while fenced = %q, want open", got)
	}
	unfenceErr = errors.New("peer took over")
	if code := post(unfence, `{}`); code != http.StatusConflict || !srv.ReplicationFenceDrained() {
		t.Fatalf("unfence after a takeover = %d, want 409 and still fenced", code)
	}
	if code := post(unfence, `{"force":true}`); code != http.StatusConflict {
		t.Fatalf("accepted unreachable peer after a takeover = %d, want 409", code)
	}
	unfenceErr = ErrPeerUnclear
	for body, want := range map[string]int{``: http.StatusConflict, `{}`: http.StatusConflict, `{"x":1}`: http.StatusBadRequest} {
		if code := post(unfence, body); code != want || !srv.ReplicationFenceDrained() {
			t.Fatalf("unfence %q with a silent peer = %d, want %d and still fenced", body, code, want)
		}
	}
	if code := post(unfence, `{"force":true}`); code != http.StatusOK || recorded || srv.ReplicationFenced() {
		t.Fatalf("unfence = %d, recorded %t", code, recorded)
	}
	// A caller that hangs up during the check does not hide the peer's answer.
	if code := post(fence, `{}`); code != http.StatusOK {
		t.Fatalf("fence = %d", code)
	}
	callCtx, hangUp := context.WithCancel(context.Background())
	checkUnfence := srv.replicationFence.hooks.CheckUnfence
	srv.replicationFence.hooks.CheckUnfence = func(ctx context.Context) error {
		hangUp()
		if ctx.Err() != nil {
			return ErrPeerUnclear
		}
		return errors.New("the peer is a primary")
	}
	hung := httptest.NewRequest(http.MethodPost, unfence, bytes.NewBufferString(`{"force":true}`)).WithContext(callCtx)
	hung.Header.Set("Authorization", "Bearer op_secret")
	h.ServeHTTP(httptest.NewRecorder(), hung)
	if !srv.ReplicationFenceDrained() {
		t.Fatal("a forced unfence whose caller hung up lifted the fence although the peer serves")
	}
	srv.replicationFence.hooks.CheckUnfence = checkUnfence
	unfenceErr = nil
	if code := post(unfence, `{}`); code != http.StatusOK {
		t.Fatalf("unfence = %d", code)
	}
	// The peer turns out to be a primary right after the unfence.
	if code := post(fence, `{}`); code != http.StatusOK {
		t.Fatalf("fence = %d", code)
	}
	asked := 0
	srv.replicationFence.hooks.CheckUnfence = func(context.Context) error {
		if asked++; asked == 1 {
			return ErrPeerUnclear
		}
		return errors.New("the peer is a primary")
	}
	if code := post(unfence, `{"force":true}`); code != http.StatusConflict || !srv.ReplicationFenced() || !recorded {
		t.Fatalf("unfence that a peer overtook = %d, fenced %t, recorded %t; want 409, true, true", code, srv.ReplicationFenced(), recorded)
	}
	if code := post(fence, `{}`); code != http.StatusOK {
		t.Fatalf("second fence = %d", code)
	}
	if code := post(demote, demoteBody); code != http.StatusConflict || srv.ReplicationDemotingOrDemoted() {
		t.Fatalf("demote-reset without a primary peer = %d, want 409 and no change", code)
	}
	demoteErr = nil
	go func() {
		defer close(pollerDone)
		for {
			select {
			case <-stopPolling:
				return
			case <-time.After(20 * time.Millisecond):
				polled <- door()
			}
		}
	}()
	if code := post(demote, demoteBody); code != http.StatusOK || !doorSeenBeforeDemote {
		t.Fatalf("demote-reset = %d, front door closed first %t", code, doorSeenBeforeDemote)
	}
	close(stopPolling)
	for done := false; !done; {
		select {
		case <-polled:
		case <-pollerDone:
			done = true
		}
	}
	if got := door(); got != FrontDoorClosed {
		t.Fatalf("front door after demote-reset = %q, want closed", got)
	}
}
