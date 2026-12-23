package handoff

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

const (
	// attemptTimeout is longer than the peer's own limit for one call.
	attemptTimeout = callTimeout + 10*time.Second
	retryPause     = 200 * time.Millisecond
)

// Client runs store calls on the peer.
type Client struct {
	http     *http.Client
	url      string
	owner    string
	database string
}

// NewClient returns a Client. transport must reach only the verified peer, at
// baseURL. owner is this gateway's name on reservations, database the
// identity of its database.
func NewClient(baseURL string, transport http.RoundTripper, owner, database string) *Client {
	return &Client{
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		url:      strings.TrimRight(baseURL, "/") + replica.AnswersPath,
		owner:    owner,
		database: database,
	}
}

// errNotTaken: the peer did not run the call and may do so later.
var errNotTaken = errors.New("the peer did not take the call")

// call runs method on the peer and stores what it returns in results. It
// repeats the call, with the same id, until there is an answer: the peer may
// be starting, or an answer may have been lost. ctx counts only until the call
// is sent. From then on it may have taken effect, and only the answer tells.
func (c *Client) call(ctx context.Context, method string, limit time.Duration, results []any, args []any) error {
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	req := wireCall{ID: hex.EncodeToString(id[:]), Owner: c.owner, Database: c.database, Contract: Contract, Method: method, Args: make([]json.RawMessage, len(args))}
	for i, arg := range args {
		raw, err := json.Marshal(arg)
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		req.Args[i] = raw
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	until := time.Now().Add(limit)
	var res wireResult
	for tries := 1; ; tries++ {
		if res, err = c.attempt(body, time.Until(until)); err == nil {
			break
		}
		if !errors.Is(err, errNotTaken) {
			return fmt.Errorf("%s: %w", method, err)
		}
		if time.Until(until) < retryPause {
			slog.Error("handoff: the new primary did not answer", "method", method, "tries", tries, "error", err)
			return fmt.Errorf("%s: %w: %w", method, ErrNoPrimary, err)
		}
		time.Sleep(retryPause)
	}
	if res.Error != nil && len(res.Results) == 0 {
		return res.Error.err()
	}
	if len(res.Results) != len(results) {
		return fmt.Errorf("%s: the peer returned %d results instead of %d", method, len(res.Results), len(results))
	}
	for i, raw := range res.Results {
		if err := json.Unmarshal(raw, results[i]); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
	}
	return res.Error.err()
}

func (c *Client) attempt(body []byte, left time.Duration) (wireResult, error) {
	var res wireResult
	ctx, cancel := context.WithTimeout(context.Background(), min(left, attemptTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return res, errors.Join(errNotTaken, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCallBytes+1))
	switch {
	case err != nil:
		return res, errors.Join(errNotTaken, err)
	case resp.StatusCode == http.StatusBadRequest:
		return res, fmt.Errorf("the peer refused the call: %s", bytes.TrimSpace(raw[:min(len(raw), 256)]))
	case resp.StatusCode != http.StatusOK:
		return res, fmt.Errorf("%w: status %d", errNotTaken, resp.StatusCode)
	case len(raw) > maxCallBytes:
		return res, errors.New("the peer's result is too large")
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, errors.Join(errNotTaken, err)
	}
	return res, nil
}
