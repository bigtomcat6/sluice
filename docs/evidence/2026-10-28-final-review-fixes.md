# 最终独立审阅：四项修复验收

本文件记录提交前验收时的历史状态；后续提交与当前main整合见[PR交付证据](2026-10-28-magpie-pr-delivery.md)。

状态：4项修复及首次复审发现的2个凭据残留边界均已关闭。最终独立复核未发现新的可行动P1–P3问题。

工作树`model-router-magpie-compatibility`，分支`feat/magpie-compatibility-corpus`，HEAD仍为`20ea514c6fef414a38afef0eda7ba871fc46d18e`。所有A–E、安全整数和本次修复均未提交。未push、合并、安装或发布。

## 最终行为

1. 错误响应以64KiB+1判定边界：只有真实EOF且不超过64KiB，才可能按原策略备用派发。超限、截断和读取错误终结为`upstream_read_failed`，不再发送；完整恰好64KiB仍允许原策略。
2. 停滞监视使用仅供观察的selection副本，采用实际lease.Route和本次attempt起点，共享原selection cell。切换当前目标到B不再按原A取消B；B仍非当前时按其自己的30秒期限处理。逻辑冻结路由、原始选择和全局选择权威不改。
3. 每次实际凭据I/O前分配统一order，普通请求、attempt、续接检查和控制预检共享顺序。本地状态和health失效拒绝旧结果；较新失败仍撤销旧claim，恢复后新读取可建立观察。成功读取在冷却guard前、权限重验后记录；旧配置credential ref的结果不覆盖当前状态或撤销当前health。
4. 请求搜索保留准入provider，并包含active/effective provider，覆盖进行中、完成、失败。

## 回归与独立复核

- 原4项语义RED：8个超限/截断分支、2个watch分支、4个missing/invalid迟到分支、GUI3种状态均按原缺陷失败。初次Go缓存权限失败不计作语义RED。
- 新增边界：完整小响应/恰好64KiB、较新失败撤销旧claim、跨模型有序失效、凭据恢复等仍通过。
- 首次独立复核发现第3项两个P2残留：冷却guard早退丢成功本地观察；旧Switch持有过期ref但读取序号更大时清除新配置冷却。两个正式回归均语义RED→GREEN。
- 真实Switch暂停仅用于/tmp overlay；正式回归调用Switch相同的ResolveSelected入口，没有新增生产测试hook。
- 原审阅4个runtime探针和首次复核2个交叉探针在最终生产实现上均PASS。
- 最终独立复核由未参与实现的`/root/review_four_fixes`执行，覆盖累计12文件修复差异和相关调用链。独立重跑原2个探针、8个顶层回归、session/health定向race全部PASS，两个P2关闭，无新增可行动P1–P3问题。主审广域结果没有冒充审阅者独立执行。

## 最终源码验证

|检查|结果|
|---|---|
|`go run ./scripts/verify fast`|PASS；全部internal +284TUI|
|`go run ./scripts/verify integration`|PASS；完整integration + compatibility|
|`go run ./scripts/verify race`|PASS；必跑容量87.617s，其余全部internal12m42.895s，完整integration2m45.766s，exit0|
|GUI `bun run check`|48文件、916项PASS；后续Go补修未改变对应GUI源码/测试哈希|
|GUI `bun run build`|PASS；同一GUI源码|
|`go test ./scripts/verify -count=1`|PASS；验证器源码未变|
|`git diff --check`|PASS|
|验证后源码哈希、HEAD、index|代码/测试零漂移；HEAD不变；index为空|

Go命令均使用`GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly`，实际工具链Go1.27.1、Bun1.4.2；不是Go1.25完整矩阵。初始sandbox拒绝已有Go缓存访问，获准使用缓存与本地loopback后测试完成，无依赖下载。

完整race保留原10000条/500ms容量断言；独立必跑容量进程、其余全部internal、完整integration三步均通过。未删除测试、放宽预算或增加重试。首次修复候选也跑过完整门禁，其日志与最终补修源码的`final-*.log`分开保存，未替代最终验证。

本轮源码/测试修改限于12文件，涉及app派发、session凭据观察、health有序失效及Requests搜索和回归；数据库迁移、control API/schema、依赖和Rust源码未改。原A–E及安全整数工作保留。

日志、修复前后diff、源码哈希、首轮及最终独立报告保留在本地执行账本`.superpowers/sdd/2026-10-27-passive-health-controlled-failover/final-review-fixes/`。原始运行记录也在`/private/tmp/modelrouter-review-fixes-20261028/`。最终运行使用`final-fast.log`、`final-integration.log`、`final-race.log`；复核残留的RED/GREEN为`re-review-*.log`。

本轮未重跑Rust或原生平台验收；先前Rust结果仅为历史证据。未读取真实key、发送真实供应商请求、运行真实OpenCode、启动默认GUI或迁移用户状态；离线结果不证明真实计费、物理窗口或供应商兼容。
