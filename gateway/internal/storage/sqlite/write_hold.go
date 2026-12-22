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

// writeHolds measures how long BEGIN IMMEDIATE transactions keep the write
// connection, by the store function that opened them. The clock starts once
// the connection is held, so waiting for it is not counted. The end phase is
// COMMIT or ROLLBACK, which includes a WAL checkpoint the commit runs.
// Single statements and database/sql transactions are not measured.
type writeHolds struct {
	mu  sync.Mutex
	ops map[string]*writeHold
}

type writeHold struct {
	bodyMax, endMax, total time.Duration
	slow                   int64
}

func (h *writeHolds) record(op string, body, end time.Duration) {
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
	v.bodyMax = max(v.bodyMax, body)
	v.endMax = max(v.endMax, end)
	v.total += body + end
	if body+end >= slowWriteHold {
		v.slow++
	}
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
	out.WriteString("# HELP gateway_db_write_hold_max_seconds Longest time a write transaction kept the database write connection since the process started, by operation and phase.\n" +
		"# TYPE gateway_db_write_hold_max_seconds gauge\n")
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_max_seconds{op=%q,phase=\"body\"} %.6f\n", name, h.ops[name].bodyMax.Seconds())
		fmt.Fprintf(&out, "gateway_db_write_hold_max_seconds{op=%q,phase=\"end\"} %.6f\n", name, h.ops[name].endMax.Seconds())
	}
	out.WriteString("# HELP gateway_db_write_hold_seconds_total Time write transactions kept the database write connection, by operation.\n" +
		"# TYPE gateway_db_write_hold_seconds_total counter\n")
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_seconds_total{op=%q} %.6f\n", name, h.ops[name].total.Seconds())
	}
	fmt.Fprintf(&out, "# HELP gateway_db_write_hold_slow_total Write transactions that kept the database write connection for %s or longer, by operation.\n"+
		"# TYPE gateway_db_write_hold_slow_total counter\n", slowWriteHold)
	for _, name := range names {
		fmt.Fprintf(&out, "gateway_db_write_hold_slow_total{op=%q} %d\n", name, h.ops[name].slow)
	}
	return out.String()
}
