package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

var testPNG = func() string {
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}()

// imageTestRig is a gateway with one routed image model, a fake coordinator
// media lane, and a fake image upstream.
type imageTestRig struct {
	t        *testing.T
	h        http.Handler
	key      string
	cfg      config.Config
	store    *sqlite.Store
	mu       sync.Mutex
	admits   []mediaBillingAdmitRequest
	closes   []mediaBillingCloseRequest
	upBodies [][]byte
	upCT     []string
	upAuth   []string
	chargesQ []string

	admitStatus int
	admitCode   string
	closeStatus int
	closeCode   string
	upStatus    int
	upBody      func(n int) string
	upHits      atomic.Int32
	// closeFn, when set, answers close requests (status, JSON body).
	closeFn func(c mediaBillingCloseRequest) (int, any)
	// admitFn, when set, answers admit requests.
	admitFn func(a mediaBillingAdmitRequest, attempt int) (int, any)
	// mutateCfg adjusts the gateway config.
	mutateCfg func(*config.Config)
}

func newImageTestRig(t *testing.T, mutate ...func(*imageTestRig)) *imageTestRig {
	t.Helper()
	rig := &imageTestRig{t: t, admitStatus: http.StatusOK, closeStatus: http.StatusOK, upStatus: http.StatusOK}
	for _, m := range mutate {
		m(rig)
	}
	rig.upBody = func(n int) string {
		var data []string
		for i := 0; i < n; i++ {
			data = append(data, `{"b64_json":"`+testPNG+`","revised_prompt":"rp"}`)
		}
		return `{"created":1700000000,"data":[` + strings.Join(data, ",") + `],"usage":{"total_tokens":9}}`
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.upHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		rig.mu.Lock()
		rig.upBodies = append(rig.upBodies, body)
		rig.upCT = append(rig.upCT, r.Header.Get("Content-Type"))
		rig.upAuth = append(rig.upAuth, r.Header.Get("Authorization"))
		rig.mu.Unlock()
		n := 1
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var p struct{ N int }
			_ = json.Unmarshal(body, &p)
			n = p.N
		}
		w.Header().Set("X-Upstream-Secret", "leak")
		w.WriteHeader(rig.upStatus)
		rig.mu.Lock()
		body2 := rig.upBody
		rig.mu.Unlock()
		_, _ = io.WriteString(w, body2(n))
	}))
	t.Cleanup(upstream.Close)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer service-token" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "unauthorized"}})
			return
		}
		switch r.URL.Path {
		case mediaBillingAdmitPath:
			var a mediaBillingAdmitRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&a); err != nil {
				t.Errorf("admit body not strict-decodable: %v", err)
			}
			rig.mu.Lock()
			rig.admits = append(rig.admits, a)
			attempt := len(rig.admits)
			rig.mu.Unlock()
			if rig.admitFn != nil {
				st, body := rig.admitFn(a, attempt)
				writeJSON(w, st, body)
				return
			}
			if rig.admitStatus != http.StatusOK {
				writeJSON(w, rig.admitStatus, map[string]any{"error": map[string]string{"code": rig.admitCode, "message": rig.admitCode}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": "mh_1", "status": "active", "max_units": a.Units, "bound_credits": a.Units * 40})
		case mediaBillingClosePath:
			var c mediaBillingCloseRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&c); err != nil {
				t.Errorf("close body not strict-decodable: %v", err)
			}
			rig.mu.Lock()
			rig.closes = append(rig.closes, c)
			rig.mu.Unlock()
			if rig.closeFn != nil {
				st, body := rig.closeFn(c)
				writeJSON(w, st, body)
				return
			}
			if rig.closeStatus != http.StatusOK {
				writeJSON(w, rig.closeStatus, map[string]any{"error": map[string]string{"code": rig.closeCode, "message": rig.closeCode}})
				return
			}
			billed := int64(0)
			if c.Outcome == "succeeded" {
				billed = c.DeliveredUnits
			}
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": c.Outcome, "billed_units": billed})
		case mediaBillingChargesPath:
			rig.mu.Lock()
			rig.chargesQ = append(rig.chargesQ, r.URL.RawQuery)
			rig.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "has_more": true, "next_before_charge_id": 7, "data": []map[string]any{{
				"charge_id": 8, "hold_id": "mh_secret", "request_id": "img_x", "account_id": "acct-img", "model": "test/image-model",
				"kind": "image", "size": "1024x1024", "quality": "standard", "funding": "prepaid", "held_units": 2, "billed_units": 1,
				"unit_credits": 40, "bound_credits": 80, "gross_credits": 40, "refunded_credits": 40, "provider_credits": 0,
				"operator_credits": 40, "outcome": "succeeded", "charged_at": "2026-12-11T00:00:00Z",
			}}})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, upstream.URL)(c)
		c.RouterBackend.ImageModels = []config.RouterBackendImageModelConfig{
			{ID: "test/image-model", UpstreamID: "up-image-1", Aliases: []string{"img-alias"}, Sizes: []string{"1024x1024", "512x512"}, Qualities: []string{"standard", "hd"}, MaxImages: 4, Edits: true},
			{ID: "test/no-edits", UpstreamID: "up-image-2", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
		}
		c.Auth.WholesaleAccountIDs = []string{"acct-wholesale"}
		if rig.mutateCfg != nil {
			rig.mutateCfg(c)
		}
	})
	rig.h, rig.cfg, rig.store = h, cfg, store
	rig.key = createAccountAndKey(t, store, cfg, "acct-img")
	return rig
}

