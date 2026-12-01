"""Task C RED/GREEN suite: sealed admission, links, races and cleanup.

All sources are synthetic files created under a private temporary root. No host
directory is scanned and no live material is involved.
"""
from __future__ import annotations

import os
import stat

import pytest

from haiv2 import cj2, seal
from haiv2.errors import HAIError


def make_root(tmp_path):
    root = tmp_path / "root"
    root.mkdir(mode=0o700)
    return str(root)


def write(root, name, data: bytes):
    path = os.path.join(root, name)
    with open(path, "wb") as handle:
        handle.write(data)
    return path


def dest_root(tmp_path):
    path = tmp_path / "dest"
    path.mkdir(mode=0o700)
    fd = seal.open_approved_root(str(path))
    return fd


def auth_root(path):
    """Synthetic authenticated root: capture expected metadata, then re-open.

    Production Main supplies the expected component metadata; this helper only
    derives it for a freshly created private test root.
    """
    expected = seal.capture_root_components(str(path))
    return seal.open_approved_root_checked(str(path), expected)


def identity_of(path):
    st = os.stat(path)
    return (st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, stat.S_IMODE(st.st_mode))



def test_open_approved_root_requires_absolute(tmp_path):
    with pytest.raises(HAIError):
        seal.open_approved_root("relative")


