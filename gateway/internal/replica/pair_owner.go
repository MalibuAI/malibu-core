package replica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PairOwnerSuffix names the file next to a primary's main database with the
// name that this gateway puts on the reservations it admits. The databases of
// the pair are copies of each other, so the name cannot be kept in them.
const PairOwnerSuffix = ".pair-owner"

// PairOwner is the content of that file.
type PairOwner struct {
	Name string `json:"name"`
	// Answers: this gateway handed over while answers ran, and has not yet
	// said that they all ended.
	Answers bool `json:"answers,omitempty"`
	// PeerGone: this gateway was promoted without the former primary, whose
	// answers therefore ended with it.
	PeerGone bool `json:"peer_gone,omitempty"`
}

type pairOwnerRecord struct {
	Version int `json:"v"`
	PairOwner
}

// ReadPairOwner returns the recorded owner. Without a record Name is empty.
func ReadPairOwner(dbPath string) (PairOwner, error) {
	path := dbPath + PairOwnerSuffix
	raw, err := openAndReadRegular(path, maxMarkerFileBytes, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return PairOwner{}, nil
	}
	if err != nil {
		return PairOwner{}, err
	}
	var r pairOwnerRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return PairOwner{}, fmt.Errorf("replica: %s: %w", path, err)
	}
	if r.Version != 1 || r.Name == "" {
		return PairOwner{}, fmt.Errorf("replica: %s: unsupported record", path)
	}
	return r.PairOwner, nil
}

// WritePairOwner durably records owner.
func WritePairOwner(dbPath string, owner PairOwner) error {
	raw, err := json.Marshal(pairOwnerRecord{Version: 1, PairOwner: owner})
	if err != nil {
		return err
	}
	return writeFileAtomic(dbPath+PairOwnerSuffix, append(raw, '\n'))
}

// ClearPairOwner durably removes the record.
func ClearPairOwner(dbPath string) error {
	if err := os.Remove(dbPath + PairOwnerSuffix); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return syncDirNoFollow(filepath.Dir(dbPath))
}
