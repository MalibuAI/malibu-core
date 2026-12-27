package tee

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Shared files live under sdk/ and deploy/ at the repository root.
var repoRoot = filepath.Join("..", "..", "..")

type teeReferenceImage struct {
	MRTD  string `json:"mrtd"`
	RTMR0 string `json:"rtmr0"`
	RTMR1 string `json:"rtmr1"`
	RTMR2 string `json:"rtmr2"`
}

type teeReference struct {
	// Images is a list so a next image can be published ahead of an upgrade;
	// the preset pins Images[0].
	Images []teeReferenceImage `json:"images"`
	App    struct {
		AppID         string `json:"app_id"`
		KeyProviderID string `json:"key_provider_id"`
	} `json:"app"`
}

func loadReference(t *testing.T) teeReference {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "sdk", "reference", "malibu-tee-reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ref teeReference
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	if len(ref.Images) == 0 {
		t.Fatal("malibu-tee-reference.json has no images")
	}
	return ref
}

func TestMalibuReferenceConstantsMatchSharedFiles(t *testing.T) {
	ref := loadReference(t)
	kms, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "tee", "kms-key-provider-id.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, got, want string }{
		{"MalibuImageMRTD", MalibuImageMRTD, ref.Images[0].MRTD},
		{"MalibuImageRTMR0", MalibuImageRTMR0, ref.Images[0].RTMR0},
		{"MalibuImageRTMR1", MalibuImageRTMR1, ref.Images[0].RTMR1},
		{"MalibuImageRTMR2", MalibuImageRTMR2, ref.Images[0].RTMR2},
		{"MalibuAppID", MalibuAppID, ref.App.AppID},
		{"MalibuKeyProviderID", MalibuKeyProviderID, ref.App.KeyProviderID},
		{"reference key_provider_id vs deploy/tee/kms-key-provider-id.txt", ref.App.KeyProviderID, strings.TrimSpace(string(kms))},
	} {
		if c.got != c.want || c.got == "" {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	o := MalibuAppIdentityOptions()
	if !o.RequireAppIdentity || o.ExpectedMRTD != "" || o.ExpectedRTMR != ([4]string{}) ||
		o.ExpectedAppID != ref.App.AppID || o.ExpectedKeyProviderID != ref.App.KeyProviderID {
		t.Fatalf("MalibuAppIdentityOptions = %+v", o)
	}
	wantImages := make([]ImagePin, len(ref.Images))
	for i, img := range ref.Images {
		wantImages[i] = ImagePin{MRTD: img.MRTD, RTMR0: img.RTMR0, RTMR1: img.RTMR1, RTMR2: img.RTMR2}
	}
	gotImages := MalibuImages()
	if len(gotImages) != len(wantImages) {
		t.Fatalf("MalibuImages len = %d, want %d", len(gotImages), len(wantImages))
	}
	for i := range wantImages {
		if gotImages[i] != wantImages[i] || o.ExpectedImages[i] != wantImages[i] {
			t.Fatalf("image[%d]: MalibuImages=%+v opts=%+v want=%+v", i, gotImages[i], o.ExpectedImages[i], wantImages[i])
		}
	}
	// Mutating the returned slice must not affect subsequent calls.
	gotImages[0].MRTD = "00"
	if MalibuImages()[0].MRTD != ref.Images[0].MRTD {
		t.Fatal("MalibuImages returned an aliased slice")
	}
}

func TestExpectedImagesTupleMatchingAndPrecedence(t *testing.T) {
	ref := loadReference(t)
	small := ImagePin{MRTD: ref.Images[0].MRTD, RTMR0: ref.Images[0].RTMR0, RTMR1: ref.Images[0].RTMR1, RTMR2: ref.Images[0].RTMR2}
	medium := ImagePin{MRTD: ref.Images[1].MRTD, RTMR0: ref.Images[1].RTMR0, RTMR1: ref.Images[1].RTMR1, RTMR2: ref.Images[1].RTMR2}
	makeRes := func(img ImagePin) Result {
		return Result{
			QuoteSignatureVerified: true,
			TDXMeasurements: &TDXMeasurements{
				MRTD:  img.MRTD,
				RTMR0: img.RTMR0,
				RTMR1: img.RTMR1,
				RTMR2: img.RTMR2,
				RTMR3: strings.Repeat("ee", 48),
			},
		}
	}
	run := func(img ImagePin, opts VerifyOptions) (map[string]bool, Result) {
		res := makeRes(img)
		pass := func(name, detail string) {
			res.Checks = append(res.Checks, CheckResult{Name: name, Passed: true, Detail: detail})
		}
		fail := func(name, detail string) {
			res.Checks = append(res.Checks, CheckResult{Name: name, Passed: false, Detail: detail})
			res.Reasons = append(res.Reasons, detail)
		}
		matched := checkMeasurementPins(&res, opts, pass, fail)
		return matched, res
	}

	// Both reference entries match as full tuples.
	for name, img := range map[string]ImagePin{"tdx.small": small, "tdx.medium": medium} {
		matched, res := run(img, VerifyOptions{ExpectedImages: MalibuImages()})
		if len(res.Reasons) != 0 || !matched["expected_mrtd"] || !matched["expected_rtmr0"] || !matched["expected_rtmr1"] || !matched["expected_rtmr2"] {
			t.Fatalf("%s failed: matched=%v reasons=%v", name, matched, res.Reasons)
		}
	}

	// Unknown RTMR0 fails.
	unknown := medium
	unknown.RTMR0 = strings.Repeat("99", 48)
	if matched, res := run(unknown, VerifyOptions{ExpectedImages: MalibuImages()}); len(res.Reasons) == 0 || matched["expected_rtmr0"] {
		t.Fatalf("unknown RTMR0 passed: matched=%v reasons=%v", matched, res.Reasons)
	}

	// Hybrid cross-image tuples (MRTD from A + RTMR0 from B, and vice versa) fail.
	a := ImagePin{MRTD: strings.Repeat("11", 48), RTMR0: strings.Repeat("22", 48), RTMR1: small.RTMR1, RTMR2: small.RTMR2}
	b := ImagePin{MRTD: strings.Repeat("33", 48), RTMR0: strings.Repeat("44", 48), RTMR1: small.RTMR1, RTMR2: small.RTMR2}
	for name, hybrid := range map[string]ImagePin{
		"a_mrtd_b_rtmr0": {MRTD: a.MRTD, RTMR0: b.RTMR0, RTMR1: small.RTMR1, RTMR2: small.RTMR2},
		"b_mrtd_a_rtmr0": {MRTD: b.MRTD, RTMR0: a.RTMR0, RTMR1: small.RTMR1, RTMR2: small.RTMR2},
	} {
		if matched, res := run(hybrid, VerifyOptions{ExpectedImages: []ImagePin{a, b}}); len(res.Reasons) == 0 || len(matched) != 0 {
			t.Fatalf("hybrid %s passed: matched=%v reasons=%v", name, matched, res.Reasons)
		}
	}

	// Empty non-nil slice and malformed entries fail closed even alongside a valid entry.
	for name, imgs := range map[string][]ImagePin{
		"empty":     {},
		"malformed": {small, {MRTD: medium.MRTD, RTMR0: "abcd", RTMR1: medium.RTMR1, RTMR2: medium.RTMR2}},
	} {
		if matched, res := run(small, VerifyOptions{ExpectedImages: imgs}); len(res.Reasons) == 0 || len(matched) != 0 {
			t.Fatalf("%s expected_images passed: matched=%v reasons=%v", name, matched, res.Reasons)
		}
	}

	// Strict AND: ExpectedImages cannot bypass an explicit single-register override.
	matched, res := run(medium, VerifyOptions{
		ExpectedImages: MalibuImages(),
		ExpectedRTMR:   [4]string{small.RTMR0, "", "", ""},
	})
	if len(res.Reasons) == 0 || matched["expected_rtmr0"] {
		t.Fatalf("ExpectedImages bypassed explicit ExpectedRTMR[0]: matched=%v reasons=%v", matched, res.Reasons)
	}
	// Combined with matching RTMR3 sets CodeIdentityPinned.
	rtmr3 := strings.Repeat("ee", 48)
	matched, res = run(medium, VerifyOptions{
		ExpectedImages: MalibuImages(),
		ExpectedRTMR:   [4]string{"", "", "", rtmr3},
	})
	if len(res.Reasons) != 0 || !res.CodeIdentityPinned || !matched["expected_rtmr3"] {
		t.Fatalf("ExpectedImages + RTMR3 failed: matched=%v codePinned=%v reasons=%v", matched, res.CodeIdentityPinned, res.Reasons)
	}
}

type corpusMutation struct {
	Op    string `json:"op"`
	Event string `json:"event"`
	// Value is a string (set_payload, set_digest) or a number (set_event_type).
	Value json.RawMessage `json:"value"`
	To    string          `json:"to"`
	With  string          `json:"with"`
	IMR   *int            `json:"imr"`
	Index *int            `json:"index"`
}

func (m corpusMutation) stringValue(t *testing.T) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(m.Value, &s); err != nil {
		t.Fatalf("corpus %s value must be a string: %s", m.Op, m.Value)
	}
	return s
}

