# Surge 联调验收

使用独立候选实例和专用本地管理员。验收驱动会核对目标构建的 commit，并使用该账号查看审计、下载成品及比较预算。样本 URL 和凭据由运行环境提供。驱动不接管进程启停。

## 无 sudo 的回环候选

- 将 FetchLane Linux 候选、`fetchlane-surge-egress-linux-amd64`、`surge_acceptance.py` 和已经核对的 Surge v0.13.1 放在候选工作目录。用与正式实例不同的非特权端口。aria2c 运行独立 RPC 会话，FetchLane 使用新的数据库和空目录。预留少量空间，优先用不超过 16 MiB 的可重放文件。若在同一文件系统上设置两个目录，双卷用例只验证逻辑预算和映射。
- 为 Surge 创建私有 `XDG_CONFIG_HOME`、`XDG_STATE_HOME` 和 `XDG_RUNTIME_DIR`。在其 `surge/settings.toml` 的 `[network]` 设置 `bind_host = "127.0.0.1"` 和显式 `proxy_url`。Surge 默认可监听所有地址，启动前核对配置路径。只在隔离验收实例使用以下网关。
- 网关只接收批准的精确测试主机名，将域名解析后固定到公网 IP。HTTP GET／HEAD 与 HTTPS CONNECT 都检查实际目标。HTTP 重定向由下载器再次请求，网关对每次请求重新检查。`--probe` 选同一名单中的稳定 204 或不大于 4 KiB 的 200 端点。验证固定版的测试流量确实经过网关，再使用候选的 `public_egress_enforced` 设置。此结果仅覆盖候选网关和受控出口。生产 ViewTurbo 路径需单独验证。
- 候选的准备工具生成独立 FetchLane JSON 和 Surge 配置。指定 `--root`、`--app-port`、`--surge-port`、`--aria2-port`、`--gateway-port`、`--replay-host`，需要第二暂存目录时可加 `--raid`。候选凭据按运行环境提供。FetchLane 配置检查前清理从其他实例继承的 `FETCHLANE_LISTEN`、`FETCHLANE_ORIGIN`、`FETCHLANE_DB_PATH`、`FETCHLANE_SSD_PATH`、`FETCHLANE_PERSISTENT_PATH` 及对应的预算覆盖变量。

以下命令分别在候选进程的 shell 执行，路径、端口、来源和凭据由运维填入。`SURGE_TOKEN`、`ARIA2_SECRET` 及验收密码使用各自临时值。

```sh
./fetchlane-surge-egress-linux-amd64 --listen "127.0.0.1:$GATEWAY_PORT" \
  --hosts "$FIXTURE_HOSTS" --probe "$PUBLIC_PROBE" --pause-file "$CANDIDATE_DIR/pause"

XDG_CONFIG_HOME="$CANDIDATE_DIR/xdg-config" XDG_STATE_HOME="$CANDIDATE_DIR/xdg-state" \
  XDG_RUNTIME_DIR="$CANDIDATE_DIR/xdg-runtime" \
  ./surge server --port "$SURGE_PORT" --output "$CANDIDATE_DIR/ssd/surge"

aria2c --no-conf --enable-rpc=true --rpc-listen-all=false --rpc-listen-port="$ARIA2_PORT" \
  --rpc-secret="$ARIA2_SECRET" --dir="$CANDIDATE_DIR/ssd/aria2" --max-concurrent-downloads=2

./fetchlane-linux-amd64 config check --config "$CANDIDATE_DIR/fetchlane.json"
./fetchlane-linux-amd64 migrate apply --config "$CANDIDATE_DIR/fetchlane.json"
printf '%s\n' "$FETCHLANE_ACCEPT_PASSWORD" | ./fetchlane-linux-amd64 user create \
  --config "$CANDIDATE_DIR/fetchlane.json" --name "$FETCHLANE_ACCEPT_USER" --role admin
./fetchlane-linux-amd64 serve --config "$CANDIDATE_DIR/fetchlane.json"
```

`aria2c --rpc-secret` 会把隔离实例的临时密钥放进进程参数。需要避免这种可见性时，从权限为 `0600` 的独立 aria2 配置文件读取。通过回环检查三个监听器和网关 `/readyz`。如需验证暂停，创建该候选的 `pause` 文件。它暂停新连接和就绪响应，已建立的 CONNECT 可能继续至释放。恢复时移除该文件。勿用正式进程的停止动作模拟故障。

