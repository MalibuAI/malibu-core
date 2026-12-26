package flop

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/affiliateapi"
	"github.com/augstar/macprovider-coordinator/internal/stats"
	"github.com/augstar/macprovider-ss58"
	"github.com/gtank/merlin"
	"github.com/gtank/ristretto255"
	"github.com/rs/zerolog"
)

func testMinerKey(t *testing.T, seed string) (string, [32]byte, ristretto255.Scalar) {
	t.Helper()
	hSk := sha512.Sum512([]byte("flop-test-sk:" + seed))
	var sk ristretto255.Scalar
	sk.FromUniformBytes(hSk[:])
	var pkElem ristretto255.Element
	pkElem.ScalarBaseMult(&sk)
	var pub [32]byte
	pkElem.Encode(pub[:0])
	addr, err := ss58.EncodeSS58(42, pub)
	if err != nil {
		t.Fatalf("EncodeSS58: %v", err)
	}
	return addr, pub, sk
}

func signTestMessage(t *testing.T, sk ristretto255.Scalar, pub [32]byte, msg []byte, wrapPolkadot bool) string {
	t.Helper()
	payload := msg
	if wrapPolkadot {
		payload = append(append([]byte("<Bytes>"), msg...), []byte("</Bytes>")...)
	}
	hR := sha512.Sum512(append([]byte("nonce:"), payload...))
	var r ristretto255.Scalar
	r.FromUniformBytes(hR[:])
	var rElem ristretto255.Element
	rElem.ScalarBaseMult(&r)
	var rBytes [32]byte
	rElem.Encode(rBytes[:0])

	tr := merlin.NewTranscript("SigningContext")
	tr.AppendMessage([]byte(""), []byte("substrate"))
	tr.AppendMessage([]byte("sign-bytes"), payload)
	tr.AppendMessage([]byte("proto-name"), []byte("Schnorr-sig"))
	tr.AppendMessage([]byte("sign:pk"), pub[:])
	tr.AppendMessage([]byte("sign:R"), rBytes[:])
	chBytes := tr.ExtractBytes([]byte("sign:c"), 64)

	var k, ks, s ristretto255.Scalar
	k.FromUniformBytes(chBytes)
	ks.Multiply(&k, &sk)
	s.Add(&r, &ks)

	sig := make([]byte, 64)
	copy(sig[:32], rBytes[:])
	s.Encode(sig[32:32])
	sig[63] |= 0x80
	return "0x" + hex.EncodeToString(sig)
}

func validSnapshotMiner(addr, origin string) SnapshotMiner {
	return SnapshotMiner{
		Account:    addr,
		Status:     "ok",
		Active:     true,
		Model:      "Qwen/Qwen2.5-32B-Instruct",
		MinEscrow:  "5000000000000000000", // 5 FLOP
		Offers:     2,
		TotalStake: 2500,
		KeyBinding: SnapshotKeyBinding{Status: "bound"},
		Uptime:     &SnapshotUptime{Ready24h: 0.96, Live7d: 0.92},
		Reliability: &SnapshotReliability{
			Settled:          120,
			Timeouts:         5,
			ForceOpenExpired: 2,
			OfferOpenFailed:  1,
			ChannelsOpened:   128,
			GNTotal:          500000,
			PaidFLOP:         100,
		},
		Calibration: &SnapshotCalibration{
			LeaseActive:     true,
			VerifiedJobs:    12,
			CapGflopsPerSec: 85000,
		},
		Canary: &SnapshotCanary{Status: "ok"},
		Endpoints: []SnapshotEndpoint{
			{Origin: origin, Status: "ok"},
		},
	}
}

type staticResolver map[string][]netip.Addr

