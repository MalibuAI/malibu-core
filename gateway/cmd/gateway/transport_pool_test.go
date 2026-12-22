package main

import (
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

// The coordinator client keeps the shared outbound pool settings, not Go's
// default of 2 idle connections per host.
func TestCoordinatorClientTransportPool(t *testing.T) {
	client, err := newCoordinatorClient(config.Default())
	if err != nil {
		t.Fatal(err)
	}
	tr := coordinatorBaseTransport(t, client)
	if tr.MaxIdleConnsPerHost != outbound.MaxIdleConnsPerHost || tr.MaxIdleConns != outbound.MaxIdleConns || tr.IdleConnTimeout != outbound.IdleConnTimeout {
		t.Fatalf("coordinator pool = %d/%d/%s", tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
}
