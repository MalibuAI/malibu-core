package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-006-R041: routed voice. POST /v1/audio/speech is billed per input
// character and POST /v1/audio/transcriptions per second of audio, both on
// the coordinator media lane (SPEC-005 §2.1e). GET /v1/realtime is in
// media_realtime.go. No text, audio or transcript is logged or stored.

const (
	audioJSONMaxBody = 512 << 10
	audioFileMaxBody = 25 << 20
	// audioFormOverhead is the room for the other multipart fields.
	audioFormOverhead         = 64 << 10
	audioReadTimeout          = 60 * time.Second
	audioSpeechReadTime       = 10 * time.Second
	audioWriteTimeout         = 30 * time.Second
	audioInstructionsMaxChars = 1000
	audioPromptMaxBytes       = 4000
	// audioSpeechMaxBytes bounds one streamed speech answer.
	audioSpeechMaxBytes = 256 << 20
	// audioSpeechWindow is how far the upstream may run ahead of the buyer.
	// Past it the buyer is what holds the job up (speechPipe).
	audioSpeechWindow = 4 << 20
	// audioSpeechResumed is how much must arrive after a wait for the buyer
	// before a failure of the upstream is its own again. It is more than the
	// sockets in between hold.
	audioSpeechResumed = 8 << 20
	// audioTranscriptMaxBytes bounds one transcription answer.
	audioTranscriptMaxBytes = 16 << 20
	// mediaAudioSize is the coordinator's only size for voice jobs.
	mediaAudioSize = "standard"
)

var audioContentTypes = map[string]string{
	"mp3": "audio/mpeg", "opus": "audio/ogg", "aac": "audio/aac",
	"flac": "audio/flac", "wav": "audio/wav", "pcm": "audio/pcm",
}

var audioUpstreamTransport = cloneTransportWithHeaderTimeout(time.Duration(config.MaxImageModelTimeoutSeconds) * time.Second)

func (s *Server) audioModels() []config.RouterBackendAudioModelConfig {
	if s.routerBackend == nil {
		return nil
	}
	return s.routerBackend.cfg.AudioModels
}

func (s *Server) matchAudioModel(kind, model, accountID string) (config.RouterBackendAudioModelConfig, bool) {
	none := config.RouterBackendAudioModelConfig{}
	if config.IsPoolModelID(model) {
		return none, false
	}
	want := config.StripMalibuModelPrefix(model)
	if want == "" {
		return none, false
	}
	for _, m := range s.audioModels() {
		if m.Kind != kind || !m.AllowsAccount(accountID) {
			continue
		}
		if m.ID == want {
			return m, true
		}
		for _, a := range m.Aliases {
			if strings.ToLower(strings.TrimSpace(a)) == want {
				return m, true
			}
		}
	}
	return none, false
}

func audioModelNotFound() *imageRequestError {
	return &imageRequestError{status: http.StatusNotFound, typ: "invalid_request_error", code: "audio_model_not_found", msg: "Unknown voice model for this endpoint"}
}

func audioUpstreamFailed() *imageRequestError {
	return &imageRequestError{status: http.StatusBadGateway, typ: "server_error", code: "audio_upstream_error", msg: "Voice generation failed; you were not charged"}
}

// voiceBillingError rewords a media billing refusal, which is written for
// images, for voice callers. Status, type and code are unchanged.
func voiceBillingError(e *mediaBillingError) *mediaBillingError {
	out := *e
	switch e.code {
	case "media_billing_unavailable":
		out.msg = "Voice billing is temporarily unavailable; retry shortly"
	case "media_model_unpriced":
		out.msg = "This voice model has no active price"
	case "media_billing_unsupported":
		out.msg = "Account billing mode is unsupported for voice"
	case "insufficient_balance", "key_budget_exceeded", "allowance_exhausted":
		_, _, _, out.msg = buyerBalanceRefusal(e.coordinatorCode, "voice")
	}
	return &out
}

func writeVoiceBillingError(w http.ResponseWriter, e *mediaBillingError) {
	e = voiceBillingError(e)
	writeError(w, e.status, e.typ, e.code, e.msg)
}

