package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

// referenceEnsureCryptoHeadroomRowTx is ensureCryptoHeadroomRowTx as it was
// before cryptoAttributionTx was introduced, kept verbatim so tests can prove
// the shortcut (skip the history re-sum once the row exists) returns identical
// values. It is a test oracle only; replace it with fixed expectations if the
// headroom formula itself changes.
func referenceEnsureCryptoHeadroomRowTx(ctx context.Context, conn *sql.Conn, accountID string, excludedNewCryptoCredits, currentChargeAlreadyInSpent int64) (remaining int64, cryptoPaid int64, hasStripe bool, alreadyAttribs int64, bal PrepaidBalance, err error) {
	hasStripe, bal, cryptoPaid, alreadyAttribs, err = cryptoHeadroomQueryTx(ctx, conn, accountID)
	if err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, err
	}
	err = conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining)
	if err == nil {
		return remaining, cryptoPaid, hasStripe, alreadyAttribs, bal, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: lookup crypto headroom: %w", err)
	}
	priorCrypto := max(cryptoPaid-excludedNewCryptoCredits, 0)
	priorSpent := max(bal.SpentCredits-currentChargeAlreadyInSpent, 0)
	priorConsumed := max(priorSpent, alreadyAttribs)
	seed := max(priorCrypto-priorConsumed, 0)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_crypto_headroom (account_id, remaining_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO NOTHING`, accountID, seed); err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: seed crypto headroom: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining); err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: reload seeded crypto headroom: %w", err)
	}
	return remaining, cryptoPaid, hasStripe, alreadyAttribs, bal, nil
}

// referenceDebitCryptoHeadroomTx is debitCryptoHeadroomTx on top of the
// reference ensure helper.
func referenceDebitCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, usdcSpend int64) (int64, error) {
	if usdcSpend <= 0 {
		return 0, nil
	}
	remaining, cryptoPaid, _, alreadyAttribs, _, err := referenceEnsureCryptoHeadroomRowTx(ctx, conn, accountID, 0, usdcSpend)
	if err != nil {
		return 0, err
	}
	reserved, err := reservedCryptoOnlyMediaHoldsTx(ctx, conn, accountID)
	if err != nil {
		return 0, err
	}
	unreservedRemaining := max(remaining-reserved, 0)
	consumed := min(unreservedRemaining, usdcSpend)
	if consumed > 0 {
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_crypto_headroom
   SET remaining_credits = MAX(remaining_credits - ?, 0)
 WHERE account_id = ?`, consumed, accountID); err != nil {
			return 0, err
		}
	}
	attribRemaining := max(cryptoPaid-alreadyAttribs-reserved, 0)
	return min(consumed, attribRemaining), nil
}

type headroomObservation struct {
	remaining      int64
	cryptoPaid     int64
	alreadyAttribs int64
	debitEligible  int64
	afterDebit     int64
	afterCredit    int64
}

// observeHeadroomRolledBack runs one ensure + debit + credit sequence inside a
// transaction that is always rolled back, so the reference and the new
// implementation can be compared from exactly the same starting state.
func observeHeadroomRolledBack(t *testing.T, store *Store, accountID string, dropRow, useReference bool, excluded, current, debit, credit int64) headroomObservation {
	t.Helper()
	ctx := context.Background()
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
			t.Fatal(err)
		}
	}()
	if dropRow {
		if _, err := conn.ExecContext(ctx, `DELETE FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID); err != nil {
			t.Fatal(err)
		}
	}
	var obs headroomObservation
	readRow := func() int64 {
		var v int64
		if err := conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if useReference {
		obs.remaining, obs.cryptoPaid, _, obs.alreadyAttribs, _, err = referenceEnsureCryptoHeadroomRowTx(ctx, conn, accountID, excluded, current)
	} else {
		var attr cryptoAttribution
		obs.remaining, attr, err = ensureCryptoHeadroomRowTx(ctx, conn, accountID, excluded, current, true)
		obs.cryptoPaid, obs.alreadyAttribs = attr.cryptoPaid, attr.alreadyAttribs
	}
	if err != nil {
		t.Fatalf("ensure (reference=%v): %v", useReference, err)
	}
	if useReference {
		obs.debitEligible, err = referenceDebitCryptoHeadroomTx(ctx, conn, accountID, debit)
	} else {
		obs.debitEligible, err = debitCryptoHeadroomTx(ctx, conn, accountID, debit)
	}
	if err != nil {
		t.Fatalf("debit (reference=%v): %v", useReference, err)
	}
	obs.afterDebit = readRow()
	if useReference {
		if _, _, _, _, _, err := referenceEnsureCryptoHeadroomRowTx(ctx, conn, accountID, credit, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE prepaid_crypto_headroom SET remaining_credits = remaining_credits + ? WHERE account_id = ?`, credit, accountID); err != nil {
			t.Fatal(err)
		}
	} else if err := creditCryptoHeadroomTx(ctx, conn, accountID, credit); err != nil {
		t.Fatal(err)
	}
	obs.afterCredit = readRow()
	return obs
}

