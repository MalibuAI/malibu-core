package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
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
//   - auto: the files next to the databases decide between the two at every
//     start (detectDiskRole), and a promotion turns the running standby into
//     the primary without a new deploy. See auto_role.go.
const (
	envReplicationRole = "MACPROVIDER_GATEWAY_REPLICATION_ROLE"
	envPeerListen      = "MACPROVIDER_GATEWAY_PEER_LISTEN"
	envPeerURL         = "MACPROVIDER_GATEWAY_PEER_URL"
	envPeerKeySeed     = "MACPROVIDER_GATEWAY_PEER_KEY_SEED"
	// envPeerKeySeedPrevious is accepted from the peer too while a seed is
	// rotated: set the new seed and this to the old one on each gateway,
	// restart both, then drop this.
	envPeerKeySeedPrevious     = "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS"
	envPeerKeySeedFile         = "MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE"
	envPeerKeySeedPreviousFile = "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS_FILE"
	envReplicationInterval     = "MACPROVIDER_GATEWAY_REPLICATION_INTERVAL_SECONDS"
	envStandbyListen           = "MACPROVIDER_GATEWAY_STANDBY_LISTEN"
	envCaddyDataDir            = "MACPROVIDER_GATEWAY_CADDY_DATA_DIR"
	envRequireExistingDB       = "MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB"
	// envRetireDatabases lists non-main databases explicitly retired during a
	// rolling config change. Retired database files/sidecars are preserved on
	// disk; in auto mode operators must remove stale files for a retired
	// database before re-enabling it, or have envRemoveRetired do that.
	envRetireDatabases = "MACPROVIDER_GATEWAY_REPLICATION_RETIRE_DATABASES"

	roleOff     = ""
	rolePrimary = "primary"
	roleStandby = "standby"
	roleAuto    = "auto"

	maxSeedFileBytes = 256

	defaultReplicationInterval = 30 * time.Second
	minReplicationInterval     = 5 * time.Second
	maxReplicationInterval     = time.Hour
	// primaryWALAutoCheckpointPages (~16 MiB at 4 KiB pages) makes the WAL
	// restart less often, so the source's page tracking has more time to read a
	// generation before the next one overwrites it. The background checkpointer
	// acts from here on, on its own connection. Without it, and while it fails,
	// this is the write connection's automatic checkpoint.
	primaryWALAutoCheckpointPages = 4000
	// primaryWALHardLimitPages (~256 MiB) is the write connection's automatic
	// checkpoint while the background checkpointer works. The read snapshot of a
	// replication pass keeps later frames in the WAL until it closes; a limit
	// that a pass can reach would have the next commit copy them all.
	primaryWALHardLimitPages = 65536
	// replicaPassTimeout bounds one pass (a first seed of a large database
	// included). A pass is one write transaction: one that runs out rolls
	// back entirely, and the next pass starts over. A first seed must
	// therefore fit in this time.
	replicaPassTimeout = 30 * time.Minute
)

type replicationOptions struct {
	Role string
	// Auto: Role was configured as auto. main replaces Role with what the
	// databases on disk say.
	Auto            bool
	PeerListen      string
	PeerURL         string
	StandbyListen   string
	CaddyDataDir    string
	Seed            []byte
	PrevSeed        []byte
	Interval        time.Duration
	RetireDatabases []string
	// RemoveRetiredSeller: a start removes the files at RetiredSellerPath.
	// main sets the path; it is "" while the marketplace is on.
	RemoveRetiredSeller bool
	RetiredSellerPath   string
	// JournalReplication: envJournalReplication is on. A primary then serves
	// its settlement journal on the peer listener.
	JournalReplication bool
	// JournalAdoptedKeep: envJournalAdoptedKeep (0 in a literal: the
	// default).
	JournalAdoptedKeep int
}

var replicaDBNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func isValidReplicaDBName(name string) bool {
	return replicaDBNameRe.MatchString(name)
}

