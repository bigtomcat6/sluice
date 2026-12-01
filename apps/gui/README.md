# Sluice GUI — C8（当前源码，未发布）

## 独立 Core 生命周期（当前源码，未发布）

首次从旧的 App 内 Core 迁移时，必须先正常停止 Core。迁移后的托管 Core
从 App 外的私有 runtime 目录运行；退出 GUI 后继续服务，此后可仅退出 GUI
再手动替换 App。GUI 与正在服务的 Core 可以显示不同版本。服务页的 Core
操作和 GUI 退出分别处理，打开新 GUI 不等于已切换 Core。

自动空闲升级还要求格式完全一致和已验证的来源/目标构建配对。当前发行资源
配对为空，因此自动预约不可用；未验证、旧版或不兼容 Core 保持服务。
将来有合格配对时，持续忙碌会一直等待，切换期间短暂不可用；管理器崩溃后
预约暂停至恢复，激活后不会自动降级。登录启动 GUI 仍是默认关闭的独立可选项；
它不注册独立 Core 的系统登录服务，Core 自动启动仍取决于 GUI 中原有选择。

默认 runtime 为 `~/Library/Application Support/Sluice/runtime/`，
包含私有 `versions/<build-id>/sluice`、manifest、manager journal/socket/lock
和日志。暂存目录在 `versions/.stage-*`，完成或失败后清理；已发布版本目前
没有自动垃圾回收，当前、上一个及待更新版本可能继续占用磁盘。不要删除正在
使用或 journal 引用的版本。原生替换/切换、系统登录和最终签名包验收仍为
**NOT_RUN**，见[本功能证据边界](../../docs/evidence/independent-core-lifecycle/README.md)。

## 五对话协议 + System One 原生决策配置（当前源码，未发布）

- 当前源码支持 `openai-chat`、`openai-responses`、`anthropic-messages`、
  `gemini`、`ollama` 五种入站/上游对话协议，以及原生非流式 decision 协议
  `system-one`。提供商表单新增“协议”选择，并在地址下方显示该协议的 base 与
  目标路径示例；Gemini 另显示流式方法，System One 显示：
  - `system-one`：`https://api.typesafe.ai/v1` → `/systemone`（原生 decision，
    非流式，仅 System One→System One，不与对话协议互转）
  - `openai-chat`：`https://api.openai.com/v1` → `/chat/completions`
  - `openai-responses`：`https://api.openai.com/v1` → `/responses`
  - `anthropic-messages`：`https://api.anthropic.com` → `/v1/messages`
  - `gemini`：`https://generativelanguage.googleapis.com/v1beta` →
    `/models/{wire}:generateContent`，流式为
    `/models/{wire}:streamGenerateContent?alt=sse`
  - `ollama`：`http://127.0.0.1:11434` → `/api/chat`
- 预设仍只属于 OpenAI Chat。已选预设时不能直接切到其他协议，界面提示先把预设
  改为自定义；其他协议使用 `preset:null` 和显式地址，不继承预设地址、请求模板
  或 Chat 专属参数。切换协议保留当前 base、模型、上游名和未保存的 key 草稿并
  重新校验，不静默擦除或修正；非 Chat 草稿残留 `thinking_style` /
  `openrouter_quantizations` 时阻止生效，并提供显式“清除 Chat 专属参数”。
- “新建提供商”仍默认 OpenAI Chat 和空地址；“新建 OpenAI API”是独立捷径，
  只为新草稿预填官方 `https://api.openai.com/v1`、`openai-responses` 和
  `preset:null`，不根据名称或模型猜测其他兼容厂商。已有提供商和凭据不变。
- 已保存模型的公共 `model` 仍是配置里的模型 ID；“上游模型名”可编辑，留空时
  继续使用该公共模型名。客户端请求的 model 是路由 ID；Gemini 的路由 ID 在原生
  路径中，不在 body 里，System One 的 body `model` 同样是路由 ID；三者都不直接
  成为上游 wire model。System One 不提供实际模型默认值，不自动按 effort/score
  选择路由，也不提供 Vercel、Cloudflare、Ark、OAuth 或 live 声明。
- 提供商详情显示规范 `protocol`（例如 `anthropic-messages`、`system-one`），快照
  里的只读 `api` 不显示为可编辑字段，也不能覆盖保存的协议。快照 `api` 只接受
  编译后的六个值：Chat 为 `openai-compatible`，其余保持同名；未知值明确失败，
  不回退 Chat。GUI 不把 `router_version:6` 当作旧 Core 已支持 System One 的证明，
  被拒绝的 PUT 不乐观生效，也不自动重试。
- 保存仍走同一份整文档配置 PUT：`router_version`（6 或显式实例保存时的 7）、
  `base_revision` 和每个提供商必填 `protocol`。只有当前连接和匹配快照允许编辑；
  成功后等待匹配的更新 snapshot/revision 才显示生效，409 丢弃当前草稿并重新加载，
  不自动重试。旧 Core 缺少版本门或协议字段时禁用编辑并提示升级，不按 Chat 猜测。
  Rust 仍只做固定 GET/PUT 路径的有界字节传输，不新增配置 DTO；请求上限仍为 256 KiB。
- 实例语义与分配组：旧分配组（`kind:"allocation"` 且无 `spec_mode`）保持原语义，
  `groups[].mode` 仍是它的调度模式，可继续包含旧的 provider-only 卡片和组，也只能
  被 legacy 路由/组引用。分配组带 `spec_mode: "min"|"max"` 时是实例分配组：仍使用
  原分配 `mode`（顺序、均衡及已声明的扩展模式；按权重仍保留成员权重），但成员只能
  是直接的 `{provider,model}`，不能引用任何组。实例聚合写在
  `groups[].spec_mode`/`links[].spec_mode`（`min|max`，缺省即 legacy，绝不发送字符串
  `legacy`）。min/max 路由和实例 failover/rules 组都可以引用任一 min/max 实例分配组；
  legacy 路由/组只能引用旧分配组，实例路由/组不能引用旧分配组；旧分配组也不能
  进入实例名单。同一静态可达图仍不能同时包含旧分配组和实例模式，加载、保存和
  预览都明确报错而不是静默降级。实例分配变体只在
  `GET /api/v3/routing/extensions` 明确返回 `instance_allocation_groups: true`、且旧
  allocation 能力（feature 5/6）仍可用时开放；所有整文档 PUT、组创建和编辑器共用
  同一门禁，且这份声明只属于产生它的已验证连接 scope，切换 Core 或等待新回答时不会
  沿用旧授权。保存时省略 `spec_mode`/`spec` 保留已存值；新实例组和新直接名单显式
  默认 `min`。分配变体在新建时选择：组编辑器用同一套成员选择/排序控件编辑两种分配
  组，已有旧分配组保持原变体，不在编辑器里跨平面转换，也不把仅引用旧分配组的路由
  带入关联转换；已有实例分配组可继续改 min/max。扩展分配模式即使当前 Core 只按
  顺序回退，也会保留已存值并标为“当前按顺序执行”。提供商模型可声明独立 `spec`
  （`context_limit`/`output_limit`/`tools`/`images`），`images: true` 只是能力声明，
  不表示严格实例路径支持媒体；严格实例路由仅文本对话 + tools，已知的
  System One/媒体组合会被阻止保存与预览。旧组/名单排序编辑仍会准备一次显式转换
  草稿（含关联组和路由、逐项选模型和勾选确认），取消不写入；不相关编辑保持
  legacy。实例名单和实例分配组按已存成员顺序展示静态尝试顺序，不生成保证发送顺序，
  也不使用置顶；分配预览仍由 Core 的树拥有。
- 已保存 key 仍不返回 WebView、浏览器存储、日志或错误，Rust 也不解析或回读它们；
  新 key 只存在于表单草稿和瞬时请求。控制 token 仍只由 Rust 读取、不进入
  WebView；本地 data-token 也不是上游凭据，不会被转发或替换为 provider key。
- 模型目录发现仍只对已保存的 Chat 提供商开放，且必须由用户显式点击；其他协议
  显示不支持且不发发现请求，不自动把提供商加入名单或改变路由。原生入口、支持
  集合与拒绝边界以根 README 的“五对话协议”和“System One 原生决策”章节为准。
- 验证边界：五对话协议、System One 原生决策及其配置/快照行为由离线测试覆盖，
  不等于产品验收完成。System One 尚不支持 masking；物理 GUI 输入、真实 provider
  （包括真实 Jev/System One 服务、型号、鉴权与厂商错误形状）、真实用户迁移、
  普通 App 启动和安装/发行仍为 **NOT_RUN**。

## 隐私脱敏（当前集成源码，原生验收未重跑）

隐私设置、模型状态/安装、隔离预览与脱敏日志已集成；默认关闭。本地模型仅在显式选择后使用固定版本的本地组件（Privacy Filter 另需固定 helper）。2026-10-29 的限界原生与真实模型验收仅对应原冻结分支，不能证明当前集成源码已通过原生运行。详见[历史实测报告](../../docs/evidence/privacy-masking/2026-10-29-actual-acceptance.md)与[证据映射](../../docs/evidence/privacy-masking/README.md)。当前集成只运行离线测试和构建，不启动普通应用、真实服务或改动用户配置。

GUI 按 `privacy_version: 2` 解码权威隐私文档：`settings.model_id` 必填，`models` 必须恰好包含
`astrlink-guard` 与 `privacy-filter-q8`，每项 `model_id` 必须与键一致，顶层 `model` 必须等于
`models[settings.model_id]`。缺少、重复或旧版（v1）文档明确失败，不回退到单模型形状。模型区
同时显示两项状态、来源、近似体积与运行设备；选择用同一份 settings 的现有 revision CAS 保存，
只改草稿，保存前不发请求、不启用检测、不下载，也不切换或迁移已有策略。新配置由 Core 默认
选择 AstrLink Guard；旧配置可能仍是 Privacy Filter，GUI 不硬编码默认值。

隐私文档 PUT 的原始请求仍上限 262144 字节（含空白）；成功的 GET/PUT 文档响应上限为
264192 字节，仅多出的 2048 字节用于响应投影，因此由请求上限写出的磁盘策略仍可完整读取
并原样重存。错误响应仍使用原有小预算。Rust 只按该上限做有界字节传输，不解析文档。

检测器失败时模型区显示最后错误码（固定值，不含文本）、连续失败次数与退避结束时间
（`error_code`、`failure_count`、`backoff_until_ms`）；退避中未缓存的请求按失败即关闭
处理，不会发送未打码内容。两个失败明细字段是可选增量：原生传输对隐私文档发送固定的
`X-ModelRouter-Privacy-Details: 1` 请求头，Core 才返回它们；没有该头时保持旧 v2 状态
形状，旧版严格解码器仍能读取。同一个固定头也控制 masking 记录里的 `reused_texts` /
`reused_model_artifact` 增量字段；列表和详情请求由 Rust GUI 与 CLI 自行发送该头，旧 Core
会忽略它，旧 GUI 不会收到未知字段。新版 GUI 对旧版 Core 缺少这些字段时按零值处理，双向兼容。
请求本身无法被检测器读取时只记录固定错误码（如 `privacy_payload_too_large`），不计入
连续失败、不进入退避，页面也不会把仍在运行的检测器显示为不可用。

- **AstrLink Guard**：`QuantumNous/astrlink-guard` 修订
  `7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4` 的 int8 ONNX 固定文件集（Apache-2.0），
  `model_int8.onnx` 330,781 字节、外部权重 `model_int8.onnx_data` 37,124,608 字节、
  tokenizer 1,502,881 字节，合计约 37 MB。12 层 BERT 在 Core 进程内的 CPU（Go/ONNX 解析）
  运行，不需要 GGUF 或 helper 进程；支持桌面/服务器目标见 Core 实现。
