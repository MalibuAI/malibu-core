package prepaid

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
	"github.com/rs/zerolog"
)

const (
	// Prefix is the coordinator mount for the gateway's balance calls.
	Prefix = "/internal/prepaid/"

	AccountIDHeader   = "X-MacProvider-Prepaid-Account-ID"
	ResourceURLHeader = "X-MacProvider-Prepaid-Resource-URL"

	requiredHeader  = "PAYMENT-REQUIRED"
	signatureHeader = "PAYMENT-SIGNATURE"
	responseHeader  = "PAYMENT-RESPONSE"

	facilitatorTimeout = 20 * time.Second
	settleWait         = 20 * time.Second
	settlePoll         = 2 * time.Second
	chargeInterval     = 20 * time.Second
	// pendingPerTick bounds the RPC calls of one background check.
	pendingPerTick              = 20
	baseHDWatchPerTick          = 15
	baseHDWatchWindow           = 24 * time.Hour
	baseHDWatchRefreshInterval  = 5 * time.Minute
	baseHDVerifyPerTick         = 10
	baseHDVerifyPerAddressTick  = 4
	baseHDReconcileTickBudget   = 8 * time.Second
	baseHDPerAddressTimeout     = 2 * time.Second
	baseHDScanOverlapBlocks     = 3
	baseHDMaxScanBlocksPerTick  = 500
	tronWatchPerTick            = 20
	tronWatchWindow             = 2 * time.Hour
	tronVerifyPerTick           = 10
	tronVerifyPerAddressPerTick = 4
	tronReconcileTickBudget     = 8 * time.Second
)

var accountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// Store is the billing surface.
type Store interface {
	PrepaidBalanceFor(ctx context.Context, accountID string) (billing.PrepaidBalance, error)
	BeginPrepaidPayment(ctx context.Context, p billing.PrepaidPayment, now time.Time) (billing.PrepaidPayment, error)
	PendingPrepaidPayments(ctx context.Context, limit int, now time.Time) ([]billing.PrepaidPayment, error)
	CreditPrepaidPayment(ctx context.Context, payer, nonce, txHash string, now time.Time) error
	ExpirePrepaidPayment(ctx context.Context, payer, nonce string, now time.Time) error
	ChargePrepaidHolds(ctx context.Context, now time.Time, leaseTTL time.Duration) (int, error)
}

// DirectDepositStore is optionally implemented by billing.Store to handle
// direct Base USDC transfer intents (SPEC-053).
type DirectDepositStore interface {
	CreateDepositIntent(ctx context.Context, accountID, payTo, mode, senderLower string, expectedCredits int64, fromBlock uint64, now time.Time) (billing.DepositIntent, error)
	GetDepositIntent(ctx context.Context, accountID, intentID string) (billing.DepositIntent, error)
	FindOpenWalletIntent(ctx context.Context, accountID, senderLower string, blockNumber uint64, now time.Time) (billing.DepositIntent, error)
	OpenDepositIntents(ctx context.Context, now time.Time, limit int) ([]billing.DepositIntent, error)
	TouchDepositIntentCheck(ctx context.Context, intentID string, scannedToBlock uint64, now time.Time) error
	IsDirectDepositCreditedToAccount(ctx context.Context, accountID, txHashLower string) (bool, error)
	CreditDirectDeposit(ctx context.Context, accountID, intentID, payerLower, payToLower, txHashLower string, amountCredits int64, blockNumber uint64, now time.Time) (int64, error)
}

// AffiliateMaturationStore is optionally implemented by billing.Store to mature
// pending affiliate commissions after the settlement hold window (#2710).
type AffiliateMaturationStore interface {
	MatureAffiliateCommissions(ctx context.Context, now time.Time) (int64, error)
}

// TronDepositStore is optionally implemented by billing.Store to manage
// watch-only BIP-44 Tron TRC-20 USDT deposit addresses and idempotent settlement.
type TronDepositStore interface {
	GetOrCreateTronDepositAddress(ctx context.Context, accountID string, derive func(index uint32) (string, string, error), now time.Time) (billing.TronDepositAddress, error)
	GetTronDepositAddress(ctx context.Context, accountID string) (billing.TronDepositAddress, error)
	RecentlyViewedTronDepositAddresses(ctx context.Context, since time.Time, limit int) ([]billing.TronDepositAddress, error)
	TouchTronDepositWatchCheck(ctx context.Context, accountID string, now time.Time) error
	IsTronDepositCreditedToAccount(ctx context.Context, accountID, txidLower string) (bool, error)
	CreditedTronDepositTxIDs(ctx context.Context, txids []string) (map[string]bool, error)
	RejectedTronDepositTxIDs(ctx context.Context, accountID string, txids []string, currentMinDepositCredits int64) (map[string]bool, error)
	RecordRejectedTronDepositTx(ctx context.Context, accountID, txidLower, reason string, minDepositCredits int64, now time.Time) error
	CreditTronDeposit(ctx context.Context, accountID, payerAddr, payToTronAddr, txidLower string, amountCredits int64, blockNumber uint64, blockTimestampMs int64, now time.Time) (int64, error)
}

// BaseHDDepositStore is optionally implemented by billing.Store to manage
// watch-only BIP-44 Base USDC deposit addresses and idempotent settlement.
type BaseHDDepositStore interface {
	GetOrCreateBaseDepositAddress(ctx context.Context, accountID string, derive func(index uint32) (string, string, error), fromBlock uint64, now time.Time) (billing.BaseDepositAddress, error)
	GetBaseDepositAddress(ctx context.Context, accountID string) (billing.BaseDepositAddress, error)
	HasBaseDepositAddress(ctx context.Context, addrLower string) (bool, error)
	RefreshBaseHDWatchViewedIfStale(ctx context.Context, accountID string, minAge time.Duration, now time.Time) error
	RecentlyViewedBaseDepositAddresses(ctx context.Context, since time.Time, limit int) ([]billing.BaseDepositAddress, error)
	TouchBaseHDWatchCheck(ctx context.Context, accountID string, scannedToBlock uint64, now time.Time) error
	IsBaseHDDepositCreditedToAccount(ctx context.Context, accountID, payToLower, txHashLower string) (bool, error)
	CreditedBaseHDDepositTxHashes(ctx context.Context, payToLower string, txHashes []string) (map[string]bool, error)
	RejectedBaseHDDepositTxHashes(ctx context.Context, accountID string, txHashes []string, currentMinDepositCredits int64) (map[string]bool, error)
	ReevaluableBaseHDRejectedTxHashes(ctx context.Context, accountID string, currentMinDepositCredits int64, limit int) ([]string, error)
	RecordRejectedBaseHDDepositTx(ctx context.Context, accountID, txHashLower, reason string, minDepositCredits int64, blockNumber uint64, now time.Time) error
	CreditBaseHDDeposit(ctx context.Context, accountID, payerLower, payToLower, txHashLower string, amountCredits int64, blockNumber uint64, now time.Time) (int64, error)
}

// BaseHDConfig wires optional watch-only BIP-44 Base USDC per-account deposits.
type BaseHDConfig struct {
	XPub              string
	MinConfirmations  int
	MinDepositCredits int64
}

// TronConfig wires optional watch-only BIP-44 USDT (Tron TRC-20) deposits.
type TronConfig struct {
	XPub              string
	USDTContract      string
	RPCURLs           []TronRPCEndpointConfig
	MinConfirmations  int
	MinDepositCredits int64
}

// Config wires the service. An empty PayTo takes no Base payments; balances
// already paid in stay readable and spendable.
type Config struct {
	GatewayServiceToken string
	PayTo               string
	VerifyingContract   string
	FacilitatorURL      string
	RPCURLs             []string
	BaseHD              BaseHDConfig
	Tron                TronConfig
	Stripe              StripeConfig
	Conversions         conversions.Config
	LeaseTTL            time.Duration
	// ClosureSteps end what a closed account holds outside the billing store.
	ClosureSteps []ClosureStep
	Logger       zerolog.Logger
}

type Service struct {
	// keySpendAlertLastPrune: unix ns of the last spend-alert retention sweep.
	keySpendAlertLastPrune     atomic.Int64
	alertClient                *webhook.Client
	alertClientOnce            sync.Once
	cfg                        Config
	verifyingContract          string
	store                      Store
	rpcs                       []chain
	baseHD                     *BaseHDKey
	baseHDMinConfirmations     int
	baseHDMinDepositCredits    int64
	baseHDTickBudget           time.Duration
	tronHD                     *TronHDKey
	tronRPCs                   []tronChain
	tronContract               string
	tronContractHex20          string
	tronMinConfirmations       int
	tronMinDepositCredits      int64
	tronTickBudget             time.Duration
	stripeClient               *stripeAPIClient
	stripeLiveMode             bool
	stripeMinTopUpCredits      int64
	stripeMaxTopUpCredits      int64
	stripeMaxMonthlyCapCredits int64
	stripeWebhookTolerance     time.Duration
	unlimitedPrices            stripePriceCache
	// unlimitedRenewalLocks: account id -> *sync.Mutex (lockUnlimitedRenewal).
	unlimitedRenewalLocks sync.Map
	client                *http.Client
	now                   func() time.Time
	wait                  time.Duration
	poll                  time.Duration
	// cardLookups allows one card lookup pass at a time; background counts the
	// goroutines Run waits for. cardHoldReport serializes hold reports, and
	// cardHoldsReportedAt belongs to the tick.
	cardLookups sync.Mutex
	// trialCards allows one trial card pass at a time and guards
	// trialCardsRetryAt, before which no pass runs after a failure.
	trialCards          sync.Mutex
	trialCardsRetryAt   time.Time
	passRadarSync       sync.Mutex
	passCheckoutLimiter passCheckoutRateLimiter
	background          sync.WaitGroup
	cardHoldReport      sync.Mutex
	cardHoldsReportedAt time.Time
	// latePaymentsSweptAt belongs to the tick.
	latePaymentsSweptAt time.Time
	// emailFillCooldown limits best-effort Stripe customer email fills on
	// existing customers (repeat checkout and auto-recharge PATCH) so repeated
	// requests cannot amplify Stripe API calls.
	emailFillCooldown    sync.Mutex
	emailFillUntilByAcct map[string]time.Time
	emailFillLastSweep   time.Time
}

