package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/providerevents"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func TestCoordinatorHTTPShutdownDeadlineClosesConnectionsAndStores(t *testing.T) {
	req, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer req.Close()
	if _, err := billing.NewStore(req.DB()); err != nil {
		t.Fatal(err)
	}
	events, err := providerevents.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	var servers []*httptest.Server
	var done []chan struct{}
	for range 2 {
		entered, finished := make(chan struct{}), make(chan struct{})
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
			close(finished)
		}))
		t.Cleanup(s.Close)
		servers = append(servers, s)
		done = append(done, finished)
		go func() {
			resp, err := s.Client().Get(s.URL)
			if err == nil {
				resp.Body.Close()
			}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("handler never entered")
		}
	}
	code := func() int {
		defer req.Close()
		defer events.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		exitCode := 0
		// The provider gets the shared deadline already exhausted by the buyer.
		for i, s := range servers {
			err := shutdownHTTPServer(ctx, s.Config, []string{"buyer", "provider"}[i], zerolog.Nop())
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("server %d: got %v", i, err)
			}
			if err != nil {
				exitCode = 1
			}
			select {
			case <-done[i]:
			case <-time.After(2 * time.Second):
				t.Errorf("server %d: active connection survived Close", i)
			}
		}
		return exitCode
	}()
	if code != 1 {
		t.Fatalf("exit status = %d", code)
	}
	if err := req.DB().Ping(); err == nil {
		t.Fatal("request log / shared billing DB still open")
	}
	// Closed connection-event store must reject a DB operation.
	if err := events.ReconcileBounds(context.Background()); err == nil {
		t.Fatal("connection-event DB still open")
	}
}

func TestCoordinatorHTTPShutdownCleanDrain(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shutdownHTTPServer(ctx, s.Config, "buyer", zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
}

// The runtime test exercises real HTTP and SQLite. This guard links it to the
// production exit boundary: the old signal branch terminated before defers ran.
func TestCoordinatorHTTPShutdownProductionCleanupBoundary(t *testing.T) {
	data, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "os.Exit(runCoordinator())") {
		t.Fatal("process must exit after cleanup-owning runner returns")
	}
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", data, 0)
	if err != nil {
		t.Fatal(err)
	}
	var runner *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "runCoordinator" {
			runner = fn
		}
	}
	if runner == nil {
		t.Fatal("missing cleanup-owning runner")
	}
	closed := map[string]bool{}
	var shutdown *ast.CommClause
	ast.Inspect(runner, func(n ast.Node) bool {
		if d, ok := n.(*ast.DeferStmt); ok {
			ast.Inspect(d, func(n ast.Node) bool {
				if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Close" {
					if name, ok := s.X.(*ast.Ident); ok {
						closed[name.Name] = true
					}
				}
				return true
			})
		}
		if c, ok := n.(*ast.CommClause); ok && c.Comm != nil {
			ast.Inspect(c.Comm, func(n ast.Node) bool {
				if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "term" {
					shutdown = c
				}
				return true
			})
		}
		return true
	})
	for _, name := range []string{"tokenStore", "reqLogStore", "moneyCheckpointDB", "routeSnapshotDB", "routeSnapshotJournalDB", "routeSnapshotJournalCheckpointDB", "auditStore", "settlementReceiptAuditStore", "connectionEventStore", "billingReadStore", "statsPools", "rewardsDB", "onboardingStore", "relayBlindStore", "mdaStore"} {
		if !closed[name] {
			t.Errorf("missing deferred close: %s", name)
		}
	}
	if shutdown == nil {
		t.Fatal("missing signal branch")
	}
	drains := 0
	ast.Inspect(shutdown, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && (s.Sel.Name == "Exit" || s.Sel.Name == "Fatal") {
			t.Errorf("shutdown bypasses cleanup with %s", s.Sel.Name)
		}
		if c, ok := n.(*ast.CallExpr); ok {
			if name, ok := c.Fun.(*ast.Ident); ok && name.Name == "shutdownHTTPServer" {
				drains++
			}
		}
		return true
	})
	// Provider, buyer and (when listen.internal_port is set) internal.
	if drains != 3 {
		t.Fatalf("expected the provider, buyer and internal HTTP drains, got %d", drains)
	}
	var baseCtxWired, cancelCalled bool
	ast.Inspect(runner, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if name, ok := c.Fun.(*ast.Ident); ok && name.Name == "setServerBaseContext" {
				baseCtxWired = true
			}
		}
		return true
	})
	ast.Inspect(shutdown, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if name, ok := c.Fun.(*ast.Ident); ok {
				if name.Name == "cancelHTTPRequests" {
					cancelCalled = true
				}
				if name.Name == "drainPacedRefusals" || name.Name == "waitChanOrContext" {
					for _, arg := range c.Args {
						if id, ok := arg.(*ast.Ident); ok && id.Name == "httpCtx" {
							t.Errorf("%s must not reuse the HTTP shutdown context", name.Name)
						}
					}
				}
			}
		}
		return true
	})
	if !baseCtxWired {
		t.Fatal("HTTP servers must bind BaseContext via setServerBaseContext")
	}
	if !cancelCalled {
		t.Fatal("shutdown signal branch must cancel HTTP request BaseContext")
	}
}

