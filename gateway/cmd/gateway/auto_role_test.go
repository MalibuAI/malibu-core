package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestResolveAutoReplicationOptions(t *testing.T) {
	good := map[string]string{
		envReplicationRole: "auto", envPeerKeySeed: testSeed, envPeerListen: "0.0.0.0:9444",
		envPeerURL: "https://peer.example:9444", envStandbyListen: "127.0.0.1:9443",
	}
	o, err := resolveReplicationOptions(envOf(good))
	if err != nil || !o.Auto || o.PeerListen == "" || o.PeerURL == "" || o.StandbyListen == "" {
		t.Fatalf("auto options = %+v, %v", o, err)
	}
	for _, missing := range []string{envPeerListen, envPeerURL, envStandbyListen, envPeerKeySeed} {
		env := map[string]string{}
		for k, v := range good {
			if k != missing {
				env[k] = v
			}
		}
		if _, err := resolveReplicationOptions(envOf(env)); err == nil {
			t.Errorf("auto without %s accepted", missing)
		}
	}
}

func writeEmpty(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectDiskRole(t *testing.T) {
	const gw, seller = "gateway.db", "seller.db"
	cases := []struct {
		name  string
		files []string
		want  string // "" = refused
	}{
		{"fresh volume", nil, roleStandby},
		{"imported database", []string{gw}, rolePrimary},
		{"primary", []string{gw, gw + replica.IdentitySuffix, seller, seller + replica.IdentitySuffix}, rolePrimary},
		{"primary, seller database never created", []string{gw, gw + replica.IdentitySuffix}, rolePrimary},
		{"copy", []string{gw, gw + replica.MarkerSuffix, seller, seller + replica.MarkerSuffix}, roleStandby},
		{"first copy pass cut short", []string{gw + replica.UnverifiedSuffix}, roleStandby},
		{"half promoted", []string{gw, gw + replica.IdentitySuffix, seller, seller + replica.MarkerSuffix}, roleStandby},
		{"main database lost, identity left", []string{gw + replica.IdentitySuffix}, ""},
		{"main database lost, seller left", []string{seller, seller + replica.IdentitySuffix}, ""},
		{"only a write-ahead log left", []string{gw + "-wal"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				writeEmpty(t, filepath.Join(dir, f))
			}
			got, err := detectDiskRole(map[string]string{"gateway": filepath.Join(dir, gw), "seller": filepath.Join(dir, seller)})
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("role = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestPrepareAutoRoleFinishesAnInterruptedDemotion(t *testing.T) {
	dir := t.TempDir()
	dbs := map[string]string{"gateway": filepath.Join(dir, "gateway.db"), "seller": filepath.Join(dir, "seller.db")}
	// The first removal already happened; the rest is left.
	writeEmpty(t, dbs["gateway"]+replica.IdentitySuffix)
	writeEmpty(t, dbs["seller"])
	if err := replica.WriteHandover(dbs["gateway"], replica.HandoverDemoting); err != nil {
		t.Fatal(err)
	}
	role, err := prepareAutoRole(dbs)
	if err != nil || role != roleStandby {
		t.Fatalf("role = %q, %v; want standby", role, err)
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Fatalf("left on disk: %v, %v", left, err)
	}
	// An unreadable record is never treated as "no record".
	writeEmpty(t, dbs["gateway"]+replica.HandoverSuffix)
	if _, err := prepareAutoRole(dbs); err == nil {
		t.Fatal("unreadable handover record accepted")
	}
}

// TestStandbyDropsTheRecordOfFormerDatabases: databases removed by hand or by
// an older image leave the record behind.
func TestStandbyDropsTheRecordOfFormerDatabases(t *testing.T) {
	for _, state := range []string{replica.HandoverFenced, replica.HandoverSuperseded, replica.HandoverConflict} {
		db := filepath.Join(t.TempDir(), "gateway.db")
		dbs := map[string]string{"gateway": db}
		writeEmpty(t, db)
		if err := replica.WriteHandover(db, state); err != nil {
			t.Fatal(err)
		}
		if role, err := prepareAutoRole(dbs); err != nil || role != rolePrimary {
			t.Fatalf("role = %q, %v; want primary", role, err)
		}
		if got, err := replica.ReadHandover(db); err != nil || got != state {
			t.Fatalf("a primary's record became %q, %v", got, err)
		}
		writeEmpty(t, db+replica.MarkerSuffix)
		if role, err := checkAutoRole(dbs); err != nil || role != roleStandby {
			t.Fatalf("checked role = %q, %v; want standby", role, err)
		}
		if got, _ := replica.ReadHandover(db); got != state {
			t.Fatal("-check changed the record")
		}
		if role, err := prepareAutoRole(dbs); err != nil || role != roleStandby {
			t.Fatalf("role = %q, %v; want standby", role, err)
		}
		if got, err := replica.ReadHandover(db); err != nil || got != "" {
			t.Fatalf("a standby kept the record %q, %v", got, err)
		}
	}
}

func TestCheckLeavesAnInterruptedDemotionAlone(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gateway.db")
	writeEmpty(t, db)
	if err := replica.WriteHandover(db, replica.HandoverDemoting); err != nil {
		t.Fatal(err)
	}
	if _, err := checkAutoRole(map[string]string{"gateway": db}); err == nil {
		t.Fatal("an unfinished demotion passed the check")
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatal("-check removed the database")
	}
}

// TestStandbyWithoutASourceLeavesTheVolumeEmpty: db-import refuses a volume
// with anything on it.
func TestStandbyWithoutASourceLeavesTheVolumeEmpty(t *testing.T) {
	url, stop := startTestPeer(t, func() replica.PeerStatus { return replica.PeerStatus{Role: replica.PeerRoleStandby} })
	defer stop()
	for name, peer := range map[string]string{"silent peer": "https://127.0.0.1:1", "peer is a standby too": url} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			runStandbyWithControlKeys(ctx, replicationOptions{
				Role: roleStandby, Auto: true, Seed: bytes.Repeat([]byte{7}, replica.SeedBytes), PeerURL: peer,
				PeerListen: freePort(t), StandbyListen: freePort(t), Interval: 200 * time.Millisecond,
			}, map[string]string{"gateway": filepath.Join(dir, "gateway.db")}, standbyControlKeys{Replication: "repl"})
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Fatalf("left on disk: %v, %v", left, err)
			}
		})
	}
}

