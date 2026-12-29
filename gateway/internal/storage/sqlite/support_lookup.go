package sqlite

import (
	"context"
	"fmt"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// LookupAccountsByEmail returns accounts with an exact case-insensitive match
// on any linked account_identities.email, ordered newest first.
func (s *Store) LookupAccountsByEmail(ctx context.Context, email string, limit int) ([]storage.SupportEmailMatch, error) {
	needle := strings.TrimSpace(email)
	if needle == "" {
		return []storage.SupportEmailMatch{}, nil
	}
	if limit <= 0 {
		limit = 10
	} else if limit > 20 {
		limit = 20
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT a.account_id, a.status, a.created_at
		  FROM accounts a
		 WHERE EXISTS (
		       SELECT 1 FROM account_identities i
		        WHERE i.account_id = a.account_id
		          AND i.email <> ''
		          AND lower(i.email) = lower(?1)
		 )
		 ORDER BY a.created_at DESC, a.account_id ASC
		 LIMIT ?2`, needle, limit)
	if err != nil {
		return nil, fmt.Errorf("lookup accounts by email: %w", err)
	}
	defer func() { _ = rows.Close() }()

	matches := make([]storage.SupportEmailMatch, 0)
	for rows.Next() {
		var m storage.SupportEmailMatch
		if err := rows.Scan(&m.AccountID, &m.Status, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("lookup accounts by email scan: %w", err)
		}
		m.Providers = []string{}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lookup accounts by email rows: %w", err)
	}

	for i := range matches {
		pRows, err := s.db.QueryContext(ctx, `
			SELECT DISTINCT provider
			  FROM account_identities
			 WHERE account_id = ?1
			   AND email <> ''
			   AND lower(email) = lower(?2)
			 ORDER BY provider ASC`, matches[i].AccountID, needle)
		if err != nil {
			return nil, fmt.Errorf("lookup accounts by email providers: %w", err)
		}
		for pRows.Next() {
			var p string
			if err := pRows.Scan(&p); err != nil {
				_ = pRows.Close()
				return nil, fmt.Errorf("lookup accounts by email provider scan: %w", err)
			}
			matches[i].Providers = append(matches[i].Providers, p)
		}
		if err := pRows.Err(); err != nil {
			_ = pRows.Close()
			return nil, fmt.Errorf("lookup accounts by email provider rows: %w", err)
		}
		_ = pRows.Close()
	}

	return matches, nil
}
