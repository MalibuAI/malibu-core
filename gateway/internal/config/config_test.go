package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestQuotaReaperDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Quotas.ReaperIntervalHours != 1 {
		t.Fatalf("ReaperIntervalHours=%d want 1", cfg.Quotas.ReaperIntervalHours)
	}
	if cfg.Quotas.ReservationMaxAgeHours != 24 {
		t.Fatalf("ReservationMaxAgeHours=%d want 24", cfg.Quotas.ReservationMaxAgeHours)
	}
	if cfg.Quotas.StaleSettlementHoldGraceHours != 24 {
		t.Fatalf("StaleSettlementHoldGraceHours=%d want 24", cfg.Quotas.StaleSettlementHoldGraceHours)
	}
	disabled := validTestConfig()
	disabled.Quotas.StaleSettlementHoldGraceHours = 0
	if err := disabled.Validate(); err != nil {
		t.Fatalf("stale settlement hold grace 0 (disabled) rejected: %v", err)
	}
}

func TestRequestTokenLimitDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Limits.MaxTokensPerRequest != 32768 {
		t.Fatalf("MaxTokensPerRequest=%d want 32768", cfg.Limits.MaxTokensPerRequest)
	}
	if cfg.Limits.DemoMaxTokensPerRequest != 512 {
		t.Fatalf("DemoMaxTokensPerRequest=%d want 512", cfg.Limits.DemoMaxTokensPerRequest)
	}
}

func TestAccountAdmissionDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Quotas.AccountConcurrency != 4 {
		t.Fatalf("AccountConcurrency=%d want 4", cfg.Quotas.AccountConcurrency)
	}
	if cfg.Quotas.WholesaleAccountConcurrency != 0 {
		t.Fatalf("WholesaleAccountConcurrency=%d want 0", cfg.Quotas.WholesaleAccountConcurrency)
	}
	if cfg.Quotas.AccountRequestRatePerSecond != 30 {
		t.Fatalf("AccountRequestRatePerSecond=%d want 30", cfg.Quotas.AccountRequestRatePerSecond)
	}
}

func TestWholesaleAccountConcurrencyValidation(t *testing.T) {
	cfg := validTestConfig()
	cfg.Quotas.WholesaleAccountConcurrency = -1
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "quotas.wholesale_account_concurrency must be >= 0") {
		t.Fatalf("Validate() err=%v, want wholesale concurrency rejection", err)
	}
}

func TestRetry503DefaultsKeepNoProviderRetryOff(t *testing.T) {
	cfg := Default()
	if !cfg.Retry503.Enabled {
		t.Fatal("Retry503.Enabled=false want true so transient provider 502 retries stay supported")
	}
	if cfg.Retry503.RetryNoProviderAvailable {
		t.Fatal("Retry503.RetryNoProviderAvailable=true want false to avoid retry storms against empty capacity")
	}
}

func TestWalletSessionsDefaultOffDoesNotRequireSecrets(t *testing.T) {
	cfg := validTestConfig()
	cfg.Auth.WalletSessions = WalletSessionsConfig{}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected default-off wallet sessions without wallet secrets: %v", err)
	}
}

func TestPrivacyClassDefaultOn(t *testing.T) {
	cfg := Default()
	if !cfg.Features.PrivacyClass.Enabled || !cfg.Features.RelayBlindRequests.Enabled {
		t.Fatal("privacy class and relay-blind must default on (SPEC-049-R001 v0.9.0)")
	}
	cfg = validTestConfig()
	if !cfg.Features.PrivacyClass.Enabled {
		t.Fatal("valid test config should inherit default-on privacy class")
	}
	if !cfg.Features.AnthropicMessagesEnabled || !cfg.Features.ResponsesAPIEnabled {
		t.Fatal("anthropic_messages_enabled and responses_api_enabled must default on")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected default-on privacy class: %v", err)
	}
}

func TestPrivacyClassEnabledRequiresRelayBlind(t *testing.T) {
	cfg := validTestConfig()
	cfg.Features.PrivacyClass.Enabled = true
	cfg.Features.RelayBlindRequests.Enabled = false
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "features.privacy_class.enabled requires features.relay_blind_requests.enabled") {
		t.Fatalf("Validate() error=%v", err)
	}
	cfg.Features.RelayBlindRequests.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("privacy class with relay-blind enabled: %v", err)
	}
}

// SPEC-049-R020 v0.11.0: the code_bound_attested string set defaults to
// 0.5.0 and accepts only the two named sets.
func TestPrivacyClassCodeBoundDisclosureStrings(t *testing.T) {
	cfg := validTestConfig()
	if cfg.Features.PrivacyClass.CodeBoundDisclosureStrings != "" {
		t.Fatalf("default=%q, want empty (0.5.0)", cfg.Features.PrivacyClass.CodeBoundDisclosureStrings)
	}
	for _, ok := range []string{"", PrivacyDisclosureStringsV050, PrivacyDisclosureStringsV0110} {
		cfg.Features.PrivacyClass.CodeBoundDisclosureStrings = ok
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.11", "v0.11.0", "0.10.3", "latest", " 0.11.0"} {
		cfg.Features.PrivacyClass.CodeBoundDisclosureStrings = bad
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "features.privacy_class.code_bound_disclosure_strings") {
			t.Fatalf("%q: err=%v", bad, err)
		}
	}
	raw := `
auth:
  key_hash_secret: "0123456789abcdef0123456789abcdef"
  demo:
    signing_secret: "fedcba9876543210fedcba9876543210"
  oauth:
    github:
      client_id: "id"
      client_secret: "secret"
coordinator:
  operator_key: "operator-key-0123456789abcdef"
  service_token: "service-token-0123456789abcdef"
limits:
  request_body_bytes: 524288
features:
  privacy_class:
    code_bound_disclosure_strings: "0.11.0"
`
	loaded, err := Load(writeTempConfig(t, raw))
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if !loaded.Features.PrivacyClass.Enabled || loaded.Features.PrivacyClass.CodeBoundDisclosureStrings != PrivacyDisclosureStringsV0110 {
		t.Fatalf("loaded privacy_class=%+v", loaded.Features.PrivacyClass)
	}
}

