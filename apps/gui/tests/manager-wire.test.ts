import { describeCode, safeCode } from "../src/transport/safe-code";
import { expect, test } from 'vitest';
import { readFileSync } from 'node:fs';
import { decodeManagerSnapshot, decodeManagerStatus, decodeManagerReply, decodeManagerError } from '../src/transport/manager';
const json = (path: string) => JSON.parse(readFileSync(new URL(path, import.meta.url), 'utf8'));
export const nativeSnapshot = () => json('./fixtures/managed-native/actual-native-manager-snapshot.json');
const wire = (name: string) => json('../../../testdata/core-lifecycle/wire/' + name + '.json');
test('native producer snapshot, exact legacy wrapper and shared status fixtures retain canonical big revisions', () => {
    const raw = nativeSnapshot();
    expect(decodeManagerSnapshot(raw).status?.revision).toBe('9007199254740993');
    const { native_seam, ...legacy } = raw;
    expect(decodeManagerSnapshot(legacy).native_seam).toBeNull();
    for (const name of ['status-manual-stop', 'status-command-results', 'status-force-early', 'status-force-sent-blocked', 'status-force-unknown-blocked', 'status-force-io-blocked', 'status-force-revalidated-eligible'])
        expect(decodeManagerStatus(wire(name).result.status)).toEqual(wire(name).result.status);
});
test('unknown fields, malformed nullable values, bigdecimal overflow and inconsistent proof fail closed', () => {
    for (const mutate of [(s: any) => s.extra = true, (s: any) => s.native_seam.version = 2, (s: any) => s.native_seam.sequence = '01', (s: any) => s.native_seam.sequence = '18446744073709551616', (s: any) => delete s.status.manual_stop, (s: any) => s.status.core.build.build_id = 'wrong', (s: any) => s.native_seam.compatibility.identity.pid++, (s: any) => s.native_seam.compatibility.build.commit = 'f'.repeat(40)]) {
        const s = nativeSnapshot();
        mutate(s);
        expect(() => decodeManagerSnapshot(s)).toThrow();
    }
});
test('direct B correlation and nested origin A frozen query Q preserve different contexts', () => {
    const b = '1'.repeat(32), a = '2'.repeat(32), q = '3'.repeat(32);
    const refusal = wire('revision-conflict');
    refusal.id = q;
    expect(decodeManagerError({ code: 'revision_conflict', request_id: a, frozen_reply: refusal, current_status: refusal.error.current_status }).request_id).toBe(a);
    expect(() => decodeManagerReply({ ...refusal, id: q }, b)).toThrow();
    const accepted = wire('force-stop-accepted');
    accepted.id = b;
    accepted.result.operation_id = b;
    expect(decodeManagerReply(accepted, b).id).toBe(b);
    accepted.result.operation_id = a;
    expect(() => decodeManagerReply(accepted, b)).toThrow();
    expect(() => decodeManagerError({ code: 'io', request_id: a, frozen_reply: refusal })).toThrow();
});
test('force and terminal outcomes stay typed without exposing unknown diagnostics', () => {
    for (const code of ['core_not_owned', 'core_force_early', 'core_stop_not_current', 'core_force_sent', 'core_force_outcome_unknown', 'core_restart_aborted'])
        expect(safeCode(code)).toBe(code);
    expect(safeCode('PRIVATE_SENTINEL')).toBe('io');
});
test('preparation failures retain their exact safe code across the native boundary', () => {
    for (const code of ['runtime_unsupported', 'source_invalid', 'source_changed', 'signature_invalid', 'bundle_mismatch', 'team_mismatch', 'release_manifest_invalid', 'app_contract_invalid', 'code_digest_mismatch', 'binary_digest_mismatch', 'runtime_io', 'runtime_version_exists', 'candidate_invalid', 'settings_invalid']) {
        expect(safeCode({ code })).toBe(code);
        expect(decodeManagerError({ code }).code).toBe(code);
    }
    expect(safeCode({ code: 'source_invalid PRIVATE_SENTINEL' })).toBe('io');
});

test('an outdated resident manager is reported as one actionable step', () => {
    expect(safeCode({ code: 'manager_outdated' })).toBe('manager_outdated');
    expect(describeCode({ code: 'manager_outdated' })).toContain('先停止 Core 再重试');
    expect(describeCode({ code: 'release_manifest_invalid' })).toBe('release_manifest_invalid');
    expect(describeCode({ code: 'not-a-native-code' })).toBe('io');
});

test('directory migration refusals stay bounded and actionable', () => {
    for (const code of ['platform_migration_conflict', 'platform_migration_locked', 'platform_migration_inflight', 'platform_migration_identity', 'platform_migration_stop_timeout', 'platform_migration_failed']) {
        expect(safeCode({ code })).toBe(code);
        expect(describeCode({ code })).not.toBe(code);
        expect(describeCode({ code })).not.toContain('PRIVATE_SENTINEL');
    }
    expect(describeCode({ code: 'platform_migration_conflict' })).toContain('未迁移、未合并');
    expect(describeCode({ code: 'platform_migration_locked' })).toContain('未迁移');
    expect(describeCode({ code: 'platform_migration_inflight' })).toContain('在途请求');
    expect(describeCode({ code: 'platform_migration_identity' })).toContain('未强杀');
    expect(describeCode({ code: 'platform_migration_stop_timeout' })).toContain('未迁移');
    expect(describeCode({ code: 'platform_migration_failed' })).toContain('迁移失败');
    expect(safeCode({ code: 'platform_migration_conflict PRIVATE_SENTINEL' })).toBe('io');
});

test('a stale legacy token undo is refused with one bounded step', () => {
    expect(safeCode({ code: 'opencode_token_stale' })).toBe('opencode_token_stale');
    expect(describeCode({ code: 'opencode_token_stale' })).toContain('失效的 token 路径');
    expect(describeCode({ code: 'opencode_token_stale' })).not.toContain('data-token');
});