type corpusCase struct {
	Name      string           `json:"name"`
	Policy    map[string]any   `json:"policy"`
	Mutations []corpusMutation `json:"mutations"`
	Expect    struct {
		Valid             bool `json:"valid"`
		AppIdentityPinned bool `json:"app_identity_pinned"`
	} `json:"expect"`
}

type appIdentityCorpus struct {
	NowMS        int64             `json:"now_ms"`
	OHTTPKeysHex string            `json:"ohttp_keys_hex"`
	Bundle       AttestationBundle `json:"bundle"`
	Cases        []corpusCase      `json:"cases"`
}

func applyCorpusMutations(t *testing.T, b AttestationBundle, muts []corpusMutation) AttestationBundle {
	t.Helper()
	for _, m := range muts {
		if m.Op == "drop_event_log" {
			b.EventLog = ""
			continue
		}
		dec := json.NewDecoder(strings.NewReader(b.EventLog))
		dec.UseNumber()
		var entries []map[string]any
		if err := dec.Decode(&entries); err != nil {
			t.Fatal(err)
		}
		if m.Op == "set_digest" {
			if m.IMR == nil || m.Index == nil {
				t.Fatal("corpus set_digest needs imr and index")
			}
			var hits []int
			for i, e := range entries {
				if n, _ := e["imr"].(json.Number); n.String() == strconv.Itoa(*m.IMR) {
					hits = append(hits, i)
				}
			}
			if *m.Index < 0 || *m.Index >= len(hits) {
				t.Fatal("corpus set_digest targets a missing entry")
			}
			entries[hits[*m.Index]]["digest"] = m.stringValue(t)
			b.EventLog = marshalEntries(t, entries)
			continue
		}
		find := func(name string) int {
			for i, e := range entries {
				if n, _ := e["imr"].(json.Number); n.String() == "3" && e["event"] == name {
					return i
				}
			}
			return -1
		}
		i := find(m.Event)
		if i < 0 {
			t.Fatalf("corpus mutation targets missing event %s", m.Event)
		}
		switch m.Op {
		case "set_payload":
			entries[i]["event_payload"] = m.stringValue(t)
		case "rename":
			entries[i]["event"] = m.To
		case "set_event_type":
			entries[i]["event_type"] = json.Number(strings.TrimSpace(string(m.Value)))
		case "remove":
			entries = append(entries[:i], entries[i+1:]...)
		case "swap":
			j := find(m.With)
			if j < 0 {
				t.Fatalf("corpus swap targets missing event %s", m.With)
			}
			entries[i], entries[j] = entries[j], entries[i]
		default:
			t.Fatalf("unknown corpus op %s", m.Op)
		}
		b.EventLog = marshalEntries(t, entries)
	}
	return b
}

