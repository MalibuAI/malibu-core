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
	pendingPerTick             = 20
	baseHDWatchPerTick         = 100
	baseHDWatchWindow          = 24 * time.Hour
	baseHDWatchRefreshInterval = 5 * time.Minute
	baseHDVerifyPerTick        = 10
	baseHDVerifyPerAddressTick = 4
	baseHDReconcileTickBudget  = 8 * time.Second
	baseHDPerAddressTimeout    = 2 * time.Second
	baseHDScanTimeout          = 2500 * time.Millisecond
	baseHDScanOverlapBlocks    = 3
	// baseHDScanBlocks is one shared log lookup: about 16 minutes of Base's
	// 0.2-second blocks.
	baseHDScanBlocks = 5_000
	// baseHDScanAddresses share one lookup. An address whose lookups fail is
	// moved into ever smaller groups until it is looked up alone, so an address
	// flooded with transfers cannot stop deposits to the others.
	baseHDScanAddresses = 50
	baseHDSoloStrikes   = 5 // 50 >> 5 == 1
	baseHDMaxStrikes    = baseHDSoloStrikes + 5
	// Each tick spends at most this many lookups, a few at a time, and this
	// share of its time and verifications on the newest blocks. The rest is
	// kept for older blocks.
	baseHDHeadScansPerTick  = 20
	baseHDHeadScansAtOnce   = 4
	baseHDHeadVerifyPerTick = 6
	// baseHDCatchUpScansPerTick bounds the extra lookups that bring returning
	// addresses up to date.
	baseHDCatchUpScansPerTick = 6
	tronWatchPerTick          = 20
	// Tron addresses are checked every tick for 2 hours after the buyer viewed
	// them, then every 10 minutes for the rest of the first day, then every
	// hour until 7 days have passed: providers also limit requests per day. When more are due
	// than fit in a tick, the recently viewed ones go first.
	tronActiveWindow        = 2 * time.Hour
	tronWatchWindow         = 7 * 24 * time.Hour
	tronRecentCheckInterval = 10 * time.Minute
	tronRecentWindow        = 24 * time.Hour
	tronOldCheckInterval    = time.Hour
	tronPendingTTL          = 5 * time.Minute
	// The most the listing API returns in one page.
	tronDiscoverLimit           = 200
	tronVerifyPerTick           = 10
	tronIdleVerifyReserve       = 3
	tronVerifyPerAddressPerTick = 4
	tronReconcileTickBudget     = 12 * time.Second
	// tronUnresolvedRecheck is how soon an idle address is checked again when
	// the last check could not decide everything.
	tronUnresolvedRecheck = time.Minute
	// tronSubmitPerHour bounds the lookups of submitted transactions for all
	// accounts together. They share the endpoints' daily quotas with the
	// background checks, which must keep working.
	tronSubmitPerHour = 250
	tronSubmitTimeout = 8 * time.Second
	tronSubmitMaxWait = 4 * time.Second // for the lookup before this one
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
	RecentlyViewedTronDepositAddresses(ctx context.Context, due billing.TronWatchDue, limit int) ([]billing.TronDepositAddress, error)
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
	TouchBaseHDWatchChecks(ctx context.Context, checks []billing.BaseHDWatchCheck, now time.Time) error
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
	keySpendAlertLastPrune  atomic.Int64
	alertClient             *webhook.Client
	alertClientOnce         sync.Once
	cfg                     Config
	verifyingContract       string
	store                   Store
	rpcs                    []chain
	baseHD                  *BaseHDKey
	baseHDMinConfirmations  int
	baseHDMinDepositCredits int64
	baseHDTickBudget        time.Duration
	baseHDLookupTimeout     time.Duration
	// Failed lookups in a row per account, for the newest and the older blocks.
	// Only the reconcile worker's own goroutine reads or writes them: the
	// parallel lookups never do, so they need no lock.
	baseHDHeadStrikes     map[string]int
	baseHDCatchUpStrikes  map[string]int
	tronHD                *TronHDKey
	tronRPCs              []tronChain
	tronContract          string
	tronContractHex20     string
	tronMinConfirmations  int
	tronMinDepositCredits int64
	tronTickBudget        time.Duration
	tronSubmits           hourlyBudget
	// tronSubmitSlot lets one submitted transaction be looked up at a time, so
	// submissions cannot queue up in front of the background checks.
	tronSubmitSlot chan struct{}
	// tronPending holds one transfer per account that is still
	// confirming: account id -> tronPendingDeposit. Display only.
	tronPending                sync.Map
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
	trialCards        sync.Mutex
	trialCardsRetryAt time.Time
	passRadarSync     sync.Mutex
	// planStops allows one pass over unfinished plan stops at a time and
	// guards planStopsRetryAt, planStopsCursor and planStopFailures, the
	// failures in a row of each stop.
	planStops        sync.Mutex
	planStopsRetryAt time.Time
	planStopsCursor  billing.UnfinishedPlanStop
	planStopFailures map[billing.UnfinishedPlanStop]int
	planStopBudget   time.Duration // of one pass
	// passStopLocks serializes Pass stop calls per account.
	passStopLocks       sync.Map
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
	s := &Service{cfg: cfg, store: store, baseHDTickBudget: baseHDReconcileTickBudget, baseHDLookupTimeout: baseHDScanTimeout, baseHDHeadStrikes: map[string]int{}, baseHDCatchUpStrikes: map[string]int{}, tronTickBudget: tronReconcileTickBudget, tronSubmitSlot: make(chan struct{}, 1), planStopBudget: planStopPassCap, client: &http.Client{Timeout: facilitatorTimeout}, now: time.Now, wait: settleWait, poll: settlePoll}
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
		s.startPlanStopRetry(ctx)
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
		tronMeta := map[string]any{
			"enabled":           true,
			"chain":             "tron",
			"asset":             "USDT",
			"usdt_contract":     s.tronContract,
			"min_confirmations": s.tronMinConfirmations,
			"min_deposit_usdt":  formatUSDC(s.tronMinDepositCredits),
			"min_deposit_units": fmt.Sprintf("%d", s.tronMinDepositCredits),
		}
		if p, ok := s.pendingTronDeposit(accountID); ok {
			tronMeta["pending_deposit"] = map[string]any{
				"amount_usdt":   formatUSDC(p.credits),
				"confirmations": p.confirmations,
			}
		}
		body["tron_trc20"] = tronMeta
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
	baseCtx, cancel := context.WithTimeout(ctx, budget*3/8)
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

	run := &baseHDScanRun{s: s, bs: bs, parent: ctx, confirmedTip: confirmedTip}
	watched := make([]*baseHDWatched, 0, len(addrs))
	for _, a := range addrs {
		watched = append(watched, &baseHDWatched{BaseDepositAddress: a, cursor: max(a.FromBlock, a.LastCheckedBlock)})
	}
	// Each part gets its own time, whatever the calls before it used. Catch-up
	// always has room for one lookup that runs into its full timeout.
	headCtx, headCancel := context.WithTimeout(ctx, budget*5/8)
	run.scanNewest(headCtx, watched)
	headCancel()
	catchUpCtx, catchUpCancel := context.WithTimeout(ctx, budget*3/8)
	run.catchUp(catchUpCtx, watched)
	catchUpCancel()

	// Addresses that got no turn go first next tick. Addresses with many
	// transfers or failing lookups go last, so neither can starve the others.
	slices.SortStableFunc(watched, func(a, b *baseHDWatched) int {
		return cmp.Compare(a.rotation(confirmedTip), b.rotation(confirmedTip))
	})
	run.touch(watched)
}

