package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Quota-refill email (malibu-core#208), gateway side: the one-click
// unsubscribe endpoint, the account's notification settings, and the wiring
// of the daily scheduler.

// identityEmailStore backfills a returning GitHub sign-in's verified email.
type identityEmailStore interface {
	UpdateIdentityEmailIfEmpty(ctx context.Context, provider, providerUserID, email string) (bool, error)
}

// identityEmailVerifiedStore marks a stored email the provider confirms.
type identityEmailVerifiedStore interface {
	MarkGitHubIdentityEmailVerified(ctx context.Context, providerUserID string, verifiedEmails []string) (bool, error)
}

// notificationPrefsStore reads and changes an account's mail settings.
type notificationPrefsStore interface {
	GetEmailNotificationPrefs(ctx context.Context, accountID string) (storage.EmailNotificationPrefs, error)
	SetQuotaRefillEnabled(ctx context.Context, accountID string, enabled bool, now time.Time) error
}

// identityByProviderStore finds an account's linked identity.
type identityByProviderStore interface {
	LookupAccountIdentityByProvider(ctx context.Context, accountID, provider string) (storage.AccountIdentity, error)
}

// identityProviderCreatedAtStore backfills missing OAuth account creation timestamps.
type identityProviderCreatedAtStore interface {
	UpdateIdentityProviderCreatedAtIfEmpty(ctx context.Context, provider, providerUserID string, createdAt time.Time) (bool, error)
}

// backfillIdentityEmail stores a returning OAuth user's verified email when
// none is on file, marks a stored GitHub email as verified when GitHub confirms
// it, and backfills provider_created_at_utc when absent. Identities created
// before these columns existed get both values here, which the Pass reputation
// gate needs. Best effort: a failure never affects the sign-in.
func (s *Server) backfillIdentityEmail(ctx context.Context, provider string, identity auth.OAuthIdentity) {
	if auth.DeliverableEmail(identity.Email) {
		if store, ok := s.store.(identityEmailStore); ok {
			if _, err := store.UpdateIdentityEmailIfEmpty(ctx, provider, identity.ProviderUserID, identity.Email); err != nil {
				slog.Warn("oauth identity email backfill failed", "provider", provider, "error", err)
			}
		}
	}
	if provider == "github" && len(identity.VerifiedEmails) > 0 {
		if store, ok := s.store.(identityEmailVerifiedStore); ok {
			if _, err := store.MarkGitHubIdentityEmailVerified(ctx, identity.ProviderUserID, identity.VerifiedEmails); err != nil {
				slog.Warn("oauth identity email verified backfill failed", "provider", provider, "error", err)
			}
		}
	}
	if !identity.ProviderCreatedAt.IsZero() {
		if store, ok := s.store.(identityProviderCreatedAtStore); ok {
			if _, err := store.UpdateIdentityProviderCreatedAtIfEmpty(ctx, provider, identity.ProviderUserID, identity.ProviderCreatedAt); err != nil {
				slog.Warn("oauth identity created_at backfill failed", "provider", provider, "error", err)
			}
		}
	}
}

// notificationsPaused reports whether buyers are shut out (all-public kill
// switch, buyer hold, or replication fence), when no refill email should go out.
func (s *Server) notificationsPaused() bool {
	s.mu.RLock()
	allPublic := s.cfg.KillSwitch.AllPublicAPI
	s.mu.RUnlock()
	return allPublic || s.buyerHoldActive() || s.ReplicationFenced()
}

// accountHasPaidFunding asks the coordinator whether the account ever paid
// in or holds credit (a Malibu Plan is a paid deposit). Wholesale accounts
// count as paid. Any coordinator error is returned, and the scheduler then
// skips the account.
func (s *Server) accountHasPaidFunding(ctx context.Context, accountID string) (bool, error) {
	if s.isWholesaleAccount(accountID) || isPrepaidAccount(accountID) || isInstantSignupAccount(accountID) {
		return true, nil
	}
	payload, err := s.fetchInternalPrepaidBalance(ctx, accountID)
	if err != nil {
		return false, err
	}
	return balanceShowsPaidFunding(payload)
}

// balanceShowsPaidFunding reads a coordinator balance answer for the
// refill email: an account that ever paid in (cumulative paid), holds or
// has held credit, or is in a payment dispute counts as paid. A body it
// cannot read is an error, so the account is skipped.
func balanceShowsPaidFunding(payload []byte) (bool, error) {
	_, positive, ok := parsePrepaidBalance(payload)
	if !ok {
		return false, errors.New("coordinator balance unreadable")
	}
	var r struct {
		Paid               json.RawMessage `json:"paid"`
		StripeFrozen       json.RawMessage `json:"stripe_dispute_frozen"`
		StripeClawbackOwed json.RawMessage `json:"stripe_clawback_owed_usd"`
	}
	if err := json.Unmarshal(payload, &r); err != nil {
		return false, errors.New("coordinator balance unreadable")
	}
	paid, okPaid := rawDecimal(r.Paid)
	frozen, okFrozen := rawBool(r.StripeFrozen)
	owed, okOwed := rawDecimal(r.StripeClawbackOwed)
	if !okPaid || !okFrozen || !okOwed {
		return false, errors.New("coordinator balance unreadable")
	}
	return positive || positiveDecimal(paid) || frozen || positiveDecimal(owed), nil
}

// RunQuotaRefillNotifier runs the daily quota-refill email scheduler until
// ctx ends. It returns at once when notifications are disabled.
func (s *Server) RunQuotaRefillNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled {
		return
	}
	store, ok := s.store.(notifications.Store)
	if !ok {
		slog.Error("quota refill email disabled: store does not support notifications")
		return
	}
	signer, err := notifications.NewTokenSigner(cfg.UnsubscribeHMACSecret)
	if err != nil {
		slog.Error("quota refill email disabled", "error", err)
		return
	}
	sender := notifications.ResendClient{
		APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun,
	}
	sched, err := notifications.NewScheduler(cfg, store, sender, signer, s.accountHasPaidFunding, s.notificationsPaused)
	if err != nil {
		slog.Error("quota refill email disabled", "error", err)
		return
	}
	// The candidate aggregate runs on the read-only handle when there is
	// one, off the single-connection writer the money path uses.
	if rs, ok := s.readStore().(notifications.CandidateStore); ok {
		sched.SetCandidateStore(rs)
	}
	sched.SetWriteGuard(s.EnterBackgroundWriter)
	slog.Info("quota refill email scheduler started", "dry_run", cfg.DryRun,
		"send_hour_utc", cfg.SendHourUTC, "send_minute_utc", cfg.SendMinuteUTC)
	sched.Run(ctx)
}

