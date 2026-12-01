<script setup lang="ts">
import {computed,ref} from 'vue';
import {sanitize} from '../control/display';
import CheckRow from './CheckRow.vue';
import {CORE_BUILD} from '../control/build-info';
import {describeCode} from '../transport/safe-code';
import type {Snapshot} from '../control/api/schema';
import type {useCore} from '../composables/useCore';
import type {ManagedCoreController} from '../composables/useManagedCore';
const props=defineProps<{snapshot:Snapshot|null;connected:boolean;label:string;core:ReturnType<typeof useCore>;managed?:ManagedCoreController;blocked:boolean;guiExitBlocked:boolean;migrationNeeded:boolean}>();
const status=computed(()=>props.managed?.status.value),candidate=computed(()=>status.value?.candidate),job=computed(()=>status.value?.job);
const live=computed(()=>!!props.managed?.actionFresh()&&!!props.managed?.snapshot.value?.connected&&!!props.managed.snapshot.value.core.connected&&status.value?.core.state==='verified');
const currentMetadata=computed(()=>props.connected&&!!props.snapshot&&(!modern.value||live.value&&props.snapshot.core?.pid===status.value?.core.identity?.pid&&props.snapshot.core?.started_at===status.value?.core.identity?.started_at));
const waiting=computed(()=>job.value?.state==='waiting_idle');
const modern=computed(()=>!!props.managed?.snapshot.value?.native_seam);
const available=computed(()=>!!modern.value&&!!props.managed?.actionFresh()&&!props.blocked&&!props.managed?.busy.value);
const currentJob=computed(()=>job.value&&!['completed','failed','restored','cancelled'].includes(job.value.state));
const error=ref('');
async function run(action:()=>Promise<void>){error.value='';try{await action();}catch(e){error.value=`Core 管理操作失败：${describeCode(e)}`;}}
function schedule(){const id=candidate.value?.candidate_id;if(id&&props.managed)void run(()=>props.managed!.schedule(id));}
function cancelJob(){const id=job.value?.operation_id;if(id&&props.managed)void run(()=>props.managed!.cancel(id));}
async function setAuto(event:Event){const input=event.target as HTMLInputElement;const enabled=input.checked;if(props.managed)await run(()=>props.managed!.setAuto(enabled));input.checked=status.value?.auto_policy.enabled===true;}
</script>
<template>
 <article class="card core-service" data-service-card data-service-core data-core-service>
  <h2 tabindex="-1" data-core-heading>Core</h2>
  <section class="core-section" aria-label="Core 运行">
   <h3>运行</h3><p data-runtime-build><strong>{{ label }}</strong> · {{ live||currentMetadata ? '当前 Core' : '保留构建' }} {{ sanitize(status?.core.build?.version??(connected?snapshot?.core?.version:undefined)??'未知') }} / {{ sanitize(status?.core.build?.commit??(connected?snapshot?.core?.commit:undefined)??'未知').slice(0,7) }}</p>
   <p v-if="status&&!live" class="supporting">管理状态：{{ status.core.state }}；保留的构建信息不代表运行事实。</p>
   <p v-if="snapshot&&!currentMetadata" class="supporting">以下地址与配置来自上次快照，可能已过时。</p>
   <dl v-if="live||snapshot"><dt>PID</dt><dd>{{ live?status?.core.identity?.pid:currentMetadata?snapshot?.core?.pid??'未知':'未知' }}</dd><dt>已运行</dt><dd>{{ live&&status?.core.identity?`${Math.max(0,Math.floor((Date.now()-status.core.identity.started_at)/60000))} 分钟`:currentMetadata&&snapshot?.core?`${Math.max(0,Math.floor((Date.now()-snapshot.core.started_at)/60000))} 分钟`:'未知' }}</dd><dt>运行来源</dt><dd>{{ modern?'启动来源未知；注册的启动目标不证明启动来源':core.owned.value?'本 GUI 启动':connected?'其他方式启动':'来源未知' }}</dd><template v-if="snapshot"><dt>{{ currentMetadata?'数据地址':'上次快照数据地址' }}</dt><dd>{{ sanitize(snapshot.settings.data_addr) }}</dd><dt>{{ currentMetadata?'控制地址':'上次快照控制地址' }}</dt><dd>{{ sanitize(snapshot.settings.control_addr) }}</dd><dt>{{ currentMetadata?'配置版本':'上次快照配置版本' }}</dt><dd>{{ sanitize(snapshot.config_revision).slice(0,12) }}</dd></template></dl>
   <div class="action-row"><button v-if="core.showStart.value" data-core-start :disabled="!core.canStart.value||migrationNeeded||blocked" @click="core.start">启动</button><button v-if="core.showStop.value" data-core-stop :disabled="blocked||managed?.busy.value" @click="core.openStop">停止</button><button v-if="core.observed.value" data-core-restart :disabled="!core.canRestart.value||blocked||managed?.busy.value" :title="core.canRestart.value?'停止后重启当前 Core 版本':'无法验证注册版本，请在设置页检查 Core 来源'" @click="core.openRestart">重启当前版本…</button></div>
  </section>
  <section class="core-section" aria-label="Core 更新">
   <h3>更新</h3><p data-app-build>当前 App 构建 {{ CORE_BUILD.version }} / {{ CORE_BUILD.commit.slice(0,7) }}</p><p data-candidate-build>已准备 Core：{{ candidate?sanitize(candidate.build.version)+' / '+sanitize(candidate.build.commit).slice(0,7)+' · '+candidate.state:'尚未准备或无法验证来源' }}</p><p class="supporting">候选准备完成不代表兼容配对已获准；管理器在提交时核验。</p>
   <p v-if="job" data-core-job role="status">{{ waiting?'等待自然空闲：连续 30 秒无业务活动后更新':`更新状态：${job.state}` }}<br>预约操作 {{ job.operation_id }}<span v-if="job.result_code"> · {{ sanitize(job.result_code) }}</span></p><p v-if="waiting" class="supporting">旧 Core 继续服务；持续有请求就持续等待，不会强制制造空闲。{{ connected&&snapshot?`当前业务请求 ${snapshot.status.inflight_requests} 个`:'业务活动未知' }}；未提供可验证的连续空闲时长。</p>
   <div class="action-row"><button data-prepare-core :disabled="!available||!!currentJob" @click="managed&&run(managed.prepare)">准备 App 内置 Core</button><button data-schedule-core :disabled="!available||!live||!candidate||candidate.state==='stale'||!!currentJob&&!waiting" @click="schedule">{{ waiting?'替换空闲更新预约':'空闲时更新' }}</button><button data-update-now :disabled="!available||!live||!candidate||candidate.state==='stale'||!!status?.manual_stop||!!currentJob&&!waiting" @click="candidate&&core.openUpdate(candidate.candidate_id)">立即更新…</button><button v-if="currentJob" data-cancel-job :disabled="!available" @click="cancelJob">取消本次预约</button></div>
   <CheckRow data-auto-policy :model-value="status?.auto_policy.enabled===true" :disabled="!available" title="新版 Core 就绪后自动预约空闲更新" @change="setAuto" /><p class="supporting">关闭自动预约不取消本次预约；取消本次预约不关闭自动策略。</p>
   <p v-if="!modern" class="warning">当前原生管理接口不可用；保留独立验证的手动操作。</p>
   <div v-if="managed?.uncertain.value" data-core-recent role="status">最近操作 {{ managed.uncertain.value.operationId }}：{{ managed.uncertain.value.state }}。已接受或已发送不代表 Core 已退出；未知结果不会自动重试。</div>
   <ul v-if="status?.recent_commands.length" class="plain-list"><li v-for="receipt in status.recent_commands.slice(-4)" :key="receipt.id">{{ receipt.id }} · {{ receipt.state }} · {{ sanitize(receipt.result_code) }}</li></ul>
   <p v-if="error||managed?.message.value||core.message.value" class="warning" role="status">{{ error||core.message.value||managed?.message.value }}</p>
  </section>
  <slot />
  <section class="core-section" aria-label="退出 GUI"><h3>退出</h3><p class="supporting">普通退出仅关闭 GUI，Core 与已提交的更新预约继续运行。</p><div class="action-row"><button data-gui-quit :disabled="guiExitBlocked||core.guiQuitBusy.value" @click="core.quitGui">退出 GUI</button><button data-stop-quit :disabled="blocked||managed?.busy.value" @click="core.openQuit">停止 Core 并退出…</button></div></section>
 </article>
</template>
