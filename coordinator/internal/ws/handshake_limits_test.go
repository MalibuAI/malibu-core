package ws_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/providerevents"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
)

// dialSilent opens a provider socket from ip and sends nothing.
func dialSilent(t *testing.T, url, ip string) net.Conn {
	t.Helper()
	c, _ := overflowDial(t, url, "", ip, nil)
	return c
}

// waitClosed reads until the server closes c and returns the elapsed time and
// the close reason (empty when the socket ended without a close frame).
func waitClosed(t *testing.T, c net.Conn, limit time.Duration) (time.Duration, string) {
	t.Helper()
	start := time.Now()
	_ = c.SetReadDeadline(start.Add(limit))
	for {
		frame, err := gobwas.ReadFrame(c)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("connection still open after %v", limit)
			}
			return time.Since(start), ""
		}
		if frame.Header.OpCode == gobwas.OpClose {
			_, reason := gobwas.ParseCloseFrameData(frame.Payload)
			return time.Since(start), reason
		}
	}
}

// Addresses in one IPv6 /64 share the per-source handshake cap (SPEC-002
// R-7.9.6d); another /64 has its own.
func TestProviderHandshakeCapSharedWithinIPv6Slash64(t *testing.T) {
	h := newProviderHarness(t, func(cfg *config.Config) {
		cfg.WS.MaxUnauthenticatedConnPerIP = 2
		cfg.Providers = nil
	})
	t.Cleanup(h.HTTP.Close)
	url := wsURL(h.HTTP.URL)
	dialSilent(t, url, "2001:db8:0:1::1")
	dialSilent(t, url, "2001:db8:0:1:ffff::2")
	eventually(t, func() bool { return h.Provider.UnauthenticatedPerIPSnapshot() == 2 })

	_, res := overflowDial(t, url, "", "2001:db8:0:1::3", validHello("p-same"))
	if res.code != providerws.ClosePoolFull || res.reason != "too_many_unauthenticated_connections_per_ip" {
		t.Fatalf("third address of the /64: got %+v, want per-source close", res)
	}
	if _, res = overflowDial(t, url, "", "2001:db8:0:2::1", validHello("p-other")); res.reason == "too_many_unauthenticated_connections_per_ip" {
		t.Fatalf("address of another /64: got %+v", res)
	}
}

// The total client time covers both handshake messages: neither the first
// message nor control frames extend it, and it ends with 4429.
func TestProviderHandshakeTotalTimeIsNotExtended(t *testing.T) {
	h := newProviderHarness(t, func(cfg *config.Config) {
		cfg.WS.HandshakeTimeoutS = 20
		cfg.WS.HandshakeTotalTimeoutS = 3
	})
	t.Cleanup(h.HTTP.Close)
	start := time.Now()
	c := dialSilent(t, wsURL(h.HTTP.URL), "203.0.113.9")
	time.Sleep(time.Second)
	if err := wsutil.WriteClientText(c, mustJSON(validAuthInitialWithFreshKey(t, "m4-provider"))); err != nil {
		t.Fatalf("write auth_request: %v", err)
	}
	if challenge := readAuthChallenge(t, c); challenge.AuthAttemptID == "" {
		t.Fatal("no auth_challenge")
	}
	if held := h.Provider.HandshakeSlotsHeldForTest(); held != 1 {
		t.Fatalf("slots held during the handshake = %d, want 1", held)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
				_ = wsutil.WriteClientMessage(c, gobwas.OpPing, nil)
			}
		}
	}()
	code, reason := waitCloseFrame(t, c, 15*time.Second)
	if code != providerws.ClosePoolFull || reason != "handshake_timeout" {
		t.Fatalf("close = %d %q, want %d handshake_timeout", code, reason, providerws.ClosePoolFull)
	}
	// The per-message timeout alone would end 20 s after the first message.
	if elapsed := time.Since(start); elapsed < 2500*time.Millisecond {
		t.Fatalf("handshake ended after %v, want about 3 s", elapsed)
	}
	eventually(t, func() bool {
		return h.Provider.HandshakeSlotsHeldForTest() == 0 && h.Provider.UnauthenticatedPerIPSnapshot() == 0
	})
}

// waitCloseFrame reads until the server's close frame.
func waitCloseFrame(t *testing.T, c net.Conn, limit time.Duration) (gobwas.StatusCode, string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(limit))
	for {
		frame, err := gobwas.ReadFrame(c)
		if err != nil {
			t.Fatalf("read close frame: %v", err)
		}
		if frame.Header.OpCode == gobwas.OpClose {
			return gobwas.ParseCloseFrameData(frame.Payload)
		}
	}
}

