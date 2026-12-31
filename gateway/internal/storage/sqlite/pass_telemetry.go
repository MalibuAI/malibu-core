package sqlite

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const passClientTelemetryDDL = `
CREATE TABLE IF NOT EXISTS pass_client_telemetry (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	account_id TEXT NOT NULL,
	ts_ms INTEGER NOT NULL,
	subnet_hash TEXT NOT NULL,
	asn TEXT NOT NULL DEFAULT '',
	ua_family TEXT NOT NULL DEFAULT '',
	has_tool_loop INTEGER NOT NULL DEFAULT 0 CHECK(has_tool_loop IN (0,1)),
	cache_ratio_bps INTEGER NOT NULL DEFAULT 0 CHECK(cache_ratio_bps BETWEEN 0 AND 10000),
	prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(prompt_tokens >= 0),
	session_missing INTEGER NOT NULL DEFAULT 0 CHECK(session_missing IN (0,1))
);
CREATE INDEX IF NOT EXISTS idx_pass_client_telemetry_acct_ts ON pass_client_telemetry(account_id,ts_ms);
CREATE INDEX IF NOT EXISTS idx_pass_client_telemetry_subnet_ts ON pass_client_telemetry(subnet_hash,ts_ms,account_id);
CREATE INDEX IF NOT EXISTS idx_pass_client_telemetry_ts ON pass_client_telemetry(ts_ms,account_id);
`

const (
	passTelemetryPruneBatch   = 1000
	passTelemetryPruneBatches = 100
	passTelemetryPrunePause   = 10 * time.Millisecond
	passTelemetryMaxAccounts  = 500
	passTelemetryMaxRowsAcct  = 200
	passTelemetryMaxPeers     = 10
)

func (s *Store) ensurePassClientTelemetryTable(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, passClientTelemetryDDL)
	return err
}

