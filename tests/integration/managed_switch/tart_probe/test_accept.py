#!/usr/bin/env python3
"""Offline regression tests for the Tart probe helpers.

These tests never start Core, OpenCode, an upstream or a VM. They cover the
turn/session gate, exact history comparison, Core request correlation,
isolation checks, artifact redaction and cleanup exit semantics.
"""

import json
import os
from pathlib import Path
import shutil
import socket
import stat
import struct
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

import accept
import build_stage
import upstream
from source_identity import source_digest, tree_digest

TURNS = [
    {"number": 1, "label": "A", "prompt": "TURN-1 managed switch A"},
    {"number": 2, "label": "B", "prompt": "TURN-2 managed switch B"},
    {"number": 3, "label": "API", "prompt": "TURN-3 managed switch API"},
]


def event(kind, session="ses_same", text=None, reason=None, message="msg_answer", part_session=None):
    value = {"type": kind, "sessionID": session, "part": {"type": kind.replace("_", "-")}}
    if text is not None:
        value["part"] = {"type": "text", "text": text}
    if reason is not None:
        value["part"] = {"type": "step-finish", "reason": reason}
    value["part"].update(messageID=message, sessionID=part_session or session)
    return json.dumps(value)


class TurnGateTests(unittest.TestCase):
    def test_accepts_exact_completed_assistant_message(self):
        stream = accept.parse_turn_stream(
            "\n".join([event("step_start"), event("text", text="ANSWER-1"),
                       event("step_finish", reason="stop")])
        )
        session, error = accept.evaluate_turn(stream, 1, None)
        self.assertIsNone(error)
        self.assertEqual(session, "ses_same")

    def test_exports_only_allowlisted_error_cause_and_http_status(self):
        private = "fixture credential prompt and account identity"
        stream = accept.parse_turn_stream("\n".join([
            json.dumps({"type": "error", "sessionID": "ses_same",
                        "error": {"type": "provider.invalid-request", "status": 422,
                                  "message": private, "response": {"body": private}}}),
            json.dumps({"type": "error", "sessionID": "ses_same",
                        "error": {"type": "unknown", "message": "managed claim failed"}}),
            json.dumps({"type": "error", "sessionID": "ses_same",
                        "error": {"type": "provider.internal", "status": 502,
                                  "response": {"body": json.dumps({"error": {
                                      "code": "data_edge_failed", "message": private}})}}}),
            json.dumps({"type": "retry", "sessionID": "ses_same", "attempt": 2,
                        "error": {"type": private, "message": private, "status": private}}),
            json.dumps({"type": private}),
        ]))
        self.assertEqual(stream["event_types"], {"error": 3, "retry": 1, "other": 1})
        self.assertEqual(stream["error_events"], [
            {"type": "provider.invalid-request", "status": 422},
            {"type": "unknown", "cause": "managed_claim_failed"},
            {"type": "provider.internal", "status": 502, "response_code": "data_edge_failed"},
        ])
        self.assertEqual(stream["retry_events"], [{"type": "other", "attempt": 2}])

    def test_rejects_changed_session_id(self):
        stream = accept.parse_turn_stream(
            "\n".join([event("text", text="ANSWER-1"),
                       event("step_finish", session="ses_other", reason="stop")])
        )
        session, error = accept.evaluate_turn(stream, 1, "ses_same")
        self.assertEqual(session, "ses_other")
        self.assertEqual(error, "session_id_changed")

    def test_rejects_missing_step_finish(self):
        stream = accept.parse_turn_stream(event("text", text="ANSWER-1"))
        _, error = accept.evaluate_turn(stream, 1, "ses_same")
        self.assertEqual(error, "no_completed_step")

    def test_rejects_stop_from_another_message_or_missing_part_identity(self):
        for message in ("msg_other", None):
            stream = accept.parse_turn_stream("\n".join([
                event("text", text="ANSWER-1"), event("step_finish", reason="stop", message=message),
            ]))
            self.assertIsNotNone(accept.evaluate_turn(stream, 1, "ses_same")[1])

    def test_rejects_answer_substring_or_tool_text(self):
        for line in (
            event("text", text="prefix ANSWER-1"),
            event("tool_use", text="ANSWER-1"),
            event("error", text="ANSWER-1"),
        ):
            stream = accept.parse_turn_stream(line)
            _, error = accept.evaluate_turn(stream, 1, "ses_same")
            self.assertEqual(error, "assistant_answer_mismatch")


