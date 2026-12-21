package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/outbound"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	supportWebhookQueueSize = 128
	supportWebhookWorkers   = 2
	supportWebhookTimeout   = 8 * time.Second
	// SupportWebhookSignatureHeader carries "sha256=<hex>" of HMAC-SHA256
	// over "<timestamp>.<body>".
	SupportWebhookSignatureHeader = "X-Malibu-Support-Signature"
	SupportWebhookTimestampHeader = "X-Malibu-Support-Timestamp"
)

// supportWebhookEvent is metadata only: no message bodies, emails, tokens, or
// full account ids. The agent fetches content through the admin API.
type supportWebhookEvent struct {
	EventID            string `json:"event_id"`
	Event              string `json:"event"`
	TicketID           string `json:"ticket_id"`
	MessageID          string `json:"message_id,omitempty"`
	Channel            string `json:"channel"`
	Category           string `json:"category"`
	Status             string `json:"status"`
	HandlerMode        string `json:"handler_mode"`
	HasAccount         bool   `json:"has_account"`
	AccountIDTruncated string `json:"account_id_truncated,omitempty"`
	CreatedAt          string `json:"created_at"`
}

// supportWebhookBackoff is the wait before each retry. A delivery is tried
// at most len(supportWebhookBackoff)+1 times, then logged as lost.
var supportWebhookBackoff = []time.Duration{time.Second, 4 * time.Second, 15 * time.Second}

// supportWebhookJob is one queued event: the signed body plus the metadata
// logged if the event is lost, so an operator can reconcile it.
type supportWebhookJob struct {
	body     []byte
	event    string
	eventID  string
	ticketID string
}

type supportWebhookDispatcher struct {
	url     string
	secret  []byte
	client  *http.Client
	queues  [supportWebhookWorkers]chan supportWebhookJob
	mu      sync.RWMutex
	started bool
	closed  bool
	stop    chan struct{}
	// abandonCtx is cancelled when the shutdown drain runs out of time:
	// in-flight attempts stop and still-queued jobs are logged as lost.
	abandonCtx    context.Context
	abandonCancel context.CancelFunc
	wg            sync.WaitGroup
	backoff       []time.Duration
	dropped       atomic.Int64
	sent          atomic.Int64
	failed        atomic.Int64
	retried       atomic.Int64
	now           func() time.Time
}

func newSupportWebhookDispatcher(url, secret string, now func() time.Time) *supportWebhookDispatcher {
	if url == "" || secret == "" {
		return nil
	}
	tr := outbound.NewTransport()
	d := &supportWebhookDispatcher{
		url:    url,
		secret: []byte(secret),
		client: &http.Client{
			Transport: tr,
			Timeout:   supportWebhookTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now:     now,
		stop:    make(chan struct{}),
		backoff: supportWebhookBackoff,
	}
	d.abandonCtx, d.abandonCancel = context.WithCancel(context.Background())
	perWorker := supportWebhookQueueSize / supportWebhookWorkers
	for i := range d.queues {
		d.queues[i] = make(chan supportWebhookJob, perWorker)
	}
	return d
}

func (d *supportWebhookDispatcher) startLocked() {
	if d.started || d.closed {
		return
	}
	d.started = true
	for i := range d.queues {
		ch := d.queues[i]
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			for job := range ch {
				if d.abandonCtx.Err() != nil {
					d.lose(job, "shutdown", 0, 0)
					continue
				}
				d.deliverWithRetry(job)
			}
		}()
	}
}

func (d *supportWebhookDispatcher) close(ctx context.Context) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		// Cut retry waits short; queued events still get one attempt each.
		close(d.stop)
		if d.started {
			for _, ch := range d.queues {
				close(ch)
			}
		}
	}
	started := d.started
	d.mu.Unlock()
	if !started {
		return
	}
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	// Reserve abandonWait inside ctx's deadline so the entire close (normal
	// drain plus abandon wait) stays within the caller's shutdown budget.
	var (
		attemptCtx            = ctx
		attemptCancel         context.CancelFunc
		deadline, hasDeadline = ctx.Deadline()
		abandonWait           = 2 * time.Second
	)
	if hasDeadline {
		if remaining := time.Until(deadline); remaining > 0 {
			abandonWait = min(abandonWait, remaining/2)
			attemptCtx, attemptCancel = context.WithDeadline(ctx, deadline.Add(-abandonWait))
			defer attemptCancel()
		} else {
			abandonWait = 0
		}
	}
	select {
	case <-done:
		return
	case <-attemptCtx.Done():
	}
	// Out of time: stop in-flight attempts and log every queued event as
	// lost (with its ticket id) instead of leaving them untried and unseen.
	d.abandonCancel()
	if hasDeadline {
		abandonWait = min(abandonWait, time.Until(deadline))
	}
	if abandonWait > 0 {
		timer := time.NewTimer(abandonWait)
		select {
		case <-done:
		case <-timer.C:
		}
		timer.Stop()
	}
	slog.Warn("support webhook drain timed out", "dropped", d.dropped.Load(), "failed", d.failed.Load())
}

