package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const inputRefTestBase = "https://api.example.test"

func framePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// inputRefRig is a video rig whose model accepts start frames.
func inputRefRig(t *testing.T, mode string, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	return newVideoRig(t, append([]func(*config.Config){func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase + "/"
		c.RouterBackend.VideoMaxActivePerAccount = 4
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoModels[0].InputReferenceMode = mode
	}}, mutate...)...)
}

func multipartCreate(t *testing.T, frame []byte, extra ...string) (string, *bytes.Buffer) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "the wave rolls in")
	_ = mw.WriteField("seconds", "4")
	for i := 0; i+1 < len(extra); i += 2 {
		_ = mw.WriteField(extra[i], extra[i+1])
	}
	if frame != nil {
		fw, _ := mw.CreateFormFile("input_reference", "frame.png")
		_, _ = fw.Write(frame)
	}
	_ = mw.Close()
	return mw.FormDataContentType(), &body
}

func (vr *videoRig) createWithFrame(t *testing.T, frame []byte) *httptest.ResponseRecorder {
	t.Helper()
	ct, body := multipartCreate(t, frame)
	return vr.do(http.MethodPost, "/v1/videos", vr.key, ct, body)
}

// fetchFrame GETs a capability URL without credentials, as the upstream does.
func (vr *videoRig) fetchFrame(rawURL string) *httptest.ResponseRecorder {
	path := strings.TrimPrefix(rawURL, inputRefTestBase)
	rec := httptest.NewRecorder()
	vr.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestVideoInputReferenceFormURL(t *testing.T) {
	vr := inputRefRig(t, "")
	frame := framePNG(t)
	rec := vr.createWithFrame(t, frame)
	if rec.Code != http.StatusOK {
		t.Fatalf("create with frame: %d %s", rec.Code, rec.Body.String())
	}
	decodeVideo(t, rec)
	if len(vr.up.creates) != 1 {
		t.Fatalf("creates = %+v", vr.up.creates)
	}
	refURL := vr.up.creates[0]["input_reference"]
	if !strings.HasPrefix(refURL, inputRefTestBase+inputRefPathPrefix) || len(strings.TrimPrefix(refURL, inputRefTestBase+inputRefPathPrefix)) != 43 {
		t.Fatalf("upstream input_reference = %q", refURL)
	}
	if strings.Contains(rec.Body.String(), refURL) || strings.Contains(rec.Header().Get("Location"), "input-reference") {
		t.Fatal("the buyer response leaked the capability URL")
	}

	got := vr.fetchFrame(refURL)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), frame) {
		t.Fatalf("fetch = %d (%d bytes)", got.Code, got.Body.Len())
	}
	for k, want := range map[string]string{
		"Content-Type": "image/png", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store",
		"Content-Security-Policy": "sandbox", "Referrer-Policy": "no-referrer",
	} {
		if got.Header().Get(k) != want {
			t.Fatalf("%s = %q, want %q", k, got.Header().Get(k), want)
		}
	}
	// At most inputRefMaxFetches GETs, then the frame is gone.
	for i := 2; i <= inputRefMaxFetches; i++ {
		if c := vr.fetchFrame(refURL).Code; c != http.StatusOK {
			t.Fatalf("fetch %d = %d", i, c)
		}
	}
	if c := vr.fetchFrame(refURL).Code; c != http.StatusNotFound {
		t.Fatalf("fetch past the cap = %d", c)
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store after the fetch cap = %d bytes, %d frames", b, n)
	}
	// Billing is unchanged: same hold as text-to-video.
	if len(vr.admits) != 1 || vr.admits[0].Units != 4 || vr.admits[0].Size != "720x1280" {
		t.Fatalf("admits = %+v", vr.admits)
	}
}

func TestVideoInputReferenceDroppedOnDecidedClose(t *testing.T) {
	vr := inputRefRig(t, "")
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	refURL := vr.up.creates[0]["input_reference"]
	if _, n := vr.srv.inputRefs.stats(); n != 1 {
		t.Fatalf("frames held = %d", n)
	}
	vr.up.set("vup_b", map[string]any{"status": "failed"})
	vr.poll()
	if c := vr.fetchFrame(refURL).Code; c != http.StatusNotFound {
		t.Fatalf("frame still served after the job failed: %d", c)
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store = %d bytes, %d frames", b, n)
	}
}

