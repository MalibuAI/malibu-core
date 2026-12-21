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
	rows   []billing.AdConversionEvent
	sent   []int64
	failed []struct {
		id        int64
		errMsg    string
		permanent bool
	}
}

func (f *fakeOutboxStore) ClaimDueAdConversionOutbox(_ context.Context, _ time.Time, _ time.Duration, _ int) ([]billing.AdConversionEvent, error) {
	out := f.rows
	f.rows = nil
	return out, nil
}

func (f *fakeOutboxStore) MarkAdConversionSent(_ context.Context, id int64, _ time.Time) error {
	f.sent = append(f.sent, id)
	return nil
}

func (f *fakeOutboxStore) MarkAdConversionRetryOrDead(_ context.Context, id int64, errMsg string, permanent bool, _ time.Time, _ int, _ time.Time) error {
	f.failed = append(f.failed, struct {
		id        int64
		errMsg    string
		permanent bool
	}{id: id, errMsg: errMsg, permanent: permanent})
	return nil
}

func TestDispatcherMetaRedditAndGooglePartialFailure(t *testing.T) {
	var metaAuth, redditAuth, googleDevToken string
	var tokenCalls atomic.Int32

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
			tokenCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_token":"gtok_fresh","expires_in":3600}`))
		case r.URL.Path == "/v18/customers/1234567890:uploadClickConversions":
			googleDevToken = r.Header.Get("developer-token")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"partialFailureError":{"code":3,"message":"INVALID_CONVERSION_ACTION"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	attr := billing.AdCheckoutAttribution{
		GCLID:       "gclid_1",
		RdtCID:      "rdt_1",
		FBP:         "fb.1.1.2",
		FBC:         "fb.1.1.fb1",
		EmailSHA256: billing.NormalizeAndHashEmail("dev@example.com"),
		UserAgent:   "TestUA/1.0",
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
	redditBody, err := BuildRedditPayload(in, false)
	if err != nil {
		t.Fatal(err)
	}
	googleBody, err := BuildGooglePayload("123-456-7890", in)
	if err != nil {
		t.Fatal(err)
	}
	var gp map[string]any
	if err := json.Unmarshal(googleBody, &gp); err != nil || gp["partialFailure"] != true {
		t.Fatalf("expected partialFailure=true in google payload: %s err=%v", googleBody, err)
	}

	store := &fakeOutboxStore{
		rows: []billing.AdConversionEvent{
			{ID: 1, Provider: ProviderMeta, EventName: EventTrialStarted, PayloadJSON: string(metaBody), Attempts: 1},
			{ID: 2, Provider: ProviderReddit, EventName: EventTrialStarted, PayloadJSON: string(redditBody), Attempts: 1},
			{ID: 3, Provider: ProviderGoogle, EventName: EventTrialStarted, PayloadJSON: string(googleBody), Attempts: 1},
		},
	}
	d := NewDispatcher(Config{
		MetaAPIBaseURL:       srv.URL + "/v21.0",
		MetaPixelID:          "px123",
		MetaAccessToken:      "mtok",
		RedditAPIBaseURL:     srv.URL + "/api/v2.0",
		RedditPixelID:        "rdt456",
		RedditAccessToken:    "rtok",
		GoogleAPIBaseURL:     srv.URL + "/v18",
		GoogleTokenURL:       srv.URL + "/token",
		GoogleCustomerID:     "123-456-7890",
		GoogleDeveloperToken: "gdev",
		GoogleRefreshToken:   "gref",
		GoogleClientID:       "gcid",
		GoogleClientSecret:   "gcsec",
		GoogleTrialActionID:  "98765",
	}, store, zerolog.Nop())

	d.DispatchOnce(context.Background())

	if metaAuth != "Bearer mtok" || redditAuth != "Bearer rtok" || googleDevToken != "gdev" {
		t.Fatalf("unexpected headers: meta=%q reddit=%q gdev=%q", metaAuth, redditAuth, googleDevToken)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected 1 oauth refresh call, got %d", tokenCalls.Load())
	}
	if len(store.sent) != 2 || store.sent[0] != 1 || store.sent[1] != 2 {
		t.Fatalf("expected meta(1) and reddit(2) sent, got %v", store.sent)
	}
	if len(store.failed) != 1 || store.failed[0].id != 3 || !store.failed[0].permanent || !strings.Contains(store.failed[0].errMsg, "partialFailureError") {
		t.Fatalf("expected google partialFailureError marked permanent failure, got %+v", store.failed)
	}
}
