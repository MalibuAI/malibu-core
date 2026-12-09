package genesis

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

const genesisSnapshotsTableSchema = `
CREATE TABLE IF NOT EXISTS genesis_leaderboard_snapshots (
    bucket_utc     TEXT    NOT NULL,
    provider_id    TEXT    NOT NULL,
    rank           INTEGER NOT NULL,
    genesis_points REAL    NOT NULL,
    weekly_points  REAL    NOT NULL,
    PRIMARY KEY (bucket_utc, provider_id)
);
`

const (
	snapshotRetention = 14 * 24 * time.Hour
	rank24hMinAge     = 18 * time.Hour
	rank24hMaxAge     = 36 * time.Hour
	rank24hTargetAge  = 24 * time.Hour
)

// SnapshotEntry records one provider's rank and points in a periodic hourly snapshot.
type SnapshotEntry struct {
	ProviderID    string
	Rank          int
	GenesisPoints float64
	WeeklyPoints  float64
}

// InitSnapshotsTable creates the genesis_leaderboard_snapshots table on the coordinator writer DB.
func InitSnapshotsTable(ctx context.Context, writeDB *sql.DB) error {
	if writeDB == nil {
		return nil
	}
	if _, err := writeDB.ExecContext(ctx, genesisSnapshotsTableSchema); err != nil {
		return fmt.Errorf("genesis init snapshots table: %w", err)
	}
	return nil
}

// RecordHourlySnapshot writes at most one snapshot per UTC hour bucket (YYYY-MM-DDTHH:00:00Z)
// and prunes snapshot rows older than 14 days.
func RecordHourlySnapshot(ctx context.Context, writeDB *sql.DB, now time.Time, ranked []SnapshotEntry) error {
	if writeDB == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	hourBucket := now.Truncate(time.Hour)
	bucketStr := hourBucket.Format(time.RFC3339)
	cutoffStr := hourBucket.Add(-snapshotRetention).Format(time.RFC3339)

	return sqliteutil.Transact(ctx, writeDB, func(ctx context.Context, conn *sql.Conn) error {
		if len(ranked) > 0 {
			var exists int
			err := conn.QueryRowContext(ctx, `SELECT 1 FROM genesis_leaderboard_snapshots WHERE bucket_utc = ? LIMIT 1`, bucketStr).Scan(&exists)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			for _, entry := range ranked {
				pid := strings.TrimSpace(entry.ProviderID)
				if pid == "" || entry.Rank <= 0 {
					continue
				}
				if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO genesis_leaderboard_snapshots (bucket_utc, provider_id, rank, genesis_points, weekly_points)
VALUES (?, ?, ?, ?, ?)`,
					bucketStr, pid, entry.Rank, entry.GenesisPoints, entry.WeeklyPoints); err != nil {
					return err
				}
			}
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM genesis_leaderboard_snapshots WHERE bucket_utc < ?`, cutoffStr); err != nil {
			return err
		}
		return nil
	})
}

// LoadRank24hAgo returns the provider_id -> rank map from the hourly snapshot
// closest to 24h ago within the [18h, 36h] window.
func LoadRank24hAgo(ctx context.Context, readDB *sql.DB, now time.Time) (map[string]int, error) {
	out := make(map[string]int)
	if readDB == nil {
		return out, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	target := now.Add(-rank24hTargetAge)
	minBucket := now.Add(-rank24hMaxAge).Format(time.RFC3339)
	maxBucket := now.Add(-rank24hMinAge).Format(time.RFC3339)

	bucketRows, err := readDB.QueryContext(ctx, `
SELECT DISTINCT bucket_utc
  FROM genesis_leaderboard_snapshots
 WHERE bucket_utc >= ? AND bucket_utc <= ?`, minBucket, maxBucket)
	if err != nil {
		return nil, err
	}

	var bestBucket string
	var bestDiff time.Duration
	var bestTime time.Time
	found := false
	for bucketRows.Next() {
		var b string
		if err := bucketRows.Scan(&b); err != nil {
			bucketRows.Close()
			return nil, err
		}
		bt, ok := parseFlexTime(b)
		if !ok {
			continue
		}
		diff := bt.Sub(target)
		if diff < 0 {
			diff = -diff
		}
		if !found || diff < bestDiff || (diff == bestDiff && bt.After(bestTime)) {
			bestBucket = b
			bestDiff = diff
			bestTime = bt
			found = true
		}
	}
	if err := bucketRows.Err(); err != nil {
		bucketRows.Close()
		return nil, err
	}
	bucketRows.Close()

	if !found {
		return out, nil
	}

	rows, err := readDB.QueryContext(ctx, `
SELECT provider_id, rank
  FROM genesis_leaderboard_snapshots
 WHERE bucket_utc = ?`, bestBucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		var rank int
		if err := rows.Scan(&pid, &rank); err != nil {
			return nil, err
		}
		pid = strings.TrimSpace(pid)
		if pid != "" && rank > 0 {
			out[pid] = rank
		}
	}
	return out, rows.Err()
}
