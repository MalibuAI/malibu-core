package router

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

var (
	unauthenticatedInternalProbes = expvar.NewInt("unauthenticated_internal_probes_total")
	poolModelIDRe                 = regexp.MustCompile(`^pool/([A-Za-z0-9_-]{22})/([a-z0-9][a-z0-9-]{0,62})$`)
)

type Server struct {
	cfg config.Config
	// gatedConcurrency caps concurrent gated-key chat requests per account.
	gatedConcurrency gatedConcurrency
	// gatedTEERouterOriginForTest replaces gatedkey.TEERouterOrigin in
	// tests only; nothing outside this package's tests sets it.
	gatedTEERouterOriginForTest string
	// signupDenials counts signup_rate_limited refusals per rail for
	// GET /admin/signup-metrics; startedAt marks when those counts began.
	signupDenials signupDenialCounter
	startedAt     time.Time
	// buyerHold is the in-memory rollout buyer hold (SPEC-006-R027).
	buyerHold buyerHoldState
	// replicationFence is the in-memory primary handoff fence (separate from
	// buyerHold so fencing never clobbers a rollout hold).
	replicationFence replicationFenceState
	// switchHold holds and forwards requests during a handoff.
	switchHold switchHoldState
	// readiness backs GET /readyz (draining after MarkNotReady).
	readiness readinessState
	// dbWrite is the /healthz check of the database write connection.
	dbWrite dbWriteProbe
	// backgroundSteps times the periodic settlement work.
	backgroundSteps backgroundStepTimes
	// replicationMetrics, when set on a replication primary, appends
	// gateway_replication_* gauges to operator-visible /metrics output.
	replicationMetrics func() string
	// instantFunding caches, per account, the last spendable-credit funding
	// answer (instantFundingEntry) until it expires.
	instantFunding       sync.Map
	instantFundingWrites atomic.Uint64
	// prepaidOnlyQuota caches, per account, whether accounts.quota_class is
	// "prepaid" (prepaidOnlyEntry) until it expires, keeping free-tier
	// admission checks in memory without per-request SQLite reads.
	prepaidOnlyQuota       sync.Map
	prepaidOnlyQuotaWrites atomic.Uint64
	fundingProbeInFlight   sync.Map
	fundingProbeSem        chan struct{}
	instantFundingProbeSem chan struct{}
	syncFundingProbeSem    chan struct{}
	gzipDecodeMu           sync.Mutex
	// inferenceBodyIdle/inferenceBodyTotal bound an authenticated inference
	// upload (WithInferenceBodyReadTimeouts; zero: the defaults).
	inferenceBodyIdle      time.Duration
	inferenceBodyTotal     time.Duration
	gzipDecodeInFlight     int
	gzipDecodeByAccount    map[string]int
	fundingProbeCooldownMu sync.Mutex
	fundingProbeCooldown   map[string]time.Time
	cfgPath                string
	store                  Store
	// readOnlyStore, when non-nil, backs GET-only handlers (explorer +
	// /v1/usage) and background reads whose caller re-checks each row
	// before it writes. M2-4 / PERF-4: the primary `store` is capped at
	// MaxOpenConns=1 to serialize BEGIN IMMEDIATE writes; a slow explorer
	// query on the same handle blocks ReserveQuota on the money path.
	// Routing reads through a second handle (opened by main.go via
	// sqlite.OpenReadOnly with conn cap 4) lets SQLite WAL's concurrent-
	// reader semantics absorb explorer load without touching the write
	// path. When nil, handlers fall back to `store`.
	//
	// Typed as ReadStore (the narrow read-only view), so a write method
	// invoked via readStore() is a COMPILE error, not a runtime mode=ro
	// driver error. The DSN-level mode=ro+query_only(1) guard in
	// internal/storage/sqlite stays as defense in depth.
	readOnlyStore   ReadStore
	keyMgr          auth.KeyManager
	demoMgr         auth.DemoManager
	oauth           auth.OAuthProvider
	googleOAuth     auth.OAuthProvider
	appleVerifier   auth.AppleTokenVerifier
	emailAuthSender notifications.Sender
	now             func() time.Time
	client          *http.Client
	// allowance caches SPEC-050 admission answers (SPEC-050-R014).
	allowance        allowanceCache
	trustedProxyNets []*net.IPNet
	version          string
	mu               sync.RWMutex
	poolz            statusCache
	// poolzFlight is the /poolz fetch in progress (guarded by mu).
	poolzFlight *poolzFlight
	// poolzFetchTimeout overrides the shared fetch bound (tests only).
	poolzFetchTimeout time.Duration
	poolzFetchErrors  atomic.Int64
	poolzStaleServed  atomic.Int64
	// inflight counts running handlers per route class (saturation gauge).
	inflight inflightGauges
	// routingMeta is a small TTL cache for /internal/routing probes. Without
	// it, every sticky-eligible chat-completion AND every /v1/models request
	// fires a coordinator roundtrip (the SPEC-004 audit's HIGH perf finding).
	// 5s TTL — coordinator config only changes on reload, so staleness is
	// harmless; cap on bursts.
	routingMeta              routingMetaCache
	retry503Metrics          *retry503Metrics
	adminMetrics             *adminStateWriteMetrics
	adminAuth                adminAuthMetrics // operator-route auth counters (admin_auth.go); zero value ready
	privacyRejectMetrics     *privacyRejectMetrics
	funnelMetrics            *funnelRejectMetrics
	chatStartLimits          *requestRateLimiter
	relayBlindMetadataLimits *requestRateLimiter
	usageReadLimits          *requestRateLimiter
	plansLimits              *requestRateLimiter
	passRPMLimits            *requestRateLimiter
	passAbuseMu              sync.Mutex
	passAbuseStop            chan struct{}
	passAbuseStopping        chan struct{}
	passAbuseCancel          context.CancelFunc
	passAbuseWG              sync.WaitGroup
	passTelemetrySem         chan struct{}
	passTelemetryThrottleMu  sync.Mutex
	passTelemetryThrottle    map[string]passTelemetrySampleState
	passTelemetryLastSweep   time.Time
	supportGrantLimits       *requestRateLimiter
	deviceAuthLimits         *requestRateLimiter
	appAttest                *appAttestState
	devicePollCodeLimits     *requestRateLimiter
	deviceAuthFailures       *deviceFailureLimiter
	programInflightMu        sync.Mutex
	programInflight          map[string]int
	programFallbackLimitOnce sync.Once
	programFallbackLimits    *requestRateLimiter
	depositTxLimitsOnce      sync.Once
	depositTxAccountLimits   *requestRateLimiter
	depositTxIPLimits        *requestRateLimiter
	identitySyncMu           sync.Mutex
	identitySyncNext         map[string]time.Time
	// identitySyncDoneForTest, when set (only by tests), is called after each
	// background identity sync finishes.
	identitySyncDoneForTest func(accountID string)
	publicStatsLimits       *publicStatsRateLimiter
	regionalStatsLimits     *publicStatsRateLimiter
	regionalKeylessLimits   *publicStatsRateLimiter
	regionalNegCache        *regionalNegativeKeyCache
	regionalPosCache        *regionalPositiveKeyCache
	regionalKeyLookupSem    chan struct{}
	modelStats              *modelStatsAggregator
	plansCatalogMu          sync.RWMutex
	plansCatalogPayload     []byte
	plansCatalogExpiresAt   time.Time
	publicSpeed             publicSpeedCache
	// coordinatorBillingTransport is the pooled transport for routed and
	// media billing calls, carrying the coordinator client certificate when
	// one is configured (coordinator_tls.go).
	coordinatorBillingTransport http.RoundTripper
	// coordinatorBillingWrap, when set, wraps coordinatorBillingTransport
	// (WithCoordinatorBillingTransportWrapper).
	coordinatorBillingWrap func(http.RoundTripper) http.RoundTripper
	// coordinatorTLS is the parsed coordinator client TLS configuration, or
	// nil when no client certificate is configured.
	coordinatorTLS *tls.Config
	// ehbpAttestation holds the per-upstream single-flight and short success
	// cache of GET /v1/ehbp/attestation (ehbp_attestation.go).
	ehbpAttestation ehbpAttestationState
	// idlessDedupe backs the #762 id-less retry replay/coalesce cache. It is
	// per-process and non-authoritative; see idless_dedupe.go.
	idlessDedupe *idlessDedupeIndex
	// journal is the durable settlement journal (#763). Never nil — New
	// installs a discard implementation when cmd/gateway did not register a
	// real one — so the money path can call it unguarded.
	journal SettlementJournal
	// journalAttempts bounds conflicted re-drives before quarantine.
	journalAttempts *settlementJournalAttempts
	// offlineAdmit is the routed offline admit state: funding snapshots,
	// rates and unsealed offline exposure (routed_offline_admit.go).
	offlineAdmit routedOfflineAdmitState
	// adoptPace spaces the re-drives of one adopted journal effect.
	adoptPace adoptedRedrivePace
	// routedInflight refuses a concurrent duplicate routed request id
	// without a database write (#215).
	routedInflight  routedInflightRequests
	publicFeedCache map[string]publicFeedCacheEntry
	// inputRefs holds image-to-video start frames in memory only
	// (video_input_reference.go).
	inputRefs inputRefStore
	// mediaPricing caches the parsed coordinator media rate card that
	// GET /v1/models folds into routed media entries (media_pricing.go).
	mediaPricing                          mediaPricingState
	settlementReconcileNudgeMu            sync.Mutex
	settlementReconcileNudgePending       []settlementReconcileNudge
	settlementReconcileNudgeKeys          map[string]struct{}
	settlementReconcileNudgeActiveWorkers int
	settlementReconcileCatchupPending     bool
	settlementReconcileCatchupRunning     bool
	demandRetentionMu                     sync.Mutex
	demandRetentionStop                   chan struct{}
	demandRetention                       time.Duration
	// requestBodyBudget bounds the request-body bytes in-flight requests
	// hold (body_budget.go).
	requestBodyBudget *byteBudget
	// imageBodyBudget bounds image uploads held for their jobs, apart from
	// requestBodyBudget so long image jobs never take chat's room
	// (body_budget.go).
	imageBodyBudget *byteBudget
	// sealedBodyBudget bounds sealed (EHBP) bodies in flight to tee-router,
	// apart from and within requestBodyBudget (body_budget.go).
	sealedBodyBudget   *byteBudget
	demandQueueMu      sync.RWMutex
	demandQueue        chan storage.DemandEvent
	demandFlushCh      chan chan struct{}
	demandQueueDone    chan struct{}
	demandQueueClosed  bool
	demandDroppedTotal atomic.Uint64
	journalRecoveryMu  sync.Mutex
	// modelSlots holds the limits.model_shared_concurrency slots, keyed by
	// normalized model id.
	modelSlotsMu      sync.Mutex
	modelSlots        map[string]*modelSlots
	modelSlotWait     time.Duration
	routerBackend     *routerBackendManager
	autoModelsCache   autoModelsCacheState
	runtimePolicy     atomic.Pointer[RuntimePolicy]
	runtimePolicyBase *RuntimePolicy
	policyPollMu      sync.Mutex // serializes PollRuntimePolicyOnce runs
	policyStateMu     sync.Mutex // guards policyState in-memory telemetry only (never held across I/O)
	policyState       runtimePolicyPollState
	sellerMarket      atomic.Pointer[SellerMarket] // SPEC-056 /v1/seller/* API; nil = off
	retiredSeller     retiredSeller
	// unlimitedSlots, unlimitedPacedLog, and unlimitedEntitled serve the
	// Unlimited Plan (unlimited_plan.go); passEntitled serves Malibu Pass
	// (pass_plan.go).
	unlimitedSlots      unlimitedSlots
	unlimitedPacedLog   unlimitedPacedLogLimiter
	unlimitedEntitledMu sync.Mutex
	unlimitedEntitled   map[unlimitedEntitledKey]unlimitedEntitlementEntry
	passSlots           passOfflineSlots
	passEntitledMu      sync.Mutex
	passEntitled        map[passEntitledKey]passEntitlementEntry
	// unlimitedBusy caches each account's Unlimited busy behavior as the
	// coordinator last reported it (unlimited_busy_behavior.go).
	unlimitedBusy  unlimitedBusyPrefs
	createdAt      int64
	routedMu       sync.Mutex
	routedInFlight map[string]struct{}
	// mediaMu guards mediaInFlight: media request ids of jobs running in
	// this process, which journal recovery must not re-drive.
	mediaMu       sync.Mutex
	mediaInFlight map[string]struct{}
	// mediaRefusals caches final media admit refusals (media_journal.go).
	mediaRefusals            sync.Map
	mediaRefusalStores       atomic.Int64
	mediaRefusalWindows      sync.Map
	mediaRefusalWindowStores atomic.Int64
	// mediaFunded caches coordinator evidence that a prepaid account has money.
	mediaFunded       sync.Map
	mediaFundedStores atomic.Int64
	// Video jobs (media_videos.go): this process's lease owner id, the
	// last prune, and the content download limiter.
	videoOwnerOnce         sync.Once
	videoOwnerID           string
	videoPrunedAt          time.Time
	videoPruneMu           sync.Mutex
	videoDownloads         imageJobLimiter
	imageJobs              imageJobLimiter
	imageDrain             imageDrainState
	audioJobs              imageJobLimiter
	realtimeJobs           imageJobLimiter
	realtimeMu             sync.Mutex
	realtimeSessions       map[*realtimeSession]struct{}
	audioStrikes           audioStrikeList
	fundingStateMu         [64]sync.Mutex
	fundingCacheMu         [64]sync.Mutex
	fundingGen             [64]atomic.Uint64
	fundingWriteAcct       [64]string
	prepaidZeroProbeMu     sync.Mutex
	prepaidZeroProbe       map[string]time.Time
	prepaidErrProbe        map[string]time.Time
	prepaidWalletSyncProbe map[string]time.Time
	prepaidNoteSeq         uint64
	prepaidObs             map[string]*prepaidObservation
	syncProbeFlights       map[string]*syncProbeFlight
	rateCardDerivedMu      sync.Mutex
	// rateCardMergedFetchMu coalesces merged rate-card fetches: one
	// upstream fetch per cache miss, later callers reuse its result.
	rateCardMergedFetchMu sync.Mutex
	rateCardMergedFetch   *mergedRateCardFetch
	rateCardSignedIndexMu sync.Mutex
	rateCardSignedIndex   *signedRateCardIndex
	rateCardDerived       *publicRateCardDerivedCache

	publicModelsMu        sync.Mutex
	publicModelsPayload   []byte
	publicModelsExpiresAt time.Time
	// publicModelsFetchedAt is when publicModelsPayload was fetched.
	// publicModelsFailing is set while the coordinator is down (transport
	// error, timeout or 5xx) and that payload stands in for it (see
	// publicModelsStaleServeWindow); publicModelsFailUntil is the earliest
	// time of the next background refetch.
	publicModelsFetchedAt     time.Time
	publicModelsFailing       bool
	publicModelsFailUntil     time.Time
	publicModelsFetchErrors   atomic.Int64
	publicModelsStaleServed   atomic.Int64
	publicModelsRouterSt      *routerBackendState
	publicModelsEHBPEnable    bool
	publicModelsTEESealedOnly bool
	publicModelsFlight        *publicModelsFlight
	publicModelsHintID        string
	publicModelsHintExpires   time.Time
	publicModelsHintRouterSt  *routerBackendState
	publicModelsHintEHBP      bool

	coordModelsReasoningMu        sync.RWMutex
	coordModelsReasoningRefreshMu sync.Mutex
	coordModelsReasoning          map[string][]string
	coordModelsVision             map[string]bool
	coordModelsKnown              map[string]bool
	coordModelsReasoningAt        time.Time
	coordModelsReasoningAttemptAt time.Time
	supportHookOnce               sync.Once
	supportHook                   *supportWebhookDispatcher
	supportLimits                 *requestRateLimiter
	supportPublicLimits           *requestRateLimiter
	supportPaidCacheMu            sync.Mutex
	supportPaidCache              map[string]supportPaidCacheEntry
	supportEmailSem               chan struct{}
	supportEmailWG                sync.WaitGroup
	supportDrafts                 supportDraftCounters
	keyChatStartLimits            keyRateWindow
	keyConcurrency                keyConcurrencyLimiter
}

type prepaidObservation struct {
	count                 int
	lastNotedSeq          uint64
	lastConfirmedSeq      uint64
	lastPaidDepositSeq    uint64
	lastRevokedSeq        uint64
	lastDisputeRevokedSeq uint64
}

type syncProbeFlight struct {
	done           chan struct{}
	joinedWaiters  int
	funded         bool
	confirmedZero  bool
	semSaturated   bool
	leaderCanceled bool
}

type publicModelsFlight struct {
	done    chan struct{}
	payload []byte
	// stale is set when payload is the last good listing served because the
	// coordinator was down; fetchedAt is when that listing was fetched.
	stale     bool
	fetchedAt time.Time
	status    int
	errType   string
	errCode   string
	errMsg    string
}

// readStore returns the read-only view of the database. M2-4: this
// is the canonical invariant location for "GET-only handlers MUST NOT
// write" — it returns a ReadStore, so any attempt to call a write
// method through it is a compile error. When no separate handle is
// registered (tests, -check) we fall back to the primary Store, which
// trivially implements ReadStore because Store embeds every sub-
// interface ReadStore lists.
func (s *Server) readStore() ReadStore {
	if s.readOnlyStore != nil {
		return s.readOnlyStore
	}
	return s.store
}

type Store interface {
	routingIdentityLookup
	storage.AuthStore
	storage.UsageStore
	storage.DemandTelemetryStore
	storage.SwarmUsageStore
	storage.WalletSessionStore
	storage.WalletAuthStore
	storage.DeviceAuthStore
	storage.RelayBlindStore
	storage.AuditStore
	storage.FeedbackStore
	storage.CapacityStore
	storage.HealthStore
	storage.ExplorerStore
	storage.SupportTicketStore
	// HasImportRecord reports whether the database was seeded by
	// -import-db (deploy/tee/DB-IMPORT.md); see loadRuntimeKillSwitch.
	HasImportRecord(ctx context.Context) (bool, error)
}

// ReadStore is the narrow, write-free view of the gateway database used
// by GET-only handlers (explorer + /v1/usage) and by background reads that
// tolerate a snapshot: such a caller re-checks before it writes. M2-4 / PERF-4: the
// router routes reads through ReadStore so a future handler can't
// accidentally call ReserveQuota / SettleReservation / SetCapacityTier
// through readStore() — that's a compile error. Bound by what
// router/explorer.go and the /v1/usage path actually call.
type ReadStore interface {
	routingIdentityLookup
	storage.ExplorerStore
	storage.KeyValidator
	LookupAccount(ctx context.Context, accountID string) (storage.Account, error)
	DailyUsage(ctx context.Context, accountID, windowDate string) (int64, int64, error)
	ListAPIKeys(ctx context.Context, accountID string) ([]storage.APIKeySummary, error)
	ListWalletSessions(ctx context.Context, accountID string) ([]storage.WalletSession, error)
	GetWalletSession(ctx context.Context, accountID, sessionID string) (storage.WalletSession, error)
	WalletSessionUsage(ctx context.Context, accountID, sessionID string) (storage.WalletSessionUsage, error)
	ListWalletSessionUsageDetails(ctx context.Context, accountID, sessionID string, limit int, cursor string, since, until time.Time) ([]storage.WalletSessionUsageDetail, string, error)
	GetCapacityTier(ctx context.Context) (storage.CapacityTier, error)
	DemandLatencyPercentiles(ctx context.Context, since, until time.Time) ([]storage.DemandLatencyCell, error)
	BuyerDemandUsage(ctx context.Context, buyerHash string, since, recentSince time.Time, recentLimit int) ([]storage.BuyerModelUsage, []storage.BuyerRecentRequest, error)
	BuyerDemandTimeseries(ctx context.Context, buyerHash string, since, until time.Time, hourly bool) ([]storage.BuyerUsageBucket, error)
	GetSwarmUsageSummary(ctx context.Context, accountID, swarmID string) (storage.SwarmUsageSummary, error)
	DemandServedPathLatencyPercentiles(ctx context.Context, since, until time.Time) ([]storage.DemandServedPathLatencyCell, error)
	ListSupportTicketsByAccount(ctx context.Context, accountID, statusFilter string, limit int) ([]storage.SupportTicketSummary, error)
	GetSupportTicketByAccount(ctx context.Context, ticketID, accountID string) (storage.SupportTicket, []storage.SupportTicketMessage, error)
	GetSupportTicketByVisitorHash(ctx context.Context, ticketID, visitorTokenHash string) (storage.SupportTicket, []storage.SupportTicketMessage, error)
	AdminListSupportTickets(ctx context.Context, filter storage.SupportTicketAdminFilter) ([]storage.SupportTicketSummary, error)
	AdminGetSupportTicket(ctx context.Context, ticketID string) (storage.SupportTicket, []storage.SupportTicketMessage, error)
	AdminListSupportDrafts(ctx context.Context, ticketID string) ([]storage.SupportTicketDraft, error)
	CountActiveVisitorSupportTickets(ctx context.Context, since time.Time) (int, error)
	// The settlement reconciler's periodic listing; the store re-checks each
	// hold in its own write transaction before it is acted on.
	ListDueSettlementHeldReservations(ctx context.Context, limit int, now time.Time) ([]storage.ActiveReservation, error)
	SettlementHoldBacklogStats(ctx context.Context, now time.Time) (storage.SettlementHoldBacklogStats, error)
}

type Option func(*Server)

type statusCache struct {
	// checkedAt/body are the last good /poolz answer (zero when none).
	checkedAt time.Time
	body      statusResponse
	// failedAt/failErr record the last failed fetch, for the retry backoff.
	failedAt time.Time
	failErr  error
}

const (
	// poolzFreshTTL is how long a /poolz answer is used without refetching.
	poolzFreshTTL = 10 * time.Second
	// poolzStaleServeWindow bounds how old a last good answer may be and
	// still stand in for a failed fetch. Past it, callers get the error.
	poolzStaleServeWindow = 60 * time.Second
	// poolzFailureBackoff spaces refetches after a failure, so a coordinator
	// outage does not turn every buyer request into another /poolz call.
	poolzFailureBackoff = 2 * time.Second
)

// poolzFetchTimeout bounds one shared fetch, body included (the coordinator
// client bounds only the wait for response headers).
const poolzFetchTimeout = 10 * time.Second

func WithNow(fn func() time.Time) Option {
	return func(s *Server) {
		s.now = fn
	}
}

func WithHTTPClient(client *http.Client) Option {
	return func(s *Server) {
		if client != nil {
			s.client = client
		}
	}
}

func WithConfigPath(path string) Option {
	return func(s *Server) {
		s.cfgPath = path
	}
}

func WithVersion(v string) Option {
	return func(s *Server) {
		if v != "" {
			s.version = v
		}
	}
}

// WithGoogleOAuthProvider overrides the Google OAuth provider used by
// /auth/google/start and /auth/google/callback.
func WithGoogleOAuthProvider(provider auth.OAuthProvider) Option {
	return func(s *Server) {
		if provider != nil {
			s.googleOAuth = provider
		}
	}
}

// WithReadStore registers a separate read-only handle for GET-only
// handlers. The argument is typed as ReadStore (the narrow,
// write-free interface) so callers can pass any read-only
// implementation; a *sqlite.Store opened via OpenReadOnly satisfies
// it. See Server.readOnlyStore doc for the why (M2-4 / PERF-4).
func WithReadStore(store ReadStore) Option {
	return func(s *Server) {
		if store != nil {
			s.readOnlyStore = store
		}
	}
}

// WithReplicationMetrics registers a callback emitting Prometheus-format
// replication gauges on operator-authorized /metrics and /admin/metrics scrapes.
func WithReplicationMetrics(fn func() string) Option {
	return func(s *Server) {
		s.replicationMetrics = fn
	}
}

