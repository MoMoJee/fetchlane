# 文档索引

> 最近核对 2026-12-16 · 最近一次[正式发布](changelog/2026-12-16-02-baidu-write-tail.md#正式发布)为 `0.1.0-index.c908e707`，部署源码为 `c908e707`。

从 [FetchLane 项目介绍](../README.md)了解下载方式、[性能实测](../README.md#性能实测)和[部署要求](../README.md#部署要求)。接口见 [OpenAPI](../api/openapi.yaml) 和[数据与 API 契约](plan/first-release/backend-contracts.md)，部署从[运行配置与初始化](operations/runtime-contract.md)开始。

| 文档 | 用途 | 状态 |
|---|---|---|
| [Surge 提交恢复与槽位明细](plan/2026-12-16-04-surge-slot-recovery.md) | [恢复契约](architecture.md#surge-提交恢复)与[验证记录](changelog/2026-12-16-04-surge-slot-recovery.md) | 本地验证通过，待现场验收 |
| [百度写入积压与收尾](plan/2026-12-16-02-baidu-write-tail.md) | [正式包验证与线上验收](changelog/2026-12-16-02-baidu-write-tail.md#正式发布)、[取消与恢复复审](changelog/2026-12-16-02-baidu-write-tail.md#合并前复审结果) | 已发布，本次未启动 24 小时试点 |
| [百度写入档位](plan/2026-12-16-01-baidu-resource-modes.md) | [选择与回退](operations/deployment.md#百度写入档位)及[档位对照](changelog/2026-12-16-01-baidu-resource-modes.md) | 已发布，线上使用均衡档 |
| [资源自适应升级计划](plan/2026-12-15-08-adaptive-rollout.md) | [四组回放、接收缓冲与回退](changelog/2026-12-15-08-adaptive-rollout.md) | 已发布，默认关闭，24 小时试点已中止，长稳未验收 |
| [2 个逻辑核心、4 GiB 整机验收](plan/2026-12-15-09-small-host-acceptance.md) | 全部下载器、代理链及用户交付共享整机预算 | P2 待办，已有[部分隔离测量](changelog/2026-12-15-09-small-host-acceptance.md) |
| [百度资源自适应](changelog/2026-12-15-07-adaptive-resources.md) | 可选校验并发、内存回收、接收缓冲和磁盘退让 | 已随任务 08 发布，默认关闭 |
| [百度发布复核](changelog/2026-12-15-06-baidu-review.md) | 预算范围、严格 FIPS、验证与回退 | 已上线，真实百度分享全程吞吐待验 |
| [智能选路学习](plan/2026-12-14-08-smart-route-learning.md)、[空间回收](plan/2026-12-14-09-storage-pressure-cleanup.md)、[下载耗时对照](plan/2026-12-14-10-download-time-savings.md) | 手动停路反馈、容量保护与节省时间 | 已上线 |
| [需求](requirements.md) | 功能范围与验收条件 | 当前需求 |
| [首版验收](acceptance.md) | 现场执行口径、通过标准和证据 | [早期候选逐项证据](plan/first-release/candidate-acceptance.md) |
| [荟下载 AI 助手技能](../SKILL.md) | 已授权的 AI 在本机下载大文件过慢时主动加速，取回后继续原任务 | [配套权限已上线](changelog/2026-12-14-06-token-download-skill.md#正式发布)，[固定站点版已收录](changelog/2026-12-14-06-token-download-skill.md#技能收录) |
| [默认配置](../config/defaults.json) | 应用默认值 | 已接入 |
| [架构](architecture.md) | 数据流、适配器、竞速与存储 | 已实现 |
| [下载器能力表](downloader-capabilities.md) | 首版后端、声明能力与实测证据 | 按后端列出协议和实测范围 |
| [百度并行下载](plan/2026-12-13-04-baidu-parallel-download.md) | 分享转存、官方 API、分片选路和现场验收 | RC17 已发布，后续见 V31/V32 |
| [百度顺序存储与动态调度](plan/2026-12-14-03-baidu-storage-scheduler.md) | 真实分享下载、连接分配和持久化 | 已发布 `27ebf34` |
| [百度持久写入优化](plan/2026-12-15-03-idle-throughput.md) | 直接写并发、前台读取保护与重放方法 | 已上线，争用数据来自隔离测试 |
| [百度下载中间处理](plan/2026-12-15-04-baidu-pipeline.md) | 断点、慢分片、源摘要、暂存写入和缓冲复用 | 已上线，真实分享待验 |
| [跨平台存储与内存适配](operations/deployment.md#跨平台自测) | 架构范围、低内存行为与隔离自测 | Linux amd64 已上线，其他平台见自测范围 |
| [V31 索引成品备份](plan/2026-12-14-04-v31-backup.md) | 离线备份、校验和隔离恢复 | 现场单件恢复通过 |
| [百度公用账号自分享](plan/2026-12-13-07-baidu-self-share.md) | 自分享原件核验、目录限制及官方分片 | 已实现，默认关闭，待现场复验 |
| [下载器后台账号](downloader-accounts.md) | 管理员页面、管理 API 和适配器接入 | 已完成本地验证 |
| [Surge 接入与智能下载提速](plan/2026-12-13-05-surge-viewturbo.md) | HTTP/HTTPS 适配、代理就绪、并行竞速与成品交付 | [已正式发布](plan/2026-12-13-05-surge-viewturbo.md#正式发布) |
| [智能 HTTP 多引擎竞速](operations/smart-http-racing.md) | 路线显示、停路与隔离验收 | 默认启用，三路现场验收待补 |
| [Surge 联调验收](plan/surge-integration-acceptance.md) | 隔离候选启动、现场用例与报告 | 已用于现场验收 |
| [下载器健康采集契约](operations/downloader-health.md) | Surge、百度与迅雷的受限健康快照和验收条件 | 只读跨库联调通过 |
| [迅雷适配器最小契约](xunlei-adapter-contract.md) | 平台接口、降级条件与现场验证 | 原版协议与现场结果已登记 |
| [Web 面板](plan/first-release/web.md) | 任务分组、直接下载和打包进度 | [已上线](changelog/2026-12-14-05-task-files.md#正式发布) |
| [开发](development.md) | [本地构建与预览](development.md#本地构建与预览)、[协作与发布](development.md#协作与发布) | 当前规范 |
| [文档规范](documentation.md) | 文档定位、命名和维护 | 当前规范 |
| [运维](operations/index.md) | 部署与私有运维登记入口 | 按发布记录核对 |
| [首版执行手册](plan/first-release/index.md) | 工程基线、React 页面、实施任务与测试运行 | 实施与验收 |
| [计划](plan/index.md) | 在办与历史工作的入口 | 当前索引 |
| [变更记录](changelog/index.md) | 已完成变更和验证的入口 | 当前索引 |
