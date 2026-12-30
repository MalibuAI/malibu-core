package plansapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// The customer routes answer a refused plan with one code each.
func TestPlanNotRenewedCode(t *testing.T) {
	h := &Handler{deps: Deps{Logger: zerolog.Nop()}}
	for name, write := range map[string]func(http.ResponseWriter, string, string, error){"card": h.writeCardError, "pass": h.writePassError} {
		rec := httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrPlanNotRenewed)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"plan_not_renewed"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		rec = httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrSubscriptionsUnavailable)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"subscriptions_unavailable"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