class HistoryTests(unittest.TestCase):
    def messages(self, number, broken=False):
        items = []
        for turn in TURNS[:number]:
            items.append({"type": "message", "role": "user",
                          "content": [{"type": "input_text",
                                       "text": turn["prompt"] + ("x" if broken and turn["number"] == number else "")}]})
            if turn["number"] < number:
                items.append({"type": "message", "role": "assistant",
                              "content": [{"type": "output_text", "text": "ANSWER-%d" % turn["number"]}]})
        return items

    def test_exact_ordered_history(self):
        result = upstream.history_check(self.messages(3), 3, TURNS)
        self.assertTrue(result["history_exact"])
        self.assertEqual(result["history_message_count"], 5)

    def test_rejects_mismatched_order_and_content(self):
        reversed_items = list(reversed(self.messages(3)))
        result = upstream.history_check(reversed_items, 3, TURNS)
        self.assertFalse(result["history_exact"])
        self.assertIn("history_first_mismatch_index", result)
        result = upstream.history_check(self.messages(3, broken=True), 3, TURNS)
        self.assertFalse(result["history_exact"])

    def test_rejects_extra_message(self):
        items = self.messages(2) + [{"type": "message", "role": "user",
                                     "content": [{"type": "input_text", "text": "extra"}]}]
        self.assertFalse(upstream.history_check(items, 2, TURNS)["history_exact"])


def core_started_at(value):
    """Render exactly Core's RoutingRequest.started_at (RFC3339Nano, UnixMilli)."""
    millis = int(value * 1000)
    whole, fraction = divmod(millis, 1000)
    base = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(whole))
    fraction = ("%03d" % fraction).rstrip("0") if fraction else ""
    return base + (("." + fraction) if fraction else "") + "Z"


def core_finished_at(value):
    """Render exactly Core's RoutingRequest.finished_at (whole-second RFC3339)."""
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(int(value)))


