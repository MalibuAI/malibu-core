package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const testBuyerRefSecret = "test-only-buyer-ref-secret-0123456789abcdef"

var buyerRefRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The fixed v1 test vector shared with the relay.
func TestVideoBuyerRefTestVector(t *testing.T) {
	got := videoBuyerRef([]byte(testBuyerRefSecret), "acct_test_0001")
	if got != "674fbcd9732ac635cb75a96e0c33eef7bdfc3d422470d155eefcaa00ff9a49b5" {
		t.Fatalf("buyer ref = %s", got)
	}
	if !buyerRefRE.MatchString(got) {
		t.Fatalf("buyer ref is not 64 lowercase hex: %q", got)
	}
	if videoBuyerRef([]byte(testBuyerRefSecret), "acct_test_0002") == got {
		t.Fatal("two accounts share a reference")
	}
	if videoBuyerRef([]byte(testBuyerRefSecret+"x"), "acct_test_0001") == got {
		t.Fatal("the reference does not depend on the secret")
	}
}

// relayRig is a video rig whose model base is a listed relay base.
func relayRig(t *testing.T, mode string, secret string, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	return inputRefRig(t, mode, append([]func(*config.Config){func(c *config.Config) {
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL + "/"}
		c.RouterBackend.VideoBuyerRefSecret = secret
	}}, mutate...)...)
}

func (vr *videoRig) refsFor(prefix string) []string {
	vr.up.mu.Lock()
	defer vr.up.mu.Unlock()
	var out []string
	for _, r := range vr.up.buyerRefs {
		if strings.HasPrefix(r[0], prefix) {
			out = append(out, r[1])
		}
	}
	return out
}

func TestVideoBuyerRefOnlyOnRelayCreate(t *testing.T) {
	for _, mode := range []string{config.InputReferenceModeFormURL, config.InputReferenceModeMetadataContent} {
		t.Run(mode, func(t *testing.T) {
			vr := relayRig(t, mode, testBuyerRefSecret)
			rec := vr.createWithFrame(t, framePNG(t))
			if rec.Code != http.StatusOK {
				t.Fatalf("create with frame: %d %s", rec.Code, rec.Body.String())
			}
			v := decodeVideo(t, rec)
			// Text-to-video creates to a relay carry it too.
			if rec := vr.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
				t.Fatalf("text create: %d %s", rec.Code, rec.Body.String())
			}
			acct := vr.admits[0].AccountID
			if acct == "" {
				t.Fatal("rig account id is empty")
			}
			want := videoBuyerRef([]byte(testBuyerRefSecret), acct)
			creates := vr.refsFor("POST ")
			if len(creates) != 2 || creates[0] != want || creates[1] != want {
				t.Fatalf("create refs = %q, want %q", creates, want)
			}
			if mode == config.InputReferenceModeMetadataContent && !strings.Contains(vr.up.creates[0]["_json"], "first_frame") {
				t.Fatalf("metadata_content create = %+v", vr.up.creates[0])
			}
			if mode == config.InputReferenceModeFormURL && vr.up.creates[0]["input_reference"] == "" {
				t.Fatalf("form_url create = %+v", vr.up.creates[0])
			}
			// Poll, content and delete never carry it.
			vr.poll()
			vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100, "expires_at": vr.now().Add(24 * time.Hour).Unix()})
			vr.poll()
			vr.poll()
			if got := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); got.Code != http.StatusOK {
				t.Fatalf("content: %d %s", got.Code, got.Body.String())
			}
			if got := vr.do(http.MethodDelete, "/v1/videos/"+v.ID, vr.key, "", nil); got.Code != http.StatusOK {
				t.Fatalf("delete: %d %s", got.Code, got.Body.String())
			}
			vr.up.mu.Lock()
			defer vr.up.mu.Unlock()
			var sawGet, sawContent, sawDelete bool
			for _, r := range vr.up.buyerRefs {
				if strings.HasPrefix(r[0], "POST ") {
					continue
				}
				sawGet = sawGet || strings.HasPrefix(r[0], "GET /vup_")
				sawContent = sawContent || strings.HasSuffix(r[0], "/content")
				sawDelete = sawDelete || strings.HasPrefix(r[0], "DELETE ")
				if r[1] != "" {
					t.Fatalf("%s carried the buyer reference", r[0])
				}
			}
			if !sawGet || !sawContent || !sawDelete {
				t.Fatalf("poll or content not exercised: %+v", vr.up.buyerRefs)
			}
		})
	}
}

