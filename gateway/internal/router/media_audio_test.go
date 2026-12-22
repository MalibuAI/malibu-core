package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// voiceRig is a gateway behind a real HTTP server, a fake coordinator media
// lane that tracks each hold, and two fake voice upstreams.
type voiceRig struct {
	t     *testing.T
	s     *Server
	url   string
	key   string
	store *sqlite.Store
	jnl   *journal.Journal

	mu     sync.Mutex
	admits []mediaBillingAdmitRequest
	closes map[string]mediaBillingCloseRequest // by request id
	// admitFn refuses an admit by returning a status and code.
	admitFn func(a mediaBillingAdmitRequest, n int) (int, string)
	// closeDown answers that many closes with 503.
	closeDown int

	hits [2]int
	up   [2]http.HandlerFunc
	last *http.Request
	body []byte
}

func newVoiceRig(t *testing.T, mutate ...func(*config.Config)) *voiceRig {
	t.Helper()
	rig := &voiceRig{t: t, closes: map[string]mediaBillingCloseRequest{}}
	var ups [2]string
	for i := range ups {
		i := i
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rig.mu.Lock()
			rig.hits[i]++
			h := rig.up[i]
			if r.Header.Get("Upgrade") == "" {
				rig.body, _ = io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(rig.body))
			}
			rig.last = r
			rig.mu.Unlock()
			if h == nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			h(w, r)
		}))
		t.Cleanup(srv.Close)
		ups[i] = srv.URL
	}
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case mediaBillingAdmitPath:
			var a mediaBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&a)
			rig.mu.Lock()
			rig.admits = append(rig.admits, a)
			n, fn := len(rig.admits), rig.admitFn
			rig.mu.Unlock()
			if fn != nil {
				if st, code := fn(a, n); st != 0 {
					writeJSON(w, st, map[string]any{"error": map[string]string{"code": code, "message": code}})
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": "mh_" + a.RequestID, "status": "active", "max_units": a.Units, "bound_credits": a.Units})
		case mediaBillingClosePath:
			var c mediaBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&c)
			id := strings.TrimPrefix(c.HoldID, "mh_")
			rig.mu.Lock()
			prev, again := rig.closes[id]
			held := int64(-1)
			for _, a := range rig.admits {
				if a.RequestID == id {
					held = a.Units
				}
			}
			down := rig.closeDown > 0
			if down {
				rig.closeDown--
			} else {
				rig.closes[id] = c
			}
			rig.mu.Unlock()
			if down {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if again && prev != c {
				t.Errorf("hold %s closed as %+v, then as %+v", id, prev, c)
			}
			if c.DeliveredUnits > held || (c.Outcome == "succeeded") != (c.DeliveredUnits > 0) {
				t.Errorf("hold %s of %d units closed as %+v", id, held, c)
			}
			billed := int64(0)
			if c.Outcome == "succeeded" {
				billed = c.DeliveredUnits
			}
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": c.Outcome, "billed_units": billed})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)
	both := func(model string) []config.RouterBackendAudioUpstreamConfig {
		return []config.RouterBackendAudioUpstreamConfig{
			{BaseURL: ups[0], APIKey: "key-a", UpstreamID: model + "-a"}, {BaseURL: ups[1], APIKey: "key-b", UpstreamID: model + "-b"},
		}
	}
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, ups[0])(c)
		c.RouterBackend.AudioModels = []config.RouterBackendAudioModelConfig{
			{ID: "test/tts", Kind: "speech", Aliases: []string{"tts-alias"}, Upstreams: both("up-tts"), Voices: []string{"Alloy", "Nova"}, Formats: []string{"mp3", "wav"}, MaxCharacters: 20, Speed: true},
			{ID: "test/stt", Kind: "transcription", Upstreams: both("up-stt"), MaxAudioSeconds: 100},
			{ID: "test/live", Kind: "realtime", Upstreams: both("up-live"), Voices: []string{"Alloy"}, MaxTokensPerMinute: 1000},
		}
		for _, m := range mutate {
			m(c)
		}
	})
	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jnl.Close() })
	rig.jnl = jnl
	rig.s = New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl), WithReplicationFence(ReplicationFenceHooks{Role: "primary"}))
	t.Cleanup(func() { rig.s.StopBackgroundLoops(); rig.s.DrainDemandTelemetry(context.Background()) })
	srv := httptest.NewServer(rig.s.Handler())
	t.Cleanup(srv.Close)
	// Hijacked connections outlive srv.Close.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rig.s.DrainRealtimeSessions(ctx)
	})
	rig.url, rig.store = srv.URL, store
	rig.key = createAccountAndKey(t, store, cfg, "acct-voice")
	return rig
}

func (rig *voiceRig) post(path, contentType string, body io.Reader) (int, http.Header, []byte, error) {
	rig.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, rig.url+path, body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b, err
}

// settled waits until n holds are closed and returns the closes in admit
// order.
func (rig *voiceRig) settled(n int) []mediaBillingCloseRequest {
	rig.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rig.mu.Lock()
		var out []mediaBillingCloseRequest
		for _, a := range rig.admits {
			if c, ok := rig.closes[a.RequestID]; ok {
				out = append(out, c)
			}
		}
		rig.mu.Unlock()
		if len(out) == n {
			return out
		}
		if time.Now().After(deadline) {
			rig.t.Fatalf("closed holds = %+v, want %d", out, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (rig *voiceRig) wantClose(outcome string, units int64) {
	rig.t.Helper()
	if c := rig.settled(1)[0]; c.Outcome != outcome || c.DeliveredUnits != units {
		rig.t.Fatalf("close = %+v, want %s/%d", c, outcome, units)
	}
}

func audioReply(ct, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Upstream-Secret", "leak")
		_, _ = io.WriteString(w, body)
	}
}

const speechURL, sttURL = "/v1/audio/speech", "/v1/audio/transcriptions"

func TestSpeechBillsCharactersAndStreams(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = audioReply("audio/mpeg", "MP3DATA")
	st, h, body, _ := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"TTS-alias","input":"héllo 世界","voice":"Nova","speed":1.5}`))
	if st != 200 || string(body) != "MP3DATA" || h.Get("Content-Type") != "audio/mpeg" || h.Get("X-Upstream-Secret") != "" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v %s", st, h, body)
	}
	rig.wantClose("succeeded", 8)
	a := rig.admits[0]
	if a.Kind != "speech" || a.Model != "test/tts" || a.Size != "standard" || a.Units != 8 || a.AccountID != "acct-voice" || a.KeyID == "" || a.RequestID != h.Get("X-Request-ID") {
		t.Fatalf("admit = %+v", a)
	}
	var up map[string]any
	_ = json.Unmarshal(rig.body, &up)
	if up["model"] != "up-tts-a" || up["voice"] != "Nova" || up["speed"] != 1.5 || up["response_format"] != "mp3" || rig.last.Header.Get("Authorization") != "Bearer key-a" {
		t.Fatalf("upstream = %v", up)
	}
}

func TestSpeechFallsBackOnlyBeforeAudio(t *testing.T) {
	for name, tc := range map[string]struct {
		first  int
		status int
		hitsB  int
		close  string
	}{
		"busy": {429, 200, 1, "succeeded"}, "down": {503, 200, 1, "succeeded"}, "rejected": {400, 400, 0, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newVoiceRig(t)
			rig.up[0] = func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "UPSTREAM-DETAIL", tc.first) }
			rig.up[1] = audioReply("audio/mpeg", "B")
			st, _, body, _ := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc"}`))
			if st != tc.status || rig.hits[1] != tc.hitsB || bytes.Contains(body, []byte("UPSTREAM-DETAIL")) {
				t.Fatalf("%d hits=%v %s", st, rig.hits, body)
			}
			if c := rig.settled(1)[0]; c.Outcome != tc.close {
				t.Fatalf("close = %+v", c)
			}
		})
	}
}

