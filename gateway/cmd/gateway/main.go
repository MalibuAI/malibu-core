package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/dbimport"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/outbound"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// version is overridden at build time via
//
//	go build -ldflags "-X main.version=$(git describe --always --dirty --tags)"
//
// (see scripts/build-linux.sh). Defaults to "dev" for local `go run`.
var version = "dev"

func main() {
	configPath := flag.String("config", "gateway.yaml", "path to gateway YAML config")
	checkOnly := flag.Bool("check", false, "load config, migrate storage, then exit")
	showVersion := flag.Bool("version", false, "print build version and exit")
	listenFlag := flag.String("listen", "", "override the listen address host:port (env "+envListen+"); blue/green colors bind loopback ports")
	instanceFlag := flag.String("instance", "", "blue/green instance: blue or green; empty is the legacy single process (env "+envInstance+")")
	writeStallFlag := flag.String("write-stall-seconds", "", "per-write bound for a client that stops reading, 0-3600, 0 disables (env "+envWriteStall+"; default 120)")
	drainFlag := flag.String("shutdown-drain-seconds", "", "SIGTERM HTTP drain bound, 1-360 (env "+envShutdownDrain+"; default 40)")
	preDrainFlag := flag.String("pre-drain-seconds", "", fmt.Sprintf("after SIGTERM, keep serving this long with /readyz answering 503 before the drain closes the listener, 0-%d (env %s; default 0)", int(maxPreDrain/time.Second), envPreDrain))
	// One-shot database-transfer modes (deploy/tee/DB-IMPORT.md). Each
	// exits before the instance lock, storage or journal are opened.
	exportDB := flag.String("export-db", "", "operator: encrypt an online snapshot of this gateway.db (with -export-out) and exit")
	exportOut := flag.String("export-out", "", "operator: ciphertext output path for -export-db (must not exist)")
	exportTmp := flag.String("export-tmp", "", "operator: private directory for -export-db's temporary plaintext snapshot (default: the source database's directory; shared temp dirs are refused)")
	journalStatus := flag.String("journal-status", "", "read-only: print unsealed/quarantined settlement-journal counts for a journal dir and the journal mirror beside it; exit 0 only when both are 0 and no mirror awaits adoption, else 3")
	importDB := flag.Bool("import-db", false, "TEE one-shot: import an encrypted gateway.db into storage.db_path from DB_IMPORT_* env, then exit")
	peerKeyInit := flag.Bool("peer-key-init", false, "TEE one-shot: derive the peer replication key seed from the dstack socket into MACPROVIDER_PEER_KEY_OUT, then exit")
	promoteMode := flag.Bool("promote", false, "operator: promote verified standby replica database copies to primary identities and exit")
	promoteDryRun := flag.Bool("promote-dry-run", false, "operator: run all -promote checks without modifying any files and exit")
	promoteMinGen := flag.Uint64("promote-min-generation", 0, "optional minimum replication generation for -promote")
	syncFinal := flag.Bool("sync-final", false, "standby one-shot: require fenced+drained primary, run one final verified sync pass for all DBs and certs, then exit")
	importMaxBytes := flag.Int64("import-max-bytes", dbimport.DefaultMaxCiphertextBytes, "maximum ciphertext size for -import-db")
	importTimeout := flag.Duration("import-timeout", dbimport.DefaultDownloadTimeout, "overall download timeout for -import-db")
	flag.Parse()
	bootedAt := time.Now().UTC()
	if *showVersion {
		fmt.Println(version)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *promoteMinGen > 0 && !*promoteMode && !*promoteDryRun {
		fmt.Fprintln(os.Stderr, "-promote-min-generation requires -promote or -promote-dry-run")
		stop()
		os.Exit(exitFailed)
	}
	if *journalStatus != "" || *exportDB != "" || *exportOut != "" || *exportTmp != "" || *importDB || *peerKeyInit || *promoteMode || *promoteDryRun || *syncFinal {
		modes := 0
		for _, on := range []bool{*journalStatus != "", *exportDB != "" || *exportOut != "" || *exportTmp != "", *importDB, *peerKeyInit, *promoteMode || *promoteDryRun, *syncFinal} {
			if on {
				modes++
			}
		}
		if modes != 1 {
			fmt.Fprintln(os.Stderr, "-journal-status, -export-db/-export-out, -import-db, -peer-key-init, -promote/-promote-dry-run and -sync-final are mutually exclusive")
			stop()
			os.Exit(exitFailed)
		}
		var code int
		switch {
		case *journalStatus != "":
			code = runJournalStatus(*journalStatus, os.Stdout, os.Stderr)
		case *importDB:
			code = runImportDB(ctx, *configPath, os.Getenv, *importMaxBytes, *importTimeout, os.Stdout, os.Stderr)
		case *peerKeyInit:
			code = runPeerKeyInit(ctx, os.Getenv, nil, os.Stdout, os.Stderr)
		case *promoteMode || *promoteDryRun:
			code = runPromote(ctx, *configPath, os.Getenv, *promoteDryRun, *promoteMinGen, os.Stdout, os.Stderr)
		case *syncFinal:
			code = runSyncFinal(ctx, *configPath, os.Getenv, os.Stdout, os.Stderr)
		default:
			// SIGHUP too (a dropped operator session): the deferred
			// removal of the plaintext snapshot must still run.
			exportCtx, exportStop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			code = runExportDB(exportCtx, *exportDB, *exportOut, *exportTmp, os.Stdout, os.Stderr)
			exportStop()
		}
		stop()
		os.Exit(code)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("load config failed", "path", *configPath, "error", err)
		os.Exit(1)
	}
	opts, err := resolveRuntimeOptions(*listenFlag, *instanceFlag, *drainFlag, *preDrainFlag, os.Getenv)
	if err != nil {
		slog.Error("invalid runtime options", "error", err)
		os.Exit(1)
	}
	writeStall, err := resolveWriteStall(*writeStallFlag, os.Getenv)
	if err != nil {
		slog.Error("invalid runtime options", "error", err)
		os.Exit(1)
	}
	if err := validateInstanceListen(opts.Instance, opts.listenAddress(cfg)); err != nil {
		slog.Error("invalid runtime options", "error", err)
		os.Exit(1)
	}
	repl, err := resolveReplicationOptions(os.Getenv)
	if err != nil {
		slog.Error("invalid replication options", "error", err)
		os.Exit(1)
	}
	// The seed stays in repl only; nothing this process starts inherits it.
	_ = os.Unsetenv(envPeerKeySeed)
	_ = os.Unsetenv(envPeerKeySeedPrevious)
	if err := validateReplicationRole(repl, opts.Instance); err != nil {
		slog.Error("invalid replication options", "error", err)
		os.Exit(1)
	}
	requireExistingDB, err := resolveRequireExistingDB(os.Getenv)
	if err != nil {
		slog.Error("invalid runtime options", "error", err)
		os.Exit(1)
	}
	var replDBs map[string]string
	if repl.Role != roleOff {
		if replDBs, err = replicaDatabases(&cfg); err != nil {
			slog.Error("invalid replication options", "error", err)
			os.Exit(1)
		}
		if err := validateRetireDatabases(repl, replDBs); err != nil {
			slog.Error("invalid replication options", "error", err)
			os.Exit(1)
		}
		repl.RetiredSellerPath = cfg.RetiredSellerDBPath()
		if repl.RemoveRetiredSeller {
			if err := checkRetiredSellerPath(repl.RetiredSellerPath, localDatabases(&cfg)); err != nil {
				slog.Error("invalid replication options", "env", envRemoveRetired, "error", err)
				os.Exit(1)
			}
		} else if repl.Auto && len(repl.RetireDatabases) > 0 {
			slog.Warn("replication: retired database files are preserved on disk; remove stale files/sidecars before re-enabling a retired database", "retired", repl.RetireDatabases)
		}
	}
	if repl.Role != roleOff {
		if _, err := repl.peerIdentity(); err != nil {
			slog.Error("invalid replication options", "error", err)
			os.Exit(1)
		}
	}
	if repl.Auto {
		readRole := prepareAutoRole
		if *checkOnly {
			readRole = checkAutoRole
		}
		role, err := readRole(replDBs)
		if err != nil {
			slog.Error("replication: the databases on disk fit no role", "error", err)
			os.Exit(1)
		}
		repl.Role = role
		slog.Info("replication: automatic role", "role", role)
	}
	if repl.RemoveRetiredSeller && !*checkOnly {
		// On both roles, before anything opens a database.
		removeRetiredSeller(repl.RetiredSellerPath)
	}
	if repl.Role == roleStandby {
		// A standby never opens the store (that would migrate the copy),
		// takes no instance lock and starts no listener for buyers.
		if *checkOnly {
			for name, p := range replDBs {
				if err := replica.CheckCopy(p); err != nil {
					slog.Error("replication standby: copy cannot be followed", "db", name, "error", err)
					os.Exit(1)
				}
			}
			slog.Info("replication standby: options valid", "peer", repl.PeerURL, "databases", len(replDBs))
			return
		}
		code := runStandbyWithControlKeys(ctx, repl, replDBs, standbyControlKeysFromConfig(&cfg))
		if code != exitStandbyPromoted {
			os.Exit(code)
		}
		slog.Info("replication: promoted; starting as the primary")
		repl.Role = rolePrimary
	}
	if err := refuseStandbyCopies(localDatabases(&cfg)); err != nil {
		slog.Error("refusing to open a standby copy", "error", err)
		os.Exit(1)
	}
	if requireExistingDB {
		for _, dbPath := range localDatabases(&cfg) {
			if err := checkRequireExistingDB(dbPath); err != nil {
				slog.Error("refusing to initialize empty primary database",
					"env", envRequireExistingDB, "path", dbPath, "error", err)
				if *checkOnly {
					stop()
					os.Exit(1)
				}
				// Hold cleanly without acquiring the lock, opening any listener,
				// or touching gateway-data until SIGTERM (e.g., switch to standby
				// compose or run db-import).
				waitForShutdownSignal(ctx, stop)
				os.Exit(0)
			}
		}
	}
	journalDir := instance.JournalDir(cfg.SettlementJournalDir(), opts.Instance)
	var start *primaryStart
	if repl.Auto && !*checkOnly {
		start, err = newPrimaryStart(repl, replDBs, standbyControlKeysFromConfig(&cfg), journalDir)
		if err != nil {
			slog.Error("invalid replication options", "error", err)
			os.Exit(1)
		}
		start.finishAnswers = func(ctx context.Context, local replica.Identity) error {
			return finishHeldAnswers(ctx, cfg, repl, opts.Instance, replDBs[mainDatabase], local)
		}
		outcome, err := start.run(ctx)
		if err != nil {
			slog.Error("replication: cannot decide whether to serve", "error", err)
			os.Exit(1)
		}
		if outcome != startServe {
			os.Exit(0)
		}
	}
	// From here a startup failure sets exitCode and returns, so the deferred
	// closes (sources, storage, journal, instance lock) run first; this
	// defer, registered before them, exits last.
	exitCode := 0
	defer func() {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	}()
	if !*checkOnly {
		// Taken first and released last (defer order): holding it is what
		// tells a peer instance this one is alive.
		lock, dir, err := acquireInstance(cfg, opts.Instance)
		if err != nil {
			slog.Error("acquire gateway instance failed", "instance", instance.Label(opts.Instance), "error", err)
			exitCode = 1
			return
		}
		journalDir = dir
		defer func() { _ = lock.Unlock() }()
		// The orphan cutoff starts once this process owns its instance: a
		// same-instance predecessor may have admitted rows while this one
		// waited for the lock.
		bootedAt = time.Now().UTC()
	}

	var (
		storeCloseOnce     sync.Once
		journalCloseOnce   sync.Once
		readStoreCloseOnce sync.Once
		sellerCloseOnce    sync.Once
		lifecycleMu        sync.Mutex
		peerServerClosed   bool
		sourcesClosed      bool
		activePeerServer   *peerServer
		peerGrace          = peerCloseGrace
		activeSellerStop   func()
		activeRouter       *router.Server
	)
	// Slow-step warnings for gateway.db maintenance and prune steps (Epic #355).
	sqlite.SetSlowStepThreshold(time.Duration(cfg.Storage.SlowStepWarnMS) * time.Millisecond)
	store, err := sqlite.Open(ctx, cfg.Storage.DBPath)
	if err != nil {
		slog.Error("open storage failed", "driver", cfg.Storage.Driver, "path", cfg.Storage.DBPath, "error", err)
		exitCode = 1
		return
	}
	closeStore := func() {
		storeCloseOnce.Do(func() {
			if err := store.Close(); err != nil {
				slog.Warn("close storage failed", "error", err)
			}
		})
	}
	defer closeStore()
	// Right after the store opens (migrations done, nothing else running):
	// StartGeneration writes the database header once. Sources are closed
	// after the peer listener and before the store.
	replSources := map[string]*replica.Source{}
	closeSourcesErr := func() error {
		lifecycleMu.Lock()
		if sourcesClosed {
			lifecycleMu.Unlock()
			return nil
		}
		srcs := make([]*replica.Source, 0, len(replSources))
		for _, s := range replSources {
			srcs = append(srcs, s)
		}
		lifecycleMu.Unlock()
		var firstErr error
		for _, s := range srcs {
			if err := s.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr == nil {
			lifecycleMu.Lock()
			sourcesClosed = true
			lifecycleMu.Unlock()
		}
		return firstErr
	}
	closeSources := func() { _ = closeSourcesErr() }
	defer closeSources()
	if repl.Role == rolePrimary && !*checkOnly {
		if err := store.SetWALAutoCheckpoint(ctx, primaryWALAutoCheckpointPages); err != nil {
			slog.Warn("replication primary: set wal_autocheckpoint failed; continuing with default", "error", err)
		}
		src, err := startSource("gateway", replDBs["gateway"])
		if err != nil {
			slog.Error("replication primary: start failed", "error", err)
			exitCode = 1
			return
		}
		replSources["gateway"] = src
		if cfg.Storage.BackgroundWALCheckpoint {
			// Runs until the store closes. SampleWAL does nothing on a closed source.
			if err := store.StartBackgroundCheckpoint(ctx, cfg.Storage.DBPath, primaryWALAutoCheckpointPages, primaryWALHardLimitPages, src.SampleWAL); err != nil {
				slog.Warn("replication primary: background WAL checkpoints not started; the write connection checkpoints", "error", err)
			}
		}
	}
	if err := store.SetOwnerInstance(opts.Instance); err != nil {
		slog.Error("set gateway instance failed", "error", err)
		exitCode = 1
		return
	}

	// With an automatic role the router sees the store through a handoff, so
	// that running answers can end on the new primary's databases.
	var (
		answers        *handoff.Handoff
		pairOwner      string
		pairDatabase   string
		routerStore    router.Store = store
		routerReadView              = func(rs *sqlite.Store) router.ReadStore { return rs }
	)
	if repl.Auto && !*checkOnly {
		pairOwner, err = ensurePairOwner(replDBs[mainDatabase])
		if err == nil {
			err = store.SetPairOwner(pairOwner)
		}
		if err == nil {
			answers, pairDatabase, err = newAnswerHandoff(repl, store, pairOwner, replSources[mainDatabase].Identity(), handoff.Wait, handoff.SettleWait)
		}
		if err != nil {
			slog.Error("replication primary: the handoff of running answers cannot be set up", "error", err)
			exitCode = 1
			return
		}
		routerStore = answers.Store(store)
		routerReadView = func(rs *sqlite.Store) router.ReadStore { return answers.Store(rs) }
	}

	// #763: open the durable settlement journal next to the database it
	// protects. FAIL-CLOSED: a gateway that cannot journal cannot recover a
	// dropped settlement, and a silently-disabled journal is exactly the
	// hole the router's discard implementation would create.
	settlementJournal, err := openSettlementJournalAt(cfg, journalDir)
	if err != nil {
		slog.Error("open settlement journal failed", "dir", journalDir, "error", err)
		exitCode = 1
		return
	}
	closeJournal := func() {
		journalCloseOnce.Do(func() {
			if err := settlementJournal.Close(); err != nil {
				slog.Warn("close settlement journal failed", "error", err)
			}
		})
	}
	defer closeJournal()

	// M2-4 / PERF-4: open a SECOND handle in read-only mode for the
	// explorer + /v1/usage GET-only handlers. The primary handle is
	// SetMaxOpenConns(1) so BEGIN IMMEDIATE writes serialize cleanly,
	// but that also means a slow explorer query stalls ReserveQuota
	// on the money path. The read handle is conn cap 4 and runs against
	// the same WAL file, so reads compose with writes without contention.
	readStore, err := sqlite.OpenReadOnly(ctx, cfg.Storage.DBPath)
	if err != nil {
		slog.Error("open read-only storage failed", "path", cfg.Storage.DBPath, "error", err)
		exitCode = 1
		return
	}
	closeReadStore := func() {
		readStoreCloseOnce.Do(func() {
			if err := readStore.Close(); err != nil {
				slog.Warn("close read-only storage failed", "error", err)
			}
		})
	}
	defer closeReadStore()

	slog.Info("gateway initialized",
		"address", opts.listenAddress(cfg),
		"instance", instance.Label(opts.Instance),
		"db_path", cfg.Storage.DBPath,
		"settlement_journal_dir", journalDir,
		"shutdown_drain", opts.ShutdownDrain.String(),
		"pre_drain", opts.PreDrain.String(),
		"write_stall", writeStall.String())
	slog.Info("gateway oauth", "github_oauth", cfg.Auth.GitHubOAuthEnabled, "google_oauth", cfg.Auth.GoogleOAuthEnabled)
	if *checkOnly {
		return
	}

	// Parsed once; the coordinator client and the router's routed-billing
	// client share it. A bad certificate stops the gateway here.
	coordinatorTLS, err := cfg.Coordinator.TLSClientConfig()
	if err != nil {
		slog.Error("coordinator client configuration invalid", "error", err)
		exitCode = 1
		return
	}
	coordinatorClient := newCoordinatorClientTLS(cfg, coordinatorTLS)
	oauthClient := &http.Client{Timeout: 30 * time.Second}
	oauth := auth.NewGitHubProvider(cfg.Auth.OAuth.GitHub, oauthClient)
	googleOAuth := auth.NewGoogleProvider(cfg.Auth.OAuth.Google, oauthClient)
	routerOpts := []router.Option{
		router.WithCoordinatorTLSConfig(coordinatorTLS),
		router.WithGoogleOAuthProvider(googleOAuth),
	}
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()
	closePeerServerErr := func() error {
		lifecycleMu.Lock()
		if peerServerClosed {
			lifecycleMu.Unlock()
			return nil
		}
		ps, grace := activePeerServer, peerGrace
		lifecycleMu.Unlock()
		if ps != nil {
			if err := ps.closeWithin(grace); err != nil {
				return err
			}
		}
		lifecycleMu.Lock()
		peerServerClosed = true
		lifecycleMu.Unlock()
		return nil
	}
	closePeerServer := func() { _ = closePeerServerErr() }
	closeSeller := func() {
		sellerCloseOnce.Do(func() {
			lifecycleMu.Lock()
			stopFn := activeSellerStop
			rtr := activeRouter
			lifecycleMu.Unlock()
			if rtr != nil {
				rtr.SetSellerMarket(nil) // stop routing writes first
			}
			if stopFn != nil {
				stopFn()
			}
		})
	}
	var adopter *journalAdopter
	if repl.Role == rolePrimary {
		// The standby's mirror of a former primary's settlement journal,
		// adopted after an unplanned promotion (journal_adopt.go).
		adopter = newJournalAdopter(cfg, repl, replDBs[mainDatabase])
		adopter.load()
		fenceHooks := router.ReplicationFenceHooks{
			Role:        rolePrimary,
			BeforeFence: func(ctx context.Context, skip bool) ([]string, error) { return prepareFence(ctx, replSources, skip) },
			SetFenced: func(fenced bool) {
				for _, src := range replSources {
					src.SetFenced(fenced)
				}
			},
			Generations: func() map[string]string {
				out := make(map[string]string, len(replSources))
				for name, src := range replSources {
					out[name] = src.Identity().String()
				}
				return out
			},
			DemoteReset: func(demoteCtx context.Context) ([]string, error) {
				_ = demoteCtx
				bgCancel()
				lifecycleMu.Lock()
				rtr := activeRouter
				lifecycleMu.Unlock()
				if rtr != nil {
					rtr.StopBackgroundLoops()
				}
				// Abort before closing stores or wiping files if a peer
				// replication pass still holds a source open.
				if err := closePeerServerErr(); err != nil {
					return nil, fmt.Errorf("close peer server: %w", err)
				}
				if err := closeSourcesErr(); err != nil {
					return nil, fmt.Errorf("close replication sources: %w", err)
				}
				if rtr != nil {
					drainCtx, drainCancel := context.WithTimeout(context.Background(), postHTTPDrain)
					var drainWG sync.WaitGroup
					drainWG.Add(3)
					go func() {
						defer drainWG.Done()
						rtr.DrainRealtimeSessions(drainCtx)
					}()
					go func() {
						defer drainWG.Done()
						rtr.DrainDemandTelemetry(drainCtx)
					}()
					go func() {
						defer drainWG.Done()
						rtr.DrainSupportBackground(drainCtx)
					}()
					drainWG.Wait()
					drainCancel()
				}
				closeSeller()
				closeReadStore()
				closeJournal()
				closeStore()
				if repl.Auto {
					// Recorded before the first file goes: a restart in
					// between finishes the removal.
					if err := replica.WriteHandover(replDBs[mainDatabase], replica.HandoverDemoting); err != nil {
						return nil, err
					}
					return wipeAndClearHandover(replDBs)
				}
				return wipeDemotedPrimaryDBs(localDatabases(&cfg))
			},
			TriggerShutdown:    stop,
			RetiredSellerFiles: func() *[]string { return retiredSellerFiles(repl.RetiredSellerPath) },
			JournalAdoption:    adopter.status,
			AdoptJournal:       adopter.trigger,
			DiscardJournal:     adopter.discard,
		}
		if repl.Auto {
			peer, err := newPeerChecker(repl)
			if err != nil {
				slog.Error("replication primary: peer key", "error", err)
				exitCode = 1
				return
			}
			fenceHooks.Answers = answers
			autoFenceHooks(&fenceHooks, peer, replDBs[mainDatabase], pairOwner, replSources[mainDatabase].Identity)
		}
		routerOpts = append(routerOpts,
			router.WithReplicationMetrics(func() string {
				return primaryReplicationMetrics(replSources, adopter, time.Now())
			}),
			router.WithReplicationFence(fenceHooks),
		)
	}
	gatewayRouter := newGatewayRouter(cfg, routerStore, routerReadView(readStore), oauth, coordinatorClient, settlementJournal, routerOpts...)
	lifecycleMu.Lock()
	activeRouter = gatewayRouter
	lifecycleMu.Unlock()
	bgGuard := gatewayRouter.EnterBackgroundWriter
	go runReservationReaper(bgCtx, store, time.Duration(cfg.Quotas.ReaperIntervalHours)*time.Hour, bgGuard)
	go runOAuthStatePruner(bgCtx, store, time.Minute, bgGuard)
	go runSupportVisitorPruner(bgCtx, store, cfg.Support, time.Hour, bgGuard)
	go runTableRetention(bgCtx, store, cfg.Storage.Retention, bgGuard)
	// SPEC-056: the seller marketplace starts only when enabled and its
	// startup checks pass; a failed check leaves it off (fail closed) and
	// the rest of the gateway serves.
	if cfg.SellerMarketplace.Enabled {
		sm, stopSeller, err := openSellerMarket(bgCtx, cfg, coordinatorClient, gatewayRouter.CloseDeletedSellers)
		if err != nil {
			slog.Error("CRITICAL seller marketplace startup check failed; seller API and routing stay off", "error", err)
			if repl.Role == rolePrimary {
				// The standby asking for it gets 404 and keeps copying the
				// gateway DB; the seller DB is copied again once it starts.
				slog.Error("replication primary: seller database not served", "db_path", cfg.SellerMarketplace.DBPath)
			}
		} else {
			if repl.Role == rolePrimary {
				src, err := startSource("seller", replDBs["seller"])
				if err != nil {
					slog.Error("replication primary: start failed", "error", err)
					stopSeller()
					exitCode = 1
					return
				}
				lifecycleMu.Lock()
				replSources["seller"] = src
				lifecycleMu.Unlock()
			}
			gatewayRouter.SetSellerMarket(sm)
			gatewayRouter.StartSellerReportWorker(bgCtx, sm)
			lifecycleMu.Lock()
			activeSellerStop = func() {
				gatewayRouter.DrainSellerReports(sm, sellerReportDrain)
				stopSeller()
			}
			lifecycleMu.Unlock()
			defer closeSeller()
			slog.Info("seller marketplace enabled", "db_path", cfg.SellerMarketplace.DBPath, "egress_proxy", cfg.SellerMarketplace.ProxyURL != "")
		}
	}
	// The periodic settlement loops share a clock and tick a third of the
	// shorter interval apart, so their database work does not start together
	// when the intervals are equal or multiples of each other.
	loopBase := time.Now()
	reconcileInterval := time.Duration(cfg.Settlement.ReconcileIntervalSeconds) * time.Second
	recoveryInterval := time.Duration(cfg.Settlement.JournalRecoveryIntervalSeconds) * time.Second
	loopStep := min(reconcileInterval, recoveryInterval) / 3
	// #763: drain whatever the previous process left unsealed BEFORE
	// listening, then keep draining on a ticker. Startup alone is not
	// enough — the H7 failure is a logical double-failure inside a running
	// process, which nothing would ever restart the gateway to fix.
	if cfg.Settlement.JournalEnabled {
		recoverCtx, cancel := context.WithTimeout(bgCtx, settlementJournalRecoveryTimeout)
		summary, err := gatewayRouter.RecoverSettlementJournalStartup(recoverCtx, cfg.Settlement.JournalRecoveryBatchLimit)
		cancel()
		if err != nil {
			// CRITICAL but not fatal: refusing to serve because recovery
			// failed would turn a recoverable billing gap into an outage.
			slog.Error("CRITICAL gateway settlement journal startup recovery failed; serving anyway",
				"error", err)
		} else if summary.Scanned > 0 || summary.Unsealed > 0 || summary.Malformed > 0 {
			slog.Info("gateway settlement journal startup recovery completed",
				"scanned", summary.Scanned,
				"recovered", summary.Recovered,
				"quarantined", summary.Quarantined,
				"skipped", summary.Skipped,
				"errors", summary.Errors,
				"unsealed", summary.Unsealed,
				"malformed", summary.Malformed,
			)
		}
		go runSettlementJournalRecovery(bgCtx, gatewayRouter,
			recoveryInterval, loopPhase{base: loopBase},
			cfg.Settlement.JournalRecoveryBatchLimit,
			settlementJournalRecoveryTimeout,
			bgGuard,
		)
	}
	if adopter != nil {
		// After this gateway's own journal, before it listens: one bounded
		// pass over an adopted mirror, then the background loop.
		adopter.rec = gatewayRouter
		adopter.startup(bgCtx)
		go adopter.run(bgCtx, recoveryInterval, bgGuard)
	}
	if cfg.Settlement.ReconcileEnabled {
		go runSettlementReconciler(bgCtx, gatewayRouter,
			reconcileInterval, loopPhase{base: loopBase, offset: loopStep},
			cfg.Settlement.ReconcileBatchLimit,
			time.Duration(cfg.Settlement.ReconcileRequestTimeoutSeconds)*time.Second,
			bgGuard,
		)
	}
	// #2268: after journal recovery and before the listener, so this process
	// has admitted nothing and journaled settlements land first.
	releaseOrphanedReservations(bgCtx, store, bootedAt)
	if answers != nil {
		if err := releaseGonePeer(bgCtx, store, replDBs[mainDatabase]); err != nil {
			slog.Warn("replication: the reservations of the former primary could not be released; they end at expiry", "error", err)
		}
	}
	// Blue/green: adopt the leftovers of any provably dead peer instance
	// before listening, then keep checking (a peer that drains after this
	// process starts is adopted once it exits).
	sweeper := peerSweeper{
		self:           opts.Instance,
		journalBase:    cfg.SettlementJournalDir(),
		recoverJournal: cfg.Settlement.JournalEnabled,
		limit:          cfg.Settlement.JournalRecoveryBatchLimit,
		timeout:        peerSweepTimeout,
		openJournal:    func(dir string) (*journal.Journal, error) { return openPeerSettlementJournal(cfg, dir) },
		recoverer:      gatewayRouter,
		releaser:       store,
		now:            time.Now,
		observe:        gatewayRouter.RecordPeerSweep,
	}
	sweeper.sweepDeadPeers(bgCtx)
	go runPeerSweeper(bgCtx, sweeper, recoveryInterval, loopPhase{base: loopBase, offset: 2 * loopStep}, bgGuard)
	// SPEC-006-R033: advance open video jobs (this gateway's and, once their
	// lease lapses, a stopped peer's) until shutdown.
	go gatewayRouter.RunVideoPoller(bgCtx)
	// SPEC-006 §5.16: finish started account deletions.
	go gatewayRouter.RunAccountDeletionWorker(bgCtx, time.Minute)
	// Daily quota-refill email (malibu-core#208); returns at once unless
	// notifications.enabled is true.
	go gatewayRouter.RunQuotaRefillNotifier(bgCtx)
	// 2-hour zero-usage Unlimited Plan trial setup email; returns at once
	// unless notifications.enabled is true and not disabled.
	go gatewayRouter.RunUnlimitedTrialNudgeNotifier(bgCtx)
	// Reminder before a non-renewing Unlimited period ends; same conditions.
	go gatewayRouter.RunUnlimitedRenewalReminder(bgCtx)
	// Tip for subscribers with long slow-lane waits; same conditions.
	go gatewayRouter.RunUnlimitedLongWaitTip(bgCtx)
	// Transactional payment confirmation emails; returns at once unless
	// notifications.enabled is true and payment_emails_disabled is false.
	go gatewayRouter.RunPaymentEmailNotifier(bgCtx)
	// Notice that Malibu does not renew a plan; returns at once unless
	// notifications.enabled is true and plan_non_renewal_disabled is false.
	go gatewayRouter.RunPlanNonRenewalNotifier(bgCtx)
	// Notice that a Pass was slowed because of nonstop use; returns at once
	// unless notifications.enabled is true and pass_nonstop_disabled is false.
	go gatewayRouter.RunPassNonstopNotifier(bgCtx)
	// Emails about the Pass waitlist; returns at once unless
	// notifications.enabled is true and pass_waitlist_disabled is false.
	go gatewayRouter.RunPassWaitlistNotifier(bgCtx)
	// Sends the sign-in hashes of accounts banned from subscriptions; returns at
	// once unless features.subscription_ban_matching_enabled is true.
	go gatewayRouter.RunSubscriptionBanSignIns(bgCtx)
	// SPEC-022 R-8.7: the stale-hold age-out starts only after startup
	// journal recovery and the dead-peer sweep, so a journaled settlement
	// lands before its hold can be aged out.
	go runStaleSettlementHoldAgeOut(bgCtx, gatewayRouter, time.Duration(cfg.Quotas.ReaperIntervalHours)*time.Hour,
		time.Duration(cfg.Quotas.StaleSettlementHoldGraceHours)*time.Hour, bgGuard)
	if cfg.RouterBackend.Enabled && cfg.RouterBackend.SnapshotPath != "" {
		st, err := gatewayRouter.ReloadRouterBackendSnapshot(false)
		if err != nil {
			slog.Error("initial router_backend snapshot verification failed", "path", cfg.RouterBackend.SnapshotPath, "error", err)
			exitCode = 1
			return
		}
		slog.Info("router_backend signed snapshot loaded", "version", st.SnapshotVersion, "sha256", st.SnapshotSHA256, "models", st.ModelsCount)
		go runRouterSnapshotSIGHUP(bgCtx, gatewayRouter)
		if cfg.RouterBackend.SnapshotPollSeconds > 0 {
			go runRouterSnapshotPoller(bgCtx, gatewayRouter, time.Duration(cfg.RouterBackend.SnapshotPollSeconds)*time.Second)
		}
	}
	if cfg.RouterBackend.Enabled && cfg.RouterBackend.Discovery.Enabled {
		if added, err := gatewayRouter.RefreshRouterBackendDiscovery(bgCtx); err != nil {
			slog.Warn("initial router_backend discovery refresh failed; serving configured routes", "error", err)
		} else {
			slog.Info("router_backend discovery initialized", "discovered_models", added)
		}
		poll := time.Duration(cfg.RouterBackend.Discovery.PollSeconds) * time.Second
		if poll <= 0 {
			poll = 60 * time.Second
		}
		if poll < 5*time.Second {
			poll = 5 * time.Second
		}
		go runRouterDiscoveryPoller(bgCtx, gatewayRouter, poll)
	}
	if cfg.RuntimePolicy.Enabled {
		go gatewayRouter.RunRuntimePolicyPoller(bgCtx)
	}
	buyerHandler := withWriteStallDeadline(gatewayRouter.Handler(), writeStall)
	var serving atomic.Bool // set once buyers are served
	if repl.Role == rolePrimary {
		statusFn := func() replica.PeerStatus {
			pending, err := gatewayRouter.HandoffJournalPending()
			if err != nil {
				pending = -1
			}
			gens := make(map[string]string, len(replSources))
			for name, src := range replSources {
				gens[name] = src.Identity().String()
			}
			return replica.PeerStatus{
				Role:           replica.PeerRolePrimary,
				Fenced:         gatewayRouter.ReplicationFenceDrained(),
				InFlight:       gatewayRouter.HandoffInFlight(),
				JournalPending: pending,
				Generations:    gens,
				Answers:        answersContract(repl),
				Serving:        repl.Auto && serving.Load() && !gatewayRouter.NotReady() && !gatewayRouter.ReplicationFenced(),
			}
		}
		var forward, peerAnswers http.Handler
		if repl.Auto {
			forward = gatewayRouter.PeerForwardHandler(buyerHandler, serving.Load)
			peerAnswers = peerAnswersHandler(gatewayRouter, store, pairOwner, pairDatabase, serving.Load)
		}
		peerServer, err := startPeerServerWithStatus(repl, replSources, statusFn, forward, peerAnswers, peerJournalSource(repl, settlementJournal), sortedMapKeys(replDBs)...)
		if err != nil {
			slog.Error("replication primary: start peer listener failed", "error", err)
			exitCode = 1
			return
		}
		lifecycleMu.Lock()
		activePeerServer = peerServer
		lifecycleMu.Unlock()
		// Closed after the HTTP drain (defer order): a pass cut by the close
		// rolls back on the standby, and the next primary serves the next.
		defer closePeerServer()
	}
	if start != nil {
		// Starting took a while. The peer listener is up, so from here on a
		// peer that is asked to unfence sees this primary; one that did so
		// before is seen here.
		if reason, err := start.evaluate(ctx, 1); err != nil || reason != "" {
			slog.Error("CRITICAL replication: the peer serves or cannot be judged; not opening for buyers", "reason", reason, "error", err)
			exitCode = 1
			return
		}
	}
	serving.Store(true)
	httpServer := newHTTPServer(opts.listenAddress(cfg), buyerHandler)
	var listenFailed atomic.Bool
	go func() {
		slog.Info("gateway listening", "address", opts.listenAddress(cfg), "instance", instance.Label(opts.Instance))
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("gateway listen failed", "error", err)
			listenFailed.Store(true)
			stop()
		}
	}()

	waitForShutdownSignal(ctx, stop)
	// A SIGHUP (router snapshot reload) reaching a draining process must not
	// kill it: the reload loop has stopped, and SIGHUP's default action
	// would cut every live stream.
	signal.Ignore(syscall.SIGHUP)
	// Readiness first: /readyz answers 503 from here on. With a pre-drain
	// delay the listener stays open and new requests are still served while
	// a health gate in front moves traffic away; a second SIGTERM/SIGINT
	// ends the process at once (default handling is restored above).
	gatewayRouter.MarkNotReady()
	gatewayRouter.EndSwitchHold()
	if !listenFailed.Load() && !gatewayRouter.ReplicationDemotingOrDemoted() {
		// Nothing to keep serving when the listener never came up or demote-reset
		// already closed stores and wiped primary databases.
		preDrainWait(opts.PreDrain, time.Sleep)
	}
	gatewayRouter.StopBackgroundLoops()
	// Image jobs run detached from their connections; end them inside the
	// drain so no hold is left open by the restart (SPEC-006-R032 item 5).
	gatewayRouter.BeginImageDrain(opts.ShutdownDrain)
	gatewayRouter.BeginRoutedSlotDrain()
	// Background loops have already stopped (they all watch ctx); only the
	// HTTP drain remains, so live streams finish and settle.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), opts.ShutdownDrain)
	drainHTTPServer(httpServer, opts.ShutdownDrain)
	if repl.Role == rolePrimary {
		// Forwarded requests came over the peer listener, which closes after
		// this, as do the journal and the stores. Same budget.
		gatewayRouter.DrainBuyerRequests(drainCtx)
		lifecycleMu.Lock()
		peerGrace = peerGraceLeft(drainCtx)
		lifecycleMu.Unlock()
	}
	drainCancel()
	postDrainCtx, postDrainCancel := context.WithTimeout(context.Background(), postHTTPDrain)
	var postDrainWG sync.WaitGroup
	postDrainWG.Add(3)
	go func() {
		defer postDrainWG.Done()
		gatewayRouter.DrainRealtimeSessions(postDrainCtx)
	}()
	go func() {
		defer postDrainWG.Done()
		gatewayRouter.DrainDemandTelemetry(postDrainCtx)
	}()
	go func() {
		defer postDrainWG.Done()
		gatewayRouter.DrainSupportBackground(postDrainCtx)
	}()
	postDrainWG.Wait()
	postDrainCancel()
	slog.Info("gateway shutdown complete")
}

// gracefulShutdownTimeout is the DEFAULT SIGTERM drain (override with
// -shutdown-drain-seconds / MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS, up to
// maxShutdownDrain for blue/green colors). It bounds the drain: the listener closes at
// once (new buyer connections are refused before any reservation exists)
// and requests already in flight, streams included, get this long to finish
// and settle. It must stay below the unit's TimeoutStopSec (45 s) so
// systemd never SIGKILLs a draining gateway
// (TestGracefulShutdownFitsTheSystemdStopTimeout). A deploy restart
// (`systemctl restart`, KillSignal=SIGTERM) takes this path.
const gracefulShutdownTimeout = 40 * time.Second

// postHTTPDrain bounds the concurrent demand-telemetry and support-background
// drain run right after the HTTP drain (stop budgets count it).
const postHTTPDrain = 3 * time.Second

// sellerReportDrain bounds the deferred seller-report drain, which runs after
// the HTTP drain; stop budgets count it (TestShutdownSequenceFitsEveryStopGrace).
const sellerReportDrain = 25 * time.Second

// preDrainWait keeps the process serving for the pre-drain delay after
// readiness has flipped. Every loop that watches the signal context (for
// example journal recovery, the reconciler, the reaper, the peer sweeper,
// the video poller, the policy, snapshot and discovery pollers and the
// seller report worker) has already stopped, as they have during the HTTP
// drain that follows, so this delay must stay short (maxPreDrain).
func preDrainWait(d time.Duration, sleep func(time.Duration)) {
	if d <= 0 {
		return
	}
	slog.Info("gateway pre-drain: not ready, still serving", "pre_drain", d.String())
	sleep(d)
}

// waitForShutdownSignal blocks until the first SIGINT/SIGTERM and then
// restores default signal handling, so a second signal during the drain
// terminates the process at once instead of being swallowed.
func waitForShutdownSignal(ctx context.Context, stop context.CancelFunc) {
	<-ctx.Done()
	stop()
}

func runRouterSnapshotSIGHUP(ctx context.Context, srv *router.Server) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	for {
		select {
		case <-ctx.Done():
			// Not signal.Stop: that restores SIGHUP's default (terminate)
			// for the rest of the shutdown drain.
			signal.Ignore(syscall.SIGHUP)
			return
		case <-ch:
			st, err := srv.ReloadRouterBackendSnapshot(false)
			if err != nil {
				slog.Warn("SIGHUP router_backend snapshot reload rejected; keeping active snapshot", "error", err)
			} else {
				slog.Info("SIGHUP router_backend snapshot reloaded", "version", st.SnapshotVersion, "sha256", st.SnapshotSHA256, "models", st.ModelsCount)
			}
		}
	}
}

