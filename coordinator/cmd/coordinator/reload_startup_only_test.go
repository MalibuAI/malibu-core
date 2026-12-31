package main

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
	"github.com/augstar/macprovider-coordinator/internal/tier2"
)

func reloadBaselineFor(t *testing.T, cfg config.Config) (string, config.Config) {
	t.Helper()
	path := writeReloadConfig(t, cfg)
	_, digests, err := config.LoadWithOverlayDigests(path, "")
	if err != nil {
		t.Fatalf("boot load: %v", err)
	}
	baseline, err := sighupReloadBaseline(path, "", digests)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	return path, baseline
}

func reloadCandidate(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	next, _, err := config.LoadForSIGHUPReloadWithOverlayDigests(writeReloadConfig(t, cfg), "")
	if err != nil {
		t.Fatalf("reload load: %v", err)
	}
	return next
}

func TestStartupOnlyConfigDrift(t *testing.T) {
	startup, _, _, _ := reloadTestServers(config.Default())
	_, baseline := reloadBaselineFor(t, startup)

	if got := startupOnlyConfigDrift(baseline, reloadCandidate(t, startup)); len(got) != 0 {
		t.Fatalf("unchanged file reports startup-only drift %v", got)
	}

	reloadable := startup
	reloadable.CoordinatorAdvertisedVersion.LatestBinaryVersion = "1.8.99"
	reloadable.Coordinator.CompatibilitySet = config.CompatibilitySetConfig{
		TargetID:   "Augustas11/macprovider:v1.8.4@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RevokedIDs: []string{"Augustas11/macprovider:v1.8.1@bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}
	reloadable.Routing.MinProviderThroughputTPS = 12
	reloadable.UnlimitedPlan.SalesEnabled = !startup.UnlimitedPlan.SalesEnabled
	reloadable.UnlimitedPlan.FairUseUnitsPerDay = 10_000_000
	reloadable.MemberTiers = config.MemberTiersConfig{
		Enabled:     true,
		DiscountBps: map[string]int{"starter": 500, "builder": 800, "pro": 1000, "max": 1200},
		Models:      []string{"deepseek/deepseek-v4.1-flash-1214"},
	}
	reloadable.Billing.CeilingRestatementEnabled = !startup.Billing.CeilingRestatementEnabled
	reloadable.Billing.RoutedRateCard = config.RoutedRateCard{
		"grok-4.7": {PromptCreditsPerMtok: 120000, CompletionCreditsPerMtok: 600000},
	}
	reloadable.Billing.MediaRateCard = config.MediaRateCard{
		"img-model": {
			Kind: config.MediaKindImage,
			Images: []config.MediaImageRate{
				{Size: "1024x1024", Quality: "standard", CreditsPerImage: 40000},
			},
		},
	}
	reloadable.Storage.RequestLogRetentionDays = startup.Storage.RequestLogRetentionDays + 1
	if got := startupOnlyConfigDrift(baseline, reloadCandidate(t, reloadable)); len(got) != 0 {
		t.Fatalf("reloadable edits report startup-only drift %v", got)
	}

	for _, tc := range []struct {
		name string
		edit func(*config.Config)
		want []string
	}{
		{"auth", func(c *config.Config) { c.Auth.OperatorKey = "ZYXWVUTSRQPONMLKJIHGFEDCBA987654" }, []string{"auth"}},
		{"onboarding", func(c *config.Config) { c.Onboarding.PostgresDSN = "postgres://onboarding.invalid/db" }, []string{"onboarding"}},
		{"listen", func(c *config.Config) { c.Listen.ProviderPort = c.Listen.ProviderPort + 1 }, []string{"listen"}},
		{"storage", func(c *config.Config) { c.Storage.DBPath = c.Storage.DBPath + ".other" }, []string{"storage"}},
		{"auth and onboarding", func(c *config.Config) {
			c.Auth.GatewayServiceToken = "0000000000000000aaaaaaaaaaaaaaaa"
			c.Onboarding.PostgresDSN = "postgres://onboarding.invalid/db"
		}, []string{"auth", "onboarding"}},
	} {
		next := startup
		tc.edit(&next)
		if got := startupOnlyConfigDrift(baseline, reloadCandidate(t, next)); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: drift = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSIGHUPReloadBaselineRejectsChangedBytes(t *testing.T) {
	startup, _, _, _ := reloadTestServers(config.Default())
	path := writeReloadConfig(t, startup)
	if _, err := sighupReloadBaseline(path, "", config.SourceDigests{ConfigSHA256: "not-the-boot-bytes"}); err == nil {
		t.Fatal("baseline accepted bytes boot did not apply")
	}
}

// A reload that also changes a startup-only section applies nothing, so the
// sighup applied event (whole-file proof for the ops gates) is never logged.
func TestReloadCoordinatorConfigRejectsStartupOnlySectionChange(t *testing.T) {
	defer tier2.ResetForTest()
	startup := config.Default()
	startup.CoordinatorAdvertisedVersion.LatestBinaryVersion = "1.8.12"
	startup, _, wsServer, buyerServer := reloadTestServers(startup)
	_, baseline := reloadBaselineFor(t, startup)
	reloadStartupOnlyBaseline.Store(&baseline)
	defer reloadStartupOnlyBaseline.Store(nil)
	server := httptest.NewServer(wsServer.Handler())
	defer server.Close()

	next := startup
	next.CoordinatorAdvertisedVersion.LatestBinaryVersion = "1.8.20"
	next.Auth.OperatorKey = "ZYXWVUTSRQPONMLKJIHGFEDCBA987654"
	reloadCoordinatorConfig(writeReloadConfig(t, next), "", startup.Tier2, zerolog.Nop(), wsServer, buyerServer, nil, nil, nil)
	if got := fetchReloadCompatibilityHealth(t, server.URL).RecommendedBinaryVersion; got != "1.8.12" {
		t.Fatalf("reload with an auth change applied latest_binary_version %q", got)
	}

	next.Auth.OperatorKey = startup.Auth.OperatorKey
	reloadCoordinatorConfig(writeReloadConfig(t, next), "", startup.Tier2, zerolog.Nop(), wsServer, buyerServer, nil, nil, nil)
	if got := fetchReloadCompatibilityHealth(t, server.URL).RecommendedBinaryVersion; got != "1.8.20" {
		t.Fatalf("reload without startup-only changes did not apply: %q", got)
	}
}

func TestReloadCoordinatorConfigAppliesUnlimitedPlan(t *testing.T) {
	defer tier2.ResetForTest()
	h := newPricingReloadHarness(t, config.Default().Rewards)
	h.store.SetUnlimitedPlanConfig(h.startup.UnlimitedPlan)
	_, baseline := reloadBaselineFor(t, h.startup)
	reloadStartupOnlyBaseline.Store(&baseline)
	defer reloadStartupOnlyBaseline.Store(nil)

	next := h.startup
	next.UnlimitedPlan.SalesEnabled = true
	next.UnlimitedPlan.FairUseUnitsPerDay = 9_000_000
	next.UnlimitedPlan.FairUseUnitsPerPeriod = 80_000_000
	reloadCoordinatorConfig(writeReloadConfig(t, next), "", h.startup.Tier2, zerolog.Nop(), h.ws, h.buyer, nil, nil, nil, h.store)

	now := time.Now().UTC()
	st, err := h.store.GetUnlimitedStatus(context.Background(), "acct_reload_unl", now)
	if err != nil {
		t.Fatalf("GetUnlimitedStatus: %v", err)
	}
	if st.FairUseUnitsPerDay != 9_000_000 || st.FairUseUnitsPerPeriod != 80_000_000 {
		t.Fatalf("reloaded unlimited limits not applied: %+v", st)
	}
	cat, err := h.store.UnlimitedPlanCatalogEntry(context.Background(), now)
	if err != nil {
		t.Fatalf("UnlimitedPlanCatalogEntry: %v", err)
	}
	if !cat.SalesEnabled {
		t.Fatalf("reloaded unlimited sales_enabled not applied: %+v", cat)
	}
}

func TestReloadCoordinatorConfigAppliesMediaRateCard(t *testing.T) {
	defer tier2.ResetForTest()
	h := newPricingReloadHarness(t, config.Default().Rewards)
	h.store.SetMediaRateCard(h.startup.Billing.MediaRateCard)
	_, baseline := reloadBaselineFor(t, h.startup)
	reloadStartupOnlyBaseline.Store(&baseline)
	defer reloadStartupOnlyBaseline.Store(nil)

	want := config.MediaRateCard{
		"img-model": {
			Kind: config.MediaKindImage,
			Images: []config.MediaImageRate{
				{Size: "1024x1024", Quality: "standard", CreditsPerImage: 40000},
			},
		},
	}
	next := h.startup
	next.Billing.MediaRateCard = want
	reloadCoordinatorConfig(writeReloadConfig(t, next), "", h.startup.Tier2, zerolog.Nop(), h.ws, h.buyer, nil, nil, nil, h.store)

	got := h.store.MediaRateCard()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reloaded media_rate_card = %+v, want %+v", got, want)
	}
}

// billing.slow_step_warn_ms is SIGHUP-reloadable: changing it, alone or
// together with the routed retention kill switch, is no startup-only drift.
func TestStartupOnlyConfigDriftAllowsSlowStepWarnMS(t *testing.T) {
	startup, _, _, _ := reloadTestServers(config.Default())
	_, baseline := reloadBaselineFor(t, startup)

	alone := startup
	alone.Billing.SlowStepWarnMS = startup.Billing.SlowStepWarnMS + 250
	if got := startupOnlyConfigDrift(baseline, reloadCandidate(t, alone)); len(got) != 0 {
		t.Fatalf("slow_step_warn_ms change reports startup-only drift %v", got)
	}
	both := alone
	both.Billing.RoutedRetention.Enabled = !startup.Billing.RoutedRetention.Enabled
	if got := startupOnlyConfigDrift(baseline, reloadCandidate(t, both)); len(got) != 0 {
		t.Fatalf("slow_step_warn_ms + routed_retention.enabled change reports startup-only drift %v", got)
	}
}

// A reload that changes billing.slow_step_warn_ms puts the new threshold in
// force, not only accepts it.
func TestReloadCoordinatorConfigAppliesSlowStepWarnMS(t *testing.T) {
	defer tier2.ResetForTest()
	before := sqliteutil.SlowStepThreshold()
	defer sqliteutil.SetSlowStepThreshold(before)
	startup, _, wsServer, buyerServer := reloadTestServers(config.Default())
	_, baseline := reloadBaselineFor(t, startup)
	reloadStartupOnlyBaseline.Store(&baseline)
	defer reloadStartupOnlyBaseline.Store(nil)
	sqliteutil.SetSlowStepThreshold(time.Duration(startup.Billing.SlowStepWarnMS) * time.Millisecond)

	next := startup
	next.Billing.SlowStepWarnMS = startup.Billing.SlowStepWarnMS + 750
	next.Billing.RoutedRetention.Enabled = !startup.Billing.RoutedRetention.Enabled
	reloadCoordinatorConfig(writeReloadConfig(t, next), "", startup.Tier2, zerolog.Nop(), wsServer, buyerServer, nil, nil, nil)
	if got, want := sqliteutil.SlowStepThreshold(), time.Duration(next.Billing.SlowStepWarnMS)*time.Millisecond; got != want {
		t.Fatalf("slow-step threshold after reload = %v, want %v", got, want)
	}
}
