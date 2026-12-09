package buyer

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVQIHWP4z8DwHwAFgAI/ScLtiAAAAABJRU5ErkJggg=="

func TestValidateVisionContentPreservesImageOnlyAndMixedOrder(t *testing.T) {
	content := fmt.Sprintf(`[{"type":"text","text":"first"},{"type":"image_url","image_url":{"url":"data:image/png;base64,%s","detail":"auto"}},{"type":"text","text":"last"}]`, onePixelPNG)
	hasVision, status, code, message := validateVisionContent([]chatMessage{{Role: "user", Content: []byte(content)}})
	if !hasVision || status != 0 || code != "" || message != "" {
		t.Fatalf("mixed input = (%v,%d,%q,%q), want accepted vision", hasVision, status, code, message)
	}
	imageOnly := fmt.Sprintf(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]`, onePixelPNG)
	hasVision, status, code, message = validateVisionContent([]chatMessage{{Role: "user", Content: []byte(imageOnly)}})
	if !hasVision || status != 0 || code != "" || message != "" {
		t.Fatalf("image-only input = (%v,%d,%q,%q), want accepted vision", hasVision, status, code, message)
	}
}

func TestValidateVisionContentRejectsNonCanonicalAndDuplicateMedia(t *testing.T) {
	for _, content := range []string{
		`[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]`,
		fmt.Sprintf(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s\n"}}]`, onePixelPNG),
		fmt.Sprintf(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s","url":"data:image/png;base64,%s"}}]`, onePixelPNG, onePixelPNG),
	} {
		if _, status, _, _ := validateVisionContent([]chatMessage{{Role: "user", Content: []byte(content)}}); status == 0 {
			t.Fatalf("content unexpectedly accepted: %s", content)
		}
	}
}

func TestProviderSupportsVisionRequiresEntireQualifiedTuple(t *testing.T) {
	q := config.VisionQualificationConfig{
		ProviderID: "provider-1", BinaryVersion: "1.2.3", HardwareChip: "Apple M2 Ultra", RAMGB: 64, MaxContextTokens: 32768, MaxConcurrency: 1,
		ModelID: visionModelID, ModelHash: "model-hash", ModelHashAlgorithm: "sha256", WeightsManifestSHA256: "weights",
		ProcessorDigest: "processor", Runtime: engineClassNative, RuntimeRevision: "runtime-revision", MediaProfile: visionMediaProfile, QualificationDigest: "evidence",
	}
	p := pool.Provider{
		ProviderID: q.ProviderID, BinaryVersion: q.BinaryVersion, RAMGB: q.RAMGB, MaxContextTokens: q.MaxContextTokens, MaxConcurrency: q.MaxConcurrency,
		ModelID: q.ModelID, ModelHash: q.ModelHash, ModelHashAlgorithm: q.ModelHashAlgorithm, WeightsManifestSHA256: q.WeightsManifestSHA256, RuntimeSource: engineClassNative, HardwareCapacity: &pool.ProviderHardwareCapacity{Chip: q.HardwareChip},
		VisionRuntimeCapabilities: []pool.VisionRuntimeCapability{{ModelID: q.ModelID, ModelHash: q.ModelHash, ModelHashAlgorithm: q.ModelHashAlgorithm, WeightsManifestSHA256: q.WeightsManifestSHA256, ProcessorDigest: q.ProcessorDigest, Runtime: q.Runtime, RuntimeRevision: q.RuntimeRevision, MediaProfile: q.MediaProfile}},
	}
	if !providerSupportsVision(p, []config.VisionQualificationConfig{q}) {
		t.Fatal("fully qualified provider was rejected")
	}
	p.MaxConcurrency++
	if providerSupportsVision(p, []config.VisionQualificationConfig{q}) {
		t.Fatal("capacity-mismatched provider was accepted")
	}
}

