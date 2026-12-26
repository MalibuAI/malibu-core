package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Partner applications (SPEC-053). An account applies on one or both paths:
//
//   - api_reseller is accepted at once. It only tells us who the reseller is;
//     it changes no price, limit or permission.
//   - unlimited waits in review until an operator approves it with the agreed
//     code, share and term, which creates the partner record, or rejects it.
//
// An account has at most one application per path that is not rejected.
// Submitting the reseller form again updates it in place.
const partnerApplicationSchema = `
CREATE TABLE IF NOT EXISTS partner_applications (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    path TEXT NOT NULL CHECK(path IN ('api_reseller','unlimited')),
    status TEXT NOT NULL CHECK(status IN ('accepted','in_review','approved','rejected')),
    company TEXT NOT NULL,
    website TEXT NOT NULL DEFAULT '',
    contact TEXT NOT NULL,
    description TEXT NOT NULL,
    expected_volume TEXT NOT NULL,
    promotion TEXT NOT NULL DEFAULT '',
    needs_integration INTEGER NOT NULL DEFAULT 0 CHECK(needs_integration IN (0,1)),
    preferred_code TEXT NOT NULL DEFAULT '',
    terms_version TEXT NOT NULL,
    partner_code TEXT NOT NULL DEFAULT '',
    share_bps INTEGER NOT NULL DEFAULT 0,
    term_days INTEGER NOT NULL DEFAULT 0,
    decided_by TEXT NOT NULL DEFAULT '',
    decision_note TEXT NOT NULL DEFAULT '',
    decided_at_utc TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS partner_application_terms (
    application_id INTEGER NOT NULL,
    terms_version TEXT NOT NULL,
    accepted_at_utc TEXT NOT NULL,
    PRIMARY KEY (application_id, terms_version)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_partner_applications_open ON partner_applications(account_id, path) WHERE status <> 'rejected';
CREATE INDEX IF NOT EXISTS idx_partner_applications_status ON partner_applications(status, id);
`

const (
	PartnerPathAPIReseller = "api_reseller"
	PartnerPathUnlimited   = "unlimited"

	PartnerApplicationAccepted = "accepted"
	PartnerApplicationInReview = "in_review"
	PartnerApplicationApproved = "approved"
	PartnerApplicationRejected = "rejected"

	// PartnerApplicationPageSize is how many applications one operator list
	// page holds.
	PartnerApplicationPageSize = 100

	// partnerDirectEnrollment is decided_by when an operator enrolled the
	// partner directly instead of deciding the application. No operator name can
	// equal it, because partnerDeciderPattern refuses parentheses.
	partnerDirectEnrollment = "(direct enrollment)"
)

var (
	ErrPartnerApplicationInvalid  = errors.New("partner application: invalid input")
	ErrPartnerApplicationNotFound = errors.New("partner application: not found")
	ErrPartnerApplicationExists   = errors.New("partner application: one is already open for this path")
	ErrPartnerApplicationDecided  = errors.New("partner application: not in review")

	partnerDeciderPattern = regexp.MustCompile(`^[A-Za-z0-9 _.@-]{1,64}$`)
)

// PartnerApplicationForm is what the applicant fills in. Every text is stored
// and returned as plain text.
type PartnerApplicationForm struct {
	Path             string `json:"path"`
	Company          string `json:"company"`
	Website          string `json:"website"`
	Contact          string `json:"contact"`
	Description      string `json:"description"`
	ExpectedVolume   string `json:"expected_volume"`
	Promotion        string `json:"promotion"`
	NeedsIntegration bool   `json:"needs_integration"`
	PreferredCode    string `json:"preferred_code"`
	TermsVersion     string `json:"terms_version"`
}

// PartnerApplicationStatus is the applicant's view of an application. The
// operator's name and note are never part of it.
type PartnerApplicationStatus struct {
	PartnerApplicationForm
	Status       string `json:"status"`
	PartnerCode  string `json:"partner_code"`
	DecidedAtUTC string `json:"decided_at_utc"`
	CreatedAtUTC string `json:"created_at_utc"`
	UpdatedAtUTC string `json:"updated_at_utc"`
}

