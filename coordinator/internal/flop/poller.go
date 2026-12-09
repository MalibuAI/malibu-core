package flop

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-ss58"
	"golang.org/x/net/publicsuffix"
)

const maxSnapshotBodyBytes = 8 << 20

// HostResolver resolves hostnames to IP addresses for anti-wash clustering.
type HostResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type netResolver struct{}

func (netResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, network, host)
}

var knownCDNCIDRs = mustParsePrefixes([]string{
	// Cloudflare IPv4 & IPv6
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"104.16.0.0/12",
	"108.162.192.0/18",
	"131.0.72.0/22",
	"141.101.64.0/18",
	"162.158.0.0/15",
	"172.64.0.0/13",
	"173.245.48.0/20",
	"188.114.96.0/20",
	"190.93.240.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"2400:cb00::/32",
	"2405:8100::/32",
	"2405:b500::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
	// Fastly IPv4 & IPv6
	"151.101.0.0/16",
	"199.232.0.0/16",
	"2a04:4e40::/32",
	"2a04:4e42::/32",
})

var sharedHostingSuffixes = map[string]struct{}{
	"sslip.io":          {},
	"nip.io":            {},
	"xip.io":            {},
	"ts.net":            {},
	"trycloudflare.com": {},
	"loca.lt":           {},
	"serveo.net":        {},
	"ngrok.io":          {},
	"ngrok.com":         {},
	"ngrok-free.app":    {},
	"ngrok-free.dev":    {},
	"ngrok.app":         {},
	"duckdns.org":       {},
	"ddns.net":          {},
	"no-ip.org":         {},
	"no-ip.biz":         {},
	"ydns.eu":           {},
	"dynv6.net":         {},
	"hopto.org":         {},
	"zapto.org":         {},
	"workers.dev":       {},
	"pages.dev":         {},
	"github.io":         {},
	"cloudfront.net":    {},
}

var ddnsProviderDomains = map[string]struct{}{
	"duckdns.org": {},
	"ddns.net":    {},
	"no-ip.org":   {},
	"no-ip.biz":   {},
	"ydns.eu":     {},
	"dynv6.net":   {},
	"hopto.org":   {},
	"zapto.org":   {},
}

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		p, err := netip.ParsePrefix(s)
		if err == nil {
			out = append(out, p)
		}
	}
	return out
}

var defaultCatalogHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("blocked insecure redirect")
		}
		return nil
	},
}

