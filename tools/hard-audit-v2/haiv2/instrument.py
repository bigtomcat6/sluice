"""Task G: tested-phase operation interposition.

During the seal -> verify -> packet -> report phase the tooling must perform
exactly the approved operations: open the approved source names under an
approved root descriptor, create/read the objects it creates under a held
destination descriptor, and nothing else. This module installs *actual* hooks
over ``os.open``/``os.read``, ``builtins.open``/``io.open`` and file-object
reads, and makes directory scans, globs and network sockets fatal.

Authorisation is exact and structural: an open/read is only approved when it is
an approved source basename under a *tracked* descriptor, or a created object
name (``root-``/``m-``/``manifest-``/``wire-`` + 64 hex) under a creation root
whose inode identity was itself registered through a hooked creation. Absolute
paths, traversal, prefix look-alikes, foreign roots and pre-opened/reused
descriptor numbers are refused **before** any content is read. The returned file
objects are guarded too, so ``.read()`` on a swapped descriptor is refused.

Honesty boundary (``INSTRUMENTATION_SCOPE``): this is instrumentation over the
controlled tooling flow. It is **not** an OS sandbox and cannot prove that all
arbitrary pre-existing Python IO in the same process is covered; no Python
same-process malicious-actor guarantee is claimed. Fixtures and runtime imports
happen outside the phase; no host directory is scanned.
"""
from __future__ import annotations

import builtins
import io
import os
import re
import stat
from dataclasses import dataclass, field
from typing import Any, NoReturn

from .errors import E_HARNESS, HAIError

INSTRUMENTATION_SCOPE = "CONTROLLED_FLOW_ONLY_NOT_OS_SANDBOX"

# Exact created-object name shape: <kind>-<64 lowercase hex>.
_CREATED_NAME = re.compile(r"^(?:root|m|manifest|wire)-[0-9a-f]{64}$")


class _GuardedFile:
    """A read-guarded wrapper around a descriptor-backed file object."""

    def __init__(self, handle: Any, guard: "PhaseGuard") -> None:
        self._handle = handle
        self._guard = guard

    def read(self, *args: Any, **kwargs: Any) -> Any:
        self._guard._validate_read(self._handle.fileno())
        return self._handle.read(*args, **kwargs)

    def readline(self, *args: Any, **kwargs: Any) -> Any:
        self._guard._validate_read(self._handle.fileno())
        return self._handle.readline(*args, **kwargs)

    def readlines(self, *args: Any, **kwargs: Any) -> Any:
        self._guard._validate_read(self._handle.fileno())
        return self._handle.readlines(*args, **kwargs)

    def readinto(self, *args: Any, **kwargs: Any) -> Any:
        self._guard._validate_read(self._handle.fileno())
        return self._handle.readinto(*args, **kwargs)

    def fileno(self) -> int:
        return self._handle.fileno()

    def close(self) -> Any:
        return self._handle.close()

    def __enter__(self) -> "_GuardedFile":
        return self

    def __exit__(self, *exc: Any) -> Any:
        return self._handle.__exit__(*exc)

    def __getattr__(self, name: str) -> Any:
        return getattr(self._handle, name)