// slowStore delays the bearer check and the admission identity lookup.
type slowStore struct {
	*auth.Store
	bearer    func(context.Context)
	admission func()
}

func (s slowStore) ValidateAndMarkTokenUsed(ctx context.Context, token string) (string, bool, error) {
	s.bearer(ctx)
	return s.Store.ValidateAndMarkTokenUsed(ctx, token)
}

func (s slowStore) AdmissionIdentityExists(ctx context.Context, providerID string) (bool, error) {
	s.admission()
	return s.Store.AdmissionIdentityExists(ctx, providerID)
}

// Time the coordinator spends on the bearer check and on admission does not
// count against the client's handshake time.
func TestProviderHandshakeCoordinatorTimeIsNotCharged(t *testing.T) {
	const delay = 1600 * time.Millisecond
	store := openRevokedIdentityStore(t)
	_, token, err := store.IssueToken(context.Background(), "slow-admission", "host")
	if err != nil {
		t.Fatal(err)
	}
	h := newProviderHarnessWithServerOptions(t, slowStore{
		Store:     store,
		bearer:    func(context.Context) { time.Sleep(delay) },
		admission: func() { time.Sleep(delay) },
	}, nil, func(cfg *config.Config) {
		liveBootstrapPosture(cfg)
		cfg.WS.HandshakeTimeoutS = 2
		cfg.WS.HandshakeTotalTimeoutS = 2
	})
	t.Cleanup(h.HTTP.Close)
	start := time.Now()
	conn, got := sendFirstMessage(t, h.HTTP.URL, token, validAuthInitialWithFreshKey(t, "slow-admission"), 1)
	if got.closed || len(got.texts) != 1 {
		t.Fatalf("outcome = %+v, want auth_challenge", got)
	}
	if elapsed := time.Since(start); elapsed < 2*delay {
		t.Fatalf("challenge after %v; the test needs coordinator time above the 2 s total", elapsed)
	}
	var challenge providerws.AuthChallenge
	if err := json.Unmarshal(got.texts[0], &challenge); err != nil {
		t.Fatal(err)
	}
	writeAuthProof(t, conn, challenge, "slow-admission", nil)
	if response := readAuthResponse(t, conn); response.Status != "accepted" {
		t.Fatalf("auth_response = %+v", response)
	}
}

// The wall-clock limit ends a handshake that is stuck in the bearer check:
// the lookup is cancelled, the socket closed and every slot released.
func TestProviderHandshakeWallClockLimitCoversBearerCheck(t *testing.T) {
	store := openRevokedIdentityStore(t)
	events := &credentialRequiredEventStore{}
	unblock := make(chan struct{})
	cancelled := make(chan struct{})
	h := newProviderHarnessWithServerOptions(t, slowStore{
		Store: store,
		bearer: func(ctx context.Context) {
			<-ctx.Done()
			close(cancelled)
			// A store that does not stop at once must not keep the slot.
			<-unblock
		},
		admission: func() {},
	}, []providerws.Option{
		providerws.WithHandshakeAllowanceForTest(500 * time.Millisecond),
		providerws.WithConnectionEventStore(events),
	}, func(cfg *config.Config) {
		liveBootstrapPosture(cfg)
		cfg.WS.HandshakeTotalTimeoutS = 1
	})
	t.Cleanup(h.HTTP.Close)
	c, _ := overflowDial(t, wsURL(h.HTTP.URL), junkProviderToken(), "203.0.113.9", nil)
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 1 })
	if _, reason := waitClosed(t, c, 10*time.Second); reason != "" {
		t.Fatalf("close reason = %q, want the socket to end without one", reason)
	}
	<-cancelled
	eventually(t, func() bool {
		return h.Provider.HandshakeSlotsHeldForTest() == 0 && h.Provider.UnauthenticatedPerIPSnapshot() == 0
	})
	close(unblock)
	requireOneTimeoutEvent(t, events)
}

// requireOneTimeoutEvent waits for the connection's close event and checks
// that it is the handshake timeout and the only one.
func requireOneTimeoutEvent(t *testing.T, events *credentialRequiredEventStore) {
	t.Helper()
	eventually(t, func() bool { recorded, _ := events.snapshot(); return len(recorded) > 0 })
	time.Sleep(100 * time.Millisecond)
	recorded, _ := events.snapshot()
	if len(recorded) != 1 || recorded[0].CloseCode != int(providerws.ClosePoolFull) || recorded[0].FailureReason != providerevents.ReasonPoolFull {
		t.Fatalf("events = %+v, want one handshake timeout", recorded)
	}
}

