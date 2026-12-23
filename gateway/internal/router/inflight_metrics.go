package router

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// Route classes for the in-flight gauge. The set is fixed so the gauge has
// bounded cardinality whatever paths clients send.
const (
	inflightClassChat        = "chat"
	inflightClassMessages    = "messages"
	inflightClassResponses   = "responses"
	inflightClassCompletions = "completions"
	inflightClassMedia       = "media"
	inflightClassModels      = "models"
	inflightClassAuth        = "auth"
	inflightClassAdmin       = "admin"
	inflightClassOther       = "other"
)

var inflightClasses = [...]string{
	inflightClassChat, inflightClassMessages, inflightClassResponses, inflightClassCompletions,
	inflightClassMedia, inflightClassModels, inflightClassAuth, inflightClassAdmin, inflightClassOther,
}

func inflightClassIndex(path string) int {
	class := inflightClassOther
	switch {
	case path == "/v1/chat/completions" || strings.HasPrefix(path, "/v1/chat/"):
		class = inflightClassChat
	case path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/"):
		class = inflightClassMessages
	case path == "/v1/responses" || strings.HasPrefix(path, "/v1/responses/"):
		class = inflightClassResponses
	case path == "/v1/completions":
		class = inflightClassCompletions
	case strings.HasPrefix(path, "/v1/images/") || path == "/v1/videos" || strings.HasPrefix(path, "/v1/videos/") ||
		strings.HasPrefix(path, "/v1/audio/") || path == "/v1/realtime":
		class = inflightClassMedia
	case path == "/v1/models" || strings.HasPrefix(path, "/v1/models/"):
		class = inflightClassModels
	case strings.HasPrefix(path, "/auth/") || strings.HasPrefix(path, "/v1/auth/"):
		class = inflightClassAuth
	case strings.HasPrefix(path, "/admin/"):
		class = inflightClassAdmin
	}
	for i, c := range inflightClasses {
		if c == class {
			return i
		}
	}
	return len(inflightClasses) - 1
}

// inflightGauges counts HTTP requests whose handler is still running, per
// route class. A streaming request counts until its stream ends.
type inflightGauges struct {
	counts [len(inflightClasses)]atomic.Int64
}

// begin counts a request in and returns the call that counts it out.
func (g *inflightGauges) begin(path string) func() {
	if g == nil {
		return func() {}
	}
	c := &g.counts[inflightClassIndex(path)]
	c.Add(1)
	return func() { c.Add(-1) }
}

func (g *inflightGauges) snapshot() map[string]int64 {
	out := make(map[string]int64, len(inflightClasses))
	if g == nil {
		return out
	}
	for i, c := range inflightClasses {
		out[c] = g.counts[i].Load()
	}
	return out
}

func (g *inflightGauges) prometheus() string {
	var b strings.Builder
	b.WriteString("# HELP gateway_inflight_requests HTTP requests in progress (streams until they end), by route class.\n")
	b.WriteString("# TYPE gateway_inflight_requests gauge\n")
	snap := g.snapshot()
	for _, c := range inflightClasses {
		fmt.Fprintf(&b, "gateway_inflight_requests{class=%q} %d\n", c, snap[c])
	}
	return b.String()
}

// RouterSlotUsage is the in-use count and capacity of one routed slot pool.
type RouterSlotUsage struct {
	InUse    int `json:"in_use"`
	Capacity int `json:"capacity"`
}

// slotUsage reads the routed global and per-model slot counts from the slot
// pool. Model slot counts are guarded by the pool's lock, so this takes it
// once for a consistent snapshot.
func (m *routerBackendManager) slotUsage() (RouterSlotUsage, map[string]RouterSlotUsage) {
	if m == nil || m.slots == nil {
		return RouterSlotUsage{}, nil
	}
	st := m.currentState()
	p := m.slots
	perModel := map[string]RouterSlotUsage{}
	p.mu.Lock()
	defer p.mu.Unlock()
	global := RouterSlotUsage{InUse: p.globalInUse, Capacity: p.globalCap}
	if st != nil {
		for id, ms := range st.modelSlots {
			if ms != nil {
				perModel[id] = RouterSlotUsage{InUse: ms.inUse, Capacity: ms.cap}
			}
		}
	}
	return global, perModel
}

func (s *Server) routedSlotsPrometheus() string {
	if s == nil || s.routerBackend == nil {
		return ""
	}
	global, perModel := s.routerBackend.slotUsage()
	saturated := 0
	for _, u := range perModel {
		if u.Capacity > 0 && u.InUse >= u.Capacity {
			saturated++
		}
	}
	var b strings.Builder
	// With the slot queue on, its own metrics already carry
	// gateway_routed_slots_in_use; print it once.
	if !s.routerBackend.slots.queueEnabled() {
		b.WriteString("# HELP gateway_routed_slots_in_use Routed backend global slots held.\n")
		b.WriteString("# TYPE gateway_routed_slots_in_use gauge\n")
		fmt.Fprintf(&b, "gateway_routed_slots_in_use %d\n", global.InUse)
	}
	b.WriteString("# HELP gateway_routed_slots_capacity Routed backend global slot capacity.\n")
	b.WriteString("# TYPE gateway_routed_slots_capacity gauge\n")
	fmt.Fprintf(&b, "gateway_routed_slots_capacity %d\n", global.Capacity)
	b.WriteString("# HELP gateway_routed_models_saturated Routed models whose per-model slots are all held.\n")
	b.WriteString("# TYPE gateway_routed_models_saturated gauge\n")
	fmt.Fprintf(&b, "gateway_routed_models_saturated %d\n", saturated)
	b.WriteString(s.routerBackend.uploads.prometheus())
	return b.String()
}
