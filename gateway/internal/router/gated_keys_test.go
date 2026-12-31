package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// A syntactically valid gated key that no store knows: the route allowlist
// refuses before any lookup, so it never needs to exist.
const unknownGatedKey = auth.GatedKeyPrefix + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func issueGatedKey(t *testing.T, store *sqlite.Store, cfg config.Config, accountID string) (string, storage.APIKey) {
	t.Helper()
	fullKey, summary, err := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret).GenerateGated(accountID)
	if err == nil {
		err = store.CreateAPIKey(context.Background(), summary)
	}
	if err == nil {
		err = store.SetAPIKeyAllowedModels(context.Background(), summary.KeyID, nil, "standard", fixedNow())
	}
	if err != nil {
		t.Fatalf("issue gated key: %v", err)
	}
	return fullKey, summary
}

// registeredRoutePaths reads every mux.Handle / mux.HandleFunc pattern in
// server.go, resolving package string constants, so the table below covers
// every registered route, including ones added later.
func registeredRoutePaths(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	consts := map[string]string{}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, id := range vs.Names {
				if i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							consts[id.Name] = v
						}
					}
				}
			}
			return true
		})
	}
	// Every mux.Handle / mux.HandleFunc call in the package, and calls to
	// a local route(path, ...) helper that wraps one (seller routes).
	seen := map[string]bool{}
	inspect := func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fn.Sel.Name != "Handle" && fn.Sel.Name != "HandleFunc" {
				return true
			}
			if x, ok := fn.X.(*ast.Ident); !ok || x.Name != "mux" {
				return true
			}
			if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "path" {
				return true // inside the route helper; its callers are counted
			}
		case *ast.Ident:
			if fn.Name != "route" {
				return true
			}
		default:
			return true
		}
		switch a := call.Args[0].(type) {
		case *ast.BasicLit:
			v, err := strconv.Unquote(a.Value)
			if err != nil {
				t.Fatalf("route literal %s: %v", a.Value, err)
			}
			seen[v] = true
		case *ast.Ident:
			v, ok := consts[a.Name]
			if !ok {
				t.Fatalf("route constant %s not resolved", a.Name)
			}
			seen[v] = true
		case *ast.SelectorExpr:
			// Package-qualified constants (for example notifications.UnsubscribePath).
			switch a.Sel.Name {
			case "UnsubscribePath":
				seen["/v1/notifications/unsubscribe"] = true
			default:
				t.Fatalf("route %s.%s not resolved; add it here", a.X, a.Sel.Name)
			}
		default:
			t.Fatalf("unhandled route expression %T", a)
		}
		return true
	}
	for _, f := range files {
		ast.Inspect(f, inspect)
	}
	if !seen["/v1/seller/offers/"] || !seen["/admin/seller/denylist"] {
		t.Fatal("seller routes not found; the parser is missing registrations")
	}
	var out []string
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	if len(out) < 60 {
		t.Fatalf("found only %d routes; the parser is missing registrations", len(out))
	}
	return out
}

func TestGatedKeyRouteAllowlistOverEveryRegisteredRoute(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions}
	allowed := map[string]bool{
		"POST /v1/chat/completions":              true,
		"GET /v1/models":                         true,
		"GET /v1/balance":                        true,
		"GET /v1/plans/me":                       true,
		"POST /auth/api-keys/key_x/revoke":       true,
		"POST /auth/api-keys/key_abc_123/revoke": true,
		"GET /v1/app/free-quota":                 true,
		"POST /v1/auth/appattest/link":           true,
		"GET /v1/ehbp/upstream-evidence/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": true,
	}
	var paths []string
	for _, p := range registeredRoutePaths(t) {
		paths = append(paths, p)
		if strings.HasSuffix(p, "/") {
			paths = append(paths, p+"x", p+"me", p+"key_x/revoke", p+"key_abc_123/revoke", p+"a/b")
		}
	}
	// Spellings that are not the allowed routes.
	paths = append(paths, "/v1/chat/completions/", "/v1/models/x", "/v1/balance/topup", "/v1/plans", "/v1/plans/me/x",
		"/auth/api-keys", "/auth/api-keys/", "/auth/api-keys//revoke", "/auth/api-keys/a/b/revoke", "/V1/models", "/admin/policy",
		"/v1/ehbp/upstream-evidence/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "/v1/ehbp/upstream-evidence/sha256:0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
		"/v1/ehbp/upstream-evidence/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef/x", "/v1/ehbp/upstream-evidence/sha256:abc", "/v1/app/free-quota/x", "/v1/auth/appattest/link/")
	checked := 0
	for _, path := range paths {
		for _, method := range methods {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", "Bearer "+unknownGatedKey)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			refused := rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), errCodeGatedKeyForbidden)
			if allowed[method+" "+path] {
				if refused {
					t.Errorf("%s %s: allowlisted route refused for a gated key: %s", method, path, rec.Body.String())
				}
			} else if !refused {
				t.Errorf("%s %s = %d %s; want 403 %s", method, path, rec.Code, rec.Body.String(), errCodeGatedKeyForbidden)
			}
			checked++
		}
	}
	if checked < 400 {
		t.Fatalf("checked %d route/method pairs", checked)
	}
}