def test_read_source_exact_open_and_stable_digest(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", b'{"fixture":"a"}')
    write(root, "decoy-secret-marker.txt", b"DECOY_SECRET_MARKER")
    root_fd = seal.open_approved_root(root)
    try:
        audit: list[str] = []
        data, digest = seal.read_source(root_fd, "approved-a.json", audit=audit)
        assert data == b'{"fixture":"a"}'
        assert digest == __import__("hashlib").sha256(data).hexdigest()
        # The exact source opened is recorded; no scan/glob occurred.
        assert audit == ["approved-a.json"]
        assert os.path.exists(os.path.join(root, "decoy-secret-marker.txt"))
    finally:
        os.close(root_fd)


def test_read_source_rejects_symlink(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", b'{"fixture":"a"}')
    os.symlink("approved-a.json", os.path.join(root, "link.json"))
    root_fd = seal.open_approved_root(root)
    try:
        with pytest.raises(HAIError) as ei:
            seal.read_source(root_fd, "link.json")
        assert ei.value.code == "E_LINK"
    finally:
        os.close(root_fd)


def test_read_source_rejects_hardlink(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", b'{"fixture":"a"}')
    os.link(os.path.join(root, "approved-a.json"), os.path.join(root, "hard.json"))
    root_fd = seal.open_approved_root(root)
    try:
        with pytest.raises(HAIError) as ei:
            seal.read_source(root_fd, "hard.json")
        assert ei.value.code == "E_LINK"
    finally:
        os.close(root_fd)


def test_read_source_rejects_traversal_and_absolute(tmp_path):
    root = make_root(tmp_path)
    root_fd = seal.open_approved_root(root)
    try:
        for name in ("../x", "a/b", "..", ".", "", "/etc/passwd"):
            with pytest.raises(HAIError):
                seal.read_source(root_fd, name)
    finally:
        os.close(root_fd)


def test_seal_members_writes_new_independent_inodes(tmp_path):
    root = make_root(tmp_path)
    src_a = write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    src_b = write(root, "approved-b.json", cj2.dumps({"fixture": "b"}))
    root_fd = seal.open_approved_root(root)
    dest_fd = dest_root(tmp_path)
    try:
        records = seal.seal_members(
            root_fd,
            [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
            dest_fd,
        )
        assert len(records) == 2
        src_inos = {os.stat(src_a).st_ino, os.stat(src_b).st_ino}
        expected = {
            "approved-a.json": cj2.dumps({"fixture": "a"}),
            "approved-b.json": cj2.dumps({"fixture": "b"}),
        }
        for record in records:
            dst = os.stat(record["dest_name"], dir_fd=dest_fd)
            assert stat.S_ISREG(dst.st_mode)
            assert stat.S_IMODE(dst.st_mode) == 0o600
            assert dst.st_nlink == 1
            assert dst.st_ino not in src_inos
            fd = os.open(record["dest_name"], os.O_RDONLY, dir_fd=dest_fd)
            try:
                assert os.read(fd, 4096) == expected[record["logical_name"]]
            finally:
                os.close(fd)
    finally:
        os.close(dest_fd)
        os.close(root_fd)


def test_seal_members_rejects_invalid_schema_and_cleans_up(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "X"}))  # wrong fixture
    root_fd = seal.open_approved_root(root)
    dest_fd = dest_root(tmp_path)
    try:
        with pytest.raises(HAIError) as ei:
            seal.seal_members(
                root_fd,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                dest_fd,
            )
        assert ei.value.code == "E_SCHEMA"
        assert os.listdir(os.path.join(tmp_path, "dest")) == []
    finally:
        os.close(dest_fd)
        os.close(root_fd)


def test_seal_refuses_overwrite_when_name_collides(tmp_path, monkeypatch):
    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    root_fd = seal.open_approved_root(root)
    dest_fd = dest_root(tmp_path)
    monkeypatch.setattr(seal.secrets, "token_hex", lambda n: "00" * n)
    try:
        seal.seal_members(root_fd, [("approved-a.json", "SYNTHETIC_A_V2")], dest_fd)
        # The same random destination name now exists, so O_EXCL must refuse.
        with pytest.raises(HAIError) as ei:
            seal.seal_members(root_fd, [("approved-a.json", "SYNTHETIC_A_V2")], dest_fd)
        assert ei.value.code == "E_LINK"
    finally:
        os.close(dest_fd)
        os.close(root_fd)


def test_write_manifest_last_refuses_overwrite(tmp_path, monkeypatch):
    dest_fd = dest_root(tmp_path)
    monkeypatch.setattr(seal.secrets, "token_hex", lambda n: "11" * n)
    try:
        seal.write_manifest_last(dest_fd, b"manifest")
        with pytest.raises(HAIError):
            seal.write_manifest_last(dest_fd, b"manifest")
    finally:
        os.close(dest_fd)


def test_credential_pattern_scan():
    for bad in (
        b'{"k":"sk-abcdefghijklmnopqrstuvwx"}',
        b"-----BEGIN OPENSSH PRIVATE KEY-----",
        b'api_key = "abcdefghijklmnopqrst"',
        b"DECOY_SECRET_MARKER",
    ):
        with pytest.raises(HAIError) as ei:
            seal.scan_credential_patterns(bad)
        assert ei.value.code == "E_CREDENTIAL_PATTERN"
    seal.scan_credential_patterns(b'{"fixture":"a"}')


def test_create_private_root_mode_and_random_name(tmp_path):
    parent_fd = seal.open_approved_root(str(tmp_path))
    try:
        name, fd = seal.create_private_root(parent_fd)
        try:
            st = os.fstat(fd)
            assert stat.S_IMODE(st.st_mode) == 0o700
            assert name.startswith("root-")
        finally:
            os.close(fd)
    finally:
        os.close(parent_fd)


def test_run_seal_produces_bound_durable_wire(tmp_path):
    from haiv2 import wire

    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "b"}))
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(os.path.join(root, "approved-a.json")),
        "approved-b.json": identity_of(os.path.join(root, "approved-b.json")),
    }
    try:
        result = seal.run_seal(
            parent,
            src,
            [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
            {
                "audit_id": "AUDIT-" + "22" * 16,
                "created_at_utc": "2026-10-03T00:00:00Z",
                "candidate": "dd" * 20,
                "package_sha256": "cc" * 32,
                "authorization_ref": "SYNTHETIC_AUTH_V2",
                "profile": "SYNTHETIC",
            },
            source_identities=identities,
        )
        envelope = wire.parse_wire(result["wire"])
        members = wire.decoded_members(envelope)
        assert set(members) == {"approved-a.json", "approved-b.json"}
        assert members["approved-a.json"] == cj2.dumps({"fixture": "a"})
        wire.validate_bindings(result["manifest"], members)
        # The durable wire is an independent inode under the new private root.
        dest_fd = os.open(result["dest_name"], os.O_RDONLY | os.O_DIRECTORY, dir_fd=parent.fd)
        try:
            wire_fd = os.open(result["wire_name"], os.O_RDONLY, dir_fd=dest_fd)
            try:
                assert os.read(wire_fd, len(result["wire"])) == result["wire"]
            finally:
                os.close(wire_fd)
        finally:
            os.close(dest_fd)
    finally:
        parent.close()
        src.close()


def test_run_seal_failure_cleans_up_own_objects(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "X"}))  # wrong fixture
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(os.path.join(root, "approved-a.json")),
        "approved-b.json": identity_of(os.path.join(root, "approved-b.json")),
    }
    before = set(os.listdir(tmp_path))
    try:
        with pytest.raises(HAIError):
            seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                {
                    "audit_id": "AUDIT-" + "22" * 16,
                    "created_at_utc": "2026-10-03T00:00:00Z",
                    "candidate": "dd" * 20,
                    "package_sha256": "cc" * 32,
                    "authorization_ref": "SYNTHETIC_AUTH_V2",
                    "profile": "SYNTHETIC",
                },
                source_identities=identities,
            )
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_run_seal_prevalidation_prevents_any_destination_io(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "b"}))
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(os.path.join(root, "approved-a.json")),
        "approved-b.json": identity_of(os.path.join(root, "approved-b.json")),
    }
    before = set(os.listdir(tmp_path))
    try:
        with pytest.raises(HAIError):
            # Missing mandatory template keys: prevalidation fails before any
            # destination object is created.
            seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                {"audit_id": "AUDIT-" + "22" * 16},
                source_identities=identities,
            )
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_run_seal_error_after_copy_cleans_up_derived_objects(tmp_path):
    root = make_root(tmp_path)
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "X"}))  # invalid schema
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(os.path.join(root, "approved-a.json")),
        "approved-b.json": identity_of(os.path.join(root, "approved-b.json")),
    }
    before = set(os.listdir(tmp_path))
    try:
        with pytest.raises(HAIError):
            seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                {
                    "audit_id": "AUDIT-" + "22" * 16,
                    "created_at_utc": "2026-10-03T00:00:00Z",
                    "candidate": "dd" * 20,
                    "package_sha256": "cc" * 32,
                    "authorization_ref": "SYNTHETIC_AUTH_V2",
                    "profile": "SYNTHETIC",
                },
                source_identities=identities,
            )
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_open_approved_root_checked_captures_ancestor_identity(tmp_path):
    root = make_root(tmp_path)
    expected = seal.capture_root_components(root)
    held = seal.open_approved_root_checked(root, expected)
    try:
        assert held.authenticated is True
        names = [component["name"] for component in held.components]
        assert names[0] == "/"
        assert names[-1] == "root"
        for component in held.components:
            assert set(component) == {"name", "dev", "ino", "mode", "uid"}
    finally:
        held.close()


