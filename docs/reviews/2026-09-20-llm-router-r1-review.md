# Local LLM Router R1 — 文档审查报告

日期：2026-09-20 · 对象：MVP 范围、架构、实施计划 R1.0

审查方式：**同一编写者的逐项自审 + 可复现静态检查**。没有调用独立审查代理，也没有进行实际产品代码审查、运行时测试、付费上游验证或三操作系统软件验收。

配套：[范围](../superpowers/specs/2026-09-20-llm-router-mvp-scope.md) · [架构](../superpowers/specs/2026-09-20-llm-router-architecture-design.md) · [计划](../superpowers/plans/2026-09-20-llm-router-mvp-implementation-plan.md) · [检查证据](../../evidence/document-checks.json)

## V01. 审查结论

这套文档可以作为**待用户批准的 MVP 新基线**。本轮已经把“功能范围小”与“实现契约详细”区分开：核心仍是两条上游路线，不包含 OAuth、动态配额、智能宿主选择或 Coding CLI 管理平台。

本次发现并登记的文档缺口已在主文档中修正。该结论只表示这些已发现缺口在文档层面有了确定处理，不是“未来实现零缺陷”的保证；剩余外部兼容性问题仍由 M0 与发布门槛阻塞。

## V02. 审查边界与证据等级

| 层级 | 本次做了什么 | 不能推导什么 |
|---|---|---|
| 用户目标 | 对照本次会话的缩减要求、技术偏好、未来跨平台目标 | 用户已批准所有本轮新增的精确默认值 |
| 外部依据 | 阅读官方文档/仓库，记录来源日期及已取得的 blob hash | 用户安装版本及账户当前权益必然相同 |
| 文档契约 | 逐段检查状态、接口、计价、隐私、任务映射与范围 | 编写出的 Go/Rust/TUI 实现已经正确 |
| 机械检查 | UTF-8、围栏、相对链接、JSON/TOML、Go 语法、ID 覆盖和例子计算 | Go 类型检查、TypeScript 编译、跨语言 SDK 完整性 |
| 产品实测 | 未进行 | 模型调用成功、工具往返无损、没有重复计费、三系统正式支持 |
| 独立审查 | 未进行 | 第二位审查者或子代理已经复核 |

已检查的外部来源集中在架构 A25；未将当前页面价格写成永久市场事实。尤其不把代码仓库中存在 OAuth 字段当作任意第三方可直接使用该授权的稳定承诺；V1 完全排除 OAuth。

## V03. 对早期方案的明确修订

这些是为了缩小 MVP 与消除误导而采取的设计决定，不伪装成已有产品里的 bug 修复。

| 早期方向 | R1 决定 | 原因 |
|---|---|---|
| Go/Direct/OpenRouter 三目标 | Go/OpenRouter 两目标 | 足以验证最初设想 |
| 通用 policy engine、quota protection | 一个固定时段策略 | 没有真实使用证据支持更复杂决策 |
| 首字节前自动 failover | 零自动 retry/fallback | 减少重放、费用和提交状态的不确定性 |
| TUI 直接从 SQLite 取状态的简图 | 只读 control API + full snapshot SSE | 数据库和在途状态只由 Core 管理 |
| 复用所有账号/短期 OAuth | 仅显式 env/OpenCode API-key 来源 | 避免 refresh、授权和多 owner 问题 |
| 六页面、写 Settings、命令面板 | 三个只读视图 | 不开发第二套配置编辑事务 |
| launchd/systemd/Task Scheduler 安装 | 用户手动运行前台服务 | 跨平台不等于同时建设三套服务管理器 |
| 编译成功即支持所有平台 | 原生验证前置、支持等级随证据发布 | 原生库、终端、ACL 不能靠交叉编译证明 |

## V04. 本轮自审发现及修正

严重性是对实施歧义/误导风险的分级，不是生产漏洞评级。下表状态“已修正文档”只指指定章节的契约修订。

