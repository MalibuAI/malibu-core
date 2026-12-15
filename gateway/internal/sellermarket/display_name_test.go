package sellermarket

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
)

// The models the live /v1/seller/providers list offers sellers today
// (2026-12-15). Each must read like its catalog/models display_name.
var sellerListedModels = []string{
	"anthropic/claude-fable-5.2",
	"anthropic/claude-opus-5.5",
	"anthropic/claude-sonnet-5.5",
	"deepseek/deepseek-v4-pro-0813",
	"deepseek/deepseek-v4.1-flash",
	"deepseek/deepseek-v4.1-flash-1214",
	"deepseek/deepseek-v4.1-flash-1214-uncensored",
	"deepseek/deepseek-v4.1-flash-uncensored",
	"google/gemini-4-neon",
	"moonshotai/kimi-k3",
	"moonshotai/kimi-k3.1-pro",
	"moonshotai/kimi-k3.1-pro-uncensored",
	"openai/gpt-6.2-astra",
	"qwen/qwen-4-35b-a3b-uncensored",
	"z-ai/glm-5.3",
}

func TestHumanizeModelIDMatchesCatalogDisplayNames(t *testing.T) {
	for _, id := range sellerListedModels {
		var entry struct {
			ID          string `toml:"id"`
			DisplayName string `toml:"display_name"`
		}
		path := filepath.Join("..", "..", "..", "catalog", "models", filepath.FromSlash(id)+".toml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if _, err := toml.Decode(string(raw), &entry); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if entry.ID != id || entry.DisplayName == "" {
			t.Fatalf("%s: unexpected catalog entry %+v", path, entry)
		}
		if got := HumanizeModelID(id); got != entry.DisplayName {
			t.Errorf("HumanizeModelID(%q) = %q, catalog display_name %q", id, got, entry.DisplayName)
		}
	}
	for in, want := range map[string]string{"": "", "  ": "", "plain-model-7b": "Plain Model 7B"} {
		if got := HumanizeModelID(in); got != want {
			t.Errorf("HumanizeModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCatalogProvidersAlwaysHaveDisplayNames(t *testing.T) {
	hints := make([]CatalogModelHint, 0, len(sellerListedModels)+1)
	for _, id := range sellerListedModels {
		hints = append(hints, CatalogModelHint{ModelID: id})
	}
	// A catalog display name from the caller wins over the fallback.
	hints = append(hints, CatalogModelHint{ModelID: "qwen/qwen-9-test", DisplayName: "Qwen Nine Test"})
	total := 0
	for _, p := range BuildCatalogProviders(hints) {
		for _, m := range p.SupportedModels {
			total++
			if m.DisplayName == "" {
				t.Errorf("%s %s: empty display_name", p.ID, m.ModelID)
			}
			if m.ModelID == "google/gemini-4-neon" && m.DisplayName != "Gemini 4 Neon" {
				t.Errorf("%s %s: display_name %q", p.ID, m.ModelID, m.DisplayName)
			}
			if m.ModelID == "qwen/qwen-9-test" && m.DisplayName != "Qwen Nine Test" {
				t.Errorf("%s %s: caller display_name not used, got %q", p.ID, m.ModelID, m.DisplayName)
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
		// No single documented prefix: see the comments in CuratedProviders.
		"zai": "", "aws_bedrock_mantle": "", "venice": "", "together": "",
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
