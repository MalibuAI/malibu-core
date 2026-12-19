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
	"os"
	"path/filepath"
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
	envReplicationRole = "MACPROVIDER_GATEWAY_REPLICATION_ROLE"
	envPeerListen      = "MACPROVIDER_GATEWAY_PEER_LISTEN"
	envPeerURL         = "MACPROVIDER_GATEWAY_PEER_URL"
	envPeerKeySeed     = "MACPROVIDER_GATEWAY_PEER_KEY_SEED"
	// envPeerKeySeedPrevious is accepted from the peer too while a seed is
	// rotated: set the new seed and this to the old one on each gateway,
	// restart both, then drop this.
	envPeerKeySeedPrevious = "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS"
	envReplicationInterval = "MACPROVIDER_GATEWAY_REPLICATION_INTERVAL_SECONDS"

	roleOff     = ""
	rolePrimary = "primary"
	roleStandby = "standby"

	defaultReplicationInterval = 30 * time.Second
	minReplicationInterval     = 5 * time.Second
	maxReplicationInterval     = time.Hour
	// replicaPassTimeout bounds one pass (a first seed of a large database
	// included). A pass is one write transaction: one that runs out rolls
	// back entirely, and the next pass starts over. A first seed must
	// therefore fit in this time.
	replicaPassTimeout = 30 * time.Minute
)

type replicationOptions struct {
	Role       string
	PeerListen string
	PeerURL    string
	Seed       []byte
	PrevSeed   []byte
	Interval   time.Duration
}