func (rig *imageTestRig) postJSON(path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rig.key)
	req.Header.Set("X-Request-ID", "11111111-1111-4111-8111-111111111111")
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	return rec
}

func decodeImages(t *testing.T, rec *httptest.ResponseRecorder) imageGenerationResponse {
	t.Helper()
	var out imageGenerationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

func TestImageGenerationsAdmitRunCloseDeliver(t *testing.T) {
	rig := newImageTestRig(t)
	rec := rig.postJSON("/v1/images/generations", `{"model":"IMG-ALIAS","prompt":" a cat ","n":2,"quality":"HD","user":"u1","output_format":"png"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeImages(t, rec)
	if len(out.Data) != 2 || out.Data[0].B64JSON != testPNG || out.OutputFormat != "png" {
		t.Fatalf("response = %+v", out)
	}
	if rec.Header().Get("X-Upstream-Secret") != "" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers leaked or cacheable: %v", rec.Header())
	}
	reqID := rec.Header().Get("X-Request-ID")
	if !strings.HasPrefix(reqID, "img_") {
		t.Fatalf("media request id %q is not gateway-minted", reqID)
	}
	if len(rig.admits) != 1 {
		t.Fatalf("admits = %d", len(rig.admits))
	}
	a := rig.admits[0]
	if a.RequestID != reqID || a.AccountID != "acct-img" || a.Model != "test/image-model" || a.Kind != "image" ||
		a.Size != "1024x1024" || a.Quality != "hd" || a.Units != 2 || a.Funding != "auto" || a.KeyID == "" {
		t.Fatalf("admit = %+v", a)
	}
	if len(rig.closes) != 1 || rig.closes[0] != (mediaBillingCloseRequest{HoldID: "mh_1", Outcome: "succeeded", DeliveredUnits: 2}) {
		t.Fatalf("closes = %+v", rig.closes)
	}
	var up map[string]any
	_ = json.Unmarshal(rig.upBodies[0], &up)
	if up["model"] != "up-image-1" || up["response_format"] != "b64_json" || up["prompt"] != "a cat" || up["user"] != nil || up["quality"] != "hd" {
		t.Fatalf("upstream body = %v", up)
	}
	if rig.upAuth[0] != "Bearer router-secret-key" {
		t.Fatalf("upstream auth = %q", rig.upAuth[0])
	}
}

func TestImageGenerationsChargesOnlyValidImages(t *testing.T) {
	rig := newImageTestRig(t)
	rig.upBody = func(int) string {
		return `{"data":[{"b64_json":"` + testPNG + `"},{"b64_json":"bm90IGFuIGltYWdl"},{"b64_json":"%%%"}]}`
	}
	rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x","n":3}`)
	if rec.Code != http.StatusOK || len(decodeImages(t, rec).Data) != 1 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if rig.closes[0].Outcome != "succeeded" || rig.closes[0].DeliveredUnits != 1 {
		t.Fatalf("close = %+v", rig.closes[0])
	}
}

func TestImageGenerationsUpstreamFailureRefunds(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   int
		code   string
	}{
		{http.StatusBadRequest, `{"error":{"message":"UPSTREAM-DETAIL-42"}}`, http.StatusBadRequest, "image_request_rejected"},
		{http.StatusTooManyRequests, `{}`, http.StatusTooManyRequests, "routed_backend_busy"},
		{http.StatusInternalServerError, `{}`, http.StatusBadGateway, "image_upstream_error"},
		{http.StatusOK, `{"data":[]}`, http.StatusBadGateway, "image_upstream_error"},
	} {
		rig := newImageTestRig(t)
		rig.upStatus = tc.status
		rig.upBody = func(int) string { return tc.body }
		rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
		if rec.Code != tc.want {
			t.Fatalf("upstream %d: got %d %s", tc.status, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), tc.code)
		if strings.Contains(rec.Body.String(), "UPSTREAM-DETAIL-42") {
			t.Fatalf("upstream error text relayed: %s", rec.Body.String())
		}
		if len(rig.closes) != 1 || rig.closes[0].Outcome != "failed" || rig.closes[0].DeliveredUnits != 0 {
			t.Fatalf("upstream %d closes = %+v", tc.status, rig.closes)
		}
	}
}

