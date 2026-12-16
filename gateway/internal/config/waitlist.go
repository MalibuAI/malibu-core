package config

import (
	"fmt"
	"regexp"
)

// WaitlistConfig configures launch waitlists: POST /v1/waitlist, its
// confirmation email and GET /admin/waitlist. Enabled by default. The
// confirmation email also needs the notifications sender (enabled, with an
// API key and unsubscribe secret); without it signups are stored and their
// email waits until the sender is configured.
type WaitlistConfig struct {
	Enabled bool `yaml:"enabled"`
	// Campaigns are the campaign ids POST /v1/waitlist accepts.
	Campaigns []string `yaml:"campaigns"`
	// PerIPPerHour caps signups per IPv4 address or IPv6 /64.
	PerIPPerHour int `yaml:"per_ip_per_hour"`
	// PerSubnetPerHour caps signups per IPv4 /24 or IPv6 /48.
	PerSubnetPerHour int `yaml:"per_subnet_per_hour"`
	// GlobalPerDay caps new signups across all campaigns in 24 hours. Above
	// MaxEmailsPerDay, a run of full days builds a confirmation backlog that
	// drains at MaxEmailsPerDay a day; signups keep their place meanwhile.
	GlobalPerDay int `yaml:"global_per_day"`
	// MaxEmailsPerDay caps the signups emailed per UTC day (a row retried
	// the same day counts once). Keep it well below the provider quota that
	// the quota-refill email shares. Signups past it keep their place and
	// are emailed the next day.
	MaxEmailsPerDay int `yaml:"max_emails_per_day"`
}

var waitlistCampaignRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func DefaultWaitlistConfig() WaitlistConfig {
	return WaitlistConfig{
		Enabled:          true,
		Campaigns:        []string{"unlimited-pilot"},
		PerIPPerHour:     5,
		PerSubnetPerHour: 20,
		GlobalPerDay:     1000,
		MaxEmailsPerDay:  500,
	}
}

// AcceptsCampaign reports whether campaign is open for signups.
func (w WaitlistConfig) AcceptsCampaign(campaign string) bool {
	for _, c := range w.Campaigns {
		if c == campaign {
			return true
		}
	}
	return false
}

func (w WaitlistConfig) validate() error {
	if !w.Enabled {
		return nil
	}
	if len(w.Campaigns) == 0 {
		return fmt.Errorf("features.waitlist.campaigns must list at least one campaign when enabled")
	}
	for _, c := range w.Campaigns {
		if !waitlistCampaignRE.MatchString(c) {
			return fmt.Errorf("features.waitlist.campaigns: %q must be lowercase letters, digits and dashes", c)
		}
	}
	if w.PerIPPerHour <= 0 || w.PerSubnetPerHour <= 0 || w.GlobalPerDay <= 0 || w.MaxEmailsPerDay <= 0 {
		return fmt.Errorf("features.waitlist limits must be positive when enabled")
	}
	return nil
}