## 用例清单与执行

私有 JSON 清单的键为 `online`、`offline`、`restored`，每个值是用例数组。每个用例有唯一的 `name`。每行报告写任务 ID、阶段判断及成品长度，无需写入样本链接或账号。

| 用例 | 阶段 | 清单字段和通过标准 |
|---|---|---|
| 手选普通 HTTP、HTTPS | `online` | 各一项，`engine` 和 `winner` 均为 `surge`，填写 `url`、`bytes`、`sha256`。`native_sha256: true` 同时验证 Surge 固定版原生摘要。|
| 竞速 Surge 获胜、aria2 获胜 | `online` | 两项均省略 `engine`。为每项设置 `winner`、不同的 `race_loser`、`url`、`bytes`、`sha256`。以受控慢路径给第二路留出启动窗口。可填 `min_reserved_bytes` 检查双路租约实际计入账号预算。审计需有一次竞速、先发布、随后回收落败目录。 |
| 迅雷对照 | `online` | 有专用迅雷入口及共享暂存权限时，依上行各增加一项，通过 `winner` 和 `race_loser` 声明哪一路赢。仅使用 aria2 与 Surge 的候选把迅雷项记录为未执行。 |
| 并发预算与回收 | `online` | `kind: "budget"`，`blockers` 为两条缓慢的手选作业，每项含 `engine`、`url`。`blocked` 为第三条手选作业，`queue_reason: "user_concurrency"`。用独立账号的锚定并发上限 2 验证。取消后必须零发布并恢复起始预算。 |
| 代理不可用仍交付 | `offline` | 关闭候选网关就绪。省略 `engine`，填写 `url`、`bytes`、`sha256` 和合格的直连 `winner`。审计若有竞速，两条路径均不能使用 Surge。 |
| 手选作业等待恢复 | `offline` | `kind: "wait_for_proxy"`、`engine: "surge"`、`url`。核查保持 `queued`、原因为 `downloader_unavailable` 且不占预算。通过后暂留此任务。 |
| 恢复同一个任务 | `restored` | `kind: "restore"`，`queued_case` 指向离线阶段等待用例的 `name`。填写 `winner: "surge"`、`bytes`、`sha256`。恢复候选网关，然后传入 `--previous-report`。检查原任务 ID 完成交付。 |

```sh
python3 surge_acceptance.py --base-url "http://127.0.0.1:$APP_PORT" --commit "$CANDIDATE_COMMIT" \
  --manifest "$FIXTURE_MANIFEST" --phase "$PHASE" --report "$PHASE.json"
```

分三次使用 `online`、`offline`、`restored`。恢复阶段追加 `--previous-report offline.json`。使用 `--case` 可分开执行需要变更样本慢速路径的用例。运行完检查候选控制端、产物和服务日志，确认边界拒绝测试没有产生连接。真实环境中的速度结果、出口覆盖和未执行的后端分别记入运维验收。

## 真实迅雷竞速试件

1. 用专用验收账号和单独候选数据库。`downloaders.xunlei.remote_root` 指向迅雷原版面板可枚举的专用目录，`local_root` 指向 FetchLane 可读写的同一个目录。先用 1 个小文件验证同一尝试 ID 的目录能创建、写入、接管并回收，再在用户策略中只允许 `xunlei` 与 `surge`，给两路各保留一个槽位。为两路使用不同的尝试子目录。
2. 用能记录流量的自有公网 HTTPS 源发布两个 1–16 MiB 的无认证静态文件。固定字节和 SHA-256，支持 HEAD、Range 和一致的长度，使用无查询串 URL。先分别手选试跑，确认两条路线的源站来路可以区分。每个竞速用新路径并验证源站确实收到 payload 请求，避免迅雷已有缓存改变快慢条件。
3. 迅雷获胜用例先用强代理规则首派 Surge，在隔离代理链路限速或在受控源对已识别的代理来路限速。Surge 获胜用例使用新候选库和直连线索首派迅雷，在自有源只限制迅雷的实测来路。慢路应保持可用并留下足够窗口，例如首个有效字节延迟约 12–20 秒，或使预计剩余时间明显长于快路；快路应在独立验证中快速交付。若出口不可区分或迅雷命中缓存，重新准备新资源并核对实测，不调整正式迅雷实例的全局速率。
4. 两个用例用智能选择，分别声明 `winner` 与 `race_loser`。为每个任务核对 `task_race_started`、`task_race_winner` 与 `task_race_reclaimed`。从候选记录关联同一任务的落败 `attempt_id` 和 `job_id`，在原版迅雷面板只看该作业 ID。迅雷落败需确认该作业已停止或已被移除、该尝试子目录已回收、卷预留归还。另核对竞速以外的对照任务仍可用。若停写无法确认，保留目录和预算，记录原生状态、时刻和脱敏作业标识。
5. 第一轮确认路径和归属，后续才取多组交付时间。两场受控胜负验证的是竞速状态机、后端契约和回收，现场真实吞吐对照使用未人为限速的样本。

