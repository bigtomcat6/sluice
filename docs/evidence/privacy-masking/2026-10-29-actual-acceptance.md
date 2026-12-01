# 隐私脱敏隔离实测验收 — 2026-10-29

## 结论与质量限制

**P20、P21、P22 在下述固定合成样本和隔离范围内通过，回执经独立复核。** 固定模型识别质量仍有限：四个固定识别用例通过，但每组二十条性能变体只有四条返回覆盖预期人名的模型区间，十六条未返回。八条重复历史的宽泛原始人名区间全部被既有代码式值过滤，原值保持未遮盖；没有策略接受的命中丢失。这些事实未作为性能流程错误隐藏，也不支持普遍准确率声明。

源码、测试和调试探针变更保持未暂存、未提交；未合并、安装应用、发布或修改真实用户服务/账号/OpenCode 设置。只下载了获批固定制品并运行本轮私有实例、假上游和合成样本。

## 运行身份

- 工作树：`model-router-privacy-masking`，分支 `feat/privacy-masking`，HEAD `6f4858255bb18a726f66be527372430c04ff4749`。
- 最终原生与独立性能试验绑定同一脏源码 SHA-256：`65e96fe2ee9ab4fd7244618b9b787ed86fa04a227aed18c69d6202ff1819ff92`，973 个 tracked/非忽略 untracked 文件。两轮运行期间源码均未变化。
- 运行完成后仅同步本报告和状态文档；不是对运行时源码的再修改。测试指纹不包含之后生成的文档。
- 环境：Apple M4 / 10 逻辑核心 / 16 GiB，macOS 26.7.1（25G241）。进程路径/配置/状态/端口隔离；不是整台机器的专用基准环境。
- 模型：`privacy-filter-q8`，1,637,572,192 字节，SHA-256 `80efc1803eda7c095a79741d2008c07e2e0a57b01bac8825fbeb448fd097998c`。
- helper：固定 `pf-v2` / darwin-arm64，归档 SHA-256 `13ea258cc139dd0fc024f8eab70ee3566aa12ce6b5ab71f890b68bc8507159d3`；实际 Mach-O arm64、现有 ad hoc/linker 签名严格验证通过，无 TeamIdentifier；不构成正式分发或公证验收。
- 制品集合 SHA-256：`fa4da70e326b2eddf9e25f8745fa02f363dc1c97dc9f5cd1afc25583f70eacbf`。每个新目录都复制受哈希约束的制品，再由生产 Installer 完整验证；旧 receipt 不是启动凭证。

## 分层结果

| 项 | 实际结果 | 证据范围 |
| --- | --- | --- |
| P20 | PASS | 固定 helper+模型，四个精确识别用例、全新 TokenStore 的 model-only 引擎正例、真实 Backend/Service、取消与各资源 join；后续当前源码性能轮重复同一完整矩阵 |
| P21 | PASS | 实际挂载的 Vue 控制器、Rust 传输和 test-hosted production Core，11 步及数据/控制任务实际完成和 join |
| P22 | PASS | 五组相同输入、各 20 样本，冷进程/热进程未命中/缓存命中分开，8 MiB 规则、八并发、历史缓存、取消、helper 与 Go 试验宿主 RSS |

各模式 JSON 会为未由该模式执行的其他层保留 NOT_RUN，故 CLI 总标签 `PARTIAL`（退出 0）。本结论读取目标层 PASS 和真实回执，不把其他层改写为 PASS。独立性能模式的 P20 行仍是 NOT_RUN；同一真实矩阵对 P20 的当前源码行为仅作补充佐证。

## 性能与资源

下表为 `Engine.Masking` 墙钟时间（毫秒），最近秩 P50/P95；包括试验观测开销，不是 HTTP 总耗时或纯 CPU 耗时。`ModelWait` 仅是队列等待；扣除它后的时间仍包含模型加载和推理。

| 模式 | 样本 | P50 ms | P95 ms |
| --- | ---: | ---: | ---: |
| 关闭脱敏 | 20 | 0.001250 | 0.005625 |
| 仅规则 | 20 | 0.016375 | 0.110916 |
| 模型进程冷启动 | 20 | 2670.096167 | 3057.746750 |
| 模型进程已热、缓存未命中 | 20 | 13.593791 | 14.202375 |
| 模型缓存命中 | 20 | 0.024000 | 0.063625 |