func TestGatedKeyDetectedInEveryCredentialPlace(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	gated, _ := issueGatedKey(t, store, cfg, createAccountAndKeyID(t, store, cfg, "acct_gated_places"))
	ordinary := createAccountAndKey(t, store, cfg, "acct_ordinary_places")
	cases := map[string]func(r *http.Request){
		"authorization": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+gated) },
		"x-api-key":     func(r *http.Request) { r.Header.Set("X-Api-Key", gated) },
		"websocket protocol": func(r *http.Request) {
			r.Header.Set("Sec-WebSocket-Protocol", "realtime, openai-insecure-api-key."+gated)
		},
		"cookie": func(r *http.Request) { r.Header.Set("Cookie", "k="+gated) },
		"query":  func(r *http.Request) { r.URL.RawQuery = "api_key=" + gated },
		"percent-encoded query": func(r *http.Request) {
			r.URL.RawQuery = "api_key=%6Dp_" + strings.TrimPrefix(gated, "mp_")
		},
		"beside an ordinary key": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+ordinary)
			r.Header.Set("X-Other", gated)
		},
	}
	for name, set := range cases {
		req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
		set(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeGatedKeyForbidden) {
			t.Errorf("%s: /v1/usage = %d %s; want 403", name, rec.Code, rec.Body.String())
		}
	}
	// Control: the ordinary key alone is served.
	assertStatus(t, h, http.MethodGet, "/v1/usage", ordinary, "", "1.2.3.4", http.StatusOK)
}

// createAccountAndKeyID creates an active account and returns its id.
func createAccountAndKeyID(t *testing.T, store *sqlite.Store, cfg config.Config, accountID string) string {
	t.Helper()
	_ = createAccountAndKey(t, store, cfg, accountID)
	return accountID
}

func TestGatedKeyAccountRoutes(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	account := createAccountAndKeyID(t, store, cfg, "acct_gated_routes")
	gated, gatedSummary := issueGatedKey(t, store, cfg, account)
	_, otherSummary := issueKey(t, store, cfg, account)

	// Rotation is refused.
	rot := assertStatus(t, h, http.MethodPost, "/auth/api-keys", gated, "", "1.2.3.4", http.StatusForbidden)
	assertErrorCode(t, rot.Body.String(), errCodeGatedKeyForbidden)
	// Another key of the same account cannot be revoked with it.
	other := postRevoke(t, h, gated, otherSummary.KeyID)
	if other.Code != http.StatusForbidden || !strings.Contains(other.Body.String(), errCodeGatedKeyForbidden) {
		t.Fatalf("revoke other key = %d %s", other.Code, other.Body.String())
	}
	if keys, _ := store.ListAPIKeys(context.Background(), account); !accountHasActiveKey(keys, otherSummary.KeyID) {
		t.Fatal("other key was revoked")
	}
	// /v1/models is served.
	assertStatus(t, h, http.MethodGet, "/v1/models", gated, "", "1.2.3.4", http.StatusOK)
	// It revokes itself.
	self := postRevoke(t, h, gated, gatedSummary.KeyID)
	if self.Code != http.StatusOK || !decodeRevoke(t, self).RevokedCurrent {
		t.Fatalf("self revoke = %d %s", self.Code, self.Body.String())
	}
}

func TestGatedKeyDeviceSignIn(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey, _ := issueKeyForNewAccount(t, d, "acct_device")

	mint := func(client string) string {
		t.Helper()
		st := d.start(client)
		if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
			t.Fatalf("approve %s = %d %s", client, rec.Code, rec.Body.String())
		}
		d.clock.advance(10 * time.Second)
		code, body := d.poll(st.DeviceCode)
		if code != http.StatusOK {
			t.Fatalf("poll %s = %d %v", client, code, body)
		}
		key, _ := body["api_key"].(string)
		prefix, _ := body["key_prefix"].(string)
		if prefix != key[:12] {
			t.Fatalf("key_prefix %q is not the key's first 12 characters", prefix)
		}
		return key
	}
	gated := mint(gatedkey.DeviceClientName)
	if !auth.IsGatedKey(gated) || len(gated) != len(auth.GatedKeyPrefix)+43 {
		t.Fatalf("device sign-in for %s minted an ungated key (prefix %q)", gatedkey.DeviceClientName, gated[:12])
	}
	// Upper case is normalised to the same name, so it is gated too.
	if k := mint(strings.ToUpper(gatedkey.DeviceClientName)); !auth.IsGatedKey(k) {
		t.Fatal("upper-case client name minted an ungated key")
	}
	for _, client := range []string{"hermes", "malibu-iphone2", "malibu-ipad"} {
		if k := mint(client); auth.IsGatedKey(k) {
			t.Fatalf("client %q minted a gated key", client)
		}
	}

	// A gated key cannot look up or approve a device code.
	st := d.start("hermes")
	if rec := d.decide(gated, st.UserCode, "approve"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeGatedKeyForbidden) {
		t.Fatalf("gated approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := d.do("/v1/auth/device/lookup", gated, "", "", `{"user_code":`+jsonString(st.UserCode)+`}`); rec.Code != http.StatusForbidden {
		t.Fatalf("gated lookup = %d %s", rec.Code, rec.Body.String())
	}
}

