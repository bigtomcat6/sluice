#!/usr/bin/env python3
"""Mechanical ModelRouter/Model Router -> Sluice rename for tracked files.

Run from anywhere inside a Git work tree:

    python3 -m scripts.rename

The tool deliberately has no dry-run mode.  It only touches files that Git
already tracks, never stages, commits or resets anything, and is idempotent:
a second run on an already renamed tree reports the same protected paths but
changes no bytes.

Semantic protection is more important than coverage.  Values that are part of
an existing on-disk or on-the-wire contract (HMAC/AAD domains, database or
artifact schemas, file magic, Keychain services, WebView storage keys,
compatibility constants and OpenCode provider identifiers) are either left as
exact protected spans or the whole file is excluded and reported for a manual
follow-up.  Unknown schema-like literals make the run fail closed instead of
being rewritten blindly.
"""

from __future__ import annotations

import fnmatch
import os
import re
import stat
import subprocess
import sys
import tempfile
from dataclasses import dataclass, field
from pathlib import Path
from typing import Dict, Iterable, List, Optional, Sequence, Tuple


EXIT_OK = 0
EXIT_USAGE = 2
EXIT_CONFLICT = 3
EXIT_RISK = 4
EXIT_WRITE = 5


# Longest / most specific first.  The replacements are intentionally literal;
# there is no case folding and no fuzzy matching.
TOKEN_RULES: Tuple[Tuple[str, str], ...] = (
    ("bigtomcat6/model-router", "bigtomcat6/sluice"),
    ("mr-candidate", "sluice-candidate"),
    ("Model Router", "Sluice"),
    ("ModelRouter", "Sluice"),
    ("model-router", "sluice"),
    ("modelrouter", "sluice"),
    ("model_router", "sluice"),
    ("MODEL_ROUTER", "SLUICE"),
)

# The bundle identifier is only changed in product/release identity files.
# Runtime compatibility code, the Keychain tuple and migration code are
# excluded below and handled by hand.
IDENTITY_RULE = ("local.modelrouter.gui", "local.sluice.gui")

# Files that are excluded from automatic content and path changes.  The value
# explains the manual follow-up.  Globs use fnmatch semantics, so '*' also
# matches '/' here; every pattern is written with that in mind.
PROTECTED_GLOBS: Tuple[Tuple[str, str], ...] = (
    ("docs/evidence/**", "historical evidence; task 4 cleanup decides delete/redact"),
    ("docs/superpowers/**", "historical plans/specs that cite old commits"),
    ("THIRD_PARTY_NOTICES.md",
     "true third-party attribution: reference repository, commit and product spelling"),
    ("scripts/rename/**",
     "the rename tool and its synthetic fixtures intentionally contain old and new names"),
    ("internal/platform/app_names.go",
     "current/legacy OS directory and Core names; add new names, keep ModelRouter legacy"),
    ("internal/platform/app_names_test.go",
     "current/legacy OS directory and Core names"),
    ("internal/privacy/pii/guardort/artifact_test.go",
     "hardcodes platform.CoreExecutableName; update with the app_names identity"),
    ("internal/app/rename_migration*.go",
     "directory migration reads the old ModelRouter layout"),
    ("internal/coreruntime/layout.go",
     "Go module/command build identity; ModelRouter must remain a legacy layout"),
    ("internal/coreruntime/layout_test.go",
     "Go module/command build identity; ModelRouter must remain a legacy layout"),
    ("internal/coreruntime/provenance_fixture.go",
     "fixture build identity accepts ModelRouter layouts"),
    ("internal/coreruntime/provenance_fixture_names_test.go",
     "fixture build identity accepts ModelRouter layouts"),
    ("internal/coreruntime/stage.go",
     "official bundle/Team trust anchor; needs coordinated old/new identity"),
    ("internal/coreruntime/provenance_darwin_test.go",
     "signed identity fixtures pin the official bundle identifier"),
    ("apps/gui/src-tauri/src/update/**",
     "updater identity, Keychain tuple and install/upgrade migration"),
    ("apps/gui/src-tauri/tests/update_*.rs",
     "updater identity, Keychain tuple and install/upgrade migration"),
    ("apps/gui/src-tauri/src/manager/bootstrap.rs",
     "bootstrap parses old Core migration diagnostics and environment"),
    ("apps/gui/src-tauri/src/opencode.rs",
     "historical OpenCode provider IDs and private wire headers"),
    ("apps/gui/src-tauri/src/opencode/**",
     "historical OpenCode provider IDs and private wire headers"),
    ("apps/gui/src-tauri/resources/opencode-managed-switch/**",
     "managed OpenCode provider/wire identifiers"),
    ("apps/gui/src-tauri/resources/opencode-strict-switch/**",
     "strict OpenCode provider migration and wire identifiers"),
    ("tests/integration/managed_switch/**",
     "managed OpenCode provider/wire fixtures"),
    ("tests/integration/nonfork_bridge/**",
     "nonfork bridge wire headers and provider IDs"),
    ("tests/integration/strict_loop/**",
     "strict-selection wire headers"),
    ("internal/app/naming_residue_test.go",
     "naming guard across old and new OpenCode entries"),
    ("scripts/release/runtime_manifest.py",
     "accepts ModelRouter build identities as a legacy layout"),
    ("scripts/release/tests/test_runtime_manifest.py",
     "pins the pre-ModelRouter and ModelRouter build identity matrix"),
    ("scripts/release/live_core_upgrade.py",
     "fixture bundle identity and ModelRouter build identity"),
    ("scripts/release/tests/test_live_core_upgrade.py",
     "fixture bundle identity and ModelRouter build identity"),
    ("scripts/release/build_lifecycle_fixture.py",
     "lifecycle fixture bundle identifier and Core paths"),
    ("apps/gui/src-tauri/src/lifecycle_probe.rs",
     "lifecycle fixture bundle identifier and Core paths"),
)