// admitVoiceCaller runs every check that needs no body, in the order the
// image routes use (SPEC-006-R032 item 1), and takes a job slot.
func (s *Server) admitVoiceCaller(w http.ResponseWriter, r *http.Request, kind string, limiter *imageJobLimiter, limit int) (audioCaller, bool) {
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return audioCaller{}, false
	}
	visible := false
	for _, m := range s.audioModels() {
		visible = visible || (m.Kind == kind && m.AllowsAccount(validation.AccountID))
	}
	if !visible {
		audioModelNotFound().write(w)
		return audioCaller{}, false
	}
	if !s.refuseMediaTrustTier(w, r, &validation) {
		return audioCaller{}, false
	}
	mode, modeOK := requestedPrivacyMode(r)
	if !modeOK || len(r.Header.Values(privacyClassHeader)) > 0 {
		mode = ""
	}
	if ref := s.routedLaneRefusalFor(r, validation.AccountID, mode, validation.PrivacyRequired); ref != nil {
		writeError(w, ref.status, ref.typ, ref.code, ref.msg)
		return audioCaller{}, false
	}
	if s.imageDrain.isDraining() {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_backend_busy", "The gateway is restarting; retry shortly")
		return audioCaller{}, false
	}
	if !s.admitChatStart(w, r, validation.AccountID) || s.rejectUnfundedMediaAccount(w, r, validation.AccountID, validation.QuotaClass) {
		return audioCaller{}, false
	}
	if !limiter.acquire(validation.AccountID, limit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Too many voice jobs in progress; retry shortly")
		return audioCaller{}, false
	}
	var once sync.Once
	account := validation.AccountID
	token, _ := extractBearerToken(r.Header.Get("Authorization"))
	return audioCaller{
		accountID: account, keyID: validation.KeyID, token: token,
		release: func() { once.Do(func() { limiter.release(account) }) },
		allowModel: func(model string) bool {
			ok, _, _ := s.enforceKeyAllowedModelFor(w, r, &validation, model)
			return ok
		},
	}, true
}

type audioCaller struct {
	accountID, keyID string
	token            string
	release          func()
	// allowModel applies the key's model allowlist and writes the refusal.
	allowModel func(model string) bool
}

// audioBody is one upstream request body of known size.
type audioBody struct {
	r           io.Reader
	size        int64
	contentType string
}

// callAudioUpstream sends one request to each upstream in turn until one
// answers 200. build makes a fresh body for the upstream's model id. The
// returned response body must be closed; every other answer is consumed.
func (s *Server) callAudioUpstream(ctx context.Context, m config.RouterBackendAudioModelConfig, accept string, build func(upstreamID string) (audioBody, error)) (*http.Response, *imageRequestError) {
	client := &http.Client{Transport: audioUpstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	last := audioUpstreamFailed()
	for _, u := range m.Upstreams {
		body, err := build(u.UpstreamID)
		if err != nil {
			return nil, audioUpstreamFailed()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(u.BaseURL, "/")+m.UpstreamPath(u), body.r)
		if err != nil {
			return nil, audioUpstreamFailed()
		}
		req.Header.Set("Authorization", "Bearer "+u.APIKey)
		req.ContentLength = body.size
		req.Header.Set("Content-Type", body.contentType)
		req.Header.Set("Accept", accept)
		resp, err := client.Do(req)
		if err != nil {
			if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				return nil, audioUpstreamTimeout()
			}
			if ctx.Err() != nil {
				return nil, audioUpstreamFailed()
			}
			last = audioUpstreamFailed()
			continue
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
			return nil, &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "audio_request_rejected", msg: "Invalid request (for example format or content policy). Please check your parameters and try again. You were not charged"}
		case resp.StatusCode == http.StatusTooManyRequests:
			last = &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Service is temporarily busy. Please try again shortly. You were not charged"}
		default:
			last = audioUpstreamFailed()
		}
	}
	return nil, last
}

func audioUpstreamTimeout() *imageRequestError {
	return &imageRequestError{status: http.StatusGatewayTimeout, typ: "server_error", code: "audio_upstream_timeout", msg: "Voice request timed out; you were not charged"}
}

func voiceFailureOutcome(e *imageRequestError) string {
	if e.code == "audio_upstream_timeout" {
		return "timed_out"
	}
	return "failed"
}

func voicePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", http.MethodPost)
	writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	return false
}

// ---- POST /v1/audio/speech ----

type speechBody struct {
	Model          string   `json:"model"`
	Input          string   `json:"input"`
	Voice          *string  `json:"voice"`
	Instructions   *string  `json:"instructions"`
	ResponseFormat *string  `json:"response_format"`
	Speed          *float64 `json:"speed"`
	StreamFormat   *string  `json:"stream_format"`
	User           *string  `json:"user"`
}

type speechJob struct {
	model        config.RouterBackendAudioModelConfig
	input        string
	characters   int64
	voice        string
	format       string
	instructions string
	speed        *float64
}

