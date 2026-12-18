#!/usr/bin/env python3
"""Unbypassable architectural lint & guard enforcer for MacProvider (ADR-001..004).

Enforces:
  - ADR-001 / ADR-002: Bans re-introduction of deleted duplicate helpers/paths
    across coordinator and gateway, naming the canonical owner.
  - ADR-003: Validates golden/registry.json completeness (owner files, specs,
    broken configs, test files, E2E/fuzz entries, protected guard files all exist).
  - ADR-004:
      * Bans lint-disable comments (line and block comments) in golden-path
        owner files, golden tests, and guard scripts.
      * Bans test skipping in all golden Go tests and Python guard self-tests.
      * Bans bypass flags and error-swallowing on golden-paths in CI workflows,
        Makefile, and guard scripts.
      * Verifies protected guard configs (.golangci.yml, ci.yml golden-paths
        required wiring) have not been weakened.

Every violation names the violated ADR and the exact fix.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]

# Constructed via string concatenation so this file never triggers its own rules.
DISABLE_PATTERNS: list[tuple[str, re.Pattern[str]]] = [
    ("nolint-line", re.compile(r"//\s*no" + r"lint\b")),
    ("nolint-block", re.compile(r"/\*\s*no" + r"lint\b")),
    ("noqa", re.compile(r"#\s*no" + r"qa\b")),
    ("type-ignore", re.compile(r"#\s*type:\s*ig" + r"nore\b")),
    ("js-lint-disable", re.compile(r"eslint-" + r"disable")),
    ("ox-lint-disable", re.compile(r"oxlint-" + r"disable")),
    ("swift-lint-disable", re.compile(r"swiftlint:" + r"disable")),
]

SKIP_TEST_PATTERNS: list[tuple[str, re.Pattern[str]]] = [
    ("go-t-skip", re.compile(r"\bt\.Skip(?:f|Now)?\s*\(")),
    ("py-unittest-skip", re.compile(r"@unittest\.skip|\bself\.skip" + r"Test\s*\(")),
]

BYPASS_PATTERNS: list[tuple[str, re.Pattern[str]]] = [
    ("git-no-verify", re.compile(r"--no-" + r"verify\b")),
    ("skip-golden-env", re.compile(r"\bSKIP_" + r"GOLDEN\b")),
    ("bypass-golden-env", re.compile(r"\bBYPASS_" + r"GOLDEN\b")),
]

SHELL_SWALLOW_RE = re.compile(
    r"(?:\|\|\s*(?:" + r"true|:|exit\s+0)\b|;\s*" + r"true\b|\bset\s+\+e\b)"
)

# Confined ZDR Non-Logging Guard (#13 / ADR-004): bans logging prompt/response
# bodies, decrypted EHBP plaintext, or Authorization headers on inference paths.
ZDR_NON_LOGGING_DIRS: tuple[str, ...] = (
    "ehbp",
    "gateway/cmd/tee-router",
    "gateway/internal/outbound",
    "gateway/internal/router",
    "coordinator/internal/buyer",
    "coordinator/internal/ws",
)
# Confined ZDR No-Write Guard (#43): no write-mode file opens in tee-router or
# ehbp beyond the build-tagged non-enclave ehbp.FromFile (os.WriteFile, which the
# zdr_ramonly binary gate rejects). The binary gate cannot ban os.OpenFile
# (os.Open needs it), so literal write-flag opens and raw open syscalls are
# rejected at source level. Heuristic: flags held in variables are not traced.
ZDR_NO_WRITE_DIRS: tuple[str, ...] = (
    "ehbp",
    "gateway/cmd/tee-router",
    "gateway/internal/outbound",
)
ZDR_WRITE_OPEN_RE = re.compile(
    r"\bos\.OpenFile\s*\([^;{}]{0,200}?\bO_(?:WRONLY|RDWR|CREATE|APPEND|TRUNC)\b"
    r"|\bos\.Create(?:Temp)?\s*\("
    r"|\bsyscall\.(?:Open|Openat|Creat)\s*\("
    r"|\bunix\.(?:Open|Openat|Creat)\s*\("
    r"|\bSYS_(?:OPEN|OPENAT|OPENAT2|CREAT)\b"
)

ZDR_LOG_CALL_RE = re.compile(
    # Any logger value or alias (slog, logger, tr.logger, lg := logger; lg.Info, zerolog chains),
    # by method name rather than receiver name. `slog.Logger` (the type) is not a call.
    r"(?:\.(?:Debug|Info|Warn|Error|Log|LogAttrs|DebugContext|InfoContext|WarnContext|ErrorContext)\s*\("
    r"|\blog\.(?:Print|Fatal|Panic)\w*"
    r"|\bfmt\.(?:Print\w*|Fprint\w*\(\s*os\.Std(?:err|out))"
    r"|\bos\.Std(?:err|out)\.Write"
    r"|^\s*print(?:ln)?\s*\("
    r"|\.(?:Debug|Info|Warn|Error|Fatal|Panic)\s*\(\s*\)\.)"
)
ZDR_SENSITIVE_LOG_ARG_RE = re.compile(
    r"\b(?:plainBody|preparedBody|respBody|scrubbedResp|errBody|originalBody|reqBody|decryptedBody|eventBuf|ehbpPlaintext|promptText|completionText|exportedSecret|skBytes)\b"
    r'|Header\.(?:Get|Values)\(\s*"(?i:authorization|x-api-key)"\s*\)'
    r'|Header\[\s*"(?i:authorization|x-api-key)"\s*\]'
    # Logging a whole header map carries Authorization.
    r"|\b(?:r|req|request|upReq)\.Header\b(?!\s*\.|\s*\[)"
)

BANNED_DUPLICATES: list[tuple[str, re.Pattern[str], str, str]] = [
    (
        "withWalletSessionCORS",
        re.compile(r"\bfunc\s+\([^)]*\)\s+withWalletSessionCORS\b"),
        "ADR-001/ADR-002",
        "Use canonical `(*Server).withCORSMethods` in gateway/internal/router/cors.go and delete `withWalletSessionCORS`.",
    ),
    (
        "githubAuthURL",
        re.compile(r"\bfunc\s+\([^)]*\)\s+githubAuthURL\b"),
        "ADR-001/ADR-002",
        "Use canonical `auth.GitHubProvider.AuthURL` in gateway/internal/auth/oauth.go and delete `githubAuthURL`.",
    ),
    (
        "bearerFromAuthorization",
        re.compile(r"\bfunc\s+bearerFromAuthorization\s*\("),
        "ADR-002",
        "Use canonical `auth.ExtractBearerToken` in coordinator/internal/auth/tokens.go and delete `bearerFromAuthorization`.",
    ),
    (
        "bearerFromRequest",
        re.compile(r"\bfunc\s+bearerFromRequest\s*\("),
        "ADR-002",
        "Use canonical `auth.ExtractBearerToken` in coordinator/internal/auth/tokens.go and delete `bearerFromRequest`.",
    ),
    (
        "bearerFromHeader",
        re.compile(r"\bfunc\s+bearerFromHeader\s*\("),
        "ADR-002",
        "Use canonical `auth.ExtractBearerToken` in coordinator/internal/auth/tokens.go and delete `bearerFromHeader`.",
    ),
    (
        "bearerToken",
        re.compile(r"\bfunc\s+bearerToken\s*\("),
        "ADR-002",
        "Use canonical `auth.ExtractBearerToken` in coordinator/internal/auth/tokens.go and delete `bearerToken`.",
    ),
    (
        "isLowerHexToken",
        re.compile(r"\bfunc\s+isLowerHexToken\s*\("),
        "ADR-002",
        "Use canonical `auth.IsProviderTokenShape` in coordinator/internal/auth/tokens.go and delete `isLowerHexToken`.",
    ),
    (
        "shardGroupProviderIDPattern",
        re.compile(r"\bvar\s+shardGroupProviderIDPattern\b"),
        "ADR-002",
        "Use canonical `providerid.Validate` in coordinator/internal/providerid/providerid.go and delete `shardGroupProviderIDPattern`.",
    ),
    (
        "normalizeAddress",
        re.compile(r"\bfunc\s+normalizeAddress\s*\("),
        "ADR-002",
        "Use canonical `payout.NormalizeAddress` in coordinator/internal/payout/eip55.go and delete `normalizeAddress`.",
    ),
]


def collect_golden_test_files(registry: dict) -> list[str]:
    files: set[str] = {"scripts/tests/test_golden_guards.py"}
    for p in registry.get("paths", []):
        for tf in p.get("test_files", []):
            files.add(tf)
    return sorted(files)


def check_text_patterns(
    rel_path: str,
    text: str,
    patterns: list[tuple[str, re.Pattern[str]]],
    adr: str,
    fix: str,
) -> list[str]:
    findings: list[str] = []
    for lineno, line in enumerate(text.splitlines(), start=1):
        for name, pat in patterns:
            if pat.search(line):
                findings.append(
                    f"[{adr}] {rel_path}:{lineno}: forbidden {name} detected.\n"
                    f"  Fix: {fix}"
                )
    return findings


def check_repo(root: Path) -> list[str]:
    findings: list[str] = []
    reg_path = root / "golden" / "registry.json"
    if not reg_path.exists():
        return [
            "[ADR-003] golden/registry.json is missing.\n"
            "  Fix: restore golden/registry.json with all golden paths."
        ]

    registry = json.loads(reg_path.read_text(encoding="utf-8"))

    # 1. Registry & protected guard file completeness (ADR-003 / ADR-004)
    for pf in registry.get("protected_guard_files", []):
        if "*" not in pf and not (root / pf).exists():
            findings.append(
                f"[ADR-004] protected guard file {pf!r} is missing.\n"
                f"  Fix: restore {pf} or update golden/registry.json."
            )

    owner_files: set[str] = set()
    for p in registry.get("paths", []):
        pid = p["id"]
        for key in ("formal_spec", "broken_config"):
            rel = p.get(key, "")
            if not rel or not (root / rel).exists():
                findings.append(
                    f"[ADR-003] golden path {pid!r} missing {key}: {rel!r}.\n"
                    f"  Fix: create {rel} and run `python3 scripts/golden/verify_specs.py`."
                )
        for owner in p.get("owner_files", []):
            owner_files.add(owner)
            if "*" not in owner and not (root / owner).exists():
                findings.append(
                    f"[ADR-003] golden path {pid!r} lists missing owner file {owner!r}.\n"
                    f"  Fix: update golden/registry.json and run `python3 scripts/golden/check_drift_lock.py --update`."
                )
        external = p.get("external_owner_files", {})
        if not isinstance(external, dict):
            external = {"<invalid>": [None]}
        for repo, files in external.items():
            bad = (
                not isinstance(repo, str) or not repo or repo == "malibu-core"
                or not isinstance(files, list) or not files
                or any(not isinstance(f, str) or not f or f.startswith(("/", "../")) or ".." in f.split("/") for f in files)
            )
            if bad:
                findings.append(
                    f"[ADR-003] golden path {pid!r} has invalid external_owner_files for {repo!r}.\n"
                    f"  Fix: map a non-core repo name to a non-empty list of repo-relative paths."
                )
        if not p.get("e2e_test"):
            findings.append(
                f"[ADR-003] golden path {pid!r} has no e2e_test.\n"
                f"  Fix: add a seeded-DB E2E test and register it in golden/registry.json."
            )
        if not p.get("fuzz_tests"):
            findings.append(
                f"[ADR-003] golden path {pid!r} has no fuzz_tests.\n"
                f"  Fix: add a boundary FuzzGolden* test and register it in golden/registry.json."
            )
        if not p.get("test_files"):
            findings.append(
                f"[ADR-003] golden path {pid!r} has no test_files registered.\n"
                f"  Fix: list its test files in golden/registry.json."
            )

    golden_test_files = collect_golden_test_files(registry)

    # 2. Ban duplicate helpers across Go services (ADR-001 / ADR-002)
    for svc in ("coordinator", "gateway"):
        svc_dir = root / svc
        if not svc_dir.exists():
            continue
        for go_file in sorted(svc_dir.rglob("*.go")):
            rel = go_file.relative_to(root).as_posix()
            text = go_file.read_text(encoding="utf-8", errors="ignore")
            for lineno, line in enumerate(text.splitlines(), start=1):
                for name, pat, adr, fix in BANNED_DUPLICATES:
                    if pat.search(line):
                        findings.append(
                            f"[{adr}] {rel}:{lineno}: banned duplicate helper `{name}`.\n"
                            f"  Fix: {fix}"
                        )

    # 3. Ban lint-disable comments in golden owner files, golden tests, and guard scripts (ADR-004)
    disable_scope = sorted(owner_files | set(golden_test_files))
    for script in sorted((root / "scripts" / "golden").glob("*.py")):
        disable_scope.append(script.relative_to(root).as_posix())
    for rel in disable_scope:
        fp = root / rel
        if not fp.exists() or fp.is_dir():
            continue
        text = fp.read_text(encoding="utf-8", errors="ignore")
        findings.extend(
            check_text_patterns(
                rel,
                text,
                DISABLE_PATTERNS,
                "ADR-004",
                f"Remove the lint-disable comment in {rel} and fix the underlying violation.",
            )
        )

    # 4. Ban skipped tests in all golden test files (ADR-004)
    for rel in golden_test_files:
        fp = root / rel
        if not fp.exists():
            findings.append(
                f"[ADR-003] missing golden test file {rel}.\n"
                f"  Fix: restore {rel} so golden path proofs remain complete."
            )
            continue
        text = fp.read_text(encoding="utf-8", errors="ignore")
        findings.extend(
            check_text_patterns(
                rel,
                text,
                SKIP_TEST_PATTERNS,
                "ADR-004",
                f"Remove the skip call in {rel}; golden-path tests are unskippable.",
            )
        )

    # 5. Ban bypass flags & error-swallowing in guard scripts, Makefile, and CI workflow (ADR-004)
    guard_surfaces = [".github/workflows/ci.yml", "Makefile", "scripts/tests/test_golden_guards.py"] + [
        p.relative_to(root).as_posix() for p in sorted((root / "scripts" / "golden").glob("*.py"))
    ]
    for rel in guard_surfaces:
        fp = root / rel
        if not fp.exists():
            continue
        text = fp.read_text(encoding="utf-8", errors="ignore")
        findings.extend(
            check_text_patterns(
                rel,
                text,
                BYPASS_PATTERNS,
                "ADR-004",
                f"Remove the bypass flag in {rel}; golden-path guards cannot be bypassed.",
            )
        )
        for lineno, line in enumerate(text.splitlines(), start=1):
            if "scripts/golden/" in line and SHELL_SWALLOW_RE.search(line):
                findings.append(
                    f"[ADR-004] {rel}:{lineno}: golden guard command swallows failures.\n"
                    f"  Fix: remove error swallowing in {rel}:{lineno} so failures block CI."
                )

    # 6. Verify protected CI & lint config integrity (ADR-004)
    ci_path = root / ".github" / "workflows" / "ci.yml"
    if ci_path.exists():
        ci_text = ci_path.read_text(encoding="utf-8", errors="ignore")
        job_match = re.search(r"(?ms)^  golden-paths:\n(.*?)(?=^  [a-zA-Z0-9_-]+:|\Z)", ci_text)
        if not job_match:
            findings.append(
                "[ADR-004] .github/workflows/ci.yml is missing the `golden-paths` job.\n"
                "  Fix: restore the `golden-paths` job in .github/workflows/ci.yml."
            )
        else:
            job_body = job_match.group(1)
            if re.search(r"(?m)^\s*continue-on-error:\s*(?:true|\$\{\{)", job_body):
                findings.append(
                    "[ADR-004] .github/workflows/ci.yml sets `continue-on-error` on `golden-paths`.\n"
                    "  Fix: remove `continue-on-error` from the `golden-paths` job."
                )
            if re.search(r"(?m)^\s*if:\s*false\b", job_body):
                findings.append(
                    "[ADR-004] .github/workflows/ci.yml disables a step or job with `if: false` in `golden-paths`.\n"
                    "  Fix: remove `if: false` from the `golden-paths` job."
                )
        ci_req_match = re.search(r"(?ms)^  ci-required:\n(.*?)(?=^  [a-zA-Z0-9_-]+:|\Z)", ci_text)
        if not ci_req_match or not re.search(r"(?m)^\s*-\s*golden-paths\s*$", ci_req_match.group(1)) or 'require_success "golden-paths"' not in ci_req_match.group(1):
            findings.append(
                "[ADR-004] .github/workflows/ci.yml does not require `golden-paths` in `ci-required`.\n"
                "  Fix: add `- golden-paths` to `ci-required.needs` and `require_success \"golden-paths\"`."
            )

    golangci_path = root / "coordinator" / ".golangci.yml"
    if golangci_path.exists():
        gl_text = golangci_path.read_text(encoding="utf-8", errors="ignore")
        for req_linter in ("- depguard", "- forbidigo"):
            if req_linter not in gl_text:
                findings.append(
                    f"[ADR-004] coordinator/.golangci.yml is missing `{req_linter}`.\n"
                    f"  Fix: restore `{req_linter}` in coordinator/.golangci.yml."
                )

    # 7. Confined ZDR Non-Logging Guard (#13 / ADR-004): never log prompt/response bodies or Authorization headers
    # Scans both single-line and multi-line log statements (including zerolog chains).
    for rel_dir in ZDR_NON_LOGGING_DIRS:
        scan_dir = root / rel_dir
        if not scan_dir.exists():
            continue
        for go_file in sorted(scan_dir.rglob("*.go")):
            if go_file.name.endswith("_test.go"):
                continue
            rel = go_file.relative_to(root).as_posix()
            lines = go_file.read_text(encoding="utf-8", errors="ignore").splitlines()
            i = 0
            while i < len(lines):
                raw_line = lines[i]
                stripped = raw_line.lstrip()
                if stripped.startswith("//") or not ZDR_LOG_CALL_RE.search(raw_line):
                    i += 1
                    continue
                start_lineno = i + 1
                stmt_lines = [raw_line]
                depth = raw_line.count("(") - raw_line.count(")")
                j = i + 1
                while j < len(lines) and (depth > 0 or lines[j - 1].rstrip().endswith(".")):
                    stmt_lines.append(lines[j])
                    depth += lines[j].count("(") - lines[j].count(")")
                    j += 1
                    if j - i >= 25:
                        break
                stmt = " ".join(l.strip() for l in stmt_lines if not l.lstrip().startswith("//"))
                if ZDR_SENSITIVE_LOG_ARG_RE.search(stmt):
                    findings.append(
                        f"[ADR-004/ZDR] {rel}:{start_lineno}: logging sensitive request/response body or Authorization header is forbidden.\n"
                        f"  Stmt: {stmt[:200]}\n"
                        f"  Fix: remove plaintext body or Authorization material from log output."
                    )
                i = j

    # 8. Confined ZDR No-Write Guard (#43): no write-mode file opens in the enclave path.
    for rel_dir in ZDR_NO_WRITE_DIRS:
        scan_dir = root / rel_dir
        if not scan_dir.exists():
            continue
        for go_file in sorted(scan_dir.rglob("*.go")):
            if go_file.name.endswith("_test.go"):
                continue
            rel = go_file.relative_to(root).as_posix()
            text = go_file.read_text(encoding="utf-8", errors="ignore")
            code = "\n".join(
                "" if line.lstrip().startswith("//") else line for line in text.splitlines()
            )
            for match in ZDR_WRITE_OPEN_RE.finditer(code):
                lineno = code.count("\n", 0, match.start()) + 1
                findings.append(
                    f"[ADR-004/ZDR] {rel}:{lineno}: write-mode file open in the Confined ZDR enclave path is forbidden.\n"
                    f"  Match: {match.group(0)[:120]}\n"
                    f"  Fix: keep HPKE keys and plaintext in RAM; persistence belongs outside tee-router/ehbp."
                )

    return findings


def main() -> int:
    parser = argparse.ArgumentParser(description="Run unbypassable golden-path ADR lint guards.")
    parser.add_argument("--root", type=Path, default=REPO_ROOT, help="Repository root to inspect.")
    args = parser.parse_args()

    findings = check_repo(args.root)
    if findings:
        print(f"FAIL golden-lint: {len(findings)} violation(s) found:", file=sys.stderr)
        for f in findings:
            print(f, file=sys.stderr)
        return 1

    print("PASS golden-lint: all ADR-001..004 guards clean.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
