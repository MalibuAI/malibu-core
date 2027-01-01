package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// SPEC-052-R006 per-key safety controls (spending budgets, rolling UTC reset
// windows, allowed_models allowlists, and spend-alert webhooks), gateway side.
// The coordinator stores key policies and enforces budgets + allowlists at
// admission; the gateway enforces allowed_models before inference dispatch /
// hold admission, passes the calling key with each admission, lists and changes
// policies only for active keys of the calling account, and enforces
// current_key_locked across every safety control field.

const (
	keyBudgetExceededMessage  = "This API key has reached its spending budget; raise or reset it in the console"
	keyModelNotAllowedMessage = "This API key is not allowed to use the requested model"
	keyBudgetBodyLimit        = 8 << 10
	// keyBudgetListLimit bounds the coordinator's budget list.
	keyBudgetListLimit = 4 << 20
	// maxKeyBudgetCredits caps a budget at 1e9 USDC (credits are 1e-6 USDC),
	// well inside the integers a JavaScript console reads exactly.
	maxKeyBudgetCredits        = 1_000_000_000_000_000
	maxKeyAllowedModels        = 50
	maxKeyAllowedModelLen      = 256
	maxKeySpendAlertThresholds = 10
	maxKeyWebhookURLLen        = 2048
	// keyBudgetCallTimeout bounds each coordinator call, some of which run
	// under the account's key-management lock.
	keyBudgetCallTimeout = 10 * time.Second
)

type keyPolicyStore interface {
	SetAPIKeyAllowedModels(ctx context.Context, keyID string, allowedModels []string, defaultTrustTier string, now time.Time) error
	InsertAPIKeyAllowedModelsIfAbsent(ctx context.Context, keyID string, allowedModels []string, defaultTrustTier string, now time.Time) error
	InvalidateAPIKeyAllowedModels(ctx context.Context, keyID string) error
}

// keyAllowedModelsGenerations counts mirror invalidations per key. A re-read
// stores its answer only if no invalidation happened while it was in flight.
var keyAllowedModelsGenerations sync.Map // key id -> *atomic.Uint64

// keyAllowedModelsLocks serializes a re-read's generation check and insert
// against an invalidation's bump and delete for the same key.
var keyAllowedModelsLocks sync.Map // key id -> *sync.Mutex

func keyAllowedModelsLock(keyID string) *sync.Mutex {
	v, _ := keyAllowedModelsLocks.LoadOrStore(keyID, new(sync.Mutex))
	return v.(*sync.Mutex)
}

func keyAllowedModelsGeneration(keyID string) *atomic.Uint64 {
	v, _ := keyAllowedModelsGenerations.LoadOrStore(keyID, new(atomic.Uint64))
	return v.(*atomic.Uint64)
}

type coordinatorKeyBudget struct {
	KeyID                   string   `json:"key_id"`
	BudgetCredits           *int64   `json:"budget_credits"`
	SpentCredits            int64    `json:"spent_credits"`
	BudgetInterval          string   `json:"budget_interval,omitempty"`
	BudgetPeriodStart       string   `json:"budget_period_start,omitempty"`
	AllowedModels           []string `json:"allowed_models,omitempty"`
	DefaultTrustTier        string   `json:"default_trust_tier,omitempty"`
	SpendAlertWebhookURL    string   `json:"spend_alert_webhook_url,omitempty"`
	SpendAlertThresholdsPct []int    `json:"spend_alert_thresholds_pct,omitempty"`
	SpendAlertSecretSet     bool     `json:"spend_alert_secret_set,omitempty"`
	SpendAlertSigningSecret string   `json:"spend_alert_signing_secret,omitempty"`
	IsResellerChild         bool     `json:"is_reseller_child,omitempty"`
}

func (b coordinatorKeyBudget) hasSafetyControl() bool {
	return b.BudgetCredits != nil || len(b.AllowedModels) > 0 || b.SpendAlertWebhookURL != ""
}

func (b coordinatorKeyBudget) hasNonStandardDefaultTrustTier() bool {
	return b.DefaultTrustTier != "" && b.DefaultTrustTier != trustTierStandard
}

// keyManagementLocks serialize, per account, each budget/policy change,
// rotation and revocation of another key from its lock check to its write, so
// a key cannot pass a check that a concurrent change is about to make false.
// SPEC-006 runs one gateway instance, so a process lock covers every writer.
var keyManagementLocks = func() (locks [64]chan struct{}) {
	for i := range locks {
		locks[i] = make(chan struct{}, 1)
	}
	return locks
}()

// lockKeyManagement takes the account's lock, giving up when the request ends.
func lockKeyManagement(ctx context.Context, accountID string) (func(), bool) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(accountID))
	lock := keyManagementLocks[h.Sum32()%uint32(len(keyManagementLocks))]
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, true
	case <-ctx.Done():
		return nil, false
	}
}

var (
	errKeyBudgetsUnconfigured = errors.New("key budgets: coordinator not configured")
	// errKeyBudgetsAbsent: the coordinator has no key-budget route (an older
	// version, or no prepaid store), so no key can have a budget there.
	errKeyBudgetsAbsent = errors.New("key budgets: coordinator has no key-budget route")
)

