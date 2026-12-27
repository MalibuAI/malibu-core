package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const (
	testRelayBase      = "https://relay.example/_relay/video"
	testBuyerRefSecret = "test-only-buyer-ref-secret-0123456789abcdef"
)

func relayVideoModel() RouterBackendVideoModelConfig {
	return RouterBackendVideoModelConfig{
		ID: "org/relay-vid", UpstreamID: "up", BaseURL: testRelayBase, APIKey: "k",
		Sizes: []string{"720x1280"}, Seconds: []int{4}, InputReference: true, BuyerRef: true,
	}
}

func TestVideoBuyerRefConfigValidation(t *testing.T) {
	good := RouterBackendConfig{
		VideoRelayBaseURLs:  []string{"HTTPS://Relay.Example:443/_relay/video/"},
		VideoBuyerRefSecret: testBuyerRefSecret,
		VideoModels:         []RouterBackendVideoModelConfig{relayVideoModel()},
	}
	if err := ValidateRouterBackendVideoModels(good); err != nil {
		t.Fatalf("good config: %v", err)
	}
	cases := map[string]func(*RouterBackendConfig){
		"buyer_ref without bases":  func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = nil },
		"buyer_ref without secret": func(rb *RouterBackendConfig) { rb.VideoBuyerRefSecret = "" },
		"buyer_ref short secret": func(rb *RouterBackendConfig) {
			rb.VideoBuyerRefSecret = strings.Repeat("s", MinVideoBuyerRefSecretBytes-1)
		},
		"buyer_ref other path":      func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{"https://relay.example/_relay/other"} },
		"buyer_ref host-only match": func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{"https://relay.example"} },
		"buyer_ref other host":      func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{"https://relay2.example/_relay/video"} },
		"http relay base":           func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{"http://relay.example/_relay/video"} },
		"relay base with query":     func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{testRelayBase + "?x=1"} },
		"relay base not absolute":   func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{"relay.example/_relay/video"} },
		"relay base twice":          func(rb *RouterBackendConfig) { rb.VideoRelayBaseURLs = []string{testRelayBase, testRelayBase + "/"} },
		"dimension too small": func(rb *RouterBackendConfig) {
			rb.VideoInputReferenceMaxDimension = MinVideoInputReferenceMaxDimension - 1
		},
		"dimension too large": func(rb *RouterBackendConfig) {
			rb.VideoInputReferenceMaxDimension = MaxVideoInputReferenceMaxDimension + 1
		},
		"dimension negative": func(rb *RouterBackendConfig) { rb.VideoInputReferenceMaxDimension = -1 },
	}
	for name, mut := range cases {
		rb := good
		rb.VideoRelayBaseURLs = append([]string(nil), good.VideoRelayBaseURLs...)
		mut(&rb)
		err := ValidateRouterBackendVideoModels(rb)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "relay.example") || strings.Contains(err.Error(), testBuyerRefSecret) {
			t.Errorf("%s: error echoes a base URL or the secret: %v", name, err)
		}
	}
	// Without the flag, missing buyer reference configuration is a runtime
	// refusal of start frames, not a startup error.
	noFlag := relayVideoModel()
	noFlag.BuyerRef = false
	if err := ValidateRouterBackendVideoModels(RouterBackendConfig{VideoModels: []RouterBackendVideoModelConfig{noFlag}}); err != nil {
		t.Fatalf("relay model without buyer_ref and without secret: %v", err)
	}
	if d := (RouterBackendConfig{}).VideoInputReferenceDimension(); d != DefaultVideoInputReferenceMaxDimension {
		t.Fatalf("default dimension = %d", d)
	}
	if d := (RouterBackendConfig{VideoInputReferenceMaxDimension: 8192}).VideoInputReferenceDimension(); d != 8192 {
		t.Fatalf("dimension = %d", d)
	}
}