func TestSpeechFailuresAreRefunded(t *testing.T) {
	t.Run("json error with status 200", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = audioReply("application/json", `{"error":"UPSTREAM-DETAIL"}`)
		st, _, body, _ := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc"}`))
		if st != 502 || bytes.Contains(body, []byte("UPSTREAM-DETAIL")) {
			t.Fatalf("%d %s", st, body)
		}
		rig.wantClose("failed", 0)
	})
	t.Run("cut off mid-stream", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = io.WriteString(w, "PART")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		st, _, _, err := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc"}`))
		if st != 200 || err == nil {
			t.Fatalf("a truncated answer must not look complete: %d %v", st, err)
		}
		rig.wantClose("failed", 0)
	})
}

func TestSpeechDisconnectIsCharged(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 4096)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, rig.url+speechURL, strings.NewReader(`{"model":"test/tts","input":"abc"}`))
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = resp.Body.Read(make([]byte, 10))
	cancel()
	rig.wantClose("succeeded", 3)
}

// TestSpeechSlowReaderIsCharged: a buyer who stops reading until the upstream
// gives up has still had the work done.
func TestSpeechSlowReaderIsCharged(t *testing.T) {
	setRealtime(t, &speechStallMin, 500*time.Millisecond)
	rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[0].TimeoutSeconds = 1 })
	broke := make(chan struct{})
	rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		defer close(broke)
		for i := 0; i < 64; i++ {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(1500 * time.Millisecond))
			if _, err := w.Write(make([]byte, 1<<20)); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
		t.Error("the upstream was never held up")
	}
	req, _ := http.NewRequest(http.MethodPost, rig.url+speechURL, strings.NewReader(`{"model":"test/tts","input":"abc"}`))
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	<-broke
	if _, err := io.Copy(io.Discard, resp.Body); err == nil {
		t.Fatal("a truncated answer must not look complete")
	}
	rig.wantClose("succeeded", 3)
}

func TestSpeechFailureAfterABriefLagIsNotTheBuyers(t *testing.T) {
	setRealtime(t, &speechStallMin, 30*time.Millisecond)
	run := func(after int, lag time.Duration) *speechPipe {
		pipe := &speechPipe{}
		pipe.cond = sync.NewCond(&pipe.mu)
		clock := time.NewTimer(time.Hour)
		defer clock.Stop()
		body := io.MultiReader(bytes.NewReader(make([]byte, audioSpeechWindow+after)), iotest.ErrReader(io.ErrUnexpectedEOF))
		go pipe.fill(body, clock, time.Now().Add(time.Hour))
		time.Sleep(lag)
		for len(pipe.next()) > 0 {
		}
		return pipe
	}
	if p := run(100, 100*time.Millisecond); !p.stalled || p.err == nil {
		t.Fatal("a failure right after a long wait is the buyer's doing")
	}
	if p := run(audioSpeechResumed+1<<20, 100*time.Millisecond); p.stalled {
		t.Fatal("the upstream had recovered from the wait")
	}
	if p := run(100, 0); p.stalled {
		t.Fatal("no long wait")
	}
}

func TestSpeechTimeoutsAreLimited(t *testing.T) {
	rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[0].TimeoutSeconds = 1 })
	rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for r.Context().Err() == nil {
			_, _ = w.Write([]byte("MP3"))
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}
	for i, want := range []int{200, 200, 200, 429} {
		st, _, _, err := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc"}`))
		if st != want || (st == 200) != (err != nil) {
			t.Fatalf("request %d: %d %v", i, st, err)
		}
	}
	for _, c := range rig.settled(3) {
		if c.Outcome != "timed_out" {
			t.Fatalf("close = %+v", c)
		}
	}
}

// TestSpeechDeliveryLimits: the time limits end a delivery to a slow reader,
// and only the plain one is the buyer's to pay.
func TestSpeechDeliveryLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		limit   *time.Duration
		during  func(*voiceRig)
		outcome string
		bill    int64
	}{
		"too slow": {&speechMaxTime, func(*voiceRig) {}, "succeeded", 3},
		"fenced":   {&speechFenceTime, func(r *voiceRig) { r.s.replicationFence.fenced.Store(true) }, "failed", 0},
		"shutdown": {nil, func(r *voiceRig) { r.s.imageDrain.aborted(); r.s.imageDrain.cancel() }, "failed", 0},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.limit != nil {
				setRealtime(t, tc.limit, 500*time.Millisecond)
			}
			rig := newVoiceRig(t)
			rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				for r.Context().Err() == nil {
					if _, err := w.Write(make([]byte, 64<<10)); err != nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
			req, _ := http.NewRequest(http.MethodPost, rig.url+speechURL, strings.NewReader(`{"model":"test/tts","input":"abc"}`))
			req.Header.Set("Authorization", "Bearer "+rig.key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			go func() { time.Sleep(50 * time.Millisecond); tc.during(rig) }()
			// A slow reader: writes go through, but the end never comes.
			for buf := make([]byte, 64<<10); err == nil; time.Sleep(2 * time.Millisecond) {
				_, err = resp.Body.Read(buf)
			}
			if err == io.EOF {
				t.Fatal("a truncated answer must not look complete")
			}
			rig.wantClose(tc.outcome, tc.bill)
		})
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

// TestSpeechSizeCap: audio is cut at the cap, which is not a timeout.
func TestSpeechSizeCap(t *testing.T) {
	pipe := &speechPipe{}
	pipe.cond = sync.NewCond(&pipe.mu)
	clock := time.NewTimer(time.Hour)
	defer clock.Stop()
	go pipe.fill(endless{}, clock, time.Now().Add(time.Hour))
	got := 0
	for {
		b := pipe.next()
		if len(b) == 0 {
			break
		}
		got += len(b)
	}
	if !pipe.capped || pipe.late || pipe.err == nil || got > audioSpeechMaxBytes+audioSpeechWindow {
		t.Fatalf("capped = %v, late = %v, err = %v, %d bytes", pipe.capped, pipe.late, pipe.err, got)
	}
}

func TestSpeechDeliveryTime(t *testing.T) {
	half, slowest := 0.5, 0.25
	for _, tc := range []struct {
		chars int
		speed *float64
		want  time.Duration
	}{{3, nil, 15 * time.Minute}, {6000, nil, 25 * time.Minute}, {4800, &half, 40 * time.Minute}, {10_000, &slowest, 45 * time.Minute}} {
		if got := (speechJob{input: strings.Repeat("语", tc.chars), speed: tc.speed}).deliveryTime(); got != tc.want {
			t.Errorf("%d characters: %s, want %s", tc.chars, got, tc.want)
		}
	}
}

// TestSpeechClockStopsWithTheUpstream: time the buyer takes to read what is
// left is not the upstream's.
func TestSpeechClockStopsWithTheUpstream(t *testing.T) {
	pipe := &speechPipe{}
	pipe.cond = sync.NewCond(&pipe.mu)
	fired := make(chan struct{})
	clock := time.AfterFunc(50*time.Millisecond, func() { close(fired) })
	pipe.fill(io.MultiReader(strings.NewReader("MP3"), iotest.ErrReader(io.ErrUnexpectedEOF)), clock, time.Now().Add(50*time.Millisecond))
	select {
	case <-fired:
		t.Fatal("the clock ran on")
	case <-time.After(150 * time.Millisecond):
	}
	if pipe.late || pipe.err == nil {
		t.Fatalf("late = %v, err = %v", pipe.late, pipe.err)
	}
}

func TestSpeechInstructionsAreBilled(t *testing.T) {
	rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[0].Instructions = true })
	rig.up[0] = audioReply("audio/mpeg", "MP3")
	rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc","instructions":"slow"}`))
	rig.wantClose("succeeded", 7)
}

