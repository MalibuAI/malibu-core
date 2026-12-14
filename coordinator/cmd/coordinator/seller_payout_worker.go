package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/rs/zerolog"
)

const (
	sellerTreasuryKEKCredential = "seller-treasury-wallet-kek"
	sellerTreasuryKEKEnv        = "MACPROVIDER_SELLER_TREASURY_WALLET_KEK"
)

// loadSellerTreasurySigner decrypts the dedicated seller treasury wallet. It
// has no dev-mode path and refuses the provider wallet file or KEK.
func loadSellerTreasurySigner(p config.PayoutConfig) (payout.Signer, error) {
	path := strings.TrimSpace(p.Security.SellerTreasuryWalletPath)
	if path == "" {
		return nil, errors.New("seller_treasury_wallet_path is not set")
	}
	if prov := strings.TrimSpace(p.Security.EncryptedWalletPath); prov != "" {
		a, errA := os.Stat(path)
		b, errB := os.Stat(prov)
		if filepath.Clean(path) == filepath.Clean(prov) || (errA == nil && errB == nil && os.SameFile(a, b)) {
			return nil, errors.New("seller treasury wallet must not be the provider wallet file")
		}
	}
	kek, err := resolveKEK(sellerTreasuryKEKCredential, sellerTreasuryKEKEnv, "seller treasury")
	_ = os.Unsetenv(sellerTreasuryKEKEnv)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(kek)
	// With provider payouts on (production signer) the provider KEK must be
	// readable so the disjointness check can never be skipped.
	prov, perr := resolvePayoutKEK()
	if perr != nil && p.Enabled && !p.Security.DevMode {
		return nil, fmt.Errorf("seller treasury: provider payout KEK unreadable, cannot prove the KEKs differ: %w", perr)
	}
	if perr == nil {
		same := subtle.ConstantTimeCompare(prov, kek) == 1
		zeroBytes(prov)
		if same {
			return nil, errors.New("seller treasury KEK must differ from the provider payout KEK")
		}
	}
	return payout.LoadLocalFileSigner(payout.EncryptedWalletFile{Path: path, OnDiskHex: p.Security.SellerTreasuryWalletOnDiskHex}, kek)
}

