package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// ---- clip builders ----------------------------------------------------------

func clipBox(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	out := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+len(body)))
	copy(out[4:8], typ)
	return append(out, body...)
}

func clipU32(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }

// testClipMP4 is a minimal MP4 (ftyp, moov/mvhd at 1000 ticks per second,
// mdat) of ms milliseconds; pad grows the mdat.
func testClipMP4(ms uint32, pad int) []byte {
	mvhd := clipBox("mvhd", []byte{0, 0, 0, 0}, clipU32(0), clipU32(0), clipU32(1000), clipU32(ms), make([]byte, 80))
	return bytes.Join([][]byte{
		clipBox("ftyp", []byte("isom"), clipU32(0x200), []byte("isommp41")),
		clipBox("moov", mvhd),
		clipBox("mdat", make([]byte, 64+pad)),
	}, nil)
}

// testClipWebM is a minimal WebM of ms milliseconds.
func testClipWebM(ms float64) []byte {
	el := func(id []byte, payload ...[]byte) []byte {
		body := bytes.Join(payload, nil)
		size := make([]byte, 8)
		binary.BigEndian.PutUint64(size, uint64(len(body)))
		size[0] = 0x01
		return bytes.Join([][]byte{id, size, body}, nil)
	}
	dur := make([]byte, 8)
	binary.BigEndian.PutUint64(dur, math.Float64bits(ms))
	head := el([]byte{0x1A, 0x45, 0xDF, 0xA3}, el([]byte{0x42, 0x82}, []byte("webm")))
	info := el([]byte{0x15, 0x49, 0xA9, 0x66}, el([]byte{0x44, 0x89}, dur))
	return append(head, el([]byte{0x18, 0x53, 0x80, 0x67}, info, el([]byte{0x1F, 0x43, 0xB6, 0x75}, make([]byte, 16)))...)
}

// ---- rig ----------------------------------------------------------------------

var clipTestSeconds = []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

// clipRig is a video rig whose model takes input clips (and nothing else).
func clipRig(t *testing.T, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	return newVideoRig(t, append([]func(*config.Config){func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase + "/"
		c.RouterBackend.VideoMaxActivePerAccount = 4
		c.RouterBackend.VideoModels[0].VideoInput = true
		c.RouterBackend.VideoModels[0].Seconds = clipTestSeconds
	}}, mutate...)...)
}

// createWithClip sends a multipart create: text fields (name, value
// pairs), then the clip part.
func (vr *videoRig) createWithClip(t *testing.T, clip []byte, fields ...string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "make it snow")
	for i := 0; i+1 < len(fields); i += 2 {
		_ = mw.WriteField(fields[i], fields[i+1])
	}
	if clip != nil {
		fw, _ := mw.CreateFormFile("input_video", "clip.mp4")
		_, _ = fw.Write(clip)
	}
	_ = mw.Close()
	return vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
}

func assertInputClipsEmpty(t *testing.T, vr *videoRig, when string) {
	t.Helper()
	if b, n := vr.srv.inputClips.stats(); b != 0 || n != 0 {
		t.Fatalf("%s: clip store holds %d bytes, %d clips; want 0, 0", when, b, n)
	}
}

// ---- create -------------------------------------------------------------------

