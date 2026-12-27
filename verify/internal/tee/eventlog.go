package tee

// Malibu app identity: event-log replay plus the app-id / KMS key-provider pin.
// Normative rule: sdk/reference/APP-IDENTITY.md. This is a port of
// sdk/js/src/event-log.ts and the app-identity block of
// sdk/js/src/attestation.ts, with the same rules and failure semantics; the
// shared cases are sdk/test-vectors/tee-app-identity-corpus.json.

import (
	"bytes"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"
)

// Malibu production gateway reference values (sdk/reference/malibu-tee-reference.json).
// The image registers measure the TDX firmware and the dstack OS image; the
// app-id and key-provider id come from the replayed RTMR3 event log. Opt-in:
// a dstack OS image upgrade changes the image registers.
const (
	MalibuImageMRTD        = "2a674327c50218dba880066b349b8d559d749ed68dce33fd651c184a877d084b07a9e583767a7ad5da13ed91deec2b70"
	MalibuImageRTMR0       = "68102e7b524af310f7b7d426ce75481e36c40f5d513a9009c046e9d37e31551f0134d954b496a3357fd61d03f07ffe96"
	MalibuImageRTMR0Medium = "027b610ab0555482f8a3868524093bdf3cdbe2539f81dfeeb886864654cb2fe3422f7fc36d4bab6fa46683aad11d1ba7"
	MalibuImageRTMR1       = "21d36d7a206505748362d8d6621add7d1ffd286f9f0621a9186f78f4cf83d7534453349f8ba88e4855e43c083628c33a"
	MalibuImageRTMR2       = "d234c5ee806a40c0290470f72eba805ef56d002a03b671b663370d9567a4fde7e0e9b16860a12bf4c5bbafa75f5a85a6"
	MalibuAppID            = "703a48245c795bc4648772e2252fa3de31167a06"
	MalibuKeyProviderID    = "3059301306072a8648ce3d020106082a8648ce3d03010703420004e8e325a477b0bf22800dc927a46c68638938d283fe73d1f9028eeac7028193f3470122193875f598b7addc503e534712ab437b4120776bbac32ddf8897f844ee"
)

// MalibuImages returns a fresh slice of all reference dstack image tuples
// listed in sdk/reference/malibu-tee-reference.json (tdx.small, tdx.medium).
func MalibuImages() []ImagePin {
	return []ImagePin{
		{
			MRTD:  MalibuImageMRTD,
			RTMR0: MalibuImageRTMR0,
			RTMR1: MalibuImageRTMR1,
			RTMR2: MalibuImageRTMR2,
		},
		{
			MRTD:  MalibuImageMRTD,
			RTMR0: MalibuImageRTMR0Medium,
			RTMR1: MalibuImageRTMR1,
			RTMR2: MalibuImageRTMR2,
		},
	}
}

// MalibuAppIdentityOptions returns VerifyOptions pinning the Malibu reference
// image tuples, app-id and key-provider id with RequireAppIdentity set.
// Single-register fields (ExpectedMRTD, ExpectedRTMR) are left empty so any
// explicit caller override is combined with ExpectedImages via strict AND.
func MalibuAppIdentityOptions() VerifyOptions {
	return VerifyOptions{
		ExpectedImages:        MalibuImages(),
		ExpectedAppID:         MalibuAppID,
		ExpectedKeyProviderID: MalibuKeyProviderID,
		RequireAppIdentity:    true,
	}
}

// DstackRuntimeEventType is dstack's runtime event type: every RTMR3 entry
// must carry it (sdk/reference/APP-IDENTITY.md rule 4).
const DstackRuntimeEventType = 0x08000001

const (
	// MaxEventLogEntries caps the number of event_log entries replayed.
	MaxEventLogEntries          = 2048
	appIDHexLength              = 40
	maxKeyProviderPayloadBytes  = 4096
	composeHashHexLength        = 64
	osImageHashHexLength        = 64
	eventLogMeasurementByteSize = tdxMeasurementSize
)