func (r staticResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	return r[host], nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestEmbeddedIPAndClustering(t *testing.T) {
	if ip, ok := ExtractEmbeddedIP("node-198-51-100-7.sslip.io"); !ok || ip.String() != "198.51.100.7" {
		t.Fatalf("sslip.io dashed got (%v, %v)", ip, ok)
	}
	if ip, ok := ExtractEmbeddedIP("203.0.113.12.nip.io"); !ok || ip.String() != "203.0.113.12" {
		t.Fatalf("nip.io dotted got (%v, %v)", ip, ok)
	}
	if ip, ok := ExtractEmbeddedIP("2001-db8--1.sslip.io"); !ok || ip.String() != "2001:db8::1" {
		t.Fatalf("sslip.io v6 got (%v, %v)", ip, ok)
	}
	if !IsEphemeralTunnelHost("foo.trycloudflare.com") || !IsEphemeralTunnelHost("abc.ngrok-free.app") || !IsEphemeralTunnelHost("x.loca.lt") || !IsEphemeralTunnelHost("y.serveo.net") {
		t.Fatal("expected ephemeral tunnel hosts to be rejected")
	}

	m1Addr, _, _ := testMinerKey(t, "c1")
	m2Addr, _, _ := testMinerKey(t, "c2")
	m3Addr, _, _ := testMinerKey(t, "c3")
	m4Addr, _, _ := testMinerKey(t, "c4")
	m5Addr, _, _ := testMinerKey(t, "c5")
	m6Addr, _, _ := testMinerKey(t, "c6")

	resolver := staticResolver{
		"a.example.com": {netip.MustParseAddr("104.16.1.2")}, // Cloudflare Anycast
		"b.example.org": {netip.MustParseAddr("104.16.1.3")}, // Cloudflare Anycast
	}

	snap := CatalogSnapshot{
		Miners: []SnapshotMiner{
			// m1 & m2 share /24 via sslip.io
			validSnapshotMiner(m1Addr, "https://198-51-100-10.sslip.io"),
			validSnapshotMiner(m2Addr, "https://198-51-100-11.sslip.io"),
			// m3 & m4 share DDNS stem
			validSnapshotMiner(m3Addr, "https://alicedev-rig1.duckdns.org"),
			validSnapshotMiner(m4Addr, "https://alicedev-rig2.duckdns.org"),
			// m5 & m6 are behind Cloudflare CDN on different domains -> MUST NOT cross-domain merge!
			validSnapshotMiner(m5Addr, "https://a.example.com"),
			validSnapshotMiner(m6Addr, "https://b.example.org"),
		},
	}

	parsed := ParseAndClusterMiners(context.Background(), snap, nil, nil, resolver, true)
	byAddr := map[string]ParsedMiner{}
	for _, p := range parsed {
		byAddr[p.SS58Address] = p
	}
	if byAddr[m1Addr].OrgClusterID != byAddr[m2Addr].OrgClusterID || byAddr[m1Addr].ClusterSize != 2 {
		t.Fatalf("/24 miners should cluster together: %+v vs %+v", byAddr[m1Addr], byAddr[m2Addr])
	}
	if byAddr[m3Addr].OrgClusterID != byAddr[m4Addr].OrgClusterID || byAddr[m3Addr].ClusterSize != 2 {
		t.Fatalf("DDNS stem miners should cluster together: %+v vs %+v", byAddr[m3Addr], byAddr[m4Addr])
	}
	if !byAddr[m5Addr].BehindCDN || !byAddr[m6Addr].BehindCDN {
		t.Fatal("expected behind_cdn=true for Cloudflare IPs")
	}
	if byAddr[m5Addr].OrgClusterID == byAddr[m6Addr].OrgClusterID {
		t.Fatal("CDN anycast IPs must not merge distinct domains")
	}
}

func TestHardGatesAndWashExclusion(t *testing.T) {
	addr, pub, _ := testMinerKey(t, "gate")
	base := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	pm := ParsedMiner{Raw: base, SS58Address: addr, Pubkey: pub, PubkeyHex: ss58.CanonicalPubkeyHex(pub)}

	if g := EvaluateHardGates(pm, nil, 0); !g.Eligible || g.WashFlagged {
		t.Fatalf("expected clean eligible miner, got %+v", g)
	}

	// Wash outlier (#2457/#2560): paid_per_gn > 0.008 && paid_flop > 2000
	wash := pm
	wRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	wRaw.Reliability.GNTotal = 100000
	wRaw.Reliability.PaidFLOP = 2500 // 0.025 FLOP/GN > 0.008 && > 2000 FLOP
	wash.Raw = wRaw
	if g := EvaluateHardGates(wash, nil, 0); g.Eligible || !g.WashFlagged {
		t.Fatalf("expected wash outlier exclusion, got %+v", g)
	}

	// Ephemeral tunnel rejection
	eph := pm
	eph.EphemeralHost = true
	if g := EvaluateHardGates(eph, nil, 0); g.Eligible {
		t.Fatal("expected ephemeral tunnel rejection")
	}

	// ForceOpenExpired >= 70%
	fo := pm
	foRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	foRaw.Reliability.ChannelsOpened = 100
	foRaw.Reliability.ForceOpenExpired = 70
	fo.Raw = foRaw
	if g := EvaluateHardGates(fo, nil, 0); g.Eligible {
		t.Fatal("expected forceOpenExpired >= 0.70 rejection")
	}

	// MinEscrow > 25 FLOP and no_offers are congestion-resilient 0.75x multiplier factors, not hard rejects.
	baseGate := EvaluateHardGates(pm, nil, 0)
	if !baseGate.Eligible || baseGate.CongestionPenalized {
		t.Fatalf("expected unpenalized base miner, got %+v", baseGate)
	}
	esc := pm
	escRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	escRaw.MinEscrow = "26000000000000000000"
	esc.Raw = escRaw
	escGate := EvaluateHardGates(esc, nil, 0)
	if !escGate.Eligible || !escGate.CongestionPenalized {
		t.Fatalf("expected minEscrow > 25 FLOP to remain eligible with congestion penalty, got %+v", escGate)
	}
	if ratio := escGate.RawMultiplierM / baseGate.RawMultiplierM; ratio < 0.749 || ratio > 0.751 {
		t.Fatalf("expected 0.75x multiplier for minEscrow > 25 FLOP, got ratio=%v (%v vs %v)", ratio, escGate.RawMultiplierM, baseGate.RawMultiplierM)
	}

	noOff := pm
	noOffRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	noOffRaw.Offers = 0
	noOff.Raw = noOffRaw
	noOffGate := EvaluateHardGates(noOff, nil, 0)
	if !noOffGate.Eligible || !noOffGate.CongestionPenalized {
		t.Fatalf("expected no_offers to remain eligible with congestion penalty, got %+v", noOffGate)
	}
	if ratio := noOffGate.RawMultiplierM / baseGate.RawMultiplierM; ratio < 0.749 || ratio > 0.751 {
		t.Fatalf("expected 0.75x multiplier for no_offers, got ratio=%v", ratio)
	}

	// Lowered congestion floors: ready24h=0.20, live7d=0.20, settled=1, settle_rate>=0.15 pass; below rejects.
	lowOK := pm
	lowOKRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	lowOKRaw.Uptime = &SnapshotUptime{Ready24h: 0.20, Live7d: 0.20}
	lowOKRaw.Reliability.Settled = 1
	lowOKRaw.Reliability.Timeouts = 4 // settle rate = 1/5 = 0.20 >= 0.15
	lowOKRaw.Reliability.ForceOpenExpired = 0
	lowOKRaw.Reliability.OfferOpenFailed = 0
	lowOKRaw.Reliability.ChannelsOpened = 5
	lowOK.Raw = lowOKRaw
	if g := EvaluateHardGates(lowOK, nil, 0); !g.Eligible {
		t.Fatalf("expected lowered congestion floor miner to pass, got %+v", g)
	}
	lowBad := lowOK
	lowBadRaw := *lowOKRaw.Reliability
	lowBadRaw.Timeouts = 10 // settle rate = 1/11 = 0.09 < 0.15
	lowBad.Raw.Reliability = &lowBadRaw
	if g := EvaluateHardGates(lowBad, nil, 0); g.Eligible {
		t.Fatal("expected settle_rate < 0.15 rejection")
	}

	// StrictScoringPolicy preserves v1 hard rejects for congestion-sensitive fields.
	if g := EvaluateHardGatesWithPolicy(esc, nil, 0, StrictScoringPolicy()); g.Eligible {
		t.Fatal("expected strict policy to reject minEscrow > 25 FLOP")
	}
	if g := EvaluateHardGatesWithPolicy(noOff, nil, 0, StrictScoringPolicy()); g.Eligible {
		t.Fatal("expected strict policy to reject no_offers")
	}
	if g := EvaluateHardGatesWithPolicy(lowOK, nil, 0, StrictScoringPolicy()); g.Eligible {
		t.Fatal("expected strict policy to reject lowered congestion floors")
	}

	// DefaultScoringPolicy (v2) trusts authoritative on-chain leaseActive && capGflops >= 25000
	// even when Firstset reports calibration.verifiedJobs == 0; StrictScoringPolicy (v1) rejects < 8 jobs.
	calZero := pm
	calZeroRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	calZeroRaw.Calibration = &SnapshotCalibration{
		LeaseActive:     true,
		VerifiedJobs:    0,
		CapGflopsPerSec: 169354,
	}
	calZero.Raw = calZeroRaw
	if g := EvaluateHardGatesWithPolicy(calZero, nil, 0, DefaultScoringPolicy()); !g.Eligible {
		t.Fatalf("expected v2 default policy to accept leaseActive=true, verifiedJobs=0, capGflops=169354, got %+v", g)
	}
	if g := EvaluateHardGatesWithPolicy(calZero, nil, 0, StrictScoringPolicy()); g.Eligible {
		t.Fatalf("expected v1 strict policy to reject verifiedJobs=0, got %+v", g)
	}
	calZeroInactive := calZero
	calZeroInactiveRaw := calZeroRaw
	calZeroInactiveRaw.Calibration = &SnapshotCalibration{
		LeaseActive:     false,
		VerifiedJobs:    0,
		CapGflopsPerSec: 169354,
	}
	calZeroInactive.Raw = calZeroInactiveRaw
	if g := EvaluateHardGatesWithPolicy(calZeroInactive, nil, 0, DefaultScoringPolicy()); g.Eligible {
		t.Fatalf("expected v2 default policy to reject leaseActive=false even with capGflops=169354, got %+v", g)
	}

	// Methodology text reflects MinCalibrationJobs for both v2 and v1 policies.
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	v2Payload := BuildLeaderboardPayloadWithPolicy(nil, nil, SeasonTotals{}, nil, now, now.Add(time.Minute), DefaultScoringPolicy())
	if strings.Contains(v2Payload.Methodology.AntiWashGates, ">=8 jobs") {
		t.Fatalf("expected v2 methodology to omit '>=8 jobs', got %q", v2Payload.Methodology.AntiWashGates)
	}
	if !strings.Contains(v2Payload.Methodology.AntiWashGates, "calibration leaseActive & >=25,000 GFLOPS") {
		t.Fatalf("expected v2 methodology to document calibration leaseActive & >=25,000 GFLOPS, got %q", v2Payload.Methodology.AntiWashGates)
	}
	v1Payload := BuildLeaderboardPayloadWithPolicy(nil, nil, SeasonTotals{}, nil, now, now.Add(time.Minute), StrictScoringPolicy())
	if !strings.Contains(v1Payload.Methodology.AntiWashGates, "calibration leaseActive & >=8 jobs & >=25,000 GFLOPS") {
		t.Fatalf("expected v1 methodology to document '>=8 jobs', got %q", v1Payload.Methodology.AntiWashGates)
	}
	customPolicy := DefaultScoringPolicy()
	customPolicy.MinCalibrationJobs = 3
	customPayload := BuildLeaderboardPayloadWithPolicy(nil, nil, SeasonTotals{}, nil, now, now.Add(time.Minute), customPolicy)
	if !strings.Contains(customPayload.Methodology.AntiWashGates, "calibration leaseActive & >=3 jobs & >=25,000 GFLOPS") {
		t.Fatalf("expected custom methodology to reflect MinCalibrationJobs=3, got %q", customPayload.Methodology.AntiWashGates)
	}

	// Sybil exclusion always hard-rejects and marks WashExcluded; when ALSO internally
	// wash-flagged, InternalWashFlagged must still be true so routing weights stay 0.0.
	syb := pm
	syb.SybilFlagged = true
	syb.SybilReason = "excluded_sybil_operator"
	if g := EvaluateHardGates(syb, nil, 0); g.Eligible || !g.WashFlagged || !g.SybilExcluded || g.InternalWashFlagged || g.WashStatus != WashExcluded {
		t.Fatalf("expected Sybil exclusion hard gate (without internal wash), got %+v", g)
	}
	sybWash := wash
	sybWash.SybilFlagged = true
	sybWash.SybilReason = "excluded_sybil_operator"
	if g := EvaluateHardGates(sybWash, nil, 0); g.Eligible || !g.SybilExcluded || !g.InternalWashFlagged || !g.WashFlagged {
		t.Fatalf("expected both SybilExcluded and InternalWashFlagged when externally listed and internally wash-flagged, got %+v", g)
	}

	// FLOPMesh-only verified miner (with signed_offer) passes with neutral 0.80 uptime / settle-rate defaults.
	extOK := ParsedMiner{
		Raw: SnapshotMiner{
			Account:   addr,
			Model:     "qwen/qwen3-14b",
			MinEscrow: "4.0",
			Endpoints: []SnapshotEndpoint{{Origin: "https://m52.flopmesh.com", Status: "ok"}},
		},
		SS58Address:         addr,
		Pubkey:              pub,
		PubkeyHex:           ss58.CanonicalPubkeyHex(pub),
		FromFlopMesh:        true,
		ExternalReady:       true,
		ExternalSignedOffer: true,
		ExternalCapGflops:   65000,
	}
	extGate := EvaluateHardGates(extOK, nil, 0)
	if !extGate.Eligible || !extGate.ExternalOnly || extGate.RawMultiplierM != 0 || extGate.Ready24h != 0.80 || extGate.Live7d != 0.80 || extGate.SettleRate != 0.80 {
		t.Fatalf("expected FLOPMesh-only signed_offer miner to be display-eligible with 0 passive multiplier and 0.80 defaults, got %+v", extGate)
	}
	if alloc := AllocateDailyPassiveMicro([]ParsedMiner{extOK}, map[string]GateResult{extOK.PubkeyHex: extGate}, nil, SeasonTotals{}, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)); alloc[extOK.PubkeyHex] != 0 {
		t.Fatalf("expected external-only miner to receive 0 passive ledger points, got %d", alloc[extOK.PubkeyHex])
	}
	if err := validateExternalURL("http://example.com/miners.json"); err == nil {
		t.Fatal("expected non-https external URL to be rejected")
	}
	if err := validateExternalURL("https://127.0.0.1/miners.json"); err == nil {
		t.Fatal("expected loopback external URL to be rejected")
	}
	if err := validateExternalURL("https://10.0.0.1/miners.json"); err == nil {
		t.Fatal("expected private IP external URL to be rejected")
	}
	if err := validateExternalURL("https://100.64.0.1/miners.json"); err == nil {
		t.Fatal("expected CGNAT IP external URL to be rejected")
	}
	if isPublicIP(netip.MustParseAddr("169.254.169.254")) {
		t.Fatal("expected link-local metadata IP to be rejected by dialer helper")
	}
	if err := validateExternalURL("https://flopmesh.com/api/miners"); err != nil {
		t.Fatalf("expected public https URL to pass validation: %v", err)
	}
	// Verify hardenedClientCopy blocks redirects to private IPs even for custom HTTP clients,
	// strips DialTLSContext/InsecureSkipVerify overrides, and rejects arbitrary RoundTrippers.
	customClient := &http.Client{Transport: &http.Transport{
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return nil, nil },
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test verifies hardenedClientCopy clears it
			MinVersion:         tls.VersionTLS10,
		},
	}}
	hardened, err := hardenedClientCopy(customClient)
	if err != nil {
		t.Fatalf("hardenedClientCopy(*http.Transport) unexpected err: %v", err)
	}
	if customClient.CheckRedirect != nil {
		t.Fatal("hardenedClientCopy must not mutate caller client")
	}
	ht := hardened.Transport.(*http.Transport)
	if ht.DialTLSContext != nil || ht.DialTLS != nil || ht.TLSClientConfig.InsecureSkipVerify || ht.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("hardened transport failed to strip DialTLS/InsecureSkipVerify/old TLS: %+v", ht.TLSClientConfig)
	}
	badRedirReq, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1/secret", nil)
	if err := hardened.CheckRedirect(badRedirReq, []*http.Request{badRedirReq}); err == nil {
		t.Fatal("expected hardened custom client to block redirect to loopback")
	}
	if _, err := hardenedClientCopy(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })}); err == nil {
		t.Fatal("expected hardenedClientCopy to reject arbitrary custom RoundTripper")
	}
	extUnsigned := extOK
	extUnsigned.ExternalSignedOffer = false
	if g := EvaluateHardGates(extUnsigned, nil, 0); g.Eligible {
		t.Fatal("expected FLOPMesh-only miner without signed_offer to fail")
	}
	extStrict := EvaluateHardGatesWithPolicy(extOK, nil, 0, StrictScoringPolicy())
	if extStrict.Eligible {
		t.Fatal("expected strict policy to reject external-only miner")
	}
	dirOnly := extOK
	dirOnly.FromFlopMesh = false
	dirOnly.FromDirectory = true
	if g := EvaluateHardGates(dirOnly, nil, 0); g.Eligible {
		t.Fatal("expected directory-only miner without Firstset or FLOPMesh signed_offer to fail")
	}
	extLowCap := extOK
	extLowCap.ExternalCapGflops = 24000
	if g := EvaluateHardGates(extLowCap, nil, 0); g.Eligible {
		t.Fatal("expected FLOPMesh-only miner with cap_gflops < 25000 to fail")
	}
	extHTTP := extOK
	extHTTP.Raw.Endpoints = []SnapshotEndpoint{{Origin: "http://insecure.example.com", Status: "ok"}}
	if g := EvaluateHardGates(extHTTP, nil, 0); g.Eligible {
		t.Fatal("expected FLOPMesh-only miner without HTTPS endpoint to fail")
	}

	// Stake < 1000 FLOP
	st := pm
	stRaw := validSnapshotMiner(addr, "https://198-51-100-20.sslip.io")
	stRaw.TotalStake = 999
	st.Raw = stRaw
	if g := EvaluateHardGates(st, nil, 0); g.Eligible {
		t.Fatal("expected stake < 1000 FLOP rejection")
	}
}