- **Privacy Filter**：`LocalAI-io/privacy-filter-GGUF` 修订
  `935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a` 的 `privacy-filter-q8.gguf`
  （Apache-2.0，1,637,572,192 字节，约 1.64 GB），helper 为固定 Magpie pf-v2。需另预留
  helper 和下载临时文件空间，设备由最近观察状态显示。两者都没有准确性优劣声明。

下载、取消、移除都按目标模型 ID 操作，包括当前未选中的模型；三者都不修改隐私策略或
`model_id`，也不会自动启用检测。每个按钮只发一次原生/浏览器请求（原生描述符为
`{kind: 'privacy_model', operation, model_id, base_revision}`，浏览器路径仍为
`/api/v3/privacy/model/<operation>`，body 恰为 `{model_id, base_revision}`）。移除前先做一次
新的权威 GET，以当前 `revision` 作为 CAS 基准；GET 失败则不执行移除并提示重读。操作结束后
只读一次新文档同步状态；结果未知时不自动重试、不乐观更新，手动刷新也不能证明先前操作已
结束。仅当此页可见且任一项在下载或加载时每秒读取，默认关闭的模型不会联网。

模型策略本身仍需显式勾选“启用本地模型检测”并保存；若选中的模型不可用，启用策略的请求会
被阻止，而不是跳过模型、自动下载或自动换用另一项。

仅在原生传输发送 `X-ModelRouter-Privacy-Wire: 1`、Core 在文档中确认
`privacy_wire_version: 1` 且报告当前主机支持可选 ORT CPU 引擎（macOS arm64，只读
`model_engine_ort_supported`）时，模型检测区域才显示“本地模型执行引擎”选择（ORT 默认、
可改回 Go）；其他平台或未确认的新形状只显示 Go，已保存的 ORT 偏好会保留但不会生效。
界面不提供线程数控件，但确认后保存会原样保留 Core 返回的 `model_engine_threads`
自订值，避免覆盖；未确认的 Core（旧版忽略该请求头）收到保存/预览时会被剪掉
`model_engine` 与 `model_engine_threads`，保持旧版严格请求体。确认只属于当前文档与
同一 Core epoch，重新读取或切换 Core 后会随文档重新判断，不沿用旧确认。

原生传输对隐私文档和 `/api/v3/privacy/model/{cancel,remove}` 发送固定的
`X-ModelRouter-Privacy-Cores: 1`；下载只返回 receipt，不发送该请求头。旧 Core 忽略它
并继续返回旧状态。新 Core 在每个模型状态里成对返回 `cores` / `efficiency_cores`
（Privacy Filter 为 0/0），两者是独立事实：`cores` 是当前共享并发上限，
`efficiency_cores` 是硬件能效核数，因此后者可以大于前者。GUI 只有在一份文档的每个
状态都看到这对整数时才启用核数设置；缺一半、负数、非整数、未知字段或状态间不一致
都会严格解码失败。旧 API 完全没有这对字段，因此隐藏整个核数设置，不把它当成“这台
机器没有能效核”。AstrLink Guard 卡片里的“检测用哪些核（草稿）”只改
草稿，不改变观察值：`cores` 只标为共享 CPU 并发上限，`efficiency_cores` 只标为硬件
能效核数，都不当作核放置证据；观察行只把已保存的 `model_cores` 标为线程优先级策略，
不从并发上限推断实际落在哪种核上。`efficiency_cores` 为 0 时“仅用能效核”置灰并提示没有
能效核；此时已保存的仅用能效核按全部核处理（明确的零硬件回退）。失败的 QoS 转换由
Core 的显式错误报告，GUI 不据预算猜测。保存/预览只在当前文档确认过这对字段时附带
`model_cores`；从仅用能效核切回全部核时显式发送 `"all"`，避免省略被理解为保留旧值，
旧 API 的请求体仍不含该字段。核数设置只改变之后新窗口的线程 QoS，不递增 detector
epoch、不清缓存、不重排队；界面不承诺 Go 线程的实际核放置，ORT 试验引擎仍走独立
进程和共享槽位预算，也不承诺它只在能效核上运行。

隐私设置中新增独立的“允许未经内容识别的媒体和文件输入（试用）”复选项，对应
`allow_opaque_media`，默认未勾选。它与隐私总开关独立：总开关关闭时仍可显式勾选，
且该许可本身即可放行媒体请求，不要求同时启用隐私总开关。保存仍走整份 settings 的
CAS；未保存不生效，409 不自动重试。许可覆盖 P1 已审计的图片槽、P2 原生文档槽
和 P3 音视频槽；图片/文档/音视频字节、URL 签名参数和已准入 metadata 不做敏感
识别，普通文本（含 Anthropic 文档 `title`/`context`）仍按现有策略扫描；媒体
请求不提供可回看的完整外发正文。模型视觉/听觉/视频能力未经验证，首候选不兼容
时不会自动改用后续视觉候选。P2 文档仅限
顶层 user 的原生 Chat 内联 PDF、Responses `input_file`/普通 `file_url`、
Anthropic PDF/显式纯文本文档和 Gemini `inlineData` PDF；citations `true`、
file ID/URI、Office 和跨协议 metadata 损失在发送前拒绝。P3 仅限顶层 user 的
同协议原生输入：Chat `input_audio` 裸 base64 WAV/MP3 与 `format`，Gemini
`inlineData` 的 `audio/wav`/`audio/mp3`/`audio/mpeg`/`video/mp4` 及可选的
`videoMetadata`。跨协议音视频、`fileData`/Files/GCS、URL 音视频、未知字段、
坏 magic、不支持 MIME 和输出媒体在发送前拒绝；不转录、抽帧、转码或下载。
真实模型、外部 URL 和 Files API 未实测；请求硬上限为 512 MiB 解码体和进程级
共享实时请求预算（base64 膨胀与转换按保守上界准入），journal 4 MiB 正文副本
上限保持不变。

## AI 服务列表与详情（当前源码）

- AI 服务页有“提供商 / 组 / 时段”三个标签页。提供商采用单列简单列表，点击条目后在原生浮窗查看详情；组和时段采用左侧列表、右侧检查器。提供商可以按名称、模型或服务地址搜索，搜索只隐藏条目，保留额度身份和未完成读取。
- 支持的官方服务地址会在列表中被动读取额度，显示最多三个窗口的剩余进度，更多窗口在详情中查看。OpenDesign 先读取已确认的本地绑定，未绑定不查额度；不自动发起登录、打开浏览器或确认绑定。未知额度不显示进度，零值正常显示；极小的正余额显示 `<0.01%`。精确 credits 比例使用 BigInt，USD 钱包独立显示金额。
- 列表和浮窗共用同一份额度状态与轮询；打开详情不新增额度轮询器，关闭后保留已确认额度。浮窗关闭时停止授权轮询、取消本界面创建的待完成授权；切换标签或离开页面则取消各行读取。Escape/关闭按钮返回原条目，编辑前关闭原生浮窗，再进入现有配置表单。
- 提供商详情分为访问与凭据、账户与额度、配置与使用、可用模型和健康观察。配置引用与快照观察到的实际使用分别显示；本机可读取凭据不表示上游已验证。窗口额度、USD 钱包保持独立，窗口元信息、更新时间和账户说明按需展开；部分失败、过期和授权警告仍直接显示。
- 组列表显示类型（故障转移组 / 规则组）和“被 N 条路由使用”。故障转移组按成员顺序编辑，但没有尝试次数；规则组每行是“如果 [时段] → [卡片]”，可排序，最后固定“否则 → [卡片]”。删除仍被路由或其他组引用的组会被拒绝，并列出引用处和跳转入口。时段列表显示 IANA 时区和“被 N 个组使用”；编辑器复用条件树、时区下拉和只读预览，预览走 `POST /api/v3/routing/preview` 的 schedule subject。编辑时列表保留，切换/新建暂时禁用，防止未提交草稿被替换；只有“生效”提交一次整份配置 PUT。
- 早先的提供商详情 GUI 重构及其验证范围见 [历史检查记录](../../docs/evidence/2026-10-29-service-inspector-ui.md)；该记录不证明本次组/时段、v5 配置/API 或路由浮窗已验收。本次状态见 [路由策略验收记录](../../docs/evidence/2026-11-05-routing-policy.md)。

## OpenDesign 额度登录（当前源码）

- 只有配置的服务地址规范化后恰为官方 `https://amr-link.open-design.ai/v1`（允许尾斜线和显式 `:443`，scheme/host 大小写不敏感）时，提供商详情才显示额度账户登录区。识别依据是保存的服务地址，不是用户自取的提供商 id 或名称。其他地址的提供商完全不发 `quota-auth` 请求。
- 未绑定时显示“登录 OpenDesign 查询额度”，并说明控制 Key 的权限比只读额度更宽、推理 Key 不变。点击才创建一次设备请求；页面展示授权码、服务端过期时间和“登录后返回授权页批准”。只有点击“打开授权页”才调用唯一的原生 `quota_auth_open`；测试全部注入假 transport 与假 opener，任何测试都不打开真实浏览器或连接真实 Core。
- 轮询不快于服务端给出的间隔，且下限 2 秒；`awaiting_binding` 停止轮询，只有“确认绑定额度账户”按钮提交绑定。首次确认显示控制 Key 权限提示，并明确说明推理 Key 的账户归属没有服务端反查接口、需要用户自行确认。
- 重新登录（A 已绑定、开始 B）期间 A 的账户标签与额度继续显示和可用；只有 B 的确认提交成功后才切换到新 `binding_revision` 并重新查询。取消 B、B 轮询/开始请求的暂时性失败（网络、429、503 等）以及响应无法识别都保留 A 的已确认绑定和额度，不把失败状态与已确认绑定混为一个状态；只有 Core 的权威回答（新的绑定版本、无绑定、该提供商不支持）、移除或身份变化才替换它。清理（provider/revision/epoch/binding 变化、断线、卸载、切到组/时段标签页）会使旧结果失效，并对本页发起的待完成 attempt 通过独立、10 秒有界的请求发送一次 cancel；绝不复用已 abort 的信号，Core 不可达时由服务端 TTL 回收。
- 移除前明确提示“仅移除本地绑定，服务端授权未撤销”，并说明不会删除或修改推理 Key；确认后才发 `DELETE`。没有当前绑定版本时不查询额度，解绑/重新绑定立即让旧查询失效。
- 确认、取消或移除的响应丢失时，只用一次 `GET quota-auth` 恢复权威状态。恢复读取本身若成功，其绑定投影立即生效：Core 报告空绑定或 `auth_required` 时马上清除旧绑定、旧额度并停止额度查询，报告新绑定版本时直接切换到该账户；无论是否证明本次操作生效，都不会保留 Core 已不承认的旧账户。只有恢复结果证明操作效果（绑定版本已变/该 attempt 已不是待定/该绑定已消失）才清除失败提示，否则保留原操作失败信息、不乐观显示成功、不自动重复确认。恢复读取返回 404 时沿用既有的“此提供商不支持”致命路径。该恢复 GET 沿用当前操作的受跟踪 `AbortController`：身份变化、断线或卸载会中止它，晚到结果被丢弃；它与清理用的独立有界 cancel 控制器不同。
- 控制面 401/403 是权威失败：确认/取消/移除直接返回 401/403 时立即清空绑定与失败状态、停止重试并要求重新认证，不再发多余的恢复 GET；恢复 GET 自身返回 401/403 时同样转为该致命停止，而不是显示先前的网络错误；恢复 GET 返回 404 时同样转入既有的“此提供商不支持”致命路径，并清空旧绑定与额度。上游 `auth_required` 清空旧额度并提示重新登录。窗口显示服务端时长、`resetMode`、重置时间与每侧更新时间；钱包始终是独立的 USD 行，按服务端精确十进制原样显示，不与 credits 相加或换算。超大整数 credits 原样显示不四舍五入；未知保持“未知”，零保留为 0。部分失败分别标注窗口/钱包的最近成功更新时间。
- 登录、打开、确认、取消、移除都是原生 `button`（可键盘操作），状态行使用 `aria-live="polite"`；轮询更新不移动焦点。窄窗口文本使用 `overflow-wrap:anywhere` 与 `min-width:0`，复用现有 CSS 变量，不新增主题或动画。
- 已知限制：账号与工作区在首次绑定后固定，切换需重新登录/重新绑定；不提供远端撤销、团队管理或改变服务器 active workspace；控制 Key 权限宽于只读额度；配置删除或推理身份变化的失效是保守语义（见 [订阅额度文档](../../docs/subscription-quotas.md)）。离线 GUI 测试与构建不构成产品账号验收，真实设备授权仍需用户在界面重新发起和批准。

