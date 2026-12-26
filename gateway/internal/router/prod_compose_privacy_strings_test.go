package router

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-049-R020: the operator selected the 0.11.0 code_bound_attested set for
// production. The measured prod config must load with that selection, and the
// /v1/models disclosure built from it must carry the whole 0.11.0 set.
func TestProdComposeSelectsCodeBoundDisclosureV0110(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(prodGatewayYAMLForTest(t, prodModelsFragmentForTest)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load rendered prod config: %v", err)
	}
	pc := cfg.Features.PrivacyClass
	if !pc.Enabled {
		t.Fatal("prod privacy_class is not enabled")
	}
	if pc.CodeBoundDisclosureStrings != config.PrivacyDisclosureStringsV0110 {
		t.Fatalf("prod code_bound_disclosure_strings = %q, want %q", pc.CodeBoundDisclosureStrings, config.PrivacyDisclosureStringsV0110)
	}
	d := newOperatorConstrainedPrivacyDisclosure(nil, nil, pc.CodeBoundDisclosureStrings)
	if d.Scope != privacyCodeBoundScopeV011 {
		t.Fatalf("prod disclosure scope = %q, want the 0.11.0 scope", d.Scope)
	}
	if !slices.Equal(d.Protects, privacyCodeBoundProtectsV011) || !slices.Equal(d.ResidualRisks, privacyCodeBoundResidualRisksV011) {
		t.Fatal("prod disclosure lists are not the whole 0.11.0 set")
	}
}