func TestGatedListedModelAlwaysSealedTEE(t *testing.T) {
	s := &Server{}
	for _, model := range gatedkey.Models() {
		if !s.modelRequiresSealedTEE(context.Background(), model) {
			t.Fatalf("listed model %s not forced to its sealed TEE route", model)
		}
		if !strings.HasSuffix(model, "-tee") {
			t.Fatalf("listed model %s is not a tee-router model", model)
		}
	}
}

// gatedTEEHarness runs the gateway against a fake tee-router.
type gatedTEEHarness struct {
	t        *testing.T
	srv      *Server
	gw       *httptest.Server
	store    *sqlite.Store
	dbPath   string
	cfg      config.Config
	teeID    *ehbp.Identity
	mode     atomic.Value // string
	gateHdr  atomic.Value // string: last X-Malibu-Gated-Key seen
	teeCalls atomic.Int32
	admits   atomic.Int32
	closesMu sync.Mutex
	closes   []routedBillingCloseRequest
	block    chan struct{}
	inFlight atomic.Int32
	jnl      *journal.Journal
	// closeFail makes the coordinator refuse closes with a 500, so the
	// gateway journals them; admitStatus, when set, refuses admits.
	closeFail   atomic.Bool
	admitStatus atomic.Int32
	// coordInference counts requests to the coordinator's buyer API (the
	// Mac provider lane), which a listed model must never reach.
	coordInference atomic.Int32
}

const (
	gatedTestModel   = "deepseek-v4.1-flash-1214-uncensored-tee"
	unlistedTEEModel = "other-model-tee"
	gatedTestAlias   = "gated-test-alias"
)

func newGatedTEEHarness(t *testing.T) *gatedTEEHarness {
	t.Helper()
	return newGatedTEEHarnessWith(t, nil)
}

// newGatedTEEHarnessWith lets a test change the router models before the
// server is built.
func newGatedTEEHarnessWith(t *testing.T, mutate func(*config.RouterBackendConfig)) *gatedTEEHarness {
	t.Helper()
	return newGatedTEEHarnessFull(t, mutate, nil)
}