func TestIsVideoRelayBaseExactMatch(t *testing.T) {
	rb := RouterBackendConfig{VideoRelayBaseURLs: []string{testRelayBase}}
	for base, want := range map[string]bool{
		testRelayBase:                             true,
		testRelayBase + "/":                       true,
		"HTTPS://RELAY.EXAMPLE:443/_relay/video":  true,
		"https://relay.example":                   false,
		"https://relay.example/_relay/video/v1":   false,
		"https://relay.example/_relay/videos":     false,
		"http://relay.example/_relay/video":       false,
		"https://relay.example:8443/_relay/video": false,
		"https://evil.example/_relay/video":       false,
		"https://relay.example.evil/_relay/video": false,
		"": false,
	} {
		if got := rb.IsVideoRelayBase(base); got != want {
			t.Errorf("IsVideoRelayBase(%q) = %v, want %v", base, got, want)
		}
	}
	if (RouterBackendConfig{}).IsVideoRelayBase(testRelayBase) {
		t.Fatal("empty base list matched")
	}
	if !LooksLikeVideoRelayBase(testRelayBase) || !LooksLikeVideoRelayBase("https://x.example/_relay") || LooksLikeVideoRelayBase("https://x.example/v1") || !LooksLikeVideoRelayBase("https://x.example/_RELAY/Video") {
		t.Fatal("LooksLikeVideoRelayBase")
	}
}

func TestVideoBuyerRefKeyRules(t *testing.T) {
	for name, secret := range map[string]string{
		"leading space":  " " + testBuyerRefSecret,
		"trailing CR":    testBuyerRefSecret + "\r",
		"trailing LF":    testBuyerRefSecret + "\n",
		"all whitespace": strings.Repeat(" ", 40),
		"one byte":       strings.Repeat("s", 64),
		"one zero byte":  strings.Repeat("0", 64),
	} {
		if _, ok := (RouterBackendConfig{VideoBuyerRefSecret: secret}).VideoBuyerRefKey(); ok {
			t.Errorf("%s: accepted", name)
		}
		if _, ok := (RouterBackendConfig{VideoBuyerRefSecret: secret}).VideoBuyerRefFingerprint(); ok {
			t.Errorf("%s: fingerprinted", name)
		}
	}
	rb := RouterBackendConfig{VideoBuyerRefSecret: testBuyerRefSecret}
	fp, ok := rb.VideoBuyerRefFingerprint()
	// Pinned: deploy/tee/check_env_file.py computes the same value.
	if !ok || fp != "8221b6af" {
		t.Fatalf("fingerprint = %q %v", fp, ok)
	}
	if fp2, _ := (RouterBackendConfig{VideoBuyerRefSecret: testBuyerRefSecret + "x"}).VideoBuyerRefFingerprint(); fp2 == fp {
		t.Fatal("fingerprint does not depend on the secret")
	}
	if fp3, _ := rb.VideoBuyerRefFingerprint(); fp3 != fp {
		t.Fatal("fingerprint is not stable")
	}
	// buyer_ref with a whitespace-padded secret fails validation.
	bad := RouterBackendConfig{
		VideoRelayBaseURLs:  []string{testRelayBase},
		VideoBuyerRefSecret: testBuyerRefSecret + " ",
		VideoModels:         []RouterBackendVideoModelConfig{relayVideoModel()},
	}
	if err := ValidateRouterBackendVideoModels(bad); err == nil {
		t.Fatal("buyer_ref with a padded secret accepted")
	}
}

func TestVideoBuyerRefKeyLength(t *testing.T) {
	if _, ok := (RouterBackendConfig{VideoBuyerRefSecret: testBuyerRefSecret[:31]}).VideoBuyerRefKey(); ok {
		t.Fatal("31-byte secret accepted")
	}
	if k, ok := (RouterBackendConfig{VideoBuyerRefSecret: testBuyerRefSecret[:32]}).VideoBuyerRefKey(); !ok || len(k) != 32 {
		t.Fatal("32-byte secret refused")
	}
}