const (
	unlimitedZeroUsageTrialsPath = "/internal/plans/unlimited/zero-usage-trials"
	unlimitedEndingPeriodsPath   = "/internal/plans/unlimited/ending-periods"
	unlimitedLongWaitsPath       = "/internal/plans/unlimited/long-waits"
	planNonRenewalNoticesPath    = "/internal/plans/non-renewal-notices"
	passNonstopNoticesPath       = "/internal/plans/pass-nonstop-notices"
	passWaitlistNoticesPath      = "/internal/plans/pass-waitlist-notices"
	unlimitedNudgeMaxRespBytes   = 1 << 20

	// unlimitedRenewalReminderMinutes before the end the reminder goes out.
	unlimitedRenewalReminderMinutes = 3 * 24 * 60

	// unlimitedLongWaitMinutes is how far back the long-wait tip looks. A day
	// covers a pause until the next UTC day after a provider stop.
	unlimitedLongWaitMinutes = 24 * 60
)

// notificationPrefsReader is the read-only preference interface safe for
// s.readStore().
type notificationPrefsReader interface {
	GetEmailNotificationPrefs(ctx context.Context, accountID string) (storage.EmailNotificationPrefs, error)
}

type unlimitedTrialAccountStore interface {
	LookupAccount(ctx context.Context, accountID string) (storage.Account, error)
}

// RunUnlimitedTrialNudgeNotifier runs the 2-hour zero-usage Unlimited Plan
// trial setup email poller until ctx ends. Returns at once when notifications
// are disabled or unlimited_trial_nudge_disabled is true.
func (s *Server) RunUnlimitedTrialNudgeNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.UnlimitedTrialNudgeDisabled {
		return
	}
	s.runUnlimitedMail(ctx, "unlimited trial nudge", func(store notifications.UnlimitedNudgeStore, sender notifications.Sender, signer *notifications.TokenSigner, lookup notifications.TrialRecipientLookup) (*notifications.UnlimitedNudgeRunner, error) {
		return notifications.NewUnlimitedNudgeRunner(cfg, store, sender, signer, s.fetchZeroUsageUnlimitedTrials, lookup, s.notificationsPaused)
	})
}

