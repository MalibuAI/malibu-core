package billing

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// FuzzGoldenBillingSettlementFormula fuzzes billing credit calculation, model
// key normalization, and routed bound math with extreme/negative/injection
// inputs while proving valid pricing inputs still compute accurately.
func FuzzGoldenBillingSettlementFormula(f *testing.F) {
	f.Add("qwen3-32b", int64(100), int64(50), int64(10), int64(200), int64(400))
	f.Add("Qwen3-32B:latest", int64(0), int64(0), int64(0), int64(1), int64(1))
	f.Add("'; DROP TABLE prepaid_balances;--", int64(-1), int64(10_000_001), int64(-5), int64(999999999), int64(999999999))
	f.Add("", int64(1<<62), int64(1<<62), int64(0), int64(100_000_000), int64(100_000_000))

	// Prove valid input passes with non-negative credits and conservation
	vp, vc := int64(1000), int64(500)
	valid := ComputeCreditsWithCache(&vp, nil, &vc, nil, UsageProviderReported, FaultNone, RateCardEntry{
		PromptCreditsPerMtok:     1000,
		CompletionCreditsPerMtok: 2000,
	}, 1_000_000, 8000)
	if valid.FaultFlag != FaultNone || valid.GrossCredits <= 0 || valid.ProviderCredits+valid.OperatorCredits != valid.GrossCredits {
		f.Fatalf("valid billing computation failed conservation: %+v", valid)
	}

	f.Fuzz(func(t *testing.T, model string, promptTok, compTok, cachedTok, inRate, outRate int64) {
		_ = NormalizeModelKey(model)
		if inRate < 0 || outRate < 0 || inRate > 1_000_000_000 || outRate > 1_000_000_000 {
			return
		}
		p, c, ch := promptTok, compTok, cachedTok
		res := ComputeCreditsWithCache(&p, &ch, &c, nil, UsageProviderReported, FaultNone, RateCardEntry{
			PromptCreditsPerMtok:     inRate,
			CompletionCreditsPerMtok: outRate,
		}, 1_000_000, 8000)
		if res.FaultFlag == FaultNone {
			if res.GrossCredits < 0 || res.ProviderCredits < 0 || res.OperatorCredits < 0 {
				t.Fatalf("negative credits without fault: %+v", res)
			}
			if res.ProviderCredits+res.OperatorCredits != res.GrossCredits {
				t.Fatalf("credit conservation violated: provider(%d)+operator(%d) != gross(%d)",
					res.ProviderCredits, res.OperatorCredits, res.GrossCredits)
			}
		}
	})
}

// FuzzGoldenBillingSettlementMediaPricing proves the SPEC-005 §2.1e media
// arithmetic: an admitted price is exactly the table row, the bound is
// units x price, and a close never bills more than the hold or a
// non-succeeded job anything, with billed + refunded = bound.
func FuzzGoldenBillingSettlementMediaPricing(f *testing.F) {
	f.Add("image", "img", "1024x1024", "hd", int64(4), int64(40), "succeeded", int64(2))
	f.Add("image", "IMG ", "1024X1024", "HD", int64(16), int64(1<<40), "succeeded", int64(99))
	f.Add("video", "vid", "720p", "", int64(3600), int64(1<<40), "succeeded", int64(-5))
	f.Add("video", "vid", "720p", "", int64(61), int64(8), "failed", int64(61))
	f.Add("image", "'; DROP TABLE media_holds;--", "", "", int64(-1), int64(0), "timed_out", int64(1<<62))
	f.Add("audio", "img", "1024x1024", "hd", int64(1), int64(1), "cancelled", int64(1))

	f.Fuzz(func(t *testing.T, kind, model, size, quality string, units, unitPrice int64, outcome string, delivered int64) {
		if unitPrice <= 0 || unitPrice > config.MaxMediaUnitCredits {
			unitPrice = 1
		}
		card := config.MediaRateCard{
			"img": {Kind: config.MediaKindImage, Images: []config.MediaImageRate{{Size: "1024x1024", Quality: "hd", CreditsPerImage: unitPrice}}},
			"vid": {Kind: config.MediaKindVideo, Videos: []config.MediaVideoRate{{Resolution: "720p", MaxDurationSeconds: config.MaxMediaVideoSeconds, CreditsPerSecond: unitPrice}}},
		}
		if err := card.Validate(); err != nil {
			t.Fatalf("seed card invalid: %v", err)
		}
		price, err := ResolveMediaPrice(card, kind, model, size, quality, units)
		if err != nil {
			if !errors.Is(err, ErrMediaInvalid) && !errors.Is(err, ErrMediaUnpriced) {
				t.Fatalf("unexpected error class: %v", err)
			}
			return
		}
		if price.UnitCredits != unitPrice || units <= 0 {
			t.Fatalf("resolved %+v for units=%d price=%d", price, units, unitPrice)
		}
		bound, err := mediaCredits(units, price.UnitCredits)
		if err != nil || bound <= 0 || bound/units != price.UnitCredits {
			t.Fatalf("bound = %d, %v", bound, err)
		}
		billed, gross, refunded, err := mediaSettlement(outcome, delivered, units, price.UnitCredits, bound)
		if err != nil {
			t.Fatalf("mediaSettlement: %v", err)
		}
		if billed < 0 || billed > units || gross < 0 || gross > bound || refunded < 0 || gross+refunded != bound || gross != billed*price.UnitCredits {
			t.Fatalf("settlement billed=%d gross=%d refunded=%d bound=%d", billed, gross, refunded, bound)
		}
		if outcome != MediaOutcomeSucceeded && gross != 0 {
			t.Fatalf("outcome %q billed %d", outcome, gross)
		}
		if _, _, _, err := mediaSettlement(outcome, delivered, units, price.UnitCredits, bound+1); err == nil {
			t.Fatal("mismatched bound accepted")
		}
	})
}

