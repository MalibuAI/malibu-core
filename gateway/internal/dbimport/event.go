package dbimport

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// ImportEventName is the dstack runtime event the importer emits. The guest
// agent extends it into RTMR3 and appends it to the event log, so a verifier
// replaying the log sees which plaintext database this CVM was seeded with.
const ImportEventName = "malibu-db-import"

const eventTimeout = 30 * time.Second

// EventEmitter records a runtime event into the TEE measurement.
type EventEmitter interface {
	Emit(ctx context.Context, event string, payload []byte) error
}

// dstackEmitter calls the dstack guest agent over its unix socket, the same
// transport ehbp's DstackSocketQuoteProvider uses for GetQuote.
//
// API (dstack guest agent 0.5.x/0.6, as implemented by the official SDK's
// emitEvent): POST /EmitEvent with JSON {"event": <name>, "payload": <hex>}.
// A 2xx reply without an "error" member is success.
type dstackEmitter struct {
	socketPath string
}

// NewDstackEmitter returns an emitter for the guest agent at socketPath.
func NewDstackEmitter(socketPath string) EventEmitter {
	return &dstackEmitter{socketPath: socketPath}
}

func (e *dstackEmitter) Emit(ctx context.Context, event string, payload []byte) error {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", e.socketPath)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: eventTimeout, Transport: transport}
	body, err := json.Marshal(map[string]string{"event": event, "payload": hex.EncodeToString(payload)})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dstack/EmitEvent", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("emit %s event: %w", event, sanitizeHTTPError(err))
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("emit %s event: read reply: %w", event, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("emit %s event: guest agent returned HTTP %d", event, resp.StatusCode)
	}
	if trimmed := bytes.TrimSpace(reply); len(trimmed) > 0 {
		var out map[string]json.RawMessage
		if json.Unmarshal(trimmed, &out) == nil {
			if msg, ok := out["error"]; ok {
				return fmt.Errorf("emit %s event: guest agent error: %s", event, strings.TrimSpace(string(msg)))
			}
		}
	}
	return nil
}
