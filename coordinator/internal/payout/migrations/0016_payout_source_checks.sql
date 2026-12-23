-- SPEC-016 §4.3 step 5a — the ready rows the runner cannot send because of
-- their source credits. The row stays ready, so the result is kept here: the
-- check is repeated only after next_check_at_utc or when inputs, what could end
-- it, has another value, and a mismatch pages once per 24 hours
-- (paged_at_utc, empty before the first page).
CREATE TABLE IF NOT EXISTS payout_source_checks (
    payout_id          INTEGER PRIMARY KEY,
    state              TEXT NOT NULL CHECK(state IN ('on_hold', 'mismatch')),
    next_check_at_utc  TEXT NOT NULL,
    inputs             TEXT NOT NULL,
    paged_at_utc       TEXT NOT NULL DEFAULT ''
);
