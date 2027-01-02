package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// endFramePNG is a still PNG that differs from framePNG, so a test can
// tell which frame the upstream was served.
func endFramePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 6, 6))
	img.Set(2, 3, color.RGBA{B: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// endRefRig is a video rig whose model accepts start and end frames.
func endRefRig(t *testing.T, mode string, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	return inputRefRig(t, mode, append([]func(*config.Config){func(c *config.Config) {
		c.RouterBackend.VideoModels[0].EndReference = true
	}}, mutate...)...)
}

// framePart is one file part of a multipart create.
type framePart struct {
	field string
	data  []byte
}

// createWithFrames sends a multipart create with the given file parts, in
// order, after the text fields.
func (vr *videoRig) createWithFrames(t *testing.T, parts ...framePart) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "the wave rolls in")
	_ = mw.WriteField("seconds", "4")
	for _, p := range parts {
		fw, _ := mw.CreateFormFile(p.field, "frame.png")
		_, _ = fw.Write(p.data)
	}
	_ = mw.Close()
	return vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
}

func assertInputRefsEmpty(t *testing.T, vr *videoRig, when string) {
	t.Helper()
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("%s: frame store holds %d bytes, %d frames; want 0, 0", when, b, n)
	}
}

func isCapabilityURL(u string) bool {
	return strings.HasPrefix(u, inputRefTestBase+inputRefPathPrefix) && len(strings.TrimPrefix(u, inputRefTestBase+inputRefPathPrefix)) == 43
}

// The relay receives both frames as separate capability URLs in the
// form fields input_reference and end_reference, and each URL serves its
// own image.
func TestVideoEndReferenceFormURLSendsStartAndEnd(t *testing.T) {
	vr := endRefRig(t, "")
	start, end := framePNG(t), endFramePNG(t)
	rec := vr.createWithFrames(t, framePart{"input_reference", start}, framePart{"end_reference", end})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.up.creates) != 1 {
		t.Fatalf("creates = %+v", vr.up.creates)
	}
	startURL, endURL := vr.up.creates[0]["input_reference"], vr.up.creates[0]["end_reference"]
	if !isCapabilityURL(startURL) || !isCapabilityURL(endURL) || startURL == endURL {
		t.Fatalf("upstream frames: input_reference=%q end_reference=%q", startURL, endURL)
	}
	if strings.Contains(rec.Body.String(), endURL) {
		t.Fatal("the buyer response leaked the end-frame capability URL")
	}
	if got := vr.fetchFrame(startURL); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), start) {
		t.Fatalf("start fetch = %d, %d bytes", got.Code, got.Body.Len())
	}
	if got := vr.fetchFrame(endURL); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), end) || got.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("end fetch = %d, %d bytes, %q", got.Code, got.Body.Len(), got.Header().Get("Content-Type"))
	}
	if _, n := vr.srv.inputRefs.stats(); n != 2 {
		t.Fatalf("frames held = %d, want 2", n)
	}
	// Billing is unchanged: the same hold as text-to-video.
	if len(vr.admits) != 1 || vr.admits[0].Units != 4 || vr.admits[0].Size != "720x1280" {
		t.Fatalf("admits = %+v", vr.admits)
	}
	// A decided close drops both frames.
	vr.up.set("vup_b", map[string]any{"status": "failed"})
	vr.poll()
	for _, u := range []string{startURL, endURL} {
		if c := vr.fetchFrame(u).Code; c != http.StatusNotFound {
			t.Fatalf("frame still served after the job failed: %d", c)
		}
	}
	assertInputRefsEmpty(t, vr, "after the decided close")
}

