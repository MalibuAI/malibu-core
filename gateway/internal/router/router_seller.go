package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// Seller marketplace routing: eligible requests try up to maxSellerAttempts
// offers (cheapest first) before Malibu; a failure before the buyer receives a
// byte falls through silently. The Coordinator settles and clamps earnings.
const (
	maxSellerAttempts            = 2
	sellerStreamFirstByteTimeout = 15 * time.Second
	sellerMaxNonStreamWindow     = 10 * time.Minute
	sellerBookOpTimeout          = 2 * time.Second
	sellerPromptSlack            = 256
	// Consecutive non-stream timeouts (maybe long generations) before backoff.
	sellerNonStreamTimeoutStrikes = 3
)

// routedReasonDisconnectNoUsage: buyer left before usage (seller policy key).
const routedReasonDisconnectNoUsage = "client_disconnect_without_usage"

// sellerSupplierHeader marks a seller-served buyer response.
const sellerSupplierHeader = "X-Malibu-Supplier"

type sellerRouting struct {
	book   *sellermarket.OrderBook
	client *http.Client // isolated egress; never Malibu's upstream transport

	mu       sync.Mutex
	timeouts map[string]int // consecutive non-stream timeouts per offer
	ops      chan func()    // ordered, bounded health/spend writes
	stopped  bool           // stop closed ops; later writes run inline
	done     chan struct{}  // closed when the worker has drained ops
	lateMu   sync.Mutex     // serializes writes that arrive after stop
}

// sellerWorkerDrain bounds how long a swap waits for queued writes.
const sellerWorkerDrain = 2 * time.Second

// stop ends the write worker once it has drained queued writes.
func (sr *sellerRouting) stop() {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if sr.stopped {
		return
	}
	sr.stopped = true
	if sr.ops != nil {
		close(sr.ops)
	}
}

// wait blocks until the worker drained its queue, at most d.
func (sr *sellerRouting) wait(d time.Duration) {
	sr.mu.Lock()
	done := sr.done
	sr.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(d):
	}
}

// enqueue runs a store write on one ordered worker (dropped when full).
func (sr *sellerRouting) enqueue(op func()) {
	sr.mu.Lock()
	if sr.stopped {
		// A request that began before a swap still records its spend and
		// health: after the old queue drained (so writes stay ordered),
		// run it inline. It fails, logged, only once the store is closed.
		sr.mu.Unlock()
		sr.wait(sellerWorkerDrain)
		sr.lateMu.Lock()
		defer sr.lateMu.Unlock()
		op()
		return
	}
	if sr.ops == nil {
		sr.ops, sr.done = make(chan func(), 1024), make(chan struct{})
		go func(ch chan func(), done chan struct{}) {
			defer close(done)
			for f := range ch {
				f()
			}
		}(sr.ops, sr.done)
	}
	// Send under the lock so stop cannot close ch mid-send.
	select {
	case sr.ops <- op:
	default:
		sellerMetrics.queueDropped.Add(1)
		slog.Warn("seller order book write queue full; dropping update")
	}
	sr.mu.Unlock()
}