- 同一二十条输入用于全部五组；进程冷启动 20 次，生产缓存重置 40 次在计时区间外完成，热进程身份保持不变。共完成 60 个模型阶段请求。
- 21 次实际 helper 加载的 P50/P95：1317/1721 ms（包括矩阵前的识别/正例加载）。缓存命中墙钟整毫秒值可为 0，是截断结果；上表纳秒来源保留了非零耗时。
- helper 采样峰值：1,416,080 KiB（1382.891 MiB），加载/运行样本 368/30，无采样失败。只涵盖加载、工作负载至计划卸载前；不包含卸载/清理峰值、连续最大值或系统/GPU 总内存。
- Go 试验宿主 RSS：起始 19,424 / 最终 19,936 / 采样峰值 51,040 KiB（峰值 49.844 MiB），681 次采样，涵盖工作负载和 join；不是正式 Core+GUI 的总 RSS。
- 八条重复历史仅提交 1 条 helper 协议文本，重复请求无新增提交；八并发全部完成。总协议提交 54 批/54 文本是 SUBMITTED，不等于完成推理次数（含取消场景）。
- 8 MiB 规则检测耗时 700.315 ms；该样本是规则检测层，不冒充同尺寸的完整 HTTP 验收。
- 取消返回 0 ms（整毫秒截断，不能推断零成本）；Service/Backend/RSS join 累计 17 ms。helper wait/stderr、worker、cache、download 均已 join；不等于内存归零或完全回到起始 RSS。
- 既有近 64 MiB 历史合成夹具约 1.61 GB 匹配索引分配仍是已披露的极端容量关注点；本轮未重跑该压力夹具，不能由上述常规负载推断其 RSS/并发表现。

## 原生流程与边界

原生回执步骤：mounted, saved, preview, ordinary, stream, tools, observed, cleared, cancelled, unloaded, cleanup。

使用显式保存的固定合成用户词并启用真实模型，验证普通/流式回复、两个工具参数还原、记录查看/清空、取消、模型删除和敏感 UI 引用清除。这证明本轮用户词工作流，不证明内置规则会识别保留示例域名。数据/控制任务的完成与取消来自 Rust 实际 task join，最终回执还绑定 nonce、document、源码、host、GUI 和制品身份；Python 不推导协议事实。宿主和 supervisor join 回执均有效，Darwin 已退出进程组处理经实际最小试验与严格拒绝路径回归验证。

不是物理键盘/人工视觉、正式 router 可执行文件启动、打包、OS 容器/服务接入、公证、Windows 或真实提供商验收。

## 精确命令与原始证据

```sh
python3 -B -m scripts.privacy_trial.trial --mode model --run-root /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/codex-model-verified-1a186a0915d --artifacts-from /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/codex-model-035de00bd5344d55ad51137f5625ef5d
python3 -B -m scripts.privacy_trial.trial --mode native --run-root /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/native-3766b2fe10334527bb71f0484b32453d --artifacts-from /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/codex-model-verified-1a186a0915d
python3 -B -m scripts.privacy_trial.trial --mode performance --run-root /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/codex-performance-7385ad74537644218c4be5d1f12dd429 --artifacts-from /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/codex-model-verified-1a186a0915d
```

这些目录已经使用，不能重复作为新运行目录。每个目录保存 `source-manifest.json`、`evidence.json` 及相应私有实际回执；模型/性能另有 `helper-measurements.json`。模型首次 PASS 的源码指纹是 `8330074afb4b5cce8a2fd388a3cc00723e6c0dc5011a616240fafc0b43fe4ea4`；其后仅验收宿主/探针/Python 修正，当前性能轮重跑真实模型矩阵。

## 复核与保留记录

- 新鲜离线门禁：Go 21 包、两组定向 race；GUI 849 测试/43 文件及 build；Rust 138 测试、clippy `-D warnings`、fmt。Go/Rust/GUI 相关生产/测试源码及 manifests/locks 前后一致。最终 Python 18 原生校验 + 16 trial 校验通过。
- 私有详细记录位于 `.superpowers/sdd/2026-10-27-privacy-masking/`：`codex-final-offline-validation.md`、`codex-actual-acceptance-review.md`、`codex-acceptance-completion-report.md`、`codex-actual-runs-2026-10-29.json`。旧离线报告保持历史身份。
- 所有实际失败/中断轮保留，没有用后续 PASS 改写。涉及模型变体漏检、原始/策略接受区间混淆、旧 RSS 零值（精确发生时点未知）、原生缓存初始化顺序、过早 installed 断言、缺少会话标头，以及 macOS zombie-only 进程组 EPERM。
- 一个回执终态 TOCTOU 已由回归复现并修正，但不据此断言它导致了历史 v5 汇总失败；v6 的清理拒绝由闭合诊断及独立自有进程最小复现定位。
- 测试工具曾在错误 cwd 运行一次 bunx 并缓存两个工具包；已纠正为 GUI cwd/本地工具，项目依赖及锁文件未变化，未清理共享缓存。现有 Bun 1.4.2；根声明的精确 1.3.14 运行时仍未证明。

这些结果只支持明确样本与层的结论，不把源代码审阅、离线测试或组件 PASS 当成普遍识别准确率或正式发行验收。
