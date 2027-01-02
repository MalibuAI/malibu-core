package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // image.DecodeConfig for uploads
	_ "image/png"  // image.DecodeConfig for uploads
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-006 §5.12: routed image generation on POST /v1/images/generations and
// POST /v1/images/edits, billed per image through the coordinator media lane
// (SPEC-005 §2.1e). Images are returned inline as b64_json only, and only
// after the coordinator confirms a succeeded charge. Nothing is stored.

const (
	mediaBillingAdmitPath   = "/internal/media-billing/admit"
	mediaBillingClosePath   = "/internal/media-billing/close"
	mediaBillingChargesPath = "/internal/media-billing/charges"

	// imageGenerationsMaxBody bounds a JSON generations request.
	imageGenerationsMaxBody = 256 << 10
	// imageEditsMaxBody bounds a multipart edits request (images + mask).
	imageEditsMaxBody = 32 << 20
	// imageEditsMaxFiles bounds the input images of one edit, the mask
	// included. Images are priced per output image while an upstream may
	// also bill the inputs and the prompt, so both are kept small.
	imageEditsMaxFiles = 4
	// imagePromptMaxBytes bounds a prompt's UTF-8 length, for generations
	// and edits alike: a byte bound keeps multi-byte text from carrying
	// more tokens than plain text of the same length.
	imagePromptMaxBytes = 4000
	// imageUpstreamMaxBody bounds an upstream answer (16 inline images).
	// Worst-case memory is about image_max_concurrency x (edit input +
	// this + its re-encode).
	imageUpstreamMaxBody = 64 << 20
	// imageWriteTimeout bounds writing the delivered images.
	imageWriteTimeout = 2 * time.Minute
	// imageJobsPerAccount is the most concurrent image jobs one account may
	// hold; imageAccountCap keeps it a quarter of the instance cap so one
	// account can never fill every slot.
	imageJobsPerAccount = 4
	// imageBodyReadTimeout bounds reading a request body, so a slow upload
	// cannot hold a job slot for the server-wide read timeout.
	imageGenerationsReadTimeout = 10 * time.Second
	imageEditsReadTimeout       = 20 * time.Second
	// imageDrainReserve is how much of a SIGTERM drain is kept for aborted
	// jobs to close their holds and answer.
	imageDrainReserve = 10 * time.Second
	// mediaChargesMaxBody bounds the coordinator charges answer.
	mediaChargesMaxBody = 1 << 20
)

// imageJobLimiter caps concurrent image jobs per account and overall.
type imageJobLimiter struct {
	mu        sync.Mutex
	total     int
	byAccount map[string]int
}

func (l *imageJobLimiter) acquire(account string, globalCap int) bool {
	return l.acquireN(account, globalCap, imageAccountCap(globalCap))
}

// acquireN is acquire with an explicit per-account cap.
func (l *imageJobLimiter) acquireN(account string, globalCap, perAccount int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byAccount == nil {
		l.byAccount = map[string]int{}
	}
	if l.total >= max(globalCap, 1) || l.byAccount[account] >= max(perAccount, 1) {
		return false
	}
	l.total++
	l.byAccount[account]++
	return true
}

// imageAccountCap is the per-account share of an instance cap: a quarter of
// it, at least 1 and at most imageJobsPerAccount.
func imageAccountCap(globalCap int) int {
	return min(imageJobsPerAccount, max(1, globalCap/4))
}

// imageDrainState lets a SIGTERM drain end image jobs cleanly: no new job
// is admitted, and an upstream call still running near the drain deadline is
// aborted so its hold closes failed (refunded) while the process can still
// answer the buyer, instead of being cut off with the hold open.
type imageDrainState struct {
	once     sync.Once
	mu       sync.Mutex
	draining bool
	abort    context.Context
	cancel   context.CancelFunc
}

func (d *imageDrainState) init() {
	d.once.Do(func() { d.abort, d.cancel = context.WithCancel(context.Background()) })
}

func (d *imageDrainState) isDraining() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.draining
}

func (d *imageDrainState) aborted() context.Context {
	d.init()
	return d.abort
}

// BeginImageDrain is called on SIGTERM with the HTTP drain bound. It refuses
// new image jobs at once and aborts in-flight upstream calls with enough of
// the drain left to close their holds and answer.
func (s *Server) BeginImageDrain(drain time.Duration) {
	d := &s.imageDrain
	d.init()
	d.mu.Lock()
	if d.draining {
		d.mu.Unlock()
		return
	}
	d.draining = true
	d.mu.Unlock()
	reserve := min(imageDrainReserve, drain/2)
	time.AfterFunc(drain-reserve, d.cancel)
}

func (l *imageJobLimiter) release(account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.byAccount[account]--; l.byAccount[account] <= 0 {
		delete(l.byAccount, account)
	}
}

var imageUpstreamTransport = cloneTransportWithHeaderTimeout(time.Duration(config.MaxImageModelTimeoutSeconds) * time.Second)

// imageJob is one validated image request.
type imageJob struct {
	model          config.RouterBackendImageModelConfig
	edit           bool
	prompt         string
	n              int
	size           string
	quality        string
	outputFormat   string
	background     string
	moderation     string
	style          string
	images         []imageUpload
	mask           *imageUpload
	accountID      string
	keyID          string
	mediaRequestID string
}

type imageUpload struct {
	filename    string
	contentType string
	data        []byte
}

// imageRequestError is a buyer-facing validation refusal.
type imageRequestError struct {
	status int
	typ    string
	code   string
	msg    string
	// written means the response was already written.
	written bool
	// readErr is set when the request body could not be read. A timeout is
	// then written as 408 request_body_timeout instead of the fields above.
	readErr error
}

func (e *imageRequestError) write(w http.ResponseWriter) {
	if e.readErr != nil {
		writeRequestBodyReadErrorWith(w, writeError, e.readErr, e.code, e.msg)
		return
	}
	writeError(w, e.status, e.typ, e.code, e.msg)
}

