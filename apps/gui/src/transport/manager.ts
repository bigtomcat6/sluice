import { invoke } from '@tauri-apps/api/core';
import { listen } from '@tauri-apps/api/event';
import type { CoreState, ForceStopTarget } from './core';
import type { SettingsInvoke } from './settings';
import { nativeCodes } from './safe-code';
export interface Identity {
    pid: number;
    started_at: number;
}
export interface NativeBuild {
    version: string;
    commit: string;
    code_sha256: string;
    binary_sha256: string;
    build_id: string;
}
export interface ManagerStatus {
    revision: string;
    manager_build: NativeBuild;
    core: {
        state: 'absent' | 'verified' | 'unverified';
        identity: Identity | null;
        build: NativeBuild | null;
    };
    launch_target: {
        config_path: string;
        state_dir: string;
        source: string;
        candidate_id: string;
    } | null;
    candidate: {
        candidate_id: string;
        build: NativeBuild;
        source_build_id: string;
        state: string;
    } | null;
    job: {
        operation_id: string;
        kind: string;
        state: string;
        result_code: string | null;
    } | null;
    recent_commands: {
        id: string;
        request_digest: string;
        accepted_revision: string;
        state: string;
        result_code: string;
    }[];
    auto_policy: {
        enabled: boolean;
    };
    skipped_candidates: string[];
    manual_stop: {
        operation_id: string;
        core: Identity;
        stop_elapsed_ms: number | null;
        force: {
            kind: 'eligible' | 'blocked';
            code?: string;
        };
    } | null;
}
export interface ContractProof {
    kind: 'verified_contract';
    identity: Identity;
    build: {
        version: string;
        commit: string;
    };
    control_contract: {
        snapshot: 'snapshot-v3-configured-v1';
        configuration: 'configuration-v3-v1';
    };
}
export interface ManagerSnapshot {
    connected: boolean;
    status: ManagerStatus | null;
    core: CoreState;
    code: string | null;
    native_seam: {
        version: 1;
        epoch: string;
        sequence: string;
        compatibility: ContractProof | null;
    } | null;
}
export interface ManagerReply {
    v: 1;
    id: string;
    result: {
        kind: 'accepted';
        operation_id: string;
        accepted_revision: string;
    } | {
        kind: 'status';
        status: ManagerStatus;
    } | {
        kind: 'hello';
        manager_build: NativeBuild;
        manager_ipc: {
            major: number;
            minor: number;
        };
        capabilities: string[];
    } | null;
    error: {
        code: string;
        current_status?: ManagerStatus;
    } | null;
}
export interface ManagerError {
    code: string;
    request_id?: string;
    current_status?: ManagerStatus;
    frozen_reply?: ManagerReply;
}
export type ManagerAction = {
    action: 'prepare_candidate';
    expected_revision: string;
    source_app: string;
} | {
    action: 'start';
    expected_revision: string;
    candidate_id: string;
} | {
    action: 'stop';
    expected_revision: string;
    expected_core: Identity;
    confirmed_inflight: boolean;
} | {
    action: 'force_stop';
    target: ForceStopTarget;
} | {
    action: 'restart_now';
    expected_revision: string;
    expected_core: Identity;
    candidate_id: string;
    confirmed_inflight: boolean;
} | {
    action: 'schedule_idle_restart';
    expected_revision: string;
    expected_core: Identity;
    candidate_id: string;
    replace_operation_id: string | null;
} | {
    action: 'cancel_idle_restart';
    expected_revision: string;
    operation_id: string;
} | {
    action: 'set_auto_policy';
    expected_revision: string;
    enabled: boolean;
};
export class ManagerWireError extends Error {
    readonly code = 'protocol';
    constructor() {
        super('protocol');
    }
}
const fail = (): never => {
    throw new ManagerWireError();
};
function obj(v: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
    if (!v || typeof v !== 'object' || Array.isArray(v))
        return fail();
    const o = v as Record<string, unknown>;
    if (required.some(k => !Object.hasOwn(o, k)) || Object.keys(o).some(k => !required.includes(k) && !optional.includes(k)))
        return fail();
    return o;
}
function str(v: unknown, max = 128, empty = false): string {
    if (typeof v !== 'string' || !v.isWellFormed() || (!empty && !v) || new TextEncoder().encode(v).length > max || /[\u0000-\u001f\u007f-\u009f]/.test(v))
        return fail();
    return v;
}
function num(v: unknown, min = 0, max = Number.MAX_SAFE_INTEGER): number {
    if (typeof v !== 'number' || !Number.isSafeInteger(v) || v < min || v > max)
        return fail();
    return v;
}
function bool(v: unknown): boolean {
    return typeof v === 'boolean' ? v : fail();
}
function one<T extends string>(v: unknown, values: readonly T[]): T {
    return values.includes(v as T) ? v as T : fail();
}
function list<T>(v: unknown, decode: (v: unknown) => T, cap = 4096): T[] {
    return Array.isArray(v) && v.length <= cap ? v.map(decode) : fail();
}
function nullable<T>(v: unknown, decode: (v: unknown) => T): T | null {
    return v === null ? null : decode(v);
}
export function operationId(v: unknown): string {
    const s = str(v, 32);
    return /^[0-9a-f]{32}$/.test(s) ? s : fail();
}
export function revision(v: unknown): string {
    const s = str(v, 20);
    return /^(0|[1-9][0-9]*)$/.test(s) && BigInt(s) <= 18446744073709551615n ? s : fail();
}
const hash = (v: unknown) => {
    const s = str(v, 64);
    return /^[0-9a-f]{64}$/.test(s) ? s : fail();
};
const token = (v: unknown) => {
    const s = str(v);
    return /^[a-z0-9._+-]+$/.test(s) ? s : fail();
};
export function decodeIdentity(v: unknown): Identity {
    const o = obj(v, ['pid', 'started_at']);
    return { pid: num(o.pid, 1, 4294967295), started_at: num(o.started_at, 1) };
}
function build(v: unknown): NativeBuild {
    const o = obj(v, ['version', 'commit', 'code_sha256', 'binary_sha256', 'build_id']);
    const b = { version: str(o.version), commit: str(o.commit, 40, true), code_sha256: hash(o.code_sha256), binary_sha256: hash(o.binary_sha256), build_id: str(o.build_id, 256) };
    if (b.build_id.startsWith('custom-') ? b.build_id !== 'custom-' + b.binary_sha256 || b.commit !== '' && !/^[0-9a-f]{40}$/.test(b.commit) : !/^[0-9a-f]{40}$/.test(b.commit) || b.build_id !== b.commit + '-' + b.binary_sha256)
        fail();
    return b;
}
const errors = ['invalid_request', 'request_id_conflict', 'revision_conflict', 'core_identity_unverified', 'core_identity_mismatch', 'transaction_busy', 'core_stop_not_current', 'core_not_owned', 'core_stop_unverified', 'core_force_early', 'core_force_already_requested', 'io', 'unsupported'] as const;
const blocked = ['core_not_owned', 'core_stop_unverified', 'core_force_early', 'core_force_already_requested', 'core_identity_unverified', 'core_identity_mismatch', 'transaction_busy', 'io'] as const;
function force(v: unknown): {
    kind: 'eligible' | 'blocked';
    code?: string;
} {
    const o = obj(v, ['kind'], ['code']);
    const kind = one(o.kind, ['eligible', 'blocked'] as const);
    if (kind === 'eligible') {
        if (o.code !== undefined && o.code !== '')
            fail();
        return { kind, ...(o.code === undefined ? {} : { code: '' }) };
    }
    return { kind, code: one(o.code, blocked) };
}
export function decodeManagerStatus(v: unknown): ManagerStatus {
    const o = obj(v, ['revision', 'manager_build', 'core', 'launch_target', 'candidate', 'job', 'recent_commands', 'auto_policy', 'skipped_candidates', 'manual_stop']);
    const c = obj(o.core, ['state', 'identity', 'build']);
    const core = { state: one(c.state, ['absent', 'verified', 'unverified'] as const), identity: nullable(c.identity, decodeIdentity), build: nullable(c.build, build) };
    if (core.state === 'absent' && (core.identity !== null || core.build !== null) || core.state === 'verified' && (!core.identity || !core.build) || core.state === 'unverified' && core.build !== null)
        fail();
    return { revision: revision(o.revision), manager_build: build(o.manager_build), core,
        launch_target: nullable(o.launch_target, v => {
            const t = obj(v, ['config_path', 'state_dir', 'source', 'candidate_id']);
            const p = str(t.config_path, 4096), s = str(t.state_dir, 4096);
            if (!p.startsWith('/') || !s.startsWith('/'))
                fail();
            return { config_path: p, state_dir: s, source: str(t.source, 256), candidate_id: str(t.candidate_id, 256) };
        }),
        candidate: nullable(o.candidate, v => {
            const c = obj(v, ['candidate_id', 'build', 'source_build_id', 'state']);
            return { candidate_id: str(c.candidate_id, 256), build: build(c.build), source_build_id: str(c.source_build_id, 256), state: one(c.state, ['prepared', 'verified', 'stale']) };
        }),
        job: nullable(o.job, v => {
            const j = obj(v, ['operation_id', 'kind', 'state', 'result_code']);
            return { operation_id: operationId(j.operation_id), kind: token(j.kind), state: one(j.state, ['waiting_idle', 'stop_requested', 'starting', 'verifying', 'completed', 'failed', 'restoring', 'restored', 'cancelled']), result_code: nullable(j.result_code, token) };
        }),
        recent_commands: list(o.recent_commands, v => {
            const r = obj(v, ['id', 'request_digest', 'accepted_revision', 'state', 'result_code']);
            return { id: operationId(r.id), request_digest: hash(r.request_digest), accepted_revision: revision(r.accepted_revision), state: one(r.state, ['accepted', 'completed', 'failed']), result_code: r.result_code === '' ? '' : token(r.result_code) };
        }, 32),
        auto_policy: { enabled: bool(obj(o.auto_policy, ['enabled']).enabled) }, skipped_candidates: list(o.skipped_candidates, v => str(v, 256), 256),
        manual_stop: nullable(o.manual_stop, v => {
            const m = obj(v, ['operation_id', 'core', 'stop_elapsed_ms', 'force']);
            return { operation_id: operationId(m.operation_id), core: decodeIdentity(m.core), stop_elapsed_ms: nullable(m.stop_elapsed_ms, num), force: force(m.force) };
        }) };
}
export function decodeCoreState(v: unknown, legacy = false): CoreState {
    const o = obj(v, ['revision', 'connected', 'kind', 'elapsed_ms', 'stop_elapsed_ms', 'code', 'signal', 'quit_requested', 'quit_confirmed', ...(legacy ? [] : ['owned_pid'])], legacy ? ['owned_pid'] : []);
    return { revision: revision(o.revision), connected: bool(o.connected), kind: one(o.kind, ['none', 'running', 'stopping', 'exited', 'unknown']), elapsed_ms: num(o.elapsed_ms), stop_elapsed_ms: num(o.stop_elapsed_ms), code: nullable(o.code, v => num(v, -2147483648, 2147483647)), signal: nullable(o.signal, v => num(v, -2147483648, 2147483647)), quit_requested: bool(o.quit_requested), quit_confirmed: bool(o.quit_confirmed), ...(o.owned_pid === undefined ? {} : { owned_pid: nullable(o.owned_pid, v => num(v, 1, 4294967295)) }) };
}
export function decodeManagerSnapshot(v: unknown): ManagerSnapshot {
    const raw = obj(v, ['connected', 'status', 'core', 'code'], ['native_seam']);
    const status = nullable(raw.status, decodeManagerStatus);
    const connected = bool(raw.connected);
    const legacy = !Object.hasOwn(raw, 'native_seam');
    const core = decodeCoreState(raw.core, legacy);
    let seam: ManagerSnapshot['native_seam'] = null;
    if (!legacy) {
        const s = obj(raw.native_seam, ['version', 'epoch', 'sequence', 'compatibility']);
        if (s.version !== 1)
            fail();
        const proof = nullable(s.compatibility, v => {
            const p = obj(v, ['kind', 'identity', 'build', 'control_contract']);
            if (p.kind !== 'verified_contract')
                fail();
            const b = obj(p.build, ['version', 'commit']), c = obj(p.control_contract, ['snapshot', 'configuration']);
            const result: ContractProof = { kind: 'verified_contract', identity: decodeIdentity(p.identity), build: { version: str(b.version), commit: str(b.commit, 40, true) }, control_contract: { snapshot: one(c.snapshot, ['snapshot-v3-configured-v1']), configuration: one(c.configuration, ['configuration-v3-v1']) } };
            if (!connected || !core.connected || status?.core.state !== 'verified' || !status.core.identity || !status.core.build || JSON.stringify(result.identity) !== JSON.stringify(status.core.identity) || result.build.version !== status.core.build.version || result.build.commit !== status.core.build.commit)
                fail();
            return result;
        });
        seam = { version: 1, epoch: operationId(s.epoch), sequence: revision(s.sequence), compatibility: proof };
    }
    return { connected, status, core, code: nullable(raw.code, v => one(v, nativeCodes)), native_seam: seam };
}
export function decodeManagerReply(v: unknown, invocationId?: string): ManagerReply {
    const o = obj(v, ['v', 'id', 'result', 'error']);
    if (o.v !== 1)
        fail();
    const id = operationId(o.id);
    if (invocationId !== undefined && id !== invocationId)
        fail();
    const error = nullable(o.error, v => {
        const e = obj(v, ['code'], ['current_status']), code = one(e.code, errors);
        if (code === 'revision_conflict')
            return { code, current_status: decodeManagerStatus(e.current_status) };
        if (Object.hasOwn(e, 'current_status'))
            fail();
        return { code };
    });
    const result = nullable(o.result, v => {
        const r = v as Record<string, unknown>;
        if (r?.kind === 'accepted') {
            const a = obj(v, ['kind', 'operation_id', 'accepted_revision']);
            const operation_id = operationId(a.operation_id);
            if (operation_id !== id)
                fail();
            return { kind: 'accepted' as const, operation_id, accepted_revision: revision(a.accepted_revision) };
        }
        if (r?.kind === 'status')
            return { kind: 'status' as const, status: decodeManagerStatus(obj(v, ['kind', 'status']).status) };
        if (r?.kind === 'hello') {
            const h = obj(v, ['kind', 'manager_build', 'manager_ipc', 'capabilities']), ipc = obj(h.manager_ipc, ['major', 'minor']);
            return { kind: 'hello' as const, manager_build: build(h.manager_build), manager_ipc: { major: num(ipc.major, 1, 4294967295), minor: num(ipc.minor, 0, 4294967295) }, capabilities: list(h.capabilities, token) };
        }
        return fail();
    });
    if ((result === null) === (error === null))
        fail();
    return { v: 1, id, result, error };
}
export function decodeManagerError(v: unknown): ManagerError {
    const o = obj(v, ['code'], ['current_status', 'request_id', 'frozen_reply']);
    const code = one(o.code, nativeCodes);
    const result: ManagerError = { code };
    if (Object.hasOwn(o, 'request_id'))
        result.request_id = operationId(o.request_id);
    if (Object.hasOwn(o, 'current_status')) {
        if (code !== 'revision_conflict')
            fail();
        result.current_status = decodeManagerStatus(o.current_status);
    }
    if (Object.hasOwn(o, 'frozen_reply')) {
        const r = decodeManagerReply(o.frozen_reply);
        if (!r.error || r.result !== null || r.error.code !== code)
            return fail();
        if (result.current_status && JSON.stringify(result.current_status) !== JSON.stringify(r.error.current_status))
            fail();
        result.frozen_reply = r;
    }
    return result;
}
export interface ManagerIpc {
    invoke: SettingsInvoke;
    listen(receive: (snapshot: ManagerSnapshot) => void, onInvalid?: () => void): Promise<() => void>;
}
export const managerIpc: ManagerIpc = { invoke, listen: (receive, onInvalid) => listen<unknown>('manager-state', e => {
        try {
            receive(decodeManagerSnapshot(e.payload));
        }
        catch {
            onInvalid?.();
        }
    }) };
export function newOperationId(): string {
    return [...crypto.getRandomValues(new Uint8Array(16))].map(v => v.toString(16).padStart(2, '0')).join('');
}
