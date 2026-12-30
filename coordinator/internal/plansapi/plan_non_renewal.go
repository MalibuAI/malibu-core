package plansapi

import (
	"net/http"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// writePlanRefusal answers a plan that the account may not have, and reports
// whether err was such a refusal.
func writePlanRefusal(w http.ResponseWriter, err error) bool {
	code, msg, refused := billing.PlanRefusal(err)
	if refused {
		writeError(w, http.StatusForbidden, "permission_error", code, msg)
	}
	return refused
}