// newGatedTEEHarnessFull also lets a test change the whole config.
func newGatedTEEHarnessFull(t *testing.T, mutate func(*config.RouterBackendConfig), mutateCfg func(*config.Config)) *gatedTEEHarness {
	t.Helper()
	g := &gatedTEEHarness{t: t, block: make(chan struct{})}
	g.mode.Store("ok")
	g.gateHdr.Store("")
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	g.teeID = id
	teeConfig, _ := id.MarshalConfig()
	teeFP := ehbp.ConfigFingerprint(teeConfig)
	tee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == ehbp.KeysPath {
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
			return
		}
		g.teeCalls.Add(1)
		g.gateHdr.Store(r.Header.Get(gatedkey.HopHeader))
		if r.Header.Get(gatedkey.HopHeader) != "" && g.mode.Load().(string) != "noack" {
			w.Header().Set(gatedkey.AppliedHeader, gatedkey.AppliedValue)
		}
		_, respCtx, err := id.DecryptFullRequestBody(r, 1<<20)
		if err != nil {
			ehbp.WriteProblemKeyConfig(w, err.Error())
			return
		}
		mode := g.mode.Load().(string)
		if code, ok := strings.CutPrefix(mode, "code400:"); ok {
			writeJSONErrorBody(w, http.StatusBadRequest, code)
			return
		}
		if spec, ok := strings.CutPrefix(mode, "gatedend:"); ok {
			// A gated stream that ends with the given outcome trailers:
			// "gatedend:<outcome>:<released 1|0>:<u for usage trailers>".
			parts := strings.Split(spec, ":")
			w.Header().Add("Trailer", ehbpUsagePromptHdr)
			w.Header().Add("Trailer", ehbpUsageCompletionHdr)
			w.Header().Add("Trailer", gatedkey.OutcomeTrailer)
			w.Header().Add("Trailer", gatedkey.ReleasedTrailer)
			ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Errorf("encrypt: %v", err)
				return
			}
			ew.WriteHeader(http.StatusOK)
			_, _ = ew.Write([]byte(": keep-alive\n\n"))
			if parts[1] == "1" {
				_, _ = ew.Write([]byte(`data: {"choices":[{"delta":{"content":"GATED-PART"}}]}` + "\n\n"))
			}
			if parts[0] == gatedkey.OutcomeUnavailable || parts[0] == gatedkey.OutcomeCut {
				_, _ = ew.Write([]byte(`data: {"error":{"code":"stop"}}` + "\n\ndata: [DONE]\n\n"))
			}
			if parts[0] != gatedkey.OutcomeStreamError {
				_ = ew.Finish()
			} else {
				ew.Flush()
			}
			if parts[2] == "u" {
				w.Header().Set(ehbpUsagePromptHdr, "9")
				w.Header().Set(ehbpUsageCompletionHdr, "3")
			}
			w.Header().Set(gatedkey.OutcomeTrailer, parts[0])
			w.Header().Set(gatedkey.ReleasedTrailer, parts[1])
			return
		}
		switch mode {
		case "block":
			writeJSONErrorBody(w, http.StatusBadRequest, gatedkey.CodeContentPolicy)
			return
		case "plain400":
			writeJSONErrorBody(w, http.StatusBadRequest, "invalid_json")
			return
		case "safety503":
			writeJSONErrorBody(w, http.StatusServiceUnavailable, gatedkey.CodeSafetyUnavailable)
			return
		case "other503":
			writeJSONErrorBody(w, http.StatusServiceUnavailable, "upstream_unavailable")
			return
		case "plain500":
			writeJSONErrorBody(w, http.StatusInternalServerError, "server_error")
			return
		case "drop":
			// The connection closes with no answer: a transport error.
			panic(http.ErrAbortHandler)
		case "cutbefore", "cutafter":
			// A 200 that dies before (or after) its first content frame,
			// without the end-of-stream frame.
			ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
			if err != nil {
				t.Errorf("encrypt: %v", err)
				return
			}
			ew.WriteHeader(http.StatusOK)
			if mode == "cutafter" {
				_, _ = ew.Write([]byte(`{"id":"c","choices":[{"message":{"content":"GATED-PART"}}]}`))
			}
			ew.Flush()
			panic(http.ErrAbortHandler)
		case "slow":
			g.inFlight.Add(1)
			<-g.block
		}
		w.Header().Add("Trailer", ehbpUsagePromptHdr)
		w.Header().Add("Trailer", ehbpUsageCompletionHdr)
		ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
		if err != nil {
			t.Errorf("encrypt: %v", err)
			return
		}
		_, _ = ew.Write([]byte(`{"id":"c","choices":[{"message":{"content":"GATED-OK"}}]}`))
		_ = ew.Finish()
		w.Header().Set(ehbpUsagePromptHdr, "9")
		w.Header().Set(ehbpUsageCompletionHdr, "3")
	}))
	t.Cleanup(tee.Close)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			g.admits.Add(1)
			if st := int(g.admitStatus.Load()); st != 0 {
				writeJSON(w, st, map[string]any{"error": map[string]any{"type": "insufficient_quota", "code": "insufficient_balance", "message": "m"}})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_" + strconv.Itoa(int(g.admits.Load())), AccountID: "acct-gated", RequestID: "r",
				Model: gatedTestModel, NormalizedModel: gatedTestModel, Funding: "prepaid", Day: "2026-12-07", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			var c routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&c)
			g.closesMu.Lock()
			g.closes = append(g.closes, c)
			g.closesMu.Unlock()
			if g.closeFail.Load() {
				writeJSON(w, http.StatusInternalServerError, map[string]any{})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 0})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		default:
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				g.coordInference.Add(1)
			}
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.OperatorURL = coord.URL
	cfg.Proxy.TrustedCIDRs = []string{"127.0.0.0/8", "::1/128"}
	withMalibuReturnTo(&cfg)
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
	cfg.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
	route := func(id string) config.RouterBackendModelConfig {
		return config.RouterBackendModelConfig{ID: id, MaxOutputTokens: 1024, ContextWindow: 65536, EHBPEnabled: true, EHBPUpstreamURL: tee.URL}
	}
	gatedRoute := route(gatedTestModel)
	gatedRoute.Aliases = []string{gatedTestAlias}
	gatedRoute.Reasoning = true
	gatedRoute.SupportedReasoningEfforts = []string{"low", "medium", "high"}
	cfg.RouterBackend = config.RouterBackendConfig{
		Enabled: true, BaseURL: tee.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
		MaxConcurrency: 16, PerModelConcurrency: 16, BreakerFailureThreshold: 1, BreakerCooldownSeconds: 600,
		Models: []config.RouterBackendModelConfig{gatedRoute, route(unlistedTEEModel)},
	}
	if mutate != nil {
		mutate(&cfg.RouterBackend)
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	srv.gatedTEERouterOriginForTest = tee.URL
	gw := httptest.NewServer(srv.Handler())
	g.jnl = jnl
	t.Cleanup(func() {
		gw.Close()
		srv.StopBackgroundLoops()
		srv.DrainDemandTelemetry(context.Background())
		_ = jnl.Close()
		_ = store.Close()
	})
	g.srv, g.gw, g.store, g.dbPath, g.cfg = srv, gw, store, cfg.Storage.DBPath, cfg
	return g
}

func writeJSONErrorBody(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": code, "message": "m"}})
}

func (g *gatedTEEHarness) sealedChat(key, model string) (int, []byte) {
	g.t.Helper()
	return g.sealedChatKeysFrom(key, model, model)
}