func TestVideoBuyerRefAbsentForNonRelayBase(t *testing.T) {
	// A secret is set but the model base is not listed: no header, and
	// start frames still work (the base is not a relay route).
	vr := inputRefRig(t, "", func(c *config.Config) {
		c.RouterBackend.VideoRelayBaseURLs = []string{"https://relay.example/_relay/video"}
		c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
	})
	if rec := vr.createWithFrame(t, framePNG(t)); rec.Code != http.StatusOK {
		t.Fatalf("create with frame: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
		t.Fatalf("text create: %d %s", rec.Code, rec.Body.String())
	}
	for _, ref := range vr.refsFor("") {
		if ref != "" {
			t.Fatalf("non-relay base got the buyer reference: %+v", vr.up.buyerRefs)
		}
	}
}

func TestVideoBuyerRefAbsentWithoutAccountID(t *testing.T) {
	vr := relayRig(t, "", testBuyerRefSecret)
	h := http.Header{}
	base := vr.srv.videoModelBase(vr.cfg.RouterBackend.VideoModels[0])
	vr.srv.setVideoBuyerRef(h, base, "")
	if h.Get(videoBuyerRefHeader) != "" {
		t.Fatal("empty account id got a reference")
	}
	vr.srv.setVideoBuyerRef(h, base, "acct_test_0001")
	if h.Get(videoBuyerRefHeader) != "674fbcd9732ac635cb75a96e0c33eef7bdfc3d422470d155eefcaa00ff9a49b5" {
		t.Fatalf("header = %q", h.Get(videoBuyerRefHeader))
	}
	// Through the create path: an empty account id sends no header.
	req := videoRequest{model: vr.cfg.RouterBackend.VideoModels[0], prompt: "x", seconds: 4, size: "720x1280"}
	if _, err := vr.srv.createUpstreamVideo(context.Background(), req, base); err != nil {
		t.Fatalf("create: %+v", err)
	}
	if refs := vr.refsFor("POST "); len(refs) != 1 || refs[0] != "" {
		t.Fatalf("refs = %q", refs)
	}
}

func TestVideoStartFrameFailsClosedWithoutSecret(t *testing.T) {
	for name, secret := range map[string]string{"missing": "", "short": strings.Repeat("s", config.MinVideoBuyerRefSecretBytes-1)} {
		t.Run(name, func(t *testing.T) {
			vr := relayRig(t, "", secret)
			rec := vr.createWithFrame(t, framePNG(t))
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "video_start_frame_unavailable") {
				t.Fatalf("start frame without a valid secret: %d %s", rec.Code, rec.Body.String())
			}
			if len(vr.up.creates) != 0 || len(vr.admits) != 0 {
				t.Fatalf("refused frame reached billing or upstream: admits %d creates %d", len(vr.admits), len(vr.up.creates))
			}
			if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
				t.Fatalf("frame memory held: %d bytes, %d frames", b, n)
			}
			// Text-to-video still works, without a header.
			if rec := vr.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
				t.Fatalf("text create: %d %s", rec.Code, rec.Body.String())
			}
			if refs := vr.refsFor("POST "); len(refs) != 1 || refs[0] != "" {
				t.Fatalf("refs = %q", refs)
			}
			// The upstream create refuses a frame too (defense in depth).
			m := vr.cfg.RouterBackend.VideoModels[0]
			ref := vr.srv.inputRefs.reserve("acct", vr.cfg.RouterBackend.VideoInputReferenceTotalBytes(), time.Now())
			defer vr.srv.inputRefs.release(ref)
			_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 4, size: "720x1280", ref: ref, accountID: "acct"}, vr.srv.videoModelBase(m))
			if err == nil || err.code != "video_start_frame_unavailable" {
				t.Fatalf("upstream create with frame = %+v", err)
			}
			if len(vr.up.creates) != 1 {
				t.Fatalf("creates = %d", len(vr.up.creates))
			}
		})
	}
}

