package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// videoUpstream is a fake OpenAI-style videos API.
type videoUpstream struct {
	mu         sync.Mutex
	creates    []map[string]string
	auth       []string
	deletes    []string
	onCreate   func()
	fixedID    string
	cutContent bool
	// contentRedirect, when set, answers /content with a 307 to it.
	contentRedirect string
	contentHits     int
	createCode      int
	// createErrBody, when set, is the body of a createCode answer.
	createErrBody string
	jobs          map[string]map[string]any
	nextID        int
	// buyerRefs records, per request, "METHOD rest" and the buyer
	// reference header ("" when absent).
	buyerRefs [][2]string
}

func (u *videoUpstream) set(id string, fields map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, v := range fields {
		u.jobs[id][k] = v
	}
}

func (u *videoUpstream) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		u.auth = append(u.auth, r.Header.Get("Authorization"))
		// A base may carry a path prefix (a relay facade).
		rest := r.URL.Path
		if i := strings.Index(rest, "/v1/videos"); i >= 0 {
			rest = rest[i+len("/v1/videos"):]
		}
		u.buyerRefs = append(u.buyerRefs, [2]string{r.Method + " " + rest, r.Header.Get(videoBuyerRefHeader)})
		switch {
		case r.Method == http.MethodPost && rest == "":
			fields := map[string]string{}
			if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				raw, _ := io.ReadAll(r.Body)
				fields["_json"] = string(raw)
			} else {
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("upstream create not multipart: %v", err)
				}
				for k, v := range r.MultipartForm.Value {
					fields[k] = v[0]
				}
			}
			u.creates = append(u.creates, fields)
			if u.onCreate != nil {
				u.mu.Unlock()
				u.onCreate()
				u.mu.Lock()
			}
			if u.createCode != 0 {
				w.WriteHeader(u.createCode)
				body := `{"error":{"message":"upstream secret detail"}}`
				if u.createErrBody != "" {
					body = u.createErrBody
				}
				_, _ = io.WriteString(w, body)
				return
			}
			u.nextID++
			id := "vup_" + string(rune('a'+u.nextID))
			if u.fixedID != "" {
				id = u.fixedID
			}
			u.jobs[id] = map[string]any{"id": id, "object": "video", "status": "queued", "progress": 0}
			w.Header().Set("X-Upstream-Secret", "leak")
			writeJSON(w, http.StatusOK, u.jobs[id])
		case r.Method == http.MethodGet && strings.HasSuffix(rest, "/content"):
			id := strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/content")
			if _, ok := u.jobs[id]; !ok {
				http.NotFound(w, r)
				return
			}
			u.contentHits++
			if u.contentRedirect != "" {
				w.Header().Set("Location", u.contentRedirect)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("X-Upstream-Secret", "leak")
			if u.cutContent {
				// Chunked, then the connection drops mid-body.
				_, _ = io.WriteString(w, "MP4")
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			if r.Header.Get("Range") == "bytes=0-2" {
				w.Header().Set("Content-Range", "bytes 0-2/7")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "MP4")
				return
			}
			_, _ = io.WriteString(w, "MP4DATA")
		case r.Method == http.MethodGet:
			job, ok := u.jobs[strings.TrimPrefix(rest, "/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, job)
		case r.Method == http.MethodDelete:
			u.deletes = append(u.deletes, strings.TrimPrefix(rest, "/"))
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		default:
			http.NotFound(w, r)
		}
	}
}

type videoRig struct {
	*mediaJournalRig
	up    *videoUpstream
	clock atomic.Int64
}

func (vr *videoRig) now() time.Time { return time.UnixMilli(vr.clock.Load()).UTC() }

func (vr *videoRig) advance(d time.Duration) { vr.clock.Add(d.Milliseconds()) }

