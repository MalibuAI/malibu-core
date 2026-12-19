package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
)

// Replication (#188 item 2, phase 3). Off unless MACPROVIDER_GATEWAY_REPLICATION_ROLE
// is set:
//
//   - primary: serves normally and, on a separate mutual-TLS peer listener,
//     serves page-diff passes of gateway.db (and the seller DB) to a standby.
//   - standby: never opens the store, never runs a background loop and never
//     listens for buyers. It keeps a verified copy of each database in step
//     with the primary, one pass every interval. Promotion is a later phase.
const (
	envReplicationRole     = "MACPROVIDER_GATEWAY_REPLICATION_ROLE"
	envPeerListen          = "MACPROVIDER_GATEWAY_PEER_LISTEN"
	envPeerURL             = "MACPROVIDER_GATEWAY_PEER_URL"
	envPeerKeySeed         = "MACPROVIDER_GATEWAY_PEER_KEY_SEED"
	envReplicationInterval = "MACPROVIDER_GATEWAY_REPLICATION_INTERVAL_SECONDS"

	roleOff     = ""
	rolePrimary = "primary"
	roleStandby = "standby"

	defaultReplicationInterval = 30 * time.Second
	minReplicationInterval     = 5 * time.Second
	maxReplicationInterval     = time.Hour
	// replicaPassTimeout bounds one pass (a first seed of a large database
	// included); a pass that runs out rolls back and the next one resumes.
	replicaPassTimeout = 30 * time.Minute
)

type replicationOptions struct {
	Role       string
	PeerListen string
	PeerURL    string
	Seed       []byte
	Interval   time.Duration
}

func resolveReplicationOptions(getenv func(string) string) (replicationOptions, error) {
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	o := replicationOptions{Role: get(envReplicationRole), Interval: defaultReplicationInterval}
	switch o.Role {
	case roleOff:
		for _, k := range []string{envPeerListen, envPeerURL, envPeerKeySeed, envReplicationInterval} {
			if get(k) != "" {
				return replicationOptions{}, fmt.Errorf("%s is set but %s is not", k, envReplicationRole)
			}
		}
		return o, nil
	case rolePrimary, roleStandby:
	default:
		return replicationOptions{}, fmt.Errorf("%s %q: must be primary or standby", envReplicationRole, o.Role)
	}
	seedHex := get(envPeerKeySeed)
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != replica.SeedBytes {
		return replicationOptions{}, fmt.Errorf("%s must be %d hex characters", envPeerKeySeed, 2*replica.SeedBytes)
	}
	o.Seed = seed
	if raw := get(envReplicationInterval); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < int(minReplicationInterval/time.Second) || secs > int(maxReplicationInterval/time.Second) {
			return replicationOptions{}, fmt.Errorf("%s %q: must be %d-%d seconds", envReplicationInterval, raw,
				int(minReplicationInterval/time.Second), int(maxReplicationInterval/time.Second))
		}
		o.Interval = time.Duration(secs) * time.Second
	}
	if o.Role == rolePrimary {
		if get(envPeerURL) != "" {
			return replicationOptions{}, fmt.Errorf("%s is for a standby only", envPeerURL)
		}
		o.PeerListen = get(envPeerListen)
		host, port, err := net.SplitHostPort(o.PeerListen)
		if err != nil || net.ParseIP(host) == nil {
			return replicationOptions{}, fmt.Errorf("%s %q: must be IP:port", envPeerListen, o.PeerListen)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return replicationOptions{}, fmt.Errorf("%s %q: port must be 1-65535", envPeerListen, o.PeerListen)
		}
		return o, nil
	}
	if get(envPeerListen) != "" {
		return replicationOptions{}, fmt.Errorf("%s is for a primary only", envPeerListen)
	}
	o.PeerURL = strings.TrimRight(get(envPeerURL), "/")
	u, err := url.Parse(o.PeerURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return replicationOptions{}, fmt.Errorf("%s %q: must be https://host[:port]", envPeerURL, o.PeerURL)
	}
	return o, nil
}

