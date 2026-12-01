# OpenDesign 登录与订阅额度集成设计

状态（2026-10-29）：用户于2026-10-27确认本设计，产品实现及原始离线验证已完成。Go 直连与原生 GUI 新设备授权、绑定、额度/钱包、重启恢复和解绑已完成真实验收；瞬时超时、实际操作及范围见[最新原生验收记录](../../evidence/2026-10-29-opendesign-native-acceptance.md)，实现历史见[实施记录](../../evidence/2026-10-27-opendesign-quota-integration.md)。此前探测凭据未导入产品绑定。

## 目标和范围

将已经在用户授权账户上验证成功的 OpenDesign 控制面读取路径接入 ModelRouter。
用户在「AI 服务 → 提供商」登录额度账户、确认当前工作区后，查看 Design Plan
窗口与独立的钱包余额，支持刷新、过期状态和移除本地绑定。现有 OpenCode Go、
CommandCode 查询行为及请求路由保持兼容。

只识别 OpenDesign 官方推理地址 `https://amr-link.open-design.ai/v1`（允许尾斜线
和显式443端口）。提供商可以继续使用已有推理 Key；本功能不会自动替换它。
不安装第三方插件或 CLI，不抓取 Cookie，不读取其他应用的登录凭据，不调用模型。
不在本轮加入按额度切换路由、自动充值、购买订阅、团队管理或远端凭据撤销功能。

## 方案比较与建议

| 方案 | 收益 | 代价 |
| --- | --- | --- |
| **建议：独立设备登录，Core 保存额度控制凭据** | 使用本次已验证路径，无 CLI 依赖；账号来源可见、可绑定和本地移除 | 控制 Key 权限比额度读取宽，必须独立私有存储；需要登录和确认工作区 |
| 显式复用官方 Vela CLI 会话 | 官方 CLI 管理凭据，ModelRouter 不再保存控制 Key | 依赖安装位置、版本、环境和外部登录状态；其他应用切换账号可能影响结果 |
| 只用现有推理 Key | 没有新增登录步骤 | 本次真实 Key 对工作区/账单返回401，未确认存在可用额度接口，不能满足目标 |

建议本轮实现第一种。此前探测临时文件中的 Key 不自动导入、复制、持久化或用于
开发验收。产品登录由用户在界面主动发起，批准后再明确确认绑定；自动测试使用
合成 Key。任何后续真实账号验收单独说明实际操作和范围。

## 用户流程

1. 选中 OpenDesign 提供商，额度区显示「登录 OpenDesign 查询额度」；未登录时
   明确显示需要额度账户授权，正常推理仍可使用。
2. 点击登录，Core 创建一个设备请求。界面展示设备名称、授权码、官方链接和
   服务端过期时间；只有用户操作才打开浏览器。登录页可能先要求登录，界面说明
   登录后回到设备授权页，避免将「登录」误认为已经「批准设备」。
3. Core 按服务端间隔轮询。用户可取消；超时、拒绝、网络故障、Core重启或提供商
   身份变化有明确状态，不无限重试。切换页面取消该页面发起的待完成流程。
4. 批准后，先读取授权账户当前工作区及成员身份。界面显示可识别的账户/工作区
   标签，用户点击「确认绑定额度账户」才保存。此时提示其对应的是哪一个提供商，
   由用户确认与现有推理 Key 属于同一账户。推理 Key 目前没有可验证其账户归属的
   接口，不能把设备登录成功冒充服务端证明了两把 Key 属于同一账户。
5. 绑定后分别展示套餐窗口和钱包。每60秒、手动操作时刷新；窗口按服务端实际
   durationSeconds、resetMode、resetsAt 显示，不硬编码所有套餐都有两个窗口。
6. 「移除本地绑定」删除 ModelRouter 的控制凭据和缓存，停止轮询，不删除或修改
   推理 Key。确认处明确这是本地移除，不能承诺服务端已撤销设备 Key。

第一版绑定登录账户的当前工作区，显示后由用户明确确认；绑定完成后固定该工作区，
不跟随另一个应用后续改变的 active workspace。切换工作区通过重新登录/重新绑定
完成，不调用改变服务器 active workspace 的接口。

## Core 模块和私有存储

- 新增独立 `internal/opendesign`，负责控制面客户端、设备登录状态、身份校验和
  私有绑定存储。`internal/quota` 继续归一化和缓存额度；现有两家 reader 不重构。
- Core 独占 controlKey、deviceSecret、设备内部ID和权威账户/工作区/成员标识。
  WebView 只获得授权码、验证过的批准URL、公开流程标识和脱敏的状态/标签。
  controlKey、runtimeKey、deviceSecret 都不进入快照、配置GET、IPC、错误或日志。