## 订阅额度（当前源码）

- AI 服务的提供商详情显示 OpenCode Go / CommandCode / ClinePass / Zro 额度，按提供商独立查询；多个 key 可能共享账户额度，不汇总相加，也不改变路由。
- 详情挂载且 Core 已连接时，每 60 秒读取一次；“刷新额度”走单独的手动刷新接口。切换提供商、配置版本、Core epoch、组/时段标签页或离开页面会取消旧请求。未知额度保持未知，不显示虚构的零值或百分比。
- 区分部分结果、过期、凭据无效、没有订阅、不支持及查询失败；网络失败仅在身份相同时保留上次成功值并标注。旧 Core 返回 404 时停止自动查询。显示 credits、重置时间和更新时间；只有 Core 已确认为 USD 的 Zro 金额显示为 USD，其余不做货币换算。
- AMD Radeon 的手动每日 pts 上限只替换列表显示的额度、剩余和百分比，并标注“本地上限”；本地剩余为 0 不产生“额度已耗尽”徽标，也不计入列表排序和组标题的“有额度/已耗尽”数量，本地仍有正剩余时仍可参与排序（即使百分比显示为 0%）。上游自身报告的 limited 或正 limit 无剩余仍由 Core 的 exhaustion 投影显示徽标，不被本地 cap 抹掉；该投影只在其已知重置时间前有效，重置已过或显式为 null 时不显示徽标、不计入已耗尽。
- OpenDesign 的额度读取要求本地已确认的绑定版本；没有当前绑定时不发额度请求，解绑/重新绑定立即失效旧查询。识别与展示细节见上一节。
- Rust 只允许固定的 GET 额度路径及无请求体的 POST 刷新路径，使用原生凭据、64 KiB 响应上限与 10 秒超时。离线测试不等于真实账户或原生安装验收。
- OpenDesign 登录另用六个固定的 `quota-auth` 路由枚举（GET、start、poll、confirm、cancel、DELETE），字段严格拒绝未知项；请求体由枚举内的三个 selector 构造，body 上限 4 KiB，响应 64 KiB，超时沿用 10 秒。WebView 不能提交任意方法、路径、URL 或 body，控制凭据始终由 Rust 注入。
- 打开授权页只有 `quota_auth_open` 一个命令，debug/release 都注册。native 独立校验 https、精确 `open-design.ai` origin、`/cloud/cli/activate` 路径及两个非空 query 字段，拒绝 fragment、userinfo、其他端口、额外/重复参数和编码路径；所有检查都针对原始拼写，先于任何 URL 解析/规范化，因此 `https:host`、`https:///host`、`x/../activate`、畸形 `%` 转义和超界字段不会被修复后放行。通过后只调用 `/usr/bin/open` 并只传一个 URL 参数，不使用 shell。其他平台显式返回 `open_unavailable`，不猜测系统打开方式。拒绝的 URL 不会触达系统打开器。
- WebView 侧对 `activation_url` 做同样的原始拼写检查（严格 percent 解码、解码后长度与控件字符、恰好两个非空字段），并在 `JSON.parse` 之前拒绝重复的请求体字段名（含转义写法），因此重复 selector 永远不会被折叠成一个合法 IPC 路由。成功响应固定返回 `warnings: []` 数组，不是 `null`。
- Zro 使用保存的推理 Key 读取固定账户额度：`free` 窗口是每日免费剩余百分比，`plan` 窗口和 `purchased` 余额是 Core 已确认 USD 的 `units` 金额。三者分属不同账户范围、分别标注且不相加；单个桶归零不会显示成“账户已用完”，也不改变路由。缺少金额显示未知，不猜测货币。
- 额度与登录响应只按公开字段解码并丢弃未知属性；`decodeQuota` 对 OpenDesign 要求匹配的绑定版本，保留原始大整数与钱包十进制字符串，32 个窗口为上限；Zro 只接受 `free`/`plan` 窗口、`purchased` 余额及其 `units` 单位；旧两家允许的窗口 ID/非空数字余额保持不变。

## 用量 Usage（当前源码）

用量 Usage 的详细关口记录和容量实测以[路由策略验收记录](../../docs/evidence/2026-11-05-routing-policy.md)为准；本页只摘要，不替代原始日志。

全年热点图通过独立 calendar 接口读取 53 周简单日期，随非时间筛选刷新，
不受页面今日/7天选择影响。Core 将长期统计限制为400个日期、全库50000个
筛选父分组；每组最多4个派发单元（对应尝试上限），全库最多200000个单元；
筛选分组被淘汰时保留每日全局总量并提示
“筛选统计不完整”。未知/部分已知/无样本/数值不可用分别展示，使用 Core
的合计 known_tokens，不在前端相加溢出值。只剩汇总的日期提示“明细已清理”；
部分明细下钻提示列表仅含尚存明细。系统日期边界变化导致范围不明确时仅保留统计。
旧 Core、401/403停止热点图自动重试，其余用量流程不受影响。原始明细与
CSV仍按既有短期保留；历史已删除部分不能回填。不增加时区设置。


- 请求详情的“最终响应”和“全部尝试”显示发送型号、上游返回型号及差异提示，
  普通响应和流式响应均记录。流中型号冲突保留前两个不同名称；未返回、字段无效、
  旧记录或尚未记录分别展示。名称不同可能是别名或版本差异，上游声明不构成实际
  模型核验。仅观察，不改变派发或自动重试；没有主动指纹探测。

- 导航显示“用量 Usage”，内部页面键仍为`运行状态`；原来的内联今日表和旧 HistoryRequests 入口已由该页取代。页面有“概览 Overview / 请求 Requests”两个 tab，共用一份筛选；概览展示逻辑请求结果、关联请求重试、已确认/未知派发、输入/输出/缓存/已知 Token、缓存率、逻辑请求耗时和合格性能样本，请求表一行一个父请求。切换 tab 保留同一份筛选；点击时间桶/排行或清除筛选都写入同一服务端查询，不在已加载 500 行上做本地全量搜索。
- 筛选包括今日/近 7 天/自选、IANA 时区、路由/Provider/模型、父 status/error_code/session_hash、小时/日桶和排行 tokens/dispatch。今日和 7 天由 Core 解析为固定绝对范围；自选为半开区间，最多 14*24h、最多 337 个裁剪桶。重复的本地小时必须显式选择 offset，缺失小时会明确拒绝，未来范围不发送。浏览器无法取得 IANA 时区时明确回退 UTC，不冒充本机时间。
- Provider/模型是同一派发单元上的匹配条件，不是跨 attempt 拼接。Provider 榜的“关联请求数”不是该 Provider 独占的 logical 请求数；Provider/模型分组之间也不能相加成全局逻辑请求或 Token。主列汇总匹配单元的 Token/派发，详情把“最终响应（final）”“筛选内匹配用量”和“实际全部 attempt”分开，A 筛选不会显示 B 的消耗。
- 已知量按字段展示：输入含缓存，缓存是子集，不重复加总；input/output/cache 各自有 known/candidate/unknown 样本，缺 cache 不会抹掉已知 P/O；真实零、无候选、未知、部分已知和 `numeric_unavailable` 分开显示，超过 JS 安全整数的值不四舍五入为 0 或有效数。派发 true 只表示实际调用了 transport.RoundTrip，不是厂商收到、执行或扣费；false 是本地确认未派发，恢复/旧数据缺证据保持 unknown。重试成功只按 completed 且至少两次确认调用判断，证据不足显示未知。
- “逻辑请求耗时（准入至结束）”只取合法 `finished_at-start`（毫秒），不使用旧 `duration_ms`、TTFT 或 recovered 时间；inflight/仅恢复/负差值没有合格样本。详情仍以“历史记录耗时（原计时口径）”保留旧 duration，不重标为新指标。
- 可见且已连接时每 30 秒只自动刷新 summary，隐藏/离开/断开停止并取消读取；首次读取显示加载指示，手动或自动 summary 刷新保留已确认的卡片/图表并显示刷新指示。手动刷新分别更新 summary 和列表，列表固定自己的 resolved query/cursor，不受后续 summary 推进影响。旧 Core 对两个 Usage 路由返回 404 时显示 unsupported 并停止自动请求，不用旧今日表/500 行拼假图；401/403 停止自动请求，同 scope 失败保留旧值但明确 stale，身份/epoch/筛选变化不接受迟到结果。
- 导出按钮只调用原生保存流程；点击时深拷贝一次固定的 `UsageExportScope`（custom query、query_identity、epoch、来源、读取起止）。它读取全部匹配保留行，不是表格已加载的 500 行；上限 100000 logical 行/64MiB/120 秒，超限、游标异常、目标变化或身份不可用都整体失败，不把 partial 当成功。读取起止只是该次查询的观察，不是数据库冻结时间。成功只以原生 publish 后的 `finished` 为准；`reserved`/progress 不是完成证明，丢失完成事件也不会把成功文件伪标为失败或删除。
- 原生导出只接受上述 typed scope，并由 Rust 核对已验证快照 epoch 对应的当前原生 config/state/Core 身份；WebView 不能提交任意路径、URL、方法或 HTTP body。保存面板等待期间只占一个 reservation，重复启动立即 busy；页面离开/关闭/断开/epoch 或目标变化/筛选编辑会取消本任务，迟到的面板回调不能为新 reservation 创建文件。成功后不覆盖既有目标，拒绝符号链接/父目录替换，使用私有排他临时文件和 formula-safe CSV；CSV 不含 prompt、密钥、凭据、用户路径或配置私密字段。取消会清理本任务临时文件；强制杀死进程无法执行清理，可能残留私有 `.sluice-export-*.tmp`，它不是成功文件，也不做任意扫描删除。
- 本页列的离线测试与构建只对应其记录时的源码树，不等于原生或产品验收；`verify` workflow 仍为 `disabled_manually`，不是绿色 CI。真实 App 五项验收待用户批准，实际 `NSSavePanel` 交互、物理键盘/菜单、真实退出 UI、release/安装验收仍为 **NOT_RUN**。历史逐项关口、首轮失败与完整重跑见[路由策略验收记录](../../docs/evidence/2026-11-05-routing-policy.md)。本页测试不运行默认 GUI/Core、真实 Provider 或真实数据。

