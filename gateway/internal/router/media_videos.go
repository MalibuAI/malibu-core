package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Asynchronous video generation (SPEC-006-R033).
//
// A job's metadata lives in gateway.db (video_jobs); its bytes never do:
// GET /v1/videos/{id}/content streams them from the upstream. The row is
// written, fully synced, after the hold is admitted and BEFORE the upstream
// create; the job's journal admit record is sealed once the row exists, and
// recovery refunds a hold whose row was never written (no upstream job was
// started). Any gateway sharing gateway.db
// leases open rows, polls the upstream, and closes the hold (charged on
// completion, refunded otherwise). A decided close is written to the row
// before it is sent, and re-sent until the coordinator confirms it.
const (
	videoCreateMaxBody     = 64 << 10
	videoCreateReadTimeout = 10 * time.Second
	// videoCreateDrainTimeout bounds reading what is left of a parsed
	// create body after the handler is done with it.
	videoCreateDrainTimeout = 5 * time.Second
	// videoCreateGrace is how long a row may lack an upstream id before
	// it is treated as a create that never answered (it is longer than
	// the create call, so the creating request has finished by then).
	videoCreateGrace = 2 * time.Minute
	// videoLease is how long a claimed row is reserved for one gateway.
	// A batch stops starting jobs after half of it.
	videoLease = 90 * time.Second
	// videoTick paces the poller; jobs are polled every videoPollFast in
	// their first videoFastWindow, then every videoPollSlow.
	videoTick       = 5 * time.Second
	videoPollFast   = 5 * time.Second
	videoPollSlow   = 15 * time.Second
	videoFastWindow = 2 * time.Minute
	// videoCloseRetry paces re-sends of an unconfirmed close.
	videoCloseRetry   = 15 * time.Second
	videoClaimBatch   = 32
	videoPollWorkers  = 4
	videoStepTimeout  = 20 * time.Second
	videoUpstreamBody = 256 << 10
	// videoMissesGone is how many consecutive polls must find no upstream
	// job before the job counts as lost (one 404 may be replication lag or
	// a proxy page).
	videoMissesGone = 3
	// videoExpiryMargin: a completion whose content expires sooner than
	// this is refunded rather than charged, and an unconfirmed charge this
	// close to expiry falls back to a refund.
	videoExpiryMargin = 15 * time.Minute
	// videoNoKeyGrace: a gateway with no credentials for a job's upstream
	// refunds it only this long past its deadline.
	videoNoKeyGrace = 30 * time.Minute
	// videoReapMargin keeps a job's deadline this far inside its hold's
	// reap time, leaving room to re-send its close.
	videoReapMargin = 90 * time.Minute
	// videoCancelsPerHour: an account with this many cancels in the last
	// hour may not create until the hour rolls on.
	videoCancelsPerHour = 3
	// videoRetention keeps terminal rows (and so job lookups) for 30 days.
	videoRetention  = 30 * 24 * time.Hour
	videoPruneEvery = time.Hour
	// Downloads: per-instance and per-account concurrent streams, a byte
	// bound, an idle write deadline re-armed per chunk, a minimum average
	// rate after the first minute, and an overall bound.
	videoDownloadsMax           = 16
	videoDownloadsPerAccount    = 2
	videoContentMaxBytes        = 4 << 30
	videoContentIdleTimeout     = 60 * time.Second
	videoContentMinRate         = 64 << 10 // bytes per second
	videoContentMaxDuration     = 30 * time.Minute
	videoContentChunk           = 64 << 10
	videoListMaxLimit           = 100
	videoDeleteUpstreamDeadline = 10 * time.Second
)

var (
	// videoUpstreamCreateTimeout bounds the upstream create call.
	videoUpstreamCreateTimeout = 30 * time.Second
	// videoClipCreateTimeout bounds a create that carries an input clip:
	// the upstream quotes the real clip (up to 15 s) and then submits it
	// (up to 30 s), each fetching the clip. It stays under
	// videoCreateGrace.
	videoClipCreateTimeout = 75 * time.Second

	videoUpstreamTransport     = cloneTransportWithHeaderTimeout(videoUpstreamCreateTimeout)
	videoClipUpstreamTransport = cloneTransportWithHeaderTimeout(videoClipCreateTimeout)
	videoUpstreamIDRE          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	videoJobIDRE               = regexp.MustCompile(`^video_[0-9a-f]{32}$`)
	videoRangeRE               = regexp.MustCompile(`^bytes=[0-9]*-[0-9]*$`)
	videoContentRangeRE        = regexp.MustCompile(`^bytes [0-9]+-[0-9]+/([0-9]+|\*)$`)
	videoContentTypes          = map[string]bool{"video/mp4": true, "image/webp": true, "image/jpeg": true, "image/png": true}
	videoVariants              = map[string]bool{"": true, "video": true, "thumbnail": true, "spritesheet": true}
)

// videoJobStore is the gateway.db surface for video jobs.
type videoJobStore interface {
	InsertVideoJob(ctx context.Context, j storage.VideoJob, perAccount, total int) (bool, error)
	CountOpenVideoJobs(ctx context.Context, accountID string) (int, int, error)
	CountRecentVideoJobs(ctx context.Context, accountID string, since time.Time) (int, int, error)
	GetVideoJob(ctx context.Context, jobID string) (storage.VideoJob, error)
	GetVideoJobByRequest(ctx context.Context, requestID string) (storage.VideoJob, error)
	ListVideoJobs(ctx context.Context, accountID, afterJobID string, limit int) ([]storage.VideoJob, error)
	VideoJobsDue(ctx context.Context, now time.Time) (bool, error)
	ClaimVideoJobs(ctx context.Context, owner string, now, leaseUntil time.Time, limit int) ([]storage.VideoJob, error)
	UpdateVideoJob(ctx context.Context, j storage.VideoJob) (bool, error)
	MarkVideoContentDeleted(ctx context.Context, jobID string, at time.Time) error
	VideoJobStats(ctx context.Context, now time.Time) (storage.VideoJobStats, error)
	PruneVideoJobs(ctx context.Context, cutoff time.Time) (int64, error)
}

func (s *Server) videoStore() (videoJobStore, bool) {
	vs, ok := s.store.(videoJobStore)
	return vs, ok
}

// videoOwner identifies this process for row leases.
func (s *Server) videoOwner() string {
	s.videoOwnerOnce.Do(func() { s.videoOwnerID = "gw_" + newUUID() })
	return s.videoOwnerID
}

func (s *Server) videoModels() []config.RouterBackendVideoModelConfig {
	if s.routerBackend == nil {
		return nil
	}
	if ptr := s.routerBackend.mergedVideoModels.Load(); ptr != nil {
		return *ptr
	}
	return s.routerBackend.cfg.VideoModels
}

func (s *Server) anyVisibleVideoModel(accountID string) bool {
	for _, m := range s.videoModels() {
		if m.AllowsAccount(accountID) {
			return true
		}
	}
	return false
}

func (s *Server) matchVideoModel(model string) (config.RouterBackendVideoModelConfig, bool) {
	if config.IsPoolModelID(model) {
		return config.RouterBackendVideoModelConfig{}, false
	}
	want := config.StripMalibuModelPrefix(model)
	if want == "" {
		return config.RouterBackendVideoModelConfig{}, false
	}
	for _, m := range s.videoModels() {
		if m.ID == want {
			return m, true
		}
		for _, a := range m.Aliases {
			if strings.ToLower(strings.TrimSpace(a)) == want {
				return m, true
			}
		}
	}
	return config.RouterBackendVideoModelConfig{}, false
}

func (s *Server) matchVideoModelForAccount(model, accountID string) (config.RouterBackendVideoModelConfig, bool) {
	m, ok := s.matchVideoModel(model)
	if !ok || !m.AllowsAccount(accountID) {
		return config.RouterBackendVideoModelConfig{}, false
	}
	return m, true
}

// videoModelBase is the upstream base URL a model's jobs are created at.
func (s *Server) videoModelBase(m config.RouterBackendVideoModelConfig) string {
	if strings.TrimSpace(m.BaseURL) != "" {
		return config.NormalizeVideoBaseURL(m.BaseURL)
	}
	return config.NormalizeVideoBaseURL(s.routerBackend.cfg.BaseURL)
}

// videoUpstreamKey returns the API key for a job's upstream base: the key of
// any configured video model at that base. A job stays bound to the upstream
// it was created at, so renaming or removing its model does not strand it;
// only removing every model at that base does.
func (s *Server) videoUpstreamKey(base string) (string, bool) {
	base = config.NormalizeVideoBaseURL(base)
	if base == "" {
		return "", false
	}
	for _, m := range s.videoModels() {
		if s.videoModelBase(m) != base {
			continue
		}
		if strings.TrimSpace(m.BaseURL) != "" {
			return m.APIKey, true
		}
		return s.routerBackend.cfg.APIKey, true
	}
	if s.routerBackend != nil {
		if retained := s.routerBackend.retainedVideoKeys.Load(); retained != nil {
			if e, ok := (*retained)[base]; ok {
				if e.expiresAt.IsZero() || s.now().UTC().Before(e.expiresAt) {
					return e.apiKey, true
				}
			}
		}
	}
	return "", false
}

// ---- buyer-facing object -------------------------------------------------

type videoErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type videoObject struct {
	ID          string          `json:"id"`
	Object      string          `json:"object"`
	Model       string          `json:"model"`
	Status      string          `json:"status"`
	Progress    int             `json:"progress"`
	CreatedAt   int64           `json:"created_at"`
	CompletedAt *int64          `json:"completed_at"`
	ExpiresAt   *int64          `json:"expires_at"`
	Seconds     string          `json:"seconds"`
	Size        string          `json:"size"`
	Error       *videoErrorBody `json:"error"`
}

