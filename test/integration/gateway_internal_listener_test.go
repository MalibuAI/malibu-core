package integration

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// The coordinator requires auth.gateway_payout_token on the seller-ledger and
// payout-account routes (no rollout flag), the gateway sends it as
// coordinator.payout_token, and the internal listener serves the gateway
// /internal/* routes of both public listeners and nothing else.
func TestGatewayPayoutTokenAndInternalListener_SeededDB(t *testing.T) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	payoutToken := hex.EncodeToString(raw)
	internalPort := freeLoopbackPort(t)
	s := newScenario(t, scenarioOpts{
		seedAccount: true,
		coordinatorConfig: func(_ *scenario, cfg map[string]any) {
			cfg["listen"].(map[string]any)["internal_port"] = internalPort
			cfg["auth"].(map[string]any)["gateway_payout_token"] = payoutToken
		},
		gatewayConfig: func(_ *scenario, cfg map[string]any) {
			cfg["coordinator"].(map[string]any)["payout_token"] = payoutToken
		},
	})
	defer s.shutdown()
	internalURL := fmt.Sprintf("http://127.0.0.1:%d", internalPort)

	// Through the gateway: the payout-account proxy sends the payout token.
	status, _, body := s.jsonRequest(http.MethodGet, "/v1/payout/summary", map[string]string{"Authorization": "Bearer " + s.apiKey}, "")
	var summary map[string]any
	if status != http.StatusOK || json.Unmarshal(body, &summary) != nil {
		t.Fatalf("gateway /v1/payout/summary status=%d body=%s", status, body)
	}

	call := func(method, base, path, token, payload string, headers map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	sellerSummary := `{"seller_account_id":"acct-internal-listener"}`
	accountHdr := map[string]string{"X-MacProvider-Affiliate-Account-ID": "acct-internal-listener"}
	for _, base := range []string{internalURL, s.coordProvURL, s.coordBuyerURL} {
		if st, b := call(http.MethodPost, base, "/internal/seller-ledger/summary", s.serviceToken, sellerSummary, nil); st != http.StatusUnauthorized {
			t.Fatalf("%s seller-ledger summary with the general token: %d %s", base, st, b)
		}
		if st, b := call(http.MethodPost, base, "/internal/seller-ledger/summary", payoutToken, sellerSummary, nil); st != http.StatusOK {
			t.Fatalf("%s seller-ledger summary with the payout token: %d %s", base, st, b)
		}
	}
	for _, base := range []string{internalURL, s.coordBuyerURL} {
		if st, b := call(http.MethodGet, base, "/internal/payout-account/summary", s.serviceToken, "", accountHdr); st != http.StatusUnauthorized {
			t.Fatalf("%s payout-account summary with the general token: %d %s", base, st, b)
		}
		if st, b := call(http.MethodGet, base, "/internal/payout-account/summary", payoutToken, "", accountHdr); st != http.StatusOK {
			t.Fatalf("%s payout-account summary with the payout token: %d %s", base, st, b)
		}
	}
	// The payout token opens nothing else.
	if st, b := call(http.MethodGet, internalURL, "/internal/routing", payoutToken, "", nil); st != http.StatusUnauthorized {
		t.Fatalf("internal /internal/routing with the payout token: %d %s", st, b)
	}
	// Provider-mux and buyer-chain routes both answer on the internal listener.
	if st, b := call(http.MethodGet, internalURL, "/internal/routing", s.serviceToken, "", nil); st != http.StatusOK {
		t.Fatalf("internal /internal/routing: %d %s", st, b)
	}
	if st, b := call(http.MethodGet, internalURL, "/internal/affiliate/me", s.serviceToken, "", accountHdr); st == http.StatusNotFound || st == http.StatusUnauthorized {
		t.Fatalf("internal /internal/affiliate/me: %d %s", st, b)
	}
	// Nothing outside /internal/*.
	for _, p := range []string{"/healthz", "/v1/models", "/internal/mdm/checkin-webhook", "/internal/prepaid/balance%2F..%2F..%2F..%2Fhealthz"} {
		if st, b := call(http.MethodGet, internalURL, p, s.serviceToken, "", nil); st != http.StatusNotFound {
			t.Fatalf("internal %s: %d %s", p, st, b)
		}
	}
}