// RunUnlimitedRenewalReminder emails buyers whose Unlimited period ends within
// three days and does not renew by itself, until ctx ends. Returns at once when
// notifications are disabled or unlimited_renewal_reminder_disabled is true.
func (s *Server) RunUnlimitedRenewalReminder(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.UnlimitedRenewalReminderDisabled {
		return
	}
	s.runUnlimitedMail(ctx, "unlimited renewal reminder", func(store notifications.UnlimitedNudgeStore, sender notifications.Sender, signer *notifications.TokenSigner, lookup notifications.TrialRecipientLookup) (*notifications.UnlimitedNudgeRunner, error) {
		return notifications.NewUnlimitedRenewalReminderRunner(cfg, store, sender, signer, s.fetchUnlimitedEndingPeriods, lookup, s.notificationsPaused)
	})
}

// RunUnlimitedLongWaitTip emails paid subscribers whose slow-lane requests had
// a long wait about PAYG overflow, until ctx ends. Returns at once when
// notifications are disabled or unlimited_long_wait_tip_disabled is true.
func (s *Server) RunUnlimitedLongWaitTip(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.UnlimitedLongWaitTipDisabled {
		return
	}
	s.runUnlimitedMail(ctx, "unlimited long wait tip", func(store notifications.UnlimitedNudgeStore, sender notifications.Sender, signer *notifications.TokenSigner, lookup notifications.TrialRecipientLookup) (*notifications.UnlimitedNudgeRunner, error) {
		return notifications.NewUnlimitedLongWaitTipRunner(cfg, store, sender, signer, s.fetchUnlimitedLongWaits, lookup, s.notificationsPaused)
	})
}

// runUnlimitedMail builds and runs one Unlimited Plan email poller.
func (s *Server) runUnlimitedMail(ctx context.Context, name string, build func(notifications.UnlimitedNudgeStore, notifications.Sender, *notifications.TokenSigner, notifications.TrialRecipientLookup) (*notifications.UnlimitedNudgeRunner, error)) {
	cfg := s.cfg.Notifications
	store, ok := s.store.(notifications.UnlimitedNudgeStore)
	if !ok {
		slog.Error(name + " disabled: store does not support notifications")
		return
	}
	signer, err := notifications.NewTokenSigner(cfg.UnsubscribeHMACSecret)
	if err != nil {
		slog.Error(name+" disabled", "error", err)
		return
	}
	sender := notifications.ResendClient{
		APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun,
	}
	runner, err := build(store, sender, signer, func(ctx context.Context, accountID string) (notifications.TrialRecipient, error) {
		return s.lookupUnlimitedTrialRecipient(ctx, accountID, false)
	})
	if err != nil {
		slog.Error(name+" disabled", "error", err)
		return
	}
	runner.SetPrimaryLookup(func(ctx context.Context, accountID string) (notifications.TrialRecipient, error) {
		return s.lookupUnlimitedTrialRecipient(ctx, accountID, true)
	})
	runner.SetWriteGuard(s.EnterBackgroundWriter)
	slog.Info(name+" poller started", "dry_run", cfg.DryRun, "poll", runner.PollInterval())
	runner.Run(ctx)
}

func (s *Server) fetchZeroUsageUnlimitedTrials(ctx context.Context, minAgeMinutes, maxAgeMinutes int, afterID int64, limit int) ([]notifications.ZeroUsageTrial, error) {
	q := url.Values{}
	q.Set("min_age_minutes", strconv.Itoa(minAgeMinutes))
	q.Set("max_age_minutes", strconv.Itoa(maxAgeMinutes))
	var out struct {
		Trials []notifications.ZeroUsageTrial `json:"trials"`
	}
	err := s.fetchUnlimitedMailPage(ctx, unlimitedZeroUsageTrialsPath, q, afterID, limit, &out)
	return out.Trials, err
}

func (s *Server) fetchUnlimitedEndingPeriods(ctx context.Context, afterID int64, limit int) ([]notifications.UnlimitedEndingPeriod, error) {
	q := url.Values{}
	q.Set("within_minutes", strconv.Itoa(unlimitedRenewalReminderMinutes))
	var out struct {
		Periods []notifications.UnlimitedEndingPeriod `json:"periods"`
	}
	err := s.fetchUnlimitedMailPage(ctx, unlimitedEndingPeriodsPath, q, afterID, limit, &out)
	return out.Periods, err
}

func (s *Server) fetchUnlimitedLongWaits(ctx context.Context, afterID int64, limit int) ([]notifications.UnlimitedLongWait, error) {
	q := url.Values{}
	q.Set("within_minutes", strconv.Itoa(unlimitedLongWaitMinutes))
	var out struct {
		Waits []notifications.UnlimitedLongWait `json:"waits"`
	}
	err := s.fetchUnlimitedMailPage(ctx, unlimitedLongWaitsPath, q, afterID, limit, &out)
	return out.Waits, err
}

