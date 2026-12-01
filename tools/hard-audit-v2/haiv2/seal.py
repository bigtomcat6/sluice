"""Task C: sealed admission of an exact approved source list.

Admission is deliberately narrow:

* an approved root path is opened component-by-component, descriptor-relative,
  with ``O_NOFOLLOW`` on every ancestor. Each ancestor's measured identity
  (device, inode, mode, owner) is captured and retained; a symlinked, foreign or
  group/other-writable ancestor is refused. A leaf ``0700`` directory alone is
  *not* treated as protection from a hostile ancestor.
* sources are named by exact basename only. There is no directory walk, glob,
  find/grep, pattern, traversal, alias or path fallback anywhere
* each source is opened descriptor-relative with ``O_NOFOLLOW``; pre-open
  metadata and post-open ``fstat`` identity (device, inode, size, mtime, owner,
  mode, nlink) must agree and the file must be a regular single-link file owned
  by the effective user
* **all** inputs (member set, roles, template fields) are prevalidated before
  any destination I/O; a bad template fails before a single object is created
* destination objects are new independent inodes created with ``O_EXCL`` (refuse
  overwrite), mode ``0600``, random 256-bit names under an internally generated
  ``0700`` root. Each created object's inode identity is registered the moment
  the descriptor is opened, and cleanup only ever unlinks objects whose identity
  still matches; otherwise it quarantines (``E_CLEANUP_CUSTODY``)
* sealed members and the derived manifest are fsynced before the durable wire is
  written last; the directory is fsynced

Sealed bytes are digest-bound, not a proof about the root directory.
"""
from __future__ import annotations

import hashlib
import os
import re
import secrets
import stat
import copy
from dataclasses import dataclass, field
from typing import Any, Iterable, Mapping

from . import cj2, schemas_v2, wire
from .errors import (
    E_BOUNDS,
    E_CLEANUP_CUSTODY,
    E_CREDENTIAL_PATTERN,
    E_DIGEST,
    E_HARNESS,
    E_LINK,
    E_SCHEMA,
    E_SOURCE_CHANGED,
    HAIError,
)

FILE_MODE = 0o600
DIR_MODE = 0o700
CHUNK = 65536
MAX_MEMBER_BYTES = 262144