func TestRelayBlindRequestsDisabledDoesNotRequireBounds(t *testing.T) {
	cfg := validTestConfig()
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Features.RelayBlindRequests = RelayBlindRequestsConfig{
		Enabled:    false,
		Algorithms: []string{"future-disabled-algorithm"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected disabled relay-blind requests without bounds or known algorithms: %v", err)
	}
}

func TestRelayBlindRequestsValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"unsupported algorithm when enabled": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.Algorithms = []string{"unknown"}
			},
			want: "relay_blind_requests.algorithms",
		},
		"empty algorithms when enabled": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.Algorithms = nil
			},
			want: "relay_blind_requests.algorithms",
		},
		"zero replay retention": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.ReplayRetentionSeconds = 0
			},
			want: "relay_blind_requests.replay_retention_seconds",
		},
		"skew not below replay retention": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.TimestampMaxSkewSeconds = cfg.Features.RelayBlindRequests.ReplayRetentionSeconds
			},
			want: "timestamp skew",
		},
		"ttl above replay retention": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.RouteReservationTTLSeconds = cfg.Features.RelayBlindRequests.ReplayRetentionSeconds + 1
			},
			want: "route_reservation_ttl_seconds",
		},
		"encrypted request cap above body cap": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.MaxEncryptedRequestBytes = cfg.Limits.RequestBodyBytes + 1
			},
			want: "max_encrypted_request_bytes",
		},
		"zero metadata rate limit": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.MetadataRequestsPerMinute = 0
			},
			want: "metadata replay limits",
		},
		"zero replay row cap": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.ReplayMaxRowsPerAccount = 0
			},
			want: "metadata replay limits",
		},
		"zero replay byte cap": {
			mutate: func(cfg *Config) {
				cfg.Features.RelayBlindRequests.Enabled = true
				cfg.Features.RelayBlindRequests.ReplayMaxBytesPerAccount = 0
			},
			want: "metadata replay limits",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestWalletSessionsEnabledRequiresSecrets(t *testing.T) {
	cfg := validWalletSessionTestConfig()
	cfg.Auth.WalletSessions.BearerHashKeys = nil
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "auth.wallet_sessions.bearer_hash_keys") {
		t.Fatalf("Validate() error=%v, want bearer_hash_keys rejection", err)
	}

	cfg = validWalletSessionTestConfig()
	cfg.Auth.WalletSessions.WalletFingerprintSecret = "too-short"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "wallet_fingerprint_secret") {
		t.Fatalf("Validate() error=%v, want wallet_fingerprint_secret rejection", err)
	}
}

func TestWalletSessionsRejectsPrefixAndSecretReuse(t *testing.T) {
	cfg := validWalletSessionTestConfig()
	cfg.Auth.WalletSessions.BearerPrefix = "mp_"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "bearer_prefix") {
		t.Fatalf("Validate() error=%v, want prefix rejection", err)
	}

	cfg = validWalletSessionTestConfig()
	cfg.Auth.KeyHashSecret = strings.Repeat("k", 32)
	cfg.Auth.WalletSessions.BearerHashKeys["current"] = cfg.Auth.KeyHashSecret
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must differ from auth.key_hash_secret") {
		t.Fatalf("Validate() error=%v, want secret reuse rejection", err)
	}

	cfg = validWalletSessionTestConfig()
	cfg.Auth.WalletSessions.WalletFingerprintSecret = strings.Repeat("w", 32)
	cfg.Auth.WalletSessions.BearerHashKeys["current"] = cfg.Auth.WalletSessions.WalletFingerprintSecret
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must differ from auth.wallet_sessions.wallet_fingerprint_secret") {
		t.Fatalf("Validate() error=%v, want wallet-secret reuse rejection", err)
	}
}