func New(cfg config.Config, store Store, oauth auth.OAuthProvider, opts ...Option) *Server {
	trustedProxyNets, err := cfg.TrustedProxyNets()
	if err != nil {
		trustedProxyNets = nil
	}
	s := &Server{
		cfg:                      cfg,
		store:                    store,
		keyMgr:                   auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret),
		demoMgr:                  auth.NewDemoManager(cfg.Auth.Demo.SigningSecret),
		oauth:                    oauth,
		now:                      func() time.Time { return time.Now().UTC() },
		client:                   http.DefaultClient,
		trustedProxyNets:         trustedProxyNets,
		version:                  "dev",
		startedAt:                time.Now().UTC(),
		retry503Metrics:          newRetry503Metrics(),
		adminMetrics:             newAdminStateWriteMetrics(),
		privacyRejectMetrics:     newPrivacyRejectMetrics(),
		funnelMetrics:            newFunnelRejectMetrics(),
		chatStartLimits:          newRequestRateLimiter(),
		relayBlindMetadataLimits: newRequestRateLimiter(),
		usageReadLimits:          newRequestRateLimiter(),
		plansLimits:              newRequestRateLimiter(),
		passRPMLimits:            newRequestRateLimiter(),
		passTelemetrySem:         make(chan struct{}, passTelemetrySemSize),
		passTelemetryThrottle:    make(map[string]passTelemetrySampleState),
		supportGrantLimits:       newRequestRateLimiter(),
		deviceAuthLimits:         newRequestRateLimiter(),
		appAttest:                newAppAttestState(),
		devicePollCodeLimits:     newRequestRateLimiter(),
		deviceAuthFailures:       newDeviceFailureLimiter(),
		publicStatsLimits:        newPublicStatsRateLimiter(),
		regionalStatsLimits:      newPublicStatsRateLimiter(),
		regionalKeylessLimits:    newPublicStatsRateLimiter(),
		regionalNegCache:         newRegionalNegativeKeyCache(),
		regionalPosCache:         newRegionalPositiveKeyCache(),
		regionalKeyLookupSem:     make(chan struct{}, regionalKeyLookupMaxInFlight),
		modelStats:               newModelStatsAggregator(),
		idlessDedupe:             newIdlessDedupeIndex(),
		journal:                  discardSettlementJournal{},
		journalAttempts:          newSettlementJournalAttempts(),
		publicFeedCache:          make(map[string]publicFeedCacheEntry),
		modelSlots:               newModelSlots(cfg.Limits.ModelSharedConcurrency),
		modelSlotWait:            modelSlotWait,
		fundingProbeSem:          make(chan struct{}, 8),
		instantFundingProbeSem:   make(chan struct{}, 2),
		syncFundingProbeSem:      make(chan struct{}, 8),
		gzipDecodeByAccount:      make(map[string]int),
		supportLimits:            newRequestRateLimiter(),
		supportPublicLimits:      newRequestRateLimiter(),
		supportPaidCache:         make(map[string]supportPaidCacheEntry),
		supportEmailSem:          make(chan struct{}, supportEmailMaxInFlight),
		routerBackend:            newRouterBackendManager(cfg.RouterBackend, cfg.Auth.KeyHashSecret, cfg.NonStreamRequestTimeout()),
		routedInFlight:           make(map[string]struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.googleOAuth == nil {
		s.googleOAuth = auth.NewGoogleProvider(cfg.Auth.OAuth.Google, nil)
	}
	if s.appleVerifier == nil && cfg.Auth.AppleAuthEnabled {
		s.appleVerifier = auth.NewAppleVerifier(cfg.Auth.Apple, nil)
	}
	s.runtimePolicyBase = runtimePolicyFromConfig(cfg)
	s.runtimePolicy.Store(s.runtimePolicyBase)
	s.applyCoordinatorClientCert()
	s.wrapCoordinatorBillingTransport()
	if s.routerBackend != nil {
		s.routerBackend.policyFn = s.policy
		s.logVideoBuyerRefConfig()
	}
	s.createdAt = s.now().Unix()
	s.requestBodyBudget = newKeyedByteBudget(cfg.Limits.InflightRequestBodyBytes)
	// One request, with its copies, holds at most half the budget, and
	// never less than the largest body it may read with its usual copies
	// (requestHoldBodyCopies): only fields that expand far past their bytes
	// when decoded take a request past that.
	s.requestBodyBudget.maxHold = max(cfg.Limits.InflightRequestBodyBytes/2, requestHoldBodyCopies*cfg.Limits.RequestBodyBytes)
	s.imageBodyBudget = newKeyedByteBudget(imageBodyBudgetBytes(cfg.Limits.InflightRequestBodyBytes))
	s.sealedBodyBudget = newKeyedByteBudget(sealedBodyBudgetBytes(cfg.Limits.InflightRequestBodyBytes))
	s.demandRetention = resolveDemandTelemetryRetention(s.demandRetention, cfg.Storage.DemandRetentionHours)
	s.startDemandTelemetryWriter()
	s.pruneDemandTelemetryRetention(context.Background(), demandTelemetryStartupPruneBudget)
	s.startDemandTelemetryRetentionPruner()
	s.startPassAbuseScorer()
	s.loadRuntimeKillSwitch(context.Background())
	return s
}

// loadRuntimeKillSwitch applies the stored runtime kill switch over the
// config. If it cannot be used (a read error, or no usable state: a missing
// row or an unparseable updated_at both read as a zero UpdatedAt), an
// imported database (one carrying the -import-db record) fails closed:
// every switch is set, because the stored lockdown is what keeps an
// imported production database closed. A failed record lookup fails closed
// too, on any database. A database without the record keeps the config, as
// before.
func (s *Server) loadRuntimeKillSwitch(ctx context.Context) {
	state, err := s.store.GetKillSwitch(ctx)
	if err == nil && !state.UpdatedAt.IsZero() {
		s.cfg.KillSwitch.DemoOnly = state.DemoOnly
		s.cfg.KillSwitch.AllPublicAPI = state.AllPublicAPI
		s.cfg.KillSwitch.InstantSignupOff = state.InstantSignupOff
		// Config can only add the seller switch: rows written before it
		// existed read as false.
		s.cfg.KillSwitch.SellerMarketplaceOff = s.cfg.KillSwitch.SellerMarketplaceOff || state.SellerMarketplaceOff
		return
	}
	imported, lookupErr := s.store.HasImportRecord(ctx)
	if imported || lookupErr != nil {
		s.cfg.KillSwitch.DemoOnly = true
		s.cfg.KillSwitch.AllPublicAPI = true
		s.cfg.KillSwitch.InstantSignupOff = true
		s.cfg.KillSwitch.SellerMarketplaceOff = true
		slog.Error("runtime kill switch unusable; failing closed with every kill switch set",
			"error", err, "stored_state", err == nil, "import_record", imported, "import_record_error", lookupErr)
		return
	}
	if err != nil {
		slog.Warn("runtime kill switch load failed", "error", err)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.cfg.Auth.GitHubOAuthEnabled {
		mux.HandleFunc("/auth/github/start", s.handleGitHubStart)
		mux.HandleFunc("/auth/github/callback", s.handleGitHubCallback)
	}
	if s.cfg.Auth.GoogleOAuthEnabled {
		mux.HandleFunc("/auth/google/start", s.handleGoogleStart)
		mux.HandleFunc("/auth/google/callback", s.handleGoogleCallback)
	}
	mux.Handle("/auth/handoff/exchange", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleHandoffExchange)))
	mux.Handle("/auth/demo-session", s.withCORSWithCredentials(http.MethodPost, http.HandlerFunc(s.handleDemoSession)))
	mux.Handle("/v1/auth/wallet/challenge", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleWalletAuthChallenge)))
	mux.Handle("/v1/auth/wallet/verify", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleWalletAuthVerify)))
	// SPEC-006-R040: RFC 8628 device authorization (features.device_auth).
	mux.HandleFunc("/v1/auth/device/start", s.handleDeviceAuthStart)
	mux.HandleFunc("/v1/auth/appattest/challenge", s.handleAppAttestChallenge)
	mux.HandleFunc("/v1/auth/appattest/guest", s.handleAppAttestGuest)
	mux.HandleFunc("/v1/auth/appattest/link", s.handleAppAttestLink)
	mux.HandleFunc("/v1/app/free-quota", s.handleAppFreeQuota)
	mux.HandleFunc("/v1/auth/device/poll", s.handleDeviceAuthPoll)
	mux.Handle("/v1/auth/device/lookup", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeviceAuthLookup)))
	mux.Handle("/v1/auth/device/approve", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeviceAuthApprove)))
	mux.Handle("/v1/auth/apple/exchange", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleAppleExchange)))
	mux.Handle("/v1/auth/email/start", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleEmailAuthStart)))
	mux.Handle("/v1/auth/email/verify", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleEmailAuthVerify)))
	mux.HandleFunc("/auth/api-keys", s.handleAPIKeys)
	mux.HandleFunc("/auth/api-keys/", s.handleAPIKeyAction)
	mux.HandleFunc("/v1/signup/instant", s.handleInstantSignup)
	if s.cfg.Auth.WalletSessions.Enabled {
		mux.Handle("/auth/wallet-sessions/challenges", s.withCORSMethods([]string{http.MethodPost}, http.HandlerFunc(s.handleWalletSessionChallenges)))
		mux.Handle("/auth/wallet-sessions", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleWalletSessions)))
		mux.Handle("/auth/wallet-sessions/", s.withCORSMethods([]string{http.MethodGet, http.MethodDelete}, http.HandlerFunc(s.handleWalletSessionItem)))
	}
	mux.HandleFunc("/docs", s.handleDocs)
	mux.HandleFunc("/privacy", s.handlePrivacy)
	mux.Handle("/v1/models", s.withCORSWithCredentials(http.MethodGet, http.HandlerFunc(s.handleModels)))
	mux.Handle("/.well-known/hpke-keys", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleEHBPWellKnownKeys)))
	mux.Handle("/v1/.well-known/hpke-keys", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleEHBPWellKnownKeys)))
	mux.Handle("/v1/ehbp/keys", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleEHBPKeysJSON)))
	mux.Handle(ehbpAttestationPath, s.withCORS(http.MethodGet, http.HandlerFunc(s.handleEHBPAttestation)))
	mux.Handle(upstreamEvidencePathPrefix, s.withCORS(http.MethodGet, http.HandlerFunc(s.handleUpstreamEvidence)))
	mux.Handle("/v1/openrouter/models", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleOpenRouterModels)))
	mux.HandleFunc("/v1/usage", s.handleUsage)
	// SPEC-006 §5.5.2 request inspector (malibu-core#156).
	mux.Handle("/v1/activity", s.withCORSMethods([]string{http.MethodGet}, http.HandlerFunc(s.handleActivity)))
	mux.Handle("/v1/swarms/available", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleSwarmsAvailable)))
	mux.Handle("/v1/swarm/completions", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleSwarmCompletions)))
	mux.Handle("/v1/swarm/batch/completions", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleSwarmBatchCompletions)))
	mux.Handle("/v1/swarms/", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleSwarmUsage)))
	mux.Handle("/v1/chat/completions", s.withCORSWithCredentials(http.MethodPost, http.HandlerFunc(s.handleChatCompletions)))
	// SPEC-006 §5.12 routed image generation, billed per image (SPEC-005 §2.1e).
	mux.Handle("/v1/images/generations", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleImageGenerations)))
	mux.Handle("/v1/images/edits", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleImageEdits)))
	// SPEC-006-R041 routed voice, billed per character or second.
	mux.Handle("/v1/audio/speech", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleAudioSpeech)))
	mux.Handle("/v1/audio/transcriptions", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleAudioTranscriptions)))
	mux.HandleFunc("/v1/realtime", s.handleRealtime)
	mux.Handle("/v1/media/charges", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleMediaCharges)))
	mux.Handle("/v1/videos", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleVideos)))
	// Start frames for the video upstream: unauthenticated capability URLs,
	// matched before the generic /v1/videos/ prefix (longest pattern wins).
	mux.Handle(inputRefPathPrefix, http.HandlerFunc(s.handleVideoInputReference))
	mux.Handle("/v1/videos/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost, http.MethodDelete}, http.HandlerFunc(s.handleVideoByID)))
	mux.Handle("/v1/receipts/", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleBuyerReceipt)))
	mux.HandleFunc("/v1/creator/", s.handleCreatorProxy)
	// SPEC-050-R011 MALIBU stake allowance account surface.
	mux.HandleFunc("/v1/stake", s.handleStakeProxy)
	mux.HandleFunc("/v1/stake/", s.handleStakeProxy)
	// SPEC-052 prepaid wallet balance & direct Base USDC deposits (#2709).
	mux.Handle("/v1/keys", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleKeys)))
	mux.Handle("/v1/keys/", s.withCORSMethods([]string{http.MethodGet, http.MethodPatch, http.MethodPost}, http.HandlerFunc(s.handleKeys)))
	mux.Handle("/v1/balance", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleBalance)))
	mux.Handle("/v1/balance/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch}, http.HandlerFunc(s.handleBalance)))
	mux.HandleFunc("/v1/webhooks/stripe", s.handleStripeWebhook)
	// Quota-refill email (malibu-core#208): one-click unsubscribe (served
	// whenever its signing secret is set, so links in sent mail outlive the
	// sender) and the account's notification settings.
	if s.cfg.Notifications.UnsubscribeEnabled() {
		mux.HandleFunc("/v1/notifications/unsubscribe", s.handleNotificationsUnsubscribe)
	}
	mux.Handle("/v1/account/notifications", s.withCORSMethods([]string{http.MethodGet, http.MethodPatch}, http.HandlerFunc(s.handleAccountNotifications)))
	// Base USDC Affiliate Program (#2710) & Node/Affiliate USDC Withdrawals (#2709).
	mux.Handle("/v1/affiliate/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleAffiliateProxy)))
	mux.Handle("/v1/payout/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handlePayoutAccountProxy)))
	s.mountSellerRoutes(mux) // SPEC-056 seller marketplace API
	// Malibu Plans surface.
	mux.Handle("/v1/plans", s.withCORSMethods([]string{http.MethodGet}, http.HandlerFunc(s.handlePlansProxy)))
	mux.Handle("/v1/plans/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost, http.MethodPut}, http.HandlerFunc(s.handlePlansProxy)))
	mux.Handle(promoValidatePath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handlePromoValidate)))
	mux.Handle(promoClaimPath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handlePromoClaim)))
	mux.Handle(promoClaimPrefixPath, s.withCORS(http.MethodDelete, http.HandlerFunc(s.handlePromoClaimDelete)))
	mux.Handle(promoActivePath, s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePromoActive)))
	mux.Handle("/v1/relay-blind/route-reservations", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleRelayBlindRouteReservations)))
	mux.Handle(privacyDirectoryRoute, s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePrivacyDirectory)))
	mux.Handle(privacyDirectoryLogRoute, s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePrivacyDirectoryLog)))
	if s.cfg.Features.ResponsesAPIEnabled {
		mux.Handle("/v1/responses", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleResponses)))
	} else {
		mux.Handle("/v1/responses", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleRelayBlindResponsesDisabled)))
	}
	if s.cfg.Features.AnthropicMessagesEnabled {
		mux.Handle("/v1/messages", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleAnthropicMessages)))
		mux.Handle("/v1/messages/count_tokens", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleAnthropicCountTokens)))
	} else {
		mux.Handle("/v1/messages", s.withCORS(http.MethodPost, http.HandlerFunc(s.handleRelayBlindMessagesDisabled)))
	}
	mux.Handle("/v1/sticky", s.withCORSMethods([]string{http.MethodGet, http.MethodDelete}, http.HandlerFunc(s.handleStickyDelete)))
	mux.Handle("/v1/status", s.withCORS(http.MethodGet, http.HandlerFunc(s.handleStatus)))
	mux.Handle("/v1/rate-card", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicRateCard)))
	mux.Handle(publicMediaRateCardPath, s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicMediaRateCard)))
	mux.Handle("/v1/rate-card.sig", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicRateCardSig)))
	mux.Handle("/v1/stats/overview", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsOverview)))
	mux.Handle("/v1/stats/routability", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsRoutability)))
	mux.Handle("/v1/stats/models", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsModels)))
	mux.Handle(publicSpeedPath, s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicSpeed)))
	mux.Handle("/v1/stats/providers", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsProviders)))
	mux.Handle("/v1/stats/genesis-leaderboard", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsGenesisLeaderboard)))
	mux.Handle("/v1/stats/flop-leaderboard", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsFlopLeaderboard)))
	mux.Handle("/v1/flop/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleFlopProxy)))
	mux.Handle("/v1/network-stats", s.withCORS(http.MethodGet, http.HandlerFunc(s.handlePublicStatsOverview)))
	mux.Handle("/v1/feedback", s.withCORSWithCredentials(http.MethodPost, http.HandlerFunc(s.handleFeedback)))
	mux.Handle("/v1/tickets", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleTickets)))
	mux.Handle("/v1/tickets/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleTicketItem)))
	mux.Handle("/v1/support/chat", s.withCORSMethods([]string{http.MethodPost}, http.HandlerFunc(s.handleSupportChatCreate)))
	mux.Handle("/v1/support/chat/", s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleSupportChatItem)))
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc(FrontDoorPath, s.handleFrontDoor)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/admin/feedback-summary", s.handleFeedbackSummary)
	mux.HandleFunc("/admin/tickets", s.handleAdminTickets)
	mux.HandleFunc("/admin/tickets/", s.handleAdminTicketItem)
	mux.HandleFunc(adminSupportCreditGrantPath, s.handleAdminSupportCreditGrant)
	mux.HandleFunc(adminSupportUnlimitedGrantPath, s.handleAdminSupportUnlimitedGrant)
	mux.HandleFunc(adminSupportLookupPath, s.handleAdminSupportAccountLookup)
	mux.HandleFunc("/admin/demand-latency", s.handleDemandLatency)
	mux.HandleFunc("/admin/kill-switch", s.handleKillSwitch)
	mux.HandleFunc("/admin/buyer-hold", s.handleBuyerHold)
	mux.Handle(accountDeletionPath, s.withCORSMethods([]string{http.MethodGet, http.MethodPost}, http.HandlerFunc(s.handleAccountDeletion)))
	mux.Handle(accountDeletionWalletChallengePath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeletionWalletChallenge)))
	mux.Handle(accountDeletionWalletVerifyPath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeletionWalletVerify)))
	mux.Handle(accountDeletionEmailStartPath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeletionEmailStart)))
	mux.Handle(accountDeletionEmailVerifyPath, s.withCORS(http.MethodPost, http.HandlerFunc(s.handleDeletionEmailVerify)))
	mux.HandleFunc(adminAccountDeletionPath, s.handleAdminAccountDeletion)
	mux.HandleFunc(adminAccountDeletionLookupPath, s.handleAdminAccountDeletionLookup)
	mux.HandleFunc("/admin/replication/status", s.handleAdminReplicationStatus)
	mux.HandleFunc("/admin/replication/fence", s.handleAdminReplicationFence)
	mux.HandleFunc("/admin/replication/unfence", s.handleAdminReplicationUnfence)
	mux.HandleFunc("/admin/replication/demote-reset", s.handleAdminReplicationDemoteReset)
	mux.HandleFunc("/admin/replication/adopt-journal", s.handleAdminReplicationAdoptJournal)
	mux.HandleFunc("/admin/capacity-signal", s.handleCapacitySignal)
	mux.HandleFunc("/admin/signup-metrics", s.handleSignupMetrics)
	mux.HandleFunc("/admin/signups/summary", s.handleSignupsSummary)
	mux.HandleFunc("/admin/notifications/stats", s.handleNotificationStats)
	mux.HandleFunc("/admin/capacity-tier/evaluate", s.handleCapacityEvaluate)
	mux.HandleFunc("/admin/settlement/reconcile", s.handleSettlementReconcile)
	mux.HandleFunc("/admin/settlement/release-holds", s.handleSettlementReleaseHolds)
	mux.HandleFunc("/admin/metrics", s.handleAdminMetrics)
	mux.HandleFunc("/admin/router-backend/status", s.handleRouterBackendStatus)
	mux.HandleFunc("/admin/router-backend/reload", s.handleRouterBackendReload)
	mux.HandleFunc("/admin/policy", s.handleAdminPolicyStatus)
	mux.HandleFunc("/admin/app-attest/summary", s.handleAdminAppAttestSummary)
	mux.HandleFunc("/admin/app-attest/block", s.handleAdminAppAttestBlock)
	mux.HandleFunc("/admin/app-attest/override", s.handleAdminAppAttestOverride)
	mux.HandleFunc("/admin/reseller/", s.handleAdminReseller)
	mux.HandleFunc("/admin/policy/reload", s.handleAdminPolicyReload)
	if s.cfg.Explorer.Enabled {
		mux.HandleFunc("/admin/explorer/buyers", s.handleExplorerBuyers)
		mux.HandleFunc("/admin/explorer/buyers/", s.handleExplorerBuyerDetail)
		mux.HandleFunc("/admin/explorer/sessions", s.handleExplorerSessions)
		mux.HandleFunc("/admin/explorer/sessions/", s.handleExplorerSessionDetail)
		mux.HandleFunc("/admin/explorer/activity", s.handleExplorerActivity)
		mux.HandleFunc("/admin/explorer/health", s.handleExplorerHealth)
	}
	mux.HandleFunc("/", s.handleNotFound)
	return s.middleware(mux)
}

// handleAdminMetrics serves the full /metrics output, internal series
// included, to an operator key of the read scope only. A deployment whose
// edge proxy does not route /metrics can scrape it here, on an origin of
// that proxy that forwards /admin/metrics.
func (s *Server) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	// Authorize first, so a caller without an operator key gets 401
	// whatever the method.
	if !s.adminReadAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.handleMetrics(w, r)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(s.retry503Metrics.prometheus()))
	_, _ = w.Write([]byte(s.adminMetrics.prometheus()))
	if s.privacyMetricsAllowed(r) {
		_, _ = w.Write([]byte(s.privacyRejectMetrics.prometheus()))
		_, _ = w.Write([]byte(s.funnelMetrics.prometheus()))
		_, _ = w.Write([]byte(s.demandTelemetryPrometheus()))
	}
	_, _ = w.Write([]byte(s.idlessDedupe.prometheus()))
	_, _ = w.Write([]byte(s.journal.MetricsSnapshot().Prometheus()))
	_, _ = w.Write([]byte(s.videoMetricsPrometheus(r.Context())))
	if s.privacyMetricsAllowed(r) { // marketplace size is internal
		_, _ = w.Write([]byte(s.sellerMetricsPrometheus()))
		// Load and capacity are internal too.
		_, _ = w.Write([]byte(s.inflight.prometheus()))
		_, _ = w.Write([]byte(s.routedSlotsPrometheus()))
		_, _ = w.Write([]byte(s.routedOfflinePrometheus()))
	}
	if s.privacyMetricsAllowed(r) { // support queue health is internal
		_, _ = w.Write([]byte(s.supportWebhook().prometheus()))
		_, _ = w.Write([]byte(s.supportDrafts.prometheus()))
	}
	if s.routerBackend != nil && s.privacyMetricsAllowed(r) { // routed load is internal
		_, _ = w.Write([]byte(s.routerBackend.slots.prometheus()))
	}
	_, _ = w.Write([]byte(s.runtimePolicyPrometheus()))
	if s.privacyMetricsAllowed(r) { // coordinator reachability is internal
		_, _ = w.Write([]byte(s.poolzCachePrometheus()))
	}
	// Row counts and database size are internal. The store renders the
	// last retention pass's numbers without querying.
	if rm, ok := s.store.(retentionMetricsSource); ok && s.privacyMetricsAllowed(r) {
		_, _ = w.Write([]byte(rm.RetentionMetricsPrometheus()))
	}
	if s.privacyMetricsAllowed(r) { // database load is internal
		_, _ = w.Write([]byte(s.dbWritePrometheus()))
		_, _ = w.Write([]byte(s.backgroundSteps.prometheus()))
	}
	if s.privacyMetricsAllowed(r) { // process memory and body budgets are internal
		_, _ = w.Write([]byte(processMetricsPrometheus()))
		_, _ = w.Write([]byte(s.bodyBudgetPrometheus()))
	}
	if s.replicationMetrics != nil && s.privacyMetricsAllowed(r) {
		_, _ = w.Write([]byte(s.replicationMetrics()))
	}
	if s.privacyMetricsAllowed(r) { // operator-route auth outcomes are internal
		_, _ = w.Write([]byte(s.adminAuth.prometheus(s.cfg.Admin.LegacyOperatorKeyAccepted())))
	}
}

// retentionMetricsSource is the SQLite store's table-retention metrics
// (decision log Entry 77A); test stores need not implement it.
type retentionMetricsSource interface {
	RetentionMetricsPrometheus() string
}

