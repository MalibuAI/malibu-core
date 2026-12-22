package main

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

// The upstream client keeps the shared outbound pool settings, not Go's
// default of 2 idle connections per host.
func TestTEERouterUpstreamTransportPool(t *testing.T) {
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	router, err := newTEERouter(id, config{
		UpstreamBaseURL:             "http://127.0.0.1:1",
		AllowUnauthenticatedInbound: true,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := router.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("upstream transport is %T", router.client.Transport)
	}
	if tr.MaxIdleConnsPerHost != outbound.MaxIdleConnsPerHost || tr.MaxIdleConns != outbound.MaxIdleConns || tr.IdleConnTimeout != outbound.IdleConnTimeout {
		t.Fatalf("upstream pool = %d/%d/%s", tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
	if tr.ResponseHeaderTimeout <= 0 {
		t.Fatal("upstream header timeout lost")
	}
}