@dataclass
class PhaseGuard:
    """Interpose open/read/scan/network for the tested phase."""

    allowed_names: frozenset[str]
    allowed_fds: set[int] = field(default_factory=set)
    # Exact approved *source* roots: an allowed source basename is only readable
    # under one of these root identities, never under any tracked descriptor.
    source_roots: set[int] = field(default_factory=set)
    opened: list[str] = field(default_factory=list)
    mkdirs: list[str] = field(default_factory=list)
    read_fds: list[int] = field(default_factory=list)
    rejected: list[str] = field(default_factory=list)
    _fd_identities: dict[int, tuple[int, int, int]] = field(default_factory=dict, repr=False)
    _source_root_identities: set[tuple[int, int, int]] = field(default_factory=set, repr=False)
    _creation_roots: set[int] = field(default_factory=set, repr=False)
    _created_identities: set[tuple[int, int, int]] = field(default_factory=set, repr=False)
    # Roots actually created by the hooked ``os.mkdir`` in this phase, keyed by
    # the parent descriptor identity and the fresh name, mapped to the created
    # directory identity so a look-alike is never promoted.
    _created_root_identities: dict[
        tuple[tuple[int, int, int], str], tuple[int, int, int]
    ] = field(default_factory=dict, repr=False)

    # ------------------------------------------------------------- helpers ---
    @staticmethod
    def _identity(fd: int) -> tuple[int, int, int]:
        st = os.fstat(fd)
        return (st.st_dev, st.st_ino, stat.S_IMODE(st.st_mode))

    @staticmethod
    def _path_identity(name: str, dir_fd: int) -> tuple[int, int, int]:
        st = os.stat(name, dir_fd=dir_fd, follow_symlinks=False)
        return (st.st_dev, st.st_ino, stat.S_IMODE(st.st_mode))

    def _reject(self, operation: str, detail: Any) -> NoReturn:
        self.rejected.append(operation)
        raise HAIError(E_HARNESS)

    def _check_fd_live(self, fd: Any) -> int:
        if isinstance(fd, bool) or not isinstance(fd, int):
            self._reject("fd", fd)
        try:
            actual = self._identity(fd)
        except OSError:
            self._reject("fd", fd)
        if self._fd_identities.get(fd) != actual:
            self._reject("fd", fd)
        return fd

    def _safe_relative_name(self, name: Any) -> str:
        text = os.fspath(name)
        if isinstance(text, bytes):
            text = text.decode("utf-8", "replace")
        if not text or text in (".", "..") or "\x00" in text:
            self._reject("name", text)
        if os.path.isabs(text) or "/" in text or "\\" in text:
            self._reject("name", text)
        return text

    def _validate_read(self, fd: Any) -> int:
        self._check_fd_live(fd)
        self.read_fds.append(fd)
        return fd

    # -------------------------------------------------------------- hooks ----
    def allowed_os_mkdir(self, name: Any, mode: int = 0o777, *, dir_fd: int | None = None) -> None:
        """Approve only a fresh ``root-<64hex>`` directory creation under a
        tracked parent. The created inode identity is captured here, so a
        matching pre-existing name can never be promoted later.
        """
        text = self._safe_relative_name(name)
        if dir_fd is None:
            self._reject("os.mkdir", text)
        dir_fd = self._check_fd_live(dir_fd)
        if _CREATED_NAME.match(text) is None or not text.startswith("root-"):
            self._reject("os.mkdir", text)
        try:
            os.stat(text, dir_fd=dir_fd, follow_symlinks=False)
        except FileNotFoundError:
            pass
        else:
            self._reject("os.mkdir", text)
        self._real_os_mkdir(text, mode, dir_fd=dir_fd)
        key = (self._fd_identities[dir_fd], text)
        self._created_root_identities[key] = self._path_identity(text, dir_fd)
        self.mkdirs.append(text)

    def allowed_os_open(self, name: Any, flags: int, mode: int = 0o777, *, dir_fd: int | None = None) -> int:
        text = self._safe_relative_name(name)
        if dir_fd is None:
            # Only descriptor-relative opens are approved during the phase.
            self._reject("os.open", text)
        dir_fd = self._check_fd_live(dir_fd)
        creating = bool(flags & (os.O_CREAT | os.O_WRONLY | os.O_RDWR))
        created_name = _CREATED_NAME.match(text) is not None

        if text in self.allowed_names and not creating:
            # Exact source tuple: the approved basename is readable only under an
            # approved source-root identity, not under any tracked descriptor.
            if self._fd_identities.get(dir_fd) not in self._source_root_identities:
                self._reject("os.open", text)
            fd = self._real_os_open(name, flags, mode, dir_fd=dir_fd)
        elif created_name and text.startswith("root-"):
            expected = self._created_root_identities.get((self._fd_identities[dir_fd], text))
            if expected is None:
                self._reject("os.open", text)
            fd = self._real_os_open(name, flags, mode, dir_fd=dir_fd)
            if self._identity(fd) != expected:
                os.close(fd)
                self._reject("os.open", text)
            self._creation_roots.add(fd)
        elif created_name and dir_fd in self._creation_roots:
            if creating:
                # A new object must be created exclusively; an existing file
                # re-opened RDWR is never a new inode and never a source read.
                if not (flags & os.O_CREAT) or not (flags & os.O_EXCL):
                    self._reject("os.open", text)
                fd = self._real_os_open(name, flags, mode, dir_fd=dir_fd)
                identity = self._identity(fd)
                if identity in self._created_identities:
                    os.close(fd)
                    self._reject("os.open", text)
                self._created_identities.add(identity)
            else:
                fd = self._real_os_open(name, flags, mode, dir_fd=dir_fd)
                if self._identity(fd) not in self._created_identities:
                    os.close(fd)
                    self._reject("os.open", text)
        else:
            self._reject("os.open", text)

        self.allowed_fds.add(fd)
        self._fd_identities[fd] = self._identity(fd)
        self.opened.append(text)
        return fd

    def allowed_os_read(self, fd: int, size: int) -> bytes:
        self._validate_read(fd)
        return self._real_os_read(fd, size)

    def allowed_open(self, file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if isinstance(file, int) and not isinstance(file, bool):
            self._check_fd_live(file)
            handle = self._real_builtin_open(file, mode, *args, **kwargs)
            self._fd_identities[file] = self._identity(file)
            return _GuardedFile(handle, self)
        # No path-based builtins.open is approved during the tested phase.
        self._reject("builtins.open", file)

    def attempt_decoy_read(self, path: str) -> None:
        """Attempt an unapproved open/read; must be rejected before content read.

        Returns nothing on success, so a caller can assert rejection by catching
        ``HAIError``. No decoy bytes are ever hashed.
        """
        fd = os.open(path, os.O_RDONLY)
        try:
            os.read(fd, 1)
        finally:
            os.close(fd)

    def attempt_decoy_fileobject_read(self, path: str) -> None:
        with open(path, "rb") as handle:
            handle.read()

    # --------------------------------------------------------- lifecycle ----
    def __enter__(self) -> "PhaseGuard":
        import glob as _glob
        import importlib as _importlib

        _socket = _importlib.import_module("socket")

        self._real_os_open = os.open
        self._real_os_read = os.read
        self._real_os_mkdir = os.mkdir
        self._real_builtin_open = builtins.open

        # Capture the identity of every initially approved descriptor so a later
        # close/reuse of the same number is detected.
        for fd in self.allowed_fds:
            self._fd_identities[fd] = self._identity(fd)
        # The exact source roots are captured independently so an approved
        # basename is never readable under another tracked descriptor.
        for fd in self.source_roots:
            self._fd_identities[fd] = self._identity(fd)
        self._source_root_identities = {
            self._fd_identities[fd] for fd in self.source_roots
        }

        def forbidden(*args: Any, **kwargs: Any) -> Any:
            self._reject("scan/network", args[:1])
            raise AssertionError("unreachable")

        os.open = self.allowed_os_open  # type: ignore[assignment]
        os.read = self.allowed_os_read  # type: ignore[assignment]
        os.mkdir = self.allowed_os_mkdir  # type: ignore[assignment]
        builtins.open = self.allowed_open  # type: ignore[assignment]
        io.open = self.allowed_open  # type: ignore[assignment]
        self._saved = {
            "scandir": getattr(os, "scandir"),
            "listdir": getattr(os, "listdir"),
            "walk": getattr(os, "walk"),
            "glob": getattr(_glob, "glob"),
            "socket": getattr(_socket, "socket"),
        }
        setattr(os, "scandir", forbidden)
        setattr(os, "listdir", forbidden)
        setattr(os, "walk", forbidden)
        setattr(_glob, "glob", forbidden)
        setattr(_socket, "socket", forbidden)
        return self

    def __exit__(self, *exc: Any) -> None:
        import glob as _glob
        import importlib as _importlib

        _socket = _importlib.import_module("socket")

        os.open = self._real_os_open  # type: ignore[assignment]
        os.read = self._real_os_read  # type: ignore[assignment]
        os.mkdir = self._real_os_mkdir  # type: ignore[assignment]
        builtins.open = self._real_builtin_open  # type: ignore[assignment]
        io.open = self._real_builtin_open  # type: ignore[assignment]
        setattr(os, "scandir", self._saved["scandir"])
        setattr(os, "listdir", self._saved["listdir"])
        setattr(os, "walk", self._saved["walk"])
        setattr(_glob, "glob", self._saved["glob"])
        setattr(_socket, "socket", self._saved["socket"])