func (s *Server) poolzCachePrometheus() string {
	return fmt.Sprintf("# HELP gateway_poolz_fetch_errors_total Coordinator /poolz fetches that failed.\n"+
		"# TYPE gateway_poolz_fetch_errors_total counter\n"+
		"gateway_poolz_fetch_errors_total %d\n"+
		"# HELP gateway_poolz_stale_served_total Answers served from a /poolz result older than the fresh TTL (during a refresh or after a failed fetch).\n"+
		"# TYPE gateway_poolz_stale_served_total counter\n"+
		"gateway_poolz_stale_served_total %d\n"+
		"# HELP gateway_public_models_fetch_errors_total Coordinator /v1/models fetches that failed because the coordinator was down (transport error, timeout or 5xx) or the fetch panicked.\n"+
		"# TYPE gateway_public_models_fetch_errors_total counter\n"+
		"gateway_public_models_fetch_errors_total %d\n"+
		"# HELP gateway_public_models_stale_served_total /v1/models answers served from the last good listing while the coordinator was down.\n"+
		"# TYPE gateway_public_models_stale_served_total counter\n"+
		"gateway_public_models_stale_served_total %d\n",
		s.poolzFetchErrors.Load(), s.poolzStaleServed.Load(),
		s.publicModelsFetchErrors.Load(), s.publicModelsStaleServed.Load())
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer s.inflight.begin(r.URL.Path)()
		direct := w
		scrubbed := &scrubProviderIdentityWriter{ResponseWriter: w}
		w = scrubbed
		requestID := r.Header.Get("X-Request-ID")
		requestIDClass := retry503RequestIDClassClientSupplied
		if !isUUIDLike(requestID) {
			requestID = newUUID()
			requestIDClass = retry503RequestIDClassGatewayGenerated
		}
		// Gated keys reach only their route allowlist, on every auth path,
		// before anything else reads or records their credential.
		var gatedOK bool
		if gatedCredentialPresent(r) {
			w.Header().Set("X-Request-ID", requestID)
		}
		if r, gatedOK = s.refuseGatedRoute(w, r); !gatedOK {
			return
		}
		if resellerChildCredentialPresent(r) || resellerProvisioningCredentialPresent(r) {
			w.Header().Set("X-Request-ID", requestID)
		}
		var resellerOK bool
		if r, resellerOK = s.refuseResellerChildRoute(w, r); !resellerOK {
			return
		}
		if r, resellerOK = s.refuseResellerProvisioningRoute(w, r); !resellerOK {
			return
		}
		if stripped := stripInternalMacProviderHeaders(r.Header); len(stripped) > 0 {
			slog.Warn("internal header injection stripped", "request_id", requestID, "headers", stripped)
			func() {
				leave, ok := s.EnterBackgroundWriter()
				if !ok {
					unauthenticatedInternalProbes.Add(1)
					return
				}
				defer leave()
				if s.shouldPersistInternalHeaderAudit(r) {
					_ = s.store.InsertAuditEvent(context.Background(), storage.AuditEvent{
						EventID: mustID("audit"), RequestID: requestID, Actor: "public_ingress", Type: "internal_header_injection_stripped",
						Payload: fmt.Sprintf(`{"headers":%q}`, strings.Join(stripped, ",")), CreatedAt: s.now(),
					})
				} else {
					unauthenticatedInternalProbes.Add(1)
				}
			}()
		}
		w.Header().Set("X-Request-ID", requestID)
		if malibuAliasRoute(r.URL.Path) {
			if conflict := normalizeMalibuAliasRequestHeaders(r.Header); conflict != "" {
				msg := conflict + " must be sent at most once and must match its X-MacProvider-* equivalent"
				if (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") && s.cfg.Features.AnthropicMessagesEnabled {
					writeAnthropicMessagesError(w, http.StatusBadRequest, "invalid_request_error", "conflicting_header_alias", msg)
					return
				}
				writeError(w, http.StatusBadRequest, "invalid_request_error", "conflicting_header_alias", msg)
				return
			}
		}
		if s.publicPaused(r.URL.Path) {
			if (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") && s.cfg.Features.AnthropicMessagesEnabled {
				writeAnthropicMessagesError(w, http.StatusServiceUnavailable, "server_error", "public_api_paused", "Malibu beta is paused while capacity catches up. Please retry later.")
				return
			}
			writeError(w, http.StatusServiceUnavailable, "server_error", "public_api_paused", "Malibu beta is paused while capacity catches up. Please retry later.")
			return
		}
		if s.buyerHeld(r) {
			s.writeBuyerHeld(w, r)
			return
		}
		var held *heldBody
		leaveFence, fenced := s.enterReplicationFence(r)
		if fenced {
			defer func() { releaseHeldBody(held) }()
		}
		for fenced {
			answer, switchKey := s.awaitSwitch(w, r)
			held = heldBodyOf(r)
			switch answer {
			case switchServe:
				scrubbed.bodyRead = held != nil && held.rest == nil
				leaveFence, fenced = s.enterReplicationFence(r)
			case switchForward:
				s.forwardToPeer(direct, r, switchKey)
				return
			case switchGone:
				return
			default:
				s.writeReplicationFenced(w, r)
				return
			}
		}
		defer leaveFence()
		ctx := context.WithValue(r.Context(), requestIDKey{}, requestID)
		ctx = context.WithValue(ctx, requestIDClassKey{}, requestIDClass)
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					// A deliberate abort of a response already being
					// streamed: let net/http drop the connection.
					panic(recovered)
				}
				slog.Error("panic recovered", "panic", recovered, "request_id", requestID, "path", logSafePath(r.URL.Path), "stack", string(debug.Stack()))
				if (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") && s.cfg.Features.AnthropicMessagesEnabled {
					writeAnthropicMessagesError(w, http.StatusInternalServerError, "server_error", "internal_error", "Internal server error")
					return
				}
				writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "Internal server error")
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func hasModelsCredentialOrSelectorHeaders(r *http.Request) bool {
	return len(r.Header.Values("Authorization")) > 0 ||
		len(r.Header.Values("X-Demo-Token")) > 0 ||
		len(r.Header.Values("X-Api-Key")) > 0 ||
		len(r.Header.Values(poolSelectHeader)) > 0 ||
		len(r.Header.Values("X-MacProvider-Session-Signature")) > 0 ||
		len(r.Header.Values("X-MacProvider-Session-Timestamp")) > 0
}

func modelsOnboardingMetadata() map[string]string {
	return map[string]string{
		"skill_url":            "https://get.malibu.tech/skill.md",
		"llms_url":             "https://malibu.tech/llms.txt",
		"rate_card_url":        "https://api.malibu.tech/v1/rate-card",
		"plans_url":            "https://malibu.tech/plans",
		"wallet_challenge_url": "https://api.malibu.tech/v1/auth/wallet/challenge",
		"wallet_verify_url":    "https://api.malibu.tech/v1/auth/wallet/verify",
		"console_url":          "https://malibu.tech/console/",
	}
}

func addVaryHeaders(h http.Header, names ...string) {
	existing := make(map[string]struct{})
	for _, val := range h.Values("Vary") {
		for _, part := range strings.Split(val, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				existing[strings.ToLower(trimmed)] = struct{}{}
			}
		}
	}
	for _, name := range names {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			continue
		}
		if _, ok := existing[key]; ok {
			continue
		}
		h.Add("Vary", name)
		existing[key] = struct{}{}
	}
}

const (
	maxModelsUpstreamBytes = 4 << 20
	publicModelsCacheTTL   = 5 * time.Second
	// publicModelsStaleServeWindow: when the coordinator /v1/models fetch
	// fails (5xx, timeout, unreachable), GET /v1/models answers with the last
	// good payload if it is at most this old, instead of an error.
	// publicModelsFailBackoff spaces the fetch retries while it does.
	publicModelsStaleServeWindow       = 10 * time.Minute
	publicModelsFailBackoff            = 5 * time.Second
	coordinatorGenericModelNotFoundMsg = "No provider has advertised the requested model. Call GET /v1/models to list currently available models."
	notFoundHintModelCatalogKey        = "zai-org/glm-5.3-flash-uncensored"
)

func (s *Server) coordinatorModelsTimeout() time.Duration {
	if t := s.policy().CoordinatorTimeout(); t > 0 && t < publicUpstreamTimeout {
		return t
	}
	return publicUpstreamTimeout
}

func extractNotFoundHintModelID(body map[string]any) string {
	data, ok := body["data"].([]any)
	if !ok {
		return ""
	}
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		avail, _ := entry["available"].(bool)
		if !avail {
			continue
		}
		id, _ := entry["id"].(string)
		id = strings.TrimSpace(id)
		if id == "" || strings.HasPrefix(strings.ToLower(id), "pool/") {
			continue
		}
		if config.NormalizeModelKey(id) == notFoundHintModelCatalogKey {
			return id
		}
	}
	return ""
}

func (s *Server) recordNotFoundHintModelID(hintID string, routerSt *routerBackendState, ehbpEnabled bool) {
	s.publicModelsMu.Lock()
	s.publicModelsHintID = hintID
	s.publicModelsHintExpires = s.now().Add(publicModelsCacheTTL)
	s.publicModelsHintRouterSt = routerSt
	s.publicModelsHintEHBP = ehbpEnabled
	s.publicModelsMu.Unlock()
}

func (s *Server) cachedNotFoundHintModelID() string {
	now := s.now()
	currentRouterSt := s.routerBackend.currentState()
	currentEHBP := s.cfg.Features.EHBP.Enabled
	s.publicModelsMu.Lock()
	defer s.publicModelsMu.Unlock()
	if s.publicModelsHintID == "" || !now.Before(s.publicModelsHintExpires) {
		return ""
	}
	if s.publicModelsHintRouterSt != currentRouterSt || s.publicModelsHintEHBP != currentEHBP {
		return ""
	}
	return s.publicModelsHintID
}

func (s *Server) enrichModelNotFoundBody(body []byte) []byte {
	hintID := s.cachedNotFoundHintModelID()
	if hintID == "" {
		return body
	}
	var env map[string]any
	if err := json.Unmarshal(body, &env); err != nil || env == nil {
		return body
	}
	errObj, ok := env["error"].(map[string]any)
	if !ok || errObj == nil {
		return body
	}
	code, _ := errObj["code"].(string)
	msg, _ := errObj["message"].(string)
	if strings.TrimSpace(code) != "model_not_found" || strings.TrimSpace(msg) != coordinatorGenericModelNotFoundMsg {
		return body
	}
	errObj["message"] = "No provider has advertised the requested model. Call GET /v1/models to list currently available models, including " + hintID + "."
	updated, err := json.Marshal(env)
	if err != nil {
		return body
	}
	return updated
}

func (s *Server) cachedPublicModelsLocked(now time.Time) ([]byte, bool) {
	if len(s.publicModelsPayload) == 0 {
		return nil, false
	}
	if !now.Before(s.publicModelsExpiresAt) {
		return nil, false
	}
	if s.publicModelsRouterSt != s.routerBackend.currentState() || s.publicModelsEHBPEnable != s.cfg.Features.EHBP.Enabled || s.publicModelsTEESealedOnly != s.teeSealedOnlyEnabled() {
		return nil, false
	}
	return s.publicModelsPayload, true
}

// publicModelsStaleUsableLocked reports whether the last good /v1/models
// payload may stand in for a failed coordinator fetch: it exists, is at most
// publicModelsStaleServeWindow old, and was built for the current router
// backend state and EHBP setting.
func (s *Server) publicModelsStaleUsableLocked(now time.Time) bool {
	if len(s.publicModelsPayload) == 0 || s.publicModelsFetchedAt.IsZero() {
		return false
	}
	if now.Sub(s.publicModelsFetchedAt) > publicModelsStaleServeWindow {
		return false
	}
	return s.publicModelsRouterSt == s.routerBackend.currentState() && s.publicModelsEHBPEnable == s.cfg.Features.EHBP.Enabled && s.publicModelsTEESealedOnly == s.teeSealedOnlyEnabled()
}

func writeJSONRawBytes(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	setNoStoreHeaders(w.Header())
	addVaryHeaders(w.Header(),
		"Origin",
		"Authorization",
		"X-Demo-Token",
		"X-Api-Key",
		poolSelectHeader,
		"X-MacProvider-Session-Signature",
		"X-MacProvider-Session-Timestamp",
		"X-Malibu-Pool-Select",
		"X-Malibu-Session-Signature",
		"X-Malibu-Session-Timestamp",
		"Cookie",
	)
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	hasCredentialsOrSelectors := hasModelsCredentialOrSelectorHeaders(r)
	if !hasCredentialsOrSelectors {
		s.servePublicModels(w, r, start)
		return
	}
	authn, ok := s.authenticateAny(w, r)
	if !ok {
		return
	}
	if authn.WalletSession != nil {
		s.setWalletSessionHeaders(w.Header())
		if !s.requireEmptyWalletSessionBody(w, r) {
			return
		}
		if _, ok := s.requireWalletSessionSignature(w, r, "/v1/models", nil); !ok {
			return
		}
	}
	// SPEC-006-R018 (#1816): resolve pool selection unconditionally across all
	// header values and before wallet-session replay consumption so multi-header
	// selectors cannot bypass validation or burn replay slots on 503.
	accountID := ""
	if authn.Bearer != nil {
		accountID = authn.Bearer.AccountID
	}
	poolID, poolErr := s.resolvePoolSelection(r.Context(), r.Header, accountID, !authn.Demo && authn.WalletSession == nil && accountID != "")
	if poolErr != nil {
		s.enforcePoolRejectionTimingFloor(start)
		writeError(w, poolErr.status, poolErr.typ, poolErr.code, poolErr.message)
		return
	}
	if authn.WalletSession != nil {
		if !s.admitWalletSessionMetadata(w, r, authn.WalletSession, "/v1/models") {
			return
		}
	}
	poolAccountID := ""
	if poolID != "" {
		poolAccountID = accountID
	}
	// While the coordinator is down, an authenticated listing that would
	// otherwise be built from the full public view (no pool selection, wallet
	// session, demo token or wholesale account) is answered at once with the
	// last good public listing (publicModelsStaleServeWindow). Account-specific
	// additions are missing until the coordinator is back; admission still
	// enforces every per-key rule.
	isChild := isResellerChildBearer(r.Context(), authn.BearerMeta)
	if isChild {
		r = r.WithContext(withResellerChildKey(r.Context()))
	}
	if isChild && authn.Bearer != nil {
		if err := s.syncKeyAllowedModels(r.Context(), authn.Bearer, requestID(r)); err != nil {
			writeKeyBudgetsUnavailable(w)
			return
		}
	}
	staleEligible := !isChild && poolID == "" && authn.WalletSession == nil && !authn.Demo &&
		(authn.Bearer == nil || !s.isWholesaleAccount(authn.Bearer.AccountID))
	if staleEligible {
		if stale, fetchedAt, ok := s.publicModelsWhileFailing(requestID(r)); ok {
			s.writeStalePublicModels(w, r, stale, fetchedAt)
			return
		}
	}
	payload, errStatus, errType, errCode, errMsg, coordinatorDown := s.buildModelsPayload(r.Context(), requestID(r), r, authn, poolID, poolAccountID, true)
	if coordinatorDown && staleEligible && r.Context().Err() == nil {
		if stale, fetchedAt, ok := s.notePublicModelsCoordinatorDown(); ok {
			s.writeStalePublicModels(w, r, stale, fetchedAt)
			return
		}
	}
	if errStatus != 0 {
		writeError(w, errStatus, errType, errCode, errMsg)
		return
	}
	if isChild {
		var allowed []string
		if authn.Bearer != nil {
			allowed = authn.Bearer.AllowedModels
		}
		payload = s.filterModelsPayloadForResellerChild(payload, allowed, s.policy())
	}
	writeJSONRawBytes(w, http.StatusOK, s.maybeExpandModelsPayloadForRequest(r, payload))
}

// publicModelsWhileFailing returns the last good public /v1/models listing
// while the coordinator is known to be down and that listing may stand in for
// it (publicModelsStaleUsableLocked), starting a background refetch when one
// is due.
func (s *Server) publicModelsWhileFailing(reqID string) ([]byte, time.Time, bool) {
	s.publicModelsMu.Lock()
	defer s.publicModelsMu.Unlock()
	now := s.now()
	if !s.publicModelsFailing || !s.publicModelsStaleUsableLocked(now) {
		return nil, time.Time{}, false
	}
	s.startPublicModelsRefreshLocked(now, reqID)
	return s.publicModelsPayload, s.publicModelsFetchedAt, true
}

// notePublicModelsCoordinatorDown records a coordinator-down /v1/models fetch
// (transport error, timeout or 5xx) and returns the last good public listing
// when it may stand in. Further callers get that listing at once until a
// background refetch succeeds or the listing ages out.
func (s *Server) notePublicModelsCoordinatorDown() ([]byte, time.Time, bool) {
	s.publicModelsFetchErrors.Add(1)
	s.publicModelsMu.Lock()
	defer s.publicModelsMu.Unlock()
	now := s.now()
	if !s.publicModelsStaleUsableLocked(now) {
		s.publicModelsFailing = false
		return nil, time.Time{}, false
	}
	if !s.publicModelsFailing {
		s.publicModelsFailing = true
		s.publicModelsFailUntil = now.Add(publicModelsFailBackoff)
		slog.Warn("serving last good /v1/models while the coordinator is down",
			"age_s", int(now.Sub(s.publicModelsFetchedAt).Seconds()))
	}
	return s.publicModelsPayload, s.publicModelsFetchedAt, true
}

// startPublicModelsRefreshLocked starts one detached public /v1/models fetch
// when the coordinator is down, none is running and the backoff has passed.
// Callers keep getting the last good listing meanwhile.
func (s *Server) startPublicModelsRefreshLocked(now time.Time, reqID string) {
	if s.publicModelsFlight != nil || now.Before(s.publicModelsFailUntil) {
		return
	}
	// Space refetches even if this one hangs until its timeout.
	s.publicModelsFailUntil = now.Add(publicModelsFailBackoff)
	flight := &publicModelsFlight{done: make(chan struct{})}
	s.publicModelsFlight = flight
	state := s.routerBackend.currentState()
	ehbp := s.cfg.Features.EHBP.Enabled
	teeSealedOnly := s.teeSealedOnlyEnabled()
	go s.runPublicModelsFetch(flight, reqID, state, ehbp, teeSealedOnly)
}

// writeStalePublicModels answers with the last good public listing, marked
// with X-Malibu-Stale and Age.
func (s *Server) writeStalePublicModels(w http.ResponseWriter, r *http.Request, payload []byte, fetchedAt time.Time) {
	s.publicModelsStaleServed.Add(1)
	age := int64(s.now().Sub(fetchedAt) / time.Second)
	if age < 0 {
		age = 0
	}
	w.Header().Set("X-Malibu-Stale", "1")
	w.Header().Set("Age", strconv.FormatInt(age, 10))
	writeJSONRawBytes(w, http.StatusOK, s.maybeExpandModelsPayloadForRequest(r, payload))
}

func (s *Server) servePublicModels(w http.ResponseWriter, r *http.Request, start time.Time) {
	if s.publicStatsLimits != nil || s.regionalKeylessLimits != nil {
		// handleModels routes all credentialed requests through authenticateAny,
		// so servePublicModels only serves keyless requests.
		decision := s.publicReadRateDecision(r, "/v1/models", "", start)
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, decision.RetryAfterSeconds)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limited", "Too many models discovery requests")
			return
		}
	}
	s.publicModelsMu.Lock()
	if cached, ok := s.cachedPublicModelsLocked(start); ok {
		s.publicModelsMu.Unlock()
		writeJSONRawBytes(w, http.StatusOK, s.maybeExpandModelsPayloadForRequest(r, cached))
		return
	}
	if s.publicModelsFailing && s.publicModelsStaleUsableLocked(start) {
		s.startPublicModelsRefreshLocked(start, requestID(r))
		stale, fetchedAt := s.publicModelsPayload, s.publicModelsFetchedAt
		s.publicModelsMu.Unlock()
		s.writeStalePublicModels(w, r, stale, fetchedAt)
		return
	}
	flight := s.publicModelsFlight
	if flight == nil {
		flight = &publicModelsFlight{done: make(chan struct{})}
		s.publicModelsFlight = flight
		state := s.routerBackend.currentState()
		ehbp := s.cfg.Features.EHBP.Enabled
		teeSealedOnly := s.teeSealedOnlyEnabled()
		s.publicModelsMu.Unlock()
		s.runPublicModelsFetch(flight, requestID(r), state, ehbp, teeSealedOnly)
	} else {
		s.publicModelsMu.Unlock()
	}
	select {
	case <-flight.done:
	case <-r.Context().Done():
		return
	}
	if r.Context().Err() != nil {
		return
	}
	if flight.status != 0 {
		writeError(w, flight.status, flight.errType, flight.errCode, flight.errMsg)
		return
	}
	if flight.stale {
		s.writeStalePublicModels(w, r, flight.payload, flight.fetchedAt)
		return
	}
	writeJSONRawBytes(w, http.StatusOK, s.maybeExpandModelsPayloadForRequest(r, flight.payload))
}