// The relay receives the clip as a capability URL in input_video and the
// billed seconds as the measured length rounded up; the hold is sized
// from those seconds, the URL serves the exact clip, and a decided close
// drops it.
func TestVideoInputClipSendsURLAndBilledSeconds(t *testing.T) {
	vr := clipRig(t)
	clip := testClipMP4(5200, 0)
	rec := vr.createWithClip(t, clip, "size", "1280x720")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 || vr.admits[0].Units != 6 || vr.admits[0].Size != "1280x720" {
		t.Fatalf("admits = %+v (a 5.2 s clip bills 6 s)", vr.admits)
	}
	if v := decodeVideo(t, rec); v.Seconds != "6" {
		t.Fatalf("video seconds = %q, want 6", v.Seconds)
	}
	if len(vr.up.creates) != 1 {
		t.Fatalf("creates = %+v", vr.up.creates)
	}
	c := vr.up.creates[0]
	if c["seconds"] != "6" || c["size"] != "1280x720" || !isCapabilityURL(c["input_video"]) {
		t.Fatalf("upstream create = %+v", c)
	}
	if _, ok := c["input_reference"]; ok {
		t.Fatalf("upstream create carries a frame: %+v", c)
	}
	if strings.Contains(rec.Body.String(), c["input_video"]) {
		t.Fatal("the buyer response leaked the clip capability URL")
	}
	got := vr.fetchFrame(c["input_video"])
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), clip) || got.Header().Get("Content-Type") != "video/mp4" || got.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("clip fetch = %d, %d bytes, %q", got.Code, got.Body.Len(), got.Header().Get("Content-Type"))
	}
	if _, n := vr.srv.inputClips.stats(); n != 1 {
		t.Fatalf("clips held = %d, want 1", n)
	}
	assertInputRefsEmpty(t, vr, "the frame budget is untouched by a clip")
	vr.up.set("vup_b", map[string]any{"status": "failed"})
	vr.poll()
	if code := vr.fetchFrame(c["input_video"]).Code; code != http.StatusNotFound {
		t.Fatalf("clip still served after the job failed: %d", code)
	}
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
		t.Fatalf("closes = %+v (a failed job is refunded)", vr.closes)
	}
	assertInputClipsEmpty(t, vr, "after the decided close")
}

// A WebM clip is served as video/webm and billed from its own duration.
func TestVideoInputClipWebM(t *testing.T) {
	vr := clipRig(t)
	clip := testClipWebM(9000)
	if rec := vr.createWithClip(t, clip); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if vr.admits[0].Units != 9 || vr.up.creates[0]["seconds"] != "9" {
		t.Fatalf("admit %+v, create %+v", vr.admits[0], vr.up.creates[0])
	}
	if got := vr.fetchFrame(vr.up.creates[0]["input_video"]); got.Header().Get("Content-Type") != "video/webm" || !bytes.Equal(got.Body.Bytes(), clip) {
		t.Fatalf("clip fetch = %d %q", got.Code, got.Header().Get("Content-Type"))
	}
}