# Files where local.modelrouter.gui is the new product identity and should be
# replaced.  Everything else keeps the old identifier for compatibility or for
# a coordinated manual change.
IDENTITY_GLOBS: Tuple[str, ...] = (
    "apps/gui/src-tauri/tauri.conf.json",
    "apps/gui/macos/**",
    "scripts/release/archive.py",
    "scripts/release/apple.py",
    "scripts/release/build_macos.py",
    "scripts/release/actions_post.py",
    "scripts/release/contract.py",
    "scripts/release/dmg.py",
    "scripts/release/github.py",
    "scripts/release/tests/test_apple.py",
    "scripts/release/tests/test_archive.py",
    "scripts/release/tests/test_actions_post.py",
    "scripts/release/tests/test_dmg.py",
    "scripts/release/tests/test_github.py",
    "scripts/release/tests/test_updater_artifacts.py",
    "docs/macos-release.md",
    ".github/workflows/release-macos.yml",
)

# Exact wire/magic/storage/state values.  These are protected even in files
# that are otherwise rewritten.  The patterns are kept narrow on purpose.
SPAN_PATTERNS: Tuple[re.Pattern, ...] = (
    # Every private/external X-ModelRouter-* header, in either case.
    re.compile(r"(?i)x-modelrouter(?:-[a-z0-9*]+)*"),
    # Managed OpenCode provider and bridge identifiers.
    re.compile(r"modelrouter-managed[A-Za-z0-9._/-]*"),
    re.compile(r"modelrouter\.(?:managed|nonfork|opencode)[A-Za-z0-9._-]*"),
    re.compile(r"modelrouter-(?:opencode|warmup)[A-Za-z0-9._-]*"),
    re.compile(r"modelrouter-failure-text"),
    # HMAC/domain-separation and artifact schema literals.
    re.compile(r"modelrouter/[A-Za-z0-9._/-]+"),
    re.compile(
        r"model-router/(?:guard-ort|router|quota-sampling-scope|image-capability)"
        r"(?:/[A-Za-z0-9._-]*)*"
    ),
    # Release body marker / external status context.  Keep the colon so Cargo
    # package names and temporary directories still move.
    re.compile(r"model-router-release:"),
    # WebView localStorage keys (old users' data must remain readable).
    re.compile(
        r"model-router:\s*(?:c7|target-group|provider-arrange|schedule-import|conversion-read)"
        r"[A-Za-z0-9:/._-]*"
    ),
    # The auth challenge realm is an external string.
    re.compile(r'Bearer realm="model-router"'),
)

