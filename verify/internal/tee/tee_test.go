package tee

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func makeSyntheticTDXQuoteHex(version uint16, teeType uint32, bodyType uint16, bodySize uint32, rd [ReportDataSize]byte) string {
	var raw []byte
	if version == 5 {
		raw = make([]byte, tdxQuoteHeaderSize+tdxQuoteV5BodyDescriptor+int(bodySize))
		binary.LittleEndian.PutUint16(raw[0:2], version)
		binary.LittleEndian.PutUint32(raw[4:8], teeType)
		binary.LittleEndian.PutUint16(raw[tdxQuoteHeaderSize:tdxQuoteHeaderSize+2], bodyType)
		binary.LittleEndian.PutUint32(raw[tdxQuoteHeaderSize+2:tdxQuoteHeaderSize+6], bodySize)
		if int(bodySize) >= tdxBodyReportDataOffset+ReportDataSize {
			copy(raw[tdxQuoteHeaderSize+tdxQuoteV5BodyDescriptor+tdxBodyReportDataOffset:], rd[:])
		}
	} else {
		raw = make([]byte, tdxQuoteHeaderSize+tdxV5BodySizeTD10)
		binary.LittleEndian.PutUint16(raw[0:2], version)
		binary.LittleEndian.PutUint32(raw[4:8], teeType)
		copy(raw[tdxQuoteHeaderSize+tdxBodyReportDataOffset:], rd[:])
	}
	return hex.EncodeToString(raw)
}