func badImageRequest(msg string) *imageRequestError {
	return &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "invalid_request", msg: msg}
}

func (s *Server) imageModels() []config.RouterBackendImageModelConfig {
	if s.routerBackend == nil {
		return nil
	}
	return s.routerBackend.cfg.ImageModels
}

func (s *Server) anyVisibleImageModel(accountID string) bool {
	for _, m := range s.imageModels() {
		if m.AllowsAccount(accountID) {
			return true
		}
	}
	return false
}

func (s *Server) matchImageModel(model string) (config.RouterBackendImageModelConfig, bool) {
	if config.IsPoolModelID(model) {
		return config.RouterBackendImageModelConfig{}, false
	}
	want := config.StripMalibuModelPrefix(model)
	if want == "" {
		return config.RouterBackendImageModelConfig{}, false
	}
	for _, m := range s.imageModels() {
		if m.ID == want {
			return m, true
		}
		for _, a := range m.Aliases {
			if strings.ToLower(strings.TrimSpace(a)) == want {
				return m, true
			}
		}
	}
	return config.RouterBackendImageModelConfig{}, false
}

func (s *Server) matchImageModelForAccount(model, accountID string) (config.RouterBackendImageModelConfig, bool) {
	m, ok := s.matchImageModel(model)
	if !ok || !m.AllowsAccount(accountID) {
		return config.RouterBackendImageModelConfig{}, false
	}
	return m, true
}

func (s *Server) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	s.handleImages(w, r, false)
}

func (s *Server) handleImageEdits(w http.ResponseWriter, r *http.Request) {
	s.handleImages(w, r, true)
}

// mediaFundedTTL is how long a coordinator balance answer showing money is
// trusted for a prepaid account's image jobs.
const mediaFundedTTL = 60 * time.Second

// isUnfundedMediaAccount reports an instant-signup or prepaid-only account
// (keyless prepaid_* or wallet-only quota_class="prepaid") with no evidence
// of money. Such an account can only pay through its prepaid balance, so it
// could never pass the media admit; refusing it before the job slot and the
// journal keeps free/unfunded accounts from holding either. Evidence of money
// is only a coordinator balance answer, never the optimistic prepaid marker a
// payment attempt sets. The probe caches its own negative answers.
var errFundingProbeBusy = errors.New("funding probe busy")

func (s *Server) probeMediaFunded(ctx context.Context, accountID string) (bool, error) {
	funded, _, semSaturated := s.probePrepaidBalanceStatus(ctx, accountID)
	if semSaturated {
		return false, errFundingProbeBusy
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return funded, nil
}

func (s *Server) isUnfundedMediaAccount(ctx context.Context, accountID, knownQuotaClass string) (bool, error) {
	if isInstantSignupAccount(accountID) {
		if !s.isInstantSignupBounded(accountID) {
			return false, nil
		}
		funded, err := s.probeMediaFunded(ctx, accountID)
		return err == nil && !funded, err
	}
	prepaid, err := s.isPrepaidOnlyQuota(ctx, accountID, knownQuotaClass)
	if err != nil {
		return false, err
	}
	if prepaid {
		now := s.now()
		if v, ok := s.mediaFunded.Load(accountID); ok && now.Before(v.(time.Time)) {
			return false, nil
		}
		funded, err := s.probeMediaFunded(ctx, accountID)
		if err != nil {
			return false, err
		}
		if funded {
			s.clearMediaRefusals(accountID)
			s.mediaFunded.Store(accountID, now.Add(mediaFundedTTL))
			if s.mediaFundedStores.Add(1)%256 == 0 {
				s.mediaFunded.Range(func(k, v any) bool {
					if !now.Before(v.(time.Time)) {
						s.mediaFunded.CompareAndDelete(k, v)
					}
					return true
				})
			}
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

// rejectUnfundedMediaAccount refuses unfunded instant-signup or prepaid-only
// accounts before they hold job slots or write media journal records, failing
// closed on storage lookup errors or busy probe semaphores.
func (s *Server) rejectUnfundedMediaAccount(w http.ResponseWriter, r *http.Request, accountID, knownQuotaClass string) bool {
	unfunded, err := s.isUnfundedMediaAccount(r.Context(), accountID, knownQuotaClass)
	if errors.Is(err, errFundingProbeBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_backend_busy", "Balance verification busy; retry shortly")
		return true
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "storage_unavailable", "Could not load account quota class")
		return true
	}
	if unfunded {
		writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient balance. "+malibuPlansOffer+".")
		return true
	}
	return false
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request, edit bool) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if !s.anyVisibleImageModel(validation.AccountID) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "image_model_not_found", "No image generation models are available")
		return
	}
	// SPEC-006-R030 gates for every plaintext routed lane, before the body
	// is read: an invalid privacy header is refused like any non-pool mode.
	// Syncs &validation once if unsynced; downstream enforceKeyAllowedModelFor reuses it.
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
	maxBody := int64(imageGenerationsMaxBody)
	if edit {
		maxBody = imageEditsMaxBody
	}
	if r.ContentLength > maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	// An unfunded instant-signup account could never pass the media admit;
	// refuse it before it can hold a job slot with a slow upload.
	if s.imageDrain.isDraining() {
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_backend_busy", "The gateway is restarting; retry shortly")
		return
	}
	// Rate and concurrency admission come before any body bytes are held.
	if !s.admitChatStart(w, r, validation.AccountID) {
		return
	}
	// A funded instant account whose marker is stale is re-probed once (the
	// probe has its own per-account cooldown).
	if s.rejectUnfundedMediaAccount(w, r, validation.AccountID, validation.QuotaClass) {
		return
	}
	if !s.imageJobs.acquire(validation.AccountID, s.routerBackend.cfg.ImageJobConcurrency()) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Too many image jobs in progress; retry shortly")
		return
	}
	readTimeout := imageGenerationsReadTimeout
	if edit {
		readTimeout = imageEditsReadTimeout
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(readTimeout))
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { s.imageJobs.release(validation.AccountID) }) }
	defer release()
	// Uploads are held for the job: charge them to the process-wide image
	// body budget (body_budget.go) until the handler returns.
	// Images take API-key bearers only (requireBearer), never demo tokens.
	rawBody := r.Body
	bodyHold := s.imageBodyBudget.newHold(bodyBudgetKey(validation.AccountID, false))
	defer bodyHold.release()
	r.Body = bodyHold.reader(r.Body)
	var job imageJob
	var reqErr *imageRequestError
	if edit {
		job, reqErr = s.parseImageEdit(w, r, validation.AccountID)
	} else {
		job, reqErr = s.parseImageGeneration(w, r, rawBody, validation.AccountID, bodyHold)
	}
	if reqErr != nil && bodyHold.refused {
		writeGatewayBusy(w)
		return
	}
	if reqErr != nil {
		// Keep the read deadline and drop the connection, so an unread
		// remainder can never be trickled in without a deadline.
		w.Header().Set("Connection", "close")
		reqErr.write(w)
		return
	}
	// Consume any remainder (bounded by the body limit and the deadline),
	// then clear the deadline so it can never cancel the request context
	// while the job runs (as oversize_body.go does).
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		if bodyHold.refused {
			writeGatewayBusy(w)
			return
		}
		w.Header().Set("Connection", "close")
		badImageRequest("request body could not be read").write(w)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	job.accountID = validation.AccountID
	job.keyID = validation.KeyID
	if ok, _, _ := s.enforceKeyAllowedModelFor(w, r, &validation, job.model.ID); !ok {
		release()
		return
	}
	// SPEC-005 §2.1e.3: media request ids are minted here, in their own
	// namespace, never taken from the caller.
	job.mediaRequestID = "img_" + newUUID()
	w.Header().Set("X-Request-ID", job.mediaRequestID)
	s.runImageJob(w, r, job, release)
}

