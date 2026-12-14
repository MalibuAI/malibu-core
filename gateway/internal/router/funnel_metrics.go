package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const maxFunnelMetricsEntries = 1024

// funnelRejectMetrics counts buyer-visible 402/404/429 funnel outcomes by
// closed status, closed error code, and canonicalized bounded model category.
// sanitizeDemandModelID and knownDemandModelID restrict models to the registered
// catalog allowlist (mapping unknown/invalid inputs to unknown_model_id or
// invalid_model_id) before PublicModelIDFor/NormalizeModelKey canonicalize aliases;
// entries past maxFunnelMetricsEntries overflow into model_category="other".
type funnelRejectMetrics struct {
	mu     sync.Mutex
	counts map[[3]string]int64
}

func newFunnelRejectMetrics() *funnelRejectMetrics {
	return &funnelRejectMetrics{counts: make(map[[3]string]int64)}
}

func normalizeFunnelStatus(status int) string {
	switch status {
	case http.StatusPaymentRequired:
		return "402"
	case http.StatusNotFound:
		return "404"
	case http.StatusTooManyRequests:
		return "429"
	default:
		return ""
	}
}

func normalizeFunnelCode(code string) string {
	switch strings.TrimSpace(code) {
	case "insufficient_balance",
		"crypto_funding_required",
		"key_budget_exceeded",
		"content_policy_violation",
		"model_not_found",
		"image_model_not_found",
		"video_model_not_found",
		"video_not_found",
		"quota_exhausted",
		"allowance_exhausted",
		"provisional_quota_exceeded",
		"no_provider_available",
		"capacity_shed",
		"routed_backend_busy",
		"unlimited_capacity_unavailable",
		"account_concurrency_exceeded",
		"plan_slots_busy",
		"account_request_rate_exceeded",
		"demo_concurrency_exceeded",
		"rate_limit_exceeded",
		"rate_limited":
		return strings.TrimSpace(code)
	default:
		return "other"
	}
}

func normalizeFunnelModelCategory(rawModel string) string {
	sanitized := sanitizeDemandModelID(rawModel)
	if sanitized == "" {
		return "none"
	}
	if sanitized == demandUnknownModelID || sanitized == demandInvalidModelID {
		return sanitized
	}
	// knownDemandModelID delegates to config.KnownDemandModelID, a compile-time
	// closed catalog allowlist. Unlisted strings collapse to unknown_model_id.
	if !knownDemandModelID(sanitized) {
		return demandUnknownModelID
	}
	if pub := config.PublicModelIDFor(sanitized); pub != "" {
		return pub
	}
	if norm := config.NormalizeModelKey(sanitized); norm != "" {
		return norm
	}
	return demandUnknownModelID
}

// Reserve 3 overflow buckets ([402/404/429, "other", "other"]) so len(counts)
// strictly stays <= maxFunnelMetricsEntries under arbitrary key combinations.
const maxFunnelPrimaryEntries = maxFunnelMetricsEntries - 3

func (m *funnelRejectMetrics) record(status int, code, model string) {
	if m == nil {
		return
	}
	statusLabel := normalizeFunnelStatus(status)
	if statusLabel == "" {
		return
	}
	key := [3]string{statusLabel, normalizeFunnelCode(code), normalizeFunnelModelCategory(model)}
	m.mu.Lock()
	if _, exists := m.counts[key]; !exists && len(m.counts) >= maxFunnelPrimaryEntries {
		key = [3]string{statusLabel, "other", "other"}
	}
	m.counts[key]++
	m.mu.Unlock()
}

func (m *funnelRejectMetrics) prometheus() string {
	var b strings.Builder
	b.WriteString("# HELP gateway_buyer_funnel_rejections_total Edge buyer-facing 402/404/429 funnel rejections (request count is a superset of coordinator_buyer_funnel_rejections_total, do not sum counts across services; model_category vocabularies are service-specific) by HTTP status, error code, and bounded canonical model category.\n")
	b.WriteString("# TYPE gateway_buyer_funnel_rejections_total counter\n")
	if m == nil {
		return b.String()
	}
	m.mu.Lock()
	keys := make([][3]string, 0, len(m.counts))
	for k := range m.counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		if keys[i][1] != keys[j][1] {
			return keys[i][1] < keys[j][1]
		}
		return keys[i][2] < keys[j][2]
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "gateway_buyer_funnel_rejections_total{status=%q,code=%q,model_category=%q} %d\n", k[0], k[1], k[2], m.counts[k])
	}
	m.mu.Unlock()
	return b.String()
}

const funnelErrorCaptureCap = 2 << 10

// funnelCaptureWriter wraps http.ResponseWriter on non-chat endpoints (media
// images/videos) to observe terminal 402/404/429 status codes and error codes
// without disturbing ResponseController unwrapping or streaming Flush.
type funnelCaptureWriter struct {
	dst        http.ResponseWriter
	statusCode int
	buf        bytes.Buffer
}

func newFunnelCaptureWriter(w http.ResponseWriter) *funnelCaptureWriter {
	return &funnelCaptureWriter{dst: w}
}

func (w *funnelCaptureWriter) Header() http.Header { return w.dst.Header() }

func (w *funnelCaptureWriter) Unwrap() http.ResponseWriter { return w.dst }

func (w *funnelCaptureWriter) WriteHeader(code int) {
	if w.statusCode != 0 {
		return
	}
	w.statusCode = code
	w.dst.WriteHeader(code)
}

func (w *funnelCaptureWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	if w.statusCode == http.StatusPaymentRequired || w.statusCode == http.StatusNotFound || w.statusCode == http.StatusTooManyRequests {
		if room := funnelErrorCaptureCap - w.buf.Len(); room > 0 {
			if len(p) > room {
				w.buf.Write(p[:room])
			} else {
				w.buf.Write(p)
			}
		}
	}
	return w.dst.Write(p)
}

func (w *funnelCaptureWriter) Flush() {
	if fl, ok := w.dst.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *funnelCaptureWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	if w.statusCode != http.StatusPaymentRequired && w.statusCode != http.StatusNotFound && w.statusCode != http.StatusTooManyRequests {
		if rf, ok := w.dst.(io.ReaderFrom); ok {
			return rf.ReadFrom(r)
		}
	}
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *funnelCaptureWriter) errorCode() string {
	if w == nil || w.buf.Len() == 0 {
		return ""
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(w.buf.Bytes(), &env) == nil {
		return env.Error.Code
	}
	return ""
}

func (s *Server) recordHTTPFunnelRejection(cw *funnelCaptureWriter, fallbackModel string) {
	if s == nil || s.funnelMetrics == nil || cw == nil {
		return
	}
	if cw.statusCode != http.StatusPaymentRequired && cw.statusCode != http.StatusNotFound && cw.statusCode != http.StatusTooManyRequests {
		return
	}
	s.funnelMetrics.record(cw.statusCode, cw.errorCode(), fallbackModel)
}
