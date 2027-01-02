# Gateway settlement journal adoption

This runbook covers the replicated settlement journal of the gateway pair
(SPEC-006 "Settlement journal adoption"): what the adoption states mean, what
an operator may do in each, and what to check before a roll, a rollback, a
database snapshot or an import. It applies only where
`MACPROVIDER_GATEWAY_JOURNAL_REPLICATION=on`; the flag is off by default.
Hosts, instance names and secret values stay in the private operator
checklist, never here. Below, `<primary-instance>` is the primary's instance
origin (the one `gateway-roll.sh --primary-instance-url` takes) and
`<data-dir>` the directory of the gateway's main database.

## 1. Background

A standby with the flag on copies the primary's settlement journal into
`<data-dir>/settlement-journal-replica/` (the mirror). After an unplanned
promotion (no `sync_final`, the former primary unreachable) the new primary
settles the former primary's unfinished bills from that mirror: it
**adopts** it. While the adoption runs:

- the primary serves buyers normally;
- `POST /admin/replication/fence` answers `409 journal_adoption_pending`, so
  no planned switch (and no roll) can start;
- demote-reset refuses.

The adoption is driven by two marker files in the mirror: `adopt.pending`
(adopt on its own) and `adopt.blocked` (wait for an operator). Blocked wins
when both exist.

Seals the adoption writes land in segments named `effects-...-adopt.jsonl`.
A mirror can also carry such segments copied from the former primary (a
blue/green peer sweep wrote them there). Those are not the adoption's own:
the marker lists them in `inherited_adopter_segments` (written at the
promotion; the forced route adds every `-adopt` segment present then, so
one left by an adoption cut short by a role change is re-checked too), and
the effects they seal are re-checked against this database copy like the
former primary's own seals. A marker without that field (written by an
older binary or by hand, rewritten after it was unreadable, more than 512
names, or the listing failed) makes the adopter take every `-adopt`
segment present when it first opens the mirror as copied and write that
list into `adopt.pending`, so later opens and restarts keep it. Do not roll
the primary back to a binary older than this while `journal_adoption.state`
is `pending`: it ignores the list and trusts every `-adopt` seal again.

## 2. Where to look

| Source | What it shows |
|---|---|
| `GET <primary-instance>/admin/replication/status` (monitor or replication key) | `journal_adoption`: `state` (`none`, `blocked`, `pending`, `done`), `reason` (when blocked), `unsealed`, `revalidate_remaining`, `quarantined`, `source_database`, `held_mirror`, `last_error` (`adoption_pass_failed`), and from the promotion `promoted_at`, `promote_mirror_lag_bytes`, `promote_mirror_lag_seconds`, `promote_mirror_last_error`. A pending adoption also counts in `journal_pending` (at least 1) and `journal_quarantined`. |
| Primary `/metrics` (loopback scraper or read key) | `gateway_settlement_journal_adoption_state{state}`, `gateway_settlement_journal_adoption_blocked{reason}`, `_unsealed`, `_revalidate_remaining`, `_quarantined`, `_age_seconds`, `_held_mirror`, `_pass_failures_total`. `_age_seconds` exists only while pending or blocked and when the marker records a promotion time (not for markers written at a standby start, by an operator, or unreadable ones). The three counts come from the last successful pass: they read 0 after a start until a pass has scanned the mirror and while every pass fails, so the state, not the counts, says whether an adoption is done. |
| Standby status and `/metrics` | `journal_replica.held_for_adoption`, `held_source_database`, `last_error`; `gateway_settlement_journal_replica_held`, `_lag_seconds`, `_lag_bytes`. |
| `gateway -journal-status <data-dir>/settlement-journal` | Read-only counts for a journal and the mirror beside it and its held copy (section 9). |
| `gateway-roll.sh` | Warns on a pending or blocked adoption and on held mirrors in its status checks; names `journal_adoption_pending` when a fence is refused for it. |

The `promote_mirror_*` fields say how complete the mirror may be. Read them
with care:

- `promote_mirror_lag_bytes` is only as fresh as the follower's last
  successful listing. When the final pull failed (`promote_mirror_last_error`
  set, typically `unreachable` for a primary that died) it is a lower bound,
  often 0, even if the former primary wrote more after that listing.
- `promote_mirror_lag_seconds` is the time from the mirror's last complete
  catch-up to the promotion (absent: it never caught up). Whatever the former
  primary wrote in that window, plus one pull interval, may be missing from
  the mirror, whatever `lag_bytes` says.