func New(cfg Config, store Store) *Service {
	s := &Service{cfg: cfg, store: store, baseHDTickBudget: baseHDReconcileTickBudget, tronTickBudget: tronReconcileTickBudget, client: &http.Client{Timeout: facilitatorTimeout}, now: time.Now, wait: settleWait, poll: settlePoll}
	s.cfg.PayTo = strings.ToLower(cfg.PayTo)
	if canon, err := payout.ParseAndCanonicalizeEIP55(strings.TrimSpace(cfg.VerifyingContract)); err == nil {
		s.verifyingContract = canon
	}
	for i, url := range cfg.RPCURLs {
		s.rpcs = append(s.rpcs, payout.NewHTTPRPCClient(url, fmt.Sprintf("prepaid-%d", i), func() string { return "" }, 10*time.Second))
	}
	if xpub := strings.TrimSpace(cfg.BaseHD.XPub); xpub != "" {
		if hd, err := ParseBaseXPub(xpub); err != nil {
			s.cfg.Logger.Error().Err(err).Msg("prepaid base_hd xpub invalid; Base HD deposits disabled")
		} else {
			if tronXPub := strings.TrimSpace(cfg.Tron.XPub); tronXPub != "" {
				if tronParsed, tErr := ParseTronXPub(tronXPub); (tErr == nil && hd.SameKeyMaterial(tronParsed)) || xpub == tronXPub {
					s.cfg.Logger.Error().Msg("prepaid base_hd xpub must differ from tron xpub; Base HD deposits disabled")
					hd = nil
				}
			}
			if hd != nil && s.cfg.PayTo != "" {
				if bs, ok := store.(BaseHDDepositStore); ok {
					cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					collides, cErr := bs.HasBaseDepositAddress(cctx, s.cfg.PayTo)
					cancel()
					if cErr != nil {
						s.cfg.Logger.Error().Err(cErr).Msg("prepaid base_hd pay_to collision check failed; Base HD deposits disabled")
						hd = nil
					} else if collides {
						s.cfg.Logger.Error().Msg("prepaid pay_to collides with existing Base HD deposit address; Base HD deposits disabled")
						hd = nil
					}
				}
			}
			if hd != nil {
				s.baseHD = hd
				s.baseHDMinConfirmations = max(cfg.BaseHD.MinConfirmations, confirmations)
				s.baseHDMinDepositCredits = cfg.BaseHD.MinDepositCredits
				if s.baseHDMinDepositCredits <= 0 {
					s.baseHDMinDepositCredits = 1_000_000
				}
			}
		}
	}
	if xpub := strings.TrimSpace(cfg.Tron.XPub); xpub != "" {
		hd, err := ParseTronXPub(xpub)
		if err != nil {
			s.cfg.Logger.Error().Err(err).Msg("prepaid tron xpub invalid; Tron TRC-20 deposits disabled")
		} else {
			contract := cmp.Or(strings.TrimSpace(cfg.Tron.USDTContract), "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t")
			contractHex20, cErr := TronAddressToHex20(contract)
			if cErr != nil {
				s.cfg.Logger.Error().Err(cErr).Msg("prepaid tron usdt_contract invalid; Tron TRC-20 deposits disabled")
			} else {
				s.tronHD = hd
				s.tronContract = contract
				s.tronContractHex20 = contractHex20
				s.tronMinConfirmations = cfg.Tron.MinConfirmations
				if s.tronMinConfirmations <= 0 {
					s.tronMinConfirmations = 19
				}
				s.tronMinDepositCredits = cfg.Tron.MinDepositCredits
				if s.tronMinDepositCredits <= 0 {
					s.tronMinDepositCredits = 5_000_000
				}
				seenHosts := make(map[string]bool, len(cfg.Tron.RPCURLs))
				rpcs := make([]tronChain, 0, len(cfg.Tron.RPCURLs))
				validHosts := true
				for _, ep := range cfg.Tron.RPCURLs {
					u, uErr := url.Parse(strings.TrimSpace(ep.URL))
					if uErr != nil || u.Host == "" {
						validHosts = false
						break
					}
					hostKey := strings.ToLower(u.Hostname())
					if hostKey == "127.0.0.1" || hostKey == "::1" || hostKey == "localhost" {
						hostKey = strings.ToLower(u.Host)
					}
					if seenHosts[hostKey] {
						validHosts = false
						break
					}
					seenHosts[hostKey] = true
					rpcs = append(rpcs, newHTTPTronRPCClient(ep))
				}
				if !validHosts || len(rpcs) < 2 {
					s.cfg.Logger.Error().Msg("prepaid tron rpc_urls must contain >= 2 distinct hosts; Tron TRC-20 deposits disabled")
				} else {
					s.tronRPCs = rpcs
				}
			}
		}
	}
	if sk := strings.TrimSpace(cfg.Stripe.SecretKey); sk != "" && strings.TrimSpace(cfg.Stripe.WebhookSecret) != "" {
		baseURL := cmp.Or(strings.TrimSpace(cfg.Stripe.APIBaseURL), "https://api.stripe.com")
		s.stripeClient = newStripeAPIClient(baseURL, sk)
		s.stripeLiveMode = strings.HasPrefix(sk, "sk_live_") || strings.HasPrefix(sk, "rk_live_")
		s.stripeMinTopUpCredits = cfg.Stripe.MinTopUpCredits
		if s.stripeMinTopUpCredits <= 0 {
			s.stripeMinTopUpCredits = 9_000_000
		}
		s.stripeMaxTopUpCredits = cfg.Stripe.MaxTopUpCredits
		if s.stripeMaxTopUpCredits <= 0 {
			s.stripeMaxTopUpCredits = 500_000_000
		}
		s.stripeMaxMonthlyCapCredits = cfg.Stripe.AutoRechargeMaxMonthlyCapCredits
		if s.stripeMaxMonthlyCapCredits <= 0 {
			s.stripeMaxMonthlyCapCredits = 10_000_000_000
		}
		s.stripeWebhookTolerance = cfg.Stripe.WebhookTolerance
		if s.stripeWebhookTolerance <= 0 {
			s.stripeWebhookTolerance = 300 * time.Second
		}
	}
	return s
}

// Run credits payments left pending and charges finished requests until ctx
// ends.
func (s *Service) Run(ctx context.Context) {
	if store, ok := s.store.(BalanceAlertStore); ok {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runBalanceAlerts(ctx, store)
		}()
		defer func() { <-done }()
	}
	if store, ok := s.store.(KeySpendAlertStore); ok {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runKeySpendAlerts(ctx, store)
		}()
		defer func() { <-done }()
	}
	defer s.background.Wait()
	t := time.NewTicker(chargeInterval)
	defer t.Stop()
	for {
		s.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) tick(ctx context.Context) {
	if _, err := s.store.ChargePrepaidHolds(ctx, s.now().UTC(), s.cfg.LeaseTTL); err != nil && ctx.Err() == nil {
		s.cfg.Logger.Warn().Err(err).Msg("prepaid charge failed; retrying")
	}
	if ms, ok := s.store.(AffiliateMaturationStore); ok {
		if _, err := ms.MatureAffiliateCommissions(ctx, s.now().UTC()); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("affiliate commission maturation failed; retrying")
		}
	}
	if ds, ok := s.store.(DirectDepositStore); ok && s.directOpen() {
		intents, err := ds.OpenDepositIntents(ctx, s.now().UTC(), 100)
		if err != nil {
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(err).Msg("direct deposit intents lookup failed")
			}
		} else if len(intents) > 0 {
			s.reconcileDirectIntentBatch(ctx, ds, intents)
		}
	}
	if bs, ok := s.store.(BaseHDDepositStore); ok && s.baseHDOpen() {
		s.reconcileBaseHDDeposits(ctx, bs)
	}
	if ts, ok := s.store.(TronDepositStore); ok && s.tronOpen() {
		s.reconcileTronDeposits(ctx, ts)
	}
	if ss, ok := s.store.(StripeStore); ok && s.stripeOpen() {
		s.startCardLookups(ctx, ss)
		s.startTrialCardListing(ctx)
		s.startPassCardRadarSync(ctx)
		s.reconcileAutoRecharges(ctx, ss)
	}
	if cs, ok := s.store.(AccountClosureStore); ok {
		s.reconcileAccountClosures(ctx, cs)
		s.sweepLatePayments(ctx)
	}
	s.reportCardHoldsIfDue(ctx)
	if us, ok := s.store.(interface {
		UnlockPendingStripePromoGrants(ctx context.Context, limit int, now time.Time) (int, error)
	}); ok {
		if n, err := us.UnlockPendingStripePromoGrants(ctx, 50, s.now().UTC()); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("stripe payg promo unlock tick failed")
		} else if n > 0 {
			s.cfg.Logger.Info().Int("unlocked", n).Msg("stripe payg promo grants unlocked")
		}
	}
	pending, err := s.store.PendingPrepaidPayments(ctx, pendingPerTick, s.now())
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("prepaid pending payments unavailable")
		}
		return
	}
	for _, p := range pending {
		if _, err := s.reconcile(ctx, p); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Str("account_id", p.AccountID).Msg("prepaid payment check failed; retrying")
		}
	}
}

