package flopbridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticSS58(t *testing.T, prefix uint16, seed byte) (string, [32]byte) {
	t.Helper()
	var pub [32]byte
	for i := range pub {
		pub[i] = seed + byte(i)
	}
	addr, err := EncodeSS58(prefix, pub)
	if err != nil {
		t.Fatalf("EncodeSS58(%d): %v", prefix, err)
	}
	return addr, pub
}

func TestSS58RoundTripCrossPrefixAndTamperDetection(t *testing.T) {
	for _, prefix := range []uint16{0, 42, 137, 2500} {
		addr, pub := syntheticSS58(t, prefix, 17)
		gotPrefix, gotPub, err := DecodeSS58(addr)
		if err != nil {
			t.Fatalf("DecodeSS58(prefix=%d, %q): %v", prefix, addr, err)
		}
		if gotPrefix != prefix || gotPub != pub {
			t.Fatalf("prefix=%d got=(%d,%x) want=(%d,%x)", prefix, gotPrefix, gotPub, prefix, pub)
		}
	}

	addr0, pub0 := syntheticSS58(t, 0, 99)
	addr42, pub42 := syntheticSS58(t, 42, 99)
	if addr0 == addr42 {
		t.Fatalf("expected distinct encodings for prefix 0 and 42")
	}
	if pub0 != pub42 {
		t.Fatalf("expected identical pubkey across prefixes")
	}

	tampered := addr42[:len(addr42)-1]
	if addr42[len(addr42)-1] == '1' {
		tampered += "2"
	} else {
		tampered += "1"
	}
	if _, _, err := DecodeSS58(tampered); err == nil {
		t.Fatalf("expected tampered SS58 checksum failure")
	}
}

func TestValidateEndpointAndWSURLSecurity(t *testing.T) {
	if got, err := ValidateEndpointURL("https://miner.example.invalid/", false); err != nil || got != "https://miner.example.invalid" {
		t.Fatalf("valid https URL failed: got=%q err=%v", got, err)
	}
	bad := []string{
		"http://miner.example.invalid",
		"https://user:pass@miner.example.invalid",
		"https://miner.example.invalid?foo=bar",
		"https://10.0.0.5",
		"https://192.168.1.20",
		"https://100.64.0.10",
		"https://127.0.0.1:8080",
		"file:///etc/passwd",
	}
	for _, raw := range bad {
		if _, err := ValidateEndpointURL(raw, false); err == nil {
			t.Errorf("ValidateEndpointURL(%q, false) should fail", raw)
		}
	}
	if got, err := ValidateEndpointURL("http://127.0.0.1:8799/", true); err != nil || got != "http://127.0.0.1:8799" {
		t.Fatalf("expected loopback allowed when flag enabled: got=%q err=%v", got, err)
	}
	if _, err := ValidateWSURL("ws://rpc.example.invalid", false); err == nil {
		t.Fatalf("expected insecure ws:// RPC rejection")
	}
	if got, err := ValidateWSURL("wss://testnet.flop.network/", false); err != nil || got != "wss://testnet.flop.network" {
		t.Fatalf("expected wss:// accepted, got=%q err=%v", got, err)
	}
}

