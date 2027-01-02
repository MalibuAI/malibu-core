package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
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

// testClipMP4 is a minimal MP4 of ms milliseconds: ftyp, moov (mvhd at
// 1000 ticks per second and one track with one sample of ms ticks in one
// chunk), then mdat; pad grows the mdat.
func testClipMP4(ms uint32, pad int) []byte { return testClipMP4Samples(ms, ms, pad) }

// testClipMP4Samples states ms in its headers over samples lasting
// sampleMs.
func testClipMP4Samples(ms, sampleMs uint32, pad int) []byte {
	return testClipMP4Track(ms, sampleMs, pad, "vide", clipBox("avc1", make([]byte, 78)))
}

func clipFull(typ string, body ...[]byte) []byte {
	return clipBox(typ, append([][]byte{{0, 0, 0, 0}}, body...)...)
}

// testClipMP4Track is testClipMP4Samples with the given handler and
// sample entry, and extra trak children (an edts, a udta) before mdia.
func testClipMP4Track(ms, sampleMs uint32, pad int, handler string, entry []byte, trakExtra ...[]byte) []byte {
	return testClipMP4Traks(ms, pad, testClipTrak(ms, sampleMs, handler, entry, trakExtra...))
}

// testClipMP4Traks is a clip of ms milliseconds holding the given traks.
func testClipMP4Traks(ms uint32, pad int, traks ...[]byte) []byte {
	mvhd := clipFull("mvhd", clipU32(0), clipU32(0), clipU32(1000), clipU32(ms), make([]byte, 80))
	return bytes.Join([][]byte{
		clipBox("ftyp", []byte("isom"), clipU32(0x200), []byte("isommp41")),
		clipBox("moov", append([][]byte{mvhd}, traks...)...),
		clipBox("mdat", make([]byte, 64+pad)),
	}, nil)
}

// testClipTrak is one trak with the given handler and sample entry.
func testClipTrak(ms, sampleMs uint32, handler string, entry []byte, trakExtra ...[]byte) []byte {
	full := clipFull
	tkhd := full("tkhd", clipU32(0), clipU32(0), clipU32(1), clipU32(0), clipU32(ms), make([]byte, 60))
	mdhd := full("mdhd", clipU32(0), clipU32(0), clipU32(1000), clipU32(ms), make([]byte, 4))
	stbl := clipBox("stbl", full("stsd", clipU32(1), entry), full("stts", clipU32(1), clipU32(1), clipU32(sampleMs)), full("stsz", clipU32(0), clipU32(1)),
		full("stsc", clipU32(1), clipU32(1), clipU32(1), clipU32(1)), full("stco", clipU32(1), clipU32(0)))
	return clipBox("trak", append(append([][]byte{tkhd}, trakExtra...), clipBox("mdia", mdhd, full("hdlr", clipU32(0), []byte(handler), make([]byte, 13)), clipBox("minf", stbl)))...)
}

// testClipWebM is a minimal WebM of ms milliseconds with one Cluster.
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
	cluster := el([]byte{0x1F, 0x43, 0xB6, 0x75}, el([]byte{0xE7}, []byte{0}), el([]byte{0xA3}, []byte{0x81, 0, 0, 0x80}, make([]byte, 16)))
	// Tracks: track 1, video.
	tracks := el([]byte{0x16, 0x54, 0xAE, 0x6B}, el([]byte{0xAE}, el([]byte{0xD7}, []byte{1}), el([]byte{0x83}, []byte{1})))
	return append(head, el([]byte{0x18, 0x53, 0x80, 0x67}, info, tracks, cluster)...)
}

// ---- rig ----------------------------------------------------------------------

var clipTestSeconds = []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

