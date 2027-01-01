package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// envJournalReplication turns on serving the settlement journal's durable
// bytes to the standby over the peer channel: "off" (the default) or "on".
// Only a primary serves; a standby that follows them comes later.
const envJournalReplication = "MACPROVIDER_GATEWAY_JOURNAL_REPLICATION"

// parseJournalReplication reads envJournalReplication. Empty is off; any value
// but off or on is refused at startup. on without a replication role is
// refused by resolveReplicationOptions.
func parseJournalReplication(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	}
	return false, fmt.Errorf("%s %q: must be off or on", envJournalReplication, strings.TrimSpace(raw))
}

// peerJournalSource is what the primary's peer listener serves of the
// journal: nil unless this gateway is the primary and
// envJournalReplication is on.
func peerJournalSource(o replicationOptions, j *journal.Journal) replica.JournalSource {
	if o.Role != rolePrimary || !o.JournalReplication || j == nil {
		return nil
	}
	return journalReplicationSource{j: j}
}

// journalReplicationSource adapts the journal's read-only replication view
// to replica.JournalSource.
type journalReplicationSource struct{ j *journal.Journal }

func (s journalReplicationSource) Segments() ([]replica.JournalSegment, error) {
	segs, err := s.j.ReplicationListing()
	if err != nil {
		return nil, mapJournalReplicationErr(err)
	}
	out := make([]replica.JournalSegment, 0, len(segs))
	for _, seg := range segs {
		out = append(out, replica.JournalSegment{Name: seg.Name, Size: seg.Size, ModTime: seg.ModTime.UTC()})
	}
	return out, nil
}

func (s journalReplicationSource) ReadDurable(name string, from, max int64) ([]byte, int64, error) {
	data, end, err := s.j.ReadDurable(name, from, max)
	return data, end, mapJournalReplicationErr(err)
}

func (s journalReplicationSource) DurablePrefixSHA256(name string, n int64) ([32]byte, int64, error) {
	sum, end, err := s.j.DurablePrefixSHA256(name, n)
	return sum, end, mapJournalReplicationErr(err)
}

func (s journalReplicationSource) DurableChanged() <-chan struct{} { return s.j.DurableChanged() }

func mapJournalReplicationErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, journal.ErrSegmentName):
		return fmt.Errorf("%w: %w", replica.ErrJournalName, err)
	case errors.Is(err, journal.ErrSegmentNotServed):
		return fmt.Errorf("%w: %w", replica.ErrJournalNotFound, err)
	case errors.Is(err, journal.ErrOffsetRange):
		return fmt.Errorf("%w: %w", replica.ErrJournalRange, err)
	case errors.Is(err, journal.ErrListingBusy):
		return fmt.Errorf("%w: %w", replica.ErrJournalBusy, err)
	}
	return err
}
