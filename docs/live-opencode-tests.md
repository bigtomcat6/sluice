# 人工确认 OpenCode → Sluice 测试

此工具位于 `scripts/live_opencode`，仅支持 macOS、Python 3.12+、OpenCode 1.18.35 和已经通过本机原生验证的 Router 包。它不修改全局 OpenCode 配置或现有 Router 服务。

在包含该工具的 checkout 中执行：

```sh
python3 -m scripts.live_opencode plan --provider commandcode --case smoke
python3 -m scripts.live_opencode run --plan /absolute/path/from/previous/command/plan.json
```

默认包为 checkout 外层的 `dist/current`；默认密钥文件为同一外层的 `.env`。可在 `plan` 指定 `--package`、`--opencode` 和 `--env-file`。计划不读取密钥，也不发模型请求。`run` 会在 `/dev/tty` 显示完整场景、提示词、提供商 URL、模型、low、预算及摘要，只有人类输入当次 run ID 才执行；代理不能代输。没有 `--yes` 或长期允许开关，取消无需输入编号。

`.env` 必须属于当前用户、为普通文件、权限 0600 或 0400，不接受符号链接。保留变量名：

```dotenv
OPENCODE=
COMMANDCODE=
DEEPSEEK=
```

仅本次参与的 key 必须非空。支持普通赋值、匹配的单/双引号、空行和整行注释；不支持 shell 命令、插值、反引号、反斜杠转义、行内注释或重复变量。值只进入 Router 子进程环境，OpenCode 收到的是临时 Router 数据令牌。不会输出 key 或 key 哈希。

所有提供商使用 DeepSeek V4.1 Flash、low；wire ID 由公开 profile 映射。OPENCODE 默认 OpenCode Go，失败时不会改用 Zen。

| 场景 | 最大 Chat Completions 请求数 | 每请求输出 token 上限 | 总超时 |
| --- | --- | --- | --- |
| smoke | 1 | 1024 | 120 秒 |
| stream | 1 | 1024 | 120 秒 |
| continuation | 2 | 2048 | 180 秒 |
| tools | 3 | 4096 | 180 秒 |
| switch-context | 3 | 2048 | 240 秒 |
| switch-stream | 2 | 2048 | 240 秒 |
| switch-tools | 3 | 4096 | 240 秒 |

先逐个准备并人工确认两家各自的四项基础测试。全部真实 PASS 且清理成功后，才可准备：

```sh
python3 -m scripts.live_opencode plan --provider commandcode --target-provider deepseek --case switch-context
```

switch-context 使用同一个 CLI 会话完成 A → B → A；通过后才允许同一有序 A/B 的 switch-stream 和 switch-tools。前者在首个文本 delta 处切换，旧回答仍来自 A，下一用户轮次进入 B；后者在 A 的工具调用后切换，工具续请求仍使用 A，下一用户轮次进入 B。切换只作用于本次私有 Core。每个高阶场景也必须单独人工确认，基础通过不会自动发起新测试。

基础失败、PARTIAL、NOT_RUN、进行中、清理失败或证据损坏时，高阶不开始。最近一次同版本/配置的结果优先，旧 PASS 不能盖过新失败；计划和启动时都重新核对。仅参与的两家需要通过，不要求第三家。版本、公开配置、工作流或模板改变需重新测试；变更了密钥/账户后也应重新运行基础测试（工具不通过密钥哈希识别账户变化）。synthetic 不能解锁真实测试。

预算网关对进入 Router 的全部 Chat Completions 原子计数，包括工具循环、内部重试和辅助请求；失败也消耗请求额度。超额、超时、异常或阶段失败后停止后续请求。不自动重试、不扩容、不 fallback。取消不保证已经发出的请求免于计费；token 上限不是金额上限。