func (s *Server) parseSpeech(body speechBody, accountID string) (speechJob, *imageRequestError) {
	m, ok := s.matchAudioModel(config.AudioKindSpeech, body.Model, accountID)
	if !ok {
		return speechJob{}, audioModelNotFound()
	}
	job := speechJob{model: m, input: body.Input, voice: m.Voices[0], format: m.Formats[0]}
	if strings.TrimSpace(body.Input) == "" {
		return job, badImageRequest("input is required")
	}
	// encoding/json turns invalid UTF-8 into U+FFFD, so this count is the
	// count of the text that is sent upstream.
	n := utf8.RuneCountInString(body.Input)
	if n > m.CharacterLimit() {
		return job, badImageRequest(fmt.Sprintf("input must be at most %d characters for this model", m.CharacterLimit()))
	}
	job.characters = int64(n)
	if body.Voice != nil {
		if job.voice = strings.TrimSpace(*body.Voice); !m.HasVoice(job.voice) {
			return job, badImageRequest("voice is not supported; use one of " + strings.Join(m.Voices, ", "))
		}
	}
	if body.ResponseFormat != nil {
		if job.format = config.NormalizeImageToken(*body.ResponseFormat); !m.HasFormat(job.format) {
			return job, badImageRequest("response_format is not supported; use one of " + strings.Join(m.Formats, ", "))
		}
	}
	if body.StreamFormat != nil && *body.StreamFormat != "audio" {
		return job, badImageRequest(`stream_format must be "audio"`)
	}
	if body.Instructions != nil && strings.TrimSpace(*body.Instructions) != "" {
		if !m.Instructions {
			return job, badImageRequest("instructions is not supported by this model")
		}
		if utf8.RuneCountInString(*body.Instructions) > audioInstructionsMaxChars {
			return job, badImageRequest(fmt.Sprintf("instructions must be at most %d characters", audioInstructionsMaxChars))
		}
		job.instructions = *body.Instructions
		// Some models speak what the instructions ask for, so they cost
		// the same as input.
		job.characters += int64(utf8.RuneCountInString(job.instructions))
	}
	if body.Speed != nil {
		if !m.Speed {
			return job, badImageRequest("speed is not supported by this model")
		}
		if *body.Speed < 0.25 || *body.Speed > 4 {
			return job, badImageRequest("speed must be in [0.25, 4]")
		}
		job.speed = body.Speed
	}
	if e := checkMediaLegalSafetyFloor(job.input + "\n" + job.instructions); e != nil {
		return job, e
	}
	return job, nil
}

func (s *Server) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	if !voicePost(w, r) {
		return
	}
	limit := 0
	if s.routerBackend != nil {
		limit = s.routerBackend.cfg.AudioJobConcurrency()
	}
	caller, ok := s.admitVoiceCaller(w, r, config.AudioKindSpeech, &s.audioJobs, limit)
	if !ok {
		return
	}
	defer caller.release()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(audioSpeechReadTime))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, audioJSONMaxBody))
	if err != nil {
		writeAudioBodyError(w, err)
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	var body speechBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.More() {
		badImageRequest("Request body must be a single JSON object with supported speech fields").write(w)
		return
	}
	if s.audioStrikes.blocked(caller.accountID + " speech") {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many speech jobs ran out of time; use shorter input and retry in an hour")
		return
	}
	job, reqErr := s.parseSpeech(body, caller.accountID)
	if reqErr != nil {
		reqErr.write(w)
		return
	}
	if !caller.allowModel(job.model.ID) {
		return
	}
	requestID := "tts_" + newUUID()
	w.Header().Set("X-Request-ID", requestID)
	hold, untrack, berr := s.admitMediaHold(r.Context(), mediaBillingAdmitRequest{
		AccountID: caller.accountID, RequestID: requestID, Model: job.model.ID, Kind: config.AudioKindSpeech,
		Size: mediaAudioSize, Units: job.characters, Funding: "auto", KeyID: caller.keyID,
	})
	if berr != nil {
		writeVoiceBillingError(w, berr)
		return
	}
	defer untrack()
	closeAs := func(outcome string, units int64) {
		s.closeMediaHold(r.Context(), caller.accountID, requestID, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: outcome, DeliveredUnits: units})
	}
	charge, started, upErr := s.streamSpeech(w, r, job)
	// The hold covers the whole input before the upstream is called, so the
	// audio is streamed as it arrives and settled when it ends. A buyer who
	// leaves, or reads too slowly to finish, still pays: the upstream did
	// the work.
	if charge {
		closeAs("succeeded", job.characters)
	} else {
		closeAs(voiceFailureOutcome(upErr), 0)
	}
	if started && !charge && upErr != nil && upErr.code == "audio_upstream_timeout" {
		// The buyer keeps what was streamed. Text that takes longer than the
		// model's time limit would give free audio again and again.
		s.audioStrikes.add(caller.accountID + " speech")
	}
	if upErr != nil {
		if started {
			// The status is already sent. Cutting the connection is the
			// only way to tell the client that this audio is incomplete.
			panic(http.ErrAbortHandler)
		}
		upErr.write(w)
	}
}

