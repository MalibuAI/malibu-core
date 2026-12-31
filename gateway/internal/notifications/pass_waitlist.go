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
	passWaitlistEventPrefix = "passwaitlist:"
	passWaitlistBillingURL  = "https://malibu.tech/console/balance/?plan="
)

// PassWaitlistNotice is one email about the Pass waitlist, from the
// coordinator's pass-waitlist-notices endpoint.
type PassWaitlistNotice struct {
	ID                int64  `json:"id"`
	AccountID         string `json:"account_id"`
	Kind              string `json:"kind"` // joined, friend or offer
	Tier              string `json:"tier"`
	Position          int    `json:"position"`
	Friends           int    `json:"friends"`
	PlacesPerFriend   int    `json:"places_per_friend"`
	MaxFriends        int    `json:"max_friends"`
	OfferHours        int    `json:"offer_hours"`
	ReferralCode      string `json:"referral_code"`
	OfferExpiresAtUTC string `json:"offer_expires_at_utc"`
	CreatedAtUTC      string `json:"created_at_utc"`
}

// PassWaitlistFetcher loads a page of notices with ID > afterID.
type PassWaitlistFetcher func(ctx context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error)

// NewPassWaitlistRunner sends the emails that people asked for when they joined
// the Pass waitlist, each once. A notice is read again right before its email,
// so that nobody hears of a seat or a place they no longer have.
func NewPassWaitlistRunner(cfg config.NotificationsConfig, store PaymentEmailStore, sender Sender, fetcher PassWaitlistFetcher, lookup PaymentRecipientLookup, paused PausedFunc) (*PaymentEmailRunner, error) {
	if fetcher == nil {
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
	r.name, r.poll = "pass waitlist", passWaitlistPoll
	r.confirm = func(ctx context.Context, ev PaymentEvent) (bool, error) {
		// The place may have changed by a few since the page was read. The first
		// notice above ID-1 is this one, or it is no longer listed.
		cur, err := fetcher(ctx, page[ev.EventID].ID-1, 1)
		return err == nil && len(cur) == 1 && cur[0].ID == page[ev.EventID].ID, err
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
		body = fmt.Sprintf("**You are number %d in line for %s.** We will email you when a seat is yours.\n\n", n.Position, name) + invite + "See your place at any time: " + passWaitlistBillingURL + n.Tier + "&waitlist=1\n\n" + unlimited
	case "friend":
		if n.Position < 1 {
			return "", "", "", "", false
		}
		template = storage.EmailTemplatePassWaitlistFriend
		subject = fmt.Sprintf("Your friend joined. You are now number %d", n.Position)
		body = fmt.Sprintf("**Your friend joined, and you moved up.** You are now number %d in line for %s.\n\n", n.Position, name) + invite + unlimited
	case "offer":
		ends, err := time.Parse(time.RFC3339, n.OfferExpiresAtUTC)
		if err != nil {
			return "", "", "", "", false
		}
		template = storage.EmailTemplatePassWaitlistOffer
		subject = "Your " + name + " seat is ready"
		body = fmt.Sprintf("**A %s seat is yours until %s.** We hold it for you until then. After that it goes to the next person in line.\n\nTake your seat: %s\n\nSign in with the same account you used for the waitlist.\n\n",
			name, ends.UTC().Format("January 2, 15:04 UTC"), passWaitlistBillingURL+n.Tier+"&seat=1")
	default:
		return "", "", "", "", false
	}
	htmlBody, textBody = renderPassLetter(subject, "Hi,\n\n"+body+"The Malibu team\n")
	return template, subject, htmlBody, textBody, true
}