// clipRig is a video rig whose relay model takes input clips.
func clipRig(t *testing.T, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	return newVideoRig(t, append([]func(*config.Config){func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase + "/"
		c.RouterBackend.VideoMaxActivePerAccount = 4
		// A video-to-video model must sit behind a relay.
		c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL + "/"}
		c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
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

// A WebM clip, valid or an ffmpeg export, is refused before billing with
// a message that says what to send instead.
func TestVideoInputClipWebMRefused(t *testing.T) {
	real, err := os.ReadFile("../videoprobe/testdata/base.webm")
	if err != nil {
		t.Fatal(err)
	}
	for name, clip := range map[string][]byte{"built": testClipWebM(9000), "ffmpeg": real} {
		vr := clipRig(t)
		rec := vr.createWithClip(t, clip)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video must be an MP4 or MOV file; re-export WebM as MP4") {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("%s: admits %d creates %d", name, len(vr.admits), len(vr.up.creates))
		}
		assertInputClipsEmpty(t, vr, "after the WebM")
		vr.passClipCooldown(t, "acct-img", inputClipRefusedCooldown)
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
	// The refused clip cools the account down for the minimum.
	vr.passClipCooldown(t, "acct-img", inputClipRefusedCooldown)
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
	vr.passClipCooldown(t, "acct-img", inputClipRefusedCooldown)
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
	// Every refusal of a reserved clip cools the account down;
	// cooldown 0 means nothing was reserved.
	refused := func(t *testing.T, vr *videoRig, rec *httptest.ResponseRecorder, status int, want string, cooldown time.Duration) {
		t.Helper()
		if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("got %d %s; want %d %q", rec.Code, rec.Body.String(), status, want)
		}
		if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
			t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
		}
		assertInputClipsEmpty(t, vr, "after the refusal")
		if cooldown == 0 {
			vr.assertNoClipCooldown(t, "acct-img")
		} else {
			vr.passClipCooldown(t, "acct-img", cooldown)
		}
	}
	const cool = inputClipRefusedCooldown
	t.Run("not a video", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, framePNG(t)), http.StatusBadRequest, "input_video must be an MP4 or MOV file\"", cool)
	})
	t.Run("malformed container", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4(5000, 0)
		refused(t, vr, vr.createWithClip(t, append(clip, 'x')), http.StatusBadRequest, "input_video is not a valid MP4 or MOV file", cool)
	})
	t.Run("no duration", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, testClipMP4(0, 0)), http.StatusBadRequest, "input_video must state its duration", cool)
	})
	t.Run("fragmented", func(t *testing.T) {
		vr := clipRig(t)
		clip := append(testClipMP4(2000, 0), clipBox("moof", clipBox("mfhd", make([]byte, 8)))...)
		clip = append(clip, clipBox("mdat", make([]byte, 64))...)
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "fragmented MP4 is not supported; re-export input_video as a standard MP4", cool)
	})
	t.Run("media longer than stated", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, testClipMP4Samples(2000, 15000, 0)), http.StatusBadRequest, "input_video's media runs longer than the duration it states", cool)
	})
	t.Run("edit list replays", func(t *testing.T) {
		vr := clipRig(t)
		clip, err := os.ReadFile("../videoprobe/testdata/elst22.mp4")
		if err != nil {
			t.Fatal(err)
		}
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video has an edit list the gateway cannot measure", cool)
	})
	t.Run("track outside moov", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4(5000, 0)
		clip = append(clip, clipBox("trak", clipBox("tkhd", make([]byte, 84)))...)
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video has MP4 boxes outside the standard layout", cool)
	})
	t.Run("hidden lead-in", func(t *testing.T) {
		vr := clipRig(t)
		// A 2 s edit starting 13 s into 15 s of media.
		edts := clipBox("edts", clipFull("elst", clipU32(1), clipU32(2000), clipU32(13000), clipU32(1<<16)))
		clip := testClipMP4Track(2000, 15000, 0, "vide", clipBox("avc1", make([]byte, 78)), edts)
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video hides more than 10 s of media before its edit", cool)
	})
	t.Run("audio track", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4Traks(2000, 0, testClipTrak(2000, 2000, "vide", clipBox("avc1", make([]byte, 78))),
			testClipTrak(2000, 2000, "soun", clipBox("mp4a", make([]byte, 28))))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video must not contain an audio track; remove the audio (e.g. ffmpeg -i in.mp4 -an -c:v copy out.mp4, or out.mov for ProRes) and upload again", cool)
	})
	t.Run("timecode only", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4Track(2000, 2000, 0, "tmcd", clipBox("tmcd", make([]byte, 26)))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video has no video track; upload an MP4 or MOV with a video track", cool)
	})
	t.Run("audio only", func(t *testing.T) {
		vr := clipRig(t)
		// Only a sound track: the clip has no video, which is what the
		// buyer is told.
		clip := testClipMP4Track(2000, 2000, 0, "soun", clipBox("mp4a", make([]byte, 28)))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video has no video track; upload an MP4 or MOV with a video track", cool)
	})
	t.Run("subtitle track", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4Traks(2000, 0, testClipTrak(2000, 2000, "vide", clipBox("avc1", make([]byte, 78))),
			testClipTrak(2000, 2000, "subt", clipBox("tx3g", make([]byte, 30))))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video must contain only video; remove subtitle, text and data tracks", cool)
	})
	t.Run("unknown video format", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4Track(2000, 2000, 0, "vide", clipBox("xyz1", make([]byte, 78)))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video uses a video format the gateway does not accept", cool)
	})
	t.Run("box name in metadata", func(t *testing.T) {
		vr := clipRig(t)
		clip := testClipMP4Track(2000, 2000, 0, "vide", clipBox("avc1", make([]byte, 78)), clipBox("udta", clipBox("name", []byte("traffic"))))
		refused(t, vr, vr.createWithClip(t, clip), http.StatusBadRequest, "input_video's metadata (a title, tag or track name) contains an MP4 box name", cool)
	})
	t.Run("empty", func(t *testing.T) {
		vr := clipRig(t)
		refused(t, vr, vr.createWithClip(t, []byte{}), http.StatusBadRequest, "input_video must not be empty", cool)
	})
	t.Run("oversized", func(t *testing.T) {
		vr := clipRig(t, func(c *config.Config) { c.RouterBackend.VideoInputMaxBytes = config.MinVideoInputBytes })
		refused(t, vr, vr.createWithClip(t, testClipMP4(5000, config.MinVideoInputBytes)), http.StatusRequestEntityTooLarge, "input_video must be at most 1 MB", cool)
	})
	t.Run("clip before the model", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("input_video", "c.mp4")
		_, _ = fw.Write(testClipMP4(5000, 0))
		_ = mw.WriteField("model", "test/video-model")
		_ = mw.Close()
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "send the model field before input_video", 0)
	})
	t.Run("bad prompt after the clip", func(t *testing.T) {
		vr := clipRig(t)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", "test/video-model")
		fw, _ := mw.CreateFormFile("input_video", "c.mp4")
		_, _ = fw.Write(testClipMP4(5000, 0))
		_ = mw.Close()
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "prompt is required", cool)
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
		refused(t, vr, vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body), http.StatusBadRequest, "input_video must be sent once", cool)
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
		vr.passClipCooldown(t, "acct-img", inputClipSlowCooldown)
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
		vr.passClipCooldown(t, "acct-img", cool)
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
		// The upstream's failure is not the buyer's: no cooldown.
		vr.assertNoClipCooldown(t, "acct-img")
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
	// A clip and a frame never travel together: to the clip model the
	// frame is refused, to a frame model the clip is, in either order.
	frames := func(c *config.Config) {
		fm := c.RouterBackend.VideoModels[0]
		fm.ID, fm.Aliases, fm.VideoInput, fm.InputReference = "test/frame-video", nil, false, true
		fm.Seconds = []int{4}
		c.RouterBackend.VideoModels = append(c.RouterBackend.VideoModels, fm)
	}
	for _, model := range []string{"test/video-model", "test/frame-video"} {
		for _, order := range [][]string{{"input_reference", "input_video"}, {"input_video", "input_reference"}} {
			vr := clipRig(t, frames)
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			_ = mw.WriteField("model", model)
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
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not supported for this model") {
				t.Fatalf("%s %v: %d %s", model, order, rec.Code, rec.Body.String())
			}
			if len(vr.admits) != 0 {
				t.Fatalf("%s %v: admits %d", model, order, len(vr.admits))
			}
			assertInputClipsEmpty(t, vr, "after the combined create")
			assertInputRefsEmpty(t, vr, "after the combined create")
		}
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
	lim := vr.srv.inputClipLimits(-1)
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
	h := vr.srv.inputClips.reserveWith("acct", int64(config.DefaultVideoInputTotalBytes), time.Now(), vr.srv.inputClipLimits(-1))
	defer vr.srv.inputClips.release(h)
	_, err := vr.srv.createUpstreamVideo(context.Background(), videoRequest{model: m, prompt: "x", seconds: 5, size: "720x1280", clip: h, accountID: "acct"}, vr.srv.videoModelBase(m))
	if err == nil || err.code != "video_input_unavailable" || len(vr.up.creates) != 0 {
		t.Fatalf("upstream create with a clip = %+v, creates %d", err, len(vr.up.creates))
	}
}

