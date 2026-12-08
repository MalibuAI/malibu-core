package tee

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func makeSyntheticTDXQuoteHex(version uint16, rd [ReportDataSize]byte) string {
	var bodyOffset int
	if version == 5 {
		bodyOffset = tdxQuoteHeaderSize + tdxQuoteV5BodyDescriptor
	} else {
		bodyOffset = tdxQuoteHeaderSize
	}
	raw := make([]byte, bodyOffset+tdxBodyReportDataOffset+ReportDataSize)
	raw[0] = byte(version & 0xff)
	raw[1] = byte(version >> 8)
	copy(raw[bodyOffset+tdxBodyReportDataOffset:], rd[:])
	return hex.EncodeToString(raw)
}

func TestVerifyValidTDXv4AndV5WithConfinement(t *testing.T) {
	keys := []byte{0x00, 0x2d, 0x01, 0x00, 0x20, 0xaa, 0xbb, 0xcc}
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("malibu-tee-seccomp-profile-v1"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	for _, ver := range []uint16{4, 5} {
		bundle := AttestationBundle{
			KeyID:           "ehbp-test-key",
			OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
			ReportDataHex:   hex.EncodeToString(rd[:]),
			ConfinementHash: hex.EncodeToString(confSum[:]),
			Boundary:        "tee",
			RAMOnlyKey:      true,
			Attested:        true,
			QuoteHex:        makeSyntheticTDXQuoteHex(ver, rd),
		}

		res := Verify(keys, bundle, VerifyOptions{
			ExpectedConfinementHash: hex.EncodeToString(confSum[:]),
			RequireAttested:         true,
			RequireRAMOnlyKey:       true,
		})
		if !res.Valid || res.Status != "VALID" {
			t.Fatalf("v%d expected VALID, got %+v", ver, res)
		}
		if res.QuoteVersion != int(ver) {
			t.Fatalf("QuoteVersion = %d, want %d", res.QuoteVersion, ver)
		}
	}
}

func TestVerifyRejectsTamperedQuoteAndConfinement(t *testing.T) {
	keys := []byte("ohttp-keys-payload")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("profile-a"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	badRD := rd
	badRD[0] ^= 0xff

	bundle := AttestationBundle{
		KeyID:           "ehbp-bad",
		OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		ConfinementHash: hex.EncodeToString(confSum[:]),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        makeSyntheticTDXQuoteHex(4, badRD),
	}

	res := Verify(keys, bundle, VerifyOptions{RequireAttested: true, RequireRAMOnlyKey: true})
	if res.Valid || res.Status != "INVALID" {
		t.Fatalf("expected INVALID for tampered TDX quote, got %+v", res)
	}

	// Wrong expected confinement hash
	bundle.QuoteHex = makeSyntheticTDXQuoteHex(4, rd)
	wrongConf := sha256.Sum256([]byte("profile-b"))
	res2 := Verify(keys, bundle, VerifyOptions{
		ExpectedConfinementHash: hex.EncodeToString(wrongConf[:]),
		RequireAttested:         true,
	})
	if res2.Valid {
		t.Fatalf("expected INVALID for confinement hash mismatch, got %+v", res2)
	}
}

func TestFetchAndVerifyOverHTTP(t *testing.T) {
	keys := []byte("ohttp-keys-live-test")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("seccomp-live"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	bundle := AttestationBundle{
		KeyID:           "ehbp-live",
		OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		ConfinementHash: hex.EncodeToString(confSum[:]),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        makeSyntheticTDXQuoteHex(4, rd),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(KeysPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write(keys)
	})
	mux.HandleFunc(AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(bundle)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, err := FetchAndVerify(context.Background(), srv.Client(), srv.URL, VerifyOptions{
		ExpectedConfinementHash: hex.EncodeToString(confSum[:]),
		RequireAttested:         true,
		RequireRAMOnlyKey:       true,
	})
	if err != nil {
		t.Fatalf("FetchAndVerify: %v", err)
	}
	if !res.Valid {
		t.Fatalf("expected VALID, got %+v", res)
	}
}