// flush waits until all operations enqueued before this call have completed
// (or ctx expires). Safe to call on a nil receiver.
func (sr *sellerRouting) flush(ctx context.Context) error {
	if sr == nil {
		return nil
	}
	sr.mu.Lock()
	if sr.stopped || sr.ops == nil {
		done := sr.done
		sr.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// Wait for any inline late write started after sr.stopped was set.
		sr.lateMu.Lock()
		sr.lateMu.Unlock()
		return nil
	}
	done := make(chan struct{})
	barrier := func() { close(done) }
	select {
	case sr.ops <- barrier:
		sr.mu.Unlock()
	case <-ctx.Done():
		sr.mu.Unlock()
		return ctx.Err()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FlushSellerRouting waits for any queued seller order-book writes on the
// currently configured seller routing instance to drain (even when the
// seller_marketplace_off kill switch is active).
func (s *Server) FlushSellerRouting(ctx context.Context) error {
	if s == nil || s.routerBackend == nil {
		return nil
	}
	return s.routerBackend.sellerMarketplace().flush(ctx)
}

// noteNonStreamTimeout reports whether the offer hit the strike limit.
func (sr *sellerRouting) noteNonStreamTimeout(offerID string, timedOut bool) bool {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if !timedOut {
		delete(sr.timeouts, offerID)
		return false
	}
	if sr.timeouts == nil {
		sr.timeouts = map[string]int{}
	}
	sr.timeouts[offerID]++
	if sr.timeouts[offerID] < sellerNonStreamTimeoutStrikes {
		return false
	}
	delete(sr.timeouts, offerID)
	return true
}

// SetSellerMarketplace enables seller routing. A nil book or client disables
// it: seller keys are never sent through Malibu's own egress.
func (m *routerBackendManager) SetSellerMarketplace(book *sellermarket.OrderBook, client *http.Client) {
	if m == nil {
		return
	}
	var next *sellerRouting
	if book != nil && client != nil {
		// No redirects: the seller key reaches only the allowlisted base URL.
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		next = &sellerRouting{book: book, client: &c}
	}
	if old := m.seller.Swap(next); old != nil && old != next {
		old.stop()
		old.wait(sellerWorkerDrain) // so a store closed next sees no writes
	}
}

// activeSellerRouting is seller routing unless it is off or the runtime
// kill switch (kill_switch.seller_marketplace_off) is set.
func (s *Server) activeSellerRouting() *sellerRouting {
	if s.sellerMarketplacePaused() {
		return nil
	}
	return s.routerBackend.sellerMarketplace()
}

func (m *routerBackendManager) sellerMarketplace() *sellerRouting {
	if m == nil {
		return nil
	}
	return m.seller.Load()
}

// sellerRouteEligible fails closed: pool privacy, no TEE/wholesale/Unlimited/video/native/logprobs
// features, crypto-prepaid funding only (sellers are paid from crypto USDC).
func sellerRouteEligible(r *http.Request, modelCfg config.RouterBackendModelConfig, admit routedBillingAdmitResponse, sortMode string, wholesale, hasVideo, nativeHints, hasLogprobs bool) bool {
	if mode, ok := requestedPrivacyMode(r); !ok || mode != privacyModePool {
		return false
	}
	if len(r.Header.Values(privacyClassHeader)) > 0 || sortMode == sortModePrivacy || trustTierFromContext(r.Context()) != trustTierStandard {
		return false
	}
	if isTEERoutedModel(modelCfg) || modelCfg.FreeAccess || wholesale || admit.WholesaleApplied || admit.UnlimitedApplied || admit.PassApplied || admit.FreeAccessApplied || hasVideo || nativeHints || hasLogprobs || admit.VideoPricingMode != "" {
		return false
	}
	return admit.Funding == "prepaid" && admit.PromoBoundCredits == 0 && !admit.StripeFunded
}

func sellerModelKeys(modelCfg config.RouterBackendModelConfig) []string {
	return append([]string{modelCfg.ID}, modelCfg.Aliases...)
}

// sellerWindow bounds all seller attempts to a third of the upstream budget.
func sellerWindow(stream bool, upBudget time.Duration) time.Duration {
	if stream {
		return min(maxSellerAttempts*sellerStreamFirstByteTimeout, upBudget/3)
	}
	return min(sellerMaxNonStreamWindow, upBudget/3)
}

// sellerFirstTokenTarget grows the stream first-token cutoff with the prompt.
func sellerFirstTokenTarget(promptBound int64) time.Duration {
	return sellerStreamFirstByteTimeout + time.Duration(promptBound/4000)*time.Second
}

// sellerUsagePlausible rejects missing usage or usage far beyond the bounds.
func sellerUsagePlausible(hasUsage bool, promptTok, compTok, promptBound, maxTokens int64) bool {
	return hasUsage && promptTok > 0 && compTok >= 0 &&
		promptTok <= 2*promptBound+sellerPromptSlack && compTok <= maxTokens+64
}

// sellerOutcomeState is a served request's one health outcome (sticky fail).
type sellerOutcomeState struct {
	set, ok, sticky bool
	status          int
}

// sellerServed is a seller attempt that produced a usable response.
type sellerServed struct {
	lease  sellermarket.Lease
	resp   *http.Response
	probe  *routedPreTokenProbeResult
	start  time.Time
	cancel context.CancelFunc
	text   int64 // delivered text bytes; caps seller-reported completion
	// attributable: the close may name the seller (it is recorded on the
	// hold, the coordinator predates the record, or the outcome of the
	// record is unknown and the coordinator decides). Otherwise the close
	// names no seller and the seller is not paid for this request. Valid
	// once resolveHoldSeller has run.
	attributable            bool
	recordedOfferID         string
	recordedSellerAccountID string
	recordedPayoutAddress   string
	// record carries the outcome of the hold-seller record running in the
	// background (startHoldSellerRecord); nil once resolved, or when no
	// record was started. recordMu makes resolveHoldSeller safe to call
	// from more than one goroutine: every caller sees the same outcome.
	record   chan bool
	recordMu sync.Mutex
}

// routedHoldSellerPath records the seller of a routed hold on the
// coordinator (SPEC-005 Appendix H.3). It is a seller-ledger route: the
// gateway sends the payout credential.
const routedHoldSellerPath = "/internal/seller-ledger/hold-seller"

const (
	// holdSellerAttempts: the record is idempotent (the same seller again
	// returns the record), so a transport error, a 5xx or any other answer
	// that is neither 200 nor a 4xx is tried once more.
	holdSellerAttempts   = 2
	holdSellerRetryDelay = 250 * time.Millisecond
	// holdSellerLogValueMax cuts logged ids.
	holdSellerLogValueMax = 256
)

// Variables only so tests can shorten them.
var (
	// holdSellerAttemptTimeout is longer than the coordinator's database
	// lock wait (busy_timeout 5 s), so a slow write is not given up while it
	// may still commit.
	holdSellerAttemptTimeout = 6 * time.Second
	// holdSellerCloseWait bounds how long the close waits for the record:
	// both attempts and the delay between them, plus a margin.
	holdSellerCloseWait = holdSellerAttempts*holdSellerAttemptTimeout + holdSellerRetryDelay + time.Second
)

type routedHoldSellerRequest struct {
	HoldID              string `json:"hold_id"`
	SupplierOfferID     string `json:"supplier_offer_id"`
	SellerAccountID     string `json:"seller_account_id"`
	SellerPayoutAddress string `json:"seller_payout_address,omitempty"`
}

// startHoldSellerRecord records the serving seller on the hold in the
// background, so a streamed response does not wait for it; the close waits
// for it
// (resolveHoldSeller). The record is not tied to the buyer's connection: a
// buyer who leaves is still charged at close.
func (s *Server) startHoldSellerRecord(reqCtx context.Context, holdID string, sv *sellerServed) {
	if sv == nil {
		return
	}
	ctx := context.Background()
	if reqCtx != nil {
		ctx = context.WithoutCancel(reqCtx)
	}
	done := make(chan bool, 1)
	sv.record = done
	// The close names exactly what is recorded, even if the lease changes.
	lease := sv.lease
	sv.recordedOfferID = lease.Offer.ID
	sv.recordedSellerAccountID = lease.Offer.SellerAccountID
	sv.recordedPayoutAddress = lease.PayoutAddress
	attemptTimeout := holdSellerAttemptTimeout
	go func() { done <- s.recordHoldSeller(ctx, holdID, lease, attemptTimeout) }()
}

// resolveHoldSeller reports whether the close may name the seller, waiting
// at most holdSellerCloseWait for a record still running. A record still
// running then is an unknown outcome: the close names the seller and the
// coordinator decides. The record counts its own outcome when it finishes.
func (sv *sellerServed) resolveHoldSeller() bool {
	if sv == nil {
		return false
	}
	sv.recordMu.Lock()
	defer sv.recordMu.Unlock()
	if sv.record != nil {
		t := time.NewTimer(holdSellerCloseWait)
		select {
		case ok := <-sv.record:
			sv.attributable = ok
		case <-t.C:
			sv.attributable = true
			slog.Warn("seller record on routed hold still running at close; the close names the seller and the coordinator decides",
				"offer_id", cutHoldSellerLogValue(sv.recordedOfferID))
		}
		t.Stop()
		sv.record = nil
	}
	return sv.attributable
}

// recordHoldSeller records the serving seller on the hold and reports
// whether the close may name it. A transport error, a 5xx or any other
// answer that is neither 200 nor a 4xx is tried once more (the record is
// idempotent).
//
//   - 200: the seller is recorded; the close names it.
//   - 404 with the coordinator's exact not_found envelope: a coordinator
//     without the route, which pays the seller from the close as before.
//   - Any other 4xx (another seller recorded, a closed, charged or unknown
//     hold, an invalid request, or a refused payout credential): a definite
//     refusal, nothing was recorded. The close names no seller: the buyer is
//     still served and charged, and the seller is not paid.
//   - Anything else (transport error, timeout, 5xx after the retry): the
//     outcome is unknown, the record may have been written. The close still
//     names the seller and the coordinator decides: it pays only the seller
//     recorded on the hold, and a seller on a hold without a record only
//     while routed_billing.require_seller_binding is off. A refused seller
//     is dropped from the close (closeRoutedBillingWithResponse), so the
//     buyer's usage still settles.
//
// It reads only its arguments, so it can run in the background.
func (s *Server) recordHoldSeller(ctx context.Context, holdID string, lease sellermarket.Lease, attemptTimeout time.Duration) bool {
	if strings.TrimSpace(holdID) == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	o := lease.Offer
	body := routedHoldSellerRequest{
		HoldID: holdID, SupplierOfferID: o.ID, SellerAccountID: o.SellerAccountID, SellerPayoutAddress: lease.PayoutAddress,
	}
	var call coordinatorBillingCall
	for attempt := 0; attempt < holdSellerAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(holdSellerRetryDelay)
		}
		call = s.doCoordinatorBillingJSONWithBearer(ctx, http.MethodPost, routedHoldSellerPath, body,
			attemptTimeout, 64<<10, s.cfg.Coordinator.PayoutRouteBearer())
		if !holdSellerOutcomeUnknown(call) {
			break
		}
	}
	if !call.transportFailed && call.status == http.StatusOK {
		sellerMetrics.holdSellerRecorded.Add(1)
		return true
	}
	if !call.transportFailed && call.status == http.StatusNotFound && isExactCoordinatorNotFoundBody(call.body) {
		sellerMetrics.holdSellerLegacy.Add(1)
		return true
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if !call.transportFailed {
		_ = json.Unmarshal(call.body, &env)
	}
	if holdSellerOutcomeUnknown(call) {
		sellerMetrics.holdSellerUnknown.Add(1)
		slog.Warn("seller record on routed hold has no definite outcome; the close names the seller and the coordinator decides",
			"hold_id", cutHoldSellerLogValue(holdID), "offer_id", cutHoldSellerLogValue(o.ID), "status", call.status,
			"code", cutHoldSellerLogValue(env.Error.Code), "transport_failed", call.transportFailed)
		return true
	}
	sellerMetrics.holdSellerFailed.Add(1)
	slog.Warn("seller refused on routed hold; closing without seller attribution",
		"hold_id", cutHoldSellerLogValue(holdID), "offer_id", cutHoldSellerLogValue(o.ID), "status", call.status,
		"code", cutHoldSellerLogValue(env.Error.Code))
	return false
}

// holdSellerOutcomeUnknown reports a record whose outcome is not known: no
// usable answer, or a status other than 200 and 4xx.
func holdSellerOutcomeUnknown(call coordinatorBillingCall) bool {
	if call.transportFailed {
		return true
	}
	if call.status == http.StatusOK {
		return false
	}
	return call.status < 400 || call.status >= 500
}

// cutHoldSellerLogValue cuts a logged value at holdSellerLogValueMax bytes.
func cutHoldSellerLogValue(v string) string {
	if len(v) > holdSellerLogValueMax {
		return v[:holdSellerLogValueMax]
	}
	return v
}

// isExactCoordinatorNotFoundBody matches only the coordinator's strict
// {"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"}}
// envelope so unrelated proxy 404 responses cannot trigger legacy fallback.
func isExactCoordinatorNotFoundBody(body []byte) bool {
	var env struct {
		Error *struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return false
	}
	return env.Error != nil &&
		env.Error.Type == "invalid_request_error" &&
		env.Error.Code == "not_found" &&
		env.Error.Message == "Not found"
}

// promptTokenUseBoundCloseWeights is used only for Unlimited UseBound close
// estimates (leaving prompt_token_estimate.go byte-for-byte synced with the
// coordinator copy): digits and mixed alnum runs price at 1.0 tok/char with
// higher ASCII/multi-byte weights.
var promptTokenUseBoundCloseWeights = promptTokenClassWeights{
	letterDivisorMilli:     4000,
	longLetterRun:          16,
	longLetterDivisorMilli: 2500,
	mixedAlnumChar:         1000,
	digit:                  1000,
	space:                  150,
	lineBreak:              750,
	otherASCII:             900,
	twoByteRune:            500,
	threeByteRune:          1000,
	fourByteRune:           2000,
}

// promptTokenClassJSONMilli returns the class-weighted token estimate in
// milli-tokens for the JSON body's decoded text, and false when the body is
// not valid JSON.
func promptTokenClassJSONMilli(raw []byte, w promptTokenClassWeights) (int64, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var milli int64
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, false
		}
		switch v := tok.(type) {
		case string:
			milli += promptTokenClassTextMilli(v, w)
		case json.Number:
			milli += promptTokenClassTextMilli(string(v), w)
		case bool:
			if v {
				milli += promptTokenClassTextMilli("true", w)
			} else {
				milli += promptTokenClassTextMilli("false", w)
			}
		case nil:
			milli += promptTokenClassTextMilli("null", w)
		}
	}
	return milli, true
}

