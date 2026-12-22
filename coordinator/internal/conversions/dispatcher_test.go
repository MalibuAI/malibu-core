package conversions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

type fakeOutboxStore struct {
	rows     []billing.AdConversionEvent
	sent     []int64
	released []int64
	failed   []struct {
		id            int64
		errMsg        string
		permanent     bool
		nextAttemptAt time.Time
	}
}

func (f *fakeOutboxStore) ClaimDueAdConversionOutbox(_ context.Context, _ time.Time, _ time.Duration, _, _ int, _ []string) ([]billing.AdConversionEvent, string, error) {
	out := f.rows
	f.rows = nil
	return out, "lease_tok_1", nil
}

func (f *fakeOutboxStore) MarkAdConversionSent(_ context.Context, id int64, _ string, _ time.Time) error {
	f.sent = append(f.sent, id)
	return nil
}

func (f *fakeOutboxStore) MarkAdConversionRetryOrDead(_ context.Context, id int64, _, errMsg string, permanent bool, nextAttemptAt time.Time, _ int, _ time.Time) error {
	f.failed = append(f.failed, struct {
		id            int64
		errMsg        string
		permanent     bool
		nextAttemptAt time.Time
	}{id: id, errMsg: errMsg, permanent: permanent, nextAttemptAt: nextAttemptAt})
	return nil
}

func (f *fakeOutboxStore) ReleaseAdConversionClaim(_ context.Context, id int64, _ string, _ time.Time) error {
	f.released = append(f.released, id)
	return nil
}