// The upstream create never sends a clip to a model without video_input,
// or together with a frame.
func TestVideoInputClipUpstreamCreateFailsClosed(t *testing.T) {
	vr := clipRig(t)
	m := vr.cfg.RouterBackend.VideoModels[0]
	m.InputReference = true // never a valid config; defense in depth
	h := vr.srv.inputClips.reserveWith("acct", int64(config.DefaultVideoInputTotalBytes), time.Now(), vr.srv.inputClipLimits(-1))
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
			c.RouterBackend.VideoRelayBaseURLs = []string{c.RouterBackend.VideoModels[0].BaseURL}
			c.RouterBackend.VideoBuyerRefSecret = testBuyerRefSecret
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
	if on["video_input"] != true || string(raw) != `{"formats":["mp4","mov"],"max_bytes":20971520,"max_seconds":15,"min_seconds":2}` {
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
	// A relay without the buyer reference secret: clips are refused.
	blocked := caps(func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase
		c.RouterBackend.VideoModels[0].VideoInput = true
		c.RouterBackend.VideoBuyerRefSecret = ""
	})
	if blocked["video_input"] != false {
		t.Fatalf("blocked by the relay guardrails: video_input = %v", blocked["video_input"])
	}
}

func TestVideoInputConfigNeedsContiguousSeconds(t *testing.T) {
	rb := config.RouterBackendConfig{VideoRelayBaseURLs: []string{"https://video.example/_relay/video"}, VideoModels: []config.RouterBackendVideoModelConfig{{
		ID: "edit-vid", UpstreamID: "up", BaseURL: "https://video.example/_relay/video", APIKey: "k", Sizes: []string{"720p"},
		Seconds: []int{2, 3, 5}, VideoInput: true,
	}}}
	if err := config.ValidateRouterBackendVideoModels(rb); err == nil || !strings.Contains(err.Error(), "video_input needs seconds to list every whole second from 2 to 5") {
		t.Fatalf("gapped seconds: %v", err)
	}
	rb.VideoModels[0].Seconds = []int{4, 2, 3}
	if err := config.ValidateRouterBackendVideoModels(rb); err != nil {
		t.Fatalf("contiguous seconds: %v", err)
	}
	// Only through a relay, which measures the clip again.
	direct := rb
	direct.VideoRelayBaseURLs = nil
	if err := config.ValidateRouterBackendVideoModels(direct); err == nil || !strings.Contains(err.Error(), "video_input needs the model's base_url listed") {
		t.Fatalf("non-relay video_input: %v", err)
	}
	// Never with frames.
	for _, mut := range []func(*config.RouterBackendVideoModelConfig){
		func(m *config.RouterBackendVideoModelConfig) { m.InputReference = true },
		func(m *config.RouterBackendVideoModelConfig) { m.InputReference, m.EndReference = true, true },
	} {
		both := rb
		both.VideoModels = append([]config.RouterBackendVideoModelConfig{}, rb.VideoModels...)
		mut(&both.VideoModels[0])
		if err := config.ValidateRouterBackendVideoModels(both); err == nil || !strings.Contains(err.Error(), "video_input cannot be combined") {
			t.Fatalf("video_input with frames: %v", err)
		}
	}
	for _, bad := range []config.RouterBackendConfig{
		{VideoInputMaxBytes: config.MinVideoInputBytes - 1},
		{VideoInputMaxBytes: config.MaxVideoInputBytes + 1},
		{VideoInputMaxTotalBytes: config.MaxVideoInputTotalBytes + 1},
		{VideoInputMaxBytes: 40 << 20, VideoInputMaxTotalBytes: 30 << 20},
		// A clip being read needs its cap plus one chunk.
		{VideoInputMaxBytes: 40 << 20, VideoInputMaxTotalBytes: 40 << 20},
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
	withFrames := []GatewayPolicyVideoRelayRoute{{
		ID: "edit-vid", UpstreamID: "ev", RelayPath: "/_relay/video", Sizes: []string{"720x1280"}, Seconds: []int{2, 3}, VideoInput: true, InputReference: true,
	}}
	if err := validateGatewayPolicyVideoRelayRoutes(withFrames, nil, nil); err == nil || !strings.Contains(err.Error(), "video_input cannot be combined") {
		t.Fatalf("video_input with input_reference: %v", err)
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

// A video-to-video model edits a clip: a create without one is refused
// before billing.
func TestVideoInputClipRequiredForModel(t *testing.T) {
	vr := clipRig(t)
	rec := vr.createWithClip(t, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video is required for this model") {
		t.Fatalf("multipart without a clip: %d %s", rec.Code, rec.Body.String())
	}
	rec = vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video is required for this model") {
		t.Fatalf("JSON create: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
	}
}

// The upstream quotes and then submits a clip, each fetching it, which can
// take longer than a text create may: a clip create waits up to
// videoClipCreateTimeout, on a transport that waits as long for headers.
func TestVideoInputClipCreateTimeout(t *testing.T) {
	if videoClipCreateTimeout < 60*time.Second || videoClipCreateTimeout >= videoCreateGrace {
		t.Fatalf("clip create timeout %v must be at least 60 s and under the %v create grace", videoClipCreateTimeout, videoCreateGrace)
	}
	if tr, ok := videoCreateClient(true).Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout < videoClipCreateTimeout {
		t.Fatalf("clip create transport = %#v", videoCreateClient(true).Transport)
	}
	if tr, ok := videoCreateClient(false).Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != videoUpstreamCreateTimeout {
		t.Fatalf("text create transport = %#v", videoCreateClient(false).Transport)
	}
	// Scaled down: an upstream that answers after the text bound but
	// within the clip bound (40 s of a 75 s bound in production).
	text, clip := videoUpstreamCreateTimeout, videoClipCreateTimeout
	videoUpstreamCreateTimeout, videoClipCreateTimeout = 150*time.Millisecond, 3*time.Second
	t.Cleanup(func() { videoUpstreamCreateTimeout, videoClipCreateTimeout = text, clip })
	slow := func() { time.Sleep(400 * time.Millisecond) }

	vr := clipRig(t)
	vr.up.onCreate = slow
	rec := vr.createWithClip(t, testClipMP4(5000, 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("slow clip create: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 || vr.admits[0].Units != 5 || len(vr.closes) != 0 {
		t.Fatalf("admits %+v closes %+v (the job must stay billed, not refunded)", vr.admits, vr.closes)
	}
	if _, n := vr.srv.inputClips.stats(); n != 1 {
		t.Fatalf("clips held = %d, want 1 (the queued job may still fetch it)", n)
	}
	// The same upstream delay fails a text create.
	tv := newVideoRig(t)
	tv.up.onCreate = slow
	if rec := tv.create(`{"model":"test/video-model","prompt":"x"}`); rec.Code == http.StatusOK {
		t.Fatal("a slow text create succeeded past the text bound")
	}
	if len(tv.closes) != 1 || tv.closes[0].Outcome != "failed" {
		t.Fatalf("text closes = %+v", tv.closes)
	}
}

// pipeCreate starts a multipart create whose clip part is streamed through
// a pipe; it returns the pipe writer and a channel with the response.
func (vr *videoRig) pipeCreate(t *testing.T, declared int64) (*io.PipeWriter, string, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(io.Discard)
	boundary := mw.Boundary()
	req := httptest.NewRequest(http.MethodPost, "/v1/videos", pr)
	req.ContentLength = declared
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	req.Header.Set("Authorization", "Bearer "+vr.key)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		vr.srv.Handler().ServeHTTP(rec, req)
		_ = pr.Close()
		done <- rec
	}()
	head := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ntest/video-model\r\n" +
		"--" + boundary + "\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nx\r\n" +
		"--" + boundary + "\r\nContent-Disposition: form-data; name=\"input_video\"; filename=\"c.mp4\"\r\nContent-Type: video/mp4\r\n\r\n"
	return pw, head, done
}

func waitClips(t *testing.T, vr *videoRig, n int) int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, got := vr.srv.inputClips.stats()
		if got == n {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatalf("clips = %d, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The clip's memory is reserved before its bytes are read: the whole cap
// when the body length is unknown, the declared body when it is smaller;
// once stored, it holds only its chunks.
func TestVideoInputClipReservedBeforeRead(t *testing.T) {
	clip := testClipMP4(5000, 3<<20)
	for _, tc := range []struct {
		name     string
		declared int64
		want     int64
	}{
		{"unknown length", -1, inputClipReserve(config.MaxVideoInputBytes)},
		{"declared length", int64(len(clip)) + 4096, inputClipReserve(int64(len(clip)) + 4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vr := clipRig(t)
			pw, head, done := vr.pipeCreate(t, tc.declared)
			tail := "\r\n--" + mwBoundary(head) + "--\r\n"
			body := append(append([]byte(head), clip...), tail...)
			if tc.declared >= 0 {
				body = append(body, make([]byte, tc.declared-int64(len(body)))...)
			}
			go func() { _, _ = pw.Write(body[:len(head)+1<<20]) }()
			if got := waitClips(t, vr, 1); got != tc.want {
				t.Fatalf("mid-read: %d bytes reserved, want %d", got, tc.want)
			}
			if tc.declared >= 0 && tc.want >= inputClipReserve(config.MaxVideoInputBytes) {
				t.Fatal("the declared length did not shrink the reservation")
			}
			go func() { _, _ = pw.Write(body[len(head)+1<<20:]); _ = pw.Close() }()
			rec := <-done
			if rec.Code != http.StatusOK {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
			held, n := vr.srv.inputClips.stats()
			if n != 1 || held != (int64(len(clip))+inputRefChunk-1)/inputRefChunk*inputRefChunk {
				t.Fatalf("held %d bytes in %d clips after store, want the %d-byte clip's chunks", held, n, len(clip))
			}
		})
	}
}

func mwBoundary(head string) string {
	return strings.TrimPrefix(strings.SplitN(head, "\r\n", 2)[0], "--")
}

// A stalled clip upload loses its reservation after one progress window,
// and its account may not reserve another clip for a while; other
// accounts get the slot.
func TestVideoInputClipSlowUploadAborted(t *testing.T) {
	old := inputClipProgressWindow
	inputClipProgressWindow = 300 * time.Millisecond
	t.Cleanup(func() { inputClipProgressWindow = old })
	// One clip reservation fills the store.
	vr := clipRig(t, func(c *config.Config) {
		c.RouterBackend.VideoInputMaxBytes = config.MinVideoInputBytes
		c.RouterBackend.VideoInputMaxTotalBytes = config.MinVideoInputBytes + config.VideoInputReadChunk
	})
	ts := httptest.NewServer(vr.srv.Handler())
	t.Cleanup(ts.Close)
	otherKey := createAccountAndKey(t, vr.store, vr.cfg, "acct-other")

	pr, pw := io.Pipe()
	var mwBuf bytes.Buffer
	mw := multipart.NewWriter(&mwBuf)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	_, _ = mw.CreateFormFile("input_video", "c.mp4")
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/videos", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+vr.key)
	status := make(chan int, 1)
	start := time.Now()
	go func() {
		resp, err := ts.Client().Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	// Headers and a few clip bytes, then nothing.
	go func() { _, _ = pw.Write(append(mwBuf.Bytes(), testClipMP4(5000, 0)[:64]...)) }()
	waitClips(t, vr, 1)
	if rec := vr.createWithClipKey(t, otherKey, testClipMP4(5000, 0)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("other account while the slot is reserved: %d %s", rec.Code, rec.Body.String())
	}
	waitClips(t, vr, 0)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("a stalled upload held its reservation for %v", d)
	}
	_ = pw.CloseWithError(io.ErrClosedPipe)
	if c := <-status; c != 0 && c != http.StatusRequestTimeout {
		t.Fatalf("stalled upload answered %d", c)
	}
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %d", len(vr.admits))
	}
	// The slow account is cooling down; another account gets the slot.
	if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("slow account right after: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.createWithClipKey(t, otherKey, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("other account after the abort: %d %s", rec.Code, rec.Body.String())
	}
	// The cooldown ends.
	vr.up.set("vup_b", map[string]any{"status": "failed"})
	vr.poll()
	assertInputClipsEmpty(t, vr, "after the other account's job")
	vr.advance(inputClipSlowCooldown)
	if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("slow account after the cooldown: %d %s", rec.Code, rec.Body.String())
	}
}

func (vr *videoRig) assertNoClipCooldown(t *testing.T, account string) {
	t.Helper()
	if until, ok := vr.srv.inputClips.cooledUntil(account, vr.srv.now().UTC()); ok {
		t.Fatalf("cooling down until %v", until)
	}
}

// passClipCooldown asserts account is cooling down for want (to the
// millisecond: the fake clock does not move during a request), that a
// clip upload is refused meanwhile without reserving, then moves the
// clock past it.
func (vr *videoRig) passClipCooldown(t *testing.T, account string, want time.Duration) {
	t.Helper()
	now := vr.srv.now().UTC()
	until, ok := vr.srv.inputClips.cooledUntil(account, now)
	if !ok || until.Sub(now) != want {
		t.Fatalf("cooldown = %v (running %v), want %v", until.Sub(now), ok, want)
	}
	if h := vr.srv.inputClips.reserveWith(account, 1<<40, now, vr.srv.inputClipLimits(1)); h != nil {
		t.Fatal("reserved while cooling down")
	}
	vr.advance(want)
	if _, ok := vr.srv.inputClips.cooledUntil(account, vr.srv.now().UTC()); ok {
		t.Fatal("cooldown outlived its time")
	}
}

func (vr *videoRig) createWithClipKey(t *testing.T, key string, clip []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	fw, _ := mw.CreateFormFile("input_video", "c.mp4")
	_, _ = fw.Write(clip)
	_ = mw.Close()
	return vr.do(http.MethodPost, "/v1/videos", key, mw.FormDataContentType(), &body)
}

// A clip is served with time for its size; a frame keeps the frame bound.
func TestInputRefServeTimeout(t *testing.T) {
	if got := inputRefServeTimeout(10<<20, false); got != inputRefWriteTimeout {
		t.Fatalf("frame = %v", got)
	}
	if got := inputRefServeTimeout(50<<20, true); got < inputRefWriteTimeout+50*time.Second {
		t.Fatalf("50 MiB clip = %v", got)
	}
}

// slowClipUpload starts a clip create against ts from key whose body is
// written by feed (multipart head first), and returns its status (0 if
// the connection was dropped) once feed and the response are done.
func slowClipUpload(t *testing.T, ts *httptest.Server, key string, feed func(w *io.PipeWriter, head []byte)) <-chan int {
	return slowClipUploadLen(t, ts, key, nil, feed)
}

// slowClipUploadLen is slowClipUpload with a declared Content-Length:
// size(head) returns it (nil sends the body chunked).
func slowClipUploadLen(t *testing.T, ts *httptest.Server, key string, size func(head []byte) int64, feed func(w *io.PipeWriter, head []byte)) <-chan int {
	t.Helper()
	pr, pw := io.Pipe()
	var mwBuf bytes.Buffer
	mw := multipart.NewWriter(&mwBuf)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	_, _ = mw.CreateFormFile("input_video", "c.mp4")
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/videos", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+key)
	if size != nil {
		req.ContentLength = size(mwBuf.Bytes())
	}
	status := make(chan int, 1)
	go func() {
		resp, err := ts.Client().Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	go feed(pw, mwBuf.Bytes())
	return status
}

// An upload that keeps above the progress floor and then aborts cools
// its account down as long as a stalled one; another account gets the
// slot once it is gone.
func TestVideoInputClipTrickleThenAbort(t *testing.T) {
	old := inputClipProgressWindow
	inputClipProgressWindow = 300 * time.Millisecond
	t.Cleanup(func() { inputClipProgressWindow = old })
	vr := clipRig(t, func(c *config.Config) {
		c.RouterBackend.VideoInputMaxBytes = 4 << 20
		c.RouterBackend.VideoInputMaxTotalBytes = 4<<20 + config.VideoInputReadChunk
	})
	ts := httptest.NewServer(vr.srv.Handler())
	t.Cleanup(ts.Close)
	otherKey := createAccountAndKey(t, vr.store, vr.cfg, "acct-other")
	abort := make(chan struct{})
	status := slowClipUpload(t, ts, vr.key, func(w *io.PipeWriter, head []byte) {
		_, _ = w.Write(append(head, testClipMP4(5000, 0)[:64]...))
		// Progress on time for three windows, then the client gives up.
		for i := 0; i < 6; i++ {
			time.Sleep(inputClipProgressWindow / 2)
			if _, err := w.Write(make([]byte, inputClipProgressBytes)); err != nil {
				break
			}
		}
		<-abort
		_ = w.CloseWithError(io.ErrUnexpectedEOF)
	})
	waitClips(t, vr, 1)
	time.Sleep(3 * inputClipProgressWindow)
	if rec := vr.createWithClipKey(t, otherKey, testClipMP4(5000, 0)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("other account while the trickle holds the slot: %d %s", rec.Code, rec.Body.String())
	}
	if _, n := vr.srv.inputClips.stats(); n != 1 {
		t.Fatalf("the trickle lost its slot early: %d clips", n)
	}
	close(abort)
	if c := <-status; c != 0 && c != http.StatusBadRequest {
		t.Fatalf("aborted upload answered %d", c)
	}
	waitClips(t, vr, 0)
	// The aborting account is cooled down for the full time, and told so.
	rec := vr.createWithClip(t, testClipMP4(5000, 0))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "paused after a recent input_video request was refused or its upload broke off; retry in 601 s") {
		t.Fatalf("aborting account right after: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.createWithClipKey(t, otherKey, testClipMP4(5000, 0)); rec.Code != http.StatusOK {
		t.Fatalf("other account after the abort: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 1 || vr.admits[0].AccountID != "acct-other" {
		t.Fatalf("admits = %+v", vr.admits)
	}
	vr.passClipCooldown(t, "acct-img", inputClipSlowCooldown)
}

// A complete upload that takes longer than its rate floor allows is
// refused and cools its account down, though it never stalled.
func TestVideoInputClipSlowCompleteUploadRefused(t *testing.T) {
	oldMin, oldRate, oldSlack := inputClipMinReadTime, inputClipMinRate, inputClipReadSlack
	inputClipMinReadTime, inputClipMinRate, inputClipReadSlack = 400*time.Millisecond, 1<<40, 0
	t.Cleanup(func() { inputClipMinReadTime, inputClipMinRate, inputClipReadSlack = oldMin, oldRate, oldSlack })
	vr := clipRig(t, func(c *config.Config) {
		c.RouterBackend.VideoInputMaxBytes = config.MinVideoInputBytes
		c.RouterBackend.VideoInputMaxTotalBytes = config.MinVideoInputBytes + config.VideoInputReadChunk
	})
	ts := httptest.NewServer(vr.srv.Handler())
	t.Cleanup(ts.Close)
	otherKey := createAccountAndKey(t, vr.store, vr.cfg, "acct-other")
	clip := testClipMP4(5000, 0)
	var tail bytes.Buffer
	mw := multipart.NewWriter(&tail)
	start := time.Now()
	status := slowClipUpload(t, ts, vr.key, func(w *io.PipeWriter, head []byte) {
		_ = mw.SetBoundary(mwBoundary(string(head)))
		_ = mw.Close()
		_, _ = w.Write(head)
		// The whole clip, in ten pieces over a second: never stalled
		// for a progress window, but over the 400 ms floor.
		step := len(clip)/10 + 1
		for off := 0; off < len(clip); off += step {
			time.Sleep(100 * time.Millisecond)
			if _, err := w.Write(clip[off:min(off+step, len(clip))]); err != nil {
				break
			}
		}
		// Close writes the closing boundary, CRLF first.
		_, _ = w.Write(tail.Bytes())
		_ = w.Close()
	})
	if c := <-status; c != http.StatusRequestTimeout {
		t.Fatalf("slow complete upload answered %d", c)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the slow upload took %v", d)
	}
	waitClips(t, vr, 0)
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	if rec := vr.createWithClipKey(t, otherKey, clip); rec.Code != http.StatusOK {
		t.Fatalf("other account: %d %s", rec.Code, rec.Body.String())
	}
	vr.passClipCooldown(t, "acct-img", inputClipSlowCooldown)
}

// A declared body gets the floor for its own size, not the clip cap's:
// at 1 MiB/s with 300 ms slack, a few-KiB clip declared as such must
// arrive within about 300 ms (the cap would allow about 1.4 s).
func TestVideoInputClipDeclaredSizeFloor(t *testing.T) {
	oldMin, oldRate, oldSlack := inputClipMinReadTime, inputClipMinRate, inputClipReadSlack
	inputClipMinReadTime, inputClipMinRate, inputClipReadSlack = 0, 1<<20, 300*time.Millisecond
	t.Cleanup(func() { inputClipMinReadTime, inputClipMinRate, inputClipReadSlack = oldMin, oldRate, oldSlack })
	vr := clipRig(t, func(c *config.Config) {
		c.RouterBackend.VideoInputMaxBytes = config.MinVideoInputBytes
		c.RouterBackend.VideoInputMaxTotalBytes = config.MinVideoInputBytes + config.VideoInputReadChunk
	})
	ts := httptest.NewServer(vr.srv.Handler())
	t.Cleanup(ts.Close)
	clip := testClipMP4(5000, 0)
	var tail bytes.Buffer
	mw := multipart.NewWriter(&tail)
	trailer := func(head []byte) []byte {
		tail.Reset()
		_ = mw.SetBoundary(mwBoundary(string(head)))
		_ = mw.Close()
		return append([]byte{}, tail.Bytes()...) // Close begins with CRLF
	}
	status := slowClipUploadLen(t, ts, vr.key, func(head []byte) int64 {
		return int64(len(head) + len(clip) + len(trailer(head)))
	}, func(w *io.PipeWriter, head []byte) {
		end := trailer(head)
		_, _ = w.Write(head)
		step := len(clip)/8 + 1
		for off := 0; off < len(clip); off += step {
			time.Sleep(100 * time.Millisecond)
			if _, err := w.Write(clip[off:min(off+step, len(clip))]); err != nil {
				break
			}
		}
		_, _ = w.Write(end)
		_ = w.Close()
	})
	if c := <-status; c != http.StatusRequestTimeout {
		t.Fatalf("slow declared upload answered %d", c)
	}
	waitClips(t, vr, 0)
	if len(vr.admits) != 0 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	vr.passClipCooldown(t, "acct-img", inputClipSlowCooldown)
}

// The rate floor scales with the declared body; a refusal's cooldown
// with the time the reservation was held.
func TestInputClipBudgets(t *testing.T) {
	for size, want := range map[int64]time.Duration{
		1 << 20:  30 * time.Second, // the 20 s minimum + slack
		50 << 20: 60 * time.Second, // 50 s at 1 MiB/s + slack
	} {
		if got := inputClipReadBudget(size); got != want {
			t.Fatalf("budget(%d) = %v, want %v", size, got, want)
		}
	}
	for held, want := range map[time.Duration]time.Duration{
		0:                inputClipRefusedCooldown,
		30 * time.Second: 2 * time.Minute,
		time.Hour:        inputClipSlowCooldown,
	} {
		if got := inputClipRefusedCooldownFor(held); got != want {
			t.Fatalf("cooldown(%v) = %v, want %v", held, got, want)
		}
	}
}

// Real ffmpeg clips are billed by their true length: a stream-copy trim
// by its edit (2.4 s, billed 3), not by the pre-roll samples it keeps.
func TestVideoInputClipFFmpegFiles(t *testing.T) {
	for name, want := range map[string]int64{"base.mp4": 2, "fast.mp4": 2, "trim.mp4": 3} {
		clip, err := os.ReadFile("../videoprobe/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		vr := clipRig(t)
		if rec := vr.createWithClip(t, clip); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if len(vr.admits) != 1 || vr.admits[0].Units != want || vr.up.creates[0]["seconds"] != strconv.FormatInt(want, 10) {
			t.Fatalf("%s: admits %+v creates %+v; want %d s", name, vr.admits, vr.up.creates, want)
		}
	}
}

// ffmpeg's own clip with AAC audio is refused before billing.
func TestVideoInputClipFFmpegAudioRefused(t *testing.T) {
	clip, err := os.ReadFile("../videoprobe/testdata/av.mp4")
	if err != nil {
		t.Fatal(err)
	}
	vr := clipRig(t)
	rec := vr.createWithClip(t, clip)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_video must not contain an audio track") {
		t.Fatalf("av.mp4: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("av.mp4: admits %+v creates %+v; want none", vr.admits, vr.up.creates)
	}
}

// Only an upstream 400 refuses the buyer's clip; a timeout, rate limit
// or upstream fault never cools the account down.
func TestUpstreamRefusedClip(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadRequest: true, http.StatusRequestTimeout: false, http.StatusConflict: false,
		http.StatusUnprocessableEntity: false, http.StatusTooManyRequests: false,
		http.StatusBadGateway: false, http.StatusServiceUnavailable: false, http.StatusGatewayTimeout: false,
	} {
		if got := upstreamRefusedClip(status); got != want {
			t.Errorf("upstreamRefusedClip(%d) = %v, want %v", status, got, want)
		}
	}
}

// The cooldown after a refused clip is 4 x the time its reservation was
// held: an upload that takes 30 s (on the server clock) and is then
// refused by the probe cools its account down for 2 min.
func TestVideoInputClipRefusedCooldownScalesWithHold(t *testing.T) {
	vr := clipRig(t)
	ts := httptest.NewServer(vr.srv.Handler())
	t.Cleanup(ts.Close)
	junk := bytes.Repeat([]byte("not a video "), 64)
	var tail bytes.Buffer
	mw := multipart.NewWriter(&tail)
	status := slowClipUpload(t, ts, vr.key, func(w *io.PipeWriter, head []byte) {
		_ = mw.SetBoundary(mwBoundary(string(head)))
		_ = mw.Close()
		_, _ = w.Write(append(head, junk[:100]...))
		// Reserved; 30 s pass on the server clock before the rest.
		waitClips(t, vr, 1)
		vr.advance(30 * time.Second)
		_, _ = w.Write(junk[100:])
		_, _ = w.Write(tail.Bytes())
		_ = w.Close()
	})
	if c := <-status; c != http.StatusBadRequest {
		t.Fatalf("junk clip answered %d", c)
	}
	waitClips(t, vr, 0)
	vr.passClipCooldown(t, "acct-img", 4*30*time.Second)
}

// After the job row is written, an upstream 4xx refused the buyer's clip
// or request and cools the account down; a fault on this side (billing
// unavailable, an upstream 5xx) does not.
func TestVideoInputClipCooldownOnlyForBuyerRefusals(t *testing.T) {
	t.Run("upstream refuses the clip", func(t *testing.T) {
		vr := clipRig(t)
		vr.up.createCode = http.StatusBadRequest
		vr.up.createErrBody = `{"error":{"code":"video_input_rejected"}}`
		if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code != http.StatusBadRequest {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		vr.passClipCooldown(t, "acct-img", inputClipRefusedCooldown)
	})
	// A busy (429) or timed-out (408) upstream is not the buyer's doing.
	for _, code := range []int{http.StatusBadGateway, http.StatusTooManyRequests, http.StatusRequestTimeout} {
		t.Run(fmt.Sprintf("upstream %d", code), func(t *testing.T) {
			vr := clipRig(t)
			vr.up.createCode = code
			rec := vr.createWithClip(t, testClipMP4(5000, 0))
			if rec.Code == http.StatusOK || (code == http.StatusTooManyRequests && rec.Code != http.StatusTooManyRequests) {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
			assertInputClipsEmpty(t, vr, "after the failed upstream create")
			vr.assertNoClipCooldown(t, "acct-img")
		})
	}
	t.Run("billing unavailable", func(t *testing.T) {
		vr := clipRig(t)
		vr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
			return http.StatusServiceUnavailable, map[string]any{"error": map[string]string{"code": "unavailable", "message": "unavailable"}}
		}
		if rec := vr.createWithClip(t, testClipMP4(5000, 0)); rec.Code == http.StatusOK || len(vr.up.creates) != 0 {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		assertInputClipsEmpty(t, vr, "after billing unavailable")
		vr.assertNoClipCooldown(t, "acct-img")
	})
}

// The limits beforeFrame checks are checked again once the clip is read:
// a limit the buyer's own jobs or refusals reached while the clip
// uploaded refuses it and cools the account down; the store-wide limit,
// reached by other accounts, does not.
func TestVideoInputClipLimitReachedDuringUpload(t *testing.T) {
	queued := func(t *testing.T, vr *videoRig, account string, n int) {
		t.Helper()
		now := vr.now()
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("%s%02d", account, i)
			job := storage.VideoJob{JobID: "video_" + fmt.Sprintf("%032x", []byte(id))[:32], AccountID: account, RequestID: "vid_" + id, HoldID: "mh_" + id,
				Model: "test/video-model", Size: "720x1280", Seconds: 5, Status: storage.VideoStatusQueued, CreatedAt: now,
				DeadlineAt: now.Add(time.Hour), NextPollAt: now.Add(time.Hour), UpdatedAt: now}
			if ok, err := vr.store.InsertVideoJob(context.Background(), job, 100, 100); err != nil || !ok {
				t.Fatalf("insert: %v %v", ok, err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config)
		reach  func(t *testing.T, vr *videoRig)
		want   string
		cool   bool
	}{
		{"per-account active limit", nil, func(t *testing.T, vr *videoRig) { queued(t, vr, "acct-img", 4) }, "Too many video jobs in progress", true},
		{"hourly limit", func(c *config.Config) { c.RouterBackend.VideoMaxCreatesPerHour = 2 }, func(t *testing.T, vr *videoRig) { queued(t, vr, "acct-img", 2) }, "Too many video jobs created or cancelled in the last hour", true},
		{"refusal budget spent", nil, func(t *testing.T, vr *videoRig) {
			for i := 0; i < mediaRefusedAdmitsPerMinute; i++ {
				vr.srv.countMediaRefusal("acct-img")
			}
		}, "Too many refused or cancelled video requests", true},
		{"store-wide limit", func(c *config.Config) { c.RouterBackend.VideoMaxActive = 3 }, func(t *testing.T, vr *videoRig) { queued(t, vr, "acct-other", 3) }, "Too many video jobs in progress", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*config.Config)
			if tc.mutate != nil {
				mutate = append(mutate, tc.mutate)
			}
			vr := clipRig(t, mutate...)
			clip := testClipMP4(5000, 0)
			pw, head, done := vr.pipeCreate(t, -1)
			go func() { _, _ = pw.Write(append([]byte(head), clip[:64]...)) }()
			waitClips(t, vr, 1) // beforeFrame passed and the clip is reserved
			tc.reach(t, vr)
			go func() {
				_, _ = pw.Write(append(clip[64:], "\r\n--"+mwBoundary(head)+"--\r\n"...))
				_ = pw.Close()
			}()
			rec := <-done
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("got %d %s; want 429 %q", rec.Code, rec.Body.String(), tc.want)
			}
			if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
				t.Fatalf("admits %d creates %d", len(vr.admits), len(vr.up.creates))
			}
			assertInputClipsEmpty(t, vr, "after the refusal")
			if tc.cool {
				vr.passClipCooldown(t, "acct-img", inputClipRefusedCooldown)
			} else {
				vr.assertNoClipCooldown(t, "acct-img")
			}
		})
	}
}