// TestConflictNeedsForce: the peer served while this gateway was held, so no
// answer of the peer makes these databases current again.
func TestConflictNeedsForce(t *testing.T) {
	url, stop := startTestPeer(t, func() replica.PeerStatus { return replica.PeerStatus{Role: replica.PeerRoleStandby} })
	defer stop()
	p, _ := newTestPrimaryStart(t, url)
	if err := replica.WriteHandover(p.mainPath(), replica.HandoverConflict); err != nil {
		t.Fatal(err)
	}
	const unfence = "/admin/replication/unfence"
	if code, body := heldCall(t, p, http.MethodPost, unfence, "repl", `{}`); code != http.StatusConflict {
		t.Fatalf("unfence = %d %v, want 409", code, body)
	}
	if code, body := heldCall(t, p, http.MethodPost, unfence, "repl", `{"force":true}`); code != http.StatusOK {
		t.Fatalf("forced unfence = %d %v, want 200", code, body)
	}
}

// TestHeldWithoutARecord: a record that cannot be written changes nothing
// about not serving.
func TestHeldWithoutARecord(t *testing.T) {
	status := replica.PeerStatus{Role: replica.PeerRolePrimary}
	url, stop := startTestPeer(t, func() replica.PeerStatus { return status })
	defer stop()
	p, _ := newTestPrimaryStart(t, url)
	dir := filepath.Dir(p.mainPath())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if reason, err := p.evaluate(context.Background(), 1); err != nil || reason != replica.HandoverConflict {
		t.Fatalf("evaluate = %q, %v; want conflict", reason, err)
	}
}