// routedTextMetrics sums the text bytes and class-weighted milli-tokens of
// normalized chat JSON (message or delta), including structured tool calls,
// thinking_blocks, and reasoning_details.
func routedTextMetrics(raw []byte) (textBytes int64, tokenMilli int64) {
	return routedTextMetricsWithWeights(raw, promptTokenUseBoundCloseWeights)
}

func routedTextMetricsWithWeights(raw []byte, w promptTokenClassWeights) (textBytes int64, tokenMilli int64) {
	var v struct {
		Choices []struct{ Message, Delta map[string]any }
	}
	_ = json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("data: "))), &v)
	for _, c := range v.Choices {
		for _, m := range []map[string]any{c.Message, c.Delta} {
			for k, x := range m {
				if s, ok := x.(string); ok && k != "role" {
					textBytes += int64(len(s))
					tokenMilli += promptTokenClassTextMilli(s, w)
				} else if k == "tool_calls" || k == "thinking_blocks" || k == "reasoning_details" {
					b, err := json.Marshal(x)
					if err != nil || len(b) == 0 || bytes.Equal(b, []byte("null")) || bytes.Equal(b, []byte("[]")) {
						continue
					}
					textBytes += int64(len(b))
					if m, ok := promptTokenClassJSONMilli(b, w); ok {
						tokenMilli += m
					} else {
						tokenMilli += promptTokenClassTextMilli(string(b), w)
					}
				}
			}
		}
	}
	return textBytes, tokenMilli
}

