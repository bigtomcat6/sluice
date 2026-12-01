"""Round-4 bounded residual fixes: RED evidence for the exact 7 review items.

Each test names the concrete source residual from
``private/review-final-residuals.md`` and is written first; the corresponding
minimum source change is what turns it green. All fixtures here are synthetic
typed external inputs, never real evidence. Operational PASS remains
unreachable; these tests exercise the semantic engine only.
"""
from __future__ import annotations

import copy
import hashlib
import os
import stat
import sys

import pytest

from _fixtures import H64, observed_runtime
from haiv2 import cj2, verifier, wire
from haiv2.errors import HAIError

PINS = dict(
    verifier_source_sha256=H64,
    script_sha256=H64,
    verifier_executable_sha256=H64,
    interpreter_sha256=H64,
    dependencies_manifest_sha256=H64,
    runtime_version="cpython-3.12.10",
    os_name="darwin",
    arch="arm64",
)


def expected_for(envelope, extras=None, **overrides):
    values = dict(
        PINS,
        manifest_sha256=wire.manifest_sha256(envelope["manifest"]),
        input_sha256=wire.root_sha256(envelope),
    )
    if extras:
        values.update(extras)
    values.update(overrides)
    return verifier.ExpectedRegistry(**values)


def sem(env_or_raw, expected):
    raw = env_or_raw if isinstance(env_or_raw, bytes) else wire.canonical_wire(env_or_raw)
    return verifier.verify_semantics(raw, expected)


def _go_expected(receipts, **extra):
    values = dict(
        PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        request_receipts=tuple(receipts),
        trusted_band="PEAK",
    )
    values.update(extra)
    return verifier.ExpectedRegistry(**values)


# ---------------------------------------------------------------- residual 1 --
# External request-receipt tuples must bind the signed Go RUN context, not only
# per-request facts, so a relabelled run cannot be anchored by an unchanged
# external tuple. Changing all submitted context is not an external anchor.
def test_external_receipt_binds_go_run_context():
    import _fixtures

    good = _fixtures.go()
    receipts = _fixtures.request_receipts(good)
    # Sanity: the unchanged document passes.
    verifier._check_go_complete(good, _go_expected(receipts), verifier.parse_utc_ns(good["boundary_utc"]))

    relabels = {
        "run_id": "99" * 16,
        "audit_id": "AUDIT-" + "98" * 16,
        "candidate": "97" * 20,
        "package_sha256": "96" * 32,
        "authorization_ref": "SYNTHETIC_AUTH_V2",
        "case_id": "RELABELLED_CASE",
        "recorded_at_utc": "2020-01-01T00:00:00Z",
    }
    for field, value in relabels.items():
        relabeled = copy.deepcopy(good)
        relabeled[field] = value
        with pytest.raises(HAIError) as ei:
            verifier._check_go_complete(
                relabeled, _go_expected(receipts), verifier.parse_utc_ns(relabeled["boundary_utc"])
            )
        assert ei.value.code == "E_PROVENANCE", field


def test_full_profile_relabelled_run_replay_is_not_an_external_anchor():
    from _fixtures import go_boundary_bundle

    original_env, _, original_extras = go_boundary_bundle()
    # A self-consistent relabelled submission: every submitted doc (go, ledger,
    # signatures) is re-signed for the new RUN, but the externally approved
    # request receipts still anchor the original RUN.
    relabelled_env, _, relabelled_extras = go_boundary_bundle(run_id="99" * 16)
    weak = dict(relabelled_extras)
    weak["request_receipts"] = original_extras["request_receipts"]
    result = sem(relabelled_env, expected_for(relabelled_env, weak))
    assert "E_PROVENANCE" in result["error_codes"]
    # Sanity: the original bundle still verifies cleanly.
    assert sem(original_env, expected_for(original_env, original_extras))["error_codes"] == []


# ---------------------------------------------------------------- residual 2 --
# The fresh replacement process and the terminated OLD auditor tree are distinct
# opaque refs. A truthful chain must pass; a chain that equates them, or binds
# role events to the wrong process, must be rejected.
def _replacement_case():
    import test_provider

    return test_provider._replacement_doc()


