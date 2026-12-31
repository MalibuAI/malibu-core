package billing

import (
	"errors"
	"testing"
	"time"
)

func TestCustomNamesOpenToEveryone(t *testing.T) {
	s, ctx, now := auSetup(t)
	ok(t, s.EnsurePartnerIndexes(ctx))
	claimAt := func(acct, slug string, at time.Time) error {
		_, err := s.ClaimVanityCode(ctx, acct, 0, slug, at)
		return err
	}
	claim := func(acct, slug string) error { return claimAt(acct, slug, now) }
	left := func(acct string) (int, bool) {
		d, err := s.GetAffiliateDashboard(ctx, acct, 0, 10, now)
		ok(t, err)
		return d.CustomNamesLeft, d.CanClaimVanity
	}

	// Before the program starts, Partner tier is still needed.
	ok(t, claimAt("a1", "anna", now.Add(-2*time.Hour)), ErrAffiliatePartnerRequired)
	if n, can := left("a1"); n != 3 || !can {
		t.Fatal(n, can)
	}
	d, err := s.GetAffiliateDashboard(ctx, "a1", 0, 10, now)
	ok(t, err)
	generated := d.Code

	ok(t, claim("a1", "Anna"))
	ok(t, claim("a1", "anna")) // the same name again uses nothing up
	ok(t, claim("a1", "anna-ai"))
	ok(t, claim("a2", "anna"), ErrAffiliateCodeTaken) // an old name stays with its owner
	ok(t, claim("a2", generated), ErrAffiliateCodeTaken)
	ok(t, claim("a1", "anna_dev"))
	if n, can := left("a1"); n != 0 || can {
		t.Fatal(n, can)
	}
	ok(t, claim("a1", "fourth"), ErrAffiliateNameLimit)
	ok(t, claim("a1", "anna")) // going back is always possible
	ok(t, claim("a1", generated))
	for _, code := range []string{"anna", "anna-ai", "anna_dev", generated} {
		if o, err := referralCodeOwnerQ(ctx, s.db, code); err != nil || o != "a1" {
			t.Fatalf("%s belongs to %q (%v)", code, o, err)
		}
	}
	// An old link still attributes new customers.
	attr, created, err := s.AttributeReferral(ctx, "buyer", 0, "anna-ai", time.Time{}, "link", now)
	if err != nil || !created || attr.ReferrerAccountID != "a1" {
		t.Fatal(attr, created, err)
	}

	for _, slug := range []string{"malibu-team", "get_mali-bu", "official-deals", "refunds", "un-limited"} {
		ok(t, claim("a2", slug), ErrAffiliateNameReserved)
	}
	ok(t, claim("a2", "console"), ErrAffiliateInvalidCode)

	// A partner account keeps its operator-set code.
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	if err := claim("pa", "other"); !errors.Is(err, ErrAffiliateCodeTaken) {
		t.Fatal(err)
	}
	if n, can := left("pa"); n != 0 || can {
		t.Fatal(n, can)
	}
}
