package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestResolveWriteStall(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == envWriteStall {
				return v
			}
			return ""
		}
	}
	cases := []struct {
		flag, env string
		want      time.Duration
		wantErr   bool
	}{
		{want: defaultWriteStall},
		{env: "60", want: 60 * time.Second},
		{flag: "30", env: "60", want: 30 * time.Second},
		{env: "0", want: 0},
		{flag: "3600", want: time.Hour},
		{flag: "3601", wantErr: true},
		{env: "-1", wantErr: true},
		{env: "60s", wantErr: true},
		{env: "9223372037", wantErr: true},
	}
	for _, tc := range cases {
		got, err := resolveWriteStall(tc.flag, env(tc.env))
		if tc.wantErr != (err != nil) || (!tc.wantErr && got != tc.want) {
			t.Fatalf("flag=%q env=%q: got %v, %v", tc.flag, tc.env, got, err)
		}
	}
}

func TestResolveRuntimeOptionsRejectsOverflowingDrain(t *testing.T) {
	for _, raw := range []string{"18446744074", "9223372037"} {
		if _, err := resolveRuntimeOptions("", "", raw, "", envMap(nil)); err == nil {
			t.Fatalf("drain %q accepted", raw)
		}
	}
}

// startStallServer serves h behind withWriteStallDeadline on loopback, with
// small socket buffers so a client that stops reading blocks writes quickly.
func startStallServer(t *testing.T, stall time.Duration, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(ln.Addr().String(), withWriteStallDeadline(h, stall))
	srv.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetWriteBuffer(8 << 10)
			}
		}
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func dialNoRead(t *testing.T, addr, path string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.(*net.TCPConn).SetReadBuffer(8 << 10)
	t.Cleanup(func() { _ = c.Close() })
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	return c
}

// writeUntilError writes 64 KiB at a time until a write fails or limit passes.
func writeUntilError(w http.ResponseWriter, limit time.Duration) error {
	buf := []byte(strings.Repeat("x", 64<<10))
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, err := w.Write(buf); err != nil {
			return err
		}
		w.(http.Flusher).Flush()
	}
	return errors.New("no write error before limit")
}

func TestWriteStallCutsAClientThatStopsReading(t *testing.T) {
	type result struct {
		err     error
		elapsed time.Duration
		ctxDone bool
	}
	done := make(chan result, 1)
	addr := startStallServer(t, 300*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		err := writeUntilError(w, 20*time.Second)
		select {
		case <-r.Context().Done():
			done <- result{err, time.Since(start), true}
		case <-time.After(2 * time.Second):
			done <- result{err, time.Since(start), false}
		}
	})
	dialNoRead(t, addr, "/")
	select {
	case res := <-done:
		if res.err == nil || res.elapsed > 10*time.Second {
			t.Fatalf("write err=%v after %v; want a timeout within a few stall windows", res.err, res.elapsed)
		}
		if !res.ctxDone {
			t.Fatal("request context not cancelled after the write timed out")
		}
	case <-time.After(25 * time.Second):
		t.Fatal("handler still blocked on a client that stopped reading")
	}
}

func TestWriteStallAllowsIdleGapsAndSlowSteadyReaders(t *testing.T) {
	// The stall is generous against delayed ACKs on the tiny test socket
	// buffers; the reader still takes well over one stall window in total.
	const stall = 2 * time.Second
	const total = 4 << 20
	addr := startStallServer(t, stall, func(w http.ResponseWriter, r *http.Request) {
		// An idle gap longer than the stall window (a long prefill) must not
		// fail the next write.
		time.Sleep(stall + 500*time.Millisecond)
		if _, err := w.Write([]byte("start\n")); err != nil {
			t.Errorf("write after idle gap: %v", err)
			return
		}
		w.(http.Flusher).Flush()
		// One large write: chunking re-arms the deadline as the reader drains.
		if _, err := w.Write([]byte(strings.Repeat("y", total))); err != nil {
			t.Errorf("large write to a steady reader: %v", err)
		}
	})
	c := dialNoRead(t, addr, "/")
	br := bufio.NewReaderSize(c, 4<<10)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 4<<10)
	got := 0
	start := time.Now()
	for {
		n, err := resp.Body.Read(buf)
		got += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got, err)
		}
		time.Sleep(2 * time.Millisecond) // a slow reader: over 2 s for 4 MiB
	}
	if got != len("start\n")+total {
		t.Fatalf("read %d bytes, want %d", got, len("start\n")+total)
	}
	if time.Since(start) < stall {
		t.Fatalf("test did not run longer than one stall window")
	}
}