def test_replacement_truthful_distinct_old_and_fresh_pass():
    from _fixtures import replacement_authority
    from haiv2 import provider as prov

    doc, bindings = _replacement_case()
    authority = replacement_authority(doc)
    assert authority["process_ref"] != authority["old_auditor_tree_ref"]
    prov.verify_frame(
        doc,
        bindings,
        require_go_gate=True,
        incident_utc=doc["incident_utc"],
        replacement_authority=authority,
    )


def test_replacement_requires_distinct_old_and_fresh_refs():
    from _fixtures import replacement_authority
    from haiv2 import provider as prov

    doc, _ = _replacement_case()
    authority = replacement_authority(doc)
    # Lie: the old auditor tree is claimed to be the fresh process. Keep the
    # submitted chain self-consistent by binding the termination to that same
    # ref, so only the external authority's distinctness can catch it.
    authority["old_auditor_tree_ref"] = authority["process_ref"]
    for proof in doc["proofs"]:
        if proof["event"] == "OLD_AUDIT_TREE_TERMINATED":
            proof["process_ref"] = authority["process_ref"]
    bindings = tuple(dict(proof) for proof in doc["proofs"])
    with pytest.raises(HAIError):
        prov.verify_frame(
            doc,
            bindings,
            require_go_gate=True,
            incident_utc=doc["incident_utc"],
            replacement_authority=authority,
        )


def test_replacement_role_events_bound_to_wrong_process_rejected():
    from _fixtures import replacement_authority
    from haiv2 import provider as prov

    doc, _ = _replacement_case()
    authority = replacement_authority(doc)
    # Switch: termination claims the fresh process, creation claims the old tree.
    for proof in doc["proofs"]:
        if proof["event"] == "OLD_AUDIT_TREE_TERMINATED":
            proof["process_ref"] = authority["process_ref"]
        elif proof["event"] == "GO_KEY_CREATED":
            proof["process_ref"] = authority["old_auditor_tree_ref"]
    bindings = tuple(dict(proof) for proof in doc["proofs"])
    with pytest.raises(HAIError):
        prov.verify_frame(
            doc,
            bindings,
            require_go_gate=True,
            incident_utc=doc["incident_utc"],
            replacement_authority=authority,
        )


# ---------------------------------------------------------------- residual 3 --
# The immutable historical baseline anchor is separate from the immediate
# predecessor; the prior pair-count prefix cannot be rewritten or reordered.
def test_ledger_prior_pair_count_prefix_cannot_be_rewritten():
    import _fixtures
    from _fixtures import H64B, H64C, ledger_phase_record, ledger_predecessor

    go_doc = _fixtures.go(pair_attempt=2, cumulative_go=8)
    # attempts=2 but pair_post_counts[0] was rewritten from 1 to 9.
    ledger_doc = _fixtures.ledger(
        attempts=2,
        pair_post_counts=[9, 2],
        new_go=3,
        cumulative_go=8,
        latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest(),
        phase_chain=[H64B, H64C],
        go_known_count=3,
        go_unknown_count=5,
    )
    exp = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(
            attempts=1, cumulative_go=6, pair_post_counts=[1], known_count=1, known_nano=0, phase_chain=[H64B]
        ),
        ledger_history_anchor=ledger_predecessor(
            ledger_sha256="b0" * 32,
            attempts=0,
            cumulative_go=5,
            pair_post_counts=[],
            known_count=0,
            known_nano=None,
            phase_chain=[],
        ),
        ledger_phase_records=(
            ledger_phase_record(record_sha256=H64C, new_go=2, attempts=1, pair_post_counts=[2]),
        ),
        ledger_nine_index_sha256=H64,
    )
    with pytest.raises(HAIError) as ei:
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, {}, exp)
    assert ei.value.code == "E_PROVENANCE"


def test_ledger_immutable_history_anchor_is_mandatory():
    import _fixtures
    from _fixtures import ledger_phase_record, ledger_predecessor

    go_doc = _fixtures.go()
    ledger_doc = _fixtures.ledger(latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest())
    exp = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(),
        ledger_history_anchor=None,
        ledger_phase_records=(ledger_phase_record(),),
        ledger_nine_index_sha256=H64,
    )
    with pytest.raises(HAIError) as ei:
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, {}, exp)
    assert ei.value.code == "E_PROVENANCE"