func TestSpeechValidationNeverAdmits(t *testing.T) {
	rig := newVoiceRig(t)
	for body, want := range map[string]int{
		`{"model":"nope","input":"a"}`:                                        404,
		`{"model":"test/stt","input":"a"}`:                                    404,
		`{"model":"test/tts","input":" "}`:                                    400,
		`{"model":"test/tts","input":"` + strings.Repeat("é", 21) + `"}`:      400,
		`{"model":"test/tts","input":"a","voice":"nova"}`:                     400,
		`{"model":"test/tts","input":"a","response_format":"ogg"}`:            400,
		`{"model":"test/tts","input":"a","speed":9}`:                          400,
		`{"model":"test/tts","input":"a","instructions":"x"}`:                 400,
		`{"model":"test/tts","input":"a","voice_settings":{}}`:                400,
		`{"model":"test/tts","input":"a"} {"model":"test/tts"}`:               400,
		`{"model":"test/tts","input":"a","stream_format":"sse"}`:              400,
		`{"model":"test/tts","input":"` + strings.Repeat("a", 600<<10) + `"}`: 413,
	} {
		if st, _, b, _ := rig.post(speechURL, "application/json", strings.NewReader(body)); st != want {
			t.Errorf("%.60s: %d %s, want %d", body, st, b, want)
		}
	}
	if len(rig.admits) != 0 || rig.hits[0] != 0 {
		t.Fatalf("admits=%d hits=%v", len(rig.admits), rig.hits)
	}
}

func TestVoiceRefusals(t *testing.T) {
	rig := newVoiceRig(t)
	rig.admitFn = func(mediaBillingAdmitRequest, int) (int, string) { return 402, "insufficient_balance" }
	st, _, body, _ := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"a"}`))
	if st != 402 || rig.hits[0] != 0 || bytes.Contains(body, []byte("mage")) {
		t.Fatalf("%d hits=%v %s", st, rig.hits, body)
	}
	resp, err := http.Post(rig.url+speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	restricted := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[0].AllowedAccounts = []string{"acct-other"} })
	if st, _, _, _ := restricted.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"a"}`)); st != 404 {
		t.Fatalf("restricted model: %d", st)
	}
}

func testWAV(seconds float64) []byte {
	const rate = 8000
	data := make([]byte, int(seconds*rate)*2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(data)))
	b.WriteString("WAVEfmt ")
	// The byte-rate field (1) lies on purpose: it must not be used.
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Size           uint32
		Tag, Ch        uint16
		Rate, ByteRate uint32
		Align, Bits    uint16
	}{16, 1, 1, rate, 1, 2, 16})
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

func sttForm(file []byte, fields ...string) (string, io.Reader) {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for i := 0; i+1 < len(fields); i += 2 {
		_ = mw.WriteField(fields[i], fields[i+1])
	}
	if file != nil {
		w, _ := mw.CreateFormFile("file", "../../evil.wav")
		_, _ = w.Write(file)
	}
	_ = mw.Close()
	return mw.FormDataContentType(), &b
}

func TestTranscriptionBillsSeconds(t *testing.T) {
	mp3 := append([]byte("ID3"), make([]byte, 2500)...) // states no length: held by its size
	for name, tc := range map[string]struct {
		file       []byte
		reply      string
		held, bill int64
		status     int
	}{
		"wav length is held":         {testWAV(2.5), `{"text":"hi","usage":{"seconds":2.5}}`, 3, 3, 200},
		"codec padding is ignored":   {testWAV(3), `{"text":"hi","duration":3.4}`, 3, 3, 200},
		"longer than the file says":  {testWAV(2.5), `{"text":"hi","usage":{"seconds":99}}`, 3, 0, 400},
		"our count is never billed":  {testWAV(1), `{"text":"hi"}`, 1, 0, 502},
		"tokens are no length":       {testWAV(1), `{"text":"hi","usage":{"type":"tokens","total_tokens":9}}`, 1, 0, 502},
		"reported seconds round up":  {mp3, `{"text":"hi","usage":{"type":"duration","seconds":4.2}}`, 79, 5, 200},
		"duration is used":           {mp3, `{"text":"hi","duration":7}`, 79, 7, 200},
		"longer than the limit":      {mp3, `{"text":"hi","duration":1e30}`, 79, 0, 400},
		"no length is refunded":      {mp3, `{"text":"hi"}`, 79, 0, 502},
		"an answer without text":     {mp3, `{"duration":7}`, 79, 0, 502},
		"silence is a valid answer":  {mp3, `{"text":"","duration":7}`, 79, 7, 200},
		"negative length is refused": {mp3, `{"text":"hi","duration":-1}`, 79, 0, 502},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newVoiceRig(t)
			rig.up[0] = audioReply("application/json", tc.reply)
			ct, form := sttForm(tc.file, "model", "test/stt", "language", "en")
			st, _, body, _ := rig.post(sttURL, ct, form)
			if st != tc.status {
				t.Fatalf("%d %s", st, body)
			}
			outcome := "succeeded"
			if tc.status != 200 {
				outcome = "failed"
			}
			rig.wantClose(outcome, tc.bill)
			if a := rig.admits[0]; a.Units != tc.held || a.Kind != "transcription" {
				t.Fatalf("admit = %+v", a)
			}
			if tc.status == 200 && !strings.Contains(string(body), fmt.Sprintf(`"usage":{"type":"duration","seconds":%d}`, tc.bill)) {
				t.Fatalf("body = %s", body)
			}
			if bytes.Contains(rig.body, []byte("evil")) || !bytes.Contains(rig.body, []byte("up-stt-a")) {
				t.Fatal("caller file name or public model id was sent upstream")
			}
		})
	}
}