// PartnerApplication is the operator's view.
type PartnerApplication struct {
	ID        int64  `json:"id"`
	AccountID string `json:"account_id"`
	PartnerApplicationStatus
	ShareBps     int    `json:"unlimited_share_bps"`
	TermDays     int    `json:"attribution_term_days"`
	DecidedBy    string `json:"decided_by"`
	DecisionNote string `json:"decision_note"`
}

// PartnerApproval carries the terms agreed with an Unlimited applicant. There
// are no defaults: every partner's terms are agreed one by one.
type PartnerApproval struct {
	Code      string
	ShareBps  int
	TermDays  int
	DecidedBy string
	Note      string
}

// invisibleApplicationRunes render as nothing: fillers, zero-width spaces and
// tag characters. Zero-width joiners and variation selectors are kept, because
// emoji and some scripts need them.
var invisibleApplicationRunes = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x00ad, Hi: 0x00ad, Stride: 1}, {Lo: 0x034f, Hi: 0x034f, Stride: 1}, {Lo: 0x115f, Hi: 0x1160, Stride: 1},
		{Lo: 0x17b4, Hi: 0x17b5, Stride: 1}, {Lo: 0x180e, Hi: 0x180e, Stride: 1}, {Lo: 0x200b, Hi: 0x200b, Stride: 1},
		{Lo: 0x2060, Hi: 0x206f, Stride: 1}, {Lo: 0x2800, Hi: 0x2800, Stride: 1},
		{Lo: 0x3164, Hi: 0x3164, Stride: 1}, {Lo: 0xfeff, Hi: 0xfeff, Stride: 1}, {Lo: 0xffa0, Hi: 0xffa0, Stride: 1},
		{Lo: 0xfff0, Hi: 0xfffb, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x1bca0, Hi: 0x1bca3, Stride: 1}, {Lo: 0x1d173, Hi: 0x1d17a, Stride: 1}, {Lo: 0xe0000, Hi: 0xe00ff, Stride: 1},
		{Lo: 0xe01f0, Hi: 0xe0fff, Stride: 1},
	},
	LatinOffset: 1,
}

// cleanApplicationText returns s as visible plain text: tabs and Unicode line separators become spaces, and
// text-direction and invisible characters, which could disguise what an
// operator reads, are dropped. It reports false for other control characters, a
// length outside minLen..maxLen, or a required text without a letter or digit.
// Line breaks are allowed only when multiline.
func cleanApplicationText(s string, minLen, maxLen int, multiline bool) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	if multiline {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	readable, allowed := minLen == 0, true
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\u2028' || r == '\u2029':
			return ' '
		case unicode.In(r, unicode.Bidi_Control, invisibleApplicationRunes):
			return -1
		case unicode.IsControl(r) && (r != '\n' || !multiline):
			allowed = false
		}
		readable = readable || unicode.IsLetter(r) || unicode.IsDigit(r)
		return r
	}, strings.TrimSpace(s)))
	n := utf8.RuneCountInString(s)
	return s, allowed && readable && n >= minLen && n <= maxLen
}

func (f PartnerApplicationForm) normalize() (PartnerApplicationForm, error) {
	unlimited := f.Path == PartnerPathUnlimited
	if !unlimited && f.Path != PartnerPathAPIReseller {
		return f, ErrPartnerApplicationInvalid
	}
	valid := true
	clean := func(dst *string, minLen, maxLen int, multiline bool) {
		v, ok := cleanApplicationText(*dst, minLen, maxLen, multiline)
		*dst, valid = v, valid && ok
	}
	clean(&f.TermsVersion, 1, 32, false)
	clean(&f.Company, 1, 120, false)
	// An address needs no joiners, and they can hide in one.
	f.Website = strings.NewReplacer("\u200c", "", "\u200d", "").Replace(f.Website)
	clean(&f.Website, 0, 200, false)
	clean(&f.Contact, 3, 200, false)
	clean(&f.Description, 1, 1000, true)
	clean(&f.ExpectedVolume, 1, 120, false)
	if unlimited {
		clean(&f.Promotion, 1, 1000, true)
		if f.PreferredCode = strings.TrimSpace(f.PreferredCode); f.PreferredCode != "" {
			code, err := NormalizePartnerCode(f.PreferredCode)
			f.PreferredCode, valid = code, valid && err == nil
		}
	} else if f.Promotion != "" || f.NeedsIntegration || f.PreferredCode != "" {
		valid = false
	}
	if !valid {
		return f, ErrPartnerApplicationInvalid
	}
	return f, nil
}

