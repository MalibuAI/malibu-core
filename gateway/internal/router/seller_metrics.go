package router

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// sellerMetrics counts SPEC-056 seller routing outcomes for /metrics. The
// counters are process-wide, so they survive a runtime swap.
var sellerMetrics struct {
	served, fellThrough, queueDropped, creditConversions atomic.Int64
	// Seller recorded on the routed hold before the close (SPEC-005 H.3):
	// recorded, coordinator without the route (legacy), or not recorded.
	holdSellerRecorded, holdSellerLegacy, holdSellerFailed, holdSellerUnknown atomic.Int64
}

// sellerMarketplacePaused reports the runtime kill switch.
func (s *Server) sellerMarketplacePaused() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.KillSwitch.SellerMarketplaceOff
}

func (s *Server) sellerMetricsPrometheus() string {
	var b strings.Builder
	gauge := func(name, help string, v any) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %v\n", name, help, name, name, v)
	}
	counter := func(name, help string, v int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	sm := s.sellerMarket.Load()
	on := 0
	if sm != nil && !s.sellerMarketplacePaused() {
		on = 1
	}
	gauge("gateway_seller_marketplace_enabled", "1 when the seller API and seller routing are serving.", on)
	counter("gateway_seller_routed_served_total", "Routed requests served by a seller offer.", sellerMetrics.served.Load())
	counter("gateway_seller_routed_fallthrough_total", "Seller offer attempts that fell through to Malibu.", sellerMetrics.fellThrough.Load())
	counter("gateway_seller_book_writes_dropped_total", "Seller health/spend writes dropped because the queue was full.", sellerMetrics.queueDropped.Load())
	counter("gateway_seller_hold_recorded_total", "Seller-served routed holds whose seller was recorded on the coordinator before the close.", sellerMetrics.holdSellerRecorded.Load())
	counter("gateway_seller_hold_legacy_total", "Seller-served routed holds closed with the seller named at close only (coordinator without the hold-seller route).", sellerMetrics.holdSellerLegacy.Load())
	counter("gateway_seller_hold_record_failed_total", "Seller-served routed holds whose seller record was refused (4xx); closed without seller attribution.", sellerMetrics.holdSellerFailed.Load())
	counter("gateway_seller_hold_record_unknown_total", "Seller-served routed holds whose seller record had no definite outcome (transport error, timeout or 5xx after the retry); the close names the seller and the coordinator decides.", sellerMetrics.holdSellerUnknown.Load())
	counter("gateway_seller_credit_conversions_total", "Successful seller earnings conversions to Malibu API credits (SPEC-005 H.2).", sellerMetrics.creditConversions.Load())
	counter("gateway_seller_key_reports_received_total", "Well-formed stolen-key reports accepted (SPEC-056 R009).", sellerReportMetrics.received.Load())
	counter("gateway_seller_key_reports_busy_total", "Well-formed stolen-key reports refused with 503 reports_busy (in-flight cap or shutdown).", sellerReportMetrics.busy.Load())
	counter("gateway_seller_key_report_cases_opened_total", "Stolen-key report cases opened, one per seller that held the key.", sellerReportMetrics.opened.Load())
	counter("gateway_seller_key_reports_frozen_total", "Sellers frozen by a stolen-key report.", sellerReportMetrics.frozen.Load())
	counter("gateway_seller_key_reports_paged_total", "Stolen-key report cases paged for operator review (partner, imported key, or freeze still failing after an hour).", sellerReportMetrics.paged.Load())
	counter("gateway_seller_key_reports_record_failed_total", "Stolen-key reports that could not be recorded after retries (lost; check the log).", sellerReportMetrics.recordFailed.Load())
	counter("gateway_seller_key_report_freeze_retries_total", "Freeze attempts that failed and will be retried.", sellerReportMetrics.freezeRetry.Load())
	if sm == nil || sm.Book == nil {
		return b.String()
	}
	st := sm.Book.Stats()
	gauge("gateway_seller_book_active_offers", "Active seller offers in the order book.", st.ActiveOffers)
	gauge("gateway_seller_book_offers_without_wallet", "Active offers whose seller has no bound payout wallet.", st.OffersWithoutWallet)
	counter("gateway_seller_book_reload_errors_total", "Order book reload failures.", int64(st.ReloadErrors))
	counter("gateway_seller_book_wallet_fetch_errors_total", "Payout wallet lookups that failed.", int64(st.WalletFetchErrors))
	counter("gateway_seller_book_accounts_errors_total", "Seller ledger accounts reads that failed (SPEC-056-R007).", int64(st.AccountsErrors))
	counter("gateway_seller_book_group_spend_errors_total", "Credential group spend reads that failed.", int64(st.GroupSpendErrors))
	accAge := -1.0
	if !st.LastAccountsOK.IsZero() {
		accAge = time.Since(st.LastAccountsOK).Seconds()
	}
	gauge("gateway_seller_book_last_accounts_age_seconds", "Seconds since the last good seller ledger accounts read (-1: never).", fmt.Sprintf("%.0f", accAge))
	age := -1.0
	if !st.LastReloadOK.IsZero() {
		age = time.Since(st.LastReloadOK).Seconds()
	}
	gauge("gateway_seller_book_last_reload_age_seconds", "Seconds since the last good order book reload (-1: never).", fmt.Sprintf("%.0f", age))
	return b.String()
}