func TestTranscriptionFormats(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = audioReply("application/json", `{"task":"transcribe","language":"en","duration":1,"text":"hi","segments":[{"id":"seg_0","start":0,"end":1,"text":"hi","tokens":[1],"provider":"X"}],"provider":"X"}`)
	ct, form := sttForm(testWAV(1), "model", "test/stt", "response_format", "verbose_json", "timestamp_granularities[]", "segment")
	st, _, body, _ := rig.post(sttURL, ct, form)
	if st != 200 || !bytes.Contains(body, []byte(`"segments":[{"end":1,"id":"seg_0"`)) || bytes.Contains(body, []byte("provider")) {
		t.Fatalf("%d %s", st, body)
	}
	ct, form = sttForm(testWAV(1), "model", "test/stt", "response_format", "text")
	if st, h, body, _ := rig.post(sttURL, ct, form); st != 200 || string(body) != "hi" || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		t.Fatalf("%d %s", st, body)
	}
}

func TestTranscriptionVerboseUpstream(t *testing.T) {
	rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[1].RequestVerboseJSON = true })
	rig.up[0] = audioReply("application/json", `{"text":"hi","duration":1,"segments":[]}`)
	ct, form := sttForm(testWAV(1), "model", "test/stt")
	st, _, body, _ := rig.post(sttURL, ct, form)
	if st != 200 || bytes.Contains(body, []byte("duration\":1")) || !bytes.Contains(rig.body, []byte("verbose_json")) {
		t.Fatalf("%d %s", st, body)
	}
}

func TestTranscriptionValidationNeverAdmits(t *testing.T) {
	rig := newVoiceRig(t)
	for name, tc := range map[string]struct {
		file   []byte
		fields []string
		want   int
	}{
		"model":       {testWAV(1), []string{"model", "test/tts"}, 404},
		"no file":     {nil, []string{"model", "test/stt"}, 400},
		"not audio":   {[]byte("#EXTM3U\nhttp://internal/secret.mp3\n"), []string{"model", "test/stt"}, 400},
		"too long":    {testWAV(101), []string{"model", "test/stt"}, 400},
		"twice":       {testWAV(1), []string{"model", "test/stt", "prompt", "a", "prompt", "b"}, 400},
		"unsafe":      {testWAV(1), []string{"model", "test/stt", "prompt", "childporn"}, 400},
		"stream":      {testWAV(1), []string{"model", "test/stt", "stream", "true"}, 400},
		"format":      {testWAV(1), []string{"model", "test/stt", "response_format", "srt"}, 400},
		"unknown":     {testWAV(1), []string{"model", "test/stt", "url", "http://x"}, 400},
		"temp":        {testWAV(1), []string{"model", "test/stt", "temperature", "NaN"}, 400},
		"two formats": {append(append(testWAV(1)[:36:36], testWAV(1)[12:36]...), testWAV(1)[36:]...), []string{"model", "test/stt"}, 400},
		"too large":   {append(testWAV(1), make([]byte, audioFileMaxBody)...), []string{"model", "test/stt"}, 413},
	} {
		ct, form := sttForm(tc.file, tc.fields...)
		if st, _, b, _ := rig.post(sttURL, ct, form); st != tc.want {
			t.Errorf("%s: %d %s, want %d", name, st, b, tc.want)
		}
	}
	if len(rig.admits) != 0 || rig.hits[0] != 0 {
		t.Fatalf("admits=%d hits=%v", len(rig.admits), rig.hits)
	}
}

func TestTranscriptionStopsLyingFiles(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = audioReply("application/json", `{"text":"SECRET","duration":99}`)
	for i, want := range []int{400, 400, 400, 429} {
		ct, form := sttForm(testWAV(1), "model", "test/stt")
		if st, _, b, _ := rig.post(sttURL, ct, form); st != want || bytes.Contains(b, []byte("SECRET")) {
			t.Fatalf("request %d: %d %s", i, st, b)
		}
	}
	if rig.hits[0] != 3 {
		t.Fatalf("hits = %v", rig.hits)
	}
}

func TestVoiceChargeSurvivesACoordinatorOutage(t *testing.T) {
	rig := newVoiceRig(t)
	rig.closeDown = len(mediaBillingRetryWaits)
	rig.up[0] = audioReply("audio/mpeg", "MP3")
	if st, _, body, _ := rig.post(speechURL, "application/json", strings.NewReader(`{"model":"test/tts","input":"abc"}`)); st != 200 || string(body) != "MP3" {
		t.Fatalf("%d %s", st, body)
	}
	if len(rig.closes) != 0 {
		t.Fatal("the close should not have landed yet")
	}
	if _, err := rig.s.recoverSettlementJournal(context.Background(), 0, false); err != nil {
		t.Fatal(err)
	}
	rig.wantClose("succeeded", 3)
	if scan, err := rig.jnl.Scan(); err != nil || len(scan.Unsealed) != 0 {
		t.Fatalf("%v %+v", err, scan.Unsealed)
	}
}

// ---- realtime ----

func setRealtime(t *testing.T, dst *time.Duration, v time.Duration) {
	t.Helper()
	old := *dst
	*dst = v
	t.Cleanup(func() { *dst = old })
}

// realtimeUpstream greets, then answers every caller event with reply.
func realtimeUpstream(got chan<- string, reply ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = wsutil.WriteServerText(conn, []byte(`{"type":"session.created","session":{"id":"s","model":"up-live-a","instructions":"","account":"operator"},"provider":"X"}`))
		for {
			msg, err := wsutil.ReadClientText(conn)
			if err != nil {
				return
			}
			got <- string(msg)
			for _, m := range reply {
				_ = wsutil.WriteServerText(conn, []byte(m))
			}
		}
	}
}

func (rig *voiceRig) dialRealtime(model string) (*rtClient, int) {
	rig.t.Helper()
	d := ws.Dialer{Timeout: 5 * time.Second, Header: ws.HandshakeHeaderHTTP{"Authorization": {"Bearer " + rig.key}}}
	conn, br, _, err := d.Dial(context.Background(), "ws"+strings.TrimPrefix(rig.url, "http")+"/v1/realtime?model="+model)
	if err != nil {
		if st, ok := err.(ws.StatusError); ok {
			return nil, int(st)
		}
		rig.t.Fatal(err)
	}
	rig.t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var rw io.ReadWriter = conn
	if br != nil {
		rw = struct {
			io.Reader
			io.Writer
		}{br, conn}
	}
	return &rtClient{t: rig.t, rw: rw, close: func() { conn.Close() }}, 101
}

type rtClient struct {
	t     *testing.T
	rw    io.ReadWriter
	close func()
}

