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

type supportWebhookDispatcher struct {
	url     string
	secret  []byte
	client  *http.Client
	queues  [supportWebhookWorkers]chan []byte
	mu      sync.RWMutex
	started bool
	closed  bool
	wg      sync.WaitGroup
	dropped atomic.Int64
	sent    atomic.Int64
	failed  atomic.Int64
	now     func() time.Time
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
		now: now,
	}
	perWorker := supportWebhookQueueSize / supportWebhookWorkers
	for i := range d.queues {
		d.queues[i] = make(chan []byte, perWorker)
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
			for body := range ch {
				d.deliver(body)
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
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("support webhook drain timed out", "dropped", d.dropped.Load(), "failed", d.failed.Load())
	}
}

// signSupportWebhook returns the signature header value for body at ts.
func signSupportWebhook(secret []byte, ts string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (d *supportWebhookDispatcher) deliver(body []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), supportWebhookTimeout)
	defer cancel()
	ts := strconv.FormatInt(d.now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		d.failed.Add(1)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "malibu-gateway-support")
	req.Header.Set(SupportWebhookTimestampHeader, ts)
	req.Header.Set(SupportWebhookSignatureHeader, signSupportWebhook(d.secret, ts, body))
	resp, err := d.client.Do(req)
	if err != nil {
		d.failed.Add(1)
		slog.Warn("support webhook delivery failed")
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		d.failed.Add(1)
		slog.Warn("support webhook non-2xx", "status", resp.StatusCode)
		return
	}
	d.sent.Add(1)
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
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.startLocked()
	ch := d.queues[webhookShard(ev.TicketID)]
	select {
	case ch <- body:
	default:
		d.dropped.Add(1)
		slog.Warn("support webhook queue full; event dropped", "event", ev.Event)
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
