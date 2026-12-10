package prepaid

import (
	"bytes"
	"errors"
	"testing"
)

// Public BIP-39 test mnemonic ("abandon ... about", empty passphrase) derived to
// BIP-44 Tron external chain m/44'/195'/0'/0 (coin type 195 = TRX).
// Known Tron address at m/44'/195'/0'/0/0 is TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH.
const testTronBIP44XPub = "xpub6EuK4CZWW5urEHdwAVDdDw327danAtccFcrXYvgf1DHrPXRwErt36xStQ2PNhn4hpwzPbzJ8pJVpewgChRnSs59q5Ay61GCfQZKUe71gbLq"

// Official BIP-32 Test Vector 1 keys (publicly published in BIP-0032).
const (
	bip32Vec1MasterXPrv = "xprv9s21ZrQH143K3QTDL4LXw2F7HEK3wJUD2nW2nRk4stbPy6cq3jPPqjiChkVvvNKmPGJxWUtg6LnF5kejMRNNU3TGtRBeJgk33yuGBxrMPHi"
	bip32Vec1M0hXPub    = "xpub68Gmy5EdvgibQVfPdqkBBCHxA5htiqg55crXYuXoQRKfDBFA1WEjWgP6LHhwBZeNK1VTsfTFUHCdrfp1bgwQ9xv5ski8PX9rL2dZXvgGDnw"
	bip32Vec1M0h1XPub   = "xpub6ASuArnXKPbfEwhqN6e3mwBcDTgzisQN1wXN9BJcM47sSikHjJf3UFHKkNAWbWMiGj7Wf5uMash7SyYq527Hqck2AxYysAA7xmALppuCkwQ"
)

func TestTronHD_BIP32Vector1ChildPub(t *testing.T) {
	parent, err := ParseTronXPub(bip32Vec1M0hXPub)
	if err != nil {
		t.Fatalf("ParseTronXPub(m/0'): %v", err)
	}
	wantChild, err := ParseTronXPub(bip32Vec1M0h1XPub)
	if err != nil {
		t.Fatalf("ParseTronXPub(m/0'/1): %v", err)
	}
	gotChild, err := parent.DeriveChild(1)
	if err != nil {
		t.Fatalf("DeriveChild(1): %v", err)
	}
	if !bytes.Equal(gotChild.pubKey.SerializeCompressed(), wantChild.pubKey.SerializeCompressed()) {
		t.Fatalf("child pubkey mismatch: got %x, want %x", gotChild.pubKey.SerializeCompressed(), wantChild.pubKey.SerializeCompressed())
	}
	if gotChild.chainCode != wantChild.chainCode {
		t.Fatalf("child chaincode mismatch: got %x, want %x", gotChild.chainCode, wantChild.chainCode)
	}
}

func TestTronHD_BIP44KnownTronAddresses(t *testing.T) {
	hd, err := ParseTronXPub(testTronBIP44XPub)
	if err != nil {
		t.Fatalf("ParseTronXPub: %v", err)
	}
	// Verify m/44'/195'/0'/0/0 matches the well-known BIP-44 Tron vector.
	addr0, hex0, err := hd.DeriveAddress(0)
	if err != nil {
		t.Fatalf("DeriveAddress(0): %v", err)
	}
	const wantAddr0 = "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH"
	if addr0 != wantAddr0 {
		t.Fatalf("index 0 address = %q, want %q", addr0, wantAddr0)
	}
	hex20, err := TronAddressToHex20(addr0)
	if err != nil {
		t.Fatalf("TronAddressToHex20: %v", err)
	}
	if hex0 != "41"+hex20 {
		t.Fatalf("hex0 = %q, want 41+%q", hex0, hex20)
	}
	roundTrip, err := TronHex20ToBase58(hex20)
	if err != nil || roundTrip != wantAddr0 {
		t.Fatalf("TronHex20ToBase58 = (%q, %v), want %q", roundTrip, err, wantAddr0)
	}

	// Verify distinct deterministic addresses for indices 0, 1, 2.
	addr1, hex1, err := hd.DeriveAddress(1)
	if err != nil {
		t.Fatalf("DeriveAddress(1): %v", err)
	}
	addr2, hex2, err := hd.DeriveAddress(2)
	if err != nil {
		t.Fatalf("DeriveAddress(2): %v", err)
	}
	if addr1 == addr0 || addr2 == addr0 || addr2 == addr1 {
		t.Fatalf("derived addresses must be distinct: %q, %q, %q", addr0, addr1, addr2)
	}
	if hex1 == hex0 || hex2 == hex0 || hex2 == hex1 {
		t.Fatalf("derived hex addresses must be distinct")
	}
	// Determinism check.
	addr1Again, hex1Again, err := hd.DeriveAddress(1)
	if err != nil || addr1Again != addr1 || hex1Again != hex1 {
		t.Fatalf("non-deterministic derivation for index 1")
	}
}

func TestTronHD_USDTContractHex20(t *testing.T) {
	// Mainnet TRC-20 USDT contract TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t -> a614f803b6fd780986a42c78ec9c7f77e6ded13c.
	const usdtBase58 = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	const wantHex20 = "a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	got, err := TronAddressToHex20(usdtBase58)
	if err != nil {
		t.Fatalf("TronAddressToHex20: %v", err)
	}
	if got != wantHex20 {
		t.Fatalf("USDT hex20 = %q, want %q", got, wantHex20)
	}
	back, err := TronHex20ToBase58(got)
	if err != nil || back != usdtBase58 {
		t.Fatalf("round-trip = (%q, %v), want %q", back, err, usdtBase58)
	}
}

func TestTronHD_RejectsXPrvAndHardened(t *testing.T) {
	if _, err := ParseTronXPub(bip32Vec1MasterXPrv); !errors.Is(err, ErrTronXPrvForbidden) {
		t.Fatalf("ParseTronXPub(xprv) = %v, want ErrTronXPrvForbidden", err)
	}
	hd, err := ParseTronXPub(testTronBIP44XPub)
	if err != nil {
		t.Fatalf("ParseTronXPub: %v", err)
	}
	if _, err := hd.DeriveChild(0x80000000); !errors.Is(err, ErrTronHardenedChild) {
		t.Fatalf("DeriveChild(hardened) = %v, want ErrTronHardenedChild", err)
	}
}
