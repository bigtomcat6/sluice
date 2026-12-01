<script setup lang="ts">
// Spec §8.6, redesign §2–§5: the 时段 tab is one searchable list in the same
// shape as the provider directory. Its detail and edit share one native
// dialog; current state is a single read-only preview read once per open.
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, watch } from "vue";
import { policyReferences, type ConfigDocument, type Schedule } from "../../control/config-client";
import type { SchedulePreview } from "../../control/routing-decode";
import type { PolicyDraft } from "../../composables/usePolicyDraft";
import { useConditionTemplates, type ConditionTemplateStore } from "../../composables/useConditionTemplates";
import { whenLabel, nowInstant } from "../../routing/order";
import { browserStorage, type StorageLike } from "../../targetgroups/storage";
import { summarizeCondition } from "../../targetgroups/summary";
import DetailDialog from "../DetailDialog.vue";
import TimezoneSelect from "../targetgroups/TimezoneSelect.vue";
import PolicyActions from "./PolicyActions.vue";
import PolicyBlocked from "./PolicyBlocked.vue";
import PolicyLibraryIcon from "./PolicyLibraryIcon.vue";
import ScheduleEditor from "./ScheduleEditor.vue";
import "../../targetgroups/target-groups.css";

const props = defineProps<{ document: ConfigDocument | null; flow: PolicyDraft; disabled: boolean; templates?: ConditionTemplateStore; storage?: StorageLike; debounce?: number }>();
const emit = defineEmits<{ "navigate-route": [route: string]; "navigate-group": [group: string] }>();
const { session, busy, projected } = props.flow;
const capabilityReason = computed(() => props.flow.capabilitiesReady.value ? "" : props.flow.capabilityReason.value);
const storage = props.storage ?? browserStorage(), store = props.templates ?? useConditionTemplates(storage);
// Spec §8.6: the import prompt disappears for good once imported or dismissed.
const IMPORT_KEY = "model-router:schedule-import:v1";
function readHidden() { try { return !!storage?.getItem(IMPORT_KEY); } catch { return false; } }
const hidden = ref(readHidden());
function hide(reason: "imported" | "dismissed") { hidden.value = true; try { storage?.setItem(IMPORT_KEY, reason); } catch { /* the prompt just shows again next time */ } }
const templates = computed(() => store.state.value.kind === "ready" ? store.state.value.templates : []);
const showImport = computed(() => !hidden.value && templates.value.length > 0);
watch(props.flow.applied, focus => { if (focus?.kind === "import") hide("imported"); });

const query = ref(""), selected = ref(""), deleting = ref<"" | "confirm" | "blocked">(""), discardOpen = ref(false);
const opener = ref<HTMLElement | null>(null);
// The GET can omit this row before Core acknowledges the write. The old
// definition is display-only, and may outlive the write to show its failure.
const deleteSnapshot = shallowRef<Schedule | null>(null);
const deleteWrite = shallowRef<symbol>();
const detailIssue = ref("");
const scheduleBody = ref<HTMLElement | null>(null), discardPrompt = ref<HTMLElement | null>(null), discardCancel = ref<HTMLButtonElement | null>(null);
let discardFocus: HTMLElement | null = null, lastBodyFocus: HTMLElement | null = null;
const schedules = computed(() => props.document?.schedules ?? []);
const shown = computed(() => schedules.value.find(s => s.id === selected.value) ?? null);
const draft = computed(() => session.value?.focus.kind === "schedule" ? session.value.schedules[0] ?? null : null);
const imports = computed(() => session.value?.focus.kind === "import" ? session.value.schedules : []);
const displayed = computed(() => shown.value ?? (deleteSnapshot.value?.id === selected.value ? deleteSnapshot.value : null));
const filtered = computed(() => {
  const words = query.value.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);
  return schedules.value.filter(s => {
    const text = [s.name, summarizeCondition(s.when)].join(" ").toLocaleLowerCase();
    return words.every(word => text.includes(word));
  });
});
const detail = computed(() => session.value ? null : displayed.value);
watch(selected, () => { deleting.value = ""; });
watch(shown, row => {
  if (row && !deleteWrite.value) deleteSnapshot.value = null;
  if (!row) {
    deleting.value = "";
    if (selected.value && !session.value && deleteSnapshot.value?.id !== selected.value) clearDialog();
  }
});
watch(() => draft.value?.id, id => { if (id) selected.value = id; });
// remove() can resolve false while waiting for Core, whose completion message
// can arrive even before the caller resumes. Watch only our unsettled write.
watch([busy, props.flow.message], ([saving, text]) => {
  if (deleteWrite.value && !saving) settleDelete(text === "时段已删除", text);
}, { flush: "post" });
// The dialog is the only surface for import, edit and detail. A completed
// write clears the session only after the Core state acknowledgement; that
// transition owns the successful close, while the user's close request owns
// the discard path.
watch(session, (next, previous) => { if (previous && !next) clearDialog(); });
const editDisabled = computed(() => props.disabled || busy.value || !!session.value);
const detailDisabled = computed(() => editDisabled.value || !shown.value || !!deleteWrite.value);
const dialogOpen = computed(() => imports.value.length > 0 || !!(draft.value && projected.value) || !!displayed.value);
const dialogTitle = computed(() => imports.value.length ? "导入为时段（草稿）" : draft.value ? (session.value?.focus.kind === "schedule" && session.value.focus.isNew ? "新建时段" : "编辑时段") : displayed.value?.name ?? "");
const dialogSubtitle = computed(() => imports.value.length ? "旧条件模板 · 先补时区" : `时段 · ${(draft.value ?? displayed.value)?.timezone ?? ""}`);
const refsByID = computed(() => new Map(schedules.value.map(s => [s.id, props.document ? policyReferences(props.document, { schedule: s.id }) : { groups: [], links: [] }])));
const refs = (id: string) => refsByID.value.get(id) ?? { groups: [], links: [] };
const groupName = (id: string) => props.document?.groups.find(g => g.id === id)?.name ?? id;
const usageText = (id: string) => { const count = refs(id).groups.length; return count ? `${count} 个组` : "未被使用"; };