class CoreRequestTests(unittest.TestCase):
    @unittest.skipUnless(Path("/usr/sbin/tcpdump").is_file(), "macOS tcpdump required")
    def test_ingress_filter_matches_only_exact_core_path_and_port(self):
        def packet(ts, port, payload):
            ipv4 = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 40 + len(payload), 0, 0, 64, 6, 0,
                               socket.inet_aton("127.0.0.1"), socket.inet_aton("127.0.0.1"))
            tcp = struct.pack("!HHIIBBHHH", 65432, port, 1, 1, 0x50, 24, 1024, 0, 0)
            frame = struct.pack("<I", socket.AF_INET) + ipv4 + tcp + payload  # Darwin DLT_NULL
            return struct.pack("<IIII", ts, 0, len(frame), len(frame)) + frame

        port = 18000
        with tempfile.TemporaryDirectory() as raw:
            path = Path(raw) / "synthetic.pcap"
            path.write_bytes(struct.pack("<IHHIIII", 0xa1b2c3d4, 2, 4, 0, 0, 65535, 0)
                             + packet(101, port + 1, b"POST /v1/responses HTTP/1.1\r\n\r\n")
                             + packet(102, port, b"POST /v1/chat/completions HTTP/1.1\r\n\r\n")
                             + packet(103, port, b"POST /v1/responses-extra HTTP/1.1\r\n\r\n")
                             + packet(104, port, b"POST /v1/responses HTTP/1.1\r\nX-Sensitive: marker\r\n\r\n"))
            result = subprocess.run(["/usr/sbin/tcpdump", "-n", "-tt", "-r", str(path),
                                     accept.ingress_filter(port)], capture_output=True, text=True, check=True)
        lines = result.stdout.splitlines()
        self.assertEqual(len(lines), 1)
        self.assertTrue(lines[0].startswith("104.000000 IP "))
        self.assertNotIn("marker", result.stdout)

    def test_fractional_rfc3339(self):
        self.assertAlmostEqual(accept.parse_time("1970-01-01T00:00:01.123456789Z"), 1.123456789)
        self.assertIsNone(accept.parse_time("2026-11-27T00:00:00"))

    def test_correlates_one_fresh_completed_request(self):
        now = time.time()
        before = {"generated_at": accept.rfc3339(now - 2.5), "recent_requests": []}
        session_hash = "c" * 64
        started = accept.rfc3339(now - 0.5)
        after = {"generated_at": accept.rfc3339(now + 0.5), "recent_requests": [{
            "request_id": "a" * 32, "endpoint": "modelresponses", "provider": "a",
            "model": "modelresponses", "status": "completed", "commit_state": "yes",
            "upstream_status": 200, "started_at": started, "session_hash": session_hash,
            "finished_at": accept.rfc3339(now + 1),
        }]}
        record = {"server": "api", "path": "/v1/responses", "turn": 3,
                  "authorization_kind": "router_key", "body_sha256": "b" * 64,
                  "ts": now, "history_exact": True}
        ingress = [now - 0.6]
        evidence, error = accept.core_request_evidence(
            before, after, record, "modelresponses", "a", 3, session_hash, ingress, now - 1)
        self.assertIsNone(error)
        self.assertEqual(evidence["request_id"], "a" * 32)
        self.assertTrue(evidence["correlated"])
        self.assertEqual(evidence["core_ingress_path"], "/v1/responses")
        for rows, hits in ((after, []), (after, [now + 1]), (after, ingress * 2),
                           ({**after, "recent_requests": [{**after["recent_requests"][0],
                                                          "session_hash": "d" * 64}]}, ingress)):
            evidence, error = accept.core_request_evidence(
                before, rows, record, "modelresponses", "a", 3, session_hash, hits, now - 1)
            self.assertIsNone(evidence)
            self.assertIsNotNone(error)

    def test_correlates_core_wire_precision_across_a_second_boundary(self):
        # Real Core wire (internal/app/snapshot.go): started_at is RFC3339Nano
        # at millisecond precision, but finished_at/dispatch_at/first_byte_at are
        # whole-second RFC3339, i.e. floor of the real completion instant. A
        # request that finishes at x.5 is only recorded as x, so a request must
        # be accepted inside the whole second the wire can express.
        base = 1795806755
        session_hash = "c" * 64
        before = {"generated_at": core_started_at(base - 2), "recent_requests": []}
        row = {
            "request_id": "a" * 32, "endpoint": "modelresponses", "provider": "a",
            "model": "modelresponses", "status": "completed", "commit_state": "yes",
            "upstream_status": 200, "session_hash": session_hash,
            "started_at": core_started_at(base + 0.2),
            "finished_at": core_finished_at(base + 0.5),
        }
        after = {"generated_at": core_started_at(base + 2), "recent_requests": [row]}
        record = {"server": "api", "path": "/v1/responses", "turn": 3,
                  "authorization_kind": "router_key", "body_sha256": "b" * 64,
                  "ts": base + 0.25, "history_exact": True}
        ingress = [base + 0.1]
        evidence, error = accept.core_request_evidence(
            before, after, record, "modelresponses", "a", 3, session_hash, ingress, base - 1)
        self.assertIsNone(error)
        self.assertEqual(evidence["finished_at"], "2026-11-27T19:12:35Z")

        # A request that arrives in the next whole second is outside the wire's
        # own interval and must still fail; so must a stale row and wrong ingress.
        late = {"ts": base + 1.25}
        _, error = accept.core_request_evidence(
            before, after, {**record, **late}, "modelresponses", "a", 3, session_hash, ingress, base - 1)
        self.assertEqual(error, "core_request_time_mismatch")
        _, error = accept.core_request_evidence(
            before, after, record, "modelresponses", "a", 3, session_hash, [base + 2], base - 1)
        self.assertEqual(error, "core_ingress_missing_stale_or_ambiguous")
        stale = {"started_at": core_started_at(base - 5)}
        _, error = accept.core_request_evidence(
            before, {**after, "recent_requests": [{**row, **stale}]}, record,
            "modelresponses", "a", 3, session_hash, ingress, base - 1)
        self.assertEqual(error, "core_request_time_mismatch")
        _, error = accept.core_request_evidence(
            {**before, "recent_requests": [row]}, after, record, "modelresponses", "a", 3,
            session_hash, ingress, base - 1)
        self.assertEqual(error, "core_request_not_fresh")

    def test_rejects_stale_or_wrong_core_request(self):
        now = time.time()
        row = {
            "request_id": "a" * 32, "endpoint": "modelresponses", "provider": "a",
            "session_hash": "b" * 64,
            "model": "modelresponses", "status": "completed", "commit_state": "yes",
            "upstream_status": 200, "started_at": accept.rfc3339(now - 0.5),
            "finished_at": accept.rfc3339(now),
        }
        before = {"generated_at": accept.rfc3339(now - 2.5),
                  "recent_requests": [{**row, "request_id": "c" * 32}]}
        after = {"generated_at": accept.rfc3339(now + 0.5),
                 "recent_requests": [{**row, "request_id": "c" * 32}, row]}
        record = {"server": "api", "path": "/v1/responses", "turn": 3,
                  "authorization_kind": "router_key", "body_sha256": "b" * 64,
                  "ts": now, "history_exact": True}
        args = ("b" * 64, [now - 0.6], now - 1)
        _, error = accept.core_request_evidence(before, after, record, "other", "a", 3, *args)
        self.assertEqual(error, "core_request_not_fresh")

        before = {"generated_at": accept.rfc3339(now - 2.5),
                  "recent_requests": [{**row, "request_id": "c" * 32}, row]}
        _, error = accept.core_request_evidence(before, after, record, "modelresponses", "a", 3, *args)
        self.assertEqual(error, "core_request_not_fresh")

        for status in ("inflight", "failed"):
            after_status = {"generated_at": accept.rfc3339(now + 0.5),
                            "recent_requests": [{**row, "status": status}]}
            _, error = accept.core_request_evidence(
                {"generated_at": accept.rfc3339(now - 2.5), "recent_requests": []},
                after_status, record, "modelresponses", "a", 3, *args
            )
            self.assertEqual(error, "core_request_not_completed")