// An end frame alone goes up as end_reference only, and the part order
// does not matter.
func TestVideoEndReferenceAloneFormURL(t *testing.T) {
	vr := endRefRig(t, "")
	end := endFramePNG(t)
	if rec := vr.createWithFrames(t, framePart{"end_reference", end}); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	c := vr.up.creates[0]
	if _, ok := c["input_reference"]; ok || !isCapabilityURL(c["end_reference"]) {
		t.Fatalf("upstream create = %+v", c)
	}
	if got := vr.fetchFrame(c["end_reference"]); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), end) {
		t.Fatalf("end fetch = %d", got.Code)
	}
	// End frame first, start frame second.
	if rec := vr.createWithFrames(t, framePart{"end_reference", end}, framePart{"input_reference", framePNG(t)}); rec.Code != http.StatusOK {
		t.Fatalf("reversed create: %d %s", rec.Code, rec.Body.String())
	}
	c = vr.up.creates[1]
	if got := vr.fetchFrame(c["end_reference"]); !bytes.Equal(got.Body.Bytes(), end) {
		t.Fatal("end_reference does not serve the end frame")
	}
	if got := vr.fetchFrame(c["input_reference"]); !bytes.Equal(got.Body.Bytes(), framePNG(t)) {
		t.Fatal("input_reference does not serve the start frame")
	}
}

type metadataContentBody struct {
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

func TestVideoEndReferenceMetadataContent(t *testing.T) {
	vr := endRefRig(t, config.InputReferenceModeMetadataContent)
	start, end := framePNG(t), endFramePNG(t)
	if rec := vr.createWithFrames(t, framePart{"input_reference", start}, framePart{"end_reference", end}); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.createWithFrames(t, framePart{"end_reference", end}); rec.Code != http.StatusOK {
		t.Fatalf("end-only create: %d %s", rec.Code, rec.Body.String())
	}
	var both, endOnly metadataContentBody
	if err := json.Unmarshal([]byte(vr.up.creates[0]["_json"]), &both); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(vr.up.creates[1]["_json"]), &endOnly); err != nil {
		t.Fatal(err)
	}
	bc := both.Metadata.Content
	if len(bc) != 2 || bc[0].Role != "first_frame" || bc[1].Role != "last_frame" || bc[0].Type != "image_url" || bc[1].Type != "image_url" {
		t.Fatalf("both content = %+v", bc)
	}
	if got := vr.fetchFrame(bc[0].ImageURL.URL); !bytes.Equal(got.Body.Bytes(), start) {
		t.Fatal("first_frame does not serve the start frame")
	}
	if got := vr.fetchFrame(bc[1].ImageURL.URL); !bytes.Equal(got.Body.Bytes(), end) {
		t.Fatal("last_frame does not serve the end frame")
	}
	ec := endOnly.Metadata.Content
	if len(ec) != 1 || ec[0].Role != "last_frame" || !isCapabilityURL(ec[0].ImageURL.URL) {
		t.Fatalf("end-only content = %+v", ec)
	}
}

// A model without end_reference refuses the part before any memory,
// billing or upstream call.
func TestVideoEndReferenceRefusedForModelWithoutIt(t *testing.T) {
	vr := inputRefRig(t, "")
	rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", endFramePNG(t)})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference is not supported for this model") {
		t.Fatalf("end frame to a start-frame-only model: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "invalid_request")
	if !strings.Contains(rec.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("error type: %s", rec.Body.String())
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("refused end frame reached billing or upstream: admits %d creates %d", len(vr.admits), len(vr.up.creates))
	}
	assertInputRefsEmpty(t, vr, "after the refused end frame")
	// An end frame alone is refused before any reservation: a frame that
	// was reserved and then refused would count toward the account's
	// refusal budget.
	vr = inputRefRig(t, "")
	rec = vr.createWithFrames(t, framePart{"end_reference", endFramePNG(t)})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference is not supported for this model") {
		t.Fatalf("end frame alone to a start-frame-only model: %d %s", rec.Code, rec.Body.String())
	}
	if _, counted := vr.srv.mediaRefusalWindows.Load("acct-img"); counted {
		t.Fatal("the end frame was reserved before it was refused")
	}
	// The start frame alone still works on that model.
	if rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}); rec.Code != http.StatusOK {
		t.Fatalf("start-only create: %d %s", rec.Code, rec.Body.String())
	}
}