## 路由浮窗、组和时段（当前源码）

- 路由页仍是每行一条“路由 → 模型 → 目标”胶囊，但胶囊不再就地展开：点模型或目标胶囊打开同一个居中的路由浮窗，点哪个就点亮哪个区域。点亮区域占满剩余宽度，另一区收成 76px 的窄条；窄条显示模型 logo 或名单项 logo、序号和“试 N 个”，置顶项排在最前，不兼容项标红。顶部两个胶囊兼作区域标签；关闭、点遮罩或按 Escape 等于暂存。系统“减少动态效果”时直接切换而不做位移过渡。
- 底栏显示待生效变化摘要和“丢弃 / 暂存 / 生效”；没有变化时只显示“关闭”。名单里有不支持所选模型的提供商时，对应窄条和列表标红并阻止生效，直到移出或换掉。浮窗打开时对应行的内容隐藏；会话关闭后焦点回到打开它的胶囊。
- **模型区**：左侧是厂商竖栏（全部 + 配置中至少有一个模型的厂商），中间是按厂商分组的模型列表（logo、名称、最近用过的提供商图标），右侧是已选或悬停模型的详情：上下文/输出上限、思考档位、提供该模型的提供商（按 `provider-recency` 排序，名单内的标“在名单里”）、兼容情况说明。最近使用接口失败时明确显示“未知”，有记录但未用过显示“没有使用记录”；两者都不当作 0。思考强度用“跟随 / 只改本路由 / 改全局”语义，未收录档位的模型显示“这个模型还没收录”；切换模型会清掉不能服务新模型的置顶草稿。
- **目标区**：顶行显示“现在走 X”或“置顶 X”，置顶时有“恢复名单顺序”；“临时改用…”只列出支持当前模型的提供商（含名单外者），选中后作为草稿置顶。生效时先发配置 PUT（若有修改），再用该回执的 revision 作为置顶请求的 `config_revision`；置顶失败不回滚配置，界面明确显示“配置已生效，置顶没有生效”。名单可拖动或用 ↑/↓/× 排序，键盘的 Alt+↑/↓、Delete 同样可用；“不参与”列表带搜索，点 + 或拖入即可加入，最多 16 项。“最多尝试”是 1–4 四个档位，未通过当前连接的 capabilities v3 校验时禁用并显示原因。
- **实际顺序**：调用只读 `POST /api/v3/routing/preview`，按编号列出真正会尝试的提供商和来源（名单第几项、组、规则或否则），在尝试上限处标“只试到这里”；冷却中的项标“冷却中 · 跳过”且不占次数。可在“现在”和“<时间> 起”之间切换，后者显示下次名单变化后的顺序，置顶时注明同时取消。预览请求带 200ms 防抖，只有最新回答生效；失败只显示原因，不影响编辑和生效，不读取凭据、不修改当前选择或健康状态。
- 路由行的目标胶囊只显示 Core 快照里的权威首选、置顶/冷却/不可用徽标和名单数量；点击后由浮窗编辑。旧的目标组页面、旧的故障转移弹窗和旧名单字段都已移除，不再发送给 Core；旧 Core 或旧 capabilities 会明确提示升级，而不是退回旧界面。
- **组和时段**：入口是 AI 服务页的“组”“时段”标签页，不新增导航目的地。组和时段可被多条路由/多个组复用，列表显示类型和使用计数；删除被引用对象时列出引用路由并提供跳转，不能直接删。故障转移组按成员顺序编辑（没有尝试次数）；规则组每行是“如果 [时段] → [卡片]”，可排序，最后固定“否则 → [卡片]”。时段预览同样走 `POST /api/v3/routing/preview` 的 schedule subject。
- 时段条件沿用嵌套 AND/OR、星期、半开本地时间、跨午夜说明和日期例外语义；日期例外由用户维护，界面显示“尚未填写日期例外”，不下载或宣称同步中国法定节假日。时区是可搜索下拉：显示 IANA 名和按当前时间计算的 UTC 偏移，支持名称及 `+8`、`+5:45` 等数字匹配，始终保存 IANA 名并标明偏移可能随夏令时变化。目录优先用 `Intl.supportedValuesOf`，不可用时明确说明并保留已保存/本机/最近值，合法旧值不会被自动替换；下拉支持上下键/Enter/Escape、读屏 aria、无结果提示、窄窗口和明暗自适应。
- 本机若有旧的条件模板，时段页会提示“导入为时段”：先把模板转成时段草稿，按本机时区补齐并逐个可改，点“生效”才进入配置；导入完成或用户关闭提示后不再显示。只读取版本 1 的模板存储，最多 32 个；损坏或未知版本不会导入，也不会覆盖原数据。
- 组和时段的编辑同样经同一快照上的整份配置 PUT，revision 不匹配返回 409 并要求按最新配置重新确认；删除被引用对象在前端拒绝。
- 编辑、预览和提交使用隔离测试 fixture；正式构建不包含演示/预览 fixture。浏览器模拟证据不等同原生安装验收，真实迁移和付费验收仍需单独授权。

## C8 服务管理（当前所需验证 PASS，有界原生证据）

- 导航包含既有页面并新增“OpenCode 配置”，分组为路由/接入/运行/设置等入口。左下角第一排只保留 Core、提供商、OpenCode 三个横向状态点，点击整块区域进入服务页。三盏灯同时提供颜色、符号和完整读屏/悬停原因。第二排显示 Core 当前进程 RSS；第三排仅在脱敏 helper 实际运行时显示其 RSS，读数按 MB/GB 展示，不可用显示 `—`。悬停或键盘聚焦该区域会在右侧显示逐行图标、名称、状态和可见运存浮窗；移入浮窗、Escape、失焦和窄窗口行为沿用同一状态源。今日用量的展示入口现为“用量 Usage”（内部页键仍是`运行状态`）。
- 服务页包含 Core、数据面、提供商、OpenCode 接入和日志。Core 显示来源、版本、PID、地址、配置版本；任意来源都可停止/重启。有在途请求时先确认最多 30 秒排空；重启后由本 GUI 启动。没有 router 路径时不能重启。其他进程超时只提示，不强杀。
- 正式 Core 通过固定用户级 instance.lock 防重复；`sluice stop` 走认证控制接口并最多等待 40 秒。Core 日志在 `<state>/logs/core.log`（0600，5 MB，三份轮换），服务页手动读取最近 200 行。数据面健康检查只在服务页和窗口可见时每 30 秒运行，不带 token、不请求模型。
- “登录时打开 Sluice”是独立可选开关，默认关，状态以官方 autostart 插件读回为准，不写入 GUI 设置；登录时通过 `--hidden` 仅显示菜单栏。是否启动 Core 仍由原来的“打开 GUI 时自动启动 Core”决定。
- OpenCode 在“应用连接”或接入片段窗口选择 v1（默认）/v2；这是 provider-only 片段配置，不自动检测已安装的 OpenCode，也不等同于下方的模型编辑器。默认目标只在本次会话显式选择后检查，未选择时只返回路径、不读取默认文件；只比较地址、token 文件引用和路由，显示 `agent`/`agents` 引用，不读取 token 内容、auth.json 或 v2 凭据数据库。v2 按文件先归一化：同一文件的原生 `providers`/`agents` 条目优先于旧条目，再合并后续文件。当前开发源码可选择已有或新建的 `.json`/`.jsonc` 目标（扩展名大小写不敏感），或恢复全局默认目标；新建位置在保存前不创建文件，取消选择保留原目标/草稿/预览。本次会话选定的目标在应用连接、服务页和模型编辑器间共用；重启后只有模型编辑器恢复该选择，应用连接和服务页的 provider-only 预览要求重新选择。新文件保存后若消失，不会直接按原预览重建。检查跟随目标文件，自定义文件只报告文件匹配，不声称 OpenCode 已加载。写入须单独预览确认并显示完整目标路径，切换文件使旧预览失效：只写入所选文件中对应版本的 `provider.sluice` 或 `providers.sluice`，不写入、不重建、也不自动迁移旧 `model-router`/`local-router` 条目；旧条目及引用仅保持兼容读取。先逐字节验证 0600 备份，保留其余字节/权限/注释，修改时间或目录身份变化则拒绝。第三方写的同名条目或形状不符会报冲突且不覆盖。本源码不包含 OpenCode 自动迁移；独立手动升级脚本后续交付。项目配置可使用项目内的 `opencode.json`，其他文件名需自行确认 OpenCode 的加载方式。保存只代表文件已写入；V2 通常自动重载，不再要求无条件重启，保存不等于已加载或运行时已选模。切换版本会丢弃旧检查结果和未完成的预览；详见[接入说明](../../docs/opencode.md)。
- **开发验证必须隔离**：`ROUTER_TEST_INSTANCE=1` 且显式 config/state 都在默认目录之外。debug 试用提供 `MODELROUTER_AUTOSTART_TEST=1`（不注册系统登录项）和 `MODELROUTER_OPENCODE_CONFIG_DIR`（测试配置目录）；release 忽略这两个覆盖。当前 c4-trial 源码已设置这些隔离变量，历史部署副本不代表已更新。
- 以下 C3–C7 原生结果都是历史证据，不替代 C8；C8 当前结果见下方最终复验摘要。隐藏启动仍 UNVERIFIED；不要连接、停止或探测 `/Applications/Sluice.app` 的真实 Core，不读写真实用户设置或 OpenCode 配置。
- C8 review-fix：运行中的控制地址、身份和有效路径来自已验证实例/现有快照，不因 TOML 中尚未生效的端口修改而改连其他地址。设置/接管和授权操作使用跨 await 的非阻塞预约；停止后确认锁、监听和 owned child 回收完成才重启。原生在操作前重新检查在途数；旧快照为零不代表可跳过新确认，菜单栏与窗口共用此流程。
- OpenCode 的读取、备份、暂存和发布绑定到逐级 nofollow 打开的目录 FD；目录被换掉则拒绝，缺失目标用独占发布避免覆盖并发新建文件。**已有文件仍是最终版本检查后原子替换，不是与任意外部编辑器的绝对 CAS**：最后检查到 rename 之间的外部编辑存在残余竞态；备份保存的是获批原文，不保证包含之后的编辑。失败提示不声称“原文一定未覆盖”。
- 状态灯在原生支持的 640px 宽度可收起成图标；短窗口保持底部入口、导航单独滚动。当前已有下述原生布局及程序化 WK 焦点证据，不冒充物理键盘/人工验收。C8 仅在明确 opt-in 后使用当前源码 harness 和经复核的私有 env-i 包装器；下文历史部署副本/共享真实缓存的命令不适用于 C8。

## OpenCode V2 模型编辑（当前源码，未发布）