class IsolationTests(unittest.TestCase):
    def test_checks_both_loopback_families(self):
        accept.verify_loopback()

    def test_pf_requires_enabled_default_block_without_exceptions(self):
        self.assertTrue(accept.pf_reports_active("Status: Enabled for 1 day"))
        self.assertFalse(accept.pf_reports_active("Status: Disabled"))
        self.assertTrue(accept.pf_rules_block_all(
            "block drop out quick all\n"))
        self.assertFalse(accept.pf_rules_block_all("block drop out all\n"))
        self.assertFalse(accept.pf_rules_block_all("block drop out quick all\nanchor \"extra\" all\n"))
        self.assertFalse(accept.pf_rules_block_all(
            "set skip on lo0\npass out quick proto tcp to any port 22\nblock drop out all\n"))
        self.assertFalse(accept.pf_rules_block_all("block drop in all\n"))
        self.assertEqual(accept.PF_RULES, "set skip on lo0\nblock drop out quick all\n")

    def test_skip_override_is_refused(self):
        with self.assertRaises(accept.Blocked):
            accept.refuse_isolation_override({"MR_TART_SKIP_ISOLATION": "1"})
        accept.refuse_isolation_override({})

    def test_arm64_host_is_refused_before_sudo_or_artifact_write(self):
        with patch.object(accept, "sudo") as sudo, patch.object(accept, "write_json") as write, \
                patch.object(accept.platform, "machine", return_value="arm64"), \
                patch.dict(os.environ, {"TART_CI": "1"}):
            self.assertEqual(accept.main(), 77)
        sudo.assert_not_called()
        write.assert_not_called()

    def test_shutdown_failure_leaves_pf_blocking_and_hosts_mapped(self):
        with tempfile.TemporaryDirectory() as raw, patch.object(accept, "sudo") as sudo:
            harness = accept.Harness()
            harness.root = Path(raw)
            harness.pf_rules = harness.root / "pf.conf"
            harness.hosts_backup = harness.root / "hosts.original"
            harness.hosts_backup.touch()
            with patch.object(harness, "verify_ports_closed", side_effect=lambda err: err.append("held")):
                self.assertIn("held", harness.cleanup())
            sudo.assert_not_called()


class RunnerProofTests(unittest.TestCase):
    def test_accepts_actual_apple_virtiofs_share(self):
        observed = ("/dev/disk0 on /Volumes/My Shared Files "
                    "(AppleVirtIOFS, local, nodev, nosuid, automounted)")
        self.assertEqual(accept.virtiofs_share_mount(observed), observed)

    def test_accepts_escaped_space_and_lowercase_virtiofs(self):
        observed = ("/dev/disk0 on /Volumes/My\\040Shared\\040Files "
                    "(virtiofs, local, nodev, nosuid, automounted)")
        self.assertEqual(accept.virtiofs_share_mount(observed), observed)

    def test_rejects_a_different_filesystem_or_share(self):
        for line in (
            "/dev/disk0 on /Volumes/My Shared Files (apfs, local, journaled)",
            "/dev/disk0 on /Volumes/Other Share (AppleVirtIOFS, local, automounted)",
            "/dev/disk0 on /Volumes/My Shared Files (AppleVirtIOFSX, local, automounted)",
        ):
            self.assertIsNone(accept.virtiofs_share_mount(line))

    def test_runner_command_matches_only_the_official_runner(self):
        runner = Path("/Volumes/My Shared Files/inputs/guest_run.py")
        executable = ("/Applications/Xcode.app/Contents/Developer/Library/Frameworks/"
                      "Python3.framework/Versions/3.9/Resources/Python.app/Contents/MacOS/Python")
        self.assertTrue(accept.runner_command_matches(f"/usr/bin/python3 {runner}", executable, runner))
        self.assertTrue(accept.runner_command_matches(f"{executable} {runner}", executable, runner))
        self.assertFalse(accept.runner_command_matches(f"{executable} {runner} --extra", executable, runner))
        self.assertFalse(accept.runner_command_matches(f"/usr/bin/python3 /tmp/guest_run.py", executable, runner))