func TestVideoStartFrameFailsClosedForUnlistedRelayRoute(t *testing.T) {
	// The base names a relay route but no relay base is listed.
	vr := inputRefRig(t, "", func(c *config.Config) {
		c.RouterBackend.VideoModels[0].BaseURL += "/_relay/video"
		c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
	})
	rec := vr.createWithFrame(t, framePNG(t))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "video_start_frame_unavailable") {
		t.Fatalf("start frame to an unlisted relay route: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.create(`{"model":"test/video-model","prompt":"x","seconds":4}`); rec.Code != http.StatusOK {
		t.Fatalf("text create: %d %s", rec.Code, rec.Body.String())
	}
	if refs := vr.refsFor("POST "); len(refs) != 1 || refs[0] != "" {
		t.Fatalf("refs = %q", refs)
	}
	if !vr.srv.videoStartFrameBlocked(vr.cfg.RouterBackend.VideoModels[0]) {
		t.Fatal("not blocked")
	}
}

func TestModelsHideInputReferenceWhenStartFramesBlocked(t *testing.T) {
	h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL}
	})
	body, _ := getModels(t, h, key)
	caps, _ := modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
	if caps["input_reference"] != false {
		t.Fatalf("input_reference advertised without a buyer reference secret: %v", caps["input_reference"])
	}
	h, key, _, _ = newMediaModelsHarness(t, func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL}
		c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
	})
	body, _ = getModels(t, h, key)
	caps, _ = modelsByID(body)["test/video-model"]["capabilities"].(map[string]any)
	if caps["input_reference"] != true {
		t.Fatalf("input_reference with a valid secret = %v", caps["input_reference"])
	}
}

func pngOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestVideoStartFramePixelCap(t *testing.T) {
	vr := inputRefRig(t, "", func(c *config.Config) { c.RouterBackend.VideoInputReferenceMaxDimension = 256 })
	if rec := vr.createWithFrame(t, pngOfSize(t, 256, 200)); rec.Code != http.StatusOK {
		t.Fatalf("frame at the cap: %d %s", rec.Code, rec.Body.String())
	}
	for _, sz := range [][2]int{{257, 10}, {10, 257}} {
		rec := vr.createWithFrame(t, pngOfSize(t, sz[0], sz[1]))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 256x256 pixels") {
			t.Fatalf("%dx%d frame: %d %s", sz[0], sz[1], rec.Code, rec.Body.String())
		}
	}
	if len(vr.up.creates) != 1 {
		t.Fatalf("creates = %d", len(vr.up.creates))
	}
	if b, n := vr.srv.inputRefs.stats(); n != 1 || b == 0 {
		t.Fatalf("store = %d bytes, %d frames (only the accepted frame stays)", b, n)
	}
}

func TestVideoStartFrameDefaultPixelCap(t *testing.T) {
	// A tiny PNG declaring a canvas past the default cap is refused from
	// its header alone.
	vr := inputRefRig(t, "")
	frame := pngOfSize(t, 1, 1)
	// Rewrite IHDR width to 4097 and fix its CRC.
	binary.BigEndian.PutUint32(frame[16:20], config.DefaultVideoInputReferenceMaxDimension+1)
	binary.BigEndian.PutUint32(frame[29:33], crc32.ChecksumIEEE(frame[12:29]))
	rec := vr.createWithFrame(t, frame)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 4096x4096 pixels") {
		t.Fatalf("oversized declared canvas: %d %s", rec.Code, rec.Body.String())
	}
}

