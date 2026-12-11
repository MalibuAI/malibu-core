package router

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Every $0 free SKU the OpenRouter catalog can advertise must be a declared
// free model in coordinator billing, so wholesale statements bill it $0 too.
// No listing sets FreeID today, so this guards free ids added later.
func TestOpenRouterFreeIDsAreDeclaredWholesaleFreeSKUs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "coordinator", "internal", "billing", "formula.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "var wholesaleFreeModels = map[string]struct{}{")
	if start < 0 {
		t.Fatal("wholesaleFreeModels not found in coordinator billing")
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatal("wholesaleFreeModels block not terminated")
	}
	declared := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([^"]+)":\s*\{\}`).FindAllStringSubmatch(src[start:start+end], -1) {
		declared[m[1]] = true
	}
	if len(declared) == 0 {
		t.Fatal("no declared wholesale free SKUs parsed")
	}
	for _, listing := range openRouterListings {
		if listing.FreeID == "" {
			continue
		}
		if key := config.NormalizeModelKey(listing.FreeID); !strings.HasSuffix(strings.ToLower(strings.TrimSpace(listing.FreeID)), "-free") || !declared[key] {
			t.Errorf("OpenRouter listing %q advertises free id %q, which coordinator billing does not declare as a wholesale free SKU", listing.PoolID, listing.FreeID)
		}
	}
}
