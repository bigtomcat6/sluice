import { expect, test } from 'vitest';
import { readFileSync } from 'node:fs';
import { createManagedCoreController } from '../src/composables/useManagedCore';
import { decodeManagerSnapshot } from '../src/transport/manager';
const fixture = () => JSON.parse(readFileSync(new URL('./fixtures/managed-native/actual-native-manager-snapshot.json', import.meta.url), 'utf8'));
const wire = (name: string) => JSON.parse(readFileSync(new URL('../../../testdata/core-lifecycle/wire/' + name + '.json', import.meta.url), 'utf8'));
const flush = async () => {
    for (let i = 0; i < 20; i++)
        await Promise.resolve();
};
function setup() {
    let now = 0, seq = 1, receive!: (v: any) => void, invalid!: () => void;
    const calls: {
        command: string;
        args?: any;
    }[] = [];
    const timers = new Map<number, {
        fn: () => void;
        at: number;
    }>();
    let key = 0;
    const raw = fixture();
    let statusHook: (() => Promise<unknown>) | undefined, actionHook: ((args: any) => Promise<unknown>) | undefined;
    let source: unknown = '/Applications/应用 新版.app';
    let removed = 0;
    const observation = () => {
        raw.native_seam.sequence = String(seq++);
        return structuredClone(raw);
    };
    const c = createManagedCoreController({ now: () => now, setTimer: (fn, ms) => {
            timers.set(++key, { fn, at: now + ms });
            return key as any;
        }, clearTimer: (id: any) => {
            timers.delete(id);
        }, invoke: async (command, args) => {
            calls.push({ command, args });
            if (command === 'settings_inspect')
                return { app_source: source };
            if (command === 'manager_status')
                return statusHook ? statusHook() : observation();
            if (actionHook)
                return actionHook(args);
            const b = (args!.action as any).request_id;
            const action = (args!.action as any).command;
            if (['stop', 'restart_now'].includes(action.action) && action.confirmed_inflight !== true || action.action === 'schedule_idle_restart' && !action.expected_core)
                return { v: 1, id: b, result: null, error: { code: 'invalid_request' } };
            return { v: 1, id: b, result: { kind: 'accepted', operation_id: b, accepted_revision: raw.status.revision }, error: null };
        }, listen: async (fn, onInvalid) => {
            receive = fn;
            invalid = onInvalid!;
            return () => {
                removed++;
            };
        }, reconnect: () => {
        } });
    return { c, calls, raw, observation, event: () => receive(decodeManagerSnapshot(observation())), deliver: (s: any) => receive(decodeManagerSnapshot(s)), invalid: () => invalid(), advance: async (n: number) => {
            now = n;
            for (const [id, t] of [...timers])
                if (t.at <= now) {
                    timers.delete(id);
                    t.fn();
                }
            await flush();
        }, setNow: (n: number) => now = n, statusHook: (h: () => Promise<unknown>) => statusHook = h, actionHook: (h: (args: any) => Promise<unknown>) => actionHook = h, source: (v: unknown) => source = v, removed: () => removed, actions: () => calls.filter(v => v.command === 'manager_action') };
}
test('only awaited status grants request-start lease; events never renew; expiry only revokes', async () => {
    const x = setup();
    await x.c.connect();
    expect(x.c.compatibilityPolicy()?.kind).toBe('verified_contract');
    const count = x.calls.length;
    x.setNow(500);
    x.event();
    await flush();
    expect(x.calls.length).toBe(count);
    await x.advance(3000);
    expect(x.c.compatibilityPolicy()).toBeNull();
    expect(x.actions()).toHaveLength(0);
    x.c.disconnect();
});
test('full native binding changes invalidate even if public build is unchanged; stable renewal does not churn', async () => {
    const x = setup();
    await x.c.connect();
    const g = x.c.generation.value;
    x.setNow(1100);
    x.event();
    await flush();
    expect(x.c.generation.value).toBe(g);
    x.raw.status.core.build.code_sha256 = 'd'.repeat(64);
    x.setNow(1200);
    x.event();
    expect(x.c.generation.value).toBeGreaterThan(g);
    expect(x.c.compatibilityPolicy()).toBeNull();
    x.c.disconnect();
});
test('production prepare captures native inspection source and identified WebCrypto ID', async () => {
    const x = setup();
    await x.c.connect();
    await x.c.prepare();
    const a = x.actions()[0].args.action;
    expect(a.request_id).toMatch(/^[0-9a-f]{32}$/);
    expect(a.command.source_app).toBe('/Applications/应用 新版.app');
    x.c.disconnect();
});
test('missing/null/malformed source metadata never prepares or guesses selected router', async () => {
    for (const source of [undefined, null, 42, 'relative.app', '/x/../Other.app']) {
        const x = setup();
        x.source(source);
        await x.c.connect();
        await expect(x.c.prepare()).rejects.toBeDefined();
        expect(x.actions()).toHaveLength(0);
        x.c.disconnect();
    }
});
test('late awaited query cannot renew behind newer event or after 3000ms request budget', async () => {
    for (const later of [false, true]) {
        const x = setup();
        let resolve!: (v: any) => void;
        const initial = x.observation();
        x.statusHook(() => new Promise(r => resolve = r));
        const start = x.c.connect();
        await flush();
        if (later) {
            x.setNow(500);
            x.event();
        }
        else
            x.setNow(3000);
        resolve(initial);
        await start;
        expect(x.c.compatibilityPolicy()).toBeNull();
        x.c.disconnect();
    }
});
test('heartbeat storm has one in-flight query and at most one start per second', async () => {
    const x = setup();
    await x.c.connect();
    let resolve!: (v: any) => void;
    x.statusHook(() => new Promise(r => resolve = r));
    x.setNow(1000);
    for (let i = 0; i < 30; i++)
        x.event();
    await flush();
    expect(x.calls.filter(v => v.command === 'manager_status')).toHaveLength(2);
    resolve(x.observation());
    await flush();
    for (let i = 0; i < 30; i++)
        x.event();
    await flush();
    expect(x.calls.filter(v => v.command === 'manager_status')).toHaveLength(2);
    x.c.disconnect();
});
test('native epoch retires old callbacks; invalid wire and null/disconnect revoke', async () => {
    const x = setup();
    await x.c.connect();
    const old = x.observation();
    x.raw.native_seam.epoch = 'b'.repeat(32);
    x.event();
    expect(x.c.compatibilityPolicy()).toBeNull();
    x.deliver(old);
    expect(x.c.snapshot.value?.native_seam?.epoch).toBe('b'.repeat(32));
    x.invalid();
    expect(x.c.snapshot.value).toBeNull();
    x.c.disconnect();
});
test('force is explicitly captured, consumed once, immutable and never timer authorized/retried', async () => {
    const x = setup();
    x.raw.status = wire('status-manual-stop').result.status;
    await x.c.connect();
    const target = x.c.captureForce()!;
    expect(target.expected_revision).toBe('9007199254740993');
    let resolve!: (v: any) => void;
    x.actionHook(() => new Promise(r => resolve = r));
    const first = x.c.forceStop(target);
    await x.c.forceStop(target);
    expect(x.actions()).toHaveLength(1);
    const a = x.actions()[0].args.action;
    expect(a.command.target).toEqual(target);
    expect(a.request_id).not.toBe(target.stop_operation_id);
    resolve({ code: 'io' });
    await first;
    await x.advance(40000);
    expect(x.actions()).toHaveLength(1);
    expect(x.c.captureForce()).toBeNull();
    x.c.disconnect();
});
test('fresh manager revalidated eligible requires a new explicit force confirmation after failed IO', async () => {
    const x = setup();
    x.raw.status = wire('status-manual-stop').result.status;
    await x.c.connect();
    const first = x.c.captureForce()!;
    x.actionHook(async () => {
        throw { code: 'io' };
    });
    await x.c.forceStop(first);
    x.raw.status = wire('status-force-revalidated-eligible').result.status;
    x.raw.status.recent_commands[0].id = x.actions()[0].args.action.request_id;
    x.setNow(500);
    x.event();
    expect(x.actions()).toHaveLength(1);
    await x.c.forceStop(first);
    expect(x.actions()).toHaveLength(1);
    const next = x.c.captureForce()!;
    await x.c.forceStop(next);
    expect(x.actions()).toHaveLength(2);
    expect(x.actions()[0].args.action.request_id).not.toBe(x.actions()[1].args.action.request_id);
    x.c.disconnect();
});
test('cached eligible disconnected wrapper is display only; no timer or raw state grants force', async () => {
    for (const connected of [false, true]) {
        const x = setup();
        x.raw.status = wire('status-manual-stop').result.status;
        x.raw.connected = connected;
        x.raw.core.connected = connected;
        if (!connected)
            x.raw.core.kind = 'unknown';
        x.raw.native_seam.compatibility = null;
        if (connected)
            x.raw.status.manual_stop.force = { kind: 'blocked', code: 'core_force_early' };
        await x.c.connect();
        await x.advance(40000);
        expect(x.c.captureForce()).toBeNull();
        expect(x.actions()).toHaveLength(0);
        x.c.disconnect();
    }
});
test('cancel freezes job operation ID, never retargets replacement; unmount does not cancel work', async () => {
    const x = setup();
    x.raw.status.job = { operation_id: 'a'.repeat(32), kind: 'idle_restart', state: 'waiting_idle', result_code: null };
    await x.c.connect();
    await x.c.cancel('a'.repeat(32));
    expect(x.actions()[0].args.action.command.operation_id).toBe('a'.repeat(32));
    x.raw.status.job.operation_id = 'b'.repeat(32);
    x.event();
    await x.c.cancel('a'.repeat(32));
    expect(x.actions()).toHaveLength(1);
    x.c.disconnect();
    expect(x.removed()).toBe(1);
    expect(x.actions()).toHaveLength(1);
});
test('lost ACK reconciles only original B receipt; missing receipt stays unknown with no replay', async () => {
    const x = setup();
    await x.c.connect();
    x.actionHook(async () => {
        throw new Error('private arbitrary reject');
    });
    await x.c.setAuto(true);
    const b = x.actions()[0].args.action.request_id;
    expect(x.c.uncertain.value).toMatchObject({ invocationId: b, operationId: b, state: 'unknown' });
    x.setNow(1100);
    x.event();
    await flush();
    expect(x.c.uncertain.value?.state).toBe('unknown');
    x.raw.status.recent_commands = [{ id: b, request_digest: 'a'.repeat(64), accepted_revision: x.raw.status.revision, state: 'completed', result_code: '' }];
    x.setNow(1200);
    x.event();
    expect(x.c.uncertain.value?.state).toBe('completed');
    expect(x.actions()).toHaveLength(1);
    x.c.disconnect();
});
test('learned A with frozen query Q remains failure for local B and never submits/rebases B', async () => {
    const x = setup();
    await x.c.connect();
    const r = wire('revision-conflict');
    r.id = '3'.repeat(32);
    x.actionHook(async () => {
        throw { code: 'revision_conflict', request_id: '2'.repeat(32), frozen_reply: r, current_status: r.error.current_status };
    });
    await x.c.setAuto(true);
    expect(x.c.uncertain.value).toMatchObject({ operationId: '2'.repeat(32), state: 'unknown' });
    expect(x.c.uncertain.value?.invocationId).toBe(x.actions()[0].args.action.request_id);
    expect(x.c.message.value).toBe('revision_conflict');
    expect(x.c.uncertain.value?.error?.current_status?.revision).toBe('9007199254740993');
    x.raw.status.recent_commands = [{ id: '3'.repeat(32), request_digest: 'a'.repeat(64), accepted_revision: x.raw.status.revision, state: 'failed', result_code: 'io' }];
    x.setNow(500);
    x.event();
    expect(x.c.uncertain.value?.state).toBe('unknown');
    x.raw.status.recent_commands = [{ id: '2'.repeat(32), request_digest: 'a'.repeat(64), accepted_revision: x.raw.status.revision, state: 'accepted', result_code: '' }];
    x.setNow(600);
    x.event();
    expect(x.c.uncertain.value?.state).toBe('accepted');
    expect(x.actions()).toHaveLength(1);
    x.c.disconnect();
});
test('newer disconnected observation with lower cached revision cannot reauthorize cached force', async () => {
    const x = setup();
    x.raw.status = wire('status-manual-stop').result.status;
    await x.c.connect();
    expect(x.c.captureForce()).not.toBeNull();
    x.raw.status.revision = '1';
    x.raw.connected = false;
    x.raw.core.connected = false;
    x.raw.core.kind = 'unknown';
    x.raw.native_seam.compatibility = null;
    x.event();
    expect(x.c.captureForce()).toBeNull();
    expect(x.c.canForce.value).toBe(false);
    x.c.disconnect();
});
test('eligible without the original force terminal receipt never reopens an unknown/pending attempt', async () => {
    const x = setup();
    x.raw.status = wire('status-manual-stop').result.status;
    await x.c.connect();
    x.actionHook(async () => {
        throw { code: 'io' };
    });
    await x.c.forceStop(x.c.captureForce()!);
    const id = x.actions()[0].args.action.request_id;
    x.raw.status.revision = '9007199254740999';
    x.setNow(500);
    x.event();
    expect(x.c.captureForce()).toBeNull();
    x.raw.status.recent_commands = [{ id, request_digest: 'a'.repeat(64), accepted_revision: '9007199254740994', state: 'accepted', result_code: '' }];
    x.setNow(600);
    x.event();
    expect(x.c.captureForce()).toBeNull();
    expect(x.actions()).toHaveLength(1);
    x.c.disconnect();
});
test('modern restart uses registered running A even when a same-version different-bytes GUI candidate B is prepared', async () => {
    const x = setup();
    const nextBuild = { ...x.raw.status.core.build, binary_sha256: 'd'.repeat(64), build_id: 'a'.repeat(40) + '-' + 'd'.repeat(64) };
    x.raw.status.candidate = { candidate_id: 'candidate-B', build: nextBuild, source_build_id: nextBuild.build_id, state: 'prepared' };
    await x.c.connect();
    await x.c.restart(2);
    expect(x.actions()[0].args.action.command.candidate_id).toBe('candidate-1');
    await x.c.updateNow('candidate-B', 2);
    expect(x.actions()[1].args.action.command.candidate_id).toBe('candidate-B');
    x.c.disconnect();
});
test('turning off auto policy during a waiting reservation never cancels that job', async () => {
    const x = setup();
    x.raw.status.job = { operation_id: 'a'.repeat(32), kind: 'idle_restart', state: 'waiting_idle', result_code: null };
    await x.c.connect();
    await x.c.setAuto(false);
    expect(x.actions()).toHaveLength(1);
    expect(x.actions()[0].args.action.command).toMatchObject({ action: 'set_auto_policy', enabled: false });
    x.c.disconnect();
});
test.each([null, 0, 2])('confirmed manual count %s crosses actual unconditional Go consent boundary', async (count) => {
    const x = setup();
    await x.c.connect();
    await x.c.stop(count);
    expect(x.c.message.value).toBe('');
    expect(x.actions()[0].args.action.command.confirmed_inflight).toBe(true);
    x.c.disconnect();
});
test.each([3000, 4500])('expired awaited eligible response at %sms is display-only, then a fresh event can authorize', async (age) => {
    const x = setup();
    x.raw.status = wire('status-force-early').result.status;
    await x.c.connect();
    let resolve!: (v: unknown) => void;
    x.statusHook(() => new Promise(r => resolve = r));
    x.setNow(1000);
    x.event();
    await flush();
    x.setNow(1000 + age - 100);
    x.event(); // independently fresh but ineligible old facts
    const revision = x.raw.status.revision;
    x.raw.status = wire('status-manual-stop').result.status;
    x.raw.status.revision = (BigInt(revision) + 1n).toString();
    x.setNow(1000 + age);
    resolve(x.observation());
    await flush();
    expect(x.c.status.value?.manual_stop?.force.kind).toBe('eligible');
    expect(x.c.captureForce()).toBeNull();
    expect(x.c.canForce.value).toBe(false);
    x.setNow(1100 + age);
    x.event();
    expect(x.c.captureForce()).not.toBeNull();
    expect(x.actions()).toHaveLength(0);
    x.c.disconnect();
});
test('schedule freezes expected identity with revision/candidate/replacement from one observation', async () => {
    const x = setup();
    x.raw.status.candidate = { candidate_id: 'candidate-B', build: { ...x.raw.status.core.build }, source_build_id: 'source', state: 'prepared' };
    x.raw.status.job = { operation_id: 'a'.repeat(32), kind: 'idle_restart', state: 'waiting_idle', result_code: null };
    await x.c.connect();
    let finish!: (v: any) => void;
    x.actionHook(() => new Promise(r => finish = r));
    const pending = x.c.schedule('candidate-B');
    const request = x.actions()[0].args.action;
    expect(request.command.expected_core).toEqual({ pid: 123, started_at: 1700000000000 });
    x.raw.status.core.identity = { pid: 456, started_at: 1700000000001 };
    x.raw.native_seam.compatibility = null;
    x.event();
    expect(request.command.expected_core.pid).toBe(123);
    expect(request.command.replace_operation_id).toBe('a'.repeat(32));
    finish({ v: 1, id: request.request_id, result: { kind: 'accepted', operation_id: request.request_id, accepted_revision: request.command.expected_revision }, error: null });
    await pending;
    x.c.disconnect();
});
test.each(['completed', 'failed', 'restored', 'cancelled'])('terminal %s history schedules a new waiting job instead of reusing a no-op ID', async (state) => {
    const x = setup();
    x.raw.status.candidate = { candidate_id: 'candidate-B', build: { ...x.raw.status.core.build }, source_build_id: 'source', state: 'prepared' };
    x.raw.status.job = { operation_id: 'a'.repeat(32), kind: 'idle_restart', state, result_code: null };
    await x.c.connect();
    x.actionHook(async (args) => {
        const { command, request_id } = args.action;
        if (!command.expected_core)
            return { v: 1, id: request_id, result: null, error: { code: 'invalid_request' } };
        // Owning reducer: same terminal operation ID is a no-op; a new schedule
        // allocates a job ID distinct from the command receipt B.
        const operation = command.replace_operation_id ?? '9'.repeat(32);
        if (operation !== x.raw.status.job.operation_id)
            x.raw.status.job = { operation_id: operation, kind: 'idle_restart', state: 'waiting_idle', result_code: null };
        return { v: 1, id: request_id, result: { kind: 'accepted', operation_id: request_id, accepted_revision: x.raw.status.revision }, error: null };
    });
    await x.c.schedule('candidate-B');
    expect(x.raw.status.job.state).toBe('waiting_idle');
    expect(x.raw.status.job.operation_id).not.toBe('a'.repeat(32));
    expect(x.raw.status.job.operation_id).not.toBe(x.actions()[0].args.action.request_id);
    x.c.disconnect();
});
test.each([null, 0])('explicitly confirmed restart/update count %s sends true consent on distinct actions', async (count) => {
    for (const method of ['restart', 'update'] as const) {
        const x = setup();
        x.raw.status.candidate = { candidate_id: 'candidate-B', build: { ...x.raw.status.core.build }, source_build_id: 'source', state: 'prepared' };
        await x.c.connect();
        await (method === 'restart' ? x.c.restart(count) : x.c.updateNow('candidate-B', count));
        expect(x.c.message.value).toBe('');
        expect(x.actions()[0].args.action.command.confirmed_inflight).toBe(true);
        x.c.disconnect();
    }
});
test.each(['absent', 'unverified'])('schedule rejects %s identity facts without any mutation', async (state) => {
    const x = setup();
    x.raw.status.core = { state, identity: null, build: null };
    x.raw.native_seam.compatibility = null;
    x.raw.status.candidate = { candidate_id: 'candidate-B', build: { ...fixture().status.core.build }, source_build_id: 'source', state: 'prepared' };
    await x.c.connect();
    await expect(x.c.schedule('candidate-B')).rejects.toBeDefined();
    expect(x.actions()).toHaveLength(0);
    x.c.disconnect();
});
