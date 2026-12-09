#!/usr/bin/env bash
# Strict five-layer acceptance net runner for CI and local verification.
#
# Reads .acceptance/layers.json (the single source of truth shared with `proof net`)
# and enforces unbypassable invariants:
#   1. Fixed step contract: L0:vet-fmt, L0:arch-matrix, L1, L2:contracts,
#      L2:integration, L3.golden, L4.pbt, L4.dst must all be declared without
#      "na"/"debt". All 7 test steps must declare count="go-json", contain no
#      shell metacharacters, start with `go test -json -count=1`, and execute
#      directly via argv (no `sh -c`). L1 and L2:integration forbid `-run`/`-skip`.
#   2. Dynamic 100% Go test-package coverage: every Go package containing
#      *_test.go files must appear with an actual `pass` result in the
#      `go test -json` event stream of L1 or L2:integration (static + runtime).
#   3. Exact `(step_id, package, test_name)` verification for mandatory
#      architecture, regression, and multi-process guardrail tests.
#   4. Explicit + auto-discovered PostgreSQL zero-skip guard when
#      WANCTL_REQUIRE_POSTGRES=1: fails hard if WANCTL_TEST_POSTGRES is unset,
#      if any explicit PG test or any `*_pg_test.go` test did not PASS in its
#      expected layer, or if any skipped test references Postgres.
set -euo pipefail

ROOT=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
cd "$ROOT"

exec python3 - "$ROOT" <<'PY'
import json
import os
import re
import shlex
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(sys.argv[1])
MANIFEST_PATH = ROOT / ".acceptance" / "layers.json"
REQUIRE_PG = os.environ.get("WANCTL_REQUIRE_POSTGRES", "").strip() == "1"
PG_DSN = os.environ.get("WANCTL_TEST_POSTGRES", "").strip()

REQUIRED_PROTECT = {
    "**/*_test.go",
    ".github/**",
    ".acceptance/**",
    "scripts/run-five-layer-net.sh",
}

EXPECTED_STEP_ORDER = [
    "L0:vet-fmt",
    "L0:arch-matrix",
    "L1",
    "L2:contracts",
    "L2:integration",
    "L3.golden",
    "L4.pbt",
    "L4.dst",
]

UNFILTERED_COVERAGE_STEPS = {"L1", "L2:integration"}
SHELL_OP_TOKENS = {";", "&", "&&", "|", "||", ">", ">>", "<", "<<", "(", ")"}
FORBIDDEN_FILTER_FLAG_RE = re.compile(r"^-+(?:test\.)?(?:run|skip|short)(?:=|$)")

# Mandatory tests pinned to exact (step_id, full_import_path, test_name).
REQUIRED_ALWAYS_PASS: set[tuple[str, str, str]] = {
    ("L0:arch-matrix", "wanctl", "TestArchitectureMatrix"),
    ("L1", "wanctl/internal/portal", "TestPortalConsoleFollowsSatelliteNode"),
    ("L1", "wanctl/internal/portal", "TestPortalAuthLoginPreservesHashFragment"),
    ("L1", "wanctl/internal/relay/upstream", "TestAccountDisabledFailsClosedOnGeneric503"),
    ("L1", "wanctl/internal/relay/upstream", "TestStoreInvalidatePreventsStaleCacheWriteback"),
    ("L2:contracts", "wanctl/internal/protocol", "TestPBT_FrameRoundTrip"),
    ("L2:integration", "wanctl/internal/relay", "TestSatellitePortalDialWithAccountDisabler"),
    ("L2:integration", "wanctl/internal/relay", "TestPrimaryAgentEventsAcceptSatelliteLiveInstance"),
    ("L2:integration", "wanctl/internal/relay", "TestSatelliteInvalidationRevokesSharesAndRemovedDevices"),
    ("L2:integration", "wanctl/internal/relay", "TestSatellitePeriodicLeaseRevalidationAndRetry"),
    ("L2:integration", "wanctl/internal/relay", "TestBeginAccessLeaseRevalidatesConcurrentShareRevocation"),
    ("L2:integration", "wanctl/internal/relay", "TestSatelliteDeviceRemovedHTTPDeliverLANRevokeAllModes"),
    ("L2:integration", "wanctl/internal/relay", "TestSatelliteShareEventsDoNotRevokeOwnerLAN"),
    ("L2:integration", "wanctl/internal/relay", "TestSatelliteTokenRevokeMatchesNumericPGCredentialID"),
    ("L2:integration", "wanctl/internal/relay", "TestHTTPUploadDoesNotConsumeDeviceGoneReasonBeforeDownPoll"),
    ("L2:integration", "wanctl/internal/relay", "TestSatelliteInvalidateRetryIdempotencyAndReenabledAccount"),
    ("L2:integration", "wanctl/internal/agent", "TestAgentOnSatelliteChecksWorkspaceAndDelegationAgainstSatellite"),
    ("L3.golden", "wanctl", "TestL3_MultiProcessBinarySmoke"),
    ("L4.pbt", "wanctl/internal/transport", "TestTOFUStateMachinePBT"),
    ("L4.pbt", "wanctl/internal/protocol", "TestPBT_FrameRoundTrip"),
    ("L4.pbt", "wanctl/internal/sessionauth", "TestPBT_NoCapabilityEscalationOrExecOnlyWidening"),
    ("L4.dst", "wanctl/internal/httpstream", "TestSimClockAdvancesDeterministically"),
    ("L4.dst", "wanctl/internal/relay", "TestDST_HTTPCarrierChaos"),
    ("L4.dst", "wanctl/internal/relay", "TestDST_WSHTTPBridgeChaos"),
}

