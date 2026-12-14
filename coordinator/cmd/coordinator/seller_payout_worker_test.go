package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/routedbilling"
	"github.com/rs/zerolog"
)

func sellerWorkerTestCfg(t *testing.T, treasury string) *config.Config {
	t.Helper()
	c := &config.Config{}
	c.Payout.Enabled = true
	c.Payout.SellerWorker.Enabled = true
	c.Payout.Security.RPCURLPrimary, c.Payout.Security.RPCURLSecondary = "https://rpc1.example.invalid", "https://rpc2.example.invalid"
	c.Payout.Tuning.RPCURLPrimaryPinSPKI, c.Payout.Tuning.RPCURLSecondaryPinSPKI = strings.Repeat("a", 64), strings.Repeat("b", 64)
	c.Payout.Security.HotWalletAddress = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	c.Payout.Security.SellerTreasuryAddress = treasury
	return c
}

func TestSellerPayoutRuntimeSignerGate(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	addr, err := payout.WalletAddressForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := payout.NewLocalFileSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(config.PayoutConfig) (payout.Signer, error) { return signer, nil }
	rt := resolveSellerPayoutRuntime(sellerWorkerTestCfg(t, addr), zerolog.Nop(), ok)
	if rt.verifier == nil || rt.signer == nil || rt.treasury != addr || len(rt.rpcs) != 2 {
		t.Fatalf("matching signer must enable runtime: %+v", rt)
	}
	other := "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	for name, tc := range map[string]struct {
		treasury string
		load     sellerSignerLoader
	}{
		"mismatch":   {other, ok},
		"load_error": {addr, func(config.PayoutConfig) (payout.Signer, error) { return nil, errors.New("boom") }},
		"nil_signer": {addr, func(config.PayoutConfig) (payout.Signer, error) { return nil, nil }},
		"nil_loader": {addr, nil},
	} {
		rt := resolveSellerPayoutRuntime(sellerWorkerTestCfg(t, tc.treasury), zerolog.Nop(), tc.load)
		if rt.verifier != nil || rt.signer != nil || rt.rpcs != nil {
			t.Fatalf("%s: must fail closed: %+v", name, rt)
		}
	}
	// Treasury equal to the provider hot wallet never loads a signer.
	c := sellerWorkerTestCfg(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
	called := false
	rt = resolveSellerPayoutRuntime(c, zerolog.Nop(), func(config.PayoutConfig) (payout.Signer, error) { called = true; return signer, nil })
	if rt.verifier != nil || rt.signer != nil || called {
		t.Fatalf("hot wallet treasury must fail closed without loading: %+v called=%v", rt, called)
	}
	// Worker disabled: routes keep working, no signer is loaded.
	c = sellerWorkerTestCfg(t, addr)
	c.Payout.SellerWorker.Enabled = false
	rt = resolveSellerPayoutRuntime(c, zerolog.Nop(), func(config.PayoutConfig) (payout.Signer, error) { t.Fatal("loader called"); return nil, nil })
	if rt.verifier == nil || rt.signer != nil {
		t.Fatalf("worker disabled: %+v", rt)
	}
	// Seller worker alone, provider payouts off: verifier, signer and routes all run.
	c = sellerWorkerTestCfg(t, addr)
	c.Payout.Enabled = false
	rt = resolveSellerPayoutRuntime(c, zerolog.Nop(), ok)
	if rt.verifier == nil || rt.signer == nil || len(rt.rpcs) != 2 {
		t.Fatalf("seller worker must not depend on payout.enabled: %+v", rt)
	}
	if _, wrapped := sellerLedgerForRoutes(c, &billing.Store{}).(workerOwnedSellerLedger); !wrapped {
		t.Fatal("worker-owned routes must not depend on payout.enabled")
	}
	// Both off: nothing seller-side runs.
	c.Payout.SellerWorker.Enabled = false
	if rt = resolveSellerPayoutRuntime(c, zerolog.Nop(), ok); rt.verifier != nil {
		t.Fatalf("seller payouts off must stay off: %+v", rt)
	}
}

