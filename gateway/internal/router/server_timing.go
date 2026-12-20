package router

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	relayTimingHeader = "X-Malibu-Relay-Timing"
	maxServerTimingMS = int64(3_600_000)
)

type relayTiming struct {
	relayMS     int64
	upstreamMS  int64
	hasRelay    bool
	hasUpstream bool
}

func clampServerTimingMS(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	if ms > maxServerTimingMS {
		return maxServerTimingMS
	}
	return ms
}

// parseRelayTimingHeader strictly parses coarse numeric timing tokens from the
// internal relay response header (e.g. "relay=3,upstream=412"). Unknown keys,
// malformed tokens, negatives, and out-of-range values are ignored so raw
// upstream header text can never reach a buyer response.
func parseRelayTimingHeader(h http.Header) relayTiming {
	var rt relayTiming
	if h == nil {
		return rt
	}
	raw := strings.TrimSpace(h.Get(relayTimingHeader))
	if raw == "" {
		return rt
	}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || ms < 0 {
			continue
		}
		ms = clampServerTimingMS(ms)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "relay":
			rt.relayMS = ms
			rt.hasRelay = true
		case "upstream":
			rt.upstreamMS = ms
			rt.hasUpstream = true
		}
	}
	return rt
}

// setServerTimingHeader writes a coarse W3C Server-Timing header containing
// only clamped integer millisecond durations and zero upstream/provider names.
func setServerTimingHeader(h http.Header, admitMS, hopMS, upstreamMS, totalMS int64, hasAdmit, hasHop, hasUpstream bool) {
	if h == nil {
		return
	}
	var parts []string
	if hasAdmit {
		parts = append(parts, fmt.Sprintf("admit;dur=%d", clampServerTimingMS(admitMS)))
	}
	if hasHop {
		parts = append(parts, fmt.Sprintf("hop;dur=%d", clampServerTimingMS(hopMS)))
	}
	if hasUpstream {
		parts = append(parts, fmt.Sprintf("upstream;dur=%d", clampServerTimingMS(upstreamMS)))
	}
	parts = append(parts, fmt.Sprintf("total;dur=%d", clampServerTimingMS(totalMS)))
	h.Set("Server-Timing", strings.Join(parts, ", "))
}

func setRoutedServerTiming(h http.Header, respHeader http.Header, admitMS, gwCallMS, totalMS int64) {
	gwCallMS = clampServerTimingMS(gwCallMS)
	rt := parseRelayTimingHeader(respHeader)
	if rt.hasUpstream {
		upMS := rt.upstreamMS
		if upMS > gwCallMS {
			upMS = gwCallMS
		}
		hopMS := gwCallMS - upMS
		setServerTimingHeader(h, admitMS, hopMS, upMS, totalMS, true, true, true)
		return
	}
	setServerTimingHeader(h, admitMS, 0, gwCallMS, totalMS, true, false, true)
}

func setFleetServerTiming(h http.Header, timing *gatewayPhaseTiming, now time.Time) {
	if timing == nil || timing.startedAt.IsZero() {
		return
	}
	admitMS := millisBetween(timing.startedAt, timing.coordinatorStartAt) + timing.coordAdmissionMS
	upEnd := timing.coordinatorResponseAt
	if upEnd.IsZero() {
		upEnd = now
	}
	hasUpstream := !timing.coordinatorStartAt.IsZero()
	upstreamMS := millisBetween(timing.coordinatorStartAt, upEnd)
	totalMS := millisBetween(timing.startedAt, now)
	setServerTimingHeader(h, admitMS, 0, upstreamMS, totalMS, true, false, hasUpstream)
}