func TestPassiveAllocationCapsAndPrivacy(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var miners []SnapshotMiner
	// 5 miners on the same IP (/32) -> must cap at 10.0 pts/day total across that IP!
	for i := 0; i < 5; i++ {
		addr, _, _ := testMinerKey(t, "sameip-"+strconv.Itoa(i))
		m := validSnapshotMiner(addr, "https://198-51-100-50.sslip.io")
		m.Calibration.CapGflopsPerSec = 150000
		m.TotalStake = 10000
		miners = append(miners, m)
	}
	parsed := ParseAndClusterMiners(context.Background(), CatalogSnapshot{Miners: miners}, nil, nil, nil, false)
	gates := make(map[string]GateResult, len(parsed))
	for _, pm := range parsed {
		gates[pm.PubkeyHex] = EvaluateHardGates(pm, nil, 0)
	}
	alloc := AllocateDailyPassiveMicro(parsed, gates, map[string]int{}, SeasonTotals{}, now)
	var sumMicro int64
	for _, v := range alloc {
		if v > MaxMinerDailyMicro {
			t.Fatalf("miner daily award %d exceeds 5 pts cap", v)
		}
		sumMicro += v
	}
	if sumMicro > MaxHostDailyMicro {
		t.Fatalf("same-IP total %d exceeds 10 pts/day host cap", sumMicro)
	}
	if sumMicro == 0 {
		t.Fatal("expected non-zero passive allocation")
	}

	// Many low-quality miners clearing lowered congestion floors (settled=1, settle_rate=0.20,
	// ready24h/live7d=0.20) must remain strictly bounded by DailyPassiveBudgetMicro.
	var lowMiners []SnapshotMiner
	for i := 0; i < 400; i++ {
		addr, _, _ := testMinerKey(t, "lowq-"+strconv.Itoa(i))
		m := validSnapshotMiner(addr, "https://m"+strconv.Itoa(i)+".org"+strconv.Itoa(i)+".com")
		m.Uptime = &SnapshotUptime{Ready24h: 0.20, Live7d: 0.20}
		m.Reliability.Settled = 1
		m.Reliability.Timeouts = 4
		m.Reliability.ForceOpenExpired = 0
		m.Reliability.OfferOpenFailed = 0
		m.Reliability.ChannelsOpened = 5
		lowMiners = append(lowMiners, m)
	}
	parsedLow := ParseAndClusterMiners(context.Background(), CatalogSnapshot{Miners: lowMiners}, nil, nil, nil, false)
	gatesLow := make(map[string]GateResult, len(parsedLow))
	for _, pm := range parsedLow {
		gatesLow[pm.PubkeyHex] = EvaluateHardGates(pm, nil, 0)
	}
	allocLow := AllocateDailyPassiveMicro(parsedLow, gatesLow, map[string]int{}, SeasonTotals{}, now)
	var lowTotal int64
	for _, v := range allocLow {
		if v > MaxMinerDailyMicro {
			t.Fatalf("low-quality miner award %d exceeds daily cap", v)
		}
		lowTotal += v
	}
	if lowTotal > DailyPassiveBudgetMicro {
		t.Fatalf("low-quality total %d exceeds daily passive budget %d", lowTotal, DailyPassiveBudgetMicro)
	}

	// Already-allocated today's budget (e.g. from earlier run under another policy version)
	// must bound subsequent awards AND exclude already-paid miners from consuming budget twice.
	priorSpent := DailyPassiveBudgetMicro - 1_000_000
	alreadyPaidPub := parsedLow[0].PubkeyHex
	// Pick the lexicographically smallest unpaid pubkey (allocation iterates in pubkeyHex order).
	unpaidPub := ""
	for _, pm := range parsedLow[1:] {
		if unpaidPub == "" || pm.PubkeyHex < unpaidPub {
			unpaidPub = pm.PubkeyHex
		}
	}
	allocRem := AllocateDailyPassiveMicro(parsedLow, gatesLow, map[string]int{}, SeasonTotals{
		PassiveTodayByPubkey: map[string]int64{alreadyPaidPub: priorSpent},
	}, now)
	if allocRem[alreadyPaidPub] != 0 {
		t.Fatalf("already-paid miner received duplicate allocation %d", allocRem[alreadyPaidPub])
	}
	if allocRem[unpaidPub] == 0 {
		t.Fatal("expected lexicographically first unpaid miner to receive remaining budget without already-paid miner consuming it")
	}
	var remTotal int64
	for _, v := range allocRem {
		remTotal += v
	}
	if priorSpent+remTotal > DailyPassiveBudgetMicro {
		t.Fatalf("priorSpent+remTotal = %d exceeds daily budget %d", priorSpent+remTotal, DailyPassiveBudgetMicro)
	}
}

