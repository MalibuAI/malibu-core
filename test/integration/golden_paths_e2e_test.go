package integration

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

func encodeGoldenBase58(input []byte) string {
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	num := new(big.Int).SetBytes(input)
	base := big.NewInt(58)
	zero := big.NewInt(0)
	mod := new(big.Int)
	var chars []byte
	for num.Cmp(zero) > 0 {
		num.DivMod(num, base, mod)
		chars = append(chars, alphabet[mod.Int64()])
	}
	for _, b := range input {
		if b != 0 {
			break
		}
		chars = append(chars, '1')
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func signGoldenEVM(t *testing.T, priv *secp256k1.PrivateKey, msg string) (addrHex, sigHex string) {
	t.Helper()
	uncompressed := priv.PubKey().SerializeUncompressed()
	ah := sha3.NewLegacyKeccak256()
	_, _ = ah.Write(uncompressed[1:])
	addrBytes := ah.Sum(nil)[12:32]
	lower := hex.EncodeToString(addrBytes)
	addrHex = "0x" + lower

	prefix := "\x19Ethereum Signed Message:\n" + strconv.Itoa(len(msg))
	mh := sha3.NewLegacyKeccak256()
	_, _ = mh.Write([]byte(prefix))
	_, _ = mh.Write([]byte(msg))
	compact := dcrecdsa.SignCompact(priv, mh.Sum(nil), false)
	rsv := make([]byte, 65)
	copy(rsv[:64], compact[1:65])
	rsv[64] = compact[0]
	return addrHex, "0x" + hex.EncodeToString(rsv)
}

func postUnauthJSON(t *testing.T, baseURL, path, body string) (int, []byte) {
	t.Helper()
	resp, err := http.Post(baseURL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// TestGoldenPath_BuyerAuth_SeededDB verifies the buyer-auth golden path end-to-end
// on a seeded gateway SQLite DB: demo session -> API key rotation -> old key
// rejected -> new key works on /v1/usage -> revoke -> rejected.
func TestGoldenPath_BuyerAuth_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true})
	defer s.shutdown()

	// 1. Seeded API key accesses /v1/usage
	status, _, body := s.jsonRequest(http.MethodGet, "/v1/usage", map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("seeded key /v1/usage status=%d body=%s", status, string(body))
	}

	// 2. Rotate API key
	status, _, body = s.jsonRequest(http.MethodPost, "/auth/api-keys", map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, `{}`)
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("rotate /auth/api-keys status=%d body=%s", status, string(body))
	}
	var rotated struct {
		APIKey string `json:"api_key"`
		KeyID  string `json:"key_id"`
	}
	if err := json.Unmarshal(body, &rotated); err != nil || rotated.APIKey == "" || rotated.KeyID == "" {
		t.Fatalf("unexpected rotate payload: err=%v body=%s", err, string(body))
	}

	// 3. Old key is rejected after rotation (403 Forbidden for revoked key)
	status, _, _ = s.jsonRequest(http.MethodGet, "/v1/usage", map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, "")
	if status != http.StatusForbidden {
		t.Fatalf("rotated-out key status=%d, want 403", status)
	}

	// 4. New key works
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/usage", map[string]string{
		"Authorization": "Bearer " + rotated.APIKey,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("new key /v1/usage status=%d body=%s", status, string(body))
	}

	// 5. Revoke new key -> rejected (403 Forbidden)
	status, _, body = s.jsonRequest(http.MethodPost, "/auth/api-keys/"+rotated.KeyID+"/revoke", map[string]string{
		"Authorization": "Bearer " + rotated.APIKey,
	}, `{}`)
	if status != http.StatusOK {
		t.Fatalf("revoke key status=%d body=%s", status, string(body))
	}
	status, _, _ = s.jsonRequest(http.MethodGet, "/v1/usage", map[string]string{
		"Authorization": "Bearer " + rotated.APIKey,
	}, "")
	if status != http.StatusForbidden {
		t.Fatalf("revoked key status=%d, want 403", status)
	}

	// 6. Solana SIWS sign-in -> prepaid-only (0 free daily quota) -> unfunded chat rejected 429 quota_exhausted -> replay rejected -> Starter affiliate link ready.
	solPub, solPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	solAddr := encodeGoldenBase58(solPub)
	status, body = postUnauthJSON(t, s.gatewayBaseURL, "/v1/auth/wallet/challenge", fmt.Sprintf(`{"chain":"solana","address":%q}`, solAddr))
	if status != http.StatusOK {
		t.Fatalf("solana wallet challenge status=%d body=%s", status, string(body))
	}
	var solCh struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &solCh); err != nil || solCh.Nonce == "" || solCh.Message == "" {
		t.Fatalf("decode solana challenge: err=%v body=%s", err, string(body))
	}
	solSig := base64.StdEncoding.EncodeToString(ed25519.Sign(solPriv, []byte(solCh.Message)))
	solVerifyReq, _ := json.Marshal(map[string]string{
		"chain":     "solana",
		"address":   solAddr,
		"nonce":     solCh.Nonce,
		"signature": solSig,
		"message":   solCh.Message,
	})
	status, body = postUnauthJSON(t, s.gatewayBaseURL, "/v1/auth/wallet/verify", string(solVerifyReq))
	if status != http.StatusOK {
		t.Fatalf("solana wallet verify status=%d body=%s", status, string(body))
	}
	var solLogin struct {
		APIKey           string `json:"api_key"`
		AccountID        string `json:"account_id"`
		DailyTokensLimit int64  `json:"daily_tokens_limit"`
		BillingClass     string `json:"billing_class"`
		ReferralCode     string `json:"referral_code"`
		ShareURL         string `json:"share_url"`
	}
	if err := json.Unmarshal(body, &solLogin); err != nil {
		t.Fatalf("decode solana verify: %v body=%s", err, string(body))
	}
	if !strings.HasPrefix(solLogin.APIKey, "mp_") || solLogin.DailyTokensLimit != 0 || solLogin.BillingClass != "prepaid" || solLogin.ReferralCode == "" || solLogin.ShareURL == "" {
		t.Fatalf("unexpected solana login payload: %+v body=%s", solLogin, string(body))
	}

	// Single-use nonce replay must fail closed.
	replayStatus, replayBody := postUnauthJSON(t, s.gatewayBaseURL, "/v1/auth/wallet/verify", string(solVerifyReq))
	if replayStatus != http.StatusUnauthorized || !strings.Contains(string(replayBody), "challenge_reused") {
		t.Fatalf("expected 401 challenge_reused on replay, got %d body=%s", replayStatus, string(replayBody))
	}

	solHdr := map[string]string{"Authorization": "Bearer " + solLogin.APIKey}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/usage", solHdr, "")
	if status != http.StatusOK || !strings.Contains(string(body), `"daily_tokens_limit":0`) || !strings.Contains(string(body), `"billing_class":"prepaid"`) {
		t.Fatalf("wallet /v1/usage status=%d body=%s", status, string(body))
	}
	status, _, body = s.chatRequest(solHdr, `{"model":"llama-3.2-3b-instruct","max_tokens":16,"messages":[{"role":"user","content":"unfunded wallet test"}]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "quota_exhausted") {
		t.Fatalf("unfunded wallet chat status=%d body=%s, want 429 quota_exhausted", status, string(body))
	}

	// Self-referral via caller's own code fails closed.
	selfAttrStatus, _, selfAttrBody := s.jsonRequest(http.MethodPost, "/v1/affiliate/attribute", solHdr, fmt.Sprintf(`{"code":%q,"source":"wallet_auth"}`, solLogin.ReferralCode))
	if selfAttrStatus != http.StatusForbidden || !strings.Contains(string(selfAttrBody), "self_referral") {
		t.Fatalf("expected 403 self_referral on own code, got %d body=%s", selfAttrStatus, string(selfAttrBody))
	}

	// 7. EVM SIWE sign-in with ?ref=<solLogin.ReferralCode> -> referral attribution + funded Base USDC inference.
	evmPriv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("secp256k1.GeneratePrivateKey: %v", err)
	}
	evmLowerAddr, _ := signGoldenEVM(t, evmPriv, "probe")
	status, body = postUnauthJSON(t, s.gatewayBaseURL, "/v1/auth/wallet/challenge", fmt.Sprintf(`{"chain":"evm","address":%q}`, evmLowerAddr))
	if status != http.StatusOK {
		t.Fatalf("evm wallet challenge status=%d body=%s", status, string(body))
	}
	var evmCh struct {
		Address string `json:"address"`
		ChainID int    `json:"chain_id"`
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &evmCh); err != nil || evmCh.ChainID != 8453 || !strings.EqualFold(evmCh.Address, evmLowerAddr) {
		t.Fatalf("unexpected evm challenge: err=%v body=%s", err, string(body))
	}
	_, evmSig := signGoldenEVM(t, evmPriv, evmCh.Message)
	evmVerifyReq, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   evmCh.Address,
		"nonce":     evmCh.Nonce,
		"signature": evmSig,
		"message":   evmCh.Message,
		"ref":       solLogin.ReferralCode,
	})
	status, body = postUnauthJSON(t, s.gatewayBaseURL, "/v1/auth/wallet/verify", string(evmVerifyReq))
	if status != http.StatusOK {
		t.Fatalf("evm wallet verify status=%d body=%s", status, string(body))
	}
	var evmLogin struct {
		APIKey           string `json:"api_key"`
		AccountID        string `json:"account_id"`
		DailyTokensLimit int64  `json:"daily_tokens_limit"`
		BillingClass     string `json:"billing_class"`
	}
	_ = json.Unmarshal(body, &evmLogin)
	if !strings.HasPrefix(evmLogin.APIKey, "mp_") || evmLogin.DailyTokensLimit != 0 || evmLogin.BillingClass != "prepaid" {
		t.Fatalf("unexpected evm login response: %+v", evmLogin)
	}

	// Verify Solana referrer dashboard now counts the EVM wallet referral signup, and payout summary works for EVM wallet account.
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/affiliate/me", solHdr, "")
	if status != http.StatusOK || !strings.Contains(string(body), `"signups":1`) {
		t.Fatalf("expected Solana referrer signups=1 after EVM referral login, got status=%d body=%s", status, string(body))
	}
	evmHdr := map[string]string{"Authorization": "Bearer " + evmLogin.APIKey}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/payout/summary", evmHdr, "")
	if status != http.StatusOK {
		t.Fatalf("EVM wallet /v1/payout/summary status=%d body=%s", status, string(body))
	}

	// Seed coordinator prepaid balance for EVM wallet account -> /v1/balance activates paid chat -> /v1/chat/completions succeeds.
	coord := s.openCoordDB()
	defer coord.Close()
	for attempt := 0; ; attempt++ {
		_, err := coord.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 5000000)`, evmLogin.AccountID)
		if err == nil {
			break
		}
		if attempt == 40 || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("seed wallet prepaid_balances: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/balance", evmHdr, "")
	if status != http.StatusOK {
		t.Fatalf("funded wallet /v1/balance status=%d body=%s", status, string(body))
	}
	status, _, body = s.chatRequest(evmHdr, `{"model":"llama-3.2-3b-instruct","max_tokens":16,"messages":[{"role":"user","content":"paid wallet test"}]}`)
	if status != http.StatusOK {
		t.Fatalf("funded wallet paid chat status=%d body=%s", status, string(body))
	}
}

