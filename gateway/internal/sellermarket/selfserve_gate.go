package sellermarket

import (
	"context"
	"errors"
	"fmt"
)

// ConfigSource reads the ledger's public holds and payout caps.
// *LedgerClient implements it.
type ConfigSource interface {
	Config(ctx context.Context) (LedgerConfig, error)
}

// CheckSelfServe is the SPEC-056-R006 item 7 startup gate for self_serve:
// the ledger must answer with positive holds for new and established, and the
// Gateway's open ceilings for new and established must be positive. A non-nil
// error means self_serve must stay off.
func CheckSelfServe(ctx context.Context, src ConfigSource, ceilingNewUSD, ceilingEstablishedUSD float64) error {
	if src == nil {
		return errors.New("no seller ledger")
	}
	cfg, err := src.Config(ctx)
	if err != nil {
		return fmt.Errorf("seller ledger config unreadable: %w", err)
	}
	if cfg.HoldHours.New <= 0 || cfg.HoldHours.Established <= 0 {
		return fmt.Errorf("seller ledger hold_hours new=%d established=%d must be > 0", cfg.HoldHours.New, cfg.HoldHours.Established)
	}
	if !(ceilingNewUSD > 0) || !(ceilingEstablishedUSD > 0) {
		return fmt.Errorf("open_daily_ceiling_usd new=%v established=%v must be > 0", ceilingNewUSD, ceilingEstablishedUSD)
	}
	return nil
}
