# 下载器能力表

[Surge 接入计划](plan/2026-12-13-05-surge-viewturbo.md) 定义普通 HTTP/HTTPS 文件下载、代理约束和智能选路。已通过普通用户手选、跨域重定向和成品 SHA-256 的正式网页验收。多来源吞吐对照待取样。

> 最近核对 2026-12-14 · 下载器能力与验收证据

| 后端 | 首版地位 | 输入与能力声明 | 接入和验收证据 |
|---|---|---|---|
| 迅雷 | 必需 | HTTP(S)、FTP、迅雷链接、电驴、磁力，公开种子按下表转换。连接由原版控制。 | 同名隔离、取消、重启与大文件对照见[候选证据](plan/first-release/candidate-acceptance.md)。 |
| 百度网盘 | 必需 | OAuth 支持授权路径与文件 ID。纯 CLI 支持分享。并行模式用 OAuth 取回，分享另需 CLI。 | [正式分享实测](changelog/2026-12-14-03-baidu-storage-scheduler.md#正式构建验收)覆盖多文件和 Range。自分享须单独配置与验收。 |
| aria2 | 可选 | HTTP(S)、FTP、SFTP、磁力和种子，依赖实例编译能力。 | 单源并发见下表，按需验证 E08、E09 和 E17。 |
| Surge v0.13.1 | 可选，默认关闭 | 普通公网 HTTP/HTTPS、原生最终状态、任务续传、精确停止。支持可选 `expected_sha256`。 | 固定版契约测试覆盖晚到提交和回收。启用须验收代理公网出口，正式网页实测见 [发布记录](plan/2026-12-13-05-surge-viewturbo.md#正式发布)。 |

## 运行时注册表

`GET /api/v1/downloaders` 按调用用户返回下载器可用状态、来源类型、协议和可选参数对象，React 和提交服务使用同一契约。每个参数声明名称、类型、显示名、单位与范围。未提交的参数由引擎使用现有默认值。手选与智能都要求同一个候选支持全部显式参数，派发前按最新用户策略再核对。参数不符返回 422。

| 平台键 | aria2 RPC | 平台允许范围 |
|---|---|---|
| `split` | `split` | 1–16 |
| `connections_per_server` | `max-connection-per-server` | 1–16 |
| `min_split_bytes` | `min-split-size` | 1 MiB–1 GiB，整数 B |
| `max_download_bytes_per_second` | `max-download-limit` | 0–1 GiB/s，0 为不限速 |
| `connect_timeout_seconds` | `connect-timeout` | 1–600 秒 |
| `transfer_timeout_seconds` | `timeout` | 1–600 秒 |
| `max_tries` | `max-tries` | 1–20 次 |
| `resume` | `continue` | 布尔值 |

多协议和 BT 路由见下表。迅雷和百度不开放用户可编辑的引擎参数，页面按注册表显示。百度私有路径和文件 ID 需启用获授权实例，分享还需配套能力。 [aria2 官方手册](https://aria2.github.io/manual/en/html/aria2c.html)

## 迅雷当前证据

运维回传固定原版镜像已独立运行。HTTP 3.8 GiB 样本已验证重启续传及散列；公开 BT 已验证创建、暂停、继续、取消，取消保留残片。后续正式及隔离候选已补齐应用侧同名隔离、取消、重启对账、跨引擎并发和超过 4 GiB 的两轮同源对照。证据按版本登记在 [候选验收清单](plan/first-release/candidate-acceptance.md)。 [迅雷接口契约与回填](xunlei-adapter-contract.md)

## 百度网盘技术依据与能力检查

- 百度官方 Go SDK 提供目录级 OAuth、文件列举、元信息与下载调用。FAQ 的 `dir` 用来限定查询路径，最终访问范围仍须验证授权结果及应用侧约束。实施时验证授权回调、凭据有效期及失效后的重新授权，在受控环境检查授权目录、转存、容量和权益。 [百度网盘 Go SDK](https://github.com/baidu-netdisk/baidu-drive-sdk-go) · [开放平台指定目录说明](https://help.baidu.com/question?class=0&id=1002139&prod_id=257)
- 开放平台 FAQ 将分享接口限定在开放平台创建与获授权的链接，并注明企业开发者限制。百度官方工具文档给出无码分享、内嵌提取码或单独提供提取码、指定转存目录、等待异步转存再下载的流程。FetchLane 尝试处理两类分享，验收按真实账号权限记录每类结果。 [开放平台分享限制](https://help.baidu.com/question?class=0&id=1002133&prod_id=257) · [百度 CLI 下载与转存文档](https://github.com/baidu-netdisk/bdpan-storage/blob/main/skills/baidu-drive/reference/bdpan-commands.md#download---下载文件)
- 开放平台支持 HTTP Range，客户端负责组装。百度对超过 50 MiB 的下载有 User-Agent 要求，验收使用符合要求的原生客户端标识。百度 FAQ 说明超级会员不受该下载限速策略约束，实际速度仍按账号和链路采样。 [Range 说明](https://help.baidu.com/question?class=0&id=1002150&prod_id=257) · [User-Agent 说明](https://help.baidu.com/question?class=0&id=1002117&prod_id=257) · [会员限速说明](https://help.baidu.com/question?class=0&id=1002116&prod_id=257)

## 多协议接入

| 后端 | 应用声明及传输 |
|---|---|
| 原版迅雷 | HTTP、HTTPS、FTP、迅雷链接、电驴和磁力走同一面板资源解析及原生任务提交。按返回的文件数量提交选择范围，保留原生任务状态和 `speed`。原版实机已验证上述资源解析和磁力开传。逐协议正式交付与多文件首次复验继续登记。 |
| aria2 | HTTP、HTTPS、FTP、SFTP 和磁力调用 `addUri`。上传的 `.torrent` 与 HTTP(S) 种子链接读取为有界元数据，再用 `addTorrent` 提交，磁力以原生父子 GID 关联跟踪。具体部署要求 aria2 编译启用相应协议。 |
| 百度网盘 | [运行模式](operations/runtime-contract.md#百度官方-api-并行下载)决定可用来源。禁用或缺少相应授权时不可派发。 |

链接依据协议、语法、用户授权和已声明的引擎能力选择。旧 `sources.allowed_hosts` 字段仍可读取，派发不使用该字段。Metalink 尚无平台交付与清理契约。迅雷云盘取回与官方 App 推送已移出首版。aria2 参数见 [官方 RPC 手册](https://aria2.github.io/manual/en/html/aria2c.html#rpc-interface)。

## BT 种子路由

| 种子 | 智能模式 | 手选迅雷 | 手选 aria2 |
|---|---|---|---|
| 公开 v1，含可用 v1 数据的公开混合种子 | 迅雷可使用由原始 `info` 字节计算的 BTIH 磁力，aria2 可使用原始种子。符合权限、参数、暂存和槽位约束时，健康的迅雷优先。 | 提交转出的磁力。 | `addTorrent` 提交原始种子。 |
| 私有、仅 v2、无法安全转换的种子 | aria2 若合格，交给它用原始元数据尝试，保留引擎错误。 | 任务显示 `xunlei_torrent_conversion`，保留供用户处理。 | `addTorrent` 提交原始种子，实际支持取决于运行的 aria2。 |

上传与 HTTP(S) 种子地址共用元数据上限。远程种子首次解析后持久化本次的字节内容。平台测试覆盖私有种子不转磁力、手选拒绝和正常多层成品回收。RC11 调整迅雷 BTIH 格式与公开 BT 独立选机样本，真实转换和对应的主机权限修正按冻结候选签收。

## RC12 单文件多路并发

| 后端 | 配置与实测 |
|---|---|
| aria2 | 新装建议 `split=16`、`max-connection-per-server=16`、`min-split-size=1M`，允许单项参数按能力表覆盖。128 MiB 单源、每连接 4 MiB/s 的受控测试，单路 31.984 秒，默认设置实测 16 路、2.00 秒。 |
| 迅雷 | 原版自行选路。实际 ISO 单任务观测到同一时段 22 条 TCP 流收到数据、13 个对端。另有 1 秒内 15 条线程获得 CPU 时间，这项是进程诊断。 |

真实活动连接和成品校验见[单文件多路并发加验](acceptance.md#单文件多路并发加验)。引擎的同时运行任务槽位独立核算。 [aria2 新装建议](operations/runtime-contract.md#aria2-新装单文件连接建议)
