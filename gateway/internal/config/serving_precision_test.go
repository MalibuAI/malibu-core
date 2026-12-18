package config

import (
	"reflect"
	"testing"
)

func TestServingPrecisionFor(t *testing.T) {
	saved := servingPrecisions
	t.Cleanup(func() { servingPrecisions = saved })
	servingPrecisions = map[string]ServingPrecision{
		"acme/widget-1": {Quantization: "fp8", PrecisionSource: "declared"},
		"acme/widget-2": {Quantization: "mixed", Quantizations: []string{"fp8", "unknown"}, PrecisionSource: "unknown"},
	}
	got, ok := ServingPrecisionFor("ACME/Widget-1")
	if !ok || !reflect.DeepEqual(got, ServingPrecision{Quantization: "fp8", PrecisionSource: "declared"}) {
		t.Fatalf("widget-1 = %+v, %v", got, ok)
	}
	got, ok = ServingPrecisionFor("acme/widget-2")
	if !ok || got.Quantization != "mixed" || !reflect.DeepEqual(got.Quantizations, []string{"fp8", "unknown"}) {
		t.Fatalf("widget-2 = %+v, %v", got, ok)
	}
	got.Quantizations[0] = "bf16"
	if servingPrecisions["acme/widget-2"].Quantizations[0] != "fp8" {
		t.Fatal("ServingPrecisionFor must return a copy of quantizations")
	}
	for _, id := range []string{"acme/widget-3", "pool/acme/widget-1", ""} {
		if sp, ok := ServingPrecisionFor(id); ok {
			t.Fatalf("%q must have no serving precision, got %+v", id, sp)
		}
	}
}

// The compiled table resolves public IDs and holds only "mixed" lists.
func TestServingPrecisionTableCompiled(t *testing.T) {
	sp, ok := ServingPrecisionFor("deepseek-v4-pro")
	if !ok || sp.Quantization != "fp8" || sp.PrecisionSource != "declared" {
		t.Fatalf("deepseek-v4-pro = %+v, %v", sp, ok)
	}
	if _, ok := ServingPrecisionFor("deepseek-v4-pro-0813"); ok {
		t.Fatal("deepseek-v4-pro-0813 declares no [serving]")
	}
	for key, sp := range servingPrecisions {
		if (sp.Quantization == "mixed") != (len(sp.Quantizations) > 0) {
			t.Fatalf("%s: quantizations only with mixed: %+v", key, sp)
		}
	}
}