func TestServiceClaimsOptOutAndHandlers(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	m1Addr, m1Pub, m1Sk := testMinerKey(t, "claim-1")
	m2Addr, _, _ := testMinerKey(t, "unclaimed-2")

	snapBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners: []SnapshotMiner{
			validSnapshotMiner(m1Addr, "https://198-51-100-70.sslip.io"),
			validSnapshotMiner(m2Addr, "https://198-51-101-80.sslip.io"),
		},
	})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(snapBody)
	}))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{
		CatalogURL: catSrv.URL,
		HTTPClient: catSrv.Client(),
		Store:      store,
		Now:        func() time.Time { return now },
	})
	svc.skipURLValidationForTest = true
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}

	// Inject active bridge (5x) & native (10x) entries for testing active tiers.
	store.AppendLedgerEntryForTest(LedgerEntry{
		PubkeyHex:      ss58.CanonicalPubkeyHex(m1Pub),
		EpochDay:       now.Truncate(24 * time.Hour),
		Track:          TrackActiveVerified022,
		PointsMicro:    25 * PointsMicroPerPoint,
		IdempotencyKey: "active-native-1",
		Status:         StatusUnclaimed,
		PolicyVersion:  DefaultPolicyVersion,
	})

	h := NewHandler(svc, "svc-secret", zerolog.Nop())

	// Unauthorized internal bearer must fail with 401.
	unauthReq := httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got %d", unauthRec.Code)
	}

	doInternal := func(method, path string, body any, acct string, gh int64) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer svc-secret")
		if acct != "" {
			req.Header.Set(affiliateapi.AccountIDHeader, acct)
		}
		if gh > 0 {
			req.Header.Set(affiliateapi.GitHubUserIDHeader, strconv.FormatInt(gh, 10))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Issue claim challenge
	chRec := doInternal(http.MethodPost, "/internal/flop/claim/challenge", ChallengeRequest{
		SS58Address: m1Addr,
		Action:      ActionClaim,
	}, "acct_1", 101)
	if chRec.Code != http.StatusOK {
		t.Fatalf("challenge status=%d body=%s", chRec.Code, chRec.Body.String())
	}
	var chResp ChallengeResponse
	_ = json.Unmarshal(chRec.Body.Bytes(), &chResp)

	// 2. Claim using polkadot-js <Bytes>-wrapped sr25519 signature
	sigHex := signTestMessage(t, m1Sk, m1Pub, []byte(chResp.Message), true)
	claimRec := doInternal(http.MethodPost, "/internal/flop/claim", ClaimRequest{
		SS58Address:   m1Addr,
		Nonce:         chResp.Nonce,
		Signature:     sigHex,
		DisplayHandle: "AliceRig01",
		XHandle:       "@alice_gpu",
	}, "acct_1", 101)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", claimRec.Code, claimRec.Body.String())
	}
	var claimResp MinerClaimRecord
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimResp)
	if claimResp.XHandle != "alice_gpu" || claimResp.DisplayHandle != "AliceRig01" {
		t.Fatalf("unexpected claimResp: %+v", claimResp)
	}

	// Replay same challenge nonce must fail 409.
	replayRec := doInternal(http.MethodPost, "/internal/flop/claim", ClaimRequest{
		SS58Address: m1Addr,
		Nonce:       chResp.Nonce,
		Signature:   sigHex,
	}, "acct_1", 101)
	if replayRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on replay, got %d", replayRec.Code)
	}

	// Refresh to observe claimed miner, 10x_native tier, and 2.0 routing weight.
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after claim: %v", err)
	}
	lb, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	rawLB, _ := json.Marshal(lb)
	if strings.Contains(string(rawLB), "198.51.100") || strings.Contains(string(rawLB), "sslip.io") || strings.Contains(string(rawLB), "acct_1") {
		t.Fatalf("public leaderboard leaked IP, endpoint, or account ID: %s", string(rawLB))
	}
	if lb.Summary.ClaimedMiners != 1 || lb.Summary.ActiveNativeMiners != 1 {
		t.Fatalf("unexpected summary: %+v", lb.Summary)
	}
	if lb.Miners[0].ActiveTier != ActiveTierNative || lb.Miners[0].DisplayHandle != "AliceRig01" {
		t.Fatalf("unexpected top miner: %+v", lb.Miners[0])
	}

	rwRec := doInternal(http.MethodGet, "/internal/flop/routing-weights", nil, "", 0)
	if rwRec.Code != http.StatusOK {
		t.Fatalf("routing-weights status=%d", rwRec.Code)
	}
	var rwResp RoutingWeightsResponse
	_ = json.Unmarshal(rwRec.Body.Bytes(), &rwResp)
	var m1Weight float64
	for _, w := range rwResp.Weights {
		if w.SS58Address == m1Addr {
			m1Weight = w.Weight
		}
	}
	if m1Weight != 2.0 {
		t.Fatalf("claimed clean unclustered miner weight=%v want 2.0", m1Weight)
	}

	// 3. Opt-out via public sr25519 challenge (no GitHub header needed)
	optChRec := doInternal(http.MethodPost, "/internal/flop/claim/challenge", ChallengeRequest{
		SS58Address: m1Addr,
		Action:      ActionOptOut,
	}, "", 0)
	if optChRec.Code != http.StatusOK {
		t.Fatalf("opt-out challenge status=%d body=%s", optChRec.Code, optChRec.Body.String())
	}
	var optCh ChallengeResponse
	_ = json.Unmarshal(optChRec.Body.Bytes(), &optCh)
	optSig := signTestMessage(t, m1Sk, m1Pub, []byte(optCh.Message), false)

	optRec := doInternal(http.MethodPost, "/internal/flop/opt-out", OptOutRequest{
		SS58Address: m1Addr,
		Nonce:       optCh.Nonce,
		Signature:   optSig,
		Action:      ActionOptOut,
	}, "", 0)
	if optRec.Code != http.StatusOK {
		t.Fatalf("opt-out status=%d body=%s", optRec.Code, optRec.Body.String())
	}

	// Opted-out miner immediately excluded from routing weights and next snapshot.
	rwAfter := svc.RoutingWeights()
	for _, w := range rwAfter.Weights {
		if w.SS58Address == m1Addr && (!w.Excluded || w.Weight != 0) {
			t.Fatalf("opted-out miner must be excluded with weight 0: %+v", w)
		}
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after opt-out: %v", err)
	}
	lbAfter, _ := svc.Snapshot()
	if lbAfter.Summary.OptedOutMiners != 1 || len(lbAfter.Miners) != 1 {
		t.Fatalf("expected 1 opted out and 1 remaining miner, got summary=%+v len=%d", lbAfter.Summary, len(lbAfter.Miners))
	}
}