func runRouterSnapshotPoller(ctx context.Context, srv *router.Server, interval time.Duration) {
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := srv.ReloadRouterBackendSnapshot(false); err != nil {
				slog.Warn("router_backend snapshot poll failed; keeping active snapshot", "error", err)
			}
		}
	}
}

func runRouterDiscoveryPoller(ctx context.Context, srv *router.Server, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := srv.RefreshRouterBackendDiscovery(ctx); err != nil {
				slog.Warn("router_backend discovery poll failed; keeping active routes", "error", err)
			}
		}
	}
}

// drainHTTPServer stops accepting connections and waits, up to timeout, for
// in-flight requests to complete.
func drainHTTPServer(srv *http.Server, timeout time.Duration) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("gateway shutdown did not drain every in-flight request", "error", err, "drain_timeout", timeout.String())
	}
}

// newCoordinatorClient builds the coordinator-facing HTTP client.
//
// Client.Timeout is deliberately ZERO. Pre-#760 it was
// coordinator_request_seconds, which made it a SECOND flat wall — one that
// covers body reads, so it cut a healthy streaming generation at 300s no
// matter what the request context allowed. The router's per-phase deadlines
// (internal/router/request_deadlines.go) are the only request-level clock now;
// leaving Client.Timeout set would silently override them and make the
// decomposition a production no-op (the router tests inject a Timeout-less
// client, so they cannot see this wall — hence this function exists to be
// tested directly).
//
// The transport keeps two bounded budgets:
//   - dial + TLS handshake = coordinator_connect_seconds. A hung TCP/TLS
//     handshake is never legitimate work, so it fails fast.
//   - ResponseHeaderTimeout = coordinator_header_timeout_seconds, UNCHANGED.
//     It must NOT be lowered to the connect budget: neither non-streaming
//     (full-buffer) nor streaming (post-#92: first commit-worthy SSE event)
//     coordinator responses commit headers before provider work completes,
//     and shortening it reintroduces the #92 / #171 regression where a
//     slow-but-valid inference false-failed as coordinator_unavailable.
//
// With coordinator.client_cert_pem / client_key_pem set, the transport also
// presents that client certificate (mTLS; TLS 1.2 minimum, system roots for
// the server certificate). Unset, the transport is unchanged.
func newCoordinatorClient(cfg config.Config) (*http.Client, error) {
	tlsCfg, err := cfg.Coordinator.TLSClientConfig()
	if err != nil {
		return nil, err
	}
	return newCoordinatorClientTLS(cfg, tlsCfg), nil
}

