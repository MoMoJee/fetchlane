# 数据、API 与任务执行契约

> 2026-12-16 · Web 相关契约已核对 · [执行手册索引](index.md)

以 [OpenAPI](../../../api/openapi.yaml) 和 [SQLite 迁移](../../../internal/store/migrations) 核对字段与版本。接口统一前缀 `/api/v1`，OIDC 跳转与探活独立。Go 的 HTTP 层负责解析与序列化，授权与业务规则进入共享服务层，Web 和外部调用走同一规则。

## 表与约束

| 迁移 | 主要数据与约束 |
|---|---|
| 0001–0002 | `users`、`identities`、`sessions`、`api_tokens`、`audit_events` 和 `oidc_pending` 保存身份、会话、令牌校验材料、审计和登录关联。 |
| 0003–0005 | `tasks` 保存当前尝试与作业 ID。`task_idempotency` 按用户、操作和键去重。`files`、`archives`、`archive_inputs` 关联成品与打包输入，`user_policies` 保存策略。 |
| 0006–0011 | 下载和归档预约、暂存清理、后端能力、卷映射及 aria2 提交状态。 |
| 0012–0014 | 传输进度、`metric_minutes` 分钟历史、`backend_policies`、文件清理和 `task_failovers` 改派记录。 |
| 0015–0019 | `task_races`、`race_progress_samples`、`surge_node_operations`、`task_route_stops` 与 `task_route_decisions` 记录多路尝试、采样、节点操作和停路决策。 |

SQLite 迁移按版本与校验值登记，单实例执行并拦截未知较高版本。每次迁移测试空库、上一个版本、有历史行和失败回滚。事务提交后才向调用者报告已确认；读写事务使用上下文超时，忙等待及时退回可解释错误。

## Web 接口的可见范围

- 任务详情的 `submission` 返回来源类型、请求的下载器以及显式参数。原始 URL（含链接内参数）、网盘路径、文件标识和种子文件名向提交人的浏览器会话或同时拥有 `read` 和 `source:read` 的本人 Token 返回。只有 `read` 时，存在受限来源将返回 `source_private=true`。下载列表和跨用户管理详情不返回这些值，种子内容与单独填入的提取码也不返回。详情响应禁缓存。
- 总览的 `activity` 和 `downloader_activity` 汇总运行任务最近 15 秒内有效速率，同时给出运行及已采集任务数。空闲时为零，全缺样时为 `null`。`top_users` 按成品用量排序取 5 位，`traffic` 的取回速率按 HTTP 实际发送字节采集。
- 审计接口可用 `action` 筛选，分页仍沿用 `before` 游标，记录包含可查到的操作人显示名。

- 个人任务和文件按所有者读取。文件列表的 `task_title` 复用任务显示名。`is_archive` 区分平台打包产物和下载的原始 ZIP，`in_active_archive` 标记打包占用。删除时服务端重新检查占用和读取状态。
- 打包列表返回创建时间和文件数。详情按输入顺序返回 `inputs`，包含仍能查到的原名、来源任务和包内名称。原文件清理后，无法确定的字段留空。
- 个人 Token 列表允许本人会话或 `tokens:read` 单独读取，按创建时间倒序返回最近 100 条元数据和秒级 Unix 时间戳。隐藏代签人 ID，保留本人签发的标识。管理员查询用户 Token 时可见签发人。两种列表均不返回明文。
- 管理队列和管理任务详情返回 `owner_name` 与 `owner_id`。队列筛选 `status=active` 与总览的运行数同口径，包括派发、下载、核对、取消中和保存。管理用户列表先按 `q` 匹配姓名片段或完整 ID，再取最多 100 人。`running_limit` 给出可设的并发上限。
- 普通下载器接口移除了 `slots`。依赖该字段的管理客户端需使用管理接口。字段定义见 [OpenAPI](../../../api/openapi.yaml)。

## API 操作与结果

