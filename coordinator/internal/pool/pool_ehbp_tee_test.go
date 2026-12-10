package pool

import "testing"

// TEE models are served only by the gateway's TEE route: EHBP provider
// resolution never picks a pool provider for a -tee model.
func TestProviderServesModelEntryNeverServesTEEModels(t *testing.T) {
	tee := "deepseek/deepseek-v4.1-flash-uncensored-tee"
	for _, p := range []Provider{{ModelID: tee}, {ServedModelID: tee}, {ModelID: "x", SupportedModels: []string{tee}}} {
		for _, model := range []string{tee, "DeepSeek/DeepSeek-V4.1-Flash-Uncensored-TEE", "deepseek-v4.1-flash-uncensored-tee", "deep\u017feek/deepseek-v4.1-flash-uncensored-tee"} {
			if providerServesModelEntry(p, model) {
				t.Errorf("providerServesModelEntry(%+v, %q) = true, want false", p, model)
			}
		}
	}
	if !providerServesModelEntry(Provider{ModelID: "qwen/qwen3-8b"}, "qwen/qwen3-8b") {
		t.Error("non-TEE model must still match")
	}
}