// afterFailedClose fakes a coordinator whose succeeded closes are lost until
// the gateway's failed-close fallback, which answers media_hold_settled;
// later succeeded closes get then.
func afterFailedClose(then func(mediaBillingCloseRequest) (int, any)) func(mediaBillingCloseRequest) (int, any) {
	var mu sync.Mutex
	failedSeen := false
	return func(c mediaBillingCloseRequest) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		if c.Outcome == "failed" {
			failedSeen = true
			return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_settled"}}
		}
		if !failedSeen {
			return http.StatusServiceUnavailable, map[string]any{"error": map[string]string{"code": ""}}
		}
		return then(c)
	}
}

func TestImageGenerationsNoDeliveryWithoutConfirmedCharge(t *testing.T) {
	old := imageChargeConfirmWindow
	imageChargeConfirmWindow = 300 * time.Millisecond
	t.Cleanup(func() { imageChargeConfirmWindow = old })
	unavailable := map[string]any{"error": map[string]string{"code": ""}}
	settled := map[string]any{"error": map[string]string{"code": "media_hold_settled"}}
	for _, tc := range []struct {
		name      string
		closeFn   func(c mediaBillingCloseRequest) (int, any)
		status    int
		code      string
		delivered int
	}{
		{"reaper refunded first", func(mediaBillingCloseRequest) (int, any) { return http.StatusConflict, settled }, 503, "media_billing_unavailable", 0},
		{"never confirmed", func(mediaBillingCloseRequest) (int, any) { return http.StatusServiceUnavailable, unavailable }, 502, "media_charge_unconfirmed", 0},
		{"refund confirmed after window", func(c mediaBillingCloseRequest) (int, any) {
			if c.Outcome == "succeeded" {
				return http.StatusServiceUnavailable, unavailable
			}
			return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": "failed", "billed_units": 0}
		}, 503, "media_billing_unavailable", 0},
		{"succeeded landed unseen", afterFailedClose(
			func(c mediaBillingCloseRequest) (int, any) {
				return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": "succeeded", "billed_units": c.DeliveredUnits}
			}), 200, "", 1},
		{"reaper refunded before fallback", afterFailedClose(
			func(mediaBillingCloseRequest) (int, any) { return http.StatusConflict, settled }), 503, "media_billing_unavailable", 0},
		{"charge for another hold", func(c mediaBillingCloseRequest) (int, any) {
			return http.StatusOK, map[string]any{"hold_id": "mh_other", "outcome": "succeeded", "billed_units": 1}
		}, 502, "media_charge_unconfirmed", 0},
		{"billed beyond delivered", func(c mediaBillingCloseRequest) (int, any) {
			return http.StatusOK, map[string]any{"hold_id": c.HoldID, "outcome": "succeeded", "billed_units": 1000}
		}, 502, "media_charge_unconfirmed", 0},
	} {
		rig := newImageTestRig(t, func(r *imageTestRig) { r.closeFn = tc.closeFn })
		rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
		if rec.Code != tc.status {
			t.Fatalf("%s: got %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if tc.code != "" {
			assertErrorCode(t, rec.Body.String(), tc.code)
		}
		if got := strings.Count(rec.Body.String(), testPNG); got != tc.delivered {
			t.Fatalf("%s: delivered %d images", tc.name, got)
		}
		if tc.name == "never confirmed" || tc.name == "refund confirmed after window" {
			rig.mu.Lock()
			succeeded, failed := 0, 0
			for _, c := range rig.closes {
				switch {
				case c.Outcome == "succeeded" && c.DeliveredUnits == 1:
					succeeded++
				case c.Outcome == "failed" && c.DeliveredUnits == 0:
					failed++
				}
			}
			rig.mu.Unlock()
			if succeeded < 2 || failed < 1 {
				t.Fatalf("%s: %d succeeded retries, %d failed fallbacks", tc.name, succeeded, failed)
			}
		}
	}
}

func TestImageGenerationsAdmitRefusals(t *testing.T) {
	for _, tc := range []struct {
		status    int
		coordCode string
		want      int
		code      string
	}{
		{http.StatusPaymentRequired, "insufficient_balance", http.StatusPaymentRequired, "insufficient_balance"},
		{http.StatusPaymentRequired, "key_budget_exceeded", http.StatusPaymentRequired, "key_budget_exceeded"},
		{http.StatusTooManyRequests, "allowance_exhausted", http.StatusTooManyRequests, "allowance_exhausted"},
		{http.StatusBadRequest, "media_model_unpriced", http.StatusBadRequest, "media_model_unpriced"},
		{http.StatusForbidden, "media_billing_unsupported", http.StatusForbidden, "media_billing_unsupported"},
		{http.StatusConflict, "media_hold_conflict", http.StatusServiceUnavailable, "media_billing_unavailable"},
		{http.StatusInternalServerError, "", http.StatusServiceUnavailable, "media_billing_unavailable"},
	} {
		rig := newImageTestRig(t)
		rig.admitStatus, rig.admitCode = tc.status, tc.coordCode
		rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
		if rec.Code != tc.want {
			t.Fatalf("%s: got %d %s", tc.coordCode, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), tc.code)
		if rig.upHits.Load() != 0 || len(rig.closes) != 0 {
			t.Fatalf("%s: upstream ran (%d) or closed (%d) without a hold", tc.coordCode, rig.upHits.Load(), len(rig.closes))
		}
	}
}

func TestImageGenerationsValidation(t *testing.T) {
	rig := newImageTestRig(t)
	for _, tc := range []struct {
		body string
		want int
		code string
	}{
		{`{"model":"test/image-model","prompt":"x","response_format":"url"}`, 400, "image_url_delivery_unsupported"},
		{`{"model":"test/image-model","prompt":"x","response_format":"png"}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","n":5}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","n":0}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","size":"4096x4096"}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","quality":"ultra"}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"   "}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","seed":3}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","output_compression":50}`, 400, "invalid_request"},
		{`{"model":"test/image-model","prompt":"x","background":"neon"}`, 400, "invalid_request"},
		{`{"model":"nope","prompt":"x"}`, 404, "image_model_not_found"},
		{`not json`, 400, "invalid_request"},
	} {
		rec := rig.postJSON("/v1/images/generations", tc.body)
		if rec.Code != tc.want {
			t.Fatalf("%s: got %d %s", tc.body, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), tc.code)
	}
	if len(rig.admits) != 0 || rig.upHits.Load() != 0 {
		t.Fatalf("invalid requests reached billing (%d) or upstream (%d)", len(rig.admits), rig.upHits.Load())
	}
	// Auth is required.
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"test/image-model","prompt":"x"}`))
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}
}

func multipartEdit(t *testing.T, fields map[string]string, files map[string][]byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	for k, v := range files {
		fw, _ := mw.CreateFormFile(k, "in.png")
		_, _ = fw.Write(v)
	}
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

func TestImageEditsMultipart(t *testing.T) {
	rig := newImageTestRig(t)
	png, _ := base64.StdEncoding.DecodeString(testPNG)
	send := func(fields map[string]string, files map[string][]byte) *httptest.ResponseRecorder {
		body, ct := multipartEdit(t, fields, files)
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+rig.key)
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		return rec
	}
	rec := send(map[string]string{"model": "test/image-model", "prompt": "add a hat", "size": "512x512"}, map[string][]byte{"image": png, "mask": png})
	if rec.Code != http.StatusOK || len(decodeImages(t, rec).Data) != 1 {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	mt, params, err := mime.ParseMediaType(rig.upCT[0])
	if err != nil || mt != "multipart/form-data" {
		t.Fatalf("upstream content type %q", rig.upCT[0])
	}
	mr := multipart.NewReader(bytes.NewReader(rig.upBodies[0]), params["boundary"])
	got := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		if p.FileName() != "" {
			got[p.FormName()] = "file:" + p.FileName()
		} else {
			got[p.FormName()] = string(b)
		}
	}
	if got["model"] != "up-image-1" || got["prompt"] != "add a hat" || got["size"] != "512x512" || got["response_format"] != "b64_json" ||
		got["image"] != "file:image.png" || got["mask"] != "file:image.png" {
		t.Fatalf("upstream multipart = %v", got)
	}
	if rig.admits[0].Size != "512x512" || rig.closes[0].Outcome != "succeeded" {
		t.Fatalf("billing = %+v / %+v", rig.admits, rig.closes)
	}

	for _, tc := range []struct {
		fields map[string]string
		files  map[string][]byte
		code   string
	}{
		{map[string]string{"model": "test/no-edits", "prompt": "x"}, map[string][]byte{"image": png}, "image_edits_unsupported"},
		{map[string]string{"model": "test/image-model", "prompt": "x"}, nil, "invalid_request"},
		{map[string]string{"model": "test/image-model", "prompt": "x"}, map[string][]byte{"image": []byte("GIF89a....")}, "invalid_request"},
		{map[string]string{"model": "test/image-model", "prompt": "x"}, map[string][]byte{"image": []byte("\x89PNG\r\n\x1a\n<script>alert(1)</script>")}, "invalid_request"},
		{map[string]string{"model": "test/image-model", "prompt": "x", "seed": "1"}, map[string][]byte{"image": png}, "invalid_request"},
	} {
		rec := send(tc.fields, tc.files)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%v: got %d %s", tc.fields, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), tc.code)
	}
	if len(rig.admits) != 1 {
		t.Fatalf("invalid edits reached billing: %d admits", len(rig.admits))
	}
}

func TestMediaChargesProxyIsAccountScopedAndAllowlisted(t *testing.T) {
	rig := newImageTestRig(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/media/charges?limit=5&before_charge_id=9&account_id=acct-other", nil)
	req.Header.Set("Authorization", "Bearer "+rig.key)
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(rig.chargesQ) != 1 || rig.chargesQ[0] != "account_id=acct-img&limit=5&before_charge_id=9" {
		t.Fatalf("coordinator query = %v", rig.chargesQ)
	}
	body := rec.Body.String()
	for _, leak := range []string{"hold_id", "mh_secret", "operator_credits", "provider_credits", "account_id", "bound_credits"} {
		if strings.Contains(body, leak) {
			t.Fatalf("buyer view leaks %q: %s", leak, body)
		}
	}
	var out struct {
		Data []map[string]any `json:"data"`
		More bool             `json:"has_more"`
		Next int64            `json:"next_before_charge_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 1 || !out.More || out.Next != 7 || out.Data[0]["gross_credits"] != float64(40) {
		t.Fatalf("body = %s", body)
	}
	for _, q := range []string{"limit=0", "limit=201", "before_charge_id=-1", "limit=x"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/media/charges?"+q, nil)
		req.Header.Set("Authorization", "Bearer "+rig.key)
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", q, rec.Code)
		}
	}
}