var videoErrorMessages = map[string]string{
	"video_generation_failed": "Video generation failed; you were not charged",
	"video_request_rejected":  "Invalid request (for example content policy). Please check your parameters and try again. You were not charged",
	"video_timed_out":         "Video generation timed out; you were not charged",
	"video_upstream_error":    "Video generation could not be started; you were not charged",
	"video_upstream_lost":     "The video job expired before it could be delivered; you were not charged",
	"video_billing_failed":    "Video billing could not confirm the charge, so the video was not delivered; you were not charged",
	// Upstream refusals of an end frame (videoUpstreamBadRequest).
	"end_reference_not_supported": "This model cannot take end_reference with these inputs; some models need input_reference with it. You were not charged",
	"video_frame_rejected":        "The video service could not use the supplied frame images; try different images. You were not charged",
	"video_end_frame_unavailable": "End frames are temporarily unavailable for this model; text-to-video still works. You were not charged",
	// Input video clips (video-to-video).
	"video_input_unavailable":       "Input videos are temporarily unavailable for this model. You were not charged",
	"video_input_duration_mismatch": "The video service measured the input video as longer than its billed length; re-export the clip and try again. You were not charged",
	"video_input_rejected":          "The video service could not use the supplied input video; try a different clip. You were not charged",
	"video_input_not_offered":       "Editing this input video is not available for this model and size right now. You were not charged",
}

// videoBuyerStatus is the status a buyer sees. A decided refund shows as
// its end state at once (nothing is delivered either way); a decided charge
// stays in_progress until the coordinator confirms it.
func videoBuyerStatus(j storage.VideoJob) string {
	if !storage.VideoJobOpen(j.Status) {
		return j.Status
	}
	switch j.CloseOutcome {
	case "cancelled":
		return storage.VideoStatusCancelled
	case "failed", "timed_out":
		return storage.VideoStatusFailed
	case "succeeded":
		return storage.VideoStatusInProgress
	}
	return j.Status
}

func videoObjectFor(j storage.VideoJob) videoObject {
	o := videoObject{
		ID: j.JobID, Object: "video", Model: j.Model, Status: videoBuyerStatus(j), Progress: j.Progress,
		CreatedAt: j.CreatedAt.Unix(), Seconds: strconv.FormatInt(j.Seconds, 10), Size: j.Size,
	}
	switch o.Status {
	case storage.VideoStatusCompleted:
		o.Progress = 100
		if !j.CompletedAt.IsZero() {
			v := j.CompletedAt.Unix()
			o.CompletedAt = &v
		}
		if !j.ExpiresAt.IsZero() {
			v := j.ExpiresAt.Unix()
			o.ExpiresAt = &v
		}
	case storage.VideoStatusFailed:
		code := j.ErrorCode
		if videoErrorMessages[code] == "" {
			code = "video_generation_failed"
		}
		o.Error = &videoErrorBody{Code: code, Message: videoErrorMessages[code]}
		o.Progress = 0
	case storage.VideoStatusCancelled:
		o.Progress = 0
	}
	return o
}

func writeVideoObject(w http.ResponseWriter, status int, j storage.VideoJob) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, videoObjectFor(j))
}

func writeVideoDeleted(w http.ResponseWriter, id string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "video.deleted", "deleted": true})
}

func writeVideoStoreUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "server_error", "video_store_unavailable", "Video jobs are temporarily unavailable; retry shortly")
}

// ---- routing -------------------------------------------------------------

// handleVideos serves POST /v1/videos (create) and GET /v1/videos (list).
func (s *Server) handleVideos(w http.ResponseWriter, r *http.Request) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	vs, ok := s.videoStore()
	if !ok || !s.anyVisibleVideoModel(validation.AccountID) && r.Method == http.MethodPost {
		writeError(w, http.StatusNotFound, "invalid_request_error", "video_model_not_found", "No video generation models are available")
		return
	}
	if !s.admitChatStart(w, r, validation.AccountID) {
		return
	}
	if r.Method == http.MethodGet {
		s.listVideos(w, r, vs, validation.AccountID)
		return
	}
	s.createVideo(w, r, vs, validation)
}

// handleVideoByID serves GET /v1/videos/{id}, GET /v1/videos/{id}/content,
// POST /v1/videos/{id}/cancel and DELETE /v1/videos/{id}.
func (s *Server) handleVideoByID(w http.ResponseWriter, r *http.Request) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	rest := strings.TrimPrefix(r.URL.Path, "/v1/videos/")
	id, action, _ := strings.Cut(rest, "/")
	var allowed string
	switch {
	case action == "" && (r.Method == http.MethodGet || r.Method == http.MethodDelete):
	case action == "content" && r.Method == http.MethodGet:
	case action == "cancel" && r.Method == http.MethodPost:
	case action == "":
		allowed = "GET, DELETE"
	case action == "content":
		allowed = "GET"
	case action == "cancel":
		allowed = "POST"
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if allowed != "" {
		w.Header().Set("Allow", allowed)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if !s.admitChatStart(w, r, validation.AccountID) {
		return
	}
	vs, ok := s.videoStore()
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "video_not_found", "No such video job")
		return
	}
	job, found := s.loadOwnVideo(w, r.Context(), vs, id, validation.AccountID)
	if !found {
		return
	}
	switch {
	case action == "content":
		s.serveVideoContent(w, r, job)
	case action == "cancel":
		s.cancelVideo(w, r, vs, job)
	case r.Method == http.MethodDelete:
		s.deleteVideo(w, r, vs, job)
	default:
		writeVideoObject(w, http.StatusOK, job)
	}
}

// loadOwnVideo answers 404 for an unknown id and for another account's job
// alike, so ids cannot be probed across accounts.
func (s *Server) loadOwnVideo(w http.ResponseWriter, ctx context.Context, vs videoJobStore, id, accountID string) (storage.VideoJob, bool) {
	if !videoJobIDRE.MatchString(id) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "video_not_found", "No such video job")
		return storage.VideoJob{}, false
	}
	job, err := vs.GetVideoJob(ctx, id)
	if errors.Is(err, storage.ErrNotFound) || err == nil && job.AccountID != accountID {
		writeError(w, http.StatusNotFound, "invalid_request_error", "video_not_found", "No such video job")
		return storage.VideoJob{}, false
	}
	if err != nil {
		writeVideoStoreUnavailable(w)
		return storage.VideoJob{}, false
	}
	return job, true
}