func (s *Service) reconcileDirectIntentBatch(ctx context.Context, ds DirectDepositStore, intents []billing.DepositIntent) {
	var creditedFn func([]string) (map[string]bool, error)
	if checker, ok := ds.(interface {
		CreditedDirectDepositTxHashes(ctx context.Context, txHashes []string) (map[string]bool, error)
	}); ok {
		creditedFn = func(hashes []string) (map[string]bool, error) {
			return checker.CreditedDirectDepositTxHashes(ctx, hashes)
		}
	}
	matches, scannedTo, err := findDirectIntentTransfersBatch(ctx, s.rpcs, s.cfg.PayTo, intents, creditedFn)
	now := s.now()
	if err != nil && ctx.Err() == nil {
		s.cfg.Logger.Warn().Err(err).Msg("direct deposit batch scan failed; retrying")
	}
	matchedIDs := make(map[string]bool, len(matches))
	walletPriorityChecker, hasWalletPriorityChecker := ds.(interface {
		HasOpenWalletIntentForSender(ctx context.Context, senderLower string, blockNumber uint64, now time.Time) (bool, error)
	})
	for _, m := range matches {
		if m.Intent.Mode == "address" && hasWalletPriorityChecker {
			hasWallet, wErr := walletPriorityChecker.HasOpenWalletIntentForSender(ctx, m.FromLower, m.BlockNumber, now)
			if wErr != nil {
				if m.BlockNumber > 0 {
					scannedTo = min(scannedTo, m.BlockNumber-1)
				} else {
					scannedTo = 0
				}
				continue
			}
			if hasWallet {
				continue
			}
		}
		bonus, cErr := ds.CreditDirectDeposit(ctx, m.Intent.AccountID, m.Intent.ID, m.FromLower, m.Intent.PayTo, m.TxHash, m.AmountCredits, m.BlockNumber, now)
		if cErr != nil {
			if !errors.Is(cErr, billing.ErrDepositTxAlreadyUsed) && !errors.Is(cErr, billing.ErrDepositIntentExpired) {
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(cErr).Str("intent_id", m.Intent.ID).Msg("direct deposit credit failed; retrying")
				}
				if m.BlockNumber > 0 {
					scannedTo = min(scannedTo, m.BlockNumber-1)
				} else {
					scannedTo = 0
				}
			}
			continue
		}
		matchedIDs[m.Intent.ID] = true
		s.cfg.Logger.Info().Str("account_id", m.Intent.AccountID).Int64("credits", m.AmountCredits).Int64("bonus", bonus).Str("tx", m.TxHash).Msg("direct Base USDC deposit credited")
	}
	for _, d := range intents {
		if matchedIDs[d.ID] {
			continue
		}
		target := d.LastCheckedBlock
		if err == nil && scannedTo > target {
			target = scannedTo
		}
		_ = ds.TouchDepositIntentCheck(ctx, d.ID, target, now)
	}
}

// reconcile closes a payment from chain state alone.
func (s *Service) reconcile(ctx context.Context, p billing.PrepaidPayment) (billing.PrepaidPayment, error) {
	if p.Status != "pending" {
		return p, nil
	}
	hash, final, err := findPayment(ctx, s.rpcs, p)
	switch {
	case err != nil || (hash == "" && !final):
		return p, err
	case hash == "":
		p.Status = "expired"
		return p, s.store.ExpirePrepaidPayment(ctx, p.Payer, p.Nonce, s.now())
	}
	if err := s.store.CreditPrepaidPayment(ctx, p.Payer, p.Nonce, hash, s.now()); err != nil {
		return p, err
	}
	s.cfg.Logger.Info().Str("account_id", p.AccountID).Int64("credits", p.AmountCredits).Str("tx", hash).Msg("prepaid payment credited")
	p.Status, p.TxHash = "credited", hash
	return p, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, s.cfg.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, Prefix)
	if route == "stripe/webhook" && r.Method == http.MethodPost {
		s.handleStripeWebhook(w, r)
		return
	}
	account := r.Header.Values(AccountIDHeader)
	if len(account) != 1 || !accountIDPattern.MatchString(account[0]) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	switch {
	case route == "balance" && r.Method == http.MethodGet:
		s.writeBalance(w, r, account[0], http.StatusOK, "")
	case route == "account-closure" && r.Method == http.MethodGet:
		s.previewAccountClosure(w, r, account[0])
	case route == "account-closure" && r.Method == http.MethodPost:
		s.closeAccount(w, r, account[0])
	case route == "topup" && r.Method == http.MethodPost:
		s.topUp(w, r, account[0])
	case route == "deposit-intent" && r.Method == http.MethodPost:
		s.createDepositIntent(w, r, account[0])
	case route == "deposit-tx" && r.Method == http.MethodPost:
		s.submitDepositTx(w, r, account[0])
	case route == "key-budgets" && r.Method == http.MethodGet:
		s.listKeyBudgets(w, r, account[0])
	case route == "key-budgets/batch" && r.Method == http.MethodPost:
		s.batchKeyBudgets(w, r, account[0])
	case strings.HasPrefix(route, "key-budgets/") && strings.HasSuffix(route, "/topup") && r.Method == http.MethodPost:
		keyID := strings.TrimSuffix(strings.TrimPrefix(route, "key-budgets/"), "/topup")
		s.topUpKeyBudget(w, r, account[0], keyID)
	case strings.HasPrefix(route, "key-budgets/") && r.Method == http.MethodGet:
		s.getKeyBudget(w, r, account[0], strings.TrimPrefix(route, "key-budgets/"))
	case strings.HasPrefix(route, "key-budgets/") && r.Method == http.MethodPut:
		s.putKeyBudget(w, r, account[0], strings.TrimPrefix(route, "key-budgets/"))
	case route == "reseller-status" && r.Method == http.MethodGet:
		s.getResellerStatus(w, r, account[0])
	case route == "balance-alerts" && r.Method == http.MethodGet:
		s.getBalanceAlert(w, r, account[0])
	case route == "balance-alerts" && r.Method == http.MethodPut:
		s.putBalanceAlert(w, r, account[0])
	case route == "balance-alerts/test" && r.Method == http.MethodPost:
		s.testBalanceAlert(w, r, account[0])
	case route == "stripe/checkout" && r.Method == http.MethodPost:
		s.createStripeCheckout(w, r, account[0])
	case route == "auto-recharge" && r.Method == http.MethodGet:
		s.getAutoRecharge(w, r, account[0])
	case route == "auto-recharge" && r.Method == http.MethodPatch:
		s.patchAutoRecharge(w, r, account[0])
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (s *Service) writeBalance(w http.ResponseWriter, r *http.Request, accountID string, status int, payment string) {
	b, err := s.store.PrepaidBalanceFor(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("prepaid balance unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "balance_unavailable", "Balance is unavailable; retry shortly")
		return
	}
	depositAddr := ""
	if s.cfg.PayTo != "" {
		if canon, cErr := payout.ParseAndCanonicalizeEIP55(s.cfg.PayTo); cErr == nil {
			depositAddr = canon
		} else {
			depositAddr = s.cfg.PayTo
		}
	}
	cardOpen, cardsDisabled := s.cardTopUpState(r.Context(), accountID)
	body := map[string]any{
		"account_id":           accountID,
		"currency":             "USDC",
		"paid":                 formatUSDC(b.PaidCredits),
		"spent":                formatUSDC(b.SpentCredits),
		"held":                 formatUSDC(b.HeldCredits),
		"available":            formatUSDC(b.Available()),
		"usdc_available":       formatUSDC(b.USDCAvailable()),
		"credit_balance":       formatUSDC(b.PromoAvailable()),
		"credit_granted":       formatUSDC(b.PromoGranted),
		"credit_spent":         formatUSDC(b.PromoSpent),
		"credit_held":          formatUSDC(b.PromoHeld),
		"spend_order":          []string{"credit", "allowance", "usdc"},
		"payments_open":        s.open(),
		"direct_deposits_open": s.directOpen() || s.baseHDOpen(),
		"deposit_rails":        s.enabledDepositRails(cardOpen),
		"chain":                "base",
		"chain_id":             payout.PayoutChainID,
		"usdc_contract":        payout.USDCContractAddressBase,
	}
	if depositAddr != "" {
		body["deposit_address"] = depositAddr
	}
	if s.baseHDOpen() {
		baseHDMeta := map[string]any{
			"enabled":           true,
			"chain":             "base",
			"chain_id":          payout.PayoutChainID,
			"asset":             "USDC",
			"usdc_contract":     payout.USDCContractAddressBase,
			"min_confirmations": max(s.baseHDMinConfirmations, confirmations),
			"min_deposit_usdc":  formatUSDC(s.baseHDMinDepositCredits),
			"min_deposit_units": fmt.Sprintf("%d", s.baseHDMinDepositCredits),
		}
		if bs, ok := s.store.(BaseHDDepositStore); ok {
			if addr, aErr := bs.GetBaseDepositAddress(r.Context(), accountID); aErr == nil {
				baseHDMeta["deposit_address"] = addr.DepositAddress
				_ = bs.RefreshBaseHDWatchViewedIfStale(r.Context(), accountID, baseHDWatchRefreshInterval, s.now().UTC())
			}
		}
		body["base_hd"] = baseHDMeta
	}
	if s.tronOpen() {
		body["tron_trc20"] = map[string]any{
			"enabled":           true,
			"chain":             "tron",
			"asset":             "USDT",
			"usdt_contract":     s.tronContract,
			"min_confirmations": s.tronMinConfirmations,
			"min_deposit_usdt":  formatUSDC(s.tronMinDepositCredits),
			"min_deposit_units": fmt.Sprintf("%d", s.tronMinDepositCredits),
		}
	}
	if cardOpen {
		body["stripe_card"] = map[string]any{
			"enabled":                 true,
			"currency":                "USD",
			"min_topup_usd":           formatUSDC(s.stripeMinTopUpCredits),
			"max_topup_usd":           formatUSDC(s.stripeMaxTopUpCredits),
			"preset_amounts_usd":      s.stripePresetAmountsUSD(),
			"auto_recharge_supported": true,
		}
	}
	if b.StripeDisputeFrozen {
		body["stripe_dispute_frozen"] = true
	}
	// Kept apart from stripe_dispute_frozen: the gateway ends a wallet's free
	// tier for good on a dispute, and a freeze can be released.
	if b.AccountFrozen {
		body["account_frozen"] = true
	}
	if cardsDisabled {
		body["card_payments_disabled"] = true
	}
	if b.StripeClawbackOwed > 0 {
		body["stripe_clawback_owed_usd"] = formatUSDC(b.StripeClawbackOwed)
	}
	if s.verifyingContract != "" {
		body["verifying_contract"] = s.verifyingContract
	}
	if payment != "" {
		body["payment"] = payment
	}
	writeJSON(w, status, body)
}

func (s *Service) open() bool {
	return s.cfg.PayTo != "" && s.cfg.FacilitatorURL != "" && len(s.rpcs) > 0
}

func (s *Service) directOpen() bool {
	return s.cfg.PayTo != "" && len(s.rpcs) > 0
}

func (s *Service) baseHDOpen() bool {
	return s.baseHD != nil && len(s.rpcs) >= 2
}

func (s *Service) tronOpen() bool {
	return s.tronHD != nil && s.tronContractHex20 != "" && len(s.tronRPCs) >= 2
}

// cardTopUpState reports whether the account is offered card top-ups, and
// whether an operator card block is the reason it is not (SPEC-005 §2.1g).
// Without a readable block state the card rail is left out; the balance itself
// must stay readable.
func (s *Service) cardTopUpState(ctx context.Context, accountID string) (open, disabled bool) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		return false, false
	}
	disabled, err := ss.AccountCardsBlocked(ctx, accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account card block lookup failed")
		return false, false
	}
	return !disabled, disabled
}