// Variables so tests can shorten them.
var (
	// speechStallMin is how long the upstream must have waited for the buyer
	// for its failure to be the buyer's doing.
	speechStallMin = 10 * time.Second
	// speechMaxTime ends a delivery to a very slow reader (deliveryTime).
	speechMaxTime = 15 * time.Minute
	// speechFenceTime is what is left once a replication fence is up.
	speechFenceTime = 20 * time.Second
)

// speechPipe lets the upstream run up to audioSpeechWindow ahead of the
// buyer. It separates the two failures that look alike on one connection: an
// upstream that broke (refunded) and a buyer who stopped reading until the
// upstream gave up (charged).
type speechPipe struct {
	mu   sync.Mutex
	cond *sync.Cond
	buf  []byte
	done bool
	err  error // why the upstream ended early; nil at a clean end
	// stalled is true from a long wait for the buyer until the upstream has
	// shown that it survived the wait.
	stalled bool
	resumed int  // bytes read since that wait
	capped  bool // the size cap was reached
	late    bool // the time budget ran out
	gone    bool // the buyer left
}

var errSpeechTooLarge = errors.New("speech output above the size cap")

// fill reads the upstream until it ends. The job's time budget runs only
// while the upstream is the one being waited for.
func (p *speechPipe) fill(body io.Reader, clock *time.Timer, deadline time.Time) {
	chunk := make([]byte, 32<<10)
	total := 0
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		p.mu.Unlock()
		n, err := body.Read(chunk)
		p.mu.Lock()
		p.buf = append(p.buf, chunk[:n]...)
		if total += n; total > audioSpeechMaxBytes {
			err, p.capped = errSpeechTooLarge, true
		}
		if p.resumed += n; p.resumed > audioSpeechResumed {
			p.stalled = false
		}
		if err != nil {
			p.done = true
			// The buyer may still read for a while: that is not on the clock.
			ranOut := !clock.Stop()
			if !errors.Is(err, io.EOF) {
				p.err, p.late = err, ranOut
			}
			p.cond.Broadcast()
			return
		}
		p.cond.Broadcast()
		if len(p.buf) >= audioSpeechWindow && !p.gone && clock.Stop() {
			left, waited := time.Until(deadline), time.Now()
			for len(p.buf) >= audioSpeechWindow && !p.gone {
				p.cond.Wait()
			}
			if time.Since(waited) >= speechStallMin {
				p.stalled, p.resumed = true, 0
			}
			deadline = time.Now().Add(left)
			clock.Reset(left)
		}
	}
}

// next waits for audio. It returns nil at the end.
func (p *speechPipe) next() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.done {
		p.cond.Wait()
	}
	out := p.buf
	p.buf = nil
	p.cond.Broadcast()
	return out
}

func (p *speechPipe) leave() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = true
	p.cond.Broadcast()
}

// deliveryTime is how long the buyer may take to read the audio: long enough
// to play it as it arrives, in a language with four characters a second.
func (job speechJob) deliveryTime() time.Duration {
	playing := float64(utf8.RuneCountInString(job.input)) / 4
	if job.speed != nil && *job.speed > 0 {
		playing /= *job.speed
	}
	return max(speechMaxTime, min(time.Duration(playing*float64(time.Second)), 45*time.Minute))
}