def test_ledger_predecessor_must_extend_the_immutable_baseline():
    import _fixtures
    from _fixtures import ledger_phase_record, ledger_predecessor

    go_doc = _fixtures.go()
    ledger_doc = _fixtures.ledger(latest_pair_payload_sha256=hashlib.sha256(cj2.dumps(go_doc)).hexdigest())
    # Predecessor whose prior counts do not extend the immutable anchor prefix.
    exp = verifier.ExpectedRegistry(
        **PINS,
        manifest_sha256=H64,
        input_sha256=H64,
        ledger_predecessor=ledger_predecessor(attempts=1, cumulative_go=6, pair_post_counts=[2], known_count=1, known_nano=0, phase_chain=["cc" * 32]),
        ledger_history_anchor=ledger_predecessor(
            ledger_sha256="b0" * 32,
            attempts=0,
            cumulative_go=5,
            pair_post_counts=[],
            known_count=0,
            known_nano=None,
            phase_chain=[],
        ),
        ledger_phase_records=(ledger_phase_record(),),
        ledger_nine_index_sha256=H64,
    )
    # The ledger only carries one attempt, so a predecessor claiming 1 attempt
    # that is not the anchor is inconsistent.
    with pytest.raises(HAIError):
        verifier._check_ledger_continuity(go_doc, ledger_doc, {}, {}, exp)


@pytest.mark.parametrize("attempt", [2, 3])
def test_full_go_boundary_attempt_two_and_three_keep_immutable_baseline(attempt):
    from _fixtures import go_boundary_attempt_bundle

    env, _, extras = go_boundary_attempt_bundle(attempt)
    result = sem(env, expected_for(env, extras))
    assert result["error_codes"] == [], result["error_codes"]
    assert result["checks"]["TIME_BOUNDARY"] == "PASS"


@pytest.mark.parametrize("attempt", [2, 3])
def test_full_later_attempt_uses_distinct_predecessor_and_history_baseline(attempt):
    """Reviewer example: a later attempt's immediate predecessor digest is
    distinct from the immutable history anchor, and the submitted historical
    baseline bytes carry that unchanged anchor digest (not the predecessor).
    """
    from _fixtures import go_boundary_attempt_bundle

    env, members, extras = go_boundary_attempt_bundle(attempt)
    pred = extras["ledger_predecessor"]
    anchor = extras["ledger_history_anchor"]
    # Distinct typed predecessor digest vs the immutable baseline digest.
    assert pred["ledger_sha256"] != anchor["ledger_sha256"]
    # The submitted historical-index member still carries the baseline digest.
    history_doc = cj2.loads(members["historical-index.json"])
    assert history_doc["prior_ledger_sha256"] == anchor["ledger_sha256"]
    result = sem(env, expected_for(env, extras))
    assert result["error_codes"] == [], result["error_codes"]


def test_history_baseline_bytes_are_unchanged_across_later_attempts():
    """The immutable baseline member bytes and anchor are identical for attempts
    2 and 3 while the immediate predecessor digests differ.
    """
    from _fixtures import go_boundary_attempt_bundle

    _, members2, extras2 = go_boundary_attempt_bundle(2)
    _, members3, extras3 = go_boundary_attempt_bundle(3)
    assert members2["historical-index.json"] == members3["historical-index.json"]
    assert (
        extras2["ledger_history_anchor"]["ledger_sha256"]
        == extras3["ledger_history_anchor"]["ledger_sha256"]
    )
    assert (
        extras2["ledger_predecessor"]["ledger_sha256"]
        != extras3["ledger_predecessor"]["ledger_sha256"]
    )


