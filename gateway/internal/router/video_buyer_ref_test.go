package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"net/http"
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

func TestWebPDimensions(t *testing.T) {
	riff := func(chunk string, payload []byte) []byte {
		b := append([]byte("RIFF\x00\x00\x00\x00WEBP"+chunk+"\x00\x00\x00\x00"), payload...)
		for len(b) < 40 {
			b = append(b, 0)
		}
		return b
	}
	vp8 := riff("VP8 ", []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 0x00, 0x14, 0x00, 0x0a}) // 5120x2560
	vp8l := func(w, h int) []byte {
		bits := uint32(w-1) | uint32(h-1)<<14
		return riff("VP8L", []byte{0x2f, byte(bits), byte(bits >> 8), byte(bits >> 16), byte(bits >> 24)})
	}
	vp8x := riff("VP8X", []byte{0, 0, 0, 0, 0xff, 0x1f, 0x00, 0x0f, 0x00, 0x00}) // 8192x16
	for name, c := range map[string]struct {
		b    []byte
		w, h int
	}{
		"vp8":  {vp8, 5120, 2560},
		"vp8l": {vp8l(300, 4000), 300, 4000},
		"vp8x": {vp8x, 8192, 16},
	} {
		w, h, ok := webpDimensions(c.b)
		if !ok || w != c.w || h != c.h {
			t.Errorf("%s: %dx%d ok=%v, want %dx%d", name, w, h, ok, c.w, c.h)
		}
		ct, sw, sh, ok := sniffImageChunks([][]byte{c.b})
		if !ok || ct != "image/webp" || sw != c.w || sh != c.h {
			t.Errorf("%s sniff: %q %dx%d %v", name, ct, sw, sh, ok)
		}
	}
	badStart := append([]byte(nil), vp8...)
	badStart[23] = 0
	if _, _, ok := webpDimensions(badStart); ok {
		t.Fatal("VP8 without start code accepted")
	}
	if _, _, ok := webpDimensions([]byte("RIFF\x00\x00\x00\x00WEBPVP8 ")); ok {
		t.Fatal("truncated header accepted")
	}
}