| 操作 | 主要输入与输出 | 权限与失败 |
|---|---|---|
| `GET /api/v1/session`、`POST /api/v1/session/local`、`DELETE /api/v1/session`；`GET /auth/oidc/start`、`GET /auth/oidc/callback` | 返回用户、角色与 CSRF 元数据；本地登录成功和 OIDC 回调建立会话，退出立即失效。 | 校验来源、口令频率登录限制、OIDC state/nonce/PKCE/签名/issuer/audience 与站内返回路径；接受的组织用户按主体自动开通。 |
| `GET /api/v1/tokens`、`POST /api/v1/tokens`、`DELETE /api/v1/tokens/{tokenId}` | 查看个人 Token 列表、签发和撤销。写操作仅限浏览器会话。 | 签发页默认全选七项。直接调用签发接口省略 `scopes` 时仍为 `submit` 和 `read`。单选 `source:read` 缺少 `read` 时返回 422。历史无范围 Token 保留 `submit`、`read`、`archives`、`cancel`、`delete`，不获得新增的两项只读权限。 |
| `GET /api/v1/downloaders` | 按当前账号策略返回获准的下载器、来源类型、协议、参数和可用状态。槽位仅由管理接口返回。 | 普通用户只看可申请后端，与提交时同一服务再次校验。参数声明含 `name`、`type`、`label`、适用的上下界和单位。后端声明 `parameter_mode`，未显式提交的参数使用引擎默认值。 |
| `POST /api/v1/tasks`、`GET /api/v1/tasks`、`GET /api/v1/tasks/{id}` | `source` 区分 `url`、`torrent_file`、`torrent_url`、`baidu_path`、`baidu_file_id`、`baidu_share`；`selection.mode` 为 `smart`/`manual`，后者必带 `downloader_id`；`options` 按能力声明。创建返回 `202` 和任务 ID，列表用游标及 `status`、`downloader_id` 筛选。 | 读写均校验归属。按用户与操作对 `Idempotency-Key` 去重；同键同规范化请求返回原任务，同键异参 `409`。 |
| `POST /api/v1/tasks/{id}/cancel`、`POST /api/v1/tasks/{id}/retry` | 排队取消可立即终止，已派发使用 `202` 及取消中状态。重试返回原任务的新尝试或已有重试结果。 | 取消是幂等的，重试需要幂等键及许可的状态；终态冲突 `409`，跨用户按无权可见对象处理。 |
| `POST /api/v1/tasks/{id}/routes/{attempt}/cancel` | 停止本人任务中的一条路线，成功或重复停路返回 `202`。 | 会话与 CSRF 或 `cancel` 权限。最后一路返回 `409`，改用整单取消。 |
| `GET /api/v1/files`、`GET /api/v1/files/{id}`、`GET`/`HEAD /api/v1/files/{id}/content` | 分页元数据、大小、摘要、任务归属、完成时间 `created_at` 和有效期；内容提供 `Content-Length`、`Content-Disposition`、`Accept-Ranges`，有 SHA-256 时提供 ETag，单范围返回 `206` 与 `Content-Range`。 | 在读元数据与开启内容前校验权限、可用状态与引用，范围不满足返回 `416`，多范围明确拒绝。成功传完请求数据才刷新取回时间；`HEAD` 和断开失败不刷新。 |
| `POST /api/v1/archives`、`GET /api/v1/archives`、`GET /api/v1/archives/{id}`、`POST /api/v1/archives/{id}/cancel` | 创建接受 1 至 200 个 `file_ids` 和幂等键，`202` 返回归档。列表和详情在运行中可返回 `progress`，包括十进制字节串 `processed_bytes`、`total_bytes`，完成件数 `completed_files` 和保存标记 `saving`。重启重做时计数重置，只有 `ready` 且存在 `file_id` 时可下载。 | 入队和执行时各校验权限与引用，纳入用户和全局容量；部分输入无效时整个请求拒绝。 |
| `GET /api/v1/admin/overview`、`/admin/downloaders`、`/admin/queue`、`/admin/users`、`/admin/users/{id}` | 总览和下载器列表的每个下载器包含 `slot_occupants`，长度等于同次查询的 `running`。主路含取消中，竞速路线在仍有预约时逐条计数。其余接口提供队列原因、用户用量和策略。 | 仅限管理员浏览器会话。占槽明细只含任务编号、用户编号与显示名、状态和竞速标记。 |
| `PATCH /api/v1/admin/users/{id}/policy` | `version` 与变更的配额、并发、后端、优先级。成功返回新版本。 | 只给管理员，版本冲突 `409`，策略对下一次派发生效。 |
| `POST`/`GET /api/v1/admin/users/{id}/tokens`、`DELETE /api/v1/admin/users/{id}/tokens/{tokenId}` | 签发返回一次性明文和标识，查询只给元数据，撤销同步提交。 | 只给管理员；响应禁缓存；撤销后的下一次调用立即拒绝。 |

