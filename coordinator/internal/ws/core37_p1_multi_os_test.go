package ws

import (
	"net"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func TestParseHeartbeatAcceptsAndBoundsNVIDIAHardwareSummary(t *testing.T) {
	t.Parallel()

	payload := `{"type":"heartbeat","status":"ready","model_id":"model-a","model_params_b":70.0,"ram_gb":80,"max_context_tokens":32768,"max_concurrency":64,"slots_free":64,"slots_total":64,"throughput_tps_estimate":120.0,"requests_served_since_last":0,"avg_latency_ms_since_last":0.0,"throughput_tps_since_last":0.0,"hardware_summary":{"chip":"NVIDIA H100 80GB HBM3","bandwidth_gb_per_s":3350,"network_power_kw":0.7,"gpu_cores_total":132,"cpu_cores_total":64,"gpu_vendor":"NVIDIA","gpu_model":"H100-SXM5-80GB","gpu_vram_gb":80,"gpu_count":8,"gpu_driver_version":"550.90.07","cuda_version":"12.4"}}`
	hb, _, field, err := ParseHeartbeat([]byte(payload))
	if err != nil {
		t.Fatalf("ParseHeartbeat failed (field=%q): %v", field, err)
	}
	if hb.HardwareSummary == nil {
		t.Fatal("HardwareSummary = nil")
	}
	if hb.HardwareSummary.GPUVendor != "nvidia" || hb.HardwareSummary.GPUModel != "H100-SXM5-80GB" ||
		hb.HardwareSummary.GPUVRAMGB != 80 || hb.HardwareSummary.GPUCount != 8 ||
		hb.HardwareSummary.GPUDriverVersion != "550.90.07" || hb.HardwareSummary.CUDAVersion != "12.4" {
		t.Fatalf("unexpected HardwareSummary: %+v", hb.HardwareSummary)
	}
	cap := poolHardwareCapacity(hb.HardwareSummary)
	if cap == nil || cap.GPUVendor != "nvidia" || cap.GPUVRAMGB != 80 || cap.GPUCount != 8 || cap.CUDAVersion != "12.4" {
		t.Fatalf("poolHardwareCapacity = %+v", cap)
	}

	// Invalid GPU fields drop HardwareSummary cleanly without rejecting the heartbeat.
	for name, badSummary := range map[string]string{
		"unknown vendor": `{"gpu_vendor":"bogus"}`,
		"negative vram":  `{"gpu_vendor":"nvidia","gpu_vram_gb":-1}`,
		"excess vram":    `{"gpu_vendor":"nvidia","gpu_vram_gb":99999}`,
		"excess count":   `{"gpu_vendor":"nvidia","gpu_count":65}`,
		"control driver": `{"gpu_vendor":"nvidia","gpu_driver_version":"550\n01"}`,
		"long model":     `{"gpu_vendor":"nvidia","gpu_model":"` + strings.Repeat("x", pool.MaxProviderHardwareGPUModelBytes+10) + `"}`,
	} {
		raw := `{"type":"heartbeat","status":"ready","model_id":"model-a","model_params_b":7.0,"ram_gb":16,"max_context_tokens":4096,"max_concurrency":1,"slots_free":1,"slots_total":1,"throughput_tps_estimate":10.0,"requests_served_since_last":0,"avg_latency_ms_since_last":0.0,"throughput_tps_since_last":0.0,"hardware_summary":` + badSummary + `}`
		hb, _, _, err := ParseHeartbeat([]byte(raw))
		if err != nil {
			t.Fatalf("%s: heartbeat rejected: %v", name, err)
		}
		if hb.HardwareSummary != nil {
			t.Fatalf("%s: invalid HardwareSummary was kept: %+v", name, hb.HardwareSummary)
		}
	}
}

func TestParseEngineProfileAcceptsNonAppleFamiliesAndVRAMClasses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		family    string
		chipClass string
		ramGB     int
		slots     int
	}{
		{"vllm", "nvidia_h100", 80, 64},
		{"sglang", "nvidia_a100_80gb", 160, 128},
		{"llamacpp", "nvidia_rtx_4090", 24, 4},
		{"vllm", "amd_mi300x", 192, 64},
	} {
		raw := `{"type":"heartbeat","status":"ready","model_id":"model-a","model_params_b":70.0,"ram_gb":` +
			itoaTest(tc.ramGB) + `,"max_context_tokens":32768,"max_concurrency":` + itoaTest(tc.slots) +
			`,"slots_free":` + itoaTest(tc.slots) + `,"slots_total":` + itoaTest(tc.slots) +
			`,"throughput_tps_estimate":100.0,"requests_served_since_last":0,"avg_latency_ms_since_last":0.0,"throughput_tps_since_last":0.0,"engine_profile":{"version":"engine-profile-v1","engine_family":"` +
			tc.family + `","cb_granted_slots":` + itoaTest(tc.slots) + `,"native_mtp_active":false,"chip_class":"` +
			tc.chipClass + `","ram_class_gb":` + itoaTest(tc.ramGB) + `,"max_stable_context_tokens":32768}}`
		hb, _, field, err := ParseHeartbeat([]byte(raw))
		if err != nil {
			t.Fatalf("%s/%s: ParseHeartbeat failed (field=%q): %v", tc.family, tc.chipClass, field, err)
		}
		if hb.EngineProfile == nil || hb.EngineProfile.EngineFamily != tc.family || hb.EngineProfile.ChipClass != tc.chipClass || hb.EngineProfile.RAMClassGB != tc.ramGB {
			t.Fatalf("%s/%s: EngineProfile = %+v", tc.family, tc.chipClass, hb.EngineProfile)
		}
	}

	// Non-Apple family with native_mtp_active=true or malformed chip class must drop profile.
	for name, prof := range map[string]string{
		"vllm with native_mtp": `{"version":"engine-profile-v1","engine_family":"vllm","cb_granted_slots":64,"native_mtp_active":true,"chip_class":"nvidia_h100","ram_class_gb":80,"max_stable_context_tokens":32768}`,
		"bad chip uppercase":   `{"version":"engine-profile-v1","engine_family":"vllm","cb_granted_slots":64,"native_mtp_active":false,"chip_class":"NVIDIA_H100","ram_class_gb":80,"max_stable_context_tokens":32768}`,
		"bad chip empty tail":  `{"version":"engine-profile-v1","engine_family":"vllm","cb_granted_slots":64,"native_mtp_active":false,"chip_class":"nvidia_","ram_class_gb":80,"max_stable_context_tokens":32768}`,
	} {
		raw := `{"type":"heartbeat","status":"ready","model_id":"model-a","model_params_b":70.0,"ram_gb":80,"max_context_tokens":32768,"max_concurrency":64,"slots_free":64,"slots_total":64,"throughput_tps_estimate":100.0,"requests_served_since_last":0,"avg_latency_ms_since_last":0.0,"throughput_tps_since_last":0.0,"engine_profile":` + prof + `}`
		hb, _, _, err := ParseHeartbeat([]byte(raw))
		if err != nil {
			t.Fatalf("%s: heartbeat rejected: %v", name, err)
		}
		if hb.EngineProfile != nil {
			t.Fatalf("%s: invalid EngineProfile was kept: %+v", name, hb.EngineProfile)
		}
	}
}