// sellerTextBytes sums the text of normalized chat JSON (message or delta).
func sellerTextBytes(raw []byte) int64 {
	n, _ := routedTextMetrics(raw)
	return n
}

// sellerTextCounter counts text relayed to the buyer from a seller stream.
type sellerTextCounter struct {
	*wholesaleStreamWriter
	sv *sellerServed
}

func (c sellerTextCounter) Write(b []byte) (int, error) {
	c.hold() // the emitter's own hold sees only the wrapper
	defer c.release()
	c.sv.text += sellerTextBytes(b)
	return c.wholesaleStreamWriter.Write(b)
}

func (sv *sellerServed) done() {
	sv.cancel()
	sv.lease.Release()
}

type sellerAttemptParams struct {
	rawBody                   []byte
	remoteImageCache          map[string]string
	chat                      chatRequest
	modelCfg                  config.RouterBackendModelConfig
	maxTokens, maxStreamBytes int64
	promptBound               int64
	upBudget                  time.Duration
	maxPreChunks, maxPreBytes int
	gatewayRespID             string
	anthropicSingleChoice     bool
	buyerAccountID            string
	keepThinking              func(upstreamID string) bool
}

type sellerAttemptOutcome int

const (
	sellerAttemptFailed   sellerAttemptOutcome = iota
	sellerAttemptTimedOut                      // the seller window ran out
	sellerAttemptGone                          // buyer left while a seller request was in flight
)

