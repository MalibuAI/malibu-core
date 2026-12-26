package sqlite

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func (s *Store) ensureOAuthPKCEColumns(ctx context.Context) error {
	for _, table := range []string{"oauth_states", "oauth_handoffs"} {
		if err := s.ensureColumnExists(ctx, table, "code_challenge", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureColumnExists(ctx context.Context, table, column, definition string) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info('"+table+"')")
	if err != nil {
		return err
	}
	hasCol := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == column {
			hasCol = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if hasCol {
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column+" "+definition); err != nil {
		return err
	}
	return tx.Commit()
}

func validPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			return false
		}
	}
	return true
}

func pkceS256Matches(challenge, verifier string) bool {
	if !validPKCEVerifier(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// StoreOAuthStatePKCE stores an OAuth state row (including optional S256 PKCE
// code_challenge) subject to the per-IP active-state cap atomically.
func (s *Store) StoreOAuthStatePKCE(ctx context.Context, state storage.OAuthState, maxPerIP int, now time.Time, codeChallenge string) error {
	if state.CreatedAt.IsZero() {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		state.CreatedAt = now.UTC()
	}
	if state.ExpiresAt.IsZero() {
		state.ExpiresAt = state.CreatedAt.Add(10 * time.Minute)
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if maxPerIP > 0 && state.ClientIP != "" {
		var count int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM oauth_states
			WHERE client_ip = ? AND consumed_at = '' AND expires_at > ?`,
			state.ClientIP, encodeTime(now.UTC())).Scan(&count); err != nil {
			return err
		}
		if count >= maxPerIP {
			return storage.ErrOAuthStateCap
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO oauth_states(state_hash, session_id, redirect_uri, return_to, client_ip, created_at, expires_at, action, code_challenge)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		state.StateHash, state.SessionID, state.RedirectURI, state.ReturnTo,
		state.ClientIP, encodeTime(state.CreatedAt), encodeTime(state.ExpiresAt), state.Action, codeChallenge); err != nil {
		return err
	}
	return tx.Commit()
}

// ConsumeOAuthStatePKCE atomically consumes an OAuth state row and returns its
// bound redirect_uri, action, return_to, and optional S256 code_challenge.
func (s *Store) ConsumeOAuthStatePKCE(ctx context.Context, stateHash []byte, sessionID string, now time.Time) (string, string, string, string, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return "", "", "", "", err
	}
	defer tx.Rollback()
	var redirectURI, returnTo, expiresAt, consumedAt, action, codeChallenge string
	if err := tx.QueryRowContext(ctx, `
		SELECT redirect_uri, return_to, expires_at, consumed_at, action, code_challenge
		FROM oauth_states
		WHERE state_hash = ? AND session_id = ?`,
		stateHash, sessionID).Scan(&redirectURI, &returnTo, &expiresAt, &consumedAt, &action, &codeChallenge); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", "", storage.ErrNotFound
		}
		return "", "", "", "", err
	}
	if consumedAt != "" || !now.Before(decodeTime(expiresAt)) {
		return "", "", "", "", storage.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_states SET consumed_at = ? WHERE state_hash = ?`, encodeTime(now.UTC()), stateHash); err != nil {
		return "", "", "", "", err
	}
	return redirectURI, action, returnTo, codeChallenge, tx.Commit()
}

// StoreOAuthHandoffPKCE stores a one-time OAuth handoff row bound to an
// optional S256 PKCE code_challenge.
func (s *Store) StoreOAuthHandoffPKCE(ctx context.Context, handoff storage.OAuthHandoff, codeChallenge string) error {
	if handoff.CreatedAt.IsZero() {
		handoff.CreatedAt = time.Now().UTC()
	}
	consumedAt := ""
	if !handoff.ConsumedAt.IsZero() {
		consumedAt = encodeTime(handoff.ConsumedAt)
	}
	isNew := 0
	if handoff.IsNewAccount {
		isNew = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_handoffs(token_hash, account_id, action, is_new_account, code_challenge, created_at, expires_at, consumed_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		handoff.TokenHash, handoff.AccountID, handoff.Action, isNew, codeChallenge, encodeTime(handoff.CreatedAt), encodeTime(handoff.ExpiresAt), consumedAt)
	return err
}

// ConsumeOAuthHandoffPKCE verifies the optional PKCE S256 code_verifier before
// minting the API key or marking the handoff consumed. A missing or wrong
// verifier leaves the handoff unconsumed and creates no key.
func (s *Store) ConsumeOAuthHandoffPKCE(ctx context.Context, tokenHash []byte, key storage.APIKey, now time.Time, codeVerifier string) (storage.OAuthHandoff, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.OAuthHandoff{}, err
	}
	defer tx.Rollback()
	var handoff storage.OAuthHandoff
	var isNew int
	var codeChallenge, expiresAt, consumedAt string
	if err := tx.QueryRowContext(ctx, `
		SELECT h.account_id, h.action, h.is_new_account, h.code_challenge, h.expires_at, h.consumed_at
		FROM oauth_handoffs h JOIN accounts a ON a.account_id = h.account_id
		WHERE h.token_hash = ? AND a.status = 'active'`,
		tokenHash).Scan(&handoff.AccountID, &handoff.Action, &isNew, &codeChallenge, &expiresAt, &consumedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.OAuthHandoff{}, storage.ErrNotFound
		}
		return storage.OAuthHandoff{}, err
	}
	handoff.IsNewAccount = isNew != 0
	if consumedAt != "" || !now.Before(decodeTime(expiresAt)) {
		return storage.OAuthHandoff{}, storage.ErrNotFound
	}
	if codeChallenge != "" && !pkceS256Matches(codeChallenge, codeVerifier) {
		return storage.OAuthHandoff{}, storage.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at)
		VALUES(?, ?, ?, ?, 'active', ?)`,
		key.KeyID, handoff.AccountID, key.KeyHash, key.KeyHashPrefix, encodeTime(now.UTC())); err != nil {
		return storage.OAuthHandoff{}, err
	}
	if err := insertNewKeyAllowedModels(ctx, tx, key.KeyID, now.UTC()); err != nil {
		return storage.OAuthHandoff{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_handoffs SET consumed_at = ? WHERE token_hash = ?`, encodeTime(now.UTC()), tokenHash); err != nil {
		return storage.OAuthHandoff{}, err
	}
	return handoff, tx.Commit()
}
