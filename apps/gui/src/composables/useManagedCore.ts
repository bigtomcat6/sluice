import { computed, onMounted, onUnmounted, ref, shallowRef } from 'vue';
import { decodeManagerSnapshot, decodeManagerReply, decodeManagerError, newOperationId, operationId, type ManagerAction, type ManagerSnapshot, type ManagerStatus, type ManagerIpc, type ManagerError } from '../transport/manager';
import type { ForceStopTarget } from '../transport/core';
import { decodeAppSource } from '../transport/settings';
import type { CoreCompatibilityPolicy } from '../control/api/decode';
export interface ManagedCoreDeps extends ManagerIpc {
    reconnect: () => void;
    now?: () => number;
    setTimer?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>;
    clearTimer?: (id: ReturnType<typeof setTimeout>) => void;
    sourceApp?: () => Promise<string | null>;
}
export type InitialManagerObservation = {
    kind: 'unavailable';
} | {
    kind: 'accepted';
    snapshot: ManagerSnapshot;
    expiresAt: number;
    generation: number;
    binding: string;
};
const terminal = (state: string) => ['completed', 'failed', 'restored', 'cancelled'].includes(state);
export function createManagedCoreController(deps: ManagedCoreDeps) {
    const snapshot = shallowRef<ManagerSnapshot | null>(null), status = shallowRef<ManagerStatus | null>(null), busy = ref(false), message = ref(''), generation = ref(0), uncertain = shallowRef<{
        invocationId: string;
        operationId: string;
        state: string;
        error?: ManagerError;
    } | null>(null);
    const now = deps.now ?? (() => performance.now());
    const setTimer: NonNullable<ManagedCoreDeps['setTimer']> = deps.setTimer ?? ((fn, ms) => setTimeout(fn, ms));
    const clearTimer: NonNullable<ManagedCoreDeps['clearTimer']> = deps.clearTimer ?? (id => clearTimeout(id));
    let active = false, off: (() => void) | undefined, serial = 0, epoch: string | null = null, sequence: bigint | null = null, watermark: bigint | null = null, binding: string | null = null, lease = 0, lastStart = -Infinity, inflight: Promise<void> | null = null, expiry: ReturnType<typeof setTimeout> | undefined, managerSeen = 0;
    const initialObservation = shallowRef<InitialManagerObservation | null>(null);
    let initialStarted = false, listening = false;
    const diagnosticFresh = ref(false);
    let diagnosticExpiry: ReturnType<typeof setTimeout> | undefined;
    const retired = new Set<string>();
    const policy = shallowRef<CoreCompatibilityPolicy | null>(null);
    let confirmation: {
        target: ForceStopTarget;
        binding: string;
        sequence: string;
    } | null = null;
    const consumed = new Set<string>();
    let forceAttempt: {
        id: string;
        stop: string;
        sequence: bigint;
    } | null = null;
    const invalidate = () => {
        const had = policy.value !== null || lease !== 0;
        confirmation = null;
        lease = 0;
        policy.value = null;
        if (had)
            generation.value++;
        if (expiry !== undefined) {
            clearTimer(expiry);
            expiry = undefined;
        }
    };
    const compatibilityPolicy = (): CoreCompatibilityPolicy | null => {
        if (policy.value && now() >= lease)
            invalidate();
        return policy.value;
    };
    const fullBinding = (s: ManagerSnapshot) => JSON.stringify([s.native_seam?.epoch, s.status?.core, s.status?.launch_target, s.native_seam?.compatibility?.control_contract]);
    function accept(s: ManagerSnapshot, started?: number) {
        if (!active)
            return false;
        const seam = s.native_seam;
        const nextEpoch = seam?.epoch ?? null;
        if (nextEpoch && retired.has(nextEpoch))
            return false;
        if (epoch !== nextEpoch) {
            if (epoch)
                retired.add(epoch);
            invalidate();
            generation.value++;
            epoch = nextEpoch;
            sequence = null;
            binding = null;
            confirmation = null;
        }
        if (seam && sequence !== null && BigInt(seam.sequence) <= sequence)
            return false;
        if (s.status && watermark !== null && BigInt(s.status.revision) < watermark) {
            if (!s.connected || !s.core.connected) {
                invalidate();
                diagnosticFresh.value = false;
                snapshot.value = s;
                status.value = s.status;
                if (seam)
                    sequence = BigInt(seam.sequence);
            }
            return false;
        }
        const nextBinding = fullBinding(s);
        if (binding !== null && binding !== nextBinding) {
            invalidate();
            generation.value++;
        }
        binding = nextBinding;
        if (seam)
            sequence = BigInt(seam.sequence);
        if (s.status)
            watermark = BigInt(s.status.revision);
        if (confirmation && (confirmation.target.expected_revision !== s.status?.revision || JSON.stringify(confirmation.target.expected_core) !== JSON.stringify(s.status.manual_stop?.core) || confirmation.target.stop_operation_id !== s.status.manual_stop?.operation_id || s.status.manual_stop.force.kind !== 'eligible'))
            confirmation = null;
        // An old fresh flag must not authorize newly delivered expired facts.
        const observationFresh = started === undefined || now() - started < 3000;
        if (!observationFresh || !s.connected || !s.core.connected) {
            diagnosticFresh.value = false;
            confirmation = null;
        }
        snapshot.value = s;
        status.value = s.status;
        if (diagnosticExpiry !== undefined)
            clearTimer(diagnosticExpiry);
        diagnosticExpiry = undefined;
        if (observationFresh) {
            managerSeen = started ?? now();
            diagnosticFresh.value = s.connected && s.core.connected;
            diagnosticExpiry = setTimer(() => {
                diagnosticFresh.value = false;
                confirmation = null;
            }, Math.max(0, managerSeen + 3000 - now()));
        }
        else {
            invalidate();
        }
        if (!s.connected || !s.core.connected || !seam?.compatibility) {
            invalidate();
        }
        else if (started !== undefined && now() - started < 3000) {
            lease = started + 3000;
            policy.value = structuredClone(seam.compatibility);
            if (expiry !== undefined)
                clearTimer(expiry);
            expiry = setTimer(() => {
                expiry = undefined;
                if (now() >= lease)
                    invalidate();
            }, Math.max(0, lease - now()));
        }
        if (uncertain.value && s.status) {
            const receipt = s.status.recent_commands.find(r => r.id === uncertain.value?.operationId);
            if (receipt)
                uncertain.value = { ...uncertain.value, state: receipt.state };
        }
        return true;
    }
    const invalidWire = () => {
        if (!active)
            return;
        if (initialObservation.value === null)
            initialObservation.value = { kind: 'unavailable' };
        invalidate();
        generation.value++;
        diagnosticFresh.value = false;
        snapshot.value = null;
        status.value = null;
        message.value = '管理状态不可用：protocol';
    };
    async function refresh() {
        if (!active || inflight || now() - lastStart < 1000)
            return inflight ?? Promise.resolve();
        const started = now(), owner = serial;
        const initial = !initialStarted;
        initialStarted = true;
        lastStart = started;
        const work = (async () => {
            try {
                const s = decodeManagerSnapshot(await deps.invoke('manager_status'));
                if (active && owner === serial) {
                    const accepted = accept(s, started);
                    if (initial && initialObservation.value === null) {
                        initialObservation.value = accepted && now() - started < 3000
                            ? { kind: 'accepted', snapshot: structuredClone(s), expiresAt: started + 3000, generation: generation.value, binding: fullBinding(s) }
                            : { kind: 'unavailable' };
                    }
                }
            }
            catch {
                if (active && owner === serial)
                    invalidWire();
            }
        })();
        inflight = work;
        try {
            await work;
        }
        finally {
            if (inflight === work)
                inflight = null;
        }
    }
    async function connect() {
        if (active)
            return;
        active = true;
        serial++;
        const owner = serial;
        try {
            const remove = await deps.listen(s => {
                try {
                    accept(s);
                    if (listening)
                        void refresh();
                }
                catch {
                    invalidWire();
                }
            }, invalidWire);
            if (!active || owner !== serial) {
                remove();
                return;
            }
            off = remove;
            listening = true;
            await refresh();
        }
        catch {
            if (active && owner === serial)
                invalidWire();
        }
    }
    function disconnect() {
        diagnosticFresh.value = false;
        if (diagnosticExpiry !== undefined)
            clearTimer(diagnosticExpiry);
        active = false;
        listening = false;
        if (initialObservation.value === null)
            initialObservation.value = { kind: 'unavailable' };
        serial++;
        off?.();
        off = undefined;
        invalidate();
        generation.value++;
        confirmation = null;
    }
    const fresh = () => diagnosticFresh.value && active && !!snapshot.value?.connected && !!snapshot.value.core.connected && !!snapshot.value.native_seam && now() - managerSeen < 3000;
    function capture() {
        if (!fresh() || !status.value)
            throw new Error('unsupported');
        return structuredClone(status.value);
    }
    function commandReady() {
        const s = capture();
        if (busy.value || s.manual_stop || s.job && !terminal(s.job.state))
            throw new Error('transaction_busy');
        return s;
    }
    async function submit(command: ManagerAction, allowStop = false) {
        if (busy.value && !allowStop)
            return;
        const invocationId = newOperationId();
        if (command.action === 'force_stop') {
            if (invocationId === command.target.stop_operation_id)
                throw new Error('invalid_request');
            forceAttempt = { id: invocationId, stop: command.target.stop_operation_id, sequence: sequence ?? 0n };
        }
        const request = Object.freeze({ request_id: invocationId, command: structuredClone(command) });
        busy.value = true;
        message.value = '';
        const owner = serial;
        try {
            const reply = decodeManagerReply(await deps.invoke('manager_action', { action: request }), invocationId);
            if (!active || owner !== serial)
                return;
            if (reply.error) {
                uncertain.value = { invocationId, operationId: invocationId, state: 'rejected' };
                message.value = reply.error.code;
            }
            else if (reply.result?.kind === 'accepted') {
                uncertain.value = { invocationId, operationId: invocationId, state: 'accepted' };
            }
            else
                throw new Error('protocol');
        }
        catch (error) {
            if (!active || owner !== serial)
                return;
            let decoded: ManagerError | undefined;
            try {
                decoded = decodeManagerError(error);
            }
            catch {
            }
            uncertain.value = { invocationId, operationId: decoded?.request_id ?? invocationId, state: decoded?.request_id === invocationId && decoded.frozen_reply?.id === invocationId ? 'rejected' : 'unknown', ...(decoded ? { error: decoded } : {}) };
            message.value = decoded?.code ?? 'io';
        }
        finally {
            if (active && owner === serial) {
                busy.value = false;
                await refresh();
            }
        }
    }
    const eligible = () => {
        if (!fresh() || status.value?.manual_stop?.force.kind !== 'eligible' || status.value.core.state !== 'verified' || JSON.stringify(status.value.manual_stop.core) !== JSON.stringify(status.value.core.identity))
            return false;
        if (forceAttempt?.stop === status.value.manual_stop.operation_id) {
            const receipt = status.value.recent_commands.find(r => r.id === forceAttempt!.id);
            if (!receipt || receipt.state !== 'failed' || sequence === null || sequence <= forceAttempt.sequence)
                return false;
        }
        return true;
    };
    function captureForce(): ForceStopTarget | null {
        if (!eligible() || !status.value?.manual_stop)
            return null;
        const target = { expected_revision: status.value.revision, expected_core: structuredClone(status.value.manual_stop.core), stop_operation_id: status.value.manual_stop.operation_id };
        const key = JSON.stringify(target);
        if (consumed.has(key))
            return null;
        confirmation = { target: structuredClone(target), binding: binding!, sequence: snapshot.value!.native_seam!.sequence };
        return structuredClone(target);
    }
    async function forceStop(target: ForceStopTarget) {
        const c = confirmation;
        if (!c || !eligible() || binding !== c.binding || JSON.stringify(target) !== JSON.stringify(c.target) || target.expected_revision !== status.value?.revision || busy.value)
            return;
        confirmation = null;
        consumed.add(JSON.stringify(c.target));
        await submit({ action: 'force_stop', target: structuredClone(c.target) }, true);
    }
    async function prepare() {
        const s = commandReady();
        const source = decodeAppSource(deps.sourceApp ? { app_source: await deps.sourceApp() } : await deps.invoke('settings_inspect'));
        if (!source)
            throw new Error('unsupported');
        if (!fresh() || s.revision !== status.value?.revision || busy.value)
            throw new Error('revision_conflict');
        await submit({ action: 'prepare_candidate', expected_revision: s.revision, source_app: source });
    }
    async function schedule(candidateId: string) {
        const s = capture();
        if (busy.value || s.manual_stop || s.job && !terminal(s.job.state) && s.job.state !== 'waiting_idle')
            throw new Error('transaction_busy');
        if (s.core.state !== 'verified' || !s.core.identity)
            throw new Error('core_identity_unverified');
        if (s.candidate?.candidate_id !== candidateId || s.candidate.state === 'stale')
            throw new Error('invalid_request');
        await submit({ action: 'schedule_idle_restart', expected_revision: s.revision, expected_core: s.core.identity, candidate_id: candidateId, replace_operation_id: s.job?.state === 'waiting_idle' ? s.job.operation_id : null });
    }
    async function cancel(id: string) {
        const s = capture();
        operationId(id);
        if (s.job?.operation_id !== id || terminal(s.job.state) || busy.value)
            return;
        await submit({ action: 'cancel_idle_restart', expected_revision: s.revision, operation_id: id });
    }
    async function setAuto(enabled: boolean) {
        const s = capture();
        if (busy.value)
            throw new Error('transaction_busy');
        await submit({ action: 'set_auto_policy', expected_revision: s.revision, enabled });
    }
    async function manual(action: 'stop' | 'restart_now', count: number | null, candidateId?: string) {
        const s = capture();
        if (busy.value || s.manual_stop || s.job && !terminal(s.job.state) && s.job.state !== 'waiting_idle')
            throw new Error('transaction_busy');
        if (!s.core.identity || s.core.state !== 'verified')
            throw new Error('core_identity_unverified');
        if (count !== null && (!Number.isSafeInteger(count) || count < 0))
            throw new Error('invalid_request');
        if (action === 'stop')
            await submit({ action, expected_revision: s.revision, expected_core: s.core.identity, confirmed_inflight: true });
        else {
            // launch_target is the registered active version. The latest
            // prepared candidate belongs only to explicit updateNow.
            const candidate = candidateId ?? s.launch_target?.candidate_id;
            if (!candidate || candidateId !== undefined && (s.candidate?.candidate_id !== candidate || s.candidate.state === 'stale'))
                throw new Error('unsupported');
            await submit({ action, expected_revision: s.revision, expected_core: s.core.identity, candidate_id: candidate, confirmed_inflight: true });
        }
    }
    function initialAutoStartAllowed(): boolean {
        const initial = initialObservation.value, current = snapshot.value;
        return !!(active && initial?.kind === 'accepted' && now() < initial.expiresAt && initial.generation === generation.value && current && current.connected && current.core.connected && current.status?.core.state === 'absent' && initial.snapshot.connected && initial.snapshot.core.connected && initial.snapshot.status?.core.state === 'absent' && initial.snapshot.status.revision === current.status.revision && initial.binding === fullBinding(current));
    }
    return { snapshot, status, initialObservation, initialAutoStartAllowed, actionFresh: fresh, busy, message, generation, uncertain, compatibilityPolicy, connect, disconnect, refresh, captureForce, forceStop, canForce: computed(() => !busy.value && eligible()), canRestart: computed(() => fresh() && !busy.value && !!status.value?.launch_target && status.value.core.state === 'verified' && !status.value.manual_stop && (!status.value.job || terminal(status.value.job.state) || status.value.job.state === 'waiting_idle')), prepare, schedule, cancel, setAuto, stop: (count: number | null) => manual('stop', count), restart: (count: number | null) => manual('restart_now', count), updateNow: (candidate: string, count: number | null) => manual('restart_now', count, candidate) };
}
export type ManagedCoreController = ReturnType<typeof createManagedCoreController>;
export function useManagedCore(deps: ManagedCoreDeps): ManagedCoreController {
    const c = createManagedCoreController(deps);
    onMounted(() => {
        void c.connect();
    });
    onUnmounted(c.disconnect);
    return c;
}