func TestVerifyValidTDXv4AndV5WithConfinement(t *testing.T) {
	keys := []byte{0x00, 0x2d, 0x01, 0x00, 0x20, 0xaa, 0xbb, 0xcc}
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("malibu-tee-seccomp-profile-v1"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	cases := []struct {
		ver      uint16
		bodyType uint16
		bodySize uint32
	}{
		{4, 0, tdxV5BodySizeTD10},
		{5, tdxV5BodyTypeTD10, tdxV5BodySizeTD10},
		{5, tdxV5BodyTypeTD15, tdxV5BodySizeTD15},
	}

	for _, tc := range cases {
		bundle := AttestationBundle{
			KeyID:           "ehbp-test-key",
			OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
			ReportDataHex:   hex.EncodeToString(rd[:]),
			ConfinementHash: hex.EncodeToString(confSum[:]),
			Boundary:        "tee",
			RAMOnlyKey:      true,
			Attested:        true,
			QuoteHex:        makeSyntheticTDXQuoteHex(tc.ver, tdxTeeTypeTDX, tc.bodyType, tc.bodySize, rd),
		}

		res := Verify(keys, bundle, VerifyOptions{
			AllowUnsignedQuote:      true, // synthetic quotes carry no Intel DCAP signature
			ExpectedConfinementHash: hex.EncodeToString(confSum[:]),
			RequireAttested:         true,
			RequireRAMOnlyKey:       true,
		})
		// Every required check passes, but an unsigned quote is not hardware
		// attestation, so the result is PARTIAL.
		if !res.Valid || res.Status != StatusPartial || len(res.Limitations) != 1 || res.Limitations[0] != LimitationNoDCAPQuote {
			t.Fatalf("v%d bodyType=%d expected PARTIAL (quote_not_dcap_verified), got %+v", tc.ver, tc.bodyType, res)
		}
		if res.QuoteVersion != int(tc.ver) {
			t.Fatalf("QuoteVersion = %d, want %d", res.QuoteVersion, tc.ver)
		}
		if res.QuoteSignatureVerified {
			t.Fatalf("synthetic unsigned quote must not report QuoteSignatureVerified")
		}
	}
}

func TestVerifyRejectsSGXTeeTypeBadV5BodyAndProxyBoundary(t *testing.T) {
	keys := []byte("ohttp-keys-payload")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("profile-a"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	// SGX tee_type=0 must be rejected
	sgxQuote := makeSyntheticTDXQuoteHex(4, 0x00000000, 0, tdxV5BodySizeTD10, rd)
	if _, _, err := ParseTDXQuoteReportData(sgxQuote); err == nil {
		t.Fatal("expected SGX tee_type=0 quote to be rejected")
	}

	// v5 SGX body_type=1 must be rejected
	v5SGX := makeSyntheticTDXQuoteHex(5, tdxTeeTypeTDX, 1, 384, rd)
	if _, _, err := ParseTDXQuoteReportData(v5SGX); err == nil {
		t.Fatal("expected v5 body_type=1 quote to be rejected")
	}

	// boundary="proxy" must be rejected when RequireAttested=true
	bundle := AttestationBundle{
		KeyID:           "ehbp-proxy",
		OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		ConfinementHash: hex.EncodeToString(confSum[:]),
		Boundary:        "proxy",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        makeSyntheticTDXQuoteHex(4, tdxTeeTypeTDX, 0, tdxV5BodySizeTD10, rd),
	}
	res := Verify(keys, bundle, VerifyOptions{RequireAttested: true, RequireRAMOnlyKey: true})
	if res.Valid {
		t.Fatalf("expected boundary=proxy to fail when RequireAttested=true, got %+v", res)
	}
}

func TestFetchAndVerifyBlocksRedirectsAndCleartextRemote(t *testing.T) {
	// Non-loopback http:// must fail closed
	if _, err := FetchAndVerify(context.Background(), nil, "http://api.malibu.tech", VerifyOptions{}); err == nil {
		t.Fatal("expected cleartext http:// for remote host to be rejected")
	}

	// Redirects must fail closed
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, err := FetchAndVerify(context.Background(), redirSrv.Client(), redirSrv.URL, VerifyOptions{}); err == nil {
		t.Fatal("expected HTTP redirect to be rejected")
	}

	// Valid loopback server with proper Content-Types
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
		QuoteHex:        makeSyntheticTDXQuoteHex(4, tdxTeeTypeTDX, 0, tdxV5BodySizeTD10, rd),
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
		AllowUnsignedQuote:      true, // synthetic quotes carry no Intel DCAP signature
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

func TestVerifyPinsModelWeightRootHashAndBinaryZDRProof(t *testing.T) {
	keys := []byte("ohttp-keys-weights-test")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("seccomp-weights"))
	weightSum := sha256.Sum256([]byte("dm-verity-root-v1"))
	proofSum := sha256.Sum256([]byte("binary-zdr-proof-v1"))
	var rd [ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	bundle := AttestationBundle{
		KeyID:                "ehbp-weights",
		OHTTPKeysSHA256:      hex.EncodeToString(keySum[:]),
		ReportDataHex:        hex.EncodeToString(rd[:]),
		ConfinementHash:      hex.EncodeToString(confSum[:]),
		ModelWeightRootHash:  hex.EncodeToString(weightSum[:]),
		BinaryZDRProofSHA256: hex.EncodeToString(proofSum[:]),
		Boundary:             "tee",
		RAMOnlyKey:           true,
		Attested:             true,
		QuoteHex:             makeSyntheticTDXQuoteHex(4, tdxTeeTypeTDX, 0, tdxV5BodySizeTD10, rd),
	}

	okRes := Verify(keys, bundle, VerifyOptions{
		AllowUnsignedQuote:      true, // synthetic quotes carry no Intel DCAP signature
		ExpectedWeightRootHash:  hex.EncodeToString(weightSum[:]),
		ExpectedBinaryProofHash: hex.EncodeToString(proofSum[:]),
		RequireAttested:         true,
		RequireRAMOnlyKey:       true,
	})
	if !okRes.Valid {
		t.Fatalf("expected VALID with matching weight & binary proof hashes, got %+v", okRes)
	}

	badWeightRes := Verify(keys, bundle, VerifyOptions{
		AllowUnsignedQuote:     true, // synthetic quotes carry no Intel DCAP signature
		ExpectedWeightRootHash: "0000000000000000000000000000000000000000000000000000000000000000",
		RequireAttested:        true,
	})
	if badWeightRes.Valid {
		t.Fatalf("expected INVALID on weight root hash mismatch, got %+v", badWeightRes)
	}

	badProofRes := Verify(keys, bundle, VerifyOptions{
		AllowUnsignedQuote:      true, // synthetic quotes carry no Intel DCAP signature
		ExpectedBinaryProofHash: "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		RequireAttested:         true,
	})
	if badProofRes.Valid {
		t.Fatalf("expected INVALID on binary ZDR proof mismatch, got %+v", badProofRes)
	}
}

func TestVerifyRequireAttestedFalseAcceptsProxyBundleWithoutQuote(t *testing.T) {
	keys := []byte("proxy-keys")
	sum := sha256.Sum256(keys)
	var rd [ReportDataSize]byte
	copy(rd[:32], sum[:])
	bundle := AttestationBundle{
		OHTTPKeysSHA256: hex.EncodeToString(sum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		Boundary:        "proxy",
	}
	// The default (DCAP required whenever a quote is checked) must not force a
	// quote onto an unattested bundle when attestation is not required.
	res := Verify(keys, bundle, VerifyOptions{})
	if !res.Valid || res.Status != StatusPartial || len(res.Limitations) != 1 || res.Limitations[0] != LimitationNoDCAPQuote {
		t.Fatalf("unattested proxy bundle: %+v", res)
	}
	if _, ok := checkByName(res, "tdx_quote_present"); ok {
		t.Fatal("quote check ran although no quote was required or present")
	}
}
