package payout

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// rotationRow is the provider_payout_addresses slice the SPEC-016
// §3.3 fallback rule constrains. rotatedFrom keeps NULL apart from
// an empty string.
type rotationRow struct {
	address      string
	pendingUntil string
	rotatedFrom  sql.NullString
	against      string
}

func readRotationRow(t *testing.T, db *sql.DB, providerID string) rotationRow {
	t.Helper()
	var row rotationRow
	if err := db.QueryRowContext(context.Background(), `
SELECT address, pending_until_utc, rotated_from, registered_against_hot_wallet
  FROM provider_payout_addresses
 WHERE provider_id=? AND chain='base-mainnet'`, providerID,
	).Scan(&row.address, &row.pendingUntil, &row.rotatedFrom, &row.against); err != nil {
		t.Fatalf("read payout address row: %v", err)
	}
	return row
}

type rotationSigner struct {
	priv *secp256k1.PrivateKey
	addr string
}

func rotationSigners(t *testing.T) map[string]rotationSigner {
	t.Helper()
	out := map[string]rotationSigner{}
	for _, name := range []string{"A", "B", "C"} {
		priv, addr := signerFromLabelForJourney(t, "SPEC-016 rotation fallback signer "+name)
		out[name] = rotationSigner{priv: priv, addr: addr}
	}
	return out
}

// rotationStep is one POST /providers/{id}/payout-address request
// followed by the row and §4.3 step 1 selection it must leave behind.
type rotationStep struct {
	name string
	// advance moves the service clock forward before the request.
	advance time.Duration
	signer  string
	// wantStatus is the response status. wantUnchanged marks a
	// request for the address the row already holds: 200 with
	// "status":"unchanged" and a row that is left as it was.
	wantStatus    int
	wantUnchanged bool
	// wantAddress / wantRotatedFrom name signers ("" = NULL
	// rotated_from).
	wantAddress     string
	wantRotatedFrom string
	// wantEffective is the signer the runner would pay right after
	// the request ("" = the ready row is not selected at all).
	wantEffective string
}