// sealedChatKeysFrom seals to the keys published for keysModel and asks for
// model, so a model whose own key discovery is refused can still be sent.
func (g *gatedTEEHarness) sealedChatKeysFrom(key, model, keysModel string) (int, []byte) {
	g.t.Helper()
	tr, err := ehbp.NewTransport(g.gw.URL, ehbp.WithKeysQuery("model="+keysModel))
	if err != nil {
		g.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, g.gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ehbpModelHeader, model)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		g.t.Fatalf("sealed chat: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (g *gatedTEEHarness) lastClose() routedBillingCloseRequest {
	g.closesMu.Lock()
	defer g.closesMu.Unlock()
	if len(g.closes) == 0 {
		g.t.Fatal("no billing close")
	}
	return g.closes[len(g.closes)-1]
}

func TestGatedSealedChat(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)

	funnelBefore := g.srv.funnelMetrics.prometheus()

	// Allowed: sealed chat to the listed model, marked gated on the hop.
	code, body := g.sealedChat(gated, gatedTestModel)
	if code != http.StatusOK || !bytes.Contains(body, []byte("GATED-OK")) {
		t.Fatalf("gated sealed chat = %d %s", code, body)
	}
	if g.gateHdr.Load().(string) != "1" {
		t.Fatalf("tee-router did not see %s", gatedkey.HopHeader)
	}

	// Refused before billing: an unlisted TEE model and plaintext chat.
	admits, teeCalls := g.admits.Load(), g.teeCalls.Load()
	code, body = g.sealedChat(gated, unlistedTEEModel)
	if code != http.StatusForbidden || !bytes.Contains(body, []byte(errCodeGatedKeyForbidden)) {
		t.Fatalf("unlisted model = %d %s", code, body)
	}
	preq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+gatedTestModel+`","messages":[{"role":"user","content":"hi"}]}`))
	preq.Header.Set("Authorization", "Bearer "+gated)
	preq.Header.Set("Content-Type", "application/json")
	plain := httptest.NewRecorder()
	g.srv.Handler().ServeHTTP(plain, preq)
	if plain.Code != http.StatusForbidden {
		t.Fatalf("plaintext gated chat = %d %s", plain.Code, plain.Body.String())
	}
	assertErrorCode(t, plain.Body.String(), errCodeGatedKeyForbidden)
	if g.admits.Load() != admits || g.teeCalls.Load() != teeCalls {
		t.Fatal("a refused gated request reached billing or tee-router")
	}

	// No funnel (demand) metric moved for any gated request.
	if got := g.srv.funnelMetrics.prometheus(); got != funnelBefore {
		t.Fatalf("gated requests changed demand funnel metrics:\n%s\n---\n%s", funnelBefore, got)
	}

	// An ordinary key's request to the unlisted model is not marked gated.
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	if code, body := g.sealedChat(ordinary, unlistedTEEModel); code != http.StatusOK {
		t.Fatalf("ordinary sealed chat = %d %s", code, body)
	}
	if g.gateHdr.Load().(string) != "" {
		t.Fatal("ordinary request carried the gated hop header")
	}
}

// unsealedCloses returns the journaled routed closes, with the fields that
// differ per request (ids, time) cleared.
func (g *gatedTEEHarness) unsealedCloses() []journal.Record {
	g.t.Helper()
	scan, err := g.jnl.Scan()
	if err != nil {
		g.t.Fatal(err)
	}
	var out []journal.Record
	for _, rec := range scan.Unsealed {
		if rec.Effect != journal.EffectRoutedClose {
			continue
		}
		rec.RequestID, rec.RoutedHoldID, rec.WrittenAtUnixMS = "", "", 0
		out = append(out, rec)
	}
	return out
}

func TestGatedBlockPassesThroughAndClosesLikeAnUpstream400(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	// Closes fail, so each one is also written to the journal.
	g.closeFail.Store(true)

	g.mode.Store("plain400")
	code, body := g.sealedChat(gated, gatedTestModel)
	if code != http.StatusBadRequest || bytes.Contains(body, []byte("invalid_json")) {
		t.Fatalf("ordinary tee-router 400 = %d %s; want a scrubbed 400", code, body)
	}
	plainClose := g.lastClose()
	plainClose.HoldID = ""
	plainJournal := g.unsealedCloses()
	if len(plainJournal) != 1 {
		t.Fatalf("journaled closes = %d; want 1", len(plainJournal))
	}

	for _, c := range []string{gatedkey.CodeContentPolicy, gatedkey.CodeContextTooLong, gatedkey.CodeUnsupportedLanguage, gatedkey.CodeParameterUnsupported} {
		g.mode.Store("code400:" + c)
		code, body = g.sealedChat(gated, gatedTestModel)
		var e struct {
			Error struct {
				Code      string `json:"code"`
				Retryable *bool  `json:"retryable"`
			} `json:"error"`
		}
		if code != http.StatusBadRequest || json.Unmarshal(body, &e) != nil || e.Error.Code != c || e.Error.Retryable == nil || *e.Error.Retryable {
			t.Fatalf("%s: = %d %s; want 400 with the same code, not retryable", c, code, body)
		}
		blockClose := g.lastClose()
		blockClose.HoldID = ""
		if blockClose != plainClose {
			t.Fatalf("%s: close %+v differs from an upstream 400 close %+v", c, blockClose, plainClose)
		}
		if blockClose.PromptTokens != 0 || blockClose.CompletionTokens != 0 || blockClose.UseBound {
			t.Fatalf("%s: block was charged: %+v", c, blockClose)
		}
		recs := g.unsealedCloses()
		if last := recs[len(recs)-1]; !reflect.DeepEqual(last, plainJournal[0]) {
			t.Fatalf("%s: journal record %+v differs from an upstream 400's %+v", c, last, plainJournal[0])
		}
	}

	// The same 400 for an ordinary key is scrubbed, not passed through.
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	g.mode.Store("block")
	if code, body := g.sealedChat(ordinary, gatedTestModel); code != http.StatusBadRequest || bytes.Contains(body, []byte(gatedkey.CodeContentPolicy)) {
		t.Fatalf("ordinary key saw the gate code: %d %s", code, body)
	}
}

