package notifications

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestRenderPassWaitlist(t *testing.T) {
	base := PassWaitlistNotice{ID: 1, AccountID: "a", Tier: "pass", Position: 64, PlacesPerFriend: 10, MaxFriends: 5, ReferralCode: "abc12", PriceCents: 499}
	for _, tc := range []struct {
		name, template, subject string
		edit                    func(*PassWaitlistNotice)
		has, hasNot             []string
	}{
		{"joined", storage.EmailTemplatePassWaitlistJoined, "You are number 64 for Malibu Pass", func(n *PassWaitlistNotice) { n.Kind = "joined" },
			[]string{"up to 5 friends", "10 places", "https://malibu.tech/passes/?ref=abc12", "180 days", "https://malibu.tech/console/balance/?plan=pass&waitlist=1"}, nil},
		{"friend", storage.EmailTemplatePassWaitlistFriend, "Your friend joined. You are now number 54", func(n *PassWaitlistNotice) { n.Kind, n.Position, n.Friends = "friend", 54, 1 },
			[]string{"Invite 4 more.", "https://malibu.tech/unlimited/"}, nil},
		{"last friend", storage.EmailTemplatePassWaitlistFriend, "Your friend joined. You are now number 14", func(n *PassWaitlistNotice) { n.Kind, n.Position, n.Friends = "friend", 14, 5 },
			nil, []string{"?ref=", "Invite"}},
		{"no code", storage.EmailTemplatePassWaitlistJoined, "You are number 64 for Malibu Pass", func(n *PassWaitlistNotice) { n.Kind, n.ReferralCode = "joined", "" },
			nil, []string{"?ref="}},
		{"offer", storage.EmailTemplatePassWaitlistOffer, "Your Malibu Pass Plus seat is ready", func(n *PassWaitlistNotice) {
			n.Kind, n.Tier, n.BuyUntilUTC, n.PriceCents = "offer", "pass_plus", "2027-01-04T10:00:00Z", 999
		}, []string{"until January 4, 10:00 UTC", "costs $9.99 a month", "end of the line", "https://malibu.tech/console/balance/?plan=pass_plus&seat=1"}, []string{"?ref="}},
		{"short offer", storage.EmailTemplatePassWaitlistOffer, "Your Malibu Pass seat is ready", func(n *PassWaitlistNotice) {
			n.Kind, n.KeepsPlace, n.BuyUntilUTC = "offer", true, "2027-01-04T10:00:00Z"
		}, []string{"you keep your place in line"}, []string{"end of the line"}},
		{"line", storage.EmailTemplatePassWaitlistSale, "Your turn: Malibu Pass seats are left", func(n *PassWaitlistNotice) {
			n.Kind, n.BuyUntilUTC = "line", "2027-01-05T10:00:00Z"
		}, []string{"now for $4.99 a month", "until January 5, 10:00 UTC only people in line", "you keep your place"}, []string{"?ref="}},
		{"open", storage.EmailTemplatePassWaitlistSale, "Malibu Pass is on open sale now", func(n *PassWaitlistNotice) { n.Kind = "open" },
			[]string{"now for $4.99 a month", "first come, first served", "https://malibu.tech/console/balance/?plan=pass&seat=1"}, []string{"?ref="}},
		{"connect", storage.EmailTemplatePassWaitlistConnect, "Get your number for Malibu Pass", func(n *PassWaitlistNotice) { n.Kind, n.Position = "connect", 0 },
			[]string{"180 days", "$5 of past pay-as-you-go use", "14 days ago", "same address as this one", "&waitlist=1", "counts from the day you joined", "You need one to buy early", "the front of the line gets seats first", "once it is old enough", "passes the same check moves you up 10 places, up to 5 friends"}, []string{"?ref=", "last reminder"}},
		{"connect without invites", storage.EmailTemplatePassWaitlistConnect, "Get your number for Malibu Pass Plus", func(n *PassWaitlistNotice) { n.Kind, n.Tier, n.MaxFriends = "connect", "pass_plus", 0 },
			[]string{"Get your number"}, []string{"invite link"}},
		{"reminder", storage.EmailTemplatePassWaitlistConnectReminder, "Reminder: your Malibu Pass number is waiting", func(n *PassWaitlistNotice) { n.Kind, n.Position, n.Reminder = "connect", 0, true },
			[]string{"last reminder"}, nil},
	} {
		n := base
		tc.edit(&n)
		tmpl, subject, h, txt, ok := RenderPassWaitlist(n)
		if !ok || tmpl != tc.template || subject != tc.subject || strings.Contains(h+txt, "**") || strings.Contains(h, "{{") {
			t.Fatalf("%s: %v %q %q\n%s", tc.name, ok, tmpl, subject, txt)
		}
		for _, s := range tc.has {
			if !strings.Contains(txt, s) || !strings.Contains(h, strings.ReplaceAll(s, "&", "&amp;")) {
				t.Errorf("%s lacks %q\n%s", tc.name, s, txt)
			}
		}
		for _, s := range tc.hasNot {
			if strings.Contains(txt, s) {
				t.Errorf("%s has %q\n%s", tc.name, s, txt)
			}
		}
	}
	for _, bad := range []PassWaitlistNotice{{Kind: "joined", Tier: "pass"}, {Kind: "offer", Tier: "pass"}, {Kind: "line", Tier: "pass"}, {Kind: "open", Tier: "pass"}, {Kind: "x", Tier: "pass"}, {Kind: "joined", Tier: "unlimited", Position: 1}} {
		if _, _, _, _, ok := RenderPassWaitlist(bad); ok {
			t.Errorf("rendered %+v", bad)
		}
	}
}