// replicaDatabases names the databases a primary serves and a standby keeps.
func replicaDatabases(cfg *config.Config) (map[string]string, error) {
	if cfg.Storage.Driver != "sqlite" || cfg.Storage.DBPath == "" {
		return nil, errors.New("replication needs storage.driver sqlite with storage.db_path")
	}
	dbs := map[string]string{"gateway": cfg.Storage.DBPath}
	if cfg.SellerMarketplace.Enabled {
		if cfg.SellerMarketplace.DBPath == "" || cfg.SellerMarketplace.DBPath == cfg.Storage.DBPath {
			return nil, errors.New("replication needs a separate seller_marketplace.db_path")
		}
		dbs["seller"] = cfg.SellerMarketplace.DBPath
	}
	return dbs, nil
}

// startPeerServer starts the primary's peer listener. The caller closes it.
func startPeerServer(o replicationOptions, dbs map[string]string) (*http.Server, error) {
	id, err := replica.NewPeerIdentity(o.Seed)
	if err != nil {
		return nil, err
	}
	sources := make(map[string]*replica.Source, len(dbs))
	for name, path := range dbs {
		sources[name] = replica.NewSource(path)
	}
	ln, err := net.Listen("tcp", o.PeerListen)
	if err != nil {
		return nil, fmt.Errorf("peer listener %s: %w", o.PeerListen, err)
	}
	srv := &http.Server{
		Handler:           replica.Handler(sources),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	go func() {
		if err := srv.Serve(tls.NewListener(ln, id.ServerTLS())); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("peer listener stopped", "error", err)
		}
	}()
	slog.Info("replication primary: peer listener up", "address", o.PeerListen, "peer_key", id.Fingerprint(), "databases", len(dbs))
	return srv, nil
}

// runStandby keeps every database's copy in step with the primary until ctx
// ends. It returns a process exit code. A copy that needs an operator (a
// database that is not a replica, a page size change) stops the standby.
func runStandby(ctx context.Context, o replicationOptions, dbs map[string]string) int {
	id, err := replica.NewPeerIdentity(o.Seed)
	if err != nil {
		slog.Error("replication standby: peer key", "error", err)
		return 1
	}
	client := id.Client(replicaPassTimeout)
	followers := make([]*replica.Follower, 0, len(dbs))
	for _, name := range []string{"gateway", "seller"} {
		if path, ok := dbs[name]; ok {
			followers = append(followers, &replica.Follower{Path: path, Name: name, BaseURL: o.PeerURL, Client: client})
		}
	}
	slog.Info("replication standby: following", "peer", o.PeerURL, "peer_key", id.Fingerprint(), "interval", o.Interval.String(), "databases", len(followers))
	lastVerified := make(map[string]time.Time, len(followers))
	for {
		for _, f := range followers {
			passCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
			st, err := f.SyncOnce(passCtx)
			cancel()
			if ctx.Err() != nil {
				return 0
			}
			if errors.Is(err, replica.ErrNotReplica) || errors.Is(err, replica.ErrPageSize) {
				slog.Error("replication standby: copy needs an operator", "db", f.Name, "path", f.Path, "error", err)
				return 1
			}
			if err != nil {
				lag := "never"
				if t, ok := lastVerified[f.Name]; ok {
					lag = time.Since(t).Round(time.Second).String()
				}
				slog.Warn("replication pass failed", "db", f.Name, "error", err, "since_last_verified", lag)
				continue
			}
			lastVerified[f.Name] = time.Now()
			slog.Info("replication pass", "db", f.Name, "pages", st.PageCount, "pages_written", st.PagesWritten,
				"truncated", st.Truncated, "verified", st.Verified, "duration_ms", st.Duration.Milliseconds())
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(o.Interval):
		}
	}
}