# Explicit PostgreSQL tests across all 5 PG-using packages (plus all PG test
# files discovered dynamically below).
REQUIRED_PG_PASS: set[tuple[str, str, str]] = {
    ("L1", "wanctl/internal/portal", "TestPortalSatellitePostgresEndToEnd"),
    ("L1", "wanctl/internal/webfetch", "TestWebFetchRealFileExecPolicyAndRevocation"),
    ("L2:integration", "wanctl/internal/agent", "TestScopedTokenEndToEndThroughPostgresRelay"),
    ("L2:integration", "wanctl/internal/relay", "TestDisabledAccountResolvesNothingUntilEnabled"),
    ("L2:integration", "wanctl/internal/relay", "TestAdminDisableEndsTheAccountsSessions"),
    ("L2:integration", "wanctl/internal/relay", "TestDeviceIDPostgresMigrationAndDuplicateNames"),
    ("L2:integration", "wanctl/internal/relay", "TestDelegationPostgresCleanupPreservesActiveGrantsAndOwnerData"),
    ("L3.golden", "wanctl", "TestL3_SatellitePrimaryPortalMultiProcess"),
}

PG_SKIP_PAT = re.compile(r"(wanctl_test_postgres|postgres)", re.IGNORECASE)
TEST_FUNC_RE = re.compile(r"^func\s+(Test[A-Za-z0-9_]+)\s*\(", re.MULTILINE)
PG_FILE_MARKER_RE = re.compile(r"(pgDeviceIDStore|openPGTestStore|WANCTL_TEST_POSTGRES|relay\.OpenPG)")


def fail(msg: str) -> None:
    print(f"\n[five-layer-net] FAIL: {msg}", file=sys.stderr)
    sys.exit(1)


def load_manifest() -> dict:
    if not MANIFEST_PATH.is_file():
        fail(f"missing {MANIFEST_PATH}")
    try:
        m = json.loads(MANIFEST_PATH.read_text(encoding="utf-8"))
    except Exception as exc:
        fail(f"invalid JSON in {MANIFEST_PATH}: {exc}")
    if not isinstance(m, dict):
        fail(".acceptance/layers.json must be a JSON object")

    protect = set(m.get("protect") or [])
    missing_protect = sorted(REQUIRED_PROTECT - protect)
    if missing_protect:
        fail(f".acceptance/layers.json protect missing required entries: {missing_protect}")
    return m


def collect_steps(m: dict) -> list[tuple[str, dict]]:
    def extract(layer_key: str, entry) -> list[tuple[str, dict]]:
        if entry is None:
            fail(f"missing layer {layer_key} in .acceptance/layers.json")
        if isinstance(entry, dict):
            if "na" in entry or "debt" in entry:
                fail(f"layer {layer_key} cannot be 'na' or 'debt' in strict CI mode: {entry}")
            if not isinstance(entry.get("cmd"), str) or not entry["cmd"].strip():
                fail(f"layer {layer_key} missing non-empty cmd")
            return [(layer_key, entry)]
        if isinstance(entry, list):
            if not entry:
                fail(f"layer {layer_key} step list is empty")
            out = []
            for idx, item in enumerate(entry):
                if not isinstance(item, dict) or not isinstance(item.get("cmd"), str) or not item["cmd"].strip():
                    fail(f"layer {layer_key}[{idx}] missing non-empty cmd")
                name = item.get("name", str(idx))
                out.append((f"{layer_key}:{name}", item))
            return out
        fail(f"invalid entry for layer {layer_key}")
        return []

    steps: list[tuple[str, dict]] = []
    steps.extend(extract("L0", m.get("L0")))
    steps.extend(extract("L1", m.get("L1")))
    steps.extend(extract("L2", m.get("L2")))
    l3 = m.get("L3")
    if not isinstance(l3, dict):
        fail("L3 must be an object containing 'golden'")
    steps.extend(extract("L3.golden", l3.get("golden")))
    l4 = m.get("L4")
    if not isinstance(l4, dict):
        fail("L4 must be an object containing 'pbt' and 'dst'")
    steps.extend(extract("L4.pbt", l4.get("pbt")))
    steps.extend(extract("L4.dst", l4.get("dst")))

    got_ids = [sid for sid, _ in steps]
    if got_ids != EXPECTED_STEP_ORDER:
        fail(f"manifest step layout changed: got {got_ids}, expected {EXPECTED_STEP_ORDER}")
    return steps