// imageGenerationBody is the accepted generations JSON. Unknown fields are
// refused so a misspelled option never silently changes the price.
type imageGenerationBody struct {
	Model             string  `json:"model"`
	Prompt            string  `json:"prompt"`
	N                 *int    `json:"n"`
	Size              *string `json:"size"`
	Quality           *string `json:"quality"`
	ResponseFormat    *string `json:"response_format"`
	OutputFormat      *string `json:"output_format"`
	OutputCompression *int    `json:"output_compression"`
	Background        *string `json:"background"`
	Moderation        *string `json:"moderation"`
	Style             *string `json:"style"`
	User              *string `json:"user"`
}

func (s *Server) parseImageGeneration(w http.ResponseWriter, r *http.Request, rawBody io.Reader, accountID string, bodyHold *budgetHold) (imageJob, *imageRequestError) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, imageGenerationsMaxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			if bodyHold == nil || !bodyHold.refused {
				drainOversizeRequestBody(w, rawBody, imageGenerationsMaxBody+1)
			}
			return imageJob{}, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: "Request body too large"}
		}
		reqErr := badImageRequest("request body could not be read")
		reqErr.readErr = err
		return imageJob{}, reqErr
	}
	var body imageGenerationBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return imageJob{}, badImageRequest("Request body must be a JSON object with supported image fields")
	}
	if dec.More() {
		return imageJob{}, badImageRequest("Request body must be a single JSON object")
	}
	if body.OutputCompression != nil {
		return imageJob{}, badImageRequest("output_compression is not supported")
	}
	fields := imageFields{
		model: body.Model, prompt: body.Prompt, n: body.N, size: body.Size, quality: body.Quality,
		responseFormat: body.ResponseFormat, outputFormat: body.OutputFormat, background: body.Background,
		moderation: body.Moderation, style: body.Style,
	}
	return s.buildImageJob(fields, false, accountID)
}

type imageFields struct {
	model, prompt                                                              string
	n                                                                          *int
	size, quality, responseFormat, outputFormat, background, moderation, style *string
}

var (
	imageOutputFormats = map[string]bool{"png": true, "jpeg": true, "webp": true}
	imageBackgrounds   = map[string]bool{"auto": true, "transparent": true, "opaque": true}
	imageModerations   = map[string]bool{"auto": true, "low": true}
	imageStyles        = map[string]bool{"vivid": true, "natural": true}
)

func optionalImageToken(v *string, allowed map[string]bool, name string) (string, *imageRequestError) {
	if v == nil {
		return "", nil
	}
	t := config.NormalizeImageToken(*v)
	if !allowed[t] {
		return "", badImageRequest(fmt.Sprintf("%s is not supported: %q", name, *v))
	}
	return t, nil
}