// EventLogVerification is the outcome of replaying a dstack event_log.
type EventLogVerification struct {
	// Verified: RTMR0-3 replay matches the quote and RTMR3 has one digest-verified compose-hash.
	Verified                  bool
	EventCount                int
	RTMRMatched               [4]bool
	ReplayedRTMR              [4]string
	ComposeHash               string
	ComposeHashDigestVerified bool
	// AppID is set only for exactly one digest-verified RTMR3 app-id event (and Verified).
	AppID string
	// KeyProviderID is set only for exactly one digest-verified, well-formed RTMR3 key-provider event (and Verified).
	KeyProviderID string
	// AppIdentityEventsVerified is true when Verified and AppID and KeyProviderID are both set.
	AppIdentityEventsVerified bool
	InstanceID                string
	OSImageHash               string
	Reasons                   []string
	// AppIdentityReasons are Reasons plus problems with the app-id /
	// key-provider events; they fail verification only when app identity is pinned.
	AppIdentityReasons []string
}

func eventLogFailure(reason string, eventCount int) EventLogVerification {
	return EventLogVerification{
		EventCount:         eventCount,
		Reasons:            []string{reason},
		AppIdentityReasons: []string{reason},
	}
}

// jsonNumber reads a JSON number the way JavaScript does (an out-of-range
// value is ±Inf, still a number). ok is false for any other JSON type.
func jsonNumber(raw json.RawMessage) (float64, bool) {
	s := string(bytes.Trim(raw, " \t\r\n"))
	if s == "" || !(s[0] == '-' || ('0' <= s[0] && s[0] <= '9')) {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		var numErr *strconv.NumError
		if errors.As(err, &numErr) && errors.Is(numErr.Err, strconv.ErrRange) {
			return f, true
		}
		return 0, false
	}
	return f, true
}