func TestDispatcherMetaRedditAndGoogleDataManager(t *testing.T) {
	var metaAuth, redditAuth, googleDevToken, googleQuotaProject string
	var tokenCalls atomic.Int32
	var googleCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v21.0/px123/events":
			metaAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"events_received":1}`))
		case r.URL.Path == "/api/v2.0/conversions/events/rdt456":
			redditAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/token":
			n := tokenCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = w.Write([]byte(`{"access_token":"gtok_stale","expires_in":3600}`))
			} else {
				_, _ = w.Write([]byte(`{"access_token":"gtok_fresh","expires_in":3600}`))
			}
		case r.URL.Path == "/v1/events:ingest":
			googleDevToken = r.Header.Get("developer-token")
			googleQuotaProject = r.Header.Get("x-goog-user-project")
			g := googleCalls.Add(1)
			if g == 1 {
				// Simulate revoked cached token -> should invalidate & retry once.
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			// Unexpected 2xx error object (UNAVAILABLE=14) must be retryable.
			_, _ = w.Write([]byte(`{"error":{"code":14,"message":"UNAVAILABLE"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	attr := billing.AdCheckoutAttribution{
		GCLID:            "gclid_1",
		FBCLID:           "fbclick_1",
		RdtCID:           "rdt_1",
		FBP:              "fb.1.1.2",
		MarketingConsent: true,
		ClickedAtMs:      now.Add(-time.Minute).UnixMilli(),
		EmailSHA256:      billing.NormalizeAndHashEmail("dev@example.com"),
		UserAgent:        "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
	}
	in := ConversionInput{
		EventName:   EventTrialStarted,
		EventID:     "cs_1",
		EventTime:   now,
		AmountCents: 100,
		Currency:    "USD",
		ContentID:   "unlimited_trial",
		ActionID:    "98765",
		Attribution: attr,
	}
	metaBody, err := BuildMetaPayload(in, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(metaBody), `"event_name":"StartTrial"`) || !strings.Contains(string(metaBody), `fb.1.`) {
		t.Fatalf("expected StartTrial and derived fbc in meta payload: %s", metaBody)
	}
	redditBody, err := BuildRedditPayload(in, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(redditBody), `"tracking_type":"SignUp"`) {
		t.Fatalf("expected SignUp for trial in reddit payload: %s", redditBody)
	}
	googleBody, err := BuildGooglePayload("123-456-7890", "999-888-7777", in)
	if err != nil {
		t.Fatal(err)
	}
	var gp map[string]any
	if err := json.Unmarshal(googleBody, &gp); err != nil {
		t.Fatalf("unmarshal google payload: %v body=%s", err, googleBody)
	}
	if gp["encoding"] != "HEX" {
		t.Fatalf("expected encoding=HEX in google payload: %s", googleBody)
	}
	if _, hasVO := gp["validateOnly"]; hasVO {
		t.Fatalf("validateOnly must be applied at dispatch time, not enqueue time: %s", googleBody)
	}
	dests := gp["destinations"].([]any)
	dest := dests[0].(map[string]any)
	if dest["productDestinationId"] != "98765" {
		t.Fatalf("unexpected productDestinationId: %v", dest["productDestinationId"])
	}
	opAcct := dest["operatingAccount"].(map[string]any)
	loginAcct := dest["loginAccount"].(map[string]any)
	if opAcct["accountType"] != "GOOGLE_ADS" || opAcct["accountId"] != "1234567890" {
		t.Fatalf("unexpected operatingAccount: %+v", opAcct)
	}
	if loginAcct["accountType"] != "GOOGLE_ADS" || loginAcct["accountId"] != "9998887777" {
		t.Fatalf("unexpected loginAccount: %+v", loginAcct)
	}
	topConsent := gp["consent"].(map[string]any)
	if topConsent["adUserData"] != "CONSENT_GRANTED" || topConsent["adPersonalization"] != "CONSENT_GRANTED" {
		t.Fatalf("unexpected top-level consent: %+v", topConsent)
	}
	events := gp["events"].([]any)
	ev := events[0].(map[string]any)
	if ev["eventTimestamp"] != now.Format(time.RFC3339) || ev["eventSource"] != "WEB" || ev["transactionId"] != "cs_1" || ev["conversionValue"] != float64(1) || ev["currency"] != "USD" {
		t.Fatalf("unexpected event fields: %+v", ev)
	}
	adIDs := ev["adIdentifiers"].(map[string]any)
	if adIDs["gclid"] != "gclid_1" || len(adIDs) != 1 {
		t.Fatalf("unexpected adIdentifiers: %+v", adIDs)
	}
	userData := ev["userData"].(map[string]any)
	userIDs := userData["userIdentifiers"].([]any)
	if userIDs[0].(map[string]any)["emailAddress"] != attr.EmailSHA256 {
		t.Fatalf("unexpected hashed email userIdentifier: %+v", userData)
	}

	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 1, Provider: ProviderMeta, EventName: EventTrialStarted, PayloadJSON: string(metaBody), Attempts: 1},
			{ID: 2, Provider: ProviderReddit, EventName: EventTrialStarted, PayloadJSON: string(redditBody), Attempts: 1},
			{ID: 3, Provider: ProviderGoogle, EventName: EventTrialStarted, PayloadJSON: string(googleBody), Attempts: 1},
		},
	}
	d := NewDispatcher(Config{
		MetaAPIBaseURL:      srv.URL + "/v21.0",
		MetaPixelID:         "px123",
		MetaAccessToken:     "mtok",
		RedditAPIBaseURL:    srv.URL + "/api/v2.0",
		RedditPixelID:       "rdt456",
		RedditAccessToken:   "rtok",
		GoogleAPIBaseURL:    srv.URL + "/v1",
		GoogleTokenURL:      srv.URL + "/token",
		GoogleCustomerID:    "123-456-7890",
		GoogleQuotaProject:  "example-quota-project",
		GoogleRefreshToken:  "gref",
		GoogleClientID:      "gcid",
		GoogleClientSecret:  "gcsec",
		GoogleTrialActionID: "98765",
	}, store, zerolog.Nop())
	d.httpClient = srv.Client()

	d.DispatchOnce(context.Background())

	if metaAuth != "Bearer mtok" || redditAuth != "Bearer rtok" || googleDevToken != "" || googleQuotaProject != "example-quota-project" {
		t.Fatalf("unexpected headers: meta=%q reddit=%q gdev=%q qp=%q", metaAuth, redditAuth, googleDevToken, googleQuotaProject)
	}
	if tokenCalls.Load() != 2 || googleCalls.Load() != 2 {
		t.Fatalf("expected 401 refresh retry (tokens=%d google=%d)", tokenCalls.Load(), googleCalls.Load())
	}
	if len(store.sent) != 2 || store.sent[0] != 1 || store.sent[1] != 2 {
		t.Fatalf("expected meta(1) and reddit(2) sent, got %v", store.sent)
	}
	if len(store.failed) != 1 || store.failed[0].id != 3 || store.failed[0].permanent || store.failed[0].errMsg != "google_api_error_code_14" {
		t.Fatalf("expected google code 14 retryable failure, got %+v", store.failed)
	}
}

func TestDispatcherTruncatedGoogleResponseIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("x", maxProviderRespBytes+128) + `"}`))
	}))
	defer srv.Close()

	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 10, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 1},
		},
	}
	d := NewDispatcher(Config{
		GoogleAPIBaseURL:   srv.URL,
		GoogleCustomerID:   "123",
		GoogleAccessToken:  "tok",
		GooglePaidActionID: "1",
	}, store, zerolog.Nop())
	d.httpClient = srv.Client()

	d.DispatchOnce(context.Background())
	if len(store.sent) != 0 || len(store.failed) != 1 || store.failed[0].permanent || store.failed[0].errMsg != "google_response_truncated" {
		t.Fatalf("expected truncated google response marked retryable, sent=%v failed=%+v", store.sent, store.failed)
	}
}

func TestBuildGooglePayloadValidationAndOmitsOptionalFields(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	base := ConversionInput{
		EventName:   EventPaid,
		EventID:     "in_post_trial_1",
		EventTime:   now,
		AmountCents: 2900,
		Currency:    "USD",
		ActionID:    "customers/1234567890/conversionActions/9999999999",
		Attribution: billing.AdCheckoutAttribution{
			WBRAID:           "wb_1",
			GBRAID:           "gb_1",
			EmailSHA256:      billing.NormalizeAndHashEmail("unconsented@example.com"),
			MarketingConsent: false,
		},
	}
	// Missing required fields fail closed.
	if _, err := BuildGooglePayload("", "", base); err == nil {
		t.Fatal("expected missing customer ID error")
	}
	if _, err := BuildGooglePayload("---", "", base); err == nil {
		t.Fatal("expected hyphen-only customer ID error")
	}
	noAction := base
	noAction.ActionID = ""
	if _, err := BuildGooglePayload("123-456-7890", "", noAction); err == nil {
		t.Fatal("expected missing action ID error")
	}
	badAction := base
	badAction.ActionID = "customers/1234567890/conversionActions/9999999999/extra"
	if _, err := BuildGooglePayload("123-456-7890", "", badAction); err == nil {
		t.Fatal("expected trailing slash action ID error")
	}
	noClick := base
	noClick.Attribution.WBRAID = ""
	noClick.Attribution.GBRAID = ""
	if _, err := BuildGooglePayload("123-456-7890", "", noClick); err == nil {
		t.Fatal("expected missing click ID error")
	}
	noTime := base
	noTime.EventTime = time.Time{}
	if _, err := BuildGooglePayload("123-456-7890", "", noTime); err == nil {
		t.Fatal("expected zero event time error")
	}

	// Strips legacy resource prefix, omits encoding/userData when consent is false,
	// omits loginAccount/validateOnly, prefers wbraid over gbraid, sets CONSENT_DENIED.
	raw, err := BuildGooglePayload("123-456-7890", "", base)
	if err != nil {
		t.Fatal(err)
	}
	var gp map[string]any
	if err := json.Unmarshal(raw, &gp); err != nil {
		t.Fatal(err)
	}
	if _, ok := gp["encoding"]; ok {
		t.Fatalf("expected encoding omitted without marketing consent: %s", raw)
	}
	if _, ok := gp["validateOnly"]; ok {
		t.Fatalf("expected validateOnly omitted from built payload: %s", raw)
	}
	dest := gp["destinations"].([]any)[0].(map[string]any)
	if dest["productDestinationId"] != "9999999999" {
		t.Fatalf("expected stripped productDestinationId=9999999999, got %v", dest["productDestinationId"])
	}
	if _, ok := dest["loginAccount"]; ok {
		t.Fatalf("expected loginAccount omitted when empty: %s", raw)
	}
	ev := gp["events"].([]any)[0].(map[string]any)
	if _, ok := ev["userData"]; ok {
		t.Fatalf("expected userData omitted without marketing consent: %s", raw)
	}
	adIDs := ev["adIdentifiers"].(map[string]any)
	if adIDs["wbraid"] != "wb_1" || len(adIDs) != 1 {
		t.Fatalf("expected wbraid preferred over gbraid, got %+v", adIDs)
	}
	if ev["consent"].(map[string]any)["adUserData"] != "CONSENT_DENIED" {
		t.Fatalf("expected CONSENT_DENIED when marketing consent false: %s", raw)
	}
}

