package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// Answers that run while a primary with the automatic role hands over go on
// here until they end. Their store calls wait while the databases are handed
// over and then run on the new primary (internal/storage/handoff).

// AnswerHandoff decides where the store calls of answers run.
type AnswerHandoff interface {
	// Freeze closes the local database for writes. New ones wait.
	Freeze(ctx context.Context) error
	// Thaw undoes Freeze. It fails after HandOver.
	Thaw(ctx context.Context) error
	// HandOver sends the calls to the peer from now on.
	HandOver()
	HandedOver() bool
	// Finish tells the peer that no answer runs here any more.
	Finish(ctx context.Context) error

	// The writes of an answer from a seller's offer; local runs them here.
	SellerSpend(ctx context.Context, local func(context.Context) error, offerID, keyFingerprint string, credits int64) error
	SellerSuccess(ctx context.Context, local func(context.Context) error, offerID string) error
	SellerFailure(ctx context.Context, local func(context.Context) error, offerID string, statusCode int, reason string) error
}

const (
	// answerFreezeTimeout bounds the wait for the writes that run at a freeze.
	answerFreezeTimeout = 10 * time.Second
	// demoteAnswerAfter: a demote-reset that takes longer answers 202 and goes
	// on by itself.
	demoteAnswerAfter = 20 * time.Second
	// answerDrainLimit is longer than any answer may run. The public listener
	// in front closes with the same grace period.
	answerDrainLimit = 3720 * time.Second
	// answerDrainRecovery is how often settlements that failed are driven again
	// while answers run.
	answerDrainRecovery = 30 * time.Second
	// answerFinishLimit bounds the settlement of what is left afterwards. Image
	// jobs run without their request, for up to 10 minutes.
	answerFinishLimit = 15 * time.Minute
)

// answerRequest reports a request that can go on after a handoff. The store
// calls that its handler makes are all in handoff.Answers.
func answerRequest(r *http.Request) bool {
	switch path := r.URL.Path; path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages",
		"/v1/images/generations", "/v1/images/edits",
		"/v1/audio/speech", "/v1/audio/transcriptions",
		"/v1/swarm/completions", "/v1/swarm/batch/completions",
		"/v1/videos":
		return true
	default:
		return strings.HasPrefix(path, "/v1/videos/")
	}
}

func (s *Server) freezeAnswers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, answerFreezeTimeout)
	defer cancel()
	return s.replicationFence.hooks.Answers.Freeze(ctx)
}

func (s *Server) thawAnswers() error {
	h := s.replicationFence.hooks.Answers
	if h == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), answerFreezeTimeout)
	defer cancel()
	if err := h.Thaw(ctx); err != nil {
		return err
	}
	s.replicationFence.carry.Store(false)
	return nil
}

// handOverAnswers: the peer serves these databases. That is for good, also when
// an unfence is just running, because it takes buyers' writes from here on.
func (s *Server) handOverAnswers() {
	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()
	if !s.answersGoOn() {
		return
	}
	s.replicationFence.hooks.Answers.HandOver()
	persist := s.replicationFence.hooks.PersistFence
	if persist == nil || !s.ReplicationFenced() || s.replicationFence.recorded || s.replicationFence.demoted {
		return // a refence records it
	}
	if err := persist(true, s.replicationFence.carry.Load()); err != nil {
		slog.Error("replication handoff: the takeover could not be recorded on disk", "error", err)
		return
	}
	s.replicationFence.recorded = true
}

// drainAnswersAndForwards refuses new forwards and waits until no request runs
// here any more, neither an answer nor one that the peer answers.
func (s *Server) drainAnswersAndForwards(ctx context.Context, limit time.Duration) {
	h := &s.switchHold
	h.mu.Lock()
	h.closing = true
	h.wakeLocked()
	forwards := h.forwards
	slog.Info("replication handoff: no new forwards", "running", forwards, "running_answers", s.replicationFence.answers.Load(),
		"held_total", h.total, "refused", h.refused, "forwarded", h.forwarded)
	h.mu.Unlock()
	start, recovered := time.Now(), time.Now()
	for forwards > 0 || s.InFlightBuyerRequests() > 0 {
		if time.Since(start) > limit {
			slog.Error("replication demote-reset: requests still run; continuing", "forwards", forwards, "running_answers", s.replicationFence.answers.Load(), "waited", limit.String())
			return
		}
		if s.answersGoOn() && time.Since(recovered) > answerDrainRecovery {
			if _, err := s.RecoverSettlementJournal(ctx, 0); err != nil {
				slog.Warn("replication demote-reset: settlement journal recovery failed", "error", err)
			}
			recovered = time.Now()
		}
		time.Sleep(fenceDrainPollInterval)
		h.mu.Lock()
		forwards = h.forwards
		h.mu.Unlock()
	}
	slog.Info("replication demote-reset: no request runs any more", "waited", time.Since(start).Round(time.Millisecond).String())
}