func (s *Server) listVideos(w http.ResponseWriter, r *http.Request, vs videoJobStore, accountID string) {
	q := r.URL.Query()
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > videoListMaxLimit {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", fmt.Sprintf("limit must be an integer in [1, %d]", videoListMaxLimit))
			return
		}
		limit = n
	}
	if o := q.Get("order"); o != "" && o != "desc" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "order must be desc")
		return
	}
	after := q.Get("after")
	if after != "" && !videoJobIDRE.MatchString(after) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "after must be a video id")
		return
	}
	jobs, err := vs.ListVideoJobs(r.Context(), accountID, after, limit+1)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "after must be one of your video ids")
		return
	}
	if err != nil {
		writeVideoStoreUnavailable(w)
		return
	}
	more := len(jobs) > limit
	if more {
		jobs = jobs[:limit]
	}
	data := make([]videoObject, 0, len(jobs))
	for _, j := range jobs {
		data = append(data, videoObjectFor(j))
	}
	out := map[string]any{"object": "list", "data": data, "has_more": more, "first_id": nil, "last_id": nil}
	if len(data) > 0 {
		out["first_id"], out["last_id"] = data[0].ID, data[len(data)-1].ID
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// ---- create --------------------------------------------------------------

type videoRequest struct {
	model   config.RouterBackendVideoModelConfig
	prompt  string
	seconds int
	size    string
	// ref is the held start frame, or nil; endRef the held end frame, or
	// nil. createVideo owns both: they are released on every path except a
	// successful upstream create.
	ref    *inputRefHandle
	endRef *inputRefHandle
	// clip is the held input video clip, or nil (owned like ref), and
	// clipDuration its measured duration; seconds is then the billed
	// ceil(clipDuration).
	clip         *inputRefHandle
	clipDuration time.Duration
	// clipAt is when the clip was reserved.
	clipAt time.Time
	// accountID keys the relay buyer reference; empty sends none.
	accountID string
}

func (s *Server) createVideo(w http.ResponseWriter, r *http.Request, vs videoJobStore, validation storage.KeyValidation) {
	if !s.refuseMediaTrustTier(w, r, &validation) {
		return
	}
	mode, modeOK := requestedPrivacyMode(r)
	if !modeOK || len(r.Header.Values(privacyClassHeader)) > 0 {
		mode = ""
	}
	if ref := s.routedLaneRefusalFor(r, validation.AccountID, mode, validation.PrivacyRequired); ref != nil {
		writeError(w, ref.status, ref.typ, ref.code, ref.msg)
		return
	}
	if r.ContentLength > s.videoCreateMaxDeclared(r, validation.AccountID) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if s.imageDrain.isDraining() {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_backend_busy", "The gateway is restarting; retry shortly")
		return
	}
	if s.rejectUnfundedMediaAccount(w, r, validation.AccountID, validation.QuotaClass) {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(videoCreateReadTimeout))
	// A refused create may leave body bytes unread: do not reuse the
	// connection. Removed again once the body is fully parsed.
	w.Header().Set("Connection", "close")
	// beforeFrame runs once a frame part's model is known and before any
	// memory is reserved for it: the cheap per-key and per-account gates,
	// so a request that would be refused anyway never holds frame memory.
	beforeFrame := func(m config.RouterBackendVideoModelConfig) *imageRequestError {
		if ok, _, _ := s.enforceKeyAllowedModelFor(w, r, &validation, m.ID); !ok {
			return &imageRequestError{written: true}
		}
		if s.mediaRefusalBudgetSpent(validation.AccountID) {
			return &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "rate_limited", msg: "Too many refused or cancelled video requests; retry in a minute"}
		}
		acct, all, err := vs.CountOpenVideoJobs(r.Context(), validation.AccountID)
		if err != nil {
			return &imageRequestError{status: http.StatusServiceUnavailable, typ: "server_error", code: "video_store_unavailable", msg: "Video jobs are temporarily unavailable; retry shortly"}
		}
		if acct >= s.routerBackend.cfg.VideoActivePerAccount() || all >= s.routerBackend.cfg.VideoActiveJobs() {
			return &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Too many video jobs in progress; retry when one finishes"}
		}
		created, cancelled, err := vs.CountRecentVideoJobs(r.Context(), validation.AccountID, s.now().UTC().Add(-time.Hour))
		if err != nil {
			return &imageRequestError{status: http.StatusServiceUnavailable, typ: "server_error", code: "video_store_unavailable", msg: "Video jobs are temporarily unavailable; retry shortly"}
		}
		if created >= s.routerBackend.cfg.VideoCreatesPerHour() || cancelled >= videoCancelsPerHour {
			return &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "rate_limited", msg: "Too many video jobs created or cancelled in the last hour; retry later"}
		}
		return nil
	}
	req, reqErr := s.parseVideoCreate(w, r, validation.AccountID, beforeFrame)
	if reqErr != nil {
		if !reqErr.written {
			reqErr.write(w)
		}
		return
	}
	// The body is parsed; a short deadline (not none) bounds net/http's
	// drain of any bytes a client declared but never sent.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(videoCreateDrainTimeout))
	w.Header().Del("Connection")
	// Held frames are dropped on every path but a successful upstream
	// create, which hands them to the job.
	// clipCool is whether a clip that does not become a job cools the
	// account down: a refusal of the buyer's request does (key, limits,
	// a refused admit, an upstream 4xx), a fault on this side does not
	// (store, journal or billing unavailable, an upstream 5xx).
	keepRef, clipCool := false, true
	defer func() {
		if !keepRef {
			s.inputRefs.release(req.ref)
			s.inputRefs.release(req.endRef)
			s.inputClips.release(req.clip)
			if req.clip != nil && clipCool {
				s.coolDownRefusedClip(validation.AccountID, req.clipAt)
			}
		}
	}()

	// SPEC-005 §2.1e.3: media request ids are minted here, never taken
	// from the caller.
	if ok, _, _ := s.enforceKeyAllowedModelFor(w, r, &validation, req.model.ID); !ok {
		return
	}
	requestID := "vid_" + newUUID()
	w.Header().Set("X-Request-ID", requestID)
	admitReq := mediaBillingAdmitRequest{
		AccountID: validation.AccountID, RequestID: requestID, Model: req.model.ID, Kind: "video",
		Size: req.size, Units: int64(req.seconds), Funding: "auto", KeyID: validation.KeyID,
	}
	if berr := s.cachedMediaRefusal(admitReq); berr != nil {
		writeVideoBillingError(w, berr)
		return
	}
	if s.mediaRefusalBudgetSpent(validation.AccountID) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many refused or cancelled video requests; retry in a minute")
		return
	}
	now := s.now().UTC()
	perAccount, total := s.routerBackend.cfg.VideoActivePerAccount(), s.routerBackend.cfg.VideoActiveJobs()
	acct, all, err := vs.CountOpenVideoJobs(r.Context(), validation.AccountID)
	if err != nil {
		clipCool = false
		writeVideoStoreUnavailable(w)
		return
	}
	if acct >= perAccount || all >= total {
		clipCool = acct >= perAccount
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Too many video jobs in progress; retry when one finishes")
		return
	}
	created, cancelled, err := vs.CountRecentVideoJobs(r.Context(), validation.AccountID, now.Add(-time.Hour))
	if err != nil {
		clipCool = false
		writeVideoStoreUnavailable(w)
		return
	}
	if created >= s.routerBackend.cfg.VideoCreatesPerHour() || cancelled >= videoCancelsPerHour {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many video jobs created or cancelled in the last hour; retry later")
		return
	}
	untrack := s.trackMediaJob(requestID)
	defer untrack()
	if !s.mediaJournalHasRoom() {
		clipCool = false
		slog.Error("settlement journal is near its byte cap; refusing new media jobs so chat and routed settlement keep their journal",
			"account_id", validation.AccountID, "request_id", requestID)
		writeVideoBillingError(w, mediaBillingUnavailable())
		return
	}
	if err := s.writeMediaAdmitEffect(admitReq); err != nil {
		clipCool = false
		slog.Error("media admit journal write failed; refusing the video job before admission",
			"account_id", validation.AccountID, "request_id", requestID, "error", err)
		writeVideoBillingError(w, mediaBillingUnavailable())
		return
	}
	var hold mediaBillingHold
	if berr := s.callMediaBillingRetrying(r.Context(), mediaBillingAdmitPath, admitReq, &hold, mediaBillingRetryWaits); berr != nil {
		if berr.status == http.StatusPaymentRequired && validation.AccountID != "" {
			s.maybeProbeAccountFundingAsync(validation.AccountID)
		}
		if mediaAdmitRefusalIsFinal(berr.coordinatorCode) {
			s.sealMediaAdmitRefused(validation.AccountID, requestID)
			s.rememberMediaRefusal(admitReq, berr)
		}
		s.countMediaRefusal(validation.AccountID)
		clipCool = berr.status < http.StatusInternalServerError
		writeVideoBillingError(w, berr)
		return
	}
	if strings.TrimSpace(hold.HoldID) == "" || hold.Status != "active" || hold.MaxUnits != int64(req.seconds) {
		clipCool = false
		if hold.HoldID != "" && hold.Status == "active" {
			s.closeMediaHold(r.Context(), validation.AccountID, requestID, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: "failed"})
		}
		writeVideoBillingError(w, mediaBillingUnavailable())
		return
	}

	// The row is written before the upstream create: from here on it is
	// the job's durable state, and the creating request holds its lease.
	now = s.now().UTC()
	deadline := now.Add(time.Duration(req.model.Timeout()) * time.Second)
	if reap, err := time.Parse(time.RFC3339Nano, hold.ReapAfter); err == nil && reap.Add(-videoReapMargin).Before(deadline) {
		deadline = reap.Add(-videoReapMargin)
	}
	base := s.videoModelBase(req.model)
	job := storage.VideoJob{
		JobID: "video_" + strings.ReplaceAll(newUUID(), "-", ""), AccountID: validation.AccountID, KeyID: validation.KeyID,
		RequestID: requestID, HoldID: hold.HoldID, Model: req.model.ID, Size: req.size, Seconds: int64(req.seconds),
		UpstreamBase: base, Status: storage.VideoStatusQueued, CreatedAt: now, DeadlineAt: deadline,
		NextPollAt: now.Add(videoCreateGrace), LeaseOwner: s.videoOwner(), LeaseUntil: now.Add(videoCreateGrace), UpdatedAt: now,
	}
	ctx := context.WithoutCancel(r.Context())
	inserted, err := vs.InsertVideoJob(ctx, job, perAccount, total)
	if err != nil || !inserted {
		clipCool = false
		s.closeMediaHold(ctx, validation.AccountID, requestID, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: "failed"})
		if err != nil {
			slog.Error("video job row write failed; the hold was refunded", "account_id", validation.AccountID, "request_id", requestID, "error", err)
			writeError(w, http.StatusServiceUnavailable, "server_error", "video_store_unavailable", "Video jobs are temporarily unavailable; retry shortly. You were not charged")
			return
		}
		s.countMediaRefusal(validation.AccountID)
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Too many video jobs in progress; retry when one finishes. You were not charged")
		return
	}

	// The fully synced row is the job's durable record from here on.
	s.sealMediaAdmit(validation.AccountID, requestID)
	// Bound to the job before the upstream create, so a cancel that lands
	// while the create runs drops the frame with the job.
	if req.ref != nil {
		s.inputRefs.bind(req.ref, job.JobID)
	}
	if req.endRef != nil {
		s.inputRefs.bind(req.endRef, job.JobID)
	}
	if req.clip != nil {
		s.inputClips.bind(req.clip, job.JobID)
	}

	createTimeout := videoUpstreamCreateTimeout
	if req.clip != nil {
		createTimeout = videoClipCreateTimeout
	}
	upCtx, cancelUp := context.WithTimeout(ctx, createTimeout)
	stopAbort := context.AfterFunc(s.imageDrain.aborted(), cancelUp)
	createdUp, upErr := s.createUpstreamVideo(upCtx, req, base)
	stopAbort()
	cancelUp()
	if upErr != nil {
		// Whether or not the upstream made a job, the buyer gets no id
		// for it: refund. A refused create counts toward the account's
		// refusal budget, like a refused admit.
		s.countMediaRefusal(validation.AccountID)
		clipCool = upstreamRefusedClip(upErr.status)
		s.decideVideoClose(ctx, vs, &job, "failed", upErr.code)
		writeError(w, upErr.status, upErr.typ, upErr.code, upErr.msg)
		return
	}
	// The upstream made the job: whatever happens to the row now is not
	// a refusal of the clip.
	clipCool = false
	next := job
	next.UpstreamID = createdUp.id
	next.Status = createdUp.status
	next.Progress = createdUp.progress
	next.NextPollAt = s.now().UTC().Add(videoPollFast)
	next.LeaseOwner, next.LeaseUntil = "", time.Time{}
	ok, err := vs.UpdateVideoJob(ctx, next)
	if err == nil && ok {
		// The job owns its frames now; each is dropped when the job's
		// close is decided, after its TTL, or after its fetch cap.
		keepRef = true
		next.Version++
		writeVideoObject(w, http.StatusOK, next)
		return
	}
	// The row changed under us (the buyer found it in flight and cancelled
	// it) or could not be written: the upstream job is abandoned either way,
	// and the row is refunded (by the cancel, or by the poller after
	// videoCreateGrace). An id another job already holds is never deleted:
	// it is that job's.
	if !errors.Is(err, storage.ErrVideoUpstreamTaken) {
		s.deleteUpstreamVideo(ctx, base, createdUp.id)
	}
	if fresh, ferr := vs.GetVideoJob(ctx, job.JobID); ferr == nil && fresh.CloseOutcome == "cancelled" {
		writeVideoObject(w, http.StatusOK, fresh)
		return
	}
	slog.Error("video job upstream id write failed; the job will be refunded",
		"account_id", validation.AccountID, "request_id", requestID, "job_id", job.JobID, "error", err)
	writeError(w, http.StatusServiceUnavailable, "server_error", "video_store_unavailable", "Video jobs are temporarily unavailable; retry shortly. You will not be charged")
}