// Every failure after a frame is reserved releases both reservations.
func TestVideoEndReferenceReleasesBothFramesOnEveryFailure(t *testing.T) {
	t.Run("invalid end frame after a stored start frame", func(t *testing.T) {
		vr := endRefRig(t, "")
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", []byte("not an image at all")})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference must be a valid PNG, JPEG or WebP image") {
			t.Fatalf("bad end frame: %d %s", rec.Code, rec.Body.String())
		}
		if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
		}
		assertInputRefsEmpty(t, vr, "after the invalid end frame")
	})
	t.Run("empty end frame", func(t *testing.T) {
		vr := endRefRig(t, "")
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", nil})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference must not be empty") {
			t.Fatalf("empty end frame: %d %s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the empty end frame")
	})
	t.Run("end frame sent twice", func(t *testing.T) {
		vr := endRefRig(t, "")
		rec := vr.createWithFrames(t, framePart{"end_reference", endFramePNG(t)}, framePart{"end_reference", endFramePNG(t)})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference must be sent once") {
			t.Fatalf("duplicate end frame: %d %s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the duplicate end frame")
	})
	t.Run("bad field after both frames", func(t *testing.T) {
		vr := endRefRig(t, "")
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.WriteField("prompt", "x")
		for _, p := range []framePart{{"input_reference", framePNG(t)}, {"end_reference", endFramePNG(t)}} {
			fw, _ := mw.CreateFormFile(p.field, "f.png")
			_, _ = fw.Write(p.data)
		}
		_ = mw.WriteField("seconds", "7")
		_ = mw.Close()
		rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "seconds must be one of") {
			t.Fatalf("bad seconds: %d %s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the refused seconds")
	})
	t.Run("oversized end frame", func(t *testing.T) {
		vr := endRefRig(t, "")
		big := append(append([]byte{}, framePNG(t)...), make([]byte, config.MaxVideoInputReferenceBytes)...)
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", big})
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "end_reference must be at most 10 MB") {
			t.Fatalf("oversized end frame: %d %.200s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the oversized end frame")
	})
	t.Run("end frame past the dimension cap", func(t *testing.T) {
		vr := endRefRig(t, "", func(c *config.Config) {
			c.RouterBackend.VideoInputReferenceMaxDimension = config.MinVideoInputReferenceMaxDimension
		})
		img := image.NewRGBA(image.Rect(0, 0, config.MinVideoInputReferenceMaxDimension+1, 4))
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", buf.Bytes()})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "end_reference must be at most 256x256 pixels") {
			t.Fatalf("wide end frame: %d %s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the wide end frame")
	})
	t.Run("connection drops mid end frame", func(t *testing.T) {
		vr := endRefRig(t, "")
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.WriteField("prompt", "x")
		fw, _ := mw.CreateFormFile("input_reference", "s.png")
		_, _ = fw.Write(framePNG(t))
		fw, _ = mw.CreateFormFile("end_reference", "e.png")
		end := endFramePNG(t)
		_, _ = fw.Write(end)
		_ = mw.Close()
		raw := body.Bytes()
		cut := bytes.Index(raw, end) + len(end)/2
		req := httptest.NewRequest(http.MethodPost, "/v1/videos", &droppingReader{data: raw[:cut]})
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+vr.key)
		rec := httptest.NewRecorder()
		vr.srv.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusOK || len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("dropped body: %d, admits %d, creates %d", rec.Code, len(vr.admits), len(vr.up.creates))
		}
		assertInputRefsEmpty(t, vr, "after the dropped connection")
	})
	t.Run("billing refuses the admit", func(t *testing.T) {
		// Refused after the parse and before the job exists: only the
		// create handler's own release can free the frames.
		vr := endRefRig(t, "")
		vr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
			return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance", "message": "insufficient_balance"}}
		}
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", endFramePNG(t)})
		if rec.Code != http.StatusPaymentRequired {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		if len(vr.up.creates) != 0 {
			t.Fatalf("creates = %d", len(vr.up.creates))
		}
		assertInputRefsEmpty(t, vr, "after the refused admit")
	})
	t.Run("upstream create fails", func(t *testing.T) {
		vr := endRefRig(t, "")
		vr.up.createCode = http.StatusInternalServerError
		if rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", endFramePNG(t)}); rec.Code == http.StatusOK {
			t.Fatal("create succeeded against a failing upstream")
		}
		if len(vr.up.creates) != 1 || vr.up.creates[0]["end_reference"] == "" {
			t.Fatalf("creates = %+v", vr.up.creates)
		}
		if c := vr.fetchFrame(vr.up.creates[0]["end_reference"]).Code; c != http.StatusNotFound {
			t.Fatalf("end frame served after a failed create: %d", c)
		}
		assertInputRefsEmpty(t, vr, "after the failed upstream create")
	})
	t.Run("cancel", func(t *testing.T) {
		vr := endRefRig(t, "")
		rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", endFramePNG(t)})
		if rec.Code != http.StatusOK {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		if _, n := vr.srv.inputRefs.stats(); n != 2 {
			t.Fatalf("frames held = %d, want 2", n)
		}
		v := decodeVideo(t, rec)
		if rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
		}
		assertInputRefsEmpty(t, vr, "after the cancel")
	})
}