// trySellerOffers returns the served attempt, or nil to fall through to
// Malibu. sentThenGone: the buyer left while a seller request was in flight.
// Linked seller wallets of the buyer are caught by the Coordinator.
func (s *Server) trySellerOffers(buyerCtx, upCtx context.Context, sr *sellerRouting, p sellerAttemptParams) (served *sellerServed, sentThenGone bool) {
	deadline := time.Now().Add(sellerWindow(p.chat.Stream, p.upBudget))
	modelKeys := sellerModelKeys(p.modelCfg)
	tried := 0
	for _, o := range sr.book.SelectOffers(modelKeys, p.buyerAccountID) {
		remaining := time.Until(deadline)
		if tried >= maxSellerAttempts || remaining <= 0 || buyerCtx.Err() != nil || upCtx.Err() != nil {
			break
		}
		spec, ok := sellermarket.LookupProvider(o.ProviderID)
		if !ok || !spec.LiveRoutingSupported || sellermarket.ValidateAllowlistedURL(spec, o.BaseURL) != nil {
			continue
		}
		if s.sellerMarketplacePaused() { // the kill switch cuts in between offers
			return nil, false
		}
		lease, ok := sr.book.AcquireSlot(o.ID)
		if !ok {
			continue
		}
		tried++
		cutoff := remaining
		if p.chat.Stream {
			cutoff = min(remaining, sellerFirstTokenTarget(p.promptBound))
		}
		sv, outcome := s.sellerAttempt(buyerCtx, upCtx, sr, lease, p, cutoff)
		if sv != nil {
			sellerMetrics.served.Add(1)
			sr.book.RecordRoutingOutcome(modelKeys, p.buyerAccountID, o.ID)
			slog.Info("seller offer served routed request", "offer_id", o.ID, "model", p.modelCfg.ID)
			return sv, false
		}
		lease.Release()
		switch {
		case outcome == sellerAttemptGone:
			return nil, true
		case outcome == sellerAttemptTimedOut && !p.chat.Stream:
			if buyerCtx.Err() == nil && upCtx.Err() == nil {
				sr.book.RecordRoutingOutcome(modelKeys, p.buyerAccountID, "")
			}
			return nil, false // the window is spent; Malibu keeps the rest
		}
	}
	if buyerCtx.Err() == nil && upCtx.Err() == nil {
		sr.book.RecordRoutingOutcome(modelKeys, p.buyerAccountID, "")
	}
	return nil, false
}

