package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

type cancelOnRoundTrip struct {
	cancel context.CancelFunc
}

func (c cancelOnRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	c.cancel()
	return nil, context.Canceled
}

func waitForWrote(t *testing.T, wrote *atomic.Bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if wrote.Load() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for wroteRequest to become true")
}

func newEHBPDisconnectTestServer(t *testing.T, coordHandler http.HandlerFunc, teeURL string) (*Server, *journal.Journal) {
	t.Helper()
	coordSrv := httptest.NewServer(coordHandler)
	t.Cleanup(coordSrv.Close)

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatalf("journal.Open: %v", err)
	}
	t.Cleanup(func() { _ = jnl.Close() })

	var srv *Server
	_, _, _, _ = newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 1 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 teeURL,
			APIKey:                  "tee-secret",
			TimeoutSeconds:          10,
			MaxConcurrency:          8,
			PerModelConcurrency:     4,
			BreakerFailureThreshold: 3,
			BreakerCooldownSeconds:  30,
			Models: []config.RouterBackendModelConfig{
				{
					ID:              "deepseek-v4.1-flash-uncensored-tee",
					UpstreamID:      "deepseek-v4.1",
					MaxOutputTokens: 65536,
					ContextWindow:   131072,
					EHBPEnabled:     true,
					EHBPUpstreamURL: teeURL,
				},
			},
		}
	}, WithSettlementJournal(jnl), func(s *Server) { srv = s })
	return srv, jnl
}

