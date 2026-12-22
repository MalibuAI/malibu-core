package billing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// The Gateway LedgerClient decodes testdata/seller-ledger-wire.json; this
// test pins that the Coordinator marshals exactly those bodies, so a
// renamed, retyped or dropped field fails here (SPEC-056 R007/R009).
func TestSellerLedgerWireMatchesSharedFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "seller-ledger-wire.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx map[string]any
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	next, lvl := "2026-12-18T00:00:00Z", SellerLevelNew
	cases := map[string]any{
		"summary": SellerEarningsSummary{SellerAccountID: "acct_x", HoldWindowHours: 72, Track: SellerTrackOpen, TrustLevel: &lvl, Frozen: true,
			FrozenReason: "operator note", NextMatureAtUTC: &next, VoidedCredits: 5, RecentEarnings: []SellerEarning{}},
		"config": SellerLedgerPublicConfig{HoldHours: config.SellerLevelValues{New: 72, Established: 24},
			PayoutCap24hCredits: config.SellerLevelValues{New: 25_000_000, Established: 150_000_000, Trusted: 500_000_000}},
		"accounts": map[string]any{"accounts": []SellerAccountSnapshot{
			{SellerAccountID: "acct_p", Track: SellerTrackPartner},
			{SellerAccountID: "acct_o", Track: SellerTrackOpen, TrustLevel: &lvl, Frozen: true},
		}},
	}
	for name, v := range cases {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, fx[name]) {
			t.Fatalf("%s wire drifted from testdata/seller-ledger-wire.json:\n got  %s", name, b)
		}
	}
}
