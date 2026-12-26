package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func writeSignedPolicyFixture(t *testing.T, dir string, raw []byte, keyID string, priv ed25519.PrivateKey) (string, string) {
	t.Helper()
	policyPath := filepath.Join(dir, "gateway-policy.json")
	sigPath := filepath.Join(dir, "gateway-policy.json.sig")
	if err := os.WriteFile(policyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	msg := append([]byte(buyer.GatewayPolicySignatureDomain), raw...)
	sigBytes, err := json.Marshal(map[string]string{
		"key_id":           keyID,
		"signature_base64": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigPath, sigBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return policyPath, sigPath
}

func TestGatewayPolicySIGHUPReload(t *testing.T) {
	seed := bytes.Repeat([]byte{9}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	keyID := "policy-ops-1"
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	seed2 := bytes.Repeat([]byte{10}, ed25519.SeedSize)
	priv2 := ed25519.NewKeyFromSeed(seed2)
	pub2 := priv2.Public().(ed25519.PublicKey)
	keyID2 := "ops-key-2"
	pubB64_2 := base64.StdEncoding.EncodeToString(pub2)

	dir := t.TempDir()
	nowRFC := time.Now().UTC().Format(time.RFC3339)
	v1Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":1,"generated_at":%q,"limits":{"max_tokens_per_request":16384}}`, nowRFC))
	pPath, sPath := writeSignedPolicyFixture(t, dir, v1Raw, keyID, priv)

	bootSnap, err := buyer.LoadAndVerifyGatewayPolicy(pPath, sPath, map[string]ed25519.PublicKey{keyID: pub}, nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	h := newPricingReloadHarness(t, hRewardsDefault())
	h.startup.GatewayPolicy = config.GatewayPolicyConfig{
		Path:          pPath,
		SignaturePath: sPath,
		SigningPublicKeys: map[string]string{
			keyID:  pubB64,
			keyID2: pubB64_2,
		},
	}
	h.buyer.SetGatewayPolicy(bootSnap)
	baseline, err := sighupReloadBaseline(writeReloadConfig(t, h.startup), "", mustConfigDigests(t, writeReloadConfig(t, h.startup)))
	if err != nil {
		t.Fatal(err)
	}
	reloadStartupOnlyBaseline.Store(&baseline)
	t.Cleanup(func() { reloadStartupOnlyBaseline.Store(nil) })

	// 1. Valid version 2 swaps onto buyerServer cleanly on SIGHUP (including dynamic model IDs).
	v2Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":%q,"limits":{"max_tokens_per_request":24576},"public_model_ids":{"nova-frontier-1":"vendor/nova-frontier-1-preview"},"demand_model_ids":["vendor/nova-frontier-1-preview"]}`, nowRFC))
	writeSignedPolicyFixture(t, dir, v2Raw, keyID, priv)
	var logs bytes.Buffer
	reloadCoordinatorConfig(writeReloadConfig(t, h.startup), "", h.startup.Tier2, zerolog.New(&logs), h.ws, h.buyer, nil, nil, nil, h.store)
	cur := h.buyer.CurrentGatewayPolicy()
	if cur == nil || cur.Version != 2 {
		t.Fatalf("after SIGHUP version = %+v, want 2 (logs: %s)", cur, logs.String())
	}

	// 1b. Same-version policy re-signed with a rotated key updates KeyID and SignatureBase64 on SIGHUP.
	prevSig := cur.SignatureBase64
	writeSignedPolicyFixture(t, dir, v2Raw, keyID2, priv2)
	logs.Reset()
	reloadCoordinatorConfig(writeReloadConfig(t, h.startup), "", h.startup.Tier2, zerolog.New(&logs), h.ws, h.buyer, nil, nil, nil, h.store)
	curResigned := h.buyer.CurrentGatewayPolicy()
	if curResigned == nil || curResigned.Version != 2 || curResigned.KeyID != keyID2 || curResigned.SignatureBase64 == prevSig {
		t.Fatalf("expected same-version re-sign update to %s, got %+v (logs: %s)", keyID2, curResigned, logs.String())
	}

	// 2. Rollback to version 1 is rejected and retains version 2.
	writeSignedPolicyFixture(t, dir, v1Raw, keyID, priv)
	logs.Reset()
	reloadCoordinatorConfig(writeReloadConfig(t, h.startup), "", h.startup.Tier2, zerolog.New(&logs), h.ws, h.buyer, nil, nil, nil, h.store)
	if !strings.Contains(logs.String(), "gateway_policy") || h.buyer.CurrentGatewayPolicy().Version != 2 {
		t.Fatalf("expected rollback rejection keeping v2, got v=%+v logs=%s", h.buyer.CurrentGatewayPolicy(), logs.String())
	}

	// 3. Clearing gateway_policy.path on reload logs warning and retains v2.
	cleared := h.startup
	cleared.GatewayPolicy = config.GatewayPolicyConfig{}
	logs.Reset()
	reloadCoordinatorConfig(writeReloadConfig(t, cleared), "", h.startup.Tier2, zerolog.New(&logs), h.ws, h.buyer, nil, nil, nil, h.store)
	if h.buyer.CurrentGatewayPolicy().Version != 2 || !strings.Contains(logs.String(), "keeping live snapshot") {
		t.Fatalf("expected live v2 retained when path cleared, got v=%+v logs=%s", h.buyer.CurrentGatewayPolicy(), logs.String())
	}
}

func hRewardsDefault() config.RewardsConfig {
	return config.Default().Rewards
}

func mustConfigDigests(t *testing.T, configPath string) config.SourceDigests {
	t.Helper()
	_, digests, err := config.LoadWithOverlayDigests(configPath, "")
	if err != nil {
		t.Fatal(err)
	}
	return digests
}

func TestGatewayPolicyBackgroundPollerReloadAndFailClosed(t *testing.T) {
	seed := bytes.Repeat([]byte{17}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	keyID := "policy-ops-1"
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	dir := t.TempDir()
	nowRFC := time.Now().UTC().Format(time.RFC3339)
	v1Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":1,"generated_at":%q}`, nowRFC))
	pPath, sPath := writeSignedPolicyFixture(t, dir, v1Raw, keyID, priv)

	h := newPricingReloadHarness(t, hRewardsDefault())
	bootID, err := h.store.InsertConfigSnapshot(context.Background(), hRewardsDefault(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	buyerServer := buyer.NewServer(pool.NewRegistry(nil), zerolog.Nop(), time.Unix(1716768000, 0), buyer.WithBilling(h.store, hRewardsDefault()))
	buyerServer.PublishEconomics(hRewardsDefault(), bootID, h.startup.Stats.Rollup.UsdPerMillionCredits, nil)
	cfg := config.GatewayPolicyConfig{
		Path:                pPath,
		SignaturePath:       sPath,
		PollIntervalSeconds: 5,
		SigningPublicKeys:   map[string]string{keyID: pubB64},
	}
	var cfgPtr atomic.Pointer[config.GatewayPolicyConfig]
	cfgPtr.Store(&cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Verify reloadGatewayPolicyOnBuyerServer fails closed across bad sig, rollback, and invalid rate card.
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if buyerServer.CurrentGatewayPolicy() == nil || buyerServer.CurrentGatewayPolicy().Version != 1 {
		t.Fatalf("expected v1 loaded, got %+v", buyerServer.CurrentGatewayPolicy())
	}

	// Valid v2 with dynamic routed_rate_card and relay_routes.
	prevSnapID := buyerServer.AppliedEconomics().BillingSnapshotID
	v2Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":%q,"routed_rate_card":{"vendor/nova-2":{"prompt_credits_per_mtok":10000,"prompt_cache_hit_credits_per_mtok":2000,"completion_credits_per_mtok":40000}},"relay_routes":[{"id":"vendor/nova-2","upstream_id":"vendor/nova-2","relay_path":"/_relay/or","max_output_tokens":8192,"context_window":65536}]}`, nowRFC))
	writeSignedPolicyFixture(t, dir, v2Raw, keyID, priv)
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if cur := buyerServer.CurrentGatewayPolicy(); cur == nil || cur.Version != 2 || len(cur.RoutedRateCard) != 1 {
		t.Fatalf("expected v2 with routed_rate_card, got %+v", cur)
	}
	v2SnapID := buyerServer.AppliedEconomics().BillingSnapshotID
	if v2SnapID <= prevSnapID {
		t.Fatalf("expected BillingSnapshotID to advance past %d after dynamic routed_rate_card update, got %d", prevSnapID, v2SnapID)
	}

	// Bad signature leaves v2 intact.
	if err := os.WriteFile(sPath, []byte(`{"key_id":"policy-ops-1","signature_base64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if buyerServer.CurrentGatewayPolicy().Version != 2 {
		t.Fatalf("bad signature overwrote active policy: %+v", buyerServer.CurrentGatewayPolicy())
	}

	// Rollback leaves v2 intact.
	writeSignedPolicyFixture(t, dir, v1Raw, keyID, priv)
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if buyerServer.CurrentGatewayPolicy().Version != 2 {
		t.Fatalf("rollback overwrote active policy: %+v", buyerServer.CurrentGatewayPolicy())
	}

	// Invalid rate card (cache > prompt) leaves v2 intact.
	badRateRaw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":%q,"routed_rate_card":{"vendor/nova-2":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":20,"completion_credits_per_mtok":40}}}`, nowRFC))
	writeSignedPolicyFixture(t, dir, badRateRaw, keyID, priv)
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if buyerServer.CurrentGatewayPolicy().Version != 2 {
		t.Fatalf("invalid rate card overwrote active policy: %+v", buyerServer.CurrentGatewayPolicy())
	}

	// Stale generation check rejects poller commit after SIGHUP config rotation.
	v3Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":%q}`, nowRFC))
	writeSignedPolicyFixture(t, dir, v3Raw, keyID, priv)
	oldGen := activeGatewayPolicyGen.Add(1)
	activeGatewayPolicyGen.Add(1)
	reloadGatewayPolicyOnBuyerServer(cfg, oldGen, buyerServer, logger)
	if buyerServer.CurrentGatewayPolicy().Version != 2 {
		t.Fatalf("stale generation committed v3: %+v", buyerServer.CurrentGatewayPolicy())
	}

	// Removing dynamic routed_rate_card in v4 also persists a new BillingSnapshotID.
	v4Raw := []byte(fmt.Sprintf(`{"schema_version":"macprovider.gateway-policy.v1","version":4,"generated_at":%q}`, nowRFC))
	writeSignedPolicyFixture(t, dir, v4Raw, keyID, priv)
	reloadGatewayPolicyOnBuyerServer(cfg, 0, buyerServer, logger)
	if cur := buyerServer.CurrentGatewayPolicy(); cur == nil || cur.Version != 4 || len(cur.RoutedRateCard) != 0 {
		t.Fatalf("expected v4 with empty routed_rate_card, got %+v", cur)
	}
	if v4SnapID := buyerServer.AppliedEconomics().BillingSnapshotID; v4SnapID <= v2SnapID {
		t.Fatalf("expected BillingSnapshotID to advance past %d after removing dynamic routed_rate_card, got %d", v2SnapID, v4SnapID)
	}

	// Start/stop smoke check for startGatewayPolicyPoller.
	startGatewayPolicyPoller(ctx, &cfgPtr, buyerServer, logger)
	cancel()
}
