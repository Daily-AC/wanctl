#!/usr/bin/env bash
# Strict five-layer acceptance net runner for CI and local verification.
#
# Reads .acceptance/layers.json (the single source of truth shared with `proof net`)
# and enforces:
#   1. Manifest integrity: L0, L1, L2, L3.golden, L4.pbt, L4.dst must all be real
#      runnable commands (zero "na" or "debt" shortcuts), and protect must guard
#      tests, workflows, manifest, and this runner itself.
#   2. 100% Go test-package coverage: every Go package containing *_test.go files
#      must appear in an unfiltered (no -run) L1 or L2 command in .acceptance/layers.json.
#   3. Strict sequential execution L0 -> L1 -> L2 -> L3.golden -> L4.pbt -> L4.dst,
#      parsing `go test -json` streams so zero-pass runs, crashes, build errors, or
#      failed subtests can never pass silently.
#   4. Zero-skip PostgreSQL guard when WANCTL_REQUIRE_POSTGRES=1: fails hard if
#      WANCTL_TEST_POSTGRES is unset, if any skipped test mentions Postgres, or if
#      key production-topology regression tests did not actually PASS.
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

REQUIRED_ALWAYS_PASS = {
    "TestArchitectureMatrix",
    "TestPortalConsoleFollowsSatelliteNode",
    "TestPortalAuthLoginPreservesHashFragment",
    "TestSatellitePortalDialWithAccountDisabler",
    "TestPrimaryAgentEventsAcceptSatelliteLiveInstance",
    "TestSatelliteInvalidationRevokesSharesAndRemovedDevices",
    "TestAccountDisabledFailsClosedOnGeneric503",
    "TestAgentOnSatelliteChecksWorkspaceAndDelegationAgainstSatellite",
    "TestL3_MultiProcessBinarySmoke",
}

REQUIRED_PG_PASS = {
    "TestPortalSatellitePostgresEndToEnd",
    "TestL3_SatellitePrimaryPortalMultiProcess",
}

PG_SKIP_PAT = re.compile(r"(wanctl_test_postgres|postgres)", re.IGNORECASE)
PG_NAME_PAT = re.compile(r"(Postgres|PG$|_PG_)", re.IGNORECASE)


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
    return steps


def check_package_coverage(steps: list[tuple[str, dict]]) -> int:
    mod = subprocess.check_output(["go", "list", "-m"], cwd=ROOT, text=True).strip()
    raw = subprocess.check_output(
        ["go", "list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}", "./..."],
        cwd=ROOT,
        text=True,
    )
    tested_pkgs: set[str] = set()
    for line in raw.splitlines():
        pkg = line.strip()
        if not pkg:
            continue
        if pkg == mod:
            tested_pkgs.add(".")
        elif pkg.startswith(mod + "/"):
            tested_pkgs.add("./" + pkg[len(mod) + 1 :])
        else:
            tested_pkgs.add(pkg)

    covered: set[str] = set()
    for step_id, step in steps:
        if not (step_id == "L1" or step_id.startswith("L1:") or step_id == "L2" or step_id.startswith("L2:")):
            continue
        tokens = shlex.split(step["cmd"])
        # Filtered steps (using -run) do not guarantee full-package execution.
        if any(tok == "-run" or tok.startswith("-run=") for tok in tokens):
            continue
        for tok in tokens:
            if tok == "." or tok.startswith("./"):
                covered.add(tok)

    if "./..." not in covered:
        missing = sorted(tested_pkgs - covered)
        if missing:
            fail(
                "packages with *_test.go are missing from unfiltered L1/L2 in .acceptance/layers.json:\n  "
                + "\n  ".join(missing)
            )
    return len(tested_pkgs)