// FetchSnapshot fetches and decodes the CC0 FLOP catalog snapshot.
func FetchSnapshot(ctx context.Context, client *http.Client, catalogURL string) (CatalogSnapshot, error) {
	if client == nil {
		client = defaultCatalogHTTPClient
	}
	if strings.TrimSpace(catalogURL) == "" {
		catalogURL = DefaultCatalogURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, catalogURL, nil)
	if err != nil {
		return CatalogSnapshot{}, fmt.Errorf("build catalog request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return CatalogSnapshot{}, fmt.Errorf("fetch catalog snapshot: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return CatalogSnapshot{}, fmt.Errorf("catalog snapshot HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotBodyBytes+1))
	if err != nil {
		return CatalogSnapshot{}, fmt.Errorf("read catalog snapshot: %w", err)
	}
	if len(body) > maxSnapshotBodyBytes {
		return CatalogSnapshot{}, fmt.Errorf("catalog snapshot exceeds %d bytes", maxSnapshotBodyBytes)
	}
	var snap CatalogSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return CatalogSnapshot{}, fmt.Errorf("decode catalog snapshot: %w", err)
	}
	return snap, nil
}

// ParsedMiner is a snapshot miner enriched with SS58 decoding, network normalization,
// and union-find cluster metadata.
type ParsedMiner struct {
	Raw             SnapshotMiner
	SS58Address     string
	SS58Short       string
	Pubkey          [32]byte
	PubkeyHex       string
	Handle          string
	Model           string
	EndpointHost    string
	EphemeralHost   bool
	NormalizedIP    string
	IPGroupID       string
	OrgClusterID    string
	ClusterSize     int
	ClusterCleanIPs int
	BehindCDN       bool
	OptOut          bool
	Claimed         bool
	ClaimInfo       *MinerClaimRecord
}

// ParseAndClusterMiners decodes SS58 identities, extracts/normalizes endpoint IPs
// (skipping cross-domain merges across known Anycast/CDN CIDRs while marking behind_cdn),
// and computes union-find org_cluster assignments across /24, /48, eTLD+1, .ts.net tailnets,
// DDNS stems, and claimed owner graphs.
func ParseAndClusterMiners(
	ctx context.Context,
	snap CatalogSnapshot,
	claimsByPubkey map[string]MinerClaimRecord,
	optOuts map[string]bool,
	resolver HostResolver,
	resolveDNS bool,
) []ParsedMiner {
	if resolveDNS && resolver == nil {
		resolver = netResolver{}
	}

	miners := make([]ParsedMiner, 0, len(snap.Miners))
	seenPub := make(map[string]struct{}, len(snap.Miners))

	for _, rec := range snap.Miners {
		addr := strings.TrimSpace(rec.Account)
		if addr == "" {
			continue
		}
		_, pub, err := ss58.DecodeSS58(addr)
		if err != nil {
			continue
		}
		pubHex := ss58.CanonicalPubkeyHex(pub)
		if _, dup := seenPub[pubHex]; dup {
			continue
		}
		seenPub[pubHex] = struct{}{}

		handle := strings.TrimSpace(rec.Handle)
		if handle == "" {
			handle = strings.TrimSpace(rec.Moniker)
		}
		if handle == "" {
			handle = "flop-" + pubHex[:8]
		}

		pm := ParsedMiner{
			Raw:         rec,
			SS58Address: addr,
			SS58Short:   ss58.TruncateSS58(addr),
			Pubkey:      pub,
			PubkeyHex:   pubHex,
			Handle:      handle,
			Model:       strings.TrimSpace(rec.Model),
			OptOut:      optOuts[pubHex],
		}
		if claim, ok := claimsByPubkey[pubHex]; ok && claim.Status == "active" {
			cCopy := claim
			pm.Claimed = true
			pm.ClaimInfo = &cCopy
		}

		// Inspect endpoints for hostnames, ephemeral tunnels, embedded IPs, and DNS.
		var resolvedAddrs []netip.Addr
		for i, ep := range rec.Endpoints {
			host := parseEndpointHost(ep.Origin)
			if host == "" {
				continue
			}
			if i == 0 {
				pm.EndpointHost = host
			}
			if IsEphemeralTunnelHost(host) {
				pm.EphemeralHost = true
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				resolvedAddrs = append(resolvedAddrs, ip.Unmap())
			} else if ip, ok := ExtractEmbeddedIP(host); ok {
				resolvedAddrs = append(resolvedAddrs, ip.Unmap())
			} else if resolveDNS && resolver != nil && !pm.EphemeralHost {
				if ips, err := resolver.LookupNetIP(ctx, "ip", host); err == nil {
					for _, ip := range ips {
						resolvedAddrs = append(resolvedAddrs, ip.Unmap())
					}
				}
			}
		}

		var nonCDNIPs []netip.Addr
		for _, ip := range resolvedAddrs {
			if IsKnownCDNCIDR(ip) {
				pm.BehindCDN = true
				continue
			}
			nonCDNIPs = append(nonCDNIPs, ip)
		}
		if len(nonCDNIPs) > 0 {
			norm := NormalizeHostIP(nonCDNIPs[0])
			pm.NormalizedIP = norm.String()
			pm.IPGroupID = opaqueGroupID("ipgrp", pm.NormalizedIP)
		} else if tailnet, ok := ExtractTailnet(pm.EndpointHost); ok {
			pm.IPGroupID = opaqueGroupID("tailnet", tailnet)
		} else {
			pm.IPGroupID = opaqueGroupID("miner", pm.PubkeyHex)
		}

		miners = append(miners, pm)
	}

	assignClusters(miners)
	return miners
}

type unionFind struct {
	parent []int
}

func newUnionFind(n int) *unionFind {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return &unionFind{parent: p}
}

func (u *unionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b int) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		u.parent[rb] = ra
	}
}