// baseHDWatched is one watched deposit address during a tick. Every block up to
// cursor has been checked for it.
type baseHDWatched struct {
	billing.BaseDepositAddress
	cursor uint64
	// held stops further catch-up this tick after a transfer or a lookup that
	// has to be retried.
	held bool
	// seen reports that the newest blocks were looked up this tick, turn that a
	// catch-up lookup started at this address, and failed that one failed.
	seen, turn, failed bool
	// reevaluated and verified bound this address's work per tick.
	reevaluated bool
	verified    int
}

func (w *baseHDWatched) behind(tip uint64) bool {
	return w.cursor+baseHDScanOverlapBlocks < tip
}

func (w *baseHDWatched) rotation(tip uint64) int {
	switch {
	case w.verified > 0 || w.failed:
		return 2
	case !w.seen || w.held || (w.behind(tip) && !w.turn):
		return 0
	default:
		return 1
	}
}

// baseHDScanSize returns how many addresses and blocks a lookup may cover for
// addresses with this many failed lookups in a row.
func baseHDScanSize(strikes int) (addresses int, blocks uint64) {
	return max(1, baseHDScanAddresses>>strikes), baseHDScanBlocks >> max(0, strikes-baseHDSoloStrikes)
}

func recordBaseHDLookup(strikes map[string]int, group []*baseHDWatched, err error) {
	for _, w := range group {
		if err == nil {
			// Only a full-size range clears an address. One that needed a
			// shorter range steps back slowly and stays on its own.
			if n := strikes[w.AccountID]; n > baseHDSoloStrikes {
				strikes[w.AccountID] = n - 1
			} else {
				delete(strikes, w.AccountID)
			}
			continue
		}
		w.failed = true
		strikes[w.AccountID] = min(strikes[w.AccountID]+1, baseHDMaxStrikes)
	}
}