// The relay guardrails refuse an end frame exactly as they refuse a start
// frame: before any memory, billing or upstream call.
func TestVideoEndReferenceFailsClosedWithoutBuyerRef(t *testing.T) {
	vr := relayRig(t, "", "", func(c *config.Config) {
		c.RouterBackend.VideoModels[0].EndReference = true
	})
	rec := vr.createWithFrames(t, framePart{"end_reference", endFramePNG(t)})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "video_start_frame_unavailable") {
		t.Fatalf("end frame without a buyer reference secret: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.up.creates) != 0 || len(vr.admits) != 0 {
		t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
	}
	assertInputRefsEmpty(t, vr, "after the refused end frame")
	// The upstream create refuses an end frame too (defense in depth).
	m := vr.cfg.RouterBackend.VideoModels[0]
	h := vr.srv.inputRefs.reserve("acct", vr.cfg.RouterBackend.VideoInputReferenceTotalBytes(), time.Now())
	defer vr.srv.inputRefs.release(h)
	_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 4, size: "720x1280", endRef: h, accountID: "acct"}, vr.srv.videoModelBase(m))
	if err == nil || err.code != "video_start_frame_unavailable" || len(vr.up.creates) != 0 {
		t.Fatalf("upstream create with an end frame = %+v, creates %d", err, len(vr.up.creates))
	}
}

// createUpstreamVideo never sends an end frame for a model without
// end_reference, even if one reached it.
func TestVideoEndReferenceUpstreamCreateFailsClosed(t *testing.T) {
	vr := inputRefRig(t, "")
	m := vr.cfg.RouterBackend.VideoModels[0]
	h := vr.srv.inputRefs.reserve("acct", vr.cfg.RouterBackend.VideoInputReferenceTotalBytes(), time.Now())
	defer vr.srv.inputRefs.release(h)
	_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 4, size: "720x1280", endRef: h, accountID: "acct"}, vr.srv.videoModelBase(m))
	if err == nil || len(vr.up.creates) != 0 {
		t.Fatalf("end frame sent for a model without end_reference: err %+v, creates %d", err, len(vr.up.creates))
	}
}

// A frame is served at most 10 times (GET or HEAD), then it is gone.
func TestVideoInputReferenceFetchCapIsTen(t *testing.T) {
	vr := inputRefRig(t, "")
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	refURL := vr.up.creates[0]["input_reference"]
	for i := 1; i <= 10; i++ {
		if c := vr.fetchFrame(refURL).Code; c != http.StatusOK {
			t.Fatalf("fetch %d of 10 = %d", i, c)
		}
	}
	if c := vr.fetchFrame(refURL).Code; c != http.StatusNotFound {
		t.Fatalf("fetch 11 = %d, want 404", c)
	}
	assertInputRefsEmpty(t, vr, "after the fetch cap")
}

// At the default budget, three accounts each get room even when the
// first two try to hold four unstored frames each: an account reserves at
// most inputRefPerAccountBytes (two frames being read).
func TestInputRefStoreDefaultBudgetServesThreeAccounts(t *testing.T) {
	var st inputRefStore
	now := time.Unix(1_800_000_000, 0)
	budget := (config.RouterBackendConfig{}).VideoInputReferenceTotalBytes()
	if budget != config.DefaultVideoInputReferenceTotalBytes {
		t.Fatalf("default budget = %d", budget)
	}
	got := map[string]int{}
	for _, acct := range []string{"a", "b", "c"} {
		for i := 0; i < inputRefPerAccountEndFrames; i++ {
			if st.reserveFor(acct, budget, now, inputRefPerAccountEndFrames) != nil {
				got[acct]++
			}
		}
	}
	if got["a"] > 2 || got["b"] > 2 {
		t.Fatalf("one account reserved more than two unstored frames: %v", got)
	}
	if got["c"] < 1 {
		t.Fatalf("a third account got no room at the default budget: %v", got)
	}
}

