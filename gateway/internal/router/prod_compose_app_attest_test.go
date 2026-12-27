package router

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// SPEC-006-R046: the guest block in the measured prod
// config, when present, takes its App IDs only from the encrypted env and
// never accepts development App Attest keys. While it is absent the block is
// off (the default).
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
		return
	}
	if v, ok := block["allow_development"]; ok && v != false {
		t.Fatalf("prod app_attest_guest.allow_development = %v; must be false or absent", v)
	}
	if ids, ok := block["app_ids"]; ok && ids != "env:APPATTEST_GUEST_APP_IDS" {
		t.Fatal("prod app_attest_guest.app_ids must be env:APPATTEST_GUEST_APP_IDS, never a literal")
	}
	if block["enabled"] == true && block["unfunded_accounts"] != true {
		t.Fatal("prod app_attest_guest needs unfunded_accounts on whenever it is enabled")
	}
}