def run_go_json_step(step_id: str, cmd: str) -> dict:
    started = time.monotonic()
    proc = subprocess.Popen(
        ["sh", "-c", cmd],
        cwd=ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )

    test_status: dict[tuple[str, str], str] = {}
    test_output: dict[tuple[str, str], list[str]] = {}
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
            elif action == "fail":
                pkg_fail.add(pkg)

    rc = proc.wait()
    elapsed = time.monotonic() - started

    top_pass = [k for k, st in test_status.items() if st == "pass" and "/" not in k[1]]
    top_fail = [k for k, st in test_status.items() if st == "fail" and "/" not in k[1]]
    top_skip = [k for k, st in test_status.items() if st == "skip" and "/" not in k[1]]
    unfinished = [k for k, st in test_status.items() if st == "run"]
    all_fail = [k for k, st in test_status.items() if st == "fail"]
    all_skip = [k for k, st in test_status.items() if st == "skip"]
    all_pass_names = {k[1] for k, st in test_status.items() if st == "pass" and "/" not in k[1]}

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
        fail(f"{step_id} passed 0 tests (cmd={cmd!r}) — empty or mismatched test filter is forbidden")

    pg_skips: list[str] = []
    if REQUIRE_PG:
        for key in sorted(all_skip):
            joined = "".join(test_output.get(key, []))
            if PG_SKIP_PAT.search(joined) or PG_NAME_PAT.search(key[1]):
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
        "passed_names": all_pass_names,
    }


def run_plain_step(step_id: str, cmd: str) -> dict:
    started = time.monotonic()
    res = subprocess.run(["sh", "-c", cmd], cwd=ROOT, text=True)
    elapsed = time.monotonic() - started
    if res.returncode != 0:
        fail(f"{step_id} exited {res.returncode}")
    return {
        "step": step_id,
        "pass": None,
        "skip": None,
        "fail": 0,
        "elapsed": elapsed,
        "passed_names": set(),
    }


def main() -> None:
    if REQUIRE_PG and not PG_DSN:
        fail("WANCTL_REQUIRE_POSTGRES=1 requires WANCTL_TEST_POSTGRES to be set")

    m = load_manifest()
    steps = collect_steps(m)
    pkg_count = check_package_coverage(steps)

    print(
        f"[five-layer-net] manifest OK | covered Go test packages: {pkg_count}/{pkg_count} | "
        f"WANCTL_REQUIRE_POSTGRES={'1' if REQUIRE_PG else '0'}"
    )

    results = []
    all_passed_names: set[str] = set()
    total_start = time.monotonic()

    for step_id, step in steps:
        cmd = step["cmd"]
        count_kind = step.get("count")
        print(f"\n==> [{step_id}] {cmd}", flush=True)
        if count_kind == "go-json":
            r = run_go_json_step(step_id, cmd)
            print(
                f"<== [{step_id}] PASS={r['pass']} SKIP={r['skip']} FAIL={r['fail']} ({r['elapsed']:.1f}s)",
                flush=True,
            )
        else:
            r = run_plain_step(step_id, cmd)
            print(f"<== [{step_id}] OK ({r['elapsed']:.1f}s)", flush=True)
        results.append(r)
        all_passed_names.update(r["passed_names"])

    required = set(REQUIRED_ALWAYS_PASS)
    if REQUIRE_PG:
        required.update(REQUIRED_PG_PASS)
    missing_required = sorted(required - all_passed_names)
    if missing_required:
        fail(f"mandatory guardrail tests did not PASS: {missing_required}")

    total_elapsed = time.monotonic() - total_start
    lines = [
        "### Five-Layer Acceptance Net (L0–L4) Scorecard",
        "",
        f"- Tested Go packages covered by L1+L2: **{pkg_count}/{pkg_count}**",
        f"- PostgreSQL zero-skip guard (`WANCTL_REQUIRE_POSTGRES`): **{'ENFORCED (0 PG skips)' if REQUIRE_PG else 'local mode (unset)'}**",
        f"- Mandatory topology guardrails verified: **{len(required)}/{len(required)} passed**",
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