// fetchUnlimitedMailPage reads one page of an internal Unlimited Plan listing.
// It uses the same buyer base URL and internal bearer secret as
// proxyInternalPlansRoute (plans.go).
func (s *Server) fetchUnlimitedMailPage(ctx context.Context, path string, q url.Values, afterID int64, limit int, out any) error {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	token := s.cfg.Coordinator.UpstreamCoordinatorBearer()
	if s.client == nil || base == "" || token == "" {
		return errors.New("coordinator " + path + " unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	q.Set("limit", strconv.Itoa(limit))
	if afterID > 0 {
		q.Set("after_id", strconv.FormatInt(afterID, 10))
	}
	upReq, err := newInternalUpstreamRequest(reqCtx, http.MethodGet, base+path+"?"+q.Encode(), path, nil)
	if err != nil {
		return err
	}
	upReq.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.client.Do(upReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return errors.New("coordinator " + path + " status " + strconv.Itoa(resp.StatusCode))
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, unlimitedNudgeMaxRespBytes+1))
	if err != nil || len(payload) > unlimitedNudgeMaxRespBytes {
		return errors.New("coordinator " + path + " response unreadable")
	}
	return json.Unmarshal(payload, out)
}

func (s *Server) lookupUnlimitedTrialRecipient(ctx context.Context, accountID string, usePrimary bool) (notifications.TrialRecipient, error) {
	src := s.readStore()
	if usePrimary || src == nil {
		src = s.store
	}
	acctStore, ok := src.(unlimitedTrialAccountStore)
	if !ok && !usePrimary {
		acctStore, ok = s.store.(unlimitedTrialAccountStore)
	}
	if !ok {
		return notifications.TrialRecipient{}, errors.New("account lookup unavailable")
	}
	acct, err := acctStore.LookupAccount(ctx, accountID)
	if errors.Is(err, storage.ErrNotFound) {
		return notifications.TrialRecipient{Eligible: false}, nil
	}
	if err != nil {
		return notifications.TrialRecipient{}, err
	}
	if acct.Status != "active" {
		return notifications.TrialRecipient{Eligible: false}, nil
	}

	prefsStore, ok := src.(notificationPrefsReader)
	if !ok && !usePrimary {
		prefsStore, ok = s.store.(notificationPrefsReader)
	}
	if !ok {
		return notifications.TrialRecipient{}, errors.New("notification prefs lookup unavailable")
	}
	prefs, err := prefsStore.GetEmailNotificationPrefs(ctx, accountID)
	if err != nil {
		return notifications.TrialRecipient{}, err
	}
	if !prefs.QuotaRefillEnabled {
		return notifications.TrialRecipient{Eligible: false}, nil
	}

	idStore, ok := src.(identityByProviderStore)
	if !ok && !usePrimary {
		idStore, ok = s.store.(identityByProviderStore)
	}
	if !ok {
		return notifications.TrialRecipient{}, errors.New("identity lookup unavailable")
	}
	for _, provider := range buyerEmailProviders {
		identity, err := idStore.LookupAccountIdentityByProvider(ctx, accountID, provider)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return notifications.TrialRecipient{}, err
		}
		if auth.DeliverableEmail(identity.Email) {
			return notifications.TrialRecipient{Email: identity.Email, Eligible: true}, nil
		}
	}
	return notifications.TrialRecipient{Eligible: false}, nil
}

const (
	recentPaymentEventsPath   = "/internal/billing/recent-payment-events"
	paymentEmailsMaxRespBytes = 1 << 20
)

type paymentEmailClaimReaderStore interface {
	HasPaymentEmail(ctx context.Context, eventID, template string, now time.Time) (bool, error)
}

// RunPaymentEmailNotifier runs the transactional payment confirmation email
// poller until ctx ends. Returns at once when notifications are disabled or
// payment_emails_disabled is true.
func (s *Server) RunPaymentEmailNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.PaymentEmailsDisabled {
		return
	}
	s.runTransactionalMail(ctx, "payment confirmation", func(store notifications.PaymentEmailStore, sender notifications.Sender, lookup notifications.PaymentRecipientLookup) (*notifications.PaymentEmailRunner, error) {
		return notifications.NewPaymentEmailRunner(cfg, store, sender, s.fetchRecentPaymentEvents, lookup, s.notificationsPaused)
	})
}

// RunPlanNonRenewalNotifier emails customers whose plan Malibu does not renew,
// before the period ends, until ctx ends. Returns at once when notifications
// are disabled or plan_non_renewal_disabled is true.
func (s *Server) RunPlanNonRenewalNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.PlanNonRenewalDisabled {
		return
	}
	s.runTransactionalMail(ctx, "plan non-renewal", func(store notifications.PaymentEmailStore, sender notifications.Sender, lookup notifications.PaymentRecipientLookup) (*notifications.PaymentEmailRunner, error) {
		return notifications.NewPlanNonRenewalRunner(cfg, store, sender, s.fetchPlanNonRenewalNotices, lookup, s.notificationsPaused)
	})
}