func parseRetireDatabases(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("%s %q: contains an empty database name", envRetireDatabases, raw)
		}
		if !isValidReplicaDBName(name) {
			return nil, fmt.Errorf("%s %q: invalid database name %q (must match ^[a-z0-9][a-z0-9_-]*$)", envRetireDatabases, raw, name)
		}
		if name == mainDatabase {
			return nil, fmt.Errorf("%s: cannot retire main database %q", envRetireDatabases, mainDatabase)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func hasDuplicateStrings(list []string) bool {
	seen := make(map[string]struct{}, len(list))
	for _, s := range list {
		if _, dup := seen[s]; dup {
			return true
		}
		seen[s] = struct{}{}
	}
	return false
}

func validateRetireList(retired, active []string) error {
	if hasDuplicateStrings(retired) {
		return fmt.Errorf("contains duplicate database names")
	}
	for _, name := range retired {
		if !isValidReplicaDBName(name) {
			return fmt.Errorf("invalid database name %q", name)
		}
		if name == mainDatabase {
			return fmt.Errorf("cannot retire main database %q", mainDatabase)
		}
		if slices.Contains(active, name) {
			return fmt.Errorf("database %q is both active and retired", name)
		}
	}
	return nil
}

func validateRetireDatabases(o replicationOptions, dbs map[string]string) error {
	if err := validateRetireList(o.RetireDatabases, sortedMapKeys(dbs)); err != nil {
		return fmt.Errorf("%s: %w", envRetireDatabases, err)
	}
	return nil
}

// validateRetireManifest enforces the shared fail-closed retirement invariants
// for both standby parity checks and fenced promotion checks.
func validateRetireManifest(manifest replica.DatabasesManifest, wantDBs, standbyRetire []string) (map[string]bool, string) {
	if err := validateRetireList(manifest.Retired, manifest.Configured); err != nil {
		return nil, "invalid_retired_manifest"
	}
	for _, name := range manifest.Retired {
		if slices.Contains(manifest.Databases, name) {
			return nil, "invalid_retired_manifest"
		}
	}
	if err := validateRetireList(standbyRetire, wantDBs); err != nil {
		return nil, "invalid_retire_config"
	}
	if !slices.Contains(manifest.Configured, mainDatabase) || !slices.Contains(wantDBs, mainDatabase) {
		return nil, "config_mismatch"
	}
	if hasDuplicateStrings(manifest.Configured) || hasDuplicateStrings(manifest.Databases) {
		return nil, "config_mismatch"
	}
	retiredSet := make(map[string]bool, len(manifest.Retired))
	for _, name := range manifest.Retired {
		retiredSet[name] = true
	}
	return retiredSet, ""
}

type manifestParityResult struct {
	configMatch  bool
	servingMatch bool
	certsMatch   bool
	errCode      string
	retired      map[string]bool
	missing      []string
}

func evaluateManifestParity(manifest replica.DatabasesManifest, wantDBs, standbyRetire []string, wantCerts bool) manifestParityResult {
	retiredSet, errCode := validateRetireManifest(manifest, wantDBs, standbyRetire)
	if errCode != "" {
		return manifestParityResult{errCode: errCode}
	}

	var configMatch bool
	if len(standbyRetire) == 0 && len(manifest.Retired) == 0 {
		configMatch = slices.Equal(manifest.Configured, wantDBs)
	} else {
		configMatch = true
		for _, name := range manifest.Configured {
			if !slices.Contains(wantDBs, name) && !slices.Contains(standbyRetire, name) {
				configMatch = false
				break
			}
		}
		if configMatch {
			for _, name := range wantDBs {
				if !slices.Contains(manifest.Configured, name) && !retiredSet[name] {
					configMatch = false
					break
				}
			}
		}
	}

	var servingMissing []string
	for _, name := range wantDBs {
		if retiredSet[name] {
			continue
		}
		if !slices.Contains(manifest.Databases, name) {
			servingMissing = append(servingMissing, name)
		}
	}
	servingMatch := len(servingMissing) == 0
	certsMatch := manifest.CertsEnabled == wantCerts

	switch {
	case !configMatch:
		return manifestParityResult{
			configMatch:  false,
			servingMatch: false,
			certsMatch:   false,
			errCode:      "config_mismatch",
		}
	case !certsMatch:
		return manifestParityResult{
			configMatch:  true,
			servingMatch: servingMatch,
			certsMatch:   false,
			errCode:      "certs_parity_mismatch",
			retired:      retiredSet,
			missing:      servingMissing,
		}
	case !servingMatch:
		return manifestParityResult{
			configMatch:  true,
			servingMatch: false,
			certsMatch:   true,
			errCode:      "source_database_unavailable",
			retired:      retiredSet,
			missing:      servingMissing,
		}
	default:
		return manifestParityResult{
			configMatch:  true,
			servingMatch: true,
			certsMatch:   true,
			retired:      retiredSet,
		}
	}
}

// checkSeedFileOwner verifies fi is owned by wantUID.
func checkSeedFileOwner(fi os.FileInfo, wantUID int) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine file owner")
	}
	if int(st.Uid) != wantUID {
		return fmt.Errorf("owner uid %d must match current process uid %d", st.Uid, wantUID)
	}
	return nil
}

