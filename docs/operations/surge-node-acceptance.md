# Surge 节点操作候选部署与验收

关联 [2026-12-14-01](../plan/2026-12-14-01-downloader-session-node-health.md)。生产发布由运维负责人执行。实际入口、账号、节点池、源 URL 和报告保存于私有运维登记。

## 配置与上线条件

| FetchLane 配置项 | 所需配置 |
|---|---|
| `downloaders.surge.viewturbo_endpoint` | ViewTurbo 管理口的 HTTPS 或本机回环 HTTP 地址。保留既有 `endpoint`（Surge 原生控制）与 `readiness_url`（代理就绪探针）。 |
| `downloaders.surge.viewturbo_token_env` | 引用 ViewTurbo `VT_MANAGEMENT_TOKEN_FILE` 对应的读凭据。 |
| `downloaders.surge.viewturbo_operation_token_env` | 引用 `VT_NODE_OPERATION_TOKEN_FILE` 对应的独立写凭据。只读发布时省略。 |
| `server.downloader_health_token_env` | 引用 FetchLane 独立采集凭据。参见[采集契约](downloader-health.md)。 |

ViewTurbo 用 `VT_NODE_POOL` 登记当前出口和备选节点的实际显示名、地区。两边使用相同的管理地址和凭据边界。写令牌由 FetchLane 控制端持有，验收脚本只持有 ViewTurbo 读令牌及 FetchLane 测试管理员会话。FetchLane 在 `nodeOperationVersion=1` 和相应 `nodeSwitch`、`nodeFailover` 为 `true` 时启用业务切换。`9b51e47` 的 `VT_EXPERIMENTAL_NODE_OPERATIONS=1` 只用来在独立会话卷验证 ViewTurbo 写路由，能力依旧为版本 `0` 和 `false`。

## 预检和迁移

在现有私有部署流程下暂停新派发，排空任务与节点操作，记录当前节点、已完成任务、在途作业、磁盘挂载和候选构建标识。验证包内 `SHA256SUMS`。使用旧版本和原配置在停止业务写入后制作一致性备份，再用候选检查配置和迁移。下列变量由运行侧引用各自的候选、旧版及配置文件。

```sh
sha256sum -c SHA256SUMS
"$FETCHLANE_NEW" version
"$FETCHLANE_NEW" config check --config "$NEW_CONFIG"
"$FETCHLANE_NEW" migrate status --config "$NEW_CONFIG"
"$FETCHLANE_OLD" backup create --config "$OLD_CONFIG" --bundle "$BACKUP"
"$FETCHLANE_OLD" backup verify --bundle "$BACKUP"
"$FETCHLANE_NEW" migrate apply --config "$NEW_CONFIG"
"$FETCHLANE_NEW" migrate status --config "$NEW_CONFIG"
```

迁移 `0018` 新建节点操作表及单活索引，并为任务、竞速和故障改派表追加节点证据列。已有任务保留，旧记录的节点 ID 为空。旧二进制会拒绝包含未知迁移的数据库。仅关闭 ViewTurbo 写令牌可回到候选只读模式，需先确认没有待对账操作且当前出口已验证。回退到旧二进制时，在独立目录恢复已核验的迁移前备份，旧配置指向恢复的 `db.sqlite` 和 `files`。切换前保留升级后数据库和持久卷，核对备份后新接单与成品，确认回退范围后再恢复业务写入。勿删除 SQLite 迁移记录或以旧程序打开已升级库。

```sh
"$FETCHLANE_OLD" backup restore --bundle "$BACKUP" --target "$RESTORE_DIR"
"$FETCHLANE_OLD" migrate status --config "$RESTORED_CONFIG"
```

## 探针和能力

以下文件由运维保管，只包含对应的一行 `Authorization: Bearer …` 请求头，避免把令牌作为命令行参数或写进验收报告。探针从对应的实际访问位置执行。