func TestMultiOSCompatibilitySetAdmissionAndPerTargetVersionFloor(t *testing.T) {
	t.Parallel()

	const (
		appleTarget = "MalibuAI/malibu-apple:v1.8.50@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		linuxTarget = "MalibuAI/malibu-cuda:v0.2.0@bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		linuxRev    = "MalibuAI/malibu-cuda:v0.1.9@cccccccccccccccccccccccccccccccccccccccc"
	)
	cfg := config.Default()
	cfg.Pool.WarmupGateEnabled = false
	cfg.CoordinatorAdvertisedVersion.RequiredBinaryVersion = "1.8.40"
	cfg.CoordinatorAdvertisedVersion.LatestBinaryVersion = "1.8.50"
	cfg.Coordinator.CompatibilitySetsByRuntimeTarget = map[string]config.RuntimeTargetCompatibilitySetConfig{
		"darwin/arm64/mlx": {
			TargetID:              appleTarget,
			RequiredBinaryVersion: "1.8.40",
			LatestBinaryVersion:   "1.8.50",
		},
		"linux/amd64/vllm": {
			TargetID:              linuxTarget,
			RevokedIDs:            []string{linuxRev},
			RequiredBinaryVersion: "0.2.0",
			LatestBinaryVersion:   "0.2.0",
		},
	}
	registry := pool.NewRegistry(nil)
	server := NewServer(cfg, registry, zerolog.Nop())

	// 1. Linux vLLM on 0.2.0 is NOT blocked by global Apple 1.8.40 floor and gets Linux ack.
	linuxHello := Hello{
		Type:               "hello",
		ProviderID:         "gpu-node-1",
		Hostname:           "gpu-1",
		ModelID:            "model-a",
		RuntimeSource:      "vllm_loopback",
		RuntimeOS:          "linux",
		RuntimeArch:        "amd64",
		ModelParamsB:       70,
		RAMGB:              80,
		MaxContextTokens:   32768,
		MaxConcurrency:     64,
		BinaryVersion:      "0.2.0",
		CompatibilitySetID: linuxTarget,
	}
	entry, ok := server.prepareProviderAdmission(nil, providerAuth{validated: true, providerID: "gpu-node-1"}, linuxHello)
	if !ok || entry == nil {
		t.Fatal("linux/amd64/vllm hello was rejected")
	}
	if entry.CatalogAdmissionMode == "update_bridge" {
		t.Fatalf("linux/amd64/vllm on 0.2.0 was wrongly forced into update_bridge (global 1.8.40 floor leaked)")
	}
	if entry.RuntimeOS != "linux" || entry.RuntimeArch != "amd64" {
		t.Fatalf("entry runtime target = (%q, %q), want (linux, amd64)", entry.RuntimeOS, entry.RuntimeArch)
	}
	var ack HelloAck
	server.populateCompatibilityHelloAck(&ack, linuxTarget, "linux", "amd64", "vllm_loopback")
	if ack.RecommendedCompatibilitySetID != linuxTarget || ack.RecommendedBinaryVersion != "0.2.0" || ack.CompatibilitySetRevoked {
		t.Fatalf("linux ack = %+v", ack)
	}
	// Pre-compatibility-set client (empty acceptedID) must stay gated (no recommendation).
	var gatedAck HelloAck
	server.populateCompatibilityHelloAck(&gatedAck, "", "linux", "amd64", "vllm_loopback")
	if gatedAck.RecommendedBinaryVersion != "" {
		t.Fatalf("empty acceptedID must be gated, got RecommendedBinaryVersion=%q", gatedAck.RecommendedBinaryVersion)
	}

	// SIGHUP reload updates the per-target map atomically and rejects reloads
	// that would strand connected multi-OS providers.
	const linuxTargetNext = "MalibuAI/malibu-cuda:v0.2.1@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	updatedByTarget := map[string]config.RuntimeTargetCompatibilitySetConfig{
		"darwin/arm64/mlx": cfg.Coordinator.CompatibilitySetsByRuntimeTarget["darwin/arm64/mlx"],
		"linux/amd64/vllm": {
			TargetID:              linuxTargetNext,
			RequiredBinaryVersion: "0.2.0",
			LatestBinaryVersion:   "0.2.1",
		},
	}
	if _, err := server.SetCompatibilitySetPolicies(cfg.Coordinator.CompatibilitySet, updatedByTarget); err != nil {
		t.Fatalf("SetCompatibilitySetPolicies valid reload failed: %v", err)
	}
	var reloadedAck HelloAck
	server.populateCompatibilityHelloAck(&reloadedAck, linuxTarget, "linux", "amd64", "vllm_loopback")
	if reloadedAck.RecommendedCompatibilitySetID != linuxTargetNext || reloadedAck.RecommendedBinaryVersion != "0.2.1" {
		t.Fatalf("post-reload linux ack = %+v, want %s / 0.2.1", reloadedAck, linuxTargetNext)
	}
	// Register a connected Linux provider and verify a reload removing its target is rejected.
	entry.AssignedID = "s-gpu-1"
	cConn1, cConn2 := net.Pipe()
	defer cConn1.Close()
	defer cConn2.Close()
	registry.Register(entry, cConn1)
	if _, err := server.SetCompatibilitySetPolicies(cfg.Coordinator.CompatibilitySet, map[string]config.RuntimeTargetCompatibilitySetConfig{
		"darwin/arm64/mlx": cfg.Coordinator.CompatibilitySetsByRuntimeTarget["darwin/arm64/mlx"],
	}); err == nil || !strings.Contains(err.Error(), "compatibility_set_target_unsupported") {
		t.Fatalf("reload removing connected linux target err = %v, want compatibility_set_target_unsupported", err)
	}

	// 2. Revoked Linux release connects update-only (never buyer-routable).
	revHello := linuxHello
	revHello.BinaryVersion = "0.1.9"
	revHello.CompatibilitySetID = linuxRev
	revEntry, ok := server.prepareProviderAdmission(nil, providerAuth{validated: true, providerID: "gpu-node-rev"}, revHello)
	if !ok || revEntry == nil || revEntry.CatalogAdmissionMode != "update_bridge" {
		t.Fatalf("revoked linux hello = (entry=%+v, ok=%v), want update_bridge", revEntry, ok)
	}

	// 3. Unconfigured target (windows/amd64/vllm) fails closed.
	badHello := linuxHello
	badHello.RuntimeOS = "windows"
	c1, c2 := net.Pipe()
	go func() {
		buf := make([]byte, 512)
		_, _ = c2.Read(buf)
		_ = c2.Close()
	}()
	if entry, ok := server.prepareProviderAdmission(c1, providerAuth{validated: true, providerID: "gpu-win"}, badHello); ok || entry != nil {
		t.Fatalf("unconfigured windows/amd64/vllm unexpectedly admitted: %+v", entry)
	}
	_ = c1.Close()

	// 4. Legacy Apple MLX hello omitting runtime_os/runtime_arch admits cleanly under darwin/arm64/mlx.
	appleHello := Hello{
		Type:               "hello",
		ProviderID:         "mac-node-1",
		Hostname:           "mac-1",
		ModelID:            "model-a",
		ModelParamsB:       7,
		RAMGB:              32,
		MaxContextTokens:   32768,
		MaxConcurrency:     4,
		BinaryVersion:      "1.8.50",
		CompatibilitySetID: appleTarget,
	}
	appleEntry, ok := server.prepareProviderAdmission(nil, providerAuth{validated: true, providerID: "mac-node-1"}, appleHello)
	if !ok || appleEntry == nil || appleEntry.CatalogAdmissionMode == "update_bridge" {
		t.Fatalf("legacy apple hello = (entry=%+v, ok=%v), want normal admission", appleEntry, ok)
	}

	// 5. Cross-target spoofing: an Apple binary claiming linux/amd64/vllm to
	// evade Apple's 1.8.40 floor is rejected by requireCompatibleSet because
	// its repository does not match the Linux target's repository.
	spoofConn1, spoofConn2 := net.Pipe()
	go func() {
		buf := make([]byte, 512)
		_, _ = spoofConn2.Read(buf)
		_ = spoofConn2.Close()
	}()
	if server.requireCompatibleSet(spoofConn1, "MalibuAI/malibu-apple:v1.8.30@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1.8.30", "linux", "amd64", "vllm_loopback", false) {
		t.Fatal("apple binary spoofing linux/amd64/vllm must be rejected")
	}
	_ = spoofConn1.Close()
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