// lose counts and logs one event that will not be delivered.
func (d *supportWebhookDispatcher) lose(job supportWebhookJob, reason string, attempts, lastStatus int) {
	d.failed.Add(1)
	slog.Error("support webhook event lost", "reason", reason, "event", job.event, "event_id", job.eventID,
		"ticket_id", job.ticketID, "attempts", attempts, "last_status", lastStatus)
}

// signSupportWebhook returns the signature header value for body at ts.
func signSupportWebhook(secret []byte, ts string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// deliverWithRetry tries a job with bounded backoff. Transport errors, 408,
// 429 and 5xx are retried; other statuses are final. Every attempt is signed
// with a fresh timestamp. A lost event is logged with its ticket id so it can
// be reconciled from GET /admin/tickets?awaiting_reply=true.
func (d *supportWebhookDispatcher) deliverWithRetry(job supportWebhookJob) {
	for attempt := 0; ; attempt++ {
		status, retryable := d.deliver(job.body)
		if status >= 200 && status <= 299 {
			d.sent.Add(1)
			return
		}
		if !retryable || attempt >= len(d.backoff) {
			d.lose(job, "delivery_failed", attempt+1, status)
			return
		}
		select {
		case <-time.After(d.backoff[attempt]):
			d.retried.Add(1)
		case <-d.stop:
			d.lose(job, "shutdown", attempt+1, status)
			return
		}
	}
}

// deliver makes one signed attempt and returns the HTTP status (0 on a
// transport error) and whether a retry may succeed.
func (d *supportWebhookDispatcher) deliver(body []byte) (int, bool) {
	ctx, cancel := context.WithTimeout(d.abandonCtx, supportWebhookTimeout)
	defer cancel()
	ts := strconv.FormatInt(d.now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return 0, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "malibu-gateway-support")
	req.Header.Set(SupportWebhookTimestampHeader, ts)
	req.Header.Set(SupportWebhookSignatureHeader, signSupportWebhook(d.secret, ts, body))
	resp, err := d.client.Do(req)
	if err != nil {
		slog.Warn("support webhook delivery attempt failed")
		return 0, true
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		slog.Warn("support webhook non-2xx", "status", resp.StatusCode)
	}
	retryable := resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return resp.StatusCode, retryable
}

// prometheus renders the dispatcher counters for /metrics.
func (d *supportWebhookDispatcher) prometheus() string {
	if d == nil {
		return ""
	}
	return "# HELP gateway_support_webhook_events_total Support webhook events by final outcome (dropped = queue full).\n" +
		"# TYPE gateway_support_webhook_events_total counter\n" +
		"gateway_support_webhook_events_total{outcome=\"sent\"} " + strconv.FormatInt(d.sent.Load(), 10) + "\n" +
		"gateway_support_webhook_events_total{outcome=\"failed\"} " + strconv.FormatInt(d.failed.Load(), 10) + "\n" +
		"gateway_support_webhook_events_total{outcome=\"dropped\"} " + strconv.FormatInt(d.dropped.Load(), 10) + "\n" +
		"# HELP gateway_support_webhook_retries_total Support webhook delivery retries.\n" +
		"# TYPE gateway_support_webhook_retries_total counter\n" +
		"gateway_support_webhook_retries_total " + strconv.FormatInt(d.retried.Load(), 10) + "\n"
}

func webhookShard(ticketID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(ticketID))
	return int(h.Sum32() % supportWebhookWorkers)
}

// enqueue never blocks the request path; events for the same ticket route to
// the same worker queue to preserve FIFO ordering.
func (d *supportWebhookDispatcher) enqueue(ev supportWebhookEvent) {
	if d == nil {
		return
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return
	}
	job := supportWebhookJob{body: body, event: ev.Event, eventID: ev.EventID, ticketID: ev.TicketID}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.dropped.Add(1)
		slog.Error("support webhook closed; event lost", "event", ev.Event, "event_id", ev.EventID, "ticket_id", ev.TicketID)
		return
	}
	d.startLocked()
	ch := d.queues[webhookShard(ev.TicketID)]
	select {
	case ch <- job:
	default:
		d.dropped.Add(1)
		slog.Error("support webhook queue full; event lost", "event", ev.Event, "event_id", ev.EventID, "ticket_id", ev.TicketID)
	}
	d.mu.Unlock()
}

func truncateAccountID(id string) string {
	if id == "" {
		return ""
	}
	r := []rune(id)
	if len(r) <= 8 {
		return string(r[:len(r)/2]) + "..."
	}
	return string(r[:8]) + "..."
}

func supportEventFor(event string, t storage.SupportTicket, messageID string, at time.Time) supportWebhookEvent {
	return supportWebhookEvent{
		EventID:            mustID("tev"),
		Event:              event,
		TicketID:           t.TicketID,
		MessageID:          messageID,
		Channel:            t.Channel,
		Category:           t.Category,
		Status:             t.Status,
		HandlerMode:        t.HandlerMode,
		HasAccount:         t.AccountID != "",
		AccountIDTruncated: truncateAccountID(t.AccountID),
		CreatedAt:          at.UTC().Format("2006-01-02T15:04:05.000000000Z"),
	}
}
