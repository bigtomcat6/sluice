# B：请求历史与历史决策解释

日期：2026-10-28。分支 `feat/magpie-compatibility-corpus`，基线 `20ea514c6fef414a38afef0eda7ba871fc46d18e`，所有修改保持未提交。本阶段保留 A 的已有改动。

新增 DB004 `request_decisions`，在原 StartTurn 事务内记录准入时的 selection、实际绑定提供商、原规则 ID、原评估时间、配置 revision、TTL 和条件真假结果。旧记录没有 trace 时明确 unavailable；规则删除、改名或配置变化不会重解释旧请求。条件最多128项，编码最多16KiB，超限保留合法 JSON 并标记 truncated。只保存白名单元数据，不保存消息、正文、工具参数、原始 session/header 或 key。

历史独立 API：POST `/api/v3/history/requests/query`（请求8KiB、响应256KiB）和 GET `/api/v3/history/requests/{id}`（响应64KiB）。沿用 host/origin/token 认证；只读池期限500ms，keyset 排序为时间降序、request ID 升序，游标绑定 Core epoch、规范化查询与固定 as-of。实时分页可能观察到完成和保留清理；不是数据库快照。保留14天，终态最多50000条，子表随父记录清理。历史 DTO 不进入512KiB全局快照，TUI生成物保持不变。

GUI 使用独立历史列表、显式刷新/下一页和详情，筛选防抖250ms；隐藏、卸载、筛选、epoch变化会取消/拒绝迟到结果。不额外轮询或创建 SSE；旧 Core 404 明示升级。Rust/TS只允许固定历史路径并验证字节界限。

已完成的验证（当前源码的离线 fake 证据）：

- `go run ./scripts/verify fast`：PASS，包含284项冻结TUI测试。
- `go run ./scripts/verify integration`：PASS，包含兼容样本与真实Core/本地fake历史验收。
- `go run ./scripts/verify race`：PASS，internal与integration完整race。
- `bun run check`：B时893/893 PASS；`bun run build` PASS。
- `cargo test`：B时136/136 PASS；clippy与fmt PASS。
- 补充索引EXPLAIN、读池超时、分页期间插入/完成/保留清理、独立响应预算、历史文件哨兵测试，见对应源码；最终结果随后记录。

执行取舍：DecisionTrace使用独立类型化条件数组而非任意JSON字段；增加selected/desired/group-state以准确区分选择与实际绑定。旧迁移001–003字节不变，仅更新“最新版本”测试为004；旧索引逐条验证保留。已有导航测试将只读history POST排除在写操作断言之外，单SSE断言保留。无真实供应商或原生窗口验收，未安装、提交、合并或发布。

升级前必须停止 Core 并备份整个私有 state 目录（包含 SQLite 相关文件和配置/secret）；不要只在运行时复制主db文件。004不支持用旧二进制直接降级。回滚应停止Core并恢复升级前整份一致备份，再启动旧二进制；不要手工删除schema记录或新表伪装003。当前工作未执行任何用户状态迁移或安装。

整批 B–E 的独立审阅、修复、最终验证与延期项统一记录于 [Magpie交接](2026-10-28-magpie-adoption.md)。本阶段上文的计数是阶段时点证据，不代表最终总数。