// streamSpeech relays the upstream audio. charge says whether the job is
// billed. upErr is set when the audio is incomplete, also on a billed job.
func (s *Server) streamSpeech(w http.ResponseWriter, r *http.Request, job speechJob) (charge, started bool, upErr *imageRequestError) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer cancel(nil)
	budget := time.Duration(job.model.Timeout()) * time.Second
	deadline := time.Now().Add(budget)
	clock := time.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) })
	defer clock.Stop()
	stopAbort := context.AfterFunc(s.imageDrain.aborted(), func() { cancel(context.Canceled) })
	defer stopAbort()
	resp, upErr := s.callAudioUpstream(ctx, job.model, "*/*", func(upstreamID string) (audioBody, error) {
		payload := map[string]any{"model": upstreamID, "input": job.input, "voice": job.voice, "response_format": job.format}
		if job.instructions != "" {
			payload["instructions"] = job.instructions
		}
		if job.speed != nil {
			payload["speed"] = *job.speed
		}
		b, err := json.Marshal(payload)
		return audioBody{bytes.NewReader(b), int64(len(b)), "application/json"}, err
	})
	if upErr != nil {
		return false, false, upErr
	}
	defer resp.Body.Close()
	// Some upstreams answer 200 with a JSON error.
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "application/json" || strings.HasPrefix(mt, "text/") {
		return false, false, audioUpstreamFailed()
	}
	pipe := &speechPipe{}
	pipe.cond = sync.NewCond(&pipe.mu)
	filled := make(chan struct{})
	go func() { defer close(filled); pipe.fill(resp.Body, clock, deadline) }()
	// Runs before the deferred Close above: the reader must be gone first.
	defer func() { pipe.leave(); cancel(nil); <-filled }()

	rc := http.NewResponseController(w)
	giveUp := time.Now().Add(job.deliveryTime())
	fenced := false
	for {
		audio := pipe.next()
		if len(audio) == 0 {
			break
		}
		if !started {
			w.Header().Set("Content-Type", audioContentTypes[job.format])
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			started = true
		}
		for len(audio) > 0 {
			n := min(len(audio), 64<<10)
			if s.imageDrain.aborted().Err() != nil {
				return false, true, audioUpstreamFailed()
			}
			if !fenced && s.replicationFence.fenced.Load() {
				fenced = true
				if t := time.Now().Add(speechFenceTime); t.Before(giveUp) {
					giveUp = t
				}
			}
			// A reader that stopped reading counts as disconnected.
			writeBy := time.Now().Add(audioWriteTimeout)
			if giveUp.Before(writeBy) {
				writeBy = giveUp
			}
			_ = rc.SetWriteDeadline(writeBy)
			_, err := w.Write(audio[:n])
			if err == nil {
				if err = rc.Flush(); errors.Is(err, http.ErrNotSupported) {
					err = nil
				}
			}
			if err != nil || time.Now().After(giveUp) {
				// Cut short by the fence, not by the buyer.
				return !fenced, true, audioUpstreamFailed()
			}
			audio = audio[n:]
		}
	}
	// The pipe is done, so its fields no longer change.
	switch {
	case !started:
		if pipe.late {
			return false, false, audioUpstreamTimeout()
		}
		return false, false, audioUpstreamFailed()
	case pipe.err == nil:
		return true, true, nil
	case s.imageDrain.aborted().Err() != nil:
		return false, true, audioUpstreamFailed()
	case pipe.late:
		return false, true, audioUpstreamTimeout()
	}
	// The upstream broke. If it had been waiting for the buyer, that is why.
	return pipe.stalled || pipe.capped, true, audioUpstreamFailed()
}

func writeAudioBodyError(w http.ResponseWriter, err error) {
	w.Header().Set("Connection", "close")
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	badImageRequest("request body could not be read").write(w)
}

// ---- POST /v1/audio/transcriptions ----

type transcriptionJob struct {
	model       config.RouterBackendAudioModelConfig
	file        []byte
	ext         string
	language    string
	prompt      string
	temperature string
	format      string
	timestamps  []string
	// holdSeconds is the length held: counted in the file, or an upper bound
	// from its size. What is billed is what the upstream reports: decoders
	// differ in what they skip, so no count of ours is safe to bill.
	holdSeconds int64
}