func TestDispatcherGoogleHTTPStatusesAndBodyErrors(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantPerm bool
		wantErr  string
	}{
		{name: "400 permanent", status: http.StatusBadRequest, body: `{"error":{"code":400}}`, wantPerm: true, wantErr: "provider_http_400"},
		{name: "404 permanent", status: http.StatusNotFound, body: `{}`, wantPerm: true, wantErr: "provider_http_404"},
		{name: "429 retryable", status: http.StatusTooManyRequests, body: `{}`, wantPerm: false, wantErr: "provider_http_429"},
		{name: "503 retryable", status: http.StatusServiceUnavailable, body: `{}`, wantPerm: false, wantErr: "provider_http_503"},
		{name: "200 error code 3 permanent", status: http.StatusOK, body: `{"error":{"code":3}}`, wantPerm: true, wantErr: "google_api_error_code_3"},
		{name: "200 error code 400 permanent", status: http.StatusOK, body: `{"error":{"code":400}}`, wantPerm: true, wantErr: "google_api_error_code_400"},
		{name: "200 error code 404 permanent", status: http.StatusOK, body: `{"error":{"code":404}}`, wantPerm: true, wantErr: "google_api_error_code_404"},
		{name: "200 error code 14 retryable", status: http.StatusOK, body: `{"error":{"code":14}}`, wantPerm: false, wantErr: "google_api_error_code_14"},
		{name: "200 success with warnings", status: http.StatusOK, body: `{"requestId":"req_123","fieldWarnings":[{"reason":"UNKNOWN"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawQuotaHeader, sawDevToken bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("x-goog-user-project") != "" {
					sawQuotaHeader = true
				}
				if r.Header.Get("developer-token") != "" {
					sawDevToken = true
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			store := &fakeOutboxStore{
				rows: []billing.AdConversionEvent{
					{ID: 50, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{"destinations":[],"events":[]}`, Attempts: 0},
				},
			}
			d := NewDispatcher(Config{
				GoogleAPIBaseURL:             srv.URL,
				GoogleCustomerID:             "1234567890",
				GoogleAccessToken:            "tok",
				GooglePaidAfterTrialActionID: "9999999999",
			}, store, zerolog.Nop())
			d.httpClient = srv.Client()

			d.DispatchOnce(context.Background())
			if sawQuotaHeader || sawDevToken {
				t.Fatalf("unexpected headers: quota=%v devToken=%v", sawQuotaHeader, sawDevToken)
			}
			if tc.wantErr == "" {
				if len(store.sent) != 1 || len(store.failed) != 0 {
					t.Fatalf("expected sent, got sent=%v failed=%+v", store.sent, store.failed)
				}
				return
			}
			if len(store.failed) != 1 || store.failed[0].permanent != tc.wantPerm || store.failed[0].errMsg != tc.wantErr {
				t.Fatalf("expected failed(perm=%v err=%q), got %+v", tc.wantPerm, tc.wantErr, store.failed)
			}
		})
	}
}