func writeVideoBillingError(w http.ResponseWriter, berr *mediaBillingError) {
	status, typ, code, msg := berr.status, berr.typ, berr.code, berr.msg
	switch code {
	case "media_model_unpriced":
		msg = "This video model and size has no active price"
	case "media_billing_unsupported":
		msg = "Account billing mode is unsupported for video generation"
	case "media_billing_unavailable":
		msg = "Video billing is temporarily unavailable; retry shortly"
	case "insufficient_balance", "key_budget_exceeded", "allowance_exhausted":
		status, typ, code, msg = buyerBalanceRefusal(code, "video generation")
	}
	writeError(w, status, typ, code, msg)
}

// videoCreateBody is the accepted JSON. Unknown fields are refused so a
// misspelled option never silently changes the price.
type videoCreateBody struct {
	Model   string          `json:"model"`
	Prompt  string          `json:"prompt"`
	Seconds json.RawMessage `json:"seconds"`
	Size    *string         `json:"size"`
	User    *string         `json:"user"`
}

// videoCreateMaxDeclared is the largest Content-Length a create may
// declare: a frame plus its form fields when some model takes start frames
// and the body is multipart (two frames when some model also takes end
// frames), else the plain create limit. The body itself starts at the
// plain limit either way (createBodyLimit).
func (s *Server) videoCreateMaxDeclared(r *http.Request, accountID string) int64 {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		// A clip is never combined with frames, so the largest create is
		// the larger of a clip and two frames.
		if s.anyVideoInputEnabledForAccount(accountID) {
			clip := s.routerBackend.cfg.VideoInputClipBytes() + inputRefMultipartOverhead
			if s.anyVideoEndReferenceEnabledForAccount(accountID) {
				return max(clip, 2*config.MaxVideoInputReferenceBytes+inputRefMultipartOverhead)
			}
			return max(clip, config.MaxVideoInputReferenceBytes+inputRefMultipartOverhead)
		}
		if s.anyVideoEndReferenceEnabledForAccount(accountID) {
			return 2*config.MaxVideoInputReferenceBytes + inputRefMultipartOverhead
		}
		if s.anyVideoInputReferenceEnabledForAccount(accountID) {
			return config.MaxVideoInputReferenceBytes + inputRefMultipartOverhead
		}
	}
	return videoCreateMaxBody
}

func createTooLarge() *imageRequestError {
	return &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: "Request body too large"}
}

func (s *Server) parseVideoCreate(w http.ResponseWriter, r *http.Request, accountID string, beforeFrame func(config.RouterBackendVideoModelConfig) *imageRequestError) (out videoRequest, reqErr *imageRequestError) {
	// One byte over the plain limit, so a body of exactly the limit still
	// reads to its end (createBodyLimit fails the read at its limit).
	body := &createBodyLimit{r: r.Body, limit: videoCreateMaxBody + 1}
	r.Body = body
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var model, prompt, seconds string
	var size *string
	var ref, endRef, clip *inputRefHandle
	var clipDuration time.Duration
	var clipAt time.Time
	defer func() {
		if reqErr != nil && (ref != nil || endRef != nil || clip != nil) {
			s.inputRefs.release(ref)
			s.inputRefs.release(endRef)
			s.inputClips.release(clip)
			if clip != nil {
				// A clip read that ends without an accepted clip cools
				// the account down (a broken-off read already did).
				s.coolDownRefusedClip(accountID, clipAt)
			}
			// A request that reserved frame memory and then failed counts
			// toward the account's refusal budget, so slots cannot be
			// held by failing uploads for free.
			s.countMediaRefusal(accountID)
		}
	}()
	switch ct {
	case "application/json":
		var b videoCreateBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		bad := badImageRequest("request body must be one JSON object with model, prompt, and optional seconds and size")
		if err := dec.Decode(&b); err != nil {
			if errors.Is(err, errCreateBodyTooLarge) {
				return videoRequest{}, createTooLarge()
			}
			return videoRequest{}, bad
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return videoRequest{}, bad
		}
		model, prompt, size = b.Model, b.Prompt, b.Size
		if len(b.Seconds) > 0 && string(b.Seconds) != "null" {
			var n json.Number
			if err := json.Unmarshal(b.Seconds, &n); err != nil {
				var str string
				if json.Unmarshal(b.Seconds, &str) != nil {
					return videoRequest{}, badImageRequest("seconds must be a whole number of seconds")
				}
				n = json.Number(strings.TrimSpace(str))
			}
			seconds = n.String()
			if seconds == "" {
				return videoRequest{}, badImageRequest("seconds must be a whole number of seconds")
			}
		}
	case "multipart/form-data":
		// Parts are read straight into memory, never through
		// ParseMultipartForm, which spills large parts to disk.
		mr, err := r.MultipartReader()
		if err != nil {
			return videoRequest{}, badImageRequest("request body must be multipart form fields model, prompt, and optional seconds, size and input_reference")
		}
		seen := map[string]bool{}
		textBytes := 0
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				if errors.Is(err, errCreateBodyTooLarge) {
					return videoRequest{}, createTooLarge()
				}
				return videoRequest{}, badImageRequest("request body must be multipart form fields model, prompt, and optional seconds, size and input_reference")
			}
			name := part.FormName()
			if name == "" {
				_ = part.Close()
				return videoRequest{}, badImageRequest("multipart parts must be named form fields")
			}
			if seen[name] {
				_ = part.Close()
				return videoRequest{}, badImageRequest(name + " must be sent once")
			}
			seen[name] = true
			if name == "input_video" {
				// Everything that can refuse the clip runs before memory is
				// reserved for it, so the clip must follow the model field.
				m, ok := s.matchVideoModelForAccount(model, accountID)
				switch {
				case !s.anyVideoInputEnabledForAccount(accountID):
					return videoRequest{}, badImageRequest("input_video is not supported for this model")
				case strings.TrimSpace(model) == "":
					return videoRequest{}, badImageRequest("send the model field before input_video")
				case !ok:
					return videoRequest{}, &imageRequestError{status: http.StatusNotFound, typ: "invalid_request_error", code: "video_model_not_found", msg: "Unknown video model"}
				case !s.videoInputEnabled(m):
					return videoRequest{}, badImageRequest("input_video is not supported for this model")
				case ref != nil || endRef != nil:
					return videoRequest{}, badImageRequest("input_video cannot be combined with input_reference or end_reference")
				case s.videoClipRefused(m, accountID):
					return videoRequest{}, videoInputUnavailable()
				}
				if beforeFrame != nil {
					if perr := beforeFrame(m); perr != nil {
						return videoRequest{}, perr
					}
				}
				clipAt = s.now().UTC()
				h, d, perr := s.readInputClip(w, r, part, body, accountID)
				// Owned by the parse from here on: the deferred release
				// drops it on any error.
				clip = h
				if perr != nil {
					return videoRequest{}, perr
				}
				clipDuration = d
				body.limit = body.read + inputRefMultipartOverhead
				continue
			}
			if part.FileName() != "" || name == "input_reference" || name == "end_reference" {
				if name != "input_reference" && name != "end_reference" {
					_ = part.Close()
					return videoRequest{}, badImageRequest("file fields are not accepted")
				}
				isEnd := name == "end_reference"
				// Everything that can refuse the frame runs before memory is
				// reserved for it, so the frame must follow the model field.
				m, ok := s.matchVideoModelForAccount(model, accountID)
				switch {
				case !s.anyVideoInputReferenceEnabledForAccount(accountID):
					return videoRequest{}, badImageRequest(name + " is not supported for this model")
				case strings.TrimSpace(model) == "":
					return videoRequest{}, badImageRequest("send the model field before " + name)
				case !ok:
					return videoRequest{}, &imageRequestError{status: http.StatusNotFound, typ: "invalid_request_error", code: "video_model_not_found", msg: "Unknown video model"}
				case !s.videoInputReferenceEnabled(m):
					return videoRequest{}, badImageRequest(name + " is not supported for this model")
				case isEnd && !s.videoEndReferenceEnabled(m):
					return videoRequest{}, badImageRequest("end_reference is not supported for this model")
				case clip != nil:
					return videoRequest{}, badImageRequest("input_video cannot be combined with input_reference or end_reference")
				case s.videoStartFrameRefused(m, accountID):
					return videoRequest{}, videoStartFrameUnavailable()
				}
				// Each frame is reserved only once the other frame (if any)
				// is stored, so a create never reads two frames at a time;
				// the first frame's reservation has already shrunk to its
				// chunks. The per-key and per-account gates run once.
				if beforeFrame != nil && ref == nil && endRef == nil {
					if perr := beforeFrame(m); perr != nil {
						return videoRequest{}, perr
					}
				}
				// Only a model that takes end frames lets an account hold a
				// start and an end frame for each of its jobs.
				maxFrames := inputRefPerAccount
				if s.videoEndReferenceEnabled(m) {
					maxFrames = inputRefPerAccountEndFrames
				}
				h := s.inputRefs.reserveFor(accountID, s.routerBackend.cfg.VideoInputReferenceTotalBytes(), s.now().UTC(), maxFrames)
				if h == nil {
					return videoRequest{}, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Too many video frames are being processed; retry shortly"}
				}
				// Owned by the parse from here on: the deferred release
				// drops it on any error.
				if isEnd {
					endRef = h
				} else {
					ref = h
				}
				// Only now may the body grow past the plain create limit.
				body.raiseBy(config.MaxVideoInputReferenceBytes + inputRefMultipartOverhead)
				_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(inputRefReadTimeout))
				chunks, _, tooLarge, rerr := readInputRefChunks(part)
				_ = part.Close()
				if tooLarge {
					return videoRequest{}, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: fmt.Sprintf("%s must be at most %d MB", name, config.MaxVideoInputReferenceBytes>>20)}
				}
				if rerr != nil {
					return videoRequest{}, badImageRequest("request body must be multipart form fields model, prompt, and optional seconds, size and input_reference")
				}
				if len(chunks) == 0 {
					return videoRequest{}, badImageRequest(name + " must not be empty")
				}
				ctype, fw, fh, frame, ferr := sniffStartFrame(chunks)
				if errors.Is(ferr, errFrameAnimated) {
					return videoRequest{}, badImageRequest(name + " must be a still PNG, JPEG or WebP image")
				}
				if ferr != nil {
					return videoRequest{}, badImageRequest(name + " must be a valid PNG, JPEG or WebP image")
				}
				if dim := s.routerBackend.cfg.VideoInputReferenceDimension(); fw > dim || fh > dim {
					return videoRequest{}, badImageRequest(fmt.Sprintf("%s must be at most %dx%d pixels", name, dim, dim))
				}
				// Only the validated image is stored and served.
				s.inputRefs.store(h, frame, ctype)
				// The stored frame holds only its chunks; the rest of the
				// body is back to the form-field allowance.
				body.limit = body.read + inputRefMultipartOverhead
				continue
			}
			raw, rerr := io.ReadAll(io.LimitReader(part, videoCreateMaxBody+1))
			_ = part.Close()
			textBytes += len(raw)
			if errors.Is(rerr, errCreateBodyTooLarge) {
				return videoRequest{}, createTooLarge()
			}
			if rerr != nil || len(raw) > videoCreateMaxBody || textBytes > videoCreateMaxBody {
				return videoRequest{}, badImageRequest("multipart text fields are too large")
			}
			v := string(raw)
			switch name {
			case "model":
				model = v
			case "prompt":
				prompt = v
			case "seconds":
				seconds = strings.TrimSpace(v)
			case "size":
				sz := v
				size = &sz
			case "user":
			default:
				return videoRequest{}, badImageRequest("unknown field " + strconv.Quote(name))
			}
		}
	default:
		return videoRequest{}, &imageRequestError{status: http.StatusUnsupportedMediaType, typ: "invalid_request_error", code: "unsupported_media_type", msg: "Content-Type must be application/json or multipart/form-data"}
	}
	m, ok := s.matchVideoModelForAccount(model, accountID)
	if !ok {
		return videoRequest{}, &imageRequestError{status: http.StatusNotFound, typ: "invalid_request_error", code: "video_model_not_found", msg: "Unknown video model"}
	}
	if !utf8.ValidString(prompt) {
		return videoRequest{}, badImageRequest("prompt must be valid UTF-8 text")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" || len(prompt) > videoPromptMaxBytes {
		return videoRequest{}, badImageRequest(fmt.Sprintf("prompt is required and at most %d bytes of UTF-8 text", videoPromptMaxBytes))
	}
	if safetyErr := checkMediaLegalSafetyFloor(prompt); safetyErr != nil {
		return videoRequest{}, safetyErr
	}
	if ref != nil && !s.videoInputReferenceEnabled(m) {
		return videoRequest{}, badImageRequest("input_reference is not supported for this model")
	}
	if endRef != nil && !s.videoEndReferenceEnabled(m) {
		return videoRequest{}, badImageRequest("end_reference is not supported for this model")
	}
	if (ref != nil || endRef != nil) && s.videoStartFrameRefused(m, accountID) {
		return videoRequest{}, videoStartFrameUnavailable()
	}
	if clip != nil && !s.videoInputEnabled(m) {
		return videoRequest{}, badImageRequest("input_video is not supported for this model")
	}
	if clip != nil && s.videoClipRefused(m, accountID) {
		return videoRequest{}, videoInputUnavailable()
	}
	if clip == nil && m.VideoInput {
		// A video-to-video model edits a clip; refuse before billing.
		return videoRequest{}, badImageRequest("input_video is required for this model")
	}
	out = videoRequest{model: m, prompt: prompt, seconds: m.Seconds[0], size: m.Sizes[0], ref: ref, endRef: endRef, accountID: accountID}
	if clip != nil {
		// The billed length is the measured clip's, never the client's: a
		// seconds field must match it or be omitted.
		billed := clipBilledSeconds(clipDuration)
		if seconds != "" {
			if n, err := strconv.Atoi(seconds); err != nil || int64(n) != billed {
				return videoRequest{}, badImageRequest(fmt.Sprintf("seconds must be omitted or match the input video's length (%d)", billed))
			}
		}
		if billed > int64(config.MaxVideoModelSeconds) || !m.HasSeconds(int(billed)) {
			return videoRequest{}, clipLengthRefusal(m, billed, clipDuration)
		}
		out.seconds = int(billed)
		out.clip, out.clipDuration, out.clipAt = clip, clipDuration, clipAt
	} else if seconds != "" {
		n, err := strconv.Atoi(seconds)
		if err != nil || !m.HasSeconds(n) {
			return videoRequest{}, badImageRequest("seconds must be one of " + joinInts(m.Seconds))
		}
		out.seconds = n
	}
	if size != nil {
		out.size = config.NormalizeImageToken(*size)
		if !m.HasSize(out.size) {
			return videoRequest{}, badImageRequest("size must be one of " + strings.Join(m.Sizes, ", "))
		}
	}
	return out, nil
}