// Four frames per account only for a model that takes end frames, and only
// once earlier frames have shrunk to their stored size; a start-frame-only
// model keeps the account at two however small its frames are.
func TestInputRefStorePerAccountFrameLimits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	budget := (config.RouterBackendConfig{}).VideoInputReferenceTotalBytes()
	tiny := [][]byte{[]byte("tiny")}

	var startOnly inputRefStore
	for i := 0; i < 2; i++ {
		h := startOnly.reserveFor("a", budget, now, inputRefPerAccount)
		if h == nil {
			t.Fatalf("start-only frame %d refused", i+1)
		}
		startOnly.store(h, tiny, "image/png")
	}
	if startOnly.reserveFor("a", budget, now, inputRefPerAccount) != nil {
		t.Fatal("an account without end frames held a third frame")
	}

	var withEnd inputRefStore
	for i := 0; i < 4; i++ {
		h := withEnd.reserveFor("a", budget, now, inputRefPerAccountEndFrames)
		if h == nil {
			t.Fatalf("end-frame model: frame %d of 4 refused", i+1)
		}
		withEnd.store(h, tiny, "image/png")
	}
	if withEnd.reserveFor("a", budget, now, inputRefPerAccountEndFrames) != nil {
		t.Fatal("an account held a fifth frame")
	}
	// Dropping frames frees the account's bytes and frames.
	withEnd.sweep(now.Add(inputRefTTL))
	if withEnd.reserveFor("a", budget, now.Add(inputRefTTL), inputRefPerAccountEndFrames) == nil {
		t.Fatal("the account was not freed by the sweep")
	}
	if len(withEnd.perAcctBytes) != 1 || withEnd.perAcctBytes["a"] != inputRefReserve {
		t.Fatalf("per-account bytes after the sweep = %v", withEnd.perAcctBytes)
	}
}

// Through the create path: a start-frame-only model holds an account to two
// frames; an end-frame model lets it run two creates with both frames.
func TestVideoFramesPerAccountThroughCreate(t *testing.T) {
	vr := inputRefRig(t, "")
	for i := 0; i < 2; i++ {
		if rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}); rec.Code != http.StatusOK {
			t.Fatalf("start-only create %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Too many video frames") {
		t.Fatalf("third start frame for one account: %d %s", rec.Code, rec.Body.String())
	}

	vr = endRefRig(t, "")
	for i := 0; i < 2; i++ {
		if rec := vr.createWithFrames(t, framePart{"input_reference", framePNG(t)}, framePart{"end_reference", endFramePNG(t)}); rec.Code != http.StatusOK {
			t.Fatalf("start+end create %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if _, n := vr.srv.inputRefs.stats(); n != 4 {
		t.Fatalf("frames held = %d, want 4", n)
	}
	if rec := vr.createWithFrames(t, framePart{"end_reference", endFramePNG(t)}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("fifth frame for one account: %d %s", rec.Code, rec.Body.String())
	}
}

// A multipart create may declare room for two frames only when some model
// the account may use takes end frames.
func TestVideoCreateMaxDeclaredWithEndReference(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	if got, want := endRefRig(t, "").srv.videoCreateMaxDeclared(req, "acct-img"), int64(2*config.MaxVideoInputReferenceBytes+inputRefMultipartOverhead); got != want {
		t.Fatalf("end_reference model: max declared = %d, want %d", got, want)
	}
	if got, want := inputRefRig(t, "").srv.videoCreateMaxDeclared(req, "acct-img"), int64(config.MaxVideoInputReferenceBytes+inputRefMultipartOverhead); got != want {
		t.Fatalf("start-frame-only model: max declared = %d, want %d", got, want)
	}
}

func TestModelsAdvertiseEndReference(t *testing.T) {
	caps := func(mutate func(*config.Config)) map[string]any {
		t.Helper()
		h, key, _, _ := newMediaModelsHarness(t, mutate)
		body, _ := getModels(t, h, key)
		c, _ := modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
		return c
	}
	on := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoModels[0].EndReference = true
	})
	if on["end_reference"] != true || on["input_reference"] != true {
		t.Fatalf("enabled: capabilities = %v", on)
	}
	off := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
	})
	if v, ok := off["end_reference"]; !ok || v != false {
		t.Fatalf("start-only model: end_reference = %v (present %v)", v, ok)
	}
	// No https public base: neither frame can be fetched.
	noBase := caps(func(c *config.Config) {
		c.Public.BaseURL = ""
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoModels[0].EndReference = true
	})
	if noBase["end_reference"] != false {
		t.Fatalf("no public base: end_reference = %v", noBase["end_reference"])
	}
	// Start frames blocked by the relay guardrails hide end frames too.
	blocked := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoModels[0].EndReference = true
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL}
	})
	if blocked["end_reference"] != false || blocked["input_reference"] != false {
		t.Fatalf("blocked: capabilities = %v", blocked)
	}
}