| ID | 级别 | 原始缺口或风险 | 修正与位置 | 状态 |
|---|---|---|---|---|
| RV01 | Minor | Scope 使用 source，而架构使用 credential_source，可能产生不可用配置 | Scope S05、架构 A06 与 T02/T04 统一精确字段 | 已修正文档 |
| RV02 | Important | snapshot 的 settings={} 和 usage={} 示例没有完整必需字段，前后端可能各自猜结构 | A17 增加完整空态、DTO 字段/枚举/null、counts、数据不可用语义；T12 同步 | 已修正文档 |
| RV03 | Important | 完成队列满后继续无限接纳会漏算用量，并让遗留 inflight 行绕过清理上限 | A15.2、Scope AC18、T09/T11 规定 degraded 锁存、在途只结束、新接纳 503、重启恢复 | 已修正文档 |
| RV04 | Important | 先减少在途数、后异步更新活动时间，可能在 TTL 边界错误换路；迟到完成可能污染下一 generation | A08.3 与 T09/T11 明确同 session 锁、内存活动时间、generation 匹配和 MAX 更新 | 已修正文档 |
| RV05 | Important | 崩溃恢复可能把发现时间填为真实完成时间，误导 latency/usage | A08.3、A15 增加 recovered_at；finished/duration 保持未知；清理按明确替代时间 | 已修正文档 |
| RV06 | Important | “按派发时间计价”没有确定采样点，可能被实现者当成绑定创建时间或上游账单时点 | A09/T09 在 credential 后、Start 前冻结派发准备时间与价格；声明跨边界估算误差 | 已修正文档 |
| RV07 | Important | 请求保留上限与“完整今日总消费”表达冲突；仅显示 50 条也可能误作统计源 | A16/A17、Scope S07、T10/T14 明确对全部保留行汇总、coverage=retained_records、未知分列 | 已修正文档 |
| RV08 | Important | state 已有 DB 但丢失 HMAC secret 时，自动生成会让旧会话全部变成新身份 | A19、T03/T15 明确拒绝自动再生，要求用户处理不完整 state | 已修正文档 |
| RV09 | Important | 共享接口表与任务签名不一致；独立 Bind 接口可能使绑定与请求开始分裂事务 | P03/P03.1 统一 Prepare/Start/LoadBinding/Normalize/Run，绑定只经统一协调流程落盘 | 已修正文档 |
| RV10 | Important | 凭据隔离示例检查一个从未输入的 Go key，可能形成无效绿灯 | T05 改为两目标真实合成输入，并要求网关恶意下游 header 的额外集成断言 | 已修正文档 |
| RV11 | Important | 只读 TUI 的 live-verified 状态没有结果写入来源，可能诱导增加隐藏写 API | A17/A18/T14 删除该状态；只显示本进程最近凭据读取结果，live doctor 结果留在命令输出 | 已修正文档 |
| RV12 | Minor | 多处文件路径省略父目录，keymap/helper 未列出，跨任务可能写错位置 | T02–T17 将文件路径展开，加入 keymap/test-fixtures，脚本置于独立命令目录 | 已修正文档 |
| RV13 | Important | 可选 price snapshot 只提概念，缺少字段、有效期和跨 band 缺价语义 | A06.4–A06.5、T02/T10 增加三 section、日期半开区间、十进制/溢出/null 与单独 revision | 已修正文档 |
| RV14 | Minor | 完整配置示例与首次 init 模板含义混在一起，容易默认自动采用未确认宿主 | A06/A21、T15 区分可理解示例与空 provider_slug 的待配置模板，不自动选商家 | 已修正文档 |

此外统一了表述：会话绑定不锁价格；key locally_available 不等于远端鉴权成功；只读 TUI 连接重试不等于模型请求重试；本地一次派发不等于上游 exactly-once 计费；Go 用量等值不能与 OpenRouter 支出相加冒充现金总额。

## V05. 自动文档检查

工具：[verify_docs.py](../../tools/verify_docs.py)。需要 Python 3.11+；本次环境有 gofmt，因此还执行了 Go 代码片段语法解析。运行：

```bash
python tools/verify_docs.py
```

结果的机器可读证据为 [document-checks.json](../../evidence/document-checks.json)。脚本逐项记录结果，而不是只打印一个无明细 PASS。本次完整包校验结果为 **59/59 项通过，0 项失败**；这些项目均属于文档检查范围。