func TestHandleValidation(t *testing.T) {
	badHandles := []string{"ab", "admin", "Malibu", "node-123", "flop-abc", "bad handle!", "-leading"}
	for _, h := range badHandles {
		if _, err := ValidateDisplayHandle(h); err == nil {
			t.Errorf("ValidateDisplayHandle(%q) should fail", h)
		}
	}
	if got, err := ValidateDisplayHandle("Valid_Rig.01"); err != nil || got != "Valid_Rig.01" {
		t.Fatalf("valid handle failed: got=%q err=%v", got, err)
	}
	if got, err := ValidateXHandle("@alice_gpu"); err != nil || got != "alice_gpu" {
		t.Fatalf("valid x handle failed: got=%q err=%v", got, err)
	}
	if _, err := ValidateXHandle("too_long_twitter_handle_16"); err == nil {
		t.Fatal("expected x_handle > 15 chars to fail")
	}
}

func TestProfileUpdateMyMinersLimitAndReenroll(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	svc := NewService(Config{Store: store, Now: func() time.Time { return now }})
	h := NewHandler(svc, "svc-secret", zerolog.Nop())

	// Claim 10 miners under ghID=202; 11th must fail with 409 claim_limit_exceeded.
	var firstAddr string
	var firstPub [32]byte
	var firstSk ristretto255.Scalar
	for i := 0; i < MaxClaimsPerGitHubUser+1; i++ {
		addr, pub, sk := testMinerKey(t, "limit-"+strconv.Itoa(i))
		if i == 0 {
			firstAddr, firstPub, firstSk = addr, pub, sk
		}
		ch, err := svc.IssueChallenge(context.Background(), ChallengeRequest{
			SS58Address: addr,
			Action:      ActionClaim,
		}, "acct_202", 202)
		if err != nil {
			t.Fatalf("IssueChallenge(%d): %v", i, err)
		}
		sig := signTestMessage(t, sk, pub, []byte(ch.Message), false)
		_, err = svc.ClaimMiner(context.Background(), ClaimRequest{
			SS58Address: addr,
			Nonce:       ch.Nonce,
			Signature:   sig,
		}, "acct_202", 202)
		if i < MaxClaimsPerGitHubUser && err != nil {
			t.Fatalf("ClaimMiner(%d): %v", i, err)
		}
		if i == MaxClaimsPerGitHubUser && err == nil {
			t.Fatal("expected 11th claim to exceed max 10 claims limit")
		}
	}

	// UpdateProfile succeeds for owner and fails for non-owner.
	reqBody, _ := json.Marshal(ProfileUpdateRequest{
		SS58Address:   firstAddr,
		DisplayHandle: "OwnerHandle99",
		XHandle:       "@owner99",
	})
	nonOwnerReq := httptest.NewRequest(http.MethodPost, "/internal/flop/profile", bytes.NewReader(reqBody))
	nonOwnerReq.Header.Set("Authorization", "Bearer svc-secret")
	nonOwnerReq.Header.Set(affiliateapi.AccountIDHeader, "acct_999")
	nonOwnerReq.Header.Set(affiliateapi.GitHubUserIDHeader, "999")
	nonOwnerRec := httptest.NewRecorder()
	h.ServeHTTP(nonOwnerRec, nonOwnerReq)
	if nonOwnerRec.Code != http.StatusForbidden {
		t.Fatalf("non-owner profile update code=%d want 403", nonOwnerRec.Code)
	}

	ownerReq := httptest.NewRequest(http.MethodPost, "/internal/flop/profile", bytes.NewReader(reqBody))
	ownerReq.Header.Set("Authorization", "Bearer svc-secret")
	ownerReq.Header.Set(affiliateapi.AccountIDHeader, "acct_202")
	ownerReq.Header.Set(affiliateapi.GitHubUserIDHeader, "202")
	ownerRec := httptest.NewRecorder()
	h.ServeHTTP(ownerRec, ownerReq)
	if ownerRec.Code != http.StatusOK {
		t.Fatalf("owner profile update code=%d body=%s", ownerRec.Code, ownerRec.Body.String())
	}

	// MyMiners lists 10 active claims.
	myReq := httptest.NewRequest(http.MethodGet, "/internal/flop/my-miners", nil)
	myReq.Header.Set("Authorization", "Bearer svc-secret")
	myReq.Header.Set(affiliateapi.AccountIDHeader, "acct_202")
	myReq.Header.Set(affiliateapi.GitHubUserIDHeader, "202")
	myRec := httptest.NewRecorder()
	h.ServeHTTP(myRec, myReq)
	if myRec.Code != http.StatusOK {
		t.Fatalf("my-miners code=%d", myRec.Code)
	}
	var myResp MyMinersResponse
	_ = json.Unmarshal(myRec.Body.Bytes(), &myResp)
	if len(myResp.Miners) != MaxClaimsPerGitHubUser || myResp.MaxClaims != MaxClaimsPerGitHubUser {
		t.Fatalf("my-miners got %d max %d", len(myResp.Miners), myResp.MaxClaims)
	}

	// Opt out then re-enroll firstAddr.
	optCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: firstAddr, Action: ActionOptOut}, "", 0)
	optSig := signTestMessage(t, firstSk, firstPub, []byte(optCh.Message), false)
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{
		SS58Address: firstAddr, Nonce: optCh.Nonce, Signature: optSig, Action: ActionOptOut,
	}); err != nil {
		t.Fatalf("OptOut: %v", err)
	}
	reCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: firstAddr, Action: ActionReenroll}, "", 0)
	reSig := signTestMessage(t, firstSk, firstPub, []byte(reCh.Message), false)
	if st, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{
		SS58Address: firstAddr, Nonce: reCh.Nonce, Signature: reSig, Action: ActionReenroll,
	}); err != nil || st != "reenrolled" {
		t.Fatalf("Reenroll got (%q, %v)", st, err)
	}
}