// TestGoldenPath_ProviderOnboarding_SeededDB verifies the provider-onboarding
// golden path on a seeded coordinator: provider admitted to pool is visible via
// /v1/models and operator /admin/providers.
func TestGoldenPath_ProviderOnboarding_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true})
	defer s.shutdown()

	// Verify admitted provider serves models through gateway
	status, _, body := s.jsonRequest(http.MethodGet, "/v1/models", map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, "")
	if status != http.StatusOK || !strings.Contains(string(body), "llama-3.2-3b-instruct") {
		t.Fatalf("/v1/models status=%d body=%s", status, string(body))
	}

	// Verify coordinator admin providers surface lists our admitted provider
	req, err := http.NewRequest(http.MethodGet, s.coordProvURL+"/admin/providers", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.operatorKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /admin/providers: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/admin/providers status=%d, want 200", resp.StatusCode)
	}
}

// TestGoldenPath_InferenceLoop_SeededDB verifies the core inference loop
// end-to-end on a seeded DB: /v1/models -> /v1/chat/completions -> OpenAI shape,
// stripped internal headers, and durable coordinator request_log write.
func TestGoldenPath_InferenceLoop_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true})
	defer s.shutdown()

	status, headers, body := s.chatRequest(nil, `{
		"model":"llama-3.2-3b-instruct",
		"max_tokens":32,
		"messages":[{"role":"user","content":"golden-path-ping"}]
	}`)
	if status != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", status, string(body))
	}
	for name := range headers {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-provider-") || lower == "x-macprovider-provider" {
			t.Fatalf("buyer response leaked internal header %s", name)
		}
	}
	var chat map[string]any
	if err := json.Unmarshal(body, &chat); err != nil || chat["object"] != "chat.completion" {
		t.Fatalf("unexpected chat body: err=%v body=%s", err, string(body))
	}
	row, ok := s.readLatestRequestLog()
	if !ok || row.Status != http.StatusOK || row.Model != "llama-3.2-3b-instruct" {
		t.Fatalf("unexpected request_log row: ok=%v row=%+v", ok, row)
	}
}

