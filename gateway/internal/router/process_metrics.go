package router

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Go runtime and process memory metrics for /metrics (internal readers
// only), SPEC-006 v0.9.188. The go_memstats_*, go_goroutines and
// process_resident_memory_bytes names are the Prometheus Go client's; the GC
// and memory-limit series are this gateway's own. runtime.ReadMemStats stops the world
// briefly, so a snapshot is reused for processMetricsMaxAge.

const processMetricsMaxAge = time.Second

var processMetricsCache struct {
	mu   sync.Mutex
	at   time.Time
	text string
}

func processMetricsPrometheus() string {
	processMetricsCache.mu.Lock()
	defer processMetricsCache.mu.Unlock()
	now := time.Now()
	if processMetricsCache.text != "" && now.Sub(processMetricsCache.at) < processMetricsMaxAge {
		return processMetricsCache.text
	}
	processMetricsCache.text = renderProcessMetrics()
	processMetricsCache.at = now
	return processMetricsCache.text
}

func renderProcessMetrics() string {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	var b strings.Builder
	gauge := func(name, help string, v uint64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, v)
	}
	counter := func(name, help string, v string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %s\n", name, help, name, name, v)
	}
	gauge("go_memstats_alloc_bytes", "Bytes of allocated heap objects.", ms.HeapAlloc)
	gauge("go_memstats_heap_inuse_bytes", "Bytes in in-use heap spans.", ms.HeapInuse)
	gauge("go_memstats_heap_idle_bytes", "Bytes in idle heap spans.", ms.HeapIdle)
	gauge("go_memstats_heap_released_bytes", "Bytes of idle heap spans returned to the OS.", ms.HeapReleased)
	gauge("go_memstats_heap_objects", "Number of allocated heap objects.", ms.HeapObjects)
	gauge("go_memstats_sys_bytes", "Bytes of memory obtained from the OS.", ms.Sys)
	gauge("go_memstats_stack_inuse_bytes", "Bytes in stack spans.", ms.StackInuse)
	gauge("go_memstats_next_gc_bytes", "Heap size the next GC cycle aims for.", ms.NextGC)
	gauge("go_goroutines", "Number of goroutines that currently exist.", uint64(runtime.NumGoroutine()))
	counter("go_gc_cycles_total", "Completed GC cycles.", strconv.FormatUint(uint64(ms.NumGC), 10))
	counter("go_gc_pause_seconds_total", "Total stop-the-world GC pause time.", strconv.FormatFloat(float64(ms.PauseTotalNs)/1e9, 'f', 6, 64))
	// The most recent pause (PauseNs is a ring indexed by NumGC).
	var last uint64
	if ms.NumGC > 0 {
		last = ms.PauseNs[(ms.NumGC+255)%256]
	}
	fmt.Fprintf(&b, "# HELP go_gc_last_pause_seconds Duration of the most recent GC stop-the-world pause.\n# TYPE go_gc_last_pause_seconds gauge\ngo_gc_last_pause_seconds %.6f\n", float64(last)/1e9)
	// GOMEMLIMIT as the runtime applies it; math.MaxInt64 means none.
	if limit := debug.SetMemoryLimit(-1); limit > 0 && limit < math.MaxInt64 {
		gauge("go_memlimit_bytes", "Soft memory limit (GOMEMLIMIT) the runtime applies.", uint64(limit))
	}
	if rss, ok := processRSSBytes(); ok {
		gauge("process_resident_memory_bytes", "Resident set size of the process (Linux /proc/self/statm).", rss)
	}
	return b.String()
}

// processRSSBytes reads the resident set size from /proc/self/statm, where
// readable (Linux); ok is false elsewhere.
func processRSSBytes() (uint64, bool) {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	return parseStatmRSS(raw, uint64(os.Getpagesize()))
}

// parseStatmRSS takes the second field (resident pages) of a statm line.
func parseStatmRSS(raw []byte, pageSize uint64) (uint64, bool) {
	fields := bytes.Fields(raw)
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(string(fields[1]), 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * pageSize, true
}