func joinInts(v []int) string {
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

// ---- upstream ------------------------------------------------------------

type upstreamVideo struct {
	id        string
	status    string
	progress  int
	expiresAt time.Time
	// completedAt is the upstream's completion time, if it reports one.
	completedAt time.Time
}

type upstreamVideoBody struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Progress  *int   `json:"progress"`
	ExpiresAt *int64 `json:"expires_at"`
	// CompletedAt anchors content_ttl_s when the upstream reports it.
	CompletedAt *int64 `json:"completed_at"`
}

func (u upstreamVideoBody) parse() (upstreamVideo, bool) {
	if !videoUpstreamIDRE.MatchString(u.ID) {
		return upstreamVideo{}, false
	}
	out := upstreamVideo{id: u.ID, status: u.Status}
	if u.Progress != nil {
		out.progress = min(max(*u.Progress, 0), 99)
	}
	if u.ExpiresAt != nil && *u.ExpiresAt > 0 {
		out.expiresAt = time.Unix(*u.ExpiresAt, 0).UTC()
	}
	if u.CompletedAt != nil && *u.CompletedAt > 0 {
		out.completedAt = time.Unix(*u.CompletedAt, 0).UTC()
	}
	return out, true
}

func videoUpstreamClient() *http.Client {
	return &http.Client{Transport: videoUpstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// videoCreateClient is the client for an upstream create: one that carries
// an input clip may wait up to videoClipCreateTimeout for its response.
func videoCreateClient(hasClip bool) *http.Client {
	if !hasClip {
		return videoUpstreamClient()
	}
	return &http.Client{Transport: videoClipUpstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// upstreamRefusedClip is whether a failed upstream create was the
// upstream refusing the buyer's clip or request (400), which cools the
// account down for clips. Its other answers (429 busy, 502, 503) are
// not the buyer's doing.
func upstreamRefusedClip(status int) bool { return status == http.StatusBadRequest }

// createUpstreamVideo sends the rebuilt create; only the upstream id and
// status are kept from the answer.
func (s *Server) createUpstreamVideo(ctx context.Context, req videoRequest, baseURL string) (upstreamVideo, *imageRequestError) {
	apiKey, ok := s.videoUpstreamKey(baseURL)
	if !ok {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	// A start or end frame never goes to a relay without the buyer
	// reference.
	hasFrame := req.ref != nil || req.endRef != nil
	if hasFrame && s.videoStartFrameRefused(req.model, req.accountID) {
		return upstreamVideo{}, videoStartFrameUnavailable()
	}
	// An end frame is sent only for a model that takes one (the parse
	// refused it otherwise; this keeps the upstream create fail-closed).
	if req.endRef != nil && !s.videoEndReferenceEnabled(req.model) {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	// An input clip goes only to a model that takes one, never with
	// frames, and never to a relay without the buyer reference.
	if req.clip != nil {
		if hasFrame || !s.videoInputEnabled(req.model) {
			return upstreamVideo{}, videoUpstreamFailed()
		}
		if s.videoClipRefused(req.model, req.accountID) {
			return upstreamVideo{}, videoInputUnavailable()
		}
	}
	var body bytes.Buffer
	contentType := ""
	if hasFrame && req.model.InputReferenceModeOrDefault() == config.InputReferenceModeMetadataContent {
		// The upstream takes the frames as URLs inside metadata.content.
		content := make([]any, 0, 2)
		if req.ref != nil {
			content = append(content, map[string]any{
				"type": "image_url", "image_url": map[string]any{"url": s.inputRefURL(req.ref)}, "role": "first_frame",
			})
		}
		if req.endRef != nil {
			content = append(content, map[string]any{
				"type": "image_url", "image_url": map[string]any{"url": s.inputRefURL(req.endRef)}, "role": "last_frame",
			})
		}
		payload := map[string]any{
			"model": req.model.UpstreamID, "prompt": req.prompt,
			"seconds": strconv.Itoa(req.seconds), "size": req.size,
			"metadata": map[string]any{"content": content},
		}
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			return upstreamVideo{}, videoUpstreamFailed()
		}
		contentType = "application/json"
	} else {
		mw := multipart.NewWriter(&body)
		fields := [][2]string{{"model", req.model.UpstreamID}, {"prompt", req.prompt}, {"seconds", strconv.Itoa(req.seconds)}, {"size", req.size}}
		if req.ref != nil {
			fields = append(fields, [2]string{"input_reference", s.inputRefURL(req.ref)})
		}
		if req.endRef != nil {
			fields = append(fields, [2]string{"end_reference", s.inputRefURL(req.endRef)})
		}
		if req.clip != nil {
			// seconds is the billed ceil of the measured clip; the
			// upstream matches the output to the clip and checks the
			// real length against seconds before it submits.
			fields = append(fields, [2]string{"input_video", s.inputRefURL(req.clip)})
		}
		for _, kv := range fields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return upstreamVideo{}, videoUpstreamFailed()
			}
		}
		if err := mw.Close(); err != nil {
			return upstreamVideo{}, videoUpstreamFailed()
		}
		contentType = mw.FormDataContentType()
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/videos", &body)
	if err != nil {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	hreq.Header.Set("Authorization", "Bearer "+apiKey)
	hreq.Header.Set("Content-Type", contentType)
	hreq.Header.Set("Accept", "application/json")
	s.setVideoBuyerRef(hreq.Header, baseURL, req.accountID)
	resp, err := videoCreateClient(req.clip != nil).Do(hreq)
	if err != nil {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, videoUpstreamBody+1))
	if err != nil || len(raw) > videoUpstreamBody {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return upstreamVideo{}, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Service is temporarily busy. Please try again shortly. You were not charged"}
	case resp.StatusCode == http.StatusBadRequest:
		return upstreamVideo{}, videoUpstreamBadRequest(raw, req.clip != nil)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return upstreamVideo{}, videoUpstreamFailed()
	}
	var b upstreamVideoBody
	if json.Unmarshal(raw, &b) != nil {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	v, ok := b.parse()
	if !ok {
		return upstreamVideo{}, videoUpstreamFailed()
	}
	// Whatever the upstream reports, the job is not done until the poller
	// has seen it complete and the charge is confirmed.
	if v.status != storage.VideoStatusInProgress {
		v.status = storage.VideoStatusQueued
	}
	return v, nil
}

// videoStartFrameUnavailable refuses a start frame for a model whose relay
// buyer reference is not configured; text-to-video still works.
func videoStartFrameUnavailable() *imageRequestError {
	return &imageRequestError{status: http.StatusServiceUnavailable, typ: "server_error", code: "video_start_frame_unavailable", msg: "Start frames are temporarily unavailable for this model; text-to-video still works. You were not charged"}
}

// videoUpstreamBadRequest maps an upstream 400 to the buyer error. Only
// the upstream's error code is read, never its message, and only the
// end-frame codes (and, for a create that carried an input clip, the clip
// codes) get their own answer; every other 400 stays the generic
// video_request_rejected.
func videoUpstreamBadRequest(raw []byte, hasClip bool) *imageRequestError {
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &b)
	switch b.Error.Code {
	case "video_end_frame_not_supported":
		// No upstream route takes this frame combination right now, for
		// example an end frame alone where a start frame is required.
		return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "end_reference_not_supported", msg: videoErrorMessages["end_reference_not_supported"]}
	case "video_end_frame_rejected", "video_frame_rejected":
		return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "video_frame_rejected", msg: videoErrorMessages["video_frame_rejected"]}
	case "video_end_frame_host_not_allowed":
		// The upstream refuses this gateway's frame URLs: an operator
		// setting, not the buyer's request.
		return &imageRequestError{status: http.StatusServiceUnavailable, typ: "server_error", code: "video_end_frame_unavailable", msg: videoErrorMessages["video_end_frame_unavailable"]}
	}
	if hasClip {
		switch b.Error.Code {
		case "video_input_duration_mismatch":
			return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "video_input_duration_mismatch", msg: videoErrorMessages["video_input_duration_mismatch"]}
		case "video_input_rejected":
			return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "video_input_rejected", msg: videoErrorMessages["video_input_rejected"]}
		case "video_input_host_not_allowed":
			// The upstream refuses this gateway's clip URLs: an operator
			// setting, not the buyer's request.
			return videoInputUnavailable()
		case "video_variant_not_offered":
			return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "video_input_not_offered", msg: videoErrorMessages["video_input_not_offered"]}
		}
	}
	return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "video_request_rejected", msg: videoErrorMessages["video_request_rejected"]}
}