### 可运行的迅雷验收配置

`scripts/xunlei_race_acceptance.py` 提供 `prepare`、`relay`、`verify`。两场分别使用独立的候选 FetchLane 配置、空 SQLite 数据库和专用暂存目录。`prepare` 只接受启用 Surge 与迅雷的回环配置，生成一案清单和精确首派域名规则。原生端点、凭据环境变量及共享映射由运维提供。`prepare` 会拒绝已有成品或已有下载器目录内容，成功后仍需先跑 `config check` 和 `migrate apply`，再创建验收管理员并启动候选。清理从其他实例继承的环境覆盖变量。

```sh
mkdir -m 700 "$RUN_DIR"
python3 xunlei_race_acceptance.py prepare --config "$ISOLATED_BASE_CONFIG" \
  --output "$RUN_DIR" --winner "$EXPECTED_WINNER" --url "$COLD_SOURCE_URL" \
  --bytes "$FIXTURE_BYTES" --sha256 "$FIXTURE_SHA256"

python3 surge_acceptance.py --base-url "$CANDIDATE_ORIGIN" --commit "$CANDIDATE_COMMIT" \
  --manifest "$RUN_DIR/manifest.json" --phase online --report "$RUN_DIR/report.json" --timeout 180
python3 xunlei_race_acceptance.py verify --output "$RUN_DIR" --report "$RUN_DIR/report.json" \
  --commit "$CANDIDATE_COMMIT" --require-cancel-ack --evidence "$RUN_DIR/native-evidence.json"
```

- **迅雷获胜。** 只给候选 Surge 使用限速中继。把候选 Surge 的 `network.proxy_url` 指向中继；FetchLane `readiness_url` 继续指向原来的候选代理探针。中继字节原样传输，只连接指定的回环公网出口，TLS 与实际公网目标约束仍由原出口处理。先测经限速后的慢路仍能连接，给两个后端分别提供可用槽位。

  ```sh
  python3 xunlei_race_acceptance.py relay --listen-port "$SLOW_PROXY_PORT" \
    --upstream-port "$GUARDED_PROXY_PORT" --bytes-per-second 16384
  ```

- **Surge 获胜。** 候选 Surge 恢复使用未限速的公网出口。当前 FetchLane 迅雷适配器的参数契约没有作业限速项，应在自有公网源按已实测区分的来源地址或出口对迅雷作业延迟首个有效字节。竞速前分别手选用不同的冷路径核对，确认迅雷经慢路径、Surge 经快路径。两条路线若在源站观察为同一来路，改用另一个可区分出口的受控源；只有两路确实跑起来才算竞速。使用新的 URL 路径避免旧资源缓存。
- **原生作业与停写。** `verify` 只读候选数据库，核对一次加开、一次发布、一次回收，并输出每路原生 `job_id`、应用 `attempt_id`、进程两侧暂存路径、取消回执、剩余预算。`--require-cancel-ack` 用于要求慢路必须在传输中被取消的用例。若慢路在取消前已经完成，重设试件快慢差后复跑该项。运维在原版迅雷面板按 `job_id` 查找。取消使用此作业的 `phase=delete`，如需补看原生状态，确认列表已无该项或精确状态是已删除／已取消。迅雷获胜允许保留已完成的原生记录，获胜成品由 FetchLane 管理。不要按文件名、整个目录或所有完成任务批量删除。`native-evidence.json` 含原生 ID 和路径，保存在私有运维目录。

- 需要验证首派赢得真实竞速时，给 `prepare` 加 `--first`，可与 `--winner` 指定同一个引擎。仍要求另一条路有原生作业 ID、仅一份交付和落败回收；预检失败的尝试不能签收为竞速。`downloaders.xunlei.panel_base` 要包含部署约定的 CGI 基础路径，裸端口上的重定向不能代替原生 API 响应。
