import { computed, onMounted, onUnmounted, ref, shallowRef } from "vue";
import {
  decodeManagedTarget,
  isManagedHash,
  managedMessage,
  ManagedDecodeError,
  type ManagedCatalog,
  type ManagedNativePreview,
  type ManagedNativeStatus,
  type ManagedNativeWrite,
  type ManagedScopeProjection,
  type ManagedTarget,
} from "../control/api/managed";
import { ManagedNativeError, type ManagedNativeService } from "../transport/managed";
import type { Snapshot } from "../control/api/schema";

export interface ManagedSelectionDeps {
  native: ManagedNativeService;
  snapshot: () => Snapshot | null;
  connected: () => boolean;
}

export interface ManagedPairInput {
  instance_id: string;
  location: string;
}

function sameTarget(left: ManagedTarget | null, right: ManagedTarget | null): boolean {
  if (!left || !right || left.kind !== right.kind) return false;
  if (left.kind === "api" && right.kind === "api") {
    return left.endpoint === right.endpoint && left.provider === right.provider &&
      left.model === right.model && left.config_revision === right.config_revision;
  }
  if (left.kind === "subscription" && right.kind === "subscription") {
    return left.connection_ref === right.connection_ref && left.model === right.model;
  }
  return false;
}

function codeOf(failure: unknown): string {
  if (failure instanceof ManagedNativeError) return failure.code;
  if (failure instanceof ManagedDecodeError) return "managed_decode";
  return "native_error";
}

