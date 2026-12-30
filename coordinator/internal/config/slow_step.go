package config

import "fmt"

// DefaultSlowStepWarnMS is the default of billing.slow_step_warn_ms.
const DefaultSlowStepWarnMS = 500

// MaxSlowStepWarnMS bounds billing.slow_step_warn_ms (10 minutes).
const MaxSlowStepWarnMS = 600000

func (c Config) validateSlowStepWarn() error {
	if v := c.Billing.SlowStepWarnMS; v < 0 || v > MaxSlowStepWarnMS {
		return fmt.Errorf("billing.slow_step_warn_ms must be in [0, %d]", MaxSlowStepWarnMS)
	}
	return nil
}