_CREDENTIAL_PATTERNS = (
    re.compile(rb"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
    re.compile(rb"sk-[A-Za-z0-9]{20,}"),
    re.compile(rb"(?i)(api[_-]?key|secret|password|bearer|authorization)[\"'\s:=]{1,4}[A-Za-z0-9_\-]{16,}"),
    re.compile(rb"DECOY_SECRET_MARKER"),
)

_TEMPLATE_KEYS = ("audit_id", "created_at_utc", "candidate", "package_sha256", "authorization_ref", "profile")


def _valid_basename(name: str) -> None:
    if not isinstance(name, str) or not name:
        raise HAIError(E_HARNESS)
    if "/" in name or "\\" in name or "\x00" in name:
        raise HAIError(E_HARNESS)
    if name in (".", ".."):
        raise HAIError(E_HARNESS)


@dataclass
class HeldRoot:
    """A descriptor-relative opened root plus its captured ancestor identity.

    ``authenticated`` is True only when the root was opened with Main-supplied
    expected component metadata. Merely capturing the current metadata is not
    authentication, so an unauthenticated ``HeldRoot`` is refused by ``run_seal``.

    The descriptor is bound to the captured identity for its whole lifetime:
    ``verify_live`` re-fstats the *actual* descriptor and compares it with the
    approved identity, so a closed descriptor or a descriptor number reused by a
    foreign file is refused. An unprovable Python same-process malicious actor is
    explicitly not claimed; this is custody of the supplied handles only.
    """

    fd: int
    components: tuple[dict[str, Any], ...]
    authenticated: bool = False
    _closed: bool = field(default=False, repr=False)
    _identity: tuple[int, int, int, int] | None = field(default=None, repr=False)

    def __post_init__(self) -> None:
        if self.components:
            last = self.components[-1]
            self._identity = (last["dev"], last["ino"], last["mode"], last["uid"])

    def verify_live(self) -> bool:
        """Re-fstat the held descriptor and prove it is still the approved root."""
        if self._closed or not isinstance(self.fd, int) or self.fd < 0:
            raise HAIError(E_LINK)
        try:
            st = os.fstat(self.fd)
        except OSError:
            raise HAIError(E_LINK) from None
        if not stat.S_ISDIR(st.st_mode):
            raise HAIError(E_LINK)
        actual = (st.st_dev, st.st_ino, stat.S_IMODE(st.st_mode), st.st_uid)
        if self._identity is None or actual != self._identity:
            raise HAIError(E_LINK)
        return True

    def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        fd = self.fd
        self.fd = -1
        if isinstance(fd, int) and fd >= 0:
            os.close(fd)


def _component_identity(name: str, st: os.stat_result) -> dict[str, Any]:
    return {
        "name": name,
        "dev": st.st_dev,
        "ino": st.st_ino,
        "mode": stat.S_IMODE(st.st_mode),
        "uid": st.st_uid,
    }


def _safe_ancestor(st: os.stat_result) -> bool:
    """Deny foreign-owned or group/other-writable ancestors (sticky excepted)."""
    if st.st_uid not in (0, os.geteuid()):
        return False
    mode = stat.S_IMODE(st.st_mode)
    if mode & 0o022 and not (mode & stat.S_ISVTX):
        return False
    return True


def _open_components(path: str) -> tuple[int, list[dict[str, Any]]]:
    """Open an absolute directory component-by-component (no expected check)."""
    if not isinstance(path, str) or not os.path.isabs(path):
        raise HAIError(E_HARNESS)
    parts = [part for part in path.split("/") if part not in ("", ".")]
    if any(part == ".." for part in parts):
        raise HAIError(E_HARNESS)
    try:
        fd = os.open("/", os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
    except OSError as exc:
        raise HAIError(E_LINK) from exc
    components: list[dict[str, Any]] = [_component_identity("/", os.fstat(fd))]
    try:
        for part in parts:
            next_fd = os.open(
                part,
                os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC,
                dir_fd=fd,
            )
            os.close(fd)
            fd = next_fd
            st = os.fstat(fd)
            if not stat.S_ISDIR(st.st_mode) or not _safe_ancestor(st):
                raise HAIError(E_LINK)
            components.append(_component_identity(part, st))
        if not _safe_ancestor(os.fstat(fd)):
            raise HAIError(E_LINK)
        return fd, components
    except OSError as exc:
        os.close(fd)
        raise HAIError(E_LINK) from exc
    except HAIError:
        os.close(fd)
        raise


def capture_root_components(path: str) -> tuple[dict[str, Any], ...]:
    """Capture current ancestor metadata (a *probe*, not authentication).

    Production callers pass Main-supplied expected components; this helper exists
    only to derive the expected tuple for a synthetic test root.
    """
    fd, components = _open_components(path)
    os.close(fd)
    return tuple(components)


def open_approved_root_checked(path: str, expected: Iterable[dict[str, Any]]) -> HeldRoot:
    """Open an absolute directory, authenticating every ancestor.

    ``expected`` is mandatory Main-supplied component metadata; every component
    name and identity must match exactly, so a substituted ancestor is refused.
    """
    if expected is None:
        raise HAIError(E_HARNESS)
    expected_list = list(expected)
    fd, components = _open_components(path)
    try:
        if [component["name"] for component in expected_list] != [component["name"] for component in components]:
            raise HAIError(E_LINK)
        for component, exp in zip(components, expected_list):
            for key in ("dev", "ino", "mode", "uid"):
                if component[key] != exp[key]:
                    raise HAIError(E_LINK)
        return HeldRoot(fd=fd, components=tuple(components), authenticated=True)
    except HAIError:
        os.close(fd)
        raise


def open_approved_root(path: str) -> int:
    """Open an absolute directory and return its held descriptor (unauthenticated)."""
    fd, _ = _open_components(path)
    return fd


def create_private_root(parent_fd: int) -> tuple[str, int]:
    """Create a new ``0700`` root with an internally generated random name.

    If the directory is created but cannot be opened/validated, it is removed by
    name so a partially created root never survives a failure.
    """
    name = "root-" + secrets.token_hex(32)
    os.mkdir(name, DIR_MODE, dir_fd=parent_fd)
    try:
        fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=parent_fd)
    except OSError:
        try:
            os.rmdir(name, dir_fd=parent_fd)
        except OSError:
            pass
        raise
    st = os.fstat(fd)
    if stat.S_IMODE(st.st_mode) != DIR_MODE or st.st_uid != os.geteuid() or st.st_nlink < 1:
        os.close(fd)
        try:
            os.rmdir(name, dir_fd=parent_fd)
        except OSError:
            pass
        raise HAIError(E_LINK)
    return name, fd


def scan_credential_patterns(data: bytes) -> None:
    for pattern in _CREDENTIAL_PATTERNS:
        if pattern.search(data):
            raise HAIError(E_CREDENTIAL_PATTERN)


def _check_regular_single(st: os.stat_result) -> None:
    if not stat.S_ISREG(st.st_mode):
        raise HAIError(E_LINK)
    if st.st_nlink != 1:
        raise HAIError(E_LINK)
    if st.st_uid != os.geteuid():
        raise HAIError(E_LINK)
    if stat.S_IMODE(st.st_mode) & 0o022:
        raise HAIError(E_LINK)


def _identity(st: os.stat_result) -> tuple[int, int, int, int, int]:
    return (st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, stat.S_IMODE(st.st_mode))


def _read_fd(fd: int, *, max_bytes: int) -> tuple[bytes, str]:
    digest = hashlib.sha256()
    buffer = bytearray()
    while True:
        chunk = os.read(fd, CHUNK)
        if not chunk:
            break
        buffer.extend(chunk)
        if len(buffer) > max_bytes:
            raise HAIError(E_BOUNDS)
        digest.update(chunk)
    return bytes(buffer), digest.hexdigest()


def read_source(
    root_fd: int,
    name: str,
    *,
    audit: list[str] | None = None,
    max_bytes: int = MAX_MEMBER_BYTES,
    expected_identity: tuple[int, int, int, int, int] | None = None,
) -> tuple[bytes, str]:
    """Read one exact source, proving it is stable and single-linked.

    When ``expected_identity`` (Main-approved dev/ino/size/mtime_ns/mode) is
    supplied it must match the pre-open metadata exactly, so a substituted or
    swapped source is refused before any content is read.
    """
    _valid_basename(name)
    try:
        pre_open = os.stat(name, dir_fd=root_fd, follow_symlinks=False)
    except OSError as exc:
        raise HAIError(E_LINK) from exc
    _check_regular_single(pre_open)
    if expected_identity is not None and _identity(pre_open) != tuple(expected_identity):
        raise HAIError(E_SOURCE_CHANGED)
    try:
        fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=root_fd)
    except OSError as exc:
        raise HAIError(E_LINK) from exc
    try:
        pre = os.fstat(fd)
        _check_regular_single(pre)
        if _identity(pre) != _identity(pre_open):
            raise HAIError(E_SOURCE_CHANGED)
        if expected_identity is not None and _identity(pre) != tuple(expected_identity):
            raise HAIError(E_SOURCE_CHANGED)
        if audit is not None:
            audit.append(name)
        _, first_digest = _read_fd(fd, max_bytes=max_bytes)
        os.lseek(fd, 0, os.SEEK_SET)
        data, second_digest = _read_fd(fd, max_bytes=max_bytes)
        post = os.fstat(fd)
        _check_regular_single(post)
        if first_digest != second_digest or _identity(pre) != _identity(post):
            raise HAIError(E_SOURCE_CHANGED)
        return data, second_digest
    finally:
        os.close(fd)


