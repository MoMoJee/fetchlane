# 文档索引

> 最近核对 2026-12-14

| 文档 | 用途 | 状态 |
|---|---|---|
| [需求](requirements.md) | 首版范围与验收条件 | 规划 |
| [首版验收](acceptance.md) | 现场执行口径、通过标准和证据 | [RC12 已上线，逐项证据](plan/first-release/candidate-acceptance.md) |
| [荟下载 AI 助手技能](../SKILL.md) | 已授权的 AI 在本机下载大文件过慢时主动加速，取回后继续原任务 | [配套权限已上线](changelog/2026-12-14-06-token-download-skill.md#正式发布) |
| [默认配置](../config/defaults.json) | 应用默认值 | 已接入 |
| [架构](architecture.md) | 数据流、适配器和调度设计 | 规划 |
| [下载器能力表](downloader-capabilities.md) | 首版后端、声明能力与实测证据 | 已登记 RC12 单文件多路实测 |
| [百度并行下载](plan/2026-12-13-04-baidu-parallel-download.md) | 分享转存、官方 API、分片选路和现场验收 | 本地候选 |
| [百度顺序存储与动态调度](plan/2026-12-14-03-baidu-storage-scheduler.md) | 真实分享下载、连接分配和持久化 | 已发布 `27ebf34` |
| [V31 索引成品备份](plan/2026-12-14-04-v31-backup.md) | 离线备份、校验和隔离恢复 | 现场单件恢复通过 |
| [百度公用账号自分享](plan/2026-12-13-07-baidu-self-share.md) | 自分享原件核验、目录限制及官方分片 | 下一阶段 |
| [下载器后台账号](downloader-accounts.md) | 管理员页面、管理 API 和适配器接入 | 已完成本地验证 |
| [Surge 接入与智能下载提速](plan/2026-12-13-05-surge-viewturbo.md) | HTTP/HTTPS 适配、代理就绪、并行竞速与成品交付 | [已正式发布](plan/2026-12-13-05-surge-viewturbo.md#正式发布) |
| [智能 HTTP 多引擎竞速](operations/smart-http-racing.md) | 路线显示、候选迁移与隔离验收 | 本地候选 |
| [Surge 联调验收](plan/surge-integration-acceptance.md) | 隔离候选启动、现场用例与报告 | 已用于现场验收 |
| [下载器健康采集契约](operations/downloader-health.md) | Surge、百度与迅雷的受限健康快照和验收条件 | 只读跨库联调通过 |
| [迅雷适配器最小契约](xunlei-adapter-contract.md) | 平台接口、降级条件与现场验证 | 原版协议与现场结果已登记 |
| [Web 面板](plan/first-release/web.md) | 任务分组、直接下载和打包进度 | [已上线](changelog/2026-12-14-05-task-files.md#正式发布) |
| [开发](development.md) | 研发、验证和 Git 流程 | 实施中 |
| [文档规范](documentation.md) | 文档定位、命名和维护 | 当前规范 |
| [运维](operations/index.md) | 部署与私有运维登记入口 | `fdde2a5d` 正式运行 |
| [首版执行手册](plan/first-release/index.md) | 工程基线、React 页面、实施任务与测试运行 | 实施与验收 |
| [计划](plan/index.md) | 在办与历史工作的入口 | 当前索引 |
| [变更记录](changelog/index.md) | 已完成变更和验证的入口 | 当前索引 |