func TestWriteStallHonoursAHandlerDeadline(t *testing.T) {
	const stall = 200 * time.Millisecond
	done := make(chan time.Duration, 1)
	addr := startStallServer(t, stall, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = writeUntilError(w, 20*time.Second)
		done <- time.Since(start)
	})
	dialNoRead(t, addr, "/")
	select {
	case elapsed := <-done:
		if elapsed < 1500*time.Millisecond || elapsed > 10*time.Second {
			t.Fatalf("write failed after %v; want the handler's own 2 s deadline, not the %v stall", elapsed, stall)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("handler deadline not applied")
	}
}

func TestWriteStallKeepAliveReuseAfterIdle(t *testing.T) {
	const stall = 200 * time.Millisecond
	addr := startStallServer(t, stall, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	c := dialNoRead(t, addr, "/")
	br := bufio.NewReader(c)
	for i := 0; i < 2; i++ {
		if i > 0 {
			time.Sleep(3 * stall) // the previous deadline has long passed
			if _, err := fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "ok" {
			t.Fatalf("request %d body %q", i, body)
		}
	}
}

func TestWriteStallDisabledReturnsHandlerUnchanged(t *testing.T) {
	h := http.NewServeMux()
	if got := withWriteStallDeadline(h, 0); got != http.Handler(h) {
		t.Fatal("stall 0 must not wrap the handler")
	}
}

func TestWriteStallEmptyWriteCommitsHeaders(t *testing.T) {
	addr := startStallServer(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(nil)
		w.Header().Set("X-Late", "1")
		w.WriteHeader(http.StatusInternalServerError)
	})
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Late") != "" {
		t.Fatalf("status %d X-Late=%q; an empty write must commit 200 as net/http does", resp.StatusCode, resp.Header.Get("X-Late"))
	}
}

func TestWriteStallLeavesHijackedConnectionsAlone(t *testing.T) {
	const stall = 200 * time.Millisecond
	result := make(chan error, 1)
	addr := startStallServer(t, stall, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			result <- err
			return
		}
		go func() {
			defer conn.Close()
			time.Sleep(3 * stall) // past any deadline the wrapper could have set
			_, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			result <- err
		}()
	})
	c := dialNoRead(t, addr, "/")
	if err := <-result; err != nil {
		t.Fatalf("write on hijacked connection: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body %q", body)
	}
}

type countingDeadlineWriter struct {
	header http.Header
	calls  int
}

func (w *countingDeadlineWriter) Header() http.Header         { return w.header }
func (w *countingDeadlineWriter) WriteHeader(int)             {}
func (w *countingDeadlineWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *countingDeadlineWriter) Flush()                      {}
func (w *countingDeadlineWriter) SetWriteDeadline(time.Time) error {
	w.calls++
	return nil
}

func TestWriteStallArmThrottled(t *testing.T) {
	base := &countingDeadlineWriter{header: make(http.Header)}
	sw := &stallDeadlineWriter{
		ResponseWriter: base,
		rc:             http.NewResponseController(base),
		stall:          120 * time.Second,
		armInterval:    writeDeadlineArmInterval(120 * time.Second),
		startedAt:      time.Now(),
	}
	if sw.armInterval != time.Second {
		t.Fatalf("armInterval = %s, want 1s", sw.armInterval)
	}
	for i := 0; i < 200; i++ {
		if _, err := sw.Write([]byte("data: hi\n\n")); err != nil {
			t.Fatal(err)
		}
		sw.Flush()
	}
	if base.calls != 1 {
		t.Fatalf("SetWriteDeadline calls = %d for 200 rapid token writes+flushes, want 1", base.calls)
	}
	// Simulate armInterval having elapsed; next write must re-arm once.
	sw.startedAt = sw.startedAt.Add(-2 * time.Second)
	if _, err := sw.Write([]byte("data: next\n\n")); err != nil {
		t.Fatal(err)
	}
	if base.calls != 2 {
		t.Fatalf("SetWriteDeadline calls = %d after interval elapsed, want 2", base.calls)
	}
}
