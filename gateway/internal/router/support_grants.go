package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	adminSupportCreditGrantPath       = "/admin/support/grants/credit"
	adminSupportUnlimitedGrantPath    = "/admin/support/grants/unlimited"
	adminSupportLookupPath            = "/admin/support/grants/lookup"
	internalSupportCreditGrantPath    = "/internal/plans/support-grants/credit"
	internalSupportUnlimitedGrantPath = "/internal/plans/support-grants/unlimited"

	supportGrantMaxBody          = 8 << 10
	supportGrantLookupMaxBody    = 1 << 10
	supportGrantLookupTimeout    = 2 * time.Second
	supportGrantLimitRPM         = 5
	supportGrantLookupLimitRPM   = 20
	supportGrantLookupMaxResults = 10
	supportGrantMaxEmailBytes    = 254
	supportGrantMaxCreditUSD     = int64(25)
	supportGrantMaxNoteChars     = 500
	supportGrantMaxKeyBytes      = 128
	supportGrantUnlimMaxKey      = 119
)

type supportEmailLookupStore interface {
	LookupAccountsByEmail(ctx context.Context, email string, limit int) ([]storage.SupportEmailMatch, error)
}

func decodeSupportLookupJSON(raw []byte) (string, error) {
	if !utf8.Valid(raw) {
		return "", errors.New("invalid utf-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return "", errors.New("expected JSON object")
	}
	var (
		email string
		seen  bool
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, ok := keyTok.(string)
		if !ok || key != "email" {
			return "", errors.New("unexpected JSON field")
		}
		if seen {
			return "", errors.New("duplicate email field")
		}
		seen = true
		valTok, err := dec.Token()
		if err != nil {
			return "", err
		}
		val, ok := valTok.(string)
		if !ok {
			return "", errors.New("email must be a string")
		}
		email = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return "", errors.New("expected end of JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("trailing JSON data")
	}
	if !seen {
		return "", errors.New("email is required")
	}
	return email, nil
}

func validSupportLookupEmail(email string) bool {
	if len(email) < 3 || len(email) > supportGrantMaxEmailBytes || !utf8.ValidString(email) {
		return false
	}
	for _, r := range email {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at != strings.LastIndexByte(email, '@') || at == len(email)-1 {
		return false
	}
	domain := email[at+1:]
	if !strings.Contains(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	return true
}

func (s *Server) handleAdminSupportAccountLookup(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !s.supportGrantAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.supportGrantLimits == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "service_unavailable", "Support grant limiter unavailable")
		return
	}
	decision := s.supportGrantLimits.allowPerMinute("support-grant-lookup|global", supportGrantLookupLimitRPM, s.now())
	if !decision.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many support lookup requests")
		return
	}
	raw, ok := readBoundedBody(w, r, supportGrantLookupMaxBody)
	if !ok {
		return
	}
	email, err := decodeSupportLookupJSON(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if !validSupportLookupEmail(email) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Valid email address is required")
		return
	}
	lookupStore, ok := s.readStore().(supportEmailLookupStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "service_unavailable", "Account lookup unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), supportGrantLookupTimeout)
	defer cancel()
	matches, err := lookupStore.LookupAccountsByEmail(ctx, email, supportGrantLookupMaxResults+1)
	if err != nil {
		slog.Error("support email lookup failed", "request_id", requestID(r), "error", err)
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "service_unavailable", "Account lookup unavailable")
		return
	}
	hasMore := len(matches) > supportGrantLookupMaxResults
	if hasMore {
		matches = matches[:supportGrantLookupMaxResults]
	}
	if matches == nil {
		matches = []storage.SupportEmailMatch{}
	}
	slog.Info("support email lookup", "request_id", requestID(r), "match_count", len(matches), "has_more", hasMore)
	writeJSON(w, http.StatusOK, map[string]any{
		"matches":  matches,
		"has_more": hasMore,
	})
}

var supportGrantAccountIDRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

type supportCreditGrantReq struct {
	AccountID      string `json:"account_id"`
	AmountUSD      int64  `json:"amount_usd"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

type supportUnlimitedGrantReq struct {
	AccountID      string `json:"account_id"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (s *Server) supportGrantAuthorized(w http.ResponseWriter, r *http.Request) bool {
	tok := strings.TrimSpace(s.cfg.Support.GrantToken)
	if tok == "" || !operatorBearerAuthorized(r.Header, tok) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_operator_token", "Invalid support grant token")
		return false
	}
	return true
}

func validSupportGrantNote(note string) bool {
	if note == "" || utf8.RuneCountInString(note) > supportGrantMaxNoteChars {
		return false
	}
	for _, r := range note {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func (s *Server) handleAdminSupportCreditGrant(w http.ResponseWriter, r *http.Request) {
	s.handleAdminSupportGrant(w, r, true)
}

func (s *Server) handleAdminSupportUnlimitedGrant(w http.ResponseWriter, r *http.Request) {
	s.handleAdminSupportGrant(w, r, false)
}

func (s *Server) handleAdminSupportGrant(w http.ResponseWriter, r *http.Request, isCredit bool) {
	setNoStoreHeaders(w.Header())
	if !s.supportGrantAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.supportGrantLimits == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "service_unavailable", "Support grant limiter unavailable")
		return
	}
	decision := s.supportGrantLimits.allowPerMinute("support-grant|global", supportGrantLimitRPM, s.now())
	if !decision.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many support grant requests")
		return
	}
	raw, ok := readBoundedBody(w, r, supportGrantMaxBody)
	if !ok {
		return
	}

	var (
		upstreamPath string
		fwdBody      []byte
		err          error
	)
	if isCredit {
		var req supportCreditGrantReq
		if err = decodeStrictJSON(raw, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body. amount_usd is a whole number of dollars")
			return
		}
		req.AccountID = strings.TrimSpace(req.AccountID)
		req.Note = strings.TrimSpace(req.Note)
		req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
		if !supportGrantAccountIDRE.MatchString(req.AccountID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid account")
			return
		}
		if req.AmountUSD < 1 || req.AmountUSD > supportGrantMaxCreditUSD || !validSupportGrantNote(req.Note) ||
			req.IdempotencyKey == "" || len(req.IdempotencyKey) > supportGrantMaxKeyBytes {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "amount_usd (whole dollars, 1 to 25), note (1 to 500 characters without control characters) and idempotency_key (1 to 128 bytes) are required")
			return
		}
		upstreamPath = internalSupportCreditGrantPath
		fwdBody, err = json.Marshal(req)
	} else {
		var req supportUnlimitedGrantReq
		if err = decodeStrictJSON(raw, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
			return
		}
		req.AccountID = strings.TrimSpace(req.AccountID)
		req.Note = strings.TrimSpace(req.Note)
		req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
		if !supportGrantAccountIDRE.MatchString(req.AccountID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid account")
			return
		}
		if !validSupportGrantNote(req.Note) || req.IdempotencyKey == "" || len(req.IdempotencyKey) > supportGrantUnlimMaxKey {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "note (1 to 500 characters without control characters) and idempotency_key (1 to 119 bytes) are required")
			return
		}
		upstreamPath = internalSupportUnlimitedGrantPath
		fwdBody, err = json.Marshal(req)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "service_unavailable", "Could not encode request")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + upstreamPath
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodPost, target, plansUpstreamPrefix, fwdBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("X-Request-ID", requestID(r))
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable:
	default:
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}