// scanNewest looks up the newest blocks for every address, so a deposit sent
// now is credited now even while its address still has older blocks to check.
// Addresses whose lookups failed before come last, in smaller groups.
func (r *baseHDScanRun) scanNewest(ctx context.Context, watched []*baseHDWatched) {
	strikes := r.s.baseHDHeadStrikes
	order := slices.Clone(watched)
	slices.SortStableFunc(order, func(a, b *baseHDWatched) int {
		return cmp.Compare(strikes[a.AccountID], strikes[b.AccountID])
	})
	type lookup struct {
		group []*baseHDWatched
		from  uint64
		found baseHDFound
		err   error
	}
	var lookups []*lookup
	for len(order) > 0 && len(lookups) < baseHDHeadScansPerTick {
		level := strikes[order[0].AccountID]
		size, blocks := baseHDScanSize(level)
		n := 1
		for n < min(size, len(order)) && strikes[order[n].AccountID] == level {
			n++
		}
		lookups = append(lookups, &lookup{group: order[:n], from: r.confirmedTip - min(r.confirmedTip, blocks-1)})
		order = order[n:]
	}
	r.verifyLimit = baseHDHeadVerifyPerTick
	for batch := range slices.Chunk(lookups, baseHDHeadScansAtOnce) {
		if ctx.Err() != nil {
			return
		}
		var wg sync.WaitGroup
		for _, l := range batch {
			wg.Add(1)
			go func() {
				defer wg.Done()
				l.found, l.err = r.lookup(ctx, l.group, l.from, r.confirmedTip, true)
			}()
		}
		wg.Wait()
		for _, l := range batch {
			if errors.Is(l.err, errBaseHDLookupCut) {
				continue
			}
			recordBaseHDLookup(strikes, l.group, l.err)
			if l.err != nil {
				r.warnScan(l.err, len(l.group))
			}
			for _, w := range l.group {
				w.seen = true
				if l.err == nil {
					r.settle(ctx, w, l.found)
				}
			}
		}
	}
}

// catchUp looks up older blocks for addresses that were not watched for a
// while. Each lookup starts at one address and also covers others waiting for
// blocks in the same range.
func (r *baseHDScanRun) catchUp(ctx context.Context, watched []*baseHDWatched) {
	strikes := r.s.baseHDCatchUpStrikes
	r.verifyLimit = baseHDVerifyPerTick
	for _, w := range watched {
		if !w.behind(r.confirmedTip) {
			delete(strikes, w.AccountID) // caught up: past failures no longer matter
		}
	}
	for pass := range baseHDCatchUpScansPerTick {
		anchor := r.nextBacklog(watched, pass%2 == 0)
		if anchor == nil || ctx.Err() != nil {
			return
		}
		anchor.turn = true
		level := strikes[anchor.AccountID]
		size, blocks := baseHDScanSize(level)
		from := anchor.cursor + 1
		to := min(r.confirmedTip, from+blocks-1)
		group := []*baseHDWatched{anchor}
		for _, w := range watched {
			if len(group) < size && w != anchor && !w.held && w.cursor+1 >= from && w.cursor < to && strikes[w.AccountID] == level {
				group = append(group, w)
			}
		}
		found, err := r.lookup(ctx, group, from, to, false)
		if errors.Is(err, errBaseHDLookupCut) {
			return
		}
		recordBaseHDLookup(strikes, group, err)
		if err != nil {
			anchor.held = true
			r.warnScan(err, len(group))
			continue
		}
		for _, w := range group {
			r.settle(ctx, w, found)
		}
	}
}

// nextBacklog returns an address that still has unchecked blocks. The lowest
// cursor lets addresses that are behind join up and share lookups; otherwise
// the address checked longest ago without a turn this tick is chosen, so one
// address that cannot advance never blocks the rest.
func (r *baseHDScanRun) nextBacklog(watched []*baseHDWatched, lowest bool) *baseHDWatched {
	strikes := r.s.baseHDCatchUpStrikes
	var low *baseHDWatched
	for _, w := range watched {
		if w.held || !w.behind(r.confirmedTip) {
			continue
		}
		if !lowest && !w.turn {
			return w
		}
		if low == nil || cmp.Or(cmp.Compare(strikes[w.AccountID], strikes[low.AccountID]), cmp.Compare(w.cursor, low.cursor)) < 0 {
			low = w
		}
	}
	return low
}

type baseHDScanRun struct {
	s            *Service
	bs           BaseHDDepositStore
	parent       context.Context // the worker's; done only on shutdown
	confirmedTip uint64
	verified     int
	verifyLimit  int
}

func (r *baseHDScanRun) warn(err error) *zerolog.Event {
	if r.parent.Err() != nil {
		return nil // zerolog ignores calls on a nil event
	}
	return r.s.cfg.Logger.Warn().Err(err)
}

func (r *baseHDScanRun) warnScan(err error, addresses int) {
	r.warn(err).Int("addresses", addresses).Msg("base hd log discovery failed")
}

func (r *baseHDScanRun) touch(watched []*baseHDWatched) {
	checks := make([]billing.BaseHDWatchCheck, 0, len(watched))
	for _, w := range watched {
		checks = append(checks, billing.BaseHDWatchCheck{AccountID: w.AccountID, ScannedToBlock: w.cursor})
	}
	if err := r.bs.TouchBaseHDWatchChecks(r.parent, checks, r.s.now().UTC()); err != nil {
		r.warn(err).Msg("base hd watch update failed")
	}
}

