package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider/verify/internal/tee"
)

func TestRunTEEReturnsValidAndInvalidExitCodes(t *testing.T) {
	keys := []byte("ohttp-cli-test-keys")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("cli-seccomp-v1"))
	var rd [tee.ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	quoteRaw := make([]byte, 48+520+64)
	quoteRaw[0] = 4
	copy(quoteRaw[48+520:], rd[:])

	bundle := tee.AttestationBundle{
		KeyID:           "ehbp-cli",
		OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		ConfinementHash: hex.EncodeToString(confSum[:]),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        hex.EncodeToString(quoteRaw),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(tee.KeysPath, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(keys)
	})
	mux.HandleFunc(tee.AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(bundle)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var out, errBuf bytes.Buffer
	code := runTEEWithClient([]string{
		"--url", srv.URL,
		"--expected-confinement-hash", hex.EncodeToString(confSum[:]),
		"--json",
	}, &out, &errBuf, srv.Client())
	if code != exitValid {
		t.Fatalf("exit = %d, want %d; stdout=%s stderr=%s", code, exitValid, out.String(), errBuf.String())
	}
	var parsed tee.Result
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal JSON output: %v", err)
	}
	if !parsed.Valid || parsed.Status != "VALID" {
		t.Fatalf("expected VALID JSON result, got %+v", parsed)
	}

	// Mismatched expected confinement hash -> exitInvalid (1)
	out.Reset()
	errBuf.Reset()
	code = runTEEWithClient([]string{
		"--url", srv.URL,
		"--expected-confinement-hash", "0000000000000000000000000000000000000000000000000000000000000000",
	}, &out, &errBuf, srv.Client())
	if code != exitInvalid {
		t.Fatalf("exit = %d, want %d on confinement mismatch", code, exitInvalid)
	}
}