// A client seconds field never lowers the hold: it must match the measured
// length or be omitted.
func TestVideoInputClipClientSecondsCannotLowerHold(t *testing.T) {
	vr := clipRig(t)
	rec := vr.createWithClip(t, testClipMP4(7000, 0), "seconds", "2")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "seconds must be omitted or match the input video's length (7)") {
		t.Fatalf("lying seconds: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("admits %+v creates %d", vr.admits, len(vr.up.creates))
	}
	assertInputClipsEmpty(t, vr, "after the refused seconds")
	// Sent before the clip, too.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("seconds", "3")
	_ = mw.WriteField("prompt", "x")
	fw, _ := mw.CreateFormFile("input_video", "c.mp4")
	_, _ = fw.Write(testClipMP4(7000, 0))
	_ = mw.Close()
	if rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body); rec.Code != http.StatusBadRequest {
		t.Fatalf("lying seconds before the clip: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	// A matching value is accepted.
	if rec := vr.createWithClip(t, testClipMP4(7000, 0), "seconds", "7"); rec.Code != http.StatusOK {
		t.Fatalf("matching seconds: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 || vr.admits[0].Units != 7 {
		t.Fatalf("admits = %+v", vr.admits)
	}
}

// The billed length is the clip truncated to milliseconds, rounded up to
// whole seconds, and must be one of the model's seconds.
func TestVideoInputClipLengthBounds(t *testing.T) {
	for _, tc := range []struct {
		ms     uint32
		billed int64 // 0: refused
	}{
		{1200, 2}, {2000, 2}, {900, 0}, {15000, 15}, {15001, 0}, {14999, 15},
	} {
		vr := clipRig(t)
		rec := vr.createWithClip(t, testClipMP4(tc.ms, 0))
		if tc.billed == 0 {
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video must be 2 to 15 seconds long") {
				t.Fatalf("%d ms: %d %s", tc.ms, rec.Code, rec.Body.String())
			}
			if len(vr.admits) != 0 {
				t.Fatalf("%d ms: admits = %+v", tc.ms, vr.admits)
			}
			assertInputClipsEmpty(t, vr, "after the refused length")
			continue
		}
		if rec.Code != http.StatusOK || len(vr.admits) != 1 || vr.admits[0].Units != tc.billed {
			t.Fatalf("%d ms: %d admits %+v", tc.ms, rec.Code, vr.admits)
		}
	}
	if got := clipBilledSeconds(5*time.Second + 400*time.Microsecond); got != 5 {
		t.Fatalf("5.0004 s bills %d, want 5 (millisecond precision)", got)
	}
}

// Every refusal after the clip is reserved drops it; nothing reaches
// billing or the upstream.
func TestVideoInputClipReleasedOnEveryFailure(t *testing.T) {
	refused := func(t *testing.T, vr *videoRig, rec *httptest.ResponseRecorder, status int, want string) {
		t.Helper()
		if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("got %d %s; want %d %q", rec.Code, rec.Body.String(), status, want)
		}
		if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
		}
		assertInputClipsEmpty(t, vr, "after the refusal")
	}
	t.Run("not a video", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, framePNG(t)), http.StatusBadRequest, "input_video must be an MP4, MOV or WebM video")
	})
	t.Run("malformed container", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4(5000, 0)
		refused(t, vr, vr.createWithClip(t, append(clip, 'x')), http.StatusBadRequest, "input_video is not a valid MP4, MOV or WebM file")
	})
	t.Run("no duration", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, testClipMP4(0, 0)), http.StatusBadRequest, "input_video must state its duration")
	})
	t.Run("empty", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, []byte{}), http.StatusBadRequest, "input_video must not be empty")
	})
	t.Run("oversized", func(t *testing.T) {
		vr := clipRig(t, func(c *config.Config) { c.RouterBackend.VideoInputMaxBytes = config.MinVideoInputBytes })
		refused(t, vr, vr.createWithClip(t, testClipMP4(5000, config.MinVideoInputBytes)), http.StatusRequestEntityTooLarge, "input_video must be at most 1 MB")
	})
	t.Run("clip before the model", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("input_video", "c.mp4")
		_, _ = fw.Write(testClipMP4(5000, 0))
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.Close()
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "send the model field before input_video")
	})
	t.Run("bad prompt after the clip", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		fw, _ := mw.CreateFormFile("input_video", "c.mp4")
		_, _ = fw.Write(testClipMP4(5000, 0))
		_ = mw.Close()
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "prompt is required")
	})
	t.Run("clip sent twice", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.WriteField("prompt", "x")
		for i := 0; i < 2; i++ {
			fw, _ := mw.CreateFormFile("input_video", "c.mp4")
			_, _ = fw.Write(testClipMP4(5000, 0))
		}
		_ = mw.Close()
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "input_video must be sent once")
	})
	t.Run("connection drops mid clip", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.WriteField("prompt", "x")
		fw, _ := mw.CreateFormFile("input_video", "c.mp4")
		clip := testClipMP4(5000, 4096)
		_, _ = fw.Write(clip)
		_ = mw.Close()
		raw := body.Bytes()
		cut := bytes.Index(raw, clip) + len(clip)/2
		req := httptest.NewRequest(http.MethodPost, "/v1/videos", &droppingReader{data: raw[:cut]})
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+vr.key)
		rec := httptest.NewRecorder()
		vr.srv.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusOK || len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("dropped body: %d, admits %d, creates %d", rec.Code, len(vr.admits), len(vr.up.creates))
		}
		assertInputClipsEmpty(t, vr, "after the dropped connection")
	})
	t.Run("billing refuses the admit", func(t *testing.T) {
		vr := clipRig(t)
		vr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
			return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance", "message": "insufficient_balance"}}
		}
		if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusPaymentRequired {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		if len(vr.up.creates) != 0 {
			t.Fatalf("creates = %d", len(vr.up.creates))
		}
		assertInputClipsEmpty(t, vr, "after the refused admit")
	})
	t.Run("upstream create fails", func(t *testing.T) {
		vr := clipRig(t)
		vr.up.createCode = http.StatusInternalServerError
		if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code == http.StatusOK {
			t.Fatal("create succeeded against a failing upstream")
		}
		if len(vr.up.creates) != 1 || vr.up.creates[0]["input_video"] == "" {
			t.Fatalf("creates = %+v", vr.up.creates)
		}
		if c := vr.fetchFrame(vr.up.creates[0]["input_video"]).Code; c != http.StatusNotFound {
			t.Fatalf("clip served after a failed create: %d", c)
		}
		if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
			t.Fatalf("closes = %+v (the hold must be refunded)", vr.closes)
		}
		assertInputClipsEmpty(t, vr, "after the failed upstream create")
	})
	t.Run("cancel", func(t *testing.T) {
		vr := clipRig(t)
		rec := vr.createWithClip(t, testClipMP4(5000, 0))
		if rec.Code != http.StatusOK {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		v := decodeVideo(t, rec)
		if rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
		}
		assertInputClipsEmpty(t, vr, "after the cancel")
	})
	t.Run("ttl", func(t *testing.T) {
		vr := clipRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].TimeoutSeconds = 3600 })
		rec := vr.createWithClip(t, testClipMP4(5000, 0))
		if rec.Code != http.StatusOK {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		vr.advance(inputRefTTL)
		// The poller's pass drops the expired clip while the job is still
		// open, so no close evicted it.
		vr.poll()
		row, err := vr.store.GetVideoJobByRequest(context.Background(), vr.admits[0].RequestID)
		if err != nil || row.CloseOutcome != "" || len(vr.closes) != 0 {
			t.Fatalf("job decided before the TTL check: %+v %v closes %d", row, err, len(vr.closes))
		}
		assertInputClipsEmpty(t, vr, "after the TTL")
	})
}