const partnerApplicationCols = `id,account_id,path,status,company,website,contact,description,expected_volume,promotion,needs_integration,preferred_code,terms_version,partner_code,share_bps,term_days,decided_by,decision_note,decided_at_utc,created_at_utc,updated_at_utc`

func scanPartnerApplication(row interface{ Scan(...any) error }) (PartnerApplication, error) {
	var a PartnerApplication
	err := row.Scan(&a.ID, &a.AccountID, &a.Path, &a.Status, &a.Company, &a.Website, &a.Contact, &a.Description,
		&a.ExpectedVolume, &a.Promotion, &a.NeedsIntegration, &a.PreferredCode, &a.TermsVersion, &a.PartnerCode,
		&a.ShareBps, &a.TermDays, &a.DecidedBy, &a.DecisionNote, &a.DecidedAtUTC, &a.CreatedAtUTC, &a.UpdatedAtUTC)
	return a, err
}

func getPartnerApplicationQ(ctx context.Context, q allowanceDB, id int64) (PartnerApplication, error) {
	a, err := scanPartnerApplication(q.QueryRowContext(ctx, `SELECT `+partnerApplicationCols+` FROM partner_applications WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PartnerApplication{}, ErrPartnerApplicationNotFound
	}
	if err != nil {
		return PartnerApplication{}, fmt.Errorf("partner application: load: %w", err)
	}
	return a, nil
}

// SubmitPartnerApplication records an application. A reseller who already
// applied updates that application while it is accepted. On the unlimited path it returns
// ErrPartnerApplicationExists while one is not rejected, and ErrPartnerExists
// when the account is already a partner.
func (s *Store) SubmitPartnerApplication(ctx context.Context, accountID string, form PartnerApplicationForm, now time.Time) (PartnerApplicationStatus, error) {
	form, err := form.normalize()
	if err != nil || !unlimitedAccountIDPattern.MatchString(accountID) {
		return PartnerApplicationStatus{}, ErrPartnerApplicationInvalid
	}
	status := PartnerApplicationAccepted
	if form.Path == PartnerPathUnlimited {
		status = PartnerApplicationInReview
	}
	stamp := utcNow(now).Format(time.RFC3339Nano)
	var out PartnerApplication
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var openID int64
		err := conn.QueryRowContext(ctx, `SELECT id FROM partner_applications WHERE account_id=? AND path=? AND status<>'rejected'`, accountID, form.Path).Scan(&openID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("partner application: open: %w", err)
		}
		if err == nil {
			if form.Path != PartnerPathAPIReseller {
				return ErrPartnerApplicationExists
			}
			// Reseller applications are accepted on submission and never decided.
			// A row in any other state is not the applicant's to change.
			res, err := conn.ExecContext(ctx, `UPDATE partner_applications SET company=?, website=?, contact=?, description=?, expected_volume=?, terms_version=?, updated_at_utc=? WHERE id=? AND status=?`,
				form.Company, form.Website, form.Contact, form.Description, form.ExpectedVolume, form.TermsVersion, stamp, openID, PartnerApplicationAccepted)
			if err != nil {
				return fmt.Errorf("partner application: update: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil {
				return fmt.Errorf("partner application: update: %w", err)
			} else if n == 0 {
				return ErrPartnerApplicationExists
			}
			if err := recordPartnerTermsTx(ctx, conn, openID, form.TermsVersion, stamp); err != nil {
				return err
			}
			out, err = getPartnerApplicationQ(ctx, conn, openID)
			return err
		}
		if form.Path == PartnerPathUnlimited {
			if enrolled, err := hasRow(ctx, conn, "partner application enrolled", `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id=?1)`, accountID); err != nil {
				return err
			} else if enrolled {
				return ErrPartnerExists
			}
		}
		res, err := conn.ExecContext(ctx, `
INSERT INTO partner_applications (account_id,path,status,company,website,contact,description,expected_volume,promotion,needs_integration,preferred_code,terms_version,created_at_utc,updated_at_utc)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			accountID, form.Path, status, form.Company, form.Website, form.Contact, form.Description, form.ExpectedVolume,
			form.Promotion, form.NeedsIntegration, form.PreferredCode, form.TermsVersion, stamp, stamp)
		if err != nil {
			return fmt.Errorf("partner application: insert: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("partner application: id: %w", err)
		}
		if err := recordPartnerTermsTx(ctx, conn, id, form.TermsVersion, stamp); err != nil {
			return err
		}
		out, err = getPartnerApplicationQ(ctx, conn, id)
		return err
	})
	if err != nil {
		return PartnerApplicationStatus{}, err
	}
	return out.PartnerApplicationStatus, nil
}