func newVideoRig(t *testing.T, mutate ...func(*config.Config)) *videoRig {
	t.Helper()
	vr := &videoRig{up: &videoUpstream{jobs: map[string]map[string]any{}}}
	vr.clock.Store(time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC).UnixMilli())
	upSrv := httptest.NewServer(vr.up.handler(t))
	t.Cleanup(upSrv.Close)
	vr.mediaJournalRig = newMediaJournalRig(t, func(r *imageTestRig) {
		r.mutateCfg = func(c *config.Config) {
			c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{{
				ID: "test/video-model", UpstreamID: "up-video-1", Aliases: []string{"vid-alias"},
				BaseURL: upSrv.URL, APIKey: "video-key", Sizes: []string{"720x1280", "1280x720"},
				Seconds: []int{8, 4, 12}, TimeoutSeconds: 600,
			}}
			for _, m := range mutate {
				m(c)
			}
		}
	})
	vr.srv = New(vr.cfg, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	return vr
}

func (vr *videoRig) do(method, path, key, ct string, body io.Reader, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	vr.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (vr *videoRig) create(body string) *httptest.ResponseRecorder {
	return vr.do(http.MethodPost, "/v1/videos", vr.key, "application/json", strings.NewReader(body))
}

func decodeVideo(t *testing.T, rec *httptest.ResponseRecorder) videoObject {
	t.Helper()
	var v videoObject
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode video: %v (%s)", err, rec.Body.String())
	}
	return v
}

func (vr *videoRig) get(t *testing.T, id string) videoObject {
	t.Helper()
	rec := vr.do(http.MethodGet, "/v1/videos/"+id, vr.key, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get %s: %d %s", id, rec.Code, rec.Body.String())
	}
	return decodeVideo(t, rec)
}

// poll moves the clock past every poll interval and runs one poller pass.
func (vr *videoRig) poll() {
	vr.advance(videoPollSlow + time.Second)
	vr.srv.PollVideoJobsOnce(context.Background())
}