def _write_all(fd: int, data: bytes) -> None:
    view = memoryview(data)
    while view:
        written = os.write(fd, view)
        view = view[written:]


def _unlink_created(root_fd: int, created: Iterable[tuple[str, tuple[int, int]]]) -> None:
    for name, identity in created:
        try:
            st = os.stat(name, dir_fd=root_fd, follow_symlinks=False)
            if (st.st_dev, st.st_ino) != identity:
                raise HAIError(E_CLEANUP_CUSTODY)
            os.unlink(name, dir_fd=root_fd)
        except OSError:
            raise HAIError(E_CLEANUP_CUSTODY) from None


def validate_member(name: str, data: bytes, schema_id: str) -> None:
    """Decode closed CJ2, enforce the closed schema, then scan for credentials."""
    try:
        document = cj2.loads(data)
    except HAIError as exc:
        if exc.code == E_BOUNDS:
            raise
        raise HAIError(E_SCHEMA) from None
    schemas_v2.validate(schema_id, document)
    scan_credential_patterns(data)


def _open_new_object(root_fd: int, prefix: str) -> tuple[str, int, tuple[int, int]]:
    name = prefix + "-" + secrets.token_hex(32)
    try:
        fd = os.open(
            name,
            os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC,
            FILE_MODE,
            dir_fd=root_fd,
        )
    except FileExistsError as exc:
        raise HAIError(E_LINK) from exc
    st = os.fstat(fd)
    # Register the exact created inode the moment the descriptor exists.
    return name, fd, (st.st_dev, st.st_ino)