// newCoordinatorClientTLS is newCoordinatorClient with the TLS client
// configuration already parsed (nil: none configured).
func newCoordinatorClientTLS(cfg config.Config, tlsCfg *tls.Config) *http.Client {
	transport := outbound.NewTransport()
	if tlsCfg != nil {
		// A copy per transport: net/http writes NextProtos into it.
		transport.TLSClientConfig = tlsCfg.Clone()
	}
	transport.ResponseHeaderTimeout = cfg.CoordinatorHeaderTimeout()
	connect := cfg.CoordinatorConnectTimeout()
	transport.DialContext = (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = connect
	retrying := newCoordinatorRetryTransport(transport, cfg.Coordinator.BuyerURL, cfg.Coordinator.OperatorURL)
	return &http.Client{Timeout: 0, Transport: retrying}
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// openSettlementJournal builds the real #763 journal from config. It is a
// named function so TestOpenSettlementJournal* can drive the same code path
// production does (the wiring, not a re-implementation of it).
func openSettlementJournal(cfg config.Config) (*journal.Journal, error) {
	return openSettlementJournalAt(cfg, cfg.SettlementJournalDir())
}

// openPeerSettlementJournal opens a dead peer instance's journal for
// adoption: seals and quarantines this process writes there go to
// adopter-tagged segments (journal.IsAdopterSegment). inherited names the
// adopter segments that came with the journal
// (journal.Options.InheritedAdopterSegments).
func openPeerSettlementJournal(cfg config.Config, dir string, inherited ...string) (*journal.Journal, error) {
	return journal.Open(journal.Options{
		Dir:                      dir,
		Fsync:                    cfg.Settlement.JournalFsync,
		SegmentMaxBytes:          cfg.Settlement.JournalSegmentMaxBytes,
		MaxTotalBytes:            cfg.Settlement.JournalMaxTotalBytes,
		Adopter:                  true,
		InheritedAdopterSegments: inherited,
	})
}

// openSettlementJournalAt opens the journal in dir (an instance's directory,
// see instance.JournalDir) with cfg's journal options.
func openSettlementJournalAt(cfg config.Config, dir string) (*journal.Journal, error) {
	return journal.Open(journal.Options{
		Dir:             dir,
		Fsync:           cfg.Settlement.JournalFsync,
		SegmentMaxBytes: cfg.Settlement.JournalSegmentMaxBytes,
		MaxTotalBytes:   cfg.Settlement.JournalMaxTotalBytes,
	})
}

// newGatewayRouter assembles the production router. Extracted from main so
// TestGatewayRouterCarriesSettlementJournal can assert that the real journal
// actually reaches the Server — a nil/discard journal here would disable
// settlement durability with no other visible symptom.
func newGatewayRouter(
	cfg config.Config,
	store router.Store,
	readStore router.ReadStore,
	oauth auth.OAuthProvider,
	coordinatorClient *http.Client,
	settlementJournal router.SettlementJournal,
	extra ...router.Option,
) *router.Server {
	opts := []router.Option{
		router.WithHTTPClient(coordinatorClient),
		router.WithVersion(version),
		router.WithReadStore(readStore),
		router.WithSettlementJournal(settlementJournal),
		router.WithDemandTelemetryRetention(time.Duration(cfg.Storage.DemandRetentionHours) * time.Hour),
		router.WithBuyerHoldAtStart(os.Getenv(router.BuyerHoldStartEnv) == "1"),
		// Routed and media billing calls to the coordinator get the same
		// dial-failure retry budget as the main coordinator client.
		router.WithCoordinatorBillingTransportWrapper(func(base http.RoundTripper) http.RoundTripper {
			tr := newCoordinatorRetryTransport(base, cfg.Coordinator.BuyerURL, cfg.Coordinator.OperatorURL)
			tr.fastFailAdmitWhenDown = cfg.RouterBackend.OfflineAdmit.Enabled
			return tr
		}),
	}
	return router.New(cfg, store, oauth, append(opts, extra...)...)
}

// settlementJournalRecoveryTimeout bounds one recovery pass (startup and
// periodic alike). Recovery shares the store's single write connection with
// the money path, so a pass that cannot finish promptly must yield rather
// than hold the connection.
const settlementJournalRecoveryTimeout = 30 * time.Second

type settlementJournalRecoverer interface {
	RecoverSettlementJournal(context.Context, int) (router.SettlementJournalRecoverySummary, error)
}

// runSettlementJournalRecovery is modeled on runSettlementReconciler but is a
// SEPARATE loop on purpose: the SPEC-022 reconciler round-trips the
// coordinator for reservations that are still held, while this pass only
// re-drives locally journaled effects — different failure modes, different
// cadence, and folding them together would make one stall the other.
func runSettlementJournalRecovery(ctx context.Context, recoverer settlementJournalRecoverer, interval time.Duration, phase loopPhase, limit int, requestTimeout time.Duration, guard ...func() (func(), bool)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if limit <= 0 {
		limit = 100
	}
	if requestTimeout <= 0 {
		requestTimeout = settlementJournalRecoveryTimeout
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	// drain is set by a pass that sealed routed offline records and left
	// some unsealed: the next pass runs settlementJournalDrainDelay after it
	// ends instead of a full interval, so an outage backlog drains at the
	// replay's own pace (recovery_max_per_second, which already spaces the
	// coordinator writes inside a pass) rather than half of it.
	var drain time.Duration
	recoverPass := func() {
		drain = 0
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		runCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		summary, err := recoverer.RecoverSettlementJournal(runCtx, limit)
		if err != nil {
			slog.Warn("gateway settlement journal recovery failed", "error", err)
			return
		}
		if summary.OfflinePending > 0 && summary.OfflineSettled > 0 {
			drain = min(settlementJournalDrainDelay, interval)
		}
		if summary.Scanned > 0 || summary.Errors > 0 || summary.Quarantined > 0 {
			slog.Info("gateway settlement journal recovery completed",
				"scanned", summary.Scanned,
				"recovered", summary.Recovered,
				"settled", summary.Settled,
				"usage_events", summary.UsageEvents,
				"quarantined", summary.Quarantined,
				"retried", summary.Retried,
				"skipped", summary.Skipped,
				"errors", summary.Errors,
				"pruned", summary.Pruned,
			)
		}
	}
	recoverPass()
	runEveryWithDrain(ctx, interval, phase, recoverPass, func() time.Duration { return drain })
}

// settlementJournalDrainDelay is the shortest pause between recovery passes
// while a routed offline backlog drains.
const settlementJournalDrainDelay = time.Second

type settlementReconciler interface {
	ReconcileSettlementHolds(context.Context, int) (router.SettlementReconcileSummary, error)
	CatchUpSettlementHolds(context.Context, int) (router.SettlementReconcileSummary, error)
}

func runSettlementReconciler(ctx context.Context, reconciler settlementReconciler, interval time.Duration, phase loopPhase, limit int, requestTimeout time.Duration, guard ...func() (func(), bool)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if limit <= 0 {
		limit = 100
	}
	if requestTimeout <= 0 {
		requestTimeout = 10 * time.Second
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	logSummary := func(summary router.SettlementReconcileSummary) {
		if summary.Scanned > 0 || summary.Errors > 0 {
			slog.Info("SPEC-022 settlement reconciler completed",
				"scanned", summary.Scanned,
				"verified", summary.Verified,
				"refunded", summary.Refunded,
				"held", summary.Held,
				"skipped", summary.Skipped,
				"errors", summary.Errors,
				"coordinator_404", summary.Coordinator404,
				"active_held_backlog", summary.ActiveHeldBacklog,
				"due_held_backlog", summary.DueHeldBacklog,
				"operator_review_held_backlog", summary.OperatorReviewHeldBacklog,
				"oldest_held_age_seconds", summary.OldestHeldAgeSeconds,
			)
		}
	}
	startupCatchup := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		summary, err := reconciler.CatchUpSettlementHolds(ctx, 500)
		if err != nil {
			slog.Warn("SPEC-022 settlement startup catch-up failed", "error", err)
			return
		}
		logSummary(summary)
	}
	reconcile := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		runCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		summary, err := reconciler.ReconcileSettlementHolds(runCtx, limit)
		if err != nil {
			slog.Warn("SPEC-022 settlement reconciler failed", "error", err)
			return
		}
		logSummary(summary)
	}
	go startupCatchup()
	runEvery(ctx, interval, phase, reconcile)
}

type orphanedReservationReleaser interface {
	ReleaseOrphanedReservations(ctx context.Context, bootedAt, now time.Time) (quota, concurrency int64, err error)
}

// releaseOrphanedReservations expires the active reservations a previous
// gateway process left behind (SPEC-006 §7.2). A request admitted while that
// process shut down otherwise stays active until the reaper's 24 h expiry,
// and the Pearl runtime drain counts it as in-flight the whole time (#2268).
// A failure is logged, not fatal: the reaper still reclaims the rows.
func releaseOrphanedReservations(ctx context.Context, store orphanedReservationReleaser, bootedAt time.Time) {
	quota, concurrency, err := store.ReleaseOrphanedReservations(ctx, bootedAt, time.Now().UTC())
	if err != nil {
		slog.Warn("orphaned reservation release failed; the reaper reclaims them at expiry", "error", err)
		return
	}
	if quota > 0 || concurrency > 0 {
		slog.Info("orphaned reservations from a previous gateway process released",
			"quota_reservations", quota, "concurrency_reservations", concurrency)
	}
}

// terminalReservationRetention is the threshold below which terminal-state
// quota_reservations rows carry no audit value (the usage_events row is
// the durable record) — M2-4 / PERF-1 Part B.
const terminalReservationRetention = 7 * 24 * time.Hour

// tableRetentionStartDelay holds the first retention pass back from
// process start, so it does not compete with startup and a colour switch.
var tableRetentionStartDelay = 5 * time.Minute

type tableRetentionStore interface {
	RetentionPass(context.Context, sqlite.RetentionOptions, time.Time) []sqlite.RetentionTableResult
	SetRetentionModes(sqlite.RetentionOptions)
}

// runTableRetention runs the usage_events / concurrency_reservations
// pruner (decision log Entry 77A) every interval. With both tables off it
// still runs, to keep the oldest-row and file-size metrics current.
func runTableRetention(ctx context.Context, store tableRetentionStore, cfg config.StorageRetentionConfig, guard ...func() (func(), bool)) {
	opts := sqlite.RetentionOptions{
		UsageEventsMode:             cfg.UsageEvents,
		ConcurrencyReservationsMode: cfg.ConcurrencyReservations,
		BatchSize:                   cfg.BatchSize,
		BatchPause:                  time.Duration(cfg.BatchPauseMillis) * time.Millisecond,
		MaxRowsPerPass:              int64(cfg.MaxRowsPerPass),
	}
	store.SetRetentionModes(opts)
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = time.Hour
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	pass := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		started := time.Now()
		for _, r := range store.RetentionPass(ctx, opts, time.Now().UTC()) {
			switch {
			case r.Err != nil && ctx.Err() == nil:
				slog.Warn("table retention pass failed", "table", r.Table, "mode", r.Mode, "deleted", r.Deleted, "error", r.Err)
			case r.Deleted > 0 || r.Eligible > 0:
				slog.Info("table retention pass", "table", r.Table, "mode", r.Mode, "deleted", r.Deleted,
					"eligible", r.Eligible, "elapsed_ms", time.Since(started).Milliseconds())
			}
		}
	}
	timer := time.NewTimer(tableRetentionStartDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			pass()
			timer.Reset(interval)
		}
	}
}