function startImport(event?: MouseEvent) {
  if (editDisabled.value || !props.document) return;
  opener.value = event?.currentTarget instanceof HTMLElement ? event.currentTarget : null;
  if (!props.flow.importSchedules(templates.value)) return;
  clearDialog();
}
function startNew(event?: MouseEvent) {
  if (editDisabled.value || !props.document) return;
  opener.value = event?.currentTarget instanceof HTMLElement ? event.currentTarget : null;
  if (!props.flow.newSchedule()) return;
  clearDialog();
}
function choose(id: string, event?: MouseEvent) {
  if (session.value) return;
  // The pressed row is the focus return target for the native dialog.
  opener.value = event?.currentTarget instanceof HTMLElement ? event.currentTarget : null;
  selected.value = id;
  discardOpen.value = false;
  resetDelete();
}
function openEdit() {
  if (detailDisabled.value || !shown.value) return;
  discardOpen.value = false;
  if (props.flow.openSchedule(shown.value.id)) resetDelete();
  else detailIssue.value = props.flow.message.value;
}
function askDelete(id: string) {
  if (detailDisabled.value || shown.value?.id !== id) return;
  detailIssue.value = "";
  deleting.value = refs(id).groups.length ? "blocked" : "confirm";
}
function settleDelete(ok: boolean, text: string) {
  deleteWrite.value = undefined;
  if (ok) { clearDialog(); return; }
  if (shown.value) deleteSnapshot.value = null;
  detailIssue.value = text && text !== "正在保存…" ? text : "删除没有完成，请检查连接后重试";
}
async function confirmDelete(id: string) {
  const schedule = shown.value;
  if (detailDisabled.value || deleting.value !== "confirm" || schedule?.id !== id) return;
  const attempt = Symbol(), previousMessage = props.flow.message.value;
  deleteWrite.value = attempt;
  deleteSnapshot.value = schedule;
  detailIssue.value = "";
  const ok = await props.flow.remove("schedule", id).catch(() => false);
  if (deleteWrite.value !== attempt || (!ok && busy.value)) return;
  const text = props.flow.message.value;
  settleDelete(ok, text === previousMessage ? "" : text);
}
function resetDelete() {
  deleting.value = "";
  deleteWrite.value = undefined;
  deleteSnapshot.value = null;
  detailIssue.value = "";
}
function clearDialog() {
  selected.value = "";
  discardOpen.value = false;
  discardFocus = null;
  lastBodyFocus = null;
  resetDelete();
}
function closeDialog() { if (!busy.value) clearDialog(); }
function rememberBodyFocus(event: FocusEvent) {
  // Focus moving into the discard prompt is not editor focus to restore.
  if (discardOpen.value) return;
  if (event.target instanceof HTMLElement) lastBodyFocus = event.target;
}
function openDiscardPrompt() {
  if (discardOpen.value) return;
  const active = document.activeElement;
  // The × takes focus outside the scrolling editor body; remember the last
  // in-body control so Cancel returns there instead of to the close button.
  discardFocus = active instanceof HTMLElement && active !== document.body && scheduleBody.value?.contains(active)
    ? active
    : lastBodyFocus;
  discardOpen.value = true;
  void nextTick(() => {
    discardPrompt.value?.scrollIntoView?.({ block: "nearest" });
    discardCancel.value?.focus({ preventScroll: true });
  });
}
function cancelDiscard() {
  discardOpen.value = false;
  const prior = discardFocus;
  discardFocus = null;
  void nextTick(() => { if (prior?.isConnected) prior.focus({ preventScroll: true }); });
}
function beforeClose(): boolean {
  if (busy.value) return false;
  // The inline 放弃修改? prompt stays until answered, so a further × / Esc /
  // backdrop press cannot close the dialog behind it.
  if (discardOpen.value) return false;
  if (session.value) {
    if (!props.flow.changed.value) {
      props.flow.close();
      clearDialog();
      return true;
    }
    openDiscardPrompt();
    return false;
  }
  clearDialog();
  return true;
}
function confirmDiscard() {
  if (busy.value) return;
  discardOpen.value = false;
  discardFocus = null;
  props.flow.close();
  clearDialog();
}
function navigateGroup(id: string) {
  clearDialog();
  emit("navigate-group", id);
}
function navigateRoute(id: string) {
  clearDialog();
  emit("navigate-route", id);
}

