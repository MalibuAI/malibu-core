package config

import (
	"strings"
	"testing"
)

func TestValidateRouterBackendImageModels(t *testing.T) {
	good := RouterBackendImageModelConfig{ID: "org/img", UpstreamID: "up", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 4}
	rb := RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{good}}
	if err := ValidateRouterBackendImageModels(rb); err != nil {
		t.Fatalf("good config: %v", err)
	}
	if good.Timeout() != 120 {
		t.Fatalf("default timeout = %d", good.Timeout())
	}
	cases := map[string]func(*RouterBackendImageModelConfig){
		"uppercase id":     func(m *RouterBackendImageModelConfig) { m.ID = "Org/Img" },
		"untrimmed id":     func(m *RouterBackendImageModelConfig) { m.ID = " org/img " },
		"default id":       func(m *RouterBackendImageModelConfig) { m.ID = "default" },
		"no upstream":      func(m *RouterBackendImageModelConfig) { m.UpstreamID = " " },
		"no sizes":         func(m *RouterBackendImageModelConfig) { m.Sizes = nil },
		"bad size":         func(m *RouterBackendImageModelConfig) { m.Sizes = []string{"1024X1024"} },
		"dup quality":      func(m *RouterBackendImageModelConfig) { m.Qualities = []string{"hd", "hd"} },
		"zero max":         func(m *RouterBackendImageModelConfig) { m.MaxImages = 0 },
		"max too big":      func(m *RouterBackendImageModelConfig) { m.MaxImages = MaxImageModelImages + 1 },
		"timeout too long": func(m *RouterBackendImageModelConfig) { m.TimeoutSeconds = MaxImageModelTimeoutSeconds + 1 },
		"http base":        func(m *RouterBackendImageModelConfig) { m.BaseURL = "http://example.com"; m.APIKey = "k" },
		"base without key": func(m *RouterBackendImageModelConfig) { m.BaseURL = "https://example.com" },
		"empty alias":      func(m *RouterBackendImageModelConfig) { m.Aliases = []string{" "} },
	}
	for name, mut := range cases {
		m := good
		mut(&m)
		if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{m}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageMaxConcurrency: MaxImageJobConcurrency + 1}); err == nil {
		t.Fatal("image_max_concurrency above the cap accepted")
	}
	if (RouterBackendConfig{}).ImageJobConcurrency() != DefaultImageJobConcurrency {
		t.Fatal("default image job concurrency")
	}
	dup := good
	dup.ID = "org/img2"
	dup.Aliases = []string{"ORG/IMG"}
	if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{good, dup}}); err == nil || !strings.Contains(err.Error(), "used twice") {
		t.Fatalf("alias colliding with another id: %v", err)
	}
}

func TestMediaModelsRejectReservedKeys(t *testing.T) {
	base := RouterBackendConfig{Enabled: true, BaseURL: "https://router.example", APIKey: "k"}
	for _, tc := range []struct {
		name string
		id   string
		al   []string
	}{
		{"malibu prefix id", "malibu/img", nil},
		{"malibu prefix alias", "img", []string{"malibu/img2"}},
		{"default alias", "img", []string{"default"}},
	} {
		rb := base
		rb.ImageModels = []RouterBackendImageModelConfig{{ID: tc.id, UpstreamID: "u", Aliases: tc.al, Sizes: []string{"1024x1024"}, Qualities: []string{"low"}, MaxImages: 1}}
		if err := ValidateRouterBackendImageModels(rb); err == nil {
			t.Fatalf("%s: image model accepted", tc.name)
		}
		rb = base
		rb.VideoModels = []RouterBackendVideoModelConfig{{ID: tc.id, UpstreamID: "u", Aliases: tc.al, Sizes: []string{"720x1280"}, Seconds: []int{4}}}
		if err := ValidateRouterBackendVideoModels(rb); err == nil {
			t.Fatalf("%s: video model accepted", tc.name)
		}
	}
}

func TestMediaModelsAllowedAccountsValidationAndMatching(t *testing.T) {
	goodImg := RouterBackendImageModelConfig{
		ID: "partner/img", UpstreamID: "up", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1,
		AllowedAccounts: []string{"acct_partner_a", "acct_partner_b"},
	}
	if !goodImg.IsRestricted() || !goodImg.AllowsAccount("acct_partner_a") || goodImg.AllowsAccount("acct_other") || goodImg.AllowsAccount("") {
		t.Fatalf("AllowsAccount mismatch on restricted image model")
	}
	unrestricted := RouterBackendImageModelConfig{ID: "pub/img", UpstreamID: "up", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1}
	if unrestricted.IsRestricted() || !unrestricted.AllowsAccount("") || !unrestricted.AllowsAccount("acct_other") {
		t.Fatalf("unrestricted image model should allow all accounts")
	}
	if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{goodImg}}); err != nil {
		t.Fatalf("valid allowed_accounts rejected: %v", err)
	}
	for name, bad := range map[string][]string{
		"empty entry": {"acct_a", ""},
		"whitespace":  {" acct_a"},
		"duplicate":   {"acct_a", "acct_a"},
		"too long":    {strings.Repeat("a", maxMediaAllowedAccountBytes+1)},
	} {
		m := goodImg
		m.AllowedAccounts = bad
		if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{m}}); err == nil {
			t.Errorf("%s: accepted invalid allowed_accounts", name)
		}
	}
	tooMany := make([]string, maxMediaAllowedAccounts+1)
	for i := range tooMany {
		tooMany[i] = strings.Repeat("a", 5) + string(rune('a'+i%26)) + string(rune('0'+i/26))
	}
	m := goodImg
	m.AllowedAccounts = tooMany
	if err := ValidateRouterBackendImageModels(RouterBackendConfig{ImageModels: []RouterBackendImageModelConfig{m}}); err == nil {
		t.Fatal("accepted more than max allowed_accounts")
	}
}
