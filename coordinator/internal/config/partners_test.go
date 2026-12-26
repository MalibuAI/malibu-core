package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestPartnersConfigDefaults(t *testing.T) {
	var c PartnersConfig
	if c.PayableAfterDaysOrDefault() != 120 || c.ReconcileIntervalOrDefault() != 900 {
		t.Fatal(c.PayableAfterDaysOrDefault(), c.ReconcileIntervalOrDefault())
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("empty PartnersConfig should validate: %v", err)
	}
	c = PartnersConfig{PayableAfterDays: 30, ReconcileIntervalSeconds: 5}
	if c.PayableAfterDaysOrDefault() != 30 || c.ReconcileIntervalOrDefault() != 60 {
		t.Fatal(c.PayableAfterDaysOrDefault(), c.ReconcileIntervalOrDefault())
	}
}

func TestPartnersConfigApplicationTermsVersion(t *testing.T) {
	for v, valid := range map[string]bool{"": true, "2027-01-05": true, "---": false, "v 1": false, " v1": false} {
		if err := (PartnersConfig{ApplicationTermsVersion: v}).Validate(); (err == nil) != valid {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

func TestPartnersConfigWholesaleValidation(t *testing.T) {
	valid := PartnersConfig{
		WholesaleAccounts: []PartnerWholesaleAccountConfig{
			{
				AccountID:               "acct_pool_1",
				Label:                   "Pool A",
				Notes:                   "House pool",
				RebateModel:             "glm-5.3",
				RebateMinMonthlyCredits: 5_000_000,
				RebateBps:               500,
			},
			{
				AccountID: "acct_pool_2",
				RebateBps: 5000,
			},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid wholesale config rejected: %v", err)
	}

	tooMany := make([]PartnerWholesaleAccountConfig, MaxPartnerWholesaleAccounts+1)
	for i := range tooMany {
		tooMany[i] = PartnerWholesaleAccountConfig{AccountID: fmt.Sprintf("acct_%d", i)}
	}

	cases := map[string]PartnersConfig{
		"empty account id":      {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "  "}}},
		"unsafe account id":     {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct bad!"}}},
		"duplicate account id":  {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1"}, {AccountID: "acct_1"}}},
		"negative rebate bps":   {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", RebateBps: -1}}},
		"rebate bps over 5000":  {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", RebateBps: 5001}}},
		"negative min monthly":  {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", RebateMinMonthlyCredits: -1}}},
		"label too long":        {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", Label: strings.Repeat("a", MaxPartnerWholesaleLabelLen+1)}}},
		"notes too long":        {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", Notes: strings.Repeat("a", MaxPartnerWholesaleNotesLen+1)}}},
		"rebate model too long": {WholesaleAccounts: []PartnerWholesaleAccountConfig{{AccountID: "acct_1", RebateModel: strings.Repeat("a", MaxPartnerWholesaleRebateModelLen+1)}}},
		"too many entries":      {WholesaleAccounts: tooMany},
	}
	for name, cfg := range cases {
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
	// Verify top-level Config.Validate() enforces Partners.Validate().
	top := validTestConfig()
	top.Partners.WholesaleAccounts = []PartnerWholesaleAccountConfig{{AccountID: "bad id!"}}
	if err := top.Validate(); err == nil || !strings.Contains(err.Error(), "partners.wholesale_accounts") {
		t.Fatalf("expected Config.Validate to reject invalid partners.wholesale_accounts, got: %v", err)
	}
}
