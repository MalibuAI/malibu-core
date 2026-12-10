//go:build zdr_ramonly

package main

import (
	"errors"

	"github.com/augstar/macprovider-ehbp"
)

// zdrRAMOnlyBuild reports whether this binary was built with the zdr_ramonly
// tag. Enclave builds only ever generate HPKE keys in memory.
const zdrRAMOnlyBuild = true

// errKeyFileUnsupported is returned when --key-file / TEE_ROUTER_KEY_FILE is
// set on a zdr_ramonly enclave build. Failing closed keeps a misconfigured
// deployment from silently running with an ephemeral key it believes is
// persisted.
var errKeyFileUnsupported = errors.New("--key-file is not supported in zdr_ramonly builds; HPKE keys are RAM-only")

func loadPersistedIdentity(string) (*ehbp.Identity, error) {
	return nil, errKeyFileUnsupported
}
