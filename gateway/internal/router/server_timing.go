package router

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-ehbp"
)

const (
	relayTimingHeader    = "X-Malibu-Relay-Timing"
	maxServerTimingMS    = int64(3_600_000)
	maxRelayTimingTokens = 8
)

// shouldEmitServerTiming suppresses Server-Timing on relay-blind, privacy-mode,
// and EHBP-sealed requests so timing metadata is only attached to plaintext responses.
func shouldEmitServerTiming(r *http.Request) bool {
	if r == nil {
		return false
	}
	if relayBlindExecutionFor(r) != nil {
		return false
	}
	if present, _ := privacyRequested(r); present {
		return false
	}
	if mode := strings.ToLower(strings.TrimSpace(r.Header.Get(privacyModeHeader))); mode != "" && mode != "standard" {
		return false
	}
	if strings.TrimSpace(r.Header.Get(ehbp.EncapsulatedKeyHeader)) != "" {
		return false
	}
	return true
}

type relayTiming struct {
	upstreamMS  int64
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

// parseRelayTimingHeader strictly parses the coarse numeric upstream duration
// token from the internal relay response header (e.g. "relay=3,upstream=412").
// It reads all header lines (bounded token count), keeps the first valid
// "upstream" integer, and ignores unknown keys, duplicates, negatives, and
// malformed values so raw upstream header text can never reach a buyer response.
func parseRelayTimingHeader(h http.Header) relayTiming {
	var rt relayTiming
	if h == nil {
		return rt
	}
	seen := 0
	for _, line := range h.Values(relayTimingHeader) {
		for _, part := range strings.Split(line, ",") {
			if seen >= maxRelayTimingTokens {
				return rt
			}
			seen++
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(k), "upstream") || rt.hasUpstream {
				continue
			}
			ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || ms < 0 {
				continue
			}
			rt.upstreamMS = clampServerTimingMS(ms)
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

// setRoutedServerTiming splits gwCallMS into hop (gateway<->relay + relay setup
// up to HTTP response headers) and upstream (remaining call/TTFT time) using
// header-arrival durations so pre-token thinking/prefill and post-body close
// RPCs are never misattributed to hop.
func setRoutedServerTiming(h http.Header, respHeader http.Header, admitMS, gwHeaderMS, gwCallMS, totalMS int64, hasHeaderDur bool) {
	gwCallMS = clampServerTimingMS(gwCallMS)
	if !hasHeaderDur {
		setServerTimingHeader(h, admitMS, 0, gwCallMS, totalMS, true, false, true)
		return
	}
	gwHeaderMS = clampServerTimingMS(gwHeaderMS)
	rt := parseRelayTimingHeader(respHeader)
	if rt.hasUpstream {
		upHdr := rt.upstreamMS
		if upHdr > gwHeaderMS {
			upHdr = gwHeaderMS
		}
		hopMS := gwHeaderMS - upHdr
		upstreamMS := gwCallMS - hopMS
		if upstreamMS < 0 {
			upstreamMS = 0
		}
		setServerTimingHeader(h, admitMS, hopMS, upstreamMS, totalMS, true, true, true)
		return
	}
	setServerTimingHeader(h, admitMS, 0, gwCallMS, totalMS, true, false, true)
}

// setFleetServerTiming emits disjoint gateway phases (admit = pre-coordinator
// gateway work, upstream = coordinator + provider call including coordinator
// admission queue wait, total = request start to response headers commit).
func setFleetServerTiming(h http.Header, timing *gatewayPhaseTiming, now time.Time) {
	if timing == nil || timing.startedAt.IsZero() {
		return
	}
	hasUpstream := !timing.coordinatorStartAt.IsZero()
	admitMS := clampServerTimingMS(millisBetween(timing.startedAt, timing.coordinatorStartAt))
	upEnd := timing.coordinatorResponseAt
	if upEnd.IsZero() {
		upEnd = now
	}
	upstreamMS := clampServerTimingMS(millisBetween(timing.coordinatorStartAt, upEnd))
	totalMS := clampServerTimingMS(millisBetween(timing.startedAt, now))
	setServerTimingHeader(h, admitMS, 0, upstreamMS, totalMS, true, false, hasUpstream)
}