// baseHDFound is the result of one lookup: the blocks it covered and the
// transfers per recipient.
type baseHDFound struct {
	from, to  uint64
	transfers map[string][]baseHDTransfer
}

// errBaseHDLookupCut reports a lookup that the tick's time limit stopped early,
// which says nothing about its addresses.
var errBaseHDLookupCut = errors.New("base hd lookup stopped by the tick's time limit")

// lookup finds the transfers to the group in [from, to]. When an endpoint only
// accepts a smaller range, newest keeps the end of the range instead of its
// start.
func (r *baseHDScanRun) lookup(ctx context.Context, group []*baseHDWatched, from, to uint64, newest bool) (baseHDFound, error) {
	recipients := make([]string, 0, len(group))
	for _, w := range group {
		recipients = append(recipients, w.DepositAddressLow)
	}
	started := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, r.s.baseHDLookupTimeout)
	defer cancel()
	found, from, to, err := r.s.discoverBaseHDTransfersAdaptive(lookupCtx, recipients, from, to, newest)
	if err != nil && ctx.Err() != nil && time.Since(started) < r.s.baseHDLookupTimeout/2 {
		return baseHDFound{}, errBaseHDLookupCut
	}
	return baseHDFound{from: from, to: to, transfers: found}, err
}

// settle verifies and credits one address's transfers from a lookup and moves
// its cursor over the blocks that are fully checked.
func (r *baseHDScanRun) settle(ctx context.Context, w *baseHDWatched, lookup baseHDFound) {
	found, from, to := lookup.transfers[w.DepositAddressLow], lookup.from, lookup.to
	// A range that starts after the cursor leaves a gap: its transfers are
	// credited, but the cursor waits for the blocks in between.
	joins := from <= w.cursor+1
	fail := func(err error, msg string) {
		w.held = true
		r.warn(err).Str("account_id", w.AccountID).Msg(msg)
	}
	addrCtx, cancel := context.WithTimeout(ctx, baseHDPerAddressTimeout)
	defer cancel()

	// Older rejections that a lowered minimum deposit makes creditable.
	if !w.reevaluated {
		w.reevaluated = true
		reeval, err := r.bs.ReevaluableBaseHDRejectedTxHashes(addrCtx, w.AccountID, r.s.baseHDMinDepositCredits, baseHDVerifyPerAddressTick)
		if err != nil && addrCtx.Err() == nil {
			r.warn(err).Str("account_id", w.AccountID).Msg("base hd re-evaluable rejected hash lookup failed")
		}
		for _, h := range reeval {
			if !slices.ContainsFunc(found, func(t baseHDTransfer) bool { return t.txHash == h }) {
				found = append(found, baseHDTransfer{txHash: h}) // block 0: never holds the cursor
			}
		}
	}

	safe := to
	if len(found) > 0 {
		hashes := make([]string, 0, len(found))
		for _, t := range found {
			hashes = append(hashes, t.txHash)
		}
		credited, err := r.bs.CreditedBaseHDDepositTxHashes(addrCtx, w.DepositAddressLow, hashes)
		if err != nil {
			fail(err, "base hd credited hash check failed")
			return
		}
		rejected, err := r.bs.RejectedBaseHDDepositTxHashes(addrCtx, w.AccountID, hashes, r.s.baseHDMinDepositCredits)
		if err != nil {
			fail(err, "base hd rejected hash check failed")
			return
		}
		for _, t := range found {
			if credited[t.txHash] || rejected[t.txHash] {
				continue
			}
			if addrCtx.Err() == nil && r.verified < r.verifyLimit && w.verified < baseHDVerifyPerAddressTick {
				r.verified++
				w.verified++
				if r.settleTransfer(addrCtx, w, t.txHash) {
					continue
				}
			}
			// Not settled yet: the cursor stays before this block, so the
			// transfer is found again.
			if t.block > 0 && joins {
				w.held = true
				safe = min(safe, t.block-1)
			}
		}
	}
	if !joins {
		return
	}
	// Keep a short overlap behind the tip for endpoints that index logs late.
	if safe == r.confirmedTip {
		safe -= min(safe, baseHDScanOverlapBlocks)
	}
	w.cursor = max(w.cursor, safe)
}

