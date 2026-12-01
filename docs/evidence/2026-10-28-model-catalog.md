# C：模型目录与辅助导入

日期：2026-10-28。基线 `20ea514`，同一功能worktree，未提交。新增独立modelcatalog包、Core适配、三条专用控制端点、Rust/TS白名单与模型导入抽屉。此功能自身不升级DB/router文档；B已引入DB004。

显式provider刷新8s/2MiB/2000项，无重定向/自动重试；只使用已保存URL与Core解析的key。GET只读内存缓存，不读key、不联网。缓存最多128个配置/凭据身份、合计16MiB、10分钟，刷新至少间隔5秒、同身份并发合并；单个取消不取消其他订阅，最后取消停止请求。新凭据已观察后，旧响应不得覆盖新缓存。配置revision变化后拒绝迟到结果/旧游标。

公开补充源于本日核对的[models.dev](https://models.dev/)和[官方仓库](https://github.com/anomalyco/models.dev)，固定入口`https://models.dev/api.json`。本日公开无认证下载5956915字节、232提供商、8947模型，sha256 `cd6c5e4ab6e54c3693457548cc82acb07f3bcb30e51dfd069f23f3dff82e76b1`；API使用provider-map字段，authoring schema-v2不是API响应格式。合成fixture只取所需字段/形状，没有复制Magpie实现。该下载不含provider凭据或模型推理。

公开刷新10s/16MiB/10000模型、至少60秒，认证头为空。校验后的公开JSON原子保存于私有catalog/metadata.json（父目录0700、文件0600）；坏缓存不可信，失败保留last-good并标记stale。provider响应与key不持久化。真实公共源随时可能变化；超过硬上限显式失败，不当作完整目录。

按规范化provider URL+精确upstream ID索引匹配；无匹配保留unknown，多匹配标歧义，不跨提供商模糊猜测。价格为带USD/每100万tokens单位的只读decimal字符串，不计算账单；能力是声明，不证明权限/实际兼容。ID超出1–256可打印ASCII时不可导入，保留原文不截断；公共ID候选<=64且可编辑/冲突后缀。

UI保留跨页选择与用户编辑，资料刷新不覆盖已输入值；逐字段接受建议或手填必需上限。已有模型值/思考等级保留，最终沿用一次config PUT、auth keep、revision/409处理和现有快照权威；不增加路由、目标组成员或selection。隐藏/卸载/epoch/revision变化拒绝迟到结果；旧Core404提示升级。

当前离线证据：解析、歧义、未知值、字节/数量边界、重定向、假200错误、密钥跨origin隔离、轮换迟到写入、TTL/LRU、取消/合并、throttle、last-good/私有缓存、控制认证/配置竞态、Rust路由白名单已通过聚焦测试；真实Core+本地fake导入已PASS，route/selection/generation保持不变。GUI初轮900/900通过，补充组件边界后最终结果另记。未使用真实provider key、真实OpenCode、物理GUI；未安装、合并或发布。

执行取舍：独立发现transport沿用配置的dial/TLS/proxy政策，关闭连接复用并只用HTTP1以避免标准transport重放幂等GET，代价仅显式发现额外连接。现有provider删除后ID永久retired，因此验收为拒绝同ID复用/新ID不继承缓存，未放宽既有配置契约。共享的最终验收和独立审阅尚待整批完成。

整批 B–E 的独立审阅、修复、最终验证与延期项统一记录于 [Magpie交接](2026-10-28-magpie-adoption.md)。本阶段上文的计数是阶段时点证据，不代表最终总数。
