package sqlite

// SQL of the quota-hold expiry sweeps, the wallet-session claim refund they
// run first, and the bounded retention deletes. Each statement is a static
// literal, one per scope, so tests can EXPLAIN exactly the text production
// runs and schema tooling can read it.
//
// Scope: the *Global statements cover every account (background sweep);
// the *Account statements take one more bound account_id and are what
// admission transactions run for the account being admitted.

const reapExpiredQuotaHoldsGlobalSQL = `
		UPDATE quota_reservations
		SET status = 'expired', settled_tokens = 0, settled_at = ?
		WHERE status = 'active' AND settlement_hold = 0 AND expires_at <= ?
			AND NOT EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				JOIN wallet_session_replays r ON r.session_id = sr.session_id AND r.request_id = sr.request_id
				WHERE sr.account_id = quota_reservations.account_id
					AND sr.request_id = quota_reservations.request_id
					AND sr.status = 'active'
					AND r.state IN ('dispatch_armed', 'dispatched')
			)`

const reapExpiredQuotaHoldsAccountSQL = `
		UPDATE quota_reservations
		SET status = 'expired', settled_tokens = 0, settled_at = ?
		WHERE status = 'active' AND settlement_hold = 0 AND expires_at <= ? AND account_id = ?
			AND NOT EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				JOIN wallet_session_replays r ON r.session_id = sr.session_id AND r.request_id = sr.request_id
				WHERE sr.account_id = quota_reservations.account_id
					AND sr.request_id = quota_reservations.request_id
					AND sr.status = 'active'
					AND r.state IN ('dispatch_armed', 'dispatched')
			)`

// Args: settled_at, expires_at cutoff.
const refundExpiredWalletClaimsGlobalSQL = `
		UPDATE wallet_session_reservations
		SET status = 'refunded', settled_tokens = 0, settled_at = ?
		WHERE status = 'active'
			AND EXISTS (
				SELECT 1
				FROM wallet_session_replays r
				JOIN quota_reservations qr ON qr.account_id = wallet_session_reservations.account_id
					AND qr.request_id = wallet_session_reservations.request_id
				WHERE r.session_id = wallet_session_reservations.session_id
					AND r.request_id = wallet_session_reservations.request_id
					AND r.state = 'claimed'
					AND qr.status = 'active'
					AND qr.expires_at <= ?
			)`

// Args: settled_at, account_id, expires_at cutoff.
const refundExpiredWalletClaimsAccountSQL = `
		UPDATE wallet_session_reservations
		SET status = 'refunded', settled_tokens = 0, settled_at = ?
		WHERE status = 'active' AND account_id = ?
			AND EXISTS (
				SELECT 1
				FROM wallet_session_replays r
				JOIN quota_reservations qr ON qr.account_id = wallet_session_reservations.account_id
					AND qr.request_id = wallet_session_reservations.request_id
				WHERE r.session_id = wallet_session_reservations.session_id
					AND r.request_id = wallet_session_reservations.request_id
					AND r.state = 'claimed'
					AND qr.status = 'active'
					AND qr.expires_at <= ?
			)`

// Args: settled_at, expires_at cutoff, refund settled_at.
const refundExpiredWalletClaimQuotaGlobalSQL = `
		UPDATE quota_reservations
		SET status = 'refunded', settled_tokens = 0, settled_at = ?, settlement_hold = 0
		WHERE status = 'active'
			AND expires_at <= ?
			AND EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				JOIN wallet_session_replays r ON r.session_id = sr.session_id AND r.request_id = sr.request_id
				WHERE sr.account_id = quota_reservations.account_id
					AND sr.request_id = quota_reservations.request_id
					AND sr.status = 'refunded'
					AND sr.settled_at = ?
					AND r.state = 'claimed'
			)`

// Args: settled_at, expires_at cutoff, account_id, refund settled_at.
const refundExpiredWalletClaimQuotaAccountSQL = `
		UPDATE quota_reservations
		SET status = 'refunded', settled_tokens = 0, settled_at = ?, settlement_hold = 0
		WHERE status = 'active'
			AND expires_at <= ? AND account_id = ?
			AND EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				JOIN wallet_session_replays r ON r.session_id = sr.session_id AND r.request_id = sr.request_id
				WHERE sr.account_id = quota_reservations.account_id
					AND sr.request_id = quota_reservations.request_id
					AND sr.status = 'refunded'
					AND sr.settled_at = ?
					AND r.state = 'claimed'
			)`