func TestPassWaitlistRunner(t *testing.T) {
	ctx, cfg := context.Background(), config.DefaultNotificationsConfig()
	cfg.Enabled = true
	const at = "2026-11-03T01:00:00Z"
	notices := []PassWaitlistNotice{
		{ID: 1, AccountID: "acct_ok", Kind: "joined", Tier: "pass", Position: 3, CreatedAtUTC: at},
		{ID: 2, AccountID: "acct_ok", Kind: "offer", Tier: "pass", PriceCents: 499, BuyUntilUTC: "2026-11-05T01:00:00Z", CreatedAtUTC: at},
		{ID: 3, AccountID: "acct_known", Kind: "connect", Tier: "pass", CreatedAtUTC: at},
		{ID: 4, AccountID: "acct_unknown", Kind: "connect", Tier: "pass", CreatedAtUTC: at},
		{ID: 5, AccountID: "acct_nogh", Kind: "connect", Tier: "pass", CreatedAtUTC: at},
	}
	checked := map[string]bool{}
	// acct_known turns out to have a good GitHub account, so its notice goes.
	check := func(_ context.Context, acct string) bool {
		checked[acct] = true
		return acct != "acct_unknown"
	}
	fetch := func(_ context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error) {
		if limit == 1 && (afterID == 1 || (afterID == 2 && checked["acct_known"])) { // gone between the page and the send
			return nil, nil
		}
		page := notices[min(int(afterID), len(notices)):]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	r, err := NewPassWaitlistRunner(cfg, st, snd, fetch, check, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 2 || res.NoLongerEligible != 3 || len(snd.msgs) != 2 || len(checked) != 3 {
		t.Fatalf("run %+v %v", res, err)
	}
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 0 {
		t.Fatalf("repeat %+v %v", res, err)
	}
}

// The line's turn and the open sale share one email per sale.
func TestPassWaitlistRunnerSaleTurnsOpen(t *testing.T) {
	ctx, cfg := context.Background(), config.DefaultNotificationsConfig()
	cfg.Enabled = true
	n := PassWaitlistNotice{ID: 1, AccountID: "acct_1", Kind: "line", Tier: "pass", PriceCents: 499, BuyUntilUTC: "2026-11-05T01:00:00Z", CreatedAtUTC: "2026-11-03T01:00:00Z"}
	sending := "open" // the waitlist seats sell out between the page and the email
	fetch := func(_ context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error) {
		cur := n
		if limit == 1 {
			cur.Kind = sending
		}
		if afterID > 0 {
			return nil, nil
		}
		return []PassWaitlistNotice{cur}, nil
	}
	lookup := func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	r, err := NewPassWaitlistRunner(cfg, st, snd, fetch, func(context.Context, string) bool { return true }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	for i, want := range []int{0, 1, 0} {
		if i == 1 {
			n.Kind = "open"
		}
		if i == 2 {
			n.Kind, sending = "line", "line"
		}
		if res, err := r.RunOnce(ctx); err != nil || res.Sent != want {
			t.Fatalf("run %d: %+v %v", i, res, err)
		}
	}
	if len(snd.msgs) != 1 || snd.msgs[0].Subject != "Malibu Pass is on open sale now" {
		t.Fatalf("%+v", snd.msgs)
	}
}

// An account without an email from a sign-in gets the emails at the address it
// gave, but only once it has a number.
func TestPassWaitlistRunnerGivenEmail(t *testing.T) {
	ctx, cfg := context.Background(), config.DefaultNotificationsConfig()
	cfg.Enabled = true
	const at = "2026-11-03T01:00:00Z"
	notices := []PassWaitlistNotice{
		{ID: 1, AccountID: "acct_wallet", Kind: "joined", Tier: "pass", Position: 1, Email: "given@example.com", CreatedAtUTC: at},
		{ID: 2, AccountID: "acct_wallet", Kind: "connect", Tier: "pass", Email: "given@example.com", CreatedAtUTC: at},
		{ID: 3, AccountID: "acct_closed", Kind: "joined", Tier: "pass", Position: 2, Email: "closed@example.com", CreatedAtUTC: at},
		{ID: 4, AccountID: "acct_github", Kind: "joined", Tier: "pass", Position: 3, Email: "other@example.com", CreatedAtUTC: at},
		{ID: 5, AccountID: "acct_wallet", Kind: "joined", Tier: "pass", Position: 1, CreatedAtUTC: at},
	}
	fetch := func(_ context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error) {
		page := notices[min(int(afterID), len(notices)):]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(_ context.Context, acct string) (PaymentRecipient, error) {
		return map[string]PaymentRecipient{"acct_wallet": {NoEmail: true}, "acct_github": {Email: "github@example.com", Eligible: true}}[acct], nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	r, err := NewPassWaitlistRunner(cfg, st, snd, fetch, func(context.Context, string) bool { return true }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetPrimaryLookup(lookup)
	r.SetClock(func() time.Time { return time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 2 || res.SkippedIneligible != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	if snd.msgs[0].To != "given@example.com" || snd.msgs[1].To != "github@example.com" {
		t.Fatalf("%+v", snd.msgs)
	}
}