// A clip cannot ride with frames, in either order, and a model without
// video_input refuses it before reserving anything.
func TestVideoInputClipRefusedWithFramesOrWrongModel(t *testing.T) {
	both := func(c *config.Config) { c.RouterBackend.VideoModels[0].InputReference = true }
	for _, order := range [][]string{{"input_reference", "input_video"}, {"input_video", "input_reference"}} {
		vr := clipRig(t, both)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.WriteField("prompt", "x")
		for _, f := range order {
			fw, _ := mw.CreateFormFile(f, "f")
			if f == "input_video" {
				_, _ = fw.Write(testClipMP4(5000, 0))
			} else {
				_, _ = fw.Write(framePNG(t))
			}
		}
		_ = mw.Close()
		rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video cannot be combined with input_reference or end_reference") {
			t.Fatalf("%v: %d %s", order, rec.Code, rec.Body.String())
		}
		assertInputClipsEmpty(t, vr, "after the combined create")
		assertInputRefsEmpty(t, vr, "after the combined create")
	}
	// A model without video_input refuses the clip before reserving it,
	// even while another model the account may use takes clips: with the
	// account's one clip slot held, a reservation would answer 429.
	vr := clipRig(t, func(c *config.Config) {
		plain := c.RouterBackend.VideoModels[0]
		plain.ID, plain.Aliases, plain.VideoInput = "test/plain-video", nil, false
		c.RouterBackend.VideoModels = append(c.RouterBackend.VideoModels, plain)
	})
	if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("clip create: %d %s", rec.Code, rec.Body.String())
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/plain-video")
	_ = mw.WriteField("prompt", "x")
	fw, _ := mw.CreateFormFile("input_video", "c.mp4")
	_, _ = fw.Write(testClipMP4(5000, 0))
	_ = mw.Close()
	rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video is not supported for this model") {
		t.Fatalf("model without video_input: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	if _, n := vr.srv.inputClips.stats(); n != 1 {
		t.Fatalf("clips held = %d, want only the first create's", n)
	}
	// With no video_input model at all, the clip is refused outright.
	vr = clipRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].VideoInput = false })
	rec = vr.createWithClip(t, testClipMP4(5000, 0))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video is not supported for this model") {
		t.Fatalf("model without video_input: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	assertInputClipsEmpty(t, vr, "after the refused model")
}