```sh
curl -fsS "$FETCHLANE_BASE/healthz"
curl -fsS "$FETCHLANE_BASE/readyz"
curl -fsS "$FETCHLANE_BASE/api/v1/version"
curl -fsS -H "@$FETCHLANE_HEALTH_HEADER" "$FETCHLANE_BASE/api/v1/ops/downloader-health"
curl -fsS -H "@$VT_READ_HEADER" "$VT_MANAGEMENT/v1/capabilities"
curl -fsS -H "@$VT_READ_HEADER" "$VT_MANAGEMENT/v1/status"
curl -fsS "$VT_MANAGEMENT/readyz"
```

核对 FetchLane 的候选提交、Surge 代理就绪、ViewTurbo 实际 `currentNodeId` 和 `sampledAt`。状态读取成功时依然要检查会话与代理字段。生产可先做上述只读检查，实验路由开放状态由能力字段判定。有关探针和会话卷的实际操作使用 ViewTurbo 仓库中的 `docs/operations/live-node-acceptance.md`。

## 自动化验收

在仓库根目录运行 `npm --prefix web ci`，再运行 `npm exec --prefix web -- playwright install chromium`。使用独立 FetchLane 实例与已登录 ViewTurbo 会话副本，保持节点目录、源站和数据卷与生产隔离。准备经实际代理可达的固定 HTTP/HTTPS 样本，提前获得字节数和 SHA-256。故障样本须持续传输足够久，覆盖探测判坏和 30 秒排空。使用独立管理员账号，通过环境注入 `FETCHLANE_ADMIN_USERNAME`、`FETCHLANE_ADMIN_PASSWORD`、`VIEWTURBO_READ_TOKEN`。脚本支持 HTTPS 或回环地址，给每次运行使用新报告路径。

```sh
node scripts/surge_node_acceptance.mjs --base "$FETCHLANE_BASE" \
  --view "$VT_MANAGEMENT" --commit "$FETCHLANE_COMMIT" \
  --mode preflight --report "$PREFLIGHT_REPORT"

node scripts/surge_node_acceptance.mjs --base "$FETCHLANE_BASE" \
  --view "$VT_MANAGEMENT" --commit "$FETCHLANE_COMMIT" \
  --mode manual --manifest "$FIXTURES" --report "$MANUAL_REPORT" --confirm-isolated

node scripts/surge_node_acceptance.mjs --base "$FETCHLANE_BASE" \
  --view "$VT_MANAGEMENT" --commit "$FETCHLANE_COMMIT" \
  --mode failover --manifest "$FIXTURES" --report "$FAILOVER_REPORT" --confirm-isolated
```

私有清单的 `target_node_id` 和 `expected_recovery_node_id` 分别填手动目标和自动恢复预期目标。`download` 与 `slow_download` 各为含 `url`、`bytes`、`sha256` 的对象。两条可用节点都须登记地区，重复文件可以使用同一固定样本。脚本依次从网页选择 A→B→A，核对两个操作的审计、上游实际出口和就绪、页面，以及各自一份可完整取回的成品。

故障模式等脚本输出 `INJECT_ACTIVE_EXIT_FAULT` 后，由操作者通过 ViewTurbo 隔离验收工具只注入当前出口故障。保持备选可用、管理 API 可读、Surge 控制端可进行取消和结果对账。使用 ViewTurbo 的 `live_node_operations.py serve` 隔离容器时，可通过下列命令注入和解除故障。`VT_FAULT_NODE_ID` 必须是预检读出的当前节点 ID。

```sh
printf '%s\n' "$VT_FAULT_NODE_ID" | docker exec -i "$VT_TEST_NAME" sh -c 'cat > /tmp/viewturbo-live-acceptance-fault'
# 等待 FetchLane 验收完成后解除注入
docker exec "$VT_TEST_NAME" rm -f /tmp/viewturbo-live-acceptance-fault
```

核对操作成功后实际节点切换，旧尝试只回收一次，原任务 ID 保留且只交付一份 SHA-256 一致的成品，验收账号的预留归零。移除隔离故障注入，记录实际出口并恢复候选初始节点。脚本遇到失败会保留已知的任务和操作 ID，供对账后决定后续动作。