func (s *Server) buildImageJob(f imageFields, edit bool, accountID string) (imageJob, *imageRequestError) {
	model, ok := s.matchImageModelForAccount(f.model, accountID)
	if !ok {
		return imageJob{}, &imageRequestError{status: http.StatusNotFound, typ: "invalid_request_error", code: "image_model_not_found", msg: "Unknown image model"}
	}
	if edit && !model.Edits {
		return imageJob{}, &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "image_edits_unsupported", msg: "This model does not support image edits"}
	}
	if !utf8.ValidString(f.prompt) {
		return imageJob{}, badImageRequest("prompt must be valid UTF-8 text")
	}
	prompt := strings.TrimSpace(f.prompt)
	if prompt == "" {
		return imageJob{}, badImageRequest("prompt is required")
	}
	if len(prompt) > imagePromptMaxBytes {
		return imageJob{}, badImageRequest(fmt.Sprintf("prompt must be at most %d bytes of UTF-8 text", imagePromptMaxBytes))
	}
	if safetyErr := checkMediaLegalSafetyFloor(prompt); safetyErr != nil {
		return imageJob{}, safetyErr
	}
	job := imageJob{model: model, edit: edit, prompt: prompt, n: 1, size: model.Sizes[0], quality: model.Qualities[0]}
	if f.n != nil {
		job.n = *f.n
	}
	if job.n < 1 || job.n > model.MaxImages {
		return imageJob{}, badImageRequest(fmt.Sprintf("n must be in [1, %d] for this model", model.MaxImages))
	}
	if f.size != nil {
		job.size = config.NormalizeImageToken(*f.size)
		if !model.HasSize(job.size) {
			return imageJob{}, badImageRequest(fmt.Sprintf("size %q is not supported; use one of %s", *f.size, strings.Join(model.Sizes, ", ")))
		}
	}
	if f.quality != nil {
		job.quality = config.NormalizeImageToken(*f.quality)
		if !model.HasQuality(job.quality) {
			return imageJob{}, badImageRequest(fmt.Sprintf("quality %q is not supported; use one of %s", *f.quality, strings.Join(model.Qualities, ", ")))
		}
	}
	if f.responseFormat != nil {
		switch config.NormalizeImageToken(*f.responseFormat) {
		case "b64_json":
		case "url":
			return imageJob{}, &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "image_url_delivery_unsupported", msg: "response_format \"url\" is not available yet; use \"b64_json\""}
		default:
			return imageJob{}, badImageRequest("response_format must be \"b64_json\"")
		}
	}
	var reqErr *imageRequestError
	if job.outputFormat, reqErr = optionalImageToken(f.outputFormat, imageOutputFormats, "output_format"); reqErr != nil {
		return imageJob{}, reqErr
	}
	if job.background, reqErr = optionalImageToken(f.background, imageBackgrounds, "background"); reqErr != nil {
		return imageJob{}, reqErr
	}
	if job.moderation, reqErr = optionalImageToken(f.moderation, imageModerations, "moderation"); reqErr != nil {
		return imageJob{}, reqErr
	}
	if job.style, reqErr = optionalImageToken(f.style, imageStyles, "style"); reqErr != nil {
		return imageJob{}, reqErr
	}
	return job, nil
}

func (s *Server) parseImageEdit(w http.ResponseWriter, r *http.Request, accountID string) (imageJob, *imageRequestError) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return imageJob{}, badImageRequest("image edits must be sent as multipart/form-data")
	}
	mr := multipart.NewReader(http.MaxBytesReader(w, r.Body, imageEditsMaxBody), params["boundary"])
	var f imageFields
	var images []imageUpload
	var mask *imageUpload
	str := func(v string) *string { return &v }
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return imageJob{}, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: "Request body too large"}
			}
			return imageJob{}, badImageRequest("multipart body is malformed")
		}
		name := part.FormName()
		data, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return imageJob{}, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: "Request body too large"}
			}
			return imageJob{}, badImageRequest("multipart body is malformed")
		}
		switch name {
		case "image", "image[]":
			if len(images)+maskCount(mask) >= imageEditsMaxFiles {
				return imageJob{}, badImageRequest(fmt.Sprintf("at most %d input images, the mask included, are allowed", imageEditsMaxFiles))
			}
			up, reqErr := imageUploadFromPart(data)
			if reqErr != nil {
				return imageJob{}, reqErr
			}
			images = append(images, up)
		case "mask":
			if mask != nil {
				return imageJob{}, badImageRequest("only one mask is allowed")
			}
			if len(images) >= imageEditsMaxFiles {
				return imageJob{}, badImageRequest(fmt.Sprintf("at most %d input images, the mask included, are allowed", imageEditsMaxFiles))
			}
			up, reqErr := imageUploadFromPart(data)
			if reqErr != nil {
				return imageJob{}, reqErr
			}
			mask = &up
		case "model":
			f.model = string(data)
		case "prompt":
			f.prompt = string(data)
		case "n":
			n, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				return imageJob{}, badImageRequest("n must be an integer")
			}
			f.n = &n
		case "size":
			f.size = str(string(data))
		case "quality":
			f.quality = str(string(data))
		case "response_format":
			f.responseFormat = str(string(data))
		case "output_format":
			f.outputFormat = str(string(data))
		case "background":
			f.background = str(string(data))
		case "moderation":
			f.moderation = str(string(data))
		case "user":
		default:
			return imageJob{}, badImageRequest(fmt.Sprintf("unsupported field %q", name))
		}
	}
	if len(images) == 0 {
		return imageJob{}, badImageRequest("at least one image is required")
	}
	job, reqErr := s.buildImageJob(f, true, accountID)
	if reqErr != nil {
		return imageJob{}, reqErr
	}
	job.images, job.mask = images, mask
	return job, nil
}

func imageUploadFromPart(data []byte) (imageUpload, *imageRequestError) {
	if len(data) == 0 {
		return imageUpload{}, badImageRequest("uploaded images must not be empty")
	}
	ct, ok := sniffImage(data)
	if !ok {
		return imageUpload{}, badImageRequest("uploaded images must be valid PNG, JPEG or WebP images")
	}
	name := "image"
	switch ct {
	case "image/png":
		name += ".png"
	case "image/jpeg":
		name += ".jpg"
	case "image/webp":
		name += ".webp"
	}
	return imageUpload{filename: name, contentType: ct, data: data}, nil
}

// sniffImage accepts PNG and JPEG only when their header decodes, and WebP
// only with a well-formed RIFF/WEBP container and a known first chunk.
func sniffImage(data []byte) (string, bool) {
	ct := http.DetectContentType(data)
	switch ct {
	case "image/png", "image/jpeg":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		return ct, err == nil && cfg.Width > 0 && cfg.Height > 0
	case "image/webp":
		if len(data) < 16 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			return "", false
		}
		switch string(data[12:16]) {
		case "VP8 ", "VP8L", "VP8X":
			return ct, true
		}
	}
	return "", false
}

// Media billing wire types (coordinator/internal/mediabilling).
type mediaBillingAdmitRequest struct {
	AccountID string `json:"account_id"`
	RequestID string `json:"request_id"`
	Model     string `json:"model"`
	Kind      string `json:"kind"`
	Size      string `json:"size"`
	Quality   string `json:"quality"`
	Units     int64  `json:"units"`
	Funding   string `json:"funding"`
	KeyID     string `json:"key_id,omitempty"`
}

