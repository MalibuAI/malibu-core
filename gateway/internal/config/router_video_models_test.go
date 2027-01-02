package config

import (
	"strings"
	"testing"
)

func TestValidateRouterBackendVideoModels(t *testing.T) {
	good := RouterBackendVideoModelConfig{ID: "org/vid", UpstreamID: "up", Sizes: []string{"720x1280"}, Seconds: []int{8, 4}}
	rb := RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{good}}
	if err := ValidateRouterBackendVideoModels(rb); err != nil {
		t.Fatalf("good config: %v", err)
	}
	withTTL := good
	withTTL.ContentTTLSeconds = 23 * 3600
	if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{withTTL}}); err != nil {
		t.Fatalf("content_ttl_s 23h rejected: %v", err)
	}
	if good.Timeout() != 1800 || rb.VideoActivePerAccount() != DefaultVideoActivePerAccount || rb.VideoActiveJobs() != DefaultVideoActiveJobs {
		t.Fatalf("defaults: timeout %d, per account %d, total %d", good.Timeout(), rb.VideoActivePerAccount(), rb.VideoActiveJobs())
	}
	cases := map[string]func(*RouterBackendVideoModelConfig){
		"uppercase id":     func(m *RouterBackendVideoModelConfig) { m.ID = "Org/Vid" },
		"no upstream":      func(m *RouterBackendVideoModelConfig) { m.UpstreamID = "" },
		"no sizes":         func(m *RouterBackendVideoModelConfig) { m.Sizes = nil },
		"bad size":         func(m *RouterBackendVideoModelConfig) { m.Sizes = []string{"720X1280"} },
		"no seconds":       func(m *RouterBackendVideoModelConfig) { m.Seconds = nil },
		"zero seconds":     func(m *RouterBackendVideoModelConfig) { m.Seconds = []int{0} },
		"seconds too long": func(m *RouterBackendVideoModelConfig) { m.Seconds = []int{MaxVideoModelSeconds + 1} },
		"dup seconds":      func(m *RouterBackendVideoModelConfig) { m.Seconds = []int{4, 4} },
		"timeout too long": func(m *RouterBackendVideoModelConfig) { m.TimeoutSeconds = MaxVideoModelTimeoutSeconds + 1 },
		"http base":        func(m *RouterBackendVideoModelConfig) { m.BaseURL = "http://example.com"; m.APIKey = "k" },
		"base without key": func(m *RouterBackendVideoModelConfig) { m.BaseURL = "https://example.com" },
		"ttl too short":    func(m *RouterBackendVideoModelConfig) { m.ContentTTLSeconds = MinVideoContentTTLSeconds - 1 },
		"ttl too long":     func(m *RouterBackendVideoModelConfig) { m.ContentTTLSeconds = MaxVideoContentTTLSeconds + 1 },
		"negative ttl":     func(m *RouterBackendVideoModelConfig) { m.ContentTTLSeconds = -1 },
	}
	for name, mut := range cases {
		m := good
		mut(&m)
		if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{m}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	clash := RouterBackendConfig{
		ImageModels: []RouterBackendImageModelConfig{{ID: "org/vid"}},
		VideoModels: []RouterBackendVideoModelConfig{good},
	}
	if err := ValidateRouterBackendVideoModels(clash); err == nil {
		t.Fatal("video model id shared with an image model accepted")
	}
	for _, bad := range []RouterBackendConfig{{VideoMaxActivePerAccount: MaxVideoActivePerAccount + 1}, {VideoMaxActive: -1}} {
		if err := ValidateRouterBackendVideoModels(bad); err == nil {
			t.Fatalf("cap out of range accepted: %+v", bad)
		}
	}
}

func TestVideoModelsOneKeyPerBase(t *testing.T) {
	rb := RouterBackendConfig{BaseURL: "https://up.example", APIKey: "k0", VideoModels: []RouterBackendVideoModelConfig{
		{ID: "a/v", UpstreamID: "v", BaseURL: "https://UP.example/", APIKey: "k1", Sizes: []string{"720x1280"}, Seconds: []int{4}},
		{ID: "b/v", UpstreamID: "v", BaseURL: "https://up.example", APIKey: "k2", Sizes: []string{"720x1280"}, Seconds: []int{4}},
	}}
	if err := ValidateRouterBackendVideoModels(rb); err == nil || strings.Contains(err.Error(), "k1") || strings.Contains(err.Error(), "k2") {
		t.Fatalf("two keys at one base: %v", err)
	}
	rb.VideoModels[1].APIKey = "k1"
	if err := ValidateRouterBackendVideoModels(rb); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"HTTPS://Up.Example/v1/":    "https://up.example/v1",
		"https://up.example:443":    "https://up.example",
		"https://up.example:8443/":  "https://up.example:8443",
		"https://up.example/a%2Fb/": "https://up.example/a%2Fb",
	} {
		if got := NormalizeVideoBaseURL(in); got != want {
			t.Fatalf("NormalizeVideoBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVideoModelsAllowedAccounts(t *testing.T) {
	good := RouterBackendVideoModelConfig{
		ID: "partner/vid", UpstreamID: "up", Sizes: []string{"1280x720"}, Seconds: []int{5},
		AllowedAccounts: []string{"acct_partner_a"},
	}
	if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{good}}); err != nil {
		t.Fatalf("valid video allowed_accounts rejected: %v", err)
	}
	if !good.IsRestricted() || !good.AllowsAccount("acct_partner_a") || good.AllowsAccount("acct_other") || good.AllowsAccount("") {
		t.Fatal("video AllowsAccount mismatch")
	}
	bad := good
	bad.AllowedAccounts = []string{"acct_a", "acct_a"}
	if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{bad}}); err == nil {
		t.Fatal("duplicate video allowed_accounts accepted")
	}
}

func TestValidateRouterBackendVideoModelEndReference(t *testing.T) {
	m := RouterBackendVideoModelConfig{ID: "org/vid", UpstreamID: "up", Sizes: []string{"720x1280"}, Seconds: []int{4}, EndReference: true}
	err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{m}})
	if err == nil || !strings.Contains(err.Error(), "end_reference requires input_reference") {
		t.Fatalf("end_reference without input_reference: %v", err)
	}
	m.InputReference = true
	if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{m}}); err != nil {
		t.Fatalf("end_reference with input_reference: %v", err)
	}
}