// TestAutoFenceChecksThePeer: the checks a serving primary makes.
func TestAutoFenceChecksThePeer(t *testing.T) {
	status := replica.PeerStatus{Role: replica.PeerRoleStandby}
	url, stop := startTestPeer(t, func() replica.PeerStatus { return status })
	p, id := newTestPrimaryStart(t, url)
	var h router.ReplicationFenceHooks
	autoFenceHooks(&h, p.peer, p.mainPath(), "", func() replica.Identity { return id })
	ctx := context.Background()
	if err := errors.Join(h.CheckFence(ctx), h.CheckUnfence(ctx)); err != nil {
		t.Fatalf("standby peer: %v", err)
	}
	status = replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: map[string]string{"gateway": generationOf(id, 2)}}
	for name, check := range map[string]func(context.Context) error{"fence": h.CheckFence, "unfence": h.CheckUnfence} {
		if err := check(ctx); err == nil || errors.Is(err, router.ErrPeerUnclear) {
			t.Errorf("%s with a primary peer: %v", name, err)
		}
	}
	// A promotion was asked for, or this peer holds back itself: only an
	// operator can know.
	for _, r := range []string{replica.PeerRolePromoting, replica.PeerRoleHeld} {
		status = replica.PeerStatus{Role: r}
		if err := h.CheckFence(ctx); err == nil {
			t.Errorf("fence with a peer that is %s was accepted", r)
		}
		if err := h.CheckUnfence(ctx); !errors.Is(err, router.ErrPeerUnclear) {
			t.Errorf("unfence with a peer that is %s: %v, want ErrPeerUnclear", r, err)
		}
	}
	stop()
	for name, check := range map[string]func(context.Context) error{"fence": h.CheckFence, "unfence": h.CheckUnfence} {
		if err := check(ctx); !errors.Is(err, router.ErrPeerUnclear) {
			t.Errorf("%s with a silent peer: %v, want ErrPeerUnclear", name, err)
		}
	}
}

// TestForwardOnlyToAServingSuccessor: requests go to the peer only when it
// took over these databases and says that it serves.
func TestForwardOnlyToAServingSuccessor(t *testing.T) {
	var status replica.PeerStatus
	url, stop := startTestPeer(t, func() replica.PeerStatus { return status })
	p, id := newTestPrimaryStart(t, url)
	var h router.ReplicationFenceHooks
	autoFenceHooks(&h, p.peer, p.mainPath(), "", func() replica.Identity { return id })
	if got := h.Peer.ForwardURL.String(); got != url+"/peer/v1/forward" {
		t.Fatalf("forward URL = %s", got)
	}
	newer := map[string]string{"gateway": generationOf(id, 1)}
	for _, tc := range []struct {
		name string
		st   replica.PeerStatus
		want bool
	}{
		{"successor", replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: newer, Serving: true}, true},
		{"not serving yet", replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: newer}, false},
		{"fenced", replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: newer, Serving: true, Fenced: true}, false},
		{"same generation", replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: map[string]string{"gateway": id.String()}, Serving: true}, false},
		{"standby", replica.PeerStatus{Role: replica.PeerRoleStandby, Generations: newer, Serving: true}, false},
	} {
		status = tc.st
		if got := h.Peer.Serving(context.Background()); got != tc.want {
			t.Errorf("%s: serving = %t", tc.name, got)
		}
	}
	for _, tc := range []struct {
		st                replica.PeerStatus
		forwards, answers bool
	}{
		{replica.PeerStatus{Role: replica.PeerRoleStandby, Forwards: true, Answers: handoff.Contract}, true, true},
		{replica.PeerStatus{Role: replica.PeerRoleStandby, Forwards: true, Answers: "another version"}, true, false},
		{replica.PeerStatus{Role: replica.PeerRoleStandby, Forwards: true}, true, false},
		{replica.PeerStatus{Role: replica.PeerRoleStandby, Answers: handoff.Contract}, false, false},
		{replica.PeerStatus{Role: replica.PeerRoleHeld, Forwards: true, Answers: handoff.Contract}, false, false},
	} {
		status = tc.st
		if f, a := h.Peer.Ready(context.Background()); f != tc.forwards || a != tc.answers {
			t.Errorf("%+v: ready = %t, %t", tc.st, f, a)
		}
	}
	// It refuses forwarded requests in a way that a client may retry.
	req, _ := http.NewRequest(http.MethodPost, h.Peer.ForwardURL.String()+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set("X-Fat", strings.Repeat("a", 100<<10))
	resp, err := h.Peer.Transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), "replication_fenced") {
		t.Errorf("forward to a gateway that does not serve = %d %s", resp.StatusCode, body)
	}
	stop()
	if forwards, _ := h.Peer.Ready(context.Background()); forwards || h.Peer.Serving(context.Background()) {
		t.Error("a peer that is gone serves or is ready")
	}
}