func TestGatedSafetyUnavailableSkipsBreaker(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)

	g.mode.Store("safety503")
	for i := 0; i < 3; i++ {
		code, body := g.sealedChat(gated, gatedTestModel)
		if code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(gatedkey.CodeSafetyUnavailable)) || !bytes.Contains(body, []byte(`"retryable":true`)) {
			t.Fatalf("safety 503 = %d %s", code, body)
		}
	}
	safetyClose := g.lastClose()
	// Breaker threshold is 1: had any counted, this would be refused.
	g.mode.Store("ok")
	if code, body := g.sealedChat(gated, gatedTestModel); code != http.StatusOK {
		t.Fatalf("after safety 503s = %d %s; breaker opened", code, body)
	}
	// Control: another tee-router 503 does count against the breaker.
	g.mode.Store("other503")
	if code, _ := g.sealedChat(gated, gatedTestModel); code != http.StatusBadGateway {
		t.Fatalf("other 503 = %d", code)
	}
	otherClose := g.lastClose()
	safetyClose.HoldID, otherClose.HoldID = "", ""
	if safetyClose != otherClose {
		t.Fatalf("safety 503 close %+v differs from another 503's %+v", safetyClose, otherClose)
	}
	g.mode.Store("ok")
	if code, _ := g.sealedChat(gated, gatedTestModel); code != http.StatusServiceUnavailable {
		t.Fatalf("control: breaker did not open after an ordinary 503 (status %d)", code)
	}
}

func TestGatedPerAccountConcurrencyLimit(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	g.mode.Store("slow")
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(g.block) }) }
	// Registered after the harness cleanup, so it runs first: a failing
	// check never leaves requests blocked while the servers shut down.
	t.Cleanup(release)
	var wg sync.WaitGroup
	codes := make([]int, gatedPerAccountConcurrency)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = g.sealedChat(gated, gatedTestModel)
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for g.inFlight.Load() < gatedPerAccountConcurrency {
		if time.Now().After(deadline) {
			t.Fatal("slow requests never reached tee-router")
		}
		time.Sleep(10 * time.Millisecond)
	}
	funnelBefore := g.srv.funnelMetrics.prometheus()
	code, body := g.sealedChat(gated, gatedTestModel)
	if code != http.StatusTooManyRequests || !bytes.Contains(body, []byte(errCodeGatedKeyConcurrencyLimit)) {
		t.Fatalf("over the limit = %d %s", code, body)
	}
	// A 429 is a funnel status; for a gated key it is not recorded.
	if got := g.srv.funnelMetrics.prometheus(); got != funnelBefore {
		t.Fatalf("gated 429 recorded a demand funnel metric:\n%s", got)
	}
	release()
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("slow request %d = %d", i, c)
		}
	}
	g.mode.Store("ok")
	if code, _ := g.sealedChat(gated, gatedTestModel); code != http.StatusOK {
		t.Fatalf("after release = %d", code)
	}
}

func TestGatedConcurrencyRelease(t *testing.T) {
	var g gatedConcurrency
	r1, ok1 := g.acquire("a")
	r2, ok2 := g.acquire("a")
	_, ok3 := g.acquire("a")
	rb, okb := g.acquire("b")
	if !ok1 || !ok2 || ok3 || !okb {
		t.Fatalf("acquire = %v %v %v %v", ok1, ok2, ok3, okb)
	}
	r1()
	r1() // idempotent
	if _, ok := g.acquire("a"); !ok {
		t.Fatal("slot not released")
	}
	r2()
	rb()
}

func TestSupportRedactionCoversGatedKeys(t *testing.T) {
	out, redacted := redactSupportSecrets("my key is " + unknownGatedKey + " thanks")
	if !redacted || strings.Contains(out, auth.GatedKeyMarker) {
		t.Fatalf("gated key not redacted: %q", out)
	}
}