class ArtifactTests(unittest.TestCase):
    def test_keeps_browser_and_token_sharing_mapping(self):
        self.assertEqual(accept.ACCOUNT_METHODS, {"A": "chatgpt-browser", "B": "chatgpt-token-sharing"})
        self.assertEqual(accept.TARGETS["A"]["host"], "chatgpt.com")
        self.assertEqual(accept.TARGETS["B"]["host"], "api.openai.com")

    def test_command_record_is_allowlisted(self):
        entry = accept.command_record("turn-1", 0, "a" * 64, "b" * 64, 10, 20)
        self.assertEqual(set(entry), {"name", "exit", "stdout_sha256",
                                      "stderr_sha256", "stdout_len", "stderr_len"})
        self.assertNotIn("argv", entry)
        self.assertNotIn("prompt", json.dumps(entry))

    def test_finish_exit_never_turns_cleanup_failure_into_pass(self):
        self.assertEqual(accept.finish_exit(0, [], False), 0)
        self.assertEqual(accept.finish_exit(0, ["port443_still_held"], False), 1)
        self.assertEqual(accept.finish_exit(0, [], True), 1)
        self.assertEqual(accept.finish_exit(77, ["hosts"], False), 77)
        self.assertEqual(accept.finish_exit(1, [], True), 1)


class VersionTests(unittest.TestCase):
    def test_accepts_only_the_exact_official_forms(self):
        for stdout in ("opencode v2.4.2\n", "opencode v2.4.2", "2.4.2\n", "2.4.2"):
            self.assertEqual(accept.pinned_version_line(stdout, "2.4.2"), stdout.splitlines()[0])

    def test_rejects_lookalikes_extra_output_and_other_pins(self):
        for stdout in (
            "",
            "\n",
            "v2.4.2\n",
            "opencode 2.4.2\n",
            "OpenCode v2.4.2\n",
            "opencode v2.4.20\n",
            "opencode v2.4.2-rc.1\n",
            "opencode v2.4.2 extra\n",
            "prefix opencode v2.4.2\n",
            "opencode v2.4.2\nopencode v2.4.2\n",
            "opencode v2.4.2 \n",
            b"opencode v2.4.2\n",
        ):
            self.assertIsNone(accept.pinned_version_line(stdout, "2.4.2"), repr(stdout))
        self.assertIsNone(accept.pinned_version_line("opencode v2.4.3\n", "2.4.2"))


class CleanupTests(unittest.TestCase):
    def test_privileged_bind_probe_reports_only_held_ports(self):
        result = subprocess.CompletedProcess([], 0, stdout="443\n", stderr="")
        with patch.object(accept, "sudo", return_value=result) as sudo:
            held, error = accept.probe_closed_ports([443, 18080])
        self.assertEqual(held, {443})
        self.assertIsNone(error)
        command = sudo.call_args.args[0]
        self.assertEqual(command[:2], ["/usr/bin/python3", "-c"])
        self.assertEqual(command[-2:], ["443", "18080"])

    def test_port_probe_failure_is_not_a_pass(self):
        for result in (
            subprocess.CompletedProcess([], 1, stdout="", stderr=""),
            subprocess.CompletedProcess([], 0, stdout="not-a-port\n", stderr=""),
        ):
            with patch.object(accept, "sudo", return_value=result):
                held, error = accept.probe_closed_ports([443])
            self.assertIsNone(held)
            self.assertIsNotNone(error)

    def test_verify_ports_closed_reports_each_held_port(self):
        harness = accept.Harness()
        harness.api_port = 18080
        harness.control_port = 18081
        harness.data_port = 18082
        harness.server_port = 18083
        with patch.object(accept, "probe_closed_ports", return_value=({443, 18082}, None)):
            errors = []
            harness.verify_ports_closed(errors)
        self.assertEqual(errors, ["port443_still_held", "port18082_still_held"])

    def test_cleanup_failure_does_not_replace_primary_failure(self):
        fields = accept.cleanup_outcome(1, ["port443_still_held"])
        self.assertEqual(fields, {"cleanup": "FAIL", "cleanup_errors": ["port443_still_held"]})
        fields = accept.cleanup_outcome(77, ["ports-probe-exit-1"])
        self.assertEqual(fields, {"cleanup": "FAIL", "cleanup_errors": ["ports-probe-exit-1"]})
        fields = accept.cleanup_outcome(0, ["port443_still_held"])
        self.assertEqual(fields["result"], "FAIL")
        self.assertEqual(fields["reason"], "cleanup failed: port443_still_held")
        self.assertEqual(accept.cleanup_outcome(0, []), {"cleanup": "PASS"})


