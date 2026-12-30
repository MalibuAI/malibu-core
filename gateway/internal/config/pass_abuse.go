package config

import (
	"fmt"
	"time"
)

// PassAbuseScoringConfig configures gateway-side hashed Pass telemetry and scoring (disabled by default).
type PassAbuseScoringConfig struct {
	Enabled                 bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	TrustASNHeader          bool `yaml:"trust_asn_header,omitempty" json:"trust_asn_header,omitempty"`
	SoftScoreThreshold      int  `yaml:"soft_score_threshold,omitempty" json:"soft_score_threshold,omitempty"`
	DeepScoreThreshold      int  `yaml:"deep_score_threshold,omitempty" json:"deep_score_threshold,omitempty"`
	SharedSubnetMaxPoints   *int `yaml:"shared_subnet_max_points,omitempty" json:"shared_subnet_max_points,omitempty"`
	TelemetryRetentionHours int  `yaml:"telemetry_retention_hours,omitempty" json:"telemetry_retention_hours,omitempty"`
	ScorerIntervalSeconds   int  `yaml:"scorer_interval_seconds,omitempty" json:"scorer_interval_seconds,omitempty"`
}

// ClampPassTelemetryRetentionHours clamps retention to [24, 72] hours.
func ClampPassTelemetryRetentionHours(h int) int {
	if h <= 0 {
		return 48
	}
	return min(max(h, 24), 72)
}
func (c PassAbuseScoringConfig) EffectiveSoftThreshold() int {
	if c.SoftScoreThreshold > 0 {
		return c.SoftScoreThreshold
	}
	return 50
}
func (c PassAbuseScoringConfig) EffectiveDeepThreshold() int {
	if c.DeepScoreThreshold > 0 {
		return c.DeepScoreThreshold
	}
	return 75
}
func (c PassAbuseScoringConfig) EffectiveSharedSubnetMaxPoints() int {
	if c.SharedSubnetMaxPoints == nil {
		return 25
	}
	return min(max(*c.SharedSubnetMaxPoints, 0), 25)
}
func (c PassAbuseScoringConfig) EffectiveRetentionHours() int {
	return ClampPassTelemetryRetentionHours(c.TelemetryRetentionHours)
}
func (c PassAbuseScoringConfig) EffectiveInterval() time.Duration {
	if c.ScorerIntervalSeconds > 0 {
		return time.Duration(c.ScorerIntervalSeconds) * time.Second
	}
	return 15 * time.Minute
}
func validatePassAbuseScoringConfig(c PassAbuseScoringConfig) error {
	if c.SoftScoreThreshold < 0 || c.SoftScoreThreshold > 100 || c.DeepScoreThreshold < 0 || c.DeepScoreThreshold > 100 {
		return fmt.Errorf("pass_abuse_scoring thresholds must be in [0, 100]")
	}
	if (c.SoftScoreThreshold > 0 || c.DeepScoreThreshold > 0) && c.EffectiveDeepThreshold() <= c.EffectiveSoftThreshold() {
		return fmt.Errorf("pass_abuse_scoring deep_score_threshold must be > soft_score_threshold")
	}
	if c.SharedSubnetMaxPoints != nil && (*c.SharedSubnetMaxPoints < 0 || *c.SharedSubnetMaxPoints > 25) {
		return fmt.Errorf("pass_abuse_scoring shared_subnet_max_points must be in [0, 25]")
	}
	if c.TelemetryRetentionHours != 0 && (c.TelemetryRetentionHours < 24 || c.TelemetryRetentionHours > 72) {
		return fmt.Errorf("pass_abuse_scoring telemetry_retention_hours must be in [24, 72]")
	}
	if c.ScorerIntervalSeconds != 0 && (c.ScorerIntervalSeconds < 60 || c.ScorerIntervalSeconds > 86400) {
		return fmt.Errorf("pass_abuse_scoring scorer_interval_seconds must be in [60, 86400]")
	}
	return nil
}