// callKeyBudgets calls the coordinator's internal key-budget route for the
// account and returns its status and body.
func (s *Server) callKeyBudgets(ctx context.Context, method, route, accountID, reqID string, body []byte) (int, []byte, error) {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	if base == "" {
		return 0, nil, errKeyBudgetsUnconfigured
	}
	timeout := s.policy().CoordinatorTimeout()
	if timeout <= 0 || timeout > keyBudgetCallTimeout {
		timeout = keyBudgetCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	upReq, err := newInternalUpstreamRequest(ctx, method, base+prepaidUpstreamPrefix+route, prepaidUpstreamPrefix, body)
	if err != nil {
		return 0, nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(prepaidAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", reqID)
	if body != nil {
		upReq.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, keyBudgetListLimit+1))
	if err != nil || len(payload) > keyBudgetListLimit {
		return 0, nil, errors.New("key budgets: unreadable coordinator answer")
	}
	return resp.StatusCode, payload, nil
}

// keyBudgetsFor returns the account's key policies by key id.
func (s *Server) keyBudgetsFor(ctx context.Context, accountID, reqID string) (map[string]coordinatorKeyBudget, error) {
	status, payload, err := s.callKeyBudgets(ctx, http.MethodGet, "key-budgets", accountID, reqID, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errKeyBudgetsAbsent
	}
	if status != http.StatusOK {
		return nil, errors.New("key budgets: coordinator refused the list")
	}
	var out struct {
		Data []coordinatorKeyBudget `json:"data"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, err
	}
	byKey := make(map[string]coordinatorKeyBudget, len(out.Data))
	for _, b := range out.Data {
		byKey[b.KeyID] = b
	}
	return byKey, nil
}

// errKeyBudgetNotFound: coordinator returned key_budget_not_found; reseller
// child keys fail closed on this.
var errKeyBudgetNotFound = errors.New("key budgets: key policy row not found")

// keyBudgetFor performs an O(1) primary-key lookup of a single key's policy
// via GET /internal/prepaid/key-budgets/{key_id}. Falls back to keyBudgetsFor
// only if the coordinator predates the single-key endpoint.
func (s *Server) keyBudgetFor(ctx context.Context, accountID, keyID, reqID string) (coordinatorKeyBudget, error) {
	status, payload, err := s.callKeyBudgets(ctx, http.MethodGet, "key-budgets/"+keyID, accountID, reqID, nil)
	if err != nil {
		return coordinatorKeyBudget{}, err
	}
	if status == http.StatusNotFound {
		if coordinatorErrorCode(payload) == "key_budget_not_found" {
			return coordinatorKeyBudget{KeyID: keyID}, errKeyBudgetNotFound
		}
		// Older coordinator without single-key GET route: fall back once.
		all, ferr := s.keyBudgetsFor(ctx, accountID, reqID)
		if ferr != nil {
			return coordinatorKeyBudget{}, ferr
		}
		return all[keyID], nil
	}
	if status != http.StatusOK {
		return coordinatorKeyBudget{}, errors.New("key budgets: coordinator refused single-key lookup")
	}
	var out coordinatorKeyBudget
	if err := json.Unmarshal(payload, &out); err != nil || out.KeyID != keyID {
		return coordinatorKeyBudget{}, errors.New("key budgets: invalid single-key lookup response")
	}
	return out, nil
}

// keyBudgetsBatchFor fetches up to 200 keys' policies in a single coordinator call.
func (s *Server) keyBudgetsBatchFor(ctx context.Context, accountID string, keyIDs []string, reqID string) (map[string]coordinatorKeyBudget, error) {
	outMap := make(map[string]coordinatorKeyBudget, len(keyIDs))
	if len(keyIDs) == 0 {
		return outMap, nil
	}
	reqBody, _ := json.Marshal(map[string]any{"key_ids": keyIDs})
	status, payload, err := s.callKeyBudgets(ctx, http.MethodPost, "key-budgets/batch", accountID, reqID, reqBody)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errKeyBudgetsAbsent
	}
	if status != http.StatusOK {
		return nil, errors.New("key budgets: coordinator refused batch lookup")
	}
	var resp struct {
		Data []coordinatorKeyBudget `json:"data"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, err
	}
	for _, b := range resp.Data {
		outMap[b.KeyID] = b
	}
	return outMap, nil
}

// keyModelAllowed reports whether model is permitted under allowedModels.
// Empty allowedModels allows all models; non-empty fails closed using
// NormalizeModelKey equivalence.
func keyModelAllowed(allowedModels []string, model string) bool {
	return keyModelAllowedWithPolicy(allowedModels, model, nil)
}

func keyModelAllowedWithPolicy(allowedModels []string, model string, pol *RuntimePolicy) bool {
	if len(allowedModels) == 0 {
		return true
	}
	reqNorm := pol.NormalizeModelKey(model)
	if reqNorm == "" {
		return false
	}
	for _, allowed := range allowedModels {
		// Compare stored allowlist entries strictly against compiled baseline IDs
		// (never the mutable overlay) so a legacy alias can never widen on remap.
		if config.NormalizeModelKey(allowed) == reqNorm {
			return true
		}
	}
	return false
}

// enforceKeyAllowedModel fails closed with HTTP 403 model_not_allowed_for_key
// when the calling API key has a non-empty allowed_models allowlist that does
// not include model. Returns true when dispatch may proceed.
func enforceKeyAllowedModel(w http.ResponseWriter, allowedModels []string, model string) bool {
	return enforceKeyAllowedModelWithPolicy(w, allowedModels, model, nil)
}

func enforceKeyAllowedModelWithPolicy(w http.ResponseWriter, allowedModels []string, model string, pol *RuntimePolicy) bool {
	if len(allowedModels) == 0 {
		return true
	}
	if !keyModelAllowedWithPolicy(allowedModels, model, pol) {
		writeError(w, http.StatusForbidden, "permission_error", "model_not_allowed_for_key", keyModelNotAllowedMessage)
		return false
	}
	return true
}

// The gateway keeps a mirror of each key's allowed_models (the coordinator is
// the source of truth). A key with no mirror row is "unsynced": its first
// inference request re-reads the coordinator and fails closed with 503 when
// the coordinator cannot answer. Every write path either stores the
// coordinator's value or leaves the key unsynced, never a stale value.

// mirrorKeyAllowedModels stores the coordinator's allowlist and default trust
// tier for keyID. If the write fails it falls back to invalidating the row; it
// returns an error only when the key may still carry a stale mirror.
func (s *Server) mirrorKeyAllowedModels(ctx context.Context, keyID string, allowedModels []string, defaultTrustTier string) error {
	ps, ok := s.store.(keyPolicyStore)
	if !ok {
		return nil
	}
	normTier, valid := normalizeDefaultTrustTier(defaultTrustTier)
	if !valid {
		return errors.New("key budgets: invalid mirrored default_trust_tier")
	}
	// The coordinator has already committed: a client disconnect must not
	// abort the local write.
	ctx = context.WithoutCancel(ctx)
	if err := ps.SetAPIKeyAllowedModels(ctx, keyID, allowedModels, normTier, time.Now().UTC()); err == nil {
		return nil
	}
	mu := keyAllowedModelsLock(keyID)
	mu.Lock()
	defer mu.Unlock()
	keyAllowedModelsGeneration(keyID).Add(1)
	return ps.InvalidateAPIKeyAllowedModels(ctx, keyID)
}

// invalidateKeyAllowedModels marks keyID unsynced before its policy changes,
// so a crash between the coordinator commit and the mirror write cannot
// leave the old allowlist in force.
func (s *Server) invalidateKeyAllowedModels(ctx context.Context, keyID string) error {
	ps, ok := s.store.(keyPolicyStore)
	if !ok {
		return nil
	}
	mu := keyAllowedModelsLock(keyID)
	mu.Lock()
	defer mu.Unlock()
	keyAllowedModelsGeneration(keyID).Add(1)
	return ps.InvalidateAPIKeyAllowedModels(ctx, keyID)
}

// syncKeyAllowedModels fills v.AllowedModels from the coordinator when the
// gateway mirror for the key is missing or unreadable, and stores the answer.
// A coordinator without key budgets (unconfigured or no route) holds no
// policy, so the key is unrestricted. Any other failure is returned so the
// caller fails closed.
func (s *Server) syncKeyAllowedModels(ctx context.Context, v *storage.KeyValidation, reqID string) error {
	if v == nil || v.AllowedModelsSynced {
		return nil
	}
	isChild := isResellerChildRequest(ctx)
	if !isChild {
		meta, merr := s.lookupResellerKeyMeta(ctx, v.KeyID)
		if merr != nil {
			return merr
		}
		isChild = meta.KeyKind == storage.KeyKindResellerChild
	}
	return s.syncKeyAllowedModelsWithChild(ctx, v, reqID, isChild)
}

func (s *Server) syncKeyAllowedModelsWithChild(ctx context.Context, v *storage.KeyValidation, reqID string, isChild bool) error {
	if v == nil || v.AllowedModelsSynced {
		return nil
	}
	gen := keyAllowedModelsGeneration(v.KeyID)
	before := gen.Load()
	ownPolicy, err := s.keyBudgetFor(ctx, v.AccountID, v.KeyID, reqID)
	switch {
	case errors.Is(err, errKeyBudgetNotFound):
		// Reseller child keys MUST fail closed when their policy row is missing.
		if isChild {
			return errKeyBudgetNotFound
		}
		ownPolicy = coordinatorKeyBudget{KeyID: v.KeyID}
	case errors.Is(err, errKeyBudgetsUnconfigured), errors.Is(err, errKeyBudgetsAbsent):
		// Reseller child keys fail closed when coordinator budgets are unavailable.
		if isChild {
			return err
		}
		// Per SPEC-052-R006, an unconfigured coordinator or one returning 404
		// (no key-budget route) holds no key policy, so this request runs
		// unrestricted at standard tier without persisting to the mirror
		// (the key re-reads once the route exists). Any transport error, 5xx,
		// or unreadable response returns err and fails closed with 503.
		v.AllowedModels = nil
		v.DefaultTrustTier = trustTierStandard
		v.AllowedModelsSynced = true
		return nil
	case err != nil:
		return err
	}
	own := ownPolicy.AllowedModels
	ownTier, ok := normalizeDefaultTrustTier(ownPolicy.DefaultTrustTier)
	if !ok {
		return errors.New("key budgets: coordinator returned invalid default_trust_tier")
	}
	// Store only the caller's own key, only if its row is still absent and no
	// PATCH invalidated it meanwhile; a PATCH's own rewrite always wins.
	if ps, ok := s.store.(keyPolicyStore); ok {
		mu := keyAllowedModelsLock(v.KeyID)
		mu.Lock()
		if gen.Load() == before {
			_ = ps.InsertAPIKeyAllowedModelsIfAbsent(context.WithoutCancel(ctx), v.KeyID, own, ownTier, time.Now().UTC())
		}
		mu.Unlock()
	}
	v.AllowedModels = own
	v.DefaultTrustTier = ownTier
	v.AllowedModelsSynced = true
	return nil
}

// enforceKeyAllowedModelFor syncs the key's allowlist if needed and applies
// it. It writes the refusal and returns false when dispatch must stop.
func (s *Server) enforceKeyAllowedModelFor(w http.ResponseWriter, r *http.Request, v *storage.KeyValidation, model string) (ok bool, status int, code string) {
	if v == nil {
		return true, 0, ""
	}
	if err := s.syncKeyAllowedModels(r.Context(), v, requestID(r)); err != nil {
		writeKeyBudgetsUnavailable(w)
		return false, http.StatusServiceUnavailable, "key_budgets_unavailable"
	}
	if !enforceKeyAllowedModelWithPolicy(w, v.AllowedModels, model, s.policy()) {
		return false, http.StatusForbidden, "model_not_allowed_for_key"
	}
	return true, 0, ""
}

func writeKeyBudgetsUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly")
}

// handleKeys serves GET/POST /v1/keys, GET/PATCH /v1/keys/{key_id},
// POST /v1/keys/{key_id}/topup, and POST /v1/keys/{key_id}/revoke.
func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/keys"), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		s.listKeys(w, r)
	case rest == "" && r.Method == http.MethodPost:
		s.handleCreateChildKey(w, r)
	case rest == "":
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	case !strings.Contains(rest, "/") && r.Method == http.MethodGet:
		s.handleGetKey(w, r, rest)
	case !strings.Contains(rest, "/") && r.Method == http.MethodPatch:
		s.patchKey(w, r, rest)
	case !strings.Contains(rest, "/"):
		w.Header().Set("Allow", "GET, PATCH")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	case strings.HasSuffix(rest, "/topup") && strings.Count(rest, "/") == 1:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		s.handleTopUpChildKey(w, r, strings.TrimSuffix(rest, "/topup"))
	case strings.HasSuffix(rest, "/revoke") && strings.Count(rest, "/") == 1:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		s.handleRevokeChildKey(w, r, strings.TrimSuffix(rest, "/revoke"))
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nonNilInts(v []int) []int {
	if v == nil {
		return []int{}
	}
	return v
}

func keyBudgetPublicFields(b coordinatorKeyBudget, locked bool) map[string]any {
	out := map[string]any{
		"key_id":                     b.KeyID,
		"budget_credits":             b.BudgetCredits,
		"spent_credits":              b.SpentCredits,
		"budget_interval":            cmp.Or(b.BudgetInterval, "none"),
		"budget_period_start":        nil,
		"allowed_models":             nonNilStrings(b.AllowedModels),
		"default_trust_tier":         cmp.Or(b.DefaultTrustTier, trustTierStandard),
		"spend_alert_webhook_url":    nil,
		"spend_alert_thresholds_pct": nonNilInts(b.SpendAlertThresholdsPct),
		"spend_alert_secret_set":     b.SpendAlertSecretSet,
	}
	if b.BudgetPeriodStart != "" {
		out["budget_period_start"] = b.BudgetPeriodStart
	}
	if b.SpendAlertWebhookURL != "" {
		if locked {
			out["spend_alert_webhook_url"] = maskedWebhookURL
		} else {
			out["spend_alert_webhook_url"] = b.SpendAlertWebhookURL
		}
	}
	if b.SpendAlertSigningSecret != "" && !locked {
		out["spend_alert_signing_secret"] = b.SpendAlertSigningSecret
	}
	if b.IsResellerChild {
		out["is_reseller_child"] = true
	}
	return out
}

// listKeys gives the account's keys with their safety controls and spend.
// When limit/cursor/external_id/status are passed (or the caller is a
// reseller provisioning key), results are cursor-paginated (default 50, max 200)
// using single-key policy lookups with lazy per-key rollover.
func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	rawLimit := strings.TrimSpace(q.Get("limit"))
	cursor := strings.TrimSpace(q.Get("cursor"))
	extID := strings.TrimSpace(q.Get("external_id"))
	statusFilter := strings.TrimSpace(q.Get("status"))
	paginated := meta.KeyKind == storage.KeyKindResellerProvisioning ||
		rawLimit != "" || cursor != "" || extID != "" || statusFilter != ""
	if paginated {
		rs, hasRS := s.store.(resellerStore)
		if !hasRS {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "api_keys_unavailable", "Could not list API keys")
			return
		}
		limit := resellerKeysPageDefault
		if rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 || parsed > resellerKeysPageMax {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "limit must be an integer between 1 and 200")
				return
			}
			limit = parsed
		}
		if statusFilter != "" && statusFilter != "active" && statusFilter != "suspended" && statusFilter != "revoked" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_status", "status must be active, suspended, or revoked")
			return
		}
		keyKindFilter := ""
		if meta.KeyKind == storage.KeyKindResellerProvisioning {
			keyKindFilter = storage.KeyKindResellerChild
		}
		keys, nextCursor, err := rs.ListAPIKeysPaginated(r.Context(), validation.AccountID, cursor, limit, keyKindFilter, extID, statusFilter)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
			return
		}
		locked := meta.KeyKind == storage.KeyKindResellerChild || meta.KeyKind == storage.KeyKindResellerProvisioning
		keyIDs := make([]string, len(keys))
		for i, k := range keys {
			keyIDs[i] = k.KeyID
		}
		batchBudgets, batchErr := s.keyBudgetsBatchFor(r.Context(), validation.AccountID, keyIDs, requestID(r))
		budgetsAvailable := batchErr == nil
		if errors.Is(batchErr, errKeyBudgetsAbsent) {
			// Older coordinator without batch route: fall back to single-key lookup.
			batchBudgets = make(map[string]coordinatorKeyBudget, len(keyIDs))
			budgetsAvailable = true
			for _, id := range keyIDs {
				b, berr := s.keyBudgetFor(r.Context(), validation.AccountID, id, requestID(r))
				if errors.Is(berr, errKeyBudgetNotFound) {
					continue
				}
				if berr != nil {
					budgetsAvailable = false
					break
				}
				batchBudgets[id] = b
			}
		}
		data := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			row := map[string]any{
				"key_id":            k.KeyID,
				"prefix":            k.KeyHashPrefix,
				"key_prefix":        k.KeyHashPrefix,
				"status":            k.Status,
				"key_kind":          cmpOr(k.KeyKind, storage.KeyKindStandard),
				"external_id":       k.ExternalID,
				"rpm_limit":         k.RPMLimit,
				"concurrency_limit": k.ConcurrencyLimit,
				"created_at":        k.CreatedAt.UTC().Format(time.RFC3339Nano),
				"current":           k.KeyID == validation.KeyID,
			}
			if !k.RevokedAt.IsZero() {
				row["revoked_at"] = k.RevokedAt.UTC().Format(time.RFC3339Nano)
			}
			if !k.SuspendedAt.IsZero() {
				row["suspended_at"] = k.SuspendedAt.UTC().Format(time.RFC3339Nano)
			}
			if budgetsAvailable {
				b := batchBudgets[k.KeyID]
				b.KeyID = k.KeyID
				for bk, bv := range keyBudgetPublicFields(b, locked) {
					if bk != "key_id" {
						row[bk] = bv
					}
				}
			}
			data = append(data, row)
		}
		out := map[string]any{"object": "list", "data": data, "budgets_available": budgetsAvailable}
		if nextCursor != "" {
			out["next_cursor"] = nextCursor
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, out)
		return
	}
	keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	budgets, budgetErr := s.keyBudgetsFor(r.Context(), validation.AccountID, requestID(r))
	locked := false
	if budgetErr == nil {
		locked = keyBudgetLocked(validation.AccountID, keys, budgets, validation.KeyID)
	}
	data := usageKeysJSON(keys)
	for _, key := range data {
		id, _ := key["key_id"].(string)
		key["key_prefix"] = key["prefix"]
		key["current"] = id == validation.KeyID
		if budgetErr == nil {
			b := budgets[id]
			b.KeyID = id
			for k, v := range keyBudgetPublicFields(b, locked) {
				if k != "key_id" {
					key[k] = v
				}
			}
		}
	}
	out := map[string]any{"object": "list", "data": data, "budgets_available": budgetErr == nil}
	if budgetErr == nil {
		// Whether the calling key may change safety controls or revoke other
		// keys, so a console can disable those actions instead of meeting 403.
		out["current_key_locked"] = locked
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, out)
}