- 独立的“OpenCode 配置”页不是 provider-only 片段流程。选过一次已有 `.json`/`.jsonc`（扩展名大小写不敏感，`.JsOnC` 可用）后路径存入 GUI 私有设置，重启后打开该页即读取；页面顶部显示路径和“更换文件…”。记住的文件不存在或不可读时显示“文件不在了”并要求更换，不静默改用默认文件；默认文件仍只在用户明确选过后才读写。新建位置在保存前不创建文件，取消系统选择保留当前目标、草稿和预览。
- 列出根 `model`、文件声明的 `small_model`，以及 `agents`（V1 为 `agent`）下的每个 Agent，并标出主 Agent / 子 Agent；子 Agent 可编辑，未写 `model` 的显示“继承根级”也可设置。每行可选 OpenCode 模型（文件里非 Router provider 声明的模型及 variant，也可手填）或 Router 路由（Core 已连接时列出其全部路由，否则只列文件已声明项；variant 从该路由在文件里的 variants 选）。选择文件里尚未声明的 Router 路由时，预览只把该路由声明写进 canonical `sluice` 条目（不存在时创建），不扩展或重建旧 `model-router`/`local-router` 条目，`limit` 取 Core 的 `open_code_limit`；不需要单独的“同步路由接入”勾选。未改变的模型对象和 `#variant` 保留；根级 variant 不作为持久会话默认值的保证。每行显示当前所选模型的输入上限（`limit.input`，否则 `context`），预览列出切换前后的上限。
- 每次写入先预览完整目标路径和字段变更；预览不显示旧值、provider/token 或私有文件内容。原始配置、凭据、备份和 journal 完整字节只留在 Rust，不进入 WebView、浏览器存储或日志。malformed、重复/歧义键、不支持值、ACL、符号链接或目录替换均保守拒绝。
- 保存只影响所选文件：注释、未知字节、其他 Agent/provider 和未编辑字段保留；已有文件旁先生成 0600 逐字节备份，undo journal 位于私有 0700 目录、记录 0600。发布结果不确定时返回 recovery-required，不假装成功、不自动回滚或重试；恢复/对账走既有显式流程。
- 撤销按 journal 中记录字段逐项执行且整体 all-or-nothing：任一已记录字段漂移则拒绝撤销并保持文件不变；保存后新增的无关字段及其他未触及字节/注释会保留。只在该次编辑创建且无注释/无关内容的空容器上做必要清理。
- OpenCode 模型选择使用 OpenCode 已有连接/模型 ID，属于离线选择，不校验账户、endpoint、可用性或 OAuth；非 Router provider 声明的模型和 variant 都可选。Router 选择是完整 `<router-provider>/<route>` 引用（新声明只用 `sluice`；旧 `model-router`/`local-router` 仅兼容读取，可带 `#variant`）；已声明路线离线可选，来自 Core 但尚未声明的路线需要已验证连接的 Core，由预览只向 canonical `sluice` 条目自动补声明。目标不可用可能触发 OpenCode 回退，不保证可用性。
- 保存、加载、运行时选模和认证仍是独立事实，但页面只保留“写入只对新开的会话和新的子 Agent 调用生效”一行。V2 通常自动重载；保存不是加载、运行时或认证成功的证明。当前会话单独保存自己的选模，修改根/Agent 声明不会立即切换已有会话；选择 primary Agent ID 也不改会话存储的模型。OpenCode OAuth/账号由 OpenCode 管理，Sluice 不读取或修改 auth.json/凭据数据库。
- 项目/发现的 `.opencode` 与托管配置可能覆盖全局值；编辑任意文件不证明 OpenCode 会加载它。最终检查到 rename 之间与外部编辑器仍有残余竞态，不是绝对 CAS；备份只含获批原文，不保证包含之后的外部编辑。详见[接入说明](../../docs/opencode.md)。

### C8 最终复验 — 2026-10-22（非本次文档重跑）