// startTestPeer answers the peer manifest at a fixed state that the test may
// change, and returns options that reach it.
func startTestPeer(t *testing.T, status func() replica.PeerStatus) (url string, stop func()) {
	t.Helper()
	addr := freePort(t)
	o := replicationOptions{Seed: bytes.Repeat([]byte{7}, replica.SeedBytes), PeerListen: addr}
	stop, err := startStatusOnlyPeerServer(o, map[string]string{"gateway": "x"}, status)
	if err != nil {
		t.Fatal(err)
	}
	return "https://" + addr, stop
}

func newTestPrimaryStart(t *testing.T, peerURL string) (*primaryStart, replica.Identity) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "gateway.db")
	s, err := sqlite.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	id, _, err := replica.StartGeneration(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPrimaryStart(replicationOptions{
		Auto: true, Seed: bytes.Repeat([]byte{7}, replica.SeedBytes),
		PeerURL: peerURL, PeerListen: freePort(t), StandbyListen: freePort(t),
	}, map[string]string{"gateway": db}, standbyControlKeys{Replication: "repl", Read: "read"}, filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	return p, id
}

func generationOf(id replica.Identity, delta int) string {
	id.Generation = uint64(int(id.Generation) + delta)
	return id.String()
}

func TestPrimaryStartDecision(t *testing.T) {
	const foreign = "ffffffffffff/1"
	type tc struct {
		name   string
		record string
		peer   func(id replica.Identity) *replica.PeerStatus // nil: unreachable
		want   string                                        // reason, "" = serve
		after  string                                        // record afterwards
	}
	primary := func(delta int, fenced bool) func(replica.Identity) *replica.PeerStatus {
		return func(id replica.Identity) *replica.PeerStatus {
			return &replica.PeerStatus{Role: replica.PeerRolePrimary, Fenced: fenced, Generations: map[string]string{"gateway": generationOf(id, delta)}}
		}
	}
	role := func(r string) func(replica.Identity) *replica.PeerStatus {
		return func(replica.Identity) *replica.PeerStatus { return &replica.PeerStatus{Role: r} }
	}
	cases := []tc{
		{"standby peer", "", role(replica.PeerRoleStandby), "", ""},
		{"no answer, nothing recorded", "", nil, "", ""},
		{"just promoted, old primary fenced", "", primary(-1, true), "", ""},
		{"held peer", "", role(replica.PeerRoleHeld), "", ""},
		{"peer took over", "", primary(+2, false), replica.HandoverSuperseded, replica.HandoverSuperseded},
		{"peer took over and is fenced itself", "", primary(+2, true), replica.HandoverSuperseded, replica.HandoverSuperseded},
		{"old primary still serves", "", primary(-1, false), replica.HandoverConflict, replica.HandoverConflict},
		{"primary without the role field", "", func(id replica.Identity) *replica.PeerStatus {
			return &replica.PeerStatus{Generations: map[string]string{"gateway": generationOf(id, -1)}}
		}, replica.HandoverConflict, replica.HandoverConflict},
		{"another primary with other data", "", func(replica.Identity) *replica.PeerStatus {
			return &replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: map[string]string{"gateway": foreign}}
		}, replica.HandoverConflict, replica.HandoverConflict},
		{"fenced, no answer", replica.HandoverFenced, nil, replica.HandoverFenced, replica.HandoverFenced},
		{"fenced, peer still a standby", replica.HandoverFenced, role(replica.PeerRoleStandby), replica.HandoverFenced, replica.HandoverFenced},
		{"fenced, peer took over", replica.HandoverFenced, primary(+1, false), replica.HandoverSuperseded, replica.HandoverSuperseded},
		{"superseded is final", replica.HandoverSuperseded, role(replica.PeerRoleStandby), replica.HandoverSuperseded, replica.HandoverSuperseded},
		{"conflict, peer silent", replica.HandoverConflict, nil, replica.HandoverConflict, replica.HandoverConflict},
		{"conflict, peer held", replica.HandoverConflict, role(replica.PeerRoleHeld), replica.HandoverConflict, replica.HandoverConflict},
		{"conflict, peer now fenced", replica.HandoverConflict, primary(-1, true), replica.HandoverConflict, replica.HandoverConflict},
		{"conflict, peer now a standby", replica.HandoverConflict, role(replica.PeerRoleStandby), replica.HandoverConflict, replica.HandoverConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p, id := newTestPrimaryStart(t, "https://127.0.0.1:1")
			if c.peer != nil {
				st := *c.peer(id)
				url, stop := startTestPeer(t, func() replica.PeerStatus { return st })
				defer stop()
				p.peer.url = url
			}
			if c.record != "" {
				if err := replica.WriteHandover(p.mainPath(), c.record); err != nil {
					t.Fatal(err)
				}
			}
			got, err := p.evaluate(context.Background(), 1)
			if err != nil || got != c.want {
				t.Fatalf("evaluate = %q, %v; want %q", got, err, c.want)
			}
			if after, err := replica.ReadHandover(p.mainPath()); err != nil || after != c.after {
				t.Fatalf("record = %q, %v; want %q", after, err, c.after)
			}
		})
	}
}