func (c *rtClient) send(msg string) {
	c.t.Helper()
	if err := wsutil.WriteClientText(c.rw, []byte(msg)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *rtClient) next() string {
	c.t.Helper()
	msg, err := wsutil.ReadServerText(c.rw)
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	return string(msg)
}

// end reads raw frames to the close frame (wsutil refuses the registered
// code 1012) and returns the last event and the close.
func (c *rtClient) end() (last string, closed wsutil.ClosedError) {
	c.t.Helper()
	for {
		f, err := ws.ReadFrame(c.rw)
		if err != nil {
			c.t.Fatalf("no close frame: %v", err)
		}
		switch f.Header.OpCode {
		case ws.OpText:
			last = string(f.Payload)
		case ws.OpClose:
			closed.Code, closed.Reason = ws.ParseCloseFrameData(f.Payload)
			return last, closed
		}
	}
}

func TestRealtimeRelaysAndBills(t *testing.T) {
	rig := newVoiceRig(t)
	got := make(chan string, 10)
	rig.up[0] = realtimeUpstream(got, `{"type":"rate_limits.updated","rate_limits":[]}`, `{"type":"response.output_audio.delta","delta":"QUJD"}`)
	c, st := rig.dialRealtime("test/live")
	if st != 101 {
		t.Fatalf("status %d", st)
	}
	if m := c.next(); !strings.Contains(m, `"model":"test/live"`) || strings.Contains(m, "operator") || strings.Contains(m, "provider") {
		t.Fatalf("session.created = %s", m)
	}
	c.send(`{"type":"session.update","session":{"type":"realtime","model":"other","instructions":"be brief","audio":{"output":{"voice":"Alloy"}}}}`)
	if m := <-got; strings.Contains(m, "other") || !strings.Contains(m, "be brief") {
		t.Fatalf("upstream got %s", m)
	}
	if m := c.next(); m != `{"delta":"QUJD","type":"response.output_audio.delta"}` {
		t.Fatalf("client got %s", m)
	}
	// A refused event is answered and not forwarded; the session goes on.
	c.send(`{"type":"session.update","event_id":"e1","session":{"tools":[{"type":"mcp","server_url":"http://x"}]}}`)
	if m := c.next(); !strings.Contains(m, "unsupported_option") || !strings.Contains(m, "e1") {
		t.Fatalf("client got %s", m)
	}
	c.send(`{"type":"input_audio_buffer.append","audio":"QUJD"}`)
	if m := <-got; m != `{"audio":"QUJD","type":"input_audio_buffer.append"}` {
		t.Fatalf("upstream got %s", m)
	}
	c.close()
	rig.wantClose("succeeded", 1)
	a := rig.admits[0]
	if a.Kind != "realtime" || a.Units != 60 || a.Size != "standard" || !strings.HasPrefix(a.RequestID, "rt_") || !strings.HasSuffix(a.RequestID, "_0") {
		t.Fatalf("admit = %+v", a)
	}
	if q := rig.last.URL.RawQuery; q != "model=up-live-a" || rig.last.Header.Get("Authorization") != "Bearer key-a" {
		t.Fatalf("upstream request %q", q)
	}
}

func TestRealtimeSegmentsUntilBudgetEnds(t *testing.T) {
	setRealtime(t, &realtimeSegment, time.Second)
	setRealtime(t, &realtimeSegmentLead, 500*time.Millisecond)
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 10))
	rig.admitFn = func(_ mediaBillingAdmitRequest, n int) (int, string) {
		if n > 2 {
			return 402, "insufficient_balance"
		}
		return 0, ""
	}
	start := time.Now()
	c, _ := rig.dialRealtime("test/live")
	last, closed := c.end()
	if closed.Code != ws.StatusPolicyViolation || closed.Reason != "budget_exhausted" || !strings.Contains(last, "budget_exhausted") {
		t.Fatalf("%s %+v", last, closed)
	}
	if d := time.Since(start); d < 1900*time.Millisecond {
		t.Fatalf("ended after %s, before the paid segments were used", d)
	}
	for _, c := range rig.settled(2) {
		if c.Outcome != "succeeded" || c.DeliveredUnits != 1 {
			t.Fatalf("close = %+v", c)
		}
	}
}

func TestRealtimePrefetchedSegmentIsReleased(t *testing.T) {
	setRealtime(t, &realtimeSegmentLead, realtimeSegment-50*time.Millisecond)
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 10))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	time.Sleep(200 * time.Millisecond)
	c.close()
	closes := rig.settled(2)
	if closes[0].Outcome != "succeeded" || closes[0].DeliveredUnits != 1 || closes[1].Outcome != "cancelled" || closes[1].DeliveredUnits != 0 {
		t.Fatalf("closes = %+v", closes)
	}
}

func TestRealtimeEnds(t *testing.T) {
	greet := func(t *testing.T, rig *voiceRig) *rtClient {
		c, st := rig.dialRealtime("test/live")
		if st != 101 {
			t.Fatalf("status %d", st)
		}
		_ = c.next()
		return c
	}
	t.Run("idle", func(t *testing.T) {
		setRealtime(t, &realtimeIdleTimeout, 50*time.Millisecond)
		setRealtime(t, &realtimePing, 30*time.Millisecond)
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10))
		if _, closed := greet(t, rig).end(); closed.Code != 1000 || closed.Reason != "idle_timeout" {
			t.Fatalf("%+v", closed)
		}
		rig.wantClose("succeeded", 1)
	})
	t.Run("maximum length", func(t *testing.T) {
		rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[2].MaxSessionSeconds = 1 })
		rig.up[0] = realtimeUpstream(make(chan string, 10))
		if _, closed := greet(t, rig).end(); closed.Code != 1000 || closed.Reason != "max_session_duration" {
			t.Fatalf("%+v", closed)
		}
		rig.wantClose("succeeded", 1)
	})
	t.Run("token limit", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10), `{"type":"response.done","response":{"id":"r","usage":{"total_tokens":1001}}}`)
		c := greet(t, rig)
		c.send(`{"type":"response.create"}`)
		if _, closed := c.end(); closed.Reason != "usage_limit_exceeded" {
			t.Fatalf("%+v", closed)
		}
		// 1001 tokens at 1000 a minute cost the whole segment.
		rig.wantClose("succeeded", 60)
	})
	t.Run("binary frame", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10))
		c := greet(t, rig)
		_ = wsutil.WriteClientBinary(c.rw, []byte("x"))
		if _, closed := c.end(); closed.Code != 1008 || closed.Reason != "client_frame_rejected" {
			t.Fatalf("%+v", closed)
		}
	})
	t.Run("oversized frame", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10))
		c := greet(t, rig)
		go func() { _ = wsutil.WriteClientText(c.rw, bytes.Repeat([]byte("a"), realtimeClientMaxMessage+1)) }()
		// The unread rest of the frame can reset the connection before the
		// close frame arrives, so only the outcome is checked.
		for err := error(nil); err == nil; {
			_, err = ws.ReadFrame(c.rw)
		}
		rig.wantClose("succeeded", 1)
	})
	t.Run("restart", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10))
		c := greet(t, rig)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rig.s.DrainRealtimeSessions(ctx)
		// Drain returns only after the hold is closed.
		rig.mu.Lock()
		n := len(rig.closes)
		rig.mu.Unlock()
		if n != 1 {
			t.Fatal("drain returned before the session was settled")
		}
		if _, closed := c.end(); closed.Code != 1012 || closed.Reason != "server_restart" {
			t.Fatalf("%+v", closed)
		}
	})
	t.Run("upstream drops", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
			conn, _, _, _ := ws.UpgradeHTTP(r, w)
			conn.Close()
		}
		c, _ := rig.dialRealtime("test/live")
		if _, closed := c.end(); closed.Code != 1011 {
			t.Fatalf("%+v", closed)
		}
		// Nothing was ever delivered.
		rig.wantClose("failed", 0)
	})
}

