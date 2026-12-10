package tee

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDCAPDifferentialCorpus writes a mutation corpus and this verifier's
// outcome for each mutant, for the JavaScript verifier in MalibuAI/malibu to
// compare against (scripts/dcap-differential.mjs there). It only runs when
// DCAP_DIFF_OUT names an output directory:
//
//	DCAP_DIFF_OUT=/tmp/dcap-diff go test -run TestDCAPDifferentialCorpus ./internal/tee
//	node scripts/dcap-differential.mjs /tmp/dcap-diff   # in MalibuAI/malibu
//
// Mutants: every single-byte flip of a synthetic quote (synthetic root) and
// the real v5 quote (pinned Intel root), plus each '\n' replaced by \v, \f,
// space and \r. expected.txt lines are "<root> <file> <outcome>"; now.txt
// holds the verification time (RFC 3339).
func TestDCAPDifferentialCorpus(t *testing.T) {
	out := os.Getenv("DCAP_DIFF_OUT")
	if out == "" {
		t.Skip("set DCAP_DIFF_OUT to write the corpus")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	synth, err := parsePCKCert(readFixture(t, "synthetic/test_root.der.hex"))
	if err != nil {
		t.Fatal(err)
	}
	intel, err := pinnedIntelRoot()
	if err != nil {
		t.Fatal(err)
	}
	sources := []struct {
		name, root, file string
		cert             *pckCert
	}{
		{"synth", "synthetic", "synthetic/good.dat.hex", synth},
		{"v5", "intel", "tdx_v5_quote.dat.hex", intel},
	}
	var lines bytes.Buffer
	for _, src := range sources {
		base := readFixture(t, src.file)
		emit := func(name string, m []byte) {
			if err := os.WriteFile(filepath.Join(out, name+".bin"), m, 0o644); err != nil {
				t.Fatal(err)
			}
			outcome := "VALID"
			if _, err := verifyDCAPQuoteWithRoot(m, src.cert, dcapTestNow); err != nil {
				if outcome = DCAPErrorCode(err); outcome == "" {
					t.Fatalf("%s: uncoded error %v", name, err)
				}
			}
			fmt.Fprintf(&lines, "%s %s %s\n", src.root, name, outcome)
		}
		for i := range base {
			m := append([]byte(nil), base...)
			m[i] ^= 0x01
			emit(fmt.Sprintf("%s_flip%d", src.name, i), m)
			if base[i] == '\n' {
				for _, c := range []byte{'\v', '\f', ' ', '\r'} {
					m := append([]byte(nil), base...)
					m[i] = c
					emit(fmt.Sprintf("%s_nl%d_%d", src.name, i, c), m)
				}
			}
		}
	}
	// The generated vectors this run used, for the JS manifest run (hex, as
	// the committed fixtures are stored).
	for name, b := range generatedFixtures() {
		path := filepath.Join(out, "fixtures", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(hex.EncodeToString(b)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(out, "now.txt"), []byte(dcapTestNow.Format(time.RFC3339)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "expected.txt"), lines.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d mutants to %s", bytes.Count(lines.Bytes(), []byte("\n")), out)
}