func (s *Server) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	if !voicePost(w, r) {
		return
	}
	limit := 0
	if s.routerBackend != nil {
		limit = s.routerBackend.cfg.AudioJobConcurrency()
	}
	caller, ok := s.admitVoiceCaller(w, r, config.AudioKindTranscription, &s.audioJobs, limit)
	if !ok {
		return
	}
	defer caller.release()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(audioReadTimeout))
	if s.audioStrikes.blocked(caller.accountID) {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many audio files whose real length did not match the file; retry in an hour")
		return
	}
	job, reqErr := s.parseTranscription(w, r, caller.accountID)
	if reqErr == nil {
		// Consume any remainder, so it can never be trickled in once the
		// deadline is cleared.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			reqErr = badImageRequest("request body could not be read")
		}
	}
	if reqErr != nil {
		w.Header().Set("Connection", "close")
		reqErr.write(w)
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	if !caller.allowModel(job.model.ID) {
		return
	}
	requestID := "stt_" + newUUID()
	w.Header().Set("X-Request-ID", requestID)
	hold, untrack, berr := s.admitMediaHold(r.Context(), mediaBillingAdmitRequest{
		AccountID: caller.accountID, RequestID: requestID, Model: job.model.ID, Kind: config.AudioKindTranscription,
		Size: mediaAudioSize, Units: job.holdSeconds, Funding: "auto", KeyID: caller.keyID,
	})
	if berr != nil {
		writeVoiceBillingError(w, berr)
		return
	}
	defer untrack()
	out, seconds, upErr := s.callTranscription(r.Context(), job)
	if upErr != nil {
		if upErr == errAudioLongerThanHeld {
			s.audioStrikes.add(caller.accountID)
			slog.Error("transcription upstream reported more audio than was held; the transcript was withheld and the job refunded",
				"account_id", caller.accountID, "request_id", requestID, "model", job.model.ID, "held_seconds", job.holdSeconds)
		}
		s.closeMediaHold(r.Context(), caller.accountID, requestID, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: voiceFailureOutcome(upErr)})
		upErr.write(w)
		return
	}
	job.file = nil
	_, state := s.confirmImageCharge(r.Context(), hold.HoldID, seconds)
	if state != imageChargeUnknown {
		s.sealMediaAdmit(caller.accountID, requestID)
	}
	caller.release()
	switch state {
	case imageChargeRefunded:
		writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Voice billing could not confirm the charge; the transcript was not delivered and was not charged")
		return
	case imageChargeUnknown:
		writeError(w, http.StatusBadGateway, "server_error", "media_charge_unconfirmed", "Voice billing could not confirm whether this job was charged, so the transcript was not delivered. Check GET /v1/media/charges for request "+requestID+" before retrying")
		return
	}
	_ = rc.SetWriteDeadline(time.Now().Add(imageWriteTimeout))
	w.Header().Set("Cache-Control", "no-store")
	if job.format == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, out.Text)
		return
	}
	out.Usage = &transcriptionUsage{Type: "duration", Seconds: seconds}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) parseTranscription(w http.ResponseWriter, r *http.Request, accountID string) (transcriptionJob, *imageRequestError) {
	job := transcriptionJob{format: "json"}
	tooLarge := &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: "Audio files must be at most 25 MiB"}
	if r.ContentLength > audioFileMaxBody+audioFormOverhead {
		return job, tooLarge
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return job, badImageRequest("audio must be sent as multipart/form-data")
	}
	mr := multipart.NewReader(http.MaxBytesReader(w, r.Body, audioFileMaxBody+audioFormOverhead), params["boundary"])
	model := ""
	seen := map[string]bool{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		var data []byte
		if err == nil {
			var buf bytes.Buffer
			if part.FormName() == "file" && r.ContentLength > 0 {
				// One allocation instead of repeated doubling.
				buf.Grow(int(r.ContentLength) + bytes.MinRead)
			}
			_, err = buf.ReadFrom(part)
			data = buf.Bytes()
			_ = part.Close()
		}
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return job, tooLarge
			}
			return job, badImageRequest("multipart body is malformed")
		}
		name := part.FormName()
		if name != "file" && !utf8.Valid(data) {
			return job, badImageRequest("form fields must be valid UTF-8 text")
		}
		if seen[name] && !strings.HasPrefix(name, "timestamp_granularities") {
			return job, badImageRequest("each form field may be sent once")
		}
		seen[name] = true
		text := strings.TrimSpace(string(data[:min(len(data), audioFormOverhead)]))
		switch name {
		case "file":
			if len(data) > audioFileMaxBody {
				return job, tooLarge
			}
			job.file = data
		case "model":
			model = text
		case "language":
			if !validAudioLanguage(text) {
				return job, badImageRequest("language must be an ISO-639 code such as en")
			}
			job.language = text
		case "prompt":
			if len(text) > audioPromptMaxBytes {
				return job, badImageRequest(fmt.Sprintf("prompt must be at most %d bytes", audioPromptMaxBytes))
			}
			job.prompt = text
		case "temperature":
			t, err := strconv.ParseFloat(text, 64)
			if err != nil || !(t >= 0 && t <= 1) {
				return job, badImageRequest("temperature must be in [0, 1]")
			}
			job.temperature = strconv.FormatFloat(t, 'f', -1, 64)
		case "response_format":
			if text != "json" && text != "text" && text != "verbose_json" {
				return job, badImageRequest("response_format must be json, text or verbose_json")
			}
			job.format = text
		case "timestamp_granularities[]", "timestamp_granularities":
			if (text != "word" && text != "segment") || len(job.timestamps) >= 2 {
				return job, badImageRequest("timestamp_granularities must be word or segment")
			}
			job.timestamps = append(job.timestamps, text)
		case "stream":
			if text != "false" {
				return job, badImageRequest("streaming transcription is not supported; use GET /v1/realtime")
			}
		case "user":
		default:
			return job, badImageRequest(fmt.Sprintf("unsupported field %q", name))
		}
	}
	m, ok := s.matchAudioModel(config.AudioKindTranscription, model, accountID)
	if !ok {
		return job, audioModelNotFound()
	}
	job.model = m
	if len(job.timestamps) > 0 && job.format != "verbose_json" {
		return job, badImageRequest("timestamp_granularities needs response_format verbose_json")
	}
	if job.ext = sniffAudio(job.file); job.ext == "" {
		return job, badImageRequest("file must be a WAV, MP3, FLAC, OGG, WebM, M4A or AAC audio file")
	}
	limit := int64(m.AudioSecondsLimit())
	if job.holdSeconds, err = audioFileSeconds(job.file, job.ext); err != nil {
		return job, badImageRequest("the audio file's header is malformed")
	}
	if job.holdSeconds > limit {
		return job, badImageRequest(fmt.Sprintf("audio must be at most %d seconds for this model", limit))
	}
	if job.holdSeconds == 0 {
		job.holdSeconds = min(limit, int64(len(job.file))/audioMinBytesPerSecond+1)
	}
	if e := checkMediaLegalSafetyFloor(job.prompt); e != nil {
		return job, e
	}
	return job, nil
}