func TestHTTPDrainGrace(t *testing.T) {
	cases := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{0, 0},
		{-time.Second, 0},
		{30 * time.Second, 5 * time.Second},
		{60 * time.Second, 5 * time.Second},
		{5 * time.Second, 5 * time.Second / 6},
		{600 * time.Millisecond, 100 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := httpDrainGrace(tc.timeout); got != tc.want {
			t.Errorf("httpDrainGrace(%s) = %s, want %s", tc.timeout, got, tc.want)
		}
	}
}

func TestCoordinatorHTTPShutdownGraceCancelsLongLivedRequests(t *testing.T) {
	httpBaseCtx, cancelHTTPRequests := context.WithCancel(context.Background())
	defer cancelHTTPRequests()

	fastEntered := make(chan struct{})
	fastDone := make(chan error, 1)
	streamEntered := make(chan struct{})
	streamDone := make(chan error, 1)
	internalEntered := make(chan struct{})
	providerEntered := make(chan struct{})

	newServer := func(h http.Handler) *httptest.Server {
		s := httptest.NewUnstartedServer(h)
		setServerBaseContext(s.Config, httpBaseCtx)
		s.Start()
		t.Cleanup(s.Close)
		return s
	}

	buyerMux := http.NewServeMux()
	buyerMux.HandleFunc("/fast", func(w http.ResponseWriter, r *http.Request) {
		close(fastEntered)
		time.Sleep(40 * time.Millisecond)
		fastDone <- r.Context().Err()
		w.WriteHeader(http.StatusOK)
	})
	buyerMux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(streamEntered)
		<-r.Context().Done()
		streamDone <- r.Context().Err()
	})
	buyerSrv := newServer(buyerMux)
	internalSrv := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(internalEntered)
		<-r.Context().Done()
	}))
	providerSrv := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(providerEntered)
		<-r.Context().Done()
	}))

	client := &http.Client{}
	go func() {
		if resp, err := client.Get(buyerSrv.URL + "/fast"); err == nil {
			resp.Body.Close()
		}
	}()
	go func() {
		if resp, err := client.Get(buyerSrv.URL + "/stream"); err == nil {
			resp.Body.Close()
		}
	}()
	go func() {
		if resp, err := client.Get(internalSrv.URL); err == nil {
			resp.Body.Close()
		}
	}()
	go func() {
		if resp, err := client.Get(providerSrv.URL); err == nil {
			resp.Body.Close()
		}
	}()

	for name, ch := range map[string]chan struct{}{
		"fast":     fastEntered,
		"stream":   streamEntered,
		"internal": internalEntered,
		"provider": providerEntered,
	} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s handler never entered", name)
		}
	}

	timeout := 2 * time.Second
	httpGrace := httpDrainGrace(timeout)
	httpCtx, httpCancel := context.WithTimeout(context.Background(), timeout)
	defer httpCancel()

	start := time.Now()
	var httpDrained atomic.Bool
	cancelTimer := time.AfterFunc(httpGrace, func() {
		if httpDrained.Load() {
			return
		}
		cancelHTTPRequests()
	})
	var wg sync.WaitGroup
	var failed atomic.Bool
	for _, item := range []struct {
		name string
		srv  *http.Server
	}{
		{"buyer", buyerSrv.Config},
		{"internal", internalSrv.Config},
		{"provider", providerSrv.Config},
	} {
		wg.Add(1)
		go func(name string, srv *http.Server) {
			defer wg.Done()
			if err := shutdownHTTPServer(httpCtx, srv, name, zerolog.Nop()); err != nil {
				failed.Store(true)
			}
		}(item.name, item.srv)
	}
	wg.Wait()
	httpDrained.Store(true)
	cancelTimer.Stop()
	cancelHTTPRequests()
	elapsed := time.Since(start)

	if failed.Load() {
		t.Fatalf("expected clean exitCode=0 shutdown, got failure after %s", elapsed)
	}
	if elapsed >= timeout {
		t.Fatalf("shutdown took %s, expected well below hard timeout %s", elapsed, timeout)
	}
	if err := <-fastDone; err != nil {
		t.Fatalf("fast request should finish during grace without cancellation, got %v", err)
	}
	if err := <-streamDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("stream request context err = %v, want context.Canceled", err)
	}
}

func TestWaitChanOrContextPrefersClosedChannelAndFreshBudget(t *testing.T) {
	closedCh := make(chan struct{})
	close(closedCh)
	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()

	for range 64 {
		if !waitChanOrContext(closedCh, expiredCtx) {
			t.Fatal("already-closed channel must win even when context is already expired")
		}
	}

	openCh := make(chan struct{})
	if waitChanOrContext(openCh, expiredCtx) {
		t.Fatal("open channel must report timeout when context is expired")
	}

	freshCtx, freshCancel := context.WithTimeout(context.Background(), time.Second)
	defer freshCancel()
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(openCh)
	}()
	if !waitChanOrContext(openCh, freshCtx) {
		t.Fatal("fresh post-HTTP cleanup context should allow pending drain channel to finish")
	}
}
