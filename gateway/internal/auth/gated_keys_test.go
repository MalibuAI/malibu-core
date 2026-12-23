package auth

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

func TestGatedMarkerFitsStoredPrefix(t *testing.T) {
	if GatedKeyPrefix != "mp_"+GatedKeyMarker || len(GatedKeyPrefix) != 12 {
		t.Fatalf("gated prefix %q must be mp_ plus a 9-character marker", GatedKeyPrefix)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9]+$`).MatchString(GatedKeyMarker) {
		t.Fatalf("marker %q must use key characters only", GatedKeyMarker)
	}
}

func TestGenerateGated(t *testing.T) {
	m := NewKeyManager("mp_", "hmac_sha256", "secret")
	k, summary, err := m.GenerateGated("acct")
	if err != nil {
		t.Fatal(err)
	}
	if !IsGatedKey(k) || len(k) != len(GatedKeyPrefix)+43 || summary.KeyHashPrefix != GatedKeyPrefix {
		t.Fatalf("gated key shape: len %d prefix %q", len(k), summary.KeyHashPrefix)
	}
	// The key validator, the support redaction pattern and the SDK key
	// pattern (sdk/js/src/proxy.ts MALIBU_KEY_RE) accept it.
	if !strings.HasPrefix(k, "mp_") || !regexp.MustCompile(`^mp_[A-Za-z0-9_-]{8,256}$`).MatchString(k) {
		t.Fatal("SDK key pattern rejects a gated key")
	}
	if _, _, err := NewKeyManager("xx_", "sha256", "").GenerateGated("acct"); err == nil {
		t.Fatal("gated key minted under another key prefix")
	}
}

// TestOrdinaryKeyNeverCarriesMarker forces the first random draw to encode to
// the marker and proves Generate draws again.
func TestOrdinaryKeyNeverCarriesMarker(t *testing.T) {
	marked, err := base64.RawURLEncoding.DecodeString(GatedKeyMarker + "AAA")
	if err != nil {
		t.Fatal(err)
	}
	first := append(append([]byte{}, marked...), make([]byte, 32-len(marked))...)
	draws := 0
	orig := randRead
	t.Cleanup(func() { randRead = orig })
	randRead = func(b []byte) (int, error) {
		draws++
		if len(b) == 32 && draws == 1 {
			return copy(b, first), nil
		}
		for i := range b {
			b[i] = 0x11
		}
		return len(b), nil
	}
	if !strings.HasPrefix(base64.RawURLEncoding.EncodeToString(first), GatedKeyMarker) {
		t.Fatal("test setup: first draw does not carry the marker")
	}
	m := NewKeyManager("mp_", "sha256", "")
	k, _, err := m.Generate("acct")
	if err != nil {
		t.Fatal(err)
	}
	if IsGatedKey(k) {
		t.Fatal("ordinary key carries the gated marker")
	}
	if draws < 2 {
		t.Fatalf("draws = %d; the marked draw was not discarded", draws)
	}

	// A random source that only ever yields the marker fails closed.
	randRead = func(b []byte) (int, error) {
		if len(b) == 32 {
			return copy(b, first), nil
		}
		return len(bytes.Repeat([]byte{1}, len(b))), nil
	}
	if _, _, err := m.Generate("acct"); err == nil {
		t.Fatal("Generate returned a key from a source that only yields the marker")
	}
}

func TestOrdinaryKeysAreNotGated(t *testing.T) {
	m := NewKeyManager("mp_", "sha256", "")
	for i := 0; i < 2000; i++ {
		k, _, err := m.Generate("acct")
		if err != nil {
			t.Fatal(err)
		}
		if IsGatedKey(k) {
			t.Fatal("ordinary key is gated")
		}
	}
}