// runPublicModelsFetch performs one shared public /v1/models fetch and
// publishes its outcome on flight. It is detached from any caller's context
// so a single aborted probe cannot poison concurrent followers.
func (s *Server) runPublicModelsFetch(flight *publicModelsFlight, reqID string, sampledState *routerBackendState, sampledEHBP, sampledTEESealedOnly bool) {
	var (
		payload                  []byte
		errStatus                int
		errType, errCode, errMsg string
		coordinatorDown          bool
		completedNormally        bool
	)
	defer func() {
		// The refetch may run on its own goroutine, outside net/http's
		// per-request recovery: a panic here must not take the gateway down.
		if p := recover(); p != nil {
			s.publicModelsFetchErrors.Add(1)
			slog.Error("public /v1/models fetch panicked", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
		if coordinatorDown {
			s.publicModelsFetchErrors.Add(1)
		}
		s.publicModelsMu.Lock()
		now := s.now()
		switch {
		case !completedNormally:
			flight.status = http.StatusServiceUnavailable
			flight.errType = "service_unavailable"
			flight.errCode = serviceUnavailableCode
			flight.errMsg = serviceUnavailableMessage
		case errStatus == 0:
			copied := append([]byte(nil), payload...)
			s.publicModelsPayload = copied
			s.publicModelsExpiresAt = now.Add(publicModelsCacheTTL)
			s.publicModelsFetchedAt = now
			s.publicModelsFailing = false
			s.publicModelsFailUntil = time.Time{}
			s.publicModelsRouterSt = sampledState
			s.publicModelsEHBPEnable = sampledEHBP
			s.publicModelsTEESealedOnly = sampledTEESealedOnly
			flight.payload = copied
		case coordinatorDown && s.publicModelsStaleUsableLocked(now):
			if !s.publicModelsFailing {
				slog.Warn("serving last good /v1/models while the coordinator is down",
					"status", errStatus, "code", errCode,
					"age_s", int(now.Sub(s.publicModelsFetchedAt).Seconds()))
			}
			s.publicModelsFailing = true
			if s.publicModelsFailUntil.Before(now.Add(publicModelsFailBackoff)) {
				s.publicModelsFailUntil = now.Add(publicModelsFailBackoff)
			}
			flight.payload = s.publicModelsPayload
			flight.stale = true
			flight.fetchedAt = s.publicModelsFetchedAt
		default:
			// A refusal (4xx, malformed listing, Tier-2 metadata unavailable)
			// or no usable last good listing: fail closed.
			s.publicModelsFailing = false
			flight.status = errStatus
			flight.errType = errType
			flight.errCode = errCode
			flight.errMsg = errMsg
		}
		s.publicModelsFlight = nil
		close(flight.done)
		s.publicModelsMu.Unlock()
	}()
	fetchCtx, cancel := context.WithTimeout(context.Background(), s.coordinatorModelsTimeout())
	defer cancel()
	// r is only read for pool selections; the public view has none.
	payload, errStatus, errType, errCode, errMsg, coordinatorDown = s.buildModelsPayload(fetchCtx, reqID, nil, authResult{}, "", "", false)
	completedNormally = true
}

func (s *Server) buildModelsPayload(ctx context.Context, reqID string, r *http.Request, authn authResult, poolID, poolAccountID string, preferFreshMeta bool) ([]byte, int, string, string, string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, s.coordinatorModelsTimeout())
	defer cancel()
	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(s.coordinatorBuyerURL(), "/")+"/v1/models", nil)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "service_unavailable", serviceUnavailableCode, serviceUnavailableMessage, false
	}
	// SPEC-006 v0.X R-G3 / SPEC-002 v1.4.2 R-2: gateway forwards the
	// buyer-visible request id verbatim so the coordinator's
	// request_log.external_request_id matches the gateway's
	// usage_events.request_id on a per-request basis.
	upReq.Header.Set("X-Request-ID", reqID)
	if poolID != "" {
		s.setCoordinatorChatContext(upReq.Header, r, poolAccountID)
		advertiseCapacityShed429(upReq.Header)
		upReq.Header.Set(poolEmitHeader, poolID)
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) { // the buyer hung up
			logCoordinatorUnavailable(reqID, "/v1/models")
		}
		return nil, http.StatusServiceUnavailable, "service_unavailable", serviceUnavailableCode, serviceUnavailableMessage, true
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		// Only a coordinator 5xx counts as down; a 4xx is a refusal.
		return nil, http.StatusBadGateway, "api_error", "models_error", "Could not load models", resp.StatusCode >= http.StatusInternalServerError
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsUpstreamBytes+1))
	if err != nil {
		// The connection broke or timed out mid-body.
		return nil, http.StatusBadGateway, "api_error", "models_error", "Could not load models", true
	}
	if int64(len(rawBody)) > maxModelsUpstreamBytes {
		return nil, http.StatusBadGateway, "api_error", "models_error", "Could not load models", false
	}
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil || body == nil {
		return nil, http.StatusBadGateway, "api_error", "models_error", "Could not load models", false
	}
	sanitizeModelsResponse(body, poolID)
	if poolID == "" {
		s.recordCoordinatorReasoningFromModelsBody(body, s.now())
	}
	annotateModelOutputLimits(body, s.policy().Limits, authn.Demo)
	if !authn.Demo && authn.WalletSession == nil && (authn.Bearer == nil || !s.isWholesaleAccount(authn.Bearer.AccountID)) {
		viewerAccountID := ""
		if authn.Bearer != nil {
			viewerAccountID = authn.Bearer.AccountID
		}
		s.mergeRouterBackendModels(body, poolID, false)
		s.mergeRouterMediaModels(body, poolID, viewerAccountID, s.currentMediaPricing)
	}
	// Strip/omit capabilities.ehbp after merging routed models: disabled gateways
	// answer EHBP requests 404 ehbp_disabled, and routes without EHBP support
	// must not advertise capabilities.ehbp=false. Always strip any upstream or
	// stale capabilities.ehbp_required; the gateway re-annotates it once below
	// after public ID rewriting.
	stripModelsEHBPCapability(body, s.cfg.Features.EHBP.Enabled)
	normalizeModelsResponse(body)
	annotateModelServingPrecision(body)
	if authn.WalletSession != nil {
		filterModelsForWalletSession(body, walletModelAllowlist(authn.WalletSession.Session))
	}
	disclosure, ok := s.tier1DisclosureForModelsWithFreshness(body, reqCtx, preferFreshMeta)
	if !ok {
		return nil, http.StatusBadGateway, "api_error", "tier2_metadata_unavailable", "Tier-2 metadata unavailable", false
	}
	if poolID == "" && s.cfg.Features.PublishPublicModelIDs() {
		publishPublicModelIDsWithPolicy(body, &disclosure, s.policy())
	}
	if s.cfg.Features.EHBP.Enabled {
		annotateModelsEHBPRequired(body, s.modelEntryRequiresEHBP)
	}
	annotateModelReasoningAliases(body)
	if poolID == "" && !authn.Demo && authn.WalletSession == nil && authn.Bearer == nil {
		s.recordNotFoundHintModelID(extractNotFoundHintModelID(body), s.routerBackend.currentState(), s.cfg.Features.EHBP.Enabled)
	}
	body["tier1_disclosure"] = disclosure
	body["onboarding"] = modelsOnboardingMetadata()
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, http.StatusBadGateway, "api_error", "models_error", "Could not load models", false
	}
	return encoded, 0, "", "", "", false
}

// publishPublicModelIDs rewrites each GET /v1/models entry's `id` to its clean
// canonical public model ID (#117) when registered and collision-free, moving
// the previous `id` to the front of `aliases` so legacy clients and metadata
// matchers still see it.
func publishPublicModelIDs(body map[string]any, disclosure *tier1Disclosure) {
	publishPublicModelIDsWithPolicy(body, disclosure, nil)
}

func publishPublicModelIDsWithPolicy(body map[string]any, disclosure *tier1Disclosure, pol *RuntimePolicy) {
	data, ok := body["data"].([]any)
	if !ok || len(data) == 0 {
		return
	}
	type plan struct {
		entry   map[string]any
		oldID   string
		pubID   string
		finalID string
	}
	plans := make([]plan, len(data))
	targetCounts := make(map[string]int, len(data))
	for i, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		oldID, _ := entry["id"].(string)
		if oldID == "" || strings.HasPrefix(strings.ToLower(oldID), "pool/") {
			continue
		}
		pubID := pol.PublicModelIDFor(oldID)
		if pubID != "" && !isPublicModelID(pubID) {
			pubID = ""
		}
		// Routed media entries keep their configured id: the image and video
		// handlers match configured ids and aliases only.
		if mod, _ := entry["modality"].(string); isMediaModality(mod) {
			pubID = ""
		}
		proposed := oldID
		if pubID != "" {
			proposed = pubID
		}
		targetCounts[strings.ToLower(proposed)]++
		plans[i] = plan{entry: entry, oldID: oldID, pubID: pubID}
	}
	finalListedIDs := make(map[string]bool, len(data))
	renamed := make(map[string]string)
	for i := range plans {
		p := &plans[i]
		if p.entry == nil {
			continue
		}
		if p.pubID != "" && targetCounts[strings.ToLower(p.pubID)] == 1 {
			p.finalID = p.pubID
		} else {
			p.finalID = p.oldID
		}
		finalListedIDs[strings.ToLower(p.finalID)] = true
		if p.finalID != p.oldID {
			renamed[p.oldID] = p.finalID
		}
	}
	for i := range plans {
		p := &plans[i]
		if p.entry == nil {
			continue
		}
		changedID := p.finalID != p.oldID
		if changedID {
			p.entry["id"] = p.finalID
		}
		rawAliases, hasAliases := p.entry["aliases"]
		existingAliases := extractStringSlice(rawAliases)
		if !strings.EqualFold(p.finalID, p.oldID) || hasAliases {
			rebuilt := make([]string, 0, len(existingAliases)+1)
			seen := make(map[string]bool, len(existingAliases)+1)
			appendAlias := func(alias string) {
				alias = strings.TrimSpace(alias)
				if alias == "" || len(rebuilt) >= 64 {
					return
				}
				lower := strings.ToLower(alias)
				if seen[lower] || finalListedIDs[lower] {
					return
				}
				seen[lower] = true
				rebuilt = append(rebuilt, alias)
			}
			if !strings.EqualFold(p.finalID, p.oldID) {
				appendAlias(p.oldID)
			}
			for _, a := range existingAliases {
				appendAlias(a)
			}
			p.entry["aliases"] = rebuilt
		}
		if len(renamed) > 0 {
			if members := extractStringSlice(p.entry["members"]); len(members) > 0 {
				updated := make([]string, len(members))
				for j, m := range members {
					if newID, ok := renamed[m]; ok {
						updated[j] = newID
					} else {
						updated[j] = m
					}
				}
				p.entry["members"] = updated
			}
		}
	}
	if disclosure != nil && disclosure.OperatorConstrainedPrivacy != nil && len(disclosure.OperatorConstrainedPrivacy.Models) > 0 && len(renamed) > 0 {
		remapped := make(map[string]privacyProviderCounts, len(disclosure.OperatorConstrainedPrivacy.Models))
		for id, counts := range disclosure.OperatorConstrainedPrivacy.Models {
			if newID, ok := renamed[id]; ok {
				remapped[newID] = counts
			} else {
				remapped[id] = counts
			}
		}
		disclosure.OperatorConstrainedPrivacy.Models = remapped
	}
}

func extractStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func stripModelsEHBPCapability(body map[string]any, ehbpEnabled bool) {
	data, _ := body["data"].([]any)
	for _, entry := range data {
		model, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if caps, ok := model["capabilities"].(map[string]any); ok {
			if !ehbpEnabled {
				delete(caps, "ehbp")
			} else if enabled, ok := caps["ehbp"].(bool); !ok || !enabled {
				delete(caps, "ehbp")
			}
			// Gateway-owned: never let upstream or stale entries advertise ehbp_required.
			delete(caps, "ehbp_required")
		}
	}
}

func annotateModelsEHBPRequired(body map[string]any, modelRequiresEHBP func(string) bool) {
	if modelRequiresEHBP == nil {
		return
	}
	data, _ := body["data"].([]any)
	for _, entry := range data {
		model, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		id, _ := model["id"].(string)
		if !modelRequiresEHBP(id) {
			continue
		}
		caps, ok := model["capabilities"].(map[string]any)
		if !ok {
			caps = map[string]any{}
			model["capabilities"] = caps
		}
		caps["ehbp_required"] = true
	}
}

// normalizeModelsResponse aligns top-level context_length / max_context_tokens
// and normalized capability fields across both pool models and routed models.
func normalizeModelsResponse(body map[string]any) {
	data, _ := body["data"].([]any)
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		caps, hasCaps := entry["capabilities"].(map[string]any)
		ctxLen, hasCtx := entry["context_length"]
		hasCtx = hasCtx && valueIsPositiveNumber(ctxLen)
		if !hasCtx {
			if maxCtx, ok := entry["max_context_tokens"]; ok && valueIsPositiveNumber(maxCtx) {
				ctxLen = maxCtx
				hasCtx = true
			} else if hasCaps {
				if cCtx, ok := caps["context_length"]; ok && valueIsPositiveNumber(cCtx) {
					ctxLen = cCtx
					hasCtx = true
				} else if cMaxCtx, ok := caps["max_context_tokens"]; ok && valueIsPositiveNumber(cMaxCtx) {
					ctxLen = cMaxCtx
					hasCtx = true
				}
			}
		}
		if hasCtx {
			entry["context_length"] = ctxLen
			if maxCtx, ok := entry["max_context_tokens"]; !ok || !valueIsPositiveNumber(maxCtx) {
				entry["max_context_tokens"] = ctxLen
			}
		}
		if hasCaps {
			if hasCtx {
				if cCtx, ok := caps["context_length"]; !ok || !valueIsPositiveNumber(cCtx) {
					caps["context_length"] = ctxLen
				}
				if cMaxCtx, ok := caps["max_context_tokens"]; !ok || !valueIsPositiveNumber(cMaxCtx) {
					caps["max_context_tokens"] = ctxLen
				}
			}
			if maxOut, ok := entry["max_output_tokens"]; ok && valueIsJSONNumber(maxOut) {
				if _, exists := caps["max_output_tokens"]; !exists {
					caps["max_output_tokens"] = maxOut
				}
			}
			// Chat-only default: image and video entries take no tools.
			if mod, _ := entry["modality"].(string); !isMediaModality(mod) {
				if tc, exists := caps["tool_choice"]; !exists || tc == nil {
					caps["tool_choice"] = []any{}
				}
			}
		}
	}
}

func valueIsPositiveNumber(v any) bool {
	switch n := v.(type) {
	case int:
		return n > 0
	case int64:
		return n > 0
	case uint64:
		return n > 0
	case float64:
		return n > 0 && !math.IsInf(n, 0) && !math.IsNaN(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i > 0
		}
		if f, err := n.Float64(); err == nil {
			return f > 0 && !math.IsInf(f, 0) && !math.IsNaN(f)
		}
	}
	return false
}

func sanitizeModelsResponse(body map[string]any, poolID string) {
	for key, value := range body {
		if sanitized, ok := sanitizeModelsTopLevelValue(key, value); ok {
			body[key] = sanitized
		} else {
			delete(body, key)
		}
	}
	if obj, ok := body["object"].(string); !ok || obj != "list" {
		body["object"] = "list"
	}
	data, ok := body["data"].([]any)
	if !ok {
		body["data"] = []any{}
		return
	}
	candidates := make([]sanitizedModelCandidate, 0, len(data))
	modelIDCounts := make(map[string]int, len(data))
	for _, item := range data {
		model, ok := item.(map[string]any)
		if !ok {
			continue
		}
		clean := make(map[string]any, len(model)+1)
		var rawMembers any
		for key, value := range model {
			if key == "aliases" && poolID != "" {
				continue
			}
			if key == "members" {
				rawMembers = value
				continue
			}
			if key == "macprovider_pool_model" {
				// SPEC-006-R018: the closed pool-model object survives only
				// in the pool view it was requested for.
				if sanitizedValue, ok := sanitizePoolModelObject(value, poolID); ok {
					clean[key] = sanitizedValue
				}
				continue
			}
			if sanitizedValue, ok := sanitizeModelEntryValue(key, value); ok {
				clean[key] = sanitizedValue
			}
		}
		id, ok := sanitizedModelEntryID(clean)
		if !ok {
			continue
		}
		// A selected pool view is exclusive to that pool's signed entries;
		// the default list never carries a pool/ id.
		if poolID != "" {
			pm, ok := clean["macprovider_pool_model"].(map[string]any)
			if !ok || pm["pool_model_id"] != id {
				continue
			}
		} else if strings.HasPrefix(id, "pool/") {
			continue
		}
		clean["compute_integrity"] = makeModelComputeIntegrityUnavailableStatus()
		modelIDCounts[id]++
		candidates = append(candidates, sanitizedModelCandidate{id: id, entry: clean, rawMembers: rawMembers})
	}
	// Alias claims must not shadow listed IDs or ambiguously name multiple rows.
	aliasOwners := map[string]int{}
	listedIDs := map[string]bool{}
	for _, candidate := range candidates {
		listedIDs[strings.ToLower(candidate.id)] = true
	}
	for _, candidate := range candidates {
		if aliases, ok := candidate.entry["aliases"].([]any); ok {
			for _, alias := range aliases {
				aliasOwners[strings.ToLower(alias.(string))]++
			}
		}
	}
	for _, candidate := range candidates {
		if aliases, ok := candidate.entry["aliases"].([]any); ok {
			clean := make([]any, 0, len(aliases))
			for _, alias := range aliases {
				key := strings.ToLower(alias.(string))
				if !listedIDs[key] && aliasOwners[key] == 1 {
					clean = append(clean, alias)
				}
			}
			candidate.entry["aliases"] = clean
		}
	}
	sanitized := make([]any, 0, len(candidates))
	modelIDs := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if poolID != "" && modelIDCounts[candidate.id] != 1 {
			continue
		}
		modelIDs[candidate.id] = struct{}{}
	}
	for _, candidate := range candidates {
		if _, ok := modelIDs[candidate.id]; !ok {
			continue
		}
		if members, ok := sanitizeMemberReferences(candidate.rawMembers, modelIDs); ok {
			candidate.entry["members"] = members
		}
		sanitized = append(sanitized, candidate.entry)
	}
	body["data"] = sanitized
}

// annotateModelOutputLimits advertises each entry's effective buyer output
// limit (SPEC-006 §5.3), the same value chat admission enforces, at top level
// and inside capabilities so clients can size max_tokens up front.
func annotateModelOutputLimits(body map[string]any, limits config.LimitsConfig, demo bool) {
	data, _ := body["data"].([]any)
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := entry["id"].(string)
		limit := limits.MaxOutputTokensForModel(id)
		if demo {
			limit = min(limit, limits.DemoMaxTokensPerRequest)
		}
		entry["max_output_tokens"] = limit
		if capabilities, ok := entry["capabilities"].(map[string]any); ok {
			capabilities["max_output_tokens"] = limit
		}
	}
}

type sanitizedModelCandidate struct {
	id         string
	entry      map[string]any
	rawMembers any
}

func sanitizedModelEntryID(entry map[string]any) (string, bool) {
	id, ok := entry["id"].(string)
	if !ok || !isPublicModelID(id) {
		return "", false
	}
	return id, true
}

func sanitizeModelsTopLevelValue(key string, value any) (any, bool) {
	switch key {
	case "object":
		return value, valueIsStringEnum(value, "list")
	case "data":
		return value, true
	case "tier2":
		return sanitizeTier2Metadata(value)
	case "provider_count", "total_slots":
		return value, valueIsJSONNumber(value)
	default:
		return nil, false
	}
}

func sanitizeModelEntryValue(key string, value any) (any, bool) {
	switch key {
	case "id":
		return value, valueIsPublicModelID(value)
	case "object":
		return value, valueIsStringEnum(value, "model")
	case "owned_by":
		if valueIsStringEnum(value, "malibu", "macprovider") {
			return "malibu", true
		}
		return value, false
	case "objective":
		return value, valueIsStringEnum(value, "fast", "balanced", "accurate")
	case "created", "provider_count", "context_length", "max_context_tokens", "max_output_tokens", "total_slots":
		return value, valueIsJSONNumber(value)
	case "hash_verified":
		return sanitizeHashVerified(value)
	case "hash_verification":
		return sanitizeHashVerification(value)
	case "degraded", "available":
		return value, valueIsBool(value)
	case "capabilities":
		return sanitizeModelCapabilities(value)
	case "aliases":
		raw, ok := value.([]any)
		if !ok || len(raw) > 64 {
			return nil, false
		}
		clean := make([]any, 0, len(raw))
		seen := map[string]bool{}
		for _, item := range raw {
			alias, ok := item.(string)
			if !ok || !isPublicModelID(alias) || strings.HasPrefix(strings.ToLower(alias), "pool/") {
				continue
			}
			key := strings.ToLower(alias)
			if !seen[key] {
				clean = append(clean, alias)
				seen[key] = true
			}
		}
		return clean, true
	case "supported_parameters":
		return sanitizeSupportedParameters(value)
	case "verification_tier":
		return value, valueIsStringEnum(value, "verified", "custom")
	default:
		return nil, false
	}
}

// sanitizeModelCapabilities re-emits the coordinator's closed per-model
// capability object (SPEC-006 §21, #2107 D6) with every member type-checked.
func sanitizeModelCapabilities(value any) (any, bool) {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	out := map[string]any{}
	for _, key := range []string{"tools", "reasoning", "response_format", "vision"} {
		v, ok := raw[key].(bool)
		if !ok {
			return nil, false
		}
		out[key] = v
	}
	if !valueIsJSONNumber(raw["context_length"]) {
		return nil, false
	}
	out["context_length"] = raw["context_length"]
	if valueIsJSONNumber(raw["max_context_tokens"]) {
		out["max_context_tokens"] = raw["max_context_tokens"]
	}
	if valueIsJSONNumber(raw["max_output_tokens"]) {
		out["max_output_tokens"] = raw["max_output_tokens"]
	}
	modes, ok := raw["tool_choice"].([]any)
	if !ok || len(modes) > 4 {
		return nil, false
	}
	for _, mode := range modes {
		if !valueIsStringEnum(mode, "auto", "none", "required", "named") {
			return nil, false
		}
	}
	out["tool_choice"] = modes
	if ehbpCap, ok := raw["ehbp"].(bool); ok && ehbpCap {
		out["ehbp"] = true
	}
	// ehbp_required is gateway-owned and intentionally excluded here so an
	// upstream coordinator response cannot spoof it.
	if customTools, ok := raw["custom_tools"].(bool); ok && customTools {
		out["custom_tools"] = true
	}
	if rField, ok := raw["reasoning_field"].(string); ok {
		if trimmed := strings.TrimSpace(rField); trimmed != "" && config.ValidReasoningFieldValue(trimmed) {
			out["reasoning_field"] = trimmed
		}
	}
	if efforts, ok := sanitizeReasoningEfforts(raw["supported_reasoning_efforts"]); ok {
		out["supported_reasoning_efforts"] = efforts
	}
	return out, true
}

func sanitizeReasoningEfforts(value any) ([]string, bool) {
	items, ok := value.([]any)
	if !ok || len(items) == 0 || len(items) > 16 {
		return nil, false
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || !config.ValidReasoningEffortValue(s) {
			return nil, false
		}
		norm := strings.ToLower(strings.TrimSpace(s))
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

var supportedParameterNames = map[string]bool{
	"max_tokens": true, "temperature": true, "top_p": true, "stop": true, "seed": true,
	"frequency_penalty": true, "presence_penalty": true, "tools": true, "tool_choice": true,
	"parallel_tool_calls": true, "reasoning_effort": true, "response_format": true,
}

func sanitizeSupportedParameters(value any) (any, bool) {
	raw, ok := value.([]any)
	if !ok || len(raw) > len(supportedParameterNames) {
		return nil, false
	}
	for _, item := range raw {
		name, ok := item.(string)
		if !ok || !supportedParameterNames[name] {
			return nil, false
		}
	}
	return raw, true
}

// sanitizePoolModelObject re-emits the SPEC-006-R018 closed
// macprovider_pool_model object only for the requested pool view, with every
// member type-checked; anything else is dropped.
func sanitizePoolModelObject(value any, poolID string) (any, bool) {
	raw, ok := value.(map[string]any)
	if !ok || poolID == "" || raw["pool_id"] != poolID || len(raw) != 12 {
		return nil, false
	}
	for _, key := range []string{"pool_id", "pool_model_id", "artifact_hash_algorithm", "artifact_hash", "manifest_core_digest"} {
		if v, ok := raw[key].(string); !ok || v == "" {
			return nil, false
		}
	}
	if raw["disclosure_class"] != poolModelDisclosureClass || raw["price_source"] != "pool_creator_signed" ||
		raw["disclosure_text"] != "Pool-attested, not network-verified" ||
		!isLowerHex64Header(raw["artifact_hash"].(string)) || !isLowerHex64Header(raw["manifest_core_digest"].(string)) ||
		!valueIsJSONNumber(raw["max_context_tokens"]) || !valueIsJSONNumber(raw["manifest_version"]) {
		return nil, false
	}
	poolModelID := raw["pool_model_id"].(string)
	poolModelMatch := poolModelIDRe.FindStringSubmatch(poolModelID)
	if poolModelMatch == nil || poolModelMatch[1] != poolID {
		return nil, false
	}
	sources, ok := raw["runtime_sources"].([]any)
	if !ok || len(sources) == 0 {
		return nil, false
	}
	for _, source := range sources {
		if class, ok := source.(string); !ok || buyerVisibleEngineHeader(class) == "" {
			return nil, false
		}
	}
	price, ok := raw["price"].(map[string]any)
	if !ok || len(price) != 4 {
		return nil, false
	}
	for _, key := range []string{"prompt_rate_per_mtok", "prompt_cache_hit_rate_per_mtok", "completion_rate_per_mtok", "global_multiplier_ppm"} {
		if !valueIsJSONNumber(price[key]) {
			return nil, false
		}
	}
	return raw, true
}

func sanitizeHashVerified(value any) (any, bool) {
	if valueIsBool(value) {
		return value, true
	}
	if s, ok := value.(string); ok && s == "uncatalogued" {
		return value, true
	}
	return nil, false
}

func sanitizeHashVerification(value any) (any, bool) {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	clean := map[string]any{}
	for key, child := range raw {
		switch key {
		case "status":
			if valueIsStringEnum(child, "all_uncatalogued", "catalog_unavailable", "mismatch", "all_verified", "partial") {
				clean[key] = child
			}
		case "verified_provider_count", "uncatalogued_provider_count", "mismatch_provider_count", "invalid_provider_count":
			if valueIsJSONNumber(child) {
				clean[key] = child
			}
		case "catalogued":
			if valueIsBool(child) {
				clean[key] = child
			}
		}
	}
	return clean, len(clean) > 0
}

func sanitizeTier2Metadata(value any) (any, bool) {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	clean := map[string]any{}
	for key, child := range raw {
		switch key {
		case "phase":
			if valueIsTier2Phase(child) {
				clean[key] = child
			}
		case "model_hash":
			if modelHash, ok := sanitizeMapFields(child, map[string]func(any) bool{
				"active":                      valueIsBool,
				"state":                       func(v any) bool { return valueIsStringEnum(v, "none", "required", "all", "partial") },
				"verified_count":              valueIsJSONNumber,
				"uncatalogued_count":          valueIsJSONNumber,
				"require_verified":            valueIsBool,
				"catalog_available":           valueIsBool,
				"catalog_load_failed":         valueIsBool,
				"verified_provider_count":     valueIsJSONNumber,
				"uncatalogued_provider_count": valueIsJSONNumber,
			}); ok {
				clean[key] = modelHash
			}
		case "encrypted_leg":
			if encryptedLeg, ok := sanitizeMapFields(child, map[string]func(any) bool{
				"state":                      func(v any) bool { return valueIsStringEnum(v, "none", "all", "partial") },
				"encrypted_provider_count":   valueIsJSONNumber,
				"unencrypted_provider_count": valueIsJSONNumber,
				"mixed":                      valueIsBool,
				"scope":                      func(v any) bool { return valueIsStringEnum(v, "coordinator_to_provider_only") },
			}); ok {
				clean[key] = encryptedLeg
			}
		case "attestation":
			if attestation, ok := sanitizeMapFields(child, map[string]func(any) bool{
				"state":                      func(v any) bool { return valueIsStringEnum(v, "none", "all", "partial", "unsupported") },
				"attested_provider_count":    valueIsJSONNumber,
				"unsupported_provider_count": valueIsJSONNumber,
				"mixed":                      valueIsBool,
			}); ok {
				clean[key] = attestation
			}
		case "behavioral_safety":
			if behavioralSafety, ok := sanitizeMapFields(child, map[string]func(any) bool{
				"state":                func(v any) bool { return valueIsStringEnum(v, "none", "partial", "enforced") },
				"size_cap":             valueIsBool,
				"encoding_validation":  valueIsBool,
				"ttft_anomaly_logging": valueIsBool,
			}); ok {
				clean[key] = behavioralSafety
			}
		}
	}
	return clean, len(clean) > 0
}

func sanitizeMapFields(value any, validators map[string]func(any) bool) (map[string]any, bool) {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	clean := map[string]any{}
	for key, child := range raw {
		if valid, ok := validators[key]; ok && valid(child) {
			clean[key] = child
		}
	}
	return clean, len(clean) > 0
}

func sanitizeMemberReferences(value any, modelIDs map[string]struct{}) (any, bool) {
	raw, ok := value.([]any)
	if !ok {
		return nil, false
	}
	clean := make([]any, 0, len(raw))
	for _, item := range raw {
		member, ok := item.(string)
		if !ok || !isPublicModelID(member) {
			continue
		}
		if _, ok := modelIDs[member]; ok {
			clean = append(clean, member)
		}
	}
	return clean, len(clean) > 0
}

func valueIsStringEnum(value any, allowed ...string) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	for _, candidate := range allowed {
		if s == candidate {
			return true
		}
	}
	return false
}

func valueIsPublicModelID(value any) bool {
	s, ok := value.(string)
	return ok && isPublicModelID(s)
}

func isPublicModelID(s string) bool {
	if s == "" || len(s) > 512 || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == '/' || r == ':' || r == '@' || r == '+':
		default:
			return false
		}
	}
	return true
}

