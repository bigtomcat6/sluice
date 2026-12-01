# 全年使用日历实施与验证记录

日期：2026-11-02。源码工作区：`model-router-usage-settings-ux`，基线 `905018a`；改动尚未提交。用户批准本会话直接实施，并选择400日/50000筛选分组的有界策略。

## 已实施行为

- DB007 新增冻结请求日期、覆盖元数据、独立全局日总量、筛选父分组和最多两单元的 Token 原始证据。DB001—006 SQL 未改动。
- 原始终态请求按原14天/50000条策略清理，清理前在同一事务归档；任一步失败整批回滚。重复清理不重复累计。恢复/inflight继续遵循既有规则。
- 日总量独立保留400日；所有日期共同最多50000筛选父组/100000单元。淘汰最旧组并单调标记该日筛选不完整；后续写入不恢复假完整。日期高水位避免回拨恢复已过期统计。
- 新增严格鉴权的 `/api/v3/usage/calendar`，合并归档/尚存明细于同一只读事务；Rust typed allowlist、TS decoder、OpenAPI及消费方一起更新。
- 日项只传请求数与权威 `known_tokens` 及其样本状态；原始 input/output仍在持久证据中，短期 summary仍提供完整指标。最大371日日历合法投影实测150712字节，低于262144字节。
- 热点图按简单日期布局，显式表达历史缺口、筛选淘汰、无样本、部分已知与数值不可用。只剩汇总不跳空列表；部分明细下钻有说明，切换范围清除该说明。
- 不可表示的历史请求时间保留原准入行为，日期记NULL，不捏造日期。系统日期边界改变后保留原日统计，对会漏掉/混入记录的范围不提供下钻。

## 存储实测

`TestUsageCalendarStorageFootprint` 使用最终生产 DDL 和 Go SQLite 驱动，在临时库写入50000个父分组、100000个单元，覆盖400个日期，使用最长合法身份字段及双单元签名。临时数据库在测试结束清理。

| 项目 | 实测 |
| --- | ---: |
| 主库页面总字节 | 58458112（约55.8 MiB） |
| 观察到的 WAL 文件字节 | 58652352（约55.9 MiB） |
| 空闲页面 | 0 |
| 父分组/子单元 | 50000 / 100000 |

这是特定合成样本的物理文件观察，不是共享数据库硬字节上限或所有未来写入的峰值证明；样本未同时填满原始明细。实际日期映射、原始请求、既有inflight、备份和其他写入会另占空间。删除后空闲页可复用，不承诺文件立即缩小；没有运行用户库VACUUM。

原先 Python 拟议结构的空间模型保留在[空间模型报告](2026-11-02-usage-calendar-storage-probe.md)，不再用它替代最终 DDL 测量。

## 自动验证

日志均为本轮新运行，位于 `/private/tmp/modelrouter-calendar-*.log`；以下不代表签名发行、安装或物理验收。

