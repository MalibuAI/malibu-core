package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// The TEE (EHBP) routed lane admits offline exactly like the plaintext lane:
// durable record before the TEE call, bound-sized X-Malibu-Max-Tokens, close
// journaled for the late admit.
func TestRoutedOfflineAdmitEHBPParity(t *testing.T) {
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)
	var srv *Server
	var jnl *journal.Journal
	var teeHits atomic.Int32
	var recordedBeforeTEE atomic.Bool
	var seenMax atomic.Value
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
		case "/v1/chat/completions":
			teeHits.Add(1)
			seenMax.Store(r.Header.Get(ehbpMaxTokensHeader))
			if scan, err := jnl.Scan(); err == nil {
				for _, rec := range scan.Unsealed {
					if rec.Effect == journal.EffectRoutedOfflineAdmit {
						recordedBeforeTEE.Store(true)
					}
				}
			}
			_, respCtx, decErr := teeIdentity.DecryptFullRequestBody(r, 1<<20)
			if decErr != nil {
				ehbp.WriteProblemKeyConfig(w, decErr.Error())
				return
			}
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			encWriter, encErr := teeIdentity.SetupDerivedResponseEncryption(w, respCtx)
			if encErr != nil {
				t.Errorf("SetupDerivedResponseEncryption: %v", encErr)
				return
			}
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = encWriter.Write([]byte(`{"id":"chatcmpl-ehbp","choices":[{"message":{"content":"ok"}}]}`))
			_ = encWriter.Finish()
			w.Header().Set(ehbpUsagePromptHdr, "5")
			w.Header().Set(ehbpUsageCompletionHdr, "3")
		default:
			http.NotFound(w, r)
		}
	}))
	defer teeSrv.Close()

	coord := newOfflineCoordinator(t)
	jnl, err = journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coord.srv.URL
		c.Coordinator.OperatorURL = coord.srv.URL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: teeSrv.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: "deepseek-v4.1-flash-uncensored-tee", UpstreamID: "deepseek-v4.1",
				MaxOutputTokens: 65536, ContextWindow: 131072,
				EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
			}},
		}
		c.RouterBackend.OfflineAdmit = config.RouterBackendOfflineAdmitDefaults()
		c.RouterBackend.OfflineAdmit.Enabled = true
	}, WithSettlementJournal(jnl), func(s *Server) { srv = s })
	if _, err := srv.RecoverSettlementJournalStartup(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-off", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-off")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model=deepseek-v4.1-flash-uncensored-tee"))
	if err != nil {
		t.Fatal(err)
	}
	teeClient := &http.Client{Transport: teeTransport}
	call := func() (int, string) {
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
		req.Header.Set(ehbpMaxTokensHeader, "1000")
		resp, err := teeClient.Do(req)
		if err != nil {
			t.Fatalf("teeClient.Do: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body)
	}
	if st, body := call(); st != http.StatusOK {
		t.Fatalf("online status %d %s", st, body)
	}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	if st, body := call(); st != http.StatusOK {
		t.Fatalf("offline status %d %s", st, body)
	}
	if !recordedBeforeTEE.Load() || teeHits.Load() != 2 {
		t.Fatalf("record before TEE=%v hits=%d", recordedBeforeTEE.Load(), teeHits.Load())
	}
	if got, _ := seenMax.Load().(string); got != "1000" {
		t.Fatalf("offline %s=%q", ehbpMaxTokensHeader, got)
	}
	if _, _, closes := coord.counts(); closes != 1 {
		t.Fatalf("coordinator closes %d want 1", closes)
	}
	scan, err := jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	var holdID string
	effects := map[string]int{}
	for _, rec := range scan.Unsealed {
		effects[rec.Effect]++
		if rec.Effect == journal.EffectRoutedClose {
			holdID = rec.RoutedHoldID
			if rec.PromptTokens != 5 || rec.CompletionTokens != 3 {
				t.Fatalf("close record %+v", rec)
			}
		}
	}
	if effects[journal.EffectRoutedOfflineAdmit] != 1 || effects[journal.EffectRoutedClose] != 1 || effects[journal.EffectRoutedDispatch] != 0 {
		t.Fatalf("unsealed effects %v", effects)
	}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "" })
	if _, err := srv.RecoverSettlementJournalStartup(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if c := coord.lastClose(); c.HoldID != holdID || c.PromptTokens != 5 || c.CompletionTokens != 3 {
		t.Fatalf("recovered close %+v", c)
	}
}