func assignClusters(miners []ParsedMiner) {
	n := len(miners)
	if n == 0 {
		return
	}
	uf := newUnionFind(n)
	buckets := make(map[string]int)
	joinKey := func(key string, idx int) {
		if key == "" {
			return
		}
		if prev, exists := buckets[key]; exists {
			uf.union(prev, idx)
			return
		}
		buckets[key] = idx
	}

	for i, m := range miners {
		// 1. /24 IPv4 or /48 IPv6 subnet (only for non-CDN IPs)
		if m.NormalizedIP != "" && !m.BehindCDN {
			if p, err := netip.ParsePrefix(m.NormalizedIP); err == nil {
				joinKey("subnet:"+ClusterPrefix(p.Addr()).String(), i)
			}
		}
		// 2. Tailnet (.ts.net)
		if tailnet, ok := ExtractTailnet(m.EndpointHost); ok {
			joinKey("tailnet:"+tailnet, i)
		}
		// 3. DDNS stem
		if stem, ok := ExtractDDNSStem(m.EndpointHost); ok {
			joinKey("ddns:"+stem, i)
		}
		// 4. eTLD+1 domain (skipping shared/tunnel/DDNS suffixes)
		if etld, ok := ExtractETLDPlusOne(m.EndpointHost); ok {
			joinKey("domain:"+etld, i)
		}
		// 5. Claimed owner graph (GitHub user ID & account ID)
		if m.ClaimInfo != nil {
			if m.ClaimInfo.GitHubUserID > 0 {
				joinKey("gh:"+strconv.FormatInt(m.ClaimInfo.GitHubUserID, 10), i)
			}
			if m.ClaimInfo.AccountID != "" {
				joinKey("acct:"+m.ClaimInfo.AccountID, i)
			}
		}
	}

	// Group members by union-find root to compute deterministic cluster IDs and clean IP counts.
	type compStats struct {
		minPubkey string
		members   []int
		cleanIPs  map[string]struct{}
	}
	comps := make(map[int]*compStats)
	for i := range miners {
		r := uf.find(i)
		c, ok := comps[r]
		if !ok {
			c = &compStats{
				minPubkey: miners[i].PubkeyHex,
				cleanIPs:  make(map[string]struct{}),
			}
			comps[r] = c
		}
		if miners[i].PubkeyHex < c.minPubkey {
			c.minPubkey = miners[i].PubkeyHex
		}
		c.members = append(c.members, i)
		if !miners[i].BehindCDN && miners[i].IPGroupID != "" {
			c.cleanIPs[miners[i].IPGroupID] = struct{}{}
		}
	}

	roots := make([]int, 0, len(comps))
	for r := range comps {
		roots = append(roots, r)
	}
	sort.Ints(roots)

	for _, r := range roots {
		c := comps[r]
		cid := opaqueGroupID("cluster", c.minPubkey)
		cleanCount := len(c.cleanIPs)
		if cleanCount == 0 {
			cleanCount = 1
		}
		for _, idx := range c.members {
			miners[idx].OrgClusterID = cid
			miners[idx].ClusterSize = len(c.members)
			miners[idx].ClusterCleanIPs = cleanCount
		}
	}
}

func opaqueGroupID(kind, value string) string {
	sum := sha256.Sum256([]byte(kind + ":" + value))
	return kind + "-" + hex.EncodeToString(sum[:8])
}

func parseEndpointHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// ExtractEmbeddedIP extracts embedded IPv4 or IPv6 literals from *.sslip.io,
// *.nip.io, and *.xip.io hostnames.
func ExtractEmbeddedIP(host string) (netip.Addr, bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	var prefix string
	switch {
	case strings.HasSuffix(h, ".sslip.io"):
		prefix = strings.TrimSuffix(h, ".sslip.io")
	case strings.HasSuffix(h, ".nip.io"):
		prefix = strings.TrimSuffix(h, ".nip.io")
	case strings.HasSuffix(h, ".xip.io"):
		prefix = strings.TrimSuffix(h, ".xip.io")
	default:
		return netip.Addr{}, false
	}
	if prefix == "" {
		return netip.Addr{}, false
	}
	// Dotted IPv4 at tail (e.g. "foo.192.0.2.10" or "192.0.2.10").
	parts := strings.Split(prefix, ".")
	if len(parts) >= 4 {
		cand := strings.Join(parts[len(parts)-4:], ".")
		if ip, err := netip.ParseAddr(cand); err == nil && ip.Is4() {
			return ip, true
		}
	}
	// Dashed IPv4 inside last label (e.g. "node-192-0-2-10" or "192-0-2-10").
	lastLabel := parts[len(parts)-1]
	dashParts := strings.Split(lastLabel, "-")
	if len(dashParts) >= 4 {
		cand := strings.Join(dashParts[len(dashParts)-4:], ".")
		if ip, err := netip.ParseAddr(cand); err == nil && ip.Is4() {
			return ip, true
		}
	}
	// Dashed IPv6 inside last label for sslip.io (e.g. "2001-db8--1").
	if strings.HasSuffix(h, ".sslip.io") && strings.Contains(lastLabel, "--") {
		v6Cand := strings.ReplaceAll(lastLabel, "-", ":")
		if ip, err := netip.ParseAddr(v6Cand); err == nil && ip.Is6() {
			return ip, true
		}
	}
	return netip.Addr{}, false
}

