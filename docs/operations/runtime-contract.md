# 应用运行配置与初始化

> 首版部署契约 · 字段按应用版本验收 · [运维入口](index.md)

## 配置字段

由运维提供受控 JSON 文件。应用内置默认见 [默认配置](../../config/defaults.json)，部署文件覆写默认。凭据字段只填写服务进程环境变量的名称，由运维运行环境注入真实值。`config check` 输出基础策略与校验结论。

| 字段 | 契约 |
|---|---|
| `server.listen` | 应用监听地址；反向代理与应用同机时在回环绑定。 |
| `server.origin` | 外部浏览器使用的完整 HTTPS 源，只有 scheme 和 authority。后端以此校验 CSRF Origin、设置 Secure Cookie，生成 OIDC 回调。应用不依据客户端传入的 `Forwarded`、`X-Forwarded-Host`、`X-Forwarded-Proto` 或客户端 IP 头改变信任决策。代理应保留浏览器 `Origin`，并将公开入口之外的监听限制在受控链路。 |
| `identity.oidc.issuer`、`client_id`、`client_secret_env` | 已注册的组织 OIDC issuer 与应用标识。客户端需要密码时通过环境引用注入。回调固定为 `server.origin` 拼接 `/auth/oidc/callback`。启用 Authorization Code、S256 PKCE 与 `openid profile`。 |
| `database.path` | 服务身份可写的持久卷内 SQLite 文件，父目录须存在。SQLite 使用 WAL；运行期间使用应用备份命令取得一致快照。 |
| `storage.ssd`、`storage.persistent` | 各含 `path`、`mount_point`、`budget_bytes`；可对 SSD 配置 `stop_at_bytes` 与 `resume_at_bytes`。卷目录须预建并可写。Linux 生产设置真实 `mount_point`，启动和就绪检查校验。迅雷/aria2 的下载根须映射到 SSD 受管目录。 |
| `metrics.interface`、`interval_seconds` | 由运维指定主机采样接口及间隔（应用缺省 5 秒）。缺失采样须在总览标明。 |
| `downloaders.xunlei` | `enabled`、`panel_base`、`username_env`、`password_env`、`remote_root`、`slots`。`panel_base` 是固定原版面板的后端入口，自带管理路径；凭据只供适配器，从原版面板取得短期会话。`remote_root` 是同一暂存根在原生面板的视角。 |
| `downloaders.baidu` | `enabled` 初次发布保持 `false`，Web/API 呈现暂不可用。真实验收后提供管理员目录 OAuth 得到的 `access_token_env`、获授权 `app_root`、符合要求的 `user_agent` 与 `slots`。权限不足时返回百度原始错误。官方 CLI 分享与转存能力只在独立目录验证后启用。 |
| `downloaders.aria2` | 可选 `enabled`、`endpoint`、`secret_env`、`remote_root`、`slots`。RPC 在服务侧配置，管理接口仅限受控入口。 |

## 初始化顺序

1. 运维建独立运行目录与受管卷，确认服务身份写权限、真实挂载、数据库父目录、凭据注入，按能力是否就绪设置后端。先在受控窗口运行下列检查。

```sh
fetchlane version
fetchlane config check --config "$FETCHLANE_CONFIG"
fetchlane migrate status --config "$FETCHLANE_CONFIG"
fetchlane migrate apply --config "$FETCHLANE_CONFIG"
```

2. 开通首个本地管理员。从终端无回显读口令，经管道送入标准输入，保持 Shell 跟踪关闭。配置和环境变量由运维注入。这些命令以同一服务身份执行。

```sh
IFS= read -r -s ADMIN_PASSWORD
printf '%s\n' "$ADMIN_PASSWORD" | fetchlane user create --config "$FETCHLANE_CONFIG" --name "$ADMIN_NAME" --role admin
unset ADMIN_PASSWORD
fetchlane serve --config "$FETCHLANE_CONFIG"
```

3. 从受控入口验证 `/healthz`、`/readyz` 和 `/api/v1/version`，然后验证本地登录、公司入口回调、后端能力、SSD 暂存和持久卷。应用阶段进度及可用能力以 [执行手册](../plan/first-release/index.md) 为准。