自有 API 状态码区分 `400` 请求、`401` 未认证、`403` 全局角色或权限、`404` 无权可见的任务资源、`409` 冲突、`416` 范围、`422` 不支持的参数、`429` 频率与 `503` 暂不可用。任务列表每页最多 25 条，文件列表每页最多 100 条，按返回的 `next_cursor` 翻页。任务和文件的创建时间为 RFC 3339，Token 列表使用 Unix 秒。文件大小和传输字节数使用十进制字符串。错误响应 `code` 为原始数字或字串，`raw_message`、`source`、`task_id`、`request_id`、`retryable`、`http_status` 及百度 `errno` 按可用字段保留。只有 HTTP 状态的错误使用实际下游状态作 `code`。未知 API 路径返回 JSON 错误。前端按无损数字处理，不将原生错误码重命名。授权与原文处理遵循 [平台架构](../../architecture.md)。

## 状态与派发顺序

1. `queued` 经调度到 `dispatching`、`running`、`finalizing`、`ready`。失败走 `failed`，取消走 `cancel_requested`、`cancelled`。`reconciling` 表示回执或作业未确认，持久化证据后继续原尝试或进入可重试状态。百度子状态单独保存并对 Web/API 可见，按 [下载器能力表](../../downloader-capabilities.md) 映射；等待转存的远端作业持有关联和预算，槽位释放须由适配器证实其当前不占容量。
2. 普通 HTTP(S) 智能任务按[竞速策略](../../operations/smart-http-racing.md)决定首路与加开，每路独立扣减槽位与预算。以下为常规选机规则。每次派发在一个短事务中重读最新用户策略、平台与后端容量、适配器健康和卷预算，写入预留与尝试意图，再提交外部调用。队列按优先级降序、排队时间及 ID 升序。发现平台满载后在同一事务标记所有等待任务的全局容量原因，再停止本轮扫描，下一轮重新按当前策略排序，避免低优先级任务取得本轮异步释放的槽位。候选先做来源协议、权限、全部显式参数和预算过滤。已知候选使用最近七天最多 12 次同源成功任务的吞吐，并按槽位占用折算。迅雷的折算分乘以 1.25，表现接近时优先。最近 24 小时同源的最近两次有效终态均失败时，降到健康候选之后，配额和存储预算导致的失败排除。冷启动用已提交的正常任务收样，对每来源主机和引擎最多优先尝试两次每 24 小时，同组已有样本在途时不额外优先探索。同为冷启动探索候选时优先迅雷。手选只检查指定后端的资格和容量。热门并发场景记录等待原因；取消与交付用状态版本串行确认。
3. 平台默认 16 个运行槽位，单用户跨后端合计默认 4 个；真实后端容量由部署配置和私有运维登记给出。策略下调使等待任务重评，正在执行的作业继续计数直到真实终止。未知长度根据后端上报的字节或尝试目录实际字节追加预约。扩额和作业关联在同一事务核对用户、持久和暂存三项余额，计入正在执行的下载与 ZIP。超限作业确认已停止且残片清理后进入失败并释放预约。外置引擎写入的物理上限由受管卷或文件系统配额保障。可选 RAID 配置启用后，已通过来源准入的 URL 先从限时 HEAD 收集长度。已知长度优先预约 SSD，超过可用量才考虑独立的 RAID 暂存配额。迁移 `0010` 在尝试和清理表保存卷及映射指纹，后续动作沿用该记录。来源地址及重定向遵守来源准入；百度专用协议不可被当普通 URL 执行。
4. 外置迅雷按 [最小契约](../../xunlei-adapter-contract.md)。百度按 OAuth 作用域验证路径或文件 ID，分享走任务目录、持久作业定位、轮询、元信息、Range、校验与清理；拒绝保留原始 errno 文本和 HTTP 状态。可选 aria2 以事件或轮询读作业状态，接同一错误及恢复契约。每个适配器执行通过共享契约用例后才进入能力表。

