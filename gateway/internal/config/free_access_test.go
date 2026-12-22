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
}
