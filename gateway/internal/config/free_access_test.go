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
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", MaxOutputTokens: -1},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", MaxOutputTokens: ModelMaxOutputTokensCeiling + 1},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", ContextWindow: -1},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", ContextWindow: FreeAccessMaxContextWindowCeiling + 1},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "-free", PaidModelID: "alpha", UpstreamID: "alpha-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "malibu/pool/alpha", UpstreamID: "alpha-free"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", StartsAt: "2026-12-01"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", ExpiresAt: "tomorrow"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", StartsAt: "2027-01-01T00:00:00Z", ExpiresAt: "2027-01-01T00:00:00Z"},
		}},
		{Enabled: true, Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", StartsAt: "2027-01-02T00:00:00Z", ExpiresAt: "2027-01-01T00:00:00Z"},
		}},
	} {
		if err := validateRouterBackendFreeAccess(bad); err == nil {
			t.Fatalf("expected error for %+v", bad)
		}
	}

	bounded := RouterBackendFreeAccessConfig{
		Enabled: true,
		Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", MaxOutputTokens: 8192, ContextWindow: 65536},
		},
	}
	if err := validateRouterBackendFreeAccess(bounded); err != nil {
		t.Fatalf("valid bounded config failed: %v", err)
	}
	if got := bounded.EffectiveModels(); got[0].MaxOutputTokens != 8192 || got[0].ContextWindow != 65536 {
		t.Fatalf("EffectiveModels dropped bounds: %+v", got[0])
	}

	windowed := RouterBackendFreeAccessConfig{
		Enabled: true,
		Models: []RouterBackendFreeAccessModelConfig{
			{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free", StartsAt: " 2026-12-31T19:00:00-05:00 ", ExpiresAt: "2027-02-01T00:00:00.9Z"},
			{ModelID: "beta-free", PaidModelID: "beta", UpstreamID: "beta-free", ExpiresAt: "2027-03-01T12:00:00Z"},
		},
	}
	if err := validateRouterBackendFreeAccess(windowed); err != nil {
		t.Fatalf("valid windowed config failed: %v", err)
	}
	gotWin := windowed.EffectiveModels()
	if gotWin[0].StartsAt != "2027-01-01T00:00:00Z" || gotWin[0].ExpiresAt != "2027-02-01T00:00:00Z" {
		t.Fatalf("EffectiveModels must normalize window to RFC 3339 UTC: %+v", gotWin[0])
	}
	if gotWin[1].StartsAt != "" || gotWin[1].ExpiresAt != "2027-03-01T12:00:00Z" {
		t.Fatalf("open-ended start must stay empty: %+v", gotWin[1])
	}

	models := []RouterBackendModelConfig{
		{ID: "deepseek/deepseek-v4.1-flash-1214", Aliases: []string{"deepseek-v4.1-flash-1214"}},
		{ID: "zai-org/glm-5.3-flash"},
	}
	for _, tc := range []struct {
		name string
		rb   RouterBackendConfig
		ok   bool
	}{
		{"match_alias_malibu_prefix", RouterBackendConfig{
			Models: models,
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: true,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "x-free", PaidModelID: "malibu/DEEPSEEK-V4.1-FLASH-1214", UpstreamID: "x-free"}},
			},
		}, true},
		{"match_normalized_key", RouterBackendConfig{
			Models: models,
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: true,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "glm-free", PaidModelID: "z-ai/glm-5.3-flash", UpstreamID: "glm-free"}},
			},
		}, true},
		{"hybrid_discovery_skips_cross_check", RouterBackendConfig{
			Models:    models,
			Discovery: RouterBackendDiscoveryConfig{Enabled: true},
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: true,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "x-free", PaidModelID: "discovered-model", UpstreamID: "x-free"}},
			},
		}, true},
		{"missing_paid_model", RouterBackendConfig{
			Models: models,
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: true,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "x-free", PaidModelID: "nonexistent", UpstreamID: "x-free"}},
			},
		}, false},
		{"disabled_skips_cross_check", RouterBackendConfig{
			Models: models,
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: false,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "x-free", PaidModelID: "nonexistent", UpstreamID: "x-free"}},
			},
		}, true},
		{"empty_models_skips_cross_check", RouterBackendConfig{
			FreeAccess: RouterBackendFreeAccessConfig{
				Enabled: true,
				Models:  []RouterBackendFreeAccessModelConfig{{ModelID: "x-free", PaidModelID: "nonexistent", UpstreamID: "x-free"}},
			},
		}, true},
	} {
		if err := validateRouterBackendFreeAccessModels(tc.rb); (err == nil) != tc.ok {
			t.Fatalf("%s: want ok=%v, got err=%v", tc.name, tc.ok, err)
		}
	}
}