// settleTransfer credits or rejects one transfer. It reports false when the
// transfer must be tried again.
func (r *baseHDScanRun) settleTransfer(ctx context.Context, w *baseHDWatched, txHash string) bool {
	s := r.s
	v := verifyBaseHDTransferTx(ctx, s.rpcs, txHash, w.DepositAddressLow, s.baseHDMinConfirmations, s.baseHDMinDepositCredits)
	if v.retryable || !v.final {
		return false
	}
	if v.err != nil {
		reason := baseHDRejectReason(v.err)
		threshold := int64(0)
		if reason == "below_min_deposit" {
			threshold = s.baseHDMinDepositCredits
		}
		if err := r.bs.RecordRejectedBaseHDDepositTx(ctx, w.AccountID, txHash, reason, threshold, v.blockNumber, s.now().UTC()); err != nil {
			r.warn(err).Str("account_id", w.AccountID).Str("tx", txHash).Msg("base hd rejected tx persist failed")
			return false
		}
		return true
	}
	bonus, err := r.bs.CreditBaseHDDeposit(ctx, w.AccountID, v.fromLower, w.DepositAddressLow, txHash, v.amountCredits, v.blockNumber, s.now().UTC())
	if errors.Is(err, billing.ErrDepositTxAlreadyUsed) {
		return true
	}
	if err != nil {
		r.warn(err).Str("account_id", w.AccountID).Str("tx", txHash).Msg("base hd deposit auto-credit failed; retrying")
		return false
	}
	s.cfg.Logger.Info().Str("account_id", w.AccountID).Int64("credits", v.amountCredits).Int64("bonus", bonus).Str("tx", txHash).Msg("Base HD USDC deposit credited")
	return true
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

// baseHDTransfer is one USDC transfer to a watched address.
type baseHDTransfer struct {
	txHash string
	block  uint64
}

// discoverBaseHDTransfersAdaptive runs discoverBaseHDTransfers and halves the
// block range while an endpoint says it is too large, keeping its end when
// newest is set. It returns the transfers per recipient and the range covered.
func (s *Service) discoverBaseHDTransfersAdaptive(ctx context.Context, recipients []string, from, to uint64, newest bool) (map[string][]baseHDTransfer, uint64, uint64, error) {
	for {
		found, err := s.discoverBaseHDTransfers(ctx, recipients, from, to)
		if err == nil {
			return found, from, to, nil
		}
		if to <= from || ctx.Err() != nil || !isBaseLogRangeLimitError(err) {
			return nil, 0, 0, err
		}
		if half := (to - from) / 2; newest {
			from = to - half
		} else {
			to = from + half
		}
	}
}

// discoverBaseHDTransfers asks every configured Base endpoint for the transfers
// to the recipients and returns their union, oldest first. One failing endpoint
// fails the lookup, so no cursor moves past a blind spot.
func (s *Service) discoverBaseHDTransfers(ctx context.Context, recipients []string, fromBlock, toBlock uint64) (map[string][]baseHDTransfer, error) {
	if len(s.rpcs) < 2 {
		return nil, errors.New("at least two Base RPC endpoints are required")
	}
	type key struct{ to, txHash string }
	blocks := make(map[key]uint64)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	logs := make([][]payout.TransferLog, len(s.rpcs))
	var wg sync.WaitGroup
	for i, rpc := range s.rpcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if logs[i], err = rpc.TransferLogsTo(ctx, payout.USDCContractAddressBase, recipients, fromBlock, toBlock); err != nil {
				cancel(err) // keeps the first failure and stops the others
			}
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	for _, endpointLogs := range logs {
		for _, l := range endpointLogs {
			if l.BlockNumber < fromBlock || l.BlockNumber > toBlock {
				return nil, errors.New("Base RPC returned a log outside the requested blocks")
			}
			k := key{l.ToLower, l.TxHash}
			if seen, ok := blocks[k]; !ok || l.BlockNumber < seen {
				blocks[k] = l.BlockNumber
			}
		}
	}
	out := make(map[string][]baseHDTransfer)
	for k, block := range blocks {
		out[k.to] = append(out[k.to], baseHDTransfer{txHash: k.txHash, block: block})
	}
	for _, transfers := range out {
		slices.SortFunc(transfers, func(a, b baseHDTransfer) int {
			return cmp.Or(cmp.Compare(a.block, b.block), strings.Compare(a.txHash, b.txHash))
		})
	}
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
	s.pruneExpiredTronPending(s.now())
	addrs, err := ts.RecentlyViewedTronDepositAddresses(tronCtx, tronWatchDue(now), tronWatchPerTick)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("tron watched addresses lookup failed")
		}
		return
	}
	var activeAddrs, idleAddrs []billing.TronDepositAddress
	for _, addr := range addrs {
		if addr.IsIdle {
			idleAddrs = append(idleAddrs, addr)
		} else {
			activeAddrs = append(activeAddrs, addr)
		}
	}

	tick := &tronTick{}
	defer s.logTronTickProblems(tick)

	// Each group is in least-recently-checked order. An address cut off by the
	// shared limits keeps its place and goes first next tick. The first address
	// of a group had all the time its group gets, so it always moves to the
	// back: one slow address must not hold up the others.
	// A transfer confirming on an address that is about to become idle must not
	// wait for the first idle check.
	idleSoon := now.Add(-tronActiveWindow + time.Minute).Format(time.RFC3339Nano)
	// The same goes for an address about to be checked only every hour. The
	// margin covers the recheck after a minute and the ticks around it.
	oldSoon := now.Add(-tronRecentWindow + 2*time.Minute).Format(time.RFC3339Nano)
	runGroup := func(groupCtx context.Context, group []billing.TronDepositAddress, verifyLimit int) {
		refusedBefore := tick.refused
		for i, addr := range group {
			if groupCtx.Err() != nil || tick.refused > refusedBefore || tick.verified >= verifyLimit {
				tick.cutOff += len(group) - i
				return
			}
			listFailedBefore := tick.listFailed
			res := s.checkTronAddress(groupCtx, ts, addr, verifyLimit, tick)
			if ctx.Err() != nil {
				return
			}
			if res == tronCheckRefused && i > 0 {
				// Nothing was checked, so the address keeps its place. It goes
				// first next tick and moves to the back then, in case only
				// this address is refused.
				tick.cutOff += len(group) - i
				return
			}
			if res == tronCheckCutOff {
				tick.cutOff++
				if i > 0 {
					tick.cutOff += len(group) - i - 1
					return
				}
			}
			touchAt := s.now().UTC()
			interval := tronRecentCheckInterval
			if addr.ViewedAtUTC < oldSoon {
				interval = tronOldCheckInterval
			}
			switch {
			case res == tronCheckConfirming && (addr.IsIdle || addr.ViewedAtUTC < idleSoon):
				// Due again next tick, behind idle addresses that waited longer.
				touchAt = touchAt.Add(-interval)
			case res != tronCheckDone && addr.IsIdle:
				touchAt = touchAt.Add(-interval + tronUnresolvedRecheck)
			}
			if err := ts.TouchTronDepositWatchCheck(ctx, addr.AccountID, touchAt); err != nil {
				s.cfg.Logger.Warn().Err(err).Str("account_id", addr.AccountID).Msg("tron watch check update failed")
			}
			if addr.IsIdle && tick.listFailed > listFailedBefore {
				// The rest would most likely fail too. They keep their place.
				tick.cutOff += len(group) - i - 1
				return
			}
		}
	}

	activeCtx, activeCancel := tronCtx, context.CancelFunc(func() {})
	activeVerifyLimit := tronVerifyPerTick
	if len(idleAddrs) > 0 {
		activeVerifyLimit = max(1, tronVerifyPerTick-tronIdleVerifyReserve)
		activeCtx, activeCancel = context.WithTimeout(tronCtx, budget*2/3)
	}
	runGroup(activeCtx, activeAddrs, activeVerifyLimit)
	activeCancel()
	runGroup(tronCtx, idleAddrs, tronVerifyPerTick)
}