func TestVideoStartFrameRefusedWithoutAccountID(t *testing.T) {
	vr := relayRig(t, "", testBuyerRefSecret)
	m := vr.cfg.RouterBackend.VideoModels[0]
	if !vr.srv.videoStartFrameRefused(m, "") || vr.srv.videoStartFrameRefused(m, "acct_test_0001") {
		t.Fatal("empty account id must refuse a relay start frame, a real one must not")
	}
	// The upstream create backstop refuses it too.
	ref := vr.srv.inputRefs.reserve("acct", vr.cfg.RouterBackend.VideoInputReferenceTotalBytes(), time.Now())
	defer vr.srv.inputRefs.release(ref)
	_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 4, size: "720x1280", ref: ref}, vr.srv.videoModelBase(m))
	if err == nil || err.code != "video_start_frame_unavailable" || len(vr.up.creates) != 0 {
		t.Fatalf("backstop = %+v, creates %d", err, len(vr.up.creates))
	}
	// A non-relay model is unaffected by an empty account id.
	plain := inputRefRig(t, "")
	if plain.srv.videoStartFrameRefused(plain.cfg.RouterBackend.VideoModels[0], "") {
		t.Fatal("non-relay model refused")
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestVideoBuyerRefStartupLogs(t *testing.T) {
	logs := captureLogs(t)
	vr := relayRig(t, "", testBuyerRefSecret)
	fp, _ := vr.cfg.RouterBackend.VideoBuyerRefFingerprint()
	out := logs.String()
	if !strings.Contains(out, "relay buyer reference active") || !strings.Contains(out, "relay_models=1") || !strings.Contains(out, "secret_fingerprint="+fp) {
		t.Fatalf("missing active line: %s", out)
	}
	if strings.Contains(out, testBuyerRefSecret) || strings.Contains(out, "start frames are refused") {
		t.Fatalf("bad log: %s", out)
	}

	logs.Reset()
	padded := testBuyerRefSecret + " "
	relayRig(t, "", padded)
	out = logs.String()
	if !strings.Contains(out, "secret is set but unusable") || !strings.Contains(out, "secret_bytes=44") || !strings.Contains(out, "start frames are refused: the buyer reference secret is missing or unusable") {
		t.Fatalf("missing warn or error: %s", out)
	}
	if strings.Contains(out, testBuyerRefSecret) || strings.Contains(out, "reference active") {
		t.Fatalf("bad log: %s", out)
	}

	// A model whose start frames are off (no https public base) is not
	// reported as refused.
	logs.Reset()
	relayRig(t, "", "", func(c *config.Config) { c.Public.BaseURL = "http://insecure.example.test" })
	if out := logs.String(); strings.Contains(out, "start frames are refused") || !strings.Contains(out, "start frames are disabled: public.base_url is not https") {
		t.Fatalf("reported a model whose start frames are off as refused: %s", out)
	}

	// A relay route that is not listed is reported as such, also with a
	// valid secret.
	logs.Reset()
	inputRefRig(t, "", func(c *config.Config) {
		c.RouterBackend.VideoModels[0].BaseURL += "/_relay/video"
		c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
	})
	if out := logs.String(); !strings.Contains(out, "is a relay route that is not listed in router_backend.video_relay_base_urls") || strings.Contains(out, "secret is missing") {
		t.Fatalf("unlisted route log: %s", out)
	}
}

// A start frame to a relay target with an empty account id is refused while
// parsing, before the admission/billing callback runs and before any frame
// memory is reserved, in both upstream create modes.
func TestVideoStartFrameEmptyAccountRefusedBeforeAdmission(t *testing.T) {
	for _, mode := range []string{config.InputReferenceModeFormURL, config.InputReferenceModeMetadataContent} {
		t.Run(mode, func(t *testing.T) {
			vr := relayRig(t, mode, testBuyerRefSecret)
			ct, body := multipartCreate(t, pngOfSize(t, 64, 64))
			req := httptest.NewRequest(http.MethodPost, "/v1/videos", body)
			req.Header.Set("Content-Type", ct)
			admitted := 0
			_, perr := vr.srv.parseVideoCreate(httptest.NewRecorder(), req, "", func(config.RouterBackendVideoModelConfig) *imageRequestError {
				admitted++
				return nil
			})
			if perr == nil || perr.status != http.StatusServiceUnavailable || perr.code != "video_start_frame_unavailable" {
				t.Fatalf("got %+v", perr)
			}
			vr.srv.inputRefs.mu.Lock()
			reserved, frames := vr.srv.inputRefs.reserved, len(vr.srv.inputRefs.perAcct)
			vr.srv.inputRefs.mu.Unlock()
			if admitted != 0 || reserved != 0 || frames != 0 || len(vr.up.creates) != 0 {
				t.Fatalf("admitted=%d reserved=%d frames=%d creates=%d", admitted, reserved, frames, len(vr.up.creates))
			}
		})
	}
}