// An admitted job always finishes and is charged, even if the buyer has
// disconnected (operator decision, SPEC-006-R032 item 5).
func TestImageGenerationsDisconnectStillCompletesAndCharges(t *testing.T) {
	rig := newImageTestRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	rig.upBody = func(int) string {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"test/image-model","prompt":"x"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rig.key)
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("completed job after disconnect: %d", rec.Code)
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if len(rig.closes) != 1 || rig.closes[0].Outcome != "succeeded" || rig.closes[0].DeliveredUnits != 1 {
		t.Fatalf("closes = %+v", rig.closes)
	}
}

func TestConfirmImageChargeIgnoresCallerCancellation(t *testing.T) {
	rig := newImageTestRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(rig.cfg, rig.store, fakeOAuth{}, WithNow(fixedNow))
	billed, state := s.confirmImageCharge(ctx, "mh_1", 2)
	if state != imageChargeConfirmed || billed != 2 {
		t.Fatalf("confirm with cancelled caller = %d, %v", billed, state)
	}
}

func TestImageGenerationsRoutedLaneGates(t *testing.T) {
	rig := newImageTestRig(t)
	send := func(key string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"test/image-model","prompt":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct {
		hdr  map[string]string
		code string
	}{
		{map[string]string{privacyModeHeader: privacyModeRelayBlindRequired}, privacyModeUnsatisfied},
		{map[string]string{privacyModeHeader: "bogus"}, privacyModeUnsatisfied},
		{map[string]string{privacyClassHeader: "confidential"}, privacyModeUnsatisfied},
		{map[string]string{poolSelectHeader: "pool-1"}, "routed_model_billing_unsupported"},
		{map[string]string{engineSelectHeader: "mlx"}, "routed_model_billing_unsupported"},
		{map[string]string{swarmIDHeader: "swarm-1"}, "routed_model_endpoint_unsupported"},
	} {
		rec := send(rig.key, tc.hdr)
		if rec.Code < 400 {
			t.Fatalf("%v: got %d", tc.hdr, rec.Code)
		}
		assertErrorCode(t, rec.Body.String(), tc.code)
	}
	wholesale := createAccountAndKey(t, rig.store, rig.cfg, "acct-wholesale")
	rec := send(wholesale, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wholesale: %d %s", rec.Code, rec.Body.String())
	}
	if len(rig.admits) != 0 || rig.upHits.Load() != 0 {
		t.Fatal("gated requests reached billing or upstream")
	}
}

func TestImageJobLimiterAndRelease(t *testing.T) {
	block := make(chan struct{})
	rig := newImageTestRig(t, func(r *imageTestRig) {
		r.mutateCfg = func(c *config.Config) { c.RouterBackend.ImageMaxConcurrency = 1 }
	})
	rig.upBody = func(int) string {
		<-block
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`) }()
	deadline := time.Now().Add(5 * time.Second)
	for rig.upHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second job while full: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "routed_backend_busy")
	close(block)
	if first := <-done; first.Code != http.StatusOK {
		t.Fatalf("first job: %d", first.Code)
	}
	if rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`); rec.Code != http.StatusOK {
		t.Fatalf("slot not released: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImageGenerationsUpstreamTimeoutClosesTimedOut(t *testing.T) {
	rig := newImageTestRig(t, func(r *imageTestRig) {
		r.mutateCfg = func(c *config.Config) { c.RouterBackend.ImageModels[0].TimeoutSeconds = 1 }
	})
	rig.upBody = func(int) string {
		time.Sleep(1500 * time.Millisecond)
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "image_upstream_timeout")
	if len(rig.closes) != 1 || rig.closes[0].Outcome != "timed_out" {
		t.Fatalf("closes = %+v", rig.closes)
	}
}

func TestImageGenerationsRecoversLostAdmitAnswer(t *testing.T) {
	rig := newImageTestRig(t, func(r *imageTestRig) {
		r.admitFn = func(a mediaBillingAdmitRequest, attempt int) (int, any) {
			if attempt == 1 {
				return http.StatusServiceUnavailable, map[string]any{"error": map[string]string{"code": ""}}
			}
			return http.StatusOK, map[string]any{"hold_id": "mh_1", "status": "active", "max_units": a.Units}
		}
	})
	rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(rig.admits) != 2 || rig.admits[0] != rig.admits[1] {
		t.Fatalf("admit retries = %+v (must be identical)", rig.admits)
	}
}

func TestImageEditsMultipleImagesAndSizeLimit(t *testing.T) {
	rig := newImageTestRig(t)
	raw, _ := base64.StdEncoding.DecodeString(testPNG)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "test/image-model")
	_ = mw.WriteField("prompt", "merge")
	for i := 0; i < 2; i++ {
		fw, _ := mw.CreateFormFile("image[]", "in.png")
		_, _ = fw.Write(raw)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+rig.key)
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-image edit: %d %s", rec.Code, rec.Body.String())
	}
	_, params, _ := mime.ParseMediaType(rig.upCT[0])
	mr := multipart.NewReader(bytes.NewReader(rig.upBodies[0]), params["boundary"])
	files := 0
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		if p.FormName() == "image[]" && p.FileName() == "image.png" {
			files++
		}
	}
	if files != 2 {
		t.Fatalf("upstream got %d image[] parts", files)
	}
	// A declared body over the limit is refused before anything is read.
	big := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader("x"))
	big.ContentLength = imageEditsMaxBody + 1
	big.Header.Set("Content-Type", mw.FormDataContentType())
	big.Header.Set("Authorization", "Bearer "+rig.key)
	rec = httptest.NewRecorder()
	rig.h.ServeHTTP(rec, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized declared body: %d", rec.Code)
	}
}