func TestDispatcherGoogleLegacyPayloadAndDispatchTimeValidateOnly(t *testing.T) {
	var hits atomic.Int32
	var receivedBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		receivedBody = string(buf[:n])
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"requestId":"req_vo"}`))
	}))
	defer srv.Close()

	// Legacy v18 payload is refused retryably without hitting HTTP.
	legacyStore := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 60, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{"conversions":[{"orderId":"in_old"}],"partialFailure":true}`},
		},
	}
	dLegacy := NewDispatcher(Config{
		GoogleAPIBaseURL:             srv.URL,
		GoogleCustomerID:             "1234567890",
		GoogleAccessToken:            "tok",
		GooglePaidAfterTrialActionID: "9999999999",
	}, legacyStore, zerolog.Nop())
	dLegacy.httpClient = srv.Client()
	dLegacy.DispatchOnce(context.Background())
	if hits.Load() != 0 || len(legacyStore.failed) != 1 || legacyStore.failed[0].permanent || legacyStore.failed[0].errMsg != "google_legacy_payload_format" {
		t.Fatalf("expected legacy payload refused without HTTP, hits=%d failed=%+v", hits.Load(), legacyStore.failed)
	}

	// validateOnly is injected at dispatch time when enabled.
	voStore := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 61, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{"destinations":[],"events":[]}`},
		},
	}
	dVO := NewDispatcher(Config{
		GoogleAPIBaseURL:             srv.URL,
		GoogleCustomerID:             "1234567890",
		GoogleAccessToken:            "tok",
		GoogleValidateOnly:           true,
		GooglePaidAfterTrialActionID: "9999999999",
	}, voStore, zerolog.Nop())
	dVO.httpClient = srv.Client()
	dVO.DispatchOnce(context.Background())
	if hits.Load() != 1 || !strings.Contains(receivedBody, `"validateOnly":true`) {
		t.Fatalf("expected dispatch-time validateOnly injection, hits=%d body=%s", hits.Load(), receivedBody)
	}

	// JSON null payload fails permanently without panicking or hitting HTTP (both validateOnly false and true).
	for _, vo := range []bool{false, true} {
		nullStore := &fakeOutboxStore{
			rows: []billing.AdConversionEvent{
				{ID: 62, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `null`},
			},
		}
		dNull := NewDispatcher(Config{
			GoogleAPIBaseURL:             srv.URL,
			GoogleCustomerID:             "1234567890",
			GoogleAccessToken:            "tok",
			GoogleValidateOnly:           vo,
			GooglePaidAfterTrialActionID: "9999999999",
		}, nullStore, zerolog.Nop())
		dNull.httpClient = srv.Client()
		dNull.DispatchOnce(context.Background())
		if hits.Load() != 1 || len(nullStore.failed) != 1 || !nullStore.failed[0].permanent || nullStore.failed[0].errMsg != "google_invalid_payload_json" {
			t.Fatalf("validateOnly=%v: expected permanent google_invalid_payload_json without HTTP, hits=%d failed=%+v", vo, hits.Load(), nullStore.failed)
		}
	}
}

func TestDispatcherBlocksLoopbackDial(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 12, Provider: ProviderMeta, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 1},
		},
	}
	d := NewDispatcher(Config{
		MetaAPIBaseURL:  srv.URL,
		MetaPixelID:     "px1",
		MetaAccessToken: "tok",
	}, store, zerolog.Nop())

	d.DispatchOnce(context.Background())
	if hits.Load() != 0 {
		t.Fatalf("expected production dispatcher dialer to block loopback, got %d hit(s)", hits.Load())
	}
	if len(store.sent) != 0 || len(store.failed) != 1 || store.failed[0].permanent {
		t.Fatalf("expected blocked loopback dial recorded as retryable transport error, sent=%v failed=%+v", store.sent, store.failed)
	}
}

func TestDispatcherBackoffUsesNextAttemptCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	baseNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 21, Provider: ProviderMeta, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 0},
			{ID: 22, Provider: ProviderMeta, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 1},
			{ID: 23, Provider: ProviderMeta, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 2},
		},
	}
	d := NewDispatcher(Config{
		MetaAPIBaseURL:  srv.URL,
		MetaPixelID:     "px1",
		MetaAccessToken: "tok",
	}, store, zerolog.Nop())
	d.httpClient = srv.Client()
	d.now = func() time.Time { return baseNow }

	d.DispatchOnce(context.Background())
	if len(store.failed) != 3 {
		t.Fatalf("expected 3 failed attempts, got %d", len(store.failed))
	}
	want := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
	for i, w := range want {
		got := store.failed[i].nextAttemptAt.Sub(baseNow)
		if got != w {
			t.Fatalf("row %d (attempts=%d): expected backoff %v, got %v", store.failed[i].id, i, w, got)
		}
	}
}

func TestBuildMetaPayloadClientIP(t *testing.T) {
	base := ConversionInput{
		EventName:   EventTrialStarted,
		EventID:     "cs_ip",
		EventTime:   time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
		AmountCents: 100,
		Currency:    "USD",
		Attribution: billing.AdCheckoutAttribution{MarketingConsent: true},
	}
	cases := []struct {
		name    string
		ip      string
		consent bool
		want    string
	}{
		{name: "valid ipv4", ip: " 1.1.1.1 ", consent: true, want: "1.1.1.1"},
		{name: "valid ipv6 canonicalized", ip: "2606:4700:4700:0000::1111", consent: true, want: "2606:4700:4700::1111"},
		{name: "ipv4-mapped ipv6 unmapped", ip: "::ffff:1.1.1.1", consent: true, want: "1.1.1.1"},
		{name: "consent false omitted", ip: "1.1.1.1", consent: false, want: ""},
		{name: "ipv6 zone link-local omitted", ip: "fe80::1%eth0", consent: true, want: ""},
		{name: "ipv6 zone public omitted", ip: "2606:4700:4700::1111%en0", consent: true, want: ""},
		{name: "loopback omitted", ip: "127.0.0.1", consent: true, want: ""},
		{name: "private omitted", ip: "10.0.0.1", consent: true, want: ""},
		{name: "link-local metadata omitted", ip: "169.254.169.254", consent: true, want: ""},
		{name: "doc ipv4 omitted", ip: "203.0.113.10", consent: true, want: ""},
		{name: "doc ipv6 omitted", ip: "2001:db8::1", consent: true, want: ""},
		{name: "empty omitted", ip: "", consent: true, want: ""},
		{name: "invalid omitted", ip: "not-an-ip", consent: true, want: ""},
		{name: "cidr omitted", ip: "1.1.1.0/24", consent: true, want: ""},
		{name: "port omitted", ip: "1.1.1.1:443", consent: true, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.ClientIP = tc.ip
			in.Attribution.MarketingConsent = tc.consent
			raw, err := BuildMetaPayload(in, "")
			if err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Data []struct {
					UserData map[string]any `json:"user_data"`
				} `json:"data"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			got, ok := decoded.Data[0].UserData["client_ip_address"]
			if tc.want == "" {
				if ok {
					t.Fatalf("expected client_ip_address omitted, got %v", got)
				}
				return
			}
			if !ok || got != tc.want {
				t.Fatalf("expected client_ip_address=%q, got %v (present=%v)", tc.want, got, ok)
			}
		})
	}
}