func (s *Server) fetchPlanNonRenewalNotices(ctx context.Context, afterID int64, limit int) ([]notifications.PlanNonRenewalNotice, error) {
	var out struct {
		Notices []notifications.PlanNonRenewalNotice `json:"notices"`
	}
	err := s.fetchUnlimitedMailPage(ctx, planNonRenewalNoticesPath, url.Values{}, afterID, limit, &out)
	return out.Notices, err
}

// RunPassNonstopNotifier emails customers whose Pass was slowed because of
// nonstop use, until ctx ends. Returns at once when notifications are disabled
// or pass_nonstop_disabled is true.
func (s *Server) RunPassNonstopNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.PassNonstopDisabled {
		return
	}
	s.runTransactionalMail(ctx, "pass nonstop", func(store notifications.PaymentEmailStore, sender notifications.Sender, lookup notifications.PaymentRecipientLookup) (*notifications.PaymentEmailRunner, error) {
		log, ok := s.store.(interface {
			PaymentEmailSent(ctx context.Context, eventID, template string) (bool, error)
		})
		if !ok {
			return nil, errors.New("store does not report sent emails")
		}
		warnings := notifications.PassNonstopWarnings{Sent: log.PaymentEmailSent, Report: s.reportPassNonstopWarning}
		return notifications.NewPassNonstopRunner(cfg, store, sender, s.fetchPassNonstopNotices, warnings, lookup, s.notificationsPaused)
	})
}

func (s *Server) fetchPassNonstopNotices(ctx context.Context, afterID int64, limit int) ([]notifications.PassNonstopNotice, error) {
	var out struct {
		Notices []notifications.PassNonstopNotice `json:"notices"`
	}
	err := s.fetchUnlimitedMailPage(ctx, passNonstopNoticesPath, url.Values{}, afterID, limit, &out)
	return out.Notices, err
}

