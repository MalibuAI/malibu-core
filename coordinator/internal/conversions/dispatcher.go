package conversions

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
	"github.com/rs/zerolog"
)

// OutboxStore is the billing.Store surface used by Dispatcher.
type OutboxStore interface {
	ClaimDueAdConversionOutbox(ctx context.Context, now time.Time, leaseDuration time.Duration, limit, maxAttempts int, providers []string) ([]billing.AdConversionEvent, string, error)
	MarkAdConversionSent(ctx context.Context, id int64, leaseToken string, now time.Time) error
	MarkAdConversionRetryOrDead(ctx context.Context, id int64, leaseToken, errMsg string, permanent bool, nextAttemptAt time.Time, maxAttempts int, now time.Time) error
	ReleaseAdConversionClaim(ctx context.Context, id int64, leaseToken string, now time.Time) error
}

// Dispatcher asynchronously delivers queued server-side ad conversions with
// lease fencing, bounded retries, and exponential backoff.
type Dispatcher struct {
	cfg        Config
	store      OutboxStore
	logger     zerolog.Logger
	httpClient *http.Client
	now        func() time.Time

	tokenMu              sync.Mutex
	mu                   sync.Mutex
	cachedGoogleToken    string
	cachedGoogleExpiry   time.Time
	cachedGoogleErr      string
	cachedGoogleErrUntil time.Time
}

func NewDispatcher(cfg Config, store OutboxStore, logger zerolog.Logger) *Dispatcher {
	timeout := cfg.httpTimeout()
	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs for each address actually dialed, after DNS resolution,
		// so internal hostnames or DNS rebinding cannot reach non-public IPs.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !webhook.PublicAddr(ap.Addr()) {
				return webhook.ErrBlockedAddress
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		MaxIdleConns:           8,
		IdleConnTimeout:        30 * time.Second,
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	if cfg.GoogleValidateOnly {
		logger.Warn().Msg("ad conversions: google_validate_only is enabled; dry-run HTTP 200 responses mark outbox rows sent without recording conversions")
	}
	return &Dispatcher{
		cfg:    cfg,
		store:  store,
		logger: logger,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: time.Now,
	}
}

func (d *Dispatcher) Run(ctx context.Context) {
	if !d.cfg.AnyEnabled() || d.store == nil || ctx.Err() != nil {
		return
	}
	ticker := time.NewTicker(d.cfg.pollInterval())
	defer ticker.Stop()
	d.DispatchOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.DispatchOnce(ctx)
		}
	}
}

func backoffDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > 10 {
		shift = 10
	}
	delay := time.Duration(30<<shift) * time.Second
	if delay > time.Hour {
		delay = time.Hour
	}
	return delay
}

func (d *Dispatcher) DispatchOnce(ctx context.Context) {
	providers := d.cfg.EnabledProviders()
	if len(providers) == 0 || d.store == nil || ctx.Err() != nil {
		return
	}
	now := d.now().UTC()
	rows, leaseToken, err := d.store.ClaimDueAdConversionOutbox(ctx, now, d.cfg.leaseTTL(), d.cfg.batchSize(), d.cfg.maxAttempts(), providers)
	if err != nil {
		d.logger.Warn().Err(err).Msg("ad conversions: claim due outbox failed")
		return
	}
	for i, ev := range rows {
		if ctx.Err() != nil {
			d.releaseRemaining(ctx, rows[i:], leaseToken)
			return
		}
		var (
			permanent bool
			sendErr   error
		)
		switch ev.Provider {
		case ProviderMeta:
			_, permanent, sendErr = d.sendMeta(ctx, []byte(ev.PayloadJSON))
		case ProviderReddit:
			_, permanent, sendErr = d.sendReddit(ctx, []byte(ev.PayloadJSON))
		case ProviderGoogle:
			_, permanent, sendErr = d.sendGoogle(ctx, []byte(ev.PayloadJSON))
		default:
			permanent, sendErr = true, fmt.Errorf("unknown_provider")
		}

		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		finNow := d.now().UTC()
		if sendErr != nil && ctx.Err() != nil {
			_ = d.store.ReleaseAdConversionClaim(writeCtx, ev.ID, leaseToken, finNow)
			cancel()
			d.releaseRemaining(ctx, rows[i+1:], leaseToken)
			return
		}
		if sendErr == nil {
			if err := d.store.MarkAdConversionSent(writeCtx, ev.ID, leaseToken, finNow); err != nil {
				d.logger.Warn().Err(err).Int64("outbox_id", ev.ID).Str("provider", ev.Provider).Msg("ad conversions: mark sent failed")
			}
		} else {
			// ClaimDueAdConversionOutbox leaves Attempts unincremented until
			// MarkAdConversionRetryOrDead records a real failed delivery attempt.
			attemptNum := ev.Attempts + 1
			nextAt := finNow.Add(backoffDelay(attemptNum))
			if err := d.store.MarkAdConversionRetryOrDead(writeCtx, ev.ID, leaseToken, sendErr.Error(), permanent, nextAt, d.cfg.maxAttempts(), finNow); err != nil {
				d.logger.Warn().Err(err).Int64("outbox_id", ev.ID).Str("provider", ev.Provider).Msg("ad conversions: mark retry/dead failed")
			} else {
				d.logger.Warn().
					Int64("outbox_id", ev.ID).
					Str("provider", ev.Provider).
					Str("event_name", ev.EventName).
					Int("attempts", attemptNum).
					Bool("permanent", permanent).
					Str("reason", sendErr.Error()).
					Msg("ad conversions: delivery failed")
			}
		}
		cancel()
	}
}

func (d *Dispatcher) releaseRemaining(ctx context.Context, remaining []billing.AdConversionEvent, leaseToken string) {
	if len(remaining) == 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	finNow := d.now().UTC()
	for _, ev := range remaining {
		_ = d.store.ReleaseAdConversionClaim(writeCtx, ev.ID, leaseToken, finNow)
	}
}
