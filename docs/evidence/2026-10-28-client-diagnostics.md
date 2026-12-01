# D：应用连接诊断

日期：2026-10-28。同一功能分支和未提交差异；当前DB004由B提供，D不增加持久化版本或用户配置写入。

Core在host/origin、data-token认证通过后严格解析可选`X-ModelRouter-Client`：缺失为未归属，唯一有效值`opencode`，重复/未知/超长值400。标记不参与session HMAC、权限、路由或模型；上游组装明确移除它。只存两个内存观察（opencode和unattributed）：最近时间、可空request/endpoint、准入结果、终态；请求开始即更新，旧完成只能更新仍拥有最新ticket的记录。错误token不污染观察；验证拒绝和失败请求仍可证明到达。重启清空。

GET `/api/v3/clients/activity`为认证后的本地内存读，空body/query，响应16KiB，不读key、不发模型请求、不扩大512KiB快照；Rust/TS只允许固定端点。没有标记的旧配置不被猜作OpenCode；404单独提示升级。

官方格式本日核对：[v1 options.headers](https://dev.opencode.ai/docs/providers)、[v2 provider.headers](https://dev.opencode.ai/v2/docs/models/)。打印片段/预览分别放在正确位置，保留原有预览、CAS备份和显式写入；本次测试没有修改真实OpenCode。受控C5片段检查同步为严格单一marker白名单，仍拒绝额外token/路径错误。

Rust检查增加可选安全evidence（版本、检查时间毫秒、两个摘要）。只哈希规范化本机baseURL、路由IDs、marker、key引用类型；key值、文件路径、env值及其他字段完全不参与。摘要仅供同窗口变化比较，不用于认证/持久身份。当前实现用标准库DefaultHasher避免新运行时依赖。首次良好检查建立基线，版本/连接epoch变化清空，后续变化提示偏移；显式写入并再次检查良好后更新。读取失败保持error，不能当absent。

GUI分别展示配置与流量：配置通过但无流量为中性；失败请求也算已观察到。显示本次Core启动范围和原始观察时间；时钟回拨显示绝对时间。沿用一个30秒可见页计时器，不增加SSE；HTTP查询隐藏/断开/epoch/版本变化时取消并屏蔽迟到结果。原生IPC不能撤销已发出的调用，使用ticket拒绝迟到结果。保留既有启动时一次本地配置检查供顶栏状态使用，其后周期读取仅可见页运行。

当前验证：Go客户端/header/认证/collector/控制测试PASS；完整app/control/upstream初轮PASS。Rust安全projection和读取错误聚焦PASS，旧检查测试的details增加“旧接入未标记”说明后复验中。GUI初轮906/906 PASS，额外迟到结果/旧Core/隐藏页聚焦50/50 PASS。真实Core+本地fake覆盖成功、失败、无标记、错误认证、非法marker、同session和重启清空；需等待正式snapshot更新后比较session，不能把缓存尚未发布误判为身份变化。上游503沿用原安全归一化502，测试不改变既有错误策略。最终命令与结果随本阶段完成补记。

NOT_RUN：真实OpenCode进程与重启、真实供应商key/推理、物理GUI窗口。未安装、提交、合并或发布。

最终D自动验证：verify fast PASS（含284 TUI）；verify integration PASS（含兼容样本）；聚焦Client race PASS；GUI908/908与build PASS；Rust140/140、clippy、fmt PASS。源码/测试均未提交，独立整批审阅待E完成。

整批 B–E 的独立审阅、修复、最终验证与延期项统一记录于 [Magpie交接](2026-10-28-magpie-adoption.md)。本阶段上文的计数是阶段时点证据，不代表最终总数。