func tronWatchDue(now time.Time) billing.TronWatchDue {
	return billing.TronWatchDue{
		ActiveSince:         now.Add(-tronActiveWindow),
		RecentSince:         now.Add(-tronRecentWindow),
		RecentCheckedBefore: now.Add(-tronRecentCheckInterval),
		Since:               now.Add(-tronWatchWindow),
		OldCheckedBefore:    now.Add(-tronOldCheckInterval),
	}
}

// tronTick counts the work and the problems of one background pass.
type tronTick struct {
	verified     int
	listFailed   int
	verifyFailed int
	missing      int // transfers that an endpoint does not have
	cutOff       int // addresses not checked in full
	refused      int // requests an endpoint refused (HTTP 429) or would refuse
	lastErr      error
}

// logTronTickProblems reports a pass that could not check everything. Without
// it, deposits that stop arriving leave no trace.
func (s *Service) logTronTickProblems(t *tronTick) {
	if t.listFailed == 0 && t.verifyFailed == 0 && t.missing == 0 && t.cutOff == 0 {
		return
	}
	s.cfg.Logger.Warn().Err(t.lastErr).
		Int("list_failed", t.listFailed).
		Int("verify_failed", t.verifyFailed).
		Int("missing_on_endpoint", t.missing).
		Int("cut_off", t.cutOff).
		Int("refused", t.refused).
		Msg("tron deposit check incomplete; retrying")
}

type tronCheckResult int

const (
	// tronCheckDone: every listed transfer is credited or rejected.
	tronCheckDone tronCheckResult = iota
	// tronCheckConfirming: a creditable transfer is waiting for confirmations.
	tronCheckConfirming
	// tronCheckUnresolved: something could not be decided; look again soon.
	tronCheckUnresolved
	// tronCheckCutOff: the tick's time or verification limit ran out, or an
	// endpoint refused a verification.
	tronCheckCutOff
	// tronCheckRefused: the endpoint refused the list request for now.
	tronCheckRefused
)