// One account holds at most one clip; the clip budget is separate from the
// frame budget.
func TestVideoInputClipPerAccountAndSeparateBudget(t *testing.T) {
	vr := clipRig(t)
	if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	rec := vr.createWithClip(t, testClipMP4(5000, 0))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Too many input videos are being processed") {
		t.Fatalf("second clip while one is held: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 {
		t.Fatalf("admits = %d", len(vr.admits))
	}
	if _, n := vr.srv.inputClips.stats(); n != 1 {
		t.Fatalf("clips held = %d, want 1", n)
	}
	// The stores are separate: a full frame budget leaves clips alone.
	var st inputRefStore
	lim := vr.srv.inputClipLimits()
	if lim.reserve != inputClipReserve(config.MaxVideoInputBytes) || lim.perAcctItems != 1 || lim.maxFetches != 10 {
		t.Fatalf("clip limits = %+v", lim)
	}
	budget := int64(config.DefaultVideoInputTotalBytes)
	var got []string
	for _, acct := range []string{"a", "b", "c", "d"} {
		if st.reserveWith(acct, budget, vr.now(), lim) != nil {
			got = append(got, acct)
		}
	}
	if strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("default clip budget served %v, want a,b,c", got)
	}
}

// The upstream may fetch a clip ten times (a price quote, the job, worker
// retries); the eleventh is refused and the clip is dropped.
func TestVideoInputClipFetchCapIsTen(t *testing.T) {
	vr := clipRig(t)
	if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	u := vr.up.creates[0]["input_video"]
	for i := 1; i <= 10; i++ {
		if c := vr.fetchFrame(u).Code; c != http.StatusOK {
			t.Fatalf("fetch %d of 10 = %d", i, c)
		}
	}
	if c := vr.fetchFrame(u).Code; c != http.StatusNotFound {
		t.Fatalf("fetch 11 = %d, want 404", c)
	}
	assertInputClipsEmpty(t, vr, "after the fetch cap")
}

func TestVideoInputClipFailsClosedWithoutBuyerRef(t *testing.T) {
	vr := clipRig(t, func(c *config.Config) {
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL + "/"}
		c.RouterBackend.VideoBuyerRefSecret = ""
	})
	rec := vr.createWithClip(t, testClipMP4(5000, 0))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("clip without a buyer reference secret: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "video_input_unavailable")
	if len(vr.up.creates) != 0 || len(vr.admits) != 0 {
		t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
	}
	assertInputClipsEmpty(t, vr, "after the refused clip")
	// The upstream create refuses a clip too (defense in depth).
	m := vr.cfg.RouterBackend.VideoModels[0]
	h := vr.srv.inputClips.reserveWith("acct", int64(config.DefaultVideoInputTotalBytes), time.Now(), vr.srv.inputClipLimits())
	defer vr.srv.inputClips.release(h)
	_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 5, size: "720x1280", clip: h, accountID: "acct"}, vr.srv.videoModelBase(m))
	if err == nil || err.code != "video_input_unavailable" || len(vr.up.creates) != 0 {
		t.Fatalf("upstream create with a clip = %+v, creates %d", err, len(vr.up.creates))
	}
}