func validAudioLanguage(v string) bool {
	if len(v) < 2 || len(v) > 8 {
		return false
	}
	for _, c := range v {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
			return false
		}
	}
	return true
}

// sniffAudio returns the file extension of a known audio container, or "".
func sniffAudio(b []byte) string {
	if len(b) < 16 {
		return ""
	}
	switch {
	case string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return "wav"
	case string(b[:4]) == "fLaC":
		return "flac"
	case string(b[:4]) == "OggS":
		return "ogg"
	case string(b[4:8]) == "ftyp":
		return "m4a"
	case b[0] == 0x1A && b[1] == 0x45 && b[2] == 0xDF && b[3] == 0xA3:
		return "webm"
	case string(b[:3]) == "ID3":
		return "mp3"
	case b[0] == 0xFF && b[1]&0xF6 == 0xF0: // ADTS: layer bits are 0
		return "aac"
	case b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x06 != 0:
		return "mp3"
	}
	return ""
}

// errAudioLongerThanHeld is the answer when the upstream worked on more audio
// than was held. The transcript is never delivered.
var errAudioLongerThanHeld = &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "audio_request_rejected", msg: "The audio is longer than its file states or than this model allows; you were not charged"}

// audioStrikeList stops an account that keeps sending jobs that cost the
// operator and are refunded.
type audioStrikeList struct {
	mu    sync.Mutex
	since map[string][]time.Time
}

const (
	audioStrikeLimit  = 3
	audioStrikeWindow = time.Hour
)

func (l *audioStrikeList) add(account string) { // account, or account and route
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.since == nil {
		l.since = map[string][]time.Time{}
	}
	now := time.Now()
	for k, v := range l.since {
		if now.Sub(v[len(v)-1]) >= audioStrikeWindow {
			delete(l.since, k)
		}
	}
	v := append(l.since[account], now)
	l.since[account] = v[max(0, len(v)-audioStrikeLimit):]
}

func (l *audioStrikeList) blocked(account string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.since[account]
	return len(v) == audioStrikeLimit && time.Since(v[0]) < audioStrikeWindow
}

type transcriptionUsage struct {
	Type    string `json:"type"`
	Seconds int64  `json:"seconds"`
}

// transcriptionResponse is the allowlisted answer.
type transcriptionResponse struct {
	Task     string              `json:"task,omitempty"`
	Language string              `json:"language,omitempty"`
	Duration float64             `json:"duration,omitempty"`
	Text     string              `json:"text"`
	Segments []rtObject          `json:"segments,omitempty"`
	Words    []rtObject          `json:"words,omitempty"`
	Usage    *transcriptionUsage `json:"usage,omitempty"`
}