type mediaBillingHold struct {
	HoldID       string `json:"hold_id"`
	Status       string `json:"status"`
	MaxUnits     int64  `json:"max_units"`
	BoundCredits int64  `json:"bound_credits"`
	// ReapAfter is when the coordinator's stale-hold reaper refunds the
	// hold (RFC 3339); video jobs end well before it.
	ReapAfter string `json:"reap_after"`
}

type mediaBillingCloseRequest struct {
	HoldID         string `json:"hold_id"`
	Outcome        string `json:"outcome"`
	DeliveredUnits int64  `json:"delivered_units"`
}

type mediaBillingCharge struct {
	HoldID      string `json:"hold_id"`
	Outcome     string `json:"outcome"`
	BilledUnits int64  `json:"billed_units"`
}

// mediaBillingError is a coordinator refusal mapped to the buyer answer.
type mediaBillingError struct {
	status          int
	typ, code, msg  string
	coordinatorCode string
	// sent is true when an admit was journaled and sent but gave no hold.
	sent bool
}

func mediaBillingUnavailable() *mediaBillingError {
	return &mediaBillingError{status: http.StatusServiceUnavailable, typ: "server_error", code: "media_billing_unavailable", msg: "Image billing is temporarily unavailable; retry shortly"}
}

func (s *Server) callMediaBilling(ctx context.Context, path string, payload any, out any) *mediaBillingError {
	call := s.doCoordinatorBillingJSON(ctx, http.MethodPost, path, payload, routedBillingTimeout, 64<<10)
	if call.transportFailed || call.status >= 500 {
		return mediaBillingUnavailable()
	}
	if call.status >= 200 && call.status < 300 {
		if err := json.Unmarshal(call.body, out); err != nil {
			return mediaBillingUnavailable()
		}
		return nil
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(call.body, &env)
	e := mediaBillingUnavailable()
	// Any coordinator answer with a code is definite; an empty code (an
	// unexpected 4xx) is treated as definite too, never as success.
	e.coordinatorCode = env.Error.Code
	if e.coordinatorCode == "" {
		switch call.status {
		case http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed:
			// An auth or route answer with no billing code (a proxy, or a
			// coordinator without the media routes) says nothing about the
			// hold: transient, like no answer.
		default:
			e.coordinatorCode = "unknown"
		}
	}
	switch env.Error.Code {
	case "media_model_unpriced":
		e.status, e.typ, e.code, e.msg = http.StatusBadRequest, "invalid_request_error", "media_model_unpriced", "This image model, size and quality has no active price"
	case "insufficient_balance", "key_budget_exceeded", "allowance_exhausted":
		e.status, e.typ, e.code, e.msg = buyerBalanceRefusal(env.Error.Code, "image generation")
	case "crypto_funding_required":
		e.status, e.typ, e.code, e.msg = http.StatusPaymentRequired, "insufficient_balance", "crypto_funding_required", "This model requires a crypto-funded prepaid balance; card-funded and promo credits cannot be used"
	case "model_not_allowed_for_key":
		e.status, e.typ, e.code, e.msg = http.StatusForbidden, "permission_error", "model_not_allowed_for_key", keyModelNotAllowedMessage
	case "child_key_forbidden":
		e.status, e.typ, e.code, e.msg = http.StatusForbidden, "permission_error", "child_key_forbidden", "This operation is not allowed for reseller child keys"
	case "reseller_suspended":
		e.status, e.typ, e.code, e.msg = http.StatusForbidden, "permission_error", "reseller_suspended", "This reseller account is not active"
	case "media_billing_unsupported":
		e.status, e.typ, e.code, e.msg = http.StatusForbidden, "permission_error", "media_billing_unsupported", "Account billing mode is unsupported for image generation"
	}
	// media_hold_conflict, media_hold_settled, invalid_request and anything
	// else stay media_billing_unavailable: the gateway mints every id and
	// body, so these are never the caller's to fix, and the job must not run
	// or deliver.
	return e
}

// mediaBillingRetryWaits paces re-sends of an identical admit or close; both
// are idempotent on the coordinator (SPEC-005 §2.1e items 3-4).
var mediaBillingRetryWaits = []time.Duration{0, 150 * time.Millisecond, 400 * time.Millisecond}

// imageChargeConfirmWindow bounds how long a completed job keeps re-sending
// its succeeded close before it settles the outcome another way.
var imageChargeConfirmWindow = 30 * time.Second

// callMediaBillingRetrying re-sends an identical request on transient
// failures only, detached from the buyer's connection.
func (s *Server) callMediaBillingRetrying(ctx context.Context, path string, payload any, out any, waits []time.Duration) *mediaBillingError {
	return s.callMediaBillingUntil(ctx, path, payload, out, waits, nil)
}

// callMediaBillingUntil is callMediaBillingRetrying whose retries end when
// stop closes.
func (s *Server) callMediaBillingUntil(ctx context.Context, path string, payload any, out any, waits []time.Duration, stop <-chan struct{}) *mediaBillingError {
	ctx = context.WithoutCancel(ctx)
	var last *mediaBillingError
	for _, wait := range waits {
		if wait > 0 {
			select {
			case <-stop:
				return last
			case <-time.After(wait):
			}
		}
		if last = s.callMediaBilling(ctx, path, payload, out); last == nil || last.coordinatorCode != "" {
			return last
		}
	}
	return last
}

// imageChargeState is what the gateway knows about a completed job's charge.
type imageChargeState int

const (
	imageChargeUnknown imageChargeState = iota
	imageChargeConfirmed
	imageChargeRefunded
)

// confirmImageCharge settles a completed job (SPEC-006-R032 item 5). It
// re-sends the identical succeeded close for imageChargeConfirmWindow. If
// that never confirms, it asks for a failed close: a 200 means the refund is
// confirmed; media_hold_settled means the succeeded charge did land. Only a
// charge for this hold billing between 1 and delivered images counts.
func (s *Server) confirmImageCharge(ctx context.Context, holdID string, delivered int64) (int64, imageChargeState) {
	ctx = context.WithoutCancel(ctx)
	valid := func(c mediaBillingCharge) bool {
		return c.HoldID == holdID && c.Outcome == "succeeded" && c.BilledUnits >= 1 && c.BilledUnits <= delivered
	}
	deadline := time.Now().Add(imageChargeConfirmWindow)
	wait := 150 * time.Millisecond
	for attempt := 0; ; attempt++ {
		var charge mediaBillingCharge
		berr := s.callMediaBilling(ctx, mediaBillingClosePath, mediaBillingCloseRequest{HoldID: holdID, Outcome: "succeeded", DeliveredUnits: delivered}, &charge)
		switch {
		case berr == nil && valid(charge):
			return charge.BilledUnits, imageChargeConfirmed
		case berr == nil:
			// A charge that does not match what was sent is never delivered
			// against, and its state is not this gateway's to guess.
			return 0, imageChargeUnknown
		case berr.coordinatorCode == "media_hold_settled":
			// Closed differently (the reaper refunded it): nothing charged.
			return 0, imageChargeRefunded
		case berr.coordinatorCode != "":
			return 0, imageChargeUnknown
		}
		if time.Now().Add(wait).After(deadline) || s.imageDrain.aborted().Err() != nil {
			break
		}
		time.Sleep(wait)
		wait = min(wait*2, 4*time.Second)
	}
	var charge mediaBillingCharge
	berr := s.callMediaBillingRetrying(ctx, mediaBillingClosePath, mediaBillingCloseRequest{HoldID: holdID, Outcome: "failed"}, &charge, mediaBillingRetryWaits)
	switch {
	case berr == nil && charge.HoldID == holdID && charge.Outcome == "failed":
		return 0, imageChargeRefunded
	case berr != nil && berr.coordinatorCode == "media_hold_settled":
		// Closed some other way. An identical succeeded close returns the
		// stored line item only if that is what committed; a refund (the
		// reaper) answers media_hold_settled again.
		var stored mediaBillingCharge
		berr = s.callMediaBillingRetrying(ctx, mediaBillingClosePath, mediaBillingCloseRequest{HoldID: holdID, Outcome: "succeeded", DeliveredUnits: delivered}, &stored, mediaBillingRetryWaits)
		switch {
		case berr == nil && valid(stored):
			return stored.BilledUnits, imageChargeConfirmed
		case berr != nil && berr.coordinatorCode == "media_hold_settled":
			return 0, imageChargeRefunded
		}
	}
	return 0, imageChargeUnknown
}

// closeMediaJob sends a decided refund close for a job, re-sending it on
// transient failures. Confirmed (or already closed) jobs are sealed; an
// unconfirmed close is journaled for recovery to re-send identically.
func (s *Server) closeMediaJob(ctx context.Context, job imageJob, req mediaBillingCloseRequest) {
	s.closeMediaHold(ctx, job.accountID, job.mediaRequestID, req)
}

// closeMediaHold is closeMediaJob for any media request journaled by its
// admit record.
func (s *Server) closeMediaHold(ctx context.Context, accountID, requestID string, req mediaBillingCloseRequest) {
	var charge mediaBillingCharge
	berr := s.callMediaBillingRetrying(ctx, mediaBillingClosePath, req, &charge, mediaBillingRetryWaits)
	if berr == nil || mediaCloseAnswerIsFinal(berr.coordinatorCode) {
		s.sealMediaAdmit(accountID, requestID)
		return
	}
	if err := s.writeMediaCloseEffect(accountID, requestID, req); err != nil {
		// The admit record is still unsealed; recovery re-admits and closes
		// the hold failed.
		slog.Warn("media close journal write failed; recovery will close the hold from its admit record",
			"account_id", accountID, "request_id", requestID, "hold_id", req.HoldID, "error", err)
	}
}

// admitMediaHold journals and admits one synchronous media hold (image or
// voice). On success the caller owns the hold: it must close it and then call
// untrack. On a refusal nothing is left open that recovery does not know of.
func (s *Server) admitMediaHold(ctx context.Context, req mediaBillingAdmitRequest) (hold mediaBillingHold, untrack func(), berr *mediaBillingError) {
	// A recent final refusal for this account, key or price is answered
	// again without a journal write or an admit.
	if berr := s.cachedMediaRefusal(req); berr != nil {
		return hold, nil, berr
	}
	if s.mediaRefusalBudgetSpent(req.AccountID) {
		return hold, nil, &mediaBillingError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "rate_limited", msg: "Too many refused " + req.Kind + " requests; check your balance and retry in a minute"}
	}
	if hold, untrack, berr = s.admitMediaHoldAttempt(ctx, req, mediaBillingRetryWaits, nil); berr != nil && berr.sent {
		// Every admit that ended without a hold wrote a journal record, so
		// it counts toward the account's budget, transient failures too
		// (e.g. a coordinator without the media routes mid-rollout).
		s.countMediaRefusal(req.AccountID)
	}
	return hold, untrack, berr
}