// The upstream create never sends a clip to a model without video_input,
// or together with a frame.
func TestVideoInputClipUpstreamCreateFailsClosed(t *testing.T) {
	vr := clipRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].InputReference = true })
	m := vr.cfg.RouterBackend.VideoModels[0]
	h := vr.srv.inputClips.reserveWith("acct", int64(config.DefaultVideoInputTotalBytes), time.Now(), vr.srv.inputClipLimits())
	defer vr.srv.inputClips.release(h)
	f := vr.srv.inputRefs.reserve("acct", config.DefaultVideoInputReferenceTotalBytes, time.Now())
	defer vr.srv.inputRefs.release(f)
	if _, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 5, size: "720x1280", clip: h, ref: f}, vr.srv.videoModelBase(m)); err == nil {
		t.Fatal("a clip with a frame was sent")
	}
	m.VideoInput = false
	if _, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 5, size: "720x1280", clip: h}, vr.srv.videoModelBase(m)); err == nil {
		t.Fatal("a clip was sent to a model without video_input")
	}
	if len(vr.up.creates) != 0 {
		t.Fatalf("creates = %+v", vr.up.creates)
	}
}

func TestVideoInputClipUpstreamErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		upstreamCode string
		status       int
		code         string
	}{
		{"video_input_duration_mismatch", http.StatusBadRequest, "video_input_duration_mismatch"},
		{"video_input_rejected", http.StatusBadRequest, "video_input_rejected"},
		{"video_input_host_not_allowed", http.StatusServiceUnavailable, "video_input_unavailable"},
		{"video_variant_not_offered", http.StatusBadRequest, "video_input_not_offered"},
		{"invalid_video_request", http.StatusBadRequest, "video_request_rejected"},
	} {
		t.Run(tc.upstreamCode, func(t *testing.T) {
			vr := clipRig(t)
			vr.up.createCode = http.StatusBadRequest
			vr.up.createErrBody = `{"error":{"message":"upstream secret detail","type":"invalid_request_error","code":"` + tc.upstreamCode + `"}}`
			rec := vr.createWithClip(t, testClipMP4(5000, 0))
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
			assertErrorCode(t, rec.Body.String(), tc.code)
			if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
				t.Fatalf("closes = %+v (the hold must be refunded)", vr.closes)
			}
			row, err := vr.store.GetVideoJobByRequest(context.Background(), vr.admits[0].RequestID)
			if err != nil || row.Status != storage.VideoStatusFailed || row.ErrorCode != tc.code {
				t.Fatalf("row = %+v %v", row, err)
			}
			if videoErrorMessages[tc.code] == "" {
				t.Fatalf("no buyer message for %s", tc.code)
			}
			assertInputClipsEmpty(t, vr, "after the refused create")
		})
	}
	// Without a clip, the clip codes stay the generic rejection.
	if e := videoUpstreamBadRequest([]byte(`{"error":{"code":"video_variant_not_offered"}}`), false); e.code != "video_request_rejected" {
		t.Fatalf("text-to-video variant refusal = %s", e.code)
	}
	for _, code := range []string{"video_input_duration_mismatch", "video_input_rejected", "video_input_not_offered"} {
		if !gatewayPermanentCodes[code] || gatewayRetryableByCode[code] {
			t.Fatalf("%s must be permanent", code)
		}
	}
	if !gatewayRetryableByCode["video_input_unavailable"] {
		t.Fatal("video_input_unavailable must be retryable")
	}
}

func TestVideoCreateMaxDeclaredWithInputClip(t *testing.T) {
	vr := clipRig(t)
	r := httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	if got, want := vr.srv.videoCreateMaxDeclared(r, "acct-img"), int64(config.MaxVideoInputBytes+inputRefMultipartOverhead); got != want {
		t.Fatalf("max declared = %d, want %d", got, want)
	}
}