func (vr *videoRig) mustCreate(t *testing.T) videoObject {
	t.Helper()
	rec := vr.create(`{"model":"VID-ALIAS","prompt":" a wave ","size":"1280X720"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	return decodeVideo(t, rec)
}

func TestVideoCreatePollChargeDownload(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	if !videoJobIDRE.MatchString(v.ID) || v.Status != "queued" || v.Model != "test/video-model" || v.Seconds != "8" || v.Size != "1280x720" || v.Error != nil {
		t.Fatalf("created = %+v", v)
	}
	a := vr.admits[0]
	if a.Kind != "video" || a.Units != 8 || a.Size != "1280x720" || a.Quality != "" || a.Model != "test/video-model" || !strings.HasPrefix(a.RequestID, "vid_") || a.KeyID == "" {
		t.Fatalf("admit = %+v", a)
	}
	c := vr.up.creates[0]
	if c["model"] != "up-video-1" || c["prompt"] != "a wave" || c["seconds"] != "8" || c["size"] != "1280x720" || vr.up.auth[0] != "Bearer video-key" {
		t.Fatalf("upstream create = %v auth %v", c, vr.up.auth)
	}
	if n := len(vr.unsealed(t)); n != 0 {
		t.Fatalf("admit record not sealed once the job row exists: %d unsealed", n)
	}
	if len(vr.closes) != 0 {
		t.Fatalf("closed before completion: %+v", vr.closes)
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusConflict {
		t.Fatalf("content before completion: %d", rec.Code)
	}
	vr.up.set("vup_b", map[string]any{"status": "in_progress", "progress": 40})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "in_progress" || got.Progress != 40 {
		t.Fatalf("in progress = %+v", got)
	}
	exp := vr.now().Add(24 * time.Hour).Unix()
	vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100, "expires_at": exp})
	vr.poll()
	if len(vr.closes) != 1 || vr.closes[0] != (mediaBillingCloseRequest{HoldID: "mh_1", Outcome: "succeeded", DeliveredUnits: 8}) {
		t.Fatalf("closes = %+v", vr.closes)
	}
	got := vr.get(t, v.ID)
	if got.Status != "completed" || got.Progress != 100 || got.CompletedAt == nil || got.ExpiresAt == nil || *got.ExpiresAt != exp {
		t.Fatalf("completed = %+v", got)
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content?variant=bogus", vr.key, "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad variant: %d", rec.Code)
	}
	rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "MP4DATA" || rec.Header().Get("Content-Type") != "video/mp4" || rec.Header().Get("X-Upstream-Secret") != "" {
		t.Fatalf("content: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil, "Range", "bytes=0-2")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "MP4" || rec.Header().Get("Content-Range") != "bytes 0-2/7" {
		t.Fatalf("range: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	// Another account sees nothing.
	other := createAccountAndKey(t, vr.store, vr.cfg, "acct-other")
	for _, p := range []string{"/v1/videos/" + v.ID, "/v1/videos/" + v.ID + "/content"} {
		if rec := vr.do(http.MethodGet, p, other, "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("other account %s: %d", p, rec.Code)
		}
	}
	// Expired content is refused without an upstream call.
	hits := vr.up.contentHits
	vr.advance(25 * time.Hour)
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusGone || vr.up.contentHits != hits {
		t.Fatalf("expired content: %d (upstream hits %d -> %d)", rec.Code, hits, vr.up.contentHits)
	}
}

func TestVideoUpstreamFailureRefunds(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "failed", "error": map[string]any{"message": "secret upstream reason"}})
	vr.poll()
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
		t.Fatalf("closes = %+v", vr.closes)
	}
	got := vr.get(t, v.ID)
	if got.Status != "failed" || got.Error == nil || got.Error.Code != "video_generation_failed" || strings.Contains(got.Error.Message, "secret") {
		t.Fatalf("failed = %+v", got)
	}
}

func TestVideoCreateRejectedUpstreamRefunds(t *testing.T) {
	vr := newVideoRig(t)
	vr.up.createCode = http.StatusBadRequest
	rec := vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("rejected create: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "video_request_rejected")
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
		t.Fatalf("closes = %+v", vr.closes)
	}
	row, err := vr.store.GetVideoJobByRequest(context.Background(), vr.admits[0].RequestID)
	if err != nil || row.Status != storage.VideoStatusFailed || row.ErrorCode != "video_request_rejected" {
		t.Fatalf("row = %+v %v", row, err)
	}
	// The buyer never got this job's id, so it is not listed.
	if jobs, _ := vr.store.ListVideoJobs(context.Background(), "acct-img", "", 10); len(jobs) != 0 {
		t.Fatalf("refused create listed: %+v", jobs)
	}
}

func TestVideoCancel(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil)
	if rec.Code != http.StatusOK || decodeVideo(t, rec).Status != "cancelled" {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "cancelled" || len(vr.up.deletes) != 1 || vr.up.deletes[0] != "vup_b" {
		t.Fatalf("closes %+v deletes %v", vr.closes, vr.up.deletes)
	}
	if rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil); rec.Code != http.StatusOK || len(vr.closes) != 1 {
		t.Fatalf("second cancel: %d, closes %d", rec.Code, len(vr.closes))
	}
	if rec := vr.do(http.MethodDelete, "/v1/videos/"+v.ID, vr.key, "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"video.deleted"`) || len(vr.closes) != 1 {
		t.Fatalf("delete cancelled: %d %s, closes %d", rec.Code, rec.Body.String(), len(vr.closes))
	}
	// A completed job cannot be cancelled, but DELETE removes its content
	// (no billing change).
	w := vr.mustCreate(t)
	vr.up.set("vup_c", map[string]any{"status": "completed"})
	vr.poll()
	rec = vr.do(http.MethodPost, "/v1/videos/"+w.ID+"/cancel", vr.key, "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel completed: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "video_already_completed")
	closes := len(vr.closes)
	rec = vr.do(http.MethodDelete, "/v1/videos/"+w.ID, vr.key, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":true`) || len(vr.closes) != closes || vr.up.deletes[len(vr.up.deletes)-1] != "vup_c" {
		t.Fatalf("delete completed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+w.ID+"/content", vr.key, "", nil); rec.Code != http.StatusGone {
		t.Fatalf("content after delete: %d", rec.Code)
	}
	if got := vr.get(t, w.ID); got.Status != "completed" {
		t.Fatalf("deleted job status = %q", got.Status)
	}
}

func TestVideoTimesOutAndRefunds(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.advance(601 * time.Second)
	vr.srv.PollVideoJobsOnce(context.Background())
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "timed_out" || len(vr.up.deletes) != 1 {
		t.Fatalf("closes %+v deletes %v", vr.closes, vr.up.deletes)
	}
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_timed_out" {
		t.Fatalf("timed out = %+v", got)
	}
}

// A completed job whose charge cannot be confirmed stays undelivered, and a
// restarted gateway (another lease owner) confirms it once the lease lapses.
func TestVideoChargeConfirmedAfterRestart(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "completed"})
	vr.down.Store(true)
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "in_progress" {
		t.Fatalf("unconfirmed charge shown as %q", got.Status)
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusConflict {
		t.Fatalf("content before the charge confirmed: %d", rec.Code)
	}
	vr.down.Store(false)
	restarted := New(vr.cfg, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	vr.advance(videoCloseRetry + time.Second)
	if n := restarted.PollVideoJobsOnce(context.Background()); n != 0 {
		t.Fatalf("another owner claimed a leased job (%d)", n)
	}
	vr.advance(videoLease)
	if n := restarted.PollVideoJobsOnce(context.Background()); n != 1 {
		t.Fatalf("lapsed lease not claimed (%d)", n)
	}
	last := vr.closes[len(vr.closes)-1]
	if last != (mediaBillingCloseRequest{HoldID: "mh_1", Outcome: "succeeded", DeliveredUnits: 8}) {
		t.Fatalf("re-sent close = %+v", last)
	}
	if got := vr.get(t, v.ID); got.Status != "completed" {
		t.Fatalf("after restart = %+v", got)
	}
}

// A succeeded close on a hold that was refunded meanwhile (the reaper) is
// never delivered.
func TestVideoRefundedHoldIsNotDelivered(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.closeFn = func(c mediaBillingCloseRequest) (int, any) {
		return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_settled"}}
	}
	vr.up.set("vup_b", map[string]any{"status": "completed"})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_billing_failed" {
		t.Fatalf("settled hold = %+v", got)
	}
}

