package config

import "testing"

func TestAffiliateNewTermsValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*AffiliateConfig)
		ok   bool
	}{
		"off by default":   {func(a *AffiliateConfig) { *a = DefaultAffiliateConfig() }, true},
		"on with a start":  {func(*AffiliateConfig) {}, true},
		"on without start": {func(a *AffiliateConfig) { a.NewTermsSinceUTC = "" }, false},
		"bad start":        {func(a *AffiliateConfig) { a.NewTermsSinceUTC = "2030-01-01" }, false},
		"no crypto rate":   {func(a *AffiliateConfig) { a.PaygCryptoBps = 0 }, false},
		"rate above half":  {func(a *AffiliateConfig) { a.UnlimitedBps = 5001 }, false},
		"gift above limit": {func(a *AffiliateConfig) { a.BuyerUnlimitedGiftCredits = 20_000_001 }, false},
		"gift without start": {func(a *AffiliateConfig) {
			*a = DefaultAffiliateConfig()
			a.BuyerUnlimitedGiftCredits = 1
		}, false},
		"negative gift window": {func(a *AffiliateConfig) { a.BuyerGiftWindowDays = -1 }, false},
		"negative hold":        {func(a *AffiliateConfig) { a.CardHoldDays = -1 }, false},
	} {
		c := Config{Affiliate: DefaultAffiliateConfig()}
		c.Affiliate.PaygCryptoBps, c.Affiliate.PaygCardBps, c.Affiliate.UnlimitedBps = 1000, 500, 2000
		c.Affiliate.NewTermsSinceUTC = "2030-01-01T00:00:00Z"
		tc.edit(&c.Affiliate)
		if err := c.validateAffiliate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
