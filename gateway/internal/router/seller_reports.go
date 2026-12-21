package router

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

const (
	// sellerReportMaxBodyBytes bounds POST /v1/seller/reports/stolen-key.
	sellerReportMaxBodyBytes = 4 << 10
	// sellerMaxReportsPerMinute is the per-IP (/64 for IPv6) report budget;
	// sellerMaxReportsPerNetMinute is the budget of the wider net (/24, /48).
	sellerMaxReportsPerMinute    = 5
	sellerMaxReportsPerNetMinute = 30
	sellerReportLimiterEntries   = 8192
	// sellerReportFreezeReason is the fixed, operator-facing freeze reason.
	sellerReportFreezeReason = "stolen_key_report"
	// sellerReportRecordTimeout bounds recording, retries included; shutdown
	// drains this long before closing the store.
	sellerReportRecordTimeout = 20 * time.Second
	sellerReportFreezeTimeout = 10 * time.Second
	sellerReportRetryEvery    = time.Minute
	// sellerReportRetryWindow is a little under a minute, so a case claimed
	// late in one pass is due at the next tick.
	sellerReportRetryWindow = 55 * time.Second
	// sellerReportPageAfter pages a case whose freeze kept failing.
	sellerReportPageAfter = time.Hour
	sellerReportBatch     = 100
	// sellerReportMaxInFlight bounds report goroutines across all IPs.
	sellerReportMaxInFlight = 16
)

// sellerReportMetrics count stolen-key report outcomes for /metrics.
var sellerReportMetrics struct {
	received, busy, opened, frozen, paged, recordFailed, freezeRetry atomic.Int64
}

// reportWorker runs stolen-key report work: one pass at a time, woken by
// new cases and every minute.
type reportWorker struct {
	mu       sync.Mutex
	inFlight atomic.Int64
	wg       sync.WaitGroup // report recorders and worker passes
	closing  atomic.Bool    // set by DrainSellerReports: no new work
	once     sync.Once
	wake     chan struct{}
	limitMu  sync.Mutex
	hits     map[string][]time.Time
}

func (rw *reportWorker) wakeCh() chan struct{} {
	rw.once.Do(func() { rw.wake = make(chan struct{}, 1) })
	return rw.wake
}

// allow charges one report to the IP bucket and to its wider net. A full
// table evicts its stalest bucket instead of refusing everyone, so a flood
// from many addresses cannot lock real reporters out.
func (rw *reportWorker) allow(ip string, now time.Time) bool {
	fine := auth.NormalizeIPBucket(ip)
	wide := fine
	if addr, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil {
		addr = addr.Unmap()
		bits := 48
		if addr.Is4() {
			bits = 24
		}
		wide = netip.PrefixFrom(addr, bits).Masked().String()
	}
	rw.limitMu.Lock()
	defer rw.limitMu.Unlock()
	if rw.hits == nil {
		rw.hits = map[string][]time.Time{}
	}
	cutoff := now.Add(-time.Minute)
	recent := func(k string) []time.Time {
		kept := rw.hits[k][:0]
		for _, t := range rw.hits[k] {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		return kept
	}
	f, w := recent("ip:"+fine), recent("net:"+wide)
	if len(f) >= sellerMaxReportsPerMinute || len(w) >= sellerMaxReportsPerNetMinute {
		rw.hits["ip:"+fine], rw.hits["net:"+wide] = f, w
		return false
	}
	fresh := 0
	for _, k := range []string{"ip:" + fine, "net:" + wide} {
		if _, ok := rw.hits[k]; !ok {
			fresh++
		}
	}
	for fresh > 0 && len(rw.hits)+fresh > sellerReportLimiterEntries {
		stalest, at := "", time.Time{}
		for k, ts := range rw.hits {
			if k == "ip:"+fine || k == "net:"+wide {
				continue
			}
			if len(ts) == 0 {
				stalest = k
				break
			}
			if last := ts[len(ts)-1]; stalest == "" || last.Before(at) {
				stalest, at = k, last
			}
		}
		if stalest == "" {
			break
		}
		delete(rw.hits, stalest)
	}
	rw.hits["ip:"+fine], rw.hits["net:"+wide] = append(f, now), append(w, now)
	return true
}

// handleSellerStolenKeyReport is POST /v1/seller/reports/stolen-key
// (SPEC-056 R009): no seller auth, a bounded {provider_id, api_key} body,
// rate limited per IP and per wider net. The key is used only to compute
// its fingerprint and is then dropped; it is never stored, logged or
// returned. The answer is always 202 {"received": true} for a well-formed
// report, matched or not, and the work runs after the response so timing
// does not tell either.
func (s *Server) handleSellerStolenKeyReport(w http.ResponseWriter, r *http.Request, sm *SellerMarket) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Send the report in the JSON body, not the URL")
		return
	}
	ip := s.clientIP(r)
	if !sm.reportWork.allow(ip, s.now().UTC()) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many reports, try again in a minute")
		return
	}
	var req struct {
		ProviderID string `json:"provider_id"`
		APIKey     string `json:"api_key"`
	}
	if !decodeSellerJSONMax(w, r, &req, false, sellerReportMaxBodyBytes) {
		return
	}
	providerID := strings.TrimSpace(req.ProviderID)
	if _, _, code, _ := s.resolveSellerProvider(providerID, ""); code != "" || sellermarket.ValidateKeyFormat(req.APIKey) != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_report", "Send a supported provider_id and the full API key")
		return
	}
	fp := sm.Vault.KeyFingerprint(req.APIKey)
	req.APIKey = ""
	// Load, never the key, can refuse a well-formed report: 503 while
	// shutting down or with too many reports recording (the reporter
	// retries).
	busy := func() {
		sellerReportMetrics.busy.Add(1)
		writeError(w, http.StatusServiceUnavailable, "server_error", "reports_busy", "Too many reports in progress, try again shortly")
	}
	if sm.reportWork.closing.Load() {
		busy()
		return
	}
	if sm.reportWork.inFlight.Add(1) > sellerReportMaxInFlight {
		sm.reportWork.inFlight.Add(-1)
		busy()
		return
	}
	leaveBG, ok := s.EnterBackgroundWriter()
	if !ok {
		sm.reportWork.inFlight.Add(-1)
		s.writeReplicationFenced(w, r)
		return
	}
	sellerReportMetrics.received.Add(1)
	writeJSON(w, http.StatusAccepted, map[string]any{"received": true})
	sm.reportWork.wg.Add(1)
	go func() {
		defer leaveBG()
		defer sm.reportWork.wg.Done()
		defer sm.reportWork.inFlight.Add(-1)
		defer recoverSellerReport("report")
		s.processStolenKeyReport(sm, providerID, fp, auth.NormalizeIPBucket(ip))
	}()
}

