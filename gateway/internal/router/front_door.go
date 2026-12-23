package router

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// FrontDoorPath tells the supervisor of the public listener in front of this
// gateway whether to keep that listener open. The answer is always 200 with
// FrontDoorOpen or FrontDoorClosed as plain text. Only an explicit "closed"
// closes the listener: a gateway that is slow or down says nothing about who
// should serve. It opens again on /readyz, not on this answer. The path is
// internal: the public routes in front do not forward it.
const FrontDoorPath = "/internal/front-door"

const (
	FrontDoorOpen   = "open\n"
	FrontDoorClosed = "closed\n"

	// frontDoorCloseTimeout bounds the wait of demote-reset for the supervisor,
	// which asks once a second.
	frontDoorCloseTimeout = 5 * time.Second
	// frontDoorCloseGrace is the time from the answer to the closed listener.
	frontDoorCloseGrace = 500 * time.Millisecond
)

func (s *Server) handleFrontDoor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	closed := s.ReplicationDemotingOrDemoted()
	WriteFrontDoor(w, !closed)
	if closed && s.replicationFence.doorClosedSeen != nil {
		s.replicationFence.doorClosedOnce.Do(func() { close(s.replicationFence.doorClosedSeen) })
	}
}

// WriteFrontDoor writes a FrontDoorPath answer.
func WriteFrontDoor(w http.ResponseWriter, open bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	body := FrontDoorClosed
	if open {
		body = FrontDoorOpen
	}
	_, _ = w.Write([]byte(body))
}

// awaitFrontDoorClosed waits until the supervisor has read "closed" and had a
// moment to act on it, so no buyer connection reaches a gateway without its
// databases. Without a supervisor it gives up after frontDoorCloseTimeout.
func (s *Server) awaitFrontDoorClosed(ctx context.Context) {
	timer := time.NewTimer(frontDoorCloseTimeout)
	defer timer.Stop()
	select {
	case <-s.replicationFence.doorClosedSeen:
		time.Sleep(frontDoorCloseGrace)
	case <-timer.C:
		slog.Warn("replication demote-reset: nothing asked for the front door state; continuing", "waited", frontDoorCloseTimeout.String())
	case <-ctx.Done():
	}
}
