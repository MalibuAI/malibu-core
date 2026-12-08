package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider/verify/internal/tee"
)

func TestRunTEEReturnsValidInvalidAndUsageExitCodes(t *testing.T) {
	keys := []byte("ohttp-cli-test-keys")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("cli-seccomp-v1"))
	var rd [tee.ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	quoteRaw := make([]byte, 48+584)
	binary.LittleEndian.PutUint16(quoteRaw[0:2], 4)
	binary.LittleEndian.PutUint32(quoteRaw[4:8], 0x00000081)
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
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write(keys)
	})
	mux.HandleFunc(tee.AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
	if !parsed.Valid || parsed.Status != "VALID" || parsed.QuoteSignatureVerified {
		t.Fatalf("unexpected JSON result: %+v", parsed)
	}

	// Trailing positional arg must fail with exitUsage (64)
	out.Reset()
	errBuf.Reset()
	if code := runTEEWithClient([]string{"--url", srv.URL, "stray-arg"}, &out, &errBuf, srv.Client()); code != exitUsage {
		t.Fatalf("stray positional arg exit = %d, want %d", code, exitUsage)
	}

	// Malformed --expected-confinement-hash must fail with exitUsage (64)
	out.Reset()
	errBuf.Reset()
	if code := runTEEWithClient([]string{"--url", srv.URL, "--expected-confinement-hash", "not-hex"}, &out, &errBuf, srv.Client()); code != exitUsage {
		t.Fatalf("bad expected hash exit = %d, want %d", code, exitUsage)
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