func recoverSellerReport(where string) {
	if p := recover(); p != nil {
		slog.Error("CRITICAL: seller stolen-key report panic", "where", where, "panic", p, "stack", string(debug.Stack()))
	}
}

// processStolenKeyReport records the report (retrying a busy or failing
// store, since the reporter already has its 202), stops the key's offers
// and wakes the worker for the new cases.
func (s *Server) processStolenKeyReport(sm *SellerMarket, providerID, fp, ip string) {
	ctx, cancel := context.WithTimeout(context.Background(), sellerReportRecordTimeout)
	defer cancel()
	var opened []string
	var stopped int
	var err error
	for attempt, wait := 0, time.Second; ; attempt, wait = attempt+1, wait*2 {
		var listed bool
		if listed, err = sm.Store.KeyEverListed(ctx, fp); err == nil {
			if !listed {
				return
			}
			opened, stopped, err = sm.Store.RecordStolenKeyReport(ctx, providerID, fp, ip, s.now().UTC())
		}
		if err == nil || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	if err != nil {
		sellerReportMetrics.recordFailed.Add(1)
		slog.Error("CRITICAL: seller stolen-key report could not be recorded", "error", err)
		return
	}
	if len(opened) == 0 && stopped == 0 {
		return
	}
	if len(opened) == 0 {
		// Every holder already has a case for this key (say, an operator
		// cleared it and the seller listed it again): offers stopped, no
		// new freeze.
		slog.Warn("CRITICAL: seller stolen-key report stopped offers of a key whose holders already have cases; operator review required", "sellers_stopped", stopped)
	}
	sellerReportMetrics.opened.Add(int64(len(opened)))
	if err := sm.Book.Reload(ctx); err != nil {
		slog.Warn("seller order book reload after a stolen-key report failed; the periodic reload drops the stopped offers", "error", err)
	}
	select {
	case sm.reportWork.wakeCh() <- struct{}{}:
	default:
	}
}

// workSellerReports takes one pass over due cases, oldest attempt first.
// Each case is claimed first, so colours sharing the DB never work one
// attempt twice and a case is tried at most once a minute. A freeze goes to
// the Coordinator (idempotent per case); a partner refusal, a page action,
// or a freeze still failing an hour after the report needs an operator.
func (s *Server) workSellerReports(ctx context.Context, sm *SellerMarket) {
	sm.reportWork.mu.Lock()
	defer sm.reportWork.mu.Unlock()
	now := s.now().UTC()
	due, err := sm.Store.DueReportActions(ctx, now.Add(-sellerReportRetryWindow), sellerReportBatch)
	if err != nil {
		slog.Error("seller report cases unreadable", "error", err)
		return
	}
	for _, a := range due {
		if ctx.Err() != nil {
			return
		}
		won, err := sm.Store.ClaimReportAction(ctx, a, s.now().UTC())
		if err != nil || !won {
			continue
		}
		status, lastErr, page, frozen := sellermarket.ReportActionDone, "", "", false
		switch a.Action {
		case sellermarket.ReportActionFreeze:
			fctx, cancel := context.WithTimeout(ctx, sellerReportFreezeTimeout)
			err := sm.Ledger.Freeze(fctx, a.SellerAccountID, a.CaseID, sellerReportFreezeReason)
			cancel()
			created, _ := time.Parse(time.RFC3339Nano, a.CreatedAt)
			switch {
			case err == nil:
				frozen = true
			case errors.Is(err, sellermarket.ErrFreezeOperatorOnly):
				page, status, lastErr = "partner", sellermarket.ReportActionNeedsReview, "partner: no automatic freeze"
			case permanentFreezeError(err):
				page, status, lastErr = "freeze_refused", sellermarket.ReportActionNeedsReview, "freeze refused: "+err.Error()
			case !created.IsZero() && s.now().UTC().Sub(created) >= sellerReportPageAfter:
				page, status, lastErr = "freeze_failed", sellermarket.ReportActionNeedsReview, "freeze kept failing: "+err.Error()
			default:
				sellerReportMetrics.freezeRetry.Add(1)
				status, lastErr = sellermarket.ReportActionPending, err.Error()
			}
		default:
			page, status, lastErr = "imported_key", sellermarket.ReportActionNeedsReview, "key was imported by an operator: no automatic freeze"
		}
		// Record the outcome before telling anyone: if the write fails the
		// case stays pending and the next pass repeats it (the Coordinator
		// freeze is idempotent per case_id), so nothing pages twice.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = sm.Store.FinishReportAction(fctx, a.CaseID, status, lastErr)
		cancel()
		if err != nil {
			slog.Error("seller report case not recorded; it will be retried", "case_id", a.CaseID, "error", err)
			continue
		}
		if frozen {
			sellerReportMetrics.frozen.Add(1)
			slog.Warn("seller frozen by stolen-key report; operator review required", "case_id", a.CaseID, "seller_account_id", a.SellerAccountID)
		}
		if page != "" {
			s.pageSellerReport(a, page)
		}
	}
}

func permanentFreezeError(err error) bool {
	var fe *sellermarket.FreezeError
	return errors.As(err, &fe) && fe.Status >= 400 && fe.Status < 500 && fe.Status != http.StatusRequestTimeout && fe.Status != http.StatusTooManyRequests
}

func (s *Server) pageSellerReport(a sellermarket.ReportAction, why string) {
	sellerReportMetrics.paged.Add(1)
	slog.Error("CRITICAL: seller stolen-key report needs operator review", "case_id", a.CaseID, "seller_account_id", a.SellerAccountID, "reason", why)
}

// StartSellerReportWorker works due report cases every minute and whenever
// a report opens new ones, until ctx ends.
func (s *Server) StartSellerReportWorker(ctx context.Context, sm *SellerMarket) {
	if sm == nil {
		return
	}
	wake := sm.reportWork.wakeCh()
	go func() {
		t := time.NewTicker(sellerReportRetryEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-wake:
			}
			if sm.reportWork.closing.Load() {
				return
			}
			sm.reportWork.wg.Add(1)
			func() {
				defer sm.reportWork.wg.Done()
				leave, ok := s.EnterBackgroundWriter()
				if !ok {
					return
				}
				defer leave()
				defer recoverSellerReport("worker")
				wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				s.workSellerReports(wctx, sm)
			}()
		}
	}()
}

// DrainSellerReports stops new report work (the route answers 503) and
// waits up to timeout for recorders and a running worker pass, so shutdown
// does not close the store under them.
func (s *Server) DrainSellerReports(sm *SellerMarket, timeout time.Duration) {
	if sm == nil {
		return
	}
	sm.reportWork.closing.Store(true)
	done := make(chan struct{})
	go func() { sm.reportWork.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("seller stolen-key reports still recording at shutdown")
	}
}

// handleAdminSellerReports is GET /admin/seller/reports[?status=pending]:
// the operator case list (no plaintext keys exist to show).
func (s *Server) handleAdminSellerReports(w http.ResponseWriter, r *http.Request) {
	sm, ok := s.adminSellerMarket(w, r, http.MethodGet)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := sm.Store.ListReportActions(r.Context(), strings.TrimSpace(r.URL.Query().Get("status")), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "seller_reports_failed", "Could not list seller reports")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cases": list})
}