func videoUpstreamFailed() *imageRequestError {
	return &imageRequestError{status: http.StatusBadGateway, typ: "server_error", code: "video_upstream_error", msg: videoErrorMessages["video_upstream_error"]}
}

// pollUpstreamVideo reads the upstream job. gone reports an upstream that
// answered that it does not know the job; err is any other failure.
func (s *Server) pollUpstreamVideo(ctx context.Context, baseURL, apiKey, upstreamID string) (v upstreamVideo, gone bool, err error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/videos/"+url.PathEscape(upstreamID), nil)
	if err != nil {
		return upstreamVideo{}, false, err
	}
	hreq.Header.Set("Authorization", "Bearer "+apiKey)
	hreq.Header.Set("Accept", "application/json")
	resp, err := videoUpstreamClient().Do(hreq)
	if err != nil {
		return upstreamVideo{}, false, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, videoUpstreamBody+1))
	if err != nil || len(raw) > videoUpstreamBody {
		return upstreamVideo{}, false, errors.New("upstream video answer unreadable")
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return upstreamVideo{}, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return upstreamVideo{}, false, fmt.Errorf("upstream video status %d", resp.StatusCode)
	}
	var b upstreamVideoBody
	if json.Unmarshal(raw, &b) != nil {
		return upstreamVideo{}, false, errors.New("upstream video answer malformed")
	}
	v, ok := b.parse()
	if !ok || v.id != upstreamID {
		return upstreamVideo{}, false, errors.New("upstream video answer for another job")
	}
	return v, false, nil
}

// deleteUpstreamVideo asks the upstream to stop (or drop) a job. It is best
// effort, with its own deadline: billing never depends on it.
func (s *Server) deleteUpstreamVideo(ctx context.Context, baseURL, upstreamID string) {
	apiKey, ok := s.videoUpstreamKey(baseURL)
	if !ok || !videoUpstreamIDRE.MatchString(upstreamID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), videoDeleteUpstreamDeadline)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodDelete, baseURL+"/v1/videos/"+url.PathEscape(upstreamID), nil)
	if err != nil {
		return
	}
	hreq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := videoUpstreamClient().Do(hreq)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, videoUpstreamBody))
	_ = resp.Body.Close()
}

// ---- billing close -------------------------------------------------------

// decideVideoClose records a close outcome on the row (once; a row whose
// outcome is already decided keeps it) and then tries to confirm it. It
// reports false when another writer changed the row first.
func (s *Server) decideVideoClose(ctx context.Context, vs videoJobStore, j *storage.VideoJob, outcome, errCode string) bool {
	// A decided job no longer needs its start frame or input clip.
	s.inputRefs.evictJob(j.JobID)
	s.inputClips.evictJob(j.JobID)
	if j.CloseOutcome != "" {
		s.confirmVideoClose(ctx, vs, j)
		return true
	}
	now := s.now().UTC()
	next := *j
	next.CloseOutcome, next.ErrorCode = outcome, errCode
	// updated_at is the decision time while the close is pending (only
	// the decision writes it), which the metrics and cancel counts use.
	next.NextPollAt, next.UpdatedAt = now.Add(videoCloseRetry), now
	next.LeaseOwner, next.LeaseUntil = s.videoOwner(), now.Add(videoLease)
	if outcome == "succeeded" {
		next.CompletedAt = now
		next.Progress = 100
		next.ErrorCode = ""
	}
	ok, err := vs.UpdateVideoJob(ctx, next)
	if err != nil || !ok {
		if err != nil {
			slog.Warn("video close decision not written; it will be decided again", "job_id", j.JobID, "error", err)
		}
		return false
	}
	next.Version++
	*j = next
	s.confirmVideoClose(ctx, vs, j)
	return true
}

// videoTerminalStatus is the end status for a confirmed close outcome.
func videoTerminalStatus(outcome string) string {
	switch outcome {
	case "succeeded":
		return storage.VideoStatusCompleted
	case "cancelled":
		return storage.VideoStatusCancelled
	}
	return storage.VideoStatusFailed
}

// confirmVideoClose sends the row's decided close and, once the coordinator
// confirms it (or reports the hold already closed), makes the row terminal.
// A charge is confirmed only for this hold, billing 1..seconds.
func (s *Server) confirmVideoClose(ctx context.Context, vs videoJobStore, j *storage.VideoJob) {
	if j.CloseOutcome == "" || !storage.VideoJobOpen(j.Status) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	charged := func(c mediaBillingCharge) bool {
		return c.HoldID == j.HoldID && c.Outcome == "succeeded" && c.BilledUnits >= 1 && c.BilledUnits <= j.Seconds
	}
	succeeded := mediaBillingCloseRequest{HoldID: j.HoldID, Outcome: "succeeded", DeliveredUnits: j.Seconds}
	req := succeeded
	if j.CloseOutcome != "succeeded" {
		req = mediaBillingCloseRequest{HoldID: j.HoldID, Outcome: j.CloseOutcome}
	}
	var charge mediaBillingCharge
	berr := s.callMediaBillingRetrying(ctx, mediaBillingClosePath, req, &charge, mediaBillingRetryWaits)
	final, errCode := "", j.ErrorCode
	switch {
	case j.CloseOutcome == "succeeded" && berr == nil && charged(charge):
		final = storage.VideoStatusCompleted
	case j.CloseOutcome != "succeeded" && berr == nil && charge.HoldID == j.HoldID && charge.Outcome == j.CloseOutcome:
		final = videoTerminalStatus(j.CloseOutcome)
	case berr == nil:
		// An answer that is not this close's line item (a proxy page, or
		// another hold) proves nothing: re-send it.
		slog.Warn("video close answered with another line item; it will be re-sent", "job_id", j.JobID, "hold_id", j.HoldID)
	case j.CloseOutcome != "succeeded" && berr.coordinatorCode == "media_hold_settled":
		// The hold is already closed. It may have been charged (a row
		// restored from an older state, or a charge whose decision was
		// lost): the identical succeeded close returns that stored line
		// item, and then the job is delivered. Otherwise it was refunded.
		var stored mediaBillingCharge
		serr := s.callMediaBillingRetrying(ctx, mediaBillingClosePath, succeeded, &stored, mediaBillingRetryWaits)
		switch {
		case serr == nil && charged(stored):
			final, errCode = storage.VideoStatusCompleted, ""
		case serr != nil && mediaCloseAnswerIsFinal(serr.coordinatorCode):
			final = videoTerminalStatus(j.CloseOutcome)
		}
	case j.CloseOutcome != "succeeded" && mediaCloseAnswerIsFinal(berr.coordinatorCode):
		// The hold is gone (not found, or another account's): nothing is
		// charged, which is what this close wanted.
		final = videoTerminalStatus(j.CloseOutcome)
	case mediaCloseAnswerIsFinal(berr.coordinatorCode):
		// A succeeded close on a hold closed some other way: nothing was
		// charged and nothing is delivered.
		slog.Warn("video hold already closed; not delivering", "job_id", j.JobID, "hold_id", j.HoldID, "code", berr.coordinatorCode)
		final, errCode = storage.VideoStatusFailed, "video_billing_failed"
	}
	if final == "" && j.CloseOutcome == "succeeded" && !j.ExpiresAt.IsZero() && !s.now().Before(j.ExpiresAt.Add(-videoExpiryMargin)) {
		// The charge is still unconfirmed and the content is about to
		// expire: ask for a refund instead. A confirmed refund ends the job
		// unbilled; media_hold_settled means the charge did land, which an
		// identical succeeded close then returns.
		var refund mediaBillingCharge
		berr = s.callMediaBillingRetrying(ctx, mediaBillingClosePath, mediaBillingCloseRequest{HoldID: j.HoldID, Outcome: "failed"}, &refund, mediaBillingRetryWaits)
		switch {
		case berr == nil && refund.HoldID == j.HoldID && refund.Outcome == "failed":
			final, errCode = storage.VideoStatusFailed, "video_upstream_lost"
		case berr != nil && berr.coordinatorCode == "media_hold_settled":
			var stored mediaBillingCharge
			if s.callMediaBillingRetrying(ctx, mediaBillingClosePath, succeeded, &stored, mediaBillingRetryWaits) == nil && charged(stored) {
				final = storage.VideoStatusCompleted
			}
		}
	}
	if final == "" {
		return // re-sent by the poller at NextPollAt
	}
	now := s.now().UTC()
	next := *j
	next.Status, next.ErrorCode = final, errCode
	next.LeaseOwner, next.LeaseUntil = "", time.Time{}
	next.UpdatedAt = now
	if final == storage.VideoStatusCompleted {
		// A refund decision that found the hold charged ends as the
		// charge it is.
		next.CloseOutcome = "succeeded"
		next.ErrorCode, next.Progress = "", 100
		if next.CompletedAt.IsZero() {
			next.CompletedAt = now
		}
	} else {
		next.Progress = 0
	}
	if ok, err := vs.UpdateVideoJob(ctx, next); err != nil || !ok {
		slog.Warn("video terminal state not written; the confirmed close will be re-sent", "job_id", j.JobID, "error", err)
		return
	}
	next.Version++
	*j = next
}