def test_ledger_history_anchor_mismatch_is_rejected():
    """Reviewer example: the historical baseline was rewritten to the immediate
    predecessor digest while the immutable anchor is unchanged. That masking was
    accepted by the previous ``history == ledger`` comparator and must now fail.
    """
    from _fixtures import go_boundary_attempt_bundle, manifest_for_members

    env, members, extras = go_boundary_attempt_bundle(2)
    pred = extras["ledger_predecessor"]
    assert pred["ledger_sha256"] != extras["ledger_history_anchor"]["ledger_sha256"]
    history_doc = cj2.loads(members["historical-index.json"])
    history_doc["prior_ledger_sha256"] = pred["ledger_sha256"]
    mutated = dict(members)
    mutated["historical-index.json"] = cj2.dumps(history_doc)
    manifest = manifest_for_members(env["manifest"]["profile"], mutated)
    tampered = wire.build_envelope(manifest, list(mutated.items()))
    result = sem(tampered, expected_for(tampered, extras))
    assert "E_PROVENANCE" in result["error_codes"], result["error_codes"]


# ---------------------------------------------------------------- residual 4 --
# Each created inode is registered exactly once; every late (manifest/wire/
# directory/parent) failure path must clean up without a false unknown-inode
# quarantine, while a genuinely substituted inode must still be quarantined.
def _seal_kwargs(tmp_path):
    import test_seal

    root = test_seal.make_root(tmp_path)
    src, parent, identities, template = test_seal._seal_inputs(root, tmp_path)
    sources = [("approved-a.json", "SYNTHETIC_A_V2"), ("approved-b.json", "SYNTHETIC_B_V2")]
    return src, parent, identities, template, sources


def test_run_seal_parent_fsync_failure_cleans_up_without_quarantine(tmp_path, monkeypatch):
    from haiv2 import seal

    src, parent, identities, template, sources = _seal_kwargs(tmp_path)
    before = set(os.listdir(tmp_path))
    real_fsync = os.fsync

    def failing_fsync(fd):
        if fd == parent.fd:
            raise OSError("simulated parent fsync failure")
        return real_fsync(fd)

    monkeypatch.setattr(seal.os, "fsync", failing_fsync)
    try:
        with pytest.raises(HAIError) as ei:
            seal.run_seal(parent, src, sources, template, source_identities=identities)
        assert ei.value.code != "E_CLEANUP_CUSTODY"
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_run_seal_wire_write_failure_cleans_up_without_quarantine(tmp_path, monkeypatch):
    from haiv2 import seal

    src, parent, identities, template, sources = _seal_kwargs(tmp_path)
    before = set(os.listdir(tmp_path))
    real_write = seal._write_new_object

    def failing_write(dest_root_fd, prefix, data, written=None):
        if prefix == "wire":
            raise OSError("simulated wire write failure")
        return real_write(dest_root_fd, prefix, data, written)

    monkeypatch.setattr(seal, "_write_new_object", failing_write)
    try:
        with pytest.raises(HAIError) as ei:
            seal.run_seal(parent, src, sources, template, source_identities=identities)
        assert ei.value.code != "E_CLEANUP_CUSTODY"
        assert set(os.listdir(tmp_path)) == before
    finally:
        parent.close()
        src.close()


def test_cleanup_quarantines_a_substituted_inode(tmp_path, monkeypatch):
    from haiv2 import seal

    dest = tmp_path / "dest"
    dest.mkdir(mode=0o700)
    dest_fd = seal.open_approved_root(str(dest))
    try:
        monkeypatch.setattr(seal.secrets, "token_hex", lambda n: "00" * n)
        name, fd, identity = seal._open_new_object(dest_fd, "m")
        os.close(fd)
        # Substitute the registered inode in place: same name, different inode.
        os.unlink(name, dir_fd=dest_fd)
        replacement = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=dest_fd)
        os.close(replacement)
        with pytest.raises(HAIError) as ei:
            seal._unlink_created(dest_fd, [(name, identity)])
        assert ei.value.code == "E_CLEANUP_CUSTODY"
    finally:
        os.close(dest_fd)


# ---------------------------------------------------------------- residual 5 --
# A HeldRoot is bound to the actual descriptor lifetime and captured identity: a
# closed root is invalid, and a foreign descriptor number cannot borrow another
# root's approved identity.
def test_closed_held_root_is_invalidated(tmp_path):
    from haiv2 import seal

    src, parent, identities, template, sources = _seal_kwargs(tmp_path)
    parent.close()
    try:
        with pytest.raises(HAIError) as ei:
            seal.run_seal(parent, src, sources, template, source_identities=identities)
        assert ei.value.code == "E_LINK"
    finally:
        src.close()