// admitMediaHoldAttempt is admitMediaHold without the refusal cache and
// budget. A running realtime session uses it for its next segment, so other
// refused requests of the account cannot end the session. Retries end when
// stop closes.
func (s *Server) admitMediaHoldAttempt(ctx context.Context, req mediaBillingAdmitRequest, waits []time.Duration, stop <-chan struct{}) (hold mediaBillingHold, untrack func(), berr *mediaBillingError) {
	// The job is tracked before its journal record exists, so recovery can
	// never re-drive it while it runs here.
	untrack = s.trackMediaJob(req.RequestID)
	defer func() {
		if berr != nil {
			untrack()
			untrack = nil
		}
	}()
	// No admit without a durable record of it (media_journal.go): whatever
	// happens to this process from here on, recovery can find and close the
	// hold.
	if !s.mediaJournalHasRoom() {
		slog.Error("settlement journal is near its byte cap; refusing new media jobs so chat and routed settlement keep their journal",
			"account_id", req.AccountID, "request_id", req.RequestID)
		return hold, untrack, mediaBillingUnavailable()
	}
	if err := s.writeMediaAdmitEffect(req); err != nil {
		slog.Error("media admit journal write failed; refusing the job before admission",
			"account_id", req.AccountID, "request_id", req.RequestID, "kind", req.Kind, "error", err)
		return hold, untrack, mediaBillingUnavailable()
	}
	// Admission is detached from the buyer's connection and re-sent on
	// transient failures (an identical admit returns the stored hold).
	if berr := s.callMediaBillingUntil(ctx, mediaBillingAdmitPath, req, &hold, waits, stop); berr != nil {
		if berr.status == http.StatusPaymentRequired && req.AccountID != "" {
			s.maybeProbeAccountFundingAsync(req.AccountID)
		}
		if mediaAdmitRefusalIsFinal(berr.coordinatorCode) {
			s.sealMediaAdmit(req.AccountID, req.RequestID)
			s.rememberMediaRefusal(req, berr)
		}
		refused := *berr
		refused.sent = true
		// Otherwise the record stays unsealed: recovery re-sends the
		// identical admit and closes any hold that did land.
		return hold, untrack, &refused
	}
	if strings.TrimSpace(hold.HoldID) == "" || hold.Status != "active" || hold.MaxUnits != req.Units {
		// Never run a job the coordinator did not hold for exactly.
		if hold.HoldID != "" && hold.Status == "active" {
			s.closeMediaHold(ctx, req.AccountID, req.RequestID, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: "failed"})
		}
		return hold, untrack, mediaBillingUnavailable()
	}
	return hold, untrack, nil
}

