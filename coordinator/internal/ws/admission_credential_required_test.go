package ws_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/providerevents"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
)

// SPEC-003 FR-C9.8: with auth.require_provider_tokens and
// auth.require_credential_for_admission both true, a provider session is
// admitted only with a validated provider token; the v2 credential-bootstrap
// exchange is the only tokenless exchange served.

const credentialRequiredCatalogModel = "mlx-community/Llama-3.2-3B-Instruct-4bit"

// credentialRequiredEventStore records connection events and last-known
// writes in memory.
type credentialRequiredEventStore struct {
	mu        sync.Mutex
	events    []providerevents.Event
	lastKnown []providerevents.LastKnown
}

func (s *credentialRequiredEventStore) Record(_ context.Context, event providerevents.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *credentialRequiredEventStore) UpsertLastKnown(_ context.Context, snap providerevents.LastKnown) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastKnown = append(s.lastKnown, snap)
	return nil
}

func (s *credentialRequiredEventStore) GetLastKnown(context.Context, string) (providerevents.LastKnown, bool, error) {
	return providerevents.LastKnown{}, false, nil
}

func (s *credentialRequiredEventStore) ListLastKnown(context.Context, int, string, string) ([]providerevents.LastKnown, error) {
	return nil, nil
}

func (s *credentialRequiredEventStore) ListEvents(context.Context, string, int) ([]providerevents.Event, error) {
	return nil, nil
}

func (s *credentialRequiredEventStore) LatestEventProvider(context.Context, string) (providerevents.Event, bool, error) {
	return providerevents.Event{}, false, nil
}

func (s *credentialRequiredEventStore) ReconcileBounds(context.Context) error { return nil }

func (s *credentialRequiredEventStore) snapshot() ([]providerevents.Event, []providerevents.LastKnown) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]providerevents.Event(nil), s.events...), append([]providerevents.LastKnown(nil), s.lastKnown...)
}

type credentialRequiredHarness struct {
	providerHarness
	store   *auth.Store
	events  *credentialRequiredEventStore
	catalog *autotune.Catalog
}