// A row the creating request never finished (no upstream id) is refunded
// after the create grace, never before.
func TestVideoUnfinishedCreateIsRefunded(t *testing.T) {
	vr := newVideoRig(t)
	now := vr.now()
	job := storage.VideoJob{JobID: "video_0123456789abcdef0123456789abcdef", AccountID: "acct-img", RequestID: "vid_lost", HoldID: "mh_9",
		Model: "test/video-model", Size: "720x1280", Seconds: 8, Status: storage.VideoStatusQueued, CreatedAt: now,
		DeadlineAt: now.Add(time.Hour), NextPollAt: now, UpdatedAt: now}
	if ok, err := vr.store.InsertVideoJob(context.Background(), job, 2, 32); err != nil || !ok {
		t.Fatalf("insert: %v %v", ok, err)
	}
	vr.srv.PollVideoJobsOnce(context.Background())
	if len(vr.closes) != 0 {
		t.Fatalf("refunded inside the create grace: %+v", vr.closes)
	}
	vr.advance(videoCreateGrace)
	vr.srv.PollVideoJobsOnce(context.Background())
	if len(vr.closes) != 1 || vr.closes[0] != (mediaBillingCloseRequest{HoldID: "mh_9", Outcome: "failed"}) {
		t.Fatalf("closes = %+v", vr.closes)
	}
}

// Journal recovery: a video admit whose job row exists is the poller's and
// is only sealed; one with no row never started upstream and is refunded.
func TestVideoJournalRecovery(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	row, err := vr.store.GetVideoJob(context.Background(), v.ID)
	if err != nil {
		t.Fatal(err)
	}
	withRow := mediaBillingAdmitRequest{AccountID: "acct-img", RequestID: row.RequestID, Model: "test/video-model", Kind: "video", Size: "1280x720", Units: 8, Funding: "auto"}
	noRow := withRow
	noRow.RequestID = "vid_norow"
	// Re-open the sealed record by writing it again, as a crash between
	// the row and the seal would leave it.
	for _, req := range []mediaBillingAdmitRequest{withRow, noRow} {
		if err := vr.srv.writeMediaAdmitEffect(req); err != nil {
			t.Fatal(err)
		}
	}
	admits, closes := len(vr.admits), len(vr.closes)
	if _, err := vr.srv.RecoverSettlementJournalStartup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if len(vr.admits) != admits+1 || vr.admits[len(vr.admits)-1].RequestID != "vid_norow" {
		t.Fatalf("re-admits = %+v", vr.admits[admits:])
	}
	if len(vr.closes) != closes+1 || vr.closes[len(vr.closes)-1].Outcome != "failed" {
		t.Fatalf("closes = %+v", vr.closes[closes:])
	}
	if n := len(vr.unsealed(t)); n != 0 {
		t.Fatalf("%d records left unsealed", n)
	}
	if got := vr.get(t, v.ID); got.Status != "queued" {
		t.Fatalf("recovery touched the live job: %+v", got)
	}
}

