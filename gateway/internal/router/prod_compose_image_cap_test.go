package router

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/testcerts"
)

// prodGatewayYAMLForTest renders deploy/tee/docker-compose.prod.yaml's
// measured gateway_yaml template the way its config-init does (placeholders
// filled, the models fragment appended under router_backend), with stand-in
// values for the encrypted env, and sets every env: reference it names.
func prodGatewayYAMLForTest(t *testing.T, fragment string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "tee", "docker-compose.prod.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Templates struct {
			GatewayYAML string `yaml:"gateway_yaml"`
		} `yaml:"x-malibu-templates"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	tmpl := compose.Templates.GatewayYAML
	if tmpl == "" {
		t.Fatal("prod compose has no gateway_yaml template")
	}
	repl := strings.NewReplacer(
		"@@GATEWAY_PUBLIC_BASE_URL@@", "https://gateway.example.test",
		"@@COORDINATOR_BUYER_URL@@", "https://coordinator.example.test",
		"@@COORDINATOR_OPERATOR_URL@@", "https://coordinator.example.test",
		"@@ROUTER_BACKEND_BASE_URL@@", "https://router.example.test",
		"@@CAPACITY_MONTHLY_BUDGET_USD@@", "1000",
		"@@CAPACITY_TIER1_PERCENT@@", "50",
	)
	rendered := repl.Replace(tmpl)
	rendered = regexp.MustCompile(`(?m)^@@WHOLESALE_ACCOUNT_IDS_YAML@@$`).ReplaceAllString(rendered, "    - acct-wholesale-test")
	rendered = regexp.MustCompile(`(?m)^@@CONCURRENCY_EXEMPT_IDS_YAML@@$`).ReplaceAllString(rendered, "          - acct-exempt-test")
	if strings.Contains(rendered, "@@") {
		t.Fatalf("unrendered placeholder left in the prod template: %q", regexp.MustCompile(`@@[A-Z0-9_]+@@`).FindString(rendered))
	}
	rendered += fragment
	cert := testcerts.NewClient(t)
	for _, m := range regexp.MustCompile(`env:([A-Z][A-Z0-9_]*)`).FindAllStringSubmatch(rendered, -1) {
		v := "test-" + strings.ToLower(m[1]) + "-" + strings.Repeat("k", 48)
		switch {
		case m[1] == "COORDINATOR_CLIENT_CERT_PEM":
			v = cert.CertBase64()
		case m[1] == "COORDINATOR_CLIENT_KEY_PEM":
			v = cert.KeyBase64()
		case strings.HasSuffix(m[1], "_URL"):
			v = "https://proxy.example.test:8443"
		case m[1] == "COORDINATOR_PAYOUT_TOKEN":
			// The payout token must pass the entropy check.
			v = strings.Repeat("0123456789abcdef", 4)
		case m[1] == "APPATTEST_GUEST_APP_IDS":
			v = "ABCDE12345.tech.malibu.ios"
		}
		t.Setenv(m[1], v)
	}
	return rendered
}

const prodModelsFragmentForTest = `  image_models:
    - id: test/image-model
      upstream_id: test-image-upstream
      owned_by: test
      sizes: ["1024x1024"]
      qualities: ["standard"]
      max_images: 4
`

// The measured prod config must give the gateway 16
// image job slots, so one account (a quarter of the cap) can run a 4-image
// batch at once instead of 1 job.
func TestProdComposeImageConcurrencyGivesOneAccountFourSlots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(prodGatewayYAMLForTest(t, prodModelsFragmentForTest)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load rendered prod config: %v", err)
	}
	global := cfg.RouterBackend.ImageJobConcurrency()
	if global != 16 {
		t.Fatalf("prod image job cap = %d, want 16", global)
	}
	if got := imageAccountCap(global); got != 4 {
		t.Fatalf("prod per-account image cap = %d, want 4", got)
	}
	var l imageJobLimiter
	for i := range 4 {
		if !l.acquire("acct-partner", global) {
			t.Fatalf("job %d of a 4-image batch refused", i+1)
		}
	}
	if l.acquire("acct-partner", global) {
		t.Fatal("one account held a 5th image job")
	}
	// Three other accounts take 4 each: the instance is then full.
	for _, acct := range []string{"acct-a", "acct-b", "acct-c"} {
		for i := range 4 {
			if !l.acquire(acct, global) {
				t.Fatalf("%s job %d refused below the instance cap", acct, i+1)
			}
		}
	}
	if l.acquire("acct-late", global) {
		t.Fatal("a 17th image job was admitted")
	}
}

// The models fragment arrives unmeasured; it must not be able to override the
// measured image job cap. config-init drops a plain line setting it; any other
// form reaches the gateway, which refuses the duplicate key.
func TestProdComposeFragmentCannotSetImageConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	fragment := "  image_max_concurrency: 64\n" + prodModelsFragmentForTest
	if err := os.WriteFile(path, []byte(prodGatewayYAMLForTest(t, fragment)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(path)
	if err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Fatalf("a models fragment overriding the measured image_max_concurrency: err = %v, want a duplicate key error", err)
	}
}