// FuzzGoldenSellerLedgerValidation fuzzes address and tx_hash validation.
func FuzzGoldenSellerLedgerValidation(f *testing.F) {
	f.Add("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", "0x1111111111111111111111111111111111111111111111111111111111111111")
	f.Add("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", "0xbad")
	f.Add(zeroEVMAddress, "")
	f.Add("0x000000000000000000000000000000000000dEaD", "0xzzzz")
	if _, err := validateNonZeroEVMAddress("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, addr, txHash string) {
		if c, err := validateNonZeroEVMAddress(addr); err == nil && (c == "" || c == zeroEVMAddress) {
			t.Fatalf("bad addr %q", c)
		}
		if tx, err := validateTxHashHex(txHash); err == nil && len(tx) != 66 {
			t.Fatalf("bad tx %q", tx)
		}
	})
}

// FuzzGoldenUnlimitedPlanCoverageAndFairUse checks the two pure rules behind
// zero-bound Unlimited admission: only the exact covered model (never an
// -uncensored or :fast variant) is covered, and fair-use units are
// non-negative, saturate instead of overflowing, and never shrink when a
// request uses more tokens.
func FuzzGoldenUnlimitedPlanCoverageAndFairUse(f *testing.F) {
	f.Add("deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", int64(100_000), int64(60_000), int64(4_000))
	f.Add("deepseek-v4.1-flash-uncensored", "deepseek/deepseek-v4.1-flash", int64(1), int64(2), int64(3))
	f.Add("deepseek/deepseek-v4.1-flash:fast", "deepseek/deepseek-v4.1-flash", int64(-5), int64(0), int64(-1))
	f.Add("DeepSeek/DeepSeek-V4.1-Flash", "deepseek-v4.1-flash", int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64))
	cfg := config.DefaultUnlimitedPlanConfig()
	f.Fuzz(func(t *testing.T, model, normalized string, prompt, cached, completion int64) {
		lower := strings.ToLower(model + " " + normalized)
		if IsUnlimitedCoveredModel(model, normalized) && (strings.Contains(lower, "uncensored") || strings.Contains(lower, ":fast") || strings.Contains(lower, "flash-fast")) {
			t.Fatalf("variant %q / %q must not be covered", model, normalized)
		}
		u := unlimitedFairUseUnits(cfg, prompt, cached, completion)
		if u < 0 {
			t.Fatalf("negative fair-use units %d", u)
		}
		if completion < math.MaxInt64 {
			if more := unlimitedFairUseUnits(cfg, prompt, cached, completion+1); more < u {
				t.Fatalf("fair-use units shrank: %d -> %d", u, more)
			}
		}
	})
}
