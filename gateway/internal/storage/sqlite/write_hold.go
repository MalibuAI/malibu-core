package sqlite

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// slowWriteHold is the hold time from which a write transaction is counted
// as slow.
const slowWriteHold = 500 * time.Millisecond

// writeHolds measures how long BEGIN IMMEDIATE transactions, the demand-event
// batch insert, the prune's WAL checkpoint and the background checkpointer's
// WAL limit keep the write connection, by store function. The clock starts once
// the connection is held, so waiting for it is not counted. The phases are:
//   - begin: BEGIN IMMEDIATE, including a wait for another process's SQLite
//     write lock; a BEGIN that fails is recorded too.
//   - body: the statements.
//   - end: COMMIT or ROLLBACK, including a WAL checkpoint the commit runs.
//
// The batch insert takes SQLite's write lock with its first row, so it has no
// begin phase and a wait for that lock shows in its body.
//
// Other single statements and database/sql transactions are not measured.
type writeHolds struct {
	mu  sync.Mutex
	ops map[string]*writeHold
}

type writeHold struct {
	beginMax, bodyMax, endMax, total time.Duration
	slow                             int64
}

func (h *writeHolds) record(op string, begin, body, end time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ops == nil {
		h.ops = make(map[string]*writeHold)
	}
	v := h.ops[op]
	if v == nil {
		v = &writeHold{}
		h.ops[op] = v
	}
	v.beginMax = max(v.beginMax, begin)
	v.bodyMax = max(v.bodyMax, body)
	v.endMax = max(v.endMax, end)
	total := begin + body + end
	v.total += total
	if total >= slowWriteHold {
		v.slow++
	}
}

// holdTimer times one hold; begun and ending mark its phases.
type holdTimer struct {
	holds             *writeHolds
	op                string
	start, body, tail time.Time
	stopped           bool
}

func (h *writeHolds) start(op string) *holdTimer {
	now := time.Now()
	return &holdTimer{holds: h, op: op, start: now, body: now}
}

func (t *holdTimer) begun() { t.body = time.Now() }

func (t *holdTimer) ending() { t.tail = time.Now() }

// stop records the hold; later calls do nothing.
func (t *holdTimer) stop() {
	if t.stopped {
		return
	}
	t.stopped = true
	now := time.Now()
	if t.tail.IsZero() {
		t.tail = now
	}
	t.holds.record(t.op, t.body.Sub(t.start), t.tail.Sub(t.body), now.Sub(t.tail))
	// The same hold, without the begin phase (which includes waiting for
	// another process's lock), feeds the rate-limited sqlite_slow_step
	// warning; the row count is not known here.
	ObserveSlowStep(t.op, now.Sub(t.body), -1)
}

// callerOp names the function skip frames above its caller. Names come from
// the source, so the label set is fixed.
func callerOp(skip int) string {
	pc := make([]uintptr, 1)
	if runtime.Callers(skip+2, pc) == 0 {
		return "unknown"
	}
	frame, _ := runtime.CallersFrames(pc).Next()
	name := frame.Function[strings.LastIndexByte(frame.Function, '/')+1:]
	name = strings.TrimPrefix(name, "sqlite.")
	return strings.TrimPrefix(name, "(*Store).")
}

// WriteHoldsPrometheus renders the write transaction hold times.
func (s *Store) WriteHoldsPrometheus() string {
	h := &s.writeHolds
	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, 0, len(h.ops))
	for name := range h.ops {
		names = append(names, name)
	}
	sort.Strings(names)
	var out strings.Builder
	out.WriteString("# HELP gateway_db_write_hold_max_seconds Longest time a measured store operation kept the database write connection since the process started, by operation and phase.\n" +
		"# TYPE gateway_db_write_hold_max_seconds gauge\n")
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_max_seconds{op=%q,phase=\"begin\"} %.6f\n", name, h.ops[name].beginMax.Seconds())
		fmt.Fprintf(&out, "gateway_db_write_hold_max_seconds{op=%q,phase=\"body\"} %.6f\n", name, h.ops[name].bodyMax.Seconds())
		fmt.Fprintf(&out, "gateway_db_write_hold_max_seconds{op=%q,phase=\"end\"} %.6f\n", name, h.ops[name].endMax.Seconds())
	}
	out.WriteString("# HELP gateway_db_write_hold_seconds_total Time measured store operations kept the database write connection, by operation.\n" +
		"# TYPE gateway_db_write_hold_seconds_total counter\n")
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_seconds_total{op=%q} %.6f\n", name, h.ops[name].total.Seconds())
	}
	fmt.Fprintf(&out, "# HELP gateway_db_write_hold_slow_total Measured store operations that kept the database write connection for %s or longer, by operation.\n"+
		"# TYPE gateway_db_write_hold_slow_total counter\n", slowWriteHold)
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_slow_total{op=%q} %d\n", name, h.ops[name].slow)
	}
	return out.String()
}
