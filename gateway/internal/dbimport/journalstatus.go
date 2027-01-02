package dbimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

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

// Adoption states of a journal mirror, as -journal-status prints them.
const (
	MirrorAdoptionNone    = "none"
	MirrorAdoptionPending = "pending"
	MirrorAdoptionBlocked = "blocked"
)

// JournalMirrorStatus is the read-only view of a standby's mirror of a
// former primary's settlement journal (or of the copy held aside). Its
// counts are informational: a standby mirror of a serving primary always
// has effects in flight. What fails the check is a mirror that awaits
// adoption: its effects may be money that reached no database.
type JournalMirrorStatus struct {
	JournalStatus
	Held           bool
	Adoption       string
	Reason         string
	SourceDatabase string
}

// AwaitsAdoption reports whether the mirror carries an adoption marker or
// is held aside (the new primary loads a held mirror blocked).
func (s JournalMirrorStatus) AwaitsAdoption() bool {
	return s.Present && (s.Held || s.Adoption != MirrorAdoptionNone)
}

// ReadJournalMirrorStatus reads the mirror directory dir and its adoption
// marker, read-only like ReadJournalStatus.
func ReadJournalMirrorStatus(dir string) (JournalMirrorStatus, error) {
	return readJournalMirrorStatus(dir, false)
}

// ReadJournalHeldMirrorStatus reads the held copy of the mirror dir.
func ReadJournalHeldMirrorStatus(dir string) (JournalMirrorStatus, error) {
	return readJournalMirrorStatus(replica.JournalMirrorHeldDir(dir), true)
}

func readJournalMirrorStatus(dir string, held bool) (JournalMirrorStatus, error) {
	js, err := ReadJournalStatus(dir)
	s := JournalMirrorStatus{JournalStatus: js, Held: held, Adoption: MirrorAdoptionNone}
	if err != nil || !s.Present {
		return s, err
	}
	// Blocked wins over pending, as in the adopter.
	for _, m := range []struct{ file, state string }{
		{replica.JournalAdoptBlockedFile, MirrorAdoptionBlocked},
		{replica.JournalAdoptPendingFile, MirrorAdoptionPending},
	} {
		path := filepath.Join(dir, m.file)
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		s.Adoption, s.Reason = m.state, "marker_unreadable"
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
			return s, nil
		}
		var marker struct {
			Version        int    `json:"v"`
			Reason         string `json:"reason"`
			SourceDatabase string `json:"source_database"`
		}
		if readJSONNoChmod(path, 64<<10, &marker) && marker.Version == 1 {
			s.Reason, s.SourceDatabase = marker.Reason, marker.SourceDatabase
		}
		break
	}
	if held && s.Adoption == MirrorAdoptionNone {
		s.Adoption, s.Reason = MirrorAdoptionBlocked, "held_while_standby"
	}
	var src struct {
		DatabaseID string `json:"database_id"`
	}
	if s.SourceDatabase == "" && readJSONNoChmod(filepath.Join(dir, replica.JournalMirrorSourceFile), 1<<20, &src) {
		s.SourceDatabase = src.DatabaseID
	}
	return s, nil
}

// readJSONNoChmod decodes a regular file of at most limit bytes. Unlike the
// replica readers it never tightens the file's mode: the check writes
// nothing.
func readJSONNoChmod(path string, limit int64, v any) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > limit {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	return err == nil && int64(len(raw)) <= limit && json.Unmarshal(raw, v) == nil
}

// PrintJournalMirrorStatus writes one line for a mirror; an absent held
// copy prints nothing.
func PrintJournalMirrorStatus(w io.Writer, s JournalMirrorStatus) {
	name := "journal mirror"
	if s.Held {
		if !s.Present {
			return
		}
		name = "held journal mirror"
	}
	if !s.Present {
		fmt.Fprintf(w, "%s %s: absent\n", name, s.Dir)
		return
	}
	fmt.Fprintf(w, "%s %s: adoption=%s reason=%s source_database=%s unsealed=%d quarantined=%d\n",
		name, s.Dir, s.Adoption, s.Reason, s.SourceDatabase, s.Unsealed, s.Quarantined)
}
