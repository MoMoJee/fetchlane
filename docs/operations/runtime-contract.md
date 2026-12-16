# 应用运行配置与初始化

> 最近核对 2026-12-16 · 字段按应用版本验收 · [运维入口](index.md)

## 配置字段

由运维提供受控 JSON 文件。应用内置默认见 [默认配置](../../config/defaults.json)，部署文件覆写默认。以 `_env` 结尾的字段填写环境变量名。百度也可引用服务身份可读的受控授权文件。`config check` 输出基础策略与校验结论。

| 字段 | 契约 |
|---|---|
| `server.listen` | 应用监听地址；反向代理与应用同机时在回环绑定。 |
| `server.origin` | 外部浏览器使用的完整 HTTPS 源，只有 scheme 和 authority。后端以此校验 CSRF Origin、设置 Secure Cookie，生成 OIDC 回调。应用不依据客户端传入的 `Forwarded`、`X-Forwarded-Host`、`X-Forwarded-Proto` 改变信任决策。可在 `server.trusted_proxies` 设置精确代理 CIDR，由代理覆盖 `X-Real-IP`，该值只用于登录频率限制。代理应保留浏览器 `Origin`，并将公开入口之外的监听限制在受控链路。 |
| `identity.oidc.issuer`、`client_id`、`client_secret_env` | 已注册的组织 OIDC issuer 与应用标识。客户端需要密码时通过环境引用注入。回调固定为 `server.origin` 拼接 `/auth/oidc/callback`。启用 Authorization Code、S256 PKCE 与 `openid profile`。 |
| `database.path` | 服务身份可写的持久卷内 SQLite 文件，父目录须存在。SQLite 使用 WAL；服务和备份创建均需独占数据库锁，执行应用备份前须停服。 |
| `storage.ssd`、`storage.persistent` | 各含 `path`、`mount_point`、`budget_bytes`；可对 SSD 配置 `stop_at_bytes` 与 `resume_at_bytes`。卷目录须预建并可写。Linux 生产设置真实 `mount_point`，启动和就绪检查校验。迅雷/aria2 的下载根须映射到 SSD 受管目录。 |
| `sources.allowed_hosts` | 旧配置兼容字段。RC9 不再使用域名名单或公网分类筛选下载来源，协议由能力表决定。下载服务及解析由自己的运行身份执行，平台登录、Token 或管理身份不会转交给源站。 |
| `metrics.interface`、`interval_seconds`、`downloader_cgroups` | 由运维指定主机采样接口及间隔（应用缺省 5 秒）。`downloader_cgroups` 按下载器 ID 对应宿主 cgroup v2 目录，采集 CPU、内存和线程。整机 `host_threads` 取 Linux `/proc/loadavg` 第四列的分母（内核调度实体总数），应用 `process_threads` 单列取 `/proc/self/status` 的 `Threads`。主机网卡速率只用于整机。使用 host 网络且无独立流量采集的下载器，其上下行保持缺失。各字段区分有效、缺失与过期。 |
| `downloaders.xunlei` | `enabled`、`panel_base`、`username_env`、`password_env`、`remote_root`、`local_root`、`slots`。`panel_base` 是固定原版面板的后端入口，自带管理路径；凭据只供适配器，从原版面板取得短期会话。`remote_root` 是原版面板能列出的专属下载子目录。`local_root` 是同一目录在 FetchLane 进程视角的绝对路径，省略时使用 `storage.ssd.path`。配置前预建该子目录。适配器遍历后端目录 ID 到严格路径，随后由 FetchLane 服务身份在本地受管根下预建任务目录，再通过面板查询精确路径绑定目录 ID。验收先核对引擎能写入、FetchLane 能读取和移除产物。已有迅雷任务保留在原目录。 |
| `downloaders.baidu` | 启用时至少设置一个槽位。普通 OAuth 模式可按路径和文件 ID 取回，分享需 `share_broker` 与 `share_broker_token_env`。纯 CLI 模式只支持分享。并行模式使用 OAuth，分享另需 CLI。详见[并行配置](#百度官方-api-并行下载)。 |
| `downloaders.surge` | 默认关闭，2 个槽位、4 个 worker。启用时配置 `endpoint`、`token_env`、`readiness_url`、`local_root`、`remote_root` 并确认 `public_egress_enforced`。要求 `slots` 至少为 1，`workers` 为 1–64。有效槽位取配置上限和已保存管理策略的较小值，另受平台、用户和原生后端容量限制。管理通道须支持读取 `/list` 和带版本头的 `/download/result`，用于[提交恢复](../architecture.md#surge-提交恢复)。可另配 `raid_staging` 和 [ViewTurbo 管理](surge-node-acceptance.md)。 |
| `downloaders.aria2` | 可选后端，字段包括 `enabled`、`endpoint`、`secret_env`、`local_root`、`remote_root`、`slots`。RPC 在服务侧配置，管理接口仅限受控入口。 |

## aria2 新装单文件连接建议

在 aria2 服务实际读取的配置文件中写入以下全局选项。FetchLane 的 `downloaders.aria2.slots` 仍用于限制同时运行的任务数。未显式提交分片参数的任务继承 aria2 全局选项，手选 aria2 时仍可按任务传 `split`、`connections_per_server` 和 `min_split_bytes` 覆盖对应选项。

```ini
split=16
max-connection-per-server=16
min-split-size=1M
```

已有运行实例可通过受控 RPC `aria2.changeGlobalOption` 应用同名字符串选项，并同步写入启动配置。用 `aria2.getGlobalOption` 回读全局值，再给新任务调用 `aria2.getOption` 检查该作业的生效值。后续计划内重启时再回读，确认持久化。符合条件的单源大文件可以并发开多条连接，实际连接数取决于源站是否支持分段、文件长度、对端限制及网络条件。验收以真实传输计数为准。 [aria2 配置与 RPC 手册](https://aria2.github.io/manual/en/html/aria2c.html#rpc-interface) · [单文件多路验收](../acceptance.md#单文件多路并发加验)

## 百度分享配套契约

管理员可经已验证的官方能力提供内部 HTTPS 或回环服务。`POST /transfer` 接收 `share_url`、`extraction_code`、`directory` 与按尝试 ID 稳定的 `Idempotency-Key`，仅可在获授权应用目录转存，返回完成转存的 `path`。`POST /cleanup` 接收同一任务目录并幂等处理。失败 JSON 保持百度 `errno`、`http_status` 和 `raw_message`。配套服务应保存已受理转存的关联并查询，避免重复提交。部署前使用独立目录实测官方接口或 CLI 权益，不自动回避百度拒绝。

## 管理指标的只读输入

`metrics.interface` 指定统计网口。网口字节、丢包和错误来自 procfs，链路速率来自 sysfs。`metrics.disks` 可分别设置 `root`、`raid` 和 `ssd`，每项提供 `mount_point` 和可选 `device`。`mount_point` 是当前服务挂载命名空间里可见的实际挂载点。`device` 是 `/proc/diskstats` 中要计量的设备名，逻辑卷可指定相应的设备映射名。挂载状态与容量用 mountinfo 和 statfs，设备读写与延迟由 diskstats 差值计算。地址或设备缺失时只展示可取得的数据。

`metrics.downloader_cgroups` 按启用下载器配置可读 cgroup v2 目录，允许读取 `cpu.stat`、`cpu.max`、`memory.*`、`pids.*` 与 `cgroup.procs`。应用进程 CPU 和 RSS 使用本进程统计。aria2 网络量来自该 daemon 的只读 RPC。迅雷的逐任务速度使用原生任务字段，缺少独立后端网络计数时保持未提供。应用无需 Docker socket。通过宿主进程运行时可直接读取现有文件，容器化时让上述路径在进程命名空间以只读方式可见。

默认每 5 秒采样，按分钟保存均值、峰值和样本数，留存 7 天，默认视窗 1 小时。超过 30 秒显示过期；阈值告警使用有效样本。`metrics.raid_low_available_bytes` 默认 200 GiB，设置 0 关闭该告警。SSD 水位沿用 `storage.ssd`，按实际存储状态显示暂停或等待恢复。`metrics.disks` 和 cgroup 配置为可选，省略时对应对象显示未提供。

## 升级与回退

当前[迁移目录](../../internal/store/migrations)截至 `0019_smart_http_racing.sql`。`0015` 至 `0017` 引入竞速、IP 提示与进度样本，`0018` 保存节点操作，`0019` 重建竞速表并记录停路和决策。以目标构建的 `migrate status` 为准。

升级前暂停新任务，排空在途作业、打包与清理，停服后用当前版本[创建并验证备份](#恢复与验收命令)。保留对应程序和配置，再使用目标构建检查配置和应用迁移。回退到不识别新迁移的版本时，先对账升级后的新增数据，再恢复匹配的数据库、文件和程序。详见[竞速迁移](smart-http-racing.md)。

网页签发 Token 默认全选七项权限。签发 API 省略 `scopes` 时仅授予 `submit` 和 `read`。[旧 Token](../plan/first-release/backend-contracts.md#api-操作与结果)不会自动获得新增只读权限。

## 初始化顺序

1. 运维建独立运行目录与受管卷，确认服务身份写权限、真实挂载、数据库父目录、凭据注入，按能力是否就绪设置后端。先在受控窗口运行下列检查。

```sh
fetchlane version
fetchlane config check --config "$FETCHLANE_CONFIG"
fetchlane migrate status --config "$FETCHLANE_CONFIG"
fetchlane migrate apply --config "$FETCHLANE_CONFIG"
```

2. 开通首个本地管理员。在 Bash 中从终端无回显读口令，经管道送入标准输入，保持 Shell 跟踪关闭。配置和环境变量由运维注入。这些命令以同一服务身份执行。

```bash
IFS= read -r -s ADMIN_PASSWORD
printf '%s\n' "$ADMIN_PASSWORD" | fetchlane user create --config "$FETCHLANE_CONFIG" --name "$ADMIN_NAME" --role admin
unset ADMIN_PASSWORD
fetchlane serve --config "$FETCHLANE_CONFIG"
```

3. 从受控入口验证 `/healthz`、`/readyz` 和 `/api/v1/version`，然后验证本地登录、公司入口回调、后端能力、SSD 暂存和持久卷。带数据库启动时会要求迁移已更新，运行中 `/readyz` 检查数据库连通性和存储。未配置数据库时该探测也能成功，须另行登录并查询 `GET /api/v1/downloaders` 确认可用能力。

## 空间预算与卷切换

应用分别预约 SSD 和可选 RAID 暂存。持久卷的业务总额度计入已登记成品、归档及在途预约；用户额度跨两个暂存卷执行。迅雷、aria2 与 Surge 直接写入受管目录，物理上限由运维设置的专用卷容量或文件系统配额执行。多个 RAID 后端目录若共用项目配额，应验证它们归属同一额度组。RAID 暂存与持久成品可在同一文件系统使用各自的文件夹和物理配额，须给文件系统元数据和 SQLite 保留余量。

| 配置 | 接入条件 |
|---|---|
| `storage.ssd` | 原有 `path`、`mount_point`、`budget_bytes` 和水位。ZIP 始终使用 SSD。 |
| `storage.raid_staging` | 可选，含 `path`、`mount_point`、`budget_bytes`。使用独立物理额度的暂存专属目录，不能与 SSD、持久成品目录互相包含。启用硬配额，在应用中录入同一个字节预算。 |
| `downloaders.xunlei.raid_staging.local_root`、`remote_root` | 前者是 RAID 暂存根内由应用服务可写的独立子目录，后者是固定原版容器中的第二个受管映射。容器管理面板须按 `RealPath` 枚举该目录。继续使用同一面板、会话和下载槽位。 |
| `downloaders.surge.raid_staging.local_root`、`remote_root` | 可选。两端指向同一个 RAID 暂存子目录，并核对 Surge 进程写权限及应用清理权限。 |
| `downloaders.aria2.raid_staging.local_root`、`remote_root` | 两端指向同一 RAID 暂存子目录。应用必须可写，aria2 RPC 会以 `remote_root` 下自动生成的私有尝试目录设置 `dir`。继续使用同一 RPC 实例和槽位。 |

启用 RAID 时，各下载器的原 `local_root` 要落在 `storage.ssd.path` 内。启动前以服务身份核对挂载、各后端映射和配额，并确认原版迅雷能枚举第二个目录。省略 RAID 配置时继续使用单卷。可由限时 HEAD 得到有效长度的 HTTP(S) 文件和能从元数据得到有效长度的 BT 种子，可按预算自动选择 RAID。已知长度可由 SSD 容纳时优先 SSD；SSD 容量不足或处于水位暂停时，再从符合原有权限、能力与参数并配置 RAID 映射的下载器中选择。缺少长度时沿用 SSD，超过额度停止并清理。运行中始终沿用尝试记录的卷和目录映射。

切换前停止新派发并对账。若要改原有 SSD 根、停用 RAID 或改任一映射，先排空该映射的运行、待对账和待清理尝试。新构建统一用 LF 计算迁移校验值，并兼容旧构建记录的 LF 或 CRLF 校验值。

### E10 和 E11 双卷现场复验

1. 在与正式映射一致的受控实例降低应用 SSD 预算，准备一个来自已准入主机、HEAD 返回正长度且能放入 RAID、用户与持久额度的已知散列文件。以独立幂等键对每个启用 RAID 映射的后端执行 [提交和取回命令](../plan/first-release/verification.md)。
2. 检查管理员统计的两卷预算与占用。由运维对同一任务只读核对 `tasks.staging_volume`、`reserved_bytes`、`job_id` 和卷内的尝试目录。分别验证小文件走 SSD、大文件走 RAID，并验证 RAID 达额度时已知大文件等待 `raid_budget`。实际消耗不得超过物理限额。
3. RAID 上执行下载中重启，核对仍为同一原生作业 ID 和目录。等待交付并核对 SHA-256、用户归属、预约归零和暂存目录回收。以另一作业单独验证取消及残片回收。再以 HEAD 缺少长度的受控来源验证继续尝试 SSD、超限后停止。

## 恢复与验收命令

先记录在途任务并停止服务释放数据库锁，再创建并验证备份。恢复目标使用新的隔离目录，验证 SQLite 与内容文件后由运维切换。当前备份集合保存已登记成品和任务元数据，断点文件由原暂存卷和下游保留。V31 索引成品通过业务读取器逐段校验，在包内按逻辑路径保存为普通文件。包继续使用格式 1，备份副本缺少整件 SHA-256 时补写实算值。恢复目标的成品根配置为 `$RESTORE_DIR/files`，可关闭 V31 新写入后验证整件、Range 和 ZIP。首次演练至少核对同一容器的两件文件，确认恢复目录可再次备份。

```sh
fetchlane backup create --config "$FETCHLANE_CONFIG" --bundle "$BACKUP_DIR"
fetchlane backup verify --bundle "$BACKUP_DIR"
fetchlane backup restore --bundle "$BACKUP_DIR" --target "$RESTORE_DIR"
```

现场只使用无敏感信息的下载样本。取用已签发的验收 Token，从工作目录准备计划所述 `task-request.json` 和受控环境变量，执行 [应用端联调命令](../plan/first-release/verification.md)。候选运行时执行 `fetchlane version`，把版本、二进制 SHA-256、任务 ID、Range 响应、原始错误和产物校验值记入私有记录。

### 候选构建与现场冒烟

从待验收的干净提交构建。原版下载器与运行环境由运维维护。在 Linux 构建机准备[项目工具链](../development.md)，将 `VERSION` 设为本次发布标识。

```sh
npm --prefix web ci
npm --prefix web run api:generate
git diff --exit-code -- web/src/api/generated.ts
npm --prefix web run build
mkdir -p dist
commit=$(git rev-parse HEAD)
: "${VERSION:?set VERSION}"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-X main.version=$VERSION -X main.commit=$commit" \
  -o dist/fetchlane-linux-amd64 ./cmd/fetchlane
(cd dist && sha256sum fetchlane-linux-amd64 > SHA256SUMS)
```

启动以后，用受控验收 Token、同窗口测试来源和不同的幂等键提交。在两组已知散列的同名来源上分别运行。后端配置 `local_root` 与 `remote_root` 对应同一目录，再验证原生任务只写到相应尝试子目录。取回文件前从 `/api/v1/files` 根据 `task_id` 找到文件 ID。用受控样本检查下面接口，再进入大文件流程。

```sh
curl -fsS "$BASE_URL/healthz"
curl -fsS "$BASE_URL/readyz"
curl -fsS "$BASE_URL/api/v1/version"
curl -fsS -H "Authorization: Bearer $FETCHLANE_TOKEN" "$BASE_URL/api/v1/downloaders"
curl -fsS -H "Authorization: Bearer $FETCHLANE_TOKEN" \
  -H 'Content-Type: application/json' -H "Idempotency-Key: $CASE_KEY" \
  --data-binary @task-request.json "$BASE_URL/api/v1/tasks"
curl -fsS -H "Authorization: Bearer $FETCHLANE_TOKEN" "$BASE_URL/api/v1/tasks/$TASK_ID"
curl -fsS -D range.headers -H "Authorization: Bearer $FETCHLANE_TOKEN" \
  -H 'Range: bytes=0-1048575' -o range.part "$BASE_URL/api/v1/files/$FILE_ID/content"
```

新版签发的 Token 如需创建及取消归档、取消任务或删除文件，应按需增加 `archives`、`cancel`、`delete` 权限。

验证取消时应另建受控在途任务，对该任务使用 `POST /api/v1/tasks/$TASK_ID/cancel`，按 E01/E08 在后端和应用分别检查停止和残片。保持至少一个其他作业执行，核对未被误取消。执行超过 4 GiB 的测试、对账、性能比值和恢复时限时，按 [首版验收](../acceptance.md) 独立取证。

### 自动改派现场验证

1. 使用不进入 HTTP 竞速的来源，在受控环境准备两个都能处理同一协议的已启用引擎。首个引擎提供可确认的失败，或让其连续 60 秒报告零进展。提交智能任务并记录平台 ID、原生 ID、尝试和暂存卷。
2. 等待平台确认原生停止。核对旧尝试暂存已回收、一致预留释放、旧引擎未继续写入。人为让旧暂存不可写时，平台停留在停止阶段并回传诊断。恢复存储后核对换到另一个引擎，平台 ID 和归属保持一致。
3. 取回成品并比对散列。检查 `failover` 的 `previous_backend`、`previous_selection_reason`、`cause`、`status` 与原始错误。让替代引擎再报错，确认任务终止。复验手选、单引擎无源以及改派停止期间主动取消。

## 百度官方 CLI 分享后端

以下适用于关闭 `parallel_download` 的纯 CLI 模式。

使用 `downloaders.baidu.cli_path` 和 `cli_config` 指定固定版 `bdpan` 和独立配置文件的绝对路径，运行用户须有权执行 CLI 和更新该配置。`app_root` 固定为 `/apps/bdpan/FetchLane/inbox`，`share_broker` 留空。配置文件由 `bdpan` 管理。管理员经官方浏览器流程授权，CLI 后端接受分享链接，当前不开放账户文件路径和文件 ID。

分享转存到独立尝试目录。目录完成后按文件元数据预留本地空间，下载至 SSD 并核验字节数，并在百度提供规范的十六进制 MD5 时对比摘要。交付时登记成品 SHA-256。重启后复用已确认的转存和已校验文件。CLI 若只返回转存已受理，保留真实状态、任务 ID 和错误，禁止自动重复转存该尝试。当前 CLI 无公开的可独立复用转存状态查询命令。上线前实测这种响应并核对已有转存内容。

`cli_cleanup` 默认关闭。仅在专属测试目录验证删除后开启，自动清理仅针对本次已核验的专属转存目录。异步、取消或失败的远端副本需对账处理。CLI 未声明单文件连接数或断点续传参数，应现场测吞吐和连接数。

## 百度官方 API 并行下载

[正式发布](../changelog/2026-12-15-08-adaptive-rollout.md#正式发布)保留两项策略默认关闭。低内存环境启用资源适配时建议保留接收缓冲保护。若需单独验证磁盘退让，请同时观察前台读延迟和后台交付速度。

启动时读取以下环境变量，变更后重启。受控 JSON 中的 `dynamic_scheduler` 和 `sequential_storage` 默认均关闭，发布时保留原配置。开启动态调度时，进程内的百度并行任务共享 192 个在途 Range 请求名额和独立的 192 条数据 TCP 连接额度。探测、重试和尾段交接走同一套预算，空闲连接只占连接额度。外部 CLI 与控制 API 不在这两项统计内。

| 环境变量 | 默认与作用 |
|---|---|
| `FETCHLANE_BAIDU_BYTES_PER_SECOND` | 未设置或 0 时不限速。正整数为进程内普通下载与并行分片共享的正文 B/s。负数和解析失败会阻止服务启动。 |
| `FETCHLANE_BAIDU_WRITE_PROFILE` | 覆盖 JSON 的 `downloaders.baidu.write_profile`。默认 `balanced`，可选 `memory` 或 `throughput`。空值采用默认档，其他值在配置检查和启动时拒绝。只影响[百度顺序写入](deployment.md#百度写入档位)。 |
| `FETCHLANE_BAIDU_IDLE_WRITES` | 默认关闭。`1` 让百度顺序直写线程始终采用空闲优先级，`auto` 按目标设备读压力短时退让。只影响支持顺序存储的 Linux 直写路径。 |
| `FETCHLANE_ADAPTIVE_RESOURCES` | 默认关闭。值为 `1` 时按可见 CPU 与内存预算调整校验和映射池。平台、阈值及验证方法见[资源自适应](deployment.md#资源自适应)。 |
| `FETCHLANE_BAIDU_SMALL_RCVBUF` | 默认跟随资源适配。值为 `0` 时沿用系统缓冲，`1` 时独立启用小内存策略，其他值跟随资源适配。仅在已知内存上限不超过 384 MiB 时向内核申请 64 KiB，只影响新数据连接。 |
| `FETCHLANE_RANGE_SHA256` | 默认自动选择。值为 `standard` 时强制使用标准库。FIPS 模式和缺少所需指令集的机器自动使用标准库。 |

严格 FIPS 模式（`GODEBUG=fips140=only`）禁止计算 MD5。需要验证源 MD5 的任务会失败，不能通过切换 SHA-256 实现解决。

| 应用字段 | 部署值 |
|---|---|
| `downloaders.baidu.parallel_download` | 设为 `true` 启用。旧配置省略时使用原方式。 |
| `downloaders.baidu.oauth_token_file` | 服务身份可读的绝对路径。JSON 含 `access_token`，可含 `expires_at`，支持 RFC 3339 时间或 Unix 秒。授权由运维更新并原子替换文件。可改用 `access_token_env`，两个字段任选其一。 |
| `downloaders.baidu.cli_path`、`cli_config` | 继续使用原版 `bdpan` 可执行文件和授权配置，负责分享转存和专属目录清理。分享并行模式保留 `share_broker` 为空。 |
| `downloaders.baidu.app_root` | 官方应用允许读取的路径。仅提供分享时可沿用既有专属目录。配置 CLI 时并行模式还接受已授权的 `/apps/bdpan/FetchLane` 或 `/apps/bdpan`。选择满足需求的最窄范围。分享副本目录内的路径和 ID 不接受由用户直接提交。 |
| `downloaders.baidu.user_agent` | 继续用百度开放平台要求的 `pan.baidu.com` User-Agent。 |
| `downloaders.baidu.cli_download_fallback` | 缺省关闭。仅在确认分享已转存、并行与常规官方 Range 均无法读取时，允许在受验环境对 Range 兼容性或传输错误使用 CLI 回退。百度明确的鉴权、限流、权益和完整性错误直接返回。正式高速验收保持关闭。 |
| `downloaders.baidu.sequential_storage` | V31 顺序写入开关，要求开启并行下载。关闭后停止新写入，已有索引成品仍可读取。支持架构、文件系统和内存判定见[跨平台自测](deployment.md#跨平台自测)。 |
| `downloaders.baidu.dynamic_scheduler` | V32 动态调度开关，要求开启并行下载且百度 `slots` 为 1–3。可与顺序存储独立启用。 |

服务通过该授权取得全文件各处的普通分片，从各次签发结果汇总域名，再用该域名 DNS 地址的实测速率和逐段摘要选最多 3 节点。连接仍使用签名域名校验 TLS。Linux 从系统配置的递归 DNS 读取记录 TTL，并按 TTL 更新；无法获得可核验的 TTL、可用地址或摘要时使用常规的官方 `dlink` 分片。专用连接池与普通路径使用同一个 192 条 TCP 上限，空闲也计入。取链在同一授权下按每秒一次节流。

暂存路径为当前卷下的 `<attempt-id>/`。`.fetchlane-baidu.json` 是转存与交付回执。`.fetchlane-baidu-range-<fsid>.part` 与 `.json` 分别保存分片数据和已校验区间。重启重新核对区间摘要，续传尚未确认的部分。完整文件通过大小与可取得的上游 MD5 检查后才交付。普通成品发布时生成 SHA-256。索引成品可能缺少整件摘要，读取时按索引校验，离线备份会补算。启用 `cli_cleanup` 时，已确认的远端任务目录在停止或交付后回收，失败会重试。对缺少确认回执的异步转存，在 bdpan 侧核对后按专属目录处理。

### 构建、升级与回退

沿用[通用构建](#候选构建与现场冒烟)和[升级顺序](#升级与回退)。关闭并行模式前先排空作业，关闭依赖它的顺序存储、动态调度和 CLI 回退，移除自分享配置并收窄授权目录。回退到无法读取索引成品的旧程序前，先在隔离目录验证恢复后的普通文件与数据库兼容性。

### 计量与证据

- 从应用日志按任务 ID 查 `Baidu transfer stage`。`transferred` 记录转存时间，`official_metadata` 记录官方文件核对耗时。`verified` 同时记录 `body_started_at`、`body_finished_at`、`verified_at`、`body_ms`、字节数、分片数、重试数、签名域名与节点传输统计。`used_cli` 为 `true` 时另列 CLI 回退。保存已确认使用的分片范围和摘要，待现场验收后回收成品及远端专属副本。
- 从管理员审计或 SQLite 只读副本取同一任务的 `baidu_submitted` 和 `baidu_published`。两条记录的 `detail.at_ms` 为 Unix 毫秒。差值为端到端耗时。`baidu_published` 包含交付阶段 `publish_ms` 和成品字节数。用成品字节数除以端到端秒数及 `10^6` 得到端到端 MB/s，正文速率同理。
- 从宿主同一时间窗采集实际数据 TCP 流，包括空闲池、TLS 建连和异常重试。任务日志保留百度原始码、`hitcode`、`upstream_request_id` 和 HTTP 状态。签名地址和授权凭据由适配器持有。

## 下载器会话健康

[下载器健康采集契约](downloader-health.md)定义 `server.downloader_health_token_env`、ViewTurbo 管理接线和只读状态样例。迁移 `0018` 登记节点操作并按实际节点隔离 Surge 的历史性能证据。

## 自分享目录授权候选

`downloaders.baidu.self_share_root` 缺省关闭，启用值为现有 FetchLane 应用目录，需配置正式 CLI、现有 OAuth 和 `parallel_download`，`app_root` 须覆盖该目录。建议使用已有授权下最窄的 FetchLane 应用目录。普通用户无法直接提交原件路径或 ID。验收与回退见[自分享计划](../plan/2026-12-13-07-baidu-self-share.md#候选交接)。

## 多文件候选验收与回退

- [文件调度器](../../internal/downloaders/baidu/file_schedule.go)最多同时接收 8 个文件，其中大文件常规上限为 3，动态调度时为 5。各任务共享 192 条数据连接预算，包含探测、重试与空闲连接。任务槽位、文件并行数和 TCP 连接数分别核算。
- 与现有候选使用同一外部分享，在可比窗口记录正文 `body_ms`、各文件 `file_wait_ms`、`range_received_bytes`、`probe_received_bytes`、`retry_received_bytes`、真实 TCP 峰值和 `publish_ms`。复用 `baidu_published` 和 `baidu_submitted` 审计记录对照。`published` 日志的 `publish_ms` 覆盖数据库提交，`publish_copy_ms` 覆盖复制及校验。核对已验证字节与正文接收速率在 API 与 Web 分开展示，逐个取回并验证 HTTP Range。
- [正式分享复测](../changelog/2026-12-14-03-baidu-storage-scheduler.md#正式构建验收)与隔离多任务数据分别记录。新构建须按相同来源、文件集合和计时口径复测。

[百度开放平台分片说明](https://help.baidu.com/question?class=0&id=1002150&prod_id=257) · [官方 Go SDK 下载接口](https://pkg.go.dev/github.com/baidu-netdisk/baidu-drive-sdk-go/baidudriver/api) · [bdpan 转存命令](https://github.com/baidu-netdisk/bdpan-storage/blob/main/skills/baidu-drive/reference/bdpan-commands.md)

## 存储提前回收

迁移 0020 后可通过进程环境变量 `FETCHLANE_CLEANUP_MODE` 选择策略。缺省只按原有到期规则清理。`preview` 仅计算候选，`zip` 允许提前回收可重建归档，`full` 额外允许回收已完整取回的原件。变更后重启服务。先检查管理员存储页的目标占用和候选数，再分级启用。物理盘余量下限取 1 GiB 与配置的 RAID 低余量告警值中较大者。个人配额不足继续排队，超出总预算的请求不会单独触发清理。实际规则见[架构](../architecture.md)。