func TestGatedResponseWithoutAppliedHeaderFailsClosed(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	g.mode.Store("noack")
	code, body := g.sealedChat(gated, gatedTestModel)
	if code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(gatedkey.CodeSafetyUnavailable)) || bytes.Contains(body, []byte("GATED-OK")) {
		t.Fatalf("response without %s = %d %s; want 503", gatedkey.AppliedHeader, code, body)
	}
	if c := g.lastClose(); c.PromptTokens != 0 || c.CompletionTokens != 0 || c.UseBound {
		t.Fatalf("unapplied response was charged: %+v", c)
	}
	// An ordinary key's response never needs the header: the fake sets it
	// only for gated requests, and TestGatedSealedChat's ordinary request
	// succeeds.
}

func TestGatedRouteMustBeTheTEERouterListener(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	// The configured route points somewhere other than the listener.
	g.srv.gatedTEERouterOriginForTest = "http://127.0.0.1:1"
	for name, key := range map[string]string{"gated": gated, "ordinary": ordinary} {
		code, body := g.sealedChat(key, gatedTestModel)
		if code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(errCodeTEERouteAbsent)) {
			t.Fatalf("%s key to a re-pointed listed model = %d %s; want 503", name, code, body)
		}
	}
	if g.admits.Load() != 0 || g.teeCalls.Load() != 0 {
		t.Fatal("a listed model was billed or forwarded to a route that is not the listener")
	}
	// Control: an unlisted model on the same route is not pinned.
	if code, body := g.sealedChat(ordinary, unlistedTEEModel); code != http.StatusOK {
		t.Fatalf("unlisted model = %d %s", code, body)
	}
	// Exact origin only.
	for _, raw := range []string{gatedkey.TEERouterOrigin + "/x", gatedkey.TEERouterOrigin + "?a=b", "http://u@127.0.0.1:18443", "https://127.0.0.1:18443", "http://localhost:18443"} {
		if (&Server{}).gatedRouteOrigin(config.RouterBackendModelConfig{EHBPUpstreamURL: raw}) {
			t.Fatalf("%s accepted as the tee-router listener", raw)
		}
	}
	for _, raw := range []string{gatedkey.TEERouterOrigin, gatedkey.TEERouterOrigin + "/"} {
		if !(&Server{}).gatedRouteOrigin(config.RouterBackendModelConfig{EHBPUpstreamURL: raw}) {
			t.Fatalf("%s refused as the tee-router listener", raw)
		}
	}
}