报告在被 Git 忽略的 `.router-live-tests/<run-id>/` 中，目录权限 0700、计划/报告 0600。JSON 和简短 Markdown 保留结构、断言、usage、时序和清理结果；JSON 另保留实际退出码、逐阶段结果、CLI 事件类型/文本片段数量、HTTP 状态/finish reason，以及 Router 解码文本与 CLI 最后完成回答的比较。CLI 事件最多展示 64 条，超出会标记截断并保留总数。只拼接同一阶段、同一 assistant message 内已完成的文本片段，按 part ID 使用最新快照；没有 message ID 的片段不相互拼接。PASS 必须有 CLI、网关和 Core 终态共同证明；缺失证据为 PARTIAL，未发生调用为 NOT_RUN，完整证据显示行为错误为 FAIL。缓存命中、未命中、未知独立记录，缓存未命中不会使正确切换失败，不保证跨提供商共享缓存。

新计划会显示诊断范围：仅合成 marker 场景的最终回答。在内存中分别最多保留每阶段 CLI 文本 32 KiB、每请求 Router 文本 32 KiB；成功后丢弃文本。失败时写入私有 `failure-text.json`，整份文件最多 64 KiB（包含 JSON 元数据与转义），超量截断并标记比较证据不完整。只保存解码后的 `content` 和已完成 CLI 文本，不保存 reasoning、工具输出、原始 HTTP/CLI 日志、授权头或环境变量；落盘前替换本次选用的供应商 key 与临时 Router 令牌。字符差异位置留在结构化报告中。该机制不新增供应商调用、不自动重试，也不会补写旧失败的缺失证据。

离线回放只读取这份文件，无需 `.env`、Router 服务或模型调用，输出结构化比较，不输出回答文本，也不改写原始测试结论：

```sh
python3 -m scripts.live_opencode replay --evidence /absolute/path/to/failure-text.json
```

诊断文本默认保留 7 天，总容量最多 50 MiB，超量时从最旧记录开始清理。每次新计划测试结束后自动检查；没有后台定时任务，因此长期不运行测试时需手动清理。只处理本工具 UUID 私有运行目录下的 `failure-text.json`，以及超过 24 小时、权限正确的 `failure-text.json.tmp` 残留；不跟随符号链接，不递归删除运行目录。损坏、权限不符或无法识别的正式诊断文件跳过并计数。保存/清理异常会在 `diagnostic_storage` 中标记。

```sh
# 预览待删除诊断文件及容量，不删除任何文件
python3 -m scripts.live_opencode cleanup
# 按上述保留策略执行清理
python3 -m scripts.live_opencode cleanup --apply
```

清理保留 `plan.json`、`consumed`、授权凭据、`report.json`、`report.md` 和前置证据索引，测试结果仍可用于分析和门槛验证。结构化记录不自动删除，因此 50 MiB 上限只覆盖诊断文本。工作流变更后，旧版本基础 PASS 不会解锁新版本高阶测试。

Ctrl+C 或超时会回收本次 CLI、网关和 Core；Core 先 SIGTERM 并最多等待 30 秒 drain。只管理本次进程组，不按名称结束其他服务。清理不成功的报告不能作为前置 PASS。若有进行中的残留证据，不手工改为 PASS；检查本次资源并重新做基础测试。保留报告以便检查，不用 `git clean -fdx` 清除证据。

离线验证：

```sh
python3 -m unittest discover -s scripts/live_opencode/tests -p 'test_*.py' -v
python3 -m scripts.live_opencode.tests.synthetic_cli --package ../dist/current --opencode /opt/homebrew/bin/opencode
```

第二条使用真实 CLI 和打包 Core，但所有上游为本地合成 API，环境完全独立，不读取真实 `.env`、auth 或用户缓存，证据也在独立临时目录。它先验证基础，再进入高阶；基础失败时高阶保持 NOT_RUN。17 个正常场景通过后，再执行一个预期失败场景，验证失败证据保存、reasoning 排除、离线回放和清理。若安装的 CLI 缺少离线适配器资产，资格验证失败，不自动安装/下载或读取用户缓存。离线通过不代表真实供应商验收。