export function createManagedSelectionController(deps: ManagedSelectionDeps) {
  const scopes = shallowRef<ManagedScopeProjection[]>([]);
  const selectedScopeId = ref<string | null>(null);
  const nativeStatus = shallowRef<ManagedNativeStatus | null>(null);
  const accounts = shallowRef<ManagedCatalog[]>([]);
  const identifySelection = ref<string[]>([]);
  const accountsLoaded = ref(false);
  const preview = shallowRef<ManagedNativePreview | null>(null);
  const enabled = shallowRef<ManagedNativeWrite | null>(null);
  const undoPreview = shallowRef<ManagedNativePreview | null>(null);
  const pairExpiry = ref<string | null>(null);
  const busy = ref(false);
  const error = ref("");
  const notice = ref("");
  const lastCode = ref("");
  const nativeUnavailable = ref(false);

  let serial = 0;
  let active = true;

  const selectedScope = computed(() => scopes.value.find((scope) => scope.scope_id === selectedScopeId.value) ?? null);
  const canPreview = computed(() => !busy.value && !!selectedScope.value && selectedScope.value.status === "active" &&
    !!nativeStatus.value?.paired && !!nativeStatus.value?.resource_ready && !!nativeStatus.value.target.generation);
  const canUndo = computed(() => !busy.value && !!enabled.value && !!nativeStatus.value?.target.generation);
  const canListAccounts = computed(() => !busy.value && !!selectedScope.value && !!nativeStatus.value?.accounts_available);
  const canIdentify = computed(() => !busy.value && !!selectedScope.value && !!nativeStatus.value?.identify_supported && accounts.value.length > 0);

  function stale(owner: number): boolean {
    return !active || owner !== serial;
  }

  function setFailure(failure: unknown): void {
    const code = codeOf(failure);
    lastCode.value = code;
    error.value = managedMessage(code);
    notice.value = "";
    if (code === "native_unavailable" || code === "unsupported") nativeUnavailable.value = true;
  }

  function clearFeedback(): void {
    error.value = "";
    notice.value = "";
    lastCode.value = "";
  }

  function clearPreview(): void {
    preview.value = null;
    enabled.value = null;
    undoPreview.value = null;
  }

  function applyScope(scope: ManagedScopeProjection): void {
    const index = scopes.value.findIndex((entry) => entry.scope_id === scope.scope_id);
    if (index < 0) {
      scopes.value = [...scopes.value, scope];
      return;
    }
    const local = scopes.value[index];
    if (local.epoch === scope.epoch && BigInt(scope.selection_revision) < BigInt(local.selection_revision)) return;
    const next = scopes.value.slice();
    next[index] = scope;
    scopes.value = next;
  }

  function applyScopeList(list: ManagedScopeProjection[]): void {
    const next = new Map<string, ManagedScopeProjection>();
    for (const scope of list) next.set(scope.scope_id, scope);
    for (const local of scopes.value) {
      const remote = next.get(local.scope_id);
      if (!remote) continue;
      if (remote.epoch === local.epoch && BigInt(remote.selection_revision) < BigInt(local.selection_revision)) {
        next.set(local.scope_id, local);
      }
    }
    scopes.value = [...next.values()].sort((left, right) =>
      left.instance_id.localeCompare(right.instance_id) || left.scope_id.localeCompare(right.scope_id));
    if (!selectedScopeId.value || !next.has(selectedScopeId.value)) {
      selectedScopeId.value = scopes.value[0]?.scope_id ?? null;
    }
  }

  async function load(owner: number, scopeId: string | null = selectedScopeId.value): Promise<boolean> {
    let list: ManagedScopeProjection[] | null = null;
    let listFailure: unknown = null;
    try {
      list = await deps.native.listScopes();
    } catch (failure) {
      listFailure = failure;
    }
    // The first status read must target the scope the list will select, not the
    // pre-refresh null selection; otherwise paired/resource facts are lost.
    let effectiveScopeId = scopeId;
    if (list && (!effectiveScopeId || !list.some((scope) => scope.scope_id === effectiveScopeId))) {
      effectiveScopeId = list[0]?.scope_id ?? null;
    }
    let nextStatus: ManagedNativeStatus | null = null;
    let statusFailure: unknown = null;
    try {
      nextStatus = await deps.native.status(effectiveScopeId);
    } catch (failure) {
      statusFailure = failure;
    }
    if (stale(owner)) return false;
    if (list) applyScopeList(list);
    if (nextStatus) nativeStatus.value = nextStatus;
    if (listFailure) {
      setFailure(listFailure);
      return false;
    }
    if (statusFailure) {
      setFailure(statusFailure);
      return true;
    }
    nativeUnavailable.value = false;
    return true;
  }

  async function refresh(): Promise<boolean> {
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      return await load(owner);
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function refreshStatus(owner: number, scopeId: string | null = selectedScopeId.value): Promise<boolean> {
    try {
      const next = await deps.native.status(scopeId);
      if (stale(owner)) return false;
      nativeStatus.value = next;
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    }
  }

  async function selectScope(scopeId: string): Promise<void> {
    if (!scopes.value.some((scope) => scope.scope_id === scopeId)) return;
    if (selectedScopeId.value !== scopeId) {
      selectedScopeId.value = scopeId;
      nativeStatus.value = null;
      accounts.value = [];
      identifySelection.value = [];
      accountsLoaded.value = false;
      pairExpiry.value = null;
      clearPreview();
      clearFeedback();
    }
    const owner = ++serial;
    await refreshStatus(owner, scopeId);
  }

  async function pair(input: ManagedPairInput): Promise<boolean> {
    if (busy.value) return false;
    if (!deps.connected()) {
      error.value = "连接 Core 后才能配对；未发送请求。";
      return false;
    }
    const instance = input.instance_id.trim();
    const location = input.location.trim();
    if (!instance || !location) {
      error.value = "请填写实例和 Location；配对 epoch 由原生生成，不需要插件提供。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const receipt = await deps.native.pair({ instance_id: instance, location });
      if (stale(owner)) return false;
      applyScope(receipt.scope);
      selectedScopeId.value = receipt.scope.scope_id;
      pairExpiry.value = receipt.expires_at;
      const success = "配对成功；能力文件只由原生私有保存，未进入网页。";
      notice.value = success;
      await load(owner, receipt.scope.scope_id);
      // A newer operation owns state now; never resurrect this receipt.
      if (stale(owner)) return false;
      if (!notice.value) notice.value = success;
      if (!scopes.value.some((scope) => scope.scope_id === receipt.scope.scope_id)) {
        applyScope(receipt.scope);
        selectedScopeId.value = receipt.scope.scope_id;
      }
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function selectTarget(scope: ManagedScopeProjection, target: ManagedTarget): Promise<boolean> {
    if (busy.value) return false;
    if (scope.status !== "active") {
      error.value = managedMessage("scope_expired");
      return false;
    }
    if (!deps.connected()) {
      error.value = "连接 Core 后才能设置下一轮；未写入。";
      return false;
    }
    let normalized: ManagedTarget;
    try {
      normalized = decodeManagedTarget(target);
    } catch {
      error.value = managedMessage("selection_invalid");
      return false;
    }
    if (normalized.kind === "api") {
      const snapshot = deps.snapshot();
      const endpoint = snapshot?.endpoints.find((entry) => entry.id === normalized.endpoint);
      const current = !!snapshot && isManagedHash(normalized.config_revision) &&
        snapshot.config_revision === normalized.config_revision &&
        !!endpoint && endpoint.model === normalized.model &&
        endpoint.upstreams.some((upstream) => upstream.provider === normalized.provider && upstream.model === normalized.model);
      if (!current) {
        error.value = "API 目标与当前快照不匹配；未写入。";
        return false;
      }
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const response = await deps.native.select(scope.scope_id, { selection_revision: scope.selection_revision, target: normalized });
      if (stale(owner)) return false;
      if (response.scope_id !== scope.scope_id || response.status !== "active" ||
        !sameTarget(response.pending?.target ?? null, normalized) ||
        BigInt(response.selection_revision) <= BigInt(scope.selection_revision)) {
        error.value = managedMessage("selection_conflict");
        return false;
      }
      applyScope(response);
      notice.value = "已写入下一轮；当前绑定不变，只有实际 claim 才会冻结。";
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function revoke(scope: ManagedScopeProjection): Promise<boolean> {
    if (busy.value) return false;
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const revoked = await deps.native.revoke(scope.scope_id);
      if (stale(owner)) return false;
      if (!revoked) {
        error.value = "Core 未确认撤销；已保留原状态。";
        return false;
      }
      scopes.value = scopes.value.filter((entry) => entry.scope_id !== scope.scope_id);
      if (selectedScopeId.value === scope.scope_id) selectedScopeId.value = scopes.value[0]?.scope_id ?? null;
      clearPreview();
      accounts.value = [];
      identifySelection.value = [];
      accountsLoaded.value = false;
      const success = "配对已撤销；当前绑定和许可随 Core 撤销。";
      notice.value = success;
      await load(owner, selectedScopeId.value);
      if (!notice.value) notice.value = success;
      // A list read that started before the revoke must not resurrect the scope.
      scopes.value = scopes.value.filter((entry) => entry.scope_id !== scope.scope_id);
      if (selectedScopeId.value === scope.scope_id) selectedScopeId.value = scopes.value[0]?.scope_id ?? null;
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function loadAccounts(scope: ManagedScopeProjection | null = selectedScope.value): Promise<boolean> {
    if (busy.value || !scope) return false;
    if (!nativeStatus.value?.accounts_available) {
      error.value = "原生桥或账号目录资源不可用；未读取，也不会自动 resolve。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const catalog = await deps.native.listAccounts(scope.scope_id);
      if (stale(owner)) return false;
      accounts.value = catalog;
      identifySelection.value = [];
      accountsLoaded.value = true;
      notice.value = "已读取原生账号目录（只列出，不 resolve）。";
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  function toggleIdentify(ref: string, selected: boolean): void {
    if (selected) {
      if (!identifySelection.value.includes(ref)) identifySelection.value = [...identifySelection.value, ref];
    } else {
      identifySelection.value = identifySelection.value.filter((value) => value !== ref);
    }
    clearFeedback();
  }

  async function identifyAccounts(refs: string[], confirmed: boolean): Promise<boolean> {
    if (busy.value) return false;
    const scope = selectedScope.value;
    if (!scope) return false;
    if (!confirmed) {
      error.value = "需要先确认“可能刷新这些账号的认证”；未发送识别请求。";
      return false;
    }
    if (!nativeStatus.value?.identify_supported) {
      error.value = "原生身份识别不可用；已禁用，不会默认执行。";
      return false;
    }
    const unique = [...new Set(refs)];
    if (unique.length === 0 || unique.length > 64 ||
      unique.some((ref) => !accounts.value.some((account) => account.connection_ref === ref))) {
      error.value = "请选择原生目录中的具体账号；不会自动全量刷新。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const catalog = await deps.native.identifyAccounts({ scope_id: scope.scope_id, connection_refs: unique, confirmed: true });
      if (stale(owner)) return false;
      accounts.value = catalog;
      identifySelection.value = [];
      accountsLoaded.value = true;
      notice.value = "已请求原生识别所选账号；不会自动刷新未选账号。";
      return true;
    } catch (failure) {
      if (!stale(owner)) setFailure(failure);
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function previewConfig(scope: ManagedScopeProjection | null = selectedScope.value): Promise<boolean> {
    if (busy.value || !scope) return false;
    const targetGeneration = nativeStatus.value?.target.generation;
    if (!nativeStatus.value?.paired || !nativeStatus.value?.resource_ready || !targetGeneration) {
      error.value = "原生状态未就绪或尚未配对；preview 已禁用。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const result = await deps.native.preview({ scope_id: scope.scope_id, generation: targetGeneration });
      if (stale(owner)) return false;
      preview.value = result;
      enabled.value = null;
      undoPreview.value = null;
      notice.value = "已生成预览；未写入。请核对路径和变更后显式确认启用。";
      return true;
    } catch (failure) {
      if (!stale(owner)) {
        if (codeOf(failure) === "opencode_conflict") clearPreview();
        setFailure(failure);
      }
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function enableConfig(confirmed: boolean): Promise<boolean> {
    if (busy.value) return false;
    const scope = selectedScope.value;
    const targetGeneration = nativeStatus.value?.target.generation;
    if (!scope || !preview.value || !targetGeneration) return false;
    if (!confirmed) {
      error.value = "需要先确认启用；未写入配置文件。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const result = await deps.native.enable({ scope_id: scope.scope_id, generation: targetGeneration, plan_id: String(preview.value.id) });
      if (stale(owner)) return false;
      enabled.value = result;
      preview.value = null;
      undoPreview.value = null;
      const success = "已写入所选 OpenCode 配置；未自动激活、安装或写入当前 Core 配置。";
      notice.value = success;
      await refreshStatus(owner, scope.scope_id);
      if (!notice.value) notice.value = success;
      return true;
    } catch (failure) {
      if (!stale(owner)) {
        if (codeOf(failure) === "opencode_conflict") clearPreview();
        setFailure(failure);
      }
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function undoPreviewConfig(): Promise<boolean> {
    if (busy.value) return false;
    const scope = selectedScope.value;
    const targetGeneration = nativeStatus.value?.target.generation;
    if (!scope || !enabled.value || !targetGeneration) return false;
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const result = await deps.native.undoPreview({ scope_id: scope.scope_id, generation: targetGeneration, undo_id: enabled.value.undo_id });
      if (stale(owner)) return false;
      undoPreview.value = result;
      notice.value = "已生成撤销预览；未写入。";
      return true;
    } catch (failure) {
      if (!stale(owner)) {
        if (codeOf(failure) === "opencode_conflict") clearPreview();
        setFailure(failure);
      }
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  async function undoConfig(confirmed: boolean): Promise<boolean> {
    if (busy.value) return false;
    const scope = selectedScope.value;
    const targetGeneration = nativeStatus.value?.target.generation;
    if (!scope || !undoPreview.value || !targetGeneration) return false;
    if (!confirmed) {
      error.value = "需要先确认撤销；未写入配置文件。";
      return false;
    }
    const owner = ++serial;
    busy.value = true;
    clearFeedback();
    try {
      const result = await deps.native.undo({ scope_id: scope.scope_id, generation: targetGeneration, plan_id: String(undoPreview.value.id) });
      if (stale(owner)) return false;
      enabled.value = null;
      undoPreview.value = null;
      preview.value = null;
      const success = "已撤销本次写入；其他字段、插件和注释保留。";
      notice.value = success;
      await refreshStatus(owner, scope.scope_id);
      if (!notice.value) notice.value = success;
      return true;
    } catch (failure) {
      if (!stale(owner)) {
        if (codeOf(failure) === "opencode_conflict") clearPreview();
        setFailure(failure);
      }
      return false;
    } finally {
      if (!stale(owner)) busy.value = false;
    }
  }

  function activate(): void {
    active = true;
  }

  function dispose(): void {
    active = false;
    serial++;
  }

  return {
    scopes,
    selectedScopeId,
    selectedScope,
    nativeStatus,
    accounts,
    accountsLoaded,
    identifySelection,
    preview,
    enabled,
    undoPreview,
    pairExpiry,
    busy,
    error,
    notice,
    lastCode,
    nativeUnavailable,
    canPreview,
    canUndo,
    canListAccounts,
    canIdentify,
    refresh,
    selectScope,
    pair,
    selectTarget,
    revoke,
    loadAccounts,
    toggleIdentify,
    identifyAccounts,
    previewConfig,
    enableConfig,
    undoPreviewConfig,
    undoConfig,
    activate,
    dispose,
  };
}

export type ManagedSelectionController = ReturnType<typeof createManagedSelectionController>;

export function useManagedSelection(deps: ManagedSelectionDeps): ManagedSelectionController {
  const controller = createManagedSelectionController(deps);
  onMounted(() => {
    controller.activate();
    if (deps.connected()) void controller.refresh();
  });
  onUnmounted(controller.dispose);
  return controller;
}
