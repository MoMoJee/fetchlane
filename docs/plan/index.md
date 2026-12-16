# 工作计划

> 最近核对 2026-12-16 · 状态按整个任务的验收范围标记，已发布部分和待验项目在目标栏分别说明。

| 任务 ID | 目标 | 状态 | 变更说明 |
|---|---|---|---|
| [2026-12-12-01-initialize-repository](2026-12-12-01-initialize-repository.md) | 创建基础文档和本地首提 | done | [初始化记录](../changelog/2026-12-12-01-initialize-repository.md) |
| [2026-12-12-02-first-release-delivery](2026-12-12-02-first-release-delivery.md) | [按执行手册](first-release/index.md) 实现、验证和验收 FetchLane 首版 | in-progress | [计划与阶段记录](../changelog/2026-12-12-02-first-release-delivery.md) |
| [2026-12-12-03-web-redesign](2026-12-12-03-web-redesign.md) | 重构 Web 面板与操作流程 | done | [重构与盲测](../changelog/2026-12-12-03-web-redesign.md) |
| [2026-12-12-04-baidu-share](2026-12-12-04-baidu-share.md) | 百度网盘分享下载和后台账号管理。真实分享已发布，E18 分项验收 | in-progress | [百度适配记录](../changelog/2026-12-12-04-baidu-share.md) |
| [2026-12-12-04-downloader-accounts](2026-12-12-04-downloader-accounts.md) | 管理员查询与操作下载器账号。本地通过，待联调 | in-progress | [实现与验证](../changelog/2026-12-12-04-downloader-accounts.md) |
| [2026-12-13-01-remove-ci](2026-12-13-01-remove-ci.md) | 移除流水线 | done | [变更说明](../changelog/2026-12-13-01-remove-ci.md) |
| [2026-12-13-02-downloader-card-errors](2026-12-13-02-downloader-card-errors.md) | 移除下载器卡片中的历史任务错误 | done | [变更说明](../changelog/2026-12-13-02-downloader-card-errors.md) |
| [2026-12-13-03-download-logs](2026-12-13-03-download-logs.md) | 下载日志、批量提交与管理首页 | done | [变更说明](../changelog/2026-12-13-03-download-logs.md) |
| [2026-12-13-04-baidu-parallel-download](2026-12-13-04-baidu-parallel-download.md) | 百度网盘单文件并行下载。RC17 已发布，继续核对多文件与自分享 | in-progress | [实施与验证](../changelog/2026-12-13-04-baidu-parallel-download.md) |
| [2026-12-13-05-surge-viewturbo](2026-12-13-05-surge-viewturbo.md) | Surge HTTP/HTTPS 适配、智能选路与成品交付。已正式发布，网页验收通过 | done | [实施记录](../changelog/2026-12-13-05-surge-viewturbo.md) |
| [2026-12-13-06-surge-routing-policy](2026-12-13-06-surge-routing-policy.md) | Surge 前置分类和加开时机。隔离竞速通过，待吞吐对照 | in-progress | [实施记录](../changelog/2026-12-13-06-surge-routing-policy.md) |
| [2026-12-13-07-baidu-self-share](2026-12-13-07-baidu-self-share.md) | 按目录授权取回百度公用账号自分享原件。已实现，待现场复验 | in-progress | [需求登记](../changelog/2026-12-13-07-baidu-self-share.md) |
| [2026-12-13-08-baidu-root-preflight-retry](2026-12-13-08-baidu-root-preflight-retry.md) | 百度根目录预检错误的有限退避 | ready | [需求登记](../changelog/2026-12-13-08-baidu-root-preflight-retry.md) |
| [2026-12-13-09-baidu-progress-multi-file](2026-12-13-09-baidu-progress-multi-file.md) | 分开统计流式速率与验证进度，优化百度多文件调度。RC18 已发布，后续调度与存储见 [V31/V32](2026-12-14-03-baidu-storage-scheduler.md) | in-progress | [需求登记](../changelog/2026-12-13-09-baidu-progress-multi-file.md) |
| [2026-12-13-10-viewturbo-node-management](2026-12-13-10-viewturbo-node-management.md) | FetchLane 管理员面板切换 ViewTurbo 节点。节点操作已有候选，待真实切换 | in-progress | [需求登记](../changelog/2026-12-13-10-viewturbo-node-management.md) |
| [2026-12-14-01-downloader-session-node-health](2026-12-14-01-downloader-session-node-health.md) | 下载器登录健康、ViewTurbo 节点管理与故障恢复。只读通过，待上游开放真实节点操作 | in-progress | [实施与验证](../changelog/2026-12-14-01-downloader-session-node-health.md) |
| [2026-12-14-02-smart-http-racing](2026-12-14-02-smart-http-racing.md) | 智能 HTTP 多引擎竞速与任务展示。默认启用，待三路现场验收 | in-progress | [变更说明](../changelog/2026-12-14-02-smart-http-racing.md) |
| [2026-12-14-03-baidu-storage-scheduler](2026-12-14-03-baidu-storage-scheduler.md) | 百度分享 V31 顺序存储与 V32 动态调度 | done | [隔离和正式实测](../changelog/2026-12-14-03-baidu-storage-scheduler.md) |
| [2026-12-14-04-v31-backup](2026-12-14-04-v31-backup.md) | V31 索引成品备份与恢复。现场单件恢复通过，待多件复验 | in-progress | [实施记录](../changelog/2026-12-14-04-v31-backup.md) |
| [2026-12-14-05-task-files](2026-12-14-05-task-files.md) | 按任务取回文件和查看打包进度 | done | [实施与验证](../changelog/2026-12-14-05-task-files.md) |
| [2026-12-14-06-token-download-skill](2026-12-14-06-token-download-skill.md) | 个人 Token 只读权限与大文件下载加速助手 | done | [应用上线与技能收录](../changelog/2026-12-14-06-token-download-skill.md) |
| 2026-12-14-07-current-docs | 核对 [README](../../README.md)、常用手册与索引，区分已发布功能和待验收项目 | done | 构建、Go 测试、预览和文档链接检查通过 |
| [2026-12-14-08-smart-route-learning](2026-12-14-08-smart-route-learning.md) | 智能选路长期学习与用户主动停路反馈 | done | [实施与验证](../changelog/2026-12-14-08-smart-route-learning.md) |
| [2026-12-14-09-storage-pressure-cleanup](2026-12-14-09-storage-pressure-cleanup.md) | 存储空间不足时自动清理，保护在用与未取回成品 | done | [实施与验证](../changelog/2026-12-14-09-storage-pressure-cleanup.md) |
| [2026-12-14-10-download-time-savings](2026-12-14-10-download-time-savings.md) | 每次成功下载记录预计节省时间，按来源选用固定基准或单连接对照 | done | [实施与验证](../changelog/2026-12-14-10-download-time-savings.md) |
| [2026-12-15-01-baidu-bandwidth](2026-12-15-01-baidu-bandwidth.md) | 百度下载跨任务共享速率 | done | [验证](../changelog/2026-12-15-01-baidu-bandwidth.md) |
| [2026-12-15-02-baidu-cpu](2026-12-15-02-baidu-cpu.md) | 保留 192 连接并优化全程吞吐和 CPU | in-progress | [隔离验证](../changelog/2026-12-15-02-baidu-cpu.md) |
| [2026-12-15-03-idle-throughput](2026-12-15-03-idle-throughput.md) | 百度空闲写入吞吐与前台读取延迟 | in-progress | [写队列与退让](../changelog/2026-12-15-03-idle-throughput.md) |
| [2026-12-15-04-baidu-pipeline](2026-12-15-04-baidu-pipeline.md) | 百度中间处理与尾段性能 | in-progress | [实测与取舍](../changelog/2026-12-15-04-baidu-pipeline.md) |
| [2026-12-15-05-portable-storage](2026-12-15-05-portable-storage.md) | 跨平台存储与小内存适配 | done | [验证记录](../changelog/2026-12-15-05-portable-storage.md) |
| [2026-12-15-06-baidu-review](2026-12-15-06-baidu-review.md) | 百度候选业务复核与严格 FIPS 校验 | done | [复核结果](../changelog/2026-12-15-06-baidu-review.md) |
| [2026-12-15-07-adaptive-resources](2026-12-15-07-adaptive-resources.md) | 百度资源自适应与争用回放 | done | [实测与取舍](../changelog/2026-12-15-07-adaptive-resources.md) |
| [2026-12-15-08-adaptive-rollout](2026-12-15-08-adaptive-rollout.md) | 已发布，24 小时试点已中止，长稳未验收，单盘读取与单任务吞吐未达标 | in-progress | [验收记录](../changelog/2026-12-15-08-adaptive-rollout.md) |
| [2026-12-15-09-small-host-acceptance](2026-12-15-09-small-host-acceptance.md) | P2 · 2 个逻辑核心、4 GiB 整机优化和正式验收 | ready | [隔离测量与待验范围](../changelog/2026-12-15-09-small-host-acceptance.md) |
| [2026-12-16-01-baidu-resource-modes](2026-12-16-01-baidu-resource-modes.md) | 百度写入档位已发布，线上使用均衡档 | done | [发布与档位对照](../changelog/2026-12-16-01-baidu-resource-modes.md#正式发布) |
| [2026-12-16-02-baidu-write-tail](2026-12-16-02-baidu-write-tail.md) | 顺序索引分组提交已发布，线上功能验收通过 | done | [正式发布与验收](../changelog/2026-12-16-02-baidu-write-tail.md#正式发布) |
| [2026-12-16-03-readme-overview](2026-12-16-03-readme-overview.md) | 重写项目介绍，列出实测表现和部署条件 | done | [文档调整与核对](../changelog/2026-12-16-03-readme-overview.md) |
| [2026-12-16-04-surge-slot-recovery](2026-12-16-04-surge-slot-recovery.md) | Surge 提交恢复与槽位明细，本地开发和验证 | done | [恢复与回归](../changelog/2026-12-16-04-surge-slot-recovery.md) |

## 待办

- [ ] P2 · [将 2 个逻辑核心、4 GiB 作为重点优化和正式验收基准](2026-12-15-09-small-host-acceptance.md)。覆盖全部下载器、代理链、混合调度、打包取回和恢复。