def seal_members(
    root_fd: int,
    sources: Iterable[tuple[str, str]],
    dest_root_fd: int,
    *,
    audit: list[str] | None = None,
    source_identities: Mapping[str, tuple[int, int, int, int, int]] | None = None,
) -> list[dict[str, Any]]:
    """Seal ``(name, schema_id)`` sources into new independent inodes."""
    created: list[tuple[str, tuple[int, int]]] = []
    records: list[dict[str, Any]] = []
    try:
        for name, schema_id in sources:
            expected = None if source_identities is None else source_identities.get(name)
            if source_identities is not None and expected is None:
                raise HAIError(E_SOURCE_CHANGED)
            data, digest = read_source(root_fd, name, audit=audit, expected_identity=expected)
            validate_member(name, data, schema_id)
            dest_name, dfd, identity = _open_new_object(dest_root_fd, "m")
            created.append((dest_name, identity))
            try:
                _write_all(dfd, data)
                os.fsync(dfd)
                dst = os.fstat(dfd)
                if not stat.S_ISREG(dst.st_mode) or dst.st_nlink != 1 or stat.S_IMODE(dst.st_mode) != FILE_MODE:
                    raise HAIError(E_LINK)
            finally:
                os.close(dfd)
            records.append(
                {
                    "logical_name": name,
                    "dest_name": dest_name,
                    "dest_identity": identity,
                    "sha256": digest,
                    "byte_size": len(data),
                    "schema_id": schema_id,
                }
            )
        os.fsync(dest_root_fd)
        return records
    except HAIError:
        if created:
            try:
                _unlink_created(dest_root_fd, created)
            except HAIError:
                raise HAIError(E_CLEANUP_CUSTODY) from None
        raise
    except OSError as exc:
        if created:
            _unlink_created(dest_root_fd, created)
        raise HAIError(E_HARNESS) from exc


def _write_new_object(
    dest_root_fd: int,
    prefix: str,
    data: bytes,
    written: list[tuple[str, tuple[int, int]]] | None = None,
) -> tuple[str, tuple[int, int]]:
    """Open, *register*, then write an object so a failure is always tracked."""
    dest_name, fd, identity = _open_new_object(dest_root_fd, prefix)
    if written is not None:
        written.append((dest_name, identity))
    try:
        _write_all(fd, data)
        os.fsync(fd)
    except BaseException:
        # The caller owns cleanup; but if no tracking list was supplied this
        # helper must not leave its own new inode behind.
        if written is None:
            try:
                _unlink_created(dest_root_fd, [(dest_name, identity)])
            except HAIError:
                pass
        raise
    finally:
        os.close(fd)
    return dest_name, identity


def write_manifest_last(dest_root_fd: int, manifest_bytes: bytes) -> str:
    """Write the manifest as a sealed object and fsync the directory."""
    written: list[tuple[str, tuple[int, int]]] = []
    try:
        name, _ = _write_new_object(dest_root_fd, "manifest", manifest_bytes, written)
    except BaseException:
        if written:
            _unlink_created(dest_root_fd, written)
        raise
    os.fsync(dest_root_fd)
    return name