func TestVideoActiveJobCap(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) { c.RouterBackend.VideoMaxActivePerAccount = 1 })
	vr.mustCreate(t)
	admits := len(vr.admits)
	rec := vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusTooManyRequests || len(vr.admits) != admits {
		t.Fatalf("over the cap: %d, admits %d -> %d", rec.Code, admits, len(vr.admits))
	}
}

func TestVideoCreateValidation(t *testing.T) {
	vr := newVideoRig(t)
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"unknown model":  {`{"model":"nope","prompt":"x"}`, http.StatusNotFound},
		"bad seconds":    {`{"model":"test/video-model","prompt":"x","seconds":"5"}`, http.StatusBadRequest},
		"bad size":       {`{"model":"test/video-model","prompt":"x","size":"1x1"}`, http.StatusBadRequest},
		"unknown field":  {`{"model":"test/video-model","prompt":"x","quality":"hd"}`, http.StatusBadRequest},
		"empty prompt":   {`{"model":"test/video-model","prompt":"  "}`, http.StatusBadRequest},
		"seconds number": {`{"model":"test/video-model","prompt":"x","seconds":12}`, http.StatusOK},
	} {
		rec := vr.create(tc.body)
		if rec.Code != tc.status {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if len(vr.admits) != 1 || vr.admits[0].Units != 12 {
		t.Fatalf("admits = %+v", vr.admits)
	}
	// Multipart, as the OpenAI SDK sends it; a reference file is refused.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	_ = mw.WriteField("seconds", "4")
	fw, _ := mw.CreateFormFile("input_reference", "ref.png")
	_, _ = fw.Write([]byte("png"))
	_ = mw.Close()
	rec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "input_reference") {
		t.Fatalf("input_reference: %d %s", rec.Code, rec.Body.String())
	}
	body.Reset()
	mw = multipart.NewWriter(&body)
	_ = mw.WriteField("model", "test/video-model")
	_ = mw.WriteField("prompt", "x")
	_ = mw.WriteField("seconds", "4")
	_ = mw.Close()
	vr.cfg.RouterBackend.VideoMaxActivePerAccount = 4
	vr.srv = New(vr.cfg, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	rec = vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &body)
	if rec.Code != http.StatusOK || decodeVideo(t, rec).Seconds != "4" {
		t.Fatalf("multipart create: %d %s", rec.Code, rec.Body.String())
	}
}

