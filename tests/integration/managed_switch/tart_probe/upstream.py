#!/usr/bin/env python3
"""Guest-local fake OpenAI Responses upstreams for the managed-switch acceptance.

One process serves both the subscription origins (TLS on 127.0.0.1:443, mapped by
the guest /etc/hosts) and Core's API provider (plain HTTP on a private loopback
port).  It records only safe request metadata: host/path, authorization digest
kind, body digest, message markers found and SSE answer marker.  It never logs a
token, prompt text or response body.

The answer is derived from the highest `TURN-<n>` marker present in the request
body: `ANSWER-<n>`.  This lets the harness prove that each later request carries
all previous user and assistant markers (history continuity) without storing the
raw history.
"""

import argparse
import hashlib
import json
import os
import re
import socket
import ssl
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOG_PATH = None
LOG_LOCK = threading.Lock()
SEQ = 0
TOKENS = {}
MARKERS = []
TURNS = []
MARKER_RE = re.compile(r"TURN-(\d+)")
MESSAGE_TEXT_TYPES = {"input_text", "output_text", "text"}


def sha(value):
    if isinstance(value, str):
        value = value.encode("utf-8")
    return hashlib.sha256(value or b"").hexdigest()


def classify_message(item):
    """Return (role, text) for one user/assistant Responses input message."""
    if not isinstance(item, dict) or item.get("type") != "message":
        return None
    role = item.get("role")
    if role not in ("user", "assistant"):
        return None
    content = item.get("content")
    if isinstance(content, str):
        return role, content
    if not isinstance(content, list):
        return None
    texts = []
    for part in content:
        if (isinstance(part, dict) and part.get("type") in MESSAGE_TEXT_TYPES
                and isinstance(part.get("text"), str)):
            texts.append(part["text"])
    return role, "".join(texts)


def expected_history(number, turns=None):
    expected = []
    for turn in TURNS if turns is None else turns:
        if turn["number"] > number:
            break
        expected.append(("user", turn["prompt"]))
        if turn["number"] < number:
            expected.append(("assistant", "ANSWER-%d" % turn["number"]))
    return expected


def history_check(input_items, number, turns=None):
    """Compare only ordered user/assistant message content, never raw logging."""
    actual = []
    if isinstance(input_items, list):
        for item in input_items:
            message = classify_message(item)
            if message is not None:
                actual.append(message)
    expected = expected_history(number, turns)
    mismatch = None
    for index, (found, wanted) in enumerate(zip(actual, expected)):
        if found[0] != wanted[0] or found[1] != wanted[1]:
            mismatch = index
            break
    if mismatch is None and len(actual) != len(expected):
        mismatch = min(len(actual), len(expected))
    result = {
        "history_exact": mismatch is None,
        "history_message_count": len(actual),
        "history_expected_count": len(expected),
        "history_sequence_sha256": sha(json.dumps(actual, separators=(",", ":"))),
    }
    if mismatch is not None:
        result["history_first_mismatch_index"] = mismatch
        result["history_expected_roles"] = [role for role, _ in expected]
        result["history_actual_roles"] = [role for role, _ in actual]
    return result


def turn_from_messages(messages):
    prompts = {turn["prompt"]: turn["number"] for turn in TURNS}
    for role, text in reversed(messages):
        if role == "user" and text in prompts:
            return prompts[text]
    return 0