// recordPartnerTermsTx keeps when an application first accepted each terms
// version, because an update replaces the version on the application itself.
func recordPartnerTermsTx(ctx context.Context, conn *sql.Conn, id int64, version, stamp string) error {
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO partner_application_terms (application_id,terms_version,accepted_at_utc) VALUES (?,?,?)`, id, version, stamp); err != nil {
		return fmt.Errorf("partner application: record terms: %w", err)
	}
	return nil
}

// PartnerApplicationsFor returns the account's latest application on each path.
func (s *Store) PartnerApplicationsFor(ctx context.Context, accountID string) ([]PartnerApplicationStatus, error) {
	apps, err := s.queryPartnerApplications(ctx, `WHERE id IN (SELECT MAX(id) FROM partner_applications WHERE account_id = ? GROUP BY path) ORDER BY path`, accountID)
	if err != nil {
		return nil, err
	}
	out := make([]PartnerApplicationStatus, 0, len(apps))
	for _, a := range apps {
		out = append(out, a.PartnerApplicationStatus)
	}
	return out, nil
}

// ListPartnerApplications returns up to PartnerApplicationPageSize
// applications, newest first, optionally with one status and only those with an
// id below beforeID (0 starts at the newest).
func (s *Store) ListPartnerApplications(ctx context.Context, status string, beforeID int64) ([]PartnerApplication, error) {
	switch status {
	case "", PartnerApplicationAccepted, PartnerApplicationInReview, PartnerApplicationApproved, PartnerApplicationRejected:
	default:
		return nil, ErrPartnerApplicationInvalid
	}
	if beforeID < 0 {
		return nil, ErrPartnerApplicationInvalid
	}
	return s.queryPartnerApplications(ctx, `WHERE (?1 = '' OR status = ?1) AND (?2 = 0 OR id < ?2) ORDER BY id DESC LIMIT ?3`,
		status, beforeID, PartnerApplicationPageSize)
}

func (s *Store) queryPartnerApplications(ctx context.Context, where string, args ...any) ([]PartnerApplication, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+partnerApplicationCols+` FROM partner_applications `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("partner application: list: %w", err)
	}
	defer rows.Close()
	out := []PartnerApplication{}
	for rows.Next() {
		a, err := scanPartnerApplication(rows)
		if err != nil {
			return nil, fmt.Errorf("partner application: scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ApprovePartnerApplication creates the partner with the agreed terms and marks
// the application approved, in one transaction. Repeating the same approval
// returns the recorded result and changes nothing; any other decision on a
// decided application, or on one closed by a direct enrollment, is
// ErrPartnerApplicationDecided.
func (s *Store) ApprovePartnerApplication(ctx context.Context, id int64, in PartnerApproval, now time.Time) (PartnerApplication, error) {
	code, err := NormalizePartnerCode(in.Code)
	if err != nil || in.ShareBps < 1 || !validPartnerTerms(in.ShareBps, in.TermDays, "") {
		return PartnerApplication{}, ErrPartnerInvalid
	}
	return s.decidePartnerApplication(ctx, id, PartnerApplicationApproved, in.DecidedBy, in.Note, now,
		func(a PartnerApplication) bool {
			return a.DecidedBy != partnerDirectEnrollment && a.PartnerCode == code && a.ShareBps == in.ShareBps && a.TermDays == in.TermDays
		},
		func(conn *sql.Conn, a *PartnerApplication) error {
			p, err := createPartnerTx(ctx, conn, Partner{
				Code: code, AccountID: a.AccountID, UnlimitedShareBps: in.ShareBps, AttributionTermDays: in.TermDays,
				Enabled: true, Notes: fmt.Sprintf("application %d", a.ID),
			}, now)
			if err != nil {
				return err
			}
			a.PartnerCode, a.ShareBps, a.TermDays = p.Code, p.UnlimitedShareBps, p.AttributionTermDays
			return nil
		})
}

// RejectPartnerApplication marks an application in review as rejected. The
// account may apply again. Repeating it changes nothing.
func (s *Store) RejectPartnerApplication(ctx context.Context, id int64, decidedBy, note string, now time.Time) (PartnerApplication, error) {
	return s.decidePartnerApplication(ctx, id, PartnerApplicationRejected, decidedBy, note, now,
		func(PartnerApplication) bool { return true },
		func(*sql.Conn, *PartnerApplication) error { return nil })
}

// decidePartnerApplication moves an application from in_review to status.
// apply runs in the same transaction; same reports whether an application
// already in status carries this very decision.
func (s *Store) decidePartnerApplication(ctx context.Context, id int64, status, decidedBy, note string, now time.Time,
	same func(PartnerApplication) bool, apply func(*sql.Conn, *PartnerApplication) error) (PartnerApplication, error) {
	decidedBy = strings.TrimSpace(decidedBy)
	note, ok := cleanApplicationText(note, 0, 500, true)
	if !ok || !partnerDeciderPattern.MatchString(decidedBy) {
		return PartnerApplication{}, ErrPartnerApplicationInvalid
	}
	stamp := utcNow(now).Format(time.RFC3339Nano)
	var out PartnerApplication
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		a, err := getPartnerApplicationQ(ctx, conn, id)
		if err != nil {
			return err
		}
		if a.Status == status && same(a) {
			out = a
			return nil
		}
		if a.Status != PartnerApplicationInReview {
			return ErrPartnerApplicationDecided
		}
		if err := apply(conn, &a); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE partner_applications SET status=?, partner_code=?, share_bps=?, term_days=?, decided_by=?, decision_note=?, decided_at_utc=?, updated_at_utc=? WHERE id=?`,
			status, a.PartnerCode, a.ShareBps, a.TermDays, decidedBy, note, stamp, stamp, id); err != nil {
			return fmt.Errorf("partner application: decide: %w", err)
		}
		out, err = getPartnerApplicationQ(ctx, conn, id)
		return err
	})
	if err != nil {
		return PartnerApplication{}, err
	}
	return out, nil
}

// closeApplicationOfEnrolledPartnerTx marks the account's Unlimited application
// in review as approved on the partner's terms, for a partner an operator
// created or switched on directly. Without it that application could only be
// rejected. A partner that is off or has no share leaves it in review. The
// unique open index allows one such application, and a decided one never
// changes here. Those routes take no name, so the record says how it was
// closed instead of naming someone who approved it.
func closeApplicationOfEnrolledPartnerTx(ctx context.Context, conn *sql.Conn, p Partner, now time.Time) error {
	if !p.Enabled || p.UnlimitedShareBps < 1 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE partner_applications
   SET status='approved', partner_code=?1, share_bps=?2, term_days=?3, decided_by=?6, decided_at_utc=?4, updated_at_utc=?4
 WHERE account_id=?5 AND path='unlimited' AND status='in_review'`,
		p.Code, p.UnlimitedShareBps, p.AttributionTermDays, utcNow(now).Format(time.RFC3339Nano), p.AccountID, partnerDirectEnrollment); err != nil {
		return fmt.Errorf("partner application: close for enrolled partner: %w", err)
	}
	return nil
}