func valueIsTier2Phase(value any) bool {
	switch v := value.(type) {
	case string:
		return v == "mixed"
	case float64:
		return v == 0 || v == 1 || v == 2 || v == 3
	case json.Number:
		i, err := v.Int64()
		return err == nil && i >= 0 && i <= 3
	case int:
		return v >= 0 && v <= 3
	case int64:
		return v >= 0 && v <= 3
	case uint64:
		return v <= 3
	default:
		return false
	}
}

func valueIsBool(value any) bool {
	_, ok := value.(bool)
	return ok
}

func valueIsJSONNumber(value any) bool {
	switch value.(type) {
	case float64, json.Number, int, int64, uint64:
		return true
	default:
		return false
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	// HEAD returns the same status/headers as GET with no body (Go's server
	// discards the body for HEAD), so probes using curl -I / k8s / UptimeRobot
	// are not rejected with 405.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.dbHealthy(r.Context()) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "version": s.version, "buyer_hold": s.buyerHoldActive()})
		return
	}
	resp := map[string]any{"status": "ok", "version": s.version, "buyer_hold": s.buyerHoldActive()}
	if s.routerBackend != nil {
		st := s.RouterBackendStatus()
		if st.SnapshotVersion > 0 || st.DiscoveredCount > 0 {
			resp["router_snapshot"] = map[string]any{
				"version":          st.SnapshotVersion,
				"sha256":           st.SnapshotSHA256,
				"models_count":     st.ModelsCount,
				"discovered_count": st.DiscoveredCount,
			}
		}
	}
	if rp := s.policy(); rp != nil && (rp.Version > 0 || s.cfg.RuntimePolicy.Enabled) {
		resp["policy_version"] = rp.Version
		if rp.SHA256 != "" {
			resp["policy_sha256"] = rp.SHA256
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	// Each read scans the caller's demand rows for the window, so reads are
	// capped per account. The Malibu app reads every 30 s and after a request.
	if decision := s.usageReadLimits.allowPerMinute(validation.AccountID, usageReadsPerMinute, s.now()); !decision.Admitted {
		setConcurrencyRateLimitHeaders(w, decision.Limit, decision.Remaining, decision.RetryAfterSeconds, s.now())
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "usage_rate_limited", "Usage read rate limit exceeded")
		return
	}
	now := s.now().UTC()
	usageWindow, since, ok := usageWindowStartWithRetention(r.URL.Query().Get("window"), now, s.demandRetentionWindow())
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_window", "window must be today, 7d, or 30d")
		return
	}
	window := now.Format("2006-01-02")
	// M2-4 / PERF-4: /v1/usage is a GET-only handler — read through
	// the separate read-only handle so a hot explorer query can't
	// stall a buyer-facing usage lookup.
	used, reserved, err := s.readStore().DailyUsage(r.Context(), validation.AccountID, window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "usage_load_failed", "Could not load usage")
		return
	}
	keys, err := s.readStore().ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "keys_load_failed", "Could not load API keys")
		return
	}
	// The buyer's own demand rows: per model over the window and the newest
	// requests, failures included. Relay-blind and privacy-class requests
	// write no demand row, so they are absent here too. The breakdown is
	// telemetry: a slow or failed read leaves it empty and keeps the quota.
	demandCtx, cancelDemand := context.WithTimeout(r.Context(), usageDemandReadTimeout)
	buyerHash := demandBuyerHash(s.cfg.Auth.KeyHashSecret, validation.AccountID)
	models, recent, err := s.readStore().BuyerDemandUsage(demandCtx, buyerHash, since, now.Add(-s.demandRetentionWindow()), usageRecentRequestsLimit)
	cancelDemand()
	if err != nil {
		slog.Warn("gateway usage demand read failed", "error", err)
		models, recent = nil, nil
	}
	tsCtx, cancelTS := context.WithTimeout(r.Context(), usageDemandReadTimeout)
	timeseries, tsErr := s.readStore().BuyerDemandTimeseries(tsCtx, buyerHash, since, now, usageWindow == "today")
	cancelTS()
	if tsErr != nil {
		slog.Warn("gateway usage timeseries read failed", "error", tsErr)
		timeseries = nil
	}
	// The limit chat admission enforces for this account, wholesale included.
	limit, billingClass, err := s.resolveQuotaAndBillingClass(r.Context(), validation.AccountID, validation.QuotaClass)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "usage_load_failed", "Could not load account quota class")
		return
	}
	remaining := limit - used - reserved
	if remaining < 0 {
		remaining = 0
	}
	reset := resetUnix(window)
	setRateLimitHeaders(w, limit, remaining, reset)
	tier, _ := s.readStore().GetCapacityTier(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":    validation.AccountID,
		"billing_class": billingClass,
		"window":        usageWindow,
		"window_start":  since.Format(time.RFC3339),
		"quota": map[string]any{
			"window_date": window, "daily_tokens_used": used, "daily_tokens_reserved": reserved,
			"daily_tokens_remaining": remaining, "daily_tokens_limit": limit,
			"resets_at":               time.Unix(reset, 0).UTC().Format(time.RFC3339),
			"concurrency_limit":       s.concurrencyLimitForAccount(validation.AccountID),
			"request_rate_per_second": s.chatStartRateForAccount(validation.AccountID),
		},
		"settlement_disclosure": makeVerifiedModelSettlementDisclosure(s.cfg.Features.ResponsesAPIEnabled, s.cfg.Features.AnthropicMessagesEnabled),
		"capacity":              map[string]any{"tier": tier.Tier},
		"keys":                  usageKeysJSON(keys),
		"models":                usageModelsJSON(models),
		"recent_requests":       usageRecentJSON(recent),
		"timeseries":            usageTimeseriesJSON(timeseries),
		"rating":                nil,
	})
}

const (
	// usageRecentRequestsLimit is how many of the buyer's newest requests
	// /v1/usage lists.
	usageRecentRequestsLimit = 20
	// usageReadsPerMinute caps /v1/usage reads per account.
	usageReadsPerMinute = 30
	// usageDemandReadTimeout bounds the per-model and recent-request read.
	usageDemandReadTimeout = 2 * time.Second
)

// usageWindowStart maps the /v1/usage `window` to its start: the UTC day for
// today (the default), else 7 or 30 days back, never earlier than the demand
// rows the gateway keeps.
func usageWindowStart(raw string, now time.Time) (string, time.Time, bool) {
	return usageWindowStartWithRetention(raw, now, demandTelemetryRetention)
}

func usageWindowStartWithRetention(raw string, now time.Time, retention time.Duration) (string, time.Time, bool) {
	var window string
	var since time.Time
	switch strings.TrimSpace(raw) {
	case "", "today":
		window = "today"
		since = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	case "7d":
		window, since = "7d", now.Add(-7*24*time.Hour)
	case "30d":
		window, since = "30d", now.Add(-30*24*time.Hour)
	default:
		return "", time.Time{}, false
	}
	if kept := now.Add(-retention); since.Before(kept) {
		since = kept
	}
	return window, since, true
}

// usageKeysJSON gives the caller's keys in the SPEC-006 §5.5 shape. `prefix`
// is the key's visible first characters, the same `key_prefix` key creation
// returns; the key itself and its hash are never sent.
func usageKeysJSON(keys []storage.APIKeySummary) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		key := map[string]any{
			"key_id":     k.KeyID,
			"prefix":     k.KeyHashPrefix,
			"status":     k.Status,
			"created_at": k.CreatedAt.UTC().Format(time.RFC3339),
		}
		if k.Label != "" {
			// SPEC-006-R040: the client a device key was issued to.
			key["label"] = k.Label
		}
		if !k.RevokedAt.IsZero() {
			key["revoked_at"] = k.RevokedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, key)
	}
	return out
}

func usageModelsJSON(models []storage.BuyerModelUsage) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"model":                m.Model,
			"requests":             m.Requests,
			"failed_requests":      m.FailedRequests,
			"prompt_tokens":        m.PromptTokens,
			"cached_prompt_tokens": m.CachedPromptTokens,
			"completion_tokens":    m.CompletionTokens,
			"total_tokens":         m.PromptTokens + m.CompletionTokens,
		})
	}
	return out
}

func usageRecentJSON(recent []storage.BuyerRecentRequest) []map[string]any {
	out := make([]map[string]any, 0, len(recent))
	for _, r := range recent {
		out = append(out, map[string]any{
			"created_at":           r.CreatedAt.UTC().Format(time.RFC3339),
			"model":                r.Model,
			"stream":               r.Stream,
			"prompt_tokens":        r.PromptTokens,
			"cached_prompt_tokens": r.CachedPromptTokens,
			"completion_tokens":    r.CompletionTokens,
			"result":               r.TerminalResult,
			"failure_reason":       r.FailureReason,
			"total_latency_ms":     r.TotalLatencyMs,
		})
	}
	return out
}

func usageTimeseriesJSON(buckets []storage.BuyerUsageBucket) []map[string]any {
	out := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, map[string]any{
			"bucket_start":         b.BucketStart.UTC().Format(time.RFC3339),
			"requests":             b.Requests,
			"failed_requests":      b.FailedRequests,
			"prompt_tokens":        b.PromptTokens,
			"cached_prompt_tokens": b.CachedPromptTokens,
			"completion_tokens":    b.CompletionTokens,
			"total_tokens":         b.PromptTokens + b.CompletionTokens,
			"models":               usageModelsJSON(b.Models),
		})
	}
	return out
}

func (s *Server) handleStickyDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	authn, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	accountID := authn.AccountID
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(s.cfg.Coordinator.OperatorURL, "/")+"/internal/sticky?account_id="+url.QueryEscape(accountID), nil)
	if err != nil {
		writeServiceUnavailable(w, r, writeError)
		return
	}
	// SPEC-006 v0.X R-G3: gateway forwards the buyer-visible request id
	// on every forwarded buyer-facing coordinator call. /v1/sticky is
	// request-scoped audit-diagnostic surface, not a usage-event path,
	// so the join target here is gateway audit_events.request_id ↔
	// coordinator audit_events / request_log diagnostics — NOT the
	// gateway usage_events join used by /v1/chat/completions.
	upReq.Header.Set("X-Request-ID", requestID(r))
	// M3-2 / SECU-4 post-cutover: /internal/sticky uses the
	// service-token-only upstream bearer.
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeServiceUnavailable(w, r, writeError)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		writeError(w, http.StatusBadGateway, "api_error", "sticky_error", "Could not read or clear sticky routing")
		return
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "sticky_error", "Could not read or clear sticky routing")
		return
	}
	writeJSON(w, resp.StatusCode, body)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	resp, err := s.statusFromPoolz(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, statusResponse{
			Status: "down", Degraded: false,
			Coordinator: coordinatorStatus{Status: "down", CheckedAt: s.now().Format(time.RFC3339)},
			Auth:        s.statusAuthSummary(),
		})
		return
	}
	resp.Auth = s.statusAuthSummary()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) statusAuthSummary() *statusAuth {
	return &statusAuth{
		GitHub: s.cfg.Auth.GitHubOAuthEnabled,
		Google: s.cfg.Auth.GoogleOAuthEnabled,
	}
}

