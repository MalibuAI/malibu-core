package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/flop"
	"github.com/augstar/macprovider-coordinator/internal/genesis"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

func setupFlopService(ctx context.Context, billingReadDB *sql.DB, registry *pool.Registry, logger zerolog.Logger) (*flop.Service, func()) {
	var store flop.Store = flop.NewMemoryStore()
	var (
		pgMu           sync.Mutex
		pgDB           *sql.DB
		pgClosed       bool
		reconnectStore func(context.Context) (flop.Store, error)
	)
	cleanup := func() {
		pgMu.Lock()
		pgClosed = true
		db := pgDB
		pgDB = nil
		pgMu.Unlock()
		if db != nil {
			_ = db.Close()
		}
	}
	storeUnavailable := false

	connectPG := func(cctx context.Context, dsn string) (*sql.DB, error) {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(8)
		db.SetMaxIdleConns(4)
		db.SetConnMaxLifetime(30 * time.Minute)
		pingCtx, cancel := context.WithTimeout(cctx, 5*time.Second)
		err = db.PingContext(pingCtx)
		cancel()
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		pgMu.Lock()
		if pgClosed {
			pgMu.Unlock()
			_ = db.Close()
			return nil, context.Canceled
		}
		if pgDB != nil {
			_ = pgDB.Close()
		}
		pgDB = db
		pgMu.Unlock()
		return db, nil
	}

	if dsn := strings.TrimSpace(os.Getenv("MALIBU_FLOP_CAMPAIGN_WRITER_DSN")); dsn != "" {
		storeUnavailable = true
		reconnectStore = func(rctx context.Context) (flop.Store, error) {
			db, err := connectPG(rctx, dsn)
			if err != nil {
				return nil, err
			}
			logger.Info().Msg("flop campaign postgres store reconnected as flop_campaign_writer")
			return flop.NewPGStore(db), nil
		}
		db, err := connectPG(ctx, dsn)
		if err != nil {
			logger.Warn().Err(err).Msg("flop campaign postgres connect failed; falling back to in-memory store (deletions fail closed until reconnect succeeds)")
		} else {
			store, storeUnavailable = flop.NewPGStore(db), false
			logger.Info().Msg("flop campaign postgres store connected as flop_campaign_writer")
		}
	}

	catalogURL := strings.TrimSpace(os.Getenv("MALIBU_FLOP_CATALOG_URL"))
	directoryURL := strings.TrimSpace(os.Getenv("MALIBU_FLOP_DIRECTORY_URL"))
	if directoryURL == "" {
		directoryURL = flop.DefaultDirectoryURL
	}
	meshMinersURL := strings.TrimSpace(os.Getenv("MALIBU_FLOP_MESH_MINERS_URL"))
	if meshMinersURL == "" {
		meshMinersURL = flop.DefaultFlopMeshMinersURL
	}
	meshNetworkMapURL := strings.TrimSpace(os.Getenv("MALIBU_FLOP_MESH_NETWORK_MAP_URL"))
	if meshNetworkMapURL == "" {
		meshNetworkMapURL = flop.DefaultFlopMeshNetworkMapURL
	}
	bridgeProofSecret := strings.TrimSpace(os.Getenv("MALIBU_FLOP_BRIDGE_PROOF_SECRET"))
	var liveSPEC022Fn func() map[string]bool
	if registry != nil {
		liveSPEC022Fn = func() map[string]bool {
			snap := registry.Snapshot()
			out := make(map[string]bool, len(snap))
			for _, p := range snap {
				if p.State == pool.StateUnavailable || p.State == pool.StateDraining || p.ComputeIntegritySuspended {
					continue
				}
				if p.AuthState != "" && p.AuthState != pool.AuthBearerValidated {
					continue
				}
				if len(p.ReceiptPubkey) == 32 || p.RelayBlindSettlementReceiptV1 {
					out[p.ProviderID] = true
				}
			}
			return out
		}
	}
	scoringPolicy := flop.DefaultScoringPolicy()
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MALIBU_FLOP_SCORING_MODE")), "strict") {
		scoringPolicy = flop.StrictScoringPolicy()
	}
	svc := flop.NewService(flop.Config{
		CatalogURL:            catalogURL,
		DirectoryURL:          directoryURL,
		FlopMeshMinersURL:     meshMinersURL,
		FlopMeshNetworkMapURL: meshNetworkMapURL,
		ScoringPolicy:         &scoringPolicy,
		ResolveDNS:            true,
		Store:                 store,
		StoreUnavailable:      storeUnavailable,
		ReconnectStore:        reconnectStore,
		BridgeProofSecret:     bridgeProofSecret,
		BillingReadDB:         billingReadDB,
		LiveSPEC022Providers:  liveSPEC022Fn,
		OnWarning: func(msg string, err error) {
			logger.Warn().Err(err).Msg(msg)
		},
	})
	return svc, cleanup
}

