package router

import "strings"

// disposableSignupDomains lists widely used throwaway-inbox domains that
// SPEC-006-R031 instant signup refuses. Subdomains of a listed domain are
// refused too. Keep entries lowercase and sorted.
var disposableSignupDomains = map[string]bool{
	"10minutemail.com":       true,
	"10minutemail.net":       true,
	"20minutemail.com":       true,
	"33mail.com":             true,
	"anonaddy.me":            true,
	"burnermail.io":          true,
	"byom.de":                true,
	"discard.email":          true,
	"dispostable.com":        true,
	"dropmail.me":            true,
	"emailondeck.com":        true,
	"fakeinbox.com":          true,
	"fakemail.net":           true,
	"getairmail.com":         true,
	"getnada.com":            true,
	"guerrillamail.biz":      true,
	"guerrillamail.com":      true,
	"guerrillamail.de":       true,
	"guerrillamail.info":     true,
	"guerrillamail.net":      true,
	"guerrillamail.org":      true,
	"guerrillamailblock.com": true,
	"harakirimail.com":       true,
	"inboxkitten.com":        true,
	"incognitomail.org":      true,
	"jetable.org":            true,
	"mail-temp.com":          true,
	"mail.tm":                true,
	"mailcatch.com":          true,
	"maildrop.cc":            true,
	"mailinator.com":         true,
	"mailinator.net":         true,
	"mailinator2.com":        true,
	"mailnesia.com":          true,
	"mailpoof.com":           true,
	"mintemail.com":          true,
	"moakt.com":              true,
	"mohmal.com":             true,
	"mytemp.email":           true,
	"nada.email":             true,
	"sharklasers.com":        true,
	"spam4.me":               true,
	"spambox.us":             true,
	"spamgourmet.com":        true,
	"temp-mail.io":           true,
	"temp-mail.org":          true,
	"tempail.com":            true,
	"tempinbox.com":          true,
	"tempmail.com":           true,
	"tempmail.dev":           true,
	"tempmail.net":           true,
	"tempmailo.com":          true,
	"tempr.email":            true,
	"throwawaymail.com":      true,
	"tmail.ws":               true,
	"tmpmail.net":            true,
	"tmpmail.org":            true,
	"trashmail.com":          true,
	"trashmail.de":           true,
	"trashmail.net":          true,
	"wegwerfmail.de":         true,
	"yopmail.com":            true,
	"yopmail.fr":             true,
	"yopmail.net":            true,
}

// reservedSignupDomains can never receive mail (RFC 2606 / RFC 6761) or are
// private-use names.
var reservedSignupTLDs = map[string]bool{
	"example": true, "invalid": true, "local": true, "localhost": true,
	"test": true, "internal": true, "lan": true, "home": true, "corp": true,
	"onion": true, "arpa": true,
}

var reservedSignupDomains = map[string]bool{
	"example.com": true, "example.net": true, "example.org": true,
}

func blockedSignupEmailDomain(domain string) bool {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	labels := strings.Split(domain, ".")
	if reservedSignupTLDs[labels[len(labels)-1]] {
		return true
	}
	for i := 0; i < len(labels)-1; i++ {
		suffix := strings.Join(labels[i:], ".")
		if disposableSignupDomains[suffix] || reservedSignupDomains[suffix] {
			return true
		}
	}
	return false
}