// The relay's end-frame refusals reach the buyer as clean public errors;
// the upstream message never does.
func TestVideoEndReferenceUpstreamErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		upstreamCode string
		status       int
		code         string
	}{
		{"video_end_frame_not_supported", http.StatusBadRequest, "end_reference_not_supported"},
		{"video_end_frame_rejected", http.StatusBadRequest, "video_frame_rejected"},
		{"video_frame_rejected", http.StatusBadRequest, "video_frame_rejected"},
		{"video_end_frame_host_not_allowed", http.StatusServiceUnavailable, "video_end_frame_unavailable"},
		{"invalid_video_request", http.StatusBadRequest, "video_request_rejected"},
		{"", http.StatusBadRequest, "video_request_rejected"},
	} {
		t.Run(tc.upstreamCode, func(t *testing.T) {
			vr := endRefRig(t, "")
			vr.up.createCode = http.StatusBadRequest
			vr.up.createErrBody = `{"error":{"message":"upstream secret detail","type":"invalid_request_error","code":"` + tc.upstreamCode + `"}}`
			rec := vr.createWithFrames(t, framePart{"end_reference", endFramePNG(t)})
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
			assertInputRefsEmpty(t, vr, "after the refused create")
		})
	}
}

func TestVideoEndReferenceConfigRequiresInputReference(t *testing.T) {
	routes := []GatewayPolicyVideoRelayRoute{{
		ID: "v1", UpstreamID: "v1", RelayPath: "/_relay/video", Sizes: []string{"720x1280"}, Seconds: []int{5}, EndReference: true,
	}}
	if err := validateGatewayPolicyVideoRelayRoutes(routes, nil, nil); err == nil || !strings.Contains(err.Error(), "end_reference requires input_reference") {
		t.Fatalf("policy end_reference without input_reference: %v", err)
	}
	routes[0].InputReference = true
	if err := validateGatewayPolicyVideoRelayRoutes(routes, nil, nil); err != nil {
		t.Fatalf("policy end_reference with input_reference: %v", err)
	}
	// The policy field decodes (the strict decoder refuses unknown keys)
	// and reaches the hydrated model.
	var decoded GatewayPolicyVideoRelayRoute
	if err := decodeStrictPolicyJSON([]byte(`{"id":"v1","upstream_id":"v1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"input_reference":true,"end_reference":true}`), &decoded); err != nil || !decoded.EndReference {
		t.Fatalf("decode: %+v %v", decoded, err)
	}
	hydrated, err := hydrateDynamicVideoRelayRouteModels(config.RouterBackendConfig{
		VideoModels: []config.RouterBackendVideoModelConfig{{ID: "static", BaseURL: "https://relay.example.invalid/_relay/video", APIKey: "k"}},
	}, nil, []GatewayPolicyVideoRelayRoute{decoded})
	if err != nil || len(hydrated) != 1 || !hydrated[0].EndReference || !hydrated[0].InputReference {
		t.Fatalf("hydrated = %+v %v", hydrated, err)
	}
}

// droppingReader yields data, then fails as a dropped connection does.
type droppingReader struct {
	data []byte
	off  int
}

func (r *droppingReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, errors.New("connection reset by peer")
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}
