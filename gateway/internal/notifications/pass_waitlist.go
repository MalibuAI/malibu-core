package notifications

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	passWaitlistPoll        = 5 * time.Minute
	passWaitlistMaxPages    = 500 // a sale writes to the whole line
	passWaitlistEventPrefix = "passwaitlist:"
	passWaitlistBillingURL  = "https://malibu.tech/console/balance/?plan="
)

// PassWaitlistNotice is one email about the Pass waitlist, from the
// coordinator's pass-waitlist-notices endpoint.
type PassWaitlistNotice struct {
	ID              int64  `json:"id"`
	AccountID       string `json:"account_id"`
	Kind            string `json:"kind"` // joined, connect, friend, offer, line or open
	Tier            string `json:"tier"`
	Position        int    `json:"position"`
	Friends         int    `json:"friends"`
	PlacesPerFriend int    `json:"places_per_friend"`
	MaxFriends      int    `json:"max_friends"`
	ReferralCode    string `json:"referral_code"`
	BuyUntilUTC     string `json:"buy_until_utc"`
	PriceCents      int64  `json:"price_cents"` // a month, with offer, line and open
	KeepsPlace      bool   `json:"keeps_place"` // an offer that may be let go
	Email           string `json:"email"`       // what the account gave; not verified
	Reminder        bool   `json:"reminder"`
	CreatedAtUTC    string `json:"created_at_utc"`
}

// PassWaitlistFetcher loads a page of notices with ID > afterID.
type PassWaitlistFetcher func(ctx context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error)

// PassWaitlistCheck tells the coordinator whether the account may buy a Pass. It
// returns false when that cannot be found out now.
type PassWaitlistCheck func(ctx context.Context, accountID string) bool

// NewPassWaitlistRunner sends the emails that people asked for when they joined
// the Pass waitlist, each once. A notice is read again right before its email,
// so that nobody hears of a seat or a place they no longer have.
func NewPassWaitlistRunner(cfg config.NotificationsConfig, store PaymentEmailStore, sender Sender, fetcher PassWaitlistFetcher, check PassWaitlistCheck, lookup PaymentRecipientLookup, paused PausedFunc) (*PaymentEmailRunner, error) {
	if fetcher == nil || check == nil {
		return nil, errors.New("pass waitlist runner: missing dependency")
	}
	page := map[string]PassWaitlistNotice{} // by event id, for the current page
	fetch := func(ctx context.Context, _, limit int, _, afterEventID string) ([]PaymentEvent, error) {
		var afterID int64
		if afterEventID != "" {
			var err error
			if afterID, err = strconv.ParseInt(strings.TrimPrefix(afterEventID, passWaitlistEventPrefix), 10, 64); err != nil {
				return nil, fmt.Errorf("pass waitlist cursor: %w", err)
			}
		}
		notices, err := fetcher(ctx, afterID, limit)
		if err != nil {
			return nil, err
		}
		clear(page)
		events := make([]PaymentEvent, len(notices))
		for i, n := range notices {
			id := passWaitlistEventPrefix + strconv.FormatInt(n.ID, 10)
			page[id] = n
			events[i] = PaymentEvent{EventID: id, Kind: "pass_waitlist", AccountID: n.AccountID, Tier: n.Tier, OccurredAtUTC: n.CreatedAtUTC}
		}
		return events, nil
	}
	r, err := NewPaymentEmailRunner(cfg, store, sender, fetch, lookup, paused)
	if err != nil {
		return nil, err
	}
	r.name, r.poll, r.maxPages = "pass waitlist", passWaitlistPoll, passWaitlistMaxPages
	r.confirm = func(ctx context.Context, ev PaymentEvent) (bool, error) {
		// Many who wait have a good GitHub account already, and nobody has looked
		// yet. After this check their notice is gone and they get a number.
		if page[ev.EventID].Kind == "connect" && !check(ctx, ev.AccountID) {
			return false, nil // the next run asks again
		}
		// The place may have changed by a few since the page was read. The first
		// notice above ID-1 is this one, or it is no longer listed.
		cur, err := fetcher(ctx, page[ev.EventID].ID-1, 1)
		// Once the open sale begins, a notice about the line's turn says that instead.
		return err == nil && len(cur) == 1 && cur[0].ID == page[ev.EventID].ID && cur[0].Kind == page[ev.EventID].Kind, err
	}
	// Only accounts with a number: they passed the check for buying a Pass, so
	// nobody can use this to send emails to strangers in bulk.
	r.givenEmail = func(ev PaymentEvent) string {
		if n := page[ev.EventID]; n.Kind != "connect" {
			return n.Email
		}
		return ""
	}
	r.render = func(ev PaymentEvent) (string, string, string, string, bool) {
		return RenderPassWaitlist(page[ev.EventID])
	}
	return r, nil
}

