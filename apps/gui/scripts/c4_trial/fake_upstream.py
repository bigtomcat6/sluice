# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/
"""Two loopback SSE fakes. Only closed C7 thinking enums, never raw requests/keys."""
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import signal
import sys
import threading
import time


def cached_tokens(cache, prefix, model, now):
    previous = cache.get((prefix, model))
    cache[(prefix, model)] = now
    return 800 if previous is not None and now - previous <= 10 else 0


class ThinkingCapture:
    """One private line per distinct closed tuple, at most 2048 lines per run."""
    def __init__(self, home):
        import trial
        if home.name != 'home':
            raise trial.Unsafe('capture-home-invalid')
        trial.check_run(home.parent, trial.LAB)
        trial.private(home, True)
        path = home.parent / 'logs/c7-thinking.jsonl'
        logs = trial.private(path.parent, True)
        with trial.parent_handle(path) as parent:
            trial.same_file(logs, os.fstat(parent))
            self.fd = os.open(path.name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=parent)
        self.lock = threading.Lock()
        self.seen = set()
        self.failed = threading.Event()

    def record(self, port, body):
        if port not in (18921, 18922):
            return
        def enum(value, allowed):
            return next((v for v in allowed if isinstance(value, str) and value == v), 'other')
        def effort(value):
            return enum(value, ('low', 'medium', 'high', 'max', 'none'))
        thinking = 'absent'
        if 'thinking' in body:
            value = body['thinking']
            thinking = enum(value.get('type'), ('enabled', 'disabled')) if isinstance(value, dict) and set(value) == {'type'} else 'other'
        reasoning = 'absent'
        if 'reasoning' in body:
            value = body['reasoning']
            reasoning = 'other'
            if isinstance(value, dict):
                if set(value) == {'effort'}:
                    reasoning = effort(value['effort'])
                elif set(value) == {'enabled'} and type(value['enabled']) is bool:
                    reasoning = 'enabled' if value['enabled'] else 'disabled'
        model = 'small' if body.get('model') == 'fake-small' else 'big' if body.get('model') == 'big-upstream' else 'other'
        row = {'port': port, 'model': model, 'thinking': thinking,
               'effort': effort(body['reasoning_effort']) if 'reasoning_effort' in body else 'absent', 'reasoning': reasoning}
        key = tuple(row.values())
        with self.lock:
            if key in self.seen or len(self.seen) >= 2048 or self.failed.is_set():
                return
            try:
                data = (json.dumps(row, separators=(',', ':')) + '\n').encode('ascii')
                if os.write(self.fd, data) != len(data):
                    raise OSError()
                self.seen.add(key)
            except OSError:
                self.failed.set()  # Main exits with a closed failure, never the raw error.

    def close(self):
        os.close(self.fd)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

    def do_GET(self):
        if self.path != '/health':
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header('Content-Length', '2')
        self.end_headers()
        self.wfile.write(b'ok')

    def do_POST(self):
        self.connection.settimeout(4)
        try:
            length = int(self.headers.get('Content-Length', '0'))
            if self.path != '/v1/chat/completions' or not 0 < length <= 262144:
                raise ValueError()
            body = json.loads(self.rfile.read(length))
            model = body['model']
            if not isinstance(model, str) or not model or len(model) > 128 or body.get('stream') is not True:
                raise ValueError()
            # Stable synthetic first-message prefix; never stores or emits raw headers.
            prefix = hashlib.sha256((self.headers.get('Authorization', '') + '\0' +
                                     json.dumps(body['messages'][0], sort_keys=True)).encode()).hexdigest()
            with self.server.cache_lock:
                cached = cached_tokens(self.server.cache, prefix, model, time.monotonic())
                if len(self.server.cache) > 4096:
                    self.server.cache.clear()
        except (ValueError, KeyError, IndexError, TypeError, OSError):
            self.send_error(400, 'synthetic request required')
            return
        capture = getattr(self.server, 'thinking_capture', None)
        if capture is not None:
            capture.record(self.server.server_port, body)
            if capture.failed.is_set():
                self.send_error(503, 'synthetic diagnostics unavailable')
                return
        try:
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.send_header('Connection', 'close')
            self.end_headers()
            start = time.monotonic()

            def emit(choices, usage=None):
                event = {'id': 'chatcmpl-c4-synthetic', 'object': 'chat.completion.chunk',
                         'created': 1, 'model': model, 'choices': choices}
                if usage is not None:
                    event['usage'] = usage
                self.wfile.write(('data: ' + json.dumps(event) + '\n\n').encode())
                self.wfile.flush()

            # Three seconds leaves a genuine inflight window across two 1Hz intervals.
            for i in range(60):
                time.sleep(max(0, start + i * .05 - time.monotonic()))
                emit([{'index': 0, 'delta': {'content': ' word'}, 'finish_reason': None}])
            time.sleep(max(0, start + 3 - time.monotonic()))
            emit([{'index': 0, 'delta': {}, 'finish_reason': 'stop'}])
            emit([], {'prompt_tokens': 1000, 'completion_tokens': 60, 'total_tokens': 1060,
                      'prompt_tokens_details': {'cached_tokens': cached}})
            self.wfile.write(b'data: [DONE]\n\n')
            self.wfile.flush()
        except (OSError, TimeoutError):
            pass


def server(port):
    value = ThreadingHTTPServer(('127.0.0.1', port), Handler)
    value.daemon_threads = True
    value.cache = {}
    value.cache_lock = threading.Lock()
    return value


def main():
    import trial
    try:
        # Only the trial entrypoint reads its clean HOME; server(0) tests never do.
        capture = ThinkingCapture(Path(os.environ.get('HOME', '')))
    except (OSError, trial.Unsafe):
        print('C7 thinking-capture-unavailable', file=sys.stderr, flush=True)
        return 1
    stop = threading.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda *_: stop.set())
    servers = []
    threads = []
    try:
        for port in (18921, 18922):
            value = server(port)
            value.thinking_capture = capture
            servers.append(value)
            thread = threading.Thread(target=value.serve_forever)
            thread.start()
            threads.append(thread)
        print('C4 fake-ready ports=18921,18922', flush=True)
        while not stop.wait(.1):
            if capture.failed.is_set():
                break
    finally:
        for value in servers:
            value.shutdown()
            value.server_close()
        for thread in threads:
            thread.join()
        capture.close()
    if capture.failed.is_set():
        print('C7 thinking-capture-unavailable', file=sys.stderr, flush=True)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
