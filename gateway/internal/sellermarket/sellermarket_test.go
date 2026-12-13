package sellermarket

import (
	"context"
	"encoding/json"
	"errors"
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
	ct, err := v.Encrypt(rawKey, "openai")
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

	// Above MaxPayoutPerTxUSD ($5.00) -> ErrPayoutCapExceeded.
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_cap", SellerAccountID: "acct_cap", RequestID: "req_big",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 5.50, PayoutAddress: addr, CreatedAt: now,
	})
	if _, err := WithdrawPayout(ctx, st, "acct_cap", addr, "sponsored", cfg, now); !errors.Is(err, ErrPayoutCapExceeded) {
		t.Fatalf("expected ErrPayoutCapExceeded for per-tx limit, got %v", err)
	}

	// Daily rolling 24h cap ($6.00) test on a clean account.
	seedSellerTestOffer(t, st, v, "off_day", "acct_day", "3333")
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_day", SellerAccountID: "acct_day", RequestID: "req_d1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 4.00, PayoutAddress: addr, CreatedAt: now,
	})
	if _, err := WithdrawPayout(ctx, st, "acct_day", addr, "sponsored", cfg, now); err != nil {
		t.Fatalf("first withdraw within day cap failed: %v", err)
	}
	_, _ = st.RecordEarning(ctx, EarningRecord{
		OfferID: "off_day", SellerAccountID: "acct_day", RequestID: "req_d2",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 2.50, PayoutAddress: addr, CreatedAt: now.Add(time.Minute),
	})
	if _, err := WithdrawPayout(ctx, st, "acct_day", addr, "sponsored", cfg, now.Add(time.Minute)); !errors.Is(err, ErrPayoutCapExceeded) {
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
		"[::1]:443",
	} {
		if _, _, err := ResolvePublicDialIPs(ctx, addr); err == nil {
			t.Fatalf("expected ResolvePublicDialIPs to reject private address %s", addr)
		} else if _, err := netip.ParseAddrPort(addr); err != nil {
			t.Fatalf("invalid test addr %s: %v", addr, err)
		}
	}
}