// ---- cancel, delete and content ------------------------------------------

// cancelOpenVideo decides a cancel for an open job and then stops the
// upstream. It reports the job as it ends up, and false when the job can no
// longer be cancelled because its charge is decided or done.
func (s *Server) cancelOpenVideo(ctx context.Context, vs videoJobStore, job storage.VideoJob) (storage.VideoJob, bool, error) {
	for attempt := 0; attempt < 3; attempt++ {
		switch {
		case job.Status == storage.VideoStatusCompleted || job.CloseOutcome == "succeeded":
			return job, false, nil
		case !storage.VideoJobOpen(job.Status) || job.CloseOutcome != "":
			return job, true, nil
		}
		// Decide first, then stop the upstream: a job that completed in
		// the meantime is never deleted after it was charged.
		if s.decideVideoClose(ctx, vs, &job, "cancelled", "") {
			// A hold found already charged ends completed: never delete it.
			if job.UpstreamID != "" && job.Status != storage.VideoStatusCompleted {
				s.deleteUpstreamVideo(ctx, job.UpstreamBase, job.UpstreamID)
			}
			return job, true, nil
		}
		fresh, err := vs.GetVideoJob(ctx, job.JobID)
		if err != nil {
			return job, false, err
		}
		job = fresh
	}
	return job, false, errors.New("video job kept changing")
}

func (s *Server) cancelVideo(w http.ResponseWriter, r *http.Request, vs videoJobStore, job storage.VideoJob) {
	job, ok, err := s.cancelOpenVideo(context.WithoutCancel(r.Context()), vs, job)
	switch {
	case err != nil:
		writeVideoStoreUnavailable(w)
	case !ok:
		writeError(w, http.StatusConflict, "invalid_request_error", "video_already_completed", "This video has already completed and cannot be cancelled")
	default:
		writeVideoObject(w, http.StatusOK, job)
	}
}

// deleteVideo serves DELETE /v1/videos/{id}: an open job is cancelled (a
// full refund); a completed job's content is deleted upstream and no longer
// served, with no billing change.
func (s *Server) deleteVideo(w http.ResponseWriter, r *http.Request, vs videoJobStore, job storage.VideoJob) {
	ctx := context.WithoutCancel(r.Context())
	if storage.VideoJobOpen(job.Status) {
		ended, ok, err := s.cancelOpenVideo(ctx, vs, job)
		switch {
		case err != nil:
			writeVideoStoreUnavailable(w)
			return
		case !ok:
			writeError(w, http.StatusConflict, "invalid_request_error", "video_not_ready", "This video is completing; delete it once it has completed")
			return
		}
		// The cancel can find the hold already charged and end the job
		// completed; its content is then deleted below like any other.
		job = ended
		if job.Status != storage.VideoStatusCompleted {
			writeVideoDeleted(w, job.JobID)
			return
		}
	}
	if job.Status == storage.VideoStatusCompleted {
		if err := vs.MarkVideoContentDeleted(ctx, job.JobID, s.now().UTC()); err != nil {
			writeVideoStoreUnavailable(w)
			return
		}
		s.deleteUpstreamVideo(ctx, job.UpstreamBase, job.UpstreamID)
	}
	writeVideoDeleted(w, job.JobID)
}

// serveVideoContent streams a completed job's content from the upstream it
// was created at. Nothing is stored or buffered by the gateway.
func (s *Server) serveVideoContent(w http.ResponseWriter, r *http.Request, job storage.VideoJob) {
	if job.Status != storage.VideoStatusCompleted {
		writeError(w, http.StatusConflict, "invalid_request_error", "video_not_ready", "This video has not completed")
		return
	}
	if !job.ExpiresAt.IsZero() && !s.now().Before(job.ExpiresAt) {
		writeError(w, http.StatusGone, "invalid_request_error", "video_expired", "This video's content has expired or was deleted")
		return
	}
	variant := r.URL.Query().Get("variant")
	if !videoVariants[variant] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "variant must be video, thumbnail or spritesheet")
		return
	}
	rng := r.Header.Get("Range")
	if rng != "" && (len(rng) > 64 || !videoRangeRE.MatchString(rng)) {
		writeError(w, http.StatusRequestedRangeNotSatisfiable, "invalid_request_error", "invalid_request", "Only a single bytes range is supported")
		return
	}
	apiKey, ok := s.videoUpstreamKey(job.UpstreamBase)
	if !ok || !videoUpstreamIDRE.MatchString(job.UpstreamID) {
		// The content exists upstream; this gateway has no credentials for
		// it (a configuration change). Retryable: never answer 410 for it.
		slog.Error("no configured video model for a completed job's upstream; content cannot be served", "job_id", job.JobID)
		writeError(w, http.StatusBadGateway, "server_error", "video_upstream_error", "The video could not be fetched; retry shortly")
		return
	}
	if !s.videoDownloads.acquireN(job.AccountID, videoDownloadsMax, videoDownloadsPerAccount) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Too many video downloads in progress; retry shortly")
		return
	}
	defer s.videoDownloads.release(job.AccountID)
	target := job.UpstreamBase + "/v1/videos/" + url.PathEscape(job.UpstreamID) + "/content"
	if variant != "" {
		target += "?variant=" + url.QueryEscape(variant)
	}
	// The overall bound also covers an upstream that stalls mid-body.
	dlCtx, cancelDl := context.WithTimeout(r.Context(), videoContentMaxDuration+time.Minute)
	defer cancelDl()
	hreq, err := http.NewRequestWithContext(withVideoTrustedHost(dlCtx, target), http.MethodGet, target, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "server_error", "video_upstream_error", "The video could not be fetched; retry shortly")
		return
	}
	hreq.Header.Set("Authorization", "Bearer "+apiKey)
	if rng != "" {
		hreq.Header.Set("Range", rng)
	}
	resp, err := videoContentClient().Do(hreq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "server_error", "video_upstream_error", "The video could not be fetched; retry shortly")
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusNotFound, http.StatusGone:
		writeError(w, http.StatusGone, "invalid_request_error", "video_expired", "This video's content is no longer available")
		return
	case http.StatusRequestedRangeNotSatisfiable:
		writeError(w, http.StatusRequestedRangeNotSatisfiable, "invalid_request_error", "invalid_request", "Requested range not satisfiable")
		return
	default:
		writeError(w, http.StatusBadGateway, "server_error", "video_upstream_error", "The video could not be fetched; retry shortly")
		return
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !videoContentTypes[ct] {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if n, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64); err == nil && n >= 0 && n <= videoContentMaxBytes {
		h.Set("Content-Length", strconv.FormatInt(n, 10))
	}
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if !videoContentRangeRE.MatchString(cr) {
			writeError(w, http.StatusBadGateway, "server_error", "video_upstream_error", "The video could not be fetched; retry shortly")
			return
		}
		h.Set("Content-Range", cr)
	}
	if resp.Header.Get("Accept-Ranges") == "bytes" {
		h.Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)
	if !copyVideoContent(w, resp.Body) {
		// Cut short: abort the connection so the client sees an incomplete
		// transfer rather than a clean end of a truncated file.
		panic(http.ErrAbortHandler)
	}
}

// copyVideoContent streams body to w with an idle write deadline re-armed
// per chunk, a minimum average rate after the first idle window, an overall
// bound, and the byte cap. It reports whether the whole body was sent.
func copyVideoContent(w http.ResponseWriter, body io.Reader) bool {
	rc := http.NewResponseController(w)
	buf := make([]byte, videoContentChunk)
	start := time.Now()
	var sent int64
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if sent+int64(n) > videoContentMaxBytes {
				return false
			}
			_ = rc.SetWriteDeadline(time.Now().Add(videoContentIdleTimeout))
			if _, err := w.Write(buf[:n]); err != nil {
				return false
			}
			sent += int64(n)
			elapsed := time.Since(start)
			if elapsed > videoContentMaxDuration ||
				elapsed > videoContentIdleTimeout && float64(sent) < elapsed.Seconds()*videoContentMinRate {
				return false
			}
		}
		if errors.Is(rerr, io.EOF) {
			_ = rc.Flush()
			return true
		}
		if rerr != nil {
			return false
		}
	}
}

