package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// SPEC-005 §2.1d item 6: routed late-admit metrics use closed labels.
func TestRoutedBillingMetricsUseClosedLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)
	m.RoutedLateAdmit("admitted")
	m.RoutedLateAdmit("acct_123")
	m.RoutedLateAdmit("open_hold")
	m.RoutedLateAdmitClockSkew()
	m.RoutedOverdraft(450_000)
	m.RoutedOverdraft(0)
	var nilMetrics *Metrics
	nilMetrics.RoutedLateAdmit("admitted")
	nilMetrics.RoutedOverdraft(1)
	nilMetrics.RoutedLateAdmitClockSkew()

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, fam := range families {
		if !strings.HasPrefix(fam.GetName(), "routed_billing_") {
			continue
		}
		for _, metric := range fam.GetMetric() {
			key := fam.GetName()
			for _, l := range metric.GetLabel() {
				key += "{" + l.GetName() + "=" + l.GetValue() + "}"
			}
			got[key] = metric.GetCounter().GetValue()
		}
	}
	want := map[string]float64{
		"routed_billing_late_admits_total{outcome=admitted}":  1,
		"routed_billing_late_admits_total{outcome=other}":     1,
		"routed_billing_late_admits_total{outcome=open_hold}": 1,
		"routed_billing_late_admit_clock_skew_total":          1,
		"routed_billing_overdrafts_total":                     1,
		"routed_billing_overdraft_credits_total":              450_000,
	}
	if len(got) != len(want) {
		t.Fatalf("series = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %v want %v (all %v)", k, got[k], v, got)
		}
	}
}