func runRotationSteps(t *testing.T, steps []rotationStep) {
	t.Helper()
	const providerID = "rotation-pid"
	const token = "tok"
	hotWallet := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	canonicalHot, err := CanonicalizeEIP55(hotWallet)
	if err != nil {
		t.Fatalf("canonicalize hot wallet: %v", err)
	}
	db := openTestDB(t)
	svc := newServiceForTest(t, db, hotWallet, providerID, token, &fakePause{})
	logger, logs := quietLogger()
	svc.Log = logger
	clock := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return clock }
	router := newRouter(t, svc)
	signers := rotationSigners(t)
	_ = insertReadyRow(t, db, providerID, "settle:rotation:1")
	changedEvents := func() int {
		return strings.Count(logs.String(), `"event":"provider_payout_address_changed"`)
	}

	for i, step := range steps {
		clock = clock.Add(step.advance)
		signer := signers[step.signer]
		var before rotationRow
		rowExisted := countRows(t, db, `SELECT COUNT(*) FROM provider_payout_addresses WHERE provider_id=?`, providerID) == 1
		if rowExisted {
			before = readRotationRow(t, db, providerID)
		}
		eventsBefore := changedEvents()

		body := buildRequestBody(t, signer.priv, providerID, signer.addr, canonicalHot, uint64(clock.Unix()), [32]byte{0x70, byte(i + 1)})
		req := httptest.NewRequest(http.MethodPost, "/providers/"+providerID+"/payout-address", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != step.wantStatus {
			t.Fatalf("%s: status = %d, want %d (body %s)", step.name, rec.Code, step.wantStatus, rec.Body.String())
		}

		after := readRotationRow(t, db, providerID)
		nonceRows := countRows(t, db, `SELECT COUNT(*) FROM provider_payout_address_nonces WHERE nonce LIKE ?`,
			"0x70"+hexByte(byte(i+1))+"%")
		if nonceRows != 1 {
			t.Fatalf("%s: accepted request kept %d nonce row(s), want 1", step.name, nonceRows)
		}
		var resp struct {
			Chain           string  `json:"chain"`
			PendingUntilUTC *string `json:"pending_until_utc"`
			Status          string  `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode response %s: %v", step.name, rec.Body.String(), err)
		}
		if resp.Chain != "base-mainnet" || resp.PendingUntilUTC == nil || *resp.PendingUntilUTC != after.pendingUntil {
			t.Fatalf("%s: response %s does not report chain and the row's pending_until_utc %q", step.name, rec.Body.String(), after.pendingUntil)
		}
		if step.wantUnchanged {
			if !rowExisted {
				t.Fatalf("%s: no row existed before an unchanged result", step.name)
			}
			if resp.Status != "unchanged" {
				t.Fatalf("%s: status field = %q, want unchanged", step.name, resp.Status)
			}
			if after != before {
				t.Fatalf("%s: unchanged request altered the row: before %+v, after %+v", step.name, before, after)
			}
			if got := changedEvents(); got != eventsBefore {
				t.Fatalf("%s: unchanged request logged %d address-changed event(s)", step.name, got-eventsBefore)
			}
		} else {
			if resp.Status == "unchanged" {
				t.Fatalf("%s: status field = unchanged for a request that changes the address", step.name)
			}
			if got := changedEvents(); got != eventsBefore+1 {
				t.Fatalf("%s: logged %d address-changed event(s), want 1", step.name, got-eventsBefore)
			}
		}
		if want := signers[step.wantAddress].addr; after.address != want {
			t.Fatalf("%s: address = %q, want signer %s (%q)", step.name, after.address, step.wantAddress, want)
		}
		if step.wantRotatedFrom == "" {
			if after.rotatedFrom.Valid {
				t.Fatalf("%s: rotated_from = %q, want NULL", step.name, after.rotatedFrom.String)
			}
		} else if want := signers[step.wantRotatedFrom].addr; !after.rotatedFrom.Valid || after.rotatedFrom.String != want {
			t.Fatalf("%s: rotated_from = %+v, want signer %s (%q)", step.name, after.rotatedFrom, step.wantRotatedFrom, want)
		}
		if after.against != canonicalHot {
			t.Fatalf("%s: registered_against_hot_wallet = %q, want %q", step.name, after.against, canonicalHot)
		}

		selected, err := SelectReadyPayouts(context.Background(), db, canonicalHot, clock.Format(time.RFC3339Nano), 10)
		if err != nil {
			t.Fatalf("%s: SelectReadyPayouts: %v", step.name, err)
		}
		if step.wantEffective == "" {
			if len(selected) != 0 {
				t.Fatalf("%s: selection = %+v, want no payable row during cooling-off", step.name, selected)
			}
			continue
		}
		want := signers[step.wantEffective].addr
		if len(selected) != 1 || !selected[0].EffectiveAddress.Valid || selected[0].EffectiveAddress.String != want {
			t.Fatalf("%s: selection = %+v, want effective address of signer %s (%q)", step.name, selected, step.wantEffective, want)
		}
	}
}

func hexByte(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0x0f]})
}

// TestServePayoutAddress_RotationFallbackIsLastMaturedAddress pins
// SPEC-016 §3.3 "Rotation fallback rule": rotated_from is the last
// address that completed its cooling-off, and a request for the
// unchanged address is a 200 "unchanged" that leaves the row untouched.
func TestServePayoutAddress_RotationFallbackIsLastMaturedAddress(t *testing.T) {
	cases := []struct {
		name  string
		steps []rotationStep
	}{
		{
			name: "matured address stays the fallback across pending rotations",
			steps: []rotationStep{
				{name: "register A", signer: "A", wantStatus: http.StatusCreated, wantAddress: "A"},
				{name: "A matured, rotate to B", advance: 25 * time.Hour, signer: "B", wantStatus: http.StatusOK,
					wantAddress: "B", wantRotatedFrom: "A", wantEffective: "A"},
				{name: "B again while pending", advance: time.Minute, signer: "B", wantStatus: http.StatusOK,
					wantUnchanged: true, wantAddress: "B", wantRotatedFrom: "A", wantEffective: "A"},
				{name: "B pending, rotate to C", advance: time.Minute, signer: "C", wantStatus: http.StatusOK,
					wantAddress: "C", wantRotatedFrom: "A", wantEffective: "A"},
				{name: "C again while pending", advance: time.Minute, signer: "C", wantStatus: http.StatusOK,
					wantUnchanged: true, wantAddress: "C", wantRotatedFrom: "A", wantEffective: "A"},
			},
		},
		{
			name: "first registration has no fallback until an address matures",
			steps: []rotationStep{
				{name: "register A", signer: "A", wantStatus: http.StatusCreated, wantAddress: "A"},
				{name: "A again while pending", advance: time.Minute, signer: "A", wantStatus: http.StatusOK,
					wantUnchanged: true, wantAddress: "A"},
				{name: "A pending, rotate to B", advance: time.Minute, signer: "B", wantStatus: http.StatusOK,
					wantAddress: "B"},
				{name: "B again while pending", advance: time.Minute, signer: "B", wantStatus: http.StatusOK,
					wantUnchanged: true, wantAddress: "B"},
				{name: "B matured, rotate to C", advance: 25 * time.Hour, signer: "C", wantStatus: http.StatusOK,
					wantAddress: "C", wantRotatedFrom: "B", wantEffective: "B"},
			},
		},
		{
			name: "unchanged matured address is also left as it is",
			steps: []rotationStep{
				{name: "register A", signer: "A", wantStatus: http.StatusCreated, wantAddress: "A"},
				{name: "A again after maturing", advance: 25 * time.Hour, signer: "A", wantStatus: http.StatusOK,
					wantUnchanged: true, wantAddress: "A", wantEffective: "A"},
			},
		},
		{
			name: "returning to the matured address keeps it as the fallback",
			steps: []rotationStep{
				{name: "register A", signer: "A", wantStatus: http.StatusCreated, wantAddress: "A"},
				{name: "A matured, rotate to B", advance: 25 * time.Hour, signer: "B", wantStatus: http.StatusOK,
					wantAddress: "B", wantRotatedFrom: "A", wantEffective: "A"},
				{name: "B pending, rotate back to A", advance: time.Minute, signer: "A", wantStatus: http.StatusOK,
					wantAddress: "A", wantRotatedFrom: "A", wantEffective: "A"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runRotationSteps(t, tc.steps)
		})
	}
}

// TestServePayoutAddress_SameAddressAfterHotWalletChangeAccepted pins
// the SPEC-016 §3.3 exemption: a row stamped against a prior hot
// wallet must be re-registered (§6.4 step 5), usually with the same
// address, so that request is a normal rotation, not a 409.
func TestServePayoutAddress_SameAddressAfterHotWalletChangeAccepted(t *testing.T) {
	const providerID = "restamp-pid"
	hotWallet := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	canonicalHot, _ := CanonicalizeEIP55(hotWallet)
	priorHot := "0xAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAa"
	db := openTestDB(t)
	svc := newServiceForTest(t, db, hotWallet, providerID, "tok", &fakePause{})
	clock := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return clock }
	router := newRouter(t, svc)
	signer := rotationSigners(t)["A"]

	if _, err := db.ExecContext(context.Background(), `
INSERT INTO provider_payout_addresses
  (provider_id, chain, address, payout_allowed, pending_until_utc,
   rotated_from, registered_at_utc, registered_against_hot_wallet)
VALUES (?, 'base-mainnet', ?, 1, ?, NULL, ?, ?)`,
		providerID, signer.addr, clock.Add(-time.Hour).Format(time.RFC3339Nano),
		clock.Add(-25*time.Hour).Format(time.RFC3339Nano), priorHot); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	body := buildRequestBody(t, signer.priv, providerID, signer.addr, canonicalHot, uint64(clock.Unix()), [32]byte{0x71, 0x01})
	req := httptest.NewRequest(http.MethodPost, "/providers/"+providerID+"/payout-address", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	row := readRotationRow(t, db, providerID)
	if row.address != signer.addr || row.against != canonicalHot {
		t.Fatalf("row = %+v, want address %q stamped against %q", row, signer.addr, canonicalHot)
	}
	if !row.rotatedFrom.Valid || row.rotatedFrom.String != signer.addr {
		t.Fatalf("rotated_from = %+v, want the matured address %q", row.rotatedFrom, signer.addr)
	}
}

// TestServePayoutAddress_UnchangedAddressSpendsNonce pins that the 200
// "unchanged" result still records the request's nonce: the same signed
// body is refused as a replay, and the row stays as it was.
func TestServePayoutAddress_UnchangedAddressSpendsNonce(t *testing.T) {
	const providerID = "unchanged-pid"
	hotWallet := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	canonicalHot, _ := CanonicalizeEIP55(hotWallet)
	db := openTestDB(t)
	svc := newServiceForTest(t, db, hotWallet, providerID, "tok", &fakePause{})
	clock := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return clock }
	router := newRouter(t, svc)
	signer := rotationSigners(t)["A"]
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/providers/"+providerID+"/payout-address", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	first := buildRequestBody(t, signer.priv, providerID, signer.addr, canonicalHot, uint64(clock.Unix()), [32]byte{0x72, 0x01})
	if rec := post(first); rec.Code != http.StatusCreated {
		t.Fatalf("first registration status = %d (body %s)", rec.Code, rec.Body.String())
	}
	registered := readRotationRow(t, db, providerID)

	clock = clock.Add(time.Minute)
	again := buildRequestBody(t, signer.priv, providerID, signer.addr, canonicalHot, uint64(clock.Unix()), [32]byte{0x72, 0x02})
	rec := post(again)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"unchanged"`) {
		t.Fatalf("unchanged request: status = %d body = %s, want 200 unchanged", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"pending_until_utc":"`+registered.pendingUntil+`"`) {
		t.Fatalf("unchanged request body %s does not carry the stored pending_until_utc %q", rec.Body.String(), registered.pendingUntil)
	}

	replay := post(again)
	if replay.Code != http.StatusBadRequest || !strings.Contains(replay.Body.String(), "nonce_replayed") {
		t.Fatalf("replayed unchanged request: status = %d body = %s, want 400 nonce_replayed", replay.Code, replay.Body.String())
	}
	if got := readRotationRow(t, db, providerID); got != registered {
		t.Fatalf("row changed: registered %+v, now %+v", registered, got)
	}
}

// TestServePayoutAddress_UnchangedAddressOnDisabledRowIs409 pins the gate
// order: the payout_allowed=0 check runs before the unchanged-address
// check, so a request for the address a disabled row already holds is a
// 409 payout_not_allowed, not a 200 "unchanged". The row and the nonce
// table stay as they were.
func TestServePayoutAddress_UnchangedAddressOnDisabledRowIs409(t *testing.T) {
	const providerID = "disabled-pid"
	hotWallet := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	canonicalHot, _ := CanonicalizeEIP55(hotWallet)
	db := openTestDB(t)
	svc := newServiceForTest(t, db, hotWallet, providerID, "tok", &fakePause{})
	clock := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return clock }
	router := newRouter(t, svc)
	signer := rotationSigners(t)["A"]

	if _, err := db.ExecContext(context.Background(), `
INSERT INTO provider_payout_addresses
  (provider_id, chain, address, payout_allowed, pending_until_utc,
   rotated_from, registered_at_utc, registered_against_hot_wallet)
VALUES (?, 'base-mainnet', ?, 0, ?, NULL, ?, ?)`,
		providerID, signer.addr, clock.Add(-time.Hour).Format(time.RFC3339Nano),
		clock.Add(-25*time.Hour).Format(time.RFC3339Nano), canonicalHot); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	before := readRotationRow(t, db, providerID)

	body := buildRequestBody(t, signer.priv, providerID, signer.addr, canonicalHot, uint64(clock.Unix()), [32]byte{0x73, 0x01})
	req := httptest.NewRequest(http.MethodPost, "/providers/"+providerID+"/payout-address", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "payout_not_allowed") {
		t.Fatalf("status = %d body = %s, want 409 payout_not_allowed", rec.Code, rec.Body.String())
	}
	if got := readRotationRow(t, db, providerID); got != before {
		t.Fatalf("row changed: before %+v, after %+v", before, got)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM provider_payout_address_nonces`); n != 0 {
		t.Fatalf("refused request kept %d nonce row(s)", n)
	}
	var allowed int
	if err := db.QueryRowContext(context.Background(),
		`SELECT payout_allowed FROM provider_payout_addresses WHERE provider_id=?`, providerID).Scan(&allowed); err != nil || allowed != 0 {
		t.Fatalf("payout_allowed = %d (err %v), want 0", allowed, err)
	}
}

// TestRotatedFromForRotation covers the §3.3 fallback rule in
// isolation, including the stored-value edge cases the HTTP flow
// cannot reach.
func TestRotatedFromForRotation(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	past := sql.NullString{String: now.Add(-time.Second).Format(time.RFC3339Nano), Valid: true}
	exact := sql.NullString{String: now.Format(time.RFC3339Nano), Valid: true}
	future := sql.NullString{String: now.Add(time.Second).Format(time.RFC3339Nano), Valid: true}
	stored := sql.NullString{String: "0xstored", Valid: true}
	current := sql.NullString{String: "0xcurrent", Valid: true}
	none := sql.NullString{}

	cases := []struct {
		name         string
		pendingUntil sql.NullString
		stored       sql.NullString
		want         sql.NullString
	}{
		{name: "no cooling-off recorded: current address", pendingUntil: none, stored: stored, want: current},
		{name: "cooling-off over: current address", pendingUntil: past, stored: stored, want: current},
		{name: "cooling-off ends now: current address", pendingUntil: exact, stored: none, want: current},
		{name: "still pending: stored fallback kept", pendingUntil: future, stored: stored, want: stored},
		{name: "still pending, no fallback: stays NULL", pendingUntil: future, stored: none, want: none},
		{name: "still pending, empty fallback: NULL", pendingUntil: future, stored: sql.NullString{Valid: true}, want: none},
		{name: "unreadable cooling-off: treated as pending", pendingUntil: sql.NullString{String: "not-a-time", Valid: true}, stored: none, want: none},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := rotatedFromForRotation("0xcurrent", tc.pendingUntil, tc.stored, now)
			if got != tc.want {
				t.Fatalf("rotatedFromForRotation = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestSelectReadyPayouts_CoolingOffPaysMaturedFallbackOrNothing pins
// §3.5 / §4.3 step 1 for the row shapes the §3.3 fallback rule can
// produce: while the current address is pending the runner selects
// the stored fallback, and selects nothing when there is none.
func TestSelectReadyPayouts_CoolingOffPaysMaturedFallbackOrNothing(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	canonicalHot, _ := CanonicalizeEIP55("0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359")
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)
	future := now.Add(24 * time.Hour).Format(time.RFC3339Nano)
	past := now.Add(-time.Hour).Format(time.RFC3339Nano)
	const (
		current  = "0xBbBbBbBbBbBbBbBbBbBbBbBbBbBbBbBbBbBbBbBb"
		fallback = "0xAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAaAa"
	)

	cases := []struct {
		providerID   string
		pendingUntil any
		rotatedFrom  any
		// wantEffective "" means the provider's ready row is not selected.
		wantEffective string
	}{
		{providerID: "pending-no-fallback", pendingUntil: future, rotatedFrom: nil, wantEffective: ""},
		{providerID: "pending-with-fallback", pendingUntil: future, rotatedFrom: fallback, wantEffective: fallback},
		{providerID: "matured-with-fallback", pendingUntil: past, rotatedFrom: fallback, wantEffective: current},
		{providerID: "matured-no-fallback", pendingUntil: past, rotatedFrom: nil, wantEffective: current},
		{providerID: "no-cooling-off-recorded", pendingUntil: nil, rotatedFrom: nil, wantEffective: current},
	}
	for _, tc := range cases {
		if _, err := db.ExecContext(ctx, `
INSERT INTO provider_payout_addresses
  (provider_id, chain, address, payout_allowed, pending_until_utc,
   rotated_from, registered_at_utc, registered_against_hot_wallet)
VALUES (?, 'base-mainnet', ?, 1, ?, ?, ?, ?)`,
			tc.providerID, current, tc.pendingUntil, tc.rotatedFrom, past, canonicalHot); err != nil {
			t.Fatalf("seed %s: %v", tc.providerID, err)
		}
		_ = insertReadyRow(t, db, tc.providerID, "settle:"+tc.providerID+":1")
	}

	rows, err := SelectReadyPayouts(ctx, db, canonicalHot, nowStr, 50)
	if err != nil {
		t.Fatalf("SelectReadyPayouts: %v", err)
	}
	got := map[string]sql.NullString{}
	for _, row := range rows {
		got[row.ProviderID] = row.EffectiveAddress
	}
	for _, tc := range cases {
		effective, selected := got[tc.providerID]
		if tc.wantEffective == "" {
			if selected {
				t.Errorf("%s: selected with effective address %+v, want not selected", tc.providerID, effective)
			}
			continue
		}
		if !selected || !effective.Valid || effective.String != tc.wantEffective {
			t.Errorf("%s: effective address = %+v (selected=%v), want %q", tc.providerID, effective, selected, tc.wantEffective)
		}
	}
}
