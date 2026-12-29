package sqlite

import (
	"context"
	"fmt"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// LookupAccountsByEmail returns accounts with an exact case-insensitive match
// on any linked account_identities.email in a single snapshot query backed by
// idx_account_identities_lower_email. Active and verified accounts sort first.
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
		WITH matched AS (
			SELECT a.account_id, a.status, a.created_at,
			       MIN(CASE WHEN i.provider = 'instant_email' THEN 1 ELSE 0 END) AS is_unverified
			  FROM account_identities i
			  JOIN accounts a ON a.account_id = i.account_id
			 WHERE i.email <> '' AND lower(i.email) = lower(?1)
			 GROUP BY a.account_id, a.status, a.created_at
			 ORDER BY CASE WHEN a.status = 'active' THEN 0 ELSE 1 END,
			          is_unverified ASC,
			          a.created_at DESC,
			          a.account_id ASC
			 LIMIT ?2
		)
		SELECT m.account_id, m.status, m.created_at, m.is_unverified, i.provider
		  FROM matched m
		  JOIN account_identities i
		    ON i.account_id = m.account_id
		   AND i.email <> ''
		   AND lower(i.email) = lower(?1)
		 ORDER BY CASE WHEN m.status = 'active' THEN 0 ELSE 1 END,
		          m.is_unverified ASC,
		          m.created_at DESC,
		          m.account_id ASC,
		          i.provider ASC`, needle, limit)
	if err != nil {
		return nil, fmt.Errorf("lookup accounts by email: %w", err)
	}
	defer func() { _ = rows.Close() }()

	matches := make([]storage.SupportEmailMatch, 0)
	var lastIdx = -1
	var lastProvider string
	for rows.Next() {
		var accountID, status, createdAt, provider string
		var isUnverified int
		if err := rows.Scan(&accountID, &status, &createdAt, &isUnverified, &provider); err != nil {
			return nil, fmt.Errorf("lookup accounts by email scan: %w", err)
		}
		if lastIdx < 0 || matches[lastIdx].AccountID != accountID {
			matches = append(matches, storage.SupportEmailMatch{
				AccountID:  accountID,
				Status:     status,
				CreatedAt:  createdAt,
				Providers:  []string{provider},
				Unverified: isUnverified == 1,
			})
			lastIdx = len(matches) - 1
			lastProvider = provider
			continue
		}
		if provider != lastProvider {
			matches[lastIdx].Providers = append(matches[lastIdx].Providers, provider)
			lastProvider = provider
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lookup accounts by email rows: %w", err)
	}
	return matches, nil
}
