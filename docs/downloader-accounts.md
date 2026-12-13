# 下载器后台账号接口

管理员在「管理 → 下载器」查询后台账号。账号查询和操作使用 FetchLane 管理员会话。操作请求还要提供同源 `Origin` 和会话 `X-CSRF-Token`。

| 请求 | 结果 |
|---|---|
| `GET /api/v1/admin/downloaders/{id}/account` | 返回授权状态、可用操作，以及能核实的脱敏账号、会员类型和到期时间。 |
| `POST /api/v1/admin/downloaders/{id}/account/actions` | 请求体只接受 `action`。成功返回 `204`，页面随后读取账号状态。 |

账号操作写入审计。每次记录操作请求及其完成结果，内容限于管理员 ID、下载器 ID、动作、时间和结果。账号响应和审计使用应用定义的字段。查询失败显示状态。操作接口保留下载器已脱敏的原始错误码和消息。

## 会话巡检和派发

巡检每分钟执行，页面和运维入口读取同一份受限结果。百度官方 CLI 使用 `whoami` 检查分享转存和 CLI 下载路径；开放平台使用实际下载客户端的 `uinfo` 并沿用令牌文件轮换。直接路径和文件 ID、并行分享的官方取件、通过转存中介得到的官方取件依赖开放平台授权。并行分享还需要 CLI 转存会话，配置的 CLI 回退用于既有传输故障条件。仅暂停依赖明确失效会话的新派发。对 CLI-only 分享及开放平台直接下载分别保留可用路径。 [百度开放平台鉴权说明](https://help.baidu.com/question?class=0&id=1002103&prod_id=257)

迅雷巡检使用派发所用的同一面板客户端和短期会话。面板 HTTP 错误、供应商限流、网络超时和缺少字段显示未知。百度单个分享的失败不影响会话判断。[采集接口、状态和部署条件](operations/downloader-health.md)

## 适配器接入

管理服务先使用 `tasks.Engine.Account`，再检查主 `Adapter` 上的可选接口。同一下载器的 SSD 和 RAID 适配器使用同一账号时，由 SSD 的主适配器提供查询和操作接口。接口本身没有数据库或配置迁移。

| Go 接口 | 实现规则 |
|---|---|
| `downloaders.AccountProvider` | 实现 `AccountStatus(context.Context) (downloaders.AccountInfo, error)`。以原生后端验证当前授权。已授权时可填经验证的账号名或账号 ID，API 负责脱敏。会员值使用 `MembershipStandard`、`MembershipVIP`、`MembershipPlatinum` 或 `MembershipSuper`。可核实的到期时间放入 `MembershipExpires`。 |
| `downloaders.AccountOperator` | 实现 `AccountActions() []downloaders.AccountAction` 和 `RunAccountAction(context.Context, downloaders.AccountAction) error`。只声明当前部署能完成的操作。平台提供 `AccountReconnect` 和 `AccountRefreshAuthorization`，并在执行前检查后端声明。 |

遇到官方明确的授权失效，适配器返回 `AccountExpired`。未授权返回 `AccountAuthorizationRequired`，无法从成功响应判断账号时返回 `AccountUnverified`。传输和响应解析错误返回 `error`，管理 API 显示查询失败。`AccountInfo` 仅接受账号资料。凭据、Cookie、授权码、二维码、原生链接和完整响应均留在适配器负责的授权流程内。

### 迅雷

`xunlei.Adapter` 从现有原版面板的 `/device/info/watch` 读取 `user`，使用会员组或 `vip` 字段。缺少 `user` 字段时显示「无法确认授权」。面板明确返回 `user: null` 或原生 ID `0` 时显示「需要授权」。有 `user` 但缺少可识别 ID 时显示「无法确认授权」。「重新连接」更新 FetchLane 服务到原版面板的短期会话。迅雷账号登录、切换和退出由原版面板处理。 [NAS 迅雷官方套件与使用说明](https://nas.xunlei.com/)

### 百度网盘与 aria2

配置官方 CLI 后，即使暂未启用派发，管理员也能读取百度的授权和已知会员状态。「刷新授权」通过官方 CLI 领取已完成的网页授权或刷新已有授权。新登录由管理员发起官方浏览器流程。访问 Token 的有效期与会员有效期分开，会员类别来自官方返回。aria2 显示「无需第三方账号」。

## 现场验证

1. 用普通账号和管理员 API Token 分别尝试查询，核对返回 `403`。用管理员会话查询并检查 `Cache-Control: no-store`。在无 CSRF 或跨源条件下提交动作，核对 `403` 且后台没有调用原生操作。
2. 对正式使用的原版迅雷套件，打开面板确认当前已登录账号和会员，然后在 FetchLane 刷新，比较授权状态、掩码、会员类型及实际返回的到期时间。点击「重新连接」，确认已运行下载保留原生作业 ID，随后再查询一次。
3. 百度接入后分别在有效和失效授权下查询。只有声明了「更新授权」的适配器需要测试更新，随后回读授权。检查操作响应、网络请求和审计，确认各处只含本接口允许的字段。