func (s *Server) callTranscription(ctx context.Context, job transcriptionJob) (transcriptionResponse, int64, *imageRequestError) {
	none := transcriptionResponse{}
	upCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(job.model.Timeout())*time.Second)
	defer cancel()
	stopAbort := context.AfterFunc(s.imageDrain.aborted(), cancel)
	defer stopAbort()
	resp, upErr := s.callAudioUpstream(upCtx, job.model, "application/json", func(upstreamID string) (audioBody, error) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		format := job.format
		if job.model.RequestVerboseJSON {
			format = "verbose_json"
		} else if format == "text" {
			format = "json"
		}
		fields := [][2]string{{"model", upstreamID}, {"response_format", format}}
		for _, kv := range [][2]string{{"language", job.language}, {"prompt", job.prompt}, {"temperature", job.temperature}} {
			if kv[1] != "" {
				fields = append(fields, kv)
			}
		}
		for _, t := range job.timestamps {
			fields = append(fields, [2]string{"timestamp_granularities[]", t})
		}
		for _, kv := range fields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return audioBody{}, err
			}
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="audio.%s"`, job.ext))
		h.Set("Content-Type", audioUploadType(job.ext))
		if _, err := mw.CreatePart(h); err != nil {
			return audioBody{}, err
		}
		// The file goes between the two parts of the form without a copy.
		head := body.Len()
		if err := mw.Close(); err != nil {
			return audioBody{}, err
		}
		form := body.Bytes()
		return audioBody{
			r:    io.MultiReader(bytes.NewReader(form[:head]), bytes.NewReader(job.file), bytes.NewReader(form[head:])),
			size: int64(len(form) + len(job.file)), contentType: mw.FormDataContentType(),
		}, nil
	})
	if upErr != nil {
		return none, 0, upErr
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, audioTranscriptMaxBytes+1))
	if err != nil || len(raw) > audioTranscriptMaxBytes {
		if errors.Is(upCtx.Err(), context.DeadlineExceeded) {
			return none, 0, audioUpstreamTimeout()
		}
		return none, 0, audioUpstreamFailed()
	}
	var parsed struct {
		Text     *string         `json:"text"`
		Language string          `json:"language"`
		Duration json.RawMessage `json:"duration"`
		Usage    json.RawMessage `json:"usage"`
		Segments json.RawMessage `json:"segments"`
		Words    json.RawMessage `json:"words"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Text == nil {
		slog.Error("transcription upstream answered 200 without a usable transcript; the job was refunded", "model", job.model.ID)
		return none, 0, audioUpstreamFailed()
	}
	// The length the upstream says it worked on. Fields it sends in another
	// shape are ignored.
	var usage struct {
		Seconds float64 `json:"seconds"`
	}
	var duration float64
	_ = json.Unmarshal(parsed.Usage, &usage)
	_ = json.Unmarshal(parsed.Duration, &duration)
	reported := math.Ceil(max(usage.Seconds, duration))
	if !(reported >= 1) {
		// Never guess a length to bill. The operator has to see this: the
		// upstream was paid and the buyer was not charged.
		slog.Error("the transcription upstream reported no audio length; the job was refunded", "model", job.model.ID)
		return none, 0, audioUpstreamFailed()
	}
	// Codecs pad the end by a fraction of a second.
	if reported > float64(job.holdSeconds+1) {
		return none, 0, errAudioLongerThanHeld
	}
	seconds := min(int64(reported), job.holdSeconds)
	out := transcriptionResponse{Text: *parsed.Text}
	if job.format == "verbose_json" {
		out.Task, out.Language, out.Duration = "transcribe", parsed.Language, duration
		out.Segments = allowTranscriptRows(parsed.Segments, "id", "start", "end", "text", "speaker")
		out.Words = allowTranscriptRows(parsed.Words, "word", "start", "end", "speaker")
	}
	return out, seconds, nil
}

// allowTranscriptRows keeps the known fields of each segment or word.
func allowTranscriptRows(raw json.RawMessage, fields ...string) []rtObject {
	var rows []rtObject
	_ = json.Unmarshal(raw, &rows)
	for _, row := range rows {
		for k := range row {
			if !containsField(fields, k) {
				delete(row, k)
			}
		}
	}
	return rows
}

func audioUploadType(ext string) string {
	switch ext {
	case "ogg":
		return "audio/ogg"
	case "webm":
		return "audio/webm"
	case "m4a":
		return "audio/mp4"
	}
	return audioContentTypes[ext]
}
