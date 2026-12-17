package router

import (
	"net/url"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// teeOrigin is a normalised URL origin (scheme, host, port). The TEE route
// origin is that of a model's ehbp_upstream_url, and a leg is on the TEE
// route when its base URL has the same origin. Every check that asks "is
// this leg the TEE route?" uses it: the X-Malibu-Trust tee/zdr filters,
// X-Malibu-Sort: privacy, and the X-Malibu-TEE header. One helper keeps the
// routing filters and the header claim from drifting apart.
type teeOrigin struct {
	scheme string
	host   string
	port   string
}

// parseTEEOrigin parses raw into a normalised origin. Scheme and host are
// lowercased (an IPv6 zone keeps its case: interface names are
// case-sensitive); an empty port becomes the scheme's default (443 for
// https, 80 for http), so https://h and https://h:443 are the same origin.
// Path and fragment are ignored, as before, so every path on the origin is
// the TEE route (config already refuses userinfo and query on these URLs).
// A non-ASCII host fails: Unicode lowercasing can differ from the IDNA
// mapping net/http dials. Anything else (a port written differently, a
// trailing dot) is compared as written, so a mismatch fails closed.
func parseTEEOrigin(raw string) (teeOrigin, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return teeOrigin{}, false
	}
	host := u.Hostname()
	if host == "" {
		return teeOrigin{}, false
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return teeOrigin{}, false
		}
	}
	addr, zone, zoned := strings.Cut(host, "%")
	host = strings.ToLower(addr)
	if zoned {
		host += "%" + zone
	}
	o := teeOrigin{
		scheme: strings.ToLower(u.Scheme),
		host:   host,
		port:   u.Port(),
	}
	if o.port == "" {
		switch o.scheme {
		case "https":
			o.port = "443"
		case "http":
			o.port = "80"
		}
	}
	return o, true
}

// teeRouteOriginFor returns the origin of modelCfg's TEE route; ok is false
// when the model is not TEE-routed or its ehbp_upstream_url does not parse.
func teeRouteOriginFor(modelCfg config.RouterBackendModelConfig) (teeOrigin, bool) {
	if !isTEERoutedModel(modelCfg) {
		return teeOrigin{}, false
	}
	return parseTEEOrigin(modelCfg.EHBPUpstreamURL)
}

// matches reports whether baseURL has this origin.
func (o teeOrigin) matches(baseURL string) bool {
	leg, ok := parseTEEOrigin(baseURL)
	return ok && leg == o
}

// isTEERouteLeg reports whether baseURL is a leg of modelCfg's TEE route.
func isTEERouteLeg(modelCfg config.RouterBackendModelConfig, baseURL string) bool {
	o, ok := teeRouteOriginFor(modelCfg)
	return ok && o.matches(baseURL)
}
