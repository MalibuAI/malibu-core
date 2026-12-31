package notifications

import (
	"strings"
	"testing"
)

func TestRenderBuyerGiftEmail(t *testing.T) {
	ev := PaymentEvent{EventID: "gift:a", Kind: "buyer_gift", AccountID: "a", Rail: "gift", AmountCredits: 5_000_000, OccurredAtUTC: "2027-01-02T10:00:00Z"}
	for name, c := range map[string]struct {
		offer *GiftOffer
		want  []string
	}{
		"nothing left": {nil, []string{"Open Malibu: https://malibu.tech/console/chat"}},
		"top-up left": {&GiftOffer{Kind: "topup", MaxCredits: 15_000_000, CryptoBps: 1000, CardBps: 500, ExpiresAtUTC: "2027-02-01T10:00:00Z"},
			[]string{"up to $15 more", "by February 1, 2027", "10% if you pay with crypto, or 5% by card", "https://malibu.tech/console/balance"}},
		"crypto top-up left": {&GiftOffer{Kind: "topup", MaxCredits: 15_000_000, CryptoBps: 1000}, []string{"up to $15 more: top up with crypto and we add 10%."}},
		"unlimited left": {&GiftOffer{Kind: "unlimited", MaxCredits: 2_500_000, ExpiresAtUTC: "2027-02-01T10:00:00Z"},
			[]string{"$2.50 more", "first full month of Malibu Unlimited by February 1, 2027", "https://malibu.tech/unlimited/"}},
	} {
		ev.GiftOffer = c.offer
		tmpl, subject, body, text, ok := RenderPaymentEmail(ev)
		if !ok || tmpl != "buyer_gift" || subject != "You got $5 in Malibu credit" {
			t.Fatalf("%s: %v %q %q", name, ok, tmpl, subject)
		}
		for _, w := range append(c.want, "No charge", "Malibu welcome gift.") {
			if !strings.Contains(text, w) {
				t.Errorf("%s: missing %q in\n%s", name, w, text)
			}
		}
		if strings.Contains(body, "%!") || strings.Contains(strings.ToLower(body+text), "payment confirmation") {
			t.Errorf("%s: bad body", name)
		}
	}
}