// slowRecoveryStore holds the codeless bootstrap lookup until it is cancelled.
type slowRecoveryStore struct{ *auth.Store }

func (s slowRecoveryStore) CheckBootstrapRecovery(ctx context.Context, providerID string, key []byte) error {
	<-ctx.Done()
	return s.Store.CheckBootstrapRecovery(ctx, providerID, key)
}

// The wall-clock limit during work on the first message is recorded once, as
// a timeout and not as a refusal of the credential.
func TestProviderHandshakeWallClockLimitDuringAdmission(t *testing.T) {
	for _, stage := range []string{"recovery_lookup", "before_challenge"} {
		t.Run(stage, func(t *testing.T) {
			store := openRevokedIdentityStore(t)
			events := &credentialRequiredEventStore{}
			var validator providerws.TokenValidator = slowRecoveryStore{store}
			token, msg := "", credentialBootstrapInitial(t, "mp-000000000000000000000000000000f1", make([]byte, 32))
			if stage == "before_challenge" {
				var err error
				if _, token, err = store.IssueToken(context.Background(), "slow-admission", "host"); err != nil {
					t.Fatal(err)
				}
				msg = validAuthInitialWithFreshKey(t, "slow-admission")
				validator = slowStore{Store: store, bearer: func(context.Context) {}, admission: func() { time.Sleep(2500 * time.Millisecond) }}
			}
			h := newProviderHarnessWithServerOptions(t, validator, []providerws.Option{
				providerws.WithReferralPolicy(revokedIdentityPolicy()),
				providerws.WithHandshakeAllowanceForTest(500 * time.Millisecond),
				providerws.WithConnectionEventStore(events),
			}, func(cfg *config.Config) {
				liveBootstrapPosture(cfg)
				cfg.WS.HandshakeTotalTimeoutS = 1
			})
			t.Cleanup(h.HTTP.Close)
			c, _ := overflowDial(t, wsURL(h.HTTP.URL), token, "203.0.113.9", nil)
			if err := wsutil.WriteClientText(c, mustJSON(msg)); err != nil {
				t.Fatal(err)
			}
			if _, reason := waitClosed(t, c, 10*time.Second); reason != "" {
				t.Fatalf("close reason = %q, want the socket to end without one", reason)
			}
			eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 0 })
			eventuallyWithin(t, 5*time.Second, func() bool { recorded, _ := events.snapshot(); return len(recorded) > 0 })
			requireOneTimeoutEvent(t, events)
		})
	}
}

// slowEstablishedStore holds the overflow lookup until it is cancelled.
type slowEstablishedStore struct{ *auth.Store }

func (s slowEstablishedStore) EstablishedProviderToken(ctx context.Context, _ string, _ time.Time) (string, bool, error) {
	<-ctx.Done()
	return "", false, ctx.Err()
}

// A connection that ran out of time in the overflow lookup takes no slot from
// a waiting one.
func TestProviderExpiredHandshakeReassignsNothing(t *testing.T) {
	events := &credentialRequiredEventStore{}
	h := newProviderHarnessWithServerOptions(t, slowEstablishedStore{openRevokedIdentityStore(t)}, []providerws.Option{
		providerws.WithHandshakeFirstMessageGraceForTest(0),
		providerws.WithHandshakeAllowanceForTest(0),
		providerws.WithConnectionEventStore(events),
	}, func(cfg *config.Config) {
		liveBootstrapPosture(cfg)
		cfg.WS.MaxUnauthenticatedConn = 1
		cfg.WS.HandshakeTimeoutS = 3
		cfg.WS.HandshakeTotalTimeoutS = 3
	})
	t.Cleanup(h.HTTP.Close)
	url := wsURL(h.HTTP.URL)
	late, _ := overflowDial(t, url, "", "203.0.113.1", nil)
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 1 })
	expiring, _ := overflowDial(t, url, junkProviderToken(), "203.0.113.2", nil)
	// Replace the holder half-way, so that the new one is still waiting when
	// the limit of the other connection passes.
	time.Sleep(1500 * time.Millisecond)
	_ = late.Close()
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 0 })
	waiting := dialSilent(t, url, "203.0.113.3")
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 1 })
	waitClosed(t, expiring, 10*time.Second)
	time.Sleep(300 * time.Millisecond)
	if held := h.Provider.HandshakeSlotsHeldForTest(); held != 1 {
		t.Fatalf("slots held = %d, want 1", held)
	}
	if err := wsutil.WriteClientText(waiting, mustJSON(validHello("p"))); err != nil {
		t.Fatal(err)
	}
	if code, reason := waitCloseFrame(t, waiting, 5*time.Second); code != providerws.CloseInvalidToken || reason != "provider_token_required" {
		t.Fatalf("waiting connection closed with %d %q, want its first message answered", code, reason)
	}
}

