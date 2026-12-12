# FetchLane（荟下载）

FetchLane 是规划中的多用户大文件下载服务。使用者可以通过 Web 面板或 API 提交下载、查看进度、取回文件和申请服务端打包。平台把任务交给可插拔的下载器，并管理账号、文件归属、缓存、保留期限和资源用量。

应用工程正在实施。F01 提供 Go 与 React 的同源入口、版本与探活、测试及构建。首版以迅雷加速、百度网盘真实授权、大文件落盘和恢复实测作为发布条件。

使用 Go 1.27.5、Node 24.24.0 和 npm 11.21.3。本地构建与启动步骤如下。

```text
npm --prefix web ci
npm --prefix web run build
go run ./cmd/fetchlane serve --listen 127.0.0.1:8080
```

在浏览器打开 `http://127.0.0.1:8080/login`。`/healthz` 检查 Go 进程，`/api/v1/version` 读取构建信息。

- [文档索引](docs/index.md)
- [首版需求与验收](docs/requirements.md)
- [架构设计](docs/architecture.md)
- [首版执行手册](docs/plan/first-release/index.md)
- [首版验收](docs/acceptance.md)
- [部署与运维入口](docs/operations/index.md)

项目协调者负责校验和发布仓库，管理私有 GitLab 项目与公开 GitHub 仓库的同步。私有部署登记由部署人员按 [部署说明](docs/operations/deployment.md) 查找。[GitHub 公开仓库](https://github.com/MoMoJee/fetchlane)

项目采用 [MIT 许可证](LICENSE)。下载器依赖及其运行环境遵循各自许可。
