package buyer

import (
	"encoding/base64"
	"net"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-ehbp"
)

// A trusted-pool provider never routes EHBP (ResolveEHBPProviderExcluding), so
// its key must not make the public model capability advertise ehbp.
func TestEHBPCapabilityIgnoresTrustedPoolProviders(t *testing.T) {
	base := pool.Provider{ModelID: "m", EHBPKeyID: "k", EHBPKeyConfig: []byte{1}, InferencePath: pool.InferencePathWSTunneled}
	if caps := mergeModelCapabilities(nil, base, false); caps == nil || !caps.EHBP {
		t.Fatalf("public WS-tunneled EHBP provider must advertise ehbp: %+v", caps)
	}
	nonWS := base
	nonWS.InferencePath = ""
	if caps := mergeModelCapabilities(nil, nonWS, false); caps != nil && caps.EHBP {
		t.Fatalf("non-WS-tunneled provider must not advertise ehbp: %+v", caps)
	}
	pooled := base
	pooled.ModelAdmissionPoolID = "pool-1"
	if caps := mergeModelCapabilities(nil, pooled, false); caps != nil && caps.EHBP {
		t.Fatalf("trusted-pool provider must not advertise ehbp: %+v", caps)
	}
}

// Key discovery must not hand out a key that dispatch can never route
// (dispatch requires a WS-tunneled provider).
func TestEHBPListingDiscoveryRequiresWSTunnel(t *testing.T) {
	reg := pool.NewRegistry(nil)
	clock := time.Now()
	serverID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	registerEHBPProvider(t, reg, clock, "prov-ws", "a-ws", "other-model", serverID)

	httpID, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	p := pool.Provider{
		ProviderID: "prov-http", AssignedID: "a-http", Hostname: "ehbp-host.local",
		ModelID: "http-model", ModelParamsB: 7, RAMGB: 16, MaxContextTokens: 4096, MaxConcurrency: 2,
		SlotsFree: 0, SlotsTotal: 2, Tier: pool.TierPinned, State: pool.StateReady,
		InferencePath: pool.InferencePathHTTPForwarding, SupportedModels: []string{"http-model"},
	}
	reg.RegisterAt(&p, c1, clock)
	cfg, _ := httpID.MarshalConfig()
	if ok, err := reg.SetEHBPKey("prov-http", "a-http", base64.StdEncoding.EncodeToString(cfg), ""); err != nil || !ok {
		t.Fatalf("SetEHBPKey: ok=%v err=%v", ok, err)
	}
	if got, ok := reg.ResolveListingEHBPProvider("http-model"); ok {
		t.Fatalf("discovery returned unroutable non-tunneled provider %q", got.ProviderID)
	}
	if _, ok := reg.ResolveListingEHBPProvider("other-model"); !ok {
		t.Fatalf("discovery must still find the WS-tunneled provider")
	}
}