def test_open_approved_root_checked_requires_expected_metadata(tmp_path):
    root = make_root(tmp_path)
    with pytest.raises(HAIError):
        seal.open_approved_root_checked(root, None)
    # A substituted ancestor identity is refused.
    expected = list(seal.capture_root_components(root))
    expected[-1] = {**expected[-1], "ino": expected[-1]["ino"] + 1}
    with pytest.raises(HAIError) as ei:
        seal.open_approved_root_checked(root, expected)
    assert ei.value.code == "E_LINK"


def test_open_approved_root_rejects_symlinked_component(tmp_path):
    real = tmp_path / "real"
    real.mkdir(mode=0o700)
    link = tmp_path / "link"
    os.symlink(str(real), str(link))
    with pytest.raises(HAIError) as ei:
        seal.open_approved_root(str(link))
    assert ei.value.code == "E_LINK"


def _seal_inputs(root, tmp_path):
    write(root, "approved-a.json", cj2.dumps({"fixture": "a"}))
    write(root, "approved-b.json", cj2.dumps({"fixture": "b"}))
    src = auth_root(root)
    parent = auth_root(tmp_path)
    identities = {
        "approved-a.json": identity_of(os.path.join(root, "approved-a.json")),
        "approved-b.json": identity_of(os.path.join(root, "approved-b.json")),
    }
    template = {
        "audit_id": "AUDIT-" + "22" * 16,
        "created_at_utc": "2026-10-03T00:00:00Z",
        "candidate": "dd" * 20,
        "package_sha256": "cc" * 32,
        "authorization_ref": "SYNTHETIC_AUTH_V2",
        "profile": "SYNTHETIC",
    }
    return src, parent, identities, template


def test_run_seal_fsync_failure_cleans_up_created_objects(tmp_path, monkeypatch):
    root = make_root(tmp_path)
    src, parent, identities, template = _seal_inputs(root, tmp_path)
    before = set(os.listdir(tmp_path))

    def failing_fsync(fd):
        raise OSError("simulated fsync failure")

    monkeypatch.setattr(seal.os, "fsync", failing_fsync)
    try:
        with pytest.raises(HAIError):
            seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                template,
                source_identities=identities,
            )
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_run_seal_root_open_failure_leaves_no_directory(tmp_path, monkeypatch):
    root = make_root(tmp_path)
    src, parent, identities, template = _seal_inputs(root, tmp_path)
    before = set(os.listdir(tmp_path))
    real_open = os.open

    def failing_open(name, flags, mode=0o777, *, dir_fd=None):
        if isinstance(name, str) and name.startswith("root-"):
            raise OSError("simulated root open failure")
        return real_open(name, flags, mode, dir_fd=dir_fd)

    monkeypatch.setattr(seal.os, "open", failing_open)
    try:
        with pytest.raises(HAIError):
            seal.run_seal(
                parent,
                src,
                [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")],
                template,
                source_identities=identities,
            )
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()
