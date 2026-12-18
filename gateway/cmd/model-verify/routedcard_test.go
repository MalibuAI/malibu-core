package main

import (
	"strings"
	"testing"
)

func TestParseRoutedRateCardKeys(t *testing.T) {
	const yaml = `rewards:
  rate_card:
    signed-model:
      prompt_credits_per_mtok: 1
billing:
  ceiling_restatement_enabled: false
  # comment inside billing
  routed_rate_card:
    acme/routed-b:            # trailing comment
      prompt_credits_per_mtok: 1
      prompt_cache_hit_credits_per_mtok: 1
      completion_credits_per_mtok: 2
    "acme/routed-a":
      prompt_credits_per_mtok: 1
settlement:
  routed_rate_card:
    not-billing: {}
`
	got, err := parseRoutedRateCardKeys([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "acme/routed-a,acme/routed-b" {
		t.Fatalf("keys = %v", got)
	}
	for name, doc := range map[string]string{
		"absent": "billing:\n  ceiling_restatement_enabled: false\n",
		"empty":  "billing:\n  routed_rate_card: {}\n",
	} {
		got, err := parseRoutedRateCardKeys([]byte(doc))
		if err != nil || len(got) != 0 {
			t.Fatalf("%s: keys=%v err=%v", name, got, err)
		}
	}
	for name, doc := range map[string]string{
		"duplicate row": "billing:\n  routed_rate_card:\n    a/b:\n    a/b:\n",
		"uppercase key": "billing:\n  routed_rate_card:\n    Acme/Model:\n",
		"flow mapping":  "billing:\n  routed_rate_card: {a/b: {}}\n",
		"inline entry":  "billing:\n  routed_rate_card:\n    a/b: {}\n",
		"two cards":     "billing:\n  routed_rate_card: {}\n  routed_rate_card: {}\n",
		"reindented":    "billing:\n    routed_rate_card:\n      a/b:\n",
	} {
		if _, err := parseRoutedRateCardKeys([]byte(doc)); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

// A registry model priced only by billing.routed_rate_card passes parity
// once its routed key joins the signed keys.
func TestRateCardParityCountsRoutedRows(t *testing.T) {
	root := fixtureRoot(t)
	writeFile(t, root, "catalog/static/rate-card.json", `{"rows":{"default":{},"acme/gadget-2":{}}}`)
	requireErrContaining(t, loadAndValidate(t, root), `active model "acme/widget-1" has no rate-card row`)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	routed, err := parseRoutedRateCardKeys([]byte("billing:\n  routed_rate_card:\n    acme/widget-1:\n      prompt_credits_per_mtok: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if errs := ValidateRateCardParity(reg, mergeRowKeys([]string{"default", "acme/gadget-2"}, routed)); len(errs) != 0 {
		t.Fatalf("routed row not counted: %v", errs)
	}
}