func (s *Server) sellerAttempt(buyerCtx, upCtx context.Context, sr *sellerRouting, lease sellermarket.Lease, p sellerAttemptParams, cutoff time.Duration) (*sellerServed, sellerAttemptOutcome) {
	o := lease.Offer
	apiKey, err := sr.book.DecryptOfferKey(o)
	if err != nil || strings.TrimSpace(apiKey) == "" {
		slog.Warn("seller offer key unavailable", "offer_id", o.ID, "error", err)
		return nil, sellerAttemptFailed
	}
	// No prompt_cache_key: it derives from the buyer credential.
	body, err := buildRoutedRequestPayloadWithHints(p.rawBody, p.chat, p.modelCfg, o.UpstreamModel, p.maxTokens, "", nil, "")
	if err == nil && p.modelCfg.EffectiveInlineRemoteImageURLs() {
		body, err = applyCachedRoutedRemoteImages(body, p.remoteImageCache)
	}
	if err == nil && !p.modelCfg.AllowRemoteImageURLs {
		err = assertNoRawRemoteImageURLs(body)
	}
	// The offer's own payload is one more copy of the body: charge it, or
	// leave the request to the routed targets.
	if err == nil && !requestBodyReleaseFrom(upCtx).chargeCopy(int64(len(body))) {
		err = errRequestBodyBudget
	}
	if err != nil {
		return nil, sellerAttemptFailed
	}
	attemptCtx, cancel := context.WithCancel(upCtx)
	var timedOut, wrote atomic.Bool
	timer := time.AfterFunc(cutoff, func() { timedOut.Store(true); cancel() })
	// fail ends the attempt; only seller-attributable failures move health.
	fail := func(status int, reason string, inFlight bool) (*sellerServed, sellerAttemptOutcome) {
		timer.Stop()
		cancel()
		sellerMetrics.fellThrough.Add(1)
		slog.Info("seller offer fell through", "offer_id", o.ID, "status", status, "reason", reason)
		// A stream timeout counts only with the full first-token cutoff.
		live := buyerCtx.Err() == nil && upCtx.Err() == nil
		strike := live && !p.chat.Stream && timedOut.Load() && sr.noteNonStreamTimeout(o.ID, true)
		fullCutoff := p.chat.Stream && cutoff >= sellerFirstTokenTarget(p.promptBound)
		if live && (!timedOut.Load() || fullCutoff || strike) {
			s.recordSellerOutcome(sr, o.ID, false, status, reason)
		}
		switch {
		case buyerCtx.Err() != nil && inFlight && wrote.Load():
			return nil, sellerAttemptGone
		case timedOut.Load():
			return nil, sellerAttemptTimedOut
		}
		return nil, sellerAttemptFailed
	}
	req, err := newSellerChatRequest(attemptCtx, o.BaseURL, apiKey, body, p.chat.Stream, &wrote)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, sellerAttemptFailed
	}
	start := time.Now()
	resp, err := sr.client.Do(req)
	if err != nil {
		if !p.chat.Stream && isTimeoutError(err) {
			timedOut.Store(true) // a header timeout is a long generation too
		}
		return fail(0, "transport error or timeout", true)
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		// An out-of-quota 429 is recorded as 402: quota code, long backoff.
		// The reason keeps what the provider actually sent.
		status, reason := sellermarket.PassiveFailureStatus(resp.StatusCode, errBody), "upstream status"
		if status != resp.StatusCode {
			reason = "upstream status 429 insufficient_quota"
		}
		return fail(status, reason, false)
	}
	allowLogprobs := p.modelCfg.EffectiveLogprobs() && routedPayloadRequestsLogprobs(body)
	sv := &sellerServed{lease: lease, resp: resp, start: start, cancel: cancel}
	if p.chat.Stream {
		probe, perr := probeRoutedSSEPreTokenWithLogprobs(attemptCtx, resp.Body, cutoff, start, p.chat.Model, p.gatewayRespID,
			p.maxTokens, p.maxStreamBytes, p.maxPreChunks, p.maxPreBytes, p.anthropicSingleChoice, p.keepThinking(o.UpstreamModel), allowLogprobs)
		if perr != nil {
			_ = resp.Body.Close()
			status := http.StatusBadGateway
			if probe.isRateLimitError {
				status = http.StatusTooManyRequests
			}
			return fail(status, "stream failed before first token", true)
		}
		sv.probe = &probe
	} else {
		// Validate the whole body before anything reaches the buyer.
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, routedMaxResponseBytes+1))
		_ = resp.Body.Close()
		if rerr != nil || int64(len(raw)) > routedMaxResponseBytes {
			return fail(http.StatusBadGateway, "response read failed", true)
		}
		clean, pTok, _, _, cTok, hasUsage, _, nerr := normalizeRoutedCompletionJSONDetailedWithLogprobs(raw, p.chat.Model, p.gatewayRespID, p.keepThinking(o.UpstreamModel), allowLogprobs)
		if nerr != nil || !sellerUsagePlausible(hasUsage, pTok, cTok, p.promptBound, p.maxTokens) {
			return fail(http.StatusBadGateway, "invalid response or usage", false)
		}
		resp.Body, sv.text = io.NopCloser(bytes.NewReader(raw)), sellerTextBytes(clean)
	}
	if !timer.Stop() {
		_ = resp.Body.Close()
		return fail(0, "timeout", true)
	}
	sr.noteNonStreamTimeout(o.ID, false)
	return sv, sellerAttemptFailed
}

