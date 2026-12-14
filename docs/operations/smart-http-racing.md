# 智能 HTTP 竞速部署与验收

> 最近核对 2026-12-14 · 应用默认启用，三路现场结果待补

## 部署

1. 对候选运行 `fetchlane version`，核对提交和发布包 SHA-256。使用独立配置、数据库副本、暂存与成品目录，连接允许参与的下载器。
2. 本次默认启用智能 HTTP，无新增配置字段或下载器凭据。`replay_hosts` 继续对旧流程和来源提示有效。并行原生尝试各占一个平台、用户及下载器槽位，也各自预留存储。验证三路时确认这三层槽位、用户配额及目标卷可容纳三份暂存，并核对 Surge 代理健康。
3. 排空在途后做一致数据库备份，留存匹配的旧二进制、配置与文件元数据。候选使用 `fetchlane migrate status --config "$CONFIG"` 检查，再运行 `fetchlane migrate apply --config "$CONFIG"`。`0019_smart_http_racing.sql` 重建竞速表和索引，保留旧尝试 ID、原生 ID、节点、已接收字节和预留。迁移需要 SQLite 写锁和重建空间。运行中继承旧策略的在途任务继续按原流程对账，重新排队的智能 HTTP 可以重新识别。回退先停止候选，恢复迁移前一致数据库及匹配文件元数据，再启旧版。候选期间产生的任务和成品需先在运维登记并核对。

```sh
fetchlane version
fetchlane config check --config "$CONFIG"
fetchlane migrate status --config "$CONFIG"
curl -fsS "$BASE/healthz"
curl -fsS "$BASE/readyz"
curl -fsS "$BASE/api/v1/version"
```

## API 和网页

任务列表、详情和管理员任务详情返回 `routing`。`leader_attempt_id` 指向有效进度下当前预计先完成的路线。各路线的观察值按自身开始时间及 5/15 秒窗口计算。`winner_attempt_id` 在交付后提供，终态的 `active_count` 为 `0`，`cleanup_pending` 追踪仍占预留的落败作业。`extra_bytes` 为其它尝试的最后观测接收量，可在回收后核对。查看完整字段见 [OpenAPI](../../api/openapi.yaml)。

```sh
curl -fsS -H "Authorization: Bearer $READ_TOKEN" "$BASE/api/v1/tasks/$TASK_ID"
curl -fsS -X POST -H "Authorization: Bearer $CANCEL_TOKEN" \
  "$BASE/api/v1/tasks/$TASK_ID/routes/$ATTEMPT_ID/cancel"
```

停路要求任务归属、会话 CSRF 或令牌 `cancel` 权限。停止请求成功返回 `202`，再次调用已记录路线也返回 `202`。只剩最后一路时，停路返回 `409 last_active_route`，须调用整单取消。管理员可查看路线及 `task_route_decision` 审计，用户的路线控制只作用于自己的任务。

## 隔离验收

- 用既有 Ubuntu ISO 和 Keil 厂商跳转样本分别提交智能任务。确认任务页列表与详情顶部显示领先者的实际进度及速率，详情标出主路。容量充足时确认三条原生路线均启动。记录采样时间、代理节点和各路原生进度。
- 在一次独立复跑中，等至少两路启动，再停止其中一路。对比停前后的原生作业标识，确认保留路线持续接收。验证整单取消、满槽恢复后补试以及落败原生作业停止。
- 下载唯一成品并对比可信来源的 SHA-256。`ready` 后检查赢家、`active_count=0`、无领先者，在回收后检查 `cleanup_pending=0`，核对预算释放和暂存情况。用各引擎单路结果对照交付时间和额外流量，样本不预设赢家。
- 源探测总限时 7 秒，已识别跳转的落点遇短暂请求错误可重试一次。直接源探测超时后先开始首路，再用原生大小或进度调度。已知签名、身份条件不明和不稳定的票据入口采用单路保护。普通任务先取得本轮可用槽位，单槽场景可在持续慢速或长时间停滞后确认停写再轮换。