## 文件持久化与恢复顺序

1. 百度 V31 索引成品按[专用存储与恢复流程](../../operations/runtime-contract.md#恢复与验收命令)处理。普通文件创建数据库移交意图，锁实际产物及卷预算，核对路径边界、任务归属和文件类型。目标卷内写临时文件，核对字节和摘要，文件持久化、原子改名并同步目标目录后，再提交文件可用、账本与任务终态。从 SSD 复制时两卷各自扣预留，确认登记后释放源文件和预算。
2. 重启先按意图处理临时文件、已改名成品与缺失的数据库记录，再按后端稳定关联恢复运行状态和配额。无法确认的作业保留诊断与预留。用户可取回的文件以数据库记录和真实落盘两者一致为准。下载检查点最多 5 分钟，任务元数据在确认前同步提交。
3. 取回和 ZIP 在获得持久引用后才打开文件；同时检查即将清理的状态。只有成功传输或成功打包才更新活动时间。按受控时钟计算到期，成品默认 7 天、ZIP 默认 24 小时。清理先登记删除意图，再移除实际对象和归账，重启可重复收敛。有活动引用和百度临时转存待确认时跳过。
4. ZIP 使用 `archive/zip` 流式写入 SSD 暂存，防止路径穿越和文件名冲突，开写前通过共享账本取得预约，写入按预约上限截停。完整写入且校验后使用统一移交协议。失败、取消、重启均需恢复引用和预算。仅成品和归档用量计为持久对象，暂存与预留在管理员面板分开呈现。

## 首个 OpenAPI 请求样例与回归断言

示例仅展示请求结构，实测时使用获准访问的来源并携带认证信息。`Idempotency-Key` 为调用者生成的 可打印 ASCII 串（不含空格），创建/重试长度 1–128 字节，记录至少保留到关联资源生命周期结束。重试同一业务操作应传原键，显式换任务或参数时生成新键。

```http
POST /api/v1/tasks HTTP/1.1
Content-Type: application/json
Idempotency-Key: e05-user-a-first

{"source":{"kind":"url","url":"https://example.invalid/example.bin"},"selection":{"mode":"smart"},"options":{}}
```

创建返回 `202` 和任务对象，包含 `id`、`status`、`created_at` 和 `revision`。详情按可用性提供 `downloader_id`、`received_bytes`、`total_bytes`、`queue_reason`、`routing`、`primary_file_id` 和 `error`。用 `GET /api/v1/files?task_id={id}` 分页查询该任务原文件。手选 `selection.downloader_id` 非空，`baidu_file_id` 保留十进制字符串，`baidu_share` 可带单独的 `extraction_code`。如链接内和单独提供的提取码同时存在且不一致，返回字段级错误，用户修正后重新提交。两种格式各可单独使用。

```json
{
  "code": -6,
  "errno": -6,
  "http_status": 403,
  "source": "baidu",
  "task_id": "example-task",
  "raw_message": "fixture message",
  "retryable": false
}
```

自动化验证成功响应与错误 schema，外加同名对象互换 ID、取消与已完成冲突、重启幂等、过期登录、数据量未知和原始码类型的回归。认证、授权、结构化审计和 API 响应与页面同步联调。
