package router

import (
	"testing"

	"github.com/augstar/macprovider-gateway/internal/childgate"
)

// TestChildGateFoldMatchesMediaFloor proves tee-router's child-safety gate
// folds text exactly as the media safety floor does (SPEC-054 R038 Layer 1).
func TestChildGateFoldMatchesMediaFloor(t *testing.T) {
	for r := rune(0); r <= 0x10FFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		if isIgnoredSafetyRune(r) != childgate.IgnoredRune(r) {
			t.Fatalf("ignored rune mismatch at %U", r)
		}
		if foldSafetyConfusable(r) != childgate.FoldConfusable(r) {
			t.Fatalf("confusable fold mismatch at %U", r)
		}
	}
}
