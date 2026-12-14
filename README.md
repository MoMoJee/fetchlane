# FetchLane（荟下载）

FetchLane 是多用户大文件下载服务。用 Web 面板或 API 提交链接，服务端负责下载、校验和保存。任务完成后，可按文件断点取回，也可跨任务选择文件，打成 ZIP 再下载。

## 使用已部署的服务

1. 打开站点的 `/login`，使用组织账号或管理员开通的本地账号登录。
2. 在“下载任务”粘贴链接，选择智能下载或指定下载器。支持迅雷、百度网盘、aria2 和 Surge。可用来源和参数取决于[实例配置与账号权限](docs/downloader-capabilities.md)。
3. 从任务详情下载单个文件，或在“我的文件”中按任务勾选。一次最多打包 200 份原文件。默认每人 50 GiB，成品保留 7 天，成功取回或打包会刷新原文件保留期，ZIP 保留 24 小时。

程序接入可从 `/account/tokens` 签发个人 Token，按需选择权限并在签发时保存明文。用 Bearer Token 调用 `GET /api/v1/downloaders` 查看可用能力，再按[请求示例](docs/plan/first-release/backend-contracts.md#首个-openapi-请求样例与回归断言)提交任务。完整接口见 [OpenAPI](api/openapi.yaml)。[荟下载 AI 助手技能](SKILL.md)首次使用时会询问站点。

## 本地构建与预览

使用 Go 1.27.5、Node.js 24.24.0 和 npm 11.21.3。在仓库根目录先构建网页，Go 会嵌入构建产物。

```sh
npm --prefix web ci
npm --prefix web run build
go run ./cmd/fetchlane serve --listen 127.0.0.1:8080
```

打开 [登录页](http://127.0.0.1:8080/login)。可用 `/healthz` 和 `/api/v1/version` 检查进程和构建信息。未配置数据库时只提供页面和基础探测，登录和下载接口未注册。

运行完整服务请按[初始化顺序](docs/operations/runtime-contract.md#初始化顺序)准备受控配置和存储卷，检查配置、应用迁移、创建管理员并带 `--config` 启动。下载器和第三方账号由部署方提供。

## 文档

- [文档索引与发布状态](docs/index.md) · [需求](docs/requirements.md) · [验收标准](docs/acceptance.md)
- [架构](docs/architecture.md) · [开发与验证](docs/development.md) · [测试运行手册](docs/plan/first-release/verification.md)
- [部署与运维](docs/operations/index.md) · [下载器账号](docs/downloader-accounts.md) · [默认配置](config/defaults.json)

项目协调者负责校验和发布仓库，管理私有 GitLab 项目与公开 GitHub 仓库的同步。私有部署登记由部署人员按 [部署说明](docs/operations/deployment.md) 查找。[GitHub 公开仓库](https://github.com/MoMoJee/fetchlane)

项目采用 [MIT 许可证](LICENSE)。下载器依赖及其运行环境遵循各自许可。
