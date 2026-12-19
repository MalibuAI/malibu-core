package config

import "testing"

func TestPartnersConfigDefaults(t *testing.T) {
	var c PartnersConfig
	if c.PayableAfterDaysOrDefault() != 120 || c.ReconcileIntervalOrDefault() != 900 {
		t.Fatal(c.PayableAfterDaysOrDefault(), c.ReconcileIntervalOrDefault())
	}
	c = PartnersConfig{PayableAfterDays: 30, ReconcileIntervalSeconds: 5}
	if c.PayableAfterDaysOrDefault() != 30 || c.ReconcileIntervalOrDefault() != 60 {
		t.Fatal(c.PayableAfterDaysOrDefault(), c.ReconcileIntervalOrDefault())
	}
}