def parse_go_test_argv(step_id: str, step: dict) -> list[str]:
    if step.get("count") != "go-json":
        fail(f"{step_id} must declare count='go-json' (got {step.get('count')!r})")
    cmd = step["cmd"]
    if "\n" in cmd or "\r" in cmd or "`" in cmd or "$(" in cmd:
        fail(f"{step_id} cmd must not contain newlines or command substitution: {cmd!r}")
    lex = shlex.shlex(cmd, posix=True, punctuation_chars=True)
    lex.whitespace_split = False
    argv = list(lex)
    for tok in argv:
        if tok in SHELL_OP_TOKENS:
            fail(f"{step_id} cmd must not contain shell operator {tok!r}: {cmd!r}")
    if len(argv) < 3 or argv[0] != "go" or argv[1] != "test":
        fail(f"{step_id} must directly invoke 'go test ...' (got {argv[:3]!r})")
    if "-json" not in argv:
        fail(f"{step_id} must include '-json' flag")
    if "-count=1" not in argv:
        fail(f"{step_id} must include '-count=1' flag (no cached test results)")
    if step_id in UNFILTERED_COVERAGE_STEPS:
        for tok in argv[2:]:
            if FORBIDDEN_FILTER_FLAG_RE.match(tok):
                fail(f"{step_id} must run full packages unfiltered (forbidden flag {tok!r})")
    return argv


def list_tested_packages() -> tuple[str, set[str]]:
    mod = subprocess.check_output(["go", "list", "-m"], cwd=ROOT, text=True).strip()
    raw = subprocess.check_output(
        ["go", "list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}", "./..."],
        cwd=ROOT,
        text=True,
    )
    pkgs = {line.strip() for line in raw.splitlines() if line.strip()}
    return mod, pkgs


def discover_pg_file_tests(mod: str) -> set[tuple[str, str]]:
    """Return (full_import_path, test_name) for every PG-backed Test* across *_test.go."""
    found: set[tuple[str, str]] = set()
    for p in ROOT.rglob("*_test.go"):
        rel_dir = p.parent.relative_to(ROOT).as_posix()
        pkg = mod if rel_dir == "." else f"{mod}/{rel_dir}"
        text = p.read_text(encoding="utf-8")
        if p.name.endswith("_pg_test.go"):
            for m in TEST_FUNC_RE.finditer(text):
                found.add((pkg, m.group(1)))
        elif PG_FILE_MARKER_RE.search(text):
            for m in TEST_FUNC_RE.finditer(text):
                name = m.group(1)
                if "Postgres" in name or "PG" in name or p.name in ("scoped_e2e_test.go", "handler_e2e_test.go"):
                    found.add((pkg, name))
    return found


def run_vet_fmt(step_id: str, step: dict) -> dict:
    cmd = step["cmd"]
    if "go vet ./..." not in cmd or "gofmt -l" not in cmd:
        fail(f"{step_id} manifest cmd must declare both 'go vet ./...' and 'gofmt -l': {cmd!r}")
    started = time.monotonic()
    vet = subprocess.run(["go", "vet", "./..."], cwd=ROOT, text=True)
    if vet.returncode != 0:
        fail(f"{step_id}: 'go vet ./...' exited {vet.returncode}")
    fmt = subprocess.run(["gofmt", "-l", "."], cwd=ROOT, capture_output=True, text=True)
    if fmt.returncode != 0:
        fail(f"{step_id}: 'gofmt -l .' exited {fmt.returncode}: {fmt.stderr}")
    unformatted = [line for line in fmt.stdout.splitlines() if line.strip()]
    if unformatted:
        fail(f"{step_id}: unformatted Go files:\n  " + "\n  ".join(unformatted))
    elapsed = time.monotonic() - started
    return {
        "step": step_id,
        "pass": None,
        "skip": None,
        "fail": 0,
        "elapsed": elapsed,
        "passed_tests": set(),
        "passed_pkgs": set(),
    }


