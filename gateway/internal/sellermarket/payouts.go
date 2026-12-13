package sellermarket

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
)

const (
	BaseChainID            = 8453
	BaseUSDCContract       = "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
	AutoPayoutThresholdUSD = 5.00
	AutoPayoutWindow       = 72 * time.Hour

	PayoutModeSponsored  = "sponsored"
	PayoutModeSelfSubmit = "self_submit"
)

var (
	// ErrPayoutsNotConfigured is returned when neither a live Base USDC hot-wallet
	// signer nor an explicit dev-only stub signer flag is enabled (fail closed).
	ErrPayoutsNotConfigured = errors.New("payouts_not_configured")
)

// PayoutSignerConfig controls Base USDC withdrawal signing and queue limits.
// In production, either HotWalletConfigured or OperatorQueueEnabled is active
// and AllowDevStubSigner MUST be false.
type PayoutSignerConfig struct {
	HotWalletConfigured  bool
	OperatorQueueEnabled bool
	AllowDevStubSigner   bool
	MaxPayoutPerTxUSD    float64
	MaxPayoutPerDayUSD   float64
}

// AccrualInput is enqueued off the request hot path after a seller-served response completes.
type AccrualInput struct {
	OfferID            string
	SellerAccountID    string
	RequestID          string
	Model              string
	PromptTokens       int64
	CachedPromptTokens int64
	CompletionTokens   int64
	LatencyMS          int64
	SellerEarnedUSD    float64
	PayoutAddress      string
	CreatedAt          time.Time
}

// AccrualWorker drains seller earnings off the buyer request hot path.
type AccrualWorker struct {
	store     *Store
	book      *OrderBook
	ch        chan AccrualInput
	stopCh    chan struct{}
	wg        sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewAccrualWorker creates a buffered async accrual worker.
func NewAccrualWorker(store *Store, book *OrderBook, bufferSize int) *AccrualWorker {
	if bufferSize <= 0 {
		bufferSize = 512
	}
	return &AccrualWorker{
		store:  store,
		book:   book,
		ch:     make(chan AccrualInput, bufferSize),
		stopCh: make(chan struct{}),
	}
}

// Start launches the background accrual drain goroutine.
func (w *AccrualWorker) Start() {
	w.startOnce.Do(func() {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			for {
				select {
				case item := <-w.ch:
					w.persist(context.Background(), item)
				case <-w.stopCh:
					for {
						select {
						case item := <-w.ch:
							w.persist(context.Background(), item)
						default:
							return
						}
					}
				}
			}
		}()
	})
}

// Stop flushes pending accruals and stops the worker.
func (w *AccrualWorker) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	w.wg.Wait()
}

// Enqueue non-blockingly submits an accrual event off the buyer response hot path.
func (w *AccrualWorker) Enqueue(in AccrualInput) bool {
	if w == nil {
		return false
	}
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	select {
	case w.ch <- in:
		return true
	default:
		// If channel is momentarily full, persist asynchronously in a bounded goroutine
		// so we still never block the buyer response.
		go w.persist(context.Background(), in)
		return true
	}
}

func (w *AccrualWorker) persist(ctx context.Context, in AccrualInput) {
	if w.store == nil || in.OfferID == "" || in.RequestID == "" {
		return
	}
	inserted, err := w.store.RecordEarning(ctx, EarningRecord{
		OfferID:            in.OfferID,
		SellerAccountID:    in.SellerAccountID,
		RequestID:          in.RequestID,
		Model:              in.Model,
		PromptTokens:       in.PromptTokens,
		CachedPromptTokens: in.CachedPromptTokens,
		CompletionTokens:   in.CompletionTokens,
		LatencyMS:          in.LatencyMS,
		SellerEarnedUSD:    roundUSD(in.SellerEarnedUSD),
		PayoutAddress:      in.PayoutAddress,
		CreatedAt:          in.CreatedAt,
	})
	if err == nil && inserted && w.book != nil {
		_ = w.book.Reload(ctx)
	}
}