// readPeerSeedFile reads a 64-hex-character Ed25519 seed from an owner-only
// regular file owned by the current process user without following symlinks.
func readPeerSeedFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("must be an absolute path")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("must be a regular file")
	}
	if err := checkSeedFileOwner(fi, os.Getuid()); err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("mode %04o must be owner-only (no group/other permissions)", fi.Mode().Perm())
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSeedFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSeedFileBytes {
		return nil, fmt.Errorf("exceeds %d bytes", maxSeedFileBytes)
	}
	seedHex := strings.TrimSpace(string(raw))
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != replica.SeedBytes {
		return nil, fmt.Errorf("must contain %d hex characters", 2*replica.SeedBytes)
	}
	return seed, nil
}

func resolveReplicationOptions(getenv func(string) string) (replicationOptions, error) {
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	o := replicationOptions{Role: get(envReplicationRole), Interval: defaultReplicationInterval}
	journalRepl, err := parseJournalReplication(getenv(envJournalReplication))
	if err != nil {
		return replicationOptions{}, err
	}
	o.JournalReplication = journalRepl
	if o.JournalAdoptedKeep, err = parseJournalAdoptedKeep(getenv(envJournalAdoptedKeep)); err != nil {
		return replicationOptions{}, err
	}
	switch o.Role {
	case roleOff:
		for _, k := range []string{
			envPeerListen, envPeerURL, envPeerKeySeed, envPeerKeySeedPrevious,
			envPeerKeySeedFile, envPeerKeySeedPreviousFile, envReplicationInterval,
			envStandbyListen, envCaddyDataDir, envRetireDatabases, envRemoveRetired,
			envJournalAdoptedKeep,
		} {
			if get(k) != "" {
				return replicationOptions{}, fmt.Errorf("%s is set but %s is not", k, envReplicationRole)
			}
		}
		if o.JournalReplication {
			return replicationOptions{}, fmt.Errorf("%s=on needs %s", envJournalReplication, envReplicationRole)
		}
		return o, nil
	case rolePrimary, roleStandby:
	case roleAuto:
		o.Auto = true
	default:
		return replicationOptions{}, fmt.Errorf("%s %q: must be primary, standby or auto", envReplicationRole, o.Role)
	}
	seedHex := get(envPeerKeySeed)
	seedFile := get(envPeerKeySeedFile)
	switch {
	case seedHex != "" && seedFile != "":
		return replicationOptions{}, fmt.Errorf("set only one of %s or %s", envPeerKeySeed, envPeerKeySeedFile)
	case seedFile != "":
		seed, err := readPeerSeedFile(seedFile)
		if err != nil {
			return replicationOptions{}, fmt.Errorf("%s %q: %w", envPeerKeySeedFile, seedFile, err)
		}
		o.Seed = seed
	default:
		seed, err := hex.DecodeString(seedHex)
		if err != nil || len(seed) != replica.SeedBytes {
			return replicationOptions{}, fmt.Errorf("%s must be %d hex characters (or set %s)", envPeerKeySeed, 2*replica.SeedBytes, envPeerKeySeedFile)
		}
		o.Seed = seed
	}
	prevHex := get(envPeerKeySeedPrevious)
	prevFile := get(envPeerKeySeedPreviousFile)
	switch {
	case prevHex != "" && prevFile != "":
		return replicationOptions{}, fmt.Errorf("set only one of %s or %s", envPeerKeySeedPrevious, envPeerKeySeedPreviousFile)
	case prevFile != "":
		prev, err := readPeerSeedFile(prevFile)
		if err != nil {
			return replicationOptions{}, fmt.Errorf("%s %q: %w", envPeerKeySeedPreviousFile, prevFile, err)
		}
		o.PrevSeed = prev
	case prevHex != "":
		prev, err := hex.DecodeString(prevHex)
		if err != nil || len(prev) != replica.SeedBytes {
			return replicationOptions{}, fmt.Errorf("%s must be %d hex characters", envPeerKeySeedPrevious, 2*replica.SeedBytes)
		}
		o.PrevSeed = prev
	}
	if caddyDir := get(envCaddyDataDir); caddyDir != "" {
		if !filepath.IsAbs(caddyDir) || strings.ContainsAny(caddyDir, "?#%") {
			return replicationOptions{}, fmt.Errorf("%s %q: must be an absolute path without ?, # or %%", envCaddyDataDir, caddyDir)
		}
		o.CaddyDataDir = filepath.Clean(caddyDir)
	}
	if raw := get(envReplicationInterval); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs < int(minReplicationInterval/time.Second) || secs > int(maxReplicationInterval/time.Second) {
			return replicationOptions{}, fmt.Errorf("%s %q: must be %d-%d seconds", envReplicationInterval, raw,
				int(minReplicationInterval/time.Second), int(maxReplicationInterval/time.Second))
		}
		o.Interval = time.Duration(secs) * time.Second
	}
	retired, err := parseRetireDatabases(getenv(envRetireDatabases))
	if err != nil {
		return replicationOptions{}, err
	}
	o.RetireDatabases = retired
	if o.RemoveRetiredSeller, err = resolveRemoveRetired(getenv(envRemoveRetired), retired); err != nil {
		return replicationOptions{}, err
	}
	if o.Role == rolePrimary {
		if get(envPeerURL) != "" {
			return replicationOptions{}, fmt.Errorf("%s is for a standby only", envPeerURL)
		}
		if get(envStandbyListen) != "" {
			return replicationOptions{}, fmt.Errorf("%s is for a standby only", envStandbyListen)
		}
	}
	if o.Role != roleStandby {
		o.PeerListen = get(envPeerListen)
		host, port, err := net.SplitHostPort(o.PeerListen)
		if err != nil || net.ParseIP(host) == nil {
			return replicationOptions{}, fmt.Errorf("%s %q: must be IP:port", envPeerListen, o.PeerListen)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return replicationOptions{}, fmt.Errorf("%s %q: port must be 1-65535", envPeerListen, o.PeerListen)
		}
		if o.Role == rolePrimary {
			return o, nil
		}
		if get(envStandbyListen) == "" {
			return replicationOptions{}, fmt.Errorf("%s is required with %s=auto", envStandbyListen, envReplicationRole)
		}
	} else if get(envPeerListen) != "" {
		return replicationOptions{}, fmt.Errorf("%s is for a primary only", envPeerListen)
	}
	if sl := get(envStandbyListen); sl != "" {
		host, port, err := net.SplitHostPort(sl)
		ip := net.ParseIP(host)
		if err != nil || ip == nil {
			return replicationOptions{}, fmt.Errorf("%s %q: must be IP:port", envStandbyListen, sl)
		}
		// Standby status listener must stay inside the host or private container network.
		if !ip.IsLoopback() && !ip.IsPrivate() {
			return replicationOptions{}, fmt.Errorf("%s %q: must bind a loopback or private IP (never unspecified or public)", envStandbyListen, sl)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return replicationOptions{}, fmt.Errorf("%s %q: port must be 1-65535", envStandbyListen, sl)
		}
		o.StandbyListen = sl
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

// peerCloseGrace is how long Close waits for running passes. A shutdown takes
// it out of the drain time, which the stop budgets count.
const peerCloseGrace = 5 * time.Second

// Close stops the listener, gives running passes a few seconds, then
// releases the sources' read connections (before the store closes, so the
// store's close is the last connection and checkpoints the WAL).
func (p *peerServer) Close() error { return p.closeWithin(peerCloseGrace) }

func (p *peerServer) closeWithin(grace time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), max(grace, 0))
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