// newCredentialRequiredHarness builds a token-required server that allows
// the tokenless upgrade. helloGate turns on the autotune hello gate with no
// verified evidence, the posture in which a session is admitted sandboxed.
func newCredentialRequiredHarness(t *testing.T, helloGate bool, mutate func(*config.Config), extra ...providerws.Option) credentialRequiredHarness {
	t.Helper()
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatalf("open auth store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	events := &credentialRequiredEventStore{}
	out := credentialRequiredHarness{store: store, events: events}
	opts := []providerws.Option{providerws.WithConnectionEventStore(events)}
	opts = append(opts, extra...)
	if helloGate {
		out.catalog = mustAutotuneCatalog(t)
		opts = append(opts, providerws.WithAutotuneHelloGate(out.catalog, stubAutotuneEvidence{ok: false}))
	}
	out.providerHarness = newProviderHarnessWithServerOptions(t, store, opts, func(cfg *config.Config) {
		cfg.Providers = nil
		cfg.Auth.RequireProviderTokens = true
		cfg.Auth.AllowTokenlessProvisionalBootstrap = true
		cfg.Admission.ProvisionalAdmissionRatePerSourcePerHour = 0
		if helloGate {
			cfg.ProofOfWeights.RequireAutotuneHelloGate = true
			cfg.ProofOfWeights.AutotuneEvidenceTTLDays = 30
		}
		if mutate != nil {
			mutate(cfg)
		}
	})
	t.Cleanup(out.HTTP.Close)
	return out
}

// firstMessageOutcome is what the server answered to one first message: the
// text frames it sent, then the close frame if it closed.
type firstMessageOutcome struct {
	texts       [][]byte
	closed      bool
	closeCode   gobwas.StatusCode
	closeReason string
}

// sendFirstMessage dials (with a bearer when token != ""), writes msg and
// reads up to maxTexts text frames or until the server closes.
func sendFirstMessage(t *testing.T, serverURL, token string, msg map[string]any, maxTexts int) (net.Conn, firstMessageOutcome) {
	t.Helper()
	dialer := gobwas.Dialer{}
	if token != "" {
		dialer = bearerDialer(token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, br, _, err := dialer.Dial(ctx, wsURL(serverURL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var src io.Reader = conn
	if br != nil {
		src = br
	}
	if err := wsutil.WriteClientText(conn, mustJSON(msg)); err != nil {
		t.Fatalf("write first message: %v", err)
	}
	var out firstMessageOutcome
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(out.texts) < maxTexts {
		frame, err := gobwas.ReadFrame(src)
		if err != nil {
			t.Fatalf("read server frame: %v", err)
		}
		if frame.Header.OpCode == gobwas.OpClose {
			out.closed = true
			out.closeCode, out.closeReason = gobwas.ParseCloseFrameData(frame.Payload)
			break
		}
		if frame.Header.OpCode == gobwas.OpText {
			out.texts = append(out.texts, frame.Payload)
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn, out
}

func (h credentialRequiredHarness) helloFor(t *testing.T, providerID string, v2, loopback bool) map[string]any {
	t.Helper()
	msg := validHello(providerID)
	if v2 {
		msg = validAuthInitialWithFreshKey(t, providerID)
	}
	switch {
	case loopback:
		msg["model_id"] = "ollama:gemma3:270m"
		msg["runtime_source"] = "ollama_loopback"
	case h.catalog != nil:
		msg["model_id"] = credentialRequiredCatalogModel
		addCatalogAdmissionMetadata(t, msg, h.catalog)
	}
	return msg
}

type credentialRequiredCase struct {
	name      string
	helloGate bool
	v2        bool
	loopback  bool
}

func credentialRequiredCases() []credentialRequiredCase {
	return []credentialRequiredCase{
		{name: "v1_hello", v2: false},
		{name: "v2_auth_request", v2: true},
		{name: "v1_hello_gate_without_evidence", helloGate: true},
		{name: "v2_auth_request_gate_without_evidence", helloGate: true, v2: true},
		{name: "v1_hello_loopback_runtime", helloGate: true, loopback: true},
		{name: "v2_auth_request_loopback_runtime", helloGate: true, v2: true, loopback: true},
	}
}

func TestRequireCredentialForAdmissionRefusesTokenlessSession(t *testing.T) {
	for _, tc := range credentialRequiredCases() {
		t.Run(tc.name, func(t *testing.T) {
			h := newCredentialRequiredHarness(t, tc.helloGate, func(cfg *config.Config) {
				cfg.Admission.ProvisionalAdmissionRatePerHour = 1
			})
			for i := 0; i < 3; i++ {
				_, got := sendFirstMessage(t, h.HTTP.URL, "", h.helloFor(t, "tokenless-provider", tc.v2, tc.loopback), 2)
				if !got.closed || got.closeCode != providerws.CloseInvalidToken || got.closeReason != "provider_token_required" {
					t.Fatalf("attempt %d: outcome = %+v, want close %d provider_token_required", i, got, providerws.CloseInvalidToken)
				}
				if tc.v2 {
					if len(got.texts) != 1 {
						t.Fatalf("attempt %d: text frames = %d, want one auth_response", i, len(got.texts))
					}
					var response providerws.AuthResponse
					if err := json.Unmarshal(got.texts[0], &response); err != nil {
						t.Fatalf("auth_response json: %v", err)
					}
					if response.Type != "auth_response" || response.Status != "rejected" || response.Error == nil || response.Error.Code != "provider_token_required" {
						t.Fatalf("attempt %d: auth_response = %+v", i, response)
					}
				} else if len(got.texts) != 0 {
					t.Fatalf("attempt %d: unexpected text frames before close: %q", i, got.texts)
				}
			}

			if got := h.Registry.Count(); got != 0 {
				t.Fatalf("registered providers = %d, want 0", got)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 0 {
				t.Fatalf("provisional records = %+v, want none", records)
			}
			tokens, err := h.store.ListTokens(context.Background())
			if err != nil {
				t.Fatalf("list tokens: %v", err)
			}
			if len(tokens) != 0 {
				t.Fatalf("token rows = %d, want 0", len(tokens))
			}
			eventually(t, func() bool {
				events, _ := h.events.snapshot()
				for _, event := range events {
					if event.ProviderID == providerevents.AnonymousProviderID &&
						event.Kind == providerevents.KindAuthRejected && event.CloseReason == "provider_token_required" &&
						event.CloseCode == int(providerws.CloseInvalidToken) {
						return true
					}
				}
				return false
			})
			if _, lastKnown := h.events.snapshot(); len(lastKnown) != 0 {
				t.Fatalf("last-known writes = %+v, want none", lastKnown)
			}

			// The global hourly budget is one new ID. It is still available to
			// a session that presents a validated provider token.
			_, bearer, err := h.store.IssueToken(context.Background(), "bearer-provider", "bearer-host")
			if err != nil {
				t.Fatalf("issue token: %v", err)
			}
			_, admitted := sendFirstMessage(t, h.HTTP.URL, bearer, h.helloFor(t, "bearer-provider", false, false), 1)
			if admitted.closed || len(admitted.texts) != 1 {
				t.Fatalf("bearer session outcome = %+v, want hello_ack", admitted)
			}
			var ack providerws.HelloAck
			if err := json.Unmarshal(admitted.texts[0], &ack); err != nil || ack.Type != "hello_ack" {
				t.Fatalf("bearer first frame = %s", admitted.texts[0])
			}
			if _, ok := h.Registry.Resolve("bearer-provider", ack.AssignedID); !ok {
				t.Fatal("bearer session not registered")
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 1 || records[0].ProviderID != "bearer-provider" {
				t.Fatalf("provisional records = %+v, want only bearer-provider", records)
			}
		})
	}
}

// With the key false the same first messages are served as before.
func TestRequireCredentialForAdmissionOffServesTokenlessSession(t *testing.T) {
	for _, tc := range credentialRequiredCases() {
		t.Run(tc.name, func(t *testing.T) {
			h := newCredentialRequiredHarness(t, tc.helloGate, func(cfg *config.Config) {
				cfg.Auth.RequireCredentialForAdmission = false
			})
			msg := h.helloFor(t, "tokenless-provider", tc.v2, tc.loopback)
			conn, got := sendFirstMessage(t, h.HTTP.URL, "", msg, 1)
			if got.closed || len(got.texts) != 1 {
				t.Fatalf("outcome = %+v, want one text frame", got)
			}
			assignedID := ""
			if tc.v2 {
				var challenge providerws.AuthChallenge
				if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
					t.Fatalf("first frame = %s, want auth_challenge", got.texts[0])
				}
				writeAuthProof(t, conn, challenge, "tokenless-provider", nil)
				response := readAuthResponse(t, conn)
				if response.Status != "accepted" {
					t.Fatalf("auth_response = %+v", response)
				}
				assignedID = response.AssignedID
			} else {
				var ack providerws.HelloAck
				if err := json.Unmarshal(got.texts[0], &ack); err != nil || ack.Type != "hello_ack" {
					t.Fatalf("first frame = %s, want hello_ack", got.texts[0])
				}
				assignedID = ack.AssignedID
			}
			provider, ok := h.Registry.Resolve("tokenless-provider", assignedID)
			if !ok {
				t.Fatal("tokenless session not registered")
			}
			if provider.AdmissionSandboxed != tc.helloGate {
				t.Fatalf("sandboxed = %v, want %v", provider.AdmissionSandboxed, tc.helloGate)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 1 {
				t.Fatalf("provisional records = %+v, want one", records)
			}
		})
	}
}

// The key applies only together with auth.require_provider_tokens.
func TestRequireCredentialForAdmissionNeedsRequireProviderTokens(t *testing.T) {
	h := newProviderHarness(t, func(cfg *config.Config) {
		cfg.Providers = nil
		cfg.Auth.RequireCredentialForAdmission = true
	})
	defer h.HTTP.Close()
	_, got := sendFirstMessage(t, h.HTTP.URL, "", validHello("lab-provider"), 1)
	if got.closed || len(got.texts) != 1 {
		t.Fatalf("outcome = %+v, want hello_ack", got)
	}
}

func TestRequireCredentialForAdmissionServesCredentialBootstrapThenBearer(t *testing.T) {
	// With the tokenless upgrade open, config load requires
	// referrals.require_for_registration, so the credential-bootstrap mint
	// always redeems a referral code.
	cases := []struct {
		name     string
		referral bool
	}{
		{name: "referral_required", referral: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const providerID = "mp-000000000000000000000000000000c1"
			store, err := auth.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
			if err != nil {
				t.Fatalf("open auth store: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			var opts []providerws.Option
			referralCode := ""
			if tc.referral {
				policy := revokedIdentityPolicy()
				referralCode = seedRevokedIdentityReferral(t, store, policy, "seedcredentialrequired")
				opts = append(opts, providerws.WithReferralPolicy(policy))
			}
			h := newProviderHarnessWithServerOptions(t, store, opts, func(cfg *config.Config) {
				cfg.Providers = nil
				cfg.Auth.RequireProviderTokens = true
				cfg.Auth.AllowTokenlessProvisionalBootstrap = true
				if !cfg.Auth.RequireCredentialForAdmission {
					t.Fatal("auth.require_credential_for_admission should default to true")
				}
			})
			t.Cleanup(h.HTTP.Close)
			pub, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatalf("keypair: %v", err)
			}

			// Tokenless credential-bootstrap exchange: mints, never admits.
			initial := credentialBootstrapInitial(t, providerID, pub)
			if referralCode != "" {
				initial["referral_code"] = referralCode
			}
			conn, got := sendFirstMessage(t, h.HTTP.URL, "", initial, 1)
			if got.closed || len(got.texts) != 1 {
				t.Fatalf("bootstrap initial outcome = %+v, want auth_challenge", got)
			}
			var challenge providerws.AuthChallenge
			if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
				t.Fatalf("bootstrap first frame = %s", got.texts[0])
			}
			fields := signedCredentialBootstrapProofFields(t, priv, providerID, challenge, initial)
			if referralCode != "" {
				fields["referral_code"] = referralCode
			}
			writeAuthProofWithFields(t, conn, challenge, providerID, nil, fields)
			minted := readAuthResponse(t, conn)
			if minted.Status != "accepted" || minted.AssignedProviderToken == "" {
				t.Fatalf("bootstrap response = %+v", minted)
			}
			if got := h.Registry.Count(); got != 0 {
				t.Fatalf("bootstrap registered %d providers, want 0", got)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 0 {
				t.Fatalf("bootstrap wrote provisional records: %+v", records)
			}

			// The minted token then admits a v2 session.
			bearerConn, _, _, err := bearerDialer(minted.AssignedProviderToken).Dial(context.Background(), wsURL(h.HTTP.URL))
			if err != nil {
				t.Fatalf("dial bearer session: %v", err)
			}
			defer bearerConn.Close()
			bearerInitial := validAuthInitialWithFreshKey(t, providerID)
			bearerInitial["provider_receipt_public_key"] = initial["provider_receipt_public_key"]
			if err := wsutil.WriteClientText(bearerConn, mustJSON(bearerInitial)); err != nil {
				t.Fatalf("write bearer initial: %v", err)
			}
			bearerChallenge := readAuthChallenge(t, bearerConn)
			writeAuthProofWithFields(t, bearerConn, bearerChallenge, providerID, nil,
				signedIdentityProofFields(t, priv, providerID, bearerChallenge.AuthAttemptID, bearerInitial))
			accepted := readAuthResponse(t, bearerConn)
			if accepted.Status != "accepted" {
				t.Fatalf("bearer v2 response = %+v", accepted)
			}
			if _, ok := h.Registry.Resolve(providerID, accepted.AssignedID); !ok {
				t.Fatal("bearer v2 session not registered")
			}

			// The same ID without a token is not admitted.
			_, refused := sendFirstMessage(t, h.HTTP.URL, "", validAuthInitialWithFreshKey(t, providerID), 2)
			if !refused.closed || refused.closeReason != "provider_token_required" {
				t.Fatalf("tokenless outcome = %+v, want provider_token_required", refused)
			}
		})
	}
}

func TestRequireCredentialForAdmissionServesBearerV2(t *testing.T) {
	h := newCredentialRequiredHarness(t, false, nil)
	_, bearer, err := h.store.IssueToken(context.Background(), "bearer-v2", "bearer-host")
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	conn, got := sendFirstMessage(t, h.HTTP.URL, bearer, validAuthInitialWithFreshKey(t, "bearer-v2"), 1)
	if got.closed || len(got.texts) != 1 {
		t.Fatalf("outcome = %+v, want auth_challenge", got)
	}
	var challenge providerws.AuthChallenge
	if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
		t.Fatalf("first frame = %s", got.texts[0])
	}
	writeAuthProof(t, conn, challenge, "bearer-v2", nil)
	response := readAuthResponse(t, conn)
	if response.Status != "accepted" {
		t.Fatalf("auth_response = %+v", response)
	}
	if _, ok := h.Registry.Resolve("bearer-v2", response.AssignedID); !ok {
		t.Fatal("bearer v2 session not registered")
	}
}

// SPEC-002 FR-P16: the session's source address keys the per-source budget
// for new provisional IDs on the provider WebSocket.
func TestProviderSessionSourceAddressKeysNewIDBudget(t *testing.T) {
	h := newProviderHarness(t, func(cfg *config.Config) {
		cfg.Providers = nil
		cfg.Admission.ProvisionalAdmissionRatePerHour = 100
		cfg.Admission.ProvisionalAdmissionRatePerSourcePerHour = 2
	})
	defer h.HTTP.Close()
	dial := func(providerID, realIP string) helloResult {
		t.Helper()
		dialer := gobwas.Dialer{}
		if realIP != "" {
			dialer.Header = gobwas.HandshakeHeaderHTTP(http.Header{"X-Real-IP": []string{realIP}})
		}
		conn, br, _, err := dialer.Dial(context.Background(), wsURL(h.HTTP.URL))
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		var src io.Reader = conn
		if br != nil {
			src = br
		}
		if err := wsutil.WriteClientText(conn, mustJSON(validHello(providerID))); err != nil {
			t.Fatalf("write hello: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		frame, err := gobwas.ReadFrame(src)
		if err != nil {
			t.Fatalf("read first frame: %v", err)
		}
		var result helloResult
		switch frame.Header.OpCode {
		case gobwas.OpClose:
			result.closeCode, result.closeReason = gobwas.ParseCloseFrameData(frame.Payload)
		case gobwas.OpText:
			if err := json.Unmarshal(frame.Payload, &result.ack); err != nil || result.ack.Type != "hello_ack" {
				t.Fatalf("first frame is not hello_ack: %s", frame.Payload)
			}
		}
		return result
	}
	steps := []struct {
		providerID string
		realIP     string
		wantClosed bool
	}{
		{providerID: "source-a-1", realIP: "198.51.100.7"},
		{providerID: "source-a-2", realIP: "198.51.100.7"},
		{providerID: "source-a-3", realIP: "198.51.100.7", wantClosed: true},
		{providerID: "source-b-1", realIP: "198.51.100.8"},
		{providerID: "source-a-1", realIP: "198.51.100.7"},
	}
	for i, st := range steps {
		got := dial(st.providerID, st.realIP)
		if got.closed() != st.wantClosed {
			t.Fatalf("step %d (%s): close=%d %q, want closed=%v", i, st.providerID, got.closeCode, got.closeReason, st.wantClosed)
		}
		if st.wantClosed && (got.closeCode != providerws.CloseProvisionalRateLimited ||
			got.closeReason != "provisional_rate_limited: max 2 admissions per source per hour") {
			t.Fatalf("step %d: close=%d %q", i, got.closeCode, got.closeReason)
		}
	}
	if records := h.Provider.Admission().Records(nil); len(records) != 3 {
		t.Fatalf("provisional records = %d, want 3", len(records))
	}
}

// FR-C9.8: a first-message mint backed by a referral code that the mint
// validates and redeems is served with the key true, on v1 and v2 and with
// either mint variant.
func TestRequireCredentialForAdmissionServesReferralBackedMint(t *testing.T) {
	cases := []struct {
		name   string
		v2     bool
		github bool
		// requireForRegistration is referrals.require_for_registration.
		requireForRegistration bool
	}{
		{name: "v1_hello", requireForRegistration: true},
		{name: "v2_auth_request", v2: true, requireForRegistration: true},
		{name: "v1_hello_pair_mint", github: true, requireForRegistration: true},
		{name: "v1_hello_registration_setting_off"},
		{name: "v2_auth_request_registration_setting_off", v2: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openRevokedIdentityStore(t)
			policy := revokedIdentityPolicy()
			code := seedRevokedIdentityReferral(t, store, policy, "seedmint")
			policy.RequireForRegistration = tc.requireForRegistration
			opts := []providerws.Option{providerws.WithReferralPolicy(policy)}
			if tc.github {
				opts = append(opts, providerws.WithGitHubAuthStore(store))
			}
			h := newProviderHarnessWithServerOptions(t, store, opts, func(cfg *config.Config) {
				liveBootstrapPosture(cfg)
				cfg.Auth.GitHubOAuth.Enabled = tc.github
				if !cfg.Auth.RequireCredentialForAdmission {
					t.Fatal("auth.require_credential_for_admission should default to true")
				}
			})
			defer h.HTTP.Close()

			const providerID = "referral-provider"
			msg := validHello(providerID)
			if tc.v2 {
				msg = validAuthInitialWithFreshKey(t, providerID)
			}
			msg["referral_code"] = code
			conn, got := sendFirstMessage(t, h.HTTP.URL, "", msg, 1)
			if got.closed || len(got.texts) != 1 {
				t.Fatalf("outcome = %+v, want one text frame", got)
			}
			token, assignedID := "", ""
			if tc.v2 {
				var challenge providerws.AuthChallenge
				if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
					t.Fatalf("first frame = %s, want auth_challenge", got.texts[0])
				}
				writeAuthProofWithFields(t, conn, challenge, providerID, nil, map[string]any{"referral_code": code})
				response := readAuthResponse(t, conn)
				if response.Status != "accepted" {
					t.Fatalf("auth_response = %+v", response)
				}
				token, assignedID = response.AssignedProviderToken, response.AssignedID
			} else {
				var ack providerws.HelloAck
				if err := json.Unmarshal(got.texts[0], &ack); err != nil || ack.Type != "hello_ack" {
					t.Fatalf("first frame = %s, want hello_ack", got.texts[0])
				}
				token, assignedID = ack.AssignedProviderToken, ack.AssignedID
			}
			if owner, ok, err := store.ValidateToken(context.Background(), token); err != nil || !ok || owner != providerID {
				t.Fatalf("minted token owner=%q ok=%v err=%v", owner, ok, err)
			}
			if _, ok := h.Registry.Resolve(providerID, assignedID); !ok {
				t.Fatal("referral-backed session not registered")
			}
			var redeemed int
			if err := store.DB().QueryRow(`SELECT COUNT(1) FROM referral_redemptions WHERE issuer_id = 'seedmint'`).Scan(&redeemed); err != nil {
				t.Fatal(err)
			}
			if redeemed != 1 {
				t.Fatalf("referral redemptions = %d, want 1", redeemed)
			}

			// The code is single-use: a second new ID with it is not admitted
			// and leaves nothing behind.
			again := validHello("second-provider")
			again["referral_code"] = code
			_, refused := sendFirstMessage(t, h.HTTP.URL, "", again, 1)
			if !refused.closed || refused.closeCode != providerws.CloseInvalidToken {
				t.Fatalf("spent code outcome = %+v, want close %d", refused, providerws.CloseInvalidToken)
			}
			if n := activeTokenCount(t, store, "second-provider"); n != 0 {
				t.Fatalf("spent code minted %d tokens", n)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 1 || records[0].ProviderID != providerID {
				t.Fatalf("provisional records = %+v, want only %s", records, providerID)
			}
			if got := h.Registry.Count(); got != 1 {
				t.Fatalf("registered providers = %d, want 1", got)
			}
		})
	}
}

// FR-C9.8: without a referral code that the mint accepts, the first-message
// mint is refused with the key true whatever
// referrals.require_for_registration says, and nothing is written.
func TestRequireCredentialForAdmissionRefusesMintWithoutAcceptedReferral(t *testing.T) {
	cases := []struct {
		name                   string
		v2                     bool
		requireForRegistration bool
		// code: "" sends none, "unknown" sends a well-formed code with no
		// issuer row, "malformed" sends text that is not a code.
		code       string
		wantReason string
	}{
		{name: "v1_no_code_registration_setting_off", wantReason: "provider_token_required"},
		{name: "v2_no_code_registration_setting_off", v2: true, wantReason: "provider_token_required"},
		{name: "v1_no_code_registration_setting_on", requireForRegistration: true, wantReason: "provider_token_required"},
		{name: "v1_blank_code", code: "blank", wantReason: "provider_token_required"},
		{name: "v1_unknown_code_registration_setting_off", code: "unknown", wantReason: "invalid_token"},
		{name: "v2_unknown_code_registration_setting_off", v2: true, code: "unknown", wantReason: "invalid_token"},
		{name: "v1_malformed_code_registration_setting_off", code: "malformed", wantReason: "invalid_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openRevokedIdentityStore(t)
			events := &credentialRequiredEventStore{}
			policy := revokedIdentityPolicy()
			unknownCode, err := auth.EncodeReferralCode(policy, auth.ReferralTypeSeed, policy.CurrentKeyID, "seednorow")
			if err != nil {
				t.Fatal(err)
			}
			policy.RequireForRegistration = tc.requireForRegistration
			h := newProviderHarnessWithServerOptions(t, store, []providerws.Option{
				providerws.WithReferralPolicy(policy),
				providerws.WithConnectionEventStore(events),
			}, func(cfg *config.Config) {
				liveBootstrapPosture(cfg)
				cfg.Admission.ProvisionalAdmissionRatePerHour = 1
			})
			defer h.HTTP.Close()

			const providerID = "no-referral-provider"
			for i := 0; i < 2; i++ {
				msg := validHello(providerID)
				if tc.v2 {
					msg = validAuthInitialWithFreshKey(t, providerID)
				}
				code := ""
				switch tc.code {
				case "blank":
					code = "   "
				case "unknown":
					code = unknownCode
				case "malformed":
					code = "not-a-referral-code"
				}
				if tc.code != "" {
					msg["referral_code"] = code
				}
				maxTexts := 2
				if tc.v2 && strings.TrimSpace(code) != "" {
					maxTexts = 1
				}
				conn, got := sendFirstMessage(t, h.HTTP.URL, "", msg, maxTexts)
				if tc.v2 && !got.closed && len(got.texts) == 1 {
					// A code is present, so the session reaches the mint
					// after the proof stage.
					var challenge providerws.AuthChallenge
					if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
						t.Fatalf("first frame = %s", got.texts[0])
					}
					writeAuthProofWithFields(t, conn, challenge, providerID, nil, map[string]any{"referral_code": code})
					got.closeCode, got.closeReason = readCredentialBootstrapClose(t, conn, nil)
					got.closed = true
				}
				if !got.closed || got.closeCode != providerws.CloseInvalidToken || got.closeReason != tc.wantReason {
					t.Fatalf("attempt %d: outcome = %+v, want close %d %s", i, got, providerws.CloseInvalidToken, tc.wantReason)
				}
			}

			if got := h.Registry.Count(); got != 0 {
				t.Fatalf("registered providers = %d, want 0", got)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 0 {
				t.Fatalf("provisional records = %+v, want none", records)
			}
			tokens, err := store.ListTokens(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(tokens) != 0 {
				t.Fatalf("token rows = %d, want 0", len(tokens))
			}
			var redeemed int
			if err := store.DB().QueryRow(`SELECT COUNT(1) FROM referral_redemptions`).Scan(&redeemed); err != nil {
				t.Fatal(err)
			}
			if redeemed != 0 {
				t.Fatalf("referral redemptions = %d, want 0", redeemed)
			}
			eventually(t, func() bool {
				recorded, _ := events.snapshot()
				return len(recorded) >= 2
			})
			if _, lastKnown := events.snapshot(); len(lastKnown) != 0 {
				t.Fatalf("last-known writes = %+v, want none", lastKnown)
			}

			// The global hourly budget of one new ID and the pool are intact:
			// a session with a validated token is admitted.
			_, bearer, err := store.IssueToken(context.Background(), "bearer-provider", "bearer-host")
			if err != nil {
				t.Fatal(err)
			}
			r := dialHello(t, h.HTTP.URL, bearer, validHello("bearer-provider"))
			if r.closed() {
				t.Fatalf("bearer session refused: %d %q", r.closeCode, r.closeReason)
			}
		})
	}
}

// FR-C9.8: a sandboxed session mints nothing, so a referral code does not
// admit it.
func TestRequireCredentialForAdmissionRefusesSandboxWithReferralCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		v2       bool
		loopback bool
	}{
		{name: "v1_gate_without_evidence"},
		{name: "v2_gate_without_evidence", v2: true},
		{name: "v1_loopback_runtime", loopback: true},
		{name: "v2_loopback_runtime", v2: true, loopback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := revokedIdentityPolicy()
			h := newCredentialRequiredHarness(t, true, nil, providerws.WithReferralPolicy(policy))
			code := seedRevokedIdentityReferral(t, h.store, policy, "seedsandbox")
			msg := h.helloFor(t, "sandbox-provider", tc.v2, tc.loopback)
			msg["referral_code"] = code
			conn, got := sendFirstMessage(t, h.HTTP.URL, "", msg, 1)
			if tc.v2 && !got.closed {
				var challenge providerws.AuthChallenge
				if err := json.Unmarshal(got.texts[0], &challenge); err != nil || challenge.Type != "auth_challenge" {
					t.Fatalf("first frame = %s", got.texts[0])
				}
				writeAuthProofWithFields(t, conn, challenge, "sandbox-provider", nil, map[string]any{"referral_code": code})
				response := readAuthResponse(t, conn)
				if response.Status != "rejected" || response.Error == nil || response.Error.Code != "provider_token_required" {
					t.Fatalf("auth_response = %+v", response)
				}
				got.closeCode, got.closeReason = readCredentialBootstrapClose(t, conn, nil)
				got.closed = true
			}
			if !got.closed || got.closeCode != providerws.CloseInvalidToken || got.closeReason != "provider_token_required" {
				t.Fatalf("outcome = %+v, want close %d provider_token_required", got, providerws.CloseInvalidToken)
			}
			if got := h.Registry.Count(); got != 0 {
				t.Fatalf("registered providers = %d, want 0", got)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 0 {
				t.Fatalf("provisional records = %+v, want none", records)
			}
			var redeemed int
			if err := h.store.DB().QueryRow(`SELECT COUNT(1) FROM referral_redemptions`).Scan(&redeemed); err != nil {
				t.Fatal(err)
			}
			if redeemed != 0 {
				t.Fatalf("referral redemptions = %d, want 0", redeemed)
			}
			if _, lastKnown := h.events.snapshot(); len(lastKnown) != 0 {
				t.Fatalf("last-known writes = %+v, want none", lastKnown)
			}
		})
	}
}

// raceLosingStore answers "no active token" to the read that precedes the
// mint, so the mint itself meets the token another connect already holds.
type raceLosingStore struct {
	*auth.Store
}

func (raceLosingStore) HasActiveTokenForProvider(context.Context, string) (bool, error) {
	return false, nil
}

// FR-C9.8: under the rule the session that loses a concurrent mint for its
// provider ID is closed and leaves nothing behind. With the key false it is
// admitted without a token, as before.
func TestRequireCredentialForAdmissionRefusesConcurrentMintLoser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		github bool
		ruleOn bool
	}{
		{name: "plain_mint", ruleOn: true},
		{name: "pair_mint", github: true, ruleOn: true},
		{name: "plain_mint_key_false"},
		{name: "pair_mint_key_false", github: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openRevokedIdentityStore(t)
			policy := revokedIdentityPolicy()
			code := seedRevokedIdentityReferral(t, store, policy, "seedrace")
			const providerID = "race-provider"
			if _, _, err := store.IssueToken(context.Background(), providerID, "first-host"); err != nil {
				t.Fatal(err)
			}
			opts := []providerws.Option{providerws.WithReferralPolicy(policy)}
			if tc.github {
				opts = append(opts, providerws.WithGitHubAuthStore(store))
			}
			h := newProviderHarnessWithServerOptions(t, raceLosingStore{Store: store}, opts, func(cfg *config.Config) {
				liveBootstrapPosture(cfg)
				cfg.Auth.GitHubOAuth.Enabled = tc.github
				cfg.Auth.RequireCredentialForAdmission = tc.ruleOn
			})
			defer h.HTTP.Close()

			hello := validHello(providerID)
			hello["referral_code"] = code
			r := dialHello(t, h.HTTP.URL, "", hello)
			if !tc.ruleOn {
				if r.closed() {
					t.Fatalf("key false: close = %d %q, want admitted without a token", r.closeCode, r.closeReason)
				}
				if p, ok := h.Registry.Resolve(providerID, r.ack.AssignedID); !ok || p.AuthState != pool.AuthBearerlessDuplicate || r.ack.AssignedProviderToken != "" {
					t.Fatalf("key false: registered=%v state=%q token_minted=%v", ok, p.AuthState, r.ack.AssignedProviderToken != "")
				}
				return
			}
			requireInvalidTokenClose(t, r)
			if got := h.Registry.Count(); got != 0 {
				t.Fatalf("registered providers = %d, want 0", got)
			}
			if records := h.Provider.Admission().Records(nil); len(records) != 0 {
				t.Fatalf("provisional records = %+v, want none", records)
			}
			if n := activeTokenCount(t, store, providerID); n != 1 {
				t.Fatalf("active tokens = %d, want the one already held", n)
			}
			var redeemed int
			if err := store.DB().QueryRow(`SELECT COUNT(1) FROM referral_redemptions`).Scan(&redeemed); err != nil {
				t.Fatal(err)
			}
			if redeemed != 0 {
				t.Fatalf("referral redemptions = %d, want 0", redeemed)
			}
		})
	}
}
