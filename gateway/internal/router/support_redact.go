package router

import "regexp"

// supportSecretPatterns match credentials a user may paste into a support
// message. They are replaced before anything is stored, emailed, or handed to
// the support agent. Go's RE2 engine guarantees linear-time matching.
var supportSecretPatterns = []struct {
	re             *regexp.Regexp
	preservePrefix bool
}{
	{re: regexp.MustCompile(`(?i)"?authorization"?\s*[:=]\s*"?bearer\s+[A-Za-z0-9._~+/=-]{8,}"?`)},
	{re: regexp.MustCompile(`(?i)"?x-api-key"?\s*[:=]\s*"?[A-Za-z0-9._~+/=-]{8,}"?`)},
	{re: regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])bearer\s+[A-Za-z0-9._~+/=-]{16,}`), preservePrefix: true},
	{re: regexp.MustCompile(`(?i)\bml_seller_[A-Za-z0-9_-]{8,}`)},
	{re: regexp.MustCompile(`(?i)\bmps_[A-Za-z0-9_-]{12,}`)},
	{re: regexp.MustCompile(`(?i)\bmp_[A-Za-z0-9_-]{12,}`)},
	{re: regexp.MustCompile(`(?i)\bsk-[A-Za-z0-9_-]{16,}`)},
	{re: regexp.MustCompile(`(?i)\bmv_[A-Fa-f0-9]{24,}`)},
	{re: regexp.MustCompile(`(?i)\bsv_[A-Fa-f0-9]{24,}`)},
	{re: regexp.MustCompile(`(?i)\bghp_[A-Za-z0-9]{20,}`)},
	{re: regexp.MustCompile(`(?i)\bgithub_pat_[A-Za-z0-9_]{20,}`)},
	{re: regexp.MustCompile(`(?i)\bwhsec_[A-Za-z0-9+/=_-]{16,}`)},
	{re: regexp.MustCompile(`(?i)\bre_[A-Za-z0-9_]{20,}`)},
	{re: regexp.MustCompile(`(?is)-----BEGIN\s+[A-Z0-9 ]*PRIVATE KEY(?:\s+BLOCK)?-----[\s\S]*?(?:-----END\s+[A-Z0-9 ]*PRIVATE KEY(?:\s+BLOCK)?-----|$)`)},
}

const supportRedactedMarker = "[redacted secret]"

// redactSupportSecrets returns s with credential-shaped substrings replaced
// and reports whether anything was replaced.
func redactSupportSecrets(s string) (string, bool) {
	redacted := false
	for _, p := range supportSecretPatterns {
		if p.re.MatchString(s) {
			if p.preservePrefix {
				s = p.re.ReplaceAllString(s, "${1}"+supportRedactedMarker)
			} else {
				s = p.re.ReplaceAllString(s, supportRedactedMarker)
			}
			redacted = true
		}
	}
	return s, redacted
}
