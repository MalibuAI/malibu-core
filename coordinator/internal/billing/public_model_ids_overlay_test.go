package billing

import (
	"slices"
	"sync"
	"testing"
)

func TestPublicModelIDsOverlayAllowlistImmutabilityAndPrecedence(t *testing.T) {
	overlay := map[string]string{
		"nova-2":     "vendor/nova-2",
		"pool/inner": "vendor/inner",
		"pool:p1/x":  "vendor/x",
	}

	// Overlay-only public ID persists its immutable canonical key, never the mutable alias.
	if got := CanonicalKeyModelWithOverlay("nova-2", overlay); got != "vendor/nova-2" {
		t.Fatalf("CanonicalKeyModelWithOverlay(nova-2) = %q, want vendor/nova-2", got)
	}
	if got := CanonicalKeyModelWithOverlay("malibu/nova-2", overlay); got != "vendor/nova-2" {
		t.Fatalf("CanonicalKeyModelWithOverlay(malibu/nova-2) = %q, want vendor/nova-2", got)
	}

	// Deduplicates dynamic alias and canonical key to a single immutable canonical entry.
	saved, err := NormalizeAllowedKeyModelsWithOverlay([]string{"nova-2", "vendor/nova-2"}, overlay)
	if err != nil {
		t.Fatalf("NormalizeAllowedKeyModelsWithOverlay: %v", err)
	}
	if !slices.Equal(saved, []string{"vendor/nova-2"}) {
		t.Fatalf("saved allowlist = %v, want [vendor/nova-2]", saved)
	}

	// After overlay removal, persisted canonical key still authorizes canonical model
	// and fails closed on the removed dynamic public ID.
	if !AllowedKeyModelWithOverlay(saved, "vendor/nova-2", nil) {
		t.Fatal("persisted canonical key stopped authorizing vendor/nova-2 after overlay removal")
	}
	if AllowedKeyModelWithOverlay(saved, "nova-2", nil) {
		t.Fatal("removed overlay alias nova-2 should fail closed")
	}

	// After overlay remap, persisted canonical key stays scoped to vendor/nova-2.
	remapped := map[string]string{"nova-2": "vendor/nova-3"}
	if AllowedKeyModelWithOverlay(saved, "nova-2", remapped) {
		t.Fatal("remapped alias nova-2 -> vendor/nova-3 must not match allowlist for vendor/nova-2")
	}
	if !AllowedKeyModelWithOverlay(saved, "vendor/nova-2", remapped) {
		t.Fatal("vendor/nova-2 should remain allowed after alias remap")
	}

	// Pool-scoped keys are ignored by overlay lookup.
	if got := NormalizeModelKeyWithOverlay("pool:p1/x", overlay); got != "pool:p1/x" {
		t.Fatalf("pool-scoped key rewritten by overlay: got %q", got)
	}
}

func TestRateKeyForWithOverlay(t *testing.T) {
	table := map[string]RateCardEntry{
		"vendor/nova-2": {PromptCreditsPerMtok: 1000, CompletionCreditsPerMtok: 2000},
	}
	overlay := map[string]string{"nova-2": "vendor/nova-2"}

	key, entry := RateKeyForWithOverlay(table, "nova-2", overlay)
	if key != "vendor/nova-2" || entry.PromptCreditsPerMtok != 1000 {
		t.Fatalf("RateKeyForWithOverlay(nova-2) = (%q, %+v), want vendor/nova-2 @ 1000", key, entry)
	}
	// Compiled / direct match still works with nil overlay.
	if k, _ := RateKeyForWithOverlay(table, "vendor/nova-2", nil); k != "vendor/nova-2" {
		t.Fatalf("RateKeyForWithOverlay(vendor/nova-2, nil) = %q, want vendor/nova-2", k)
	}
	// Removed overlay fails closed (no match).
	if k, _ := RateKeyForWithOverlay(table, "nova-2", nil); k != "" {
		t.Fatalf("RateKeyForWithOverlay(nova-2, nil) = %q, want empty", k)
	}
}

func TestStorePublicModelIDsOverlayConcurrentAccess(t *testing.T) {
	var s Store
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (i+j)%2 == 0 {
					s.SetPublicModelIDsOverlay(map[string]string{"nova-2": "vendor/nova-2"})
				} else {
					s.SetPublicModelIDsOverlay(nil)
				}
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = s.NormalizeKeyAllowedModels([]string{"vendor/nova-2"})
				p2c, _ := s.PublicModelIDsOverlay()
				_ = AllowedKeyModelWithOverlay([]string{"vendor/nova-2"}, "nova-2", p2c)
			}
		}()
	}
	wg.Wait()
}