// reportPassNonstopWarning tells the coordinator that the slowdown email of
// notice id was sent.
func (s *Server) reportPassNonstopWarning(ctx context.Context, id int64) error {
	base, token := strings.TrimRight(s.coordinatorBuyerURL(), "/"), s.cfg.Coordinator.UpstreamCoordinatorBearer()
	if s.client == nil || base == "" || token == "" {
		return errors.New("coordinator " + passNonstopNoticesPath + " unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	req, err := newInternalUpstreamRequest(reqCtx, http.MethodPost, base+passNonstopNoticesPath, passNonstopNoticesPath, []byte(`{"id":`+strconv.FormatInt(id, 10)+`}`))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return errors.New("coordinator " + passNonstopNoticesPath + " status " + strconv.Itoa(resp.StatusCode))
	}
	return nil
}

// RunPassWaitlistNotifier emails people on the Pass waitlist until ctx ends.
// Returns at once when notifications are disabled or pass_waitlist_disabled is
// true.
func (s *Server) RunPassWaitlistNotifier(ctx context.Context) {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || cfg.PassWaitlistDisabled {
		return
	}
	// A seat to buy is urgent, so its emails do not wait behind the others.
	var wg sync.WaitGroup
	for _, kind := range []string{"sale", "other"} {
		wg.Go(func() {
			s.runTransactionalMail(ctx, "pass waitlist "+kind, func(store notifications.PaymentEmailStore, sender notifications.Sender, lookup notifications.PaymentRecipientLookup) (*notifications.PaymentEmailRunner, error) {
				return notifications.NewPassWaitlistRunner(cfg, store, sender, s.passWaitlistNoticesFetcher(kind), s.checkPassWaitlist, lookup, s.notificationsPaused)
			})
		})
	}
	wg.Go(func() { s.runPassWaitlistChecks(ctx) })
	wg.Wait()
}

const (
	passWaitlistCheckDelay = time.Minute
	passWaitlistCheckEvery = 6 * time.Hour
	passWaitlistCheckRetry = 10 * time.Minute
	passWaitlistCheckPause = 200 * time.Millisecond
)

// runPassWaitlistChecks looks again at everyone who waits without a number: a
// GitHub account gets older, and pay-as-you-go use grows.
func (s *Server) runPassWaitlistChecks(ctx context.Context) {
	wait := passWaitlistCheckDelay
	for sleepContext(ctx, wait) {
		n, err := s.checkPassWaitlistAll(ctx, passWaitlistCheckPause)
		if err != nil && ctx.Err() == nil {
			slog.Warn("pass waitlist: checks stopped", "checked", n, "error", err)
		}
		wait = passWaitlistCheckWait(n, err)
	}
}

// passWaitlistCheckWait tries again soon when the round did not finish, or when
// it found nobody, as while the line is off.
func passWaitlistCheckWait(checked int, err error) time.Duration {
	if err != nil || checked == 0 {
		return passWaitlistCheckRetry
	}
	return passWaitlistCheckEvery
}

func (s *Server) checkPassWaitlistAll(ctx context.Context, pause time.Duration) (int, error) {
	const limit = 100
	fetch, n, failed, afterID := s.passWaitlistNoticesFetcher("check"), 0, 0, int64(0)
	for {
		page, err := fetch(ctx, afterID, limit)
		if err != nil {
			return n, err
		}
		for _, p := range page {
			if s.notificationsPaused() {
				return n, errors.New("service paused")
			}
			if !sleepContext(ctx, pause) {
				return n, ctx.Err()
			}
			if !s.checkPassWaitlist(ctx, p.AccountID) {
				failed++
			}
			n, afterID = n+1, max(afterID, p.ID)
		}
		if len(page) < limit {
			// A few accounts that cannot be checked do not repeat the whole round.
			if failed*2 > n {
				return n, fmt.Errorf("%d of %d checks failed", failed, n)
			}
			return n, nil
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Server) passWaitlistNoticesFetcher(kind string) notifications.PassWaitlistFetcher {
	return func(ctx context.Context, afterID int64, limit int) ([]notifications.PassWaitlistNotice, error) {
		var out struct {
			Notices []notifications.PassWaitlistNotice `json:"notices"`
		}
		err := s.fetchUnlimitedMailPage(ctx, passWaitlistNoticesPath, url.Values{"kind": {kind}}, afterID, limit, &out)
		return out.Notices, err
	}
}

// runTransactionalMail builds and runs one transactional email poller.
func (s *Server) runTransactionalMail(ctx context.Context, name string, build func(notifications.PaymentEmailStore, notifications.Sender, notifications.PaymentRecipientLookup) (*notifications.PaymentEmailRunner, error)) {
	cfg := s.cfg.Notifications
	store, ok := s.store.(notifications.PaymentEmailStore)
	if !ok {
		slog.Error(name + " emails disabled: store does not support payment email log")
		return
	}
	sender := notifications.ResendClient{
		APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun,
	}
	runner, err := build(store, sender, func(ctx context.Context, accountID string) (notifications.PaymentRecipient, error) {
		return s.lookupPaymentRecipient(ctx, accountID, false)
	})
	if err != nil {
		slog.Error(name+" emails disabled", "error", err)
		return
	}
	// Use readStore for the cheap claim pre-filter (falls back to primary).
	if cr, ok := s.readStore().(paymentEmailClaimReaderStore); ok {
		runner.SetClaimReader(cr.HasPaymentEmail)
	} else if cr, ok := s.store.(paymentEmailClaimReaderStore); ok {
		runner.SetClaimReader(cr.HasPaymentEmail)
	}
	runner.SetPrimaryLookup(func(ctx context.Context, accountID string) (notifications.PaymentRecipient, error) {
		return s.lookupPaymentRecipient(ctx, accountID, true)
	})
	runner.SetWriteGuard(s.EnterBackgroundWriter)
	slog.Info(name+" email poller started", "dry_run", cfg.DryRun, "poll", runner.PollInterval())
	runner.Run(ctx)
}

func (s *Server) fetchRecentPaymentEvents(ctx context.Context, maxAgeMinutes, limit int, afterTS, afterEventID string) ([]notifications.PaymentEvent, error) {
	base, token := strings.TrimRight(s.coordinatorBuyerURL(), "/"), s.cfg.Coordinator.UpstreamCoordinatorBearer()
	if s.client == nil || base == "" || token == "" {
		return nil, errors.New("coordinator recent payment events unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	q := url.Values{"max_age_minutes": {strconv.Itoa(maxAgeMinutes)}, "limit": {strconv.Itoa(limit)}}
	if afterTS != "" && afterEventID != "" {
		q.Set("after_ts", afterTS)
		q.Set("after_event_id", afterEventID)
	}
	upReq, err := newInternalUpstreamRequest(reqCtx, http.MethodGet, base+recentPaymentEventsPath+"?"+q.Encode(), recentPaymentEventsPath, nil)
	if err != nil {
		return nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.client.Do(upReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, errors.New("coordinator recent payment events status " + strconv.Itoa(resp.StatusCode))
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, paymentEmailsMaxRespBytes+1))
	if err != nil || len(payload) > paymentEmailsMaxRespBytes {
		return nil, errors.New("coordinator recent payment events response unreadable")
	}
	var out struct {
		Events []notifications.PaymentEvent `json:"events"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, err
	}
	return out.Events, nil
}

// lookupPaymentRecipient ignores quota_refill_enabled (transactional emails).
func (s *Server) lookupPaymentRecipient(ctx context.Context, accountID string, usePrimary bool) (notifications.PaymentRecipient, error) {
	src := s.readStore()
	if usePrimary || src == nil {
		src = s.store
	}
	acctStore, ok := src.(unlimitedTrialAccountStore)
	if !ok && !usePrimary {
		acctStore, ok = s.store.(unlimitedTrialAccountStore)
	}
	if !ok {
		return notifications.PaymentRecipient{}, errors.New("account lookup unavailable")
	}
	acct, err := acctStore.LookupAccount(ctx, accountID)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && acct.Status != "active") {
		return notifications.PaymentRecipient{}, nil
	}
	if err != nil {
		return notifications.PaymentRecipient{}, err
	}
	idStore, ok := src.(identityByProviderStore)
	if !ok && !usePrimary {
		idStore, ok = s.store.(identityByProviderStore)
	}
	if !ok {
		return notifications.PaymentRecipient{}, errors.New("identity lookup unavailable")
	}
	for _, provider := range buyerEmailProviders {
		id, err := idStore.LookupAccountIdentityByProvider(ctx, accountID, provider)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return notifications.PaymentRecipient{}, err
		}
		if auth.DeliverableEmail(id.Email) {
			return notifications.PaymentRecipient{Email: id.Email, Eligible: true}, nil
		}
	}
	return notifications.PaymentRecipient{NoEmail: true}, nil
}

// unsubscribeBodyLimit bounds the RFC 8058 POST body
// ("List-Unsubscribe=One-Click").
const unsubscribeBodyLimit = 1 << 10

// handleNotificationsUnsubscribe serves GET and POST
// /v1/notifications/unsubscribe?token=...
//
// POST unsubscribes: it is the RFC 8058 one-click request a mail client
// sends from the List-Unsubscribe header, and the button on the GET page.
// GET (the footer link) changes nothing: mail-security scanners and link
// prefetchers open every link in a message, so it only shows a page whose
// button POSTs. POST is idempotent. A bad, tampered or expired token gets one
// generic 400 that says nothing about the account.
func (s *Server) handleNotificationsUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, unsubscribeBodyLimit))
	}
	setNoStoreHeaders(w.Header())
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := r.URL.Query().Get("token")
	signer, err := notifications.NewTokenSigner(s.cfg.Notifications.UnsubscribeHMACSecret)
	if err != nil {
		s.writeUnsubscribeResult(w, r, http.StatusBadRequest, "")
		return
	}
	accountID, err := signer.Verify(token, s.now())
	if err != nil {
		s.writeUnsubscribeResult(w, r, http.StatusBadRequest, "")
		return
	}
	if r.Method == http.MethodGet {
		s.writeUnsubscribeResult(w, r, http.StatusOK, token)
		return
	}
	store, ok := s.store.(notificationPrefsStore)
	if !ok {
		s.writeUnsubscribeResult(w, r, http.StatusServiceUnavailable, "")
		return
	}
	if err := store.SetQuotaRefillEnabled(r.Context(), accountID, false, s.now()); err != nil {
		slog.Warn("email unsubscribe failed", "error", err)
		s.writeUnsubscribeResult(w, r, http.StatusServiceUnavailable, "")
		return
	}
	s.writeUnsubscribeResult(w, r, http.StatusOK, "")
}

// writeUnsubscribeResult answers a mail client's one-click POST in plain
// text and a browser (GET, or the page's form POST, which accepts HTML) with
// the branded page. confirmToken, set only for a valid GET, renders the
// confirm button instead of a result.
func (s *Server) writeUnsubscribeResult(w http.ResponseWriter, r *http.Request, status int, confirmToken string) {
	h := w.Header()
	if r.Method == http.MethodPost && !strings.Contains(r.Header.Get("Accept"), "text/html") {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		switch status {
		case http.StatusOK:
			_, _ = io.WriteString(w, "unsubscribed\n")
		case http.StatusBadRequest:
			_, _ = io.WriteString(w, "invalid or expired link\n")
		default:
			_, _ = io.WriteString(w, "try again later\n")
		}
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; img-src https://malibu.tech; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	title, body, form := "You're unsubscribed", "You will no longer get reminder, tip or daily free-quota emails from Malibu. Your account and API keys are unchanged.", ""
	switch {
	case status == http.StatusOK && confirmToken != "":
		title, body = "Stop Malibu email reminders?", "You will no longer get reminder, tip or daily free-quota emails from Malibu. Your account and API keys are unchanged."
		form = `<form method="post" action="` + html.EscapeString(notifications.UnsubscribePath+"?token="+url.QueryEscape(confirmToken)) + `" style="margin:24px 0 0 0;">` +
			`<button type="submit" style="background-color:#F76B57;color:#FAFBFF;border:0;border-radius:10px;padding:13px 22px;font-size:14px;font-weight:700;font-family:inherit;cursor:pointer;">Unsubscribe</button></form>`
	case status == http.StatusOK:
	case status == http.StatusBadRequest:
		title, body = "This link is invalid or expired", "Unsubscribe links work for 90 days. Use the link in a recent email."
	default:
		title, body = "Something went wrong", "We could not update your email settings. Please try the link again in a few minutes."
	}
	_, _ = io.WriteString(w, strings.NewReplacer("{{Title}}", title, "{{Body}}", body, "{{Form}}", form).Replace(unsubscribePageHTML))
}

// unsubscribePageHTML is the unsubscribe page: an Ocean Night card on the
// email canvas color. {{Title}} and {{Body}} are fixed server strings;
// {{Form}} is empty or the confirm button with the escaped token.
const unsubscribePageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex">
<title>{{Title}} - Malibu</title>
</head>
<body style="margin:0;padding:0;background-color:#F3F6F8;font-family:'Hanken Grotesk',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;-webkit-font-smoothing:antialiased;">
<div style="max-width:480px;margin:64px auto;padding:0 16px;">
<div style="background-color:#143A45;border-radius:16px;padding:32px;">
<div style="display:flex;align-items:center;margin-bottom:24px;">
<img src="https://malibu.tech/logo-mark-white.png" width="26" height="26" alt="Malibu" style="display:block;border:0;width:26px;height:26px;margin-right:10px;">
<span style="font-size:20px;font-weight:700;letter-spacing:-0.02em;color:#FAFBFF;line-height:1;">Malibu<span style="display:inline-block;width:5px;height:5px;background-color:#F76B57;margin-left:2px;vertical-align:baseline;"></span></span>
</div>
<h1 style="margin:0 0 10px 0;font-size:24px;line-height:1.25;font-weight:700;color:#FAFBFF;letter-spacing:-0.02em;">{{Title}}</h1>
<p style="margin:0;font-size:15px;line-height:1.55;color:#B8D0D8;">{{Body}}</p>
{{Form}}
</div>
</div>
</body>
</html>
`

// notificationSettingsBodyLimit bounds PATCH /v1/account/notifications.
const notificationSettingsBodyLimit = 4 << 10

// handleAccountNotifications serves GET and PATCH /v1/account/notifications
// for the bearer key's account. The response says whether an address is on
// file but never returns the address itself.
func (s *Server) handleAccountNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		w.Header().Set("Allow", "GET, PATCH")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	store, ok := s.store.(notificationPrefsStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "notification_settings_unavailable", "Notification settings are unavailable")
		return
	}
	if r.Method == http.MethodPatch {
		var req struct {
			QuotaRefillEnabled *bool `json:"quota_refill_enabled"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, notificationSettingsBodyLimit))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.QuotaRefillEnabled == nil {
			drainIfMaxBytesExceeded(w, r, err, notificationSettingsBodyLimit+1)
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_notification_settings", "Body must be {\"quota_refill_enabled\": true|false}")
			return
		}
		if err := store.SetQuotaRefillEnabled(r.Context(), validation.AccountID, *req.QuotaRefillEnabled, s.now()); err != nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "notification_settings_unavailable", "Notification settings are unavailable")
			return
		}
	}
	prefs, err := store.GetEmailNotificationPrefs(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "notification_settings_unavailable", "Notification settings are unavailable")
		return
	}
	emailOnFile := false
	if idStore, ok := s.store.(identityByProviderStore); ok {
		for _, provider := range []string{"github", "google", "apple", "email"} {
			identity, err := idStore.LookupAccountIdentityByProvider(r.Context(), validation.AccountID, provider)
			if err == nil {
				if auth.DeliverableEmail(identity.Email) {
					emailOnFile = true
					break
				}
			} else if !errors.Is(err, storage.ErrNotFound) {
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "notification_settings_unavailable", "Notification settings are unavailable")
				return
			}
		}
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"quota_refill_enabled": prefs.QuotaRefillEnabled,
		"email_on_file":        emailOnFile,
	})
}