func TestImageAccountCapIsAShareOfTheInstanceCap(t *testing.T) {
	for global, want := range map[int]int{0: 1, 1: 1, 4: 1, 8: 2, 16: 4, 64: 4} {
		if got := imageAccountCap(global); got != want {
			t.Fatalf("imageAccountCap(%d) = %d, want %d", global, got, want)
		}
	}
	var l imageJobLimiter
	if !l.acquire("a", 4) || l.acquire("a", 4) {
		t.Fatal("one account held more than its share of a cap of 4")
	}
	if !l.acquire("b", 4) {
		t.Fatal("a second account was blocked by the first")
	}
}

func TestImageGenerationsPrivacyRequiredAccountRefused(t *testing.T) {
	rig := newImageTestRig(t)
	if err := rig.store.SetAccountPrivacyRequired(context.Background(), "acct-img", true); err != nil {
		t.Fatal(err)
	}
	rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("privacy_required account: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), privacyModeUnsatisfied)
}

func TestImageDrainRefusesNewJobsAndAbortsRunningOnes(t *testing.T) {
	rig := newImageTestRig(t)
	s := New(rig.cfg, rig.store, fakeOAuth{}, WithNow(fixedNow))
	started := make(chan struct{})
	rig.upBody = func(int) string {
		close(started)
		time.Sleep(3 * time.Second)
		return `{"data":[{"b64_json":"` + testPNG + `"}]}`
	}
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"test/image-model","prompt":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+rig.key)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- post() }()
	<-started
	s.BeginImageDrain(200 * time.Millisecond)
	if rec := post(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("job admitted while draining: %d", rec.Code)
	}
	select {
	case rec := <-done:
		if rec.Code < 500 || strings.Contains(rec.Body.String(), testPNG) {
			t.Fatalf("aborted job: %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("running job was not aborted inside the drain")
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if len(rig.closes) != 1 || rig.closes[0].Outcome != "failed" {
		t.Fatalf("closes = %+v", rig.closes)
	}
}

func TestImageGenerationsRefuseUnfundedInstantAccount(t *testing.T) {
	rig := newImageTestRig(t)
	key := createAccountAndKey(t, rig.store, rig.cfg, "acct_inst_unfunded")
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"test/image-model","prompt":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("unfunded instant account: %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "insufficient_balance")
	if len(rig.admits) != 0 {
		t.Fatal("unfunded instant account reached billing")
	}
}

func TestImageEditsInputAndPromptCaps(t *testing.T) {
	rig := newImageTestRig(t)
	raw, _ := base64.StdEncoding.DecodeString(testPNG)
	send := func(images int, mask bool, prompt string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", "test/image-model")
		_ = mw.WriteField("prompt", prompt)
		if mask {
			fw, _ := mw.CreateFormFile("mask", "mask.png")
			_, _ = fw.Write(raw)
		}
		for i := 0; i < images; i++ {
			// Alternate the two accepted field names: they share one count.
			field := "image[]"
			if i%2 == 1 {
				field = "image"
			}
			fw, _ := mw.CreateFormFile(field, "in.png")
			_, _ = fw.Write(raw)
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+rig.key)
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(4, false, strings.Repeat("a", 4000)); rec.Code != http.StatusOK {
		t.Fatalf("4 images, 4000 bytes: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(3, true, "x"); rec.Code != http.StatusOK {
		t.Fatalf("3 images and a mask: %d %s", rec.Code, rec.Body.String())
	}
	// Counted after trimming.
	if rec := send(1, false, "  "+strings.Repeat("a", 4000)+"\n\n"); rec.Code != http.StatusOK {
		t.Fatalf("4000 bytes with surrounding whitespace: %d %s", rec.Code, rec.Body.String())
	}
	upstreamCalls, admits := len(rig.upBodies), len(rig.admits)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"5 images":            send(5, false, "x"),
		"4 images and a mask": send(4, true, "x"),
		"4001 bytes":          send(1, false, strings.Repeat("a", 4001)),
		"2001 two-byte chars": send(1, false, strings.Repeat("\u00e9", 2001)),
	} {
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if len(rig.upBodies) != upstreamCalls || len(rig.admits) != admits {
		t.Fatal("a capped edit reached billing or the upstream")
	}
	// Generations have the same prompt bound.
	if rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"`+strings.Repeat("a", 4000)+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("4000-byte generation prompt: %d %s", rec.Code, rec.Body.String())
	}
	if rec := rig.postJSON("/v1/images/generations", `{"model":"test/image-model","prompt":"`+strings.Repeat("a", 4001)+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("4001-byte generation prompt: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImageRestrictedModelAndSafetyAndCryptoOnly(t *testing.T) {
	rig := newImageTestRig(t, func(r *imageTestRig) {
		r.mutateCfg = func(c *config.Config) {
			c.RouterBackend.ImageModels = append(c.RouterBackend.ImageModels, config.RouterBackendImageModelConfig{
				ID: "partner/uncensored-img", UpstreamID: "up-partner",
				Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1,
				Edits: true, AllowedAccounts: []string{"acct-partner"},
			})
		}
	})
	partnerKey := createAccountAndKey(t, rig.store, rig.cfg, "acct-partner")

	// Non-allowlisted account receives 404 image_model_not_found with zero admits or upstream hits.
	rec := rig.postJSON("/v1/images/generations", `{"model":"partner/uncensored-img","prompt":"mountain sunset"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-allowlisted status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "image_model_not_found")
	if len(rig.admits) != 0 || rig.upHits.Load() != 0 {
		t.Fatalf("non-allowlisted request reached billing/upstream: admits=%d up=%d", len(rig.admits), rig.upHits.Load())
	}

	// Legal safety floor blocks prohibited prompt with 400 content_policy_violation before billing.
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		var r *httptest.ResponseRecorder
		if path == "/v1/images/generations" {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"partner/uncensored-img","prompt":"12yo nude girl portrait"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+partnerKey)
			r = httptest.NewRecorder()
			rig.h.ServeHTTP(r, req)
		} else {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("model", "partner/uncensored-img")
			_ = mw.WriteField("prompt", "revenge porn deepfake")
			raw, _ := base64.StdEncoding.DecodeString(testPNG)
			fw, _ := mw.CreateFormFile("image", "in.png")
			_, _ = fw.Write(raw)
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, path, &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.Header.Set("Authorization", "Bearer "+partnerKey)
			r = httptest.NewRecorder()
			rig.h.ServeHTTP(r, req)
		}
		if r.Code != http.StatusBadRequest {
			t.Fatalf("%s safety status = %d (%s)", path, r.Code, r.Body.String())
		}
		assertErrorCode(t, r.Body.String(), "content_policy_violation")
	}
	if len(rig.admits) != 0 || rig.upHits.Load() != 0 {
		t.Fatalf("safety-blocked request reached billing/upstream: admits=%d up=%d", len(rig.admits), rig.upHits.Load())
	}

	// Allowlisted partner succeeds on clean prompt.
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"partner/uncensored-img","prompt":"studio fashion portrait"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+partnerKey)
	okRec := httptest.NewRecorder()
	rig.h.ServeHTTP(okRec, req)
	if okRec.Code != http.StatusOK {
		t.Fatalf("partner allowed generation = %d %s", okRec.Code, okRec.Body.String())
	}

	// Coordinator reseller isolation refusals map cleanly to HTTP 403 and are final in the journal.
	for _, code := range []string{"child_key_forbidden", "reseller_suspended"} {
		if !mediaAdmitRefusalIsFinal(code) {
			t.Fatalf("mediaAdmitRefusalIsFinal(%q) = false, want true", code)
		}
		rig.admitFn = func(a mediaBillingAdmitRequest, attempt int) (int, any) {
			return http.StatusForbidden, map[string]any{"error": map[string]string{"code": code, "message": code}}
		}
		rReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"partner/uncensored-img","prompt":"reseller check"}`))
		rReq.Header.Set("Content-Type", "application/json")
		rReq.Header.Set("Authorization", "Bearer "+partnerKey)
		rRec := httptest.NewRecorder()
		rig.h.ServeHTTP(rRec, rReq)
		if rRec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d (%s), want 403", code, rRec.Code, rRec.Body.String())
		}
		assertErrorCode(t, rRec.Body.String(), code)
	}

	// Coordinator crypto_funding_required maps cleanly to HTTP 402 crypto_funding_required.
	rig.admitFn = func(a mediaBillingAdmitRequest, attempt int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "crypto_funding_required", "message": "crypto required"}}
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"partner/uncensored-img","prompt":"another portrait"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+partnerKey)
	cRec := httptest.NewRecorder()
	rig.h.ServeHTTP(cRec, req2)
	if cRec.Code != http.StatusPaymentRequired {
		t.Fatalf("crypto_funding_required status = %d (%s)", cRec.Code, cRec.Body.String())
	}
	assertErrorCode(t, cRec.Body.String(), "crypto_funding_required")

	// Invalid UTF-8 multipart prompt is rejected with 400 invalid_request before safety or billing.
	var badUTF8 bytes.Buffer
	bmw := multipart.NewWriter(&badUTF8)
	_ = bmw.WriteField("model", "partner/uncensored-img")
	_ = bmw.WriteField("prompt", string([]byte{0xff, 0xfe, 'a'}))
	raw, _ := base64.StdEncoding.DecodeString(testPNG)
	bfw, _ := bmw.CreateFormFile("image", "in.png")
	_, _ = bfw.Write(raw)
	_ = bmw.Close()
	badReq := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &badUTF8)
	badReq.Header.Set("Content-Type", bmw.FormDataContentType())
	badReq.Header.Set("Authorization", "Bearer "+partnerKey)
	badRec := httptest.NewRecorder()
	rig.h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid UTF-8 status = %d (%s)", badRec.Code, badRec.Body.String())
	}
	assertErrorCode(t, badRec.Body.String(), "invalid_request")
}

