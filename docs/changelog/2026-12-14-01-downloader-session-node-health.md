# 下载器会话健康与 ViewTurbo 节点管理

明确 Surge 管理页的登录状态、当前节点、代理健康、节点清单和切换验收，登记百度网盘与迅雷认证检查、故障恢复、低速试切候补及运维告警联调。[实施计划](../plan/2026-12-14-01-downloader-session-node-health.md)

## 候选交付

- Surge 管理页展示实际节点、地区、候选健康、代理状态与登录状态。节点操作在派发排空后才可授权，按操作 ID 去重，重启后从 SQLite 对账。故障停止沿用现有取消与清理流程，恢复派发时保留任务 ID。
- 新增百度 CLI、开放平台与迅雷的会话巡检，按实际下载路径门控明确失效。受限采集入口使用独立 Bearer 凭据。 [健康采集契约](../operations/downloader-health.md)
- 通过 Windows Go 和浏览器回归、Linux race，以及固定 ViewTurbo CLI 的空卷只读联调。真实手动切换、故障换节点和会话失效复验依赖上游开放能力。 [验证与待办](../plan/2026-12-14-01-downloader-session-node-health.md#实施记录)

## 续作候选

对齐 ViewTurbo 独立写令牌、配置池约束和回退目标约束。新增管理员网页往返切换、SHA-256 与故障原任务恢复的现场验收脚本。实际 FetchLane 进程和浏览器通过受控的写接口试件，ViewTurbo 宣告版本 `0` 时脚本在发起变更之前退出。 [候选部署、回滚与验收命令](../operations/surge-node-acceptance.md)

## 全池告警与续试

全池失败后保留五分钟无自动切换的 Health 观测窗口，再进行受限复探。`node_operation_failed` 可恢复。兼容配套 ViewTurbo 的独立失败证据时效和同轮目录状态，沿用源时间戳。Go 回归覆盖逐分钟告警样本、过期、重启与续试。 [全池契约与联调门槛](../operations/downloader-health.md#全池故障观测窗口与复探)