// peerGraceLeft is the close grace that fits into what is left of the drain.
func peerGraceLeft(drain context.Context) time.Duration {
	until, ok := drain.Deadline()
	if !ok {
		return peerCloseGrace
	}
	return min(peerCloseGrace, max(time.Until(until), 0))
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

// maxFullHashAgeAtFence is how recently every database must have been hashed in
// full before a primary fences for a handoff.
const maxFullHashAgeAtFence = 5 * time.Minute

// prepareFence hashes every served database in full unless that was done
// recently. The fenced final pass trusts the tracked pages, so a page they
// missed must be found before the fence. With skip it hashes nothing, and warns
// of each database that the final pass must then hash after traffic has stopped.
func prepareFence(ctx context.Context, sources map[string]*replica.Source, skip bool) ([]string, error) {
	var warnings []string
	for name, src := range sources {
		if skip {
			if !src.TrackingStats().Tracking {
				warnings = append(warnings, name+": changed pages are not tracked; the final pass hashes the whole database while traffic is stopped")
			}
			continue
		}
		if err := src.FullHash(ctx, maxFullHashAgeAtFence); err != nil {
			return nil, fmt.Errorf("full hash of %s: %w", name, err)
		}
	}
	sort.Strings(warnings)
	return warnings, nil
}

// startPeerServer starts the primary's peer listener. The caller closes it;
// closing it also closes the sources. configuredDBs lists all database names
// enabled in the primary's config (even if one failed to open at startup) so
// standbys can detect config mismatches via GET /peer/v1/databases.
func startPeerServer(o replicationOptions, sources map[string]*replica.Source, configuredDBs ...string) (*peerServer, error) {
	return startPeerServerWithStatus(o, sources, nil, nil, nil, nil, configuredDBs...)
}

// forwardHeaderBytes is what the public listener accepts, plus what the
// forwarding adds. Headers are read only after the peer has proven its key.
const forwardHeaderBytes = http.DefaultMaxHeaderBytes + 64<<10

// startPeerServerWithStatus also reports the fence state, and with forward set
// serves the requests that the former primary forwards, with answers the store
// calls of the answers that still run there. With journalSrc set it also serves
// the settlement journal's durable bytes (see peerJournalSource).
func startPeerServerWithStatus(o replicationOptions, sources map[string]*replica.Source, statusFunc func() replica.PeerStatus, forward, answers http.Handler, journalSrc replica.JournalSource, configuredDBs ...string) (*peerServer, error) {
	id, err := o.peerIdentity()
	if err != nil {
		return nil, err
	}
	configured := append([]string(nil), configuredDBs...)
	if len(configured) == 0 {
		for name := range sources {
			configured = append(configured, name)
		}
	}
	sort.Strings(configured)
	if err := validateRetireList(o.RetireDatabases, configured); err != nil {
		return nil, fmt.Errorf("%s: %w", envRetireDatabases, err)
	}
	// Authenticated work is bounded by the sources (one pass per database
	// at a time); unauthenticated connections get the handshake timeout.
	ln, err := net.Listen("tcp", o.PeerListen)
	if err != nil {
		return nil, fmt.Errorf("peer listener %s: %w", o.PeerListen, err)
	}
	srv := &http.Server{
		Handler: replica.Handler(sources, replica.HandlerOptions{
			Configured:   configured,
			Retired:      o.RetireDatabases,
			CaddyDataDir: o.CaddyDataDir,
			StatusFunc:   statusFunc,
			Forward:      forward,
			Answers:      answers,
			Journal:      journalSrc,
		}),
		ReadHeaderTimeout: 5 * time.Second, // also bounds the TLS handshake
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	if forward != nil {
		srv.MaxHeaderBytes = forwardHeaderBytes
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
	slog.Info("replication primary: peer listener up", "address", o.PeerListen, "peer_key", id.Fingerprint(), "databases", len(sources), "configured", configured, "retired", o.RetireDatabases, "certs_enabled", o.CaddyDataDir != "", "journal_enabled", journalSrc != nil)
	return &peerServer{srv: srv, sources: sources}, nil
}

// sortedMapKeys returns sorted keys of m.
func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// runStandby keeps every database's copy (and optional C1 Caddy certs) in step
// with the primary until ctx ends. It returns a process exit code. A copy that
// needs an operator (a database that is not a replica, a page size change)
// stops the standby.
func runStandby(ctx context.Context, o replicationOptions, dbs map[string]string) int {
	return runStandbyWithOperatorKey(ctx, o, dbs, "")
}

// runStandbyWithOperatorKey keeps every database's copy (and optional C1 Caddy
// certs) in step with the primary until ctx ends. When operatorKey is non-empty,
// the standby status listener also exposes bearer-authenticated
// /admin/replication/status and POST /admin/replication/promote control routes.
func runStandbyWithOperatorKey(ctx context.Context, o replicationOptions, dbs map[string]string, operatorKey string) int {
	return runStandbyWithControlKeys(ctx, o, dbs, standbyControlKeys{Legacy: operatorKey})
}

// copyStarted reports whether anything of a copy, or of another database, is
// at path.
func copyStarted(path string) bool {
	for _, suffix := range []string{"", replica.MarkerSuffix, replica.UnverifiedSuffix, replica.IdentitySuffix} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// runStandbyWithControlKeys is runStandbyWithOperatorKey with one key per
// scope: promote takes the replication key, status also the read-only and
// operator keys.
func runStandbyWithControlKeys(ctx context.Context, o replicationOptions, dbs map[string]string, keys standbyControlKeys) int {
	id, err := o.peerIdentity()
	if err != nil {
		slog.Error("replication standby: peer key", "error", err)
		return 1
	}
	wantDBs := sortedMapKeys(dbs)
	status := newStandbyStatus(wantDBs, o.CaddyDataDir != "", version)
	ctrl := newStandbyControllerWithKeys(o, dbs, keys, status)
	client := id.Client(replicaPassTimeout)
	followers := make([]*replica.Follower, 0, len(dbs))
	for _, name := range wantDBs {
		f := &replica.Follower{Path: dbs[name], Name: name, BaseURL: o.PeerURL, Client: client}
		followers = append(followers, f)
		ctrl.followers[name] = f
	}
	if ctrl.journal, err = newStandbyJournal(o, dbs[mainDatabase], client); err != nil {
		slog.Error("CRITICAL replication standby: a stale journal adoption marker could not be blocked; not starting", "error", err)
		return 1
	}
	if ctrl.journal != nil {
		status.journal = ctrl.journal.f
	}
	if o.Auto {
		if err := ctrl.resumePartialPromote(); err != nil {
			slog.Error("replication standby: read databases", "error", err)
			return 1
		}
		peerSrv, err := startStandbyPeerServer(o, dbs, func() bool { return ctrl.pauseReq.Load() || ctrl.halted.Load() })
		if err != nil {
			slog.Error("replication standby: peer listener", "error", err)
			return 1
		}
		defer peerSrv()
	}
	if o.StandbyListen != "" {
		ln, err := net.Listen("tcp", o.StandbyListen)
		if err != nil {
			slog.Error("replication standby: status listener", "address", o.StandbyListen, "error", err)
			return 1
		}
		// WriteTimeout bounds unauthenticated /healthz and 401 reads; handlePromote
		// extends the write deadline per-request after bearer authentication.
		statusSrv := &http.Server{
			Handler:           ctrl.handler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    8 << 10,
		}
		go func() {
			if err := statusSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("replication standby: status listener stopped", "error", err)
			}
		}()
		defer func() {
			shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = statusSrv.Shutdown(shCtx)
		}()
		slog.Info("replication standby: status listener up", "address", o.StandbyListen, "control_enabled", keys.any())
	}
	if ctrl.journal != nil {
		// Its own goroutine and cadence: the journal never waits for the
		// database passes, nor they for it. Stopped, with its mirror lock
		// released, before this function returns.
		journalCtx, journalCancel := context.WithCancel(ctx)
		go ctrl.runJournalMirror(journalCtx)
		defer func() {
			journalCancel()
			<-ctrl.journal.done
		}()
	}
	slog.Info("replication standby: following", "peer", o.PeerURL, "peer_key", id.Fingerprint(), "interval", o.Interval.String(), "databases", wantDBs, "certs_enabled", o.CaddyDataDir != "", "journal_mirror", ctrl.journal != nil)
	lastVerified := make(map[string]time.Time, len(followers))
	stopped := make(map[string]bool, len(followers))
	loggedRetired := make(map[string]bool, len(followers))
	// waitHalted ends a halted standby: at once when it was promoted and may
	// take over as the primary, otherwise at shutdown (a partial promotion
	// waits for the operator's retry).
	waitHalted := func() int {
		if !o.Auto {
			<-ctx.Done()
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-ctrl.promotedCh:
			return exitStandbyPromoted
		}
	}
	for {
		if ctrl.halted.Load() {
			return waitHalted()
		}
		if err := ctrl.acquirePass(ctx); err != nil {
			return 0
		}
		if ctrl.halted.Load() {
			ctrl.releasePass()
			return waitHalted()
		}
		if ctrl.pauseReq.Load() {
			ctrl.releasePass()
			select {
			case <-ctx.Done():
				return 0
			case <-ctrl.haltedCh:
				continue
			case <-ctrl.unpauseCh:
				continue
			}
		}
		passRootCtx, passRootCancel := context.WithCancel(ctx)
		ctrl.setPassCancel(passRootCancel)
		pausedMidPass := false
		finishPass := func() {
			ctrl.setPassCancel(nil)
			passRootCancel()
			ctrl.releasePass()
		}
		// Close the pauseReq -> setPassCancel race window: if promote set
		// pauseReq before setPassCancel registered, yield immediately.
		if ctrl.pauseReq.Load() || ctrl.halted.Load() {
			finishPass()
			continue
		}

		// Check primary/standby database-list config parity before syncing.
		manifestCtx, mCancel := context.WithTimeout(passRootCtx, 15*time.Second)
		manifest, mErr := replica.FetchDatabasesManifest(manifestCtx, client, o.PeerURL)
		mCancel()
		if ctx.Err() != nil {
			finishPass()
			return 0
		}
		if passRootCtx.Err() != nil {
			finishPass()
			continue
		}
		var parity manifestParityResult
		if mErr == nil {
			parity = evaluateManifestParity(manifest, wantDBs, o.RetireDatabases, o.CaddyDataDir != "")
			switch {
			case !parity.configMatch:
				status.recordManifest(false, false, false, parity.errCode)
				switch parity.errCode {
				case "invalid_retired_manifest":
					slog.Error("replication standby: primary manifest has invalid retired database list", "configured", manifest.Configured, "databases", manifest.Databases, "retired", manifest.Retired)
				case "invalid_retire_config":
					slog.Error("replication standby: invalid local retire database configuration", "standby", wantDBs, "retired", o.RetireDatabases)
				default:
					slog.Error("replication standby: database config mismatch", "primary", manifest.Configured, "primary_retired", manifest.Retired, "standby", wantDBs, "standby_retired", o.RetireDatabases)
				}
			case !parity.certsMatch:
				status.recordManifest(false, parity.servingMatch, false, parity.errCode)
				slog.Error("replication standby: cert replication config mismatch", "primary_certs_enabled", manifest.CertsEnabled, "standby_certs_enabled", o.CaddyDataDir != "")
			case !parity.servingMatch:
				status.recordManifest(true, false, true, parity.errCode)
				slog.Warn("replication standby: primary is missing configured database(s)", "missing", parity.missing)
			default:
				status.recordManifest(true, true, true, "")
			}
		} else {
			status.recordManifest(false, false, false, "manifest_fetch_failed")
			slog.Warn("replication standby: manifest check failed", "error", mErr)
		}

		for _, f := range followers {
			if passRootCtx.Err() != nil {
				pausedMidPass = true
				break
			}
			if mErr == nil && parity.configMatch && parity.retired[f.Name] {
				delete(stopped, f.Name)
				status.recordDBRetired(f.Name)
				if !loggedRetired[f.Name] {
					slog.Info("replication standby: database retired on primary; skipping sync", "db", f.Name)
					loggedRetired[f.Name] = true
				}
				continue
			}
			if stopped[f.Name] {
				continue
			}
			if mErr == nil {
				delete(loggedRetired, f.Name)
			}
			passStart := time.Now()
			if o.Auto && (mErr != nil || !slices.Contains(manifest.Databases, f.Name)) && !copyStarted(f.Path) {
				// Nothing to copy from. An empty volume stays empty, so that
				// it can still be seeded with db-import.
				status.recordDBPass(f.Name, false, 0, false, "no_source")
				continue
			}
			passCtx, cancel := context.WithTimeout(passRootCtx, replicaPassTimeout)
			st, err := f.SyncOnce(passCtx)
			cancel()
			dur := time.Since(passStart)
			if st.Duration > 0 {
				dur = st.Duration
			}
			if ctx.Err() != nil {
				finishPass()
				return 0
			}
			if passRootCtx.Err() != nil {
				pausedMidPass = true
				break
			}
			if errors.Is(err, replica.ErrNotReplica) || errors.Is(err, replica.ErrPageSize) ||
				errors.Is(err, replica.ErrSourceChanged) || errors.Is(err, replica.ErrSourceStale) ||
				errors.Is(err, replica.ErrRefused) {
				// Only this copy stops; the others keep following. The
				// process ends once no copy is left to follow.
				status.recordDBPass(f.Name, false, dur, true, "operator_action_required")
				slog.Error("replication standby: copy needs an operator; no longer following it", "db", f.Name, "path", f.Path, "error", err)
				stopped[f.Name] = true
				if len(stopped) == len(followers) {
					finishPass()
					return 1
				}
				continue
			}
			if errors.Is(err, replica.ErrUnknownDatabase) {
				// The primary does not serve it (its seller market did not
				// start, or the configs differ); keep the other databases.
				status.recordDBPass(f.Name, false, dur, false, "unknown_database")
				slog.Error("replication: primary does not serve this database", "db", f.Name)
				continue
			}
			if errors.Is(err, replica.ErrCoolingDown) || errors.Is(err, replica.ErrSourceBusy) {
				status.recordDBPass(f.Name, false, dur, false, "source_deferred")
				slog.Info("replication pass deferred by the source", "db", f.Name, "reason", err)
				continue
			}
			// Anything else, including ErrBusy (another process holding this
			// copy's lock for a pass), is retried at the next interval.
			if err != nil {
				status.recordDBPass(f.Name, false, dur, false, "sync_failed")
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
			status.recordDBPass(f.Name, st.Verified, dur, false, "")
			if st.Verified {
				ctrl.noteVerifiedPass(f.Name, f.Path, passStart)
			}
			slog.Info("replication pass", "db", f.Name, "pages", st.PageCount, "pages_written", st.PagesWritten,
				"delta", st.Delta, "truncated", st.Truncated, "verified", st.Verified, "duration_ms", st.Duration.Milliseconds(),
				"previous_verified_ago", prev)
		}

		// C1: replicate Caddy TLS certificates over peer mTLS when enabled.
		if !pausedMidPass && o.CaddyDataDir != "" {
			certStart := time.Now()
			certCtx, cCancel := context.WithTimeout(passRootCtx, 30*time.Second)
			cst, cerr := replica.SyncCertsOnce(certCtx, client, o.PeerURL, o.CaddyDataDir)
			cCancel()
			if ctx.Err() != nil {
				finishPass()
				return 0
			}
			if passRootCtx.Err() != nil {
				pausedMidPass = true
			} else {
				cDur := time.Since(certStart)
				if cst.Duration > 0 {
					cDur = cst.Duration
				}
				if cerr != nil {
					code := "cert_sync_failed"
					if errors.Is(cerr, replica.ErrEmptyCerts) {
						code = "certs_empty"
					} else if errors.Is(cerr, replica.ErrCertsDisabled) {
						code = "certs_disabled"
					}
					status.recordCertPass(0, false, cDur, code)
					if errors.Is(cerr, replica.ErrEmptyCerts) || errors.Is(cerr, replica.ErrCertsDisabled) {
						slog.Info("replication standby: certs not yet available", "reason", cerr)
					} else {
						slog.Warn("replication standby: cert sync failed", "error", cerr)
					}
				} else {
					status.recordCertPass(cst.Files, cst.Verified, cDur, "")
					slog.Info("replication standby: certs synced", "files", cst.Files, "updated", cst.Updated, "pruned", cst.Pruned, "duration_ms", cDur.Milliseconds())
				}
			}
		}
		finishPass()
		if pausedMidPass {
			continue
		}
		timer := time.NewTimer(o.Interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0
		case <-ctrl.haltedCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}