func resolveReplicationOptions(getenv func(string) string) (replicationOptions, error) {
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	o := replicationOptions{Role: get(envReplicationRole), Interval: defaultReplicationInterval}
	switch o.Role {
	case roleOff:
		for _, k := range []string{envPeerListen, envPeerURL, envPeerKeySeed, envPeerKeySeedPrevious, envReplicationInterval} {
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
	if prevHex := get(envPeerKeySeedPrevious); prevHex != "" {
		prev, err := hex.DecodeString(prevHex)
		if err != nil || len(prev) != replica.SeedBytes {
			return replicationOptions{}, fmt.Errorf("%s must be %d hex characters", envPeerKeySeedPrevious, 2*replica.SeedBytes)
		}
		o.PrevSeed = prev
	}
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

// peerIdentity is this gateway's peer identity, also accepting the previous
// seed's key while a seed is rotated.
func (o replicationOptions) peerIdentity() (*replica.PeerIdentity, error) {
	id, err := replica.NewPeerIdentity(o.Seed)
	if err != nil {
		return nil, err
	}
	if o.PrevSeed != nil {
		if err := id.AcceptAlso(o.PrevSeed); err != nil {
			return nil, fmt.Errorf("%s: %w", envPeerKeySeedPrevious, err)
		}
	}
	return id, nil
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
	for name, p := range dbs {
		// The path goes into a SQLite URI as is.
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "?#%") {
			return nil, fmt.Errorf("replication needs an absolute %s database path without ?, # or %%", name)
		}
	}
	return dbs, nil
}

// localDatabases lists the databases a gateway opens for the given config.
func localDatabases(cfg *config.Config) []string {
	out := []string{}
	if cfg.Storage.DBPath != "" {
		out = append(out, cfg.Storage.DBPath)
	}
	if cfg.SellerMarketplace.Enabled && cfg.SellerMarketplace.DBPath != "" {
		out = append(out, cfg.SellerMarketplace.DBPath)
	}
	return out
}

// refuseStandbyCopies stops a gateway that is not a standby from opening a
// database that is a standby copy: opening it would migrate it and take
// writes that a later standby pass would overwrite. Promoting a copy (a
// later phase) clears its marker first.
func refuseStandbyCopies(paths []string) error {
	for _, p := range paths {
		for _, suffix := range []string{replica.MarkerSuffix, replica.UnverifiedSuffix} {
			if _, err := os.Stat(p + suffix); err == nil {
				return fmt.Errorf("%s is a standby copy (%s exists); only a standby may open it until it is promoted", p, p+suffix)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// validateReplicationRole checks a role against the other runtime options.
func validateReplicationRole(o replicationOptions, instanceName string) error {
	if o.Role != roleOff && instanceName != "" {
		// Blue/green colors overlap on one host; one peer listener and one
		// generation per database cannot be shared between them.
		return errors.New("a replication primary or standby cannot be a blue/green instance")
	}
	return nil
}

// peerServer is the primary's peer listener and its sources.
type peerServer struct {
	srv     *http.Server
	sources map[string]*replica.Source
}

// Close stops the listener, gives running passes a few seconds, then
// releases the sources' read connections (before the store closes, so the
// store's close is the last connection and checkpoints the WAL).
func (p *peerServer) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.srv.Shutdown(ctx)
	if err != nil {
		_ = p.srv.Close()
	}
	for _, s := range p.sources {
		_ = s.Close()
	}
	return err
}

// startSource starts a new generation of a primary database and returns its
// source. The primary calls it right after the database is open, before any
// background loop writes to it, so its one header write does not wait on
// them.
func startSource(name, path string) (*replica.Source, error) {
	sid, renewed, err := replica.StartGeneration(context.Background(), path)
	if err != nil {
		return nil, fmt.Errorf("%s database identity: %w", name, err)
	}
	if renewed {
		// A standby that followed an earlier identity refuses this one.
		slog.Warn("replication primary: new database identity (identity file missing or not matching the database)", "db", name, "identity", sid.String())
	}
	slog.Info("replication primary: serving", "db", name, "identity", sid.String())
	return replica.NewSource(path, sid), nil
}

// startPeerServer starts the primary's peer listener. The caller closes it;
// closing it also closes the sources.
func startPeerServer(o replicationOptions, sources map[string]*replica.Source) (*peerServer, error) {
	id, err := o.peerIdentity()
	if err != nil {
		return nil, err
	}
	// Authenticated work is bounded by the sources (one pass per database
	// at a time); unauthenticated connections get the handshake timeout.
	ln, err := net.Listen("tcp", o.PeerListen)
	if err != nil {
		return nil, fmt.Errorf("peer listener %s: %w", o.PeerListen, err)
	}
	srv := &http.Server{
		Handler:           replica.Handler(sources),
		ReadHeaderTimeout: 5 * time.Second, // also bounds the TLS handshake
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
	if host, _, _ := net.SplitHostPort(o.PeerListen); net.ParseIP(host).IsUnspecified() {
		// Anyone who reaches this port and holds the seed can read the
		// databases: the deployment must keep it off public networks.
		slog.Warn("replication primary: peer listener binds every interface; publish its port to the standby only", "address", o.PeerListen)
	}
	slog.Info("replication primary: peer listener up", "address", o.PeerListen, "peer_key", id.Fingerprint(), "databases", len(sources))
	return &peerServer{srv: srv, sources: sources}, nil
}

// runStandby keeps every database's copy in step with the primary until ctx
// ends. It returns a process exit code. A copy that needs an operator (a
// database that is not a replica, a page size change) stops the standby.
func runStandby(ctx context.Context, o replicationOptions, dbs map[string]string) int {
	id, err := o.peerIdentity()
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
	stopped := make(map[string]bool, len(followers))
	for {
		for _, f := range followers {
			if stopped[f.Name] {
				continue
			}
			passCtx, cancel := context.WithTimeout(ctx, replicaPassTimeout)
			st, err := f.SyncOnce(passCtx)
			cancel()
			if ctx.Err() != nil {
				return 0
			}
			if errors.Is(err, replica.ErrNotReplica) || errors.Is(err, replica.ErrPageSize) ||
				errors.Is(err, replica.ErrSourceChanged) || errors.Is(err, replica.ErrSourceStale) ||
				errors.Is(err, replica.ErrRefused) {
				// Only this copy stops; the others keep following. The
				// process ends once no copy is left to follow.
				slog.Error("replication standby: copy needs an operator; no longer following it", "db", f.Name, "path", f.Path, "error", err)
				stopped[f.Name] = true
				if len(stopped) == len(followers) {
					return 1
				}
				continue
			}
			if errors.Is(err, replica.ErrUnknownDatabase) {
				// The primary does not serve it (its seller market did not
				// start, or the configs differ); keep the other databases.
				slog.Error("replication: primary does not serve this database", "db", f.Name)
				continue
			}
			if errors.Is(err, replica.ErrCoolingDown) || errors.Is(err, replica.ErrSourceBusy) {
				slog.Info("replication pass deferred by the source", "db", f.Name, "reason", err)
				continue
			}
			// Anything else, including ErrBusy (another process holding this
			// copy's lock for a pass), is retried at the next interval.
			if err != nil {
				lag := "never"
				if t, ok := lastVerified[f.Name]; ok {
					lag = time.Since(t).Round(time.Second).String()
				}
				slog.Warn("replication pass failed", "db", f.Name, "error", err, "since_last_verified", lag)
				continue
			}
			prev := "never"
			if t, ok := lastVerified[f.Name]; ok {
				prev = time.Since(t).Round(time.Second).String()
			}
			lastVerified[f.Name] = time.Now()
			slog.Info("replication pass", "db", f.Name, "pages", st.PageCount, "pages_written", st.PagesWritten,
				"truncated", st.Truncated, "verified", st.Verified, "duration_ms", st.Duration.Milliseconds(),
				"previous_verified_ago", prev)
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(o.Interval):
		}
	}
}
