package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestResolvePreDrain(t *testing.T) {
	opts, err := resolveRuntimeOptions("", "", "", "", envMap(nil))
	if err != nil || opts.PreDrain != 0 {
		t.Fatalf("default pre-drain=%s err=%v; must be 0 (listener closes at once, as before)", opts.PreDrain, err)
	}
	env := envMap(map[string]string{envPreDrain: "20"})
	if opts, err = resolveRuntimeOptions("", "", "", "", env); err != nil || opts.PreDrain != 20*time.Second {
		t.Fatalf("env pre-drain=%s err=%v", opts.PreDrain, err)
	}
	// The flag wins over the environment, and 0 is a valid explicit value.
	if opts, err = resolveRuntimeOptions("", "", "", "0", env); err != nil || opts.PreDrain != 0 {
		t.Fatalf("flag pre-drain=%s err=%v", opts.PreDrain, err)
	}
	if opts, err = resolveRuntimeOptions("", "", "", "30", envMap(nil)); err != nil || opts.PreDrain != maxPreDrain {
		t.Fatalf("max pre-drain=%s err=%v", opts.PreDrain, err)
	}
	for _, bad := range []string{"-1", "31", "abc", "1.5", "99999999999999999999"} {
		if _, err := resolveRuntimeOptions("", "", "", bad, envMap(nil)); err == nil {
			t.Fatalf("accepted pre-drain %q", bad)
		}
	}
}

func TestPreDrainWaitSleepsOnlyWhenSet(t *testing.T) {
	var slept []time.Duration
	sleep := func(d time.Duration) { slept = append(slept, d) }
	preDrainWait(0, sleep)
	preDrainWait(-time.Second, sleep)
	if len(slept) != 0 {
		t.Fatalf("slept %v for a zero pre-drain", slept)
	}
	preDrainWait(15*time.Second, sleep)
	if len(slept) != 1 || slept[0] != 15*time.Second {
		t.Fatalf("slept %v, want [15s]", slept)
	}
}

// stopBudgetMargin leaves room for closing the journal and the store.
const stopBudgetMargin = 2 * time.Second

func secondsValue(t *testing.T, where, raw string) time.Duration {
	t.Helper()
	n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(raw), `"`))
	if err != nil {
		t.Fatalf("%s: %q is not whole seconds", where, raw)
	}
	return time.Duration(n) * time.Second
}

func checkStopBudget(t *testing.T, where string, grace, drain, preDrain time.Duration) {
	t.Helper()
	if need := preDrain + drain + postHTTPDrain + sellerReportDrain + stopBudgetMargin; need > grace {
		t.Fatalf("%s: pre-drain %s + drain %s + post-http drain %s + seller drain %s + margin %s = %s exceeds stop grace %s; the gateway would be killed mid-drain",
			where, preDrain, drain, postHTTPDrain, sellerReportDrain, stopBudgetMargin, need, grace)
	}
}

// Every shipped systemd unit and TEE compose file must leave room for the
// pre-drain, the HTTP drain and the seller drain (sellerReportDrain, the
// same constant main.go uses) inside its stop grace. Only values written in
// these files are seen: a host EnvironmentFile or an extra flag is not.
func TestShutdownSequenceFitsEveryStopGrace(t *testing.T) {
	for _, unit := range []string{"macprovider-gateway.service", "macprovider-gateway@.service"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "dist", unit))
		if err != nil {
			t.Fatal(err)
		}
		var grace, drain, preDrain time.Duration
		drain = gracefulShutdownTimeout
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if v, ok := strings.CutPrefix(line, "TimeoutStopSec="); ok {
				grace = secondsValue(t, unit, v)
			}
			if v, ok := strings.CutPrefix(line, "Environment="+envShutdownDrain+"="); ok {
				drain = secondsValue(t, unit, v)
			}
			if v, ok := strings.CutPrefix(line, "Environment="+envPreDrain+"="); ok {
				preDrain = secondsValue(t, unit, v)
			}
		}
		if grace == 0 {
			t.Fatalf("%s sets no TimeoutStopSec", unit)
		}
		checkStopBudget(t, unit, grace, drain, preDrain)
	}
	for _, file := range []string{"docker-compose.prod.yaml", "docker-compose.staging.yaml"} {
		path := filepath.Join("..", "..", "..", "deploy", "tee", file)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				StopGracePeriod string            `yaml:"stop_grace_period"`
				Environment     map[string]string `yaml:"environment"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		gw, ok := doc.Services["gateway"]
		if !ok {
			t.Fatalf("%s has no gateway service", file)
		}
		grace, err := time.ParseDuration(gw.StopGracePeriod)
		if err != nil {
			t.Fatalf("%s stop_grace_period %q: %v", file, gw.StopGracePeriod, err)
		}
		drain := gracefulShutdownTimeout
		if v, ok := gw.Environment[envShutdownDrain]; ok {
			drain = secondsValue(t, file, v)
		}
		var preDrain time.Duration
		if v, ok := gw.Environment[envPreDrain]; ok {
			preDrain = secondsValue(t, file, v)
		}
		checkStopBudget(t, file, grace, drain, preDrain)
	}
}