func marshalEntries(t *testing.T, entries []map[string]any) string {
	t.Helper()
	out, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func corpusOptions(t *testing.T, p map[string]any, ref teeReference, now time.Time) VerifyOptions {
	t.Helper()
	var o VerifyOptions
	if p["preset"] == "malibu" {
		o = MalibuAppIdentityOptions()
	}
	// '@ref' means the reference value for that field.
	refValues := map[string]string{
		"expected_app_id":          ref.App.AppID,
		"expected_key_provider_id": ref.App.KeyProviderID,
	}
	str := func(k string) (string, bool) {
		v, ok := p[k]
		if !ok {
			return "", false
		}
		s, _ := v.(string)
		if s == "@ref" {
			rv, known := refValues[k]
			if !known {
				t.Fatalf("corpus '@ref' has no reference value for %s", k)
			}
			s = rv
		}
		return s, true
	}
	if v, ok := str("expected_app_id"); ok {
		o.ExpectedAppID = v
	}
	if v, ok := str("expected_key_provider_id"); ok {
		o.ExpectedKeyProviderID = v
	}
	if v, ok := str("expected_mrtd"); ok {
		o.ExpectedMRTD = v
	}
	if v, ok := p["require_app_identity"]; ok {
		o.RequireAppIdentity, _ = v.(bool)
	}
	o.Now = now
	return o
}

func TestAppIdentityCorpus(t *testing.T) {
	ref := loadReference(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "sdk", "test-vectors", "tee-app-identity-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus appIdentityCorpus
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	keys, err := hex.DecodeString(corpus.OHTTPKeysHex)
	if err != nil {
		t.Fatal(err)
	}
	if len(corpus.Cases) == 0 {
		t.Fatal("empty corpus")
	}
	now := time.UnixMilli(corpus.NowMS).UTC()
	for _, c := range corpus.Cases {
		t.Run(c.Name, func(t *testing.T) {
			bundle := applyCorpusMutations(t, corpus.Bundle, c.Mutations)
			res := Verify(keys, bundle, corpusOptions(t, c.Policy, ref, now))
			if res.Valid != c.Expect.Valid {
				t.Fatalf("Valid = %v, want %v; reasons: %s", res.Valid, c.Expect.Valid, strings.Join(res.Reasons, "; "))
			}
			if res.AppIdentityPinned != c.Expect.AppIdentityPinned {
				t.Fatalf("AppIdentityPinned = %v, want %v", res.AppIdentityPinned, c.Expect.AppIdentityPinned)
			}
			if c.Name == "baseline" {
				if res.AppID != ref.App.AppID || res.KeyProviderID != ref.App.KeyProviderID {
					t.Fatalf("baseline AppID=%q KeyProviderID=%q", res.AppID, res.KeyProviderID)
				}
				if res.CodeIdentityPinned {
					t.Fatal("app identity must never claim exact code identity")
				}
				if res.Status != StatusPartial || !hasLimitation(res, LimitationCodeNotPinned) {
					t.Fatalf("baseline status=%s limitations=%v", res.Status, res.Limitations)
				}
			}
		})
	}

	// Without app-identity options the event log is not read: results are unchanged.
	bundle := corpus.Bundle
	res := Verify(keys, bundle, VerifyOptions{Now: now})
	if res.AppIdentityPinned || res.AppID != "" || res.KeyProviderID != "" {
		t.Fatalf("unrequested app identity leaked into result: %+v", res)
	}
	for _, ch := range res.Checks {
		if ch.Name == "event_log_replay" {
			t.Fatal("event log replayed without an app-identity request")
		}
	}
}

func hasLimitation(res Result, l string) bool {
	for _, x := range res.Limitations {
		if x == l {
			return true
		}
	}
	return false
}

const syntheticEventType = DstackRuntimeEventType

func digestFor(name, payloadHex string) []byte {
	p, _ := hex.DecodeString(payloadHex)
	var le [4]byte
	binary.LittleEndian.PutUint32(le[:], syntheticEventType)
	h := sha512.New384()
	h.Write(le[:])
	h.Write([]byte(":" + name + ":"))
	h.Write(p)
	return h.Sum(nil)
}

func extend(acc, d []byte) []byte {
	h := sha512.New384()
	h.Write(acc)
	h.Write(d)
	return h.Sum(nil)
}

func syntheticLog(t *testing.T, events [][2]string) (string, *TDXMeasurements) {
	t.Helper()
	zero := make([]byte, 48)
	r3 := zero
	var entries []map[string]any
	for _, e := range events {
		d := digestFor(e[0], e[1])
		r3 = extend(r3, d)
		entries = append(entries, map[string]any{"imr": 3, "event_type": syntheticEventType, "digest": hex.EncodeToString(d), "event": e[0], "event_payload": e[1]})
	}
	var others [3][]byte
	for i := 0; i < 3; i++ {
		d := sha512.Sum384([]byte("boot-" + string(rune('0'+i))))
		entries = append([]map[string]any{{"imr": 2 - i, "event_type": 1, "digest": hex.EncodeToString(d[:]), "event": "", "event_payload": ""}}, entries...)
		others[2-i] = extend(zero, d[:])
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	z := strings.Repeat("00", 48)
	return string(raw), &TDXMeasurements{
		MRTD: strings.Repeat("aa", 48), MRConfigID: z, MROwner: z, MROwnerConfig: z,
		RTMR0: hex.EncodeToString(others[0]), RTMR1: hex.EncodeToString(others[1]), RTMR2: hex.EncodeToString(others[2]), RTMR3: hex.EncodeToString(r3),
	}
}

func kpPayload(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

func TestEventLogExactlyOnceRule(t *testing.T) {
	kp := kpPayload(t, map[string]string{"name": "kms", "id": "abcd"})
	compose := strings.Repeat("11", 32)
	app := strings.Repeat("22", 20)

	t.Run("accepts exactly one of each", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}})
		ev := VerifyEventLog(js, m)
		if !ev.AppIdentityEventsVerified || ev.AppID != app || ev.KeyProviderID != "abcd" || ev.ComposeHash != compose {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a second app-id appended after boot even with a valid digest", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"app-id", strings.Repeat("33", 20)}})
		ev := VerifyEventLog(js, m)
		if !ev.Verified || ev.AppIdentityEventsVerified || ev.AppID != "" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a second key-provider", func(t *testing.T) {
		other := kpPayload(t, map[string]string{"name": "kms", "id": "ef01"})
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"key-provider", other}})
		ev := VerifyEventLog(js, m)
		if ev.AppIdentityEventsVerified || ev.KeyProviderID != "" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a missing key-provider", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}})
		ev := VerifyEventLog(js, m)
		if !ev.Verified || ev.AppIdentityEventsVerified {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a second compose-hash", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"compose-hash", compose}})
		ev := VerifyEventLog(js, m)
		if ev.Verified || ev.AppIdentityEventsVerified || ev.AppID != "" {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("replay mismatch fails", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}})
		m.RTMR1 = strings.Repeat("00", 48)
		ev := VerifyEventLog(js, m)
		if ev.Verified || ev.RTMRMatched[1] || !ev.RTMRMatched[3] {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("malformed logs", func(t *testing.T) {
		_, m := syntheticLog(t, [][2]string{{"compose-hash", compose}})
		for _, js := range []string{"", "  ", "{", "{}", "[]", "null", `[1]`, `[{"imr":4,"digest":""}]`, `[{"imr":0,"digest":"zz"}]`} {
			if ev := VerifyEventLog(js, m); ev.Verified || len(ev.Reasons) == 0 {
				t.Fatalf("%q: %+v", js, ev)
			}
		}
		if ev := VerifyEventLog("[]", nil); ev.Verified {
			t.Fatal("nil measurements")
		}
		big := "[" + strings.TrimSuffix(strings.Repeat(`{"imr":0},`, MaxEventLogEntries+1), ",") + "]"
		if ev := VerifyEventLog(big, m); ev.Verified || ev.EventCount != MaxEventLogEntries+1 || !strings.Contains(ev.Reasons[0], "exceeds maximum") {
			t.Fatalf("%+v", ev)
		}
	})
}

// TestEventLogRelabellingDefence mirrors sdk/js/test/app-identity.test.ts
// "relabelling defence (rule 4)".
func TestEventLogRelabellingDefence(t *testing.T) {
	kp := kpPayload(t, map[string]string{"name": "kms", "id": "abcd"})
	compose := strings.Repeat("11", 32)
	app := strings.Repeat("22", 20)
	decode := func(js string) []map[string]any {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(js))
		dec.UseNumber()
		var entries []map[string]any
		if err := dec.Decode(&entries); err != nil {
			t.Fatal(err)
		}
		return entries
	}
	firstIndex := func(entries []map[string]any, name string) int {
		for i, e := range entries {
			if e["event"] == name {
				return i
			}
		}
		t.Fatalf("no %s entry", name)
		return -1
	}

	t.Run("rejects a renamed OS app-id plus a forged appended one", func(t *testing.T) {
		// What an attacker on the reference image could serve: genuine events renamed,
		// forged identity events appended after boot. Digests of the renamed entries no
		// longer match their names, so the whole replay fails.
		js, m := syntheticLog(t, [][2]string{
			{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp},
			{"app-id", strings.Repeat("33", 20)}, {"key-provider", kpPayload(t, map[string]string{"name": "kms", "id": "ef01"})},
		})
		entries := decode(js)
		entries[firstIndex(entries, "app-id")]["event"] = "renamed-app-id"
		entries[firstIndex(entries, "key-provider")]["event"] = "renamed-key-provider"
		ev := VerifyEventLog(marshalEntries(t, entries), m)
		if ev.Verified || ev.AppIdentityEventsVerified || ev.AppID != "" || ev.KeyProviderID != "" {
			t.Fatalf("%+v", ev)
		}
		if !containsSubstring(ev.Reasons, "RTMR3 digest does not match") {
			t.Fatalf("reasons: %v", ev.Reasons)
		}
	})
	t.Run("rejects an RTMR3 entry with another event_type", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}})
		entries := decode(js)
		entries[len(entries)-1]["event_type"] = 1
		ev := VerifyEventLog(marshalEntries(t, entries), m)
		if ev.Verified || ev.AppIdentityEventsVerified || !containsSubstring(ev.Reasons, "RTMR3 event_type must be 134217729") {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a tampered payload of an unrelated RTMR3 event", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"system-ready", ""}})
		entries := decode(js)
		entries[firstIndex(entries, "system-ready")]["event_payload"] = "00"
		ev := VerifyEventLog(marshalEntries(t, entries), m)
		if ev.Verified || !containsSubstring(ev.Reasons, "RTMR3 digest does not match") {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("rejects a non-hex RTMR3 payload", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"system-ready", ""}})
		entries := decode(js)
		entries[firstIndex(entries, "system-ready")]["event_payload"] = "abc"
		ev := VerifyEventLog(marshalEntries(t, entries), m)
		if ev.Verified || !containsSubstring(ev.Reasons, "RTMR3 event_payload must be hex") {
			t.Fatalf("%+v", ev)
		}
	})
	t.Run("accepts an unrelated RTMR3 event with an empty payload", func(t *testing.T) {
		js, m := syntheticLog(t, [][2]string{{"app-id", app}, {"compose-hash", compose}, {"key-provider", kp}, {"system-ready", ""}})
		if ev := VerifyEventLog(js, m); !ev.Verified || !ev.AppIdentityEventsVerified {
			t.Fatalf("%+v", ev)
		}
	})
}