HISTORICAL_LINK_PATTERN = re.compile(
    r"https?://(?:www\.)?github\.com/bigtomcat6/model-router/"
    r"(?:actions|commit|tree|blob|pull|releases|issues)/[^\s)\]}'\"<>]+"
)

# Unknown schema-like literals must not be rewritten blindly.  These are
# checked only outside protected spans and only in files that are otherwise
# eligible, so the tool fails closed with a path/line instead of guessing.
RISK_PATTERNS: Tuple[re.Pattern, ...] = (
    re.compile(r"(?<![\w-])(?:model-router|modelrouter)/[a-z0-9][a-z0-9-]*/v[0-9]+"),
    re.compile(r"(?<![\w-])model-router:[a-z0-9][a-z0-9-]*:"),
)

BINARY_PROBE_BYTES = 8192
SKIP_DIR_NAMES = frozenset({".git", "node_modules"})


class RenameError(Exception):
    def __init__(self, code: int, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


@dataclass
class FileResult:
    path: str
    action: str
    reason: str = ""


@dataclass
class Report:
    repo: str = ""
    tracked: int = 0
    text: int = 0
    binary: int = 0
    skipped: List[FileResult] = field(default_factory=list)
    protected_spans: List[FileResult] = field(default_factory=list)
    renamed: List[Tuple[str, str]] = field(default_factory=list)
    rewritten: List[str] = field(default_factory=list)
    missing: List[str] = field(default_factory=list)
    symlinks: List[str] = field(default_factory=list)
    unsafe: List[str] = field(default_factory=list)
    ignored_dirs: List[FileResult] = field(default_factory=list)
    conflicts: List[str] = field(default_factory=list)
    risks: List[str] = field(default_factory=list)


@dataclass
class Plan:
    path_map: Dict[str, str] = field(default_factory=dict)
    writes: Dict[str, bytes] = field(default_factory=dict)
    report: Report = field(default_factory=Report)


def _run_git(root: Path, args: Sequence[str]) -> bytes:
    proc = subprocess.run(
        ["git", "-C", str(root), *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if proc.returncode != 0:
        detail = proc.stderr.decode("utf-8", "replace").strip()
        raise RenameError(EXIT_USAGE, "git %s failed: %s" % (" ".join(args), detail))
    return proc.stdout


def find_repo_root(start: Optional[Path] = None) -> Path:
    cwd = Path(start or os.getcwd())
    try:
        inside = _run_git(cwd, ["rev-parse", "--is-inside-work-tree"]).strip()
    except RenameError as exc:
        raise RenameError(EXIT_USAGE, "not inside a Git work tree: %s" % exc.message)
    if inside != b"true":
        raise RenameError(EXIT_USAGE, "not inside a Git work tree")
    top = _run_git(cwd, ["rev-parse", "--show-toplevel"]).strip()
    if not top:
        raise RenameError(EXIT_USAGE, "Git did not report a work-tree root")
    root = Path(os.fsdecode(top)).resolve()
    if not root.is_dir():
        raise RenameError(EXIT_USAGE, "Git work-tree root is not a directory")
    return root


def tracked_paths(root: Path) -> List[str]:
    raw = _run_git(root, ["ls-files", "-z", "--cached"])
    paths = [os.fsdecode(chunk) for chunk in raw.split(b"\0") if chunk]
    result = []
    for rel in paths:
        if not rel or rel.startswith(".git/") or rel == ".git":
            continue
        result.append(rel)
    return result


def _matches_any(rel: str, globs: Iterable[str]) -> bool:
    return any(fnmatch.fnmatchcase(rel, pattern) for pattern in globs)


def protected_reason(rel: str) -> Optional[str]:
    for pattern, reason in PROTECTED_GLOBS:
        if fnmatch.fnmatchcase(rel, pattern):
            return reason
    return None


def identity_file(rel: str) -> bool:
    return _matches_any(rel, IDENTITY_GLOBS)


def has_skip_dir(rel: str) -> bool:
    return any(part in SKIP_DIR_NAMES for part in Path(rel).parts)


def _resolved_within(root: Path, path: Path) -> bool:
    try:
        real = path.resolve()
        root_real = root.resolve()
    except OSError:
        return False
    return real == root_real or root_real in real.parents


def _is_binary_bytes(data: bytes) -> bool:
    return b"\0" in data[:BINARY_PROBE_BYTES]


def _protect_spans(text: str, rel: str, allow_identity: bool) -> List[Tuple[int, int]]:
    spans: List[Tuple[int, int]] = []
    for pattern in SPAN_PATTERNS:
        for match in pattern.finditer(text):
            spans.append((match.start(), match.end()))

    # The Keychain tuple and other local.modelrouter.* namespaces are kept.
    # In identity files the bundle prefix local.modelrouter.gui may move, but a
    # suffix such as local.modelrouter.managed.* must still stay exact.
    if allow_identity:
        local_pattern = re.compile(
            r"local\.modelrouter\.(?!gui(?:\.|$|[^A-Za-z0-9_]))[A-Za-z0-9._-]+"
        )
    else:
        local_pattern = re.compile(r"local\.modelrouter\.[A-Za-z0-9._-]+")
    for match in local_pattern.finditer(text):
        spans.append((match.start(), match.end()))

    # Old-repository run/commit/release links in current documentation are
    # real historical evidence.  Do not fabricate links into a repository that
    # never had those runs.  Test fixtures under scripts/ are not covered.
    if rel == "README.md" or rel.startswith("docs/"):
        for match in HISTORICAL_LINK_PATTERN.finditer(text):
            spans.append((match.start(), match.end()))

    spans.sort()
    merged: List[Tuple[int, int]] = []
    for start, end in spans:
        if not merged or start > merged[-1][1]:
            merged.append((start, end))
        elif end > merged[-1][1]:
            merged[-1] = (merged[-1][0], end)
    return merged


def _inside_spans(start: int, end: int, spans: Sequence[Tuple[int, int]]) -> bool:
    for span_start, span_end in spans:
        if start >= span_start and end <= span_end:
            return True
        if span_start > start:
            break
    return False


def _replace_tokens(text: str, allow_identity: bool) -> str:
    if allow_identity:
        text = text.replace(IDENTITY_RULE[0], IDENTITY_RULE[1])
    for old, new in TOKEN_RULES:
        if old in text:
            text = text.replace(old, new)
    return text


def rewrite_text(text: str, rel: str) -> str:
    allow_identity = identity_file(rel)
    spans = _protect_spans(text, rel, allow_identity)
    pieces: List[str] = []
    position = 0
    for start, end in spans:
        pieces.append(_replace_tokens(text[position:start], allow_identity))
        pieces.append(text[start:end])
        position = end
    pieces.append(_replace_tokens(text[position:], allow_identity))
    return "".join(pieces)


GO_IMPORT_ENTRY = re.compile(r'^(\s*(?:[A-Za-z_.][A-Za-z0-9_.]*\s+)?")(model-router/)')
GO_IMPORT_ONE = re.compile(r'^(\s*import\s+(?:[A-Za-z_.][A-Za-z0-9_.]*\s+)?")(model-router/)')
GO_IMPORT_BLOCK = re.compile(r"^\s*import\s*\(")
LINKER_MODULE = re.compile(r"(-X[ =]'?)(model-router/internal/)")


def _rewrite_go_imports(text: str) -> str:
    """Change only import paths, never arbitrary string literals.

    A protected file may contain `case "model-router/cmd/router"` or a legacy
    schema string; those must stay exact.  Go imports are unambiguous: a
    single-line import or one entry inside an import block.
    """
    lines = text.splitlines(keepends=True)
    in_block = False
    for index, line in enumerate(lines):
        if in_block:
            if line.lstrip().startswith(")"):
                in_block = False
                continue
            match = GO_IMPORT_ENTRY.match(line)
            if match is not None:
                lines[index] = match.group(1) + "sluice/" + line[match.end():]
            continue
        if GO_IMPORT_BLOCK.match(line):
            in_block = True
            continue
        match = GO_IMPORT_ONE.match(line)
        if match is not None:
            lines[index] = match.group(1) + "sluice/" + line[match.end():]
    return "".join(lines)


def rewrite_protected_text(text: str, rel: str) -> str:
    """Keep semantic literals, but keep the file buildable.

    Protected Go files still have to import the renamed module and pass the
    renamed module path to -X flags.  The GUI executable has no legacy alias,
    so its basename always moves; the Core executable and identity values do
    not.  Historical documents and the rename tool's own fixtures stay byte
    exact.  The remaining product/compatibility names are a manual follow-up.
    """
    if rel.startswith(("docs/", "scripts/rename/")) or rel.endswith((".md", ".txt", ".rst")):
        return text
    text = text.replace("model-router-gui", "sluice-gui")
    if rel.endswith(".go"):
        text = _rewrite_go_imports(text)
    return LINKER_MODULE.sub(r"\1sluice/internal/", text)


def _path_rewrite(rel: str) -> str:
    new = rel
    for old, replacement in TOKEN_RULES:
        new = new.replace(old, replacement)
    return new


def _scan_risks(text: str, spans: Sequence[Tuple[int, int]]) -> List[int]:
    lines: List[int] = []
    for pattern in RISK_PATTERNS:
        for match in pattern.finditer(text):
            if _inside_spans(match.start(), match.end(), spans):
                continue
            line = text.count("\n", 0, match.start()) + 1
            lines.append(line)
    return sorted(set(lines))


def _atomic_write(path: Path, data: bytes, mode: int) -> None:
    parent = path.parent
    parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix=".sluice-rename-", dir=str(parent))
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(temporary, stat.S_IMODE(mode))
        os.replace(temporary, str(path))
    except Exception:
        try:
            os.unlink(temporary)
        except OSError:
            pass
        raise


def _casefold_index(paths: Iterable[str]) -> Dict[str, List[str]]:
    index: Dict[str, List[str]] = {}
    for rel in paths:
        index.setdefault(rel.casefold(), []).append(rel)
    return index


def _check_path_conflicts(root: Path, original: Sequence[str], path_map: Dict[str, str]) -> List[str]:
    conflicts: List[str] = []
    original_set = set(original)
    folded = _casefold_index(original)
    destinations: Dict[str, str] = {}
    for old, new in path_map.items():
        if new == old:
            continue
        if new in original_set and new != old:
            conflicts.append("%s -> %s: destination is already tracked" % (old, new))
            continue
        previous = destinations.get(new)
        if previous is not None and previous != old:
            conflicts.append("%s and %s both map to %s" % (previous, old, new))
            continue
        destinations[new] = old
        new_folded = new.casefold()
        collision = False
        for existing in folded.get(new_folded, []):
            if existing != old:
                conflicts.append(
                    "%s -> %s: case-insensitive collision with %s" % (old, new, existing)
                )
                collision = True
                break
        if collision:
            continue
        destination = root / new
        if not _resolved_within(root, destination):
            conflicts.append("%s -> %s: destination resolves outside the work tree" % (old, new))
            continue
        if os.path.lexists(str(destination)):
            try:
                same = os.path.samefile(str(root / old), str(destination))
            except OSError:
                same = False
            if not same:
                conflicts.append("%s -> %s: destination already exists" % (old, new))
                continue
        parent = destination.parent
        while parent != root and root in parent.parents:
            if parent.exists() and not parent.is_dir():
                conflicts.append("%s -> %s: parent is not a directory" % (old, new))
                break
            parent = parent.parent
    return conflicts


def _prune_empty_dirs(root: Path, directories: Iterable[Path]) -> None:
    ordered = sorted({path for path in directories}, key=lambda item: len(item.parts), reverse=True)
    for directory in ordered:
        current = directory
        while current != root and root in current.parents:
            try:
                current.rmdir()
            except OSError:
                break
            current = current.parent


def build_plan(root: Path) -> Plan:
    plan = Plan()
    report = plan.report
    report.repo = str(root)
    tracked = tracked_paths(root)
    report.tracked = len(tracked)

    existing: List[str] = []
    for rel in tracked:
        absolute = root / rel
        if has_skip_dir(rel):
            if absolute.exists() and not absolute.is_symlink():
                report.ignored_dirs.append(FileResult(rel, "ignored", "node_modules/.git content"))
            continue
        if not _resolved_within(root, absolute):
            report.unsafe.append(rel)
            continue
        if absolute.is_symlink():
            report.symlinks.append(rel)
            continue
        if not absolute.is_file():
            if not absolute.exists():
                report.missing.append(rel)
            continue
        existing.append(rel)

    original_set = list(existing)
    for rel in existing:
        absolute = root / rel
        reason = protected_reason(rel)
        if reason is not None:
            # Keep semantic literals, but update the Go module imports and -X
            # linker module paths so the protected file still builds.
            raw = None
            try:
                raw = absolute.read_bytes()
            except OSError:
                report.missing.append(rel)
                continue
            if _is_binary_bytes(raw):
                report.binary += 1
                continue
            bom = raw.startswith(b"\xef\xbb\xbf")
            payload = raw[3:] if bom else raw
            try:
                text = payload.decode("utf-8")
            except UnicodeDecodeError:
                report.binary += 1
                continue
            rewritten = rewrite_protected_text(text, rel)
            if rewritten != text:
                plan.writes[rel] = (b"\xef\xbb\xbf" if bom else b"") + rewritten.encode("utf-8")
            if rewritten != text or any(
                old in text for old in ("ModelRouter", "Model Router", "model-router",
                                        "modelrouter", "model_router", "MODEL_ROUTER",
                                        "mr-candidate")
            ) or any(
                token in rel for token in ("ModelRouter", "model-router", "modelrouter",
                                           "model_router", "MODEL_ROUTER", "mr-candidate")
            ):
                report.skipped.append(FileResult(rel, "protected", reason))
            continue

        new_rel = _path_rewrite(rel)
        if new_rel != rel:
            plan.path_map[rel] = new_rel
            report.renamed.append((rel, new_rel))

        raw = None
        try:
            raw = absolute.read_bytes()
        except OSError:
            report.missing.append(rel)
            continue
        if _is_binary_bytes(raw):
            report.binary += 1
            continue
        bom = raw.startswith(b"\xef\xbb\xbf")
        payload = raw[3:] if bom else raw
        try:
            text = payload.decode("utf-8")
        except UnicodeDecodeError:
            report.binary += 1
            continue
        report.text += 1
        allow_identity = identity_file(rel)
        spans = _protect_spans(text, rel, allow_identity)
        risks = _scan_risks(text, spans)
        if risks:
            report.risks.append(
                "%s:%s: unrecognized schema-like ModelRouter literal" %
                (rel, ",".join(str(line) for line in risks))
            )
            continue
        rewritten = rewrite_text(text, rel)
        if rewritten == text:
            # Still useful to report exact protected values for manual review.
            if any(old in text for old in ("ModelRouter", "Model Router", "model-router",
                                           "modelrouter", "model_router", "MODEL_ROUTER",
                                           "mr-candidate", "local.modelrouter")):
                report.protected_spans.append(FileResult(rel, "protected-literal", ""))
            continue
        output = (b"\xef\xbb\xbf" if bom else b"") + rewritten.encode("utf-8")
        plan.writes[rel] = output
        report.rewritten.append(rel)

    report.conflicts = _check_path_conflicts(root, original_set, plan.path_map)
    return plan


def apply_plan(root: Path, plan: Plan) -> None:
    report = plan.report
    if report.conflicts or report.risks:
        return

    # Rename one tracked file at a time.  This leaves unrelated untracked files
    # in place and naturally works for mixed old/new layouts.
    moved_dirs: List[Path] = []
    for old, new in plan.path_map.items():
        source = root / old
        destination = root / new
        if not source.exists():
            continue
        destination.parent.mkdir(parents=True, exist_ok=True)
        try:
            if os.path.lexists(str(destination)) and not os.path.samefile(str(source), str(destination)):
                raise OSError("destination exists")
            os.rename(str(source), str(destination))
        except OSError as exc:
            raise RenameError(EXIT_WRITE, "could not rename %s -> %s: %s" % (old, new, exc))
        moved_dirs.append(source.parent)

    for old, data in plan.writes.items():
        destination = root / plan.path_map.get(old, old)
        try:
            mode = os.stat(str(destination)).st_mode
        except OSError:
            raise RenameError(EXIT_WRITE, "rewritten file disappeared: %s" % old)
        try:
            _atomic_write(destination, data, mode)
        except OSError as exc:
            raise RenameError(EXIT_WRITE, "could not rewrite %s: %s" % (old, exc))

    _prune_empty_dirs(root, moved_dirs)


def _print_report(report: Report, code: int) -> None:
    print("repo: %s" % report.repo)
    print("tracked: %d, text: %d, binary: %d, rewritten: %d, renamed: %d" %
          (report.tracked, report.text, report.binary, len(report.rewritten), len(report.renamed)))
    if report.ignored_dirs:
        print("ignored node_modules/.git-tracked paths: %d" % len(report.ignored_dirs))
    if report.symlinks:
        print("tracked symlinks (skipped): %d" % len(report.symlinks))
        for rel in report.symlinks:
            print("  symlink %s" % rel)
    if report.unsafe:
        print("tracked paths resolving outside the work tree (skipped): %d" % len(report.unsafe))
        for rel in report.unsafe:
            print("  unsafe %s" % rel)
    if report.missing:
        print("tracked but not a live regular file (skipped): %d" % len(report.missing))
        for rel in report.missing:
            print("  missing %s" % rel)
    if report.skipped:
        print("protected files (manual follow-up): %d" % len(report.skipped))
        for item in report.skipped:
            print("  protected %s: %s" % (item.path, item.reason))
    if report.protected_spans:
        print("files with protected literals (manual review): %d" % len(report.protected_spans))
        for item in report.protected_spans:
            print("  protected-literal %s" % item.path)
    if report.renamed:
        print("path renames: %d" % len(report.renamed))
        for old, new in report.renamed:
            print("  rename %s -> %s" % (old, new))
    if report.conflicts:
        print("path conflicts (nothing written): %d" % len(report.conflicts))
        for conflict in report.conflicts:
            print("  conflict %s" % conflict)
    if report.risks:
        print("unrecognized schema-like literals (fail closed, nothing written): %d" % len(report.risks))
        for risk in report.risks:
            print("  risk %s" % risk)
    print("exit: %d" % code)


def run(start: Optional[Path] = None) -> int:
    root = find_repo_root(start)
    plan = build_plan(root)
    if plan.report.conflicts:
        _print_report(plan.report, EXIT_CONFLICT)
        return EXIT_CONFLICT
    if plan.report.risks:
        _print_report(plan.report, EXIT_RISK)
        return EXIT_RISK
    apply_plan(root, plan)
    _print_report(plan.report, EXIT_OK)
    return EXIT_OK


def cli(argv: Optional[Sequence[str]] = None) -> int:
    args = list(sys.argv[1:] if argv is None else argv)
    if args:
        print("usage: python3 -m scripts.rename", file=sys.stderr)
        return EXIT_USAGE
    try:
        return run()
    except RenameError as exc:
        print(exc.message, file=sys.stderr)
        return exc.code


if __name__ == "__main__":
    raise SystemExit(cli())
