package main

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/flop"
	"github.com/augstar/macprovider-coordinator/internal/genesis"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

func setupFlopService(ctx context.Context, billingReadDB *sql.DB, registry *pool.Registry, logger zerolog.Logger) (*flop.Service, func()) {
	var store flop.Store = flop.NewMemoryStore()
	cleanup := func() {}

	if dsn := strings.TrimSpace(os.Getenv("MALIBU_FLOP_CAMPAIGN_WRITER_DSN")); dsn != "" {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			logger.Warn().Err(err).Msg("flop campaign postgres open failed; falling back to in-memory store")
		} else {
			db.SetMaxOpenConns(8)
			db.SetMaxIdleConns(4)
			db.SetConnMaxLifetime(30 * time.Minute)
			pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = db.PingContext(pingCtx)
			cancel()
			if err != nil {
				logger.Warn().Err(err).Msg("flop campaign postgres ping failed; falling back to in-memory store")
				_ = db.Close()
			} else {
				store = flop.NewPGStore(db)
				cleanup = func() { _ = db.Close() }
				logger.Info().Msg("flop campaign postgres store connected as flop_campaign_writer")
			}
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
		BridgeProofSecret:     bridgeProofSecret,
		BillingReadDB:         billingReadDB,
		LiveSPEC022Providers:  liveSPEC022Fn,
		OnWarning: func(msg string, err error) {
			logger.Warn().Err(err).Msg(msg)
		},
	})
	return svc, cleanup
}

// withFlopCampaign mounts /internal/flop/* (SPEC-055) on the buyer internal server surface.
func withFlopCampaign(base http.Handler, cfg *config.Config, svc *flop.Service, logger zerolog.Logger) http.Handler {
	if svc == nil || cfg == nil {
		return base
	}
	handler := flop.NewHandler(svc, cfg.Auth.GatewayServiceToken, logger.With().Str("subsystem", "flop").Logger())
	mux := http.NewServeMux()
	mux.Handle(flop.InternalPrefix, handler)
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
