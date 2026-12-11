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