// jsonString reads a JSON string; ok is false for any other JSON type.
func jsonString(raw json.RawMessage) (string, bool) {
	if raw == nil {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func isJSONObject(raw json.RawMessage) bool {
	b := bytes.TrimLeft(raw, " \t\r\n")
	return len(b) > 0 && b[0] == '{'
}

// hexToBytesJS mirrors the SDK hexToBytes: ASCII-trimmed, case-insensitive,
// non-empty and of even length.
func hexToBytesJS(s string) []byte {
	clean := asciiLower(trimASCII(s))
	if clean == "" || len(clean)%2 != 0 || !isLowerHexString(clean) {
		return nil
	}
	b, err := hex.DecodeString(clean)
	if err != nil {
		return nil
	}
	return b
}

func isLowerHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// isLowerHex: lowercase hex of exactly length characters, or (length < 0)
// non-empty lowercase hex of even length.
func isLowerHex(s string, length int) bool {
	if length < 0 {
		if len(s) == 0 || len(s)%2 != 0 {
			return false
		}
	} else if len(s) != length {
		return false
	}
	return isLowerHexString(s)
}

// dstackEventDigest = SHA384(uint32le(event_type) || ":" || event || ":" || payload_bytes).
func dstackEventDigest(eventType float64, eventName, payloadHex string) []byte {
	if math.IsNaN(eventType) || math.IsInf(eventType, 0) || eventType != math.Trunc(eventType) || eventType < 0 || eventType > 0xffffffff {
		return nil
	}
	clean := trimASCII(payloadHex)
	var payload []byte
	if clean != "" {
		payload = hexToBytesJS(clean)
		if payload == nil {
			return nil
		}
	}
	h := sha512.New384()
	var le [4]byte
	binary.LittleEndian.PutUint32(le[:], uint32(eventType))
	h.Write(le[:])
	h.Write([]byte{':'})
	h.Write([]byte(eventName))
	h.Write([]byte{':'})
	h.Write(payload)
	return h.Sum(nil)
}

func eventDigestMatches(eventType json.RawMessage, eventName, payload string, digest []byte) bool {
	t, ok := jsonNumber(eventType)
	if !ok {
		return false
	}
	want := dstackEventDigest(t, eventName, payload)
	return want != nil && subtle.ConstantTimeCompare(want, digest) == 1
}

// ParseKeyProviderPayload decodes a dstack key-provider payload (hex of the
// UTF-8 JSON object {"name":"kms","id":"<hex>"}) to its lowercase id, or "".
func ParseKeyProviderPayload(payloadHex string) string {
	if !isLowerHex(payloadHex, -1) || len(payloadHex)/2 > maxKeyProviderPayloadBytes {
		return ""
	}
	b, err := hex.DecodeString(payloadHex)
	if err != nil || !utf8.Valid(b) {
		return ""
	}
	// TextDecoder("utf-8") drops one leading byte-order mark.
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	if !json.Valid(b) || !isJSONObject(b) {
		return ""
	}
	var rec map[string]json.RawMessage
	if err := json.Unmarshal(b, &rec); err != nil {
		return ""
	}
	name, ok := jsonString(rec["name"])
	if !ok || name != "kms" {
		return ""
	}
	id, ok := jsonString(rec["id"])
	if !ok || !isLowerHex(id, -1) {
		return ""
	}
	return id
}

// VerifyEventLog replays the TDX RTMR0-3 event log via SHA-384 against the
// DCAP-verified quote measurements, verifies the dstack `compose-hash` event
// digest, and reads the `app-id` and `key-provider` events
// (sdk/reference/APP-IDENTITY.md).
func VerifyEventLog(eventLogJSON string, m *TDXMeasurements) EventLogVerification {
	if m == nil {
		return eventLogFailure("cannot replay event_log without DCAP-verified quote measurements", 0)
	}
	if trimASCII(eventLogJSON) == "" {
		return eventLogFailure("event_log is missing from attestation bundle", 0)
	}
	if !json.Valid([]byte(eventLogJSON)) {
		return eventLogFailure("event_log is not valid JSON", 0)
	}
	var entries []json.RawMessage
	if b := bytes.TrimLeft([]byte(eventLogJSON), " \t\r\n"); b[0] != '[' || json.Unmarshal(b, &entries) != nil || len(entries) == 0 {
		return eventLogFailure("event_log must be a non-empty JSON array", 0)
	}
	if len(entries) > MaxEventLogEntries {
		return eventLogFailure(fmt.Sprintf("event_log exceeds maximum of %d entries", MaxEventLogEntries), len(entries))
	}

	var reasons, appReasons []string
	var acc [4][]byte
	for i := range acc {
		acc[i] = make([]byte, eventLogMeasurementByteSize)
	}

	var (
		composeHash               string
		composeHashCount          int
		composeHashDigestVerified bool
		appIDCount                int
		appIDCandidate            string
		keyProviderCount          int
		keyProviderCandidate      string
		instanceID                string
		osImageHash               string
		parseError                bool
	)

	for i, raw := range entries {
		var entry map[string]json.RawMessage
		if !isJSONObject(raw) || json.Unmarshal(raw, &entry) != nil {
			reasons = append(reasons, fmt.Sprintf("event_log[%d] must be a JSON object", i))
			parseError = true
			break
		}
		eventType := entry["event_type"]
		eventName, _ := jsonString(entry["event"])
		eventPayload := ""
		if p, ok := jsonString(entry["event_payload"]); ok {
			eventPayload = asciiLower(trimASCII(p))
		}

		imrF, ok := jsonNumber(entry["imr"])
		if !ok || math.IsInf(imrF, 0) || imrF != math.Trunc(imrF) || imrF < 0 || imrF > 3 {
			reasons = append(reasons, fmt.Sprintf("event_log[%d].imr must be an integer in [0, 3]", i))
			parseError = true
			break
		}
		imr := int(imrF)
		digestStr, ok := jsonString(entry["digest"])
		if !ok {
			reasons = append(reasons, fmt.Sprintf("event_log[%d].digest must be a string", i))
			parseError = true
			break
		}
		digest := hexToBytesJS(digestStr)
		if len(digest) != eventLogMeasurementByteSize {
			reasons = append(reasons, fmt.Sprintf("event_log[%d].digest must be %d hex characters", i, tdxMeasurementHexLen))
			parseError = true
			break
		}

		h := sha512.New384()
		h.Write(acc[imr])
		h.Write(digest)
		acc[imr] = h.Sum(nil)
		if imr != 3 {
			continue
		}

		// Rule 4: the replay binds only digests, so every RTMR3 entry's name and
		// payload must reproduce its digest; otherwise a served log could relabel
		// the OS image's events.
		if t, isNum := jsonNumber(eventType); !isNum || t != DstackRuntimeEventType {
			reasons = append(reasons, fmt.Sprintf("event_log[%d] RTMR3 event_type must be %d", i, DstackRuntimeEventType))
			continue
		}
		if eventPayload != "" && !isLowerHex(eventPayload, -1) {
			reasons = append(reasons, fmt.Sprintf("event_log[%d] RTMR3 event_payload must be hex", i))
			continue
		}
		if !eventDigestMatches(eventType, eventName, eventPayload, digest) {
			reasons = append(reasons, fmt.Sprintf("event_log[%d] RTMR3 digest does not match SHA-384(event_type:event:payload)", i))
			continue
		}

		switch eventName {
		case "compose-hash":
			composeHashCount++
			if !isLowerHex(eventPayload, composeHashHexLength) {
				reasons = append(reasons, "RTMR3 compose-hash event_payload must be 64 hex characters")
			} else {
				composeHash = eventPayload
				if _, isNum := jsonNumber(eventType); !isNum {
					reasons = append(reasons, "RTMR3 compose-hash event_type must be a number")
				} else if eventDigestMatches(eventType, eventName, eventPayload, digest) {
					composeHashDigestVerified = true
				} else {
					reasons = append(reasons, "RTMR3 compose-hash digest does not match SHA-384(event_type:event:payload)")
				}
			}
		case "app-id":
			appIDCount++
			if !isLowerHex(eventPayload, appIDHexLength) {
				appReasons = append(appReasons, "RTMR3 app-id event_payload must be 40 hex characters")
			} else if !eventDigestMatches(eventType, eventName, eventPayload, digest) {
				appReasons = append(appReasons, "RTMR3 app-id digest does not match SHA-384(event_type:event:payload)")
			} else {
				appIDCandidate = eventPayload
			}
		case "key-provider":
			keyProviderCount++
			if id := ParseKeyProviderPayload(eventPayload); id == "" {
				appReasons = append(appReasons, `RTMR3 key-provider event_payload must be hex of {"name":"kms","id":"<hex>"}`)
			} else if !eventDigestMatches(eventType, eventName, eventPayload, digest) {
				appReasons = append(appReasons, "RTMR3 key-provider digest does not match SHA-384(event_type:event:payload)")
			} else {
				keyProviderCandidate = id
			}
		case "instance-id":
			if isLowerHex(eventPayload, -1) && eventDigestMatches(eventType, eventName, eventPayload, digest) {
				instanceID = eventPayload
			}
		case "os-image-hash":
			if isLowerHex(eventPayload, osImageHashHexLength) && eventDigestMatches(eventType, eventName, eventPayload, digest) {
				osImageHash = eventPayload
			}
		}
	}

	if composeHashCount == 0 {
		reasons = append(reasons, "RTMR3 event_log is missing compose-hash event")
	} else if composeHashCount > 1 {
		reasons = append(reasons, "RTMR3 event_log contains multiple compose-hash events")
		composeHashDigestVerified = false
	}
	if appIDCount != 1 {
		appReasons = append(appReasons, fmt.Sprintf("RTMR3 event_log must contain exactly one app-id event (found %d)", appIDCount))
	}
	if keyProviderCount != 1 {
		appReasons = append(appReasons, fmt.Sprintf("RTMR3 event_log must contain exactly one key-provider event (found %d)", keyProviderCount))
	}

	out := EventLogVerification{EventCount: len(entries), ComposeHash: composeHash, ComposeHashDigestVerified: composeHashDigestVerified, InstanceID: instanceID, OSImageHash: osImageHash}
	allMatched := true
	for i := 0; i < 4; i++ {
		out.ReplayedRTMR[i] = hex.EncodeToString(acc[i])
		q := hexToBytesJS(m.RTMR(i))
		out.RTMRMatched[i] = len(q) == eventLogMeasurementByteSize && subtle.ConstantTimeCompare(acc[i], q) == 1
		if !out.RTMRMatched[i] {
			allMatched = false
			if !parseError {
				reasons = append(reasons, fmt.Sprintf("event_log SHA-384 replay for RTMR%d does not match signed TDX quote", i))
			}
		}
	}

	out.Verified = len(reasons) == 0 && allMatched && composeHashDigestVerified
	appID, keyProviderID := "", ""
	if appIDCount == 1 {
		appID = appIDCandidate
	}
	if keyProviderCount == 1 {
		keyProviderID = keyProviderCandidate
	}
	out.AppIdentityEventsVerified = out.Verified && appID != "" && keyProviderID != ""
	if out.Verified {
		out.AppID = appID
		out.KeyProviderID = keyProviderID
	}
	out.Reasons = reasons
	out.AppIdentityReasons = append(append([]string{}, reasons...), appReasons...)
	return out
}

var imageIdentityPins = []string{"expected_mrtd", "expected_rtmr0", "expected_rtmr1", "expected_rtmr2"}

// checkAppIdentity applies the app-identity rule (sdk/reference/APP-IDENTITY.md).
// The event log is replayed only when app identity is requested, so results
// without app-identity options are unchanged. matchedPins are the measurement
// pins that matched the DCAP-verified quote.
func checkAppIdentity(res *Result, bundle AttestationBundle, opts VerifyOptions, matchedPins map[string]bool, pass, fail func(name, detail string)) {
	wantAppID, wantKeyProvider := opts.ExpectedAppID, opts.ExpectedKeyProviderID
	if wantAppID == "" && wantKeyProvider == "" && !opts.RequireAppIdentity {
		return
	}
	appIDOK := wantAppID == "" || isLowerHex(wantAppID, appIDHexLength)
	keyProviderOK := wantKeyProvider == "" || isLowerHex(wantKeyProvider, -1)
	if !appIDOK {
		fail("expected_app_id", "expected app-id must be 40 lowercase hex characters")
	}
	if !keyProviderOK {
		fail("expected_key_provider_id", "expected key-provider id must be lowercase hex")
	}
	if !res.QuoteSignatureVerified || res.TDXMeasurements == nil {
		fail("event_log_replay", "app identity requires a DCAP-verified TDX quote bound to the served key")
	} else if appIDOK && keyProviderOK {
		ev := VerifyEventLog(bundle.EventLog, res.TDXMeasurements)
		res.AppID = ev.AppID
		res.KeyProviderID = ev.KeyProviderID
		if !ev.AppIdentityEventsVerified {
			for _, r := range ev.AppIdentityReasons {
				fail("event_log_replay", r)
			}
		} else {
			pass("event_log_replay", fmt.Sprintf("%d events replay to RTMR0-3; one digest-verified compose-hash, app-id and key-provider event in RTMR3", ev.EventCount))
			if wantAppID != "" {
				if subtle.ConstantTimeCompare([]byte(wantAppID), []byte(ev.AppID)) != 1 {
					fail("expected_app_id", "event_log app-id does not match expected app-id")
				} else {
					pass("expected_app_id", wantAppID)
				}
			}
			if wantKeyProvider != "" {
				if subtle.ConstantTimeCompare([]byte(wantKeyProvider), []byte(ev.KeyProviderID)) != 1 {
					fail("expected_key_provider_id", "event_log key-provider id does not match expected key-provider id")
				} else {
					pass("expected_key_provider_id", wantKeyProvider)
				}
			}
		}
		imagePinned := true
		for _, name := range imageIdentityPins {
			imagePinned = imagePinned && matchedPins[name]
		}
		res.AppIdentityPinned = imagePinned && ev.AppIdentityEventsVerified &&
			wantAppID != "" && wantKeyProvider != "" &&
			wantAppID == ev.AppID && wantKeyProvider == ev.KeyProviderID
	}
	if opts.RequireAppIdentity && !res.AppIdentityPinned {
		fail("require_app_identity", "app identity required but MRTD, RTMR0-2, app-id and key-provider id are not all pinned and matched")
	}
}