class FixtureLayoutTests(unittest.TestCase):
    # Context::new in managed_probe.rs pins these directories with
    # private_dir(): canonical path, no symlink ancestor, current-user owner,
    # mode exactly 0700. The guest umask is 022, so mkdir(parents=True) for
    # "core/state" leaves "core" at 0755 unless the harness chmods it too.
    NATIVE_PINNED_DIRS = (
        ".", "home",
        "home/Library/Application Support/local.modelrouter.gui.c3-runtime",
        "opencode-config", "tmp", "state", "project", "resource", "bin",
        "core", "core/state", "core/runtime",
    )

    def test_harness_layout_satisfies_native_private_pins(self):
        raw = tempfile.mkdtemp(prefix="oc242-layout-")
        root = Path(os.path.realpath(raw))
        previous_umask = os.umask(0o002)  # Same umask as the Tart guest runner.
        try:
            os.chmod(root, 0o700)
            harness = accept.Harness()
            harness.root = root
            harness.dirs()
            for rel in self.NATIVE_PINNED_DIRS:
                path = root / rel
                self.assertTrue(path.is_dir(), rel)
                self.assertFalse(path.is_symlink(), rel)
                info = path.stat()
                self.assertEqual(info.st_uid, os.getuid(), rel)
                self.assertEqual(info.st_mode & 0o777, 0o700, rel)
        finally:
            os.umask(previous_umask)
            shutil.rmtree(root)


class SourceProvenanceTests(unittest.TestCase):
    def test_guest_uses_the_staged_official_asset_name(self):
        self.assertEqual(build_stage.ASSET, "opencode-darwin-arm64.zip")
        self.assertEqual(accept.ASSET, build_stage.ASSET)

    def test_source_replacement_blocks_manifest(self):
        with patch.object(build_stage, "source_digest", return_value=("edited", 2)), \
                patch.object(build_stage, "git", return_value="same"):
            with self.assertRaisesRegex(SystemExit, "source changed"):
                build_stage.verify_build_source("same", ("old", 2))

    def test_digest_includes_untracked_fixture_and_excludes_generated(self):
        with tempfile.TemporaryDirectory() as raw:
            root = Path(raw)
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            subprocess.run(["git", "-C", str(root), "config", "user.email", "probe@example.invalid"], check=True)
            subprocess.run(["git", "-C", str(root), "config", "user.name", "Probe"], check=True)
            (root / "tracked.txt").write_text("tracked\n")
            (root / "untracked.py").write_text("fixture\n")
            (root / ".build").mkdir()
            (root / ".build" / "binary").write_text("generated\n")
            (root / ".tart-ci-source.json").write_text("{}\n")
            subprocess.run(["git", "-C", str(root), "add", "tracked.txt"], check=True)
            subprocess.run(["git", "-C", str(root), "commit", "-qm", "test"], check=True)
            digest, count = source_digest(root)
            self.assertRegex(digest, r"^[0-9a-f]{64}$")
            self.assertEqual(count, 2)
            (root / "untracked.py").write_text("changed\n")
            changed, _ = source_digest(root)
            self.assertNotEqual(digest, changed)