// TestGoldenPath_BillingSettlement_SeededDB verifies the billing-settlement
// golden path on a seeded coordinator SQLite DB: prepaid account creation,
// seeded prepaid balance, paid inference, and durable settlement verdict.
func TestGoldenPath_BillingSettlement_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{
		seedAccount:                        true,
		settlementReceiptProvider:          true,
		settlementEnforceMode:              true,
		settlementReconcileIntervalSeconds: 1,
		pendingDeadlineSeconds:             1,
		coordinatorConfig: func(_ *scenario, cfg map[string]any) {
			cfg["partners"] = map[string]any{"enabled": true, "application_terms_version": "e2e-1"}
		},
	})
	defer s.shutdown()

	status, _, body := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var created struct {
		APIKey    string `json:"api_key"`
		AccountID string `json:"account_id"`
	}
	if status != http.StatusCreated || json.Unmarshal(body, &created) != nil {
		t.Fatalf("create prepaid account status=%d body=%s", status, string(body))
	}

	// Seed prepaid balance directly in coordinator SQLite
	coord := s.openCoordDB()
	defer coord.Close()
	for attempt := 0; ; attempt++ {
		_, err := coord.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 5000000)`, created.AccountID)
		if err == nil {
			break
		}
		if attempt == 40 || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("seed prepaid_balances: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	authHdr := map[string]string{
		"Authorization": "Bearer " + created.APIKey,
		"X-Request-ID":  "00000000-0000-4000-8000-000000009001",
	}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/balance", authHdr, "")
	var bal map[string]any
	if status != http.StatusOK || json.Unmarshal(body, &bal) != nil || bal["available"] != "5.000000" {
		t.Fatalf("seeded balance status=%d body=%s", status, string(body))
	}

	status, _, body = s.chatRequest(authHdr, fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"golden-billing"}]}`, settlementFixtureModelID))
	if status != http.StatusOK {
		t.Fatalf("paid chat status=%d body=%s", status, string(body))
	}
	waitForSettlementVerdicts(t, s, 1)

	// Cross-service affiliate, direct deposit, and payout-account routes (#2709, #2710).
	refHdr := map[string]string{"Authorization": "Bearer " + s.apiKey}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/affiliate/me", refHdr, "")
	var refDash struct {
		Code    string `json:"code"`
		Signups int64  `json:"signups"`
		Clicks  int64  `json:"clicks"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &refDash) != nil || refDash.Code == "" {
		t.Fatalf("GET /v1/affiliate/me status=%d body=%s", status, string(body))
	}

	status, _, body = s.jsonRequest(http.MethodPost, "/v1/affiliate/click", nil, fmt.Sprintf(`{"code":%q}`, refDash.Code))
	if status != http.StatusOK {
		t.Fatalf("POST /v1/affiliate/click status=%d body=%s", status, string(body))
	}

	// New prepaid account with ?ref= attribution increments referrer signups.
	status, _, body = s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, fmt.Sprintf(`{"ref":%q}`, refDash.Code))
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/balance/account with ref status=%d body=%s", status, string(body))
	}
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/affiliate/me", refHdr, "")
	if status != http.StatusOK || json.Unmarshal(body, &refDash) != nil || refDash.Clicks < 1 || refDash.Signups < 1 {
		t.Fatalf("GET /v1/affiliate/me after click+signup status=%d dash=%+v body=%s", status, refDash, string(body))
	}

	// Negative convert amount fails closed with 400.
	status, _, body = s.jsonRequest(http.MethodPost, "/v1/affiliate/convert-to-credit", refHdr, `{"amount_credits":-5}`)
	if status != http.StatusBadRequest {
		t.Fatalf("POST /v1/affiliate/convert-to-credit negative status=%d body=%s, want 400", status, string(body))
	}

	// Payout summary is read-only (payouts_enabled=false) and withdraw fails closed (503).
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/payout/summary", refHdr, "")
	var payoutSum map[string]any
	if status != http.StatusOK || json.Unmarshal(body, &payoutSum) != nil || payoutSum["payouts_enabled"] != false {
		t.Fatalf("GET /v1/payout/summary status=%d body=%s", status, string(body))
	}
	status, _, body = s.jsonRequest(http.MethodPost, "/v1/payout/withdraw", refHdr, `{"amount":"10"}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "payouts_disabled") {
		t.Fatalf("POST /v1/payout/withdraw status=%d body=%s, want 503 payouts_disabled", status, string(body))
	}

	// Direct deposit intent route reaches coordinator and fails closed cleanly when PayTo is unset.
	status, _, body = s.jsonRequest(http.MethodPost, "/v1/balance/deposit-intent", refHdr, `{"mode":"address","amount":"10"}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "deposits_closed") {
		t.Fatalf("POST /v1/balance/deposit-intent status=%d body=%s, want 503 deposits_closed", status, string(body))
	}

	// Partner applications (SPEC-053): a reseller application changes nothing
	// else; approving an Unlimited one creates exactly one partner on those terms.
	dbCount := func(query string) (n int) {
		t.Helper()
		if err := coord.QueryRow(query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	apply := func(path, extra string) {
		t.Helper()
		status, _, body := s.jsonRequest(http.MethodPost, "/v1/affiliate/program/application", refHdr,
			fmt.Sprintf(`{"path":%q,"company":"E2E Co","contact":"e2e@example.com","description":"e2e","expected_volume":"small","terms_version":"e2e-1"%s}`, path, extra))
		if status != http.StatusOK {
			t.Fatalf("apply %s status=%d body=%s", path, status, body)
		}
	}
	operator := func(path, payload string, want int) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, s.coordProvURL+path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+s.operatorKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != want {
			t.Fatalf("%s status=%d want %d body=%s", path, resp.StatusCode, want, raw)
		}
	}
	money := `SELECT (SELECT COUNT(*) FROM promo_credit_events) + (SELECT COUNT(*) FROM affiliate_ledger) + (SELECT COALESCE(SUM(paid_credits),0) FROM prepaid_balances)`
	moneyBefore := dbCount(money)
	apply("api_reseller", "")
	if n := dbCount(`SELECT COUNT(*) FROM partners`); n != 0 {
		t.Fatalf("reseller application created %d partners", n)
	}
	apply("unlimited", `,"promotion":"e2e"`)
	id := dbCount(`SELECT id FROM partner_applications WHERE path='unlimited' AND status='in_review'`)
	approval := `{"code":"e2epartner","unlimited_share_bps":1500,"attribution_term_days":90,"decided_by":"e2e"}`
	for range 2 {
		operator(fmt.Sprintf("/admin/partners/applications/%d/approve", id), approval, http.StatusOK)
	}
	operator(fmt.Sprintf("/admin/partners/applications/%d/reject", id), `{"decided_by":"e2e"}`, http.StatusConflict)
	if n := dbCount(`SELECT COUNT(*) FROM partners p JOIN partner_applications a ON a.account_id=p.account_id AND a.partner_code=p.code AND a.share_bps=p.unlimited_share_bps WHERE p.code='e2epartner' AND p.enabled=1 AND a.status='approved'`); n != 1 || dbCount(`SELECT COUNT(*) FROM partners`) != 1 {
		t.Fatalf("approved partner rows = %d", n)
	}
	if n := dbCount(`SELECT COUNT(*) FROM partner_application_terms WHERE terms_version='e2e-1'`); n != 2 {
		t.Fatalf("accepted terms records = %d", n)
	}
	if after := dbCount(money); after != moneyBefore {
		t.Fatalf("applications moved money: %d -> %d", moneyBefore, after)
	}

	// Routed admit with clamp_output_tokens clamps an over-budget max_output_tokens_bound to available balance (#268).
	_, _, clampAcctBody := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var clampAcct struct {
		AccountID string `json:"account_id"`
	}
	if json.Unmarshal(clampAcctBody, &clampAcct) != nil || clampAcct.AccountID == "" {
		t.Fatalf("create clamp account: %s", string(clampAcctBody))
	}
	if _, err := coord.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 100000)`, clampAcct.AccountID); err != nil {
		t.Fatalf("seed clamp account: %v", err)
	}
	postRB := func(path, payload string, wantCode int) []byte {
		req, _ := http.NewRequest(http.MethodPost, s.coordProvURL+path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+s.serviceToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != wantCode {
			t.Fatalf("%s status=%d want %d body=%s", path, resp.StatusCode, wantCode, raw)
		}
		return raw
	}
	// Refused unclamped admit rolls back without inserting a hold, leaving request_id free for clamped retry.
	postRB("/internal/routed-billing/admit", fmt.Sprintf(`{"account_id":%q,"request_id":"00000000-0000-4000-8000-000000009098","model":%q,"funding":"prepaid","max_prompt_tokens_bound":100,"max_output_tokens_bound":8000000}`, clampAcct.AccountID, settlementFixtureModelID), http.StatusPaymentRequired)
	var clampAdm struct {
		HoldID          string `json:"hold_id"`
		MaxOutputTokens int64  `json:"max_output_tokens"`
		BoundCredits    int64  `json:"bound_credits"`
	}
	if err := json.Unmarshal(postRB("/internal/routed-billing/admit", fmt.Sprintf(`{"account_id":%q,"request_id":"00000000-0000-4000-8000-000000009098","model":%q,"funding":"prepaid","max_prompt_tokens_bound":100,"max_output_tokens_bound":8000000,"clamp_output_tokens":true}`, clampAcct.AccountID, settlementFixtureModelID), http.StatusOK), &clampAdm); err != nil {
		t.Fatalf("unmarshal clamped E2E admit: %v", err)
	}
	if clampAdm.MaxOutputTokens < 64 || clampAdm.MaxOutputTokens >= 8_000_000 || clampAdm.BoundCredits <= 0 || clampAdm.BoundCredits > 100_000 {
		t.Fatalf("unexpected clamped E2E admit: %+v", clampAdm)
	}
	postRB("/internal/routed-billing/close", fmt.Sprintf(`{"hold_id":%q,"settle_reason":"cancelled"}`, clampAdm.HoldID), http.StatusOK)

	// Verify real Coordinator accepts all gateway pre-dispatch cancel settle_reason values at zero credits.
	for i, reason := range []string{"admit_retry_ambiguous", "invalid_clamped_admit", "clamped_rebuild_failed"} {
		reqID := fmt.Sprintf("00000000-0000-4000-8000-0000000091%02d", i)
		holdID := fmt.Sprintf("rh_e2e_reason_0000%d", i)
		postRB("/internal/routed-billing/admit", fmt.Sprintf(`{"hold_id":%q,"account_id":%q,"request_id":%q,"model":%q,"funding":"prepaid","max_prompt_tokens_bound":100,"max_output_tokens_bound":8000000,"clamp_output_tokens":true}`, holdID, clampAcct.AccountID, reqID, settlementFixtureModelID), http.StatusOK)
		var cancelResp struct {
			GrossCredits int64  `json:"gross_credits"`
			SettleReason string `json:"settle_reason"`
		}
		if err := json.Unmarshal(postRB("/internal/routed-billing/close", fmt.Sprintf(`{"hold_id":%q,"settle_reason":%q}`, holdID, reason), http.StatusOK), &cancelResp); err != nil {
			t.Fatalf("unmarshal close for %s: %v", reason, err)
		}
		if cancelResp.GrossCredits != 0 || cancelResp.SettleReason != reason {
			t.Fatalf("cancel close(%s) expected gross_credits=0 settle_reason=%s, got %+v", reason, reason, cancelResp)
		}
	}

	t.Run("GatewayRoutedClampRetry", func(t *testing.T) {
		var seenMaxTokens atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				MaxCompletionTokens int64 `json:"max_completion_tokens"`
			}
			_ = json.Unmarshal(raw, &payload)
			seenMaxTokens.Store(payload.MaxCompletionTokens)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-clamp-e2e","object":"chat.completion","created":1700000000,"model":"openai/gpt-6.2-astra","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":12,"total_tokens":22}}`)
		}))
		defer upstream.Close()

		sgw := newScenario(t, scenarioOpts{
			seedAccount:               true,
			settlementReceiptProvider: true,
			settlementEnforceMode:     true,
			gatewayConfig: func(_ *scenario, cfg map[string]any) {
				cfg["router_backend"] = map[string]any{
					"enabled":                   true,
					"base_url":                  upstream.URL,
					"api_key":                   "routed-clamp-e2e-key",
					"timeout_s":                 30,
					"max_concurrency":           4,
					"per_model_concurrency":     2,
					"cache_key_secret":          "integration-cache-secret",
					"breaker_failure_threshold": 3,
					"breaker_cooldown_s":        30,
					"models": []any{map[string]any{
						"id":                "openai/gpt-6.2-astra",
						"upstream_id":       "openai/gpt-6.2-astra",
						"owned_by":          "OpenAI",
						"context_window":    262144,
						"max_output_tokens": 131072,
					}},
				}
			},
		})
		defer sgw.shutdown()

		st, _, acctRaw := sgw.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
		var acct struct {
			APIKey    string `json:"api_key"`
			AccountID string `json:"account_id"`
		}
		if st != http.StatusCreated || json.Unmarshal(acctRaw, &acct) != nil || acct.AccountID == "" {
			t.Fatalf("create gateway clamp account status=%d body=%s", st, string(acctRaw))
		}
		db := sgw.openCoordDB()
		defer db.Close()
		for attempt := 0; ; attempt++ {
			_, err := db.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 100000)`, acct.AccountID)
			if err == nil {
				break
			}
			if attempt == 40 || !strings.Contains(err.Error(), "locked") {
				t.Fatalf("seed gateway clamp account: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}

		hdr := map[string]string{
			"Authorization": "Bearer " + acct.APIKey,
			"X-Request-ID":  "00000000-0000-4000-8000-000000009097",
		}
		chatSt, _, chatBody := sgw.chatRequest(hdr, `{"model":"openai/gpt-6.2-astra","stream":false,"messages":[{"role":"user","content":"gateway-clamp-retry"}]}`)
		if chatSt != http.StatusOK {
			t.Fatalf("gateway routed clamp request status=%d body=%s", chatSt, string(chatBody))
		}
		gotMaxTok := seenMaxTokens.Load()
		if gotMaxTok < 64 || gotMaxTok >= 131_072 {
			t.Fatalf("upstream expected clamped max_completion_tokens in [64, 131072), got %d", gotMaxTok)
		}

		var holdMaxTok, holdBound int64
		var holdStatus string
		if err := db.QueryRow(`SELECT max_output_tokens, bound_credits, status FROM routed_holds WHERE account_id = ?`, acct.AccountID).Scan(&holdMaxTok, &holdBound, &holdStatus); err != nil {
			t.Fatalf("query routed_holds: %v", err)
		}
		if holdStatus != "closed" || holdMaxTok != gotMaxTok || holdBound <= 0 || holdBound > 100_000 {
			t.Fatalf("unexpected routed_holds state status=%q max_output_tokens=%d bound_credits=%d want max=%d", holdStatus, holdMaxTok, holdBound, gotMaxTok)
		}
		var grossCredits int64
		if err := db.QueryRow(`SELECT gross_credits FROM routed_billing_charges WHERE account_id = ?`, acct.AccountID).Scan(&grossCredits); err != nil {
			t.Fatalf("query routed_billing_charges: %v", err)
		}
		if grossCredits <= 0 || grossCredits > holdBound {
			t.Fatalf("unexpected routed_billing_charges gross_credits=%d bound=%d", grossCredits, holdBound)
		}
	})
}

// TestGoldenPath_ProviderPayouts_SeededDB verifies the provider-payouts golden
// path against a seeded coordinator SQLite ledger.
func TestGoldenPath_ProviderPayouts_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true})
	defer s.shutdown()

	// Seed a chat completion so ledger tables are initialized and populated
	status, _, body := s.chatRequest(nil, `{
		"model":"llama-3.2-3b-instruct",
		"max_tokens":16,
		"messages":[{"role":"user","content":"golden-payout-seed"}]
	}`)
	if status != http.StatusOK {
		t.Fatalf("seed chat status=%d body=%s", status, string(body))
	}

	req, err := http.NewRequest(http.MethodGet, s.coordProvURL+"/admin/ledger/summary", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.operatorKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /admin/ledger/summary: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/admin/ledger/summary status=%d, want 200", resp.StatusCode)
	}
}

// TestGoldenPath_ReceiptVerification_SeededDB verifies the receipt-verification
// golden path end-to-end: signed receipt emitted by provider -> verified in
// coordinator SQLite -> retrieved metadata-only via GET /v1/receipts/{id}.
func TestGoldenPath_ReceiptVerification_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{
		seedAccount:               true,
		settlementReceiptProvider: true,
		settlementEnforceMode:     true,
	})
	defer s.shutdown()

	reqID := "00000000-0000-4000-8000-000000009006"
	status, _, body := s.chatRequest(map[string]string{
		"X-Request-ID": reqID,
	}, fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"golden-receipt"}]}`, settlementFixtureModelID))
	if status != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", status, string(body))
	}
	waitForSettlementVerdicts(t, s, 1)

	status, _, body = s.jsonRequest(http.MethodGet, "/v1/receipts/"+reqID, map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("GET /v1/receipts/%s status=%d body=%s", reqID, status, string(body))
	}
	if !strings.Contains(string(body), reqID) {
		t.Fatalf("receipt response missing request_id %s: %s", reqID, string(body))
	}
}

