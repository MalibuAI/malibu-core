package genesis

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
)

const genesisProfilesTableSchema = `
CREATE TABLE IF NOT EXISTS genesis_provider_profiles (
    provider_id    TEXT PRIMARY KEY,
    display_handle TEXT NOT NULL DEFAULT '',
    x_handle       TEXT NOT NULL DEFAULT '',
    updated_at_utc TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_genesis_profiles_display_handle_ci
    ON genesis_provider_profiles (LOWER(display_handle))
    WHERE display_handle != '';
`

var (
	// ErrInvalidProfile indicates a display_handle or x_handle failed validation.
	ErrInvalidProfile = errors.New("invalid provider profile")
	// ErrHandleTaken indicates the requested display_handle is claimed by another provider.
	ErrHandleTaken = errors.New("display handle already taken")

	displayHandleRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{2,23}$`)
	xHandleRE       = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)

	reservedDisplayHandles = map[string]struct{}{
		"admin":     {},
		"malibu":    {},
		"official":  {},
		"system":    {},
		"root":      {},
		"support":   {},
		"moderator": {},
		"operator":  {},
	}
)

// ProviderProfile holds a provider's optional public Genesis display handle and X/Twitter handle.
type ProviderProfile struct {
	ProviderID    string `json:"provider_id"`
	DisplayHandle string `json:"display_handle"`
	XHandle       string `json:"x_handle"`
	UpdatedAtUTC  string `json:"updated_at_utc,omitempty"`
}

// InitProfilesTable creates the genesis_provider_profiles table and case-insensitive
// unique partial index on the coordinator writer DB.
func InitProfilesTable(ctx context.Context, writeDB *sql.DB) error {
	if writeDB == nil {
		return nil
	}
	if _, err := writeDB.ExecContext(ctx, genesisProfilesTableSchema); err != nil {
		return fmt.Errorf("genesis init profiles table: %w", err)
	}
	return nil
}

// LoadProfiles loads all opted-in provider profiles keyed by provider_id.
func LoadProfiles(ctx context.Context, readDB *sql.DB) (map[string]ProviderProfile, error) {
	out := make(map[string]ProviderProfile)
	if readDB == nil {
		return out, nil
	}
	rows, err := readDB.QueryContext(ctx, `
SELECT provider_id,
       COALESCE(display_handle, ''),
       COALESCE(x_handle, ''),
       COALESCE(updated_at_utc, '')
  FROM genesis_provider_profiles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ProviderProfile
		if err := rows.Scan(&p.ProviderID, &p.DisplayHandle, &p.XHandle, &p.UpdatedAtUTC); err != nil {
			return nil, err
		}
		p.ProviderID = strings.TrimSpace(p.ProviderID)
		if p.ProviderID == "" {
			continue
		}
		out[p.ProviderID] = p
	}
	return out, rows.Err()
}

// LoadProfile reads a single provider's profile, returning empty handles when unset.
func LoadProfile(ctx context.Context, readDB *sql.DB, providerID string) (ProviderProfile, error) {
	pid := strings.TrimSpace(providerID)
	if pid == "" {
		return ProviderProfile{}, fmt.Errorf("%w: provider_id is required", ErrInvalidProfile)
	}
	if readDB == nil {
		return ProviderProfile{}, errors.New("profile read DB unavailable")
	}
	var p ProviderProfile
	err := readDB.QueryRowContext(ctx, `
SELECT provider_id,
       COALESCE(display_handle, ''),
       COALESCE(x_handle, ''),
       COALESCE(updated_at_utc, '')
  FROM genesis_provider_profiles
 WHERE provider_id = ?`, pid).Scan(&p.ProviderID, &p.DisplayHandle, &p.XHandle, &p.UpdatedAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderProfile{ProviderID: pid}, nil
	}
	if err != nil {
		return ProviderProfile{}, err
	}
	return p, nil
}