// newSellerChatRequest sends only auth and content headers to the seller.
func newSellerChatRequest(ctx context.Context, baseURL, apiKey string, body []byte, stream bool, wrote *atomic.Bool) (*http.Request, error) {
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	})
	upURL := strings.TrimRight(baseURL, "/") + "/chat/completions" // allowlisted seller host, not the coordinator
	// A served seller stream keeps this request reachable; the payload lets
	// go of body once the request body is released (body_budget.go).
	ctx, payload := withUpstreamPayload(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	payload.set(req, body, nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	return req, nil
}

// recordSellerOutcome feeds passive health into the seller order book only.
func (s *Server) recordSellerOutcome(sr *sellerRouting, offerID string, ok bool, status int, reason string) {
	sr.enqueue(func() { s.writeSellerOutcome(sr, offerID, ok, status, reason) })
}

func (s *Server) writeSellerOutcome(sr *sellerRouting, offerID string, ok bool, status int, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), sellerBookOpTimeout)
	defer cancel()
	if err := s.recordSellerHealth(ctx, sr, offerID, ok, status, reason); err != nil {
		slog.Warn("seller offer health update failed", "offer_id", offerID, "ok", ok, "status", status, "error", err)
	}
}

// sellerSettlement: plausible measured usage is charged and attributed
// (completion capped by delivered text); a buyer disconnect before usage keeps
// the bound but pays the seller nothing; other unmetered closes are zero.
func sellerSettlement(promptTok, cachedTok, compTok, visualTok int64, useBound bool, reason string, promptBound, maxTokens, text int64) (p, c, comp, v int64, bound, attribute, implausible bool) {
	if useBound && reason == routedReasonDisconnectNoUsage {
		return promptTok, cachedTok, compTok, visualTok, true, false, false
	}
	if useBound || (promptTok == 0 && compTok == 0) {
		// A completed stream without usage is the seller's metering failure.
		return 0, 0, 0, 0, false, false, reason == "completed_without_usage"
	}
	if !sellerUsagePlausible(true, promptTok, compTok, promptBound, maxTokens) {
		return 0, 0, 0, 0, false, false, true
	}
	return promptTok, cachedTok, min(compTok, text/2+64), visualTok, false, true, false
}