// RenderPassWaitlist returns the template, subject, HTML and plain-text bodies
// of a waitlist email. ok is false when the notice lacks what the email says.
func RenderPassWaitlist(n PassWaitlistNotice) (template, subject, htmlBody, textBody string, ok bool) {
	name := map[string]string{"pass": "Malibu Pass", "pass_plus": "Malibu Pass Plus"}[n.Tier]
	if name == "" {
		return "", "", "", "", false
	}
	if n.PriceCents < 1 && (n.Kind == "offer" || n.Kind == "line" || n.Kind == "open") {
		return "", "", "", "", false
	}
	price := fmt.Sprintf("$%d.%02d a month", n.PriceCents/100, n.PriceCents%100)
	var body string
	invite := ""
	if left := n.MaxFriends - n.Friends; left > 0 && n.ReferralCode != "" {
		friends := "up to " + strconv.Itoa(left) + " friends"
		if n.Friends > 0 {
			friends = strconv.Itoa(left) + " more"
		}
		if left == 1 {
			friends = "one friend"
			if n.Friends > 0 {
				friends = "one more friend"
			}
		}
		invite = fmt.Sprintf("**Want to move up?** Invite %s. You move up %d places for each one who joins the waitlist with your link:\nhttps://malibu.tech/passes/?ref=%s\n\nA friend counts when they are new to Malibu and sign in with a GitHub account that is at least 180 days old and has a verified email. If a friend you invited pays for Malibu Unlimited, you go to the front of the line.\n\n",
			friends, n.PlacesPerFriend, url.QueryEscape(n.ReferralCode))
	}
	const unlimited = "Don't want to wait? Malibu Unlimited is open now: https://malibu.tech/unlimited/\n\n"
	switch n.Kind {
	case "joined":
		if n.Position < 1 {
			return "", "", "", "", false
		}
		template = storage.EmailTemplatePassWaitlistJoined
		subject = fmt.Sprintf("You are number %d for %s", n.Position, name)
		body = fmt.Sprintf("**You are number %d in line for %s.** When a sale starts, the first numbers in line each get a seat kept for them. We will email you when you can buy.\n\n", n.Position, name) + invite + "See your place at any time: " + passWaitlistBillingURL + n.Tier + "&waitlist=1\n\n" + unlimited
	case "friend":
		if n.Position < 1 {
			return "", "", "", "", false
		}
		template = storage.EmailTemplatePassWaitlistFriend
		subject = fmt.Sprintf("Your friend joined. You are now number %d", n.Position)
		body = fmt.Sprintf("**Your friend joined, and you moved up.** You are now number %d in line for %s.\n\n", n.Position, name) + invite + unlimited
	case "connect":
		template = storage.EmailTemplatePassWaitlistConnect
		subject = "Get your number for " + name
		if n.Reminder {
			template = storage.EmailTemplatePassWaitlistConnectReminder
			subject = "Reminder: your " + name + " number is waiting"
		}
		moveUp := ""
		if n.PlacesPerFriend > 0 && n.MaxFriends > 1 {
			moveUp = fmt.Sprintf("**Move closer to the front:** with your number you also get an invite link. Each new friend who joins with it and passes the same check moves you up %d places, up to %d friends.\n\n", n.PlacesPerFriend, n.MaxFriends)
		}
		body = fmt.Sprintf("You are on the %s waitlist, and your place counts from the day you joined.\n\n", name) +
			"**The waitlist now works with numbers.** You need one to buy early. When a sale opens, the front of the line gets seats first.\n\n" +
			"**Get your number: connect GitHub.** This keeps bots out of the line: " + passWaitlistBillingURL + n.Tier + "&waitlist=1\n\n" +
			"Your GitHub account must be at least 180 days old. If it is newer, you get your number once it is old enough. Its primary email must be verified and the same address as this one. Otherwise it opens a separate Malibu account.\n\n" +
			moveUp +
			"No GitHub account? $5 of past pay-as-you-go use also counts, if your first payment was at least 14 days ago.\n\n"
		if n.Reminder {
			body += "This is the last reminder we send about this.\n\n"
		}
	case "offer", "line":
		ends, err := time.Parse(time.RFC3339, n.BuyUntilUTC)
		if err != nil {
			return "", "", "", "", false
		}
		until, buy := ends.UTC().Format("January 2, 15:04 UTC"), passWaitlistBillingURL+n.Tier+"&seat=1"
		if n.Kind == "offer" {
			template = storage.EmailTemplatePassWaitlistOffer
			subject = "Your " + name + " seat is ready"
			place := "you go to the end of the line"
			if n.KeepsPlace {
				place = "you keep your place in line"
			}
			body = fmt.Sprintf("**A %s seat is yours until %s.** It costs %s. If you do not take it by then, %s, and everyone in line can buy it.\n\nTake your seat: %s\n\n", name, until, price, place, buy)
		} else {
			template = storage.EmailTemplatePassWaitlistSale // one per sale: see open
			subject = "Your turn: " + name + " seats are left"
			body = fmt.Sprintf("**You can buy a %s now for %s.** Some waitlist seats are left, and until %s only people in line can buy them. First come, first served.\n\nGet your Pass: %s\n\nIf they sell out before you buy, you keep your place for the next sale, and you can still try the open sale.\n\n", name, price, until, buy)
		}
		body += "Sign in with the same account you used for the waitlist.\n\n"
	case "open":
		template = storage.EmailTemplatePassWaitlistSale
		subject = name + " is on open sale now"
		body = fmt.Sprintf("**You can buy a %s now for %s.** The open sale has started, and seats go first come, first served.\n\nGet your Pass: %s\n\nIf you do not buy now, you keep your place for the next sale.\n\n", name, price, passWaitlistBillingURL+n.Tier+"&seat=1")
	default:
		return "", "", "", "", false
	}
	htmlBody, textBody = renderPassLetter(subject, "Hi,\n\n"+body+"The Malibu team\n")
	return template, subject, htmlBody, textBody, true
}