func (s *Service) enabledDepositRails(cardOpen bool) []string {
	rails := make([]string, 0, 3)
	if s.directOpen() || s.open() || s.baseHDOpen() {
		rails = append(rails, billing.BaseUSDCDepositRail)
	}
	if s.tronOpen() {
		rails = append(rails, billing.TronDepositRail)
	}
	if cardOpen {
		rails = append(rails, billing.StripeDepositRail)
	}
	return rails
}

func baseHDRejectReason(err error) string {
	switch {
	case errors.Is(err, errBaseHDBelowMinDeposit):
		return "below_min_deposit"
	case errors.Is(err, errDirectTransferNotCreditable):
		return "not_creditable"
	default:
		return "invalid_tx"
	}
}

func (s *Service) deriveDistinctBaseHDAddress(index uint32) (string, string, error) {
	eip55Addr, lowerAddr, err := s.baseHD.DeriveAddress(index)
	if err != nil {
		return "", "", err
	}
	if s.cfg.PayTo != "" && strings.EqualFold(lowerAddr, s.cfg.PayTo) {
		return "", "", billing.ErrBaseAddressCollidesPayTo
	}
	return eip55Addr, lowerAddr, nil
}

func (s *Service) reconcileBaseHDDeposits(ctx context.Context, bs BaseHDDepositStore) {
	budget := s.baseHDTickBudget
	if budget <= 0 {
		budget = baseHDReconcileTickBudget
	}
	baseCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	now := s.now().UTC()
	addrs, err := bs.RecentlyViewedBaseDepositAddresses(baseCtx, now.Add(-baseHDWatchWindow), baseHDWatchPerTick)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("base hd watched addresses lookup failed")
		}
		return
	}
	if len(addrs) == 0 || len(s.rpcs) < 2 {
		return
	}
	effConfs := uint64(max(s.baseHDMinConfirmations, confirmations))
	var minHead uint64
	for i, rpc := range s.rpcs {
		chainID, cErr := rpc.ChainID(baseCtx)
		if cErr != nil {
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(cErr).Msg("base hd watcher chain_id lookup failed")
			}
			return
		}
		if chainID != 8453 {
			s.cfg.Logger.Warn().Uint64("chain_id", chainID).Msg("base hd watcher skipping non-Base RPC")
			return
		}
		h, hErr := rpc.BlockNumber(baseCtx)
		if hErr != nil {
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(hErr).Msg("base hd watcher head lookup failed")
			}
			return
		}
		if i == 0 || h < minHead {
			minHead = h
		}
	}
	if minHead < effConfs {
		return
	}
	confirmedTip := minHead - effConfs

	verifiedThisTick := 0
	for _, addr := range addrs {
		if baseCtx.Err() != nil || verifiedThisTick >= baseHDVerifyPerTick {
			return
		}
		addrCtx, addrCancel := context.WithTimeout(baseCtx, baseHDPerAddressTimeout)
		startFrom := max(addr.FromBlock, addr.LastCheckedBlock)
		from := startFrom + 1
		var (
			effectiveTo   uint64
			candidates    []string
			discoveredSet map[string]bool
		)
		if from <= confirmedTip {
			to := min(confirmedTip, from+baseHDMaxScanBlocksPerTick-1)
			discovered, effTo, discErr := s.discoverBaseHDTxHashesAdaptive(addrCtx, addr.DepositAddressLow, from, to)
			if discErr != nil {
				addrCancel()
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(discErr).Str("account_id", addr.AccountID).Msg("base hd log discovery failed")
				}
				_ = bs.TouchBaseHDWatchCheck(ctx, addr.AccountID, addr.LastCheckedBlock, s.now().UTC())
				continue
			}
			effectiveTo = effTo
			candidates = discovered
			discoveredSet = make(map[string]bool, len(discovered))
			for _, h := range discovered {
				discoveredSet[h] = true
			}
		} else {
			effectiveTo = startFrom
		}

		// Include prior below_min_deposit rejections eligible under a lowered min_deposit_credits.
		if reeval, rErr := bs.ReevaluableBaseHDRejectedTxHashes(addrCtx, addr.AccountID, s.baseHDMinDepositCredits, baseHDVerifyPerAddressTick); rErr != nil {
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(rErr).Str("account_id", addr.AccountID).Msg("base hd re-evaluable rejected hash lookup failed")
			}
		} else if len(reeval) > 0 {
			seen := make(map[string]struct{}, len(candidates)+len(reeval))
			for _, h := range candidates {
				seen[h] = struct{}{}
			}
			for _, h := range reeval {
				if _, dup := seen[h]; !dup {
					seen[h] = struct{}{}
					candidates = append(candidates, h)
				}
			}
		}

		safeWatermark := effectiveTo
		hadInterrupt := false
		if len(candidates) > 0 {
			alreadyCredited, cErr := bs.CreditedBaseHDDepositTxHashes(addrCtx, addr.DepositAddressLow, candidates)
			if cErr != nil {
				addrCancel()
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(cErr).Str("account_id", addr.AccountID).Msg("base hd credited hash check failed")
				}
				_ = bs.TouchBaseHDWatchCheck(ctx, addr.AccountID, addr.LastCheckedBlock, s.now().UTC())
				continue
			}
			alreadyRejected, rErr := bs.RejectedBaseHDDepositTxHashes(addrCtx, addr.AccountID, candidates, s.baseHDMinDepositCredits)
			if rErr != nil {
				addrCancel()
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(rErr).Str("account_id", addr.AccountID).Msg("base hd rejected hash check failed")
				}
				_ = bs.TouchBaseHDWatchCheck(ctx, addr.AccountID, addr.LastCheckedBlock, s.now().UTC())
				continue
			}
			verifiedForAddr := 0
			for _, txHash := range candidates {
				if alreadyCredited[txHash] || alreadyRejected[txHash] {
					continue
				}
				if addrCtx.Err() != nil || verifiedThisTick >= baseHDVerifyPerTick || verifiedForAddr >= baseHDVerifyPerAddressTick {
					// Pin watermark before any unverified candidates so none can be skipped.
					safeWatermark = startFrom
					hadInterrupt = true
					break
				}
				verifiedThisTick++
				verifiedForAddr++
				v := verifyBaseHDTransferTx(addrCtx, s.rpcs, txHash, addr.DepositAddressLow, s.baseHDMinConfirmations, s.baseHDMinDepositCredits)
				if v.retryable || !v.final {
					// Never let a historical re-evaluated dust rejection (<= startFrom, not in this
					// tick's live log scan) freeze the forward block watermark when an RPC prunes old logs/receipts.
					if discoveredSet[txHash] && (v.blockNumber == 0 || v.blockNumber > startFrom) {
						hadInterrupt = true
						if v.blockNumber > startFrom {
							safeWatermark = min(safeWatermark, v.blockNumber-1)
						} else {
							safeWatermark = startFrom
						}
					}
					continue
				}
				if v.err != nil {
					reason := baseHDRejectReason(v.err)
					rejectThreshold := int64(0)
					if reason == "below_min_deposit" {
						rejectThreshold = s.baseHDMinDepositCredits
					}
					if recErr := bs.RecordRejectedBaseHDDepositTx(addrCtx, addr.AccountID, txHash, reason, rejectThreshold, v.blockNumber, s.now().UTC()); recErr != nil {
						hadInterrupt = true
						if v.blockNumber > startFrom {
							safeWatermark = min(safeWatermark, v.blockNumber-1)
						} else {
							safeWatermark = startFrom
						}
						if ctx.Err() == nil {
							s.cfg.Logger.Warn().Err(recErr).Str("account_id", addr.AccountID).Str("tx", txHash).Msg("base hd rejected tx persist failed")
						}
					}
					continue
				}
				bonus, crErr := bs.CreditBaseHDDeposit(addrCtx, addr.AccountID, v.fromLower, addr.DepositAddressLow, txHash, v.amountCredits, v.blockNumber, s.now().UTC())
				if crErr != nil {
					if !errors.Is(crErr, billing.ErrDepositTxAlreadyUsed) {
						hadInterrupt = true
						if v.blockNumber > startFrom {
							safeWatermark = min(safeWatermark, v.blockNumber-1)
						} else {
							safeWatermark = startFrom
						}
						if ctx.Err() == nil {
							s.cfg.Logger.Warn().Err(crErr).Str("account_id", addr.AccountID).Str("tx", txHash).Msg("base hd deposit auto-credit failed; retrying")
						}
					}
					continue
				}
				s.cfg.Logger.Info().Str("account_id", addr.AccountID).Int64("credits", v.amountCredits).Int64("bonus", bonus).Str("tx", txHash).Msg("Base HD USDC deposit credited")
			}
		}
		addrCancel()

		advanceTo := addr.LastCheckedBlock
		if safeWatermark > advanceTo {
			if !hadInterrupt && safeWatermark == confirmedTip && confirmedTip > baseHDScanOverlapBlocks {
				overlapTip := max(startFrom, confirmedTip-baseHDScanOverlapBlocks)
				if overlapTip > advanceTo {
					advanceTo = overlapTip
				}
			} else {
				advanceTo = safeWatermark
			}
		}
		_ = bs.TouchBaseHDWatchCheck(ctx, addr.AccountID, advanceTo, s.now().UTC())
	}
}

func isBaseLogRangeLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"block range",
		"log response size",
		"query returned more than",
		"more than 10000",
		"exceeds max block",
		"too many results",
		"range too large",
		"eth_getlogs range",
		"-32005",
		"-32602",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// discoverBaseHDTxHashesAdaptive runs discoverBaseHDTxHashes across all RPCs
// and halves the block range down to 1 block when an RPC returns a range-size or
// result-limit error, returning the scanned upper block alongside sorted hashes.
func (s *Service) discoverBaseHDTxHashesAdaptive(ctx context.Context, payToLower string, fromBlock, toBlock uint64) ([]string, uint64, error) {
	curTo := toBlock
	for {
		hashes, err := s.discoverBaseHDTxHashes(ctx, payToLower, fromBlock, curTo)
		if err == nil {
			return hashes, curTo, nil
		}
		if curTo <= fromBlock || ctx.Err() != nil || !isBaseLogRangeLimitError(err) {
			return nil, fromBlock, err
		}
		curTo = fromBlock + (curTo-fromBlock)/2
	}
}

// discoverBaseHDTxHashes queries ALL configured Base RPCs and returns the
// sorted, deduplicated union of Transfer candidate hashes. Failing closed when
// any RPC errors prevents advancing the watch watermark past a blind spot.
func (s *Service) discoverBaseHDTxHashes(ctx context.Context, payToLower string, fromBlock, toBlock uint64) ([]string, error) {
	if len(s.rpcs) < 2 {
		return nil, errors.New("at least two Base RPC endpoints are required")
	}
	topics := []string{transferTopic, "", addressTopic(payToLower)}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, rpc := range s.rpcs {
		hashes, err := rpc.LogTransactions(ctx, payout.USDCContractAddressBase, topics, fromBlock, toBlock)
		if err != nil {
			return nil, err
		}
		for _, h := range hashes {
			hl := strings.ToLower(strings.TrimSpace(h))
			if hl == "" {
				continue
			}
			if _, dup := seen[hl]; dup {
				continue
			}
			seen[hl] = struct{}{}
			out = append(out, hl)
		}
	}
	slices.Sort(out)
	return out, nil
}

// createBaseHDDepositIntent handles address-mode Base USDC deposit intent creation
// via the dedicated Base HD rail. It returns handled=true when it writes a response,
// or handled=false when the store lacks BaseHDDepositStore so the caller can fall through.
func (s *Service) createBaseHDDepositIntent(w http.ResponseWriter, r *http.Request, accountID string) bool {
	bs, ok := s.store.(BaseHDDepositStore)
	if !ok || !s.baseHDOpen() {
		if s.directOpen() {
			return false
		}
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "direct_deposits_unavailable", "Base HD USDC deposits are not enabled")
		return true
	}
	addr, err := bs.GetBaseDepositAddress(r.Context(), accountID)
	if err == nil {
		if rErr := bs.RefreshBaseHDWatchViewedIfStale(r.Context(), accountID, 0, s.now().UTC()); rErr != nil {
			s.cfg.Logger.Warn().Err(rErr).Str("account_id", accountID).Msg("refresh base hd watch failed")
		}
	} else if !errors.Is(err, billing.ErrBaseDepositAddressNotFound) {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("lookup base hd deposit address failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_lookup_failed", "Could not look up Base deposit address; retry shortly")
		return true
	} else {
		minHead, bErr := paymentStartBlockMin(r.Context(), s.rpcs)
		if bErr != nil {
			s.cfg.Logger.Warn().Err(bErr).Msg("base hd deposit intent RPC unavailable")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Base RPC unavailable; retry shortly")
			return true
		}
		anchorBlock := minHead - min(minHead, 10)
		addr, err = bs.GetOrCreateBaseDepositAddress(r.Context(), accountID, s.deriveDistinctBaseHDAddress, anchorBlock, s.now().UTC())
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("assign base hd deposit address failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_intent_failed", "Could not assign Base deposit address")
			return true
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"rail":              billing.BaseUSDCDepositRail,
		"mode":              "address",
		"dedicated_address": true,
		"deposit_address":   addr.DepositAddress,
		"pay_to":            addr.DepositAddress,
		"chain":             "base",
		"chain_id":          payout.PayoutChainID,
		"asset":             "USDC",
		"usdc_contract":     payout.USDCContractAddressBase,
		"min_confirmations": max(s.baseHDMinConfirmations, confirmations),
		"min_deposit_usdc":  formatUSDC(s.baseHDMinDepositCredits),
		"min_deposit_units": fmt.Sprintf("%d", s.baseHDMinDepositCredits),
		"status":            "open",
	})
	return true
}

