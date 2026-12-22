package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// #419: when the coordinator cannot be reached every buyer surface answers
// the same neutral, retryable 503 and never names the component.
func TestUnreachableCoordinatorIsNeutralOnEverySurface(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial refused")
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		enableResponsesWithCoordinator(c)
		c.Coordinator.OperatorURL = "http://operator.test"
		c.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_neutral_503")

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/chat/completions", `{"model":"llama","messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/chat/completions", `{"model":"llama","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/responses", `{"model":"llama","input":"hi","store":false}`},
		{http.MethodPost, "/v1/responses", `{"model":"llama","stream":true,"input":"hi","store":false}`},
		{http.MethodPost, "/v1/messages", `{"model":"llama","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/messages", `{"model":"llama","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodGet, "/v1/models", ""},
		{http.MethodGet, "/v1/openrouter/models", ""},
		{http.MethodGet, "/v1/rate-card", ""},
		{http.MethodGet, "/v1/stats/overview", ""},
		{http.MethodGet, "/v1/sticky", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status=%d body=%s, want 503", tc.path, tc.body, rec.Code, body)
			continue
		}
		if strings.Contains(strings.ToLower(body), "coordinator") {
			t.Errorf("%s: names an internal component: %s", tc.path, body)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s: no Retry-After", tc.path)
		}
		var got struct {
			Type  string `json:"type"`
			Error struct {
				Type      string `json:"type"`
				Code      string `json:"code"`
				Message   string `json:"message"`
				Retryable bool   `json:"retryable"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Errorf("%s: decode %s: %v", tc.path, body, err)
			continue
		}
		wantType := "service_unavailable"
		if tc.path == "/v1/messages" {
			wantType = "overloaded_error"
			if got.Type != "error" {
				t.Errorf("not an Anthropic error object: %s", body)
			}
		}
		if got.Error.Code != serviceUnavailableCode || got.Error.Message != serviceUnavailableMessage ||
			got.Error.Type != wantType || !got.Error.Retryable {
			t.Errorf("%s: unexpected error %s", tc.path, body)
		}
	}
}

// The internal reason stays in the logs, but a buyer that hung up is not
// logged as an outage.
func TestServiceUnavailableLogsInternalReason(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	req := httptest.NewRequest(http.MethodGet, "/v1/sticky", nil)
	writeServiceUnavailable(httptest.NewRecorder(), req, writeError)
	if !strings.Contains(logs.String(), "reason=coordinator_unavailable") {
		t.Fatalf("internal reason not logged: %q", logs.String())
	}

	logs.Reset()
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	rec := httptest.NewRecorder()
	writeServiceUnavailable(rec, req.WithContext(ctx), writeError)
	if logs.Len() != 0 || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d logs=%q, want 503 and no log", rec.Code, logs.String())
	}
}

// Buyer error text is passed to an error writer, returned next to a status,
// or set as Message. None of those literals may name the coordinator.
func TestBuyerErrorLiteralsDoNotNameCoordinator(t *testing.T) {
	fset, files := parsePackageFiles(t)
	check := func(n ast.Node) {
		lit, ok := n.(*ast.BasicLit)
		if ok && lit.Kind == token.STRING && strings.Contains(strings.ToLower(lit.Value), "coordinator") {
			t.Errorf("%s: buyer error literal %s names an internal component", fset.Position(lit.Pos()), lit.Value)
		}
	}
	mentionsStatus := func(exprs []ast.Expr) bool {
		for _, e := range exprs {
			if sel, ok := e.(*ast.SelectorExpr); ok && strings.HasPrefix(sel.Sel.Name, "Status") {
				return true
			}
		}
		return false
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				name := ""
				switch fn := n.Fun.(type) {
				case *ast.Ident:
					name = fn.Name
				case *ast.SelectorExpr:
					name = fn.Sel.Name
				}
				if !strings.HasPrefix(name, "write") && !strings.HasPrefix(name, "proxyPublic") {
					return true
				}
				for _, arg := range n.Args {
					check(arg)
				}
			case *ast.ReturnStmt:
				if mentionsStatus(n.Results) {
					for _, res := range n.Results {
						check(res)
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Message" {
					check(n.Value)
				}
			}
			return true
		})
	}
}