// observeCreditSeedRolledBack drops the headroom row and credits a deposit
// first, so seeding is triggered by the deposit path itself (excluded =
// amount), then returns the persisted headroom; always rolled back.
func observeCreditSeedRolledBack(t *testing.T, store *Store, accountID string, useReference bool, credit int64) int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
			t.Fatal(err)
		}
	}()
	if _, err := conn.ExecContext(ctx, `DELETE FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID); err != nil {
		t.Fatal(err)
	}
	if useReference {
		if _, _, _, _, _, err := referenceEnsureCryptoHeadroomRowTx(ctx, conn, accountID, credit, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE prepaid_crypto_headroom SET remaining_credits = remaining_credits + ? WHERE account_id = ?`, credit, accountID); err != nil {
			t.Fatal(err)
		}
	} else if err := creditCryptoHeadroomTx(ctx, conn, accountID, credit); err != nil {
		t.Fatal(err)
	}
	var v int64
	if err := conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestCryptoHeadroomShortcutMatchesReference proves that skipping the
// account-history re-sum when the headroom row already exists returns exactly
// the same remaining headroom, attribution sums and debit results as the
// previous always-query implementation, on both the seeding path (row
// missing) and the existing-row path, across mixed Stripe + crypto funding,
// supplier-attributed spend, and a persisted value that diverges from history.
func TestCryptoHeadroomShortcutMatchesReference(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	const acct = "acct_headroom_eq"

	type paramSet struct{ excluded, current, debit, credit int64 }
	params := []paramSet{
		{0, 0, 0, 0},
		{0, 0, 300, 0},
		{0, 700, 700, 0},
		{2_000, 0, 0, 2_000},
		{0, 0, 50_000, 1},
		{9_000, 9_000, 1, 9_000},
	}
	compare := func(stage string) {
		t.Helper()
		for _, dropRow := range []bool{false, true} {
			for _, p := range params {
				var exists int
				if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM prepaid_crypto_headroom WHERE account_id = ?`, acct).Scan(&exists); err != nil {
					t.Fatal(err)
				}
				ref := observeHeadroomRolledBack(t, store, acct, dropRow, true, p.excluded, p.current, p.debit, p.credit)
				got := observeHeadroomRolledBack(t, store, acct, dropRow, false, p.excluded, p.current, p.debit, p.credit)
				if got != ref {
					t.Fatalf("%s (rowExists=%d dropRow=%v params=%+v): shortcut %+v != reference %+v", stage, exists, dropRow, p, got, ref)
				}
				if dropRow && p.credit > 0 {
					if got, ref := observeCreditSeedRolledBack(t, store, acct, false, p.credit), observeCreditSeedRolledBack(t, store, acct, true, p.credit); got != ref {
						t.Fatalf("%s credit-seeded (params=%+v): shortcut %d != reference %d", stage, p, got, ref)
					}
				}
			}
		}
	}

	// Stage 0: unknown account, no history at all.
	compare("empty account")

	// Stage 1: card-only funding.
	if _, err := store.BindStripeCustomer(ctx, acct, "cus_"+acct, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_eq", EventType: "checkout.session.completed", PaymentIntentID: "pi_eq",
		AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 4_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	compare("stripe only")

	// Stage 2: a crypto deposit on top (creates and credits the headroom row).
	intent, err := store.CreateDepositIntent(ctx, acct, "0x9999999999999999999999999999999999999999", "wallet", "0x1313131313131313131313131313131313131313", 6_000, 100, now)
	if err != nil {
		t.Fatalf("CreateDepositIntent: %v", err)
	}
	if _, err := store.CreditDirectDeposit(ctx, acct, intent.ID, "0x1313131313131313131313131313131313131313", "0x9999999999999999999999999999999999999999", "0xheadroomeq1", 6_000, 101, now); err != nil {
		t.Fatalf("CreditDirectDeposit: %v", err)
	}
	compare("stripe + crypto")

	// Stage 3: settled routed spend with supplier-attributed USDC.
	for i := range 1 {
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: acct, RequestID: fmt.Sprintf("req-eq-%d", i), Model: "qwen-4-35b-a3b-uncensored",
			NormalizedModel: "qwen-4-35b-a3b-uncensored", Funding: RoutedFundingPrepaid,
			MaxPromptTokens: 1000, MaxOutputTokens: 1000,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000,
			Now: now.Add(time.Duration(i+1) * time.Minute),
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold %d: %v", i, err)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 1000, CompletionTokens: 1000, SettleReason: "completed",
			SupplierOfferID: fmt.Sprintf("off_eq_%d", i), SellerAccountID: "acct-seller-eq",
			SellerPayoutAddress: "0x2323232323232323232323232323232323232323", SellerEarnedCredits: 1_000,
			Now: now.Add(time.Duration(i+1)*time.Minute + 30*time.Second),
		}); err != nil {
			t.Fatalf("CloseRoutedHold %d: %v", i, err)
		}
	}
	var attributed int64
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(rcs.eligible_usdc_credits), 0) FROM routed_charge_suppliers rcs JOIN routed_billing_charges rc ON rc.charge_id = rcs.charge_id WHERE rc.account_id = ?`, acct).Scan(&attributed); err != nil || attributed == 0 {
		t.Fatalf("fixture must carry supplier-attributed spend: %d, %v", attributed, err)
	}
	compare("after settled supplier spend")
	if obs := observeHeadroomRolledBack(t, store, acct, false, false, 0, 0, 100, 0); obs.cryptoPaid != 6_000 || obs.alreadyAttribs == 0 || obs.remaining == 0 {
		t.Fatalf("fixture must exercise non-zero attribution: %+v", obs)
	}

	// Stage 4: persisted headroom diverges from what history would reseed.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_crypto_headroom SET remaining_credits = 17 WHERE account_id = ?`, acct); err != nil {
		t.Fatal(err)
	}
	compare("persisted value diverges from history")
}

// TestEnsureCryptoHeadroomRowSkipsHistoryWhenRowExists pins the shortcut:
// with the row present and no attribution requested, the helper must not
// read the charge history (a broken history table cannot affect it), while
// the seeding path still does.
func TestEnsureCryptoHeadroomRowSkipsHistoryWhenRowExists(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	const acct = "acct_headroom_skip"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_crypto_headroom (account_id, remaining_credits) VALUES (?, 42)`, acct); err != nil {
		t.Fatal(err)
	}
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, `ROLLBACK`) //nolint:errcheck
	// Make every history read fail: prepaidBalance and the attribution sums
	// both read routed_billing_charges, and the seed path's Stripe flag reads
	// prepaid_stripe_payments.
	if _, err := conn.ExecContext(ctx, `ALTER TABLE routed_billing_charges RENAME TO routed_billing_charges_hidden`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `ALTER TABLE prepaid_stripe_payments RENAME TO prepaid_stripe_payments_hidden`); err != nil {
		t.Fatal(err)
	}
	// Attribution and prepaidBalance read the running totals (SPEC-005 §2.1d
	// item 2) instead of the charge history; hide those too.
	if _, err := conn.ExecContext(ctx, `ALTER TABLE prepaid_ledger_totals RENAME TO prepaid_ledger_totals_hidden`); err != nil {
		t.Fatal(err)
	}
	remaining, attr, err := ensureCryptoHeadroomRowTx(ctx, conn, acct, 0, 0, false)
	if err != nil || remaining != 42 || attr != (cryptoAttribution{}) {
		t.Fatalf("existing row without attribution = %d, %+v, %v; want 42 with no history read", remaining, attr, err)
	}
	if err := creditCryptoHeadroomTx(ctx, conn, acct, 8); err != nil {
		t.Fatalf("credit on existing row must not read history: %v", err)
	}
	if _, _, err := ensureCryptoHeadroomRowTx(ctx, conn, acct, 0, 0, true); err == nil {
		t.Fatal("attribution requested must still read history")
	}
	if _, _, err := ensureCryptoHeadroomRowTx(ctx, conn, "acct_headroom_unseeded", 0, 0, false); err == nil {
		t.Fatal("seeding path must still read history")
	}
}

// TestEnsureCryptoHeadroomRowAttributionOnlyWhenRequested pins that the
// attribution sums are returned only when asked for, on the seeding path as
// well as the existing-row path, so a caller cannot see values that depend on
// whether the row happened to exist.
func TestEnsureCryptoHeadroomRowAttributionOnlyWhenRequested(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	const acct = "acct_headroom_attr"
	intent, err := store.CreateDepositIntent(ctx, acct, "0x9999999999999999999999999999999999999999", "wallet", "0x1414141414141414141414141414141414141414", 3_000, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditDirectDeposit(ctx, acct, intent.ID, "0x1414141414141414141414141414141414141414", "0x9999999999999999999999999999999999999999", "0xheadroomattr1", 3_000, 101, now); err != nil {
		t.Fatal(err)
	}
	for _, dropRow := range []bool{true, false} {
		for _, need := range []bool{false, true} {
			conn, err := store.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
				t.Fatal(err)
			}
			if dropRow {
				if _, err := conn.ExecContext(ctx, `DELETE FROM prepaid_crypto_headroom WHERE account_id = ?`, acct); err != nil {
					t.Fatal(err)
				}
			}
			remaining, attr, err := ensureCryptoHeadroomRowTx(ctx, conn, acct, 0, 0, need)
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
			_ = conn.Close()
			if err != nil || remaining != 3_000 {
				t.Fatalf("dropRow=%v need=%v: remaining=%d err=%v, want 3000", dropRow, need, remaining, err)
			}
			want := cryptoAttribution{}
			if need {
				want = cryptoAttribution{cryptoPaid: 3_000}
			}
			if attr != want {
				t.Fatalf("dropRow=%v need=%v: attr=%+v, want %+v", dropRow, need, attr, want)
			}
		}
	}
}