- runtimeKey 不保存，不替换推理凭据。待批准及待确认的秘密仅留在 Core 有界内存；
  关闭、取消或重启后丢弃，晚到的授权响应不得落盘。
- 绑定保存于 Core 私有 state 目录的新文件 `quota-accounts.json`，文件版本1。
  不向 `router.json` 插入控制 Key，不增加数据库迁移。使用现有平台权限检查、
  私有临时文件、同步和原子替换模式；Unix为0600，Windows沿用现有DACL策略。
  文件大小上限128 KiB、最多256条绑定；不修复不安全权限，不跟随符号链接。
- 每条记录包含 provider ID、规范化官方 base URL、推理凭据内容摘要、controlKey、
  工作区/成员ID及绑定版本。保存前重新检查当前提供商；推理 Key 或官方地址变化、
  provider ID 被删除/复用后，旧绑定不再可用。无关配置修改不要求重新登录。
- 存储失败不能显示登录绑定成功。文件提交已完成但目录同步失败要区分已提交和
  可恢复警告，不能让重试盲目覆盖另一个账户。

### 登录并发与生命周期

每个提供商最多一个有效 attempt，整个 Core 最多4个；公开 attempt ID 不包含秘密。
attempt 绑定 provider、配置revision、推理凭据摘要及Core实例。开始新 attempt 会
使旧 attempt 失效，但不会删除已有已确认绑定；只有新绑定成功提交才替换旧绑定。
自动过期取服务端期限和本地15分钟上限的较早者，轮询不快于服务端要求且至少2秒。
同一 attempt 的并发 poll 合并，不并行兑换 token。

取消、确认和移除绑定在同一管理锁/代际检查下排序，网络操作不持有路由锁。
取消后的批准、旧页面返回、Core重启后的旧attempt、旧配置的确认全部拒绝。
持久绑定有独立 binding_revision；移除/重新绑定立即更换版本并清缓存，防止仍在
传输的旧额度在注销后重新显示。401/403清除可展示旧额度并要求重新授权，网络或
429可以保留带时间的过期数据；不会自动换账户、换认证方式或扩大查询范围。

## 控制API、Rust和GUI边界

沿用 control Bearer、Host、Origin 和精确 raw path 检查，新增以下受限操作。
所有写操作严格JSON，拒绝重复/未知字段、额外query、错误方法及过大body。

| 路径 | 方法与输入 | 响应 |
| --- | --- | --- |
| `/api/v3/providers/{id}/quota-auth` | GET，无body | none/pending/awaiting_binding/bound/expired/error、binding_revision、脱敏标签 |
| `/api/v3/providers/{id}/quota-auth/start` | POST，config_revision | attempt_id、授权码、官方批准URL、expires_at、poll_after_seconds |
| `/api/v3/providers/{id}/quota-auth/poll` | POST，attempt_id | pending、拒绝/过期或等待确认的账户/工作区标签；无Key |
| `/api/v3/providers/{id}/quota-auth/confirm` | POST，attempt_id、config_revision | 已持久绑定状态和binding_revision |
| `/api/v3/providers/{id}/quota-auth/cancel` | POST，attempt_id | 已取消状态，不删除旧持久绑定 |
| `/api/v3/providers/{id}/quota-auth` | DELETE，binding_revision | 本地绑定已移除；冲突不删除新绑定 |

继续使用现有 quota GET/refresh 路径读取额度。登录控制body上限4 KiB、响应上限
64 KiB；Core单次外部请求上限8秒，Rust仍采用现有10秒边界。设备授权和轮询为
短请求，不占用一条HTTP连接等待用户完成登录。错误只有固定代码，不回传供应商
错误正文、邮箱、路径或秘密。

Rust仅新增这些明确的路由枚举和官方授权链接打开操作，不接收任意URL或HTTP
参数。打开浏览器仅允许HTTPS、精确 `open-design.ai` origin、
`/cloud/cli/activate` path和已验证deviceId/userCode query，拒绝用户信息、fragment、
非443端口和额外参数；通过macOS原生系统打开方式实现，不新增包、不使用shell。
仅点击登录/打开链接会打开页面，不在每次轮询时重复开页。

GUI继续使用现有 Providers 详情布局及断线/卸载取消模式。账号流程与额度查询各有
ticket/AbortController；响应必须匹配 provider、revision、server_epoch 和绑定版本。
切换提供商或目标组页后停止轮询，控制认证失败停止盲目重试。已登录标签和实际
额度均不乐观更新为成功，等待Core确认。测试使用注入transport，避免默认连接真实Core。

## 额度请求和精度