func TestMediaRefusalKeyIsolationAndVideoUnits(t *testing.T) {
	req10 := mediaBillingAdmitRequest{AccountID: "acct-1", Model: "vid", Kind: "video", Size: "1280x720", Units: 10}
	req5 := mediaBillingAdmitRequest{AccountID: "acct-1", Model: "vid", Kind: "video", Size: "1280x720", Units: 5}
	kBal := mediaRefusalKey("insufficient_balance", req10)
	kCry := mediaRefusalKey("crypto_funding_required", req10)
	if kBal == kCry {
		t.Fatalf("distinct refusal codes collided on key %q", kBal)
	}
	if mediaRefusalKey("media_model_unpriced", req10) == mediaRefusalKey("media_model_unpriced", req5) {
		t.Fatal("video media_model_unpriced key ignored units")
	}
	s := &Server{}
	s.rememberMediaRefusal(req10, &mediaBillingError{status: 400, code: "media_model_unpriced", coordinatorCode: "media_model_unpriced"})
	if s.cachedMediaRefusal(req10) == nil {
		t.Fatal("expected 10s unpriced refusal to hit cache")
	}
	if s.cachedMediaRefusal(req5) != nil {
		t.Fatal("10s unpriced refusal poisoned valid 5s video request")
	}
	s.rememberMediaRefusal(req10, &mediaBillingError{status: 402, code: "crypto_funding_required", coordinatorCode: "crypto_funding_required"})
	if got := s.cachedMediaRefusal(req10); got == nil || got.code != "crypto_funding_required" {
		t.Fatalf("expected crypto_funding_required from cache, got %+v", got)
	}
	s.clearMediaRefusals("acct-1")
	if s.cachedMediaRefusal(req10) != nil && s.cachedMediaRefusal(req10).code == "crypto_funding_required" {
		t.Fatal("clearMediaRefusals did not evict crypto_funding_required")
	}
}