func (s *Server) handleFeedback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !validFeedbackSource(r.Header.Get("X-Feedback-Source")) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_feedback_source", "feedback source is required")
		return
	}
	ip := s.clientIP(r)
	now := s.now()
	limits := s.policy().Limits
	var req struct {
		Rating    int    `json:"rating"`
		Comment   string `json:"comment"`
		RequestID string `json:"request_id"`
		Scope     string `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limits.MaxFeedbackBodyBytes)).Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, limits.MaxFeedbackBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_feedback", "Invalid feedback")
		return
	}
	if req.Rating < 1 || req.Rating > 4 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_rating", "rating must be 1 through 4")
		return
	}
	if len([]byte(req.Comment)) > limits.MaxFeedbackCommentBytes {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "comment_too_long", "comment too long")
		return
	}
	if req.RequestID != "" && !safeID(req.RequestID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_id", "request_id is invalid")
		return
	}
	if req.Scope == "" {
		if req.RequestID != "" {
			req.Scope = "request"
		} else {
			req.Scope = "account"
		}
	}
	if !validFeedbackScope(req.Scope) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_feedback_scope", "scope is invalid")
		return
	}
	accountID := ""
	if req.Scope == "playground" {
		if s.demoPaused() {
			writeError(w, http.StatusServiceUnavailable, "server_error", "demo_paused", "Demo is temporarily paused")
			return
		}
		token := r.Header.Get("X-Demo-Token")
		cookieVal, cookiePresent := demoCookieValue(r)
		payload, err := s.demoMgr.ValidateWithCookie(token, cookieVal, cookiePresent, s.clientIP(r), s.now())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_demo_token", "Invalid demo token")
			return
		}
		accountID = "demo:" + payload.IP
		ip = payload.IP
	} else {
		validation, ok := s.requireBearer(w, r)
		if !ok {
			return
		}
		accountID = validation.AccountID
	}
	if err := s.store.ReservePublicIssuance(r.Context(), storage.PublicIssuanceReservation{
		Surface: "feedback", ClientIP: ip, WindowStart: now.Add(-time.Hour), Limit: limits.FeedbackRequestsPerIPPerHour, CreatedAt: now,
	}); err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "feedback_rate_limited", "Feedback rate limit exceeded")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "feedback_limit_check_failed", "Could not check feedback limit")
		return
	}
	event := storage.FeedbackEvent{
		EventID: mustID("fb"), RequestID: req.RequestID, AccountID: accountID, Scope: req.Scope,
		Rating: req.Rating, Comment: req.Comment, CreatedAt: now,
	}
	if err := s.store.InsertFeedbackEvent(r.Context(), event); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "feedback_store_failed", "Could not store feedback")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "feedback_id": event.EventID, "received_at": now.Format(time.RFC3339)})
}

type statusAuth struct {
	GitHub bool `json:"github"`
	Google bool `json:"google"`
}

type statusResponse struct {
	Status      string            `json:"status"`
	Degraded    bool              `json:"degraded"`
	Coordinator coordinatorStatus `json:"coordinator"`
	Pool        statusPool        `json:"pool"`
	Models      []statusModel     `json:"models"`
	Auth        *statusAuth       `json:"auth,omitempty"`
	// ServingMaxContextTokens maps a model id to the largest context a
	// serving provider grants (#1570): ready or busy, serving-eligible, full
	// or not. The OpenRouter document advertises it. Not serialized.
	ServingMaxContextTokens map[string]int      `json:"-"`
	ServingToolChoiceModes  map[string][]string `json:"-"`
}

type coordinatorStatus struct {
	Status    string `json:"status"`
	CheckedAt string `json:"checked_at"`
}

type statusPool struct {
	TotalProviders int `json:"total_providers"`
	Ready          int `json:"ready"`
	Busy           int `json:"busy"`
	Degraded       int `json:"degraded"`
	Draining       int `json:"draining"`
	Unavailable    int `json:"unavailable"`
}

type statusModel struct {
	ID                 string `json:"id"`
	ProviderCount      int    `json:"provider_count"`
	ReadyProviderCount int    `json:"ready_provider_count"`
	TotalSlots         int    `json:"total_slots"`
	SlotsFree          int    `json:"slots_free"`
	ReadySlotsTotal    int    `json:"-"`
	ReadySlotsFree     int    `json:"-"`
	MaxContextTokens   int    `json:"max_context_tokens"`
	Degraded           bool   `json:"degraded"`
	Available          bool   `json:"available"`
	Availability       string `json:"availability"`
	// SPEC-002 v1.3.5 §7.4 R-7.4.1 / SPEC-010 v1.5 R-3.3.3 — per
	// SPEC-006 v0.8.1 §5.6 anonymization, the buyer-facing
	// /v1/status surfaces supported_models as a per-model UNION
	// across providers serving this model_id whose
	// PublishesSupportedModels == true (NOT per-provider entries,
	// which would leak provider count fingerprints). The field is
	// OMITTED when the union is empty.
	SupportedModels []string `json:"supported_models,omitempty"`
	ToolChoiceModes []string `json:"tool_choice_modes,omitempty"`
}

// authStateBearerlessDuplicate is the wire value the coordinator emits for
// SPEC-003 v0.8.3 FR-C9.4 bearer-less duplicate sessions on /poolz. The
// authoritative const lives at coordinator/internal/pool/provider.go
// `AuthBearerlessDuplicate`; the gateway cannot import that package, so the
// value is mirrored here as a string literal. SPEC-002 v1.4.1 is the
// normative contract — if these ever drift, fix SPEC-002 first.
const authStateBearerlessDuplicate = "bearerless_duplicate"

// Non-routable auth_state values mirrored from pool.Provider.RoutingEligible().
// Used when /poolz rows omit routing_eligible (pre-upgrade coordinators).
const (
	authStateSelfMinted = "self_minted"
	authStateMintFailed = "mint_failed"
)

type toolSelectionCapability struct {
	ModelID    string   `json:"model_id"`
	Runtime    string   `json:"runtime"`
	Modes      []string `json:"modes"`
	Validation string   `json:"validation"`
}

type poolzProviderRow struct {
	RuntimeSource             string                    `json:"runtime_source,omitempty"`
	ToolSelectionCapabilities []toolSelectionCapability `json:"tool_selection_capabilities,omitempty"`
	ProviderID                string                    `json:"provider_id"`
	AssignedID                string                    `json:"assigned_id"`
	EndpointURL               string                    `json:"endpoint_url"`
	Hostname                  string                    `json:"hostname"`
	ModelID                   string                    `json:"model_id"`
	State                     string                    `json:"state"`
	SlotsFree                 int                       `json:"slots_free"`
	SlotsTotal                int                       `json:"slots_total"`
	MaxContextTokens          int                       `json:"max_context_tokens"`
	MemoryBytes               int64                     `json:"memory_bytes"`
	CPUCount                  int                       `json:"cpu_count"`
	OperatorIdentity          string                    `json:"operator_identity"`
	SupportedModels           []string                  `json:"supported_models,omitempty"`
	PublishesSupportedModels  bool                      `json:"publishes_supported_models,omitempty"`
	// routing_eligible is coordinator-computed from pool.Provider.RoutingEligible().
	// Omitted on legacy coordinators — gateway falls back to auth_state exclusion.
	RoutingEligible *bool `json:"routing_eligible,omitempty"`
	// serving_eligible is routing_eligible apart from the free-slot term
	// (#1570). Omitted on older coordinators.
	ServingEligible *bool `json:"serving_eligible,omitempty"`
	// in_service is pool.Provider.InService under the public gates: routable,
	// or busy on every slot or under a capacity hold (#2371). Status counts
	// read it; older coordinators omit it.
	InService *bool  `json:"in_service,omitempty"`
	AuthState string `json:"auth_state,omitempty"`
	// ServedModel is set on each row of a multi-model provider session (a
	// warm set of more than one member), one row per (provider, model)
	// entry (SPEC-002-R011). Older coordinators and single-model providers,
	// including a warm set of exactly one member, omit it.
	ServedModel string `json:"served_model,omitempty"`
}

type poolzResponse struct {
	Pool    []poolzProviderRow `json:"pool"`
	Summary struct {
		TotalProviders int `json:"total_providers"`
		Ready          int `json:"ready"`
		// InService is omitted by coordinators older than #2371.
		InService  *int `json:"in_service,omitempty"`
		TotalSlots int  `json:"total_slots"`
		FreeSlots  int  `json:"free_slots"`
	} `json:"summary"`
}

func (s *Server) statusFromPoolz(ctx context.Context) (statusResponse, error) {
	if body, ok, err := s.poolzFromCache(); ok {
		return body, err
	}
	// One shared fetch at a time, detached from any one caller (it carries
	// no caller's cancellation or values): a caller that leaves stops
	// waiting but does not abort the fetch, so every fetch ends as a cached
	// answer or a recorded failure.
	s.mu.Lock()
	flight := s.poolzFlight
	if flight == nil {
		flight = &poolzFlight{done: make(chan struct{})}
		s.poolzFlight = flight
		go s.runPoolzFlight(context.Background(), flight)
	}
	s.mu.Unlock()
	// With a last good answer on hand, do not wait for the refresh.
	if body, ok := s.poolzStaleBody(); ok {
		return body, nil
	}
	select {
	case <-flight.done:
		if flight.stale {
			s.poolzStaleServed.Add(1)
		}
		return flight.body, flight.err
	case <-ctx.Done():
		return statusResponse{}, ctx.Err()
	}
}

type poolzFlight struct {
	done chan struct{}
	body statusResponse
	err  error
	// stale marks body as the last good answer standing in for a failure.
	stale bool
}

func (s *Server) runPoolzFlight(base context.Context, flight *poolzFlight) {
	timeout := poolzFetchTimeout
	if s.poolzFetchTimeout > 0 {
		timeout = s.poolzFetchTimeout
	}
	fetchCtx, cancel := context.WithTimeout(base, timeout)
	out, err := s.fetchPoolzRecovered(fetchCtx)
	cancel()
	s.mu.Lock()
	now := s.now()
	defer func() {
		s.poolzFlight = nil
		s.mu.Unlock()
		close(flight.done)
	}()
	if err == nil {
		s.poolz = statusCache{checkedAt: now, body: out}
		flight.body = out
		return
	}
	s.poolzFetchErrors.Add(1)
	var statusErr *poolzStatusError
	definitive := errors.As(err, &statusErr) && (statusErr.code == http.StatusUnauthorized || statusErr.code == http.StatusForbidden)
	age := now.Sub(s.poolz.checkedAt)
	if !definitive && !s.poolz.checkedAt.IsZero() && age >= 0 && age < poolzStaleServeWindow {
		s.poolz.failedAt = now
		s.poolz.failErr = err
		flight.stale = true
		slog.Warn("coordinator /poolz fetch failed; serving last good answer", "error", err, "age", age.Round(time.Second).String())
		flight.body = s.poolz.body
		return
	}
	// No good answer young enough (or the coordinator refused the operator
	// key): fail closed and drop what is cached.
	s.poolz = statusCache{failedAt: now, failErr: err}
	flight.err = err
}

// fetchPoolzRecovered runs fetchPoolz outside any request's panic recovery,
// so it turns a panic into a fetch error instead of crashing the process.
func (s *Server) fetchPoolzRecovered(ctx context.Context) (out statusResponse, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("coordinator /poolz fetch panicked", "panic", fmt.Sprint(r))
			out, err = statusResponse{}, fmt.Errorf("poolz fetch panicked: %v", r)
		}
	}()
	return s.fetchPoolz(ctx)
}

// poolzStatusError is a non-2xx /poolz answer.
type poolzStatusError struct{ code int }

func (e *poolzStatusError) Error() string { return fmt.Sprintf("poolz status %d", e.code) }

// poolzFromCache answers from the cache when it may: a fresh answer, or,
// within the failure backoff, the last good answer (or the last error when
// there is none young enough). ok=false means the caller should fetch.
func (s *Server) poolzFromCache() (statusResponse, bool, error) {
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.poolz
	age := now.Sub(c.checkedAt)
	haveGood := !c.checkedAt.IsZero() && age >= 0
	if haveGood && age < poolzFreshTTL {
		return c.body, true, nil
	}
	if sinceFail := now.Sub(c.failedAt); !c.failedAt.IsZero() && sinceFail >= 0 && sinceFail < poolzFailureBackoff {
		if haveGood && age < poolzStaleServeWindow {
			s.poolzStaleServed.Add(1)
			return c.body, true, nil
		}
		return statusResponse{}, true, c.failErr
	}
	return statusResponse{}, false, nil
}

// poolzStaleBody returns the last good answer while it is younger than the
// stale window. A refresh is running when this is called.
func (s *Server) poolzStaleBody() (statusResponse, bool) {
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	age := now.Sub(s.poolz.checkedAt)
	if s.poolz.checkedAt.IsZero() || age < 0 || age >= poolzStaleServeWindow {
		return statusResponse{}, false
	}
	if age >= poolzFreshTTL {
		s.poolzStaleServed.Add(1)
	}
	return s.poolz.body, true
}

func (s *Server) fetchPoolz(ctx context.Context) (statusResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.cfg.Coordinator.OperatorURL, "/")+"/poolz", nil)
	if err != nil {
		return statusResponse{}, err
	}
	// /poolz is OPERATOR-ONLY on the coordinator (OperatorOnlyBearerMatches):
	// it rejects the service_token. Unlike the /internal/* upstream calls,
	// this poll must send OperatorKey directly, NOT UpstreamCoordinatorBearer()
	// (which prefers ServiceToken once the M3-2 cutover sets it). Validate
	// guarantees OperatorKey is non-empty.
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.OperatorKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return statusResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusResponse{}, &poolzStatusError{code: resp.StatusCode}
	}
	var poolz poolzResponse
	if err := json.NewDecoder(resp.Body).Decode(&poolz); err != nil {
		return statusResponse{}, err
	}
	return aggregateStatus(poolz, s.policy().Capacity.ReadyProviderDegradedThreshold, s.now()), nil
}

func (s *Server) coordinatorBuyerURL() string {
	return s.cfg.Coordinator.BuyerURL
}

func (s *Server) coordinatorOperatorURL() string {
	return s.cfg.Coordinator.OperatorURL
}

// flushStatusCache drops the cached /poolz answer and failure state. Tests
// use it to start from a cold cache.
func (s *Server) flushStatusCache() {
	s.mu.Lock()
	s.poolz = statusCache{}
	s.mu.Unlock()
}

func aggregateStatus(poolz poolzResponse, readyThreshold int, now time.Time) statusResponse {
	models := map[string]statusModel{}
	stats := map[string]poolzModelStats{}
	supportedSets := map[string]map[string]struct{}{}
	out := statusResponse{
		Status:      "up",
		Coordinator: coordinatorStatus{Status: "up", CheckedAt: now.Format(time.RFC3339)},
	}
	// servingProviders counts providers in service, including one that is
	// busy with every slot in flight (routing_eligible false, #2371).
	servingProviders := 0
	// faulted holds, per model, rows that are neither routable nor in service
	// because they are unavailable, draining or degraded. They never list a
	// model or count in an exposed field; they only let FR-B1's "fewer than
	// half in service" see the model's real provider total.
	faulted := map[string]poolzModelStats{}
	// entrySessions merges the rows of one multi-model provider session so
	// pool-level and serving counts see it once (SPEC-002-R011); per-model
	// counts stay per row. A row without served_model is its own session.
	entrySessions := map[[2]string]*poolzEntrySession{}
	for _, p := range poolz.Pool {
		inService := poolzProviderInService(p)
		var session *poolzEntrySession
		if p.ServedModel != "" {
			key := [2]string{p.ProviderID, p.AssignedID}
			if session = entrySessions[key]; session == nil {
				session = &poolzEntrySession{}
				entrySessions[key] = session
			}
		}
		if inService {
			if session != nil {
				session.inService = true
			} else {
				servingProviders++
			}
		}
		if poolzProviderServesContext(p) && p.ModelID != "" {
			if out.ServingToolChoiceModes == nil {
				out.ServingToolChoiceModes = map[string][]string{}
			}
			out.ServingToolChoiceModes[p.ModelID] = mergeToolChoiceModes(out.ServingToolChoiceModes[p.ModelID], p)
		}
		// #1570: the OpenRouter document's context comes from serving
		// providers, including one that is busy with no free slot (which
		// routing_eligible excludes).
		if poolzProviderServesContext(p) && p.ModelID != "" && p.MaxContextTokens > out.ServingMaxContextTokens[p.ModelID] {
			if out.ServingMaxContextTokens == nil {
				out.ServingMaxContextTokens = map[string]int{}
			}
			out.ServingMaxContextTokens[p.ModelID] = p.MaxContextTokens
		}
		// SPEC-003 v0.8.3 FR-C9.4 + pool.Provider.RoutingEligible() — sessions
		// admitted to /poolz for operator visibility but excluded from buyer
		// routing (self_minted, bearerless_duplicate, pending receipt rotation,
		// etc.) MUST NOT contribute to buyer-facing capacity counts. A
		// provider in service but full still counts (#2371).
		routable := poolzProviderCountsTowardBuyerCapacity(p)
		if !routable && !inService {
			if p.ModelID != "" && poolzProviderFaulted(p) {
				f := faulted[p.ModelID]
				f.TotalProviders++
				if p.State == "unavailable" || p.State == "draining" {
					f.UnavailableOrDraining++
				}
				faulted[p.ModelID] = f
			}
			continue
		}
		if session != nil {
			if !session.counted || poolzStateRank(p.State) > poolzStateRank(session.state) {
				session.state = p.State
			}
			session.counted = true
		} else {
			countPoolzState(&out.Pool, p.State)
		}
		if p.ModelID == "" {
			continue
		}
		m := models[p.ModelID]
		m.ID = p.ModelID
		m.ProviderCount++
		m.TotalSlots += p.SlotsTotal
		// Free slots and the ready capacity the OpenRouter document reads
		// come only from routable rows: a held provider's slots are not free.
		if routable {
			m.SlotsFree += p.SlotsFree
		}
		if p.State == "ready" && routable {
			m.ReadyProviderCount++
			m.ReadySlotsTotal += p.SlotsTotal
			m.ReadySlotsFree += p.SlotsFree
		}
		if p.MaxContextTokens > m.MaxContextTokens {
			m.MaxContextTokens = p.MaxContextTokens
		}
		models[p.ModelID] = m
		if p.PublishesSupportedModels && len(p.SupportedModels) > 0 {
			if supportedSets[p.ModelID] == nil {
				supportedSets[p.ModelID] = map[string]struct{}{}
			}
			for _, s := range p.SupportedModels {
				supportedSets[p.ModelID][s] = struct{}{}
			}
		}
		st := stats[p.ModelID]
		st.TotalProviders++
		if p.State == "ready" {
			st.Ready++
		}
		if inService {
			st.Serving++
		}
		if routable && (p.State == "ready" || p.State == "busy") {
			st.RoutableSlotsFree += p.SlotsFree
		}
		if p.State == "unavailable" || p.State == "draining" {
			st.UnavailableOrDraining++
		}
		stats[p.ModelID] = st
	}
	for _, session := range entrySessions {
		if session.inService {
			servingProviders++
		}
		if session.counted {
			countPoolzState(&out.Pool, session.state)
		}
	}
	// SPEC-002 v1.4.1 — the summary fallback only fires when the coordinator
	// omitted the detailed `pool` array entirely (e.g. a redacted/summary-only
	// response). It MUST NOT fire when `pool` rows ARE present but all have
	// been excluded by the non-routable aggregation gate above; otherwise the
	// coordinator's summary (which includes bearerless rows in
	// `total_providers`) would reintroduce excluded capacity on the buyer-
	// facing surface. The condition is on `len(poolz.Pool)`, not on
	// `out.Pool.TotalProviders`, so an all-bearerless pool collapses to no-
	// capacity instead of falling through to the summary.
	if len(poolz.Pool) == 0 && poolz.Summary.TotalProviders > 0 {
		out.Pool.TotalProviders = poolz.Summary.TotalProviders
		out.Pool.Ready = poolz.Summary.Ready
		if poolz.Summary.InService != nil && *poolz.Summary.InService > servingProviders {
			servingProviders = *poolz.Summary.InService
		}
		// The summary carries ready and in_service only: busy is the in-service
		// remainder and the rest is unavailable, so the five counters still sum
		// to total_providers (SPEC-006 §5.6).
		if busy := servingProviders - out.Pool.Ready; busy > 0 {
			out.Pool.Busy = busy
		}
		if rest := out.Pool.TotalProviders - out.Pool.Ready - out.Pool.Busy; rest > 0 {
			out.Pool.Unavailable = rest
		}
	}
	// SPEC-006 §5.6: idle and degraded are decided by serving providers, so
	// a pool whose providers are all busy serving is up, not idle or degraded.
	if out.Pool.Ready > servingProviders {
		servingProviders = out.Pool.Ready
	}
	if servingProviders == 0 {
		out.Status = "idle"
		out.Degraded = false
	} else if servingProviders < readyThreshold {
		out.Status = "degraded"
		out.Degraded = true
	}
	for modelID, set := range supportedSets {
		if len(set) == 0 {
			continue
		}
		m := models[modelID]
		m.SupportedModels = sortedKeys(set)
		models[modelID] = m
	}
	for _, model := range models {
		model.ToolChoiceModes = out.ServingToolChoiceModes[model.ID]
		st := stats[model.ID]
		if f, ok := faulted[model.ID]; ok {
			st.TotalProviders += f.TotalProviders
			st.UnavailableOrDraining += f.UnavailableOrDraining
			stats[model.ID] = st
		}
		model.Degraded = computeDegraded(stats[model.ID])
		model.Available, model.Availability = computeAvailability(stats[model.ID])
		out.Models = append(out.Models, model)
	}
	sort.Slice(out.Models, func(i, j int) bool { return out.Models[i].ID < out.Models[j].ID })
	return out
}

// poolzEntrySession is one multi-model provider session seen through its
// entry rows: it is in service when any row is, and counts in the pool with
// the best state of its counted rows.
type poolzEntrySession struct {
	counted, inService bool
	state              string
}

func poolzStateRank(state string) int {
	switch state {
	case "ready":
		return 4
	case "busy":
		return 3
	case "degraded":
		return 2
	case "draining":
		return 1
	default:
		return 0
	}
}

// countPoolzState adds one provider session in state to the pool counters.
func countPoolzState(pool *statusPool, state string) {
	pool.TotalProviders++
	switch state {
	case "ready":
		pool.Ready++
	case "busy":
		pool.Busy++
	case "degraded":
		pool.Degraded++
	case "draining":
		pool.Draining++
	default:
		pool.Unavailable++
	}
}

// poolzProviderFaulted reports a row excluded from buyer capacity because of
// its own state (unavailable, draining, degraded), not because its session
// failed credential trust; the latter never counts toward a model (FR-C9.4).
func poolzProviderFaulted(p poolzProviderRow) bool {
	switch p.AuthState {
	case authStateBearerlessDuplicate, authStateSelfMinted, authStateMintFailed:
		return false
	}
	return p.State == "unavailable" || p.State == "draining" || p.State == "degraded"
}

// poolzProviderInService reports a ready or busy row the coordinator marks
// in_service (#2371): routable, or full with every other gate passed. Older
// coordinators omit in_service; the row falls back to serving_eligible, then
// to the routing predicate.
func poolzProviderInService(p poolzProviderRow) bool {
	if p.State != "ready" && p.State != "busy" {
		return false
	}
	if p.InService != nil {
		return *p.InService
	}
	return poolzProviderServesContext(p)
}

// poolzProviderCountsTowardBuyerCapacity mirrors pool.Provider.RoutingEligible()
// for buyer-facing /v1/status aggregation.
// poolzProviderServesContext reports whether a /poolz row's context is
// servable: a ready or busy provider the coordinator marks serving-eligible
// (routing-eligible apart from free slots). Older coordinators omit
// serving_eligible, so the row falls back to the routing predicate.
func poolzProviderServesContext(p poolzProviderRow) bool {
	if p.State != "ready" && p.State != "busy" {
		return false
	}
	if p.ServingEligible != nil {
		return *p.ServingEligible
	}
	return poolzProviderCountsTowardBuyerCapacity(p)
}

func poolzProviderCountsTowardBuyerCapacity(p poolzProviderRow) bool {
	if p.RoutingEligible != nil {
		return *p.RoutingEligible
	}
	switch p.AuthState {
	case authStateBearerlessDuplicate, authStateSelfMinted, authStateMintFailed:
		return false
	default:
		return true
	}
}

type poolzModelStats struct {
	TotalProviders        int
	UnavailableOrDraining int
	Ready                 int
	Serving               int
	RoutableSlotsFree     int
}

func computeDegraded(modelStats poolzModelStats) bool {
	if modelStats.TotalProviders == 0 {
		return true
	}
	if modelStats.UnavailableOrDraining == modelStats.TotalProviders {
		return true
	}
	// SPEC-002 FR-B1: busy providers are serving, and zero free slots is
	// capacity (reported by availability), not degradation (#2371).
	return (2 * modelStats.Serving) < modelStats.TotalProviders
}

// computeAvailability (SPEC-006 §5.6): no provider in service is
// no_awake_provider; providers in service with no routable free slot is
// no_free_slots, so a model whose providers are all busy is not "warming up".
func computeAvailability(modelStats poolzModelStats) (bool, string) {
	if modelStats.Serving == 0 {
		return false, "no_awake_provider"
	}
	if modelStats.RoutableSlotsFree == 0 {
		return false, "no_free_slots"
	}
	return true, "available"
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func validFeedbackScope(scope string) bool {
	return scope == "request" || scope == "session" || scope == "account" || scope == "playground"
}

func validFeedbackSource(source string) bool {
	source = strings.TrimSpace(source)
	if source == "" || len(source) > 64 {
		return false
	}
	for _, r := range source {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func safeID(v string) bool {
	if len(v) > 128 {
		return false
	}
	for _, ch := range v {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

type requestIDKey struct{}

func requestID(r *http.Request) string {
	if v, ok := r.Context().Value(requestIDKey{}).(string); ok {
		return v
	}
	return newUUID()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// gatewayRetryableByCode mirrors coordinator/internal/buyer/server.go's
// spec018RetryableByCode (SPEC-006 §5.2). The coordinator and gateway are
// separate Go modules with no shared package, so this table is intentionally
// duplicated rather than imported — keep both in sync when a new buyer-
// visible transient/availability code is introduced on either service. A
// code absent from this table defaults to Go's zero value (false) via
// gatewayRetryable, which is the correct default for the gateway's many
// permanent/client codes (auth, validation, admin, oauth, quota-shape).
//
// Round-2 3-lane re-audit rule (H-R2/M-R2-2/M-R2-3): retryable, any
// Retry-After/reset header the same path sets, and the human message
// wording must all agree for every code — a positive Retry-After or
// "retry later"/"temporarily" wording means the code MUST be true.
// TestGatewayErrorCodeCompleteness enforces every code literal the error
// writers can emit is accounted for here or in gatewayPermanentCodes, so a
// future unclassified code fails a test instead of shipping a silent
// false-default contradiction (closes L-R2-2).
//
// The coordinator-owned codes below (no_provider_available through
// rate_limited) are included even though the gateway only ever reaches them
// via coordinatorErrorRetryable's fallback (openAIErrorRetryable already
// preserves the coordinator's own verdict when the forwarded body carries
// one) — that fallback only fires on a malformed/legacy body, and it must
// not silently reintroduce finding H2 by defaulting a transient code to
// false just because it took the fallback path.
var gatewayRetryableByCode = map[string]bool{
	// Layer 2 cross-model auto-routing transient/availability codes.
	"auto_no_available_offers": true, "auto_model_index_unavailable": true,
	"auto_routing_unavailable": true,
	// Gated keys: per-account concurrency limit.
	"gated_key_concurrency_limit": true,
	// SPEC-006-R046 iOS guest chat: transient guest-lane failures.
	"appattest_rate_limited": true, "appattest_failed": true, "app_free_failed": true, "app_free_busy": true,
	// Gated keys: tee-router's safety check briefly unavailable.
	"safety_check_unavailable": true,
	// malibu-core#18 attested upstream: no TEE route or evidence relay
	// briefly unavailable.
	"tee_route_unavailable": true, "upstream_evidence_unavailable": true,
	// SPEC-006-R040 device authorization: store briefly unavailable or at
	// its live-authorization cap.
	"device_auth_failed": true, "device_auth_busy": true, "device_code_attempts_exceeded": true,
	// Public GET /v1/speed: the Unlimited covered model is briefly unknown.
	"speed_unavailable": true,
	// Planned replication handover fence (SPEC-006 v0.9.166).
	"replication_fenced": true, "api_key_lookup_unavailable": true,
	// SPEC-056 seller API: store, vault or identity briefly unavailable, and
	// the per-minute probe and SIWE challenge budgets.
	"seller_auth_unavailable": true, "seller_auth_failed": true, "seller_probe_rate_limited": true,
	"seller_challenge_rate_limited": true, "seller_withdraw_rate_limited": true, "offers_list_failed": true,
	"seller_denylist_unavailable": true, "seller_denylist_failed": true, "seller_reports_failed": true, "seller_analytics_failed": true, "seller_analytics_busy": true, "reports_busy": true,
	"offer_create_failed": true, "offer_delete_failed": true, "offer_restore_failed": true,
	"health_log_failed": true, "vault_error": true, "offer_update_failed": true, "provider_probe_failed": true,
	"seller_ledger_unavailable": true, "seller_transfer_verifier_unavailable": true, "seller_payout_velocity_exceeded": true,
	// Transient availability/timeout — the buyer should retry (SPEC-006 §5.2).
	// The buyer host's media price copy returns after a cold start or a
	// coordinator blip, unlike the coordinator's config-state 503.
	"media_rate_card_unavailable": true,
	// SPEC-052-R006 key list and budget calls whose store or coordinator is
	// briefly unavailable.
	"key_budgets_unavailable": true,
	"api_keys_unavailable":    true,
	// Reseller provisioning transient availability and rate limits.
	"reseller_unavailable":        true,
	"reseller_mint_rate_limited":  true,
	"child_key_rate_limited":      true,
	"child_key_concurrency_limit": true,
	"suspend_failed":              true,
	// SPEC-006-R034 request inspector: coordinator briefly unavailable.
	"activity_unavailable": true,
	// SPEC-052-R007 balance alerts: coordinator briefly unavailable, or
	// the once-a-minute test send.
	"balance_alerts_unavailable": true,
	// Quota-refill email settings store unavailable (malibu-core#208).
	"notification_settings_unavailable": true,
	// Unlimited checkout could not read the account's sign-in.
	"plans_unavailable":          true,
	"stripe_unavailable":         true,
	"stripe_upstream_error":      true,
	"alert_test_rate_limited":    true,
	"no_provider_available":      true,
	"provider_error":             true,
	"provider_timeout":           true,
	"provider_disconnected":      true,
	"provider_failed":            true,
	"provisional_quota_exceeded": true,
	"preflight_rejected":         true,
	"idempotency_unavailable":    true,
	"rate_limited":               true,
	// Gateway-generated transient/availability codes (no coordinator-body
	// equivalent — the gateway itself constructs these envelopes).
	"service_unavailable":       true,
	"storage_unavailable":       true,
	"upstream_provider_error":   true,
	"invalid_provider_usage":    true,
	"invalid_provider_response": true,
	// rate_limit_exceeded-typed 429s that actually ship a backoff signal
	// (Retry-After via setConcurrencyRateLimitHeaders, or X-RateLimit-Reset
	// via setRateLimitHeaders) — H-R2. (signup_rate_limited was the one
	// rate_limit_exceeded code left true only because the round-3 revert
	// didn't name it; runbook item 20 reverted it to false alongside its
	// three siblings — see gatewayPermanentCodes.)
	"account_request_rate_exceeded":     true,
	"account_concurrency_exceeded":      true,
	"plan_slots_busy":                   true,
	"plan_slow_lane_paced":              true,
	"demo_concurrency_exceeded":         true,
	"wallet_session_rate_limited":       true,
	"wallet_session_storage_conflict":   true,
	"relay_blind_metadata_rate_limited": true,
	"usage_rate_limited":                true,
	"activity_rate_limited":             true,
	"relay_blind_key_expired":           true,
	"relay_blind_decrypt_failed":        true,
	"relay_blind_provider_unsupported":  true,
	"privacy_class_posture_stale":       true,
	// Operator-controlled capacity pauses (M-R2-3 + sweep): the wording on
	// all three ("paused"/"closed ... while capacity catches up") already
	// promises the buyer this resolves with time; the code must agree.
	"public_api_paused":              true,
	"demo_paused":                    true,
	"capacity_signup_closed":         true,
	"routed_billing_unavailable":     true,
	"routed_backend_unavailable":     true,
	"unlimited_capacity_unavailable": true,
	"pass_capacity_unavailable":      true,
	"pass_rpm_exceeded":              true,
	"pass_slots_busy":                true,
	"pass_slow_lane_paced":           true,
	// Free-access model refusals that carry a dynamic Retry-After (kept out of
	// gatewayRetryAfterByCode so writeFreeAccessRefusal's value is preserved).
	"free_model_daily_limit": true,
	"free_model_unavailable": true,
	// SPEC-006 §5.12 image generation: billing or the image provider was
	// briefly unavailable; the job was refunded and may be retried.
	"media_billing_unavailable": true,
	"image_upstream_error":      true,
	"image_upstream_timeout":    true,
	// SPEC-006-R041 voice: the provider failed; the job was refunded.
	"audio_upstream_error":   true,
	"audio_upstream_timeout": true,
	// SPEC-006-R033 video jobs: the job store or the video provider was
	// briefly unavailable (a refused create was refunded).
	"video_store_unavailable": true,
	"video_upstream_error":    true,
	"routed_backend_busy":     true,
	// The process-wide request-body budget was full (body_budget.go).
	"gateway_busy":          true,
	"ehbp_keys_unavailable": true,
	"ehbp_key_mismatch":     true,
	// Same class as ehbp_keys_unavailable: the TEE attestation route is
	// unconfigured or its upstream is unusable for now.
	"ehbp_attestation_unavailable": true,
	// First-party support chat/ticket transient errors.
	"support_rate_limited":       true,
	"support_limit_check_failed": true,
	"support_store_failed":       true,
	"support_token_failed":       true,
	"support_unavailable":        true,
	// SPEC-006 §5.16: nothing was deleted; the same request can be repeated.
	"account_deletion_unavailable": true, "account_deletion_unknown": true,
	// Transient client upload timeout (HTTP 408): safe to retry on a fresh
	// connection before any provider work or billing occurred. Distinct from
	// request_timeout (permanent stream-ceiling cutoff).
	"request_body_timeout": true,
	// Visitor chat at its global cap or daily ceiling: clears as tickets
	// close or the rolling window moves.
	"support_chat_busy": true,
	// A video end frame the upstream refuses from this gateway's URLs: an
	// operator setting, fixed without the buyer changing the request.
	"video_end_frame_unavailable": true,
}

// gatewayPermanentCodes is the explicit "yes, false is correct" allow-list
// for TestGatewayErrorCodeCompleteness: every other code literal the error
// writers can emit (auth, validation, admin, oauth signup/account flows,
// resource-not-found, cap/shape violations) that is genuinely not
// retryable — retrying the identical request cannot succeed. Codes absent
// from BOTH this set and gatewayRetryableByCode fail that test, so a new
// code must be explicitly triaged into one set or the other rather than
// silently defaulting to false.
var gatewayPermanentCodes = map[string]bool{
	// Layer 2 cross-model auto-routing selector/policy refusals.
	"auto_invalid_selector": true, "auto_model_not_calibrated": true, "auto_no_model_in_range": true,
	"auto_over_price_cap": true, "auto_excluded_by_settings": true,
	"auto_routing_disabled": true, "auto_routing_shadow_only": true,
	// SPEC-006-R046 iOS guest chat refusals.
	"appattest_disabled": true, "appattest_invalid": true, "appattest_challenge_invalid": true,
	"appattest_unknown_key": true, "appattest_device_blocked": true, "app_guest_no_account": true,
	"app_attest_link_gated_only": true, "app_free_unavailable": true, "app_free_model_unavailable": true,
	"app_guest_key_expired": true, "app_free_not_linked": true, "app_free_device_limit": true,
	"app_free_global_limit": true, "app_free_request_too_large": true,
	// Gated keys: route allowlist and refusals.
	"gated_key_forbidden": true, "gated_parameter_unsupported": true, "context_too_long": true, "unsupported_language": true,
	// Reseller provisioning and child-key refusals.
	"reseller_key_cap_reached": true, "invalid_external_id": true, "not_reseller_child_key": true,
	"invalid_delta": true, "reseller_not_approved": true, "invalid_ip_allowlist": true, "invalid_limits": true,
	"child_key_forbidden": true, "provisioning_key_forbidden": true, "provisioning_ip_forbidden": true,
	"api_key_suspended": true, "operator_suspended": true, "idempotency_key_required": true,
	"idempotency_conflict": true, "external_id_conflict": true,
	// malibu-core#18: a -tee model refuses plain HTTPS; evidence lookups.
	"ehbp_required": true, "invalid_evidence_digest": true, "upstream_evidence_not_found": true, "upstream_evidence_route_absent": true,
	// SPEC-006-R040 device authorization refusals.
	"invalid_client_name": true, "device_code_not_found": true, "invalid_decision": true,
	"device_approve_restricted_key": true, "too_many_api_keys": true,
	// Affiliate program read refusals.
	"program_restricted_key": true,
	// First-party support chat/ticket permanent refusals.
	"empty_patch": true, "human_takeover_active": true, "agent_operator_role_forbidden": true,
	"invalid_category": true, "invalid_channel": true, "invalid_filter": true, "invalid_patch": true,
	"invalid_reply": true, "invalid_sender_role": true, "invalid_status": true,
	"invalid_support_request": true, "unsupported_media_type": true,
	"ticket_closed": true, "ticket_message_limit": true, "ticket_not_found": true, "too_many_open_tickets": true,
	"invalid_text": true, "empty_message": true, "message_too_long": true,
	"invalid_subject": true, "subject_required": true, "subject_too_long": true,
	"draft_not_pending": true, "draft_limit": true, "invalid_draft_decision": true,
	// SPEC-056 seller API refusals.
	"seller_marketplace_unavailable": true, "invalid_seller_key": true, "seller_console_auth_required": true, "seller_self_serve_closed": true,
	"credential_reported": true, "invalid_report": true, "invalid_denylist_import": true, "invalid_denylist_remove": true, "denylist_entry_not_found": true,
	"seller_management_key_forbidden": true, "siwe_verification_failed": true, "too_many_seller_keys": true,
	"invalid_key": true, "vendor_not_supported": true, "no_servable_models": true,
	"too_many_models": true, "invalid_offer": true, "offer_not_found": true, "invalid_payout_address": true,
	"seller_ledger_invalid": true, "seller_auth_required": true, "payout_address_mismatch": true,
	"payout_wallet_locked": true, "payout_wallet_signature_required": true, "too_many_offers": true,
	"invalid_pricing": true, "model_not_supported": true, "duplicate_offer_for_credential": true,
	"model_mismatch": true, "invalid_key_format": true, "provider_protocol_unsupported": true, "invalid_base_url": true,
	"provider_quota_exhausted":      true,
	"seller_payout_minimum_not_met": true, "seller_payout_not_found": true, "seller_payout_wallet_mismatch": true,
	"seller_payout_self_dealing": true, "seller_payout_insufficient_available": true,
	"seller_payout_already_in_flight": true, "seller_payout_state_invalid": true, "seller_payout_wallet_required": true,
	"seller_key_not_for_inference": true, "seller_fresh_signin_required": true, "seller_terms_ack_required": true,
	"seller_credit_convert_requires_console_account": true, "seller_credit_convert_minimum_not_met": true, "seller_credit_convert_idempotency_conflict": true,
	// SPEC-006 §5.12 image generation refusals that a retry cannot change.
	"audio_model_not_found": true, "audio_request_rejected": true, "websocket_required": true,
	"image_model_not_found": true, "image_edits_unsupported": true, "image_url_delivery_unsupported": true,
	"image_request_rejected": true, "media_model_unpriced": true, "media_billing_unsupported": true,
	"crypto_funding_required": true, "content_policy_violation": true,
	// The charge state of a completed image job is unknown: retrying could
	// pay twice, so the caller must check /v1/media/charges first.
	"media_charge_unconfirmed": true,
	// SPEC-006-R033 video job refusals that a retry cannot change: poll
	// GET /v1/videos/{id} instead of retrying content or cancel.
	"video_model_not_found": true, "video_not_found": true, "video_not_ready": true,
	"video_already_completed": true, "video_expired": true, "video_request_rejected": true,
	// Upstream refusals of a video end frame: the same frames and model
	// are refused again.
	"end_reference_not_supported": true, "video_frame_rejected": true,
	// #64 video input metering and free-tier gating refusals.
	"video_input_unpriced": true, "invalid_video_input": true, "video_input_requires_paid_account": true,
	// #2362: the daily token quota refills only at X-RateLimit-Reset (the
	// next UTC day), so an automatic retry cannot succeed now. Agrees with
	// the coordinator's table.
	"quota_exhausted": true,
	// #2361: the /v1/responses form of wallet_session_exhausted; the session
	// cap never refills, and Codex stops only on this code.
	"budget_reached":          true,
	"invalid_buyer_hold":      true,
	"context_length_exceeded": true,
	"method_not_allowed":      true, "invalid_window": true, "invalid_kill_switch": true,
	// SPEC-006-R034: a key prefix shared by several of the caller's keys.
	"ambiguous_key_id":            true,
	"invalid_kill_switch_version": true, "invalid_capacity_signal": true,
	"byom_non_settlement_unavailable": true,
	"invalid_operator_token":          true, "invalid_demo_token": true, "missing_bearer_token": true,
	"invalid_api_key": true, "api_key_revoked": true, "account_blocked": true, "account_inactive": true,
	"not_found": true, "session_id_untyped": true, "query_timeout": true,
	"oauth_callback_not_allowed": true, "oauth_action_unknown": true,
	"oauth_return_to_not_allowed": true, "oauth_state_invalid": true,
	"oauth_pkce_required": true, "oauth_pkce_invalid": true,
	"oauth_scope_forbidden": true, "invalid_handoff": true, "api_key_not_found": true,
	// SPEC-006-R031 instant signup refusals.
	"invalid_email": true, "invalid_agent": true, "email_not_accepted": true, "email_sign_in_required": true, "instant_signup_disabled": true,
	// Apple Sign-In and Email OTP auth refusals.
	"apple_auth_disabled": true, "apple_auth_rate_limited": true, "apple_auth_check_failed": true,
	"apple_token_invalid": true, "apple_token_reused": true,
	"email_auth_disabled": true, "email_auth_rate_limited": true, "email_code_store_failed": true,
	"email_send_failed": true, "email_code_invalid": true, "email_code_expired": true, "email_code_locked": true,
	"account_link_ambiguous":   true,
	"promo_signin_required":    true,
	"pass_reputation_required": true,
	// SPEC-006 §5.16 account deletion refusals.
	"account_deleted": true, "account_deletion_changed": true, "account_deletion_needs_support": true, "deletion_sign_in_required": true, "deletion_wallet_mismatch": true, "promo_sign_in_held": true,
	"deletion_not_confirmed": true, "account_deletion_blocked": true, "invalid_account_deletion": true, "deletion_account_not_found": true, "seller_account_deleted": true,
	"invalid_request_body": true, "request_too_large": true, "invalid_request": true, "invalid_tools": true,
	"ehbp_disabled": true, "invalid_ehbp_encapsulated_key": true, "invalid_ehbp_family": true,
	"privacy_mode_ehbp_unsupported": true, "ehbp_pool_unsupported": true,
	"routed_model_demo_unsupported": true,
	"invalid_swarm_spec":            true, "invalid_swarm_flow": true,
	"n_must_be_1": true, "max_tokens_exceeded": true, "token_limit_overflow": true,
	"duplicate_request_id": true, "invalid_conversation_tag": true,
	"invalid_feedback_source": true, "invalid_feedback": true, "invalid_rating": true,
	"comment_too_long": true, "invalid_request_id": true, "invalid_feedback_scope": true,
	"invalid_limit": true, "invalid_cursor": true, "invalid_settlement_target": true, "invalid_settlement_release_holds_request": true, "api_key_lookup_failed": true,
	"ambiguous_credentials":                    true,
	"json_schema_non_strict_unsupported":       true,
	"request_content_encoding_unsupported":     true,
	"unsupported_content_shape":                true,
	"wallet_account_auth_required":             true,
	"invalid_wallet_session":                   true,
	"wallet_algorithm_unsupported":             true,
	"wallet_canonical_invalid":                 true,
	"wallet_challenge_consumed":                true,
	"wallet_challenge_expired":                 true,
	"wallet_identity_conflict":                 true,
	"wallet_signature_invalid":                 true,
	"wallet_session_admission_failed":          true,
	"wallet_session_active_cap_exceeded":       true,
	"wallet_session_body_forbidden":            true,
	"wallet_session_cap_invalid":               true,
	"wallet_session_challenge_failed":          true,
	"wallet_session_duplicate_request":         true,
	"wallet_session_expiry_invalid":            true,
	"wallet_session_expired":                   true,
	"wallet_session_exhausted":                 true,
	"wallet_session_inactive":                  true,
	"wallet_session_issuance_failed":           true,
	"wallet_session_load_failed":               true,
	"wallet_session_lookup_failed":             true,
	"wallet_session_model_not_allowed":         true,
	"wallet_session_not_found":                 true,
	"wallet_session_query_forbidden":           true,
	"wallet_session_replay_capacity_exhausted": true,
	"wallet_session_replay_mismatch":           true,
	"wallet_session_request_cap_exceeded":      true,
	"wallet_session_request_id_required":       true,
	"wallet_session_revoked":                   true,
	"wallet_session_scope_mismatch":            true,
	"wallet_session_signature_invalid":         true,
	"wallet_session_signature_stale":           true,
	"wallet_session_store_failed":              true,
	"wallet_sessions_disabled":                 true,
	"wallet_account_mismatch":                  true,
	"relay_blind_disabled":                     true,
	"relay_blind_envelope_invalid":             true,
	"relay_blind_route_reservation_invalid":    true,
	"relay_blind_replay":                       true,
	"relay_blind_downgrade_rejected":           true,
	"relay_blind_endpoint_unsupported":         true,
	"relay_blind_required_unavailable":         true,
	"relay_blind_ciphertext_invalid":           true,
	"relay_blind_committed_failed":             true,
	"privacy_class_disabled":                   true,
	"privacy_class_unavailable":                true,
	"privacy_class_downgrade_rejected":         true,
	"privacy_class_unconfirmed":                true,
	// Round-3 SECURITY MEDIUM revert: round-2 classified these three true
	// as part of the rate_limit_exceeded family, but unlike
	// account_request_rate_exceeded/account_concurrency_exceeded/
	// demo_concurrency_exceeded/quota_exhausted, none of these three ships
	// a Retry-After or reset header, AND none sits behind the 30-RPS
	// account-level rate clamp (chatStartLimits) the way /v1/chat/completions
	// does — so retryable:true here would tell a conforming SDK to
	// auto-retry a 429 with zero backoff against an endpoint with no other
	// throttle, a DoS-amplification risk. Reverted to false.
	"feedback_rate_limited": true, "oauth_state_rate_limited": true,
	"demo_session_rate_limited": true,
	// Runbook item 20 (deferred from #548 r4 audit): signup_rate_limited is
	// the same shape — a per-IP-per-day signup cap (oauth.go
	// createSignupAccount, SignupAccountsPerIPPerDay over a 24h window)
	// emitted with no Retry-After header and outside the chat-path rate
	// clamp. #548 left it true only because the round-3 revert didn't name
	// it. Retrying the identical signup within the 24h window cannot
	// succeed, so zero-backoff SDK auto-retry is pure DoS amplification.
	"signup_rate_limited": true,
	// GET /admin/signup-metrics: operator read, nothing to auto-retry.
	"signup_metrics_failed":      true,
	"signup_metrics_unavailable": true,
	"signup_summary_failed":      true,
	"signup_summary_unavailable": true,
	"invalid_days":               true,
	// GET /admin/notifications/stats: operator read, nothing to auto-retry.
	"notification_stats_failed":      true,
	"notification_stats_unavailable": true,
	// Internal-fault codes: absent Retry-After/reset header and no
	// "retry later" wording, so the sweep's rule doesn't require true —
	// these are ambiguous store/settlement faults, not availability
	// signals, and reclassifying them is out of this sweep's scope.
	"settlement_failed": true, "admin_state_write_failed": true,
	"feedback_summary_failed": true, "demand_latency_failed": true, "capacity_signal_store_failed": true,
	"capacity_tier_load_failed": true, "capacity_signal_load_failed": true,
	"state_generation_failed": true, "session_generation_failed": true,
	"oauth_state_store_failed": true, "oauth_exchange_failed": true,
	"api_key_issuance_failed": true, "account_lookup_failed": true,
	"signup_limit_check_failed": true, "account_create_failed": true,
	"identity_create_failed": true, "signup_event_failed": true,
	"demo_session_check_failed": true, "demo_token_issuance_failed": true,
	"demo_session_record_failed": true, "api_key_rotation_failed": true,
	"api_key_revoke_failed": true, "internal_error": true,
	"models_error": true, "rate_card_error": true,
	"receipt_error": true, "stats_error": true,
	"tier2_metadata_unavailable": true, "demo_receipt_forbidden": true,
	"wallet_session_receipt_forbidden": true,
	"receipt_forbidden":                true,
	"usage_load_failed":                true, "keys_load_failed": true,
	"invalid_swarm_id": true, "invalid_seat_id": true,
	"swarm_not_found": true, "swarm_usage_load_failed": true,
	"sticky_error": true, "feedback_limit_check_failed": true,
	"feedback_store_failed": true, "settlement_hold_not_found": true, "settlement_reconcile_load_failed": true, "settlement_release_holds_load_failed": true,
	"nonce_unavailable": true, "docs_missing": true, "docs_render_failed": true,
	"privacy_missing": true, "privacy_render_failed": true,
	"quota_reservation_failed": true, "concurrency_reservation_failed": true,
	// Gateway-side stream/cap-shape codes (mirrors the coordinator's own
	// byte/schema cap family, all false): retrying the same request/prompt
	// deterministically re-triggers the same cap, so these are permanent
	// from the buyer's perspective even though the underlying cause is a
	// provider response.
	"stream_malformed": true, "stream_output_exceeded": true, "stream_truncated": true,
	// SPEC-042-R010 pool taxonomy. Both non-retryable: pool_unavailable is the
	// generic non-disclosing denial (retrying the identical request cannot flip
	// authorization/capability), and pool_selection_invalid is a deterministic
	// client-side conflict. A 503 pool_unavailable carries no Retry-After
	// (setGatewayRetryAfter only fires for retryable codes), matching the
	// SPEC-042 R010 table (503 | no).
	"pool_unavailable": true, "pool_selection_invalid": true,
	// SPEC-006 §5.11 creator self-serve proxy.
	"creator_upstream_error": true, "creator_identity_lookup_failed": true,
	"demo_creator_forbidden": true, "wallet_session_creator_forbidden": true,
	// SPEC-050-R011 /v1/stake proxy.
	"stake_upstream_error": true, "balance_upstream_error": true, "stake_identity_lookup_failed": true,
	"demo_stake_forbidden": true, "wallet_session_stake_forbidden": true,
	// SPEC-006-R016 buyer engine selection: the named engine cannot serve the
	// same request on this route later, and a bad selector is a client error.
	"engine_unavailable": true, "invalid_engine_selection": true,
	// SPEC-006-R019 buyer privacy mode: the request as sent can never satisfy
	// the stated boundary, so retrying it unchanged cannot succeed.
	"invalid_privacy_mode": true, "privacy_mode_unsatisfied": true,
	"invalid_sort_header":             true,
	"unsupported_parameter":           true, // §5.4.6 item 5
	"invalid_trust_header":            true,
	"conflicting_header_alias":        true, // SPEC-006-R038
	"zdr_stateful_unsupported":        true,
	"enclave_cache_route_unsupported": true,
	"upstream_response_too_large":     true,
	// The stream reached its stream_ceiling while the provider was still
	// producing. The same request runs into the same limit, and an automatic
	// retry re-bills the partial output; the buyer lowers max_tokens instead.
	"request_timeout": true,
	// SPEC-006-R030 Router Backend Phase A permanent client/billing errors.
	"routed_model_demo_forbidden":           true,
	"routed_model_wallet_session_forbidden": true,
	"routed_model_billing_unsupported":      true,
	"routed_model_endpoint_unsupported":     true,
	"routed_model_unpriced":                 true,
	// Free-access refusal when the caller's tier does not qualify.
	"free_model_requires_subscription": true,
	"insufficient_balance":             true,
	"key_budget_exceeded":              true,
	"model_not_allowed_for_key":        true,
	"invalid_budget":                   true,
	"invalid_allowed_models":           true,
	"invalid_default_trust_tier":       true,
	"invalid_budget_interval":          true,
	"invalid_spend_alert":              true,
	"key_budget_rotation_blocked":      true,
	"key_budget_locked":                true,
	"invalid_webhook_url":              true,
	"invalid_threshold":                true,
	"invalid_notification_settings":    true,
	"webhook_not_configured":           true,
	"invalid_amount":                   true,
	"invalid_auto_recharge":            true,
	"invalid_livemode":                 true,
	"customer_mismatch":                true,
	"no_payment_method":                true,
	"stripe_account_frozen":            true,
	"topup_limit_reached":              true,
	"idempotency_key_reused":           true,
	"card_payments_disabled":           true,
	"card_payments_paused":             true,
	// Keyless or instant-signup key tried Unlimited checkout.
	"unlimited_sign_in_required": true,
	// Refusals of a one-time payment for an Unlimited period.
	"invalid_seats":             true,
	"plan_already_active":       true,
	"plan_sold_out":             true,
	"plan_not_renewed":          true,
	"subscriptions_unavailable": true,
	"mode_unavailable":          true,
	"balance_owed":              true,
	"plan_sales_closed":         true,
	"allowance_exhausted":       true,
	"routed_backend_error":      true,
	"unsupported_media":         true,
	// Affiliate, payout account & direct deposit proxy codes (#2709, #2710).
	"demo_forbidden":           true,
	"wallet_session_forbidden": true,
	"identity_lookup_failed":   true,
	"affiliate_upstream_error": true,
	"flop_upstream_error":      true,
	"github_identity_required": true,
	"upstream_error":           true,
	// Wallet sign-in (SIWS / SIWE) auth codes: retrying an identical invalid,
	// expired, or already-consumed wallet challenge cannot succeed.
	"invalid_wallet_chain":             true,
	"invalid_wallet_address":           true,
	"invalid_wallet_domain":            true,
	"challenge_generation_failed":      true,
	"challenge_format_failed":          true,
	"wallet_challenge_rate_limited":    true,
	"challenge_store_failed":           true,
	"invalid_challenge":                true,
	"challenge_lookup_failed":          true,
	"challenge_reused":                 true,
	"challenge_expired":                true,
	"challenge_mismatch":               true,
	"challenge_message_mismatch":       true,
	"invalid_signature":                true,
	"api_key_generation_failed":        true,
	"wallet_login_failed":              true,
	"invalid_json":                     true,
	"replication_not_primary":          true,
	"invalid_drain_timeout":            true,
	"replication_fence_aborted":        true,
	"replication_fence_prepare_failed": true,
	"replication_demote_in_progress":   true,
	"invalid_demote_confirmation":      true,
	"replication_forward_failed":       true, // the outcome is unknown
	"replication_not_fenced_drained":   true,
	"replication_peer_not_standby":     true,
	"replication_peer_unclear":         true,
	"replication_already_fenced":       true,
	"replication_peer_not_primary":     true,
	"replication_superseded":           true,
	"replication_unfence_failed":       true,
	"replication_fence_persist_failed": true,
	"replication_fence_freeze_failed":  true,
	"replication_requests_in_flight":   true,
	"replication_journal_not_empty":    true,
	"replication_generation_mismatch":  true,
	"demote_reset_failed":              true,
	// SPEC-006 v0.9.230 journal adoption.
	"invalid_adopt_confirmation":     true,
	"adopt_journal_failed":           true,
	"journal_replication_off":        true,
	"journal_adoption_running":       true,
	"journal_adoption_done":          true,
	"journal_mirror_absent":          true,
	"journal_mirror_source_unknown":  true,
	"journal_mirror_planned_promote": true,
	"journal_mirror_source_mismatch": true,
	"journal_mirror_not_adoptable":   true,
	"journal_adoption_not_blocked":   true,
	"journal_adoption_needs_force":   true,
}

func gatewayRetryable(code string) bool {
	return gatewayRetryableByCode[code]
}

// gatewayRetryAfterByCode holds a fixed Retry-After value (seconds, as a
// header string) for specific codes whose backoff window is a known
// constant that must be preserved or set explicitly, distinct from the
// generic 1s fast-availability default:
//   - provisional_quota_exceeded mirrors the coordinator's own fixed 3600s
//     window (coordinator/internal/buyer/server.go's
//     writeErrorTypedParam). copyCleanHeaders strips the coordinator's own
//     Retry-After as gateway-owned (issue #190) before this runs, so
//     without this table the buyer would see retryable:true with zero
//     backoff hint (M-R2-2) even though the coordinator already computed
//     the right value.
//   - the capacity-pause codes use a longer, human-pause-appropriate
//     window (M-R2-3) — 1s is right for a fast transient blip, wrong for
//     an operator-toggled pause that won't resolve for many seconds.
var gatewayRetryAfterByCode = map[string]string{
	"provisional_quota_exceeded": "3600",
	// The gateway refetches media prices at most once a minute after a failure.
	"media_rate_card_unavailable":    "60",
	"public_api_paused":              "30",
	"demo_paused":                    "30",
	"capacity_signup_closed":         "30",
	"unlimited_capacity_unavailable": "5",
	"plan_slots_busy":                "1",
	"pass_slots_busy":                "1",
	"no_provider_available":          "1",
	"request_body_timeout":           "1",
	"replication_fenced":             "2",
	"gated_key_concurrency_limit":    "1",
}

// gatewayTransientRetryAfterSeconds is a modest, bounded backoff hint the
// gateway attaches to its own retryable 503/504 responses so conforming
// buyer SDKs back off instead of hot-looping a degraded coordinator (see
// the 2026-07-10 single-provider-pool empty-pool outage). This mirrors the
// "Retry-After: 1" convention the coordinator already uses on its own
// rate-limited Tier-2 disclosure endpoints. copyCleanHeadersWithReceipt
// already strips any upstream Retry-After as gateway-owned (issue #190);
// this supplies the gateway's own value rather than leaving it absent.
const gatewayTransientRetryAfterSeconds = "1"

// setGatewayRetryAfter sets Retry-After when retryable, preferring a
// code-specific fixed value (gatewayRetryAfterByCode) over the generic
// 503/504 fast-availability default. Codes with their own request-specific
// Retry-After (the concurrency/rate-limit family — setConcurrencyRateLimitHeaders/
// setRateLimitHeaders, called by the handler before writeError) are 429s,
// which this generic 503/504 gate never touches, so their existing header
// is left alone either way.
func setGatewayRetryAfter(w http.ResponseWriter, status int, code string, retryable bool) {
	if !retryable {
		return
	}
	if v, ok := gatewayRetryAfterByCode[code]; ok {
		w.Header().Set("Retry-After", v)
		return
	}
	if status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
		w.Header().Set("Retry-After", gatewayTransientRetryAfterSeconds)
	}
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	retryable := gatewayRetryable(code)
	setGatewayRetryAfter(w, status, code, retryable)
	payload := map[string]any{"message": message, "type": typ, "param": nil, "code": code, "retryable": retryable}
	if metadata := relayBlindOutcomeMetadata(w.Header(), code); metadata != nil {
		payload["macprovider"] = metadata
	}
	writeJSON(w, status, map[string]any{"error": payload})
}

// Buyers see this neutral code when an internal dependency cannot be reached
// (#419). The internal reason stays in logs and demand telemetry.
const (
	serviceUnavailableCode    = "service_unavailable"
	serviceUnavailableMessage = "The service is temporarily unavailable. Please retry shortly."
)

// writeServiceUnavailable answers 503 with Retry-After when the coordinator
// cannot be reached. write is the endpoint's own error writer, so
// /v1/messages keeps its Anthropic error shape.
func writeServiceUnavailable(w http.ResponseWriter, r *http.Request, write func(w http.ResponseWriter, status int, typ, code, message string)) {
	if r.Context().Err() == nil { // a buyer that hung up is not an outage
		logCoordinatorUnavailable(requestID(r), r.URL.Path)
	}
	write(w, http.StatusServiceUnavailable, "service_unavailable", serviceUnavailableCode, serviceUnavailableMessage)
}

func logCoordinatorUnavailable(requestID, path string) {
	slog.Warn("dependency unavailable", "reason", "coordinator_unavailable", "request_id", requestID, "path", path)
}

func writeSpec019PreflightError(w http.ResponseWriter, status int, code, message, param string) {
	// Retryable is derived from the same classifier writeError/writeSSEError
	// use, rather than hardcoded, so a future call site can't silently
	// disagree with gatewayRetryableByCode (the exact shape of this sweep's
	// finding, applied preemptively here).
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":        message,
			"type":           "invalid_request_error",
			"param":          param,
			"code":           code,
			"retryable":      gatewayRetryable(code),
			"request_id":     nil,
			"inference_ran":  false,
			"settlement_ran": false,
		},
	})
}

func copyCleanHeaders(dst, src http.Header) {
	copyCleanHeadersFiltered(dst, src, false, true)
}

func copyCleanHeadersWithoutPoolModelDisclosure(dst, src http.Header) {
	copyCleanHeadersFiltered(dst, src, false, false)
}

func copyReceiptEligibleHeaders(dst, src http.Header) {
	copyCleanHeadersFiltered(dst, src, true, true)
}

func copyReceiptEligibleHeadersWithoutPoolModelDisclosure(dst, src http.Header) {
	copyCleanHeadersFiltered(dst, src, true, false)
}

func copyCleanHeadersFiltered(dst, src http.Header, allowReceipt bool, allowPoolModelDisclosure bool) {
	if !allowPoolModelDisclosure {
		dst.Del(poolModelDisclosureResponseHeader)
		dst.Del(poolManifestCoreDigestResponseHeader)
	}
	for key, values := range src {
		if strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Trailer") {
			continue
		}
		if allowReceipt && isReceiptResponseHeader(key) {
			for _, value := range values {
				if receipt := buyerVisibleReceiptHeader(value); receipt != "" {
					dst.Add(key, receipt)
				}
			}
			continue
		}
		// SPEC-018 AC-45 / SPEC-006 §5.4 response-pass-through allowlist:
		// the coordinator's buyer-visible X-MacProvider-Streaming-Mode
		// diagnostic must survive the blanket X-MacProvider-* strip below.
		// The value is validated against AC-45's closed enum so a
		// compromised or misconfigured upstream cannot smuggle arbitrary
		// header content past the strip (defense-in-depth — the value is
		// coordinator-set). Unconditional (both receipt-eligible and
		// non-receipt paths) because the coordinator emits it on the
		// streaming 200 path that flows through copyCleanHeaders.
		if isStreamingModeResponseHeader(key) {
			for _, value := range values {
				if mode := buyerVisibleStreamingModeHeader(value); mode != "" {
					dst.Set(streamingModeResponseHeader, mode)
					break
				}
			}
			continue
		}
		// SPEC-006-R016 / §8.3: the served runtime class survives the strip,
		// but only as one exact value of the closed vocabulary.
		// SPEC-006-R020: the coordinator route trace survives the strip only
		// as an exact SPEC-002-R007 value.
		if strings.EqualFold(key, routeTraceResponseHeader) {
			for _, value := range values {
				if trace := buyerVisibleRouteTraceHeader(value); trace != "" {
					dst.Set(routeTraceResponseHeader, trace)
					break
				}
			}
			continue
		}
		if isEngineResponseHeader(key) {
			for _, value := range values {
				if class := buyerVisibleEngineHeader(value); class != "" {
					dst.Set(engineResponseHeader, class)
					break
				}
			}
			continue
		}
		// SPEC-006-R018 (#1816): a pool model's disclosure headers survive
		// successful pool-model dispatch only as the exact literal / 64
		// lowercase hex. Callers that do not have gateway-validated served
		// pool-model context pass allowPoolModelDisclosure=false so stale or
		// spoofed upstream values cannot imply an accepted pool route.
		if value, ok := buyerVisiblePoolModelHeader(key, values); ok {
			if allowPoolModelDisclosure && value != "" {
				dst.Set(http.CanonicalHeaderKey(key), value)
			}
			continue
		}
		if isMacProviderHeader(key) || isProviderIdentityHeader(key) || isInternalMacProviderHeader(key) || isMalibuResponseMirrorHeader(key) {
			continue
		}
		// malibu-core#338: the X-Malibu-* namespace is gateway-owned on
		// buyer responses. An upstream copy (X-Malibu-Trust, X-Malibu-TEE,
		// X-Malibu-Privacy-Mode, ...) could pose as a gateway-set trust or
		// privacy claim, so it is dropped unless explicitly allowlisted.
		// This also covers the mirror names checked above, kept there for
		// readability.
		if isUpstreamMalibuResponseHeaderDropped(key) {
			continue
		}
		// Issue #190: the gateway is authoritative for rate-limit
		// and Retry-After headers on chat responses. Dropping any
		// upstream values prevents duplicate / contradictory
		// headers that SDKs may parse inconsistently (comma-joined
		// repeats in some HTTP libraries).
		if isGatewayOwnedRateLimitHeader(key) {
			continue
		}
		if strings.EqualFold(key, "Server-Timing") {
			continue
		}
		if isGatewayOwnedCorrelationHeader(key) {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

// Issue #190: header names the gateway emits and treats as
// authoritative on /v1/chat/completions responses. Upstream
// (coordinator / provider) variants of the same name are dropped
// in copyCleanHeadersWithReceipt so the gateway-set values are
// the only ones the buyer sees.
func isGatewayOwnedRateLimitHeader(key string) bool {
	switch strings.ToLower(key) {
	case "x-ratelimit-limit",
		"x-ratelimit-remaining",
		"x-ratelimit-reset",
		"x-ratelimit-limit-requests",
		"x-ratelimit-remaining-requests",
		"x-ratelimit-reset-requests",
		"retry-after":
		return true
	}
	return false
}

func isGatewayOwnedCorrelationHeader(key string) bool {
	return strings.EqualFold(key, "X-Request-ID")
}

func isReceiptResponseHeader(key string) bool {
	return strings.EqualFold(key, "X-MacProvider-Receipt")
}

// streamingModeResponseHeader is the SPEC-018 AC-45 buyer-visible
// diagnostic. The coordinator sets it on streaming 200 responses; the
// gateway allowlists it through the X-MacProvider-* strip per the
// SPEC-006 §5.4 response-pass-through allowlist.
const streamingModeResponseHeader = "X-MacProvider-Streaming-Mode"

func isStreamingModeResponseHeader(key string) bool {
	return strings.EqualFold(key, streamingModeResponseHeader)
}

// buyerVisibleStreamingModeHeader returns the value only if it is byte-exactly
// one of AC-45's canonical streaming-mode values, else "" (drop). The
// match is strict — no trimming or case-folding — because SPEC-006 §5.4
// mandates dropping any value outside the closed enum rather than normalizing
// it, and the coordinator emits the bare constants verbatim, so a value with
// surrounding whitespace or altered case is not something the trusted upstream
// produces. The header is observation-only (SPEC-018 §10d.4) — buyers MUST NOT
// negotiate on it — so the strict enum guard is safe and prevents header
// injection should the upstream ever be compromised.
func buyerVisibleStreamingModeHeader(raw string) string {
	for _, mode := range streamingModeValues {
		if raw == mode {
			return raw
		}
	}
	return ""
}

// streamingModeValues is the SPEC-018 AC-45 streaming-mode vocabulary.
// TestServingVocabulariesMatchStoredChecks pins it to the demand_events
// streaming_mode CHECK (storage.DemandStreamingModes).
var streamingModeValues = []string{"incremental", "buffered_kill_switch", "buffered_provider_downgrade", "buffered_tool_selection"}

func buyerVisibleReceiptHeader(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 4096 {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7E {
			return ""
		}
	}
	if receiptHeaderVersion(value) == "4" {
		return ""
	}
	return value
}

func receiptHeaderVersion(header string) string {
	tupleB64, _, ok := strings.Cut(header, ".")
	if !ok || tupleB64 == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(tupleB64)
	if err != nil {
		return ""
	}
	var payload struct {
		ReceiptVersion string `json:"receipt_version"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.ReceiptVersion
}

