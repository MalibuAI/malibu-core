package prepaid

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/payout"
	"golang.org/x/crypto/sha3"
)

func TestBaseHD_BIP32Vector1ChildAndEVMAddress(t *testing.T) {
	parent, err := ParseBaseXPub(bip32Vec1M0hXPub)
	if err != nil {
		t.Fatalf("ParseBaseXPub(m/0'): %v", err)
	}
	wantChild, err := ParseBaseXPub(bip32Vec1M0h1XPub)
	if err != nil {
		t.Fatalf("ParseBaseXPub(m/0'/1): %v", err)
	}
	gotChild, err := parent.DeriveChild(1)
	if err != nil {
		t.Fatalf("DeriveChild(1): %v", err)
	}
	if !bytes.Equal(gotChild.hd.pubKey.SerializeCompressed(), wantChild.hd.pubKey.SerializeCompressed()) {
		t.Fatalf("child pubkey mismatch")
	}

	uncompressed := wantChild.hd.pubKey.SerializeUncompressed()
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(uncompressed[1:])
	wantLower := "0x" + hex.EncodeToString(h.Sum(nil)[12:32])
	wantEIP55, err := payout.ParseAndCanonicalizeEIP55(wantLower)
	if err != nil {
		t.Fatalf("ParseAndCanonicalizeEIP55: %v", err)
	}

	gotEIP55, gotLower, err := parent.DeriveAddress(1)
	if err != nil {
		t.Fatalf("DeriveAddress(1): %v", err)
	}
	if gotEIP55 != wantEIP55 || gotLower != wantLower {
		t.Fatalf("DeriveAddress(1) = (%q, %q), want (%q, %q)", gotEIP55, gotLower, wantEIP55, wantLower)
	}
	if !strings.HasPrefix(gotEIP55, "0x") || len(gotEIP55) != 42 {
		t.Fatalf("invalid EVM address format %q", gotEIP55)
	}

	// Deterministic and distinct across sequential indices 0, 1, 2.
	addr0, lower0, err := parent.DeriveAddress(0)
	if err != nil {
		t.Fatalf("DeriveAddress(0): %v", err)
	}
	addr2, lower2, err := parent.DeriveAddress(2)
	if err != nil {
		t.Fatalf("DeriveAddress(2): %v", err)
	}
	if lower0 == gotLower || lower2 == gotLower || lower0 == lower2 {
		t.Fatalf("derived addresses must be distinct: %q, %q, %q", addr0, gotEIP55, addr2)
	}
	againEIP55, againLower, err := parent.DeriveAddress(1)
	if err != nil || againEIP55 != gotEIP55 || againLower != gotLower {
		t.Fatalf("non-deterministic derivation for index 1")
	}
}

func TestBaseHD_RejectsXPrvAndHardened(t *testing.T) {
	if _, err := ParseBaseXPub(bip32Vec1MasterXPrv); !errors.Is(err, ErrBaseXPrvForbidden) {
		t.Fatalf("ParseBaseXPub(xprv) = %v, want ErrBaseXPrvForbidden", err)
	}
	hd, err := ParseBaseXPub(bip32Vec1M0hXPub)
	if err != nil {
		t.Fatalf("ParseBaseXPub: %v", err)
	}
	if _, err := hd.DeriveChild(0x80000000); !errors.Is(err, ErrBaseHardenedChild) {
		t.Fatalf("DeriveChild(hardened) = %v, want ErrBaseHardenedChild", err)
	}
}

func TestBaseHD_SameKeyMaterialVsTron(t *testing.T) {
	base, err := ParseBaseXPub(bip32Vec1M0hXPub)
	if err != nil {
		t.Fatalf("ParseBaseXPub: %v", err)
	}
	tronSame, err := ParseTronXPub(bip32Vec1M0hXPub)
	if err != nil {
		t.Fatalf("ParseTronXPub(same): %v", err)
	}
	if !base.SameKeyMaterial(tronSame) {
		t.Fatal("expected SameKeyMaterial == true for identical xpub")
	}
	tronOther, err := ParseTronXPub(bip32Vec1M0h1XPub)
	if err != nil {
		t.Fatalf("ParseTronXPub(other): %v", err)
	}
	if base.SameKeyMaterial(tronOther) {
		t.Fatal("expected SameKeyMaterial == false for distinct xpub")
	}
	if base.SameKeyMaterial(nil) {
		t.Fatal("expected SameKeyMaterial(nil) == false")
	}
}