func TestLoadConfigResolveEnvAndExcludedPubkeys(t *testing.T) {
	excl0, exclPub := syntheticSS58(t, 0, 55)
	excl42, _ := syntheticSS58(t, 42, 55)
	staticAddr, _ := syntheticSS58(t, 42, 77)

	dir := t.TempDir()
	exclFile := filepath.Join(dir, "excluded.txt")
	if err := os.WriteFile(exclFile, []byte("# comment\n"+excl0+"\n\n"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_FLOP_BRIDGE_KEY", "bridge-secret-token")
	t.Setenv("TEST_FLOP_WALLET_URI", "//TestDevKeyOnly")

	cfgYAML := `
listen: 127.0.0.1:8791
api_key: env:TEST_FLOP_BRIDGE_KEY
network: testnet
rpc_url: wss://testnet.flop.network
wallet:
  uri: env:TEST_FLOP_WALLET_URI
excluded_miners:
  - ` + excl42 + `
excluded_miners_file: ` + exclFile + `
static_miners:
  - miner: ` + staticAddr + `
    endpoint: https://fallback-miner.example.invalid
    models:
      - qwen/qwen3-14b
session:
  via: auto
  escrow_flop: 5
  max_escrow_flop: 10
  balance_floor_flop: 50
  max_fee_multiplier: 1.5
  max_tokens: 2048
`
	cfgPath := filepath.Join(dir, "flop-bridge.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.APIKey != "bridge-secret-token" || cfg.Wallet.URI != "//TestDevKeyOnly" {
		t.Fatalf("env values were not resolved cleanly")
	}
	if cfg.Catalog.PickURL != DefaultCatalogPickURL {
		t.Fatalf("Catalog.PickURL=%q want %q", cfg.Catalog.PickURL, DefaultCatalogPickURL)
	}

	// Explicit empty pick_url disables Firstset /v1/pick without ApplyDefaults overwriting it.
	optOutPath := filepath.Join(dir, "optout.yaml")
	if err := os.WriteFile(optOutPath, []byte(cfgYAML+"\ncatalog:\n  pick_url: \"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	optOutCfg, err := LoadConfig(optOutPath)
	if err != nil {
		t.Fatalf("LoadConfig opt-out failed: %v", err)
	}
	if optOutCfg.Catalog.PickURL != "" {
		t.Fatalf("expected empty Catalog.PickURL on explicit opt-out, got %q", optOutCfg.Catalog.PickURL)
	}

	// Invalid catalog.pick_url must fail validation.
	badPickCfg := cfg
	badPickCfg.Catalog.PickURL = "http://flop-catalog.example.invalid/v1/pick"
	if err := badPickCfg.Validate(); err == nil || !strings.Contains(err.Error(), "catalog.pick_url") {
		t.Fatalf("expected catalog.pick_url validation error, got %v", err)
	}
	pubs, err := cfg.ExcludedPubkeys()
	if err != nil {
		t.Fatalf("ExcludedPubkeys failed: %v", err)
	}
	if _, ok := pubs[exclPub]; !ok {
		t.Fatalf("expected excluded pubkey to match across SS58 prefixes")
	}
	m, ok := cfg.ResolveModel("Qwen/Qwen3-14B")
	if !ok || m.UpstreamID != "qwen/qwen3-14b" {
		t.Fatalf("ResolveModel Qwen/Qwen3-14B got (%+v, %v)", m, ok)
	}
	mFP8, ok := cfg.ResolveModel("qwen3-32b-fp8")
	if !ok || mFP8.UpstreamID != "qwen/qwen3-32b-fp8" {
		t.Fatalf("ResolveModel qwen3-32b-fp8 got (%+v, %v)", mFP8, ok)
	}

	// Reject unknown fields cleanly.
	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte(cfgYAML+"\nunknown_field: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badPath); err == nil || !strings.Contains(err.Error(), "unknown_field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}

	// Verify FLOPMesh defaults and PoolConfig defaults when omitted (backwards compatibility).
	if !cfg.FlopMesh.IsEnabled() || cfg.FlopMesh.MinersURL != DefaultFlopMeshMinersURL || cfg.FlopMesh.NetworkMapURL != DefaultFlopMeshNetworkMapURL {
		t.Fatalf("unexpected default FlopMesh config: %+v", cfg.FlopMesh)
	}
	if cfg.Session.Pool.Enabled || cfg.Session.Pool.MaxTurnsPerSession != 20 || cfg.Session.Pool.MaxSessions != 3 || cfg.Session.Pool.MaxConcurrency != 3 || cfg.Session.Pool.WindowSeconds != 1800 || cfg.Session.Pool.MaxLockSeconds != 14400 {
		t.Fatalf("unexpected default PoolConfig: %+v", cfg.Session.Pool)
	}
	if len(cfg.Session.Pool.PrewarmModels) != 0 || cfg.Session.Pool.PrewarmIntervalSeconds != 60 || cfg.Session.Pool.PrewarmMaxOpensPerHour != 4 {
		t.Fatalf("unexpected default PoolConfig prewarm settings: %+v", cfg.Session.Pool)
	}

	// Pool MaxConcurrency defaults to MaxSessions and bumps default MaxQueueDepth when unset.
	poolScaleYAML := cfgYAML + "  pool:\n    enabled: true\n    max_sessions: 12\n"
	poolScalePath := filepath.Join(dir, "pool-scale.yaml")
	if err := os.WriteFile(poolScalePath, []byte(poolScaleYAML), 0600); err != nil {
		t.Fatal(err)
	}
	poolScaleCfg, err := LoadConfig(poolScalePath)
	if err != nil {
		t.Fatalf("LoadConfig pool-scale failed: %v", err)
	}
	if poolScaleCfg.Session.Pool.MaxConcurrency != 12 || poolScaleCfg.Session.MaxQueueDepth != 12 {
		t.Fatalf("expected MaxConcurrency=12 and MaxQueueDepth=12, got concurrency=%d depth=%d", poolScaleCfg.Session.Pool.MaxConcurrency, poolScaleCfg.Session.MaxQueueDepth)
	}
	for _, badConc := range []int{0, 4} {
		bad := cfg
		bad.Session.Pool.Enabled = true
		bad.Session.Pool.MaxSessions = 3
		bad.Session.Pool.MaxConcurrency = badConc
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "session.pool.max_concurrency") {
			t.Fatalf("expected max_concurrency validation error for %d, got %v", badConc, err)
		}
	}
	badQueueDepth := cfg
	badQueueDepth.Session.Pool.Enabled = true
	badQueueDepth.Session.Pool.MaxSessions = 4
	badQueueDepth.Session.Pool.MaxConcurrency = 4
	badQueueDepth.Session.MaxQueueDepth = 3
	if err := badQueueDepth.Validate(); err == nil || !strings.Contains(err.Error(), "session.max_queue_depth must be >= session.pool.max_concurrency") {
		t.Fatalf("expected max_queue_depth < max_concurrency validation error, got %v", err)
	}

	// Explicit max_queue_depth: 0 or null in YAML preserves legacy fallback to default queue depth,
	// and DefaultConfig + Validate succeeds directly without calling ApplyDefaults.
	for _, suffix := range []string{"  max_queue_depth: 0\n", "  max_queue_depth: null\n"} {
		zeroOrNullPath := filepath.Join(dir, "zero-or-null-queue.yaml")
		if err := os.WriteFile(zeroOrNullPath, []byte(cfgYAML+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadConfig(zeroOrNullPath)
		if err != nil || loaded.Session.MaxQueueDepth != 8 {
			t.Fatalf("expected %q to fall back to MaxQueueDepth=8, got depth=%d err=%v", strings.TrimSpace(suffix), loaded.Session.MaxQueueDepth, err)
		}
	}
	directDef := DefaultConfig()
	directDef.APIKey = "direct-key"
	directDef.Wallet = WalletConfig{URI: "//Alice"}
	directDef.Session.Pool.Enabled = true
	if err := directDef.Validate(); err != nil {
		t.Fatalf("expected DefaultConfig with Pool.Enabled=true to pass Validate without ApplyDefaults, got %v", err)
	}

	// Previously valid small max_queue_depth with pool.enabled and omitted max_concurrency clamps default MaxConcurrency.
	smallQueuePoolPath := filepath.Join(dir, "small-queue-pool.yaml")
	if err := os.WriteFile(smallQueuePoolPath, []byte(cfgYAML+"  max_queue_depth: 2\n  pool:\n    enabled: true\n    max_sessions: 3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	smallQueuePoolCfg, err := LoadConfig(smallQueuePoolPath)
	if err != nil {
		t.Fatalf("expected small max_queue_depth with omitted max_concurrency to stay valid, got %v", err)
	}
	if smallQueuePoolCfg.Session.Pool.MaxConcurrency != 2 {
		t.Fatalf("expected default MaxConcurrency clamped to explicit MaxQueueDepth=2, got %d", smallQueuePoolCfg.Session.Pool.MaxConcurrency)
	}

	// Completely omitted session block still populates defaults cleanly.
	noSessionYAML := `
listen: 127.0.0.1:8791
api_key: env:TEST_FLOP_BRIDGE_KEY
network: testnet
rpc_url: wss://testnet.flop.network
wallet:
  uri: env:TEST_FLOP_WALLET_URI
`
	noSessionPath := filepath.Join(dir, "no-session.yaml")
	if err := os.WriteFile(noSessionPath, []byte(noSessionYAML), 0600); err != nil {
		t.Fatal(err)
	}
	noSessionCfg, err := LoadConfig(noSessionPath)
	if err != nil || noSessionCfg.Session.MaxQueueDepth != 8 || noSessionCfg.Session.Pool.MaxConcurrency != 3 {
		t.Fatalf("expected omitted session block defaults (depth=8, concurrency=3), got cfg=%+v err=%v", noSessionCfg.Session, err)
	}

	// PrewarmModels validation.
	prewarmDisabled := cfg
	prewarmDisabled.Session.Pool.Enabled = false
	prewarmDisabled.Session.Pool.PrewarmModels = []string{"Qwen/Qwen3-14B"}
	if err := prewarmDisabled.Validate(); err == nil || !strings.Contains(err.Error(), "prewarm_models requires session.pool.enabled: true") {
		t.Fatalf("expected prewarm_models disabled-pool error, got %v", err)
	}
	prewarmOK := cfg
	prewarmOK.Session.Pool.Enabled = true
	prewarmOK.Session.Pool.PrewarmModels = []string{"Qwen/Qwen3-14B", "qwen/qwen3-8b"}
	if err := prewarmOK.Validate(); err != nil {
		t.Fatalf("expected valid prewarm config to pass, got %v", err)
	}
	prewarmEmpty := prewarmOK
	prewarmEmpty.Session.Pool.PrewarmModels = []string{"  "}
	if err := prewarmEmpty.Validate(); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("expected empty prewarm_models entry error, got %v", err)
	}
	prewarmUnknown := prewarmOK
	prewarmUnknown.Session.Pool.PrewarmModels = []string{"unknown/model"}
	if err := prewarmUnknown.Validate(); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("expected unknown prewarm model error, got %v", err)
	}
	for _, badInterval := range []int{14, 3601} {
		bad := prewarmOK
		bad.Session.Pool.PrewarmIntervalSeconds = badInterval
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "prewarm_interval_s") {
			t.Fatalf("expected prewarm_interval_s error for %d, got %v", badInterval, err)
		}
	}
	for _, badCap := range []int{0, 31} {
		bad := prewarmOK
		bad.Session.Pool.PrewarmMaxOpensPerHour = badCap
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "prewarm_max_opens_per_hour") {
			t.Fatalf("expected prewarm_max_opens_per_hour error for %d, got %v", badCap, err)
		}
	}

	// Explicit empty network_map_url disables Sybil fetch without ApplyDefaults restoring it.
	noNetMapPath := filepath.Join(dir, "no-netmap.yaml")
	if err := os.WriteFile(noNetMapPath, []byte(cfgYAML+"\nflopmesh:\n  network_map_url: \"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	noNetMapCfg, err := LoadConfig(noNetMapPath)
	if err != nil {
		t.Fatalf("LoadConfig no-netmap failed: %v", err)
	}
	if noNetMapCfg.FlopMesh.NetworkMapURL != "" {
		t.Fatalf("expected empty FlopMesh.NetworkMapURL on explicit opt-out, got %q", noNetMapCfg.FlopMesh.NetworkMapURL)
	}

	// Invalid flopmesh URLs fail validation.
	badMesh := cfg
	badMesh.FlopMesh.MinersURL = "http://flopmesh.example.invalid/api/miners"
	if err := badMesh.Validate(); err == nil || !strings.Contains(err.Error(), "flopmesh.miners_url") {
		t.Fatalf("expected flopmesh.miners_url validation error, got %v", err)
	}
	badNetMap := cfg
	badNetMap.FlopMesh.NetworkMapURL = "http://127.0.0.1/api/network-map"
	if err := badNetMap.Validate(); err == nil || !strings.Contains(err.Error(), "flopmesh.network_map_url") {
		t.Fatalf("expected flopmesh.network_map_url validation error, got %v", err)
	}

	// PoolConfig validation when enabled.
	poolBad := cfg
	poolBad.Session.Pool.Enabled = true
	poolBad.Session.TimeoutSeconds = 600
	poolBad.Session.Pool.MinOfferWindowSeconds = 600
	if err := poolBad.Validate(); err == nil || !strings.Contains(err.Error(), "min_offer_window_seconds") {
		t.Fatalf("expected pool min_offer_window_seconds validation error, got %v", err)
	}

	// Pool indexer_url accepts empty or HTTPS, and rejects insecure HTTP.
	poolIndexerOK := cfg
	poolIndexerOK.Session.Pool.Enabled = true
	poolIndexerOK.Session.Pool.IndexerURL = ""
	if err := poolIndexerOK.Validate(); err != nil {
		t.Fatalf("expected empty pool indexer_url to pass validation, got %v", err)
	}
	poolIndexerOK.Session.Pool.IndexerURL = "https://flopmesh.com"
	if err := poolIndexerOK.Validate(); err != nil {
		t.Fatalf("expected HTTPS pool indexer_url to pass validation, got %v", err)
	}
	poolIndexerBad := poolIndexerOK
	poolIndexerBad.Session.Pool.IndexerURL = "http://flopmesh.com"
	if err := poolIndexerBad.Validate(); err == nil || !strings.Contains(err.Error(), "session.pool.indexer_url") {
		t.Fatalf("expected session.pool.indexer_url validation error for HTTP, got %v", err)
	}

	// BudgetFLOP derives from MaxChannelFLOP when unset even when MaxChannelFLOP > 500.
	highBudget := cfg
	highBudget.Session.Pool.Enabled = true
	highBudget.Session.EscrowFLOP = 600
	highBudget.Session.MaxEscrowFLOP = 700
	highBudget.Session.Pool.MaxChannelFLOP = 600
	highBudget.Session.Pool.BudgetFLOP = 0
	highBudget.ApplyDefaults()
	if highBudget.Session.Pool.BudgetFLOP != 600 {
		t.Fatalf("expected BudgetFLOP derived as 600, got %v", highBudget.Session.Pool.BudgetFLOP)
	}
	if err := highBudget.Validate(); err != nil {
		t.Fatalf("expected derived high BudgetFLOP to validate cleanly, got %v", err)
	}

	// Session.OfferIndexerURL defaults to DefaultOfferIndexerURL on testnet,
	// stays empty on local, and rejects insecure HTTP/loopback when disabled.
	if cfg.Session.OfferIndexerURL != DefaultOfferIndexerURL {
		t.Fatalf("expected testnet OfferIndexerURL=%q, got %q", DefaultOfferIndexerURL, cfg.Session.OfferIndexerURL)
	}
	localCfg := DefaultConfig()
	localCfg.APIKey = "local-key"
	localCfg.Network = "local"
	localCfg.RPCURL = "ws://127.0.0.1:9944"
	localCfg.Wallet = WalletConfig{URI: "//Alice"}
	localCfg.ApplyDefaults()
	if localCfg.Session.OfferIndexerURL != "" {
		t.Fatalf("expected empty OfferIndexerURL for local network, got %q", localCfg.Session.OfferIndexerURL)
	}
	if def := DefaultConfig(); def.Session.OfferIndexerURL != "" {
		t.Fatalf("expected DefaultConfig OfferIndexerURL to remain empty, got %q", def.Session.OfferIndexerURL)
	}
	badIndexer := cfg
	badIndexer.Runner.AllowLoopbackMiners = false
	badIndexer.Session.OfferIndexerURL = "http://127.0.0.1:9999"
	if err := badIndexer.Validate(); err == nil || !strings.Contains(err.Error(), "session.offer_indexer_url") {
		t.Fatalf("expected session.offer_indexer_url validation error for loopback HTTP, got %v", err)
	}
	httpsIndexer := cfg
	httpsIndexer.Session.OfferIndexerURL = "https://mailbox.example.invalid"
	if err := httpsIndexer.Validate(); err != nil {
		t.Fatalf("expected HTTPS session.offer_indexer_url to pass validation, got %v", err)
	}
}

func TestWeiDecimalConversionExactness(t *testing.T) {
	wei, err := FlopDecimalToWei(5.25)
	if err != nil {
		t.Fatalf("FlopDecimalToWei: %v", err)
	}
	want, err := ParseWeiString("5250000000000000000")
	if err != nil {
		t.Fatalf("ParseWeiString: %v", err)
	}
	if wei.Cmp(want) != 0 {
		t.Fatalf("got %s want %s", wei.String(), want.String())
	}
	if f := WeiToFLOPFloat(want); f != 5.25 {
		t.Fatalf("WeiToFLOPFloat got %v want 5.25", f)
	}
}
