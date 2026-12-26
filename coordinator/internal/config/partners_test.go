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

func TestPartnersConfigApplicationTermsVersion(t *testing.T) {
	for v, valid := range map[string]bool{"": true, "2027-01-05": true, "v 1": false, " v1": false} {
		if err := (PartnersConfig{ApplicationTermsVersion: v}).validate(); (err == nil) != valid {
			t.Fatalf("%q: %v", v, err)
		}
	}
}