func isStrictLoopbackBindAddr(raw string) bool {
	ip, err := netip.ParseAddr(strings.TrimSpace(raw))
	return err == nil && ip.Unmap().IsLoopback()
}

func sameSecretConstantTime(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	da, db := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(da[:], db[:]) == 1
}

// withFlopCampaign mounts /internal/flop/* (SPEC-055); bridge-telemetry fails closed (404)
// unless an independent MALIBU_FLOP_TELEMETRY_TOKEN is set or MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK=true
// opts into loopback-only mode on listen.internal_port.
func withFlopCampaign(base http.Handler, cfg *config.Config, svc *flop.Service, logger zerolog.Logger) http.Handler {
	if svc == nil || cfg == nil {
		return base
	}
	subLog := logger.With().Str("subsystem", "flop").Logger()
	handler := flop.NewHandler(svc, cfg.Auth.GatewayServiceToken, subLog)
	telemetryToken := strings.TrimSpace(os.Getenv("MALIBU_FLOP_TELEMETRY_TOKEN"))
	proofSecret := strings.TrimSpace(os.Getenv("MALIBU_FLOP_BRIDGE_PROOF_SECRET"))
	allowLoopbackOptIn := strings.EqualFold(strings.TrimSpace(os.Getenv("MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK")), "true")
	loopbackInternalReady := cfg.Listen.InternalPort > 0 && isStrictLoopbackBindAddr(cfg.Listen.InternalBindAddress)

	telemetryEnabled := false
	requireDedicatedInternalListener := false
	switch {
	case telemetryToken != "" && proofSecret != "" && !sameSecretConstantTime(telemetryToken, proofSecret) && !sameSecretConstantTime(telemetryToken, cfg.Auth.GatewayServiceToken):
		handler.WithTelemetryServiceToken(telemetryToken)
		telemetryEnabled = true
	case telemetryToken == "" && allowLoopbackOptIn && proofSecret != "" && loopbackInternalReady:
		telemetryEnabled = true
		requireDedicatedInternalListener = true
	default:
		subLog.Warn().Bool("independent_token_set", telemetryToken != "").Bool("loopback_opt_in", allowLoopbackOptIn).Msg("flop bridge telemetry route disabled (fail-closed): set independent MALIBU_FLOP_TELEMETRY_TOKEN or explicit MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK=true on loopback listen.internal_port")
	}

	mounted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, flop.InternalPrefix) == "bridge-telemetry" {
			if !telemetryEnabled || (requireDedicatedInternalListener && !onGatewayInternalListener(r)) {
				writeInternalNotFound(w)
				return
			}
		}
		handler.ServeHTTP(w, r)
	})
	mux := http.NewServeMux()
	mux.Handle(flop.InternalPrefix, mounted)
	mux.Handle("/", base)
	return mux
}

type flopGenesisAdapter struct {
	svc *flop.Service
}

func newFlopGenesisAdapter(svc *flop.Service) genesis.FlopSnapshotter {
	if svc == nil {
		return nil
	}
	return &flopGenesisAdapter{svc: svc}
}

func (a *flopGenesisAdapter) UnifiedNodes() []genesis.FlopLeaderboardNode {
	if a == nil || a.svc == nil {
		return nil
	}
	snap, err := a.svc.Snapshot()
	if err != nil || snap == nil || len(snap.Miners) == 0 {
		return nil
	}
	out := make([]genesis.FlopLeaderboardNode, 0, len(snap.Miners))
	for _, m := range snap.Miners {
		out = append(out, genesis.FlopLeaderboardNode{
			SS58Address:      m.SS58Address,
			SS58Short:        m.SS58Short,
			Handle:           m.Handle,
			DisplayHandle:    m.DisplayHandle,
			XHandle:          m.XHandle,
			ClaimStatus:      m.ClaimStatus,
			Model:            m.Model,
			CapGflopsPerSec:  m.CapGflopsPerSec,
			SettledCount:     m.SettledCount,
			SettledGN:        m.SettledGN,
			Ready24h:         m.Ready24h,
			Live7d:           m.Live7d,
			SettleRate:       m.SettleRate,
			ActivePoints:     m.ActivePoints,
			TotalPoints:      m.TotalPoints,
			WeeklyPoints:     m.TotalPoints,
			ActiveTier:       m.ActiveTier,
			ActiveMultiplier: m.ActiveMultiplier,
			RankDelta24h:     m.RankDelta24h,
			EstimatedVRAMGB:  m.EstimatedVRAMGB,
			EstimatedTokS:    m.EstimatedTokS,
			SpeedEstimated:   m.SpeedEstimated,
			Online:           true,
		})
	}
	return out
}