func containsSubstring(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestParseKeyProviderPayload(t *testing.T) {
	enc := func(v any) string { return kpPayload(t, v) }
	for _, c := range []struct{ in, want string }{
		{enc(map[string]string{"name": "kms", "id": "00ff"}), "00ff"},
		{enc(map[string]string{"name": "local", "id": "00ff"}), ""},
		{enc(map[string]string{"name": "kms", "id": "00FF"}), ""},
		{enc(map[string]string{"name": "kms", "id": "0"}), ""},
		{enc([]string{"kms", "00ff"}), ""},
		{enc(map[string]any{"name": "kms", "id": 1}), ""},
		{"zz", ""},
		{"ff", ""},
		{strings.ToUpper(enc(map[string]string{"name": "kms", "id": "00ff"})), ""},
		{"ef" + "bbbf" + enc(map[string]string{"name": "kms", "id": "00ff"}), "00ff"}, // TextDecoder drops a BOM
		{hex.EncodeToString(append([]byte(`{"name":"kms","id":"00ff","pad":"`), append(bytes.Repeat([]byte("x"), maxKeyProviderPayloadBytes), '"', '}')...)), ""},
	} {
		if got := ParseKeyProviderPayload(c.in); got != c.want {
			t.Errorf("ParseKeyProviderPayload(%.60s) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAppIdentityOptionsRequireDCAPQuote(t *testing.T) {
	// A bundle without a DCAP-verified quote cannot pin app identity.
	res := Verify([]byte("k"), AttestationBundle{}, VerifyOptions{ExpectedAppID: MalibuAppID})
	if res.Valid || res.AppIdentityPinned {
		t.Fatalf("%+v", res)
	}
	res = Verify([]byte("k"), AttestationBundle{}, VerifyOptions{ExpectedAppID: strings.ToUpper(MalibuAppID)})
	found := false
	for _, c := range res.Checks {
		found = found || (c.Name == "expected_app_id" && !c.Passed)
	}
	if !found {
		t.Fatalf("uppercase app-id pin accepted: %+v", res.Checks)
	}
}