// Args: updated_at, refund settled_at.
const refundExpiredWalletClaimReplaysGlobalSQL = `
		UPDATE wallet_session_replays
		SET state = 'refunded', terminal_state = 'refunded', updated_at = ?
		WHERE state = 'claimed'
			AND EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				WHERE sr.session_id = wallet_session_replays.session_id
					AND sr.request_id = wallet_session_replays.request_id
					AND sr.status = 'refunded'
					AND sr.settled_at = ?
			)`

// Args: updated_at, refund settled_at, account_id.
const refundExpiredWalletClaimReplaysAccountSQL = `
		UPDATE wallet_session_replays
		SET state = 'refunded', terminal_state = 'refunded', updated_at = ?
		WHERE state = 'claimed'
			AND EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				WHERE sr.session_id = wallet_session_replays.session_id
					AND sr.request_id = wallet_session_replays.request_id
					AND sr.status = 'refunded'
					AND sr.settled_at = ?
					AND sr.account_id = ?
			)`

// Terminal-row retention walks quota_reservations in rowid order, one
// window of rows per short write transaction. Both insert sites stamp
// created_at with the admission time, so rowid order follows created_at up
// to clock skew between processes. The walk stops at the first window in
// which every row was created at or after the cutoff: a row created after
// the cutoff cannot have settled before it, and an older row behind a
// whole window of newer rows would need skew longer than it takes to
// admit a full window. Windows that mix older and newer rows are examined
// in full, so an out-of-order older row among newer ones is still pruned.
// The walk needs no index beyond the rowid itself.
//
// terminalQuotaRetentionWindowSQL sizes the next window: its row count,
// last rowid and oldest created_at. Args: rowid cursor, window size.
const terminalQuotaRetentionWindowSQL = `
		SELECT COUNT(*), COALESCE(MAX(rowid), 0), COALESCE(MIN(created_at), '')
		FROM (
			SELECT rowid, created_at FROM quota_reservations
			WHERE rowid > ?
			ORDER BY rowid
			LIMIT ?
		)`

// deleteTerminalQuotaReservationsWindowSQL deletes the window's terminal
// rows settled before the cutoff. Rows a wallet_session_request_map row
// references are skipped: that foreign key has no ON DELETE action, so
// deleting them fails the statement, and a window containing one would
// fail on every pass. Args: rowid cursor, window last rowid, settled_at
// cutoff.
const deleteTerminalQuotaReservationsWindowSQL = `
		DELETE FROM quota_reservations
		WHERE rowid > ? AND rowid <= ?
		  AND status IN ('expired', 'settled', 'refunded')
		  AND settled_at IS NOT NULL
		  AND settled_at < ?
		  AND NOT EXISTS (
		      SELECT 1 FROM wallet_session_request_map m
		      WHERE m.account_id = quota_reservations.account_id
		        AND m.request_id = quota_reservations.request_id)`

// expiredActiveQuotaHoldExistsSQL is the read-only probe the background
// sweep runs before taking the write lock. It is true for every row the
// global expiry statements could touch: both the expiry and the wallet
// claim refund need an active hold past expires_at. Held rows and rows
// bound to a dispatched wallet replay can still make it true while the
// sweep skips them; the sweep then updates nothing.
// Args: expires_at cutoff.
const expiredActiveQuotaHoldExistsSQL = `
		SELECT EXISTS (
			SELECT 1 FROM quota_reservations
			WHERE status = 'active' AND expires_at <= ?
		)`

// pruneDemandEventsBatchSQL deletes the oldest demand_events rows created
// before the cutoff, at most LIMIT of them, through idx_demand_created_model.
// Args: created_at cutoff, limit.
const pruneDemandEventsBatchSQL = `
			DELETE FROM demand_events
			WHERE event_id IN (
				SELECT event_id
				FROM demand_events
				WHERE created_at < ?
				ORDER BY created_at
				LIMIT ?
			)`