// ---- poller --------------------------------------------------------------

// RunVideoPoller advances open video jobs until ctx ends. Every gateway
// sharing gateway.db runs one; leases keep a row with one poller at a time,
// and a stopped gateway's rows are picked up once their lease lapses.
func (s *Server) RunVideoPoller(ctx context.Context) {
	if _, ok := s.videoStore(); !ok {
		return
	}
	t := time.NewTicker(videoTick)
	defer t.Stop()
	for {
		s.PollVideoJobsOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PollVideoJobsOnce claims due jobs and advances each one step, a few at a
// time. It returns how many jobs it claimed.
func (s *Server) PollVideoJobsOnce(ctx context.Context) int {
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return 0
	}
	defer leave()
	vs, ok := s.videoStore()
	if !ok {
		return 0
	}
	now := s.now().UTC()
	s.inputRefs.sweep(now)
	s.inputClips.sweep(now)
	s.pruneVideoJobs(ctx, vs, now)
	// Jobs are advanced even without a configured video model: decided
	// closes are confirmed and deadlines applied without upstream
	// credentials; only polling needs them.
	// A read-only check first, so an idle gateway never takes the
	// gateway.db write lock just to find nothing.
	if due, err := vs.VideoJobsDue(ctx, now); err != nil || !due {
		return 0
	}
	jobs, err := vs.ClaimVideoJobs(ctx, s.videoOwner(), now, now.Add(videoLease), videoClaimBatch)
	if err != nil {
		slog.Warn("video job claim failed", "error", err)
		return 0
	}
	started := time.Now()
	work := make(chan *storage.VideoJob)
	var wg sync.WaitGroup
	for range min(videoPollWorkers, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				stepCtx, cancel := context.WithTimeout(ctx, videoStepTimeout)
				s.advanceVideoJob(stepCtx, vs, j)
				cancel()
			}
		}()
	}
	for i := range jobs {
		// Stop starting jobs at half the lease, so none runs on a lease a
		// peer may already have taken; the rest are claimed again later.
		if ctx.Err() != nil || time.Since(started) > videoLease/2 {
			break
		}
		work <- &jobs[i]
	}
	close(work)
	wg.Wait()
	return len(jobs)
}

func (s *Server) pruneVideoJobs(ctx context.Context, vs videoJobStore, now time.Time) {
	s.videoPruneMu.Lock()
	due := now.Sub(s.videoPrunedAt) >= videoPruneEvery
	if due {
		s.videoPrunedAt = now
	}
	s.videoPruneMu.Unlock()
	if !due {
		return
	}
	if n, err := vs.PruneVideoJobs(ctx, now.Add(-videoRetention)); err != nil {
		slog.Warn("video job prune failed", "error", err)
	} else if n > 0 {
		slog.Info("pruned terminal video jobs", "count", n)
	}
}

func (s *Server) advanceVideoJob(ctx context.Context, vs videoJobStore, j *storage.VideoJob) {
	now := s.now().UTC()
	write := func(next storage.VideoJob) {
		if ok, err := vs.UpdateVideoJob(ctx, next); err == nil && ok {
			next.Version++
			*j = next
		}
	}
	reschedule := func(after time.Duration) {
		next := *j
		next.NextPollAt = now.Add(after)
		write(next)
	}
	if j.CloseOutcome != "" {
		s.confirmVideoClose(ctx, vs, j)
		if storage.VideoJobOpen(j.Status) {
			reschedule(videoCloseRetry)
		}
		return
	}
	pastDeadline := !now.Before(j.DeadlineAt)
	timeOut := func() {
		if s.decideVideoClose(ctx, vs, j, "timed_out", "video_timed_out") && j.UpstreamID != "" && j.Status != storage.VideoStatusCompleted {
			s.deleteUpstreamVideo(ctx, j.UpstreamBase, j.UpstreamID)
		}
	}
	if j.UpstreamID == "" {
		if now.Sub(j.CreatedAt) < videoCreateGrace {
			reschedule(j.CreatedAt.Add(videoCreateGrace).Sub(now))
			return
		}
		s.decideVideoClose(ctx, vs, j, "failed", "video_upstream_error")
		return
	}
	apiKey, known := s.videoUpstreamKey(j.UpstreamBase)
	if !known {
		// A gateway with credentials may still poll it: refund only well
		// past the deadline (still inside the hold's reap margin).
		if !now.Before(j.DeadlineAt.Add(videoNoKeyGrace)) {
			slog.Error("video job's upstream has no configured model; refunding it past its deadline", "job_id", j.JobID)
			s.decideVideoClose(ctx, vs, j, "timed_out", "video_timed_out")
			return
		}
		// Release the lease so a gateway configured for this upstream can
		// take the job.
		next := *j
		next.NextPollAt, next.LeaseOwner, next.LeaseUntil = now.Add(videoPollSlow), "", time.Time{}
		write(next)
		return
	}
	// Poll before applying the deadline, so a backlogged poller never
	// refunds a job the upstream has finished.
	v, gone, err := s.pollUpstreamVideo(ctx, j.UpstreamBase, apiKey, j.UpstreamID)
	switch {
	case err != nil:
		if pastDeadline {
			timeOut()
			return
		}
		reschedule(videoPollSlow)
	case gone:
		next := *j
		next.UpstreamMisses++
		if next.UpstreamMisses >= videoMissesGone {
			*j = next
			s.decideVideoClose(ctx, vs, j, "failed", "video_upstream_lost")
			return
		}
		if pastDeadline {
			timeOut()
			return
		}
		next.NextPollAt = now.Add(videoPollSlow)
		write(next)
	case v.status == "completed":
		if v.expiresAt.IsZero() {
			// No upstream expiry: the model's content_ttl_s stands in for it,
			// counted from the upstream's completed_at when it reports one
			// (a fixed anchor, so a re-poll yields the same expiry) and
			// from when completion was observed otherwise. A completed_at in
			// the future is not trusted.
			ttl := 0
			if m, ok := s.matchVideoModel(j.Model); ok {
				ttl = m.ContentTTLSeconds
			} else if s.routerBackend != nil {
				if retained := s.routerBackend.retainedVideoTTL.Load(); retained != nil {
					if e, ok := (*retained)[j.Model]; ok && (e.expiresAt.IsZero() || now.Before(e.expiresAt)) {
						ttl = e.ttl
					}
				}
			}
			if ttl > 0 {
				anchor := now
				if !v.completedAt.IsZero() && !v.completedAt.After(now) {
					anchor = v.completedAt
				}
				v.expiresAt = anchor.Add(time.Duration(ttl) * time.Second).UTC()
			}
		}
		next := *j
		next.ExpiresAt, next.UpstreamMisses = v.expiresAt, 0
		*j = next
		if !v.expiresAt.IsZero() && v.expiresAt.Before(now.Add(videoExpiryMargin)) {
			// It would expire before the buyer could reasonably fetch it.
			s.decideVideoClose(ctx, vs, j, "failed", "video_upstream_lost")
			return
		}
		s.decideVideoClose(ctx, vs, j, "succeeded", "")
	case v.status == storage.VideoStatusQueued || v.status == storage.VideoStatusInProgress:
		if pastDeadline {
			timeOut()
			return
		}
		next := *j
		if v.status == storage.VideoStatusInProgress {
			next.Status = storage.VideoStatusInProgress
		}
		next.Progress = max(next.Progress, v.progress)
		next.UpstreamMisses = 0
		every := videoPollSlow
		if now.Sub(j.CreatedAt) < videoFastWindow {
			every = videoPollFast
		}
		next.NextPollAt = now.Add(every)
		next.LeaseUntil = now.Add(videoLease)
		write(next)
	default:
		// failed, cancelled, expired or anything else: the upstream will
		// not deliver this job.
		s.decideVideoClose(ctx, vs, j, "failed", "video_generation_failed")
	}
}

// videoMetricsPrometheus renders video job gauges for /metrics.
func (s *Server) videoMetricsPrometheus(ctx context.Context) string {
	vs, ok := s.videoStore()
	if !ok {
		return ""
	}
	st, err := vs.VideoJobStats(ctx, s.now().UTC())
	if err != nil {
		return ""
	}
	refBytes, refFrames := s.inputRefs.stats()
	clipBytes, clips := s.inputClips.stats()
	return fmt.Sprintf(`# HELP gateway_video_input_reference_bytes Memory reserved or held for video start frames.
# TYPE gateway_video_input_reference_bytes gauge
gateway_video_input_reference_bytes %d
# HELP gateway_video_input_reference_frames Video start frames reserved or held.
# TYPE gateway_video_input_reference_frames gauge
gateway_video_input_reference_frames %d
# HELP gateway_video_input_clip_bytes Memory reserved or held for video-to-video input clips.
# TYPE gateway_video_input_clip_bytes gauge
gateway_video_input_clip_bytes %d
# HELP gateway_video_input_clips Video-to-video input clips reserved or held.
# TYPE gateway_video_input_clips gauge
gateway_video_input_clips %d
# HELP gateway_video_jobs_open Video jobs not yet terminal.
# TYPE gateway_video_jobs_open gauge
gateway_video_jobs_open %d
# HELP gateway_video_jobs_close_pending Video jobs whose decided close is not confirmed yet.
# TYPE gateway_video_jobs_close_pending gauge
gateway_video_jobs_close_pending %d
# HELP gateway_video_jobs_oldest_close_pending_seconds Age of the oldest unconfirmed video close.
# TYPE gateway_video_jobs_oldest_close_pending_seconds gauge
gateway_video_jobs_oldest_close_pending_seconds %d
# HELP gateway_video_jobs_overdue_seconds How far the most overdue undecided video job is past its deadline.
# TYPE gateway_video_jobs_overdue_seconds gauge
gateway_video_jobs_overdue_seconds %d
`, refBytes, refFrames, clipBytes, clips, st.Open, st.PendingClose, int64(st.OldestPendingClose.Seconds()), int64(st.Overdue.Seconds()))
}

// videoPromptMaxBytes bounds a video prompt. Videos are priced per second of
// output, so the prompt length does not move the cost.
const videoPromptMaxBytes = 32000