class AppResourceTests(unittest.TestCase):
    """The guest must exercise the actual bytes shipped in the unsigned .app."""

    COMPANIONS = ("package.json", "index.mjs", "managed-provider.mjs", "provider-entry.mjs",
                  "managed-provider-ai.mjs", "managed-provider-ai.json",
                  "managed-provider-ai.LICENSE.txt")

    def stage(self, mutate=None):
        root = Path(tempfile.mkdtemp(prefix="oc242-resource-"))
        self.addCleanup(shutil.rmtree, root, True)
        resource = root / "resource"
        resource.mkdir()
        for name in self.COMPANIONS:
            (resource / name).write_text(name + "\n")
        if mutate:
            mutate(resource)
        digest, count = tree_digest(resource)
        manifest = {"resource": {"tree_sha256": digest, "file_count": count,
                                 "source": "source-resource", "app_source": "app-resource"}}
        return root, manifest

    def test_accepts_the_exact_staged_tree(self):
        root, manifest = self.stage()
        tree, count = accept.verify_staged_resource(manifest, root)
        self.assertEqual((tree, count), (manifest["resource"]["tree_sha256"],
                                         manifest["resource"]["file_count"]))

    def test_rejects_a_changed_byte(self):
        root, manifest = self.stage()
        (root / "resource" / "provider-entry.mjs").write_text("changed\n")
        with self.assertRaisesRegex(accept.Failed, "tree digest differs"):
            accept.verify_staged_resource(manifest, root)

    def test_rejects_a_missing_companion_file(self):
        root, manifest = self.stage()
        (root / "resource" / "managed-provider-ai.json").unlink()
        with self.assertRaisesRegex(accept.Failed, "missing managed-provider-ai.json"):
            accept.verify_staged_resource(manifest, root)

    def test_rejects_a_manifest_without_the_resource_digest(self):
        root, _ = self.stage()
        with self.assertRaisesRegex(accept.Failed, "missing the app resource tree digest"):
            accept.verify_staged_resource({}, root)

    def test_tree_digest_covers_names_and_bytes(self):
        root, manifest = self.stage()
        digest, count = tree_digest(root / "resource")
        self.assertEqual((digest, count), (manifest["resource"]["tree_sha256"],
                                           manifest["resource"]["file_count"]))
        (root / "resource" / "extra.mjs").write_text("extra\n")
        changed, changed_count = tree_digest(root / "resource")
        self.assertNotEqual(digest, changed)
        self.assertEqual(changed_count, count + 1)


class OverlayEnvTests(unittest.TestCase):
    def test_build_env_strips_import_overlays_and_exports_a_physical_tmpdir(self):
        raw = Path(tempfile.mkdtemp(prefix="oc242-tmp-"))
        canonical = Path(os.path.realpath(raw))
        self.addCleanup(shutil.rmtree, raw, True)
        link = Path(tempfile.mkdtemp(prefix="oc242-tmp-link-")) / "tmp"
        self.addCleanup(shutil.rmtree, link.parent, True)
        link.symlink_to(canonical, target_is_directory=True)
        with patch.dict(os.environ, {"NODE_PATH": "/overlay/node_modules",
                                     "NODE_OPTIONS": "--require overlay",
                                     "OPENCODE_CONFIG": "/caller/opencode.json"}, clear=False), \
                patch.object(build_stage.tempfile, "gettempdir", return_value=str(link)):
            env = build_stage.build_env()
        for key in ("NODE_PATH", "NODE_OPTIONS", "OPENCODE_CONFIG"):
            self.assertNotIn(key, env)
        # The build child must receive the real directory, not the symlink.
        self.assertEqual(env["TMPDIR"], str(canonical))
        self.assertFalse(Path(env["TMPDIR"]).is_symlink())

    def test_build_env_rejects_an_unavailable_tmpdir(self):
        missing = Path(tempfile.mkdtemp(prefix="oc242-tmp-missing-")) / "absent"
        self.addCleanup(shutil.rmtree, missing.parent, True)
        with patch.object(build_stage.tempfile, "gettempdir", return_value=str(missing)):
            with self.assertRaisesRegex(SystemExit, "physical TMPDIR is unavailable"):
                build_stage.build_env()

    def test_clean_child_env_rejects_node_path(self):
        with self.assertRaisesRegex(accept.Failed, "import overlay: NODE_PATH"):
            accept.clean_child_env({"PATH": "/usr/bin:/bin", "NODE_PATH": "/overlay"})
        clean = accept.clean_child_env({"PATH": "/usr/bin:/bin",
                                        "OPENCODE_CONFIG_DIR": "/private/opencode-config"})
        self.assertEqual(clean["OPENCODE_CONFIG_DIR"], "/private/opencode-config")