type reservationReaper interface {
	ReapExpiredReservations(context.Context, time.Time) (int64, error)
	DeleteTerminalQuotaReservations(context.Context, time.Time) (int64, error)
}

// staleSettlementHoldAger is the router's SPEC-022 R-8.7 stale-hold
// age-out, which asks the coordinator before each transition.
type staleSettlementHoldAger interface {
	AgeOutStaleSettlementHolds(ctx context.Context, grace time.Duration, after storage.StaleSettlementHoldCursor, limit int) (router.StaleSettlementHoldAgeOutSummary, error)
}

// staleSettlementHoldBatch bounds one age-out pass; a larger backlog drains
// over later passes, which resume after the last row the pass reached.
const staleSettlementHoldBatch = 500

// runStaleSettlementHoldAgeOut runs the SPEC-022 R-8.7 stale-hold age-out
// once at start and then every interval. A grace of 0 or a nil ager
// disables it.
func runStaleSettlementHoldAgeOut(ctx context.Context, ager staleSettlementHoldAger, interval, grace time.Duration, guard ...func() (func(), bool)) {
	if ager == nil || grace <= 0 {
		return
	}
	if interval <= 0 {
		interval = time.Hour
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	// cursor is where the next pass resumes; only this goroutine uses it.
	var cursor storage.StaleSettlementHoldCursor
	pass := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		summary, err := ager.AgeOutStaleSettlementHolds(ctx, grace, cursor, staleSettlementHoldBatch)
		if err != nil {
			slog.Warn("stale settlement hold age-out failed", "error", err)
			return
		}
		cursor = summary.Next
		if summary.Scanned > 0 {
			slog.Info("stale settlement hold age-out pass",
				"scanned", summary.Scanned, "checked", summary.Checked, "aged_out", summary.AgedOut,
				"skipped", summary.Skipped, "conflict", summary.Conflict, "errors", summary.Errors,
				"stopped", summary.Stopped, "grace_hours", int(grace.Hours()))
		}
	}
	pass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}