So when `promote_mirror_last_error` is set, or `promote_mirror_lag_seconds`
is more than a few seconds, or absent, reconcile the coordinator's holds and
bills of that window by hand: the adoption cannot settle effects the mirror
never received (the coordinator's reapers close their holds in the end).

Suggested alerts:

- `gateway_settlement_journal_adoption_state{state="blocked"} == 1` for more
  than 15 minutes: an operator decision is waiting.
- `gateway_settlement_journal_adoption_state{state="pending"} == 1` held for
  4 h 30 min (past the longest grace of section 4): the adoption is stuck.
  Alert on how long the state stays pending, not on `_age_seconds`: that
  counts from the promotion recorded in the marker, so it is absent for a
  forced adoption of a mirror without a readable marker, and already large
  for a mirror force-adopted long after its promotion.
- `gateway_settlement_journal_adoption_quarantined > 0`: see section 6.
- `increase(gateway_settlement_journal_adoption_pass_failures_total[15m]) > 0`
  with `journal_adoption.last_error` set: passes fail (the log line
  `journal adoption pass failed` has the cause; see section 7 for an
  unreadable main identity).
- `gateway_settlement_journal_adoption_held_mirror == 1` or
  `gateway_settlement_journal_replica_held == 1`: section 11.

## 3. Blocked reasons

| Reason | Meaning | Allowed |
|---|---|---|
| `peer_answered` | The former primary still answered on the peer channel at the promotion. | Force-adopt once it is stopped (section 5), or discard. |
| `not_automatic_role` | The promoted standby had no automatic role, so no peer verdict was recorded. | Force-adopt once the former primary is stopped, or discard. |
| `promote_retried` | The promotion finished on a retry after a partial commit; its peer verdict may be stale. | Force-adopt once the former primary is stopped, or discard. |
| `stale_marker` | The mirror already carried a marker from an earlier promotion, or a gateway starting as a standby blocked a pending one. | Force-adopt once the former primary is stopped (an adoption of already settled effects only re-checks them), or discard and settle by hand. |
| `held_while_standby` | A mirror that was pending when this gateway became a standby (held copy), or a blocked marker without a reason. | Force-adopt once the former primary is stopped, or discard. |
| `marker_unreadable` | A marker could not be read. | Force-adopt (no watermark is known, so every sealed settle effect is re-checked: slower, same result), or discard. |
| `planned_mark_present` | The mirror's primary left through a planned switch (`sync_final`) and settled its own effects. | The route refuses adoption (`journal_mirror_planned_promote`). Discard. |
| `archived_during_promote` | The follower archived a mirror during the promotion, so this mirror may be incomplete. | Not adoptable (`journal_mirror_not_adoptable`). Discard and settle by hand; look at the newest `settlement-journal-replica.<unix-ts>` archive too. |
| `source_unknown` | The mirror does not say which database it follows. | Not adoptable. Discard and settle by hand. |
| `source_mismatch` | The mirror follows another database than the promoted main database, or, at open, than this primary's main database (a database imported or replaced under a pending mirror gets a new identity at its next start). | Not adoptable. Discard and settle by hand. |

`source_mismatch` has one rare variant on a database that was **not**
replaced: if the primary crashes during its first start after the promotion,
between writing the new generation and its identity file, the next start
makes a new identity and a legitimate adoption blocks as `source_mismatch`.
The log of that first start shows `new database identity (identity file
missing or not matching the database)` right after a crash. It is still not
adoptable through the route (the main database id no longer equals the
mirror's source): discard and settle by hand.

`other` in the metric label is a reason this build does not write (a marker
edited by hand).

For an adoptable reason, prefer force-adopting once the former primary is
stopped: the adoption also re-checks sealed effects, which a discard does
not. Discard is for the refused reasons, or when the mirror must not touch
this database.

"Settle by hand" covers two sets of the discarded mirror's effects:

- every effect still unsealed: a bill or hold the former primary did not
  finish;
- every settle effect and video admit sealed at or after the marker's
  `db_watermark` less `revalidate_margin_seconds` (at least 5 minutes), or
  every sealed one when the marker has no `db_watermark`: a seal proves only
  that the former primary's database had the bill, and the promoted copy may
  predate it.

Reconcile each against the coordinator and this database before it counts as
done. `gateway -journal-status <mirror-dir>` counts only the first set
(unsealed and quarantined), so "nothing unsealed" does not mean nothing to
settle. The discarded directory keeps the records. Add to both sets the
window of section 2 when the mirror may be incomplete.

## 4. Pending adoption and the switch-back window

A pending adoption settles decided effects at once, but keeps a grace window
for anything that may still have been running on the former primary:

- a routed hold without its close waits the longest routed request bound
  plus 2 minutes (62 minutes with the default 60-minute stream ceiling),
  never less than the Unlimited budget plus 2 minutes;
- a video job whose row is missing from this database copy waits 4 h
  10 minutes before its hold is refunded.

So a switch back to the former primary (or any roll) is refused with
`409 journal_adoption_pending` for about 1 h after an unplanned promotion,
and up to about 4 h 10 min when a video job was in flight. This is expected.
`gateway-roll.sh --mode fence` (and `switch` when the adoption starts after
its status check) stops with `the primary has not finished adopting the
former primary's settlement journal (journal_adoption_pending); it is NOT
fenced and still serves`: the primary
still serves, nothing needs undoing. Wait until `journal_adoption.state` is
`done`, then roll again. `--mode switch` and the zero-SSH `--mode roll` (with `--standby-url`) check
the primary's status first and stop before deploying or fencing anything
while `journal_adoption.state` is `pending` (`Nothing was deployed or
fenced`). The older roll and rollback path without `--standby-url` reads
the primary's status the same way before it deploys the standby and stops
with the same message. If the script instead says the
primary `did not report itself unfenced` (the primary was already fenced,
for example by an earlier attempt, or an adoption was started during the
fence's preparation), read `/admin/replication/status` and either fence
again once the adoption is done or unfence.

## 5. Force-adopting a blocked mirror

```
POST <primary-instance>/admin/replication/adopt-journal
Authorization: Bearer <replication key>
{"confirm":"former-primary-stopped-adopt-journal","force":true}
```

There is no unforced adoption: a peer that is silent now proves nothing
about the former primary. Send it only when all of these hold:

- the former primary is stopped and will not start again with its own
  databases and journal (its machine or instance is stopped, or it is held,
  or it was reset with demote-reset): otherwise it may settle the same
  effects itself;
- the reason is not one of `planned_mark_present`, `archived_during_promote`,
  `source_unknown`, `source_mismatch` (those are refused anyway);
- the mirror follows this primary's main database (`journal_adoption.
  source_database` equals the primary's main database id; the route refuses
  otherwise with `journal_mirror_source_mismatch`).

The adoption then runs as pending (section 4) and resumes after a restart.
Refusals: `400 invalid_adopt_confirmation` (wrong phrase, or no `force`),
and `409` with `journal_adoption_running`, `journal_adoption_done`,
`journal_adoption_not_blocked` (discard of a mirror that is not blocked),
`journal_mirror_absent`, `journal_mirror_source_unknown`,
`journal_mirror_planned_promote`, `journal_mirror_source_mismatch`,
`journal_mirror_not_adoptable`, `journal_replication_off`,
`replication_not_primary`, `replication_fenced`. `500 adopt_journal_failed`
means writing the marker or renaming failed (the log has the cause).

To discard a blocked mirror instead (its effects are then settled by hand),
first copy its `adopt.blocked` somewhere safe: the discard removes it, and
its `db_watermark` and `revalidate_margin_seconds` bound the sealed effects
to settle by hand (section 3). Without them every sealed settle effect and
video admit of the mirror is in that set.

```
{"confirm":"discard-blocked-journal-mirror","discard":true}
```

It is renamed `settlement-journal-replica[.held].discarded.<unix-ts>[-N]`
without its marker. It takes no archive slot, `-journal-status` no longer
reports it, and it is never removed automatically.

## 6. Quarantined effects in a mirror

An effect the adoption cannot re-drive (an unresolvable conflict) is
quarantined. A quarantine keeps the adoption pending (`quarantined > 0`), so
the fence stays refused, and there is no route that clears it. Once
`unsealed` and `revalidate_remaining` are both 0 and only quarantines are
left:

1. Settle each quarantined effect by hand (the quarantine record names its
   key, reason and attempts).
2. At the next restart of the primary (it serves meanwhile; only the switch
   waits): with the gateway stopped, rename `adopt.pending` in the mirror (or
   in `settlement-journal-replica.held` if that one is adopted) to
   `adopt.blocked`. It loads blocked as `held_while_standby`.
3. After the start, discard it (section 5). The adoption then shows `none`
   (or the held mirror, which is next).

Do not delete quarantine records or segments from a mirror.

## 7. Unreadable main database identity

The adoption re-drives effects only into the database the mirror follows. It
reads the main database's identity file (`<main-db>.replica-source`) on every
pass. If that file cannot be read, the pass adopts nothing, `last_error` is
`adoption_pass_failed`, the log says `main database identity unreadable`, and
the adoption stays pending (and the fence refused) until it reads again.

Remedy: make the file readable again without replacing it: a regular file
(not a symlink) owned by the gateway user, mode `0600`, on a readable
filesystem. Do not delete or regenerate it, and do not restart while it is
unreadable: a start without it writes a new identity, and the adoption then
blocks as `source_mismatch` (discard and settle by hand).

## 8. Retention of adopted mirrors

A finished adoption renames the mirror to
`settlement-journal-replica[.held].adopted.<unix-ts>[-N]` (up to about
560 MiB each). Then only the newest
`MACPROVIDER_GATEWAY_JOURNAL_ADOPTED_KEEP` adopted mirrors are kept (default
2, allowed 1 to 16; set without a replication role, the gateway refuses to
start). An older one is kept anyway while it still carries a marker or
another process holds its lock (a warning is logged). The live mirror, the
held copy, archives and discarded mirrors are never removed by this;
remove settled archives and discarded mirrors by hand once their effects are
settled.

## 9. Before any database snapshot, export or import

Run, next to the database, for every journal directory of the instance:

```
gateway -journal-status <data-dir>/settlement-journal
```

| Exit | Meaning | Action |
|---|---|---|
| 0 | Nothing unsealed, quarantined, unreadable or torn, and no mirror awaits adoption. | Go on. |
| 1 | The check could not run (for example the mirror cannot be read). | Fix the cause and run it again. |
| 3 | Unsealed, quarantined, malformed or torn records, or a mirror (or held copy) with `adoption=pending` or `blocked`. | Do not snapshot. Let a pending adoption finish, adopt or discard a blocked mirror (section 5), settle by hand what was discarded, and run it again. |

The mirror is looked up beside the journal directory (the default layout:
journal and mirror beside the main database). A database imported under a
pending mirror blocks the adoption as `source_mismatch` (section 3); this
check exists so that does not happen.

## 10. Rolling back with a marker on disk

Only binaries at SPEC-006 v0.9.231 or later read adoption markers. Before
rolling a gateway back to an older binary while `adopt.pending`,
`adopt.blocked` or a `.held` mirror is on disk, finish the adoption or
discard the mirror (and settle by hand), and check `-journal-status` exits 0.

- As a primary, an older binary ignores the markers: the mirror's bills stay
  unsettled and the fence no longer waits for them.
- As a standby, a binary at v0.9.229 or v0.9.230 (it mirrors the journal but
  knows no markers) archives a marked mirror on the next identity change as
  `settlement-journal-replica.<unix-ts>`. Archives are never adopted; their
  effects must then be settled by hand. A binary older than v0.9.229 ignores
  the mirror directory.

A pending adoption also resumes after a roll forward: do not remove
`adopt.pending` to hurry a roll.

## 11. Held mirrors

A standby never archives a mirror carrying a marker. It blocks a pending one,
moves it to `settlement-journal-replica.held` and starts a fresh mirror of
the current primary (`held_for_adoption: true`). There is one held slot. If
the held slot is taken and the live mirror gets a marker too, the standby
writes nothing to the mirror (`journal_replica.last_error:
"adoption_held"`): it stops mirroring the current primary's journal until it
is primary again and an operator adopts or discards the held mirror there.
Meanwhile an unplanned failover to it would have no mirror of the newest
effects. Treat a held mirror on a standby as work to finish at the next
planned switch: switch, then adopt (section 5) or discard it on the new
primary, where it shows blocked with its own reason and
`held_mirror: true`.

## 12. A standby that refuses to start, or a promote refused

A gateway starting as a standby (flag on or off) first blocks any stale
`adopt.pending` in the mirror and its held copy, because a pending marker
there is from an earlier time as primary and would be adopted on its own at
the next start as primary. If it can neither write `adopt.blocked` nor remove
`adopt.pending` (or cannot even look for `adopt.blocked`), it exits with
status 1 and logs `CRITICAL replication standby: a stale journal adoption
marker could not be blocked; not starting`, naming the directory.

Remedy, with the gateway stopped:

1. Make the mirror directory (and `.held`) searchable and writable by the
   gateway user (directory `0700`, files `0600`, the filesystem writable),
   then start again; or
2. if the directory cannot be made writable for the gateway but can be
   edited by hand, do what the standby could not: write `adopt.blocked`
   beside `adopt.pending` with `{"v":1,"reason":"stale_marker",
   "source_database":"<database_id from source.json>"}`, then remove
   `adopt.pending`. Blocking is safe whatever the other gateway does.

A promote (`POST /admin/replication/promote`, not a dry run) does the same
before anything commits: a stale `adopt.pending` it can neither block nor
remove answers `409 journal_adoption_marker_stuck`, logs `CRITICAL standby
HTTP promote refused: stale journal adoption marker`, and promotes nothing
(a dry run does not check this). Apply remedy 1 or 2 to the live mirror (the
standby keeps running), then promote again. A mirror a promote found marked
shows blocked `stale_marker` on the new primary (section 3), also when the
stale `adopt.pending` could only be removed: the promote then writes
`adopt.blocked` itself.

Do not only remove `adopt.pending`: the mirror then carries no marker, is no
longer held aside, may be archived at the next identity change (archives are
never adopted), and its effects would have to be settled by hand (section 3)
after a `-journal-status` of the mirror.
