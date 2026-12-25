package billing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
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
	// Legacy/manually stored alias entry must never widen through the mutable overlay on remap.
	if AllowedKeyModelWithOverlay([]string{"nova-2"}, "vendor/nova-3", remapped) {
		t.Fatal("legacy stored alias nova-2 widened to vendor/nova-3 after overlay remap")
	}

	// Pool-scoped keys are ignored by overlay lookup.
	if got := NormalizeModelKeyWithOverlay("pool:p1/x", overlay); got != "pool:p1/x" {
		t.Fatalf("pool-scoped key rewritten by overlay: got %q", got)
	}

	// SetPublicModelIDsOverlay normalizes uppercase/whitespace/malibu/ keys and drops reserved entries.
	var normStore Store
	normStore.SetPublicModelIDsOverlay(map[string]string{
		"  Malibu/Nova-2  ": "  VENDOR/NOVA-2  ",
		"default":           "vendor/bad",
		"pool:p1/x":         "vendor/bad",
		"bad-malibu":        "malibu/vendor/bad",
	})
	p2c, c2p := normStore.PublicModelIDsOverlay()
	if len(p2c) != 1 || p2c["nova-2"] != "vendor/nova-2" || c2p["vendor/nova-2"] != "nova-2" {
		t.Fatalf("unexpected normalized overlay: p2c=%v c2p=%v", p2c, c2p)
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

func TestAdmitRoutedHoldWithDynamicPublicModelIDsOverlay(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-overlay", 10_000)

	store.SetPublicModelIDsOverlay(map[string]string{"nova-2": "vendor/nova-2"})
	saved, err := store.NormalizeKeyAllowedModels([]string{"nova-2"})
	if err != nil {
		t.Fatalf("NormalizeKeyAllowedModels: %v", err)
	}
	if !slices.Equal(saved, []string{"vendor/nova-2"}) {
		t.Fatalf("saved allowlist = %v, want [vendor/nova-2]", saved)
	}
	if _, _, err := store.UpdateKeyBudget(ctx, "acct-overlay", "key_ov", KeyBudgetUpdate{
		SetAllowedModels: true,
		AllowedModels:    saved,
	}, nil, now); err != nil {
		t.Fatalf("UpdateKeyBudget: %v", err)
	}

	admit := func(reqID, model, norm string) error {
		_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           "acct-overlay",
			RequestID:           reqID,
			Model:               model,
			NormalizedModel:     norm,
			Funding:             RoutedFundingPrepaid,
			MaxPromptTokens:     10_000,
			MaxOutputTokens:     5_000,
			PromptRatePerMtok:   1000,
			CompletionRateMtok:  2000,
			GlobalMultiplierPPM: 1_000_000,
			KeyID:               "key_ov",
			Now:                 now,
		})
		return err
	}

	if err := admit("r1", "nova-2", "vendor/nova-2"); err != nil {
		t.Fatalf("expected nova-2 admitted under active overlay, got %v", err)
	}
	if err := admit("r2", "vendor/nova-2", "vendor/nova-2"); err != nil {
		t.Fatalf("expected vendor/nova-2 admitted, got %v", err)
	}
	if err := admit("r3", "vendor/other", "vendor/other"); !errors.Is(err, ErrKeyModelNotAllowed) {
		t.Fatalf("expected ErrKeyModelNotAllowed for vendor/other, got %v", err)
	}

	// Remap nova-2 -> vendor/nova-3: persisted canonical key still admits vendor/nova-2,
	// while nova-2 and vendor/nova-3 are refused.
	store.SetPublicModelIDsOverlay(map[string]string{"nova-2": "vendor/nova-3"})
	if err := admit("r4", "vendor/nova-2", "vendor/nova-2"); err != nil {
		t.Fatalf("expected vendor/nova-2 still admitted after remap, got %v", err)
	}
	if err := admit("r5", "nova-2", "vendor/nova-3"); !errors.Is(err, ErrKeyModelNotAllowed) {
		t.Fatalf("expected ErrKeyModelNotAllowed for remapped nova-2, got %v", err)
	}
	if err := admit("r6", "vendor/nova-3", "vendor/nova-3"); !errors.Is(err, ErrKeyModelNotAllowed) {
		t.Fatalf("expected ErrKeyModelNotAllowed for vendor/nova-3, got %v", err)
	}

	// Clear overlay: vendor/nova-2 remains admitted, removed alias fails closed.
	store.SetPublicModelIDsOverlay(nil)
	if err := admit("r7", "vendor/nova-2", "vendor/nova-2"); err != nil {
		t.Fatalf("expected vendor/nova-2 admitted after overlay removal, got %v", err)
	}
	if err := admit("r8", "nova-2", "nova-2"); !errors.Is(err, ErrKeyModelNotAllowed) {
		t.Fatalf("expected ErrKeyModelNotAllowed for removed nova-2, got %v", err)
	}
}