type oauthStatePruner interface {
	PruneExpiredOAuthState(context.Context, time.Time) (int64, error)
	PruneExpiredOAuthHandoffs(context.Context, time.Time) (int64, error)
}

// runOAuthStatePruner deletes expired oauth_states AND expired oauth_handoffs
// rows on a fixed cadence. Both tables are populated by /auth/github/*
// traffic and grow unbounded without this loop; handoffs additionally hold
// the recently-minted API key until consumed, so timely cleanup limits how
// long an unclaimed key sits in the DB after its 5-minute validity window.
// timedPrune runs one single-statement prune and reports it as a
// rate-limited sqlite_slow_step (operation name, duration, rows deleted).
func timedPrune(op string, prune func() (int64, error)) (int64, error) {
	began := time.Now()
	n, err := prune()
	rows := n
	if err != nil {
		rows = -1
	}
	sqlite.ObserveSlowStep(op, time.Since(began), rows)
	return n, err
}

func runOAuthStatePruner(ctx context.Context, store oauthStatePruner, interval time.Duration, guard ...func() (func(), bool)) {
	if interval <= 0 {
		interval = time.Minute
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	prune := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		now := time.Now().UTC()
		if deleted, err := timedPrune("prune_oauth_state", func() (int64, error) { return store.PruneExpiredOAuthState(ctx, now) }); err != nil {
			slog.Warn("oauth state prune failed", "error", err)
		} else if deleted > 0 {
			slog.Info("expired oauth states pruned", "count", deleted)
		}
		if deleted, err := timedPrune("prune_oauth_handoffs", func() (int64, error) { return store.PruneExpiredOAuthHandoffs(ctx, now) }); err != nil {
			slog.Warn("oauth handoff prune failed", "error", err)
		} else if deleted > 0 {
			slog.Info("expired oauth handoffs pruned", "count", deleted)
		}
		if devicePruner, ok := store.(interface {
			PruneExpiredDeviceAuthorizations(context.Context, time.Time) (int64, error)
		}); ok {
			if deleted, err := timedPrune("prune_device_authorizations", func() (int64, error) { return devicePruner.PruneExpiredDeviceAuthorizations(ctx, now) }); err != nil {
				slog.Warn("device authorization prune failed", "error", err)
			} else if deleted > 0 {
				slog.Info("expired device authorizations pruned", "count", deleted)
			}
		}
		if appAttestPruner, ok := store.(interface {
			PruneAppAttest(context.Context, time.Time) error
		}); ok {
			// SPEC-006-R046: used challenges past expiry, idle devices
			// (30 days) and daily counts (8 days).
			if err := appAttestPruner.PruneAppAttest(ctx, now); err != nil {
				slog.Warn("app attest prune failed", "error", err)
			}
		}
		if walletPruner, ok := store.(interface {
			PruneExpiredWalletAuthChallenges(context.Context, time.Time) (int64, error)
		}); ok {
			if deleted, err := timedPrune("prune_wallet_auth_challenges", func() (int64, error) { return walletPruner.PruneExpiredWalletAuthChallenges(ctx, now) }); err != nil {
				slog.Warn("wallet auth challenge prune failed", "error", err)
			} else if deleted > 0 {
				slog.Info("expired wallet auth challenges pruned", "count", deleted)
			}
		}
		if emailPruner, ok := store.(interface {
			PruneExpiredEmailAuthCodes(context.Context, time.Time) (int64, error)
		}); ok {
			if deleted, err := timedPrune("prune_email_auth_codes", func() (int64, error) { return emailPruner.PruneExpiredEmailAuthCodes(ctx, now) }); err != nil {
				slog.Warn("email auth code prune failed", "error", err)
			} else if deleted > 0 {
				slog.Info("expired email auth codes pruned", "count", deleted)
			}
		}
		if applePruner, ok := store.(interface {
			PruneExpiredAppleAuthNonces(context.Context, time.Time) (int64, error)
		}); ok {
			if deleted, err := timedPrune("prune_apple_auth_nonces", func() (int64, error) { return applePruner.PruneExpiredAppleAuthNonces(ctx, now) }); err != nil {
				slog.Warn("apple auth nonce prune failed", "error", err)
			} else if deleted > 0 {
				slog.Info("expired apple auth nonces pruned", "count", deleted)
			}
		}
	}
	prune()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			prune()
		}
	}
}