// checkTronAddress finds, verifies and credits transfers to one address, and
// keeps the buyer's "payment found" display in step with what it saw.
func (s *Service) checkTronAddress(ctx context.Context, ts TronDepositStore, addr billing.TronDepositAddress, verifyLimit int, tick *tronTick) tronCheckResult {
	shown, hasShown := s.pendingTronDeposit(addr.AccountID)
	listed, fullPage, listErr := s.discoverRecentTronTxIDs(ctx, addr.TronAddress)
	if ctx.Err() != nil {
		tick.lastErr = ctx.Err()
		return tronCheckCutOff
	}
	if errors.Is(listErr, errTronNoTurn) {
		tick.lastErr = listErr
		return tronCheckCutOff
	}
	if listErr != nil {
		tick.listFailed++
		tick.lastErr = listErr
		if errors.Is(listErr, errTronRateLimited) {
			tick.refused++
			return tronCheckRefused
		}
	}
	// Oldest first: new small transfers must not hold up an older deposit.
	queue := slices.Clone(listed)
	slices.Reverse(queue)
	// A transfer that is already shown is checked directly when the list lacks
	// it: the list can lag, fail, or be filled by newer transfers.
	shownUnlisted := hasShown && !slices.Contains(listed, shown.txID)
	if shownUnlisted {
		queue = slices.Insert(queue, 0, shown.txID)
	}
	if len(queue) == 0 {
		if listErr != nil {
			return tronCheckUnresolved
		}
		return tronCheckDone
	}

	lookupFailed := func(err error, msg string) tronCheckResult {
		if ctx.Err() != nil {
			tick.lastErr = ctx.Err()
			return tronCheckCutOff
		}
		s.cfg.Logger.Warn().Err(err).Str("account_id", addr.AccountID).Msg(msg)
		return tronCheckUnresolved
	}
	credited, err := ts.CreditedTronDepositTxIDs(ctx, queue)
	if err != nil {
		return lookupFailed(err, "tron credited txid check failed")
	}
	rejected, err := ts.RejectedTronDepositTxIDs(ctx, addr.AccountID, queue, s.tronMinDepositCredits)
	if err != nil {
		return lookupFailed(err, "tron rejected txid check failed")
	}

	var confirming *tronPendingDeposit
	shownUndecided := false
	result := tronCheckDone
	if listErr != nil {
		result = tronCheckUnresolved
	}
	verifiedHere := 0
	for _, txid := range queue {
		if credited[txid] || rejected[txid] {
			s.clearPendingTronDeposit(addr.AccountID, txid)
			continue
		}
		if verifiedHere >= tronVerifyPerAddressPerTick {
			tick.cutOff++
			result = tronCheckUnresolved
			break
		}
		if ctx.Err() != nil || tick.verified >= verifyLimit {
			result = tronCheckCutOff
			break
		}
		verifiedHere++
		tick.verified++
		v := verifyTronTRC20Tx(ctx, s.tronRPCs, txid, s.tronContractHex20, addr.TronHexAddress, s.tronMinConfirmations, s.tronMinDepositCredits)
		switch {
		case ctx.Err() != nil:
			tick.lastErr = ctx.Err()
			result = tronCheckCutOff
		case v.err != nil && v.final && !v.retryable:
			reason := tronRejectReason(v.err)
			rejectThreshold := int64(0)
			if reason == "below_min_deposit" {
				rejectThreshold = s.tronMinDepositCredits
			}
			if recErr := ts.RecordRejectedTronDepositTx(ctx, addr.AccountID, txid, reason, rejectThreshold, s.now().UTC()); recErr != nil {
				s.cfg.Logger.Warn().Err(recErr).Str("account_id", addr.AccountID).Str("txid", txid).Msg("tron rejected txid persist failed")
			}
			s.clearPendingTronDeposit(addr.AccountID, txid)
		case v.err != nil:
			tick.verifyFailed++
			tick.lastErr = v.err
			shownUndecided = shownUndecided || txid == shown.txID
			result = tronCheckUnresolved
			if errors.Is(v.err, errTronRateLimited) {
				tick.refused++
				result = tronCheckCutOff
			} else if errors.Is(v.err, errTronNoTurn) {
				result = tronCheckCutOff
			}
		case !v.final && v.amountCredits > 0 && v.amountCredits >= s.tronMinDepositCredits:
			if confirming == nil {
				confirming = &tronPendingDeposit{txID: txid, credits: v.amountCredits, confirmations: v.confirmations, seenAt: s.now()}
			}
		case !v.final:
			// An endpoint does not have it yet, or no longer has it. Newer
			// transfers can push it off a full page, so that proves nothing.
			if v.blockNumber == 0 {
				tick.missing++
			}
			if shownUnlisted && txid == shown.txID && listErr == nil && !fullPage {
				s.clearPendingTronDeposit(addr.AccountID, txid)
			}
			shownUndecided = shownUndecided || txid == shown.txID
			result = tronCheckUnresolved
		default:
			bonus, crErr := ts.CreditTronDeposit(ctx, addr.AccountID, v.fromTronAddr, addr.TronAddress, txid, v.amountCredits, v.blockNumber, v.blockTimestampMs, s.now().UTC())
			if crErr != nil && !errors.Is(crErr, billing.ErrDepositTxAlreadyUsed) {
				s.cfg.Logger.Warn().Err(crErr).Str("account_id", addr.AccountID).Str("txid", txid).Msg("tron deposit auto-credit failed; retrying")
				result = tronCheckUnresolved
				continue
			}
			s.clearPendingTronDeposit(addr.AccountID, txid)
			if crErr == nil {
				s.cfg.Logger.Info().Str("account_id", addr.AccountID).Int64("credits", v.amountCredits).Int64("bonus", bonus).Str("txid", txid).Msg("Tron TRC-20 USDT deposit credited")
			}
		}
		if result == tronCheckCutOff {
			break
		}
	}

	if confirming != nil {
		// The queue is oldest first, so this is the oldest one confirming.
		// Keep showing the earlier one only if this check could not decide it.
		if _, ok := s.pendingTronDeposit(addr.AccountID); !ok || !shownUndecided {
			s.tronPending.Store(addr.AccountID, *confirming)
		}
		if result != tronCheckCutOff && listErr == nil {
			result = tronCheckConfirming
		}
	}
	return result
}

