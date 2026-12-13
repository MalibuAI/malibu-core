package buyer

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type guardTestFunnelMetrics struct {
	calls int
}

func (m *guardTestFunnelMetrics) IncBuyerFunnelRejection(status, code, modelCategory string) {
	m.calls++
}

func TestCoordinatorFunnelGuardRecordsOncePerRequest(t *testing.T) {
	fm := &guardTestFunnelMetrics{}
	s := &Server{funnelMetrics: fm}
	h := withBuyerFunnelGuard(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		s.recordBuyerFunnelRejection(r.Context(), http.StatusTooManyRequests, "no_provider_available", "zai-org/glm-5.3-flash-uncensored")
		s.recordBuyerFunnelRejection(r.Context(), http.StatusTooManyRequests, "no_provider_available", "zai-org/glm-5.3-flash-uncensored")
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if fm.calls != 1 {
		t.Fatalf("expected exactly 1 funnel count for guarded request, got %d", fm.calls)
	}
}
