package billing

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

func appForm(path string) PartnerApplicationForm {
	f := PartnerApplicationForm{
		Path: path, Company: " Bot Co ", Website: "botco.example", Contact: "@botco", Description: "Sells a bot.\r\nTo shops.",
		ExpectedVolume: "$800 a month", TermsVersion: "2027-01-05",
	}
	if path == PartnerPathUnlimited {
		f.Promotion, f.NeedsIntegration, f.PreferredCode = "Weekly video", true, "BotCo"
	}
	return f
}

func TestPartnerApplicationResellerIsAcceptedAtOnce(t *testing.T) {
	s, ctx, now := pSetup(t)
	got, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathAPIReseller), now)
	ok(t, err)
	if got.Status != PartnerApplicationAccepted || got.Company != "Bot Co" || got.Description != "Sells a bot.\nTo shops." {
		t.Fatalf("%+v", got)
	}
	// Submitting again corrects the same application.
	fixed := appForm(PartnerPathAPIReseller)
	fixed.Contact, fixed.TermsVersion = "sales@botco.example", "2027-02-01"
	got, err = s.SubmitPartnerApplication(ctx, "pa", fixed, uMn(now, 1))
	ok(t, err)
	if got.Contact != fixed.Contact || got.TermsVersion != "2027-02-01" || got.Status != PartnerApplicationAccepted || got.UpdatedAtUTC == got.CreatedAtUTC || uQ(t, s, `SELECT COUNT(*) FROM partner_applications`) != 1 {
		t.Fatalf("%+v", got)
	}
	// The first acceptance of each version is kept, also when it is sent again.
	_, err = s.SubmitPartnerApplication(ctx, "pa", fixed, uMn(now, 2))
	ok(t, err)
	if n := uQ(t, s, `SELECT COUNT(*) FROM partner_application_terms WHERE accepted_at_utc='`+got.UpdatedAtUTC+`' AND terms_version='2027-02-01'`); n != 1 {
		t.Fatal("first acceptance of the new version")
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM partner_application_terms WHERE application_id=1`); n != 2 {
		t.Fatal("accepted terms versions kept", n)
	}
	// Only an accepted application is updated.
	_, err = s.db.ExecContext(ctx, `UPDATE partner_applications SET status='in_review' WHERE id=1`)
	ok(t, err)
	other := appForm(PartnerPathAPIReseller)
	other.TermsVersion = "2027-03-01"
	if _, err := s.SubmitPartnerApplication(ctx, "pa", other, uMn(now, 3)); !errors.Is(err, ErrPartnerApplicationExists) {
		t.Fatal("update of an application that is not accepted", err)
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM partner_applications a JOIN partner_application_terms t ON t.application_id=a.id WHERE a.contact='sales@botco.example' AND a.terms_version='2027-02-01'`); n != 2 {
		t.Fatal("refused update changed the application", n)
	}
	_, err = s.db.ExecContext(ctx, `UPDATE partner_applications SET status='accepted' WHERE id=1`)
	ok(t, err)
	// It enrolls nobody and cannot be decided.
	if uQ(t, s, `SELECT COUNT(*) FROM partners`) != 0 || uQ(t, s, `SELECT COUNT(*) FROM affiliate_profiles`) != 0 {
		t.Fatal("reseller application changed partner state")
	}
	if _, err := s.ApprovePartnerApplication(ctx, 1, PartnerApproval{Code: "botco", ShareBps: 1000, TermDays: 180, DecidedBy: "op"}, now); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("approve reseller", err)
	}
	if _, err := s.RejectPartnerApplication(ctx, 1, "op", "", now); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("reject reseller", err)
	}
	// The other path is independent.
	if _, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathUnlimited), now); err != nil {
		t.Fatal(err)
	}
	mine, err := s.PartnerApplicationsFor(ctx, "pa")
	ok(t, err)
	if len(mine) != 2 || mine[0].Path != PartnerPathAPIReseller || mine[1].Status != PartnerApplicationInReview || mine[1].PreferredCode != "botco" {
		t.Fatalf("%+v", mine)
	}
}

