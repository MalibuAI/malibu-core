package storage

import "strings"

// CanonicalEmail is the one owner of email canonicalization (SPEC-006-R031):
// lowercase, a "+tag" dropped from the local part, and for Gmail dots dropped
// and googlemail.com folded into gmail.com. Input without "@" is returned
// lowercased.
func CanonicalEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return email
	}
	local, domain := email[:at], email[at+1:]
	if plus := strings.IndexByte(local, '+'); plus >= 0 {
		local = local[:plus]
	}
	if domain == "googlemail.com" {
		domain = "gmail.com"
	}
	if domain == "gmail.com" {
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}

// DomainsForCanonicalEmail lists the stored address domains whose rows can share
// a canonical form with canonical (the output of CanonicalEmail).
func DomainsForCanonicalEmail(canonical string) []string {
	at := strings.LastIndexByte(canonical, '@')
	if at < 0 {
		return nil
	}
	domain := canonical[at+1:]
	if domain == "gmail.com" {
		return []string{"gmail.com", "googlemail.com"}
	}
	return []string{domain}
}