// submitBaseHDDepositTx handles an explicit Base tx_hash claim against the
// account's dedicated HD deposit address. It returns handled=true when it wrote
// a final HTTP response, or handled=false when the caller should fall through
// to the legacy shared-PayTo deposit flow.
func (s *Service) submitBaseHDDepositTx(w http.ResponseWriter, r *http.Request, accountID, txHash string) bool {
	bs, ok := s.store.(BaseHDDepositStore)
	if !ok || !s.baseHDOpen() {
		return false
	}
	addr, err := bs.GetBaseDepositAddress(r.Context(), accountID)
	if errors.Is(err, billing.ErrBaseDepositAddressNotFound) {
		if !s.directOpen() {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "base_address_not_assigned", "Request a Base deposit address first before submitting a transaction")
			return true
		}
		return false
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("base hd address lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_lookup_failed", "Could not look up Base deposit address; retry shortly")
		return true
	}
	if alreadyOwn, aErr := bs.IsBaseHDDepositCreditedToAccount(r.Context(), accountID, addr.DepositAddressLow, txHash); aErr == nil && alreadyOwn {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return true
	}
	v := verifyBaseHDTransferTx(r.Context(), s.rpcs, txHash, addr.DepositAddressLow, s.baseHDMinConfirmations, s.baseHDMinDepositCredits)
	if v.err != nil {
		if v.retryable {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Base RPC unavailable; retry shortly")
			return true
		}
		if errors.Is(v.err, errBaseHDBelowMinDeposit) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "below_min_deposit", fmt.Sprintf("USDC deposit (%s) is below the minimum deposit of %s USDC", formatUSDC(v.amountCredits), formatUSDC(s.baseHDMinDepositCredits)))
			return true
		}
		if errors.Is(v.err, errDirectTransferNotCreditable) && s.directOpen() {
			// Fall through to legacy shared-PayTo verification in case the buyer used Wallet Connect.
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_deposit_tx", v.err.Error())
		return true
	}
	if !v.final {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":            "pending",
			"rail":              billing.BaseUSDCDepositRail,
			"dedicated_address": true,
			"tx_hash":           txHash,
			"confirmations":     v.confirmations,
			"min_confirmations": max(s.baseHDMinConfirmations, confirmations),
			"message":           "Transaction is confirming on Base; retry shortly.",
		})
		return true
	}
	bonus, crErr := bs.CreditBaseHDDeposit(r.Context(), accountID, v.fromLower, addr.DepositAddressLow, txHash, v.amountCredits, v.blockNumber, s.now().UTC())
	if errors.Is(crErr, billing.ErrDepositTxAlreadyUsed) {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return true
	}
	if crErr != nil {
		s.cfg.Logger.Warn().Err(crErr).Str("account_id", accountID).Str("tx", txHash).Msg("credit base hd deposit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_credit_failed", "Could not credit deposit")
		return true
	}
	b, _ := s.store.PrepaidBalanceFor(r.Context(), accountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":              "credited",
		"rail":                billing.BaseUSDCDepositRail,
		"dedicated_address":   true,
		"tx_hash":             txHash,
		"credited_usdc":       formatUSDC(v.amountCredits),
		"referral_bonus_usdc": formatUSDC(bonus),
		"available":           formatUSDC(b.Available()),
		"usdc_available":      formatUSDC(b.USDCAvailable()),
		"credit_balance":      formatUSDC(b.PromoAvailable()),
	})
	return true
}

func tronRejectReason(err error) string {
	switch {
	case errors.Is(err, errTronBelowMinDeposit):
		return "below_min_deposit"
	case errors.Is(err, errTronTransferNotCreditable):
		return "not_creditable"
	default:
		return "invalid_tx"
	}
}

func (s *Service) reconcileTronDeposits(ctx context.Context, ts TronDepositStore) {
	budget := s.tronTickBudget
	if budget <= 0 {
		budget = tronReconcileTickBudget
	}
	tronCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	now := s.now().UTC()
	addrs, err := ts.RecentlyViewedTronDepositAddresses(tronCtx, now.Add(-tronWatchWindow), tronWatchPerTick)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("tron watched addresses lookup failed")
		}
		return
	}
	verifiedThisTick := 0
	for _, addr := range addrs {
		if tronCtx.Err() != nil || verifiedThisTick >= tronVerifyPerTick {
			return
		}
		candidates := s.discoverRecentTronTxIDs(tronCtx, addr.TronAddress)
		if tronCtx.Err() != nil {
			return
		}
		if len(candidates) > 0 {
			alreadyCredited, cErr := ts.CreditedTronDepositTxIDs(tronCtx, candidates)
			if cErr != nil {
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(cErr).Str("account_id", addr.AccountID).Msg("tron credited txid check failed")
				}
				continue
			}
			alreadyRejected, rErr := ts.RejectedTronDepositTxIDs(tronCtx, addr.AccountID, candidates, s.tronMinDepositCredits)
			if rErr != nil {
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(rErr).Str("account_id", addr.AccountID).Msg("tron rejected txid check failed")
				}
				continue
			}
			verifiedForAddr := 0
			for _, txid := range candidates {
				if alreadyCredited[txid] || alreadyRejected[txid] {
					continue
				}
				if tronCtx.Err() != nil || verifiedThisTick >= tronVerifyPerTick || verifiedForAddr >= tronVerifyPerAddressPerTick {
					break
				}
				verifiedThisTick++
				verifiedForAddr++
				v := verifyTronTRC20Tx(tronCtx, s.tronRPCs, txid, s.tronContractHex20, addr.TronHexAddress, s.tronMinConfirmations, s.tronMinDepositCredits)
				if v.err != nil {
					if v.final && !v.retryable {
						reason := tronRejectReason(v.err)
						rejectThreshold := int64(0)
						if reason == "below_min_deposit" {
							rejectThreshold = s.tronMinDepositCredits
						}
						if recErr := ts.RecordRejectedTronDepositTx(tronCtx, addr.AccountID, txid, reason, rejectThreshold, s.now().UTC()); recErr != nil && ctx.Err() == nil {
							s.cfg.Logger.Warn().Err(recErr).Str("account_id", addr.AccountID).Str("txid", txid).Msg("tron rejected txid persist failed")
						}
					}
					continue
				}
				if !v.final {
					continue
				}
				bonus, crErr := ts.CreditTronDeposit(tronCtx, addr.AccountID, v.fromTronAddr, addr.TronAddress, txid, v.amountCredits, v.blockNumber, v.blockTimestampMs, s.now().UTC())
				if crErr != nil {
					if !errors.Is(crErr, billing.ErrDepositTxAlreadyUsed) && ctx.Err() == nil {
						s.cfg.Logger.Warn().Err(crErr).Str("account_id", addr.AccountID).Str("txid", txid).Msg("tron deposit auto-credit failed; retrying")
					}
					continue
				}
				s.cfg.Logger.Info().Str("account_id", addr.AccountID).Int64("credits", v.amountCredits).Int64("bonus", bonus).Str("txid", txid).Msg("Tron TRC-20 USDT deposit credited")
			}
		}
		_ = ts.TouchTronDepositWatchCheck(ctx, addr.AccountID, s.now().UTC())
	}
}

func (s *Service) discoverRecentTronTxIDs(ctx context.Context, tronAddress string) []string {
	for _, rpc := range s.tronRPCs {
		txids, err := rpc.ListRecentTRC20To(ctx, tronAddress, s.tronContract, 20)
		if err == nil {
			return txids
		}
	}
	return nil
}

func (s *Service) createTronDepositIntent(w http.ResponseWriter, r *http.Request, accountID string) {
	ts, ok := s.store.(TronDepositStore)
	if !ok || !s.tronOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "tron_deposits_unavailable", "Tron TRC-20 USDT deposits are not enabled")
		return
	}
	addr, err := ts.GetOrCreateTronDepositAddress(r.Context(), accountID, s.tronHD.DeriveAddress, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("assign tron deposit address failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_intent_failed", "Could not assign Tron deposit address")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"rail":              billing.TronDepositRail,
		"chain":             "tron",
		"asset":             "USDT",
		"deposit_address":   addr.TronAddress,
		"pay_to":            addr.TronAddress,
		"usdt_contract":     s.tronContract,
		"min_confirmations": s.tronMinConfirmations,
		"min_deposit_usdt":  formatUSDC(s.tronMinDepositCredits),
		"min_deposit_units": fmt.Sprintf("%d", s.tronMinDepositCredits),
		"status":            "open",
	})
}