def token_kind(headers):
    value = headers.get("Authorization") or ""
    token = value[7:] if value.startswith("Bearer ") else value
    digest = sha(token) if token else ""
    for kind, expected in TOKENS.items():
        if expected and digest == expected:
            return kind
    return "unknown"


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "ManagedTartUpstream/1"
    sys_version = ""

    def log_message(self, fmt, *args):
        return

    def _read_body(self):
        if (self.headers.get("Transfer-Encoding") or "").lower().find("chunked") >= 0:
            parts = []
            while True:
                line = self.rfile.readline(65536)
                if not line:
                    break
                try:
                    size = int(line.split(b";", 1)[0].strip(), 16)
                except ValueError:
                    break
                if size == 0:
                    self.rfile.readline(65536)
                    break
                parts.append(self.rfile.read(size))
                self.rfile.read(2)
            return b"".join(parts)
        try:
            length = int(self.headers.get("Content-Length") or 0)
        except ValueError:
            length = 0
        return self.rfile.read(length) if length > 0 else b""

    def _record(self, body, server):
        global SEQ
        raw_text = body.decode("utf-8", "replace")
        found = sorted(set(m for m in MARKERS if m in raw_text))
        try:
            parsed = json.loads(raw_text) if raw_text else None
        except ValueError:
            parsed = None
        input_items = parsed.get("input") if isinstance(parsed, dict) else None
        messages = []
        if isinstance(input_items, list):
            for item in input_items:
                message = classify_message(item)
                if message is not None:
                    messages.append(message)
        turn = turn_from_messages(messages)
        if turn == 0:
            for match in MARKER_RE.finditer(raw_text):
                turn = max(turn, int(match.group(1)))
        history = history_check(input_items, turn) if turn > 0 else {
            "history_exact": False,
            "history_message_count": len(messages),
            "history_expected_count": 0,
            "history_sequence_sha256": sha(json.dumps(messages, separators=(",", ":"))),
        }
        record = {
            "ts": round(time.time(), 6),
            "seq": 0,
            "server": server,
            "client": self.client_address[0] if self.client_address else None,
            "host": self.headers.get("Host"),
            "path": self.path.split("?", 1)[0],
            "method": self.command,
            "content_type": self.headers.get("Content-Type"),
            "body_len": len(body),
            "body_sha256": sha(body),
            "message_count": len(messages),
            "turn": turn if turn > 0 else None,
            "markers_found": found,
            **history,
        }
        if isinstance(self.headers.get("Authorization"), str):
            record["authorization_kind"] = token_kind(self.headers)
            record["authorization_sha256_16"] = sha(self.headers.get("Authorization"))[:16]
        else:
            record["authorization_kind"] = "missing"
            record["authorization_sha256_16"] = None
        with LOG_LOCK:
            SEQ += 1
            record["seq"] = SEQ
            with open(LOG_PATH, "a", encoding="utf-8") as handle:
                handle.write(json.dumps(record, sort_keys=True) + "\n")
        return record, turn

    def _sse(self, model, turn):
        answer = "ANSWER-%d" % (turn if turn > 0 else 0)
        response_id = "resp_tart_%d_%d" % (os.getpid(), int(time.time() * 1000))
        message_id = "msg_tart_%d" % int(time.time() * 1000)
        item = {
            "type": "message",
            "id": message_id,
            "role": "assistant",
            "status": "completed",
            "content": [{"type": "output_text", "text": answer}],
        }
        events = [
            {"type": "response.created",
             "response": {"id": response_id, "model": model, "status": "in_progress"}},
            {"type": "response.output_item.added", "output_index": 0,
             "item": {"type": "message", "id": message_id, "role": "assistant"}},
            {"type": "response.output_text.delta", "item_id": message_id, "delta": answer},
            {"type": "response.output_text.done", "item_id": message_id, "text": answer},
            {"type": "response.output_item.done", "item": item},
            {"type": "response.completed",
             "response": {"id": response_id, "model": model, "status": "completed", "output": [item]}},
        ]
        body = "".join("data: " + json.dumps(event, separators=(",", ":")) + "\n\n" for event in events)
        # response.completed is the Responses terminal; [DONE] is Chat Completions framing.
        data = body.encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        self.wfile.flush()

    def do_POST(self):
        body = self._read_body()
        path = self.path.split("?", 1)[0]
        if not path.endswith("/responses"):
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        tls = isinstance(self.request, ssl.SSLSocket)
        server = "subscription" if tls else "api"
        record, turn = self._record(body, server)
        self._sse(record.get("host") or "managed-tart", turn)

    def do_GET(self):
        self.send_response(404)
        self.send_header("Content-Length", "0")
        self.end_headers()


class V4Server(ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True


def main():
    global LOG_PATH, TOKENS, MARKERS, TURNS
    parser = argparse.ArgumentParser()
    parser.add_argument("--serve", action="store_true")
    parser.add_argument("--cert")
    parser.add_argument("--key")
    parser.add_argument("--tls-port", type=int, default=443)
    parser.add_argument("--api-port", type=int, required=True)
    parser.add_argument("--log", required=True)
    parser.add_argument("--ready", required=True)
    parser.add_argument("--tokens", required=True)
    parser.add_argument("--markers", required=True)
    parser.add_argument("--turns", required=True)
    parser.add_argument("--uid", type=int)
    parser.add_argument("--gid", type=int)
    args = parser.parse_args()
    if not args.serve:
        return 2
    LOG_PATH = args.log
    TOKENS = json.loads(open(args.tokens, encoding="utf-8").read())
    MARKERS = json.loads(open(args.markers, encoding="utf-8").read())
    TURNS = json.loads(open(args.turns, encoding="utf-8").read())["turns"]
    open(LOG_PATH, "a", encoding="utf-8").close()

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(args.cert, args.key)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    tls = V4Server(("127.0.0.1", args.tls_port), Handler)
    tls.socket = context.wrap_socket(tls.socket, server_side=True)
    api = V4Server(("127.0.0.1", args.api_port), Handler)

    if os.getuid() == 0:
        if args.gid is not None:
            os.setgroups([])
            os.setgid(args.gid)
        if args.uid is not None:
            os.setuid(args.uid)
    for server in (tls, api):
        threading.Thread(target=server.serve_forever, daemon=True).start()
    ready = {
        "pid": os.getpid(),
        "uid": os.getuid(),
        "tls_port": args.tls_port,
        "api_port": args.api_port,
        "log": LOG_PATH,
    }
    with open(args.ready, "w", encoding="utf-8") as handle:
        json.dump(ready, handle, sort_keys=True)
        handle.write("\n")
        handle.flush()
        os.fsync(handle.fileno())
    while True:
        time.sleep(3600)


if __name__ == "__main__":
    sys.exit(main())