def test_foreign_descriptor_cannot_borrow_approved_identity(tmp_path):
    from haiv2 import seal

    import test_seal

    src, parent, identities, template, sources = _seal_kwargs(tmp_path)
    # A second authenticated root whose descriptor is substituted for `parent`
    # while keeping `parent`'s approved component identity.
    other_dir = tmp_path / "other"
    other_dir.mkdir(mode=0o700)
    other = test_seal.auth_root(other_dir)
    borrowed = seal.HeldRoot(fd=other.fd, components=parent.components, authenticated=True)
    try:
        with pytest.raises(HAIError) as ei:
            seal.run_seal(borrowed, src, sources, template, source_identities=identities)
        assert ei.value.code == "E_LINK"
    finally:
        borrowed.close()
        parent.close()
        src.close()


def test_held_root_verify_live_rejects_stale_descriptor(tmp_path):
    from haiv2 import seal

    import test_seal

    root = test_seal.make_root(tmp_path)
    held = test_seal.auth_root(root)
    assert held.verify_live() is True
    os.close(held.fd)  # close out from under the HeldRoot without marking it
    with pytest.raises(HAIError) as ei:
        held.verify_live()
    assert ei.value.code == "E_LINK"


# ---------------------------------------------------------------- residual 6 --
# The tested-phase guard authorises exact (root-identity, basename, operation,
# created-identity) tuples only: no absolute/traversal/prefix/foreign-FD path is
# a substitute, and returned file objects are guarded. This is controlled-flow
# instrumentation, not an OS sandbox.
def test_instrumentation_scope_is_honest():
    from haiv2 import instrument

    assert instrument.INSTRUMENTATION_SCOPE == "CONTROLLED_FLOW_ONLY_NOT_OS_SANDBOX"


def test_instrument_absolute_foreign_path_with_allowed_basename_rejected(tmp_path):
    from haiv2 import instrument

    allowed = tmp_path / "allowed"
    allowed.mkdir()
    foreign = tmp_path / "foreign"
    foreign.mkdir()
    (foreign / "approved-a.json").write_bytes(b"DECOY")
    allowed_fd = os.open(str(allowed), os.O_RDONLY)
    guard = instrument.PhaseGuard(
        allowed_names=frozenset({"approved-a.json"}), allowed_fds={allowed_fd}
    )
    try:
        with guard:
            with pytest.raises(HAIError):
                os.open(str(foreign / "approved-a.json"), os.O_RDONLY, dir_fd=allowed_fd)
    finally:
        os.close(allowed_fd)


def test_instrument_prefix_named_preexisting_file_rejected(tmp_path):
    from haiv2 import instrument

    dest = tmp_path / "dest"
    dest.mkdir()
    (dest / "m-deadbeef").write_bytes(b"DECOY")
    dest_fd = os.open(str(dest), os.O_RDONLY)
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds={dest_fd})
    try:
        with guard:
            with pytest.raises(HAIError):
                os.open("m-deadbeef", os.O_RDONLY, dir_fd=dest_fd)
    finally:
        os.close(dest_fd)


def test_instrument_traversal_rejected(tmp_path):
    from haiv2 import instrument

    dest = tmp_path / "dest"
    dest.mkdir()
    (tmp_path / "m-deadbeef").write_bytes(b"DECOY")
    dest_fd = os.open(str(dest), os.O_RDONLY)
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds={dest_fd})
    try:
        with guard:
            with pytest.raises(HAIError):
                os.open("../m-deadbeef", os.O_RDONLY, dir_fd=dest_fd)
    finally:
        os.close(dest_fd)


def test_instrument_rejects_preopened_foreign_fd_reads_and_file_objects(tmp_path):
    from haiv2 import instrument

    decoy = tmp_path / "decoy"
    decoy.write_bytes(b"DECOY")
    decoy_fd = os.open(str(decoy), os.O_RDONLY)
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds=set())
    try:
        with guard:
            with pytest.raises(HAIError):
                os.read(decoy_fd, 4)
            with pytest.raises(HAIError):
                open(decoy_fd, "rb")
    finally:
        os.close(decoy_fd)