func (s *Server) runImageJob(w http.ResponseWriter, r *http.Request, job imageJob, release func()) {
	admitReq := mediaBillingAdmitRequest{
		AccountID: job.accountID, RequestID: job.mediaRequestID, Model: job.model.ID, Kind: "image",
		Size: job.size, Quality: job.quality, Units: int64(job.n), Funding: "auto", KeyID: job.keyID,
	}
	hold, untrack, berr := s.admitMediaHold(r.Context(), admitReq)
	if berr != nil {
		writeError(w, berr.status, berr.typ, berr.code, berr.msg)
		return
	}
	defer untrack()

	// An admitted generation always runs to completion, detached from the
	// buyer's connection; a completed job is charged even if the buyer left
	// (operator decision, SPEC-005 §2.1e item 9, SPEC-006-R032 item 5).
	upCtx, cancelUp := context.WithCancel(context.WithoutCancel(r.Context()))
	stopAbort := context.AfterFunc(s.imageDrain.aborted(), cancelUp)
	result, upErr := s.callImageUpstream(upCtx, job)
	stopAbort()
	cancelUp()
	if upErr != nil {
		outcome := "failed"
		if upErr.code == "image_upstream_timeout" {
			outcome = "timed_out"
		}
		s.closeMediaJob(r.Context(), job, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: outcome})
		writeError(w, upErr.status, upErr.typ, upErr.code, upErr.msg)
		return
	}
	delivered := int64(min(len(result.Data), job.n))
	billed, state := s.confirmImageCharge(r.Context(), hold.HoldID, delivered)
	if state != imageChargeUnknown {
		s.sealMediaAdmit(job.accountID, job.mediaRequestID)
	}
	// An unknown outcome leaves the admit record unsealed: recovery closes
	// the hold failed if it is still open (these images were not
	// delivered), and seals it if the charge did land.
	release()
	// SPEC-005 §2.1e.4: deliver only after a confirmed succeeded charge.
	switch state {
	case imageChargeRefunded:
		writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Image billing could not confirm the charge; the job was not delivered and was not charged")
		return
	case imageChargeUnknown:
		writeError(w, http.StatusBadGateway, "server_error", "media_charge_unconfirmed", "Image billing could not confirm whether this job was charged, so the images were not delivered. Check GET /v1/media/charges for request "+job.mediaRequestID+" before retrying")
		return
	}
	out := imageGenerationResponse{Created: result.Created, Data: result.Data[:billed]}
	if out.Created == 0 {
		out.Created = time.Now().Unix()
	}
	if job.outputFormat != "" {
		out.OutputFormat = job.outputFormat
	}
	// A slow reader cannot hold the write forever.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(imageWriteTimeout))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}

