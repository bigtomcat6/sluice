#!/usr/bin/env python3
"""Validate this documentation bundle, not the future router implementation.

Python 3.11+ is required for tomllib. Optional gofmt checks only Go syntax;
no product source, application tests, network requests, or credentials are used.
"""
from __future__ import annotations
import argparse
import collections
import datetime as dt
import hashlib
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tomllib
from fractions import Fraction
from urllib.parse import unquote

BASE = Path(__file__).resolve().parents[1]
MAINS = {
    "scope": "docs/superpowers/specs/2026-09-20-llm-router-mvp-scope.md",
    "architecture": "docs/superpowers/specs/2026-09-20-llm-router-architecture-design.md",
    "plan": "docs/superpowers/plans/2026-09-20-llm-router-mvp-implementation-plan.md",
}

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

def run(root: Path) -> dict:
    checks: list[dict] = []
    def add(name: str, ok: bool, detail: object) -> None:
        checks.append({"check": name, "status": "PASS" if ok else "FAIL", "detail": detail})

    needed = list(MAINS.values()) + ["README.md", "docs/reviews/2026-09-20-llm-router-r1-review.md"]
    missing = [name for name in needed if not (root / name).is_file()]
    add("required_artifacts", not missing, {"missing": missing})
    texts: dict[str, str] = {}
    all_blocks: dict[str, list] = {}
    stats = {}
    syntax_counts = collections.Counter()
    for path in sorted(root.rglob("*.md")):
        rel = path.relative_to(root).as_posix()
        try:
            text = path.read_text(encoding="utf-8")
            texts[rel] = text
            add(f"utf8:{rel}", bool(text.strip()) and "\ufffd" not in text, "nonempty UTF-8; no replacement characters")
        except UnicodeError as exc:
            add(f"utf8:{rel}", False, str(exc))
            continue
        blocks, errors = fences(text)
        all_blocks[rel] = blocks
        add(f"fences:{rel}", not errors, errors or {"balanced_blocks": len(blocks)})
        if rel in MAINS.values():
            stats[rel] = {
                "bytes": path.stat().st_size,
                "characters": len(text),
                "lines": len(text.splitlines()),
                "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
            }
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

    if all(name in texts for name in MAINS.values()):
        scope, arch, plan = [texts[MAINS[name]] for name in ("scope", "architecture", "plan")]
        requirements = re.findall(r"^\| (R\d{2}) \|", scope, re.M)
        acceptance = re.findall(r"^\| (AC\d{2}) \|", scope, re.M)
        tasks = re.findall(r"^## P\d+\. Task (T\d{2}) —", plan, re.M)
        add("requirements_22_unique", requirements == [f"R{i:02}" for i in range(1,23)], requirements)
        add("acceptance_30_unique", acceptance == [f"AC{i:02}" for i in range(1,31)], acceptance)
        add("tasks_18_unique", tasks == [f"T{i:02}" for i in range(1,19)], tasks)
        rows = re.findall(r"^\| (R\d{2}) \| ([^\n]+) \| ([^\n]+) \|$", plan, re.M)
        r_seen = [r[0] for r in rows]
        t_seen = set()
        ac_seen = set()
        problems = []
        for rid, cols, ac in rows:
            tids = set(re.findall(r"\bT\d{2}\b", cols))
            aids = set(re.findall(r"\bAC\d{2}\b", ac))
            t_seen |= tids; ac_seen |= aids
            if not tids or not aids or tids-set(tasks) or aids-set(acceptance):
                problems.append(rid)
        add("traceability_closed", set(r_seen)==set(requirements) and len(r_seen)==len(requirements)
            and t_seen==set(tasks) and ac_seen==set(acceptance) and not problems,
            {"rows":len(rows),"covered_tasks":len(t_seen),"covered_acceptance":len(ac_seen),"invalid_rows":problems})
        for label, prefix, expected in [("requirements","R", set(requirements)),("acceptance","AC",set(acceptance)),("tasks","T",set(tasks))]:
            references = set(re.findall(rf"\b{prefix}\d{{2}}\b", scope+"\n"+arch+"\n"+plan))
            add(f"known_{label}_references", not (references-expected), sorted(references-expected))
        source_defs=set(re.findall(r"^\| (SRC\d{2}) \|",arch,re.M))
        refs=set(re.findall(r"\bSRC\d{2}\b", scope+arch+plan))
        add("source_registry_14_closed", source_defs=={f"SRC{i:02}" for i in range(1,15)} and not refs-source_defs,
            {"registered":len(source_defs),"unresolved":sorted(refs-source_defs)})
        placeholders = []
        for rel in MAINS.values():
            for number, line in enumerate(texts[rel].splitlines(), 1):
                if re.search(r"\b(?:TODO|TBD|FIXME|PLACEHOLDER)\b",line):
                    placeholders.append(f"{rel}:{number}")
        add("no_open_placeholders_in_main_docs", not placeholders, placeholders)
        completed = re.findall(r"^\s*- \[[xX]\]",plan,re.M)
        pending = re.findall(r"^\s*- \[ \]",plan,re.M)
        add("implementation_remains_unexecuted", not completed and len(pending)>=18*4,
            {"checked_steps":len(completed),"unchecked_steps":len(pending)})
        concepts = {
            "no_tui_database_access": all("TUI" in x and "SQLite" in x for x in (scope,arch,plan)),
            "one_virtual_model": all("deepseek-auto" in x for x in (scope,arch,plan)),
            "two_targets": all("opencode-go" in x and "openrouter" in x for x in (scope,arch,plan)),
            "zero_automatic_retries": all("零自动重试" in x or "自动 retry/fallback 数量为 0" in x for x in (scope,arch,plan)),
            "read_only_settings": all("Settings" in x and "只读" in x for x in (scope,arch,plan)),
            "no_dto_revision_alias": "generated_at、revision、status" not in plan and '"config_revision"' in arch,
            "credential_source_field_consistent": '`source = "opencode"`' not in scope,
            "degraded_admission_contract": "telemetry_unavailable" in arch and "暂停新接纳" in scope and "锁存 degraded" in plan,
        }
        for key,ok in concepts.items():
            add("contract_marker:"+key,ok,"marker consistency only; human semantic review remains required")

        # Validate written examples via a separate mathematical reference model.
        tomls=[tomllib.loads(src) for lang,src,_ in all_blocks[MAINS["architecture"]] if lang=="toml"]
        cfg=next(x for x in tomls if "routing" in x)
        schedule=cfg["routing"]
        weekdays={"mon":0,"tue":1,"wed":2,"thu":3,"fri":4,"sat":5,"sun":6}
        allowed={weekdays[x] for x in schedule["peak_weekdays"]}
        windows=[]
        for entry in schedule["peak_windows"]:
            left,right=entry.split("-")
            h,m=map(int,left.split(":")); left_min=h*60+m
            h,m=map(int,right.split(":")); right_min=h*60+m
            windows.append((left_min,right_min))
        def band(at: dt.datetime) -> str:
            at=at.astimezone(dt.timezone.utc)
            minute=at.hour*60+at.minute
            return "Peak" if at.weekday() in allowed and any(a<=minute<b for a,b in windows) else "OffPeak"
        examples = re.findall(r'\{"(2026-[^"]+Z)", (OffPeak|Peak)\}',plan)
        results=[]
        for instant,want in examples:
            got=band(dt.datetime.fromisoformat(instant.replace("Z","+00:00")))
            results.append({"at":instant,"expected":want,"actual":got})
        add("calendar_document_example_oracle", len(examples)>=6 and all(x["expected"]==x["actual"] for x in results),results)
        snap=next(json.loads(src) for lang,src,_ in all_blocks[MAINS["architecture"]] if lang=="json" and '"api_version"' in src)
        required={"api_version","server_epoch","sequence","generated_at","config_revision","data_state","status","settings","sessions","recent_requests","counts","usage_today_utc","truncated"}
        add("snapshot_complete_empty_state", required.issubset(snap) and len(snap["settings"].get("targets",[]))==2
            and len(snap["sessions"])==0 and len(snap["recent_requests"])==0,
            {"keys":sorted(snap),"configured_targets":len(snap["settings"].get("targets",[]))})
        at=dt.datetime.fromisoformat(snap["generated_at"].replace("Z","+00:00"))
        expected_band="peak" if band(at)=="Peak" else "off_peak"
        boundary=dt.datetime.fromisoformat(snap["status"]["next_boundary_at"].replace("Z","+00:00"))
        add("snapshot_calendar_consistency", snap["status"]["pricing_band"]==expected_band and boundary>at
            and band(boundary)!=band(boundary-dt.timedelta(seconds=1)),
            {"current_band":expected_band,"next_boundary":boundary.isoformat()})
        price=next(x["prices"]["go_off_peak"] for x in tomls if "prices" in x)
        nano=(Fraction(1000-900)*Fraction(price["input_usd_per_million"])
              +Fraction(900)*Fraction(price["cached_usd_per_million"])
              +Fraction(100)*Fraction(price["output_usd_per_million"]))*1000
        add("cost_document_example_oracle", nano==77700 and "*amount != 77700" in plan,
            {"P":1000,"C":900,"O":100,"exact_nanodollars":str(nano),"actual_product_test":False})
    else:
        add("main_docs_available_for_cross_review",False,"one or more required documents missing")
    failed=[item for item in checks if item["status"]=="FAIL"]
    return {
        "schema_version":1,
        "generated_at":dt.datetime.now(dt.timezone.utc).isoformat(),
        "scope":"Documentation syntax, links, identifiers, contract markers, and independent example arithmetic; NOT product correctness.",
        "status":"PASS" if not failed else "FAIL",
        "checks_total":len(checks),"checks_passed":len(checks)-len(failed),"checks_failed":len(failed),
        "example_counts":dict(syntax_counts),"gofmt_available":bool(shutil.which("gofmt")),
        "gofmt_scope":"syntax parse only; no type-checking, compilation, or product tests",
        "main_document_stats":stats,
        "checks":checks,
        "not_run":["Go product implementation and tests","TUI runtime or TypeScript type-check","actual OpenCode integration", "provider authentication or paid calls","macOS/Linux/Windows product verification","independent reviewer"],
    }

def main() -> int:
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root",type=Path,default=BASE)
    parser.add_argument("--output",type=Path,default=None)
    args=parser.parse_args()
    report=run(args.root.resolve())
    output=args.output or args.root/"evidence/document-checks.json"
    output.parent.mkdir(parents=True,exist_ok=True)
    output.write_text(json.dumps(report,ensure_ascii=False,indent=2)+"\n",encoding="utf-8")
    print(f"{report['status']}: {report['checks_passed']}/{report['checks_total']} document checks; {report['checks_failed']} failures")
    for item in report["checks"]:
        if item["status"]=="FAIL": print(json.dumps(item,ensure_ascii=False))
    print(f"Evidence: {output}")
    print("No product tests, live calls, user credential reads, or cross-platform application tests were run.")
    return 0 if report["status"]=="PASS" else 1

if __name__=="__main__":
    raise SystemExit(main())