使用controlKey访问固定 `https://amr-api.open-design.ai` origin：

1. 绑定时读取 `/api/v1/workspaces/current`，锁定工作区、成员及可识别标签。
2. 读取固定工作区的 `/billing/preflight` 和 `/wallet/balance`，发送与URL一致的
   `x-vela-workspace-id`。并行读取，但分别记录成功、失败和更新时间。
3. `/api/v1/billing/summary`只作账户级套餐信息补充，不能替换工作区钱包或用于
   证明工作区身份。读取失败不抹掉已核实的窗口/钱包。

不请求旧coding-plan-usage、不跟随重定向、不携带Cookie、不伪装官方客户端身份。
识别协议的cliVersion字段使用本次已验证兼容值，User-Agent和host明确标识ModelRouter。
上游正文上限128 KiB，严格UTF-8/重复键/类型校验，缓存60秒、手动刷新至少间隔5秒，
沿用四个提供商的并发上限。缓存身份包含控制凭据摘要、固定工作区/成员、provider
推理摘要和binding_revision；不同来源不共享旧结果。

### 与现有QuotaReport兼容的扩展

- vendor增加opendesign。现有两家JSON输出保持不变；不修改冻结v2 TUI。
- Window增加可选 duration_seconds、reset_mode、used_exact、limit_exact、
  remaining_exact。exact字段保存原生无符号整数十进制字符串，由Go math/big
  计算百分比；原始大整数不转float64。普通数值字段在无法安全表示时保持null。
- 已知5小时、7天窗口沿用rolling、weekly ID。其他窗口使用稳定的有限ID，并保留
  服务端时长，GUI显示实际时长，不按数组位置或倒计时猜窗口类型。上限32个窗口，
  超出限额拒绝该响应，不静默截断。
- Balance增加wallet ID、USD单位及可选exact_decimal。numeric remaining允许null；
  现有CommandCode仍输出原来的非空数字，OpenDesign钱包使用精确十进制字符串。
  不将credits按静态汇率换算美元，不把窗口和钱包相加。
- Report增加可选binding_revision。OpenDesign GUI在本地解绑、重新绑定或身份变化后
  拒绝旧版本报告。OpenAPI、Go DTO测试、GUI类型/decoder及Rust边界一起核对。

preflight、钱包返回的workspaceId必须与固定工作区一致，所有出现的成员标识必须
与已绑定成员一致；身份冲突时丢弃整个该账户的结果，不能用另一个成功侧兜底。
缺失必要权威身份不能标为ready。eligible=false、空窗口及零钱包都是合法状态，
与认证失败分开。preflight funding是模型相关提示，modelId未指定时不能据此
判断所有模型走钱包，更不能用于路由准入。

## 验收要求

自动测试全部离线，合成密钥、临时state和假HTTP服务。至少覆盖：

- 设备201/pending/批准/拒绝/过期/429/坏JSON/重定向、授权URL严格校验。
- 取消后批准、并发poll只兑换一次、配置/Key变化、旧attempt确认、Core重启。
- 旧绑定保留到新绑定提交、本地移除与晚到结果竞态、文件权限/符号链接/中断写入。
- 工作区/成员冲突、summary与工作区钱包分离、部分失败、401后不复活旧额度。
- 超安全整数credits、未知时长、无套餐、空窗口、零余额、未知计数、各种resetMode。
- Core/IPC/WebView响应和错误没有秘密；native任意URL/path/query均拒绝。
- GUI登录→等待→确认→额度→解绑流程、断线/卸载/切换身份、键盘和窄窗口。
- 现有OpenCode/CommandCode全部回归，fast、integration、相关race、GUI check/build，
  改动涉及native时运行Rust test/clippy/fmt；新持久文件按平台检查要求验证。

正式设备授权的运行验收需要用户在产品界面再次发起和批准，不能由测试代码自动
导入此前探测Key代替。无付费请求、真实配置迁移、安装/签名/发布验收包含在此范围。

## 已知限制和审阅点

控制Key比只读额度权限宽；本功能限制自己的请求集合，但不声称服务端Key因此变成
只读。当前没有核实远端revoke/TTL契约，移除本地绑定不等于撤销服务器访问权。
设备登录的新账户与既有推理Key的归属关系依靠用户确认，缺少服务端Key反查证明。
这些限制必须在首次绑定/移除时可见，不能藏在开发文档里。

用户已确认上述「独立设备登录 + Core私有绑定存储」方案。对应
[实施计划](../plans/2026-10-27-opendesign-quota-integration.md)列出具体任务、接口和测试，
实施结果与后续兼容性修正以[实施记录](../../evidence/2026-10-27-opendesign-quota-integration.md)为准。
