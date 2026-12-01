# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/
"""Eight bounded synthetic sessions. No control-plane writes or provider URLs."""
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import signal
import sys
import threading
import time


def sessions(nonce):
    cohorts = [('build', 'new', 2), ('build', 'mixed', 3),
               ('build', 'continual', 2), ('build', 'idle', 15),
               ('implementer', 'mixed', 3), ('implementer', 'continual', 2),
               ('tester', 'new', 3), ('tester', 'mixed', 4)]
    return [{'link': link, 'cohort': cohort, 'delay': delay,
             'header': hashlib.sha256(f'{nonce}:{i}'.encode()).hexdigest(),
             'prefix': f'C4 synthetic cohort {i}'}
            for i, (link, cohort, delay) in enumerate(cohorts)]


def messages(session, continuation):
    result = [{'role': 'user', 'content': session['prefix']}]
    if continuation:
        result += [{'role': 'assistant', 'content': None, 'tool_calls': [
            {'id': 'c4_call', 'type': 'function', 'function': {'name': 'synthetic', 'arguments': '{}'}}]},
            {'role': 'tool', 'tool_call_id': 'c4_call', 'content': 'synthetic result'}]
    return result


def continuation(session, turn):
    if turn == 0:
        return False
    # 18 * (3s SSE + 2s idle) preserves the ~90s old-tool/new-turn bound.
    return ((session['cohort'] == 'continual' and turn % 18 != 0)
            or (session['cohort'] == 'idle' and turn % 4 != 0)
            or (session['cohort'] == 'mixed' and turn % 3 != 0))


def request_headers(session, token):
    return {'Content-Type': 'application/json', 'X-Router-Session': session['header'],
            'Authorization': 'Bearer ' + token}


class AcceptanceGate:
    """TEST ONLY: pause at request boundaries; keep the same eight literal IDs."""
    def __init__(self):
        self.lock = threading.RLock()
        self.mode = 'running'
        self.active = 0
        self.finished = 0

    def command(self, value):
        with self.lock:
            if value == 'pause':
                self.mode = 'pausing'
            elif value == 'prime' and self.status() == 'paused':
                self.mode = 'priming'
            elif value == 'continue' and self.mode == 'primed':
                self.mode = 'continuing'
            elif value == 'resume':
                self.mode = 'running'
            else:
                raise ValueError('acceptance-order')

    def status(self):
        with self.lock:
            return 'paused' if self.mode == 'pausing' and self.active == 0 else self.mode

    def take(self, session, now):
        with self.lock:
            forced = (session['link'] == 'build' and session['cohort'] == 'idle'
                      and (self.mode == 'priming' or self.mode == 'continuing' and now - self.finished >= 15))
            if self.mode != 'running' and not forced:
                return None
            if forced:
                self.mode = 'prime_active' if self.mode == 'priming' else 'continue_active'
            self.active += 1
            return forced

    def finish(self, success, now):
        with self.lock:
            self.active -= 1
            if self.mode in ('prime_active', 'continue_active'):
                self.mode = ('primed' if self.mode == 'prime_active' else 'continued') if success else 'failed'
                self.finished = now


def run_session(session, stop, ready, token, gate=None):
    turn = 0
    errors = 0
    while not stop.is_set():
        forced = False
        if gate is not None:
            forced = gate.take(session, time.monotonic())
            if forced is None:
                stop.wait(.1)
                continue
        success = False
        body = {'model': session['link'], 'stream': True, 'stream_options': {'include_usage': True},
                'messages': messages(session, forced or continuation(session, turn)), 'max_tokens': 60}
        conn = http.client.HTTPConnection('127.0.0.1', 18917, timeout=5)
        try:
            conn.request('POST', '/v1/chat/completions', json.dumps(body),
                         request_headers(session, token))
            response = conn.getresponse()
            # No redirects, no provider URL lookup, no unbounded response buffering.
            total = 0
            while True:
                chunk = response.read(4096)
                if not chunk:
                    break
                total += len(chunk)
                if total > 131072:
                    raise ValueError()
            if response.status != 200:
                raise ValueError()
            ready.set()
            success = True
            turn += 1
            errors = 0
        except (OSError, ValueError, http.client.HTTPException):
            errors += 1
            if errors == 1 or errors % 30 == 0:
                print(f"C4 workload unavailable link={session['link']} cohort={session['cohort']}", flush=True)
        finally:
            conn.close()
            if gate is not None:
                gate.finish(success, time.monotonic())
        # Test gate owns the forced 15s idle; no extra natural cohort delay.
        if not forced:
            stop.wait(min(10, 2 ** min(errors, 3)) if errors else session['delay'])


def main(root):
    import trial
    trial.check_run(root, trial.LAB)
    mode = os.environ.get('GUI_C4_ACCEPTANCE')
    if mode not in (None, 'workflow'):
        raise trial.Unsafe('workload-acceptance-mode')
    gate = AcceptanceGate() if mode == 'workflow' else None
    # This is ONLY the new run's generated data token, never the real Core token.
    trial.private(root / 'core', True)
    trial.private(root / 'core/state', True)
    token = trial.read_private(root / 'core/state/data-token', 44).strip()
    if not re.fullmatch(r'[A-Za-z0-9_-]{43}', token):
        raise trial.Unsafe('trial-data-token-invalid')
    stop = threading.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda *_: stop.set())
    ready = [threading.Event() for _ in range(8)]
    threads = [threading.Thread(target=run_session, args=(s, stop, event, token, gate))
               for s, event in zip(sessions(root.name.rsplit('_', 1)[1]), ready)]
    for thread in threads:
        thread.start()
    try:
        deadline = time.monotonic() + 20
        while not all(event.is_set() for event in ready):
            if stop.wait(.1):
                return
            if time.monotonic() > deadline:
                raise trial.Unsafe('workload-readiness')
        trial.write_private(root / 'workload.ready', '8\n')
        print('C4 workload-ready sessions=8', flush=True)
        if gate is None:
            stop.wait()
        else:
            previous_command, previous_status = 'resume', 'running'
            while not stop.wait(.1):
                command = trial.read_private(root / 'acceptance.command', 16)
                if command != previous_command:
                    gate.command(command)
                    previous_command = command
                status = gate.status()
                if status != previous_status:
                    trial.write_private(root / 'acceptance.status', status, replace=True)
                    previous_status = status
    finally:
        stop.set()
        for thread in threads:
            thread.join(timeout=7)
        if any(thread.is_alive() for thread in threads):
            raise trial.Unsafe('workload-join')


if __name__ == '__main__':
    main(Path(sys.argv[1]))