func truncStr(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// RecordPassClientTelemetry inserts one bounded hashed telemetry row (never raw IP).
// SubnetHash may be empty (e.g. trusted regional ingress whose shared proxy IP is excluded).
func (s *Store) RecordPassClientTelemetry(ctx context.Context, row storage.PassClientTelemetryRow) error {
	acct, subnet := strings.TrimSpace(row.AccountID), strings.TrimSpace(row.SubnetHash)
	if acct == "" || row.TimestampMs <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pass_client_telemetry (account_id,ts_ms,subnet_hash,asn,ua_family,has_tool_loop,cache_ratio_bps,prompt_tokens,session_missing) VALUES (?,?,?,?,?,?,?,?,?)`,
		acct, row.TimestampMs, subnet, truncStr(row.ASN, 16), truncStr(row.UAFamily, 32), boolInt(row.HasToolLoop), min(max(row.CacheRatioBps, 0), 10000), max(row.PromptTokens, 0), boolInt(row.SessionMissing))
	return err
}

// PrunePassClientTelemetry deletes at most batchSize rows older than cutoffMs via idx_pass_client_telemetry_ts.
func (s *Store) PrunePassClientTelemetry(ctx context.Context, cutoffMs int64, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = passTelemetryPruneBatch
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM pass_client_telemetry WHERE id IN (SELECT id FROM pass_client_telemetry WHERE ts_ms < ? ORDER BY ts_ms ASC LIMIT ?)`, cutoffMs, min(batchSize, 1000))
	if err != nil {
		return 0, fmt.Errorf("pass_client_telemetry prune: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *Store) PrunePassClientTelemetryRetention(ctx context.Context, hours int, now time.Time) (int64, error) {
	cut := now.UTC().Add(-time.Duration(config.ClampPassTelemetryRetentionHours(hours)) * time.Hour).UnixMilli()
	var total int64
	for i := 0; i < passTelemetryPruneBatches && ctx.Err() == nil; i++ {
		began := time.Now()
		n, err := s.PrunePassClientTelemetry(ctx, cut, passTelemetryPruneBatch)
		rows := n
		if err != nil {
			rows = -1 // unknown: the batch failed
		}
		ObserveSlowStep("prune_pass_client_telemetry", time.Since(began), rows)
		total += n
		if err != nil || n < passTelemetryPruneBatch {
			return total, err
		}
		if i == passTelemetryPruneBatches-1 {
			slog.Warn("pass telemetry retention prune hit batch cap", "batches", passTelemetryPruneBatches, "batch_size", passTelemetryPruneBatch, "deleted", total)
			return total, nil
		}
		t := time.NewTimer(passTelemetryPrunePause)
		select {
		case <-ctx.Done():
			t.Stop()
			slog.Warn("pass telemetry retention prune stopped before completion", "error", ctx.Err(), "deleted", total)
			return total, ctx.Err()
		case <-t.C:
		}
	}
	if ctx.Err() != nil {
		slog.Warn("pass telemetry retention prune stopped before completion", "error", ctx.Err(), "deleted", total)
	}
	return total, ctx.Err()
}

func (s *Store) QueryPassTelemetryWindow(ctx context.Context, sinceMs, untilMs int64, maxAccounts int) ([]storage.PassAccountTelemetrySignals, error) {
	if untilMs < sinceMs {
		return nil, nil
	}
	if maxAccounts <= 0 || maxAccounts > passTelemetryMaxAccounts {
		maxAccounts = passTelemetryMaxAccounts
	}
	rows, err := s.db.QueryContext(ctx, `SELECT account_id FROM pass_client_telemetry WHERE ts_ms>=? AND ts_ms<=? GROUP BY account_id ORDER BY MAX(ts_ms) DESC LIMIT ?`, sinceMs, untilMs, maxAccounts)
	if err != nil {
		return nil, err
	}
	var accts []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			_ = rows.Close()
			return nil, err
		}
		accts = append(accts, a)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	out := make([]storage.PassAccountTelemetrySignals, 0, len(accts))
	for _, a := range accts {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		sig, err := s.queryPassAccountSignals(ctx, a, sinceMs, untilMs)
		if err != nil {
			return out, err
		}
		if sig.RequestCount > 0 {
			out = append(out, sig)
		}
	}
	return out, nil
}

type passObs struct {
	hasTool   int
	promptTok int64
}

func (s *Store) queryPassAccountSignals(ctx context.Context, acct string, sinceMs, untilMs int64) (storage.PassAccountTelemetrySignals, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT subnet_hash,asn,ua_family,has_tool_loop,cache_ratio_bps,prompt_tokens,session_missing FROM pass_client_telemetry WHERE account_id=? AND ts_ms>=? AND ts_ms<=? ORDER BY ts_ms DESC LIMIT ?`, acct, sinceMs, untilMs, passTelemetryMaxRowsAcct)
	if err != nil {
		return storage.PassAccountTelemetrySignals{}, err
	}
	sig := storage.PassAccountTelemetrySignals{AccountID: acct}
	subnetCnt, asns, uas, obs := map[string]int{}, map[string]struct{}{}, map[string]struct{}{}, make([]passObs, 0, 16)
	var newestSub string
	var cacheSum int64
	for rows.Next() {
		var sh, asn, ua string
		var ht, cb, sm int
		var pt int64
		if err := rows.Scan(&sh, &asn, &ua, &ht, &cb, &pt, &sm); err != nil {
			_ = rows.Close()
			return sig, err
		}
		sig.RequestCount++
		if sh != "" {
			subnetCnt[sh]++
			if newestSub == "" {
				newestSub = sh
			}
		}
		if asn != "" {
			asns[asn] = struct{}{}
		}
		if ua != "" {
			uas[ua] = struct{}{}
		}
		sig.ToolLoopCount += ht
		sig.SessionMissingCount += sm
		cacheSum += int64(cb)
		obs = append(obs, passObs{ht, pt})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || sig.RequestCount == 0 {
		return sig, err
	}
	var pairs, mono int
	for i := len(obs) - 2; i >= 0; i-- {
		if obs[i+1].hasTool != 0 && obs[i].hasTool != 0 {
			pairs++
			if obs[i].promptTok > obs[i+1].promptTok {
				mono++
			}
		}
	}
	sig.DistinctSubnets, sig.DistinctASNs, sig.DistinctUAFamilies = len(subnetCnt), len(asns), len(uas)
	sig.AvgCacheRatioBps = int(cacheSum / int64(sig.RequestCount))
	if pairs > 0 {
		sig.MonotonicGrowthRatio = float64(mono) / float64(pairs)
	}
	peerSub, best := newestSub, 1
	for sh, cnt := range subnetCnt {
		if cnt > best {
			peerSub, best = sh, cnt
		}
	}
	if peerSub != "" {
		pr, err := s.db.QueryContext(ctx, `SELECT DISTINCT account_id FROM pass_client_telemetry WHERE subnet_hash=? AND ts_ms>=? AND ts_ms<=? AND account_id<>? LIMIT ?`, peerSub, sinceMs, untilMs, acct, passTelemetryMaxPeers)
		if err != nil {
			return sig, err
		}
		defer func() { _ = pr.Close() }()
		for pr.Next() {
			sig.SharedSubnetPeers++
		}
		return sig, pr.Err()
	}
	return sig, nil
}