def write_wire_last(dest_root_fd: int, wire_bytes: bytes) -> str:
    """Write the durable wire as the final sealed object and fsync the directory."""
    written: list[tuple[str, tuple[int, int]]] = []
    try:
        name, _ = _write_new_object(dest_root_fd, "wire", wire_bytes, written)
    except BaseException:
        if written:
            _unlink_created(dest_root_fd, written)
        raise
    os.fsync(dest_root_fd)
    return name


def _read_object(dest_root_fd: int, name: str, *, max_bytes: int = MAX_MEMBER_BYTES) -> bytes:
    _valid_basename(name)
    fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=dest_root_fd)
    try:
        data, _ = _read_fd(fd, max_bytes=max_bytes)
        return data
    finally:
        os.close(fd)


def _manifest_entry(record: Mapping[str, Any], data: bytes, template: Mapping[str, Any]) -> dict[str, Any]:
    name = record["logical_name"]
    schema_id, purpose = schemas_v2.ROLE_TABLE[name]
    if schema_id != record["schema_id"]:
        raise HAIError(E_SCHEMA)
    return {
        "logical_name": name,
        "relative_path": name,
        "sha256": hashlib.sha256(data).hexdigest(),
        "byte_size": len(data),
        "media_type": "application/json",
        "schema_id": schema_id,
        "purpose": purpose,
        "sensitivity": "sanitized",
        "source_record_sha256": record.get("source_record_sha256", hashlib.sha256(data).hexdigest()),
        "candidate": template["candidate"],
        "package_sha256": template["package_sha256"],
        "authorization_ref": template["authorization_ref"],
    }


def _prevalidate_inputs(sources: list[tuple[str, str]], template: Mapping[str, Any]) -> dict[str, Any]:
    """Fully validate and freeze every input before any destination I/O happens."""
    if not isinstance(template, Mapping):
        raise HAIError(E_HARNESS)
    # Deep, immutable copy: later mutation of the caller's mapping cannot change
    # what is sealed, and every field is checked against its exact wire validator
    # before a single destination object exists.
    frozen = copy.deepcopy(dict(template))
    try:
        schemas_v2.validate_manifest_template(frozen)
    except HAIError:
        raise
    profile = frozen["profile"]
    if profile not in schemas_v2.PROFILE_MEMBERS:
        raise HAIError(E_SCHEMA)
    names = [name for name, _ in sources]
    if len(set(names)) != len(names) or set(names) != set(schemas_v2.PROFILE_MEMBERS[profile]):
        raise HAIError(E_SCHEMA)
    for name, schema_id in sources:
        entry = schemas_v2.ROLE_TABLE.get(name)
        if entry is None or entry[0] != schema_id:
            raise HAIError(E_SCHEMA)
    return frozen