func TestWalletSessionsEnvResolution(t *testing.T) {
	t.Setenv("MP_TEST_WALLET_BEARER_KEY", strings.Repeat("a", 32))
	t.Setenv("MP_TEST_WALLET_FINGERPRINT_SECRET", strings.Repeat("b", 32))
	path := writeTempConfig(t, `
listen: {bind_address: "127.0.0.1", port: 9443}
proxy: {trusted_cidrs: ["127.0.0.1"]}
public: {base_url: "https://api.example.test"}
coordinator:
  buyer_url: "https://coordinator-buyer.example.test"
  operator_url: "https://coordinator-operator.example.test"
  operator_key: "operator-key"
  service_token: "service-token"
  poolz_poll_interval_s: 10
storage: {driver: "sqlite", db_path: "gateway.db"}
auth:
  key_prefix: "mp_"
  key_hash: "hmac_sha256"
  key_hash_secret: "api-key-hash-secret"
  github_oauth_enabled: true
  oauth:
    callback_allowlist: ["https://api.example.test/auth/github/callback"]
    return_to_allowlist: []
    state_max_per_ip: 20
    github:
      client_id: "client-id"
      client_secret: "client-secret"
      authorize_url: "https://github.com/login/oauth/authorize"
      token_url: "https://github.com/login/oauth/access_token"
      user_url: "https://api.github.com/user"
  demo: {signing_secret: "demo-secret"}
  wallet_sessions:
    enabled: true
    bearer_prefix: "mps_"
    max_session_ttl_seconds: 3600
    max_challenge_ttl_seconds: 300
    max_total_token_cap: 100000
    max_per_request_token_cap: 4096
    max_active_sessions_per_account: 100
    max_active_sessions_per_wallet: 20
    challenge_issuance_per_ip_per_hour: 60
    session_issuance_per_account_per_hour: 60
    challenge_body_bytes: 16384
    registration_body_bytes: 16384
    bearer_hash_keys: {current: "env:MP_TEST_WALLET_BEARER_KEY"}
    current_bearer_hash_key_id: "current"
    wallet_fingerprint_secret: "env:MP_TEST_WALLET_FINGERPRINT_SECRET"
    wallet_fingerprint_secret_version: "v1"
    signature_max_age_seconds: 300
    signature_max_future_skew_seconds: 30
    metadata_requests_per_minute: 120
    replay_max_rows_per_session: 10000
    replay_max_bytes_per_session: 4194304
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() wallet-session env config: %v", err)
	}
	if got := cfg.Auth.WalletSessions.BearerHashKeys["current"]; got != strings.Repeat("a", 32) {
		t.Fatalf("bearer hash key not resolved from env")
	}
	if got := cfg.Auth.WalletSessions.WalletFingerprintSecret; got != strings.Repeat("b", 32) {
		t.Fatalf("wallet fingerprint secret not resolved from env")
	}
}

// Post-#92 (PR #167), retargeted after #760/#784: header timeout must cover
// the admission phase so a slow first-event stream does not false-fail before
// the configured pre-header budget expires. See SPEC-002 FR-P11a C2b +
// check-deploy-config.sh C2b.
func TestGatewayHeaderTimeoutDefaultCoversAdmissionBudget(t *testing.T) {
	cfg := Default()
	if cfg.Timeouts.CoordinatorHeaderTimeoutSeconds < cfg.Timeouts.CoordinatorAdmissionSeconds {
		t.Fatalf("CoordinatorHeaderTimeoutSeconds=%d MUST be >= CoordinatorAdmissionSeconds=%d (post-#92/#760: streaming headers don't commit until first valid SSE event)",
			cfg.Timeouts.CoordinatorHeaderTimeoutSeconds, cfg.Timeouts.CoordinatorAdmissionSeconds)
	}
}

func TestStreamingIdleTimeoutDefaultTerminatesBeforeBuyerHarnessTimeout(t *testing.T) {
	cfg := Default()
	if cfg.Timeouts.StreamingIdleMS != 10000 {
		t.Fatalf("StreamingIdleMS=%d want 10000", cfg.Timeouts.StreamingIdleMS)
	}
	if got := cfg.StreamingIdleTimeout().Milliseconds(); got != int64(cfg.Timeouts.StreamingIdleMS) {
		t.Fatalf("StreamingIdleTimeout=%dms want %dms", got, cfg.Timeouts.StreamingIdleMS)
	}
}

// Validate must reject configs where CoordinatorHeaderTimeoutSeconds is below
// CoordinatorAdmissionSeconds — this is the runtime backstop for the deploy-time
// check-deploy-config.sh C2b gate. A gateway started outside the deploy gate
// (direct `gateway -config` / `gateway -check`) MUST still refuse the unsafe
// relation.
func TestValidateRejectsHeaderTimeoutBelowAdmissionBudget(t *testing.T) {
	cfg := validTestConfig()
	cfg.Timeouts.CoordinatorAdmissionSeconds = 400
	cfg.Timeouts.CoordinatorHeaderTimeoutSeconds = 60
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate() accepted header=60 < admission=400; expected rejection per SPEC-002 FR-P11a C2b")
	}
	for _, want := range []string{"coordinator_header_timeout_seconds", "coordinator_admission_seconds", "SPEC-002 FR-P11a"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %q, missing substring %q (diagnostic must name both fields + spec ref)", err.Error(), want)
		}
	}
}

func TestValidateRejectsInheritedNonStreamBudgetAboveHeader(t *testing.T) {
	cfg := validTestConfig()
	cfg.Timeouts.CoordinatorRequestSeconds = 600
	cfg.Timeouts.CoordinatorHeaderTimeoutSeconds = 300
	cfg.Timeouts.CoordinatorAdmissionSeconds = 120
	cfg.Timeouts.StreamCeilingMaxSeconds = 900
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate() accepted header=300 < inherited non-stream wall=600; expected rejection per SPEC-002 FR-P11a C2b")
	}
	for _, want := range []string{"coordinator_header_timeout_seconds", "non_stream_request_seconds", "SPEC-002 FR-P11a"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %q, missing substring %q", err.Error(), want)
		}
	}
}

func TestValidateAllowsExplicitNonStreamBudgetWithinHeader(t *testing.T) {
	cfg := validTestConfig()
	cfg.Timeouts.CoordinatorRequestSeconds = 600
	cfg.Timeouts.NonStreamRequestSeconds = 300
	cfg.Timeouts.CoordinatorHeaderTimeoutSeconds = 300
	cfg.Timeouts.CoordinatorAdmissionSeconds = 120
	cfg.Timeouts.StreamCeilingMaxSeconds = 900
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected explicit non-stream=300 with header=300 and stream ceiling=900: %v", err)
	}
}

// TestValidateRejectsWhitespaceEquivalentServiceToken pins the audit-r2
// whitespace-bypass fix: the coordinator's BearerTokenMatchesHeader trims
// both sides before matching, so "X" and "X " collapse on the wire.
// Validate must reject the collision instead of a strict == that misses it.
func TestValidateRejectsWhitespaceEquivalentServiceToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		op, svc string
	}{
		{"trailing space", "operator-key", "operator-key "},
		{"leading space", "operator-key", " operator-key"},
		{"trailing newline", "operator-key", "operator-key\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			cfg.Coordinator.OperatorKey = tc.op
			cfg.Coordinator.ServiceToken = tc.svc
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "must differ from coordinator.operator_key") {
				t.Fatalf("Validate err=%v want distinctness rejection", err)
			}
		})
	}
}

// Validate must accept the canonical case where the two timeouts are equal.
func TestValidateAcceptsEqualHeaderAndRequestTimeout(t *testing.T) {
	cfg := validTestConfig() // both default to 300
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected default config (both timeouts = 300): %v", err)
	}
}

func TestSettlementReconcileDefaults(t *testing.T) {
	cfg := Default()
	if !cfg.Settlement.ReconcileEnabled {
		t.Fatal("Settlement.ReconcileEnabled=false want true")
	}
	if cfg.Settlement.ReconcileIntervalSeconds != 30 {
		t.Fatalf("ReconcileIntervalSeconds=%d want 30", cfg.Settlement.ReconcileIntervalSeconds)
	}
	if cfg.Settlement.ReconcileBatchLimit != 100 {
		t.Fatalf("ReconcileBatchLimit=%d want 100", cfg.Settlement.ReconcileBatchLimit)
	}
	if cfg.Settlement.ReconcileRequestTimeoutSeconds != 10 {
		t.Fatalf("ReconcileRequestTimeoutSeconds=%d want 10", cfg.Settlement.ReconcileRequestTimeoutSeconds)
	}
}

func TestSettlementReconcileConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"disabled reconciler": {
			mutate: func(cfg *Config) { cfg.Settlement.ReconcileEnabled = false },
			want:   "settlement.reconcile_enabled must be true",
		},
		"zero interval": {
			mutate: func(cfg *Config) { cfg.Settlement.ReconcileIntervalSeconds = 0 },
			want:   "settlement.reconcile_interval_s must be > 0",
		},
		"zero batch": {
			mutate: func(cfg *Config) { cfg.Settlement.ReconcileBatchLimit = 0 },
			want:   "settlement.reconcile_batch_limit must be between 1 and 500",
		},
		"oversized batch": {
			mutate: func(cfg *Config) { cfg.Settlement.ReconcileBatchLimit = 501 },
			want:   "settlement.reconcile_batch_limit must be between 1 and 500",
		},
		"zero request timeout": {
			mutate: func(cfg *Config) { cfg.Settlement.ReconcileRequestTimeoutSeconds = 0 },
			want:   "settlement.reconcile_request_timeout_s must be > 0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error=%v want containing %q", err, tc.want)
			}
		})
	}
}

// TestSettlementJournalDefaults pins the #763 defaults, and with them the
// BACK-COMPAT contract: Validate REQUIRES journal_enabled and journal_fsync,
// so both must default to true or every pre-#763 gateway.yaml (which sets no
// journal keys at all) would refuse to boot.
func TestSettlementJournalDefaults(t *testing.T) {
	cfg := Default()
	if !cfg.Settlement.JournalEnabled {
		t.Fatal("Settlement.JournalEnabled=false want true — a false default would break every existing config")
	}
	if !cfg.Settlement.JournalFsync {
		t.Fatal("Settlement.JournalFsync=false want true")
	}
	if cfg.Settlement.JournalSegmentMaxBytes != 16<<20 {
		t.Fatalf("JournalSegmentMaxBytes=%d want 16MiB", cfg.Settlement.JournalSegmentMaxBytes)
	}
	if cfg.Settlement.JournalMaxTotalBytes != 512<<20 {
		t.Fatalf("JournalMaxTotalBytes=%d want 512MiB", cfg.Settlement.JournalMaxTotalBytes)
	}
	if cfg.Settlement.JournalRetentionHours != 1 {
		t.Fatalf("JournalRetentionHours=%d want 1", cfg.Settlement.JournalRetentionHours)
	}
	if cfg.Settlement.JournalRecoveryIntervalSeconds != 30 {
		t.Fatalf("JournalRecoveryIntervalSeconds=%d want 30", cfg.Settlement.JournalRecoveryIntervalSeconds)
	}
	if cfg.Settlement.JournalRecoveryBatchLimit != 100 {
		t.Fatalf("JournalRecoveryBatchLimit=%d want 100", cfg.Settlement.JournalRecoveryBatchLimit)
	}
	if cfg.Settlement.JournalRecoveryGraceSeconds != 60 {
		t.Fatalf("JournalRecoveryGraceSeconds=%d want 60", cfg.Settlement.JournalRecoveryGraceSeconds)
	}
	// A zero-value journal_dir derives a sibling of the sqlite file, so the
	// journal always lands on the same volume as the DB it protects.
	cfg.Storage.DBPath = "/var/lib/macprovider/gateway.db"
	if got := cfg.SettlementJournalDir(); got != "/var/lib/macprovider/settlement-journal" {
		t.Fatalf("SettlementJournalDir()=%q want the sqlite sibling", got)
	}
	cfg.Settlement.JournalDir = "/mnt/journal"
	if got := cfg.SettlementJournalDir(); got != "/mnt/journal" {
		t.Fatalf("SettlementJournalDir()=%q want the explicit override", got)
	}
}

// TestSettlementJournalConfigBackCompat drives the real Load() path over a
// config that predates #763: it must boot, with the journal on.
func TestSettlementJournalConfigBackCompat(t *testing.T) {
	yaml := `
listen:
  bind_address: 127.0.0.1
  port: 9443
public:
  base_url: https://api.malibu.tech
coordinator:
  buyer_url: http://127.0.0.1:8443
  operator_url: http://127.0.0.1:8444
  operator_key: operator-key
  service_token: service-token
  poolz_poll_interval_s: 10
storage:
  driver: sqlite
  db_path: /var/lib/macprovider/gateway.db
auth:
  key_hash_secret: secret
  github_oauth_enabled: false
  demo:
    signing_secret: demo-secret
settlement:
  reconcile_enabled: true
  reconcile_interval_s: 30
  reconcile_batch_limit: 100
  reconcile_request_timeout_s: 10
`
	path := t.TempDir() + "/gateway.yaml"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("a pre-#763 config must still load: %v", err)
	}
	if !cfg.Settlement.JournalEnabled || !cfg.Settlement.JournalFsync {
		t.Fatalf("journal defaults lost on a partial settlement block: %+v", cfg.Settlement)
	}
	if cfg.Settlement.ReconcileIntervalSeconds != 30 {
		t.Fatalf("explicit reconcile keys were clobbered: %+v", cfg.Settlement)
	}
	if got := cfg.SettlementJournalDir(); got != "/var/lib/macprovider/settlement-journal" {
		t.Fatalf("derived journal dir=%q", got)
	}
}

func TestSettlementJournalConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"disabled journal": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalEnabled = false },
			want:   "settlement.journal_enabled must be true",
		},
		"fsync off": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalFsync = false },
			want:   "settlement.journal_fsync must be true",
		},
		"zero segment cap": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalSegmentMaxBytes = 0 },
			want:   "settlement.journal_segment_max_bytes must be > 0",
		},
		"total cap below segment cap": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalMaxTotalBytes = 1 << 10 },
			want:   "settlement.journal_max_total_bytes",
		},
		"zero retention": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalRetentionHours = 0 },
			want:   "settlement.journal_retention_hours must be > 0",
		},
		"zero recovery interval": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalRecoveryIntervalSeconds = 0 },
			want:   "settlement.journal_recovery_interval_s must be > 0",
		},
		"oversized recovery batch": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalRecoveryBatchLimit = 501 },
			want:   "settlement.journal_recovery_batch_limit must be between 1 and 500",
		},
		"negative grace": {
			mutate: func(cfg *Config) { cfg.Settlement.JournalRecoveryGraceSeconds = -1 },
			want:   "settlement.journal_recovery_grace_s must be >= 0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error=%v want containing %q", err, tc.want)
			}
		})
	}
}

func TestQuotaReaperConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"zero reaper interval": {
			mutate: func(cfg *Config) { cfg.Quotas.ReaperIntervalHours = 0 },
			want:   "quotas.reaper_interval_hours must be >= 1",
		},
		"short stale settlement hold grace": {
			mutate: func(cfg *Config) { cfg.Quotas.StaleSettlementHoldGraceHours = 23 },
			want:   "quotas.stale_settlement_hold_grace_hours must be 0 (disabled) or >= 24",
		},
		"short reservation max age": {
			mutate: func(cfg *Config) { cfg.Quotas.ReservationMaxAgeHours = 1 },
			want:   "quotas.reservation_max_age_hours must be >= 2",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error=%v want containing %q", err, tc.want)
			}
		})
	}
}

func TestAccountRequestRateConfigValidation(t *testing.T) {
	cfg := validTestConfig()
	cfg.Quotas.AccountRequestRatePerSecond = 0
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "quotas.account_request_rate_per_second must be positive") {
		t.Fatalf("Validate error=%v", err)
	}
}

func TestStickyRequiresKeyHashSecret(t *testing.T) {
	cfg := validTestConfig()
	cfg.Auth.KeyHash = "sha256"
	cfg.Auth.KeyHashSecret = ""
	cfg.Routing.StickyEnabled = true

	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "auth.key_hash_secret must be set when routing.sticky_enabled is true") {
		t.Fatalf("Validate error=%v", err)
	}
}

func TestProxyTrustedCIDRValidation(t *testing.T) {
	cfg := validTestConfig()
	cfg.Proxy.TrustedCIDRs = nil
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "proxy.trusted_cidrs") {
		t.Fatalf("empty trusted CIDRs error=%v", err)
	}

	cfg = validTestConfig()
	cfg.Proxy.TrustedCIDRs = []string{"not-a-cidr"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "proxy.trusted_cidrs[0]") {
		t.Fatalf("invalid trusted CIDR error=%v", err)
	}

	cfg = validTestConfig()
	cfg.Proxy.TrustedCIDRs = []string{"127.0.0.1", "10.0.0.0/8", "::1/128"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid trusted CIDRs error=%v", err)
	}
}

func validTestConfig() Config {
	cfg := Default()
	cfg.Coordinator.OperatorKey = "operator-key"
	// Post-PR #87 item 3: service_token is required for /internal/*
	// upstream calls; Validate() now rejects empty.
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Auth.KeyHashSecret = "key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "demo-secret"
	cfg.Auth.OAuth.GitHub.ClientID = "client-id"
	cfg.Auth.OAuth.GitHub.ClientSecret = "client-secret"
	return cfg
}

func validWalletSessionTestConfig() Config {
	cfg := validTestConfig()
	cfg.Auth.WalletSessions.Enabled = true
	cfg.Auth.WalletSessions.BearerHashKeys = map[string]string{"current": strings.Repeat("w", 32)}
	cfg.Auth.WalletSessions.CurrentBearerHashKeyID = "current"
	cfg.Auth.WalletSessions.WalletFingerprintSecret = strings.Repeat("f", 32)
	cfg.Auth.WalletSessions.WalletFingerprintSecretVersion = "v1"
	return cfg
}

// auth.email_magic_link_enabled was parsed but never read; live gateway.yaml
// files that still set it must load unchanged.
func TestLoadIgnoresRetiredEmailMagicLinkKey(t *testing.T) {
	original, err := yaml.Marshal(validTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := Load(writeTempConfig(t, string(original)))
	if err != nil {
		t.Fatal(err)
	}
	contents := strings.Replace(string(original), "auth:\n", "auth:\n    email_magic_link_enabled: true\n", 1)
	if contents == string(original) {
		t.Fatal("auth mapping missing from fixture")
	}
	got, err := Load(writeTempConfig(t, contents))
	if err != nil {
		t.Fatalf("retired email_magic_link_enabled must be ignored: %v", err)
	}
	if !reflect.DeepEqual(got, baseline) {
		t.Fatal("retired email_magic_link_enabled changed the loaded config")
	}
}

func writeTempConfig(t *testing.T, contents string) string {
	t.Helper()
	path := t.TempDir() + "/gateway.yaml"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

// ---- issue #760: per-phase deadline config --------------------------------

func TestPhaseDeadlineDefaults(t *testing.T) {
	cfg := Default()
	for _, tc := range []struct {
		name string
		got  int
		want int
	}{
		{"coordinator_connect_seconds", cfg.Timeouts.CoordinatorConnectSeconds, 60},
		{"coordinator_admission_seconds", cfg.Timeouts.CoordinatorAdmissionSeconds, 120},
		{"first_token_seconds", cfg.Timeouts.FirstTokenSeconds, 0},
		{"stream_ceiling_floor_seconds", cfg.Timeouts.StreamCeilingFloorSeconds, 60},
		{"stream_ceiling_per_token_ms", cfg.Timeouts.StreamCeilingPerTokenMS, 250},
		{"stream_ceiling_max_seconds", cfg.Timeouts.StreamCeilingMaxSeconds, 3600},
		{"non_stream_request_seconds", cfg.Timeouts.NonStreamRequestSeconds, 0},
	} {
		if tc.got != tc.want {
			t.Errorf("%s=%d want %d", tc.name, tc.got, tc.want)
		}
	}
	// The non-streaming wall must stay at the legacy flat wall so #760 is a
	// no-op on that path.
	if cfg.NonStreamRequestTimeout() != cfg.CoordinatorTimeout() {
		t.Errorf("NonStreamRequestTimeout=%s must equal the legacy CoordinatorTimeout=%s (no behavior change on the non-streaming path)",
			cfg.NonStreamRequestTimeout(), cfg.CoordinatorTimeout())
	}
	// Unset non_stream_request_seconds must INHERIT an operator-raised legacy
	// wall, not silently regress it to the compiled default (#760 audit,
	// architect lane: a pre-#760 config setting only
	// coordinator_request_seconds: 600 must keep 600s non-streaming).
	inherited := cfg
	inherited.Timeouts.CoordinatorRequestSeconds = 600
	if got := inherited.NonStreamRequestTimeout(); got != 600*time.Second {
		t.Errorf("NonStreamRequestTimeout with only coordinator_request_seconds raised = %s, want 600s (inherit)", got)
	}
	explicit := cfg
	explicit.Timeouts.CoordinatorRequestSeconds = 600
	explicit.Timeouts.NonStreamRequestSeconds = 300
	if got := explicit.NonStreamRequestTimeout(); got != 300*time.Second {
		t.Errorf("explicit non_stream_request_seconds must win over inheritance, got %s want 300s", got)
	}
	// Unset first_token_seconds derives min(120s, header timeout) so a
	// short-header config gets a coherent accessor value. Validate separately
	// rejects values below the admission phase budget.
	if got := cfg.FirstTokenTimeout(); got != 120*time.Second {
		t.Errorf("derived FirstTokenTimeout=%s want 120s under the default header timeout", got)
	}
	shortHeader := cfg
	shortHeader.Timeouts.CoordinatorHeaderTimeoutSeconds = 60
	if got := shortHeader.FirstTokenTimeout(); got != 60*time.Second {
		t.Errorf("derived FirstTokenTimeout=%s want 60s clamped to the header timeout", got)
	}
	explicitFT := cfg
	explicitFT.Timeouts.FirstTokenSeconds = 30
	if got := explicitFT.FirstTokenTimeout(); got != 30*time.Second {
		t.Errorf("explicit first_token_seconds must win over derivation, got %s want 30s", got)
	}
	if err := validTestConfig().Validate(); err != nil {
		t.Fatalf("default phase budgets must satisfy Validate(): %v", err)
	}
}

func TestValidateRejectsInconsistentPhaseDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{
			name:    "admission below connect",
			mutate:  func(c *Config) { c.Timeouts.CoordinatorAdmissionSeconds = 30 },
			wantSub: "coordinator_admission_seconds",
		},
		{
			name:    "first token above header timeout",
			mutate:  func(c *Config) { c.Timeouts.FirstTokenSeconds = 600 },
			wantSub: "first_token_seconds",
		},
		{
			name:    "ceiling max below floor",
			mutate:  func(c *Config) { c.Timeouts.StreamCeilingFloorSeconds = 3700 },
			wantSub: "stream_ceiling_floor_seconds",
		},
		{
			// Monotonicity invariant: an operator must not be able to make the
			// derived streaming ceiling SHORTER than the flat wall it replaced.
			name:    "ceiling max below legacy wall",
			mutate:  func(c *Config) { c.Timeouts.StreamCeilingMaxSeconds = 120 },
			wantSub: "stream_ceiling_max_seconds",
		},
		{
			// A reservation reaped before its request settles loses the
			// settlement; the longest request bound must fit inside it.
			name: "reservation max age below the stream ceiling",
			mutate: func(c *Config) {
				c.Quotas.ReservationMaxAgeHours = 2
				c.Timeouts.StreamCeilingMaxSeconds = 7200
			},
			wantSub: "reservation_max_age_hours",
		},
		{
			name: "reservation max age below the non-stream wall",
			mutate: func(c *Config) {
				c.Quotas.ReservationMaxAgeHours = 2
				c.Timeouts.NonStreamRequestSeconds = 7150
				c.Timeouts.CoordinatorHeaderTimeoutSeconds = 7150
			},
			wantSub: "reservation_max_age_hours",
		},
		{
			name:    "non-stream wall below connect budget",
			mutate:  func(c *Config) { c.Timeouts.NonStreamRequestSeconds = 5 },
			wantSub: "non_stream_request_seconds",
		},
		{
			name:    "negative first token budget",
			mutate:  func(c *Config) { c.Timeouts.FirstTokenSeconds = -1 },
			wantSub: "phase budgets must be positive",
		},
		{
			name:    "zero phase budget",
			mutate:  func(c *Config) { c.Timeouts.CoordinatorConnectSeconds = 0 },
			wantSub: "phase budgets must be positive",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

// Cancellation is immediate; SPEC-006 §17.6 gives a 500 ms upper bound,
// while SPEC-002 FR-P18 owns the provider acknowledgement wait. Legacy
// configs must still load when they contain the former, unused gateway key.
func TestLoadIgnoresLegacyStreamingCancelMS(t *testing.T) {
	original, err := yaml.Marshal(validTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := Load(writeTempConfig(t, string(original)))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"500", "0", "-1"} {
		t.Run(value, func(t *testing.T) {
			contents := strings.Replace(string(original), "timeouts:\n", "timeouts:\n    streaming_cancel_ms: "+value+"\n", 1)
			if contents == string(original) {
				t.Fatal("timeouts mapping missing from fixture")
			}
			got, err := Load(writeTempConfig(t, contents))
			if err != nil {
				t.Fatalf("legacy streaming_cancel_ms must be ignored: %v", err)
			}
			if !reflect.DeepEqual(got, baseline) {
				t.Fatal("legacy streaming_cancel_ms changed the loaded config")
			}
		})
	}
}

func TestLoadRelayBlindExplicitFalseDisablesDefaultPrivacyClass(t *testing.T) {
	raw := `
auth:
  key_hash_secret: "0123456789abcdef0123456789abcdef"
  demo:
    signing_secret: "fedcba9876543210fedcba9876543210"
  oauth:
    github:
      client_id: "id"
      client_secret: "secret"
coordinator:
  operator_key: "operator-key-0123456789abcdef"
  service_token: "service-token-0123456789abcdef"
limits:
  request_body_bytes: 524288
features:
  relay_blind_requests:
    enabled: false
`
	cfg, err := Load(writeTempConfig(t, raw))
	if err != nil {
		t.Fatalf("Load() rejected legacy relay_blind_requests.enabled=false YAML: %v", err)
	}
	if cfg.Features.RelayBlindRequests.Enabled || cfg.Features.PrivacyClass.Enabled {
		t.Fatalf("expected both disabled, got relay_blind=%v privacy_class=%v", cfg.Features.RelayBlindRequests.Enabled, cfg.Features.PrivacyClass.Enabled)
	}
}

func TestValidateRouterBackendHardening(t *testing.T) {
	baseYAML := `
auth:
  key_hash: sha256
  demo:
    signing_secret: "fedcba9876543210fedcba9876543210"
  oauth:
    github:
      client_id: "id"
      client_secret: "secret"
coordinator:
  operator_key: "operator-key-0123456789abcdef"
  service_token: "service-token-0123456789abcdef"
`
	// Unknown field under router_backend fails Load.
	unknownRaw := baseYAML + `
router_backend:
  enabled: true
  base_url: "https://router.example.invalid"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  bogus_field: 1
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 4096
      context_window: 32768
`
	if _, err := Load(writeTempConfig(t, unknownRaw)); err == nil || !strings.Contains(err.Error(), "bogus_field") {
		t.Fatalf("expected unknown router_backend field error, got %v", err)
	}

	// Empty cache secret with empty key_hash_secret fails.
	noSecretRaw := baseYAML + `
router_backend:
  enabled: true
  base_url: "https://router.example.invalid"
  api_key: "secret"
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 4096
      context_window: 32768
`
	if _, err := Load(writeTempConfig(t, noSecretRaw)); err == nil || !strings.Contains(err.Error(), "cache_key_secret") {
		t.Fatalf("expected missing cache_key_secret error, got %v", err)
	}

	// Non-loopback http:// rejected.
	httpRaw := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://router.example.invalid"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 4096
      context_window: 32768
`
	if _, err := Load(writeTempConfig(t, httpRaw)); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected https:// rejection, got %v", err)
	}

	// Loopback http:// with cache_key_secret succeeds.
	okRaw := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 65536
      context_window: 131072
`
	if _, err := Load(writeTempConfig(t, okRaw)); err != nil {
		t.Fatalf("expected valid loopback router_backend config, got %v", err)
	}

	// R3-L3: Router backend timeout exceeding 3h coordinator reaper ceiling rejected.
	tooLongRaw := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  timeout_s: 10800
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 65536
      context_window: 131072
`
	if _, err := Load(writeTempConfig(t, tooLongRaw)); err == nil || !strings.Contains(err.Error(), "coordinator routed hold reaper age") {
		t.Fatalf("expected 3h coordinator routed hold reaper age rejection, got %v", err)
	}

	// Phase B per-model base_url, env: api_key, and allow_spillover support.
	t.Setenv("TEST_PHASE_B_MODEL_KEY", "per-model-secret")
	perModelOK := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      base_url: "http://127.0.0.1:18080/_relay/claude"
      api_key: "env:TEST_PHASE_B_MODEL_KEY"
      max_output_tokens: 16384
      context_window: 200000
      tools: true
    - id: "zai-org/glm-5.3-flash-uncensored"
      upstream_id: "glm-5.3-flash-abliterated"
      base_url: "http://127.0.0.1:18080/_relay/text"
      api_key: "env:TEST_PHASE_B_MODEL_KEY"
      allow_spillover: true
      max_output_tokens: 16384
      context_window: 131072
`
	loaded, err := Load(writeTempConfig(t, perModelOK))
	if err != nil {
		t.Fatalf("expected per-model router_backend config to load, got %v", err)
	}
	if loaded.RouterBackend.Models[0].APIKey != "per-model-secret" {
		t.Fatalf("expected resolved model api_key, got %q", loaded.RouterBackend.Models[0].APIKey)
	}
	if !loaded.RouterBackend.Models[1].AllowSpillover || loaded.RouterBackend.Models[1].BaseURL != "http://127.0.0.1:18080/_relay/text" {
		t.Fatalf("expected allow_spillover & base_url on model[1], got %+v", loaded.RouterBackend.Models[1])
	}

	perModelBadURL := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      base_url: "http://non-loopback.example.invalid/_relay/claude"
      max_output_tokens: 16384
      context_window: 200000
`
	if _, err := Load(writeTempConfig(t, perModelBadURL)); err == nil || !strings.Contains(err.Error(), "models[0].base_url must use https://") {
		t.Fatalf("expected per-model https:// rejection, got %v", err)
	}

	t.Setenv("TEST_PHASE_B_FALLBACK_KEY", "fallback-upstream-secret")
	multiUpstreamOK := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  header_timeout_s: 15
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      header_timeout_s: 10
      vision: true
      max_output_tokens: 16384
      context_window: 200000
      upstreams:
        - base_url: "http://127.0.0.1:18080/_primary"
          api_key: "env:TEST_PHASE_B_MODEL_KEY"
          header_timeout_s: 8
        - base_url: "https://fallback.example.invalid"
          api_key: "env:TEST_PHASE_B_FALLBACK_KEY"
          upstream_id: "claude-opus-5-5-fallback"
`
	loadedMulti, err := Load(writeTempConfig(t, multiUpstreamOK))
	if err != nil {
		t.Fatalf("expected multi-upstream config to load, got %v", err)
	}
	if !loadedMulti.RouterBackend.Models[0].Vision {
		t.Fatalf("expected vision=true on model[0]")
	}
	if len(loadedMulti.RouterBackend.Models[0].Upstreams) != 2 {
		t.Fatalf("expected 2 upstreams, got %d", len(loadedMulti.RouterBackend.Models[0].Upstreams))
	}
	if loadedMulti.RouterBackend.Models[0].Upstreams[0].APIKey != "per-model-secret" ||
		loadedMulti.RouterBackend.Models[0].Upstreams[1].APIKey != "fallback-upstream-secret" {
		t.Fatalf("expected resolved upstream api_keys, got %+v", loadedMulti.RouterBackend.Models[0].Upstreams)
	}

	badUpstreamURL := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      max_output_tokens: 16384
      context_window: 200000
      upstreams:
        - base_url: "http://non-loopback.example.invalid"
`
	if _, err := Load(writeTempConfig(t, badUpstreamURL)); err == nil || !strings.Contains(err.Error(), "models[0].upstreams[0].base_url must use https://") {
		t.Fatalf("expected upstream https:// rejection, got %v", err)
	}

	negHeaderTimeout := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      max_output_tokens: 16384
      context_window: 200000
      upstreams:
        - base_url: "http://127.0.0.1:18080"
          header_timeout_s: -1
`
	if _, err := Load(writeTempConfig(t, negHeaderTimeout)); err == nil || !strings.Contains(err.Error(), "header_timeout_s must be >= 0") {
		t.Fatalf("expected negative header_timeout_s rejection, got %v", err)
	}

	// LOW-2: Upstream omitting api_key on a different host than parent must be rejected.
	crossHostInherit := baseYAML + `
router_backend:
  enabled: true
  base_url: "https://provider-a.example.invalid"
  api_key: "secret-a"
  cache_key_secret: "cache-secret"
  models:
    - id: "anthropic/claude-opus-5.5"
      upstream_id: "claude-opus-5-5"
      max_output_tokens: 16384
      context_window: 200000
      upstreams:
        - base_url: "https://provider-a.example.invalid/v1"
        - base_url: "https://provider-b.example.invalid/v1"
`
	if _, err := Load(writeTempConfig(t, crossHostInherit)); err == nil || !strings.Contains(err.Error(), "models[0].upstreams[1].api_key must be set") {
		t.Fatalf("expected cross-host api_key inheritance rejection, got %v", err)
	}

	// Negative image_token_bound must be rejected.
	negImageBound := baseYAML + `
router_backend:
  enabled: true
  base_url: "http://127.0.0.1:8080"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "qwen/qwen3-vl-routed"
      upstream_id: "qwen3-vl"
      vision: true
      allow_remote_image_urls: false
      image_token_bound: -1
      max_output_tokens: 4096
      context_window: 131072
`
	if _, err := Load(writeTempConfig(t, negImageBound)); err == nil || !strings.Contains(err.Error(), "image_token_bound must be >= 0") {
		t.Fatalf("expected negative image_token_bound rejection, got %v", err)
	}
}

func TestRequestBodyBytesDefault32MiB(t *testing.T) {
	cfg := Default()
	if cfg.Limits.RequestBodyBytes != 32<<20 {
		t.Fatalf("Default().Limits.RequestBodyBytes=%d want %d (32 MiB)", cfg.Limits.RequestBodyBytes, 32<<20)
	}
	if err := validTestConfig().Validate(); err != nil {
		t.Fatalf("validTestConfig().Validate()=%v", err)
	}
}

func TestRouterBackendAliasesValidation(t *testing.T) {
	makeCfg := func(models []RouterBackendModelConfig) Config {
		cfg := validTestConfig()
		cfg.RouterBackend = RouterBackendConfig{
			Enabled:        true,
			BaseURL:        "http://127.0.0.1:8080",
			APIKey:         "secret",
			CacheKeySecret: "cache-secret",
			Models:         models,
		}
		return cfg
	}
	for _, badAlias := range []string{"default", "DEFAULT", "pool/team-a", " pool/team-a", "bad alias"} {
		cfg := makeCfg([]RouterBackendModelConfig{{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			Aliases:         []string{badAlias},
			MaxOutputTokens: 4096,
			ContextWindow:   8192,
		}})
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected alias %q to be rejected", badAlias)
		}
	}
	// Cross-model alias collision must be rejected.
	collide := makeCfg([]RouterBackendModelConfig{
		{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			Aliases:         []string{"shared-alias"},
			MaxOutputTokens: 4096,
			ContextWindow:   8192,
		},
		{
			ID:              "google/gemini-4-neon",
			UpstreamID:      "google/gemini-4-neon",
			Aliases:         []string{"shared-alias"},
			MaxOutputTokens: 4096,
			ContextWindow:   8192,
		},
	})
	if err := collide.Validate(); err == nil {
		t.Fatal("expected cross-model alias collision to be rejected")
	}
	// Cross-model normalized alias collision must also be rejected.
	normCollide := makeCfg([]RouterBackendModelConfig{
		{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			Aliases:         []string{"foo-4bit"},
			MaxOutputTokens: 4096,
			ContextWindow:   8192,
		},
		{
			ID:              "google/gemini-4-neon",
			UpstreamID:      "google/gemini-4-neon",
			Aliases:         []string{"foo-8bit"},
			MaxOutputTokens: 4096,
			ContextWindow:   8192,
		},
	})
	if err := normCollide.Validate(); err == nil {
		t.Fatal("expected cross-model normalized alias collision to be rejected")
	}
}

// TestLoadStoragePathIgnoresUnsetEnvSecrets: -import-db reads db_path from
// a config whose secrets are env: references to unset variables, while Load
// still fails closed on the same config.
func TestLoadStoragePathIgnoresUnsetEnvSecrets(t *testing.T) {
	const unset = "MP_TEST_LOADSTORAGEPATH_UNSET"
	t.Setenv(unset, "")
	body := `
listen:
  bind_address: 127.0.0.1
  port: 9443
public:
  base_url: https://api.malibu.tech
coordinator:
  buyer_url: http://127.0.0.1:8443
  operator_url: http://127.0.0.1:8444
  operator_key: "env:` + unset + `"
  service_token: "env:` + unset + `"
storage:
  driver: sqlite
  db_path: /data/gateway.db
auth:
  key_hash_secret: "env:` + unset + `"
  demo:
    signing_secret: "env:` + unset + `"
`
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadStoragePath(path)
	if err != nil || got != "/data/gateway.db" {
		t.Fatalf("LoadStoragePath = %q, %v", got, err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "env:"+unset) {
		t.Fatalf("Load must still fail on the unset secret: %v", err)
	}

	write := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "gateway.yaml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got, err := LoadStoragePath(write(t, "listen:\n  port: 1\n")); err != nil || got != Default().Storage.DBPath {
		t.Fatalf("default db_path: %q, %v", got, err)
	}
	if got, err := LoadStoragePath(write(t, "storage:\n  db_path: /x/g.db\n")); err != nil || got != "/x/g.db" {
		t.Fatalf("partial storage block keeps the default driver: %q, %v", got, err)
	}
	for body, want := range map[string]string{
		"storage:\n  db_path: \"\"\n":    "storage.db_path must be set",
		"storage:\n  driver: postgres\n": "storage.driver must be sqlite",
		"storage: [\n":                   "yaml",
	} {
		if _, err := LoadStoragePath(write(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: got %v, want %q", body, err, want)
		}
	}
	if _, err := LoadStoragePath(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestValidateRouterBackendSlotQueue(t *testing.T) {
	baseYAML := `
auth:
  key_hash: sha256
  demo:
    signing_secret: "fedcba9876543210fedcba9876543210"
  oauth:
    github:
      client_id: "id"
      client_secret: "secret"
coordinator:
  operator_key: "operator-key-0123456789abcdef"
  service_token: "service-token-0123456789abcdef"
router_backend:
  enabled: true
  base_url: "https://router.example.invalid"
  api_key: "secret"
  cache_key_secret: "cache-secret"
  models:
    - id: "qwen/qwen-4"
      upstream_id: "qwen/qwen-4"
      max_output_tokens: 4096
      context_window: 32768
`
	cfg, err := Load(writeTempConfig(t, baseYAML))
	if err != nil {
		t.Fatalf("default config: %v", err)
	}
	if cfg.RouterBackend.SlotQueueMaxWaitMs != 0 || cfg.RouterBackend.SlotQueueMaxDepth != 0 {
		t.Fatalf("slot queue must default off, got wait %d depth %d", cfg.RouterBackend.SlotQueueMaxWaitMs, cfg.RouterBackend.SlotQueueMaxDepth)
	}
	cases := []struct {
		extra, wantErr string
	}{
		{"  slot_queue_max_wait_ms: 2000\n  slot_queue_max_depth: 64\n", ""},
		{"  slot_queue_max_depth: 64\n", "must both be 0"},
		{"  slot_queue_max_wait_ms: 2000\n", "must both be 0"},
		{"  slot_queue_max_wait_ms: -1\n  slot_queue_max_depth: 1\n", "slot_queue_max_wait_ms must be in"},
		{"  slot_queue_max_wait_ms: 30001\n  slot_queue_max_depth: 1\n", "slot_queue_max_wait_ms must be in"},
		{"  slot_queue_max_wait_ms: 10\n  slot_queue_max_depth: 513\n", "slot_queue_max_depth must be in"},
		{"  slot_queue_max_wait_ms: 30000\n  slot_queue_max_depth: 512\n", ""},
		{"  slot_queue_max_wait_ms: 10\n  slot_queue_max_depth: -1\n", "slot_queue_max_depth must be in"},
	}
	for _, tc := range cases {
		raw := strings.Replace(baseYAML, "  models:\n", tc.extra+"  models:\n", 1)
		_, err := Load(writeTempConfig(t, raw))
		if tc.wantErr == "" && err != nil {
			t.Fatalf("%q: unexpected error %v", tc.extra, err)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Fatalf("%q: want error %q, got %v", tc.extra, tc.wantErr, err)
		}
	}
}

func TestCoordinatorPayoutTokenValidation(t *testing.T) {
	long := "0123456789abcdefABCDEFghijklmnop"
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"unset", func(c *Config) {}, ""},
		{"set", func(c *Config) { c.Coordinator.PayoutToken = long }, ""},
		{"short", func(c *Config) { c.Coordinator.PayoutToken = long[1:] }, "at least 32 bytes"},
		{"repetitive", func(c *Config) { c.Coordinator.PayoutToken = strings.Repeat("ab", MinPayoutTokenBytes) }, "too repetitive"},
		{"equal to support agent token", func(c *Config) {
			c.Support.AgentToken = long
			c.Coordinator.PayoutToken = long
		}, "coordinator.payout_token"},
		{"equal to key hash secret", func(c *Config) {
			c.Auth.KeyHashSecret = long
			c.Coordinator.PayoutToken = long
		}, "coordinator.payout_token"},
		{"equal to service token", func(c *Config) {
			c.Coordinator.ServiceToken = long
			c.Coordinator.PayoutToken = long + " "
		}, "must differ from coordinator.service_token"},
		{"equal to operator key", func(c *Config) {
			c.Coordinator.OperatorKey = long
			c.Coordinator.PayoutToken = long
		}, "must differ from coordinator.operator_key"},
		{"equal to admin key", func(c *Config) {
			c.Admin.OperatorKey = long
			c.Coordinator.PayoutToken = long
		}, "coordinator.payout_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validTestConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tc.wantErr)
			}
		})
	}
	cfg := validTestConfig()
	if got := cfg.Coordinator.PayoutRouteBearer(); got != cfg.Coordinator.ServiceToken {
		t.Fatalf("unset bearer = %q", got)
	}
	cfg.Coordinator.PayoutToken = " " + long + " "
	if got := cfg.Coordinator.PayoutRouteBearer(); got != long {
		t.Fatalf("set bearer = %q", got)
	}
}

func TestCoordinatorPayoutTokenOptionalEnv(t *testing.T) {
	cfg := validTestConfig()
	cfg.Coordinator.PayoutToken = "env:GW_TEST_PAYOUT_TOKEN_OPT"
	os.Unsetenv("GW_TEST_PAYOUT_TOKEN_OPT")
	if err := cfg.resolveEnv(); err == nil || !strings.Contains(err.Error(), "coordinator.payout_token references env:GW_TEST_PAYOUT_TOKEN_OPT but the environment variable is unset") {
		t.Fatalf("unset env: %v", err)
	}
	t.Setenv("GW_TEST_PAYOUT_TOKEN_OPT", "")
	cfg.Coordinator.PayoutToken = "env:GW_TEST_PAYOUT_TOKEN_OPT"
	if err := cfg.resolveEnv(); err != nil || cfg.Coordinator.PayoutToken != "" {
		t.Fatalf("empty env: err=%v token set=%v", err, cfg.Coordinator.PayoutToken != "")
	}
	long := strings.Repeat("q", MinPayoutTokenBytes)
	t.Setenv("GW_TEST_PAYOUT_TOKEN_OPT", long)
	cfg.Coordinator.PayoutToken = "env:GW_TEST_PAYOUT_TOKEN_OPT"
	if err := cfg.resolveEnv(); err != nil || cfg.Coordinator.PayoutToken != long {
		t.Fatalf("set env: err=%v", err)
	}
}

func TestInflightRequestBodyBytesAndDemandRetentionDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Limits.InflightRequestBodyBytes != 192<<20 {
		t.Fatalf("InflightRequestBodyBytes=%d want 192 MiB", cfg.Limits.InflightRequestBodyBytes)
	}
	if cfg.Storage.DemandRetentionHours != 24 {
		t.Fatalf("DemandRetentionHours=%d want 24", cfg.Storage.DemandRetentionHours)
	}
	for name, v := range map[string]int64{"below one body": validTestConfig().Limits.RequestBodyBytes - 1, "above 16 GiB": 16<<30 + 1} {
		bad := validTestConfig()
		bad.Limits.InflightRequestBodyBytes = v
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "inflight_request_body_bytes") {
			t.Fatalf("%s: Validate()=%v want inflight_request_body_bytes rejection", name, err)
		}
	}
}