// A refused bearer token gives back its slot and its place under the cap.
func TestProviderHandshakeSlotReleasedAfterFailedBearerCheck(t *testing.T) {
	h := newProviderHarnessWithServerOptions(t, openRevokedIdentityStore(t), nil, func(cfg *config.Config) {
		liveBootstrapPosture(cfg)
		cfg.WS.MaxUnauthenticatedConn = 1
		cfg.WS.MaxUnauthenticatedConnPerIP = 1
	})
	t.Cleanup(h.HTTP.Close)
	for i := 0; i < 3; i++ {
		_, res := overflowDial(t, wsURL(h.HTTP.URL), junkProviderToken(), "203.0.113.9", validHello("p"))
		if res.code != providerws.CloseInvalidToken || res.reason != "invalid_token" {
			t.Fatalf("attempt %d: got %+v, want invalid_token", i, res)
		}
		if held, perIP := h.Provider.HandshakeSlotsHeldForTest(), h.Provider.UnauthenticatedPerIPSnapshot(); held != 0 || perIP != 0 {
			t.Fatalf("attempt %d: slots held = %d, per source = %d, want 0 and 0", i, held, perIP)
		}
	}
}

// A connection with a validated token keeps its slot while it is silent; a
// tokenless one does not.
func TestProviderValidatedConnectionKeepsItsSlot(t *testing.T) {
	store := openRevokedIdentityStore(t)
	policy := revokedIdentityPolicy()
	code := seedRevokedIdentityReferral(t, store, policy, "seedkeep")
	h := newProviderHarnessWithServerOptions(t, store, []providerws.Option{
		providerws.WithReferralPolicy(policy),
		providerws.WithHandshakeFirstMessageGraceForTest(50 * time.Millisecond),
	}, func(cfg *config.Config) {
		liveBootstrapPosture(cfg)
		cfg.WS.MaxUnauthenticatedConn = 2
	})
	t.Cleanup(h.HTTP.Close)
	url := wsURL(h.HTTP.URL)
	tokens := make([]net.Conn, 2)
	for i := range tokens {
		_, token, err := store.IssueToken(context.Background(), fmt.Sprintf("holder-%d", i), "host")
		if err != nil {
			t.Fatal(err)
		}
		tokens[i], _ = overflowDial(t, url, token, fmt.Sprintf("203.0.113.%d", i+1), nil)
	}
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 2 })
	time.Sleep(200 * time.Millisecond)
	msg := validHello("newcomer")
	msg["referral_code"] = code
	if _, res := overflowDial(t, url, "", "198.51.100.1", msg); res.ack || res.reason != "too_many_unauthenticated_connections" {
		t.Fatalf("got %+v, want pool-full close", res)
	}
	_ = tokens[0].Close()
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 1 })
	silent := dialSilent(t, url, "203.0.113.3")
	eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 2 })
	time.Sleep(200 * time.Millisecond)
	if _, res := overflowDial(t, url, "", "198.51.100.1", msg); !res.ack {
		t.Fatalf("got %+v, want hello_ack", res)
	}
	waitClosed(t, silent, 5*time.Second)
}