func heldCall(t *testing.T, p *primaryStart, method, path, key, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	rr := httptest.NewRecorder()
	p.handler().ServeHTTP(rr, r)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func TestHeldPrimaryControls(t *testing.T) {
	status := replica.PeerStatus{Role: replica.PeerRoleStandby}
	url, stop := startTestPeer(t, func() replica.PeerStatus { return status })
	defer stop()
	p, id := newTestPrimaryStart(t, url)
	if err := replica.WriteHandover(p.mainPath(), replica.HandoverFenced); err != nil {
		t.Fatal(err)
	}
	if reason, err := p.evaluate(context.Background(), 1); err != nil || reason != replica.HandoverFenced {
		t.Fatalf("evaluate = %q, %v", reason, err)
	}
	for _, path := range []string{"/healthz", "/readyz", "/v1/models", "/v1/chat/completions"} {
		if code, _ := heldCall(t, p, http.MethodGet, path, "", ""); code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d, want 503", path, code)
		}
	}
	rr := httptest.NewRecorder()
	p.handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, router.FrontDoorPath, nil))
	if rr.Body.String() != router.FrontDoorClosed {
		t.Errorf("front door = %q, want closed", rr.Body.String())
	}
	if code, body := heldCall(t, p, http.MethodGet, "/admin/replication/status", "read", ""); code != 200 || body["role"] != "held" {
		t.Errorf("status = %d %v", code, body)
	}
	demote := `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"` + id.String() + `"}}`
	for _, path := range []string{"/admin/replication/unfence", "/admin/replication/demote-reset"} {
		if code, _ := heldCall(t, p, http.MethodPost, path, "read", demote); code != http.StatusUnauthorized {
			t.Errorf("%s with the read key = %d, want 401", path, code)
		}
	}
	// The peer is a standby: these are the only databases.
	if code, _ := heldCall(t, p, http.MethodPost, "/admin/replication/demote-reset", "repl", demote); code != http.StatusConflict {
		t.Fatalf("demote-reset without a primary peer = %d, want 409", code)
	}
	if _, err := os.Stat(p.mainPath()); err != nil {
		t.Fatal("the refused demote-reset removed the database")
	}
	// The peer serves: unfence is refused now.
	status = replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: map[string]string{"gateway": generationOf(id, 2)}}
	if code, _ := heldCall(t, p, http.MethodPost, "/admin/replication/unfence", "repl", ""); code != http.StatusConflict {
		t.Fatalf("unfence with a primary peer = %d, want 409", code)
	}
	wrong := strings.Replace(demote, id.String(), generationOf(id, 1), 1)
	if code, _ := heldCall(t, p, http.MethodPost, "/admin/replication/demote-reset", "repl", wrong); code != http.StatusConflict {
		t.Fatalf("demote-reset with another generation = %d, want 409", code)
	}
	// The peer serves an older generation: these may be the newest writes.
	status.Generations = map[string]string{"gateway": generationOf(id, -1)}
	if code, body := heldCall(t, p, http.MethodPost, "/admin/replication/demote-reset", "repl", demote); code != http.StatusConflict {
		t.Fatalf("demote-reset behind an older peer = %d %v, want 409", code, body)
	}
	status.Generations = map[string]string{"gateway": generationOf(id, 2)}
	if code, body := heldCall(t, p, http.MethodPost, "/admin/replication/demote-reset", "repl", demote); code != http.StatusOK {
		t.Fatalf("demote-reset = %d %v, want 200", code, body)
	}
	if outcome := <-p.done; outcome != startExit {
		t.Fatalf("outcome = %d, want exit", outcome)
	}
	if role, err := prepareAutoRole(p.dbs); err != nil || role != roleStandby {
		t.Fatalf("next role = %q, %v; want standby", role, err)
	}
}

