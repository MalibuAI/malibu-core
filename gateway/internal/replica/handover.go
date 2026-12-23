package replica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// HandoverSuffix names the file next to a primary's main database that
// outlives a restart in the middle of a handoff. While it exists, a gateway
// with an automatic role does not serve buyers from its databases.
const HandoverSuffix = ".handover"

const (
	// HandoverFenced: the primary fenced for a handoff. Another gateway may
	// have been promoted since; an operator decides (unfence or demote-reset).
	HandoverFenced = "fenced"
	// HandoverSuperseded: a peer served a newer generation of these databases.
	// They are stale for good; only demote-reset clears it.
	HandoverSuperseded = "superseded"
	// HandoverConflict: at start, a peer was serving buyers already. An
	// operator decides which databases to keep (unfence or demote-reset).
	HandoverConflict = "conflict"
	// HandoverDemoting: demote-reset began to remove the databases. The next
	// start finishes the removal.
	HandoverDemoting = "demoting"
)

// DatabasesManifest.Role values. A source that predates the field sends none
// and is a primary. A held gateway has a primary's databases but does not
// serve them.
const (
	PeerRolePrimary = "primary"
	PeerRoleStandby = "standby"
	PeerRoleHeld    = "held"
	// PeerRolePromoting: a standby from the moment a promotion is asked for
	// until it is given up or the process is a primary.
	PeerRolePromoting = "promoting"
)

type handoverRecord struct {
	Version int    `json:"v"`
	State   string `json:"state"`
}

// ReadHandover returns the recorded state, or "" when there is no record. A
// record that cannot be read is an error, never "no record".
func ReadHandover(dbPath string) (string, error) {
	path := dbPath + HandoverSuffix
	raw, err := openAndReadRegular(path, maxMarkerFileBytes, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var r handoverRecord
	if err := json.Unmarshal(raw, &r); err != nil || r.Version != 1 {
		return "", fmt.Errorf("replica: unreadable handover record %s", path)
	}
	switch r.State {
	case HandoverFenced, HandoverSuperseded, HandoverConflict, HandoverDemoting:
		return r.State, nil
	}
	return "", fmt.Errorf("replica: unknown state in handover record %s", path)
}

// WriteHandover durably records state.
func WriteHandover(dbPath, state string) error {
	raw, err := json.Marshal(handoverRecord{Version: 1, State: state})
	if err != nil {
		return err
	}
	return writeFileAtomic(dbPath+HandoverSuffix, append(raw, '\n'))
}

// ClearHandover durably removes the record.
func ClearHandover(dbPath string) error {
	if err := os.Remove(dbPath + HandoverSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirNoFollow(filepath.Dir(dbPath))
}

// ParseGeneration splits an Identity.String value into its ID part and its
// generation.
func ParseGeneration(s string) (id string, generation uint64, err error) {
	id, gen, ok := strings.Cut(s, "/")
	if !ok || id == "" {
		return "", 0, fmt.Errorf("replica: malformed generation %q", s)
	}
	generation, err = strconv.ParseUint(gen, 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("replica: malformed generation %q", s)
	}
	return id, generation, nil
}