func (s *Service) submitTronDepositTx(w http.ResponseWriter, r *http.Request, accountID, rawTxID string) {
	ts, ok := s.store.(TronDepositStore)
	if !ok || !s.tronOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "tron_deposits_unavailable", "Tron TRC-20 USDT deposits are not open")
		return
	}
	txid := strings.ToLower(strings.TrimSpace(rawTxID))
	if !tronTxIDPattern.MatchString(txid) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_tx_hash", "tx_hash must be a 64-character hex Tron transaction ID")
		return
	}
	addr, err := ts.GetTronDepositAddress(r.Context(), accountID)
	if errors.Is(err, billing.ErrTronDepositAddressNotFound) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "tron_address_not_assigned", "Request a Tron deposit address first before submitting a transaction")
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("tron address lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_lookup_failed", "Could not look up Tron deposit address; retry shortly")
		return
	}
	if alreadyOwn, aErr := ts.IsTronDepositCreditedToAccount(r.Context(), accountID, txid); aErr == nil && alreadyOwn {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	v := verifyTronTRC20Tx(r.Context(), s.tronRPCs, txid, s.tronContractHex20, addr.TronHexAddress, s.tronMinConfirmations, s.tronMinDepositCredits)
	if v.err != nil {
		if v.retryable {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Tron RPC unavailable; retry shortly")
			return
		}
		if errors.Is(v.err, errTronBelowMinDeposit) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "below_min_deposit", fmt.Sprintf("USDT deposit (%s) is below the minimum deposit of %s USDT", formatUSDC(v.amountCredits), formatUSDC(s.tronMinDepositCredits)))
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_deposit_tx", v.err.Error())
		return
	}
	if !v.final {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":            "pending",
			"rail":              billing.TronDepositRail,
			"tx_hash":           txid,
			"confirmations":     v.confirmations,
			"min_confirmations": s.tronMinConfirmations,
			"message":           "Transaction is confirming on Tron; retry shortly.",
		})
		return
	}
	bonus, err := ts.CreditTronDeposit(r.Context(), accountID, v.fromTronAddr, addr.TronAddress, txid, v.amountCredits, v.blockNumber, v.blockTimestampMs, s.now().UTC())
	if errors.Is(err, billing.ErrDepositTxAlreadyUsed) {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("txid", txid).Msg("credit tron deposit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_credit_failed", "Could not credit deposit")
		return
	}
	b, _ := s.store.PrepaidBalanceFor(r.Context(), accountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":              "credited",
		"rail":                billing.TronDepositRail,
		"tx_hash":             txid,
		"credited_usdc":       formatUSDC(v.amountCredits),
		"credited_usdt":       formatUSDC(v.amountCredits),
		"referral_bonus_usdc": formatUSDC(bonus),
		"available":           formatUSDC(b.Available()),
		"usdc_available":      formatUSDC(b.USDCAvailable()),
		"credit_balance":      formatUSDC(b.PromoAvailable()),
	})
}

func (s *Service) createDepositIntent(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Rail            string `json:"rail"`
		Mode            string `json:"mode"`
		SenderAddress   string `json:"sender_address"`
		SenderSignature string `json:"sender_signature"`
		TsUtc           uint64 `json:"ts_utc"`
		Amount          string `json:"amount"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	switch rail := strings.ToLower(strings.TrimSpace(req.Rail)); rail {
	case "", billing.BaseUSDCDepositRail:
	case billing.TronDepositRail:
		s.createTronDepositIntent(w, r, accountID)
		return
	default:
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_rail", "Unsupported deposit rail")
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		if strings.TrimSpace(req.SenderAddress) != "" {
			mode = "wallet"
		} else {
			mode = "address"
		}
	}
	if mode == "address" && strings.TrimSpace(req.SenderAddress) == "" && s.baseHDOpen() {
		if s.createBaseHDDepositIntent(w, r, accountID) {
			return
		}
	}
	ds, ok := s.store.(DirectDepositStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "direct_deposits_unavailable", "Direct deposits are not enabled")
		return
	}
	if s.cfg.PayTo == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "deposits_closed", "Base USDC deposit address is not configured")
		return
	}
	amtCredits, err := parseUSDC(strings.TrimSpace(req.Amount))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount", err.Error())
		return
	}
	senderCanon := ""
	if mode == "wallet" || strings.TrimSpace(req.SenderAddress) != "" {
		mode = "wallet"
		c, cErr := payout.ParseAndCanonicalizeEIP55(req.SenderAddress)
		if cErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_sender_address", "Sender address must be a valid EVM address")
			return
		}
		if s.verifyingContract == "" {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "verifying_contract_unset", "Wallet deposit verification is not configured")
			return
		}
		nowUnix := s.now().UTC().Unix()
		if req.TsUtc == 0 || req.TsUtc > math.MaxInt64 || int64(req.TsUtc) > nowUnix+120 || nowUnix-int64(req.TsUtc) > 300 {
			writeError(w, http.StatusForbidden, "invalid_request_error", "sender_proof_required", "Wallet deposit intents require a fresh EIP-712 ownership signature")
			return
		}
		payToCanon, pErr := payout.ParseAndCanonicalizeEIP55(s.cfg.PayTo)
		if pErr != nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "deposits_closed", "Base USDC deposit address is not valid")
			return
		}
		if _, vErr := payout.VerifyWalletDepositIntentEIP712(payout.WalletDepositIntentEIP712Inputs{
			AccountID:         accountID,
			SenderAddr:        c,
			PayToAddr:         payToCanon,
			AmountUnits:       uint64(amtCredits),
			TsUtc:             req.TsUtc,
			VerifyingContract: s.verifyingContract,
		}, strings.TrimSpace(req.SenderSignature)); vErr != nil {
			writeError(w, http.StatusForbidden, "invalid_request_error", "sender_proof_required", "Wallet deposit intents require a valid EIP-712 ownership signature from sender_address")
			return
		}
		senderCanon = strings.ToLower(c)
	}
	var fromBlock uint64
	if len(s.rpcs) > 0 {
		blk, bErr := paymentStartBlock(r.Context(), s.rpcs)
		if bErr != nil {
			s.cfg.Logger.Warn().Err(bErr).Msg("deposit intent RPC unavailable")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Base RPC unavailable; retry shortly")
			return
		}
		fromBlock = blk
	}
	intent, err := ds.CreateDepositIntent(r.Context(), accountID, s.cfg.PayTo, mode, senderCanon, amtCredits, fromBlock, s.now())
	if errors.Is(err, billing.ErrPrepaidTooManyPending) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "too_many_pending_intents", "Too many open deposit intents")
		return
	}
	if errors.Is(err, billing.ErrPrepaidInvalid) || errors.Is(err, billing.ErrDepositAmountNotWholeCents) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_intent", err.Error())
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("create deposit intent failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_intent_failed", "Could not create deposit intent")
		return
	}
	payToDisplay, cErr := payout.ParseAndCanonicalizeEIP55(intent.PayTo)
	if cErr != nil {
		payToDisplay = intent.PayTo
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":             intent.ID,
		"mode":           intent.Mode,
		"pay_to":         payToDisplay,
		"chain":          "base",
		"chain_id":       payout.PayoutChainID,
		"usdc_contract":  payout.USDCContractAddressBase,
		"expected_usdc":  formatUSDC(intent.ExpectedCredits),
		"unique_usdc":    formatUSDC(intent.UniqueCredits),
		"unique_units":   fmt.Sprintf("%d", intent.UniqueCredits),
		"expected_units": fmt.Sprintf("%d", intent.ExpectedCredits),
		"from_block":     intent.FromBlock,
		"expires_at_utc": intent.ExpiresAtUTC,
		"status":         intent.Status,
	})
}

func (s *Service) submitDepositTx(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Rail      string `json:"rail"`
		IntentID  string `json:"intent_id"`
		TxHash    string `json:"tx_hash"`
		TxID      string `json:"txid"`
		Signature string `json:"signature"`
		TsUtc     uint64 `json:"ts_utc"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	switch rail := strings.ToLower(strings.TrimSpace(req.Rail)); rail {
	case "", billing.BaseUSDCDepositRail:
	case billing.TronDepositRail:
		s.submitTronDepositTx(w, r, accountID, cmp.Or(req.TxHash, req.TxID))
		return
	default:
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_rail", "Unsupported deposit rail")
		return
	}
	txHash := strings.ToLower(strings.TrimSpace(req.TxHash))
	txHash32, err := payout.DecodeNonce32(txHash)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_tx_hash", "tx_hash must be a 0x-prefixed 32-byte transaction hash")
		return
	}
	intentID := strings.TrimSpace(req.IntentID)
	if intentID == "" && s.submitBaseHDDepositTx(w, r, accountID, txHash) {
		return
	}
	ds, ok := s.store.(DirectDepositStore)
	if !ok || !s.directOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "direct_deposits_unavailable", "Direct deposits are not open")
		return
	}
	v := verifyDirectTransferTx(r.Context(), s.rpcs, txHash, s.cfg.PayTo)
	if v.err != nil {
		if v.retryable {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Base RPC unavailable; retry shortly")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_deposit_tx", v.err.Error())
		return
	}
	if !v.final {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":  "pending",
			"tx_hash": txHash,
			"message": "Transaction is confirming on Base; retry shortly.",
		})
		return
	}
	fromLower, amtCredits, blockNum := v.fromLower, v.amountCredits, v.blockNumber

	if alreadyOwn, aErr := ds.IsDirectDepositCreditedToAccount(r.Context(), accountID, txHash); aErr == nil && alreadyOwn {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	nowUTC := s.now().UTC()
	verifyClaimSig := func(sigHex string, tsUtc uint64) bool {
		if sigHex == "" || s.verifyingContract == "" {
			return false
		}
		nowUnix := nowUTC.Unix()
		if tsUtc == 0 || tsUtc > math.MaxInt64 || int64(tsUtc) > nowUnix+120 || nowUnix-int64(tsUtc) > 300 {
			return false
		}
		_, vErr := payout.VerifyDirectDepositClaimEIP712(fromLower, payout.DirectDepositClaimEIP712Inputs{
			AccountID:         accountID,
			TxHash32:          txHash32,
			TsUtc:             tsUtc,
			VerifyingContract: s.verifyingContract,
		}, sigHex)
		return vErr == nil
	}

	sigHex := strings.TrimSpace(req.Signature)
	if intentID != "" {
		intent, gErr := ds.GetDepositIntent(r.Context(), accountID, intentID)
		if gErr != nil {
			writeError(w, http.StatusNotFound, "invalid_request_error", "intent_not_found", "Deposit intent not found")
			return
		}
		expAt, pErr := time.Parse(time.RFC3339Nano, intent.ExpiresAtUTC)
		if intent.Status != "open" || pErr != nil || !nowUTC.Before(expAt) {
			writeError(w, http.StatusGone, "invalid_request_error", "intent_expired", "Deposit intent has expired; open a new deposit intent")
			return
		}
		if blockNum <= intent.FromBlock {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "tx_predates_intent", "Transaction was mined before this deposit intent was created")
			return
		}
		if intent.Mode == "address" {
			walletPriorityConflict := false
			if wl, ok := ds.(interface {
				HasOpenWalletIntentForSender(ctx context.Context, senderLower string, blockNumber uint64, now time.Time) (bool, error)
			}); ok {
				hasWallet, hErr := wl.HasOpenWalletIntentForSender(r.Context(), fromLower, blockNum, nowUTC)
				if hErr != nil {
					writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_lookup_failed", "Could not verify deposit intent priority; retry shortly")
					return
				}
				walletPriorityConflict = hasWallet
			}
			if walletPriorityConflict || amtCredits != intent.UniqueCredits || amtCredits%10_000 == 0 || intent.UniqueCredits%10_000 == 0 {
				if !verifyClaimSig(sigHex, req.TsUtc) {
					writeError(w, http.StatusForbidden, "invalid_request_error", "amount_mismatch", "Exchange/address deposit conflicts with an open wallet intent or does not match unique quote and lacks a valid EIP-712 sender claim signature")
					return
				}
			}
		}
	} else {
		// Without an explicit intent ID, match an open, unexpired, EIP-712-verified wallet intent
		// directly in SQLite (not limited to global top-20) or require an EIP-712 DirectDepositClaim
		// signature from Transfer.From.
		if matched, fErr := ds.FindOpenWalletIntent(r.Context(), accountID, fromLower, blockNum, nowUTC); fErr == nil && matched.ID != "" {
			intentID = matched.ID
		} else if !verifyClaimSig(sigHex, req.TsUtc) {
			writeError(w, http.StatusForbidden, "invalid_request_error", "sender_proof_required", "Provide an open deposit intent or valid EIP-712 proof from the sending Base wallet")
			return
		}
	}

	bonus, err := ds.CreditDirectDeposit(r.Context(), accountID, intentID, fromLower, s.cfg.PayTo, txHash, amtCredits, blockNum, nowUTC)
	if errors.Is(err, billing.ErrDepositTxAlreadyUsed) {
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	if errors.Is(err, billing.ErrDepositIntentExpired) {
		writeError(w, http.StatusGone, "invalid_request_error", "intent_expired", "Deposit intent has expired")
		return
	}
	if errors.Is(err, billing.ErrDepositSenderMismatch) {
		writeError(w, http.StatusForbidden, "invalid_request_error", "sender_mismatch", "Transaction sender does not match wallet intent")
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("credit direct deposit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_credit_failed", "Could not credit deposit")
		return
	}
	b, _ := s.store.PrepaidBalanceFor(r.Context(), accountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":              "credited",
		"tx_hash":             txHash,
		"credited_usdc":       formatUSDC(amtCredits),
		"referral_bonus_usdc": formatUSDC(bonus),
		"available":           formatUSDC(b.Available()),
		"usdc_available":      formatUSDC(b.USDCAvailable()),
		"credit_balance":      formatUSDC(b.PromoAvailable()),
	})
}