func TestPartnerApplicationApproveWithAgreedTerms(t *testing.T) {
	s, ctx, now := pSetup(t)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('pa','mb00000001',0,'x','x'),('pz','taken',1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	_, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathUnlimited), now)
	ok(t, err)
	in := PartnerApproval{Code: "botco", ShareBps: 1250, TermDays: 180, DecidedBy: "op", Note: "agreed by call"}

	// A failed approval leaves the application in review and enrolls nobody.
	for name, c := range map[string]struct {
		edit func(*PartnerApproval)
		want error
	}{
		"code taken":  {func(a *PartnerApproval) { a.Code = "taken" }, ErrPartnerCodeTaken},
		"no share":    {func(a *PartnerApproval) { a.ShareBps = 0 }, ErrPartnerInvalid},
		"big share":   {func(a *PartnerApproval) { a.ShareBps = PartnerMaxShareBps + 1 }, ErrPartnerInvalid},
		"no term":     {func(a *PartnerApproval) { a.TermDays = 0 }, ErrPartnerInvalid},
		"no code":     {func(a *PartnerApproval) { a.Code = "" }, ErrPartnerInvalid},
		"no operator": {func(a *PartnerApproval) { a.DecidedBy = " " }, ErrPartnerApplicationInvalid},
	} {
		bad := in
		c.edit(&bad)
		if _, err := s.ApprovePartnerApplication(ctx, 1, bad, now); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A failure after the partner row is written rolls all of it back.
	_, err = s.db.ExecContext(ctx, `CREATE TRIGGER t_fail BEFORE UPDATE ON partner_applications BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	ok(t, err)
	if _, err := s.ApprovePartnerApplication(ctx, 1, in, now); err == nil {
		t.Fatal("expected the trigger to fail the approval")
	}
	if uQ(t, s, `SELECT COUNT(*) FROM partners`) != 0 || uQ(t, s, `SELECT COUNT(*) FROM affiliate_profiles WHERE code='mb00000001'`) != 1 || uQ(t, s, `SELECT COUNT(*) FROM affiliate_code_aliases`) != 0 {
		t.Fatal("failed approval left partner state behind")
	}
	_, err = s.db.ExecContext(ctx, `DROP TRIGGER t_fail`)
	ok(t, err)

	got, err := s.ApprovePartnerApplication(ctx, 1, in, now)
	ok(t, err)
	if got.Status != PartnerApplicationApproved || got.PartnerCode != "botco" || got.ShareBps != 1250 || got.TermDays != 180 || got.DecidedBy != "op" || got.DecidedAtUTC == "" {
		t.Fatalf("%+v", got)
	}
	p, err := s.GetPartnerByAccountID(ctx, "pa")
	ok(t, err)
	if p.Code != "botco" || p.UnlimitedShareBps != 1250 || p.AttributionTermDays != 180 || !p.Enabled {
		t.Fatalf("%+v", p)
	}
	// The account's old link still credits it.
	if owner, err := referralCodeOwnerQ(ctx, s.db, "mb00000001"); err != nil || owner != "pa" {
		t.Fatal("old code", owner, err)
	}
	// The same approval again changes nothing, also after the partner's terms
	// were edited; different terms or a rejection are refused.
	share := 900
	_, err = s.UpdatePartner(ctx, "botco", PartnerUpdate{UnlimitedShareBps: &share}, uMn(now, 1))
	ok(t, err)
	again, err := s.ApprovePartnerApplication(ctx, 1, in, uMn(now, 2))
	ok(t, err)
	if again != got || uQ(t, s, `SELECT COUNT(*) FROM partners WHERE unlimited_share_bps=900`) != 1 {
		t.Fatalf("repeat approval changed state: %+v", again)
	}
	other := in
	other.ShareBps = 2000
	if _, err := s.ApprovePartnerApplication(ctx, 1, other, now); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("different terms", err)
	}
	if _, err := s.RejectPartnerApplication(ctx, 1, "op", "", now); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("reject approved", err)
	}
	if _, err := s.ApprovePartnerApplication(ctx, 99, in, now); !errors.Is(err, ErrPartnerApplicationNotFound) {
		t.Fatal("missing", err)
	}
}

func TestPartnerApplicationRejectAndReapply(t *testing.T) {
	s, ctx, now := pSetup(t)
	_, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathUnlimited), now)
	ok(t, err)
	first, err := s.RejectPartnerApplication(ctx, 1, "op", "too early", now)
	ok(t, err)
	again, err := s.RejectPartnerApplication(ctx, 1, "someone", "other", uMn(now, 1))
	ok(t, err)
	if again != first || first.Status != PartnerApplicationRejected || first.DecisionNote != "too early" {
		t.Fatalf("%+v %+v", first, again)
	}
	if _, err := s.ApprovePartnerApplication(ctx, 1, PartnerApproval{Code: "botco", ShareBps: 1000, TermDays: 30, DecidedBy: "op"}, now); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("approve rejected", err)
	}
	_, err = s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathUnlimited), uMn(now, 2))
	ok(t, err)
	mine, err := s.PartnerApplicationsFor(ctx, "pa")
	ok(t, err)
	if len(mine) != 1 || mine[0].Status != PartnerApplicationInReview {
		t.Fatalf("%+v", mine)
	}
	// An enrolled partner has nothing to apply for.
	pCreate(t, s, "acme", "pb", 1000, 90, now)
	if _, err := s.SubmitPartnerApplication(ctx, "pb", appForm(PartnerPathUnlimited), now); !errors.Is(err, ErrPartnerExists) {
		t.Fatal("enrolled partner applied", err)
	}
}

func TestPartnerApplicationValidation(t *testing.T) {
	s, ctx, now := pSetup(t)
	for name, edit := range map[string]func(*PartnerApplicationForm){
		"path":            func(f *PartnerApplicationForm) { f.Path = "x" },
		"no company":      func(f *PartnerApplicationForm) { f.Company = " " },
		"long company":    func(f *PartnerApplicationForm) { f.Company = strings.Repeat("a", 121) },
		"no contact":      func(f *PartnerApplicationForm) { f.Contact = "" },
		"no description":  func(f *PartnerApplicationForm) { f.Description = "" },
		"no volume":       func(f *PartnerApplicationForm) { f.ExpectedVolume = "" },
		"no promotion":    func(f *PartnerApplicationForm) { f.Promotion = "" },
		"no terms":        func(f *PartnerApplicationForm) { f.TermsVersion = "" },
		"reserved code":   func(f *PartnerApplicationForm) { f.PreferredCode = "applications" },
		"generated code":  func(f *PartnerApplicationForm) { f.PreferredCode = "mb0000000a" },
		"control":         func(f *PartnerApplicationForm) { f.Company = "a\x1bb" },
		"newline in name": func(f *PartnerApplicationForm) { f.Company = "a\nb" },
		"zero width":      func(f *PartnerApplicationForm) { f.Company = "\u200b\u200b" },
		"hangul filler":   func(f *PartnerApplicationForm) { f.Company = "\u3164\u3164" },
		"only joiners":    func(f *PartnerApplicationForm) { f.Company = "\u200d\u200d" },
		"bad utf8":        func(f *PartnerApplicationForm) { f.Company = "ab\xff" },
	} {
		f := appForm(PartnerPathUnlimited)
		edit(&f)
		if _, err := s.SubmitPartnerApplication(ctx, "pa", f, now); !errors.Is(err, ErrPartnerApplicationInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	f := appForm(PartnerPathAPIReseller)
	f.PreferredCode = "botco"
	if _, err := s.SubmitPartnerApplication(ctx, "pa", f, now); !errors.Is(err, ErrPartnerApplicationInvalid) {
		t.Fatal("reseller with a code", err)
	}
	f = appForm(PartnerPathUnlimited)
	f.Company = "Žalias Ąžuolas 株式会社 نمی\u200cخواهم 👩\u200d💻"
	if got, err := s.SubmitPartnerApplication(ctx, "pa", f, now); err != nil || got.Company != f.Company {
		t.Fatal("unicode name", got.Company, err)
	}
	// Pasted tabs and hidden characters are cleaned up, not refused.
	f.Company, f.Website, f.Description = "鑫\u180e\n", "a\u202egpj\u2060.exa\u200dmple", "one\ttwo\U000e0041\nthree\u2028four"
	if got, err := s.SubmitPartnerApplication(ctx, "pb", f, now); err != nil || got.Company != "鑫" || got.Website != "agpj.example" || got.Description != "one two\nthree four" {
		t.Fatalf("%q %q %q %v", got.Company, got.Website, got.Description, err)
	}
}

func TestPartnerApplicationConcurrentSubmitAndPaging(t *testing.T) {
	s, ctx, now := pSetup(t)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.SubmitPartnerApplication(context.Background(), "pa", appForm(PartnerPathUnlimited), now)
		}()
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		if err == nil {
			created++
		} else if !errors.Is(err, ErrPartnerApplicationExists) {
			t.Fatal(err)
		}
	}
	if created != 1 || uQ(t, s, `SELECT COUNT(*) FROM partner_applications`) != 1 {
		t.Fatal("concurrent submits created", created)
	}
	if _, err := s.db.ExecContext(ctx, `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 149)
INSERT INTO partner_applications (account_id,path,status,company,contact,description,expected_volume,terms_version,created_at_utc,updated_at_utc)
SELECT 'acct'||i,'api_reseller','accepted','c','c','d','v','t','x','x' FROM n`); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListPartnerApplications(ctx, "", 0)
	ok(t, err)
	if len(page) != PartnerApplicationPageSize || page[0].ID != 150 {
		t.Fatal("first page", len(page), page[0].ID)
	}
	page, err = s.ListPartnerApplications(ctx, "", page[len(page)-1].ID)
	ok(t, err)
	if len(page) != 50 || page[49].ID != 1 {
		t.Fatal("second page", len(page))
	}
	page, err = s.ListPartnerApplications(ctx, PartnerApplicationInReview, 0)
	ok(t, err)
	if len(page) != 1 || page[0].AccountID != "pa" {
		t.Fatal("status filter", len(page))
	}
	if _, err := s.ListPartnerApplications(ctx, "nope", 0); !errors.Is(err, ErrPartnerApplicationInvalid) {
		t.Fatal(err)
	}
}

// A partner the operator creates directly closes the application in review.
func TestPartnerApplicationClosedByDirectEnrollment(t *testing.T) {
	s, ctx, now := pSetup(t)
	for _, acct := range []string{"pa", "pb"} {
		_, err := s.SubmitPartnerApplication(ctx, acct, appForm(PartnerPathUnlimited), now)
		ok(t, err)
	}
	_, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathAPIReseller), now)
	ok(t, err)
	pCreate(t, s, "botco", "pa", 1500, 90, uMn(now, 1))
	mine, err := s.PartnerApplicationsFor(ctx, "pa")
	ok(t, err)
	if len(mine) != 2 || mine[0].Status != PartnerApplicationAccepted || mine[1].Status != PartnerApplicationApproved || mine[1].PartnerCode != "botco" || mine[1].DecidedAtUTC == "" {
		t.Fatalf("%+v", mine)
	}
	// The record is not presented as an approval someone made by name.
	if n := uQ(t, s, `SELECT COUNT(*) FROM partner_applications WHERE id=1 AND decided_by='`+partnerDirectEnrollment+`'`); n != 1 || partnerDeciderPattern.MatchString(partnerDirectEnrollment) {
		t.Fatal("direct enrollment is not recorded as such")
	}
	if _, err := s.ApprovePartnerApplication(ctx, 1, PartnerApproval{Code: "botco", ShareBps: 1500, TermDays: 90, DecidedBy: "op"}, uMn(now, 2)); !errors.Is(err, ErrPartnerApplicationDecided) {
		t.Fatal("approval after direct enrollment", err)
	}
	if other, err := s.PartnerApplicationsFor(ctx, "pb"); err != nil || other[0].Status != PartnerApplicationInReview {
		t.Fatal("another account's application changed", other, err)
	}
}

// A partner that is off or has no share leaves the application in review until
// the operator switches it on.
func TestPartnerApplicationWaitsForActivePartner(t *testing.T) {
	s, ctx, now := pSetup(t)
	_, err := s.SubmitPartnerApplication(ctx, "pa", appForm(PartnerPathUnlimited), now)
	ok(t, err)
	status := func() string {
		apps, err := s.PartnerApplicationsFor(ctx, "pa")
		ok(t, err)
		return apps[0].Status
	}
	_, err = s.CreatePartner(ctx, Partner{Code: "botco", AccountID: "pa", AttributionTermDays: 90}, now)
	ok(t, err)
	on, share := true, 1500
	_, err = s.UpdatePartner(ctx, "botco", PartnerUpdate{Enabled: &on}, now)
	ok(t, err)
	if got := status(); got != PartnerApplicationInReview {
		t.Fatal("without a share", got)
	}
	_, err = s.UpdatePartner(ctx, "botco", PartnerUpdate{UnlimitedShareBps: &share}, now)
	ok(t, err)
	if got := status(); got != PartnerApplicationApproved {
		t.Fatal("active partner", got)
	}
}
