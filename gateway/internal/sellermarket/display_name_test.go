package sellermarket

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// Every routed catalog model that the seller provider fan-out would list
// must get its catalog/models display_name from CatalogDisplayName. A new
// model whose name the humanizer does not reproduce fails here until it is
// added to catalogDisplayNameOverrides.
func TestCatalogDisplayNamesMatchCatalog(t *testing.T) {
	root := filepath.Join("..", "..", "..", "catalog", "models")
	checked := 0
	catalogIDs := map[string]string{} // lowercased id -> trust_tier
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".toml") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var entry struct {
			ID          string `toml:"id"`
			DisplayName string `toml:"display_name"`
			TrustTier   string `toml:"trust_tier"`
		}
		if _, err := toml.Decode(string(raw), &entry); err != nil {
			t.Errorf("decode %s: %v", path, err)
			return nil
		}
		if entry.ID == "" {
			return nil // not a model file (orphan lists and similar)
		}
		catalogIDs[strings.ToLower(entry.ID)] = entry.TrustTier
		// TEE and local Mac models never reach the seller list.
		if entry.TrustTier != "routed" || !sellerListable(entry.ID) {
			return nil
		}
		checked++
		if got := CatalogDisplayName(entry.ID); got != entry.DisplayName {
			t.Errorf("CatalogDisplayName(%q) = %q, catalog display_name %q (add it to catalogDisplayNameOverrides)", entry.ID, got, entry.DisplayName)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	// Today 27 routed catalog models map onto a seller provider.
	if checked < 20 {
		t.Fatalf("checked only %d seller-listable catalog models", checked)
	}
	// No stale override: each key is still a routed catalog model.
	for id := range catalogDisplayNameOverrides {
		if catalogIDs[id] != "routed" {
			t.Errorf("catalogDisplayNameOverrides[%q]: not a routed catalog/models id (remove or rename it)", id)
		}
	}
}

func sellerListable(modelID string) bool {
	for _, p := range BuildCatalogProviders([]CatalogModelHint{{ModelID: modelID}}) {
		if len(p.SupportedModels) > 0 {
			return true
		}
	}
	return false
}

func TestHumanizeModelIDEdgeCases(t *testing.T) {
	for in, want := range map[string]string{
		"":                               "",
		"  ":                             "",
		"plain-model-7b":                 "Plain Model 7B",
		"acme/\u00e9clair-2":             "\u00c9clair 2",
		"google/gemini-4-neon":           "Gemini 4 Neon",
		"openai/gpt-6.2-astra":           "GPT-6.2 Astra",
		"qwen/qwen-4-35b-a3b-uncensored": "Qwen 4 35B A3B Uncensored",
	} {
		if got := HumanizeModelID(in); got != want {
			t.Errorf("HumanizeModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCatalogProvidersAlwaysHaveDisplayNames(t *testing.T) {
	hints := []CatalogModelHint{
		{ModelID: "anthropic/claude-opus-5.5"},
		{ModelID: "google/gemini-4-neon"},
		{ModelID: "openai/gpt-oss-120b"},
		{ModelID: "qwen/qwen-4-35b-a3b-uncensored"},
		{ModelID: "deepseek/deepseek-v4.1-flash"},
		{ModelID: "moonshotai/kimi-k3"},
		{ModelID: "z-ai/glm-5.3"},
		// A catalog display name from the caller wins over the fallback.
		{ModelID: "qwen/qwen-9-test", DisplayName: "Qwen Nine Test"},
	}
	want := map[string]string{
		"google/gemini-4-neon": "Gemini 4 Neon",
		"openai/gpt-oss-120b":  "gpt-oss-120b",
		"qwen/qwen-9-test":     "Qwen Nine Test",
	}
	total := 0
	for _, p := range BuildCatalogProviders(hints) {
		for _, m := range p.SupportedModels {
			total++
			if m.DisplayName == "" {
				t.Errorf("%s %s: empty display_name", p.ID, m.ModelID)
			}
			if w, ok := want[m.ModelID]; ok && m.DisplayName != w {
				t.Errorf("%s %s: display_name %q, want %q", p.ID, m.ModelID, m.DisplayName, w)
			}
		}
	}
	if total == 0 {
		t.Fatal("no supported models mapped")
	}
}

func TestKeyPrefixHints(t *testing.T) {
	want := map[string]string{
		"anthropic": "sk-ant-", "openai": "sk-", "google_ai_studio": "AIza", "moonshot": "sk-",
		"openrouter": "sk-or-", "deepseek": "sk-", "fireworks": "fw_",
		"groq": "gsk_", "alibaba_dashscope_cn": "sk-",
		// No single documented prefix: see the comments in CuratedProviders.
		"zai": "", "zai_coding": "", "mistral": "", "meta_llama": "",
		"aws_bedrock_mantle": "", "venice": "", "together": "",
		"akashml": "", "concentrate": "", "bankr": "",
		"uncensored_ai": "", "mordiem": "", "engy": "", "capminal": "",
		"baseten": "", "ollama_cloud": "", "morpheus": "", "cheaperinference": "",
		"jatevo": "", "aiflow": "", "dolphin": "", "blazeapi": "", "inferhub": "",
		"neuralwatt": "", "oneapi": "", "orbio": "", "pareto_inference": "",
		"dot": "", "zerog_compute": "", "nararouter": "", "softforge": "",
	}
	for _, p := range CuratedProviders() {
		hint, ok := want[p.ID]
		if !ok {
			t.Errorf("provider %s has no expected key_prefix_hint in this test", p.ID)
			continue
		}
		if p.KeyPrefixHint != hint {
			t.Errorf("%s key_prefix_hint = %q, want %q", p.ID, p.KeyPrefixHint, hint)
		}
	}
}
