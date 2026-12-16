package sellermarket

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func testVault(t *testing.T) *Vault {
	t.Helper()
	return NewTestVault(t)
}

func TestVaultEnvelopeEncryptionAndCanaryRedaction(t *testing.T) {
	v := testVault(t)
	canary := "sk-canary-9f8e7d6c5b4a3210-secret-never-leak"

	aad := OfferAAD("acct_1", "off_1", "anthropic", "https://api.anthropic.com/v1")
	ct1, err := v.Encrypt(canary, aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	ct2, err := v.Encrypt(canary, aad)
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("expected distinct per-key DEK/nonce ciphertexts")
	}
	if strings.Contains(ct1, canary) || strings.Contains(ct1, "canary") {
		t.Fatal("ciphertext leaked canary plaintext")
	}

	pt, err := v.Decrypt(ct1, aad)
	if err != nil || pt != canary {
		t.Fatalf("Decrypt = %q, err=%v; want %q", pt, err, canary)
	}
	if _, err := v.Decrypt(ct1, OfferAAD("acct_2", "off_1", "anthropic", "https://api.anthropic.com/v1")); !errors.Is(err, ErrVaultDecrypt) {
		t.Fatalf("expected ErrVaultDecrypt on mismatched AAD, got %v", err)
	}
	if OfferAAD("acct|off_1", "x", "openai", "https://api.openai.com/v1") == OfferAAD("acct", "off_1|x", "openai", "https://api.openai.com/v1") {
		t.Fatal("expected OfferAAD length prefixing to prevent delimiter collisions")
	}

	if got := KeyLast4(canary); got != "leak" {
		t.Fatalf("expected KeyLast4 = leak, got %q", got)
	}
	if got := KeyLast4("abcd"); got != "" {
		t.Fatalf("expected short KeyLast4 redacted to empty, got %q", got)
	}
	redacted := RedactKey("upstream rejected key "+canary+" with 401", canary)
	if strings.Contains(redacted, canary) || strings.Contains(redacted, "sk-canary") {
		t.Fatalf("RedactKey failed to scrub canary: %s", redacted)
	}

	// Uninitialized vault KeyFingerprint must panic instead of returning "".
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		var nilVault *Vault
		_ = nilVault.KeyFingerprint("sk-test")
	}()
	if !didPanic {
		t.Fatal("expected nil Vault.KeyFingerprint to panic loudly")
	}
}