func TestSetVisionQualificationsReplacesLiveList(t *testing.T) {
	p, q := visionRegressionProvider()
	s := &Server{}
	if s.providerSupportsVision(p) {
		t.Fatal("provider qualified before any qualification was set")
	}
	next := []config.VisionQualificationConfig{q}
	if !s.SetVisionQualifications(next) {
		t.Fatal("setting a new list reported no change")
	}
	next[0].ProviderID = "mutated-after-set"
	if !s.providerSupportsVision(p) {
		t.Fatal("the set list is not the one providerSupportsVision reads (or it aliases the caller's slice)")
	}
	if s.SetVisionQualifications([]config.VisionQualificationConfig{q}) {
		t.Fatal("an identical list reported a change")
	}
	other := q
	other.QualificationDigest = "other-evidence"
	if !s.SetVisionQualifications([]config.VisionQualificationConfig{other}) || !s.providerSupportsVision(p) {
		t.Fatal("a changed qualification digest was not applied")
	}
	other.ProviderID = "another-provider"
	if !s.SetVisionQualifications([]config.VisionQualificationConfig{other}) || s.providerSupportsVision(p) {
		t.Fatal("replacing the list left the old provider qualified")
	}
	if !s.SetVisionQualifications(nil) || s.providerSupportsVision(p) {
		t.Fatal("clearing the list left a provider qualified")
	}
}

func TestDispatchBodyForProviderCheckedKeepsTextSelectionSnapshot(t *testing.T) {
	var server *Server // Text dispatch must not consult live pool state.
	req := chatRequest{Model: "buyer-model", raw: []byte(`{"model":"buyer-model","messages":[{"role":"user","content":"hello"}]}`)}
	body, err := server.dispatchBodyForProviderChecked(req, pool.Provider{ModelID: "selected-model"})
	if err != nil || !bytes.Contains(body, []byte(`"model":"selected-model"`)) {
		t.Fatalf("text dispatch body = %s, err = %v", body, err)
	}
}

func TestProviderSupportsVisionMultiModelProfiles(t *testing.T) {
	q := config.VisionQualificationConfig{
		ProviderID: "provider-gemma4", BinaryVersion: "1.9.0", HardwareChip: "Apple M3 Ultra", RAMGB: 256, MaxContextTokens: 32768, MaxConcurrency: 1,
		ModelID: "mlx-community/gemma-4-26b-a4b-it-4bit", ModelHash: "model-hash", ModelHashAlgorithm: "macprovider.snapshot-manifest.v1", WeightsManifestSHA256: "weights",
		ProcessorDigest: "processor", Runtime: engineClassNative, RuntimeRevision: "runtime-revision", MediaProfile: "gemma4-inline-v1", QualificationDigest: "evidence",
	}
	p := pool.Provider{
		ProviderID: q.ProviderID, BinaryVersion: q.BinaryVersion, RAMGB: q.RAMGB, MaxContextTokens: q.MaxContextTokens, MaxConcurrency: q.MaxConcurrency,
		ModelID: q.ModelID, ModelHash: q.ModelHash, ModelHashAlgorithm: q.ModelHashAlgorithm, WeightsManifestSHA256: q.WeightsManifestSHA256, RuntimeSource: engineClassNative, HardwareCapacity: &pool.ProviderHardwareCapacity{Chip: q.HardwareChip},
		VisionRuntimeCapabilities: []pool.VisionRuntimeCapability{{ModelID: q.ModelID, ModelHash: q.ModelHash, ModelHashAlgorithm: q.ModelHashAlgorithm, WeightsManifestSHA256: q.WeightsManifestSHA256, ProcessorDigest: q.ProcessorDigest, Runtime: q.Runtime, RuntimeRevision: q.RuntimeRevision, MediaProfile: q.MediaProfile}},
	}
	if !providerSupportsVision(p, []config.VisionQualificationConfig{q}) {
		t.Fatal("qualified gemma4-inline-v1 provider was rejected")
	}
	s := &Server{}
	s.SetVisionQualifications([]config.VisionQualificationConfig{q})
	if !s.modelHasVisionQualification(q.ModelID) {
		t.Fatal("modelHasVisionQualification did not recognize qualified non-qwen2vl model")
	}
	if s.modelHasVisionQualification("zai-org/glm-5.3-flash-uncensored") {
		t.Fatal("unqualified model unexpectedly reported vision qualification")
	}
	qBadProfile := q
	qBadProfile.MediaProfile = "unknown-profile"
	p.VisionRuntimeCapabilities[0].MediaProfile = "unknown-profile"
	if providerSupportsVision(p, []config.VisionQualificationConfig{qBadProfile}) {
		t.Fatal("unsupported media profile was unexpectedly accepted")
	}
}