func TestModelsAdvertiseVideoInput(t *testing.T) {
	caps := func(mutate func(*config.Config)) map[string]any {
		t.Helper()
		h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
			c.RouterBackend.VideoModels[0].Seconds = clipTestSeconds
			mutate(c)
		})
		body, _ := getModels(t, h, key)
		c, _ := modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
		return c
	}
	on := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].VideoInput = true
		c.RouterBackend.VideoInputMaxBytes = 20 << 20
	})
	raw, _ := json.Marshal(on["video_input_limits"])
	if on["video_input"] != true || string(raw) != `{"formats":["mp4","mov","webm"],"max_bytes":20971520,"max_seconds":15,"min_seconds":2}` {
		t.Fatalf("enabled: video_input = %v, limits = %s", on["video_input"], raw)
	}
	off := caps(func(c *config.Config) { c.Public.BaseURL = inputRefTestBase })
	if v, ok := off["video_input"]; !ok || v != false || off["video_input_limits"] != nil {
		t.Fatalf("model without video_input: %v", off)
	}
	noBase := caps(func(c *config.Config) {
		c.Public.BaseURL = ""
		c.RouterBackend.VideoModels[0].VideoInput = true
	})
	if noBase["video_input"] != false {
		t.Fatalf("no public base: video_input = %v", noBase["video_input"])
	}
	blocked := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].VideoInput = true
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL}
	})
	if blocked["video_input"] != false {
		t.Fatalf("blocked by the relay guardrails: video_input = %v", blocked["video_input"])
	}
}

func TestVideoInputConfigNeedsContiguousSeconds(t *testing.T) {
	rb := config.RouterBackendConfig{VideoModels: []config.RouterBackendVideoModelConfig{{
		ID: "edit-vid", UpstreamID: "up", BaseURL: "https://video.example", APIKey: "k", Sizes: []string{"720p"},
		Seconds: []int{2, 3, 5}, VideoInput: true,
	}}}
	if err := config.ValidateRouterBackendVideoModels(rb); err == nil || !strings.Contains(err.Error(), "video_input needs seconds to list every whole second from 2 to 5") {
		t.Fatalf("gapped seconds: %v", err)
	}
	rb.VideoModels[0].Seconds = []int{4, 2, 3}
	if err := config.ValidateRouterBackendVideoModels(rb); err != nil {
		t.Fatalf("contiguous seconds: %v", err)
	}
	for _, bad := range []config.RouterBackendConfig{
		{VideoInputMaxBytes: config.MinVideoInputBytes - 1},
		{VideoInputMaxBytes: config.MaxVideoInputBytes + 1},
		{VideoInputMaxTotalBytes: config.MaxVideoInputTotalBytes + 1},
		{VideoInputMaxBytes: 40 << 20, VideoInputMaxTotalBytes: 30 << 20},
	} {
		if err := config.ValidateRouterBackendVideoModels(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestVideoInputPolicyRoute(t *testing.T) {
	routes := []GatewayPolicyVideoRelayRoute{{
		ID: "edit-vid", UpstreamID: "ev", RelayPath: "/_relay/video", Sizes: []string{"720x1280"}, Seconds: []int{2, 3, 5}, VideoInput: true,
	}}
	if err := validateGatewayPolicyVideoRelayRoutes(routes, nil, nil); err == nil || !strings.Contains(err.Error(), "video_input needs seconds to list every whole second from 2 to 5") {
		t.Fatalf("gapped seconds: %v", err)
	}
	var decoded GatewayPolicyVideoRelayRoute
	if err := decodeStrictPolicyJSON([]byte(`{"id":"edit-vid","upstream_id":"ev","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[2,3,4],"video_input":true}`), &decoded); err != nil || !decoded.VideoInput {
		t.Fatalf("decode: %+v %v", decoded, err)
	}
	if err := validateGatewayPolicyVideoRelayRoutes([]GatewayPolicyVideoRelayRoute{decoded}, nil, nil); err != nil {
		t.Fatalf("contiguous seconds: %v", err)
	}
	hydrated, err := hydrateDynamicVideoRelayRouteModels(config.RouterBackendConfig{
		VideoModels: []config.RouterBackendVideoModelConfig{{ID: "static", BaseURL: "https://relay.example.invalid/_relay/video", APIKey: "k"}},
	}, nil, []GatewayPolicyVideoRelayRoute{decoded})
	if err != nil || len(hydrated) != 1 || !hydrated[0].VideoInput {
		t.Fatalf("hydrated = %+v %v", hydrated, err)
	}
}