func TestStatsMuxFlopLeaderboardMountAndErrorNoStore(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	muxErr := stats.NewMux(nil, stats.CORSConfig{}, "", "", nil, zerolog.Nop()).
		WithFlopLeaderboard(func(ctx context.Context) (any, time.Time, error) {
			return nil, time.Time{}, ErrNotReady
		}).Handler()

	rec := httptest.NewRecorder()
	muxErr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/stats/flop-leaderboard", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("error status = %d, want 503", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("error Cache-Control = %q, want no-store", cc)
	}

	// Disabled endpoint returns 404.
	muxDisabled := stats.NewMux(nil, stats.CORSConfig{}, "", "", nil, zerolog.Nop()).Handler()
	rec404 := httptest.NewRecorder()
	muxDisabled.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/v1/stats/flop-leaderboard", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", rec404.Code)
	}

	// Enabled endpoint returns 200 + ETag + public Cache-Control.
	muxOK := stats.NewMux(nil, stats.CORSConfig{}, "", "", nil, zerolog.Nop()).
		WithFlopLeaderboard(func(ctx context.Context) (any, time.Time, error) {
			return &LeaderboardPayload{Campaign: CampaignName, GeneratedAt: now.Format(time.RFC3339)}, now, nil
		}).Handler()
	recOK := httptest.NewRecorder()
	muxOK.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/v1/stats/flop-leaderboard", nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("ok status = %d, want 200 body=%s", recOK.Code, recOK.Body.String())
	}
	if !strings.Contains(recOK.Header().Get("Cache-Control"), "public") {
		t.Fatalf("expected public Cache-Control, got %q", recOK.Header().Get("Cache-Control"))
	}
}