func TestHeldPrimaryUnfenceServes(t *testing.T) {
	p, _ := newTestPrimaryStart(t, "https://127.0.0.1:1")
	if err := replica.WriteHandover(p.mainPath(), replica.HandoverFenced); err != nil {
		t.Fatal(err)
	}
	type result struct {
		outcome int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		o, err := p.run(context.Background())
		done <- result{o, err}
	}()
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	refused := false
	for {
		body := ""
		if refused {
			body = `{"force":true}`
		}
		req, _ := http.NewRequest(http.MethodPost, "http://"+p.repl.StandbyListen+"/admin/replication/unfence", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer repl")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
			// Nobody answers for the peer, which may be starting to serve.
			refused = refused || resp.StatusCode == http.StatusConflict
		}
		if time.Now().After(deadline) {
			t.Fatalf("unfence never succeeded: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case r := <-done:
		if r.err != nil || r.outcome != startServe {
			t.Fatalf("run = %+v, want serve", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after unfence")
	}
	if !refused {
		t.Fatal("unfence did not ask about the unreachable peer")
	}
	if state, err := replica.ReadHandover(p.mainPath()); err != nil || state != "" {
		t.Fatalf("record after unfence = %q, %v", state, err)
	}
}

// TestAutoStandbyEndsWhenPromoted: the standby loop returns at once, with its
// listeners closed, so the same process can go on as the primary.
func TestAutoStandbyEndsWhenPromoted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	primaryDB, standbyDB := filepath.Join(dir, "p.db"), filepath.Join(dir, "s.db")
	s, err := sqlite.Open(ctx, primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seed := bytes.Repeat([]byte{7}, replica.SeedBytes)
	primary := replicationOptions{Role: rolePrimary, Seed: seed, PeerListen: freePort(t)}
	src, err := startSource("gateway", primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	src.SetFenced(true)
	srv, err := startPeerServerWithStatus(primary, map[string]*replica.Source{"gateway": src}, func() replica.PeerStatus {
		return replica.PeerStatus{Role: replica.PeerRolePrimary, Fenced: true, Generations: map[string]string{"gateway": src.Identity().String()}}
	}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	o := replicationOptions{
		Role: roleStandby, Auto: true, Seed: seed, PeerURL: "https://" + primary.PeerListen,
		PeerListen: freePort(t), StandbyListen: freePort(t), Interval: time.Hour,
	}
	dbs := map[string]string{"gateway": standbyDB}
	done := make(chan int, 1)
	go func() {
		done <- runStandbyWithControlKeys(ctx, o, dbs, standbyControlKeys{Replication: "repl"})
	}()
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(30 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodPost, "http://"+o.StandbyListen+"/admin/replication/promote", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer repl")
		resp, err := client.Do(req)
		if err == nil {
			var body standbyPromoteResponse
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && body.Promoted {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("promote never succeeded: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	select {
	case code := <-done:
		if code != exitStandbyPromoted {
			t.Fatalf("standby returned %d, want exitStandbyPromoted", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the promoted standby did not end")
	}
	if role, err := detectDiskRole(dbs); err != nil || role != rolePrimary {
		t.Fatalf("role on disk = %q, %v; want primary", role, err)
	}
	p, err := newPrimaryStart(o, dbs, standbyControlKeys{Replication: "repl"}, filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if outcome, err := p.run(ctx); err != nil || outcome != startServe {
		t.Fatalf("start after promotion = %d, %v; want serve", outcome, err)
	}
}

// TestHalfPromotedStandbyResumes: after a restart in the middle of a
// promotion, the promoted database is not followed and the retry finishes.
func TestHalfPromotedStandbyResumes(t *testing.T) {
	dir := t.TempDir()
	dbs := map[string]string{"gateway": filepath.Join(dir, "gateway.db"), "seller": filepath.Join(dir, "seller.db")}
	for name, p := range dbs {
		s, err := sqlite.Open(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if _, _, err := replica.StartGeneration(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		if name == "seller" {
			if err := os.Rename(p+replica.IdentitySuffix, p+replica.MarkerSuffix); err != nil {
				t.Fatal(err)
			}
		}
	}
	if role, err := detectDiskRole(dbs); err != nil || role != roleStandby {
		t.Fatalf("role = %q, %v", role, err)
	}
	ctrl := newStandbyController(replicationOptions{Role: roleStandby, Auto: true, PeerURL: "https://127.0.0.1:1"}, dbs, "op", newStandbyStatus(sortedMapKeys(dbs), false, "test"))
	if err := ctrl.resumePartialPromote(); err != nil {
		t.Fatal(err)
	}
	if !ctrl.halted.Load() {
		t.Fatal("a half promoted standby keeps following")
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", strings.NewReader(`{"sync_final":false}`))
	r.Header.Set("Authorization", "Bearer op")
	rr := httptest.NewRecorder()
	ctrl.handler().ServeHTTP(rr, r)
	if rr.Code != http.StatusOK {
		t.Fatalf("retry = %d (%s)", rr.Code, rr.Body.String())
	}
	select {
	case <-ctrl.promotedCh:
	default:
		t.Fatal("promotedCh is open after a completed promotion")
	}
	if role, err := detectDiskRole(dbs); err != nil || role != rolePrimary {
		t.Fatalf("role after the retry = %q, %v", role, err)
	}
}