func (s *Service) pruneExpiredTronPending(now time.Time) {
	s.tronPending.Range(func(k, v any) bool {
		if p, ok := v.(tronPendingDeposit); ok && now.Sub(p.seenAt) > tronPendingTTL {
			s.tronPending.CompareAndDelete(k, p)
		}
		return true
	})
}

// tronPendingDeposit is a transfer seen on Tron that is not final yet.
type tronPendingDeposit struct {
	txID          string
	credits       int64
	confirmations uint64
	seenAt        time.Time
}

func (s *Service) pendingTronDeposit(accountID string) (tronPendingDeposit, bool) {
	v, ok := s.tronPending.Load(accountID)
	if !ok {
		return tronPendingDeposit{}, false
	}
	p := v.(tronPendingDeposit)
	if s.now().Sub(p.seenAt) > tronPendingTTL {
		s.tronPending.CompareAndDelete(accountID, p)
		return tronPendingDeposit{}, false
	}
	return p, true
}

func (s *Service) clearPendingTronDeposit(accountID, txID string) {
	v, ok := s.tronPending.Load(accountID)
	if !ok {
		return
	}
	if p, ok := v.(tronPendingDeposit); ok && p.txID == txID {
		s.tronPending.CompareAndDelete(accountID, p)
	}
}

func (s *Service) discoverRecentTronTxIDs(ctx context.Context, tronAddress string) (txids []string, fullPage bool, err error) {
	var errs []string
	var cause error
	for i, rpc := range s.tronRPCs {
		txids, fullPage, err := rpc.ListRecentTRC20To(ctx, tronAddress, s.tronContract, tronDiscoverLimit, s.tronMinDepositCredits)
		if err == nil {
			return txids, fullPage, nil
		}
		errs = append(errs, fmt.Sprintf("endpoint %d: %v", i+1, err))
		if errors.Is(err, errTronRateLimited) || (cause == nil && errors.Is(err, errTronNoTurn)) {
			cause = err
		}
	}
	err = errors.New(strings.Join(errs, "; "))
	if errors.Is(cause, errTronRateLimited) {
		err = fmt.Errorf("%w (%v)", errTronRateLimited, err)
	} else if cause != nil {
		err = fmt.Errorf("%w (%v)", errTronNoTurn, err)
	}
	return nil, false, err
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

// hourlyBudget counts uses in the current clock hour.
type hourlyBudget struct {
	mu   sync.Mutex
	hour int64
	used int
}

// take uses one unit. firstRefusal is true once per hour, for logging.
func (b *hourlyBudget) take(limit int, now time.Time) (admitted, firstRefusal bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if hour := now.Unix() / 3600; hour > b.hour {
		b.hour, b.used = hour, 0
	}
	b.used++
	return b.used <= limit, b.used == limit+1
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
		s.clearPendingTronDeposit(accountID, txid)
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	waitCtx, cancelWait := context.WithTimeout(r.Context(), tronSubmitMaxWait)
	defer cancelWait()
	select {
	case s.tronSubmitSlot <- struct{}{}:
		defer func() { <-s.tronSubmitSlot }()
	case <-waitCtx.Done():
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Deposit checks are busy; retry shortly")
		return
	}
	if admitted, first := s.tronSubmits.take(tronSubmitPerHour, s.now()); !admitted {
		if first {
			s.cfg.Logger.Warn().Int("per_hour", tronSubmitPerHour).Msg("tron submitted transaction lookups reached the hourly limit")
		}
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Too many deposit checks right now; try again within the hour. Recent deposits are also credited automatically")
		return
	}
	lookupCtx, cancel := context.WithTimeout(r.Context(), tronSubmitTimeout)
	defer cancel()
	v := verifyTronTRC20Tx(lookupCtx, s.tronRPCs, txid, s.tronContractHex20, addr.TronHexAddress, s.tronMinConfirmations, s.tronMinDepositCredits)
	if v.err != nil {
		if v.retryable {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "prepaid_unavailable", "Tron RPC unavailable; retry shortly")
			return
		}
		s.clearPendingTronDeposit(accountID, txid)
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
		s.clearPendingTronDeposit(accountID, txid)
		writeError(w, http.StatusConflict, "invalid_request_error", "tx_already_credited", "This deposit transaction has already been credited")
		return
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("txid", txid).Msg("credit tron deposit failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "deposit_credit_failed", "Could not credit deposit")
		return
	}
	s.clearPendingTronDeposit(accountID, txid)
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
