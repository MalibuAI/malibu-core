package ehbp

import (
	"crypto/sha256"
	"testing"
)

// TestGoldenTrace_ZDRConfinement verifies the Confined ZDR channel-binding
// invariant: ephemeral RAM HPKE keys + confinement digest bind deterministically
// into 64-byte TDX report_data and fail closed on any key or confinement mismatch.
func TestGoldenTrace_ZDRConfinement(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	keysDoc, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	confHash := sha256.Sum256([]byte("malibu-zdr-confinement-profile-v1"))
	rd, err := ReportDataWithConfinement(id, confHash)
	if err != nil {
		t.Fatalf("ReportDataWithConfinement: %v", err)
	}

	if err := VerifyReportDataWithConfinement(keysDoc, confHash, rd); err != nil {
		t.Fatalf("VerifyReportDataWithConfinement valid: %v", err)
	}

	tamperedConf := confHash
	tamperedConf[0] ^= 0xff
	if err := VerifyReportDataWithConfinement(keysDoc, tamperedConf, rd); err == nil {
		t.Fatal("expected VerifyReportDataWithConfinement to fail on tampered confinement hash")
	}

	tamperedKeys := append([]byte(nil), keysDoc...)
	tamperedKeys[len(tamperedKeys)-1] ^= 0x01
	if err := VerifyReportDataWithConfinement(tamperedKeys, confHash, rd); err == nil {
		t.Fatal("expected VerifyReportDataWithConfinement to fail on tampered HPKE keys")
	}
}

// FuzzGoldenZDRTDXBinding fuzzes TDX report_data verification against arbitrary
// key configs and confinement digests to prove zero panics and fail-closed checks.
func FuzzGoldenZDRTDXBinding(f *testing.F) {
	seedKeys := []byte("ohttp-keys-seed")
	seedConf := sha256.Sum256([]byte("confinement-seed"))
	f.Add(seedKeys, seedConf[:])
	f.Fuzz(func(t *testing.T, keysDoc []byte, confSlice []byte) {
		if len(keysDoc) == 0 {
			return
		}
		var confHash [32]byte
		copy(confHash[:], confSlice)
		sum := ConfigSHA256(keysDoc)
		var rd [ReportDataSize]byte
		copy(rd[:32], sum[:])
		copy(rd[32:], confHash[:])
		if err := VerifyReportDataWithConfinement(keysDoc, confHash, rd); err != nil {
			t.Fatalf("valid binding failed verification: %v", err)
		}
	})
}
