#!/usr/bin/env python3
"""Validate the surviving documentation bundle, not the router implementation.

Python 3.11+ is required for tomllib. Optional gofmt checks only Go syntax;
no product source, application tests, network requests, or credentials are used.
Only tracked Markdown is read, so untracked local files never enter a report.
"""
from __future__ import annotations
import argparse
import collections
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import tomllib
from urllib.parse import unquote

BASE = Path(__file__).resolve().parents[1]
# Surviving primary documents. Internal records were removed from the public
# tree; the link check below resolves every relative target and does not exempt
# a missing docs/ path.
SURVIVING = ("README.md", "docs/reviews/2026-09-20-llm-router-r1-review.md")
INITIAL_REPORT = "evidence/document-checks-initial.json"
FULL_REPORT = "evidence/document-checks.json"
MANIFEST = "manifest.sha256"
MANIFEST_FILES = (
    "README.md",
    "docs/reviews/2026-09-20-llm-router-r1-review.md",
    INITIAL_REPORT,
    FULL_REPORT,
    "tools/verify_docs.py",
)

def fences(text: str) -> tuple[list[tuple[str, str, int]], list[str]]:
    blocks: list[tuple[str, str, int]] = []
    errors: list[str] = []
    active: str | None = None
    language = ""
    start = 0
    lines: list[str] = []
    for number, line in enumerate(text.splitlines(), 1):
        match = re.match(r"^\s*(`{3,}|~{3,})(.*)$", line)
        if active is None and match:
            active = match[1]
            language = match[2].strip().split(" ")[0].lower()
            start, lines = number, []
        elif active is not None and match and match[1][0] == active[0] and len(match[1]) >= len(active) and not match[2].strip():
            blocks.append((language, "\n".join(lines), start))
            active = None
        elif active is not None:
            lines.append(line)
    if active is not None:
        errors.append(f"unclosed fence at line {start}")
    return blocks, errors

def without_fences(text: str) -> str:
    out = []
    inside = False
    for line in text.splitlines():
        if re.match(r"^\s*(`{3,}|~{3,})", line):
            inside = not inside
            out.append("")
        else:
            out.append("" if inside else line)
    return "\n".join(out)

def tracked_markdown(root: Path) -> list[str]:
    proc = subprocess.run(["git", "-C", str(root), "ls-files", "-z", "--", "*.md"],
                          capture_output=True, check=False)
    if proc.returncode:
        raise SystemExit("git ls-files failed; reports only read tracked documentation")
    return sorted(rel for rel in proc.stdout.decode().split("\0") if rel)

def report(mode: str, checks: list[dict], **extra: object) -> dict:
    failed = [item for item in checks if item["status"] == "FAIL"]
    return {
        "schema_version": 1,
        "mode": mode,
        "scope": "Documentation syntax and links of the surviving tracked docs; NOT product correctness.",
        "status": "PASS" if not failed else "FAIL",
        "checks_total": len(checks),
        "checks_passed": len(checks) - len(failed),
        "checks_failed": len(failed),
        **extra,
        "checks": checks,
        "not_run": ["Go product implementation and tests", "TUI runtime or TypeScript type-check",
                    "provider authentication or paid calls",
                    "macOS/Linux/Windows product verification", "independent reviewer"],
    }

def preflight(root: Path) -> dict:
    checks = []
    for name in SURVIVING:
        present = (root / name).is_file()
        checks.append({"check": f"surviving_input:{name}", "status": "PASS" if present else "FAIL",
                       "detail": "tracked documentation input" if present else "missing"})
    return report("preflight", checks)

