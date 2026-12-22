package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// busyWriteStore's Ping waits until release is closed, like a ping queued
// behind a long write.
type busyWriteStore struct {
	*sqlite.Store
	pings   atomic.Int64
	release chan struct{}
}

func (b *busyWriteStore) Ping(ctx context.Context) error {
	b.pings.Add(1)
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHealthzToleratesABusyWriteConnection(t *testing.T) {
	busy := &busyWriteStore{release: make(chan struct{})}
	var srv *Server
	h, _, _, _ := newTestHarness(t, fakeOAuth{}, func(s *Server) {
		srv = s
		busy.Store = s.store.(*sqlite.Store)
		s.store = busy
	})
	get := func(ctx context.Context) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil).WithContext(ctx))
		return rec.Code
	}

	// Eight checks wait for the same ping, which is answered after 1.5 s.
	time.AfterFunc(1500*time.Millisecond, func() { close(busy.release) })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code := get(context.Background()); code != http.StatusOK {
				t.Errorf("briefly busy: %d, want 200", code)
			}
		}()
	}
	wg.Wait()
	if n := busy.pings.Load(); n != 1 {
		t.Fatalf("pings queued on the write connection = %d, want 1", n)
	}

	// Never answered: the first check already says so, and a caller that
	// hangs up is not counted.
	busy.release = make(chan struct{})
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	get(gone)
	if code := get(context.Background()); code != http.StatusServiceUnavailable {
		t.Fatalf("stuck: %d, want 503", code)
	}
	srv.dbWrite.mu.Lock()
	ping := srv.dbWrite.current
	srv.dbWrite.mu.Unlock()
	close(busy.release)
	<-ping.done
	if code := get(context.Background()); code != http.StatusOK {
		t.Fatalf("free again: %d, want 200", code)
	}
	if out := srv.dbWritePrometheus(); !strings.Contains(out, "gateway_db_write_probe_busy_total 1\n") ||
		!strings.Contains(out, "gateway_db_write_conn_waits_total ") {
		t.Fatalf("metrics:\n%s", out)
	}
}

func TestDBWriteProbeReturnsThePingError(t *testing.T) {
	var p dbWriteProbe
	down := errors.New("db down")
	for i := 0; i < 2; i++ {
		if err := p.check(context.Background(), func(context.Context) error { return down }); !errors.Is(err, down) {
			t.Fatalf("err=%v, want the ping's", err)
		}
	}
	if err := p.check(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestBackgroundCheckpointMetricsAreExposed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := &Server{store: store}
	const series = "\ngateway_db_wal_checkpoint_runs_total 0\n"
	if out := srv.dbWritePrometheus(); strings.Contains(out, "gateway_db_wal") {
		t.Fatalf("WAL series without a background checkpointer:\n%s", out)
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 4000, 12288, nil); err != nil {
		t.Fatal(err)
	}
	if out := srv.dbWritePrometheus(); !strings.Contains(out, series) {
		t.Fatalf("missing %q in:\n%s", series, out)
	}
}