def run_seal(
    parent: HeldRoot,
    source_root: HeldRoot,
    sources: Iterable[tuple[str, str]],
    manifest_template: Mapping[str, Any],
    *,
    audit: list[str] | None = None,
    source_identities: Mapping[str, tuple[int, int, int, int, int]] | None = None,
    source_records: Mapping[str, str] | None = None,
) -> dict[str, Any]:
    """Full durable seal: prevalidate -> admit/schema/copy -> manifest -> wire.

    Both roots must be **authenticated** Main-held ``HeldRoot`` descriptors (opened
    with expected ancestor metadata); raw integer descriptors are refused. Every
    source requires an approved expected identity before content is read.
    """
    if not isinstance(parent, HeldRoot) or not isinstance(source_root, HeldRoot):
        raise HAIError(E_LINK)
    if not parent.authenticated or not source_root.authenticated:
        raise HAIError(E_LINK)
    # Re-fstat the actual descriptors and compare to the approved identities
    # before any use; a closed or foreign descriptor number is refused.
    parent.verify_live()
    source_root.verify_live()
    source_list = list(sources)
    names = [name for name, _ in source_list]
    if source_identities is None or set(source_identities) != set(names):
        raise HAIError(E_SOURCE_CHANGED)
    # Prevalidate and freeze ALL inputs before creating any destination object.
    template = _prevalidate_inputs(source_list, manifest_template)
    parent_fd = parent.fd
    source_root_fd = source_root.fd

    dest_name: str | None = None
    dest_fd: int | None = None
    dest_identity: tuple[int, int] | None = None
    written: list[tuple[str, tuple[int, int]]] = []
    try:
        dest_name, dest_fd = create_private_root(parent_fd)
        dest_stat = os.fstat(dest_fd)
        dest_identity = (dest_stat.st_dev, dest_stat.st_ino)

        records = seal_members(
            source_root_fd,
            source_list,
            dest_fd,
            audit=audit,
            source_identities=source_identities,
        )
        written.extend((record["dest_name"], record["dest_identity"]) for record in records)

        members: list[tuple[str, bytes]] = []
        files: list[dict[str, Any]] = []
        for record in records:
            data = _read_object(dest_fd, record["dest_name"])
            if len(data) != record["byte_size"] or hashlib.sha256(data).hexdigest() != record["sha256"]:
                raise HAIError(E_SOURCE_CHANGED)
            entry = _manifest_entry(
                {**record, "source_record_sha256": (source_records or {}).get(record["logical_name"], record["sha256"])},
                data,
                template,
            )
            files.append(entry)
            members.append((record["logical_name"], data))

        manifest = {
            "manifest_version": 2,
            "audit_id": template["audit_id"],
            "created_at_utc": template["created_at_utc"],
            "candidate": template["candidate"],
            "package_sha256": template["package_sha256"],
            "authorization_ref": template["authorization_ref"],
            "profile": template["profile"],
            "schema_id": "HAI_MANIFEST_V2",
            "closure_scheme": "EXTERNAL_CJ_BASE64_V2",
            "files": files,
            "total_files": len(files),
            "total_bytes": sum(entry["byte_size"] for entry in files),
        }
        schemas_v2.validate("HAI_MANIFEST_V2", manifest)
        envelope = wire.build_envelope(manifest, members)
        wire.validate_bindings(manifest, dict(members))
        wire_bytes = wire.canonical_wire(envelope)

        # Each created inode is registered exactly once (inside
        # _write_new_object) so a write/fsync failure is always tracked, without
        # a duplicate registration that would break identity-matched cleanup.
        manifest_name, manifest_identity = _write_new_object(
            dest_fd, "manifest", cj2.dumps(manifest, max_string_bytes=wire.BODY_MAX), written
        )
        wire_name, wire_identity = _write_new_object(dest_fd, "wire", wire_bytes, written)
        # Durability: member/manifest/wire fsynced, directory fsynced, and the
        # parent directory fsynced so the new root entry itself is durable. Both
        # held roots are re-proved live immediately before their final use.
        os.fsync(dest_fd)
        parent.verify_live()
        source_root.verify_live()
        os.fsync(parent_fd)
        os.close(dest_fd)
        dest_fd = None
        return {
            "dest_name": dest_name,
            "records": records,
            "manifest": manifest,
            "wire_name": wire_name,
            "wire": wire_bytes,
            "wire_sha256": hashlib.sha256(wire_bytes).hexdigest(),
        }
    except HAIError:
        _cleanup_failed_operation(parent_fd, dest_name, dest_identity, dest_fd, written)
        raise
    except Exception as exc:
        # Includes KeyError/TypeError from unexpected template shape: no orphan
        # objects may survive any failure path.
        try:
            _cleanup_failed_operation(parent_fd, dest_name, dest_identity, dest_fd, written)
        except HAIError:
            raise HAIError(E_CLEANUP_CUSTODY) from None
        raise HAIError(E_HARNESS) from exc


def _cleanup_failed_operation(
    parent_fd: int,
    dest_name: str | None,
    dest_identity: tuple[int, int] | None,
    dest_fd: int | None,
    written: list[tuple[str, tuple[int, int]]],
) -> None:
    """Remove only objects this operation created; otherwise quarantine."""
    try:
        if dest_fd is not None:
            if written:
                _unlink_created(dest_fd, written)
            os.close(dest_fd)
            dest_fd = None
        if dest_name is None or dest_identity is None:
            return
        st = os.stat(dest_name, dir_fd=parent_fd, follow_symlinks=False)
        if (st.st_dev, st.st_ino) != dest_identity:
            raise HAIError(E_CLEANUP_CUSTODY)
        os.rmdir(dest_name, dir_fd=parent_fd)
    except OSError:
        raise HAIError(E_CLEANUP_CUSTODY) from None
    finally:
        if dest_fd is not None:
            os.close(dest_fd)