def run_go_json_step(step_id: str, argv: list[str]) -> dict:
    started = time.monotonic()
    proc = subprocess.Popen(
        argv,
        cwd=ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )

    test_status: dict[tuple[str, str], str] = {}
    test_output: dict[tuple[str, str], list[str]] = {}
    pkg_pass: set[str] = set()
    pkg_fail: set[str] = set()
    pkg_output: dict[str, list[str]] = {}
    non_json_lines: list[str] = []

    assert proc.stdout is not None
    for raw_line in proc.stdout:
        line = raw_line.rstrip("\n")
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            if line:
                non_json_lines.append(line)
            continue

        action = ev.get("Action")
        pkg = ev.get("Package", "")
        test = ev.get("Test", "")
        out = ev.get("Output", "")

        if test:
            key = (pkg, test)
            if action == "output" and out:
                test_output.setdefault(key, []).append(out)
            elif action in ("run", "pass", "fail", "skip"):
                test_status[key] = action
        else:
            if action == "output" and out:
                pkg_output.setdefault(pkg, []).append(out)
            elif action == "pass" and pkg:
                pkg_pass.add(pkg)
            elif action == "fail" and pkg:
                pkg_fail.add(pkg)

    rc = proc.wait()
    elapsed = time.monotonic() - started

    top_pass = [k for k, st in test_status.items() if st == "pass" and "/" not in k[1]]
    top_fail = [k for k, st in test_status.items() if st == "fail" and "/" not in k[1]]
    top_skip = [k for k, st in test_status.items() if st == "skip" and "/" not in k[1]]
    unfinished = [k for k, st in test_status.items() if st == "run"]
    all_fail = [k for k, st in test_status.items() if st == "fail"]
    all_skip = [k for k, st in test_status.items() if st == "skip"]
    passed_tests = {(step_id, k[0], k[1]) for k, st in test_status.items() if st == "pass" and "/" not in k[1]}
    passed_pkgs_with_tests = {k[0] for k, st in test_status.items() if st == "pass" and "/" not in k[1]}

    if all_fail or pkg_fail or unfinished or rc != 0:
        print(f"\n=== FAILURE OUTPUT FOR {step_id} (exit={rc}) ===", file=sys.stderr)
        for line in non_json_lines[-60:]:
            print(line, file=sys.stderr)
        for pkg in sorted(pkg_fail):
            if pkg_output.get(pkg):
                print(f"--- package {pkg} ---", file=sys.stderr)
                sys.stderr.write("".join(pkg_output[pkg][-80:]))
        for key in sorted(all_fail):
            print(f"--- FAIL {key[0]} {key[1]} ---", file=sys.stderr)
            sys.stderr.write("".join(test_output.get(key, [])[-80:]))
        if unfinished:
            print(f"--- UNFINISHED TESTS: {unfinished} ---", file=sys.stderr)
        fail(
            f"{step_id} failed (exit={rc}, fail={len(all_fail)}, pkg_fail={len(pkg_fail)}, unfinished={len(unfinished)})"
        )

    if len(top_pass) == 0:
        fail(f"{step_id} passed 0 tests (argv={argv!r}) — empty or mismatched test filter is forbidden")

    if REQUIRE_PG:
        pg_skips: list[str] = []
        for key in sorted(all_skip):
            joined = "".join(test_output.get(key, []))
            if PG_SKIP_PAT.search(joined):
                pg_skips.append(f"{key[0]}::{key[1]} ({joined.strip()[:160]})")
        if pg_skips:
            fail(
                f"{step_id} skipped PostgreSQL test(s) while WANCTL_REQUIRE_POSTGRES=1:\n  "
                + "\n  ".join(pg_skips)
            )

    return {
        "step": step_id,
        "pass": len(top_pass),
        "skip": len(top_skip),
        "fail": len(top_fail),
        "elapsed": elapsed,
        "passed_tests": passed_tests,
        "passed_pkgs": pkg_pass & passed_pkgs_with_tests,
    }


