package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// SPEC-005 §2.1d item 6 routed late-admit metrics. Every label is a closed
// set; account, request and hold ids never become labels.

type routedBillingMetrics struct {
	lateAdmits       *prometheus.CounterVec
	clockSkew        prometheus.Counter
	overdrafts       prometheus.Counter
	overdraftCredits prometheus.Counter
}

func newRoutedBillingMetrics(f promauto.Factory) *routedBillingMetrics {
	return &routedBillingMetrics{
		lateAdmits: f.NewCounterVec(prometheus.CounterOpts{
			Name: "routed_billing_late_admits_total",
			Help: "SPEC-005 §2.1d routed late admits by closed-set outcome.",
		}, []string{"outcome"}),
		clockSkew: f.NewCounter(prometheus.CounterOpts{
			Name: "routed_billing_late_admit_clock_skew_total",
			Help: "SPEC-005 §2.1d late admits whose offline_admitted_at was outside the trusted window (day taken from the coordinator clock).",
		}),
		overdrafts: f.NewCounter(prometheus.CounterOpts{
			Name: "routed_billing_overdrafts_total",
			Help: "SPEC-005 §2.1d routed_overdrafts rows recorded by offline-hold closes.",
		}),
		overdraftCredits: f.NewCounter(prometheus.CounterOpts{
			Name: "routed_billing_overdraft_credits_total",
			Help: "SPEC-005 §2.1d micro-USD credits recorded in routed_overdrafts.",
		}),
	}
}

func (m *Metrics) rb() *routedBillingMetrics {
	if m == nil {
		return nil
	}
	return m.routedBilling
}

// RoutedLateAdmit counts one late admit by outcome; unknown outcomes count
// as "other".
func (m *Metrics) RoutedLateAdmit(outcome string) {
	r := m.rb()
	if r == nil {
		return
	}
	switch outcome {
	case "admitted", "admitted_ineligible", "replayed", "conflict", "open_hold", "not_eligible",
		"already_settled", "account_not_found", "invalid", "error":
	default:
		outcome = "other"
	}
	r.lateAdmits.WithLabelValues(outcome).Inc()
}

// RoutedLateAdmitClockSkew counts one late admit whose offline time was
// outside the trusted window.
func (m *Metrics) RoutedLateAdmitClockSkew() {
	if r := m.rb(); r != nil {
		r.clockSkew.Inc()
	}
}

// RoutedOverdraft counts one routed_overdrafts row and its credits.
func (m *Metrics) RoutedOverdraft(credits int64) {
	r := m.rb()
	if r == nil || credits <= 0 {
		return
	}
	r.overdrafts.Inc()
	r.overdraftCredits.Add(float64(credits))
}