func TestVideoList(t *testing.T) {
	vr := newVideoRig(t)
	first := vr.mustCreate(t)
	vr.advance(time.Second)
	second := vr.mustCreate(t)
	rec := vr.do(http.MethodGet, "/v1/videos?limit=1", vr.key, "", nil)
	var page struct {
		Data    []videoObject `json:"data"`
		HasMore bool          `json:"has_more"`
		LastID  string        `json:"last_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if rec.Code != http.StatusOK || len(page.Data) != 1 || page.Data[0].ID != second.ID || !page.HasMore {
		t.Fatalf("page 1: %d %s", rec.Code, rec.Body.String())
	}
	rec = vr.do(http.MethodGet, "/v1/videos?limit=1&after="+page.LastID, vr.key, "", nil)
	page.Data = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Data) != 1 || page.Data[0].ID != first.ID || page.HasMore {
		t.Fatalf("page 2: %s", rec.Body.String())
	}
}

// The buyer can cancel a job whose create is still in flight; the create
// then answers with the cancelled job instead of an error.
func TestVideoCancelDuringCreate(t *testing.T) {
	vr := newVideoRig(t)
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
	rec := vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusOK || decodeVideo(t, rec).Status != "cancelled" {
		t.Fatalf("create after cancel: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "cancelled" || len(vr.up.deletes) != 1 {
		t.Fatalf("closes %+v deletes %v", vr.closes, vr.up.deletes)
	}
}

// One upstream 404 is not a lost job; several in a row are.
func TestVideoUpstreamLostOnlyAfterRepeatedMisses(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.mu.Lock()
	delete(vr.up.jobs, "vup_b")
	vr.up.mu.Unlock()
	for i := 1; i < videoMissesGone; i++ {
		vr.poll()
		if len(vr.closes) != 0 {
			t.Fatalf("refunded after %d misses", i)
		}
	}
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_upstream_lost" || vr.closes[0].Outcome != "failed" {
		t.Fatalf("after %d misses: %+v closes %+v", videoMissesGone, got, vr.closes)
	}
}

// A completion whose content already expired is refunded, never charged.
func TestVideoExpiredCompletionIsRefunded(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "completed", "expires_at": vr.now().Add(time.Minute).Unix()})
	vr.poll()
	if len(vr.closes) != 1 || vr.closes[0].Outcome != "failed" {
		t.Fatalf("closes = %+v", vr.closes)
	}
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_upstream_lost" {
		t.Fatalf("expired completion = %+v", got)
	}
}

// A charge still unconfirmed close to the content's expiry falls back to a
// refund.
func TestVideoUnconfirmedChargeNearExpiryRefunds(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.closeFn = func(c mediaBillingCloseRequest) (int, any) {
		if c.Outcome == "succeeded" {
			return http.StatusServiceUnavailable, map[string]any{"error": map[string]string{"code": ""}}
		}
		return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": c.Outcome, "billed_units": 0}
	}
	vr.up.set("vup_b", map[string]any{"status": "completed", "expires_at": vr.now().Add(time.Hour).Unix()})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "in_progress" {
		t.Fatalf("unconfirmed charge = %+v", got)
	}
	vr.advance(46 * time.Minute)
	vr.srv.PollVideoJobsOnce(context.Background())
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_upstream_lost" {
		t.Fatalf("near expiry = %+v (closes %+v)", got, vr.closes)
	}
}

// An answer that is not this close's line item is re-sent, not trusted.
func TestVideoMismatchedCloseAnswerIsResent(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	var bad atomic.Bool
	bad.Store(true)
	vr.closeFn = func(c mediaBillingCloseRequest) (int, any) {
		if bad.Load() {
			return http.StatusOK, map[string]any{}
		}
		return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": c.Outcome, "billed_units": c.DeliveredUnits}
	}
	vr.up.set("vup_b", map[string]any{"status": "completed"})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "in_progress" {
		t.Fatalf("mismatched answer trusted: %+v", got)
	}
	bad.Store(false)
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "completed" {
		t.Fatalf("after a matching answer: %+v", got)
	}
}

// An upstream status that is neither running nor completed ends the job.
func TestVideoUnknownUpstreamStatusRefunds(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "expired"})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "failed" || vr.closes[0].Outcome != "failed" {
		t.Fatalf("expired upstream = %+v", got)
	}
}

// Creates and cancels per account per hour are bounded.
func TestVideoHourlyCreateAndCancelLimits(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) {
		c.RouterBackend.VideoMaxCreatesPerHour = 2
		c.RouterBackend.VideoMaxActivePerAccount = 8
	})
	vr.mustCreate(t)
	vr.mustCreate(t)
	rec := vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third create in an hour: %d", rec.Code)
	}
	assertErrorCode(t, rec.Body.String(), "rate_limited")
	vr.advance(61 * time.Minute)
	vr.cfg.RouterBackend.VideoMaxCreatesPerHour = 100
	vr.srv = New(vr.cfg, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	for i := 0; i < videoCancelsPerHour; i++ {
		v := vr.mustCreate(t)
		if rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("cancel %d: %d", i, rec.Code)
		}
	}
	if rec := vr.create(`{"model":"test/video-model","prompt":"x"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("create after %d cancels: %d", videoCancelsPerHour, rec.Code)
	}
}

// A job stays bound to the upstream it was created at: renaming its model
// keeps it working, and removing every model at that upstream never turns a
// paid video into a 410.
func TestVideoJobKeepsItsUpstream(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "completed"})
	renamed := vr.cfg
	renamed.RouterBackend.VideoModels = append([]config.RouterBackendVideoModelConfig(nil), vr.cfg.RouterBackend.VideoModels...)
	renamed.RouterBackend.VideoModels[0].ID, renamed.RouterBackend.VideoModels[0].Aliases = "test/video-model-v2", nil
	srv := New(renamed, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	vr.advance(videoPollSlow + time.Second)
	srv.PollVideoJobsOnce(context.Background())
	vr.srv = srv
	if got := vr.get(t, v.ID); got.Status != "completed" {
		t.Fatalf("renamed model's job = %+v", got)
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("content after rename: %d", rec.Code)
	}
	gone := vr.cfg
	gone.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{{ID: "other/model", UpstreamID: "x", BaseURL: "https://elsewhere.invalid", APIKey: "k", Sizes: []string{"720x1280"}, Seconds: []int{4}}}
	vr.srv = New(gone, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("content with no credentials for its upstream: %d", rec.Code)
	}
}