def main() -> None:
    if REQUIRE_PG and not PG_DSN:
        fail("WANCTL_REQUIRE_POSTGRES=1 requires WANCTL_TEST_POSTGRES to be set")

    m = load_manifest()
    steps = collect_steps(m)
    mod, tested_pkgs = list_tested_packages()
    pg_file_tests = discover_pg_file_tests(mod)

    # Validate every go-test step's argv upfront before running anything.
    parsed_argvs: dict[str, list[str]] = {}
    for step_id, step in steps:
        if step_id != "L0:vet-fmt":
            parsed_argvs[step_id] = parse_go_test_argv(step_id, step)

    print(
        f"[five-layer-net] manifest OK | Go packages with tests: {len(tested_pkgs)} | "
        f"*_pg_test.go tests: {len(pg_file_tests)} | "
        f"WANCTL_REQUIRE_POSTGRES={'1' if REQUIRE_PG else '0'}"
    )

    results = []
    passed_step_pkg_test: set[tuple[str, str, str]] = set()
    passed_pkg_test_any_coverage_step: set[tuple[str, str]] = set()
    observed_coverage_pkgs: set[str] = set()
    total_start = time.monotonic()

    for step_id, step in steps:
        print(f"\n==> [{step_id}] {step['cmd']}", flush=True)
        if step_id == "L0:vet-fmt":
            r = run_vet_fmt(step_id, step)
            print(f"<== [{step_id}] OK ({r['elapsed']:.1f}s)", flush=True)
        else:
            r = run_go_json_step(step_id, parsed_argvs[step_id])
            print(
                f"<== [{step_id}] PASS={r['pass']} SKIP={r['skip']} FAIL={r['fail']} ({r['elapsed']:.1f}s)",
                flush=True,
            )
            if step_id in UNFILTERED_COVERAGE_STEPS:
                observed_coverage_pkgs.update(r["passed_pkgs"])
                for _, pkg, tname in r["passed_tests"]:
                    passed_pkg_test_any_coverage_step.add((pkg, tname))
        results.append(r)
        passed_step_pkg_test.update(r["passed_tests"])

    # Dynamic package coverage check: every package with *_test.go MUST have
    # genuinely executed and passed inside L1 or L2:integration.
    missing_pkgs = sorted(tested_pkgs - observed_coverage_pkgs)
    if missing_pkgs:
        fail(
            "packages with *_test.go did not execute & pass in unfiltered L1/L2:integration:\n  "
            + "\n  ".join(missing_pkgs)
        )

    # Exact (step_id, package, test_name) guardrail verification.
    required = set(REQUIRED_ALWAYS_PASS)
    if REQUIRE_PG:
        required.update(REQUIRED_PG_PASS)
    missing_required = sorted(required - passed_step_pkg_test)
    if missing_required:
        fail(
            "mandatory guardrail tests did not PASS in their required layer/package:\n  "
            + "\n  ".join(f"{s} :: {p} :: {t}" for s, p, t in missing_required)
        )

    # Every Test* in every *_pg_test.go must have genuinely PASSED in L1/L2 when PG is required.
    if REQUIRE_PG:
        missing_pg_tests = sorted(pg_file_tests - passed_pkg_test_any_coverage_step)
        if missing_pg_tests:
            fail(
                "PostgreSQL tests in *_pg_test.go did not PASS while WANCTL_REQUIRE_POSTGRES=1:\n  "
                + "\n  ".join(f"{p} :: {t}" for p, t in missing_pg_tests)
            )

    total_elapsed = time.monotonic() - total_start
    lines = [
        "### Five-Layer Acceptance Net (L0–L4) Scorecard",
        "",
        f"- Tested Go packages dynamically verified in L1+L2: **{len(tested_pkgs)}/{len(tested_pkgs)}**",
        f"- PostgreSQL zero-skip guard (`WANCTL_REQUIRE_POSTGRES`): "
        f"**{'ENFORCED (' + str(len(pg_file_tests)) + ' *_pg_test.go + ' + str(len(REQUIRED_PG_PASS)) + ' explicit PG suites passed, 0 PG skips)' if REQUIRE_PG else 'local mode (unset)'}**",
        f"- Mandatory layer/package/test guardrails verified: **{len(required)}/{len(required)} passed**",
        f"- Total elapsed: **{total_elapsed:.1f}s**",
        "",
        "| Layer / Step | Pass | Skip | Fail | Duration |",
        "| --- | ---: | ---: | ---: | ---: |",
    ]
    for r in results:
        p = "ok" if r["pass"] is None else str(r["pass"])
        s = "-" if r["skip"] is None else str(r["skip"])
        lines.append(f"| `{r['step']}` | {p} | {s} | {r['fail']} | {r['elapsed']:.1f}s |")

    summary = "\n".join(lines) + "\n"
    print("\n" + summary)

    gh_summary = os.environ.get("GITHUB_STEP_SUMMARY", "").strip()
    if gh_summary:
        with open(gh_summary, "a", encoding="utf-8") as fh:
            fh.write(summary)


if __name__ == "__main__":
    main()
PY