// resolveKEK reads a 32-byte AES-256 KEK from systemd LoadCredential=<cred>
// (raw 32 bytes or 64 hex chars) or the hex-encoded env fallback. It backs
// both the provider (resolvePayoutKEK) and seller treasury signers.
func resolveKEK(cred, env, label string) ([]byte, error) {
	if credDir := os.Getenv("CREDENTIALS_DIRECTORY"); credDir != "" {
		candidate := filepath.Join(credDir, cred)
		if buf, err := os.ReadFile(candidate); err == nil {
			if len(buf) == 32 {
				return buf, nil
			}
			decoded, decErr := hexDecode(strings.TrimSpace(string(buf)))
			for i := range buf {
				buf[i] = 0
			}
			if decErr == nil && len(decoded) == 32 {
				return decoded, nil
			}
			return nil, fmt.Errorf("%s KEK at %s: unexpected format (want 32 bytes or 64 hex chars)", label, candidate)
		}
	}
	envHex := os.Getenv(env)
	if envHex == "" {
		return nil, fmt.Errorf("%s KEK not found: set systemd LoadCredential=%s OR env %s (hex)", label, cred, env)
	}
	decoded, err := hexDecode(strings.TrimSpace(envHex))
	if err != nil {
		return nil, fmt.Errorf("%s hex decode: %w", env, err)
	}
	if len(decoded) != 32 {
		return nil, fmt.Errorf("%s must decode to 32 bytes (got %d)", env, len(decoded))
	}
	return decoded, nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// startSellerPayoutWorker runs the sponsored seller payout executor when
// payout.seller_worker.enabled is set (independent of payout.enabled) and the
// runtime resolved a matching signer. Anything else leaves it off
// (fail-closed) and clears rt.verifier so the seller routes 503 instead of
// serving with submissions locked out. Call it before building the
// routed-billing handler.
func startSellerPayoutWorker(ctx context.Context, cfg *config.Config, store *billing.Store, rt *sellerPayoutRuntime, logger zerolog.Logger) <-chan struct{} {
	if cfg == nil || rt == nil || !cfg.Payout.SellerWorker.Enabled {
		return nil
	}
	sub := logger.With().Str("subsystem", "seller_payout_worker").Logger()
	if store == nil || rt.signer == nil || rt.verifier == nil || len(rt.rpcs) < 2 {
		rt.verifier = nil
		sub.Error().Msg("seller payout worker disabled: signer, verifier or rpcs unavailable (fail-closed)")
		return nil
	}
	wc := cfg.Payout.SellerWorker
	// A self_submit row holding a treasury nonce the worker will use would
	// wedge it on payout_seller_nonce_mismatch: refuse to start instead. This
	// reads only the ledger (never the chain) and disables only the worker; a
	// raised operator floor moves next up and so can only clear collisions.
	next, err := sellerWorkerNextNonce(ctx, store, rt.treasury, wc.InitialNonce)
	var n int64
	if err == nil {
		n, err = store.SelfSubmitTreasuryNoncesFrom(ctx, rt.treasury, next)
	}
	if err != nil {
		rt.verifier = nil
		sub.Error().Err(err).Msg("seller payout worker disabled: startup nonce check failed (fail-closed)")
		return nil
	}
	if n > 0 {
		rt.verifier = nil
		sub.Error().Int64("self_submit_rows", n).Int64("next_nonce", next).Str("treasury", rt.treasury).
			Str("event", "payout_seller_nonce_mismatch").Str("severity", "PAGE").Str("runbook", "dist/payout-runbook.md#seller-treasury-worker").
			Msg("seller payout worker disabled: self_submit rows hold treasury nonces at or above the worker's next nonce (fail-closed)")
		return nil
	}
	w, err := payout.NewSellerWorker(payout.SellerWorkerConfig{
		Ledger:            store,
		Signer:            rt.signer,
		TreasuryAddress:   rt.treasury,
		ProviderHotWallet: cfg.Payout.Security.HotWalletAddress,
		RPCs:              rt.rpcs,
		Verifier:          rt.verifier,
		PollInterval:      wc.PollInterval,
		StuckThreshold:    wc.StuckThreshold,
		MaxPriorityFeeWei: wc.MaxPriorityFeeWei,
		MaxFeeWei:         wc.MaxFeeWei,
		InitialNonce:      uint64(wc.InitialNonce),
		MinConfirmations:  wc.SellerMinConfirmations(),
		Logger:            sub,
	})
	if err != nil {
		rt.verifier = nil
		sub.Error().Err(err).Msg("seller payout worker disabled (fail-closed)")
		return nil
	}
	sub.Info().Str("treasury", rt.treasury).Msg("seller payout worker started")
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	return done
}

// sellerWorkerNextNonce is the first nonce the worker would sign: after the
// ledger's highest sponsored nonce, at least initial_nonce and the operator floor.
func sellerWorkerNextNonce(ctx context.Context, store *billing.Store, treasury string, initial int64) (int64, error) {
	next := initial
	dbMax, err := store.MaxSellerTreasuryNonce(ctx, treasury)
	if err != nil {
		return 0, err
	}
	if dbMax >= 0 {
		next = dbMax + 1
	}
	ctl, err := store.GetSellerWorkerControl(ctx, treasury)
	if err != nil {
		return 0, err
	}
	if ctl.NonceFloor > next {
		next = ctl.NonceFloor
	}
	return next, nil
}

// waitSellerPayoutWorker waits for an in-flight tick (persist + broadcast) to finish.
func waitSellerPayoutWorker(done <-chan struct{}, timeout time.Duration) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}