func (s *Service) topUp(w http.ResponseWriter, r *http.Request, accountID string) {
	if !s.open() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "payments_closed", "Wallet payments are not open")
		return
	}
	amount, err := parseUSDC(r.URL.Query().Get("amount"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount", err.Error())
		return
	}
	want := requirementsFor(s.cfg.PayTo, amount)
	refuse := func(reason string) {
		body := paymentRequired{
			X402Version: x402Version, Error: reason, Accepts: []requirements{want},
			Resource: resource{URL: r.Header.Get(ResourceURLHeader), Description: "Malibu prepaid balance: " + formatUSDC(amount) + " USDC", MimeType: "application/json"},
		}
		w.Header().Set(requiredHeader, encodeHeader(body))
		writeJSON(w, http.StatusPaymentRequired, body)
	}
	header := r.Header.Get(signatureHeader)
	if header == "" {
		refuse("Payment required")
		return
	}
	now := s.now().UTC()
	paid, err := parsePayment(header, want, now)
	if err != nil {
		refuse(err.Error())
		return
	}
	unavailable := func(err error, msg string) {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg(msg)
		writeError(w, http.StatusServiceUnavailable, "server_error", "payment_unavailable", "Payments are unavailable; retry with the same payment")
	}
	// The payment is recorded before the facilitator sees it, so neither the
	// facilitator nor anyone it tells can claim it for another account, and only
	// a transfer after this block counts.
	block, err := paymentStartBlock(r.Context(), s.rpcs)
	if err != nil {
		unavailable(err, "prepaid RPC unavailable")
		return
	}
	stored, err := s.store.BeginPrepaidPayment(r.Context(), billing.PrepaidPayment{Payer: paid.payer, Nonce: paid.nonce, AccountID: accountID,
		PayTo: s.cfg.PayTo, AmountCredits: amount, FromBlock: block, ValidBefore: paid.validBefore}, now)
	if errors.Is(err, billing.ErrPrepaidTooManyPending) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "too_many_pending_payments", "Too many payments are pending; wait for them to finish")
		return
	}
	if errors.Is(err, billing.ErrPrepaidPaymentConflict) {
		writeError(w, http.StatusConflict, "invalid_request_error", "payment_already_used", "This payment was already used")
		return
	}
	if err != nil {
		unavailable(err, "prepaid payment record failed")
		return
	}
	// Once recorded, the payment finishes even if the buyer disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), facilitatorTimeout+s.wait)
	defer cancel()
	refused := ""
	if stored.Status == "pending" {
		var settled struct {
			Success     bool   `json:"success"`
			ErrorReason string `json:"errorReason"`
		}
		request := map[string]any{"x402Version": x402Version, "paymentPayload": paid.raw, "paymentRequirements": want}
		if err := s.facilitator(ctx, "settle", request, &settled); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("prepaid settle call failed; the chain decides")
		} else if !settled.Success {
			refused = cmp.Or(settled.ErrorReason, "not accepted")
		}
	}
	deadline := time.Now().Add(s.wait)
	for stored.Status == "pending" {
		next, err := s.reconcile(ctx, stored)
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("prepaid payment check failed; retrying")
		} else {
			stored = next
		}
		if stored.Status != "pending" || refused != "" || !time.Now().Add(s.poll).Before(deadline) {
			break
		}
		time.Sleep(s.poll)
	}
	switch {
	case stored.Status == "credited":
		w.Header().Set(responseHeader, encodeHeader(map[string]any{"success": true, "transaction": stored.TxHash, "network": network, "payer": stored.Payer}))
		s.writeBalance(w, r.WithContext(ctx), accountID, http.StatusOK, "credited")
	case stored.Status == "expired":
		refuse("Payment did not reach the chain; sign a new one")
	case refused != "":
		refuse("Payment refused: " + refused)
	default:
		// The background check credits it.
		s.writeBalance(w, r.WithContext(ctx), accountID, http.StatusAccepted, "pending")
	}
}

func (s *Service) facilitator(ctx context.Context, action string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.cfg.FacilitatorURL, "/")+"/"+action, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return payout.WithoutURL(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	// Facilitators answer a refused payment with a 4xx and the same JSON.
	if resp.StatusCode >= 500 || json.Unmarshal(answer, out) != nil {
		return fmt.Errorf("facilitator %s: HTTP %d", action, resp.StatusCode)
	}
	return nil
}

// CurrentBaseBlockNumber returns the highest verified Base head block across
// configured RPC endpoints for anchoring crypto promo claims.
func (s *Service) CurrentBaseBlockNumber(ctx context.Context) (uint64, error) {
	if len(s.rpcs) < 2 {
		return 0, errors.New("at least two Base RPC endpoints are required")
	}
	return paymentStartBlock(ctx, s.rpcs)
}

// CurrentTronBlockTimestampMs returns the highest verified Tron head block
// timestamp (Unix ms) across configured Tron RPC endpoints for anchoring
// tron_trc20 promo claims so clock lag cannot admit retroactive deposits.
func (s *Service) CurrentTronBlockTimestampMs(ctx context.Context) (int64, error) {
	if len(s.tronRPCs) < 2 {
		return 0, errors.New("at least two Tron RPC endpoints are required")
	}
	var maxTS int64
	for _, rpc := range s.tronRPCs {
		ts, err := rpc.GetNowBlockTimestampMs(ctx)
		if err != nil {
			return 0, err
		}
		if ts <= 0 {
			return 0, errors.New("tron rpc returned invalid block timestamp")
		}
		if ts > maxTS {
			maxTS = ts
		}
	}
	return maxTS, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": typ, "code": code, "message": message}})
}
