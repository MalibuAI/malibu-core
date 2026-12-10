package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// freeAddr returns a loopback address with nothing listening on it.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func testRetryClient(urls ...string) (*http.Client, *coordinatorRetryTransport) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DisableKeepAlives = true
	rt := newCoordinatorRetryTransport(base, urls...)
	return &http.Client{Transport: rt}, rt
}

func TestCoordinatorRetryRidesOutARestartOnRefusedConnections(t *testing.T) {
	addr := freeAddr(t)
	var hits atomic.Int32
	var gotBody atomic.Value
	client, _ := testRetryClient("http://" + addr)

	// The coordinator comes back ~300ms after the first refused dial.
	go func() {
		time.Sleep(300 * time.Millisecond)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			b, _ := io.ReadAll(r.Body)
			gotBody.Store(string(b))
			w.WriteHeader(http.StatusOK)
		})}
		t.Cleanup(func() { _ = srv.Close() })
		_ = srv.Serve(ln)
	}()

	// Admit is NOT idempotent, but a refused dial never reached the server.
	resp, err := client.Post("http://"+addr+"/internal/routed-billing/admit", "application/json", bytes.NewReader([]byte(`{"request_id":"r1"}`)))
	if err != nil {
		t.Fatalf("admit across a restart failed: %v", err)
	}
	resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("server hits=%d want exactly 1", hits.Load())
	}
	if got, _ := gotBody.Load().(string); got != `{"request_id":"r1"}` {
		t.Fatalf("replayed body=%q", got)
	}
}

func TestCoordinatorRetryGivesUpAfterBudget(t *testing.T) {
	addr := freeAddr(t)
	client, rt := testRetryClient("http://" + addr)
	rt.budget = 250 * time.Millisecond
	start := time.Now()
	_, err := client.Get("http://" + addr + "/healthz")
	if err == nil {
		t.Fatal("expected an error with nothing listening")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("retry ran %s, past its budget", elapsed)
	}
}

// brokenServer accepts, reads the request, then closes without a response.
func brokenServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			buf := make([]byte, 4096)
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = conn.Read(buf)
			_ = conn.Close()
		}
	}()
	return ln.Addr().String(), &hits
}

func TestCoordinatorRetryOnBrokenConnectionOnlyForIdempotentCalls(t *testing.T) {
	addr, hits := brokenServer(t)
	client, rt := testRetryClient("http://" + addr)
	rt.budget = 500 * time.Millisecond

	// Admit: possibly processed, replay would conflict → exactly one attempt.
	if _, err := client.Post("http://"+addr+"/internal/routed-billing/admit", "application/json", strings.NewReader(`{}`)); err == nil {
		t.Fatal("admit against a broken server succeeded")
	}
	if got := hits.Swap(0); got != 1 {
		t.Fatalf("admit attempts=%d want 1 (must not replay a possibly-processed admit)", got)
	}
	// Close: idempotent per hold_id → retried within the budget.
	if _, err := client.Post("http://"+addr+"/internal/routed-billing/close", "application/json", strings.NewReader(`{}`)); err == nil {
		t.Fatal("close against a broken server succeeded")
	}
	if got := hits.Swap(0); got < 2 {
		t.Fatalf("close attempts=%d want >=2", got)
	}
}

func TestCoordinatorRetryPassesThroughOtherHostsAndResponses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	// A 503 response is a response: never retried here.
	client, _ := testRetryClient(srv.URL)
	resp, err := client.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1", hits.Load())
	}
	// A non-coordinator host is never retried, even on a refused dial.
	other := freeAddr(t)
	client, rt := testRetryClient(srv.URL)
	var sleeps atomic.Int32
	rt.sleep = func(<-chan struct{}, time.Duration) bool { sleeps.Add(1); return true }
	if _, err := client.Get("http://" + other + "/v1/models"); err == nil {
		t.Fatal("expected refused dial")
	}
	if sleeps.Load() != 0 {
		t.Fatalf("non-coordinator host was retried %d times", sleeps.Load())
	}
}

func TestCoordinatorRetryClassifiesServerClosedIdleAsBroken(t *testing.T) {
	// net/http's unexported errServerClosedIdle: ambiguous, like EOF.
	idle := errors.New("http: server closed idle connection")
	closeReq, _ := http.NewRequest(http.MethodPost, "http://coord/internal/routed-billing/close", nil)
	admitReq, _ := http.NewRequest(http.MethodPost, "http://coord/internal/routed-billing/admit", nil)
	if !coordinatorRetryable(closeReq, idle) {
		t.Fatal("idempotent close not retried after the server closed an idle connection")
	}
	if coordinatorRetryable(admitReq, idle) {
		t.Fatal("admit retried after an ambiguous idle-connection close")
	}
}
