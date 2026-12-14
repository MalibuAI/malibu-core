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
	Headers map[string]string `json:"headers"`
}

// BuildResendRequest returns the JSON body and headers of a Resend send.
// Exported for tests.
func (c ResendClient) BuildResendRequest(msg Message) ([]byte, http.Header, error) {
	if msg.To == "" || msg.Subject == "" || msg.HTML == "" || msg.Text == "" || msg.UnsubscribeURL == "" || msg.IdempotencyKey == "" {
		return nil, nil, errors.New("email message incomplete")
	}
	if strings.ContainsAny(msg.UnsubscribeURL, "<>\r\n ") {
		return nil, nil, errors.New("unsubscribe url not header safe")
	}
	body, err := json.Marshal(resendRequest{
		From:    c.From,
		To:      []string{msg.To},
		Subject: msg.Subject,
		HTML:    msg.HTML,
		Text:    msg.Text,
		ReplyTo: c.ReplyTo,
		Headers: map[string]string{
			// RFC 8058 one-click unsubscribe; required by Gmail and Yahoo
			// for bulk senders.
			"List-Unsubscribe":      "<" + msg.UnsubscribeURL + ">",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		},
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
// Idempotency-Key makes a retry of an accepted send a no-op. Errors carry
// only the HTTP status, never the response body or the recipient.
func (c ResendClient) Send(ctx context.Context, msg Message) (string, error) {
	body, headers, err := c.BuildResendRequest(msg)
	if err != nil {
		return "", err
	}
	if c.DryRun {
		return DryRunMessageID, nil
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: resendTimeout}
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
		return "", resendDefaultBackoff, errors.New("resend request failed")
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, resendResponseLimit))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", retryAfterDelay(resp.Header.Get("Retry-After")), fmt.Errorf("resend status %d", resp.StatusCode)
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