// NormalizeHostIP normalizes IPv4 to /32 and IPv6 to /64.
func NormalizeHostIP(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap()
	if ip.Is4() {
		return netip.PrefixFrom(ip, 32)
	}
	return netip.PrefixFrom(ip, 64).Masked()
}

// ClusterPrefix maps an IP to its /24 (IPv4) or /48 (IPv6) clustering subnet.
func ClusterPrefix(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap()
	if ip.Is4() {
		return netip.PrefixFrom(ip, 24).Masked()
	}
	return netip.PrefixFrom(ip, 48).Masked()
}

// IsKnownCDNCIDR reports whether ip lies in a known Anycast/CDN prefix.
func IsKnownCDNCIDR(ip netip.Addr) bool {
	ip = ip.Unmap()
	for _, p := range knownCDNCIDRs {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// IsEphemeralTunnelHost rejects ephemeral tunnel domains such as trycloudflare.com,
// ngrok*, loca.lt, and serveo.net.
func IsEphemeralTunnelHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	for _, suffix := range []string{"trycloudflare.com", "loca.lt", "serveo.net"} {
		if h == suffix || strings.HasSuffix(h, "."+suffix) {
			return true
		}
	}
	for _, label := range strings.Split(h, ".") {
		if strings.HasPrefix(label, "ngrok") {
			return true
		}
	}
	return false
}

// ExtractTailnet returns the tailnet root (e.g. "tail1234.ts.net") for *.ts.net hosts.
func ExtractTailnet(host string) (string, bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if !strings.HasSuffix(h, ".ts.net") {
		return "", false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 4 {
		return "", false
	}
	return strings.Join(labels[len(labels)-3:], "."), true
}

// ExtractDDNSStem extracts a normalized operator stem from known DDNS domains so
// sibling hosts like "alice-rig1.duckdns.org" and "alice-rig2.duckdns.org" cluster together.
func ExtractDDNSStem(host string) (string, bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	matchedDomain := ""
	for ddnsDomain := range ddnsProviderDomains {
		if strings.HasSuffix(h, "."+ddnsDomain) {
			matchedDomain = ddnsDomain
			break
		}
	}
	if matchedDomain == "" {
		return "", false
	}
	sub := strings.TrimSuffix(h, "."+matchedDomain)
	if sub == "" || sub == h {
		return "", false
	}
	// Take leftmost label, strip trailing rig/numeric suffix (e.g. "-rig1", "_02", "12").
	label := strings.Split(sub, ".")[0]
	stem := stripDDNSSuffix(label)
	if len(stem) < 4 {
		return "", false
	}
	return stem + "." + matchedDomain, true
}

func stripDDNSSuffix(label string) string {
	// Strip trailing "-rigN", "-nodeN", "-gpuN", or trailing digits/separators.
	s := label
	for _, marker := range []string{"-rig", "_rig", "-node", "_node", "-gpu", "_gpu", "-mac", "_mac"} {
		if idx := strings.LastIndex(s, marker); idx > 0 {
			tail := s[idx+len(marker):]
			if tail == "" || isAllDigits(tail) {
				s = s[:idx]
				break
			}
		}
	}
	s = strings.TrimRight(s, "0123456789-_")
	return s
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ExtractETLDPlusOne returns the eTLD+1 domain when it is not a shared tunnel,
// wildcard-IP DNS, tailnet, or DDNS provider suffix.
func ExtractETLDPlusOne(host string) (string, bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return "", false
	}
	for suffix := range sharedHostingSuffixes {
		if h == suffix || strings.HasSuffix(h, "."+suffix) {
			return "", false
		}
	}
	etld, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil || etld == "" {
		return "", false
	}
	if _, shared := sharedHostingSuffixes[etld]; shared {
		return "", false
	}
	return etld, true
}