type keyPatchValidationError struct {
	code string
	msg  string
}

func (e *keyPatchValidationError) Error() string { return e.msg }

// normalizeKeyBudgetPatchBody validates and canonicalizes a PATCH
// /v1/keys/{key_id} body so the gateway only forwards documented fields and
// normalizes allowed_models through NormalizeModelKey / PublicModelIDFor.
func normalizeKeyBudgetPatchBody(raw []byte) ([]byte, *keyPatchValidationError) {
	return normalizeKeyBudgetPatchBodyWithPolicy(raw, nil)
}

func normalizeKeyBudgetPatchBodyWithPolicy(raw []byte, pol *RuntimePolicy) ([]byte, *keyPatchValidationError) {
	var req struct {
		BudgetCredits           json.RawMessage `json:"budget_credits"`
		ResetSpent              *bool           `json:"reset_spent"`
		BudgetInterval          json.RawMessage `json:"budget_interval"`
		AllowedModels           json.RawMessage `json:"allowed_models"`
		DefaultTrustTier        json.RawMessage `json:"default_trust_tier"`
		SpendAlertWebhookURL    json.RawMessage `json:"spend_alert_webhook_url"`
		SpendAlertThresholdsPct json.RawMessage `json:"spend_alert_thresholds_pct"`
		RotateSpendAlertSecret  *bool           `json:"rotate_spend_alert_secret"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		return nil, &keyPatchValidationError{
			code: "invalid_request_body",
			msg:  "Invalid key safety controls request body",
		}
	}
	resetSpent := req.ResetSpent != nil && *req.ResetSpent
	rotateSecret := req.RotateSpendAlertSecret != nil && *req.RotateSpendAlertSecret
	hasAction := len(req.BudgetCredits) > 0 || resetSpent ||
		len(req.BudgetInterval) > 0 || len(req.AllowedModels) > 0 ||
		len(req.DefaultTrustTier) > 0 ||
		len(req.SpendAlertWebhookURL) > 0 || len(req.SpendAlertThresholdsPct) > 0 ||
		rotateSecret
	if !hasAction {
		return nil, &keyPatchValidationError{
			code: "invalid_request_body",
			msg:  "At least one key safety control field is required",
		}
	}

	out := make(map[string]any)
	if len(req.BudgetCredits) > 0 {
		if string(req.BudgetCredits) == "null" {
			out["budget_credits"] = nil
		} else {
			var v int64
			if err := json.Unmarshal(req.BudgetCredits, &v); err != nil || v < 0 || v > maxKeyBudgetCredits {
				return nil, &keyPatchValidationError{
					code: "invalid_budget",
					msg:  "budget_credits must be a non-negative integer or null",
				}
			}
			out["budget_credits"] = v
		}
	}
	if resetSpent {
		out["reset_spent"] = true
	}
	if len(req.BudgetInterval) > 0 {
		if string(req.BudgetInterval) == "null" {
			out["budget_interval"] = "none"
		} else {
			var interval string
			if err := json.Unmarshal(req.BudgetInterval, &interval); err != nil {
				return nil, &keyPatchValidationError{
					code: "invalid_budget_interval",
					msg:  "budget_interval must be one of none, daily, weekly, monthly",
				}
			}
			switch interval {
			case "none", "daily", "weekly", "monthly":
				out["budget_interval"] = interval
			default:
				return nil, &keyPatchValidationError{
					code: "invalid_budget_interval",
					msg:  "budget_interval must be one of none, daily, weekly, monthly",
				}
			}
		}
	}
	if len(req.AllowedModels) > 0 {
		if string(req.AllowedModels) == "null" {
			out["allowed_models"] = []string{}
		} else {
			var rawModels []string
			if err := json.Unmarshal(req.AllowedModels, &rawModels); err != nil || len(rawModels) > maxKeyAllowedModels {
				return nil, &keyPatchValidationError{
					code: "invalid_allowed_models",
					msg:  "allowed_models must be an array of up to 50 model IDs or null",
				}
			}
			seenNorm := make(map[string]struct{}, len(rawModels))
			canon := make([]string, 0, len(rawModels))
			for _, m := range rawModels {
				trimmed := strings.TrimSpace(m)
				if trimmed == "" || len(trimmed) > maxKeyAllowedModelLen {
					return nil, &keyPatchValidationError{
						code: "invalid_allowed_models",
						msg:  "allowed_models must contain non-empty model IDs of at most 256 characters",
					}
				}
				norm := pol.NormalizeModelKey(trimmed)
				if norm == "" {
					return nil, &keyPatchValidationError{
						code: "invalid_allowed_models",
						msg:  "allowed_models contains an invalid model ID",
					}
				}
				if _, dup := seenNorm[norm]; dup {
					continue
				}
				seenNorm[norm] = struct{}{}
				if pub := config.PublicModelIDFor(trimmed); pub != "" {
					canon = append(canon, pub)
				} else {
					canon = append(canon, norm)
				}
			}
			sort.Strings(canon)
			out["allowed_models"] = canon
		}
	}
	if len(req.DefaultTrustTier) > 0 {
		if string(req.DefaultTrustTier) == "null" {
			out["default_trust_tier"] = trustTierStandard
		} else {
			var tier string
			if err := json.Unmarshal(req.DefaultTrustTier, &tier); err != nil {
				return nil, &keyPatchValidationError{
					code: "invalid_default_trust_tier",
					msg:  "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null",
				}
			}
			normTier, ok := normalizeDefaultTrustTier(tier)
			if !ok {
				return nil, &keyPatchValidationError{
					code: "invalid_default_trust_tier",
					msg:  "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null",
				}
			}
			out["default_trust_tier"] = normTier
		}
	}
	if len(req.SpendAlertWebhookURL) > 0 {
		if string(req.SpendAlertWebhookURL) == "null" {
			out["spend_alert_webhook_url"] = nil
		} else {
			var hookURL string
			if err := json.Unmarshal(req.SpendAlertWebhookURL, &hookURL); err != nil || len(hookURL) > maxKeyWebhookURLLen {
				return nil, &keyPatchValidationError{
					code: "invalid_webhook_url",
					msg:  "spend_alert_webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment",
				}
			}
			if hookURL != "" {
				u, err := url.Parse(hookURL)
				if err != nil || strings.TrimSpace(hookURL) != hookURL || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" || (u.Port() != "" && u.Port() != "443") || u.Hostname() == "" {
					return nil, &keyPatchValidationError{
						code: "invalid_webhook_url",
						msg:  "spend_alert_webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment",
					}
				}
			}
			out["spend_alert_webhook_url"] = hookURL
		}
	}
	if len(req.SpendAlertThresholdsPct) > 0 {
		if string(req.SpendAlertThresholdsPct) == "null" {
			out["spend_alert_thresholds_pct"] = []int{}
		} else {
			var rawThresholds []int
			if err := json.Unmarshal(req.SpendAlertThresholdsPct, &rawThresholds); err != nil || len(rawThresholds) > maxKeySpendAlertThresholds {
				return nil, &keyPatchValidationError{
					code: "invalid_spend_alert",
					msg:  "spend_alert_thresholds_pct must be an array of up to 10 integers from 1 to 100",
				}
			}
			seen := make(map[int]struct{}, len(rawThresholds))
			norm := make([]int, 0, len(rawThresholds))
			for _, pct := range rawThresholds {
				if pct < 1 || pct > 100 {
					return nil, &keyPatchValidationError{
						code: "invalid_spend_alert",
						msg:  "spend_alert_thresholds_pct values must be integers from 1 to 100",
					}
				}
				if _, dup := seen[pct]; dup {
					continue
				}
				seen[pct] = struct{}{}
				norm = append(norm, pct)
			}
			sort.Ints(norm)
			out["spend_alert_thresholds_pct"] = norm
		}
	}
	if rotateSecret {
		out["rotate_spend_alert_secret"] = true
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, &keyPatchValidationError{
			code: "invalid_request_body",
			msg:  "Invalid key safety controls request body",
		}
	}
	return encoded, nil
}

// patchKey updates an active or suspended key's safety controls or suspended state.
func (s *Server) patchKey(w http.ResponseWriter, r *http.Request, keyID string) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	if unescaped, err := url.PathUnescape(keyID); err != nil || unescaped != keyID {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, keyBudgetBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if err != nil {
		writeRequestBodyReadError(w, err)
		return
	}
	// Check optional reseller {suspended: true|false} field.
	var suspendProbe struct {
		Suspended *bool `json:"suspended"`
	}
	_ = json.Unmarshal(raw, &suspendProbe)
	var remainingRaw []byte
	if suspendProbe.Suspended != nil {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid key safety controls request body")
			return
		}
		delete(m, "suspended")
		if len(m) > 0 {
			remainingRaw, _ = json.Marshal(m)
		}
	} else {
		remainingRaw = raw
	}
	var forwardBody []byte
	if len(remainingRaw) > 0 {
		var valErr *keyPatchValidationError
		forwardBody, valErr = normalizeKeyBudgetPatchBodyWithPolicy(remainingRaw, s.policy())
		if valErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", valErr.code, valErr.msg)
			return
		}
	}

	// Provisioning keys and reseller suspend toggles use O(1) single-key lookup.
	if meta.KeyKind == storage.KeyKindResellerProvisioning || suspendProbe.Suspended != nil {
		rs, hasRS := s.store.(resellerStore)
		if !hasRS {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key lookup unavailable")
			return
		}
		unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
		if !locked {
			writeKeyBudgetsUnavailable(w)
			return
		}
		defer unlock()
		target, gerr := rs.GetAPIKeyByIDForAccount(r.Context(), validation.AccountID, keyID)
		if errors.Is(gerr, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
			return
		}
		if gerr != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not look up API key")
			return
		}
		if target.Status == "revoked" {
			writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
			return
		}
		if meta.KeyKind == storage.KeyKindResellerProvisioning && target.KeyKind != storage.KeyKindResellerChild {
			writeProvisioningKeyForbidden(w, "Provisioning keys can only modify child keys")
			return
		}
		if meta.KeyKind != storage.KeyKindResellerProvisioning {
			if s.callerIsBudgetLockedForMutation(w, r, validation, meta) {
				return
			}
		}
		// Reject free-tier models in allowed_models for reseller child keys.
		if target.KeyKind == storage.KeyKindResellerChild && len(forwardBody) > 0 {
			var modelCheck struct {
				AllowedModels []string `json:"allowed_models"`
			}
			if json.Unmarshal(forwardBody, &modelCheck) == nil {
				for _, m := range modelCheck.AllowedModels {
					if s.isResellerChildBlockedModel(m) {
						writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "Free-tier models are not allowed on this child key")
						return
					}
				}
			}
		}
		// Gate resuming or policy-widening changes on active reseller status
		// and reject non-operator resume of operator/init-suspended keys BEFORE
		// issuing any coordinator mutation.
		resuming := suspendProbe.Suspended != nil && !*suspendProbe.Suspended
		if resuming && (target.SuspendedBy == "operator" || target.SuspendedBy == "init") {
			writeError(w, http.StatusForbidden, "permission_error", errCodeOperatorSuspended, "This key was suspended by an operator and cannot be resumed via the API")
			return
		}
		if target.KeyKind == storage.KeyKindResellerChild && (resuming || len(forwardBody) > 0) {
			rsStatus, rerr := s.fetchResellerStatus(r.Context(), validation.AccountID, requestID(r))
			if rerr != nil {
				writeKeyBudgetsUnavailable(w)
				return
			}
			if !rsStatus.Approved {
				writeError(w, http.StatusForbidden, "permission_error", "reseller_not_approved", "This partner account is not active")
				return
			}
		}
		// Execute coordinator PUT BEFORE toggling local suspended state so a
		// failed coordinator call never leaves a half-applied patch.
		var coordBudget *coordinatorKeyBudget
		putCtx := context.WithoutCancel(r.Context())
		mirrored := false
		if len(forwardBody) > 0 {
			if err := s.invalidateKeyAllowedModels(r.Context(), keyID); err != nil {
				writeKeyBudgetsUnavailable(w)
				return
			}
			defer func() {
				if !mirrored {
					_ = s.invalidateKeyAllowedModels(putCtx, keyID)
				}
			}()
			status, payload, cerr := s.callKeyBudgets(putCtx, http.MethodPut, "key-budgets/"+keyID, validation.AccountID, requestID(r), forwardBody)
			if cerr != nil || status != http.StatusOK {
				writeKeyBudgetPutError(w, status, payload, cerr)
				return
			}
			var b coordinatorKeyBudget
			if json.Unmarshal(payload, &b) != nil || b.KeyID != keyID {
				writeKeyBudgetsUnavailable(w)
				return
			}
			mirrored = s.mirrorKeyAllowedModels(putCtx, keyID, b.AllowedModels, b.DefaultTrustTier) == nil
			coordBudget = &b
		}
		if suspendProbe.Suspended != nil {
			updated, serr := rs.SetAPIKeySuspendedForAccount(r.Context(), validation.AccountID, keyID, *suspendProbe.Suspended, meta.KeyKind, requestID(r), s.now().UTC())
			if errors.Is(serr, sqlite.ErrOperatorSuspended) {
				writeError(w, http.StatusForbidden, "permission_error", errCodeOperatorSuspended, "This key was suspended by an operator and cannot be resumed via the API")
				return
			}
			if errors.Is(serr, sqlite.ErrAPIKeyRevoked) || errors.Is(serr, storage.ErrNotFound) {
				writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
				return
			}
			if serr != nil {
				writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not update key suspended state")
				return
			}
			target = updated
		}
		if coordBudget == nil {
			out := map[string]any{
				"key_id":      target.KeyID,
				"status":      target.Status,
				"key_kind":    cmpOr(target.KeyKind, storage.KeyKindStandard),
				"external_id": target.ExternalID,
			}
			if !target.SuspendedAt.IsZero() {
				out["suspended_at"] = target.SuspendedAt.UTC().Format(time.RFC3339Nano)
			}
			setNoStoreHeaders(w.Header())
			writeJSON(w, http.StatusOK, out)
			return
		}
		out := keyBudgetPublicFields(*coordBudget, meta.KeyKind == storage.KeyKindResellerProvisioning)
		out["status"] = target.Status
		out["external_id"] = target.ExternalID
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, out)
		return
	}

	keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	if !accountHasActiveKey(keys, keyID) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	// Re-read the keys under the lock: a revoke may have landed since.
	keys, err = s.store.ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	}
	if !accountHasActiveKey(keys, validation.KeyID) {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return
	}
	if !accountHasActiveKey(keys, keyID) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	callerBudget, err := s.keyBudgetFor(r.Context(), validation.AccountID, validation.KeyID, requestID(r))
	if err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	}
	if keyBudgetLocked(validation.AccountID, keys, map[string]coordinatorKeyBudget{validation.KeyID: callerBudget}, validation.KeyID) {
		writeKeyBudgetLocked(w)
		return
	}
	if err := s.invalidateKeyAllowedModels(r.Context(), keyID); err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	}
	// The PUT may commit even when its answer is lost, so it is not
	// cancellable, and any outcome other than a stored mirror invalidates
	// again: a re-read that raced the PUT then never stores the old value.
	putCtx := context.WithoutCancel(r.Context())
	mirrored := false
	defer func() {
		if !mirrored {
			_ = s.invalidateKeyAllowedModels(putCtx, keyID)
		}
	}()
	status, payload, err := s.callKeyBudgets(putCtx, http.MethodPut, "key-budgets/"+keyID, validation.AccountID, requestID(r), forwardBody)
	if err != nil || status != http.StatusOK {
		writeKeyBudgetPutError(w, status, payload, err)
		return
	}
	var b coordinatorKeyBudget
	if json.Unmarshal(payload, &b) != nil || b.KeyID != keyID {
		writeKeyBudgetsUnavailable(w)
		return
	}
	// Best effort: on failure the key stays unsynced (invalidated above)
	// and its next inference request re-reads the coordinator.
	mirrored = s.mirrorKeyAllowedModels(putCtx, keyID, b.AllowedModels, b.DefaultTrustTier) == nil
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, keyBudgetPublicFields(b, false))
}

func writeKeyBudgetPutError(w http.ResponseWriter, status int, payload []byte, err error) {
	switch {
	case err != nil || status >= 500 || status == http.StatusUnauthorized || status == http.StatusNotFound:
		writeKeyBudgetsUnavailable(w)
	case status == http.StatusConflict:
		writeError(w, http.StatusConflict, "invalid_request_error", coordinatorErrorCode(payload), coordinatorErrorMessage(payload, "Key policy conflict"))
	case status == http.StatusBadRequest:
		switch coordinatorErrorCode(payload) {
		case "invalid_budget":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be a non-negative integer or null")
		case "invalid_allowed_models":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models must contain at most 50 valid model IDs")
		case "invalid_default_trust_tier":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_default_trust_tier", "default_trust_tier must be one of standard, zdr, relay-blind, tee, or null")
		case "invalid_budget_interval":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget_interval", "budget_interval must be one of none, daily, weekly, monthly")
		case "invalid_webhook_url":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_webhook_url", "spend_alert_webhook_url must be https:// on port 443 with a public host name, no credentials and no fragment")
		case "invalid_spend_alert":
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_spend_alert", "Invalid spend alert configuration")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid key safety controls request body")
		}
	default:
		writeKeyBudgetsUnavailable(w)
	}
}

func coordinatorErrorCode(payload []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(payload, &env)
	return env.Error.Code
}

// coordinatorErrorMessage is the message of a coordinator error, or fallback
// when it has none.
func coordinatorErrorMessage(payload []byte, fallback string) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(payload, &env)
	if env.Error.Message == "" {
		return fallback
	}
	return env.Error.Message
}

func accountHasActiveKey(keys []storage.APIKeySummary, keyID string) bool {
	for _, k := range keys {
		if k.KeyID == keyID {
			return k.Status == "active"
		}
	}
	return false
}

// keyRotationBlocked reports whether the key has any safety control (budget,
// allowed_models, spend-alert webhook) or non-standard default_trust_tier,
// which a rotation would drop (SPEC-052-R006). It fails closed when policies
// may exist but the coordinator cannot say.
func (s *Server) keyRotationBlocked(ctx context.Context, accountID, keyID, reqID string) (bool, error) {
	b, err := s.keyBudgetFor(ctx, accountID, keyID, reqID)
	if errors.Is(err, errKeyBudgetNotFound) {
		return false, nil
	}
	if errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return b.IsResellerChild || b.hasSafetyControl() || b.hasNonStandardDefaultTrustTier(), nil
}

// keyBudgetLocked reports whether the calling key may not manage keys: it has
// a budget, model allowlist, or spend-alert webhook, so a scoped key handed to
// an agent cannot widen its own limits or change or revoke another key. Reseller
// child keys are ALWAYS locked regardless of budget_credits or active key count.
func keyBudgetLocked(accountID string, keys []storage.APIKeySummary, budgets map[string]coordinatorKeyBudget, callerKeyID string) bool {
	if budgets[callerKeyID].IsResellerChild {
		return true
	}
	if !budgets[callerKeyID].hasSafetyControl() {
		return false
	}
	if !isPrepaidAccount(accountID) && !isInstantSignupAccount(accountID) {
		return true
	}
	for _, k := range keys {
		if k.KeyID != callerKeyID && k.Status == "active" {
			return true
		}
	}
	return false
}

func writeKeyBudgetLocked(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "permission_error", "key_budget_locked", "A key with spending or model restrictions cannot change key safety controls or other keys; use an unrestricted key, or sign in for one")
}

// keyRevokeLocked reports whether the calling key may not revoke another key
// (see keyBudgetLocked): revoking the account's unrestricted keys would let a
// restricted key unlock itself. A key may always revoke itself. Fails closed
// when policies may exist but the coordinator cannot say.
func (s *Server) keyRevokeLocked(ctx context.Context, accountID, callerKeyID, reqID string) (bool, error) {
	b, err := s.keyBudgetFor(ctx, accountID, callerKeyID, reqID)
	if errors.Is(err, errKeyBudgetNotFound) {
		return false, nil
	}
	if errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if b.IsResellerChild {
		return true, nil
	}
	if !b.hasSafetyControl() {
		return false, nil
	}
	keys, err := s.store.ListAPIKeys(ctx, accountID)
	if err != nil {
		return false, err
	}
	return keyBudgetLocked(accountID, keys, map[string]coordinatorKeyBudget{callerKeyID: b}, callerKeyID), nil
}