// estimateRoutedGrossCredits mirrors the Coordinator's routed text pricing
// (hold clamps, ceiling rounding, cache rate at most the prompt rate). It
// bases the provisional quote and, without a close response, the spend.
func estimateRoutedGrossCredits(admit routedBillingAdmitResponse, promptTok, cachedTok, compTok int64, useBound, useBoundObserved bool, maxPrompt, maxOutput int64) int64 {
	maxP, maxC := max(maxPrompt, 0), max(maxOutput, 0)
	if admit.UnlimitedApplied || admit.PassApplied || admit.FreeAccessApplied {
		return 0
	}
	if useBound {
		if !useBoundObserved || (admit.Funding != "" && admit.Funding != "prepaid") {
			return admit.BoundCredits
		}
		clampedP := min(max(promptTok, 0), maxP)
		clampedC := min(max(compTok, 0), maxC)
		validObs := promptTok >= 0 && compTok >= 0 && (clampedP > 0 || (maxP <= 0 && clampedC > 0))
		if !validObs {
			return admit.BoundCredits
		}
		promptTok, compTok, cachedTok = clampedP, clampedC, 0
	}
	if admit.PromptRatePerMtok <= 0 || admit.CompletionRateMtok <= 0 || admit.GlobalMultiplierPPM <= 0 {
		if useBound {
			return admit.BoundCredits
		}
		return 0
	}
	// Per-count clamps to the hold bounds, as the Coordinator applies them.
	promptTok, compTok = min(max(promptTok, 0), maxP), min(max(compTok, 0), maxC)
	cachedTok = min(max(cachedTok, 0), promptTok)
	cacheRate := admit.PromptCacheHitRatePerMtok
	if cacheRate <= 0 || cacheRate > admit.PromptRatePerMtok {
		cacheRate = admit.PromptRatePerMtok
	}
	promptUnitRate := admit.PromptRatePerMtok
	if useBound && useBoundObserved && admit.PromptCacheWritePPM > 1_000_000 && promptTok > 0 {
		// Mirror Coordinator RoutedCacheWriteRate (ceil(promptRate * writePPM / 1_000_000)).
		wr := new(big.Int).Mul(big.NewInt(admit.PromptRatePerMtok), big.NewInt(admit.PromptCacheWritePPM))
		denom := big.NewInt(1_000_000)
		wr.Add(wr, new(big.Int).Sub(denom, big.NewInt(1)))
		wr.Quo(wr, denom)
		if !wr.IsInt64() {
			return admit.BoundCredits
		}
		promptUnitRate = wr.Int64()
		cachedTok = 0
	}
	n := new(big.Int).Mul(big.NewInt(promptTok-cachedTok), big.NewInt(promptUnitRate))
	n.Add(n, new(big.Int).Mul(big.NewInt(cachedTok), big.NewInt(cacheRate)))
	n.Add(n, new(big.Int).Mul(big.NewInt(compTok), big.NewInt(admit.CompletionRateMtok)))
	n.Mul(n, big.NewInt(admit.GlobalMultiplierPPM))
	d := big.NewInt(1_000_000_000_000)
	n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
	n.Quo(n, d)
	if !n.IsInt64() || ((useBound || admit.BoundCredits > 0) && n.Int64() > admit.BoundCredits) {
		return admit.BoundCredits
	}
	return n.Int64()
}

// sellerCloseAttribution fills the seller close fields; the quote is
// provisional and the Coordinator clamps or zeroes it.
func sellerCloseAttribution(req *routedBillingCloseRequest, sv *sellerServed, admit routedBillingAdmitResponse, maxPrompt, maxOutput int64) {
	if !sv.resolveHoldSeller() {
		return
	}
	gross := estimateRoutedGrossCredits(admit, req.PromptTokens, req.CachedPromptTokens, req.CompletionTokens, req.UseBound, req.UseBoundObserved, maxPrompt, maxOutput)
	req.SupplierOfferID = sv.recordedOfferID
	req.SellerAccountID = sv.recordedSellerAccountID
	req.SellerPayoutAddress = sv.recordedPayoutAddress
	req.SellerEarnedCredits = sv.lease.Offer.SellerEarnedCredits(gross)
}

// recordSellerSpend counts the gross charge against the offer's daily cap.
func (s *Server) recordSellerSpend(sr *sellerRouting, sv *sellerServed, grossCredits int64) {
	if sr == nil || sv == nil || grossCredits <= 0 {
		return
	}
	sr.enqueue(func() { s.writeSellerSpend(sr, sv, grossCredits) })
}

func (s *Server) writeSellerSpend(sr *sellerRouting, sv *sellerServed, grossCredits int64) {
	ctx, cancel := context.WithTimeout(context.Background(), sellerBookOpTimeout)
	defer cancel()
	if err := s.recordOfferSpend(ctx, sr, sv.lease.Offer, grossCredits); err != nil {
		slog.Warn("seller offer spend update failed", "offer_id", sv.lease.Offer.ID, "error", err)
	}
}

// WithSellerMarketplace enables seller routing (see SetSellerMarketplace).
func WithSellerMarketplace(book *sellermarket.OrderBook, client *http.Client) Option {
	return func(s *Server) { s.routerBackend.SetSellerMarketplace(book, client) }
}