// reservationExpirySweepInterval is the cadence of the background sweep
// that expires active quota holds past expires_at for every account.
// Admission paths expire only the admitted account's holds (see
// ReserveQuota), so this sweep is what retires holds of accounts that send
// no further requests. With idx_quota_active_expires it reads only active
// rows.
const reservationExpirySweepInterval = time.Minute

// runReservationReaper expires stale quota holds every
// reservationExpirySweepInterval and prunes terminal rows past
// terminalReservationRetention every retentionInterval.
func runReservationReaper(ctx context.Context, store reservationReaper, retentionInterval time.Duration, guard ...func() (func(), bool)) {
	if retentionInterval <= 0 {
		retentionInterval = time.Hour
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	reap := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		n, err := store.ReapExpiredReservations(ctx, time.Now().UTC())
		if err != nil {
			slog.Warn("quota reservation reaper failed", "error", err)
		} else if n > 0 {
			slog.Info("expired quota reservations reaped", "count", n)
		}
	}
	prune := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		// M2-4 / PERF-1 Part B: prune terminal-state rows past the
		// retention window, in bounded batches. Only quota_reservations
		// is touched; concurrency_reservations has its own pruner
		// (runTableRetention).
		now := time.Now().UTC()
		deleted, err := store.DeleteTerminalQuotaReservations(ctx, now.Add(-terminalReservationRetention))
		if err != nil && ctx.Err() == nil {
			slog.Warn("quota reservation terminal-prune failed", "error", err, "deleted", deleted)
		} else if deleted > 0 {
			slog.Info("terminal quota reservations pruned", "count", deleted, "retention_hours", int(terminalReservationRetention.Hours()))
		}
	}
	reap()
	prune()
	expiryTicker := time.NewTicker(reservationExpirySweepInterval)
	defer expiryTicker.Stop()
	retentionTicker := time.NewTicker(retentionInterval)
	defer retentionTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expiryTicker.C:
			reap()
		case <-retentionTicker.C:
			prune()
		}
	}
}