func TestVideoInputReferenceDroppedOnFailedCreateAndTTL(t *testing.T) {
	vr := inputRefRig(t, "")
	vr.up.createCode = http.StatusInternalServerError
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code == http.StatusOK {
		t.Fatalf("create succeeded against a failing upstream")
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("failed create kept its frame: %d bytes, %d frames", b, n)
	}
	refURL := vr.up.creates[0]["input_reference"]
	if c := vr.fetchFrame(refURL).Code; c != http.StatusNotFound {
		t.Fatalf("frame served after a failed create: %d", c)
	}

	vr.up.createCode = 0
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	refURL = vr.up.creates[1]["input_reference"]
	vr.advance(inputRefTTL)
	if c := vr.fetchFrame(refURL).Code; c != http.StatusNotFound {
		t.Fatalf("frame served past its TTL: %d", c)
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store after TTL = %d bytes, %d frames", b, n)
	}
}

func TestVideoInputReferenceRefusals(t *testing.T) {
	vr := inputRefRig(t, "")
	big := append(framePNG(t), make([]byte, config.MaxVideoInputReferenceBytes)...)
	cases := map[string]struct {
		frame  []byte
		status int
		msg    string
	}{
		"not an image": {[]byte("GIF89a not really"), http.StatusBadRequest, "PNG, JPEG or WebP"},
		"empty":        {[]byte{}, http.StatusBadRequest, "must not be empty"},
		"too large":    {big, http.StatusRequestEntityTooLarge, ""},
	}
	for name, tc := range cases {
		rec := vr.createWithFrame(t, tc.frame)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.msg) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
			t.Fatalf("%s: store = %d bytes, %d frames", name, b, n)
		}
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("a refused frame reached billing or the upstream: %d admits, %d creates", len(vr.admits), len(vr.up.creates))
	}

	// A second file field and a frame on a model without start frames.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	fw, _ := mw.CreateFormFile("image", "x.png")
	_, _ = fw.Write(framePNG(t))
	_ = mw.Close()
	if rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body); rec.Code != http.StatusBadRequest {
		t.Fatalf("other file field: %d", rec.Code)
	}

	off := newVideoRig(t, func(c *config.Config) { c.Public.BaseURL = inputRefTestBase })
	rec := off.createWithFrame(t, framePNG(t))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_reference is not supported") {
		t.Fatalf("disabled model: %d %s", rec.Code, rec.Body.String())
	}
	if b, n := off.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("disabled model kept a frame: %d bytes, %d frames", b, n)
	}
	// Enabled in config but no https public base: refused, not advertised.
	noBase := inputRefRig(t, "", func(c *config.Config) { c.Public.BaseURL = "http://api.example.test" })
	if rec := noBase.createWithFrame(t, framePNG(t)); rec.Code != http.StatusBadRequest {
		t.Fatalf("no https base: %d %s", rec.Code, rec.Body.String())
	}
}