func stripInternalMacProviderHeaders(header http.Header) []string {
	var stripped []string
	for key := range header {
		if isInternalMacProviderHeader(key) {
			stripped = append(stripped, key)
			header.Del(key)
		}
	}
	sort.Strings(stripped)
	return stripped
}

// isProviderIdentityHeader reports a header that names or fingerprints the
// serving provider or its routing session. Buyers never receive provider
// identity (SPEC-006, SPEC-049 disclosure); the coordinator may emit these on
// the internal hop, the gateway never forwards them.
func isProviderIdentityHeader(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "x-macprovider-provider", "x-macprovider-route", "x-macprovider-session":
		return true
	}
	return strings.HasPrefix(lower, "x-provider-") || lower == "x-route-provider"
}

// scrubProviderIdentityWriter deletes provider-identifying headers at the
// buyer boundary immediately before the status line is written, so no
// handler path (success, stream, error, relay-blind, replay) can leak one.
type scrubProviderIdentityWriter struct {
	http.ResponseWriter
	wroteHeader bool
	bodyRead    bool
}

// SetReadDeadline is found by http.ResponseController before Unwrap. Once the
// body of a held request was read, net/http only watches the connection for a
// client that leaves; a deadline for the body would end the request.
func (w *scrubProviderIdentityWriter) SetReadDeadline(t time.Time) error {
	if w.bodyRead {
		return nil
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(t)
}

func (w *scrubProviderIdentityWriter) scrub() {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.deleteIdentity()
	mirrorMalibuResponseHeaders(w.Header())
}

func (w *scrubProviderIdentityWriter) deleteIdentity() {
	h := w.Header()
	for key := range h {
		if isProviderIdentityHeader(key) {
			delete(h, key)
		}
	}
}

func (w *scrubProviderIdentityWriter) WriteHeader(status int) {
	if status >= 200 {
		w.scrub()
	} else {
		w.deleteIdentity()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *scrubProviderIdentityWriter) Write(p []byte) (int, error) {
	w.scrub()
	return w.ResponseWriter.Write(p)
}

func (w *scrubProviderIdentityWriter) Flush() {
	w.scrub()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *scrubProviderIdentityWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func isMacProviderHeader(key string) bool {
	return strings.HasPrefix(strings.ToLower(key), "x-macprovider-")
}

func isInternalMacProviderHeader(key string) bool {
	lower := strings.ToLower(key)
	// The posture timestamp and internal identity headers are coordinator-to-gateway
	// or gateway-to-coordinator only. A buyer-supplied copy (in either the legacy
	// X-MacProvider-Internal-* or X-Malibu-Internal-* namespace) is stripped at
	// ingress and is never a source of usage or account metadata.
	return lower == "x-macprovider-internal-conv" ||
		strings.HasPrefix(lower, "x-macprovider-internal-") ||
		strings.HasPrefix(lower, "x-malibu-internal-") ||
		strings.HasPrefix(lower, "x-macprovider-prepaid-") ||
		strings.HasPrefix(lower, "x-malibu-prepaid-") ||
		strings.HasPrefix(lower, "x-malibu-auto-") ||
		lower == "x-malibu-traffic-class" ||
		lower == "x-macprovider-privacy-posture-verified-at" ||
		lower == "x-macprovider-affiliate-account-id" ||
		lower == "x-macprovider-github-user-id" ||
		lower == "x-macprovider-buyer-email" ||
		lower == "x-macprovider-account-verified"
}

// malibuAliasRoute reports a buyer route that reads the aliased headers: the
// /v1/ API and the wallet-session management routes. Other routes (OAuth,
// health, webhooks, admin) never fold or reject an alias.
func malibuAliasRoute(path string) bool {
	return strings.HasPrefix(path, "/v1/") || path == "/auth/wallet-sessions" || strings.HasPrefix(path, "/auth/wallet-sessions/")
}

// malibuRequestHeaderAliases maps each buyer-facing X-Malibu-* request header
// onto the legacy X-MacProvider-* header every downstream check reads
// (SPEC-006, malibu-core#40).
var malibuRequestHeaderAliases = [][2]string{
	{"X-Malibu-Pool-Select", poolSelectHeader},
	{"X-Malibu-Privacy-Mode", privacyModeHeader},
	{"X-Malibu-Engine-Select", engineSelectHeader},
	{"X-Malibu-Retry", "X-MacProvider-Retry"},
	{"X-Malibu-Conversation", "X-MacProvider-Conversation"},
	{"X-Malibu-Session-Signature", "X-MacProvider-Session-Signature"},
	{"X-Malibu-Session-Timestamp", "X-MacProvider-Session-Timestamp"},
}

// normalizeMalibuAliasRequestHeaders folds buyer-facing X-Malibu-* request
// headers into their legacy X-MacProvider-* equivalents so one code path
// validates both spellings. It fails closed: an alias sent more than once, or
// sent next to its legacy header with anything but the same single value,
// returns the alias name and leaves the request for the caller to reject.
// On success the X-Malibu-* copy is removed, so downstream code sees exactly
// one spelling.
func normalizeMalibuAliasRequestHeaders(h http.Header) (conflict string) {
	if h == nil {
		return ""
	}
	for _, pair := range malibuRequestHeaderAliases {
		malibuKey, legacyKey := pair[0], pair[1]
		malibuVals := h.Values(malibuKey)
		if len(malibuVals) == 0 {
			continue
		}
		if len(malibuVals) != 1 {
			return malibuKey
		}
		legacyVals := h.Values(legacyKey)
		switch {
		case len(legacyVals) == 0:
			// Copied byte-for-byte: every reader trims, so the alias
			// behaves exactly like the legacy header, including a
			// whitespace-only value.
			h.Set(legacyKey, malibuVals[0])
		case len(legacyVals) == 1 && strings.TrimSpace(legacyVals[0]) == strings.TrimSpace(malibuVals[0]):
			// Same value under both spellings: keep the legacy copy.
		default:
			return malibuKey
		}
		h.Del(malibuKey)
	}
	return ""
}

// malibuResponseHeaderMirrors pairs every legacy X-MacProvider-* header a
// buyer response can carry with its X-Malibu-* mirror (SPEC-006-R038). The
// legacy headers either pass copyCleanHeadersFiltered's validators (receipt,
// streaming mode, route trace, engine, pool model disclosure) or are set by
// the gateway itself. Add a pair here when a new legacy buyer response header
// appears (the receipt is the one exception, below).
var malibuResponseHeaderMirrors = [][2]string{
	{privacyModeHeader, "X-Malibu-Privacy-Mode"},
	{privacyModeDisclosureHeader, "X-Malibu-Privacy-Mode-Disclosure"},
	{routeTraceResponseHeader, "X-Malibu-Route-Trace"},
	{engineResponseHeader, "X-Malibu-Engine"},
	// malibu-core#338: the remaining buyer-visible legacy headers.
	// X-MacProvider-Receipt has no mirror on purpose: SPEC-015 AC-15 sizes
	// the edge proxy's response header buffers for one receipt of up to
	// 4096 bytes, and a second copy could overflow them on a billed reply.
	{streamingModeResponseHeader, "X-Malibu-Streaming-Mode"},
	{poolModelDisclosureResponseHeader, "X-Malibu-Model-Disclosure"},
	{poolManifestCoreDigestResponseHeader, "X-Malibu-Pool-Manifest-Core-Digest"},
	{privacyClassHeader, "X-Malibu-Privacy-Class"},
	{privacyAssuranceHeader, "X-Malibu-Privacy-Assurance"},
	{privacyResponseEncryptionHeader, "X-Malibu-Response-Encryption"},
	{relayBlindRequestedHeader, "X-Malibu-Requested-Privacy-Mode"},
	{relayBlindEffectiveHeader, "X-Malibu-Effective-Privacy-Outcome"},
	{"X-MacProvider-Request-Encryption-Scope", "X-Malibu-Request-Encryption-Scope"},
	{"X-MacProvider-Relay-Blind-Retry-Action", "X-Malibu-Relay-Blind-Retry-Action"},
	{idlessDedupeHeader, "X-Malibu-Dedupe"},
	{"X-MacProvider-Gateway-FirstByte-Unix-Ms", "X-Malibu-Gateway-FirstByte-Unix-Ms"},
}

// upstreamMalibuResponseHeaderAllowlist names the X-Malibu-* response headers
// an upstream (coordinator) may pass through copyCleanHeadersFiltered to the
// buyer. It is empty: the coordinator sets no buyer-visible X-Malibu-* header
// on this path (its EHBP and rate-card headers travel other paths), and every
// buyer-visible X-Malibu-* header is set by the gateway itself. Add a name
// here, lowercased, only with a validator for its value.
var upstreamMalibuResponseHeaderAllowlist = map[string]struct{}{}

// isUpstreamMalibuResponseHeaderDropped reports an upstream-supplied X-Malibu-*
// response header that must not reach the buyer (malibu-core#338).
func isUpstreamMalibuResponseHeaderDropped(key string) bool {
	lower := strings.ToLower(key)
	if !strings.HasPrefix(lower, "x-malibu-") {
		return false
	}
	_, allowed := upstreamMalibuResponseHeaderAllowlist[lower]
	return !allowed
}

// isMalibuResponseMirrorHeader reports an X-Malibu-* response mirror name.
// Only mirrorMalibuResponseHeaders sets these; an upstream copy is dropped.
func isMalibuResponseMirrorHeader(key string) bool {
	for _, pair := range malibuResponseHeaderMirrors {
		if strings.EqualFold(key, pair[1]) {
			return true
		}
	}
	return false
}

// mirrorMalibuResponseHeaders emits X-Malibu-* response headers next to the
// legacy X-MacProvider-* buyer response headers (SPEC-006, malibu-core#40).
// The legacy header, already validated by the gateway, is authoritative: the
// mirror is overwritten from it, and removed when it is absent, so no
// upstream-supplied X-Malibu-* copy reaches the buyer.
func mirrorMalibuResponseHeaders(h http.Header) {
	if h == nil {
		return
	}
	for _, pair := range malibuResponseHeaderMirrors {
		legacyKey, malibuKey := pair[0], pair[1]
		if vals := h.Values(legacyKey); anyNonEmpty(vals) {
			// Every value is copied, so a repeated legacy header
			// mirrors in full, exactly as the buyer receives it.
			h[http.CanonicalHeaderKey(malibuKey)] = append([]string(nil), vals...)
		} else {
			h.Del(malibuKey)
		}
	}
}

func anyNonEmpty(vals []string) bool {
	for _, v := range vals {
		if v != "" {
			return true
		}
	}
	return false
}

func setRateLimitHeaders(w http.ResponseWriter, limit, remaining, reset int64) {
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", reset))
}

// writeQuotaExhausted answers a spent daily token quota (SPEC-006 §7.7):
// 429 quota_exhausted, retryable false, with the X-RateLimit-* headers that
// name the reset (#2362). It sends no Retry-After: the reset is up to a day
// away and agent clients (Codex) sleep until a Retry-After deadline without a
// cap, so the header would hang them instead of stopping them.
// quotaRefusedErrorType is the OpenAI error type for a quota that refills only
// at X-RateLimit-Reset, so a retry cannot succeed now.
const quotaRefusedErrorType = "insufficient_quota"

// malibuPlansOffer leads with uncensored and frontier models on Malibu Plans
// without hardcoding per-token rate-card prices or legacy plan names.
const malibuPlansOffer = "Unlock uncensored and frontier models (GLM 5.3 Flash Uncensored, DeepSeek V4.1 Flash, and more) on Malibu Plans (Starter Plan $9, Builder Plan $19, Pro Plan $49, Max Plan $149) at https://malibu.tech/plans. Top up via card, Base USDC, or Tron USDT and keep 100% as non-expiring credits"

func writeQuotaExhausted(w http.ResponseWriter, decision storage.QuotaDecision) {
	setRateLimitHeaders(w, decision.LimitTokens, decision.RemainingTokens, decision.ResetUnix)
	// Type insufficient_quota makes Codex (rust-v0.168.0 to v0.171.0) report its
	// quota error ("Quota exceeded. Check your plan and billing details.").
	// The previous type, rate_limit_exceeded, with no Retry-After ended the turn
	// as "exceeded retry limit, last status: 429 Too Many Requests". The code
	// stays quota_exhausted.
	msg := "Daily free quota reached. " + malibuPlansOffer + " with zero daily caps."
	if decision.LimitTokens == 0 {
		msg = "Prepaid balance required: this account has no daily free token quota. Fund your balance, or sign in with GitHub for the free daily tier. " + malibuPlansOffer + " with zero daily caps."
	}
	writeError(w, http.StatusTooManyRequests, quotaRefusedErrorType, "quota_exhausted", msg)
}

// Issue #190: per-account concurrency rate-limit headers, distinct
// from the daily-token quota headers above. OpenAI-compatible
// clients honor the *-Requests variants for self-pacing the
// in-flight request count, whereas the unsuffixed variants (still
// emitted on the daily-quota path) describe the token budget.
//
// We emit these on EVERY admitted request so SDKs can pre-emptively
// throttle, and again on the 429 reject path with Remaining=0 and
// a Retry-After hint. retryAfterSeconds = 0 suppresses the
// Retry-After header (used on the admitted-path call).
func setConcurrencyRateLimitHeaders(w http.ResponseWriter, limit, remaining int, retryAfterSeconds int, now time.Time) {
	w.Header().Set("X-RateLimit-Limit-Requests", strconv.Itoa(limit))
	if remaining < 0 {
		remaining = 0
	}
	w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(remaining))
	if retryAfterSeconds > 0 {
		// X-RateLimit-Reset-Requests communicates the wall-clock
		// instant (unix seconds) at which the buyer can retry; it
		// must be consistent with Retry-After. We anchor both to
		// the same `now` to remove TOCTOU drift between header
		// values within a single response.
		w.Header().Set("X-RateLimit-Reset-Requests", strconv.FormatInt(now.Unix()+int64(retryAfterSeconds), 10))
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	}
}

// Issue #190: Retry-After hint for concurrency 429. Conservative
// constant — 1 second — so OpenAI-compatible SDKs back off briefly
// without hammering, while still being short enough to recover
// quickly once an in-flight request completes. Bounded so future
// changes can not accidentally produce huge values.
const concurrencyRetryAfterSeconds = 1

func resetUnix(windowDate string) int64 {
	t, err := time.Parse("2006-01-02", windowDate)
	if err != nil {
		return 0
	}
	return t.Add(24 * time.Hour).Unix()
}

func mustID(prefix string) string {
	id, err := auth.RandomID(prefix)
	if err != nil {
		panic(err)
	}
	return id
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isUUIDLike(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i, ch := range v {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	if v[14] != '4' {
		return false
	}
	variant := v[19]
	return variant == '8' || variant == '9' || variant == 'a' || variant == 'b' || variant == 'A' || variant == 'B'
}
