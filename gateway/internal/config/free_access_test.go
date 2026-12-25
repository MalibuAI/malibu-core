package config

import "testing"

func TestRouterBackendFreeAccessValidation(t *testing.T) {
	for _, tc := range []struct {
		cfg RouterBackendFreeAccessConfig
		ok  bool
	}{
		{RouterBackendFreeAccessConfig{}, true},
		{RouterBackendFreeAccessConfig{Enabled: true, ModelID: "x-model-free", PaidModelID: "x-model", UpstreamID: "x-free"}, true},
		{RouterBackendFreeAccessConfig{ModelID: "x-model"}, false},
		{RouterBackendFreeAccessConfig{ModelID: "ns/x-model-free"}, false},
		{RouterBackendFreeAccessConfig{PaidModelID: "x-model-free"}, false},
		{RouterBackendFreeAccessConfig{UpstreamID: "bad id"}, false},
	} {
		if err := validateRouterBackendFreeAccess(tc.cfg); (err == nil) != tc.ok {
			t.Fatalf("%+v: ok=%v err=%v", tc.cfg, tc.ok, err)
		}
	}
	e := RouterBackendFreeAccessConfig{}.Effective()
	if e.ModelID != DefaultFreeAccessModelID || e.PaidModelID != DefaultFreeAccessPaidModelID || e.UpstreamID != DefaultFreeAccessUpstreamID || e.Enabled {
		t.Fatalf("defaults: %+v", e)
	}
	em := e.EffectiveModels()
	if len(em) != 1 || em[0].ModelID != DefaultFreeAccessModelID || em[0].MinTier != FreeAccessTierEntryPaid {
		t.Fatalf("legacy EffectiveModels: %+v", em)
	}

	multi := RouterBackendFreeAccessConfig{
		Enabled: true,
		Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", MinTier: FreeAccessTierTestDrive},
			{ModelID: "beta-free", PaidModelID: "beta", UpstreamID: "beta-free"},
		},
	}
	if err := validateRouterBackendFreeAccess(multi); err != nil {
		t.Fatalf("valid multi-model config failed: %v", err)
	}
	gotMulti := multi.EffectiveModels()
	if len(gotMulti) != 2 || gotMulti[0].MinTier != FreeAccessTierTestDrive || gotMulti[1].MinTier != FreeAccessTierEntryPaid {
		t.Fatalf("multi EffectiveModels: %+v", gotMulti)
	}
	for _, bad := range []RouterBackendFreeAccessConfig{
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free"},
			{ModelID: "ALPHA-FREE", PaidModelID: "alpha2", UpstreamID: "alpha2-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha", PaidModelID: "alpha", UpstreamID: "alpha-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "ns/alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha-free", UpstreamID: "alpha-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", MinTier: "vip"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "Alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free"},
		}},
	} {
		if err := validateRouterBackendFreeAccess(bad); err == nil {
			t.Fatalf("expected error for %+v", bad)
		}
	}
}