func TestStartSellerPayoutWorkerRefusesSelfSubmitNonceCollision(t *testing.T) {
	req, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer req.Close()
	store, err := billing.NewStore(req.DB())
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x11}, 32)
	addr, _ := payout.WalletAddressForKey(key)
	signer, _ := payout.NewLocalFileSignerFromKey(key)
	c := sellerWorkerTestCfg(t, addr)
	c.Payout.Enabled, c.Payout.SellerWorker.InitialNonce = false, 5
	if _, err := req.DB().Exec(`INSERT INTO seller_payouts (payout_id,seller_account_id,payout_address,treasury_address,amount_credits,min_block_number,status,mode,tx_hash,tx_nonce,requested_at_utc,updated_at_utc) VALUES ('x','s','0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B',?,1000000,10,'submitted','self_submit',?,5,'t','t')`, strings.ToLower(addr), "0x"+strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	rt := resolveSellerPayoutRuntime(c, zerolog.Nop(), func(config.PayoutConfig) (payout.Signer, error) { return signer, nil })
	if rt.verifier == nil {
		t.Fatal("runtime must resolve before the collision check")
	}
	if done := startSellerPayoutWorker(context.Background(), c, store, &rt, zerolog.New(&logs)); done != nil || rt.verifier != nil {
		t.Fatal("self_submit nonce collision must keep the worker off and the routes 503")
	}
	if !strings.Contains(logs.String(), `"payout_seller_nonce_mismatch"`) || !strings.Contains(logs.String(), `"PAGE"`) {
		t.Fatalf("collision must page: %s", logs.String())
	}
	// The startup check never compares with the chain and never stops the
	// daemon: a floor above every nonce (even above the chain's, the "floor
	// too high" state) only raises next, so the worker starts while paused.
	ctx := context.Background()
	if _, err := store.SetSellerWorkerPaused(ctx, addr, true, "ops", "sweep", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RaiseSellerTreasuryNonceFloor(ctx, addr, 1_000, "ops", "sweep", time.Now()); err != nil {
		t.Fatal(err)
	}
	rt = resolveSellerPayoutRuntime(c, zerolog.Nop(), func(config.PayoutConfig) (payout.Signer, error) { return signer, nil })
	run, cancel := context.WithCancel(ctx)
	var logs2 bytes.Buffer
	done := startSellerPayoutWorker(run, c, store, &rt, zerolog.New(&logs2))
	cancel() // paused, no sponsored rows: the first tick makes no RPC call
	if done == nil || rt.verifier == nil {
		t.Fatalf("a raised floor must clear the self_submit collision and start the worker: %s", logs2.String())
	}
	<-done
}

func TestLoadSellerTreasurySigner(t *testing.T) {
	dir := t.TempDir()
	key, kek, other := bytes.Repeat([]byte{0x22}, 32), bytes.Repeat([]byte{0x33}, 32), bytes.Repeat([]byte{0x44}, 32)
	enc, err := payout.EncryptWalletKey(key, kek)
	if err != nil {
		t.Fatal(err)
	}
	wallet := filepath.Join(dir, "seller.wallet")
	if err := os.WriteFile(wallet, []byte(enc), 0o600); err != nil {
		t.Fatal(err)
	}
	want, _ := payout.WalletAddressForKey(key)
	p := config.PayoutConfig{}
	p.Security.SellerTreasuryWalletPath, p.Security.SellerTreasuryWalletOnDiskHex = wallet, true
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv(sellerTreasuryKEKEnv, "")
	t.Setenv("MACPROVIDER_PAYOUT_WALLET_KEK", hex.EncodeToString(kek))
	if _, err := loadSellerTreasurySigner(p); err == nil {
		t.Fatal("provider KEK env must not unlock the seller treasury wallet")
	}
	t.Setenv(sellerTreasuryKEKEnv, hex.EncodeToString(kek))
	if _, err := loadSellerTreasurySigner(p); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("shared provider/seller KEK must be refused: %v", err)
	}
	if os.Getenv(sellerTreasuryKEKEnv) != "" {
		t.Fatal("seller KEK env must be cleared after reading")
	}
	t.Setenv("MACPROVIDER_PAYOUT_WALLET_KEK", hex.EncodeToString(other))
	t.Setenv(sellerTreasuryKEKEnv, hex.EncodeToString(kek))
	s, err := loadSellerTreasurySigner(p)
	if err != nil || s.FromAddress() != want {
		t.Fatalf("env KEK: %v %v", s, err)
	}
	cred := t.TempDir()
	if err := os.WriteFile(filepath.Join(cred, sellerTreasuryKEKCredential), kek, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", cred)
	if s, err := loadSellerTreasurySigner(p); err != nil || s.FromAddress() != want {
		t.Fatalf("credential KEK: %v %v", s, err)
	}
	link := filepath.Join(dir, "provider.wallet")
	if err := os.Symlink(wallet, link); err != nil {
		t.Fatal(err)
	}
	for _, prov := range []string{wallet, link} {
		p.Security.EncryptedWalletPath = prov
		if _, err := loadSellerTreasurySigner(p); err == nil {
			t.Fatalf("provider wallet file reuse must be refused (%s)", prov)
		}
	}
	p.Security.EncryptedWalletPath = ""
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("MACPROVIDER_PAYOUT_WALLET_KEK", "")
	t.Setenv(sellerTreasuryKEKEnv, hex.EncodeToString(kek))
	if _, err := loadSellerTreasurySigner(p); err != nil {
		t.Fatalf("provider payouts off: no provider KEK is fine: %v", err)
	}
	p.Enabled = true
	t.Setenv(sellerTreasuryKEKEnv, hex.EncodeToString(kek))
	if _, err := loadSellerTreasurySigner(p); err == nil || !strings.Contains(err.Error(), "provider payout KEK unreadable") {
		t.Fatalf("provider payouts on with unreadable provider KEK must fail closed: %v", err)
	}
	p.Security.DevMode = true
	t.Setenv(sellerTreasuryKEKEnv, hex.EncodeToString(kek))
	if _, err := loadSellerTreasurySigner(p); err != nil {
		t.Fatalf("dev-mode provider signer has no KEK to compare: %v", err)
	}
	p.Security.SellerTreasuryWalletPath = ""
	if _, err := loadSellerTreasurySigner(p); err == nil {
		t.Fatal("empty path must be refused")
	}
	if done := startSellerPayoutWorker(context.Background(), &config.Config{}, nil, &sellerPayoutRuntime{}, zerolog.Nop()); done != nil {
		t.Fatal("disabled worker must not start")
	}
	on := &config.Config{}
	on.Payout.SellerWorker.Enabled = true
	rt := &sellerPayoutRuntime{verifier: &payout.BaseTransferVerifier{}}
	if done := startSellerPayoutWorker(context.Background(), on, nil, rt, zerolog.Nop()); done != nil || rt.verifier != nil {
		t.Fatal("enabled worker that cannot start must clear the verifier (routes 503)")
	}
	waitSellerPayoutWorker(nil, time.Millisecond)
}

func TestSellerLedgerForRoutesWorkerOwnsSubmissions(t *testing.T) {
	c := &config.Config{}
	store := &billing.Store{}
	if got := sellerLedgerForRoutes(c, store); got != routedbilling.Store(store) {
		t.Fatal("worker disabled must expose the plain store")
	}
	c.Payout.Enabled, c.Payout.SellerWorker.Enabled = true, true
	l, ok := sellerLedgerForRoutes(c, store).(workerOwnedSellerLedger)
	if !ok {
		t.Fatal("worker enabled must wrap the store")
	}
	ctx, now := context.Background(), time.Now()
	if _, err := l.MarkSellerPayoutSubmitted(ctx, "p", "0x"+strings.Repeat("d", 64), 1<<40, now); !errors.Is(err, billing.ErrSellerPayoutStateInvalid) {
		t.Fatal(err)
	}
	if _, err := l.FailSellerPayoutAndRelease(ctx, "p", "x", now); !errors.Is(err, billing.ErrSellerPayoutStateInvalid) {
		t.Fatal(err)
	}
	if _, err := l.RequestSellerPayout(ctx, billing.SellerPayoutRequest{Mode: "self_submit"}); !errors.Is(err, billing.ErrSellerLedgerInvalid) {
		t.Fatal(err)
	}
}

func TestResolvePayoutKEKFormats(t *testing.T) {
	kek := bytes.Repeat([]byte{0x5a}, 32)
	dir := t.TempDir()
	cred := filepath.Join(dir, "payout-wallet-kek")
	for name, tc := range map[string]struct {
		file, env string
		ok        bool
	}{
		"raw_credential":        {file: string(kek), ok: true},
		"hex_credential":        {file: hex.EncodeToString(kek) + "\n", ok: true},
		"bad_credential_no_env": {file: "short", env: hex.EncodeToString(kek)},
		"no_credential_env_hex": {env: hex.EncodeToString(kek), ok: true},
		"env_wrong_length":      {env: "abcd"},
		"env_not_hex":           {env: "zz"},
		"nothing":               {},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(cred)
			if tc.file != "" {
				if err := os.WriteFile(cred, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CREDENTIALS_DIRECTORY", dir)
			t.Setenv("MACPROVIDER_PAYOUT_WALLET_KEK", tc.env)
			got, err := resolvePayoutKEK()
			if tc.ok != (err == nil) || (tc.ok && !bytes.Equal(got, kek)) {
				t.Fatalf("resolvePayoutKEK = %x, %v (want ok=%v)", got, err, tc.ok)
			}
		})
	}
}