func TestVideoInputReferenceMetadataContent(t *testing.T) {
	vr := inputRefRig(t, config.InputReferenceModeMetadataContent)
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Model    string `json:"model"`
		Prompt   string `json:"prompt"`
		Seconds  string `json:"seconds"`
		Size     string `json:"size"`
		Metadata struct {
			Content []struct {
				Type     string `json:"type"`
				Role     string `json:"role"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(vr.up.creates[0]["_json"]), &got); err != nil {
		t.Fatalf("upstream body: %v (%q)", err, vr.up.creates[0]["_json"])
	}
	if got.Model != "up-video-1" || got.Seconds != "4" || got.Size != "720x1280" || len(got.Metadata.Content) != 1 {
		t.Fatalf("upstream json = %+v", got)
	}
	c := got.Metadata.Content[0]
	if c.Type != "image_url" || c.Role != "first_frame" || !strings.HasPrefix(c.ImageURL.URL, inputRefTestBase+inputRefPathPrefix) {
		t.Fatalf("content = %+v", c)
	}
	if rec := vr.fetchFrame(c.ImageURL.URL); rec.Code != http.StatusOK {
		t.Fatalf("fetch: %d", rec.Code)
	}
}

func TestVideoInputReferenceTextOnlyStillWorks(t *testing.T) {
	vr := inputRefRig(t, config.InputReferenceModeMetadataContent)
	// Without a frame the create stays multipart text fields upstream.
	ct, body := multipartCreate(t, nil)
	if rec := vr.do(http.MethodPost, "/v1/videos", vr.key, ct, body); rec.Code != http.StatusOK {
		t.Fatalf("text-only multipart: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
		t.Fatalf("json: %d %s", rec.Code, rec.Body.String())
	}
	for i, c := range vr.up.creates {
		if _, ok := c["_json"]; ok || c["input_reference"] != "" {
			t.Fatalf("create %d carried a frame: %+v", i, c)
		}
	}
}

func TestInputRefStoreBudgetsAndCaps(t *testing.T) {
	var st inputRefStore
	now := time.Unix(1_800_000_000, 0)
	const budget = 2 * inputRefReserve
	a1 := st.reserve("a", budget, now)
	a2 := st.reserve("a", budget, now)
	if a1 == nil || a2 == nil {
		t.Fatal("first two reservations refused")
	}
	// The per-account cap, on a store of its own so the budget never binds.
	var capped inputRefStore
	for i := 0; i < inputRefPerAccount; i++ {
		if capped.reserve("a", 100*budget, now) == nil {
			t.Fatalf("reservation %d refused below inputRefPerAccount", i+1)
		}
	}
	if capped.reserve("a", 100*budget, now) != nil {
		t.Fatal("an account held more than inputRefPerAccount frames")
	}
	if st.reserve("b", budget, now) != nil {
		t.Fatal("the global byte budget was exceeded")
	}
	// Storing shrinks a reservation to the frame size, freeing budget.
	st.store(a1, [][]byte{[]byte("tiny")}, "image/png")
	st.store(a2, [][]byte{[]byte("tiny")}, "image/png")
	if b, _ := st.stats(); b != 8 {
		t.Fatalf("reserved = %d, want 8", b)
	}
	b1 := st.reserve("b", budget, now)
	if b1 == nil {
		t.Fatal("budget not freed by store")
	}
	st.release(b1)
	st.release(b1) // idempotent
	st.release(nil)
	if _, n := st.stats(); n != 2 {
		t.Fatalf("frames = %d", n)
	}
	// An unstored reservation is never served.
	b2 := st.reserve("b", budget, now)
	if _, _, _, ok := st.fetch(b2.token, now); ok {
		t.Fatal("served a reservation before store")
	}
	st.sweep(now.Add(inputRefTTL))
	if b, n := st.stats(); b != 0 || n != 0 {
		t.Fatalf("after sweep = %d bytes, %d frames", b, n)
	}
}

func TestInputRefPathIsRedactedForLogs(t *testing.T) {
	p := inputRefPathPrefix + strings.Repeat("A", 43)
	if got := logSafePath(p); strings.Contains(got, "AAAA") {
		t.Fatalf("logSafePath = %q", got)
	}
	if got := logSafePath("/v1/videos"); got != "/v1/videos" {
		t.Fatalf("logSafePath = %q", got)
	}
}

func TestModelsAdvertiseInputReferenceOnlyWhenServed(t *testing.T) {
	h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
	})
	body, _ := getModels(t, h, key)
	caps, _ := modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
	if caps["input_reference"] != true {
		t.Fatalf("input_reference = %v", caps["input_reference"])
	}
	h, key, _, _ = newMediaModelsHarness(t, func(c *config.Config) {
		c.Public.BaseURL = "http://insecure.example.test"
		c.RouterBackend.VideoModels[0].InputReference = true
	})
	body, _ = getModels(t, h, key)
	caps, _ = modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
	if caps["input_reference"] != false {
		t.Fatalf("input_reference without an https base = %v", caps["input_reference"])
	}
}

func TestVideoInputReferenceCancelDuringCreateDropsFrame(t *testing.T) {
	vr := inputRefRig(t, "")
	vr.up.onCreate = func() {
		vr.mu.Lock()
		reqID := vr.admits[len(vr.admits)-1].RequestID
		vr.mu.Unlock()
		row, err := vr.store.GetVideoJobByRequest(context.Background(), reqID)
		if err != nil {
			t.Errorf("row before create: %v", err)
			return
		}
		if _, ok, err := vr.srv.cancelOpenVideo(context.Background(), vr.store, row); !ok || err != nil {
			t.Errorf("cancel in flight: %v %v", ok, err)
		}
	}
	rec := vr.createWithFrame(t, framePNG(t))
	if rec.Code != http.StatusOK || decodeVideo(t, rec).Status != "cancelled" {
		t.Fatalf("create after cancel: %d %s", rec.Code, rec.Body.String())
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("frame kept after a cancel during create: %d bytes, %d frames", b, n)
	}
}

func TestVideoInputReferenceNothingReservedBeforeChecks(t *testing.T) {
	vr := inputRefRig(t, "")
	// A frame part before the model field is refused unread.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("input_reference", "frame.png")
	_, _ = fw.Write(framePNG(t))
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	_ = mw.Close()
	rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "before input_reference") {
		t.Fatalf("frame first: %d %s", rec.Code, rec.Body.String())
	}

	// Part headers count against the plain 64 KiB limit until a frame
	// has reserved memory.
	var hdr bytes.Buffer
	mw = multipart.NewWriter(&hdr)
	_ = mw.WriteField("model", "test/video-model")
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="input_reference"; filename="f.png"`)
	h.Set("X-Pad", strings.Repeat("a", 1<<20))
	pw, _ := mw.CreatePart(h)
	_, _ = pw.Write(framePNG(t))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/videos", &hdr)
	req.ContentLength = -1 // chunked: no declared length to refuse early
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+vr.key)
	rec = httptest.NewRecorder()
	vr.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB part header: %d %s", rec.Code, rec.Body.String())
	}

	// An account at its open-job cap is refused before a reservation.
	capped := inputRefRig(t, "", func(c *config.Config) { c.RouterBackend.VideoMaxActivePerAccount = 1 })
	if rec := capped.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
		t.Fatalf("first job: %d %s", rec.Code, rec.Body.String())
	}
	rec = capped.createWithFrame(t, framePNG(t))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over the job cap: %d %s", rec.Code, rec.Body.String())
	}
	for name, r := range map[string]*videoRig{"order": vr, "capped": capped} {
		if b, n := r.srv.inputRefs.stats(); b != 0 || n != 0 {
			t.Fatalf("%s: store = %d bytes, %d frames", name, b, n)
		}
	}
}