// TestGoldenPath_TrustPools_SeededDB verifies the trust-pools golden path
// boundary on a seeded gateway+coordinator: demo tokens are rejected from
// /v1/creator/* with 403 demo_creator_forbidden, and invalid pool paths fail closed.
func TestGoldenPath_TrustPools_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true})
	defer s.shutdown()

	// Demo token cannot administer trust pools
	status, _, body := s.jsonRequest(http.MethodGet, "/v1/creator/pools", map[string]string{
		"X-Demo-Token": "demo-token-attempt",
	}, "")
	if status != http.StatusForbidden || !strings.Contains(string(body), "demo_creator_forbidden") {
		t.Fatalf("demo creator access status=%d body=%s, want 403 demo_creator_forbidden", status, string(body))
	}

	// Path traversal on /v1/creator/* fails closed with 404
	status, _, _ = s.jsonRequest(http.MethodGet, "/v1/creator/pools/..%2Fadmin", map[string]string{
		"Authorization": "Bearer " + s.apiKey,
	}, "")
	if status != http.StatusNotFound {
		t.Fatalf("traversal creator path status=%d, want 404", status)
	}
}

// TestGoldenPath_SellerLedger_SeededDB verifies instant seller accrual and S2S
// /internal/seller-ledger/* routes/DB invariants against a seeded Coordinator DB.
func TestGoldenPath_SellerLedger_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{seedAccount: true, settlementReceiptProvider: true, settlementEnforceMode: true})
	defer s.shutdown()
	coord := s.openCoordDB()
	defer coord.Close()
	st, _, body := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var buyer struct {
		AccountID string `json:"account_id"`
	}
	if st != http.StatusCreated || json.Unmarshal(body, &buyer) != nil {
		t.Fatalf("buyer %d %s", st, body)
	}
	a, ts, sa := func(c string) string { return "0x" + strings.Repeat(c, 40) }, "2026-12-01T00:00:00Z", "acct-e2e-s"
	runQ := func(ok bool, q string, args ...any) {
		t.Helper()
		_, err := coord.Exec(q, args...)
		if ok && err != nil {
			t.Fatal(err)
		}
		if !ok && err == nil {
			t.Fatalf("expected err: %s", q)
		}
	}
	runQ(true, `INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 15000000)`, buyer.AccountID)
	runQ(true, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc) VALUES (?, '0xne', ?, ?, 15000000, 1, 9999999999, 'credited', ?, ?, ?)`, a("b"), buyer.AccountID, a("9"), "0x"+strings.Repeat("e", 64), ts, ts)
	callAs := func(method, tok, p, pl string, w int) []byte {
		t.Helper()
		req, _ := http.NewRequest(method, s.coordProvURL+p, strings.NewReader(pl))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != w {
			t.Fatalf("%s: %d!=%d %s", p, resp.StatusCode, w, raw)
		}
		return raw
	}
	callC := func(p, pl string, w int) []byte {
		t.Helper()
		return callAs(http.MethodPost, s.serviceToken, p, pl, w)
	}
	// SPEC-005 Appendix H.1: only the operator key sets a track; a partner holds nothing.
	trackPL := fmt.Sprintf(`{"seller_account_id":%q,"track":"partner","reason":"e2e partner"}`, sa)
	callC("/internal/seller-ledger/track", trackPL, http.StatusUnauthorized)
	callAs(http.MethodPost, s.operatorKey, "/internal/seller-ledger/track", trackPL, http.StatusOK)
	if raw := callAs(http.MethodGet, s.serviceToken, "/internal/seller-ledger/accounts", "", http.StatusOK); !strings.Contains(string(raw), fmt.Sprintf(`{"seller_account_id":%q,"track":"partner","trust_level":null,"frozen":false}`, sa)) {
		t.Fatalf("accounts %s", raw)
	}
	var res struct {
		HoldID              string `json:"hold_id"`
		SellerEarnedCredits int64  `json:"seller_earned_credits"`
		TotalEarnedCredits  int64  `json:"total_earned_credits"`
		AvailableCredits    int64  `json:"available_credits"`
		PendingCredits      int64  `json:"pending_credits"`
	}
	_ = json.Unmarshal(callC("/internal/routed-billing/admit", fmt.Sprintf(`{"account_id":%q,"request_id":"00000000-0000-4000-8000-000000009099","model":%q,"funding":"prepaid","max_prompt_tokens_bound":1000000,"max_output_tokens_bound":1000000}`, buyer.AccountID, settlementFixtureModelID), http.StatusOK), &res)
	_ = json.Unmarshal(callC("/internal/routed-billing/close", fmt.Sprintf(`{"hold_id":%q,"prompt_tokens":1000000,"completion_tokens":1000000,"settle_reason":"completed","supplier_offer_id":"off_e2e_1","seller_account_id":%q,"seller_payout_address":%q,"seller_earned_credits":5500000}`, res.HoldID, sa, a("7")), http.StatusOK), &res)
	wAddr, insP := "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", `INSERT INTO seller_payouts (payout_id,seller_account_id,payout_address,treasury_address,amount_credits,min_block_number,status,mode,tx_hash,tx_nonce,requested_at_utc,updated_at_utc) VALUES `
	callC("/internal/seller-ledger/wallet", fmt.Sprintf(`{"seller_account_id":%q,"payout_address":%q}`, sa, wAddr), http.StatusOK)
	_ = json.Unmarshal(callC("/internal/seller-ledger/summary", fmt.Sprintf(`{"seller_account_id":%q,"limit":10}`, sa), http.StatusOK), &res)
	if res.SellerEarnedCredits <= 0 || res.TotalEarnedCredits != res.SellerEarnedCredits || res.AvailableCredits != res.SellerEarnedCredits || res.PendingCredits != 0 {
		t.Fatalf("sum %+v", res)
	}
	callC("/internal/seller-ledger/payouts/withdraw", fmt.Sprintf(`{"seller_account_id":%q,"amount_credits":1000000}`, sa), http.StatusServiceUnavailable)
	runQ(true, insP+`(?,?,?,?,1000000,10,'submitted','sponsored',?,5,?,?)`, "sp1", sa, wAddr, a("9"), "0x"+strings.Repeat("1", 64), ts, ts)
	runQ(false, `INSERT INTO seller_payout_wallets (seller_account_id,payout_address,updated_at_utc) VALUES ('s2',?,?)`, strings.ToLower(wAddr), ts)
	runQ(false, `UPDATE seller_earnings SET amount_credits=1 WHERE offer_id='off_e2e_1'`)
	runQ(false, `DELETE FROM seller_earnings WHERE offer_id='off_e2e_1'`)
	runQ(false, insP+`('sp2',?,?,?,1000000,10,'queued','sponsored','',-1,?,?)`, sa, wAddr, a("9"), ts, ts)
	runQ(false, insP+`('sp3','s2',?,?,1000000,10,'submitted','sponsored',?,5,?,?)`, a("7"), a("9"), "0x"+strings.Repeat("2", 64), ts, ts)
}

// TestGoldenPath_UnlimitedPlan_SeededDB verifies the Unlimited Plan against a
// seeded Coordinator DB: the $25 fee is consumed from crypto USDC into the
// append-only plan_fee_charges ledger, a $0-balance subscriber is admitted
// for the covered model at zero cost, a seller-served Unlimited close pays
// no seller, other variants still need a balance, and usage is reported.
func TestGoldenPath_UnlimitedPlan_SeededDB(t *testing.T) {
	s := newScenario(t, scenarioOpts{
		seedAccount: true, settlementReceiptProvider: true, settlementEnforceMode: true,
		coordinatorConfig: func(_ *scenario, m map[string]any) {
			// A 10k-unit daily allowance so one close crosses into the slow lane.
			m["unlimited_plan"] = map[string]any{
				"sales_enabled": true, "model": "deepseek/deepseek-v4.1-flash-1214",
				"fair_use_units_per_period": 0, "fair_use_units_per_day": 10_000,
				"slow_lane_start_units_per_hour": 100_000, "fair_use_cached_weight_ppm": 5_000,
			}
		},
	})
	defer s.shutdown()
	coord := s.openCoordDB()
	defer coord.Close()
	st, _, body := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var buyer struct {
		AccountID string `json:"account_id"`
	}
	if st != http.StatusCreated || json.Unmarshal(body, &buyer) != nil {
		t.Fatalf("buyer %d %s", st, body)
	}
	ts := "2026-12-01T00:00:00Z"
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := coord.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// 29000000 = billing.UnlimitedPriceCredits (one seat); keep in step when the price changes.
	mustExec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 29000000)`, buyer.AccountID)
	mustExec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc) VALUES (?, '0xnu', ?, ?, 29000000, 1, 9999999999, 'credited', ?, ?, ?)`,
		"0x"+strings.Repeat("b", 40), buyer.AccountID, "0x"+strings.Repeat("9", 40), "0x"+strings.Repeat("d", 64), ts, ts)

	call := func(base, method, path, payload string, headers map[string]string, want int) []byte {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+s.serviceToken)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d != %d %s", method, path, resp.StatusCode, want, raw)
		}
		return raw
	}
	acct := map[string]string{"X-MacProvider-Affiliate-Account-ID": buyer.AccountID, "Idempotency-Key": "e2e-unl-1"}

	var catalog struct {
		Unlimited struct {
			BillingMode  string `json:"billing_mode"`
			PriceCredits int64  `json:"price_credits"`
			SalesEnabled bool   `json:"sales_enabled"`
		} `json:"unlimited"`
	}
	_ = json.Unmarshal(call(s.coordBuyerURL, http.MethodGet, "/internal/plans/catalog", "", nil, http.StatusOK), &catalog)
	if catalog.Unlimited.BillingMode != "subscription_fee" || catalog.Unlimited.PriceCredits != 29_000_000 || !catalog.Unlimited.SalesEnabled {
		t.Fatalf("catalog %+v", catalog)
	}
	call(s.coordBuyerURL, http.MethodPost, "/internal/plans/subscribe", `{"tier":"unlimited","auto_renew":true}`, acct, http.StatusBadRequest)
	type unl struct {
		Unlimited struct {
			Active               bool  `json:"active"`
			Agents               int   `json:"agents"`
			SlowLane             bool  `json:"slow_lane"`
			Requests             int64 `json:"requests"`
			FairUseUnits24h      int64 `json:"fair_use_units_24h"`
			FairUseUnitsPerDay   int64 `json:"fair_use_units_per_day"`
			FairUseDailyExceeded bool  `json:"fair_use_daily_exceeded"`
		} `json:"unlimited"`
	}
	var me unl
	_ = json.Unmarshal(call(s.coordBuyerURL, http.MethodPost, "/internal/plans/subscribe", `{"tier":"unlimited"}`, acct, http.StatusOK), &me)
	if !me.Unlimited.Active || me.Unlimited.Agents != 1 {
		t.Fatalf("subscribe %+v", me)
	}
	// An idempotent retry charges nothing more.
	call(s.coordBuyerURL, http.MethodPost, "/internal/plans/subscribe", `{"tier":"unlimited"}`, acct, http.StatusOK)
	var fees int
	if err := coord.QueryRow(`SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, buyer.AccountID).Scan(&fees); err != nil || fees != 1 {
		t.Fatalf("plan_fee_charges rows=%d err=%v", fees, err)
	}
	if _, err := coord.Exec(`UPDATE plan_fee_charges SET price_credits = 1 WHERE account_id = ?`, buyer.AccountID); err == nil {
		t.Fatal("plan_fee_charges must be append-only")
	}
	// Renewal resume is served, and without Stripe it changes nothing.
	call(s.coordBuyerURL, http.MethodPost, "/internal/plans/unlimited/resume", `{}`, acct, http.StatusServiceUnavailable)
	var subs int
	if err := coord.QueryRow(`SELECT COUNT(*) FROM unlimited_subscriptions WHERE account_id = ?`, buyer.AccountID).Scan(&subs); err != nil || subs != 0 {
		t.Fatalf("unlimited_subscriptions rows after resume=%d err=%v", subs, err)
	}

	admit := func(reqID, model string, want int) []byte {
		t.Helper()
		return call(s.coordProvURL, http.MethodPost, "/internal/routed-billing/admit",
			fmt.Sprintf(`{"account_id":%q,"request_id":%q,"model":%q,"funding":"auto","max_prompt_tokens_bound":200000,"max_output_tokens_bound":50000}`, buyer.AccountID, reqID, model), nil, want)
	}
	// The fee left a $0 balance, so other variants are refused.
	admit("00000000-0000-4000-8000-000000009201", "deepseek/deepseek-v4.1-flash-uncensored", http.StatusPaymentRequired)
	var hold struct {
		HoldID           string `json:"hold_id"`
		BoundCredits     int64  `json:"bound_credits"`
		UnlimitedApplied bool   `json:"unlimited_applied"`
	}
	_ = json.Unmarshal(admit("00000000-0000-4000-8000-000000009202", "deepseek/deepseek-v4.1-flash-1214", http.StatusOK), &hold)
	if !hold.UnlimitedApplied || hold.BoundCredits != 0 {
		t.Fatalf("unlimited admit %+v", hold)
	}
	var charge struct {
		GrossCredits        int64 `json:"gross_credits"`
		SellerEarnedCredits int64 `json:"seller_earned_credits"`
	}
	_ = json.Unmarshal(call(s.coordProvURL, http.MethodPost, "/internal/routed-billing/close",
		fmt.Sprintf(`{"hold_id":%q,"prompt_tokens":100000,"cached_prompt_tokens":60000,"completion_tokens":4000,"settle_reason":"completed","supplier_offer_id":"off_e2e_unl","seller_account_id":"acct-e2e-unl-s","seller_payout_address":%q,"seller_earned_credits":1000000}`, hold.HoldID, "0x"+strings.Repeat("7", 40)),
		nil, http.StatusOK), &charge)
	if charge.GrossCredits != 0 || charge.SellerEarnedCredits != 0 {
		t.Fatalf("unlimited close %+v", charge)
	}
	var chargeUnlimited, chargeGross int64
	if err := coord.QueryRow(`SELECT unlimited_applied, gross_credits FROM routed_billing_charges WHERE hold_id = ?`, hold.HoldID).Scan(&chargeUnlimited, &chargeGross); err != nil || chargeUnlimited != 1 || chargeGross != 0 {
		t.Fatalf("routed_billing_charges unlimited_applied=%d gross=%d err=%v", chargeUnlimited, chargeGross, err)
	}
	var sellerRows int
	if err := coord.QueryRow(`SELECT COUNT(*) FROM seller_earnings WHERE offer_id = 'off_e2e_unl'`).Scan(&sellerRows); err != nil || sellerRows != 0 {
		t.Fatalf("seller_earnings rows=%d err=%v", sellerRows, err)
	}
	var usageUnits, hourlyUnits int64
	if err := coord.QueryRow(`SELECT fair_use_units FROM unlimited_usage WHERE account_id = ?`, buyer.AccountID).Scan(&usageUnits); err != nil || usageUnits != 14_300 {
		t.Fatalf("unlimited_usage units=%d err=%v", usageUnits, err)
	}
	if err := coord.QueryRow(`SELECT fair_use_units FROM unlimited_usage_hourly WHERE account_id = ?`, buyer.AccountID).Scan(&hourlyUnits); err != nil || hourlyUnits != 14_300 {
		t.Fatalf("unlimited_usage_hourly units=%d err=%v", hourlyUnits, err)
	}
	_ = json.Unmarshal(call(s.coordBuyerURL, http.MethodGet, "/internal/plans/me", "", acct, http.StatusOK), &me)
	if !me.Unlimited.Active || me.Unlimited.Requests != 1 || me.Unlimited.FairUseUnits24h != 14_300 || me.Unlimited.FairUseUnitsPerDay != 10_000 ||
		!me.Unlimited.FairUseDailyExceeded || !me.Unlimited.SlowLane {
		t.Fatalf("plans/me %+v", me)
	}
	// Slow lane: 4.3k units past the allowance at 100k/h is 154.8 s of pace, so
	// the next covered admit is refused with the wait and writes no hold;
	// it is never admitted on the paid lane.
	var paced struct {
		Error struct {
			Code         string `json:"code"`
			RetryAfterMs int64  `json:"retry_after_ms"`
		} `json:"error"`
	}
	_ = json.Unmarshal(admit("00000000-0000-4000-8000-000000009203", "deepseek/deepseek-v4.1-flash-1214", http.StatusTooManyRequests), &paced)
	if paced.Error.Code != "plan_slow_lane_paced" || paced.Error.RetryAfterMs <= 0 || paced.Error.RetryAfterMs > 155_000 {
		t.Fatalf("slow-lane admit %+v", paced)
	}
	var holds int
	if err := coord.QueryRow(`SELECT COUNT(*) FROM routed_holds WHERE account_id = ?`, buyer.AccountID).Scan(&holds); err != nil || holds != 1 {
		t.Fatalf("paced admit must write no hold: holds=%d err=%v", holds, err)
	}
	var nextAdmit int64
	if err := coord.QueryRow(`SELECT next_admit_ms FROM unlimited_pace WHERE account_id = ?`, buyer.AccountID).Scan(&nextAdmit); err != nil || nextAdmit <= 0 {
		t.Fatalf("unlimited_pace next_admit_ms=%d err=%v", nextAdmit, err)
	}
}
