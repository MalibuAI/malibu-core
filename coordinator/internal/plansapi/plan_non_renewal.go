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

// writeGrantRefusal is writePlanRefusal for the free periods that an operator or
// support gives. It answers 409 like the other refusals of those routes, which
// the gateway passes on to support staff.
func writeGrantRefusal(w http.ResponseWriter, err error) bool {
	code, _, refused := billing.PlanRefusal(err)
	if refused {
		msg := "Malibu does not renew the Unlimited plan for this account, so no free period can be given until the lock is released"
		if code == billing.SubscriptionsUnavailableCode {
			msg = "Subscriptions are switched off for this account, so no free period can be given until the ban is lifted"
		}
		writeError(w, http.StatusConflict, "invalid_request_error", code, msg)
	}
	return refused
}
