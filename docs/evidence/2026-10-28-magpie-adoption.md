# Magpie adoption A–E handoff

当前工作位于 `model-router-magpie-compatibility` 的
`feat/magpie-compatibility-corpus`，HEAD仍为
`20ea514c6fef414a38afef0eda7ba871fc46d18e`，全部改动未提交。
未执行 push、合并、安装、用户状态迁移、默认应用启动或发布。

|阶段|实现结果|专项证据|
|---|---|---|
|A|保留已接受兼容样本与 identity 修复；28个新增文件哈希不变，原兼容门禁保留|[兼容语料](2026-10-27-chat-compatibility.md)|
|B|保留历史查询、过滤/分页与请求准入 decision 解释|[请求历史](2026-10-28-request-history.md)|
|C|显式模型列表获取、models.dev 声明/价格匹配、逐字段接受建议导入；不自动改路由|[模型目录](2026-10-28-model-catalog.md)|
|D|OpenCode 配置/流量证据分离、安全变化摘要、非法标记提示、Core寿命内观察|[连接诊断](2026-10-28-client-diagnostics.md)|
|E|被动健康、逐路由显式策略、最多两次派发、head CAS与终态屏障、尝试历史和用量|[受控故障转移](2026-10-28-controlled-failover.md)|

故障转移默认关闭；仅未提交的HTTP429/502/503/504允许一次备用派发。
取消、transport错误、200/SSE协议错误、配置变化或drain不得触发后续派发；
冷却跳过不消耗次数，全部冷却不强行探测。手动/目标组全局选择不被备用成功覆盖。

原 A–E 批次独立整体审阅：0 Critical、3 Important、1 Minor。三个 Important 在一次修复中
分别通过回归 RED→GREEN：未提交且落盘失败写安全503；凭据观察携带I/O前序号与
不透明claim，旧key不得删除新冷却（包括跨模型）；非法/重复OpenCode marker
提示处理，缺失marker保持兼容。当时修复以测试验证，未进行第二次审阅。

原延期 Minor 已在后续授权中修复：历史attempt用量超出JS安全整数范围时投影为null，
数据库仍保留精确int64，详情及正常字段继续显示，未知累计量不变成0。
该次验证为fast、完整integration、四包聚焦race、GUI913项及build通过；
见[安全整数修复证据](2026-10-28-history-safe-integer-projection.md)。该项不再延期。

审阅未再次裁定A（用户已接受，且本轮已验证保留），未裁定真实计费/真实OpenCode/
物理GUI，未裁定当前不存在的隐私模块。这些边界继续保留，fake、编译与单元测试
不作为真实供应商或物理应用验收。

执行取舍：保持旧配置PUT的revision/auth keep和单次保存；缺省failover字段保留
旧策略，显式false关闭；私有router升级v3/数据库升级005，无新运行时依赖，冻结
TUI v2不变。旧二进制回滚需要停止Core并恢复匹配的整份state与router备份。
目录获取独立HTTP1且禁连接复用以避免隐式GET重放；公开目录仅存校验后公开JSON，
provider回复与key只在内存。健康identity按provider配置与私有key身份，不因无关
路由编辑清冷却；控制读取不读取key。元数据重试复用已有有界队列，绝不保存正文
或重发网络。已有保守中断恢复活动时间语义保留。

原整批自动验证（安全整数后续修复前的源码）：fast、integration（含A兼容样本）、完整race、verifier/selftest、GUI912项及build、Rust142项及clippy/fmt均PASS；platform通过，optional native-tui-package因缺少既有产物NOT_RUN。完整race保留原10000条/500ms容量断言，独立容量步骤、其余全部internal和全部integration均为必跑且已通过。源码159文件哈希及A原28文件哈希均无漂移，HEAD未移动。

最终全量复验还发现并修正了10000条快照的500ms边界：公共读取仅扫描所用的绑定
字段；没有attempt记录时走同一WAL快照内的简化统计，混合历史仍保持不重复计量。
原500ms/10000条边界和严格类型检查未放宽，聚焦容量race已通过；最终整套验证
使用修正后的冻结源码重跑。

最终容量门禁采取进程隔离：`verify race` 先在独立race进程必跑原10000条/500ms
容量测试，再完整跑其余internal测试（仅排除前一步已跑的同名重复项），最后跑全部
integration。无测试删除、重试或预算放宽；新增verifier契约测试钉住三步均为必跑。
临时覆盖索引、缓冲复用和无边界投影实验均未采用，采样日志保留于本地执行账本。
这项调度修正发生在独立审阅后，用RED→GREEN契约测试与整套门禁验证，未复审。

2026-10-28最终全量独立审阅另确认4项（1P1、2P2、1P3），已按后续授权修复：错误体完整EOF、实际attempt停滞监视、迟到凭据失败顺序、实际provider搜索。新增回归先红后绿；新鲜fast/integration/完整race/GUI916/build/verifier通过。首次复审提出的两个凭据残留也已补修，最终源码重新通过完整门禁，独立复核无新增可行动P1–P3；结果见[最终审阅修复证据](2026-10-28-final-review-fixes.md)。未提交、合并或发布。
