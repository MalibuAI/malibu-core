package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// envShutdownDrain sets the SIGTERM HTTP drain bound in whole seconds.
	envShutdownDrain = "TEE_ROUTER_SHUTDOWN_DRAIN_SECONDS"
	// defaultShutdownDrain keeps the historical 15 s drain when unset.
	defaultShutdownDrain = 15 * time.Second
	// maxShutdownDrain matches the gateway's cap so the two can be aligned.
	maxShutdownDrain = 360 * time.Second
)

// parseShutdownDrain resolves the drain bound from the flag value (preferred)
// or the environment value. Empty means the default. Anything that is not a
// whole number of seconds in 1..360 is an error so a typo cannot silently
// shorten the drain and cut in-flight streams.
func parseShutdownDrain(flagValue, envValue string) (time.Duration, error) {
	raw := strings.TrimSpace(flagValue)
	if raw == "" {
		raw = strings.TrimSpace(envValue)
	}
	if raw == "" {
		return defaultShutdownDrain, nil
	}
	secs, err := strconv.Atoi(raw)
	// Compare whole seconds before converting so a huge value cannot overflow
	// time.Duration into a small or negative bound that passes the check.
	if err != nil || secs < 1 || secs > int(maxShutdownDrain/time.Second) {
		return 0, fmt.Errorf("shutdown drain %q: must be 1-%d seconds", raw, int(maxShutdownDrain/time.Second))
	}
	return time.Duration(secs) * time.Second, nil
}
