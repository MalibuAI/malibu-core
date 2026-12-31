package storage

import "time"

// Email notification templates and log statuses (malibu-core#208).
const (
	EmailTemplateQuotaRefill                  = "quota_refill"
	EmailTemplateUnlimitedTrialNudge          = "unlimited_trial_setup_nudge"
	EmailTemplateUnlimitedRenewalReminder     = "unlimited_renewal_reminder"
	EmailTemplateUnlimitedLongWait            = "unlimited_long_wait"
	EmailTemplatePaymentTopUpConfirmed        = "payment_topup_confirmed"
	EmailTemplatePaymentAutoRechargeConfirmed = "payment_autorecharge_confirmed"
	EmailTemplatePaymentPlanConfirmed         = "payment_plan_confirmed"
	EmailTemplatePaymentUnlimitedConfirmed    = "payment_unlimited_confirmed"
	EmailTemplatePlanNonRenewal               = "plan_non_renewal"
	EmailTemplatePassNonstop                  = "pass_nonstop_slowdown"
	EmailTemplatePassWaitlistJoined           = "pass_waitlist_joined"
	EmailTemplatePassWaitlistFriend           = "pass_waitlist_friend"
	EmailTemplatePassWaitlistOffer            = "pass_waitlist_offer"
	EmailTemplatePassWaitlistConnect          = "pass_waitlist_connect"
	EmailTemplatePassWaitlistConnectReminder  = "pass_waitlist_connect_reminder"
	EmailTemplatePassWaitlistLine             = "pass_waitlist_line"
	EmailTemplatePassWaitlistOpen             = "pass_waitlist_open"

	EmailStatusClaimed = "claimed"
	EmailStatusSent    = "sent"
	EmailStatusFailed  = "failed"
	EmailStatusSkipped = "skipped"
)

// QuotaRefillQuery selects accounts for the daily quota-refill email.
type QuotaRefillQuery struct {
	// DayUTC is the send day (YYYY-MM-DD); YesterdayUTC is the usage day.
	DayUTC       string
	YesterdayUTC string
	// PaidLookbackUTC is the first day (YYYY-MM-DD) on which an
	// allowance-funded (paid) reservation excludes the account.
	PaidLookbackUTC         string
	MinTokensUsedYesterday  int64
	MaxConsecutiveUnengaged int
	// AfterAccountID pages the list: only accounts sorting after it.
	AfterAccountID string
	Limit          int
}

// QuotaRefillCandidate is one account that passed every stored eligibility
// rule. Email is a verified GitHub address; it is never logged.
type QuotaRefillCandidate struct {
	AccountID            string
	Email                string
	TokensUsedYesterday  int64
	ConsecutiveUnengaged int
}

// EmailNotificationPrefs is an account's mail settings. An account without a
// stored row gets the defaults: quota-refill mail enabled.
type EmailNotificationPrefs struct {
	AccountID            string
	QuotaRefillEnabled   bool
	UnsubscribedAt       time.Time
	ConsecutiveUnengaged int
	UpdatedAt            time.Time
}

// EmailNotificationCount is one (day, template, status) bucket of
// email_notification_log. It carries counts only: no account id, address or
// provider message id.
type EmailNotificationCount struct {
	DayUTC   string
	Template string
	Status   string
	Count    int
}