const currentNow = () => new Date();
interface PreviewState { status: "idle" | "loading" | "ready" | "failed"; preview?: SchedulePreview }
const previewState = shallowRef<PreviewState>({ status: "idle" });
let previewSeq = 0, previewRequest: AbortController | undefined;
function stopPreview() {
  previewSeq += 1;
  previewRequest?.abort();
  previewRequest = undefined;
}
async function loadPreview(id: string) {
  const mine = ++previewSeq;
  previewRequest?.abort();
  const request = new AbortController();
  previewRequest = request;
  previewState.value = { status: "loading" };
  const doc = props.document, revision = doc?.revision ?? "";
  if (!doc) { previewState.value = { status: "failed" }; return; }
  try {
    const result = await props.flow.preview({
      at: nowInstant(currentNow()),
      // The current document, in the preview's overlays: schedules and groups
      // verbatim; links without their read-only body-key projection.
      draft: {
        schedules: doc.schedules,
        groups: doc.groups,
        links: doc.links.map(link => ({
          id: link.id, models: link.models, model: link.model,
          ...(link.spec_mode === undefined ? {} : { spec_mode: link.spec_mode }),
          route: link.route, attempts: link.attempts,
          ...(link.thinking === undefined ? {} : { thinking: link.thinking }),
        })),
      },
      subject: { schedule: id },
    }, request.signal);
    if (mine !== previewSeq || request.signal.aborted) return;
    // A result belongs only to the revision it was requested from. The watcher
    // invalidates the display and aborts the request on a revision change; this
    // guard also drops an answer that arrives before that watcher flushes.
    if ((props.document?.revision ?? "") !== revision || detail.value?.id !== id) return;
    if (!("schedule" in result)) throw new Error("mismatched preview");
    previewState.value = { status: "ready", preview: result.schedule };
  } catch (error) {
    if (mine !== previewSeq || request.signal.aborted || (error as Error)?.name === "AbortError") return;
    if ((props.document?.revision ?? "") !== revision || detail.value?.id !== id) return;
    previewState.value = { status: "failed" };
  }
}
// One request per open: the selected detail id is the key. A revision change
// invalidates/aborts that read without starting a second one for the same open;
// editing replaces the detail, so the pending read is cancelled as well.
watch([() => detail.value?.id ?? "", () => props.document?.revision ?? ""], ([id, revision], [previousID, previousRevision]) => {
  if (!id) {
    stopPreview();
    previewState.value = { status: "idle" };
    return;
  }
  if (id !== previousID) {
    stopPreview();
    previewState.value = { status: "idle" };
    void loadPreview(id);
    return;
  }
  if (revision !== previousRevision) {
    stopPreview();
    previewState.value = { status: "failed" };
  }
});
onBeforeUnmount(stopPreview);
const stateText = computed(() => {
  if (previewState.value.status === "loading" || previewState.value.status === "idle") return "正在计算当前状态";
  if (previewState.value.status === "failed") return "无法计算当前状态";
  const preview = previewState.value.preview;
  if (!preview) return "无法计算当前状态";
  const active = preview.active ? "现在在时段内" : "不在时段内";
  const next = preview.next_change;
  if (!next) return `${active} · 看不到之后的变化`;
  if (next.state === "known") return `${active} · 下一次变化 ${whenLabel(next.at!, currentNow())}`;
  if (next.state === "none_until") return `${active} · ${whenLabel(next.checked_until!, currentNow())} 前不会变化`;
  return `${active} · 下次变化的时间暂时算不出来`;
});
</script>
<template>
  <section class="target-groups policy-tab" aria-label="时段" data-schedules-tab>
    <div class="service-toolbar">
      <label class="service-search provider-search"><span class="service-sr">搜索时段</span><input v-model="query" type="search" aria-label="搜索时段" placeholder="搜索名称或条件" maxlength="256" /></label>
      <div class="service-toolbar-actions">
        <button type="button" class="primary-action" data-new-schedule :disabled="editDisabled || !document" @click="startNew">新建时段</button>
      </div>
    </div>
    <p v-if="capabilityReason" class="policy-library-notice" role="status" data-policy-capability>{{ capabilityReason }}</p>
    <div v-if="showImport && !imports.length" class="tg-template-panel policy-import-line" data-import-banner>
      <p class="tg-note">本机有 {{ templates.length }} 个旧的条件模板。导入后先是草稿，点“生效”才写进配置。</p>
      <button type="button" class="primary-action" data-import-templates :disabled="editDisabled || !document" @click="startImport">导入为时段</button>
      <button type="button" data-dismiss-import @click="hide('dismissed')">不再提示</button>
    </div>
    <div v-if="schedules.length" class="provider-simple-list" aria-label="时段列表">
      <button v-for="s in filtered" :key="s.id" type="button" class="provider-simple-row policy-library-row" :data-schedule-select="s.id" aria-haspopup="dialog" :aria-expanded="selected === s.id" :disabled="!!session" @click="choose(s.id, $event)">
        <span class="provider-simple-logo"><PolicyLibraryIcon kind="schedule" /></span>
        <span class="provider-simple-copy"><b class="provider-simple-name">{{ s.name }}</b><small class="provider-simple-subtitle">{{ summarizeCondition(s.when) }} · {{ s.timezone }}</small></span>
        <span class="policy-library-usage" :data-unused="refs(s.id).groups.length ? undefined : ''" data-schedule-used>{{ usageText(s.id) }}</span>
        <span class="provider-simple-arrow" aria-hidden="true">›</span>
      </button>
      <p v-if="!filtered.length" class="service-list-empty" role="status">没有匹配的时段</p>
    </div>
    <div v-else class="policy-library-empty"><h2>先定义“什么时候”</h2><p>例如“DeepSeek 高峰：工作日 09:00–12:00、14:00–18:00”。规则组用它决定走哪个分支。</p><button type="button" class="primary-action" data-new-schedule-empty :disabled="editDisabled || !document" @click="startNew">新建时段</button></div>

    <DetailDialog :open="dialogOpen" :title="dialogTitle" :opener="opener" :before-close="beforeClose" close-label="关闭时段详情" data-schedule-dialog @close="closeDialog">
      <template #icon><PolicyLibraryIcon kind="schedule" /></template>
      <template #subtitle><span>{{ dialogSubtitle }}</span></template>
      <template #actions><button v-if="detail" type="button" class="text-button" :data-edit-schedule="detail.id" :disabled="detailDisabled" @click="openEdit">编辑</button></template>

      <div ref="scheduleBody" class="schedule-dialog-body" @focusin="rememberBodyFocus">
        <div v-if="discardOpen" ref="discardPrompt" class="tg-detail tg-delete" data-discard-confirm>
          <p>放弃修改？</p>
          <div class="tg-inline"><button ref="discardCancel" type="button" data-discard-cancel :disabled="busy" @click="cancelDiscard">取消</button><button type="button" class="danger-outline" data-discard-confirm-yes :disabled="busy" @click="confirmDiscard">放弃修改</button></div>
        </div>

        <template v-if="imports.length">
          <p class="tg-note">旧模板没有时区，先按本机时区填好，可以逐个改。</p>
          <div v-for="s in imports" :key="s.id" class="tg-detail schedule-import-item" data-import-item>
            <label class="tg-field"><span>时段名称</span><input maxlength="64" :value="s.name" :disabled="busy" @input="flow.updateSchedule({ ...s, name: ($event.target as HTMLInputElement).value })" /></label>
            <div class="tg-field tg-zone-field"><span>时区</span><TimezoneSelect :model-value="s.timezone" :disabled="busy" @update:model-value="flow.updateSchedule({ ...s, timezone: $event })" /></div>
            <p class="tg-note">{{ summarizeCondition(s.when) }}</p>
          </div>
        </template>

        <template v-else-if="draft && projected">
          <ScheduleEditor :schedule="draft" :disabled="disabled || busy" :flow="flow" :debounce="debounce" @update:schedule="flow.updateSchedule" />
        </template>

        <template v-else-if="displayed">
          <section class="schedule-detail-section" aria-label="条件">
            <h3>条件</h3>
            <p>{{ summarizeCondition(displayed.when) }}</p>
            <p class="tg-note">时区 {{ displayed.timezone }}</p>
          </section>
          <p class="schedule-state" :class="{ 'schedule-state-muted': previewState.status !== 'ready' }" role="status" data-schedule-now>{{ stateText }}</p>
          <section class="schedule-detail-section" aria-label="使用它的组和路由">
            <h3>使用它的组和路由</h3>
            <div class="schedule-tags">
              <button v-for="id in refs(displayed.id).groups" :key="id" type="button" class="schedule-tag" :data-jump-group="id" :disabled="busy" @click="navigateGroup(id)">{{ groupName(id) }}</button>
              <button v-for="id in refs(displayed.id).links" :key="id" type="button" class="schedule-tag" :data-jump-route="id" :disabled="busy" @click="navigateRoute(id)">路由 {{ id }}</button>
              <span v-if="!refs(displayed.id).groups.length && !refs(displayed.id).links.length" class="tg-note">还没有组或路由用它</span>
            </div>
          </section>
          <PolicyBlocked v-if="deleting === 'blocked'" :title="`${displayed.name} 还在使用中，不能删除`" :routes="refs(displayed.id).links" :groups="refs(displayed.id).groups.map(groupName)" @jump="navigateRoute" @close="deleting = ''" />
          <div v-else-if="deleting === 'confirm' && shown" class="tg-detail tg-delete" data-delete-confirm><p>删除时段 {{ displayed.name }}？会立即写入配置。</p><div class="tg-inline"><button type="button" :disabled="busy || !!deleteWrite" @click="resetDelete">取消</button><button type="button" class="danger-outline" data-delete-confirm-yes :disabled="detailDisabled" @click="confirmDelete(shown.id)">删除</button></div></div>
          <p v-if="detailIssue" class="tg-invalid" role="status" data-delete-error>{{ detailIssue }}</p>
          <p v-if="deleteWrite && flow.message.value" class="tg-note" role="status">{{ flow.message.value }}</p>
        </template>
      </div>

      <template #footer>
        <div class="policy-dialog-actions">
          <template v-if="session">
            <span class="tg-note" data-policy-note>生效后立即写入配置</span>
            <PolicyActions class="schedule-policy-actions" :flow="flow" :disabled="disabled" />
          </template>
          <button v-else-if="displayed" type="button" class="text-button" data-tone="danger" :data-delete-schedule="displayed.id" :disabled="detailDisabled" @click="askDelete(displayed.id)">删除时段…</button>
        </div>
      </template>
    </DetailDialog>
  </section>
