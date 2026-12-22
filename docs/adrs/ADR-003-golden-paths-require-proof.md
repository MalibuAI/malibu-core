# ADR-003: Golden Paths Change Only With Proofs Passing

- **Status:** Accepted
- **Scope:** Every golden path registered in `golden/registry.json`

## Law

A change to any file owned by a golden path may merge **only** when all five
proofs for that path pass:

1. **Formal state-machine verification:** `golden/specs/<id>.spec.json` passes
   exhaustive BFS model checking (all invariants hold, no unexpected deadlock).
2. **Broken-config proof:** `golden/specs/<id>.broken.json` fails model checking
   with its expected invariant violation (proving the checker catches real bugs).
3. **Drift lock:** `golden/drift-lock.json` matches `golden/registry.json` and
   every spec SHA-256; modifying modeled owner code requires reviewing and
   updating its formal spec in the same diff.
4. **DB write conformance:** For DB-writing paths, real SQLite write traces
   recorded by `TestGoldenDBTrace_*` conform to the formal spec.
5. **Boundary fuzz + seeded-DB E2E:** The path's `FuzzGolden*` seed suite and
   `TestGoldenPath_*_SeededDB` cross-service E2E test pass.

### Verifier limits

- **State budget.** `verify_specs.py` explores at most 50,000 reachable states
  per spec by default. A spec may declare its own `max_states`, an integer up to
  the hard ceiling `MAX_STATES_CEILING` (150,000) in `verify_specs.py`; the
  ceiling cannot be raised from a spec, and a spec cannot remove the bound.
  Raise a spec's budget only when its added states model real behaviour that
  cannot be abstracted further, and say why in the spec's notes. First use:
  `billing-settlement` (`max_states` 120,000, routed offline admit, SPEC-005
  §2.1d item 6).
- **More than one planted defect.** A broken config may list further defects
  in `additional_defects` (each with `bug_description`, `expected_violation`
  and `override_actions` / `extra_actions`). Each is applied alone to the base
  spec and must fail its own expected invariant, so one path can prove more
  than one invariant catches a bug. First use: `billing-settlement` (an offline
  overdraft close that drops the overdraft record must fail
  `BalanceConservation`).

Changes that touch neither golden-path owner files nor `core_files` skip the
heavy path tests and stay fast. Changes to `core_files` run the full suite
across all 7 paths.

Code in another repository can feed a golden path too. Each path lists those
files under `external_owner_files["<repo>"]`. That repository runs
`run_affected.py --repo <repo> --repo-root <checkout>` (malibu-apple:
`make golden-affected`), which runs this repository's proofs for the paths its
diff touches. It fails closed when a mapped file no longer exists, so a rename
cannot silently skip the proofs. These proofs exercise this repository's code,
not the other repository's build; they check the seam the change crosses.

## Enforcement

- `scripts/golden/verify_specs.py`
- `scripts/golden/check_drift_lock.py`
- `scripts/golden/run_affected.py`
- Required `golden-paths` job in `.github/workflows/ci.yml`
- **Fix on failure:** Run `make golden-check` (or the exact command printed in
  the failure output), update the formal spec if state semantics changed, then
  run `python3 scripts/golden/check_drift_lock.py --update`.