func TestDispatcherGoogleOAuthFailureCooldownAndCancel(t *testing.T) {
	var tokenHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	baseNow := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 31, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 0},
			{ID: 32, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 0},
		},
	}
	d := NewDispatcher(Config{
		GoogleAPIBaseURL:   srv.URL,
		GoogleTokenURL:     srv.URL + "/token",
		GoogleCustomerID:   "123",
		GoogleRefreshToken: "ref",
		GoogleClientID:     "cid",
		GoogleClientSecret: "csec",
		GooglePaidActionID: "1",
	}, store, zerolog.Nop())
	d.httpClient = srv.Client()
	d.now = func() time.Time { return baseNow }

	// Two Google rows in one batch hit /token only once due to cooldown caching.
	d.DispatchOnce(context.Background())
	if tokenHits.Load() != 1 {
		t.Fatalf("expected 1 /token attempt due to failure cooldown, got %d", tokenHits.Load())
	}
	if len(store.failed) != 2 || store.failed[0].errMsg != "google_oauth_http_400" || store.failed[1].errMsg != "google_oauth_http_400" {
		t.Fatalf("expected both rows marked retryable with cached error, got %+v", store.failed)
	}

	// Cancel during /token refresh releases claim without burning an attempt,
	// even when the handler returns a non-context error status.
	cancelCtx, cancel := context.WithCancel(context.Background())
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer slowSrv.Close()

	store2 := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 33, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 0},
			{ID: 34, Provider: ProviderGoogle, EventName: EventPaid, PayloadJSON: `{}`, Attempts: 0},
		},
	}
	d2 := NewDispatcher(Config{
		GoogleAPIBaseURL:   slowSrv.URL,
		GoogleTokenURL:     slowSrv.URL + "/token",
		GoogleCustomerID:   "123",
		GoogleRefreshToken: "ref",
		GoogleClientID:     "cid",
		GoogleClientSecret: "csec",
		GooglePaidActionID: "1",
	}, store2, zerolog.Nop())
	d2.httpClient = slowSrv.Client()
	d2.now = func() time.Time { return baseNow }

	d2.DispatchOnce(cancelCtx)
	if len(store2.failed) != 0 || len(store2.released) != 2 {
		t.Fatalf("expected both rows released on shutdown cancel, failed=%+v released=%v", store2.failed, store2.released)
	}
}