// ValidateAndNormalizeProfile validates and normalizes optional display and X handles.
func ValidateAndNormalizeProfile(displayHandle, xHandle string) (string, string, error) {
	dh := strings.TrimSpace(displayHandle)
	if dh != "" {
		if !displayHandleRE.MatchString(dh) {
			return "", "", fmt.Errorf("%w: display_handle must be 3-24 chars [a-zA-Z0-9._-] starting with alphanumeric", ErrInvalidProfile)
		}
		lower := strings.ToLower(dh)
		if strings.HasPrefix(lower, "node-") {
			return "", "", fmt.Errorf("%w: display_handle cannot start with node-", ErrInvalidProfile)
		}
		if _, reserved := reservedDisplayHandles[lower]; reserved {
			return "", "", fmt.Errorf("%w: display_handle is reserved", ErrInvalidProfile)
		}
	}

	xh := strings.TrimPrefix(strings.TrimSpace(xHandle), "@")
	if xh != "" && !xHandleRE.MatchString(xh) {
		return "", "", fmt.Errorf("%w: x_handle must be 1-15 chars [A-Za-z0-9_]", ErrInvalidProfile)
	}
	return dh, xh, nil
}

// UpsertProfile validates and persists a provider's optional display_handle and x_handle.
func UpsertProfile(ctx context.Context, writeDB *sql.DB, providerID, displayHandle, xHandle string, now time.Time) (ProviderProfile, error) {
	pid := strings.TrimSpace(providerID)
	if pid == "" {
		return ProviderProfile{}, fmt.Errorf("%w: provider_id is required", ErrInvalidProfile)
	}
	dh, xh, err := ValidateAndNormalizeProfile(displayHandle, xHandle)
	if err != nil {
		return ProviderProfile{}, err
	}
	if writeDB == nil {
		return ProviderProfile{}, errors.New("profile write DB unavailable")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	updatedAt := now.Format(time.RFC3339)

	_, err = writeDB.ExecContext(ctx, `
INSERT INTO genesis_provider_profiles (provider_id, display_handle, x_handle, updated_at_utc)
VALUES (?, ?, ?, ?)
ON CONFLICT(provider_id) DO UPDATE SET
    display_handle = excluded.display_handle,
    x_handle       = excluded.x_handle,
    updated_at_utc = excluded.updated_at_utc`,
		pid, dh, xh, updatedAt)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique constraint") {
			return ProviderProfile{}, fmt.Errorf("%w: %q is already claimed", ErrHandleTaken, dh)
		}
		return ProviderProfile{}, err
	}
	return ProviderProfile{
		ProviderID:    pid,
		DisplayHandle: dh,
		XHandle:       xh,
		UpdatedAtUTC:  updatedAt,
	}, nil
}

type profileUpdateRequest struct {
	DisplayHandle string `json:"display_handle"`
	XHandle       string `json:"x_handle"`
}

// NewProviderProfileHandler serves authenticated GET and PUT /v1/provider/profile
// using the same provider bearer / portal session authentication as /v1/provider/wallet.
// PUT replaces both display_handle and x_handle; empty strings clear the respective field.
func NewProviderProfileHandler(readDB, writeDB *sql.DB, authStore any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			writeProfileJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		raw := auth.ExtractBearerToken(r.Header.Get("Authorization"))
		if raw == "" || isNilInterface(authStore) {
			writeProfileJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		providerID, ok, err := auth.ValidateProviderAPIRead(r.Context(), authStore, raw)
		if err != nil || !ok || strings.TrimSpace(providerID) == "" {
			writeProfileJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		providerID = strings.TrimSpace(providerID)

		if r.Method == http.MethodGet {
			if readDB == nil {
				writeProfileJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
				return
			}
			prof, err := LoadProfile(r.Context(), readDB, providerID)
			if err != nil {
				writeProfileJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal_error"})
				return
			}
			writeProfileJSON(w, http.StatusOK, prof)
			return
		}

		if writeDB == nil {
			writeProfileJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
			return
		}
		var body profileUpdateRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
		if err := dec.Decode(&body); err != nil {
			writeProfileJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeProfileJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
		prof, err := UpsertProfile(r.Context(), writeDB, providerID, body.DisplayHandle, body.XHandle, time.Now().UTC())
		if errors.Is(err, ErrInvalidProfile) {
			writeProfileJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_profile",
				"message": err.Error(),
			})
			return
		}
		if errors.Is(err, ErrHandleTaken) {
			writeProfileJSON(w, http.StatusConflict, map[string]any{
				"error":   "handle_taken",
				"message": err.Error(),
			})
			return
		}
		if err != nil {
			writeProfileJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal_error"})
			return
		}
		writeProfileJSON(w, http.StatusOK, prof)
	})
}

func writeProfileJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}
