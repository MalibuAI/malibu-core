package billing

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
)

// SPEC-022 R-15 operator surface (#1793). GET reports a dry run (or, with
// ?report=last, the last run's report); POST .../run starts one run in the
// background. Both are operator-bearer only and admin rate limited. Runs
// refuse while billing.retention.enabled is false.
const (
	evidenceRetentionPath    = "/admin/ledger/settlement-evidence-retention"
	evidenceRetentionRunPath = "/admin/ledger/settlement-evidence-retention/run"
	// evidenceRetentionDryRunTimeout bounds a dry run served inline.
	evidenceRetentionDryRunTimeout = 2 * time.Minute
	// evidenceRetentionRunTimeout bounds a run started from the admin route.
	evidenceRetentionRunTimeout = 6 * time.Hour
)

func (h *handler) evidenceRetentionHandler(w http.ResponseWriter, r *http.Request) {
	if !auth.OperatorOnlyBearerMatches(r.Header, h.operatorKey) {
		writeError(w, http.StatusForbidden, "forbidden", "operator key required")
		return
	}
	if !h.allowAdminRequest(w) {
		return
	}
	opts, configured := h.store.evidenceRetentionOptions()
	if !configured {
		writeError(w, http.StatusServiceUnavailable, "retention_not_configured", "settlement evidence retention is not configured")
		return
	}
	switch {
	case r.URL.Path == evidenceRetentionPath && r.Method == http.MethodGet:
		if r.URL.Query().Get("report") == "last" {
			report, ok := h.store.LastEvidenceRetentionReport()
			if !ok {
				writeError(w, http.StatusNotFound, "not_found", "no retention run has completed in this process")
				return
			}
			writeJSON(w, http.StatusOK, report)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), evidenceRetentionDryRunTimeout)
		defer cancel()
		if r.URL.Query().Get("stage") == "unpayable" {
			// SPEC-022 R-15.13 preview: read-only, from ?after=<credit id>,
			// at most ?limit=<holds> (default and cap unpayablePreviewMaxHolds).
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 || limit > unpayablePreviewMaxHolds {
				limit = unpayablePreviewMaxHolds
			}
			report, err := h.store.PreviewUnpayableArchive(ctx, opts, max(after, 0), limit)
			if err != nil {
				h.log.Warn().Err(err).Msg("never-payable evidence archive preview failed")
				writeError(w, http.StatusInternalServerError, "retention_dry_run_failed", "never-payable evidence archive preview failed")
				return
			}
			writeJSON(w, http.StatusOK, report)
			return
		}
		report, err := h.store.DryRunEvidenceRetention(ctx, opts)
		if err != nil {
			h.log.Warn().Err(err).Msg("settlement evidence retention dry run failed")
			writeError(w, http.StatusInternalServerError, "retention_dry_run_failed", "settlement evidence retention dry run failed")
			return
		}
		writeJSON(w, http.StatusOK, report)
	case r.URL.Path == evidenceRetentionRunPath && r.Method == http.MethodPost:
		if !opts.Enabled {
			writeError(w, http.StatusConflict, "retention_disabled", "billing.retention.enabled is false")
			return
		}
		if !h.store.evidenceRetentionRun.TryLock() {
			writeError(w, http.StatusConflict, "retention_busy", ErrEvidenceRetentionBusy.Error())
			return
		}
		// Release the probe lock; RunEvidenceRetention takes it itself. A
		// concurrent starter that wins the gap gets ErrEvidenceRetentionBusy
		// in the background and logs it.
		h.store.evidenceRetentionRun.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), evidenceRetentionRunTimeout)
			defer cancel()
			report, err := h.store.RunEvidenceRetention(ctx, opts)
			logEvidenceRetention(h, report, err)
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "started", "report_path": evidenceRetentionPath + "?report=last"})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func logEvidenceRetention(h *handler, report EvidenceRetentionReport, err error) {
	event := h.log.Info()
	if err != nil {
		if errors.Is(err, ErrEvidenceRetentionBusy) {
			event = h.log.Warn()
		} else {
			event = h.log.Error().Err(err)
		}
	}
	event.Str("event", "settlement_evidence_retention").
		Str("status", report.Status).
		Int("eligible_requests", report.EligibleRequests).
		Int("deleted_requests", report.DeletedRequests).
		Str("stop_reason", report.StopReason).
		Int64("longest_write_hold_ms", report.LongestWriteHoldMS).
		Int("contended_batches", report.ContendedBatches).
		Int64("wal_wait_ms", report.WALWaitMS).
		Int("archives", report.Archives).
		Bool("backlog_drained", report.BacklogDrained).
		Int64("backlog_candidate_credits", report.BacklogCandidateCredits).
		Int64("held_requests", report.HeldRequests).
		Int64("watermark_credit_id", report.WatermarkCreditID).
		Int64("laps_completed", report.LapsCompleted).
		Int64("last_lap_eligible_requests", report.LastLapEligibleRequests).
		Int64("last_lap_overdue_requests", report.LastLapOverdueRequests).
		Str("last_lap_skipped", report.LastLapSkipSummary()).
		Str("auto_vacuum", report.AutoVacuumModes()).
		Int64("archive_id", report.ArchiveID).
		Str("archive_sha256", report.ArchiveSHA256).
		Msg("settlement evidence retention run finished")
	if u := report.Unpayable; u != nil {
		h.log.Info().Str("event", "settlement_evidence_unpayable_archive").
			Str("status", u.Status).
			Str("stop_reason", u.StopReason).
			Int("eligible_requests", u.EligibleRequests).
			Int("deleted_requests", u.DeletedRequests).
			Int("archives", u.Archives).
			Int64("pending_archive_id", u.PendingArchiveID).
			Int64("holds_cursor", u.HoldsCursor).
			Bool("walk_completed", u.WalkCompleted).
			Str("cutoff_utc", u.CutoffUTC).
			Msg("never-payable evidence archive finished")
	}
}
