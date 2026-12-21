package main

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	envWriteStall = "MACPROVIDER_GATEWAY_WRITE_STALL_SECONDS"
	// defaultWriteStall bounds how long one write to a client may block. It
	// is a per-write bound, not a response bound: a stream that keeps
	// writing (tokens or keepalives) can run for as long as it needs.
	defaultWriteStall = 120 * time.Second
	maxWriteStall     = time.Hour
	// writeDeadlineChunk splits large writes so each chunk gets a fresh
	// deadline: a slow but steady reader is not cut, while one that stops
	// reading is cut within one stall window.
	writeDeadlineChunk = 64 << 10
	// maxWriteDeadlineArmInterval throttles SetWriteDeadline netpoll timer
	// updates on busy SSE streams while keeping stall detection accurate
	// within 1s (or stall/4 for shorter stall windows in tests).
	maxWriteDeadlineArmInterval = time.Second
)

func writeDeadlineArmInterval(stall time.Duration) time.Duration {
	if stall <= 0 {
		return 0
	}
	interval := stall / 4
	if interval > maxWriteDeadlineArmInterval {
		interval = maxWriteDeadlineArmInterval
	}
	return interval
}

// resolveWriteStall reads the per-write stall bound from the flag (preferred)
// or the environment. Empty means the default; "0" turns the protection off.
func resolveWriteStall(flagValue string, getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(flagValue)
	if raw == "" {
		raw = strings.TrimSpace(getenv(envWriteStall))
	}
	if raw == "" {
		return defaultWriteStall, nil
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs < 0 || secs > int(maxWriteStall/time.Second) {
		return 0, fmt.Errorf("write stall %q: must be 0-%d seconds (0 disables)", raw, int(maxWriteStall/time.Second))
	}
	return time.Duration(secs) * time.Second, nil
}

// withWriteStallDeadline protects the server from clients that stop reading
// without closing their connection. http.Server.WriteTimeout would bound the
// whole response and cut legitimate long streams, so instead every Write and
// Flush first moves the connection's write deadline to now+stall. A write
// that cannot make progress for stall fails; net/http then cancels the
// request context, so the handler's normal client-gone path runs.
//
// The gateway serves HTTP/1.1 only, where a write deadline is per
// connection and one request runs on it at a time. Writers that do not
// support deadlines (tests' recorders) make arming a no-op.
//
// A handler that sets its own write deadline through http.ResponseController
// keeps it: from then on this wrapper leaves the deadline alone (clearing it
// with the zero time hands control back).
func withWriteStallDeadline(next http.Handler, stall time.Duration) http.Handler {
	if stall <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &stallDeadlineWriter{
			ResponseWriter: w,
			rc:             http.NewResponseController(w),
			stall:          stall,
			armInterval:    writeDeadlineArmInterval(stall),
			startedAt:      time.Now(),
		}
		// The connection may carry a stale deadline from an earlier request
		// on the same keep-alive connection.
		sw.arm()
		defer func() {
			// Bound net/http's final flush after the handler returns. A
			// hijacked connection belongs to the handler, so leave it alone.
			if !sw.owned.Load() && !sw.hijacked.Load() {
				sw.arm()
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

type stallDeadlineWriter struct {
	http.ResponseWriter
	rc          *http.ResponseController
	stall       time.Duration
	armInterval time.Duration
	startedAt   time.Time
	lastArmedNS atomic.Int64 // monotonic offset from startedAt + 1 (0 = never armed)
	owned       atomic.Bool
	hijacked    atomic.Bool
}

// Hijack is exposed so the wrapper knows to stop touching the connection.
func (w *stallDeadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.rc.Hijack()
	if err == nil {
		w.hijacked.Store(true)
	}
	return conn, rw, err
}

// arm is a no-op once the handler owns the deadline. Calls inside armInterval
// are skipped to avoid resetting netpoll timers twice per SSE token while
// keeping stall enforcement accurate within armInterval.
func (w *stallDeadlineWriter) arm() {
	if w.owned.Load() || w.hijacked.Load() {
		return
	}
	now := time.Now()
	if w.startedAt.IsZero() {
		w.startedAt = now
	}
	nowOff := int64(now.Sub(w.startedAt)) + 1
	if w.armInterval > 0 {
		if last := w.lastArmedNS.Load(); last != 0 && nowOff-last < int64(w.armInterval) {
			return
		}
	}
	w.lastArmedNS.Store(nowOff)
	_ = w.rc.SetWriteDeadline(now.Add(w.stall))
}

func (w *stallDeadlineWriter) Write(p []byte) (int, error) {
	if w.owned.Load() || len(p) == 0 {
		// An empty write still commits the status and headers.
		w.arm()
		return w.ResponseWriter.Write(p)
	}
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > writeDeadlineChunk {
			chunk = chunk[:writeDeadlineChunk]
		}
		w.arm()
		n, err := w.ResponseWriter.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func (w *stallDeadlineWriter) Flush() { _ = w.FlushError() }

func (w *stallDeadlineWriter) FlushError() error {
	w.arm()
	return w.rc.Flush()
}

// SetWriteDeadline is found by http.ResponseController before Unwrap, so a
// handler's explicit deadline lands here.
func (w *stallDeadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.owned.Store(!deadline.IsZero())
	if deadline.IsZero() {
		now := time.Now()
		deadline = now.Add(w.stall)
		w.lastArmedNS.Store(int64(now.Sub(w.startedAt)) + 1)
	}
	return w.rc.SetWriteDeadline(deadline)
}

func (w *stallDeadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
