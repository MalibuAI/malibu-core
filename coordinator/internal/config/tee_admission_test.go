package config

import (
	"strings"
	"testing"
)

func TestTEEAdmissionValidation(t *testing.T) {
	pin := strings.Repeat("aB", 48)
	good := TEEMeasurementPin{Name: "v1", MRTD: pin, RTMR0: pin, RTMR1: pin, RTMR2: pin, RTMR3: pin, ConfinementSHA256: strings.Repeat("c1", 32)}
	if Default().TEEAdmission.Enabled {
		t.Fatal("tee admission must default off")
	}
	if err := (TEEAdmissionConfig{}).validate(); err != nil {
		t.Fatalf("disabled config: %v", err)
	}
	if err := (TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []TEEMeasurementPin{good}}).validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if err := (TEEAdmissionConfig{Enabled: true}).validate(); err == nil {
		t.Fatal("enabled without pins accepted")
	}
	for _, mutate := range []func(*TEEMeasurementPin){
		func(p *TEEMeasurementPin) { p.MRTD = "" },
		func(p *TEEMeasurementPin) { p.RTMR0 = pin[:94] },
		func(p *TEEMeasurementPin) { p.RTMR3 = strings.Repeat("zz", 48) },
		func(p *TEEMeasurementPin) { p.Name = " " },
		func(p *TEEMeasurementPin) { p.ConfinementSHA256 = "" },
		func(p *TEEMeasurementPin) { p.ConfinementSHA256 = strings.Repeat("0", 64) },
		func(p *TEEMeasurementPin) { p.ConfinementSHA256 = strings.Repeat("c1", 31) },
	} {
		bad := good
		mutate(&bad)
		err := (TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []TEEMeasurementPin{bad}}).validate()
		if err == nil || !strings.Contains(err.Error(), "allowed_measurements[0]") {
			t.Fatalf("bad pin %+v: %v", bad, err)
		}
	}
	dup := TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []TEEMeasurementPin{good, good}}
	if err := dup.validate(); err == nil || !strings.Contains(err.Error(), "allowed_measurements[1].name") {
		t.Fatalf("duplicate pin names accepted: %v", err)
	}
}