def test_instrument_reused_descriptor_number_is_rejected(tmp_path):
    from haiv2 import instrument

    approved = tmp_path / "approved-a.json"
    approved.write_bytes(b"DATA")
    decoy = tmp_path / "decoy"
    decoy.write_bytes(b"DECOY")
    approved_fd = os.open(str(approved), os.O_RDONLY)
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds={approved_fd})
    reused = None
    try:
        with guard:
            os.close(approved_fd)
            reused = guard._real_os_open(str(decoy), os.O_RDONLY)
            assert reused == approved_fd
            with pytest.raises(HAIError):
                os.read(reused, 4)
    finally:
        if reused is not None:
            try:
                os.close(reused)
            except OSError:
                pass


def test_instrument_preexisting_root_lookalike_is_never_promoted(tmp_path):
    """Reviewer example: a valid-length ``root-<64hex>`` name that already
    exists is never promoted to a creation root without an observed ``mkdir`` in
    the phase.
    """
    from haiv2 import instrument

    parent = tmp_path / "parent"
    parent.mkdir()
    lookalike = "root-" + "ab" * 32
    (parent / lookalike).mkdir()  # created OUTSIDE the tested phase
    parent_fd = os.open(str(parent), os.O_RDONLY)
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds={parent_fd})
    try:
        with guard:
            with pytest.raises(HAIError):
                os.open(lookalike, os.O_RDONLY | os.O_DIRECTORY, dir_fd=parent_fd)
    finally:
        os.close(parent_fd)


def test_instrument_preexisting_rdwr_target_cannot_register_as_created(tmp_path):
    """Reviewer example: an existing object re-opened ``O_RDWR`` under a creation
    root must not register as a newly created inode (nor expose read source IO).
    """
    from haiv2 import instrument

    parent = tmp_path / "parent"
    parent.mkdir()
    parent_fd = os.open(str(parent), os.O_RDONLY)
    root_name = "root-" + "ef" * 32
    obj_name = "m-" + "cd" * 32
    guard = instrument.PhaseGuard(allowed_names=frozenset(), allowed_fds={parent_fd})
    try:
        with guard:
            os.mkdir(root_name, 0o700, dir_fd=parent_fd)
            root_fd = os.open(root_name, os.O_RDONLY | os.O_DIRECTORY, dir_fd=parent_fd)
            created = os.open(
                obj_name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=root_fd
            )
            os.close(created)
            # Re-opening the *existing* object RDWR (no O_EXCL) is not a creation.
            with pytest.raises(HAIError):
                os.open(obj_name, os.O_RDWR, dir_fd=root_fd)
    finally:
        os.close(parent_fd)


def test_instrument_source_basename_under_wrong_root_rejected(tmp_path):
    """Reviewer example: an approved source basename is only readable under the
    exact approved source root, never under another tracked root that happens to
    contain the same basename.
    """
    from haiv2 import instrument

    src_dir = tmp_path / "src"
    src_dir.mkdir()
    other_dir = tmp_path / "other"
    other_dir.mkdir()
    for directory in (src_dir, other_dir):
        (directory / "approved-a.json").write_bytes(b"DATA")
    src_fd = os.open(str(src_dir), os.O_RDONLY)
    other_fd = os.open(str(other_dir), os.O_RDONLY)
    guard = instrument.PhaseGuard(
        allowed_names=frozenset({"approved-a.json"}),
        allowed_fds={src_fd, other_fd},
        source_roots={src_fd},
    )
    try:
        with guard:
            approved = os.open("approved-a.json", os.O_RDONLY, dir_fd=src_fd)
            os.close(approved)
            with pytest.raises(HAIError):
                os.open("approved-a.json", os.O_RDONLY, dir_fd=other_fd)
    finally:
        os.close(src_fd)
        os.close(other_fd)