- 权威私有记录：`/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/c8-final-revalidation-report.md`，`feature/gui` / `b38aa4c` 的既有 dirty 源码；**全部所需检查 PASS**：GUI **762/33 文件**、Rust **116**、Python **57**，完整 Go fast、race（**600.145s**，含 internal/integration）、integration、根 tsc、GUI build、clippy/fmt 均 PASS。**21 个具名 Go C8 用例**由完整 internal 测试覆盖，不虚构 Go 总数。
- 恰好一次 fresh current-source strict native **PASS_WITH_UNVERIFIED_HIDDEN_START**；12 张目标窗口 PNG、生命周期/菜单确认、私有 OpenCode 备份、fake autostart、窄/短窗与手动日志刷新证据见 [trial 最终摘要](scripts/c4_trial/README.md#c8-final-current-validation--2026-10-22-pass-with-explicit-limits)。正常用户锁另保留先前独立 private-HOME CLI 证明，不声称此次新增原生验证。
- 六次旧 native **FAIL** 全部保留；历史 500ms capacity deadline 间歇失败**未修复**，最近两次 gate 未复现，不等于环境全部修好。SQLite canonical-path 夹具兼容问题已修复，未放宽 HTTP503 或容量断言。
- **未验证/未运行**：可选 `--hidden` 启动、用户系统登录项注册/OS 登录、人工物理输入验收、真实提供商和 release 打包。WK/菜单操作是程序化证据；已有文件 check→rename 的外部编辑竞态仍在，不是绝对 CAS。
- 复验未触碰真实 Core、受保护用户状态/GUI 设置、真实 OpenCode 配置或 auth，费用 **0**；本次仅同步文档，不重跑测试或启动 GUI/Core。

## 当前 C7 隔离试用（C3+C4 用户验收为历史 ALL PASS）

版本化源码、当前 C7 步骤及保留的历史 **C3 五操作 + C4** 人工清单在
[`scripts/c4_trial/README.md`](scripts/c4_trial/README.md)。实际副本放在相邻
`router-lab/c4-trial-tools/`，当前副本已就绪，无需另行部署或预启动。
以下 `<workspace>` 指包含本仓库和 `router-lab` 的本地目录：

启动（前台，保留终端）：

```sh
<workspace>/router-lab/c4-trial start
```

停止（另一个终端）：

```sh
<workspace>/router-lab/c4-trial stop
```

启动会离线构建本轮 Core/debug GUI，在全新私有 HOME/state 中运行两个假上游、
8 会话持续流量和手动 GUI；不会复用原 lab/core 或现有 C3 目录。
实际 GUI 不启用自动 C3 探针；debug-only `GUI_C4_TRIAL_ROOT` 限定设置路径，
Core 通过 macOS Seatbelt 仅可出站到本轮 IPv4 假上游端口，隔离不支持即拒绝。
工具不会启动/修改真实服务、安装应用、切换模型/提供商或修改系统减少动态效果。
停止只清理本轮自己的进程和试用数据，不删除其他 lab 资产；重复 stop 安全。
固定 data/control/fake 端口为 18917/18918/18921/18922，占用则拒绝启动，
不要杀未知进程或默认 Core。普通用户无需选择 stress/acceptance 模式。

2026-10-20 tester/controller 提供最终原生结果：修正后的真实 C4 workflow
**21/21 检查点至 ProbeComplete PASS**，独立同序号 SUM 指标核对、真实系统减少动态效果
双向事件与原值恢复、单独 100 会话/20 路由合成性能夹具观测，以及新手动 start/拒绝重复
start/SIGINT/stop/重复 stop 清理均 PASS。完整数字和边界见 trial README 的最终记录；
报告工件尚未保存，此处依据 controller 提供的 tester 事实，不是本次文档 worker 重跑。
首次原生 packet 运行仍为 **FAIL，确切唯一原因未知**；夹具和 observer 在后续 PASS 前修正。
独立性能夹具不替代真实 workflow UI，也不证明完整 Vue/GPU 耗时或人眼流畅。
**历史用户确认：C4 全部检查及 C3+C4 合并 computer-use 功能试用 ALL PASS，截图已留档**；
由用户安排 computer use 操作，不把 agent 探针当成人工验收，也不扩展为所有物理输入路径的证明。
下文 C3/G1/G2 历史结论保留，不升级为当前 C4 或用户验收证据。

2026-10-21 历史 C5-only 基线由实际 `c4-trial start --test-acceptance=c5` 离线重建并运行，
**13/13 原生检查点至 ProbeComplete PASS**，无 false receipt/teardown。六类技术字段均通过
trusted input、精确小写值、三个属性与 blur 后保留检查；实际新建 `c5-link`，OpenCode 引用仅输入后取消、未保存。
中文 build→fake-b 警告匹配更新快照；换页清除、B→A 结果替换和约 8 秒消失均通过，期间快照继续更新。
正常 stop/重复 stop 与进程、端口、目录清理 PASS；简要独立核对与历史 FAIL/INCOMPLETE 见 trial README。
这是 tester 提供的本机 owned WKWebView/fake-only 有界证据，不是本次文档重跑、物理键盘/全部 IME 或绝对事件队列隔离证明。
普通使用仍只用上面的 start/stop；C5 flag 仅供 agent/tester 验证，不修改 OS 偏好。

**当前 C7（2026-10-21，tester/controller 提供）：最新所需自动化功能验证 PASS，有边界。**
GUI 680 测试及最终源码原生 13/13（含 C7 block）通过；新 owned run
`0391f7090c3640228eb7f4b0d1a3323e` 正常 start/stop/重复 stop 均 0，10 组进程全消失、根目录删除、端口释放。
同一 421 文件指纹 `9e511…` 的失败轮 `0f986…` 仍是 FAIL、根因未知；受控的一次不改源码重现 PASS
不等于“环境已修复”。较早 `2bac…` PASS 单列历史。完整 receipts、闭集假上游参数和请求核对见
[trial 当前摘要](scripts/c4_trial/README.md#current-c7-validation--2026-10-21-testercontroller-supplied)。
实际 Vue 浏览器在 375×480/812、明暗主题、无横向溢出、40px 胶囊、面板/列表至少 12px 边距，
以及滚轮/PageDown 读到最后思考参数段、模拟 reduced motion 均 PASS；不是原生 375px 或 OS 偏好验证。
较早浏览器 MRU 持久化/暂存 prune/无凭据元数据验证另为 PASS；原生 MRU 落盘 flush 未验证，
未为此搜索全局 WebKit 存储。**用户手动 §6.3.3 仍待验，不声称 C7 全用户验收 PASS。**
本次文档跟进不重跑这些测试、不启动运行时，不执行任何 OpenCode、付费/真实提供商或真实状态操作，不改 Rust。

## 历史 C7 路由、思考程度与保留的 C3–C5 能力

本节保留 C7 时期的内联编辑与验证说明，不代表当前浮窗布局或路由策略验收；当前行为以上方的“路由浮窗、组和时段”一节为准。

GUI 控制代码独立保存在 `src/control/`：从 `apps/tui/src` 的 `0152f99` 复制九个纯模块，再独立升级到 API3；纯逻辑测试在 `tests/control/`，使用 Vitest。C2 解码/schema 已兼容公共模型、`cache_expired` 和 900 秒窗口的 `route_stats`；当前配置解码要求 `router_version:6` 与 provider `protocol`，快照解码接受 `openai-compatible`/四个同名 protocol api，未知值明确失败。TUI 保持冻结 v2，仅支持旧 Core。GUI Rust 开放限定的 v3 snapshot、events、selection、model、config GET/PUT 路由，从 schema 4 TOML 投影控制地址；不直接读取 router.json、OpenCode auth.json 或数据库。C3 基于用户 C2 修正 `fe5d7ce`，该修正行为保持不变。

当前九项导航按组排列为：路由（首页）、实时路由；提供商（显示名 AI 服务）、模型；用量 Usage（内部页键仍为`运行状态`）、脱敏；应用连接、OpenCode 配置；以及设置。路由是内联“路由 → 模型 → 目标”流水线，可搜索、展开详情、查看改动后 Apply；模型/目标/思考变更一次 config PUT 提交，等待匹配的更新快照才显示生效。点遮罩暂存不写入，换页后恢复会在最新 GET 上重投影意图并提示失效引用的裁剪；思考支持跟随、模型全局与本路由“本次”覆盖。提供商/模型仍用整份 GET/PUT 编辑，已保存凭据用 `keep` 保留。409 丢弃当前草稿并重新加载，失败明确提示、不自动重试。配置与快照 revision/epoch/连接代次匹配才可编辑；背景 inert、busy 互斥，仍只有一个 controller/SSE。所有路由共用 `/v1`，请求 model 为路由 id（OpenCode 为 `sluice/<id>`）；没有每路由独立地址、保留 id 或固定旧 model 常量。

价格只展示、不自动切换；数值只匹配已核实的精确上游 ID：`deepseek-flash`（明确别名 `deepseek-v4-flash` / `deepseek-v4-flash-vision-exp`）、`deepseek-v4-pro`。
2026-10-21 核实来源：[DeepSeek 官方价格](https://api-docs.deepseek.com/zh-cn/quick_start/pricing)，单位元/百万 tokens，顺序为未缓存输入/输出/缓存命中：Flash 低峰 **1/4/0.02**、高峰 **2/8/0.04**；Pro 低峰 **4.5/13.5/0.15**、高峰 **9/27/0.30**。
未核实的 `deepseek-v4.1-flash` / `deepseek-v4.1-pro` 只显示“高峰价是低峰的 2 倍”，不猜映射或价格。时段为 UTC 工作日 01–04/06–10，按本机时区展示，未计法定节假日。

C5 的保存警告与操作结果：
- `selection_changed:<链接>` → “<链接> 的当前提供商已不在生效列表里，已切到 <新提供商>”；新提供商只取匹配保存 revision/epoch/连接代次的更新快照。尚未收到时显示“等待更新后的快照确认选择”，不取旧 GET/草稿；确认后不被后续快照改写，也不重置计时。
- `declaration_limits_changed:<链接>` → “<链接> 宣告的上限变了，需要重新复制接入片段并重启一次 OpenCode”；`selection_not_persisted` → “有链接的选择没能写进数据库，Core 会在下次修改或重启时重试”；未知代码按安全纯文本原样显示。
- 全局仅一个操作结果（包括设置保存）：新操作立即替换/清除旧结果；成功/警告 8 秒后或换页时清除。错误（含 409、保存后的有效配置刷新/设置检查失败）跨时间/页面保留，直到关闭或下次操作；过期回调不能覆盖新结果。
- 链接名、提供商 id、模型 id、上游模型名、自定义地址、OpenCode 引用名设置 `autocapitalize="off" autocorrect="off" spellcheck="false"`，覆盖新建/编辑及动态上游字段；既有 id 仍禁用编辑，名称/显示名等人类字段不变。没有新 schema/API/DB 版本或依赖。

C4 实时路由只读复用这一个快照流，不轮询、不在此页切换：只显示最近 5 分钟有动态的卡片和连线（在途请求始终算有动态），闲置 10 秒变淡，切换目标后新目标卡要等第一个请求才出现，候选目标不显示；本地记录不可用时显示全部且不变淡，断连时计时冻结在最后一份快照。目标卡只留提供商 logo、模型徽标、命中率、tok/s、最接近用完的剩余额度（提供商名、上游模型和额度明细在悬停提示），面板变窄时从右往左隐藏，所有宽度都保留连线，额度只是观察结果、不影响路由选择。实线为当前路由，虚线为其他目标；卡片进出和让位有动画，每个请求一个圆点走完去程、等待、回程（成功空心、失败红环并抖动目标卡，故障转移先退回路由卡再飞向新目标）。先在路由页 Apply，再观察图；可按路由筛选，表格与详情抽屉都只显示 6 位会话 id。系统“减少动态效果”关闭飞行、闪烁和位移而保留静止圆点、状态与表格更新，隐藏窗口不请求动画帧并停止本地缓存倒计时，不另建连接或取消 SSE。待定 token 预留期间，速率显示“约 估计值/上限”；`estimated_used` 是可选增量，Rust 对 snapshot REST 与 SSE 都发送固定 `X-ModelRouter-Capacity-Estimate: 1`，没有该头时保持旧形状，旧 Core 无该字段时显示“未知”。

链接/路由/连线/汇总用近 15 分钟 `route_stats`，命中率为 SUM(cached)/SUM(prompt)，速度为 1000×SUM(speed_output)/SUM(generation_ms)，只计符合条件的请求，不平均各行比例。会话/请求明细只用最近 50 个请求，不是完整历史；截断/不可用明确提示，未知不当作 0，没有可用指标显示 `—`，未知未来决策保留原值。路由卡片仅在 `credential_state=unavailable` 时显示“凭据不可用”，悬停为“最近一次本地观察：凭据不可用（可能早于凭据修改）”；可读/未检查/缺失观察不显示凭据文字或 hover。这仍只是**该 provider id 缓存的最后一次本地观察**，可能早于修改或 id 复用；不主动读 key，不代表当前可用或上游认证成功。

迁移只在 Core 停止后显式确认执行，并说明 `config.toml.schema3.bak` / `accounts.json.v1.bak` 备份；成功后由用户启动，不自动迁移/重启。C5 允许 schema 3 + 已有 router.json 的中断迁移续做，但须严格解析后与重新生成的文档一致、两个备份均核对通过，最后才写 config；不覆盖匹配 router 的既有字节，不一致仍以固定安全错误拒绝。原有 OpenCode 片段显示/复制流程仍只供手动合并；C8 新增的显式确认写入另见上文。GUI/Rust 不读取 OpenCode auth.json，不解析已保存凭据，也不自动联网验证 key；新 key 只在表单草稿与瞬时请求中传递。升级前停止 Core 并完整备份 config/state；C2 DB 003 不支持直接降级，回退须配套旧二进制与升级前备份。**实际真实用户配置迁移尚未执行**；真实用户/lab 迁移仍需单独授权。

历史 C3 隔离原生 agent 步骤 **1–5 PASS**，包含恰好 **2 次 curl → fake 上游请求**；合成迁移 **PASS**。当时用户步骤 6 合并待验的状态已由上面的 C3+C4 功能验收取代，仍不声称真实提供商验证。C3 重跑入口见下方“C3 隔离验证探针”：固定 debug identifier 与严格私有路径约束不变，保留检查点和迁移说明。

仅 macOS arm64 的 Tauri 2 / Vue 3，保留设置、owned Core 启停及原生托盘。下文 G1/G2 真实运行记录与脚本使用旧导航，仅属历史基线，不是当前 C3 证明，不应直接用于 C3 验收；旧 schema 3 lab 须先经授权显式迁移，不能直接启动或自动迁移真实配置。G1/G2 当时完成隔离 router-lab 的真实 WKWebView 集成和本机 `.app` 打包；G2 最终轮连续隐藏 600149ms 后 CLI→原生 title 为 831ms。当时不包含物理按键、红色关闭、Dock 的人工验收。

**运行安全：App 挂载即按 GUI 设置连接 Core。任何开发运行（包括下面的历史 G0 探针）前，必须先准备隔离的 GUI 配置/HOME，并将三个路径显式指向 router-lab；不要用默认设置运行冒烟测试。** Rust 从 Core config 取控制地址、只读取 control-token；令牌不进入 WebView。离线检查/构建不会启动 App。

在 `apps/gui` 运行（独立 Bun 配置，隔离根目录 OpenTUI preload）：

```sh
bun install --frozen-lockfile
bun run check                 # vue-tsc --noEmit + vitest run，单 worker 限制离线验证资源
bun run build                 # 前端构建
bun run tauri dev             # 仅准备隔离设置后运行；挂载即连接，Vite 只监听 127.0.0.1:14210
bun run tauri build --bundles app --no-sign # 本机 .app，不安装、不签名/公证
```

Rust 检查在 `src-tauri`：`cargo test`、`cargo clippy -- -D warnings`、`cargo fmt --check`。子进程测试仅使用临时 TERM 脚本，控制请求只访问本地 fake；编译和离线测试不代表真实原生退出入口已验收。

## 菜单栏与可选自动启动

- 应用菜单保留自定义“退出 Sluice”（⌘Q，仍走生命周期确认），并保留系统原生“编辑”菜单：撤销/重做/剪切/复制/粘贴/全选使用 macOS 原生 responder selector，因此输入框内的 ⌘C/⌘V/⌘X/⌘A/⌘Z 可用；不新增剪贴板插件、权限或前端按键拦截。此项有 Rust 源码结构守卫，但物理按键与原生运行仍属人工验收。
- 图标复用 G0 占位并设为系统 template；旁边显示第一个入口的当前账号（最多 20 字符），未连接显示 `—`。原生菜单有连接/Core 状态、入口账号勾选、启动/停止、打开窗口、退出；最多投影 16 个入口、每入口 32 个账号，完整列表仍在窗口。
- App/WebView 仍持有唯一 controller/SSE，经限定的 Rust v3 传输访问 Core；快照、phase/stale、Core 状态和操作锁变化均发布 `tray_update(model)`，相同投影不重建菜单。C8 Rust 只从既有 snapshot 传输保留已验证的 Core 身份/地址/路径元数据，健康检查不另轮询 Core/提供商，只向该数据地址无认证请求 `/healthz`。C3 子菜单标题含链接 id 与当前模型。隐藏不取消 SSE，保留已落地的 `backgroundThrottling: disabled`。
- 每条路由的子菜单先按快照 `routing.plan` 列出提供商，再列出支持当前模型的其他提供商；当前首选打勾，置顶项加“（置顶）”标记。点提供商即置顶（POST），有置顶时子菜单出现“恢复名单顺序”（DELETE）。连接身份或 revision 在恢复操作途中变化时，界面会静默放弃该操作，置顶状态以下一份快照为准，不自动重试。
- 托盘选择和停止先显示/聚焦主窗口，分别走窗口同一个选择/停止确认；点击菜单不会直接 POST 或发 TERM。启动走同一个 `core.start`；退出走现有 Rust owned-child 退出流程。菜单缓存禁用状态不是授权，App 处理事件时按实时状态重新校验。
- 设置新增“打开 GUI 时自动启动 Core”，`auto_start_core: bool`，默认关闭；旧三字段 JSON 兼容为 false，未知字段/token 仍拒绝。0600 原子写入与真实 owned-child 的 config/state 锁保持不变。
- 自动启动只在第一次连接结果明确为 `connect_failed` 且设置已成功读取、允许启动、无 owned child 时尝试一次；不抢外部 Core，不在配置/凭据/版本问题或后续掉线时触发，不在启动失败/child 退出后重复 spawn。启动后重置原 controller 的连接退避。设置读取失败仍可进设置手动修复，但不自动启动。
- C8 增加可选的登录时打开 GUI（不是独立启动 Core）；不包含通知或托盘用量。原生图标/菜单外观、focus 和隐藏窗口后的实际时延不以 Vitest 或 Rust seam 测试冒充通过。

根目录另跑 `go run ./scripts/verify fast`、`bunx tsc --noEmit -p tsconfig.json`；锁/计时器改动加 `go run ./scripts/verify race`。不运行冻结 audit/evidence/provenance 工具。

## .app 产物与签名边界

产物是 `src-tauri/target/release/bundle/macos/Sluice.app`；`bundle.active=true`，只生成 app，不生成 DMG。使用 `file` / `lipo -archs` 检查 `Contents/MacOS/sluice-gui`（本机为 arm64），`plutil -lint` 检查 Info.plist。不安装、不发布。

当前 CLI 2.12.3 的 `--no-sign` 明确跳过 bundler 签名及公证；没有请求 identity `-`。macOS arm64 链接器默认仍嵌入 `adhoc,linker-signed` Mach-O 签名，`codesign -dv --verbose=4` 可见 `TeamIdentifier=not set`、`Info.plist=not bound`、`Sealed Resources=none`。它不是 Developer ID 签名应用，不是完整 sealed bundle；`codesign --verify --strict` 失败是此未签名 bundle 的已知限制，不应通过补签来掩盖。不要声称产物完全没有任何签名字节，也不保证下载后的 Gatekeeper 放行。

## 安全重现 G1 WKWebView 集成（仅开发，费用 0）

探针只编入 debug 原生程序，默认关闭；固定 identifier + `GUI_G1_PROBE` 双重开启，不得与 G0 同时启用。只操控真实 DOM 按钮、固定原生退出动作，回报枚举步骤/布尔/时间戳，不记录 DOM、响应体或秘密，不在 Rust 解析快照。生产 release 不含该命令或脚本。

1. 先检查 lab README/脚本及端口：`lsof -nP -iTCP:18788 -sTCP:LISTEN`（也检查 data 18787）。有未知 Core 就只连接、不要启动 owned 场景或停止它；不得按端口杀进程。保留 lab state/DB。
2. **只构建、不运行**，在 `apps/gui`：

   ```sh
   bun run tauri build --debug --no-bundle --config '{"identifier":"local.modelrouter.gui.g1-runtime"}'
   # 若要验证 debug .app，同配置改用 --bundles app --no-sign。
   REAL_HOME="$HOME"
   RUN_HOME="$(mktemp -d /tmp/sluice-g1.XXXXXX)"
   env -u GUI_G0_PROBE -u VITE_GUI_G0_PROBE HOME="$RUN_HOME" GUI_G1_PROBE=paths \
     ./src-tauri/target/debug/sluice-gui
   ```

   `paths` 在建立 SettingsStore/ControlClient、页面挂载之前打印 Tauri 实际 home/app_config/app_log 路径并退出，不连 Core。**先看输出再预置设置，不得只假设 HOME 有效。** 本机原生实测是 `$RUN_HOME/Library/Application Support/local.modelrouter.gui.g1-runtime` 与 `$RUN_HOME/Library/Logs/local.modelrouter.gui.g1-runtime`；若输出不一致，停下核实，不尝试默认运行。
3. 在上一步实际返回的 config 目录预置权限 **0600** 的 `gui-settings.json`，字段完整且都非 null：

   ```json
   {
     "router_path": "<workspace>/router-lab/lab-router",
     "config_path": "<workspace>/router-lab/core/config.toml",
     "state_dir": "<workspace>/router-lab/core/state"
   }
   ```

   同时准备上一步实际返回的日志目录。此旧三字段示例的 `auto_start_core` 默认 false；需要验证自动启动时显式加布尔字段。

   **多客户端排空必须用本分支构建的 Core（包含 `11f7be4` SSE 最小修复），不能链接未经更新的全局旧 router 并声称通过。** lab-router 脚本执行 `$HOME/.local/bin/sluice`；在仓库根目录先为隔离 HOME 创建 `.local/bin`，再执行 `go build -o "$RUN_HOME/.local/bin/sluice" ./cmd/sluice`，仅写入临时运行环境，不全局安装。GUI 与另一个 lab CLI 都使用这同一个隔离 HOME。不要复制 token、accounts 或 auth 文件。lab 的 opencode 凭据引用由 Core/CLI 内部解析；隔离 HOME 没有这些凭据时，可仅给测试进程传 `XDG_DATA_HOME="$REAL_HOME/.local/share"`，不改、不打印任何 OpenCode 文件。GUI 本身只读 control-token。
4. 记录 GUI PID（以及它新启动的子进程 PID），再运行：

   ```sh
   env -u GUI_G0_PROBE -u VITE_GUI_G0_PROBE HOME="$RUN_HOME" \
     XDG_DATA_HOME="$REAL_HOME/.local/share" GUI_G1_PROBE=owned \
     ./src-tauri/target/debug/sluice-gui
   ```

   探针会：DOM 点击启动 → 显示 go-a/go-b → 记录开始选择 → 暂选 go-a → 打印 `WaitingCli`。**另一个终端**使用同一 HOME/XDG 环境执行 `…/router-lab/lab-router use go-b --endpoint lab`（显式 endpoint，CLI 内部读令牌，不用 curl）。观察 `CliGoB` 时间戳（约 1 秒）→ DOM 点击 go-a 并确认 → 导航/设置原值保存/日志 → 合成 Cmd+Q 后取消 → API close/hide/show → 恢复开始选择 → 确认停止 → 等待退出码 0 → 退出无 child 的 GUI。用 `core.log` 的 TERM/实际退出记录和 18788 释放核实；若失败不要声称完成，先保留安全日志并仅清理本轮记录的进程。
5. `GUI_G1_PROBE=external` 只验证已连接 Core 的外部/no-stop 界面并退出 GUI，不停止 Core。可由自己持有的独立 lab CLI Child 验证其仍活着，再仅停止该 Child；不要拿用户真实 Core 做这项测试。`quit` 模式启动 owned Core，走合成菜单退出→真实 Vue 确认→等待实际退出；`native` 模式启动 owned Core 后执行延迟 `NSApplication.terminate`，仅验证 TERM 兜底，不等待排空。每轮重新确认 18788 空闲，所有模式都不会发上游请求。

原生运行实测包括 Channel 快照/SSE/select、event listen/unlisten ACL、设置路径锁定/保存、日志、停止、取消退出、确认退出与原生 TERM 兜底。API show **不等于 Dock reopen**，合成 Cmd+Q **不等于物理按键**；页面刷新期间的迟订阅及 35 秒强杀风险提示由离线回归覆盖，未对真实 lab 做强杀或耗费请求制造长排空。

## 安全重现 G2 原生 probe（仅 debug，费用 0）

独立 `GUI_G2_PROBE` + 固定 identifier `local.modelrouter.gui.g2-runtime`；G0/G1 环境变量必须全部 unset，不能把旧 G1 自动动作当成 G2 验收。默认没有 probe capability，release 不编译命令/脚本/原生 hook。不装插件，不开放 core 默认权限。先检查 18787、18788、14210 的 LISTEN；有未知监听就停下，不杀进程。

以下在 `apps/gui`，`RUN` 必须是**本轮新建的 0700 私有目录**；不要复用 G1 HOME。先保留真实 HOME 仅用于构建缓存，正常 shell 运行 harness（它只给测试进程传只读 XDG 引用）：

```sh
RUN="$(mktemp -d /tmp/sluice-g2.XXXXXX)"
mkdir -m 700 "$RUN/home"
env HOME="$RUN/home" CARGO_HOME="$HOME/.cargo" RUSTUP_HOME="$HOME/.rustup" \
  bun run tauri build --debug --no-bundle --config '{"identifier":"local.modelrouter.gui.g2-runtime"}'
env -u GUI_G0_PROBE -u VITE_GUI_G0_PROBE -u GUI_G1_PROBE \
  HOME="$RUN/home" GUI_G2_PROBE=paths ./src-tauri/target/debug/sluice-gui
```

`paths` 在 SettingsStore/ControlClient/页面挂载之前退出 0。先核对输出：home 应在 `$RUN/home`（`/var` 可能规范化为 `/private/var`），config/log 应分别是其下 `Library/Application Support/local.modelrouter.gui.g2-runtime` 和 `Library/Logs/local.modelrouter.gui.g2-runtime`。不一致就停止，不能猜路径后默认启动。

```sh
# 仅在上一步实际路径一致后；引号内路径就是已核对的路径。
mkdir -p "$RUN/home/.local/bin" \
  "$RUN/home/Library/Application Support/local.modelrouter.gui.g2-runtime" \
  "$RUN/home/Library/Logs/local.modelrouter.gui.g2-runtime"
# apps/gui 的上两级是当前 worktree 根。输出必须是隔离 HOME 的 sluice，不链接旧全局版本。
env HOME="$RUN/home" GOCACHE="$HOME/Library/Caches/go-build" GOMODCACHE="$HOME/go/pkg/mod" \
  go -C ../.. build -o "$RUN/home/.local/bin/sluice" ./cmd/sluice
python3 scripts/g2-runtime.py owned "$RUN"     # 连续隐藏至少600000ms；工具timeout用900000ms
python3 scripts/g2-runtime.py auto "$RUN"      # 首次connect_failed后仅启动一次
python3 scripts/g2-runtime.py external "$RUN"  # harness自己持有外部lab child；GUI不抢/不停
python3 scripts/g2-runtime.py quit "$RUN"      # 原生退出→Vue取消→再次退出并确认
```

harness 每场先写 **0600、完整显式 lab 三路径**设置：router 为相邻 `router-lab/lab-router`、config 为 `router-lab/core/config.toml`、state 为 `router-lab/core/state`，owned/quit 的 `auto_start_core=false`，auto/external 才为 true。lab-router 内部执行隔离 `$HOME/.local/bin/sluice`；harness 不打开凭据/config/state/DB，Core/CLI 内部解析现有 opencode 引用，只给测试进程传 `XDG_DATA_HOME=<真实HOME>/.local/share`。不运行 OpenCode、doctor live 或数据面请求。

`owned` 实跑：原生菜单启动 → 核对初始 title/CheckMenuItem → 非当前菜单选择先 show/focus、同一 Vue 确认；确认前与取消后另一个 CLI 子进程核对仍为 go-a、零 POST → 再次选择确认只有一次 POST → 回到 go-a → API close 触发真实 CloseRequested，隐藏至少 10 分钟 → **独立 CLI 子进程**切 go-b → 记录原生 title → 菜单唤窗、同框确认 → 恢复真实起始选择 → 原生停止菜单同框确认 → 等 Core code 0 → 退出 GUI。harness 保存 GUI/Core/CLI PID 与归属，失败也只清理自己持有/核过启动标识的进程，保留 lab state/DB；任何异常/超时都不是 PASS。

失败清理将选择恢复与进程清理分开：恢复 CLI 失败/超时不阻断 GUI、harness 持有的 external Child、逐个已记录 owned Core 的清理；某个 Child 的 40 秒 wait 或某个 Core 的核验/TERM 失败也不跳过后续项。owned PID 每次发 TERM 前仍核对保存的启动标识，清理/恢复时的 `ps` 限时 5 秒，最后有 40 秒端口释放观察；端口只作检查，不用来猜归属或扫杀，不删除 state/DB。各项错误仅汇总固定步骤/PID/异常类型并抛错，进程非零退出，原场景异常仍保留在异常链；只有场景和清理均成功才打印 PASS。超时后不会擅自强杀，也不把“已尝试清理”说成进程已退出。

无需启动 GUI/Core、读取凭据或新增依赖的离线回归（在 `apps/gui`）：

```sh
python3 -B -m unittest discover -s scripts -p 'test_g2_runtime.py' -v
```

测试仅编译/执行实际脚本的恢复 helper 与 `finally` AST，排除启动/路径预检和原生场景；进程、信号、端口与时间全部 mock。覆盖 CLI 失败/超时、选择恢复失败、GUI/external wait 超时、逐 PID 核验/信号失败继续清理、不匹配启动标识不发信号，以及失败结论/原异常保留；不是新的真实运行验收。

**证据真源：** title 经 Tauri `with_inner_tray_icon` / tray-icon `ns_status_item()` 读 `NSStatusItem.button.title`，在正常 `tray_update` 完成后按原生读回变化记录时间，不用 JS model 冒充，不定时 Rust 查询 Core。勾选读实际生产 `CheckMenuItem.is_checked()`：原生回调内 `NativeFlip` 先证明被点的非当前账号已被 muda 自动勾上，`FlipRestored` 再核对同一 handles 全部恢复为成功发布的 current；二者发生在 show/focus/emit 之前，不依赖 Vue 重建。启停读生产 MenuItem getter。点击先发合成原生 tray-view 鼠标事件，捕获 AppKit 开始跟踪的实际 NSMenu，再调用 `performActionForItemAtIndex`，因此经过 muda 安装的 NSMenuItem target/action，**不是直接调用业务 handler**。隐藏期间 JS 仅等自然 DOM MutationObserver，没有定时唤窗/前台动作或 Rust 控制轮询；若时延仍不达标，按规格停下来报告。

2026-10-19 最终轮实测：单轮隐藏开始 `1792373057396`，CLI 开始/返回 `1792373657545/1792373657574`，真实 title 读回 go-b `1792373658376`（831ms/返回后802ms），菜单 show/focus `1792373658652`，所以更新先于唤窗；全程只有一个 GUI EventsSend，隐藏期间没有重连。菜单勾选确认前已复位，取消不提交，确认后 current 等真实快照；停止/退出均 code 0，外部 child 存活直到 owner harness 自行 TERM。`ActionFocused` 是 set_focus 返回瞬间的原生采样，不是断言（AppKit 激活可稍后完成）；选择/停止的实际断言必须等原生 visible/focused 与 Vue 确认同时满足，不能只看 focus 请求返回。日志仅固定步骤/布尔/时间戳；路径预检与私有 PID 归属记录例外，不记录控制面正文/秘密。

这证明本机 debug WKWebView/原生 API 路径，不等于人手点击菜单栏、物理按键、Dock、红色按钮或 release App 的运行验收；release 本轮只构建未启动。一次本机 10 分钟通过也不保证所有 macOS/长期 App Nap 情况。

## C3 隔离验证探针（debug only，tester 操作）

`src-tauri/src/c3_probe.rs` 仅 debug 编译，以固定 identifier
`local.modelrouter.gui.c3-runtime` 和显式 `GUI_C3_PROBE=paths|workflow|migration` 开启。
G0/G1/G2（含 VITE 变量）必须全部 unset；release 无命令、动态 capability 或脚本注入。
tester 必须新建私有 `router-lab/c3-runtime.<suffix>/home`，先用 `paths` 核对实际
native HOME/config/log（读取设置、连接 Core、挂载 App 前退出），再准备私有显式设置：
同一 sandbox 的 `home/bin/router`、`core/config.toml`、`core/state`，`auto_start_core=false`。
现有 sandbox 内目录须 0700、配置/设置 0600、二进制 0700，不允许路径或祖先 symlink。
固定 data/control/fake-a/fake-b 端口为 18917/18918/18921/18922，先检查空闲，不杀未知进程。
`workflow` 只通过真实 DOM 操作 C3 表单；`BigReady`、`SmallReady` 各等 tester 一次独立 curl，
观察运行状态的真实新增完成请求行/上游模型，再继续。最后真实确认停止 owned Core、等退出码 0，
再走无 child 的正常 GUI 退出。失败只报告 `Failed false`，不强杀、不退出、不重试。
首个模型阶段另有固定检查点：`BigFormOpened` → `BigEditorClosed` → `BigCardVisible`
（真实卡片显示预期上下文/输出上限）→ `BigCardReady`（卡片操作可用）→ `SmallFormWaiting`
→ `SmallFormOpened` → `ModelsSaved`。保留最后一个检查点即可区分保存/卡片/下一表单等待；
仅磁盘上存在 fake-big 不能证明显示成功。无 DOM、正文、key 或异常文本日志，仍使用原 15 秒条件等待。
可选 `migration` 使用新建私有 `router-lab/c3-migration.<suffix>/home` 和同样的路径/端口约束，
由 tester 准备可迁移的合成 schema 3 配置/账号。探针等待迁移提示，核对启动禁用，点击迁移并确认
`config.toml.schema3.bak` / `accounts.json.v1.bak` 备份说明；迁移成功后才走 schema 4 的真实启动、
确认停止和正常退出。顺序为 Ready → CoreStarted → StopConfirm → Stopped → ProbeComplete → Quit；
tester 另核验备份、schema 4 和 child 回收。旧 schema owned-start/exit-2 路径由 Rust 单测覆盖，
不绕过 UI 启动保护或直接调用启动 IPC；不新增探针 gate/ACL/路径权限。
此探针不是用户步骤 6、C4 或原生运行已通过的声明。运行前仍由 tester 完整备份并持有进程归属。

## Core 归属与已知限制

- 只停止本次 GUI 自己启动且仍持有 `Child` 的 Core；外部 Core 请在启动它的终端按 Ctrl+C，GUI 不查 PID/端口/实例锁来找进程。
- 停止先确认，再发 SIGTERM 排空；停止中断开 GUI 自己的 SSE、禁用重连，避免占满 Core 的 30 秒排空窗口。35 秒后仍未退出才提供手动强制结束；SIGKILL 会中断请求，重启后记为 `interrupted`。
- 退出菜单（⌘Q）持有子进程时需确认“停止 Core 并退出”，等待实际退出；取消不会发停止信号。原生无法拦截的退出仅补发 SIGTERM，不等待排空。关闭窗口只是隐藏，Dock 再次显示。
- **GUI 崩溃时 Core 继续运行**；重开 GUI 后它显示为外部启动，不能由新 GUI 停止。这是已知限制，不会尝试恢复归属。
- stdout/stderr 追加到应用日志目录的 `core.log`；启动时超过 5 MiB 轮转一代为 `core.log.1`。Rust 另追加安全的 TERM/强杀/实际退出码记录（不是 Core 内部排空遥测）；原生无法等待的 Quit 只能保证 TERM 记录，不保证 GUI 回收后的退出行。设置页显示最多 200 行（不另限制单行字节数），外部 Core 的日志不在这里。
- 运行中的 owned Core 锁住 config/state 设置，需先停止；router 路径仍可修改。Finder 启动不会 source shell 配置，env 凭据需改用 file/opencode 引用，或从终端启动 Core。

## 可重复的 G0 runtime probe（仅开发）

```sh
GUI_G0_PROBE=1 VITE_GUI_G0_PROBE=1 bun run tauri dev --no-watch
```

以下为 G0 时的历史验证方式；现在 App 已有连接行为，必须先隔离设置。探针会真实打开 WKWebView，然后自动：

1. 从窗口 JS 回传 `JSON.parse` reviver `context.source`、int64 精度和 `isWellFormed` 的固定布尔结果；Rust 打印 `G0 WKWebView ...`。
2. 原生读取该 WKWebView 的 `inactiveSchedulingPolicy`（预期 `2 disabled=true`），而非仅检查 JSON 配置。
3. 调用窗口 close，记录真实 `CloseRequested` 与隐藏后的可见性，再重新显示。
4. 用合成 NSEvent 触发原生菜单 Cmd+Q key equivalent，记录自定义菜单回调并在探针模式中取消退出。
5. 在 run loop 延后调用 `NSApplication.terminate`，记录实际退出回调。macOS 26.3.1 / Tauri 2.12.4 的观察是直接 `G0 Exit`、没有 `ExitRequested`。

探针本身不读取任意路径/秘密、不请求网络、只允许固定布尔字段进入日志，**但不会禁用现在的 App 挂载连接**；Rust 探针代码在 release 中被排除，前端由 Vite 的 `DEV` 分支排除。默认 dev 不运行探针。探针 capability 只额外放行该自定义命令；G1 capability 只加自定义 IPC 和 event listen/unlisten，不开 core 默认权限，不装 http/shell/fs/dialog 插件。生产 CSP 的 connect-src 仅 IPC；开发 CSP 额外允许本机 Vite HMR。

**证据边界：** 合成菜单事件不等于物理按键；API close 不等于亲自点击红色按钮；原生 terminate 不等于亲自点击 Dock Quit。本轮不声称这些用户入口已通过。完整四项结论见 GUI 规格 §3 G0；G2 的实际 10 分钟隐藏结果与重现步骤见上节。

关闭窗口会隐藏，Dock reopen 回调会重新显示；非探针模式的自定义“退出 Sluice”现走上述 owned Core 确认流程。G0 当时尚未人工验证 Dock 交互。临时占用的 dev 端口不要通过杀未知进程解决。

`icons/source.svg` 是纯占位图标源；必要 PNG 由 `bun run tauri icon src-tauri/icons/source.svg --png 32` 生成，不是本轮视觉设计。

请求历史使用独立分页API，旧Core返回404时提示升级；详情保存历史ID与TTL事实，不读取当前规则来解释旧请求。界面筛选/epoch变化拒绝迟到结果，保持单SSE。

模型页“从提供商导入”先读本地缓存；联网按钮分别获取已保存提供商列表和公开models.dev资料。缓存最多10分钟，刷新失败不冒充新结果。勾选后可编辑公共ID、补全/明确接受上限，已有模型配置保留。能力与标价只读，不自动开放思考等级或计算账单；保存走现有revision/409流程，不改路由或selection。此处的组件测试不代替原生窗口或真实key验收。

应用连接诊断分“配置检查”和“流量观察”两区。暂无带标记流量不代表故障，失败请求也证明到达Router；旧Core不支持查询时显示升级。Rust只返回非秘密字段的变化摘要，首次良好检查后才建立当前窗口/epoch/版本基线，后续变化不会自动修复。单一30秒可见页周期复用现有流程，不发模型探测；隐藏/断开取消HTTP查询并屏蔽迟到IPC结果。真实OpenCode与物理窗口另行验收。

## 被动健康与多次尝试

路由不再维护目标允许列表，也没有单独的“启用故障转移”开关。每条路由有自己的名单和“最多尝试”1–4（新建路由默认 2）；尝试 1 的路由只发一次。GUI 只在当前连接的 capabilities v3 校验通过后允许修改尝试次数：精确匹配 `version:3`、`max_attempts:4`、`default_attempts:2` 与同一组 108 个状态码；旧版本或集合不匹配一律拒绝编辑并提示升级 Core。旧 GUI 拒绝 v3 属于有意的安全不兼容，Core 路由不依赖 GUI 解码能力。

名单在准入时冻结：起点（续接会话绑定的提供商，否则当前首选，置顶可覆盖）后接去重后的名单顺序，并按冻结的公共模型过滤。冷却或恢复占位的提供商直接跳过，不占尝试次数；每个请求最多记录 16 次跳过。只有完整的、未提交的 HTTP 拒绝可按 400、401、402、403、404、408、422、429 与 500–599 的有限矩阵换到下一个候选；普通 400/422 与可信的请求/内容/上下文中止从不换。传输/读取失败、取消、已提交响应、HTTP 200 信封/流失败都不换；恢复从不重放网络请求。全部候选都被跳过时，尝试 ≥2 返回 503 与 Retry-After；尝试 =1 不过健康闸门，仍发给起点一次。

提供商详情按需展开最近派发观察；只在该面板与窗口可见、连接有效时每30秒读本地 Core，切换提供商/epoch/revision 后取消并丢弃旧结果。未知不表示故障，无主动联网探测。历史详情区分请求时选择、准入目标、当前尝试与最终成功目标，列出每次派发、最多 16 次冷却跳过和每次尝试的用量；所有尝试用量有缺失时累计消费显示未知。实时图使用当前尝试目标，全局“当前选择”仍来自权威 selection；置顶和名单变化只影响之后的新回合。

本轮 GUI 单元测试与打包构建不构成默认应用运行、物理窗口/键盘或真实供应商计费验收；未安装或启动默认 GUI。