func TestCuratedProvidersAndSSRFGuard(t *testing.T) {
	providers := CuratedProviders()
	required := []string{
		"anthropic", "openai", "google_ai_studio", "moonshot", "zai", "zai_coding",
		"mistral", "alibaba_dashscope_cn", "meta_llama",
		"aws_bedrock_mantle", "venice",
		"openrouter", "together", "fireworks", "deepseek",
		"groq", "akashml", "concentrate", "bankr",
		"uncensored_ai", "mordiem", "engy", "capminal",
		"baseten", "ollama_cloud", "morpheus", "cheaperinference", "jatevo",
		"aiflow", "dolphin", "blazeapi", "inferhub", "neuralwatt",
		"oneapi", "orbio", "pareto_inference", "dot", "zerog_compute",
		"nararouter", "softforge",
	}
	byID := make(map[string]ProviderSpec, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	for _, id := range required {
		p, ok := byID[id]
		if !ok {
			t.Errorf("missing required curated provider %q", id)
			continue
		}
		if p.Verified && !p.LiveRoutingSupported {
			t.Errorf("provider %q has Verified=true without LiveRoutingSupported=true", id)
		}
		if len(p.SupportedModels) != 0 {
			t.Errorf("provider %q must not duplicate hardcoded catalog models (ADR-002), got %d", id, len(p.SupportedModels))
		}
		if p.LiveRoutingSupported {
			region := ""
			if p.RequiresRegion && len(p.AllowedRegions) > 0 {
				region = p.AllowedRegions[0]
			}
			spec, resolvedURL, err := ResolveProviderBaseURL(id, region)
			if err != nil {
				t.Errorf("ResolveProviderBaseURL(%q, %q) failed: %v", id, region, err)
			} else if spec.ID != id || !strings.HasPrefix(resolvedURL, "https://") {
				t.Errorf("ResolveProviderBaseURL(%q, %q) = (%q, %q), want id=%q https URL", id, region, spec.ID, resolvedURL, id)
			}
			if err := ValidateAllowlistedURL(p, p.BaseURL); err != nil {
				t.Errorf("ValidateAllowlistedURL(%q, %q) failed: %v", id, p.BaseURL, err)
			}
			// Transport-level allowlist must accept /chat/completions on the canonical HTTPS host.
			if u, err := url.Parse(strings.TrimRight(p.BaseURL, "/") + "/chat/completions"); err != nil {
				t.Errorf("parse %q chat URL: %v", id, err)
			} else if err := validateAllowlistedEndpointURL(u); err != nil {
				t.Errorf("validateAllowlistedEndpointURL(%q) failed: %v", u.String(), err)
			}
			// Negative SSRF checks per provider: plain HTTP, forged host, and cross-provider host must be blocked.
			httpURL := strings.Replace(p.BaseURL, "https://", "http://", 1)
			if err := ValidateAllowlistedURL(p, httpURL); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("ValidateAllowlistedURL(%q, %q) expected ErrSSRFBlocked, got %v", id, httpURL, err)
			}
			if err := ValidateAllowlistedURL(p, "https://evil.example.com/v1"); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("ValidateAllowlistedURL(%q, evil host) expected ErrSSRFBlocked, got %v", id, err)
			}
			crossURL := "https://api.openai.com/v1"
			if id == "openai" {
				crossURL = "https://api.deepseek.com/v1"
			}
			if err := ValidateAllowlistedURL(p, crossURL); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("ValidateAllowlistedURL(%q, cross-provider %q) expected ErrSSRFBlocked, got %v", id, crossURL, err)
			}
			// Forged spec struct without unexported hostPattern must still pin to canonical host.
			if err := ValidateAllowlistedURL(ProviderSpec{ID: id, BaseURL: "https://evil.example.com/v1"}, "https://evil.example.com/v1"); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("forged ProviderSpec(%q) expected ErrSSRFBlocked, got %v", id, err)
			}
		}
	}
	if byID["anthropic"].Verified || byID["anthropic"].LiveRoutingSupported {
		t.Error("non-routable anthropic must have LiveRoutingSupported=false, Verified=false")
	}
	if !byID["bankr"].LiveRoutingSupported || byID["bankr"].Verified {
		t.Errorf("bankr expected LiveRoutingSupported=true, Verified=false; got live=%v verified=%v", byID["bankr"].LiveRoutingSupported, byID["bankr"].Verified)
	}
	// Shared-host path pinning: zai (/api/paas/v4) and zai_coding (/api/coding/paas/v4) must reject each other's paths.
	if err := ValidateAllowlistedURL(byID["zai"], byID["zai_coding"].BaseURL); !errors.Is(err, ErrInvalidBaseURL) {
		t.Errorf("expected zai spec to reject zai_coding path with ErrInvalidBaseURL, got %v", err)
	}
	if err := ValidateAllowlistedURL(byID["zai_coding"], byID["zai"].BaseURL); !errors.Is(err, ErrInvalidBaseURL) {
		t.Errorf("expected zai_coding spec to reject zai path with ErrInvalidBaseURL, got %v", err)
	}
	for _, bad := range []string{
		"https://api.z.ai/api/other/v4/chat/completions",
		"https://api.z.ai/api/paas/v4evil/chat/completions",
		"https://api.z.ai/api/coding/paas/v4evil/chat/completions",
	} {
		if badZai, err := url.Parse(bad); err != nil {
			t.Fatalf("parse bad zai url %q: %v", bad, err)
		} else if err := validateAllowlistedEndpointURL(badZai); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected transport allowlist to reject %q with ErrSSRFBlocked, got %v", bad, err)
		}
	}

	// AWS Bedrock Mantle region validation; legacy removed IDs gcp_vertex and
	// zai_coding_plan remain rejected (Z.ai Coding uses canonical id zai_coding
	// with per-offer resale terms acknowledgement per SPEC-056 v0.4.11+).
	spec, u, err := ResolveProviderBaseURL("aws_bedrock_mantle", "us-west-2")
	if err != nil || u != "https://bedrock-mantle.us-west-2.api.aws/v1" || spec.ID != "aws_bedrock_mantle" {
		t.Fatalf("ResolveProviderBaseURL(bedrock): url=%q err=%v", u, err)
	}
	if _, _, err := ResolveProviderBaseURL("aws_bedrock_mantle", "sa-east-1"); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected unlisted aws region rejected, got %v", err)
	}
	for _, removed := range []string{"gcp_vertex", "zai_coding_plan"} {
		if _, ok := LookupProvider(removed); ok {
			t.Fatalf("expected removed provider %q absent from LookupProvider", removed)
		}
		if _, _, err := ResolveProviderBaseURL(removed, "us-central1"); !errors.Is(err, ErrProviderNotSupported) {
			t.Fatalf("expected removed provider %q rejected, got %v", removed, err)
		}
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

	if _, _, err := ResolveProviderBaseURL("unknown_provider", ""); !errors.Is(err, ErrProviderNotSupported) {
		t.Fatalf("expected ErrProviderNotSupported, got %v", err)
	}
	if _, _, err := ResolveProviderBaseURL("anthropic", ""); !errors.Is(err, ErrProviderProtocol) {
		t.Fatalf("expected non-routable anthropic rejected with ErrProviderProtocol, got %v", err)
	}

	// ValidateAllowlistedURL directly enforces region/project/path rules even outside ResolveProviderBaseURL.
	bedrockSpec := byID["aws_bedrock_mantle"]
	if err := ValidateAllowlistedURL(bedrockSpec, "https://bedrock-mantle.sa-east-1.api.aws/v1"); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected ValidateAllowlistedURL to reject unlisted bedrock region, got %v", err)
	}
	if err := ValidateAllowlistedURL(openaiSpec, "https://api.openai.com"); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected ValidateAllowlistedURL to reject bare host URL missing /v1 path, got %v", err)
	}
	// Crafted/deserialized ProviderSpec without unexported hostPattern must still validate against canonical curated rules.
	if err := ValidateAllowlistedURL(ProviderSpec{ID: "openai", BaseURL: "https://evil.example.com/v1"}, "https://evil.example.com/v1"); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected forged openai spec to be rejected by canonical allowlist, got %v", err)
	}
	if err := ValidateAllowlistedURL(ProviderSpec{ID: "aws_bedrock_mantle", BaseURL: "https://bedrock-mantle.sa-east-1.api.aws/v1"}, "https://bedrock-mantle.sa-east-1.api.aws/v1"); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("expected forged bedrock spec with nil hostPattern to reject unlisted region, got %v", err)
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
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`))
		case "Bearer sk-no-quota":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`))
		case "Bearer sk-no-credit":
			w.WriteHeader(http.StatusPaymentRequired)
		case "Bearer sk-redirect":
			http.Redirect(w, r, "https://example.com", http.StatusFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	client := NewTestHTTPClient(t, 5*time.Second)
	prober := NewTestProber(t, client)
	spec, _ := LookupProvider("openai")
	model := ProviderModel{ModelID: "openai/gpt-5.4", UpstreamModelID: "gpt-5.4"}

	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-good-1234"); !res.OK {
		t.Fatalf("expected probe OK, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "short"); res.OK || res.ErrorCode != "invalid_key_format" {
		t.Fatalf("expected invalid_key_format on short key, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-bad-0000"); res.OK || res.ErrorCode != "invalid_key" {
		t.Fatalf("expected invalid_key, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-rate-limit"); res.OK || res.ErrorCode != "rate_limited" {
		t.Fatalf("expected rate_limited, got %+v", res)
	}
	for _, key := range []string{"sk-no-quota", "sk-no-credit"} {
		if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, key); res.OK || res.ErrorCode != "provider_quota_exhausted" {
			t.Fatalf("%s: expected provider_quota_exhausted, got %+v", key, res)
		}
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-wrong-model"); res.OK || res.ErrorCode != "model_mismatch" {
		t.Fatalf("expected model_mismatch, got %+v", res)
	}
	if res := prober.ProbeModel(context.Background(), spec, srv.URL, model, "sk-redirect"); res.OK || res.ErrorCode != "provider_probe_failed" {
		t.Fatalf("expected redirect blocked, got %+v", res)
	}
	anthropicSpec, _ := LookupProvider("anthropic")
	if res := prober.ProbeModel(context.Background(), anthropicSpec, srv.URL, ProviderModel{ModelID: "anthropic/claude-opus-4", UpstreamModelID: "claude-opus-4"}, "sk-ant-123456"); res.OK || res.ErrorCode != "provider_protocol_unsupported" {
		t.Fatalf("expected non-routable anthropic probe rejected with provider_protocol_unsupported, got %+v", res)
	}

	// probeModelMatches rejects weaker variants while accepting strict dated snapshots.
	exp := ProviderModel{ModelID: "openai/gpt-5.4", UpstreamModelID: "gpt-5.4"}
	if probeModelMatches(exp, "gpt-5.4-mini") || probeModelMatches(exp, "gpt-5.4-nano") || probeModelMatches(exp, "g") {
		t.Fatal("probeModelMatches must reject weaker variants or truncated prefixes")
	}
	if !probeModelMatches(exp, "gpt-5.4-2026-08-01") || !probeModelMatches(exp, "gpt-5.4-20260801") {
		t.Fatal("probeModelMatches must accept strict dated snapshot suffixes")
	}
}

func TestDynamicCatalogProviderMappingAndProtocolGuard(t *testing.T) {
	catalog := []CatalogModelHint{
		{ModelID: "openai/gpt-6.2-astra", UpstreamID: "gpt-6.2-astra"},
		{ModelID: "anthropic/claude-opus-5.5", UpstreamID: "claude-opus-5-5"},
		{ModelID: "anthropic/claude-sonnet-4.6", UpstreamID: "anthropic.claude-sonnet-4-6-v1", UpstreamBaseURL: "https://bedrock-mantle.us-east-1.api.aws/v1"},
		{ModelID: "deepseek/deepseek-v3.2", UpstreamID: "deepseek-chat", UpstreamBaseURL: "https://api.deepseek.com/v1"},
		{ModelID: "z-ai/glm-5.3", UpstreamID: "glm-5.3"},
		{ModelID: "deepseek/deepseek-v4", UpstreamID: "accounts/fireworks/models/deepseek-v4", UpstreamBaseURL: "https://api.fireworks.ai/inference/v1"},
		{ModelID: "acme/zai-paas-only", UpstreamID: "zai-paas-v1", UpstreamBaseURL: "https://api.z.ai/api/paas/v4"},
		{ModelID: "meta-llama/llama-3.1-8b-instruct", UpstreamID: "meta-llama/llama-3.1-8b-instruct"},
		{ModelID: "mistralai/mistral-large", UpstreamID: "mistral-large"},
		{ModelID: "qwen/qwen3-32b", UpstreamID: "qwen/qwen3-32b"},
		{ModelID: "x-ai/grok-4.7", UpstreamID: "x-ai/grok-4.7"},
		{ModelID: "acme/custom-model", UpstreamID: "acme-custom-v1"},
	}
	providers := BuildCatalogProviders(catalog)
	byID := make(map[string]ProviderSpec, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	if byID["anthropic"].LiveRoutingSupported || len(byID["anthropic"].SupportedModels) != 0 {
		t.Fatalf("expected direct anthropic non-routable with 0 SupportedModels, got live=%v models=%d", byID["anthropic"].LiveRoutingSupported, len(byID["anthropic"].SupportedModels))
	}
	if !byID["aws_bedrock_mantle"].LiveRoutingSupported {
		t.Fatal("expected aws_bedrock_mantle LiveRoutingSupported=true")
	}
	findUp := func(p ProviderSpec, mID string) string {
		for _, m := range p.SupportedModels {
			if m.ModelID == mID {
				return m.UpstreamModelID
			}
		}
		return ""
	}
	if got := findUp(byID["openai"], "openai/gpt-6.2-astra"); got != "gpt-6.2-astra" {
		t.Fatalf("expected openai direct-lab stripped ID, got %q", got)
	}
	if got := findUp(byID["aws_bedrock_mantle"], "anthropic/claude-opus-5.5"); got == "" {
		t.Fatalf("expected aws_bedrock_mantle to map live catalog model anthropic/claude-opus-5.5")
	}
	if got := findUp(byID["zai"], "z-ai/glm-5.3"); got != "glm-5.3" {
		t.Fatalf("expected zai stripped ID, got %q", got)
	}
	if got := findUp(byID["zai_coding"], "z-ai/glm-5.3"); got != "glm-5.3" {
		t.Fatalf("expected zai_coding stripped ID, got %q", got)
	}
	if got := findUp(byID["alibaba_dashscope_cn"], "qwen/qwen3-32b"); got != "qwen3-32b" {
		t.Fatalf("expected alibaba_dashscope_cn stripped ID, got %q", got)
	}
	if got := findUp(byID["meta_llama"], "meta-llama/llama-3.1-8b-instruct"); got != "llama-3.1-8b-instruct" {
		t.Fatalf("expected meta_llama stripped ID, got %q", got)
	}
	if got := findUp(byID["mistral"], "mistralai/mistral-large"); got != "mistral-large" {
		t.Fatalf("expected mistral stripped ID, got %q", got)
	}
	if got := findUp(byID["groq"], "qwen/qwen3-32b"); got != "qwen/qwen3-32b" {
		t.Fatalf("expected groq canonical model ID, got %q", got)
	}
	if got := findUp(byID["concentrate"], "openai/gpt-6.2-astra"); got != "openai/gpt-6.2-astra" {
		t.Fatalf("expected concentrate canonical model ID, got %q", got)
	}
	if got := findUp(byID["openrouter"], "x-ai/grok-4.7"); got != "x-ai/grok-4.7" {
		t.Fatalf("expected openrouter canonical x-ai/grok-4.7, got %q", got)
	}
	// Groq must not receive Anthropic or DeepSeek models.
	if got := findUp(byID["groq"], "anthropic/claude-opus-5.5"); got != "" {
		t.Fatalf("expected groq not mapped to anthropic, got %q", got)
	}
	if got := findUp(byID["groq"], "deepseek/deepseek-v4"); got != "" {
		t.Fatalf("expected groq not mapped to deepseek, got %q", got)
	}
	// Open-weights gateways (engy, uncensored_ai, akashml) must not be advertised for proprietary labs.
	for _, ow := range []string{
		"engy", "uncensored_ai", "akashml",
		"baseten", "ollama_cloud", "morpheus", "cheaperinference", "jatevo",
		"dolphin", "inferhub", "neuralwatt", "pareto_inference", "zerog_compute", "softforge",
	} {
		if got := findUp(byID[ow], "anthropic/claude-opus-5.5"); got != "" {
			t.Fatalf("expected open-weights gateway %s not mapped to anthropic, got %q", ow, got)
		}
		if got := findUp(byID[ow], "openai/gpt-6.2-astra"); got != "" {
			t.Fatalf("expected open-weights gateway %s not mapped to openai proprietary model, got %q", ow, got)
		}
		if got := findUp(byID[ow], "x-ai/grok-4.7"); got != "" {
			t.Fatalf("expected open-weights gateway %s not mapped to x-ai, got %q", ow, got)
		}
	}
	if got := findUp(byID["aws_bedrock_mantle"], "anthropic/claude-sonnet-4.6"); got != "anthropic.claude-sonnet-4-6-v1" {
		t.Fatalf("expected Pass 1 Bedrock upstream model preserved, got %q", got)
	}
	if got := findUp(byID["deepseek"], "deepseek/deepseek-v3.2"); got != "deepseek-chat" {
		t.Fatalf("expected Pass 1 DeepSeek upstream model preserved, got %q", got)
	}
	if got := findUp(byID["fireworks"], "deepseek/deepseek-v4"); got != "accounts/fireworks/models/deepseek-v4" {
		t.Fatalf("expected Pass 1 direct match on fireworks to keep exact UpstreamID, got %q", got)
	}
	if got := findUp(byID["openrouter"], "deepseek/deepseek-v4"); got != "deepseek/deepseek-v4" {
		t.Fatalf("expected Pass 2 aggregator openrouter to use canonical ModelID, got %q", got)
	}
	if got := findUp(byID["deepseek"], "deepseek/deepseek-v4"); got != "deepseek-v4" {
		t.Fatalf("expected Pass 2 direct lab deepseek to strip vendor prefix, got %q", got)
	}
	if got := findUp(byID["openrouter"], "acme/custom-model"); got != "" {
		t.Fatalf("expected unrecognized catalog model NOT fail-open mapped to openrouter, got %q", got)
	}
	if got := findUp(byID["zai"], "acme/zai-paas-only"); got != "zai-paas-v1" {
		t.Fatalf("expected zai explicit base URL hint matched, got %q", got)
	}
}

func TestDecodeKEKAndNewVaultFromEnv(t *testing.T) {
	raw := bytes.Repeat([]byte{0x5a}, 32)
	hexKEK := fmt.Sprintf("%x", raw)
	stdB64 := base64.StdEncoding.EncodeToString(raw)
	rawStdB64 := base64.RawStdEncoding.EncodeToString(raw)
	urlB64 := base64.URLEncoding.EncodeToString(raw)
	rawURLB64 := base64.RawURLEncoding.EncodeToString(raw)

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"hex", hexKEK},
		{"std_b64", stdB64},
		{"raw_std_b64", rawStdB64},
		{"url_b64", urlB64},
		{"raw_url_b64", rawURLB64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_SELLER_KEK", tc.val)
			t.Setenv(EnvVaultFingerprintKEK, stdB64)
			v, err := NewVaultFromEnvName("TEST_SELLER_KEK")
			if err != nil {
				t.Fatalf("NewVaultFromEnvName(%s): %v", tc.name, err)
			}
			enc, err := v.Encrypt("sk-env-123456", OfferAAD("acct_1", "off_env", "openai", "https://api.openai.com/v1"))
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			plain, err := v.Decrypt(enc, OfferAAD("acct_1", "off_env", "openai", "https://api.openai.com/v1"))
			if err != nil || plain != "sk-env-123456" {
				t.Fatalf("Decrypt mismatch: plain=%q err=%v", plain, err)
			}
		})
	}

	t.Setenv("TEST_SELLER_KEK", "")
	if _, err := NewVaultFromEnvName("TEST_SELLER_KEK"); err == nil {
		t.Fatal("expected error for missing env var")
	}
	t.Setenv("TEST_SELLER_KEK", "too-short")
	if _, err := NewVaultFromEnvName("TEST_SELLER_KEK"); err == nil {
		t.Fatal("expected error for wrong-length KEK")
	}

	// Unpinned single-key and multi-key env vaults MUST fail closed without EnvVaultFingerprintKEK.
	k1 := bytes.Repeat([]byte{0x11}, 32)
	k2 := bytes.Repeat([]byte{0x22}, 32)
	t.Setenv("TEST_SELLER_KEK", base64.StdEncoding.EncodeToString(k1))
	t.Setenv(EnvVaultFingerprintKEK, "")
	if _, err := NewVaultFromEnvName("TEST_SELLER_KEK"); !errors.Is(err, ErrVaultFingerprintMissing) {
		t.Fatalf("expected ErrVaultFingerprintMissing for single-key env without pinned fingerprint secret, got %v", err)
	}
	t.Setenv("TEST_SELLER_KEK", "k2:"+base64.StdEncoding.EncodeToString(k2)+",k1:"+base64.StdEncoding.EncodeToString(k1))
	if _, err := NewVaultFromEnvName("TEST_SELLER_KEK"); !errors.Is(err, ErrVaultFingerprintMissing) {
		t.Fatalf("expected ErrVaultFingerprintMissing when rotating KEK without pinned fingerprint secret, got %v", err)
	}

	// Raw primary + raw _PREVIOUS collide on default kid "k1" and must fail closed instead of dropping old key.
	t.Setenv(EnvVaultFingerprintKEK, base64.StdEncoding.EncodeToString(k1))
	t.Setenv("TEST_SELLER_KEK", base64.StdEncoding.EncodeToString(k2))
	t.Setenv("TEST_SELLER_KEK_PREVIOUS", base64.StdEncoding.EncodeToString(k1))
	if _, err := NewVaultFromEnvName("TEST_SELLER_KEK"); !errors.Is(err, ErrVaultKEKInvalid) {
		t.Fatalf("expected ErrVaultKEKInvalid on duplicate kid across primary and _PREVIOUS, got %v", err)
	}

	// Rotation via k2:<new> + _PREVIOUS=<old_raw> (or inline k2:...,k1:...) decrypts k1 ciphertexts cleanly.
	v1, err := NewVaultKeyring("k1", map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatalf("NewVaultKeyring k1: %v", err)
	}
	aad := OfferAAD("acct_1", "off_rot", "openai", "https://api.openai.com/v1")
	ctK1, err := v1.Encrypt("sk-rotate-old", aad)
	if err != nil {
		t.Fatalf("Encrypt v1: %v", err)
	}
	t.Setenv("TEST_SELLER_KEK", "k2:"+base64.StdEncoding.EncodeToString(k2))
	t.Setenv("TEST_SELLER_KEK_PREVIOUS", base64.StdEncoding.EncodeToString(k1))
	v2, err := NewVaultFromEnvName("TEST_SELLER_KEK")
	if err != nil {
		t.Fatalf("NewVaultFromEnvName rotated with _PREVIOUS: %v", err)
	}
	if got, err := v2.Decrypt(ctK1, aad); err != nil || got != "sk-rotate-old" {
		t.Fatalf("rotated vault failed to decrypt k1 ciphertext via _PREVIOUS: got=%q err=%v", got, err)
	}
	if v2.KeyFingerprint("sk-same") != v1.KeyFingerprint("sk-same") {
		t.Fatal("expected pinned EnvVaultFingerprintKEK to preserve stable key fingerprints across rotation")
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
		"[64:ff9b:1::10.0.0.1]:443",
	} {
		if _, _, err := ResolvePublicDialIPs(ctx, addr); err == nil {
			t.Fatalf("expected ResolvePublicDialIPs to reject private address %s", addr)
		} else if _, err := netip.ParseAddrPort(addr); err != nil {
			t.Fatalf("invalid test addr %s: %v", addr, err)
		}
	}
	if ips, port, err := ResolvePublicDialIPs(ctx, "[64:ff9b::1.1.1.1]:443"); err != nil || port != "443" || len(ips) != 1 {
		t.Fatalf("expected NAT64 public IPv4 target allowed, got ips=%v port=%q err=%v", ips, port, err)
	}
}

func TestIsolatedSellerHTTPClientEnforcesAllowlistEvenWithProxy(t *testing.T) {
	proxyHits := 0
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	client, err := NewIsolatedSellerHTTPClient(TransportOptions{
		ProxyURL: proxySrv.URL,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewIsolatedSellerHTTPClient: %v", err)
	}
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://127.0.0.1/v1/chat/completions",
		"https://evil.example.com/v1/chat/completions",
		"https://bedrock-mantle.sa-east-1.api.aws/v1/chat/completions",
		"https://api.openai.com/",
		"https://api.anthropic.com/v1/messages",
	} {
		if _, err := client.Get(blocked); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected ErrSSRFBlocked for proxied target %q, got %v", blocked, err)
		}
	}
	if proxyHits != 0 {
		t.Fatalf("expected 0 requests reaching proxy for non-allowlisted URLs, got %d", proxyHits)
	}
}
