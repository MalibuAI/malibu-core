package sellermarket

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testVault(t *testing.T) *Vault {
	t.Helper()
	v, err := NewEphemeralPrototypeVault()
	if err != nil {
		t.Fatalf("NewEphemeralPrototypeVault: %v", err)
	}
	return v
}

func testStore(t *testing.T) *Store {
	t.Helper()
	st, err := OpenStore(context.Background(), filepath.Join(t.TempDir(), "seller.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestVaultEnvelopeEncryptionAndCanaryRedaction(t *testing.T) {
	v := testVault(t)
	canary := "sk-canary-9f8e7d6c5b4a3210-secret-never-leak"

	ct1, err := v.Encrypt(canary, "anthropic")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	ct2, err := v.Encrypt(canary, "anthropic")
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("expected distinct per-key DEK/nonce ciphertexts")
	}
	if strings.Contains(ct1, canary) || strings.Contains(ct1, "canary") {
		t.Fatal("ciphertext leaked canary plaintext")
	}

	pt, err := v.Decrypt(ct1, "anthropic")
	if err != nil || pt != canary {
		t.Fatalf("Decrypt = %q, err=%v; want %q", pt, err, canary)
	}
	if _, err := v.Decrypt(ct1, "openai"); !errors.Is(err, ErrVaultDecrypt) {
		t.Fatalf("expected ErrVaultDecrypt on mismatched AAD, got %v", err)
	}

	// Ensure Offer JSON never contains EncryptedKey or KeyFingerprint or canary.
	offer := Offer{
		ID:             "off_1",
		ProviderID:     "anthropic",
		EncryptedKey:   ct1,
		KeyFingerprint: v.KeyFingerprint(canary),
		KeyLast4:       KeyLast4(canary),
	}
	rawJSON, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	js := string(rawJSON)
	if strings.Contains(js, canary) || strings.Contains(js, ct1) || strings.Contains(js, offer.KeyFingerprint) {
		t.Fatalf("Offer JSON leaked secret material: %s", js)
	}
	if !strings.Contains(js, `"key_last4":"leak"`) {
		t.Fatalf("expected key_last4 in Offer JSON: %s", js)
	}

	// Canary redaction helper.
	redacted := RedactKey("upstream rejected key "+canary+" with 401", canary)
	if strings.Contains(redacted, canary) || strings.Contains(redacted, "sk-canary") {
		t.Fatalf("RedactKey failed to scrub canary: %s", redacted)
	}
}

func TestCuratedProvidersAndSSRFGuard(t *testing.T) {
	providers := CuratedProviders()
	required := []string{
		"anthropic", "openai", "google_ai_studio", "moonshot", "zai",
		"aws_bedrock_mantle", "gcp_vertex", "zai_coding_plan", "venice",
		"openrouter", "together", "fireworks", "deepseek",
	}
	byID := make(map[string]ProviderSpec, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	for _, id := range required {
		if _, ok := byID[id]; !ok {
			t.Errorf("missing required curated provider %q", id)
		}
	}

	// AWS Bedrock Mantle region resolution.
	spec, url, err := ResolveProviderBaseURL("aws_bedrock_mantle", "us-west-2", "")
	if err != nil || url != "https://bedrock-mantle.us-west-2.api.aws/v1" || spec.ID != "aws_bedrock_mantle" {
		t.Fatalf("ResolveProviderBaseURL(bedrock): url=%q err=%v", url, err)
	}

	// SSRF blocked cases.
	badURLs := []string{
		"http://api.openai.com/v1",
		"https://127.0.0.1/v1",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/v1",
		"https://100.64.0.1/v1",
		"https://localhost/v1",
		"https://evil.example.com/v1",
		"https://api.openai.com:8443/v1",
		"https://user:pass@api.openai.com/v1",
	}
	openaiSpec := byID["openai"]
	for _, bad := range badURLs {
		if err := ValidateAllowlistedURL(openaiSpec, bad); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected ErrSSRFBlocked for %q, got %v", bad, err)
		}
	}

	if _, _, err := ResolveProviderBaseURL("unknown_provider", "", ""); !errors.Is(err, ErrProviderNotSupported) {
		t.Fatalf("expected ErrProviderNotSupported, got %v", err)
	}
}

func TestDuplicateOfferUniquenessConstraint(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	fp := v.KeyFingerprint("sk-test-unique-12345")
	ct, _ := v.Encrypt("sk-test-unique-12345", "openai")

	base := Offer{
		ID:              "off_a",
		SellerAccountID: "acct_1",
		ProviderID:      "openai",
		BaseURL:         "https://api.openai.com/v1",
		RouteKind:       RouteKindOpenAI,
		Model:           "openai/gpt-5.4",
		UpstreamModel:   "gpt-5.4",
		EncryptedKey:    ct,
		KeyFingerprint:  fp,
		KeyLast4:        "2345",
		PricingMode:     PricingModeBuyback,
		Healthy:         true,
	}
	if _, err := st.CreateOffer(ctx, base); err != nil {
		t.Fatalf("CreateOffer 1: %v", err)
	}
	dup := base
	dup.ID = "off_b"
	dup.SellerAccountID = "acct_2"
	if _, err := st.CreateOffer(ctx, dup); !errors.Is(err, ErrDuplicateOffer) {
		t.Fatalf("expected ErrDuplicateOffer for duplicate (fingerprint, base_url, model), got %v", err)
	}
}

func TestProberLiveCheckAndRedirectBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer sk-good-1234":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"gpt-5.4-2026-03-01","choices":[{"message":{"content":"ok"}}]}`))
		case "Bearer sk-wrong-model":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"gpt-3.5-turbo","choices":[]}`))
		case "Bearer sk-rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "Bearer sk-redirect":
			http.Redirect(w, r, "https://example.com", http.StatusFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	client, err := NewIsolatedSellerHTTPClient(TransportOptions{Timeout: 5 * time.Second, AllowTestLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	prober := NewTestProber(client)
	spec, _ := LookupProvider("openai")
	model := ProviderModel{ModelID: "openai/gpt-5.4", UpstreamModelID: "gpt-5.4"}

	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-good-1234"); !res.OK {
		t.Fatalf("expected probe OK, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-bad-0000"); res.OK || res.ErrorCode != "invalid_key" {
		t.Fatalf("expected invalid_key, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-rate-limit"); res.OK || res.ErrorCode != "rate_limited" {
		t.Fatalf("expected rate_limited, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-wrong-model"); res.OK || res.ErrorCode != "model_mismatch" {
		t.Fatalf("expected model_mismatch, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-redirect"); res.OK || res.ErrorCode != "provider_probe_failed" {
		t.Fatalf("expected redirect blocked, got %+v", res)
	}
}

func TestOrderBookSortingAndPassiveBackoff(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	makeOffer := func(id, key, mode string, mult float64) Offer {
		ct, _ := v.Encrypt(key, "openai")
		return Offer{
			ID:              id,
			SellerAccountID: "acct_" + id,
			ProviderID:      "openai",
			BaseURL:         "https://api.openai.com/v1",
			RouteKind:       RouteKindOpenAI,
			Model:           "openai/gpt-5.4",
			UpstreamModel:   "gpt-5.4",
			EncryptedKey:    ct,
			KeyFingerprint:  v.KeyFingerprint(key),
			KeyLast4:        KeyLast4(key),
			PricingMode:     mode,
			CostMultiplier:  mult,
			CapDailyUSD:     50,
			Status:          OfferStatusActive,
			Healthy:         true,
			CreatedAt:       now,
		}
	}

	_, _ = st.CreateOffer(ctx, makeOffer("off_buyback", "sk-buyback-1111", PricingModeBuyback, 0.90))
	_, _ = st.CreateOffer(ctx, makeOffer("off_cheap", "sk-cheap-2222", PricingModeCostMultiplier, 0.65))
	_, _ = st.CreateOffer(ctx, makeOffer("off_mid", "sk-mid-3333", PricingModeCostMultiplier, 0.80))

	book := NewOrderBook(st, v, 20*time.Second)
	book.SetClock(func() time.Time { return now })
	if err := book.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	selected := book.SelectOffers("openai/gpt-5.4", now)
	if len(selected) != 3 {
		t.Fatalf("expected 3 offers, got %d", len(selected))
	}
	if selected[0].ID != "off_cheap" || selected[1].ID != "off_mid" || selected[2].ID != "off_buyback" {
		t.Fatalf("unexpected order-book sort: %s, %s, %s", selected[0].ID, selected[1].ID, selected[2].ID)
	}

	// Verify category backoffs.
	if d := ComputeBackoff(429, 1); d < 15*time.Second || d > 30*time.Second {
		t.Fatalf("429 backoff = %v, want 15-30s", d)
	}
	if d := ComputeBackoff(502, 1); d != 30*time.Second {
		t.Fatalf("5xx first backoff = %v, want 30s", d)
	}
	if d := ComputeBackoff(502, 10); d != 10*time.Minute {
		t.Fatalf("5xx max backoff = %v, want 10m", d)
	}
	if d := ComputeBackoff(401, 1); d != 10*time.Minute {
		t.Fatalf("401 first backoff = %v, want 10m", d)
	}
	if d := ComputeBackoff(402, 10); d != 1*time.Hour {
		t.Fatalf("402 max backoff = %v, want 1h", d)
	}

	// Record 429 failure on off_cheap -> excluded during backoff, auto-eligible after backoff.
	if _, err := book.RecordFailure(ctx, "off_cheap", 429, "rate_limited", now); err != nil {
		t.Fatal(err)
	}
	during := book.SelectOffers("openai/gpt-5.4", now.Add(5*time.Second))
	if len(during) != 2 || during[0].ID != "off_mid" {
		t.Fatalf("expected off_cheap skipped during 429 backoff, got %+v", during)
	}
	after := book.SelectOffers("openai/gpt-5.4", now.Add(20*time.Second))
	if len(after) != 3 || after[0].ID != "off_cheap" {
		t.Fatalf("expected off_cheap eligible after 429 backoff")
	}

	// Recovery clears failure streak.
	if err := book.RecordSuccess(ctx, "off_cheap", now.Add(21*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetOffer(ctx, "off_cheap")
	if !got.Healthy || got.ConsecutiveFailures != 0 {
		t.Fatalf("expected healthy recovery, got %+v", got)
	}

	// Chronic failure retirement after 100 consecutive failures over 7 days.
	for i := 0; i < 99; i++ {
		if _, err := book.RecordFailure(ctx, "off_mid", 401, "invalid_key", now.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	retired, err := book.RecordFailure(ctx, "off_mid", 401, "invalid_key", now.Add(8*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if retired.Status != OfferStatusChronicFailure {
		t.Fatalf("expected %s, got %s", OfferStatusChronicFailure, retired.Status)
	}
}

func TestOffPathAccrualAndBatchedPayouts(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	book := NewOrderBook(st, v, 20*time.Second)

	ct, _ := v.Encrypt("sk-earn-9999", "openai")
	offer, err := st.CreateOffer(ctx, Offer{
		ID:              "off_earn",
		SellerAccountID: "acct_seller",
		ProviderID:      "openai",
		BaseURL:         "https://api.openai.com/v1",
		RouteKind:       RouteKindOpenAI,
		Model:           "openai/gpt-5.4",
		UpstreamModel:   "gpt-5.4",
		EncryptedKey:    ct,
		KeyFingerprint:  v.KeyFingerprint("sk-earn-9999"),
		KeyLast4:        "9999",
		PricingMode:     PricingModeCostMultiplier,
		CostMultiplier:  0.80,
		CapDailyUSD:     10.0,
		PayoutAddress:   "0x7a3e00000000000000000000000000000000c91f",
		Status:          OfferStatusActive,
		Healthy:         true,
	})
	if err != nil {
		t.Fatal(err)
	}

	earned := ComputeSellerEarnedUSD(100_000, 0, 50_000, 2.50, 0.625, 10.00, offer)
	// buyerUSD = 0.25 + 0.50 = 0.75; * 0.80 = 0.60
	if earned != 0.60 {
		t.Fatalf("ComputeSellerEarnedUSD = %.6f, want 0.60", earned)
	}

	worker := NewAccrualWorker(st, book, 16)
	worker.Start()
	worker.Enqueue(AccrualInput{
		OfferID:          offer.ID,
		SellerAccountID:  offer.SellerAccountID,
		RequestID:        "req_1",
		Model:            offer.Model,
		PromptTokens:     100_000,
		CompletionTokens: 50_000,
		LatencyMS:        420,
		SellerEarnedUSD:  earned,
		PayoutAddress:    offer.PayoutAddress,
	})
	// Duplicate request_id must be idempotent.
	worker.Enqueue(AccrualInput{
		OfferID:          offer.ID,
		SellerAccountID:  offer.SellerAccountID,
		RequestID:        "req_1",
		Model:            offer.Model,
		PromptTokens:     100_000,
		CompletionTokens: 50_000,
		LatencyMS:        420,
		SellerEarnedUSD:  earned,
		PayoutAddress:    offer.PayoutAddress,
	})
	worker.Stop()

	sum, err := st.GetEarningsSummary(ctx, "acct_seller", 10)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Requests != 1 || sum.EarnedUSD != 0.60 || sum.AvailableUSDC != 0.60 {
		t.Fatalf("unexpected earnings summary: %+v", sum)
	}

	// Fail closed when neither HotWalletConfigured nor AllowDevStubSigner is set.
	if _, err := WithdrawPayout(ctx, st, "acct_seller", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSponsored, PayoutSignerConfig{}, time.Now().UTC()); !errors.Is(err, ErrPayoutsNotConfigured) {
		t.Fatalf("expected ErrPayoutsNotConfigured when signer unconfigured, got %v", err)
	}
	// Balance must remain untouched after fail-closed rejection.
	sumAfterFailClosed, _ := st.GetEarningsSummary(ctx, "acct_seller", 10)
	if sumAfterFailClosed.AvailableUSDC != 0.60 {
		t.Fatalf("available_usdc mutated on fail-closed withdrawal: got %.4f, want 0.60", sumAfterFailClosed.AvailableUSDC)
	}

	// Explicit dev-only stub flag allows self_submit in tests/dev.
	payout, err := WithdrawPayout(ctx, st, "acct_seller", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSelfSubmit, PayoutSignerConfig{AllowDevStubSigner: true}, time.Now().UTC())
	if err != nil {
		t.Fatalf("WithdrawPayout(self_submit): %v", err)
	}
	if payout.Status != "self_submit_ready" || !strings.Contains(payout.EIP3009Auth, `"prototype_stub_signer":true`) {
		t.Fatalf("unexpected self_submit payout: %+v", payout)
	}
}

func TestDynamicCatalogProviderMappingAndProtocolGuard(t *testing.T) {
	catalog := []CatalogModelHint{
		{ModelID: "anthropic/claude-opus-5.5", UpstreamID: "anthropic/claude-opus-5.5"},
		{ModelID: "openai/gpt-6.2-astra", UpstreamID: "gpt-6.2-astra"},
		{ModelID: "google/gemini-4-neon", UpstreamID: "gemini-4-neon"},
		{ModelID: "moonshotai/kimi-k3", UpstreamID: "kimi-k3"},
		{ModelID: "z-ai/glm-5.3", UpstreamID: "glm-5.3"},
	}
	providers := BuildCatalogProviders(catalog)
	byID := make(map[string]ProviderSpec, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	if byID["anthropic"].LiveRoutingSupported {
		t.Fatal("expected direct anthropic LiveRoutingSupported=false until /v1/messages adapter is wired")
	}
	if !byID["aws_bedrock_mantle"].LiveRoutingSupported {
		t.Fatal("expected aws_bedrock_mantle LiveRoutingSupported=true")
	}
	hasModel := func(p ProviderSpec, id string) bool {
		for _, m := range p.SupportedModels {
			if m.ModelID == id {
				return true
			}
		}
		return false
	}
	if !hasModel(byID["openai"], "openai/gpt-6.2-astra") {
		t.Fatalf("expected openai provider to map live catalog model openai/gpt-6.2-astra")
	}
	if !hasModel(byID["aws_bedrock_mantle"], "anthropic/claude-opus-5.5") {
		t.Fatalf("expected aws_bedrock_mantle to map live catalog model anthropic/claude-opus-5.5")
	}
	if !hasModel(byID["zai_coding_plan"], "z-ai/glm-5.3") {
		t.Fatalf("expected zai_coding_plan to map live catalog model z-ai/glm-5.3")
	}
}

func seedSellerTestOffer(t *testing.T, st *Store, v *Vault, offerID, accountID, keySuffix string) {
	t.Helper()
	rawKey := "sk-queue-" + keySuffix
	ct, err := v.Encrypt(rawKey, OfferAAD(accountID, offerID, "openai", "https://api.openai.com/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOffer(context.Background(), Offer{
		ID:              offerID,
		SellerAccountID: accountID,
		ProviderID:      "openai",
		BaseURL:         "https://api.openai.com/v1",
		RouteKind:       RouteKindOpenAI,
		Model:           "openai/gpt-5.4",
		UpstreamModel:   "gpt-5.4",
		EncryptedKey:    ct,
		KeyFingerprint:  v.KeyFingerprint(rawKey),
		KeyLast4:        rawKey[len(rawKey)-4:],
		PricingMode:     PricingModeBuyback,
		CostMultiplier:  0.90,
		CapDailyUSD:     1000,
		PayoutAddress:   "0x7a3e00000000000000000000000000000000c91f",
		Status:          OfferStatusActive,
		Healthy:         true,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorPayoutQueueLifecycleAndFailRelease(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	seedSellerTestOffer(t, st, v, "off_q1", "acct_q", "1111")

	now := time.Now().UTC()
	addr := "0x7a3e00000000000000000000000000000000c91f"
	if ok, err := st.RecordEarning(ctx, EarningRecord{
		OfferID:         "off_q1",
		SellerAccountID: "acct_q",
		RequestID:       "req_q1",
		Model:           "openai/gpt-5.4",
		SellerEarnedUSD: 1.25,
		PayoutAddress:   addr,
		CreatedAt:       now,
	}); err != nil || !ok {
		t.Fatalf("RecordEarning failed: ok=%v err=%v", ok, err)
	}

	queueCfg := PayoutSignerConfig{
		OperatorQueueEnabled: true,
		MaxPayoutPerTxUSD:    500,
		MaxPayoutPerDayUSD:   2500,
	}

	// self_submit still fails closed when only OperatorQueueEnabled is true.
	if _, err := WithdrawPayout(ctx, st, "acct_q", addr, "self_submit", queueCfg, now); !errors.Is(err, ErrPayoutsNotConfigured) {
		t.Fatalf("expected ErrPayoutsNotConfigured for self_submit, got %v", err)
	}

	// Sponsored withdraw creates a queued batch with empty tx_hash and updates in_flight_usdc.
	p, err := WithdrawPayout(ctx, st, "acct_q", addr, "sponsored", queueCfg, now)
	if err != nil {
		t.Fatalf("WithdrawPayout queued: %v", err)
	}
	if p.Status != "queued" || p.TxHash != "" || p.AmountUSDC != 1.25 {
		t.Fatalf("unexpected queued payout: %+v", p)
	}

	sum, err := GetPayoutSummary(ctx, st, "acct_q", now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.AvailableUSDC != 0 || sum.InFlightUSDC != 1.25 || sum.PaidUSDC != 0 {
		t.Fatalf("unexpected summary after queue: %+v", sum)
	}

	// MarkPayoutPaid rejects invalid tx hashes.
	if _, err := st.MarkPayoutPaid(ctx, p.ID, "not-a-tx", now.Add(time.Minute)); !errors.Is(err, ErrInvalidTxHash) {
		t.Fatalf("expected ErrInvalidTxHash, got %v", err)
	}

	validHash := "0x" + strings.Repeat("ab", 32)
	paid, err := st.MarkPayoutPaid(ctx, p.ID, validHash, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}
	if paid.Status != "paid" || paid.TxHash != validHash {
		t.Fatalf("unexpected paid payout: %+v", paid)
	}
	sum, _ = GetPayoutSummary(ctx, st, "acct_q", now.Add(2*time.Minute))
	if sum.InFlightUSDC != 0 || sum.PaidUSDC != 1.25 {
		t.Fatalf("unexpected summary after mark-paid: %+v", sum)
	}

	// Second earning -> fail & release back to available_usdc.
	if ok, err := st.RecordEarning(ctx, EarningRecord{
		OfferID:         "off_q1",
		SellerAccountID: "acct_q",
		RequestID:       "req_q2",
		Model:           "openai/gpt-5.4",
		SellerEarnedUSD: 2.50,
		PayoutAddress:   addr,
		CreatedAt:       now.Add(3 * time.Minute),
	}); err != nil || !ok {
		t.Fatalf("RecordEarning q2 failed: ok=%v err=%v", ok, err)
	}
	p2, err := WithdrawPayout(ctx, st, "acct_q", addr, "", queueCfg, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("second WithdrawPayout: %v", err)
	}
	failed, err := st.FailPayoutAndRelease(ctx, p2.ID, "gas_spike_retry", now.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("FailPayoutAndRelease: %v", err)
	}
	if failed.Status != "failed" {
		t.Fatalf("expected failed status, got %s", failed.Status)
	}
	if _, err := st.MarkPayoutPaid(ctx, p2.ID, validHash, now.Add(6*time.Minute)); !errors.Is(err, ErrInvalidPayoutTransition) {
		t.Fatalf("expected ErrInvalidPayoutTransition on failed payout, got %v", err)
	}
	sum, _ = GetPayoutSummary(ctx, st, "acct_q", now.Add(6*time.Minute))
	if sum.AvailableUSDC != 2.50 || sum.InFlightUSDC != 0 || sum.PaidUSDC != 1.25 {
		t.Fatalf("expected earnings restored after fail release, got %+v", sum)
	}

	list, err := st.ListAdminPayouts(ctx, "", 20)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAdminPayouts len=%d err=%v", len(list), err)
	}
}

func TestPayoutMinCapsAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	seedSellerTestOffer(t, st, v, "off_cap", "acct_cap", "2222")

	now := time.Now().UTC()
	addr := "0x7a3e00000000000000000000000000000000c91f"
	cfg := PayoutSignerConfig{
		OperatorQueueEnabled: true,
		MaxPayoutPerTxUSD:    5.00,
		MaxPayoutPerDayUSD:   6.00,
	}

	// Below $0.01 minimum -> ErrMinPayoutNotMet.
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_cap", SellerAccountID: "acct_cap", RequestID: "req_tiny",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 0.005, PayoutAddress: addr, CreatedAt: now,
	})
	if _, err := WithdrawPayout(ctx, st, "acct_cap", addr, "sponsored", cfg, now); !errors.Is(err, ErrMinPayoutNotMet) {
		t.Fatalf("expected ErrMinPayoutNotMet, got %v", err)
	}

	// Partial batching above MaxPayoutPerTxUSD ($5.00): two separate $3.00 rows batch sequentially without deadlocking!
	seedSellerTestOffer(t, st, v, "off_part", "acct_part", "2223")
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_part", SellerAccountID: "acct_part", RequestID: "req_p1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 3.00, PayoutAddress: addr, CreatedAt: now,
	})
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_part", SellerAccountID: "acct_part", RequestID: "req_p2",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 3.00, PayoutAddress: addr, CreatedAt: now.Add(time.Second),
	})
	partialPayout, err := WithdrawPayout(ctx, st, "acct_part", addr, "sponsored", cfg, now)
	if err != nil || partialPayout.AmountUSDC != 3.00 {
		t.Fatalf("expected partial batch of $3.00 within $5 cap, got %+v err=%v", partialPayout, err)
	}
	partialPayout2, err := WithdrawPayout(ctx, st, "acct_part", addr, "sponsored", PayoutSignerConfig{
		OperatorQueueEnabled: true,
		MaxPayoutPerTxUSD:    5.00,
		MaxPayoutPerDayUSD:   10.00,
	}, now.Add(2*time.Second))
	if err != nil || partialPayout2.AmountUSDC != 3.00 {
		t.Fatalf("expected second partial batch of $3.00, got %+v err=%v", partialPayout2, err)
	}

	// Oversized single row (> $5.00) still enforces ErrPayoutCapExceeded.
	seedSellerTestOffer(t, st, v, "off_bigrow", "acct_bigrow", "2224")
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_bigrow", SellerAccountID: "acct_bigrow", RequestID: "req_big_single",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 5.50, PayoutAddress: addr, CreatedAt: now,
	})
	if _, err := WithdrawPayout(ctx, st, "acct_bigrow", addr, "sponsored", cfg, now); !errors.Is(err, ErrPayoutCapExceeded) {
		t.Fatalf("expected ErrPayoutCapExceeded for single row above per-tx limit, got %v", err)
	}

	// Daily rolling 24h cap ($6.00) test on a clean store & account.
	stDay := testStore(t)
	seedSellerTestOffer(t, stDay, v, "off_day", "acct_day", "3333")
	_, _ = stDay.RecordEarning(ctx, EarningRecord{
		OfferID: "off_day", SellerAccountID: "acct_day", RequestID: "req_d1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 4.00, PayoutAddress: addr, CreatedAt: now,
	})
	if _, err := WithdrawPayout(ctx, stDay, "acct_day", addr, "sponsored", cfg, now); err != nil {
		t.Fatalf("first withdraw within day cap failed: %v", err)
	}
	_, _ = stDay.RecordEarning(ctx, EarningRecord{
		OfferID: "off_day", SellerAccountID: "acct_day", RequestID: "req_d2",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 2.50, PayoutAddress: addr, CreatedAt: now.Add(time.Minute),
	})
	if _, err := WithdrawPayout(ctx, stDay, "acct_day", addr, "sponsored", cfg, now.Add(time.Minute)); !errors.Is(err, ErrPayoutCapExceeded) {
		t.Fatalf("expected ErrPayoutCapExceeded for daily rolling limit, got %v", err)
	}

	// Concurrent WithdrawPayout race: only 1 succeeds, others get ErrNoAvailableEarnings.
	seedSellerTestOffer(t, st, v, "off_race", "acct_race", "4444")
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_race", SellerAccountID: "acct_race", RequestID: "req_r1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 2.00, PayoutAddress: addr, CreatedAt: now,
	})
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := WithdrawPayout(ctx, st, "acct_race", addr, "sponsored", PayoutSignerConfig{
				OperatorQueueEnabled: true,
				MaxPayoutPerTxUSD:    500,
				MaxPayoutPerDayUSD:   2500,
			}, now)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	successes := 0
	for err := range errs {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrNoAvailableEarnings) {
			t.Fatalf("unexpected concurrent withdraw error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("expected exactly 1 concurrent withdraw success, got %d", successes)
	}
}

func TestResolvePublicDialIPsBlocksPrivateTargets(t *testing.T) {
	ctx := context.Background()
	for _, addr := range []string{
		"127.0.0.1:443",
		"169.254.169.254:443",
		"10.0.0.1:443",
		"100.64.0.1:443",
		"0.1.2.3:443",
		"198.18.0.1:443",
		"240.0.0.1:443",
		"[::1]:443",
		"[64:ff9b::169.254.169.254]:443",
	} {
		if _, _, err := ResolvePublicDialIPs(ctx, addr); err == nil {
			t.Fatalf("expected ResolvePublicDialIPs to reject private address %s", addr)
		} else if _, err := netip.ParseAddrPort(addr); err != nil {
			t.Fatalf("invalid test addr %s: %v", addr, err)
		}
	}
}

func TestAuditHardeningInvariants(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)

	// 1. Canonical OfferAAD rejects cross-offer/cross-account tampering.
	aad1 := OfferAAD("acct_1", "off_1", "openai", "https://api.openai.com/v1")
	aad2 := OfferAAD("acct_2", "off_1", "openai", "https://api.openai.com/v1")
	ct, err := v.Encrypt("sk-aad-secret-1234", aad1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Decrypt(ct, aad2); !errors.Is(err, ErrVaultDecrypt) {
		t.Fatalf("expected ErrVaultDecrypt on cross-account AAD transplant, got %v", err)
	}

	// 2. BuildCatalogProviders preserves curated provider-specific UpstreamModelIDs (never clobbered by primary hint).
	cat := BuildCatalogProviders([]CatalogModelHint{
		{ModelID: "anthropic/claude-sonnet-4.6", UpstreamID: "accounts/fireworks/models/claude-override"},
		{ModelID: "deepseek/deepseek-v3.2", UpstreamID: "accounts/fireworks/models/deepseek-v3p2"},
	})
	byID := make(map[string]ProviderSpec, len(cat))
	for _, p := range cat {
		byID[p.ID] = p
	}
	findUp := func(p ProviderSpec, mID string) string {
		for _, m := range p.SupportedModels {
			if m.ModelID == mID {
				return m.UpstreamModelID
			}
		}
		return ""
	}
	if got := findUp(byID["aws_bedrock_mantle"], "anthropic/claude-sonnet-4.6"); got != "anthropic.claude-sonnet-4-6-v1" {
		t.Fatalf("expected curated Bedrock upstream model preserved, got %q", got)
	}
	if got := findUp(byID["deepseek"], "deepseek/deepseek-v3.2"); got != "deepseek-chat" {
		t.Fatalf("expected curated DeepSeek upstream model preserved, got %q", got)
	}

	// 3. probeModelMatches rejects weaker variant suffixes while allowing dated snapshots.
	exp := ProviderModel{ModelID: "openai/gpt-5.4", UpstreamModelID: "gpt-5.4"}
	if probeModelMatches(exp, "gpt-5.4-mini") || probeModelMatches(exp, "gpt-5.4-nano") || probeModelMatches(exp, "g") {
		t.Fatal("probeModelMatches must reject weaker variants or truncated prefixes")
	}
	if !probeModelMatches(exp, "gpt-5.4-2026-08-01") || !probeModelMatches(exp, "gpt-5.4-20260801") {
		t.Fatal("probeModelMatches must accept strict dated snapshot suffixes")
	}

	// 4. ResolveProviderBaseURL rejects unlisted AWS Bedrock / GCP regions.
	if _, _, err := ResolveProviderBaseURL("aws_bedrock_mantle", "sa-east-1", ""); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected unlisted aws region rejected, got %v", err)
	}
	if _, _, err := ResolveProviderBaseURL("gcp_vertex", "me-central1", "my-project-123"); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected unlisted gcp region rejected, got %v", err)
	}

	// 5. Atomic health preservation for paused/deleted offers, Fail-closed AcquireSlot, and chronic-failure PATCH block.
	now := time.Now().UTC()
	seedSellerTestOffer(t, st, v, "off_pause", "acct_health", "5555")
	inactive := OfferStatusInactive
	if _, err := st.UpdateOffer(ctx, "acct_health", "off_pause", OfferPatch{Status: &inactive}); err != nil {
		t.Fatal(err)
	}
	book := NewOrderBook(st, v, 20*time.Second)
	_ = book.Reload(ctx)
	if _, ok := book.AcquireSlot("off_pause", now); ok {
		t.Fatal("expected AcquireSlot to fail closed on inactive/unlisted offer")
	}
	updatedFail, err := st.RecordOfferFailureTx(ctx, "off_pause", 429, "rate_limited", now)
	if err != nil || updatedFail.Status != OfferStatusInactive {
		t.Fatalf("expected inactive status preserved on RecordOfferFailureTx, got %s err=%v", updatedFail.Status, err)
	}
	if _, err := book.RecordFailure(ctx, "off_nonexistent", 500, "err", now); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("expected ErrOfferNotFound on deleted offer, got %v", err)
	}

	// Chronic-failure offer cannot be reactivated via PATCH UpdateOffer.
	seedSellerTestOffer(t, st, v, "off_ret", "acct_health", "6666")
	for i := 0; i < ChronicFailureCount-1; i++ {
		_, _ = st.RecordOfferFailureTx(ctx, "off_ret", 401, "bad_key", now.Add(time.Duration(i)*time.Hour))
	}
	ret, err := st.RecordOfferFailureTx(ctx, "off_ret", 401, "bad_key", now.Add(8*24*time.Hour))
	if err != nil || ret.Status != OfferStatusChronicFailure {
		t.Fatalf("expected retired status, got %+v err=%v", ret, err)
	}
	active := OfferStatusActive
	if _, err := st.UpdateOffer(ctx, "acct_health", "off_ret", OfferPatch{Status: &active}); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("expected ErrInvalidOffer when PATCH tries to reactivate chronic_failure, got %v", err)
	}

	// 6. Midnight UTC out-of-order RecordEarning must not wipe new day's daily_spent_usd.
	seedSellerTestOffer(t, st, v, "off_midday", "acct_day2", "7777")
	d2 := time.Date(2026, 12, 13, 0, 1, 0, 0, time.UTC)
	d1 := time.Date(2026, 12, 12, 23, 59, 59, 0, time.UTC)
	_, _ = st.RecordEarning(ctx, EarningRecord{OfferID: "off_midday", SellerAccountID: "acct_day2", RequestID: "req_newday", Model: "openai/gpt-5.4", SellerEarnedUSD: 2.00, CreatedAt: d2})
	_, _ = st.RecordEarning(ctx, EarningRecord{OfferID: "off_midday", SellerAccountID: "acct_day2", RequestID: "req_prevday", Model: "openai/gpt-5.4", SellerEarnedUSD: 1.00, CreatedAt: d1})
	afterMid, _ := st.GetOffer(ctx, "off_midday")
	if afterMid.DailySpentDay != "2026-12-13" || afterMid.DailySpentUSD != 2.00 {
		t.Fatalf("out-of-order prior-day earning corrupted daily_spent: day=%s usd=%.2f", afterMid.DailySpentDay, afterMid.DailySpentUSD)
	}

	// 7. self_submit stays fail-closed even when HotWalletConfigured == true; duplicate tx_hash rejected.
	if _, err := WithdrawPayout(ctx, st, "acct_day2", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSelfSubmit, PayoutSignerConfig{HotWalletConfigured: true}, now); !errors.Is(err, ErrPayoutsNotConfigured) {
		t.Fatalf("expected ErrPayoutsNotConfigured for self_submit without dev stub signer, got %v", err)
	}
	po1, err := WithdrawPayout(ctx, st, "acct_day2", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSponsored, PayoutSignerConfig{OperatorQueueEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	dupHash := "0x" + strings.Repeat("ee", 32)
	if _, err := st.MarkPayoutPaid(ctx, po1.ID, dupHash, now); err != nil {
		t.Fatal(err)
	}
	seedSellerTestOffer(t, st, v, "off_mid2", "acct_day3", "8888")
	_, _ = st.RecordEarning(ctx, EarningRecord{OfferID: "off_mid2", SellerAccountID: "acct_day3", RequestID: "req_dup_tx", Model: "openai/gpt-5.4", SellerEarnedUSD: 1.00, CreatedAt: now})
	po2, err := WithdrawPayout(ctx, st, "acct_day3", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSponsored, PayoutSignerConfig{OperatorQueueEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkPayoutPaid(ctx, po2.ID, dupHash, now); !errors.Is(err, ErrDuplicateTxHash) {
		t.Fatalf("expected ErrDuplicateTxHash reusing tx_hash, got %v", err)
	}

	// 8. SIWE challenge IP cap (20) & pruning.
	for i := 0; i < DefaultMaxChallengeIP; i++ {
		if _, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "203.0.113.10", DefaultMaxChallengeIP, now); err != nil {
			t.Fatalf("challenge %d failed: %v", i, err)
		}
	}
	if _, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "203.0.113.10", DefaultMaxChallengeIP, now); !errors.Is(err, ErrChallengeRateLimited) {
		t.Fatalf("expected ErrChallengeRateLimited on 21st challenge, got %v", err)
	}
	// After TTL expiry, saving prunes expired rows so the IP succeeds again.
	if _, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "203.0.113.10", DefaultMaxChallengeIP, now.Add(time.Hour)); err != nil {
		t.Fatalf("expected expired challenges pruned cleanly, got %v", err)
	}
}

func TestRound2HardeningInvariants(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	v := testVault(t)
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)

	// 1. Consumed SIWE challenges stay counted against maxPerIP until TTL expiry (Sybil prevention).
	for i := 0; i < DefaultMaxChallengeIP; i++ {
		ch, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "198.51.100.77", DefaultMaxChallengeIP, now)
		if err != nil {
			t.Fatalf("challenge %d: %v", i, err)
		}
		if _, err := st.ConsumeSIWEChallenge(ctx, ch.Nonce, now); err != nil {
			t.Fatalf("ConsumeSIWEChallenge %d: %v", i, err)
		}
	}
	if _, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "198.51.100.77", DefaultMaxChallengeIP, now.Add(time.Minute)); !errors.Is(err, ErrChallengeRateLimited) {
		t.Fatalf("expected consumed challenges to keep counting until expiry, got %v", err)
	}
	if _, err := CreateSIWEChallengeWithCap(ctx, st, "0x7a3e00000000000000000000000000000000c91f", "198.51.100.77", DefaultMaxChallengeIP, now.Add(siweChallengeTTL+time.Second)); err != nil {
		t.Fatalf("expected consumed challenges pruned after expiry, got %v", err)
	}

	// 2. Two-step PATCH out of system:chronic_failure (chronic -> inactive -> active) rejected.
	seedSellerTestOffer(t, st, v, "off_r2_ret", "acct_r2", "1111")
	for i := 0; i < ChronicFailureCount-1; i++ {
		_, _ = st.RecordOfferFailureTx(ctx, "off_r2_ret", 401, "bad_key", now.Add(time.Duration(i)*time.Hour))
	}
	ret, err := st.RecordOfferFailureTx(ctx, "off_r2_ret", 401, "bad_key", now.Add(8*24*time.Hour))
	if err != nil || ret.Status != OfferStatusChronicFailure {
		t.Fatalf("expected retired status, got %+v err=%v", ret, err)
	}
	inactive := OfferStatusInactive
	if _, err := st.UpdateOffer(ctx, "acct_r2", "off_r2_ret", OfferPatch{Status: &inactive}); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("expected ErrInvalidOffer when PATCH tries chronic_failure -> inactive, got %v", err)
	}

	// 3. Case-insensitive duplicate tx_hash rejected.
	seedSellerTestOffer(t, st, v, "off_tx1", "acct_tx1", "2222")
	_, _ = st.RecordEarning(ctx, EarningRecord{OfferID: "off_tx1", SellerAccountID: "acct_tx1", RequestID: "req_tx1", Model: "openai/gpt-5.4", SellerEarnedUSD: 1.00, CreatedAt: now})
	po1, err := WithdrawPayout(ctx, st, "acct_tx1", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSponsored, PayoutSignerConfig{OperatorQueueEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	lowerHash := "0x" + strings.Repeat("ab", 32)
	if _, err := st.MarkPayoutPaid(ctx, po1.ID, lowerHash, now); err != nil {
		t.Fatal(err)
	}
	seedSellerTestOffer(t, st, v, "off_tx2", "acct_tx2", "3333")
	_, _ = st.RecordEarning(ctx, EarningRecord{OfferID: "off_tx2", SellerAccountID: "acct_tx2", RequestID: "req_tx2", Model: "openai/gpt-5.4", SellerEarnedUSD: 1.00, CreatedAt: now})
	po2, err := WithdrawPayout(ctx, st, "acct_tx2", "0x7a3e00000000000000000000000000000000c91f", PayoutModeSponsored, PayoutSignerConfig{OperatorQueueEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	upperHash := "0x" + strings.Repeat("AB", 32)
	if _, err := st.MarkPayoutPaid(ctx, po2.ID, upperHash, now); !errors.Is(err, ErrDuplicateTxHash) {
		t.Fatalf("expected ErrDuplicateTxHash on uppercase duplicate tx_hash, got %v", err)
	}

	// 4. cap_daily_usd bounds & NaN/Inf rejected on CreateOffer and UpdateOffer.
	for _, badCap := range []float64{-1, MaxCapDailyUSD + 1, math.NaN(), math.Inf(1)} {
		c := badCap
		if _, err := st.UpdateOffer(ctx, "acct_tx1", "off_tx1", OfferPatch{CapDailyUSD: &c}); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("expected ErrInvalidOffer on UpdateOffer cap_daily_usd=%v, got %v", badCap, err)
		}
		enc, _ := v.Encrypt("sk-test-cap-validation-1234", OfferAAD("acct_tx1", "off_badcap", "openai", "https://api.openai.com/v1"))
		if _, err := st.CreateOffer(ctx, Offer{
			ID: "off_badcap", SellerAccountID: "acct_tx1", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
			RouteKind: RouteKindOpenAI, Model: "openai/gpt-5.4", UpstreamModel: "gpt-5.4",
			EncryptedKey: enc, KeyFingerprint: "fp_badcap_" + fmtCapName(badCap), KeyLast4: "1234",
			PricingMode: PricingModeBuyback, CapDailyUSD: badCap,
		}); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("expected ErrInvalidOffer on CreateOffer cap_daily_usd=%v, got %v", badCap, err)
		}
	}

	// 5. AcquireSlot rejects offers in backoff or exhausted daily cap, and AccrualWorker.Persist is idempotent.
	seedSellerTestOffer(t, st, v, "off_cap_slot", "acct_slot", "4444")
	capOne := 1.00
	if _, err := st.UpdateOffer(ctx, "acct_slot", "off_cap_slot", OfferPatch{CapDailyUSD: &capOne}); err != nil {
		t.Fatal(err)
	}
	book := NewOrderBook(st, v, 20*time.Second)
	if err := book.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	w := NewAccrualWorker(st, book, 16)
	in := AccrualInput{
		OfferID: "off_cap_slot", SellerAccountID: "acct_slot", RequestID: "req_persist_idem",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 1.00, CreatedAt: now,
	}
	if err := w.Persist(ctx, in); err != nil {
		t.Fatalf("first Persist: %v", err)
	}
	if err := w.Persist(ctx, in); err != nil {
		t.Fatalf("replay Persist: %v", err)
	}
	sum, _ := st.GetEarningsSummary(ctx, "acct_slot", 10)
	if sum.EarnedUSD != 1.00 {
		t.Fatalf("expected idempotent Persist total 1.00, got %.6f", sum.EarnedUSD)
	}
	if _, ok := book.AcquireSlot("off_cap_slot", now); ok {
		t.Fatal("expected AcquireSlot to reject offer with exhausted daily cap")
	}

	seedSellerTestOffer(t, st, v, "off_backoff_slot", "acct_slot", "5555")
	_ = book.Reload(ctx)
	if _, err := book.RecordFailure(ctx, "off_backoff_slot", 429, "rate_limited", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := book.AcquireSlot("off_backoff_slot", now.Add(time.Second)); ok {
		t.Fatal("expected AcquireSlot to reject offer in active backoff")
	}

	// 6. BindPayoutWalletIfUnset never overwrites an existing bound wallet.
	addrA := "0x7a3e00000000000000000000000000000000c91f"
	addrB := "0x8888000000000000000000000000000000008888"
	gotAddr, created, err := st.BindPayoutWalletIfUnset(ctx, "acct_bind_atomic", addrA, "paste")
	if err != nil || !created || gotAddr != addrA {
		t.Fatalf("first BindPayoutWalletIfUnset = (%q, %v, %v)", gotAddr, created, err)
	}
	gotAddr2, created2, err := st.BindPayoutWalletIfUnset(ctx, "acct_bind_atomic", addrB, "paste")
	if err != nil || created2 || gotAddr2 != addrA {
		t.Fatalf("second BindPayoutWalletIfUnset should preserve %q without overwrite, got (%q, %v, %v)", addrA, gotAddr2, created2, err)
	}

	// 7. BuildCatalogProviders Pass 2 resets aggregator UpstreamModelID to canonical ModelID
	//    instead of leaking a foreign upstream's vendor-specific UpstreamID.
	r3Provs := BuildCatalogProviders([]CatalogModelHint{
		{
			ModelID:         "deepseek/deepseek-v4",
			UpstreamID:      "accounts/fireworks/models/deepseek-v4",
			UpstreamBaseURL: "https://api.fireworks.ai/inference/v1",
		},
	})
	r3ByID := make(map[string]ProviderSpec, len(r3Provs))
	for _, p := range r3Provs {
		r3ByID[p.ID] = p
	}
	findUp := func(p ProviderSpec, mID string) string {
		for _, m := range p.SupportedModels {
			if m.ModelID == mID {
				return m.UpstreamModelID
			}
		}
		return ""
	}
	if got := findUp(r3ByID["fireworks"], "deepseek/deepseek-v4"); got != "accounts/fireworks/models/deepseek-v4" {
		t.Fatalf("expected Pass 1 direct match on fireworks to keep exact UpstreamID, got %q", got)
	}
	if got := findUp(r3ByID["openrouter"], "deepseek/deepseek-v4"); got != "deepseek/deepseek-v4" {
		t.Fatalf("expected Pass 2 aggregator openrouter to use canonical ModelID, got %q", got)
	}
	if got := findUp(r3ByID["deepseek"], "deepseek/deepseek-v4"); got != "deepseek-v4" {
		t.Fatalf("expected Pass 2 direct lab deepseek to strip vendor prefix, got %q", got)
	}
}

func fmtCapName(v float64) string {
	switch {
	case math.IsNaN(v):
		return "nan"
	case math.IsInf(v, 1):
		return "inf"
	default:
		return strings.ReplaceAll(strings.TrimSpace(time.Now().Format("150405.000")), ".", "")
	}
}
