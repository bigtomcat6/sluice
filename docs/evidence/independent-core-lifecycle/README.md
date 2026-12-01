# 独立 Core 生命周期：实现与证据边界

当前源码支持从私有 runtime 暂存/运行 Core，GUI 退出与 Core 停止独立。
首次从旧 App 内 Core 迁移仍需正常停止；以后可退出 GUI 后替换 App，运行中的
Core 版本可与 GUI 不同。自动空闲升级要求精确格式和实际来源/目标配对；当前
正式配对为空，自动预约禁用，旧版、未验证或不兼容 Core 继续服务。

有合格配对时，持续忙碌会一直等待；切换期间短暂不可用。管理器崩溃后预约
暂停至恢复，激活后不自动降级。runtime 的实际存储/保留和登录行为见
[发行说明](../../macos-release.md)；已发布版本当前没有自动垃圾回收。

包构建在外壳签名前从刚构建 Core 的正常 describe 冻结 contract 和描述资源。
检查包时不执行其中 Core；静态构建事实、代码摘要、架构和资源必须一致。
`-trimpath=true` 可使 Go 省略静态 linker version/commit；此时身份依据实际
build describe、冻结资源、代码摘要及签名检查，不声称观察到省略的字段。
最终签名 raw digest/build ID 由 Stage 计算，不能由签名前描述推导。

Task13 接入产品打包与必要的纯 Python 断言；下表另记录本地不同源码 Core
的数据/API 运行结果。现有原生 fixture、
Source/Go/native 标记及 handoff 文档只属于各自具名范围，不能作为正式
A/B 兼容配对、原生覆盖或最终签名包验收证据。仅补齐单条私有原生入口；Task12 的
其余扩展矩阵仍暂缓。

| 验收项 | 本次状态 |
| --- | --- |
| 先前纯 Python 包源码/解析器检查 | 历史 PASS：Python 3.9，5 项，0 failure/error；[原源码哈希与结果](package-source-check.json)，早于 trimpath 修正 |
| 当前 trimpath 必要回归 | PASS：Python 3.9，原第五项方法，0 failure/error，0.004s；[当前两个源码哈希及结果](native-core-data-check.json) |
| 实际 Go 编译输出检查 | PASS：正常 Go 1.27.1 A/B 输出已检查，识别 trimpath 省略 linker 字段；不含签名复制验收 |
| 本地不同源码 Core A→B→A 数据/API | PASS：66.14s；[具名运行结果](native-core-data-check.json)，bare/custom 身份，未经过 GUI/manager 编排 |
| 签名文件复制/执行 | NOT_RUN |
| 私有 fixture App 替换 / manager 端到端切换 | PASS：源码 10d3cec（macOS 26.7.1），调试 fixture 连续两次；详见下方“GUI 经真实 manager 启停”。不是正式签名 App |
| GUI 经真实 manager 停止/启动/重启 | PASS：同上两次，卡片与菜单栏入口逐 step 见下表 |
| 物理键鼠操作 GUI 启停 | NOT_RUN；卡片经 WebView 内点击，菜单经真实 NSMenuItem 程序化触发 |
| GUI 确认框按下取消 | NOT_RUN；本模式只走确认路径 |
| 正式签名 App 替换 | NOT_RUN；本次 B 候选已签名/公证，但正式暂存因缺少干净源码的 release 验证记录而拒绝 |
| 正式发行 A/B 双向配对 | NOT_PROVEN；正式配对为空，自动预约禁用 |
| 当前本地候选 Developer ID 签名/公证 | PASS：App/DMG Accepted、staple、Gatekeeper、只读挂载核对与卸载通过；[记录](native-signing-check.json)。不是可用正式发行包 |
| 用户状态迁移、真实提供商、系统登录 | NOT_RUN |

本地 A 为历史 HEAD14fc 的干净源码，B 为同一真实 commit 上的当前 dirty 源码；
Go source manifest 和 binary hash 均不同，未虚构第二个 Git commit。正常构建
以未暂存本地 custom 身份运行。实测 35.013s 流请求期间 StopIfIdle 返回 409，
后续请求继续获准；自然空闲至少 30s 后校验到 clean maintenance receipt。
B 激活前返回 503，Activate 返回 202 后服务恢复；A→B→A 记录数 2→3→4，
两项 session binding、schema/migration ledger、配置及合成 API key 保留。
六个直接持有的子进程均 join 且 exit 0；不声称全局或后代进程全部消失。
SQLite 文件 mode0644 位于已验证 0700 私有 state 目录中，不声称数据库本身为 0600。
该本地 Core 数据/API 证据不构成签名 App 复制、GUI/manager 切换或正式发行配对。


`smoke_upgrade` 保留合成副本、锁和正常停止前提；新的
`smoke_live_core_upgrade` 已接通 canonical debug/tag fixture runner。它以独立数据根中
真实 A→B→A 读取及原始句柄清理为私有配对前提，再在新原生根中使用实际 GUI 控件与
manager 生命周期完成替换/重连/切换。它不接受普通签名 App 作为 fixture，也不生成
正式配对；输入缺失返回具体 NOT_RUN，执行后的错误返回 FAILED。
[输入资源与调用说明](../../../scripts/release/NATIVE_UPGRADE.md)列出必要产物和 seed。

## GUI 经真实 manager 启停

`smoke_live_core_upgrade` 现在按顺序跑三个独立根：A→B→A 读取、原生替换、Core 启停。
第三个根由 Guardian 直接拉起真实 manager，GUI 以 `core_controls` 模式操作现有控件；每一步
都要求原生回执，`停止` 要证明 Core 不再运行，`启动`/`重启` 要证明 PID 与 started_at 都换新。
只用隔离目录、合成凭据和假上游，结束时数据库行和凭据字节不变。

两次运行都基于源码 10d3cec，三个根清理全部通过，无残留进程；`formal_signed_pair` 仍为 NOT_RUN。

| step | 第一次 | 第二次 |
| --- | --- | --- |
| mounted | PASS，Core 47184 | PASS，Core 47776 |
| card_stop（确认） | PASS | PASS |
| card_start | PASS，Core 47214 | PASS，Core 47803 |
| card_restart（确认） | PASS，Core 47239 | PASS，Core 47849 |
| menu_restart（确认） | PASS，1 次菜单点击 | PASS，2 次菜单点击 |
| menu_restart_result | PASS，Core 47333 | PASS，Core 48011 |
| menu_stop（确认） | PASS，1 次菜单点击 | PASS，1 次菜单点击 |
| menu_stop_result | PASS | PASS |
| menu_start | PASS，1 次菜单点击 | PASS，1 次菜单点击 |
| menu_start_result | PASS，Core 47404 | PASS，Core 48090 |

第二次的 2 次菜单点击是页面在按下确认前关闭了确认框（“状态已变化，请重新确认”），探针重新打开后
确认；回执如实记录次数。探针只对明确的 rejected 回执或这种未按下确认的关闭重试，IPC 超时直接失败。

这是调试 fixture 证据，不证明正式发行配对、GUI 造成的 manager 父进程丢失或故障场景。
