package sqlite

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestInstantSignupPrepaidBackfillMigration(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := fixedTime()

	for _, acct := range []storage.Account{
		{AccountID: "acct_inst_legacy", Status: "active", QuotaClass: "default", ConcurrencyClass: "instant_signup", CreatedAt: now},
		{AccountID: "acct_inst_bare", Status: "active", QuotaClass: "default", ConcurrencyClass: "instant_signup", CreatedAt: now},
		{AccountID: "acct_legacy_identity_only", Status: "active", QuotaClass: "default", ConcurrencyClass: "instant_signup", CreatedAt: now},
		{AccountID: "acct_github_regular", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_inst_dual", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acctXinstYother", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "ACCT_INST_upper", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_inst_wholesale", Status: "active", QuotaClass: "wholesale", ConcurrencyClass: "default", CreatedAt: now},
	} {
		if err := store.CreateAccount(ctx, acct); err != nil {
			t.Fatalf("CreateAccount %s: %v", acct.AccountID, err)
		}
	}
	for _, id := range []storage.AccountIdentity{
		{AccountID: "acct_inst_legacy", Provider: "instant_email", ProviderUserID: "legacy@example-mail.io", Email: "legacy@example-mail.io", CreatedAt: now},
		{AccountID: "acct_legacy_identity_only", Provider: "instant_email", ProviderUserID: "idonly@example-mail.io", Email: "idonly@example-mail.io", CreatedAt: now},
		{AccountID: "acct_github_regular", Provider: "github", ProviderUserID: "12345", Email: "gh@example-mail.io", CreatedAt: now},
		{AccountID: "acct_inst_dual", Provider: "instant_email", ProviderUserID: "dual@example-mail.io", Email: "dual@example-mail.io", CreatedAt: now},
		{AccountID: "acct_inst_dual", Provider: "github", ProviderUserID: "67890", Email: "dual@example-mail.io", CreatedAt: now},
	} {
		if err := store.AddAccountIdentity(ctx, id); err != nil {
			t.Fatalf("AddAccountIdentity %+v: %v", id, err)
		}
	}

	// Simulate upgrading a pre-change database by clearing the one-shot marker.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM runtime_config WHERE key = ?`, instantSignupPrepaidMigrationKey); err != nil {
		t.Fatalf("clear migration marker: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for id, want := range map[string]string{
		"acct_inst_legacy":          "prepaid",
		"acct_inst_bare":            "prepaid",
		"acct_legacy_identity_only": "prepaid",
		"acct_github_regular":       "default",
		"acct_inst_dual":            "default",
		"acctXinstYother":           "default",
		"ACCT_INST_upper":           "default",
		"acct_inst_wholesale":       "wholesale",
	} {
		acct, err := store.LookupAccount(ctx, id)
		if err != nil || acct.QuotaClass != want {
			t.Fatalf("LookupAccount(%s) = (%+v, %v), want quota_class=%s", id, acct, err, want)
		}
	}
	var marker string
	if err := store.db.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = ?`, instantSignupPrepaidMigrationKey).Scan(&marker); err != nil || marker != "done" {
		t.Fatalf("migration marker = (%q, %v), want done", marker, err)
	}

	// Subsequent manual overrides must survive restarts/re-migrations.
	if _, err := store.db.ExecContext(ctx, `UPDATE accounts SET quota_class = 'default' WHERE account_id = 'acct_inst_legacy'`); err != nil {
		t.Fatalf("manual override: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	acct, err := store.LookupAccount(ctx, "acct_inst_legacy")
	if err != nil || acct.QuotaClass != "default" {
		t.Fatalf("manual override lost: LookupAccount=(%+v, %v), want default", acct, err)
	}

	// Schema version remains at maxKnownSchemaVersion (no bump).
	var maxVer int
	if err := store.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil || maxVer != maxKnownSchemaVersion {
		t.Fatalf("schema_migrations MAX(version)=(%d, %v), want %d", maxVer, err, maxKnownSchemaVersion)
	}
}

func TestCreateInstantSignupAccountReservedDefaultsToPrepaid(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := fixedTime()
	kh := sha256.Sum256([]byte("mp_inst_default_test"))
	err := store.CreateInstantSignupAccountReserved(
		ctx,
		&storage.InstantSignupReservation{
			WindowStart: now.Add(-24 * time.Hour),
			GlobalLimit: 100,
			IPKey:       "v4:203.0.113.10",
			IPLimit:     10,
			SubnetKey:   "v4:203.0.113.0/24",
			SubnetLimit: 20,
			EmailKey:    "email:defaulttest",
			EmailLimit:  3,
			ProbeLimit:  10,
		},
		storage.Account{AccountID: "acct_inst_empty_qc", Status: "active", ConcurrencyClass: "instant_signup", CreatedAt: now},
		storage.AccountIdentity{AccountID: "acct_inst_empty_qc", Provider: "instant_email", ProviderUserID: "emptyqc@example-mail.io", Email: "emptyqc@example-mail.io", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_empty_qc", AccountID: "acct_inst_empty_qc", ClientIP: "203.0.113.10", Provider: "instant_email", CreatedAt: now},
		storage.APIKey{KeyID: "key_empty_qc", AccountID: "acct_inst_empty_qc", KeyHash: kh[:], KeyHashPrefix: "mp_inst", Status: "active", CreatedAt: now},
	)
	if err != nil {
		t.Fatalf("CreateInstantSignupAccountReserved: %v", err)
	}
	acct, err := store.LookupAccount(ctx, "acct_inst_empty_qc")
	if err != nil || acct.QuotaClass != "prepaid" {
		t.Fatalf("LookupAccount=(%+v, %v), want quota_class=prepaid", acct, err)
	}
}
