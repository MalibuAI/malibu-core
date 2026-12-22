package router

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// dbWriteWait is how long /healthz waits for the single write connection. A
// prune batch or a WAL checkpoint can hold it for a second or two while
// requests only wait. The ping takes no write lock: it does not notice writes
// that fail because another process holds SQLite's lock.
const dbWriteWait = 4 * time.Second

// dbWriteProbe checks that the write connection answers. At most one ping
// is queued for it at a time, however many /healthz requests arrive.
type dbWriteProbe struct {
	mu      sync.Mutex
	current *dbWritePing
	busy    atomic.Int64 // checks that got no answer in time
}

type dbWritePing struct {
	done chan struct{}
	err  error // set before done is closed
}

// check waits for the ping under way, or starts one, until ctx ends.
func (p *dbWriteProbe) check(ctx context.Context, ping func(context.Context) error) error {
	p.mu.Lock()
	c := p.current
	if c == nil {
		c = &dbWritePing{done: make(chan struct{})}
		p.current = c
		// No deadline: later checks wait for the same ping instead of queueing
		// more behind it. Closing the store ends it.
		go func() {
			err := ping(context.Background())
			p.mu.Lock()
			p.current = nil
			p.mu.Unlock()
			c.err = err
			close(c.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
	}
	select {
	case <-c.done: // answered at the last moment
		return c.err
	default:
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) { // not a caller that hung up
		p.busy.Add(1)
	}
	return ctx.Err()
}

// dbHealthy is the database part of /healthz.
func (s *Server) dbHealthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, dbWriteWait)
	defer cancel()
	return s.dbWrite.check(ctx, s.store.Ping) == nil
}

// writeConnStatsSource is the SQLite store's write-connection wait counters;
// test stores need not implement it.
type writeConnStatsSource interface {
	WriteConnWaits() (count int64, total time.Duration)
}

func (s *Server) dbWritePrometheus() string {
	out := fmt.Sprintf("# HELP gateway_db_write_probe_busy_total Health checks that got no answer from the database write connection in time.\n"+
		"# TYPE gateway_db_write_probe_busy_total counter\n"+
		"gateway_db_write_probe_busy_total %d\n", s.dbWrite.busy.Load())
	if src, ok := s.store.(writeConnStatsSource); ok {
		count, total := src.WriteConnWaits()
		out += fmt.Sprintf("# HELP gateway_db_write_conn_waits_total Times a caller waited for the database write connection.\n"+
			"# TYPE gateway_db_write_conn_waits_total counter\n"+
			"gateway_db_write_conn_waits_total %d\n"+
			"# HELP gateway_db_write_conn_wait_seconds_total Time callers spent waiting for the database write connection.\n"+
			"# TYPE gateway_db_write_conn_wait_seconds_total counter\n"+
			"gateway_db_write_conn_wait_seconds_total %.3f\n", count, total.Seconds())
	}
	if src, ok := s.store.(interface{ WriteHoldsPrometheus() string }); ok {
		out += src.WriteHoldsPrometheus()
	}
	if src, ok := s.store.(interface{ WALCheckpointPrometheus() string }); ok {
		out += src.WALCheckpointPrometheus()
	}
	return out
}
