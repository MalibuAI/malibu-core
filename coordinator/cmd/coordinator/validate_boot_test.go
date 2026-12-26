package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// runValidateMode runs the built coordinator binary with one validate flag
// against configPath and returns stdout, stderr and the exit code.
func runValidateMode(t *testing.T, bin, flagName, configPath string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, flagName, "--config", configPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run %s: %v", flagName, err)
		}
		code = exitErr.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

// A release whose feeds load passes --validate-boot, and the check never
// creates the database (it stops before storage is opened).
func TestValidateBootPassesOnLoadableFeedsWithoutOpeningStorage(t *testing.T) {
	bin := locateCoordinatorBinary(t)
	liveRoot := t.TempDir()
	_, _, tier2Pub := writeValidatorRelease(t, filepath.Join(liveRoot, "current"), "release-live", reloadTestHash)
	cfg := validatorConfig(liveRoot, tier2Pub)
	dbPath := filepath.Join(t.TempDir(), "coordinator.db")
	cfg.Storage.DBPath = dbPath
	configPath := writeReloadConfig(t, cfg)

	stdout, stderr, code := runValidateMode(t, bin, "--validate-boot", configPath)
	if code != 0 || !strings.Contains(stdout, "boot: ok") {
		t.Fatalf("--validate-boot exit=%d stdout=%q stderr=%q, want exit 0 and boot: ok", code, stdout, stderr)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("--validate-boot touched storage at %s (stat err=%v)", dbPath, err)
	}
}

// Config validates, but a live feed the daemon loads
// at boot is rejected. --validate-config cannot see that; --validate-boot must
// refuse with the same error the daemon would exit on.
func TestValidateBootRefusesFeedThatValidateConfigAccepts(t *testing.T) {
	bin := locateCoordinatorBinary(t)
	liveRoot := t.TempDir()
	current := filepath.Join(liveRoot, "current")
	_, _, tier2Pub := writeValidatorRelease(t, current, "release-live", reloadTestHash)
	if err := os.WriteFile(filepath.Join(current, "demand-rank.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := validatorConfig(liveRoot, tier2Pub)
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "coordinator.db")
	configPath := writeReloadConfig(t, cfg)

	stdout, stderr, code := runValidateMode(t, bin, "--validate-config", configPath)
	if code != 0 || !strings.Contains(stdout, "config: ok") {
		t.Fatalf("--validate-config exit=%d stdout=%q stderr=%q, want config: ok (it does not load feeds)", code, stdout, stderr)
	}
	stdout, stderr, code = runValidateMode(t, bin, "--validate-boot", configPath)
	if code == 0 || strings.Contains(stdout, "boot: ok") || !strings.Contains(stderr, "autotune feeds:") {
		t.Fatalf("--validate-boot exit=%d stdout=%q stderr=%q, want a non-zero exit with the boot feed error", code, stdout, stderr)
	}
	if _, err := os.Stat(cfg.Storage.DBPath); !os.IsNotExist(err) {
		t.Fatalf("--validate-boot touched storage on failure (stat err=%v)", err)
	}
}

// --validate-config does not look at the witness; --validate-boot refuses one
// that a real start could not read, but only when pools are enabled.
func TestValidateBootChecksManifestWitnessAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	bin := locateCoordinatorBinary(t)
	liveRoot := t.TempDir()
	_, _, tier2Pub := writeValidatorRelease(t, filepath.Join(liveRoot, "current"), "release-live", reloadTestHash)
	witness := filepath.Join(t.TempDir(), "witness.json")
	if err := os.WriteFile(witness, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		enabled  bool
		mode     os.FileMode
		wantCode int
		wantErr  string
	}{
		{"readable", true, 0o600, 0, "manifest witness: ok"},
		{"unreadable", true, 0, 1, "trusted_pools.manifest_acceptance_witness_path: open"},
		{"unreadable but pools disabled", false, 0, 0, "manifest witness: not used"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(witness, tc.mode); err != nil {
				t.Fatal(err)
			}
			cfg := validatorConfig(liveRoot, tier2Pub)
			cfg.Storage.DBPath = filepath.Join(t.TempDir(), "coordinator.db")
			cfg.TrustedPools.Enabled = tc.enabled
			cfg.TrustedPools.ManifestAcceptanceWitnessPath = witness
			configPath := writeReloadConfig(t, cfg)
			if _, stderr, code := runValidateMode(t, bin, "--validate-config", configPath); code != 0 {
				t.Fatalf("--validate-config exit=%d stderr=%q, want 0", code, stderr)
			}
			stdout, stderr, code := runValidateMode(t, bin, "--validate-boot", configPath)
			if code != tc.wantCode || !strings.Contains(stderr, tc.wantErr) || strings.Contains(stdout, "boot: ok") != (tc.wantCode == 0) {
				t.Fatalf("--validate-boot exit=%d stdout=%q stderr=%q, want exit %d and %q", code, stdout, stderr, tc.wantCode, tc.wantErr)
			}
		})
	}
}

func TestValidateBootAndValidateConfigAreExclusive(t *testing.T) {
	bin := locateCoordinatorBinary(t)
	cmd := exec.Command(bin, "--validate-config", "--validate-boot", "--config", "/nonexistent.yaml")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 || !strings.Contains(stderr.String(), "mutually exclusive") {
		t.Fatalf("err=%v stderr=%q, want exit 2 mutually exclusive", err, stderr.String())
	}
}

func TestValidateBootPostStorageChecksRefuseWhatAStartWouldRefuse(t *testing.T) {
	var cfg config.Config
	if err := validateBootPostStorageChecks(cfg, buyer.AutotuneFeeds{}, false, nil); err != nil {
		t.Fatalf("empty config: %v", err)
	}
	cfg.ProofOfWeights.RequireAutotuneHelloGate = true
	err := validateBootPostStorageChecks(cfg, buyer.AutotuneFeeds{}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "require_autotune_hello_gate") {
		t.Fatalf("hello gate without catalog: got %v", err)
	}
	cfg.ProofOfWeights.RequireAutotuneHelloGate = false
	cfg.ProofOfWeights.TelemetryDrift.Enabled = true
	err = validateBootPostStorageChecks(cfg, buyer.AutotuneFeeds{}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "telemetry_drift") {
		t.Fatalf("telemetry drift without catalog: got %v", err)
	}
	cfg.ProofOfWeights.TelemetryDrift.Enabled = false
	cfg.FreeAccess = config.FreeAccessConfig{
		Enabled: true,
		Models:  []config.FreeAccessModelConfig{{Model: "overlay-model-free", GlobalDailyRequests: 10}},
	}
	if err := validateBootPostStorageChecks(cfg, buyer.AutotuneFeeds{}, false, nil); err == nil {
		t.Fatal("free model without gateway policy rate card/overlay should fail")
	}
	gp := &buyer.GatewayPolicySnapshot{
		RoutedRateCard: config.RoutedRateCard{
			"vendor/overlay-model": {PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200},
		},
		PublicModelIDs: map[string]string{"overlay-model": "vendor/overlay-model"},
	}
	if err := validateBootPostStorageChecks(cfg, buyer.AutotuneFeeds{}, false, gp); err != nil {
		t.Fatalf("free model backed by gateway policy rate card+overlay rejected: %v", err)
	}
}