| 检查 | 结果/实际边界 |
| --- | --- |
| `go run ./scripts/verify fast` | PASS；最终入口日志 `modelrouter-calendar-fast-verified.log`，含全部 internal 包和284项纯TUI测试 |
| `go run ./scripts/verify integration` | PASS；integration与compatibility入口均通过；日志 `modelrouter-calendar-integration-final.log` |
| 新calendar真实隔离Core流程 | PASS；空日历、一次假上游请求后总请求数1；`modelrouter-calendar-integration-smoke-final.log` |
| Calendar迁移/归档/查询/上限/回拨/身份矛盾 | PASS；包括5阶段回滚、跨午夜后重开、parent/child身份冲突拒绝、A→B分筛选及Other归档前后不变 |
| 最终聚焦race | PASS；`go test -race ./internal/control ./internal/store -run 'TestUsageCalendar\|TestOpenAPIMatchesDTO' -count=1`，日志 `modelrouter-calendar-race-final-contract.log` |
| 完整race入口 | 未通过；长运行编译的旧10字段DTO与实施中压缩为8字段的OpenAPI混用（该命令在合同压缩前启动，总32分51秒），`TestOpenAPIMatchesDTO`失败；最终合同补跑通过。不得将该入口记为PASS；其余internal race包随后均通过；原入口保留FAIL，不能称为完整最终入口PASS |
| race集成补跑 | PASS；原入口因internal失败未进入的集成部分，以最终合同单独运行 `go test -race -p=1 -timeout=30m ./tests/integration -count=1`，184.306s；`modelrouter-calendar-race-integration-final.log` |
| 归档在日历读事务中途提交 | PASS（race）；确定性边界触发实际并发清理，读到同一快照的1请求/13 Token；后续读归档结果相同，1.567s |
| GUI `bun run check` | PASS，最终1493项；`modelrouter-calendar-gui-delivery.log` |
| GUI `bun run build` | PASS，最终`modelrouter-calendar-build-delivery.log`；保留已有>500kB chunk提示 |
| Rust `cargo test -- --test-threads=1` | PASS，395 passed / 0 failed / 1 ignored；规范私有TMPDIR；`modelrouter-calendar-native-final.log` |
| Rust `cargo clippy -- -D warnings` | PASS；`modelrouter-calendar-clippy-final.log` |
| Rust全crate `cargo fmt --check` | 未通过，仅既有 `lifecycle_probe/coordinator.rs`、`lifecycle_probe/fixed_stdio.rs` 格式差异；未格式化这些无关文件 |
| 根 `bun x tsc --noEmit` | PASS；依锁文件补齐缺失根依赖，未改变package/lock版本 |
| `git diff --check` | PASS；最终收尾再检查 |

本轮早期失败及处置：缺失/受限默认Go缓存改用本轮私有缓存；回环端口使用授权测试环境；根依赖按frozen lock安装；原生fixture的临时路径改为canonical私有TMPDIR后16项复跑通过。DB版本/迁移ledger及物理SQLITE_FULL原始行fixture随新schema更新；全fast中一次独立supervisor锁屏障抖动聚焦复跑通过，最终完整fast也已通过。

完整race在合同压缩前启动，不能代表最终树完整入口的PASS；最终针对实际变更的race补跑用于验证最终代码。没有从该失败推断出data race，亦没有把失败省略。

## 浏览器走查

Browser插件/skill未提供，按frontend-testing-debugging与playwright技能使用已安装Playwright CLI。服务为当前源码的 `127.0.0.1:14217/tests/workspace-preview.html`，全部fakeControl/fakeCore合成数据，不连接真实Core或Provider。

| 场景 | 观察 |
| --- | --- |
| 页面身份/非空/错误遮罩 | 正确预览标题，真实Vue页面非空，无Vite错误遮罩 |
| 1000×700浅色 | 365个当前日期格，日历高度192.625px |
| 640×600深色 | 容器宽506px，内容580px，scrollLeft=74停在最新周；无整页横溢 |
| 键盘 | newest day→ArrowLeft后焦点移到上一周对应日期 |
| `?usage&empty` | 365格仍显示，Tooltip为Token无样本，不把无样本写成Token零 |
| `?usage&pruned&partial`＋Provider A | 250个筛选缺口日，部分未知Token同时保留 |
| 控制台 | 本轮检查无应用error，截图/DOM未见framework overlay |

截图：`/private/tmp/modelrouter-calendar-light.png`、`modelrouter-calendar-dark-narrow.png`、`modelrouter-calendar-empty.png`。这些为任务临时证据，不纳入发行资产。

## 独立审查

按照执行计划做一次独立全改动审查及修复复审（executing-plans / requesting-code-review 工作流，仅review委派，代码在本会话实施）。已修复：前端重算溢出合计、隐藏全零日历/无样本显示、日期边界变化下钻、nullable损坏字段被误认NULL、最大响应预算、窗口外记录混入下钻，以及parent/child分组身份矛盾。对应失败用例后复跑通过；reviewer确认无剩余可操作问题。

## 未执行

未迁移真实用户数据库；未启动默认原生GUI/Core；未进行物理键盘/菜单、签名/公证、安装、发布或合并。代码/文档未提交。无法恢复上线前已经清理的历史；筛选分组超限时，旧日期完整筛选可能少于一年，而全局日总量按400日保留。