</template>
<style scoped>
/* Row, toolbar and list surfaces come from the shared services vocabulary.
   This file only lays out the dialog's own content and the small tag buttons. */
.schedule-dialog-body { padding: 18px 26px 20px; display: grid; gap: 14px; min-width: 0; }
.schedule-detail-section { display: grid; gap: 5px; padding-top: 16px; border-top: 1px solid var(--border); min-width: 0; }
.schedule-detail-section:first-child { padding-top: 0; border-top: 0; }
.schedule-detail-section h3 { margin: 0; font-size: 13px; font-weight: 500; }
.schedule-detail-section p:not(.tg-note) { margin: 0; font-size: 13px; overflow-wrap: anywhere; }
.schedule-state { margin: 0; font-size: 12px; line-height: 1.6; }
.schedule-state-muted { color: var(--muted-text); }
.schedule-tags { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; min-width: 0; }
.schedule-tag { padding: 1px 7px; border: 1px solid transparent; border-radius: 4px; background: var(--subtle); color: var(--ink); font-size: 11px; line-height: 1.6; }
.schedule-tag:hover:not(:disabled) { border-color: var(--border-strong); }
.schedule-import-item { display: grid; gap: 4px; }
/* The legacy-template prompt is one wrapped line: sentence then both actions. */
.policy-import-line { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; }
.policy-import-line p { flex: 1 1 260px; margin: 0; }
.policy-import-line button { flex: none; }
/* PolicyActions keeps its issue list and controls inside the shared fixed
   footer, without repeating its standalone section border there. */
.schedule-policy-actions { margin: 0; padding: 0; border: 0; }
@media (max-width: 480px) {
  .schedule-dialog-body { padding: 16px 18px 18px; }
}
@media (pointer: coarse) {
  .schedule-tag { min-height: 44px; }
}
</style>
