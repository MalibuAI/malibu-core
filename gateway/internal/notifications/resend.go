package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Message is one email to send.
type Message struct {
	To             string
	Subject        string
	HTML           string
	Text           string
	UnsubscribeURL string
	// IdempotencyKey lets the provider drop a duplicate of a send it already
	// accepted (Resend keeps keys for 24 hours).
	IdempotencyKey string
	// Transactional marks one-to-one emails (such as support ticket replies)
	// that omit RFC 8058 bulk List-Unsubscribe headers.
	Transactional bool
}

// Sender delivers a Message and returns the provider's message id.
type Sender interface {
	Send(ctx context.Context, msg Message) (string, error)
}

// ResendClient posts to Resend's /emails API with net/http only.
type ResendClient struct {
	APIURL  string
	APIKey  string
	From    string
	ReplyTo string
	DryRun  bool
	Client  *http.Client
}

// ErrTransientSend marks a retryable delivery failure (network error, HTTP 429,
// or HTTP 5xx) where the provider may not have accepted the message. Callers
// that supply a deterministic Idempotency-Key can safely retry later.
var ErrTransientSend = errors.New("email provider transient failure")

// ErrProviderStop marks a provider answer that will fail every remaining
// send of the run: the API key is missing, invalid or revoked (401/403), or
// the account's daily or monthly sending quota is used up. The scheduler
// stops the day's run on it instead of trying each remaining account.
var ErrProviderStop = errors.New("email provider refuses further sends")

// resendQuotaErrorNames are the Resend error names for an exhausted sending
// quota (https://resend.com/docs/api-reference/errors). They are not
// retried: the quota resets at the next UTC day or month.
var resendQuotaErrorNames = map[string]bool{
	"daily_quota_exceeded":   true,
	"monthly_quota_exceeded": true,
}

// DryRunMessageID is the provider id recorded for a dry-run send.
const DryRunMessageID = "dry_run"

const (
	resendTimeout       = 15 * time.Second
	resendResponseLimit = 16 << 10
)

type resendRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	Subject string            `json:"subject"`
	HTML    string            `json:"html"`
	Text    string            `json:"text"`
	ReplyTo string            `json:"reply_to,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// BuildResendRequest returns the JSON body and headers of a Resend send.
// Exported for tests.
func (c ResendClient) BuildResendRequest(msg Message) ([]byte, http.Header, error) {
	if msg.To == "" || msg.Subject == "" || msg.HTML == "" || msg.Text == "" || msg.IdempotencyKey == "" {
		return nil, nil, errors.New("email message incomplete")
	}
	if !msg.Transactional && msg.UnsubscribeURL == "" {
		return nil, nil, errors.New("email message incomplete")
	}
	var headers map[string]string
	if msg.UnsubscribeURL != "" {
		if strings.ContainsAny(msg.UnsubscribeURL, "<>\r\n ") {
			return nil, nil, errors.New("unsubscribe url not header safe")
		}
		headers = map[string]string{
			// RFC 8058 one-click unsubscribe; required by Gmail and Yahoo
			// for bulk senders.
			"List-Unsubscribe":      "<" + msg.UnsubscribeURL + ">",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		}
	}
	body, err := json.Marshal(resendRequest{
		From:    c.From,
		To:      []string{msg.To},
		Subject: msg.Subject,
		HTML:    msg.HTML,
		Text:    msg.Text,
		ReplyTo: c.ReplyTo,
		Headers: headers,
	})
	if err != nil {
		return nil, nil, err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+c.APIKey)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	h.Set("Idempotency-Key", msg.IdempotencyKey)
	h.Set("User-Agent", "malibu-gateway")
	return body, h, nil
}

// Send posts msg to Resend. A 429 or 5xx answer is retried (at most
// resendMaxAttempts in all, honoring a short Retry-After); the
// Idempotency-Key makes a retry of an accepted send a no-op. A 401, a 403 or
// an exhausted-quota answer is not retried and wraps ErrProviderStop. Errors
// carry only the HTTP status and, for a quota answer, the fixed Resend error
// name; never the response body or the recipient.
func (c ResendClient) Send(ctx context.Context, msg Message) (string, error) {
	body, headers, err := c.BuildResendRequest(msg)
	if err != nil {
		return "", err
	}
	if c.DryRun {
		return DryRunMessageID, nil
	}
	var client *http.Client
	if c.Client == nil {
		client = &http.Client{
			Timeout: resendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		// Copy the injected client and always block redirects so the
		// Authorization header is never forwarded to another host.
		cp := *c.Client
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cp
	}
	var lastErr error
	for attempt := 0; attempt < resendMaxAttempts; attempt++ {
		id, retryAfter, err := c.post(ctx, client, body, headers)
		if err == nil {
			return id, nil
		}
		lastErr = err
		if retryAfter < 0 || attempt == resendMaxAttempts-1 {
			break
		}
		t := time.NewTimer(retryAfter)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", ctx.Err()
		case <-t.C:
		}
	}
	return "", lastErr
}

// post makes one attempt. retryAfter is the wait before a retry, or -1 when
// the failure is not worth retrying.
func (c ResendClient) post(ctx context.Context, client *http.Client, body []byte, headers http.Header) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, resendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL, bytes.NewReader(body))
	if err != nil {
		return "", -1, err
	}
	req.Header = headers.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return "", resendDefaultBackoff, fmt.Errorf("resend request failed: %w", ErrTransientSend)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, resendResponseLimit))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", -1, fmt.Errorf("resend status %d: %w", resp.StatusCode, ErrProviderStop)
	}
	if resp.StatusCode >= 400 && resp.StatusCode <= 499 {
		if name := resendErrorName(payload); resendQuotaErrorNames[name] {
			return "", -1, fmt.Errorf("resend status %d %s: %w", resp.StatusCode, name, ErrProviderStop)
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", retryAfterDelay(resp.Header.Get("Retry-After")), fmt.Errorf("resend status %d: %w", resp.StatusCode, ErrTransientSend)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", -1, fmt.Errorf("resend status %d", resp.StatusCode)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &out); err != nil || out.ID == "" {
		return "", -1, errors.New("resend response missing id")
	}
	if len(out.ID) > 128 {
		out.ID = out.ID[:128]
	}
	return out.ID, 0, nil
}

// resendErrorName returns the "name" field of a Resend error body, or "".
func resendErrorName(payload []byte) string {
	var body struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return ""
	}
	return body.Name
}

const (
	resendMaxAttempts    = 3
	resendDefaultBackoff = time.Second
	resendMaxBackoff     = 10 * time.Second
)

// retryAfterDelay reads a Retry-After seconds value, bounded to
// resendMaxBackoff; anything else waits resendDefaultBackoff.
func retryAfterDelay(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return resendDefaultBackoff
	}
	d := time.Duration(n) * time.Second
	if d > resendMaxBackoff {
		d = resendMaxBackoff
	}
	return d
}