func TestVideoInputReferenceOffKeepsPlainLimit(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) { c.Public.BaseURL = inputRefTestBase })
	ct, body := multipartCreate(t, append(framePNG(t), make([]byte, 1<<20)...))
	rec := vr.do(http.MethodPost, "/v1/videos", vr.key, ct, body)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB body with start frames off: %d %s", rec.Code, rec.Body.String())
	}
}

func TestVideoInputReferenceChunkedOversizeIs413(t *testing.T) {
	vr := inputRefRig(t, "")
	ct, body := multipartCreate(t, append(framePNG(t), make([]byte, config.MaxVideoInputReferenceBytes)...))
	req := httptest.NewRequest(http.MethodPost, "/v1/videos", body)
	req.ContentLength = -1
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Authorization", "Bearer "+vr.key)
	rec := httptest.NewRecorder()
	vr.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversize: %d %s", rec.Code, rec.Body.String())
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store = %d bytes, %d frames", b, n)
	}
}

func TestInputRefStoredFrameHoldsItsChunks(t *testing.T) {
	chunks, size, tooLarge, err := readInputRefChunks(bytes.NewReader(make([]byte, inputRefChunk+10)))
	if err != nil || tooLarge || size != inputRefChunk+10 || len(chunks) != 2 {
		t.Fatalf("chunks=%d size=%d tooLarge=%v err=%v", len(chunks), size, tooLarge, err)
	}
	var st inputRefStore
	now := time.Unix(1_800_000_000, 0)
	h := st.reserve("a", inputRefReserve, now)
	st.store(h, chunks, "image/png")
	if b, _ := st.stats(); b != 2*inputRefChunk {
		t.Fatalf("held = %d, want the chunk capacities %d", b, 2*inputRefChunk)
	}
	if _, _, tooLarge, _ := readInputRefChunks(bytes.NewReader(make([]byte, config.MaxVideoInputReferenceBytes+1))); !tooLarge {
		t.Fatal("an oversized frame was accepted")
	}
}

