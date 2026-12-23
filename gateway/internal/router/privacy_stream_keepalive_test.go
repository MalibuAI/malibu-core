package router

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-relayblind"
)

// SPEC-049 §4.8: a privacy-class stream carries data frames and empty lines
// only. The SPEC-006-R026 keepalive that every other streaming buyer gets as
// an SSE comment is an empty line on a privacy stream, so buyer clients that
// refuse comment lines still verify a stream slower than the keepalive
// interval. Wholesale accounts, which get a keepalive at once, are covered,
// and so are blank upstream lines that carry spaces, tabs or a carriage return.
func TestPrivacyStreamKeepalivesAreEmptyLinesNotComments(t *testing.T) {
	prev := wholesaleKeepaliveInterval
	wholesaleKeepaliveInterval = 10 * time.Millisecond
	t.Cleanup(func() { wholesaleKeepaliveInterval = prev })

	frame := func(seq int, final bool) string {
		raw, err := json.Marshal(map[string]any{
			"object": relayblind.PrivacyFrameObject, "version": "privacy-response-v1",
			"seq": seq, "final": final, "ciphertext": strings.Repeat("C", 64),
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	frame0, frame1 := frame(0, false), frame(1, true)
	usage := `{"object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`

	cases := []struct {
		name, family, path  string
		wholesale, adapters bool
	}{
		{"public", relayblind.EndpointChatCompletions, "/v1/chat/completions", false, false},
		{"wholesale", relayblind.EndpointChatCompletions, "/v1/chat/completions", true, false},
		{"responses", relayblind.EndpointResponses, "/v1/responses", false, true},
		{"messages", relayblind.EndpointMessages, "/v1/messages", true, true},
	}
	for _, tc := range cases {
		name, wholesale := tc.name, tc.wholesale
		t.Run(name, func(t *testing.T) {
			res := privacyReservationFixture(t, true, tc.family)
			raw := pilotEnvelopeFixture(t, res)
			digest := sha256.Sum256(raw)
			digestText := base64.RawURLEncoding.EncodeToString(digest[:])
			upstream, _ := privacyCoordinator(t, res, raw, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(relayBlindValidatedHeader, digestText)
				setPrivacyChatEcho(w, privacyCoordinatorVerifiedAt)
				w.Header().Set(settlementModeHeader, "observe")
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)
				// Silent before the first frame and between frames, each
				// pause many keepalive intervals long.
				flusher.Flush()
				time.Sleep(80 * time.Millisecond)
				// Blank upstream lines with spaces, tabs or a carriage
				// return reach the buyer as bare empty lines.
				io.WriteString(w, "data: "+frame0+"\n \n\t\r\n\r\n\n")
				flusher.Flush()
				time.Sleep(80 * time.Millisecond)
				io.WriteString(w, "data: "+frame1+"\n\ndata: "+usage+"\n\ndata: [DONE]\n\n")
			})
			account := "privacy-keepalive-" + name
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				enablePrivacy(c)
				c.Features.ResponsesAPIEnabled = tc.adapters
				c.Features.AnthropicMessagesEnabled = tc.adapters
				c.Coordinator.BuyerURL = upstream.URL
				if wholesale {
					c.Auth.WholesaleAccountIDs = []string{account}
				}
			})
			key := createAccountAndKey(t, store, cfg, account)
			reserve := postPrivacy(h, key, "/v1/relay-blind/route-reservations", privacyReservationBody(t, res), map[string]string{privacyClassHeader: privacyClassV1})
			if reserve.Code != http.StatusOK {
				t.Fatalf("reserve %d %s", reserve.Code, reserve.Body.String())
			}
			chat := postPrivacy(h, key, tc.path, raw, privacyChatHeaders())
			if chat.Code != http.StatusOK {
				t.Fatalf("status %d %s", chat.Code, chat.Body.String())
			}
			body := chat.Body.String()
			var dataLines []string
			emptyLines := 0
			for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
				switch {
				case line == "":
					emptyLines++
				case strings.HasPrefix(line, "data: "):
					dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
				default:
					t.Fatalf("privacy stream carries a non-frame line %q in %q", line, body)
				}
			}
			want := []string{frame0, frame1, usage, "[DONE]"}
			if len(dataLines) != len(want) {
				t.Fatalf("data lines %q, want %q", dataLines, want)
			}
			for i := range want {
				if i < 2 && dataLines[i] != want[i] {
					t.Fatalf("frame %d not verbatim: %q", i, dataLines[i])
				}
			}
			if dataLines[3] != "[DONE]" {
				t.Fatalf("stream end %q", dataLines[3])
			}
			// Upstream sends seven empty lines: one after each of the four events
			// and three blank lines after frame0. Anything above that is a
			// gateway keepalive, which the slow upstream must have produced.
			if emptyLines <= 7 {
				t.Fatalf("no empty-line keepalive written (empty lines %d): %q", emptyLines, body)
			}
			used, held, err := store.DailyUsage(context.Background(), account, fixedNow().Format("2006-01-02"))
			if err != nil || used != 6 || held != 0 {
				t.Fatalf("used=%d held=%d err=%v", used, held, err)
			}
		})
	}
}