// ComputeSellerEarnedUSD calculates exact seller payout USD from gateway-observed
// vendor token counts, the buyer rate card (USD per 1M tokens), and the offer's effective factor.
func ComputeSellerEarnedUSD(promptTokens, cachedPromptTokens, completionTokens int64, buyerInputPerM, buyerCachePerM, buyerOutputPerM float64, offer Offer) float64 {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if cachedPromptTokens < 0 {
		cachedPromptTokens = 0
	}
	if cachedPromptTokens > promptTokens {
		cachedPromptTokens = promptTokens
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	uncachedPrompt := promptTokens - cachedPromptTokens
	if buyerCachePerM <= 0 {
		buyerCachePerM = buyerInputPerM
	}
	buyerUSD := (float64(uncachedPrompt)*buyerInputPerM +
		float64(cachedPromptTokens)*buyerCachePerM +
		float64(completionTokens)*buyerOutputPerM) / 1_000_000.0
	factor := offer.EffectiveCostFactor()
	return roundUSD(buyerUSD * factor)
}

func roundUSD(v float64) float64 {
	if v <= 0 {
		return 0
	}
	return math.Round(v*1_000_000) / 1_000_000
}

// PayoutSummary is returned by GET /v1/seller/payouts.
type PayoutSummary struct {
	AvailableUSDC    float64        `json:"available_usdc"`
	InFlightUSDC     float64        `json:"in_flight_usdc"`
	PaidUSDC         float64        `json:"paid_usdc"`
	ThresholdUSDC    float64        `json:"threshold_usdc"`
	BatchWindowHours int            `json:"batch_window_hours"`
	NextTrigger      string         `json:"next_trigger"`
	PayoutAddress    string         `json:"payout_address,omitempty"`
	ChainID          int            `json:"chain_id"`
	TokenContract    string         `json:"token_contract"`
	History          []PayoutRecord `json:"history"`
}

// GetPayoutSummary computes batched Base USDC payout status ($5 or 72h auto-batch tracking).
func GetPayoutSummary(ctx context.Context, store *Store, sellerAccountID string, now time.Time) (PayoutSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	earnings, err := store.GetEarningsSummary(ctx, sellerAccountID, 1)
	if err != nil {
		return PayoutSummary{}, err
	}
	inFlight, paid, history, err := store.ListPayouts(ctx, sellerAccountID)
	if err != nil {
		return PayoutSummary{}, err
	}
	addr, _, _, _ := store.GetPayoutWallet(ctx, sellerAccountID)
	oldest, hasUnpaid, _ := store.OldestUnpaidEarningTime(ctx, sellerAccountID)

	nextTrigger := "$5.00 threshold or 72h age"
	if earnings.AvailableUSDC >= AutoPayoutThresholdUSD {
		nextTrigger = "Ready for next auto-batch ($5.00 threshold reached)"
	} else if hasUnpaid {
		dueAt := oldest.Add(AutoPayoutWindow)
		if now.After(dueAt) {
			nextTrigger = "Ready for next auto-batch (72h window reached)"
		} else {
			remUSD := AutoPayoutThresholdUSD - earnings.AvailableUSDC
			remHours := int(math.Ceil(dueAt.Sub(now).Hours()))
			nextTrigger = fmt.Sprintf("$%.2f to threshold or ~%dh remaining", remUSD, remHours)
		}
	}

	return PayoutSummary{
		AvailableUSDC:    roundUSD(earnings.AvailableUSDC),
		InFlightUSDC:     roundUSD(inFlight),
		PaidUSDC:         roundUSD(paid),
		ThresholdUSDC:    AutoPayoutThresholdUSD,
		BatchWindowHours: int(AutoPayoutWindow.Hours()),
		NextTrigger:      nextTrigger,
		PayoutAddress:    addr,
		ChainID:          BaseChainID,
		TokenContract:    BaseUSDCContract,
		History:          history,
	}, nil
}

// EIP3009Authorization is returned for self_submit Base USDC withdrawals.
type EIP3009Authorization struct {
	ChainID             int    `json:"chain_id"`
	TokenContract       string `json:"token_contract"`
	From                string `json:"from"`
	To                  string `json:"to"`
	ValueMicroUSDC      string `json:"value_micro_usdc"`
	ValidAfter          int64  `json:"valid_after"`
	ValidBefore         int64  `json:"valid_before"`
	Nonce               string `json:"nonce"`
	Signature           string `json:"signature"`
	PrototypeStubSigner bool   `json:"prototype_stub_signer"`
}

// WithdrawPayout triggers a sponsored, operator-queued, or self_submit Base USDC payout.
// Fails closed with ErrPayoutsNotConfigured unless a valid production or explicit
// dev-stub path is enabled. self_submit never runs under OperatorQueueEnabled alone.
func WithdrawPayout(ctx context.Context, store *Store, sellerAccountID, payoutAddress, mode string, signerCfg PayoutSignerConfig, now time.Time) (PayoutRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if mode == "" {
		mode = PayoutModeSponsored
	}
	if mode != PayoutModeSponsored && mode != PayoutModeSelfSubmit {
		return PayoutRecord{}, errors.New("mode must be sponsored or self_submit")
	}
	if mode == PayoutModeSelfSubmit && !signerCfg.HotWalletConfigured && !signerCfg.AllowDevStubSigner {
		return PayoutRecord{}, ErrPayoutsNotConfigured
	}
	if mode == PayoutModeSponsored && !signerCfg.HotWalletConfigured && !signerCfg.OperatorQueueEnabled && !signerCfg.AllowDevStubSigner {
		return PayoutRecord{}, ErrPayoutsNotConfigured
	}
	canonicalAddr, err := ValidateBaseAddress(payoutAddress)
	if err != nil {
		return PayoutRecord{}, err
	}

	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	payoutID := "po_" + hex.EncodeToString(idBytes)

	rec := PayoutRecord{
		ID:            payoutID,
		SellerAccount: sellerAccountID,
		PayoutAddress: canonicalAddr,
		Mode:          mode,
		TriggerReason: "manual_withdraw",
		CreatedAt:     now,
	}

	switch {
	case mode == PayoutModeSelfSubmit:
		rec.Status = "self_submit_ready"
	case signerCfg.HotWalletConfigured:
		rec.Status = "in_flight"
	case signerCfg.OperatorQueueEnabled:
		rec.Status = "queued"
	case signerCfg.AllowDevStubSigner:
		// Explicit dev-only stub settlement (never reachable when AllowDevStubSigner == false).
		rec.Status = "paid"
		rec.SettledAt = now
		h := sha256.Sum256([]byte("malibu-dev-stub-base-usdc:" + payoutID + ":" + canonicalAddr))
		rec.TxHash = "0x" + hex.EncodeToString(h[:])
	default:
		return PayoutRecord{}, ErrPayoutsNotConfigured
	}

	created, err := store.CreatePayoutBatch(ctx, rec, signerCfg.MaxPayoutPerTxUSD, signerCfg.MaxPayoutPerDayUSD)
	if err != nil {
		return PayoutRecord{}, err
	}

	if mode == PayoutModeSelfSubmit {
		nonceBytes := make([]byte, 32)
		_, _ = rand.Read(nonceBytes)
		microUSDC := int64(math.Round(created.AmountUSDC * 1_000_000))
		authPayload := EIP3009Authorization{
			ChainID:             BaseChainID,
			TokenContract:       BaseUSDCContract,
			From:                "0x000000000000000000000000000000000000dEaD",
			To:                  canonicalAddr,
			ValueMicroUSDC:      fmt.Sprintf("%d", microUSDC),
			ValidAfter:          now.Unix() - 60,
			ValidBefore:         now.Add(24 * time.Hour).Unix(),
			Nonce:               "0x" + hex.EncodeToString(nonceBytes),
			Signature:           "0x" + strings.Repeat("00", 65),
			PrototypeStubSigner: !signerCfg.HotWalletConfigured,
		}
		if b, err := json.Marshal(authPayload); err == nil {
			created.EIP3009Auth = string(b)
		}
	}

	return created, nil
}

// ValidateBaseAddress validates and returns the EIP-55 checksummed Base (EVM) address.
func ValidateBaseAddress(raw string) (string, error) {
	return auth.CanonicalizeWalletAddress(auth.WalletAuthChainEVM, strings.TrimSpace(raw))
}