func TestRealtimeBillsEverySecond(t *testing.T) {
	setRealtime(t, &realtimeSegment, 2*time.Second)
	setRealtime(t, &realtimeSegmentLead, 400*time.Millisecond)
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 10))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	time.Sleep(3200 * time.Millisecond)
	c.close()
	// 3.2 s: one full segment of 2 s, then 1.2 s rounded up.
	if got := rig.settled(2); got[0].DeliveredUnits != 2 || got[1].DeliveredUnits != 2 || got[1].Outcome != "succeeded" {
		t.Fatalf("closes = %+v", got)
	}
}

func TestRealtimeBillsTokens(t *testing.T) {
	created := `{"type":"response.created","response":{"id":"r1"}}`
	done := `{"type":"response.done","response":{"id":"r1","status":"cancelled","usage":{"total_tokens":500}}}`
	t.Run("a short session pays for its tokens", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10), created, done)
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create"}`)
		_, _ = c.next(), c.next()
		c.close()
		rig.wantClose("succeeded", 30) // 500 tokens at 1000 a minute
	})
	t.Run("leaving during a response", func(t *testing.T) {
		rig := newVoiceRig(t)
		got := make(chan string, 10)
		rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
			conn, _, _, err := ws.UpgradeHTTP(r, w)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = wsutil.WriteServerText(conn, []byte(`{"type":"session.created","session":{}}`))
			for {
				msg, err := wsutil.ReadClientText(conn)
				if err != nil {
					return
				}
				got <- string(msg)
				if strings.Contains(string(msg), "response.cancel") {
					_ = wsutil.WriteServerText(conn, []byte(done))
				} else {
					_ = wsutil.WriteServerText(conn, []byte(created))
				}
			}
		}
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create","event_id":"mine"}`)
		if m := <-got; strings.Contains(m, "mine") {
			t.Fatalf("upstream got %s", m)
		}
		_ = c.next()
		// Only one response runs at a time.
		c.send(`{"type":"response.create","event_id":"second","response":{"conversation":"none"}}`)
		if m := c.next(); !strings.Contains(m, "conversation_already_has_active_response") || !strings.Contains(m, "second") {
			t.Fatalf("client got %s", m)
		}
		c.close()
		if m := <-got; m != `{"response_id":"r1","type":"response.cancel"}` {
			t.Fatalf("upstream got %s", m)
		}
		rig.wantClose("succeeded", 30)
	})
	t.Run("a response that never reports", func(t *testing.T) {
		setRealtime(t, &realtimeUsageWait, 50*time.Millisecond)
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10), created)
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create"}`)
		_ = c.next()
		c.close()
		rig.wantClose("succeeded", 60)
	})
	t.Run("a response cut by an oversized event", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10), created, `{"type":"conversation.item.added","item":{"x":"`+strings.Repeat("a", realtimeUpstreamMaxMessage)+`"}}`)
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create"}`)
		if _, closed := c.end(); closed.Reason != "provider_event_too_large" {
			t.Fatalf("%+v", closed)
		}
		rig.wantClose("succeeded", 60)
	})
	t.Run("output without usage", func(t *testing.T) {
		rig := newVoiceRig(t)
		rig.up[0] = realtimeUpstream(make(chan string, 10), created, `{"type":"response.output_audio.delta","delta":"QUJD"}`,
			`{"type":"response.done","response":{"id":"r1","status":"cancelled","usage":{"total_tokens":0}}}`)
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create"}`)
		_, _, _ = c.next(), c.next(), c.next()
		c.close()
		rig.wantClose("succeeded", 60)
	})
	t.Run("never above the maximum length", func(t *testing.T) {
		rig := newVoiceRig(t, func(c *config.Config) { c.RouterBackend.AudioModels[2].MaxSessionSeconds = 20 })
		rig.up[0] = realtimeUpstream(make(chan string, 10), created, done)
		c, _ := rig.dialRealtime("test/live")
		_ = c.next()
		c.send(`{"type":"response.create"}`)
		if _, closed := c.end(); closed.Reason != "usage_limit_exceeded" {
			t.Fatalf("%+v", closed)
		}
		rig.wantClose("succeeded", 20)
	})
	t.Run("a refused response frees the slot", func(t *testing.T) {
		u := &realtimeUsage{}
		id, ok := u.begin("mine")
		if _, again := u.begin("x"); !ok || again || u.callerEvent("other") != "other" || u.callerEvent(id) != "mine" {
			t.Fatal("pending response not tracked")
		}
		if _, ok := u.begin(""); !ok {
			t.Fatal("slot still taken")
		}
	})
}

func TestRealtimeSilentUpstreamIsRefunded(t *testing.T) {
	setRealtime(t, &realtimeSilentTimeout, 50*time.Millisecond)
	rig := newVoiceRig(t)
	rig.up[0] = func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = wsutil.WriteServerText(conn, []byte(`{"type":"error","error":{"code":"insufficient_quota"}}`))
		_, _ = wsutil.ReadClientText(conn)
	}
	c, _ := rig.dialRealtime("test/live")
	last, closed := c.end()
	if closed.Reason != "provider_unavailable" || strings.Contains(last, "quota") {
		t.Fatalf("%s %+v", last, closed)
	}
	rig.wantClose("failed", 0)
}

// TestRealtimeEndIsNotDelayed: an ended session closes its connection even
// while the caller keeps sending and never reads.
func TestRealtimeEndIsNotDelayed(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 1000))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for wsutil.WriteClientMessage(c.rw, ws.OpPing, nil) == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}()
	rig.s.endRealtimeSessions()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the ended session is still open")
	}
	rig.wantClose("succeeded", 1)
}

// TestRealtimeEstimateNeedsAResponse: an unanswered request of long ago is no
// response, so nothing is estimated for it.
func TestRealtimeEstimateNeedsAResponse(t *testing.T) {
	for age, want := range map[time.Duration]int64{0: 8000, time.Hour: 4000} {
		rs := &realtimeSession{end: rtRestart}
		rs.model.MaxTokensPerMinute = 20000
		rs.usage.add(4000)
		rs.usage.done("r1", 4000)
		rs.usage.begin("")
		rs.usage.createdAt = time.Now().Add(-age)
		rs.settleUsage(nil)
		if got := rs.usage.add(0); got != want {
			t.Errorf("asked %s ago: %d tokens, want %d", age, got, want)
		}
	}
}

func TestCallerLagFades(t *testing.T) {
	var l callerLag
	l.add(2 * time.Second)
	if l.add(4*time.Second) < realtimeSlowWrite {
		t.Fatal("several slow writes add up")
	}
	l.at = l.at.Add(-20 * time.Second)
	if l.add(0) >= realtimeSlowWrite {
		t.Fatal("an early slow moment is not forgotten")
	}
}

func TestRealtimeFloodEndsTheSession(t *testing.T) {
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 1000))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	go func() {
		for wsutil.WriteClientText(c.rw, []byte(`{}`)) == nil {
		}
	}()
	for err := error(nil); err == nil; {
		_, err = ws.ReadFrame(c.rw)
	}
	rig.wantClose("succeeded", 1)
}