func TestVideoInputReferenceLimitDropsAfterFrame(t *testing.T) {
	vr := inputRefRig(t, "")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	fw, _ := mw.CreateFormFile("input_reference", "frame.png")
	_, _ = fw.Write(framePNG(t))
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="size"`)
	h.Set("X-Pad", strings.Repeat("a", 1<<20))
	pw, _ := mw.CreatePart(h)
	_, _ = pw.Write([]byte("1280x720"))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/videos", &body)
	req.ContentLength = -1
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+vr.key)
	rec := httptest.NewRecorder()
	vr.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB part header after a frame: %d %s", rec.Code, rec.Body.String())
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store = %d bytes, %d frames", b, n)
	}
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %+v", vr.admits)
	}
}

// slowReader returns at most n bytes per Read, like a network connection.
type slowReader struct {
	r io.Reader
	n int
}

func (s slowReader) Read(p []byte) (int, error) {
	if len(p) > s.n {
		p = p[:s.n]
	}
	return s.r.Read(p)
}

func TestCreateBodyLimitNeverReadsPastItsLimit(t *testing.T) {
	src := bytes.NewReader(make([]byte, 100))
	l := &createBodyLimit{r: io.NopCloser(slowReader{src, 7}), limit: 40}
	got, err := io.ReadAll(l)
	if !errors.Is(err, errCreateBodyTooLarge) || len(got) != 40 || src.Len() != 60 {
		t.Fatalf("read %d, left %d, err %v", len(got), src.Len(), err)
	}
	l.raiseBy(100)
	rest, err := io.ReadAll(l)
	if err != nil || len(rest) != 60 {
		t.Fatalf("after raise: %d %v", len(rest), err)
	}
}

func TestVideoInputReferenceFailedUploadsSpendRefusalBudget(t *testing.T) {
	vr := inputRefRig(t, "")
	got := 0
	for i := 0; i < 10; i++ {
		rec := vr.createWithFrame(t, []byte("not an image at all"))
		if rec.Code == http.StatusTooManyRequests {
			assertErrorCode(t, rec.Body.String(), "rate_limited")
			got = i
			break
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad frame %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if got == 0 {
		t.Fatal("failed uploads never hit the refusal budget")
	}
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("store = %d bytes, %d frames", b, n)
	}
}

func TestVideoCreateBodyOfExactlyThePlainLimit(t *testing.T) {
	vr := newVideoRig(t)
	prefix := `{"model":"test/video-model","prompt":"x","seconds":4}`
	body := prefix + strings.Repeat(" ", videoCreateMaxBody-len(prefix))
	if len(body) != videoCreateMaxBody {
		t.Fatal("bad fixture")
	}
	if rec := vr.create(body); rec.Code != http.StatusOK {
		t.Fatalf("exactly %d bytes: %d %s", videoCreateMaxBody, rec.Code, rec.Body.String())
	}
	if rec := vr.create(body + " "); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over: %d %s", rec.Code, rec.Body.String())
	}
}

// Only the validated image is served: a second image appended after the
// first is not stored, and Content-Length matches the bytes kept.
func TestVideoStartFrameServesOnlyTheFirstImage(t *testing.T) {
	small := pngOfSize(t, 8, 8)
	small2 := jpegOfSize(t, 64, 48)
	for name, c := range map[string]struct{ upload, want []byte }{
		"PNG then a large PNG":           {append(append([]byte(nil), small...), pngOfSize(t, 4097, 16)...), small},
		"JPEG, a stray byte, large JPEG": {append(append(append([]byte(nil), small2...), 0x01), jpegOfSize(t, 4200, 16)...), small2},
	} {
		t.Run(name, func(t *testing.T) {
			vr := inputRefRig(t, "")
			rec := vr.createWithFrame(t, c.upload)
			if rec.Code != http.StatusOK {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
			got := vr.fetchFrame(vr.up.creates[0]["input_reference"])
			if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), c.want) ||
				got.Header().Get("Content-Length") != strconv.Itoa(len(c.want)) {
				t.Fatalf("served %d bytes (Content-Length %s), want %d", got.Body.Len(), got.Header().Get("Content-Length"), len(c.want))
			}
		})
	}
}