type imageDatum struct {
	B64JSON       string `json:"b64_json"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

type imageGenerationResponse struct {
	Created      int64        `json:"created"`
	Data         []imageDatum `json:"data"`
	OutputFormat string       `json:"output_format,omitempty"`
}

// callImageUpstream sends the rebuilt request and keeps only valid inline
// images from the answer; no upstream header or other field is relayed.
func (s *Server) callImageUpstream(ctx context.Context, job imageJob) (imageGenerationResponse, *imageRequestError) {
	baseURL := strings.TrimRight(job.model.BaseURL, "/")
	apiKey := job.model.APIKey
	if baseURL == "" {
		baseURL, apiKey = strings.TrimRight(s.routerBackend.cfg.BaseURL, "/"), s.routerBackend.cfg.APIKey
	}
	var body bytes.Buffer
	contentType := "application/json"
	path := "/v1/images/generations"
	if job.edit {
		path = "/v1/images/edits"
		mw := multipart.NewWriter(&body)
		fields := [][2]string{
			{"model", job.model.UpstreamID}, {"prompt", job.prompt}, {"n", strconv.Itoa(job.n)},
			{"size", job.size}, {"quality", job.quality}, {"response_format", "b64_json"},
		}
		for _, kv := range [][2]string{{"output_format", job.outputFormat}, {"background", job.background}, {"moderation", job.moderation}} {
			if kv[1] != "" {
				fields = append(fields, kv)
			}
		}
		for _, kv := range fields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return imageGenerationResponse{}, imageUpstreamFailed()
			}
		}
		write := func(field string, up imageUpload) error {
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, up.filename))
			h.Set("Content-Type", up.contentType)
			pw, err := mw.CreatePart(h)
			if err != nil {
				return err
			}
			_, err = pw.Write(up.data)
			return err
		}
		field := "image"
		if len(job.images) > 1 {
			field = "image[]"
		}
		for _, up := range job.images {
			if err := write(field, up); err != nil {
				return imageGenerationResponse{}, imageUpstreamFailed()
			}
		}
		if job.mask != nil {
			if err := write("mask", *job.mask); err != nil {
				return imageGenerationResponse{}, imageUpstreamFailed()
			}
		}
		if err := mw.Close(); err != nil {
			return imageGenerationResponse{}, imageUpstreamFailed()
		}
		contentType = mw.FormDataContentType()
	} else {
		payload := map[string]any{
			"model": job.model.UpstreamID, "prompt": job.prompt, "n": job.n,
			"size": job.size, "quality": job.quality, "response_format": "b64_json",
		}
		for k, v := range map[string]string{"output_format": job.outputFormat, "background": job.background, "moderation": job.moderation, "style": job.style} {
			if v != "" {
				payload[k] = v
			}
		}
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			return imageGenerationResponse{}, imageUpstreamFailed()
		}
	}
	timeout := time.Duration(job.model.Timeout()) * time.Second
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(upCtx, http.MethodPost, baseURL+path, &body)
	if err != nil {
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Transport: imageUpstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(upCtx.Err(), context.DeadlineExceeded) {
			return imageGenerationResponse{}, &imageRequestError{status: http.StatusGatewayTimeout, typ: "server_error", code: "image_upstream_timeout", msg: "Image generation timed out; you were not charged"}
		}
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, imageUpstreamMaxBody+1))
	if err != nil || len(raw) > imageUpstreamMaxBody {
		if errors.Is(upCtx.Err(), context.DeadlineExceeded) {
			return imageGenerationResponse{}, &imageRequestError{status: http.StatusGatewayTimeout, typ: "server_error", code: "image_upstream_timeout", msg: "Image generation timed out; you were not charged"}
		}
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return imageGenerationResponse{}, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Service is temporarily busy. Please try again shortly. You were not charged"}
	case resp.StatusCode == http.StatusBadRequest:
		return imageGenerationResponse{}, &imageRequestError{status: http.StatusBadRequest, typ: "invalid_request_error", code: "image_request_rejected", msg: "Invalid request (for example content policy). Please check your parameters and try again. You were not charged"}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	var parsed struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64JSON       string `json:"b64_json"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	out := imageGenerationResponse{Created: parsed.Created}
	for _, d := range parsed.Data {
		decoded, err := base64.StdEncoding.DecodeString(d.B64JSON)
		if _, ok := sniffImage(decoded); err != nil || len(decoded) == 0 || !ok {
			continue
		}
		out.Data = append(out.Data, imageDatum{B64JSON: d.B64JSON, RevisedPrompt: d.RevisedPrompt})
	}
	if len(out.Data) == 0 {
		return imageGenerationResponse{}, imageUpstreamFailed()
	}
	return out, nil
}

func imageUpstreamFailed() *imageRequestError {
	return &imageRequestError{status: http.StatusBadGateway, typ: "server_error", code: "image_upstream_error", msg: "Image generation failed; you were not charged"}
}

// handleMediaCharges serves GET /v1/media/charges: the caller's own media
// line items (SPEC-005 §2.1e.7), newest first.
func (s *Server) handleMediaCharges(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	params := []string{"account_id=" + url.QueryEscape(validation.AccountID)}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "limit must be in [1, 200]")
			return
		}
		params = append(params, "limit="+strconv.Itoa(n))
	}
	if v := q.Get("before_charge_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "before_charge_id must be a positive integer")
			return
		}
		params = append(params, "before_charge_id="+strconv.FormatInt(n, 10))
	}
	call := s.doCoordinatorBillingJSON(r.Context(), http.MethodGet, mediaBillingChargesPath+"?"+strings.Join(params, "&"), nil, s.policy().CoordinatorTimeout(), mediaChargesMaxBody+1)
	var list struct {
		Data               []buyerMediaCharge `json:"data"`
		HasMore            bool               `json:"has_more"`
		NextBeforeChargeID int64              `json:"next_before_charge_id"`
	}
	if call.transportFailed || call.status != http.StatusOK || len(call.body) > mediaChargesMaxBody || json.Unmarshal(call.body, &list) != nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Media charges are temporarily unavailable")
		return
	}
	if list.Data == nil {
		list.Data = []buyerMediaCharge{}
	}
	out := map[string]any{"object": "list", "data": list.Data, "has_more": list.HasMore}
	if list.HasMore && list.NextBeforeChargeID > 0 {
		out["next_before_charge_id"] = list.NextBeforeChargeID
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}

// buyerMediaCharge is the allowlisted buyer view of one media line item:
// no hold id, account id, or provider/operator split.
type buyerMediaCharge struct {
	ChargeID        int64  `json:"charge_id"`
	RequestID       string `json:"request_id"`
	Model           string `json:"model"`
	Kind            string `json:"kind"`
	Size            string `json:"size"`
	Quality         string `json:"quality,omitempty"`
	Funding         string `json:"funding"`
	HeldUnits       int64  `json:"held_units"`
	BilledUnits     int64  `json:"billed_units"`
	UnitCredits     int64  `json:"unit_credits"`
	GrossCredits    int64  `json:"gross_credits"`
	RefundedCredits int64  `json:"refunded_credits"`
	Outcome         string `json:"outcome"`
	ChargedAt       string `json:"charged_at"`
}

func maskCount(mask *imageUpload) int {
	if mask == nil {
		return 0
	}
	return 1
}