func TestRealtimeSegmentRefusals(t *testing.T) {
	for code, want := range map[string]string{"key_budget_exceeded": "budget_exhausted", "media_model_unpriced": "media_model_unpriced"} {
		if got := segmentRefused(&mediaBillingError{status: 402, code: code}); got.code != want {
			t.Errorf("%s: %+v", code, got)
		}
	}
	if got := segmentRefused(mediaBillingUnavailable()); got != rtBillingDown {
		t.Errorf("%+v", got)
	}
}

func TestRealtimeEndsWhenKeyIsRevoked(t *testing.T) {
	setRealtime(t, &realtimeSegment, time.Second)
	setRealtime(t, &realtimeSegmentLead, 500*time.Millisecond)
	rig := newVoiceRig(t)
	rig.up[0] = realtimeUpstream(make(chan string, 10))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	if err := rig.store.RevokeAPIKey(context.Background(), rig.admits[0].KeyID, "test", "test"); err != nil {
		t.Fatal(err)
	}
	if _, closed := c.end(); closed.Code != 1008 || closed.Reason != "access_revoked" {
		t.Fatalf("%+v", closed)
	}
	rig.wantClose("succeeded", 1)
	if len(rig.admits) != 1 {
		t.Fatalf("admits = %d", len(rig.admits))
	}
}

func TestReplicationFenceEndsRealtimeSessions(t *testing.T) {
	rig := newVoiceRig(t, func(c *config.Config) { c.Coordinator.OperatorKey = "op_secret" })
	rig.up[0] = realtimeUpstream(make(chan string, 10))
	c, _ := rig.dialRealtime("test/live")
	_ = c.next()
	if rig.s.InFlightBuyerRequests() != 1 {
		t.Fatal("an open session must count as in flight")
	}
	req, _ := http.NewRequest(http.MethodPost, rig.url+"/admin/replication/fence", strings.NewReader(`{"drain_timeout_seconds":5}`))
	req.Header.Set("Authorization", "Bearer op_secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); bytes.Contains(b, []byte("drain_timeout")) || rig.s.InFlightBuyerRequests() != 0 || !rig.s.ReplicationFenced() {
		t.Fatalf("fence: %d %s", resp.StatusCode, b)
	}
	if _, closed := c.end(); closed.Code != 1012 {
		t.Fatalf("%+v", closed)
	}
	rig.wantClose("succeeded", 1)
}

// endsDuringScan ends the job between the scan and the use of its result.
type endsDuringScan struct {
	SettlementJournal
	end func()
}

func (j endsDuringScan) Scan() (journal.ScanResult, error) {
	res, err := j.SettlementJournal.Scan()
	j.end()
	return res, err
}

func TestRecoveryLeavesAJobThatEndsDuringTheScan(t *testing.T) {
	rig := newVoiceRig(t)
	_, untrack, berr := rig.s.admitMediaHold(context.Background(), mediaBillingAdmitRequest{
		AccountID: "acct-voice", RequestID: "tts_x", Model: "test/tts", Kind: "speech", Size: mediaAudioSize, Units: 5, Funding: "auto"})
	if berr != nil {
		t.Fatalf("%+v", berr)
	}
	if _, err := rig.s.recoverSettlementJournalIn(context.Background(), endsDuringScan{rig.jnl, untrack}, 0, false, false, false); err != nil {
		t.Fatal(err)
	}
	if len(rig.closes) != 0 {
		t.Fatalf("recovery refunded a job that had just ended: %+v", rig.closes)
	}
}

func TestRealtimeConnectFailures(t *testing.T) {
	rig := newVoiceRig(t)
	if _, st := rig.dialRealtime("test/tts"); st != 404 || len(rig.admits) != 0 {
		t.Fatalf("wrong model: %d", st)
	}
	req, _ := http.NewRequest(http.MethodGet, rig.url+"/v1/realtime?model=test/live", nil)
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain GET: %d", resp.StatusCode)
	}
	// Both upstreams are down.
	if _, st := rig.dialRealtime("test/live"); st != 502 || rig.hits != [2]int{1, 1} {
		t.Fatalf("status %d hits %v", st, rig.hits)
	}
	rig.wantClose("failed", 0)
	// The second one takes over.
	rig.up[1] = realtimeUpstream(make(chan string, 10))
	c, st := rig.dialRealtime("test/live")
	if st != 101 || rig.last.URL.RawQuery != "model=up-live-b" {
		t.Fatalf("status %d", st)
	}
	c.close()
	rig.settled(2)
	rig.admitFn = func(mediaBillingAdmitRequest, int) (int, string) { return 402, "insufficient_balance" }
	if _, st := rig.dialRealtime("test/live"); st != 402 || rig.hits[1] != 2 {
		t.Fatalf("unfunded: %d hits %v", st, rig.hits)
	}
}

func TestSanitizeRealtimeClientEvent(t *testing.T) {
	m := config.RouterBackendAudioModelConfig{Voices: []string{"Alloy"}, InputTranscriptionModel: "up-asr", InputImages: true}
	for _, tc := range []struct{ in, want, code string }{
		{in: `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"x"}}}}}`, want: `{"session":{"audio":{"input":{"transcription":{"model":"up-asr"}}},"type":"realtime"},"type":"session.update"}`},
		// Duplicate keys collapse to the value that was checked.
		{in: `{"type":"response.create","response":{"tools":[{"type":"mcp"}],"tools":[]}}`, want: `{"response":{"tools":[]},"type":"response.create"}`},
		{in: `{"type":"response.create","response":{"Tools":[{"type":"mcp"}]}}`, code: "unsupported_option"},
		{in: `{"type":"response.create","response":{"tools":[{"type":"mcp"}]}}`, code: "unsupported_option"},
		{in: `{"type":"response.create","response":{"tool_choice":{"type":"mcp"}}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"prompt":{"id":"p"}}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"tracing":"auto"}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"type":"transcription"}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"audio":{"output":{"voice":"Eve"}}}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"audio":{"output":{"voice":{"id":"custom"}}}}}`, code: "unsupported_option"},
		{in: `{"type":"session.update"}`, code: "invalid_request"},
		{in: `{"type":"session.update","session":{"tools":[{"type":"function","name":"f","description":"childporn"}]}}`, code: "content_policy_violation"},
		{in: `{"type":"session.update","session":{"tools":[{"type":"function","name":"f","parameters":{"description":"csam","description":"ok"}}]}}`, code: "content_policy_violation"},
		{in: `{"type":"response.create","response":{"tool_choice":{"type":"function","name":"csam"}}}`, code: "content_policy_violation"},
		{in: `{"type":"conversation.item.create","item":{"type":"function_call","name":"any text at all","arguments":"{}"}}`, code: "invalid_request"},
		{in: `{"type":"conversation.item.delete","item_id":"any text at all"}`, code: "invalid_request"},
		{in: `{"type":"input_audio_buffer.append","audio":""}`, code: "invalid_request"},
		{in: `{"type":"conversation.item.retrieve","item_id":"i"}`, code: "unsupported_event"},
		{in: `{"type":"transcription_session.update"}`, code: "unsupported_event"},
		{in: `{"type":"input_audio_buffer.append","audio":"QQ==","x":1}`, code: "unsupported_option"},
		{in: `{"type":"conversation.item.create","item":{"type":"mcp_approval_response"}}`, code: "unsupported_option"},
		{in: `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"http://169.254.169.254/"}]}}`, code: "unsupported_option"},
		{in: `{"type":"response.create","response":{"input":[{"type":"message","content":[{"type":"input_image","image_url":"https://x"}]}]}}`, code: "unsupported_option"},
		{in: `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c","output":{"a":1}}}`, code: "invalid_request"},
		{in: `{"type":"conversation.item.create","item":{"type":"message","content":[{"type":"input_text","text":"a","image_url":"http://x"}]}}`, code: "unsupported_option"},
		{in: `{"type":"conversation.item.create","previous_item_id":{"a":1},"item":{"type":"message"}}`, code: "invalid_request"},
		{in: `{"type":"session.update","session":{"audio":{"input":{"turn_detection":{"type":"server_vad","idle_timeout_ms":5000}}}}}`, code: "unsupported_option"},
		{in: `{"type":"session.update","session":{"tools":[{"type":"function","name":"f","parameters":{"x":"` + strings.Repeat("a", realtimeEventTextMax) + `"}}]}}`, code: "invalid_request"},
		{in: `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c","output":"{}"}}`, want: `{"item":{"call_id":"c","output":"{}","type":"function_call_output"},"type":"conversation.item.create"}`},
	} {
		var ev rtObject
		if err := json.Unmarshal([]byte(tc.in), &ev); err != nil {
			t.Fatal(err)
		}
		out, _, rej := sanitizeRealtimeClientEvent(m, ev, realtimeSessionTextMax)
		code := ""
		if rej != nil {
			code = rej.code
		}
		if code != tc.code || (rej == nil && string(out) != tc.want) {
			t.Errorf("%s\n got %s %q\nwant %s %q", tc.in, out, code, tc.want, tc.code)
		}
	}
}