def full(root: Path) -> dict:
    checks: list[dict] = []
    def add(name: str, ok: bool, detail: object) -> None:
        checks.append({"check": name, "status": "PASS" if ok else "FAIL", "detail": detail})

    missing = [name for name in SURVIVING if not (root / name).is_file()]
    add("required_artifacts", not missing, {"missing": missing})
    syntax_counts = collections.Counter()
    files = tracked_markdown(root)
    add("tracked_markdown", bool(files), {"files": len(files)})
    for rel in files:
        path = root / rel
        try:
            text = path.read_text(encoding="utf-8")
        except UnicodeError as exc:
            add(f"utf8:{rel}", False, str(exc))
            continue
        add(f"utf8:{rel}", bool(text.strip()) and "\ufffd" not in text,
            "nonempty UTF-8; no replacement characters")
        blocks, errors = fences(text)
        add(f"fences:{rel}", not errors, errors or {"balanced_blocks": len(blocks)})
        broken = []
        for target in re.findall(r"\[[^\]\n]+\]\(([^)]+)\)", without_fences(text)):
            target = target.split("#", 1)[0]
            if not target or re.match(r"[a-zA-Z][a-zA-Z0-9+.-]*:", target):
                continue
            linked = (path.parent / unquote(target)).resolve()
            if not linked.is_relative_to(root.resolve()) or not linked.exists():
                broken.append(target)
        add(f"local_links:{rel}", not broken, broken or "all relative link targets exist within bundle")
        for lang, source, line in blocks:
            if lang not in {"json", "toml", "go"}:
                continue
            syntax_counts[lang] += 1
            try:
                if lang == "json":
                    json.loads(source)
                elif lang == "toml":
                    tomllib.loads(source)
                elif shutil.which("gofmt"):
                    proc = subprocess.run(["gofmt", "-e"], input="package docprobe\n"+source+"\n", text=True,
                                          capture_output=True, timeout=5)
                    if proc.returncode:
                        raise ValueError(proc.stderr.strip())
                else:
                    continue
                add(f"syntax:{lang}:{rel}:{line}", True, "syntax only; not application execution or type-checking")
            except (ValueError, subprocess.TimeoutExpired) as exc:
                add(f"syntax:{lang}:{rel}:{line}", False, str(exc))
    return report("full", checks, example_counts=dict(syntax_counts),
                  gofmt_available=bool(shutil.which("gofmt")),
                  gofmt_scope="syntax parse only; no type-checking, compilation, or product tests")

def report_bytes(value: dict) -> bytes:
    return (json.dumps(value, ensure_ascii=False, indent=2)+"\n").encode("utf-8")

def write_report(path: Path, value: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(report_bytes(value))

def check_bundle_path(root: Path, rel: str, *, missing_ok: bool = False) -> Path:
    path = root / rel
    current = root
    for part in Path(rel).parts:
        current /= part
        try:
            mode = current.lstat().st_mode
        except FileNotFoundError:
            if missing_ok:
                return path
        else:
            if (stat.S_ISREG if current == path else stat.S_ISDIR)(mode):
                continue
        raise SystemExit(f"missing or unsafe bundle path: {rel}")
    return path

def regenerate(root: Path) -> dict:
    destinations = {rel: check_bundle_path(root, rel, missing_ok=True)
                    for rel in (INITIAL_REPORT, FULL_REPORT, MANIFEST)}
    inputs = {rel: check_bundle_path(root, rel) for rel in MANIFEST_FILES if rel not in destinations}
    initial = preflight(root)
    if initial["status"] != "PASS":
        return initial
    final = full(root)
    if final["status"] != "PASS":
        return final
    contents = {INITIAL_REPORT: report_bytes(initial), FULL_REPORT: report_bytes(final)}
    hashes = {rel: hashlib.sha256(path.read_bytes()).hexdigest() for rel, path in inputs.items()}
    hashes.update({rel: hashlib.sha256(data).hexdigest() for rel, data in contents.items()})
    contents[MANIFEST] = "".join(f"{hashes[rel]}  {rel}\n" for rel in MANIFEST_FILES).encode("utf-8")

    staged: dict[Path, Path] = {}
    try:
        for rel, path in destinations.items():
            path.parent.mkdir(exist_ok=True)
            with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as temp:
                staged[path] = Path(temp.name)
                temp.write(contents[rel])
        for path, temp in staged.items():
            os.replace(temp, path)
    finally:
        for temp in staged.values():
            temp.unlink(missing_ok=True)
    return final

def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=BASE)
    parser.add_argument("--output", type=Path, default=None)
    parser.add_argument("--regenerate", action="store_true",
                        help="write the preflight report, the full report, then manifest.sha256")
    args = parser.parse_args()
    root = args.root.resolve()
    if args.regenerate:
        value = regenerate(root)
        print(f"{value['status']}: {value['checks_passed']}/{value['checks_total']} document checks; {value['checks_failed']} failures")
        if value["status"] != "PASS":
            print("Validation failed; no bundle files were replaced.")
            return 1
        print("Regenerated evidence/document-checks-initial.json, evidence/document-checks.json and manifest.sha256")
        return 0
    value = full(root)
    output = args.output or root/FULL_REPORT
    write_report(output, value)
    print(f"{value['status']}: {value['checks_passed']}/{value['checks_total']} document checks; {value['checks_failed']} failures")
    for item in value["checks"]:
        if item["status"] == "FAIL":
            print(json.dumps(item, ensure_ascii=False))
    print(f"Evidence: {output}")
    print("No product tests, live calls, user credential reads, or cross-platform application tests were run.")
    return 0 if value["status"] == "PASS" else 1

if __name__ == "__main__":
    raise SystemExit(main())