// At the per-source cap a new connection takes the place of the source's
// longest-silent tokenless one, once that one is past the grace.
func TestProviderPerSourceCapReplacesSilentConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grace  time.Duration
		served bool
	}{
		{name: "past_grace", grace: 50 * time.Millisecond, served: true},
		{name: "before_grace", grace: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProviderHarnessWithServerOptions(t, nil, []providerws.Option{
				providerws.WithHandshakeFirstMessageGraceForTest(tc.grace),
			}, func(cfg *config.Config) {
				cfg.WS.MaxUnauthenticatedConnPerIP = 2
				cfg.Providers = nil
			})
			t.Cleanup(h.HTTP.Close)
			url := wsURL(h.HTTP.URL)
			first := dialSilent(t, url, "203.0.113.9")
			eventually(t, func() bool { return h.Provider.UnauthenticatedPerIPSnapshot() == 1 })
			dialSilent(t, url, "203.0.113.9")
			eventually(t, func() bool { return h.Provider.UnauthenticatedPerIPSnapshot() == 2 })
			time.Sleep(200 * time.Millisecond)
			_, res := overflowDial(t, url, "", "203.0.113.9", validHello("p-same"))
			if !tc.served {
				if res.reason != "too_many_unauthenticated_connections_per_ip" {
					t.Fatalf("got %+v, want per-source close", res)
				}
				return
			}
			if !res.ack {
				t.Fatalf("got %+v, want hello_ack", res)
			}
			waitClosed(t, first, 5*time.Second)
			eventually(t, func() bool {
				return h.Provider.UnauthenticatedPerIPSnapshot() == 1 && h.Provider.HandshakeSlotsHeldForTest() == 1
			})
		})
	}
}

// An established provider uses the overflow pool before any slot is
// reassigned; inside the re-dial interval it goes on to reassignment.
func TestProviderOverflowThenReassignment(t *testing.T) {
	o := newOverflowHarness(t, providerws.WithHandshakeFirstMessageGraceForTest(50*time.Millisecond))
	o.fillUnauthPool(t)
	time.Sleep(200 * time.Millisecond)
	if _, res := overflowDial(t, o.url, o.token, "198.51.100.10", validHello("good-provider")); !res.ack {
		t.Fatalf("first dial: got %+v, want hello_ack", res)
	}
	if held := o.h.Provider.HandshakeSlotsHeldForTest(); held != overflowGlobalSlots {
		t.Fatalf("shared slots held after an overflow admission = %d, want %d", held, overflowGlobalSlots)
	}
	if _, res := overflowDial(t, o.url, o.token, "198.51.100.11", validHello("good-provider")); !res.ack {
		t.Fatalf("re-dial inside 30 s: got %+v, want hello_ack", res)
	}
	eventually(t, func() bool { return o.h.Provider.HandshakeSlotsHeldForTest() == overflowGlobalSlots-1 })
}

// An admitted session is not bound by the handshake deadline and holds no
// handshake slot.
func TestProviderSessionOutlivesHandshakeDeadline(t *testing.T) {
	h := newProviderHarnessWithServerOptions(t, nil, []providerws.Option{
		providerws.WithHandshakeAllowanceForTest(time.Millisecond),
	}, func(cfg *config.Config) {
		cfg.WS.HandshakeTimeoutS = 2
		cfg.WS.HandshakeTotalTimeoutS = 2
	})
	t.Cleanup(h.HTTP.Close)
	for _, v2 := range []bool{false, true} {
		conn, _, _, err := gobwas.Dial(context.Background(), wsURL(h.HTTP.URL))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if v2 {
			_ = wsutil.WriteClientText(conn, mustJSON(validAuthInitialWithFreshKey(t, "m4-provider")))
			challenge := readAuthChallenge(t, conn)
			writeAuthProof(t, conn, challenge, "m4-provider", nil)
			if got := readAuthResponse(t, conn); got.Status != "accepted" {
				t.Fatalf("auth_response = %+v", got)
			}
		} else {
			_ = wsutil.WriteClientText(conn, mustJSON(validHello("m4-provider")))
			if _, _, err := wsutil.ReadServerData(conn); err != nil {
				t.Fatalf("read hello_ack: %v", err)
			}
		}
		if held := h.Provider.HandshakeSlotsHeldForTest(); held != 0 {
			t.Fatalf("v2=%v: slots held after admission = %d, want 0", v2, held)
		}
		time.Sleep(3500 * time.Millisecond)
		if p, ok := h.Registry.Resolve("m4-provider", ""); !ok || p.State == pool.StateUnavailable {
			t.Fatalf("v2=%v: admitted session ended with the handshake deadline", v2)
		}
		if err := wsutil.WriteClientMessage(conn, gobwas.OpPing, []byte("x")); err != nil {
			t.Fatalf("v2=%v: ping after the handshake deadline: %v", v2, err)
		}
	}
}

