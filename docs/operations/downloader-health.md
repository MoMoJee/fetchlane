# 下载器健康采集契约

关联任务 [2026-12-14-01](../plan/2026-12-14-01-downloader-session-node-health.md)。

`GET /api/v1/ops/downloader-health` 使用独立的 `Authorization: Bearer <专用凭据>`。服务端从 `server.downloader_health_token_env` 指定的环境变量读取凭据，未配置时不注册入口。该凭据只授权该读接口。运维通过受保护的 HTTPS 或本机监听地址访问，边缘代理限制采集来源。响应为 `Cache-Control: no-store`。认证成功后返回 `200` 及缓存快照，下载器故障由响应字段表达。时间为 UTC RFC 3339，尚无采样时为 `null`。

```json
{
  "schema_version": 1,
  "surge": {
    "pool": "all_failed",
    "session": "valid",
    "proxy": "unavailable",
    "configured_candidates": 2,
    "sampled_at": "2026-12-14T01:00:00Z",
    "reason": "all_candidates_failed"
  },
  "baidu": {
    "cli": {"state": "valid", "reason": "authenticated", "sampled_at": "2026-12-14T01:00:00Z"},
    "open_platform": {"state": "unknown", "reason": "check_failed", "sampled_at": "2026-12-14T01:00:01Z"}
  },
  "xunlei": {
    "session": {"state": "reauth_required", "reason": "signed_out", "sampled_at": "2026-12-14T01:00:02Z"}
  }
}
```

Surge `pool` 取 `healthy`、`degraded`（有单节点失败证据）、`all_failed`、`switching`、`reauth_required`、`waiting_for_login`、`unknown` 或 `not_applicable`。`all_failed` 要求配置候选数大于零，且每个配置候选都有仍有效的实际代理失败证据。`session` 取 `valid`、`reauth_required`、`waiting_for_login`、`unknown` 或 `not_applicable`。`proxy` 取 `available`、`unavailable`、`unknown` 或 `not_applicable`。百度与迅雷的会话 `state` 取 `valid`、`reauth_required`、`unknown` 或 `not_applicable`。采集结果不含账号、节点标识、令牌及原始响应。

连续 3 分钟满足以下条件才触发现有 Alertmanager 邮件告警。采集失败、过期、未知、需登录或切换中的任一结果重置计时。

- `pool=all_failed`、`session=valid`、`proxy=unavailable`，且 `configured_candidates > 0`。
- `surge.sampled_at` 为有效且新鲜的上游时间。FetchLane 每 10 秒读取一次 ViewTurbo，源状态时间超过 90 秒或上游报告过期后按未知处理。目录采样失败时，`configured_candidates` 为 `null`。

## 启动与采样

- `server.downloader_health_token_env` 引用单独生成的高熵凭据，至少 32 字节。每个配置的百度或迅雷实际会话每分钟检查一次，单次上限 8 秒，超过 2 分钟的结果显示为未知。
- 在现有 Surge 控制端和 `readiness_url` 之外，部署可配置 `downloaders.surge.viewturbo_endpoint` 和 `viewturbo_token_env` 指向鉴权管理口。未配置 ViewTurbo 管理口时保持基本代理就绪，节点和登录详情无法确认。具备只读管理口的版本可显示当前节点和已登记候选。
- 上游样本来自 ViewTurbo 中固定目标的实际代理探测。目录采样与状态采样不同步时，候选标为未验证。运维使用受限入口串接现有状态采集器，生产阈值与告警路由留在私有运维登记。

## 候选部署和验收

构建前使用仓库锁定的 Node 和 Go。执行 `npm --prefix web ci`、`npm --prefix web run build`，再执行 `go build -trimpath -o dist/fetchlane ./cmd/fetchlane`。候选启动前运行 `config check`、`migrate status`；保留一致性备份后应用 `0018`，验证 `/healthz`、`/readyz`、管理员健康页及本入口。启动及回滚按[部署说明](deployment.md)执行。回滚前须排空任务，并核对待定的节点操作与实际出口。

ViewTurbo `0.2.0`（`ddcca3b`）发布的节点能力为只读，`nodeSwitch`、`nodeFailover` 和确切的失效检测均关闭。只读候选可做合法凭据检查、仅宿主采集与状态展示验收。上线节点切换需先在隔离已登录会话中开放并验证写契约，再验收双向实际切换、端到端探针、失败回退、全坏与恢复告警、同任务单份交付。当前版本的多候选全坏不能由单个活动节点的失败复现。

FetchLane 写流程另要求单独配置 `viewturbo_operation_token_env`，并要求上游明确声明相应能力及 `nodeOperationVersion: 1`。候选接线使用 `POST /v1/node-operations`、`GET /v1/node-operations/{id}`。上游须按同一操作 ID 持久去重、拒绝并行变更，并返回可核对的最终状态和实际节点。自动恢复须按健康证据和配置顺序逐个实际探测有限候选。上游实验路由与本方案一致。正式能力启用与实机验收见[节点操作候选交接](surge-node-acceptance.md)。

## 全池故障观测窗口与复探

全池首轮判坏须有同一会话下每个候选的实际双目标代理失败证据。FetchLane 在全坏期间保留 5 分钟无自动切换的观测窗口，给每分钟采集、3 分钟告警及抓取时序留出余量。窗口从上游 `poolFailureSince` 计算。窗口结束后发起一次受限复探，仍按原规则先停派、排空、使用稳定操作 ID，并在两次操作之间至少间隔 1 分钟。ViewTurbo 保持先后独占和每候选一次的批次上限；新一轮全坏须重新取得每个节点的失败证据。无完整全坏证据、存在可复探候选时，`node_operation_failed` 也可触发有界恢复。回执及实际出口未核验前保持停派。

生产全池告警需要 ViewTurbo 配套实现 `nodeFailureEvidenceMaxAgeSeconds: 600`、`poolFailureSince`，在 `/v1/nodes` 的 `status` 返回同一采样的状态，并允许观测窗口到期后的故障操作重新测试此前失败的池。配套版本在保持 CLI 停派和会话归属时保留各节点原探测时间，每轮状态采样继续更新 `sampledAt`。失去完整证据、上游样本过期、配置或会话变化时按实际状态重新判定。延长仅用于实际失败证据与全坏期间同一会话的既有认证证据，正常就绪及健康探针沿用短时效。上游仍使用旧契约时，生产不能承诺连续全池告警。