# ---------------------------------------------------------------- residual 7 --
# The artifact closure is the FULL executed module/native/test set from a fixed
# trusted list, not three opaque supplied files. Substitution/missing artifacts
# fail closed; the public wheel/transitive lock is preserved.
PYNACL_BINDINGS_SUBMODULES = (
    "nacl.bindings",
    "nacl.bindings.sodium_core",
    "nacl.bindings.crypto_aead",
    "nacl.bindings.crypto_box",
    "nacl.bindings.crypto_core",
    "nacl.bindings.crypto_generichash",
    "nacl.bindings.crypto_hash",
    "nacl.bindings.crypto_kx",
    "nacl.bindings.crypto_pwhash",
    "nacl.bindings.crypto_scalarmult",
    "nacl.bindings.crypto_secretbox",
    "nacl.bindings.crypto_secretstream",
    "nacl.bindings.crypto_shorthash",
    "nacl.bindings.crypto_sign",
    "nacl.bindings.randombytes",
    "nacl.bindings.utils",
)


def test_pynacl_closure_measures_all_executed_bindings_submodules():
    from haiv2 import runtime

    missing = [name for name in PYNACL_BINDINGS_SUBMODULES if name not in runtime.PYNACL_MODULES]
    assert missing == []
    rows = runtime.observe_dependencies()
    pynacl = next(row for row in rows if row["name"] == "PYNACL")
    assert pynacl["sha256"] == runtime.module_closure_digest(runtime.PYNACL_MODULES)


def test_cffi_native_backend_is_measured_in_the_closure():
    from haiv2 import runtime

    assert "_cffi_backend" in runtime.NATIVE_MODULE_NAMES
    rows = runtime.observe_dependencies()
    cffi = next(row for row in rows if row["name"] == "CFFI")
    assert cffi["sha256"] == runtime.module_closure_digest(("cffi", "_cffi_backend"))


def test_module_pin_registry_fails_closed_on_mismatch():
    from haiv2 import runtime

    measured = {name: runtime.module_sha256(name) for name in runtime.NATIVE_MODULE_NAMES}
    assert all(measured.values())
    assert runtime.verify_module_pins(measured) is True
    wrong = dict(measured)
    wrong[runtime.NATIVE_MODULE_NAMES[0]] = "00" * 32
    with pytest.raises(HAIError):
        runtime.verify_module_pins(wrong)
    with pytest.raises(HAIError):
        runtime.verify_module_pins({})


def _materialise_source_groups(tmp_path):
    """Write one file per fixed closure basename into per-group directories."""
    from haiv2 import runtime

    groups = {}
    for group, names in runtime.SOURCE_GROUP_FILES:
        directory = tmp_path / group
        directory.mkdir()
        paths = []
        for name in names:
            path = directory / name
            path.write_bytes(b"# synthetic\n")
            paths.append(str(path))
        groups[group] = paths
    return groups


def test_source_group_closure_is_a_fixed_list_not_arbitrary_files(tmp_path):
    from haiv2 import runtime

    groups = _materialise_source_groups(tmp_path)
    # A missing member of a fixed group fails closed.
    broken = {group: list(paths) for group, paths in groups.items()}
    broken[runtime.SOURCE_NAMES[0]].pop()
    script = tmp_path / "script.py"
    script.write_bytes(b"print('x')\n")
    with pytest.raises(HAIError) as ei:
        runtime.observe_runtime(
            source_paths=broken,
            script_path=str(script),
            executable_path=sys.executable,
            interpreter_path=sys.executable,
        )
    assert ei.value.code == "E_ARCHITECTURE_FAILURE"


def test_source_group_closure_rejects_wrong_basename(tmp_path):
    from haiv2 import runtime

    groups = _materialise_source_groups(tmp_path)
    wrong = {group: list(paths) for group, paths in groups.items()}
    wrong[runtime.SOURCE_NAMES[0]][0] = str(tmp_path / "evil.py")
    script = tmp_path / "script.py"
    script.write_bytes(b"print('x')\n")
    with pytest.raises(HAIError):
        runtime.observe_runtime(
            source_paths=wrong,
            script_path=str(script),
            executable_path=sys.executable,
            interpreter_path=sys.executable,
        )