func (s *Server) answersGoOn() bool {
	return s.replicationFence.carry.Load() && s.replicationFence.hooks.Answers != nil
}

// finishAnswers brings everything that the answers left to the peer, and tells
// it that they ended.
func (s *Server) finishAnswers(ctx context.Context) error {
	if !s.answersGoOn() {
		return nil
	}
	err := s.FinishAnswers(ctx, s.replicationFence.hooks.Answers, answerFinishLimit)
	if errors.Is(err, errPeerNotTold) {
		// What is left of the reservations ends by its own expiry.
		slog.Warn("replication handoff: the reservations that are left stay until they expire", "error", err)
		return nil
	}
	return err
}

// FinishAnswers settles what is left in the settlement journal, on the peer's
// databases. No request runs here any more. It fails when the journal does not
// get empty within limit.
func (s *Server) FinishAnswers(ctx context.Context, h AnswerHandoff, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
		switch {
		case err != nil:
			return fmt.Errorf("scan the settlement journal: %w", err)
		case quarantined > 0 || malformed > 0:
			return fmt.Errorf("the settlement journal needs an operator: %d quarantined, %d malformed", quarantined, malformed)
		}
		if unsealed == 0 {
			if tornTails > 0 {
				slog.Warn("replication handoff: the settlement journal has a torn last record", "torn_tails", tornTails)
			}
			break
		}
		if _, err := s.RecoverSettlementJournalFenced(ctx, 0); err != nil {
			slog.Warn("replication handoff: settlement journal recovery failed", "error", err)
		}
		if unsealed, _, _, _, err = s.JournalStatus(); err == nil && unsealed == 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d settlements are left in the journal: %w", unsealed, ctx.Err())
		case <-time.After(fenceJournalRetryInterval):
		}
	}
	if err := errors.Join(s.FlushDemandTelemetry(ctx), s.FlushSellerRouting(ctx)); err != nil {
		slog.Warn("replication handoff: some telemetry was not written", "error", err)
	}
	if err := h.Finish(ctx); err != nil {
		return fmt.Errorf("%w: %w", errPeerNotTold, err)
	}
	return nil
}

// errPeerNotTold: everything is settled, but the peer still holds the
// reservations of answers that ended without a settlement.
var errPeerNotTold = errors.New("the peer was not told that all answers ended")

func (s *Server) recordSellerHealth(ctx context.Context, sr *sellerRouting, offerID string, ok bool, status int, reason string) error {
	h := s.replicationFence.hooks.Answers
	if ok {
		local := func(ctx context.Context) error { return sr.book.RecordSuccess(ctx, offerID) }
		if h == nil {
			return local(ctx)
		}
		return h.SellerSuccess(ctx, local, offerID)
	}
	local := func(ctx context.Context) error {
		_, err := sr.book.RecordFailure(ctx, offerID, status, reason)
		return err
	}
	if h == nil {
		return local(ctx)
	}
	return h.SellerFailure(ctx, local, offerID, status, reason)
}

func (s *Server) recordOfferSpend(ctx context.Context, sr *sellerRouting, o sellermarket.Offer, credits int64) error {
	local := func(ctx context.Context) error { return sr.book.RecordSpend(ctx, o.ID, credits) }
	h := s.replicationFence.hooks.Answers
	if h == nil {
		return local(ctx)
	}
	return h.SellerSpend(ctx, local, o.ID, o.KeyFingerprint, credits)
}

// PeerSellerWrites takes the seller marketplace writes of the peer's answers.
type PeerSellerWrites struct{ server *Server }

// PeerSellerWrites returns the target for handoff.SellerWrites.
func (s *Server) PeerSellerWrites() PeerSellerWrites { return PeerSellerWrites{server: s} }

var errNoSellerMarket = errors.New("the seller marketplace is off")

func (p PeerSellerWrites) book() (*sellermarket.OrderBook, error) {
	if p.server.routerBackend == nil {
		return nil, errNoSellerMarket
	}
	sr := p.server.routerBackend.sellerMarketplace()
	if sr == nil {
		return nil, errNoSellerMarket
	}
	return sr.book, nil
}

// SellerSpend charges the offer, and its key even if the offer is gone.
func (p PeerSellerWrites) SellerSpend(ctx context.Context, offerID, keyFingerprint string, credits int64) error {
	b, err := p.book()
	if err != nil {
		return err
	}
	return b.RecordOfferSpend(ctx, sellermarket.Offer{ID: offerID, KeyFingerprint: keyFingerprint}, credits)
}

func (p PeerSellerWrites) SellerSuccess(ctx context.Context, offerID string) error {
	b, err := p.book()
	if err != nil {
		return err
	}
	return b.RecordSuccess(ctx, offerID)
}

func (p PeerSellerWrites) SellerFailure(ctx context.Context, offerID string, statusCode int, reason string) error {
	b, err := p.book()
	if err != nil {
		return err
	}
	_, err = b.RecordFailure(ctx, offerID, statusCode, reason)
	return err
}
