package buyer

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

type buyerFunnelGuardKey struct{}

func withBuyerFunnelGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), buyerFunnelGuardKey{}, &atomic.Bool{})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// BuyerFunnelMetrics records privacy-safe aggregate 402/404/429 funnel
// rejections with strictly closed status, code, and model_category labels.
type BuyerFunnelMetrics interface {
	IncBuyerFunnelRejection(status, code, modelCategory string)
}

// WithBuyerFunnelMetrics wires coordinator_buyer_funnel_rejections_total.
func WithBuyerFunnelMetrics(m BuyerFunnelMetrics) Option {
	return func(s *Server) {
		s.funnelMetrics = m
	}
}

const maxFunnelRawModelBytes = 256

func (s *Server) classifyNotFoundModelCategory(rawModel string) string {
	trimmed := strings.TrimSpace(rawModel)
	if trimmed == "" {
		return "other"
	}
	if len(trimmed) > maxFunnelRawModelBytes {
		return "unmatched_catalog"
	}
	var pubToCanon, canonToPub map[string]string
	if snap := s.CurrentGatewayPolicy(); snap != nil {
		pubToCanon = snap.PublicModelIDs
		canonToPub = snap.PublicCanonToID
	}
	statuses := s.autotuneFeedsSnapshot().CandidateRowStatuses
	if len(statuses) == 0 {
		// Fall back to the compile-time O(1) public model allowlist (plus any
		// active signed gateway_policy overlay) when no dynamic autotune catalog
		// feed is loaded yet.
		if billing.PublicModelIDForWithOverlay(trimmed, pubToCanon, canonToPub) != "" {
			return "unadvertised_known"
		}
		return "other"
	}
	status, ok := statuses[billing.NormalizeModelKeyWithOverlay(trimmed, pubToCanon)]
	if ok && (status == "listed" || status == "recommendable") {
		return "unadvertised_known"
	}
	return "unmatched_catalog"
}

func (s *Server) recordBuyerFunnelRejection(ctx context.Context, status int, code, rawModel string) {
	if s == nil || s.funnelMetrics == nil {
		return
	}
	if status != http.StatusPaymentRequired && status != http.StatusNotFound && status != http.StatusTooManyRequests {
		return
	}
	if ctx != nil {
		if guard, ok := ctx.Value(buyerFunnelGuardKey{}).(*atomic.Bool); ok && guard != nil {
			if !guard.CompareAndSwap(false, true) {
				return
			}
		}
	}
	modelCategory := "other"
	if status == http.StatusNotFound && code == "model_not_found" {
		modelCategory = s.classifyNotFoundModelCategory(rawModel)
	}
	s.funnelMetrics.IncBuyerFunnelRejection(strconv.Itoa(status), code, modelCategory)
}