检查包含三主文档和辅助文档的编码/链接/代码围栏；3 段 JSON 和 3 段 TOML 可解析；15 段 Go 代码的语法可解析；22 个需求、30 个验收条件、18 个任务唯一且有覆盖；14 个来源标识无未定义引用；示例时段与 snapshot 的下次边界一致；费用例子得到精确的 77,700 纳美元；所有实施 checkbox 保持未勾选。

**代码片段的语法通过不是可编译产品。** 示例仍须在实际项目中补齐本任务声明的类型、imports 和 test helper，并经历真实 RED/GREEN。TypeScript 示例本次未做运行时/type-check。概念关键词检查也不能证明语义正确，相关语义由 V04 的人工自审承担。

初次执行有两个交付完整性失败：README/审查报告尚未生成，以及指向审查报告的相对链接尚不存在；主文档的其余检查通过。保留 [初次记录](../../evidence/document-checks-initial.json)，最终以文档包完成后的检查为准。不把这个初始状态描述为产品测试失败。

## V06. 覆盖与范围闭合

| 对象 | 本版数量 | 覆盖方式 |
|---|---:|---|
| 产品需求 | 22 | Scope R01–R22，每项映射至少一个实施任务和验收条件 |
| 验收条件 | 30 | Scope AC01–AC30，计划 P22 有正向与反向追踪 |
| 实施任务 | 18 | T01–T18，每项有文件、输入/产物、失败测试与退出门槛 |
| 阶段 | 6 | M0–M5，不将未来 OAuth/通用路由能力混入阶段 |
| 来源登记 | 14 | 架构 A25，记录时效与证据限制 |

按范围逐项审阅，没有为 Deferred 功能新增价格目录表、OAuth 表、provider 插件系统、远程控制或 service-manager 层。保留的只读 API、实例锁、限流/资源上限属于这条代理链的必要安全边界，而不是新业务平台。

## V07. 仍需验证的外部事实与发布门槛

以下不是可以被文字“修好”的错误。它们保持待验证，且不应被标成实现完成。

| 门槛 | 最早任务 | 证据 | 未通过的后果 |
|---|---|---|---|
| G01 当前 OpenCode 的主/辅助请求有稳定 session | T01 | 固定版本 + 合成 headers/行为 fixture | 不启用该客户端版本，不能猜身份 |
| G02 两上游同代模型与 reasoning/tool 历史兼容 | T01/T05 | streaming/nonstreaming 两轮工具往返 | 修订 profile 或重新批准范围，不静默丢字段 |
| G03 OpenRouter 所选宿主符合价格/参数/隐私约束 | T01/T18 | 官方目录 + 用户授权 live 请求 | 不采用无效 slug，不自动换到未批准托管方 |
| G04 Go 时段/费率/控制台行为仍与记录相符 | T01/T10 | 核对日期和具体来源 | 没有有效单价则金额 N/A，不推导官方剩余额度 |
| G05 锁定的 Bun/OpenTUI/native 产物能在目标平台启动 | T01/T17 | 原生 runner、隔离 PATH、实际终端 | 对应平台保留未验证或不发布 |
| G06 Windows ACL、进程锁、信号/退出与各平台最低 OS | T03/T17 | OS 级权限与终端/VM 实测 | 不以成功编译宣布正式支持 |
| G07 实际使用的收益与代价 | T18 | 高峰、低峰、跨界长会话试用 | 不宣称节省金额，不据想象升级 quota engine |

尚未取得真实仓库路径和正式执行批准；当前不应初始化产品仓库、推送 main、导入实际密钥或启动任何付费验证。

## V08. 建议批准时关注的四项决定

请重点审阅：V1 是否接受零自动 fallback；Settings 是否接受只读和修改后重启；OpenAI OAuth 是否继续完全排除；Linux/Windows 是否先按已测预览分发而不扩大为三系统完整运维管理。

这些是本次收缩范围的核心取舍。确认之后，再按实施计划从 M0 开始。其余未来设想无需在第一版通过预建框架实现。
