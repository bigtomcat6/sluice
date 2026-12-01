# 历史尝试用量安全整数投影修复

2026-10-28（Australia/Sydney）。原 A–E 审阅延期的唯一 Minor 已修复。
工作树 `model-router-magpie-compatibility`，分支
`feat/magpie-compatibility-corpus`，HEAD仍为
`20ea514c6fef414a38afef0eda7ba871fc46d18e`，所有改动未提交。
没有合并、推送、发布、安装或用户状态迁移。

问题位于历史详情输出层：`store.AttemptRecord` 的精确 int64 计数直接进入
JSON，超过 JavaScript 安全整数范围后，GUI 严格 decoder 会拒绝整条详情。

现在输出独立的尝试记录副本，并复用已有 `jsSafeIntPtr`：超出安全范围的可空
用量/计时数值转为null；0、9007199254740991和缺失值保持原义。数据库原始
int64 不变；累计用量继续基于原始记录计算，只要任一次不完整或超出安全范围，
`known=false`、累计计数null。正常提供商、模型、错误、HTTP状态和其他记录仍显示。
不放宽GUI校验，不输出舍入值，不把未知变为0，不新增重试或fallback。

接口字段、可空性、API版本、数据库版本和Rust传输白名单未变；现有前端已经能
显示null为“未知”，因此不需要修改前端生产逻辑。没有新依赖。

验证：

- RED：真实SQLite→history API→JSON回归中，2^53与MaxInt64仍输出数值，未输出null。
- GREEN：缺失、零、安全上界、上界+1、MaxInt64，以及失败primary极大用量+
  正常backup的混合记录均通过；持久化精确值和未知累计量也验证保留。
- 真实隔离Core+本地fake上游：HTTP200详情可读，极大prompt为null、cached为0、
  output为1，只派发一次；停止测试Core后重读数据库仍为9223372036854775807。
- 四包聚焦race（app/control/store/integration，History与AttemptUsage）PASS。
- `verify fast` PASS（含284项冻结TUI测试）；`verify integration` PASS（含A语料）。
- GUI `bun run check` PASS：913项；新增真实decoder+组件渲染测试证明未知、零与
  安全上界共存且详情正常显示。`bun run build` PASS。

本次未重跑整批完整race、Rust或物理GUI/真实供应商验收；之前批次的对应记录
保留为原时点证据。本次改动仅为只读控制表示层，相关并发路径已做聚焦race验证。
原始日志及补充源码哈希保存在本地
`.superpowers/sdd/2026-10-27-passive-health-controlled-failover/usage-safe-integers/`。