class PrivacyFixtureLayoutTests(unittest.TestCase):
    def fake_account_home(self):
        # Use a short path so the real run root leaves room for the derived
        # Darwin socket path, just as the guest account home does.
        base = Path("/private/tmp") if Path("/private/tmp").is_dir() else Path(tempfile.gettempdir())
        home = Path(os.path.realpath(tempfile.mkdtemp(prefix="", dir=str(base))))
        self.addCleanup(shutil.rmtree, home, True)
        for rel in ("Library", "Library/Application Support"):
            path = home / rel
            path.mkdir(parents=True, exist_ok=True)
            os.chmod(path, 0o700)
        os.chmod(home, 0o700)
        return home

    def test_run_root_is_a_private_leaf_below_the_account_container(self):
        home = self.fake_account_home()
        root, container, created = accept.create_fixture_root(home)
        self.assertEqual(container, home / "Library" / "Application Support" / "ModelRouter")
        self.assertEqual(root.parent, container)
        self.assertTrue(created)
        self.assertEqual(stat.S_IMODE(os.stat(root).st_mode), 0o700)
        self.assertFalse(root.is_symlink())
        self.assertIsNone(accept.privacy_state_layout_error(home, root / "core" / "state"))
        self.assertIsNone(
            accept.darwin_socket_path_error(accept.runtime_socket_path(root)))

    def test_tmpdir_fixture_path_fails_controllably(self):
        home = self.fake_account_home()
        wrong = Path(tempfile.mkdtemp(prefix="oc242-accept-"))
        self.addCleanup(shutil.rmtree, wrong, True)
        state = wrong / "core" / "state"
        self.assertEqual(accept.privacy_state_layout_error(home, state),
                         "privacy_state_outside_app_container")
        with self.assertRaisesRegex(accept.Failed, "privacy_state_outside_app_container"):
            accept.require_privacy_layout(home, state)

    def test_preexisting_container_permissions_are_not_changed(self):
        home = self.fake_account_home()
        container = accept.app_container(home)
        os.mkdir(container, 0o755)
        with self.assertRaisesRegex(accept.Failed, "application container is not private"):
            accept.prepare_fixture_container(home)
        self.assertEqual(stat.S_IMODE(os.stat(container).st_mode), 0o755)

    def test_darwin_runtime_socket_path_limit_is_enforced(self):
        self.assertIsNone(accept.darwin_socket_path_error(
            "/short/core/runtime/manager.sock"))
        too_long = "/private/tmp/" + "a" * 90 + "/core/runtime/manager.sock"
        self.assertEqual(accept.darwin_socket_path_error(too_long),
                         "runtime_socket_path_too_long")

    def test_privacy_readiness_only_accepts_available_document(self):
        ready = {
            "privacy_version": 2, "available": True, "error_code": "",
            "settings": {"model_enabled": False, "words": ["PRIVATE"]},
            "model": {"model_id": "astrlink-guard"},
        }
        self.assertIsNone(accept.privacy_readiness_problem(ready))
        for document, reason in (
            ({**ready, "available": False}, "privacy_unavailable"),
            ({**ready, "error_code": "privacy_configuration_unavailable"},
             "privacy_error_code"),
            ({**ready, "privacy_version": 3}, "privacy_status_invalid"),
            ({**ready, "settings": None}, "privacy_status_invalid"),
            ({**ready, "model": None}, "privacy_status_invalid"),
            (None, "privacy_status_invalid"),
        ):
            self.assertEqual(accept.privacy_readiness_problem(document), reason)

    def test_readiness_preflight_accepts_a_ready_document(self):
        ready = {
            "privacy_version": 2, "available": True, "error_code": "",
            "revision": "abc123",
            "settings": {"model_enabled": False},
            "model": {"model_id": "astrlink-guard"},
        }
        harness = accept.Harness()
        harness.control_token = "synthetic"
        harness.control_port = 1
        with patch.dict(accept.SUMMARY, {}, clear=False):
            with patch.object(harness, "privacy_document", return_value=ready):
                harness.assert_privacy_ready()
            self.assertTrue(accept.SUMMARY["privacy"]["ready"])
        with patch.dict(accept.SUMMARY, {}, clear=False):
            with patch.object(harness, "privacy_document",
                              return_value={**ready, "available": False}):
                with self.assertRaisesRegex(accept.Failed, "privacy_unavailable"):
                    harness.assert_privacy_ready()
            self.assertFalse(accept.SUMMARY["privacy"]["ready"])

    def test_safe_privacy_summary_exports_no_settings_values(self):
        ready = {
            "privacy_version": 2, "available": True, "error_code": "",
            "revision": "abc123",
            "settings": {"model_enabled": True, "words": ["PRIVATE-WORD"]},
            "model": {"model_id": "astrlink-guard"},
        }
        summary = accept.safe_privacy_summary(ready)
        self.assertEqual(set(summary), {
            "source", "privacy_version", "available", "error_code",
            "revision_sha256_16", "model_enabled", "model_id",
        })
        self.assertNotIn("PRIVATE-WORD", json.dumps(summary))

    def test_cleanup_removes_only_the_owned_run_root_and_created_container(self):
        home = self.fake_account_home()
        root, container, created = accept.create_fixture_root(home)
        harness = accept.Harness()
        harness.root = root
        harness.container = container
        harness.container_created = created
        with patch.object(harness, "verify_ports_closed", lambda errors: None):
            errors = harness.cleanup()
        self.assertEqual(errors, [])
        self.assertFalse(root.exists())
        self.assertFalse(container.exists())


if __name__ == "__main__":
    unittest.main()
