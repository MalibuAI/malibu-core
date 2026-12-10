//go:build !zdr_ramonly

package main

import "github.com/augstar/macprovider-ehbp"

// zdrRAMOnlyBuild reports whether this binary was built with the zdr_ramonly
// tag. Non-enclave builds keep --key-file support for proxy-boundary dev use.
const zdrRAMOnlyBuild = false

// loadPersistedIdentity loads (or creates, mode 0600) an EHBP identity from
// disk. It is compiled only into non-enclave builds; the zdr_ramonly build
// replaces it so ehbp.FromFile and os.WriteFile are never linked.
func loadPersistedIdentity(path string) (*ehbp.Identity, error) {
	return ehbp.FromFile(path)
}