func TestResolveVideoRelayEnv(t *testing.T) {
	t.Setenv(EnvVideoBuyerRefSecret, testBuyerRefSecret)
	t.Setenv(EnvVideoRelayBaseURLs, " "+testRelayBase+" ,, https://relay2.example/_relay/video ,")
	var rb RouterBackendConfig
	if err := rb.resolveVideoRelayEnv(); err != nil {
		t.Fatal(err)
	}
	if rb.VideoBuyerRefSecret != testBuyerRefSecret {
		t.Fatal("secret not read from the environment")
	}
	if len(rb.VideoRelayBaseURLs) != 2 || rb.VideoRelayBaseURLs[0] != testRelayBase || rb.VideoRelayBaseURLs[1] != "https://relay2.example/_relay/video" {
		t.Fatalf("bases = %q", rb.VideoRelayBaseURLs)
	}

	// Explicit config wins over the environment.
	explicit := RouterBackendConfig{VideoRelayBaseURLs: []string{"https://cfg.example/_relay/video"}, VideoBuyerRefSecret: "env:TEST_BUYER_REF_ALT"}
	t.Setenv("TEST_BUYER_REF_ALT", strings.Repeat("a", 40))
	if err := explicit.resolveVideoRelayEnv(); err != nil {
		t.Fatal(err)
	}
	if explicit.VideoBuyerRefSecret != strings.Repeat("a", 40) || len(explicit.VideoRelayBaseURLs) != 1 {
		t.Fatalf("explicit config overridden: %+v", explicit.VideoRelayBaseURLs)
	}
	// An explicit env: reference to an unset variable fails the load.
	missing := RouterBackendConfig{VideoBuyerRefSecret: "env:TEST_BUYER_REF_UNSET_VAR"}
	if err := missing.resolveVideoRelayEnv(); err == nil {
		t.Fatal("unset env reference accepted")
	}
	// Nothing configured anywhere: both stay empty.
	t.Setenv(EnvVideoBuyerRefSecret, "")
	t.Setenv(EnvVideoRelayBaseURLs, "")
	var empty RouterBackendConfig
	if err := empty.resolveVideoRelayEnv(); err != nil || empty.VideoBuyerRefSecret != "" || len(empty.VideoRelayBaseURLs) != 0 {
		t.Fatalf("empty env: %v %+v", err, empty)
	}
}

// The relay base rules shared with the TEE preflight (deploy/tee/
// check_env_file.py, tested against the same file): every base the TEE
// checker accepts, the gateway accepts with the same normalized form.
func TestVideoRelayBaseSharedVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/relay_base_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []struct {
			URL        string `json:"url"`
			Gateway    bool   `json:"gateway"`
			TEE        bool   `json:"tee"`
			Normalized string `json:"normalized"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Vectors) == 0 {
		t.Fatalf("vectors: %v", err)
	}
	for _, v := range doc.Vectors {
		if v.TEE && !v.Gateway {
			t.Errorf("%q: the TEE checker may not accept what the gateway refuses", v.URL)
		}
		rb := RouterBackendConfig{VideoRelayBaseURLs: SplitVideoRelayBaseURLs(v.URL)}
		got := len(rb.VideoRelayBaseURLs) == 1 && validateRouterBackendURL(rb.VideoRelayBaseURLs[0], "f") == nil
		if got != v.Gateway {
			t.Errorf("%q: gateway accepts = %v, want %v", v.URL, got, v.Gateway)
		}
		if got && v.Normalized != "" && NormalizeVideoBaseURL(rb.VideoRelayBaseURLs[0]) != v.Normalized {
			t.Errorf("%q: normalized %q, want %q", v.URL, NormalizeVideoBaseURL(rb.VideoRelayBaseURLs[0]), v.Normalized)
		}
	}
}