// TestOrdinaryToolsAreAccepted: words of different fields are not one text.
func TestOrdinaryToolsAreAccepted(t *testing.T) {
	for _, tools := range []string{
		`[{"type":"function","name":"add_patient","parameters":{"type":"object","properties":{"sex":{"enum":["male","female"]},"relationship":{"enum":["self","spouse","child"]}}}}]`,
		`[{"type":"function","name":"set_profile","parameters":{"properties":{"sex":{"type":"string"}}}},{"type":"function","name":"book_room","parameters":{"properties":{"adults":{},"children":{}}}}]`,
	} {
		var ev rtObject
		_ = json.Unmarshal([]byte(`{"type":"session.update","session":{"tools":`+tools+`}}`), &ev)
		if _, _, rej := sanitizeRealtimeClientEvent(config.RouterBackendAudioModelConfig{}, ev, realtimeSessionTextMax); rej != nil {
			t.Errorf("refused: %+v", rej)
		}
	}
	// Text that is too long is not scanned, so it takes no allowance.
	var ev rtObject
	_ = json.Unmarshal([]byte(`{"type":"session.update","session":{"tools":[{"type":"function","name":"f","description":"`+strings.Repeat("a", 600<<10)+`"}]}}`), &ev)
	if _, text, rej := sanitizeRealtimeClientEvent(config.RouterBackendAudioModelConfig{}, ev, realtimeSessionTextMax); rej == nil || text > 1<<10 {
		t.Errorf("text = %d, %+v", text, rej)
	}
}

func TestFilterRealtimeServerEvent(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		tokens   int64
	}{
		{in: `{"type":"vendor.debug"}`},
		{in: `not json`},
		{in: `{"type":"error","event_id":"e","error":{"type":"invalid_request_error","code":"invalid_value","message":"org-123 at Vendor"}}`,
			want: `{"error":{"code":"invalid_value","message":"The voice provider reported an error for this event","type":"invalid_request_error"},"event_id":"e","type":"error"}`},
		{in: `{"type":"response.done","response":{"id":"r","model":"up","status_details":{"type":"failed","error":{"code":"insufficient_quota","message":"org-123"}},"usage":{"input_tokens":3,"output_tokens":4}}}`,
			want:   `{"response":{"id":"r","status_details":{"error":{"code":"provider_error","message":"The voice provider reported an error for this event","type":"server_error"},"type":"failed"},"usage":{"input_tokens":3,"output_tokens":4}},"type":"response.done"}`,
			tokens: 7},
		{in: `{"type":"session.updated","session":{"id":"s","instructions":"You are Vendor","audio":{"input":{"transcription":{"model":"up-asr","language":"en"},"x":1}}}}`,
			want: `{"session":{"audio":{"input":{"transcription":{"language":"en"}}},"id":"s","model":"pub"},"type":"session.updated"}`},
		{in: `{"type":"response.output_item.done","item":{"id":"i","type":"message","vendor":1,"content":[{"type":"output_text","text":"a","vendor":1}]},"vendor":1}`,
			want: `{"item":{"content":[{"text":"a","type":"output_text"}],"id":"i","type":"message"},"type":"response.output_item.done"}`},
		{in: `{"type":"conversation.item.input_audio_transcription.completed","transcript":"a","usage":{"type":"duration","seconds":2}}`,
			want: `{"transcript":"a","type":"conversation.item.input_audio_transcription.completed","usage":{"seconds":2,"type":"duration"}}`, tokens: 21},
	} {
		ev, ok := filterRealtimeServerEvent("pub", []byte(tc.in), nil)
		if ok != (tc.want != "") || string(ev.out) != tc.want || ev.tokens != tc.tokens {
			t.Errorf("%s\n got %s %d\nwant %s %d", tc.in, ev.out, ev.tokens, tc.want, tc.tokens)
		}
	}
}

func TestVoiceModelsListedWithPrices(t *testing.T) {
	rig := newVoiceRig(t)
	p, ok := parseMediaRateCard([]byte(`{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"models":{
		"test/tts":{"kind":"speech","audio":{"unit":"character","credits_per_unit":30}},
		"test/stt":{"kind":"transcription","audio":{"unit":"second","credits_per_unit":100}},
		"test/live":{"kind":"realtime","audio":{"unit":"character","credits_per_unit":100}}}}`))
	if !ok {
		t.Fatal("rate card rejected")
	}
	models := rig.s.audioModels()
	if got := fmt.Sprint(p.audioPricing(models[0]), p.audioPricing(models[1])); got != "map[currency:usd per_million_characters_usd:30 unit:character] map[currency:usd per_minute_usd:0.006 per_second_usd:0.0001 unit:second]" {
		t.Fatalf("pricing = %s", got)
	}
	if p.audioPricing(models[2]) != nil {
		t.Fatal("a row with the wrong unit must not price the model")
	}
	req, _ := http.NewRequest(http.MethodGet, rig.url+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{`"modality":"speech"`, `"modality":"transcription"`, `"modality":"realtime"`, `"voices":["Alloy","Nova"]`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("models list lacks %s", want)
		}
	}
	if bytes.Contains(body, []byte("up-tts")) {
		t.Error("models list names an upstream model")
	}
}
