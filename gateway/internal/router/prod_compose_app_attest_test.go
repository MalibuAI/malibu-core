package router

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-006-R046: the guest block in the measured prod config is enabled,
// takes its App IDs only from the encrypted env, keeps unfunded_accounts on,
// never accepts development App Attest keys, and loads with the default
// model and daily limits.
func TestProdComposeAppAttestGuestBlock(t *testing.T) {
	raw := prodGatewayYAMLForTest(t, prodModelsFragmentForTest)
	var doc struct {
		Features struct {
			AppAttestGuest map[string]any `yaml:"app_attest_guest"`
		} `yaml:"features"`
	}
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	block := doc.Features.AppAttestGuest
	if block == nil {
		t.Fatal("prod features.app_attest_guest must be present")
	}
	if block["enabled"] != true {
		t.Fatalf("prod app_attest_guest.enabled = %v; want true", block["enabled"])
	}
	if v, ok := block["allow_development"]; ok && v != false {
		t.Fatalf("prod app_attest_guest.allow_development = %v; must be false or absent", v)
	}
	if block["app_ids"] != "env:APPATTEST_GUEST_APP_IDS" {
		t.Fatalf("prod app_attest_guest.app_ids = %v; must be env:APPATTEST_GUEST_APP_IDS, never a literal", block["app_ids"])
	}
	if block["unfunded_accounts"] != true {
		t.Fatal("prod app_attest_guest needs unfunded_accounts on whenever it is enabled")
	}

	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load rendered prod config: %v", err)
	}
	aa := cfg.Features.AppAttestGuest
	if !aa.Enabled || !aa.UnfundedAccounts || aa.AllowDevelopment {
		t.Fatalf("unexpected prod app_attest_guest flags: enabled=%v unfunded=%v allow_dev=%v", aa.Enabled, aa.UnfundedAccounts, aa.AllowDevelopment)
	}
	if aa.Model != "deepseek-v4.1-flash-1214-uncensored-tee" {
		t.Fatalf("prod app_attest_guest.model = %q, want deepseek-v4.1-flash-1214-uncensored-tee", aa.Model)
	}
	if aa.PerDeviceDailyMessages != 10 || aa.GlobalDailyMessages != 2000 {
		t.Fatalf("prod app_attest_guest daily limits = (%d, %d), want (10, 2000)", aa.PerDeviceDailyMessages, aa.GlobalDailyMessages)
	}
}