// With every shared slot held by silent connections, a new connection that
// presents a referral code or the credential-bootstrap exchange is served
// once a silent one has passed the grace. Before the grace it is refused.
func TestProviderNewSessionServedWhenSlotsHeldBySilentConnections(t *testing.T) {
	const slots = 4
	for _, tc := range []struct {
		name      string
		grace     time.Duration
		bootstrap bool
		served    bool
	}{
		{name: "referral_code_past_grace", grace: 50 * time.Millisecond, served: true},
		{name: "credential_bootstrap_past_grace", grace: 50 * time.Millisecond, bootstrap: true, served: true},
		{name: "before_grace", grace: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openRevokedIdentityStore(t)
			policy := revokedIdentityPolicy()
			code := seedRevokedIdentityReferral(t, store, policy, "seedslots")
			h := newProviderHarnessWithServerOptions(t, store, []providerws.Option{
				providerws.WithReferralPolicy(policy),
				providerws.WithHandshakeFirstMessageGraceForTest(tc.grace),
			}, func(cfg *config.Config) {
				liveBootstrapPosture(cfg)
				cfg.WS.MaxUnauthenticatedConn = slots
			})
			t.Cleanup(h.HTTP.Close)
			url := wsURL(h.HTTP.URL)
			silent := make([]net.Conn, slots)
			for i := range silent {
				silent[i] = dialSilent(t, url, fmt.Sprintf("203.0.113.%d", i+1))
				want := i + 1
				eventually(t, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == want })
			}
			time.Sleep(150 * time.Millisecond)

			msg, wantType := validHello("referral-provider"), "hello_ack"
			if tc.bootstrap {
				msg, wantType = credentialBootstrapInitial(t, "mp-000000000000000000000000000000d1", make([]byte, 32)), "auth_challenge"
			}
			msg["referral_code"] = code
			if !tc.served {
				_, res := overflowDial(t, url, "", "198.51.100.1", msg)
				if res.ack || res.code != providerws.ClosePoolFull || res.reason != "too_many_unauthenticated_connections" {
					t.Fatalf("got %+v, want pool-full close", res)
				}
				return
			}
			_, got := sendFirstMessage(t, h.HTTP.URL, "", msg, 1)
			var first struct {
				Type string `json:"type"`
			}
			if len(got.texts) == 1 {
				_ = json.Unmarshal(got.texts[0], &first)
			}
			if got.closed || first.Type != wantType {
				t.Fatalf("outcome = %+v, want %s", got, wantType)
			}
			if held := h.Provider.HandshakeSlotsHeldForTest(); held > slots {
				t.Fatalf("slots held = %d, limit %d", held, slots)
			}
			if _, reason := waitClosed(t, silent[0], 5*time.Second); reason != "" && reason != "too_many_unauthenticated_connections" {
				t.Fatalf("replaced connection close reason = %q", reason)
			}
		})
	}
}

// A connection that has sent its first message keeps its slot: the pool stays
// at its limit until the overall deadline ends that handshake.
func TestProviderHandshakePastFirstMessageKeepsItsSlot(t *testing.T) {
	const slots = 2
	h := newProviderHarnessWithServerOptions(t, nil, []providerws.Option{
		providerws.WithHandshakeFirstMessageGraceForTest(0),
	}, func(cfg *config.Config) {
		cfg.WS.MaxUnauthenticatedConn = slots
		cfg.WS.HandshakeTotalTimeoutS = 3
	})
	t.Cleanup(h.HTTP.Close)
	url := wsURL(h.HTTP.URL)
	for i := 0; i < slots; i++ {
		c, _, _, err := gobwas.Dialer{Header: gobwas.HandshakeHeaderHTTP(http.Header{"X-Real-IP": []string{fmt.Sprintf("203.0.113.%d", i+1)}})}.Dial(context.Background(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := wsutil.WriteClientText(c, mustJSON(validAuthInitialWithFreshKey(t, "m4-provider"))); err != nil {
			t.Fatal(err)
		}
		readAuthChallenge(t, c)
	}
	_, res := overflowDial(t, url, "", "198.51.100.1", validHello("m4-provider"))
	if res.ack || res.code != providerws.ClosePoolFull {
		t.Fatalf("new connection while all handshakes are past the first message: got %+v, want pool-full close", res)
	}
	eventuallyWithin(t, 6*time.Second, func() bool { return h.Provider.HandshakeSlotsHeldForTest() == 0 })
	if _, res = overflowDial(t, url, "", "198.51.100.1", validHello("m4-provider")); !res.ack {
		t.Fatalf("after the overall deadline: got %+v, want hello_ack", res)
	}
}
