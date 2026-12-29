#!/usr/bin/env python3
"""Audit the entire locked Rust graph and both Go module build lists (Python 3.11+)."""
import collections
import hashlib
import json
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import tomllib

DESKTOP = Path(__file__).resolve().parents[1]
CARGO = DESKTOP / "src-tauri"
PLUGIN = DESKTOP.parent / "plugins" / "remote-desktop"
DENY = re.compile(r"\b(?:AGPL|Affero)", re.I)

# Fingerprints of reviewed upstream license files. A changed license must
# be read before updating this list, even when a package name is unchanged.
GO_LICENSES = {
    "1b93a317849ee09d3d7e4f1d20c2b78ddb230b4becb12d7c224c927b9d470251": "ISC",
    "0a8d61ed3cbfd5312326e8126c31ce9c627a283adc99131b56896d29ada04b2d": "BSD-3-Clause",
    "3da40f6328f42cbc970672f8129e0ecb6e2cc4f5117a072593ba247276354454": "MIT",
    "6483daf6c8aa2c8192528e60be098aa82dd18f6d7b96dc8246f4f7c3333fbf3f": "MIT",
    "87272dba8c4fcf57101a3195f4f53f7b010b6e153b9b0977bb1a3f91acddf691": "MIT",
    "83e4dd21429a91fb7cea67a476032a9641425e5355df2e0f589a738b6ec9fd2c": "MIT",
    "badaf9bc72e71d5a70e7604c636b5b7adf79b9cafc188688438105d2b1e54722": "MIT",
    "b85dcd3e453d05982552c52b5fc9e0bdd6d23c6f8e844b984a88af32570b0cc0": "MIT",
    "2eb550be6801c1ea434feba53bf6d12e7c71c90253e0a9de4a4f46cf88b56477": "BSD-3-Clause",
    "8ac8dffc32b8f0ccbd17f3596a7b3828f6b5a5ae8c8f2f97130e113df987e544": "MIT",
    "f8e536c1c7b695810427095dc85f5f80d44ff7c10535e8a9486cf393e2599189": "MIT",
    "6b8970dbe36fe214fd02b438c06daee19897708e435d761ecd18adc9ef7e7a05": "BSD-3-Clause",
    "d18f6323b71b0b768bb5e9616e36da390fbd39369a81807cca352de4e4e6aa0b": "Apache-2.0 AND MIT",
    "911f8f5782931320f5b8d1160a76365b83aea6447ee6c04fa6d5591467db9dad": "BSD-3-Clause",
}


def run(cwd, *cmd):
    return subprocess.check_output(cmd, cwd=cwd, text=True)


def inspect_notices(directory, name):
    found = False
    for f in directory.iterdir():
        if f.is_file() and f.name.lower().startswith(("licen", "copying", "notice", "copyright")):
            found = True
            if DENY.search(f.read_text(errors="replace")):
                raise SystemExit(f"Review copyleft notice in {name}/{f.name}")
    return found


def rust():
    lock = tomllib.loads((CARGO / "Cargo.lock").read_text())["package"]
    packages = json.loads(run(CARGO, "cargo", "metadata", "--locked", "--format-version", "1"))["packages"]

    def identities(items):
        return {(p["name"], p["version"], p.get("source")) for p in items}

    if identities(lock) != identities(packages):
        raise SystemExit("Cargo metadata does not cover every locked package")
    # Scan every target, including build dependencies. For OR terms we
    # select a permitted license. The LLVM exception grants additional
    # permissions under Apache 2.0. Unknown compound terms fail closed.
    allowed = {"MIT", "ISC", "BSD-2-Clause", "BSD-3-Clause", "Apache-2.0",
               "Apache-2.0 WITH LLVM-exception", "Apache-2.0 AND MIT"}
    local = 0
    counts = collections.Counter()
    for p in packages:
        license_id = p["license"] or ""
        options = re.split(r"\s*/\s*| OR ", license_id)
        selected = next((part for part in options if part in allowed), None)
        if DENY.search(license_id) or not selected or (" AND " in license_id and license_id != "Apache-2.0 AND MIT"):
            raise SystemExit(f"Review {p['name']} {p['version']} license {license_id!r}")
        directory = Path(p["manifest_path"]).parent
        if not p["source"]:
            if not directory.resolve().is_relative_to(CARGO):
                raise SystemExit("Unexpected external path dependency")
            local += 1
        else:
            inspect_notices(directory, p["name"])
        counts[selected] += 1
    print(f"Cargo: {len(packages)} locked ({local} local), {dict(counts)}")


def go(module):
    core = module == DESKTOP.parent
    media = re.compile(r"github\.com/pion/|webrtc", re.I)
    # Downloading test-only transitives can add sums. Work on a copy.
    with tempfile.TemporaryDirectory() as d:
        for f in ("go.mod", "go.sum"):
            if core and media.search((module / f).read_text()):
                raise SystemExit(f"Media dependency in core {f}")
            shutil.copy(module / f, d)
        declared = {r["Path"] for r in json.loads(run(d, "go", "mod", "edit", "-json"))["Require"]}
        data = run(d, "go", "mod", "download", "-json", "all").strip()
        run(d, "go", "mod", "verify")
    seen = set()
    counts = collections.Counter()
    while data:
        mod, end = json.JSONDecoder().raw_decode(data)
        data = data[end:].lstrip()
        name = mod["Path"]
        directory = Path(mod["Dir"])
        if "Replace" in mod or not inspect_notices(directory, name):
            raise SystemExit(f"Review {name} {mod['Version']} license")
        if core:
            if media.search(name):
                raise SystemExit(f"Transitive media dependency in core: {name}")
        else:
            digest = hashlib.sha256((directory / "LICENSE").read_bytes()).hexdigest()
            if digest not in GO_LICENSES:
                raise SystemExit(f"Review {name} {mod['Version']} license")
            counts[GO_LICENSES[digest]] += 1
        seen.add(name)
    if not declared or not declared <= seen:
        raise SystemExit("Go audit did not cover every requirement")
    label = "core" if core else "plugin"
    detail = "" if core else f", {dict(counts)}"
    print(f"Go {label}: {len(declared)} required, {len(seen)} including test transitives{detail}")


if __name__ == "__main__":
    rust()
    go(DESKTOP.parent)
    go(PLUGIN)
    print("No AGPL found in package declarations or top-level license notices.")