func TestEHBPPreResponseDisconnectSettlement(t *testing.T) {
	const (
		promptBound        int64 = 512
		effectiveMaxTokens int64 = 65536
		testModel                = "deepseek-v4.1-flash-uncensored-tee"
	)

	modelCfgFor := func(teeURL string) config.RouterBackendModelConfig {
		return config.RouterBackendModelConfig{
			ID:              testModel,
			UpstreamID:      "deepseek-v4.1",
			MaxOutputTokens: effectiveMaxTokens,
			ContextWindow:   131072,
			EHBPEnabled:     true,
			EHBPUpstreamURL: teeURL,
		}
	}

	newReq := func(ctx context.Context, withStreamHeader bool) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
		r.Header.Set(ehbp.EncapsulatedKeyHeader, strings.Repeat("aa", 32))
		r.Header.Set(ehbpKeyIDHeader, "0123456789abcdef")
		r.Header.Set("X-Request-ID", "req-ehbp-disc")
		if withStreamHeader {
			r.Header.Set(ehbpStreamHeader, "true")
		}
		return r
	}

	newDemand := func() *demandTelemetryState {
		return newDemandTelemetryState(time.Now().UTC(), "req-ehbp-disc")
	}

	t.Run("after_write_prepaid_enforced_stream_settles_prompt_only", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		release := make(chan struct{})
		var sawRequireStream atomic.Value
		teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawRequireStream.Store(r.Header.Get(ehbpRequireStreamHdr))
			close(started)
			<-release
		}))
		defer teeSrv.Close()
		defer close(release)

		var mu sync.Mutex
		var closed []routedBillingCloseRequest
		srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == routedBillingClosePath {
				var req routedBillingCloseRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				closed = append(closed, req)
				mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 10})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}, teeSrv.URL)
		srv.routerBackend.recordEHBPStreamEnforced(teeSrv.URL, testModel, true)

		var wrote atomic.Bool
		demand := newDemand()
		rec := httptest.NewRecorder()
		admit := routedBillingAdmitResponse{
			HoldID:                    "rh_after_write",
			AccountID:                 "acct_ehbp",
			RequestID:                 "req-ehbp-disc",
			Model:                     testModel,
			Funding:                   "prepaid",
			Day:                       "2026-12-30",
			MaxOutputTokens:           effectiveMaxTokens,
			BoundCredits:              100_000,
			PromptCacheHitRatePerMtok: 100_000,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.serveEHBPTEE(rec, newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, modelCfgFor(teeSrv.URL), "chat_completions", true, []byte("sealed-body"), demand, writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, admit, nil, &wrote)
		}()
		<-started
		waitForWrote(t, &wrote)
		cancel()
		<-done

		if got, _ := sawRequireStream.Load().(string); got != "1" {
			t.Fatalf("expected %s=1 forwarded to tee-router, got %q", ehbpRequireStreamHdr, got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close request, got %d", len(closed))
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "client_disconnect_after_dispatch" {
			t.Fatalf("got %+v, want UseBound=true UseBoundObserved=true reason=client_disconnect_after_dispatch", cl)
		}
		if cl.PromptTokens != promptBound || cl.CompletionTokens != 0 || cl.CachedPromptTokens != 0 {
			t.Fatalf("got prompt=%d cached=%d comp=%d, want %d/0/0", cl.PromptTokens, cl.CachedPromptTokens, cl.CompletionTokens, promptBound)
		}
	})

	t.Run("after_write_prepaid_without_stream_hint_or_enforcement_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			streamHint bool
			enforced   bool
		}{
			{name: "no_stream_hint_even_if_enforced", streamHint: false, enforced: true},
			{name: "stream_hint_without_tee_router_enforcement", streamHint: true, enforced: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				started := make(chan struct{})
				release := make(chan struct{})
				teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(started)
					<-release
				}))
				defer teeSrv.Close()
				defer close(release)

				var mu sync.Mutex
				var closed []routedBillingCloseRequest
				srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == routedBillingClosePath {
						var req routedBillingCloseRequest
						_ = json.NewDecoder(r.Body).Decode(&req)
						mu.Lock()
						closed = append(closed, req)
						mu.Unlock()
						writeJSON(w, http.StatusOK, map[string]any{"settled": true})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}, teeSrv.URL)
				if tc.enforced {
					srv.routerBackend.recordEHBPStreamEnforced(teeSrv.URL, testModel, true)
				}

				var wrote atomic.Bool
				admit := routedBillingAdmitResponse{
					HoldID:    "rh_fail_closed_" + tc.name,
					AccountID: "acct_ehbp",
					RequestID: "req-ehbp-disc",
					Model:     testModel,
					Funding:   "prepaid",
					Day:       "2026-12-30",
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.serveEHBPTEE(httptest.NewRecorder(), newReq(ctx, tc.streamHint), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, modelCfgFor(teeSrv.URL), "chat_completions", tc.streamHint, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, admit, nil, &wrote)
				}()
				<-started
				waitForWrote(t, &wrote)
				cancel()
				<-done

				mu.Lock()
				defer mu.Unlock()
				if len(closed) != 1 || !closed[0].UseBound || closed[0].UseBoundObserved || closed[0].SettleReason != "client_disconnect" {
					t.Fatalf("got %+v, want fail-closed UseBound=true UseBoundObserved=false reason=client_disconnect", closed)
				}
			})
		}
	})

	t.Run("enforced_flag_is_per_model_and_resets_on_any_200_without_header", func(t *testing.T) {
		const otherModel = "other-model-tee"
		var sendEnforced atomic.Bool
		var sendStatus atomic.Int32
		sendStatus.Store(http.StatusOK)
		teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if sendEnforced.Load() {
				w.Header().Set(ehbpStreamEnforcedHdr, "1")
			}
			w.WriteHeader(int(sendStatus.Load()))
		}))
		defer teeSrv.Close()

		srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"settled": true})
		}, teeSrv.URL)

		callModel := func(modelID string, streamHint bool) {
			cfg := modelCfgFor(teeSrv.URL)
			cfg.ID = modelID
			var wrote atomic.Bool
			admit := routedBillingAdmitResponse{
				HoldID: "rh_probe_" + modelID, AccountID: "acct_ehbp", RequestID: "req-ehbp-disc",
				Model: modelID, Funding: "prepaid", Day: "2026-12-30",
			}
			srv.serveEHBPTEE(httptest.NewRecorder(), newReq(context.Background(), streamHint), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, cfg, "chat_completions", streamHint, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, admit, nil, &wrote)
		}

		if srv.routerBackend.isEHBPStreamEnforced(teeSrv.URL, testModel) {
			t.Fatal("expected enforced=false initially")
		}
		sendEnforced.Store(true)
		callModel(testModel, true)
		if !srv.routerBackend.isEHBPStreamEnforced(teeSrv.URL, testModel) {
			t.Fatal("expected enforced=true for testModel after response with header")
		}
		// Another model sharing the same endpoint URL must stay unenforced.
		if srv.routerBackend.isEHBPStreamEnforced(teeSrv.URL, otherModel) {
			t.Fatal("expected enforced=false for otherModel sharing the same endpoint URL")
		}
		// Non-200 without header (e.g. proxy 503 or auth 401) must not clear the flag.
		sendEnforced.Store(false)
		sendStatus.Store(http.StatusServiceUnavailable)
		callModel(testModel, true)
		if !srv.routerBackend.isEHBPStreamEnforced(teeSrv.URL, testModel) {
			t.Fatal("expected enforced=true to persist across non-200 without header")
		}
		// Any HTTP 200 without header (even streamHint=false) must clear the flag.
		sendStatus.Store(http.StatusOK)
		callModel(testModel, false)
		if srv.routerBackend.isEHBPStreamEnforced(teeSrv.URL, testModel) {
			t.Fatal("expected enforced=false after non-streaming 200 without header")
		}
	})

	t.Run("before_write_settles_zero", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		var closed []routedBillingCloseRequest
		srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == routedBillingClosePath {
				var req routedBillingCloseRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				closed = append(closed, req)
				mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 0})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}, "http://127.0.0.1:1")
		srv.routerBackend.client = &http.Client{Transport: cancelOnRoundTrip{cancel: cancel}}

		var wrote atomic.Bool
		demand := newDemand()
		rec := httptest.NewRecorder()
		admit := routedBillingAdmitResponse{
			HoldID:    "rh_before_write",
			AccountID: "acct_ehbp",
			RequestID: "req-ehbp-disc",
			Model:     testModel,
			Funding:   "prepaid",
			Day:       "2026-12-30",
		}
		// streamHint=true selects srv.routerBackend.client (injected cancelOnRoundTrip).
		srv.serveEHBPTEE(rec, newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, modelCfgFor("http://127.0.0.1:1"), "chat_completions", true, []byte("sealed-body"), demand, writeError, "req-ehbp-disc", time.Now().UTC(), "http://127.0.0.1:1", promptBound, effectiveMaxTokens, admit, nil, &wrote)

		if wrote.Load() {
			t.Fatal("expected wroteRequest to be false")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close request, got %d", len(closed))
		}
		cl := closed[0]
		if cl.UseBound || cl.UseBoundObserved || cl.SettleReason != "client_disconnect_pre_dispatch" {
			t.Fatalf("got %+v, want UseBound=false UseBoundObserved=false reason=client_disconnect_pre_dispatch", cl)
		}
		if cl.PromptTokens != 0 || cl.CompletionTokens != 0 || cl.CachedPromptTokens != 0 {
			t.Fatalf("got prompt=%d cached=%d comp=%d, want 0/0/0", cl.PromptTokens, cl.CachedPromptTokens, cl.CompletionTokens)
		}
	})

	t.Run("allowance_and_free_access_stay_unobserved", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			funding    string
			freeAccess bool
		}{
			{name: "allowance", funding: "allowance", freeAccess: false},
			{name: "free_access", funding: "prepaid", freeAccess: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				started := make(chan struct{})
				release := make(chan struct{})
				teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(started)
					<-release
				}))
				defer teeSrv.Close()
				defer close(release)

				var mu sync.Mutex
				var closed []routedBillingCloseRequest
				srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == routedBillingClosePath {
						var req routedBillingCloseRequest
						_ = json.NewDecoder(r.Body).Decode(&req)
						mu.Lock()
						closed = append(closed, req)
						mu.Unlock()
						writeJSON(w, http.StatusOK, map[string]any{"settled": true})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}, teeSrv.URL)
				srv.routerBackend.recordEHBPStreamEnforced(teeSrv.URL, testModel, true)

				var wrote atomic.Bool
				admit := routedBillingAdmitResponse{
					HoldID:            "rh_" + tc.name,
					AccountID:         "acct_ehbp",
					RequestID:         "req-ehbp-disc",
					Model:             testModel,
					Funding:           tc.funding,
					FreeAccessApplied: tc.freeAccess,
					Day:               "2026-12-30",
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.serveEHBPTEE(httptest.NewRecorder(), newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, modelCfgFor(teeSrv.URL), "chat_completions", true, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, admit, nil, &wrote)
				}()
				<-started
				waitForWrote(t, &wrote)
				cancel()
				<-done

				mu.Lock()
				defer mu.Unlock()
				if len(closed) != 1 || !closed[0].UseBound || closed[0].UseBoundObserved {
					t.Fatalf("got %+v, want single close with UseBound=true UseBoundObserved=false", closed)
				}
			})
		}
	})

	t.Run("offline_and_live_journal_fallback_preserve_use_bound_observed", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			offline bool
		}{
			{name: "offline_admit", offline: true},
			{name: "live_close_5xx_fallback", offline: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				started := make(chan struct{})
				release := make(chan struct{})
				teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(started)
					<-release
				}))
				defer teeSrv.Close()
				defer close(release)

				srv, jnl := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == routedBillingClosePath {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}, teeSrv.URL)
				srv.routerBackend.recordEHBPStreamEnforced(teeSrv.URL, testModel, true)

				var wrote atomic.Bool
				admit := routedBillingAdmitResponse{
					HoldID:                    "rh_jnl_" + tc.name,
					AccountID:                 "acct_ehbp",
					RequestID:                 "req-ehbp-disc",
					Model:                     testModel,
					Funding:                   "prepaid",
					Day:                       "2026-12-30",
					Offline:                   tc.offline,
					PromptCacheHitRatePerMtok: 100_000,
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.serveEHBPTEE(httptest.NewRecorder(), newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_ehbp"}, modelCfgFor(teeSrv.URL), "chat_completions", true, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, admit, nil, &wrote)
				}()
				<-started
				waitForWrote(t, &wrote)
				cancel()
				<-done

				scan, err := jnl.Scan()
				if err != nil {
					t.Fatalf("jnl.Scan: %v", err)
				}
				var closeRec *journal.Record
				for i := range scan.Unsealed {
					if scan.Unsealed[i].Effect == journal.EffectRoutedClose {
						closeRec = &scan.Unsealed[i]
						break
					}
				}
				if closeRec == nil {
					t.Fatalf("expected unsealed EffectRoutedClose record, got %+v", scan.Unsealed)
				}
				if !closeRec.RoutedUseBound || !closeRec.RoutedUseBoundObserved || closeRec.RoutedSettleReason != "client_disconnect_after_dispatch" {
					t.Fatalf("journal record mismatch: %+v", *closeRec)
				}
				if closeRec.PromptTokens != promptBound || closeRec.CompletionTokens != 0 || closeRec.RoutedCachedPromptTokens != 0 {
					t.Fatalf("journal tokens got prompt=%d cached=%d comp=%d, want %d/0/0", closeRec.PromptTokens, closeRec.RoutedCachedPromptTokens, closeRec.CompletionTokens, promptBound)
				}
				replayed := routedCloseRequestFromRecord(*closeRec)
				if !replayed.UseBound || !replayed.UseBoundObserved || replayed.CachedPromptTokens != 0 || replayed.SettleReason != "client_disconnect_after_dispatch" {
					t.Fatalf("replayed close request mismatch: %+v", replayed)
				}
			})
		}
	})

	t.Run("free_lane_free_counted_unchanged", func(t *testing.T) {
		t.Run("after_write_stays_counted", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			started := make(chan struct{})
			release := make(chan struct{})
			teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
			}))
			defer teeSrv.Close()
			defer close(release)

			srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}, teeSrv.URL)
			srv.routerBackend.recordEHBPStreamEnforced(teeSrv.URL, testModel, true)
			st := &fakeSettleStore{fn: func(int32) error { return nil }}
			srv.appAttest.inFlight = 1
			srv.appAttest.perDevice["dev1"] = 1
			lane := &appFreeLane{s: srv, st: st, cfg: config.AppAttestGuestConfig{FreeMaxSeconds: 10, MaxGiveBacksPerDevice: 5}, day: "2026-12-30", token: "tok-after", device: "dev1"}

			var wrote atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.serveEHBPTEE(httptest.NewRecorder(), newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_guest"}, modelCfgFor(teeSrv.URL), "chat_completions", true, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), teeSrv.URL, promptBound, effectiveMaxTokens, routedBillingAdmitResponse{}, lane, &wrote)
			}()
			<-started
			waitForWrote(t, &wrote)
			cancel()
			<-done

			if st.calls.Load() != 1 {
				t.Fatalf("expected 1 settle call, got %d", st.calls.Load())
			}
			if st.last.GiveBack || !st.last.Reached || st.last.PromptTokens != 0 || st.last.CompletionTokens != 0 {
				t.Fatalf("after-write free cancel must stay counted with zero tokens: %+v", st.last)
			}
		})

		t.Run("before_write_gives_back", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			srv, _ := newEHBPDisconnectTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}, "http://127.0.0.1:1")
			srv.routerBackend.client = &http.Client{Transport: cancelOnRoundTrip{cancel: cancel}}
			st := &fakeSettleStore{fn: func(int32) error { return nil }}
			srv.appAttest.inFlight = 1
			srv.appAttest.perDevice["dev1"] = 1
			lane := &appFreeLane{s: srv, st: st, cfg: config.AppAttestGuestConfig{FreeMaxSeconds: 10, MaxGiveBacksPerDevice: 5}, day: "2026-12-30", token: "tok-before", device: "dev1"}

			var wrote atomic.Bool
			// streamHint=true selects srv.routerBackend.client (injected cancelOnRoundTrip).
			srv.serveEHBPTEE(httptest.NewRecorder(), newReq(ctx, true), srv.policy(), usageSubject{AccountID: "acct_guest"}, modelCfgFor("http://127.0.0.1:1"), "chat_completions", true, []byte("sealed-body"), newDemand(), writeError, "req-ehbp-disc", time.Now().UTC(), "http://127.0.0.1:1", promptBound, effectiveMaxTokens, routedBillingAdmitResponse{}, lane, &wrote)

			if st.calls.Load() != 1 {
				t.Fatalf("expected 1 settle call, got %d", st.calls.Load())
			}
			if !st.last.GiveBack || st.last.Reached || st.last.PromptTokens != 0 || st.last.CompletionTokens != 0 {
				t.Fatalf("before-write free cancel must give back: %+v", st.last)
			}
		})
	})
}