func TestGatedModelAliasesStaySealedTEE(t *testing.T) {
	g := newGatedTEEHarness(t)
	if g.cfg.Features.EHBP.TEESealedOnly {
		t.Fatal("harness must run with tee_sealed_only off")
	}
	for _, model := range []string{gatedTestModel, gatedTestAlias, strings.ToUpper(gatedTestModel)} {
		if !g.srv.modelRequiresSealedTEE(context.Background(), model) {
			t.Fatalf("%s not forced to its sealed TEE route with tee_sealed_only off", model)
		}
	}
	if g.srv.modelRequiresSealedTEE(context.Background(), unlistedTEEModel) {
		t.Fatal("control: an unlisted model was forced sealed with tee_sealed_only off")
	}
	// Reasoning-effort aliases, with and without a configured route.
	for _, srv := range []*Server{g.srv, {}} {
		if !srv.modelRequiresSealedTEE(context.Background(), gatedTestModel+"-high") {
			t.Fatalf("%s-high not forced sealed (route configured: %v)", gatedTestModel, srv.routerBackend != nil)
		}
	}
	// A plaintext request for the alias with an ordinary key is refused.
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+gatedTestModel+`-high","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+ordinary)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	g.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("plaintext %s-high = %d %s; want 400", gatedTestModel, rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), errCodeEHBPRequired)
	// Responses and Messages share the plaintext dispatch: aliases and
	// effort suffixes of a listed model are refused there too.
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"%s","input":"hi"}`},
		{"/v1/messages", `{"model":"%s","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		for _, model := range []string{gatedTestAlias, gatedTestModel + "-high"} {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(fmt.Sprintf(tc.body, model)))
			req.Header.Set("Authorization", "Bearer "+ordinary)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			g.srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errCodeEHBPRequired) {
				t.Fatalf("plaintext %s %s = %d %s; want 400 %s", tc.path, model, rec.Code, rec.Body.String(), errCodeEHBPRequired)
			}
		}
	}
	if g.admits.Load() != 0 || g.teeCalls.Load() != 0 {
		t.Fatal("plaintext alias request reached billing or tee-router")
	}
}

func TestGatedRequestsRecordNoFunnelMetric(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	g.admitStatus.Store(http.StatusPaymentRequired)

	before := g.srv.funnelMetrics.prometheus()
	if code, body := g.sealedChat(gated, gatedTestModel); code != http.StatusPaymentRequired {
		t.Fatalf("gated chat with a refused admit = %d %s", code, body)
	}
	if got := g.srv.funnelMetrics.prometheus(); got != before {
		t.Fatalf("gated 402 recorded a funnel metric:\n%s", got)
	}
	// Control: the same 402 for an ordinary key is recorded.
	if code, body := g.sealedChat(ordinary, gatedTestModel); code != http.StatusPaymentRequired {
		t.Fatalf("ordinary chat with a refused admit = %d %s", code, body)
	}
	if got := g.srv.funnelMetrics.prometheus(); got == before {
		t.Fatal("control: an ordinary 402 recorded no funnel metric")
	}
}

// Every code a gated request can receive is filed as retryable or
// permanent (the error-code guard sees only string literals).
func TestGatedCodesAreClassified(t *testing.T) {
	codes := []string{errCodeGatedKeyForbidden, errCodeGatedKeyConcurrencyLimit, errCodeTEERouteAbsent}
	for code := range gatedRefusalMessages {
		codes = append(codes, code)
	}
	for _, code := range codes {
		if gatewayRetryableByCode[code] == gatewayPermanentCodes[code] {
			t.Errorf("%s: retryable=%v permanent=%v; want exactly one", code, gatewayRetryableByCode[code], gatewayPermanentCodes[code])
		}
	}
	if !gatewayRetryable(gatedkey.CodeSafetyUnavailable) || !gatewayRetryable(errCodeGatedKeyConcurrencyLimit) {
		t.Error("safety_check_unavailable and the concurrency limit must be retryable")
	}
}

// A listed model configured as a route that is not a TEE route, or named in
// another case, never reaches another lane.
func TestGatedListedModelOnANonTEERoute(t *testing.T) {
	g := newGatedTEEHarnessWith(t, func(rb *config.RouterBackendConfig) {
		for i := range rb.Models {
			if rb.Models[i].ID == gatedTestModel {
				rb.Models[i].EHBPEnabled = false
				rb.Models[i].EHBPUpstreamURL = ""
			}
		}
	})
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	ordinary, _ := issueKey(t, g.store, g.cfg, account)
	for name, key := range map[string]string{"gated": gated, "ordinary": ordinary} {
		for _, model := range []string{gatedTestModel, strings.ToUpper(gatedTestModel), gatedTestAlias} {
			// Its own key discovery is refused (no TEE route), so seal to
			// another route's keys and ask for the listed model.
			code, body := g.sealedChatKeysFrom(key, model, unlistedTEEModel)
			if code == http.StatusOK {
				t.Fatalf("%s key, %s on a non-TEE route = 200 %s", name, model, body)
			}
			if name == "gated" && model == gatedTestAlias && code != http.StatusForbidden {
				t.Fatalf("gated key, alias = %d %s; want 403", code, body)
			}
			if !(name == "gated" && model == gatedTestAlias) && (code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte(errCodeTEERouteAbsent))) {
				t.Fatalf("%s key, %s on a non-TEE route = %d %s; want 503 %s", name, model, code, body, errCodeTEERouteAbsent)
			}
		}
	}
	if g.admits.Load() != 0 || g.teeCalls.Load() != 0 || g.coordInference.Load() != 0 {
		t.Fatalf("a listed model reached billing (%d), tee-router (%d) or the coordinator lane (%d)", g.admits.Load(), g.teeCalls.Load(), g.coordInference.Load())
	}
}

// An upper-case spelling of the listed model is served by its tee-router
// route for a gated key.
func TestGatedListedModelCaseVariant(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	code, body := g.sealedChat(gated, strings.ToUpper(gatedTestModel))
	if code == http.StatusOK && g.gateHdr.Load().(string) != "1" {
		t.Fatal("case variant served without the gated hop header")
	}
	if code != http.StatusOK && code != http.StatusForbidden && code != http.StatusBadRequest {
		t.Fatalf("case variant = %d %s", code, body)
	}
	if g.coordInference.Load() != 0 {
		t.Fatal("case variant reached the coordinator lane")
	}
}

// tee-router's gated outcome trailers label the billing close: a failed
// stream or an unavailable safety check is not recorded as completed.
func TestGatedStreamOutcomeLabelsClose(t *testing.T) {
	g := newGatedTEEHarness(t)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	gated, _ := issueGatedKey(t, g.store, g.cfg, account)
	for _, tc := range []struct {
		mode       string
		wantReason string
		wantComp   int64
	}{
		{"gatedend:ok:1:u", "completed", 3},
		{"gatedend:cut:0:u", "completed", 3},
		{"gatedend:unavailable:0:u", "gated_unavailable", 3},
		{"gatedend:stream_error:1:u", "stream_error_with_usage", 3},
		{"gatedend:stream_error:0:-", "upstream_stream_error", 0},
	} {
		g.mode.Store(tc.mode)
		if code, body := g.sealedChat(gated, gatedTestModel); code != http.StatusOK {
			t.Fatalf("%s = %d %s", tc.mode, code, body)
		}
		c := g.lastClose()
		if c.SettleReason != tc.wantReason || c.CompletionTokens != tc.wantComp {
			t.Errorf("%s: close reason %q completion %d; want %q %d", tc.mode, c.SettleReason, c.CompletionTokens, tc.wantReason, tc.wantComp)
		}
	}
}