func TestLiveSnapshotSchemaDecodingAndTelemetryEstimates(t *testing.T) {
	addr, _, _ := testMinerKey(t, "live-schema")
	rawJSON := `{
		"generatedAt": "2026-12-09T04:56:52.080Z",
		"miners": [{
			"account": "` + addr + `",
			"status": "ok",
			"model": "qwen/qwen3-8b",
			"keyBinding": {"status": "bound", "via": "signed-offer"},
			"capGflopsPerSec": 168170,
			"calibration": {"leaseActive": true, "verifiedJobs": 64, "capGflopsPerSec": 168170},
			"active": true,
			"stake": {"self": "0", "delegated": "34999999999408000000000", "sponsored": "34999999999408000000000"},
			"minEscrow": "3300000000000000000",
			"offers": 52,
			"uptime": {"ready24h": 0.829, "live7d": 0.997},
			"reliability": {
				"channelsOpened": 5582,
				"settled": 4221,
				"timeouts": 568,
				"voided": 0,
				"degraded": 0,
				"forceOpenExpired": 419,
				"offerOpenFailed": 381,
				"disputesOpened": 0,
				"fraudUpheld": 0,
				"slashes": 0,
				"settledMinerPaid": "27411229345785866493185",
				"settledGn": "20360716"
			},
			"endpoints": [{"origin": "https://198-51-100-77.sslip.io", "status": "ok", "latencyMs": 551}]
		}]
	}`

	var snap CatalogSnapshot
	if err := json.Unmarshal([]byte(rawJSON), &snap); err != nil {
		t.Fatalf("unmarshal live snapshot: %v", err)
	}
	parsed := ParseAndClusterMiners(context.Background(), snap, nil, nil, nil, false)
	if len(parsed) != 1 {
		t.Fatalf("parsed count = %d, want 1", len(parsed))
	}
	pm := parsed[0]
	if stake := pm.Raw.EffectiveStakeFLOP(); stake < 34999 || stake > 35001 {
		t.Fatalf("EffectiveStakeFLOP = %v, want ~35000 FLOP", stake)
	}
	g := EvaluateHardGates(pm, nil, 0)
	if !g.Eligible || g.WashFlagged {
		t.Fatalf("expected live-format miner to pass gates, got %+v", g)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	payload := BuildLeaderboardPayload(parsed, map[string]GateResult{pm.PubkeyHex: g}, SeasonTotals{
		PassiveByPubkey: map[string]int64{pm.PubkeyHex: 5 * PointsMicroPerPoint},
	}, nil, now, now.Add(time.Minute))
	if len(payload.Miners) != 1 {
		t.Fatalf("payload miners = %d, want 1", len(payload.Miners))
	}
	m := payload.Miners[0]
	if m.EstimatedVRAMGB != 24 {
		t.Fatalf("EstimatedVRAMGB = %d, want 24", m.EstimatedVRAMGB)
	}
	if m.EstimatedTokS <= 0 || !m.SpeedEstimated {
		t.Fatalf("expected estimated tok/s with SpeedEstimated=true, got (%v, %v)", m.EstimatedTokS, m.SpeedEstimated)
	}
	if m.SettledGN != 20360716 {
		t.Fatalf("SettledGN = %v, want 20360716", m.SettledGN)
	}
	if m.LatencyMs != 551 {
		t.Fatalf("LatencyMs = %v, want 551", m.LatencyMs)
	}
}

func TestDeleteAccountClaimsRemovesHandles(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	store.claims["pk_a"] = MinerClaimRecord{PubkeyHex: "pk_a", AccountID: "acct_a", GitHubUserID: 7, DisplayHandle: "owner", XHandle: "owner_x", Status: "active"}
	store.claims["pk_b"] = MinerClaimRecord{PubkeyHex: "pk_b", AccountID: "acct_b", GitHubUserID: 8, DisplayHandle: "other", Status: "active"}
	store.challenges["n"] = ChallengeRecord{AccountID: "acct_a", GitHubUserID: 7}
	if err := NewService(Config{Store: store}).DeleteAccountClaims(ctx, "acct_a"); err != nil {
		t.Fatal(err)
	}
	if _, left := store.claims["pk_a"]; left || len(store.claims) != 1 || len(store.challenges) != 0 {
		t.Fatalf("claims %v challenges %v", store.claims, store.challenges)
	}
	// The in-memory store must not pass for a database that is down.
	if err := NewService(Config{Store: store, StoreUnavailable: true}).DeleteAccountClaims(ctx, "acct_b"); err == nil {
		t.Fatal("an unreachable campaign database must fail the deletion step")
	}
	// When ReconnectStore recovers, DeleteAccountClaims succeeds against it.
	recovered := NewMemoryStore()
	recovered.claims["pk_c"] = MinerClaimRecord{PubkeyHex: "pk_c", AccountID: "acct_c", GitHubUserID: 9, DisplayHandle: "rec", Status: "active"}
	reconnected := false
	svc := NewService(Config{
		Store:            NewMemoryStore(),
		StoreUnavailable: true,
		ReconnectStore: func(_ context.Context) (Store, error) {
			if !reconnected {
				return nil, errors.New("still down")
			}
			return recovered, nil
		},
	})
	if err := svc.DeleteAccountClaims(ctx, "acct_c"); err == nil {
		t.Fatal("must fail closed while reconnect still fails")
	}
	reconnected = true
	if err := svc.DeleteAccountClaims(ctx, "acct_c"); err != nil {
		t.Fatalf("expected reconnect recovery to succeed, got %v", err)
	}
	if _, left := recovered.claims["pk_c"]; left {
		t.Fatalf("recovered store still has claim: %v", recovered.claims)
	}
}

func TestMultiSourceMergeDedupeSybilAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	fsAddr, _, _ := testMinerKey(t, "ms-firstset")
	fmAddr, _, _ := testMinerKey(t, "ms-flopmesh")
	dirAddr, _, _ := testMinerKey(t, "ms-dir")
	sybAddr, _, _ := testMinerKey(t, "ms-sybil")
	organicOpAddr, _, _ := testMinerKey(t, "ms-organic-op")

	var (
		uaMu       sync.Mutex
		gotUA      string
		failFS     atomic.Bool
		failDir    atomic.Bool
		failNetMap atomic.Bool
	)
	curTime := now

	fsBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners: []SnapshotMiner{
			validSnapshotMiner(fsAddr, "https://198-51-100-10.sslip.io"),
			validSnapshotMiner(sybAddr, "https://198-51-100-11.sslip.io"),
			validSnapshotMiner(organicOpAddr, "https://198-51-100-12.sslip.io"),
		},
	})
	dirBody, _ := json.Marshal(DirectorySnapshot{
		UpdatedAt: now.Format(time.RFC3339),
		Count:     2,
		Miners: []DirectoryMiner{
			{Name: "dup-fs", Operator: "op-a", Miner: fsAddr, Endpoint: "https://dup.example.com", Model: "qwen/qwen3-14b", MinEscrowFlop: 4.0},
			{Name: "dir-only", Operator: "op-b", Miner: dirAddr, Endpoint: "https://dir.example.com", Model: "qwen/qwen3-14b", MinEscrowFlop: 3.5},
		},
	})
	meshBody, _ := json.Marshal(FlopMeshMinersSnapshot{
		UpdatedAt:  now.Format(time.RFC3339),
		ReadyCount: 2,
		Data: []FlopMeshMinerItem{
			{Name: "fm-only", Operator: "flopmesh", Miner: fmAddr, Endpoint: "https://m01.flopmesh.com", Model: "qwen/qwen3-14b", Ready: true, CapGflops: 150000, MinEscrowFlop: 4.0, SignedOffer: true},
			{Name: "fs-dup-mesh", Operator: "flopmesh", Miner: fsAddr, Endpoint: "https://m02.flopmesh.com", Model: "qwen/qwen3-14b", Ready: true, CapGflops: 150000, MinEscrowFlop: 4.0},
		},
	})
	primaryCID := "RING_4_Sleeper_Faucet_Self_Target"
	netMapBody, _ := json.Marshal(FlopMeshNetworkMap{
		OK:        true,
		UpdatedAt: now.Format(time.RFC3339),
		ExcludedSybilOperators: []NetworkMapExcludedOperator{
			{Operator: "op-a", IsNamedOperator: true, IsSybil: true, SampleSS58: sybAddr, SybilPctOfFleet: 100},
		},
		Operators: []NetworkMapOperator{
			{
				Operator:        "MostlyOrganicOp",
				PrimarySybilCid: &primaryCID,
				VOrganic:        37480,
				VSybilExcluded:  81,
				Miners: []NetworkMapMiner{
					{Miner: organicOpAddr, VOrganic: 4972, VSybilExcluded: 26},
				},
			},
		},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uaMu.Lock()
		gotUA = r.Header.Get("User-Agent")
		uaMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/firstset":
			if failFS.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write(fsBody)
		case "/dir":
			if failDir.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write(dirBody)
		case "/mesh":
			_, _ = w.Write(meshBody)
		case "/netmap":
			if failNetMap.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(netMapBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Cold-start failure on configured network-map pauses passive point awards while keeping
	// the display leaderboard available (no permanent 503 outage).
	failNetMap.Store(true)
	coldSvc := NewService(Config{
		CatalogURL:            srv.URL + "/firstset",
		DirectoryURL:          srv.URL + "/dir",
		FlopMeshMinersURL:     srv.URL + "/mesh",
		FlopMeshNetworkMapURL: srv.URL + "/netmap",
		HTTPClient:            srv.Client(),
		Store:                 NewMemoryStore(),
		Now:                   func() time.Time { return curTime },
	})
	coldSvc.skipURLValidationForTest = true
	if err := coldSvc.Refresh(context.Background()); err != nil {
		t.Fatalf("expected cold-start Refresh to stay display-available while pausing accrual, got err: %v", err)
	}
	if got := len(coldSvc.store.(*MemoryStore).ledger); got != 0 {
		t.Fatalf("expected 0 passive ledger awards while Sybil feed unavailable, got %d", got)
	}
	failNetMap.Store(false)

	// Reject ok=false or empty network-map payloads.
	if err := validateNetworkMapPayload(FlopMeshNetworkMap{OK: false}); err == nil {
		t.Fatal("expected ok=false network-map to be rejected")
	}
	if err := validateNetworkMapPayload(FlopMeshNetworkMap{OK: true}); err == nil {
		t.Fatal("expected empty ok=true network-map to be rejected")
	}

	svc := NewService(Config{
		CatalogURL:            srv.URL + "/firstset",
		DirectoryURL:          srv.URL + "/dir",
		FlopMeshMinersURL:     srv.URL + "/mesh",
		FlopMeshNetworkMapURL: srv.URL + "/netmap",
		MaxFallbackAge:        2 * time.Hour,
		MaxSybilFallbackAge:   1 * time.Hour,
		HTTPClient:            srv.Client(),
		Store:                 NewMemoryStore(),
		Now:                   func() time.Time { return curTime },
	})
	svc.skipURLValidationForTest = true

	// Seed a v1 passive ledger entry for today to prove v2 policy does not double-award same-day points.
	_, fsPub, _ := testMinerKey(t, "ms-firstset")
	fsPubHex := ss58.CanonicalPubkeyHex(fsPub)
	svc.store.(*MemoryStore).AppendLedgerEntryForTest(LedgerEntry{
		PubkeyHex:      fsPubHex,
		EpochDay:       time.Date(curTime.Year(), curTime.Month(), curTime.Day(), 0, 0, 0, 0, time.UTC),
		Track:          TrackPassivePioneer,
		PointsMicro:    2 * PointsMicroPerPoint,
		IdempotencyKey: "passive:2026-12-26:" + fsPubHex,
		Status:         StatusUnclaimed,
		PolicyVersion:  StrictPolicyVersion,
	})

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("multi-source Refresh: %v", err)
	}
	// Flip scoring policy mid-day from v2 back to strict v1 -> must not duplicate or overwrite same-day row.
	strict := StrictScoringPolicy()
	svc.cfg.ScoringPolicy = &strict
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("mid-day strict Refresh: %v", err)
	}
	defPol := DefaultScoringPolicy()
	svc.cfg.ScoringPolicy = &defPol
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("restore v2 Refresh: %v", err)
	}
	if got := svc.store.(*MemoryStore).ledger; len(got) > 0 {
		var fsCount int
		var fsEntry LedgerEntry
		for _, e := range got {
			if e.PubkeyHex == fsPubHex && e.Track == TrackPassivePioneer {
				fsCount++
				fsEntry = e
			}
		}
		if fsCount != 1 || fsEntry.PointsMicro != 2*PointsMicroPerPoint || fsEntry.PolicyVersion != StrictPolicyVersion {
			t.Fatalf("expected existing v1 same-day row untouched after v2+strict flip (count=1, 2 pts, %s), got count=%d entry=%+v", StrictPolicyVersion, fsCount, fsEntry)
		}
	}
	uaMu.Lock()
	seenUA := gotUA
	uaMu.Unlock()
	if seenUA != CoordinatorUserAgent {
		t.Fatalf("User-Agent = %q, want %q", seenUA, CoordinatorUserAgent)
	}
	lb, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// Total indexed: fsAddr + sybAddr + organicOpAddr + fmAddr + dirAddr = 5 (deduped)
	// fsAddr carries self-claimed operator "op-a" matching excludedSybilOperators[].Operator,
	// so verifying EligibleCount==3 proves exclusion matches strictly on pubkey, never operator name.
	if lb.TotalIndexed != 5 {
		t.Fatalf("TotalIndexed = %d, want 5", lb.TotalIndexed)
	}
	if lb.SybilFiltered != 1 {
		t.Fatalf("SybilFiltered = %d, want 1", lb.SybilFiltered)
	}
	// Eligible: fsAddr + organicOpAddr + fmAddr = 3 (sybAddr excluded, dir-only lacks verified telemetry)
	if lb.EligibleCount != 3 || len(lb.Miners) != 3 {
		t.Fatalf("EligibleCount=%d len=%d, want 3", lb.EligibleCount, len(lb.Miners))
	}
	if len(lb.Sources) != 4 {
		t.Fatalf("Sources len=%d, want 4", len(lb.Sources))
	}
	var sawExternalUnverified bool
	for _, m := range lb.Miners {
		if m.SS58Address == fmAddr {
			sawExternalUnverified = m.ExternalUnverified
		}
	}
	if !sawExternalUnverified {
		t.Fatal("expected FLOPMesh-only miner row to carry external_unverified=true")
	}
	// Verify Sybil-flagged miner gets explicit 1.0 (not 0.0, not 2.0) uncorroborated routing weight.
	var sawSybWeight bool
	for _, w := range svc.RoutingWeights().Weights {
		if w.SS58Address == sybAddr {
			if w.Weight != 1.0 || w.Excluded || w.Reason != "external_sybil_uncorroborated" {
				t.Fatalf("unexpected Sybil routing weight entry: %+v", w)
			}
			sawSybWeight = true
		}
	}
	if !sawSybWeight {
		t.Fatal("expected explicit routing weight entry for Sybil-flagged miner")
	}

	// Second refresh within MaxFallbackAge (and MaxSybilFallbackAge=1h) with directory returning 502
	// and network-map returning 503 -> both reuse non-expired fallback snapshots and keep sybAddr excluded.
	failDir.Store(true)
	failNetMap.Store(true)
	curTime = curTime.Add(30 * time.Minute)
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("fallback Refresh failed: %v", err)
	}
	lb2, _ := svc.Snapshot()
	if lb2.TotalIndexed != 5 || lb2.SybilFiltered != 1 {
		t.Fatalf("expected fallback to keep TotalIndexed=5 SybilFiltered=1, got %d/%d", lb2.TotalIndexed, lb2.SybilFiltered)
	}
	var sawDirFallback, sawNetFallback bool
	for _, s := range lb2.Sources {
		if s.Name == "directory" && !s.OK && s.Fallback && s.Count == 2 {
			sawDirFallback = true
		}
		if s.Name == "flopmesh_network_map" && !s.OK && s.Fallback && s.Count == 1 {
			sawNetFallback = true
		}
	}
	if !sawDirFallback || !sawNetFallback {
		t.Fatalf("expected directory and network-map fallback coverage metadata, got %+v", lb2.Sources)
	}

	// Third refresh past MaxSybilFallbackAge (1h) pauses accrual and retains prior Sybil
	// exclusions without freezing the display leaderboard.
	curTime = curTime.Add(45 * time.Minute)
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("expected Refresh past MaxSybilFallbackAge to stay display-available, got err: %v", err)
	}
	lbExpiredNet, _ := svc.Snapshot()
	if lbExpiredNet.SybilFiltered != 1 {
		t.Fatalf("expected prior Sybil exclusion to be retained during outage, got SybilFiltered=%d", lbExpiredNet.SybilFiltered)
	}
	var sawNetExpired bool
	for _, s := range lbExpiredNet.Sources {
		if s.Name == "flopmesh_network_map" && !s.OK && !s.Fallback && s.Error == "fallback_expired" {
			sawNetExpired = true
		}
	}
	if !sawNetExpired {
		t.Fatalf("expected flopmesh_network_map fallback_expired status, got %+v", lbExpiredNet.Sources)
	}
	// Restore network-map; refresh past MaxFallbackAge (2h) drops expired directory fallback and reports fallback_expired.
	failNetMap.Store(false)
	curTime = curTime.Add(2 * time.Hour)
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("expired fallback Refresh failed: %v", err)
	}
	// Restored v2 Refresh succeeds after Firstset recovers; expired directory fallback drops dir-only miner.
	lb3, _ := svc.Snapshot()
	if lb3.TotalIndexed != 4 {
		t.Fatalf("expected expired directory fallback to drop dir-only miner (TotalIndexed=4), got %d", lb3.TotalIndexed)
	}
	var sawExpired bool
	for _, s := range lb3.Sources {
		if s.Name == "directory" && !s.OK && !s.Fallback && s.Error == "fallback_expired" {
			sawExpired = true
		}
	}
	if !sawExpired {
		t.Fatalf("expected directory fallback_expired status, got %+v", lb3.Sources)
	}

	// Primary Firstset failure with expired fallback must fail Refresh and preserve prior cache.
	failFS.Store(true)
	curTime = curTime.Add(3 * time.Hour)
	if err := svc.Refresh(context.Background()); err == nil {
		t.Fatal("expected Refresh to fail when primary Firstset feed expires while secondary feeds succeed")
	}
	lbAfterFS, _ := svc.Snapshot()
	if lbAfterFS.TotalIndexed != 4 {
		t.Fatalf("expected prior cached snapshot (TotalIndexed=4) to be preserved on Firstset expiry, got %d", lbAfterFS.TotalIndexed)
	}
	failFS.Store(false)
}