func TestVideoMetrics(t *testing.T) {
	vr := newVideoRig(t)
	vr.mustCreate(t)
	out := vr.srv.videoMetricsPrometheus(context.Background())
	if !strings.Contains(out, "gateway_video_jobs_open 1\n") || !strings.Contains(out, "gateway_video_jobs_close_pending 0\n") {
		t.Fatalf("metrics = %s", out)
	}
}

// An upstream that answers with another job's id never gets that job
// deleted: this create is refunded and the other job is untouched.
func TestVideoDuplicateUpstreamIDIsNotDeleted(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) { c.RouterBackend.VideoMaxActivePerAccount = 4 })
	vr.up.fixedID = "vup_same"
	first := vr.mustCreate(t)
	rec := vr.create(`{"model":"test/video-model","prompt":"x"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("duplicate upstream id create: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.up.deletes) != 0 {
		t.Fatalf("deleted another job's upstream video: %v", vr.up.deletes)
	}
	if got := vr.get(t, first.ID); got.Status != "queued" {
		t.Fatalf("first job = %+v", got)
	}
}

// A download cut short upstream is aborted, never ended cleanly: the
// client sees an incomplete transfer, not a truncated file.
func TestVideoContentCutShortIsAborted(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "completed"})
	vr.poll()
	vr.up.cutContent = true
	gw := httptest.NewServer(vr.srv.Handler())
	defer gw.Close()
	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/v1/videos/"+v.ID+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+vr.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return // the connection dropped before the headers: also incomplete
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("cut download ended cleanly: %d, %q", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "internal_error") {
		t.Fatalf("error body appended to a streamed video: %q", body)
	}
}

// A refund close answered media_hold_settled checks whether the hold was
// charged (a row restored from an older state): a stored charge delivers
// the job instead of ending it refunded, and its content is not deleted.
func TestVideoRefundOnChargedHoldDelivers(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.closeFn = func(c mediaBillingCloseRequest) (int, any) {
		if c.Outcome == "succeeded" {
			return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": "succeeded", "billed_units": c.DeliveredUnits}
		}
		return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_settled"}}
	}
	rec := vr.do(http.MethodPost, "/v1/videos/"+v.ID+"/cancel", vr.key, "", nil)
	if rec.Code != http.StatusOK || decodeVideo(t, rec).Status != "completed" {
		t.Fatalf("cancel of a charged hold: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.up.deletes) != 0 {
		t.Fatalf("charged job deleted upstream: %v", vr.up.deletes)
	}
	// DELETE on such a job still deletes its content.
	w := vr.mustCreate(t)
	if rec := vr.do(http.MethodDelete, "/v1/videos/"+w.ID, vr.key, "", nil); rec.Code != http.StatusOK || len(vr.up.deletes) != 1 {
		t.Fatalf("delete of a charged hold: %d, deletes %v", rec.Code, vr.up.deletes)
	}
	if rec := vr.do(http.MethodGet, "/v1/videos/"+w.ID+"/content", vr.key, "", nil); rec.Code != http.StatusGone {
		t.Fatalf("content after delete: %d", rec.Code)
	}
}

// With no video model configured, decided closes are still confirmed and
// deadlines still applied.
func TestVideoPollerWithoutModelsStillCloses(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	none := vr.cfg
	none.RouterBackend.VideoModels = nil
	none.RouterBackend.ImageModels = vr.cfg.RouterBackend.ImageModels
	vr.srv = New(none, vr.store, fakeOAuth{}, WithNow(vr.now), WithSettlementJournal(vr.jnl))
	vr.advance(5 * time.Hour)
	vr.srv.PollVideoJobsOnce(context.Background())
	if got := vr.get(t, v.ID); got.Status != "failed" || got.Error.Code != "video_timed_out" || vr.closes[0].Outcome != "timed_out" {
		t.Fatalf("job past its deadline with no models = %+v closes %+v", got, vr.closes)
	}
}

func TestVideoRestrictedModelSafetyAndCryptoOnly(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) {
		c.Public.BaseURL = inputRefTestBase + "/"
		c.RouterBackend.VideoModels[0].InputReference = true
		c.RouterBackend.VideoModels = append(c.RouterBackend.VideoModels, config.RouterBackendVideoModelConfig{
			ID: "partner/uncensored-vid", UpstreamID: "up-partner-vid",
			Sizes: []string{"1280x720"}, Seconds: []int{5}, TimeoutSeconds: 600,
			InputReference: true, AllowedAccounts: []string{"acct-partner"},
		})
	})
	partnerKey := createAccountAndKey(t, vr.store, vr.cfg, "acct-partner")

	// Non-allowlisted caller gets 404 on JSON create and never reserves start-frame RAM on multipart create.
	rec := vr.create(`{"model":"partner/uncensored-vid","prompt":"mountain sunset"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-allowlisted video status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "video_model_not_found")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "partner/uncensored-vid")
	_ = mw.WriteField("prompt", "ocean waves")
	fw, _ := mw.CreateFormFile("input_reference", "frame.png")
	_, _ = fw.Write(framePNG(t))
	_ = mw.Close()
	mrec := vr.do(http.MethodPost, "/v1/videos", vr.key, mw.FormDataContentType(), &buf)
	if mrec.Code != http.StatusNotFound {
		t.Fatalf("non-allowlisted multipart video status = %d (%s)", mrec.Code, mrec.Body.String())
	}
	assertErrorCode(t, mrec.Body.String(), "video_model_not_found")
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("non-allowlisted multipart create leaked start-frame RAM: bytes=%d frames=%d", b, n)
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("non-allowlisted create touched billing or upstream")
	}

	// Legal safety floor blocks with 400 content_policy_violation, releasing start-frame RAM with zero billing calls.
	var sbuf bytes.Buffer
	smw := multipart.NewWriter(&sbuf)
	_ = smw.WriteField("model", "partner/uncensored-vid")
	_ = smw.WriteField("prompt", "14yo teen naked dancing")
	sfw, _ := smw.CreateFormFile("input_reference", "frame.png")
	_, _ = sfw.Write(framePNG(t))
	_ = smw.Close()
	srec := vr.do(http.MethodPost, "/v1/videos", partnerKey, smw.FormDataContentType(), &sbuf)
	if srec.Code != http.StatusBadRequest {
		t.Fatalf("safety video status = %d (%s)", srec.Code, srec.Body.String())
	}
	assertErrorCode(t, srec.Body.String(), "content_policy_violation")
	if b, n := vr.srv.inputRefs.stats(); b != 0 || n != 0 {
		t.Fatalf("safety-blocked create leaked start-frame RAM: bytes=%d frames=%d", b, n)
	}
	if len(vr.admits) != 0 || len(vr.up.creates) != 0 {
		t.Fatalf("safety-blocked create touched billing or upstream")
	}

	// Coordinator crypto_funding_required maps cleanly to HTTP 402 crypto_funding_required.
	vr.admitFn = func(a mediaBillingAdmitRequest, attempt int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "crypto_funding_required", "message": "crypto required"}}
	}
	crec := vr.do(http.MethodPost, "/v1/videos", partnerKey, "application/json", strings.NewReader(`{"model":"partner/uncensored-vid","prompt":"clean sunset"}`))
	if crec.Code != http.StatusPaymentRequired {
		t.Fatalf("crypto_funding_required video status = %d (%s)", crec.Code, crec.Body.String())
	}
	assertErrorCode(t, crec.Body.String(), "crypto_funding_required")
}
