package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// Answers that run while the automatic role changes sides end on the gateway
// where they began, and their store calls run on the new primary.

const (
	// heldFinishTimeout bounds one attempt of a held gateway to bring its
	// journal to the new primary, heldFinishWait one call of it.
	heldFinishTimeout = 60 * time.Second
	heldFinishWait    = 10 * time.Second
	heldFinishPause   = 5 * time.Second
	heldCloseTimeout  = 3 * time.Second
)

// recordPromotion prepares the record for a promotion of a standby. Without
// the final pass, and when the former primary does not answer either, nobody
// will say that its answers ended. peerGone reports that it wrote PeerGone.
func recordPromotion(ctx context.Context, o replicationOptions, dbPath string, finalPass bool) (peerGone bool, err error) {
	if finalPass {
		return false, replica.ClearPairOwner(dbPath)
	}
	peer, err := newPeerChecker(o)
	if err != nil {
		return false, err
	}
	view, err := peer.look(ctx, replica.Identity{}, false)
	for i := 1; i < peerCheckAttempts && err == nil && !view.Reachable; i++ {
		time.Sleep(peerCheckPause)
		view, err = peer.look(ctx, replica.Identity{}, false)
	}
	if err != nil || view.Reachable {
		slog.Warn("replication standby: promoting without the final pass although the peer answers; the reservations of its answers stay until they expire")
		return false, replica.ClearPairOwner(dbPath)
	}
	name, err := sqlite.NewPairOwner()
	if err != nil {
		return false, err
	}
	if err := replica.WritePairOwner(dbPath, replica.PairOwner{Name: name, PeerGone: true}); err != nil {
		return false, err
	}
	return true, nil
}

// releaseGonePeer releases the reservations of a former primary that is gone.
// It runs before this gateway serves.
func releaseGonePeer(ctx context.Context, store *sqlite.Store, dbPath string) error {
	owner, err := replica.ReadPairOwner(dbPath)
	if err != nil || !owner.PeerGone {
		return err
	}
	quota, concurrency, err := store.ReleaseOtherPairOwners(ctx, time.Now().UTC())
	if err != nil {
		return err
	}
	slog.Info("replication: the former primary is gone; the reservations of its answers are released", "quota_released", quota, "concurrency_released", concurrency)
	return replica.WritePairOwner(dbPath, replica.PairOwner{Name: owner.Name})
}

// ensurePairOwner returns this gateway's name on reservations, a new one when
// it serves these databases for the first time.
func ensurePairOwner(dbPath string) (string, error) {
	owner, err := replica.ReadPairOwner(dbPath)
	if err != nil {
		return "", err
	}
	if owner.Name != "" {
		if !sqlite.ValidPairOwner(owner.Name) {
			return "", fmt.Errorf("invalid owner %q in %s", owner.Name, dbPath+replica.PairOwnerSuffix)
		}
		if owner.Answers {
			// The handoff was given up; what it left is recovered as after any
			// restart.
			return owner.Name, replica.WritePairOwner(dbPath, replica.PairOwner{Name: owner.Name})
		}
		return owner.Name, nil
	}
	name, err := sqlite.NewPairOwner()
	if err != nil {
		return "", err
	}
	return name, replica.WritePairOwner(dbPath, replica.PairOwner{Name: name})
}

// newAnswerHandoff puts a handoff in front of store.
func newAnswerHandoff(o replicationOptions, store *sqlite.Store, owner string, local replica.Identity, wait, settleWait time.Duration) (*handoff.Handoff, string, error) {
	id, err := o.peerIdentity()
	if err != nil {
		return nil, "", err
	}
	database, _, err := replica.ParseGeneration(local.String())
	if err != nil {
		return nil, "", err
	}
	return handoff.New(store, handoff.NewClient(o.PeerURL, id.CallTransport(), owner, database), wait, settleWait), database, nil
}

// peerAnswersHandler runs the store calls of the former primary's answers.
func peerAnswersHandler(srv *router.Server, store *sqlite.Store, owner, database string, serving func() bool) http.Handler {
	return handoff.NewServer(store, handoff.ServerOptions{
		Owner: owner, Database: database, Seller: srv.PeerSellerWrites(),
		Enter: func() (func(), bool) {
			if !serving() || srv.NotReady() {
				return nil, false
			}
			return srv.EnterBackgroundWriter()
		},
	})
}

// answersContract is what this gateway announces to its peer.
func answersContract(o replicationOptions) string {
	if !o.Auto {
		return ""
	}
	return handoff.Contract
}

// finishHeldAnswers settles on the new primary what the answers of this
// gateway left in its journal when it stopped. Its own databases are stale and
// only read.
func finishHeldAnswers(ctx context.Context, cfg config.Config, repl replicationOptions, instanceName, dbPath string, local replica.Identity) (err error) {
	owner, err := replica.ReadPairOwner(dbPath)
	if err != nil {
		return err
	}
	if !owner.Answers {
		return nil
	}
	lock, journalDir, err := acquireInstance(cfg, instanceName)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	store, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	h, _, err := newAnswerHandoff(repl, store, owner.Name, local, heldFinishWait, heldFinishWait)
	if err != nil {
		return err
	}
	if err := h.Freeze(ctx); err != nil {
		return err
	}
	h.HandOver()
	journal, err := openSettlementJournalAt(cfg, journalDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, journal.Close()) }()
	coordinatorTLS, err := cfg.Coordinator.TLSClientConfig()
	if err != nil {
		return err
	}
	view := h.Store(store)
	srv := newGatewayRouter(cfg, view, view, nil, newCoordinatorClientTLS(cfg, coordinatorTLS), journal, router.WithCoordinatorTLSConfig(coordinatorTLS))
	defer func() {
		srv.StopBackgroundLoops()
		drainCtx, cancel := context.WithTimeout(context.Background(), heldCloseTimeout)
		defer cancel()
		srv.DrainDemandTelemetry(drainCtx)
	}()
	if err := srv.FinishAnswers(ctx, h, heldFinishTimeout); err != nil {
		return err
	}
	slog.Info("replication: the answers this gateway had when it stopped are settled on the new primary")
	return replica.WritePairOwner(dbPath, replica.PairOwner{Name: owner.Name})
}
