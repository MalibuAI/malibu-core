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
	base := PassWaitlistNotice{ID: 1, AccountID: "a", Tier: "pass", Position: 64, PlacesPerFriend: 10, MaxFriends: 5, OfferHours: 48, ReferralCode: "abc12"}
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
			n.Kind, n.Tier, n.OfferExpiresAtUTC = "offer", "pass_plus", "2027-01-04T10:00:00Z"
		}, []string{"until January 4, 10:00 UTC", "https://malibu.tech/console/balance/?plan=pass_plus&seat=1"}, []string{"?ref="}},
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
	for _, bad := range []PassWaitlistNotice{{Kind: "joined", Tier: "pass"}, {Kind: "offer", Tier: "pass"}, {Kind: "x", Tier: "pass"}, {Kind: "joined", Tier: "unlimited", Position: 1}} {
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
		{ID: 2, AccountID: "acct_ok", Kind: "offer", Tier: "pass", OfferExpiresAtUTC: "2026-11-05T01:00:00Z", CreatedAtUTC: at},
	}
	fetch := func(_ context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error) {
		if limit == 1 && afterID == 1 { // taken between the page and the send
			return nil, nil
		}
		page := notices[min(int(afterID), len(notices)):]
		return page[:min(limit, len(page))], nil
	}
	lookup := func(context.Context, string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: true}, nil
	}
	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	r, err := NewPassWaitlistRunner(cfg, st, snd, fetch, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC) }, func(context.Context, time.Duration) error { return nil })
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 1 || res.NoLongerEligible != 1 || len(snd.msgs) != 1 {
		t.Fatalf("run %+v %v", res, err)
	}
	if res, err := r.RunOnce(ctx); err != nil || res.Sent != 0 {
		t.Fatalf("repeat %+v %v", res, err)
	}
}
