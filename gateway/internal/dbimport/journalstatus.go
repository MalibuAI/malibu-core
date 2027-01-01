package dbimport

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// JournalStatus is the read-only view -journal-status prints.
type JournalStatus struct {
	Dir         string
	Present     bool
	Unsealed    int
	Quarantined int
	// Malformed lines and torn tails may hide an effect record, so they
	// also fail the check.
	Malformed int
	TornTails int
}

// Clean reports whether a database snapshot may be taken against this
// journal: nothing unsealed, nothing quarantined, nothing unreadable, and no
// torn tail (a crash mid-append: a gateway died with an effect in flight,
// and its recovery has not run since).
func (s JournalStatus) Clean() bool {
	return s.Unsealed == 0 && s.Quarantined == 0 && s.Malformed == 0 && s.TornTails == 0
}

// ReadJournalStatus scans dir without opening the journal: no instance
// lock, no directory creation or chmod, no segment writes, no seals.
func ReadJournalStatus(dir string) (JournalStatus, error) {
	status := JournalStatus{Dir: dir}
	info, err := os.Stat(dir)
	switch {
	case os.IsNotExist(err):
		return status, nil
	case err != nil:
		return status, err
	case !info.IsDir():
		return status, fmt.Errorf("%s is not a directory", dir)
	}
	status.Present = true
	scan, err := journal.ScanDir(dir)
	if err != nil {
		return status, err
	}
	status.Unsealed = len(scan.Unsealed)
	status.Quarantined = scan.Quarantined
	status.Malformed = scan.Malformed
	status.TornTails = scan.TornTails
	return status, nil
}

// PrintJournalStatus writes one line per directory.
func PrintJournalStatus(w io.Writer, s JournalStatus) {
	if !s.Present {
		fmt.Fprintf(w, "journal %s: absent unsealed=0 quarantined=0\n", s.Dir)
		return
	}
	fmt.Fprintf(w, "journal %s: unsealed=%d quarantined=%d malformed=%d torn_tails=%d\n",
		s.Dir, s.Unsealed, s.Quarantined, s.Malformed, s.TornTails)
}

// JournalMirrorStatus is the standby's settlement journal mirror beside a
// journal directory (replica.JournalMirrorDirName), with the adoption marker
// a promotion left in it: "pending", "blocked" or "".
type JournalMirrorStatus struct {
	JournalStatus
	Adoption string
}

// AdoptionPending reports a mirror whose effects a database snapshot would
// leave behind: its adoption has not finished, or it is blocked with effects
// unresolved. A standby's own mirror (no marker) never counts.
func (s JournalMirrorStatus) AdoptionPending() bool {
	switch s.Adoption {
	case "pending":
		return true
	case "blocked":
		return true // its sealed effects may still need a re-check
	}
	return false
}

// ReadJournalMirrorStatus scans the mirror beside journalDir, read-only.
func ReadJournalMirrorStatus(journalDir string) (JournalMirrorStatus, error) {
	return readJournalMirrorStatusAt(filepath.Join(filepath.Dir(filepath.Clean(journalDir)), replica.JournalMirrorDirName))
}

// ReadJournalHeldMirrorStatus scans the held mirror beside journalDir
// (replica.JournalMirrorHeldDir), read-only.
func ReadJournalHeldMirrorStatus(journalDir string) (JournalMirrorStatus, error) {
	return readJournalMirrorStatusAt(replica.JournalMirrorHeldDir(filepath.Join(filepath.Dir(filepath.Clean(journalDir)), replica.JournalMirrorDirName)))
}

func readJournalMirrorStatusAt(dir string) (JournalMirrorStatus, error) {
	st, err := ReadJournalStatus(dir)
	out := JournalMirrorStatus{JournalStatus: st}
	if err != nil || !st.Present {
		return out, err
	}
	for _, m := range []struct{ file, state string }{{replica.JournalAdoptPendingFile, "pending"}, {replica.JournalAdoptBlockedFile, "blocked"}} {
		if _, err := os.Lstat(filepath.Join(dir, m.file)); err == nil {
			out.Adoption = m.state
			break
		} else if !os.IsNotExist(err) {
			return out, err
		}
	}
	return out, nil
}

// PrintJournalMirrorStatus writes the mirror's line, when there is one.
func PrintJournalMirrorStatus(w io.Writer, s JournalMirrorStatus) {
	if !s.Present {
		return
	}
	adoption := s.Adoption
	if adoption == "" {
		adoption = "none"
	}
	fmt.Fprintf(w, "journal mirror %s: adoption=%s unsealed=%d quarantined=%d malformed=%d torn_tails=%d\n",
		s.Dir, adoption, s.Unsealed, s.Quarantined, s.Malformed, s.TornTails)
}
